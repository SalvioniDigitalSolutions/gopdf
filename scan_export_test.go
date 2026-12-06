package gopdf

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func makeTestPara(role string, x, y, fontSize float64, text string, inTable bool) convParagraph {
	w := Helvetica.TextWidth(text, fontSize)
	ln := convLine{
		spans: []convSpan{{
			text:  text,
			color: Black,
			x0Pt:  x,
			x1Pt:  x + w,
		}},
		x0Pt:       x,
		x1Pt:       x + w,
		y0Pt:       y - fontSize*0.8,
		y1Pt:       y + fontSize*0.2,
		baselinePt: y,
		fontSizePt: fontSize,
		inTable:    inTable,
	}
	return convParagraph{
		lines:        []convLine{ln},
		xPt:          x,
		rightPt:      x + w,
		yPt:          y,
		fontSizePt:   fontSize,
		lineHeightPt: fontSize * 1.25,
		role:         role,
		inTable:      inTable,
	}
}

func emitTaggedTestPage(doc *Document, p *Page, paras []convParagraph, hf map[int]string) ([]docStructElem, []int) {
	elems, paraMCID, nextMCID := buildPageStructElems(paras, p, p.nextMCID, hf)
	p.nextMCID = nextMCID
	for i, para := range paras {
		txt := paragraphPlainText(para)
		if paraMCID[i] < 0 {
			p.op("/Artifact BMC")
			p.SetFont(Helvetica, para.fontSizePt)
			p.Text(para.xPt, para.yPt, txt)
			p.op("EMC")
			continue
		}
		role := para.role
		if role == "" {
			role = "P"
		}
		p.op("/%s << /MCID %d >> BDC", role, paraMCID[i])
		p.SetFont(Helvetica, para.fontSizePt)
		p.Text(para.xPt, para.yPt, txt)
		p.op("EMC")
	}
	return elems, paraMCID
}

