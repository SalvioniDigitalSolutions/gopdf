package gopdf

import (
	"image"
	"math"
	"sort"
	"strings"
	"sync"
)

// Typeface families a page's text is matched against, by class, the
// family the converter uses when nothing matches better first. A family
// takes part only when the font resolver has its regular face.
var (
	sansTypefaces  = []string{"Arial", "Verdana", "Tahoma", "Trebuchet MS", "Calibri", "Segoe UI"}
	serifTypefaces = []string{"Times New Roman", "Georgia", "Cambria", "Garamond", "Palatino Linotype", "Book Antiqua"}
)

const (
	typefaceMinWords    = 6    // sampled words needed to change family
	typefaceMaxWords    = 24   // sampled words per class
	typefaceMinMargin   = 0.03 // score a family must gain over the default
	typefaceClassMargin = 0.05 // score the other class must gain to replace the page's
	typefaceAspectCost  = 0.5  // weight of the width-to-height mismatch
)

// typefaceSet holds the candidate faces of one conversion, loaded on first
// use through the conversion's font resolver.
type typefaceSet struct {
	resolver func(FontRequest) []byte
	once     sync.Once
	faces    map[string][2]*ttfFont // family -> regular, bold (may be nil)
}

func newTypefaceSet(resolver func(FontRequest) []byte) *typefaceSet {
	if resolver == nil {
		resolver = SystemFonts()
	}
	return &typefaceSet{resolver: resolver}
}

// compactFamily is a family name as a BaseFont: "Trebuchet MS" is
// "TrebuchetMS".
func compactFamily(family string) string {
	return strings.ReplaceAll(family, " ", "")
}

func flatFontName(s string) string {
	s = strings.ToLower(s)
	return strings.NewReplacer(" ", "", "-", "", "_", "").Replace(s)
}

func isSerifTypeface(family string) bool {
	for _, f := range serifTypefaces {
		if f == family {
			return true
		}
	}
	return false
}

func (ts *typefaceSet) load() {
	ts.faces = map[string][2]*ttfFont{}
	get := func(family string, serif, bold bool) *ttfFont {
		req := FontRequest{BaseFont: compactFamily(family), Serif: serif, Bold: bold}
		if bold {
			req.BaseFont += "-Bold"
		}
		data := ts.resolver(req)
		if len(data) == 0 {
			return nil
		}
		f, err := ParseFont(data)
		if err != nil || f.ttf == nil || !fontCoversBasicASCII(f) {
			return nil
		}
		// The resolver answers with the closest font it has: take it only
		// when it is the family asked for, in the weight asked for.
		name := flatFontName(f.ttf.psName)
		if !strings.HasPrefix(name, flatFontName(family)) || strings.Contains(name, "bold") != bold ||
			strings.Contains(name, "italic") || strings.Contains(name, "oblique") {
			return nil
		}
		return f.ttf
	}
	for _, list := range [][]string{sansTypefaces, serifTypefaces} {
		for _, fam := range list {
			reg := get(fam, isSerifTypeface(fam), false)
			if reg == nil {
				continue
			}
			ts.faces[fam] = [2]*ttfFont{reg, get(fam, isSerifTypeface(fam), true)}
		}
	}
}

