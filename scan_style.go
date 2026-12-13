package gopdf

import (
	"image"
	"math"
	"sort"
	"strings"
	"unicode"
)

// fontStyleKey identifies one of the 12 standard typographic slots
// (Sans/Serif/Mono x Regular/Bold/Italic/BoldItalic).
type fontStyleKey struct {
	serif  bool
	mono   bool
	bold   bool
	italic bool
	// face is the typeface family the page's scan matched for this
	// style's class (sans-serif or serif), "" for the default.
	face string
}

// analyzedWord pairs an OCR word with visual measurements extracted directly
// from the scanned page pixels.
type analyzedWord struct {
	raw OCRLayoutWord

	// Cleaned word text.
	text string

	// Tight pixel bounds of actual ink inside raw.X..raw.X+raw.W.
	inkX0, inkY0, inkX1, inkY1 int

	// Local background & foreground ink RGB sampled from the scan.
	bg         [3]uint8
	bgTop      [3]uint8
	bgBot      [3]uint8
	bgUniform  bool
	bgChecked  bool
	fg         Color
	fringeDist float64 // color distance threshold for inpainting fringe

	// Typography measurements.
	strokePx      float64
	strokeRatio   float64
	inkDensity    float64
	italicAsym    float64
	serifScore    float64
	hasDescender  bool
	hasCapOrAsc   bool
	allLowerShort bool
	alnumCount    int

	// Classified font style (calibrated across page/line).
	style fontStyleKey
}

// bgAtRow returns the expected local background RGB at scan row y, linearly
// interpolating between bgTop and bgBot when the word sits on a smooth vertical
// gradient and returning bg directly on uniform backgrounds.
func (aw analyzedWord) bgAtRow(y int) [3]uint8 {
	if aw.bgUniform || aw.bgTop == aw.bgBot {
		return aw.bg
	}
	y0 := aw.raw.Y
	y1 := aw.raw.Y + aw.raw.H - 1
	if y1 <= y0 {
		return aw.bg
	}
	t := float64(y-y0) / float64(y1-y0)
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	return [3]uint8{
		clampByte(float64(aw.bgTop[0])*(1-t) + float64(aw.bgBot[0])*t),
		clampByte(float64(aw.bgTop[1])*(1-t) + float64(aw.bgBot[1])*t),
		clampByte(float64(aw.bgTop[2])*(1-t) + float64(aw.bgBot[2])*t),
	}
}

// analyzeOCRWords filters OCR noise and samples exact ink/background colors,
// tight ink bounds, and typography signals for every accepted word.
func analyzeOCRWords(img *image.NRGBA, rawWords []OCRLayoutWord, sl *structuralLines, minConf float64) []analyzedWord {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w <= 0 || h <= 0 || len(rawWords) == 0 {
		return nil
	}
	pageBg := estimatePaperBackground(img)
	out := make([]analyzedWord, 0, len(rawWords))
	for i, rw := range rawWords {
		txt := cleanOCRText(rw.Text)
		if txt == "" {
			continue
		}
		if rw.Confidence < minConf {
			// OCR language models often heavily penalize valid email addresses
			// and URLs containing non-dictionary domains (e.g. ".example",
			// ".io") down to 0.08-0.20 even on razor-sharp scans.
			if !(rw.Confidence >= 0.08 && isLikelyEmailOrURLToken(rawWords, i, txt)) {
				continue
			}
		}
		// Clamp word box to image bounds.
		x0 := max(0, rw.X)
		y0 := max(0, rw.Y)
		x1 := min(w-1, rw.X+rw.W-1)
		y1 := min(h-1, rw.Y+rw.H-1)
		bw := x1 - x0 + 1
		bh := y1 - y0 + 1
		if bw < 2 || bh < 2 {
			continue
		}
		if bh < 4 {
			// Preserve crisp horizontal punctuation/bullet/dash glyphs (e.g. "-",
			// "–", "—", "•", "*") whose raster height at 150-200 DPI is 2-3px,
			// while still rejecting 1-3px dust speckles.
			if !isShortHorizontalGlyph(txt) || bw < 4 || rw.Confidence < 0.45 {
				continue
			}
		}
		// Reject obvious border/rule hallucinations (e.g. "___" or "|||") and
		// giant low-confidence dark-bar/graphic hallucinations.
		if isLikelyRuleArtifact(txt, bw, bh, x0, y0, x1, y1, sl) {
			continue
		}
		if isLikelyGiantHallucinationWord(rw, txt, bw, bh) ||
			isLikelyCheckboxArtifact(rw, txt, bw, bh) ||
			swallowsHighConfWord(rawWords, i, x0, y0, x1, y1) {
			continue
		}

		bgInfo := sampleWordBackgroundInfo(img, x0, y0, x1, y1, sl, pageBg, true)
		aw, ok := sampleWordInkAndStyleWithBg(img, rw, txt, x0, y0, x1, y1, bgInfo, sl)
		if !ok {
			continue
		}
		out = append(out, aw)
	}
	calibratePageWordStyles(out)
	return out
}

