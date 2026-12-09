package consensus

import (
	"testing"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

// A primary engine without layout IDs (a plain gopdf.OCREngine) merged with
// a secondary that has them used to produce a page where only the matched
// words carried Block/Paragraph/Line. The converter groups words by that key
// as soon as any word has one, so every ID-less word, from every line on the
// page, landed in the single line (0,0,0).
func TestReviewMergeNeverMixesWordsWithAndWithoutLayoutIDs(t *testing.T) {
	w := func(text string, x, y int) gopdf.OCRLayoutWord {
		return gopdf.OCRLayoutWord{OCRWord: gopdf.OCRWord{Text: text, X: x, Y: y, W: 60, H: 20, Confidence: 0.9}}
	}
	primary := gopdf.OCRPageLayout{Words: []gopdf.OCRLayoutWord{
		w("alpha", 10, 10), w("beta", 80, 10),
		w("gamma", 10, 60), w("delta", 80, 60),
	}}
	sec := w("alpha", 10, 10)
	sec.Block, sec.Paragraph, sec.Line, sec.WordNum = 1, 1, 1, 1
	// A second, secondary-only word far from everything, so the recovery
	// path is exercised too.
	rec := w("omega", 10, 200)
	rec.Block, rec.Paragraph, rec.Line, rec.WordNum = 2, 1, 1, 1
	secondary := gopdf.OCRPageLayout{Words: []gopdf.OCRLayoutWord{sec, rec}}

	for _, tc := range []struct {
		name string
		sec  gopdf.OCRPageLayout
	}{
		{"matched only", gopdf.OCRPageLayout{Words: []gopdf.OCRLayoutWord{sec}}},
		{"matched and recovered", secondary},
	} {
		out := mergeConsensusLayouts(primary, tc.sec, DefaultOptions(nil, nil))
		with, without := 0, 0
		lineY := make(map[[3]int]int)
		for _, ow := range out.Words {
			if hasLayoutID(ow) {
				with++
			} else {
				without++
			}
			k := [3]int{ow.Block, ow.Paragraph, ow.Line}
			if y, ok := lineY[k]; ok && y != ow.Y {
				t.Errorf("%s: words at y=%d and y=%d share line key %v", tc.name, y, ow.Y, k)
			}
			lineY[k] = ow.Y
		}
		if with > 0 && without > 0 {
			t.Errorf("%s: %d words with layout IDs and %d without", tc.name, with, without)
		}
	}
}
