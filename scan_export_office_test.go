package gopdf

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

// readZipEntries opens an in-memory ZIP archive, reads every entry, and
// validates that every .xml / .rels file parses cleanly as well-formed XML.
func readZipEntries(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip.NewReader failed: %v", err)
	}
	entries := make(map[string]string, len(zr.File))
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("opening zip entry %s: %v", f.Name, err)
		}
		raw, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("reading zip entry %s: %v", f.Name, err)
		}
		entries[f.Name] = string(raw)

		if strings.HasSuffix(f.Name, ".xml") || strings.HasSuffix(f.Name, ".rels") {
			dec := xml.NewDecoder(bytes.NewReader(raw))
			for {
				if _, err := dec.Token(); err != nil {
					if err == io.EOF {
						break
					}
					t.Fatalf("invalid XML in %s: %v\n%s", f.Name, err, string(raw))
				}
			}
		}
	}
	return entries
}

// ===========================================================================
// DOCX Exporter Tests
// ===========================================================================

func TestDOCXStructureStylesListsTablesSpansAndPageBreaks(t *testing.T) {
	report := &ScanConvertReport{
		TotalPages: 3,
		Pages: []PageConvertReport{
			{
				Page: 0,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Acme Corp — Page 1", X: 72, Y: 28, W: 160, H: 12, Lines: 1},
					{Role: "Artifact", Text: "DRAFT WATERMARK", X: 200, Y: 400, W: 200, H: 20, Lines: 1},
					{Role: "H1", Text: `Annual "Alpha & Beta" <Report>`, X: 72, Y: 80, W: 350, H: 20, Lines: 1},
					{Role: "H2", Text: "Executive Summary", X: 72, Y: 115, W: 250, H: 16, Lines: 1},
					{Role: "H3", Text: "Key Highlights", X: 72, Y: 140, W: 200, H: 14, Lines: 1},
					{Role: "P", Text: "Our ef\uFB01cient docu-\nment pipeline handles <xml> & \x00 control bytes.", X: 72, Y: 165, W: 440, H: 28, Lines: 2},
					{Role: "LI", Text: "• Bullet first item", X: 84, Y: 205, W: 300, H: 14, Lines: 1},
					{Role: "LI", Text: "1. Ordered step one", X: 84, Y: 225, W: 300, H: 14, Lines: 1},
					{Role: "TH", Text: "Summary", X: 72, Y: 260, W: 200, H: 16, Lines: 1, InTable: true},
					{Role: "P", Text: "Confidential 1", X: 72, Y: 745, W: 120, H: 12, Lines: 1},
				},
				TablesDetail: []ConvertedTable{
					{
						X: 72, Y: 255, W: 420, H: 120, NumRows: 3, NumCols: 3,
						ColBounds: [][2]float64{{72, 212}, {212, 352}, {352, 492}},
						Rows: [][]string{
							{"Summary", "", "Amount"},
							{"North", "Q1", "$1,200"},
							{"", "Q2", "$1,450"},
						},
						Spans: []TableCellSpan{
							{Row: 0, Col: 0, RowSpan: 1, ColSpan: 2, Text: "Summary", IsHeader: true},
							{Row: 0, Col: 2, RowSpan: 1, ColSpan: 1, Text: "Amount", IsHeader: true},
							{Row: 1, Col: 0, RowSpan: 2, ColSpan: 1, Text: "North"},
							{Row: 1, Col: 1, RowSpan: 1, ColSpan: 1, Text: "Q1"},
							{Row: 1, Col: 2, RowSpan: 1, ColSpan: 1, Text: "$1,200"},
							{Row: 2, Col: 1, RowSpan: 1, ColSpan: 1, Text: "Q2"},
							{Row: 2, Col: 2, RowSpan: 1, ColSpan: 1, Text: "$1,450"},
						},
					},
				},
				KeyValues: []ConvertedKeyValue{
					{Key: "Invoice Number", Value: "INV-2026-001", Confidence: 0.98},
					{Key: "Total Due", Value: "$2,650.00", Confidence: 0.95},
				},
			},
			{
				Page: 1,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Acme Corp — Page 2", X: 72, Y: 28, W: 160, H: 12, Lines: 1},
					{Role: "P", Text: "Second page narrative paragraph.", X: 72, Y: 100, W: 400, H: 16, Lines: 1},
					{Role: "P", Text: "Confidential 2", X: 72, Y: 745, W: 120, H: 12, Lines: 1},
				},
			},
			{
				Page: 2,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Acme Corp — Page 3", X: 72, Y: 28, W: 160, H: 12, Lines: 1},
					{Role: "P", Text: "Third page concluding remarks.", X: 72, Y: 100, W: 400, H: 16, Lines: 1},
					{Role: "P", Text: "Confidential 3", X: 72, Y: 745, W: 120, H: 12, Lines: 1},
				},
			},
		},
	}

	docxBytes, err := report.DOCX()
	if err != nil {
		t.Fatalf("DOCX() failed: %v", err)
	}
	entries := readZipEntries(t, docxBytes)

	requiredParts := []string{
		"[Content_Types].xml",
		"_rels/.rels",
		"word/document.xml",
		"word/_rels/document.xml.rels",
		"word/styles.xml",
		"word/numbering.xml",
	}
	for _, part := range requiredParts {
		if _, ok := entries[part]; !ok {
			t.Fatalf("missing required OOXML DOCX part %q", part)
		}
	}

	docXML := entries["word/document.xml"]

	// Verify headings mapped to Heading1/Heading2/Heading3.
	for _, want := range []string{
		`<w:pStyle w:val="Heading1"/>`,
		`<w:pStyle w:val="Heading2"/>`,
		`<w:pStyle w:val="Heading3"/>`,
		`Annual &quot;Alpha &amp; Beta&quot; &lt;Report&gt;`,
	} {
		if !strings.Contains(docXML, want) {
			t.Errorf("document.xml missing %q", want)
		}
	}

	// Verify OCR prose normalization (ligature + wrapped hyphen + XML escaping).
	if !strings.Contains(docXML, "Our efficient document pipeline handles &lt;xml&gt; &amp;  control bytes.") {
		t.Errorf("OCR prose cleanup not applied cleanly in document.xml:\n%s", docXML)
	}

	// Verify list items use ListParagraph + numbering (bullet numId=1 and decimal numId=2).
	if !strings.Contains(docXML, `<w:numId w:val="1"/>`) || !strings.Contains(docXML, `Bullet first item`) {
		t.Errorf("missing bullet list numbering in document.xml")
	}
	if !strings.Contains(docXML, `<w:numId w:val="2"/>`) || !strings.Contains(docXML, `Ordered step one`) {
		t.Errorf("missing decimal list numbering in document.xml")
	}

	// Verify Artifact and repeating running headers/footers are omitted.
	for _, forbidden := range []string{"DRAFT WATERMARK", "Acme Corp", "Confidential 1", "Confidential 2", "Confidential 3"} {
		if strings.Contains(docXML, forbidden) {
			t.Errorf("document.xml should omit Artifact/running header/footer %q", forbidden)
		}
	}

	// Verify real <w:tbl> with <w:tblHeader/>, <w:gridSpan w:val="2"/>, <w:vMerge w:val="restart"/>, <w:vMerge/>.
	for _, want := range []string{
		`<w:tblHeader/>`,
		`<w:gridSpan w:val="2"/>`,
		`<w:vMerge w:val="restart"/>`,
		`<w:vMerge/>`,
	} {
		if !strings.Contains(docXML, want) {
			t.Errorf("document.xml missing OOXML table element %q", want)
		}
	}

	// Verify page breaks between pages (3 pages + 1 Key-Value summary section = 3 page breaks).
	if got := strings.Count(docXML, `<w:br w:type="page"/>`); got != 3 {
		t.Errorf("page break count = %d, want 3", got)
	}

	// Verify Key-Values summary table appended.
	if !strings.Contains(docXML, "Extracted Key-Value Fields") || !strings.Contains(docXML, "INV-2026-001") {
		t.Errorf("missing Key-Values summary table in document.xml")
	}

	// Structurally verify OOXML <w:tbl> column grid invariant on the first table:
	// every <w:tr> must have sum(gridSpan) == len(<w:gridCol>).
	type wVal struct {
		Val int `xml:"val,attr"`
	}
	type wTcPr struct {
		GridSpan *wVal `xml:"gridSpan"`
	}
	type wTc struct {
		Pr wTcPr `xml:"tcPr"`
	}
	type wTr struct {
		Cells []wTc `xml:"tc"`
	}
	type wTblGrid struct {
		Cols []struct{} `xml:"gridCol"`
	}
	type wTbl struct {
		Grid wTblGrid `xml:"tblGrid"`
		Rows []wTr    `xml:"tr"`
	}
	type wBody struct {
		Tables []wTbl `xml:"tbl"`
	}
	type wDoc struct {
		Body wBody `xml:"body"`
	}
	var parsed wDoc
	if err := xml.Unmarshal([]byte(docXML), &parsed); err != nil {
		t.Fatalf("xml.Unmarshal(document.xml): %v", err)
	}
	if len(parsed.Body.Tables) != 2 {
		t.Fatalf("parsed %d tables, want 2 (1 body table + 1 KV table)", len(parsed.Body.Tables))
	}
	for ti, tbl := range parsed.Body.Tables {
		nCols := len(tbl.Grid.Cols)
		for ri, row := range tbl.Rows {
			sum := 0
			for _, tc := range row.Cells {
				sp := 1
				if tc.Pr.GridSpan != nil && tc.Pr.GridSpan.Val > 0 {
					sp = tc.Pr.GridSpan.Val
				}
				sum += sp
			}
			if sum != nCols {
				t.Errorf("table[%d] row[%d] sum(gridSpan) = %d, want %d", ti, ri, sum, nCols)
			}
		}
	}
}

