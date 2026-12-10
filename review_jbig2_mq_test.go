package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The scan converter's JBIG2 masks used to be MMR-coded generic regions.
// Poppler's JBIG2 decoder rendered those wrong — the same bits read back
// correctly through its CCITT decoder, libtiff and gopdf — so a page
// converted with ScanOptions.JBIG2 showed the wrong ink in Poppler-based
// viewers. The masks are now MQ arithmetic-coded (template 0, nominal AT
// pixels, typical prediction), which these tests pin down: exact round
// trips through gopdf's decoder and Poppler's, the coding the region
// header declares, and a Poppler render of the converter's own output.

type jbig2MaskCase struct {
	name string
	w, h int
	mask []byte
}

// jbig2MaskTestCases are the masks the regression tests encode: noise,
// text-like blocks, blank and solid pages, and widths that are not a
// multiple of eight.
func jbig2MaskTestCases() []jbig2MaskCase {
	rnd := rand.New(rand.NewSource(20261210))
	gen := func(w, h int, fn func(x, y int) byte) []byte {
		m := make([]byte, w*h)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				m[y*w+x] = fn(x, y)
			}
		}
		return m
	}
	noise := func(oneIn int) func(x, y int) byte {
		return func(int, int) byte {
			if rnd.Intn(oneIn) == 0 {
				return 1
			}
			return 0
		}
	}
	// Glyph-like blocks in lines, with blank rows between the lines so
	// typical prediction has repeated rows to skip.
	text := func(x, y int) byte {
		if y < 6 || x < 4 {
			return 0
		}
		line, row := (y-6)/22, (y-6)%22
		if row >= 14 {
			return 0
		}
		col := (x - 4) % 11
		glyph := (x - 4) / 11
		if (glyph*7+line*3)%9 == 0 { // word space
			return 0
		}
		switch {
		case col == 0 || col == 1:
			return 1
		case row == 0 && col < 8, row == 6 && col < 7, row == 13 && col < 8:
			return 1
		case (glyph+line)%2 == 0 && col == 7 && row < 7:
			return 1
		}
		return 0
	}
	return []jbig2MaskCase{
		{"mq_random_noise_97x61", 97, 61, gen(97, 61, noise(2))},
		{"mq_sparse_noise_640x48", 640, 48, gen(640, 48, noise(40))},
		{"mq_text_blocks_1001x120", 1001, 120, gen(1001, 120, text)},
		{"mq_text_blocks_250x330", 250, 330, gen(250, 330, text)},
		{"mq_all_white_1001x33", 1001, 33, make([]byte, 1001*33)},
		{"mq_all_black_9x77", 9, 77, gen(9, 77, func(int, int) byte { return 1 })},
		{"mq_all_black_1001x5", 1001, 5, gen(1001, 5, func(int, int) byte { return 1 })},
		{"mq_width1_1x300", 1, 300, gen(1, 300, func(_, y int) byte { return byte(y / 7 % 2) })},
		{"mq_width7_7x50", 7, 50, gen(7, 50, noise(3))},
		{"mq_width9_9x50", 9, 50, gen(9, 50, func(x, y int) byte { return byte((x + y/3) % 2) })},
		{"mq_tall_narrow_3x2000", 3, 2000, gen(3, 2000, func(x, y int) byte {
			if y%97 < 40 {
				return byte((x + y) % 2)
			}
			return 0
		})},
		{"mq_first_row_black_then_white_33x20", 33, 20, gen(33, 20, func(_, y int) byte {
			if y == 0 {
				return 1
			}
			return 0
		})},
		{"mq_last_row_black_1001x9", 1001, 9, gen(1001, 9, func(_, y int) byte {
			if y == 8 {
				return 1
			}
			return 0
		})},
	}
}

// checkJBIG2MaskRegionIsMQ checks the generic region segment payload the
// mask encoder writes: arithmetic coding (MMR = 0), template 0, TPGDON
// on, the nominal AT pixels, and coded data that ends with the 0xFF 0xAC
// marker.
func checkJBIG2MaskRegionIsMQ(t *testing.T, region []byte) {
	t.Helper()
	if len(region) < 18+8+2 {
		t.Fatalf("generic region payload is %d bytes, too short for an MQ region", len(region))
	}
	if flags := region[17]; flags != 0x08 {
		t.Fatalf("generic region flags = %#02x, want 0x08 (MMR=0, GBTEMPLATE=0, TPGDON=1)", flags)
	}
	wantAT := []byte{3, 0xFF, 0xFD, 0xFF, 2, 0xFE, 0xFE, 0xFE} // (3,-1) (-3,-1) (2,-2) (-2,-2)
	if !bytes.Equal(region[18:26], wantAT) {
		t.Errorf("AT pixels = % x, want % x", region[18:26], wantAT)
	}
	if !bytes.HasSuffix(region, []byte{0xFF, 0xAC}) {
		t.Errorf("MQ data does not end with FF AC: ...% x", region[max(0, len(region)-4):])
	}
}

