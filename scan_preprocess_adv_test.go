package gopdf

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"math"
	"testing"
)

func TestNormalizeIllumination(t *testing.T) {
	t.Run("FlattensShadowGradientAndPreservesInkChroma", func(t *testing.T) {
		const w, h = 256, 192
		src := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				// Strong phone shadow falloff: 115 on left -> 248 on right.
				ill := 115.0 + 133.0*(float64(x)/float64(w-1))
				scale := ill / 250.0
				// Default white paper under illumination.
				r, g, b := 250.0*scale, 250.0*scale, 250.0*scale
				// Blue ink stroke in shadowed left half.
				if x >= 32 && x <= 44 && y >= 60 && y <= 120 {
					r, g, b = 25.0*scale, 55.0*scale, 210.0*scale
				}
				// Red ink stroke in bright right half.
				if x >= 190 && x <= 202 && y >= 60 && y <= 120 {
					r, g, b = 215.0*scale, 30.0*scale, 30.0*scale
				}
				src.SetNRGBA(x, y, color.NRGBA{clampByte(r), clampByte(g), clampByte(b), 255})
			}
		}

		dst, applied := normalizeIllumination(src)
		if !applied {
			t.Fatal("expected normalizeIllumination to apply on strong shadow gradient")
		}
		// Shadowed paper on left and bright paper on right should both flatten close to ~245.
		leftPaper := dst.NRGBAAt(12, 20)
		rightPaper := dst.NRGBAAt(w-12, 20)
		if absInt(int(leftPaper.R)-int(rightPaper.R)) > 25 {
			t.Errorf("shadow not flattened: leftPaper=%+v rightPaper=%+v", leftPaper, rightPaper)
		}
		if leftPaper.R < 210 {
			t.Errorf("left shadowed paper still dark: %+v", leftPaper)
		}
		// Blue ink in left shadow must retain strong blue chroma (B >> R, G).
		blueInk := dst.NRGBAAt(38, 90)
		if int(blueInk.B)-int(blueInk.R) < 80 || int(blueInk.B)-int(blueInk.G) < 60 {
			t.Errorf("blue ink chroma lost after illumination normalization: %+v", blueInk)
		}
		// Red ink on right must retain strong red chroma (R >> G, B).
		redInk := dst.NRGBAAt(196, 90)
		if int(redInk.R)-int(redInk.G) < 120 || int(redInk.R)-int(redInk.B) < 120 {
			t.Errorf("red ink chroma lost after illumination normalization: %+v", redInk)
		}
	})

	t.Run("SkipsUniformAndDarkModePagesSafely", func(t *testing.T) {
		const w, h = 160, 120
		// Uniform white page with crisp black text.
		uniform := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				if x >= 40 && x <= 120 && y >= 50 && y <= 58 {
					uniform.SetNRGBA(x, y, color.NRGBA{20, 20, 20, 255})
				} else {
					uniform.SetNRGBA(x, y, color.NRGBA{246, 246, 244, 255})
				}
			}
		}
		if out, applied := normalizeIllumination(uniform); applied || out != uniform {
			t.Errorf("uniform page should be skipped safely: applied=%v", applied)
		}

		// Dark-mode slide (navy background with white text).
		dark := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				bg := uint8(20 + (x*35)/w)
				if x >= 30 && x <= 110 && y >= 40 && y <= 55 {
					dark.SetNRGBA(x, y, color.NRGBA{240, 240, 240, 255})
				} else {
					dark.SetNRGBA(x, y, color.NRGBA{bg, bg + 5, bg + 18, 255})
				}
			}
		}
		if out, applied := normalizeIllumination(dark); applied || out != dark {
			t.Errorf("dark-mode page should be skipped safely: applied=%v", applied)
		}
	})
}

