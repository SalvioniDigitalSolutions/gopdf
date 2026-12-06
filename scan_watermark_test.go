package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"testing"
)

func makePaperCanvas(w, h int, bg [3]uint8) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			o := y*img.Stride + x*4
			img.Pix[o] = bg[0]
			img.Pix[o+1] = bg[1]
			img.Pix[o+2] = bg[2]
			img.Pix[o+3] = 255
		}
	}
	return img
}

func blendPixel(img *image.NRGBA, x, y int, c color.NRGBA, alpha float64) {
	if x < 0 || y < 0 || x >= img.Bounds().Dx() || y >= img.Bounds().Dy() {
		return
	}
	o := y*img.Stride + x*4
	om := 1.0 - alpha
	img.Pix[o] = clampByte(float64(img.Pix[o])*om + float64(c.R)*alpha)
	img.Pix[o+1] = clampByte(float64(img.Pix[o+1])*om + float64(c.G)*alpha)
	img.Pix[o+2] = clampByte(float64(img.Pix[o+2])*om + float64(c.B)*alpha)
	img.Pix[o+3] = 255
}

func drawSyntheticTextLine(img *image.NRGBA, x0, x1, yCenter, glyphH int, c color.NRGBA) {
	yTop := yCenter - glyphH/2
	yBot := yTop + glyphH
	for x := x0; x < x1; x += 14 {
		// Draw small character-like vertical & horizontal bars with spaces.
		if (x/14)%6 == 5 {
			continue // word space
		}
		for yy := yTop; yy < yBot; yy++ {
			for dx := 0; dx < 3; dx++ {
				if x+dx < x1 && yy >= 0 && yy < img.Bounds().Dy() {
					img.SetNRGBA(x+dx, yy, c)
				}
			}
		}
		for xx := x; xx < min(x+9, x1); xx++ {
			if yTop >= 0 && yTop < img.Bounds().Dy() {
				img.SetNRGBA(xx, yTop, c)
				img.SetNRGBA(xx, min(yTop+1, img.Bounds().Dy()-1), c)
			}
			mid := yTop + glyphH/2
			if mid >= 0 && mid < img.Bounds().Dy() {
				img.SetNRGBA(xx, mid, c)
			}
			if yBot-1 >= 0 && yBot-1 < img.Bounds().Dy() {
				img.SetNRGBA(xx, yBot-1, c)
			}
		}
	}
}