// TestJBIG2MaskMQRoundTrip encodes every mask case, requires the region
// header to declare MQ coding and gopdf's decoder to return the exact
// bits, both for the bare stream and through addJBIG2MaskImage.
func TestJBIG2MaskMQRoundTrip(t *testing.T) {
	for _, tc := range jbig2MaskTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := encodeJBIG2Generic(tc.mask, tc.w, tc.h)
			if err != nil {
				t.Fatalf("encodeJBIG2Generic: %v", err)
			}
			segs, err := parseJBIG2Segments(encoded)
			if err != nil {
				t.Fatalf("parseJBIG2Segments: %v", err)
			}
			if len(segs) != 2 || segs[0].kind != 48 || segs[1].kind != 39 {
				kinds := make([]int, len(segs))
				for i, s := range segs {
					kinds[i] = s.kind
				}
				t.Fatalf("segment kinds = %v, want [48 39]", kinds)
			}
			checkJBIG2MaskRegionIsMQ(t, segs[1].data)

			decoded, err := decodeJBIG2(encoded, nil, tc.w, tc.h)
			if err != nil {
				t.Fatalf("decodeJBIG2: %v", err)
			}
			if !bytes.Equal(decoded, tc.mask) {
				for i := range tc.mask {
					if decoded[i] != tc.mask[i] {
						t.Fatalf("pixel (%d,%d) decoded as %d, want %d",
							i%tc.w, i/tc.w, decoded[i], tc.mask[i])
					}
				}
			}

			// The image addJBIG2MaskImage registers carries the same stream.
			doc := New()
			im, err := addJBIG2MaskImage(doc, tc.mask, tc.w, tc.h)
			if err != nil {
				t.Fatalf("addJBIG2MaskImage: %v", err)
			}
			if d := doc.images[im.index]; !d.jbig2 || !bytes.Equal(d.data, encoded) {
				t.Errorf("addJBIG2MaskImage did not embed the MQ-coded stream")
			}
		})
	}
}

// TestJBIG2MaskMQAgainstPoppler decodes the encoder's streams with
// Poppler's JBIG2 decoder (through pdfimages, which extracts the bits
// without rasterizing) and requires the exact mask back.
func TestJBIG2MaskMQAgainstPoppler(t *testing.T) {
	if _, err := exec.LookPath("pdfimages"); err != nil {
		t.Skip("pdfimages not installed; the Poppler comparison needs it")
	}
	for _, tc := range jbig2MaskTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := encodeJBIG2Generic(tc.mask, tc.w, tc.h)
			if err != nil {
				t.Fatalf("encodeJBIG2Generic: %v", err)
			}
			want := &bitmap{w: tc.w, h: tc.h, pix: tc.mask}
			comparePixels(t, "Poppler decode of the MQ mask", popplerDecodeJBIG2(t, encoded, tc.w, tc.h), want)
		})
	}
}

