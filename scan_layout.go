package gopdf

import (
	"fmt"
	"image"
	"math"
	"sort"
	"strings"
	"unicode"
)

// Layout reconstruction: turns analyzed OCR words + detected structural rules
// into multi-column reading order (2/3/4+ equal columns & asymmetric sidebars),
// ruled & borderless structured tables, bullet/numbered lists, flow-compatible
// snapped paragraphs, headings, programmatic summaries, and optional
// interactive form fields.

type convSpan struct {
	text       string
	style      fontStyleKey
	color      Color
	x0Pt, x1Pt float64
}

type convLine struct {
	words       []analyzedWord
	spans       []convSpan
	decorations []wordDecoration
	x0Pt, x1Pt  float64
	y0Pt, y1Pt  float64 // visual bounding top/bottom in points
	baselinePt  float64
	fontSizePt  float64
	dominant    fontStyleKey
	blockID     int
	parID       int
	inTable     bool
}

type convParagraph struct {
	lines        []convLine
	xPt          float64 // paragraph anchor left X in points
	rightPt      float64 // max right edge in points
	yPt          float64 // first line baseline Y in points
	fontSizePt   float64
	lineHeightPt float64
	align        Align
	role         string // "H1", "H2", "P", "LI", "TH", "TD"
	inTable      bool
}

type detectedTable struct {
	x0Pt, y0Pt, x1Pt, y1Pt float64
	rows, cols             int
	ColBounds              [][2]float64
	Cells                  [][]string
	Spans                  []TableCellSpan
}

type detectedFormField struct {
	name       string
	kind       string // "text", "checkbox", "radio", "signature", "textarea", "choice"
	x, y       float64
	w, h       float64
	selected   bool
	options    []string
	formatHint string
}

type pageLayoutPlan struct {
	paragraphs []convParagraph
	tables     []detectedTable
	formFields []detectedFormField
	bodySizePt float64
}

