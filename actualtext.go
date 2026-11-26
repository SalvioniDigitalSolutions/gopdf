package gopdf

import (
	"bytes"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Replacement text.
//
// A stretch of a page's content can be wrapped in a marked-content
// sequence that says what it reads as:
//
//	/Span << /ActualText (154) >> BDC … EMC
//
// The text a reader takes from the page is then that string, not what
// the glyphs inside spell by their font's map. Acrobat and Word write it
// for a hyphen at a line end, for small capitals, for a tab; a font that
// shapes its text — one that sets a number in groups of three, or joins
// "tt" into one glyph — is written with it for every group, and its
// /ToUnicode map then gives a group's text to the first glyph and
// nothing to the others. Read by the map alone, such a page says
// something else than it shows: a tax number set as "07 654 320 154"
// read "0746543204.5", was not recognised, and stayed in the copy; where
// a value was recognised all the same, the glyphs that read as nothing
// were not among those taken out.
//
// So a span has two readings, and neither may hide the other:
//
//   - the replacement text, which is the text of the span where it says
//     something that can be seen and the glyphs do not say the same;
//   - what the glyphs spell, which is kept beside it and searched too
//     (glyphReading): replacement text is whatever the file's writer put
//     there, and a name drawn under a span that says something else is
//     still a name on the page.
//
// A span is one piece of text. Which glyph draws which of its characters
// is not said, so anything taken out of a span takes the span, and the
// replacement text of a span that lost a glyph is not carried over.

// actualSpan is one marked-content sequence that carries replacement
// text, in the content stream it stands in.
type actualSpan struct {
	// text is the replacement text.
	text string
	// propStart and propEnd are the byte span of the property operand of
	// the BDC that opens it, and props what that operand names: the
	// property list, written inline or held by the resources.
	propStart, propEnd int
	props              Dict
	// runs are the show-text operations inside it, in order, those that
	// read as nothing included.
	runs []*TextRun
	// applied says the replacement text is what the runs read (apply).
	applied bool
	// exact says that each code inside has one character of the
	// replacement text: there is one for each.
	exact bool
}

// glyphReading is what a run in a span read as before the span's
// replacement text was put over it.
type glyphReading struct {
	text             string
	codeText         []int
	spaceAt, tightAt []int
	pieces           []textPiece
}

// actualTextOf returns the replacement text of the property operand of a
// BDC, and the property list it stands in. The operand is the list
// itself or the name the resources hold it under.
func actualTextOf(r *Reader, resources any, operand any) (string, Dict, bool) {
	var props Dict
	switch v := operand.(type) {
	case Dict:
		props = v
	case Name:
		res, _ := r.resolve(resources).(Dict)
		named, _ := r.resolve(res["Properties"]).(Dict)
		props, _ = r.resolve(named[v]).(Dict)
	}
	if props == nil {
		return "", nil, false
	}
	s, ok := r.resolve(props["ActualText"]).(String)
	if !ok {
		return "", nil, false
	}
	return decodeTextString(s), props, true
}

// saysSomething reports replacement text with a character in it that a
// reader sees: not empty, not blanks, not control characters, not a soft
// hyphen. A span whose replacement text says nothing of the kind — the
// space between two words, the tab before a heading, the marker a layout
// program puts where the page number is drawn, the soft hyphen over the
// hyphen of a word broken at a line end — reads as its glyphs do.
func saysSomething(s string) bool {
	for _, r := range s {
		switch {
		case unicode.IsSpace(r), unicode.IsControl(r), r == 0x00AD, r == 0x200B, r == 0xFEFF:
		default:
			return true
		}
	}
	return false
}

// replacementReads reports whether replacement text is the text of its
// span: it says something, and something else than the glyphs do
// (saysTheSame).
func replacementReads(replacement, glyphs string) bool {
	return saysSomething(replacement) && !saysTheSame(replacement, glyphs)
}

// saysTheSame reports replacement text that says what the glyphs under
// it read as: the same letters and digits, the case of letters aside,
// in as many characters — or no letter and no digit in either. They
// differ, if at all, in which mark stands where a mark stands, and the
// span then reads as its glyphs do, as it always did:
//
//   - small capitals are written as capitals under replacement text in
//     small letters, and the page shows capitals;
//
//   - a writer puts "-" over the non-breaking hyphen it draws in a
//     telephone number. The same number stands on another page of the
//     document with its hyphen as it is drawn, and a value is looked
//     for as it was read: read as the replacement text here, it was
//     found on the one page and not on the other, where only the glyphs
//     spelled it, and a replacement in place was refused
//     (valueUnderOtherText) in a document that had always been saved;
//
//   - a table of contents puts "." or " . " over the space of a leader:
//     marks over a mark, whatever their number.
//
//   - a writer notes where a line may break: "5" and a soft hyphen over
//     the "5" of "15–17". Characters that are not shown (shownCount) are
//     no part of the count.
//
// Replacement text with letters or digits in another number of
// characters says something else even where the letters agree: a font
// that shapes its text reads the joined "tt" as "tt." by its map, and
// the replacement text "tt" is what the page shows.
func saysTheSame(replacement, glyphs string) bool {
	if !sameLetters(replacement, glyphs) {
		return false
	}
	return lettersOnly(replacement) == "" || shownCount(replacement) == shownCount(glyphs)
}

// shownCount is the number of characters of a text that a page shows or
// leaves room for: all but control codes, the soft hyphen, the zero-width
// space and the byte-order mark.
func shownCount(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) || r == 0x00AD || r == 0x200B || r == 0xFEFF {
			continue
		}
		n++
	}
	return n
}

