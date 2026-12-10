package gopdf

import (
	"context"
	"image"
	"math"
	"sort"
)

// Advanced pure-Go scan preprocessing and born-digital embedded raster OCR:
//   1. normalizeIllumination: 2D downsampled local background surface (percentile
//      + outlier morphological closing + smoothing + bilinear upsample) with
//      chroma-preserving ratio normalization to flatten uneven phone shadows and
//      flash falloff while skipping dark-mode and already-uniform pages safely.
//   2. suppressBleedThrough: global bimodal Otsu ink-vs-ghost separation paired
//      with 3x3 local stroke contrast protection to push reverse-side ghost
//      bleed-through cleanly toward local paper color without eroding real text.
//   3. descreenHalftone: periodic 2D high-frequency halftone screening tile
//      detector + edge-preserving joint bilateral descreening restricted solely
//      to detected halftone tiles.
//   4. detectDigitalPageRasterRegions + ocrDigitalPageEmbeddedImagesContext:
//      detects significant embedded raster images on PageDigital pages and OCRs
//      their crops into page-space OCRLayoutWord coordinates.

// normalizeIllumination flattens uneven illumination gradients (camera shadows,
// flash hot-spots, folded paper falloff) by building a smooth 2D downsampled
// local RGB background surface (per-cell 85th percentile + morphological
// closing of dark solid graphic blocks + 3x3 binomial smoothing + bilinear
// upsampling) and applying chroma-preserving ratio normalization.
//
// Dark-mode pages and already-uniform pages are skipped safely, returning
// (src, false) without allocating or mutating src.
func normalizeIllumination(src *image.NRGBA) (*image.NRGBA, bool) {
	if src == nil {
		return src, false
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 32 || h < 32 {
		return src, false
	}

	// Quick dark-mode guard using coarse subsampled luminance distribution.
	stepX := max(1, w/64)
	stepY := max(1, h/64)
	var coarseLum []uint8
	minXOff := (b.Min.X - src.Rect.Min.X) * 4
	for y := 0; y < h; y += stepY {
		rowOff := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + minXOff
		for x := 0; x < w; x += stepX {
			o := rowOff + x*4
			coarseLum = append(coarseLum, rgbLuminance(src.Pix[o], src.Pix[o+1], src.Pix[o+2]))
		}
	}
	if len(coarseLum) == 0 {
		return src, false
	}
	p50 := int(percentileU8(coarseLum, 0.50))
	p75 := int(percentileU8(coarseLum, 0.75))
	p90 := int(percentileU8(coarseLum, 0.90))
	// Skip dark-mode slides, blueprints, and inverted microfilm safely.
	if p75 < 110 || (p50 < 95 && p90 < 145) {
		return src, false
	}

	// Choose adaptive coarse grid cell size so gradients are resolved cleanly
	// across both low-res photos and 300-DPI scans.
	cell := max(16, min(64, min(w, h)/12))
	gw := (w + cell - 1) / cell
	gh := (h + cell - 1) / cell
	if gw < 2 && gh < 2 {
		return src, false
	}
	nCells := gw * gh

	bgR := make([]float64, nCells)
	bgG := make([]float64, nCells)
	bgB := make([]float64, nCells)
	bgL := make([]float64, nCells)
	cellHighChroma := make([]bool, nCells)

	for by := 0; by < gh; by++ {
		y0 := by * cell
		y1 := min(h, y0+cell)
		for bx := 0; bx < gw; bx++ {
			x0 := bx * cell
			x1 := min(w, x0+cell)
			var hR, hG, hB, hL [256]int
			total := 0
			hiChroma := 0
			for y := y0; y < y1; y++ {
				rowOff := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + minXOff
				for x := x0; x < x1; x++ {
					o := rowOff + x*4
					r, g, bl := src.Pix[o], src.Pix[o+1], src.Pix[o+2]
					hR[r]++
					hG[g]++
					hB[bl]++
					hL[rgbLuminance(r, g, bl)]++
					mx := max(int(r), max(int(g), int(bl)))
					mn := min(int(r), min(int(g), int(bl)))
					if mx-mn > 55 {
						hiChroma++
					}
					total++
				}
			}
			idx := by*gw + bx
			if total == 0 {
				bgR[idx], bgG[idx], bgB[idx], bgL[idx] = 255, 255, 255, 255
				continue
			}
			bgR[idx] = float64(histPercentile(&hR, total, 0.85))
			bgG[idx] = float64(histPercentile(&hG, total, 0.85))
			bgB[idx] = float64(histPercentile(&hB, total, 0.85))
			bgL[idx] = float64(histPercentile(&hL, total, 0.85))
			if hiChroma*100 >= total*55 {
				cellHighChroma[idx] = true
			}
		}
	}

	// Morphological outlier closing on the coarse background grid: fill isolated
	// dark graphic/banner blocks from surrounding paper cells via BFS so solid
	// dark boxes never distort the illumination surface or trigger false runs.
	sortedL := make([]float64, nCells)
	copy(sortedL, bgL)
	sort.Float64s(sortedL)
	brightRef := sortedL[int(math.Round(0.90*float64(nCells-1)))]

	if brightRef >= 140 {
		isOutlier := make([]bool, nCells)
		outCnt := 0
		for by := 0; by < gh; by++ {
			for bx := 0; bx < gw; bx++ {
				idx := by*gw + bx
				if bgL[idx] < 55 || (bgL[idx] < 115 && cellHighChroma[idx]) {
					isOutlier[idx] = true
					outCnt++
					continue
				}
				// Also detect sharp 1-cell dark graphic drops relative to 3x3 bright neighbors.
				maxNb := bgL[idx]
				for dy := -1; dy <= 1; dy++ {
					ny := by + dy
					if ny < 0 || ny >= gh {
						continue
					}
					for dx := -1; dx <= 1; dx++ {
						nx := bx + dx
						if nx < 0 || nx >= gw {
							continue
						}
						if v := bgL[ny*gw+nx]; v > maxNb {
							maxNb = v
						}
					}
				}
				if maxNb-bgL[idx] > 85 && bgL[idx] < 105 {
					isOutlier[idx] = true
					outCnt++
				}
			}
		}
		if outCnt > 0 && outCnt*2 < nCells {
			filled := make([]bool, nCells)
			queue := make([]int, 0, nCells)
			for i := 0; i < nCells; i++ {
				if !isOutlier[i] {
					filled[i] = true
					queue = append(queue, i)
				}
			}
			for head := 0; head < len(queue); head++ {
				cur := queue[head]
				cx, cy := cur%gw, cur/gw
				tryFill := func(ni int) {
					if !filled[ni] {
						filled[ni] = true
						bgR[ni] = bgR[cur]
						bgG[ni] = bgG[cur]
						bgB[ni] = bgB[cur]
						bgL[ni] = bgL[cur]
						queue = append(queue, ni)
					}
				}
				if cx > 0 {
					tryFill(cur - 1)
				}
				if cx+1 < gw {
					tryFill(cur + 1)
				}
				if cy > 0 {
					tryFill(cur - gw)
				}
				if cy+1 < gh {
					tryFill(cur + gw)
				}
			}
		}
	}

	// Smooth the coarse illumination surface with a 3x3 binomial filter.
	smR := smoothGrid3x3(bgR, gw, gh)
	smG := smoothGrid3x3(bgG, gw, gh)
	smB := smoothGrid3x3(bgB, gw, gh)
	smL := smoothGrid3x3(bgL, gw, gh)

	// Measure robust illumination spread; skip already-uniform pages safely.
	copy(sortedL, smL)
	sort.Float64s(sortedL)
	p05L := sortedL[int(math.Round(0.05*float64(nCells-1)))]
	p95L := sortedL[int(math.Round(0.95*float64(nCells-1)))]
	p98L := sortedL[int(math.Round(0.98*float64(nCells-1)))]
	spread := p98L - p05L
	if spread < 24.0 || p95L < 110.0 {
		return src, false
	}

	// Target neutral paper reflectance: match the bright unshadowed portion of
	// the page (capped into [235, 250] so bright highlights don't blow out).
	targetLum := p95L
	if targetLum < 235.0 {
		targetLum = 235.0
	} else if targetLum > 250.0 {
		targetLum = 250.0
	}
	sortedR := append([]float64(nil), smR...)
	sortedG := append([]float64(nil), smG...)
	sortedB := append([]float64(nil), smB...)
	sort.Float64s(sortedR)
	sort.Float64s(sortedG)
	sort.Float64s(sortedB)
	idx95 := int(math.Round(0.95 * float64(nCells-1)))
	tgtR := math.Max(230.0, math.Min(250.0, sortedR[idx95]))
	tgtG := math.Max(230.0, math.Min(250.0, sortedG[idx95]))
	tgtB := math.Max(230.0, math.Min(250.0, sortedB[idx95]))
	// Keep paper neutral when source bright paper is already near-neutral.
	if math.Abs(tgtR-tgtG) < 12 && math.Abs(tgtG-tgtB) < 12 && math.Abs(tgtR-tgtB) < 12 {
		tgtR, tgtG, tgtB = targetLum, targetLum, targetLum
	}

	// Precompute horizontal bilinear weights for upsampling the background surface.
	x0s := make([]int, w)
	x1s := make([]int, w)
	wxs := make([]float64, w)
	for x := 0; x < w; x++ {
		gx := (float64(x)+0.5)/float64(cell) - 0.5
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

	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		gy := (float64(y)+0.5)/float64(cell) - 0.5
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
		sRow := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + minXOff
		dRow := y * dst.Stride

		for x := 0; x < w; x++ {
			x0, x1, wx := x0s[x], x1s[x], wxs[x]
			i00, i10, i01, i11 := r0+x0, r0+x1, r1+x0, r1+x1
			w00 := (1 - wx) * (1 - wy)
			w10 := wx * (1 - wy)
			w01 := (1 - wx) * wy
			w11 := wx * wy

			locL := smL[i00]*w00 + smL[i10]*w10 + smL[i01]*w01 + smL[i11]*w11
			locR := smR[i00]*w00 + smR[i10]*w10 + smR[i01]*w01 + smR[i11]*w11
			locG := smG[i00]*w00 + smG[i10]*w10 + smG[i01]*w01 + smG[i11]*w11
			locB := smB[i00]*w00 + smB[i10]*w10 + smB[i01]*w01 + smB[i11]*w11

			if locL < 32 {
				locL = 32
			}
			lumGain := targetLum / locL
			if lumGain > 2.8 {
				lumGain = 2.8
			} else if lumGain < 0.7 {
				lumGain = 0.7
			}

			// Allow gentle per-channel cast compensation bounded tightly to lumGain
			// so chromatic ink hues are faithfully preserved.
			loG, hiG := lumGain*0.88, lumGain*1.12
			gR := clampFloat(tgtR/math.Max(32.0, locR), loG, hiG)
			gG := clampFloat(tgtG/math.Max(32.0, locG), loG, hiG)
			gB := clampFloat(tgtB/math.Max(32.0, locB), loG, hiG)

			so := sRow + x*4
			do := dRow + x*4
			dst.Pix[do] = clampByte(float64(src.Pix[so]) * gR)
			dst.Pix[do+1] = clampByte(float64(src.Pix[so+1]) * gG)
			dst.Pix[do+2] = clampByte(float64(src.Pix[so+2]) * gB)
			dst.Pix[do+3] = 255
		}
	}
	return dst, true
}

func histPercentile(hist *[256]int, total int, p float64) int {
	if total <= 0 {
		return 255
	}
	target := int(math.Round(p * float64(total-1)))
	if target < 0 {
		target = 0
	} else if target >= total {
		target = total - 1
	}
	acc := 0
	for v := 0; v < 256; v++ {
		acc += hist[v]
		if acc > target {
			return v
		}
	}
	return 255
}

func smoothGrid3x3(grid []float64, gw, gh int) []float64 {
	out := make([]float64, len(grid))
	for by := 0; by < gh; by++ {
		ym := max(0, by-1)
		yp := min(gh-1, by+1)
		for bx := 0; bx < gw; bx++ {
			xm := max(0, bx-1)
			xp := min(gw-1, bx+1)
			s := grid[ym*gw+xm] + 2*grid[ym*gw+bx] + grid[ym*gw+xp] +
				2*grid[by*gw+xm] + 4*grid[by*gw+bx] + 2*grid[by*gw+xp] +
				grid[yp*gw+xm] + 2*grid[yp*gw+bx] + grid[yp*gw+xp]
			out[by*gw+bx] = s / 16.0
		}
	}
	return out
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// otsuThresholdRange computes the optimal Otsu between-class variance threshold
// within [lo, hi] inclusive of a 256-bin luminance histogram, returning the
// threshold t, class means mu1 (<= t) and mu2 (> t), and pixel counts n1, n2.
func otsuThresholdRange(hist *[256]int, lo, hi int) (thresh int, mu1, mu2 float64, n1, n2 int) {
	if lo < 0 {
		lo = 0
	}
	if hi > 255 {
		hi = 255
	}
	total := 0
	var sumTotal float64
	for v := lo; v <= hi; v++ {
		c := hist[v]
		total += c
		sumTotal += float64(v * c)
	}
	if total == 0 {
		return (lo + hi) / 2, 0, 0, 0, 0
	}

	bestVar := -1.0
	bestT := (lo + hi) / 2
	var bestMu1, bestMu2 float64
	var bestN1, bestN2 int

	wB := 0
	var sumB float64
	for t := lo; t < hi; t++ {
		wB += hist[t]
		if wB == 0 {
			continue
		}
		wF := total - wB
		if wF == 0 {
			break
		}
		sumB += float64(t * hist[t])
		mB := sumB / float64(wB)
		mF := (sumTotal - sumB) / float64(wF)
		diff := mB - mF
		varBetween := float64(wB) * float64(wF) * diff * diff
		if varBetween > bestVar {
			bestVar = varBetween
			bestT = t
			bestMu1 = mB
			bestMu2 = mF
			bestN1 = wB
			bestN2 = wF
		}
	}
	return bestT, bestMu1, bestMu2, bestN1, bestN2
}

// suppressBleedThrough detects faint reverse-side bleed-through ghost ink in
// the mid-gray band between paper and primary dark ink using global bimodal
// Otsu ink-vs-ghost separation combined with local 3x3 stroke-contrast
// protection, pushing ghost pixels cleanly toward the local paper color while
// leaving primary text, anti-aliased stroke edges, colored headings, uniformly
// faint photocopies, and dark-mode pages completely intact.
//
// Returns (cleaned, suppressedPixelCount). When no bleed-through is detected,
// returns (src, 0) without mutating src.
func suppressBleedThrough(src *image.NRGBA, bg [3]uint8) (*image.NRGBA, int) {
	if src == nil {
		return src, 0
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 16 || h < 16 {
		return src, 0
	}
	bgLum := int(rgbLuminance(bg[0], bg[1], bg[2]))
	// Skip dark-mode / dark-paper pages.
	if bgLum < 165 {
		return src, 0
	}

	paperFloor := bgLum - 12
	if paperFloor < 130 {
		return src, 0
	}

	n := w * h
	lum := make([]uint8, n)
	chroma := make([]uint8, n)
	var nonPaperHist [256]int
	minXOff := (b.Min.X - src.Rect.Min.X) * 4

	for y := 0; y < h; y++ {
		sRow := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + minXOff
		lRow := y * w
		for x := 0; x < w; x++ {
			o := sRow + x*4
			r, g, bl := src.Pix[o], src.Pix[o+1], src.Pix[o+2]
			l := rgbLuminance(r, g, bl)
			lum[lRow+x] = l
			mx := max(int(r), max(int(g), int(bl)))
			mn := min(int(r), min(int(g), int(bl)))
			ch := uint8(mx - mn)
			chroma[lRow+x] = ch
			if int(l) < paperFloor && ch < 45 {
				nonPaperHist[l]++
			}
		}
	}

	// Global Otsu bimodal separation on non-paper low-chroma pixels:
	// Class 1 = primary dark ink, Class 2 = faint mid-gray ghost bleed-through.
	otsuInk, muPrimary, muGhost, nPrimary, nGhost := otsuThresholdRange(&nonPaperHist, 0, paperFloor-1)

	minPrimary := max(30, n/4000)
	minGhost := max(35, n/3000)
	if nPrimary < minPrimary || nGhost < minGhost {
		return src, 0
	}
	// Require genuine bimodal separation: dark front-side ink + clearly lighter
	// mid-gray ghost band (guards uniformly faint photocopies and clean pages).
	if muPrimary > 105 || muGhost < 132 || muGhost-muPrimary < 45 || float64(bgLum)-muGhost < 12 {
		return src, 0
	}

	primaryMax := otsuInk
	if primaryMax > 125 {
		primaryMax = 125
	}
	if primaryMax < 45 {
		primaryMax = 45
	}

	// Classify primary dark ink (including colored dark ink) and protect every
	// pixel within a 1px 8-neighborhood of primary ink so crisp anti-aliased
	// text edges are never eroded.
	isPrimary := make([]bool, n)
	for i := 0; i < n; i++ {
		if int(lum[i]) <= primaryMax {
			isPrimary[i] = true
		}
	}

	ghostMask := make([]bool, n)
	ghostCount := 0
	ghostMinLum := primaryMax + 1
	if ghostMinLum < 120 {
		ghostMinLum = 120
	}

	for y := 0; y < h; y++ {
		row := y * w
		y0 := max(0, y-1)
		y1 := min(h-1, y+1)
		for x := 0; x < w; x++ {
			idx := row + x
			l := int(lum[idx])
			if l < ghostMinLum || l >= paperFloor || chroma[idx] >= 45 {
				continue
			}
			// Check 3x3 local neighborhood for primary dark ink or sharp dark stroke edge.
			nearPrimary := false
			localMin := 255
			x0 := max(0, x-1)
			x1 := min(w-1, x+1)
			for ny := y0; ny <= y1 && !nearPrimary; ny++ {
				nRow := ny * w
				for nx := x0; nx <= x1; nx++ {
					ni := nRow + nx
					if isPrimary[ni] {
						nearPrimary = true
						break
					}
					if int(lum[ni]) < localMin {
						localMin = int(lum[ni])
					}
				}
			}
			if nearPrimary || localMin <= primaryMax {
				continue
			}
			ghostMask[idx] = true
			ghostCount++
		}
	}

	if ghostCount < minGhost {
		return src, 0
	}

	// Bleed-through ghosts are thin reverse-side strokes sitting on paper.
	// Ghost-candidate components containing a pixel with no paper pixel within
	// ghostSolidR are solid gray content (grayscale photos, shaded table cells,
	// tinted sidebars) and must be preserved rather than erased to paper.
	const ghostSolidR = 8
	ps := w + 1
	paperPS := make([]int32, (h+1)*ps)
	for y := 0; y < h; y++ {
		var acc int32
		lRow := y * w
		cur := (y + 1) * ps
		prev := y * ps
		for x := 0; x < w; x++ {
			if int(lum[lRow+x]) >= paperFloor {
				acc++
			}
			paperPS[cur+x+1] = paperPS[prev+x+1] + acc
		}
	}
	isSolid := func(idx int) bool {
		x, y := idx%w, idx/w
		x0, y0 := max(0, x-ghostSolidR), max(0, y-ghostSolidR)
		x1, y1 := min(w, x+ghostSolidR+1), min(h, y+ghostSolidR+1)
		return paperPS[y1*ps+x1]-paperPS[y0*ps+x1]-paperPS[y1*ps+x0]+paperPS[y0*ps+x0] == 0
	}
	seen := make([]bool, n)
	var compQueue []int
	for start := 0; start < n; start++ {
		if !ghostMask[start] || seen[start] {
			continue
		}
		seen[start] = true
		compQueue = append(compQueue[:0], start)
		solid := false
		for head := 0; head < len(compQueue); head++ {
			cur := compQueue[head]
			if !solid && isSolid(cur) {
				solid = true
			}
			cx, cy := cur%w, cur/w
			if cx > 0 && ghostMask[cur-1] && !seen[cur-1] {
				seen[cur-1] = true
				compQueue = append(compQueue, cur-1)
			}
			if cx+1 < w && ghostMask[cur+1] && !seen[cur+1] {
				seen[cur+1] = true
				compQueue = append(compQueue, cur+1)
			}
			if cy > 0 && ghostMask[cur-w] && !seen[cur-w] {
				seen[cur-w] = true
				compQueue = append(compQueue, cur-w)
			}
			if cy+1 < h && ghostMask[cur+w] && !seen[cur+w] {
				seen[cur+w] = true
				compQueue = append(compQueue, cur+w)
			}
		}
		if solid {
			for _, idx := range compQueue {
				ghostMask[idx] = false
			}
			ghostCount -= len(compQueue)
		}
	}
	if ghostCount < minGhost {
		return src, 0
	}

	dst := cloneNRGBA(src)
	dstMinXOff := (b.Min.X - dst.Rect.Min.X) * 4

	// Estimate local paper color in a coarse 16x16 grid so tinted/cream or
	// gently shaded paper matches seamlessly when lifting ghost pixels.
	const pCell = 16
	pgw := (w + pCell - 1) / pCell
	pgh := (h + pCell - 1) / pCell
	cellPaper := make([][3]uint8, pgw*pgh)
	for by := 0; by < pgh; by++ {
		y0 := by * pCell
		y1 := min(h, y0+pCell)
		for bx := 0; bx < pgw; bx++ {
			x0 := bx * pCell
			x1 := min(w, x0+pCell)
			var sr, sg, sb, cnt int
			for y := y0; y < y1; y++ {
				sRow := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + minXOff
				lRow := y * w
				for x := x0; x < x1; x++ {
					if int(lum[lRow+x]) >= paperFloor {
						o := sRow + x*4
						sr += int(src.Pix[o])
						sg += int(src.Pix[o+1])
						sb += int(src.Pix[o+2])
						cnt++
					}
				}
			}
			if cnt >= 8 {
				cellPaper[by*pgw+bx] = [3]uint8{
					uint8((sr + cnt/2) / cnt),
					uint8((sg + cnt/2) / cnt),
					uint8((sb + cnt/2) / cnt),
				}
			} else {
				cellPaper[by*pgw+bx] = bg
			}
		}
	}

	for y := 0; y < h; y++ {
		dRow := (b.Min.Y+y-dst.Rect.Min.Y)*dst.Stride + dstMinXOff
		lRow := y * w
		pRow := (y / pCell) * pgw
		for x := 0; x < w; x++ {
			if !ghostMask[lRow+x] {
				continue
			}
			pc := cellPaper[pRow+x/pCell]
			o := dRow + x*4
			dst.Pix[o] = pc[0]
			dst.Pix[o+1] = pc[1]
			dst.Pix[o+2] = pc[2]
			dst.Pix[o+3] = 255
		}
	}
	return dst, ghostCount
}

// descreenHalftone detects periodic high-frequency 2D halftone dot screening
// tiles via bidirectional gradient sign-reversal density across tile quadrants
// and applies gentle edge-preserving joint bilateral descreening ONLY inside
// detected halftone tiles (leaving crisp text, barcodes, and flat paper
// completely untouched).
//
// Returns (cleaned, halftoneTileCount). When no halftone tiles are found,
// returns (src, 0) without mutating src.
// descreenRangeExp is the exponential used to build descreenHalftone's
// bilateral range-weight table (a variable so tests can count evaluations).
var descreenRangeExp = math.Exp

func descreenHalftone(src *image.NRGBA) (*image.NRGBA, int) {
	if src == nil {
		return src, 0
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	const tileSize = 16
	if w < tileSize || h < tileSize {
		return src, 0
	}

	lum := make([]uint8, w*h)
	minXOff := (b.Min.X - src.Rect.Min.X) * 4
	for y := 0; y < h; y++ {
		sRow := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + minXOff
		lRow := y * w
		for x := 0; x < w; x++ {
			o := sRow + x*4
			lum[lRow+x] = rgbLuminance(src.Pix[o], src.Pix[o+1], src.Pix[o+2])
		}
	}

	gw := (w + tileSize - 1) / tileSize
	gh := (h + tileSize - 1) / tileSize
	isHalftone := make([]bool, gw*gh)
	halftoneTiles := 0

	// countSignReversals counts strong alternating luminance extrema along a
	// 1D scanline segment (detects periods 2..6 px, e.g. Bayer/clustered screens).
	const stepThresh = 22
	countRowReversals := func(y, x0, x1 int) int {
		row := y * w
		prevDir := 0
		revs := 0
		anchor := int(lum[row+x0])
		for x := x0 + 1; x < x1; x++ {
			v := int(lum[row+x])
			diff := v - anchor
			if diff >= stepThresh {
				if prevDir < 0 {
					revs++
				}
				prevDir = 1
				anchor = v
			} else if diff <= -stepThresh {
				if prevDir > 0 {
					revs++
				}
				prevDir = -1
				anchor = v
			} else {
				// Track running extremum in current direction so gradual 2-3px ramps still reverse.
				if (prevDir > 0 && v > anchor) || (prevDir < 0 && v < anchor) {
					anchor = v
				}
			}
		}
		return revs
	}
	countColReversals := func(x, y0, y1 int) int {
		prevDir := 0
		revs := 0
		anchor := int(lum[y0*w+x])
		for y := y0 + 1; y < y1; y++ {
			v := int(lum[y*w+x])
			diff := v - anchor
			if diff >= stepThresh {
				if prevDir < 0 {
					revs++
				}
				prevDir = 1
				anchor = v
			} else if diff <= -stepThresh {
				if prevDir > 0 {
					revs++
				}
				prevDir = -1
				anchor = v
			} else {
				if (prevDir > 0 && v > anchor) || (prevDir < 0 && v < anchor) {
					anchor = v
				}
			}
		}
		return revs
	}

	for ty := 0; ty < gh; ty++ {
		y0 := ty * tileSize
		y1 := min(h, y0+tileSize)
		th := y1 - y0
		if th < 8 {
			continue
		}
		for tx := 0; tx < gw; tx++ {
			x0 := tx * tileSize
			x1 := min(w, x0+tileSize)
			tw := x1 - x0
			if tw < 8 {
				continue
			}

			// Measure bidirectional oscillation across rows and columns.
			totalRevX := 0
			activeRows := 0
			for y := y0; y < y1; y++ {
				r := countRowReversals(y, x0, x1)
				totalRevX += r
				if r >= 2 {
					activeRows++
				}
			}
			totalRevY := 0
			activeCols := 0
			for x := x0; x < x1; x++ {
				r := countColReversals(x, y0, y1)
				totalRevY += r
				if r >= 2 {
					activeCols++
				}
			}

			// Require dense periodic oscillation in BOTH X and Y (excludes 1D
			// barcodes, rules, flat paper, and sparse single text strokes).
			meanRevX := float64(totalRevX) / float64(th)
			meanRevY := float64(totalRevY) / float64(tw)
			if meanRevX < 2.2 || meanRevY < 2.2 {
				continue
			}
			if activeRows*100 < th*55 || activeCols*100 < tw*55 {
				continue
			}

			// Spatial uniformity across 4 sub-quadrants of the tile: halftone
			// screening covers at least 3 of 4 quadrants evenly.
			midX := x0 + tw/2
			midY := y0 + th/2
			quadsActive := 0
			qRects := [4][4]int{
				{x0, y0, midX, midY},
				{midX, y0, x1, midY},
				{x0, midY, midX, y1},
				{midX, midY, x1, y1},
			}
			for _, qr := range qRects {
				qx0, qy0, qx1, qy1 := qr[0], qr[1], qr[2], qr[3]
				if qx1-qx0 < 3 || qy1-qy0 < 3 {
					continue
				}
				qRevX, qRevY := 0, 0
				for y := qy0; y < qy1; y++ {
					qRevX += countRowReversals(y, qx0, qx1)
				}
				for x := qx0; x < qx1; x++ {
					qRevY += countColReversals(x, qy0, qy1)
				}
				if qRevX >= (qy1-qy0) && qRevY >= (qx1-qx0) {
					quadsActive++
				}
			}
			if quadsActive >= 3 {
				isHalftone[ty*gw+tx] = true
				halftoneTiles++
			}
		}
	}

	if halftoneTiles == 0 {
		return src, 0
	}

	// Build a 3x3 box-averaged luminance guide image so the joint bilateral
	// filter blends periodic halftone dots smoothly while preserving sharp
	// macro-edges (overlaid dark text strokes and photo borders).
	// Guide values are stored in exact 1/36 luminance units (36 is divisible by
	// every 3x3 window count 4, 6, 9) so the bilateral range weight is a table
	// lookup instead of 25 math.Exp evaluations per halftone pixel.
	const guideScale = 36
	guide := make([]int32, w*h)
	for y := 0; y < h; y++ {
		ty := y / tileSize
		for x := 0; x < w; x++ {
			tx := x / tileSize
			// Only need guide inside or within 2px of a halftone tile.
			nearHT := isHalftone[ty*gw+tx]
			if !nearHT {
				for dy := -1; dy <= 1 && !nearHT; dy++ {
					ny := ty + dy
					if ny < 0 || ny >= gh {
						continue
					}
					for dx := -1; dx <= 1; dx++ {
						nx := tx + dx
						if nx >= 0 && nx < gw && isHalftone[ny*gw+nx] {
							nearHT = true
							break
						}
					}
				}
			}
			if !nearHT {
				continue
			}
			sum := 0
			cnt := 0
			for dy := -1; dy <= 1; dy++ {
				ny := y + dy
				if ny < 0 || ny >= h {
					continue
				}
				nRow := ny * w
				for dx := -1; dx <= 1; dx++ {
					nx := x + dx
					if nx >= 0 && nx < w {
						sum += int(lum[nRow+nx])
						cnt++
					}
				}
			}
			guide[y*w+x] = int32(sum * guideScale / cnt)
		}
	}

	// 5x5 spatial Gaussian kernel weights (sigma_s = 1.6).
	var spatialW [5][5]float64
	const invTwoSigS2 = 1.0 / (2.0 * 1.6 * 1.6)
	const invTwoSigR2 = 1.0 / (2.0 * 35.0 * 35.0)
	for dy := -2; dy <= 2; dy++ {
		for dx := -2; dx <= 2; dx++ {
			spatialW[dy+2][dx+2] = math.Exp(-float64(dx*dx+dy*dy) * invTwoSigS2)
		}
	}

	const maxGuide = 255 * guideScale
	rangeW := make([]float64, 2*maxGuide+1)
	for d := -maxGuide; d <= maxGuide; d++ {
		diff := float64(d) / guideScale
		rangeW[d+maxGuide] = descreenRangeExp(-(diff * diff) * invTwoSigR2)
	}

	dst := cloneNRGBA(src)
	dstMinXOff := (b.Min.X - dst.Rect.Min.X) * 4

	for ty := 0; ty < gh; ty++ {
		y0 := ty * tileSize
		y1 := min(h, y0+tileSize)
		for tx := 0; tx < gw; tx++ {
			if !isHalftone[ty*gw+tx] {
				continue
			}
			x0 := tx * tileSize
			x1 := min(w, x0+tileSize)
			for y := y0; y < y1; y++ {
				dRow := (b.Min.Y+y-dst.Rect.Min.Y)*dst.Stride + dstMinXOff
				for x := x0; x < x1; x++ {
					gc := guide[y*w+x]
					var rSum, gSum, bSum, wSum float64
					for dy := -2; dy <= 2; dy++ {
						ny := y + dy
						if ny < 0 || ny >= h {
							continue
						}
						sRow := (b.Min.Y+ny-src.Rect.Min.Y)*src.Stride + minXOff
						gRow := ny * w
						for dx := -2; dx <= 2; dx++ {
							nx := x + dx
							if nx < 0 || nx >= w {
								continue
							}
							wt := spatialW[dy+2][dx+2] * rangeW[guide[gRow+nx]-gc+maxGuide]
							so := sRow + nx*4
							rSum += float64(src.Pix[so]) * wt
							gSum += float64(src.Pix[so+1]) * wt
							bSum += float64(src.Pix[so+2]) * wt
							wSum += wt
						}
					}
					if wSum > 0 {
						inv := 1.0 / wSum
						do := dRow + x*4
						dst.Pix[do] = clampByte(rSum * inv)
						dst.Pix[do+1] = clampByte(gSum * inv)
						dst.Pix[do+2] = clampByte(bSum * inv)
						dst.Pix[do+3] = 255
					}
				}
			}
		}
	}
	return dst, halftoneTiles
}

// ============================================================================
// Embedded Raster Region Detection & OCR on Born-Digital (PageDigital) Pages
// ============================================================================

// digitalEmbeddedRaster represents a significant, non-solid embedded raster
// image placed on a born-digital PDF page that is not covered by existing
// digital text and is a candidate for embedded-image OCR.
type digitalEmbeddedRaster struct {
	ref            ImageRef
	img            *image.NRGBA
	x0, y0         float64 // top-left visible displayed coordinates in points (cropped & UserUnit-scaled)
	x1, y1         float64 // bottom-right visible displayed coordinates in points
	dispX0, dispY0 float64 // unclipped displayed coordinates in points for exact word overlap checks
	dispX1, dispY1 float64
	mbX0, mbY0     float64 // ImportPage-space unscaled normalized MediaBox top-left coordinates
	mbX1, mbY1     float64 // ImportPage-space unscaled normalized MediaBox bottom-right coordinates
	areaFrac       float64 // fraction of effective page area covered
}

func transformDigitalBoxesCW(boxes []hybridDigitalBox, rot int, unrotW, unrotH float64) []hybridDigitalBox {
	rot = ((rot % 360) + 360) % 360
	if rot == 0 || len(boxes) == 0 || unrotW <= 0 || unrotH <= 0 {
		return boxes
	}
	out := make([]hybridDigitalBox, len(boxes))
	for i, b := range boxes {
		x0, y0, x1, y1 := transformTopLeftRectCW(b.X0, b.Y0, b.X1, b.Y1, rot, unrotW, unrotH)
		out[i] = hybridDigitalBox{X0: x0, Y0: y0, X1: x1, Y1: y1, Text: b.Text}
	}
	return out
}

const (
	minDigitalRasterW       = 120
	minDigitalRasterH       = 60
	minDigitalRasterAreaPct = 0.02
	maxDigitalRasterRegions = 16
)

// detectDigitalPageRasterRegions finds significant embedded raster images on a
// PageDigital page (>= 120x60 px, >= 2% page area, non-solid/non-blank, and
// not covered by existing visible digital text).
func detectDigitalPageRasterRegions(r *Reader, page int, info pageClassInfo) []digitalEmbeddedRaster {
	if r == nil || page < 0 || page >= r.NumPages() || info.kind != PageDigital {
		return nil
	}
	if info.pageW <= 0 || info.pageH <= 0 {
		return nil
	}

	imgs := info.images
	if len(imgs) == 0 {
		var err error
		imgs, err = r.PageImages(page)
		if err != nil || len(imgs) == 0 {
			return nil
		}
	}

	vis := info.boxes.EffectiveCropBox()
	dx := info.boxes.MediaBox.LLX - vis.LLX
	dy := vis.URY - info.boxes.MediaBox.URY
	uu := info.boxes.UserUnit
	if uu <= 0 {
		uu = 1.0
	}
	pageArea := info.pageW * info.pageH
	rot := ((info.rotate % 360) + 360) % 360
	unrotW := vis.Width() * uu
	unrotH := vis.Height() * uu
	if unrotW <= 0 || unrotH <= 0 {
		unrotW, unrotH = info.pageW, info.pageH
	}
	digitalBoxes := transformDigitalBoxesCW(collectVisibleDigitalBoxes(r, page), rot, unrotW, unrotH)
	mb := info.boxes.MediaBox.Normalized()
	mbW, mbH := mb.Width(), mb.Height()

	var regions []digitalEmbeddedRaster
	for _, im := range imgs {
		if im.IsStencilMask() || im.W <= 0 || im.H <= 0 {
			continue
		}
		// Quick pre-decode dimension check allowing 90/270 rotation before upright check.
		if max(im.Width, im.Height) < minDigitalRasterW || min(im.Width, im.Height) < minDigitalRasterH {
			continue
		}

		// Map unrotated top-left page-point box into displayed page space.
		ux0 := (im.X + dx) * uu
		uy0 := (im.Y + dy) * uu
		ux1 := (im.X + im.W + dx) * uu
		uy1 := (im.Y + im.H + dy) * uu
		dispX0, dispY0, dispX1, dispY1 := transformTopLeftRectCW(ux0, uy0, ux1, uy1, rot, unrotW, unrotH)

		x0 := math.Max(0, dispX0)
		y0 := math.Max(0, dispY0)
		x1 := math.Min(info.pageW, dispX1)
		y1 := math.Min(info.pageH, dispY1)
		rw, rh := x1-x0, y1-y0
		if rw <= 1 || rh <= 1 {
			continue
		}
		areaFrac := (rw * rh) / pageArea
		if areaFrac < minDigitalRasterAreaPct {
			continue
		}

		// Skip images covered by existing born-digital text (e.g. background
		// letterheads, subtle page watermarks, or labeled vector overlays).
		if isRegionCoveredByDigitalText(x0, y0, x1, y1, digitalBoxes) {
			continue
		}

		// Decode image upright and verify exact pixel dimensions & non-solid content.
		decoded, ok := decodeDigitalRasterUpright(im, rot)
		if !ok || decoded == nil {
			continue
		}
		db := decoded.Bounds()
		if db.Dx() < minDigitalRasterW || db.Dy() < minDigitalRasterH {
			continue
		}
		if !isNonSolidRasterImage(decoded) {
			continue
		}

		// Compute ImportPage's normalized unscaled MediaBox top-left placement
		// so invisible overlay words align without double UserUnit scaling or
		// CropBox-vs-MediaBox offset drift.
		mbX0, mbY0, mbX1, mbY1 := dispX0, dispY0, dispX1, dispY1
		if mbW > 0 && mbH > 0 {
			mbX0, mbY0, mbX1, mbY1 = transformTopLeftRectCW(im.X, im.Y, im.X+im.W, im.Y+im.H, rot, mbW, mbH)
		}

		regions = append(regions, digitalEmbeddedRaster{
			ref:      im,
			img:      decoded,
			x0:       x0,
			y0:       y0,
			x1:       x1,
			y1:       y1,
			dispX0:   dispX0,
			dispY0:   dispY0,
			dispX1:   dispX1,
			dispY1:   dispY1,
			mbX0:     mbX0,
			mbY0:     mbY0,
			mbX1:     mbX1,
			mbY1:     mbY1,
			areaFrac: areaFrac,
		})
	}

	sort.SliceStable(regions, func(i, j int) bool {
		if math.Abs(regions[i].y0-regions[j].y0) > 4.0 {
			return regions[i].y0 < regions[j].y0
		}
		return regions[i].x0 < regions[j].x0
	})
	if len(regions) > maxDigitalRasterRegions {
		regions = regions[:maxDigitalRasterRegions]
	}
	return regions
}

// ocrDigitalPageEmbeddedImagesContext locates significant embedded raster
// images on a PageDigital page, runs OCR on each crop (upscaling low-DPI crops
// cleanly), filters out any word overlapping existing digital text, and maps
// recognized words into top-left PDF page-point space.
//
// Returns the page-space OCRLayoutWord slice and the number of embedded raster
// images that yielded recognized words.
func ocrDigitalPageEmbeddedImagesContext(
	ctx context.Context,
	r *Reader,
	page int,
	info pageClassInfo,
	engine OCREngine,
	minConf float64,
) ([]OCRLayoutWord, int) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || engine == nil || r == nil || info.kind != PageDigital {
		return nil, 0
	}

	regions := detectDigitalPageRasterRegions(r, page, info)
	if len(regions) == 0 {
		return nil, 0
	}

	effMinConf := minConf
	if effMinConf == 0 {
		effMinConf = 0.25
	} else if effMinConf < 0 {
		effMinConf = 0
	}

	vis := info.boxes.EffectiveCropBox()
	uu := info.boxes.UserUnit
	if uu <= 0 {
		uu = 1.0
	}
	rot := ((info.rotate % 360) + 360) % 360
	unrotW := vis.Width() * uu
	unrotH := vis.Height() * uu
	if unrotW <= 0 || unrotH <= 0 {
		unrotW, unrotH = info.pageW, info.pageH
	}
	digitalBoxes := transformDigitalBoxesCW(collectVisibleDigitalBoxes(r, page), rot, unrotW, unrotH)
	var allWords []OCRLayoutWord
	imagesWithText := 0

	for regIdx, reg := range regions {
		if ctx.Err() != nil {
			break
		}
		crop, _ := capScanDimensions(reg.img, defaultMaxScanSide)
		cb := crop.Bounds()
		cropW, cropH := cb.Dx(), cb.Dy()
		if cropW <= 0 || cropH <= 0 {
			continue
		}

		dispW := reg.dispX1 - reg.dispX0
		dispH := reg.dispY1 - reg.dispY0
		if dispW <= 0 || dispH <= 0 {
			dispW = reg.x1 - reg.x0
			dispH = reg.y1 - reg.y0
		}
		if dispW <= 0 || dispH <= 0 {
			continue
		}
		mbRegW := reg.mbX1 - reg.mbX0
		mbRegH := reg.mbY1 - reg.mbY0
		if mbRegW <= 0 || mbRegH <= 0 {
			mbRegW, mbRegH = dispW, dispH
		}

		// Upscale low-DPI embedded crops (e.g. 72-150 DPI screenshots) for cleaner OCR.
		ocrIn := crop
		ocrScale := 1.0
		effDPI := float64(cropW) / (dispW / 72.0)
		if effDPI > 0 && effDPI < 190 {
			ocrScale = math.Min(2.5, 240.0/effDPI)
			if ocrScale > 1.15 && float64(max(cropW, cropH))*ocrScale <= float64(defaultMaxScanSide) {
				ocrIn = upscaleForOCR(crop, ocrScale)
			} else {
				ocrScale = 1.0
			}
		}
		ocrW := float64(ocrIn.Bounds().Dx())
		ocrH := float64(ocrIn.Bounds().Dy())
		if ocrW <= 0 || ocrH <= 0 {
			continue
		}

		layout, err := recognizeLayoutContext(ctx, engine, ocrIn)
		if err != nil || len(layout.Words) == 0 {
			continue
		}

		regCount := 0
		for _, w := range layout.Words {
			txt := cleanOCRText(w.Text)
			if txt == "" || w.Confidence < effMinConf || w.W <= 0 || w.H <= 0 {
				continue
			}
			// Compare against rotated displayed digitalBoxes in displayed page space.
			wx0 := reg.dispX0 + (float64(w.X)/ocrW)*dispW
			wy0 := reg.dispY0 + (float64(w.Y)/ocrH)*dispH
			ww := (float64(w.W) / ocrW) * dispW
			wh := (float64(w.H) / ocrH) * dispH
			wx1 := wx0 + ww
			wy1 := wy0 + wh

			if overlapsDigitalBox(wx0, wy0, wx1, wy1, digitalBoxes) {
				continue
			}

			// Emit coordinates in ImportPage's normalized unscaled MediaBox space.
			mwx0 := reg.mbX0 + (float64(w.X)/ocrW)*mbRegW
			mwy0 := reg.mbY0 + (float64(w.Y)/ocrH)*mbRegH
			mww := (float64(w.W) / ocrW) * mbRegW
			mwh := (float64(w.H) / ocrH) * mbRegH

			mapped := w
			mapped.Text = txt
			mapped.X = int(math.Round(mwx0))
			mapped.Y = int(math.Round(mwy0))
			mapped.W = max(1, int(math.Round(mww)))
			mapped.H = max(1, int(math.Round(mwh)))
			mapped.Block = regIdx + 1
			if mapped.PointSize <= 0 {
				pt := math.Round(mwh*2) / 2
				if pt < 4 {
					pt = 4
				} else if pt > 144 {
					pt = 144
				}
				mapped.PointSize = pt
			}
			allWords = append(allWords, mapped)
			regCount++
		}
		if regCount > 0 {
			imagesWithText++
		}
	}
	return allWords, imagesWithText
}

func transformTopLeftRectCW(x0, y0, x1, y1 float64, rot int, srcW, srcH float64) (rx0, ry0, rx1, ry1 float64) {
	switch rot {
	case 90:
		return srcH - y1, x0, srcH - y0, x1
	case 180:
		return srcW - x1, srcH - y1, srcW - x0, srcH - y0
	case 270:
		return y0, srcW - x1, y1, srcW - x0
	default:
		return x0, y0, x1, y1
	}
}

func decodeDigitalRasterUpright(im ImageRef, pageRotate int) (out *image.NRGBA, ok bool) {
	if img, okNative := tryNativeScanDecode(im, pageRotate); okNative && img != nil {
		return img, true
	}
	defer func() {
		if recover() != nil {
			out, ok = nil, false
		}
	}()
	decoded, err := im.Decode()
	if err != nil || decoded == nil {
		return nil, false
	}
	nrgba := toNRGBA(decoded)
	if nrgba.Bounds().Dx() <= 0 || nrgba.Bounds().Dy() <= 0 {
		return nil, false
	}
	rot := ((pageRotate % 360) + 360) % 360
	if rot != 0 {
		nrgba = rotate90(nrgba, rot)
	}
	return nrgba, true
}

func isRegionCoveredByDigitalText(x0, y0, x1, y1 float64, boxes []hybridDigitalBox) bool {
	if len(boxes) == 0 {
		return false
	}
	regArea := (x1 - x0) * (y1 - y0)
	if regArea <= 0 {
		return true
	}
	var hits []rect
	insideCenters := 0
	for _, b := range boxes {
		ix0 := math.Max(x0, b.X0)
		iy0 := math.Max(y0, b.Y0)
		ix1 := math.Min(x1, b.X1)
		iy1 := math.Min(y1, b.Y1)
		if ix1 > ix0 && iy1 > iy0 {
			hits = append(hits, rect{x0: ix0, y0: iy0, x1: ix1, y1: iy1})
			cx := 0.5 * (b.X0 + b.X1)
			cy := 0.5 * (b.Y0 + b.Y1)
			if cx >= x0 && cx <= x1 && cy >= y0 && cy <= y1 {
				insideCenters++
			}
		}
	}
	if len(hits) == 0 {
		return false
	}
	covFrac := rectUnionArea(hits) / regArea
	if covFrac >= 0.18 {
		return true
	}
	if insideCenters >= 4 && covFrac >= 0.08 {
		return true
	}
	return false
}

func overlapsDigitalBox(wx0, wy0, wx1, wy1 float64, boxes []hybridDigitalBox) bool {
	if len(boxes) == 0 {
		return false
	}
	wArea := (wx1 - wx0) * (wy1 - wy0)
	if wArea <= 0 {
		return false
	}
	cx := 0.5 * (wx0 + wx1)
	cy := 0.5 * (wy0 + wy1)
	for _, b := range boxes {
		if cx >= b.X0-1.5 && cx <= b.X1+1.5 && cy >= b.Y0-1.5 && cy <= b.Y1+1.5 {
			return true
		}
		ix0 := math.Max(wx0, b.X0)
		iy0 := math.Max(wy0, b.Y0)
		ix1 := math.Min(wx1, b.X1)
		iy1 := math.Min(wy1, b.Y1)
		if ix1 > ix0 && iy1 > iy0 && (ix1-ix0)*(iy1-iy0)/wArea >= 0.30 {
			return true
		}
	}
	return false
}

// isNonSolidRasterImage reports whether img contains real visual structure
// (rejecting blank white rectangles, flat solid banners, and low-contrast noise).
func isNonSolidRasterImage(img *image.NRGBA) bool {
	if img == nil {
		return false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 2 || h <= 2 {
		return false
	}
	stepX := max(1, w/160)
	stepY := max(1, h/160)
	minXOff := (b.Min.X - img.Rect.Min.X) * 4

	var sum, sumSq float64
	count := 0
	edges := 0
	minL, maxL := 255, 0

	for y := 0; y < h; y += stepY {
		sRow := (b.Min.Y+y-img.Rect.Min.Y)*img.Stride + minXOff
		prevL := -1
		for x := 0; x < w; x += stepX {
			o := sRow + x*4
			l := int(rgbLuminance(img.Pix[o], img.Pix[o+1], img.Pix[o+2]))
			if l < minL {
				minL = l
			}
			if l > maxL {
				maxL = l
			}
			sum += float64(l)
			sumSq += float64(l * l)
			count++
			if prevL >= 0 && absInt(l-prevL) >= 24 {
				edges++
			}
			prevL = l
		}
	}
	if count < 16 || maxL-minL < 25 {
		return false
	}
	mean := sum / float64(count)
	variance := sumSq/float64(count) - mean*mean
	if variance < 64.0 { // stdDev < 8.0
		return false
	}
	return edges >= max(4, count/500)
}
