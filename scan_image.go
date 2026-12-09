package gopdf

import (
	"image"
	"image/color"
	"math"
	"sort"
	"strings"
)

// Pure-Go image normalization, paper-color estimation, deskew, rotation,
// low-DPI OCR upscaling, and structural rule/border detection.

// toNRGBA converts any image.Image into a dense 0-origin *image.NRGBA.
func toNRGBA(src image.Image) *image.NRGBA {
	if src == nil {
		return image.NewNRGBA(image.Rect(0, 0, 0, 0))
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if w <= 0 || h <= 0 {
		return dst
	}
	if n, ok := src.(*image.NRGBA); ok {
		minXOff := (b.Min.X - n.Rect.Min.X) * 4
		if b.Min.X == 0 && b.Min.Y == 0 && n.Rect.Min.X == 0 && n.Rect.Min.Y == 0 &&
			n.Stride == dst.Stride && len(n.Pix) >= len(dst.Pix) {
			allOpaque := true
			for i := 3; i < len(dst.Pix); i += 4 {
				if n.Pix[i] != 255 {
					allOpaque = false
					break
				}
			}
			if allOpaque {
				copy(dst.Pix, n.Pix[:len(dst.Pix)])
				return dst
			}
		}
		for y := 0; y < h; y++ {
			sRow := (b.Min.Y+y-n.Rect.Min.Y)*n.Stride + minXOff
			dRow := y * dst.Stride
			for x := 0; x < w; x++ {
				so := sRow + x*4
				do := dRow + x*4
				a := n.Pix[so+3]
				if a == 255 {
					dst.Pix[do] = n.Pix[so]
					dst.Pix[do+1] = n.Pix[so+1]
					dst.Pix[do+2] = n.Pix[so+2]
					dst.Pix[do+3] = 255
				} else if a == 0 {
					dst.Pix[do] = 255
					dst.Pix[do+1] = 255
					dst.Pix[do+2] = 255
					dst.Pix[do+3] = 255
				} else {
					ai := int(a)
					inv := 255 - ai
					dst.Pix[do] = uint8((int(n.Pix[so])*ai + 255*inv + 127) / 255)
					dst.Pix[do+1] = uint8((int(n.Pix[so+1])*ai + 255*inv + 127) / 255)
					dst.Pix[do+2] = uint8((int(n.Pix[so+2])*ai + 255*inv + 127) / 255)
					dst.Pix[do+3] = 255
				}
			}
		}
		return dst
	}
	for y := 0; y < h; y++ {
		row := y * dst.Stride
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			off := row + x*4
			// Flatten transparent pixels onto white paper so OCR and inpainting
			// see the true visual appearance.
			if c.A < 255 {
				a := int(c.A)
				inv := 255 - a
				dst.Pix[off] = uint8((int(c.R)*a + 255*inv + 127) / 255)
				dst.Pix[off+1] = uint8((int(c.G)*a + 255*inv + 127) / 255)
				dst.Pix[off+2] = uint8((int(c.B)*a + 255*inv + 127) / 255)
				dst.Pix[off+3] = 255
			} else {
				dst.Pix[off] = c.R
				dst.Pix[off+1] = c.G
				dst.Pix[off+2] = c.B
				dst.Pix[off+3] = 255
			}
		}
	}
	return dst
}

// cloneNRGBA returns an independent 0-origin dense copy of src (or nil if src is nil).
func cloneNRGBA(src *image.NRGBA) *image.NRGBA {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if w <= 0 || h <= 0 {
		return dst
	}
	rowBytes := w * 4
	for y := 0; y < h; y++ {
		sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
		dOff := y * dst.Stride
		copy(dst.Pix[dOff:dOff+rowBytes], src.Pix[sOff:sOff+rowBytes])
	}
	return dst
}

// invertNRGBA returns a luminance-inverted 0-origin dense copy of src (used
// exclusively as OCR input on dark-background scans such as dark slides,
// blueprints, and inverted microfilm, while leaving the real page pixels untouched).
func invertNRGBA(src *image.NRGBA) *image.NRGBA {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if w <= 0 || h <= 0 {
		return dst
	}
	for y := 0; y < h; y++ {
		sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
		dOff := y * dst.Stride
		for x := 0; x < w; x++ {
			so := sOff + x*4
			do := dOff + x*4
			dst.Pix[do] = 255 - src.Pix[so]
			dst.Pix[do+1] = 255 - src.Pix[so+1]
			dst.Pix[do+2] = 255 - src.Pix[so+2]
			dst.Pix[do+3] = src.Pix[so+3]
		}
	}
	return dst
}

// estimatePaperBackground estimates the dominant paper background color by
// taking the median of pixels sampled along the four outer margins and interior
// coarse grid.
func estimatePaperBackground(img *image.NRGBA) [3]uint8 {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return [3]uint8{255, 255, 255}
	}
	var rs, gs, bs []uint8
	sample := func(x, y int) {
		if x < 0 || y < 0 || x >= w || y >= h {
			return
		}
		off := y*img.Stride + x*4
		rs = append(rs, img.Pix[off])
		gs = append(gs, img.Pix[off+1])
		bs = append(bs, img.Pix[off+2])
	}
	stepX := max(1, w/64)
	stepY := max(1, h/64)
	// Outer strips (2% inside edges to avoid scanner black border edge).
	mx := max(2, w/50)
	my := max(2, h/50)
	if mx >= w/2 {
		mx = 0
	}
	if my >= h/2 {
		my = 0
	}
	for x := mx; x < w-mx; x += stepX {
		sample(x, my)
		sample(x, h-1-my)
	}
	for y := my; y < h-my; y += stepY {
		sample(mx, y)
		sample(w-1-mx, y)
	}
	// Coarse interior samples (helps if margins are colored banners).
	for y := my; y < h-my; y += max(1, h/16) {
		for x := mx; x < w-mx; x += max(1, w/16) {
			sample(x, y)
		}
	}
	if len(rs) == 0 {
		return [3]uint8{255, 255, 255}
	}
	// Prefer the brighter half (paper is usually brighter than ink/borders,
	// unless the page is genuinely dark-mode, in which case the median still
	// reflects the dominant background!). Using the 65th percentile handles
	// pages with ~20% dark ink/graphics cleanly while keeping tinted paper true.
	return [3]uint8{
		percentileU8(rs, 0.65),
		percentileU8(gs, 0.65),
		percentileU8(bs, 0.65),
	}
}

func percentileU8(vals []uint8, p float64) uint8 {
	n := len(vals)
	if n == 0 {
		return 255
	}
	var hist [256]int
	for _, v := range vals {
		hist[v]++
	}
	idx := int(math.Round(p * float64(n-1)))
	if idx < 0 {
		idx = 0
	} else if idx >= n {
		idx = n - 1
	}
	acc := 0
	for v := 0; v < 256; v++ {
		acc += hist[v]
		if acc > idx {
			return uint8(v)
		}
	}
	return 255
}

func medianU8(vals []uint8) uint8 {
	return percentileU8(vals, 0.5)
}

func rgbLuminance(r, g, b uint8) uint8 {
	return uint8((299*int(r) + 587*int(g) + 114*int(b) + 500) / 1000)
}

