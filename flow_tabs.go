package gopdf

import (
	"math"
	"strings"
)

// The columns of a line.
//
// The paragraph engine reads a line as words with a space between
// them, and writes a line it changed again from those words. That is
// what running text is. A row of a table is not: its cells stand at
// places of their own, a column's width apart; so do a label and the
// value set in line after it, and a date at the right-hand margin of the
// line a name begins. Written again with a space where the gap was,
// every cell after the first moved up against the one before it — the
// amounts of a budget stood beside their labels, each row's somewhere
// else.
//
// So a wide gap is read as a space that knows where the word after it
// begins (FlowSpan.tabTo), and a line that is written again sets that
// word there (wrapKept), as a tab stop does. Where what is set before
// it has come to reach into its place, the word follows at a space, as
// every word did before; a page that can be written without that — with
// the caller's shorter stand-in — is (replaceFlows).

// wideGapPts is how far apart two words of a run's size stand, in
// points, for the gap between them to be a place on the line rather
// than a space in a sentence: three of the font's spaces and most of an
// em. The spaces of a justified line stretch to twice their width, and
// two are set after a full stop.
func wideGapPts(run *TextRun) float64 {
	return math.Max(3*run.spaceWidthPts(), 0.6*run.FontSize)
}

// runPlaces says where each byte of a run's text was drawn along its
// baseline, in points from the run's start: where it begins and where
// it ends. ok is false where the run's codes could not be placed.
func runPlaces(run *TextRun) (from, to []float64, ok bool) {
	if len(run.codeAt) == 0 || len(run.codeAt) != len(run.codeText) || len(run.codeW) != len(run.codeAt) {
		return nil, nil, false
	}
	from = make([]float64, 0, len(run.Text))
	to = make([]float64, 0, len(run.Text))
	for i, k := range run.codeText {
		for b := 0; b < k; b++ {
			from = append(from, (run.codeAt[i]+run.codeW[i]*float64(b)/float64(k))*run.emPts)
			to = append(to, (run.codeAt[i]+run.codeW[i]*float64(b+1)/float64(k))*run.emPts)
		}
	}
	if len(from) != len(run.Text) {
		return nil, nil, false
	}
	return from, to, true
}

// isGapByte reports a character a wide gap may be made of. A line end
// inside a run's text is a break of another kind (flowWords).
func isGapByte(c byte) bool { return c == ' ' || c == '\t' }

