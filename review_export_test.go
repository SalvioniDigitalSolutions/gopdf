package gopdf

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"image"
	"io"
	"strings"
	"testing"
)

// The EPUB OCF `mimetype` entry is stored; its local header must carry the
// real CRC and sizes rather than deferring them to a bit-3 data descriptor
// (streaming ZIP readers reject stored entries that use one).
func TestReviewExportEPUBMimetypeLocalHeader(t *testing.T) {
	data, err := nastyReport().EPUB()
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 58 || string(data[:4]) != "PK\x03\x04" {
		t.Fatalf("not a zip local header: %q", data[:8])
	}
	flags := binary.LittleEndian.Uint16(data[6:8])
	method := binary.LittleEndian.Uint16(data[8:10])
	crc := binary.LittleEndian.Uint32(data[14:18])
	csize := binary.LittleEndian.Uint32(data[18:22])
	usize := binary.LittleEndian.Uint32(data[22:26])
	nameLen := binary.LittleEndian.Uint16(data[26:28])
	extraLen := binary.LittleEndian.Uint16(data[28:30])
	if flags&0x8 != 0 {
		t.Errorf("mimetype local header uses a data descriptor (flags %#x)", flags)
	}
	if method != 0 || extraLen != 0 || nameLen != 8 || string(data[30:38]) != "mimetype" {
		t.Errorf("bad mimetype header: method=%d extra=%d name=%q", method, extraLen, data[30:30+nameLen])
	}
	if csize != uint32(len(epubMimetype)) || usize != csize || crc == 0 {
		t.Errorf("mimetype header sizes/crc not set: crc=%#x csize=%d usize=%d", crc, csize, usize)
	}
	if string(data[38:58]) != epubMimetype {
		t.Errorf("mimetype payload at offset 38 = %q", data[38:58])
	}
	if _, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatalf("EPUB no longer a valid zip: %v", err)
	}
	checkZip(t, "epub", data)
}

func reviewPDFADocWithFont(t *testing.T, level PDFAConformance) (*Document, *Page) {
	t.Helper()
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	doc := New()
	doc.SetPDFA(level)
	p := doc.AddPage()
	p.SetFont(font, 12)
	p.Text(72, 72, "Visit https://example.com today")
	return doc, p
}

// Link annotations written into PDF/A output must carry /F with the Print flag
// (ISO 19005-1 §6.5.3, 19005-2 §6.3.2), and CheckPDFA must notice when not.
func TestReviewExportPDFALinkAnnotationFlags(t *testing.T) {
	for _, level := range []PDFAConformance{PDFA1b, PDFA2b, PDFA4} {
		doc, p := reviewPDFADocWithFont(t, level)
		p.LinkURL(72, 60, 200, 14, "https://example.com")
		out := docBytes(t, doc)
		r := NewReaderOrFail(t, out)
		annots, _ := r.resolve(r.pages[0].dict["Annots"]).(Array)
		if len(annots) != 1 {
			t.Fatalf("%s: got %d annotations, want 1", level, len(annots))
		}
		ad, _ := r.resolve(annots[0]).(Dict)
		if f, ok := toInt(r.resolve(ad["F"])); !ok || f&4 == 0 {
			t.Errorf("%s: link annotation /F = %v, want Print flag set", level, ad["F"])
		}
		if issues := r.CheckPDFA(level); len(issues) != 0 {
			t.Errorf("%s: CheckPDFA reported %v", level, issues)
		}
	}

	// A PDF/A file whose annotation lacks /F, or hides it, must fail the check.
	for _, level := range []PDFAConformance{PDFA1b, PDFA2b, PDFA3b, PDFA4} {
		for _, fv := range []any{nil, int64(0), int64(4 | 2)} {
			doc, _ := reviewPDFADocWithFont(t, level)
			r := NewReaderOrFail(t, docBytes(t, doc))
			u := Update(r)
			annot := Dict{
				"Type": Name("Annot"), "Subtype": Name("Link"),
				"Rect": Array{int64(72), int64(700), int64(200), int64(714)},
				"A":    Dict{"S": Name("URI"), "URI": String("https://example.com")},
			}
			if fv != nil {
				annot["F"] = fv
			}
			ref := u.AddObject(annot)
			if err := u.SetPageEntry(0, "Annots", Array{ref}); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			if _, err := u.WriteTo(&buf); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, iss := range NewReaderOrFail(t, buf.Bytes()).CheckPDFA(level) {
				if strings.Contains(iss.Rule, "annotation") {
					found = true
				}
			}
			if !found {
				t.Errorf("%s /F=%v: CheckPDFA missed the non-printable annotation", level, fv)
			}
		}
	}
}

