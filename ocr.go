package gopdf

import (
	"context"
	"fmt"
	"image"
	"math"
	"strings"
	"unicode"
)

// Finding text that is not text.
//
// A scanned letterhead is pixels. Nothing in the content stream says
// "Ada Lovelace"; the name is a shape, and every rule in this package
// that works on characters walks straight past it. Redacting such a
// document by text alone produces a file that looks carefully handled
// and still shows the name to anyone who looks at it.
//
// So an engine can be plugged in to read the pixels. This package does
// not carry one: recognising text well is a large problem with mature
// solutions, and a poor one here would be worse than none, since a word
// it misses is a word left in a document someone believes is clean. What
// this package does is the part it is placed to do — turning the boxes an
// engine reports into regions of the right image, scrubbing those pixels,
// and reading the result back to confirm the words are gone.

// OCRWord is one word an engine recognised, positioned in the image's own
// pixel coordinates with the origin at the top-left.
type OCRWord struct {
	// Text is the word as recognised.
	Text string
	// X, Y, W and H bound the word in pixels.
	X, Y, W, H int
	// Confidence runs from 0 to 1. An engine that does not report one
	// should leave it at 1.
	Confidence float64
	// Reading tells apart the readings of one picture a caller puts
	// side by side — 0 the first, another number a second engine's.
	// Words of two readings are never one line.
	Reading int
}

// OCREngine reads the text in an image.
//
// Implementations live outside this package: see ocr/tesseract for one
// that drives the tesseract command. An engine is called once per image
// per page, and may be called again on the redacted image to confirm the
// words are gone, so it should be safe to call more than once.
type OCREngine interface {
	Recognize(img image.Image) ([]OCRWord, error)
}

// OCRLayoutWord extends OCRWord with structural layout hierarchy (block,
// paragraph, line, and word numbers) plus optional baseline and typography
// hints when an OCR engine provides them.
type OCRLayoutWord struct {
	OCRWord
	Block     int
	Paragraph int
	Line      int
	WordNum   int
	Baseline  int     // baseline Y in pixels, or 0 if not reported
	PointSize float64 // font size hint in points, or 0 if not reported
	Bold      bool
	Italic    bool
	Serif     bool
	Monospace bool
}

// OCRPageLayout is the structured recognition result for one scanned image.
type OCRPageLayout struct {
	Words       []OCRLayoutWord
	RotationDeg int     // clockwise degrees (0, 90, 180, 270) needed to upright
	SkewDeg     float64 // fine deskew angle in degrees, if reported
	DPI         float64 // effective DPI, if reported
}

// LayoutOCREngine is an optional extension of OCREngine that returns block,
// paragraph, and line hierarchy alongside word boxes.
type LayoutOCREngine interface {
	OCREngine
	RecognizeLayout(img image.Image) (OCRPageLayout, error)
}

// OrientationOCREngine is an optional extension of OCREngine that detects
// coarse 90-degree page rotation (0, 90, 180, or 270 clockwise degrees to
// make the page upright) before full text recognition.
type OrientationOCREngine interface {
	DetectOrientation(img image.Image) (int, error)
}

// OCRScriptInfo reports coarse page orientation and dominant writing script
// detected before full text recognition.
type OCRScriptInfo struct {
	RotationDeg      int    // 0, 90, 180, or 270 clockwise correction
	Script           string // e.g. "Latin", "Cyrillic", "Arabic", "Greek", "Han", "Japanese", "Korean", "Devanagari", "Hebrew"
	ScriptConfidence float64
}

// ScriptOCREngine is an optional extension of OCREngine capable of detecting
// page script/orientation and automatically selecting matching local models.
type ScriptOCREngine interface {
	DetectScript(img image.Image) (OCRScriptInfo, error)
	RecognizeWithLanguages(img image.Image, langs []string) (OCRPageLayout, error)
}

// ScriptHintOCREngine is an optional extension of OCREngine whose
// WithScript returns an engine reading images known to be written in
// script (an OCRScriptInfo.Script name such as "Arabic", "Han" or
// "Latin") without detecting the script again. The converter uses it for
// crops of a page whose script it knows from the words already read: a
// crop holds too little text for script detection, and an engine set to
// detect the language read it with its default.
type ScriptHintOCREngine interface {
	WithScript(script string) OCREngine
}

