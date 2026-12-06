package gopdf

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"math"
	"testing"
	"time"
)

func TestPageImageCacheBitonalAndStatsEquivalence(t *testing.T) {
	if got := buildPageImageCache(nil); got != nil {
		t.Fatalf("buildPageImageCache(nil) = %+v, want nil", got)
	}
	if got := buildPageImageCache(image.NewNRGBA(image.Rect(0, 0, 0, 0))); got != nil {
		t.Fatalf("buildPageImageCache(empty) = %+v, want nil", got)
	}

	t.Run("ExactBitonalBoundaryAndLuminance", func(t *testing.T) {
		// 100x100 = 10,000 pixels; 98.5% threshold = 9,850 bitonal pixels.
		makeBoundary := func(nonBitonal int) *image.NRGBA {
			img := makePaperCanvas(100, 100, [3]uint8{255, 255, 255})
			// Put 500 dark ink pixels (lum <= 40, chroma <= 8 -> still bitonal).
			for i := 0; i < 500; i++ {
				img.SetNRGBA(i%100, i/100, color.NRGBA{32, 36, 40, 255})
			}
			// Put nonBitonal mid-gray pixels (lum = 128).
			for i := 0; i < nonBitonal; i++ {
				img.SetNRGBA(i%100, 10+i/100, color.NRGBA{128, 128, 128, 255})
			}
			return img
		}

		for _, nb := range []int{0, 149, 150, 151, 500} {
			img := makeBoundary(nb)
			wantBitonal := isBitonalImage(img)
			c := buildPageImageCache(img)
			if c == nil {
				t.Fatalf("nb=%d: cache is nil", nb)
			}
			if c.bitonalOK != wantBitonal {
				t.Errorf("nb=%d: cache.bitonalOK=%v, want isBitonalImage=%v", nb, c.bitonalOK, wantBitonal)
			}
			if nb == 150 && !c.bitonalOK {
				t.Errorf("nb=150 (exact 98.5%%): expected bitonalOK=true")
			}
			if nb == 151 && c.bitonalOK {
				t.Errorf("nb=151 (98.49%%): expected bitonalOK=false")
			}
			if c.darkInkPixels != 500 {
				t.Errorf("nb=%d: darkInkPixels=%d, want 500", nb, c.darkInkPixels)
			}
		}
	})

	t.Run("ExactGrayChromaAndDarkInkStats", func(t *testing.T) {
		img := image.NewNRGBA(image.Rect(0, 0, 64, 48))
		wantMaxChroma := uint8(0)
		wantHighChroma := 0
		wantDarkInk := 0

		for y := 0; y < 48; y++ {
			for x := 0; x < 64; x++ {
				var c color.NRGBA
				switch {
				case y < 12:
					c = color.NRGBA{255, 255, 255, 255} // pure white
				case y < 24:
					c = color.NRGBA{25, 25, 25, 255} // pure dark gray
				case y < 32:
					c = color.NRGBA{240, 232, 236, 255} // chroma = 8, light
				case y < 40:
					c = color.NRGBA{220, 40, 50, 255} // chroma = 180, dark-ish/red
				default:
					c = color.NRGBA{180, 165, 170, 255} // chroma = 15, mid-gray
				}
				img.SetNRGBA(x, y, c)
				maxC := max(int(c.R), max(int(c.G), int(c.B)))
				minC := min(int(c.R), min(int(c.G), int(c.B)))
				ch := uint8(maxC - minC)
				if ch > wantMaxChroma {
					wantMaxChroma = ch
				}
				if ch >= 38 {
					wantHighChroma++
				}
				if rgbLuminance(c.R, c.G, c.B) < 120 {
					wantDarkInk++
				}
			}
		}

		cache := buildPageImageCache(img)
		if cache.w != 64 || cache.h != 48 || len(cache.gray) != 64*48 {
			t.Fatalf("unexpected cache dimensions: %dx%d len=%d", cache.w, cache.h, len(cache.gray))
		}
		if cache.bitonalOK != isBitonalImage(img) {
			t.Errorf("bitonalOK=%v != isBitonalImage=%v", cache.bitonalOK, isBitonalImage(img))
		}
		if cache.maxChroma != wantMaxChroma {
			t.Errorf("maxChroma=%d, want %d", cache.maxChroma, wantMaxChroma)
		}
		if cache.highChromaPixels != wantHighChroma {
			t.Errorf("highChromaPixels=%d, want %d", cache.highChromaPixels, wantHighChroma)
		}
		if cache.darkInkPixels != wantDarkInk {
			t.Errorf("darkInkPixels=%d, want %d", cache.darkInkPixels, wantDarkInk)
		}

		for y := 0; y < 48; y++ {
			for x := 0; x < 64; x++ {
				p := img.NRGBAAt(x, y)
				wantLum := rgbLuminance(p.R, p.G, p.B)
				if gotLum := cache.gray[y*64+x]; gotLum != wantLum {
					t.Fatalf("gray[%d,%d] = %d, want %d", x, y, gotLum, wantLum)
				}
			}
		}
	})

	t.Run("SubImageEquivalence", func(t *testing.T) {
		full := makePaperCanvas(120, 100, [3]uint8{255, 255, 255})
		drawSyntheticTextLine(full, 20, 100, 50, 14, color.NRGBA{15, 15, 15, 255})
		sub := full.SubImage(image.Rect(15, 20, 105, 80)).(*image.NRGBA)
		cache := buildPageImageCache(sub)
		if cache.w != 90 || cache.h != 60 {
			t.Fatalf("sub-image cache size = %dx%d, want 90x60", cache.w, cache.h)
		}
		if cache.bitonalOK != isBitonalImage(sub) {
			t.Errorf("sub-image bitonalOK=%v != isBitonalImage=%v", cache.bitonalOK, isBitonalImage(sub))
		}
		for y := 0; y < 60; y++ {
			for x := 0; x < 90; x++ {
				p := sub.NRGBAAt(15+x, 20+y)
				if got, want := cache.gray[y*90+x], rgbLuminance(p.R, p.G, p.B); got != want {
					t.Fatalf("sub gray[%d,%d]=%d, want %d", x, y, got, want)
				}
			}
		}
	})
}