func TestStructNestedTaggedPDFRoundTrip(t *testing.T) {
	for _, compressObjs := range []bool{false, true} {
		name := "StandardXRef"
		if compressObjs {
			name = "CompressedObjStm"
		}
		t.Run(name, func(t *testing.T) {
			doc := New()
			doc.CompressObjects = compressObjs
			doc.docLang = "en"

			// Page 0: running header (Artifact), H1, P, 3 list items (L -> LI),
			// 3x2 table (Table -> TR -> TH/TD), running footer (Artifact).
			p0 := doc.AddPageSize(Letter)
			paras0 := []convParagraph{
				makeTestPara("P", 72, 36, 9, "Acme Corp — Page 1 of 2", false),
				makeTestPara("H1", 72, 90, 18, "Quarterly Financial Summary", false),
				makeTestPara("P", 72, 120, 11, "Key highlights for Q1:", false),
				makeTestPara("LI", 84, 145, 11, "• Revenue grew 18%", false),
				makeTestPara("LI", 84, 162, 11, "• Operating margin expanded", false),
				makeTestPara("LI", 84, 179, 11, "• Free cash flow positive", false),
				makeTestPara("TH", 72, 220, 10, "Metric", true),
				makeTestPara("TH", 260, 220, 10, "Value", true),
				makeTestPara("TD", 72, 240, 10, "Revenue", true),
				makeTestPara("TD", 260, 240, 10, "$12.4M", true),
				makeTestPara("TD", 72, 260, 10, "EBITDA", true),
				makeTestPara("TD", 260, 260, 10, "$3.1M", true),
				makeTestPara("P", 72, 760, 9, "Confidential — Page 1", false),
			}
			hf0 := map[int]string{
				0:  "Header",
				12: "Footer",
			}
			elems0, mcids0 := emitTaggedTestPage(doc, p0, paras0, hf0)
			if mcids0[0] != -1 || mcids0[12] != -1 {
				t.Fatalf("expected running header/footer MCID == -1, got header=%d footer=%d", mcids0[0], mcids0[12])
			}
			for idx := 1; idx <= 11; idx++ {
				if mcids0[idx] < 0 {
					t.Fatalf("expected non-artifact paragraph %d to get MCID >= 0, got %d", idx, mcids0[idx])
				}
			}
			doc.structElems = append(doc.structElems, elems0...)

			// Page 1: nested inside explicit /Sect container (H2 + P).
			p1 := doc.AddPageSize(Letter)
			paras1 := []convParagraph{
				makeTestPara("H2", 72, 90, 14, "Regional Outlook", false),
				makeTestPara("P", 72, 118, 11, "European expansion remains on schedule.", false),
			}
			elems1, _ := emitTaggedTestPage(doc, p1, paras1, nil)
			doc.structElems = append(doc.structElems, docStructElem{
				role:     "Sect",
				children: elems1,
			})

			var buf bytes.Buffer
			if _, err := doc.WriteTo(&buf); err != nil {
				t.Fatalf("doc.WriteTo failed: %v", err)
			}
			pdfBytes := buf.Bytes()

			r := NewReaderOrFail(t, pdfBytes)
			if !r.Tagged() {
				t.Fatal("r.Tagged() = false, want true")
			}
			if !r.MarkedTagged() {
				t.Fatal("r.MarkedTagged() = false, want true")
			}

			tree := r.Structure()
			if len(tree) != 1 || tree[0].Role != "Document" {
				t.Fatalf("expected single Document root, got %+v", tree)
			}
			docNode := tree[0]
			// Expected top-level children under /Document: H1, P, L, Table, Sect.
			if len(docNode.Children) != 5 {
				t.Fatalf("Document children = %d, want 5: %+v", len(docNode.Children), docNode.Children)
			}
			wantRoles := []string{"H1", "P", "L", "Table", "Sect"}
			for i, want := range wantRoles {
				if docNode.Children[i].Role != want {
					t.Errorf("Document.Children[%d].Role = %q, want %q", i, docNode.Children[i].Role, want)
				}
			}

			// Verify /L -> /LI hierarchy.
			listNode := docNode.Children[2]
			if listNode.Page != 0 {
				t.Errorf("L.Page = %d, want 0", listNode.Page)
			}
			if len(listNode.Children) != 3 {
				t.Fatalf("L children = %d, want 3", len(listNode.Children))
			}
			for i, li := range listNode.Children {
				if li.Role != "LI" || li.Page != 0 {
					t.Errorf("L.Children[%d] = {Role:%q Page:%d}, want LI on page 0", i, li.Role, li.Page)
				}
			}

			// Verify /Table -> /TR -> /TH|/TD hierarchy.
			tblNode := docNode.Children[3]
			if tblNode.Page != 0 {
				t.Errorf("Table.Page = %d, want 0", tblNode.Page)
			}
			if len(tblNode.Children) != 3 {
				t.Fatalf("Table rows (TR) = %d, want 3", len(tblNode.Children))
			}
			wantCellRoles := [][]string{
				{"TH", "TH"},
				{"TD", "TD"},
				{"TD", "TD"},
			}
			wantCellTexts := [][]string{
				{"Metric", "Value"},
				{"Revenue", "$12.4M"},
				{"EBITDA", "$3.1M"},
			}
			for rIdx, tr := range tblNode.Children {
				if tr.Role != "TR" {
					t.Errorf("Table.Children[%d].Role = %q, want TR", rIdx, tr.Role)
				}
				if len(tr.Children) != 2 {
					t.Fatalf("TR[%d] cells = %d, want 2", rIdx, len(tr.Children))
				}
				for cIdx, cell := range tr.Children {
					if cell.Role != wantCellRoles[rIdx][cIdx] {
						t.Errorf("cell[%d][%d].Role = %q, want %q", rIdx, cIdx, cell.Role, wantCellRoles[rIdx][cIdx])
					}
					if cell.ActualText != wantCellTexts[rIdx][cIdx] {
						t.Errorf("cell[%d][%d].ActualText = %q, want %q", rIdx, cIdx, cell.ActualText, wantCellTexts[rIdx][cIdx])
					}
				}
			}

			// Verify /Sect on page 1.
			sectNode := docNode.Children[4]
			if sectNode.Page != 1 || len(sectNode.Children) != 2 {
				t.Fatalf("Sect = {Page:%d Children:%d}, want Page 1 with 2 children", sectNode.Page, len(sectNode.Children))
			}
			if sectNode.Children[0].Role != "H2" || sectNode.Children[1].Role != "P" {
				t.Errorf("Sect children = %q, %q; want H2, P", sectNode.Children[0].Role, sectNode.Children[1].Role)
			}

			// Verify StructOutline picks up both H1 (page 0) and nested H2 (page 1).
			outline := r.StructOutline()
			if len(outline) != 2 {
				t.Fatalf("StructOutline = %+v, want 2 headings", outline)
			}
			if outline[0].Level != 1 || outline[0].Text != "Quarterly Financial Summary" || outline[0].Page != 0 {
				t.Errorf("outline[0] = %+v", outline[0])
			}
			if outline[1].Level != 2 || outline[1].Text != "Regional Outlook" || outline[1].Page != 1 {
				t.Errorf("outline[1] = %+v", outline[1])
			}

			// Verify StructText excludes running header/footer artifacts and preserves reading order.
			st := r.StructText()
			if strings.Contains(st, "Acme Corp") || strings.Contains(st, "Confidential") {
				t.Errorf("running header/footer leaked into StructText: %q", st)
			}
			for _, wantSub := range []string{"Quarterly Financial Summary", "Revenue grew 18%", "$12.4M", "Regional Outlook"} {
				if !strings.Contains(st, wantSub) {
					t.Errorf("StructText missing %q:\n%s", wantSub, st)
				}
			}

			// Verify /ParentTree /Nums maps every leaf MCID on both pages cleanly.
			rootDict, ok := r.resolve(r.Catalog()["StructTreeRoot"]).(Dict)
			if !ok {
				t.Fatal("missing StructTreeRoot dict")
			}
			ptDict, ok := r.resolve(rootDict["ParentTree"]).(Dict)
			if !ok {
				t.Fatal("missing ParentTree dict")
			}
			nums, ok := r.resolve(ptDict["Nums"]).(Array)
			if !ok || len(nums) != 4 { // [0 [...], 1 [...]]
				t.Fatalf("ParentTree /Nums = %#v, want 4 elements (2 page entries)", nums)
			}
			p0Arr, ok := r.resolve(nums[1]).(Array)
			if !ok || len(p0Arr) != 11 {
				t.Fatalf("page 0 ParentTree array len = %d, want 11", len(p0Arr))
			}
			for m, entry := range p0Arr {
				elemDict, ok := r.resolve(entry).(Dict)
				if !ok || elemDict["Type"] != Name("StructElem") {
					t.Errorf("page 0 ParentTree[%d] = %#v, want StructElem ref", m, entry)
				}
			}
			p1Arr, ok := r.resolve(nums[3]).(Array)
			if !ok || len(p1Arr) != 2 {
				t.Fatalf("page 1 ParentTree array len = %d, want 2", len(p1Arr))
			}

			// Validate structural compliance with qpdf --check when installed locally.
			if qpdfPath, err := exec.LookPath("qpdf"); err == nil {
				tmpFile := filepath.Join(t.TempDir(), "nested_tagged.pdf")
				if err := os.WriteFile(tmpFile, pdfBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(qpdfPath, "--check", tmpFile)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("qpdf --check failed (%v):\n%s", err, string(out))
				}
			}
		})
	}
}

