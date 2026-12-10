package gopdf

import (
	"context"
	"image"
	"math"
	"sort"
	"strings"
	"unicode"
)

// Full-page vertical CJK (tategaki) layout detection & right-to-left column
// reconstruction, plus arbitrary-angle (~15..75 deg / -75..-15 deg) diagonal
// text cluster detection, upright rotation, and OCR.

// ConvertedDiagonalText is a structured, JSON-serializable angled text run
// (such as a diagonal stamp, watermark, diagram label, or rotated callout)
// detected outside axis-aligned horizontal page text.
type ConvertedDiagonalText struct {
	Text       string  `json:"text"`
	AngleDeg   float64 `json:"angle_deg"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	FontSize   float64 `json:"font_size"`
	Confidence float64 `json:"confidence"`
}

func isVerticalCJKRune(r rune) bool {
	return isCJKIdeographOrKana(r) ||
		unicode.Is(unicode.Hangul, r) ||
		unicode.Is(unicode.Bopomofo, r) ||
		(r >= 0xFE10 && r <= 0xFE1F) || // Vertical Forms
		(r >= 0xFE30 && r <= 0xFE4F) // CJK Compatibility Forms
}

func vWordText(w analyzedWord) string {
	if s := strings.TrimSpace(w.text); s != "" {
		return s
	}
	return cleanOCRText(w.raw.Text)
}

func vWordBounds(w analyzedWord) (x0, y0, x1, y1 int) {
	if w.inkX1 > w.inkX0 || w.inkY1 > w.inkY0 {
		return w.inkX0, w.inkY0, w.inkX1, w.inkY1
	}
	x0, y0 = w.raw.X, w.raw.Y
	x1 = x0 + max(1, w.raw.W) - 1
	y1 = y0 + max(1, w.raw.H) - 1
	return x0, y0, x1, y1
}

// detectVerticalCJKLayout reports whether words form a full-page vertical CJK
// (tategaki) layout: top-to-bottom columns ordered right-to-left. It requires a
// CJK rune fraction >= 0.45 and vertical neighbor proximity / vertical token
// alignment strictly exceeding horizontal word runs.
func detectVerticalCJKLayout(words []analyzedWord) bool {
	if len(words) < 3 {
		return false
	}

	type box struct {
		x0, y0, x1, y1 int
		bw, bh         int
		cx, cy         float64
		runes          int
	}

	boxes := make([]box, 0, len(words))
	cjkRunes := 0
	totalRunes := 0
	tallMulti := 0
	wideMulti := 0
	var minDims []float64

	for _, w := range words {
		txt := vWordText(w)
		if txt == "" {
			continue
		}
		x0, y0, x1, y1 := vWordBounds(w)
		bw := x1 - x0 + 1
		bh := y1 - y0 + 1
		if bw <= 0 || bh <= 0 {
			continue
		}
		rCount := 0
		for _, r := range txt {
			if unicode.IsSpace(r) {
				continue
			}
			rCount++
			totalRunes++
			if isVerticalCJKRune(r) {
				cjkRunes++
			}
		}
		if rCount == 0 {
			continue
		}
		if rCount >= 2 {
			if float64(bh) >= float64(bw)*1.35 {
				tallMulti++
			} else if float64(bw) >= float64(bh)*1.35 {
				wideMulti++
			}
		}
		minDims = append(minDims, float64(min(bw, bh)))
		boxes = append(boxes, box{
			x0: x0, y0: y0, x1: x1, y1: y1,
			bw: bw, bh: bh,
			cx:    0.5 * float64(x0+x1),
			cy:    0.5 * float64(y0+y1),
			runes: rCount,
		})
	}

	if len(boxes) < 3 || totalRunes < 4 {
		return false
	}
	if float64(cjkRunes)/float64(totalRunes) < 0.45 {
		return false
	}

	charSize := medianFloat(minDims)
	if charSize < 4 {
		charSize = 4
	}

	// Compare nearest vertical (column-aligned) neighbor gap vs nearest
	// horizontal (row-aligned) neighbor gap for every word/glyph box.
	vertPrefer := 0
	horizPrefer := 0
	vertLinks := 0
	horizLinks := 0

	for i, a := range boxes {
		bestVert := math.Inf(1)
		bestHoriz := math.Inf(1)

		for j, b := range boxes {
			if i == j {
				continue
			}
			minW := float64(min(a.bw, b.bw))
			maxW := float64(max(a.bw, b.bw))
			minH := float64(min(a.bh, b.bh))
			maxH := float64(max(a.bh, b.bh))

			// Vertical neighbor check (above or below in the same column).
			ovX := float64(min(a.x1, b.x1) - max(a.x0, b.x0) + 1)
			if ovX >= 0.40*minW || math.Abs(a.cx-b.cx) <= 0.55*maxW {
				var gapY float64
				if b.y0 >= a.y0 {
					gapY = float64(b.y0 - a.y1)
				} else {
					gapY = float64(a.y0 - b.y1)
				}
				maxVGap := math.Max(1.8*math.Max(maxH, charSize), 12)
				if gapY >= -0.35*minH && gapY <= maxVGap {
					d := math.Max(0, gapY)
					if d < bestVert {
						bestVert = d
					}
				}
			}

			// Horizontal neighbor check (left or right on the same line).
			ovY := float64(min(a.y1, b.y1) - max(a.y0, b.y0) + 1)
			if ovY >= 0.40*minH || math.Abs(a.cy-b.cy) <= 0.55*maxH {
				var gapX float64
				if b.x0 >= a.x0 {
					gapX = float64(b.x0 - a.x1)
				} else {
					gapX = float64(a.x0 - b.x1)
				}
				maxHGap := math.Max(1.8*math.Max(maxW, charSize), 12)
				if gapX >= -0.35*minW && gapX <= maxHGap {
					d := math.Max(0, gapX)
					if d < bestHoriz {
						bestHoriz = d
					}
				}
			}
		}

		hasV := !math.IsInf(bestVert, 1)
		hasH := !math.IsInf(bestHoriz, 1)
		if hasV && bestVert <= 1.25*charSize {
			vertLinks++
		}
		if hasH && bestHoriz <= 1.25*charSize {
			horizLinks++
		}
		switch {
		case hasV && (!hasH || bestVert+1.0 < bestHoriz):
			vertPrefer++
		case hasH && (!hasV || bestHoriz+1.0 < bestVert):
			horizPrefer++
		}
	}

	// Reject clearly horizontal multi-char CJK lines.
	if wideMulti > tallMulti && horizPrefer >= vertPrefer {
		return false
	}
	if vertPrefer > horizPrefer && vertLinks >= 2 {
		return true
	}
	// Multi-character tall vertical word/column boxes (e.g. jpn_vert / chi_*_vert).
	if tallMulti >= 2 && tallMulti > wideMulti*2 && horizLinks <= vertLinks {
		return true
	}
	return false
}

// buildVerticalCJKColumns groups vertical CJK words into clean top-to-bottom
// columns ordered right-to-left (standard tategaki reading order), returning
// one convParagraph per column with top-to-bottom convLine entries.
func buildVerticalCJKColumns(words []analyzedWord, scaleX, scaleY float64) []convParagraph {
	if len(words) == 0 {
		return nil
	}
	if scaleX <= 0 {
		scaleX = 1.0
	}
	if scaleY <= 0 {
		scaleY = 1.0
	}

	type vItem struct {
		aw             analyzedWord
		txt            string
		x0, y0, x1, y1 int
		bw, bh         int
		cx             float64
	}

	items := make([]vItem, 0, len(words))
	var widths []float64
	for _, w := range words {
		txt := vWordText(w)
		if txt == "" {
			continue
		}
		x0, y0, x1, y1 := vWordBounds(w)
		bw := x1 - x0 + 1
		bh := y1 - y0 + 1
		if bw <= 0 || bh <= 0 {
			continue
		}
		items = append(items, vItem{
			aw: w, txt: txt,
			x0: x0, y0: y0, x1: x1, y1: y1,
			bw: bw, bh: bh,
			cx: 0.5 * float64(x0+x1),
		})
		widths = append(widths, float64(bw))
	}
	if len(items) == 0 {
		return nil
	}

	medColW := medianFloat(widths)
	if medColW < 4 {
		medColW = 4
	}

	// Sort right-to-left first (descending cx), then top-to-bottom so adjacent
	// glyphs in the same vertical column cluster cleanly together.
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].cx != items[j].cx {
			return items[i].cx > items[j].cx
		}
		return items[i].y0 < items[j].y0
	})

	type vCol struct {
		items      []vItem
		sumCX      float64
		minX, maxX int
		minY, maxY int
		sumW       float64
	}

	var cols []vCol
	for _, it := range items {
		bestCol := -1
		bestDist := math.Inf(1)
		for ci := range cols {
			c := &cols[ci]
			meanCX := c.sumCX / float64(len(c.items))
			avgW := c.sumW / float64(len(c.items))
			tol := math.Max(0.60*math.Max(avgW, float64(it.bw)), 0.55*medColW)
			dx := math.Abs(it.cx - meanCX)

			ovX := float64(min(c.maxX, it.x1) - max(c.minX, it.x0) + 1)
			minSpan := float64(min(c.maxX-c.minX+1, it.bw))
			mergedW := float64(max(c.maxX, it.x1) - min(c.minX, it.x0) + 1)

			if (dx <= tol || (ovX >= 0.40*minSpan && mergedW <= 1.9*medColW)) && dx < bestDist {
				bestDist = dx
				bestCol = ci
			}
		}
		if bestCol >= 0 {
			c := &cols[bestCol]
			c.items = append(c.items, it)
			c.sumCX += it.cx
			c.sumW += float64(it.bw)
			if it.x0 < c.minX {
				c.minX = it.x0
			}
			if it.x1 > c.maxX {
				c.maxX = it.x1
			}
			if it.y0 < c.minY {
				c.minY = it.y0
			}
			if it.y1 > c.maxY {
				c.maxY = it.y1
			}
		} else {
			cols = append(cols, vCol{
				items: []vItem{it},
				sumCX: it.cx,
				sumW:  float64(it.bw),
				minX:  it.x0, maxX: it.x1,
				minY: it.y0, maxY: it.y1,
			})
		}
	}

	// Enforce strict right-to-left column reading order (highest meanCX first).
	sort.SliceStable(cols, func(i, j int) bool {
		mi := cols[i].sumCX / float64(len(cols[i].items))
		mj := cols[j].sumCX / float64(len(cols[j].items))
		if math.Abs(mi-mj) > 1e-6 {
			return mi > mj
		}
		return cols[i].minY < cols[j].minY
	})

	paragraphs := make([]convParagraph, 0, len(cols))
	for colIdx, c := range cols {
		// Sort entries strictly top-to-bottom within each vertical column.
		sort.SliceStable(c.items, func(i, j int) bool {
			if c.items[i].y0 != c.items[j].y0 {
				return c.items[i].y0 < c.items[j].y0
			}
			return c.items[i].x0 > c.items[j].x0
		})

		lines := make([]convLine, 0, len(c.items))
		fontSizes := make([]float64, 0, len(c.items))
		for _, it := range c.items {
			x0Pt := float64(it.x0) * scaleX
			x1Pt := float64(it.x1+1) * scaleX
			y0Pt := float64(it.y0) * scaleY
			y1Pt := float64(it.y1+1) * scaleY
			wPt := x1Pt - x0Pt
			hPt := y1Pt - y0Pt

			runes := []rune(it.txt)
			nRunes := len(runes)
			emPt := 0.5 * (wPt + hPt)
			isTallMulti := nRunes >= 2 && hPt > wPt*1.3
			if isTallMulti {
				emPt = math.Min(wPt, hPt/float64(nRunes))
			} else if it.aw.raw.PointSize > 0 {
				emPt = it.aw.raw.PointSize
			}
			fontSizePt := math.Round(emPt*2) / 2
			if fontSizePt < 4 {
				fontSizePt = 4
			} else if fontSizePt > 144 {
				fontSizePt = 144
			}

			fg := it.aw.fg
			if isTallMulti {
				stepY := hPt / float64(nRunes)
				for ri, r := range runes {
					ry0 := y0Pt + float64(ri)*stepY
					ry1 := y0Pt + float64(ri+1)*stepY
					ch := string(r)
					awCopy := it.aw
					awCopy.text = ch
					awCopy.raw.Text = ch
					subY0 := it.y0 + int(math.Floor(float64(ri)*float64(it.bh)/float64(nRunes)))
					subY1 := it.y0 + int(math.Ceil(float64(ri+1)*float64(it.bh)/float64(nRunes))) - 1
					if subY1 < subY0 {
						subY1 = subY0
					}
					if subY1 > it.y1 {
						subY1 = it.y1
					}
					awCopy.inkY0 = subY0
					awCopy.inkY1 = subY1
					awCopy.raw.Y = subY0
					awCopy.raw.H = subY1 - subY0 + 1
					cl := convLine{
						words: []analyzedWord{awCopy},
						spans: []convSpan{{
							text:  ch,
							style: it.aw.style,
							color: fg,
							x0Pt:  x0Pt,
							x1Pt:  x1Pt,
						}},
						x0Pt:       x0Pt,
						x1Pt:       x1Pt,
						y0Pt:       ry0,
						y1Pt:       ry1,
						baselinePt: ry1 - 0.12*stepY,
						fontSizePt: fontSizePt,
						dominant:   it.aw.style,
						blockID:    colIdx + 1,
						parID:      colIdx + 1,
					}
					fontSizes = append(fontSizes, fontSizePt)
					lines = append(lines, cl)
				}
				continue
			}

			fontSizes = append(fontSizes, fontSizePt)
			awCopy := it.aw
			awCopy.text = it.txt
			cl := convLine{
				words: []analyzedWord{awCopy},
				spans: []convSpan{{
					text:  it.txt,
					style: it.aw.style,
					color: fg,
					x0Pt:  x0Pt,
					x1Pt:  x1Pt,
				}},
				x0Pt:       x0Pt,
				x1Pt:       x1Pt,
				y0Pt:       y0Pt,
				y1Pt:       y1Pt,
				baselinePt: y1Pt - 0.12*hPt,
				fontSizePt: fontSizePt,
				dominant:   it.aw.style,
				blockID:    colIdx + 1,
				parID:      colIdx + 1,
			}
			lines = append(lines, cl)
		}

		parFontSize := medianFloat(fontSizes)
		var pitches []float64
		for i := 1; i < len(lines); i++ {
			if p := lines[i].y0Pt - lines[i-1].y0Pt; p > 0 {
				pitches = append(pitches, p)
			}
		}
		lineHeightPt := parFontSize * 1.15
		if len(pitches) > 0 {
			lineHeightPt = math.Max(parFontSize, medianFloat(pitches))
		}

		paragraphs = append(paragraphs, convParagraph{
			lines:        lines,
			xPt:          float64(c.minX) * scaleX,
			rightPt:      float64(c.maxX+1) * scaleX,
			yPt:          lines[0].baselinePt,
			fontSizePt:   parFontSize,
			lineHeightPt: lineHeightPt,
			align:        AlignLeft,
			role:         "P",
		})
	}
	return paragraphs
}

// ============================================================================
// Arbitrary-Angle Diagonal Text Detection & OCR (~15..75 deg / -75..-15 deg)
// ============================================================================

type diagCandidate struct {
	minX, minY int
	maxX, maxY int
	cx, cy     float64
	angleDeg   float64 // mathematical CCW angle: +45 = bottom-left to top-right, -45 = top-left to bottom-right
	lenU, lenV float64
	inkCount   int
}

const maxDiagonalCandidates = 6

// detectDiagonalTextContext locates non-axis-aligned (~15..75 deg or
// -75..-15 deg) dark ink clusters outside existingWords via connected-component
// clustering and 2nd-moment PCA orientation, crops and rotates each cluster
// upright, runs OCR via engine, and returns recognized diagonal text items with
// their original angle and top-left page-point bounding box.
func detectDiagonalTextContext(
	ctx context.Context,
	img *image.NRGBA,
	existingWords []analyzedWord,
	engine OCREngine,
	pageW, pageH float64,
	minConf float64,
) []ConvertedDiagonalText {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || img == nil || engine == nil || pageW <= 0 || pageH <= 0 {
		return nil
	}
	b := img.Bounds()
	imgW, imgH := b.Dx(), b.Dy()
	if imgW < 64 || imgH < 64 {
		return nil
	}

	effMinConf := minConf
	if effMinConf == 0 {
		effMinConf = 0.40
	} else if effMinConf < 0 {
		effMinConf = 0
	}

	bg := estimatePaperBackground(img)
	sl := detectStructuralLines(img, bg)
	cands, excluded := findDiagonalInkCandidates(img, bg, sl, existingWords)
	if len(cands) == 0 {
		return nil
	}

	scaleX := pageW / float64(imgW)
	scaleY := pageH / float64(imgH)
	bgLum := rgbLuminance(bg[0], bg[1], bg[2])
	minXOff := (b.Min.X - img.Rect.Min.X) * 4

	var results []ConvertedDiagonalText

	for _, cand := range cands {
		if ctx.Err() != nil {
			break
		}
		const pad = 6
		cx0 := max(0, cand.minX-pad)
		cy0 := max(0, cand.minY-pad)
		cx1 := min(imgW, cand.maxX+1+pad)
		cy1 := min(imgH, cand.maxY+1+pad)
		cw, ch := cx1-cx0, cy1-cy0
		if cw < 16 || ch < 16 {
			continue
		}

		// Copy crop into a square canvas centered on the cluster centroid so
		// arbitrary-angle rotation never clips corner glyphs, masking out any
		// overlapping horizontal body text or structural lines with bg.
		side := int(math.Ceil(math.Hypot(float64(cw), float64(ch)))) + 20
		sq := image.NewNRGBA(image.Rect(0, 0, side, side))
		for i := 0; i+3 < len(sq.Pix); i += 4 {
			sq.Pix[i] = bg[0]
			sq.Pix[i+1] = bg[1]
			sq.Pix[i+2] = bg[2]
			sq.Pix[i+3] = 255
		}
		offX := side/2 - int(math.Round(cand.cx-float64(cx0)))
		offY := side/2 - int(math.Round(cand.cy-float64(cy0)))

		for y := 0; y < ch; y++ {
			sy := cy0 + y
			dy := offY + y
			if dy < 0 || dy >= side {
				continue
			}
			sRow := (b.Min.Y+sy-img.Rect.Min.Y)*img.Stride + minXOff
			dRow := dy * sq.Stride
			exRow := sy * imgW
			for x := 0; x < cw; x++ {
				sx := cx0 + x
				dx := offX + x
				if dx < 0 || dx >= side || excluded[exRow+sx] {
					continue
				}
				so := sRow + sx*4
				do := dRow + dx*4
				sq.Pix[do] = img.Pix[so]
				sq.Pix[do+1] = img.Pix[so+1]
				sq.Pix[do+2] = img.Pix[so+2]
				sq.Pix[do+3] = 255
			}
		}

		// Rotate cluster upright: mathematical CCW angleDeg requires CW rotation
		// by +angleDeg to bring the baseline horizontal left-to-right.
		rot := rotateBilinear(sq, cand.angleDeg, bg)
		trimmed := trimAndPadRotatedCrop(rot, bg)
		if trimmed == nil {
			continue
		}

		// Upscale small rotated text crops cleanly for better OCR accuracy.
		ocrIn := trimmed
		ocrScale := 1.0
		if cand.lenV < 26 {
			ocrScale = 2.0
			ocrIn = upscaleForOCR(trimmed, ocrScale)
		}
		if bgLum < 100 {
			ocrIn = invertNRGBA(ocrIn)
		}

		words := runDiagonalCropOCR(ctx, engine, ocrIn)
		if ctx.Err() != nil {
			break
		}
		txt, conf, medWordH := aggregateDiagonalOCRWords(words, effMinConf)
		if txt == "" || countAlnumRunes(txt) < 2 {
			continue
		}

		// Estimate font size in page points from recognized upright glyph height.
		avgScale := 0.5 * (scaleX + scaleY)
		var fontSizePt float64
		if medWordH > 0 {
			fontSizePt = math.Round(((medWordH/ocrScale)/0.78*avgScale)*2) / 2
		} else {
			fontSizePt = math.Round((cand.lenV*avgScale/0.78)*2) / 2
		}
		if fontSizePt < 4 {
			fontSizePt = 4
		} else if fontSizePt > 144 {
			fontSizePt = 144
		}

		results = append(results, ConvertedDiagonalText{
			Text:       txt,
			AngleDeg:   math.Round(cand.angleDeg*10) / 10,
			X:          float64(cand.minX) * scaleX,
			Y:          float64(cand.minY) * scaleY,
			W:          float64(cand.maxX-cand.minX+1) * scaleX,
			H:          float64(cand.maxY-cand.minY+1) * scaleY,
			FontSize:   fontSizePt,
			Confidence: conf,
		})
	}

	sort.SliceStable(results, func(i, j int) bool {
		if math.Abs(results[i].Y-results[j].Y) > 4.0 {
			return results[i].Y < results[j].Y
		}
		return results[i].X < results[j].X
	})
	return results
}

// findDiagonalInkCandidates bins unmasked dark/contrasting ink pixels outside
// existingWords and structuralLines into a coarse grid, groups adjacent
// characters into clusters via proximity BFS, and evaluates exact pixel
// 2nd-moment PCA orientation to locate non-axis-aligned (~15..75 deg or
// -75..-15 deg) diagonal text candidates.
func findDiagonalInkCandidates(
	img *image.NRGBA,
	bg [3]uint8,
	sl *structuralLines,
	existingWords []analyzedWord,
) ([]diagCandidate, []bool) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	n := w * h

	// Build exclusion mask covering existing horizontal words (+3px pad) and
	// detected horizontal/vertical structural rules.
	excluded := make([]bool, n)
	for _, aw := range existingWords {
		x0, y0, x1, y1 := vWordBounds(aw)
		ex0 := max(0, x0-3)
		ey0 := max(0, y0-3)
		ex1 := min(w-1, x1+3)
		ey1 := min(h-1, y1+3)
		for y := ey0; y <= ey1; y++ {
			row := y * w
			for x := ex0; x <= ex1; x++ {
				excluded[row+x] = true
			}
		}
	}
	if sl != nil && sl.w == w && sl.h == h && len(sl.mask) == n {
		for i, prot := range sl.mask {
			if prot {
				excluded[i] = true
			}
		}
	}

	// Bin unmasked contrasting ink pixels into a coarse grid while accumulating
	// exact full-resolution 1st and 2nd spatial moments per cell.
	cell := max(4, min(10, min(w, h)/120))
	gw := (w + cell - 1) / cell
	gh := (h + cell - 1) / cell

	type momentCell struct {
		count        int
		minX, minY   int
		maxX, maxY   int
		sumX, sumY   float64
		sumXX, sumYY float64
		sumXY        float64
	}
	grid := make([]momentCell, gw*gh)

	const contrastSq = 36 * 36
	br, bgG, bb := bg[0], bg[1], bg[2]
	minXOff := (b.Min.X - img.Rect.Min.X) * 4

	for y := 0; y < h; y++ {
		sRow := (b.Min.Y+y-img.Rect.Min.Y)*img.Stride + minXOff
		exRow := y * w
		gRow := (y / cell) * gw
		fy := float64(y)
		for x := 0; x < w; x++ {
			if excluded[exRow+x] {
				continue
			}
			o := sRow + x*4
			if colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2], br, bgG, bb) < contrastSq {
				continue
			}
			c := &grid[gRow+x/cell]
			if c.count == 0 {
				c.minX, c.maxX = x, x
				c.minY, c.maxY = y, y
			} else {
				if x < c.minX {
					c.minX = x
				}
				if x > c.maxX {
					c.maxX = x
				}
				if y < c.minY {
					c.minY = y
				}
				if y > c.maxY {
					c.maxY = y
				}
			}
			fx := float64(x)
			c.count++
			c.sumX += fx
			c.sumY += fy
			c.sumXX += fx * fx
			c.sumYY += fy * fy
			c.sumXY += fx * fy
		}
	}

	// Connected-component BFS over occupied grid cells with a 2-cell bridge
	// radius so consecutive letters of a diagonal word/phrase unite cleanly.
	visited := make([]bool, gw*gh)
	queue := make([]int, 0, 128)
	var cands []diagCandidate

	for start := 0; start < gw*gh; start++ {
		if visited[start] || grid[start].count == 0 {
			continue
		}
		visited[start] = true
		queue = append(queue[:0], start)

		var (
			totalN       int
			sumX, sumY   float64
			sumXX, sumYY float64
			sumXY        float64
			minX, minY   = grid[start].minX, grid[start].minY
			maxX, maxY   = grid[start].maxX, grid[start].maxY
		)

		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			mc := grid[cur]
			totalN += mc.count
			sumX += mc.sumX
			sumY += mc.sumY
			sumXX += mc.sumXX
			sumYY += mc.sumYY
			sumXY += mc.sumXY
			if mc.minX < minX {
				minX = mc.minX
			}
			if mc.maxX > maxX {
				maxX = mc.maxX
			}
			if mc.minY < minY {
				minY = mc.minY
			}
			if mc.maxY > maxY {
				maxY = mc.maxY
			}

			cx, cy := cur%gw, cur/gw
			for dy := -2; dy <= 2; dy++ {
				ny := cy + dy
				if ny < 0 || ny >= gh {
					continue
				}
				for dx := -2; dx <= 2; dx++ {
					if dx == 0 && dy == 0 {
						continue
					}
					nx := cx + dx
					if nx < 0 || nx >= gw {
						continue
					}
					ni := ny*gw + nx
					if !visited[ni] && grid[ni].count > 0 {
						visited[ni] = true
						queue = append(queue, ni)
					}
				}
			}
		}

		if totalN < 45 {
			continue
		}

		// Exact 2nd-moment PCA covariance matrix on full-resolution ink pixels.
		invN := 1.0 / float64(totalN)
		mx := sumX * invN
		my := sumY * invN
		muXX := sumXX*invN - mx*mx
		muYY := sumYY*invN - my*my
		muXY := sumXY*invN - mx*my

		halfDiff := 0.5 * (muXX - muYY)
		disc := math.Hypot(halfDiff, muXY)
		traceHalf := 0.5 * (muXX + muYY)
		lam1 := traceHalf + disc
		lam2 := math.Max(0.5, traceHalf-disc)

		elongation := math.Sqrt(lam1 / lam2)
		if elongation < 1.8 {
			continue
		}

		// Image-space major axis angle (+x right, +y down) -> mathematical CCW
		// angleDeg = -imgAngleDeg so bottom-left-to-top-right is positive (+45)
		// and top-left-to-bottom-right is negative (-45).
		thetaImg := 0.5 * math.Atan2(2*muXY, muXX-muYY)
		angleDeg := -thetaImg * 180.0 / math.Pi
		absAngle := math.Abs(angleDeg)
		if absAngle < 15.0 || absAngle > 75.0 {
			continue
		}

		// Approximate oriented text-run length (major) and stroke height (minor)
		// from principal standard deviations (~3.46 * sigma covers a uniform box).
		lenU := 3.5 * math.Sqrt(lam1)
		lenV := 3.5 * math.Sqrt(lam2)
		if lenU < 36.0 || lenV < 7.5 {
			continue
		}

		// Reject solid filled diagonal stripes/bars (> 0.80 fill) and ultra-sparse noise (< 0.04).
		fillDensity := float64(totalN) / (lenU * lenV)
		if fillDensity < 0.04 || fillDensity > 0.80 {
			continue
		}

		cands = append(cands, diagCandidate{
			minX: minX, minY: minY,
			maxX: maxX, maxY: maxY,
			cx:       mx,
			cy:       my,
			angleDeg: angleDeg,
			lenU:     lenU,
			lenV:     lenV,
			inkCount: totalN,
		})
	}

	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].inkCount != cands[j].inkCount {
			return cands[i].inkCount > cands[j].inkCount
		}
		if cands[i].minY != cands[j].minY {
			return cands[i].minY < cands[j].minY
		}
		return cands[i].minX < cands[j].minX
	})
	if len(cands) > maxDiagonalCandidates {
		cands = cands[:maxDiagonalCandidates]
	}
	return cands, excluded
}

func trimAndPadRotatedCrop(rot *image.NRGBA, bg [3]uint8) *image.NRGBA {
	w, h := rot.Bounds().Dx(), rot.Bounds().Dy()
	const contrastSq = 30 * 30
	minX, minY := w, h
	maxX, maxY := -1, -1
	for y := 0; y < h; y++ {
		row := y * rot.Stride
		for x := 0; x < w; x++ {
			o := row + x*4
			if colorDistSq(rot.Pix[o], rot.Pix[o+1], rot.Pix[o+2], bg[0], bg[1], bg[2]) >= contrastSq {
				if x < minX {
					minX = x
				}
				if x > maxX {
					maxX = x
				}
				if y < minY {
					minY = y
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if maxX <= minX || maxY <= minY {
		return nil
	}
	tw := maxX - minX + 1
	th := maxY - minY + 1
	sub := image.NewNRGBA(image.Rect(0, 0, tw, th))
	for y := 0; y < th; y++ {
		so := (minY+y)*rot.Stride + minX*4
		do := y * sub.Stride
		copy(sub.Pix[do:do+tw*4], rot.Pix[so:so+tw*4])
	}
	pad := max(14, min(28, th/2))
	return padNRGBAWithBg(sub, pad, bg)
}

func runDiagonalCropOCR(ctx context.Context, engine OCREngine, crop *image.NRGBA) []OCRWord {
	if cr, ok := engine.(OCRCropRecognizer); ok {
		if words, err := cr.RecognizeCropContext(ctx, crop, 7); err == nil && len(words) > 0 {
			return words
		}
	}
	lay, err := recognizeLayoutContext(ctx, engine, crop)
	if err != nil || len(lay.Words) == 0 {
		return nil
	}
	out := make([]OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		out[i] = w.OCRWord
	}
	return out
}

func aggregateDiagonalOCRWords(words []OCRWord, minConf float64) (text string, meanConf, medHeight float64) {
	kept := make([]OCRWord, 0, len(words))
	for _, w := range words {
		t := cleanOCRText(w.Text)
		if t == "" || w.Confidence < minConf {
			continue
		}
		w.Text = t
		kept = append(kept, w)
	}
	if len(kept) == 0 {
		return "", 0, 0
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].X != kept[j].X {
			return kept[i].X < kept[j].X
		}
		return kept[i].Y < kept[j].Y
	})
	var confSum, wtSum float64
	hs := make([]float64, 0, len(kept))
	for _, w := range kept {
		text = joinSpanWords(text, w.Text)
		wt := float64(max(1, len([]rune(w.Text))))
		confSum += w.Confidence * wt
		wtSum += wt
		if w.H > 0 {
			hs = append(hs, float64(w.H))
		}
	}
	text = strings.TrimSpace(text)
	if wtSum > 0 {
		meanConf = confSum / wtSum
	}
	if len(hs) > 0 {
		medHeight = medianFloat(hs)
	}
	return text, meanConf, medHeight
}
