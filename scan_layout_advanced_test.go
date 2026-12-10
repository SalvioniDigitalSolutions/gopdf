package gopdf

import (
	"encoding/json"
	"image"
	"image/color"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func makeTestLine(text string, x0, x1, baseline, fontSize float64, style fontStyleKey) convLine {
	return convLine{
		spans: []convSpan{{
			text:  text,
			style: style,
			color: Black,
			x0Pt:  x0,
			x1Pt:  x1,
		}},
		x0Pt:       x0,
		x1Pt:       x1,
		y0Pt:       baseline - fontSize*0.8,
		y1Pt:       baseline + fontSize*0.2,
		baselinePt: baseline,
		fontSizePt: fontSize,
		dominant:   style,
	}
}

func TestScanOrderLinesThreeColumnAndAsymmetricSidebar(t *testing.T) {
	t.Run("ThreeColumnAcademicWithHeaderBannerAndFooter", func(t *testing.T) {
		const pageW = 600.0
		var lines []convLine

		// Full-width title header.
		lines = append(lines, makeTestLine("HEADER: THREE-COLUMN ACADEMIC PAPER", 40, 560, 48, 16, fontStyleKey{bold: true}))

		// Top 3-column band (interleaved row-by-row as OCR returns them).
		for row := 0; row < 4; row++ {
			y := 90.0 + float64(row)*14.0
			lines = append(lines,
				makeTestLine("T_C1_"+string(rune('A'+row)), 40, 190, y, 10, fontStyleKey{}),
				makeTestLine("T_C2_"+string(rune('A'+row)), 215, 365, y, 10, fontStyleKey{}),
				makeTestLine("T_C3_"+string(rune('A'+row)), 390, 550, y, 10, fontStyleKey{}),
			)
		}

		// Mid-page spanning section banner.
		lines = append(lines, makeTestLine("BANNER: EXPERIMENTAL RESULTS SECTION", 40, 550, 180, 13, fontStyleKey{bold: true}))

		// Bottom 3-column band.
		for row := 0; row < 3; row++ {
			y := 215.0 + float64(row)*14.0
			lines = append(lines,
				makeTestLine("B_C1_"+string(rune('A'+row)), 40, 190, y, 10, fontStyleKey{}),
				makeTestLine("B_C2_"+string(rune('A'+row)), 215, 365, y, 10, fontStyleKey{}),
				makeTestLine("B_C3_"+string(rune('A'+row)), 390, 550, y, 10, fontStyleKey{}),
			)
		}

		// Full-width footer.
		lines = append(lines, makeTestLine("FOOTER: PROCEEDINGS PAGE 1 OF 8", 40, 560, 300, 9, fontStyleKey{}))

		ordered := orderLinesForReading(lines, pageW)
		got := make([]string, len(ordered))
		for i, l := range ordered {
			got[i] = linePlainText(l)
		}

		want := []string{
			"HEADER: THREE-COLUMN ACADEMIC PAPER",
			"T_C1_A", "T_C1_B", "T_C1_C", "T_C1_D",
			"T_C2_A", "T_C2_B", "T_C2_C", "T_C2_D",
			"T_C3_A", "T_C3_B", "T_C3_C", "T_C3_D",
			"BANNER: EXPERIMENTAL RESULTS SECTION",
			"B_C1_A", "B_C1_B", "B_C1_C",
			"B_C2_A", "B_C2_B", "B_C2_C",
			"B_C3_A", "B_C3_B", "B_C3_C",
			"FOOTER: PROCEEDINGS PAGE 1 OF 8",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("3-column reading order mismatch:\ngot:  %v\nwant: %v", got, want)
		}
	})

	t.Run("Asymmetric25PercentLeftSidebarAnd75PercentMainBody", func(t *testing.T) {
		const pageW = 600.0
		var lines []convLine

		// Full-width header.
		lines = append(lines, makeTestLine("DOCUMENT HEADER", 30, 570, 45, 16, fontStyleKey{bold: true}))

		// 25% Left Sidebar (30..150) + 75% Main Body (180..570).
		// Note: main body spans across pageW*0.50 (300pt) and must NOT be
		// misclassified as full-width!
		for row := 0; row < 5; row++ {
			y := 95.0 + float64(row)*15.0
			lines = append(lines,
				makeTestLine("SIDE_"+string(rune('1'+row)), 30, 148, y, 10, fontStyleKey{}),
				makeTestLine("MAIN_"+string(rune('1'+row)), 180, 565, y, 10, fontStyleKey{}),
			)
		}

		// Full-width footer.
		lines = append(lines, makeTestLine("DOCUMENT FOOTER", 30, 570, 220, 9, fontStyleKey{}))

		ordered := orderLinesForReading(lines, pageW)
		got := make([]string, len(ordered))
		for i, l := range ordered {
			got[i] = linePlainText(l)
		}

		want := []string{
			"DOCUMENT HEADER",
			"SIDE_1", "SIDE_2", "SIDE_3", "SIDE_4", "SIDE_5",
			"MAIN_1", "MAIN_2", "MAIN_3", "MAIN_4", "MAIN_5",
			"DOCUMENT FOOTER",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("25%%/75%% asymmetric sidebar order mismatch:\ngot:  %v\nwant: %v", got, want)
		}
	})

	t.Run("Asymmetric70PercentMainAnd30PercentRightSidebar", func(t *testing.T) {
		const pageW = 600.0
		var lines []convLine

		lines = append(lines, makeTestLine("TOP TITLE", 30, 570, 40, 15, fontStyleKey{bold: true}))
		for row := 0; row < 4; row++ {
			y := 90.0 + float64(row)*14.0
			lines = append(lines,
				makeTestLine("BODY_"+string(rune('1'+row)), 30, 405, y, 10, fontStyleKey{}),
				makeTestLine("RSIDE_"+string(rune('1'+row)), 435, 570, y, 10, fontStyleKey{}),
			)
		}
		lines = append(lines, makeTestLine("BOTTOM FOOTER", 30, 570, 190, 9, fontStyleKey{}))

		ordered := orderLinesForReading(lines, pageW)
		got := make([]string, len(ordered))
		for i, l := range ordered {
			got[i] = linePlainText(l)
		}
		want := []string{
			"TOP TITLE",
			"BODY_1", "BODY_2", "BODY_3", "BODY_4",
			"RSIDE_1", "RSIDE_2", "RSIDE_3", "RSIDE_4",
			"BOTTOM FOOTER",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("70%%/30%% right sidebar order mismatch:\ngot:  %v\nwant: %v", got, want)
		}
	})

	t.Run("FourColumnEqualLayout", func(t *testing.T) {
		const pageW = 600.0
		var lines []convLine
		for row := 0; row < 3; row++ {
			y := 80.0 + float64(row)*14.0
			lines = append(lines,
				makeTestLine("C1_"+string(rune('1'+row)), 30, 150, y, 10, fontStyleKey{}),
				makeTestLine("C2_"+string(rune('1'+row)), 170, 290, y, 10, fontStyleKey{}),
				makeTestLine("C3_"+string(rune('1'+row)), 310, 430, y, 10, fontStyleKey{}),
				makeTestLine("C4_"+string(rune('1'+row)), 450, 570, y, 10, fontStyleKey{}),
			)
		}
		ordered := orderLinesForReading(lines, pageW)
		got := make([]string, len(ordered))
		for i, l := range ordered {
			got[i] = linePlainText(l)
		}
		want := []string{
			"C1_1", "C1_2", "C1_3",
			"C2_1", "C2_2", "C2_3",
			"C3_1", "C3_2", "C3_3",
			"C4_1", "C4_2", "C4_3",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("4-column order mismatch:\ngot:  %v\nwant: %v", got, want)
		}
	})

	t.Run("ThreeColumnProseNotMisclassifiedAsBorderlessTable", func(t *testing.T) {
		// Verify that a 3-column academic prose page passed through
		// detectTablesOnPage + orderLinesForReading is NOT flagged as a table.
		const pageW = 600.0
		proseRows := [][3]string{
			{"The quick brown fox jumps over", "Modern document engines analyze", "Experiments show consistent gains"},
			{"the lazy dog near the riverbank", "layout geometry with precision", "across real academic papers and"},
			{"every single morning without fail", "to recover natural columns and", "multi-column technical journals"},
			{"while birds sing in the canopy.", "preserve crisp reading order.", "without misclassifying prose."},
		}
		var lines []convLine
		for r, row := range proseRows {
			y := 90.0 + float64(r)*14.0
			lines = append(lines,
				makeTestLine(row[0], 35, 195, y, 10, fontStyleKey{}),
				makeTestLine(row[1], 215, 375, y, 10, fontStyleKey{}),
				makeTestLine(row[2], 395, 555, y, 10, fontStyleKey{}),
			)
		}
		tables := detectTablesOnPage(lines, nil, 1, 1)
		if len(tables) != 0 {
			t.Fatalf("3-column prose was misclassified as %d table(s): %+v", len(tables), tables)
		}
	})
}

func TestScanBorderlessFinancialTableAndProgrammaticOutput(t *testing.T) {
	t.Run("BorderlessFourColumnFinancialTable", func(t *testing.T) {
		var lines []convLine
		// Page title above table.
		lines = append(lines, makeTestLine("Quarterly Account Statement", 40, 260, 48, 16, fontStyleKey{bold: true}))

		// Borderless 4-column financial table (no rules at all!).
		rowsData := [][4]string{
			{"Date", "Description", "Debit", "Credit"},
			{"2025-01-02", "Opening Balance", "0.00", "$5,000.00"},
			{"2025-01-05", "Cloud Hosting", "$240.50", "0.00"},
			{"2025-01-09", "Client Retainer", "0.00", "$2,400.00"},
			{"2025-01-14", "Office Supplies", "$84.25", "0.00"},
		}
		colXs := [4][2]float64{
			{40, 115},
			{140, 310},
			{360, 430},
			{470, 550},
		}
		for r, row := range rowsData {
			y := 95.0 + float64(r)*18.0
			st := fontStyleKey{}
			if r == 0 {
				st.bold = true
			}
			for c, txt := range row {
				// Simulate right-aligned numeric Debit & Credit columns.
				x0, x1 := colXs[c][0], colXs[c][1]
				if c >= 2 && r > 0 {
					w := float64(len(txt)) * 6.0
					x0 = x1 - w
				}
				lines = append(lines, makeTestLine(txt, x0, x1, y, 10, st))
			}
		}

		// Trailing narrative note below table.
		lines = append(lines, makeTestLine("All amounts are settled in USD within 30 days of invoice.", 40, 420, 230, 10, fontStyleKey{}))

		tables := detectTablesOnPage(lines, nil, 1.0, 1.0)
		if len(tables) != 1 {
			t.Fatalf("detected %d borderless tables, want 1", len(tables))
		}
		tb := tables[0]
		if tb.rows != 5 || tb.cols != 4 {
			t.Fatalf("table shape = %dx%d, want 5x4", tb.rows, tb.cols)
		}
		if len(tb.ColBounds) != 4 {
			t.Fatalf("len(ColBounds) = %d, want 4", len(tb.ColBounds))
		}
		if len(tb.Cells) != 5 {
			t.Fatalf("len(Cells) = %d, want 5", len(tb.Cells))
		}
		for r, wantRow := range rowsData {
			for c, wantVal := range wantRow {
				if tb.Cells[r][c] != wantVal {
					t.Errorf("Cells[%d][%d] = %q, want %q", r, c, tb.Cells[r][c], wantVal)
				}
			}
		}

		// Mark inTable, build paragraphs, classify roles, and verify toProgrammatic() + JSON!
		for i := range lines {
			cx := 0.5 * (lines[i].x0Pt + lines[i].x1Pt)
			cy := lines[i].baselinePt - lines[i].fontSizePt*0.35
			if cx >= tb.x0Pt-2 && cx <= tb.x1Pt+2 && cy >= tb.y0Pt-2 && cy <= tb.y1Pt+2 {
				lines[i].inTable = true
			}
		}
		plan := pageLayoutPlan{
			paragraphs: groupLinesIntoParagraphs(lines, nil, 1, 1, 600),
			tables:     tables,
			formFields: []detectedFormField{
				{name: "signature", kind: "text", x: 40, y: 260, w: 180, h: 16},
			},
		}
		plan.bodySizePt = classifyParagraphRoles(plan.paragraphs, plan.tables)

		blocks, progTables, progFields := plan.toProgrammatic()
		if len(blocks) == 0 || len(progTables) != 1 || len(progFields) != 1 {
			t.Fatalf("toProgrammatic counts: blocks=%d tables=%d fields=%d", len(blocks), len(progTables), len(progFields))
		}
		if blocks[0].Role != "H1" || blocks[0].Text != "Quarterly Account Statement" {
			t.Errorf("first block = %+v, want H1 title", blocks[0])
		}
		if progTables[0].NumRows != 5 || progTables[0].NumCols != 4 || len(progTables[0].Rows) != 5 {
			t.Fatalf("programmatic table mismatch: %+v", progTables[0])
		}
		if progTables[0].Rows[2][1] != "Cloud Hosting" || progTables[0].Rows[2][2] != "$240.50" {
			t.Errorf("programmatic table row 2 = %v", progTables[0].Rows[2])
		}

		// Verify clean JSON serialization round-trip.
		payload := struct {
			Blocks []ConvertedBlock     `json:"blocks"`
			Tables []ConvertedTable     `json:"tables"`
			Fields []ConvertedFormField `json:"fields"`
		}{blocks, progTables, progFields}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("json.Marshal programmatic layout: %v", err)
		}
		var roundTrip struct {
			Blocks []ConvertedBlock     `json:"blocks"`
			Tables []ConvertedTable     `json:"tables"`
			Fields []ConvertedFormField `json:"fields"`
		}
		if err := json.Unmarshal(raw, &roundTrip); err != nil {
			t.Fatalf("json.Unmarshal programmatic layout: %v", err)
		}
		if !reflect.DeepEqual(roundTrip.Tables[0].Rows, progTables[0].Rows) {
			t.Errorf("JSON round-trip table rows mismatch: got %v, want %v", roundTrip.Tables[0].Rows, progTables[0].Rows)
		}
	})

	t.Run("RuledTablePopulatesStructuredCellsAndColBounds", func(t *testing.T) {
		sl := &structuralLines{
			w: 600, h: 400,
			hLines: []detectedRule{
				{x0: 40, y0: 40, x1: 440, y1: 42, horizontal: true},
				{x0: 40, y0: 80, x1: 440, y1: 82, horizontal: true},
				{x0: 40, y0: 120, x1: 440, y1: 122, horizontal: true},
			},
			vLines: []detectedRule{
				{x0: 40, y0: 40, x1: 42, y1: 122},
				{x0: 240, y0: 40, x1: 242, y1: 122},
				{x0: 438, y0: 40, x1: 440, y1: 122},
			},
		}
		lines := []convLine{
			makeTestLine("SKU", 50, 120, 66, 10, fontStyleKey{bold: true}),
			makeTestLine("Price", 260, 320, 66, 10, fontStyleKey{bold: true}),
			makeTestLine("A-100", 50, 120, 106, 10, fontStyleKey{}),
			makeTestLine("$19.99", 260, 330, 106, 10, fontStyleKey{}),
		}
		tables := detectTablesOnPage(lines, sl, 1.0, 1.0)
		if len(tables) != 1 {
			t.Fatalf("got %d ruled tables, want 1", len(tables))
		}
		wantCells := [][]string{
			{"SKU", "Price"},
			{"A-100", "$19.99"},
		}
		if !reflect.DeepEqual(tables[0].Cells, wantCells) {
			t.Fatalf("ruled table Cells = %v, want %v", tables[0].Cells, wantCells)
		}
		if len(tables[0].ColBounds) != 2 {
			t.Fatalf("ruled table ColBounds len = %d, want 2", len(tables[0].ColBounds))
		}
	})

	t.Run("HorizontalRulesOnlyBooktabsTable", func(t *testing.T) {
		sl := &structuralLines{
			w: 600, h: 400,
			hLines: []detectedRule{
				{x0: 40, y0: 40, x1: 520, y1: 42, horizontal: true},
				{x0: 40, y0: 66, x1: 520, y1: 68, horizontal: true},
				{x0: 40, y0: 130, x1: 520, y1: 132, horizontal: true},
			},
		}
		lines := []convLine{
			makeTestLine("Region", 45, 110, 58, 10, fontStyleKey{bold: true}),
			makeTestLine("Manager", 200, 290, 58, 10, fontStyleKey{bold: true}),
			makeTestLine("Status", 410, 480, 58, 10, fontStyleKey{bold: true}),

			makeTestLine("North America", 45, 145, 84, 10, fontStyleKey{}),
			makeTestLine("Alice Rivera", 200, 295, 84, 10, fontStyleKey{}),
			makeTestLine("Active", 410, 465, 84, 10, fontStyleKey{}),

			makeTestLine("Western Europe", 45, 155, 104, 10, fontStyleKey{}),
			makeTestLine("Marco Rossi", 200, 290, 104, 10, fontStyleKey{}),
			makeTestLine("Pending", 410, 475, 104, 10, fontStyleKey{}),

			makeTestLine("Asia Pacific", 45, 130, 122, 10, fontStyleKey{}),
			makeTestLine("Kenji Sato", 200, 285, 122, 10, fontStyleKey{}),
			makeTestLine("Active", 410, 465, 122, 10, fontStyleKey{}),
		}
		tables := detectTablesOnPage(lines, sl, 1.0, 1.0)
		if len(tables) != 1 {
			t.Fatalf("got %d horizontal-rules-only tables, want 1", len(tables))
		}
		if tables[0].rows != 4 || tables[0].cols != 3 {
			t.Fatalf("booktabs shape = %dx%d, want 4x3", tables[0].rows, tables[0].cols)
		}
		if tables[0].Cells[2][1] != "Marco Rossi" || tables[0].Cells[3][0] != "Asia Pacific" {
			t.Errorf("booktabs Cells = %v", tables[0].Cells)
		}
	})
}