func TestPerfWatermarkCacheFastSkipAndEquivalence(t *testing.T) {
	bg := [3]uint8{255, 255, 255}
	black := color.NRGBA{18, 18, 18, 255}

	verifyIdentical := func(t *testing.T, img *image.NRGBA, bgCol [3]uint8, wantChanged bool) {
		t.Helper()
		cache := buildPageImageCache(img)
		outPlain, chPlain := stripWatermarksForOCR(img, bgCol)
		outCached, chCached := stripWatermarksWithCache(img, bgCol, cache)
		if chPlain != wantChanged {
			t.Fatalf("stripWatermarksForOCR changed=%v, want %v", chPlain, wantChanged)
		}
		if chCached != chPlain {
			t.Fatalf("stripWatermarksWithCache changed=%v, want %v", chCached, chPlain)
		}
		if !chCached {
			if outCached != img {
				t.Fatalf("expected original image pointer when unchanged")
			}
			return
		}
		if !bytes.Equal(outCached.Pix, outPlain.Pix) {
			t.Fatalf("stripWatermarksWithCache output differed from stripWatermarksForOCR")
		}
	}

	t.Run("CleanBitonalFastSkip", func(t *testing.T) {
		img := makePaperCanvas(400, 300, bg)
		for row := 0; row < 6; row++ {
			drawSyntheticTextLine(img, 30, 370, 45+row*40, 14, black)
		}
		cache := buildPageImageCache(img)
		if !cache.bitonalOK || cache.maxChroma != 0 || cache.faintGrayBound(255) != 0 {
			t.Fatalf("expected clean bitonal cache stats, got bitonal=%v maxChroma=%d faint=%d",
				cache.bitonalOK, cache.maxChroma, cache.faintGrayBound(255))
		}
		verifyIdentical(t, img, bg, false)
	})

	t.Run("OffWhiteBitonalFastSkip", func(t *testing.T) {
		offBg := [3]uint8{235, 235, 235}
		img := makePaperCanvas(400, 300, offBg)
		for row := 0; row < 5; row++ {
			drawSyntheticTextLine(img, 30, 370, 50+row*45, 14, color.NRGBA{12, 12, 12, 255})
		}
		verifyIdentical(t, img, offBg, false)
	})

	t.Run("RedStampOverBlackTextMatchesExact", func(t *testing.T) {
		img := makePaperCanvas(400, 300, bg)
		for row := 0; row < 6; row++ {
			drawSyntheticTextLine(img, 30, 370, 50+row*40, 14, black)
		}
		red := color.NRGBA{220, 30, 30, 255}
		for y := 60; y < 240; y++ {
			for x := 60; x < 340; x++ {
				if math.Abs(float64(y-150)-0.45*float64(x-200)) < 14 {
					blendPixel(img, x, y, red, 0.45)
				}
			}
		}
		verifyIdentical(t, img, bg, true)
	})

	t.Run("TranslucentGrayWatermarkMatchesExact", func(t *testing.T) {
		img := makePaperCanvas(420, 300, bg)
		wmGray := color.NRGBA{205, 205, 205, 255}
		for y := 30; y < 270; y++ {
			for x := 30; x < 390; x++ {
				if math.Abs(float64(y-150)+0.55*float64(x-210)) < 26 {
					img.SetNRGBA(x, y, wmGray)
				}
			}
		}
		for row := 0; row < 5; row++ {
			drawSyntheticTextLine(img, 35, 385, 55+row*46, 14, black)
		}
		verifyIdentical(t, img, bg, true)
	})

	t.Run("LightGrayWatermarkLum220NotFalselySkipped", func(t *testing.T) {
		// lum=220 has lum >= 215 (so bitonalOK is true!), yet lumDrop=35 is a
		// real translucent gray watermark; neutralLumHist must prevent false skip.
		img := makePaperCanvas(420, 300, bg)
		wmLight := color.NRGBA{220, 220, 220, 255}
		for y := 40; y < 260; y++ {
			for x := 40; x < 380; x++ {
				if math.Abs(float64(y-150)+0.55*float64(x-210)) < 24 {
					img.SetNRGBA(x, y, wmLight)
				}
			}
		}
		for row := 0; row < 5; row++ {
			drawSyntheticTextLine(img, 35, 385, 55+row*46, 14, black)
		}
		cache := buildPageImageCache(img)
		if !cache.bitonalOK {
			t.Fatalf("expected lum=220 watermark page to have bitonalOK=true (regression test for false skip)")
		}
		verifyIdentical(t, img, bg, true)
	})

	t.Run("CleanAntiAliasedTextMatchesExact", func(t *testing.T) {
		img := makePaperCanvas(400, 260, bg)
		for row := 0; row < 5; row++ {
			drawSyntheticTextLine(img, 30, 370, 45+row*44, 14, black)
		}
		aa := color.NRGBA{190, 190, 190, 255}
		for y := 1; y < 259; y++ {
			for x := 1; x < 399; x++ {
				o := y*img.Stride + x*4
				if img.Pix[o] < 50 {
					continue
				}
				if img.Pix[y*img.Stride+(x-1)*4] < 50 || img.Pix[(y-1)*img.Stride+x*4] < 50 {
					img.SetNRGBA(x, y, aa)
				}
			}
		}
		verifyIdentical(t, img, bg, false)
	})
}

