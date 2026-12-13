package gopdf

import (
	"image"
	"image/color"
	"testing"
)

// TestMathClassifierLeavesProseOfAnyScript: Greek headings and paragraphs
// were tagged /Formula and exported as "$$ Ε\tau ή\sigma \iota \alpha $$",
// because only ASCII words counted as prose and every Greek letter as a
// math symbol.
func TestMathClassifierLeavesProseOfAnyScript(t *testing.T) {
	for _, s := range []string{
		"Ετήσια Έκθεση Εταιρείας",
		"Η εταιρεία παρουσίασε σημαντική αύξηση των πωλήσεων κατά το τελευταίο έτος.",
		"Годовой отчёт компании",
		"公司年度报告",
		"取締役会は計画を承認しました",
		"Sailing",
	} {
		if m, _ := classifyMathBlock(nil, ConvertedBlock{Text: s, Lines: 1}, s, 0, 0); m {
			t.Errorf("%q classified as a formula", s)
		}
	}
	for _, s := range []string{"E = mc²", "α + β = γ", "∑ x_i = n", "f(x) = sin(x) + cos(x)", "Δ ≈ 0"} {
		if m, _ := classifyMathBlock(nil, ConvertedBlock{Text: s, Lines: 1}, s, 0, 0); !m {
			t.Errorf("%q not classified as a formula", s)
		}
	}
}

// TestMathClassifierFractionBarNeedsMath: a heading whose underline (or a
// CJK character's horizontal strokes) looked like a fraction bar was a
// formula.
func TestMathClassifierFractionBarNeedsMath(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 400, 200))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	// Ink above and below a long bar: what detectStackedFractionBar looks for.
	for x := 60; x < 340; x++ {
		img.SetNRGBA(x, 100, color.NRGBA{0, 0, 0, 255})
		img.SetNRGBA(x, 101, color.NRGBA{0, 0, 0, 255})
	}
	for y := 70; y < 95; y++ {
		for x := 120; x < 280; x += 6 {
			img.SetNRGBA(x, y, color.NRGBA{0, 0, 0, 255})
			img.SetNRGBA(x, y+36, color.NRGBA{0, 0, 0, 255})
		}
	}
	blk := ConvertedBlock{X: 40, Y: 60, W: 280, H: 80, Lines: 2}
	for _, s := range []string{"公司年度报告", "Sailing", "Ετήσια Έκθεση"} {
		blk.Text = s
		if m, _ := classifyMathBlock(img, blk, s, 400, 200); m {
			t.Errorf("%q over a bar classified as a formula", s)
		}
	}
}
