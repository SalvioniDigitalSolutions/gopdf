package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"strings"
	"testing"
)

func assertValidSpanPartition(t *testing.T, spans []TableCellSpan, nRows, nCols int) {
	t.Helper()
	grid := make([][]int, nRows)
	for r := 0; r < nRows; r++ {
		grid[r] = make([]int, nCols)
	}
	for i, sp := range spans {
		if sp.RowSpan < 1 || sp.ColSpan < 1 {
			t.Fatalf("span %d (%+v) has invalid span dimensions", i, sp)
		}
		if i > 0 {
			prev := spans[i-1]
			if sp.Row < prev.Row || (sp.Row == prev.Row && sp.Col <= prev.Col) {
				t.Fatalf("spans not in row-major order at %d: prev=%+v cur=%+v", i, prev, sp)
			}
		}
		if sp.IsHeader != (sp.Row == 0) {
			t.Fatalf("span %d (%+v) IsHeader=%v want %v", i, sp, sp.IsHeader, sp.Row == 0)
		}
		for rr := sp.Row; rr < sp.Row+sp.RowSpan; rr++ {
			for cc := sp.Col; cc < sp.Col+sp.ColSpan; cc++ {
				if rr < 0 || rr >= nRows || cc < 0 || cc >= nCols {
					t.Fatalf("span %+v out of bounds (%dx%d)", sp, nRows, nCols)
				}
				grid[rr][cc]++
				if grid[rr][cc] > 1 {
					t.Fatalf("overlap detected at (%d,%d) from span %+v", rr, cc, sp)
				}
			}
		}
	}
	for r := 0; r < nRows; r++ {
		for c := 0; c < nCols; c++ {
			if grid[r][c] != 1 {
				t.Fatalf("grid cell (%d,%d) covered %d times, want 1", r, c, grid[r][c])
			}
		}
	}
}

