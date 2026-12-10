package gopdf

import (
	"image"
	"image/color"
	"math"
	"testing"
	"time"
)

func TestScanPreprocessShadowedPhonePhoto(t *testing.T) {
	// Synthetic phone scan (640x480) with a strong uneven shadow gradient
	// dropping paper brightness smoothly from 250 on the left down to 110 on
	// the right, with dark ink words on both the bright and shadowed halves.
	const w, h = 640, 480
	src := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			tFrac := float64(x) / float64(w-1)
			paper := uint8(math.Round(250.0*(1-tFrac) + 110.0*tFrac))
			// Warm slight paper tint to simulate mobile camera white balance.
			r := paper
			g := uint8(max(0, int(paper)-3))
			b := uint8(max(0, int(paper)-10))
			src.SetNRGBA(x, y, color.NRGBA{r, g, b, 255})
		}
	}
	// Draw dark text strokes on the bright left half and shadowed right half.
	drawFakeGlyphStripes(src, 40, 120, 160, 24, color.NRGBA{18, 18, 20, 255})
	drawFakeGlyphStripes(src, 440, 120, 160, 24, color.NRGBA{14, 14, 16, 255})
	// Also sprinkle a few isolated 1px dark specks in the shadowed region.
	src.SetNRGBA(500, 300, color.NRGBA{10, 10, 10, 255})

	// Snapshot original pixels to ensure preprocessForOCR never mutates src.
	origSnapshot := cloneNRGBA(src)

	bg := estimatePaperBackground(src)
	out := preprocessForOCR(src, bg)

	// Verify src was completely untouched.
	for i := range src.Pix {
		if src.Pix[i] != origSnapshot.Pix[i] {
			t.Fatalf("preprocessForOCR mutated src at byte %d", i)
		}
	}

	// Measure paper brightness and ink darkness on both lit and shadowed halves.
	litPaper := out.NRGBAAt(80, 240)
	shadowPaper := out.NRGBAAt(560, 240)
	if litPaper.R < 235 || shadowPaper.R < 230 {
		t.Fatalf("expected uniform bright paper across lit (%+v) and shadowed (%+v) halves", litPaper, shadowPaper)
	}
	if absInt(int(litPaper.R)-int(shadowPaper.R)) > 20 {
		t.Errorf("illumination difference too large after normalization: lit=%d shadow=%d", litPaper.R, shadowPaper.R)
	}

	// Verify high text contrast remains strong on BOTH lit and shadowed halves.
	litInk := out.NRGBAAt(43, 130)
	shadowInk := out.NRGBAAt(443, 130)
	if litInk.R > 60 {
		t.Errorf("lit half ink washed out: got %+v, want dark (< 60)", litInk)
	}
	if shadowInk.R > 70 {
		t.Errorf("shadowed half ink washed out: got %+v, want dark (< 70)", shadowInk)
	}
	if int(litPaper.R)-int(litInk.R) < 180 || int(shadowPaper.R)-int(shadowInk.R) < 165 {
		t.Errorf("contrast too low: lit=%d shadow=%d", int(litPaper.R)-int(litInk.R), int(shadowPaper.R)-int(shadowInk.R))
	}

	// Verify isolated 1px speck in shadowed area vanished cleanly.
	if speckAfter := out.NRGBAAt(500, 300); speckAfter.R < 220 {
		t.Errorf("isolated 1px speck was not removed in preprocessForOCR: got %+v", speckAfter)
	}
}

