package gopdf

import "strings"

// text returns the extracted text with right-to-left lines in reading
// order. A PDF draws text where it shows, so a line of Arabic or Hebrew
// set by Word, LibreOffice, a browser, cairo or this package's scan
// converter has its glyphs in screen order, left to right, and was
// extracted backwards ("ةكرشلل يونسلا رﻳرقتلا" for "التقرير السنوي
// للشركة"), where Poppler and other readers give reading order.
//
// A line whose right-to-left glyphs were placed left to right is turned
// from screen order to reading order as a whole; one whose runs were
// placed right to left, each run in screen order, is turned run by run.
// Text a producer gave in reading order — /ActualText standing for
// several glyphs, such as a whole run drawn by DrawShapedText, and
// /ReversedChars — moves as one unit and keeps its own order. A glyph
// standing for several characters (a lam-alef ligature, by its ToUnicode
// map or a one-glyph /ActualText) is read in screen order with the
// glyphs around it, as Poppler reads it and as this package writes it.
func (ex *textExtractor) text() string {
	s := ex.sb.String()
	rtl := false
	for _, p := range ex.pieces {
		if p.rtl {
			rtl = true
			break
		}
	}
	if !rtl {
		return s
	}
	// Ties between the letters of a line go to the page's direction.
	pageRTL := strongRTLMajority(s, false)
	var out strings.Builder
	out.Grow(len(s))
	pi, li := 0, 0
	for start := 0; start <= len(s); {
		end := strings.IndexByte(s[start:], '\n')
		if end < 0 {
			end = len(s)
		} else {
			end += start
		}
		for pi < len(ex.pieces) && ex.pieces[pi].off < start {
			pi++
		}
		first := pi
		for pi < len(ex.pieces) && ex.pieces[pi].off < end {
			pi++
		}
		for li < len(ex.logical) && ex.logical[li][1] <= start {
			li++
		}
		lfirst := li
		for li < len(ex.logical) && ex.logical[li][0] < end {
			li++
		}
		ln := extractLine{text: s[start:end], base: start, pieces: ex.pieces[first:pi], logical: ex.logical[lfirst:li]}
		out.WriteString(ln.readingOrder(pageRTL))
		// A range may run on past the line's end; look at it again.
		if li > lfirst && ex.logical[li-1][1] > end {
			li--
		}
		if end == len(s) {
			break
		}
		out.WriteByte('\n')
		start = end + 1
	}
	return out.String()
}

// extractLine is one line of extracted text, starting at byte base of
// the page's text, with the glyph runs and reading-order ranges in it.
type extractLine struct {
	text    string
	base    int
	pieces  []extractPiece
	logical [][2]int
}

func (ln extractLine) readingOrder(pageRTL bool) string {
	rtl, backward := false, false
	for _, p := range ln.pieces {
		rtl = rtl || p.rtl
		backward = backward || p.backward
	}
	if !rtl {
		return ln.text
	}
	if !backward {
		return ln.visualToLogical(0, len(ln.text), pageRTL)
	}
	var b strings.Builder
	b.Grow(len(ln.text))
	b.WriteString(ln.text[:max(0, ln.pieces[0].off-ln.base)])
	for i, p := range ln.pieces {
		from, to := p.off-ln.base, len(ln.text)
		if i+1 < len(ln.pieces) {
			to = ln.pieces[i+1].off - ln.base
		}
		if p.rtl {
			// The space between runs stays between them.
			core := strings.TrimRight(ln.text[from:to], " ")
			b.WriteString(ln.visualToLogical(from, from+len(core), pageRTL))
			b.WriteString(ln.text[from+len(core) : to])
		} else {
			b.WriteString(ln.text[from:to])
		}
	}
	return b.String()
}

// Stand-ins for reading-order units while a line is reordered: letters
// of scripts that extracted text does not hold, right-to-left (Cypriot)
// and left-to-right (Linear B).
const (
	unitRTLBase = 0x10800
	unitLTRBase = 0x10000
	unitMax     = 50
)

// visualToLogical turns text[from:to] from screen order, left to right,
// into reading order. The bidirectional algorithm maps reading order to
// screen order, and for a line of one direction with runs of the other
// in it, applied to screen order it gives reading order back. The
// paragraph's direction is its first letter's (Unicode rule P2), which in
// screen order is at the left end of a left-to-right paragraph and the
// right end of a right-to-left one; when both ends or neither agree, it
// is the direction most letters have, ties going to the page's.
func (ln extractLine) visualToLogical(from, to int, pageRTL bool) string {
	seg := ln.text[from:to]
	// Each reading-order range inside the segment becomes one letter of
	// its direction, put back after reordering.
	var units []string
	var b strings.Builder
	pos := from
	for _, r := range ln.logical {
		a, z := r[0]-ln.base, r[1]-ln.base
		if a < pos || z > to || a >= z {
			continue
		}
		unit := ln.text[a:z]
		rtl, ltr := strongCounts(unit)
		if rtl+ltr == 0 {
			continue
		}
		if len(units) == unitMax {
			return seg
		}
		b.WriteString(ln.text[pos:a])
		if rtl >= ltr {
			b.WriteRune(rune(unitRTLBase + len(units)))
		} else {
			b.WriteRune(rune(unitLTRBase + len(units)))
		}
		units = append(units, unit)
		pos = z
	}
	b.WriteString(ln.text[pos:to])
	work := b.String()
	if len(units) > 0 && strings.ContainsFunc(seg, isReadingUnitRune) {
		return seg // the stand-ins would be confused with the text
	}
	dir := DirLTR
	if screenOrderRTL(work, pageRTL) {
		dir = DirRTL
	}
	out := reorderBiDi(work, dir)
	if len(units) == 0 {
		return out
	}
	var res strings.Builder
	res.Grow(len(out))
	for _, r := range out {
		switch {
		case r >= unitRTLBase && r < unitRTLBase+unitMax && int(r-unitRTLBase) < len(units):
			res.WriteString(units[r-unitRTLBase])
		case r >= unitLTRBase && r < unitLTRBase+unitMax && int(r-unitLTRBase) < len(units):
			res.WriteString(units[r-unitLTRBase])
		default:
			res.WriteRune(r)
		}
	}
	return res.String()
}

func isReadingUnitRune(r rune) bool {
	return (r >= unitRTLBase && r < unitRTLBase+unitMax) || (r >= unitLTRBase && r < unitLTRBase+unitMax)
}

// screenOrderRTL reports whether text in screen order is a right-to-left
// paragraph, as visualToLogical says.
func screenOrderRTL(s string, tie bool) bool {
	var first, last bidiClass
	seen := false
	for _, r := range s {
		switch c := classifyBidi(r); c {
		case bcR, bcAL, bcL:
			if !seen {
				first, seen = c, true
			}
			last = c
		}
	}
	ltrFits := seen && first == bcL
	rtlFits := seen && (last == bcR || last == bcAL)
	if ltrFits != rtlFits {
		return rtlFits
	}
	return strongRTLMajority(s, tie)
}

// strongCounts counts the right-to-left and left-to-right letters of s.
func strongCounts(s string) (rtl, ltr int) {
	for _, r := range s {
		switch classifyBidi(r) {
		case bcR, bcAL:
			rtl++
		case bcL:
			ltr++
		}
	}
	return rtl, ltr
}

// strongRTLMajority reports whether most of the letters of s are
// right-to-left, tie going to tie.
func strongRTLMajority(s string, tie bool) bool {
	rtl, ltr := strongCounts(s)
	if rtl == ltr {
		return tie
	}
	return rtl > ltr
}