func TestDOCXNilAndEmptyReportAndNilWriter(t *testing.T) {
	var nilReport *ScanConvertReport
	if err := nilReport.WriteDOCX(nil); err == nil {
		t.Fatal("expected error for WriteDOCX(nil)")
	}
	data, err := nilReport.DOCX()
	if err != nil {
		t.Fatalf("nilReport.DOCX() failed: %v", err)
	}
	entries := readZipEntries(t, data)
	if !strings.Contains(entries["word/document.xml"], "<w:p/>") {
		t.Errorf("expected empty fallback paragraph in minimal DOCX")
	}
}

// ===========================================================================
// XLSX Exporter Tests
// ===========================================================================

func TestXLSXMultiSheetMergedTablesSpansAndNumericTypes(t *testing.T) {
	report := &ScanConvertReport{
		TotalPages:   3,
		ScannedPages: 3,
		TotalWords:   240,
		Pages: []PageConvertReport{
			{
				Page: 0,
				KeyValues: []ConvertedKeyValue{
					{Key: "Client", Value: "Acme Holdings", Confidence: 0.97},
					{Key: "Total Amount", Value: "$12,345.67", Confidence: 0.94},
				},
				TablesDetail: []ConvertedTable{
					// Standalone table 0 on page 0 (with numeric, currency, commas, and string IDs)
					{
						X: 72, Y: 120, W: 420, H: 110, NumRows: 3, NumCols: 4,
						ColBounds: [][2]float64{{72, 170}, {170, 270}, {270, 380}, {380, 492}},
						Rows: [][]string{
							{"Code", "Description", "Qty", "Price"},
							{"00123", "Widget A", "1,250", "$1,234.56"},
							{"00456", "Tax Rate", "12.5%", "-€99.95"},
						},
					},
					// Start of cross-page merged table at bottom of page 0
					{
						X: 72, Y: 520, W: 400, H: 180, NumRows: 3, NumCols: 3,
						ColBounds: [][2]float64{{72, 200}, {200, 330}, {330, 472}},
						Rows: [][]string{
							{"Region", "Units", "Revenue"},
							{"EMEA", "400", "£42,000"},
							{"APAC", "350", "$38,500.50"},
						},
					},
				},
			},
			{
				Page: 1,
				KeyValues: []ConvertedKeyValue{
					{Key: "Date", Value: "2026-04-01", Confidence: 0.99},
				},
				TablesDetail: []ConvertedTable{
					// Continuation of cross-page merged table at top of page 1 (with repeated header!)
					{
						X: 72, Y: 80, W: 400, H: 140, NumRows: 3, NumCols: 3,
						ColBounds: [][2]float64{{72, 200}, {200, 330}, {330, 472}},
						Rows: [][]string{
							{"Region", "Units", "Revenue"},
							{"AMER", "510", "55000"},
							{"LATAM", "120", "-12.75"},
						},
					},
				},
			},
			{
				Page: 2,
				TablesDetail: []ConvertedTable{
					// Spanned table on page 2 with ColSpan=2 and RowSpan=2
					{
						X: 72, Y: 200, W: 400, H: 120, NumRows: 3, NumCols: 3,
						Rows: [][]string{
							{"Category", "", "Total"},
							{"Hardware", "Servers", "100"},
							{"", "Switches", "250"},
						},
						Spans: []TableCellSpan{
							{Row: 0, Col: 0, RowSpan: 1, ColSpan: 2, Text: "Category", IsHeader: true},
							{Row: 0, Col: 2, RowSpan: 1, ColSpan: 1, Text: "Total", IsHeader: true},
							{Row: 1, Col: 0, RowSpan: 2, ColSpan: 1, Text: "Hardware"},
							{Row: 1, Col: 1, RowSpan: 1, ColSpan: 1, Text: "Servers"},
							{Row: 1, Col: 2, RowSpan: 1, ColSpan: 1, Text: "100"},
							{Row: 2, Col: 1, RowSpan: 1, ColSpan: 1, Text: "Switches"},
							{Row: 2, Col: 2, RowSpan: 1, ColSpan: 1, Text: "250"},
						},
					},
				},
			},
		},
	}

	xlsxBytes, err := report.XLSX()
	if err != nil {
		t.Fatalf("XLSX() failed: %v", err)
	}
	entries := readZipEntries(t, xlsxBytes)

	// Expect 4 sheets:
	// 1. Summary
	// 2. Page 1 Table 1 (standalone)
	// 3. Merged Table 1 (P1-P2) (stitched cross-page table — NO separate fragment sheet!)
	// 4. Page 3 Table 1 (spanned)
	for _, part := range []string{
		"[Content_Types].xml",
		"_rels/.rels",
		"xl/workbook.xml",
		"xl/_rels/workbook.xml.rels",
		"xl/styles.xml",
		"xl/sharedStrings.xml",
		"xl/worksheets/sheet1.xml",
		"xl/worksheets/sheet2.xml",
		"xl/worksheets/sheet3.xml",
		"xl/worksheets/sheet4.xml",
	} {
		if _, ok := entries[part]; !ok {
			t.Fatalf("missing required OOXML XLSX part %q", part)
		}
	}
	if _, extra := entries["xl/worksheets/sheet5.xml"]; extra {
		t.Fatalf("unexpected 5th sheet: merged table fragments should have been combined")
	}

	// Parse sharedStrings.xml so we can decode every shared string cell!
	type xlSI struct {
		T string `xml:"t"`
	}
	type xlSST struct {
		Count       int    `xml:"count,attr"`
		UniqueCount int    `xml:"uniqueCount,attr"`
		Items       []xlSI `xml:"si"`
	}
	var sst xlSST
	if err := xml.Unmarshal([]byte(entries["xl/sharedStrings.xml"]), &sst); err != nil {
		t.Fatalf("unmarshal sharedStrings.xml: %v", err)
	}
	if sst.UniqueCount != len(sst.Items) {
		t.Errorf("sharedStrings uniqueCount=%d != len(si)=%d", sst.UniqueCount, len(sst.Items))
	}

	// Helper to parse worksheet cells and merges.
	type xlCell struct {
		Ref   string `xml:"r,attr"`
		Style string `xml:"s,attr"`
		Type  string `xml:"t,attr"`
		Value string `xml:"v"`
	}
	type xlRow struct {
		Num   int      `xml:"r,attr"`
		Cells []xlCell `xml:"c"`
	}
	type xlMerge struct {
		Ref string `xml:"ref,attr"`
	}
	type xlSheet struct {
		Rows   []xlRow   `xml:"sheetData>row"`
		Merges []xlMerge `xml:"mergeCells>mergeCell"`
	}
	parseSheet := func(name string) map[string]xlCell {
		var sh xlSheet
		if err := xml.Unmarshal([]byte(entries[name]), &sh); err != nil {
			t.Fatalf("unmarshal %s: %v", name, err)
		}
		out := make(map[string]xlCell)
		for _, r := range sh.Rows {
			for _, c := range r.Cells {
				out[c.Ref] = c
			}
		}
		return out
	}
	cellText := func(c xlCell) string {
		if c.Type == "s" {
			var idx int
			if _, err := json.Marshal(c.Value); err == nil {
				for _, ch := range c.Value {
					idx = idx*10 + int(ch-'0')
				}
			}
			if idx < 0 || idx >= len(sst.Items) {
				t.Fatalf("shared string index %d out of range [0,%d)", idx, len(sst.Items))
			}
			return sst.Items[idx].T
		}
		return c.Value
	}

	// Sheet 1 (Summary): verify stats + KeyValues present.
	s1 := parseSheet("xl/worksheets/sheet1.xml")
	if s1["A1"].Style != "1" || cellText(s1["A1"]) != "Metric" {
		t.Errorf("Summary A1 = %+v (text %q), want bold Metric", s1["A1"], cellText(s1["A1"]))
	}
	if s1["B2"].Type != "n" || s1["B2"].Value != "3" {
		t.Errorf("Summary Total Pages B2 = %+v, want numeric 3", s1["B2"])
	}
	// KeyValues section starts at row 12 (1 header + 9 stat rows + 1 blank row + KV header at row 12).
	if s1["A12"].Style != "1" || cellText(s1["A12"]) != "Page" || cellText(s1["D12"]) != "Confidence" {
		t.Errorf("Summary KV header row 12 = A12:%q D12:%q", cellText(s1["A12"]), cellText(s1["D12"]))
	}
	if s1["C14"].Type != "n" || s1["C14"].Value != "12345.67" {
		t.Errorf("Summary KV currency Total Amount C14 = %+v, want numeric 12345.67", s1["C14"])
	}
	if s1["C15"].Type != "s" || cellText(s1["C15"]) != "2026-04-01" {
		t.Errorf("Summary KV date C15 = %+v (%q), want string 2026-04-01", s1["C15"], cellText(s1["C15"]))
	}

	// Sheet 2 (Page 1 Table 1): verify numeric vs string auto-detection and bold headers.
	s2 := parseSheet("xl/worksheets/sheet2.xml")
	if s2["A1"].Style != "1" || s2["D1"].Style != "1" {
		t.Errorf("expected bold header style s=1 on sheet2 row 1")
	}
	// Leading-zero code "00123" MUST remain shared string t="s"!
	if s2["A2"].Type != "s" || cellText(s2["A2"]) != "00123" {
		t.Errorf("sheet2 A2 = %+v (%q), want shared string 00123", s2["A2"], cellText(s2["A2"]))
	}
	// Comma-grouped "1,250" -> t="n" 1250
	if s2["C2"].Type != "n" || s2["C2"].Value != "1250" {
		t.Errorf("sheet2 C2 = %+v, want numeric 1250", s2["C2"])
	}
	// Currency "$1,234.56" -> t="n" 1234.56
	if s2["D2"].Type != "n" || s2["D2"].Value != "1234.56" {
		t.Errorf("sheet2 D2 = %+v, want numeric 1234.56", s2["D2"])
	}
	// Percentage "12.5%" -> shared string t="s"
	if s2["C3"].Type != "s" || cellText(s2["C3"]) != "12.5%" {
		t.Errorf("sheet2 C3 = %+v (%q), want shared string 12.5%%", s2["C3"], cellText(s2["C3"]))
	}
	// Negative Euro "-€99.95" -> t="n" -99.95
	if s2["D3"].Type != "n" || s2["D3"].Value != "-99.95" {
		t.Errorf("sheet2 D3 = %+v, want numeric -99.95", s2["D3"])
	}

	// Sheet 3 (Merged Table P1-P2): 1 header + 4 data rows (repeated header deduplicated!).
	var sh3 xlSheet
	if err := xml.Unmarshal([]byte(entries["xl/worksheets/sheet3.xml"]), &sh3); err != nil {
		t.Fatalf("unmarshal sheet3.xml: %v", err)
	}
	if len(sh3.Rows) != 5 {
		t.Fatalf("merged table sheet3 has %d rows, want 5 (1 header + 4 stitched data rows)", len(sh3.Rows))
	}
	s3 := parseSheet("xl/worksheets/sheet3.xml")
	if s3["C2"].Type != "n" || s3["C2"].Value != "42000" {
		t.Errorf("sheet3 C2 (£42,000) = %+v, want numeric 42000", s3["C2"])
	}
	if s3["C5"].Type != "n" || s3["C5"].Value != "-12.75" {
		t.Errorf("sheet3 C5 (-12.75) = %+v, want numeric -12.75", s3["C5"])
	}

	// Sheet 4 (Spanned Table): verify <mergeCells> for ColSpan=2 (A1:B1) and RowSpan=2 (A2:A3).
	var sh4 xlSheet
	if err := xml.Unmarshal([]byte(entries["xl/worksheets/sheet4.xml"]), &sh4); err != nil {
		t.Fatalf("unmarshal sheet4.xml: %v", err)
	}
	if len(sh4.Merges) != 2 {
		t.Fatalf("sheet4 mergeCells count = %d, want 2: %+v", len(sh4.Merges), sh4.Merges)
	}
	if sh4.Merges[0].Ref != "A1:B1" || sh4.Merges[1].Ref != "A2:A3" {
		t.Errorf("sheet4 merges = %+v, want [A1:B1, A2:A3]", sh4.Merges)
	}
}