func isShortHorizontalGlyph(txt string) bool {
	switch txt {
	case "-", "–", "—", "−", "•", "▪", "▫", "◦", "*", "·", "+", "=", "‣", "⁃":
		return true
	}
	return false
}

// isLikelyEmailOrURLToken reports whether txt (or txt joined with an adjacent
// same-line token) looks like a structured email address or web URL whose
// non-dictionary domain caused OCR language-model confidence penalties.
func isLikelyEmailOrURLToken(rawWords []OCRLayoutWord, idx int, txt string) bool {
	looksStructured := func(s string) bool {
		if strings.Contains(s, "://") || strings.HasPrefix(strings.ToLower(s), "www.") {
			return strings.Contains(s, ".")
		}
		if at := strings.IndexByte(s, '@'); at >= 0 {
			dom := s[at+1:]
			return len(dom) >= 3 && strings.Contains(dom, ".") && !strings.HasPrefix(dom, ".") && !strings.HasSuffix(dom, ".")
		}
		return false
	}
	if looksStructured(txt) {
		return true
	}
	// Handle common OCR split "billing" + "@alpine-mfg.example" on the same line.
	cur := rawWords[idx]
	if cur.H <= 0 || cur.H > 80 {
		return false
	}
	if idx+1 < len(rawWords) {
		nx := rawWords[idx+1]
		nt := cleanOCRText(nx.Text)
		if strings.HasPrefix(nt, "@") && looksStructured(txt+nt) &&
			absInt(nx.Y-cur.Y) <= max(10, cur.H) && nx.X >= cur.X && nx.X-(cur.X+cur.W) <= cur.H*2 {
			return true
		}
	}
	return false
}

// isLikelyGiantHallucinationWord rejects stretched, low-confidence OCR boxes
// that OCR engines occasionally emit across dark table header bars or graphic
// strips (e.g. 2-3 letters spanning 700x140px at 26% confidence).
func isLikelyGiantHallucinationWord(rw OCRLayoutWord, txt string, bw, bh int) bool {
	if rw.Confidence >= 0.50 || bw < 120 || bh < 40 {
		return false
	}
	nChars := 0
	for range txt {
		nChars++
	}
	if nChars == 0 || nChars > 5 {
		return false
	}
	widthPerChar := float64(bw) / float64(nChars)
	return widthPerChar > float64(bh)*1.45
}

// isLikelyCheckboxArtifact rejects low-confidence OCR tokens where a drawn
// square checkbox graphic was misread as bracket/box punctuation (e.g. "[_]",
// "[]", "|_|"), keeping the graphic checkbox intact on the backdrop for form
// field detection instead of replacing it with literal ASCII characters.
func isLikelyCheckboxArtifact(rw OCRLayoutWord, txt string, bw, bh int) bool {
	if rw.Confidence >= 0.70 || bw < 10 || bh < 10 {
		return false
	}
	// Graphic checkboxes are nearly square (aspect ratio in [0.60, 1.67]).
	if bw*5 < bh*3 || bh*5 < bw*3 {
		return false
	}
	switch txt {
	case "[]", "[_]", "[ ]", "|_|", "[x]", "[X]", "[v]", "[V]", "[✓]", "☐", "☑", "☒", "□", "■", "◯", "○":
		return true
	}
	return false
}

// swallowsHighConfWord detects a giant low-confidence OCR hallucination whose
// bounding box swallows one or more smaller, much higher-confidence real words.
func swallowsHighConfWord(rawWords []OCRLayoutWord, idx, x0, y0, x1, y1 int) bool {
	rw := rawWords[idx]
	if rw.Confidence >= 0.60 {
		return false
	}
	area := (x1 - x0 + 1) * (y1 - y0 + 1)
	if area < 2500 {
		return false
	}
	for j, other := range rawWords {
		if j == idx || other.W <= 0 || other.H <= 0 {
			continue
		}
		if other.Confidence < 0.75 || other.Confidence < rw.Confidence+0.25 {
			continue
		}
		if cleanOCRText(other.Text) == "" {
			continue
		}
		oArea := other.W * other.H
		if area*2 < oArea*5 { // require area >= 2.5 * oArea
			continue
		}
		ix0 := max(x0, other.X)
		iy0 := max(y0, other.Y)
		ix1 := min(x1+1, other.X+other.W)
		iy1 := min(y1+1, other.Y+other.H)
		if ix1 > ix0 && iy1 > iy0 {
			inter := (ix1 - ix0) * (iy1 - iy0)
			if inter*10 >= oArea*3 {
				return true
			}
		}
	}
	return false
}