// ContextOCREngine is an optional extension of OCREngine that honors
// caller-provided context cancellation and deadlines.
type ContextOCREngine interface {
	RecognizeLayoutContext(ctx context.Context, img image.Image) (OCRPageLayout, error)
}

// ContextOrientationOCREngine is an optional extension of OrientationOCREngine
// that honors caller-provided context cancellation and deadlines.
type ContextOrientationOCREngine interface {
	DetectOrientationContext(ctx context.Context, img image.Image) (int, error)
}

// ContextScriptOCREngine is an optional extension of ScriptOCREngine that
// honors caller-provided context cancellation and deadlines.
type ContextScriptOCREngine interface {
	DetectScriptContext(ctx context.Context, img image.Image) (OCRScriptInfo, error)
	RecognizeWithLanguagesContext(ctx context.Context, img image.Image, langs []string) (OCRPageLayout, error)
}

// OCRConfigFingerprinter is an optional extension of OCREngine that
// describes the engine's configuration (languages, models, modes) as a
// string. A checkpointed conversion records it and does not resume with
// pages an engine read under a different configuration: before, only the
// engine's Go type was compared, and changing the language between runs
// mixed pages read with both.
type OCRConfigFingerprinter interface {
	OCRConfigFingerprint() string
}

// ocrConfigFingerprint returns engine's configuration fingerprint, or "".
func ocrConfigFingerprint(engine OCREngine) string {
	if fp, ok := engine.(OCRConfigFingerprinter); ok {
		return fp.OCRConfigFingerprint()
	}
	return ""
}

type ocrImageDPIKey struct{}

// WithOCRImageDPI returns a copy of ctx that tells an OCR engine the
// resolution, in dots per inch, of the image it is given with it. The
// converter knows the resolution of every page it reads, while the image
// handed to an engine carries none: without the hint Tesseract guessed
// (387 DPI for a 300 DPI scan) and lost or garbled whole ruled tables.
// Engines read it with OCRImageDPI; a value outside 30..4800 is ignored.
func WithOCRImageDPI(ctx context.Context, dpi float64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !(dpi >= 30 && dpi <= 4800) {
		return ctx
	}
	return context.WithValue(ctx, ocrImageDPIKey{}, dpi)
}

// OCRImageDPI reports the image resolution WithOCRImageDPI put in ctx.
func OCRImageDPI(ctx context.Context) (float64, bool) {
	if ctx == nil {
		return 0, false
	}
	dpi, ok := ctx.Value(ocrImageDPIKey{}).(float64)
	return dpi, ok
}

// recognizeLayoutContext runs OCR recognition honoring ctx when engine
// implements ContextOCREngine, falling back to LayoutOCREngine or OCREngine.
func recognizeLayoutContext(ctx context.Context, engine OCREngine, img image.Image) (OCRPageLayout, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return OCRPageLayout{}, err
	}
	if engine == nil {
		return OCRPageLayout{}, nil
	}
	if ce, ok := engine.(ContextOCREngine); ok {
		return ce.RecognizeLayoutContext(ctx, img)
	}
	if le, ok := engine.(LayoutOCREngine); ok {
		return le.RecognizeLayout(img)
	}
	words, err := engine.Recognize(img)
	if err != nil {
		return OCRPageLayout{}, err
	}
	out := make([]OCRLayoutWord, len(words))
	for i, w := range words {
		out[i] = OCRLayoutWord{OCRWord: w}
	}
	return OCRPageLayout{Words: out}, nil
}

// detectScriptContext detects coarse orientation and writing script honoring
// ctx when engine implements ContextScriptOCREngine, falling back to
// ScriptOCREngine otherwise. The returned bool reports whether engine supports
// script detection.
func detectScriptContext(ctx context.Context, engine OCREngine, img image.Image) (OCRScriptInfo, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return OCRScriptInfo{}, false, err
	}
	if cs, ok := engine.(ContextScriptOCREngine); ok {
		info, err := cs.DetectScriptContext(ctx, img)
		return info, true, err
	}
	if se, ok := engine.(ScriptOCREngine); ok {
		info, err := se.DetectScript(img)
		return info, true, err
	}
	return OCRScriptInfo{}, false, nil
}