func TestScanBulletAndNumberedListDetection(t *testing.T) {
	// 1. Direct prefix classifier checks (positive and negative).
	positives := []string{
		"• Bullet dot item",
		"▪ Square bullet item",
		"◦ Hollow bullet item",
		"- Hyphen dash item",
		"– En-dash item",
		"* Asterisk item",
		"1. Numbered dot item",
		"2) Numbered paren item",
		"(a) Parenthesized alpha item",
		"(1) Parenthesized digit item",
		"i. Roman numeral item",
		"a) Lower alpha paren item",
	}
	for _, s := range positives {
		if _, _, ok := hasListItemPrefix(s); !ok {
			t.Errorf("hasListItemPrefix(%q) = false, want true", s)
		}
	}

	negatives := []string{
		"Normal paragraph line.",
		"-42.50",
		"*emphasis*",
		"2025. Annual Financial Report",
		"•••••",
		"",
	}
	for _, s := range negatives {
		if _, _, ok := hasListItemPrefix(s); ok {
			t.Errorf("hasListItemPrefix(%q) = true, want false", s)
		}
	}

	// 2. Paragraph grouping: consecutive list items stay separate while wrapped
	//    continuation lines (both hanging-indented and flush-left) join their own item!
	const pageW = 600.0
	lines := []convLine{
		makeTestLine("Action Items:", 50, 160, 60, 13, fontStyleKey{bold: true}),
		makeTestLine("• First concise bullet item.", 60, 260, 82, 11, fontStyleKey{}),
		makeTestLine("• Second bullet item is longer and wraps cleanly", 60, 380, 98, 11, fontStyleKey{}),
		makeTestLine("onto a hanging-indented continuation line.", 74, 340, 112, 11, fontStyleKey{}),
		makeTestLine("1. First numbered step in procedure.", 60, 310, 128, 11, fontStyleKey{}),
		makeTestLine("2) Second numbered step continues directly", 60, 360, 144, 11, fontStyleKey{}),
		makeTestLine("on a flush-left wrapped second line.", 60, 300, 158, 11, fontStyleKey{}),
		makeTestLine("(a) Parenthesized alpha sub-item.", 74, 290, 174, 11, fontStyleKey{}),
		makeTestLine("i. Roman numeral sub-item.", 74, 270, 190, 11, fontStyleKey{}),
	}

	paras := groupLinesIntoParagraphs(lines, nil, 1, 1, pageW)
	classifyParagraphRoles(paras, nil)

	// Expect 7 paragraphs: Heading + 6 separate list items!
	if len(paras) != 7 {
		for i, p := range paras {
			t.Logf("para[%d] role=%s lines=%d text=%q", i, p.role, len(p.lines), linePlainText(p.lines[0]))
		}
		t.Fatalf("got %d paragraphs, want 7 (1 heading + 6 separate list items)", len(paras))
	}

	if paras[0].role != "H2" {
		t.Errorf("heading role = %q, want H2", paras[0].role)
	}
	for i := 1; i < len(paras); i++ {
		if paras[i].role != "LI" {
			t.Errorf("list item para[%d] role = %q, want LI", i, paras[i].role)
		}
	}
	// Item 2 (index 2) must contain BOTH the bullet line AND its hanging continuation.
	if len(paras[2].lines) != 2 {
		t.Errorf("hanging-indent bullet item lines = %d, want 2", len(paras[2].lines))
	}
	// Item 4 (index 4: "2) Second numbered step...") must contain its flush-left continuation.
	if len(paras[4].lines) != 2 {
		t.Errorf("numbered item with continuation lines = %d, want 2", len(paras[4].lines))
	}
}

