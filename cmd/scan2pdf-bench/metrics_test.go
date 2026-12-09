package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

func TestComputeCER(t *testing.T) {
	tests := []struct {
		name string
		ref  string
		hyp  string
		want float64
		tol  float64
	}{
		{
			name: "identical",
			ref:  "Invoice #1042 Total $5,238.00",
			hyp:  "Invoice #1042 Total $5,238.00",
			want: 0.0,
			tol:  1e-9,
		},
		{
			name: "whitespace normalized",
			ref:  "Hello   world\n\tfrom   gopdf",
			hyp:  "  Hello world from gopdf  ",
			want: 0.0,
			tol:  1e-9,
		},
		{
			name: "both empty",
			ref:  "   \t\n ",
			hyp:  "",
			want: 0.0,
			tol:  1e-9,
		},
		{
			name: "empty ref non-empty hyp",
			ref:  "",
			hyp:  "abc",
			want: 1.0,
			tol:  1e-9,
		},
		{
			name: "non-empty ref empty hyp",
			ref:  "hello",
			hyp:  "",
			want: 1.0,
			tol:  1e-9,
		},
		{
			name: "single substitution",
			ref:  "kitten",
			hyp:  "sitten",
			want: 1.0 / 6.0,
			tol:  1e-9,
		},
		{
			name: "classic kitten to sitting",
			ref:  "kitten",
			hyp:  "sitting",
			want: 3.0 / 6.0,
			tol:  1e-9,
		},
		{
			name: "unicode runes counted by rune not byte",
			ref:  "café",
			hyp:  "cafe",
			want: 1.0 / 4.0,
			tol:  1e-9,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeCER(tc.ref, tc.hyp)
			if math.Abs(got-tc.want) > tc.tol {
				t.Fatalf("ComputeCER(%q, %q) = %.6f, want %.6f", tc.ref, tc.hyp, got, tc.want)
			}
		})
	}
}

func TestComputeWER(t *testing.T) {
	tests := []struct {
		name string
		ref  string
		hyp  string
		want float64
		tol  float64
	}{
		{
			name: "identical case and punctuation insensitive",
			ref:  "Hello, World! Total: $1,200.00.",
			hyp:  "hello world total $1,200.00",
			want: 0.0,
			tol:  1e-9,
		},
		{
			name: "both empty or punctuation only",
			ref:  "--- ... !!!",
			hyp:  "   ",
			want: 0.0,
			tol:  1e-9,
		},
		{
			name: "empty ref non-empty hyp",
			ref:  "",
			hyp:  "extra words",
			want: 1.0,
			tol:  1e-9,
		},
		{
			name: "one substitution out of four",
			ref:  "The quick brown fox.",
			hyp:  "the quick red fox",
			want: 0.25,
			tol:  1e-9,
		},
		{
			name: "insertion and deletion",
			ref:  "alpha beta gamma delta",
			hyp:  "alpha gamma delta epsilon",
			want: 0.5, // delete beta + insert epsilon = 2 / 4
			tol:  1e-9,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeWER(tc.ref, tc.hyp)
			if math.Abs(got-tc.want) > tc.tol {
				t.Fatalf("ComputeWER(%q, %q) = %.6f, want %.6f", tc.ref, tc.hyp, got, tc.want)
			}
		})
	}
}