// detectOrientationContext detects coarse 90-degree page rotation honoring ctx
// when engine implements ContextOrientationOCREngine, falling back to
// OrientationOCREngine otherwise. The returned bool reports whether engine
// supports orientation detection.
func detectOrientationContext(ctx context.Context, engine OCREngine, img image.Image) (int, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if co, ok := engine.(ContextOrientationOCREngine); ok {
		deg, err := co.DetectOrientationContext(ctx, img)
		return deg, true, err
	}
	if oe, ok := engine.(OrientationOCREngine); ok {
		deg, err := oe.DetectOrientation(img)
		return deg, true, err
	}
	return 0, false, nil
}

// SetOCR supplies an engine that reads text in images, so that Text and
// Pattern also match words inside a scan. A word that matches has its
// pixels scrubbed, exactly as an Area covering it would.
//
// Recognition is not exhaustive. An engine misses words, especially on
// poor scans, and a word it misses stays in the document. Review Marks
// before relying on the result, and prefer Area where the region to
// remove is known.
func (rd *Redactor) SetOCR(e OCREngine) {
	rd.ocr = e
	rd.planned = false
}

// SetOCRConfidence ignores recognised words the engine is less sure of
// than min, which runs from 0 to 1. The default is 0: for redaction a
// doubtful match is still worth removing, since removing too much is the
// lesser mistake.
func (rd *Redactor) SetOCRConfidence(min float64) {
	rd.ocrMinConf = min
	rd.planned = false
}

// SetOCRWordFilter decides which words of a literal may match on their
// own inside an image.
//
// An engine reports one word at a time, so a literal naming several is
// looked for twice. Where its words stand together in reading order the
// whole run goes, whatever they are. Elsewhere each word is looked for by
// itself, which is what catches a surname mentioned alone further down
// the page — and is also what bars every "die" in a scan because one
// literal was "Stiftung für die Kinder". That protects nothing and leaves
// a page nobody can read.
//
// Reading order is worked out from the boxes the engine reports, and a
// badly tilted scan or an unusual layout can defeat it. A literal not
// recognised as written out is then left to the second search, where a
// word the filter holds back stays. A filter trades that risk for a
// readable page: let it hold back only words that identify nobody.
//
// alone is asked about each word of a literal, as the rule spelled it,
// and reports whether that word may be removed where it stands by itself.
// Which words are too common to identify anyone depends on the language
// of the document, so the list is the caller's to keep; this package
// carries none.
//
// The filter only narrows the second search. A literal seen whole — in
// one box or across neighbouring ones — is removed regardless, and so is
// anything a Pattern matches. The read-back after writing applies the
// same rule, so a word the filter let stand is not reported as left
// behind.
//
// The default, restored by passing nil, lets a word match alone when it
// is longer than two bytes.
func (rd *Redactor) SetOCRWordFilter(alone func(word string) bool) {
	rd.ocrAlone = alone
	rd.planned = false
}

// matchesAlone reports whether one word of a longer literal may match by
// itself.
func (rd *Redactor) matchesAlone(part string) bool {
	if rd.ocrAlone != nil {
		return rd.ocrAlone(part)
	}
	return len(part) > 2
}

// ocrHit is one recognised word that a rule covers.
type ocrHit struct {
	word OCRWord
	// region is the fraction of the image the word occupies, which is
	// what the scrubber works in.
	region rect
	// literal is the rule that covered the word where it was read in
	// place — written out by neighbouring words, or whole in this one
	// box — and empty where only the one-word rule matched it.
	literal string
}

