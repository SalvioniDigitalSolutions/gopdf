package gopdf

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/crc32"
	"image/png"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ===========================================================================
// Archival OCR Exports (hOCR 1.2, ALTO XML v4) & Pure-Go EPUB 3 Exporter
// ===========================================================================

// ConvertedWord represents a recognized OCR word on a converted page with its
// bounding box in top-left page coordinates and recognition confidence (0..1).
type ConvertedWord struct {
	Text       string  `json:"text"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	Confidence float64 `json:"confidence"`
}

type archivalBBox struct {
	x0, y0, x1, y1 float64
}

func (b archivalBBox) width() float64 {
	if b.x1 > b.x0 {
		return b.x1 - b.x0
	}
	return 0
}

func (b archivalBBox) height() float64 {
	if b.y1 > b.y0 {
		return b.y1 - b.y0
	}
	return 0
}

func (b archivalBBox) union(o archivalBBox) archivalBBox {
	return archivalBBox{
		x0: math.Min(b.x0, o.x0),
		y0: math.Min(b.y0, o.y0),
		x1: math.Max(b.x1, o.x1),
		y1: math.Max(b.y1, o.y1),
	}
}

type archivalLine struct {
	bbox  archivalBBox
	words []ConvertedWord
}

type archivalBlock struct {
	bbox  archivalBBox
	lines []archivalLine
}

type archivalPage struct {
	pageNum int // 1-based physical page number
	ppageno int // 0-based hOCR ppageno
	lang    string
	width   float64
	height  float64
	blocks  []archivalBlock
}

func archivalPageLang(script string) string {
	s := strings.ToLower(strings.TrimSpace(script))
	switch s {
	case "", "latin":
		return "en"
	case "arabic":
		return "ar"
	case "hebrew":
		return "he"
	case "cyrillic":
		return "ru"
	case "greek":
		return "el"
	case "han", "cjk", "chinese":
		return "zh"
	case "japanese", "hiragana", "katakana":
		return "ja"
	case "korean", "hangul":
		return "ko"
	case "devanagari", "hindi":
		return "hi"
	default:
		if len(s) == 2 && s[0] >= 'a' && s[0] <= 'z' && s[1] >= 'a' && s[1] <= 'z' {
			return s
		}
		return "en"
	}
}

func normalizeArchivalConfidence(c float64) float64 {
	if math.IsNaN(c) || math.IsInf(c, 0) || c < 0 {
		return 0
	}
	if c > 1.0 && c <= 100.0 {
		c /= 100.0
	}
	if c > 1.0 {
		return 1.0
	}
	return c
}

func wordBBox(w ConvertedWord) archivalBBox {
	x0 := math.Max(0, w.X)
	y0 := math.Max(0, w.Y)
	bw := math.Max(0, w.W)
	bh := math.Max(0, w.H)
	return archivalBBox{x0: x0, y0: y0, x1: x0 + bw, y1: y0 + bh}
}

func computeArchivalPageDims(pg PageConvertReport, words []ConvertedWord) (float64, float64) {
	maxX, maxY := 0.0, 0.0
	expand := func(x, y, w, h float64) {
		if r := x + math.Max(0, w); r > maxX {
			maxX = r
		}
		if b := y + math.Max(0, h); b > maxY {
			maxY = b
		}
	}
	for _, b := range pg.Blocks {
		expand(b.X, b.Y, b.W, b.H)
	}
	for _, w := range words {
		expand(w.X, w.Y, w.W, w.H)
	}
	for _, tb := range pg.TablesDetail {
		expand(tb.X, tb.Y, tb.W, tb.H)
	}
	for _, fig := range pg.FiguresDetail {
		expand(fig.X, fig.Y, fig.W, fig.H)
	}

	pageW := 612.0
	pageH := 792.0
	if maxX > pageW {
		pageW = math.Ceil(maxX + 18.0)
	}
	if maxY > pageH {
		pageH = math.Ceil(maxY + 18.0)
	}
	return pageW, pageH
}

func lookupSynthesizedWordConf(text string, x, y, w, h float64, lowWords []LowConfidenceWord) float64 {
	if len(lowWords) == 0 {
		return 0.95
	}
	cx := x + w*0.5
	cy := y + h*0.5
	trimmed := strings.TrimSpace(sanitizeXMLText(text))
	bestDist := math.Inf(1)
	bestConf := -1.0
	for _, lw := range lowWords {
		if !strings.EqualFold(strings.TrimSpace(sanitizeXMLText(lw.Text)), trimmed) {
			continue
		}
		if lw.W <= 0 && lw.H <= 0 {
			if bestConf < 0 {
				bestConf = lw.Confidence
			}
			continue
		}
		if x+w >= lw.X-16 && x <= lw.X+lw.W+16 && y+h >= lw.Y-12 && y <= lw.Y+lw.H+12 {
			lcx := lw.X + lw.W*0.5
			lcy := lw.Y + lw.H*0.5
			d := math.Hypot(cx-lcx, cy-lcy)
			if d < bestDist {
				bestDist = d
				bestConf = lw.Confidence
			}
		}
	}
	if bestConf >= 0 {
		return normalizeArchivalConfidence(bestConf)
	}
	return 0.95
}

func synthesizeBlockLines(b ConvertedBlock, lowWords []LowConfidenceWord) []archivalLine {
	raw := strings.ReplaceAll(strings.TrimSpace(sanitizeXMLText(b.Text)), "\r\n", "\n")
	if raw == "" {
		return nil
	}

	rawLines := strings.Split(raw, "\n")
	var textLines []string
	for _, rl := range rawLines {
		if trimmed := strings.TrimSpace(rl); trimmed != "" {
			textLines = append(textLines, trimmed)
		}
	}
	if len(textLines) == 0 {
		return nil
	}

	// If text is single-line but b.Lines indicates wrapped lines, distribute words
	// evenly across b.Lines when enough words exist.
	if len(textLines) == 1 && b.Lines > 1 {
		toks := strings.Fields(textLines[0])
		if len(toks) >= b.Lines {
			perLine := (len(toks) + b.Lines - 1) / b.Lines
			textLines = textLines[:0]
			for i := 0; i < len(toks); i += perLine {
				end := i + perLine
				if end > len(toks) {
					end = len(toks)
				}
				textLines = append(textLines, strings.Join(toks[i:end], " "))
			}
		}
	}

	nLines := len(textLines)
	fontSize := b.FontSize
	if fontSize <= 0 {
		fontSize = 11.0
	}
	lineH := b.LineHeight
	if b.H > 0 {
		lineH = b.H / float64(nLines)
	} else if lineH <= 0 {
		lineH = fontSize * 1.25
	}
	if lineH < 1.0 {
		lineH = 12.0
	}

	baseX := math.Max(0, b.X)
	baseY := math.Max(0, b.Y)

	lines := make([]archivalLine, 0, nLines)
	for li, lt := range textLines {
		toks := strings.Fields(lt)
		if len(toks) == 0 {
			continue
		}
		totalUnits := 0
		runeCounts := make([]int, len(toks))
		for ti, tok := range toks {
			rc := utf8.RuneCountInString(tok)
			if rc < 1 {
				rc = 1
			}
			runeCounts[ti] = rc
			totalUnits += rc
		}
		if len(toks) > 1 {
			totalUnits += len(toks) - 1 // inter-word spaces
		}
		if totalUnits < 1 {
			totalUnits = 1
		}

		lineW := b.W
		if lineW <= 0 {
			lineW = float64(totalUnits) * fontSize * 0.55
		}
		unitW := lineW / float64(totalUnits)
		ly := baseY + float64(li)*lineH

		words := make([]ConvertedWord, 0, len(toks))
		cursorUnits := 0
		var lineBB archivalBBox
		for ti, tok := range toks {
			wx := baseX + float64(cursorUnits)*unitW
			ww := float64(runeCounts[ti]) * unitW
			if ww < 1.0 {
				ww = 1.0
			}
			cw := ConvertedWord{
				Text:       tok,
				X:          wx,
				Y:          ly,
				W:          ww,
				H:          lineH,
				Confidence: lookupSynthesizedWordConf(tok, wx, ly, ww, lineH, lowWords),
			}
			words = append(words, cw)
			wbb := wordBBox(cw)
			if ti == 0 {
				lineBB = wbb
			} else {
				lineBB = lineBB.union(wbb)
			}
			cursorUnits += runeCounts[ti] + 1
		}
		lines = append(lines, archivalLine{bbox: lineBB, words: words})
	}
	return lines
}

func clusterWordsIntoLines(words []ConvertedWord) []archivalLine {
	if len(words) == 0 {
		return nil
	}
	sorted := make([]ConvertedWord, 0, len(words))
	for _, w := range words {
		t := strings.TrimSpace(w.Text)
		if t == "" {
			continue
		}
		w.Text = t
		if w.X < 0 {
			w.X = 0
		}
		if w.Y < 0 {
			w.Y = 0
		}
		if w.W < 0 {
			w.W = 0
		}
		if w.H < 0 {
			w.H = 0
		}
		w.Confidence = normalizeArchivalConfidence(w.Confidence)
		sorted = append(sorted, w)
	}
	if len(sorted) == 0 {
		return nil
	}

	sort.SliceStable(sorted, func(i, j int) bool {
		yi := sorted[i].Y + sorted[i].H*0.5
		yj := sorted[j].Y + sorted[j].H*0.5
		if math.Abs(yi-yj) > 2.0 {
			return yi < yj
		}
		return sorted[i].X < sorted[j].X
	})

	type lineAcc struct {
		yCenter float64
		avgH    float64
		words   []ConvertedWord
	}
	var groups []lineAcc

	for _, w := range sorted {
		wy := w.Y + w.H*0.5
		wh := w.H
		if wh <= 0 {
			wh = 10.0
		}
		placed := false
		for gi := range groups {
			g := &groups[gi]
			tol := math.Max(3.5, 0.55*math.Min(g.avgH, wh))
			if math.Abs(wy-g.yCenter) <= tol {
				n := float64(len(g.words))
				g.yCenter = (g.yCenter*n + wy) / (n + 1)
				g.avgH = (g.avgH*n + wh) / (n + 1)
				g.words = append(g.words, w)
				placed = true
				break
			}
		}
		if !placed {
			groups = append(groups, lineAcc{
				yCenter: wy,
				avgH:    wh,
				words:   []ConvertedWord{w},
			})
		}
	}

	sort.SliceStable(groups, func(i, j int) bool {
		return groups[i].yCenter < groups[j].yCenter
	})

	lines := make([]archivalLine, 0, len(groups))
	for _, g := range groups {
		sort.SliceStable(g.words, func(i, j int) bool {
			return g.words[i].X < g.words[j].X
		})
		bb := wordBBox(g.words[0])
		for _, w := range g.words[1:] {
			bb = bb.union(wordBBox(w))
		}
		lines = append(lines, archivalLine{bbox: bb, words: g.words})
	}
	return lines
}

func groupLinesIntoBlocks(lines []archivalLine) []archivalBlock {
	if len(lines) == 0 {
		return nil
	}
	var blocks []archivalBlock
	cur := archivalBlock{
		bbox:  lines[0].bbox,
		lines: []archivalLine{lines[0]},
	}
	for _, ln := range lines[1:] {
		prev := cur.lines[len(cur.lines)-1]
		prevH := math.Max(8.0, prev.bbox.height())
		curH := math.Max(8.0, ln.bbox.height())
		gap := ln.bbox.y0 - prev.bbox.y1
		if gap > math.Max(prevH, curH)*1.6 {
			blocks = append(blocks, cur)
			cur = archivalBlock{
				bbox:  ln.bbox,
				lines: []archivalLine{ln},
			}
		} else {
			cur.lines = append(cur.lines, ln)
			cur.bbox = cur.bbox.union(ln.bbox)
		}
	}
	blocks = append(blocks, cur)
	return blocks
}

func buildArchivalPage(pg PageConvertReport, pIdx int, words []ConvertedWord) archivalPage {
	pageW, pageH := computeArchivalPageDims(pg, words)
	ap := archivalPage{
		pageNum: officeDisplayPageNum(pg, pIdx),
		ppageno: officeReportPageIndex(pg, pIdx),
		lang:    archivalPageLang(pg.DetectedScript),
		width:   pageW,
		height:  pageH,
	}

	if len(words) > 0 {
		if len(pg.Blocks) > 0 {
			byBlock := make([][]ConvertedWord, len(pg.Blocks))
			var unassigned []ConvertedWord
			for _, w := range words {
				if strings.TrimSpace(w.Text) == "" {
					continue
				}
				cx := w.X + w.W*0.5
				cy := w.Y + w.H*0.5
				bestIdx := -1
				bestArea := -1.0
				for bi, b := range pg.Blocks {
					if b.W <= 0 && b.H <= 0 {
						continue
					}
					if cx >= b.X-4 && cx <= b.X+b.W+4 && cy >= b.Y-4 && cy <= b.Y+b.H+4 {
						// Compute overlap area with block.
						ox0 := math.Max(w.X, b.X)
						oy0 := math.Max(w.Y, b.Y)
						ox1 := math.Min(w.X+w.W, b.X+b.W)
						oy1 := math.Min(w.Y+w.H, b.Y+b.H)
						area := math.Max(0, ox1-ox0) * math.Max(0, oy1-oy0)
						if area > bestArea {
							bestArea = area
							bestIdx = bi
						}
					}
				}
				if bestIdx >= 0 {
					byBlock[bestIdx] = append(byBlock[bestIdx], w)
				} else {
					unassigned = append(unassigned, w)
				}
			}

			for bi := range pg.Blocks {
				if len(byBlock[bi]) == 0 {
					continue
				}
				lines := clusterWordsIntoLines(byBlock[bi])
				if len(lines) == 0 {
					continue
				}
				bb := lines[0].bbox
				for _, ln := range lines[1:] {
					bb = bb.union(ln.bbox)
				}
				ap.blocks = append(ap.blocks, archivalBlock{bbox: bb, lines: lines})
			}
			if len(unassigned) > 0 {
				lines := clusterWordsIntoLines(unassigned)
				ap.blocks = append(ap.blocks, groupLinesIntoBlocks(lines)...)
			}
		} else {
			lines := clusterWordsIntoLines(words)
			ap.blocks = groupLinesIntoBlocks(lines)
		}
		return ap
	}

	// Synthesize words cleanly from pg.Blocks when word-level data is absent.
	for _, b := range pg.Blocks {
		lines := synthesizeBlockLines(b, pg.LowConfidenceWords)
		if len(lines) == 0 {
			continue
		}
		bb := lines[0].bbox
		for _, ln := range lines[1:] {
			bb = bb.union(ln.bbox)
		}
		if b.W > 0 && b.H > 0 {
			bb = bb.union(archivalBBox{
				x0: math.Max(0, b.X),
				y0: math.Max(0, b.Y),
				x1: math.Max(0, b.X) + b.W,
				y1: math.Max(0, b.Y) + b.H,
			})
		}
		ap.blocks = append(ap.blocks, archivalBlock{bbox: bb, lines: lines})
	}

	// Fallback for table-only pages with no Blocks populated.
	if len(ap.blocks) == 0 && len(pg.TablesDetail) > 0 {
		for _, tb := range pg.TablesDetail {
			nRows := len(tb.Rows)
			if nRows == 0 {
				continue
			}
			rowH := 14.0
			if tb.H > 0 {
				rowH = tb.H / float64(nRows)
			}
			for ri, row := range tb.Rows {
				lineTxt := strings.TrimSpace(strings.Join(row, " "))
				if lineTxt == "" {
					continue
				}
				synBlk := ConvertedBlock{
					Role: "P",
					Text: lineTxt,
					X:    tb.X,
					Y:    tb.Y + float64(ri)*rowH,
					W:    tb.W,
					H:    rowH,
				}
				lines := synthesizeBlockLines(synBlk, pg.LowConfidenceWords)
				if len(lines) == 0 {
					continue
				}
				ap.blocks = append(ap.blocks, archivalBlock{bbox: lines[0].bbox, lines: lines})
			}
		}
	}

	return ap
}

func hocrBBoxString(bb archivalBBox) string {
	x0 := int(math.Round(bb.x0))
	y0 := int(math.Round(bb.y0))
	x1 := int(math.Round(bb.x1))
	y1 := int(math.Round(bb.y1))
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 < x0 {
		x1 = x0
	}
	if y1 < y0 {
		y1 = y0
	}
	return fmt.Sprintf("bbox %d %d %d %d", x0, y0, x1, y1)
}

func formatALTONum(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return "0"
	}
	rounded := math.Round(v*100) / 100
	if rounded == math.Trunc(rounded) {
		return strconv.Itoa(int(rounded))
	}
	s := strconv.FormatFloat(rounded, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	return s
}

// ---------------------------------------------------------------------------
// 1. hOCR 1.2 XHTML Exporter
// ---------------------------------------------------------------------------

// HOCR renders the converted document across all pages as valid hOCR 1.2 XHTML
// with ocr_page, ocr_carea, ocr_par, ocr_line, and ocrx_word bounding boxes
// and x_wconf confidence scores.
func collectReportPageWords(r *ScanConvertReport) [][]ConvertedWord {
	if r == nil || len(r.Pages) == 0 {
		return nil
	}
	hasAny := false
	for _, pg := range r.Pages {
		if len(pg.Words) > 0 {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return nil
	}
	out := make([][]ConvertedWord, len(r.Pages))
	for i, pg := range r.Pages {
		out[i] = pg.Words
	}
	return out
}

func (r *ScanConvertReport) HOCR() string {
	return renderHOCR(r, collectReportPageWords(r))
}

// renderHOCR renders r as valid hOCR 1.2 XHTML, using exact word-level boxes
// from pageWords[pageIdx] when supplied and synthesizing word boxes cleanly
// from Blocks when word-level data is absent.
func renderHOCR(r *ScanConvertReport, pageWords [][]ConvertedWord) string {
	docLang := "en"
	docTitle := "Document"
	if r != nil && len(r.Pages) > 0 {
		docLang = archivalPageLang(r.Pages[0].DetectedScript)
		for _, pg := range r.Pages {
			for _, b := range pg.Blocks {
				if b.Role == "H1" && strings.TrimSpace(b.Text) != "" {
					docTitle = cleanOCRProseText(strings.TrimSpace(b.Text))
					goto gotTitle
				}
			}
		}
	}
gotTitle:

	var b strings.Builder
	b.Grow(2048)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Transitional//EN" "http://www.w3.org/TR/xhtml1/DTD/xhtml1-transitional.dtd">` + "\n")
	b.WriteString(`<html xmlns="http://www.w3.org/1999/xhtml" xml:lang="`)
	writeXMLEscaped(&b, docLang)
	b.WriteString(`" lang="`)
	writeXMLEscaped(&b, docLang)
	b.WriteString(`">` + "\n<head>\n  <title>")
	writeXMLEscaped(&b, docTitle)
	b.WriteString("</title>\n")
	b.WriteString(`  <meta http-equiv="Content-Type" content="text/html; charset=utf-8" />` + "\n")
	b.WriteString(`  <meta name="ocr-system" content="gopdf" />` + "\n")
	b.WriteString(`  <meta name="ocr-capabilities" content="ocr_page ocr_carea ocr_par ocr_line ocrx_word" />` + "\n")
	b.WriteString("</head>\n<body>\n")

	if r != nil {
		for pIdx, pg := range r.Pages {
			var words []ConvertedWord
			if pIdx < len(pageWords) {
				words = pageWords[pIdx]
			}
			ap := buildArchivalPage(pg, pIdx, words)
			pw := int(math.Round(ap.width))
			ph := int(math.Round(ap.height))
			fmt.Fprintf(&b, `  <div class="ocr_page" id="page_%d" title="bbox 0 0 %d %d; ppageno %d">`+"\n",
				ap.pageNum, pw, ph, ap.ppageno)

			lineSeq := 0
			wordSeq := 0
			for bIdx, blk := range ap.blocks {
				blkBB := hocrBBoxString(blk.bbox)
				fmt.Fprintf(&b, `    <div class="ocr_carea" id="block_%d_%d" title="%s">`+"\n",
					ap.pageNum, bIdx+1, blkBB)
				fmt.Fprintf(&b, `      <p class="ocr_par" id="par_%d_%d" lang="%s" title="%s">`+"\n",
					ap.pageNum, bIdx+1, xmlEscapedString(ap.lang), blkBB)
				for _, ln := range blk.lines {
					lineSeq++
					fmt.Fprintf(&b, `        <span class="ocr_line" id="line_%d_%d" title="%s">`,
						ap.pageNum, lineSeq, hocrBBoxString(ln.bbox))
					for wi, w := range ln.words {
						wordSeq++
						if wi > 0 {
							b.WriteByte(' ')
						}
						wconf := int(math.Round(normalizeArchivalConfidence(w.Confidence) * 100.0))
						if wconf < 0 {
							wconf = 0
						} else if wconf > 100 {
							wconf = 100
						}
						fmt.Fprintf(&b, `<span class="ocrx_word" id="word_%d_%d" title="%s; x_wconf %d">`,
							ap.pageNum, wordSeq, hocrBBoxString(wordBBox(w)), wconf)
						writeXMLEscaped(&b, w.Text)
						b.WriteString(`</span>`)
					}
					b.WriteString("</span>\n")
				}
				b.WriteString("      </p>\n")
				b.WriteString("    </div>\n")
			}

			b.WriteString("  </div>\n")
		}
	}

	b.WriteString("</body>\n</html>\n")
	return b.String()
}