func TestScanAlignmentDetectionAndSnapping(t *testing.T) {
	const pageW = 600.0

	// Single-line centered title.
	pCenterSingle := buildSnappedParagraph([]convLine{
		makeTestLine("ANNUAL REPORT", 220, 380, 60, 16, fontStyleKey{bold: true}),
	}, pageW)
	if pCenterSingle.align != AlignCenter {
		t.Errorf("single centered line align = %v, want AlignCenter", pCenterSingle.align)
	}

	// Single-line right-aligned date at right margin.
	pRightSingle := buildSnappedParagraph([]convLine{
		makeTestLine("January 15, 2025", 440, 560, 80, 10, fontStyleKey{}),
	}, pageW)
	if pRightSingle.align != AlignRight {
		t.Errorf("single right line align = %v, want AlignRight", pRightSingle.align)
	}

	// Multi-line centered block with slight OCR jitter (+/- 2pt center & +/- 1.5pt baseline).
	pCenterMulti := buildSnappedParagraph([]convLine{
		makeTestLine("Conference on Document Analysis", 170, 430, 120, 11, fontStyleKey{}), // center=300
		makeTestLine("Zurich, Switzerland", 232, 372, 135.2, 11, fontStyleKey{}),           // center=302 (+2pt jitter)
		makeTestLine("December 2025", 248, 350, 148.9, 11, fontStyleKey{}),                 // center=299 (-1pt jitter)
	}, pageW)
	if pCenterMulti.align != AlignCenter {
		t.Fatalf("multi-line centered align = %v, want AlignCenter", pCenterMulti.align)
	}
	c0 := 0.5 * (pCenterMulti.lines[0].x0Pt + pCenterMulti.lines[0].x1Pt)
	for i := 1; i < len(pCenterMulti.lines); i++ {
		ci := 0.5 * (pCenterMulti.lines[i].x0Pt + pCenterMulti.lines[i].x1Pt)
		if math.Abs(ci-c0) > 0.01 {
			t.Errorf("centered line %d center = %.2f, want snapped %.2f", i, ci, c0)
		}
	}
	lh0 := pCenterMulti.lines[1].baselinePt - pCenterMulti.lines[0].baselinePt
	lh1 := pCenterMulti.lines[2].baselinePt - pCenterMulti.lines[1].baselinePt
	if math.Abs(lh0-lh1) > 0.01 {
		t.Errorf("centered lines leading not uniform: %.2f vs %.2f", lh0, lh1)
	}

	// Multi-line right-aligned block with slight OCR jitter (+/- 2pt right edge).
	pRightMulti := buildSnappedParagraph([]convLine{
		makeTestLine("Invoice #2025-0042", 440, 560, 180, 10, fontStyleKey{}), // right=560
		makeTestLine("Due: Feb 15, 2025", 462, 562, 194, 10, fontStyleKey{}),  // right=562 (+2pt jitter)
		makeTestLine("Total: $1,250.00", 478, 558.5, 208, 10, fontStyleKey{}), // right=558.5 (-1.5pt jitter)
	}, pageW)
	if pRightMulti.align != AlignRight {
		t.Fatalf("multi-line right align = %v, want AlignRight", pRightMulti.align)
	}
	r0 := pRightMulti.lines[0].x1Pt
	for i := 1; i < len(pRightMulti.lines); i++ {
		if math.Abs(pRightMulti.lines[i].x1Pt-r0) > 0.01 {
			t.Errorf("right-aligned line %d x1Pt = %.2f, want snapped %.2f", i, pRightMulti.lines[i].x1Pt, r0)
		}
	}
}

