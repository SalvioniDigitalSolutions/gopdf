package gopdf

import (
	"fmt"
	"html"
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// LowConfidenceWord records a recognized OCR word whose confidence fell below
// the configured QA review threshold, along with its exact bounding rectangle
// in top-left PDF points.
type LowConfidenceWord struct {
	Text       string  `json:"text"`
	Confidence float64 `json:"confidence"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
}

// ---------------------------------------------------------------------------
// 4. OCR Hyphenation & Ligature Cleanup
// ---------------------------------------------------------------------------

var ocrLigatureReplacer = strings.NewReplacer(
	"\uFB00", "ff",
	"\uFB01", "fi",
	"\uFB02", "fl",
	"\uFB03", "ffi",
	"\uFB04", "ffl",
	"\uFB05", "st",
	"\uFB06", "st",
)

// normalizeOCRLigatures expands standard Unicode typographic ligature code
// points into their plain ASCII letter sequences.
func normalizeOCRLigatures(s string) string {
	if s == "" {
		return ""
	}
	return ocrLigatureReplacer.Replace(s)
}

// cleanOCRProseText normalizes Unicode typographic ligatures, strips soft
// hyphens (\u00AD), and rejoins wrapped line-break hyphens (e.g. "docu-\nment"
// -> "document") while preserving real inline compounds ("well-known",
// "end-to-end") and capitalized/numeric codes ("ISO-\n32000").
func cleanOCRProseText(s string) string {
	if s == "" {
		return ""
	}
	// 1. Expand typographic ligatures first so wrapped fragments containing
	// ligatures (e.g. "efﬁ-\nciency") de-hyphenate cleanly.
	s = normalizeOCRLigatures(s)

	// 2. Rejoin soft-hyphen line breaks cleanly and strip remaining soft hyphens.
	if strings.ContainsRune(s, '\u00AD') {
		s = strings.ReplaceAll(s, "\u00AD\r\n", "")
		s = strings.ReplaceAll(s, "\u00AD\n", "")
		s = strings.ReplaceAll(s, "\u00AD\r", "")
		s = strings.ReplaceAll(s, "\u00AD", "")
	}

	// 3. Rejoin wrapped line-break hyphens: <2+ lowercase letters>- followed by
	// a single newline (\n or \r\n) and <2+ lowercase letters>.
	if !strings.ContainsAny(s, "\n\r") {
		return s
	}

	var out strings.Builder
	out.Grow(len(s))

	i := 0
	n := len(s)
	for i < n {
		r, rSize := utf8.DecodeRuneInString(s[i:])
		if r == '-' || r == '\u2010' {
			// Check for optional horizontal spaces followed by a single line break.
			j := i + rSize
			for j < n && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			nlEnd := -1
			if j+1 < n && s[j] == '\r' && s[j+1] == '\n' {
				nlEnd = j + 2
			} else if j < n && s[j] == '\n' {
				nlEnd = j + 1
			}
			if nlEnd > 0 {
				// Skip optional horizontal indentation after the single newline,
				// but never cross a blank line (paragraph break).
				k := nlEnd
				for k < n && (s[k] == ' ' || s[k] == '\t') {
					k++
				}
				if k < n && s[k] != '\n' && s[k] != '\r' {
					if hasMinTrailingLower(out.String(), 2) && hasMinLeadingLower(s[k:], 2) {
						i = k
						continue
					}
				}
			}
		}
		out.WriteString(s[i : i+rSize])
		i += rSize
	}

	return out.String()
}

// joinWrappedLineTexts joins wrapped lines of a paragraph into clean prose,
// normalizing Unicode ligatures, stripping soft hyphens, and de-hyphenating
// line-end wrapped hyphens (<2+ lowercase letters>- + <2+ lowercase letters>).
func joinWrappedLineTexts(lines []string) string {
	if len(lines) == 0 {
		return ""
	}

	acc := ""
	for _, raw := range lines {
		part := normalizeOCRLigatures(strings.TrimSpace(raw))
		if part == "" {
			continue
		}
		// Clean internal wrapped line breaks within a single slice element,
		// preserving a trailing soft hyphen for the cross-element join check.
		trailingSoftHyphen := strings.HasSuffix(part, "\u00AD")
		part = cleanOCRProseText(part)
		if part == "" {
			continue
		}
		if acc == "" {
			acc = part
			if trailingSoftHyphen {
				acc += "\u00AD"
			}
			continue
		}

		if strings.HasSuffix(acc, "\u00AD") {
			acc = strings.TrimSuffix(acc, "\u00AD") + part
		} else if stripped, ok := stripWrappedTrailingHyphen(acc); ok && hasMinLeadingLower(part, 2) {
			acc = stripped + part
		} else {
			acc = joinSpanWords(acc, part)
		}
		if trailingSoftHyphen {
			acc += "\u00AD"
		}
	}
	return strings.TrimSuffix(acc, "\u00AD")
}

func stripWrappedTrailingHyphen(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	last, sz := utf8.DecodeLastRuneInString(s)
	if last != '-' && last != '\u2010' {
		return "", false
	}
	prefix := s[:len(s)-sz]
	if !hasMinTrailingLower(prefix, 2) {
		return "", false
	}
	return prefix, true
}

func hasMinTrailingLower(s string, minCount int) bool {
	cnt := 0
	for len(s) > 0 && cnt < minCount {
		r, sz := utf8.DecodeLastRuneInString(s)
		if !unicode.IsLower(r) {
			break
		}
		cnt++
		s = s[:len(s)-sz]
	}
	return cnt >= minCount
}

func hasMinLeadingLower(s string, minCount int) bool {
	cnt := 0
	for len(s) > 0 && cnt < minCount {
		r, sz := utf8.DecodeRuneInString(s)
		if !unicode.IsLower(r) {
			break
		}
		cnt++
		s = s[sz:]
	}
	return cnt >= minCount
}

// ---------------------------------------------------------------------------
// 5. Confidence QA & Low-Confidence Review Highlights
// ---------------------------------------------------------------------------

// collectLowConfidenceWords filters analyzed OCR words whose confidence is
// strictly positive and below threshold (default 0.65 when threshold <= 0),
// converts their pixel boxes to top-left PDF point rectangles, and sorts them
// top-to-bottom, left-to-right.
func collectLowConfidenceWords(words []analyzedWord, imgW, imgH int, pageW, pageH, threshold float64) []LowConfidenceWord {
	if len(words) == 0 || imgW <= 0 || imgH <= 0 || pageW <= 0 || pageH <= 0 {
		return nil
	}
	if threshold <= 0 {
		threshold = 0.65
	}
	scaleX := pageW / float64(imgW)
	scaleY := pageH / float64(imgH)

	var out []LowConfidenceWord
	for _, w := range words {
		conf := w.raw.Confidence
		if conf <= 0 || conf >= threshold {
			continue
		}
		x0, y0, x1, y1 := wordPixelBounds(w)
		if x1 < x0 || y1 < y0 {
			continue
		}
		x0 = max(0, min(imgW-1, x0))
		y0 = max(0, min(imgH-1, y0))
		x1 = max(x0, min(imgW-1, x1))
		y1 = max(y0, min(imgH-1, y1))

		txt := strings.TrimSpace(w.text)
		if txt == "" {
			txt = strings.TrimSpace(w.raw.Text)
		}
		out = append(out, LowConfidenceWord{
			Text:       txt,
			Confidence: conf,
			X:          float64(x0) * scaleX,
			Y:          float64(y0) * scaleY,
			W:          float64(x1-x0+1) * scaleX,
			H:          float64(y1-y0+1) * scaleY,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		if math.Abs(out[i].Y-out[j].Y) > 3.0 {
			return out[i].Y < out[j].Y
		}
		return out[i].X < out[j].X
	})
	return out
}

// emitLowConfidenceHighlights attaches translucent yellow PDF highlight
// annotations over every low-confidence word for human QA review.
func emitLowConfidenceHighlights(p *Page, words []LowConfidenceWord) {
	if p == nil || len(words) == 0 {
		return
	}
	opts := NoteOptions{
		Author: "scan2pdf",
		Color:  RGB(255, 240, 120),
	}
	for _, w := range words {
		if w.W <= 0 || w.H <= 0 {
			continue
		}
		note := fmt.Sprintf("Low OCR confidence (%.0f%%): %s", w.Confidence*100, w.Text)
		p.AddHighlight(w.X, w.Y, w.W, w.H, note, opts)
	}
}

// HTML renders the converted document across all pages as a clean, standalone
// semantic HTML5 document with headings, grouped lists, clickable links,
// merged multi-page tables (preserving ColSpan/RowSpan attributes), omitted
// running headers/footers, and cleaned OCR ligatures/hyphenation.
func (r *ScanConvertReport) HTML() string {
	if r == nil {
		return renderReportHTML(nil, nil)
	}
	var pageSpans map[int]map[int][]TableCellSpan
	for pIdx, pg := range r.Pages {
		for tIdx, tb := range pg.TablesDetail {
			if len(tb.Spans) == 0 {
				continue
			}
			if pageSpans == nil {
				pageSpans = make(map[int]map[int][]TableCellSpan)
			}
			if pageSpans[pIdx] == nil {
				pageSpans[pIdx] = make(map[int][]TableCellSpan)
			}
			pageSpans[pIdx][tIdx] = tb.Spans
		}
	}
	return renderReportHTML(r, pageSpans)
}

// ---------------------------------------------------------------------------
// 6. Semantic HTML5 Exporter
// ---------------------------------------------------------------------------

// renderReportHTML exports a ScanConvertReport as a standalone, valid HTML5
// document, automatically omitting running headers/footers, stitching
// cross-page paragraphs, merging multi-page tables, applying OCR ligature and
// hyphenation cleanup, turning detected URLs and emails into clickable links,
// and rendering ColSpan/RowSpan tables whenever pageTableSpans provides spans.
func renderReportHTML(r *ScanConvertReport, pageTableSpans map[int]map[int][]TableCellSpan) string {
	var body strings.Builder
	docTitle := "Document"

	if r != nil && len(r.Pages) > 0 {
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

		paraNext := make(map[blkRef]blkRef)
		paraConsumed := make(map[blkRef]bool)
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

		mergedByStart := make(map[tblRef]MergedTable)
		for _, mt := range mergedTables {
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

		inList := false
		closeList := func() {
			if inList {
				body.WriteString("</ul>\n")
				inList = false
			}
		}

		foundTitle := false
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

				var spans []TableCellSpan
				if pageTableSpans != nil && pageTableSpans[pIdx] != nil {
					spans = pageTableSpans[pIdx][tIdx]
				}

				mt, isMerged := mergedByStart[ref]
				var tblHTML string
				if len(spans) > 0 {
					var extraRows [][]string
					if isMerged {
						startRows := len(pg.TablesDetail[tIdx].Rows)
						if len(mt.Rows) > startRows {
							extraRows = mt.Rows[startRows:]
						}
					}
					tblHTML = formatHTMLTableFromSpans(spans, extraRows)
				} else if isMerged {
					tblHTML = formatHTMLTableFromRows(mt.Rows, mt.NumCols)
				} else {
					tblHTML = formatHTMLTableFromRows(pg.TablesDetail[tIdx].Rows, pg.TablesDetail[tIdx].NumCols)
				}

				if tblHTML != "" {
					closeList()
					body.WriteString(tblHTML)
				}
			}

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

			pageNum := pg.Page + 1
			if pageNum <= 0 {
				pageNum = pIdx + 1
			}
			fnByBlock := make(map[int]ConvertedFootnote, len(pg.Footnotes))
			for _, fn := range pg.Footnotes {
				if fn.BlockIndex >= 0 {
					fnByBlock[fn.BlockIndex] = fn
				}
			}
			linkedFigCapBlock := make(map[int]bool)
			for _, cp := range pg.Captions {
				if cp.Kind == "figure" && cp.TargetIndex >= 0 && cp.TargetIndex < len(pg.FiguresDetail) && len(pg.FiguresDetail[cp.TargetIndex].PNG) > 0 {
					linkedFigCapBlock[cp.BlockIndex] = true
				}
			}

			for bIdx, b := range pg.Blocks {
				if isHF(pIdx, bIdx, b) || linkedFigCapBlock[bIdx] {
					continue
				}
				ref := blkRef{pIdx, bIdx}
				if paraConsumed[ref] {
					continue
				}

				if len(pg.TablesDetail) > 0 && (b.InTable || b.Role == "TH" || b.Role == "TD") {
					if tIdx := matchTableForBlock(b); tIdx >= 0 {
						emitTable(tIdx)
					}
					continue
				}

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

				if strings.TrimSpace(b.Text) == "" {
					continue
				}

				// Follow any cross-page stitched paragraph chain and clean OCR text.
				chainParts := []string{b.Text}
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
						chainParts = append(chainParts, r.Pages[nxt.pageIdx].Blocks[nxt.blockIdx].Text)
					}
					cur = nxt
				}

				var txt string
				if len(chainParts) == 1 {
					txt = cleanOCRProseText(strings.TrimSpace(chainParts[0]))
				} else {
					txt = joinWrappedLineTexts(chainParts)
				}
				if txt == "" {
					continue
				}

				if b.Role == "LI" {
					itemTxt := stripBulletMarker(txt)
					if !inList {
						body.WriteString("<ul>\n")
						inList = true
					}
					body.WriteString("  <li>")
					body.WriteString(linkifyHTMLFootnoteMarkers(linkifyHTMLProse(itemTxt), pg.Footnotes, pageNum))
					body.WriteString("</li>\n")
					continue
				}

				closeList()
				switch b.Role {
				case "H1", "H2", "H3", "H4", "H5", "H6":
					if b.Role == "H1" && !foundTitle {
						docTitle = txt
						foundTitle = true
					}
					tag := strings.ToLower(b.Role)
					body.WriteByte('<')
					body.WriteString(tag)
					body.WriteByte('>')
					body.WriteString(linkifyHTMLFootnoteMarkers(linkifyHTMLProse(txt), pg.Footnotes, pageNum))
					body.WriteString("</")
					body.WriteString(tag)
					body.WriteString(">\n")
				case "Formula":
					latex := ""
					for _, fm := range pg.Formulas {
						if fm.LaTeX != "" && (strings.Contains(txt, fm.Text) || strings.Contains(fm.Text, txt)) {
							latex = fm.LaTeX
							break
						}
					}
					body.WriteString(`<div class="formula"`)
					if latex != "" {
						body.WriteString(` data-latex="`)
						body.WriteString(html.EscapeString(latex))
						body.WriteByte('"')
					}
					body.WriteByte('>')
					body.WriteString(html.EscapeString(txt))
					body.WriteString("</div>\n")
				case "Caption":
					body.WriteString(`<p class="caption"><em>`)
					body.WriteString(linkifyHTMLProse(txt))
					body.WriteString("</em></p>\n")
				case "Note":
					if fn, ok := fnByBlock[bIdx]; ok {
						body.WriteString(renderHTMLFootnoteAside(fn, pageNum, linkifyHTMLProse(txt)))
						body.WriteByte('\n')
					} else {
						body.WriteString(`<aside class="footnote">`)
						body.WriteString(linkifyHTMLProse(txt))
						body.WriteString("</aside>\n")
					}
				default:
					body.WriteString("<p>")
					body.WriteString(linkifyHTMLFootnoteMarkers(linkifyHTMLProse(txt), pg.Footnotes, pageNum))
					body.WriteString("</p>\n")
				}
			}

			for _, tIdx := range tblOrder {
				if !emittedTbl[tIdx] {
					emitTable(tIdx)
				}
			}

			for _, fig := range pg.FiguresDetail {
				if len(fig.PNG) == 0 {
					continue
				}
				closeList()
				body.WriteString(renderHTMLFigureElement(fig))
				body.WriteByte('\n')
			}

			if len(pg.Barcodes) > 0 {
				closeList()
				body.WriteString("<section class=\"barcodes\">\n<ul>\n")
				for _, bc := range pg.Barcodes {
					body.WriteString("  <li><strong>")
					body.WriteString(html.EscapeString(bc.Format))
					body.WriteString("</strong>: <code>")
					body.WriteString(html.EscapeString(bc.Value))
					body.WriteString("</code></li>\n")
				}
				body.WriteString("</ul>\n</section>\n")
			}
		}

		closeList()
	}

	var doc strings.Builder
	doc.WriteString("<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n")
	doc.WriteString("<meta charset=\"utf-8\">\n")
	doc.WriteString("<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n")
	doc.WriteString("<title>")
	doc.WriteString(html.EscapeString(docTitle))
	doc.WriteString("</title>\n")
	doc.WriteString("<style>\n")
	doc.WriteString("body { font-family: system-ui, -apple-system, sans-serif; line-height: 1.5; max-width: 52rem; margin: 2rem auto; padding: 0 1.25rem; color: #1a1a1a; }\n")
	doc.WriteString("table { border-collapse: collapse; margin: 1rem 0; width: 100%; }\n")
	doc.WriteString("th, td { border: 1px solid #d0d7de; padding: 0.45rem 0.65rem; text-align: left; vertical-align: top; }\n")
	doc.WriteString("th { background: #f6f8fa; font-weight: 600; }\n")
	doc.WriteString("ul { padding-left: 1.5rem; }\n")
	doc.WriteString(".formula { font-family: ui-monospace, SFMono-Regular, monospace; background: #f6f8fa; padding: 0.5rem 0.75rem; border-radius: 4px; margin: 0.75rem 0; }\n")
	doc.WriteString(".caption { color: #57606a; font-size: 0.92rem; }\n")
	doc.WriteString(".footnote { color: #57606a; font-size: 0.88rem; border-left: 2px solid #d0d7de; padding-left: 0.75rem; margin: 0.5rem 0; }\n")
	doc.WriteString(".fn-ref { text-decoration: none; color: #0969da; }\n")
	doc.WriteString("figure { margin: 1.25rem 0; text-align: center; }\n")
	doc.WriteString("figure img { max-width: 100%; height: auto; border: 1px solid #e5e7eb; }\n")
	doc.WriteString("figcaption { color: #57606a; font-size: 0.9rem; margin-top: 0.35rem; font-style: italic; }\n")
	doc.WriteString("</style>\n")
	doc.WriteString("</head>\n<body>\n")
	doc.WriteString(body.String())
	doc.WriteString("</body>\n</html>\n")
	return doc.String()
}