func isLikelyRuleArtifact(txt string, bw, bh, x0, y0, x1, y1 int, sl *structuralLines) bool {
	ruleOnly := true
	for _, r := range txt {
		switch r {
		case '|', '_', '-', '=', '~', '.', '—', '–', '¯', 'l', 'I':
		default:
			ruleOnly = false
		}
	}
	if !ruleOnly {
		return false
	}
	// Extreme aspect ratio (thin horizontal/vertical line read as punctuation).
	// Preserve genuine standalone punctuation dashes ("—", "–", "-", "−") up to
	// ~1em wide unless confirmed to sit on a detected structural rule below.
	isSingleDash := (txt == "—" || txt == "–" || txt == "-" || txt == "−") && bw <= 52
	if !isSingleDash && ((bw > bh*10 && bh <= 10) || (bh > bw*10 && bw <= 10)) {
		return true
	}
	// If pure punctuation/bar and >= 60% of pixels are on a detected structural rule.
	if sl != nil && strings.Trim(txt, "|_-=~.—–¯") == "" {
		total, prot := 0, 0
		for y := y0; y <= y1; y++ {
			for x := x0; x <= x1; x++ {
				total++
				if sl.isProtected(x, y) {
					prot++
				}
			}
		}
		if total > 0 && prot*5 >= total*3 {
			return true
		}
	}
	return false
}

type wordBgSample struct {
	bg      [3]uint8
	bgTop   [3]uint8
	bgBot   [3]uint8
	uniform bool
}

type weightedRGB struct {
	r, g, b uint8
	wt      int
}

// dominantRGBCluster finds the densest 3D RGB color mode in samples (using a
// 16-unit quantized grid with 3x3x3 neighborhood aggregation), rejects outlier
// pixels far from the mode (such as neighboring-line ink), and returns the
// median RGB of inliers plus the tight-inlier ratio.
func dominantRGBCluster(samples []weightedRGB, pageBg [3]uint8, hasPageBg bool) ([3]uint8, float64) {
	if len(samples) == 0 {
		return [3]uint8{255, 255, 255}, 1.0
	}
	type colorBin struct {
		key              uint16
		br, bg, bb       int
		wt               int
		sumR, sumG, sumB int
	}
	var bins []colorBin
	for _, s := range samples {
		br, bg, bb := int(s.r>>4), int(s.g>>4), int(s.b>>4)
		key := uint16(br<<8 | bg<<4 | bb)
		found := false
		for i := range bins {
			if bins[i].key == key {
				bins[i].wt += s.wt
				bins[i].sumR += int(s.r) * s.wt
				bins[i].sumG += int(s.g) * s.wt
				bins[i].sumB += int(s.b) * s.wt
				found = true
				break
			}
		}
		if !found {
			bins = append(bins, colorBin{
				key: key, br: br, bg: bg, bb: bb, wt: s.wt,
				sumR: int(s.r) * s.wt, sumG: int(s.g) * s.wt, sumB: int(s.b) * s.wt,
			})
		}
	}

	type clusterCand struct {
		score   int
		r, g, b uint8
	}
	cands := make([]clusterCand, len(bins))
	bestIdx := 0
	for i, bi := range bins {
		var score, sr, sg, sb int
		for _, bj := range bins {
			if absInt(bi.br-bj.br) <= 1 && absInt(bi.bg-bj.bg) <= 1 && absInt(bi.bb-bj.bb) <= 1 {
				score += bj.wt
				sr += bj.sumR
				sg += bj.sumG
				sb += bj.sumB
			}
		}
		c := clusterCand{
			score: score,
			r:     uint8((sr + score/2) / max(1, score)),
			g:     uint8((sg + score/2) / max(1, score)),
			b:     uint8((sb + score/2) / max(1, score)),
		}
		cands[i] = c
		if c.score > cands[bestIdx].score {
			bestIdx = i
		}
	}

	// Only on a near-tie between two clearly distinct clusters (e.g. tiny word
	// sandwiched between dark bars), break the tie toward pageBg.
	best := cands[bestIdx]
	if hasPageBg {
		bestDist := colorDistSq(best.r, best.g, best.b, pageBg[0], pageBg[1], pageBg[2])
		for _, c := range cands {
			if c.score*100 < best.score*72 {
				continue
			}
			if colorDistSq(c.r, c.g, c.b, best.r, best.g, best.b) <= 48*48 {
				continue
			}
			d := colorDistSq(c.r, c.g, c.b, pageBg[0], pageBg[1], pageBg[2])
			if d < bestDist {
				best = c
				bestDist = d
			}
		}
	}

	// Keep inliers within RGB distance 36 of the winning cluster center so
	// neighboring lines' ink pixels are completely rejected before taking median.
	var inR, inG, inB []uint8
	for _, s := range samples {
		if colorDistSq(s.r, s.g, s.b, best.r, best.g, best.b) <= 36*36 {
			inR = append(inR, s.r)
			inG = append(inG, s.g)
			inB = append(inB, s.b)
		}
	}
	if len(inR) == 0 {
		for _, s := range samples {
			inR = append(inR, s.r)
			inG = append(inG, s.g)
			inB = append(inB, s.b)
		}
	}
	med := [3]uint8{medianU8(inR), medianU8(inG), medianU8(inB)}

	tightWt, totalWt := 0, 0
	for _, s := range samples {
		totalWt += s.wt
		if colorDistSq(s.r, s.g, s.b, med[0], med[1], med[2]) <= 14*14 {
			tightWt += s.wt
		}
	}
	tightInlier := 0
	for i := range inR {
		if colorDistSq(inR[i], inG[i], inB[i], med[0], med[1], med[2]) <= 14*14 {
			tightInlier++
		}
	}
	uniformFrac := float64(tightInlier) / float64(max(1, len(inR)))
	if totalWt > 0 {
		allFrac := float64(tightWt) / float64(totalWt)
		if allFrac < uniformFrac {
			// Guard against multi-tone / gradient rings where only half of samples matched.
			uniformFrac = math.Min(uniformFrac, allFrac+0.35)
		}
	}
	return med, uniformFrac
}