func TestScanCJKWordJoining(t *testing.T) {
	cases := []struct {
		prev, next, want string
	}{
		{"日本", "語", "日本語"},
		{"東京", "タワー", "東京タワー"},
		{"ひらがな", "漢字", "ひらがな漢字"},
		{"中文", "测试", "中文测试"},
		{"日本語", "。", "日本語。"},
		{"Hello", "world", "Hello world"},
		{"Привет", "мир", "Привет мир"},
		{"", "Hello", "Hello"},
		{"Hello", "", "Hello"},
		{"Hello ", "world", "Hello world"},
	}
	for _, tc := range cases {
		if got := joinSpanWords(tc.prev, tc.next); got != tc.want {
			t.Errorf("joinSpanWords(%q, %q) = %q, want %q", tc.prev, tc.next, got, tc.want)
		}
	}

	// Verify finalizeLine joins adjacent CJK words into one spaceless span.
	words := []analyzedWord{
		{text: "日本", inkX0: 40, inkY0: 100, inkX1: 80, inkY1: 120, fg: Black},
		{text: "語", inkX0: 82, inkY0: 100, inkX1: 102, inkY1: 120, fg: Black},
	}
	cl, ok := finalizeLine(words, 1.0, 1.0)
	if !ok {
		t.Fatal("finalizeLine returned ok=false for CJK words")
	}
	if got := linePlainText(cl); got != "日本語" {
		t.Errorf("finalizeLine CJK text = %q, want %q", got, "日本語")
	}
}