// matchPageTypeface picks the candidate family whose letters look most
// like the page's: each sampled word is drawn in each family, scaled to
// the word's ink height, and compared with the scan's ink, shape (overlap
// of the two inks on a common grid) and proportions (width to height).
//
// It returns the family ("" for the class's default) and whether it is a
// serif face. The family's class replaces the page's serif classification
// only when it fits clearly better than every family of that class: the
// classifier took Trebuchet MS for a serif face. ok is false when there
// are too few words to tell, or nothing fits better than the default of
// the page's class.
func (ts *typefaceSet) matchPageTypeface(img *image.NRGBA, words []analyzedWord) (family string, serif, ok bool) {
	if ts == nil || img == nil {
		return "", false, false
	}
	ts.once.Do(ts.load)
	var sample []int
	serifVotes := 0
	for i, w := range words {
		if w.style.mono || w.style.italic || w.raw.Confidence < 0.85 || w.inkY1-w.inkY0+1 < 12 {
			continue
		}
		if len(w.text) < 4 || !isASCIILetters(w.text) {
			continue
		}
		sample = append(sample, i)
		if w.style.serif {
			serifVotes++
		}
		if len(sample) == typefaceMaxWords {
			break
		}
	}
	if len(sample) < typefaceMinWords {
		return "", false, false
	}
	pageSerif := serifVotes*2 > len(sample)
	scores := ts.familyScores(img, words, sample)
	best := func(families []string) (string, float64) {
		name, top := "", math.Inf(-1)
		for _, fam := range families {
			if s, ok := scores[fam]; ok && s > top {
				name, top = fam, s
			}
		}
		return name, top
	}
	own, other := sansTypefaces, serifTypefaces
	if pageSerif {
		own, other = serifTypefaces, sansTypefaces
	}
	ownBest, ownScore := best(own)
	otherBest, otherScore := best(other)
	if otherBest != "" && otherScore >= ownScore+typefaceClassMargin {
		if otherBest == other[0] {
			otherBest = ""
		}
		return otherBest, !pageSerif, true
	}
	def, ok := scores[own[0]]
	if !ok || ownBest == "" || ownBest == own[0] || ownScore < def+typefaceMinMargin {
		return "", pageSerif, false
	}
	return ownBest, pageSerif, true
}

func isASCIILetters(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return s != ""
}

// familyScores returns the median score of each loaded family over the
// sampled words it could draw, for families that drew enough of them.
func (ts *typefaceSet) familyScores(img *image.NRGBA, words []analyzedWord, sample []int) map[string]float64 {
	all := map[string][]float64{}
	for _, i := range sample {
		w := words[i]
		mask, box := scanWordInk(img, w)
		if box.Dx() < 8 || box.Dy() < 8 {
			continue
		}
		for fam, faces := range ts.faces {
			// The weight is taken from whichever face fits: bold detection
			// is not sure enough to choose for this.
			best := math.Inf(-1)
			for _, f := range faces {
				if f == nil {
					continue
				}
				if s, ok := typefaceWordScore(f, w.text, mask, box); ok && s > best {
					best = s
				}
			}
			if !math.IsInf(best, -1) {
				all[fam] = append(all[fam], best)
			}
		}
	}
	out := map[string]float64{}
	for fam, v := range all {
		if len(v) < typefaceMinWords {
			continue
		}
		sort.Float64s(v)
		out[fam] = v[len(v)/2]
	}
	return out
}

// scanWordInk returns the ink of word w on img as a mask, ink pixels set,
// and the box the ink fills.
func scanWordInk(img *image.NRGBA, w analyzedWord) (*image.Alpha, image.Rectangle) {
	b := img.Bounds()
	r := image.Rect(w.inkX0, w.inkY0, w.inkX1+1, w.inkY1+1).Intersect(b)
	if r.Empty() {
		return nil, image.Rectangle{}
	}
	lum := func(c [3]uint8) int { return (int(c[0])*299 + int(c[1])*587 + int(c[2])*114) / 1000 }
	fg := [3]uint8{w.fg.R, w.fg.G, w.fg.B}
	thr := (lum(fg) + lum(w.bg)) / 2
	if lum(w.bg)-lum(fg) < 40 {
		thr = 128
	}
	m := image.NewAlpha(r)
	ink := image.Rectangle{Min: r.Max, Max: r.Min}
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			o := img.PixOffset(x, y)
			p := img.Pix[o : o+3 : o+3]
			if (int(p[0])*299+int(p[1])*587+int(p[2])*114)/1000 < thr {
				m.Pix[m.PixOffset(x, y)] = 1
				ink.Min.X, ink.Min.Y = min(ink.Min.X, x), min(ink.Min.Y, y)
				ink.Max.X, ink.Max.Y = max(ink.Max.X, x+1), max(ink.Max.Y, y+1)
			}
		}
	}
	if ink.Empty() {
		return nil, image.Rectangle{}
	}
	return m, ink
}

