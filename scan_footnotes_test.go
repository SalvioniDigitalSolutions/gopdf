package gopdf

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFootnoteDetectionAllMarkersAndLinking(t *testing.T) {
	const pageH = 792.0 // US Letter

	blocks := []ConvertedBlock{
		// Block 0: body block referencing marker "1" via superscript and marker "*"
		{Role: "P", Text: "Consolidated revenue reached $4.2B¹ across all divisions*.", X: 72, Y: 100, W: 450, H: 16},
		// Block 1: numbered list in upper body (MUST NOT be detected as footnote!)
		{Role: "LI", Text: "1. Expand European distribution channels.", X: 84, Y: 180, W: 400, H: 14},
		// Block 2: body block referencing [2] and † (closer to bottom than block 0)
		{Role: "P", Text: "Operating margin improved to 22.5% [2] after restructuring†.", X: 72, Y: 280, W: 450, H: 16},
		// Block 3: body block referencing "3" via OCR-flattened punctuation ref, and ‡, §
		{Role: "P", Text: "Restated GAAP net income grew sharply.3 See disclosures‡ and appendix§.", X: 72, Y: 420, W: 450, H: 16},
		// Block 4: body block with decoy "Q1", "3.4", "2 * 3" (must NOT link to unreferenced footnote 4)
		{Role: "P", Text: "In Q1 version 3.4 processed 2 * 3 batches without incident.", X: 72, Y: 500, W: 450, H: 16},
		// Block 5: Running footer in bottom zone (MUST be skipped!)
		{Role: "Footer", Text: "1. Confidential Annual Filing", X: 72, Y: 750, W: 200, H: 12},
		// Block 6: Artifact in bottom zone (MUST be skipped!)
		{Role: "Artifact", Text: "* Draft watermark", X: 72, Y: 765, W: 150, H: 12},

		// Bottom-zone footnotes (Y >= 0.72 * 792 = 570.24):
		// Block 7: "1." format -> links to Block 0!
		{Role: "LI", Text: "1. Audited under IFRS 15 standards.", X: 72, Y: 600, W: 400, H: 12},
		// Block 8: "[2]" format -> links to Block 2!
		{Role: "P", Text: "[2] Excludes one-time divestiture costs.", X: 72, Y: 618, W: 400, H: 12},
		// Block 9: "3 " space-delimited format -> links to Block 3!
		{Role: "P", Text: "3 Restated following 2024 accounting update.", X: 72, Y: 636, W: 400, H: 12},
		// Block 10: "4." unlinked footnote -> RefBlockIndex MUST be -1!
		{Role: "P", Text: "4. Supplemental note without body reference.", X: 72, Y: 654, W: 400, H: 12},
		// Block 11: "*" symbolic -> links to Block 0!
		{Role: "LI", Text: "* Includes wholly-owned subsidiaries.", X: 72, Y: 672, W: 400, H: 12},
		// Block 12: "†" symbolic -> links to Block 2!
		{Role: "P", Text: "† Restructuring completed in Q3.", X: 72, Y: 690, W: 400, H: 12},
		// Block 13: "‡" symbolic -> links to Block 3!
		{Role: "P", Text: "‡ Filed with SEC Form 10-K.", X: 72, Y: 708, W: 400, H: 12},
		// Block 14: "§" symbolic -> links to Block 3!
		{Role: "P", Text: "§ Statutory disclosure under section 404.", X: 72, Y: 726, W: 400, H: 12},
		// Block 15: Unicode superscript "¹²" with no ref -> RefBlockIndex -1
		{Role: "P", Text: "¹² Unicode superscript footnote marker.", X: 72, Y: 740, W: 400, H: 12},
	}

	footnotes, captions := detectFootnotesAndCaptions(blocks, nil, pageH)
	if len(captions) != 0 {
		t.Fatalf("expected 0 captions, got %d: %+v", len(captions), captions)
	}

	type wantFN struct {
		marker    string
		text      string
		blockIdx  int
		refBlkIdx int
	}
	want := []wantFN{
		{"1", "Audited under IFRS 15 standards.", 7, 0},
		{"2", "Excludes one-time divestiture costs.", 8, 2},
		{"3", "Restated following 2024 accounting update.", 9, 3},
		{"4", "Supplemental note without body reference.", 10, -1},
		{"*", "Includes wholly-owned subsidiaries.", 11, 0},
		{"†", "Restructuring completed in Q3.", 12, 2},
		{"‡", "Filed with SEC Form 10-K.", 13, 3},
		{"§", "Statutory disclosure under section 404.", 14, 3},
		{"12", "Unicode superscript footnote marker.", 15, -1},
	}

	if len(footnotes) != len(want) {
		t.Fatalf("detected %d footnotes, want %d:\n%+v", len(footnotes), len(want), footnotes)
	}
	for i, w := range want {
		got := footnotes[i]
		if got.Marker != w.marker || got.Text != w.text || got.BlockIndex != w.blockIdx || got.RefBlockIndex != w.refBlkIdx {
			t.Errorf("footnote[%d] = {Marker:%q Text:%q Block:%d Ref:%d}, want {Marker:%q Text:%q Block:%d Ref:%d}",
				i, got.Marker, got.Text, got.BlockIndex, got.RefBlockIndex,
				w.marker, w.text, w.blockIdx, w.refBlkIdx)
		}
		if got.X != blocks[w.blockIdx].X || got.Y != blocks[w.blockIdx].Y {
			t.Errorf("footnote[%d] coords = (%v,%v), want (%v,%v)",
				i, got.X, got.Y, blocks[w.blockIdx].X, blocks[w.blockIdx].Y)
		}
	}

	// Verify JSON serialization preserves both ref_block_index:0 and ref_block_index:-1 unambiguously.
	raw0, err := json.Marshal(footnotes[0])
	if err != nil {
		t.Fatalf("json.Marshal(footnotes[0]): %v", err)
	}
	if !strings.Contains(string(raw0), `"ref_block_index":0`) {
		t.Errorf("expected explicit ref_block_index:0 in JSON, got %s", raw0)
	}
	rawUnlinked, err := json.Marshal(footnotes[3])
	if err != nil {
		t.Fatalf("json.Marshal(footnotes[3]): %v", err)
	}
	if !strings.Contains(string(rawUnlinked), `"ref_block_index":-1`) {
		t.Errorf("expected explicit ref_block_index:-1 in JSON, got %s", rawUnlinked)
	}
}