func TestScanPreprocessFlatScanAndDarkBackground(t *testing.T) {
	// 1. Clean flat cream scan with a dark navy header banner must NOT trigger
	// unnecessary illumination normalization (preserving exact paper RGB and
	// keeping the navy banner dark).
	flat := image.NewNRGBA(image.Rect(0, 0, 400, 320))
	cream := color.NRGBA{246, 242, 232, 255}
	navy := color.NRGBA{20, 48, 108, 255}
	drawFilledRect(flat, 0, 0, 400, 320, cream)
	drawFilledRect(flat, 10, 10, 390, 60, navy)
	drawFakeGlyphStripes(flat, 30, 140, 200, 22, color.NRGBA{20, 20, 20, 255})

	flatBg := estimatePaperBackground(flat)
	flatOut := preprocessForOCR(flat, flatBg)
	if got := flatOut.NRGBAAt(200, 260); got != cream {
		t.Errorf("clean flat scan was altered unnecessarily: got %+v, want %+v", got, cream)
	}
	if gotBanner := flatOut.NRGBAAt(200, 35); gotBanner != navy {
		t.Errorf("navy banner on clean flat scan was altered: got %+v, want %+v", gotBanner, navy)
	}

	// 2. Dark-background scan (white text on charcoal) must be cleanly inverted
	// to light-background high-contrast output while leaving src untouched.
	dark := image.NewNRGBA(image.Rect(0, 0, 320, 240))
	charcoal := color.NRGBA{18, 22, 30, 255}
	drawFilledRect(dark, 0, 0, 320, 240, charcoal)
	drawFakeGlyphStripes(dark, 40, 80, 180, 24, color.NRGBA{248, 248, 248, 255})

	darkBg := estimatePaperBackground(dark)
	darkOut := preprocessForOCR(dark, darkBg)

	if gotOrig := dark.NRGBAAt(10, 10); gotOrig != charcoal {
		t.Fatalf("preprocessForOCR mutated dark src: got %+v", gotOrig)
	}
	bgAfter := darkOut.NRGBAAt(10, 10)
	inkAfter := darkOut.NRGBAAt(43, 90)
	if bgAfter.R < 220 || bgAfter.G < 220 || bgAfter.B < 215 {
		t.Errorf("inverted dark page background = %+v, want bright (> 215)", bgAfter)
	}
	if inkAfter.R > 30 || inkAfter.G > 30 || inkAfter.B > 30 {
		t.Errorf("inverted dark page text ink = %+v, want dark (< 30)", inkAfter)
	}
}

func TestScanDespeckleForOCR(t *testing.T) {
	// Noisy 1-bit fax image with:
	// - White paper (255,255,255)
	// - Real 2px-wide vertical/horizontal letter strokes (black 0,0,0)
	// - Real 1px connected hairline stroke (10px long)
	// - 120 isolated 1px dark specks scattered across the page
	img := image.NewNRGBA(image.Rect(0, 0, 300, 200))
	white := color.NRGBA{255, 255, 255, 255}
	black := color.NRGBA{0, 0, 0, 255}
	drawFilledRect(img, 0, 0, 300, 200, white)

	// Draw 2px-wide letter 'H' and 'E' strokes.
	drawFilledRect(img, 30, 40, 32, 70, black) // left 2px stem
	drawFilledRect(img, 44, 40, 46, 70, black) // right 2px stem
	drawFilledRect(img, 30, 54, 46, 56, black) // 2px crossbar
	// Draw 1px connected hairline stroke (must also survive!).
	drawFilledRect(img, 70, 40, 71, 65, black)

	// Scatter isolated 1px dark specks (all at least 2px apart and clear of strokes).
	type pt struct{ x, y int }
	var specks []pt
	for y := 10; y < 190; y += 12 {
		for x := 100; x < 290; x += 15 {
			img.SetNRGBA(x, y, black)
			specks = append(specks, pt{x, y})
		}
	}
	if len(specks) < 100 {
		t.Fatalf("expected >= 100 specks, generated %d", len(specks))
	}

	cleaned := despeckleForOCR(img)

	// Source must remain unmodified.
	if img.NRGBAAt(specks[0].x, specks[0].y) != black {
		t.Fatal("despeckleForOCR mutated input image")
	}

	// Every isolated 1px speck must vanish to white.
	for _, p := range specks {
		if got := cleaned.NRGBAAt(p.x, p.y); got != white {
			t.Fatalf("isolated speck at (%d,%d) survived: got %+v, want white", p.x, p.y, got)
		}
	}

	// Every pixel of the 2px+ letter strokes and 1px connected hairline must stay intact.
	for y := 40; y < 70; y++ {
		for x := 30; x < 32; x++ {
			if got := cleaned.NRGBAAt(x, y); got != black {
				t.Fatalf("2px stroke pixel (%d,%d) damaged: got %+v", x, y, got)
			}
		}
		for x := 44; x < 46; x++ {
			if got := cleaned.NRGBAAt(x, y); got != black {
				t.Fatalf("2px stroke pixel (%d,%d) damaged: got %+v", x, y, got)
			}
		}
	}
	for y := 54; y < 56; y++ {
		for x := 30; x < 46; x++ {
			if got := cleaned.NRGBAAt(x, y); got != black {
				t.Fatalf("2px crossbar pixel (%d,%d) damaged: got %+v", x, y, got)
			}
		}
	}
	for y := 40; y < 65; y++ {
		if got := cleaned.NRGBAAt(70, y); got != black {
			t.Fatalf("1px connected hairline pixel (70,%d) damaged: got %+v", y, got)
		}
	}
}