// sameLetters reports two texts with the same letters and digits, the
// case of letters aside: they differ, if at all, in spaces, hyphens and
// other marks.
func sameLetters(a, b string) bool {
	return strings.EqualFold(lettersOnly(a), lettersOnly(b))
}

// (apply reads it also where both say the same and a glyph inside reads
// as nothing: the text is then the same, and the glyph is spoken for.)

// apply puts the span's replacement text over its runs where it is the
// text of the span. What the runs read before is kept with each
// (glyphReading).
//
// Where the span has as many codes as its text has characters, each code
// reads as its character. Anywhere else the whole text stands at the last
// code and the others read as nothing: which glyph draws what is not
// known, and with the text at the last code, a range that covers it
// takes every code of the run (codeSlice gives a code that wrote nothing
// to the character after it).
func (span *actualSpan) apply() {
	var glyphs strings.Builder
	codes := 0
	for _, run := range span.runs {
		glyphs.WriteString(run.Text)
		codes += len(run.codeText)
	}
	silent := false
	for _, run := range span.runs {
		for _, n := range run.codeText {
			silent = silent || n == 0
		}
	}
	// Where the glyphs say the same, the replacement text still speaks
	// for those among them that read as nothing: the map of a font that
	// shapes its text gives a group's text to its first glyph.
	if codes == 0 || !saysSomething(span.text) || (saysTheSame(span.text, glyphs.String()) && !silent) {
		return
	}
	span.applied = true
	span.exact = utf8.RuneCountInString(span.text) == codes
	rest := span.text
	last := -1
	for i, run := range span.runs {
		if len(run.codeText) > 0 {
			last = i
		}
	}
	for i, run := range span.runs {
		run.glyphs = &glyphReading{
			text: run.Text, codeText: run.codeText,
			spaceAt: run.spaceAt, tightAt: run.tightAt,
			pieces: append([]textPiece(nil), run.pieces...),
		}
		codeText := make([]int, len(run.codeText))
		var text strings.Builder
		switch {
		case span.exact:
			for k := range codeText {
				_, size := utf8.DecodeRuneInString(rest)
				text.WriteString(rest[:size])
				codeText[k] = size
				rest = rest[size:]
			}
		case i == last:
			text.WriteString(span.text)
			codeText[len(codeText)-1] = len(span.text)
		}
		run.Text, run.codeText = text.String(), codeText
		// The gaps were found in the glyphs' reading; the replacement
		// text holds its own spaces.
		run.spaceAt, run.tightAt = nil, nil
		for p := range run.pieces {
			if p >= len(run.pieceCodes) {
				run.pieces[p].from, run.pieces[p].to = 0, 0
				continue
			}
			from, to := 0, 0
			for k, n := range codeText {
				if k < run.pieceCodes[p][0] {
					from += n
				}
				if k < run.pieceCodes[p][1] {
					to += n
				}
			}
			run.pieces[p].from, run.pieces[p].to = from, to
		}
	}
}

// inSpanAsOne reports a run that stands in a span whose replacement text
// is not shared out code by code: any part of it is all of it.
func (run *TextRun) inSpanAsOne() bool {
	return run.span != nil && run.span.applied && !run.span.exact
}

// glyphRun returns a run in a span as its glyphs read, for matching: the
// same operation in the same place, with the text it had before the
// replacement text was put over it. nil for a run whose glyphs read as
// nothing.
func (run *TextRun) glyphRun() *TextRun {
	if run.glyphs == nil || run.glyphs.text == "" {
		return nil
	}
	g := *run
	g.Text, g.codeText = run.glyphs.text, run.glyphs.codeText
	g.spaceAt, g.tightAt = run.glyphs.spaceAt, run.glyphs.tightAt
	g.pieces = run.glyphs.pieces
	g.glyphs, g.glyphOf = nil, run
	return &g
}