// sampleWordBackgroundInfo estimates local background RGB, optional vertical
// gradient endpoints, and uniformity around a word box while aggressively
// rejecting neighboring-line ink in tightly packed text.
func sampleWordBackgroundInfo(img *image.NRGBA, x0, y0, x1, y1 int, sl *structuralLines,
	pageBg [3]uint8, hasPageBg bool) wordBgSample {

	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	bw, bh := x1-x0+1, y1-y0+1

	// Use tighter vertical sampling for small text (6-7pt) to minimize
	// intrusion into neighboring lines, and wider sampling for giant display
	// headlines to clear wide anti-aliasing / JPEG halos.
	dyMax := 3
	if bh <= 16 {
		dyMax = 2
	} else if bh >= 48 {
		dyMax = 4
	}
	dxMax := min(3, dyMax)
	if bh >= 48 {
		dxMax = 4
	}

	var allSamples, topSamples, botSamples, midSideSamples []weightedRGB
	addTo := func(dst *[]weightedRGB, x, y, wt int) {
		if x < 0 || y < 0 || x >= w || y >= h || sl.isProtected(x, y) {
			return
		}
		o := y*img.Stride + x*4
		s := weightedRGB{r: img.Pix[o], g: img.Pix[o+1], b: img.Pix[o+2], wt: wt}
		if dst != nil {
			*dst = append(*dst, s)
		}
		allSamples = append(allSamples, s)
	}

	stepX := max(1, bw/24)
	for dy := 1; dy <= dyMax; dy++ {
		wt := 1
		if dy == 1 {
			wt = 2
		}
		for x := x0 - 2; x <= x1+2; x += stepX {
			addTo(&topSamples, x, y0-dy, wt)
			addTo(&botSamples, x, y1+dy, wt)
		}
	}
	stepY := max(1, bh/8)
	midY0 := y0 + bh/3
	midY1 := y1 - bh/3
	for dx := 1; dx <= dxMax; dx++ {
		wt := 1
		if dx <= 2 {
			wt = 2
		}
		for y := y0; y <= y1; y += stepY {
			if y >= midY0 && y <= midY1 {
				addTo(&midSideSamples, x0-dx, y, wt)
				addTo(&midSideSamples, x1+dx, y, wt)
			} else {
				addTo(nil, x0-dx, y, wt)
				addTo(nil, x1+dx, y, wt)
			}
		}
	}

	if len(allSamples) < 4 {
		// Fall back to corners of the box itself.
		addTo(nil, x0, y0, 1)
		addTo(nil, x1, y0, 1)
		addTo(nil, x0, y1, 1)
		addTo(nil, x1, y1, 1)
	}
	if len(allSamples) == 0 {
		def := [3]uint8{255, 255, 255}
		return wordBgSample{bg: def, bgTop: def, bgBot: def, uniform: true}
	}

	// Detect smooth vertical gradients (where top, bottom, AND side midpoint
	// strips are each internally uniform, top and bottom differ clearly, and
	// side midpoint sits close to their average rather than matching a sharp
	// banner edge or asymmetric compression ringing).
	if len(topSamples) >= 4 && len(botSamples) >= 4 && len(midSideSamples) >= 2 && bh >= 12 {
		topCol, topUnif := dominantRGBCluster(topSamples, pageBg, false)
		botCol, botUnif := dominantRGBCluster(botSamples, pageBg, false)
		tbDist := math.Sqrt(float64(colorDistSq(topCol[0], topCol[1], topCol[2], botCol[0], botCol[1], botCol[2])))
		if tbDist > 24 && topUnif >= 0.78 && botUnif >= 0.78 {
			midCol := [3]uint8{
				uint8((int(topCol[0]) + int(botCol[0]) + 1) / 2),
				uint8((int(topCol[1]) + int(botCol[1]) + 1) / 2),
				uint8((int(topCol[2]) + int(botCol[2]) + 1) / 2),
			}
			sideCol, sideUnif := dominantRGBCluster(midSideSamples, pageBg, false)
			dMid := math.Sqrt(float64(colorDistSq(sideCol[0], sideCol[1], sideCol[2], midCol[0], midCol[1], midCol[2])))
			dTop := math.Sqrt(float64(colorDistSq(sideCol[0], sideCol[1], sideCol[2], topCol[0], topCol[1], topCol[2])))
			dBot := math.Sqrt(float64(colorDistSq(sideCol[0], sideCol[1], sideCol[2], botCol[0], botCol[1], botCol[2])))
			if sideUnif >= 0.75 && dMid <= tbDist*0.42 && dMid < dTop && dMid < dBot {
				return wordBgSample{
					bg:      midCol,
					bgTop:   topCol,
					bgBot:   botCol,
					uniform: false,
				}
			}
		}
	}

	bg, unifFrac := dominantRGBCluster(allSamples, pageBg, hasPageBg)
	uniform := unifFrac >= 0.85
	// JPEG mosquito ringing often sits right at dy=1..2 around text on an
	// otherwise uniform background; verify uniformity on the outer ring
	// (distance >= 3) when tight inlier fraction is moderate.
	if !uniform && unifFrac >= 0.55 {
		outerDist := max(3, dyMax)
		outerTotal, outerClose := 0, 0
		checkOuter := func(x, y int) {
			if x < 0 || y < 0 || x >= w || y >= h || sl.isProtected(x, y) {
				return
			}
			o := y*img.Stride + x*4
			dSq := colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2], bg[0], bg[1], bg[2])
			if dSq > 60*60 {
				return // skip neighboring-line ink
			}
			outerTotal++
			if dSq <= 16*16 {
				outerClose++
			}
		}
		for x := x0 - 2; x <= x1+2; x += stepX {
			checkOuter(x, y0-outerDist)
			checkOuter(x, y1+outerDist)
		}
		for y := y0; y <= y1; y += stepY {
			checkOuter(x0-outerDist, y)
			checkOuter(x1+outerDist, y)
		}
		if outerTotal >= 4 && outerClose*100 >= outerTotal*85 {
			uniform = true
		}
	}
	return wordBgSample{
		bg:      bg,
		bgTop:   bg,
		bgBot:   bg,
		uniform: uniform,
	}
}