func TestSuppressBleedThrough(t *testing.T) {
	const w, h = 220, 160
	bg := [3]uint8{248, 247, 242}

	t.Run("SuppressesGhostInkPreservesPrimaryAndColoredText", func(t *testing.T) {
		src := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				src.SetNRGBA(x, y, color.NRGBA{bg[0], bg[1], bg[2], 255})
			}
		}
		// Primary front-side dark black text bars (lum ~25) with 1px anti-aliased fringe.
		for y := 24; y < 38; y++ {
			for x := 24; x < 180; x++ {
				if (x/6)%2 == 0 {
					src.SetNRGBA(x, y, color.NRGBA{24, 24, 24, 255})
				}
			}
		}
		// 1px AA gray pixel directly bordering the dark stroke at x=24.
		src.SetNRGBA(23, 30, color.NRGBA{165, 165, 165, 255})
		// Intentional colored heading (blue, high chroma -> must stay untouched!).
		for y := 55; y < 65; y++ {
			for x := 20; x < 110; x++ {
				src.SetNRGBA(x, y, color.NRGBA{50, 90, 210, 255})
			}
		}
		// Reverse-side faint bleed-through ghost strokes (lum ~185, low chroma).
		for y := 85; y < 125; y++ {
			for x := 32; x < 192; x++ {
				if (x/8)%2 == 0 {
					src.SetNRGBA(x, y, color.NRGBA{186, 185, 182, 255})
				}
			}
		}

		dst, suppressed := suppressBleedThrough(src, bg)
		if suppressed < 1000 {
			t.Fatalf("expected substantial ghost pixels suppressed, got %d", suppressed)
		}
		// Ghost region interior should be lifted cleanly to paper color.
		gPx := dst.NRGBAAt(35, 105)
		if rgbLuminance(gPx.R, gPx.G, gPx.B) < 238 {
			t.Errorf("ghost bleed-through pixel not lifted to paper: %+v", gPx)
		}
		// Primary front-side dark ink must stay completely intact!
		pPx := dst.NRGBAAt(26, 30)
		if rgbLuminance(pPx.R, pPx.G, pPx.B) > 40 {
			t.Errorf("primary dark ink was damaged: %+v", pPx)
		}
		// 1px AA fringe adjacent to primary dark ink must be protected!
		aaPx := dst.NRGBAAt(23, 30)
		if aaPx.R != 165 {
			t.Errorf("anti-aliased stroke edge next to primary ink was eroded: %+v", aaPx)
		}
		// Colored blue heading must stay intact!
		cPx := dst.NRGBAAt(40, 60)
		if cPx.R != 50 || cPx.G != 90 || cPx.B != 210 {
			t.Errorf("colored heading was altered: %+v", cPx)
		}
	})

	t.Run("SkipsUniformlyFaintPhotocopyWithoutDarkInk", func(t *testing.T) {
		faint := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				if y >= 40 && y < 70 && x >= 30 && x < 180 && (x/6)%2 == 0 {
					faint.SetNRGBA(x, y, color.NRGBA{170, 170, 170, 255})
				} else {
					faint.SetNRGBA(x, y, color.NRGBA{248, 248, 248, 255})
				}
			}
		}
		if out, cnt := suppressBleedThrough(faint, [3]uint8{248, 248, 248}); cnt != 0 || out != faint {
			t.Errorf("uniformly faint photocopy should not be erased: cnt=%d", cnt)
		}
	})
}