// ---------------------------------------------------------------------------
// 2. ALTO XML v4 Exporter
// ---------------------------------------------------------------------------

// ALTO renders the converted document across all pages as valid ALTO XML v4
// (http://www.loc.gov/standards/alto/ns-v4#) with Layout, Page, PrintSpace,
// TextBlock, TextLine, and String elements carrying HPOS, VPOS, WIDTH, HEIGHT,
// and WC confidence attributes.
func (r *ScanConvertReport) ALTO() string {
	return renderALTO(r, collectReportPageWords(r))
}

// renderALTO renders r as valid ALTO XML v4, using exact word-level boxes from
// pageWords[pageIdx] when supplied and synthesizing word boxes cleanly from
// Blocks when word-level data is absent.
func renderALTO(r *ScanConvertReport, pageWords [][]ConvertedWord) string {
	var b strings.Builder
	b.Grow(2048)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<alto xmlns="http://www.loc.gov/standards/alto/ns-v4#" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:schemaLocation="http://www.loc.gov/standards/alto/ns-v4# http://www.loc.gov/standards/alto/v4/alto-4-2.xsd">` + "\n")
	b.WriteString("  <Description>\n")
	b.WriteString("    <MeasurementUnit>pixel</MeasurementUnit>\n")
	b.WriteString("    <OCRProcessing ID=\"OCR_0\">\n")
	b.WriteString("      <ocrProcessingStep>\n")
	b.WriteString("        <processingSoftware>\n")
	b.WriteString("          <softwareCreator>gopdf</softwareCreator>\n")
	b.WriteString("          <softwareName>gopdf</softwareName>\n")
	b.WriteString("        </processingSoftware>\n")
	b.WriteString("      </ocrProcessingStep>\n")
	b.WriteString("    </OCRProcessing>\n")
	b.WriteString("  </Description>\n")
	b.WriteString("  <Layout>\n")

	if r != nil {
		for pIdx, pg := range r.Pages {
			var words []ConvertedWord
			if pIdx < len(pageWords) {
				words = pageWords[pIdx]
			}
			ap := buildArchivalPage(pg, pIdx, words)
			pwStr := formatALTONum(ap.width)
			phStr := formatALTONum(ap.height)
			fmt.Fprintf(&b, `    <Page ID="page_%d" PHYSICAL_IMG_NR="%d" WIDTH="%s" HEIGHT="%s">`+"\n",
				ap.pageNum, ap.pageNum, pwStr, phStr)
			fmt.Fprintf(&b, `      <PrintSpace HPOS="0" VPOS="0" WIDTH="%s" HEIGHT="%s">`+"\n", pwStr, phStr)

			lineSeq := 0
			wordSeq := 0
			for bIdx, blk := range ap.blocks {
				fmt.Fprintf(&b, `        <TextBlock ID="block_%d_%d" HPOS="%s" VPOS="%s" WIDTH="%s" HEIGHT="%s">`+"\n",
					ap.pageNum, bIdx+1,
					formatALTONum(blk.bbox.x0), formatALTONum(blk.bbox.y0),
					formatALTONum(blk.bbox.width()), formatALTONum(blk.bbox.height()))
				for _, ln := range blk.lines {
					lineSeq++
					fmt.Fprintf(&b, `          <TextLine ID="line_%d_%d" HPOS="%s" VPOS="%s" WIDTH="%s" HEIGHT="%s">`+"\n",
						ap.pageNum, lineSeq,
						formatALTONum(ln.bbox.x0), formatALTONum(ln.bbox.y0),
						formatALTONum(ln.bbox.width()), formatALTONum(ln.bbox.height()))
					for wi, w := range ln.words {
						if wi > 0 {
							prev := ln.words[wi-1]
							spX := prev.X + prev.W
							spW := math.Max(0, w.X-spX)
							fmt.Fprintf(&b, `            <SP WIDTH="%s" VPOS="%s" HPOS="%s"/>`+"\n",
								formatALTONum(spW), formatALTONum(w.Y), formatALTONum(spX))
						}
						wordSeq++
						conf := normalizeArchivalConfidence(w.Confidence)
						wbb := wordBBox(w)
						fmt.Fprintf(&b, `            <String ID="word_%d_%d" CONTENT="`, ap.pageNum, wordSeq)
						writeXMLEscaped(&b, w.Text)
						fmt.Fprintf(&b, `" HPOS="%s" VPOS="%s" WIDTH="%s" HEIGHT="%s" WC="%.2f"/>`+"\n",
							formatALTONum(wbb.x0), formatALTONum(wbb.y0),
							formatALTONum(wbb.width()), formatALTONum(wbb.height()), conf)
					}
					b.WriteString("          </TextLine>\n")
				}
				b.WriteString("        </TextBlock>\n")
			}

			b.WriteString("      </PrintSpace>\n")
			b.WriteString("    </Page>\n")
		}
	}

	b.WriteString("  </Layout>\n")
	b.WriteString("</alto>\n")
	return b.String()
}