func TestComputeTableF1(t *testing.T) {
	t.Run("exact match with whitespace and case normalization", func(t *testing.T) {
		exp := [][]string{
			{"Region", "Q2 Revenue", "Growth"},
			{"North America", "$1,420,000", "+18.3%"},
		}
		got := [][]string{
			{"  region ", "Q2   Revenue", "growth"},
			{"north america", "$1,420,000", "+18.3%"},
		}
		p, r, f1 := ComputeTableF1(exp, got)
		if p != 1.0 || r != 1.0 || f1 != 1.0 {
			t.Fatalf("got (p=%.4f, r=%.4f, f1=%.4f), want (1, 1, 1)", p, r, f1)
		}
	})

	t.Run("partial recall full precision", func(t *testing.T) {
		exp := [][]string{
			{"A", "B"},
			{"C", "D"},
		}
		got := [][]string{
			{"A", "B"},
		}
		p, r, f1 := ComputeTableF1(exp, got)
		wantF1 := 2.0 * 1.0 * 0.5 / 1.5
		if math.Abs(p-1.0) > 1e-9 || math.Abs(r-0.5) > 1e-9 || math.Abs(f1-wantF1) > 1e-9 {
			t.Fatalf("got (p=%.4f, r=%.4f, f1=%.4f), want (1.0, 0.5, %.4f)", p, r, f1, wantF1)
		}
	})

	t.Run("extra hallucinated cells reduce precision", func(t *testing.T) {
		exp := [][]string{{"Item", "Cost"}, {"Widget", "$10"}}
		got := [][]string{{"Item", "Cost", "Extra"}, {"Widget", "$10", "Noise"}}
		p, r, f1 := ComputeTableF1(exp, got)
		wantP := 4.0 / 6.0
		wantF1 := 2 * wantP * 1.0 / (wantP + 1.0)
		if math.Abs(p-wantP) > 1e-9 || math.Abs(r-1.0) > 1e-9 || math.Abs(f1-wantF1) > 1e-9 {
			t.Fatalf("got (p=%.4f, r=%.4f, f1=%.4f), want (%.4f, 1.0, %.4f)", p, r, f1, wantP, wantF1)
		}
	})

	t.Run("duplicate cells counted as multiset", func(t *testing.T) {
		exp := [][]string{{"0", "0"}, {"1", "2"}}
		got := [][]string{{"0", "9"}, {"1", "2"}}
		p, r, f1 := ComputeTableF1(exp, got)
		if math.Abs(p-0.75) > 1e-9 || math.Abs(r-0.75) > 1e-9 || math.Abs(f1-0.75) > 1e-9 {
			t.Fatalf("got (p=%.4f, r=%.4f, f1=%.4f), want (0.75, 0.75, 0.75)", p, r, f1)
		}
	})

	t.Run("row shift preserves multiset match", func(t *testing.T) {
		exp := [][]string{{"Header1", "Header2"}, {"Val1", "Val2"}}
		got := [][]string{{"", ""}, {"Header1", "Header2"}, {"Val1", "Val2"}}
		p, r, f1 := ComputeTableF1(exp, got)
		if p != 1.0 || r != 1.0 || f1 != 1.0 {
			t.Fatalf("got (p=%.4f, r=%.4f, f1=%.4f), want (1, 1, 1)", p, r, f1)
		}
	})

	t.Run("empty and disjoint edge cases", func(t *testing.T) {
		p, r, f1 := ComputeTableF1(nil, nil)
		if p != 1.0 || r != 1.0 || f1 != 1.0 {
			t.Fatalf("nil vs nil = (%.4f, %.4f, %.4f), want (1,1,1)", p, r, f1)
		}
		p, r, f1 = ComputeTableF1([][]string{{"A"}}, nil)
		if p != 0.0 || r != 0.0 || f1 != 0.0 {
			t.Fatalf("non-empty vs nil = (%.4f, %.4f, %.4f), want (0,0,0)", p, r, f1)
		}
		p, r, f1 = ComputeTableF1([][]string{{"A", "B"}}, [][]string{{"C", "D"}})
		if p != 0.0 || r != 0.0 || f1 != 0.0 {
			t.Fatalf("disjoint = (%.4f, %.4f, %.4f), want (0,0,0)", p, r, f1)
		}
	})
}