// sampleWordBackground estimates the exact local paper/cell/banner color
// directly around a word box while rejecting neighboring-line ink outliers.
func sampleWordBackground(img *image.NRGBA, x0, y0, x1, y1 int, sl *structuralLines) [3]uint8 {
	return sampleWordBackgroundInfo(img, x0, y0, x1, y1, sl, [3]uint8{}, false).bg
}

// sampleWordInkAndStyle separates ink pixels from the local background,
// computes true ink RGB, tight ink bounds, stroke width ratio, slant, and
// serif signals.
func sampleWordInkAndStyle(img *image.NRGBA, rw OCRLayoutWord, txt string,
	x0, y0, x1, y1 int, bg [3]uint8, sl *structuralLines) (analyzedWord, bool) {
	return sampleWordInkAndStyleWithBg(img, rw, txt, x0, y0, x1, y1, wordBgSample{
		bg: bg, bgTop: bg, bgBot: bg, uniform: true,
	}, sl)
}

func sampleWordInkAndStyleWithBg(img *image.NRGBA, rw OCRLayoutWord, txt string,
	x0, y0, x1, y1 int, bgInfo wordBgSample, sl *structuralLines) (analyzedWord, bool) {

	bw, bh := x1-x0+1, y1-y0+1
	dists := make([]float64, bw*bh)
	nonZeroDists := make([]float64, 0, bw*bh/2)
	bg := bgInfo.bg
	isGrad := !bgInfo.uniform && bgInfo.bgTop != bgInfo.bgBot

	for y := y0; y <= y1; y++ {
		rowBg := bg
		if isGrad && y1 > y0 {
			t := float64(y-y0) / float64(y1-y0)
			rowBg = [3]uint8{
				clampByte(float64(bgInfo.bgTop[0])*(1-t) + float64(bgInfo.bgBot[0])*t),
				clampByte(float64(bgInfo.bgTop[1])*(1-t) + float64(bgInfo.bgBot[1])*t),
				clampByte(float64(bgInfo.bgTop[2])*(1-t) + float64(bgInfo.bgBot[2])*t),
			}
		}
		row := (y - y0) * bw
		for x := x0; x <= x1; x++ {
			if sl.isProtected(x, y) {
				continue
			}
			o := y*img.Stride + x*4
			d := math.Sqrt(float64(colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2], rowBg[0], rowBg[1], rowBg[2])))
			dists[row+(x-x0)] = d
			if d > 8 {
				nonZeroDists = append(nonZeroDists, d)
			}
		}
	}
	if len(nonZeroDists) < 3 {
		return analyzedWord{}, false
	}
	sort.Float64s(nonZeroDists)
	p95 := nonZeroDists[int(0.95*float64(len(nonZeroDists)-1))]
	if p95 < 24 {
		// Essentially flat background; OCR likely hallucinated noise.
		return analyzedWord{}, false
	}

	coreThresh := math.Max(24, p95*0.52)
	fringeThresh := math.Max(15, p95*0.20)

	// On bright paper backgrounds, if this word contains crisp dark neutral ink
	// pixels, exclude translucent pastel chromatic watermark pixels (e.g. a
	// light pink/cyan rubber stamp crossing behind black body text) from the
	// word's ink bounds and color samples so text height and color stay exact.
	bgLum := rgbLuminance(bg[0], bg[1], bg[2])
	hasDarkNeutralInk := false
	if bgLum > 190 {
		darkCnt := 0
		for y := y0; y <= y1; y++ {
			row := (y - y0) * bw
			for x := x0; x <= x1; x++ {
				if dists[row+(x-x0)] >= coreThresh {
					o := y*img.Stride + x*4
					r, g, bl := img.Pix[o], img.Pix[o+1], img.Pix[o+2]
					if rgbLuminance(r, g, bl) < 105 && pixelChroma(r, g, bl) < 30 {
						darkCnt++
						if darkCnt >= 4 {
							hasDarkNeutralInk = true
							break
						}
					}
				}
			}
			if hasDarkNeutralInk {
				break
			}
		}
	}

	var inkR, inkG, inkB []uint8
	inkX0, inkY0 := x1, y1
	inkX1, inkY1 := x0, y0
	coreMask := make([]bool, bw*bh)
	coreCount := 0

	for y := y0; y <= y1; y++ {
		row := (y - y0) * bw
		for x := x0; x <= x1; x++ {
			idx := row + (x - x0)
			if dists[idx] >= coreThresh {
				o := y*img.Stride + x*4
				r, g, bl := img.Pix[o], img.Pix[o+1], img.Pix[o+2]
				if hasDarkNeutralInk && isPastelWatermarkPixel(r, g, bl) {
					continue
				}
				coreMask[idx] = true
				coreCount++
				if x < inkX0 {
					inkX0 = x
				}
				if x > inkX1 {
					inkX1 = x
				}
				if y < inkY0 {
					inkY0 = y
				}
				if y > inkY1 {
					inkY1 = y
				}
				// Use strongest 80%+ core pixels for crisp color sampling
				// (avoiding anti-aliased edge desaturation on colored ink).
				if dists[idx] >= p95*0.80 {
					inkR = append(inkR, r)
					inkG = append(inkG, g)
					inkB = append(inkB, bl)
				}
			}
		}
	}
	if coreCount < 3 || inkX1 < inkX0 || inkY1 < inkY0 {
		return analyzedWord{}, false
	}
	hasDesc, hasCap, allShort, alnum := classifyWordGlyphShapes(txt)
	inkW := inkX1 - inkX0 + 1
	inkH := inkY1 - inkY0 + 1
	// Filter 1-2px isolated dust/speckle noise hallucinated as characters while
	// preserving genuine crisp fine print down to bh >= 4.
	if inkW <= 2 && inkH <= 2 && (alnum > 0 || rw.Confidence < 0.70) {
		return analyzedWord{}, false
	}

	minColorSamples := min(3, coreCount)
	if len(inkR) < minColorSamples {
		inkR, inkG, inkB = inkR[:0], inkG[:0], inkB[:0]
		for y := y0; y <= y1; y++ {
			row := (y - y0) * bw
			for x := x0; x <= x1; x++ {
				idx := row + (x - x0)
				if coreMask[idx] && dists[idx] >= p95*0.65 {
					o := y*img.Stride + x*4
					inkR = append(inkR, img.Pix[o])
					inkG = append(inkG, img.Pix[o+1])
					inkB = append(inkB, img.Pix[o+2])
				}
			}
		}
	}
	if len(inkR) == 0 {
		// Fallback to all core pixels.
		for y := y0; y <= y1; y++ {
			row := (y - y0) * bw
			for x := x0; x <= x1; x++ {
				if coreMask[row+(x-x0)] {
					o := y*img.Stride + x*4
					inkR = append(inkR, img.Pix[o])
					inkG = append(inkG, img.Pix[o+1])
					inkB = append(inkB, img.Pix[o+2])
				}
			}
		}
	}

	fg := Color{R: medianU8(inkR), G: medianU8(inkG), B: medianU8(inkB)}
	// Snap scanner compression noise (<= 24 near-black -> Black, >= 238
	// near-white -> White) while preserving intentional colored ink and dark gray.
	if fg.R <= 24 && fg.G <= 24 && fg.B <= 24 {
		fg = Black
	} else if fg.R >= 238 && fg.G >= 238 && fg.B >= 238 {
		fg = White
	}

	// Measure horizontal run-length median (stem thickness in pixels) across
	// the middle band of the word (excluding extreme top/bottom horizontal bars).
	var hRuns []int
	midY0 := inkY0 + inkH/5
	midY1 := inkY1 - inkH/5
	if midY1 < midY0 {
		midY0, midY1 = inkY0, inkY1
	}
	for y := midY0; y <= midY1; y++ {
		row := (y - y0) * bw
		run := 0
		for x := inkX0; x <= inkX1; x++ {
			if coreMask[row+(x-x0)] {
				run++
			} else if run > 0 {
				hRuns = append(hRuns, run)
				run = 0
			}
		}
		if run > 0 {
			hRuns = append(hRuns, run)
		}
	}
	medStroke := 1.0
	if len(hRuns) > 0 {
		sort.Ints(hRuns)
		// Interquartile mean (25th..75th percentile) preserves sub-pixel stem
		// thickness differences between Regular (e.g. 2.2px) and Bold (3.4px)
		// that integer median quantization collapses at 150-220 DPI.
		qLo := len(hRuns) / 4
		qHi := (len(hRuns)*3 + 3) / 4
		if qHi <= qLo {
			medStroke = float64(hRuns[len(hRuns)/2])
		} else {
			sum := 0
			for i := qLo; i < qHi; i++ {
				sum += hRuns[i]
			}
			medStroke = float64(sum) / float64(qHi-qLo)
		}
	}
	// Normalize inkH to cap-height equivalent so bold detection stays stable
	// across all-caps display headlines, mixed ascender+descender words, and
	// short lowercase words alike.
	normH := math.Max(4.0, float64(inkH))
	switch {
	case hasCap && hasDesc:
		normH = math.Max(4.0, float64(inkH)/1.26)
	case allShort:
		normH = math.Max(4.0, float64(inkH)/0.74)
	}
	strokeRatio := medStroke / normH
	inkDensity := float64(coreCount) / math.Max(1.0, float64(inkW*inkH))

	// Measure italic slant asymmetry using vertical correlation shifted
	// rightward (+dx) vs leftward (-dx) at vertical step dy ≈ inkH/3.
	italicAsym := 0.0
	if inkH >= 10 && inkW >= 6 {
		dy := max(3, inkH/3)
		// ~11-degree italic lean: tan(11 deg) ≈ 0.194.
		dx := max(1, int(math.Round(float64(dy)*0.20)))
		var cZero, cPos, cNeg int
		for y := inkY0 + dy; y <= inkY1; y++ {
			rCur := (y - y0) * bw
			rUp := (y - dy - y0) * bw
			for x := inkX0; x <= inkX1; x++ {
				if !coreMask[rCur+(x-x0)] {
					continue
				}
				if coreMask[rUp+(x-x0)] {
					cZero++
				}
				if x+dx <= x1 && coreMask[rUp+(x+dx-x0)] {
					cPos++
				}
				if x-dx >= x0 && coreMask[rUp+(x-dx-x0)] {
					cNeg++
				}
			}
		}
		denom := max(1, max(cZero, cPos))
		italicAsym = float64(cPos-cNeg) / float64(denom)
	}

	// Measure serif baseline terminal flaring (ink density in the bottom 16%
	// baseline band relative to stem middles). Mixed-case words leave most of
	// the top 16% empty above x-height letters, so measuring baseline feet
	// cleanly separates serif faces (~1.05-1.35) from sans-serif (~0.82-0.95).
	serifScore := 0.0
	if inkH >= 12 {
		band := max(2, inkH/6)
		botInk, midInk := 0, 0
		botN, midN := 0, 0
		for y := inkY0; y <= inkY1; y++ {
			row := (y - y0) * bw
			for x := inkX0; x <= inkX1; x++ {
				on := coreMask[row+(x-x0)]
				switch {
				case y > inkY1-band:
					botN++
					if on {
						botInk++
					}
				case y >= inkY0+inkH/3 && y <= inkY1-inkH/3:
					midN++
					if on {
						midInk++
					}
				}
			}
		}
		if botN > 0 && midN > 0 {
			botDens := float64(botInk) / float64(botN)
			midDens := float64(midInk) / float64(midN)
			if midDens > 0.05 {
				serifScore = botDens / midDens
			}
		}
	}

	aw := analyzedWord{
		raw:           rw,
		text:          txt,
		inkX0:         inkX0,
		inkY0:         inkY0,
		inkX1:         inkX1,
		inkY1:         inkY1,
		bg:            bg,
		bgTop:         bgInfo.bgTop,
		bgBot:         bgInfo.bgBot,
		bgUniform:     bgInfo.uniform,
		bgChecked:     true,
		fg:            fg,
		fringeDist:    fringeThresh,
		strokePx:      medStroke,
		strokeRatio:   strokeRatio,
		inkDensity:    inkDensity,
		italicAsym:    italicAsym,
		serifScore:    serifScore,
		hasDescender:  hasDesc,
		hasCapOrAsc:   hasCap,
		allLowerShort: allShort,
		alnumCount:    alnum,
		style: fontStyleKey{
			bold:   rw.Bold,
			italic: rw.Italic,
			serif:  rw.Serif,
			mono:   rw.Monospace,
		},
	}
	return aw, true
}