// ocrRegions runs the engine over one image and returns the words in it
// that should go, each with the part of the image it covers. cleared
// lists the parts of the image that are being removed anyway, as
// fractions of it: the words there will not be read again, which matters
// to the words beside them.
func (rd *Redactor) ocrRegions(img ImageRef, cleared []rect) ([]ocrHit, error) {
	if rd.ocr == nil {
		return nil, nil
	}
	pixels, err := img.Decode()
	if err != nil {
		// An image whose pixels cannot be read cannot be searched. It is
		// left alone here; an Area still covers it.
		return nil, nil
	}
	// A picture its placement shows mirrored is read as shown, and the
	// words are put back where they stand in the picture as stored, which
	// is what the scrubbing works on (mirror.go).
	shown := pixels
	if img.Mirrored() {
		shown = FlipRows(pixels)
	}
	words, err := rd.ocr.Recognize(shown)
	if err != nil {
		return nil, fmt.Errorf("gopdf: reading the text in an image: %w", err)
	}
	b := pixels.Bounds()
	w, h := float64(b.Dx()), float64(b.Dy())
	if w <= 0 || h <= 0 {
		return nil, nil
	}
	if img.Mirrored() {
		for i := range words {
			words[i].Y = FlippedRowsBack(words[i].Y, words[i].H, b.Dy())
		}
	}
	// Words the engine doubts, and boxes with nothing in them, are set
	// aside before anything is matched.
	kept := make([]OCRWord, 0, len(words))
	for _, word := range words {
		if word.Confidence < rd.ocrMinConf || strings.TrimSpace(word.Text) == "" {
			continue
		}
		kept = append(kept, word)
	}
	var leaving []bool
	if len(cleared) > 0 {
		leaving = make([]bool, len(kept))
		for i, word := range kept {
			// A word is judged by its middle: an engine does not read a
			// word whose middle has been painted over.
			x := (float64(word.X) + float64(word.W)/2) / w
			y := (float64(word.Y) + float64(word.H)/2) / h
			for _, c := range cleared {
				if x >= c.x0 && x <= c.x1 && y >= c.y0 && y <= c.y1 {
					leaving[i] = true
					break
				}
			}
		}
	}
	goes, literal := rd.ocrMatches(kept, leaving)
	var hits []ocrHit
	for i, word := range kept {
		if !goes[i] {
			continue
		}
		// The engine's pixel box becomes a fraction of the image.
		hits = append(hits, ocrHit{
			word:    word,
			literal: literal[i],
			region: rect{
				x0: clamp01(float64(word.X) / w),
				y0: clamp01(float64(word.Y) / h),
				x1: clamp01(float64(word.X+word.W) / w),
				y1: clamp01(float64(word.Y+word.H) / h),
			},
		})
	}
	return hits, nil
}

// ocrMaxPasses bounds how often the words left standing are read again.
// Two passes settle an ordinary page. A page built to need one pass per
// word is stopped here, and whatever the plan then missed the read-back
// finds, and refuses.
const ocrMaxPasses = 16

// ocrMatches decides which of the words read in one image should go, and
// for those covered by a literal read in place, by which. leaving marks
// the words that something other than a rule is already removing — an
// Area drawn over them — and may be nil.
//
// A literal spelled out by neighbouring words takes all of them; what is
// left is matched a word at a time. Then the words that stay are read
// once more, and again until nothing changes, because taking a word out
// brings its neighbours together: with "Kinder" gone from "für Kinder
// die", what remains reads "für die", and if that is a literal it is now
// on the page. The read-back sees the image as it will be, not as it
// was, so the plan has to as well — otherwise it removes one thing and
// the check refuses the document over another.
func (rd *Redactor) ocrMatches(words []OCRWord, leaving []bool) (goes []bool, literal []string) {
	goes = make([]bool, len(words))
	literal = make([]string, len(words))
	left := make([]int, len(words))
	for i := range left {
		left[i] = i
	}
	for pass := 0; len(left) > 0 && pass < ocrMaxPasses; pass++ {
		standing := make([]OCRWord, len(left))
		for k, i := range left {
			standing[k] = words[i]
		}
		phrases := rd.ocrPhrases(standing)
		found := false
		rest := left[:0]
		for k, i := range left {
			switch {
			case phrases[k] != "":
				goes[i], literal[i] = true, phrases[k]
			// A word judged by itself is judged the same however often
			// it is asked, so once is enough.
			case pass == 0 && rd.matchesAnyRule(words[i].Text):
				goes[i] = true
			// A word under an Area is read with the rest the first
			// time, so a literal it is part of is still found, and is
			// gone from then on whether a rule wanted it or not.
			case pass == 0 && leaving != nil && leaving[i]:
			default:
				rest = append(rest, i)
				continue
			}
			found = true
		}
		left = rest
		if !found {
			break
		}
	}
	return goes, literal
}