func TestScanDetectDarkTextRegions(t *testing.T) {
	// Light page (600x520) containing:
	// 1. Dark navy header banner (20..580, 20..76) with crisp white title text -> MUST detect.
	// 2. Dark charcoal table header (40..560, 150..182) with white column labels
	//    AND black table grid borders extending down to y=320 -> MUST detect ONLY the header!
	// 3. Solid dark decorative bar (40..560, 350..380) with NO text inside -> MUST NOT detect.
	// 4. Dense normal black-on-white body text paragraphs (40..540, 410..495) -> MUST NOT detect.
	img := image.NewNRGBA(image.Rect(0, 0, 600, 520))
	white := color.NRGBA{252, 250, 246, 255}
	navy := color.NRGBA{18, 45, 102, 255}
	charcoal := color.NRGBA{36, 40, 46, 255}
	darkInk := color.NRGBA{15, 15, 15, 255}
	whiteInk := color.NRGBA{252, 252, 252, 255}
	drawFilledRect(img, 0, 0, 600, 520, white)

	// 1. Dark navy header banner + white text.
	headerWant := image.Rect(20, 20, 580, 76)
	drawFilledRect(img, headerWant.Min.X, headerWant.Min.Y, headerWant.Max.X, headerWant.Max.Y, navy)
	drawFakeGlyphStripes(img, 45, 34, 240, 28, whiteInk)
	drawFakeGlyphStripes(img, 310, 34, 180, 28, whiteInk)

	// 2. Dark table header + white column labels + attached black table borders below.
	tableHdrWant := image.Rect(40, 150, 560, 182)
	drawFilledRect(img, tableHdrWant.Min.X, tableHdrWant.Min.Y, tableHdrWant.Max.X, tableHdrWant.Max.Y, charcoal)
	drawFakeGlyphStripes(img, 55, 157, 110, 18, whiteInk)
	drawFakeGlyphStripes(img, 230, 157, 120, 18, whiteInk)
	drawFakeGlyphStripes(img, 410, 157, 110, 18, whiteInk)
	// Black table vertical borders & body rows below header.
	for _, bx := range []int{40, 210, 390, 558} {
		drawFilledRect(img, bx, 182, bx+2, 320, darkInk)
	}
	for _, by := range []int{225, 270, 318} {
		drawFilledRect(img, 40, by, 560, by+2, darkInk)
	}
	// Normal black text inside table body cells.
	drawFakeGlyphStripes(img, 55, 196, 120, 16, darkInk)
	drawFakeGlyphStripes(img, 230, 196, 120, 16, darkInk)
	drawFakeGlyphStripes(img, 55, 242, 120, 16, darkInk)

	// 3. Solid dark decorative bar with NO light text (plus two 1px noise specks).
	drawFilledRect(img, 40, 350, 560, 380, navy)
	img.SetNRGBA(100, 365, whiteInk)
	img.SetNRGBA(250, 365, whiteInk)

	// 4. Normal black-on-white body text (multiple tight lines).
	for line := 0; line < 4; line++ {
		drawFakeGlyphStripes(img, 40, 410+line*22, 480, 16, darkInk)
	}

	bg := estimatePaperBackground(img)
	regions := detectDarkTextRegions(img, bg)
	if len(regions) != 2 {
		t.Fatalf("detectDarkTextRegions returned %d regions %v, want exactly 2 (navy header + dark table header)", len(regions), regions)
	}

	checkApproxRect := func(name string, got, want image.Rectangle) {
		if absInt(got.Min.X-want.Min.X) > 4 || absInt(got.Max.X-want.Max.X) > 4 ||
			absInt(got.Min.Y-want.Min.Y) > 4 || absInt(got.Max.Y-want.Max.Y) > 4 {
			t.Errorf("%s rect = %v, want ~%v", name, got, want)
		}
	}
	checkApproxRect("navy header banner", regions[0], headerWant)
	checkApproxRect("dark table header", regions[1], tableHdrWant)

	// On a dark-background page (paperLum < 120), detectDarkTextRegions returns nil.
	darkPage := image.NewNRGBA(image.Rect(0, 0, 300, 200))
	drawFilledRect(darkPage, 0, 0, 300, 200, charcoal)
	drawFakeGlyphStripes(darkPage, 30, 60, 200, 24, whiteInk)
	if got := detectDarkTextRegions(darkPage, [3]uint8{36, 40, 46}); len(got) != 0 {
		t.Errorf("dark-background page should return no dark sub-regions, got %v", got)
	}
}