func classifyWordGlyphShapes(s string) (hasDesc, hasCapOrAsc, allLowerShort bool, alnum int) {
	allLowerShort = true
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			alnum++
		}
		switch r {
		case 'g', 'j', 'p', 'q', 'y', 'Q', '$', '§', ',', ';', '(', ')', '[', ']', '{', '}', '_', 'ç', 'ğ', 'ş', 'ţ', 'µ':
			hasDesc = true
		}
		if unicode.IsUpper(r) || unicode.IsDigit(r) {
			hasCapOrAsc = true
			allLowerShort = false
		} else {
			switch r {
			case 'b', 'd', 'f', 'h', 'k', 'l', 't', 'i', 'j', '!', '?', '/', '\\', '|', '$', '%', '&', '#', '@', '(', ')', '[', ']':
				hasCapOrAsc = true
				allLowerShort = false
			case 'g', 'p', 'q', 'y':
				allLowerShort = false
			}
		}
	}
	if alnum == 0 {
		allLowerShort = false
	}
	return
}

// calibratePageWordStyles classifies bold, italic, and serif attributes using
// page-relative statistics so darker/lighter scans don't bias detection.
func calibratePageWordStyles(words []analyzedWord) {
	if len(words) == 0 {
		return
	}
	// Gather stroke ratios of normal multi-character words to establish the
	// page's regular body weight baseline.
	var strokes []float64
	var serifs []float64
	for _, w := range words {
		if w.alnumCount >= 3 && (w.inkY1-w.inkY0+1) >= 10 {
			strokes = append(strokes, w.strokeRatio)
			if w.hasCapOrAsc && !w.hasDescender && w.serifScore > 0 {
				serifs = append(serifs, w.serifScore)
			}
		}
	}
	baseStroke := 0.115
	if len(strokes) >= 5 {
		sort.Float64s(strokes)
		// 40th percentile represents normal regular body text even if ~30% of
		// words on a page (headings/labels) are bold. Clamp upper bound tightly
		// so all-bold poster/title pages still detect bold accurately.
		baseStroke = strokes[int(0.40*float64(len(strokes)-1))]
		if baseStroke < 0.075 {
			baseStroke = 0.075
		}
		if baseStroke > 0.130 {
			baseStroke = 0.130
		}
	}

	pageSerif := false
	// Scale-invariant metric-fit serif classifier: compare trimmed per-word
	// width consistency against TimesRoman vs Helvetica advance metrics across
	// body words. Real serif faces (Times, Garamond, book serifs) match Times
	// metrics tightly (ratio ~0.65-0.80) while sans-serif faces (Arial,
	// Helvetica, Verdana) match Helvetica metrics tightly (ratio ~1.35-3.20).
	var timesRatios, helvRatios []float64
	for _, w := range words {
		if w.alnumCount < 4 || w.style.mono {
			continue
		}
		bw := float64(w.inkX1 - w.inkX0 + 1)
		if bw <= 0 || (w.inkY1-w.inkY0+1) < 10 {
			continue
		}
		tw := TimesRoman.TextWidth(w.text, 10)
		hw := Helvetica.TextWidth(w.text, 10)
		if tw <= 0 || hw <= 0 {
			continue
		}
		timesRatios = append(timesRatios, bw/tw)
		helvRatios = append(helvRatios, bw/hw)
	}
	trimmedSpread := func(vals []float64) float64 {
		cp := append([]float64(nil), vals...)
		sort.Float64s(cp)
		lo := len(cp) * 15 / 100
		hi := len(cp) * 85 / 100
		if hi <= lo {
			lo, hi = 0, len(cp)
		}
		sub := cp[lo:hi]
		med := sub[len(sub)/2]
		if med <= 0 {
			return 0
		}
		sum := 0.0
		for _, v := range sub {
			sum += math.Abs(v-med) / med
		}
		return sum / float64(len(sub))
	}
	if len(timesRatios) >= 8 {
		sT := trimmedSpread(timesRatios)
		sH := trimmedSpread(helvRatios)
		if sH > 0 && sT < sH*0.88 {
			pageSerif = true
		}
	} else if len(serifs) >= 6 {
		sort.Float64s(serifs)
		medSerif := serifs[len(serifs)/2]
		if medSerif > 1.28 {
			pageSerif = true
		}
	}

	boldThresh := math.Max(0.150, baseStroke*1.32)
	for i := range words {
		w := &words[i]
		inkH := w.inkY1 - w.inkY0 + 1
		if !w.style.serif && !w.style.mono {
			w.style.serif = pageSerif
		}
		if !w.style.bold && w.alnumCount >= 2 {
			switch {
			case inkH < 9:
				// At tiny 6-7pt sizes, a 1px regular stroke has high discrete
				// strokeRatio; require >= 2px strokes and high ink density.
				if w.strokePx >= 2.0 && w.inkDensity >= 0.48 {
					w.style.bold = true
				}
			case inkH >= 48:
				// Giant display titles (48-96pt) have sub-1% stroke quantization
				// noise but lower box density due to wide tracking/ascenders.
				if (w.strokeRatio >= boldThresh && w.inkDensity >= 0.18) ||
					(w.inkDensity >= 0.44 && w.strokeRatio >= baseStroke*1.15) {
					w.style.bold = true
				}
			default:
				if (w.strokeRatio >= boldThresh && w.inkDensity >= 0.25) ||
					(w.inkDensity >= 0.45 && w.strokeRatio >= baseStroke*1.15) {
					w.style.bold = true
				}
			}
		}
		if !w.style.italic && !w.style.mono && w.alnumCount >= 3 && inkH >= 12 {
			if w.italicAsym >= 0.26 && countUprightStemRunes(w.text) >= 2 {
				w.style.italic = true
			}
		}
	}
}

func countUprightStemRunes(s string) int {
	n := 0
	for _, r := range s {
		switch r {
		case 'b', 'd', 'h', 'i', 'k', 'l', 'm', 'n', 'p', 'r', 't', 'u',
			'B', 'D', 'E', 'F', 'H', 'I', 'K', 'L', 'M', 'N', 'P', 'R', 'T':
			n++
		}
	}
	return n
}