// PDF/A-1 forbids transparency anywhere, including annotation appearance
// streams such as the translucent Multiply highlight.
func TestReviewExportPDFA1AnnotationTransparency(t *testing.T) {
	doc, p := reviewPDFADocWithFont(t, PDFA1b)
	p.AddHighlight(72, 60, 100, 14, "review", NoteOptions{Color: RGB(255, 240, 120)})
	r := NewReaderOrFail(t, docBytes(t, doc))
	found := false
	for _, iss := range r.CheckPDFA(PDFA1b) {
		if strings.Contains(iss.Rule, "transparency") {
			found = true
		}
	}
	if !found {
		t.Errorf("CheckPDFA(PDFA1b) missed the translucent highlight appearance")
	}

	// The converter must therefore not emit those highlights for PDF/A-1.
	in, ocr := reviewLowConfidenceScan(t)
	out, rep, err := ConvertScannedBytes(in, ScanConvertOptions{
		OCR: ocr, DPI: 72, Workers: 1, PDFA: PDFA1b, HighlightLowConfidence: true, ReviewConfidence: 0.5,
		NoDeskew: true, NoAutoRotate: true, NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes(PDFA1b+highlights): %v", err)
	}
	if !rep.PDFAVerified {
		t.Errorf("PDFAVerified = false")
	}
	if n := reviewCountAnnots(t, out, "Highlight"); n != 0 {
		t.Errorf("PDF/A-1b output still carries translucent /Highlight annotations")
	}
	if len(rep.Pages) == 0 || !strings.Contains(strings.Join(rep.Pages[0].Warnings, "\n"), "highlights omitted") {
		t.Errorf("missing warning about omitted highlights: %v", rep.Pages[0].Warnings)
	}
	if issues := NewReaderOrFail(t, out).CheckPDFA(PDFA1b); len(issues) != 0 {
		t.Errorf("CheckPDFA(PDFA1b) on converter output: %v", issues)
	}

	// PDF/A-2b allows transparency, so the highlights stay.
	out2, _, err := ConvertScannedBytes(in, ScanConvertOptions{
		OCR: ocr, DPI: 72, Workers: 1, PDFA: PDFA2b, HighlightLowConfidence: true, ReviewConfidence: 0.5,
		NoDeskew: true, NoAutoRotate: true, NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes(PDFA2b+highlights): %v", err)
	}
	if reviewCountAnnots(t, out2, "Highlight") == 0 {
		t.Errorf("PDF/A-2b output lost its review highlights")
	}
}

// Encryption is forbidden by every PDF/A part, so an encrypted output must not
// be reported as verified PDF/A.
func TestReviewExportPDFAWithOutputEncryption(t *testing.T) {
	in, ocr := reviewLowConfidenceScan(t)
	enc := &ScanEncryptionOptions{OwnerPassword: "own", Permissions: AllowAll, Method: AES256}
	_, _, err := ConvertScannedBytes(in, ScanConvertOptions{
		OCR: ocr, DPI: 72, Workers: 1, PDFA: PDFA2b, OutputEncryption: enc,
		NoDeskew: true, NoAutoRotate: true, NoVerticalMargins: true,
	})
	if err == nil {
		t.Fatalf("PDF/A-2b + OutputEncryption succeeded; output is encrypted and cannot be PDF/A")
	}

	out, rep, err := ConvertScannedBytes(in, ScanConvertOptions{
		OCR: ocr, DPI: 72, Workers: 1, PDFA: PDFA2b, OutputEncryption: enc, BestEffort: true,
		NoDeskew: true, NoAutoRotate: true, NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("BestEffort PDF/A-2b + OutputEncryption: %v", err)
	}
	if !rep.Encrypted {
		t.Fatalf("output not encrypted")
	}
	if rep.PDFAVerified {
		t.Errorf("report claims PDFAVerified for an encrypted file")
	}
	r, err := NewReaderPassword(out, "own")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.CheckPDFA(PDFA2b)) == 0 {
		t.Errorf("CheckPDFA accepted an encrypted file")
	}
}

// reviewLowConfidenceScan builds a one-page synthetic scan whose OCR result
// contains low-confidence words and a URL.
func reviewLowConfidenceScan(t *testing.T) ([]byte, *mockLayoutOCR) {
	t.Helper()
	const imgW, imgH = 600, 800
	words := makeLineWords(1, 1, 1, 80, 20, 60, "ARCHIVAL", "RECORD", "2026")
	words = append(words, makeLineWords(2, 1, 1, 200, 14, 60, "Visit", "https://example.com/x", "now")...)
	for i := range words {
		if i%3 == 0 {
			words[i].Confidence = 0.3
		}
	}
	img := makeSyntheticScanPage(imgW, imgH, words)
	pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img}, PageSize{W: imgW, H: imgH})
	return pdfBytes, &mockLayoutOCR{fn: func(im image.Image) OCRPageLayout {
		return OCRPageLayout{Words: scaleMockWords(words, im, imgW, imgH)}
	}}
}