// lineSpans appends a line's runs to the paragraph's spans as newFlow
// reads them: a run's text as it stands, and a space where two runs or
// two pieces of one stand a word apart with none between them. The
// line reads character for character as it always has — a value is
// matched against it as the page's text gives it, its spaces counted.
// Where the gap between two words is a wide one, the spaces that stand
// there are a span of their own that carries the place of the word
// after it (FlowSpan.tabTo).
func (f *Flow) lineSpans(line flowLine) {
	head := line.runs[0]
	first := len(f.spans)
	add := func(run *TextRun, text string) {
		f.spans = append(f.spans, FlowSpan{Text: text, style: styleOf(run),
			FontName: run.FontName, FontSize: run.FontSize})
	}
	space := func(run *TextRun) {
		f.spans = append(f.spans, FlowSpan{Text: " ", style: styleOf(run), FontName: run.FontName})
	}
	// endAt is where the last word character read so far ends, across
	// the page; known says that could be told, and worded that the line
	// has a word before the place being read.
	endAt, known, worded := 0.0, false, false
	wide := func(run *TextRun, from, to float64) bool {
		return head.upright && run.upright && to-from >= wideGapPts(run)
	}
	// tab marks the span the line ends on — the spaces before the word
	// that begins at startAt — as a wide gap.
	tab := func(from, startAt float64) {
		last := &f.spans[len(f.spans)-1]
		last.tabTo, last.tabGap = pointsToTS(head, startAt-head.X), pointsToTS(head, startAt-from)
	}

	var prev *TextRun
	for _, run := range line.runs {
		if run.Text == "" {
			continue
		}
		text := run.Text
		from, to, placed := runPlaces(run)
		lead, trail := 0, len(text)
		for lead < len(text) && isGapByte(text[lead]) {
			lead++
		}
		for trail > lead && isGapByte(text[trail-1]) {
			trail--
		}
		start := 0
		// Between the run before and this one.
		if prev != nil {
			// A document may set a line one fragment at a time, with the
			// gaps that make the words carried by positioning rather than
			// by spaces. Reading those runs straight through gives
			// "ContractwithMarcoBianchi" and nothing matches. The gap is
			// judged by the rule extraction uses, so a paragraph reads
			// here the way PageText reports it.
			gap := run.X - (prev.X + prev.Width)
			apart := needsSpace(prev.Text, run.Text, gap, prev.spaceWidthPts())
			if apart {
				space(prev)
			}
			// A wide gap is a place of its own only where the line reads
			// two words there: by that rule, or by the spaces one of the
			// two runs has.
			if worded && known && lead < len(text) && (placed || lead == 0) &&
				wide(run, endAt, run.X+placeOf(from, lead)) {
				at := run.X + placeOf(from, lead)
				switch {
				case lead > 0:
					// The spaces this run begins with.
					add(run, text[:lead])
					tab(endAt, at)
					start = lead
				case apart:
					tab(endAt, at)
				case len(f.spans) > first:
					// The spaces the run before ends on, set apart from
					// its words.
					last := &f.spans[len(f.spans)-1]
					body := strings.TrimRight(last.Text, " \t")
					if ws := last.Text[len(body):]; ws != "" && !last.lineBreak {
						if body != "" {
							rest := *last
							last.Text = body
							rest.Text = ws
							f.spans = append(f.spans, rest)
						}
						tab(endAt, at)
					}
				}
			}
		}
		// Within the run. It can carry gaps of its own, where one
		// operation drew "9.2.1" and then moved the pen before
		// "Messaggio": the reader sees two words there and so must this,
		// or a replacement of the second one finds nothing to replace.
		// The pieces are read with the space between them that a gap
		// between two runs gets (splitAtGaps); and where two words of the
		// run stand a wide gap apart — by such a move, or by the spaces
		// between them — what stands between them is a span of its own
		// with the place of the second.
		cuts := map[int]bool{}
		last := 0
		for _, off := range run.spaceAt {
			if off <= last || off > len(text) {
				continue
			}
			cuts[off] = true
			last = off
		}
		for i := lead + 1; i <= len(text); i++ {
			// A place between two words: the spaces from a to b, or a
			// break at a with no character of its own.
			a := i
			if a < len(text) && !isGapByte(text[a]) && !cuts[a] {
				continue
			}
			b := a
			for b < len(text) && isGapByte(text[b]) {
				b++
			}
			isWide := b < len(text) && !isGapByte(text[a-1]) && placed &&
				wide(run, run.X+to[a-1], run.X+from[b])
			if isWide {
				add(run, text[start:a])
				start = a
			}
			for c := a; c <= b; c++ {
				if cuts[c] && c > start {
					add(run, text[start:c])
					space(run)
					start = c
				} else if cuts[c] && isWide {
					space(run) // the break stands where the gap begins
				}
			}
			if isWide {
				if b > start {
					add(run, text[start:b])
					start = b
				}
				// The gap's last span: the spaces before the word, or the
				// space read at a break with none.
				if n := len(f.spans); n > first && strings.Trim(f.spans[n-1].Text, " \t") == "" && f.spans[n-1].Text != "" {
					tab(run.X+to[a-1], run.X+from[b])
				}
			}
			if b > i {
				i = b
			}
		}
		add(run, text[start:])
		// Where the line's last word now ends.
		switch {
		case trail == lead:
			// all spaces: the word before them is still the last
		case placed:
			endAt, known, worded = run.X+to[trail-1], true, true
		case trail == len(text):
			endAt, known, worded = run.X+run.Width, true, true
		default:
			known, worded = false, true
		}
		prev = run
	}
}

// placeOf is where byte off of a run's text begins (runPlaces), and the
// run's own start where its bytes are not placed.
func placeOf(from []float64, off int) float64 {
	if off < len(from) {
		return from[off]
	}
	return 0
}
