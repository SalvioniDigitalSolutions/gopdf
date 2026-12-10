package gopdf

import (
	"image"
	"math"
	"sort"
)

// Pure-Go OCR watermark/stamp separation, 3D curved book-page baseline
// dewarping, and area-averaged backdrop downsampling.

// stripWatermarksForOCR removes visual interference from an OCR working copy
// without ever mutating src:
//
//  1. High-chroma colored rubber stamps and highlighters overlapping dark
//     neutral text ink on light pages are lifted cleanly toward bg while
//     preserving dark neutral text ink intact. Pages whose primary headings
//     or body text are intentionally colored (without overlapping dark neutral
//     ink) are left untouched.
//  2. Low-contrast translucent gray watermarks (e.g. "CONFIDENTIAL"/"DRAFT")
//     behind crisp dark text ink are suppressed toward bg while preserving
//     crisp dark strokes and avoiding false triggers on clean anti-aliased text
//     or uniformly faint photocopies.
//
// Returns (cleaned, true) only when substantial interference pixels were
// cleaned; otherwise returns (src, false).
func stripWatermarksForOCR(src *image.NRGBA, bg [3]uint8) (*image.NRGBA, bool) {
	return stripWatermarksWithCache(src, bg, nil)
}

// stripWatermarksWithCache removes colored stamps/highlighters and translucent
// mid-gray watermarks from an OCR working copy without mutating src. When a
// matching pageImageCache is provided, clean bitonal, monochrome, zero-chroma,
// or low-ink pages without colored stamps or translucent mid-gray candidates
// are fast-skipped in O(1) without scanning pixels or allocating scratch buffers.
func stripWatermarksWithCache(src *image.NRGBA, bg [3]uint8, cache *pageImageCache) (*image.NRGBA, bool) {
	if src == nil {
		return src, false
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 16 || h < 16 {
		return src, false
	}
	bgLum := int(rgbLuminance(bg[0], bg[1], bg[2]))
	// Guard dark-mode slides, blueprints, and dark paper backgrounds.
	if bgLum < 160 {
		return src, false
	}

	n := w * h
	// Minimum dark neutral text required to distinguish stamps/watermarks over
	// black text from intentionally colored or uniformly faint pages.
	minDarkInk := max(40, n/3000)
	minCrispDark := max(50, n/2500)

	hasCache := cache != nil && cache.w == w && cache.h == h && len(cache.gray) == n
	if hasCache {
		if cache.darkInkPixels < minDarkInk {
			return src, false
		}
		canHaveChroma := cache.maxChroma >= 38 && cache.highChromaPixels >= 60
		canHaveFaintGray := cache.darkInkPixels >= minCrispDark && cache.faintGrayBound(bgLum) >= 80
		if !canHaveChroma && !canHaveFaintGray {
			return src, false
		}
	}

	const (
		pxPaper      uint8 = 0
		pxDarkInk    uint8 = 1
		pxCrispDark  uint8 = 2 // subset of dark ink (also treated as dark ink)
		pxHighChroma uint8 = 3
		pxFaintGray  uint8 = 4
	)

	cls := make([]uint8, n)
	darkInkCount := 0
	crispDarkCount := 0
	highChromaCount := 0
	faintGrayCount := 0

	bgR, bgG, bgB := int(bg[0]), int(bg[1]), int(bg[2])
	bgIsGray := bgR == bgG && bgG == bgB

	if hasCache && cache.maxChroma == 0 && bgIsGray {
		// Zero-chroma fast path: read 1-byte cached grayscale directly instead
		// of 4-byte RGBA pixels (bit-for-bit identical classification).
		gray := cache.gray
		for i := 0; i < n; i++ {
			lum := int(gray[i])
			lumDrop := bgLum - lum
			if lum < 120 && lumDrop >= 60 {
				darkInkCount++
				if lum < 95 && lumDrop >= 110 {
					cls[i] = pxCrispDark
					crispDarkCount++
				} else {
					cls[i] = pxDarkInk
				}
				continue
			}
			if lum >= 130 && lumDrop >= 15 && lumDrop <= 105 {
				cls[i] = pxFaintGray
				faintGrayCount++
			}
		}
	} else {
		minXOff := (b.Min.X - src.Rect.Min.X) * 4
		for y := 0; y < h; y++ {
			rowOff := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + minXOff
			rowIdx := y * w
			row := src.Pix[rowOff : rowOff+w*4]
			clsRow := cls[rowIdx : rowIdx+w]
			for x, o := 0, 0; x < w; x, o = x+1, o+4 {
				r, g, bl := int(row[o]), int(row[o+1]), int(row[o+2])
				if bgIsGray && r == g && g == bl {
					lum := r
					lumDrop := bgLum - lum
					if lum < 120 && lumDrop >= 60 {
						darkInkCount++
						if lum < 95 && lumDrop >= 110 {
							clsRow[x] = pxCrispDark
							crispDarkCount++
						} else {
							clsRow[x] = pxDarkInk
						}
					} else if lum >= 130 && lumDrop >= 15 && lumDrop <= 105 {
						clsRow[x] = pxFaintGray
						faintGrayCount++
					}
					continue
				}

				lum := (299*r + 587*g + 114*bl + 500) / 1000
				lumDrop := bgLum - lum
				if lumDrop < 0 {
					lumDrop = 0
				}

				maxC := r
				if g > maxC {
					maxC = g
				}
				if bl > maxC {
					maxC = bl
				}
				minC := r
				if g < minC {
					minC = g
				}
				if bl < minC {
					minC = bl
				}
				chroma := maxC - minC

				dr, dg, db := r-bgR, g-bgG, bl-bgB
				maxD := dr
				if dg > maxD {
					maxD = dg
				}
				if db > maxD {
					maxD = db
				}
				minD := dr
				if dg < minD {
					minD = dg
				}
				if db < minD {
					minD = db
				}
				relChroma := maxD - minD

				// Classify dark text ink (including black ink darkened/tinted by a
				// translucent colored stamp or highlighter overlay).
				isNeutralDark := lum < 120 && lumDrop >= 60 && chroma <= 45
				isTintedDarkInk := lum < 115 && lumDrop >= 65 && maxC < 138 && minC < 55
				if isNeutralDark || isTintedDarkInk {
					darkInkCount++
					if lum < 95 && lumDrop >= 110 && (chroma <= 45 || (maxC < 130 && minC < 45)) {
						clsRow[x] = pxCrispDark
						crispDarkCount++
					} else {
						clsRow[x] = pxDarkInk
					}
					continue
				}

				// High-chroma colored rubber stamps / highlighters (non-dark).
				if chroma >= 38 && relChroma >= 34 && maxC >= 150 {
					clsRow[x] = pxHighChroma
					highChromaCount++
					continue
				}

				// Low-contrast translucent neutral gray watermark candidates.
				if chroma < 38 && relChroma < 34 && lum >= 130 && lumDrop >= 15 && lumDrop <= 105 {
					clsRow[x] = pxFaintGray
					faintGrayCount++
				}
			}
		}
	}

	if darkInkCount < minDarkInk {
		return src, false
	}

	needChroma := highChromaCount >= 60
	needFaint := crispDarkCount >= minCrispDark && faintGrayCount >= 80
	if !needChroma && !needFaint {
		return src, false
	}

	liftMask := make([]bool, n)
	cleanedCount := 0

	// Pass A: High-chroma rubber stamps / highlighters overlapping dark ink.
	if needChroma {
		cleanedCount += markOverlappingChromaWatermarks(cls, liftMask, w, h, pxDarkInk, pxCrispDark, pxHighChroma)
	}

	// Pass B: Low-contrast translucent gray watermarks behind crisp dark ink.
	if needFaint {
		cleanedCount += markTranslucentGrayWatermarks(cls, liftMask, w, h, pxDarkInk, pxCrispDark, pxFaintGray)
	}

	// Require substantial cleaned interference pixels before cloning and
	// modifying the OCR copy.
	minCleaned := max(80, n/2000)
	if cleanedCount < minCleaned {
		return src, false
	}

	dst := cloneNRGBA(src)
	dstMinXOff := (b.Min.X - dst.Rect.Min.X) * 4

	// Lift marked watermark/stamp pixels (and immediate weak-chroma stamp
	// fringes that are not dark ink) to bg.
	for y := 0; y < h; y++ {
		dstRowOff := (b.Min.Y+y-dst.Rect.Min.Y)*dst.Stride + dstMinXOff
		rowIdx := y * w
		for x := 0; x < w; x++ {
			if !liftMask[rowIdx+x] {
				continue
			}
			o := dstRowOff + x*4
			dst.Pix[o] = bg[0]
			dst.Pix[o+1] = bg[1]
			dst.Pix[o+2] = bg[2]
			dst.Pix[o+3] = 255
		}
	}

	// Clean 1px anti-aliased fringe pixels directly bordering lifted stamp/
	// watermark pixels so OCR does not see ghost outlines around removed stamps.
	for y := 1; y < h-1; y++ {
		dstRowOff := (b.Min.Y+y-dst.Rect.Min.Y)*dst.Stride + dstMinXOff
		rowIdx := y * w
		for x := 1; x < w-1; x++ {
			idx := rowIdx + x
			if liftMask[idx] {
				continue
			}
			c := cls[idx]
			if c == pxDarkInk || c == pxCrispDark {
				continue
			}
			// Check 4-neighbors for a lifted watermark pixel.
			if !liftMask[idx-1] && !liftMask[idx+1] && !liftMask[idx-w] && !liftMask[idx+w] {
				continue
			}
			o := dstRowOff + x*4
			r, g, bl := int(dst.Pix[o]), int(dst.Pix[o+1]), int(dst.Pix[o+2])
			lum := (299*r + 587*g + 114*bl + 500) / 1000
			maxC := max(r, max(g, bl))
			minC := min(r, min(g, bl))
			chroma := maxC - minC
			// Only lift light/colored fringe pixels, never dark stroke edges.
			if lum >= 140 || (chroma >= 22 && maxC >= 145) {
				dst.Pix[o] = bg[0]
				dst.Pix[o+1] = bg[1]
				dst.Pix[o+2] = bg[2]
				dst.Pix[o+3] = 255
			}
		}
	}

	return dst, true
}

// markOverlappingChromaWatermarks groups high-chroma pixels on a coarse grid
// and marks only those components that directly overlap or touch dark neutral
// text ink (so standalone colored headings/body text are never erased).
func markOverlappingChromaWatermarks(cls []uint8, liftMask []bool, w, h int, pxDarkInk, pxCrispDark, pxHighChroma uint8) int {
	// Downsample factor for coarse connected-component grouping of stamp
	// strokes/borders (small enough that a colored heading separated by normal
	// line leading does not merge with dark body text).
	cell := max(2, min(4, min(w, h)/120))
	gw := (w + cell - 1) / cell
	gh := (h + cell - 1) / cell
	gn := gw * gh

	// Exact tight-radius dark-ink proximity check (radius ~3..5px) to identify
	// true overlap between high-chroma pixels and dark neutral text ink.
	overlapR := max(3, min(6, min(w, h)/140))

	// Build dark-ink prefix sum so checking whether any dark-ink pixel lies
	// within [-overlapR, +overlapR] is O(1) per pixel.
	stride := w + 1
	darkPS := make([]int32, (h+1)*stride)
	for y := 0; y < h; y++ {
		var rowAcc int32
		pRow := y * w
		cur := (y + 1) * stride
		prev := y * stride
		for x := 0; x < w; x++ {
			c := cls[pRow+x]
			if c == pxDarkInk || c == pxCrispDark {
				rowAcc++
			}
			darkPS[cur+x+1] = darkPS[prev+x+1] + rowAcc
		}
	}

	hasDarkNear := func(x, y, rad int) bool {
		x0 := x - rad
		if x0 < 0 {
			x0 = 0
		}
		y0 := y - rad
		if y0 < 0 {
			y0 = 0
		}
		x1 := x + rad + 1
		if x1 > w {
			x1 = w
		}
		y1 := y + rad + 1
		if y1 > h {
			y1 = h
		}
		sum := darkPS[y1*stride+x1] - darkPS[y0*stride+x1] - darkPS[y1*stride+x0] + darkPS[y0*stride+x0]
		return sum > 0
	}

	cellChroma := make([]int, gn)
	cellOverlap := make([]int, gn)
	for y := 0; y < h; y++ {
		gy := y / cell
		rowIdx := y * w
		for x := 0; x < w; x++ {
			if cls[rowIdx+x] != pxHighChroma {
				continue
			}
			gi := gy*gw + x/cell
			cellChroma[gi]++
			if hasDarkNear(x, y, overlapR) {
				cellOverlap[gi]++
			}
		}
	}

	// Connected components on the coarse grid (8-connected, bridged by 1 cell so
	// closely spaced strokes of the same stamp join together, while separate
	// headings > ~10-16px away stay distinct).
	compID := make([]int, gn)
	type compStats struct {
		chromaPx  int
		overlapPx int
		minGX     int
		minGY     int
		maxGX     int
		maxGY     int
	}
	var comps []compStats
	queue := make([]int, 0, 256)

	for gi := 0; gi < gn; gi++ {
		if cellChroma[gi] == 0 || compID[gi] != 0 {
			continue
		}
		id := len(comps) + 1
		st := compStats{
			minGX: gi % gw, maxGX: gi % gw,
			minGY: gi / gw, maxGY: gi / gw,
		}
		compID[gi] = id
		queue = queue[:0]
		queue = append(queue, gi)
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			cx, cy := cur%gw, cur/gw
			st.chromaPx += cellChroma[cur]
			st.overlapPx += cellOverlap[cur]
			if cx < st.minGX {
				st.minGX = cx
			}
			if cx > st.maxGX {
				st.maxGX = cx
			}
			if cy < st.minGY {
				st.minGY = cy
			}
			if cy > st.maxGY {
				st.maxGY = cy
			}
			// 8-neighbor traversal (step 1 cell; also bridge 2-cell gaps only
			// between cells that already have chroma).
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
					if cellChroma[ni] > 0 && compID[ni] == 0 {
						compID[ni] = id
						queue = append(queue, ni)
					}
				}
			}
		}
		comps = append(comps, st)
	}

	isStampComp := make([]bool, len(comps)+1)
	anyStamp := false
	for i, st := range comps {
		if st.chromaPx < 40 || st.overlapPx < 10 {
			continue
		}
		// Require meaningful direct overlap with dark neutral text ink, or
		// significant dark text enclosed within the stamp's bounding box.
		x0 := st.minGX * cell
		y0 := st.minGY * cell
		x1 := min(w, (st.maxGX+1)*cell)
		y1 := min(h, (st.maxGY+1)*cell)
		darkInside := int(darkPS[y1*stride+x1] - darkPS[y0*stride+x1] - darkPS[y1*stride+x0] + darkPS[y0*stride+x0])
		if st.overlapPx*100 >= st.chromaPx*2 || (st.overlapPx >= 16 && darkInside >= 30) {
			isStampComp[i+1] = true
			anyStamp = true
		}
	}
	if !anyStamp {
		return 0
	}

	marked := 0
	for y := 0; y < h; y++ {
		gy := y / cell
		rowIdx := y * w
		for x := 0; x < w; x++ {
			idx := rowIdx + x
			if cls[idx] != pxHighChroma {
				continue
			}
			if isStampComp[compID[gy*gw+x/cell]] {
				if !liftMask[idx] {
					liftMask[idx] = true
					marked++
				}
			}
		}
	}
	return marked
}

