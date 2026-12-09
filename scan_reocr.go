package gopdf

import (
	"context"
	"image"
	"math"
	"sort"
	"strings"
	"unicode"
)

// Targeted 2nd-pass OCR re-recognition for low-confidence words using
// bicubic crop upscaling, integral-image Sauvola adaptive contrast/binarization,
// generous quiet-zone padding, and PSM 8 / PSM 7 crop recognition.

const (
	defaultReOCRConfThreshold = 0.65
	defaultReOCRMaxCrops      = 24
	reOCRMinConfGain          = 0.05
)

// OCRCropRecognizer is an optional extension of OCREngine for targeted
// single-word (PSM 8) or single-line (PSM 7) 2nd-pass crop re-recognition.
type OCRCropRecognizer interface {
	RecognizeCropContext(ctx context.Context, img image.Image, psm int) ([]OCRWord, error)
}

// recognizeCropContext runs targeted crop OCR honoring ctx and psm when engine
// implements OCRCropRecognizer, falling back cleanly to standard
// OCREngine.Recognize otherwise.
func recognizeCropContext(ctx context.Context, engine OCREngine, img image.Image, psm int) ([]OCRWord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if engine == nil || img == nil {
		return nil, nil
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return nil, nil
	}
	if cr, ok := engine.(OCRCropRecognizer); ok {
		return cr.RecognizeCropContext(ctx, img, psm)
	}
	if ce, ok := engine.(ContextOCREngine); ok {
		lay, err := ce.RecognizeLayoutContext(ctx, img)
		if err != nil {
			return nil, err
		}
		out := make([]OCRWord, len(lay.Words))
		for i, w := range lay.Words {
			out[i] = w.OCRWord
		}
		return out, nil
	}
	return engine.Recognize(img)
}

// reOCRWeakWordsContext performs a targeted 2nd-pass crop OCR over words whose
// first-pass confidence satisfies 0 < Confidence < confThreshold (default 0.65),
// sorted lowest-confidence first and capped at maxCrops (default 24).
//
// Each candidate word is cropped with context margin, bicubically upscaled 2x-3x,
// normalized via local Sauvola adaptive contrast/binarization, padded with a
// generous clean quiet zone, and re-recognized with single-word PSM 8 (or
// single-line PSM 7 for wide words). The original slice is never mutated; a new
// text/confidence is mapped back only when the 2nd pass yields non-empty text
// with newConf > oldConf + 0.05 (or replaces obvious OCR noise with cleaner
// text at strictly higher confidence).
func reOCRWeakWordsContext(
	ctx context.Context,
	engine OCREngine,
	img *image.NRGBA,
	words []OCRLayoutWord,
	confThreshold float64,
	maxCrops int,
) (updated []OCRLayoutWord, improvedCount int) {
	updated = make([]OCRLayoutWord, len(words))
	copy(updated, words)

	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || engine == nil || img == nil || len(words) == 0 {
		return updated, 0
	}
	b := img.Bounds()
	imgW, imgH := b.Dx(), b.Dy()
	if imgW <= 0 || imgH <= 0 {
		return updated, 0
	}

	if confThreshold <= 0 || confThreshold > 1 {
		confThreshold = defaultReOCRConfThreshold
	}
	if maxCrops <= 0 {
		maxCrops = defaultReOCRMaxCrops
	}

	type weakCand struct {
		idx  int
		conf float64
	}
	cands := make([]weakCand, 0, min(len(words), maxCrops))
	for i, w := range words {
		if w.Confidence <= 0 || w.Confidence >= confThreshold {
			continue
		}
		if w.W < 2 || w.H < 2 {
			continue
		}
		x0 := max(0, w.X)
		y0 := max(0, w.Y)
		x1 := min(imgW, w.X+w.W)
		y1 := min(imgH, w.Y+w.H)
		if x1-x0 < 2 || y1-y0 < 2 {
			continue
		}
		cands = append(cands, weakCand{idx: i, conf: w.Confidence})
	}
	if len(cands) == 0 {
		return updated, 0
	}

	// Lowest-confidence first, deterministic tie-break by original index.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].conf != cands[j].conf {
			return cands[i].conf < cands[j].conf
		}
		return cands[i].idx < cands[j].idx
	})
	if len(cands) > maxCrops {
		cands = cands[:maxCrops]
	}

	for _, c := range cands {
		if ctx.Err() != nil {
			break
		}
		orig := updated[c.idx]
		crop, psm := prepareWordCropForReOCR(img, orig)
		if crop == nil {
			continue
		}
		resWords, err := recognizeCropContext(ctx, engine, crop, psm)
		if err != nil || len(resWords) == 0 {
			continue
		}

		newText, newConf := combineReOCRResult(resWords)
		if newText == "" {
			continue
		}
		oldText := cleanOCRText(orig.Text)
		if shouldAcceptReOCR(oldText, orig.Confidence, newText, newConf) {
			updated[c.idx].Text = newText
			updated[c.idx].Confidence = newConf
			improvedCount++
		}
	}
	return updated, improvedCount
}