func TestFootnoteNearestBodyBlockAndDecoys(t *testing.T) {
	const pageH = 800.0

	blocks := []ConvertedBlock{
		// Block 0: farther mention of [1]
		{Role: "P", Text: "First reference to revenue[1] at top of page.", X: 72, Y: 100, W: 400, H: 14},
		// Block 1: closer mention of [1]
		{Role: "P", Text: "Closer reference to revenue[1] lower down.", X: 72, Y: 480, W: 400, H: 14},
		// Block 2: OCR-flattened word-attached reference for footnote 2
		{Role: "P", Text: "Adjusted earnings2 exceeded guidance.", X: 72, Y: 520, W: 400, H: 14},
		// Block 3: Date line in bottom zone (must NOT be mistaken for footnote "12 March 2024")
		{Role: "P", Text: "12 March 2024", X: 72, Y: 620, W: 100, H: 12},
		// Block 4: Bare page number in bottom zone (must NOT be mistaken for footnote)
		{Role: "P", Text: "7", X: 300, Y: 750, W: 20, H: 12},
		// Block 5: Decorative asterisks in bottom zone (must NOT be mistaken for footnote)
		{Role: "P", Text: "* * *", X: 250, Y: 640, W: 50, H: 12},
		// Block 6: Footnote 1 (should link to Block 1, NOT Block 0!)
		{Role: "P", Text: "¹ Closest reference test.", X: 72, Y: 680, W: 400, H: 12},
		// Block 7: Footnote 2 (should link to Block 2 via OCR-flattened "earnings2")
		{Role: "P", Text: "2. Non-GAAP reconciliation attached.", X: 72, Y: 700, W: 400, H: 12},
	}

	footnotes, _ := detectFootnotesAndCaptions(blocks, nil, pageH)
	if len(footnotes) != 2 {
		t.Fatalf("expected 2 footnotes, got %d: %+v", len(footnotes), footnotes)
	}
	if footnotes[0].Marker != "1" || footnotes[0].RefBlockIndex != 1 {
		t.Errorf("footnote 0 = %+v, want Marker=1 RefBlockIndex=1 (nearest)", footnotes[0])
	}
	if footnotes[1].Marker != "2" || footnotes[1].RefBlockIndex != 2 {
		t.Errorf("footnote 1 = %+v, want Marker=2 RefBlockIndex=2", footnotes[1])
	}
}

