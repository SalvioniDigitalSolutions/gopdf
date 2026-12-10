package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestJBIG2EncodeRoundTripPixelIdentical encodes masks with the scan
// converter's JBIG2 encoder and requires gopdf's decoder to give every
// pixel back, and the generic region to be arithmetic-coded.
func TestJBIG2EncodeRoundTripPixelIdentical(t *testing.T) {
	makeMask := func(w, h int, fn func(x, y int) byte) []byte {
		m := make([]byte, w*h)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				m[y*w+x] = fn(x, y)
			}
		}
		return m
	}

	cases := []struct {
		name string
		w, h int
		mask []byte
	}{
		{
			name: "1x1_white",
			w:    1, h: 1,
			mask: []byte{0},
		},
		{
			name: "1x1_black",
			w:    1, h: 1,
			mask: []byte{1},
		},
		{
			name: "all_white_32x32",
			w:    32, h: 32,
			mask: make([]byte, 32*32),
		},
		{
			name: "all_black_32x32",
			w:    32, h: 32,
			mask: makeMask(32, 32, func(x, y int) byte { return 1 }),
		},
		{
			name: "odd_dimensions_17x23_nonbinary_input",
			w:    17, h: 23,
			mask: makeMask(17, 23, func(x, y int) byte {
				if (x+y)%3 == 0 || x == 0 || y == 22 {
					return 255 // non-zero must normalize cleanly to 1
				}
				return 0
			}),
		},
		{
			name: "checkerboard_and_stripes_67x53",
			w:    67, h: 53,
			mask: makeMask(67, 53, func(x, y int) byte {
				if y < 20 {
					return byte((x ^ y) & 1)
				}
				if (x-y+100)%7 == 0 {
					return 1
				}
				return 0
			}),
		},
		{
			name: "text_like_scan_300x200",
			w:    300, h: 200,
			mask: makeMask(300, 200, func(x, y int) byte {
				// Simulate ruled border + crisp synthetic glyph rows.
				if x == 12 || x == 287 || y == 12 || y == 187 {
					return 1
				}
				if y >= 30 && y < 170 && x >= 24 && x < 276 {
					row := (y - 30) % 18
					col := (x - 24) % 10
					if row >= 2 && row <= 11 && (col == 1 || col == 2 || (row == 2 && col <= 6) || (row == 6 && col <= 5)) {
						return 1
					}
				}
				return 0
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := encodeJBIG2Generic(tc.mask, tc.w, tc.h)
			if err != nil {
				t.Fatalf("encodeJBIG2Generic: %v", err)
			}

			// Verify exact segment structure: 48 (PageInfo), 39 (Immediate Lossless Generic).
			// ISO 32000-1 §7.4.7: the embedded stream carries no end-of-page or
			// end-of-file segment.
			segs, err := parseJBIG2Segments(encoded)
			if err != nil {
				t.Fatalf("parseJBIG2Segments: %v", err)
			}
			wantKinds := []int{48, 39}
			if len(segs) != len(wantKinds) {
				t.Fatalf("got %d segments, want %d", len(segs), len(wantKinds))
			}
			for i, wk := range wantKinds {
				if segs[i].kind != wk {
					t.Errorf("segment[%d].kind = %d, want %d", i, segs[i].kind, wk)
				}
			}
			checkJBIG2MaskRegionIsMQ(t, segs[1].data)

			// Verify pixel-identical decoding through gopdf's own JBIG2 decoder.
			decoded, err := decodeJBIG2(encoded, nil, tc.w, tc.h)
			if err != nil {
				t.Fatalf("decodeJBIG2: %v", err)
			}
			if len(decoded) != tc.w*tc.h {
				t.Fatalf("decoded len = %d, want %d", len(decoded), tc.w*tc.h)
			}
			for i := 0; i < tc.w*tc.h; i++ {
				want := byte(0)
				if tc.mask[i] != 0 {
					want = 1
				}
				if decoded[i] != want {
					t.Fatalf("pixel mismatch at (%d,%d): got %d, want %d", i%tc.w, i/tc.w, decoded[i], want)
				}
			}
		})
	}

	// Error cases.
	if _, err := encodeJBIG2Generic(nil, 0, 10); err == nil {
		t.Error("expected error for w=0")
	}
	if _, err := encodeJBIG2Generic([]byte{1, 0}, 4, 4); err == nil {
		t.Error("expected error for short mask")
	}
}

