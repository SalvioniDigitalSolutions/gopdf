package gopdf

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// Marked content for the text of detected links in converted paragraphs.
//
// A tagged paragraph is normally one marked-content sequence owned by its
// structure leaf. When it holds detected links, ISO 32000-1 §14.8.4.4.2 wants
// each link's text inside a /Link element together with the annotation, and
// a marked-content sequence cannot be nested in another that is a structure
// content item (§14.7.4.2). So such a paragraph is written as a series of
// sequences instead: paragraph text, link text, paragraph text, each with
// its own MCID. Sequences that cut through a line open and close inside
// that line's text object, as §14.6 requires. Page.tagKids records the
// series for the writer, keyed by the paragraph's own MCID.

// lineLinkRange is a detected link in one line: its visible text at
// [start, end) of the line's text and its index in Page.links.
type lineLinkRange struct {
	start, end int
	text       string
	fromSpans  bool
	link       int
}

// lineLinkSplit asks emitConvertedLineTagged to give the links of one line
// their own marked content.
type lineLinkSplit struct {
	ts     *tagSplitter
	ranges []lineLinkRange
}

// cutsFor returns the link ranges, sorted, when the line's glyph runs
// (joined) spell the text the links were measured in; otherwise nil.
func (s *lineLinkSplit) cutsFor(plainSpans bool, joined string) []lineLinkRange {
	if s == nil || !plainSpans || len(s.ranges) == 0 {
		return nil
	}
	cuts := append([]lineLinkRange(nil), s.ranges...)
	sort.Slice(cuts, func(i, j int) bool { return cuts[i].start < cuts[j].start })
	prevEnd := 0
	for _, c := range cuts {
		if !c.fromSpans || c.start < prevEnd || c.end <= c.start || c.end > len(joined) ||
			joined[c.start:c.end] != c.text {
			return nil
		}
		prevEnd = c.end
	}
	return cuts
}

// detectedLinkContents is the alternate description of a detected link
// (ISO 14289-1 §7.18.5): its visible text, said to be an address for a
// mail link. The prefix keeps the description from vanishing when PII
// redaction later scrubs the address out of every string in the file.
func detectedLinkContents(lk detectedLink) string {
	text := strings.TrimSpace(lk.text)
	if text == "" {
		text = lk.URL
	}
	if strings.HasPrefix(lk.URL, "mailto:") {
		return "Email " + strings.TrimPrefix(text, "mailto:")
	}
	return text
}

func splitTagger(s *lineLinkSplit) *tagSplitter {
	if s == nil {
		return nil
	}
	return s.ts
}

// tagSplitter hands out the marked-content sequences of one paragraph and
// records them, in order, in Page.tagKids under the paragraph's own MCID,
// which the first sequence reuses.
type tagSplitter struct {
	p      *Page
	role   string
	key    int
	used   bool
	opened bool // a paragraph sequence outside text objects is open
}

func (ts *tagSplitter) alloc() int {
	if !ts.used {
		ts.used = true
		return ts.key
	}
	m := ts.p.nextMCID
	ts.p.nextMCID++
	return m
}

func (ts *tagSplitter) add(k structKid) {
	if ts.p.tagKids == nil {
		ts.p.tagKids = make(map[int][]structKid)
	}
	ts.p.tagKids[ts.key] = append(ts.p.tagKids[ts.key], k)
}

// open starts a paragraph sequence outside any text object, unless one is
// already open.
func (ts *tagSplitter) open() {
	if ts.opened {
		return
	}
	m := ts.alloc()
	ts.add(structKid{mcid: m, link: -1})
	ts.p.op("/%s << /MCID %d >> BDC", ts.role, m)
	ts.opened = true
}

func (ts *tagSplitter) close() {
	if ts.opened {
		ts.p.op("EMC")
		ts.opened = false
	}
}

// inlineTagger writes a line's glyph runs, switching marked-content
// sequences inside the text object wherever a link's text starts or ends.
type inlineTagger struct {
	ts    *tagSplitter
	cuts  []lineLinkRange
	pos   int // byte offset of the next run in the line's text
	owner int // cut index of the open sequence, -1 for paragraph text
	open  bool
}

