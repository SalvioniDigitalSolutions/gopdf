package gopdf

import (
	"image"
	"math"
	"sort"
)

// Rebuild mode helpers: extracts remaining non-text visual figures (logos,
// photos, colored banners, stamps, icons, signatures) from the text-free
// inpainted backdrop so ConvertRebuild can emit crisp vector rules + cropped
// figures + live vector text on a clean page.

type extractedFigure struct {
	img    *image.NRGBA
	imgRef *Image
	x, y   float64 // top-left in points
	w, h   float64 // size in points
}

func isNearWhite(bg [3]uint8) bool {
	return bg[0] >= 242 && bg[1] >= 242 && bg[2] >= 242
}

// extractNonTextFigures finds connected regions of remaining non-background,
// non-rule pixels in the text-free inpainted image and crops each figure
// cleanly—preserving both large solid colored header banners and small crisp
// icons/stamps/logos without chopping thin borders, while skipping sparse
// regions that are > 92% identical to the paper background.
func extractNonTextFigures(inpainted *image.NRGBA, bg [3]uint8, sl *structuralLines, pageW, pageH float64) []extractedFigure {
	if inpainted == nil {
		return nil
	}
	w, h := inpainted.Bounds().Dx(), inpainted.Bounds().Dy()
	if w < 16 || h < 16 {
		return nil
	}
	scaleX := pageW / float64(w)
	scaleY := pageH / float64(h)

	// Coarsen into a 4x4 block grid so logos/stamps with small internal gaps
	// merge cleanly into single cohesive figures while staying super fast.
	// Use a sensitive pastel threshold (20^2) for solid banners and also pick
	// up single high-contrast pixels (45^2) so 1px corners/borders of crisp
	// icons and stamps are never clipped.
	const (
		cell           = 4
		threshSq       = 20 * 20
		crispBorderSq  = 45 * 45
		maxBgIdentical = 0.92
	)

	isFigurePixel := func(x, y int) bool {
		if x < 0 || y < 0 || x >= w || y >= h || sl.isProtected(x, y) {
			return false
		}
		o := y*inpainted.Stride + x*4
		return colorDistSq(inpainted.Pix[o], inpainted.Pix[o+1], inpainted.Pix[o+2], bg[0], bg[1], bg[2]) >= threshSq
	}

	gw := (w + cell - 1) / cell
	gh := (h + cell - 1) / cell
	occ := make([]bool, gw*gh)

	for by := 0; by < gh; by++ {
		y0, y1 := by*cell, min(h, (by+1)*cell)
		for bx := 0; bx < gw; bx++ {
			x0, x1 := bx*cell, min(w, (bx+1)*cell)
			hits := 0
			crisp := false
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					if sl.isProtected(x, y) {
						continue
					}
					o := y*inpainted.Stride + x*4
					d2 := colorDistSq(inpainted.Pix[o], inpainted.Pix[o+1], inpainted.Pix[o+2], bg[0], bg[1], bg[2])
					if d2 >= threshSq {
						hits++
						if d2 >= crispBorderSq {
							crisp = true
						}
					}
				}
			}
			if hits >= 2 || (hits >= 1 && crisp) {
				occ[by*gw+bx] = true
			}
		}
	}

	// Dilate by 2 grid cells (8px) for connected-component clustering so
	// multi-part logos, banners, and signatures don't fragment into tiny pieces.
	vis := make([]bool, gw*gh)
	type pixRect struct{ x0, y0, x1, y1 int }
	var rects []pixRect
	queue := make([]int, 0, 256)

	for sy := 0; sy < gh; sy++ {
		for sx := 0; sx < gw; sx++ {
			start := sy*gw + sx
			if !occ[start] || vis[start] {
				continue
			}
			vis[start] = true
			queue = append(queue[:0], start)
			bx0, by0, bx1, by1 := sx, sy, sx, sy
			cells := 0
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				cx, cy := cur%gw, cur/gw
				cells++
				if cx < bx0 {
					bx0 = cx
				}
				if cx > bx1 {
					bx1 = cx
				}
				if cy < by0 {
					by0 = cy
				}
				if cy > by1 {
					by1 = cy
				}
				for dy := -2; dy <= 2; dy++ {
					ny := cy + dy
					if ny < 0 || ny >= gh {
						continue
					}
					for dx := -2; dx <= 2; dx++ {
						nx := cx + dx
						if nx < 0 || nx >= gw {
							continue
						}
						ni := ny*gw + nx
						if occ[ni] && !vis[ni] {
							vis[ni] = true
							queue = append(queue, ni)
						}
					}
				}
			}
			// Drop tiny dust specks while keeping small crisp icons (>= 4 cells).
			if cells < 4 {
				continue
			}

			// Refine coarse cell bounds to exact tight pixel bounds of actual
			// figure ink, scanning slightly outward to avoid clipping thin
			// 1px borders or anti-aliased edges.
			sx0 := max(0, bx0*cell-cell)
			sy0 := max(0, by0*cell-cell)
			sx1 := min(w, (bx1+1)*cell+cell)
			sy1 := min(h, (by1+1)*cell+cell)

			tx0, ty0 := sx1, sy1
			tx1, ty1 := sx0, sy0
			for y := sy0; y < sy1; y++ {
				for x := sx0; x < sx1; x++ {
					if isFigurePixel(x, y) {
						if x < tx0 {
							tx0 = x
						}
						if x+1 > tx1 {
							tx1 = x + 1
						}
						if y < ty0 {
							ty0 = y
						}
						if y+1 > ty1 {
							ty1 = y + 1
						}
					}
				}
			}
			if tx1 <= tx0 || ty1 <= ty0 {
				continue
			}

			// Preserve a crisp 2px border safety margin around tight bounds.
			const borderPad = 2
			rects = append(rects, pixRect{
				x0: max(0, tx0-borderPad),
				y0: max(0, ty0-borderPad),
				x1: min(w, tx1+borderPad),
				y1: min(h, ty1+borderPad),
			})
		}
	}

	// Merge overlapping or nested figure boxes (for example, a logo embedded
	// inside a solid colored header banner) so pixels are never duplicated.
	merged := true
	for merged {
		merged = false
		for i := 0; i < len(rects) && !merged; i++ {
			for j := i + 1; j < len(rects); j++ {
				a, b := rects[i], rects[j]
				if a.x0 <= b.x1 && a.x1 >= b.x0 && a.y0 <= b.y1 && a.y1 >= b.y0 {
					rects[i] = pixRect{
						x0: min(a.x0, b.x0),
						y0: min(a.y0, b.y0),
						x1: max(a.x1, b.x1),
						y1: max(a.y1, b.y1),
					}
					rects = append(rects[:j], rects[j+1:]...)
					merged = true
					break
				}
			}
		}
	}

	sort.SliceStable(rects, func(i, j int) bool {
		if rects[i].y0 != rects[j].y0 {
			return rects[i].y0 < rects[j].y0
		}
		return rects[i].x0 < rects[j].x0
	})

	var figures []extractedFigure
	for _, r := range rects {
		cw, ch := r.x1-r.x0, r.y1-r.y0
		if cw < 8 || ch < 8 {
			continue
		}

		// Skip figures that are > 92% identical to the paper background
		// (or contain fewer than 16 actual foreground pixels).
		fgPixels := 0
		for y := r.y0; y < r.y1; y++ {
			for x := r.x0; x < r.x1; x++ {
				if isFigurePixel(x, y) {
					fgPixels++
				}
			}
		}
		totalPixels := cw * ch
		if fgPixels < 16 || float64(totalPixels-fgPixels)/float64(totalPixels) > maxBgIdentical {
			continue
		}

		crop := image.NewNRGBA(image.Rect(0, 0, cw, ch))
		for y := 0; y < ch; y++ {
			so := (r.y0+y)*inpainted.Stride + r.x0*4
			do := y * crop.Stride
			copy(crop.Pix[do:do+cw*4], inpainted.Pix[so:so+cw*4])
		}
		figures = append(figures, extractedFigure{
			img: crop,
			x:   float64(r.x0) * scaleX,
			y:   float64(r.y0) * scaleY,
			w:   float64(cw) * scaleX,
			h:   float64(ch) * scaleY,
		})
	}
	return figures
}