func TestXLSXSheetNameSanitizationAndUniqueness(t *testing.T) {
	used := make(map[string]bool)
	inputs := []string{
		`Sales: Q1/Q2 [2026] *?\Summary Of All Divisions Exceeding Limit`,
		`Sales: Q1/Q2 [2026] *?\Summary Of All Divisions Exceeding Limit`,
		`sales: q1/q2 [2026] *?\summary of all divisions exceeding limit`,
		`'''?/*[]:'''`,
		`Normal`,
		`normal`,
	}
	seenLower := make(map[string]bool)
	for i, in := range inputs {
		got := sanitizeExcelSheetName(in, used)
		if got == "" {
			t.Fatalf("input[%d] produced empty sheet name", i)
		}
		if utf8.RuneCountInString(got) > 31 {
			t.Errorf("input[%d] sheet name %q exceeds 31 chars (%d)", i, got, utf8.RuneCountInString(got))
		}
		if strings.ContainsAny(got, `\/?*[]:`) {
			t.Errorf("input[%d] sheet name %q still contains illegal Excel chars", i, got)
		}
		if strings.HasPrefix(got, "'") || strings.HasSuffix(got, "'") {
			t.Errorf("input[%d] sheet name %q has leading/trailing apostrophe", i, got)
		}
		low := strings.ToLower(got)
		if seenLower[low] {
			t.Errorf("input[%d] sheet name %q is not case-insensitively unique", i, got)
		}
		seenLower[low] = true
	}
}

