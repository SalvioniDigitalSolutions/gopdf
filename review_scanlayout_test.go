package gopdf

import (
	"image"
	"image/color"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A plain OCREngine (no Block/Paragraph/Line IDs) mixed with a few words
// recovered by a secondary pass that do carry IDs (augmentDarkRegionOCR
// assigns Block >= 1000) must still be grouped into geometric lines: before
// the fix every ID-less word collapsed into one {0,0,0} "line", so a whole
// page read "alpha delta eta beta epsilon ...".
func TestReviewScanLayoutMixedLayoutIDsKeepLines(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 1200, 600))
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
	rows := [][]string{{"alpha", "beta", "gamma"}, {"delta", "epsilon", "zeta"}, {"eta", "theta", "iota"}}
	for r, row := range rows {
		for c, s := range row {
			x, y := 100+c*150, 100+r*80
			ink(x, y, 110, 30)
			ws = append(ws, OCRLayoutWord{OCRWord: OCRWord{Text: s, X: x, Y: y, W: 110, H: 30, Confidence: 0.95}})
		}
	}
	ink(100, 400, 110, 30)
	ws = append(ws, OCRLayoutWord{OCRWord: OCRWord{Text: "banner", X: 100, Y: 400, W: 110, H: 30, Confidence: 0.95}, Block: 1001, Paragraph: 1, Line: 1})

	sl := detectStructuralLines(img, estimatePaperBackground(img))
	an := analyzeOCRWords(img, ws, sl, 0.25)
	if len(an) != len(ws) {
		t.Fatalf("analyzeOCRWords kept %d of %d words", len(an), len(ws))
	}
	var got []string
	for _, l := range groupWordsIntoLines(an, sl, 0.24, 0.24) {
		got = append(got, linePlainText(l))
	}
	want := []string{"alpha beta gamma", "delta epsilon zeta", "eta theta iota", "banner"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}

// A chain of margin words stacked vertically, ordered so each fixpoint pass
// of the old algorithm only marked one more word, cost O(n^3) neighbour
// comparisons (1500 words: ~1s, 10k words: minutes). The worklist visits each
// vertical word once, so comparisons stay within n*(n+1)/2.
func TestReviewScanLayoutVerticalMarginChainIsNotCubic(t *testing.T) {
	const n = 600
	var ws []OCRLayoutWord
	for i := 0; i < n; i++ {
		ws = append(ws, OCRLayoutWord{OCRWord: OCRWord{Text: "ab", X: 20, Y: i * 2, W: 30, H: 10, Confidence: 0.9}})
	}
	// Tall rotated seed word at the bottom (last in reading order).
	ws = append(ws, OCRLayoutWord{OCRWord: OCRWord{Text: "abcdef", X: 25, Y: n*2 + 5, W: 20, H: 80, Confidence: 0.9}})
	inMargin := func(wd OCRLayoutWord) int {
		if wd.X+wd.W/2 <= 280 {
			return -1
		}
		return 0
	}
	isVert := make([]bool, len(ws))
	isVert[n] = true
	cmp := propagateVerticalMarginWords(ws, isVert, map[int]int{}, inMargin)
	for i, v := range isVert {
		if !v {
			t.Fatalf("word %d not propagated", i)
		}
	}
	if limit := (n + 1) * (n + 2) / 2; cmp > limit {
		t.Fatalf("propagation made %d comparisons, want <= %d", cmp, limit)
	}

	img := image.NewNRGBA(image.Rect(0, 0, 2000, 3000))
	horiz, vert := separateVerticalMarginRawWords(img, ws)
	if len(horiz) != 0 || len(vert) != len(ws) {
		t.Fatalf("separate: horiz=%d vert=%d, want 0/%d", len(horiz), len(vert), len(ws))
	}
}

