package gopdf

import (
	"context"
	"fmt"
	"image"
	"math"
	"sort"
	"strings"
	"unicode"
)

// Sideways (90-degree rotated) vertical margin text detection, dual-orientation
// OCR, edge-preserving local inpainting, and rotated PDF vector text emission.
//
// Legal, medical, financial, and shipping forms routinely carry vertical labels
// running bottom-to-top along the left margin or top-to-bottom along the right
// margin (for example, "FORM REV 2026-04 — DO NOT DETACH") on an otherwise
// upright page.

// verticalMarginBand identifies a candidate tall, narrow ink band in the left
// or right page margin that may hold sideways rotated text.
type verticalMarginBand struct {
	rect image.Rectangle
	side string // "left" or "right"
}

// verticalMarginText holds a recognized sideways margin label with exact page
// coordinates, baseline anchor, rotation direction, typography, and local
// background metadata for clean inpainting and rotated PDF vector emission.
type verticalMarginText struct {
	Text       string
	X, Y, W, H float64
	BaselineX  float64
	BaselineY  float64
	AngleDeg   int // 90 = CCW bottom-to-top, -90 = CW top-to-bottom
	FontSizePt float64
	Color      Color
	Style      fontStyleKey
	PixelRect  image.Rectangle
	Bg         [3]uint8
	FringeDist float64
}

