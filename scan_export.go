package gopdf

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MergedTable represents a logical table spanning two or more consecutive
// pages, with repeated column header rows removed.
type MergedTable struct {
	StartPage int        `json:"start_page"`
	EndPage   int        `json:"end_page"`
	NumCols   int        `json:"num_cols"`
	Rows      [][]string `json:"rows"`
}

// CrossPageLink records a detected reading-order continuation (a split
// paragraph or multi-page table) from one page to the next.
type CrossPageLink struct {
	FromPage  int    `json:"from_page"`
	ToPage    int    `json:"to_page"`
	FromBlock int    `json:"from_block"`
	ToBlock   int    `json:"to_block"`
	Kind      string `json:"kind"` // "paragraph" or "table"
}

// detectedLink is a clickable URI or email region detected inside a converted
// line, expressed in top-left PDF points matching Page.LinkURL.
type detectedLink struct {
	X, Y, W, H float64
	URL        string

	// start and end delimit the link's visible text in the line's text as
	// the converter writes it (spans joined by single spaces); valid only
	// when fromSpans is set, i.e. the line was measured from its spans.
	start, end int
	text       string
	fromSpans  bool
}

// detectRunningHeaderFooterKeys identifies repeating running headers and
// footers across multi-page scanned documents. It returns a map of
// pageIdx -> paragraphIdx -> "Header"|"Footer".
//
// Detection only activates for documents with at least 3 pages. Candidate
// blocks near the top (y < 0.12*pageH) or bottom (y > 0.88*pageH) of each page
// are normalized by replacing digit runs and standalone Roman numerals with
// '#' and collapsing whitespace, then grouped by (band, round(y/8)*8, normText).
// Patterns appearing on at least max(3, ceil(0.60*len(pages))) distinct pages
// are flagged.
func detectRunningHeaderFooterKeys(pages []pageLayoutPlan, pageHeights []float64) map[int]map[int]string {
	nPages := len(pages)
	if nPages < 3 {
		return nil
	}

	type hfKey struct {
		band     string // "top" or "bot"
		quantY   int
		normText string
	}
	type hfOcc struct {
		pageIdx int
		paraIdx int
	}
	type hfGroup struct {
		pages map[int]bool
		occs  []hfOcc
	}

	groups := make(map[hfKey]*hfGroup)
	for pIdx, plan := range pages {
		if pIdx >= len(pageHeights) || pageHeights[pIdx] <= 0 {
			continue
		}
		pageH := pageHeights[pIdx]
		topLimit := 0.12 * pageH
		botLimit := 0.88 * pageH

		for paraIdx, para := range plan.paragraphs {
			if len(para.lines) == 0 || para.inTable || len(para.lines) > 3 {
				continue
			}
			_, _, yRef := paraVerticalRef(para)
			var band string
			switch {
			case yRef < topLimit:
				band = "top"
			case yRef > botLimit:
				band = "bot"
			default:
				continue
			}
			norm := normalizeHeaderFooterText(paragraphPlainText(para))
			if norm == "" {
				continue
			}
			key := hfKey{
				band:     band,
				quantY:   int(math.Round(yRef/8.0)) * 8,
				normText: norm,
			}
			g := groups[key]
			if g == nil {
				g = &hfGroup{pages: make(map[int]bool)}
				groups[key] = g
			}
			g.pages[pIdx] = true
			g.occs = append(g.occs, hfOcc{pageIdx: pIdx, paraIdx: paraIdx})
		}
	}

	// Exact ceil(0.60 * nPages), clamped to at least 3 pages.
	minPages := (3*nPages + 4) / 5
	if minPages < 3 {
		minPages = 3
	}

	var result map[int]map[int]string
	for key, g := range groups {
		if len(g.pages) < minPages {
			continue
		}
		label := "Header"
		if key.band == "bot" {
			label = "Footer"
		}
		if result == nil {
			result = make(map[int]map[int]string)
		}
		for _, occ := range g.occs {
			if result[occ.pageIdx] == nil {
				result[occ.pageIdx] = make(map[int]string)
			}
			result[occ.pageIdx][occ.paraIdx] = label
		}
	}
	return result
}

// detectRunningHeaderFooterFromReports runs the same repeating header/footer
// detection over exported PageConvertReport slices when positional coordinates
// are present, allowing Markdown/PlainText export to suppress untagged running
// headers and footers automatically.
func detectRunningHeaderFooterFromReports(pages []PageConvertReport) map[int]map[int]string {
	nPages := len(pages)
	if nPages < 3 {
		return nil
	}

	maxYAll := 0.0
	for _, pg := range pages {
		for _, b := range pg.Blocks {
			if bot := b.Y + b.H; bot > maxYAll {
				maxYAll = bot
			}
			if b.Y > maxYAll {
				maxYAll = b.Y
			}
		}
		for _, tb := range pg.TablesDetail {
			if bot := tb.Y + tb.H; bot > maxYAll {
				maxYAll = bot
			}
		}
	}
	// Require plausible page coordinates so synthetic tests with Y==0 do not
	// accidentally classify body blocks as top headers.
	if maxYAll < 200 {
		return nil
	}

	// Estimate nominal page height conservatively from observed bottommost
	// content (usually around 92-96% of physical page height).
	estPageH := maxYAll / 0.94
	if estPageH < maxYAll+20 {
		estPageH = maxYAll + 20
	}

	type hfKey struct {
		band     string
		quantY   int
		normText string
	}
	type hfOcc struct {
		pageIdx  int
		blockIdx int
	}
	type hfGroup struct {
		pages map[int]bool
		occs  []hfOcc
	}

	groups := make(map[hfKey]*hfGroup)
	topLimit := 0.12 * estPageH
	botLimit := 0.88 * estPageH

	for pIdx, pg := range pages {
		for bIdx, b := range pg.Blocks {
			if b.InTable || b.Role == "TH" || b.Role == "TD" || b.Lines > 3 {
				continue
			}
			yRef := b.Y + b.H*0.5
			if b.H <= 0 {
				yRef = b.Y
			}
			var band string
			switch {
			case yRef < topLimit:
				band = "top"
			case yRef > botLimit:
				band = "bot"
			default:
				continue
			}
			norm := normalizeHeaderFooterText(b.Text)
			if norm == "" {
				continue
			}
			key := hfKey{
				band:     band,
				quantY:   int(math.Round(yRef/8.0)) * 8,
				normText: norm,
			}
			g := groups[key]
			if g == nil {
				g = &hfGroup{pages: make(map[int]bool)}
				groups[key] = g
			}
			g.pages[pIdx] = true
			g.occs = append(g.occs, hfOcc{pageIdx: pIdx, blockIdx: bIdx})
		}
	}

	minPages := (3*nPages + 4) / 5
	if minPages < 3 {
		minPages = 3
	}

	var result map[int]map[int]string
	for key, g := range groups {
		if len(g.pages) < minPages {
			continue
		}
		label := "Header"
		if key.band == "bot" {
			label = "Footer"
		}
		if result == nil {
			result = make(map[int]map[int]string)
		}
		for _, occ := range g.occs {
			if result[occ.pageIdx] == nil {
				result[occ.pageIdx] = make(map[int]string)
			}
			result[occ.pageIdx][occ.blockIdx] = label
		}
	}
	return result
}

