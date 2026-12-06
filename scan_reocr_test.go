package gopdf

import (
	"context"
	"image"
	"image/color"
	"sync"
	"testing"
)

type mockCropOCR struct {
	mu       sync.Mutex
	calls    []mockCropCall
	fn       func(img image.Image, psm int) ([]OCRWord, error)
	cancelAt int
	cancelFn context.CancelFunc
}

type mockCropCall struct {
	w, h int
	psm  int
}

func (m *mockCropOCR) Recognize(img image.Image) ([]OCRWord, error) {
	return m.RecognizeCropContext(context.Background(), img, 3)
}

func (m *mockCropOCR) RecognizeCropContext(ctx context.Context, img image.Image, psm int) ([]OCRWord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := img.Bounds()
	m.mu.Lock()
	m.calls = append(m.calls, mockCropCall{w: b.Dx(), h: b.Dy(), psm: psm})
	n := len(m.calls)
	m.mu.Unlock()
	if m.cancelAt > 0 && n == m.cancelAt && m.cancelFn != nil {
		m.cancelFn()
	}
	if m.fn != nil {
		return m.fn(img, psm)
	}
	return nil, nil
}

type mockPlainOnlyOCR struct {
	calls int
	words []OCRWord
}

func (m *mockPlainOnlyOCR) Recognize(img image.Image) ([]OCRWord, error) {
	m.calls++
	return m.words, nil
}

func makeSyntheticWordPage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = 245
		img.Pix[i+1] = 245
		img.Pix[i+2] = 245
		img.Pix[i+3] = 255
	}
	// Paint dark synthetic stroke blocks where test words live.
	paintBlock := func(x0, y0, bw, bh int) {
		for y := y0 + 2; y < y0+bh-2 && y < h; y++ {
			for x := x0 + 2; x < x0+bw-2 && x < w; x++ {
				if (x-x0)%4 < 2 {
					img.SetNRGBA(x, y, color.NRGBA{25, 25, 25, 255})
				}
			}
		}
	}
	paintBlock(20, 20, 40, 14)
	paintBlock(80, 20, 40, 14)
	paintBlock(140, 20, 40, 14)
	paintBlock(20, 60, 120, 16) // wide word -> PSM 7
	paintBlock(20, 100, 44, 16)
	return img
}

func TestReOCRWeakWordsSelectionOrderCapAndPSM(t *testing.T) {
	img := makeSyntheticWordPage(260, 160)
	words := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "SkipZero", X: 20, Y: 20, W: 40, H: 14, Confidence: 0.0}, Block: 1, Line: 1},
		{OCRWord: OCRWord{Text: "Strong", X: 80, Y: 20, W: 40, H: 14, Confidence: 0.90}, Block: 1, Line: 1},
		{OCRWord: OCRWord{Text: "WeakHigh", X: 140, Y: 20, W: 40, H: 14, Confidence: 0.55}, Block: 1, Line: 1},
		{OCRWord: OCRWord{Text: "WeakWideWordHere", X: 20, Y: 60, W: 120, H: 16, Confidence: 0.25}, Block: 1, Line: 2},
		{OCRWord: OCRWord{Text: "WeakMid", X: 20, Y: 100, W: 44, H: 16, Confidence: 0.40}, Block: 1, Line: 3},
	}
	origCopy := append([]OCRLayoutWord(nil), words...)

	// Cap at 2 crops: must pick lowest-confidence first (0.25 wide -> PSM 7, then 0.40 normal -> PSM 8).
	var seenPSM []int
	mock := &mockCropOCR{
		fn: func(crop image.Image, psm int) ([]OCRWord, error) {
			seenPSM = append(seenPSM, psm)
			if psm == 7 {
				return []OCRWord{{Text: "FixedWide", Confidence: 0.88}}, nil
			}
			return []OCRWord{{Text: "FixedMid", Confidence: 0.82}}, nil
		},
	}

	updated, improved := reOCRWeakWordsContext(context.Background(), mock, img, words, 0.65, 2)
	if improved != 2 {
		t.Fatalf("improved = %d, want 2", improved)
	}
	if len(seenPSM) != 2 || seenPSM[0] != 7 || seenPSM[1] != 8 {
		t.Fatalf("seenPSM = %v, want [7 8] (lowest-conf wide then mid-conf single word)", seenPSM)
	}
	// Verify upscaled + padded crop dimensions are significantly larger than original box.
	if mock.calls[1].w <= 44*2 || mock.calls[1].h <= 16*2 {
		t.Fatalf("expected upscaled+padded crop, got %dx%d", mock.calls[1].w, mock.calls[1].h)
	}
	// Verify mappings and preserved layout metadata.
	if updated[3].Text != "FixedWide" || updated[3].Confidence != 0.88 || updated[3].Line != 2 {
		t.Errorf("updated[3] = %+v", updated[3])
	}
	if updated[4].Text != "FixedMid" || updated[4].Confidence != 0.82 || updated[4].Line != 3 {
		t.Errorf("updated[4] = %+v", updated[4])
	}
	// Untouched words (0-conf, high-conf, and capped 3rd weak word) stay unchanged.
	if updated[0].Text != "SkipZero" || updated[1].Text != "Strong" || updated[2].Text != "WeakHigh" {
		t.Errorf("unexpected mutation of untouched words: %+v", updated[:3])
	}
	// Original slice must never be mutated.
	for i := range words {
		if words[i] != origCopy[i] {
			t.Fatalf("input slice mutated at %d: %+v != %+v", i, words[i], origCopy[i])
		}
	}
}