// ConvertedBlock is a structured, JSON-serializable text block extracted from
// a converted scanned page in natural reading order.
type ConvertedBlock struct {
	Role       string  `json:"role"` // "H1", "H2", "P", "LI", "TH", "TD"
	Text       string  `json:"text"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	FontSize   float64 `json:"font_size"`
	LineHeight float64 `json:"line_height"`
	Align      string  `json:"align"` // "left", "center", "right"
	Lines      int     `json:"lines"`
	InTable    bool    `json:"in_table,omitempty"`
	Bold       bool    `json:"bold,omitempty"`
	Italic     bool    `json:"italic,omitempty"`
	Underline  bool    `json:"underline,omitempty"`
	Strike     bool    `json:"strike,omitempty"`
	ColorHex   string  `json:"color_hex,omitempty"`
}

// ConvertedTable is a structured, JSON-serializable table detected on a
// converted scanned page, including column bounds and row-by-column cell texts.
type ConvertedTable struct {
	X         float64         `json:"x"`
	Y         float64         `json:"y"`
	W         float64         `json:"w"`
	H         float64         `json:"h"`
	NumRows   int             `json:"num_rows"`
	NumCols   int             `json:"num_cols"`
	ColBounds [][2]float64    `json:"col_bounds,omitempty"`
	Rows      [][]string      `json:"rows"`
	Spans     []TableCellSpan `json:"spans,omitempty"`
}

// ConvertedFormField is a structured, JSON-serializable form control detected
// on a converted scanned page.
type ConvertedFormField struct {
	Name     string  `json:"name"`
	Kind     string  `json:"kind"` // "text" or "checkbox"
	X        float64 `json:"x"`
	Y        float64 `json:"y"`
	W        float64 `json:"w"`
	H        float64 `json:"h"`
	Selected bool    `json:"selected,omitempty"`
}

func alignName(a Align) string {
	switch a {
	case AlignCenter:
		return "center"
	case AlignRight:
		return "right"
	default:
		return "left"
	}
}

// toProgrammatic converts the internal page layout plan into clean, exported,
// JSON-serializable structured blocks, tables (with Rows [][]string), and form
// fields suitable for programmatic data extraction pipelines.
func (plan pageLayoutPlan) toProgrammatic() ([]ConvertedBlock, []ConvertedTable, []ConvertedFormField) {
	var blocks []ConvertedBlock
	if len(plan.paragraphs) > 0 {
		blocks = make([]ConvertedBlock, 0, len(plan.paragraphs))
		for _, p := range plan.paragraphs {
			if len(p.lines) == 0 {
				continue
			}
			lineTexts := make([]string, 0, len(p.lines))
			minX, minY := p.lines[0].x0Pt, p.lines[0].y0Pt
			maxX, maxY := p.lines[0].x1Pt, p.lines[0].y1Pt
			for _, l := range p.lines {
				lineTexts = append(lineTexts, linePlainText(l))
				if l.x0Pt < minX {
					minX = l.x0Pt
				}
				if l.x1Pt > maxX {
					maxX = l.x1Pt
				}
				ly0, ly1 := lineYRange(l)
				if ly0 < minY || minY == 0 {
					minY = ly0
				}
				if ly1 > maxY {
					maxY = ly1
				}
			}
			txt := joinWrappedLineTexts(lineTexts)
			role := p.role
			if role == "" {
				role = "P"
			}
			// Aggregate dominant inline styling (bold/italic/underline/strike/color)
			// from the paragraph's lines/spans so DOCX/HTML/JSON preserve rich styling.
			var boldLines, italicLines, ulCount, strikeCount, totalWords int
			var sumR, sumG, sumB, colorCount int
			for _, l := range p.lines {
				if l.dominant.bold {
					boldLines++
				}
				if l.dominant.italic {
					italicLines++
				}
				for _, dec := range l.decorations {
					if dec.underline {
						ulCount++
					}
					if dec.strikethrough {
						strikeCount++
					}
				}
				totalWords += len(l.words)
				for _, sp := range l.spans {
					if strings.TrimSpace(sp.text) == "" {
						continue
					}
					sumR += int(sp.color.R)
					sumG += int(sp.color.G)
					sumB += int(sp.color.B)
					colorCount++
				}
			}
			isBold := boldLines*2 >= len(p.lines)
			isItalic := italicLines*2 >= len(p.lines)
			isUnderline := totalWords > 0 && ulCount*2 >= totalWords
			isStrike := totalWords > 0 && strikeCount*2 >= totalWords
			colorHex := ""
			if colorCount > 0 {
				avgR := sumR / colorCount
				avgG := sumG / colorCount
				avgB := sumB / colorCount
				// Omit near-black default text color to keep JSON/DOCX compact.
				if avgR > 42 || avgG > 42 || avgB > 42 {
					colorHex = fmt.Sprintf("%02X%02X%02X", avgR, avgG, avgB)
				}
			}
			blocks = append(blocks, ConvertedBlock{
				Role:       role,
				Text:       strings.TrimSpace(txt),
				X:          minX,
				Y:          minY,
				W:          math.Max(0, maxX-minX),
				H:          math.Max(0, maxY-minY),
				FontSize:   p.fontSizePt,
				LineHeight: p.lineHeightPt,
				Align:      alignName(p.align),
				Lines:      len(p.lines),
				InTable:    p.inTable,
				Bold:       isBold,
				Italic:     isItalic,
				Underline:  isUnderline,
				Strike:     isStrike,
				ColorHex:   colorHex,
			})
		}
	}

	var tables []ConvertedTable
	if len(plan.tables) > 0 {
		tables = make([]ConvertedTable, 0, len(plan.tables))
		for _, tb := range plan.tables {
			var rows [][]string
			if len(tb.Cells) > 0 {
				rows = make([][]string, len(tb.Cells))
				for r, row := range tb.Cells {
					cp := make([]string, len(row))
					copy(cp, row)
					rows[r] = cp
				}
			}
			var bounds [][2]float64
			if len(tb.ColBounds) > 0 {
				bounds = make([][2]float64, len(tb.ColBounds))
				copy(bounds, tb.ColBounds)
			}
			nRows := tb.rows
			if len(rows) > 0 {
				nRows = len(rows)
			}
			nCols := tb.cols
			if len(bounds) > 0 {
				nCols = len(bounds)
			}
			var spans []TableCellSpan
			if len(tb.Spans) > 0 {
				spans = make([]TableCellSpan, len(tb.Spans))
				copy(spans, tb.Spans)
			}
			tables = append(tables, ConvertedTable{
				X:         tb.x0Pt,
				Y:         tb.y0Pt,
				W:         math.Max(0, tb.x1Pt-tb.x0Pt),
				H:         math.Max(0, tb.y1Pt-tb.y0Pt),
				NumRows:   nRows,
				NumCols:   nCols,
				ColBounds: bounds,
				Rows:      rows,
				Spans:     spans,
			})
		}
	}

	var fields []ConvertedFormField
	if len(plan.formFields) > 0 {
		fields = make([]ConvertedFormField, 0, len(plan.formFields))
		for _, ff := range plan.formFields {
			fields = append(fields, ConvertedFormField{
				Name:     ff.name,
				Kind:     ff.kind,
				X:        ff.x,
				Y:        ff.y,
				W:        ff.w,
				H:        ff.h,
				Selected: ff.selected,
			})
		}
	}

	return blocks, tables, fields
}

// buildPageLayout groups analyzed words into lines, columns, tables,
// flow-compatible paragraphs, lists, headings, and optional interactive form
// fields.
func buildPageLayout(img *image.NRGBA, words []analyzedWord, sl *structuralLines,
	pageW, pageH float64, detectTables, detectForms bool) pageLayoutPlan {

	plan := pageLayoutPlan{}
	imgW, imgH := img.Bounds().Dx(), img.Bounds().Dy()
	if imgW <= 0 || imgH <= 0 {
		return plan
	}
	scaleX := pageW / float64(imgW)
	scaleY := pageH / float64(imgH)

	if len(words) == 0 {
		if detectForms {
			plan.formFields = detectScannedFormFields(img, nil, sl, scaleX, scaleY, pageW, pageH)
		}
		return plan
	}

	// 1. Group words into horizontal lines and split across vertical rules / wide column gutters.
	lines := groupWordsIntoLinesOnImage(img, words, sl, scaleX, scaleY)
	if len(lines) == 0 {
		return plan
	}
	harmonizePageMonospace(lines)

	// 2. Detect ruled, partial-rule, and borderless aligned tables.
	if detectTables {
		plan.tables = detectTablesOnPage(lines, sl, scaleX, scaleY)
		for ti := range plan.tables {
			plan.tables[ti].Spans = detectTableCellSpans(plan.tables[ti], lines, sl, scaleX, scaleY)
		}
		for i := range lines {
			cx := (lines[i].x0Pt + lines[i].x1Pt) / 2
			cy := lines[i].baselinePt - lines[i].fontSizePt*0.35
			for _, tb := range plan.tables {
				if cx >= tb.x0Pt-2 && cx <= tb.x1Pt+2 && cy >= tb.y0Pt-2 && cy <= tb.y1Pt+2 {
					lines[i].inTable = true
					break
				}
			}
		}
	}

	// 3. Reorder lines into natural multi-column / asymmetric sidebar reading order.
	lines = orderLinesForReading(lines, pageW)

	// 4. Group lines into flow-compatible paragraphs & list items and snap geometry.
	plan.paragraphs = groupLinesIntoParagraphs(lines, sl, scaleX, scaleY, pageW)

	// 5. Classify semantic roles (H1 / H2 / P / LI / TH / TD) using body font size.
	plan.bodySizePt = classifyParagraphRoles(plan.paragraphs, plan.tables)

	// 5b. Detect underline, strikethrough, superscript, and subscript decorations.
	for pi := range plan.paragraphs {
		for li := range plan.paragraphs[pi].lines {
			plan.paragraphs[pi].lines[li].decorations = detectLineWordDecorations(
				img, plan.paragraphs[pi].lines[li], sl, scaleX, scaleY)
		}
	}

	// 6. Optional interactive form field detection.
	if detectForms {
		plan.formFields = detectScannedFormFields(img, lines, sl, scaleX, scaleY, pageW, pageH)
	}
	return plan
}

// groupWordsIntoLines clusters analyzed words into visual lines, splits lines
// across vertical structural rules or wide column/table gutters, and computes
// exact pixel baselines, font sizes, monospace hints, and merged styled spans.
func groupWordsIntoLines(words []analyzedWord, sl *structuralLines, scaleX, scaleY float64) []convLine {
	return groupWordsIntoLinesOnImage(nil, words, sl, scaleX, scaleY)
}

// groupWordsIntoLinesOnImage is groupWordsIntoLines that, given the page
// image, splits a line at a wide gap between word boxes only when the gap
// is blank on the page: a column gutter or a table's column space is, but
// tesseract's boxes for CJK text are not always where the characters are
// ("增长" reported as a 6-pixel box past the comma), and a line of Chinese
// or Japanese was cut in two side by side blocks, read out of order.
func groupWordsIntoLinesOnImage(img *image.NRGBA, words []analyzedWord, sl *structuralLines, scaleX, scaleY float64) []convLine {
	if len(words) == 0 {
		return nil
	}

	// Check if OCR provided valid layout IDs (Block/Paragraph/Line). Words
	// without IDs (a plain OCREngine's main pass mixed with ID-carrying words
	// recovered by a secondary pass) are grouped geometrically below instead
	// of all collapsing into one {0,0,0} "line".
	var idWords, plainWords []analyzedWord
	for _, w := range words {
		if w.raw.Block > 0 || w.raw.Paragraph > 0 || w.raw.Line > 0 {
			idWords = append(idWords, w)
		} else {
			plainWords = append(plainWords, w)
		}
	}

	var rawGroups [][]analyzedWord
	if len(idWords) > 0 {
		type key struct{ b, p, l int }
		order := make([]key, 0)
		byKey := make(map[key][]analyzedWord)
		for _, w := range idWords {
			k := key{w.raw.Block, w.raw.Paragraph, w.raw.Line}
			if _, ok := byKey[k]; !ok {
				order = append(order, k)
			}
			byKey[k] = append(byKey[k], w)
		}
		for _, k := range order {
			g := byKey[k]
			sort.SliceStable(g, func(i, j int) bool { return g[i].inkX0 < g[j].inkX0 })
			rawGroups = append(rawGroups, g)
		}
	}
	if len(plainWords) > 0 {
		// Fallback for plain OCREngine without layout hierarchy: union-find by
		// vertical overlap (same approach as ocrLines, using tight ink bounds).
		ocrList := make([]OCRWord, len(plainWords))
		for i, w := range plainWords {
			ocrList[i] = w.raw.OCRWord
		}
		for _, idxs := range ocrLines(ocrList) {
			g := make([]analyzedWord, len(idxs))
			for k, idx := range idxs {
				g[k] = plainWords[idx]
			}
			sort.SliceStable(g, func(i, j int) bool { return g[i].inkX0 < g[j].inkX0 })
			rawGroups = append(rawGroups, g)
		}
	}

	// Split any raw line that crosses a vertical structural rule or wide
	// column/table gutter (multi-column papers or borderless financial tables).
	var lines []convLine
	for _, grp := range rawGroups {
		if len(grp) == 0 {
			continue
		}
		// Compute median word height in this group.
		heights := make([]int, len(grp))
		for i, w := range grp {
			heights[i] = max(1, w.inkY1-w.inkY0+1)
		}
		sort.Ints(heights)
		medH := float64(heights[len(heights)/2])

		start := 0
		for i := 1; i <= len(grp); i++ {
			split := i == len(grp)
			if !split {
				prev, cur := grp[i-1], grp[i]
				gapPx := float64(cur.inkX0 - prev.inkX1)
				// Split if a vertical rule separates the two words.
				if hasVerticalRuleBetween(sl, prev.inkX1, cur.inkX0, min(prev.inkY0, cur.inkY0), max(prev.inkY1, cur.inkY1)) {
					split = true
				} else if gapPx > math.Max(medH*2.0, 12.0/math.Max(scaleX, 1e-6)) {
					// Wide tab/column/table gutter wider than justified inter-word space.
					split = !gapHoldsText(img, prev.inkX1+1, cur.inkX0, min(prev.inkY0, cur.inkY0), max(prev.inkY1, cur.inkY1), medH)
				}
			}
			if split {
				if cl, ok := finalizeLine(grp[start:i], scaleX, scaleY); ok {
					lines = append(lines, cl)
				}
				start = i
			}
		}
	}

	sortLinesTopToBottom(lines)
	return lines
}

func sortLinesTopToBottom(lines []convLine) {
	sort.SliceStable(lines, func(i, j int) bool {
		if math.Abs(lines[i].baselinePt-lines[j].baselinePt) > 2.0 {
			return lines[i].baselinePt < lines[j].baselinePt
		}
		return lines[i].x0Pt < lines[j].x0Pt
	})
}

func hasVerticalRuleBetween(sl *structuralLines, xLeft, xRight, yTop, yBot int) bool {
	if sl == nil || xRight <= xLeft {
		return false
	}
	for _, vl := range sl.vLines {
		xm := (vl.x0 + vl.x1) / 2
		if xm >= xLeft && xm <= xRight && vl.y0 <= yBot && vl.y1 >= yTop {
			return true
		}
	}
	return false
}

func hasHorizontalRuleBetween(sl *structuralLines, yTopPx, yBotPx, xLeftPx, xRightPx int) bool {
	if sl == nil || yBotPx <= yTopPx {
		return false
	}
	for _, hl := range sl.hLines {
		ym := (hl.y0 + hl.y1) / 2
		if ym >= yTopPx && ym <= yBotPx && hl.x0 <= xRightPx && hl.x1 >= xLeftPx {
			// Require meaningful horizontal overlap with the paragraph span.
			ov := min(hl.x1, xRightPx) - max(hl.x0, xLeftPx)
			if ov > (xRightPx-xLeftPx)/3 {
				return true
			}
		}
	}
	return false
}

// finalizeLine computes exact pixel baseline, font size, smooth word styles,
// RTL logical word order, monospace detection, and merged styled spans for one
// visual line segment.
func finalizeLine(words []analyzedWord, scaleX, scaleY float64) (convLine, bool) {
	if len(words) == 0 {
		return convLine{}, false
	}
	cp := make([]analyzedWord, len(words))
	copy(cp, words)

	// Smooth isolated single-word bold/italic anomalies within the visual line
	// so minor scan ink spread never causes single random words inside a regular
	// paragraph to flip bold or italic.
	if len(cp) >= 3 {
		for i := 1; i < len(cp)-1; i++ {
			if cp[i-1].style == cp[i+1].style && cp[i].style != cp[i-1].style {
				if cp[i].alnumCount <= 2 {
					cp[i].style = cp[i-1].style
				} else {
					if cp[i].style.bold && !cp[i-1].style.bold && cp[i].strokeRatio < 0.21 {
						cp[i].style.bold = false
					}
					if cp[i].style.italic && !cp[i-1].style.italic && cp[i].italicAsym < 0.36 {
						cp[i].style.italic = false
					}
				}
			}
		}
	}
	// Snap leading/trailing pure-punctuation tokens (e.g. "-", "•", "—") to
	// their neighboring word's style so short bullets never cause spurious font
	// switches.
	if len(cp) >= 2 && cp[0].alnumCount == 0 && cp[1].alnumCount > 0 {
		cp[0].style = cp[1].style
	}
	if len(cp) >= 2 && cp[len(cp)-1].alnumCount == 0 && cp[len(cp)-2].alnumCount > 0 {
		cp[len(cp)-1].style = cp[len(cp)-2].style
	}

	// Order predominantly Arabic/Hebrew lines into logical right-to-left order
	// while keeping visual line/span bounding boxes accurate below.
	cp = reorderRTLLineWords(cp)

	// Determine dominant line style by character count.
	styleVotes := make(map[fontStyleKey]int)
	var dom fontStyleKey
	bestVotes := -1
	for _, w := range cp {
		n := max(1, len([]rune(w.text)))
		styleVotes[w.style] += n
		if styleVotes[w.style] > bestVotes {
			bestVotes = styleVotes[w.style]
			dom = w.style
		}
	}

	// Estimate exact pixel baseline from non-descender words.
	var baseSamples []float64
	for _, w := range cp {
		if !w.hasDescender && w.alnumCount > 0 {
			baseSamples = append(baseSamples, float64(w.inkY1))
		}
	}
	var baselinePx float64
	if len(baseSamples) > 0 {
		baselinePx = medianFloat(baseSamples)
	} else {
		var est []float64
		for _, w := range cp {
			h := float64(w.inkY1 - w.inkY0 + 1)
			est = append(est, float64(w.inkY1)-0.21*h)
		}
		baselinePx = medianFloat(est)
	}

	// Estimate font size in points from CapHeight (preferred) or x-height.
	capRatio := 0.718
	xRatio := 0.523
	if dom.serif {
		capRatio = 0.675
		xRatio = 0.460
	} else if dom.mono {
		capRatio = 0.600
		xRatio = 0.440
	}

	var capHeights, xHeights []float64
	for _, w := range cp {
		topH := baselinePx - float64(w.inkY0)
		if topH <= 2 {
			continue
		}
		if w.hasCapOrAsc {
			if hasAccentedUpperRune(w.text) {
				topH /= 1.22
			}
			capHeights = append(capHeights, topH)
		} else if w.allLowerShort {
			xHeights = append(xHeights, topH)
		}
	}

	var emPx float64
	switch {
	case len(capHeights) > 0:
		emPx = medianFloat(capHeights) / capRatio
	case len(xHeights) > 0:
		emPx = medianFloat(xHeights) / xRatio
	default:
		var hs []float64
		for _, w := range cp {
			hs = append(hs, float64(w.inkY1-w.inkY0+1))
		}
		emPx = medianFloat(hs) / 0.78
	}
	fontSizePt := emPx * scaleY
	if fontSizePt < 4 {
		fontSizePt = 4
	} else if fontSizePt > 144 {
		fontSizePt = 144
	}
	// Quantize to 0.5pt steps for crisp, consistent PC typography.
	fontSizePt = math.Round(fontSizePt*2) / 2

	// Normalize leading solid-blob bullet glyphs that OCR engines routinely
	// misread as symbols ("¢", "©", "®", "=", "#", "«", "=»", "*", "'", "e").
	if len(cp) >= 2 && emPx > 0 {
		normalizeLeadingBulletToken(&cp[0], cp[1], emPx*capRatio, baselinePx)
	}

	// Bounding coordinates in points (min/max over all words handles both LTR and RTL).
	minX, minY := cp[0].inkX0, cp[0].inkY0
	maxX, maxY := cp[0].inkX1, cp[0].inkY1
	lineStr := ""
	for _, w := range cp {
		if w.inkX0 < minX {
			minX = w.inkX0
		}
		if w.inkY0 < minY {
			minY = w.inkY0
		}
		if w.inkX1 > maxX {
			maxX = w.inkX1
		}
		if w.inkY1 > maxY {
			maxY = w.inkY1
		}
		lineStr = joinSpanWords(lineStr, w.text)
	}

	x0Pt := float64(minX) * scaleX
	x1Pt := float64(maxX+1) * scaleX
	y0Pt := float64(minY) * scaleY
	y1Pt := float64(maxY+1) * scaleY
	lineW := x1Pt - x0Pt

	// Monospace detection on multi-word lines with sufficient narrow+wide
	// letter diversity. Never flip an isolated 1-word line (e.g. a paragraph's
	// trailing word) to Courier on its own.
	if !dom.mono && len(cp) >= 2 && looksMonospaceLine(lineStr, lineW, fontSizePt, capRatio) && wordsConsistentWithMonospace(cp, scaleX) {
		dom.mono = true
		dom.serif = false
		dom.italic = false
		// Rescale fontSizePt from proportional capRatio (0.718/0.675) to
		// Courier's true capRatio (0.600) so Courier cap height matches the scan.
		fontSizePt = math.Round(math.Min(144, math.Max(4, fontSizePt*(capRatio/0.600)))*2) / 2
		for i := range cp {
			cp[i].style.mono = true
			cp[i].style.serif = false
			cp[i].style.italic = false
		}
	}

	// Merge adjacent words of matching style & ink color into clean spans.
	var spans []convSpan
	for _, w := range cp {
		wx0 := float64(w.inkX0) * scaleX
		wx1 := float64(w.inkX1+1) * scaleX
		if n := len(spans); n > 0 &&
			spans[n-1].style == w.style &&
			colorDistSq(spans[n-1].color.R, spans[n-1].color.G, spans[n-1].color.B, w.fg.R, w.fg.G, w.fg.B) <= 30*30 {
			if shouldJoinWithoutSpace(spans[n-1].text, w.text, wx0-spans[n-1].x1Pt, fontSizePt) {
				spans[n-1].text += w.text
			} else {
				spans[n-1].text = joinSpanWords(spans[n-1].text, w.text)
			}
			spans[n-1].x0Pt = math.Min(spans[n-1].x0Pt, wx0)
			spans[n-1].x1Pt = math.Max(spans[n-1].x1Pt, wx1)
		} else if n > 0 && shouldJoinWithoutSpace(spans[n-1].text, w.text, wx0-spans[n-1].x1Pt, fontSizePt) {
			// Heal tight OCR split around email '@' or URL '://' even across minor style jitter.
			spans[n-1].text += w.text
			spans[n-1].x0Pt = math.Min(spans[n-1].x0Pt, wx0)
			spans[n-1].x1Pt = math.Max(spans[n-1].x1Pt, wx1)
		} else {
			spans = append(spans, convSpan{
				text:  w.text,
				style: w.style,
				color: w.fg,
				x0Pt:  wx0,
				x1Pt:  wx1,
			})
		}
	}

	return convLine{
		words:      cp,
		spans:      spans,
		x0Pt:       x0Pt,
		x1Pt:       x1Pt,
		y0Pt:       y0Pt,
		y1Pt:       y1Pt,
		baselinePt: baselinePx * scaleY,
		fontSizePt: fontSizePt,
		dominant:   dom,
		blockID:    cp[0].raw.Block,
		parID:      cp[0].raw.Paragraph,
	}, true
}

// shouldJoinWithoutSpace reports whether two adjacent OCR words on the same
// visual line were split around an email '@' or URL '://' boundary with a
// tight kerning gap and should be rejoined without inserting an ASCII space.
func shouldJoinWithoutSpace(prev, next string, gapPt, fontSizePt float64) bool {
	if prev == "" || next == "" || gapPt > math.Max(4.0, fontSizePt*0.45) {
		return false
	}
	if strings.HasPrefix(next, "@") && strings.Contains(next[1:], ".") {
		last := prev[len(prev)-1]
		if (last >= 'a' && last <= 'z') || (last >= 'A' && last <= 'Z') ||
			(last >= '0' && last <= '9') || last == '.' || last == '_' || last == '-' || last == '+' {
			return true
		}
	}
	if strings.HasSuffix(prev, "@") && strings.Contains(next, ".") {
		return true
	}
	if strings.HasSuffix(prev, "://") {
		return true
	}
	return false
}

func looksMonospaceLine(s string, actualWidthPt, fontSizePt, capRatio float64) bool {
	if actualWidthPt <= 0 || fontSizePt <= 0 {
		return false
	}
	runes := []rune(s)
	if len(runes) < 8 {
		return false
	}
	narrow, wide := 0, 0
	for _, r := range runes {
		switch r {
		case 'i', 'l', 'I', '1', '.', ',', ':', ';', '|', '!', 't', 'f', 'r':
			narrow++
		case 'm', 'w', 'M', 'W', 'G', 'O', 'Q':
			wide++
		}
	}
	if narrow < 2 {
		return false
	}
	if capRatio <= 0 {
		capRatio = 0.718
	}
	// Evaluate Courier at the em-size matching the same measured cap height.
	monoPt := fontSizePt * (capRatio / 0.600)
	monoW := Courier.TextWidth(s, monoPt)
	propW := Helvetica.TextWidth(s, fontSizePt)
	if monoW <= 0 || propW <= 0 || math.Abs(monoW-propW)/monoW < 0.14 {
		return false
	}
	errMono := math.Abs(actualWidthPt-monoW) / monoW
	errProp := math.Abs(actualWidthPt-propW) / propW
	return errMono < 0.11 && errProp > 0.18 && (narrow+wide >= 3)
}

// normalizeLeadingBulletToken repairs solid round/square list bullets at the
// start of a line when OCR misreads the compact filled dot/square as a stray
// punctuation/symbol token ("¢", "©", "®", "=", "#", "«", "=»", "*", "'", "e").
func normalizeLeadingBulletToken(first *analyzedWord, next analyzedWord, lineCapPx, baselinePx float64) {
	if first == nil || lineCapPx <= 0 {
		return
	}
	if first.text == "•" || first.text == "▪" {
		first.style.bold = false
		first.style.italic = false
		return
	}
	runes := []rune(first.text)
	if len(runes) == 0 || len(runes) > 2 {
		return
	}
	bw := first.inkX1 - first.inkX0 + 1
	bh := first.inkY1 - first.inkY0 + 1
	if bw < 3 || bh < 3 {
		return
	}
	// Compact, nearly square blob smaller than line cap-height sitting above baseline.
	if bw*5 < bh*3 || bh*5 < bw*3 {
		return
	}
	if float64(bh) > lineCapPx*0.82+2 {
		return
	}
	if float64(first.inkY1) > baselinePx+2 {
		return
	}
	if first.inkDensity < 0.50 {
		return
	}
	// Require a clean bullet-like gap before the list item text.
	if next.inkX0-first.inkX1 < 1 {
		return
	}
	// Never alter real digits, Roman numerals, or high-confidence real words.
	suspect := false
	switch first.text {
	case "=", "#", "«", "=»", "»", "¢", "©", "®", "*", "°", "'", "`", "·", "o", "e", "c", "°.", "‘", "’", "—", "-":
		suspect = true
	default:
		if first.alnumCount == 0 && first.raw.Confidence < 0.85 {
			suspect = true
		} else if len(runes) == 1 && first.raw.Confidence < 0.72 &&
			(runes[0] == 'e' || runes[0] == 'o' || runes[0] == 'c' || runes[0] == 's') {
			suspect = true
		}
	}
	if !suspect {
		return
	}
	// Distinguish crisp square bullets (▪) from round bullets (•) by fill ratio.
	if first.inkDensity >= 0.78 && bw >= 4 && bh >= 4 {
		first.text = "▪"
	} else {
		first.text = "•"
	}
	first.alnumCount = 0
	first.style.bold = false
	first.style.italic = false
}