func paraVerticalRef(p convParagraph) (yTop, yBot, yRef float64) {
	if len(p.lines) > 0 && (p.lines[0].y1Pt > p.lines[0].y0Pt || p.lines[0].baselinePt > 0) {
		yTop, yBot = ySpanOfLines(p.lines)
		yRef = p.lines[0].baselinePt
		if yRef <= 0 {
			yRef = 0.5 * (yTop + yBot)
		}
		return yTop, yBot, yRef
	}
	yRef = p.yPt
	sz := p.fontSizePt
	if sz <= 0 {
		sz = 10.0
	}
	return yRef - sz*0.8, yRef + sz*0.2, yRef
}

// normalizeHeaderFooterText lowercases s, replaces ASCII digit runs and
// standalone Roman numerals (i, ii, iii, iv, v, ...) with '#', and collapses
// runs of whitespace to a single ASCII space.
func normalizeHeaderFooterText(s string) string {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return ""
	}
	runes := []rune(lower)
	n := len(runes)
	var b strings.Builder
	b.Grow(len(lower))

	pendingSpace := false
	emitSpace := func() {
		if b.Len() > 0 {
			pendingSpace = true
		}
	}
	flushSpace := func() {
		if pendingSpace {
			b.WriteByte(' ')
			pendingSpace = false
		}
	}

	for i := 0; i < n; {
		r := runes[i]
		switch {
		case unicode.IsSpace(r):
			emitSpace()
			i++
		case r >= '0' && r <= '9':
			flushSpace()
			b.WriteByte('#')
			for i < n && runes[i] >= '0' && runes[i] <= '9' {
				i++
			}
		case unicode.IsLetter(r):
			start := i
			for i < n && unicode.IsLetter(runes[i]) {
				i++
			}
			tok := string(runes[start:i])
			prevDigit := start > 0 && runes[start-1] >= '0' && runes[start-1] <= '9'
			nextDigit := i < n && runes[i] >= '0' && runes[i] <= '9'
			flushSpace()
			if !prevDigit && !nextDigit && isStandaloneRomanNumeral(tok) {
				b.WriteByte('#')
			} else {
				b.WriteString(tok)
			}
		default:
			flushSpace()
			b.WriteRune(r)
			i++
		}
	}
	return strings.TrimSpace(b.String())
}

// isStandaloneRomanNumeral reports whether lowercase s is a canonical Roman
// numeral in the range 1..399 (excluding bare single-letter 'l' and 'c' so
// section identifiers like "Plan C" are not conflated with page numbers).
func isStandaloneRomanNumeral(s string) bool {
	if s == "" || s == "l" || s == "c" {
		return false
	}
	i := 0
	n := len(s)
	// Hundreds: c, cc, ccc (100..300)
	for cnt := 0; cnt < 3 && i < n && s[i] == 'c'; cnt++ {
		i++
	}
	// Tens: xc, xl, l?x{0,3}
	if i+1 < n && s[i] == 'x' && (s[i+1] == 'c' || s[i+1] == 'l') {
		i += 2
	} else {
		if i < n && s[i] == 'l' {
			i++
		}
		for cnt := 0; cnt < 3 && i < n && s[i] == 'x'; cnt++ {
			i++
		}
	}
	// Ones: ix, iv, v?i{0,3}
	if i+1 < n && s[i] == 'i' && (s[i+1] == 'x' || s[i+1] == 'v') {
		i += 2
	} else {
		if i < n && s[i] == 'v' {
			i++
		}
		for cnt := 0; cnt < 3 && i < n && s[i] == 'i'; cnt++ {
			i++
		}
	}
	return i == n
}