// isPhotographicScan reports whether the background image contains continuous
// multi-tone color/photo or textured aged-paper scan content (where high-quality
// JPEG is much smaller and visually identical) versus crisp flat business
// graphics/B&W/limited-palette scans (where lossless Flate is smaller AND sharper).
func isPhotographicScan(img *image.NRGBA) bool {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return false
	}
	seen := make(map[uint16]struct{}, 256)
	stepX := max(1, w/64)
	stepY := max(1, h/64)
	colorful := 0
	microTex := 0
	total := 0
	for y := 0; y < h; y += stepY {
		for x := 0; x < w; x += stepX {
			o := y*img.Stride + x*4
			r, g, b := img.Pix[o], img.Pix[o+1], img.Pix[o+2]
			// 4-bit quantized color bucket.
			key := uint16(r>>4)<<8 | uint16(g>>4)<<4 | uint16(b>>4)
			seen[key] = struct{}{}
			total++
			if math.Abs(float64(r)-float64(g)) > 16 || math.Abs(float64(g)-float64(b)) > 16 {
				colorful++
			}
			if x+1 < w {
				o2 := o + 4
				l1 := absInt(int(r)-int(img.Pix[o2])) + absInt(int(g)-int(img.Pix[o2+1])) + absInt(int(b)-int(img.Pix[o2+2]))
				if l1 >= 3 && l1 <= 50 {
					microTex++
				}
			}
		}
	}
	if total == 0 {
		return false
	}
	if len(seen) > 120 && float64(colorful)/float64(total) > 0.12 {
		return true
	}
	// Continuous-tone archival/aged-paper/smartphone scans have pervasive
	// pixel-to-pixel paper grain (microTex > 45%), unlike flat digital graphics.
	return len(seen) >= 24 && float64(microTex)/float64(total) > 0.45
}