func TestScanEstimateSkewFromWords(t *testing.T) {
	// Helper generating multi-line OCR word boxes rotated clockwise by tiltDeg
	// around page center (500, 400).
	makeTiltedWords := func(tiltDeg float64, withLayoutIDs bool) []OCRLayoutWord {
		rad := tiltDeg * math.Pi / 180.0
		cs, sn := math.Cos(rad), math.Sin(rad)
		cx, cy := 500.0, 400.0
		var words []OCRLayoutWord
		lineTexts := [][]string{
			{"The", "quick", "brown", "fox", "jumps", "over"},
			{"Scanned", "documents", "often", "arrive", "slightly", "tilted"},
			{"Baseline", "slopes", "recover", "exact", "page", "angles"},
		}
		for li, row := range lineTexts {
			baseY := 180.0 + float64(li)*80.0
			for wi, txt := range row {
				origX := 120.0 + float64(wi)*125.0
				origY := baseY
				w, h := 92, 22
				// Rotate word center clockwise by tiltDeg.
				dx := (origX + float64(w)/2) - cx
				dy := (origY + float64(h)/2) - cy
				rx := dx*cs - dy*sn + cx
				ry := dx*sn + dy*cs + cy
				ow := OCRLayoutWord{
					OCRWord: OCRWord{
						Text:       txt,
						X:          int(math.Round(rx - float64(w)/2)),
						Y:          int(math.Round(ry - float64(h)/2)),
						W:          w,
						H:          h,
						Confidence: 0.95,
					},
				}
				if withLayoutIDs {
					ow.Block = 1
					ow.Paragraph = 1
					ow.Line = li + 1
					ow.WordNum = wi + 1
				}
				words = append(words, ow)
			}
		}
		return words
	}

	for _, withIDs := range []bool{true, false} {
		// Page tilted clockwise by +2.5° -> correction angle should be ~ -2.5°.
		gotPos := estimateSkewFromWords(makeTiltedWords(2.5, withIDs))
		if math.Abs(gotPos-(-2.5)) > 0.35 {
			t.Errorf("withLayoutIDs=%v tilt +2.5 deg: estimateSkewFromWords = %.2f deg, want ~ -2.50 deg", withIDs, gotPos)
		}

		// Page tilted counter-clockwise by -4.0° -> correction angle should be ~ +4.0°.
		gotNeg := estimateSkewFromWords(makeTiltedWords(-4.0, withIDs))
		if math.Abs(gotNeg-4.0) > 0.35 {
			t.Errorf("withLayoutIDs=%v tilt -4.0 deg: estimateSkewFromWords = %.2f deg, want ~ +4.00 deg", withIDs, gotNeg)
		}

		// Straight 0° page -> must return exact 0 (no needless resampling).
		if gotZero := estimateSkewFromWords(makeTiltedWords(0.0, withIDs)); gotZero != 0 {
			t.Errorf("withLayoutIDs=%v straight page: estimateSkewFromWords = %.2f deg, want 0", withIDs, gotZero)
		}
	}
}