func TestWatermarkStripColoredStampAndHighlighter(t *testing.T) {
	bg := [3]uint8{255, 255, 255}
	black := color.NRGBA{18, 18, 18, 255}

	t.Run("RedRubberStampOverBlackText", func(t *testing.T) {
		img := makePaperCanvas(400, 300, bg)
		for row := 0; row < 6; row++ {
			drawSyntheticTextLine(img, 30, 370, 50+row*40, 14, black)
		}
		// Alpha-blend a bold diagonal red rubber stamp across the middle text lines.
		red := color.NRGBA{220, 30, 30, 255}
		for y := 60; y < 240; y++ {
			for x := 60; x < 340; x++ {
				// Diagonal stripe + rectangular stamp frame.
				onDiag := math.Abs(float64(y-150)-0.45*float64(x-200)) < 14
				onBorder := (y >= 90 && y <= 96 && x >= 90 && x <= 310) ||
					(y >= 204 && y <= 210 && x >= 90 && x <= 310) ||
					(x >= 90 && x <= 96 && y >= 90 && y <= 210) ||
					(x >= 304 && x <= 310 && y >= 90 && y <= 210)
				if onDiag || onBorder {
					blendPixel(img, x, y, red, 0.45)
				}
			}
		}
		origCopy := append([]byte(nil), img.Pix...)

		cleaned, changed := stripWatermarksForOCR(img, bg)
		if !changed {
			t.Fatalf("expected stripWatermarksForOCR to clean overlapping red stamp")
		}
		if !bytes.Equal(img.Pix, origCopy) {
			t.Fatalf("stripWatermarksForOCR mutated src image")
		}

		// Verify red stamp pixels on paper background were lifted near white.
		o := 93*cleaned.Stride + 180*4 // inside stamp border, between text lines
		if cleaned.Pix[o] < 245 || cleaned.Pix[o+1] < 245 || cleaned.Pix[o+2] < 245 {
			t.Fatalf("expected stamp border pixel lifted to white, got (%d,%d,%d)",
				cleaned.Pix[o], cleaned.Pix[o+1], cleaned.Pix[o+2])
		}

		// Verify dark text pixels (including inside the stamp region) are preserved.
		darkPreserved := 0
		for y := 120; y < 180; y++ {
			for x := 100; x < 300; x++ {
				po := y*cleaned.Stride + x*4
				if rgbLuminance(cleaned.Pix[po], cleaned.Pix[po+1], cleaned.Pix[po+2]) < 110 {
					darkPreserved++
				}
			}
		}
		if darkPreserved < 200 {
			t.Fatalf("expected dark text ink preserved under stamp, got only %d dark pixels", darkPreserved)
		}
	})

	t.Run("YellowHighlighterOverBlackText", func(t *testing.T) {
		img := makePaperCanvas(400, 220, bg)
		// Paint yellow highlighter band first, then crisp black text on top.
		for y := 82; y <= 112; y++ {
			for x := 40; x <= 350; x++ {
				img.SetNRGBA(x, y, color.NRGBA{255, 245, 75, 255})
			}
		}
		drawSyntheticTextLine(img, 45, 345, 97, 14, black)
		drawSyntheticTextLine(img, 45, 345, 150, 14, black)

		cleaned, changed := stripWatermarksForOCR(img, bg)
		if !changed {
			t.Fatalf("expected yellow highlighter over black text to be cleaned")
		}
		// Check highlighter background pixel between glyphs is now white.
		o := 85*cleaned.Stride + 115*4
		if cleaned.Pix[o] < 245 || cleaned.Pix[o+1] < 245 || cleaned.Pix[o+2] < 245 {
			t.Fatalf("expected highlighter pixel lifted to bg, got (%d,%d,%d)",
				cleaned.Pix[o], cleaned.Pix[o+1], cleaned.Pix[o+2])
		}
		// Ensure black text on the highlighted line survived.
		darkCount := 0
		for y := 88; y <= 106; y++ {
			for x := 45; x <= 345; x++ {
				po := y*cleaned.Stride + x*4
				if rgbLuminance(cleaned.Pix[po], cleaned.Pix[po+1], cleaned.Pix[po+2]) < 80 {
					darkCount++
				}
			}
		}
		if darkCount < 300 {
			t.Fatalf("expected black text on highlighted line preserved, got %d dark px", darkCount)
		}
	})

	t.Run("IntentionallyColoredPagePreserved", func(t *testing.T) {
		// Entire page uses blue heading + red body text, no dark neutral text.
		img := makePaperCanvas(400, 240, bg)
		drawSyntheticTextLine(img, 30, 360, 50, 18, color.NRGBA{30, 90, 220, 255})
		drawSyntheticTextLine(img, 30, 360, 110, 14, color.NRGBA{210, 40, 40, 255})
		drawSyntheticTextLine(img, 30, 360, 160, 14, color.NRGBA{210, 40, 40, 255})

		cleaned, changed := stripWatermarksForOCR(img, bg)
		if changed || cleaned != img {
			t.Fatalf("expected intentionally colored page without dark neutral ink to remain untouched")
		}
	})

	t.Run("StandaloneColoredHeadingAboveBlackBodyPreserved", func(t *testing.T) {
		img := makePaperCanvas(400, 260, bg)
		// Bright red heading well separated from black body paragraphs.
		drawSyntheticTextLine(img, 30, 340, 40, 18, color.NRGBA{215, 35, 35, 255})
		drawSyntheticTextLine(img, 30, 360, 120, 14, black)
		drawSyntheticTextLine(img, 30, 360, 165, 14, black)
		drawSyntheticTextLine(img, 30, 360, 210, 14, black)

		cleaned, changed := stripWatermarksForOCR(img, bg)
		if changed || cleaned != img {
			t.Fatalf("expected standalone colored heading with no dark ink overlap to remain untouched")
		}
	})

	t.Run("DarkModeSlidePreserved", func(t *testing.T) {
		darkBg := [3]uint8{24, 28, 36}
		img := makePaperCanvas(300, 200, darkBg)
		drawSyntheticTextLine(img, 20, 280, 100, 14, color.NRGBA{240, 240, 240, 255})
		cleaned, changed := stripWatermarksForOCR(img, darkBg)
		if changed || cleaned != img {
			t.Fatalf("expected dark-mode slide to remain untouched")
		}
	})
}

