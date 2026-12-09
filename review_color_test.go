package gopdf

import (
	"strings"
	"testing"
)

// reviewColorHasIssue reports whether any issue's rule contains rule and its
// detail contains detail.
func reviewColorHasIssue(rules, details []string, rule, detail string) bool {
	for i := range rules {
		if strings.Contains(rules[i], rule) && strings.Contains(details[i], detail) {
			return true
		}
	}
	return false
}

func reviewColorPDFAIssues(r *Reader, level PDFAConformance) (rules, details []string) {
	for _, is := range r.CheckPDFA(level) {
		rules = append(rules, is.Rule)
		details = append(details, is.Detail)
	}
	return rules, details
}

func reviewColorPDFXIssues(r *Reader, level PDFXConformance) (rules, details []string) {
	for _, is := range r.CheckPDFX(level) {
		rules = append(rules, is.Rule)
		details = append(details, is.Detail)
	}
	return rules, details
}

// TestReviewColorPDFAChecksNestedResources verifies that CheckPDFA applies
// its font and transparency rules to what a page draws through a Form
// XObject, a tiling pattern and an annotation appearance stream, not only to
// the page's own /Resources. A page whose content is a single form (the shape
// imposition and overlay tools produce) used to pass with an unembedded font
// and a 50% constant alpha inside the form.
func TestReviewColorPDFAChecksNestedResources(t *testing.T) {
	raw := auditPDF(map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R >>",
		2:  "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /XObject << /Fm 5 0 R >> /Pattern << /P1 8 0 R >> >> /Contents 4 0 R /Annots [10 0 R] >>",
		4:  auditStream("", "/Fm Do /Pattern cs /P1 scn 0 0 10 10 re f"),
		5:  auditStream("/Type /XObject /Subtype /Form /BBox [0 0 100 100] /Resources << /Font << /F1 6 0 R >> /ExtGState << /G 7 0 R >> >>", "/G gs BT /F1 12 Tf (x) Tj ET"),
		6:  "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		7:  "<< /Type /ExtGState /ca 0.5 >>",
		8:  auditStream("/Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 10 10] /XStep 10 /YStep 10 /Resources << /Font << /F2 9 0 R >> >>", "BT /F2 8 Tf (p) Tj ET"),
		9:  "<< /Type /Font /Subtype /Type1 /BaseFont /Courier >>",
		10: "<< /Type /Annot /Subtype /FreeText /Rect [0 0 50 20] /F 4 /AP << /N 11 0 R >> >>",
		11: auditStream("/Type /XObject /Subtype /Form /BBox [0 0 50 20] /Resources << /Font << /Helv 12 0 R >> >>", "BT /Helv 10 Tf (a) Tj ET"),
		12: "<< /Type /Font /Subtype /Type1 /BaseFont /Times-Roman >>",
	})
	r := NewReaderOrFail(t, raw)
	rules, details := reviewColorPDFAIssues(r, PDFA1b)
	for _, want := range []struct{ rule, detail string }{
		{"every font must be embedded", "Helvetica"},
		{"every font must be embedded", "Courier"},
		{"every font must be embedded", "Times-Roman"},
		{"PDF/A-1 forbids transparency", "ca=0.5"},
	} {
		if !reviewColorHasIssue(rules, details, want.rule, want.detail) {
			t.Errorf("CheckPDFA(1B) missed %q (%s); got rules %q details %q", want.rule, want.detail, rules, details)
		}
	}
}

// TestReviewColorPDFASetOCGStateForbiddenInPart2 verifies that a SetOCGState
// action is reported for PDF/A-2b: ISO 19005-2 §6.6.1 lists SetOCGState among
// the actions that shall not be permitted (as ISO 19005-3 does). Only
// ISO 19005-4 permits it.
func TestReviewColorPDFASetOCGStateForbiddenInPart2(t *testing.T) {
	raw := auditPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R /OpenAction << /S /SetOCGState /State [/ON] >> >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Contents 4 0 R >>",
		4: auditStream("", ""),
	})
	r := NewReaderOrFail(t, raw)
	for _, level := range []PDFAConformance{PDFA1b, PDFA2b, PDFA3b} {
		rules, details := reviewColorPDFAIssues(r, level)
		if !reviewColorHasIssue(rules, details, "must not act on being opened", "SetOCGState") {
			t.Errorf("CheckPDFA(%s) accepted a SetOCGState open action; got %q", level, rules)
		}
	}
	rules, details := reviewColorPDFAIssues(r, PDFA4)
	if reviewColorHasIssue(rules, details, "must not act on being opened", "SetOCGState") {
		t.Errorf("CheckPDFA(4) rejected a SetOCGState open action, which ISO 19005-4 permits")
	}
}