// rotate90 rotates img clockwise by 90, 180, or 270 degrees losslessly.
func rotate90(src *image.NRGBA, degCW int) *image.NRGBA {
	deg := ((degCW % 360) + 360) % 360
	if deg == 0 {
		return cloneNRGBA(src)
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	var dst *image.NRGBA
	switch deg {
	case 90:
		dst = image.NewNRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				so := y*src.Stride + x*4
				dx, dy := h-1-y, x
				do := dy*dst.Stride + dx*4
				copy(dst.Pix[do:do+4], src.Pix[so:so+4])
			}
		}
	case 180:
		dst = image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				so := y*src.Stride + x*4
				dx, dy := w-1-x, h-1-y
				do := dy*dst.Stride + dx*4
				copy(dst.Pix[do:do+4], src.Pix[so:so+4])
			}
		}
	case 270:
		dst = image.NewNRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				so := y*src.Stride + x*4
				dx, dy := y, w-1-x
				do := dy*dst.Stride + dx*4
				copy(dst.Pix[do:do+4], src.Pix[so:so+4])
			}
		}
	default:
		return cloneNRGBA(src)
	}
	return dst
}

// flipImage mirrors img horizontally and/or vertically.
func flipImage(src *image.NRGBA, flipX, flipY bool) *image.NRGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		sy := y
		if flipY {
			sy = h - 1 - y
		}
		for x := 0; x < w; x++ {
			sx := x
			if flipX {
				sx = w - 1 - x
			}
			so := sy*src.Stride + sx*4
			do := y*dst.Stride + x*4
			copy(dst.Pix[do:do+4], src.Pix[so:so+4])
		}
	}
	return dst
}