func TestWatermarkStripTranslucentGray(t *testing.T) {
	bg := [3]uint8{255, 255, 255}
	black := color.NRGBA{15, 15, 15, 255}

	t.Run("TranslucentGrayWatermarkSuppressed", func(t *testing.T) {
		img := makePaperCanvas(420, 300, bg)
		// Paint giant diagonal gray watermark band ("CONFIDENTIAL"-style fill).
		wmGray := color.NRGBA{205, 205, 205, 255}
		for y := 30; y < 270; y++ {
			for x := 30; x < 390; x++ {
				if math.Abs(float64(y-150)+0.55*float64(x-210)) < 26 {
					img.SetNRGBA(x, y, wmGray)
				}
			}
		}
		// Draw crisp black text over the watermark.
		for row := 0; row < 5; row++ {
			drawSyntheticTextLine(img, 35, 385, 55+row*46, 14, black)
		}
		origCopy := append([]byte(nil), img.Pix...)

		cleaned, changed := stripWatermarksForOCR(img, bg)
		if !changed {
			t.Fatalf("expected translucent gray watermark behind dark text to be suppressed")
		}
		if !bytes.Equal(img.Pix, origCopy) {
			t.Fatalf("stripWatermarksForOCR mutated src image")
		}
		// Verify center of watermark band between text lines is lifted to white.
		o := 125*cleaned.Stride + 255*4
		if cleaned.Pix[o] < 245 || cleaned.Pix[o+1] < 245 || cleaned.Pix[o+2] < 245 {
			t.Fatalf("expected gray watermark pixel lifted to white, got (%d,%d,%d)",
				cleaned.Pix[o], cleaned.Pix[o+1], cleaned.Pix[o+2])
		}
		// Verify crisp dark text remains crisp.
		darkCount := 0
		for y := 45; y < 255; y++ {
			for x := 35; x < 385; x++ {
				po := y*cleaned.Stride + x*4
				if rgbLuminance(cleaned.Pix[po], cleaned.Pix[po+1], cleaned.Pix[po+2]) < 70 {
					darkCount++
				}
			}
		}
		if darkCount < 1200 {
			t.Fatalf("expected crisp dark text preserved, got %d dark pixels", darkCount)
		}
	})

	t.Run("CleanAntiAliasedTextUntouched", func(t *testing.T) {
		img := makePaperCanvas(400, 260, bg)
		for row := 0; row < 5; row++ {
			drawSyntheticTextLine(img, 30, 370, 45+row*44, 14, black)
		}
		// Add realistic 1px gray anti-aliasing pixels adjacent to black ink.
		aa := color.NRGBA{190, 190, 190, 255}
		for y := 1; y < 259; y++ {
			for x := 1; x < 399; x++ {
				o := y*img.Stride + x*4
				if img.Pix[o] < 50 {
					continue
				}
				oL := y*img.Stride + (x-1)*4
				oU := (y-1)*img.Stride + x*4
				if img.Pix[oL] < 50 || img.Pix[oU] < 50 {
					img.SetNRGBA(x, y, aa)
				}
			}
		}
		cleaned, changed := stripWatermarksForOCR(img, bg)
		if changed || cleaned != img {
			t.Fatalf("expected clean anti-aliased page without watermark to remain untouched")
		}
	})

	t.Run("FaintPhotocopyWithoutCrispInkUntouched", func(t *testing.T) {
		img := makePaperCanvas(400, 240, bg)
		faint := color.NRGBA{185, 185, 185, 255}
		for row := 0; row < 4; row++ {
			drawSyntheticTextLine(img, 30, 360, 50+row*45, 14, faint)
		}
		cleaned, changed := stripWatermarksForOCR(img, bg)
		if changed || cleaned != img {
			t.Fatalf("expected uniformly faint gray page without crisp dark ink to remain untouched")
		}
	})
}