// markTranslucentGrayWatermarks detects thick low-contrast gray watermark
// regions ("CONFIDENTIAL"/"DRAFT") behind crisp dark text ink without touching
// normal 1px text anti-aliasing fringes.
func markTranslucentGrayWatermarks(cls []uint8, liftMask []bool, w, h int, pxDarkInk, pxCrispDark, pxFaintGray uint8) int {
	n := w * h
	// Identify "interior" faint-gray pixels: no dark ink in 3x3 neighborhood
	// and at least 5 faint-gray neighbors (including self >= 6/9), which
	// cleanly separates thick watermark strokes/fills from 1px text AA halos.
	isInterior := make([]bool, n)
	interiorTotal := 0
	for y := 1; y < h-1; y++ {
		row := y * w
		for x := 1; x < w-1; x++ {
			idx := row + x
			if cls[idx] != pxFaintGray {
				continue
			}
			hasDark := false
			faintNeighbors := 0
			for dy := -1; dy <= 1 && !hasDark; dy++ {
				nRow := (y + dy) * w
				for dx := -1; dx <= 1; dx++ {
					c := cls[nRow+x+dx]
					if c == pxDarkInk || c == pxCrispDark {
						hasDark = true
						break
					}
					if c == pxFaintGray {
						faintNeighbors++
					}
				}
			}
			if !hasDark && faintNeighbors >= 6 {
				isInterior[idx] = true
				interiorTotal++
			}
		}
	}
	if interiorTotal < 60 {
		return 0
	}

	// Build a fast crisp-dark prefix sum to verify proximity to dark text.
	stride := w + 1
	crispPS := make([]int32, (h+1)*stride)
	for y := 0; y < h; y++ {
		var acc int32
		pRow := y * w
		cur := (y + 1) * stride
		prev := y * stride
		for x := 0; x < w; x++ {
			if cls[pRow+x] == pxCrispDark {
				acc++
			}
			crispPS[cur+x+1] = crispPS[prev+x+1] + acc
		}
	}
	nearR := max(12, min(48, min(w, h)/16))

	// Prefix sum of all dark ink, to tell a watermark's body from the gray
	// halo a blurred or JPEG-compressed glyph carries: a halo hugs the ink
	// it surrounds, while most of a watermark stroke lies clear of the text.
	// Lifting halos ate letter edges ("budget" read "bu::et").
	darkPS := make([]int32, (h+1)*stride)
	for y := 0; y < h; y++ {
		var acc int32
		pRow := y * w
		cur := (y + 1) * stride
		prev := y * stride
		for x := 0; x < w; x++ {
			if c := cls[pRow+x]; c == pxDarkInk || c == pxCrispDark {
				acc++
			}
			darkPS[cur+x+1] = darkPS[prev+x+1] + acc
		}
	}
	// Prefix sum of faint gray, to find the thick body of a watermark
	// stroke: thin type on a blurred scan has no dark core and reads as
	// faint gray end to end, but its strokes are a few pixels wide, while a
	// watermark's are many times that.
	faintPS := make([]int32, (h+1)*stride)
	for y := 0; y < h; y++ {
		var acc int32
		pRow := y * w
		cur := (y + 1) * stride
		prev := y * stride
		for x := 0; x < w; x++ {
			if cls[pRow+x] == pxFaintGray {
				acc++
			}
			faintPS[cur+x+1] = faintPS[prev+x+1] + acc
		}
	}
	const thickR = 3
	thick := func(idx int) bool {
		x, y := idx%w, idx/w
		if x < thickR || y < thickR || x+thickR >= w || y+thickR >= h {
			return false
		}
		x0, y0, x1, y1 := x-thickR, y-thickR, x+thickR+1, y+thickR+1
		return int(faintPS[y1*stride+x1]-faintPS[y0*stride+x1]-faintPS[y1*stride+x0]+faintPS[y0*stride+x0]) == (2*thickR+1)*(2*thickR+1)
	}
	clearOfInk := func(idx, r int) bool {
		x, y := idx%w, idx/w
		x0, y0 := max(0, x-r), max(0, y-r)
		x1, y1 := min(w, x+r+1), min(h, y+r+1)
		return darkPS[y1*stride+x1]-darkPS[y0*stride+x1]-darkPS[y1*stride+x0]+darkPS[y0*stride+x0] == 0
	}

	// Connected components of pxFaintGray pixels (4-connected).
	visited := make([]bool, n)
	queue := make([]int, 0, 1024)
	compPixels := make([]int, 0, 1024)
	marked := 0

	for start := 0; start < n; start++ {
		if cls[start] != pxFaintGray || visited[start] {
			continue
		}
		visited[start] = true
		queue = queue[:0]
		compPixels = compPixels[:0]
		queue = append(queue, start)
		interiorCount := 0
		minX, maxX := start%w, start%w
		minY, maxY := start/w, start/w

		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			compPixels = append(compPixels, cur)
			if isInterior[cur] {
				interiorCount++
			}
			cx, cy := cur%w, cur/w
			if cx < minX {
				minX = cx
			}
			if cx > maxX {
				maxX = cx
			}
			if cy < minY {
				minY = cy
			}
			if cy > maxY {
				maxY = cy
			}
			if cx > 0 {
				ni := cur - 1
				if cls[ni] == pxFaintGray && !visited[ni] {
					visited[ni] = true
					queue = append(queue, ni)
				}
			}
			if cx+1 < w {
				ni := cur + 1
				if cls[ni] == pxFaintGray && !visited[ni] {
					visited[ni] = true
					queue = append(queue, ni)
				}
			}
			if cy > 0 {
				ni := cur - w
				if cls[ni] == pxFaintGray && !visited[ni] {
					visited[ni] = true
					queue = append(queue, ni)
				}
			}
			if cy+1 < h {
				ni := cur + w
				if cls[ni] == pxFaintGray && !visited[ni] {
					visited[ni] = true
					queue = append(queue, ni)
				}
			}
		}

		// Component must have real stroke/fill body (not a thin AA halo) and
		// sit near or behind crisp dark ink strokes.
		if interiorCount < 40 || interiorCount*100 < len(compPixels)*25 {
			continue
		}
		qx0 := max(0, minX-nearR)
		qy0 := max(0, minY-nearR)
		qx1 := min(w, maxX+nearR+1)
		qy1 := min(h, maxY+nearR+1)
		crispNearby := int(crispPS[qy1*stride+qx1] - crispPS[qy0*stride+qx1] - crispPS[qy1*stride+qx0] + crispPS[qy0*stride+qx0])
		if crispNearby < 20 {
			continue
		}
		clear, body := 0, 0
		for _, idx := range compPixels {
			if clearOfInk(idx, 4) {
				clear++
			}
			if thick(idx) {
				body++
			}
		}
		if clear < 40 || clear*100 < len(compPixels)*35 || body < 40 || body*100 < len(compPixels)*10 {
			continue
		}

		// The pixels right at a glyph's edge are left alone: on a blurred
		// scan they are the glyph's own soft edge, and lifting them with a
		// shaded box behind the text thinned strokes away.
		for _, idx := range compPixels {
			if !clearOfInk(idx, 2) {
				continue
			}
			if !liftMask[idx] {
				liftMask[idx] = true
				marked++
			}
		}
	}
	return marked
}

