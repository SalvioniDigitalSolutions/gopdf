package gopdf

import (
	"image"
	"math"
)

// Edge- and structure-preserving local ink inpainting.
//
// Only pixels belonging to recognized text ink (plus their 1px anti-aliasing
// fringe) are replaced. Logos, photographs, shaded banners, colored table
// cells, borders, gridlines, stamps, and handwritten signatures are left
// untouched pixel for pixel.

// isWordBgNearUniform quickly checks whether perimeter pixels around a word
// box are near-uniform around bg (used when analyzedWord.bgChecked is false).
func isWordBgNearUniform(src *image.NRGBA, x0, y0, x1, y1 int, bg [3]uint8, sl *structuralLines) bool {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	total, close := 0, 0
	check := func(x, y int) {
		if x < 0 || y < 0 || x >= w || y >= h || sl.isProtected(x, y) {
			return
		}
		o := y*src.Stride + x*4
		dSq := colorDistSq(src.Pix[o], src.Pix[o+1], src.Pix[o+2], bg[0], bg[1], bg[2])
		// Skip obvious neighboring ink pixels (> 60 RGB away) when checking bg uniformity.
		if dSq > 60*60 {
			return
		}
		total++
		if dSq <= 14*14 {
			close++
		}
	}
	stepX := max(1, (x1-x0+1)/12)
	for x := x0; x <= x1; x += stepX {
		check(x, y0-1)
		check(x, y1+1)
	}
	stepY := max(1, (y1-y0+1)/6)
	for y := y0; y <= y1; y += stepY {
		check(x0-1, y)
		check(x1+1, y)
	}
	if total < 4 {
		return true
	}
	return close*100 >= total*85
}

type inpaintAccum struct {
	r, g, b, w float32
}

func addInpaintPair(acc *inpaintAccum, d1 int, c1 [3]float32, d2 int, c2 [3]float32) {
	switch {
	case d1 > 0 && d2 > 0:
		// Linear interpolation along this axis; downweight if the
		// two endpoints cross a sharp color boundary.
		t := float32(d1) / float32(d1+d2)
		om := 1 - t
		ir := c1[0]*om + c2[0]*t
		ig := c1[1]*om + c2[1]*t
		ib := c1[2]*om + c2[2]*t
		dr := c1[0] - c2[0]
		if dr < 0 {
			dr = -dr
		}
		dg := c1[1] - c2[1]
		if dg < 0 {
			dg = -dg
		}
		db := c1[2] - c2[2]
		if db < 0 {
			db = -db
		}
		dMin := d1
		if d2 < dMin {
			dMin = d2
		}
		wt := float32(1.0) / (float32(dMin) * (1.0 + (dr+dg+db)/24.0))
		acc.r += ir * wt
		acc.g += ig * wt
		acc.b += ib * wt
		acc.w += wt
	case d1 > 0:
		wt := float32(0.5) / float32(d1)
		acc.r += c1[0] * wt
		acc.g += c1[1] * wt
		acc.b += c1[2] * wt
		acc.w += wt
	case d2 > 0:
		wt := float32(0.5) / float32(d2)
		acc.r += c2[0] * wt
		acc.g += c2[1] * wt
		acc.b += c2[2] * wt
		acc.w += wt
	}
}

