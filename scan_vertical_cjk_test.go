package gopdf

import (
	"context"
	"image"
	"image/color"
	"math"
	"testing"
)

func makeAnalyzedCJKWord(txt string, x, y, w, h int) analyzedWord {
	return analyzedWord{
		raw: OCRLayoutWord{
			OCRWord: OCRWord{Text: txt, X: x, Y: y, W: w, H: h, Confidence: 0.95},
		},
		text:  txt,
		inkX0: x,
		inkY0: y,
		inkX1: x + w - 1,
		inkY1: y + h - 1,
		fg:    Black,
	}
}

func TestDetectAndBuildVerticalCJKColumns(t *testing.T) {
	t.Run("VerticalTategakiColumnsRightToLeft", func(t *testing.T) {
		// 3 vertical columns ordered right-to-left:
		// Col 1 (rightmost, x=400): 吾 輩 は 猫
		// Col 2 (middle,    x=320): 名 前 は ま
		// Col 3 (leftmost,  x=240): だ 無 い 。
		// Each glyph 24x24, vertical gap 6px (pitch 30px), horizontal column gap 56px!
		colChars := []struct {
			x     int
			chars []string
		}{
			{400, []string{"吾", "輩", "は", "猫"}},
			{320, []string{"名", "前", "は", "ま"}},
			{240, []string{"だ", "無", "い", "。"}},
		}
		// Feed in scrambled order to verify buildVerticalCJKColumns sorts R->L and T->B.
		var words []analyzedWord
		for ci := len(colChars) - 1; ci >= 0; ci-- {
			col := colChars[ci]
			for ri := len(col.chars) - 1; ri >= 0; ri-- {
				words = append(words, makeAnalyzedCJKWord(col.chars[ri], col.x, 40+ri*30, 24, 24))
			}
		}

		if !detectVerticalCJKLayout(words) {
			t.Fatal("expected detectVerticalCJKLayout == true for tategaki columns")
		}

		cols := buildVerticalCJKColumns(words, 0.5, 0.5)
		if len(cols) != 3 {
			t.Fatalf("got %d vertical columns, want 3", len(cols))
		}
		plan := pageLayoutPlan{paragraphs: cols}
		blocks, _, _ := plan.toProgrammatic()
		if len(blocks) != 3 {
			t.Fatalf("got %d programmatic blocks, want 3", len(blocks))
		}
		wantTexts := []string{"吾輩は猫", "名前はま", "だ無い。"}
		for i, want := range wantTexts {
			if blocks[i].Text != want {
				t.Errorf("column %d text = %q, want %q", i, blocks[i].Text, want)
			}
		}
		// Confirm strictly right-to-left X ordering across columns.
		if !(cols[0].xPt > cols[1].xPt && cols[1].xPt > cols[2].xPt) {
			t.Errorf("columns not ordered right-to-left: xPt = [%.1f, %.1f, %.1f]",
				cols[0].xPt, cols[1].xPt, cols[2].xPt)
		}
	})

	t.Run("RejectsHorizontalCJKAndLatinPages", func(t *testing.T) {
		// Horizontal CJK (yokogaki): 3 rows, 4 chars per row, tight horizontal gap (4px), wide vertical leading (28px).
		var horizCJK []analyzedWord
		rows := [][]string{
			{"東", "京", "都", "庁"},
			{"大", "阪", "府", "庁"},
			{"京", "都", "府", "庁"},
		}
		for ri, row := range rows {
			for ci, ch := range row {
				horizCJK = append(horizCJK, makeAnalyzedCJKWord(ch, 50+ci*28, 60+ri*52, 24, 24))
			}
		}
		if detectVerticalCJKLayout(horizCJK) {
			t.Error("horizontal CJK page falsely detected as vertical tategaki")
		}

		// Vertical-stacked English table column (CJK fraction = 0 < 0.45).
		var latinCol []analyzedWord
		for i, w := range []string{"Alpha", "Beta", "Gamma", "Delta"} {
			latinCol = append(latinCol, makeAnalyzedCJKWord(w, 100, 40+i*24, 48, 18))
		}
		if detectVerticalCJKLayout(latinCol) {
			t.Error("Latin vertical column falsely detected as vertical CJK")
		}
	})

	t.Run("DetectsMultiCharTallVerticalTokens", func(t *testing.T) {
		words := []analyzedWord{
			makeAnalyzedCJKWord("日本語縦書", 420, 40, 24, 130),
			makeAnalyzedCJKWord("レイアウト", 350, 40, 24, 130),
			makeAnalyzedCJKWord("自動認識", 280, 40, 24, 105),
		}
		if !detectVerticalCJKLayout(words) {
			t.Fatal("expected tall multi-char vertical CJK tokens to be detected as vertical CJK")
		}
		cols := buildVerticalCJKColumns(words, 1.0, 1.0)
		if len(cols) != 3 {
			t.Fatalf("got %d columns, want 3", len(cols))
		}
		blocks, _, _ := pageLayoutPlan{paragraphs: cols}.toProgrammatic()
		if blocks[0].Text != "日本語縦書" || blocks[1].Text != "レイアウト" || blocks[2].Text != "自動認識" {
			t.Errorf("unexpected column texts: %+v", blocks)
		}
	})
}