// analyzeCrossPageContinuity inspects consecutive pages to detect paragraphs
// split across a page break and multi-page tables continuing from the bottom of
// one page to the top of the next (merging rows and skipping repeated header
// rows).
func analyzeCrossPageContinuity(pages []PageConvertReport, headerFooter map[int]map[int]string) (links []CrossPageLink, mergedTables []MergedTable) {
	if len(pages) < 2 {
		return nil, nil
	}

	isHF := func(pageIdx, blockIdx int, b ConvertedBlock) bool {
		if b.Role == "Header" || b.Role == "Footer" {
			return true
		}
		if headerFooter != nil && headerFooter[pageIdx][blockIdx] != "" {
			return true
		}
		return false
	}

	// Estimate overall vertical content span for page-bottom / page-top checks.
	maxYAll := 0.0
	for _, pg := range pages {
		for _, b := range pg.Blocks {
			if bot := b.Y + b.H; bot > maxYAll {
				maxYAll = bot
			}
			if b.Y > maxYAll {
				maxYAll = b.Y
			}
		}
		for _, tb := range pg.TablesDetail {
			if bot := tb.Y + tb.H; bot > maxYAll {
				maxYAll = bot
			}
			if tb.Y > maxYAll {
				maxYAll = tb.Y
			}
		}
	}

	// 1. Detect cross-page paragraph continuations.
	for i := 0; i < len(pages)-1; i++ {
		lastIdx := -1
		for bi := len(pages[i].Blocks) - 1; bi >= 0; bi-- {
			b := pages[i].Blocks[bi]
			if isHF(i, bi, b) || strings.TrimSpace(b.Text) == "" {
				continue
			}
			lastIdx = bi
			break
		}
		firstIdx := -1
		for bi := 0; bi < len(pages[i+1].Blocks); bi++ {
			b := pages[i+1].Blocks[bi]
			if isHF(i+1, bi, b) || strings.TrimSpace(b.Text) == "" {
				continue
			}
			firstIdx = bi
			break
		}
		if lastIdx < 0 || firstIdx < 0 {
			continue
		}
		lastBlk := pages[i].Blocks[lastIdx]
		firstBlk := pages[i+1].Blocks[firstIdx]

		if lastBlk.Role != "P" || firstBlk.Role != "P" || lastBlk.InTable || firstBlk.InTable {
			continue
		}
		// Ensure no table sits after lastBlk on page i or before firstBlk on page i+1.
		blockedByTable := false
		for _, tb := range pages[i].TablesDetail {
			if lastBlk.Y > 0 && tb.Y > lastBlk.Y+lastBlk.H+4 {
				blockedByTable = true
				break
			}
		}
		if !blockedByTable {
			for _, tb := range pages[i+1].TablesDetail {
				if firstBlk.Y > 0 && (tb.Y > 0 || tb.H > 0) && tb.Y+tb.H < firstBlk.Y-4 {
					blockedByTable = true
					break
				}
			}
		}
		if blockedByTable {
			continue
		}

		if endsWithSentenceTerminator(lastBlk.Text) {
			continue
		}

		firstTrim := strings.TrimSpace(firstBlk.Text)
		firstRune, _ := utf8.DecodeRuneInString(firstTrim)
		startsLower := unicode.IsLower(firstRune)
		matchingStyle := math.Abs(firstBlk.FontSize-lastBlk.FontSize) <= 1.0 &&
			math.Abs(firstBlk.X-lastBlk.X) <= 12.0

		if startsLower || matchingStyle {
			links = append(links, CrossPageLink{
				FromPage:  i,
				ToPage:    i + 1,
				FromBlock: lastIdx,
				ToBlock:   firstIdx,
				Kind:      "paragraph",
			})
		}
	}

	// 2. Detect multi-page table continuations and chain multi-page spans into
	// MergedTable records.
	type tableKey struct {
		pageIdx  int
		tableIdx int
	}
	// Map from a page's continuation table key to the index in mergedTables.
	activeMerge := make(map[tableKey]int)

	for i := 0; i < len(pages)-1; i++ {
		if len(pages[i].TablesDetail) == 0 || len(pages[i+1].TablesDetail) == 0 {
			continue
		}

		// Lowest-reaching table on page i.
		t1Idx := len(pages[i].TablesDetail) - 1
		bestBot := pages[i].TablesDetail[t1Idx].Y + pages[i].TablesDetail[t1Idx].H
		for k, tb := range pages[i].TablesDetail {
			if bot := tb.Y + tb.H; bot > bestBot {
				bestBot = bot
				t1Idx = k
			}
		}
		// Highest-starting table on page i+1.
		t2Idx := 0
		bestTop := pages[i+1].TablesDetail[0].Y
		for k, tb := range pages[i+1].TablesDetail {
			if tb.Y < bestTop {
				bestTop = tb.Y
				t2Idx = k
			}
		}

		t1 := pages[i].TablesDetail[t1Idx]
		t2 := pages[i+1].TablesDetail[t2Idx]

		// Verify no non-table body block appears below t1 on page i or above t2 on page i+1.
		if hasBodyBlockBelowTable(pages[i], i, t1, isHF) || hasBodyBlockAboveTable(pages[i+1], i+1, t2, isHF) {
			continue
		}

		// Check near-bottom on page i and near-top on page i+1 when coordinates exist.
		if maxYAll > 0 && (t1.Y > 0 || t1.H > 0 || t2.Y > 0 || t2.H > 0) {
			t1Bot := t1.Y + t1.H
			if t1Bot < maxYAll*0.50 || t2.Y > maxYAll*0.38 {
				continue
			}
		}

		cols1 := effectiveTableCols(t1)
		cols2 := effectiveTableCols(t2)
		if cols1 < 1 || cols1 != cols2 {
			continue
		}
		if !tableColumnsAligned(t1, t2, cols1, 20.0) {
			continue
		}

		links = append(links, CrossPageLink{
			FromPage:  i,
			ToPage:    i + 1,
			FromBlock: t1Idx,
			ToBlock:   t2Idx,
			Kind:      "table",
		})

		k1 := tableKey{pageIdx: i, tableIdx: t1Idx}
		k2 := tableKey{pageIdx: i + 1, tableIdx: t2Idx}
		if mIdx, ok := activeMerge[k1]; ok {
			mt := &mergedTables[mIdx]
			mt.EndPage = i + 1
			appendMergedTableRows(mt, t2.Rows)
			activeMerge[k2] = mIdx
		} else {
			mt := MergedTable{
				StartPage: i,
				EndPage:   i + 1,
				NumCols:   cols1,
			}
			for _, row := range t1.Rows {
				mt.Rows = append(mt.Rows, cloneStringSlice(row))
			}
			appendMergedTableRows(&mt, t2.Rows)
			mergedTables = append(mergedTables, mt)
			mIdx := len(mergedTables) - 1
			activeMerge[k1] = mIdx
			activeMerge[k2] = mIdx
		}
	}

	return links, mergedTables
}

func endsWithSentenceTerminator(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	runes := []rune(trimmed)
	last := runes[len(runes)-1]
	switch last {
	case '.', '!', '?', ':', ';':
		return true
	case '"', '\'', '”', '’', '»':
		if len(runes) >= 2 {
			switch runes[len(runes)-2] {
			case '.', '!', '?', ':', ';':
				return true
			}
		}
	}
	return false
}

func hasBodyBlockBelowTable(pg PageConvertReport, pageIdx int, tb ConvertedTable,
	isHF func(int, int, ConvertedBlock) bool) bool {
	if tb.Y <= 0 && tb.H <= 0 {
		return false
	}
	tbBot := tb.Y + tb.H
	for bi, b := range pg.Blocks {
		if b.InTable || b.Role == "TH" || b.Role == "TD" || isHF(pageIdx, bi, b) {
			continue
		}
		if strings.TrimSpace(b.Text) == "" {
			continue
		}
		if b.Y > tbBot+4 {
			return true
		}
	}
	return false
}

func hasBodyBlockAboveTable(pg PageConvertReport, pageIdx int, tb ConvertedTable,
	isHF func(int, int, ConvertedBlock) bool) bool {
	if tb.Y <= 0 && tb.H <= 0 {
		return false
	}
	for bi, b := range pg.Blocks {
		if b.InTable || b.Role == "TH" || b.Role == "TD" || isHF(pageIdx, bi, b) {
			continue
		}
		if strings.TrimSpace(b.Text) == "" {
			continue
		}
		if b.Y+b.H < tb.Y-4 {
			return true
		}
	}
	return false
}

func effectiveTableCols(t ConvertedTable) int {
	if t.NumCols > 0 {
		return t.NumCols
	}
	if len(t.ColBounds) > 0 {
		return len(t.ColBounds)
	}
	maxC := 0
	for _, row := range t.Rows {
		if len(row) > maxC {
			maxC = len(row)
		}
	}
	return maxC
}

func tableColumnsAligned(t1, t2 ConvertedTable, cols int, maxDeltaPt float64) bool {
	if len(t1.ColBounds) == cols && len(t2.ColBounds) == cols {
		for c := 0; c < cols; c++ {
			c1 := 0.5 * (t1.ColBounds[c][0] + t1.ColBounds[c][1])
			c2 := 0.5 * (t2.ColBounds[c][0] + t2.ColBounds[c][1])
			if math.Abs(c1-c2) > maxDeltaPt {
				return false
			}
		}
		return true
	}
	// Fallback when ColBounds are absent: compare outer horizontal edges.
	if t1.W > 0 && t2.W > 0 {
		if math.Abs(t1.X-t2.X) > maxDeltaPt || math.Abs((t1.X+t1.W)-(t2.X+t2.W)) > maxDeltaPt {
			return false
		}
	}
	return true
}

