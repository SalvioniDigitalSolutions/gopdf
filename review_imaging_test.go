package gopdf

import (
	"image"
	"image/color"
	"math"
	"testing"
)

func reviewImagingFill(w, h int, c color.NRGBA) *image.NRGBA {
	im := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(im.Pix); i += 4 {
		im.Pix[i], im.Pix[i+1], im.Pix[i+2], im.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	return im
}

// suppressBleedThrough must only lift thin ghost strokes on paper; solid gray
// page content (grayscale photos, shaded table cells / sidebars) used to be
// erased wholesale to paper color in the output page image.
func TestReviewImagingBleedThroughPreservesSolidGrayContent(t *testing.T) {
	const w, h = 400, 460
	bg := [3]uint8{250, 250, 250}
	im := reviewImagingFill(w, h, color.NRGBA{250, 250, 250, 255})
	// Primary black body text.
	for y := 20; y < 120; y++ {
		if (y/10)%2 == 1 {
			continue
		}
		for x := 20; x < 380; x++ {
			if (x/5)%3 != 0 {
				im.SetNRGBA(x, y, color.NRGBA{20, 20, 20, 255})
			}
		}
	}
	// Grayscale photograph: smooth gradient 130..230.
	for y := 140; y < 260; y++ {
		for x := 50; x < 350; x++ {
			v := uint8(130 + (x-50)*100/300)
			im.SetNRGBA(x, y, color.NRGBA{v, v, v, 255})
		}
	}
	// Gray-shaded table cell with black text inside.
	for y := 280; y < 330; y++ {
		for x := 40; x < 360; x++ {
			im.SetNRGBA(x, y, color.NRGBA{205, 205, 205, 255})
			if y >= 298 && y < 308 && x >= 60 && x < 300 && (x/4)%2 == 0 {
				im.SetNRGBA(x, y, color.NRGBA{15, 15, 15, 255})
			}
		}
	}
	// Genuine reverse-side ghost strokes (thin, on paper) that must still go.
	for y := 360; y < 440; y++ {
		for x := 32; x < 368; x++ {
			if (x/8)%2 == 0 {
				im.SetNRGBA(x, y, color.NRGBA{186, 185, 182, 255})
			}
		}
	}

	out, n := suppressBleedThrough(im, bg)
	if n == 0 {
		t.Fatal("expected ghost strokes to be suppressed")
	}
	if p := out.NRGBAAt(35, 400); rgbLuminance(p.R, p.G, p.B) < 238 {
		t.Errorf("ghost stroke not lifted: %+v", p)
	}
	for _, r := range []image.Rectangle{image.Rect(50, 140, 350, 260), image.Rect(40, 280, 360, 330)} {
		changed := 0
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				if out.NRGBAAt(x, y) != im.NRGBAAt(x, y) {
					changed++
				}
			}
		}
		if changed != 0 {
			t.Errorf("solid gray content %v altered: %d of %d pixels erased", r, changed, r.Dx()*r.Dy())
		}
	}
}

// descreenHalftone used to evaluate math.Exp 25 times per halftone pixel
// (~34 s on a 4200x4200 screened page). The range weight must come from a
// table whose size is independent of the image size.
func TestReviewImagingDescreenRangeWeightsBounded(t *testing.T) {
	const w, h = 256, 256
	src := reviewImagingFill(w, h, color.NRGBA{250, 250, 250, 255})
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if ((x/2)+(y/2))%2 == 0 {
				src.SetNRGBA(x, y, color.NRGBA{20, 20, 20, 255})
			} else {
				src.SetNRGBA(x, y, color.NRGBA{236, 236, 236, 255})
			}
		}
	}
	calls := 0
	orig := descreenRangeExp
	descreenRangeExp = func(v float64) float64 { calls++; return math.Exp(v) }
	defer func() { descreenRangeExp = orig }()

	dst, tiles := descreenHalftone(src)
	if tiles == 0 {
		t.Fatal("expected halftone tiles")
	}
	if limit := 2*255*36 + 1; calls > limit {
		t.Errorf("range-weight exp evaluations = %d, want <= %d (independent of %d pixels)", calls, limit, w*h)
	}
	// Output must still be a smoothed mid-gray.
	if p := dst.NRGBAAt(128, 128); p.R < 90 || p.R > 170 {
		t.Errorf("halftone not descreened: %+v", p)
	}
}

// dewarpCurvedPage sorted candidate track matches with an insertion sort; a
// densely ruled 4200px page produces >10k pairs per strip, making it O(n^2)
// (~13 s per page). The sort must be O(n log n) and stay stable.
func TestReviewImagingCurveMatchSortIsNLogN(t *testing.T) {
	const n = 20000
	pairs := make([]curveMatchPair, n)
	for i := range pairs {
		// Repeating V-shaped distances, as produced per track.
		pairs[i] = curveMatchPair{ti: i / 9, ci: i, dist: math.Abs(float64(i%9-4)) * 6}
	}
	cmp := 0
	sortCurveMatchPairs(pairs, func(a, b float64) bool { cmp++; return a < b })
	if limit := 40 * n * int(math.Log2(n)); cmp > limit {
		t.Errorf("sort used %d comparisons for %d pairs, want <= %d", cmp, n, limit)
	}
	for i := 1; i < n; i++ {
		if pairs[i].dist < pairs[i-1].dist || (pairs[i].dist == pairs[i-1].dist && pairs[i].ci < pairs[i-1].ci) {
			t.Fatalf("pairs not stably sorted at %d: %+v %+v", i, pairs[i-1], pairs[i])
		}
	}
}