// rectUnionArea re-merged every rectangle in every X slab (O(n^2 log n) with
// one sort.Slice allocation per slab). A hybrid page with thousands of tiny
// digital text fragments under a single OCR word made that stall. The sweep
// must stay exact and allocate a bounded number of times.
func TestReviewScanLayoutRectUnionAreaExactAndBounded(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	brute := func(rs []rect) float64 {
		// Reference: exact union over the compressed grid.
		var xs, ys []float64
		for _, r := range rs {
			xs = append(xs, r.x0, r.x1)
			ys = append(ys, r.y0, r.y1)
		}
		sortFloats := func(v []float64) {
			for i := 1; i < len(v); i++ {
				for j := i; j > 0 && v[j] < v[j-1]; j-- {
					v[j], v[j-1] = v[j-1], v[j]
				}
			}
		}
		sortFloats(xs)
		sortFloats(ys)
		area := 0.0
		for i := 0; i+1 < len(xs); i++ {
			for j := 0; j+1 < len(ys); j++ {
				mx, my := (xs[i]+xs[i+1])/2, (ys[j]+ys[j+1])/2
				for _, r := range rs {
					if r.x0 < mx && mx < r.x1 && r.y0 < my && my < r.y1 {
						area += (xs[i+1] - xs[i]) * (ys[j+1] - ys[j])
						break
					}
				}
			}
		}
		return area
	}
	for trial := 0; trial < 200; trial++ {
		n := 1 + rng.Intn(12)
		rs := make([]rect, n)
		for i := range rs {
			x, y := float64(rng.Intn(20)), float64(rng.Intn(20))
			rs[i] = rect{x, y, x + float64(rng.Intn(8)), y + float64(rng.Intn(8))}
		}
		if got, want := rectUnionArea(rs), brute(rs); got < want-1e-9 || got > want+1e-9 {
			t.Fatalf("trial %d: rectUnionArea(%v) = %v, want %v", trial, rs, got, want)
		}
	}

	const n = 2000
	rs := make([]rect, n)
	for i := range rs {
		x, y := float64(i%200), float64(i/200)*0.15
		rs[i] = rect{x, y, x + 0.5, y + 0.1}
	}
	if got, want := rectUnionArea(rs), float64(n)*0.5*0.1; got < want*0.999 || got > want*1.001 {
		t.Fatalf("grid union = %v, want %v", got, want)
	}
	allocs := testing.AllocsPerRun(2, func() { rectUnionArea(rs) })
	if allocs > 64 {
		t.Fatalf("rectUnionArea(%d rects) allocated %.0f times; want a bounded sweep", n, allocs)
	}
}

// Runes that no local font carries all fall back to GID 0 (.notdef). The
// first one used to claim GID 0's ToUnicode entry, so every later missing
// rune copied out as that first rune ("a\U0010FFFD b\U0010FFFD c\U0010FFFD").
// Each such rune must now carry its own /ActualText instead.
func TestReviewScanLayoutMissingGlyphsKeepTheirText(t *testing.T) {
	doc := New()
	p := doc.AddPageSize(Letter)
	fm := newScanFontManager(doc, true, nil)
	f := fm.fontFor(fontStyleKey{})
	if f == nil || f.ttf == nil {
		t.Skip("no embeddable system font available")
	}
	const r1, r2, r3 = '\U0010FFFD', '\U0010FFFC', '\U0002FFFD'
	for _, r := range []rune{r1, r2, r3} {
		if fontSupportsRune(fm.fontForRune(f, r), r) {
			t.Skipf("a local font unexpectedly covers U+%04X", r)
		}
	}
	text := "miss" + string(r1) + " one " + string(r2) + " two " + string(r3)
	emitConvertedLineFull(doc, p, fm, convLine{
		spans:      []convSpan{{text: text, x0Pt: 72, x1Pt: 300}},
		x0Pt:       72,
		x1Pt:       300,
		baselinePt: 100,
		fontSizePt: 14,
	}, 14, true, true, true)
	if got, ok := doc.glyphUsage(doc.addFont(f))[0]; ok {
		t.Errorf(".notdef claimed ToUnicode U+%04X for every missing rune", got)
	}
	content := string(p.content())
	for _, r := range []rune{r1, r2, r3} {
		if want := "/ActualText " + pdfTextString(string(r)); !strings.Contains(content, want) {
			t.Errorf("content lacks %s for U+%04X:\n%s", want, r, content)
		}
	}

	out := docBytes(t, doc)
	rd, err := NewReader(out)
	if err != nil {
		t.Fatal(err)
	}
	own, err := rd.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(own, string(r1)); n > 1 {
		t.Errorf("own extractor reads U+%04X %d times in %q", r1, n, own)
	}
	if bin, err := exec.LookPath("pdftotext"); err == nil {
		fn := filepath.Join(t.TempDir(), "o.pdf")
		if err := os.WriteFile(fn, out, 0o644); err != nil {
			t.Fatal(err)
		}
		// Ask for UTF-8: some pdftotext builds (Windows ones among them)
		// default to Latin-1 and drop every character outside it.
		got, err := exec.Command(bin, "-enc", "UTF-8", fn, "-").Output()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), text) {
			t.Errorf("pdftotext = %q, want it to contain %q", got, text)
		}
	}
}