type mockDiagonalOCR struct {
	calls int
	fn    func(img image.Image, psm int) ([]OCRWord, error)
}

func (m *mockDiagonalOCR) Recognize(img image.Image) ([]OCRWord, error) {
	return m.RecognizeCropContext(context.Background(), img, 7)
}

func (m *mockDiagonalOCR) RecognizeCropContext(ctx context.Context, img image.Image, psm int) ([]OCRWord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.calls++
	if m.fn != nil {
		return m.fn(img, psm)
	}
	return nil, nil
}

// paintRotatedGlyphRun draws a synthetic multi-character block-letter sequence
// centered at (cx, cy) angled at mathematical angleDeg (+45 = bottom-left to
// top-right, -35 = top-left to bottom-right) onto dst.
func paintRotatedGlyphRun(dst *image.NRGBA, cx, cy, angleDeg float64, numGlyphs, glyphW, glyphH, gap int, c color.NRGBA) {
	totalW := numGlyphs*glyphW + (numGlyphs-1)*gap
	rad := -angleDeg * math.Pi / 180.0 // image-space angle (+y down)
	cs, sn := math.Cos(rad), math.Sin(rad)
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()

	// Paint synthetic glyphs ('H'/'E'-like hollow strokes, not solid blocks, so
	// fill density matches real typography ~30-45%).
	for g := 0; g < numGlyphs; g++ {
		gx0 := -float64(totalW)/2 + float64(g*(glyphW+gap))
		for ly := 0; ly < glyphH; ly++ {
			for lx := 0; lx < glyphW; lx++ {
				// Hollow rectangular glyph frame + middle crossbar.
				isStroke := lx < 3 || lx >= glyphW-3 || ly < 3 || ly >= glyphH-3 || (ly >= glyphH/2-1 && ly <= glyphH/2+1)
				if !isStroke {
					continue
				}
				u := gx0 + float64(lx)
				v := float64(ly) - float64(glyphH)/2
				px := int(math.Round(cx + u*cs - v*sn))
				py := int(math.Round(cy + u*sn + v*cs))
				if px >= 0 && px < w && py >= 0 && py < h {
					dst.SetNRGBA(px, py, c)
				}
			}
		}
	}
}

