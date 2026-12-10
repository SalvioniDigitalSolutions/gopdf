package gopdf

import (
	"context"
	"image"
	"math"
	"sort"
	"strings"
	"unicode"
)

// recoverUnreadTextLines re-reads text lines the main OCR pass returned no
// words for. Tesseract's page layout analysis sometimes takes a line of
// large text for a picture and leaves it out (an Arabic title set at
// twice the body size was dropped from every reading), while the same line
// cropped on its own reads correctly.
//
// A candidate is a band of dark ink on the paper, covered by no word box,
// between half and four times the median word height, at least three
// times as wide as it is tall, broken into several runs of ink as text
// is, and not solid as a photograph or a rule is. At most maxUnreadLines
// bands are read per page; a band's words are kept when their mean
// confidence is at least 0.6.
func recoverUnreadTextLines(ctx context.Context, img *image.NRGBA, effDPI float64, bg [3]uint8, engine OCREngine, existing []OCRLayoutWord) []OCRLayoutWord {
	const maxUnreadLines = 4
	if img == nil || engine == nil || len(existing) < 3 || (ctx != nil && ctx.Err() != nil) {
		return existing
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 32 || h < 32 {
		return existing
	}

	heights := make([]int, 0, len(existing))
	for _, e := range existing {
		if e.H > 0 && cleanOCRText(e.Text) != "" {
			heights = append(heights, e.H)
		}
	}
	if len(heights) < 3 {
		return existing
	}
	sort.Ints(heights)
	medH := heights[len(heights)/2]
	if medH < 6 {
		return existing
	}

	// Ink: noticeably darker than the paper.
	bgLum := (int(bg[0])*299 + int(bg[1])*587 + int(bg[2])*114) / 1000
	thr := min(bgLum-70, 150)
	if thr <= 0 {
		return existing
	}
	covered := make([]bool, w*h)
	for _, e := range existing {
		padY, padX := max(2, e.H/3), max(2, e.H/2)
		x0, x1 := max(0, e.X-b.Min.X-padX), min(w, e.X-b.Min.X+e.W+padX)
		y0, y1 := max(0, e.Y-b.Min.Y-padY), min(h, e.Y-b.Min.Y+e.H+padY)
		for y := y0; y < y1; y++ {
			row := covered[y*w : y*w+w]
			for x := x0; x < x1; x++ {
				row[x] = true
			}
		}
	}
	isInk := func(x, y int) bool {
		if covered[y*w+x] {
			return false
		}
		o := y*img.Stride + x*4
		p := img.Pix[o : o+3 : o+3]
		return (int(p[0])*299+int(p[1])*587+int(p[2])*114)/1000 < thr
	}

	// Rows with uncovered ink, grouped into bands.
	rowInk := make([]int, h)
	for y := 0; y < h; y++ {
		n := 0
		for x := 0; x < w; x += 2 {
			if isInk(x, y) {
				n++
			}
		}
		rowInk[y] = n
	}
	type band struct{ y0, y1 int }
	var bands []band
	minRow := 2
	for y := 0; y < h; {
		if rowInk[y] < minRow {
			y++
			continue
		}
		y0 := y
		gap := 0
		for y < h && gap <= 2 {
			if rowInk[y] >= minRow {
				gap = 0
			} else {
				gap++
			}
			y++
		}
		y1 := y - gap
		bh := y1 - y0
		if bh*2 >= medH && bh <= 4*medH {
			bands = append(bands, band{y0, y1})
		}
	}

	type region struct {
		x0, y0, x1, y1 int
		ink            int
	}
	var regions []region
	for _, bd := range bands {
		bh := bd.y1 - bd.y0
		colInk := make([]bool, w)
		for x := 0; x < w; x++ {
			for y := bd.y0; y < bd.y1; y++ {
				if isInk(x, y) {
					colInk[x] = true
					break
				}
			}
		}
		// Split the band at blank stretches wider than three line heights.
		for x := 0; x < w; {
			if !colInk[x] {
				x++
				continue
			}
			x0, last, runs, inkCols := x, x, 0, 0
			for x < w && x-last <= 3*bh {
				if colInk[x] {
					if x == x0 || !colInk[x-1] {
						runs++
					}
					last = x
					inkCols++
				}
				x++
			}
			x1 := last + 1
			rw := x1 - x0
			if rw < 3*bh || runs < 3 || inkCols*20 > rw*19 {
				continue
			}
			dark := 0
			for y := bd.y0; y < bd.y1; y++ {
				for xx := x0; xx < x1; xx++ {
					if isInk(xx, y) {
						dark++
					}
				}
			}
			// Text covers a fraction of its box; a photograph or a
			// filled bar covers most of it.
			if dark*100 > rw*bh*45 || dark*100 < rw*bh*3 {
				continue
			}
			// Only whole lines: ink next to words read on the same line is
			// part of that line, whose boxes did not reach it, and reading
			// it again would repeat them.
			if lineHasReadWords(existing, b.Min, x0-3*bh, bd.y0, x1+3*bh, bd.y1) {
				continue
			}
			regions = append(regions, region{x0, bd.y0, x1, bd.y1, dark})
		}
	}
	if len(regions) == 0 {
		return existing
	}
	sort.SliceStable(regions, func(i, j int) bool { return regions[i].ink > regions[j].ink })
	if len(regions) > maxUnreadLines {
		regions = regions[:maxUnreadLines]
	}
	sort.SliceStable(regions, func(i, j int) bool { return regions[i].y0 < regions[j].y0 })

	nextBlock := 2000
	for _, e := range existing {
		if e.Block >= nextBlock {
			nextBlock = e.Block + 10
		}
	}
	eng := engineForScript(engine, dominantWordScript(existing))
	out := existing
	// read OCRs [rx0,rx1) x [ry0,ry1) on its own and returns its words in
	// page coordinates with their character-weighted confidence.
	read := func(rx0, ry0, rx1, ry1, block int) ([]OCRLayoutWord, float64) {
		bh := ry1 - ry0
		pad := max(16, bh/2)
		x0, y0 := max(0, rx0-pad/2), max(0, ry0-pad/2)
		x1, y1 := min(w, rx1+pad/2), min(h, ry1+pad/2)
		cw, ch := x1-x0, y1-y0
		crop := image.NewNRGBA(image.Rect(0, 0, cw+2*pad, ch+2*pad))
		for i := range crop.Pix {
			crop.Pix[i] = 255
		}
		for y := 0; y < ch; y++ {
			so := (y0+y)*img.Stride + x0*4
			do := (y+pad)*crop.Stride + pad*4
			copy(crop.Pix[do:do+cw*4], img.Pix[so:so+cw*4])
		}
		scale := 1.0
		if effDPI > 0 && effDPI < 220 {
			if s := math.Min(2.5, 260.0/effDPI); s > 1.15 {
				scale = s
				crop = upscaleForOCR(crop, scale)
			}
		}
		lay, err := recognizeLayoutContext(ctx, eng, crop)
		if err != nil {
			return nil, 0
		}
		rawLine := false
		if len(lay.Words) == 0 {
			// Tesseract's layout analysis returns nothing for some lines
			// even on their own ("سيعقد الاجتماع العام للمساهمين يوم 15
			// مارس 2025 في", at any padding or scale), and reads them as
			// a raw line (PSM 13).
			if ws, err := recognizeCropContext(ctx, eng, crop, 13); err == nil {
				for _, w := range ws {
					lay.Words = append(lay.Words, OCRLayoutWord{OCRWord: w})
				}
				rawLine = true
			}
		}
		inv := 1.0 / scale
		var got []OCRLayoutWord
		sumConf, chars := 0.0, 0
		for _, sw := range lay.Words {
			t := cleanOCRText(sw.Text)
			if t == "" || !strings.ContainsFunc(t, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
				continue
			}
			gx := x0 + int(math.Round(float64(sw.X)*inv)) - pad
			gy := y0 + int(math.Round(float64(sw.Y)*inv)) - pad
			gw := max(1, int(math.Round(float64(sw.W)*inv)))
			gh := max(1, int(math.Round(float64(sw.H)*inv)))
			if gx+gw <= x0 || gx >= x1 || gy+gh <= y0 || gy >= y1 {
				continue
			}
			if rawLine {
				// Raw-line boxes span the whole crop, padding included.
				top, bot := max(gy, ry0), min(gy+gh, ry1)
				if bot <= top {
					continue
				}
				gy, gh = top, bot-top
				sw.Baseline = 0
			}
			sw.X, sw.Y, sw.W, sw.H = gx+b.Min.X, gy+b.Min.Y, gw, gh
			if sw.Baseline > 0 {
				sw.Baseline = y0 + int(math.Round(float64(sw.Baseline)*inv)) - pad + b.Min.Y
			}
			sw.Block = block
			sw.Paragraph = max(sw.Paragraph, 1)
			sw.Line = max(sw.Line, 1)
			n := len([]rune(t))
			sumConf += sw.Confidence * float64(n)
			chars += n
			got = append(got, sw)
		}
		if chars == 0 {
			return nil, 0
		}
		return got, sumConf / float64(chars)
	}

	for ri, rc := range regions {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		block := nextBlock + ri*10
		got, conf := read(rc.x0, rc.y0, rc.x1, rc.y1, block)
		if conf < 0.6 {
			continue
		}
		out = append(out, got...)
	}
	return out
}

// lineHasReadWords reports whether a word of words lies on the line
// [y0,y1) within [x0,x1): half or more of the line's height or the word's.
func lineHasReadWords(words []OCRLayoutWord, origin image.Point, x0, y0, x1, y1 int) bool {
	for _, e := range words {
		ex0, ey0 := e.X-origin.X, e.Y-origin.Y
		if ex0+e.W <= x0 || ex0 >= x1 {
			continue
		}
		ov := min(y1, ey0+e.H) - max(y0, ey0)
		if ov > 0 && (ov*2 >= y1-y0 || ov*2 >= e.H) {
			return true
		}
	}
	return false
}