func TestStructFlatBackwardCompatibility(t *testing.T) {
	// Verify existing flat docStructElem{role, page, mcid, actualText} usage
	// continues working identically after adding children.
	doc := New()
	p := doc.AddPageSize(A4)
	p.SetFont(Helvetica, 12)
	p.op("/P << /MCID 0 >> BDC")
	p.Text(72, 100, "Legacy flat paragraph.")
	p.op("EMC")
	p.nextMCID = 1
	doc.structElems = append(doc.structElems, docStructElem{
		role:       "P",
		page:       p,
		mcid:       0,
		actualText: "Legacy flat paragraph.",
	})

	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo failed: %v", err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	if !r.Tagged() || !r.MarkedTagged() {
		t.Fatal("expected Tagged + MarkedTagged")
	}
	if got := r.StructText(); got != "Legacy flat paragraph." {
		t.Errorf("StructText = %q, want %q", got, "Legacy flat paragraph.")
	}
}

func TestScanDetectRunningHeaderFooterKeys(t *testing.T) {
	// 5-page Letter document (792pt tall):
	// - Repeating header at y=36: "Acme Corp — Page 1 of 5" .. "Page 5 of 5"
	// - Repeating footer at y=756 on pages 1..4 (4/5 = 80% >= 60%, skips cover):
	//   "Confidential - Page i", "ii", "iii", "iv"
	// - Identical body text in middle of every page (y=200): must NOT be flagged!
	// - Unique top-band title on page 0 only (y=52): must NOT be flagged!
	const pageH = 792.0
	romans := []string{"", "i", "ii", "iii", "iv"}

	pages := make([]pageLayoutPlan, 5)
	heights := make([]float64, 5)
	for i := 0; i < 5; i++ {
		heights[i] = pageH
		var paras []convParagraph
		paras = append(paras, makeTestPara("P", 72, 36, 9,
			"Acme Corp — Page "+string(rune('1'+i))+" of 5", false))
		if i == 0 {
			paras = append(paras, makeTestPara("H1", 72, 56, 16, "Annual Report Cover", false))
		}
		paras = append(paras, makeTestPara("P", 72, 200, 11, "Standard recurring body clause.", false))
		if i >= 1 {
			paras = append(paras, makeTestPara("P", 72, 756, 9,
				"Confidential - Page "+romans[i], false))
		}
		pages[i] = pageLayoutPlan{paragraphs: paras}
	}

	hf := detectRunningHeaderFooterKeys(pages, heights)
	if len(hf) != 5 {
		t.Fatalf("expected header/footer flags on all 5 pages, got %v", hf)
	}
	for i := 0; i < 5; i++ {
		if hf[i][0] != "Header" {
			t.Errorf("page %d para 0 = %q, want Header", i, hf[i][0])
		}
		if i == 0 {
			if hf[0][1] != "" {
				t.Errorf("page 0 unique cover title falsely flagged as %q", hf[0][1])
			}
			if hf[0][2] != "" {
				t.Errorf("page 0 body clause falsely flagged as %q", hf[0][2])
			}
		} else {
			if hf[i][1] != "" {
				t.Errorf("page %d body clause falsely flagged as %q", i, hf[i][1])
			}
			if hf[i][2] != "Footer" {
				t.Errorf("page %d para 2 = %q, want Footer", i, hf[i][2])
			}
		}
	}

	// Must not activate on documents with fewer than 3 pages.
	if got := detectRunningHeaderFooterKeys(pages[:2], heights[:2]); len(got) != 0 {
		t.Errorf("expected nil/empty for 2-page doc, got %v", got)
	}

	// Verify normalization handles digits, Roman numerals, and real English words cleanly.
	cases := []struct {
		in   string
		want string
	}{
		{"Confidential — Page 1 of 12", "confidential — page # of #"},
		{"Confidential — Page 12 of 12", "confidential — page # of #"},
		{"  Appendix   IV  (Page  ix)  ", "appendix # (page #)"},
		{"Civil Engineering Review — Plan C", "civil engineering review — plan c"},
		{"Mid-Year Report v2", "mid-year report v#"},
	}
	for _, tc := range cases {
		if got := normalizeHeaderFooterText(tc.in); got != tc.want {
			t.Errorf("normalizeHeaderFooterText(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestScanAnalyzeCrossPageContinuity(t *testing.T) {
	t.Run("SplitParagraphAcrossPages", func(t *testing.T) {
		pages := []PageConvertReport{
			{
				Page: 0,
				Blocks: []ConvertedBlock{
					{Role: "H1", Text: "Executive Overview", X: 72, Y: 72, W: 220, H: 18, FontSize: 16},
					{Role: "P", Text: "First complete paragraph ending cleanly.", X: 72, Y: 120, W: 450, H: 14, FontSize: 11},
					{Role: "P", Text: "The independent review confirmed that all internal controls", X: 72, Y: 680, W: 450, H: 28, FontSize: 11},
					{Role: "Footer", Text: "Page 1 of 3", X: 260, Y: 760, W: 80, H: 10, FontSize: 9},
				},
			},
			{
				Page: 1,
				Blocks: []ConvertedBlock{
					{Role: "Header", Text: "Acme Audit Report", X: 72, Y: 32, W: 140, H: 10, FontSize: 9},
					// Continues from page 0 starting with lowercase rune.
					{Role: "P", Text: "remained effective throughout the fiscal year.", X: 72, Y: 80, W: 390, H: 14, FontSize: 11},
					// Ends without punctuation, continued by capitalized proper noun with matching font & margin.
					{Role: "P", Text: "We delivered the signed attestation to", X: 72, Y: 690, W: 350, H: 14, FontSize: 11},
				},
			},
			{
				Page: 2,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Acme Holdings on Monday morning.", X: 74, Y: 80, W: 320, H: 14, FontSize: 11},
					{Role: "P", Text: "This sentence ends with a period.", X: 72, Y: 690, W: 300, H: 14, FontSize: 11},
				},
			},
			{
				Page: 3,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Brand new paragraph after a period.", X: 72, Y: 80, W: 300, H: 14, FontSize: 11},
				},
			},
		}

		links, merged := analyzeCrossPageContinuity(pages, nil)
		if len(merged) != 0 {
			t.Fatalf("expected 0 merged tables, got %+v", merged)
		}
		if len(links) != 2 {
			t.Fatalf("expected 2 paragraph links (0->1 and 1->2), got %+v", links)
		}
		if links[0] != (CrossPageLink{FromPage: 0, ToPage: 1, FromBlock: 2, ToBlock: 1, Kind: "paragraph"}) {
			t.Errorf("links[0] = %+v", links[0])
		}
		if links[1] != (CrossPageLink{FromPage: 1, ToPage: 2, FromBlock: 2, ToBlock: 0, Kind: "paragraph"}) {
			t.Errorf("links[1] = %+v", links[1])
		}

		// Verify JSON tags serialize as snake_case cleanly.
		raw, err := json.Marshal(links[0])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"from_page":0`) || !strings.Contains(string(raw), `"kind":"paragraph"`) {
			t.Errorf("unexpected CrossPageLink JSON: %s", string(raw))
		}
	})

	t.Run("MultiPageTableWithRepeatedHeader", func(t *testing.T) {
		colBounds0 := [][2]float64{{60, 220}, {230, 340}, {350, 520}}
		// Slightly shifted column centers (within 20pt tolerance).
		colBounds1 := [][2]float64{{64, 224}, {232, 344}, {348, 518}}
		colBounds2 := [][2]float64{{58, 218}, {228, 338}, {352, 522}}

		pages := []PageConvertReport{
			{
				Page: 0,
				Blocks: []ConvertedBlock{
					{Role: "H1", Text: "Line Items", X: 60, Y: 60, W: 140, H: 18, FontSize: 16},
					{Role: "Footer", Text: "Page 1", X: 280, Y: 760, W: 50, H: 10, FontSize: 9},
				},
				TablesDetail: []ConvertedTable{{
					X: 60, Y: 540, W: 460, H: 190,
					NumRows: 3, NumCols: 3, ColBounds: colBounds0,
					Rows: [][]string{
						{"Item", "Qty", "Amount"},
						{"Consulting", "10", "$2,000"},
						{"Design", "5", "$1,250"},
					},
				}},
			},
			{
				Page: 1,
				Blocks: []ConvertedBlock{
					{Role: "Header", Text: "Invoice #42", X: 60, Y: 30, W: 100, H: 10, FontSize: 9},
				},
				TablesDetail: []ConvertedTable{{
					X: 64, Y: 72, W: 454, H: 660,
					NumRows: 3, NumCols: 3, ColBounds: colBounds1,
					Rows: [][]string{
						{"Item", "Qty", "Amount"}, // repeated header -> must be skipped!
						{"Engineering", "20", "$4,000"},
						{"QA", "8", "$1,200"},
					},
				}},
			},
			{
				Page: 2,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Total due within 30 days.", X: 60, Y: 280, W: 220, H: 14, FontSize: 11},
				},
				TablesDetail: []ConvertedTable{{
					X: 58, Y: 76, W: 464, H: 140,
					NumRows: 2, NumCols: 3, ColBounds: colBounds2,
					Rows: [][]string{
						{"Item", "Qty", "Amount"}, // repeated header -> must be skipped!
						{"Support", "4", "$600"},
					},
				}},
			},
		}

		links, merged := analyzeCrossPageContinuity(pages, nil)
		if len(links) != 2 {
			t.Fatalf("expected 2 table cross-page links, got %+v", links)
		}
		if links[0].Kind != "table" || links[0].FromPage != 0 || links[0].ToPage != 1 {
			t.Errorf("links[0] = %+v", links[0])
		}
		if links[1].Kind != "table" || links[1].FromPage != 1 || links[1].ToPage != 2 {
			t.Errorf("links[1] = %+v", links[1])
		}
		if len(merged) != 1 {
			t.Fatalf("expected 1 chained MergedTable across pages 0..2, got %+v", merged)
		}
		mt := merged[0]
		if mt.StartPage != 0 || mt.EndPage != 2 || mt.NumCols != 3 {
			t.Fatalf("MergedTable metadata = %+v", mt)
		}
		if len(mt.Rows) != 6 {
			t.Fatalf("MergedTable rows = %d, want 6 (1 header + 5 data rows): %#v", len(mt.Rows), mt.Rows)
		}
		if mt.Rows[0][0] != "Item" || mt.Rows[3][0] != "Engineering" || mt.Rows[5][0] != "Support" {
			t.Errorf("unexpected merged rows: %#v", mt.Rows)
		}

		// Verify JSON tags on MergedTable.
		raw, err := json.Marshal(mt)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"start_page":0`) || !strings.Contains(string(raw), `"end_page":2`) || !strings.Contains(string(raw), `"num_cols":3`) {
			t.Errorf("unexpected MergedTable JSON: %s", string(raw))
		}
	})

	t.Run("MisalignedTablesDoNotMerge", func(t *testing.T) {
		pages := []PageConvertReport{
			{
				Page: 0,
				TablesDetail: []ConvertedTable{{
					X: 60, Y: 540, W: 400, H: 180, NumCols: 2,
					ColBounds: [][2]float64{{60, 200}, {210, 460}},
					Rows:      [][]string{{"A", "B"}, {"1", "2"}},
				}},
			},
			{
				Page: 1,
				TablesDetail: []ConvertedTable{{
					X: 120, Y: 70, W: 400, H: 180, NumCols: 2,
					ColBounds: [][2]float64{{120, 300}, {310, 520}}, // > 20pt shift
					Rows:      [][]string{{"A", "B"}, {"3", "4"}},
				}},
			},
		}
		links, merged := analyzeCrossPageContinuity(pages, nil)
		if len(links) != 0 || len(merged) != 0 {
			t.Errorf("expected misaligned tables not to merge, got links=%+v merged=%+v", links, merged)
		}
	})
}