func formatHTMLTableFromSpans(spans []TableCellSpan, extraRows [][]string) string {
	if len(spans) == 0 {
		return ""
	}
	sorted := make([]TableCellSpan, len(spans))
	copy(sorted, spans)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Row != sorted[j].Row {
			return sorted[i].Row < sorted[j].Row
		}
		return sorted[i].Col < sorted[j].Col
	})

	maxRow := -1
	maxCols := 0
	byRow := make(map[int][]TableCellSpan)
	for _, s := range sorted {
		if s.Row < 0 || s.Col < 0 || s.Row > maxTableSpanCells || s.Col > maxTableSpanCells {
			continue
		}
		rs := max(1, s.RowSpan)
		cs := max(1, s.ColSpan)
		if rs > maxTableSpanCells || cs > maxTableSpanCells {
			continue
		}
		if endR := s.Row + rs - 1; endR > maxRow {
			maxRow = endR
		}
		if endC := s.Col + cs; endC > maxCols {
			maxCols = endC
		}
		byRow[s.Row] = append(byRow[s.Row], s)
	}
	nRows := maxRow + 1
	if nRows <= 0 || maxCols <= 0 || nRows > maxTableSpanCells || maxCols > maxTableSpanCells || nRows > maxTableSpanCells/maxCols {
		return ""
	}

	// Determine header rows (contiguous header block starting at row 0).
	headerEndRow := -1
	if row0 := byRow[0]; len(row0) > 0 {
		hasHdr := false
		for _, c := range row0 {
			if c.IsHeader {
				hasHdr = true
				break
			}
		}
		if hasHdr {
			headerEndRow = 0
			for r := 0; r <= headerEndRow; r++ {
				for _, c := range byRow[r] {
					if c.IsHeader {
						if endR := r + max(1, c.RowSpan) - 1; endR > headerEndRow {
							headerEndRow = endR
						}
					}
				}
			}
			for r := headerEndRow + 1; r <= maxRow; r++ {
				rowCells := byRow[r]
				if len(rowCells) == 0 {
					break
				}
				allHdr := true
				for _, c := range rowCells {
					if !c.IsHeader {
						allHdr = false
						break
					}
				}
				if allHdr {
					headerEndRow = r
				} else {
					break
				}
			}
		}
	}

	var b strings.Builder
	b.WriteString("<table>\n")

	writeSpanRow := func(r int, defaultTag string) {
		b.WriteString("  <tr>")
		for _, c := range byRow[r] {
			tag := defaultTag
			if c.IsHeader {
				tag = "th"
			}
			b.WriteByte('<')
			b.WriteString(tag)
			if c.ColSpan > 1 {
				fmt.Fprintf(&b, ` colspan="%d"`, c.ColSpan)
			}
			if c.RowSpan > 1 {
				fmt.Fprintf(&b, ` rowspan="%d"`, c.RowSpan)
			}
			b.WriteByte('>')
			b.WriteString(linkifyHTMLProse(cleanOCRProseText(strings.TrimSpace(c.Text))))
			b.WriteString("</")
			b.WriteString(tag)
			b.WriteByte('>')
		}
		b.WriteString("</tr>\n")
	}

	if headerEndRow >= 0 {
		b.WriteString("<thead>\n")
		for r := 0; r <= headerEndRow; r++ {
			writeSpanRow(r, "th")
		}
		b.WriteString("</thead>\n")
	}

	bodyStart := headerEndRow + 1
	if bodyStart <= maxRow || len(extraRows) > 0 {
		b.WriteString("<tbody>\n")
		for r := bodyStart; r <= maxRow; r++ {
			writeSpanRow(r, "td")
		}
		for _, row := range extraRows {
			cols := max(maxCols, len(row))
			b.WriteString("  <tr>")
			for c := 0; c < cols; c++ {
				cell := ""
				if c < len(row) {
					cell = cleanOCRProseText(strings.TrimSpace(row[c]))
				}
				b.WriteString("<td>")
				b.WriteString(linkifyHTMLProse(cell))
				b.WriteString("</td>")
			}
			b.WriteString("</tr>\n")
		}
		b.WriteString("</tbody>\n")
	}

	b.WriteString("</table>\n")
	return b.String()
}