func TestJBIG2EncodeEmbedAndMediaSpool(t *testing.T) {
	const w, h = 120, 80
	mask := make([]byte, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if (x >= 10 && x < 50 && y >= 15 && y < 65) ||
				(x >= 65 && x < 110 && (y == 20 || y == 40 || y == 60)) ||
				(x == y) {
				mask[y*w+x] = 1
			}
		}
	}

	modes := []struct {
		name            string
		compress        bool
		compressObjects bool
		spool           bool
	}{
		{"Uncompressed_InMemory", false, false, false},
		{"Compressed_Default", true, false, false},
		{"Compressed_MediaSpool", true, false, true},
		{"ObjStm_MediaSpool", true, true, true},
	}

	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			doc := New()
			doc.Compress = m.compress
			doc.CompressObjects = m.compressObjects
			if m.spool {
				if err := doc.EnableMediaSpool(t.TempDir()); err != nil {
					t.Fatalf("EnableMediaSpool: %v", err)
				}
				defer doc.Close()
			}

			p := doc.AddPageSize(PageSize{W: float64(w), H: float64(h)})
			im, err := addJBIG2MaskImage(doc, mask, w, h)
			if err != nil {
				t.Fatalf("addJBIG2MaskImage: %v", err)
			}
			if im.Width() != w || im.Height() != h {
				t.Fatalf("Image dimensions = %dx%d, want %dx%d", im.Width(), im.Height(), w, h)
			}
			p.DrawImage(&im, 0, 0, float64(w), float64(h))

			pdfBytes := docBytes(t, doc)
			runQPDFCheckIfAvailable(t, pdfBytes, "jbig2-"+m.name+".pdf")

			r := NewReaderOrFail(t, pdfBytes)
			imgs, err := r.PageImages(0)
			if err != nil {
				t.Fatalf("PageImages: %v", err)
			}
			if len(imgs) != 1 {
				t.Fatalf("got %d images, want 1", len(imgs))
			}
			ir := imgs[0]
			if ir.Filter != "JBIG2Decode" {
				t.Errorf("Filter = %q, want JBIG2Decode", ir.Filter)
			}
			if ir.ColorSpace != "DeviceGray" {
				t.Errorf("ColorSpace = %q, want DeviceGray", ir.ColorSpace)
			}
			if ir.BitsPerComponent != 1 {
				t.Errorf("BitsPerComponent = %d, want 1", ir.BitsPerComponent)
			}
			decodedImg, err := ir.Decode()
			if err != nil {
				t.Fatalf("ImageRef.Decode(): %v", err)
			}
			for y := 0; y < h; y++ {
				for x := 0; x < w; x++ {
					g := color.GrayModel.Convert(decodedImg.At(x, y)).(color.Gray)
					wantBlack := mask[y*w+x] != 0
					gotBlack := g.Y < 128
					if gotBlack != wantBlack {
						t.Fatalf("decoded PDF pixel mismatch at (%d,%d): gotBlack=%v wantBlack=%v (gray=%d)",
							x, y, gotBlack, wantBlack, g.Y)
					}
				}
			}

			// Verify Poppler (pdftoppm) renders our embedded JBIG2 PDF without errors when installed.
			if pdftoppmPath, err := exec.LookPath("pdftoppm"); err == nil && m.name == "Compressed_Default" {
				tmpDir := t.TempDir()
				pdfPath := filepath.Join(tmpDir, "jbig2.pdf")
				if err := os.WriteFile(pdfPath, pdfBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command(pdftoppmPath, "-png", "-r", "72", "-singlefile", pdfPath, filepath.Join(tmpDir, "out")).CombinedOutput(); err != nil {
					t.Fatalf("pdftoppm failed on embedded JBIG2 PDF (%v): %s", err, string(out))
				}
			}
		})
	}
}