// detectVerticalMarginBands scans the left [0..14%*w] and right [86%*w..w]
// strips of img for tall, narrow non-background ink bands not already covered
// by existing upright OCR words or protected structural rules. Returns at most
// 4 candidate bands per page.
func detectVerticalMarginBands(img *image.NRGBA, bg [3]uint8, sl *structuralLines, existing []OCRLayoutWord) []verticalMarginBand {
	if img == nil {
		return nil
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w < 80 || h < 80 {
		return nil
	}
	maxBandW := min(96, w/8)
	if maxBandW < 10 {
		return nil
	}
	stripW := int(math.Round(float64(w) * 0.14))
	if stripW < 10 {
		stripW = 10
	}
	if stripW > w/2 {
		stripW = w / 2
	}

	const contrastSq = 32 * 32
	cellX := max(3, min(6, w/220))
	cellY := max(6, min(16, h/110))

	type gridCell struct {
		minX, minY int
		maxX, maxY int
		count      int
	}
	type rawCluster struct {
		minX, minY int
		maxX, maxY int
		count      int
	}

	scanStrip := func(sx0, sx1 int, side string) []verticalMarginBand {
		sw := sx1 - sx0
		if sw < 10 {
			return nil
		}

		// Mark pixels already covered by existing OCR words (2px pad) or
		// structural rules so body text and borders never trigger false bands.
		excluded, _ := marginExclusionMask(existing, sx0, sx1, h)
		if sl != nil && sl.w == w && sl.h == h && len(sl.mask) == w*h {
			for y := 0; y < h; y++ {
				sRow := y * w
				eRow := y * sw
				for lx := 0; lx < sw; lx++ {
					if sl.mask[sRow+sx0+lx] {
						excluded[eRow+lx] = true
					}
				}
			}
		}

		// Bin unmasked contrasting ink into a coarse grid while retaining exact
		// tight pixel bounds and ink counts per cell.
		gw := (sw + cellX - 1) / cellX
		gh := (h + cellY - 1) / cellY
		grid := make([]gridCell, gw*gh)
		br, bgG, bb := bg[0], bg[1], bg[2]
		pix := img.Pix
		stride := img.Stride

		for y := 0; y < h; y++ {
			pRow := y * stride
			eRow := y * sw
			gy := y / cellY
			gRow := gy * gw
			for lx := 0; lx < sw; lx++ {
				if excluded[eRow+lx] {
					continue
				}
				x := sx0 + lx
				o := pRow + x*4
				if colorDistSq(pix[o], pix[o+1], pix[o+2], br, bgG, bb) < contrastSq {
					continue
				}
				c := &grid[gRow+lx/cellX]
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
				c.count++
			}
		}

		// Connected components over active grid cells (8-connected + vertical
		// ±2-cell bridge so characters & adjacent words in a vertical label
		// join cleanly without merging parallel horizontal columns).
		visited := make([]bool, gw*gh)
		queue := make([]int, 0, 64)
		var clusters []rawCluster

		for gy := 0; gy < gh; gy++ {
			for gx := 0; gx < gw; gx++ {
				start := gy*gw + gx
				if visited[start] || grid[start].count == 0 {
					continue
				}
				visited[start] = true
				queue = queue[:0]
				queue = append(queue, start)
				cl := rawCluster{
					minX: grid[start].minX, minY: grid[start].minY,
					maxX: grid[start].maxX, maxY: grid[start].maxY,
					count: grid[start].count,
				}
				for head := 0; head < len(queue); head++ {
					cur := queue[head]
					cy, cx := cur/gw, cur%gw
					tryPush := func(nx, ny int) {
						if nx < 0 || nx >= gw || ny < 0 || ny >= gh {
							return
						}
						ni := ny*gw + nx
						if visited[ni] || grid[ni].count == 0 {
							return
						}
						visited[ni] = true
						queue = append(queue, ni)
						nc := grid[ni]
						if nc.minX < cl.minX {
							cl.minX = nc.minX
						}
						if nc.maxX > cl.maxX {
							cl.maxX = nc.maxX
						}
						if nc.minY < cl.minY {
							cl.minY = nc.minY
						}
						if nc.maxY > cl.maxY {
							cl.maxY = nc.maxY
						}
						cl.count += nc.count
					}
					for dy := -1; dy <= 1; dy++ {
						for dx := -1; dx <= 1; dx++ {
							if dx == 0 && dy == 0 {
								continue
							}
							tryPush(cx+dx, cy+dy)
						}
					}
					tryPush(cx, cy-2)
					tryPush(cx, cy+2)
				}
				clusters = append(clusters, cl)
			}
		}

		if len(clusters) == 0 {
			return nil
		}

		// Collinear vertical merge for narrow word-aligned pieces separated by
		// a wider inter-word gap (e.g. em-dash or wide space in a form label).
		sort.Slice(clusters, func(i, j int) bool {
			if clusters[i].minY != clusters[j].minY {
				return clusters[i].minY < clusters[j].minY
			}
			return clusters[i].minX < clusters[j].minX
		})
		hasBarrierBetween := func(x0, x1, y0, y1 int) bool {
			if y1 <= y0 {
				return false
			}
			for _, ew := range existing {
				if ew.W <= 0 || ew.H <= 0 {
					continue
				}
				if ew.X < x1 && ew.X+ew.W > x0 && ew.Y < y1 && ew.Y+ew.H > y0 {
					return true
				}
			}
			return false
		}
		merged := make([]rawCluster, 0, len(clusters))
		for _, cl := range clusters {
			bw := cl.maxX - cl.minX + 1
			bh := cl.maxY - cl.minY + 1
			if bw > maxBandW || (bw < 4 && bh < 16) {
				continue
			}
			didMerge := false
			for i := len(merged) - 1; i >= 0; i-- {
				m := &merged[i]
				gapY := cl.minY - m.maxY
				mw := m.maxX - m.minX + 1
				maxGap := max(24, int(math.Round(2.5*float64(max(mw, bw)))))
				if gapY < -4 || gapY > maxGap {
					continue
				}
				ovX := min(m.maxX, cl.maxX) - max(m.minX, cl.minX) + 1
				if ovX*2 < min(mw, bw) {
					continue
				}
				ux0 := min(m.minX, cl.minX)
				ux1 := max(m.maxX, cl.maxX)
				if ux1-ux0+1 > maxBandW {
					continue
				}
				if gapY > 0 && hasBarrierBetween(ux0, ux1+1, m.maxY+1, cl.minY) {
					continue
				}
				m.minX = ux0
				m.maxX = ux1
				if cl.minY < m.minY {
					m.minY = cl.minY
				}
				if cl.maxY > m.maxY {
					m.maxY = cl.maxY
				}
				m.count += cl.count
				didMerge = true
				break
			}
			if !didMerge {
				merged = append(merged, cl)
			}
		}

		var out []verticalMarginBand
		for _, cl := range merged {
			bw := cl.maxX - cl.minX + 1
			bh := cl.maxY - cl.minY + 1
			if bw < 10 || bw > maxBandW {
				continue
			}
			if bh < 60 || float64(bh) < 2.5*float64(bw) {
				continue
			}
			area := bw * bh
			density := float64(cl.count) / float64(area)
			if density < 0.04 || density > 0.65 {
				continue
			}
			// Guard against overlapping heavily with existing recognized text.
			rc := image.Rect(cl.minX, cl.minY, cl.maxX+1, cl.maxY+1)
			covArea := 0
			for _, ew := range existing {
				if ew.W <= 0 || ew.H <= 0 {
					continue
				}
				ix0 := max(rc.Min.X, ew.X)
				iy0 := max(rc.Min.Y, ew.Y)
				ix1 := min(rc.Max.X, ew.X+ew.W)
				iy1 := min(rc.Max.Y, ew.Y+ew.H)
				if ix1 > ix0 && iy1 > iy0 {
					covArea += (ix1 - ix0) * (iy1 - iy0)
				}
			}
			if covArea*5 >= area*2 {
				continue
			}
			out = append(out, verticalMarginBand{rect: rc, side: side})
		}
		return out
	}

	var bands []verticalMarginBand
	bands = append(bands, scanStrip(0, stripW, "left")...)
	bands = append(bands, scanStrip(w-stripW, w, "right")...)

	if len(bands) > 1 {
		sort.SliceStable(bands, func(i, j int) bool {
			hi, hj := bands[i].rect.Dy(), bands[j].rect.Dy()
			if hi != hj {
				return hi > hj
			}
			if bands[i].side != bands[j].side {
				return bands[i].side < bands[j].side
			}
			if bands[i].rect.Min.Y != bands[j].rect.Min.Y {
				return bands[i].rect.Min.Y < bands[j].rect.Min.Y
			}
			return bands[i].rect.Min.X < bands[j].rect.Min.X
		})
	}
	if len(bands) > 4 {
		bands = bands[:4]
	}
	return bands
}

// marginExclusionMask marks the pixels of the strip [sx0,sx1) x [0,h) that
// lie within 2px of an existing OCR word box. The word rectangles go into a
// 2D difference array (O(1) per word plus one prefix-sum pass) rather than
// filling every covered pixel per word, which cost words x strip area on
// pages where the engine reports many large overlapping boxes. It also
// returns the number of array cells it touched.
func marginExclusionMask(existing []OCRLayoutWord, sx0, sx1, h int) ([]bool, int) {
	sw := sx1 - sx0
	if sw <= 0 || h <= 0 {
		return nil, 0
	}
	work := 0
	excluded := make([]bool, sw*h)
	diff := make([]int32, (sw+1)*(h+1))
	for _, ew := range existing {
		if ew.W <= 0 || ew.H <= 0 {
			continue
		}
		ex0 := max(sx0, ew.X-2)
		ex1 := min(sx1, ew.X+ew.W+2)
		if ex0 >= ex1 {
			continue
		}
		ey0 := max(0, ew.Y-2)
		ey1 := min(h, ew.Y+ew.H+2)
		if ey0 >= ey1 {
			continue
		}
		lx0, lx1 := ex0-sx0, ex1-sx0
		diff[ey0*(sw+1)+lx0]++
		diff[ey0*(sw+1)+lx1]--
		diff[ey1*(sw+1)+lx0]--
		diff[ey1*(sw+1)+lx1]++
		work += 4
	}
	colAcc := make([]int32, sw)
	for y := 0; y < h; y++ {
		var rowAcc int32
		dRow := y * (sw + 1)
		for lx := 0; lx < sw; lx++ {
			rowAcc += diff[dRow+lx]
			colAcc[lx] += rowAcc
			if colAcc[lx] > 0 {
				excluded[y*sw+lx] = true
			}
		}
	}
	return excluded, work + sw*h
}

// recognizeVerticalMarginBands locates candidate sideways margin bands,
// tests both 90° CW (bottom-to-top -> AngleDeg +90) and 270° CW (top-to-bottom
// -> AngleDeg -90) crop rotations against engine, keeps only high-confidence
// alphanumeric hits, and returns positioned, style-sampled verticalMarginText
// items ready for inpainting and PDF vector emission.
func recognizeVerticalMarginBands(img *image.NRGBA, effDPI float64, bg [3]uint8, sl *structuralLines, engine OCREngine, pageW, pageH float64, existing []OCRLayoutWord) []verticalMarginText {
	return recognizeVerticalMarginBandsContext(context.Background(), img, effDPI, bg, sl, engine, pageW, pageH, existing)
}

// recognizeVerticalMarginBandsContext behaves like recognizeVerticalMarginBands
// while honoring cancellation and deadlines on ctx during sideways OCR.
func recognizeVerticalMarginBandsContext(ctx context.Context, img *image.NRGBA, effDPI float64, bg [3]uint8, sl *structuralLines, engine OCREngine, pageW, pageH float64, existing []OCRLayoutWord) []verticalMarginText {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || img == nil || engine == nil || pageW <= 0 || pageH <= 0 {
		return nil
	}
	imgW, imgH := img.Bounds().Dx(), img.Bounds().Dy()
	if imgW <= 0 || imgH <= 0 {
		return nil
	}
	bands := detectVerticalMarginBands(img, bg, sl, existing)
	if len(bands) == 0 {
		return nil
	}

	scaleX := pageW / float64(imgW)
	scaleY := pageH / float64(imgH)
	var items []verticalMarginText

	for _, band := range bands {
		if ctx.Err() != nil {
			break
		}
		const cropPad = 3
		cx0 := max(0, band.rect.Min.X-cropPad)
		cy0 := max(0, band.rect.Min.Y-cropPad)
		cx1 := min(imgW, band.rect.Max.X+cropPad)
		cy1 := min(imgH, band.rect.Max.Y+cropPad)
		cw, ch := cx1-cx0, cy1-cy0
		if cw < 8 || ch < 40 {
			continue
		}

		// Sample clean local background directly from the unrotated page.
		bgInfo := sampleWordBackgroundInfo(img, band.rect.Min.X, band.rect.Min.Y,
			band.rect.Max.X-1, band.rect.Max.Y-1, sl, bg, true)
		localBg := bgInfo.bg

		// Extract crop and scrub any protected border pixels in the OCR copy so
		// adjacent frame lines don't distract OCR.
		cleanCrop := image.NewNRGBA(image.Rect(0, 0, cw, ch))
		for y := 0; y < ch; y++ {
			so := (cy0+y)*img.Stride + cx0*4
			do := y * cleanCrop.Stride
			copy(cleanCrop.Pix[do:do+cw*4], img.Pix[so:so+cw*4])
			if sl != nil {
				for x := 0; x < cw; x++ {
					if sl.isProtected(cx0+x, cy0+y) {
						po := do + x*4
						cleanCrop.Pix[po] = localBg[0]
						cleanCrop.Pix[po+1] = localBg[1]
						cleanCrop.Pix[po+2] = localBg[2]
						cleanCrop.Pix[po+3] = 255
					}
				}
			}
		}

		rot90 := rotate90(cleanCrop, 90)
		rot270 := rotate90(cleanCrop, 270)

		w90, tot90, mean90, alnum90 := runMarginOrientationOCRContext(ctx, rot90, effDPI, localBg, engine)
		if ctx.Err() != nil {
			break
		}
		w270, tot270, mean270, alnum270 := runMarginOrientationOCRContext(ctx, rot270, effDPI, localBg, engine)
		if ctx.Err() != nil {
			break
		}

		ok90 := len(w90) > 0 && mean90 >= 0.55 && alnum90 >= 3
		ok270 := len(w270) > 0 && mean270 >= 0.55 && alnum270 >= 3
		if !ok90 && !ok270 {
			continue
		}

		use90 := false
		switch {
		case ok90 && !ok270:
			use90 = true
		case ok270 && !ok90:
			use90 = false
		default:
			if math.Abs(tot90-tot270) > 1e-6 {
				use90 = tot90 > tot270
			} else {
				score90 := mean90 * float64(alnum90)
				score270 := mean270 * float64(alnum270)
				if math.Abs(score90-score270) > 1e-6 {
					use90 = score90 > score270
				} else {
					use90 = band.side == "left"
				}
			}
		}

		var (
			winRot   *image.NRGBA
			winWords []OCRLayoutWord
			angleDeg int
		)
		if use90 {
			winRot = rot90
			winWords = w90
			angleDeg = 90
		} else {
			winRot = rot270
			winWords = w270
			angleDeg = -90
		}

		built := buildVerticalMarginItems(img, winRot, winWords, cx0, cy0, cw, ch,
			angleDeg, localBg, bg, sl, scaleX, scaleY)
		items = append(items, built...)
	}

	return items
}

func padNRGBAWithBg(src *image.NRGBA, pad int, bg [3]uint8) *image.NRGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := sw+2*pad, sh+2*pad
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for i := 0; i+3 < len(dst.Pix); i += 4 {
		dst.Pix[i] = bg[0]
		dst.Pix[i+1] = bg[1]
		dst.Pix[i+2] = bg[2]
		dst.Pix[i+3] = 255
	}
	for y := 0; y < sh; y++ {
		so := y * src.Stride
		do := (y+pad)*dst.Stride + pad*4
		copy(dst.Pix[do:do+sw*4], src.Pix[so:so+sw*4])
	}
	return dst
}