// ---------------------------------------------------------------------------
// 3. Pure-Go EPUB 3 Exporter
// ---------------------------------------------------------------------------

const epubMimetype = "application/epub+zip"

const epubContainerXML = `<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>
`

const epubStyleCSS = `body {
  font-family: Georgia, "Times New Roman", serif;
  line-height: 1.55;
  margin: 1.25em;
  color: #1a1a1a;
}
h1, h2, h3, h4, h5, h6 {
  font-family: system-ui, -apple-system, sans-serif;
  line-height: 1.25;
  margin-top: 1.2em;
  margin-bottom: 0.5em;
}
p { margin: 0.6em 0; }
table {
  border-collapse: collapse;
  width: 100%;
  margin: 1em 0;
}
th, td {
  border: 1px solid #cbd5e1;
  padding: 0.4em 0.6em;
  text-align: left;
  vertical-align: top;
}
th {
  background-color: #f1f5f9;
  font-weight: 600;
}
figure {
  margin: 1.2em 0;
  text-align: center;
}
figure img {
  max-width: 100%;
  height: auto;
}
figcaption {
  font-size: 0.9em;
  font-style: italic;
  color: #475569;
  margin-top: 0.35em;
}
.fn-ref {
  text-decoration: none;
  color: #0563c1;
}
aside.footnote {
  font-size: 0.88em;
  color: #475569;
  border-left: 2px solid #cbd5e1;
  padding-left: 0.7em;
  margin: 0.5em 0;
}
.formula {
  font-family: ui-monospace, SFMono-Regular, monospace;
  background-color: #f8fafc;
  padding: 0.5em 0.75em;
  margin: 0.75em 0;
}
.caption {
  font-size: 0.92em;
  color: #475569;
}
`