// inpaintRecognizedText removes ONLY the ink pixels of the recognized words
// from src, seamlessly reconstructing the underlying background (solid paper,
// off-white texture, colored banners, shaded table cells, or gradients) while
// preserving structural rules/borders untouched.
func inpaintRecognizedText(src *image.NRGBA, words []analyzedWord, sl *structuralLines) *image.NRGBA {
	dst := cloneNRGBA(src)
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	if w <= 0 || h <= 0 || len(words) == 0 {
		return dst
	}

	// Single compact per-pixel map: 0 = untouched background, wi+1 = masked by
	// word wi (capped at 65535 for fallback color lookup). Eliminates separate
	// bool + int32 allocations and full-page initialization loops.
	owner := make([]uint16, w*h)
	var slMask []bool
	if sl != nil && sl.w == w && sl.h == h && len(sl.mask) == w*h {
		slMask = sl.mask
	}

	minX, minY := w, h
	maxX, maxY := -1, -1
	maxWordStrokePx := 0
	srcPix := src.Pix
	srcStride := src.Stride

	// Reusable per-word dilation scratch buffer:
	// bit 1 = core ink, bit 2 = within 1px of core ink.
	var dilBuf []uint8

	// 1. Mark foreground ink + anti-aliased fringe (+ subtle JPEG mosquito-noise
	// halo on near-uniform local backgrounds) inside each word's padded box.
	const haloSq = 7 * 7
	for wi, aw := range words {
		baseX0, baseY0 := aw.raw.X, aw.raw.Y
		baseX1, baseY1 := aw.raw.X+aw.raw.W-1, aw.raw.Y+aw.raw.H-1
		if aw.inkX1 >= aw.inkX0 && aw.inkY1 >= aw.inkY0 && (aw.inkX1 > 0 || aw.inkY1 > 0) {
			if aw.inkX0 < baseX0 {
				baseX0 = aw.inkX0
			}
			if aw.inkY0 < baseY0 {
				baseY0 = aw.inkY0
			}
			if aw.inkX1 > baseX1 {
				baseX1 = aw.inkX1
			}
			if aw.inkY1 > baseY1 {
				baseY1 = aw.inkY1
			}
		}
		bh := max(aw.raw.H, baseY1-baseY0+1)
		if bh < 1 {
			bh = 1
		}

		strokePx := aw.strokePx
		if strokePx <= 0 {
			strokePx = float64(bh) * 0.25
		}
		if sInt := int(math.Ceil(strokePx)); sInt > maxWordStrokePx {
			maxWordStrokePx = sInt
		}

		uniform := aw.bgUniform
		if !aw.bgChecked {
			uniform = isWordBgNearUniform(src, max(0, baseX0), max(0, baseY0), min(w-1, baseX1), min(h-1, baseY1), aw.bg, sl)
		}

		var pad int
		if uniform {
			pad = max(2, min(4, bh/8))
		} else {
			pad = max(1, min(3, bh/10))
		}
		corePad := max(1, min(2, bh/12))
		if corePad > pad {
			corePad = pad
		}

		x0 := max(0, baseX0-pad)
		y0 := max(0, baseY0-pad)
		x1 := min(w-1, baseX1+pad)
		y1 := min(h-1, baseY1+pad)
		if x1 < x0 || y1 < y0 {
			continue
		}
		coreX0 := max(x0, baseX0-corePad)
		coreY0 := max(y0, baseY0-corePad)
		coreX1 := min(x1, baseX1+corePad)
		coreY1 := min(y1, baseY1+corePad)

		fringeSq := int(math.Round(aw.fringeDist * aw.fringeDist))
		if fringeSq < 15*15 {
			fringeSq = 15 * 15
		}

		lw, lh := x1-x0+1, y1-y0+1
		need := lw * lh
		if cap(dilBuf) < need {
			dilBuf = make([]uint8, need)
		} else {
			dilBuf = dilBuf[:need]
			clear(dilBuf)
		}

		// Preserve translucent pastel colored stamps/watermarks sitting directly
		// behind dark neutral text on light paper: erase only the dark text
		// strokes so BFS inpainting fills crossings with exact stamp pixels.
		preservePastelStamp := aw.bgChecked &&
			rgbLuminance(aw.bg[0], aw.bg[1], aw.bg[2]) > 190 &&
			rgbLuminance(aw.fg.R, aw.fg.G, aw.fg.B) < 105 &&
			pixelChroma(aw.fg.R, aw.fg.G, aw.fg.B) < 30

		// Pass 1a: mark core ink (bit 1) and scatter 1px 8-connected dilation (bit 2).
		for y := coreY0; y <= coreY1; y++ {
			rowBg := aw.bgAtRow(y)
			br, bg, bb := int(rowBg[0]), int(rowBg[1]), int(rowBg[2])
			ly := y - y0
			sRow := y * srcStride
			mRow := y * w
			for x := coreX0; x <= coreX1; x++ {
				if slMask != nil && slMask[mRow+x] {
					continue
				}
				o := sRow + x*4
				pr, pg, pb := srcPix[o], srcPix[o+1], srcPix[o+2]
				if preservePastelStamp && isPastelWatermarkPixel(pr, pg, pb) {
					continue
				}
				dr := int(pr) - br
				dg := int(pg) - bg
				db := int(pb) - bb
				if dr*dr+dg*dg+db*db >= fringeSq {
					lx := x - x0
					dilBuf[ly*lw+lx] |= 1
					ny0 := max(0, ly-1)
					ny1 := min(lh-1, ly+1)
					nx0 := max(0, lx-1)
					nx1 := min(lw-1, lx+1)
					for ny := ny0; ny <= ny1; ny++ {
						nRow := ny * lw
						for nx := nx0; nx <= nx1; nx++ {
							dilBuf[nRow+nx] |= 2
						}
					}
				}
			}
		}

		ownerTag := uint16(min(wi+1, 65535))
		ubr, ubg, ubb := int(aw.bg[0]), int(aw.bg[1]), int(aw.bg[2])

		// Pass 1b: commit core + 1px AA fringe, and on near-uniform backgrounds
		// also clean faint JPEG mosquito-noise ringing within 2px of core ink
		// (any pixel with an 8-neighbor in dilBuf != 0 is within Chebyshev dist 2 of core!).
		for y := y0; y <= y1; y++ {
			ly := y - y0
			lRow := ly * lw
			mRow := y * w
			sRow := y * srcStride
			for x := x0; x <= x1; x++ {
				idx := mRow + x
				if slMask != nil && slMask[idx] {
					continue
				}
				o := sRow + x*4
				if preservePastelStamp && isPastelWatermarkPixel(srcPix[o], srcPix[o+1], srcPix[o+2]) {
					continue
				}
				lx := x - x0
				hit := dilBuf[lRow+lx] != 0
				if !hit && uniform {
					dr := int(srcPix[o]) - ubr
					dg := int(srcPix[o+1]) - ubg
					db := int(srcPix[o+2]) - ubb
					if dr*dr+dg*dg+db*db >= haloSq {
						ny0 := max(0, ly-1)
						ny1 := min(lh-1, ly+1)
						nx0 := max(0, lx-1)
						nx1 := min(lw-1, lx+1)
						for ny := ny0; ny <= ny1 && !hit; ny++ {
							nRow := ny * lw
							for nx := nx0; nx <= nx1; nx++ {
								if dilBuf[nRow+nx] != 0 {
									hit = true
									break
								}
							}
						}
					}
				}
				if hit {
					owner[idx] = ownerTag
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
	}

	if maxX < minX || maxY < minY {
		return dst
	}

	// Collect coordinates of masked pixels in exact row-major (y, x) order so
	// interpolation and smoothing touch ONLY masked pixels (strictly O(masked)).
	type coord struct{ x, y int32 }
	masked := make([]coord, 0, len(words)*128)
	for y := minY; y <= maxY; y++ {
		row := y * w
		for x := minX; x <= maxX; x++ {
			if owner[row+x] != 0 {
				masked = append(masked, coord{int32(x), int32(y)})
			}
		}
	}
	m := len(masked)
	if m == 0 {
		return dst
	}

	// 2. Adaptive search radius scaled to largest glyph stroke width so giant
	// 72pt ultra-bold headlines inpaint edge-to-edge with zero hollow cores.
	maxR := max(32, maxWordStrokePx*2)
	if maxR > 120 {
		maxR = 120
	}

	// Edge-aware 4-direction scanline interpolation computed in strictly
	// O(masked) time and 100% cache-friendly row-major order (independent of
	// maxR) using tiny L1-resident per-column anchor caches.
	spanW := maxX - minX + 1
	upDist := make([]uint8, m)
	colUpY := make([]int32, spanW)
	for i := range colUpY {
		colUpY[i] = -1
	}

	// 2a. Top-down row-major sweep: record distance to nearest clean background
	// pixel above every masked pixel using the L1-cached colUpY array.
	for i, c := range masked {
		x, y := int(c.x), int(c.y)
		cx := x - minX
		var upY int32 = -1
		if y > 0 {
			above := (y-1)*w + x
			if owner[above] != 0 {
				upY = colUpY[cx]
			} else if slMask == nil || !slMask[above] {
				upY = int32(y - 1)
				colUpY[cx] = upY
			} else {
				for uy := y - 2; uy >= 0 && y-uy <= maxR; uy-- {
					idx := uy*w + x
					if owner[idx] == 0 && !slMask[idx] {
						upY = int32(uy)
						break
					}
				}
				colUpY[cx] = upY
			}
		} else {
			colUpY[cx] = -1
		}
		if upY >= 0 {
			if d := y - int(upY); d > 0 && d <= maxR {
				upDist[i] = uint8(d)
			}
		}
	}

	// 2b. Bottom-up row-major sweep: compute down-anchor (via L1-cached colDnY)
	// and horizontal run anchors once per contiguous horizontal run, combine all
	// 4 directions in registers, and materialize directly into dstPix.
	colDnY := make([]int32, spanW)
	for i := range colDnY {
		colDnY[i] = -1
	}
	dstPix := dst.Pix
	dstStride := dst.Stride

	for runEnd := m - 1; runEnd >= 0; {
		y := int(masked[runEnd].y)
		x1 := int(masked[runEnd].x)
		runStart := runEnd
		for runStart > 0 && int(masked[runStart-1].y) == y && int(masked[runStart-1].x) == int(masked[runStart].x)-1 {
			runStart--
		}
		x0 := int(masked[runStart].x)
		rowBase := y * w

		leftX := -1
		for lx := x0 - 1; lx >= 0 && x0-lx <= maxR; lx-- {
			idx := rowBase + lx
			if owner[idx] == 0 && (slMask == nil || !slMask[idx]) {
				leftX = lx
				break
			}
		}
		rightX := -1
		for rx := x1 + 1; rx < w && rx-x1 <= maxR; rx++ {
			idx := rowBase + rx
			if owner[idx] == 0 && (slMask == nil || !slMask[idx]) {
				rightX = rx
				break
			}
		}

		var cl, cr [3]float32
		sRow := y * srcStride
		dRow := y * dstStride
		if leftX >= 0 {
			o := sRow + leftX*4
			cl = [3]float32{float32(srcPix[o]), float32(srcPix[o+1]), float32(srcPix[o+2])}
		}
		if rightX >= 0 {
			o := sRow + rightX*4
			cr = [3]float32{float32(srcPix[o]), float32(srcPix[o+1]), float32(srcPix[o+2])}
		}

		for k := runEnd; k >= runStart; k-- {
			x := int(masked[k].x)
			cx := x - minX

			var dnY int32 = -1
			if y+1 < h {
				below := (y+1)*w + x
				if owner[below] != 0 {
					dnY = colDnY[cx]
				} else if slMask == nil || !slMask[below] {
					dnY = int32(y + 1)
					colDnY[cx] = dnY
				} else {
					for dy := y + 2; dy < h && dy-y <= maxR; dy++ {
						idx := dy*w + x
						if owner[idx] == 0 && !slMask[idx] {
							dnY = int32(dy)
							break
						}
					}
					colDnY[cx] = dnY
				}
			} else {
				colDnY[cx] = -1
			}

			dl, dr := 0, 0
			if leftX >= 0 && x-leftX <= maxR {
				dl = x - leftX
			}
			if rightX >= 0 && rightX-x <= maxR {
				dr = rightX - x
			}

			du := int(upDist[k])
			dd := 0
			if dnY >= 0 {
				if d := int(dnY) - y; d > 0 && d <= maxR {
					dd = d
				}
			}

			do := dRow + x*4
			if dl > 0 && dr > 0 && cl == cr && (du == 0 || (srcPix[(y-du)*srcStride+x*4] == uint8(cl[0]) && srcPix[(y-du)*srcStride+x*4+1] == uint8(cl[1]) && srcPix[(y-du)*srcStride+x*4+2] == uint8(cl[2]))) &&
				(dd == 0 || (srcPix[(y+dd)*srcStride+x*4] == uint8(cl[0]) && srcPix[(y+dd)*srcStride+x*4+1] == uint8(cl[1]) && srcPix[(y+dd)*srcStride+x*4+2] == uint8(cl[2]))) {
				// Fast exact path when all available scanline anchors share the
				// same RGB (typical for uniform white/tinted paper & solid banners).
				dstPix[do] = uint8(cl[0])
				dstPix[do+1] = uint8(cl[1])
				dstPix[do+2] = uint8(cl[2])
				dstPix[do+3] = 255
				continue
			}

			var acc inpaintAccum
			addInpaintPair(&acc, dl, cl, dr, cr)
			if du > 0 || dd > 0 {
				var cu, cd [3]float32
				if du > 0 {
					o := (y-du)*srcStride + x*4
					cu = [3]float32{float32(srcPix[o]), float32(srcPix[o+1]), float32(srcPix[o+2])}
				}
				if dd > 0 {
					o := (y+dd)*srcStride + x*4
					cd = [3]float32{float32(srcPix[o]), float32(srcPix[o+1]), float32(srcPix[o+2])}
				}
				addInpaintPair(&acc, du, cu, dd, cd)
			}

			if acc.w > 0 {
				invW := 1.0 / acc.w
				rv := int(acc.r*invW + 0.5)
				if rv < 0 {
					rv = 0
				} else if rv > 255 {
					rv = 255
				}
				gv := int(acc.g*invW + 0.5)
				if gv < 0 {
					gv = 0
				} else if gv > 255 {
					gv = 255
				}
				bv := int(acc.b*invW + 0.5)
				if bv < 0 {
					bv = 0
				} else if bv > 255 {
					bv = 255
				}
				dstPix[do] = uint8(rv)
				dstPix[do+1] = uint8(gv)
				dstPix[do+2] = uint8(bv)
				dstPix[do+3] = 255
			} else if ow := int(owner[rowBase+x]) - 1; ow >= 0 && ow < len(words) {
				bg := words[ow].bgAtRow(y)
				dstPix[do] = bg[0]
				dstPix[do+1] = bg[1]
				dstPix[do+2] = bg[2]
				dstPix[do+3] = 255
			}
		}

		runEnd = runStart - 1
	}

	// Precomputed exact 20-bit fixed-point reciprocals for 3x3 stencil weights 1..26.
	var invWt [27]int
	for wt := 1; wt < len(invWt); wt++ {
		invWt[wt] = ((1 << 20) + wt - 1) / wt
	}

	// 3. Two fast masked-only smoothing passes (3x3 neighborhood excluding
	// structural borders) to eliminate any scanline seams cleanly.
	tmp := make([][3]uint8, m)
	for pass := 0; pass < 2; pass++ {
		if slMask == nil {
			for i, c := range masked {
				cx, cy := int(c.x), int(c.y)
				if cx > 0 && cx < w-1 && cy > 0 && cy < h-1 {
					// Fully unrolled 3x3 interior stencil with BCE hints and
					// division-free fixed-point normalization.
					r0, r1, r2 := (cy-1)*dstStride+(cx-1)*4, cy*dstStride+(cx-1)*4, (cy+1)*dstStride+(cx-1)*4
					m0, m1, m2 := (cy-1)*w+(cx-1), cy*w+(cx-1), (cy+1)*w+(cx-1)
					_ = dstPix[r2+10]
					_ = owner[m2+2]

					// Fast skip if all 9 RGBs in the 3x3 window are already identical.
					cr0, cg0, cb0 := dstPix[r1+4], dstPix[r1+5], dstPix[r1+6]
					if dstPix[r0] == cr0 && dstPix[r0+1] == cg0 && dstPix[r0+2] == cb0 &&
						dstPix[r0+4] == cr0 && dstPix[r0+5] == cg0 && dstPix[r0+6] == cb0 &&
						dstPix[r0+8] == cr0 && dstPix[r0+9] == cg0 && dstPix[r0+10] == cb0 &&
						dstPix[r1] == cr0 && dstPix[r1+1] == cg0 && dstPix[r1+2] == cb0 &&
						dstPix[r1+8] == cr0 && dstPix[r1+9] == cg0 && dstPix[r1+10] == cb0 &&
						dstPix[r2] == cr0 && dstPix[r2+1] == cg0 && dstPix[r2+2] == cb0 &&
						dstPix[r2+4] == cr0 && dstPix[r2+5] == cg0 && dstPix[r2+6] == cb0 &&
						dstPix[r2+8] == cr0 && dstPix[r2+9] == cg0 && dstPix[r2+10] == cb0 {
						tmp[i] = [3]uint8{cr0, cg0, cb0}
						continue
					}

					k00 := 1
					if owner[m0] == 0 {
						k00 = 3
					}
					k01 := 1
					if owner[m0+1] == 0 {
						k01 = 3
					}
					k02 := 1
					if owner[m0+2] == 0 {
						k02 = 3
					}
					k10 := 1
					if owner[m1] == 0 {
						k10 = 3
					}
					k12 := 1
					if owner[m1+2] == 0 {
						k12 = 3
					}
					k20 := 1
					if owner[m2] == 0 {
						k20 = 3
					}
					k21 := 1
					if owner[m2+1] == 0 {
						k21 = 3
					}
					k22 := 1
					if owner[m2+2] == 0 {
						k22 = 3
					}

					wt := k00 + k01 + k02 + k10 + 2 + k12 + k20 + k21 + k22
					sr := int(dstPix[r0])*k00 + int(dstPix[r0+4])*k01 + int(dstPix[r0+8])*k02 +
						int(dstPix[r1])*k10 + int(cr0)*2 + int(dstPix[r1+8])*k12 +
						int(dstPix[r2])*k20 + int(dstPix[r2+4])*k21 + int(dstPix[r2+8])*k22
					sg := int(dstPix[r0+1])*k00 + int(dstPix[r0+5])*k01 + int(dstPix[r0+9])*k02 +
						int(dstPix[r1+1])*k10 + int(cg0)*2 + int(dstPix[r1+9])*k12 +
						int(dstPix[r2+1])*k20 + int(dstPix[r2+5])*k21 + int(dstPix[r2+9])*k22
					sb := int(dstPix[r0+2])*k00 + int(dstPix[r0+6])*k01 + int(dstPix[r0+10])*k02 +
						int(dstPix[r1+2])*k10 + int(cb0)*2 + int(dstPix[r1+10])*k12 +
						int(dstPix[r2+2])*k20 + int(dstPix[r2+6])*k21 + int(dstPix[r2+10])*k22
					half := wt >> 1
					q := invWt[wt]
					tmp[i] = [3]uint8{
						uint8(((sr + half) * q) >> 20),
						uint8(((sg + half) * q) >> 20),
						uint8(((sb + half) * q) >> 20),
					}
					continue
				}
				var sr, sg, sb, wt int
				for dy := -1; dy <= 1; dy++ {
					ny := cy + dy
					if ny < 0 || ny >= h {
						continue
					}
					oRow := ny * dstStride
					mRow := ny * w
					for dx := -1; dx <= 1; dx++ {
						nx := cx + dx
						if nx < 0 || nx >= w {
							continue
						}
						k := 1
						if dx == 0 && dy == 0 {
							k = 2
						} else if owner[mRow+nx] == 0 {
							k = 3
						}
						o := oRow + nx*4
						sr += int(dstPix[o]) * k
						sg += int(dstPix[o+1]) * k
						sb += int(dstPix[o+2]) * k
						wt += k
					}
				}
				if wt > 0 {
					tmp[i] = [3]uint8{
						uint8((sr + wt/2) / wt),
						uint8((sg + wt/2) / wt),
						uint8((sb + wt/2) / wt),
					}
				}
			}
		} else {
			for i, c := range masked {
				cx, cy := int(c.x), int(c.y)
				var sr, sg, sb, wt int
				for dy := -1; dy <= 1; dy++ {
					ny := cy + dy
					if ny < 0 || ny >= h {
						continue
					}
					oRow := ny * dstStride
					mRow := ny * w
					for dx := -1; dx <= 1; dx++ {
						nx := cx + dx
						if nx < 0 || nx >= w || slMask[mRow+nx] {
							continue
						}
						k := 1
						if dx == 0 && dy == 0 {
							k = 2
						} else if owner[mRow+nx] == 0 {
							k = 3
						}
						o := oRow + nx*4
						sr += int(dstPix[o]) * k
						sg += int(dstPix[o+1]) * k
						sb += int(dstPix[o+2]) * k
						wt += k
					}
				}
				if wt > 0 {
					tmp[i] = [3]uint8{
						uint8((sr + wt/2) / wt),
						uint8((sg + wt/2) / wt),
						uint8((sb + wt/2) / wt),
					}
				}
			}
		}
		changed := false
		for i, c := range masked {
			o := int(c.y)*dstStride + int(c.x)*4
			t := tmp[i]
			if dstPix[o] != t[0] || dstPix[o+1] != t[1] || dstPix[o+2] != t[2] {
				dstPix[o] = t[0]
				dstPix[o+1] = t[1]
				dstPix[o+2] = t[2]
				changed = true
			}
			dstPix[o+3] = 255
		}
		if !changed {
			break
		}
	}

	return dst
}

// cleanDetectedCheckboxInteriors removes the scanned checkmark/X/dot from the
// interior of detected checkbox/radio widgets while leaving the crisp outer
// frame border untouched, so interactive AcroForm appearances render cleanly
// without double-drawing over the scanned mark and empty properly when toggled
// off in a PDF viewer.
func cleanDetectedCheckboxInteriors(img *image.NRGBA, fields []detectedFormField, pageW, pageH float64) {
	if img == nil || len(fields) == 0 || pageW <= 0 || pageH <= 0 {
		return
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return
	}
	sx := float64(w) / pageW
	sy := float64(h) / pageH

	lumAt := func(x, y int) uint8 {
		o := y*img.Stride + x*4
		return rgbLuminance(img.Pix[o], img.Pix[o+1], img.Pix[o+2])
	}

	for _, ff := range fields {
		if (ff.kind != "checkbox" && ff.kind != "radio") || !ff.selected {
			continue
		}
		x0 := max(0, int(math.Floor(ff.x*sx)))
		y0 := max(0, int(math.Floor(ff.y*sy)))
		x1 := min(w-1, int(math.Ceil((ff.x+ff.w)*sx)))
		y1 := min(h-1, int(math.Ceil((ff.y+ff.h)*sy)))
		bw, bh := x1-x0+1, y1-y0+1
		if bw < 8 || bh < 8 {
			continue
		}

		// Scan inward from each edge at the midpoint until we cross the box's
		// dark outline stroke and enter its interior, preserving the crisp
		// outer border frame even if ff's bounding box is slightly padded.
		maxInsetX := max(3, bw/3)
		maxInsetY := max(3, bh/3)
		xm, ym := (x0+x1)/2, (y0+y1)/2

		ix0 := x0 + max(2, bw/7)
		sawBorder := false
		for dx := 0; dx < maxInsetX; dx++ {
			if lumAt(x0+dx, ym) < 175 {
				sawBorder = true
				ix0 = x0 + dx + 2
			} else if sawBorder {
				break
			}
		}
		ix1 := x1 - max(2, bw/7)
		sawBorder = false
		for dx := 0; dx < maxInsetX; dx++ {
			if lumAt(x1-dx, ym) < 175 {
				sawBorder = true
				ix1 = x1 - dx - 2
			} else if sawBorder {
				break
			}
		}
		iy0 := y0 + max(2, bh/7)
		sawBorder = false
		for dy := 0; dy < maxInsetY; dy++ {
			if lumAt(xm, y0+dy) < 175 {
				sawBorder = true
				iy0 = y0 + dy + 2
			} else if sawBorder {
				break
			}
		}
		iy1 := y1 - max(2, bh/7)
		sawBorder = false
		for dy := 0; dy < maxInsetY; dy++ {
			if lumAt(xm, y1-dy) < 175 {
				sawBorder = true
				iy1 = y1 - dy - 2
			} else if sawBorder {
				break
			}
		}
		if ix1 <= ix0 || iy1 <= iy0 {
			continue
		}

		// Sample the brightest interior background pixels (clean paper fill).
		var rs, gs, bs []uint8
		for y := iy0; y <= iy1; y++ {
			row := y * img.Stride
			for x := ix0; x <= ix1; x++ {
				o := row + x*4
				r, g, bl := img.Pix[o], img.Pix[o+1], img.Pix[o+2]
				if rgbLuminance(r, g, bl) >= 190 {
					rs = append(rs, r)
					gs = append(gs, g)
					bs = append(bs, bl)
				}
			}
		}
		fillR, fillG, fillB := uint8(255), uint8(255), uint8(255)
		if len(rs) >= 4 {
			fillR, fillG, fillB = medianU8(rs), medianU8(gs), medianU8(bs)
		}

		for y := iy0; y <= iy1; y++ {
			row := y * img.Stride
			for x := ix0; x <= ix1; x++ {
				o := row + x*4
				img.Pix[o] = fillR
				img.Pix[o+1] = fillG
				img.Pix[o+2] = fillB
				img.Pix[o+3] = 255
			}
		}
	}
}