func TestScanRichTableCellSpans(t *testing.T) {
	t.Run("ColSpanHeaderAndRowSpanBodyWithPartialRules", func(t *testing.T) {
		// 4 rows x 3 cols table in 1:1 px=pt coordinates (scaleX=1, scaleY=1):
		// Cols: [50..150], [150..250], [250..350]
		// Rows: [100..130], [130..160], [160..190], [190..220]
		// Row 0: "Quarterly Metrics" spans Col 0..1 (x=70..220, no V rule between col 0|1 in row 0),
		//        "Notes" in Col 2 (V rule at x=250 covers rows 0..3).
		// Row 1..2: Col 0 has "Hardware" in Row 1 and "" in Row 2, with NO H rule crossing Col 0 at y=160
		//           (only a partial H rule across Col 1..2 from x=150..350 at y=160!).
		// Row 3: Full H rule at y=190 separates Row 2 from Row 3 ("Software" | "IDE" | "$200").
		tb := detectedTable{
			x0Pt: 50, y0Pt: 100, x1Pt: 350, y1Pt: 220,
			rows: 4, cols: 3,
			ColBounds: [][2]float64{{50, 150}, {150, 250}, {250, 350}},
			Cells: [][]string{
				{"Quarterly Metrics", "", "Notes"},
				{"Hardware", "Laptop", "$1200"},
				{"", "Mouse", "$40"},
				{"Software", "IDE", "$200"},
			},
		}

		sl := &structuralLines{
			w: 400, h: 300,
			hLines: []detectedRule{
				{x0: 50, y0: 100, x1: 350, y1: 100, thickness: 1, horizontal: true},  // top
				{x0: 50, y0: 130, x1: 350, y1: 130, thickness: 1, horizontal: true},  // below row 0
				{x0: 150, y0: 160, x1: 350, y1: 160, thickness: 1, horizontal: true}, // partial: cols 1..2 only
				{x0: 50, y0: 190, x1: 350, y1: 190, thickness: 1, horizontal: true},  // below row 2 (full)
				{x0: 50, y0: 220, x1: 350, y1: 220, thickness: 1, horizontal: true},  // bottom
			},
			vLines: []detectedRule{
				{x0: 50, y0: 100, x1: 50, y1: 220, thickness: 1},   // left outer
				{x0: 150, y0: 130, x1: 150, y1: 220, thickness: 1}, // col 0|1: starts at row 1 (omitted in row 0!)
				{x0: 250, y0: 100, x1: 250, y1: 220, thickness: 1}, // col 1|2: full height
				{x0: 350, y0: 100, x1: 350, y1: 220, thickness: 1}, // right outer
			},
		}

		makeLine := func(text string, x0, x1, y0, y1 float64) convLine {
			return convLine{
				spans:      []convSpan{{text: text, x0Pt: x0, x1Pt: x1}},
				x0Pt:       x0,
				x1Pt:       x1,
				y0Pt:       y0,
				y1Pt:       y1,
				baselinePt: y1 - 2,
				fontSizePt: 10,
			}
		}

		lines := []convLine{
			makeLine("Quarterly Metrics", 70, 225, 108, 122), // spans col 0 and >= 35% of col 1 (225 >= 185)
			makeLine("Notes", 270, 310, 108, 122),
			makeLine("Hardware", 60, 120, 138, 152),
			makeLine("Laptop", 160, 210, 138, 152),
			makeLine("$1200", 270, 320, 138, 152),
			makeLine("Mouse", 160, 205, 168, 182),
			makeLine("$40", 270, 300, 168, 182),
			makeLine("Software", 60, 120, 198, 212),
			makeLine("IDE", 160, 190, 198, 212),
			makeLine("$200", 270, 305, 198, 212),
		}

		spans := detectTableCellSpans(tb, lines, sl, 1.0, 1.0)
		assertValidSpanPartition(t, spans, 4, 3)

		byPos := make(map[[2]int]TableCellSpan, len(spans))
		for _, sp := range spans {
			byPos[[2]int{sp.Row, sp.Col}] = sp
		}

		hdr, ok := byPos[[2]int{0, 0}]
		if !ok || hdr.ColSpan != 2 || hdr.RowSpan != 1 || hdr.Text != "Quarterly Metrics" || !hdr.IsHeader {
			t.Fatalf("expected (0,0) ColSpan=2 RowSpan=1 header 'Quarterly Metrics', got ok=%v %+v", ok, hdr)
		}
		if _, covered := byPos[[2]int{0, 1}]; covered {
			t.Fatalf("expected (0,1) to be covered by ColSpan from (0,0)")
		}
		notes, ok := byPos[[2]int{0, 2}]
		if !ok || notes.ColSpan != 1 || notes.RowSpan != 1 || notes.Text != "Notes" {
			t.Fatalf("unexpected (0,2): %+v", notes)
		}

		hw, ok := byPos[[2]int{1, 0}]
		if !ok || hw.RowSpan != 2 || hw.ColSpan != 1 || hw.Text != "Hardware" || hw.IsHeader {
			t.Fatalf("expected (1,0) RowSpan=2 ColSpan=1 'Hardware', got ok=%v %+v", ok, hw)
		}
		if _, covered := byPos[[2]int{2, 0}]; covered {
			t.Fatalf("expected (2,0) to be covered by RowSpan from (1,0)")
		}
		sw, ok := byPos[[2]int{3, 0}]
		if !ok || sw.RowSpan != 1 || sw.ColSpan != 1 || sw.Text != "Software" {
			t.Fatalf("unexpected (3,0): %+v", sw)
		}
	})

	t.Run("VerticalRuleBlocksColSpanAndHorizontalRuleBlocksRowSpan", func(t *testing.T) {
		// Same geometry, except ALL interior vertical and horizontal rules are present.
		tb := detectedTable{
			x0Pt: 50, y0Pt: 100, x1Pt: 250, y1Pt: 190,
			rows: 3, cols: 2,
			ColBounds: [][2]float64{{50, 150}, {150, 250}},
			Cells: [][]string{
				{"Header", ""},
				{"Group", "A"},
				{"", "B"},
			},
		}
		sl := &structuralLines{
			w: 300, h: 250,
			hLines: []detectedRule{
				{x0: 50, y0: 100, x1: 250, y1: 100, horizontal: true},
				{x0: 50, y0: 130, x1: 250, y1: 130, horizontal: true},
				{x0: 50, y0: 160, x1: 250, y1: 160, horizontal: true}, // full H rule blocks RowSpan!
				{x0: 50, y0: 190, x1: 250, y1: 190, horizontal: true},
			},
			vLines: []detectedRule{
				{x0: 50, y0: 100, x1: 50, y1: 190},
				{x0: 150, y0: 100, x1: 150, y1: 190}, // full V rule blocks ColSpan in row 0!
				{x0: 250, y0: 100, x1: 250, y1: 190},
			},
		}
		lines := []convLine{
			{spans: []convSpan{{text: "Header"}}, x0Pt: 70, x1Pt: 210, y0Pt: 108, y1Pt: 122, baselinePt: 120, fontSizePt: 10},
		}
		spans := detectTableCellSpans(tb, lines, sl, 1.0, 1.0)
		assertValidSpanPartition(t, spans, 3, 2)
		if len(spans) != 6 {
			t.Fatalf("expected 6 unmerged cells when full rules separate every cell, got %d: %+v", len(spans), spans)
		}
		for _, sp := range spans {
			if sp.ColSpan != 1 || sp.RowSpan != 1 {
				t.Fatalf("expected no merge with full gridlines, got %+v", sp)
			}
		}
	})

	t.Run("BorderlessGroupedScheduleRowSpan", func(t *testing.T) {
		tb := detectedTable{
			x0Pt: 40, y0Pt: 80, x1Pt: 340, y1Pt: 160,
			rows: 4, cols: 3,
			ColBounds: [][2]float64{{40, 140}, {140, 240}, {240, 340}},
			Cells: [][]string{
				{"Day", "Session", "Room"},
				{"Monday", "Keynote", "Hall A"},
				{"", "Workshop", "Room 101"},
				{"Tuesday", "Closing", "Hall A"},
			},
		}
		spans := detectTableCellSpans(tb, nil, nil, 1.0, 1.0)
		assertValidSpanPartition(t, spans, 4, 3)

		foundMonday := false
		for _, sp := range spans {
			if sp.Row == 1 && sp.Col == 0 {
				foundMonday = true
				if sp.RowSpan != 2 || sp.Text != "Monday" {
					t.Fatalf("expected Monday RowSpan=2, got %+v", sp)
				}
			}
		}
		if !foundMonday {
			t.Fatalf("missing (1,0) span in %+v", spans)
		}
	})
}

