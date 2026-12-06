package gopdf

import "image"

// pageImageCache holds single-pass grayscale luminance, chroma, ink, and
// bitonal statistics for a page *image.NRGBA so downstream pipeline stages
// (bitonal detection, watermark stripping, barcode/QR detection) share one
// cache-friendly pass over img.Pix instead of scanning RGBA bytes repeatedly.
type pageImageCache struct {
	w, h             int
	gray             []uint8
	maxChroma        uint8
	highChromaPixels int
	bitonalOK        bool
	darkInkPixels    int
	neutralLumHist   [256]int // luminance histogram of low-chroma (chroma < 38) pixels
}

// buildPageImageCache computes grayscale luminance, chroma stats, dark ink
// count, low-chroma luminance histogram, and the exact bitonal check
// (>=98.5% pixels with max-min<=8 && (lum<=40 || lum>=215)) in one single
// cache-friendly pass over img.Pix.
func buildPageImageCache(img *image.NRGBA) *pageImageCache {
	if img == nil {
		return nil
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}

	c := &pageImageCache{
		w:    w,
		h:    h,
		gray: make([]uint8, w*h),
	}

	var bitonal int64
	var maxChroma uint8
	highChroma := 0
	darkInk := 0
	var neutralHist [256]int

	stride := img.Stride
	pix := img.Pix
	gray := c.gray
	rowBytes := w * 4

	for y := 0; y < h; y++ {
		row := pix[y*stride : y*stride+rowBytes]
		gRow := gray[y*w : y*w+w]
		for x, o := 0, 0; x < w; x, o = x+1, o+4 {
			r := row[o]
			g := row[o+1]
			bl := row[o+2]

			// Fast path for exact neutral gray pixels (r == g == b), which
			// dominate scanned documents and bitonal pages.
			if r == g && g == bl {
				gRow[x] = r
				neutralHist[r]++
				if r <= 40 {
					bitonal++
					darkInk++
				} else if r >= 215 {
					bitonal++
				} else if r < 120 {
					darkInk++
				}
				continue
			}

			lum := uint8((299*int(r) + 587*int(g) + 114*int(bl) + 500) / 1000)
			gRow[x] = lum

			maxC, minC := r, r
			if g > maxC {
				maxC = g
			} else if g < minC {
				minC = g
			}
			if bl > maxC {
				maxC = bl
			} else if bl < minC {
				minC = bl
			}
			chroma := maxC - minC
			if chroma > maxChroma {
				maxChroma = chroma
			}
			if chroma <= 8 {
				neutralHist[lum]++
				if lum <= 40 || lum >= 215 {
					bitonal++
				}
			} else if chroma < 38 {
				neutralHist[lum]++
			} else {
				highChroma++
			}
			if lum < 120 {
				darkInk++
			}
		}
	}

	total := int64(w) * int64(h)
	c.maxChroma = maxChroma
	c.highChromaPixels = highChroma
	c.darkInkPixels = darkInk
	c.bitonalOK = bitonal*1000 >= total*985
	c.neutralLumHist = neutralHist
	return c
}

// faintGrayBound returns an exact upper bound on the number of low-chroma
// pixels that fall within stripWatermarksForOCR's translucent gray watermark
// luminance window (lum >= 130 && 15 <= bgLum-lum <= 105) for a given bgLum.
func (c *pageImageCache) faintGrayBound(bgLum int) int {
	if c == nil || bgLum < 145 {
		return 0
	}
	lo := bgLum - 105
	if lo < 130 {
		lo = 130
	}
	hi := bgLum - 15
	if hi > 255 {
		hi = 255
	}
	if lo > hi {
		return 0
	}
	sum := 0
	for l := lo; l <= hi; l++ {
		sum += c.neutralLumHist[l]
	}
	return sum
}