func reviewCountAnnots(t *testing.T, pdf []byte, subtype string) int {
	t.Helper()
	r := NewReaderOrFail(t, pdf)
	n := 0
	for pg := range r.pages {
		annots, _ := r.resolve(r.pages[pg].dict["Annots"]).(Array)
		for _, a := range annots {
			if ad, ok := r.resolve(a).(Dict); ok && r.resolve(ad["Subtype"]) == Name(subtype) {
				n++
			}
		}
	}
	return n
}

const nasty = "A<b>&c\"d'e]]>f\x00g\x01h\x0bi\x1fj\xff\xfek\xed\xa0\x80l￾m￿<!--n-->o<![CDATA[p]]>q &amp; javascript:alert(1) file:///etc/passwd http://evil.com/\"><script>x</script> =cmd|'/C calc'!A0"

func nastyReport() *ScanConvertReport {
	s := nasty
	return &ScanConvertReport{
		TotalPages: 2,
		Pages: []PageConvertReport{{
			Page: 0, DetectedScript: s,
			Blocks: []ConvertedBlock{
				{Role: "H1", Text: s, X: 72, Y: 80, W: 300, H: 20, Lines: 1, ColorHex: s, Align: s},
				{Role: s, Text: s, X: 72, Y: 120, W: 300, H: 20, Lines: 1, Bold: true, Italic: true, ColorHex: "FF0000"},
				{Role: "P", Text: s + " see [1] and www.example.com/" + s + " mailto:a@b.com " + s, X: 72, Y: 160, W: 300, H: 20, Lines: 1},
				{Role: "LI", Text: "• " + s, X: 72, Y: 200, W: 300, H: 20, Lines: 1},
				{Role: "Formula", Text: s, X: 72, Y: 240, W: 300, H: 20, Lines: 1},
				{Role: "Caption", Text: "Figure 1: " + s, X: 72, Y: 600, W: 300, H: 20, Lines: 1},
				{Role: "Footnote", Text: "1 " + s, X: 72, Y: 700, W: 300, H: 20, Lines: 1},
			},
			TablesDetail: []ConvertedTable{{X: 72, Y: 300, W: 300, H: 100, NumRows: 2, NumCols: 2,
				Rows:  [][]string{{s, "=1+1"}, {"@SUM(A1)", s}},
				Spans: []TableCellSpan{{Row: 0, Col: 0, RowSpan: 1, ColSpan: 1, Text: s, IsHeader: true}, {Row: 0, Col: 1, RowSpan: 1, ColSpan: 1, Text: "=1+1"}, {Row: 1, Col: 0, RowSpan: 1, ColSpan: 1, Text: "@SUM(A1)"}, {Row: 1, Col: 1, RowSpan: 1, ColSpan: 1, Text: s}}}},
			KeyValues:          []ConvertedKeyValue{{Key: s, Value: s}},
			LowConfidenceWords: []LowConfidenceWord{{Text: s, Confidence: 0.2, X: 72, Y: 80, W: 30, H: 10}},
			Barcodes:           []ConvertedBarcode{{Format: s, Value: s}},
			Formulas:           []ConvertedFormula{{Text: s, LaTeX: s, X: 72, Y: 240, W: 300, H: 20}},
			Footnotes:          []ConvertedFootnote{{Marker: "1", Text: s, BlockIndex: 6, RefBlockIndex: 2}, {Marker: s, Text: s, BlockIndex: 6, RefBlockIndex: 2}},
			Captions:           []ConvertedCaption{{Kind: s, Label: s, Text: s, TargetIndex: 0, BlockIndex: 5}},
			FiguresDetail:      []ConvertedFigure{{Page: 0, Index: 0, X: 72, Y: 450, W: 100, H: 100, PixelW: 10, PixelH: 10, Caption: s, AltText: s, PNG: []byte("\x89PNG\r\n\x1a\nbogus")}},
			ToCEntries:         []ConvertedToCEntry{{Title: s, PageLabel: s, TargetPage: 1}},
			Words:              []ConvertedWord{{Text: s, X: 72, Y: 80, W: 30, H: 10, Confidence: 0.9}, {Text: s, X: 110, Y: 80, W: 30, H: 10, Confidence: 0.5}},
			DiagonalTexts:      []ConvertedDiagonalText{{Text: s, AngleDeg: 45, X: 10, Y: 10, W: 10, H: 10}},
			Warnings:           []string{s},
		}, {Page: 1, Blocks: []ConvertedBlock{{Role: "P", Text: s, X: 72, Y: 80, W: 300, H: 20, Lines: 1}}}},
		Warnings: []string{s},
	}
}

func checkXMLWellFormed(t *testing.T, name string, raw []byte) {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = true
	for {
		if _, err := dec.Token(); err != nil {
			if err == io.EOF {
				return
			}
			off := int(dec.InputOffset())
			lo, hi := off-150, off+50
			if lo < 0 {
				lo = 0
			}
			if hi > len(raw) {
				hi = len(raw)
			}
			t.Errorf("%s: invalid XML: %v near %q", name, err, raw[lo:hi])
			return
		}
	}
}

func checkZip(t *testing.T, name string, data []byte) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	seen := map[string]bool{}
	for _, f := range zr.File {
		if seen[f.Name] {
			t.Errorf("%s: duplicate %s", name, f.Name)
		}
		seen[f.Name] = true
		rc, _ := f.Open()
		raw, _ := io.ReadAll(rc)
		rc.Close()
		if strings.HasSuffix(f.Name, ".xml") || strings.HasSuffix(f.Name, ".rels") || strings.HasSuffix(f.Name, ".xhtml") || strings.HasSuffix(f.Name, ".opf") || strings.HasSuffix(f.Name, ".ncx") {
			checkXMLWellFormed(t, name+":"+f.Name, raw)
		}
	}
}