func countAlnumRunes(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

func runMarginOrientationOCRContext(ctx context.Context, rotImg *image.NRGBA, effDPI float64, localBg [3]uint8, engine OCREngine) (words []OCRLayoutWord, totalConf, meanConf float64, alnum int) {
	if ctx != nil && ctx.Err() != nil {
		return nil, 0, 0, 0
	}
	rotW, rotH := rotImg.Bounds().Dx(), rotImg.Bounds().Dy()
	if rotW <= 0 || rotH <= 0 {
		return nil, 0, 0, 0
	}
	bPad := max(16, rotH/2)
	padded := padNRGBAWithBg(rotImg, bPad, localBg)
	if rgbLuminance(localBg[0], localBg[1], localBg[2]) < 100 {
		padded = invertNRGBA(padded)
	}

	scale := 1.0
	if effDPI > 0 && effDPI < 220 {
		scale = math.Min(2.5, 260.0/effDPI)
		if scale <= 1.15 {
			scale = 1.0
		}
	}
	ocrIn := padded
	if scale > 1.0 {
		ocrIn = upscaleForOCR(padded, scale)
	}

	lay, err := recognizeLayoutContext(ctx, engine, ocrIn)
	if err != nil {
		return nil, 0, 0, 0
	}
	raw := lay.Words
	if len(raw) == 0 {
		return nil, 0, 0, 0
	}

	invScale := 1.0 / scale
	kept := make([]OCRLayoutWord, 0, len(raw))
	for _, w := range raw {
		txt := cleanOCRText(w.Text)
		if txt == "" || w.Confidence < 0.25 {
			continue
		}
		x0 := int(math.Round(float64(w.X)*invScale)) - bPad
		y0 := int(math.Round(float64(w.Y)*invScale)) - bPad
		x1 := int(math.Round(float64(w.X+w.W)*invScale)) - bPad
		y1 := int(math.Round(float64(w.Y+w.H)*invScale)) - bPad
		if x1 <= 0 || y1 <= 0 || x0 >= rotW || y0 >= rotH {
			continue
		}
		x0 = max(0, x0)
		y0 = max(0, y0)
		x1 = min(rotW, x1)
		y1 = min(rotH, y1)
		if x1 <= x0 || y1 <= y0 {
			continue
		}
		w.Text = txt
		w.X = x0
		w.Y = y0
		w.W = x1 - x0
		w.H = y1 - y0
		kept = append(kept, w)
		totalConf += w.Confidence
		alnum += countAlnumRunes(txt)
	}
	if len(kept) == 0 {
		return nil, 0, 0, 0
	}
	meanConf = totalConf / float64(len(kept))
	return kept, totalConf, meanConf, alnum
}

func buildVerticalMarginItems(img, rotImg *image.NRGBA, rotWords []OCRLayoutWord,
	cx0, cy0, cw, ch, angleDeg int, localBg, pageBg [3]uint8, sl *structuralLines,
	scaleX, scaleY float64) []verticalMarginText {

	imgW, imgH := img.Bounds().Dx(), img.Bounds().Dy()
	// In rotated space, horizontal X maps to original Y (scaleY) and vertical Y
	// maps to original X (scaleX).
	rotScaleX := scaleY
	rotScaleY := scaleX

	mapRectAndBaseline := func(startRx, endRx, topRy, botRy, baseRy float64) (pxRect image.Rectangle, x, y, w, h, baseX, baseY float64) {
		var px0, py0, px1, py1 int
		if angleDeg == -90 {
			// 270° CW crop rotation inverse:
			// imgX = cx0 + cw - ry, imgY = cy0 + rx
			px0 = cx0 + cw - int(math.Ceil(botRy))
			px1 = cx0 + cw - int(math.Floor(topRy))
			py0 = cy0 + int(math.Floor(startRx))
			py1 = cy0 + int(math.Ceil(endRx))
			baseX = (float64(cx0) + float64(cw) - baseRy) * scaleX
			baseY = (float64(cy0) + startRx) * scaleY
		} else {
			// 90° CW crop rotation inverse:
			// imgX = cx0 + ry, imgY = cy0 + ch - rx
			px0 = cx0 + int(math.Floor(topRy))
			px1 = cx0 + int(math.Ceil(botRy))
			py0 = cy0 + ch - int(math.Ceil(endRx))
			py1 = cy0 + ch - int(math.Floor(startRx))
			baseX = (float64(cx0) + baseRy) * scaleX
			baseY = (float64(cy0) + float64(ch) - startRx) * scaleY
		}
		px0 = max(0, min(imgW-1, px0))
		py0 = max(0, min(imgH-1, py0))
		px1 = max(px0+1, min(imgW, px1))
		py1 = max(py0+1, min(imgH, py1))
		pxRect = image.Rect(px0, py0, px1, py1)
		x = float64(px0) * scaleX
		y = float64(py0) * scaleY
		w = float64(px1-px0) * scaleX
		h = float64(py1-py0) * scaleY
		return
	}

	sampleUnrotatedBgAndColor := func(pxRect image.Rectangle, fallbackFg Color, fallbackFringe float64) ([3]uint8, Color, float64) {
		bgInfo := sampleWordBackgroundInfo(img, pxRect.Min.X, pxRect.Min.Y,
			pxRect.Max.X-1, pxRect.Max.Y-1, sl, pageBg, true)
		itemBg := bgInfo.bg
		if itemBg == ([3]uint8{}) && localBg != ([3]uint8{}) {
			itemBg = localBg
		}
		if fallbackFringe >= 15 {
			return itemBg, fallbackFg, fallbackFringe
		}
		// Sample strongest contrasting ink color directly from the unrotated crop.
		var dists []float64
		for y := pxRect.Min.Y; y < pxRect.Max.Y; y++ {
			for x := pxRect.Min.X; x < pxRect.Max.X; x++ {
				if sl.isProtected(x, y) {
					continue
				}
				o := y*img.Stride + x*4
				d := math.Sqrt(float64(colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2],
					itemBg[0], itemBg[1], itemBg[2])))
				if d > 8 {
					dists = append(dists, d)
				}
			}
		}
		if len(dists) == 0 {
			return itemBg, fallbackFg, 20
		}
		sort.Float64s(dists)
		p95 := dists[int(0.95*float64(len(dists)-1))]
		fringe := math.Max(15, p95*0.20)
		var rs, gs, bs []uint8
		thresh := math.Max(24, p95*0.75)
		for y := pxRect.Min.Y; y < pxRect.Max.Y; y++ {
			for x := pxRect.Min.X; x < pxRect.Max.X; x++ {
				if sl.isProtected(x, y) {
					continue
				}
				o := y*img.Stride + x*4
				d := math.Sqrt(float64(colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2],
					itemBg[0], itemBg[1], itemBg[2])))
				if d >= thresh {
					rs = append(rs, img.Pix[o])
					gs = append(gs, img.Pix[o+1])
					bs = append(bs, img.Pix[o+2])
				}
			}
		}
		fg := fallbackFg
		if len(rs) > 0 {
			fg = Color{R: medianU8(rs), G: medianU8(gs), B: medianU8(bs)}
			if fg.R <= 24 && fg.G <= 24 && fg.B <= 24 {
				fg = Black
			} else if fg.R >= 238 && fg.G >= 238 && fg.B >= 238 {
				fg = White
			}
		}
		return itemBg, fg, fringe
	}

	analyzed := analyzeOCRWords(rotImg, rotWords, nil, 0.20)
	if len(analyzed) > 0 {
		lines := groupWordsIntoLines(analyzed, nil, rotScaleX, rotScaleY)
		var out []verticalMarginText
		for _, cl := range lines {
			txt := strings.TrimSpace(linePlainText(cl))
			if txt == "" || countAlnumRunes(txt) < 2 {
				continue
			}
			// Pick dominant ink color and median fringe distance across line words.
			domColor := Black
			bestWeight := -1
			var fringes []float64
			for _, aw := range cl.words {
				wt := max(1, len([]rune(aw.text)))
				if wt > bestWeight {
					bestWeight = wt
					domColor = aw.fg
				}
				if aw.fringeDist > 0 {
					fringes = append(fringes, aw.fringeDist)
				}
			}
			fringe := 20.0
			if len(fringes) > 0 {
				fringe = math.Max(15, medianFloat(fringes))
			}

			startRx := cl.x0Pt / rotScaleX
			endRx := cl.x1Pt / rotScaleX
			topRy := cl.y0Pt / rotScaleY
			botRy := cl.y1Pt / rotScaleY
			baseRy := cl.baselinePt / rotScaleY

			pxRect, x, y, w, h, baseX, baseY := mapRectAndBaseline(startRx, endRx, topRy, botRy, baseRy)
			itemBg, fg, itemFringe := sampleUnrotatedBgAndColor(pxRect, domColor, fringe)

			out = append(out, verticalMarginText{
				Text:       txt,
				X:          x,
				Y:          y,
				W:          w,
				H:          h,
				BaselineX:  baseX,
				BaselineY:  baseY,
				AngleDeg:   angleDeg,
				FontSizePt: cl.fontSizePt,
				Color:      fg,
				Style:      cl.dominant,
				PixelRect:  pxRect,
				Bg:         itemBg,
				FringeDist: itemFringe,
			})
		}
		if len(out) > 0 {
			return out
		}
	}

	// Fallback when pixel analysis rejected faint/synthetic boxes: build directly
	// from the accepted rotated OCR words.
	sorted := make([]OCRLayoutWord, len(rotWords))
	copy(sorted, rotWords)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].X < sorted[j].X })

	var txt string
	minRx, minRy := sorted[0].X, sorted[0].Y
	maxRx, maxRy := sorted[0].X+sorted[0].W, sorted[0].Y+sorted[0].H
	hs := make([]float64, 0, len(sorted))
	for _, w := range sorted {
		txt = joinSpanWords(txt, w.Text)
		if w.X < minRx {
			minRx = w.X
		}
		if w.Y < minRy {
			minRy = w.Y
		}
		if w.X+w.W > maxRx {
			maxRx = w.X + w.W
		}
		if w.Y+w.H > maxRy {
			maxRy = w.Y + w.H
		}
		hs = append(hs, float64(w.H))
	}
	txt = strings.TrimSpace(txt)
	if txt == "" {
		return nil
	}
	medH := medianFloat(hs)
	fontSizePt := math.Round((medH/0.78*rotScaleY)*2) / 2
	if fontSizePt < 4 {
		fontSizePt = 4
	} else if fontSizePt > 144 {
		fontSizePt = 144
	}
	baseRy := float64(maxRy) - 0.18*medH
	pxRect, x, y, w, h, baseX, baseY := mapRectAndBaseline(
		float64(minRx), float64(maxRx), float64(minRy), float64(maxRy), baseRy)
	itemBg, fg, fringe := sampleUnrotatedBgAndColor(pxRect, Black, 0)

	return []verticalMarginText{{
		Text:       txt,
		X:          x,
		Y:          y,
		W:          w,
		H:          h,
		BaselineX:  baseX,
		BaselineY:  baseY,
		AngleDeg:   angleDeg,
		FontSizePt: fontSizePt,
		Color:      fg,
		PixelRect:  pxRect,
		Bg:         itemBg,
		FringeDist: fringe,
	}}
}