func TestDescreenHalftone(t *testing.T) {
	const w, h = 192, 128
	src := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			src.SetNRGBA(x, y, color.NRGBA{250, 250, 250, 255})
		}
	}
	// Left half [16..96, 16..112]: periodic halftone dot screen (clustered 2x2 / checkerboard).
	for y := 16; y < 112; y++ {
		for x := 16; x < 96; x++ {
			if ((x/2)+(y/2))%2 == 0 {
				src.SetNRGBA(x, y, color.NRGBA{20, 20, 20, 255})
			} else {
				src.SetNRGBA(x, y, color.NRGBA{236, 236, 236, 255})
			}
		}
	}
	// Right half [120..176, 32..96]: clean crisp text-like vertical strokes & 1D barcode bars (MUST NOT be blurred!).
	for y := 32; y < 96; y++ {
		for x := 120; x < 176; x++ {
			if (x/3)%2 == 0 {
				src.SetNRGBA(x, y, color.NRGBA{15, 15, 15, 255})
			}
		}
	}

	regionStdDev := func(img *image.NRGBA, x0, y0, x1, y1 int) float64 {
		var sum, sumSq float64
		n := 0
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				v := float64(img.NRGBAAt(x, y).R)
				sum += v
				sumSq += v * v
				n++
			}
		}
		mean := sum / float64(n)
		return math.Sqrt(math.Max(0, sumSq/float64(n)-mean*mean))
	}

	beforeHTStd := regionStdDev(src, 24, 24, 88, 104)
	dst, tiles := descreenHalftone(src)
	if tiles < 6 {
		t.Fatalf("expected halftone tiles detected, got %d", tiles)
	}
	afterHTStd := regionStdDev(dst, 24, 24, 88, 104)
	if afterHTStd >= beforeHTStd*0.35 {
		t.Errorf("halftone oscillation not sufficiently smoothed: before=%.1f after=%.1f", beforeHTStd, afterHTStd)
	}
	// 1D vertical bars on right half must be pixel-identical (never blurred!).
	for y := 32; y < 96; y++ {
		for x := 120; x < 176; x++ {
			if dst.NRGBAAt(x, y) != src.NRGBAAt(x, y) {
				t.Fatalf("non-halftone bar region modified at (%d,%d): got %+v want %+v",
					x, y, dst.NRGBAAt(x, y), src.NRGBAAt(x, y))
			}
		}
	}

	// Clean page with no halftone returns (src, 0).
	clean := image.NewNRGBA(image.Rect(0, 0, 96, 96))
	for y := 0; y < 96; y++ {
		for x := 0; x < 96; x++ {
			clean.SetNRGBA(x, y, color.NRGBA{255, 255, 255, 255})
		}
	}
	if out, n := descreenHalftone(clean); n != 0 || out != clean {
		t.Errorf("clean image should have 0 halftone tiles, got %d", n)
	}
}

type mockEmbeddedRasterOCR struct {
	calls int
	fn    func(img image.Image) (OCRPageLayout, error)
}