// buildSyntheticBrochureImage creates a realistic 300-DPI color brochure scan
// with continuous-tone 2D paper shading + subtle scanner texture, crisp colored
// graphics, and dense dark glyph strokes — the classic workload where 3-layer
// MRC shines.
func buildSyntheticBrochureImage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	// Continuous-tone 2D warm paper shading with subtle realistic scan grain
	// (amplitude ±5, well inside the background tolerance around bg).
	var rng uint32 = 0x9E3779B9
	for y := 0; y < h; y++ {
		fy := float64(y) / float64(h)
		for x := 0; x < w; x++ {
			fx := float64(x) / float64(w)
			rng = rng*1664525 + 1013904223
			grain := int((rng>>28)%9) - 4 // [-4, +4]
			// Smooth 2D vignette + lighting slope across the scanned brochure sheet.
			dx, dy := fx-0.5, fy-0.5
			shade := int((dx*dx + dy*dy) * 26.0)
			r := clampByte(float64(246 - shade + grain))
			g := clampByte(float64(242 - shade - int(fy*8) + grain))
			b := clampByte(float64(234 - shade - int(fx*10) + grain))
			img.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: 255})
		}
	}
	fillRect := func(x0, y0, rw, rh int, c color.NRGBA) {
		for y := y0; y < y0+rh && y < h; y++ {
			for x := x0; x < x0+rw && x < w; x++ {
				if x >= 0 && y >= 0 {
					img.SetNRGBA(x, y, c)
				}
			}
		}
	}
	// Crisp navy header bar and crimson accent badge.
	fillRect(24, 24, w-48, 38, color.NRGBA{20, 56, 128, 255})
	fillRect(36, 36, 160, 14, color.NRGBA{244, 240, 232, 255}) // paper cutout headline
	fillRect(w-110, 78, 86, 28, color.NRGBA{192, 34, 48, 255})

	// Dense crisp dark text-like strokes across the body.
	ink := color.NRGBA{18, 22, 28, 255}
	for row := 0; row < 12; row++ {
		by := 124 + row*24
		if by+12 >= h-20 {
			break
		}
		for gx := 28; gx < w-36; gx += 12 {
			if ((gx/12)+row*3)%7 == 0 {
				continue
			}
			fillRect(gx, by, 2, 12, ink)
			fillRect(gx, by, 8, 2, ink)
			fillRect(gx, by+5, 6, 2, ink)
			if (gx+row)%2 == 0 {
				fillRect(gx+6, by, 2, 12, ink)
			}
		}
	}
	// Teal accent divider rule.
	fillRect(24, h-40, w-48, 4, color.NRGBA{16, 132, 148, 255})
	return img
}

// buildSyntheticDarkSlideImage creates a realistic 300-DPI dark-mode slide with
// subtle dark radial shading, bright cyan accent bar, and crisp white strokes.
func buildSyntheticDarkSlideImage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	var rng uint32 = 0x13579BDF
	for y := 0; y < h; y++ {
		fy := float64(y) / float64(h)
		for x := 0; x < w; x++ {
			fx := float64(x) / float64(w)
			rng = rng*1664525 + 1013904223
			grain := int((rng>>29)%7) - 3
			r := clampByte(float64(20 + int(fx*8) + grain))
			g := clampByte(float64(26 + int(fy*10) + grain))
			b := clampByte(float64(42 + int((fx+fy)*8) + grain))
			img.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: 255})
		}
	}
	fillRect := func(x0, y0, rw, rh int, c color.NRGBA) {
		for y := y0; y < y0+rh && y < h; y++ {
			for x := x0; x < x0+rw && x < w; x++ {
				if x >= 0 && y >= 0 {
					img.SetNRGBA(x, y, c)
				}
			}
		}
	}
	fillRect(0, 0, w, 12, color.NRGBA{56, 189, 248, 255})
	white := color.NRGBA{248, 250, 252, 255}
	for row := 0; row < 8; row++ {
		by := 48 + row*34
		if by+16 >= h-20 {
			break
		}
		for gx := 36; gx < w-44; gx += 14 {
			if (gx/14+row)%6 == 0 {
				continue
			}
			fillRect(gx, by, 3, 14, white)
			fillRect(gx, by, 9, 3, white)
			fillRect(gx, by+11, 9, 3, white)
		}
	}
	return img
}