func warpImageVertically(src *image.NRGBA, bg [3]uint8, shiftFn func(u float64) float64) *image.NRGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dst := makePaperCanvas(w, h, bg)
	halfW := float64(w) / 2.0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			u := (float64(x) - halfW) / halfW
			// Put original line y0 at destination y = y0 + shift(u), so
			// destination (x,y) samples source (x, y - shift(u)).
			sy := int(math.Round(float64(y) - shiftFn(u)))
			if sy >= 0 && sy < h {
				so := sy*src.Stride + x*4
				do := y*dst.Stride + x*4
				copy(dst.Pix[do:do+4], src.Pix[so:so+4])
			}
		}
	}
	return dst
}

func measureLineDeflectionRange(img *image.NRGBA, bg [3]uint8, yBandMin, yBandMax, x0, x1 int) float64 {
	minY, maxY := math.Inf(1), math.Inf(-1)
	for x := x0; x <= x1; x += 24 {
		var sumY, cnt float64
		for xx := x; xx < min(x+20, x1); xx++ {
			for y := yBandMin; y <= yBandMax; y++ {
				o := y*img.Stride + xx*4
				if colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2], bg[0], bg[1], bg[2]) >= 40*40 {
					sumY += float64(y)
					cnt++
				}
			}
		}
		if cnt > 10 {
			cy := sumY / cnt
			if cy < minY {
				minY = cy
			}
			if cy > maxY {
				maxY = cy
			}
		}
	}
	if math.IsInf(minY, 1) {
		return 0
	}
	return maxY - minY
}