func TestCaptionDetectionAndTableLinking(t *testing.T) {
	const pageH = 792.0

	tables := []ConvertedTable{
		{X: 72, Y: 140, W: 450, H: 110, NumRows: 3, NumCols: 3},
		{X: 72, Y: 380, W: 450, H: 120, NumRows: 4, NumCols: 2},
	}

	blocks := []ConvertedBlock{
		// Block 0: Prose mentioning Table 1 (NOT a caption!)
		{Role: "P", Text: "Table 1 shows strong growth across all regions.", X: 72, Y: 70, W: 450, H: 14},
		// Block 1: Prose mentioning Table 1.2 (NOT a caption!)
		{Role: "P", Text: "Table 1.2 compares fiscal quarters.", X: 72, Y: 90, W: 450, H: 14},
		// Block 2: Caption directly above Table 0 (colon delimiter)
		{Role: "P", Text: "Table 1: Quarterly Revenue by Region", X: 72, Y: 118, W: 300, H: 14},
		// Block 3: Header inside table (MUST be skipped)
		{Role: "TH", Text: "Table 99: Inside cell", X: 80, Y: 150, W: 100, H: 14, InTable: true},
		// Block 4: Figure caption (period delimiter) -> figure, TargetIndex -1
		{Role: "P", Text: "Figure 1. Architecture of the ingestion pipeline", X: 72, Y: 280, W: 350, H: 14},
		// Block 5: Fig. caption (hyphen delimiter) -> figure, TargetIndex -1
		{Role: "P", Text: "Fig. 2 - Latency distribution across batch sizes", X: 72, Y: 310, W: 350, H: 14},
		// Block 6: Caption directly BELOW Table 1 (period delimiter) -> links to Table 1!
		{Role: "P", Text: "Table 2. Annual Operating Expenses", X: 72, Y: 510, W: 300, H: 14},
		// Block 7: Chart caption (em-dash delimiter) -> figure, TargetIndex -1
		{Role: "P", Text: "Chart 3 — Year-over-Year Customer Growth", X: 72, Y: 550, W: 350, H: 14},
		// Block 8: Exhibit caption (Roman / letter ID, colon delimiter) -> figure, TargetIndex -1
		{Role: "P", Text: "Exhibit A: Master Services Schedule", X: 72, Y: 580, W: 350, H: 14},
		// Block 9: Extra unmatched Table caption (all 2 tables already linked!) -> TargetIndex -1
		{Role: "P", Text: "Table 3: Continued on next page", X: 72, Y: 620, W: 300, H: 14},
		// Block 10: Running header resembling a caption (MUST be skipped)
		{Role: "Header", Text: "Table 0: Running Header", X: 72, Y: 20, W: 200, H: 12},
	}

	footnotes, captions := detectFootnotesAndCaptions(blocks, tables, pageH)
	if len(footnotes) != 0 {
		t.Fatalf("expected 0 footnotes, got %d: %+v", len(footnotes), footnotes)
	}

	type wantCap struct {
		kind      string
		label     string
		text      string
		targetIdx int
		blockIdx  int
	}
	want := []wantCap{
		{"table", "Table 1", "Quarterly Revenue by Region", 0, 2},
		{"figure", "Figure 1", "Architecture of the ingestion pipeline", -1, 4},
		{"figure", "Fig. 2", "Latency distribution across batch sizes", -1, 5},
		{"table", "Table 2", "Annual Operating Expenses", 1, 6},
		{"figure", "Chart 3", "Year-over-Year Customer Growth", -1, 7},
		{"figure", "Exhibit A", "Master Services Schedule", -1, 8},
		{"table", "Table 3", "Continued on next page", -1, 9},
	}

	if len(captions) != len(want) {
		t.Fatalf("detected %d captions, want %d:\n%+v", len(captions), len(want), captions)
	}
	for i, w := range want {
		got := captions[i]
		if got.Kind != w.kind || got.Label != w.label || got.Text != w.text ||
			got.TargetIndex != w.targetIdx || got.BlockIndex != w.blockIdx {
			t.Errorf("caption[%d] = {Kind:%q Label:%q Text:%q Target:%d Block:%d}, want {Kind:%q Label:%q Text:%q Target:%d Block:%d}",
				i, got.Kind, got.Label, got.Text, got.TargetIndex, got.BlockIndex,
				w.kind, w.label, w.text, w.targetIdx, w.blockIdx)
		}
	}

	// Verify JSON serialization preserves target_index:0 and target_index:-1 unambiguously.
	rawMatched, err := json.Marshal(captions[0])
	if err != nil {
		t.Fatalf("json.Marshal(captions[0]): %v", err)
	}
	if !strings.Contains(string(rawMatched), `"target_index":0`) {
		t.Errorf("expected explicit target_index:0 in JSON, got %s", rawMatched)
	}
	rawFig, err := json.Marshal(captions[1])
	if err != nil {
		t.Fatalf("json.Marshal(captions[1]): %v", err)
	}
	if !strings.Contains(string(rawFig), `"target_index":-1`) {
		t.Errorf("expected explicit target_index:-1 in JSON, got %s", rawFig)
	}
}