func TestMRCBackdropColorBrochureAndSlide(t *testing.T) {
	brochure := buildSyntheticBrochureImage(420, 480)
	bg := estimatePaperBackground(brochure)

	for _, useJBIG2 := range []bool{true, false} {
		codecName := "CCITTFaxDecode"
		if useJBIG2 {
			codecName = "JBIG2Decode"
		}
		t.Run("Brochure_"+codecName, func(t *testing.T) {
			doc := New()
			if err := doc.EnableMediaSpool(t.TempDir()); err != nil {
				t.Fatal(err)
			}
			defer doc.Close()

			p := doc.AddPageSize(A4)
			layers, err := encodeMRCBackdrop(doc, brochure, bg, 100, 100, 300, useJBIG2)
			if err != nil {
				t.Fatalf("encodeMRCBackdrop: %v", err)
			}
			if layers.usedFallback {
				t.Fatalf("expected 3-layer MRC to activate on brochure (baseline=%d, mrc=%d, ratio=%.3f)",
					layers.baselineBytes, layers.totalMRCBytes, layers.savingsRatio)
			}
			if layers.maskCodec != codecName {
				t.Errorf("maskCodec = %q, want %q", layers.maskCodec, codecName)
			}
			if layers.savingsRatio >= 0.85 {
				t.Errorf("expected significant MRC compression savings, got ratio=%.3f (mrc=%d vs baseline=%d)",
					layers.savingsRatio, layers.totalMRCBytes, layers.baselineBytes)
			}
			t.Logf("MRC %s: baseline=%dB, mrc=%dB (mask=%dB bg=%dB fg=%dB), ratio=%.3fx, fgCoverage=%.2f%%",
				codecName, layers.baselineBytes, layers.totalMRCBytes,
				layers.maskBytes, layers.bgBytes, layers.fgBytes,
				layers.savingsRatio, layers.fgCoverage*100)

			drawMRCBackdrop(p, layers, A4.W, A4.H)

			pdfBytes := docBytes(t, doc)
			runQPDFCheckIfAvailable(t, pdfBytes, "mrc-brochure-"+codecName+".pdf")

			r := NewReaderOrFail(t, pdfBytes)
			imgs, err := r.PageImages(0)
			if err != nil {
				t.Fatalf("PageImages: %v", err)
			}
			if len(imgs) != 2 {
				t.Fatalf("expected 2 MRC image layers (bg + masked fg), got %d", len(imgs))
			}

			// Second image must carry explicit 1-bit /Mask stream with expected filter.
			fgImg := imgs[1]
			maskStm, ok := r.resolve(fgImg.stream.dict["Mask"]).(*rawStream)
			if !ok {
				t.Fatalf("foreground layer missing explicit /Mask stream: %#v", fgImg.stream.dict)
			}
			if r.resolve(maskStm.dict["ImageMask"]) != true {
				t.Errorf("/Mask stream missing /ImageMask true")
			}
			if gotFilter := lastFilterName(r, maskStm.dict); gotFilter != codecName {
				t.Errorf("/Mask filter = %q, want %q", gotFilter, codecName)
			}
			if mw, _ := toInt(r.resolve(maskStm.dict["Width"])); mw != 420 {
				t.Errorf("/Mask /Width = %d, want 420", mw)
			}
			if mh, _ := toInt(r.resolve(maskStm.dict["Height"])); mh != 480 {
				t.Errorf("/Mask /Height = %d, want 480", mh)
			}

			// Decode masked foreground image and verify crisp foreground/transparent separation.
			decodedFG, err := fgImg.Decode()
			if err != nil {
				t.Fatalf("decoding masked foreground layer: %v", err)
			}
			// Center of crimson badge (x=w-67=353, y=92) must be opaque red!
			badgePx := color.NRGBAModel.Convert(decodedFG.At(353, 92)).(color.NRGBA)
			if badgePx.A != 255 || badgePx.R < 140 || badgePx.G > 80 {
				t.Errorf("crimson badge pixel after MRC decode = %+v, want opaque red", badgePx)
			}
			// Open paper margin (x=10, y=10) must be transparent in foreground layer!
			paperPx := color.NRGBAModel.Convert(decodedFG.At(10, 10)).(color.NRGBA)
			if paperPx.A != 0 {
				t.Errorf("paper margin pixel in foreground layer = %+v, want A=0 (transparent)", paperPx)
			}

			// Verify full-page render composites cleanly without errors.
			rendered, err := r.RenderPage(0, RenderOpts{DPI: 72})
			if err != nil {
				t.Fatalf("RenderPage on MRC PDF: %v", err)
			}
			if rendered.Bounds().Dx() <= 0 || rendered.Bounds().Dy() <= 0 {
				t.Fatalf("empty rendered MRC page")
			}
		})
	}

	t.Run("DarkModeSlide_JBIG2Decode", func(t *testing.T) {
		slide := buildSyntheticDarkSlideImage(420, 320)
		slideBG := estimatePaperBackground(slide)
		doc := New()
		p := doc.AddPageSize(PageSize{W: 720, H: 405})
		layers, err := encodeMRCBackdrop(doc, slide, slideBG, 100, 100, 300, true)
		if err != nil {
			t.Fatalf("encodeMRCBackdrop(slide): %v", err)
		}
		if layers.usedFallback {
			t.Fatalf("expected 3-layer MRC to activate on dark-mode slide (baseline=%d mrc=%d ratio=%.3f)",
				layers.baselineBytes, layers.totalMRCBytes, layers.savingsRatio)
		}
		if layers.savingsRatio >= 0.85 {
			t.Errorf("expected significant MRC savings on slide, got ratio=%.3f", layers.savingsRatio)
		}
		t.Logf("MRC DarkSlide: baseline=%dB, mrc=%dB (mask=%dB bg=%dB fg=%dB), ratio=%.3fx",
			layers.baselineBytes, layers.totalMRCBytes, layers.maskBytes, layers.bgBytes, layers.fgBytes, layers.savingsRatio)
		drawMRCBackdrop(p, layers, 720, 405)
		runQPDFCheckIfAvailable(t, docBytes(t, doc), "mrc-dark-slide.pdf")
	})
}

