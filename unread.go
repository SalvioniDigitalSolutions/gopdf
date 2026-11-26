package gopdf

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Glyphs that are drawn and read as nothing.
//
// A code a font's /ToUnicode map leaves out has no character. Where the
// font names its encoding, the encoding says what the code draws and the
// code reads as that. Where it names none and the table read for it is a
// guess (fontDecoder.guessed), or the font has two-byte codes and
// nothing but its map, the code reads as nothing — and used to read as
// the character the guess has at its number: a "1" drawn by code 0x2E
// read ".", and a tax number with two such digits was no tax number.
//
// A glyph that reads as nothing and draws something, in a font that
// carries a text map, is unread: the page shows a character there that
// its text does not have, in a font whose text otherwise reads. Inside a span
// with replacement text it is spoken for (actualtext.go). Anywhere else
// the page cannot be taken at its text, and says so (PageReading).

// drawsInk reports whether a code draws anything in this font: its glyph
// has a shape. A font whose program this package cannot look into is
// taken to draw at every code.
func (fi *fontInfo) drawsInk(code uint32) bool {
	if fi == nil {
		return true
	}
	if ink, ok := fi.ink[code]; ok {
		return ink
	}
	if !fi.shapesSet {
		fi.shapesSet = true
		if fi.src != nil && fi.dict != nil && !fi.type3 {
			fi.shapes = loadGlyphFont(fi.src, fi.dict, nil)
		}
	}
	ink := true
	if fi.shapes != nil {
		if gid, ok := fi.shapes.gid(code); ok {
			o := fi.shapes.outline(gid)
			ink = o != nil && len(o.contours) > 0
		}
	}
	if fi.ink == nil {
		fi.ink = map[uint32]bool{}
	}
	fi.ink[code] = ink
	return ink
}

// unreadCodes returns the places, among the codes of a shown string, of
// those that read as nothing (spans, as decodeSpans gives them) and draw
// something.
func (fi *fontInfo) unreadCodes(s String, spans []int) []int {
	// Only in a font that carries a text map: one without any reads by
	// its encoding or not at all, and is judged as it always was.
	if fi == nil || fi.decoder == nil || len(fi.decoder.toUnicode) == 0 {
		return nil
	}
	cs := fi.codes(s)
	if len(cs) != len(spans) {
		return nil
	}
	var at []int
	for i, c := range cs {
		if spans[i] == 0 && fi.drawsInk(c) {
			at = append(at, i)
		}
	}
	return at
}

// unreadBoxes returns where a run draws its unread glyphs, in points from
// the top-left of the page: each glyph's own stretch of the baseline
// where the run's codes are placed, the whole run where they are not.
func (run *TextRun) unreadBoxes() [][4]float64 {
	if len(run.unreadAt) == 0 {
		return nil
	}
	top, bottom := run.Y-run.FontSize, run.Y+run.FontSize*0.3
	if !run.upright || len(run.codeAt) != len(run.codeText) || len(run.codeW) != len(run.codeAt) || run.emPts == 0 {
		w := run.Width
		if w <= 0 {
			w = run.FontSize
		}
		return [][4]float64{{run.X, top, run.X + w, bottom}}
	}
	var out [][4]float64
	for _, i := range run.unreadAt {
		if i < 0 || i >= len(run.codeAt) {
			continue
		}
		x0 := run.X + run.codeAt[i]*run.emPts
		x1 := x0 + run.codeW[i]*run.emPts
		if x1 <= x0 {
			x1 = x0 + run.FontSize*0.5
		}
		out = append(out, [4]float64{x0, top, x1, bottom})
	}
	return out
}