func TestScanExportersMarkdownPlainTextCSV(t *testing.T) {
	colBounds := [][2]float64{{60, 240}, {250, 480}}
	report := &ScanConvertReport{
		TotalPages: 2,
		Pages: []PageConvertReport{
			{
				Page: 0,
				Blocks: []ConvertedBlock{
					{Role: "Header", Text: "Acme Confidential — Page 1", X: 60, Y: 30, W: 200, H: 10, FontSize: 9},
					{Role: "H1", Text: "Annual Report", X: 60, Y: 80, W: 200, H: 20, FontSize: 18},
					{Role: "H2", Text: "Highlights", X: 60, Y: 120, W: 140, H: 15, FontSize: 14},
					{Role: "LI", Text: "• Strong customer growth", X: 72, Y: 150, W: 240, H: 12, FontSize: 11},
					{Role: "LI", Text: "- Expanded product catalog", X: 72, Y: 168, W: 260, H: 12, FontSize: 11},
					// Redundant TH/TD blocks covered by TablesDetail — must NOT duplicate in Markdown/PlainText!
					{Role: "TH", Text: "Region", X: 60, Y: 210, W: 100, H: 12, FontSize: 10, InTable: true},
					{Role: "TH", Text: "Notes", X: 250, Y: 210, W: 100, H: 12, FontSize: 10, InTable: true},
					{Role: "TD", Text: "North, West", X: 60, Y: 230, W: 120, H: 12, FontSize: 10, InTable: true},
					{Role: "TD", Text: `Top "A|B" tier`, X: 250, Y: 230, W: 140, H: 12, FontSize: 10, InTable: true},
					{Role: "P", Text: "This concluding paragraph begins on page one and", X: 60, Y: 680, W: 440, H: 14, FontSize: 11},
					{Role: "Footer", Text: "Page 1 of 2", X: 260, Y: 760, W: 80, H: 10, FontSize: 9},
				},
				TablesDetail: []ConvertedTable{{
					X: 60, Y: 205, W: 420, H: 50,
					NumRows: 2, NumCols: 2, ColBounds: colBounds,
					Rows: [][]string{
						{"Region", "Notes"},
						{"North, West", `Top "A|B" tier`},
					},
				}},
			},
			{
				Page: 1,
				Blocks: []ConvertedBlock{
					{Role: "Header", Text: "Acme Confidential — Page 2", X: 60, Y: 30, W: 200, H: 10, FontSize: 9},
					{Role: "P", Text: "finishes cleanly on page two.", X: 60, Y: 80, W: 240, H: 14, FontSize: 11},
					{Role: "Footer", Text: "Page 2 of 2", X: 260, Y: 760, W: 80, H: 10, FontSize: 9},
				},
			},
		},
	}

	md := report.Markdown()
	wantMDParts := []string{
		"# Annual Report",
		"## Highlights",
		"- Strong customer growth\n- Expanded product catalog",
		"| Region | Notes |\n| --- | --- |\n| North, West | Top \"A\\|B\" tier |",
		"This concluding paragraph begins on page one and finishes cleanly on page two.",
	}
	for _, want := range wantMDParts {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown() missing expected fragment %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "Acme Confidential") || strings.Contains(md, "Page 1 of 2") {
		t.Errorf("Markdown() leaked running header/footer:\n%s", md)
	}
	if strings.Count(md, "North, West") != 1 {
		t.Errorf("Markdown() duplicated table cell text (count=%d):\n%s", strings.Count(md, "North, West"), md)
	}

	pt := report.PlainText()
	if strings.Contains(pt, "Acme Confidential") || strings.Contains(pt, "Page 2 of 2") {
		t.Errorf("PlainText() leaked running header/footer:\n%s", pt)
	}
	if !strings.Contains(pt, "This concluding paragraph begins on page one and finishes cleanly on page two.") {
		t.Errorf("PlainText() failed to stitch cross-page paragraph:\n%s", pt)
	}
	if strings.Contains(pt, "# Annual Report") {
		t.Errorf("PlainText() should not include Markdown '#' prefixes:\n%s", pt)
	}
	if strings.Count(pt, "North, West") != 1 {
		t.Errorf("PlainText() duplicated table cell text:\n%s", pt)
	}

	// Test ToCSV RFC 4180 escaping (commas and quotes).
	csvStr := report.Pages[0].TablesDetail[0].ToCSV()
	cr := csv.NewReader(strings.NewReader(csvStr))
	recs, err := cr.ReadAll()
	if err != nil {
		t.Fatalf("csv.ReadAll failed: %v\nraw:\n%s", err, csvStr)
	}
	if len(recs) != 2 || recs[0][0] != "Region" || recs[1][0] != "North, West" || recs[1][1] != `Top "A|B" tier` {
		t.Errorf("unexpected CSV records: %#v", recs)
	}

	// Test WriteCSVTables writes exact files to disk.
	outDir := filepath.Join(t.TempDir(), "csv_out")
	paths, err := report.WriteCSVTables(outDir)
	if err != nil {
		t.Fatalf("WriteCSVTables failed: %v", err)
	}
	if len(paths) != 1 {
		t.Fatalf("WriteCSVTables returned %d paths, want 1: %v", len(paths), paths)
	}
	diskBytes, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(diskBytes) != csvStr {
		t.Errorf("disk CSV = %q, want %q", string(diskBytes), csvStr)
	}

	// Test multi-page merged table export in Markdown & PlainText (no duplicated header)
	// plus auto-suppressed untagged running headers across 3 pages.
	colB := [][2]float64{{60, 220}, {240, 420}}
	multiRep := &ScanConvertReport{
		TotalPages: 3,
		Pages: []PageConvertReport{
			{
				Page: 0,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Acme Memo — Page 1 of 3", X: 60, Y: 30, W: 160, H: 10, FontSize: 9},
					{Role: "H1", Text: "Schedule", X: 60, Y: 80, W: 120, H: 18, FontSize: 16},
					{Role: "P", Text: "Page 1", X: 280, Y: 760, W: 40, H: 10, FontSize: 9},
				},
				TablesDetail: []ConvertedTable{{
					X: 60, Y: 540, W: 360, H: 180, NumRows: 2, NumCols: 2, ColBounds: colB,
					Rows: [][]string{{"Task", "Owner"}, {"Design", "Alice"}},
				}},
			},
			{
				Page: 1,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Acme Memo — Page 2 of 3", X: 60, Y: 30, W: 160, H: 10, FontSize: 9},
					{Role: "P", Text: "Page 2", X: 280, Y: 760, W: 40, H: 10, FontSize: 9},
				},
				TablesDetail: []ConvertedTable{{
					X: 60, Y: 72, W: 360, H: 140, NumRows: 2, NumCols: 2, ColBounds: colB,
					Rows: [][]string{{"Task", "Owner"}, {"Build", "Bob"}},
				}},
			},
			{
				Page: 2,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Acme Memo — Page 3 of 3", X: 60, Y: 30, W: 160, H: 10, FontSize: 9},
					{Role: "P", Text: "Sign-off complete.", X: 60, Y: 100, W: 160, H: 12, FontSize: 11},
					{Role: "P", Text: "Page 3", X: 280, Y: 760, W: 40, H: 10, FontSize: 9},
				},
			},
		},
	}
	multiMD := multiRep.Markdown()
	if strings.Contains(multiMD, "Acme Memo") {
		t.Errorf("auto-detected running header leaked into Markdown:\n%s", multiMD)
	}
	wantMergedTableMD := "| Task | Owner |\n| --- | --- |\n| Design | Alice |\n| Build | Bob |"
	if !strings.Contains(multiMD, wantMergedTableMD) {
		t.Errorf("expected merged GFM table without duplicated header:\n%s", multiMD)
	}
	if strings.Count(multiMD, "| Task | Owner |") != 1 {
		t.Errorf("repeated table header appeared more than once:\n%s", multiMD)
	}
	multiPT := multiRep.PlainText()
	if strings.Contains(multiPT, "Acme Memo") {
		t.Errorf("auto-detected running header leaked into PlainText:\n%s", multiPT)
	}
	if !strings.Contains(multiPT, "Task\tOwner\nDesign\tAlice\nBuild\tBob") {
		t.Errorf("expected merged plain-text table:\n%s", multiPT)
	}

	// Nil / empty safety checks.
	var nilRep *ScanConvertReport
	if nilRep.Markdown() != "" || nilRep.PlainText() != "" {
		t.Error("nil report should export empty strings")
	}
	if p, err := nilRep.WriteCSVTables(t.TempDir()); err != nil || len(p) != 0 {
		t.Errorf("nil report WriteCSVTables = (%v, %v), want nil, nil", p, err)
	}
	if (ConvertedTable{}).ToCSV() != "" {
		t.Error("empty table ToCSV should be empty")
	}
}