func TestMRCBackdropAutomaticFallback(t *testing.T) {
	t.Run("UniformSolidPageFallsBackCleanly", func(t *testing.T) {
		solid := image.NewNRGBA(image.Rect(0, 0, 120, 120))
		for y := 0; y < 120; y++ {
			for x := 0; x < 120; x++ {
				solid.SetNRGBA(x, y, color.NRGBA{250, 250, 250, 255})
			}
		}
		doc := New()
		p := doc.AddPageSize(A4)
		layers, err := encodeMRCBackdrop(doc, solid, [3]uint8{250, 250, 250}, 100, 100, 300, true)
		if err != nil {
			t.Fatalf("encodeMRCBackdrop(solid): %v", err)
		}
		if !layers.usedFallback {
			t.Fatalf("expected uniform page to fall back to single layer")
		}
		drawMRCBackdrop(p, layers, A4.W, A4.H)
		var buf bytes.Buffer
		if _, err := doc.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		runQPDFCheckIfAvailable(t, buf.Bytes(), "mrc-fallback-solid.pdf")
	})

	t.Run("HighEntropyFullFrameNoiseFallsBackCleanly", func(t *testing.T) {
		noise := image.NewNRGBA(image.Rect(0, 0, 128, 128))
		var st uint32 = 0xCAFEBABE
		for y := 0; y < 128; y++ {
			for x := 0; x < 128; x++ {
				st = st*1664525 + 1013904223
				r := uint8(st >> 24)
				st = st*1664525 + 1013904223
				g := uint8(st >> 24)
				st = st*1664525 + 1013904223
				b := uint8(st >> 24)
				noise.SetNRGBA(x, y, color.NRGBA{r, g, b, 255})
			}
		}
		doc := New()
		p := doc.AddPageSize(A4)
		layers, err := encodeMRCBackdrop(doc, noise, [3]uint8{255, 255, 255}, 100, 100, 300, true)
		if err != nil {
			t.Fatalf("encodeMRCBackdrop(noise): %v", err)
		}
		if !layers.usedFallback {
			t.Fatalf("expected full-frame noise to fall back (fgCoverage=%.2f, ratio=%.2f)",
				layers.fgCoverage, layers.savingsRatio)
		}
		drawMRCBackdrop(p, layers, A4.W, A4.H)
		runQPDFCheckIfAvailable(t, docBytes(t, doc), "mrc-fallback-noise.pdf")
	})
}