// popplerRenderGray renders page 1 of pdf with pdftoppm at dpi and returns
// the grey image and whatever Poppler printed on stderr.
func popplerRenderGray(t *testing.T, pdftoppm string, pdf []byte, dpi int) (image.Image, string) {
	t.Helper()
	dir := t.TempDir()
	in := filepath.Join(dir, "in.pdf")
	if err := os.WriteFile(in, pdf, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(pdftoppm, "-png", "-gray", "-r", strconv.Itoa(dpi), "-singlefile", in, filepath.Join(dir, "out"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("pdftoppm failed (%v): %s", err, stderr.String())
	}
	f, err := os.Open(filepath.Join(dir, "out.png"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatalf("decoding pdftoppm output: %v", err)
	}
	return img, stderr.String()
}

// inkAt reports whether a rendered pixel is dark.
func inkAt(img image.Image, x, y int) bool {
	b := img.Bounds()
	return color.GrayModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.Gray).Y < 128
}

// requireSameRender compares two renders pixel for pixel.
func requireSameRender(t *testing.T, what string, got, want image.Image) {
	t.Helper()
	gb, wb := got.Bounds(), want.Bounds()
	if gb.Dx() != wb.Dx() || gb.Dy() != wb.Dy() {
		t.Fatalf("%s: render is %dx%d, reference %dx%d", what, gb.Dx(), gb.Dy(), wb.Dx(), wb.Dy())
	}
	diff, first := 0, ""
	for y := 0; y < wb.Dy(); y++ {
		for x := 0; x < wb.Dx(); x++ {
			g := color.GrayModel.Convert(got.At(gb.Min.X+x, gb.Min.Y+y)).(color.Gray).Y
			w := color.GrayModel.Convert(want.At(wb.Min.X+x, wb.Min.Y+y)).(color.Gray).Y
			if g != w {
				if diff == 0 {
					first = pixelDesc(x, y, g, w)
				}
				diff++
			}
		}
	}
	if diff != 0 {
		t.Errorf("%s: %d of %d pixels differ; first at %s", what, diff, wb.Dx()*wb.Dy(), first)
	}
}

// requireQuietPoppler fails when Poppler complained while rendering.
func requireQuietPoppler(t *testing.T, what, stderr string) {
	t.Helper()
	if s := strings.TrimSpace(stderr); s != "" {
		t.Errorf("%s: pdftoppm printed on stderr:\n%s", what, s)
	}
}

// TestJBIG2MaskRendersInPoppler renders JBIG2 masks with pdftoppm: an
// image from addJBIG2MaskImage at 1:1 must show exactly the mask, and
// pages the scan converter and the MRC compositor write with JBIG2 must
// render identically to the same pages written with CCITT Group 4.
// Poppler must print nothing on stderr for any of them.
func TestJBIG2MaskRendersInPoppler(t *testing.T) {
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm not installed; skipping the Poppler render check")
	}

	// A 1-bit image drawn at one device pixel per image pixel is
	// resampled by Splash, which drops or doubles the odd column or row,
	// and below four device pixels per image pixel Splash smooths the
	// upscale. At exactly four the centre of each 4x4 cell is the image
	// pixel itself, so the render can be held to the mask bit for bit.
	t.Run("addJBIG2MaskImage", func(t *testing.T) {
		for _, tc := range jbig2MaskTestCases() {
			if tc.w < 7 || tc.h > 400 {
				continue // keep the renders small and the page at least a few points wide
			}
			t.Run(tc.name, func(t *testing.T) {
				page := func(add func(doc *Document) *Image) []byte {
					doc := New()
					p := doc.AddPageSize(PageSize{W: float64(tc.w), H: float64(tc.h)})
					p.DrawImage(add(doc), 0, 0, float64(tc.w), float64(tc.h))
					return docBytes(t, doc)
				}
				jbPDF := page(func(doc *Document) *Image {
					im, err := addJBIG2MaskImage(doc, tc.mask, tc.w, tc.h)
					if err != nil {
						t.Fatalf("addJBIG2MaskImage: %v", err)
					}
					return &im
				})
				ccPDF := page(func(doc *Document) *Image {
					src := image.NewNRGBA(image.Rect(0, 0, tc.w, tc.h))
					for i, v := range tc.mask {
						g := uint8(255)
						if v != 0 {
							g = 0
						}
						src.SetNRGBA(i%tc.w, i/tc.w, color.NRGBA{g, g, g, 255})
					}
					im, err := doc.AddImageBitonalCCITT(src, 128)
					if err != nil {
						t.Fatalf("AddImageBitonalCCITT: %v", err)
					}
					return im
				})

				const scale = 4
				img, stderr := popplerRenderGray(t, pdftoppm, jbPDF, 72*scale)
				requireQuietPoppler(t, tc.name, stderr)
				if b := img.Bounds(); b.Dx() != tc.w*scale || b.Dy() != tc.h*scale {
					t.Fatalf("render is %dx%d, want %dx%d", b.Dx(), b.Dy(), tc.w*scale, tc.h*scale)
				}
				diff, first := 0, ""
				for y := 0; y < tc.h; y++ {
					for x := 0; x < tc.w; x++ {
						want := tc.mask[y*tc.w+x] != 0
						if got := inkAt(img, x*scale+scale/2, y*scale+scale/2); got != want {
							if diff == 0 {
								first = pixelDesc(x, y, b2u(got), b2u(want))
							}
							diff++
						}
					}
				}
				if diff != 0 {
					t.Errorf("Poppler render differs from the mask in %d of %d pixels; first at %s (1 = ink)",
						diff, tc.w*tc.h, first)
				}

				// And at 1:1 the JBIG2 image renders exactly as the same
				// bits coded as CCITT Group 4 do, resampling included.
				jbImg, jbErr := popplerRenderGray(t, pdftoppm, jbPDF, 72)
				requireQuietPoppler(t, tc.name, jbErr)
				ccImg, ccErr := popplerRenderGray(t, pdftoppm, ccPDF, 72)
				requireQuietPoppler(t, tc.name+" (CCITT)", ccErr)
				requireSameRender(t, "JBIG2 image against the CCITT image", jbImg, ccImg)
			})
		}
	})

	t.Run("ConvertScannedImages_bitonal", func(t *testing.T) {
		const w, h, dpi = 620, 410, 300
		page := makeBlankPaperCanvas(w, h, color.NRGBA{255, 255, 255, 255})
		drawFilledRect(page, 30, 30, 590, 52, color.NRGBA{0, 0, 0, 255})
		for i := 0; i < 8; i++ {
			drawFakeGlyphStripes(page, 40, 80+i*38, 530, 22, color.NRGBA{0, 0, 0, 255})
		}
		ocr := &auditMockOCR{fn: func(image.Image) (OCRPageLayout, error) {
			return OCRPageLayout{Words: []OCRLayoutWord{{
				OCRWord: OCRWord{Text: "MASK", X: 40, Y: 80, W: 200, H: 22, Confidence: 0.95},
				Block:   1, Paragraph: 1, Line: 1, WordNum: 1,
			}}}, nil
		}}
		convert := func(jbig2 bool) ([]byte, *PageConvertReport) {
			doc, rep, err := ConvertScannedImages([]*image.NRGBA{page}, []float64{dpi}, ScanConvertOptions{
				OCR:               ocr,
				Mode:              ConvertSearchable,
				JBIG2:             jbig2,
				NoAutoRotate:      true,
				NoDeskew:          true,
				NoVerticalMargins: true,
				NoEmbedFonts:      true,
			})
			if err != nil {
				t.Fatalf("ConvertScannedImages(JBIG2=%v): %v", jbig2, err)
			}
			return docBytes(t, doc), &rep.Pages[0]
		}
		jbPDF, jbRep := convert(true)
		if !jbRep.JBIG2Applied {
			t.Fatalf("JBIG2 run did not write a JBIG2 backdrop: %+v", jbRep)
		}
		ccPDF, ccRep := convert(false)
		if !ccRep.BitonalCCITT {
			t.Fatalf("reference run did not write a CCITT backdrop: %+v", ccRep)
		}
		r := NewReaderOrFail(t, jbPDF)
		imgs, err := r.PageImages(0)
		if err != nil || len(imgs) != 1 || imgs[0].Filter != "JBIG2Decode" {
			t.Fatalf("JBIG2 page images = %d (%v), want one JBIG2Decode image", len(imgs), err)
		}

		jbImg, jbErr := popplerRenderGray(t, pdftoppm, jbPDF, dpi)
		requireQuietPoppler(t, "JBIG2 page", jbErr)
		ccImg, ccErr := popplerRenderGray(t, pdftoppm, ccPDF, dpi)
		requireQuietPoppler(t, "CCITT page", ccErr)
		requireSameRender(t, "JBIG2 page against the CCITT page", jbImg, ccImg)
		// And the render shows the page: ink on the bar, paper in the margin.
		if !inkAt(jbImg, 300, 40) || inkAt(jbImg, 10, 10) {
			t.Errorf("JBIG2 page render: bar ink=%v, margin ink=%v; want true, false",
				inkAt(jbImg, 300, 40), inkAt(jbImg, 10, 10))
		}
	})

	t.Run("encodeMRCBackdrop", func(t *testing.T) {
		brochure := buildSyntheticBrochureImage(420, 480)
		bg := estimatePaperBackground(brochure)
		render := func(useJBIG2 bool) (image.Image, string) {
			doc := New()
			p := doc.AddPageSize(PageSize{W: 420 * 72.0 / 150, H: 480 * 72.0 / 150})
			layers, err := encodeMRCBackdrop(doc, brochure, bg, 100, 100, 150, useJBIG2)
			if err != nil {
				t.Fatalf("encodeMRCBackdrop(JBIG2=%v): %v", useJBIG2, err)
			}
			if layers.usedFallback {
				t.Fatalf("MRC fell back to a single layer (JBIG2=%v)", useJBIG2)
			}
			want := "CCITTFaxDecode"
			if useJBIG2 {
				want = "JBIG2Decode"
			}
			if layers.maskCodec != want {
				t.Fatalf("maskCodec = %q, want %q", layers.maskCodec, want)
			}
			drawMRCBackdrop(p, layers, p.Width(), p.Height())
			return popplerRenderGray(t, pdftoppm, docBytes(t, doc), 150)
		}
		jbImg, jbErr := render(true)
		requireQuietPoppler(t, "MRC page with a JBIG2 mask", jbErr)
		ccImg, ccErr := render(false)
		requireQuietPoppler(t, "MRC page with a CCITT mask", ccErr)
		requireSameRender(t, "MRC JBIG2 mask against the CCITT mask", jbImg, ccImg)
	})
}

func b2u(b bool) byte {
	if b {
		return 1
	}
	return 0
}