// harmonizePageMonospace enforces page-level monospace coherence:
//   - On genuine typewriter / code-listing pages (>=45% of multi-word lines
//     detected as monospace), promote the remaining lines on the page to Courier.
//   - On proportional prose pages (<25% monospace), demote isolated stray
//     plain-prose lines that falsely flipped to Courier.
func harmonizePageMonospace(lines []convLine) {
	if len(lines) < 3 {
		return
	}
	multiTotal, multiMono := 0, 0
	for _, ln := range lines {
		if len(ln.words) < 2 {
			continue
		}
		txtLen := 0
		for _, sp := range ln.spans {
			txtLen += len([]rune(sp.text))
		}
		if txtLen < 12 {
			continue
		}
		multiTotal++
		if ln.dominant.mono {
			multiMono++
		}
	}
	if multiTotal < 3 {
		return
	}
	// A line turned back from monospace takes the class and typeface of
	// the page's proportional lines: it lost them when it was taken for
	// monospace, and a dated line of a Georgia letter came out in Arial.
	propSerif, propFace := pageProportionalStyle(lines)
	setLineMono := func(ln *convLine, wantMono bool) {
		if ln.dominant.mono == wantMono {
			return
		}
		if wantMono {
			prevCap := 0.718
			if ln.dominant.serif {
				prevCap = 0.675
			}
			ln.fontSizePt = math.Round(math.Min(144, math.Max(4, ln.fontSizePt*(prevCap/0.600)))*2) / 2
			ln.dominant.mono = true
			ln.dominant.serif = false
			ln.dominant.italic = false
		} else {
			capRatio := 0.718
			if propSerif {
				capRatio = 0.675
			}
			ln.fontSizePt = math.Round(math.Min(144, math.Max(4, ln.fontSizePt*(0.600/capRatio)))*2) / 2
			ln.dominant.mono = false
			ln.dominant.serif, ln.dominant.face = propSerif, propFace
		}
		for i := range ln.words {
			ln.words[i].style.mono = wantMono
			if wantMono {
				ln.words[i].style.serif = false
				ln.words[i].style.italic = false
			} else {
				ln.words[i].style.serif, ln.words[i].style.face = propSerif, propFace
			}
		}
		for i := range ln.spans {
			ln.spans[i].style.mono = wantMono
			if wantMono {
				ln.spans[i].style.serif = false
				ln.spans[i].style.italic = false
			} else {
				ln.spans[i].style.serif, ln.spans[i].style.face = propSerif, propFace
			}
		}
	}
	hasCodeSyntax := func(ln convLine) bool {
		for _, sp := range ln.spans {
			if strings.ContainsAny(sp.text, "{}[]=_<>\\`") ||
				strings.Contains(sp.text, "://") ||
				strings.Contains(sp.text, "()") ||
				strings.Contains(sp.text, "->") {
				return true
			}
		}
		return false
	}

	if multiMono*100 >= multiTotal*45 {
		for i := range lines {
			setLineMono(&lines[i], true)
		}
	} else if multiMono*100 < multiTotal*25 {
		for i := range lines {
			if lines[i].dominant.mono && !hasCodeSyntax(lines[i]) {
				setLineMono(&lines[i], false)
			}
		}
	}
}

// wordsConsistentWithMonospace provides a scale-invariant verification across
// individual words on a line: even if line fontSizePt was underestimated (for
// example when a stamp or rule clips ascenders), proportional text keeps
// actualWidth/HelveticaWidth nearly constant across narrow- vs wide-letter
// words, whereas true monospace keeps actualWidth/CourierWidth constant.
func wordsConsistentWithMonospace(words []analyzedWord, scaleX float64) bool {
	if scaleX <= 0 {
		return true
	}
	var monoRatios, propRatios []float64
	for _, w := range words {
		if len([]rune(w.text)) < 3 {
			continue
		}
		bw := float64(w.inkX1-w.inkX0+1) * scaleX
		if bw <= 0 {
			continue
		}
		mw := Courier.TextWidth(w.text, 10)
		pw := Helvetica.TextWidth(w.text, 10)
		if mw <= 0 || pw <= 0 {
			continue
		}
		monoRatios = append(monoRatios, bw/mw)
		propRatios = append(propRatios, bw/pw)
	}
	if len(monoRatios) < 2 {
		return true
	}
	relSpread := func(vals []float64) float64 {
		med := medianFloat(vals)
		if med <= 0 {
			return 0
		}
		sum := 0.0
		for _, v := range vals {
			sum += math.Abs(v-med) / med
		}
		return sum / float64(len(vals))
	}
	spreadMono := relSpread(monoRatios)
	spreadProp := relSpread(propRatios)
	// Reject monospace if proportional word widths clearly fit the line better.
	if spreadProp < spreadMono*0.85 && spreadMono > 0.06 {
		return false
	}
	return true
}

func medianFloat(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return 0.5 * (cp[mid-1] + cp[mid])
}

func hasAccentedUpperRune(s string) bool {
	for _, r := range s {
		switch r {
		case 'À', 'Á', 'Â', 'Ã', 'Ä', 'Å', 'È', 'É', 'Ê', 'Ë',
			'Ì', 'Í', 'Î', 'Ï', 'Ñ', 'Ò', 'Ó', 'Ô', 'Õ', 'Ö',
			'Ù', 'Ú', 'Û', 'Ü', 'Ý', 'Ā', 'Ă', 'Ć', 'Č', 'Ď',
			'Ē', 'Ě', 'Ğ', 'Ī', 'Ł', 'Ń', 'Ň', 'Ō', 'Ő', 'Ř',
			'Ś', 'Š', 'Ť', 'Ū', 'Ů', 'Ű', 'Ź', 'Ż', 'Ž':
			return true
		}
	}
	return false
}

func lineYRange(l convLine) (float64, float64) {
	if l.y1Pt > l.y0Pt {
		return l.y0Pt, l.y1Pt
	}
	sz := l.fontSizePt
	if sz <= 0 {
		sz = 10.0
	}
	return l.baselinePt - sz*0.8, l.baselinePt + sz*0.2
}

func ySpanOfLines(lines []convLine) (float64, float64) {
	if len(lines) == 0 {
		return 0, 0
	}
	minY, maxY := lineYRange(lines[0])
	for _, l := range lines[1:] {
		y0, y1 := lineYRange(l)
		if y0 < minY {
			minY = y0
		}
		if y1 > maxY {
			maxY = y1
		}
	}
	return minY, maxY
}

// orderLinesForReading uses a recursive XY-Cut / vertical-gutter splitter to
// recover natural reading order across 2, 3, 4+ equal columns AND asymmetric
// sidebars (e.g. 25%/75% or 70%/30%) while keeping full-width headers,
// banners, spanning tables, and footers in exact vertical order above,
// between, and below column bands.
func orderLinesForReading(lines []convLine, pageW float64) []convLine {
	if len(lines) < 4 || pageW <= 0 {
		return lines
	}
	sizes := make([]float64, 0, len(lines))
	for _, l := range lines {
		if l.fontSizePt > 0 {
			sizes = append(sizes, l.fontSizePt)
		}
	}
	bodySize := medianFloat(sizes)
	if bodySize <= 0 {
		bodySize = 10.0
	}
	minGutter := math.Max(10.0, 0.8*bodySize)
	return orderRegionXY(lines, pageW, minGutter, bodySize, 0)
}

func hasOverlappingTableAcrossSplit(left, right []convLine) bool {
	var ltMinY, ltMaxY float64
	hasLT := false
	for _, l := range left {
		if !l.inTable {
			continue
		}
		y0, y1 := lineYRange(l)
		if !hasLT {
			ltMinY, ltMaxY = y0, y1
			hasLT = true
		} else {
			ltMinY = math.Min(ltMinY, y0)
			ltMaxY = math.Max(ltMaxY, y1)
		}
	}
	if !hasLT {
		return false
	}
	for _, r := range right {
		if !r.inTable {
			continue
		}
		y0, y1 := lineYRange(r)
		if y1 >= ltMinY-4 && y0 <= ltMaxY+4 {
			return true
		}
	}
	return false
}

func validColumnSplit(left, right []convLine, minGutter float64) (gutterW float64, ok bool) {
	if len(left) < 2 || len(right) < 2 {
		return 0, false
	}
	if hasOverlappingTableAcrossSplit(left, right) {
		return 0, false
	}
	lMaxX := left[0].x1Pt
	for _, l := range left[1:] {
		if l.x1Pt > lMaxX {
			lMaxX = l.x1Pt
		}
	}
	rMinX := right[0].x0Pt
	for _, r := range right[1:] {
		if r.x0Pt < rMinX {
			rMinX = r.x0Pt
		}
	}
	gutterW = rMinX - lMaxX
	if gutterW < minGutter {
		return 0, false
	}
	lMinY, lMaxY := ySpanOfLines(left)
	rMinY, rMaxY := ySpanOfLines(right)
	// Require genuinely overlapping vertical spans on both sides of the gutter.
	if lMaxY < rMinY || rMaxY < lMinY {
		return 0, false
	}
	return gutterW, true
}