func TestScanDetectLinksInConvertedLine(t *testing.T) {
	const fontSize = 11.0
	fontFor := func(s fontStyleKey) *Font {
		if s.bold {
			return HelveticaBold
		}
		return Helvetica
	}

	// Multi-span line containing https://, www., and email with trailing punctuation.
	text0 := "Docs: https://example.com/guide,"
	text1 := "(www.gopdf.dev/start);"
	text2 := "or email support+team@example.org)."
	w0 := Helvetica.TextWidth(text0, fontSize)
	w1 := HelveticaBold.TextWidth(" "+text1, fontSize)
	w2 := Helvetica.TextWidth(" "+text2, fontSize)
	totalW := w0 + w1 + w2

	line := convLine{
		spans: []convSpan{
			{text: text0, style: fontStyleKey{}, x0Pt: 72, x1Pt: 72 + w0},
			{text: text1, style: fontStyleKey{bold: true}, x0Pt: 72 + w0, x1Pt: 72 + w0 + w1},
			{text: text2, style: fontStyleKey{}, x0Pt: 72 + w0 + w1, x1Pt: 72 + totalW},
		},
		x0Pt:       72,
		x1Pt:       72 + totalW,
		y0Pt:       100,
		y1Pt:       112,
		baselinePt: 110,
		fontSizePt: fontSize,
	}

	links := detectLinksInConvertedLine(line, fontFor, fontSize)
	if len(links) != 3 {
		t.Fatalf("detected %d links, want 3: %+v", len(links), links)
	}

	wantURLs := []string{
		"https://example.com/guide",
		"https://www.gopdf.dev/start",
		"mailto:support+team@example.org",
	}
	for i, want := range wantURLs {
		if links[i].URL != want {
			t.Errorf("links[%d].URL = %q, want %q", i, links[i].URL, want)
		}
		if links[i].Y != 100 || links[i].H != 12 {
			t.Errorf("links[%d] Y/H = (%v,%v), want (100,12)", i, links[i].Y, links[i].H)
		}
		if links[i].W <= 0 {
			t.Errorf("links[%d].W = %v, want > 0", i, links[i].W)
		}
	}

	// Verify exact font advance box geometry for the first link ("https://example.com/guide").
	wantX0 := 72 + Helvetica.TextWidth("Docs: ", fontSize)
	wantW0 := Helvetica.TextWidth("https://example.com/guide", fontSize)
	if math.Abs(links[0].X-wantX0) > 0.01 || math.Abs(links[0].W-wantW0) > 0.01 {
		t.Errorf("link[0] box = (X=%.3f, W=%.3f), want (X=%.3f, W=%.3f)", links[0].X, links[0].W, wantX0, wantW0)
	}

	// Verify exact font advance box geometry for the bold second link ("www.gopdf.dev/start").
	wantX1 := 72 + w0 + HelveticaBold.TextWidth(" (", fontSize)
	wantW1 := HelveticaBold.TextWidth("www.gopdf.dev/start", fontSize)
	if math.Abs(links[1].X-wantX1) > 0.01 || math.Abs(links[1].W-wantW1) > 0.01 {
		t.Errorf("link[1] box = (X=%.3f, W=%.3f), want (X=%.3f, W=%.3f)", links[1].X, links[1].W, wantX1, wantW1)
	}

	// Verify links wire cleanly into Page.LinkURL and round-trip through PDF Reader.
	doc := New()
	p := doc.AddPageSize(Letter)
	for _, lk := range links {
		p.LinkURL(lk.X, lk.Y, lk.W, lk.H, lk.URL)
	}
	r := NewReaderOrFail(t, docBytes(t, doc))
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatalf("r.Annotations(0) failed: %v", err)
	}
	if len(annots) != 3 {
		t.Fatalf("PDF Link annotations = %d, want 3", len(annots))
	}
	for i, want := range wantURLs {
		if annots[i].URL != want {
			t.Errorf("annot[%d].URL = %q, want %q", i, annots[i].URL, want)
		}
	}

	// Edge cases: balanced parens in Wikipedia URL, explicit mailto:, colon-prefixed
	// www., no duplicate match for https://www.example.com/user@host, and no false positives.
	edgeLine := convLine{
		spans: []convSpan{{
			text: "See https://en.wikipedia.org/wiki/PDF_(format). Site:www.example.com/docs' Also https://www.example.com/user@host and mailto:ops@example.net; ignore www. and https://",
		}},
		x0Pt:       50,
		baselinePt: 200,
		fontSizePt: 10,
	}
	edgeLinks := detectLinksInConvertedLine(edgeLine, nil, 10)
	wantEdge := []string{
		"https://en.wikipedia.org/wiki/PDF_(format)",
		"https://www.example.com/docs",
		"https://www.example.com/user@host",
		"mailto:ops@example.net",
	}
	if len(edgeLinks) != len(wantEdge) {
		t.Fatalf("edgeLinks = %+v, want %v", edgeLinks, wantEdge)
	}
	for i, want := range wantEdge {
		if edgeLinks[i].URL != want {
			t.Errorf("edgeLinks[%d].URL = %q, want %q", i, edgeLinks[i].URL, want)
		}
	}

	// Verify horizontal Tz scaling (110% stretched line) scales link box width accurately.
	stretchTxt := "Go to https://example.com"
	natW := Helvetica.TextWidth(stretchTxt, 12)
	stretchLine := convLine{
		spans:      []convSpan{{text: stretchTxt}},
		x0Pt:       40,
		x1Pt:       40 + natW*1.10,
		y0Pt:       80,
		y1Pt:       94,
		baselinePt: 92,
		fontSizePt: 12,
	}
	stretchLinks := detectLinksInConvertedLine(stretchLine, nil, 12)
	if len(stretchLinks) != 1 {
		t.Fatalf("stretchLinks = %+v, want 1", stretchLinks)
	}
	wantStretchX := 40 + 1.10*Helvetica.TextWidth("Go to ", 12)
	wantStretchW := 1.10 * Helvetica.TextWidth("https://example.com", 12)
	if math.Abs(stretchLinks[0].X-wantStretchX) > 0.05 || math.Abs(stretchLinks[0].W-wantStretchW) > 0.05 {
		t.Errorf("stretched link box = (X=%.3f, W=%.3f), want (X=%.3f, W=%.3f)",
			stretchLinks[0].X, stretchLinks[0].W, wantStretchX, wantStretchW)
	}
}