// prepareWordCropForReOCR extracts a word crop with tight source margin (to
// avoid pulling in neighboring lines), upscales 2x-3x via Catmull-Rom bicubic
// interpolation, enhances via local Sauvola adaptive binarization, and adds a
// generous clean white quiet zone. Returns the crop and chosen Tesseract PSM
// (8 for single word, 7 for wide multi-part words).
func prepareWordCropForReOCR(img *image.NRGBA, w OCRLayoutWord) (*image.NRGBA, int) {
	b := img.Bounds()
	imgW, imgH := b.Dx(), b.Dy()
	x0 := max(0, w.X)
	y0 := max(0, w.Y)
	x1 := min(imgW, w.X+w.W)
	y1 := min(imgH, w.Y+w.H)
	bw, bh := x1-x0, y1-y0
	if bw < 2 || bh < 2 {
		return nil, 8
	}

	// Modest source margin captures clipped ascenders/descenders/serifs while
	// minimizing bleed from adjacent text lines.
	srcPadX := max(3, min(10, bh/3))
	srcPadY := max(2, min(8, bh/4))
	cx0 := max(0, x0-srcPadX)
	cy0 := max(0, y0-srcPadY)
	cx1 := min(imgW, x1+srcPadX)
	cy1 := min(imgH, y1+srcPadY)
	cw, ch := cx1-cx0, cy1-cy0
	if cw < 2 || ch < 2 {
		return nil, 8
	}

	sub := image.NewNRGBA(image.Rect(0, 0, cw, ch))
	minXOff := (b.Min.X - img.Rect.Min.X) * 4
	for y := 0; y < ch; y++ {
		so := (b.Min.Y+cy0+y-img.Rect.Min.Y)*img.Stride + minXOff + cx0*4
		do := y * sub.Stride
		copy(sub.Pix[do:do+cw*4], img.Pix[so:so+cw*4])
	}

	// Upscale 2x-3x depending on glyph pixel height.
	scale := 2.0
	if bh < 22 {
		scale = 3.0
	} else if bh < 38 {
		scale = 2.5
	}
	const maxCropSide = 1600
	if float64(max(cw, ch))*scale > maxCropSide {
		scale = float64(maxCropSide) / float64(max(cw, ch))
		if scale < 1.0 {
			scale = 1.0
		}
	}

	up := sub
	if scale > 1.05 {
		up = upscaleBicubicNRGBA(sub, scale)
	}

	// Sauvola local adaptive contrast/binarization with window scaled to glyph height.
	upH := up.Bounds().Dy()
	winRadius := upH / 2
	if winRadius < 9 {
		winRadius = 9
	} else if winRadius > 31 {
		winRadius = 31
	}
	bin := sauvolaBinarizeNRGBA(up, winRadius, 0.22)

	// Generous clean white quiet-zone border for single-word/line Tesseract LSTM.
	quietPad := max(14, min(32, upH/2))
	padded := padNRGBAWithBg(bin, quietPad, [3]uint8{255, 255, 255})

	// Choose PSM 7 (single line) for wide crops or multi-token text, else PSM 8 (single word).
	psm := 8
	if float64(bw) > float64(bh)*4.5 || strings.Contains(strings.TrimSpace(w.Text), " ") || len([]rune(w.Text)) >= 12 {
		psm = 7
	}
	return padded, psm
}