// inpaintVerticalMarginText cleanly removes the ink pixels of recognized
// sideways margin text from dst in-place using the same edge- and
// structure-preserving local background interpolation as inpaintRecognizedText,
// strictly leaving protected structural rules untouched.
func inpaintVerticalMarginText(dst *image.NRGBA, items []verticalMarginText, sl *structuralLines) {
	if dst == nil || len(items) == 0 {
		return
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return
	}

	// Group nearby items into compact padded patch regions so we never clone
	// the full 300-DPI page image while still preventing neighboring margin
	// labels from polluting each other's background interpolation anchors.
	type patchGroup struct {
		padRect image.Rectangle
		items   []verticalMarginText
	}
	var groups []patchGroup
	for _, it := range items {
		rc := it.PixelRect.Intersect(image.Rect(0, 0, w, h))
		if rc.Empty() {
			continue
		}
		it.PixelRect = rc
		margin := max(48, rc.Dx()*2)
		pad := image.Rect(
			max(0, rc.Min.X-margin),
			max(0, rc.Min.Y-margin),
			min(w, rc.Max.X+margin),
			min(h, rc.Max.Y+margin),
		)
		// Merge with all overlapping groups so transitive overlaps combine cleanly.
		cur := patchGroup{padRect: pad, items: []verticalMarginText{it}}
		kept := groups[:0]
		for _, g := range groups {
			if g.padRect.Overlaps(cur.padRect) {
				cur.padRect = cur.padRect.Union(g.padRect)
				cur.items = append(cur.items, g.items...)
			} else {
				kept = append(kept, g)
			}
		}
		groups = append(kept, cur)
	}

	hasSL := sl != nil && sl.w == w && sl.h == h && len(sl.mask) == w*h
	for _, grp := range groups {
		pr := grp.padRect
		pw, ph := pr.Dx(), pr.Dy()
		if pw <= 0 || ph <= 0 {
			continue
		}

		patch := image.NewNRGBA(image.Rect(0, 0, pw, ph))
		for y := 0; y < ph; y++ {
			so := (pr.Min.Y+y)*dst.Stride + pr.Min.X*4
			do := y * patch.Stride
			copy(patch.Pix[do:do+pw*4], dst.Pix[so:so+pw*4])
		}

		var localSL *structuralLines
		if hasSL {
			localSL = &structuralLines{w: pw, h: ph, mask: make([]bool, pw*ph)}
			for y := 0; y < ph; y++ {
				sRow := (pr.Min.Y+y)*w + pr.Min.X
				dRow := y * pw
				copy(localSL.mask[dRow:dRow+pw], sl.mask[sRow:sRow+pw])
			}
		}

		words := make([]analyzedWord, 0, len(grp.items))
		for _, it := range grp.items {
			rc := it.PixelRect
			lx0 := rc.Min.X - pr.Min.X
			ly0 := rc.Min.Y - pr.Min.Y
			lw := rc.Dx()
			lh := rc.Dy()
			fringe := it.FringeDist
			if fringe < 15 {
				fringe = 20
			}
			stroke := math.Max(2.0, float64(lw)*0.22)
			words = append(words, analyzedWord{
				raw: OCRLayoutWord{
					OCRWord: OCRWord{
						Text: it.Text,
						X:    lx0,
						Y:    ly0,
						W:    lw,
						H:    lh,
					},
				},
				text:       it.Text,
				inkX0:      lx0,
				inkY0:      ly0,
				inkX1:      lx0 + lw - 1,
				inkY1:      ly0 + lh - 1,
				bg:         it.Bg,
				bgTop:      it.Bg,
				bgBot:      it.Bg,
				fg:         it.Color,
				fringeDist: fringe,
				strokePx:   stroke,
			})
		}

		inpainted := inpaintRecognizedText(patch, words, localSL)

		// Copy only the touched vertical label boxes (with a small 4px halo
		// pad) back into dst, strictly preserving any protected rule pixels.
		for _, it := range grp.items {
			rc := it.PixelRect
			x0 := max(pr.Min.X, rc.Min.X-4)
			y0 := max(pr.Min.Y, rc.Min.Y-4)
			x1 := min(pr.Max.X, rc.Max.X+4)
			y1 := min(pr.Max.Y, rc.Max.Y+4)
			for y := y0; y < y1; y++ {
				sRow := (y - pr.Min.Y) * inpainted.Stride
				dRow := y * dst.Stride
				for x := x0; x < x1; x++ {
					if hasSL && sl.mask[y*w+x] {
						continue
					}
					so := sRow + (x-pr.Min.X)*4
					do := dRow + x*4
					dst.Pix[do] = inpainted.Pix[so]
					dst.Pix[do+1] = inpainted.Pix[so+1]
					dst.Pix[do+2] = inpainted.Pix[so+2]
					dst.Pix[do+3] = 255
				}
			}
		}
	}
}