func orderRegionXY(lines []convLine, pageW, minGutter, bodySize float64, depth int) []convLine {
	sorted := make([]convLine, len(lines))
	copy(sorted, lines)
	sortLinesTopToBottom(sorted)

	if len(sorted) < 4 || depth > 10 {
		return sorted
	}

	// Never split a pure-table region column-wise; tables read row-by-row.
	allTable := true
	for _, l := range sorted {
		if !l.inTable {
			allTable = false
			break
		}
	}
	if allTable {
		return sorted
	}

	regX0, regX1 := sorted[0].x0Pt, sorted[0].x1Pt
	for _, l := range sorted[1:] {
		if l.x0Pt < regX0 {
			regX0 = l.x0Pt
		}
		if l.x1Pt > regX1 {
			regX1 = l.x1Pt
		}
	}
	regW := regX1 - regX0
	if regW <= minGutter*2 {
		return sorted
	}

	minSplitX := pageW * 0.18
	maxSplitX := pageW * 0.82
	if depth > 0 {
		minSplitX = math.Max(regX0+regW*0.14, pageW*0.08)
		maxSplitX = math.Min(regX1-regW*0.14, pageW*0.92)
	}
	if maxSplitX <= minSplitX {
		return sorted
	}

	// Phase 1: Exact interval sweep for a zero-crossing vertical gutter across
	// the entire region. Handles 2, 3, 4+ equal columns and asymmetric sidebars.
	byX := make([]convLine, len(sorted))
	copy(byX, sorted)
	sort.SliceStable(byX, func(i, j int) bool {
		if byX[i].x0Pt != byX[j].x0Pt {
			return byX[i].x0Pt < byX[j].x0Pt
		}
		return byX[i].x1Pt < byX[j].x1Pt
	})

	bestSX := -1.0
	bestGutter := -1.0
	bestBalance := -1
	curMaxX := byX[0].x1Pt
	for i := 1; i < len(byX); i++ {
		if byX[i].x0Pt-curMaxX >= minGutter {
			sx := 0.5 * (curMaxX + byX[i].x0Pt)
			if sx >= minSplitX && sx <= maxSplitX {
				var left, right []convLine
				for _, l := range sorted {
					if l.x1Pt <= sx {
						left = append(left, l)
					} else {
						right = append(right, l)
					}
				}
				if gw, ok := validColumnSplit(left, right, minGutter); ok {
					bal := min(len(left), len(right))
					if bestSX < 0 || gw > bestGutter+4.0 || (math.Abs(gw-bestGutter) <= 4.0 && bal > bestBalance) {
						bestSX = sx
						bestGutter = gw
						bestBalance = bal
					}
				}
			}
		}
		if byX[i].x1Pt > curMaxX {
			curMaxX = byX[i].x1Pt
		}
	}

	if bestSX >= 0 {
		var left, right []convLine
		for _, l := range sorted {
			if l.x1Pt <= bestSX {
				left = append(left, l)
			} else {
				right = append(right, l)
			}
		}
		outL := orderRegionXY(left, pageW, minGutter, bodySize, depth+1)
		outR := orderRegionXY(right, pageW, minGutter, bodySize, depth+1)
		return append(outL, outR...)
	}

	// Phase 2: Full-width headers, centered banners, spanning tables, or footers
	// cross the vertical gutter. Group lines into contiguous atomic Y-rows and
	// locate the largest contiguous vertical band with a clean vertical gutter.
	type yRow struct {
		startIdx, endIdx int // half-open range in sorted
		minY, maxY       float64
	}
	var rows []yRow
	for i := 0; i < len(sorted); {
		y0, y1 := lineYRange(sorted[i])
		base := sorted[i].baselinePt
		sz := sorted[i].fontSizePt
		if sz <= 0 {
			sz = bodySize
		}
		j := i + 1
		for j < len(sorted) {
			ny0, ny1 := lineYRange(sorted[j])
			nsz := sorted[j].fontSizePt
			if nsz <= 0 {
				nsz = bodySize
			}
			minSz := math.Min(sz, nsz)
			sameBase := math.Abs(sorted[j].baselinePt-base) <= math.Max(2.5, minSz*0.45)
			ov := math.Min(y1, ny1) - math.Max(y0, ny0)
			minH := math.Min(y1-y0, ny1-ny0)
			strongOverlap := minH > 0 && ov > minH*0.45
			if !sameBase && !strongOverlap {
				break
			}
			if ny0 < y0 {
				y0 = ny0
			}
			if ny1 > y1 {
				y1 = ny1
			}
			j++
		}
		rows = append(rows, yRow{startIdx: i, endIdx: j, minY: y0, maxY: y1})
		i = j
	}
	if len(rows) < 2 {
		return sorted
	}

	// Build candidate split X positions from actual line edges + coarse grid.
	candXs := make([]float64, 0, len(sorted)*2+32)
	halfG := minGutter * 0.5
	for _, l := range sorted {
		if x := l.x1Pt + halfG; x >= minSplitX && x <= maxSplitX {
			candXs = append(candXs, x)
		}
		if x := l.x0Pt - halfG; x >= minSplitX && x <= maxSplitX {
			candXs = append(candXs, x)
		}
	}
	step := math.Max(8.0, (maxSplitX-minSplitX)/36.0)
	for x := minSplitX; x <= maxSplitX; x += step {
		candXs = append(candXs, x)
	}
	sort.Float64s(candXs)
	dedupXs := candXs[:0]
	for _, x := range candXs {
		if len(dedupXs) == 0 || x-dedupXs[len(dedupXs)-1] >= 2.0 {
			dedupXs = append(dedupXs, x)
		}
	}

	type bandMatch struct {
		lineA, lineB int
		sx           float64
		count        int
		gutterW      float64
		balance      int
	}
	var best bandMatch
	found := false

	largeGap := math.Max(48.0, bodySize*4.0)

	for _, sx := range dedupXs {
		isBreaker := make([]bool, len(rows))
		for ri, r := range rows {
			hasTableL, hasTableR := false, false
			for idx := r.startIdx; idx < r.endIdx; idx++ {
				l := sorted[idx]
				if l.x1Pt <= sx-halfG {
					if l.inTable {
						hasTableL = true
					}
				} else if l.x0Pt >= sx+halfG {
					if l.inTable {
						hasTableR = true
					}
				} else {
					isBreaker[ri] = true
					break
				}
			}
			if hasTableL && hasTableR {
				isBreaker[ri] = true
			}
		}

		// Inspect maximal contiguous non-breaker row runs.
		for rStart := 0; rStart < len(rows); {
			if isBreaker[rStart] {
				rStart++
				continue
			}
			rEnd := rStart + 1
			for rEnd < len(rows) && !isBreaker[rEnd] {
				rEnd++
			}

			// Trim isolated one-sided top/bottom rows separated by a large vertical
			// gap (e.g., a standalone left-aligned footer or right-aligned header
			// date far away from the parallel column band).
			a, b := rStart, rEnd
			rowSide := func(ri int) (hasL, hasR bool) {
				for idx := rows[ri].startIdx; idx < rows[ri].endIdx; idx++ {
					if sorted[idx].x1Pt <= sx {
						hasL = true
					} else {
						hasR = true
					}
				}
				return hasL, hasR
			}
			for b-a >= 2 {
				lA, rA := rowSide(a)
				if lA != rA && rows[a+1].minY-rows[a].maxY > largeGap {
					a++
				} else {
					break
				}
			}
			for b-a >= 2 {
				lB, rB := rowSide(b - 1)
				if lB != rB && rows[b-1].minY-rows[b-2].maxY > largeGap {
					b--
				} else {
					break
				}
			}

			lineA := rows[a].startIdx
			lineB := rows[b-1].endIdx
			if lineB-lineA >= 4 {
				var left, right []convLine
				for idx := lineA; idx < lineB; idx++ {
					if sorted[idx].x1Pt <= sx {
						left = append(left, sorted[idx])
					} else {
						right = append(right, sorted[idx])
					}
				}
				if gw, ok := validColumnSplit(left, right, minGutter); ok {
					cand := bandMatch{
						lineA:   lineA,
						lineB:   lineB,
						sx:      sx,
						count:   lineB - lineA,
						gutterW: gw,
						balance: min(len(left), len(right)),
					}
					if !found ||
						cand.count > best.count ||
						(cand.count == best.count && cand.gutterW > best.gutterW+3.0) ||
						(cand.count == best.count && math.Abs(cand.gutterW-best.gutterW) <= 3.0 && cand.balance > best.balance) {
						best = cand
						found = true
					}
				}
			}
			rStart = rEnd
		}
	}

	if !found {
		return sorted
	}

	out := make([]convLine, 0, len(sorted))
	if best.lineA > 0 {
		out = append(out, orderRegionXY(sorted[:best.lineA], pageW, minGutter, bodySize, depth+1)...)
	}
	// Directly split the matched column band at best.sx so every recursion
	// strictly reduces slice length and guarantees termination.
	var midL, midR []convLine
	for idx := best.lineA; idx < best.lineB; idx++ {
		if sorted[idx].x1Pt <= best.sx {
			midL = append(midL, sorted[idx])
		} else {
			midR = append(midR, sorted[idx])
		}
	}
	out = append(out, orderRegionXY(midL, pageW, minGutter, bodySize, depth+1)...)
	out = append(out, orderRegionXY(midR, pageW, minGutter, bodySize, depth+1)...)
	if best.lineB < len(sorted) {
		out = append(out, orderRegionXY(sorted[best.lineB:], pageW, minGutter, bodySize, depth+1)...)
	}
	return out
}

// hasListItemPrefix reports whether text starts with a bullet or numbered/lettered
// list-item marker (e.g. "•", "▪", "◦", "- ", "– ", "* ", "1.", "2)", "(a)",
// "(1)", "i.", "a)").
func hasListItemPrefix(text string) (marker string, isBullet bool, ok bool) {
	s := strings.TrimSpace(text)
	if s == "" {
		return "", false, false
	}

	// 1. Symbolic bullet markers (may or may not have space after Unicode bullet).
	runes := []rune(s)
	first := runes[0]
	switch first {
	case '•', '▪', '▫', '◦', '‣', '⁃', '●', '○', '■', '□', '◆', '◇', '▸', '▹', '►':
		rest := strings.TrimSpace(string(runes[1:]))
		if rest == "" {
			return "", false, false
		}
		// Reject repeated decorative bullet divider lines like "•••••".
		for _, rr := range rest {
			if rr != first {
				return string(first), true, true
			}
		}
		return "", false, false
	case '-', '–', '—', '*':
		if len(runes) >= 3 && unicode.IsSpace(runes[1]) {
			rest := strings.TrimSpace(string(runes[2:]))
			if rest != "" {
				return string(first), true, true
			}
		}
		return "", false, false
	case '+':
		// Recognize "+ Item" bullets (also produced when OCR reads small round
		// "•" bullets as "+"), while avoiding math/signed numbers like "+ 500".
		if len(runes) >= 3 && unicode.IsSpace(runes[1]) {
			rest := strings.TrimSpace(string(runes[2:]))
			if rest != "" {
				for _, rr := range rest {
					if unicode.IsLetter(rr) {
						return string(first), true, true
					}
					break
				}
			}
		}
		return "", false, false
	}

	// All ordered list markers require a whitespace separator before item body.
	spIdx := strings.IndexFunc(s, unicode.IsSpace)
	if spIdx <= 0 {
		return "", false, false
	}
	tok := s[:spIdx]
	rest := strings.TrimSpace(s[spIdx:])
	if rest == "" {
		return "", false, false
	}

	// 2. Parenthesized markers: "(1)", "(12)", "(a)", "(A)", "(i)", "(iv)".
	if len(tok) >= 3 && tok[0] == '(' && tok[len(tok)-1] == ')' {
		inner := tok[1 : len(tok)-1]
		if isShortListNumber(inner) || isSingleASCIIAlpha(inner) || isShortRomanNumeral(inner) {
			return tok, false, true
		}
		return "", false, false
	}

	// 3. Period- or closing-paren-terminated markers: "1.", "2)", "1.2.", "a)", "i.", "iv)".
	last := tok[len(tok)-1]
	if last == '.' || last == ')' {
		stem := tok[:len(tok)-1]
		if isShortListNumber(stem) || isDottedOutlineNumber(stem) || isShortRomanNumeral(stem) || isSingleASCIIAlpha(stem) {
			return tok, false, true
		}
	}
	return "", false, false
}