// at returns the cut owning the text at the current position (-1 for
// paragraph text) and how many of the next n bytes it owns.
func (it *inlineTagger) at(n int) (owner, run int) {
	owner, run = -1, n
	for ci, c := range it.cuts {
		switch {
		case it.pos >= c.start && it.pos < c.end:
			owner, run = ci, min(run, c.end-it.pos)
		case c.start > it.pos:
			run = min(run, c.start-it.pos)
		}
	}
	return owner, run
}

// boundary closes the open sequence when the next run starts a different
// one, so state operators written before that run stay outside it.
func (it *inlineTagger) boundary(b *strings.Builder) {
	if it.open {
		if owner, _ := it.at(1); owner != it.owner {
			it.close(b)
		}
	}
}

func (it *inlineTagger) write(b *strings.Builder, doc *Document, f *Font, text string) {
	for len(text) > 0 {
		owner, n := it.at(len(text))
		if !it.open || owner != it.owner {
			it.close(b)
			m := it.ts.alloc()
			if owner < 0 {
				it.ts.add(structKid{mcid: m, link: -1})
				fmt.Fprintf(b, " /%s << /MCID %d >> BDC", it.ts.role, m)
			} else {
				it.ts.add(structKid{mcid: m, link: it.cuts[owner].link})
				fmt.Fprintf(b, " /Link << /MCID %d >> BDC", m)
			}
			it.owner, it.open = owner, true
		}
		fmt.Fprintf(b, " %s", encodeCleanTj(doc, f, text[:n]))
		text = text[n:]
		it.pos += n
	}
}

func (it *inlineTagger) close(b *strings.Builder) {
	if it.open {
		b.WriteString(" EMC")
		it.open = false
	}
}

func hasLineLinks(links [][]lineLinkRange) bool {
	for _, l := range links {
		if len(l) > 0 {
			return true
		}
	}
	return false
}

// paragraphTagRole is the marked-content tag of a paragraph, matching the
// structure type buildPageStructElems gives it.
func paragraphTagRole(para convParagraph) string {
	if para.role != "" {
		return para.role
	}
	if para.inTable {
		return "TD"
	}
	return "P"
}

// recordTagRect notes where a tagged paragraph sits on the page, so the
// writer can nest annotations over its text (highlights, footnote and
// contents links) in its structure element.
func recordTagRect(p *Page, mcid int, para convParagraph) {
	x0, y0 := math.Inf(1), math.Inf(1)
	x1, y1 := math.Inf(-1), math.Inf(-1)
	for _, l := range para.lines {
		top, bottom := l.y0Pt, l.y1Pt
		if bottom <= top {
			size := l.fontSizePt
			if size <= 0 {
				size = para.fontSizePt
			}
			top, bottom = l.baselinePt-size*0.8, l.baselinePt+size*0.2
		}
		x0, x1 = math.Min(x0, l.x0Pt), math.Max(x1, l.x1Pt)
		y0, y1 = math.Min(y0, top), math.Max(y1, bottom)
	}
	if x1 <= x0 || y1 <= y0 {
		return
	}
	if p.tagRects == nil {
		p.tagRects = make(map[int][4]float64)
	}
	p.tagRects[mcid] = [4]float64{x0, y0, x1, y1}
}

// emitParagraphWithLinkTags writes a tagged paragraph whose lines hold
// detected links: lines without links go into paragraph sequences opened
// outside the text objects, lines with links are cut into paragraph and
// /Link sequences inside theirs. A link whose text cannot be cut out still
// gets its /Link element, holding only the annotation, after the text.
func emitParagraphWithLinkTags(doc *Document, p *Page, fm *scanFontManager,
	para convParagraph, invisible, emitDecorations, shapeBiDi bool, mcid int,
	links [][]lineLinkRange) {

	ts := &tagSplitter{p: p, role: paragraphTagRole(para), key: mcid}
	for li, line := range para.lines {
		var ranges []lineLinkRange
		if li < len(links) {
			ranges = links[li]
		}
		if len(ranges) == 0 {
			ts.open()
			emitConvertedLineTagged(doc, p, fm, line, para.fontSizePt, invisible, emitDecorations, shapeBiDi, nil)
			continue
		}
		ts.close()
		if !emitConvertedLineTagged(doc, p, fm, line, para.fontSizePt, invisible, emitDecorations, shapeBiDi,
			&lineLinkSplit{ts: ts, ranges: ranges}) {
			for _, r := range ranges {
				ts.add(structKid{mcid: -1, link: r.link})
			}
		}
	}
	ts.close()
}