// TestReviewColorPDFXTrimBoxInsideBleedAndMedia verifies that CheckPDFX
// reports a TrimBox or ArtBox that extends past the BleedBox (or the MediaBox
// when there is no BleedBox), which ISO 15930 forbids, and accepts properly
// nested boxes.
func TestReviewColorPDFXTrimBoxInsideBleedAndMedia(t *testing.T) {
	page := func(boxes string) *Reader {
		return NewReaderOrFail(t, auditPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] " + boxes + " /Contents 4 0 R >>",
			4: auditStream("", ""),
		}))
	}
	for _, c := range []struct {
		boxes, rule string
	}{
		{"/BleedBox [10 10 90 90] /TrimBox [5 20 80 80]", "TrimBox exceeds BleedBox"},
		{"/TrimBox [0 0 200 200]", "TrimBox exceeds MediaBox"},
		{"/BleedBox [10 10 90 90] /ArtBox [20 20 95 80]", "ArtBox exceeds BleedBox"},
	} {
		rules, details := reviewColorPDFXIssues(page(c.boxes), PDFX4)
		if !reviewColorHasIssue(rules, details, c.rule, "") {
			t.Errorf("%s: CheckPDFX missed %q; got %q", c.boxes, c.rule, rules)
		}
	}
	rules, details := reviewColorPDFXIssues(page("/BleedBox [5 5 95 95] /TrimBox [10 10 90 90]"), PDFX4)
	if reviewColorHasIssue(rules, details, "exceeds", "") {
		t.Errorf("CheckPDFX rejected properly nested boxes: %q", rules)
	}
}

// TestReviewColorPDFXChecksPatternContent verifies that CheckPDFX applies its
// font and transparency rules inside a tiling pattern's cell, as it already
// does inside Form XObjects.
func TestReviewColorPDFXChecksPatternContent(t *testing.T) {
	raw := auditPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /TrimBox [0 0 100 100] /Resources << /Pattern << /P1 5 0 R >> >> /Contents 4 0 R >>",
		4: auditStream("", "/Pattern cs /P1 scn 0 0 100 100 re f"),
		5: auditStream("/Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 10 10] /XStep 10 /YStep 10 /Resources << /Font << /F1 6 0 R >> /ExtGState << /G 7 0 R >> >>", "/G gs 0 1 0 rg BT /F1 8 Tf (p) Tj ET"),
		6: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		7: "<< /Type /ExtGState /CA 0.25 >>",
	})
	r := NewReaderOrFail(t, raw)
	rules, details := reviewColorPDFXIssues(r, PDFX1a)
	for _, want := range []struct{ rule, detail string }{
		{"unembedded font", "Pattern /P1"},
		{"transparency forbidden", "CA=0.25"},
		{"RGB forbidden in PDF/X-1a", "Pattern /P1"},
	} {
		if !reviewColorHasIssue(rules, details, want.rule, want.detail) {
			t.Errorf("CheckPDFX(1a) missed %q (%s); got rules %q details %q", want.rule, want.detail, rules, details)
		}
	}
}

// TestReviewColorPDFX1aInlineImageRGB verifies that CheckPDFX(1a) reports an
// inline image in DeviceRGB (abbreviated /CS /RGB), which PDF/X-1a forbids
// as it does rg and RGB image XObjects.
func TestReviewColorPDFX1aInlineImageRGB(t *testing.T) {
	for _, c := range []struct{ res, content string }{
		{"", "q 10 0 0 10 0 0 cm BI /W 1 /H 1 /CS /RGB /BPC 8 ID \xff\x00\x00 EI Q"},
	} {
		raw := auditPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /TrimBox [0 0 100 100] /Resources << " + c.res + " >> /Contents 4 0 R >>",
			4: auditStream("", c.content),
		})
		rules, details := reviewColorPDFXIssues(NewReaderOrFail(t, raw), PDFX1a)
		if !reviewColorHasIssue(rules, details, "forbidden in PDF/X-1a", "inline image") {
			t.Errorf("%q: CheckPDFX(1a) accepted an RGB inline image; got %q", c.content, rules)
		}
	}
	// A CMYK inline image is fine.
	raw := auditPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /TrimBox [0 0 100 100] /Contents 4 0 R >>",
		4: auditStream("", "q 10 0 0 10 0 0 cm BI /W 1 /H 1 /CS /CMYK /BPC 8 ID \x00\x00\x00\xff EI Q"),
	})
	rules, details := reviewColorPDFXIssues(NewReaderOrFail(t, raw), PDFX1a)
	if reviewColorHasIssue(rules, details, "forbidden in PDF/X-1a", "inline image") {
		t.Errorf("CheckPDFX(1a) rejected a CMYK inline image: %q", rules)
	}
}
