package gopdf

import (
	"context"
	"image"
	"image/color"
	"strings"
	"testing"
)

// cropOCR is an engine that answers a crop with fixed words, records
// the crops and scripts it was given, and reads the whole page as empty.
type cropOCR struct {
	words   []OCRLayoutWord
	crops   int
	scripts []string
	script  string
}

func (c *cropOCR) Recognize(img image.Image) ([]OCRWord, error) { return nil, nil }

func (c *cropOCR) RecognizeLayoutContext(ctx context.Context, img image.Image) (OCRPageLayout, error) {
	c.crops++
	c.scripts = append(c.scripts, c.script)
	return OCRPageLayout{Words: c.words}, nil
}

func (c *cropOCR) WithScript(script string) OCREngine {
	c.script = script
	return c
}

// unreadTitlePage draws three body lines the main pass read and a large
// title it did not.
func unreadTitlePage() (*image.NRGBA, []OCRLayoutWord) {
	img := image.NewNRGBA(image.Rect(0, 0, 1200, 800))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	ink := func(x, y, w, h int) {
		for yy := y; yy < y+h; yy++ {
			for xx := x; xx < x+w; xx++ {
				if (xx/5)%2 == 0 {
					img.SetNRGBA(xx, yy, color.NRGBA{20, 20, 20, 255})
				}
			}
		}
	}
	// Title: three words, 60 px tall, no OCR words.
	for _, x := range []int{100, 300, 470} {
		ink(x, 100, 150, 60)
	}
	var read []OCRLayoutWord
	for li := 0; li < 3; li++ {
		y := 260 + li*60
		for wi := 0; wi < 5; wi++ {
			x := 100 + wi*130
			ink(x, y, 110, 30)
			read = append(read, OCRLayoutWord{OCRWord: OCRWord{Text: "حققت", X: x, Y: y, W: 110, H: 30, Confidence: 0.95}, Block: 1, Paragraph: 1, Line: li + 1})
		}
	}
	return img, read
}

// TestRecoverUnreadTextLines: tesseract left an Arabic title out of its
// page layout; the line is read again on its own, with the page's
// script, and its words are placed back on the page.
func TestRecoverUnreadTextLines(t *testing.T) {
	img, read := unreadTitlePage()
	// The crop is padded: its words sit at the pad offset.
	eng := &cropOCR{words: []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "التقرير", X: 40, Y: 40, W: 150, H: 60, Confidence: 0.93}, Block: 1, Paragraph: 1, Line: 1},
		{OCRWord: OCRWord{Text: "السنوي", X: 240, Y: 40, W: 150, H: 60, Confidence: 0.92}, Block: 1, Paragraph: 1, Line: 1},
	}}
	out := recoverUnreadTextLines(context.Background(), img, 300, [3]uint8{255, 255, 255}, eng, read)
	if eng.crops != 1 {
		t.Fatalf("read %d crops, want 1 (the title)", eng.crops)
	}
	if eng.scripts[0] != "Arabic" {
		t.Errorf("crop read with script %q, want Arabic", eng.scripts[0])
	}
	added := out[len(read):]
	if len(added) != 2 {
		t.Fatalf("recovered %d words, want 2", len(added))
	}
	for _, w := range added {
		if w.Y < 80 || w.Y+w.H > 180 || w.X < 60 || w.X > 700 {
			t.Errorf("%q placed at (%d,%d %dx%d), not on the title", w.Text, w.X, w.Y, w.W, w.H)
		}
		if w.Block < 1000 || w.Line == 0 {
			t.Errorf("%q has layout ids %d/%d/%d", w.Text, w.Block, w.Paragraph, w.Line)
		}
	}
}

// TestRecoverUnreadTextLinesKeepsReadingsItShould: a crop read with low
// confidence adds nothing; a solid block is not text; ink beside words
// already read on the same line is not read again.
func TestRecoverUnreadTextLinesKeepsReadingsItShould(t *testing.T) {
	img, read := unreadTitlePage()
	weak := &cropOCR{words: []OCRLayoutWord{{OCRWord: OCRWord{Text: "xq", X: 40, Y: 40, W: 150, H: 60, Confidence: 0.3}}}}
	if out := recoverUnreadTextLines(context.Background(), img, 300, [3]uint8{255, 255, 255}, weak, read); len(out) != len(read) {
		t.Errorf("weak reading added %d words", len(out)-len(read))
	}

	img = image.NewNRGBA(image.Rect(0, 0, 1200, 800))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	for y := 100; y < 160; y++ {
		for x := 100; x < 700; x++ {
			img.SetNRGBA(x, y, color.NRGBA{20, 20, 20, 255})
		}
	}
	// A line read in part: ink past its last word box.
	for y := 260; y < 290; y++ {
		for x := 100; x < 1000; x++ {
			if (x/5)%2 == 0 {
				img.SetNRGBA(x, y, color.NRGBA{20, 20, 20, 255})
			}
		}
	}
	read = read[:0]
	for wi := 0; wi < 4; wi++ {
		read = append(read, OCRLayoutWord{OCRWord: OCRWord{Text: "word", X: 100 + wi*130, Y: 260, W: 110, H: 30, Confidence: 0.95}, Block: 1, Paragraph: 1, Line: 1})
	}
	eng := &cropOCR{words: []OCRLayoutWord{{OCRWord: OCRWord{Text: "again", X: 40, Y: 40, W: 150, H: 30, Confidence: 0.95}}}}
	recoverUnreadTextLines(context.Background(), img, 300, [3]uint8{255, 255, 255}, eng, read)
	if eng.crops != 0 {
		t.Errorf("read %d crops of a solid block and a partly read line, want 0", eng.crops)
	}
}

func TestDominantWordScript(t *testing.T) {
	ws := func(s string) []OCRLayoutWord {
		var out []OCRLayoutWord
		for _, f := range strings.Fields(s) {
			out = append(out, OCRLayoutWord{OCRWord: OCRWord{Text: f}})
		}
		return out
	}
	for _, tc := range []struct{ text, want string }{
		{"حققت الشركة خلال 2025", "Arabic"},
		{"公司年度报告 董事会", "Han"},
		{"会社の年次報告書", "Japanese"},
		{"회사 연례 보고서", "Korean"},
		{"Годовой отчёт", "Cyrillic"},
		{"Der Vorstand hat", "Latin"},
		{"Total Sum Итого Сумма", ""},
		{"123 456", ""},
	} {
		if got := dominantWordScript(ws(tc.text)); got != tc.want {
			t.Errorf("dominantWordScript(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}