// glyphReadingRuns returns a page's runs as the glyphs read: every span
// whose replacement text was put over its runs is given as those runs
// read before. nil when no span on the page reads otherwise than its
// glyphs do.
func glyphReadingRuns(runs []*TextRun) []*TextRun {
	some := false
	for _, run := range runs {
		if run.span != nil && run.span.applied {
			some = true
			break
		}
	}
	if !some {
		return nil
	}
	out := make([]*TextRun, 0, len(runs))
	done := map[*actualSpan]bool{}
	for _, run := range runs {
		if run.span == nil || !run.span.applied {
			out = append(out, run)
			continue
		}
		if done[run.span] {
			continue
		}
		done[run.span] = true
		// Every run of the span, also those the replacement text left
		// with nothing and the page's runs no longer hold.
		for _, member := range run.span.runs {
			if g := member.glyphRun(); g != nil {
				out = append(out, g)
			}
		}
	}
	return out
}

// spansTakenWhole makes whole what was found in spans: a span one of
// whose runs holds a match, in the replacement text or in the glyphs'
// reading (found over glyphReadingRuns), is taken with every run it has.
// The runs of such spans that read as nothing, and so stand in no list
// of the page's runs, are returned to be taken out as they are.
func spansTakenWhole(matched, inGlyphs map[*TextRun][][2]int) (unread []*TextRun) {
	hit := map[*actualSpan]bool{}
	for run, ranges := range matched {
		if run.span != nil && run.span.applied && len(ranges) > 0 {
			hit[run.span] = true
		}
	}
	for ghost, ranges := range inGlyphs {
		if len(ranges) == 0 {
			continue
		}
		if ghost.glyphOf == nil {
			// A run outside any span, found in the reading it has
			// either way.
			matched[ghost] = append(matched[ghost], ranges...)
			continue
		}
		hit[ghost.glyphOf.span] = true
	}
	for span := range hit {
		for _, run := range span.runs {
			if run.Text == "" {
				unread = append(unread, run)
				continue
			}
			matched[run] = [][2]int{{0, len(run.Text)}}
		}
	}
	return unread
}

// settledSplices returns the edits of a content stream with what its
// spans ask for: a span one of whose runs is edited keeps no run as it
// was — what the edit did not write again is taken out — and its
// replacement text goes from the BDC that opens it.
func (t *editTarget) settledSplices() []splice {
	if len(t.spans) == 0 || len(t.splices) == 0 {
		return t.splices
	}
	edited := func(run *TextRun) bool {
		for _, sp := range t.splices {
			if sp.start < run.end && sp.end > run.start {
				return true
			}
		}
		return false
	}
	out := t.splices
	for _, span := range t.spans {
		touched := false
		for _, run := range span.runs {
			if edited(run) {
				touched = true
				break
			}
		}
		if !touched {
			continue
		}
		if span.applied {
			for _, run := range span.runs {
				if !edited(run) {
					out = append(out[:len(out):len(out)], splice{run.start, run.end, nil})
				}
			}
		}
		out = append(out[:len(out):len(out)], splice{span.propStart, span.propEnd, withoutActualText(span.props)})
	}
	return out
}

// withoutActualText writes a property list without its replacement text,
// as the operand of a BDC: the entries a content stream may hold inline
// are kept, the others (a reference to an object) are left out.
func withoutActualText(props Dict) []byte {
	kept := Dict{}
	for k, v := range props {
		if k == "ActualText" {
			continue
		}
		switch v.(type) {
		case int64, float64, bool, Name, String:
			kept[k] = v
		}
	}
	var b bytes.Buffer
	writeValue(&b, kept, &writeCtx{exactReals: true})
	return b.Bytes()
}

// errUnderOtherText refuses a replacement in place: a value is drawn by
// the glyphs of a span whose replacement text says something else. The
// text the page is written again from does not hold it; taking it out
// (Redactor) reads both.
var errUnderOtherText = errors.New("a value is drawn under replacement text that says something else")

// valueUnderOtherText reports a value found in what the glyphs of a span
// read and not in that span's replacement text.
func (p *UpdatablePage) valueUnderOtherText(subs []Pseudonym, mode matchMode) error {
	alt := glyphReadingRuns(p.runs)
	if alt == nil {
		return nil
	}
	hits := func(runs []*TextRun) map[*actualSpan]bool {
		out := map[*actualSpan]bool{}
		for _, chain := range append(buildChains(runs), hyphenSplitChains(runs)...) {
			for _, sub := range subs {
				if sub.From == "" {
					continue
				}
				for _, rg := range chain.matchRanges(sub.From, mode) {
					for run := range chain.chainRanges(rg[0], rg[1]) {
						switch {
						case run.glyphOf != nil:
							out[run.glyphOf.span] = true
						case run.span != nil && run.span.applied:
							out[run.span] = true
						}
					}
				}
			}
		}
		return out
	}
	inText := hits(p.runs)
	for span := range hits(alt) {
		if !inText[span] {
			return errUnderOtherText
		}
	}
	return nil
}