// unreadInWords counts, among a run's unread glyphs, those that stand in
// a word: a glyph that reads as nothing inside "Gri?n" or "0765?320" is
// a character missing from a word or a number, which is then no longer
// the word or the number the page shows.
//
// Unread glyphs that stand right beside one another are taken together,
// and they stand in a word when a letter or a digit is read right beside
// them on both sides, or two in a row on one side. A bullet before a
// line, an ornament, a symbol on its own are unread and say nothing; so
// are the signs of a formula, which a font of symbols draws two and
// three in a row with no character for any of them, and a sign that
// follows a single letter ("j" and a bar): pages of formulas were taken
// for pages whose words lack characters, and a scientific paper that
// had always been saved in place was read from its rendering and
// refused. A font none of whose glyphs read is another matter, and is
// told by what its text reads as (the caller's own check of a font that
// reads as no writing).
//
// "Right beside" is by the glyphs' places where the run's codes are
// placed (less than 0.15 em between them), and by standing in the same
// string where they are not.
func (run *TextRun) unreadInWords() int {
	if len(run.unreadAt) == 0 {
		return 0
	}
	unread := make(map[int]bool, len(run.unreadAt))
	for _, k := range run.unreadAt {
		unread[k] = true
	}
	text, codeText := run.Text, run.codeText
	if run.glyphs != nil {
		text, codeText = run.glyphs.text, run.glyphs.codeText
	}
	offs := make([]int, len(codeText)+1)
	for i, n := range codeText {
		offs[i+1] = offs[i] + n
	}
	if offs[len(codeText)] > len(text) {
		return 0
	}
	placed := len(run.codeAt) == len(codeText) && len(run.codeW) == len(codeText)
	piece := func(k int) int {
		for p, pc := range run.pieceCodes {
			if k >= pc[0] && k < pc[1] {
				return p
			}
		}
		return -1
	}
	beside := func(a, b int) bool { // a is the code before b
		if placed {
			gap := run.codeAt[b] - (run.codeAt[a] + run.codeW[a])
			return gap < 150 && gap > -500
		}
		return piece(a) == piece(b)
	}
	wordChar := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	// before and after count the letters and digits read right before
	// code k and right after it, each beside the next, up to two.
	before := func(k int) int {
		n := 0
		for i := k - 1; i >= 0 && n < 2 && !unread[i] && beside(i, i+1); i-- {
			s := text[offs[i]:offs[i+1]]
			if s == "" {
				break
			}
			for s != "" && n < 2 {
				r, size := utf8.DecodeLastRuneInString(s)
				if !wordChar(r) {
					return n
				}
				n, s = n+1, s[:len(s)-size]
			}
		}
		return n
	}
	after := func(k int) int {
		n := 0
		for i := k + 1; i < len(codeText) && n < 2 && !unread[i] && beside(i-1, i); i++ {
			s := text[offs[i]:offs[i+1]]
			if s == "" {
				break
			}
			for s != "" && n < 2 {
				r, size := utf8.DecodeRuneInString(s)
				if !wordChar(r) {
					return n
				}
				n, s = n+1, s[size:]
			}
		}
		return n
	}
	n := 0
	for i := 0; i < len(run.unreadAt); {
		first := run.unreadAt[i]
		j := i
		for j+1 < len(run.unreadAt) && run.unreadAt[j+1] == run.unreadAt[j]+1 &&
			run.unreadAt[j+1] < len(codeText) && beside(run.unreadAt[j], run.unreadAt[j+1]) {
			j++
		}
		last := run.unreadAt[j]
		if first >= 0 && last < len(codeText) {
			if l, r := before(first), after(last); (l >= 1 && r >= 1) || l >= 2 || r >= 2 {
				n += j - i + 1
			}
		}
		i = j + 1
	}
	return n
}

// PageReading says how far a page can be taken at its text.
type PageReading struct {
	// Unread is the number of glyphs the page draws visibly that read as
	// nothing, in a font that carries a text map, and stand in no span
	// with replacement text: characters the page shows and its text does
	// not have. UnreadAt is where they are drawn: for each, the left,
	// top, right and bottom of its place in points from the top-left of
	// the page (a run whose glyphs cannot be told apart gives one place
	// for all of them).
	Unread   int
	UnreadAt [][4]float64
	// UnreadInWords is how many of them stand in a word: with a letter
	// or a digit read right beside them on both sides, or two in a row
	// on one side, in the same run. A word or a number of the page's
	// text lacks a character there. The signs of a formula, which stand
	// beside one another or beside a single letter, are not counted.
	UnreadInWords int
	// Differing is the number of spans whose replacement text and whose
	// glyphs say different things, spaces, hyphens and the case of
	// letters aside: one of the two is not what the page shows, and the
	// text alone does not say which. Spans holds them.
	Differing int
	Spans     []SpanReading
}

