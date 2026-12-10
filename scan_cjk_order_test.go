package gopdf

import (
	"context"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestLineSplitsOnlyAtBlankGaps: tesseract placed "增长" in a 6-pixel box
// past the comma it follows, leaving a wide gap between word boxes over
// characters that are printed there. The line was cut in two at that gap
// and its halves read as side by side blocks, out of order. A gap that
// holds ink keeps the line whole; a blank gutter still splits it.
func TestLineSplitsOnlyAtBlankGaps(t *testing.T) {
	build := func(inkGap bool) []string {
		img := image.NewNRGBA(image.Rect(0, 0, 1400, 300))
		for i := range img.Pix {
			img.Pix[i] = 255
		}
		ink := func(x, y, w, h int) {
			for yy := y; yy < y+h; yy++ {
				for xx := x; xx < x+w; xx++ {
					if (xx+yy)%3 != 0 {
						img.SetNRGBA(xx, yy, color.NRGBA{10, 10, 10, 255})
					}
				}
			}
		}
		var ws []OCRLayoutWord
		for i, s := range []string{"在过去", "的一年", "公司的"} {
			x := 100 + i*130
			ink(x, 100, 120, 50)
			ws = append(ws, OCRLayoutWord{OCRWord: OCRWord{Text: s, X: x, Y: 100, W: 120, H: 50, Confidence: 0.95}, Block: 1, Paragraph: 1, Line: 1})
		}
		if inkGap {
			// Characters printed in the gap, under no word box but the
			// sliver one tesseract reported at its end.
			for x := 500; x < 800; x += 60 {
				ink(x, 100, 50, 50)
			}
		}
		for i, s := range []string{"增长并在", "上海和深"} {
			x := 820 + i*130
			ink(x, 100, 120, 50)
			ws = append(ws, OCRLayoutWord{OCRWord: OCRWord{Text: s, X: x, Y: 100, W: 120, H: 50, Confidence: 0.95}, Block: 1, Paragraph: 1, Line: 1})
		}
		sl := detectStructuralLines(img, estimatePaperBackground(img))
		an := analyzeOCRWords(img, ws, sl, 0.25)
		var got []string
		for _, l := range groupWordsIntoLinesOnImage(img, an, sl, 0.24, 0.24) {
			got = append(got, strings.ReplaceAll(linePlainText(l), " ", ""))
		}
		return got
	}
	if got := build(true); len(got) != 1 {
		t.Errorf("printed gap: lines = %q, want one line", got)
	}
	if got := build(false); len(got) != 2 {
		t.Errorf("blank gutter: lines = %q, want two lines", got)
	}
}

// TestOverwideLineShrinksToItsBox: a CJK line set at the scan's size
// came out wider than the scan, and its end ran off the page, where
// Poppler drops it ("开设了新" read "开设").
func TestOverwideLineShrinksToItsBox(t *testing.T) {
	pdftotext, err := exec.LookPath("pdftotext")
	if err != nil {
		t.Skip("pdftotext not installed")
	}
	lines := []string{"董事会批准了未来三年的发展计划重点是员工培训和提高客户服务", "股东大会于上午在北京总部举行会议讨论公司明年的发展方向"}
	var words []OCRLayoutWord
	for li, l := range lines {
		x := 60
		for ci, r := range []rune(l) {
			words = append(words, OCRLayoutWord{OCRWord: OCRWord{Text: string(r), X: x, Y: 100 + li*60, W: 26, H: 26, Confidence: 0.96}, Block: 1, Paragraph: 1 + li, Line: 1, WordNum: ci + 1})
			x += 27
		}
	}
	img := makeCleanWordCanvas(900, 1200, words)
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)
	out, _, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		OCR: &e2eStaticOCR{refW: 900, refH: 1200, words: words}, Language: "zh",
		NoAutoRotate: true, NoDeskew: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "zh.pdf")
	if err := os.WriteFile(p, out, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := exec.Command(pdftotext, "-enc", "UTF-8", p, "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(got)), "")
	for _, l := range lines {
		if !strings.Contains(flat, l) {
			t.Errorf("pdftotext lost the end of %q: %q", l, flat)
		}
	}
}