func TestScanRTLDetectionAndReordering(t *testing.T) {
	for _, r := range []rune{'א', 'ש', 'ת', 'ا', 'م', 'ع', '\uFE8D'} {
		if !isRTLRune(r) {
			t.Errorf("isRTLRune(%q / U+%04X) = false, want true", r, r)
		}
	}
	for _, r := range []rune{'A', 'z', '0', ' ', '日', 'Ж', 'Ω', '€'} {
		if isRTLRune(r) {
			t.Errorf("isRTLRune(%q / U+%04X) = true, want false", r, r)
		}
	}

	mkWord := func(txt string, x0, x1 int) analyzedWord {
		return analyzedWord{
			text:  txt,
			inkX0: x0, inkY0: 100, inkX1: x1, inkY1: 120,
			fg: Black,
		}
	}

	// 1. Pure Hebrew line in visual left-to-right order -> logical RTL order.
	hebVis := []analyzedWord{
		mkWord("עולם", 40, 100),  // leftmost visually -> 2nd logically
		mkWord("שלום", 120, 180), // rightmost visually -> 1st logically
	}
	hebLog := reorderRTLLineWords(hebVis)
	if hebLog[0].text != "שלום" || hebLog[1].text != "עולם" {
		t.Fatalf("Hebrew logical order = [%q, %q], want [\"שלום\", \"עולם\"]", hebLog[0].text, hebLog[1].text)
	}

	// 2. Pure Arabic 3-word line -> logical RTL order.
	arVis := []analyzedWord{
		mkWord("العالم", 40, 110),
		mkWord("يا", 120, 150),
		mkWord("مرحبا", 160, 230),
	}
	arLog := reorderRTLLineWords(arVis)
	gotAr := []string{arLog[0].text, arLog[1].text, arLog[2].text}
	wantAr := []string{"مرحبا", "يا", "العالم"}
	if !reflect.DeepEqual(gotAr, wantAr) {
		t.Fatalf("Arabic logical order = %v, want %v", gotAr, wantAr)
	}

	// 3. Mixed RTL line with an embedded 2-word English LTR phrase keeps
	//    the embedded English phrase in LTR order inside the RTL sentence!
	mixVis := []analyzedWord{
		mkWord("בעברית", 40, 100),
		mkWord("Hello", 120, 170),
		mkWord("World", 180, 230),
		mkWord("שלום", 250, 310),
	}
	mixLog := reorderRTLLineWords(mixVis)
	gotMix := []string{mixLog[0].text, mixLog[1].text, mixLog[2].text, mixLog[3].text}
	wantMix := []string{"שלום", "Hello", "World", "בעברית"}
	if !reflect.DeepEqual(gotMix, wantMix) {
		t.Fatalf("Mixed RTL/LTR logical order = %v, want %v", gotMix, wantMix)
	}

	// 4. Pure LTR line stays in LTR order.
	ltrVis := []analyzedWord{mkWord("Hello", 40, 90), mkWord("World", 100, 160)}
	ltrLog := reorderRTLLineWords(ltrVis)
	if ltrLog[0].text != "Hello" || ltrLog[1].text != "World" {
		t.Fatalf("LTR order unexpectedly changed: [%q, %q]", ltrLog[0].text, ltrLog[1].text)
	}

	// 5. finalizeLine on RTL line keeps exact visual [x0Pt, x1Pt] AND logical text!
	cl, ok := finalizeLine(hebVis, 1.0, 1.0)
	if !ok {
		t.Fatal("finalizeLine returned ok=false for Hebrew words")
	}
	if got := linePlainText(cl); got != "שלום עולם" {
		t.Errorf("finalizeLine RTL text = %q, want %q", got, "שלום עולם")
	}
	if cl.x0Pt != 40 || cl.x1Pt != 181 {
		t.Errorf("finalizeLine RTL visual bounds = [%.1f, %.1f], want [40.0, 181.0]", cl.x0Pt, cl.x1Pt)
	}
	if len(cl.spans) != 1 || cl.spans[0].x0Pt != 40 || cl.spans[0].x1Pt != 181 {
		t.Errorf("finalizeLine RTL span bounds = %+v, want [40, 181]", cl.spans)
	}
}

