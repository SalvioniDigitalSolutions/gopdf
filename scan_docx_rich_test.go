package gopdf

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"strings"
	"testing"
)

func wrapDOCXParagraphXML(body string) string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" ` +
		`xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><w:body>` +
		body + `</w:body></w:document>`
}

func TestRichDOCXParagraphStylingHyperlinksAndFootnotes(t *testing.T) {
	var b strings.Builder
	var hyperlinks []docxHyperlinkRel
	nextRelID := 5
	fnRefMap := map[string]int{
		"1": 1,
		"2": 2,
		"*": 3,
	}

	// 1. Rich run styling: bold, italic, underline, strike, color, half-point font size.
	st := docxRunStyle{
		Bold:       true,
		Italic:     true,
		Underline:  true,
		Strike:     true,
		ColorHex:   "#1f3864",
		FontSizePt: 13.5, // -> 27 half-points
	}
	writeRichDOCXParagraph(&b, "Heading2", "center", 0, "Executive Summary¹ & Review*", st, &hyperlinks, &nextRelID, fnRefMap)

	// 2. Hyperlinks (https, www, email) + bracketed footnote references.
	writeRichDOCXParagraph(
		&b,
		"ListParagraph",
		"right",
		1,
		"Visit https://example.org/report?a=1&b=2, www.gopdf.dev, or email docs@example.org for notes [2].",
		docxRunStyle{FontSizePt: 11},
		&hyperlinks,
		&nextRelID,
		fnRefMap,
	)

	// 3. Multi-line run with XML control characters & plain hyperlink fallback (nil hyperlinks).
	writeRichDOCXParagraph(&b, "", "justify", 0, "Line A\r\nLine B\x00 https://plain.example.com", docxRunStyle{}, nil, nil, nil)

	out := b.String()
	assertValidXMLDocument(t, "writeRichDOCXParagraph", wrapDOCXParagraphXML(out))

	// Check <w:pPr>, <w:rPr>, <w:hyperlink>, and <w:footnoteReference>.
	for _, want := range []string{
		`<w:pStyle w:val="Heading2"/>`,
		`<w:jc w:val="center"/>`,
		`<w:rPr><w:b/><w:i/><w:strike/><w:color w:val="1F3864"/><w:sz w:val="27"/><w:szCs w:val="27"/><w:u w:val="single"/></w:rPr>`,
		`<w:footnoteReference w:id="1"/>`,
		`<w:footnoteReference w:id="3"/>`,
		`<w:numPr><w:ilvl w:val="0"/><w:numId w:val="1"/></w:numPr>`,
		`<w:jc w:val="right"/>`,
		`<w:hyperlink r:id="rId5"><w:r><w:rPr><w:color w:val="0563C1"/><w:sz w:val="22"/><w:szCs w:val="22"/><w:u w:val="single"/></w:rPr><w:t xml:space="preserve">https://example.org/report?a=1&amp;b=2</w:t></w:r></w:hyperlink>`,
		`<w:hyperlink r:id="rId6">`,
		`<w:hyperlink r:id="rId7">`,
		`<w:footnoteReference w:id="2"/>`,
		`<w:jc w:val="both"/>`,
		`<w:br/>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rich DOCX paragraph output missing %q\nfull output:\n%s", want, out)
		}
	}

	if nextRelID != 8 {
		t.Errorf("nextRelID = %d, want 8", nextRelID)
	}
	if len(hyperlinks) != 3 {
		t.Fatalf("len(hyperlinks) = %d, want 3: %+v", len(hyperlinks), hyperlinks)
	}
	wantRels := []docxHyperlinkRel{
		{ID: "rId5", Target: "https://example.org/report?a=1&b=2"},
		{ID: "rId6", Target: "https://www.gopdf.dev"},
		{ID: "rId7", Target: "mailto:docs@example.org"},
	}
	for i, w := range wantRels {
		if hyperlinks[i] != w {
			t.Errorf("hyperlinks[%d] = %+v, want %+v", i, hyperlinks[i], w)
		}
	}

	// Verify plain hyperlink with empty docxRunStyle emits exact minimal rPr.
	var plainLink strings.Builder
	var plainRels []docxHyperlinkRel
	rid := 3
	writeRichDOCXParagraph(&plainLink, "", "", 0, "See https://example.com", docxRunStyle{}, &plainRels, &rid, nil)
	wantMinimal := `<w:hyperlink r:id="rId3"><w:r><w:rPr><w:color w:val="0563C1"/><w:u w:val="single"/></w:rPr><w:t xml:space="preserve">https://example.com</w:t></w:r></w:hyperlink>`
	if !strings.Contains(plainLink.String(), wantMinimal) {
		t.Errorf("minimal hyperlink run mismatch:\ngot:  %s\nwant substring: %s", plainLink.String(), wantMinimal)
	}
}

func TestRichDOCXFootnotesRelsAndContentTypes(t *testing.T) {
	footnotes := []docxFootnoteItem{
		{ID: 1, Label: "1", Text: "First footnote with <special> & chars."},
		{ID: 2, Label: "*", Text: "Symbolic footnote\nSecond line."},
	}
	fnXML := buildDOCXFootnotesXML(footnotes)
	assertValidXMLDocument(t, "word/footnotes.xml", fnXML)

	for _, want := range []string{
		`xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"`,
		`<w:footnote w:type="separator" w:id="-1">`,
		`<w:separator/>`,
		`<w:footnote w:type="continuationSeparator" w:id="0">`,
		`<w:continuationSeparator/>`,
		`<w:footnote w:id="1">`,
		`<w:footnoteRef/>`,
		`First footnote with &lt;special&gt; &amp; chars.`,
		`<w:footnote w:id="2">`,
		`* Symbolic footnote`,
		`<w:br/>`,
	} {
		if !strings.Contains(fnXML, want) {
			t.Errorf("buildDOCXFootnotesXML missing %q\n%s", want, fnXML)
		}
	}

	media := []docxMediaItem{
		{RelID: "rId3", FileName: "image1.png", WidthPt: 100, HeightPt: 80},
	}
	hyperlinks := []docxHyperlinkRel{
		{ID: "rId4", Target: "https://example.com/?x=1&y=2"},
		{ID: "rId5", Target: "mailto:info@example.com"},
	}

	relsXML := buildDOCXDocumentRelsXMLFull(media, hyperlinks, true)
	assertValidXMLDocument(t, "word/_rels/document.xml.rels", relsXML)

	type relEntry struct {
		ID         string `xml:"Id,attr"`
		Type       string `xml:"Type,attr"`
		Target     string `xml:"Target,attr"`
		TargetMode string `xml:"TargetMode,attr"`
	}
	type relsDoc struct {
		Relationships []relEntry `xml:"Relationship"`
	}
	var parsedRels relsDoc
	if err := xml.Unmarshal([]byte(relsXML), &parsedRels); err != nil {
		t.Fatalf("xml.Unmarshal(relsXML) failed: %v", err)
	}
	// Expect 6 relationships: styles, numbering, footnotes, image1, 2 hyperlinks; all IDs unique.
	if len(parsedRels.Relationships) != 6 {
		t.Fatalf("expected 6 relationships, got %d: %+v", len(parsedRels.Relationships), parsedRels.Relationships)
	}
	seenIDs := map[string]bool{}
	foundFootnotes := false
	foundExtLink := 0
	foundImage := false
	for _, rel := range parsedRels.Relationships {
		if seenIDs[rel.ID] {
			t.Errorf("duplicate relationship ID %q", rel.ID)
		}
		seenIDs[rel.ID] = true
		switch rel.Type {
		case docxRelTypeFootnotes:
			foundFootnotes = rel.Target == "footnotes.xml"
		case docxRelTypeImage:
			foundImage = rel.Target == "media/image1.png"
		case docxRelTypeHyperlink:
			if rel.TargetMode != "External" {
				t.Errorf("hyperlink rel %s missing TargetMode=External", rel.ID)
			}
			foundExtLink++
		}
	}
	if !foundFootnotes || !foundImage || foundExtLink != 2 {
		t.Errorf("rels validation failed: footnotes=%v image=%v extLinks=%d\n%s", foundFootnotes, foundImage, foundExtLink, relsXML)
	}

	ctXML := buildDOCXContentTypesXMLFull(media, true)
	assertValidXMLDocument(t, "[Content_Types].xml", ctXML)
	for _, want := range []string{
		`<Default Extension="png" ContentType="image/png"/>`,
		`PartName="/word/footnotes.xml"`,
		`ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.footnotes+xml"`,
	} {
		if !strings.Contains(ctXML, want) {
			t.Errorf("buildDOCXContentTypesXMLFull missing %q\n%s", want, ctXML)
		}
	}

	// Verify content types without media or footnotes omits png and footnotes override.
	ctMinimal := buildDOCXContentTypesXMLFull(nil, false)
	assertValidXMLDocument(t, "[Content_Types].xml minimal", ctMinimal)
	if strings.Contains(ctMinimal, `Extension="png"`) || strings.Contains(ctMinimal, `footnotes.xml`) {
		t.Errorf("minimal content types should omit png and footnotes:\n%s", ctMinimal)
	}

	// End-to-end mini OOXML ZIP assembly test combining all rich helpers.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	var docBody strings.Builder
	var docHLs []docxHyperlinkRel
	nextRID := 4
	writeRichDOCXParagraph(&docBody, "Heading1", "", 0, "Contract Terms¹", docxRunStyle{Bold: true, FontSizePt: 16}, &docHLs, &nextRID, map[string]int{"1": 1})
	writeRichDOCXParagraph(&docBody, "", "", 0, "Reference: https://example.org", docxRunStyle{}, &docHLs, &nextRID, nil)

	parts := map[string]string{
		"[Content_Types].xml":          buildDOCXContentTypesXMLFull(media, true),
		"_rels/.rels":                  docxRootRelsXML,
		"word/_rels/document.xml.rels": buildDOCXDocumentRelsXMLFull(media, docHLs, true),
		"word/styles.xml":              docxStylesXML,
		"word/numbering.xml":           docxNumberingXML,
		"word/footnotes.xml":           buildDOCXFootnotesXML(footnotes),
		"word/document.xml":            wrapDOCXParagraphXML(docBody.String()),
	}
	for name, content := range parts {
		if err := writeZipStringEntry(zw, name, content); err != nil {
			t.Fatalf("writeZipStringEntry(%s) failed: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close failed: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader failed: %v", err)
	}
	if len(zr.File) != len(parts) {
		t.Errorf("assembled rich DOCX entries = %d, want %d", len(zr.File), len(parts))
	}
}