func TestDewarpCurvedPage(t *testing.T) {
	bg := [3]uint8{255, 255, 255}
	black := color.NRGBA{20, 20, 20, 255}

	makeFlatPage := func() *image.NRGBA {
		img := makePaperCanvas(600, 480, bg)
		for row := 0; row < 8; row++ {
			drawSyntheticTextLine(img, 40, 560, 75+row*48, 12, black)
		}
		return img
	}

	t.Run("ParabolicArchFlattened", func(t *testing.T) {
		flat := makeFlatPage()
		curved := warpImageVertically(flat, bg, func(u float64) float64 {
			return 18.0 * u * u // 18px arch across page width
		})
		origCopy := append([]byte(nil), curved.Pix...)

		before := measureLineDeflectionRange(curved, bg, 145, 205, 50, 540)
		if before < 10.0 {
			t.Fatalf("expected synthetic curved test page to have >=10px deflection, got %.2f", before)
		}

		out, changed := dewarpCurvedPage(curved, bg)
		if !changed {
			t.Fatalf("expected dewarpCurvedPage to detect and flatten 18px parabolic arch")
		}
		if !bytes.Equal(curved.Pix, origCopy) {
			t.Fatalf("dewarpCurvedPage mutated src")
		}

		// Measure residual deflection of a middle text line (around y=171 shifted by mean).
		after := measureLineDeflectionRange(out, bg, 145, 205, 50, 540)
		if after > 2.5 {
			t.Fatalf("expected flattened baseline residual <= 2.5px, got %.2f (before=%.2f)", after, before)
		}
	})

	t.Run("AsymmetricSpineCurlFlattened", func(t *testing.T) {
		flat := makeFlatPage()
		curved := warpImageVertically(flat, bg, func(u float64) float64 {
			// Steep left book-spine drop, flat on right half.
			t := (1.0 - u) / 2.0
			return 22.0 * t * t * t
		})
		out, changed := dewarpCurvedPage(curved, bg)
		if !changed {
			t.Fatalf("expected dewarpCurvedPage to flatten asymmetric spine curl")
		}
		after := measureLineDeflectionRange(out, bg, 145, 205, 50, 540)
		if after > 3.0 {
			t.Fatalf("expected spine-curl residual <= 3.0px, got %.2f", after)
		}
	})

	t.Run("FlatPageUntouched", func(t *testing.T) {
		flat := makeFlatPage()
		out, changed := dewarpCurvedPage(flat, bg)
		if changed || out != flat {
			t.Fatalf("expected flat page to return (src, false)")
		}
	})

	t.Run("PureLinearSkewNotMisclassifiedAsCurve", func(t *testing.T) {
		flat := makeFlatPage()
		skewed := warpImageVertically(flat, bg, func(u float64) float64 {
			return 12.0 * u // purely linear tilt, zero curvature
		})
		out, changed := dewarpCurvedPage(skewed, bg)
		if changed || out != skewed {
			t.Fatalf("expected purely linearly tilted page (zero curvature) to return (src, false)")
		}
	})
}

func TestDownsampleBackdropNRGBA(t *testing.T) {
	// 2x2 repeating checkerboard of black (0,0,0) and white (200,100,50)
	// should box-average cleanly to (100,50,25) when downsampled 2x (600 -> 300 DPI).
	src := image.NewNRGBA(image.Rect(0, 0, 100, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 100; x++ {
			if (x+y)%2 == 0 {
				src.SetNRGBA(x, y, color.NRGBA{0, 0, 0, 255})
			} else {
				src.SetNRGBA(x, y, color.NRGBA{200, 100, 50, 255})
			}
		}
	}
	origCopy := append([]byte(nil), src.Pix...)

	dst := downsampleBackdropNRGBA(src, 600, 300)
	if dst == src {
		t.Fatalf("expected downsampled image, got original pointer")
	}
	if !bytes.Equal(src.Pix, origCopy) {
		t.Fatalf("downsampleBackdropNRGBA mutated src")
	}
	if dst.Bounds().Dx() != 50 || dst.Bounds().Dy() != 40 {
		t.Fatalf("expected 50x40, got %dx%d", dst.Bounds().Dx(), dst.Bounds().Dy())
	}
	c := dst.NRGBAAt(10, 10)
	if math.Abs(float64(c.R)-100) > 1 || math.Abs(float64(c.G)-50) > 1 || math.Abs(float64(c.B)-25) > 1 || c.A != 255 {
		t.Fatalf("expected area average ~(100,50,25,255), got %+v", c)
	}

	// Guard cases: should return src unmodified (same pointer).
	if got := downsampleBackdropNRGBA(src, 300, 300); got != src {
		t.Fatalf("expected same pointer when srcDPI == targetDPI")
	}
	if got := downsampleBackdropNRGBA(src, 312, 300); got != src {
		t.Fatalf("expected same pointer when srcDPI <= targetDPI*1.05")
	}
	if got := downsampleBackdropNRGBA(src, 600, 0); got != src {
		t.Fatalf("expected same pointer when targetDPI <= 0")
	}
	if got := downsampleBackdropNRGBA(nil, 600, 300); got != nil {
		t.Fatalf("expected nil for nil input")
	}
}