// emitVerticalMarginText writes one sideways rotated vertical margin label
// into the page content stream using an exact ±90° PDF text matrix (Tm),
// optionally wrapped in a Tagged PDF /P MCID marked-content sequence.
func emitVerticalMarginText(doc *Document, p *Page, fm *scanFontManager, item verticalMarginText, invisible, tagPDF bool) {
	if doc == nil || p == nil || fm == nil {
		return
	}
	txt := strings.TrimSpace(item.Text)
	if txt == "" {
		return
	}

	fontSize := item.FontSizePt
	if fontSize <= 0 {
		if item.W > 0 {
			fontSize = math.Max(4, math.Min(36, item.W*0.9))
		} else {
			fontSize = 9.0
		}
	}

	runs := fm.splitByFont(item.Style, txt)
	if len(runs) == 0 {
		return
	}

	naturalW := 0.0
	for _, r := range runs {
		naturalW += r.font.TextWidth(r.text, fontSize)
	}
	// Advance direction of a ±90° rotated vertical label runs along page H.
	tz := 100.0
	if naturalW > 1 && item.H > 1 {
		ratio := item.H / naturalW * 100.0
		if invisible {
			tz = math.Max(50.0, math.Min(200.0, ratio))
		} else if math.Abs(ratio-100.0) > 3.0 {
			tz = math.Max(88.0, math.Min(112.0, ratio))
		}
	}

	bx, by := item.BaselineX, item.BaselineY
	if bx == 0 && by == 0 && (item.W > 0 || item.H > 0) {
		if item.AngleDeg == -90 {
			bx = item.X + item.W*0.2
			by = item.Y
		} else {
			bx = item.X + item.W*0.8
			by = item.Y + item.H
		}
	}
	pdfX := bx
	pdfY := p.flip(by)

	if tagPDF {
		mcid := p.nextMCID
		p.nextMCID++
		p.op("/P << /MCID %d >> BDC", mcid)
		doc.structElems = append(doc.structElems, docStructElem{
			role:       "P",
			page:       p,
			mcid:       mcid,
			actualText: txt,
		})
	}

	var b strings.Builder
	b.WriteString("BT ")
	if invisible {
		b.WriteString("3 Tr ")
	}
	if math.Abs(tz-100.0) > 0.5 {
		fmt.Fprintf(&b, "%s Tz ", fl(tz))
	}
	if item.AngleDeg == -90 {
		fmt.Fprintf(&b, "0 -1 1 0 %s %s Tm", fl(pdfX), fl(pdfY))
	} else {
		fmt.Fprintf(&b, "0 1 -1 0 %s %s Tm", fl(pdfX), fl(pdfY))
	}

	var lastFont *Font
	hasColor := false
	for _, r := range runs {
		if r.font != lastFont {
			fIdx := doc.addFont(r.font)
			fmt.Fprintf(&b, " /%s %s Tf", p.resName("F", fIdx+1), fl(fontSize))
			lastFont = r.font
		}
		if !invisible && !hasColor {
			fmt.Fprintf(&b, " %s rg", item.Color.components())
			hasColor = true
		}
		fmt.Fprintf(&b, " %s", encodeCleanTj(doc, r.font, r.text))
	}
	if math.Abs(tz-100.0) > 0.5 {
		b.WriteString(" 100 Tz")
	}
	if invisible {
		b.WriteString(" 0 Tr")
	}
	b.WriteString(" ET")
	p.op("%s", b.String())

	if tagPDF {
		p.op("EMC")
	}
}