// The digital-page embedded-image OCR overlay wrote the engine's point-size
// hint verbatim ("/F1 NaN Tf", "/F1 +Inf Tf") and never fitted the invisible
// run to the word box, so selection boxes ran far past the word.
func TestReviewScanLayoutDigitalOverlaySanitizesPointSize(t *testing.T) {
	doc := New()
	p := doc.AddPageSize(Letter)
	fm := newScanFontManager(doc, true, nil)
	ws := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "nanword", X: 100, Y: 100, W: 60, H: 12}, PointSize: math.NaN()},
		{OCRWord: OCRWord{Text: "infword", X: 100, Y: 200, W: 60, H: 12}, PointSize: math.Inf(1)},
		{OCRWord: OCRWord{Text: "bigword", X: 100, Y: 300, W: 60, H: 12}, PointSize: 48},
	}
	emitDigitalEmbeddedImageOverlay(doc, p, ws, fm)
	content := string(p.content())
	if strings.Contains(content, "NaN") || strings.Contains(content, "Inf") {
		t.Fatalf("content stream carries non-finite operands:\n%s", content)
	}
	rd, err := NewReader(docBytes(t, doc))
	if err != nil {
		t.Fatal(err)
	}
	frags, err := rd.PageTextFragments(0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, fr := range frags {
		for _, w := range ws {
			if fr.Text != w.Text {
				continue
			}
			seen[w.Text] = true
			if math.Abs(fr.W-float64(w.W)) > 2 {
				t.Errorf("%q: invisible text width %.1f, word box %d", w.Text, fr.W, w.W)
			}
		}
	}
	for _, w := range ws {
		if !seen[w.Text] {
			t.Errorf("%q not extractable; fragments %+v", w.Text, frags)
		}
	}
}

// detectVerticalMarginBands filled every covered strip pixel for every OCR
// word box (200 page-sized boxes: ~2s, 2000: ~20s on a 300 DPI page). The
// difference-array mask must mark exactly the same pixels.
func TestReviewScanLayoutMarginExclusionMaskMatchesBoxes(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	naive := func(existing []OCRLayoutWord, sx0, sx1, h int) []bool {
		sw := sx1 - sx0
		out := make([]bool, sw*h)
		for _, ew := range existing {
			if ew.W <= 0 || ew.H <= 0 {
				continue
			}
			for y := max(0, ew.Y-2); y < min(h, ew.Y+ew.H+2); y++ {
				for x := max(sx0, ew.X-2); x < min(sx1, ew.X+ew.W+2); x++ {
					out[y*sw+x-sx0] = true
				}
			}
		}
		return out
	}
	for trial := 0; trial < 100; trial++ {
		sx0 := rng.Intn(40)
		sx1 := sx0 + 10 + rng.Intn(40)
		h := 10 + rng.Intn(50)
		var ws []OCRLayoutWord
		for i := rng.Intn(8); i > 0; i-- {
			ws = append(ws, OCRLayoutWord{OCRWord: OCRWord{
				X: rng.Intn(120) - 20, Y: rng.Intn(80) - 20,
				W: rng.Intn(40) - 2, H: rng.Intn(40) - 2,
			}})
		}
		got, _ := marginExclusionMask(ws, sx0, sx1, h)
		want := naive(ws, sx0, sx1, h)
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("trial %d: pixel %d = %v, want %v (words %+v)", trial, i, got[i], want[i], ws)
			}
		}
	}

	// Many page-sized boxes must not multiply the per-pixel work.
	const sw, h = 357, 3300
	ws := make([]OCRLayoutWord, 300)
	for i := range ws {
		ws[i] = OCRLayoutWord{OCRWord: OCRWord{W: 2550, H: 3300}}
	}
	m, work := marginExclusionMask(ws, 0, sw, h)
	for i, v := range m {
		if !v {
			t.Fatalf("pixel %d not excluded", i)
		}
	}
	if limit := 4*len(ws) + 2*sw*h; work > limit {
		t.Fatalf("mask touched %d cells for %d boxes, want <= %d", work, len(ws), limit)
	}
}