func TestXLSXManualMergedTablesAndNilWriter(t *testing.T) {
	var nilReport *ScanConvertReport
	if err := nilReport.WriteXLSX(nil); err == nil {
		t.Fatal("expected error for WriteXLSX(nil)")
	}
	emptyXLSX, err := nilReport.XLSX()
	if err != nil {
		t.Fatalf("nilReport.XLSX() failed: %v", err)
	}
	entries := readZipEntries(t, emptyXLSX)
	if _, ok := entries["xl/worksheets/sheet1.xml"]; !ok {
		t.Fatal("expected Summary sheet1.xml even for nil report")
	}

	// Manually supplied MergedTables without CrossPageLinks should stitch into one table sheet.
	manual := &ScanConvertReport{
		TotalPages: 2,
		Pages: []PageConvertReport{
			{
				Page: 0,
				TablesDetail: []ConvertedTable{
					{NumCols: 2, Rows: [][]string{{"Item", "Cost"}, {"A", "10"}}},
				},
			},
			{
				Page: 1,
				TablesDetail: []ConvertedTable{
					{NumCols: 2, Rows: [][]string{{"Item", "Cost"}, {"B", "20"}}},
				},
			},
		},
		MergedTables: []MergedTable{
			{
				StartPage: 0, EndPage: 1, NumCols: 2,
				Rows: [][]string{{"Item", "Cost"}, {"A", "10"}, {"B", "20"}},
			},
		},
	}
	b, err := manual.XLSX()
	if err != nil {
		t.Fatalf("manual.XLSX() failed: %v", err)
	}
	mEntries := readZipEntries(t, b)
	if _, ok := mEntries["xl/worksheets/sheet2.xml"]; !ok {
		t.Fatal("expected merged table sheet2.xml")
	}
	if _, extra := mEntries["xl/worksheets/sheet3.xml"]; extra {
		t.Fatal("unexpected duplicate fragment sheet3.xml for manually supplied MergedTables")
	}
}