func TestScanScriptAwareFontIndexAndRaceSafety(t *testing.T) {
	// Verify script classification across all 8 buckets.
	scriptTests := map[rune]unicodeScript{
		'A': scriptLatin,
		'Ж': scriptCyrillic,
		'Ω': scriptGreek,
		'م': scriptArabic,
		'ש': scriptHebrew,
		'अ': scriptDevanagari,
		'語': scriptCJK,
		'≤': scriptSymbols,
		'€': scriptSymbols,
	}
	for r, want := range scriptTests {
		if got := scriptForRune(r); got != want {
			t.Errorf("scriptForRune(%q / U+%04X) = %q, want %q", r, r, got, want)
		}
	}

	// Exercise lazy sync.Once script index + cached font loading concurrently
	// across goroutines to verify 100% thread-safety under -race.
	probes := []rune{'A', 'Ж', 'Ω', 'م', 'ש', 'अ', '語', '€', '≤', '≠'}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			idx := getScriptFontIndex()
			if idx == nil {
				t.Errorf("getScriptFontIndex returned nil")
				return
			}
			doc := New()
			fm := newScanFontManager(doc, true, nil)
			primary := fm.fontFor(fontStyleKey{})
			for _, r := range probes {
				_ = lookupScriptFontPaths(scriptForRune(r))
				f := fm.fontForRune(primary, r)
				if f == nil {
					t.Errorf("fontForRune(%q) returned nil", r)
				}
			}
			runs := fm.splitByFont(fontStyleKey{}, "Hello Привет Ω ≤ €")
			if len(runs) == 0 {
				t.Errorf("splitByFont returned empty runs")
			}
		}()
	}
	wg.Wait()

	// Verify expanded editable repertoire pre-seeding on an embedded local font
	// (if any Latin system font is available on this machine).
	latinPaths := lookupScriptFontPaths(scriptLatin)
	if len(latinPaths) > 0 {
		f := loadCachedSystemFont(latinPaths[0])
		if f == nil || f.ttf == nil {
			t.Fatalf("failed to load indexed Latin font %s", latinPaths[0])
		}
		doc := New()
		fm := newScanFontManager(doc, true, nil)
		fm.seedEditableRepertoire(f)
		fIdx := doc.addFont(f)
		usage := doc.glyphUsage(fIdx)
		// Every printable ASCII character supported by the font must be pre-seeded.
		for r := rune(0x20); r <= 0x7E; r++ {
			if gid, ok := f.ttf.cmap[r]; ok && gid != 0 {
				if _, used := usage[gid]; !used {
					t.Errorf("ASCII rune %q (U+%04X) not pre-seeded in editable repertoire", r, r)
				}
			}
		}
		// Every expanded currency/math/typography glyph supported by the font must be pre-seeded.
		for _, r := range []rune{'€', '£', '¥', '₹', '–', '—', '‘', '’', '“', '”', '•', '…', '™', '©', '®', '°', '±', '×', '÷', '§', '≤', '≥', '≠'} {
			if gid, ok := f.ttf.cmap[r]; ok && gid != 0 {
				if _, used := usage[gid]; !used {
					t.Errorf("symbol rune %q (U+%04X) not pre-seeded in editable repertoire", r, r)
				}
			}
		}
	}
}