// upscaleForOCR bilinearly upscales a low-DPI scan image for sharper OCR
// recognition while preserving exact aspect ratio.
func upscaleForOCR(src *image.NRGBA, scale float64) *image.NRGBA {
	if scale <= 1.01 {
		return src
	}
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	dw := int(math.Round(float64(sw) * scale))
	dh := int(math.Round(float64(sh) * scale))
	if dw <= 0 || dh <= 0 {
		return src
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	invX := float64(sw) / float64(dw)
	invY := float64(sh) / float64(dh)
	for y := 0; y < dh; y++ {
		fy := (float64(y)+0.5)*invY - 0.5
		if fy < 0 {
			fy = 0
		}
		y0 := int(fy)
		if y0 >= sh-1 {
			y0 = sh - 1
		}
		y1 := min(y0+1, sh-1)
		wy := fy - float64(y0)
		if wy < 0 {
			wy = 0
		}
		for x := 0; x < dw; x++ {
			fx := (float64(x)+0.5)*invX - 0.5
			if fx < 0 {
				fx = 0
			}
			x0 := int(fx)
			if x0 >= sw-1 {
				x0 = sw - 1
			}
			x1 := min(x0+1, sw-1)
			wx := fx - float64(x0)
			if wx < 0 {
				wx = 0
			}
			o00 := y0*src.Stride + x0*4
			o10 := y0*src.Stride + x1*4
			o01 := y1*src.Stride + x0*4
			o11 := y1*src.Stride + x1*4
			w00 := (1 - wx) * (1 - wy)
			w10 := wx * (1 - wy)
			w01 := (1 - wx) * wy
			w11 := wx * wy
			do := y*dst.Stride + x*4
			for ch := 0; ch < 3; ch++ {
				v := float64(src.Pix[o00+ch])*w00 +
					float64(src.Pix[o10+ch])*w10 +
					float64(src.Pix[o01+ch])*w01 +
					float64(src.Pix[o11+ch])*w11
				dst.Pix[do+ch] = clampByte(v)
			}
			dst.Pix[do+3] = 255
		}
	}
	return dst
}

// colorDistSq returns squared RGB distance between two colors.
func colorDistSq(r1, g1, b1, r2, g2, b2 uint8) int {
	dr := int(r1) - int(r2)
	dg := int(g1) - int(g2)
	db := int(b1) - int(b2)
	return dr*dr + dg*dg + db*db
}

// detectSkewAngle estimates fine page tilt in degrees within [-12, +12] using
// the Postl horizontal projection gradient-energy method on a downsampled edge
// map. Returns the clockwise angle to rotate the image to make text lines
// horizontal (or 0 if the page is already straight or has too little text).
func detectSkewAngle(img *image.NRGBA, bg [3]uint8) float64 {
	sw, sh := img.Bounds().Dx(), img.Bounds().Dy()
	if sw < 64 || sh < 64 {
		return 0
	}
	// Downsample to ~520px wide for fast, clean projection evaluation.
	step := max(1, sw/520)
	dw, dh := sw/step, sh/step
	if dw < 32 || dh < 32 {
		return 0
	}

	// Build sparse list of contrasting edge/ink coordinates (focusing on
	// horizontal transitions where text lives, ignoring huge solid banners).
	type pt struct{ x, y float64 }
	pts := make([]pt, 0, dw*dh/16)
	cx, cy := float64(dw)/2, float64(dh)/2
	const edgeThresh = 32 * 32
	for y := 1; y < dh-1; y++ {
		sy := y * step
		for x := 1; x < dw-1; x++ {
			sx := x * step
			o := sy*img.Stride + sx*4
			r, g, b := img.Pix[o], img.Pix[o+1], img.Pix[o+2]
			// Must differ from paper AND have a vertical luminance edge
			// (text baselines/ascenders create strong vertical edges).
			if colorDistSq(r, g, b, bg[0], bg[1], bg[2]) < edgeThresh {
				continue
			}
			oUp := (sy-step)*img.Stride + sx*4
			if colorDistSq(r, g, b, img.Pix[oUp], img.Pix[oUp+1], img.Pix[oUp+2]) >= edgeThresh/2 {
				pts = append(pts, pt{float64(x) - cx, float64(y) - cy})
			}
		}
	}
	if len(pts) < 120 {
		return 0
	}
	// Cap points by deterministic striding if extremely dense.
	if len(pts) > 30000 {
		stride := len(pts) / 30000
		if stride < 2 {
			stride = 2
		}
		trimmed := make([]pt, 0, len(pts)/stride+1)
		for i := 0; i < len(pts); i += stride {
			trimmed = append(trimmed, pts[i])
		}
		pts = trimmed
	}

	diag := int(math.Hypot(float64(dw), float64(dh))) + 4
	bins := make([]int, diag)
	half := float64(diag) / 2

	score := func(deg float64) float64 {
		for i := range bins {
			bins[i] = 0
		}
		rad := deg * math.Pi / 180
		sn, cs := math.Sin(rad), math.Cos(rad)
		for _, p := range pts {
			// Rotating image clockwise by deg maps (x,y) -> y' = x*sin + y*cos.
			ry := int(math.Round(p.x*sn + p.y*cs + half))
			if ry >= 0 && ry < diag {
				bins[ry]++
			}
		}
		var energy float64
		for i := 1; i < diag; i++ {
			d := float64(bins[i] - bins[i-1])
			energy += d * d
		}
		return energy
	}

	zeroScore := score(0)
	if zeroScore <= 0 {
		return 0
	}

	bestDeg := 0.0
	bestScore := zeroScore
	// Coarse sweep [-12, +12] step 1.0 deg.
	for deg := -12.0; deg <= 12.0; deg += 1.0 {
		if deg == 0 {
			continue
		}
		s := score(deg)
		if s > bestScore {
			bestScore = s
			bestDeg = deg
		}
	}
	// Fine sweep around bestDeg ± 1.05 deg step 0.15 deg.
	center := bestDeg
	for deg := center - 1.05; deg <= center+1.051; deg += 0.15 {
		s := score(deg)
		if s > bestScore {
			bestScore = s
			bestDeg = deg
		}
	}

	// Only correct meaningful skew with a clear peak over 0 deg so clean
	// digital/straight scans are never unnecessarily resampled.
	if math.Abs(bestDeg) < 0.35 || bestScore < zeroScore*1.08 {
		return 0
	}
	return bestDeg
}

// rotateBilinear rotates src clockwise by degCW degrees around its center,
// filling out-of-bounds pixels with bg.
func rotateBilinear(src *image.NRGBA, degCW float64, bg [3]uint8) *image.NRGBA {
	if math.Abs(degCW) < 1e-4 {
		return cloneNRGBA(src)
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	rad := degCW * math.Pi / 180
	// Inverse map from dst -> src is counter-clockwise (-rad).
	cs, sn := math.Cos(rad), math.Sin(rad)
	cx, cy := float64(w-1)/2, float64(h-1)/2

	for y := 0; y < h; y++ {
		dy := float64(y) - cy
		for x := 0; x < w; x++ {
			dx := float64(x) - cx
			sx := dx*cs + dy*sn + cx
			sy := -dx*sn + dy*cs + cy
			do := y*dst.Stride + x*4
			if sx < 0 || sy < 0 || sx >= float64(w-1) || sy >= float64(h-1) {
				dst.Pix[do] = bg[0]
				dst.Pix[do+1] = bg[1]
				dst.Pix[do+2] = bg[2]
				dst.Pix[do+3] = 255
				continue
			}
			x0, y0 := int(sx), int(sy)
			wx, wy := sx-float64(x0), sy-float64(y0)
			o00 := y0*src.Stride + x0*4
			o10 := o00 + 4
			o01 := o00 + src.Stride
			o11 := o01 + 4
			w00 := (1 - wx) * (1 - wy)
			w10 := wx * (1 - wy)
			w01 := (1 - wx) * wy
			w11 := wx * wy
			for ch := 0; ch < 3; ch++ {
				v := float64(src.Pix[o00+ch])*w00 +
					float64(src.Pix[o10+ch])*w10 +
					float64(src.Pix[o01+ch])*w01 +
					float64(src.Pix[o11+ch])*w11
				dst.Pix[do+ch] = clampByte(v)
			}
			dst.Pix[do+3] = 255
		}
	}
	return dst
}

// detectedRule is a horizontal or vertical structural rule/border detected in
// a scanned page (pixel coordinates).
type detectedRule struct {
	x0, y0, x1, y1 int
	thickness      int
	color          Color
	horizontal     bool
}

// structuralLines holds detected horizontal and vertical rules/borders plus a
// per-pixel protection mask so text inpainting never erases table gridlines,
// underlines, or box borders.
type structuralLines struct {
	w, h   int
	mask   []bool
	hLines []detectedRule
	vLines []detectedRule
}

func (s *structuralLines) isProtected(x, y int) bool {
	if s == nil || x < 0 || y < 0 || x >= s.w || y >= s.h {
		return false
	}
	return s.mask[y*s.w+x]
}

// detectStructuralLines locates thin horizontal and vertical rules (table
// borders, form underlines, divider lines, box frames) without flagging thick
// solid color banners or text glyphs.
func detectStructuralLines(img *image.NRGBA, bg [3]uint8) *structuralLines {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	sl := &structuralLines{w: w, h: h, mask: make([]bool, w*h)}
	if w < 32 || h < 32 {
		return sl
	}

	minHLen := max(24, w/28)
	minVLen := max(18, h/60)
	maxThick := max(6, min(14, w/140))
	const contrastSq = 28 * 28

	// Helper checking whether pixel (x,y) differs strongly from a reference.
	differs := func(x1, y1, x2, y2 int) bool {
		o1 := y1*img.Stride + x1*4
		o2 := y2*img.Stride + x2*4
		return colorDistSq(img.Pix[o1], img.Pix[o1+1], img.Pix[o1+2],
			img.Pix[o2], img.Pix[o2+1], img.Pix[o2+2]) >= contrastSq
	}
	isNonBg := func(x, y int) bool {
		o := y*img.Stride + x*4
		return colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2], bg[0], bg[1], bg[2]) >= contrastSq
	}

	// 1. Horizontal thin-line candidates: pixel differs from bg AND has a
	// contrasting boundary within maxThick pixels both above and below (so
	// solid banners taller than maxThick are excluded, while crisp rules and
	// box edges are included!).
	type seg struct{ a, b, pos int }
	var hSegs []seg
	for y := 0; y < h; y++ {
		runStart := -1
		for x := 0; x <= w; x++ {
			ok := false
			if x < w && isNonBg(x, y) {
				// Verify thin vertical profile (at most maxThick contiguous
				// similar pixels vertically).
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
				// Thin line: bounded on both top & bottom within maxThick+1.
				if up > 0 && dn > 0 && up+dn-1 <= maxThick {
					ok = true
				}
			}
			if ok {
				if runStart < 0 {
					runStart = x
				}
			} else if runStart >= 0 {
				if x-runStart >= minHLen {
					hSegs = append(hSegs, seg{runStart, x - 1, y})
				}
				runStart = -1
			}
		}
	}

	// Merge vertically adjacent horizontal segments into rules.
	for _, s := range hSegs {
		merged := false
		for i := len(sl.hLines) - 1; i >= 0; i-- {
			r := &sl.hLines[i]
			if s.pos-r.y1 > 2 {
				break
			}
			if s.a <= r.x1+4 && s.b >= r.x0-4 {
				if s.a < r.x0 {
					r.x0 = s.a
				}
				if s.b > r.x1 {
					r.x1 = s.b
				}
				r.y1 = s.pos
				r.thickness = r.y1 - r.y0 + 1
				merged = true
				break
			}
		}
		if !merged {
			sl.hLines = append(sl.hLines, detectedRule{
				x0: s.a, y0: s.pos, x1: s.b, y1: s.pos,
				thickness: 1, horizontal: true,
			})
		}
	}

	// 2. Vertical thin-line candidates.
	var vSegs []seg
	for x := 0; x < w; x++ {
		runStart := -1
		for y := 0; y <= h; y++ {
			ok := false
			if y < h && isNonBg(x, y) {
				lt, rt := 0, 0
				for k := 1; k <= maxThick && x-k >= 0; k++ {
					if differs(x, y, x-k, y) {
						lt = k
						break
					}
				}
				for k := 1; k <= maxThick && x+k < w; k++ {
					if differs(x, y, x+k, y) {
						rt = k
						break
					}
				}
				if lt > 0 && rt > 0 && lt+rt-1 <= maxThick {
					ok = true
				}
			}
			if ok {
				if runStart < 0 {
					runStart = y
				}
			} else if runStart >= 0 {
				if y-runStart >= minVLen {
					vSegs = append(vSegs, seg{runStart, y - 1, x})
				}
				runStart = -1
			}
		}
	}

	for _, s := range vSegs {
		merged := false
		for i := len(sl.vLines) - 1; i >= 0; i-- {
			r := &sl.vLines[i]
			if s.pos-r.x1 > 2 {
				break
			}
			if s.a <= r.y1+4 && s.b >= r.y0-4 {
				if s.a < r.y0 {
					r.y0 = s.a
				}
				if s.b > r.y1 {
					r.y1 = s.b
				}
				r.x1 = s.pos
				r.thickness = r.x1 - r.x0 + 1
				merged = true
				break
			}
		}
		if !merged {
			sl.vLines = append(sl.vLines, detectedRule{
				x0: s.pos, y0: s.a, x1: s.pos, y1: s.b,
				thickness: 1, horizontal: false,
			})
		}
	}

	// Merge collinear horizontal and vertical segments split across line
	// intersections (e.g. table grid crossings).
	sl.hLines = mergeCollinearRules(sl.hLines, maxThick+6, true)
	sl.vLines = mergeCollinearRules(sl.vLines, maxThick+6, false)

	// Sample colors and drop false "cutout" segments (such as narrow colored
	// banner gaps between white letters inside a wide solid banner).
	sampleRuleColor := func(r *detectedRule) {
		var rs, gs, bs []uint8
		if r.horizontal {
			ym := (r.y0 + r.y1) / 2
			step := max(1, (r.x1-r.x0)/32)
			for x := r.x0; x <= r.x1; x += step {
				o := ym*img.Stride + x*4
				rs = append(rs, img.Pix[o])
				gs = append(gs, img.Pix[o+1])
				bs = append(bs, img.Pix[o+2])
			}
		} else {
			xm := (r.x0 + r.x1) / 2
			step := max(1, (r.y1-r.y0)/32)
			for y := r.y0; y <= r.y1; y += step {
				o := y*img.Stride + xm*4
				rs = append(rs, img.Pix[o])
				gs = append(gs, img.Pix[o+1])
				bs = append(bs, img.Pix[o+2])
			}
		}
		r.color = Color{R: medianU8(rs), G: medianU8(gs), B: medianU8(bs)}
	}

	// isBannerCutout checks whether a candidate rule is actually an untouched
	// background gap inside a much wider solid colored banner (same color
	// extends broadly past both ends of the segment).
	isBannerCutout := func(r detectedRule) bool {
		sameAt := func(x, y int) bool {
			if x < 0 || y < 0 || x >= w || y >= h {
				return false
			}
			o := y*img.Stride + x*4
			return colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2], r.color.R, r.color.G, r.color.B) < contrastSq
		}
		if r.horizontal {
			ym := (r.y0 + r.y1) / 2
			// If pixels well above & below BOTH ends match r.color, it sits inside a solid block.
			return sameAt(r.x0-4, ym-maxThick) && sameAt(r.x0-4, ym+maxThick) &&
				sameAt(r.x1+4, ym-maxThick) && sameAt(r.x1+4, ym+maxThick)
		}
		xm := (r.x0 + r.x1) / 2
		// For a vertical gap between bright glyphs on a dark banner, the dark
		// banner color continues smoothly across a wide horizontal strip both
		// above y0 and below y1!
		return sameAt(xm, r.y0-3) && sameAt(xm-maxThick, r.y0-3) && sameAt(xm+maxThick, r.y0-3) &&
			sameAt(xm, r.y1+3) && sameAt(xm-maxThick, r.y1+3) && sameAt(xm+maxThick, r.y1+3)
	}

	markRect := func(x0, y0, x1, y1 int) {
		x0 = max(0, x0-1)
		y0 = max(0, y0-1)
		x1 = min(w-1, x1+1)
		y1 = min(h-1, y1+1)
		for y := y0; y <= y1; y++ {
			row := y * w
			for x := x0; x <= x1; x++ {
				sl.mask[row+x] = true
			}
		}
	}
	bgLum := rgbLuminance(bg[0], bg[1], bg[2])
	isTranslucentStampRule := func(r detectedRule) bool {
		return bgLum >= 200 && isPastelWatermarkPixel(r.color.R, r.color.G, r.color.B)
	}
	keptH := sl.hLines[:0]
	for i := range sl.hLines {
		sampleRuleColor(&sl.hLines[i])
		if isBannerCutout(sl.hLines[i]) || isTranslucentStampRule(sl.hLines[i]) {
			continue
		}
		keptH = append(keptH, sl.hLines[i])
		markRect(sl.hLines[i].x0, sl.hLines[i].y0, sl.hLines[i].x1, sl.hLines[i].y1)
	}
	sl.hLines = keptH

	// Drop short vertical strokes that do not touch any horizontal rule:
	// tall uppercase stems ('I', 'l', '1') can exceed minVLen, whereas real
	// table borders, form boxes, and checkboxes either span a full column
	// height (>= standaloneVMin) or meet a horizontal rule at an endpoint.
	standaloneVMin := max(64, h/16)
	touchesHoriz := func(v detectedRule) bool {
		const tol = 2
		xm := (v.x0 + v.x1) / 2
		for _, hr := range keptH {
			if xm >= hr.x0-tol && xm <= hr.x1+tol {
				if absInt(v.y0-hr.y0) <= tol || absInt(v.y1-hr.y1) <= tol ||
					absInt(v.y0-hr.y1) <= tol || absInt(v.y1-hr.y0) <= tol ||
					(hr.y0 >= v.y0-tol && hr.y1 <= v.y1+tol) {
					return true
				}
			}
		}
		return false
	}

	keptV := sl.vLines[:0]
	for i := range sl.vLines {
		sampleRuleColor(&sl.vLines[i])
		if isBannerCutout(sl.vLines[i]) || isTranslucentStampRule(sl.vLines[i]) {
			continue
		}
		vLen := sl.vLines[i].y1 - sl.vLines[i].y0 + 1
		if vLen < standaloneVMin && !touchesHoriz(sl.vLines[i]) {
			continue
		}
		keptV = append(keptV, sl.vLines[i])
		markRect(sl.vLines[i].x0, sl.vLines[i].y0, sl.vLines[i].x1, sl.vLines[i].y1)
	}
	sl.vLines = keptV
	return sl
}