func appendMergedTableRows(mt *MergedTable, nextRows [][]string) {
	if len(nextRows) == 0 {
		return
	}
	start := 0
	if len(mt.Rows) > 0 && tableRowsEqual(mt.Rows[0], nextRows[0]) {
		start = 1
	}
	for _, row := range nextRows[start:] {
		mt.Rows = append(mt.Rows, cloneStringSlice(row))
	}
}

func tableRowsEqual(a, b []string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	anyNonEmpty := false
	for i := range a {
		ca := collapseExportSpaces(a[i])
		cb := collapseExportSpaces(b[i])
		if ca != "" {
			anyNonEmpty = true
		}
		if !strings.EqualFold(ca, cb) {
			return false
		}
	}
	return anyNonEmpty
}

func collapseExportSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func cloneStringSlice(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// Markdown renders the converted document across all pages as clean
// GitHub-Flavored Markdown: headings (# H1, ## H2), bullet list items (- item),
// GFM pipe tables (deduplicating redundant TH/TD blocks and merging cross-page
// tables), running headers/footers omitted, and cross-page split paragraphs
// stitched cleanly.
func (r *ScanConvertReport) Markdown() string {
	return r.renderTextDocument(true)
}

// PlainText renders the converted document across all pages in clean reading
// order, skipping running headers/footers and cleanly joining cross-page
// stitched paragraphs.
func (r *ScanConvertReport) PlainText() string {
	return r.renderTextDocument(false)
}

func (r *ScanConvertReport) renderTextDocument(markdown bool) string {
	if r == nil || len(r.Pages) == 0 {
		return ""
	}

	hf := detectRunningHeaderFooterFromReports(r.Pages)
	links, mergedTables := analyzeCrossPageContinuity(r.Pages, hf)

	type blkRef struct {
		pageIdx  int
		blockIdx int
	}
	type tblRef struct {
		pageIdx  int
		tableIdx int
	}

	// Build paragraph continuation chains and identify consumed continuation blocks.
	paraNext := make(map[blkRef]blkRef)
	paraConsumed := make(map[blkRef]bool)
	// Build table merge start map and identify continuation tables to skip.
	tblNext := make(map[tblRef]tblRef)
	tblConsumed := make(map[tblRef]bool)

	for _, lk := range links {
		switch lk.Kind {
		case "paragraph":
			from := blkRef{lk.FromPage, lk.FromBlock}
			to := blkRef{lk.ToPage, lk.ToBlock}
			paraNext[from] = to
			paraConsumed[to] = true
		case "table":
			from := tblRef{lk.FromPage, lk.FromBlock}
			to := tblRef{lk.ToPage, lk.ToBlock}
			tblNext[from] = to
			tblConsumed[to] = true
		}
	}

	// Map each merged table's starting (pageIdx, tableIdx) -> MergedTable.
	mergedByStart := make(map[tblRef]MergedTable)
	for _, mt := range mergedTables {
		// Find the starting table on StartPage that has an outgoing table link.
		for from := range tblNext {
			if from.pageIdx == mt.StartPage && !tblConsumed[from] {
				mergedByStart[from] = mt
				break
			}
		}
	}

	isHF := func(pIdx, bIdx int, b ConvertedBlock) bool {
		if b.Role == "Header" || b.Role == "Footer" {
			return true
		}
		if hf != nil && hf[pIdx][bIdx] != "" {
			return true
		}
		return false
	}

	type piece struct {
		text   string
		isList bool
	}
	var pieces []piece

	for pIdx, pg := range r.Pages {
		emittedTbl := make([]bool, len(pg.TablesDetail))

		emitTable := func(tIdx int) {
			if tIdx < 0 || tIdx >= len(pg.TablesDetail) || emittedTbl[tIdx] {
				return
			}
			emittedTbl[tIdx] = true
			ref := tblRef{pIdx, tIdx}
			if tblConsumed[ref] {
				return
			}
			var rows [][]string
			var numCols int
			if mt, ok := mergedByStart[ref]; ok {
				rows = mt.Rows
				numCols = mt.NumCols
			} else {
				rows = pg.TablesDetail[tIdx].Rows
				numCols = pg.TablesDetail[tIdx].NumCols
			}
			var rendered string
			if markdown {
				rendered = formatMarkdownTable(rows, numCols)
			} else {
				rendered = formatPlainTextTable(rows)
			}
			if rendered != "" {
				pieces = append(pieces, piece{text: rendered})
			}
		}

		// Order table indices top-to-bottom for positional interleaving.
		tblOrder := make([]int, len(pg.TablesDetail))
		for k := range pg.TablesDetail {
			tblOrder[k] = k
		}
		sort.SliceStable(tblOrder, func(a, b int) bool {
			return pg.TablesDetail[tblOrder[a]].Y < pg.TablesDetail[tblOrder[b]].Y
		})

		matchTableForBlock := func(b ConvertedBlock) int {
			cx := b.X + b.W*0.5
			cy := b.Y + b.H*0.5
			for _, tIdx := range tblOrder {
				tb := pg.TablesDetail[tIdx]
				if tb.W > 0 && tb.H > 0 {
					if cx >= tb.X-6 && cx <= tb.X+tb.W+6 && cy >= tb.Y-6 && cy <= tb.Y+tb.H+6 {
						return tIdx
					}
				}
			}
			for _, tIdx := range tblOrder {
				if !emittedTbl[tIdx] {
					return tIdx
				}
			}
			return -1
		}

		for bIdx, b := range pg.Blocks {
			if isHF(pIdx, bIdx, b) {
				continue
			}
			ref := blkRef{pIdx, bIdx}
			if paraConsumed[ref] {
				continue
			}

			// Skip TH/TD blocks already represented in TablesDetail, emitting
			// the corresponding structured table at the block's reading position.
			if len(pg.TablesDetail) > 0 && (b.InTable || b.Role == "TH" || b.Role == "TD") {
				if tIdx := matchTableForBlock(b); tIdx >= 0 {
					emitTable(tIdx)
				}
				continue
			}

			// Emit any unemitted tables that sit strictly above this block.
			if b.Y > 0 {
				for _, tIdx := range tblOrder {
					if emittedTbl[tIdx] {
						continue
					}
					tb := pg.TablesDetail[tIdx]
					if (tb.Y > 0 || tb.H > 0) && tb.Y+tb.H*0.5 < b.Y {
						emitTable(tIdx)
					}
				}
			}

			txt := cleanOCRProseText(strings.TrimSpace(b.Text))
			if txt == "" {
				continue
			}

			// Follow any cross-page stitched paragraph chain.
			cur := ref
			seenChain := map[blkRef]bool{cur: true}
			for {
				nxt, ok := paraNext[cur]
				if !ok || seenChain[nxt] {
					break
				}
				seenChain[nxt] = true
				if nxt.pageIdx >= 0 && nxt.pageIdx < len(r.Pages) &&
					nxt.blockIdx >= 0 && nxt.blockIdx < len(r.Pages[nxt.pageIdx].Blocks) {
					nextTxt := cleanOCRProseText(strings.TrimSpace(r.Pages[nxt.pageIdx].Blocks[nxt.blockIdx].Text))
					txt = joinStitchedParagraphText(txt, nextTxt)
				}
				cur = nxt
			}

			if !markdown {
				pieces = append(pieces, piece{
					text:   txt,
					isList: b.Role == "LI",
				})
				continue
			}

			switch b.Role {
			case "H1":
				pieces = append(pieces, piece{text: "# " + txt})
			case "H2":
				pieces = append(pieces, piece{text: "## " + txt})
			case "H3":
				pieces = append(pieces, piece{text: "### " + txt})
			case "H4":
				pieces = append(pieces, piece{text: "#### " + txt})
			case "H5":
				pieces = append(pieces, piece{text: "##### " + txt})
			case "H6":
				pieces = append(pieces, piece{text: "###### " + txt})
			case "LI":
				itemTxt := stripBulletMarker(txt)
				pieces = append(pieces, piece{text: "- " + itemTxt, isList: true})
			case "Formula":
				latex := txt
				for _, fm := range pg.Formulas {
					if fm.LaTeX != "" && (strings.Contains(txt, fm.Text) || strings.Contains(fm.Text, txt)) {
						latex = fm.LaTeX
						break
					}
				}
				pieces = append(pieces, piece{text: "$$\n" + latex + "\n$$"})
			case "Caption":
				pieces = append(pieces, piece{text: "*" + txt + "*"})
			default:
				pieces = append(pieces, piece{text: txt})
			}
		}

		// Emit any tables not yet emitted on this page (e.g. tables with no
		// corresponding TH/TD blocks in Blocks).
		for _, tIdx := range tblOrder {
			if !emittedTbl[tIdx] {
				emitTable(tIdx)
			}
		}

		// Emit any decoded 1D/2D barcodes & QR codes on this page in Markdown.
		if markdown && len(pg.Barcodes) > 0 {
			for _, bc := range pg.Barcodes {
				pieces = append(pieces, piece{
					text:   fmt.Sprintf("- **%s**: %s", bc.Format, markdownCodeSpan(bc.Value)),
					isList: true,
				})
			}
		}
	}

	var out strings.Builder
	for i, pc := range pieces {
		if i > 0 {
			if pc.isList && pieces[i-1].isList {
				out.WriteByte('\n')
			} else {
				out.WriteString("\n\n")
			}
		}
		out.WriteString(pc.text)
	}
	return out.String()
}

func joinStitchedParagraphText(prev, next string) string {
	prev = strings.TrimSpace(prev)
	next = strings.TrimSpace(next)
	if prev == "" {
		return next
	}
	if next == "" {
		return prev
	}
	// Strip Unicode soft hyphen if the page broke mid-word.
	if strings.HasSuffix(prev, "\u00ad") {
		return strings.TrimSuffix(prev, "\u00ad") + next
	}
	return joinSpanWords(prev, next)
}

func stripBulletMarker(s string) string {
	trimmed := strings.TrimSpace(s)
	if marker, isBullet, ok := hasListItemPrefix(trimmed); ok && isBullet {
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, marker))
		if rest != "" {
			return rest
		}
	}
	return trimmed
}