func TestScanRichKeyValueExtraction(t *testing.T) {
	blocks := []ConvertedBlock{
		// Running Header/Footer should be excluded.
		{Role: "Header", Text: "Document: Annual Report", X: 72, Y: 24, W: 200, H: 12, FontSize: 9, Lines: 1},
		// Valid inline colon KV.
		{Role: "P", Text: "Invoice Number: INV-2026-0042", X: 72, Y: 80, W: 220, H: 14, FontSize: 11, Lines: 1},
		// Valid inline KV whose value itself is a URL!
		{Role: "P", Text: "Website: https://example.com/portal", X: 72, Y: 100, W: 260, H: 14, FontSize: 11, Lines: 1},
		// Multi-line inline block.
		{Role: "P", Text: "Issue Date: 2026-05-12\nPayment Terms: Net 30", X: 72, Y: 120, W: 220, H: 28, FontSize: 11, Lines: 2},
		// Same-row adjacent blocks (label with colon + value on right).
		{Role: "P", Text: "Customer:", X: 72, Y: 165, W: 65, H: 14, FontSize: 11, Lines: 1},
		{Role: "P", Text: "Acme Industrial LLC", X: 180, Y: 166, W: 140, H: 14, FontSize: 11, Lines: 1},
		// Same-row adjacent blocks (short label without colon + value on right).
		{Role: "H2", Text: "Account Manager", X: 72, Y: 190, W: 100, H: 14, FontSize: 11, Lines: 1},
		{Role: "P", Text: "Elena Rostova", X: 210, Y: 191, W: 95, H: 14, FontSize: 11, Lines: 1},
		// Bare URLs & mailto must be rejected!
		{Role: "P", Text: "https://example.com/terms", X: 72, Y: 220, W: 180, H: 14, FontSize: 11, Lines: 1},
		{Role: "P", Text: "mailto:billing@example.com", X: 72, Y: 240, W: 180, H: 14, FontSize: 11, Lines: 1},
		{Role: "P", Text: "Visit http://example.org for details", X: 72, Y: 260, W: 220, H: 14, FontSize: 11, Lines: 1},
		// Long prose / multiple sentences before colon must be rejected!
		{Role: "P", Text: "We reviewed all invoices from last quarter. Note: please verify receipts.", X: 72, Y: 285, W: 400, H: 14, FontSize: 11, Lines: 1},
		{Role: "P", Text: "This exceedingly long prose introduction with way too many words before the colon: rejected", X: 72, Y: 305, W: 450, H: 14, FontSize: 11, Lines: 1},
		// Empty value after colon followed by another label+value on the same row:
		// "Fax:" must NOT steal "555-0199" across intervening "Phone:"!
		{Role: "P", Text: "Fax:", X: 72, Y: 330, W: 30, H: 14, FontSize: 11, Lines: 1},
		{Role: "P", Text: "Phone:", X: 220, Y: 330, W: 45, H: 14, FontSize: 11, Lines: 1},
		{Role: "P", Text: "555-0199", X: 275, Y: 330, W: 65, H: 14, FontSize: 11, Lines: 1},
		// Duplicate of Invoice Number (different case/spacing) should be deduplicated.
		{Role: "P", Text: "invoice  number: INV-2026-0042", X: 72, Y: 350, W: 220, H: 14, FontSize: 11, Lines: 1},
		// Running Footer should be excluded.
		{Role: "Footer", Text: "Page: 1 of 5", X: 72, Y: 760, W: 100, H: 12, FontSize: 9, Lines: 1},
	}

	tables := []ConvertedTable{
		{
			X: 72, Y: 400, W: 360, H: 72, NumRows: 3, NumCols: 2,
			Rows: [][]string{
				{"Field", "Description"},
				{"Subtotal", "$1,200.00"},
				{"Tax Rate", "8.25%"},
			},
		},
		// 3-column table should NOT be extracted as 2-col summary KV table.
		{
			X: 72, Y: 500, W: 400, H: 60, NumRows: 2, NumCols: 3,
			Rows: [][]string{
				{"SKU", "Item", "Qty"},
				{"A-100", "Bolt", "50"},
			},
		},
	}

	kvs := extractKeyValuePairs(blocks, tables)

	type wantPair struct{ k, v string }
	want := []wantPair{
		{"Invoice Number", "INV-2026-0042"},
		{"Website", "https://example.com/portal"},
		{"Issue Date", "2026-05-12"},
		{"Payment Terms", "Net 30"},
		{"Customer", "Acme Industrial LLC"},
		{"Account Manager", "Elena Rostova"},
		{"Phone", "555-0199"},
		{"Subtotal", "$1,200.00"},
		{"Tax Rate", "8.25%"},
	}

	if len(kvs) != len(want) {
		t.Fatalf("got %d KV pairs, want %d:\ngot=%+v", len(kvs), len(want), kvs)
	}
	for i, w := range want {
		if kvs[i].Key != w.k || kvs[i].Value != w.v {
			t.Errorf("kv[%d] = (%q, %q), want (%q, %q)", i, kvs[i].Key, kvs[i].Value, w.k, w.v)
		}
		if kvs[i].Confidence <= 0 {
			t.Errorf("kv[%d] has zero confidence", i)
		}
	}
}