func TestStructArtifactOnlyPageAndBackToBackTables(t *testing.T) {
	doc := New()
	doc.docLang = "en"

	// Page 0: ONLY a running header artifact -> zero struct leaves on page 0.
	p0 := doc.AddPageSize(Letter)
	paras0 := []convParagraph{
		makeTestPara("Header", 72, 36, 9, "Cover Header Only", false),
		{}, // empty paragraph -> ignored cleanly
	}
	elems0, mcids0 := emitTaggedTestPage(doc, p0, paras0, nil)
	if len(elems0) != 0 || mcids0[0] != -1 || mcids0[1] != -1 {
		t.Fatalf("expected 0 struct elems on artifact-only page, got elems=%d mcids=%v", len(elems0), mcids0)
	}

	// Page 1: non-zero startMCID (2) and two back-to-back tables (all-TH after pure-TD).
	p1 := doc.AddPageSize(Letter)
	p1.nextMCID = 2
	paras1 := []convParagraph{
		makeTestPara("TH", 72, 100, 10, "A", true),
		makeTestPara("TD", 72, 120, 10, "1", true),
		makeTestPara("TH", 72, 160, 10, "B", true),
		makeTestPara("TD", 72, 180, 10, "2", true),
	}
	elems1, mcids1 := emitTaggedTestPage(doc, p1, paras1, nil)
	if len(elems1) != 2 || elems1[0].role != "Table" || elems1[1].role != "Table" {
		t.Fatalf("expected 2 separate Table containers, got %+v", elems1)
	}
	if mcids1[0] != 2 || mcids1[3] != 5 || p1.nextMCID != 6 {
		t.Fatalf("unexpected MCIDs with startMCID=2: mcids=%v nextMCID=%d", mcids1, p1.nextMCID)
	}
	doc.structElems = append(doc.structElems, elems1...)

	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo failed: %v", err)
	}
	pdfBytes := buf.Bytes()

	r := NewReaderOrFail(t, pdfBytes)
	tree := r.Structure()
	if len(tree) != 1 || len(tree[0].Children) != 2 {
		t.Fatalf("unexpected structure tree: %+v", tree)
	}
	if tree[0].Children[0].Page != 1 || tree[0].Children[1].Page != 1 {
		t.Errorf("expected both tables on page 1, got %d and %d", tree[0].Children[0].Page, tree[0].Children[1].Page)
	}

	if qpdfPath, err := exec.LookPath("qpdf"); err == nil {
		tmpFile := filepath.Join(t.TempDir(), "artifact_page_tagged.pdf")
		if err := os.WriteFile(tmpFile, pdfBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(qpdfPath, "--check", tmpFile).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check failed (%v):\n%s", err, string(out))
		}
	}
}