func (m *mockEmbeddedRasterOCR) Recognize(img image.Image) ([]OCRWord, error) {
	lay, err := m.RecognizeLayoutContext(context.Background(), img)
	if err != nil {
		return nil, err
	}
	out := make([]OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

func (m *mockEmbeddedRasterOCR) RecognizeLayoutContext(ctx context.Context, img image.Image) (OCRPageLayout, error) {
	if err := ctx.Err(); err != nil {
		return OCRPageLayout{}, err
	}
	m.calls++
	if m.fn != nil {
		return m.fn(img)
	}
	return OCRPageLayout{}, nil
}

func TestDetectAndOCRDigitalPageEmbeddedImages(t *testing.T) {
	// Build a born-digital PDF page containing:
	//  1. Substantial born-digital body text at the top (so classifyPage -> PageDigital).
	//  2. Significant non-solid embedded raster figure (240x120 px, placed at 240x120 pt -> ~6% of A4).
	//  3. Tiny icon raster (40x40 px -> must be rejected as < 120x60).
	//  4. Solid flat color banner (200x100 px -> must be rejected as solid/blank).
	//  5. Non-solid raster covered by born-digital text lines (must be rejected as covered).
	doc := New()
	p := doc.AddPageSize(A4)
	p.SetFont(Helvetica, 12)
	p.Text(50, 60, "Quarterly Born-Digital Financial Performance Summary Report")
	p.Text(50, 80, "This born-digital page embeds a chart screenshot that requires OCR.")

	makeChartImg := func(w, h int) *image.NRGBA {
		im := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				if (x >= 20 && x < w-20 && y >= 30 && y <= 50 && (x/6)%2 == 0) ||
					(y == h-20 && x >= 15 && x < w-15) {
					im.SetNRGBA(x, y, color.NRGBA{20, 20, 20, 255})
				} else {
					im.SetNRGBA(x, y, color.NRGBA{248, 248, 248, 255})
				}
			}
		}
		return im
	}

	// Significant chart image (placed at X=50, Y=140, W=240, H=120 pt).
	chartRef, err := doc.AddImage(makeChartImg(240, 120))
	if err != nil {
		t.Fatal(err)
	}
	p.DrawImage(chartRef, 50, 140, 240, 120)

	// Tiny 40x40 icon (below 120x60 threshold).
	tinyRef, err := doc.AddImage(makeChartImg(40, 40))
	if err != nil {
		t.Fatal(err)
	}
	p.DrawImage(tinyRef, 340, 140, 60, 60)

	// Solid blank 200x100 color block (non-solid check must reject it).
	solidImg := image.NewNRGBA(image.Rect(0, 0, 200, 100))
	for i := 0; i < len(solidImg.Pix); i += 4 {
		solidImg.Pix[i], solidImg.Pix[i+1], solidImg.Pix[i+2], solidImg.Pix[i+3] = 230, 235, 240, 255
	}
	solidRef, err := doc.AddImage(solidImg)
	if err != nil {
		t.Fatal(err)
	}
	p.DrawImage(solidRef, 50, 300, 200, 100)

	// Non-solid raster covered by digital text (must be skipped).
	coveredRef, err := doc.AddImage(makeChartImg(240, 120))
	if err != nil {
		t.Fatal(err)
	}
	p.DrawImage(coveredRef, 50, 440, 240, 120)
	for i := 0; i < 6; i++ {
		p.Text(56, 460+float64(i)*18, "Digital text overlay covering image box")
	}

	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r, err := NewReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	info := classifyPage(r, 0)
	if info.kind != PageDigital {
		t.Fatalf("expected PageDigital, got %s", info.kind)
	}

	regions := detectDigitalPageRasterRegions(r, 0, info)
	if len(regions) != 1 {
		t.Fatalf("expected exactly 1 eligible embedded raster region, got %d: %+v", len(regions), regions)
	}
	if math.Abs(regions[0].x0-50) > 2 || math.Abs(regions[0].y0-140) > 2 {
		t.Errorf("unexpected region page rect: (%.1f, %.1f)-(%.1f, %.1f)",
			regions[0].x0, regions[0].y0, regions[0].x1, regions[0].y1)
	}

	mock := &mockEmbeddedRasterOCR{
		fn: func(img image.Image) (OCRPageLayout, error) {
			b := img.Bounds()
			// Return a word positioned at the center of the crop.
			return OCRPageLayout{
				Words: []OCRLayoutWord{
					{
						OCRWord: OCRWord{
							Text:       "Revenue",
							X:          b.Dx() / 4,
							Y:          b.Dy() / 4,
							W:          b.Dx() / 2,
							H:          b.Dy() / 4,
							Confidence: 0.94,
						},
						Line: 1, WordNum: 1,
					},
					{
						OCRWord: OCRWord{
							Text:       "NoiseLowConf",
							X:          10,
							Y:          10,
							W:          20,
							H:          10,
							Confidence: 0.10,
						},
					},
				},
			}, nil
		},
	}

	words, imgCnt := ocrDigitalPageEmbeddedImagesContext(context.Background(), r, 0, info, mock, 0.25)
	if imgCnt != 1 || mock.calls != 1 {
		t.Fatalf("expected 1 embedded image OCRed, got imgCnt=%d calls=%d", imgCnt, mock.calls)
	}
	if len(words) != 1 || words[0].Text != "Revenue" {
		t.Fatalf("unexpected embedded OCR words: %+v", words)
	}
	// Verify mapped page-space coordinates: region is (50,140)+(240,120) -> word at 1/4..3/4 = (110, 170), 120x30 pt.
	if absInt(words[0].X-110) > 2 || absInt(words[0].Y-170) > 2 ||
		absInt(words[0].W-120) > 2 || absInt(words[0].H-30) > 2 {
		t.Errorf("word page-space coords = (%d,%d %dx%d), want ~(110,170 120x30)",
			words[0].X, words[0].Y, words[0].W, words[0].H)
	}
}