func fillRectNRGBA(img *image.NRGBA, x0, y0, x1, y1 int, c color.NRGBA) {
	b := img.Bounds()
	for y := max(b.Min.Y, y0); y <= min(b.Max.Y-1, y1); y++ {
		for x := max(b.Min.X, x0); x <= min(b.Max.X-1, x1); x++ {
			img.SetNRGBA(x, y, c)
		}
	}
}

// drawSyntheticWordPillars paints spaced vertical glyph strokes across
// [x0..x1] x [y0..y1] so the image has realistic letter ink + inter-letter gaps.
func drawSyntheticWordPillars(img *image.NRGBA, x0, y0, x1, y1 int, c color.NRGBA) {
	for x := x0; x <= x1; x += 8 {
		fillRectNRGBA(img, x, y0, min(x1, x+3), y1, c)
	}
}

func TestScanRichWordDecorationsAndEmit(t *testing.T) {
	// 1:1 px = pt image (600x300) on crisp white paper.
	img := image.NewNRGBA(image.Rect(0, 0, 600, 300))
	white := color.NRGBA{255, 255, 255, 255}
	black := color.NRGBA{15, 15, 15, 255}
	blue := color.NRGBA{20, 80, 200, 255}
	red := color.NRGBA{210, 30, 30, 255}
	fillRectNRGBA(img, 0, 0, 599, 299, white)

	// Line 1 (baseline y=80):
	//   word 0: "Normal"    [40..95]  y=60..80 (plain, no decoration)
	//   word 1: "Under"     [110..175] y=60..80 + 2px blue underline at y=83..84
	//   word 2: "OldPrice"  [195..275] y=60..80 + 2px red strikethrough at y=70..71
	//   word 3: "1"         [280..289] y=58..68 (superscript footnote digit: h=11 < 0.75*21, bot=68 < 80-4.6)
	drawSyntheticWordPillars(img, 40, 60, 95, 80, black)
	drawSyntheticWordPillars(img, 110, 60, 175, 80, black)
	fillRectNRGBA(img, 110, 83, 175, 84, blue) // underline
	drawSyntheticWordPillars(img, 195, 60, 275, 80, black)
	fillRectNRGBA(img, 195, 70, 275, 71, red) // strikethrough
	drawSyntheticWordPillars(img, 280, 58, 289, 68, black)

	mkWord := func(text string, x0, y0, x1, y1 int) analyzedWord {
		hasDesc, hasCap, allShort, alnum := classifyWordGlyphShapes(text)
		return analyzedWord{
			raw: OCRLayoutWord{
				OCRWord: OCRWord{Text: text, X: x0, Y: y0, W: x1 - x0 + 1, H: y1 - y0 + 1, Confidence: 0.95},
			},
			text:          text,
			inkX0:         x0,
			inkY0:         y0,
			inkX1:         x1,
			inkY1:         y1,
			bg:            [3]uint8{255, 255, 255},
			bgChecked:     true,
			fg:            Black,
			hasDescender:  hasDesc,
			hasCapOrAsc:   hasCap,
			allLowerShort: allShort,
			alnumCount:    alnum,
		}
	}

	line1 := convLine{
		words: []analyzedWord{
			mkWord("Normal", 40, 60, 95, 80),
			mkWord("Under", 110, 60, 175, 80),
			mkWord("OldPrice", 195, 60, 275, 80),
			mkWord("1", 280, 58, 289, 68),
		},
		x0Pt:       40,
		x1Pt:       290,
		y0Pt:       58,
		y1Pt:       81,
		baselinePt: 80,
		fontSizePt: 20,
	}

	decs1 := detectLineWordDecorations(img, line1, nil, 1.0, 1.0)

	var gotUL, gotST, gotSup *wordDecoration
	for i := range decs1 {
		d := &decs1[i]
		switch d.wordIdx {
		case 0:
			t.Fatalf("unexpected decoration on plain word 'Normal': %+v", *d)
		case 1:
			gotUL = d
		case 2:
			gotST = d
		case 3:
			gotSup = d
		}
	}
	if gotUL == nil || !gotUL.underline || gotUL.strikethrough {
		t.Fatalf("expected underline on word 1 ('Under'), got %+v", gotUL)
	}
	if math.Abs(gotUL.lineY0Pt-84.0) > 1.0 {
		t.Errorf("underline Y = %.2f, want ~84.0", gotUL.lineY0Pt)
	}
	if gotUL.lineColor.B < 150 || gotUL.lineColor.R > 60 {
		t.Errorf("expected blue underline color, got %+v", gotUL.lineColor)
	}

	if gotST == nil || !gotST.strikethrough || gotST.underline {
		t.Fatalf("expected strikethrough on word 2 ('OldPrice'), got %+v", gotST)
	}
	if math.Abs(gotST.lineY0Pt-71.0) > 1.0 {
		t.Errorf("strikethrough Y = %.2f, want ~71.0", gotST.lineY0Pt)
	}
	if gotST.lineColor.R < 150 || gotST.lineColor.B > 60 {
		t.Errorf("expected red strikethrough color, got %+v", gotST.lineColor)
	}

	if gotSup == nil || !gotSup.superscript || gotSup.subscript {
		t.Fatalf("expected superscript on word 3 ('1'), got %+v", gotSup)
	}

	// Line 2 (baseline y=160): Chemical formula "H" "2" "O" (subscript "2").
	//   "H": [40..56] y=140..160 (h=21)
	//   "2": [58..67] y=153..165 (h=13 < 0.75*21=15.75, bot=165 > 160+2.94, top=153 > 140+7.35)
	//   "O": [69..85] y=140..160 (h=21)
	drawSyntheticWordPillars(img, 40, 140, 56, 160, black)
	drawSyntheticWordPillars(img, 58, 153, 67, 165, black)
	drawSyntheticWordPillars(img, 69, 140, 85, 160, black)

	line2 := convLine{
		words: []analyzedWord{
			mkWord("H", 40, 140, 56, 160),
			mkWord("2", 58, 153, 67, 165),
			mkWord("O", 69, 140, 85, 160),
		},
		x0Pt:       40,
		x1Pt:       86,
		y0Pt:       140,
		y1Pt:       166,
		baselinePt: 160,
		fontSizePt: 20,
	}
	decs2 := detectLineWordDecorations(img, line2, nil, 1.0, 1.0)
	if len(decs2) != 1 || decs2[0].wordIdx != 1 || !decs2[0].subscript || decs2[0].superscript {
		t.Fatalf("expected single subscript decoration on '2' in H2O, got %+v", decs2)
	}

	// Line 3 (baseline y=240): Word sitting above a full page-wide table border rule
	// at y=243..244 (x=10..580) must NOT be falsely flagged as underlined!
	drawSyntheticWordPillars(img, 50, 220, 110, 240, black)
	fillRectNRGBA(img, 10, 243, 580, 244, black)
	sl := &structuralLines{
		w: 600, h: 300,
		hLines: []detectedRule{{x0: 10, y0: 243, x1: 580, y1: 244, thickness: 2, horizontal: true}},
	}
	line3 := convLine{
		words:      []analyzedWord{mkWord("CellVal", 50, 220, 110, 240)},
		x0Pt:       50,
		x1Pt:       111,
		y0Pt:       220,
		y1Pt:       241,
		baselinePt: 240,
		fontSizePt: 20,
	}
	decs3 := detectLineWordDecorations(img, line3, sl, 1.0, 1.0)
	if len(decs3) != 0 {
		t.Fatalf("expected table border rule to be rejected as underline, got %+v", decs3)
	}

	// Verify PDF vector stroke emission via emitLineDecorations on a live Page.
	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 600, H: 300})
	emitLineDecorations(p, decs1)

	var pdfBuf bytes.Buffer
	if _, err := doc.WriteTo(&pdfBuf); err != nil {
		t.Fatalf("WriteTo failed: %v", err)
	}
	r, err := NewReader(pdfBuf.Bytes())
	if err != nil {
		t.Fatalf("NewReader failed: %v", err)
	}
	content, err := r.pageContent(r.pages[0].dict)
	if err != nil {
		t.Fatalf("pageContent failed: %v", err)
	}
	stream := string(content)
	if !strings.Contains(stream, " RG") {
		t.Errorf("expected stroke color operator (RG) in content stream:\n%s", stream)
	}
	if !strings.Contains(stream, " w") {
		t.Errorf("expected line width operator (w) in content stream:\n%s", stream)
	}
	if strings.Count(stream, " l S") != 2 {
		t.Errorf("expected exactly 2 vector line strokes (underline + strikethrough), got %d in:\n%s",
			strings.Count(stream, " l S"), stream)
	}
}