func makePatternTestImage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			// Smooth gradient + crisp geometric bars to exercise SSIM structure & contrast.
			r := uint8((x * 220) / maxInt(1, w-1))
			g := uint8((y * 220) / maxInt(1, h-1))
			b := uint8(((x + y) * 180) / maxInt(1, w+h-2))
			if (x >= w/5 && x < w/5+w/4 && y >= h/5 && y < h/5+h/6) ||
				(x >= w/2 && x < w/2+w/3 && y >= h/2 && y < h/2+h/8) {
				r, g, b = 25, 45, 95
			}
			img.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: 255})
		}
	}
	return img
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func TestComputePSNRAndSSIM(t *testing.T) {
	base := makePatternTestImage(96, 80)

	t.Run("identical images give PSNR=100 and SSIM=1.0", func(t *testing.T) {
		psnr, ssim := ComputePSNRAndSSIM(base, base)
		if psnr != 100.0 {
			t.Fatalf("identical PSNR = %.6f, want 100.0", psnr)
		}
		if math.Abs(ssim-1.0) > 1e-9 {
			t.Fatalf("identical SSIM = %.9f, want 1.0", ssim)
		}
	})

	t.Run("noisy image lowers PSNR and SSIM", func(t *testing.T) {
		noisy := image.NewNRGBA(base.Bounds())
		copy(noisy.Pix, base.Pix)
		// Deterministic pseudo-random salt/pepper + additive noise.
		var state uint32 = 0x12345678
		for y := 0; y < 80; y++ {
			for x := 0; x < 96; x++ {
				state = state*1664525 + 1013904223
				delta := int((state>>24)%61) - 30
				c := noisy.NRGBAAt(x, y)
				clamp := func(v int) uint8 {
					if v < 0 {
						return 0
					}
					if v > 255 {
						return 255
					}
					return uint8(v)
				}
				noisy.SetNRGBA(x, y, color.NRGBA{
					R: clamp(int(c.R) + delta),
					G: clamp(int(c.G) + delta),
					B: clamp(int(c.B) + delta),
					A: 255,
				})
			}
		}

		psnr, ssim := ComputePSNRAndSSIM(base, noisy)
		if psnr >= 40.0 || psnr <= 5.0 {
			t.Fatalf("noisy PSNR = %.3f dB, expected strictly between 5 and 40 dB", psnr)
		}
		if ssim >= 0.95 || ssim <= 0.1 {
			t.Fatalf("noisy SSIM = %.4f, expected strictly between 0.10 and 0.95", ssim)
		}
	})

	t.Run("spatially shifted image lowers PSNR and SSIM", func(t *testing.T) {
		shifted := image.NewNRGBA(base.Bounds())
		for y := 0; y < 80; y++ {
			for x := 0; x < 96; x++ {
				sx := x - 6
				sy := y - 4
				if sx < 0 {
					sx = 0
				}
				if sy < 0 {
					sy = 0
				}
				shifted.SetNRGBA(x, y, base.NRGBAAt(sx, sy))
			}
		}

		psnr, ssim := ComputePSNRAndSSIM(base, shifted)
		if psnr >= 35.0 {
			t.Fatalf("shifted PSNR = %.3f dB, expected < 35 dB", psnr)
		}
		if ssim >= 0.95 {
			t.Fatalf("shifted SSIM = %.4f, expected < 0.95", ssim)
		}
	})

	t.Run("inverted image produces low PSNR and low SSIM", func(t *testing.T) {
		inv := image.NewNRGBA(base.Bounds())
		for y := 0; y < 80; y++ {
			for x := 0; x < 96; x++ {
				c := base.NRGBAAt(x, y)
				inv.SetNRGBA(x, y, color.NRGBA{R: 255 - c.R, G: 255 - c.G, B: 255 - c.B, A: 255})
			}
		}
		psnr, ssim := ComputePSNRAndSSIM(base, inv)
		if psnr > 15.0 {
			t.Fatalf("inverted PSNR = %.3f dB, expected <= 15 dB", psnr)
		}
		if ssim > 0.35 {
			t.Fatalf("inverted SSIM = %.4f, expected <= 0.35", ssim)
		}
	})

	t.Run("mismatched dimensions resized cleanly", func(t *testing.T) {
		// Slightly different dimensions (as commonly happens after PDF rendering).
		slightlyDifferent := makePatternTestImage(99, 78)
		psnr, ssim := ComputePSNRAndSSIM(base, slightlyDifferent)
		if math.IsNaN(psnr) || math.IsInf(psnr, 0) || psnr < 22.0 {
			t.Fatalf("mismatched-size PSNR = %.3f dB, expected finite >= 22 dB", psnr)
		}
		if math.IsNaN(ssim) || math.IsInf(ssim, 0) || ssim < 0.90 || ssim > 1.0 {
			t.Fatalf("mismatched-size SSIM = %.4f, expected in [0.90, 1.0]", ssim)
		}
	})

	t.Run("non-zero origin subimage and nil handling", func(t *testing.T) {
		sub := base.SubImage(image.Rect(10, 10, 50, 50))
		psnr, ssim := ComputePSNRAndSSIM(sub, sub)
		if psnr != 100.0 || math.Abs(ssim-1.0) > 1e-9 {
			t.Fatalf("subimage identical = (%.4f, %.6f), want (100, 1)", psnr, ssim)
		}
		pNil, sNil := ComputePSNRAndSSIM(nil, base)
		if pNil != 0 || sNil != 0 {
			t.Fatalf("nil image = (%.4f, %.4f), want (0, 0)", pNil, sNil)
		}
	})
}

