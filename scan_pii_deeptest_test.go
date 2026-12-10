package gopdf

import (
	"strings"
	"testing"
)

// Regression tests for PII that a line break or an OCR split runs through.
// Before, each of these was left in clear: in the report and every export
// built from it, in the pixels of a searchable scan, and (pseudonymized) in
// the page itself.

var deepTestPIIOpts = PIIRedactOptions{BuiltinTypes: []string{"all"}, Patterns: []string{`(?i)zephyrus`}}

func TestScanPIIScrubAcrossLineBreaks(t *testing.T) {
	cfg := resolvePIIScrubConfigTolerant(deepTestPIIOpts)
	for _, tc := range []struct{ in, gone string }{
		{"call 555-321- 7788 tomorrow", "7788"},    // report block: the break became a space
		{"call 555-321-\n7788 tomorrow", "7788"},   // page text: the break as written
		{"SSN 321-54- 9876 on file", "9876"},       // SSN, same shape
		{"project Zephy- rus is secret", "rus is"}, // hyphenated word, hyphen dropped
	} {
		out, n := scrubPIIString(tc.in, cfg, nil, "[X]")
		if n == 0 || strings.Contains(out, tc.gone) {
			t.Errorf("scrubPIIString(%q) = %q (%d), still holds %q", tc.in, out, n, tc.gone)
		}
	}
	// No break, nothing joined: a range and an ordinary hyphen are left alone.
	for _, in := range []string{"pages 10 - 12", "well-known fact", "x- y"} {
		if out, n := scrubPIIString(in, cfg, nil, "[X]"); n != 0 {
			t.Errorf("scrubPIIString(%q) = %q, want unchanged", in, out)
		}
	}
}

func TestScanPIIReportScrubJoinsOCRSplitTokens(t *testing.T) {
	rep := &ScanConvertReport{Pages: []PageConvertReport{{
		Blocks: []ConvertedBlock{{Text: "Please call 555-321- 7788 or mail alice@corp.example"}},
		Words: []ConvertedWord{
			{Text: "Smith", X: 95.3, Y: 434.6, W: 26.9, H: 8.4},
			{Text: "alice", X: 228.5, Y: 434.9, W: 21.4, H: 8.2},
			{Text: "@corp.example", X: 251.8, Y: 434.6, W: 75.4, H: 10.6},
			{Text: "Bob", X: 330.5, Y: 434.6, W: 18.5, H: 8.2},
		},
	}}}
	out, _ := scrubScanConvertReportPII(rep, deepTestPIIOpts)
	pg := out.Pages[0]
	if b := pg.Blocks[0].Text; strings.Contains(b, "7788") || strings.Contains(b, "alice") {
		t.Errorf("block text = %q", b)
	}
	for _, w := range pg.Words {
		if strings.Contains(w.Text, "alice") || strings.Contains(w.Text, "corp.example") {
			t.Errorf("word %q survived", w.Text)
		}
	}
	if pg.Words[0].Text != "Smith" || pg.Words[3].Text != "Bob" {
		t.Errorf("neighbours changed: %q, %q", pg.Words[0].Text, pg.Words[3].Text)
	}

	// The pixel areas of a searchable scan cover both halves of the split.
	areas := collectPIIRedactAreasFromReport(rep, deepTestPIIOpts)
	covered := func(x float64) bool {
		for _, a := range areas {
			if x >= a.x && x <= a.x+a.w {
				return true
			}
		}
		return false
	}
	if !covered(230) || !covered(320) || covered(100) {
		t.Errorf("scrub areas %+v: want alice and @corp.example covered, Smith not", areas)
	}
}

func TestScanPIIPseudonymReportAcrossLineBreak(t *testing.T) {
	rep := &ScanConvertReport{Pages: []PageConvertReport{{
		Blocks: []ConvertedBlock{{Text: "Please call the office at 555-321- 7788 tomorrow."}},
		Words: []ConvertedWord{
			{Text: "at", X: 173.8, Y: 252, W: 9.4, H: 8.2},
			{Text: "555-321-", X: 187.2, Y: 251.5, W: 46.8, H: 8.6},
			{Text: "7788", X: 60.5, Y: 271.4, W: 25.7, H: 8.6},
			{Text: "tomorrow", X: 90.2, Y: 271.9, W: 49.4, H: 8.2},
		},
	}}}
	replacePseudonymsInReport(rep, map[string]string{"[PHONE_1]": "555-321-7788"})
	pg := rep.Pages[0]
	if b := pg.Blocks[0].Text; strings.Contains(b, "7788") || !strings.Contains(b, "[PHONE_1]") {
		t.Errorf("block text = %q", b)
	}
	for _, w := range pg.Words {
		if strings.Contains(w.Text, "7788") || strings.Contains(w.Text, "555-321") {
			t.Errorf("word %q survived", w.Text)
		}
	}
}

func TestScanPIIPseudonymizePDFAcrossLineBreak(t *testing.T) {
	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 11)
	p.Text(60, 80, "Please call the office at 555-321-")
	p.Text(60, 94, "7788 tomorrow morning for details.")
	p.Text(60, 108, "Spare line, then 555-111-2222 on one line.")
	out, tokMap, n, err := applyPIIPseudonymizationToPDFBytes(docBytes(t, doc), PIIPseudonymizeOptions{BuiltinTypes: []string{"phone"}})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range tokMap {
		if v == "555-321-7788" {
			found = true
		}
	}
	if !found || n < 2 {
		t.Fatalf("token map %v (count %d): the line-split number was not found", tokMap, n)
	}
	txt, err := NewReaderOrFail(t, out).PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(txt, "7788") || strings.Contains(txt, "2222") {
		t.Errorf("page text still holds a number:\n%s", txt)
	}
}

func TestScanMetadataStripRefusedWithConformance(t *testing.T) {
	strip := &PIIRedactOptions{BuiltinTypes: []string{"ssn"}, StripMetadata: true}
	for _, opts := range []ScanConvertOptions{
		{RedactPII: strip, PDFA: PDFA2b},
		{RedactPII: strip, PDFUA: true},
		{PseudonymizePII: &PIIPseudonymizeOptions{StripMetadata: true}, PDFUA2: true},
	} {
		if err := checkMetadataStripConformance(opts); err == nil {
			t.Errorf("%+v: want a refusal", opts)
		}
	}
	for _, opts := range []ScanConvertOptions{
		{RedactPII: strip},
		{RedactPII: &PIIRedactOptions{BuiltinTypes: []string{"ssn"}}, PDFA: PDFA2b, PDFUA: true},
	} {
		if err := checkMetadataStripConformance(opts); err != nil {
			t.Errorf("unexpected refusal: %v", err)
		}
	}
}