func TestDetectDiagonalTextContext(t *testing.T) {
	const w, h = 440, 360
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 250, 250, 250, 255
	}

	// Paint a horizontal body-text word at top that is already in existingWords
	// (must be masked out and never picked up as diagonal!).
	paintRotatedGlyphRun(img, 180, 45, 0, 6, 14, 18, 4, color.NRGBA{20, 20, 20, 255})
	existing := []analyzedWord{
		makeAnalyzedCJKWord("HEADER", 120, 30, 120, 30),
	}

	// Paint a +40 deg (bottom-left to top-right) diagonal stamp ("DRAFT").
	paintRotatedGlyphRun(img, 220, 195, 40.0, 7, 14, 20, 5, color.NRGBA{30, 30, 30, 255})

	var rotatedCrops []*image.NRGBA
	mock := &mockDiagonalOCR{
		fn: func(crop image.Image, psm int) ([]OCRWord, error) {
			nrgba := toNRGBA(crop)
			rotatedCrops = append(rotatedCrops, nrgba)
			cb := nrgba.Bounds()
			return []OCRWord{{
				Text:       "CONFIDENTIAL",
				X:          10,
				Y:          10,
				W:          cb.Dx() - 20,
				H:          20,
				Confidence: 0.91,
			}}, nil
		},
	}

	items := detectDiagonalTextContext(context.Background(), img, existing, mock, 440, 360, 0.40)
	if len(items) != 1 {
		t.Fatalf("expected 1 diagonal text item, got %d: %+v", len(items), items)
	}
	got := items[0]
	if got.Text != "CONFIDENTIAL" {
		t.Errorf("Text = %q, want CONFIDENTIAL", got.Text)
	}
	if math.Abs(got.AngleDeg-40.0) > 6.0 {
		t.Errorf("AngleDeg = %.1f, want ~40.0 (±6 deg)", got.AngleDeg)
	}
	if got.Confidence < 0.90 || got.FontSize <= 0 || got.W <= 30 || got.H <= 30 {
		t.Errorf("unexpected diagonal item geometry/meta: %+v", got)
	}
	// Verify the rotated crop sent to OCR is actually wider than it is tall (upright horizontal!).
	if len(rotatedCrops) != 1 {
		t.Fatalf("expected 1 crop sent to OCR, got %d", len(rotatedCrops))
	}
	rb := rotatedCrops[0].Bounds()
	if rb.Dx() <= rb.Dy() {
		t.Errorf("expected rotated upright crop to be horizontal (W > H), got %dx%d", rb.Dx(), rb.Dy())
	}

	// Test negative angle (-35 deg, top-left to bottom-right) as well!
	imgNeg := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(imgNeg.Pix); i += 4 {
		imgNeg.Pix[i], imgNeg.Pix[i+1], imgNeg.Pix[i+2], imgNeg.Pix[i+3] = 250, 250, 250, 255
	}
	paintRotatedGlyphRun(imgNeg, 220, 180, -35.0, 6, 14, 20, 5, color.NRGBA{25, 25, 25, 255})
	mockNeg := &mockDiagonalOCR{
		fn: func(crop image.Image, psm int) ([]OCRWord, error) {
			return []OCRWord{{Text: "SAMPLE", X: 8, Y: 8, W: 80, H: 18, Confidence: 0.88}}, nil
		},
	}
	negItems := detectDiagonalTextContext(context.Background(), imgNeg, nil, mockNeg, 440, 360, 0.40)
	if len(negItems) != 1 {
		t.Fatalf("expected 1 negative-angle diagonal item, got %d", len(negItems))
	}
	if math.Abs(negItems[0].AngleDeg-(-35.0)) > 6.0 {
		t.Errorf("negative AngleDeg = %.1f, want ~-35.0 (±6 deg)", negItems[0].AngleDeg)
	}

	// Verify canceled context skips OCR immediately.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	mockCancel := &mockDiagonalOCR{
		fn: func(crop image.Image, psm int) ([]OCRWord, error) {
			return []OCRWord{{Text: "NOPE", Confidence: 0.99}}, nil
		},
	}
	if gotC := detectDiagonalTextContext(canceled, img, existing, mockCancel, 440, 360, 0.40); len(gotC) != 0 || mockCancel.calls != 0 {
		t.Errorf("canceled context should return empty with 0 OCR calls: len=%d calls=%d", len(gotC), mockCancel.calls)
	}
}