func TestReOCRWeakWordsAcceptanceRulesAndNoise(t *testing.T) {
	img := makeSyntheticWordPage(260, 160)
	words := []OCRLayoutWord{
		// Small gain (0.03 <= 0.05) on clean text -> MUST REJECT.
		{OCRWord: OCRWord{Text: "Clean", X: 20, Y: 20, W: 40, H: 14, Confidence: 0.50}},
		// Small gain (0.02) on noisy text -> clean text -> MUST ACCEPT.
		{OCRWord: OCRWord{Text: "|nv~ce", X: 80, Y: 20, W: 40, H: 14, Confidence: 0.45}},
		// Empty result -> MUST REJECT.
		{OCRWord: OCRWord{Text: "KeepMe", X: 140, Y: 20, W: 40, H: 14, Confidence: 0.30}},
		// Big gain (> 0.05) -> MUST ACCEPT.
		{OCRWord: OCRWord{Text: "Tota1", X: 20, Y: 100, W: 44, H: 16, Confidence: 0.40}},
	}

	// Order of execution by confidence: idx 2 (0.30), idx 3 (0.40), idx 1 (0.45), idx 0 (0.50).
	responses := [][]OCRWord{
		{{Text: "   ", Confidence: 0.99}},     // for idx 2: empty -> reject
		{{Text: "Total", Confidence: 0.91}},   // for idx 3: +0.51 -> accept
		{{Text: "Invoice", Confidence: 0.47}}, // for idx 1: noisy -> clean, +0.02 -> accept
		{{Text: "Cleaned", Confidence: 0.53}}, // for idx 0: clean -> clean, +0.03 <= 0.05 -> reject
	}
	callIdx := 0
	mock := &mockCropOCR{
		fn: func(crop image.Image, psm int) ([]OCRWord, error) {
			r := responses[callIdx]
			callIdx++
			return r, nil
		},
	}

	updated, improved := reOCRWeakWordsContext(context.Background(), mock, img, words, 0, 0)
	if improved != 2 {
		t.Fatalf("improved = %d, want 2", improved)
	}
	if updated[0].Text != "Clean" || updated[0].Confidence != 0.50 {
		t.Errorf("clean marginal gain should be rejected, got %+v", updated[0])
	}
	if updated[1].Text != "Invoice" || updated[1].Confidence != 0.47 {
		t.Errorf("noisy-to-clean improvement should be accepted, got %+v", updated[1])
	}
	if updated[2].Text != "KeepMe" {
		t.Errorf("empty re-OCR should keep original, got %+v", updated[2])
	}
	if updated[3].Text != "Total" || updated[3].Confidence != 0.91 {
		t.Errorf("strong confidence gain should be accepted, got %+v", updated[3])
	}
}