// SpanReading is a span whose replacement text and whose glyphs say
// different things: both readings, and where the span is drawn — left,
// top, right and bottom in points from the top-left of the page.
type SpanReading struct {
	Text   string
	Glyphs string
	Box    [4]float64
}

// ReadTwoWays reports a page whose text is not all there is to what it
// shows — a word of it lacks a character, or a span says one thing and
// draws another: such a page, and the copy made of it, is to be judged
// by its rendering.
func (pr PageReading) ReadTwoWays() bool { return pr.UnreadInWords > 0 || pr.Differing > 0 }

// PageReading reports the glyphs of a page that read as nothing and the
// spans whose two readings differ.
func (r *Reader) PageReading(page int) (reading PageReading, err error) {
	if page < 0 || page >= len(r.pages) {
		return PageReading{}, fmt.Errorf("gopdf: page %d out of range (document has %d pages)",
			page, r.NumPages())
	}
	defer func() {
		if e := recover(); e != nil {
			reading, err = PageReading{}, fmt.Errorf("gopdf: page %d could not be read: %v", page+1, e)
		}
	}()
	pi := r.pages[page]
	content, cerr := r.pageContent(pi.dict)
	if cerr != nil {
		return PageReading{}, fmt.Errorf("gopdf: page %d: %w", page+1, cerr)
	}
	box := pi.mediaBox
	target := &editTarget{content: content, resources: pi.resources}
	sc := &runScanner{
		r:         r,
		mediaBox:  &box,
		targets:   []*editTarget{target},
		seen:      make(map[Ref]bool),
		infos:     make(map[any]*fontInfo),
		adoptForm: func(any) *rawStream { return nil },
		readOnly:  true,
	}
	sc.scan(target, pi.resources, identityMatrix, 0)
	reading.Unread, reading.UnreadAt, reading.UnreadInWords = sc.unread, sc.unreadAt, sc.unreadInWords
	for _, t := range sc.targets {
		for _, span := range t.spans {
			if span.differs() {
				reading.Differing++
				reading.Spans = append(reading.Spans, span.reading())
			}
		}
	}
	return reading, nil
}

// differs reports a span whose replacement text and whose glyphs say
// different things: their letters and digits are not the same, the case
// of letters aside. What else they hold — spaces, hyphens, the dot a
// table of contents puts as the text of a leader drawn as a space — is
// no part of a word or a number, and a span that differs in that alone
// shows nothing its text does not say.
func (span *actualSpan) differs() bool {
	if !saysSomething(span.text) {
		return false
	}
	return !sameLetters(span.text, span.glyphText())
}

// glyphText is what the glyphs of a span read as.
func (span *actualSpan) glyphText() string {
	var glyphs strings.Builder
	for _, run := range span.runs {
		if run.glyphs != nil {
			glyphs.WriteString(run.glyphs.text)
		} else {
			glyphs.WriteString(run.Text)
		}
	}
	return glyphs.String()
}

// reading returns both readings of a span and the box its runs are
// drawn in.
func (span *actualSpan) reading() SpanReading {
	out := SpanReading{Text: span.text, Glyphs: span.glyphText()}
	for i, run := range span.runs {
		w := run.Width
		if w <= 0 {
			w = run.FontSize
		}
		box := [4]float64{run.X, run.Y - run.FontSize, run.X + w, run.Y + run.FontSize*0.3}
		if i == 0 {
			out.Box = box
			continue
		}
		out.Box[0], out.Box[1] = minF(out.Box[0], box[0]), minF(out.Box[1], box[1])
		out.Box[2], out.Box[3] = maxF(out.Box[2], box[2]), maxF(out.Box[3], box[3])
	}
	return out
}

// lettersOnly returns the letters and the digits of a text.
func lettersOnly(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, s)
}
