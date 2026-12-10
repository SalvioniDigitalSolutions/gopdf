package gopdf

import (
	"image"
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TableCellSpan describes one logical (possibly merged) table cell in grid
// coordinates with explicit RowSpan and ColSpan extents.
type TableCellSpan struct {
	Row      int    `json:"row"`
	Col      int    `json:"col"`
	RowSpan  int    `json:"row_span"`
	ColSpan  int    `json:"col_span"`
	Text     string `json:"text"`
	IsHeader bool   `json:"is_header,omitempty"`
}

// ConvertedKeyValue is a structured key-value pair extracted from inline
// "Key: Value" lines, same-row adjacent label/value blocks, or compact
// two-column summary tables.
type ConvertedKeyValue struct {
	Key        string  `json:"key"`
	Value      string  `json:"value"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	Confidence float64 `json:"confidence,omitempty"`
}

// wordDecoration captures visual typography decorations detected for a single
// word inside a converted line: underline, strikethrough, superscript, or
// subscript, along with exact vector stroke geometry in top-left PDF points.
type wordDecoration struct {
	wordIdx       int
	underline     bool
	strikethrough bool
	superscript   bool
	subscript     bool
	lineY0Pt      float64 // exact Y in top-left PDF points for underline/strike stroke
	lineX0Pt      float64
	lineX1Pt      float64
	lineThickPt   float64
	lineColor     Color
}

// ---------------------------------------------------------------------------
// 1. Merged Table Cells (ColSpan / RowSpan)
// ---------------------------------------------------------------------------

// detectTableCellSpans analyzes a detected table's cell grid, interior text
// lines, and optional structural rules to recover horizontal ColSpan > 1 and
// vertical RowSpan > 1 merged cells. It returns all active (non-covered) cells
// in row-major (Row, Col) order with RowSpan >= 1, ColSpan >= 1, and zero
// grid overlap.
func detectTableCellSpans(tb detectedTable, lines []convLine, sl *structuralLines, scaleX, scaleY float64) []TableCellSpan {
	nRows := len(tb.Cells)
	if nRows == 0 {
		nRows = tb.rows
	}
	nCols := len(tb.ColBounds)
	if nCols == 0 {
		for _, row := range tb.Cells {
			if len(row) > nCols {
				nCols = len(row)
			}
		}
		if nCols == 0 {
			nCols = tb.cols
		}
	}
	if nRows <= 0 || nCols <= 0 {
		return nil
	}

	// Build normalized column bounds.
	colBounds := make([][2]float64, nCols)
	if len(tb.ColBounds) >= nCols {
		copy(colBounds, tb.ColBounds[:nCols])
	} else {
		x0, x1 := tb.x0Pt, tb.x1Pt
		if x1 <= x0 {
			x0, x1 = 0, float64(nCols)*100.0
		}
		colW := (x1 - x0) / float64(nCols)
		for c := 0; c < nCols; c++ {
			colBounds[c] = [2]float64{x0 + float64(c)*colW, x0 + float64(c+1)*colW}
		}
	}

	tableX0 := tb.x0Pt
	tableX1 := tb.x1Pt
	if tableX1 <= tableX0 {
		tableX0 = colBounds[0][0]
		tableX1 = colBounds[nCols-1][1]
	}
	tableY0 := tb.y0Pt
	tableY1 := tb.y1Pt

	// Copy and normalize text matrix.
	cells := make([][]string, nRows)
	for r := 0; r < nRows; r++ {
		cells[r] = make([]string, nCols)
		if r < len(tb.Cells) {
			for c := 0; c < nCols && c < len(tb.Cells[r]); c++ {
				cells[r][c] = strings.TrimSpace(tb.Cells[r][c])
			}
		}
	}

	// Collect lines belonging to this table.
	var tableLines []convLine
	for _, l := range lines {
		cx := 0.5 * (l.x0Pt + l.x1Pt)
		cy := richLineMidY(l)
		if cx >= tableX0-6 && cx <= tableX1+6 {
			if tableY1 <= tableY0 || (cy >= tableY0-6 && cy <= tableY1+6) {
				tableLines = append(tableLines, l)
			}
		}
	}

	// Derive row Y boundaries in PDF points.
	rowBounds := computeTableRowBounds(nRows, tableX0, tableY0, tableX1, tableY1, colBounds, tableLines, sl, scaleX, scaleY)

	// Bucket lines by row index.
	linesByRow := make([][]convLine, nRows)
	for _, l := range tableLines {
		ri := findBandIndex(rowBounds, richLineMidY(l))
		if ri >= 0 && ri < nRows {
			linesByRow[ri] = append(linesByRow[ri], l)
		}
	}

	// Pass 1: Detect horizontal ColSpan > 1 per row.
	rowColSpan := make([][]int, nRows)
	rowCoveredH := make([][]bool, nRows)
	cellText := make([][]string, nRows)
	for r := 0; r < nRows; r++ {
		rowColSpan[r] = make([]int, nCols)
		rowCoveredH[r] = make([]bool, nCols)
		cellText[r] = make([]string, nCols)
		for c := 0; c < nCols; c++ {
			rowColSpan[r][c] = 1
			cellText[r][c] = cells[r][c]
		}
	}

	type hSpanCand struct {
		c0, c1 int
	}
	for r := 0; r < nRows; r++ {
		ry0, ry1 := rowBounds[r][0], rowBounds[r][1]
		var cands []hSpanCand
		for _, l := range linesByRow[r] {
			if l.x1Pt <= l.x0Pt {
				continue
			}
			c0 := findStartColIndex(colBounds, l.x0Pt, l.x1Pt)
			c1 := c0
			for next := c0 + 1; next < nCols; next++ {
				if hasVRuleBetweenCols(sl, scaleX, scaleY, colBounds, next-1, next, ry0, ry1) {
					break
				}
				cw := colBounds[next][1] - colBounds[next][0]
				if cw <= 0 {
					break
				}
				if l.x1Pt >= colBounds[next][0]+0.35*cw {
					c1 = next
				} else {
					break
				}
			}
			if c1 > c0 {
				cands = append(cands, hSpanCand{c0: c0, c1: c1})
			}
		}
		if len(cands) == 0 {
			continue
		}

		// Sort and merge overlapping spans in the same row (respecting vertical rules).
		sort.SliceStable(cands, func(i, j int) bool {
			if cands[i].c0 != cands[j].c0 {
				return cands[i].c0 < cands[j].c0
			}
			return cands[i].c1 > cands[j].c1
		})
		var merged []hSpanCand
		for _, cd := range cands {
			if len(merged) == 0 {
				merged = append(merged, cd)
				continue
			}
			last := &merged[len(merged)-1]
			if cd.c0 <= last.c1 {
				// Overlapping candidates: extend if no vertical rule blocks it.
				canExtend := true
				for k := last.c1; k < cd.c1; k++ {
					if hasVRuleBetweenCols(sl, scaleX, scaleY, colBounds, k, k+1, ry0, ry1) {
						canExtend = false
						break
					}
				}
				if canExtend && cd.c1 > last.c1 {
					last.c1 = cd.c1
				}
			} else {
				merged = append(merged, cd)
			}
		}

		for _, sp := range merged {
			rowColSpan[r][sp.c0] = sp.c1 - sp.c0 + 1
			txt := ""
			for c := sp.c0; c <= sp.c1; c++ {
				if c > sp.c0 {
					rowCoveredH[r][c] = true
				}
				if cells[r][c] != "" {
					txt = joinSpanWords(txt, cells[r][c])
				}
			}
			if txt == "" {
				// Fallback to interior line texts if tb.Cells was sparse.
				var spanLines []convLine
				for _, l := range linesByRow[r] {
					if l.x1Pt > colBounds[sp.c0][0]-2 && l.x0Pt < colBounds[sp.c1][1]+2 {
						spanLines = append(spanLines, l)
					}
				}
				sortLinesTopToBottom(spanLines)
				for _, l := range spanLines {
					txt = joinSpanWords(txt, richLineText(l))
				}
			}
			cellText[r][sp.c0] = strings.TrimSpace(txt)
			for c := sp.c0 + 1; c <= sp.c1; c++ {
				cellText[r][c] = ""
			}
		}
	}

	// Pass 2: Detect vertical RowSpan > 1 and emit non-overlapping cells in
	// row-major (Row, Col) order.
	covered := make([][]bool, nRows)
	for r := 0; r < nRows; r++ {
		covered[r] = make([]bool, nCols)
	}

	out := make([]TableCellSpan, 0, nRows*nCols)
	for r := 0; r < nRows; r++ {
		for c := 0; c < nCols; c++ {
			if covered[r][c] || rowCoveredH[r][c] {
				continue
			}
			cs := rowColSpan[r][c]
			if cs < 1 {
				cs = 1
			}
			txt := cellText[r][c]
			rs := 1

			if txt != "" {
				for nr := r + 1; nr < nRows; nr++ {
					if !canExtendRowSpan(nr, c, cs, covered, rowCoveredH, rowColSpan, cellText, cells) {
						break
					}
					ySeam := 0.5 * (rowBounds[nr-1][1] + rowBounds[nr][0])
					minAdjH := math.Min(rowBounds[nr-1][1]-rowBounds[nr-1][0], rowBounds[nr][1]-rowBounds[nr][0])
					if hasHRuleCrossingCols(sl, scaleX, scaleY, colBounds, c, c+cs-1, ySeam, minAdjH) {
						break
					}
					otherHRule := hasHRuleInOtherCols(sl, scaleX, scaleY, colBounds, c, c+cs-1, ySeam, minAdjH)
					otherContent := rowHasNonEmptyOutside(cells[nr], cellText[nr], c, c+cs-1)
					if otherHRule || (r >= 1 && otherContent) {
						rs++
					} else {
						break
					}
				}
			}

			for rr := r; rr < r+rs; rr++ {
				for cc := c; cc < c+cs; cc++ {
					covered[rr][cc] = true
				}
			}
			out = append(out, TableCellSpan{
				Row:      r,
				Col:      c,
				RowSpan:  rs,
				ColSpan:  cs,
				Text:     txt,
				IsHeader: r == 0,
			})
		}
	}
	return out
}

func canExtendRowSpan(nr, c, cs int, covered, rowCoveredH [][]bool, rowColSpan [][]int, cellText, cells [][]string) bool {
	if rowCoveredH[nr][c] {
		return false
	}
	for k := c; k < c+cs; k++ {
		if covered[nr][k] {
			return false
		}
		if !rowCoveredH[nr][k] && k+rowColSpan[nr][k] > c+cs {
			return false
		}
		if cellText[nr][k] != "" || cells[nr][k] != "" {
			return false
		}
	}
	return true
}

func rowHasNonEmptyOutside(rawRow, mergedRow []string, c0, c1 int) bool {
	for c := 0; c < len(rawRow); c++ {
		if c >= c0 && c <= c1 {
			continue
		}
		if strings.TrimSpace(rawRow[c]) != "" || (c < len(mergedRow) && strings.TrimSpace(mergedRow[c]) != "") {
			return true
		}
	}
	return false
}

func computeTableRowBounds(nRows int, tableX0, tableY0, tableX1, tableY1 float64,
	colBounds [][2]float64, tableLines []convLine, sl *structuralLines, scaleX, scaleY float64) [][2]float64 {

	minColW := math.Inf(1)
	for _, cb := range colBounds {
		if w := cb[1] - cb[0]; w > 0 && w < minColW {
			minColW = w
		}
	}
	if math.IsInf(minColW, 1) || minColW <= 0 {
		minColW = 40.0
	}

	// 1. Prefer structural horizontal rules when they partition the table into nRows bands.
	if sl != nil && scaleX > 0 && scaleY > 0 && len(sl.hLines) > 0 {
		tableW := tableX1 - tableX0
		var hRaw []float64
		for _, hl := range sl.hLines {
			hy := 0.5 * float64(hl.y0+hl.y1) * scaleY
			hx0 := float64(hl.x0) * scaleX
			hx1 := float64(hl.x1+1) * scaleX
			if tableY1 > tableY0 && (hy < tableY0-6 || hy > tableY1+6) {
				continue
			}
			ov := math.Min(hx1, tableX1) - math.Max(hx0, tableX0)
			if ov >= math.Min(minColW*0.45, math.Max(8.0, tableW*0.15)) {
				hRaw = append(hRaw, hy)
			}
		}
		hYs := clusterCoords1D(hRaw, 4.0)
		if len(hYs) == nRows+1 {
			bounds := make([][2]float64, nRows)
			for r := 0; r < nRows; r++ {
				bounds[r] = [2]float64{hYs[r], hYs[r+1]}
			}
			return bounds
		}
		if len(hYs) > 0 && len(hYs) == nRows-1 && tableY1 > tableY0 && tableY0 < hYs[0]-2 && tableY1 > hYs[len(hYs)-1]+2 {
			allYs := make([]float64, 0, nRows+1)
			allYs = append(allYs, tableY0)
			allYs = append(allYs, hYs...)
			allYs = append(allYs, tableY1)
			bounds := make([][2]float64, nRows)
			for r := 0; r < nRows; r++ {
				bounds[r] = [2]float64{allYs[r], allYs[r+1]}
			}
			return bounds
		}
		if len(hYs) > 0 && len(hYs) == nRows && tableY1 > tableY0 {
			if tableY1 > hYs[len(hYs)-1]+4 && math.Abs(hYs[0]-tableY0) <= 6 {
				allYs := append(hYs, tableY1)
				bounds := make([][2]float64, nRows)
				for r := 0; r < nRows; r++ {
					bounds[r] = [2]float64{allYs[r], allYs[r+1]}
				}
				return bounds
			}
			if tableY0 < hYs[0]-4 && math.Abs(hYs[len(hYs)-1]-tableY1) <= 6 {
				allYs := append([]float64{tableY0}, hYs...)
				bounds := make([][2]float64, nRows)
				for r := 0; r < nRows; r++ {
					bounds[r] = [2]float64{allYs[r], allYs[r+1]}
				}
				return bounds
			}
		}
	}

	// 2. Use visual text rows if their count matches nRows.
	if len(tableLines) > 0 {
		vRows := groupIntoVisualRows(tableLines)
		if len(vRows) == nRows {
			bounds := make([][2]float64, nRows)
			top0 := vRows[0].minY
			if tableY1 > tableY0 && tableY0 < top0 {
				top0 = tableY0
			}
			botN := vRows[nRows-1].maxY
			if tableY1 > tableY0 && tableY1 > botN {
				botN = tableY1
			}
			seams := make([]float64, nRows+1)
			seams[0] = top0
			seams[nRows] = botN
			for r := 0; r+1 < nRows; r++ {
				mid := 0.5 * (vRows[r].maxY + vRows[r+1].minY)
				if vRows[r].maxY >= vRows[r+1].minY {
					mid = 0.5 * (vRows[r].baseY + vRows[r+1].baseY)
				}
				seams[r+1] = mid
			}
			for r := 0; r < nRows; r++ {
				bounds[r] = [2]float64{seams[r], seams[r+1]}
			}
			return bounds
		}
	}

	// 3. Fallback: uniform vertical bands across table height.
	y0, y1 := tableY0, tableY1
	if y1 <= y0 {
		y0, y1 = 0, float64(nRows)*20.0
	}
	step := (y1 - y0) / float64(nRows)
	bounds := make([][2]float64, nRows)
	for r := 0; r < nRows; r++ {
		bounds[r] = [2]float64{y0 + float64(r)*step, y0 + float64(r+1)*step}
	}
	return bounds
}

func findStartColIndex(colBounds [][2]float64, x0Pt, x1Pt float64) int {
	c0 := findBandIndex(colBounds, x0Pt)
	if c0+1 < len(colBounds) {
		cw := colBounds[c0][1] - colBounds[c0][0]
		rem := colBounds[c0][1] - x0Pt
		if rem < math.Min(4.0, 0.12*math.Max(1.0, cw)) && x1Pt > colBounds[c0+1][0] {
			c0++
		}
	}
	return c0
}

func hasVRuleBetweenCols(sl *structuralLines, scaleX, scaleY float64,
	colBounds [][2]float64, cLeft, cRight int, y0Pt, y1Pt float64) bool {

	if sl == nil || scaleX <= 0 || scaleY <= 0 || len(sl.vLines) == 0 {
		return false
	}
	if cLeft < 0 || cRight >= len(colBounds) || cRight <= cLeft {
		return false
	}
	wL := colBounds[cLeft][1] - colBounds[cLeft][0]
	wR := colBounds[cRight][1] - colBounds[cRight][0]
	tolX := math.Max(2.0, math.Min(6.0, 0.25*math.Min(math.Max(1.0, wL), math.Max(1.0, wR))))
	seamMinX := math.Min(colBounds[cLeft][1], colBounds[cRight][0]) - tolX
	seamMaxX := math.Max(colBounds[cLeft][1], colBounds[cRight][0]) + tolX
	rowH := math.Max(1.0, y1Pt-y0Pt)

	for _, vl := range sl.vLines {
		vx := 0.5 * float64(vl.x0+vl.x1) * scaleX
		if vx < seamMinX || vx > seamMaxX {
			continue
		}
		vy0 := float64(vl.y0) * scaleY
		vy1 := float64(vl.y1+1) * scaleY
		ov := math.Min(vy1, y1Pt) - math.Max(vy0, y0Pt)
		if ov >= 0.45*rowH {
			return true
		}
	}
	return false
}

func hasHRuleCrossingCols(sl *structuralLines, scaleX, scaleY float64,
	colBounds [][2]float64, c0, c1 int, ySeamPt, minAdjRowH float64) bool {

	if sl == nil || scaleX <= 0 || scaleY <= 0 || len(sl.hLines) == 0 {
		return false
	}
	tolY := math.Min(6.0, math.Max(3.0, 0.25*math.Max(4.0, minAdjRowH)))
	for _, hl := range sl.hLines {
		hy := 0.5 * float64(hl.y0+hl.y1) * scaleY
		if math.Abs(hy-ySeamPt) > tolY {
			continue
		}
		hx0 := float64(hl.x0) * scaleX
		hx1 := float64(hl.x1+1) * scaleX
		for c := c0; c <= c1 && c < len(colBounds); c++ {
			cw := colBounds[c][1] - colBounds[c][0]
			if cw <= 0 {
				continue
			}
			ov := math.Min(hx1, colBounds[c][1]) - math.Max(hx0, colBounds[c][0])
			if ov >= 0.45*cw {
				return true
			}
		}
	}
	return false
}

func hasHRuleInOtherCols(sl *structuralLines, scaleX, scaleY float64,
	colBounds [][2]float64, c0, c1 int, ySeamPt, minAdjRowH float64) bool {

	if sl == nil || scaleX <= 0 || scaleY <= 0 || len(sl.hLines) == 0 {
		return false
	}
	tolY := math.Min(6.0, math.Max(3.0, 0.25*math.Max(4.0, minAdjRowH)))
	for _, hl := range sl.hLines {
		hy := 0.5 * float64(hl.y0+hl.y1) * scaleY
		if math.Abs(hy-ySeamPt) > tolY {
			continue
		}
		hx0 := float64(hl.x0) * scaleX
		hx1 := float64(hl.x1+1) * scaleX
		for c := 0; c < len(colBounds); c++ {
			if c >= c0 && c <= c1 {
				continue
			}
			cw := colBounds[c][1] - colBounds[c][0]
			if cw <= 0 {
				continue
			}
			ov := math.Min(hx1, colBounds[c][1]) - math.Max(hx0, colBounds[c][0])
			if ov >= 0.45*cw {
				return true
			}
		}
	}
	return false
}

func richLineMidY(l convLine) float64 {
	if l.y1Pt > l.y0Pt {
		return 0.5 * (l.y0Pt + l.y1Pt)
	}
	if l.baselinePt > 0 {
		sz := l.fontSizePt
		if sz <= 0 {
			sz = 10.0
		}
		return l.baselinePt - sz*0.35
	}
	return l.y0Pt
}

func richLineText(l convLine) string {
	if txt := linePlainText(l); txt != "" {
		return txt
	}
	out := ""
	for _, w := range l.words {
		t := w.text
		if t == "" {
			t = w.raw.Text
		}
		out = joinSpanWords(out, t)
	}
	return strings.TrimSpace(out)
}

// ---------------------------------------------------------------------------
// 2. Structured Key-Value Pair Extraction
// ---------------------------------------------------------------------------

// extractKeyValuePairs extracts structured key-value pairs from:
//   - inline "Key: Value" lines/blocks,
//   - same-row adjacent label + value blocks, and
//   - compact 2-column summary tables,
//
// deduplicating by normalized (key, value) while preserving reading order.
func extractKeyValuePairs(blocks []ConvertedBlock, tables []ConvertedTable) []ConvertedKeyValue {
	var out []ConvertedKeyValue
	seen := make(map[string]bool)

	addKV := func(kv ConvertedKeyValue) {
		kv.Key = strings.TrimSpace(kv.Key)
		kv.Value = strings.TrimSpace(kv.Value)
		if kv.Key == "" || kv.Value == "" {
			return
		}
		norm := strings.ToLower(collapseExportSpaces(kv.Key)) + "\x00" + strings.ToLower(collapseExportSpaces(kv.Value))
		if seen[norm] {
			return
		}
		seen[norm] = true
		out = append(out, kv)
	}

	n := len(blocks)
	inlinePairs := make([][]ConvertedKeyValue, n)
	hasInline := make([]bool, n)
	eligible := make([]bool, n)

	// Pass 1: Identify eligible blocks and parse inline "Key: Value" entries.
	for i, b := range blocks {
		if isExcludedKVBlock(b) {
			continue
		}
		eligible[i] = true
		if kvs := parseInlineBlockKVs(b); len(kvs) > 0 {
			inlinePairs[i] = kvs
			hasInline[i] = true
		}
	}

	// Pass 2: Pair same-row adjacent label/value blocks left-to-right within
	// each visual row, requiring the value block to be the immediate right
	// neighbor on the same baseline so an empty label never steals a value
	// across an intervening label.
	rowOrder := make([]int, 0, n)
	for i := 0; i < n; i++ {
		if eligible[i] && !hasInline[i] {
			rowOrder = append(rowOrder, i)
		}
	}
	sort.SliceStable(rowOrder, func(a, b int) bool {
		ba, bb := blocks[rowOrder[a]], blocks[rowOrder[b]]
		fs := math.Max(ba.FontSize, bb.FontSize)
		if fs <= 0 {
			fs = 10.0
		}
		tolY := math.Max(5.0, 0.6*fs)
		if math.Abs(ba.Y-bb.Y) > tolY {
			return ba.Y < bb.Y
		}
		return ba.X < bb.X
	})

	usedAdj := make([]bool, n)
	adjPair := make([]*ConvertedKeyValue, n)
	for _, i := range rowOrder {
		if usedAdj[i] {
			continue
		}
		b1 := blocks[i]
		key, hasColon, ok := parseAdjacentLabelBlock(b1)
		if !ok {
			continue
		}

		// Locate the immediate right neighbor on the same baseline across all
		// non-empty blocks (including other labels/inline KVs so we never jump
		// over an intervening field).
		nearestIdx := -1
		nearestGap := math.Inf(1)
		for j := 0; j < n; j++ {
			if j == i || strings.TrimSpace(blocks[j].Text) == "" {
				continue
			}
			b2 := blocks[j]
			fs := math.Max(b1.FontSize, b2.FontSize)
			if fs <= 0 {
				fs = 10.0
			}
			tolY := math.Max(5.0, 0.6*fs)
			if math.Abs(b1.Y-b2.Y) > tolY {
				continue
			}
			gap := b2.X - (b1.X + b1.W)
			if gap <= 2.0 {
				continue
			}
			if gap < nearestGap {
				nearestGap = gap
				nearestIdx = j
			}
		}

		if nearestIdx < 0 || !eligible[nearestIdx] || hasInline[nearestIdx] || usedAdj[nearestIdx] {
			continue
		}
		b2 := blocks[nearestIdx]
		val := strings.TrimSpace(b2.Text)
		if val == "" || strings.HasSuffix(val, ":") || strings.HasSuffix(val, "：") {
			continue
		}

		usedAdj[i] = true
		usedAdj[nearestIdx] = true

		minX := math.Min(b1.X, b2.X)
		minY := math.Min(b1.Y, b2.Y)
		maxX := math.Max(b1.X+b1.W, b2.X+b2.W)
		maxY := math.Max(b1.Y+b1.H, b2.Y+b2.H)
		conf := 0.80
		if hasColon {
			conf = 0.90
		}
		kv := ConvertedKeyValue{
			Key:        key,
			Value:      val,
			X:          minX,
			Y:          minY,
			W:          math.Max(0, maxX-minX),
			H:          math.Max(0, maxY-minY),
			Confidence: conf,
		}
		adjPair[i] = &kv
	}

	// Emit block KVs in original reading order.
	for i := 0; i < n; i++ {
		if hasInline[i] {
			for _, kv := range inlinePairs[i] {
				addKV(kv)
			}
		} else if adjPair[i] != nil {
			addKV(*adjPair[i])
		}
	}

	// Pass 3: Compact 2-column summary tables.
	for _, tb := range tables {
		if effectiveTableCols(tb) != 2 || len(tb.Rows) == 0 {
			continue
		}
		startRow := 0
		if len(tb.Rows[0]) >= 2 && isGenericKVTableHeader(tb.Rows[0][0], tb.Rows[0][1]) {
			startRow = 1
		}
		validRows := 0
		nonEmptyRows := 0
		type rowKV struct {
			rowIdx int
			key    string
			val    string
		}
		var candRows []rowKV
		for r := startRow; r < len(tb.Rows); r++ {
			row := tb.Rows[r]
			if len(row) < 2 {
				continue
			}
			rawK := strings.TrimSpace(row[0])
			rawV := strings.TrimSpace(row[1])
			if rawK == "" && rawV == "" {
				continue
			}
			nonEmptyRows++
			k := cleanKVKey(rawK)
			if isValidKVKey(k) && rawV != "" {
				validRows++
				candRows = append(candRows, rowKV{rowIdx: r, key: k, val: rawV})
			}
		}
		if validRows == 0 || validRows*2 < nonEmptyRows {
			continue
		}
		rowH := tb.H / float64(max(1, len(tb.Rows)))
		for _, rkv := range candRows {
			addKV(ConvertedKeyValue{
				Key:        rkv.key,
				Value:      rkv.val,
				X:          tb.X,
				Y:          tb.Y + float64(rkv.rowIdx)*rowH,
				W:          tb.W,
				H:          rowH,
				Confidence: 0.85,
			})
		}
	}

	return out
}

func isExcludedKVBlock(b ConvertedBlock) bool {
	if strings.TrimSpace(b.Text) == "" {
		return true
	}
	switch b.Role {
	case "Header", "Footer", "TH", "TD":
		return true
	}
	return b.InTable
}

func parseInlineBlockKVs(b ConvertedBlock) []ConvertedKeyValue {
	rawLines := strings.Split(b.Text, "\n")
	var nonEmpty []string
	for _, ln := range rawLines {
		if t := strings.TrimSpace(ln); t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	if len(nonEmpty) == 0 {
		return nil
	}

	lineH := b.H / float64(len(nonEmpty))
	var out []ConvertedKeyValue
	for idx, ln := range nonEmpty {
		key, val, ok := splitInlineKV(ln)
		if !ok {
			continue
		}
		out = append(out, ConvertedKeyValue{
			Key:        key,
			Value:      val,
			X:          b.X,
			Y:          b.Y + float64(idx)*lineH,
			W:          b.W,
			H:          lineH,
			Confidence: 0.90,
		})
	}
	return out
}

func splitInlineKV(line string) (key, val string, ok bool) {
	s := strings.TrimSpace(line)
	if s == "" {
		return "", "", false
	}
	// Strip a leading bullet marker if present (e.g. "• Status: Active").
	if marker, isBullet, isList := hasListItemPrefix(s); isList && isBullet {
		rest := strings.TrimSpace(strings.TrimPrefix(s, marker))
		if rest != "" {
			s = rest
		}
	}

	// Scan for the first colon that is not part of a URL scheme or HH:MM time.
	for i, r := range s {
		if r != ':' && r != '：' {
			continue
		}
		colonEnd := i + utf8.RuneLen(r)
		after := s[colonEnd:]
		before := s[:i]

		// Skip URL schemes like http://, https://, ftp://, mailto:, tel:.
		if strings.HasPrefix(after, "//") {
			continue
		}
		if endsWithURLSchemeWord(before) {
			continue
		}
		// Skip times / ratios such as 10:30 or 16:9 where digits flank ':'.
		if len(before) > 0 && len(after) > 0 {
			prevR, _ := utf8.DecodeLastRuneInString(before)
			nextR, _ := utf8.DecodeRuneInString(after)
			if unicode.IsDigit(prevR) && unicode.IsDigit(nextR) {
				continue
			}
		}

		candKey := cleanKVKey(before)
		candVal := strings.TrimSpace(after)
		if candVal == "" {
			return "", "", false
		}
		if !isValidKVKey(candKey) {
			return "", "", false
		}
		return candKey, candVal, true
	}
	return "", "", false
}

func endsWithURLSchemeWord(before string) bool {
	trimmed := strings.TrimRight(before, " \t")
	if trimmed == "" {
		return false
	}
	// Extract trailing ASCII letter token right before ':'.
	end := len(trimmed)
	start := end
	for start > 0 {
		c := trimmed[start-1]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			start--
		} else {
			break
		}
	}
	if start == end {
		return false
	}
	switch strings.ToLower(trimmed[start:end]) {
	case "http", "https", "ftp", "mailto", "tel", "file", "data", "urn":
		return true
	}
	return false
}

func parseAdjacentLabelBlock(b ConvertedBlock) (key string, hasColon bool, ok bool) {
	if b.Lines > 2 {
		return "", false, false
	}
	s := strings.TrimSpace(b.Text)
	if s == "" || strings.Contains(s, "\n") {
		return "", false, false
	}
	if strings.HasSuffix(s, ":") || strings.HasSuffix(s, "：") {
		hasColon = true
	}
	// Reject bare URLs as adjacent labels.
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") ||
		strings.HasPrefix(low, "mailto:") || strings.HasPrefix(low, "www.") {
		return "", false, false
	}
	k := cleanKVKey(s)
	words := strings.Fields(k)
	if len(words) < 1 || len(words) > 4 {
		return "", false, false
	}
	if !isValidKVKey(k) {
		return "", false, false
	}
	if !hasColon {
		// Without an explicit trailing colon, guard against pairing arbitrary
		// prose fragments, currency values, or sentence-terminated lines.
		lastR, _ := utf8.DecodeLastRuneInString(s)
		switch lastR {
		case ',', ';', '!', '?':
			return "", false, false
		}
		firstR, _ := utf8.DecodeRuneInString(k)
		if strings.ContainsRune("$€£¥₹", firstR) {
			return "", false, false
		}
		digits, letters := 0, 0
		for _, r := range k {
			if unicode.IsDigit(r) {
				digits++
			} else if unicode.IsLetter(r) {
				letters++
			}
		}
		if digits > letters {
			return "", false, false
		}
	}
	return k, hasColon, true
}

func cleanKVKey(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ":：")
	return strings.TrimSpace(s)
}

func isValidKVKey(key string) bool {
	if key == "" {
		return false
	}
	nRunes := utf8.RuneCountInString(key)
	if nRunes < 2 || nRunes > 40 {
		return false
	}
	words := strings.Fields(key)
	if len(words) == 0 || len(words) > 5 {
		return false
	}
	low := strings.ToLower(key)
	switch low {
	case "http", "https", "ftp", "mailto", "tel", "file", "data", "urn":
		return false
	}
	if strings.Contains(low, "://") || strings.HasPrefix(low, "http:") ||
		strings.HasPrefix(low, "https:") || strings.HasPrefix(low, "mailto:") {
		return false
	}
	if strings.ContainsAny(key, "!?;\n\r") {
		return false
	}
	// Reject multi-sentence prose before the colon (e.g. "First sentence. Note:")
	// while permitting short abbreviations like "Inv. No" or "P.O. Box".
	if idx := strings.Index(key, ". "); idx >= 0 {
		beforeDot := strings.TrimSpace(key[:idx])
		if len(strings.Fields(beforeDot)) >= 2 {
			return false
		}
	}
	hasLetter := false
	for _, r := range key {
		if unicode.IsLetter(r) {
			hasLetter = true
			break
		}
	}
	return hasLetter
}

func isGenericKVTableHeader(c0, c1 string) bool {
	k0 := strings.ToLower(cleanKVKey(c0))
	k1 := strings.ToLower(cleanKVKey(c1))
	switch k0 {
	case "key", "field", "name", "attribute", "property", "label", "parameter", "item", "metric", "setting":
	default:
		return false
	}
	switch k1 {
	case "value", "description", "detail", "details", "amount", "data", "result", "setting", "info", "information", "content":
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// 3. Underline, Strikethrough & Superscript/Subscript Detection + PDF Emission
// ---------------------------------------------------------------------------

// detectLineWordDecorations inspects the scanned pixels and line word geometry
// to identify underlined words, struck-through words, superscripts, and
// subscripts inside line.
func detectLineWordDecorations(img *image.NRGBA, line convLine, sl *structuralLines, scaleX, scaleY float64) []wordDecoration {
	if len(line.words) == 0 || scaleX <= 0 || scaleY <= 0 {
		return nil
	}

	var (
		imgW, imgH int
		pageBg     = [3]uint8{255, 255, 255}
	)
	if img != nil {
		imgW, imgH = img.Bounds().Dx(), img.Bounds().Dy()
		if imgW > 0 && imgH > 0 {
			pageBg = estimatePaperBackground(img)
		}
	}

	// Precompute word pixel boxes and line-level body baseline/height metrics.
	type wBox struct {
		x0, y0, x1, y1 int
		w, h           int
		text           string
		alnum          int
		hasDesc        bool
	}
	boxes := make([]wBox, len(line.words))
	maxWordH := 0
	for i, w := range line.words {
		x0, y0, x1, y1 := wordPixelBounds(w)
		txt := strings.TrimSpace(w.text)
		if txt == "" {
			txt = strings.TrimSpace(w.raw.Text)
		}
		alnum := w.alnumCount
		hasDesc := w.hasDescender
		if alnum == 0 && txt != "" {
			var d bool
			d, _, _, alnum = classifyWordGlyphShapes(txt)
			hasDesc = hasDesc || d
		}
		bw := x1 - x0 + 1
		bh := y1 - y0 + 1
		boxes[i] = wBox{
			x0: x0, y0: y0, x1: x1, y1: y1,
			w: bw, h: bh, text: txt, alnum: alnum, hasDesc: hasDesc,
		}
		if bh > maxWordH && (alnum > 0 || utf8.RuneCountInString(txt) > 0) {
			maxWordH = bh
		}
	}

	// Dominant body word metrics (excluding tiny superscript/subscript tokens).
	var bodyHeights, bodyTops, bodyNonDescBots, bodyAllBots []float64
	if maxWordH > 0 {
		hCut := 0.75 * float64(maxWordH)
		for _, b := range boxes {
			if b.h <= 0 || float64(b.h) < hCut {
				continue
			}
			bodyHeights = append(bodyHeights, float64(b.h))
			bodyTops = append(bodyTops, float64(b.y0))
			bodyAllBots = append(bodyAllBots, float64(b.y1))
			if !b.hasDesc && b.alnum > 0 {
				bodyNonDescBots = append(bodyNonDescBots, float64(b.y1))
			}
		}
	}
	bodyH := medianFloat(bodyHeights)
	bodyTopPx := medianFloat(bodyTops)
	bodyBasePx := 0.0
	switch {
	case len(bodyNonDescBots) > 0:
		bodyBasePx = medianFloat(bodyNonDescBots)
	case line.baselinePt > 0:
		bodyBasePx = line.baselinePt / scaleY
	case len(bodyAllBots) > 0:
		bodyBasePx = medianFloat(bodyAllBots)
	}

	lineBasePx := bodyBasePx
	if line.baselinePt > 0 {
		lineBasePx = line.baselinePt / scaleY
	}
	lineX0Px := int(math.Floor(line.x0Pt / scaleX))
	lineX1Px := int(math.Ceil(line.x1Pt / scaleX))
	if lineX1Px <= lineX0Px {
		lineX0Px, lineX1Px = boxes[0].x0, boxes[0].x1
		for _, b := range boxes[1:] {
			if b.x0 < lineX0Px {
				lineX0Px = b.x0
			}
			if b.x1 > lineX1Px {
				lineX1Px = b.x1
			}
		}
	}

	var out []wordDecoration
	for i, w := range line.words {
		b := boxes[i]
		if b.w <= 0 || b.h <= 0 {
			continue
		}

		// 1. Superscript / Subscript detection (on lines with >= 2 words).
		isSup, isSub := false, false
		if len(line.words) >= 2 && bodyH > 0 {
			rc := utf8.RuneCountInString(b.text)
			if rc >= 1 && rc <= 4 && float64(b.h) < 0.75*bodyH {
				// Reject ordinary lowercase prose words (e.g. "a", "e", "è",
				// "in", "of", "to", "à", "y") separated by a normal word gap
				// so minor scan baseline jitter never turns prose into super/subscripts.
				normalGap := i > 0 && float64(b.x0-boxes[i-1].x1) > 0.25*bodyH
				proseWord := (isCommonLowerProseWord(b.text) || isAllLowercaseLetters(b.text)) && normalGap
				if !proseWord && isSuperscriptToken(b.text) && float64(b.y1) < bodyBasePx-0.28*bodyH {
					isSup = true
				} else if !proseWord && isSubscriptToken(b.text) &&
					float64(b.y1) > bodyBasePx+0.20*bodyH &&
					float64(b.y0) > bodyTopPx+0.42*bodyH {
					isSub = true
				}
			}
		}

		// 2. Pixel-based Underline & Strikethrough detection.
		var (
			hasUL, hasST bool
			ulDec, stDec wordDecoration
		)
		if img != nil && imgW > 0 && imgH > 0 {
			bg := pageBg
			if w.bgChecked {
				bg = w.bg
			}
			wordInkDist := math.Sqrt(float64(colorDistSq(w.fg.R, w.fg.G, w.fg.B, bg[0], bg[1], bg[2])))

			// Underline check immediately below baseline.
			wordBase := int(math.Round(lineBasePx))
			if line.baselinePt <= 0 && !b.hasDesc && b.y1 > 0 && math.Abs(float64(b.y1)-lineBasePx) <= 3 {
				wordBase = b.y1
			}
			if ulY0, ulY1, col, ok := detectWordUnderlinePx(img, bg, b.x0, b.x1, b.h, wordBase, lineX0Px, lineX1Px, wordInkDist, sl); ok {
				hasUL = true
				thick := ulY1 - ulY0 + 1
				ulDec = wordDecoration{
					wordIdx:     i,
					underline:   true,
					superscript: isSup,
					subscript:   isSub,
					lineY0Pt:    (0.5*float64(ulY0+ulY1) + 0.5) * scaleY,
					lineX0Pt:    float64(b.x0) * scaleX,
					lineX1Pt:    float64(b.x1+1) * scaleX,
					lineThickPt: math.Max(0.5, float64(thick)*scaleY),
					lineColor:   col,
				}
			}

			// Strikethrough check inside the middle vertical band of the word.
			if stY0, stY1, col, ok := detectWordStrikethroughPx(img, bg, b.x0, b.y0, b.x1, b.y1, b.text, b.alnum); ok {
				hasST = true
				thick := stY1 - stY0 + 1
				stDec = wordDecoration{
					wordIdx:       i,
					strikethrough: true,
					superscript:   isSup,
					subscript:     isSub,
					lineY0Pt:      (0.5*float64(stY0+stY1) + 0.5) * scaleY,
					lineX0Pt:      float64(b.x0) * scaleX,
					lineX1Pt:      float64(b.x1+1) * scaleX,
					lineThickPt:   math.Max(0.5, float64(thick)*scaleY),
					lineColor:     col,
				}
			}
		}

		switch {
		case hasUL && hasST:
			out = append(out, ulDec, stDec)
		case hasUL:
			out = append(out, ulDec)
		case hasST:
			out = append(out, stDec)
		case isSup || isSub:
			out = append(out, wordDecoration{
				wordIdx:     i,
				superscript: isSup,
				subscript:   isSub,
			})
		}
	}

	return out
}

// emitLineDecorations draws crisp live PDF vector strokes for every underline
// and strikethrough entry in decs.
func emitLineDecorations(p *Page, decs []wordDecoration) {
	if p == nil || len(decs) == 0 {
		return
	}
	pushed := false
	for _, d := range decs {
		if (!d.underline && !d.strikethrough) || d.lineX1Pt <= d.lineX0Pt {
			continue
		}
		if !pushed {
			p.Push()
			pushed = true
		}
		lw := d.lineThickPt
		if lw <= 0 {
			lw = 0.75
		}
		p.SetStrokeColor(d.lineColor)
		p.SetLineWidth(lw)
		p.Line(d.lineX0Pt, d.lineY0Pt, d.lineX1Pt, d.lineY0Pt)
	}
	if pushed {
		p.Pop()
	}
}

func wordPixelBounds(w analyzedWord) (int, int, int, int) {
	if w.inkX1 >= w.inkX0 && w.inkY1 >= w.inkY0 && (w.inkX1 > 0 || w.inkY1 > 0) {
		return w.inkX0, w.inkY0, w.inkX1, w.inkY1
	}
	if w.raw.W > 0 && w.raw.H > 0 {
		return w.raw.X, w.raw.Y, w.raw.X + w.raw.W - 1, w.raw.Y + w.raw.H - 1
	}
	return 0, 0, -1, -1
}

func isSuperscriptToken(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
		switch r {
		case '*', '†', '‡', '§', '™', '®', '©', '°', '+', '−', '²', '³', '¹':
			return true
		}
	}
	return false
}

func isCommonLowerProseWord(s string) bool {
	switch s {
	case "a", "an", "as", "at", "by", "do", "go", "he", "in", "is", "it", "me", "my", "no", "of", "on", "or", "so", "to", "up", "us", "we", "and", "are", "for", "has", "not", "the", "was":
		return true
	}
	return false
}

func isAllLowercaseLetters(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsLower(r) {
			return false
		}
	}
	return true
}

func isSubscriptToken(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func isInkPixel(img *image.NRGBA, x, y int, bg [3]uint8) bool {
	b := img.Bounds()
	if x < b.Min.X || y < b.Min.Y || x >= b.Max.X || y >= b.Max.Y {
		return false
	}
	o := (y-b.Min.Y)*img.Stride + (x-b.Min.X)*4
	return colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2], bg[0], bg[1], bg[2]) >= 36*36
}

func sampleStrokeMedianColor(img *image.NRGBA, bg [3]uint8, x0, y0, x1, y1 int, colFilter func(x int) bool) Color {
	b := img.Bounds()
	var rs, gs, bs []uint8
	for y := max(b.Min.Y, y0); y <= min(b.Max.Y-1, y1); y++ {
		for x := max(b.Min.X, x0); x <= min(b.Max.X-1, x1); x++ {
			if colFilter != nil && !colFilter(x) {
				continue
			}
			o := (y-b.Min.Y)*img.Stride + (x-b.Min.X)*4
			r, g, bl := img.Pix[o], img.Pix[o+1], img.Pix[o+2]
			if colorDistSq(r, g, bl, bg[0], bg[1], bg[2]) >= 28*28 {
				rs = append(rs, r)
				gs = append(gs, g)
				bs = append(bs, bl)
			}
		}
	}
	if len(rs) == 0 {
		return Black
	}
	c := Color{R: medianU8(rs), G: medianU8(gs), B: medianU8(bs)}
	if c.R <= 24 && c.G <= 24 && c.B <= 24 {
		return Black
	}
	return c
}

func longestHorizontalInkRun(img *image.NRGBA, bg [3]uint8, x0, x1, y0, y1 int) (bestLen, totalCov int) {
	cur := 0
	gap := 0
	for x := x0; x <= x1; x++ {
		on := false
		for y := y0; y <= y1; y++ {
			if isInkPixel(img, x, y, bg) {
				on = true
				break
			}
		}
		if on {
			totalCov++
			if gap == 1 && cur > 0 {
				cur += 2
			} else {
				cur++
			}
			gap = 0
			if cur > bestLen {
				bestLen = cur
			}
		} else {
			gap++
			if gap > 1 {
				cur = 0
			}
		}
	}
	return bestLen, totalCov
}

func detectWordUnderlinePx(img *image.NRGBA, bg [3]uint8, wx0, wx1, wordH, basePx, lineX0Px, lineX1Px int, wordInkDist float64, sl *structuralLines) (int, int, Color, bool) {
	wordW := wx1 - wx0 + 1
	if wordW < 5 || wordH < 4 {
		return 0, 0, Color{}, false
	}
	bounds := img.Bounds()
	imgW, imgH := bounds.Dx(), bounds.Dy()

	// Require crisp underline ink contrast relative to the word's own ink so
	// aged-paper texture and reverse-page bleed-through never trigger false underlines.
	minDist := 42.0
	if wordInkDist > 90 {
		if d := wordInkDist * 0.42; d > minDist {
			minDist = d
		}
	}
	minDistSq := int(minDist * minDist)
	isStrongUL := func(x, y int) bool {
		if x < bounds.Min.X || y < bounds.Min.Y || x >= bounds.Max.X || y >= bounds.Max.Y {
			return false
		}
		o := (y-bounds.Min.Y)*img.Stride + (x-bounds.Min.X)*4
		return colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2], bg[0], bg[1], bg[2]) >= minDistSq
	}
	ulRun := func(y int) (bestLen, totalCov int) {
		cur, gap := 0, 0
		for x := wx0; x <= wx1; x++ {
			if isStrongUL(x, y) {
				totalCov++
				if gap == 1 && cur > 0 {
					cur += 2
				} else {
					cur++
				}
				gap = 0
				if cur > bestLen {
					bestLen = cur
				}
			} else {
				gap++
				if gap > 1 {
					cur = 0
				}
			}
		}
		return bestLen, totalCov
	}

	bandDepth := max(4, int(math.Round(0.28*float64(wordH))))
	// Start at basePx+2 (leaving >= 1px clear gap below baseline serif feet)
	// when wordH >= 10, falling back to basePx+1 only for very small text.
	yGap := 2
	if wordH < 10 {
		yGap = 1
	}
	yStart := max(bounds.Min.Y, basePx+yGap)
	yEnd := min(bounds.Max.Y-1, basePx+bandDepth)
	if yEnd < yStart {
		return 0, 0, Color{}, false
	}

	minRun := int(math.Ceil(0.80 * float64(wordW)))

	// Find candidate horizontal rows in [yStart..yEnd] that meet coverage threshold.
	bestY0, bestY1 := -1, -1
	bestScore := 0
	for y := yStart; y <= yEnd; y++ {
		runLen, cov := ulRun(y)
		if runLen < minRun || cov < minRun {
			continue
		}
		// Expand upward/downward to measure exact stroke thickness.
		sy0, sy1 := y, y
		for sy0 > yStart {
			_, c := ulRun(sy0 - 1)
			if c*2 >= wordW {
				sy0--
			} else {
				break
			}
		}
		for sy1+1 < bounds.Max.Y {
			_, c := ulRun(sy1 + 1)
			if c*2 >= wordW {
				sy1++
			} else {
				break
			}
		}
		thick := sy1 - sy0 + 1
		if thick < 1 || thick > 4 {
			y = sy1
			continue
		}
		// Verify crisp stroke boundary: row immediately above sy0 (at least
		// when sy0 > basePx+1) and row immediately below sy1 must be mostly
		// clean background, rejecting antique serif feet and bleed-through blobs.
		if sy0 > bounds.Min.Y {
			_, aboveCov := ulRun(sy0 - 1)
			if aboveCov*10 > wordW*4 {
				y = sy1
				continue
			}
		}
		if sy1+1 < bounds.Max.Y {
			_, belowCov := ulRun(sy1 + 1)
			if belowCov*10 > wordW*3 {
				y = sy1
				continue
			}
		}
		if runLen > bestScore {
			bestScore = runLen
			bestY0, bestY1 = sy0, sy1
		}
		y = sy1
	}

	if bestY0 < 0 {
		return 0, 0, Color{}, false
	}

	// Trace full horizontal extent of the stroke to reject page-wide / table border rules.
	hasBandInk := func(x int) bool {
		for y := bestY0; y <= bestY1; y++ {
			if isInkPixel(img, x, y, bg) {
				return true
			}
		}
		return false
	}
	runLeft := wx0
	for gaps := 0; runLeft > bounds.Min.X; {
		if hasBandInk(runLeft - 1) {
			runLeft--
			gaps = 0
		} else {
			gaps++
			if gaps > 1 {
				break
			}
			runLeft--
		}
	}
	for runLeft < wx0 && !hasBandInk(runLeft) {
		runLeft++
	}

	runRight := wx1
	for gaps := 0; runRight+1 < bounds.Max.X; {
		if hasBandInk(runRight + 1) {
			runRight++
			gaps = 0
		} else {
			gaps++
			if gaps > 1 {
				break
			}
			runRight++
		}
	}
	for runRight > wx1 && !hasBandInk(runRight) {
		runRight--
	}

	strokeW := runRight - runLeft + 1
	stopsNearSpan := runLeft >= lineX0Px-8 && runRight <= lineX1Px+8 && strokeW < int(0.85*float64(imgW))
	if strokeW > wordW+14 && !stopsNearSpan {
		return 0, 0, Color{}, false
	}

	// Cross-check against structural horizontal rules extending far beyond this span.
	if sl != nil {
		for _, hl := range sl.hLines {
			if hl.y1 < bestY0-1 || hl.y0 > bestY1+1 {
				continue
			}
			if hl.x1 < wx0 || hl.x0 > wx1 {
				continue
			}
			hlW := hl.x1 - hl.x0 + 1
			if hlW > wordW+14 && (hl.x0 < lineX0Px-8 || hl.x1 > lineX1Px+8) {
				return 0, 0, Color{}, false
			}
		}
	}

	_ = imgH
	col := sampleStrokeMedianColor(img, bg, wx0, bestY0, wx1, bestY1, nil)
	return bestY0, bestY1, col, true
}

func detectWordStrikethroughPx(img *image.NRGBA, bg [3]uint8, wx0, wy0, wx1, wy1 int, text string, alnum int) (int, int, Color, bool) {
	wordW := wx1 - wx0 + 1
	wordH := wy1 - wy0 + 1
	if wordW < 8 || wordH < 6 || alnum < 1 {
		return 0, 0, Color{}, false
	}
	runeCount := utf8.RuneCountInString(text)
	bounds := img.Bounds()

	midY0 := wy0 + int(math.Floor(0.35*float64(wordH)))
	midY1 := wy0 + int(math.Ceil(0.65*float64(wordH)))
	if midY0 <= wy0 {
		midY0 = wy0 + 1
	}
	if midY1 >= wy1 {
		midY1 = wy1 - 1
	}
	midY0 = max(bounds.Min.Y, midY0)
	midY1 = min(bounds.Max.Y-1, midY1)
	if midY1 < midY0 {
		return 0, 0, Color{}, false
	}

	minRun := int(math.Ceil(0.85 * float64(wordW)))
	maxThick := max(4, int(math.Round(0.24*float64(wordH))))

	bestY0, bestY1 := -1, -1
	bestLen := 0
	for y := midY0; y <= midY1; y++ {
		runLen, cov := longestHorizontalInkRun(img, bg, wx0, wx1, y, y)
		if runLen < minRun || cov < minRun {
			continue
		}
		sy0, sy1 := y, y
		for sy0 > wy0+1 {
			r, _ := longestHorizontalInkRun(img, bg, wx0, wx1, sy0-1, sy0-1)
			if r >= minRun {
				sy0--
			} else {
				break
			}
		}
		for sy1 < wy1-1 {
			r, _ := longestHorizontalInkRun(img, bg, wx0, wx1, sy1+1, sy1+1)
			if r >= minRun {
				sy1++
			} else {
				break
			}
		}
		thick := sy1 - sy0 + 1
		if thick < 1 || thick > maxThick {
			y = sy1
			continue
		}
		if runLen > bestLen {
			bestLen = runLen
			bestY0, bestY1 = sy0, sy1
		}
		y = sy1
	}

	if bestY0 < 0 {
		return 0, 0, Color{}, false
	}

	// Verify real letter ink exists both above and below the strike band AND
	// that the strike bridges interior inter-letter whitespace gaps (rejects
	// bare dashes, solid bars, overhanging crossbars like "44,", and single-glyph
	// crossbars like "H"/"E").
	aboveInkCols, belowInkCols := 0, 0
	firstLetterCol, lastLetterCol := -1, -1
	onStrikeCol := make([]bool, wordW)
	hasLetterCol := make([]bool, wordW)
	for x := wx0; x <= wx1; x++ {
		onStrike := false
		for y := bestY0; y <= bestY1; y++ {
			if isInkPixel(img, x, y, bg) {
				onStrike = true
				break
			}
		}
		hasAbove := false
		for y := wy0; y < bestY0-1; y++ {
			if isInkPixel(img, x, y, bg) {
				hasAbove = true
				break
			}
		}
		hasBelow := false
		for y := bestY1 + 2; y <= wy1; y++ {
			if isInkPixel(img, x, y, bg) {
				hasBelow = true
				break
			}
		}
		if hasAbove {
			aboveInkCols++
		}
		if hasBelow {
			belowInkCols++
		}
		onStrikeCol[x-wx0] = onStrike
		if hasAbove || hasBelow {
			hasLetterCol[x-wx0] = true
			if firstLetterCol < 0 {
				firstLetterCol = x - wx0
			}
			lastLetterCol = x - wx0
		}
	}

	gapBridgeCols := 0
	isGapCol := make([]bool, wordW)
	if firstLetterCol >= 0 && lastLetterCol > firstLetterCol {
		for cx := firstLetterCol + 1; cx < lastLetterCol; cx++ {
			if onStrikeCol[cx] && !hasLetterCol[cx] {
				gapBridgeCols++
				isGapCol[cx] = true
			}
		}
	}

	if aboveInkCols*10 < wordW || belowInkCols*10 < wordW {
		return 0, 0, Color{}, false
	}
	if runeCount < 2 {
		// For a single character (e.g. "H" or "E"), only flag strikethrough if
		// the horizontal bar actually extends outside the glyph bounding box.
		extL := wx0-2 >= bounds.Min.X && isInkPixel(img, wx0-1, bestY0, bg) && isInkPixel(img, wx0-2, bestY0, bg)
		extR := wx1+2 < bounds.Max.X && isInkPixel(img, wx1+1, bestY0, bg) && isInkPixel(img, wx1+2, bestY0, bg)
		if !extL && !extR {
			return 0, 0, Color{}, false
		}
	} else {
		minGapCols := 2
		if wordW < 18 {
			minGapCols = 1
		}
		if gapBridgeCols < minGapCols {
			return 0, 0, Color{}, false
		}
	}

	// Prefer sampling strike color from gap-bridging columns so colored strikes
	// over black text recover their true stroke color.
	var col Color
	if gapBridgeCols > 0 {
		col = sampleStrokeMedianColor(img, bg, wx0, bestY0, wx1, bestY1, func(x int) bool {
			return x >= wx0 && x <= wx1 && isGapCol[x-wx0]
		})
	} else {
		col = sampleStrokeMedianColor(img, bg, wx0, bestY0, wx1, bestY1, nil)
	}
	return bestY0, bestY1, col, true
}