func pixelChroma(r, g, b uint8) uint8 {
	maxC, minC := r, r
	if g > maxC {
		maxC = g
	} else if g < minC {
		minC = g
	}
	if b > maxC {
		maxC = b
	} else if b < minC {
		minC = b
	}
	return maxC - minC
}

// isPastelWatermarkPixel reports whether (r, g, b) is a translucent light
// chromatic tint (such as a semi-transparent red, pink, cyan, or amber rubber
// stamp over white paper) rather than dark text ink or neutral paper/rules.
func isPastelWatermarkPixel(r, g, b uint8) bool {
	return rgbLuminance(r, g, b) >= 165 && pixelChroma(r, g, b) >= 28
}

// mergeCollinearRules joins segments on the same row/column that were split
// when crossing an orthogonal rule (such as a table grid intersection).
func mergeCollinearRules(in []detectedRule, maxGap int, horiz bool) []detectedRule {
	if len(in) < 2 {
		return in
	}
	rules := append([]detectedRule(nil), in...)
	if horiz {
		sort.Slice(rules, func(i, j int) bool {
			if absInt(rules[i].y0-rules[j].y0) > 3 {
				return rules[i].y0 < rules[j].y0
			}
			return rules[i].x0 < rules[j].x0
		})
	} else {
		sort.Slice(rules, func(i, j int) bool {
			if absInt(rules[i].x0-rules[j].x0) > 3 {
				return rules[i].x0 < rules[j].x0
			}
			return rules[i].y0 < rules[j].y0
		})
	}
	out := make([]detectedRule, 0, len(rules))
	for _, r := range rules {
		merged := false
		for i := len(out) - 1; i >= 0; i-- {
			p := &out[i]
			if horiz {
				if absInt(p.y0-r.y0) <= 3 && absInt(p.y1-r.y1) <= 3 && r.x0 <= p.x1+maxGap && r.x1 >= p.x0-maxGap {
					p.x0 = min(p.x0, r.x0)
					p.x1 = max(p.x1, r.x1)
					p.y0 = min(p.y0, r.y0)
					p.y1 = max(p.y1, r.y1)
					p.thickness = p.y1 - p.y0 + 1
					merged = true
					break
				}
			} else {
				if absInt(p.x0-r.x0) <= 3 && absInt(p.x1-r.x1) <= 3 && r.y0 <= p.y1+maxGap && r.y1 >= p.y0-maxGap {
					p.x0 = min(p.x0, r.x0)
					p.x1 = max(p.x1, r.x1)
					p.y0 = min(p.y0, r.y0)
					p.y1 = max(p.y1, r.y1)
					p.thickness = p.x1 - p.x0 + 1
					merged = true
					break
				}
			}
		}
		if !merged {
			out = append(out, r)
		}
	}
	return out
}