func combineReOCRResult(words []OCRWord) (string, float64) {
	type tok struct {
		text string
		conf float64
		x    int
	}
	toks := make([]tok, 0, len(words))
	for _, w := range words {
		t := cleanOCRText(w.Text)
		if t == "" {
			continue
		}
		toks = append(toks, tok{text: t, conf: w.Confidence, x: w.X})
	}
	if len(toks) == 0 {
		return "", 0
	}
	if len(toks) == 1 {
		return toks[0].text, toks[0].conf
	}
	sort.SliceStable(toks, func(i, j int) bool { return toks[i].x < toks[j].x })
	var joined string
	var confSum, wtSum float64
	for _, tk := range toks {
		joined = joinSpanWords(joined, tk.text)
		wt := float64(max(1, len([]rune(tk.text))))
		confSum += tk.conf * wt
		wtSum += wt
	}
	if wtSum <= 0 {
		return strings.TrimSpace(joined), 0
	}
	return strings.TrimSpace(joined), confSum / wtSum
}

func shouldAcceptReOCR(oldText string, oldConf float64, newText string, newConf float64) bool {
	if newText == "" {
		return false
	}
	// Primary acceptance: strictly improved confidence by > 0.05.
	if newConf > oldConf+reOCRMinConfGain {
		// Reject replacing clean text with obvious garbage unless confidence is dramatically higher.
		if !wordHasObviousNoise(oldText) && wordHasObviousNoise(newText) && newConf < oldConf+0.25 {
			return false
		}
		// Never corrupt a balanced bracket/citation token (e.g. "inputs.[2]" -> "inputs.!2]").
		if hasBalancedBrackets(oldText) && !hasBalancedBrackets(newText) {
			return false
		}
		return true
	}
	// Secondary acceptance: old text carried obvious OCR noise and new text is
	// cleaner with strictly higher confidence and at least as much real content.
	if wordHasObviousNoise(oldText) && !wordHasObviousNoise(newText) &&
		newConf > oldConf && countAlnumRunes(newText) >= max(1, countAlnumRunes(oldText)) {
		return true
	}
	return false
}

// hasBalancedBrackets reports whether s contains at least one matched bracket
// pair ([], (), or {}) and no unmatched bracket delimiters.
func hasBalancedBrackets(s string) bool {
	var stack []rune
	pairs := 0
	for _, r := range s {
		switch r {
		case '[', '(', '{':
			stack = append(stack, r)
		case ']':
			if len(stack) == 0 || stack[len(stack)-1] != '[' {
				return false
			}
			stack = stack[:len(stack)-1]
			pairs++
		case ')':
			if len(stack) == 0 || stack[len(stack)-1] != '(' {
				return false
			}
			stack = stack[:len(stack)-1]
			pairs++
		case '}':
			if len(stack) == 0 || stack[len(stack)-1] != '{' {
				return false
			}
			stack = stack[:len(stack)-1]
			pairs++
		}
	}
	return pairs > 0 && len(stack) == 0
}

// wordHasObviousNoise flags tokens containing typical OCR speckle/corruption
// artifacts (replacement runes, stray pipes/tildes/carets/backticks mixed with
// letters, or high non-alphanumeric noise ratios).
func wordHasObviousNoise(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	runes := []rune(s)
	alnum := 0
	weird := 0
	for _, r := range runes {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			alnum++
		case r == '\uFFFD' || r == '|' || r == '~' || r == '^' || r == '`' || r == '¦' || r == '¬' || r == '§':
			weird++
		case strings.ContainsRune(".,;:!?-'\"()[]/$%&+@#=_–—…", r) || unicode.IsSpace(r):
			// normal punctuation
		default:
			if !unicode.IsPunct(r) {
				weird++
			}
		}
	}
	if weird > 0 {
		return true
	}
	if len(runes) >= 3 && alnum == 0 {
		return true
	}
	if len(runes) >= 4 && alnum*2 < len(runes) {
		return true
	}
	return false
}

// catmullRomWeight evaluates the Catmull-Rom cubic interpolation kernel (a = -0.5).
func catmullRomWeight(t float64) float64 {
	t = math.Abs(t)
	if t < 1 {
		return 1.5*t*t*t - 2.5*t*t + 1.0
	}
	if t < 2 {
		return -0.5*t*t*t + 2.5*t*t - 4.0*t + 2.0
	}
	return 0
}