// dewarpCurvedPage performs pure-Go 3D cylindrical book-page baseline
// dewarping. It slices the page into overlapping vertical strips across X,
// tracks text-line row centroids across columns, fits a smooth polynomial
// vertical deflection curve dy(x) (quadratic/cubic via fixed-effects IRLS),
// and when peak deflection is significant (>= 4px, nonlinear curvature >= 3px,
// consistent R² fit), resamples smoothly via vertical bilinear interpolation
// to flatten arched spine curves. Flat and purely linearly tilted pages return
// (src, false) untouched.
func dewarpCurvedPage(src *image.NRGBA, bg [3]uint8) (*image.NRGBA, bool) {
	if src == nil {
		return src, false
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 120 || h < 120 {
		return src, false
	}

	// Build compact binary ink map (1 where pixel contrasts significantly from
	// background paper).
	ink := make([]uint8, w*h)
	rowInkTotal := make([]int, h)
	minXOff := (b.Min.X - src.Rect.Min.X) * 4
	const inkDistSq = 40 * 40
	for y := 0; y < h; y++ {
		rowOff := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + minXOff
		rowIdx := y * w
		cnt := 0
		for x := 0; x < w; x++ {
			o := rowOff + x*4
			if colorDistSq(src.Pix[o], src.Pix[o+1], src.Pix[o+2], bg[0], bg[1], bg[2]) >= inkDistSq {
				ink[rowIdx+x] = 1
				cnt++
			}
		}
		rowInkTotal[y] = cnt
	}

	// Suppress solid full-width horizontal bars/banners (>82% row fill) so they
	// don't confuse text-line detection.
	solidRow := make([]bool, h)
	solidThresh := (w * 82) / 100
	for y := 0; y < h; y++ {
		if rowInkTotal[y] >= solidThresh {
			solidRow[y] = true
		}
	}

	// Slice page into overlapping vertical strips across X.
	numStrips := w / 28
	if numStrips < 12 {
		numStrips = 12
	}
	if numStrips > 32 {
		numStrips = 32
	}
	stepX := float64(w) / float64(numStrips)
	halfW := max(10, int(math.Round(stepX*0.85)))

	type stripCentroid struct {
		y      float64
		height int
		mass   float64
	}
	stripX := make([]float64, numStrips)
	stripLines := make([][]stripCentroid, numStrips)

	proj := make([]float64, h)
	smooth := make([]float64, h)

	for s := 0; s < numStrips; s++ {
		cx := (float64(s) + 0.5) * stepX
		stripX[s] = cx
		x0 := max(0, int(math.Floor(cx))-halfW)
		x1 := min(w, int(math.Ceil(cx))+halfW)
		sw := x1 - x0
		if sw < 4 {
			continue
		}
		for y := 0; y < h; y++ {
			if solidRow[y] {
				proj[y] = 0
				continue
			}
			rowIdx := y * w
			cnt := 0
			for x := x0; x < x1; x++ {
				cnt += int(ink[rowIdx+x])
			}
			// Ignore nearly solid local fills (e.g. photo patches) within strip.
			if cnt*100 >= sw*92 {
				proj[y] = 0
			} else {
				proj[y] = float64(cnt)
			}
		}
		// Light triangular smoothing (radius 1) to reduce ascender/descender noise.
		for y := 0; y < h; y++ {
			acc := proj[y] * 2
			wt := 2.0
			if y > 0 {
				acc += proj[y-1]
				wt += 1
			}
			if y+1 < h {
				acc += proj[y+1]
				wt += 1
			}
			smooth[y] = acc / wt
		}

		bandThresh := math.Max(1.5, float64(sw)/24.0)
		maxLineH := max(24, h/9)
		y := 0
		for y < h {
			if smooth[y] < bandThresh {
				y++
				continue
			}
			yStart := y
			for y < h && smooth[y] >= bandThresh {
				y++
			}
			yEnd := y - 1
			bh := yEnd - yStart + 1
			if bh < 3 || bh > maxLineH {
				continue
			}
			var sumY, sumM float64
			for yy := yStart; yy <= yEnd; yy++ {
				sumY += float64(yy) * smooth[yy]
				sumM += smooth[yy]
			}
			if sumM <= 0 {
				continue
			}
			stripLines[s] = append(stripLines[s], stripCentroid{
				y:      sumY / sumM,
				height: bh,
				mass:   sumM,
			})
		}
	}

	// Track text lines across strips with 1-to-1 greedy nearest matching and
	// 1-strip gap bridging (for word spaces / column gutters).
	type trackPt struct {
		strip int
		x, y  float64
	}
	type lineTrack struct {
		pts       []trackPt
		lastStrip int
	}

	maxJump := math.Max(10.0, math.Min(28.0, stepX*0.35))
	var tracks []lineTrack

	for s := 0; s < numStrips; s++ {
		cands := stripLines[s]
		usedCand := make([]bool, len(cands))
		usedTrack := make([]bool, len(tracks))

		var pairs []curveMatchPair
		for ti := range tracks {
			gap := s - tracks[ti].lastStrip
			if gap < 1 || gap > 2 {
				continue
			}
			pts := tracks[ti].pts
			predY := pts[len(pts)-1].y
			if len(pts) >= 2 {
				p1, p2 := pts[len(pts)-2], pts[len(pts)-1]
				ds := float64(p2.strip - p1.strip)
				if ds > 0 {
					slope := (p2.y - p1.y) / ds
					// Clamp extrapolated slope to prevent runaway matching.
					if slope > maxJump*0.6 {
						slope = maxJump * 0.6
					} else if slope < -maxJump*0.6 {
						slope = -maxJump * 0.6
					}
					predY = p2.y + slope*float64(gap)
				}
			}
			limit := maxJump * float64(gap)
			for ci, c := range cands {
				d := math.Abs(c.y - predY)
				if d <= limit {
					pairs = append(pairs, curveMatchPair{ti: ti, ci: ci, dist: d})
				}
			}
		}

		sortCurveMatchPairs(pairs, func(a, b float64) bool { return a < b })

		for _, p := range pairs {
			if usedTrack[p.ti] || usedCand[p.ci] {
				continue
			}
			usedTrack[p.ti] = true
			usedCand[p.ci] = true
			tracks[p.ti].pts = append(tracks[p.ti].pts, trackPt{
				strip: s,
				x:     stripX[s],
				y:     cands[p.ci].y,
			})
			tracks[p.ti].lastStrip = s
		}

		for ci, c := range cands {
			if usedCand[ci] {
				continue
			}
			tracks = append(tracks, lineTrack{
				pts:       []trackPt{{strip: s, x: stripX[s], y: c.y}},
				lastStrip: s,
			})
		}
	}

	// Keep coherent tracks spanning a substantial portion of the page width.
	minStripSpan := max(5, numStrips/3)
	minXSpan := 0.35 * float64(w)
	var goodTracks []lineTrack
	for _, tr := range tracks {
		if len(tr.pts) < minStripSpan {
			continue
		}
		xSpan := tr.pts[len(tr.pts)-1].x - tr.pts[0].x
		if xSpan < minXSpan {
			continue
		}
		goodTracks = append(goodTracks, tr)
	}
	if len(goodTracks) < 2 {
		return src, false
	}

	// Prepare normalized coordinates u = (x - w/2) / (w/2) in [-1, 1] and track
	// point weights for fixed-effects IRLS polynomial fitting:
	//   y_{k,i} = a_k + c1*u + c2*u^2 + c3*u^3
	// Eliminating per-line offset a_k by subtracting each track's weighted mean.
	halfWidthF := float64(w) / 2.0
	type obs struct {
		track int
		u     float64
		y     float64
		wt    float64
	}
	var allObs []obs
	uMin, uMax := 1.0, -1.0
	for ti, tr := range goodTracks {
		for _, pt := range tr.pts {
			u := (pt.x - halfWidthF) / halfWidthF
			if u < uMin {
				uMin = u
			}
			if u > uMax {
				uMax = u
			}
			allObs = append(allObs, obs{track: ti, u: u, y: pt.y, wt: 1.0})
		}
	}
	if len(allObs) < 12 || (uMax-uMin) < 0.45 {
		return src, false
	}

	fitFixedEffects := func(deg int, obsList []obs) (coeffs [4]float64, sse, sst float64, ok bool) {
		nTr := len(goodTracks)
		// Compute per-track weighted means of y and u^1..u^deg.
		sumW := make([]float64, nTr)
		meanY := make([]float64, nTr)
		meanU := make([][4]float64, nTr)
		for _, o := range obsList {
			if o.wt <= 0 {
				continue
			}
			k := o.track
			sumW[k] += o.wt
			meanY[k] += o.wt * o.y
			up := o.u
			for d := 1; d <= deg; d++ {
				meanU[k][d] += o.wt * up
				up *= o.u
			}
		}
		for k := 0; k < nTr; k++ {
			if sumW[k] > 0 {
				inv := 1.0 / sumW[k]
				meanY[k] *= inv
				for d := 1; d <= deg; d++ {
					meanU[k][d] *= inv
				}
			}
		}

		// Assemble deg x deg normal equations.
		var ata [3][3]float64
		var atb [3]float64
		for _, o := range obsList {
			if o.wt <= 0 || sumW[o.track] <= 0 {
				continue
			}
			k := o.track
			dy := o.y - meanY[k]
			var feat [3]float64
			up := o.u
			for d := 1; d <= deg; d++ {
				feat[d-1] = up - meanU[k][d]
				up *= o.u
			}
			for r := 0; r < deg; r++ {
				atb[r] += o.wt * feat[r] * dy
				for c := 0; c < deg; c++ {
					ata[r][c] += o.wt * feat[r] * feat[c]
				}
			}
		}
		// Tiny ridge regularization to avoid ill-conditioning on degenerate spans.
		for r := 0; r < deg; r++ {
			ata[r][r] += 1e-6
		}
		sol, solved := solveSmallLinear(ata, atb, deg)
		if !solved {
			return coeffs, 0, 0, false
		}
		for d := 1; d <= deg; d++ {
			coeffs[d] = sol[d-1]
		}

		for _, o := range obsList {
			if o.wt <= 0 || sumW[o.track] <= 0 {
				continue
			}
			k := o.track
			dy := o.y - meanY[k]
			var pred float64
			up := o.u
			for d := 1; d <= deg; d++ {
				pred += coeffs[d] * (up - meanU[k][d])
				up *= o.u
			}
			res := dy - pred
			sse += o.wt * res * res
			sst += o.wt * dy * dy
		}
		return coeffs, sse, sst, true
	}

	// Run 3 iterations of Huber IRLS for cubic (deg=3) and quadratic (deg=2)
	// plus linear baseline (deg=1) to distinguish genuine curvature from pure
	// rigid-body page tilt.
	evalPoly := func(c [4]float64, u float64) float64 {
		return c[1]*u + c[2]*u*u + c[3]*u*u*u
	}

	runIRLS := func(deg int) (coeffs [4]float64, r2, sse, sst float64, ok bool) {
		work := make([]obs, len(allObs))
		copy(work, allObs)
		nTr := len(goodTracks)
		for iter := 0; iter < 3; iter++ {
			coeffs, sse, sst, ok = fitFixedEffects(deg, work)
			if !ok {
				return coeffs, 0, 0, 0, false
			}
			// Compute per-track offsets and residuals for Huber reweighting.
			sumW := make([]float64, nTr)
			off := make([]float64, nTr)
			for _, o := range work {
				k := o.track
				sumW[k] += o.wt
				off[k] += o.wt * (o.y - evalPoly(coeffs, o.u))
			}
			for k := 0; k < nTr; k++ {
				if sumW[k] > 0 {
					off[k] /= sumW[k]
				}
			}
			const huberDelta = 2.5
			for i := range work {
				res := math.Abs(work[i].y - (off[work[i].track] + evalPoly(coeffs, work[i].u)))
				if res <= huberDelta {
					work[i].wt = 1.0
				} else {
					work[i].wt = huberDelta / res
				}
			}
		}
		coeffs, sse, sst, ok = fitFixedEffects(deg, work)
		if !ok || sst <= 1e-6 {
			return coeffs, 0, sse, sst, false
		}
		return coeffs, 1.0 - sse/sst, sse, sst, true
	}

	linC, _, linSSE, _, linOK := runIRLS(1)
	quadC, quadR2, quadSSE, _, quadOK := runIRLS(2)
	cubC, cubR2, cubSSE, _, cubOK := runIRLS(3)
	if !quadOK && !cubOK {
		return src, false
	}

	// Prefer cubic only when it materially improves fit over quadratic; else
	// use simpler quadratic to prevent boundary overfitting.
	bestC := quadC
	bestR2 := quadR2
	bestSSE := quadSSE
	if cubOK && (!quadOK || (cubSSE < quadSSE*0.92 && cubR2 >= quadR2)) {
		bestC = cubC
		bestR2 = cubR2
		bestSSE = cubSSE
	}

	// Require a consistent R² fit and meaningful improvement over a purely
	// straight tilted line.
	if bestR2 < 0.70 {
		return src, false
	}
	if linOK && bestSSE > linSSE*0.65 {
		return src, false
	}

	// Measure total peak-to-peak deflection AND nonlinear curvature deflection
	// (deviation from the best straight line over [uMin, uMax]).
	minP, maxP := math.Inf(1), math.Inf(-1)
	minNL, maxNL := math.Inf(1), math.Inf(-1)
	const samples = 64
	for i := 0; i <= samples; i++ {
		u := uMin + (uMax-uMin)*float64(i)/float64(samples)
		p := evalPoly(bestC, u)
		if p < minP {
			minP = p
		}
		if p > maxP {
			maxP = p
		}
		nl := p - evalPoly(linC, u)
		if nl < minNL {
			minNL = nl
		}
		if nl > maxNL {
			maxNL = nl
		}
	}
	peakDefl := maxP - minP
	curvDefl := maxNL - minNL
	// Reject flat pages (< 4px peak deflection) and purely tilted flat pages
	// (< 3px nonlinear curvature) as well as absurd runaway polynomials (> 20% h).
	if peakDefl < 4.0 || curvDefl < 3.0 || peakDefl > float64(h)*0.22 {
		return src, false
	}

	// Build smooth per-column vertical deflection table dy[x] with safe linear
	// damped continuation outside the observed text interval [uMin, uMax].
	evalSlope := func(c [4]float64, u float64) float64 {
		return c[1] + 2*c[2]*u + 3*c[3]*u*u
	}
	dy := make([]float64, w)
	var sumDy float64
	maxExtra := peakDefl * 0.35
	for x := 0; x < w; x++ {
		u := (float64(x) - halfWidthF) / halfWidthF
		var val float64
		switch {
		case u < uMin:
			extra := evalSlope(bestC, uMin) * (u - uMin)
			if extra > maxExtra {
				extra = maxExtra
			} else if extra < -maxExtra {
				extra = -maxExtra
			}
			val = evalPoly(bestC, uMin) + extra
		case u > uMax:
			extra := evalSlope(bestC, uMax) * (u - uMax)
			if extra > maxExtra {
				extra = maxExtra
			} else if extra < -maxExtra {
				extra = -maxExtra
			}
			val = evalPoly(bestC, uMax) + extra
		default:
			val = evalPoly(bestC, u)
		}
		dy[x] = val
		sumDy += val
	}
	// Center mean vertical shift at 0 so the page stays aligned in frame.
	meanDy := sumDy / float64(w)
	for x := 0; x < w; x++ {
		dy[x] -= meanDy
	}

	// Resample smoothly via vertical bilinear interpolation: dst(x,y) samples
	// src(x, y + dy[x]), filling out-of-bounds pixels with bg.
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	sPix := src.Pix
	sStride := src.Stride
	dPix := dst.Pix
	dStride := dst.Stride
	maxSY := float64(h - 1)

	for y := 0; y < h; y++ {
		fy := float64(y)
		dRow := y * dStride
		for x := 0; x < w; x++ {
			sy := fy + dy[x]
			do := dRow + x*4
			if sy < 0 || sy > maxSY {
				dPix[do] = bg[0]
				dPix[do+1] = bg[1]
				dPix[do+2] = bg[2]
				dPix[do+3] = 255
				continue
			}
			y0 := int(sy)
			y1 := y0 + 1
			if y1 >= h {
				y1 = h - 1
			}
			wy := sy - float64(y0)
			o0 := (b.Min.Y+y0-src.Rect.Min.Y)*sStride + minXOff + x*4
			o1 := (b.Min.Y+y1-src.Rect.Min.Y)*sStride + minXOff + x*4
			om := 1.0 - wy
			dPix[do] = clampByte(float64(sPix[o0])*om + float64(sPix[o1])*wy)
			dPix[do+1] = clampByte(float64(sPix[o0+1])*om + float64(sPix[o1+1])*wy)
			dPix[do+2] = clampByte(float64(sPix[o0+2])*om + float64(sPix[o1+2])*wy)
			dPix[do+3] = 255
		}
	}
	return dst, true
}

// curveMatchPair is a candidate (track, strip centroid) match in dewarpCurvedPage.
type curveMatchPair struct {
	ti, ci int
	dist   float64
}

// sortCurveMatchPairs stably orders pairs by ascending dist using less. Dense
// ruled or halftone pages yield tens of thousands of pairs per strip, so this
// must stay O(n log n) rather than an insertion sort.
func sortCurveMatchPairs(pairs []curveMatchPair, less func(a, b float64) bool) {
	sort.SliceStable(pairs, func(i, j int) bool { return less(pairs[i].dist, pairs[j].dist) })
}

// solveSmallLinear solves an n×n linear system (n <= 3) via Gaussian
// elimination with partial pivoting.
func solveSmallLinear(a [3][3]float64, b [3]float64, n int) ([3]float64, bool) {
	var x [3]float64
	for col := 0; col < n; col++ {
		pivot := col
		maxAbs := math.Abs(a[col][col])
		for r := col + 1; r < n; r++ {
			if v := math.Abs(a[r][col]); v > maxAbs {
				maxAbs = v
				pivot = r
			}
		}
		if maxAbs < 1e-12 {
			return x, false
		}
		if pivot != col {
			a[col], a[pivot] = a[pivot], a[col]
			b[col], b[pivot] = b[pivot], b[col]
		}
		piv := a[col][col]
		for r := col + 1; r < n; r++ {
			f := a[r][col] / piv
			a[r][col] = 0
			for k := col + 1; k < n; k++ {
				a[r][k] -= f * a[col][k]
			}
			b[r] -= f * b[col]
		}
	}
	for r := n - 1; r >= 0; r-- {
		sum := b[r]
		for k := r + 1; k < n; k++ {
			sum -= a[r][k] * x[k]
		}
		if math.Abs(a[r][r]) < 1e-12 {
			return x, false
		}
		x[r] = sum / a[r][r]
	}
	return x, true
}

// downsampleBackdropNRGBA box/area-averages src down to targetDPI when
// targetDPI > 0 and srcDPI > targetDPI*1.05; otherwise it returns src
// unmodified.
func downsampleBackdropNRGBA(src *image.NRGBA, srcDPI, targetDPI float64) *image.NRGBA {
	if src == nil {
		return nil
	}
	if targetDPI <= 0 || srcDPI <= targetDPI*1.05 {
		return src
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 1 || sh <= 1 {
		return src
	}
	scale := targetDPI / srcDPI
	dw := int(math.Round(float64(sw) * scale))
	dh := int(math.Round(float64(sh) * scale))
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	if dw >= sw && dh >= sh {
		return src
	}
	return downscaleAreaBox(src, dw, dh)
}