type speckReplacement struct {
	x, y    int
	r, g, b uint8
}

// findIsolatedSpecks locates 1px dark salt-and-pepper specks completely
// surrounded by 8 bright pixels without touching any connected 2px+ stroke
// (or even 1px connected hairlines).
func findIsolatedSpecks(src *image.NRGBA) []speckReplacement {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 3 || h < 3 {
		return nil
	}
	var specs []speckReplacement
	pix := src.Pix
	for y := 1; y < h-1; y++ {
		row := src.PixOffset(b.Min.X, b.Min.Y+y)
		for x := 1; x < w-1; x++ {
			off := row + x*4
			c := rgbLuminance(pix[off], pix[off+1], pix[off+2])
			// Only dark specks can have all 8 neighbors >= 170 and >= c+45.
			if c >= 200 {
				continue
			}
			var sr, sg, sb int
			isolated := true
			for dy := -1; dy <= 1 && isolated; dy++ {
				nRow := src.PixOffset(b.Min.X, b.Min.Y+y+dy)
				for dx := -1; dx <= 1; dx++ {
					if dx == 0 && dy == 0 {
						continue
					}
					no := nRow + (x+dx)*4
					nr, ng, nb := pix[no], pix[no+1], pix[no+2]
					nl := rgbLuminance(nr, ng, nb)
					if nl < 170 || int(nl)-int(c) < 45 {
						isolated = false
						break
					}
					sr += int(nr)
					sg += int(ng)
					sb += int(nb)
				}
			}
			if isolated {
				specs = append(specs, speckReplacement{
					x: x,
					y: y,
					r: uint8((sr + 4) / 8),
					g: uint8((sg + 4) / 8),
					b: uint8((sb + 4) / 8),
				})
			}
		}
	}
	return specs
}

// despeckleForOCR removes isolated 1px dark specks (common in noisy 1-bit fax
// and photocopy scans) surrounded by 8 bright pixels while preserving all
// connected strokes untouched. Never mutates src.
func despeckleForOCR(src *image.NRGBA) *image.NRGBA {
	if src == nil {
		return image.NewNRGBA(image.Rect(0, 0, 0, 0))
	}
	dst := cloneNRGBA(src)
	for _, s := range findIsolatedSpecks(src) {
		off := s.y*dst.Stride + s.x*4
		dst.Pix[off] = s.r
		dst.Pix[off+1] = s.g
		dst.Pix[off+2] = s.b
		dst.Pix[off+3] = 255
	}
	return dst
}