func formatHTMLTableFromRows(rows [][]string, numCols int) string {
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
	b.WriteString("<table>\n<thead>\n  <tr>")
	for c := 0; c < cols; c++ {
		cell := ""
		if c < len(rows[0]) {
			cell = cleanOCRProseText(strings.TrimSpace(rows[0][c]))
		}
		b.WriteString("<th>")
		b.WriteString(linkifyHTMLProse(cell))
		b.WriteString("</th>")
	}
	b.WriteString("</tr>\n</thead>\n")

	if len(rows) > 1 {
		b.WriteString("<tbody>\n")
		for _, row := range rows[1:] {
			b.WriteString("  <tr>")
			for c := 0; c < cols; c++ {
				cell := ""
				if c < len(row) {
					cell = cleanOCRProseText(strings.TrimSpace(row[c]))
				}
				b.WriteString("<td>")
				b.WriteString(linkifyHTMLProse(cell))
				b.WriteString("</td>")
			}
			b.WriteString("</tr>\n")
		}
		b.WriteString("</tbody>\n")
	}

	b.WriteString("</table>\n")
	return b.String()
}

// linkifyHTMLProse escapes plain text for safe HTML5 output while turning
// http(s) URLs, www. domains, mailto: URIs, and email addresses into clickable
// <a href="..."> elements.
func linkifyHTMLProse(s string) string {
	if s == "" {
		return ""
	}

	type linkSpan struct {
		start int
		end   int
		href  string
	}
	var matches []linkSpan
	overlaps := func(start, end int) bool {
		for _, m := range matches {
			if start < m.end && end > m.start {
				return true
			}
		}
		return false
	}

	for _, loc := range reHTTPURL.FindAllStringIndex(s, -1) {
		st, en := loc[0], loc[1]
		cleaned := trimTrailingLinkPunct(s[st:en])
		en = st + len(cleaned)
		if !hasValidHTTPURLHost(cleaned) {
			continue
		}
		matches = append(matches, linkSpan{start: st, end: en, href: normalizeURLScheme(cleaned)})
	}

	for _, loc := range reMailtoURL.FindAllStringSubmatchIndex(s, -1) {
		st := loc[0]
		email := trimTrailingLinkPunct(s[loc[2]:loc[3]])
		if !isValidEmailAddress(email) {
			continue
		}
		en := loc[2] + len(email)
		if overlaps(st, en) {
			continue
		}
		matches = append(matches, linkSpan{start: st, end: en, href: "mailto:" + email})
	}

	for _, loc := range reWWWURL.FindAllStringSubmatchIndex(s, -1) {
		st, en := loc[2], loc[3]
		cleaned := trimTrailingLinkPunct(s[st:en])
		en = st + len(cleaned)
		if len(cleaned) <= 4 || overlaps(st, en) {
			continue
		}
		matches = append(matches, linkSpan{start: st, end: en, href: "https://" + cleaned})
	}

	for _, loc := range reEmailAddr.FindAllStringIndex(s, -1) {
		st, en := loc[0], loc[1]
		tok := s[st:en]
		for len(tok) > 0 && tok[0] == '.' {
			tok = tok[1:]
			st++
		}
		tok = trimTrailingLinkPunct(tok)
		en = st + len(tok)
		if !isValidEmailAddress(tok) || overlaps(st, en) {
			continue
		}
		matches = append(matches, linkSpan{start: st, end: en, href: "mailto:" + tok})
	}

	if len(matches) == 0 {
		return html.EscapeString(s)
	}

	sort.Slice(matches, func(i, j int) bool { return matches[i].start < matches[j].start })

	var b strings.Builder
	b.Grow(len(s) + len(matches)*32)
	cursor := 0
	for _, m := range matches {
		if m.start < cursor {
			continue
		}
		if m.start > cursor {
			b.WriteString(html.EscapeString(s[cursor:m.start]))
		}
		b.WriteString(`<a href="`)
		b.WriteString(html.EscapeString(m.href))
		b.WriteString(`">`)
		b.WriteString(html.EscapeString(s[m.start:m.end]))
		b.WriteString(`</a>`)
		cursor = m.end
	}
	if cursor < len(s) {
		b.WriteString(html.EscapeString(s[cursor:]))
	}
	return b.String()
}