// mockBenchOCR returns deterministic structured OCRLayoutWords per benchmark
// case without invoking Tesseract, making the smoke test race-safe and fast.
type mockBenchOCR struct {
	mu      sync.Mutex
	calls   int
	layouts [][]gopdf.OCRLayoutWord
}

func (m *mockBenchOCR) Recognize(img image.Image) ([]gopdf.OCRWord, error) {
	lay, err := m.RecognizeLayout(img)
	if err != nil {
		return nil, err
	}
	out := make([]gopdf.OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

func (m *mockBenchOCR) RecognizeLayout(img image.Image) (gopdf.OCRPageLayout, error) {
	return m.RecognizeLayoutContext(context.Background(), img)
}

func (m *mockBenchOCR) RecognizeLayoutContext(ctx context.Context, img image.Image) (gopdf.OCRPageLayout, error) {
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	b := img.Bounds()
	// Ignore narrow auxiliary crops (e.g. dark banner or vertical margin passes).
	if b.Dx() < 200 || b.Dy() < 200 {
		return gopdf.OCRPageLayout{}, nil
	}
	m.mu.Lock()
	idx := m.calls
	m.calls++
	m.mu.Unlock()
	if idx >= len(m.layouts) {
		idx = len(m.layouts) - 1
	}
	cp := make([]gopdf.OCRLayoutWord, len(m.layouts[idx]))
	copy(cp, m.layouts[idx])
	return gopdf.OCRPageLayout{Words: cp}, nil
}

// buildSmokeCase draws crisp ink rectangles matching words onto a compact
// 200-DPI bitmap (so effDPI >= 190 avoids upscaling under -race) and packs it
// into a scanned PDF.
func buildSmokeCase(t *testing.T, name string, bg, ink color.NRGBA, lines []string, table [][]string) (benchCaseSpec, []gopdf.OCRLayoutWord) {
	t.Helper()
	const (
		imgW = 280
		imgH = 260
		dpi  = 200.0
	)
	ps := gopdf.PageSize{W: float64(imgW) * 72.0 / dpi, H: float64(imgH) * 72.0 / dpi}
	img := image.NewNRGBA(image.Rect(0, 0, imgW, imgH))
	for y := 0; y < imgH; y++ {
		off := y * img.Stride
		for x := 0; x < imgW; x++ {
			img.Pix[off+x*4+0] = bg.R
			img.Pix[off+x*4+1] = bg.G
			img.Pix[off+x*4+2] = bg.B
			img.Pix[off+x*4+3] = 255
		}
	}
	drawBox := func(x0, y0, w, h int, col color.NRGBA) {
		for y := y0; y < y0+h && y < imgH; y++ {
			if y < 0 {
				continue
			}
			for x := x0; x < x0+w && x < imgW; x++ {
				if x >= 0 {
					img.SetNRGBA(x, y, col)
				}
			}
		}
	}

	var words []gopdf.OCRLayoutWord
	var truthLines []string
	curY := 24

	for lIdx, line := range lines {
		truthLines = append(truthLines, line)
		x := 20
		for wIdx, tok := range strings.Fields(line) {
			ww := maxInt(16, len(tok)*8)
			wh := 14
			if x > 20 && x+ww > imgW-16 {
				x = 20
				curY += 22
			}
			drawBox(x, curY, ww, wh, ink)
			words = append(words, gopdf.OCRLayoutWord{
				OCRWord: gopdf.OCRWord{
					Text:       tok,
					X:          x,
					Y:          curY,
					W:          ww,
					H:          wh,
					Confidence: 0.98,
				},
				Block:     lIdx + 1,
				Paragraph: 1,
				Line:      1,
				WordNum:   wIdx + 1,
			})
			x += ww + 8
		}
		curY += 26
	}

	var expectedTables [][][]string
	if len(table) > 0 {
		expectedTables = [][][]string{table}
		tblX := 16
		tblY := curY + 6
		colW := 82
		rowH := 28
		totalW := colW * len(table[0])
		totalH := rowH * len(table)
		ruleCol := color.NRGBA{40, 50, 65, 255}
		for r := 0; r <= len(table); r++ {
			drawBox(tblX, tblY+r*rowH, totalW, 2, ruleCol)
		}
		for c := 0; c <= len(table[0]); c++ {
			drawBox(tblX+c*colW, tblY, 2, totalH, ruleCol)
		}
		for r, row := range table {
			truthLines = append(truthLines, strings.Join(row, " "))
			for c, cell := range row {
				cx := tblX + c*colW + 6
				cy := tblY + r*rowH + 7
				for wi, tok := range strings.Fields(cell) {
					ww := maxInt(12, len(tok)*6)
					wh := 12
					drawBox(cx, cy, ww, wh, ink)
					words = append(words, gopdf.OCRLayoutWord{
						OCRWord: gopdf.OCRWord{
							Text:       tok,
							X:          cx,
							Y:          cy,
							W:          ww,
							H:          wh,
							Confidence: 0.98,
						},
						Block:     len(lines) + 1,
						Paragraph: r + 1,
						Line:      c + 1,
						WordNum:   wi + 1,
					})
					cx += ww + 4
				}
			}
		}
	}

	pdfBytes, err := wrapImageInScannedPDF(img, ps)
	if err != nil {
		t.Fatalf("wrapImageInScannedPDF(%s): %v", name, err)
	}
	return benchCaseSpec{
		Name:           name,
		PDFBytes:       pdfBytes,
		GroundTruth:    strings.Join(truthLines, "\n"),
		ExpectedTables: expectedTables,
	}, words
}

func TestBuildSyntheticBenchCasesBitmap(t *testing.T) {
	// Verify the built-in 5-case synthetic suite renders cleanly via pure-Go
	// bitmaps (no pdftoppm required) with readable PDF structure and metadata.
	cases, err := buildSyntheticBenchCases(context.Background(), 48, "")
	if err != nil {
		t.Fatalf("buildSyntheticBenchCases: %v", err)
	}
	wantNames := []string{
		"Clean Invoice",
		"Two-Column Article",
		"Ruled Financial Table",
		"Bitonal Fax Scan",
		"Dark-Mode Slide",
	}
	if len(cases) != len(wantNames) {
		t.Fatalf("got %d cases, want %d", len(cases), len(wantNames))
	}
	for i, c := range cases {
		if c.Name != wantNames[i] {
			t.Errorf("case[%d].Name = %q, want %q", i, c.Name, wantNames[i])
		}
		if strings.TrimSpace(c.GroundTruth) == "" {
			t.Errorf("case %q has empty GroundTruth", c.Name)
		}
		r, err := gopdf.NewReader(c.PDFBytes)
		if err != nil || r.NumPages() != 1 {
			t.Fatalf("case %q invalid scanned PDF: pages=%d err=%v", c.Name, r.NumPages(), err)
		}
		if c.Name == "Ruled Financial Table" && len(c.ExpectedTables) != 1 {
			t.Errorf("Ruled Financial Table missing ExpectedTables")
		}
	}
}

func TestRunBenchCasesSyntheticSmoke(t *testing.T) {
	start := time.Now()

	white := color.NRGBA{255, 255, 255, 255}
	black := color.NRGBA{15, 15, 15, 255}
	darkBG := color.NRGBA{18, 24, 38, 255}
	pureBlack := color.NRGBA{0, 0, 0, 255}

	finTable := [][]string{
		{"Region", "Revenue", "Growth"},
		{"Americas", "$1,680K", "+18%"},
		{"Europe", "$1,125K", "+15%"},
		{"Total", "$2,805K", "+17%"},
	}

	c1, w1 := buildSmokeCase(t, "Clean Invoice", white, black, []string{
		"ACME CLOUD SYSTEMS",
		"INVOICE INV-2026-0418",
		"Total Due: $5,238.00",
	}, nil)
	c2, w2 := buildSmokeCase(t, "Two-Column Article", white, black, []string{
		"LOCAL DOCUMENT PROCESSING",
		"Deterministic pure Go layout.",
		"Quality verification harness.",
	}, nil)
	c3, w3 := buildSmokeCase(t, "Ruled Financial Table", white, black, []string{
		"QUARTERLY REVENUE",
	}, finTable)
	c4, w4 := buildSmokeCase(t, "Bitonal Fax Scan", white, pureBlack, []string{
		"FAX TRANSMISSION PAGE 1",
		"MEMORANDUM AUDIT SCHEDULE",
	}, nil)
	c5, w5 := buildSmokeCase(t, "Dark-Mode Slide", darkBG, white, []string{
		"LOCAL INTELLIGENCE",
		"Zero-Cloud PDF Architecture",
	}, nil)

	cases := []benchCaseSpec{c1, c2, c3, c4, c5}
	mockOCR := &mockBenchOCR{layouts: [][]gopdf.OCRLayoutWord{w1, w2, w3, w4, w5}}

	cfg := benchRunConfig{
		OCR:           mockOCR,
		OCRBackend:    "mock",
		Mode:          gopdf.ConvertEditable,
		ModeName:      "editable",
		DPI:           200,
		NoVisual:      true,
		AllowPdftoppm: false,
		configureOpts: func(opts *gopdf.ScanConvertOptions) {
			// Skip heavy optional passes and system font parsing so the 5-case
			// smoke test runs fast (< 2s) even with -race enabled.
			opts.NoDeskew = true
			opts.NoAutoRotate = true
			opts.NoEmbedFonts = true
			opts.NoVerticalMargins = true
			opts.NoStripWatermarks = true
			opts.NoDetectBarcodes = true
			opts.NoDetectMath = true
			opts.NoDetectFootnotes = true
			opts.NoTextDecorations = true
			opts.NoBitonalCCITT = true
		},
	}

	summary := runBenchCases(context.Background(), cases, cfg)
	elapsed := time.Since(start)

	if summary.OCRBackend != "mock" || summary.Mode != "editable" {
		t.Fatalf("unexpected summary header: backend=%q mode=%q", summary.OCRBackend, summary.Mode)
	}
	if summary.TotalPages != 5 {
		t.Fatalf("TotalPages = %d, want 5", summary.TotalPages)
	}
	if summary.PagesPerSec <= 0 {
		t.Fatalf("PagesPerSec = %.4f, want > 0", summary.PagesPerSec)
	}
	if summary.MeanCompression <= 0 {
		t.Fatalf("MeanCompression = %.4f, want > 0", summary.MeanCompression)
	}
	if len(summary.Cases) != 5 {
		t.Fatalf("len(Cases) = %d, want 5", len(summary.Cases))
	}

	var sawTable bool
	for _, c := range summary.Cases {
		if c.Error != "" {
			t.Fatalf("case %q failed: %s", c.Name, c.Error)
		}
		if !c.Verified {
			t.Errorf("case %q: Verified=false, want true", c.Name)
		}
		if c.Pages != 1 {
			t.Errorf("case %q: Pages=%d, want 1", c.Name, c.Pages)
		}
		if c.InputBytes <= 0 || c.OutputBytes <= 0 || c.CompressionRatio <= 0 {
			t.Errorf("case %q: invalid byte stats in=%d out=%d ratio=%.4f", c.Name, c.InputBytes, c.OutputBytes, c.CompressionRatio)
		}
		if c.CER > 0.10 || c.WER > 0.10 {
			t.Errorf("case %q: high error rate with mock OCR: CER=%.4f WER=%.4f", c.Name, c.CER, c.WER)
		}
		if c.Name == "Ruled Financial Table" {
			sawTable = true
			if c.TableF1 < 0.80 {
				t.Errorf("Ruled Financial Table: TableF1=%.4f, want >= 0.80", c.TableF1)
			}
		}
	}
	if !sawTable {
		t.Fatalf("missing Ruled Financial Table case in summary")
	}

	// Verify JSON serialization round-trip.
	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("json.Marshal(summary): %v", err)
	}
	var decoded BenchSummary
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(summary): %v", err)
	}
	if decoded.TotalPages != 5 || len(decoded.Cases) != 5 {
		t.Fatalf("JSON round-trip mismatch: %+v", decoded)
	}

	// Verify Markdown table formatting.
	tblStr := formatBenchTable(summary, cfg)
	for _, wantSub := range []string{
		"Clean Invoice",
		"Two-Column Article",
		"Ruled Financial Table",
		"Bitonal Fax Scan",
		"Dark-Mode Slide",
		"SUMMARY (5 cases)",
		"5/5 PASS",
	} {
		if !strings.Contains(tblStr, wantSub) {
			t.Errorf("formatted benchmark table missing %q:\n%s", wantSub, tblStr)
		}
	}

	t.Logf("5-case mock synthetic smoke test completed in %s (MeanCER=%.4f MeanWER=%.4f)\n%s",
		elapsed.Round(time.Millisecond), summary.MeanCER, summary.MeanWER, tblStr)
}

func TestFlagParsersAndHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-h"}, &stdout, &stderr); code != 0 {
		t.Fatalf("-h exited with %d, want 0", code)
	}
	if !strings.Contains(stderr.String(), "-no-visual") || !strings.Contains(stderr.String(), "-backdrop-dpi") {
		t.Fatalf("help output missing expected flags:\n%s", stderr.String())
	}

	for _, tc := range []struct {
		in   string
		want gopdf.PDFAConformance
	}{
		{"", ""},
		{"2b", gopdf.PDFA2b},
		{"2U", gopdf.PDFA2u},
		{"3b", gopdf.PDFAConformance("3B")},
		{"3u", gopdf.PDFAConformance("3U")},
	} {
		got, err := parsePDFA(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parsePDFA(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	if _, err := parsePDFA("1a"); err == nil {
		t.Errorf("parsePDFA(\"1a\") unexpectedly succeeded")
	}

	for _, tc := range []struct {
		in   string
		want gopdf.ConvertMode
	}{
		{"editable", gopdf.ConvertEditable},
		{"searchable", gopdf.ConvertSearchable},
		{"rebuild", gopdf.ConvertRebuild},
	} {
		got, _, err := parseMode(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseMode(%q) = (%v, %v), want (%v, nil)", tc.in, got, err, tc.want)
		}
	}
	if _, _, err := parseMode("bogus"); err == nil {
		t.Errorf("parseMode(\"bogus\") unexpectedly succeeded")
	}
}