// preprocessForOCR produces a clean, light-background, high-contrast copy of
// src tailored exclusively for OCR while leaving src completely untouched for
// visual template preservation:
//   - Dark-background scans (paper luminance < 95) are luminance-inverted.
//   - Uneven lighting / shadow gradients (e.g. phone photos, book spine shadows)
//     are normalized via a 3x3-smoothed coarse 32x32 block 85th-percentile
//     illumination surface when page-wide illumination variance exceeds 28.
//   - Isolated 1px dark fax specks are removed without affecting real strokes.
func preprocessForOCR(src *image.NRGBA, bg [3]uint8) *image.NRGBA {
	if src == nil {
		return image.NewNRGBA(image.Rect(0, 0, 0, 0))
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return cloneNRGBA(src)
	}

	work := src
	owned := false
	workBg := bg
	paperLum := 0.299*float64(bg[0]) + 0.587*float64(bg[1]) + 0.114*float64(bg[2])
	if paperLum < 95 {
		work = invertNRGBA(src)
		owned = true
		workBg = [3]uint8{255 - bg[0], 255 - bg[1], 255 - bg[2]}
	}

	const blockSize = 32
	gw := (w + blockSize - 1) / blockSize
	gh := (h + blockSize - 1) / blockSize
	if gw >= 2 || gh >= 2 {
		nBlocks := gw * gh
		blockBg := make([]float64, nBlocks)
		blockHighChroma := make([]bool, nBlocks)
		pix := work.Pix
		stride := work.Stride

		for by := 0; by < gh; by++ {
			y0 := by * blockSize
			y1 := min(h, y0+blockSize)
			for bx := 0; bx < gw; bx++ {
				x0 := bx * blockSize
				x1 := min(w, x0+blockSize)
				var hist [256]int
				total := 0
				highChroma := 0
				for y := y0; y < y1; y++ {
					row := y * stride
					for x := x0; x < x1; x++ {
						o := row + x*4
						r, g, b := pix[o], pix[o+1], pix[o+2]
						hist[rgbLuminance(r, g, b)]++
						mx := max(int(r), max(int(g), int(b)))
						mn := min(int(r), min(int(g), int(b)))
						if mx-mn > 55 {
							highChroma++
						}
						total++
					}
				}
				if total == 0 {
					blockBg[by*gw+bx] = 255
					continue
				}
				target := int(math.Round(0.85 * float64(total-1)))
				acc := 0
				p85 := 255
				for v := 0; v < 256; v++ {
					acc += hist[v]
					if acc > target {
						p85 = v
						break
					}
				}
				idx := by*gw + bx
				blockBg[idx] = float64(p85)
				if highChroma*100 >= total*55 {
					blockHighChroma[idx] = true
				}
			}
		}

		// Protect dark solid graphic/banner blocks from corrupting the paper
		// illumination surface or falsely triggering normalization on clean pages.
		sortedBg := make([]float64, nBlocks)
		copy(sortedBg, blockBg)
		sort.Float64s(sortedBg)
		p90 := sortedBg[int(math.Round(0.90*float64(nBlocks-1)))]
		paperChroma := max(int(workBg[0]), max(int(workBg[1]), int(workBg[2]))) - min(int(workBg[0]), min(int(workBg[1]), int(workBg[2])))

		if p90 >= 150 {
			isOutlier := make([]bool, nBlocks)
			outlierCount := 0
			for i := 0; i < nBlocks; i++ {
				if blockBg[i] < 60 || (blockBg[i] < 115 && blockHighChroma[i] && paperChroma < 45) {
					isOutlier[i] = true
					outlierCount++
				}
			}
			if outlierCount > 0 && outlierCount*2 < nBlocks {
				// Fill dark graphic outlier blocks from nearest valid paper blocks via BFS.
				filled := make([]bool, nBlocks)
				queue := make([]int, 0, nBlocks)
				for i := 0; i < nBlocks; i++ {
					if !isOutlier[i] {
						filled[i] = true
						queue = append(queue, i)
					}
				}
				for head := 0; head < len(queue); head++ {
					cur := queue[head]
					cx, cy := cur%gw, cur/gw
					val := blockBg[cur]
					if cx > 0 && !filled[cur-1] {
						filled[cur-1] = true
						blockBg[cur-1] = val
						queue = append(queue, cur-1)
					}
					if cx+1 < gw && !filled[cur+1] {
						filled[cur+1] = true
						blockBg[cur+1] = val
						queue = append(queue, cur+1)
					}
					if cy > 0 && !filled[cur-gw] {
						filled[cur-gw] = true
						blockBg[cur-gw] = val
						queue = append(queue, cur-gw)
					}
					if cy+1 < gh && !filled[cur+gw] {
						filled[cur+gw] = true
						blockBg[cur+gw] = val
						queue = append(queue, cur+gw)
					}
				}
			}
		}

		// 3x3 weighted smoothing of the coarse background surface.
		smoothBg := make([]float64, nBlocks)
		for by := 0; by < gh; by++ {
			ym := max(0, by-1)
			yp := min(gh-1, by+1)
			for bx := 0; bx < gw; bx++ {
				xm := max(0, bx-1)
				xp := min(gw-1, bx+1)
				s := blockBg[ym*gw+xm] + 2*blockBg[ym*gw+bx] + blockBg[ym*gw+xp] +
					2*blockBg[by*gw+xm] + 4*blockBg[by*gw+bx] + 2*blockBg[by*gw+xp] +
					blockBg[yp*gw+xm] + 2*blockBg[yp*gw+bx] + blockBg[yp*gw+xp]
				smoothBg[by*gw+bx] = s / 16.0
			}
		}

		// Measure robust illumination spread across the page.
		copy(sortedBg, smoothBg)
		sort.Float64s(sortedBg)
		lowIdx := int(math.Round(0.05 * float64(nBlocks-1)))
		highIdx := int(math.Round(0.98 * float64(nBlocks-1)))
		spread := sortedBg[highIdx] - sortedBg[lowIdx]

		if spread > 28 {
			dst := work
			if !owned {
				dst = image.NewNRGBA(image.Rect(0, 0, w, h))
			}
			// Precompute horizontal bilinear interpolation parameters.
			x0s := make([]int, w)
			x1s := make([]int, w)
			wxs := make([]float64, w)
			for x := 0; x < w; x++ {
				gx := (float64(x)+0.5)/float64(blockSize) - 0.5
				if gx < 0 {
					gx = 0
				}
				x0 := int(gx)
				if x0 >= gw-1 {
					x0 = gw - 1
				}
				x1 := min(x0+1, gw-1)
				wx := gx - float64(x0)
				if wx < 0 {
					wx = 0
				} else if wx > 1 {
					wx = 1
				}
				x0s[x], x1s[x], wxs[x] = x0, x1, wx
			}

			for y := 0; y < h; y++ {
				gy := (float64(y)+0.5)/float64(blockSize) - 0.5
				if gy < 0 {
					gy = 0
				}
				y0 := int(gy)
				if y0 >= gh-1 {
					y0 = gh - 1
				}
				y1 := min(y0+1, gh-1)
				wy := gy - float64(y0)
				if wy < 0 {
					wy = 0
				} else if wy > 1 {
					wy = 1
				}
				r0 := y0 * gw
				r1 := y1 * gw
				sRow := y * work.Stride
				dRow := y * dst.Stride
				for x := 0; x < w; x++ {
					x0, x1, wx := x0s[x], x1s[x], wxs[x]
					top := smoothBg[r0+x0]*(1-wx) + smoothBg[r0+x1]*wx
					bot := smoothBg[r1+x0]*(1-wx) + smoothBg[r1+x1]*wx
					localBg := top*(1-wy) + bot*wy
					if localBg < 32 {
						localBg = 32
					}
					so := sRow + x*4
					lum := 0.299*float64(work.Pix[so]) + 0.587*float64(work.Pix[so+1]) + 0.114*float64(work.Pix[so+2])
					v := clampByte(255.0 * lum / localBg)
					do := dRow + x*4
					dst.Pix[do] = v
					dst.Pix[do+1] = v
					dst.Pix[do+2] = v
					dst.Pix[do+3] = 255
				}
			}
			work = dst
			owned = true
		}
	}

	specks := findIsolatedSpecks(work)
	if !owned {
		work = cloneNRGBA(work)
	}
	for _, s := range specks {
		off := s.y*work.Stride + s.x*4
		work.Pix[off] = s.r
		work.Pix[off+1] = s.g
		work.Pix[off+2] = s.b
		work.Pix[off+3] = 255
	}
	return work
}