func TestReOCRWeakWordsFallbackAndCancel(t *testing.T) {
	img := makeSyntheticWordPage(260, 160)
	words := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "blurry", X: 20, Y: 20, W: 40, H: 14, Confidence: 0.42}},
		{OCRWord: OCRWord{Text: "second", X: 80, Y: 20, W: 40, H: 14, Confidence: 0.48}},
	}

	// Plain OCREngine (without OCRCropRecognizer) falls back to Recognize.
	plain := &mockPlainOnlyOCR{
		words: []OCRWord{{Text: "Sharp", Confidence: 0.89}},
	}
	updated, improved := reOCRWeakWordsContext(context.Background(), plain, img, words, 0.65, 10)
	if plain.calls != 2 || improved != 2 || updated[0].Text != "Sharp" {
		t.Fatalf("fallback failed: calls=%d improved=%d updated[0]=%+v", plain.calls, improved, updated[0])
	}

	// Pre-canceled context runs zero OCR calls.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	plain2 := &mockPlainOnlyOCR{words: []OCRWord{{Text: "Nope", Confidence: 0.99}}}
	_, imp2 := reOCRWeakWordsContext(canceled, plain2, img, words, 0.65, 10)
	if plain2.calls != 0 || imp2 != 0 {
		t.Fatalf("canceled context should skip OCR: calls=%d imp=%d", plain2.calls, imp2)
	}

	// Mid-flight cancel stops after first crop.
	ctxMid, cancelMid := context.WithCancel(context.Background())
	mockMid := &mockCropOCR{
		cancelAt: 1,
		cancelFn: cancelMid,
		fn: func(crop image.Image, psm int) ([]OCRWord, error) {
			return []OCRWord{{Text: "FirstOK", Confidence: 0.92}}, nil
		},
	}
	updMid, impMid := reOCRWeakWordsContext(ctxMid, mockMid, img, words, 0.65, 10)
	if len(mockMid.calls) != 1 || impMid != 1 || updMid[0].Text != "FirstOK" || updMid[1].Text != "second" {
		t.Fatalf("mid-flight cancel mismatch: calls=%d imp=%d words=%+v", len(mockMid.calls), impMid, updMid)
	}
}

func TestUpscaleBicubicAndSauvolaBinarize(t *testing.T) {
	// Build an uneven shadow-gradient crop with dark stroke in the shadowed left
	// half AND dark stroke in the bright right half.
	const w, h = 60, 24
	src := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			bg := uint8(115 + (x*130)/w) // 115 on left -> 245 on right
			v := bg
			// Vertical stroke in shadowed left half (x in 12..16, y in 5..19).
			if x >= 12 && x <= 16 && y >= 5 && y <= 19 {
				v = 40
			}
			// Vertical stroke in bright right half (x in 44..48, y in 5..19).
			if x >= 44 && x <= 48 && y >= 5 && y <= 19 {
				v = 55
			}
			src.SetNRGBA(x, y, color.NRGBA{v, v, v, 255})
		}
	}

	up := upscaleBicubicNRGBA(src, 2.0)
	if up.Bounds().Dx() != w*2 || up.Bounds().Dy() != h*2 {
		t.Fatalf("upscaled dims = %v, want %dx%d", up.Bounds(), w*2, h*2)
	}

	bin := sauvolaBinarizeNRGBA(up, 17, 0.22)
	// Both shadowed and bright strokes must become crisp black (< 25).
	if v := bin.NRGBAAt(14*2, 12*2).R; v > 25 {
		t.Errorf("shadowed stroke not binarized dark: got %d", v)
	}
	if v := bin.NRGBAAt(46*2, 12*2).R; v > 25 {
		t.Errorf("bright stroke not binarized dark: got %d", v)
	}
	// Both shadowed paper and bright paper must become crisp white (> 235).
	if v := bin.NRGBAAt(4*2, 12*2).R; v < 235 {
		t.Errorf("shadowed paper not binarized white: got %d", v)
	}
	if v := bin.NRGBAAt(56*2, 12*2).R; v < 235 {
		t.Errorf("bright paper not binarized white: got %d", v)
	}

	// Dark-background crop (light stroke on dark navy) should auto-invert cleanly.
	dark := image.NewNRGBA(image.Rect(0, 0, 48, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 48; x++ {
			if x >= 18 && x <= 26 && y >= 6 && y <= 18 {
				dark.SetNRGBA(x, y, color.NRGBA{235, 235, 235, 255})
			} else {
				dark.SetNRGBA(x, y, color.NRGBA{20, 30, 55, 255})
			}
		}
	}
	darkBin := sauvolaBinarizeNRGBA(dark, 11, 0.22)
	if v := darkBin.NRGBAAt(22, 12).R; v > 25 {
		t.Errorf("light-on-dark stroke should become dark ink, got %d", v)
	}
	if v := darkBin.NRGBAAt(4, 12).R; v < 235 {
		t.Errorf("light-on-dark background should become white paper, got %d", v)
	}
}