func TestScanExtractNonTextFiguresBannersIconsAndBlankSkip(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 500, 400))
	white := color.NRGBA{255, 255, 255, 255}
	drawFilledRect(img, 0, 0, 500, 400, white)

	// 1. Large solid colored pastel header banner (20..480, 15..75) with crisp 1px dark border.
	bannerFill := color.NRGBA{215, 232, 248, 255}
	borderCol := color.NRGBA{20, 45, 95, 255}
	drawFilledRect(img, 20, 15, 480, 75, bannerFill)
	drawFilledRect(img, 20, 15, 480, 16, borderCol)
	drawFilledRect(img, 20, 74, 480, 75, borderCol)
	drawFilledRect(img, 20, 15, 21, 75, borderCol)
	drawFilledRect(img, 479, 15, 480, 75, borderCol)

	// 2. Small crisp 14x14 bordered icon/stamp at (40..54, 140..154).
	iconBorder := color.NRGBA{180, 30, 30, 255}
	drawFilledRect(img, 40, 140, 54, 141, iconBorder)
	drawFilledRect(img, 40, 153, 54, 154, iconBorder)
	drawFilledRect(img, 40, 140, 41, 154, iconBorder)
	drawFilledRect(img, 53, 140, 54, 154, iconBorder)
	drawFilledRect(img, 45, 145, 49, 149, iconBorder)

	// 3. Sparse noisy region (> 92% identical to paper background):
	//    A 100x100 square at (220..320, 220..320) with only a few tiny 2x2 dots
	//    spaced 6px apart along two edges (~2% non-bg = 98% identical to paper!).
	dotCol := color.NRGBA{140, 140, 140, 255}
	for k := 0; k < 100; k += 8 {
		drawFilledRect(img, 220+k, 220, 222+k, 222, dotCol)
		drawFilledRect(img, 220, 220+k, 222, 222+k, dotCol)
	}

	bg := [3]uint8{255, 255, 255}
	figs := extractNonTextFigures(img, bg, nil, 250, 200)

	foundBanner := false
	foundIcon := false
	for _, f := range figs {
		// Convert back to pixels (scaleX = 0.5, scaleY = 0.5).
		px0 := f.x * 2
		py0 := f.y * 2
		px1 := (f.x + f.w) * 2
		py1 := (f.y + f.h) * 2
		if px0 <= 20 && py0 <= 15 && px1 >= 480 && py1 >= 75 {
			foundBanner = true
			// Verify top 1px border wasn't chopped off inside crop!
			hasDarkBorder := false
			b := f.img.Bounds()
			for y := 0; y < min(6, b.Dy()); y++ {
				c := f.img.NRGBAAt(b.Dx()/2, y)
				if c.R < 60 && c.B > 70 {
					hasDarkBorder = true
					break
				}
			}
			if !hasDarkBorder {
				t.Errorf("banner top thin 1px border was chopped off in extracted crop")
			}
		}
		if px0 <= 40 && py0 <= 140 && px1 >= 54 && py1 >= 154 {
			foundIcon = true
			// Verify all 4 thin border edges of the 14x14 icon are inside crop!
			hasRedBorder := false
			b := f.img.Bounds()
			for y := 0; y < min(5, b.Dy()); y++ {
				c := f.img.NRGBAAt(b.Dx()/2, y)
				if c.R > 150 && c.G < 60 {
					hasRedBorder = true
					break
				}
			}
			if !hasRedBorder {
				t.Errorf("small icon thin 1px border was chopped off in extracted crop")
			}
		}
		// Sparse > 92% paper-background region at (220..320, 220..320) MUST be skipped!
		if px0 >= 200 && py0 >= 200 {
			t.Errorf("sparse >92%% paper-background region was NOT skipped: rect=(%.1f,%.1f)-(%.1f,%.1f)", px0, py0, px1, py1)
		}
	}
	if !foundBanner {
		t.Errorf("large solid colored header banner was not extracted (got %d figures)", len(figs))
	}
	if !foundIcon {
		t.Errorf("small crisp bordered icon was not extracted (got %d figures)", len(figs))
	}
}

func TestScanSnappedParagraphFlowsAndMultilingualRoundTrip(t *testing.T) {
	// Verify that a multi-line scanned paragraph with slight horizontal &
	// vertical jitter snaps cleanly so gopdf.Flows() groups it into 1 Flow,
	// and multilingual symbols/scripts survive full PDF conversion round-trip.
	scanImg := image.NewNRGBA(image.Rect(0, 0, 600, 400))
	drawFilledRect(scanImg, 0, 0, 600, 400, color.NRGBA{255, 255, 255, 255})
	blk := color.NRGBA{20, 20, 20, 255}
	drawFakeGlyphStripes(scanImg, 60, 80, 320, 18, blk)
	drawFakeGlyphStripes(scanImg, 63, 106, 310, 18, blk) // +3px (+1.5pt) X jitter
	drawFakeGlyphStripes(scanImg, 59, 134, 290, 18, blk) // -1px X jitter, +2px Y jitter

	srcDoc := New()
	p := srcDoc.AddPageSize(PageSize{W: 300, H: 200})
	im, err := srcDoc.AddImage(scanImg)
	if err != nil {
		t.Fatal(err)
	}
	p.DrawImage(im, 0, 0, 300, 200)
	srcBytes := docBytes(t, srcDoc)

	stub := &mockLayoutOCR{
		fn: func(img image.Image) OCRPageLayout {
			b := img.Bounds()
			sx, sy := float64(b.Dx())/600.0, float64(b.Dy())/400.0
			mk := func(x, y, w, h int, txt string, ln int) OCRLayoutWord {
				return OCRLayoutWord{
					OCRWord: OCRWord{
						Text:       txt,
						X:          int(math.Round(float64(x) * sx)),
						Y:          int(math.Round(float64(y) * sy)),
						W:          int(math.Round(float64(w) * sx)),
						H:          int(math.Round(float64(h) * sy)),
						Confidence: 0.96,
					},
					Block: 1, Paragraph: 1, Line: ln,
				}
			}
			return OCRPageLayout{
				Words: []OCRLayoutWord{
					mk(60, 80, 90, 18, "Price", 1),
					mk(158, 80, 90, 18, "€100", 1),
					mk(256, 80, 124, 18, "units", 1),
					mk(63, 106, 130, 18, "continue", 2),
					mk(201, 106, 90, 18, "on", 2),
					mk(299, 106, 74, 18, "line", 2),
					mk(59, 134, 120, 18, "and", 3),
					mk(187, 134, 90, 18, "finish", 3),
					mk(285, 134, 64, 18, "three.", 3),
				},
			}
		},
	}

	outBytes, rep, err := ConvertScannedBytes(srcBytes, ScanConvertOptions{
		OCR:     stub,
		Workers: 1,
	})
	if err != nil || !rep.Verified {
		t.Fatalf("ConvertScannedBytes: err=%v rep=%+v", err, rep)
	}
	if rep.Pages[0].Paragraphs != 1 {
		t.Errorf("expected 1 snapped paragraph, got %d", rep.Pages[0].Paragraphs)
	}
	if rep.Pages[0].EditableFlows != 1 {
		t.Errorf("expected gopdf.Flows() to group 3 jittered lines into 1 editable Flow, got %d", rep.Pages[0].EditableFlows)
	}
	rOut := NewReaderOrFail(t, outBytes)
	txt, err := rOut.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(txt, "€100") || !strings.Contains(txt, "three.") {
		t.Errorf("converted text missing expected content: %q", txt)
	}
}