// ===========================================================================
// RAG / LLM JSONL Chunk Exporter Tests
// ===========================================================================

func TestRAGSectionPathCrossPageStitchingTablesKeyValuesAndJSONL(t *testing.T) {
	report := &ScanConvertReport{
		TotalPages: 2,
		Pages: []PageConvertReport{
			{
				Page: 0,
				Blocks: []ConvertedBlock{
					{Role: "Header", Text: "Running Header Page 1", X: 72, Y: 20, W: 200, H: 12},
					{Role: "Artifact", Text: "Watermark", X: 200, Y: 400, W: 100, H: 20},
					{Role: "H1", Text: "1. Financial Results", X: 72, Y: 70, W: 300, H: 20},
					{Role: "H2", Text: "1.1 Revenue", X: 72, Y: 100, W: 240, H: 16},
					{Role: "H3", Text: "North America", X: 72, Y: 125, W: 200, H: 14},
					{Role: "P", Text: "Revenue expanded significantly across enterprise accounts and con-", X: 72, Y: 620, W: 440, H: 28},
					{Role: "Footer", Text: "Page 1 of 2", X: 250, Y: 760, W: 100, H: 12},
				},
				KeyValues: []ConvertedKeyValue{
					{Key: "Fiscal Year", Value: "2026", X: 72, Y: 160, W: 150, H: 14, Confidence: 0.99},
				},
			},
			{
				Page: 1,
				Blocks: []ConvertedBlock{
					{Role: "Header", Text: "Running Header Page 2", X: 72, Y: 20, W: 200, H: 12},
					{Role: "P", Text: "tinued accelerating through the fourth quarter.", X: 72, Y: 75, W: 440, H: 16},
					{Role: "H2", Text: "1.2 Cost Breakdown", X: 72, Y: 120, W: 240, H: 16},
					{Role: "LI", Text: "• Cloud infrastructure optimized", X: 84, Y: 150, W: 300, H: 14},
					{Role: "LI", Text: "• Automated QA reduced rework", X: 84, Y: 170, W: 300, H: 14},
					{Role: "TH", Text: "Category", X: 72, Y: 220, W: 150, H: 14, InTable: true},
					{Role: "Footer", Text: "Page 2 of 2", X: 250, Y: 760, W: 100, H: 12},
				},
				TablesDetail: []ConvertedTable{
					{
						X: 72, Y: 215, W: 400, H: 90, NumRows: 3, NumCols: 2,
						Rows: [][]string{
							{"Category", "Spend"},
							{"R&D", "$1.4M"},
							{"Operations", "$0.9M"},
						},
					},
				},
			},
		},
		CrossPageLinks: []CrossPageLink{
			{FromPage: 0, ToPage: 1, FromBlock: 5, ToBlock: 1, Kind: "paragraph"},
		},
	}

	// Zero-valued RAGChunkOptions MUST use defaults (MaxChars=1200, OverlapChars=150, IncludeTables=true, IncludeKeyValues=true).
	jsonl := report.RAGJSONL(RAGChunkOptions{})
	if jsonl == "" {
		t.Fatal("RAGJSONL returned empty output")
	}

	lines := strings.Split(jsonl, "\n")
	chunks := make([]RAGChunk, 0, len(lines))
	seenIDs := make(map[string]bool)
	for i, line := range lines {
		var ch RAGChunk
		if err := json.Unmarshal([]byte(line), &ch); err != nil {
			t.Fatalf("JSONL line %d invalid JSON: %v\nline=%s", i, err, line)
		}
		if ch.ID == "" || seenIDs[ch.ID] {
			t.Errorf("line %d has empty or duplicate chunk ID %q", i, ch.ID)
		}
		seenIDs[ch.ID] = true
		for _, forbidden := range []string{"Running Header", "Watermark", "Page 1 of 2", "Page 2 of 2"} {
			if strings.Contains(ch.Text, forbidden) {
				t.Errorf("chunk %s leaked skipped block %q", ch.ID, forbidden)
			}
		}
		chunks = append(chunks, ch)
	}

	// Verify stitched cross-page paragraph with Pages=[0, 1] and full [H1, H2, H3] SectionPath!
	var foundStitched, foundKV, foundList, foundTable bool
	for _, ch := range chunks {
		switch ch.Role {
		case "paragraph":
			if strings.Contains(ch.Text, "continued accelerating through the fourth quarter.") {
				foundStitched = true
				if ch.Page != 0 || len(ch.Pages) != 2 || ch.Pages[0] != 0 || ch.Pages[1] != 1 {
					t.Errorf("stitched paragraph pages = Page:%d Pages:%v, want Page:0 Pages:[0 1]", ch.Page, ch.Pages)
				}
				wantPath := []string{"1. Financial Results", "1.1 Revenue", "North America"}
				if strings.Join(ch.SectionPath, " > ") != strings.Join(wantPath, " > ") {
					t.Errorf("stitched paragraph SectionPath = %v, want %v", ch.SectionPath, wantPath)
				}
			}
		case "key_values":
			foundKV = true
			if len(ch.KeyValues) != 1 || ch.KeyValues[0].Key != "Fiscal Year" || ch.KeyValues[0].Value != "2026" {
				t.Errorf("unexpected KeyValues chunk: %+v", ch)
			}
		case "list":
			foundList = true
			wantPath := []string{"1. Financial Results", "1.2 Cost Breakdown"}
			if strings.Join(ch.SectionPath, " > ") != strings.Join(wantPath, " > ") {
				t.Errorf("list chunk SectionPath = %v, want %v (H3 must reset after new H2!)", ch.SectionPath, wantPath)
			}
			if !strings.Contains(ch.Markdown, "- Cloud infrastructure optimized") ||
				!strings.Contains(ch.Markdown, "- Automated QA reduced rework") {
				t.Errorf("list chunk Markdown missing bullet items:\n%s", ch.Markdown)
			}
		case "table":
			foundTable = true
			wantPath := []string{"1. Financial Results", "1.2 Cost Breakdown"}
			if strings.Join(ch.SectionPath, " > ") != strings.Join(wantPath, " > ") {
				t.Errorf("table chunk SectionPath = %v, want %v", ch.SectionPath, wantPath)
			}
			if !strings.Contains(ch.Markdown, "| Category | Spend |") ||
				!strings.Contains(ch.Markdown, "| --- | --- |") ||
				!strings.Contains(ch.Markdown, "| R&D | $1.4M |") {
				t.Errorf("table chunk missing valid GFM Markdown:\n%s", ch.Markdown)
			}
		}
	}
	if !foundStitched || !foundKV || !foundList || !foundTable {
		t.Fatalf("missing expected chunk kinds: stitched=%v kv=%v list=%v table=%v\nchunks=%+v",
			foundStitched, foundKV, foundList, foundTable, chunks)
	}
}

