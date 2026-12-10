package gopdf

import (
	"bytes"
	"math"
	"strings"
	"testing"
)

func TestScanExportRichCleanOCRProse(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "TypographicLigatures",
			in:   "ef\uFB01cient \uFB02ow of o\uFB03ce \uFB00ects, wa\uFB04e, \uFB05yle, \uFB06andard",
			want: "efficient flow of office ffects, waffle, style, standard",
		},
		{
			name: "WrappedHyphenLF",
			in:   "This docu-\nment shows conver-\nsion.",
			want: "This document shows conversion.",
		},
		{
			name: "WrappedHyphenCRLF",
			in:   "in-\r\nformation",
			want: "information",
		},
		{
			name: "SoftHyphen",
			in:   "auto\u00ADmatic and docu\u00AD\nment",
			want: "automatic and document",
		},
		{
			name: "LigatureInsideWrappedWord",
			in:   "ef\uFB01-\nciency",
			want: "efficiency",
		},
		{
			name: "PreserveInlineCompounds",
			in:   "A well-known end-to-end pipeline.",
			want: "A well-known end-to-end pipeline.",
		},
		{
			name: "PreserveCapitalizedCodeAcrossNewline",
			in:   "Compliant with ISO-\n32000 specification.",
			want: "Compliant with ISO-\n32000 specification.",
		},
		{
			name: "PreserveParagraphBreakAfterHyphen",
			in:   "semi-\n\nfinal",
			want: "semi-\n\nfinal",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := cleanOCRProseText(tc.in)
			if got != tc.want {
				t.Errorf("cleanOCRProseText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// Test joinWrappedLineTexts across paragraph lines.
	joined := joinWrappedLineTexts([]string{
		"The conver-",
		"sion of ef\uFB01-",
		"cient well-known",
		"ISO-",
		"32000 \uFB02ows.",
	})
	wantJoined := "The conversion of efficient well-known ISO- 32000 flows."
	if joined != wantJoined {
		t.Errorf("joinWrappedLineTexts = %q, want %q", joined, wantJoined)
	}
}

func TestScanExportRichLowConfidenceAndHighlights(t *testing.T) {
	mkAW := func(text string, x0, y0, x1, y1 int, conf float64) analyzedWord {
		return analyzedWord{
			raw: OCRLayoutWord{
				OCRWord: OCRWord{
					Text:       text,
					X:          x0,
					Y:          y0,
					W:          x1 - x0 + 1,
					H:          y1 - y0 + 1,
					Confidence: conf,
				},
			},
			text:  text,
			inkX0: x0,
			inkY0: y0,
			inkX1: x1,
			inkY1: y1,
		}
	}

	// Image is 1200x1600 px mapping to 600x800 pt (scaleX = 0.5, scaleY = 0.5).
	words := []analyzedWord{
		mkAW("Reliable", 100, 100, 200, 120, 0.96),   // above threshold -> skip
		mkAW("Unscored", 220, 100, 300, 120, 0.0),    // conf == 0 -> skip
		mkAW("Blurry2", 300, 200, 399, 229, 0.42),    // row 2, right
		mkAW("Smudged", 100, 198, 199, 227, 0.58),    // row 2, left (should sort before Blurry2!)
		mkAW("FaintTop", 120, 80, 219, 109, 0.64),    // row 1 (should sort first!)
		mkAW("Borderline", 100, 300, 200, 320, 0.65), // == default 0.65 -> skip
	}

	low := collectLowConfidenceWords(words, 1200, 1600, 600, 800, 0) // default threshold 0.65
	if len(low) != 3 {
		t.Fatalf("expected 3 low-confidence words, got %d: %+v", len(low), low)
	}
	if low[0].Text != "FaintTop" || low[1].Text != "Smudged" || low[2].Text != "Blurry2" {
		t.Fatalf("unexpected sort order: %+v", low)
	}
	// Check exact top-left PDF point coordinates for FaintTop: [120..219]x[80..109] * 0.5 -> X=60, Y=40, W=50, H=15.
	if math.Abs(low[0].X-60) > 1e-6 || math.Abs(low[0].Y-40) > 1e-6 ||
		math.Abs(low[0].W-50) > 1e-6 || math.Abs(low[0].H-15) > 1e-6 {
		t.Fatalf("unexpected rect for FaintTop: %+v", low[0])
	}

	// Emit highlights onto a PDF page and verify round-trip read-back via Reader.Annotations(0).
	doc := New()
	p := doc.AddPageSize(PageSize{W: 600, H: 800})
	emitLowConfidenceHighlights(p, low)

	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo failed: %v", err)
	}
	r, err := NewReader(buf.Bytes())
	if err != nil {
		t.Fatalf("NewReader failed: %v", err)
	}
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatalf("Annotations(0) failed: %v", err)
	}
	if len(annots) != 3 {
		t.Fatalf("expected 3 highlight annotations, got %d: %+v", len(annots), annots)
	}

	wantNotes := []string{
		"Low OCR confidence (64%): FaintTop",
		"Low OCR confidence (58%): Smudged",
		"Low OCR confidence (42%): Blurry2",
	}
	for i, a := range annots {
		if a.Type != AnnotHighlight {
			t.Errorf("annot[%d].Type = %q, want %q", i, a.Type, AnnotHighlight)
		}
		if a.Author != "scan2pdf" {
			t.Errorf("annot[%d].Author = %q, want scan2pdf", i, a.Author)
		}
		if a.Contents != wantNotes[i] {
			t.Errorf("annot[%d].Contents = %q, want %q", i, a.Contents, wantNotes[i])
		}
		if a.Color == nil || a.Color.R != 255 || a.Color.G != 240 || a.Color.B != 120 {
			t.Errorf("annot[%d].Color = %+v, want RGB(255,240,120)", i, a.Color)
		}
	}
	// Verify first highlight rectangle matches FaintTop [60, 40, 110, 55].
	wantRect := [4]float64{60, 40, 110, 55}
	for k := 0; k < 4; k++ {
		if math.Abs(annots[0].Rect[k]-wantRect[k]) > 0.5 {
			t.Errorf("annot[0].Rect = %v, want ~%v", annots[0].Rect, wantRect)
			break
		}
	}
}