func formatMarkdownTable(rows [][]string, numCols int) string {
	if len(rows) == 0 {
		return ""
	}
	cols := numCols
	for _, row := range rows {
		if len(row) > cols {
			cols = len(row)
		}
	}
	if cols == 0 {
		return ""
	}

	var b strings.Builder
	writeRow := func(row []string) {
		b.WriteString("|")
		for c := 0; c < cols; c++ {
			cell := ""
			if c < len(row) {
				cell = escapeMarkdownTableCell(row[c])
			}
			b.WriteByte(' ')
			b.WriteString(cell)
			b.WriteString(" |")
		}
	}

	writeRow(rows[0])
	b.WriteByte('\n')
	b.WriteString("|")
	for c := 0; c < cols; c++ {
		b.WriteString(" --- |")
	}
	for _, row := range rows[1:] {
		b.WriteByte('\n')
		writeRow(row)
	}
	return b.String()
}

// markdownCodeSpan wraps s in a CommonMark inline code span using a backtick
// fence strictly longer than the longest backtick run in s, normalizing line
// breaks to spaces and adding single-space padding when s begins or ends with
// a backtick (or has symmetric outer spaces around non-space content).
func markdownCodeSpan(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")

	maxRun, curRun := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			curRun++
			if curRun > maxRun {
				maxRun = curRun
			}
		} else {
			curRun = 0
		}
	}
	fence := strings.Repeat("`", maxRun+1)
	if len(s) > 0 && (s[0] == '`' || s[len(s)-1] == '`' || (s[0] == ' ' && s[len(s)-1] == ' ' && strings.TrimSpace(s) != "")) {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

func escapeMarkdownTableCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.TrimSpace(s)
	if !strings.ContainsRune(s, '|') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); {
		if s[i] == '\\' {
			j := i
			for j < len(s) && s[j] == '\\' {
				j++
			}
			if j < len(s) && s[j] == '|' {
				// Double every backslash in a run immediately preceding '|' so
				// GFM pairs all original backslashes and still treats '\|' as
				// an escaped pipe rather than splitting columns.
				for k := i; k < j; k++ {
					b.WriteString(`\\`)
				}
				b.WriteString(`\|`)
				i = j + 1
				continue
			}
			b.WriteString(s[i:j])
			i = j
			continue
		}
		if s[i] == '|' {
			b.WriteString(`\|`)
			i++
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func formatPlainTextTable(rows [][]string) string {
	if len(rows) == 0 {
		return ""
	}
	var lines []string
	for _, row := range rows {
		cells := make([]string, len(row))
		for i, c := range row {
			cells[i] = collapseExportSpaces(c)
		}
		line := strings.TrimRight(strings.Join(cells, "\t"), "\t")
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// sanitizeCSVCell neutralizes spreadsheet formula injection (CSV/DDE) for
// cells starting (raw or after leading whitespace) with '=', '+', '-', '@',
// '\t', or '\r', while preserving strictly numeric signed literals like
// "-123.45" or "+42.5".
func sanitizeCSVCell(cell string) string {
	if cell == "" {
		return ""
	}
	if cell[0] == '\t' || cell[0] == '\r' {
		return "'" + cell
	}
	trimmed := strings.TrimLeft(cell, " \t\r\n")
	if trimmed == "" {
		return cell
	}
	switch trimmed[0] {
	case '=', '@':
		return "'" + cell
	case '+', '-':
		if isStrictSignedNumber(trimmed) {
			return cell
		}
		return "'" + cell
	}
	return cell
}

func isStrictSignedNumber(s string) bool {
	if len(s) < 2 || (s[0] != '+' && s[0] != '-') {
		return false
	}
	rest := strings.TrimRight(s[1:], " \t\r\n")
	if rest == "" {
		return false
	}
	digits, dots := 0, 0
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' {
			dots++
			if dots > 1 {
				return false
			}
		} else {
			return false
		}
	}
	return digits > 0
}

// ToCSV encodes the table's rows using RFC 4180 CSV formatting via the
// standard encoding/csv package, neutralizing spreadsheet formula injection.
func (t ConvertedTable) ToCSV() string {
	if len(t.Rows) == 0 {
		return ""
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	for _, row := range t.Rows {
		safe := make([]string, len(row))
		for i, cell := range row {
			safe[i] = sanitizeCSVCell(cell)
		}
		_ = w.Write(safe)
	}
	w.Flush()
	return buf.String()
}

// WriteCSVTables exports every non-empty detected table in the report to a
// separate CSV file inside dir, returning the written file paths in page order.
func (r *ScanConvertReport) WriteCSVTables(dir string) ([]string, error) {
	if r == nil {
		return nil, nil
	}
	if dir == "" {
		dir = "."
	}

	var paths []string
	madeDir := false
	for pIdx, pg := range r.Pages {
		pageNum := pg.Page + 1
		if pg.Page == 0 && pIdx > 0 {
			pageNum = pIdx + 1
		}
		tableSeq := 0
		for _, tb := range pg.TablesDetail {
			data := tb.ToCSV()
			if data == "" {
				continue
			}
			if !madeDir {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return paths, fmt.Errorf("gopdf: creating CSV output directory %s: %w", dir, err)
				}
				madeDir = true
			}
			tableSeq++
			name := fmt.Sprintf("page_%d_table_%d.csv", pageNum, tableSeq)
			fullPath := filepath.Join(dir, name)
			if err := os.WriteFile(fullPath, []byte(data), 0o644); err != nil {
				return paths, fmt.Errorf("gopdf: writing CSV table %s: %w", fullPath, err)
			}
			paths = append(paths, fullPath)
		}
	}
	return paths, nil
}

var (
	reHTTPURL   = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"]+`)
	reWWWURL    = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9@./-])(www\.[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+(?:[^\s<>"]*)?)`)
	reMailtoURL = regexp.MustCompile(`(?i)\bmailto:([A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,})`)
	reEmailAddr = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
)

// detectLinksInConvertedLine locates http(s) URLs, www. domains (normalized to
// https://www....), and email addresses (normalized to mailto:...) within line,
// stripping trailing sentence punctuation and computing exact top-left PDF
// bounding boxes from font advance widths.
func detectLinksInConvertedLine(line convLine, fontFor func(fontStyleKey) *Font, fontSize float64) []detectedLink {
	if fontSize <= 0 {
		fontSize = line.fontSizePt
	}
	if fontSize <= 0 {
		return nil
	}
	resolveFont := func(style fontStyleKey) *Font {
		if fontFor != nil {
			if f := fontFor(style); f != nil {
				return f
			}
		}
		return Helvetica
	}

	type textRun struct {
		start int
		end   int
		font  *Font
		text  string
		width float64
	}
	var runs []textRun
	var fullBuf strings.Builder

	if len(line.spans) > 0 {
		for si, sp := range line.spans {
			txt := sp.text
			if si > 0 {
				joined := joinSpanWords(line.spans[si-1].text, sp.text)
				if strings.HasPrefix(joined, line.spans[si-1].text+" ") {
					txt = " " + sp.text
				}
			}
			if txt == "" {
				continue
			}
			f := resolveFont(sp.style)
			start := fullBuf.Len()
			fullBuf.WriteString(txt)
			runs = append(runs, textRun{
				start: start,
				end:   fullBuf.Len(),
				font:  f,
				text:  txt,
				width: f.TextWidth(txt, fontSize),
			})
		}
	} else if len(line.words) > 0 {
		for wi, w := range line.words {
			txt := w.text
			if wi > 0 {
				joined := joinSpanWords(line.words[wi-1].text, w.text)
				if strings.HasPrefix(joined, line.words[wi-1].text+" ") {
					txt = " " + w.text
				}
			}
			if txt == "" {
				continue
			}
			f := resolveFont(w.style)
			start := fullBuf.Len()
			fullBuf.WriteString(txt)
			runs = append(runs, textRun{
				start: start,
				end:   fullBuf.Len(),
				font:  f,
				text:  txt,
				width: f.TextWidth(txt, fontSize),
			})
		}
	}

	fullText := fullBuf.String()
	if fullText == "" || len(runs) == 0 {
		return nil
	}

	type rawMatch struct {
		start int
		end   int
		url   string
	}
	var matches []rawMatch
	// claimed marks the bytes earlier matches took. A match's bytes are
	// looked at once per pass, and each pass's matches do not overlap one
	// another, so the checks cost the length of the line: scanning every
	// earlier match for each candidate cost the square of their number.
	claimed := make([]bool, len(fullText)+1)
	overlaps := func(s, e int) bool {
		for i := max(s, 0); i < e && i < len(claimed); i++ {
			if claimed[i] {
				return true
			}
		}
		return false
	}
	add := func(m rawMatch) {
		matches = append(matches, m)
		for i := max(m.start, 0); i < m.end && i < len(claimed); i++ {
			claimed[i] = true
		}
	}

	// 1. Explicit http:// and https:// URLs.
	for _, loc := range reHTTPURL.FindAllStringIndex(fullText, -1) {
		s, e := loc[0], loc[1]
		cleaned := trimTrailingLinkPunct(fullText[s:e])
		e = s + len(cleaned)
		if !hasValidHTTPURLHost(cleaned) {
			continue
		}
		add(rawMatch{start: s, end: e, url: normalizeURLScheme(cleaned)})
	}

	// 2. Explicit mailto: addresses.
	for _, loc := range reMailtoURL.FindAllStringSubmatchIndex(fullText, -1) {
		s, e := loc[0], loc[1]
		email := fullText[loc[2]:loc[3]]
		cleaned := trimTrailingLinkPunct(email)
		if !isValidEmailAddress(cleaned) {
			continue
		}
		e = loc[2] + len(cleaned)
		if overlaps(s, e) {
			continue
		}
		add(rawMatch{start: s, end: e, url: "mailto:" + cleaned})
	}

	// 3. Bare www.example.com/... URLs.
	for _, loc := range reWWWURL.FindAllStringSubmatchIndex(fullText, -1) {
		s, e := loc[2], loc[3]
		cleaned := trimTrailingLinkPunct(fullText[s:e])
		e = s + len(cleaned)
		if len(cleaned) <= 4 || overlaps(s, e) {
			continue
		}
		add(rawMatch{start: s, end: e, url: "https://" + cleaned})
	}

	// 4. Bare email addresses (name@domain.tld).
	for _, loc := range reEmailAddr.FindAllStringIndex(fullText, -1) {
		s, e := loc[0], loc[1]
		tok := fullText[s:e]
		// Trim accidental leading dots (e.g. ".user@example.com").
		for len(tok) > 0 && tok[0] == '.' {
			tok = tok[1:]
			s++
		}
		tok = trimTrailingLinkPunct(tok)
		e = s + len(tok)
		if !isValidEmailAddress(tok) || overlaps(s, e) {
			continue
		}
		add(rawMatch{start: s, end: e, url: "mailto:" + tok})
	}

	if len(matches) == 0 {
		return nil
	}

	sort.Slice(matches, func(i, j int) bool { return matches[i].start < matches[j].start })

	// before[i] is the width of the runs ahead of run i, so a position
	// is found by binary search: walking the runs from the start for each
	// match cost the number of runs times the number of matches.
	before := make([]float64, len(runs)+1)
	for i, run := range runs {
		before[i+1] = before[i] + run.width
	}
	advanceAt := func(bytePos int) float64 {
		// The first run that ends past bytePos holds it.
		i := sort.Search(len(runs), func(i int) bool { return runs[i].end > bytePos })
		if i == len(runs) {
			return before[len(runs)]
		}
		run := runs[i]
		if bytePos <= run.start {
			return before[i]
		}
		return before[i] + run.font.TextWidth(run.text[:bytePos-run.start], fontSize)
	}

	naturalW := advanceAt(len(fullText))
	scale := 1.0
	if scannedW := line.x1Pt - line.x0Pt; scannedW > 1 && naturalW > 1 {
		ratio := scannedW / naturalW * 100.0
		if math.Abs(ratio-100.0) > 3.0 {
			scale = math.Max(88.0, math.Min(112.0, ratio)) / 100.0
		}
	}

	var boxY, boxH float64
	if line.y1Pt > line.y0Pt {
		boxY = line.y0Pt
		boxH = line.y1Pt - line.y0Pt
	} else {
		boxY = line.baselinePt - fontSize*0.8
		boxH = fontSize
	}

	out := make([]detectedLink, 0, len(matches))
	for _, m := range matches {
		x0 := line.x0Pt + scale*advanceAt(m.start)
		x1 := line.x0Pt + scale*advanceAt(m.end)
		w := x1 - x0
		if w <= 0 {
			continue
		}
		out = append(out, detectedLink{
			X:         x0,
			Y:         boxY,
			W:         w,
			H:         boxH,
			URL:       m.url,
			start:     m.start,
			end:       m.end,
			text:      fullText[m.start:m.end],
			fromSpans: len(line.spans) > 0,
		})
	}
	return out
}

func trimTrailingLinkPunct(s string) string {
	// The parentheses are counted once: counting them again for each one
	// stripped cost the square of the URL's length.
	opens, closes := strings.Count(s, "("), strings.Count(s, ")")
	for len(s) > 0 {
		last := s[len(s)-1]
		switch last {
		case '.', ',', ';', ':', ']', '}', '\'', '"':
			s = s[:len(s)-1]
		case ')':
			// Keep balanced closing parentheses (e.g. Wikipedia URLs), strip
			// unmatched sentence-closing parens.
			if closes > opens {
				s = s[:len(s)-1]
				closes--
			} else {
				return s
			}
		default:
			return s
		}
	}
	return s
}

func hasValidHTTPURLHost(u string) bool {
	idx := strings.Index(u, "://")
	if idx < 0 {
		return false
	}
	rest := u[idx+3:]
	if rest == "" {
		return false
	}
	host := rest
	if slash := strings.IndexAny(host, "/?#"); slash >= 0 {
		host = host[:slash]
	}
	return len(host) > 0 && !strings.HasPrefix(host, ".") && !strings.HasSuffix(host, ".")
}

func normalizeURLScheme(u string) string {
	idx := strings.Index(u, "://")
	if idx < 0 {
		return u
	}
	return strings.ToLower(u[:idx]) + u[idx:]
}

func isValidEmailAddress(s string) bool {
	at := strings.IndexByte(s, '@')
	if at <= 0 || at >= len(s)-1 {
		return false
	}
	local := s[:at]
	domain := s[at+1:]
	if strings.HasPrefix(local, ".") || strings.HasSuffix(local, ".") {
		return false
	}
	if strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return false
	}
	return strings.Contains(domain, ".")
}

// buildPageStructElems constructs properly nested Tagged PDF structure elements
// for one page's paragraphs:
//   - Consecutive "LI" paragraphs are wrapped inside a parent "L" container.
//   - Consecutive "TH"/"TD" paragraphs are grouped by row Y inside
//     "Table" -> "TR" -> "TH"/"TD" containers.
//   - Running headers/footers (flagged in headerFooter or carrying role
//     "Header"/"Footer") are omitted from the structure tree and receive
//     paraMCID[i] = -1 so the caller emits them as /Artifact in the content
//     stream.
//   - Standalone "H1", "H2", "P", etc. are emitted cleanly as leaf StructElems.
//
// It returns the top-level docStructElem slice to append to doc.structElems,
// the per-paragraph MCID slice (length len(paras), -1 for Artifact/empty), and
// the next unused MCID for the page.
func buildPageStructElems(
	paras []convParagraph,
	page *Page,
	startMCID int,
	headerFooter map[int]string,
) (elems []docStructElem, paraMCID []int, nextMCID int) {
	paraMCID = make([]int, len(paras))
	for i := range paraMCID {
		paraMCID[i] = -1
	}
	mcid := startMCID

	isArtifact := func(idx int) bool {
		if len(paras[idx].lines) == 0 {
			return true
		}
		if headerFooter != nil && headerFooter[idx] != "" {
			return true
		}
		if paras[idx].role == "Header" || paras[idx].role == "Footer" {
			return true
		}
		return false
	}

	effectiveRole := func(p convParagraph) string {
		if p.role != "" {
			return p.role
		}
		if p.inTable {
			return "TD"
		}
		return "P"
	}

	for i := 0; i < len(paras); {
		if isArtifact(i) {
			i++
			continue
		}
		role := effectiveRole(paras[i])

		// 1. Group consecutive list items ("LI") under a parent "L" element.
		if role == "LI" {
			var listItems []docStructElem
			for i < len(paras) && !isArtifact(i) && effectiveRole(paras[i]) == "LI" {
				paraMCID[i] = mcid
				listItems = append(listItems, docStructElem{
					role:       "LI",
					page:       page,
					mcid:       mcid,
					actualText: paragraphPlainText(paras[i]),
				})
				mcid++
				i++
			}
			if len(listItems) > 0 {
				elems = append(elems, docStructElem{
					role:     "L",
					children: listItems,
				})
			}
			continue
		}

		// 2. Group consecutive table cells ("TH"/"TD") into Table -> TR -> TH/TD.
		if role == "TH" || role == "TD" {
			var cellIdxs []int
			for i < len(paras) && !isArtifact(i) {
				r := effectiveRole(paras[i])
				if r != "TH" && r != "TD" {
					break
				}
				cellIdxs = append(cellIdxs, i)
				i++
			}
			tables := buildTableStructElems(paras, cellIdxs, page, &mcid, paraMCID, effectiveRole)
			elems = append(elems, tables...)
			continue
		}

		// 3. Standalone block ("H1", "H2", "P", etc.).
		paraMCID[i] = mcid
		elems = append(elems, docStructElem{
			role:       role,
			page:       page,
			mcid:       mcid,
			actualText: paragraphPlainText(paras[i]),
		})
		mcid++
		i++
	}

	return elems, paraMCID, mcid
}

func buildTableStructElems(
	paras []convParagraph,
	cellIdxs []int,
	page *Page,
	mcid *int,
	paraMCID []int,
	effectiveRole func(convParagraph) string,
) []docStructElem {
	if len(cellIdxs) == 0 {
		return nil
	}

	type cellItem struct {
		paraIdx int
		role    string
		xPt     float64
		yPt     float64
		sizePt  float64
		text    string
	}
	type rowBucket struct {
		anchorY float64
		sizePt  float64
		cells   []cellItem
	}

	var rows []rowBucket
	for _, idx := range cellIdxs {
		p := paras[idx]
		_, _, yRef := paraVerticalRef(p)
		sz := p.fontSizePt
		if sz <= 0 {
			sz = 10.0
		}
		xPt := p.xPt
		if xPt == 0 && len(p.lines) > 0 {
			xPt = p.lines[0].x0Pt
		}
		item := cellItem{
			paraIdx: idx,
			role:    effectiveRole(p),
			xPt:     xPt,
			yPt:     yRef,
			sizePt:  sz,
			text:    paragraphPlainText(p),
		}

		placed := false
		for r := range rows {
			tol := math.Max(5.0, 0.70*math.Max(rows[r].sizePt, item.sizePt))
			if math.Abs(item.yPt-rows[r].anchorY) <= tol {
				rows[r].cells = append(rows[r].cells, item)
				placed = true
				break
			}
		}
		if !placed {
			rows = append(rows, rowBucket{
				anchorY: item.yPt,
				sizePt:  item.sizePt,
				cells:   []cellItem{item},
			})
		}
	}

	sort.SliceStable(rows, func(a, b int) bool {
		return rows[a].anchorY < rows[b].anchorY
	})

	// Split into multiple Table elements if an all-TH header row follows
	// pure-TD data rows (indicating two back-to-back tables with no intervening
	// paragraph).
	var tables []docStructElem
	var curTRs []docStructElem
	sawPureDataRow := false

	flushTable := func() {
		if len(curTRs) > 0 {
			tables = append(tables, docStructElem{
				role:     "Table",
				children: curTRs,
			})
			curTRs = nil
			sawPureDataRow = false
		}
	}

	for _, rb := range rows {
		sort.SliceStable(rb.cells, func(a, b int) bool {
			return rb.cells[a].xPt < rb.cells[b].xPt
		})

		allTH := true
		allTD := true
		for _, c := range rb.cells {
			if c.role != "TH" {
				allTH = false
			}
			if c.role != "TD" {
				allTD = false
			}
		}
		if sawPureDataRow && allTH {
			flushTable()
		}

		trChildren := make([]docStructElem, 0, len(rb.cells))
		for _, c := range rb.cells {
			m := *mcid
			*mcid++
			paraMCID[c.paraIdx] = m
			trChildren = append(trChildren, docStructElem{
				role:       c.role,
				page:       page,
				mcid:       m,
				actualText: c.text,
			})
		}
		curTRs = append(curTRs, docStructElem{
			role:     "TR",
			children: trChildren,
		})
		if allTD {
			sawPureDataRow = true
		}
	}
	flushTable()
	return tables
}

// applyTableSpansToStructElems propagates detected ColSpan / RowSpan metadata
// from a page's ConvertedTable.Spans onto the corresponding /Table -> /TR ->
// /TH|/TD docStructElems so Tagged PDF serialization emits ISO 32000-1
// /A << /O /Table /ColSpan N /RowSpan M >> attributes accurately.
// applyTableHeaderScopes gives every TH cell a /Scope: /Column in a
// table's first row, /Row elsewhere (a header in the first column). PDF/UA
// requires a header cell to say what it heads (gopdf's own structure check
// reports TABLE_TH_MISSING_SCOPE), and without it a screen reader cannot
// associate a data cell with its header.
func applyTableHeaderScopes(elems []docStructElem) {
	for ei := range elems {
		el := &elems[ei]
		if el.role == "Table" {
			row := 0
			for ri := range el.children {
				tr := &el.children[ri]
				if tr.role != "TR" {
					applyTableHeaderScopes(tr.children)
					continue
				}
				for ci := range tr.children {
					if tr.children[ci].role == "TH" && tr.children[ci].scope == "" {
						tr.children[ci].scope = "Row"
						if row == 0 {
							tr.children[ci].scope = "Column"
						}
					}
				}
				row++
			}
			continue
		}
		applyTableHeaderScopes(el.children)
	}
}

func applyTableSpansToStructElems(elems []docStructElem, tables []ConvertedTable) {
	if len(elems) == 0 || len(tables) == 0 {
		return
	}
	tIdx := 0
	for ei := range elems {
		if elems[ei].role != "Table" {
			continue
		}
		if tIdx >= len(tables) {
			break
		}
		spans := tables[tIdx].Spans
		tIdx++
		if len(spans) == 0 {
			continue
		}
		// Group non-trivial spans by row for fast lookup.
		byRow := make(map[int][]TableCellSpan)
		hasMerged := false
		for _, sp := range spans {
			if sp.ColSpan > 1 || sp.RowSpan > 1 {
				hasMerged = true
			}
			byRow[sp.Row] = append(byRow[sp.Row], sp)
		}
		if !hasMerged {
			continue
		}
		for ri := range elems[ei].children {
			tr := &elems[ei].children[ri]
			if tr.role != "TR" {
				continue
			}
			rowSpans := byRow[ri]
			if len(rowSpans) == 0 {
				continue
			}
			used := make([]bool, len(rowSpans))
			for ci := range tr.children {
				cell := &tr.children[ci]
				cellNorm := collapseExportSpaces(cell.actualText)
				matched := -1
				for si, sp := range rowSpans {
					if used[si] {
						continue
					}
					if strings.EqualFold(collapseExportSpaces(sp.Text), cellNorm) {
						matched = si
						break
					}
				}
				if matched < 0 && ci < len(rowSpans) && !used[ci] {
					matched = ci
				}
				if matched >= 0 {
					used[matched] = true
					if rowSpans[matched].ColSpan > 1 {
						cell.colSpan = rowSpans[matched].ColSpan
					}
					if rowSpans[matched].RowSpan > 1 {
						cell.rowSpan = rowSpans[matched].RowSpan
					}
				}
			}
		}
	}
}