// renderWordInk draws text in f at scale pixels per font unit and returns
// its ink as a mask and the box the ink fills.
func renderWordInk(f *ttfFont, text string, scale float64) (*image.Alpha, image.Rectangle) {
	var p rasterPath
	x := 2.0
	asc := float64(f.ascent)*scale + 2
	for _, r := range text {
		gid, ok := f.cmap[r]
		if !ok {
			return nil, image.Rectangle{}
		}
		f.outline(gid).appendTo(&p, matrix{scale, 0, 0, -scale, x, asc})
		if int(gid) < len(f.advances) {
			x += float64(f.advances[gid]) * scale
		}
	}
	w := int(math.Ceil(x)) + 4
	h := int(math.Ceil(asc+math.Abs(float64(f.descent))*scale)) + 4
	if w <= 0 || h <= 0 || w > 8000 || h > 2000 {
		return nil, image.Rectangle{}
	}
	m := image.NewAlpha(image.Rect(0, 0, w, h))
	ink := image.Rectangle{Min: image.Pt(w, h)}
	fillPath(&p, w, h, false, func(y, x0, x1 int, cov []float64) {
		for i := x0; i < x1; i++ {
			if cov[i-x0] >= 0.5 {
				m.Pix[y*m.Stride+i] = 1
				ink.Min.X, ink.Min.Y = min(ink.Min.X, i), min(ink.Min.Y, y)
				ink.Max.X, ink.Max.Y = max(ink.Max.X, i+1), max(ink.Max.Y, y+1)
			}
		}
	})
	if ink.Empty() {
		return nil, image.Rectangle{}
	}
	return m, ink
}

// typefaceWordScore compares text drawn in f with the scan's ink of the
// word: the overlap of the two inks, each stretched over the same grid,
// less the mismatch of their proportions.
func typefaceWordScore(f *ttfFont, text string, scan *image.Alpha, scanBox image.Rectangle) (float64, bool) {
	const probe = 0.05
	_, r0 := renderWordInk(f, text, probe)
	if r0.Dy() == 0 {
		return 0, false
	}
	m, rb := renderWordInk(f, text, probe*float64(scanBox.Dy())/float64(r0.Dy()))
	if m == nil || rb.Dx() == 0 || rb.Dy() == 0 {
		return 0, false
	}
	aspect := math.Abs(math.Log((float64(rb.Dx()) / float64(rb.Dy())) / (float64(scanBox.Dx()) / float64(scanBox.Dy()))))
	return inkOverlap(scan, scanBox, m, rb) - typefaceAspectCost*aspect, true
}

// inkOverlap is the intersection over union of two inks sampled on a
// common 96x24 grid spanning each ink's box.
func inkOverlap(a *image.Alpha, ab image.Rectangle, b *image.Alpha, bb image.Rectangle) float64 {
	const gw, gh = 96, 24
	at := func(m *image.Alpha, r image.Rectangle, gx, gy int) bool {
		x := r.Min.X + int((float64(gx)+0.5)*float64(r.Dx())/gw)
		y := r.Min.Y + int((float64(gy)+0.5)*float64(r.Dy())/gh)
		return m.Pix[m.PixOffset(x, y)] != 0
	}
	inter, union := 0, 0
	for gy := 0; gy < gh; gy++ {
		for gx := 0; gx < gw; gx++ {
			p, q := at(a, ab, gx, gy), at(b, bb, gx, gy)
			if p && q {
				inter++
			}
			if p || q {
				union++
			}
		}
	}
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// applyPageTypefaces sets the typeface family the page's scan matched,
// and its class, on each of the page's words.
func applyPageTypefaces(ts *typefaceSet, img *image.NRGBA, words []analyzedWord) {
	if ts == nil || len(words) == 0 {
		return
	}
	family, serif, ok := ts.matchPageTypeface(img, words)
	if !ok {
		return
	}
	for i := range words {
		if words[i].style.mono {
			continue
		}
		words[i].style.serif = serif
		words[i].style.face = family
	}
}