func isShortListNumber(s string) bool {
	if len(s) == 0 || len(s) > 3 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isDottedOutlineNumber(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	for _, p := range parts {
		if len(p) == 0 || len(p) > 2 {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	return true
}

func isSingleASCIIAlpha(s string) bool {
	if len(s) != 1 {
		return false
	}
	c := s[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isShortRomanNumeral(s string) bool {
	switch strings.ToLower(s) {
	case "i", "ii", "iii", "iv", "v", "vi", "vii", "viii", "ix", "x", "xi", "xii", "xiii", "xiv", "xv":
		// Require uniform case so mixed noise like "Iv" is not matched.
		return s == strings.ToLower(s) || s == strings.ToUpper(s)
	default:
		return false
	}
}

// groupLinesIntoParagraphs merges consecutive lines belonging to the same
// column/paragraph/list-item and snaps paragraph margin, font size, alignment,
// and line height so gopdf's Flows() and desktop PDF editors recognize every
// paragraph as a clean reflowable flow.
func groupLinesIntoParagraphs(lines []convLine, sl *structuralLines, scaleX, scaleY, pageW float64) []convParagraph {
	if len(lines) == 0 {
		return nil
	}
	var paras []convParagraph

	i := 0
	for i < len(lines) {
		group := []convLine{lines[i]}
		leading := 0.0
		j := i + 1
		for j < len(lines) {
			gap, ok := canJoinParagraph(group, lines[j], leading, sl, scaleX, scaleY)
			if !ok {
				break
			}
			if leading == 0 {
				leading = gap
			}
			group = append(group, lines[j])
			j++
		}
		paras = append(paras, buildSnappedParagraph(group, pageW))
		i = j
	}
	return paras
}

func canJoinParagraph(group []convLine, next convLine, leading float64,
	sl *structuralLines, scaleX, scaleY float64) (float64, bool) {

	first := group[0]
	prev := group[len(group)-1]

	// Never merge across table boundary, or different Tesseract blocks/paragraphs
	// when explicit layout IDs differ (unless plain OCREngine left them 0).
	if prev.inTable != next.inTable {
		return 0, false
	}
	if prev.blockID > 0 && next.blockID > 0 && (prev.blockID != next.blockID || prev.parID != next.parID) {
		return 0, false
	}

	// Never merge a new bullet/numbered list item into the previous paragraph or list item.
	if _, _, nextIsList := hasListItemPrefix(linePlainText(next)); nextIsList {
		return 0, false
	}
	_, _, firstIsList := hasListItemPrefix(linePlainText(first))

	// Font size must be consistent (within 1.5pt or 12%).
	sz := first.fontSizePt
	if math.Abs(next.fontSizePt-sz) > math.Max(1.5, sz*0.12) {
		return 0, false
	}

	// Don't merge a standalone bold heading into regular body text below it
	// (unless the first line is a list item with a bold lead-in).
	if !firstIsList && len(group) == 1 && first.dominant.bold && !next.dominant.bold &&
		len(first.spans) == 1 && (first.x1Pt-first.x0Pt) < 260 {
		return 0, false
	}

	// Vertical baseline gap must be realistic paragraph line spacing.
	gap := next.baselinePt - prev.baselinePt
	if gap < sz*0.80 || gap > sz*2.25 {
		return 0, false
	}
	if leading > 0 && math.Abs(gap-leading) > math.Max(2.5, sz*0.30) {
		return 0, false
	}

	// Horizontal alignment compatibility: left-aligned (including first-line
	// indent and hanging-indent list continuations), centered, or right-aligned.
	tolX := math.Max(5.0, sz*0.55)
	refX := prev.x0Pt
	if len(group) >= 2 {
		refX = group[1].x0Pt // lines 2+ define the true left/hanging margin
	}
	sameLeft := math.Abs(next.x0Pt-refX) <= tolX
	firstIndented := len(group) == 1 && first.x0Pt > next.x0Pt && (first.x0Pt-next.x0Pt) <= sz*3.2
	hangingListCont := firstIsList && len(group) == 1 &&
		next.x0Pt >= first.x0Pt-tolX && next.x0Pt <= first.x0Pt+math.Max(36.0, sz*3.8)
	prevCenter := 0.5 * (prev.x0Pt + prev.x1Pt)
	nextCenter := 0.5 * (next.x0Pt + next.x1Pt)
	sameCenter := math.Abs(nextCenter-prevCenter) <= math.Max(6.0, sz*0.65)
	sameRight := math.Abs(next.x1Pt-prev.x1Pt) <= tolX

	if !sameLeft && !firstIndented && !hangingListCont && !sameCenter && !sameRight {
		return 0, false
	}

	// Check horizontal overlap so two side-by-side table columns aren't joined.
	ov := math.Min(prev.x1Pt, next.x1Pt) - math.Max(prev.x0Pt, next.x0Pt)
	if ov <= 0 {
		return 0, false
	}

	// Do not join across a horizontal structural rule / divider line.
	if sl != nil && scaleX > 0 && scaleY > 0 {
		yTopPx := int(math.Round(prev.baselinePt / scaleY))
		yBotPx := int(math.Round(next.y0Pt / scaleY))
		xLPx := int(math.Round(math.Min(prev.x0Pt, next.x0Pt) / scaleX))
		xRPx := int(math.Round(math.Max(prev.x1Pt, next.x1Pt) / scaleX))
		if hasHorizontalRuleBetween(sl, yTopPx, yBotPx, xLPx, xRPx) {
			return 0, false
		}
	}

	// If previous line is very short compared to an established multi-line
	// paragraph width, it was likely the last line of the previous paragraph.
	if len(group) >= 2 {
		maxW := 0.0
		for _, l := range group[:len(group)-1] {
			if w := l.x1Pt - l.x0Pt; w > maxW {
				maxW = w
			}
		}
		if prevW := prev.x1Pt - prev.x0Pt; maxW > 80 && prevW < maxW*0.58 {
			return 0, false
		}
	}

	return gap, true
}

// buildSnappedParagraph computes consensus paragraph font size, leading,
// alignment (AlignLeft, AlignCenter, AlignRight), and snapped coordinates so
// both visual placement and gopdf Flows() grouping are exact.
func buildSnappedParagraph(group []convLine, pageW float64) convParagraph {
	lines := make([]convLine, len(group))
	copy(lines, group)

	// Consensus font size (median quantized to 0.5pt).
	sizes := make([]float64, len(lines))
	for i, l := range lines {
		sizes[i] = l.fontSizePt
	}
	fontSize := math.Round(medianFloat(sizes)*2) / 2
	if fontSize < 4 {
		fontSize = 4
	}
	for i := range lines {
		lines[i].fontSizePt = fontSize
	}

	// Consensus leading (line height).
	lineHeight := math.Round(fontSize*1.25*2) / 2
	if len(lines) >= 2 {
		gaps := make([]float64, len(lines)-1)
		for i := 1; i < len(lines); i++ {
			gaps[i-1] = lines[i].baselinePt - lines[i-1].baselinePt
		}
		lh := math.Round(medianFloat(gaps)*2) / 2
		if lh >= fontSize*0.85 {
			lineHeight = lh
		}
	}

	_, _, firstIsList := hasListItemPrefix(linePlainText(lines[0]))

	// Determine alignment for both multi-line and single-line paragraphs.
	align := AlignLeft
	if len(lines) >= 2 {
		minL, maxL := lines[0].x0Pt, lines[0].x0Pt
		minR, maxR := lines[0].x1Pt, lines[0].x1Pt
		c0 := 0.5 * (lines[0].x0Pt + lines[0].x1Pt)
		minC, maxC := c0, c0
		sumC := c0
		for _, l := range lines[1:] {
			minL = math.Min(minL, l.x0Pt)
			maxL = math.Max(maxL, l.x0Pt)
			minR = math.Min(minR, l.x1Pt)
			maxR = math.Max(maxR, l.x1Pt)
			c := 0.5 * (l.x0Pt + l.x1Pt)
			minC = math.Min(minC, c)
			maxC = math.Max(maxC, c)
			sumC += c
		}
		leftSpread := maxL - minL
		centerSpread := maxC - minC
		rightSpread := maxR - minR
		alignTol := math.Max(5.0, fontSize*0.55)

		if !firstIsList && leftSpread > math.Max(4.0, fontSize*0.35) {
			if centerSpread <= alignTol && centerSpread < leftSpread*0.6 && centerSpread <= rightSpread {
				align = AlignCenter
			} else if rightSpread <= alignTol && rightSpread < leftSpread*0.6 {
				align = AlignRight
			}
		} else if !firstIsList && pageW > 0 {
			// Nearly equal-width multi-line centered or right-aligned block.
			meanC := sumC / float64(len(lines))
			if centerSpread <= alignTol && math.Abs(meanC-pageW/2) <= math.Max(8.0, pageW*0.02) &&
				minL > pageW*0.16 && maxR < pageW*0.84 {
				align = AlignCenter
			} else if rightSpread <= alignTol && minL > pageW*0.58 && maxR >= pageW*0.82 && (maxR-minL) < pageW*0.36 {
				align = AlignRight
			}
		}
	} else if len(lines) == 1 && pageW > 0 && !firstIsList {
		// Single line centered or right-aligned on page.
		c := 0.5 * (lines[0].x0Pt + lines[0].x1Pt)
		w := lines[0].x1Pt - lines[0].x0Pt
		if math.Abs(c-pageW/2) <= math.Max(8.0, pageW*0.02) && lines[0].x0Pt > pageW*0.15 && lines[0].x1Pt < pageW*0.85 {
			align = AlignCenter
		} else if lines[0].x0Pt > pageW*0.58 && lines[0].x1Pt >= pageW*0.82 && w < pageW*0.36 {
			align = AlignRight
		}
	}

	shiftLineX := func(l *convLine, dx float64) {
		l.x0Pt += dx
		l.x1Pt += dx
		for k := range l.spans {
			l.spans[k].x0Pt += dx
			l.spans[k].x1Pt += dx
		}
	}

	// Snap uniform vertical leading across all multi-line alignments so
	// gopdf's Flows() and desktop PDF editors see clean line cadence.
	if len(lines) >= 2 {
		base0 := lines[0].baselinePt
		for i := 1; i < len(lines); i++ {
			snappedY := base0 + float64(i)*lineHeight
			if math.Abs(lines[i].baselinePt-snappedY) <= 2.5 {
				lines[i].baselinePt = snappedY
			}
		}
	}

	// Snap horizontal alignment cleanly per alignment mode.
	anchorX := lines[0].x0Pt
	if len(lines) >= 2 {
		switch align {
		case AlignLeft:
			// Distinguish flush-left vs hanging-indent list / first-line indent.
			hasHangingOrIndent := math.Abs(lines[0].x0Pt-lines[1].x0Pt) > 3.5
			if hasHangingOrIndent && len(lines) >= 2 {
				xs := make([]float64, len(lines)-1)
				for i := 1; i < len(lines); i++ {
					xs[i-1] = lines[i].x0Pt
				}
				bodyX := medianFloat(xs)
				for i := 1; i < len(lines); i++ {
					if math.Abs(lines[i].x0Pt-bodyX) <= 3.5 {
						shiftLineX(&lines[i], bodyX-lines[i].x0Pt)
					}
				}
				anchorX = math.Min(lines[0].x0Pt, bodyX)
				if firstIsList {
					anchorX = lines[0].x0Pt
				}
			} else {
				xs := make([]float64, len(lines))
				for i, l := range lines {
					xs[i] = l.x0Pt
				}
				medX := medianFloat(xs)
				anchorX = medX
				for i := range lines {
					if math.Abs(lines[i].x0Pt-medX) <= 3.5 {
						shiftLineX(&lines[i], medX-lines[i].x0Pt)
					}
				}
			}

		case AlignCenter:
			cs := make([]float64, len(lines))
			for i, l := range lines {
				cs[i] = 0.5 * (l.x0Pt + l.x1Pt)
			}
			medC := medianFloat(cs)
			for i := range lines {
				c := 0.5 * (lines[i].x0Pt + lines[i].x1Pt)
				if math.Abs(c-medC) <= 4.5 {
					shiftLineX(&lines[i], medC-c)
				}
			}
			anchorX = lines[0].x0Pt
			for _, l := range lines[1:] {
				if l.x0Pt < anchorX {
					anchorX = l.x0Pt
				}
			}

		case AlignRight:
			rs := make([]float64, len(lines))
			for i, l := range lines {
				rs[i] = l.x1Pt
			}
			medR := medianFloat(rs)
			for i := range lines {
				if math.Abs(lines[i].x1Pt-medR) <= 4.5 {
					shiftLineX(&lines[i], medR-lines[i].x1Pt)
				}
			}
			anchorX = lines[0].x0Pt
			for _, l := range lines[1:] {
				if l.x0Pt < anchorX {
					anchorX = l.x0Pt
				}
			}
		}
	}

	maxRight := lines[0].x1Pt
	for _, l := range lines[1:] {
		if l.x1Pt > maxRight {
			maxRight = l.x1Pt
		}
	}

	return convParagraph{
		lines:        lines,
		xPt:          anchorX,
		rightPt:      maxRight,
		yPt:          lines[0].baselinePt,
		fontSizePt:   fontSize,
		lineHeightPt: lineHeight,
		align:        align,
		role:         "P",
		inTable:      lines[0].inTable,
	}
}

// classifyParagraphRoles estimates body font size and assigns semantic roles
// ("H1", "H2", "P", "LI", "TH", "TD") for Tagged PDF and programmatic output.
func classifyParagraphRoles(paras []convParagraph, tables []detectedTable) float64 {
	if len(paras) == 0 {
		return 11.0
	}
	var weighted []float64
	for _, p := range paras {
		for _, l := range p.lines {
			weighted = append(weighted, l.fontSizePt)
		}
	}
	body := medianFloat(weighted)
	if body <= 0 {
		body = 11.0
	}
	for i := range paras {
		p := &paras[i]
		if p.inTable {
			p.role = "TD"
			for _, tb := range tables {
				if p.yPt >= tb.y0Pt && p.yPt <= tb.y0Pt+p.fontSizePt*2.4 &&
					p.xPt >= tb.x0Pt-4 && p.xPt <= tb.x1Pt+4 {
					p.role = "TH"
					break
				}
			}
			continue
		}
		if len(p.lines) > 0 {
			if _, isBullet, isList := hasListItemPrefix(linePlainText(p.lines[0])); isList {
				// Bullet items are always LI; ordered items are LI unless they
				// are oversized H1 display chapter headings.
				if isBullet || p.fontSizePt < body*1.45 {
					p.role = "LI"
					continue
				}
			}
		}
		isBold := len(p.lines) > 0 && p.lines[0].dominant.bold
		switch {
		case p.fontSizePt >= body*1.45 && len(p.lines) <= 2:
			p.role = "H1"
		case (p.fontSizePt >= body*1.18 || (isBold && p.fontSizePt >= body*1.05)) && len(p.lines) <= 2:
			p.role = "H2"
		default:
			p.role = "P"
		}
	}
	return body
}

// detectTablesOnPage detects ruled tables (from intersecting horizontal &
// vertical rules), partial-rule tables (horizontal rules only / outer box),
// and borderless aligned tabular grids (e.g. bank statements, financial
// statements, invoices, receipts), populating ColBounds and structured
// row-by-column Cells [][]string for every detected table.
func detectTablesOnPage(lines []convLine, sl *structuralLines, scaleX, scaleY float64) []detectedTable {
	var tables []detectedTable
	claimed := make([]bool, len(lines))

	// 1. Ruled tables (intersecting H and V rules).
	if sl != nil && len(sl.hLines) >= 2 && len(sl.vLines) >= 2 {
		nH := len(sl.hLines)
		nV := len(sl.vLines)
		hVis := make([]bool, nH)
		vVis := make([]bool, nV)
		intersects := func(h, v detectedRule) bool {
			const tol = 8
			return v.x0 >= h.x0-tol && v.x1 <= h.x1+tol &&
				h.y0 >= v.y0-tol && h.y1 <= v.y1+tol
		}
		for hi := 0; hi < nH; hi++ {
			if hVis[hi] {
				continue
			}
			var qH, qV []int
			qH = append(qH, hi)
			hVis[hi] = true
			var compH, compV []detectedRule
			for len(qH) > 0 || len(qV) > 0 {
				if len(qH) > 0 {
					cur := qH[0]
					qH = qH[1:]
					compH = append(compH, sl.hLines[cur])
					for vi := 0; vi < nV; vi++ {
						if !vVis[vi] && intersects(sl.hLines[cur], sl.vLines[vi]) {
							vVis[vi] = true
							qV = append(qV, vi)
						}
					}
				} else {
					cur := qV[0]
					qV = qV[1:]
					compV = append(compV, sl.vLines[cur])
					for hj := 0; hj < nH; hj++ {
						if !hVis[hj] && intersects(sl.hLines[hj], sl.vLines[cur]) {
							hVis[hj] = true
							qH = append(qH, hj)
						}
					}
				}
			}
			// A ruled table grid has at least 3 horizontal lines and 2 vertical lines
			// (or 2 horizontal and 3 vertical).
			if (len(compH) >= 3 && len(compV) >= 2) || (len(compH) >= 2 && len(compV) >= 3) {
				minX, minY := compH[0].x0, compH[0].y0
				maxX, maxY := compH[0].x1, compH[0].y1
				for _, r := range append(compH, compV...) {
					minX = min(minX, r.x0)
					minY = min(minY, r.y0)
					maxX = max(maxX, r.x1)
					maxY = max(maxY, r.y1)
				}
				wPt := float64(maxX-minX) * scaleX
				hPt := float64(maxY-minY) * scaleY
				if wPt >= 80 && hPt >= 24 {
					tb := buildRuledTable(lines, claimed, compH, compV, minX, minY, maxX, maxY, scaleX, scaleY)
					tables = append(tables, tb)
				}
			}
		}
	}

	// 2. Borderless & horizontal-rules-only tables.
	borderless := detectBorderlessTables(lines, claimed, sl, scaleX, scaleY)
	tables = append(tables, borderless...)

	sort.SliceStable(tables, func(i, j int) bool {
		if math.Abs(tables[i].y0Pt-tables[j].y0Pt) > 4.0 {
			return tables[i].y0Pt < tables[j].y0Pt
		}
		return tables[i].x0Pt < tables[j].x0Pt
	})
	return tables
}

func clusterCoords1D(vals []float64, tol float64) []float64 {
	if len(vals) == 0 {
		return nil
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	var out []float64
	sum := cp[0]
	cnt := 1
	last := cp[0]
	for _, v := range cp[1:] {
		if v-last <= tol {
			sum += v
			cnt++
			last = v
		} else {
			out = append(out, sum/float64(cnt))
			sum = v
			cnt = 1
			last = v
		}
	}
	out = append(out, sum/float64(cnt))
	return out
}

func buildRuledTable(lines []convLine, claimed []bool, compH, compV []detectedRule,
	minX, minY, maxX, maxY int, scaleX, scaleY float64) detectedTable {

	x0Pt := float64(minX) * scaleX
	y0Pt := float64(minY) * scaleY
	x1Pt := float64(maxX) * scaleX
	y1Pt := float64(maxY) * scaleY

	hRaw := make([]float64, 0, len(compH))
	for _, r := range compH {
		hRaw = append(hRaw, 0.5*float64(r.y0+r.y1)*scaleY)
	}
	vRaw := make([]float64, 0, len(compV))
	for _, r := range compV {
		vRaw = append(vRaw, 0.5*float64(r.x0+r.x1)*scaleX)
	}
	hYs := clusterCoords1D(hRaw, 4.0)
	vXs := clusterCoords1D(vRaw, 4.0)

	// Collect lines belonging to this table.
	var tableLines []convLine
	for i, l := range lines {
		cx := 0.5 * (l.x0Pt + l.x1Pt)
		cy := l.baselinePt - l.fontSizePt*0.35
		if cx >= x0Pt-2 && cx <= x1Pt+2 && cy >= y0Pt-2 && cy <= y1Pt+2 {
			claimed[i] = true
			tableLines = append(tableLines, l)
		}
	}

	var colBounds [][2]float64
	for c := 0; c+1 < len(vXs); c++ {
		colBounds = append(colBounds, [2]float64{vXs[c], vXs[c+1]})
	}
	// Partial-rule table (outer vertical box + horizontal row dividers, no
	// internal vertical dividers): infer column bounds from interior text.
	if len(colBounds) <= 1 && len(tableLines) >= 4 {
		vRows := groupIntoVisualRows(tableLines)
		if inferred, ok := clusterTableColumns(vRows); ok && len(inferred) >= 2 {
			colBounds = inferred
		}
	}
	if len(colBounds) == 0 {
		colBounds = [][2]float64{{x0Pt, x1Pt}}
	}

	var rowBounds [][2]float64
	for r := 0; r+1 < len(hYs); r++ {
		rowBounds = append(rowBounds, [2]float64{hYs[r], hYs[r+1]})
	}
	if len(rowBounds) == 0 {
		rowBounds = [][2]float64{{y0Pt, y1Pt}}
	}

	nRows := len(rowBounds)
	nCols := len(colBounds)
	cellLines := make([][][]convLine, nRows)
	for r := range cellLines {
		cellLines[r] = make([][]convLine, nCols)
	}

	for _, l := range tableLines {
		cx := 0.5 * (l.x0Pt + l.x1Pt)
		cy := l.baselinePt - l.fontSizePt*0.35
		ri := findBandIndex(rowBounds, cy)
		ci := findBandIndex(colBounds, cx)
		cellLines[ri][ci] = append(cellLines[ri][ci], l)
	}

	cells := make([][]string, nRows)
	for r := 0; r < nRows; r++ {
		cells[r] = make([]string, nCols)
		for c := 0; c < nCols; c++ {
			cl := cellLines[r][c]
			if len(cl) == 0 {
				continue
			}
			sortLinesTopToBottom(cl)
			txt := ""
			for _, l := range cl {
				txt = joinSpanWords(txt, linePlainText(l))
			}
			cells[r][c] = strings.TrimSpace(txt)
		}
	}

	return detectedTable{
		x0Pt:      x0Pt,
		y0Pt:      y0Pt,
		x1Pt:      x1Pt,
		y1Pt:      y1Pt,
		rows:      nRows,
		cols:      nCols,
		ColBounds: colBounds,
		Cells:     cells,
	}
}

func findBandIndex(bands [][2]float64, coord float64) int {
	for i, b := range bands {
		if coord >= b[0] && coord <= b[1] {
			return i
		}
	}
	best := 0
	bestDist := math.Inf(1)
	for i, b := range bands {
		mid := 0.5 * (b[0] + b[1])
		d := math.Abs(coord - mid)
		if d < bestDist {
			bestDist = d
			best = i
		}
	}
	return best
}

type visualTableRow struct {
	lines  []convLine
	baseY  float64
	minY   float64
	maxY   float64
	medSz  float64
	numSeg int // count of horizontally separated column segments on this row
}

func groupIntoVisualRows(lines []convLine) []visualTableRow {
	if len(lines) == 0 {
		return nil
	}
	cp := make([]convLine, len(lines))
	copy(cp, lines)
	sortLinesTopToBottom(cp)

	var rows []visualTableRow
	for i := 0; i < len(cp); {
		sz0 := cp[i].fontSizePt
		if sz0 <= 0 {
			sz0 = 10.0
		}
		base := cp[i].baselinePt
		y0, y1 := lineYRange(cp[i])
		j := i + 1
		for j < len(cp) {
			szJ := cp[j].fontSizePt
			if szJ <= 0 {
				szJ = 10.0
			}
			tolY := math.Max(4.0, math.Min(sz0, szJ)*0.45)
			if math.Abs(cp[j].baselinePt-base) > tolY {
				break
			}
			ny0, ny1 := lineYRange(cp[j])
			if ny0 < y0 {
				y0 = ny0
			}
			if ny1 > y1 {
				y1 = ny1
			}
			j++
		}
		segLines := make([]convLine, j-i)
		copy(segLines, cp[i:j])
		sort.SliceStable(segLines, func(a, b int) bool {
			return segLines[a].x0Pt < segLines[b].x0Pt
		})
		sizes := make([]float64, len(segLines))
		bases := make([]float64, len(segLines))
		for k, l := range segLines {
			if l.fontSizePt > 0 {
				sizes[k] = l.fontSizePt
			} else {
				sizes[k] = 10.0
			}
			bases[k] = l.baselinePt
		}
		medSz := medianFloat(sizes)
		// Count genuinely separated segments on this row.
		sepGap := math.Max(5.0, medSz*0.45)
		nSeg := 1
		for k := 1; k < len(segLines); k++ {
			if segLines[k].x0Pt-segLines[k-1].x1Pt >= sepGap {
				nSeg++
			}
		}
		rows = append(rows, visualTableRow{
			lines:  segLines,
			baseY:  medianFloat(bases),
			minY:   y0,
			maxY:   y1,
			medSz:  medSz,
			numSeg: nSeg,
		})
		i = j
	}
	return rows
}

func clusterTableColumns(rows []visualTableRow) ([][2]float64, bool) {
	type xSeg struct {
		x0, x1 float64
		rowIdx int
	}
	var segs []xSeg
	for ri, r := range rows {
		for _, l := range r.lines {
			segs = append(segs, xSeg{x0: l.x0Pt, x1: l.x1Pt, rowIdx: ri})
		}
	}
	if len(segs) < 4 {
		return nil, false
	}

	tryMerge := func(pad float64) ([][2]float64, int) {
		sorted := make([]xSeg, len(segs))
		copy(sorted, segs)
		sort.SliceStable(sorted, func(i, j int) bool {
			if sorted[i].x0 != sorted[j].x0 {
				return sorted[i].x0 < sorted[j].x0
			}
			return sorted[i].x1 < sorted[j].x1
		})
		var cols [][2]float64
		for _, s := range sorted {
			if len(cols) == 0 || s.x0 > cols[len(cols)-1][1]+pad {
				cols = append(cols, [2]float64{s.x0, s.x1})
			} else if s.x1 > cols[len(cols)-1][1] {
				cols[len(cols)-1][1] = s.x1
			}
		}
		// Count rows where two distinct segments collide in the same column cluster.
		collisions := 0
		for _, r := range rows {
			seen := make(map[int]bool, len(r.lines))
			collided := false
			for _, l := range r.lines {
				ci := findBandIndex(cols, 0.5*(l.x0Pt+l.x1Pt))
				if seen[ci] {
					collided = true
				}
				seen[ci] = true
			}
			if collided {
				collisions++
			}
		}
		return cols, collisions
	}

	cols, collisions := tryMerge(3.0)
	if collisions > 0 || len(cols) < 2 {
		c0, col0 := tryMerge(0.0)
		if len(c0) >= 2 && (len(cols) < 2 || col0 < collisions) {
			cols, collisions = c0, col0
		}
	}
	if len(cols) < 2 {
		return nil, false
	}
	if collisions*5 > len(rows) {
		return nil, false
	}

	// Ensure clean gutters between adjacent column clusters.
	for c := 1; c < len(cols); c++ {
		if cols[c][0]-cols[c-1][1] < 3.0 {
			return nil, false
		}
	}

	// Verify at least 2 columns are populated across >= 60% of rows, and overall
	// grid fill is reasonable (avoids accidental alignment of unrelated fragments).
	colCounts := make([]int, len(cols))
	totalPopulated := 0
	for _, r := range rows {
		seen := make(map[int]bool, len(r.lines))
		for _, l := range r.lines {
			ci := findBandIndex(cols, 0.5*(l.x0Pt+l.x1Pt))
			if !seen[ci] {
				seen[ci] = true
				colCounts[ci]++
				totalPopulated++
			}
		}
	}
	strongCols := 0
	minRowHits := max(3, int(math.Ceil(float64(len(rows))*0.60)))
	for _, cnt := range colCounts {
		if cnt >= minRowHits {
			strongCols++
		}
	}
	if strongCols < 2 {
		return nil, false
	}
	fillRatio := float64(totalPopulated) / float64(len(rows)*len(cols))
	if fillRatio < 0.50 {
		return nil, false
	}
	return cols, true
}

func isTabularDataCell(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	digits, letters, other := 0, 0, 0
	for _, r := range s {
		switch {
		case unicode.IsDigit(r):
			digits++
		case unicode.IsLetter(r):
			letters++
		case unicode.IsSpace(r):
		case strings.ContainsRune("$€£¥₹%.,-+()/:#–—", r):
		default:
			other++
		}
	}
	if digits == 0 || other > 2 {
		return false
	}
	// Pure numeric, currency, percentage, parenthesized negative, or date ("2025-01-15").
	if letters == 0 {
		return true
	}
	// Compact code/date/amount with short label ("Jan 15", "INV-0042", "USD 50", "Q1 2025").
	return digits >= 2 && letters <= 4
}

func detectBorderlessTables(lines []convLine, claimed []bool, sl *structuralLines, scaleX, scaleY float64) []detectedTable {
	var freeLines []convLine
	for i, l := range lines {
		if !claimed[i] {
			freeLines = append(freeLines, l)
		}
	}
	if len(freeLines) < 6 {
		return nil
	}

	vRows := groupIntoVisualRows(freeLines)
	if len(vRows) < 3 {
		return nil
	}

	var tables []detectedTable

	tryBand := func(band []visualTableRow) (detectedTable, bool) {
		if len(band) < 3 {
			return detectedTable{}, false
		}
		colBounds, ok := clusterTableColumns(band)
		if !ok || len(colBounds) < 2 {
			return detectedTable{}, false
		}

		// Compute bounding rectangle.
		x0 := colBounds[0][0]
		x1 := colBounds[len(colBounds)-1][1]
		y0 := band[0].minY
		y1 := band[len(band)-1].maxY
		for _, r := range band {
			if r.minY < y0 {
				y0 = r.minY
			}
			if r.maxY > y1 {
				y1 = r.maxY
			}
		}
		if x1-x0 < 60 || y1-y0 < 20 {
			return detectedTable{}, false
		}

		// Populate Cells matrix and gather table-vs-prose features.
		nRows := len(band)
		nCols := len(colBounds)
		cells := make([][]string, nRows)
		colX0s := make([][]float64, nCols)
		colX1s := make([][]float64, nCols)
		colDataHits := make([]int, nCols)
		colBodyHits := make([]int, nCols)
		colWordSum := make([]int, nCols)
		colCellCnt := make([]int, nCols)

		totalCells := 0
		totalWords := 0
		lowerStarts := 0
		bodyTextCells := 0

		for ri, r := range band {
			cells[ri] = make([]string, nCols)
			for _, l := range r.lines {
				ci := findBandIndex(colBounds, 0.5*(l.x0Pt+l.x1Pt))
				txt := linePlainText(l)
				if txt == "" {
					continue
				}
				cells[ri][ci] = joinSpanWords(cells[ri][ci], txt)
				colX0s[ci] = append(colX0s[ci], l.x0Pt)
				colX1s[ci] = append(colX1s[ci], l.x1Pt)
			}
			for ci := 0; ci < nCols; ci++ {
				txt := strings.TrimSpace(cells[ri][ci])
				if txt == "" {
					continue
				}
				totalCells++
				wc := len(strings.Fields(txt))
				totalWords += wc
				colWordSum[ci] += wc
				colCellCnt[ci]++
				if ri >= 1 {
					colBodyHits[ci]++
					if isTabularDataCell(txt) {
						colDataHits[ci]++
					}
					for _, rn := range txt {
						if unicode.IsLetter(rn) {
							bodyTextCells++
							if unicode.IsLower(rn) {
								lowerStarts++
							}
							break
						}
					}
				}
			}
		}

		// Feature 1: Horizontal rules spanning >= 50% of the table width.
		hasHorizRule := false
		if sl != nil && scaleX > 0 && scaleY > 0 {
			bandW := x1 - x0
			for _, hl := range sl.hLines {
				hy := 0.5 * float64(hl.y0+hl.y1) * scaleY
				hx0 := float64(hl.x0) * scaleX
				hx1 := float64(hl.x1) * scaleX
				if hy >= y0-12 && hy <= y1+12 {
					ov := math.Min(hx1, x1) - math.Max(hx0, x0)
					if ov >= bandW*0.50 {
						hasHorizRule = true
						break
					}
				}
			}
		}

		// Feature 2: Numeric / currency / date / code columns.
		numericColCount := 0
		for ci := 0; ci < nCols; ci++ {
			if colBodyHits[ci] >= 2 && colDataHits[ci]*2 >= colBodyHits[ci] {
				numericColCount++
			}
		}

		// Feature 3: Right-aligned column (hallmark of financial/invoice tables).
		hasRightAlignedCol := false
		for ci := 0; ci < nCols; ci++ {
			if len(colX0s[ci]) < 3 {
				continue
			}
			minL, maxL := colX0s[ci][0], colX0s[ci][0]
			minR, maxR := colX1s[ci][0], colX1s[ci][0]
			for k := 1; k < len(colX0s[ci]); k++ {
				minL = math.Min(minL, colX0s[ci][k])
				maxL = math.Max(maxL, colX0s[ci][k])
				minR = math.Min(minR, colX1s[ci][k])
				maxR = math.Max(maxR, colX1s[ci][k])
			}
			if (maxR-minR) <= 4.5 && (maxL-minL) > 5.0 {
				hasRightAlignedCol = true
				break
			}
		}

		// Feature 4: Distinct header row (bold row 0 vs regular body rows).
		row0Bold, row0Total := 0, 0
		for _, l := range band[0].lines {
			row0Total++
			if l.dominant.bold {
				row0Bold++
			}
		}
		bodyBold, bodyTotal := 0, 0
		for _, r := range band[1:] {
			for _, l := range r.lines {
				bodyTotal++
				if l.dominant.bold {
					bodyBold++
				}
			}
		}
		headerDistinct := row0Total > 0 && row0Bold*2 >= row0Total && bodyTotal > 0 && bodyBold*4 < bodyTotal

		avgWords := float64(totalWords) / math.Max(1.0, float64(totalCells))
		maxColAvgWords := 0.0
		for ci := 0; ci < nCols; ci++ {
			if colCellCnt[ci] > 0 {
				aw := float64(colWordSum[ci]) / float64(colCellCnt[ci])
				if aw > maxColAvgWords {
					maxColAvgWords = aw
				}
			}
		}
		lowerRatio := 0.0
		if bodyTextCells > 0 {
			lowerRatio = float64(lowerStarts) / float64(bodyTextCells)
		}

		// Distinguish genuine borderless/horizontal-rule tables from
		// 2/3/4-column academic prose or asymmetric sidebars.
		accepted := false
		switch {
		case hasHorizRule:
			accepted = true
		case lowerRatio >= 0.35:
			// Wrapped prose sentences across columns — keep for multi-column XY-Cut.
			accepted = false
		case numericColCount >= 1 && avgWords <= 4.5 && (nCols >= 3 || avgWords <= 3.5 || hasRightAlignedCol || headerDistinct):
			accepted = true
		case nCols >= 3 && avgWords <= 2.8 && lowerRatio < 0.20 && (headerDistinct || hasRightAlignedCol || maxColAvgWords <= 3.0 || nCols >= 4):
			accepted = true
		}
		if !accepted {
			return detectedTable{}, false
		}

		return detectedTable{
			x0Pt:      x0,
			y0Pt:      y0,
			x1Pt:      x1,
			y1Pt:      y1,
			rows:      nRows,
			cols:      nCols,
			ColBounds: colBounds,
			Cells:     cells,
		}, true
	}

	// Find contiguous vertical bands of >= 3 multi-segment rows with consistent
	// tabular vertical spacing.
	for i := 0; i < len(vRows); {
		if vRows[i].numSeg < 2 {
			i++
			continue
		}
		j := i + 1
		for j < len(vRows) && vRows[j].numSeg >= 2 {
			gap := vRows[j].baseY - vRows[j-1].baseY
			maxGap := math.Max(42.0, math.Max(vRows[j-1].medSz, vRows[j].medSz)*3.6)
			if gap < 0 || gap > maxGap {
				break
			}
			j++
		}
		if j-i >= 3 {
			if tb, ok := tryBand(vRows[i:j]); ok {
				tables = append(tables, tb)
			} else if j-i >= 6 {
				// If two different borderless tables were adjacent vertically,
				// split at the largest internal vertical gap and try each half.
				bestSplit := -1
				bestGap := 0.0
				for k := i + 3; k <= j-3; k++ {
					g := vRows[k].baseY - vRows[k-1].baseY
					if g > bestGap {
						bestGap = g
						bestSplit = k
					}
				}
				if bestSplit > 0 {
					if tb1, ok := tryBand(vRows[i:bestSplit]); ok {
						tables = append(tables, tb1)
					}
					if tb2, ok := tryBand(vRows[bestSplit:j]); ok {
						tables = append(tables, tb2)
					}
				}
			}
		}
		i = j
	}

	return tables
}

// detectScannedFormFields identifies fillable horizontal blank underlines,
// empty bordered input boxes, and small square checkboxes on a scanned page.
func detectScannedFormFields(img *image.NRGBA, lines []convLine, sl *structuralLines,
	scaleX, scaleY, pageW, pageH float64) []detectedFormField {

	if sl == nil {
		return nil
	}
	var fields []detectedFormField
	usedNames := make(map[string]int)
	uniqueName := func(base, prefix string) string {
		s := sanitizeFieldName(base)
		if s == "" {
			s = prefix
		}
		cand := s
		for suffix := 2; usedNames[cand] > 0; suffix++ {
			cand = fmt.Sprintf("%s_%d", s, suffix)
		}
		usedNames[cand]++
		return cand
	}

	hasTextInRect := func(x0, y0, x1, y1 float64) bool {
		for _, l := range lines {
			if l.x1Pt > x0+2 && l.x0Pt < x1-2 && l.y1Pt > y0+2 && l.y0Pt < y1-2 {
				return true
			}
		}
		return false
	}

	nearestLabel := func(x0, y0, x1, y1 float64) string {
		best := ""
		bestDist := 180.0
		midY := 0.5 * (y0 + y1)
		for _, l := range lines {
			// Prefer label immediately to the left on the same row.
			lMidY := 0.5 * (l.y0Pt + l.y1Pt)
			if math.Abs(lMidY-midY) <= 14 && l.x1Pt <= x0+8 {
				d := x0 - l.x1Pt
				if d >= -8 && d < bestDist {
					bestDist = d
					best = linePlainText(l)
				}
			}
		}
		if best != "" {
			return best
		}
		// Secondary: label immediately to the right on the same row (common
		// for checkboxes like "[ ] I agree to the terms").
		bestDist = 180.0
		for _, l := range lines {
			lMidY := 0.5 * (l.y0Pt + l.y1Pt)
			if math.Abs(lMidY-midY) <= 14 && l.x0Pt >= x1-4 {
				d := l.x0Pt - x1
				if d >= -4 && d < bestDist {
					bestDist = d
					best = linePlainText(l)
				}
			}
		}
		if best != "" {
			return best
		}
		// Fallback: label immediately above.
		for _, l := range lines {
			if l.x0Pt <= x0+40 && l.x1Pt >= x0-10 && l.y1Pt <= y0+4 && (y0-l.y1Pt) < 22 {
				return linePlainText(l)
			}
		}
		return ""
	}

	// 1. Detect closed rectangular boxes formed by pairs of H and V rules.
	type rectBox struct{ x0, y0, x1, y1 float64 }
	var boxes []rectBox
	const tolPx = 8
	for i := 0; i < len(sl.hLines); i++ {
		top := sl.hLines[i]
		for j := i + 1; j < len(sl.hLines); j++ {
			bot := sl.hLines[j]
			if bot.y0 <= top.y1 {
				continue
			}
			// Must align horizontally.
			if absInt(top.x0-bot.x0) > tolPx || absInt(top.x1-bot.x1) > tolPx {
				continue
			}
			hPt := float64(bot.y0-top.y0) * scaleY
			wPt := float64(top.x1-top.x0) * scaleX
			if hPt < 7 || hPt > 42 || wPt < 7 {
				continue
			}
			// Verify left and right vertical edges exist.
			hasL, hasR := false, false
			for _, vl := range sl.vLines {
				if vl.y0 <= top.y0+tolPx && vl.y1 >= bot.y1-tolPx {
					if absInt(vl.x0-top.x0) <= tolPx {
						hasL = true
					}
					if absInt(vl.x1-top.x1) <= tolPx {
						hasR = true
					}
				}
			}
			if !hasL || !hasR {
				continue
			}
			rb := rectBox{
				x0: float64(top.x0) * scaleX,
				y0: float64(top.y0) * scaleY,
				x1: float64(top.x1) * scaleX,
				y1: float64(bot.y1) * scaleY,
			}
			boxes = append(boxes, rb)
		}
	}

	for _, b := range boxes {
		wPt, hPt := b.x1-b.x0, b.y1-b.y0
		aspect := wPt / math.Max(1, hPt)
		if wPt >= 7 && wPt <= 21 && hPt >= 7 && hPt <= 21 && aspect >= 0.75 && aspect <= 1.35 {
			// Checkbox! Measure interior ink to detect pre-checked box.
			checked := checkboxHasMark(img, b.x0/scaleX, b.y0/scaleY, b.x1/scaleX, b.y1/scaleY)
			label := nearestLabel(b.x0, b.y0, b.x1, b.y1)
			fields = append(fields, detectedFormField{
				name:     uniqueName(label, "checkbox"),
				kind:     "checkbox",
				x:        b.x0,
				y:        b.y0,
				w:        wPt,
				h:        hPt,
				selected: checked,
			})
		} else if wPt >= 38 && hPt >= 12 && hPt <= 42 && !hasTextInRect(b.x0, b.y0, b.x1, b.y1) {
			label := nearestLabel(b.x0, b.y0, b.x1, b.y1)
			fields = append(fields, detectedFormField{
				name: uniqueName(label, "field"),
				kind: "text",
				x:    b.x0 + 2,
				y:    b.y0 + 1,
				w:    wPt - 4,
				h:    hPt - 2,
			})
		}
	}

	overlapsExisting := func(x0, y0, x1, y1 float64) bool {
		for _, f := range fields {
			if f.x+f.w > x0 && f.x < x1 && f.y+f.h > y0 && f.y < y1 {
				return true
			}
		}
		return false
	}

	// 1b. Direct resolution-independent closed-square checkbox detection on
	// img. Global detectStructuralLines uses minHLen = max(24, w/28) (~21pt on
	// A4/Letter) to avoid protecting letter strokes during inpainting, which
	// excludes 8-20pt checkboxes; detectScannedCheckboxes finds them directly
	// at any page size and DPI.
	for _, cb := range detectScannedCheckboxes(img, lines, scaleX, scaleY) {
		if overlapsExisting(cb.x0, cb.y0, cb.x1, cb.y1) {
			continue
		}
		wPt, hPt := cb.x1-cb.x0, cb.y1-cb.y0
		checked := checkboxHasMark(img, cb.x0/scaleX, cb.y0/scaleY, cb.x1/scaleX, cb.y1/scaleY)
		label := nearestLabel(cb.x0, cb.y0, cb.x1, cb.y1)
		fields = append(fields, detectedFormField{
			name:     uniqueName(label, "checkbox"),
			kind:     "checkbox",
			x:        cb.x0,
			y:        cb.y0,
			w:        wPt,
			h:        hPt,
			selected: checked,
		})
	}

	// 2. Detect fill-in horizontal underlines preceded by a label on the left
	// (e.g. "Name: _______________________") with empty space above the line.
	for _, hl := range sl.hLines {
		x0 := float64(hl.x0) * scaleX
		x1 := float64(hl.x1) * scaleX
		yLine := float64(hl.y0) * scaleY
		wPt := x1 - x0
		if wPt < 40 || wPt > pageW*0.78 || yLine < 18 || yLine > pageH-6 {
			continue
		}
		const fieldH = 16.0
		y0 := yLine - fieldH
		if hasTextInRect(x0, y0, x1, yLine-1) || overlapsExisting(x0, y0, x1, yLine) {
			continue
		}
		// Require a nearby text label directly to the left on the same row so
		// decorative page dividers are never mistaken for form blanks!
		label := ""
		for _, l := range lines {
			if math.Abs(l.baselinePt-yLine) <= 8 && l.x1Pt <= x0+8 && x0-l.x1Pt <= 24 {
				label = linePlainText(l)
				break
			}
		}
		if label == "" {
			continue
		}
		fields = append(fields, detectedFormField{
			name: uniqueName(label, "field"),
			kind: "text",
			x:    x0,
			y:    y0,
			w:    wPt,
			h:    fieldH,
		})
	}
	return fields
}

type formRectBox struct{ x0, y0, x1, y1 float64 }

// detectScannedCheckboxes locates crisp closed square checkbox outlines
// (7..21pt) directly in img independent of page width or DPI, without altering
// the global structural-line inpainting mask.
func detectScannedCheckboxes(img *image.NRGBA, lines []convLine, scaleX, scaleY float64) []formRectBox {
	if img == nil || scaleX <= 0 || scaleY <= 0 {
		return nil
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w < 24 || h < 24 {
		return nil
	}
	bg := estimatePaperBackground(img)
	const contrastSq = 28 * 28

	minWPx := max(8, int(math.Floor(6.5/scaleX)))
	maxWPx := int(math.Ceil(22.0 / scaleX))
	maxThick := max(4, min(10, int(math.Ceil(2.8/math.Min(scaleX, scaleY)))))
	tolPx := max(3, int(math.Ceil(2.5/math.Min(scaleX, scaleY))))
	// Inner thin horizontal segment between left & right vertical strokes can be
	// up to 2*maxThick narrower than the full outer box width.
	minInnerRun := max(4, minWPx-2*maxThick)
	if maxWPx < minWPx {
		return nil
	}

	pix := img.Pix
	stride := img.Stride
	isNonBg := func(x, y int) bool {
		if x < 0 || y < 0 || x >= w || y >= h {
			return false
		}
		o := y*stride + x*4
		return colorDistSq(pix[o], pix[o+1], pix[o+2], bg[0], bg[1], bg[2]) >= contrastSq
	}
	differs := func(x1, y1, x2, y2 int) bool {
		o1 := y1*stride + x1*4
		o2 := y2*stride + x2*4
		return colorDistSq(pix[o1], pix[o1+1], pix[o1+2], pix[o2], pix[o2+1], pix[o2+2]) >= contrastSq
	}

	type hSeg struct{ x0, x1, y int }
	var segs []hSeg
	for y := 1; y < h-1; y++ {
		runStart := -1
		for x := 0; x <= w; x++ {
			ok := false
			if x < w && isNonBg(x, y) {
				up, dn := 0, 0
				for k := 1; k <= maxThick && y-k >= 0; k++ {
					if differs(x, y, x, y-k) {
						up = k
						break
					}
				}
				for k := 1; k <= maxThick && y+k < h; k++ {
					if differs(x, y, x, y+k) {
						dn = k
						break
					}
				}
				if up > 0 && dn > 0 && up+dn-1 <= maxThick {
					ok = true
				}
			}
			if ok {
				if runStart < 0 {
					runStart = x
				}
			} else if runStart >= 0 {
				runEnd := x - 1
				if runEnd-runStart+1 >= minInnerRun && runEnd-runStart+1 <= maxWPx+4 {
					// Extend slightly into the corner intersections with the
					// left/right vertical borders so [a..b] reflects outer box width.
					a, b := runStart, runEnd
					for step := 0; step < maxThick && a > 0 && isNonBg(a-1, y); step++ {
						a--
					}
					for step := 0; step < maxThick && b+1 < w && isNonBg(b+1, y); step++ {
						b++
					}
					extW := b - a + 1
					if extW >= minWPx && extW <= maxWPx+2 {
						segs = append(segs, hSeg{x0: a, x1: b, y: y})
					}
				}
				runStart = -1
			}
		}
	}
	if len(segs) < 2 {
		return nil
	}

	// Merge vertically adjacent runs belonging to the same horizontal border edge.
	type hEdge struct{ x0, x1, y0, y1 int }
	var edges []hEdge
	for _, s := range segs {
		merged := false
		for i := len(edges) - 1; i >= 0; i-- {
			e := &edges[i]
			if s.y-e.y1 > 2 {
				if s.y-e.y1 > maxThick+4 {
					break
				}
				continue
			}
			if absInt(s.x0-e.x0) <= tolPx && absInt(s.x1-e.x1) <= tolPx && s.y-e.y0+1 <= maxThick+2 {
				if s.x0 < e.x0 {
					e.x0 = s.x0
				}
				if s.x1 > e.x1 {
					e.x1 = s.x1
				}
				if s.y > e.y1 {
					e.y1 = s.y
				}
				merged = true
				break
			}
		}
		if !merged {
			edges = append(edges, hEdge{x0: s.x0, x1: s.x1, y0: s.y, y1: s.y})
		}
	}

	hasCornerInk := func(cx0, cy0, cx1, cy1 int) bool {
		for y := max(0, cy0); y <= min(h-1, cy1); y++ {
			for x := max(0, cx0); x <= min(w-1, cx1); x++ {
				if isNonBg(x, y) {
					return true
				}
			}
		}
		return false
	}

	var out []formRectBox
	for i := 0; i < len(edges); i++ {
		top := edges[i]
		for j := i + 1; j < len(edges); j++ {
			bot := edges[j]
			if bot.y0 <= top.y1+2 {
				continue
			}
			if bot.y1-top.y0 > int(math.Ceil(23.0/scaleY)) {
				break
			}
			if absInt(top.x0-bot.x0) > tolPx || absInt(top.x1-bot.x1) > tolPx {
				continue
			}
			bx0 := min(top.x0, bot.x0)
			bx1 := max(top.x1, bot.x1)
			by0 := top.y0
			by1 := bot.y1
			bw := bx1 - bx0 + 1
			bh := by1 - by0 + 1
			wPt := float64(bw) * scaleX
			hPt := float64(bh) * scaleY
			aspect := wPt / math.Max(1, hPt)
			if wPt < 7 || wPt > 21 || hPt < 7 || hPt > 21 || aspect < 0.75 || aspect > 1.35 {
				continue
			}

			// Verify all 4 borders are crisp continuous strokes.
			band := min(maxThick, max(2, min(bw, bh)/4))
			topHits, botHits := 0, 0
			for x := bx0; x <= bx1; x++ {
				for y := by0; y <= min(by1, by0+band); y++ {
					if isNonBg(x, y) {
						topHits++
						break
					}
				}
				for y := max(by0, by1-band); y <= by1; y++ {
					if isNonBg(x, y) {
						botHits++
						break
					}
				}
			}
			if topHits*5 < bw*4 || botHits*5 < bw*4 {
				continue
			}

			leftHits, rightHits := 0, 0
			for y := by0; y <= by1; y++ {
				for x := bx0; x <= min(bx1, bx0+band); x++ {
					if isNonBg(x, y) {
						leftHits++
						break
					}
				}
				for x := max(bx0, bx1-band); x <= bx1; x++ {
					if isNonBg(x, y) {
						rightHits++
						break
					}
				}
			}
			if leftHits*5 < bh*4 || rightHits*5 < bh*4 {
				continue
			}

			// Require all 4 square corners to contain ink (rejects round "O"/"0").
			cPad := min(2, band)
			if !hasCornerInk(bx0, by0, bx0+cPad, by0+cPad) ||
				!hasCornerInk(bx1-cPad, by0, bx1, by0+cPad) ||
				!hasCornerInk(bx0, by1-cPad, bx0+cPad, by1) ||
				!hasCornerInk(bx1-cPad, by1-cPad, bx1, by1) {
				continue
			}

			// Verify clean outer margin around the square (rejects dense text/table cells).
			margin := max(2, band/2)
			bgOut := func(x0, y0, x1, y1 int) bool {
				tot, clean := 0, 0
				for y := max(0, y0); y <= min(h-1, y1); y++ {
					for x := max(0, x0); x <= min(w-1, x1); x++ {
						tot++
						if !isNonBg(x, y) {
							clean++
						}
					}
				}
				return tot == 0 || clean*100 >= tot*65
			}
			if !bgOut(bx0, by0-margin-1, bx1, by0-margin) ||
				!bgOut(bx0, by1+margin, bx1, by1+margin+1) ||
				!bgOut(bx0-margin-1, by0, bx0-margin, by1) ||
				!bgOut(bx1+margin, by0, bx1+margin+1, by1) {
				continue
			}

			// Reject solid filled black square bullets (interior >= 85% dark).
			if checkboxCoreDarkFrac(img, float64(bx0), float64(by0), float64(bx1), float64(by1)) >= 0.85 {
				continue
			}

			cand := formRectBox{
				x0: float64(bx0) * scaleX,
				y0: float64(by0) * scaleY,
				x1: float64(bx1+1) * scaleX,
				y1: float64(by1+1) * scaleY,
			}

			// Reject if overlapping multi-character text lines.
			hitsWord := false
			for _, l := range lines {
				if l.x1Pt > cand.x0+1 && l.x0Pt < cand.x1-1 && l.y1Pt > cand.y0+1 && l.y0Pt < cand.y1-1 {
					if len([]rune(strings.TrimSpace(linePlainText(l)))) >= 2 {
						hitsWord = true
						break
					}
				}
			}
			if hitsWord {
				continue
			}

			dup := false
			for _, prev := range out {
				if prev.x1 > cand.x0 && prev.x0 < cand.x1 && prev.y1 > cand.y0 && prev.y0 < cand.y1 {
					dup = true
					break
				}
			}
			if !dup {
				out = append(out, cand)
			}
		}
	}
	return out
}

func checkboxCoreDarkFrac(img *image.NRGBA, x0, y0, x1, y1 float64) float64 {
	if img == nil {
		return 0
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	dx := (x1 - x0) * 0.25
	dy := (y1 - y0) * 0.25
	ix0 := max(0, int(math.Round(x0+dx)))
	iy0 := max(0, int(math.Round(y0+dy)))
	ix1 := min(w-1, int(math.Round(x1-dx)))
	iy1 := min(h-1, int(math.Round(y1-dy)))
	if ix1 <= ix0 || iy1 <= iy0 {
		return 0
	}
	dark, total := 0, 0
	for y := iy0; y <= iy1; y++ {
		for x := ix0; x <= ix1; x++ {
			o := y*img.Stride + x*4
			lum := 0.299*float64(img.Pix[o]) + 0.587*float64(img.Pix[o+1]) + 0.114*float64(img.Pix[o+2])
			total++
			if lum < 160 {
				dark++
			}
		}
	}
	if total == 0 {
		return 0
	}
	return float64(dark) / float64(total)
}

func checkboxHasMark(img *image.NRGBA, x0, y0, x1, y1 float64) bool {
	return checkboxCoreDarkFrac(img, x0, y0, x1, y1) >= 0.14
}

func linePlainText(l convLine) string {
	out := ""
	for _, s := range l.spans {
		out = joinSpanWords(out, s.text)
	}
	return strings.TrimSpace(out)
}

func sanitizeFieldName(s string) string {
	var b strings.Builder
	prevUnderscore := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevUnderscore = false
		} else if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
		if b.Len() >= 32 {
			break
		}
	}
	return strings.Trim(b.String(), "_")
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// gapHoldsText reports whether the gap [x0,x1) x [y0,y1] of img holds text:
// ink in at least a quarter of its columns, and in no fewer than half a
// line height of them. A gutter is blank, or crossed by a speck.
func gapHoldsText(img *image.NRGBA, x0, x1, y0, y1 int, lineH float64) bool {
	if img == nil {
		return false
	}
	b := img.Bounds()
	x0, x1 = max(x0, b.Min.X), min(x1, b.Max.X)
	y0, y1 = max(y0, b.Min.Y), min(y1, b.Max.Y-1)
	if x1 <= x0 || y1 < y0 {
		return false
	}
	inked := 0
	for x := x0; x < x1; x++ {
		for y := y0; y <= y1; y++ {
			o := img.PixOffset(x, y)
			p := img.Pix[o : o+3 : o+3]
			if int(p[0])*299+int(p[1])*587+int(p[2])*114 < 110*1000 {
				inked++
				break
			}
		}
	}
	return inked*4 >= x1-x0 && float64(inked) >= lineH*0.5
}

// pageProportionalStyle returns the serif class and typeface most of the
// page's proportional (not monospace) words have.
func pageProportionalStyle(lines []convLine) (serif bool, face string) {
	type cls struct {
		serif bool
		face  string
	}
	count := map[cls]int{}
	for _, ln := range lines {
		for _, w := range ln.words {
			if !w.style.mono {
				count[cls{w.style.serif, w.style.face}] += len(w.text)
			}
		}
	}
	best, bestN := cls{}, 0
	for c, n := range count {
		if n > bestN || (n == bestN && (c.face < best.face || (c.face == best.face && !c.serif && best.serif))) {
			best, bestN = c, n
		}
	}
	return best.serif, best.face
}