func TestScanStyleTightLinesSmallTextGiantHeadlineAndColor(t *testing.T) {
	// 1. Tightly-packed 7pt lines (only 1px gap between adjacent lines!) on
	// warm cream paper: sampleWordBackground must NOT mis-sample black ink from
	// lines above/below.
	tightImg := image.NewNRGBA(image.Rect(0, 0, 320, 120))
	cream := color.NRGBA{250, 246, 236, 255}
	drawFilledRect(tightImg, 0, 0, 320, 120, cream)
	// Paint 3 very tight 8px-tall lines separated by only 1px vertical gap.
	for li := 0; li < 3; li++ {
		ly := 30 + li*9 // y=30..37, y=39..46, y=48..55 (1px gap!)
		for gx := 20; gx < 260; gx += 4 {
			drawFilledRect(tightImg, gx, ly, gx+2, ly+8, color.NRGBA{10, 10, 10, 255})
		}
	}
	tightWords := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "Footnote", X: 20, Y: 39, W: 110, H: 8, Confidence: 0.92}, Block: 1, Paragraph: 1, Line: 2},
		// Tiny 5px-tall fine print word (bh >= 4) must be accepted cleanly and NOT falsely bold.
		{OCRWord: OCRWord{Text: "fine", X: 140, Y: 39, W: 40, H: 6, Confidence: 0.90}, Block: 1, Paragraph: 1, Line: 2},
	}
	// Paint crisp 1px-stroke tiny word at (140, 39, 40, 6) clear of tight bars.
	drawFilledRect(tightImg, 136, 39, 186, 47, cream)
	for gx := 142; gx < 176; gx += 4 {
		drawFilledRect(tightImg, gx, 40, gx+1, 45, color.NRGBA{15, 15, 15, 255})
	}
	// Add a 2x2 isolated speckle hallucinated as a word -> must be rejected!
	drawFilledRect(tightImg, 280, 90, 282, 92, color.NRGBA{10, 10, 10, 255})
	tightWords = append(tightWords, OCRLayoutWord{
		OCRWord: OCRWord{Text: "o", X: 276, Y: 86, W: 10, H: 10, Confidence: 0.90}, Block: 2, Paragraph: 1, Line: 1,
	})

	analyzedTight := analyzeOCRWords(tightImg, tightWords, nil, 0.25)
	if len(analyzedTight) != 2 {
		t.Fatalf("expected 2 valid words (Footnote + fine) and 2x2 speck rejected, got %d", len(analyzedTight))
	}
	if absInt(int(analyzedTight[0].bg[0])-250) > 6 || absInt(int(analyzedTight[0].bg[1])-246) > 6 || absInt(int(analyzedTight[0].bg[2])-236) > 6 {
		t.Errorf("tightly-packed line bg = %v, want cream ~(250,246,236)", analyzedTight[0].bg)
	}
	if analyzedTight[1].style.bold {
		t.Errorf("tiny 1px-stroke fine print falsely marked bold")
	}

	// 2. Color fidelity: preserve intentional navy, dark red, dark green, blue,
	// and dark gray while snapping <= 24 near-black -> Black and >= 238 near-white -> White.
	colImg := image.NewNRGBA(image.Rect(0, 0, 500, 320))
	drawFilledRect(colImg, 0, 0, 500, 320, color.NRGBA{255, 255, 255, 255})
	drawFilledRect(colImg, 20, 240, 220, 290, color.NRGBA{20, 45, 105, 255}) // dark box for near-white test

	type colorCase struct {
		name  string
		ink   color.NRGBA
		x, y  int
		wantR uint8
		wantG uint8
		wantB uint8
		tol   int
	}
	cases := []colorCase{
		{"navy", color.NRGBA{18, 42, 118, 255}, 30, 20, 18, 42, 118, 6},
		{"darkRed", color.NRGBA{148, 22, 28, 255}, 30, 60, 148, 22, 28, 6},
		{"darkGreen", color.NRGBA{18, 108, 46, 255}, 30, 100, 18, 108, 46, 6},
		{"darkGray", color.NRGBA{68, 68, 68, 255}, 30, 140, 68, 68, 68, 6},
		{"nearBlackSnap", color.NRGBA{20, 22, 19, 255}, 30, 180, 0, 0, 0, 0},
		{"nearWhiteSnap", color.NRGBA{242, 240, 245, 255}, 40, 252, 255, 255, 255, 0},
	}
	var colWords []OCRLayoutWord
	for i, tc := range cases {
		drawFakeGlyphStripes(colImg, tc.x, tc.y, 120, 22, tc.ink)
		colWords = append(colWords, OCRLayoutWord{
			OCRWord: OCRWord{Text: tc.name, X: tc.x, Y: tc.y, W: 120, H: 22, Confidence: 0.95},
			Block:   i + 1, Paragraph: 1, Line: 1,
		})
	}
	analyzedCol := analyzeOCRWords(colImg, colWords, nil, 0.25)
	if len(analyzedCol) != len(cases) {
		t.Fatalf("color analysis returned %d words, want %d", len(analyzedCol), len(cases))
	}
	for i, tc := range cases {
		got := analyzedCol[i].fg
		if absInt(int(got.R)-int(tc.wantR)) > tc.tol ||
			absInt(int(got.G)-int(tc.wantG)) > tc.tol ||
			absInt(int(got.B)-int(tc.wantB)) > tc.tol {
			t.Errorf("%s fg = (%d,%d,%d), want (%d,%d,%d) ±%d",
				tc.name, got.R, got.G, got.B, tc.wantR, tc.wantG, tc.wantB, tc.tol)
		}
	}

	// 3. Giant 72pt bold vs regular display titles (deterministic across all
	// platforms regardless of installed OS system fonts): verify accurate
	// colored fg, bold detection on thick 72pt bold glyphs (including ascender+
	// descender word "Reporting"!), and non-bold classification on 72pt regular
	// and 12pt regular body text.
	giantImg := image.NewNRGBA(image.Rect(0, 0, 720, 420))
	drawFilledRect(giantImg, 0, 0, 720, 420, color.NRGBA{255, 255, 255, 255})
	crimson := color.NRGBA{150, 24, 32, 255}
	// Giant 72pt bold "POSTER" (cap height 140px, vertical stems 28px -> strokeRatio=0.200).
	for gx := 40; gx < 520; gx += 72 {
		drawFilledRect(giantImg, gx, 40, gx+28, 180, crimson)
		drawFilledRect(giantImg, gx, 40, gx+54, 64, crimson)
	}
	// Giant 72pt regular "SUBTITLE" (cap height 140px, vertical stems 14px -> strokeRatio=0.100).
	for gx := 40; gx < 520; gx += 64 {
		drawFilledRect(giantImg, gx, 210, gx+14, 350, color.NRGBA{35, 35, 35, 255})
		drawFilledRect(giantImg, gx, 210, gx+44, 224, color.NRGBA{35, 35, 35, 255})
	}
	// Regular 12pt body words (height 24px, stems 2px -> strokeRatio=0.083).
	var giantWords []OCRLayoutWord
	giantWords = append(giantWords,
		OCRLayoutWord{
			OCRWord: OCRWord{Text: "POSTER", X: 36, Y: 36, W: 492, H: 148, Confidence: 0.98},
			Block:   1, Paragraph: 1, Line: 1,
		},
		OCRLayoutWord{
			OCRWord: OCRWord{Text: "SUBTITLE", X: 36, Y: 206, W: 492, H: 148, Confidence: 0.97},
			Block:   2, Paragraph: 1, Line: 1,
		},
	)
	for wi := 0; wi < 6; wi++ {
		wx := 40 + wi*105
		for gx := wx; gx < wx+84; gx += 10 {
			drawFilledRect(giantImg, gx, 375, gx+2, 399, color.NRGBA{18, 18, 18, 255})
		}
		giantWords = append(giantWords, OCRLayoutWord{
			OCRWord: OCRWord{Text: "regular", X: wx - 2, Y: 373, W: 90, H: 28, Confidence: 0.95},
			Block:   3, Paragraph: 1, Line: 1,
		})
	}
	analyzedGiant := analyzeOCRWords(giantImg, giantWords, nil, 0.25)
	if len(analyzedGiant) < 2 {
		t.Fatalf("failed to analyze giant 72pt headlines, got %d words", len(analyzedGiant))
	}
	hBold := analyzedGiant[0]
	hReg := analyzedGiant[1]
	if !hBold.style.bold {
		t.Errorf("giant 72pt bold headline was NOT detected as bold (strokePx=%.1f strokeRatio=%.3f density=%.3f)",
			hBold.strokePx, hBold.strokeRatio, hBold.inkDensity)
	}
	if hReg.style.bold {
		t.Errorf("giant 72pt regular headline was falsely detected as bold (strokePx=%.1f strokeRatio=%.3f density=%.3f)",
			hReg.strokePx, hReg.strokeRatio, hReg.inkDensity)
	}
	if absInt(int(hBold.fg.R)-150) > 6 || absInt(int(hBold.fg.G)-24) > 6 || absInt(int(hBold.fg.B)-32) > 6 {
		t.Errorf("giant 72pt headline fg = %+v, want crimson ~(150,24,32)", hBold.fg)
	}
}