// upscaleBicubicNRGBA performs separable Catmull-Rom bicubic upscaling on src
// by factor scale (> 1), preserving sharp stroke edges for 2nd-pass OCR crops.
func upscaleBicubicNRGBA(src *image.NRGBA, scale float64) *image.NRGBA {
	if src == nil {
		return nil
	}
	if scale <= 1.01 {
		return cloneNRGBA(src)
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 {
		return cloneNRGBA(src)
	}
	dw := max(1, int(math.Round(float64(sw)*scale)))
	dh := max(1, int(math.Round(float64(sh)*scale)))

	// Pass 1: horizontal bicubic (sw×sh -> dw×sh in float32 RGB).
	horiz := make([]float32, dw*sh*3)
	invX := float64(sw) / float64(dw)
	minXOff := (b.Min.X - src.Rect.Min.X) * 4

	type tap4 struct {
		idx [4]int
		wt  [4]float64
	}
	xTaps := make([]tap4, dw)
	for x := 0; x < dw; x++ {
		fx := (float64(x)+0.5)*invX - 0.5
		ix := int(math.Floor(fx))
		frac := fx - float64(ix)
		var sum float64
		for k := 0; k < 4; k++ {
			sx := ix + k - 1
			if sx < 0 {
				sx = 0
			} else if sx >= sw {
				sx = sw - 1
			}
			w := catmullRomWeight(float64(k-1) - frac)
			xTaps[x].idx[k] = sx
			xTaps[x].wt[k] = w
			sum += w
		}
		if sum != 0 {
			for k := 0; k < 4; k++ {
				xTaps[x].wt[k] /= sum
			}
		}
	}

	for y := 0; y < sh; y++ {
		sRow := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + minXOff
		hRow := y * dw * 3
		for x := 0; x < dw; x++ {
			tp := xTaps[x]
			var r, g, bl float64
			for k := 0; k < 4; k++ {
				o := sRow + tp.idx[k]*4
				w := tp.wt[k]
				r += float64(src.Pix[o]) * w
				g += float64(src.Pix[o+1]) * w
				bl += float64(src.Pix[o+2]) * w
			}
			ho := hRow + x*3
			horiz[ho] = float32(r)
			horiz[ho+1] = float32(g)
			horiz[ho+2] = float32(bl)
		}
	}

	// Pass 2: vertical bicubic (dw×sh -> dw×dh).
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	invY := float64(sh) / float64(dh)
	for y := 0; y < dh; y++ {
		fy := (float64(y)+0.5)*invY - 0.5
		iy := int(math.Floor(fy))
		frac := fy - float64(iy)
		var ys [4]int
		var wy [4]float64
		var sum float64
		for k := 0; k < 4; k++ {
			sy := iy + k - 1
			if sy < 0 {
				sy = 0
			} else if sy >= sh {
				sy = sh - 1
			}
			w := catmullRomWeight(float64(k-1) - frac)
			ys[k] = sy * dw * 3
			wy[k] = w
			sum += w
		}
		if sum != 0 {
			for k := 0; k < 4; k++ {
				wy[k] /= sum
			}
		}
		dRow := y * dst.Stride
		for x := 0; x < dw; x++ {
			x3 := x * 3
			var r, g, bl float64
			for k := 0; k < 4; k++ {
				ho := ys[k] + x3
				w := wy[k]
				r += float64(horiz[ho]) * w
				g += float64(horiz[ho+1]) * w
				bl += float64(horiz[ho+2]) * w
			}
			do := dRow + x*4
			dst.Pix[do] = clampByte(r)
			dst.Pix[do+1] = clampByte(g)
			dst.Pix[do+2] = clampByte(bl)
			dst.Pix[do+3] = 255
		}
	}
	return dst
}

// sauvolaBinarizeNRGBA applies fast O(1)-per-pixel integral-image Sauvola
// local adaptive thresholding T(x,y) = mean * (1 + k * (std/128 - 1)) with a
// narrow anti-aliased transition band around T so degraded, shadowed, or
// low-contrast word crops emerge as crisp dark strokes on pure white paper.
// Dark-background crops (light text on dark fill) are automatically inverted.
func sauvolaBinarizeNRGBA(src *image.NRGBA, winRadius int, k float64) *image.NRGBA {
	if src == nil {
		return image.NewNRGBA(image.Rect(0, 0, 0, 0))
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return cloneNRGBA(src)
	}
	if winRadius < 3 {
		winRadius = 3
	}
	if k <= 0 || k >= 1 {
		k = 0.22
	}

	gray := make([]uint8, w*h)
	minLum, maxLum := 255, 0
	var borderSum, borderCnt int64
	minXOff := (b.Min.X - src.Rect.Min.X) * 4

	for y := 0; y < h; y++ {
		sRow := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + minXOff
		gRow := y * w
		isEdgeY := y == 0 || y == h-1
		for x := 0; x < w; x++ {
			o := sRow + x*4
			v := rgbLuminance(src.Pix[o], src.Pix[o+1], src.Pix[o+2])
			gray[gRow+x] = v
			iv := int(v)
			if iv < minLum {
				minLum = iv
			}
			if iv > maxLum {
				maxLum = iv
			}
			if isEdgeY || x == 0 || x == w-1 {
				borderSum += int64(iv)
				borderCnt++
			}
		}
	}

	// If the crop has negligible contrast (nearly solid flat patch), return a
	// clean grayscale copy without amplifying sensor noise.
	if maxLum-minLum < 16 {
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			gRow := y * w
			dRow := y * dst.Stride
			for x := 0; x < w; x++ {
				v := gray[gRow+x]
				do := dRow + x*4
				dst.Pix[do] = v
				dst.Pix[do+1] = v
				dst.Pix[do+2] = v
				dst.Pix[do+3] = 255
			}
		}
		return dst
	}

	// Invert light-on-dark crops so Sauvola always outputs dark ink on white.
	if borderCnt > 0 && float64(borderSum)/float64(borderCnt) < 100 {
		for i, v := range gray {
			gray[i] = 255 - v
		}
	}

	// Build 2D integral images for sum and sum-of-squares.
	psW := w + 1
	sumImg := make([]float64, (h+1)*psW)
	sqImg := make([]float64, (h+1)*psW)
	for y := 0; y < h; y++ {
		var rowSum, rowSq float64
		gRow := y * w
		cur := (y + 1) * psW
		prev := y * psW
		for x := 0; x < w; x++ {
			v := float64(gray[gRow+x])
			rowSum += v
			rowSq += v * v
			sumImg[cur+x+1] = sumImg[prev+x+1] + rowSum
			sqImg[cur+x+1] = sqImg[prev+x+1] + rowSq
		}
	}

	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	const (
		invR     = 1.0 / 128.0
		softHalf = 6.0
	)
	for y := 0; y < h; y++ {
		y0 := max(0, y-winRadius)
		y1 := min(h, y+winRadius+1)
		gRow := y * w
		dRow := y * dst.Stride
		r0 := y0 * psW
		r1 := y1 * psW
		for x := 0; x < w; x++ {
			x0 := max(0, x-winRadius)
			x1 := min(w, x+winRadius+1)
			area := float64((x1 - x0) * (y1 - y0))
			s := sumImg[r1+x1] - sumImg[r0+x1] - sumImg[r1+x0] + sumImg[r0+x0]
			sq := sqImg[r1+x1] - sqImg[r0+x1] - sqImg[r1+x0] + sqImg[r0+x0]
			mean := s / area
			variance := sq/area - mean*mean
			if variance < 0 {
				variance = 0
			}
			std := math.Sqrt(variance)
			thresh := mean * (1.0 + k*(std*invR-1.0))

			val := float64(gray[gRow+x])
			var out uint8
			switch {
			case val <= thresh-softHalf:
				out = 0
			case val >= thresh+softHalf:
				out = 255
			default:
				out = clampByte(255.0 * (val - (thresh - softHalf)) / (2.0 * softHalf))
			}
			do := dRow + x*4
			dst.Pix[do] = out
			dst.Pix[do+1] = out
			dst.Pix[do+2] = out
			dst.Pix[do+3] = 255
		}
	}
	return dst
}