func TestPerfLarge2400x3200BarcodeQRAndWatermark(t *testing.T) {
	bg := [3]uint8{255, 255, 255}
	black := color.NRGBA{16, 16, 16, 255}

	t.Run("CleanTextPageNoBarcodesSpeedAndExactness", func(t *testing.T) {
		img := makePaperCanvas(2400, 3200, bg)
		// Draw 45 synthetic text lines across the 300-DPI A4/Letter page.
		for row := 0; row < 45; row++ {
			drawSyntheticTextLine(img, 180, 2220, 160+row*64, 22, black)
		}

		t0 := time.Now()
		cache := buildPageImageCache(img)
		cacheDur := time.Since(t0)

		if !cache.bitonalOK {
			t.Fatalf("expected clean 2400x3200 text page to be bitonal")
		}
		if cache.maxChroma != 0 || cache.highChromaPixels != 0 {
			t.Fatalf("expected zero chroma, got max=%d high=%d", cache.maxChroma, cache.highChromaPixels)
		}

		// Cached watermark fast-skip must be near-instant and return (img, false).
		tWM := time.Now()
		outWM, changedWM := stripWatermarksWithCache(img, bg, cache)
		wmDur := time.Since(tWM)
		if changedWM || outWM != img {
			t.Fatalf("expected clean 2400x3200 page to skip watermark stripping")
		}

		// Barcode + QR detection reusing cached gray must find nothing and stay fast.
		tBC := time.Now()
		gotBC := detectBarcodesWithGrayContext(context.Background(), img, cache.gray, 612, 792)
		bcDur := time.Since(tBC)
		if len(gotBC) != 0 {
			t.Fatalf("expected 0 barcodes on clean text page, got %+v", gotBC)
		}

		t.Logf("2400x3200 clean text page: cache=%v watermarkFastSkip=%v barcodeQR=%v", cacheDur, wmDur, bcDur)
		if wmDur > 50*time.Millisecond {
			t.Errorf("cached watermark fast-skip too slow on 2400x3200: %v", wmDur)
		}
	})

	t.Run("Composite2400x3200DecodesAll1DAndQR", func(t *testing.T) {
		img := makePaperCanvas(2400, 3200, bg)
		for row := 0; row < 12; row++ {
			drawSyntheticTextLine(img, 160, 2240, 140+row*60, 20, black)
		}

		// 1. Code 128 in middle-left.
		start128, codes128 := encodeCode128SetB("INV-2400X3200")
		renderCode128SymbolsOnCanvas(img, start128, codes128, 180, 1050, 3, 120)

		// 2. EAN-13 in middle-right.
		renderEAN13OnCanvas(img, "4006381333931", 1500, 1050, 4, 120)

		// 3. Code 39 in lower-left.
		renderCode39OnCanvas(img, "DOC-99", 180, 1550, 3, 8, 110)

		// 4. V2 QR code (standard 8px modules).
		gridV2, dimV2 := buildSyntheticQRMatrix(2, 1, 3, "alnum", "HTTPS://EXAMPLE.ORG/LARGE-PAGE")
		renderQRMatrixOnCanvas(img, gridV2, dimV2, 1650, 1500, 8)

		// 5. V1 QR code rotated 90 degrees (7px modules).
		gridRot, dimRot := buildSyntheticQRMatrix(1, 1, 2, "byte", "ROT90-BIG")
		qrCanvas := makePaperCanvas(dimRot*7+28, dimRot*7+28, bg)
		renderQRMatrixOnCanvas(qrCanvas, gridRot, dimRot, 14, 14, 7)
		qrRot := rotate90(qrCanvas, 90)
		for y := 0; y < qrRot.Bounds().Dy(); y++ {
			for x := 0; x < qrRot.Bounds().Dx(); x++ {
				img.SetNRGBA(250+x, 2100+y, qrRot.NRGBAAt(x, y))
			}
		}

		// 6. Small V1 QR code (3px modules) to confirm coarse-to-fine catches small QRs.
		gridSmall, dimSmall := buildSyntheticQRMatrix(1, 0, 0, "byte", "TINY-3PX")
		renderQRMatrixOnCanvas(img, gridSmall, dimSmall, 1100, 2200, 3)

		cache := buildPageImageCache(img)
		t0 := time.Now()
		got := detectBarcodesWithGrayContext(context.Background(), img, cache.gray, 612, 792)
		dur := time.Since(t0)
		t.Logf("2400x3200 composite (3x 1D + 3x QR): decoded %d codes in %v", len(got), dur)

		want := map[string]string{
			"CODE-128:INV-2400X3200":            "CODE-128",
			"EAN-13:4006381333931":              "EAN-13",
			"CODE-39:DOC-99":                    "CODE-39",
			"QR:HTTPS://EXAMPLE.ORG/LARGE-PAGE": "QR",
			"QR:ROT90-BIG":                      "QR",
			"QR:TINY-3PX":                       "QR",
		}
		found := make(map[string]bool, len(got))
		for _, bc := range got {
			found[bc.Format+":"+bc.Value] = true
		}
		for k := range want {
			if !found[k] {
				t.Errorf("missing expected barcode %q; got=%+v", k, got)
			}
		}

		// Verify nil/wrong-length gray slice fallback produces identical results.
		gotFallback := detectBarcodesWithGrayContext(context.Background(), img, make([]uint8, 10), 612, 792)
		if len(gotFallback) != len(got) {
			t.Errorf("fallback decode count=%d, want %d", len(gotFallback), len(got))
		}
	})
}