// detectDarkTextRegions locates large dark/saturated filled rectangles on a
// light page (paper luminance >= 120) that contain contrasting light ink pixels
// (such as white-on-navy header banners or dark table headers), enabling a
// targeted inverted OCR pass so light-on-dark titles are never missed.
func detectDarkTextRegions(img *image.NRGBA, bg [3]uint8) []image.Rectangle {
	if img == nil {
		return nil
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w < 80 || h < 24 {
		return nil
	}
	paperLum := 0.299*float64(bg[0]) + 0.587*float64(bg[1]) + 0.114*float64(bg[2])
	if paperLum < 120 {
		return nil
	}

	// Precompute luminance once for fast coarse grid + exact pixel validation.
	lum := make([]uint8, w*h)
	pix := img.Pix
	stride := img.Stride
	for y := 0; y < h; y++ {
		sRow := y * stride
		lRow := y * w
		for x := 0; x < w; x++ {
			o := sRow + x*4
			lum[lRow+x] = rgbLuminance(pix[o], pix[o+1], pix[o+2])
		}
	}

	darkLimit := 115
	if int(paperLum)-35 < darkLimit {
		darkLimit = int(paperLum) - 35
	}
	if darkLimit < 30 {
		return nil
	}

	const cell = 4
	gw := (w + cell - 1) / cell
	gh := (h + cell - 1) / cell
	darkCell := make([]bool, gw*gh)

	for by := 0; by < gh; by++ {
		y0 := by * cell
		y1 := min(h, y0+cell)
		for bx := 0; bx < gw; bx++ {
			x0 := bx * cell
			x1 := min(w, x0+cell)
			darkPx, total := 0, 0
			for y := y0; y < y1; y++ {
				row := y * w
				for x := x0; x < x1; x++ {
					if int(lum[row+x]) < darkLimit {
						darkPx++
					}
					total++
				}
			}
			// Require >= 62.5% dark pixels per 4x4 cell so 1-2px dark table rules
			// and normal body-text strokes do not merge into solid dark blobs.
			if total > 0 && darkPx*16 >= total*10 {
				darkCell[by*gw+bx] = true
			}
		}
	}

	// Find connected components on the coarse dark grid. Allow a 2-cell
	// horizontal bridge to span tall white strokes inside narrow dark banners
	// while keeping vertically separate boxes distinct.
	vis := make([]bool, gw*gh)
	queue := make([]int, 0, 256)
	var out []image.Rectangle

	rowDarkFrac := func(y, x0, x1 int) float64 {
		row := y * w
		dark := 0
		n := x1 - x0 + 1
		if n <= 0 {
			return 0
		}
		for x := x0; x <= x1; x++ {
			if int(lum[row+x]) < darkLimit {
				dark++
			}
		}
		return float64(dark) / float64(n)
	}
	colDarkFrac := func(x, y0, y1 int) float64 {
		dark := 0
		n := y1 - y0 + 1
		if n <= 0 {
			return 0
		}
		for y := y0; y <= y1; y++ {
			if int(lum[y*w+x]) < darkLimit {
				dark++
			}
		}
		return float64(dark) / float64(n)
	}

	validateCandidate := func(x0, y0, x1, y1 int) (image.Rectangle, bool) {
		// Trim sparse border columns/rows and tightly snap to banner edges.
		for x0 < x1 && colDarkFrac(x0, y0, y1) < 0.45 {
			x0++
		}
		for x1 > x0 && colDarkFrac(x1, y0, y1) < 0.45 {
			x1--
		}
		for y0 < y1 && rowDarkFrac(y0, x0, x1) < 0.45 {
			y0++
		}
		for y1 > y0 && rowDarkFrac(y1, x0, x1) < 0.45 {
			y1--
		}
		// Gently expand up to 3px if 4x4 grid missed the true dark edge.
		for step := 0; step < 3 && y0 > 0 && rowDarkFrac(y0-1, x0, x1) >= 0.50; step++ {
			y0--
		}
		for step := 0; step < 3 && y1+1 < h && rowDarkFrac(y1+1, x0, x1) >= 0.50; step++ {
			y1++
		}
		for step := 0; step < 3 && x0 > 0 && colDarkFrac(x0-1, y0, y1) >= 0.50; step++ {
			x0--
		}
		for step := 0; step < 3 && x1+1 < w && colDarkFrac(x1+1, y0, y1) >= 0.50; step++ {
			x1++
		}

		bw := x1 - x0 + 1
		bh := y1 - y0 + 1
		if bw < 80 || bh < 24 {
			return image.Rectangle{}, false
		}

		// Compute luminance histogram across the rectangle to verify solid dark interior.
		var hist [256]int
		darkPx := 0
		total := bw * bh
		for y := y0; y <= y1; y++ {
			row := y * w
			for x := x0; x <= x1; x++ {
				v := lum[row+x]
				hist[v]++
				if int(v) < 115 {
					darkPx++
				}
			}
		}
		if darkPx*100 < total*55 {
			return image.Rectangle{}, false
		}

		histPct := func(p float64) int {
			target := int(math.Round(p * float64(total-1)))
			acc := 0
			for v := 0; v < 256; v++ {
				acc += hist[v]
				if acc > target {
					return v
				}
			}
			return 255
		}
		medLum := histPct(0.50)
		if medLum >= 115 {
			return image.Rectangle{}, false
		}
		bannerBgLum := histPct(0.30)

		// Verify contrasting light ink pixels inside the interior (skipping
		// a 2px outer border so anti-aliased edges against light paper never count).
		ix0, iy0 := x0+2, y0+2
		ix1, iy1 := x1-2, y1-2
		if ix1 <= ix0 || iy1 <= iy0 {
			return image.Rectangle{}, false
		}
		lightThresh := max(135, bannerBgLum+70)
		lightConnected := 0
		lightEdges := 0
		interiorTotal := (ix1 - ix0 + 1) * (iy1 - iy0 + 1)

		for y := iy0; y <= iy1; y++ {
			row := y * w
			for x := ix0; x <= ix1; x++ {
				if int(lum[row+x]) < lightThresh {
					continue
				}
				// Ignore isolated 1px bright specks; real glyphs have connected light strokes.
				hasLightNb := false
				for dy := -1; dy <= 1 && !hasLightNb; dy++ {
					nRow := (y + dy) * w
					for dx := -1; dx <= 1; dx++ {
						if dx == 0 && dy == 0 {
							continue
						}
						if int(lum[nRow+x+dx]) >= lightThresh {
							hasLightNb = true
							break
						}
					}
				}
				if !hasLightNb {
					continue
				}
				lightConnected++
				if int(lum[row+x-1]) < 115 || int(lum[row+x+1]) < 115 {
					lightEdges++
				}
			}
		}
		if lightConnected < 16 || lightEdges < 8 || lightConnected*100 > interiorTotal*45 {
			return image.Rectangle{}, false
		}
		return image.Rect(x0, y0, x1+1, y1+1), true
	}

	for sy := 0; sy < gh; sy++ {
		for sx := 0; sx < gw; sx++ {
			start := sy*gw + sx
			if !darkCell[start] || vis[start] {
				continue
			}
			vis[start] = true
			queue = append(queue[:0], start)
			cx0, cy0, cx1, cy1 := sx, sy, sx, sy
			for head := 0; head < len(queue); head++ {
				cur := queue[head]
				cx, cy := cur%gw, cur/gw
				if cx < cx0 {
					cx0 = cx
				}
				if cx > cx1 {
					cx1 = cx
				}
				if cy < cy0 {
					cy0 = cy
				}
				if cy > cy1 {
					cy1 = cy
				}
				for dy := -1; dy <= 1; dy++ {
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
						if darkCell[ni] && !vis[ni] {
							vis[ni] = true
							queue = append(queue, ni)
						}
					}
				}
			}

			px0 := max(0, cx0*cell)
			py0 := max(0, cy0*cell)
			px1 := min(w-1, (cx1+1)*cell-1)
			py1 := min(h-1, (cy1+1)*cell-1)
			if px1-px0+1 < 72 || py1-py0+1 < 16 {
				continue
			}

			if rect, ok := validateCandidate(px0, py0, px1, py1); ok {
				out = append(out, rect)
				continue
			}

			// Fallback for compound shapes (e.g., two dark banners linked by a
			// thick vertical border): split into maximal dense horizontal bands.
			bandStart := -1
			for y := py0; y <= py1+1; y++ {
				dense := y <= py1 && rowDarkFrac(y, px0, px1) >= 0.32
				if dense {
					if bandStart < 0 {
						bandStart = y
					}
				} else if bandStart >= 0 {
					if y-bandStart >= 20 {
						if rect, ok := validateCandidate(px0, bandStart, px1, y-1); ok {
							out = append(out, rect)
						}
					}
					bandStart = -1
				}
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Min.Y != out[j].Min.Y {
			return out[i].Min.Y < out[j].Min.Y
		}
		return out[i].Min.X < out[j].Min.X
	})
	return out
}

// estimateSkewFromWords estimates fine page skew in degrees within [-12, +12]
// from the median baseline slope across horizontally neighboring OCR words on
// the same visual line. Matches detectSkewAngle's sign convention: returns the
// clockwise angle to pass to rotateBilinear to make text lines horizontal (or
// 0 when the page is straight or has too few coherent word pairs).
func estimateSkewFromWords(words []OCRLayoutWord) float64 {
	if len(words) < 2 {
		return 0
	}
	valid := make([]OCRLayoutWord, 0, len(words))
	hasLayoutIDs := false
	for _, w := range words {
		if strings.TrimSpace(w.Text) == "" || w.W < 2 || w.H < 4 {
			continue
		}
		if w.Block > 0 || w.Paragraph > 0 || w.Line > 0 {
			hasLayoutIDs = true
		}
		valid = append(valid, w)
	}
	if len(valid) < 2 {
		return 0
	}

	var chains [][]OCRLayoutWord
	if hasLayoutIDs {
		type lineKey struct{ b, p, l int }
		order := make([]lineKey, 0)
		byKey := make(map[lineKey][]OCRLayoutWord)
		for _, w := range valid {
			k := lineKey{w.Block, w.Paragraph, w.Line}
			if _, ok := byKey[k]; !ok {
				order = append(order, k)
			}
			byKey[k] = append(byKey[k], w)
		}
		for _, k := range order {
			g := byKey[k]
			if len(g) < 2 {
				continue
			}
			sort.SliceStable(g, func(i, j int) bool {
				return g[i].X+g[i].W/2 < g[j].X+g[j].W/2
			})
			start := 0
			for i := 1; i <= len(g); i++ {
				split := i == len(g)
				if !split {
					prev, cur := g[i-1], g[i]
					avgH := 0.5 * float64(prev.H+cur.H)
					gapX := float64(cur.X - (prev.X + prev.W))
					minH := min(prev.H, cur.H)
					maxH := max(prev.H, cur.H)
					if gapX > math.Max(avgH*4.5, 120) || float64(maxH) > float64(minH)*1.8 {
						split = true
					}
				}
				if split {
					if i-start >= 2 {
						chains = append(chains, g[start:i])
					}
					start = i
				}
			}
		}
	} else {
		// No layout IDs: link each word to its closest horizontally adjacent
		// right-hand neighbor within plausible ±12.5 deg skew.
		n := len(valid)
		sort.SliceStable(valid, func(i, j int) bool {
			if valid[i].X != valid[j].X {
				return valid[i].X < valid[j].X
			}
			return valid[i].Y < valid[j].Y
		})
		nextIdx := make([]int, n)
		nextCost := make([]float64, n)
		prevIdx := make([]int, n)
		prevCost := make([]float64, n)
		for i := range nextIdx {
			nextIdx[i] = -1
			prevIdx[i] = -1
			nextCost[i] = math.Inf(1)
			prevCost[i] = math.Inf(1)
		}
		for i := 0; i < n; i++ {
			a := valid[i]
			ax := float64(a.X) + 0.5*float64(a.W)
			ay := float64(a.Y) + 0.5*float64(a.H)
			// Upper bound on maxGap across any compatible neighbor b (b.H <= 1.65*a.H).
			maxPossibleGap := math.Max(float64(a.H)*5.5, 100)
			bestJ := -1
			bestCost := math.Inf(1)
			for j := i + 1; j < n; j++ {
				b := valid[j]
				gapX := float64(b.X - (a.X + a.W))
				if gapX > maxPossibleGap {
					break
				}
				avgH := 0.5 * float64(a.H+b.H)
				maxGap := math.Max(avgH*4.0, 95)
				if gapX > maxGap || gapX < -avgH*0.25 {
					continue
				}
				minH := min(a.H, b.H)
				maxH := max(a.H, b.H)
				if float64(maxH) > float64(minH)*1.65 {
					continue
				}
				bx := float64(b.X) + 0.5*float64(b.W)
				dx := bx - ax
				if dx < math.Max(10, avgH*0.5) {
					continue
				}
				by := float64(b.Y) + 0.5*float64(b.H)
				dy := math.Abs(by - ay)
				// tan(12.5 deg) ≈ 0.2217; allow small vertical jitter for short dx.
				if dy > dx*0.23+avgH*0.45 {
					continue
				}
				effGap := gapX
				if effGap < 0 {
					effGap = 0
				}
				cost := math.Hypot(effGap, 2.5*dy)
				if cost < bestCost {
					bestCost = cost
					bestJ = j
				}
			}
			if bestJ >= 0 {
				if bestCost < prevCost[bestJ] {
					if oldPrev := prevIdx[bestJ]; oldPrev >= 0 {
						nextIdx[oldPrev] = -1
					}
					nextIdx[i] = bestJ
					nextCost[i] = bestCost
					prevIdx[bestJ] = i
					prevCost[bestJ] = bestCost
				}
			}
		}
		for i := 0; i < n; i++ {
			if prevIdx[i] >= 0 || nextIdx[i] < 0 {
				continue
			}
			chain := make([]OCRLayoutWord, 0, 8)
			for cur := i; cur >= 0; cur = nextIdx[cur] {
				chain = append(chain, valid[cur])
			}
			if len(chain) >= 2 {
				chains = append(chains, chain)
			}
		}
	}

	pairCorrection := func(a, b OCRLayoutWord) (float64, bool) {
		ax := float64(a.X) + 0.5*float64(a.W)
		bx := float64(b.X) + 0.5*float64(b.W)
		dx := bx - ax
		avgH := 0.5 * float64(a.H+b.H)
		if dx < math.Max(14, avgH*0.7) {
			return 0, false
		}
		var ay, by float64
		if a.Baseline > 0 && b.Baseline > 0 {
			ay = float64(a.Baseline)
			by = float64(b.Baseline)
		} else {
			ay = float64(a.Y) + 0.5*float64(a.H)
			by = float64(b.Y) + 0.5*float64(b.H)
		}
		deg := math.Atan2(by-ay, dx) * 180.0 / math.Pi
		if math.Abs(deg) > 12.5 {
			return 0, false
		}
		return -deg, true
	}

	var angles []float64
	for _, ch := range chains {
		m := len(ch)
		for i := 0; i+1 < m; i++ {
			if ang, ok := pairCorrection(ch[i], ch[i+1]); ok {
				angles = append(angles, ang)
			}
		}
		if m >= 3 {
			if ang, ok := pairCorrection(ch[0], ch[m-1]); ok {
				angles = append(angles, ang)
			}
			half := m / 2
			if half >= 2 {
				for i := 0; i+half < m; i++ {
					if ang, ok := pairCorrection(ch[i], ch[i+half]); ok {
						angles = append(angles, ang)
					}
				}
			}
		}
	}
	if len(angles) < 3 {
		return 0
	}

	sort.Float64s(angles)
	med := angles[len(angles)/2]
	if len(angles)%2 == 0 {
		med = 0.5 * (angles[len(angles)/2-1] + angles[len(angles)/2])
	}

	// Verify angular coherence across word pairs via median absolute deviation.
	devs := make([]float64, len(angles))
	for i, a := range angles {
		devs[i] = math.Abs(a - med)
	}
	sort.Float64s(devs)
	mad := devs[len(devs)/2]
	if mad > 2.5 {
		return 0
	}
	if math.Abs(med) < 0.35 {
		return 0
	}
	if med > 12.0 {
		med = 12.0
	} else if med < -12.0 {
		med = -12.0
	}
	return med
}
