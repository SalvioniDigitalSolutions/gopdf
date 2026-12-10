package gopdf

import (
	"image"
	"strings"
	"testing"
)

// typefacePage draws text in family's regular face on a white page, a
// word per box, and returns the page and its analyzed words.
func typefacePage(t *testing.T, ts *typefaceSet, family string, words []string) (*image.NRGBA, []analyzedWord) {
	t.Helper()
	faces, ok := ts.faces[family]
	if !ok {
		t.Skipf("%s not installed", family)
	}
	img := image.NewNRGBA(image.Rect(0, 0, 2400, 1600))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	var ws []OCRLayoutWord
	x, y := 60, 60
	for _, w := range words {
		m, box := renderWordInk(faces[0], w, 0.03)
		if m == nil {
			t.Fatalf("cannot draw %q in %s", w, family)
		}
		if x+box.Dx() > 2300 {
			x, y = 60, y+110
		}
		for yy := box.Min.Y; yy < box.Max.Y; yy++ {
			for xx := box.Min.X; xx < box.Max.X; xx++ {
				if m.Pix[m.PixOffset(xx, yy)] != 0 {
					o := img.PixOffset(x+xx-box.Min.X, y+yy-box.Min.Y)
					img.Pix[o], img.Pix[o+1], img.Pix[o+2] = 20, 20, 20
				}
			}
		}
		ws = append(ws, OCRLayoutWord{OCRWord: OCRWord{Text: w, X: x - 2, Y: y - 2, W: box.Dx() + 4, H: box.Dy() + 4, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1 + y/110})
		x += box.Dx() + 30
	}
	an := analyzeOCRWords(img, ws, nil, 0.25)
	if len(an) != len(ws) {
		t.Fatalf("analyzed %d of %d words", len(an), len(ws))
	}
	return img, an
}

var typefaceSample = strings.Fields("Quarterly results improved across several regional branches while management reviewed budget figures and approved changes")

// TestTypefaceMatchPicksTheScanFamily: converted text was always set in
// Arial or Times New Roman, whatever the scan's typeface. The page's
// words are drawn in each candidate family and the closest is used; the
// default stays when nothing fits clearly better, and the class follows
// the family when the page's serif classification was wrong.
func TestTypefaceMatchPicksTheScanFamily(t *testing.T) {
	ts := newTypefaceSet(nil)
	ts.once.Do(ts.load)
	for _, tc := range []struct {
		family    string
		pageSerif bool // the class the page was classified as
		want      string
		wantSerif bool
		wantOK    bool
	}{
		{"Georgia", true, "Georgia", true, true},
		{"Verdana", false, "Verdana", false, true},
		{"Times New Roman", true, "", true, false},
		{"Arial", false, "", false, false},
		{"Trebuchet MS", true, "Trebuchet MS", false, true},
		{"Georgia", false, "Georgia", true, true},
	} {
		t.Run(tc.family, func(t *testing.T) {
			img, an := typefacePage(t, ts, tc.family, typefaceSample)
			for i := range an {
				an[i].style.serif = tc.pageSerif
			}
			fam, serif, ok := ts.matchPageTypeface(img, an)
			if fam != tc.want || serif != tc.wantSerif || ok != tc.wantOK {
				t.Errorf("page in %s classified serif=%v: got %q serif=%v ok=%v, want %q serif=%v ok=%v",
					tc.family, tc.pageSerif, fam, serif, ok, tc.want, tc.wantSerif, tc.wantOK)
			}
		})
	}
}

func TestTypefaceMatchNeedsEnoughWords(t *testing.T) {
	ts := newTypefaceSet(nil)
	ts.once.Do(ts.load)
	img, an := typefacePage(t, ts, "Georgia", typefaceSample[:typefaceMinWords-1])
	if fam, _, ok := ts.matchPageTypeface(img, an); ok {
		t.Errorf("%d words chose %q", len(an), fam)
	}
}

func TestFontRequestUsesMatchedFace(t *testing.T) {
	for _, tc := range []struct {
		style fontStyleKey
		want  string
	}{
		{fontStyleKey{serif: true, face: "Georgia"}, "Georgia"},
		{fontStyleKey{serif: true, bold: true, face: "Georgia"}, "Georgia-Bold"},
		{fontStyleKey{face: "Trebuchet MS", italic: true}, "TrebuchetMS-Italic"},
		{fontStyleKey{face: "Georgia"}, "Arial"},                  // class changed after the match
		{fontStyleKey{mono: true, face: "Verdana"}, "CourierNew"}, // monospace keeps Courier
		{fontStyleKey{serif: true}, "TimesNewRoman"},
	} {
		if got := fontRequestForStyle(tc.style).BaseFont; got != tc.want {
			t.Errorf("fontRequestForStyle(%+v).BaseFont = %q, want %q", tc.style, got, tc.want)
		}
	}
}

// TestMonospaceRevertKeepsPageTypeface: a dated line of a Georgia letter
// was taken for monospace, which clears the serif class, and turned back,
// which left it sans: it came out in Arial.
func TestMonospaceRevertKeepsPageTypeface(t *testing.T) {
	georgia := fontStyleKey{serif: true, face: "Georgia"}
	line := func(text string, st fontStyleKey) convLine {
		var ln convLine
		ln.dominant = st
		for _, w := range strings.Fields(text) {
			ln.words = append(ln.words, analyzedWord{text: w, style: st})
		}
		ln.spans = []convSpan{{text: text, style: st}}
		ln.fontSizePt = 11
		return ln
	}
	lines := []convLine{
		line("The committee reviewed annual budget figures", georgia),
		line("and approved several changes to procurement", georgia),
		line("policy after lengthy discussion members noted", georgia),
		line("that supplier contracts must include clear terms", georgia),
		line("12 March 2024", fontStyleKey{mono: true}),
	}
	harmonizePageMonospace(lines)
	ln := lines[4]
	if ln.dominant.mono || ln.dominant != georgia {
		t.Fatalf("reverted line style = %+v, want %+v", ln.dominant, georgia)
	}
	for _, w := range ln.words {
		if w.style != georgia {
			t.Errorf("word %q style = %+v", w.text, w.style)
		}
	}
	if ln.spans[0].style != georgia {
		t.Errorf("span style = %+v", ln.spans[0].style)
	}
}