func TestCaptionTwoColumnLinkingAndZeroTables(t *testing.T) {
	// Two tables side-by-side in a two-column layout.
	tables := []ConvertedTable{
		{X: 50, Y: 200, W: 220, H: 100},  // Left column
		{X: 320, Y: 200, W: 220, H: 100}, // Right column
	}
	blocks := []ConvertedBlock{
		{Role: "P", Text: "Table 1.2: Right-column metrics", X: 320, Y: 180, W: 220, H: 14},
		{Role: "P", Text: "Table 1.1: Left-column metrics", X: 50, Y: 180, W: 220, H: 14},
	}

	_, captions := detectFootnotesAndCaptions(blocks, tables, 792)
	if len(captions) != 2 {
		t.Fatalf("expected 2 captions, got %d", len(captions))
	}
	if captions[0].Label != "Table 1.2" || captions[0].TargetIndex != 1 {
		t.Errorf("right caption = %+v, want Label=Table 1.2 TargetIndex=1", captions[0])
	}
	if captions[1].Label != "Table 1.1" || captions[1].TargetIndex != 0 {
		t.Errorf("left caption = %+v, want Label=Table 1.1 TargetIndex=0", captions[1])
	}

	// Zero tables: table caption must remain unmatched (-1).
	_, noTblCaps := detectFootnotesAndCaptions(blocks, nil, 792)
	if len(noTblCaps) != 2 || noTblCaps[0].TargetIndex != -1 || noTblCaps[1].TargetIndex != -1 {
		t.Errorf("expected unmatched TargetIndex=-1 with no tables, got %+v", noTblCaps)
	}
}