// matchesAnyRule reports whether a recognised word, taken by itself, is
// covered by one of the literal or pattern rules.
//
// An engine reports one word at a time, so a literal naming several —
// "Ada Lovelace" — never matches a single box. Each word of the literal
// is therefore matched on its own. That removes a little more than was
// asked for, since a lone "Ada" elsewhere in the scan also goes, which is
// the right way round for redaction: what is left behind cannot be
// undone, what is taken can be seen in Marks. Which words may go this
// way is for SetOCRWordFilter to say.
func (rd *Redactor) matchesAnyRule(text string) bool {
	word := strings.Trim(text, ".,;:()[]{}\"'`?!")
	for _, lit := range rd.literals {
		if containsBounded(text, lit, rd.mode()) {
			return true
		}
		for _, part := range strings.Fields(lit) {
			if word == part && rd.matchesAlone(part) {
				return true
			}
		}
	}
	for _, re := range rd.patterns {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// pageRectFor converts a fraction of an image into the page rectangle it
// occupies, applying img.Matrix forward when available so rotated or flipped
// images map accurately onto the page.
func pageRectFor(img ImageRef, r rect) rect {
	if img.Matrix == [6]float64{} {
		return rect{
			x0: img.X + r.x0*img.W,
			y0: img.Y + r.y0*img.H,
			x1: img.X + r.x1*img.W,
			y1: img.Y + r.y1*img.H,
		}
	}
	m := matrix(img.Matrix)
	box0, box3 := imagePageOrigin(img)
	// PDF image space maps pixel fraction (rx, ry) to unit-square (u=rx, v=1-ry).
	corners := [4][2]float64{
		{r.x0, 1 - r.y0},
		{r.x1, 1 - r.y0},
		{r.x0, 1 - r.y1},
		{r.x1, 1 - r.y1},
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, pt := range corners {
		px, py := m.apply(pt[0], pt[1])
		tx := px - box0
		ty := box3 - py
		if tx < minX {
			minX = tx
		}
		if tx > maxX {
			maxX = tx
		}
		if ty < minY {
			minY = ty
		}
		if ty > maxY {
			maxY = ty
		}
	}
	return rect{x0: minX, y0: minY, x1: maxX, y1: maxY}
}

// verifyOCR reads the written document's images again and reports any
// word that a rule should have removed and that can still be read.
//
// This is the only check that reaches text in a scan: nothing extracts
// it, so the ordinary read-back cannot see it either.
func (rd *Redactor) verifyOCR(out []byte) error {
	if rd.ocr == nil {
		return nil
	}
	r, err := NewReader(out)
	if err != nil {
		return fmt.Errorf("gopdf: the redacted document could not be read back: %w", err)
	}
	// Every image the document still reaches, not only the ones a page
	// draws: a thumbnail or an alternate is exactly the copy that looking
	// at the drawn images would miss.
	for _, img := range allImageRefs(r) {
		hits, err := rd.ocrRegions(img, nil)
		if err != nil {
			return err
		}
		if len(hits) > 0 {
			return fmt.Errorf("gopdf: %q can still be read in an image after "+
				"redaction; the output has been withheld", hits[0].word.Text)
		}
	}
	return nil
}

// engineForScript returns engine reading images written in script ("" when
// unknown), through ScriptHintOCREngine when the engine has it.
func engineForScript(engine OCREngine, script string) OCREngine {
	if se, ok := engine.(ScriptHintOCREngine); ok && script != "" {
		if e := se.WithScript(script); e != nil {
			return e
		}
	}
	return engine
}

// dominantWordScript returns the script most letters of words are written
// in, as an OCRScriptInfo.Script name, or "" when no script has two thirds
// of them. Han with any kana is "Japanese"; Hangul is "Korean".
func dominantWordScript(words []OCRLayoutWord) string {
	scripts := []struct {
		name string
		tab  *unicode.RangeTable
	}{
		{"Latin", unicode.Latin}, {"Cyrillic", unicode.Cyrillic}, {"Greek", unicode.Greek},
		{"Arabic", unicode.Arabic}, {"Hebrew", unicode.Hebrew}, {"Devanagari", unicode.Devanagari},
		{"Thai", unicode.Thai}, {"Han", unicode.Han}, {"Kana", unicode.Hiragana}, {"Kana", unicode.Katakana},
		{"Korean", unicode.Hangul},
	}
	count := map[string]int{}
	total := 0
	for _, w := range words {
		for _, r := range w.Text {
			if !unicode.IsLetter(r) {
				continue
			}
			total++
			for _, s := range scripts {
				if unicode.Is(s.tab, r) {
					count[s.name]++
					break
				}
			}
		}
	}
	if total == 0 {
		return ""
	}
	if count["Kana"] > 0 {
		count["Japanese"] = count["Han"] + count["Kana"]
		delete(count, "Han")
		delete(count, "Kana")
	}
	best, bestN := "", 0
	for name, n := range count {
		if n > bestN || (n == bestN && name < best) {
			best, bestN = name, n
		}
	}
	if bestN*3 < total*2 {
		return ""
	}
	return best
}