func TestScanA4CheckboxesAndShortBulletDashPreservation(t *testing.T) {
	// 1. A4-width 180 DPI scan (1488x2105px -> w/28 = 53px > 20pt!) with checked
	//    and unchecked 14pt (35x35px) checkboxes plus a solid black square bullet
	//    (must NOT be detected as a checkbox).
	const w, h = 1488, 2105
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	drawFilledRect(img, 0, 0, w, h, color.NRGBA{255, 255, 255, 255})
	blk := color.NRGBA{20, 20, 20, 255}

	drawBox := func(x0, y0, sz int, checked bool) {
		drawFilledRect(img, x0, y0, x0+sz, y0+3, blk)
		drawFilledRect(img, x0, y0+sz-3, x0+sz, y0+sz, blk)
		drawFilledRect(img, x0, y0, x0+3, y0+sz, blk)
		drawFilledRect(img, x0+sz-3, y0, x0+sz, y0+sz, blk)
		if checked {
			for d := 6; d < sz-6; d++ {
				drawFilledRect(img, x0+d, y0+d, x0+d+3, y0+d+3, blk)
				drawFilledRect(img, x0+sz-d-3, y0+d, x0+sz-d, y0+d+3, blk)
			}
		}
	}
	drawBox(340, 600, 35, true)  // checked 14pt checkbox
	drawBox(340, 720, 35, false) // unchecked 14pt checkbox
	// Solid black square bullet (35x35px) must be rejected as non-checkbox.
	drawFilledRect(img, 340, 840, 375, 875, blk)

	scaleX := A4.W / float64(w)
	scaleY := A4.H / float64(h)
	sl := detectStructuralLines(img, [3]uint8{255, 255, 255})
	lines := []convLine{
		{x0Pt: 50, x1Pt: 120, y0Pt: 238, y1Pt: 252, baselinePt: 250, spans: []convSpan{{text: "Confirmed:"}}},
		{x0Pt: 50, x1Pt: 120, y0Pt: 286, y1Pt: 300, baselinePt: 298, spans: []convSpan{{text: "Optional:"}}},
	}
	fields := detectScannedFormFields(img, lines, sl, scaleX, scaleY, A4.W, A4.H)
	if len(fields) != 2 {
		t.Fatalf("expected exactly 2 checkboxes on A4 scan (rejecting solid square), got %d: %+v", len(fields), fields)
	}
	checkedCnt, uncheckedCnt := 0, 0
	for _, f := range fields {
		if f.kind != "checkbox" {
			t.Errorf("unexpected non-checkbox field: %+v", f)
		}
		if f.selected {
			checkedCnt++
		} else {
			uncheckedCnt++
		}
	}
	if checkedCnt != 1 || uncheckedCnt != 1 {
		t.Errorf("expected 1 checked + 1 unchecked checkbox, got checked=%d unchecked=%d (%+v)", checkedCnt, uncheckedCnt, fields)
	}

	// 2. Short 7x2px "-" bullet dash at high confidence must survive analyzeOCRWords,
	//    while a 2x2px dust speck must still be rejected.
	dashImg := image.NewNRGBA(image.Rect(0, 0, 300, 100))
	drawFilledRect(dashImg, 0, 0, 300, 100, color.NRGBA{255, 255, 255, 255})
	drawFilledRect(dashImg, 30, 48, 37, 50, blk) // 7x2px crisp hyphen bullet
	drawFakeGlyphStripes(dashImg, 48, 38, 90, 20, blk)
	drawFilledRect(dashImg, 200, 48, 202, 50, blk) // 2x2px dust speck

	raw := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "-", X: 30, Y: 48, W: 7, H: 2, Confidence: 0.93}, Block: 1, Paragraph: 1, Line: 1},
		{OCRWord: OCRWord{Text: "Deliverable", X: 48, Y: 38, W: 90, H: 20, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1},
		{OCRWord: OCRWord{Text: "x", X: 200, Y: 48, W: 2, H: 2, Confidence: 0.50}, Block: 2, Paragraph: 1, Line: 1},
	}
	analyzed := analyzeOCRWords(dashImg, raw, nil, 0.25)
	if len(analyzed) != 2 || analyzed[0].text != "-" || analyzed[1].text != "Deliverable" {
		t.Fatalf("expected '-' bullet + 'Deliverable' (rejecting 2x2 speck), got %+v", analyzed)
	}
}