type epubChapter struct {
	id       string
	href     string
	title    string
	xhtml    string
	pageNum  int
	headings []string
}

type epubImageAsset struct {
	id       string
	href     string
	fileName string
	png      []byte
}

// EPUB serializes the converted report as a valid pure-Go EPUB 3 ZIP archive.
func (r *ScanConvertReport) EPUB() ([]byte, error) {
	var buf bytes.Buffer
	if err := r.WriteEPUB(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteEPUB writes a valid EPUB 3 ZIP archive to w using only the Go standard
// library: uncompressed `mimetype` as the very first entry, META-INF/container.xml,
// OEBPS/content.opf, OEBPS/nav.xhtml, OEBPS/style.css, per-page XHTML files,
// embedded OEBPS/images/figN.png images for FiguresDetail PNGs, semantic tables,
// and clickable footnote links.
func (r *ScanConvertReport) WriteEPUB(w io.Writer) error {
	if w == nil {
		return errors.New("gopdf: nil writer")
	}

	docTitle, docLang, chapters, images := buildEPUBPackageParts(r)

	zw := zip.NewWriter(w)

	// 1. EPUB OCF requirement: `mimetype` MUST be the very first entry, stored
	// uncompressed (zip.Store) with no extra header fields. CreateRaw with a
	// precomputed CRC and sizes keeps the local header self-describing (no
	// bit-3 data descriptor), which streaming readers require for stored data.
	mh := &zip.FileHeader{
		Name:               "mimetype",
		Method:             zip.Store,
		CRC32:              crc32.ChecksumIEEE([]byte(epubMimetype)),
		CompressedSize64:   uint64(len(epubMimetype)),
		UncompressedSize64: uint64(len(epubMimetype)),
	}
	mw, err := zw.CreateRaw(mh)
	if err != nil {
		_ = zw.Close()
		return fmt.Errorf("gopdf: creating epub mimetype entry: %w", err)
	}
	if _, err := io.WriteString(mw, epubMimetype); err != nil {
		_ = zw.Close()
		return fmt.Errorf("gopdf: writing epub mimetype: %w", err)
	}

	// 2. META-INF/container.xml
	if err := writeZipStringEntry(zw, "META-INF/container.xml", epubContainerXML); err != nil {
		_ = zw.Close()
		return err
	}

	// 3. OEBPS/content.opf
	opfXML := buildEPUBContentOPF(docTitle, docLang, chapters, images)
	if err := writeZipStringEntry(zw, "OEBPS/content.opf", opfXML); err != nil {
		_ = zw.Close()
		return err
	}

	// 4. OEBPS/nav.xhtml
	navXHTML := buildEPUBNavXHTML(docTitle, docLang, chapters)
	if err := writeZipStringEntry(zw, "OEBPS/nav.xhtml", navXHTML); err != nil {
		_ = zw.Close()
		return err
	}

	// 5. OEBPS/style.css
	if err := writeZipStringEntry(zw, "OEBPS/style.css", epubStyleCSS); err != nil {
		_ = zw.Close()
		return err
	}

	// 6. Embedded figure images OEBPS/images/figN.png
	for _, img := range images {
		ew, err := zw.Create("OEBPS/" + img.href)
		if err != nil {
			_ = zw.Close()
			return fmt.Errorf("gopdf: creating epub image %s: %w", img.href, err)
		}
		if _, err := ew.Write(img.png); err != nil {
			_ = zw.Close()
			return fmt.Errorf("gopdf: writing epub image %s: %w", img.href, err)
		}
	}

	// 7. Per-page/chapter XHTML files
	for _, ch := range chapters {
		if err := writeZipStringEntry(zw, "OEBPS/"+ch.href, ch.xhtml); err != nil {
			_ = zw.Close()
			return err
		}
	}

	if err := zw.Close(); err != nil {
		return fmt.Errorf("gopdf: closing epub archive: %w", err)
	}
	return nil
}

func buildEPUBPackageParts(r *ScanConvertReport) (docTitle, docLang string, chapters []epubChapter, images []epubImageAsset) {
	docTitle = "Document"
	docLang = "en"
	if r == nil || len(r.Pages) == 0 {
		ch := epubChapter{
			id:      "page1",
			href:    "page1.xhtml",
			title:   "Page 1",
			pageNum: 1,
			xhtml:   wrapEPUBChapterXHTML(docTitle, docLang, "<p></p>\n"),
		}
		return docTitle, docLang, []epubChapter{ch}, nil
	}

	docLang = archivalPageLang(r.Pages[0].DetectedScript)
	hf := detectRunningHeaderFooterFromReports(r.Pages)
	foundDocTitle := false
	figSeq := 0

	for pIdx, pg := range r.Pages {
		pageNum := officeDisplayPageNum(pg, pIdx)
		pageLang := archivalPageLang(pg.DetectedScript)
		if pageLang == "" {
			pageLang = docLang
		}

		var body strings.Builder
		emittedTbl := make([]bool, len(pg.TablesDetail))
		tblOrder := make([]int, len(pg.TablesDetail))
		for k := range pg.TablesDetail {
			tblOrder[k] = k
		}
		sort.SliceStable(tblOrder, func(a, b int) bool {
			return pg.TablesDetail[tblOrder[a]].Y < pg.TablesDetail[tblOrder[b]].Y
		})

		listMode := 0 // 0 = none, 1 = ul, 2 = ol
		closeList := func() {
			switch listMode {
			case 1:
				body.WriteString("</ul>\n")
			case 2:
				body.WriteString("</ol>\n")
			}
			listMode = 0
		}

		emitTable := func(tIdx int) {
			if tIdx < 0 || tIdx >= len(pg.TablesDetail) || emittedTbl[tIdx] {
				return
			}
			emittedTbl[tIdx] = true
			tb := pg.TablesDetail[tIdx]
			var tblXHTML string
			if len(tb.Spans) > 0 {
				tblXHTML = formatEPUBTableFromSpans(tb.Spans)
			} else {
				tblXHTML = formatEPUBTableFromRows(tb.Rows, effectiveTableCols(tb))
			}
			if tblXHTML != "" {
				closeList()
				body.WriteString(tblXHTML)
			}
		}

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

		fnByBlock := make(map[int]ConvertedFootnote, len(pg.Footnotes))
		emittedFNMarker := make(map[string]bool)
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

		chTitle := fmt.Sprintf("Page %d", pageNum)
		foundChTitle := false
		var headings []string

		for bIdx, b := range pg.Blocks {
			if isOfficeSkippedBlock(pIdx, bIdx, b, hf) || linkedFigCapBlock[bIdx] {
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

			txt := cleanOCRProseText(strings.TrimSpace(b.Text))
			if txt == "" {
				continue
			}

			if b.Role == "LI" {
				wantList := 1
				itemTxt := txt
				if marker, isBullet, ok := hasListItemPrefix(txt); ok {
					if !isBullet {
						wantList = 2
					}
					if rest := strings.TrimSpace(strings.TrimPrefix(txt, marker)); rest != "" {
						itemTxt = rest
					}
				} else {
					itemTxt = stripBulletMarker(txt)
				}
				if listMode != wantList {
					closeList()
					if wantList == 2 {
						body.WriteString("<ol>\n")
					} else {
						body.WriteString("<ul>\n")
					}
					listMode = wantList
				}
				body.WriteString("  <li>")
				body.WriteString(epubLinkifyInline(itemTxt, pg.Footnotes, pageNum))
				body.WriteString("</li>\n")
				continue
			}

			closeList()
			switch b.Role {
			case "H1", "H2", "H3", "H4", "H5", "H6":
				if b.Role == "H1" && !foundDocTitle {
					docTitle = txt
					foundDocTitle = true
				}
				if !foundChTitle {
					chTitle = txt
					foundChTitle = true
				}
				headings = append(headings, txt)
				tag := strings.ToLower(b.Role)
				body.WriteByte('<')
				body.WriteString(tag)
				body.WriteByte('>')
				body.WriteString(epubLinkifyInline(txt, pg.Footnotes, pageNum))
				body.WriteString("</")
				body.WriteString(tag)
				body.WriteString(">\n")

			case "Formula":
				body.WriteString(`<div class="formula">`)
				writeXMLEscaped(&body, txt)
				body.WriteString("</div>\n")

			case "Caption":
				body.WriteString(`<p class="caption"><em>`)
				body.WriteString(epubLinkifyProse(txt))
				body.WriteString("</em></p>\n")

			case "Note":
				if fn, ok := fnByBlock[bIdx]; ok {
					emittedFNMarker[strings.TrimSpace(fn.Marker)] = true
					body.WriteString(renderEPUBFootnoteAside(fn, pageNum, epubLinkifyProse(txt)))
					body.WriteByte('\n')
				} else {
					body.WriteString(`<aside epub:type="footnote" class="footnote">`)
					body.WriteString(epubLinkifyProse(txt))
					body.WriteString("</aside>\n")
				}

			default:
				body.WriteString("<p>")
				body.WriteString(epubLinkifyInline(txt, pg.Footnotes, pageNum))
				body.WriteString("</p>\n")
			}
		}

		closeList()

		for _, tIdx := range tblOrder {
			if !emittedTbl[tIdx] {
				emitTable(tIdx)
			}
		}

		// Embed page figures as OEBPS/images/figN.png
		for _, fig := range pg.FiguresDetail {
			if len(fig.PNG) == 0 {
				continue
			}
			figSeq++
			asset := epubImageAsset{
				id:       fmt.Sprintf("fig%d", figSeq),
				href:     fmt.Sprintf("images/fig%d.png", figSeq),
				fileName: fmt.Sprintf("fig%d.png", figSeq),
				png:      fig.PNG,
			}
			images = append(images, asset)
			body.WriteString(renderEPUBFigureElement(fig, asset))
			body.WriteByte('\n')
		}

		// Emit any page footnotes not already rendered via Note blocks so every
		// footnote link resolves to an <aside id="..."> on the same XHTML page.
		var remainingFN []ConvertedFootnote
		for _, fn := range pg.Footnotes {
			m := strings.TrimSpace(fn.Marker)
			if m != "" && emittedFNMarker[m] {
				continue
			}
			remainingFN = append(remainingFN, fn)
		}
		if len(remainingFN) > 0 {
			body.WriteString("<section class=\"footnotes\">\n")
			for _, fn := range remainingFN {
				body.WriteString("  ")
				body.WriteString(renderEPUBFootnoteAside(fn, pageNum, ""))
				body.WriteByte('\n')
			}
			body.WriteString("</section>\n")
		}

		if len(pg.Barcodes) > 0 {
			body.WriteString("<section class=\"barcodes\">\n<ul>\n")
			for _, bc := range pg.Barcodes {
				body.WriteString("  <li><strong>")
				writeXMLEscaped(&body, bc.Format)
				body.WriteString("</strong>: <code>")
				writeXMLEscaped(&body, bc.Value)
				body.WriteString("</code></li>\n")
			}
			body.WriteString("</ul>\n</section>\n")
		}

		if body.Len() == 0 {
			fmt.Fprintf(&body, "<p>Page %d</p>\n", pageNum)
		}

		chID := fmt.Sprintf("page%d", pIdx+1)
		chHref := fmt.Sprintf("page%d.xhtml", pIdx+1)
		chapters = append(chapters, epubChapter{
			id:       chID,
			href:     chHref,
			title:    chTitle,
			pageNum:  pageNum,
			headings: headings,
			xhtml:    wrapEPUBChapterXHTML(chTitle, pageLang, body.String()),
		})
	}

	return docTitle, docLang, chapters, images
}

func wrapEPUBChapterXHTML(title, lang, bodyHTML string) string {
	var b strings.Builder
	b.Grow(len(bodyHTML) + 384)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString("<!DOCTYPE html>\n")
	b.WriteString(`<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="`)
	writeXMLEscaped(&b, lang)
	b.WriteString(`" lang="`)
	writeXMLEscaped(&b, lang)
	b.WriteString(`">` + "\n<head>\n")
	b.WriteString(`  <meta charset="utf-8"/>` + "\n")
	b.WriteString("  <title>")
	writeXMLEscaped(&b, title)
	b.WriteString("</title>\n")
	b.WriteString(`  <link rel="stylesheet" type="text/css" href="style.css"/>` + "\n")
	b.WriteString("</head>\n<body>\n")
	b.WriteString(bodyHTML)
	b.WriteString("</body>\n</html>\n")
	return b.String()
}

func epubLinkifyProse(s string) string {
	// linkifyHTMLProse uses html.EscapeString; sanitize XML 1.0 illegal control
	// characters first so XHTML stays strictly XML-valid.
	return linkifyHTMLProse(sanitizeXMLText(s))
}

func epubLinkifyInline(s string, footnotes []ConvertedFootnote, pageNum int) string {
	linked := epubLinkifyProse(s)
	if len(footnotes) == 0 {
		return linked
	}
	out := linkifyHTMLFootnoteMarkers(linked, footnotes, pageNum)
	return strings.ReplaceAll(out, `class="fn-ref"`, `epub:type="noteref" class="fn-ref"`)
}

func renderEPUBFootnoteAside(fn ConvertedFootnote, pageNum int, bodyXHTML string) string {
	marker := strings.TrimSpace(fn.Marker)
	body := strings.TrimSpace(bodyXHTML)
	if body == "" {
		body = epubLinkifyProse(cleanOCRProseText(strings.TrimSpace(fn.Text)))
	}

	var b strings.Builder
	b.WriteString(`<aside epub:type="footnote"`)
	if id := htmlFootnoteAnchorID(pageNum, marker); id != "" {
		b.WriteString(` id="`)
		writeXMLEscaped(&b, id)
		b.WriteByte('"')
	}
	b.WriteString(` class="footnote">`)
	if marker != "" && !strings.HasPrefix(body, "<sup>") {
		b.WriteString("<sup>")
		writeXMLEscaped(&b, marker)
		b.WriteString("</sup>")
		if body != "" {
			b.WriteByte(' ')
		}
	}
	b.WriteString(body)
	b.WriteString("</aside>")
	return b.String()
}

func renderEPUBFigureElement(fig ConvertedFigure, asset epubImageAsset) string {
	w, h := fig.PixelW, fig.PixelH
	if (w <= 0 || h <= 0) && len(fig.PNG) > 0 {
		if cfg, err := png.DecodeConfig(bytes.NewReader(fig.PNG)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
			if w <= 0 {
				w = cfg.Width
			}
			if h <= 0 {
				h = cfg.Height
			}
		}
	}
	if w <= 0 && fig.W > 0 {
		w = int(math.Round(fig.W))
	}
	if h <= 0 && fig.H > 0 {
		h = int(math.Round(fig.H))
	}

	alt := strings.TrimSpace(fig.AltText)
	if alt == "" {
		alt = strings.TrimSpace(fig.Caption)
	}
	if alt == "" {
		alt = defaultFigureAltText(fig, fig.Index)
	}
	capText := strings.TrimSpace(fig.Caption)

	var b strings.Builder
	b.WriteString(`<figure><img src="`)
	writeXMLEscaped(&b, asset.href)
	b.WriteString(`" alt="`)
	writeXMLEscaped(&b, alt)
	b.WriteByte('"')
	if w > 0 {
		fmt.Fprintf(&b, ` width="%d"`, w)
	}
	if h > 0 {
		fmt.Fprintf(&b, ` height="%d"`, h)
	}
	b.WriteString(`/>`)
	if capText != "" {
		b.WriteString("<figcaption>")
		writeXMLEscaped(&b, capText)
		b.WriteString("</figcaption>")
	}
	b.WriteString("</figure>")
	return b.String()
}

func formatEPUBTableFromSpans(spans []TableCellSpan) string {
	clean := make([]TableCellSpan, len(spans))
	for i, s := range spans {
		s.Text = sanitizeXMLText(s.Text)
		clean[i] = s
	}
	return formatHTMLTableFromSpans(clean, nil)
}

func formatEPUBTableFromRows(rows [][]string, numCols int) string {
	clean := make([][]string, len(rows))
	for i, row := range rows {
		cRow := make([]string, len(row))
		for j, cell := range row {
			cRow[j] = sanitizeXMLText(cell)
		}
		clean[i] = cRow
	}
	return formatHTMLTableFromRows(clean, numCols)
}

func buildEPUBContentOPF(title, lang string, chapters []epubChapter, images []epubImageAsset) string {
	// Deterministic UUID v4-formatted identifier derived from package title & structure.
	h := sha256.New()
	_, _ = io.WriteString(h, title)
	_, _ = io.WriteString(h, "|")
	_, _ = io.WriteString(h, lang)
	_, _ = io.WriteString(h, strconv.Itoa(len(chapters)))
	_, _ = io.WriteString(h, "|")
	_, _ = io.WriteString(h, strconv.Itoa(len(images)))
	sum := h.Sum(nil)
	sum[6] = (sum[6] & 0x0F) | 0x40
	sum[8] = (sum[8] & 0x3F) | 0x80
	pubID := fmt.Sprintf("urn:uuid:%08x-%04x-%04x-%04x-%012x",
		sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])

	var b strings.Builder
	b.Grow(1024 + len(chapters)*96 + len(images)*80)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="pub-id" xml:lang="`)
	writeXMLEscaped(&b, lang)
	b.WriteString(`">` + "\n")
	b.WriteString(`  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">` + "\n")
	b.WriteString(`    <dc:identifier id="pub-id">`)
	writeXMLEscaped(&b, pubID)
	b.WriteString("</dc:identifier>\n")
	b.WriteString("    <dc:title>")
	writeXMLEscaped(&b, title)
	b.WriteString("</dc:title>\n")
	b.WriteString("    <dc:language>")
	writeXMLEscaped(&b, lang)
	b.WriteString("</dc:language>\n")
	b.WriteString(`    <meta property="dcterms:modified">2026-01-01T00:00:00Z</meta>` + "\n")
	b.WriteString("  </metadata>\n")
	b.WriteString("  <manifest>\n")
	b.WriteString(`    <item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>` + "\n")
	b.WriteString(`    <item id="css" href="style.css" media-type="text/css"/>` + "\n")
	for _, ch := range chapters {
		fmt.Fprintf(&b, `    <item id="%s" href="%s" media-type="application/xhtml+xml"/>`+"\n", ch.id, ch.href)
	}
	for _, img := range images {
		fmt.Fprintf(&b, `    <item id="%s" href="%s" media-type="image/png"/>`+"\n", img.id, img.href)
	}
	b.WriteString("  </manifest>\n")
	b.WriteString("  <spine>\n")
	for _, ch := range chapters {
		fmt.Fprintf(&b, `    <itemref idref="%s"/>`+"\n", ch.id)
	}
	b.WriteString("  </spine>\n")
	b.WriteString("</package>\n")
	return b.String()
}

func buildEPUBNavXHTML(title, lang string, chapters []epubChapter) string {
	var b strings.Builder
	b.Grow(640 + len(chapters)*96)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString("<!DOCTYPE html>\n")
	b.WriteString(`<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="`)
	writeXMLEscaped(&b, lang)
	b.WriteString(`" lang="`)
	writeXMLEscaped(&b, lang)
	b.WriteString(`">` + "\n<head>\n")
	b.WriteString(`  <meta charset="utf-8"/>` + "\n")
	b.WriteString("  <title>")
	writeXMLEscaped(&b, title)
	b.WriteString("</title>\n")
	b.WriteString(`  <link rel="stylesheet" type="text/css" href="style.css"/>` + "\n")
	b.WriteString("</head>\n<body>\n")
	b.WriteString(`  <nav epub:type="toc" id="toc">` + "\n")
	b.WriteString("    <h1>Table of Contents</h1>\n")
	b.WriteString("    <ol>\n")
	for _, ch := range chapters {
		b.WriteString(`      <li><a href="`)
		writeXMLEscaped(&b, ch.href)
		b.WriteString(`">`)
		writeXMLEscaped(&b, ch.title)
		b.WriteString("</a></li>\n")
	}
	b.WriteString("    </ol>\n")
	b.WriteString("  </nav>\n")
	b.WriteString("</body>\n</html>\n")
	return b.String()
}