// separateVerticalMarginRawWords partitions main-pass OCR words into upright
// horizontal words and sideways-rotated vertical words inside the left or right
// 14% page margin strips (where multi-character rotated words have H > 1.35*W).
// Lifting those words out before vertical-band detection lets
// recognizeVerticalMarginBands read, inpaint, and emit the entire vertical
// label cleanly in true ±90° reading order.
func separateVerticalMarginRawWords(img *image.NRGBA, rawWords []OCRLayoutWord) (horiz, vert []OCRLayoutWord) {
	if img == nil || len(rawWords) == 0 {
		return rawWords, nil
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w < 80 || h < 80 {
		return rawWords, nil
	}
	stripW := int(math.Round(float64(w) * 0.14))
	if stripW < 10 {
		stripW = 10
	}
	maxBandW := min(96, w/8)

	inMargin := func(wd OCRLayoutWord) int {
		if wd.W <= 0 || wd.H <= 0 || wd.W > maxBandW {
			return 0
		}
		cx := wd.X + wd.W/2
		if cx <= stripW {
			return -1
		}
		if cx >= w-stripW {
			return 1
		}
		return 0
	}

	isVert := make([]bool, len(rawWords))
	vertBlocks := make(map[int]int)
	anyVert := false

	for i, wd := range rawWords {
		side := inMargin(wd)
		if side == 0 {
			continue
		}
		alnum := countAlnumRunes(wd.Text)
		if (alnum >= 3 && float64(wd.H) > float64(wd.W)*1.35) ||
			(alnum >= 2 && float64(wd.H) > float64(wd.W)*1.85) {
			isVert[i] = true
			anyVert = true
			if wd.Block > 0 {
				vertBlocks[wd.Block] = side
			}
		}
	}
	if !anyVert {
		return rawWords, nil
	}

	propagateVerticalMarginWords(rawWords, isVert, vertBlocks, inMargin)

	horiz = make([]OCRLayoutWord, 0, len(rawWords))
	for i, wd := range rawWords {
		if isVert[i] {
			vert = append(vert, wd)
		} else {
			horiz = append(horiz, wd)
		}
	}
	return horiz, vert
}

// propagateVerticalMarginWords marks as vertical every margin-strip word that
// shares a seed's OCR block or is (transitively) stacked next to a vertical
// word on the same side. It visits each newly marked word once (worklist), so
// the work is O(margin words x vertical words) instead of re-scanning the
// whole page until no change, which was cubic on long margin chains. It
// returns the number of neighbour comparisons made.
func propagateVerticalMarginWords(rawWords []OCRLayoutWord, isVert []bool, vertBlocks map[int]int, inMargin func(OCRLayoutWord) int) int {
	side := make([]int, len(rawWords))
	var pending, queue []int // pending: margin words not (yet) vertical
	for i, wd := range rawWords {
		side[i] = inMargin(wd)
		if side[i] == 0 {
			continue
		}
		if !isVert[i] && wd.Block > 0 && vertBlocks[wd.Block] == side[i] {
			isVert[i] = true
		}
		if isVert[i] {
			queue = append(queue, i)
		} else {
			pending = append(pending, i)
		}
	}
	comparisons := 0
	for len(queue) > 0 && len(pending) > 0 {
		j := queue[0]
		queue = queue[1:]
		sw := &rawWords[j]
		scx := sw.X + sw.W/2
		kept := pending[:0]
		for _, i := range pending {
			if side[i] != side[j] {
				kept = append(kept, i)
				continue
			}
			comparisons++
			wd := &rawWords[i]
			cx := wd.X + wd.W/2
			tolX := max(12, max(wd.W, sw.W))
			gapY := 0
			if wd.Y > sw.Y+sw.H {
				gapY = wd.Y - (sw.Y + sw.H)
			} else if sw.Y > wd.Y+wd.H {
				gapY = sw.Y - (wd.Y + wd.H)
			}
			maxGapY := max(80, 4*max(wd.W, sw.W))
			if absInt(cx-scx) <= tolX && gapY <= maxGapY {
				isVert[i] = true
				queue = append(queue, i)
				continue
			}
			kept = append(kept, i)
		}
		pending = kept
	}
	return comparisons
}

// restoreUncoveredVerticalWords returns any separated vertical margin words not
// covered by a recognized verticalMarginText back into horiz so no text is ever
// dropped.
func restoreUncoveredVerticalWords(horiz, vert []OCRLayoutWord, items []verticalMarginText) []OCRLayoutWord {
	if len(vert) == 0 {
		return horiz
	}
	if len(items) == 0 {
		return append(horiz, vert...)
	}
	for _, wd := range vert {
		cx := wd.X + wd.W/2
		cy := wd.Y + wd.H/2
		covered := false
		for _, it := range items {
			rc := it.PixelRect
			if cx >= rc.Min.X-16 && cx <= rc.Max.X+16 && cy >= rc.Min.Y-16 && cy <= rc.Max.Y+16 {
				covered = true
				break
			}
		}
		if !covered {
			horiz = append(horiz, wd)
		}
	}
	return horiz
}