func TestScanInpaintGiantHeadlineTightLinesGradientAndMosquitoNoise(t *testing.T) {
	// 1. Giant 72pt ultra-bold text (46px thick vertical stems & 40px tall
	// crossbar on textured cream paper): must inpaint edge-to-edge with ZERO
	// hollow un-inpainted cores!
	giantImg := image.NewNRGBA(image.Rect(0, 0, 640, 320))
	cream := color.NRGBA{246, 240, 224, 255}
	drawFilledRect(giantImg, 0, 0, 640, 320, cream)
	// Paint an ultra-bold 72pt-scale "H" (height 180px, stems 46px wide, crossbar 42px tall).
	blk := color.NRGBA{15, 15, 18, 255}
	drawFilledRect(giantImg, 80, 60, 126, 240, blk)   // 46px left stem
	drawFilledRect(giantImg, 126, 128, 210, 170, blk) // 42px crossbar
	drawFilledRect(giantImg, 210, 60, 256, 240, blk)  // 46px right stem
	// Second giant ultra-bold block letter "I" (52px wide stem).
	drawFilledRect(giantImg, 310, 60, 362, 240, blk)

	giantRaw := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "HI", X: 78, Y: 58, W: 288, H: 184, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1},
	}
	giantAnalyzed := analyzeOCRWords(giantImg, giantRaw, nil, 0.25)
	if len(giantAnalyzed) != 1 {
		t.Fatalf("expected 1 giant analyzed word, got %d", len(giantAnalyzed))
	}
	giantOut := inpaintRecognizedText(giantImg, giantAnalyzed, nil)

	// Check deep interior centers of both 46px/52px stems and crossbar: must be clean cream!
	for _, pt := range [][2]int{{103, 150}, {168, 149}, {233, 150}, {336, 150}} {
		got := giantOut.NRGBAAt(pt[0], pt[1])
		if absInt(int(got.R)-246) > 8 || absInt(int(got.G)-240) > 8 || absInt(int(got.B)-224) > 8 {
			t.Errorf("giant 72pt core at (%d,%d) = %+v, want clean cream ~(246,240,224)", pt[0], pt[1], got)
		}
	}

	// 2. Tightly-packed 7pt lines (only 1px gap between 3 lines): must inpaint
	// completely cleanly back to pure paper without leaving dark artifacts.
	tightImg := image.NewNRGBA(image.Rect(0, 0, 320, 120))
	paper := color.NRGBA{252, 252, 250, 255}
	drawFilledRect(tightImg, 0, 0, 320, 120, paper)
	var tightRaw []OCRLayoutWord
	for li := 0; li < 3; li++ {
		ly := 30 + li*10 // 9px tall words, 1px vertical gap
		for gx := 24; gx < 220; gx += 4 {
			drawFilledRect(tightImg, gx, ly, gx+2, ly+9, color.NRGBA{12, 12, 12, 255})
		}
		tightRaw = append(tightRaw, OCRLayoutWord{
			OCRWord: OCRWord{Text: "FootnoteLine", X: 24, Y: ly, W: 196, H: 9, Confidence: 0.94},
			Block:   1, Paragraph: 1, Line: li + 1,
		})
	}
	tightAnalyzed := analyzeOCRWords(tightImg, tightRaw, nil, 0.25)
	tightOut := inpaintRecognizedText(tightImg, tightAnalyzed, nil)
	for y := 30; y < 60; y++ {
		for x := 24; x < 220; x++ {
			got := tightOut.NRGBAAt(x, y)
			if got.R < 240 || got.G < 240 || got.B < 238 {
				t.Fatalf("tightly-packed 7pt residual ink at (%d,%d): %+v", x, y, got)
			}
		}
	}

	// 3. Smooth vertical color gradient banner with white text: inpainting must
	// reconstruct the exact vertical gradient across the removed letters!
	gradImg := image.NewNRGBA(image.Rect(0, 0, 420, 180))
	drawFilledRect(gradImg, 0, 0, 420, 180, color.NRGBA{255, 255, 255, 255})
	gradColor := func(y int) color.NRGBA {
		// Smooth vertical gradient from deep navy (20,40,110) at y=20 to sky teal (70,150,210) at y=150.
		tFrac := float64(y-20) / 130.0
		if tFrac < 0 {
			tFrac = 0
		} else if tFrac > 1 {
			tFrac = 1
		}
		return color.NRGBA{
			R: clampByte(20.0*(1-tFrac) + 70.0*tFrac),
			G: clampByte(40.0*(1-tFrac) + 150.0*tFrac),
			B: clampByte(110.0*(1-tFrac) + 210.0*tFrac),
			A: 255,
		}
	}
	for y := 20; y <= 150; y++ {
		c := gradColor(y)
		for x := 20; x < 400; x++ {
			gradImg.SetNRGBA(x, y, c)
		}
	}
	// Draw bold white headline across the vertical gradient (y=48..120).
	drawFakeGlyphStripes(gradImg, 50, 48, 280, 72, color.NRGBA{255, 255, 255, 255})
	gradRaw := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "GRADIENT", X: 48, Y: 46, W: 284, H: 76, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1},
	}
	gradAnalyzed := analyzeOCRWords(gradImg, gradRaw, nil, 0.25)
	if len(gradAnalyzed) != 1 {
		t.Fatalf("expected 1 gradient analyzed word, got %d", len(gradAnalyzed))
	}
	if gradAnalyzed[0].bgUniform {
		t.Errorf("vertical gradient word should be detected as non-uniform (bgUniform=false)")
	}
	gradOut := inpaintRecognizedText(gradImg, gradAnalyzed, nil)
	for _, y := range []int{56, 72, 88, 104, 114} {
		want := gradColor(y)
		got := gradOut.NRGBAAt(70, y)
		if absInt(int(got.R)-int(want.R)) > 12 ||
			absInt(int(got.G)-int(want.G)) > 12 ||
			absInt(int(got.B)-int(want.B)) > 12 {
			t.Errorf("gradient banner at (70,%d) = %+v, want ~%+v", y, got, want)
		}
	}

	// 4. JPEG mosquito-noise halo cleaning + structural rule protection:
	// Faint compression ringing (RGB 242,242,242 on 255,255,255 paper, dist=22.5
	// well below fringeThresh~85 and below structural-line contrast) sitting 2px
	// from individual glyph strokes must be cleaned, while a crisp structural
	// horizontal rule right below the word stays pixel-intact!
	haloImg := image.NewNRGBA(image.Rect(0, 0, 300, 140))
	pureWhite := color.NRGBA{255, 255, 255, 255}
	ringGray := color.NRGBA{242, 242, 242, 255} // realistic faint JPEG mosquito ringing
	ruleCol := color.NRGBA{40, 40, 40, 255}
	drawFilledRect(haloImg, 0, 0, 300, 140, pureWhite)
	// Horizontal structural rule at y=86..87.
	drawFilledRect(haloImg, 20, 86, 280, 88, ruleCol)
	// Paint realistic mosquito ringing 2px above & around individual glyph strokes
	// (core ink drawn at x=52..168, y=60..80).
	for gx := 52; gx < 168; gx += 6 {
		drawFilledRect(haloImg, gx-2, 58, gx+5, 82, ringGray)
	}
	drawFakeGlyphStripes(haloImg, 50, 58, 120, 24, color.NRGBA{10, 10, 10, 255})

	sl := detectStructuralLines(haloImg, [3]uint8{255, 255, 255})
	haloRaw := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "Ringing", X: 52, Y: 60, W: 118, H: 22, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1},
	}
	haloAnalyzed := analyzeOCRWords(haloImg, haloRaw, sl, 0.25)
	haloOut := inpaintRecognizedText(haloImg, haloAnalyzed, sl)

	// Mosquito-noise pixel 2px above a glyph stroke (y=58, core ink starts at y=60)
	// must now be clean white!
	if gotRing := haloOut.NRGBAAt(53, 58); gotRing.R < 252 {
		t.Errorf("JPEG mosquito-noise pixel at (53,58) = %+v, want cleaned pure white (>= 252)", gotRing)
	}
	// Structural rule right below the word must stay 100% untouched!
	if gotRule := haloOut.NRGBAAt(90, 86); gotRule != ruleCol {
		t.Errorf("structural rule damaged during halo cleaning: got %+v, want %+v", gotRule, ruleCol)
	}
}