func TestRAGMaxCharsWordBoundarySplittingAndOverlap(t *testing.T) {
	words := []string{
		"alpha", "bravo", "charlie", "delta", "echo", "foxtrot",
		"golf", "hotel", "india", "juliet", "kilo", "lima",
		"mike", "november", "oscar", "papa", "quebec", "romeo",
		"sierra", "tango", "uniform", "victor", "whiskey", "xray",
		"yankee", "zulu",
	}
	wordSet := make(map[string]bool, len(words))
	for _, w := range words {
		wordSet[w] = true
	}
	longPara := strings.Join(words, " ")

	// Also include a multi-row table to test row-boundary Markdown splitting.
	tableRows := [][]string{
		{"ID", "MetricName", "Observation"},
		{"1", "Throughput", "Consistent across all nodes"},
		{"2", "LatencyP50", "Steady under peak load"},
		{"3", "LatencyP99", "Within service budget"},
		{"4", "ErrorRate", "Zero failures observed"},
	}

	report := &ScanConvertReport{
		TotalPages: 1,
		Pages: []PageConvertReport{
			{
				Page: 0,
				Blocks: []ConvertedBlock{
					{Role: "H1", Text: "Diagnostics", X: 72, Y: 50, W: 200, H: 18},
					{Role: "P", Text: longPara, X: 72, Y: 90, W: 450, H: 80},
				},
				TablesDetail: []ConvertedTable{
					{X: 72, Y: 200, W: 450, H: 140, NumRows: len(tableRows), NumCols: 3, Rows: tableRows},
				},
				KeyValues: []ConvertedKeyValue{
					{Key: "Status", Value: "Healthy"},
				},
			},
		},
	}

	const maxChars = 60
	const overlapChars = 15
	chunks := report.RAGChunks(RAGChunkOptions{
		MaxChars:         maxChars,
		OverlapChars:     overlapChars,
		IncludeTables:    true,
		IncludeKeyValues: true,
	})

	var paraChunks []RAGChunk
	var tableChunks []RAGChunk
	for _, ch := range chunks {
		if ch.Role == "paragraph" {
			paraChunks = append(paraChunks, ch)
		} else if ch.Role == "table" {
			tableChunks = append(tableChunks, ch)
		}
	}

	if len(paraChunks) < 3 {
		t.Fatalf("expected >= 3 split paragraph chunks for maxChars=%d, got %d", maxChars, len(paraChunks))
	}

	for i, ch := range paraChunks {
		if n := utf8.RuneCountInString(ch.Text); n > maxChars {
			t.Errorf("paraChunk[%d] len=%d > maxChars=%d: %q", i, n, maxChars, ch.Text)
		}
		// Verify ZERO mid-word splits: every whitespace-separated word must be a whole original word.
		for _, tok := range strings.Fields(ch.Text) {
			if !wordSet[tok] {
				t.Errorf("paraChunk[%d] contains split/corrupted word %q in %q", i, tok, ch.Text)
			}
		}
		if i > 0 {
			// Verify consecutive chunks share at least one overlapping whole word.
			prevWords := strings.Fields(paraChunks[i-1].Text)
			curWords := strings.Fields(ch.Text)
			prevTail := prevWords[len(prevWords)-1]
			hasOverlap := false
			for _, cw := range curWords {
				if cw == prevTail {
					hasOverlap = true
					break
				}
			}
			if !hasOverlap {
				t.Errorf("expected word-aligned overlap between chunk[%d]=%q and chunk[%d]=%q",
					i-1, paraChunks[i-1].Text, i, ch.Text)
			}
		}
	}

	// Verify table split across row boundaries repeats header + separator on every chunk!
	if len(tableChunks) < 2 {
		t.Fatalf("expected table to split into >= 2 chunks for maxChars=%d, got %d", maxChars, len(tableChunks))
	}
	for i, tch := range tableChunks {
		if !strings.HasPrefix(tch.Markdown, "| ID | MetricName | Observation |\n| --- | --- | --- |") {
			t.Errorf("tableChunk[%d] missing repeated Markdown header:\n%s", i, tch.Markdown)
		}
	}

	// Verify IncludeTables=false and IncludeKeyValues=false suppress those chunk types.
	proseOnly := report.RAGChunks(RAGChunkOptions{
		MaxChars:         200,
		OverlapChars:     20,
		IncludeTables:    false,
		IncludeKeyValues: false,
	})
	for _, ch := range proseOnly {
		if ch.Role == "table" || ch.Role == "key_values" {
			t.Errorf("unexpected %q chunk when IncludeTables=false and IncludeKeyValues=false", ch.Role)
		}
	}
}