func TestScanExportRichHTML(t *testing.T) {
	// Build a 3-page ScanConvertReport with:
	// - Repeating running header ("Acme Corp — Page N") and footer ("Confidential N") on all 3 pages
	// - Page 0: H1 with HTML special chars (<>&"), paragraph with ligatures, wrapped hyphen, URL & email,
	//           bullet list (2 consecutive LI blocks), spanned table (ColSpan=2 header, RowSpan=2 body cell),
	//           and cross-page split paragraph ending mid-sentence ("This paragraph con-")
	// - Page 1: continuation paragraph ("tinues cleanly across pages.") + start of multi-page table
	// - Page 2: continuation of multi-page table (with repeated header row that should be deduplicated)
	report := &ScanConvertReport{
		TotalPages: 3,
		Pages: []PageConvertReport{
			{
				Page: 0,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Acme Corp — Page 1", X: 72, Y: 28, W: 160, H: 12, FontSize: 9, Lines: 1},
					{Role: "H1", Text: `Q1 "Alpha & Beta" <Report>`, X: 72, Y: 90, W: 300, H: 20, FontSize: 18, Lines: 1},
					{Role: "P", Text: "Visit https://example.com/docs or email info@example.com for ef\uFB01cient docu-\nment details.", X: 72, Y: 130, W: 440, H: 28, FontSize: 11, Lines: 2},
					{Role: "LI", Text: "• First item with <script>alert(1)</script>", X: 84, Y: 175, W: 300, H: 14, FontSize: 11, Lines: 1},
					{Role: "LI", Text: "• Second item with www.example.org", X: 84, Y: 195, W: 300, H: 14, FontSize: 11, Lines: 1},
					{Role: "TH", Text: "Summary", X: 72, Y: 240, W: 200, H: 16, FontSize: 10, Lines: 1, InTable: true},
					{Role: "P", Text: "This paragraph con-", X: 72, Y: 620, W: 400, H: 14, FontSize: 11, Lines: 1},
					{Role: "P", Text: "Confidential 1", X: 72, Y: 740, W: 120, H: 12, FontSize: 9, Lines: 1},
				},
				TablesDetail: []ConvertedTable{
					{
						X: 72, Y: 230, W: 360, H: 100, NumRows: 3, NumCols: 3,
						ColBounds: [][2]float64{{72, 192}, {192, 312}, {312, 432}},
						Rows: [][]string{
							{"Summary", "", "Total"},
							{"Core", "Item A", "$10"},
							{"", "Item B", "$20"},
						},
					},
				},
			},
			{
				Page: 1,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Acme Corp — Page 2", X: 72, Y: 28, W: 160, H: 12, FontSize: 9, Lines: 1},
					{Role: "P", Text: "tinues cleanly across pages.", X: 72, Y: 90, W: 300, H: 14, FontSize: 11, Lines: 1},
					{Role: "P", Text: "Confidential 2", X: 72, Y: 740, W: 120, H: 12, FontSize: 9, Lines: 1},
				},
				TablesDetail: []ConvertedTable{
					{
						X: 72, Y: 480, W: 300, H: 200, NumRows: 2, NumCols: 2,
						ColBounds: [][2]float64{{72, 222}, {222, 372}},
						Rows: [][]string{
							{"Region", "Sales"},
							{"North", "$100"},
						},
					},
				},
			},
			{
				Page: 2,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Acme Corp — Page 3", X: 72, Y: 28, W: 160, H: 12, FontSize: 9, Lines: 1},
					{Role: "P", Text: "Confidential 3", X: 72, Y: 740, W: 120, H: 12, FontSize: 9, Lines: 1},
				},
				TablesDetail: []ConvertedTable{
					{
						X: 72, Y: 90, W: 300, H: 120, NumRows: 2, NumCols: 2,
						ColBounds: [][2]float64{{72, 222}, {222, 372}},
						Rows: [][]string{
							{"Region", "Sales"},
							{"South", "$250"},
						},
					},
				},
			},
		},
	}

	pageTableSpans := map[int]map[int][]TableCellSpan{
		0: {
			0: {
				{Row: 0, Col: 0, RowSpan: 1, ColSpan: 2, Text: "Summary", IsHeader: true},
				{Row: 0, Col: 2, RowSpan: 1, ColSpan: 1, Text: "Total", IsHeader: true},
				{Row: 1, Col: 0, RowSpan: 2, ColSpan: 1, Text: "Core", IsHeader: false},
				{Row: 1, Col: 1, RowSpan: 1, ColSpan: 1, Text: "Item A", IsHeader: false},
				{Row: 1, Col: 2, RowSpan: 1, ColSpan: 1, Text: "$10", IsHeader: false},
				{Row: 2, Col: 1, RowSpan: 1, ColSpan: 1, Text: "Item B", IsHeader: false},
				{Row: 2, Col: 2, RowSpan: 1, ColSpan: 1, Text: "$20", IsHeader: false},
			},
		},
	}

	out := renderReportHTML(report, pageTableSpans)

	// 1. Valid standalone HTML5 skeleton.
	for _, want := range []string{
		"<!DOCTYPE html>",
		"<html",
		"<head>",
		"<style>",
		"<body>",
		"</body>",
		"</html>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("HTML missing %q:\n%s", want, out)
		}
	}

	// 2. Proper HTML escaping of <, >, &, " (zero unescaped <script>).
	if strings.Contains(out, "<script>") {
		t.Fatalf("HTML contains unescaped <script> tag:\n%s", out)
	}
	wantH1 := `<h1>Q1 &#34;Alpha &amp; Beta&#34; &lt;Report&gt;</h1>`
	if !strings.Contains(out, wantH1) {
		t.Errorf("expected escaped H1 %s in:\n%s", wantH1, out)
	}
	if !strings.Contains(out, `&lt;script&gt;alert(1)&lt;/script&gt;`) {
		t.Errorf("expected escaped script text in list item:\n%s", out)
	}

	// 3. Ligature + wrapped hyphen cleanup and clickable URL/email links.
	if !strings.Contains(out, `<a href="https://example.com/docs">https://example.com/docs</a>`) {
		t.Errorf("expected clickable https link:\n%s", out)
	}
	if !strings.Contains(out, `<a href="mailto:info@example.com">info@example.com</a>`) {
		t.Errorf("expected clickable mailto link:\n%s", out)
	}
	if !strings.Contains(out, `<a href="https://www.example.org">www.example.org</a>`) {
		t.Errorf("expected clickable www link:\n%s", out)
	}
	if !strings.Contains(out, "efficient document details.") {
		t.Errorf("expected cleaned ligature and de-hyphenated text:\n%s", out)
	}

	// 4. Grouped <ul><li>...</li></ul>.
	if strings.Count(out, "<ul>") != 1 || strings.Count(out, "</ul>") != 1 || strings.Count(out, "<li>") != 2 {
		t.Errorf("expected 1 grouped <ul> with 2 <li> items:\n%s", out)
	}

	// 5. Spanned table attributes (<th colspan="2">, <td rowspan="2">).
	if !strings.Contains(out, `<th colspan="2">Summary</th>`) {
		t.Errorf("expected <th colspan=\"2\">Summary</th>:\n%s", out)
	}
	if !strings.Contains(out, `<td rowspan="2">Core</td>`) {
		t.Errorf("expected <td rowspan=\"2\">Core</td>:\n%s", out)
	}

	// 6. Running headers and footers omitted.
	if strings.Contains(out, "Acme Corp") || strings.Contains(out, "Confidential") {
		t.Errorf("running headers/footers should have been skipped:\n%s", out)
	}

	// 7. Cross-page stitched paragraph (de-hyphenated!).
	if !strings.Contains(out, "<p>This paragraph continues cleanly across pages.</p>") {
		t.Errorf("expected stitched cross-page paragraph:\n%s", out)
	}

	// 8. Multi-page merged table (header appears once, both North and South rows present).
	if strings.Count(out, "<th>Region</th>") != 1 {
		t.Errorf("expected merged multi-page table header 'Region' exactly once:\n%s", out)
	}
	if !strings.Contains(out, "<td>North</td><td>$100</td>") || !strings.Contains(out, "<td>South</td><td>$250</td>") {
		t.Errorf("expected merged multi-page table rows North and South:\n%s", out)
	}
}