func TestScanInpaint300DPIPerformance(t *testing.T) {
	// Simulate a full 300 DPI letter page (2400x3200) with 240 body words and
	// a giant 72pt headline (forcing adaptive maxR > 80) to ensure O(masked)
	// run-based interpolation stays fast.
	const w, h = 2400, 3200
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = 252
		img.Pix[i+1] = 252
		img.Pix[i+2] = 252
		img.Pix[i+3] = 255
	}
	// Giant 72pt bold headline (strokePx = 44 -> maxR = 88).
	drawFilledRect(img, 200, 140, 244, 320, color.NRGBA{15, 15, 15, 255})
	drawFilledRect(img, 300, 140, 344, 320, color.NRGBA{15, 15, 15, 255})
	words := make([]analyzedWord, 0, 241)
	words = append(words, analyzedWord{
		raw:        OCRLayoutWord{OCRWord: OCRWord{Text: "TITLE", X: 198, Y: 138, W: 150, H: 184, Confidence: 0.98}},
		inkX0:      200,
		inkY0:      140,
		inkX1:      344,
		inkY1:      320,
		bg:         [3]uint8{252, 252, 252},
		bgTop:      [3]uint8{252, 252, 252},
		bgBot:      [3]uint8{252, 252, 252},
		bgUniform:  true,
		bgChecked:  true,
		fringeDist: 40,
		strokePx:   44,
	})
	for row := 0; row < 40; row++ {
		wy := 420 + row*60
		for col := 0; col < 6; col++ {
			wx := 180 + col*320
			for gx := wx + 4; gx < wx+240; gx += 12 {
				drawFilledRect(img, gx, wy+4, gx+4, wy+30, color.NRGBA{20, 20, 20, 255})
			}
			words = append(words, analyzedWord{
				raw:        OCRLayoutWord{OCRWord: OCRWord{Text: "word", X: wx, Y: wy, W: 244, H: 34, Confidence: 0.95}},
				inkX0:      wx + 4,
				inkY0:      wy + 4,
				inkX1:      wx + 240,
				inkY1:      wy + 30,
				bg:         [3]uint8{252, 252, 252},
				bgTop:      [3]uint8{252, 252, 252},
				bgBot:      [3]uint8{252, 252, 252},
				bgUniform:  true,
				bgChecked:  true,
				fringeDist: 35,
				strokePx:   4,
			})
		}
	}

	start := time.Now()
	out := inpaintRecognizedText(img, words, nil)
	elapsed := time.Since(start)
	t.Logf("300 DPI (2400x3200, %d words + 72pt headline) inpaint took %v", len(words), elapsed)

	if got := out.NRGBAAt(222, 230); got.R < 245 {
		t.Errorf("300 DPI giant stem center = %+v, want clean paper (>= 245)", got)
	}
}
