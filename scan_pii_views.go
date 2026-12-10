package gopdf

import (
	"bytes"
	"fmt"
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// isPIIBreakHyphen reports whether r is a hyphen a word can end in at a line
// break.
func isPIIBreakHyphen(r rune) bool {
	switch r {
	case '-', '‐', '‑', '–', '—':
		return true
	}
	return false
}

// piiTextView is a reading of a string with some of its characters left
// out; orig gives, for every byte of text, the offset of the byte in the
// original string it was copied from.
type piiTextView struct {
	text string
	orig []int
}

// piiTextViews returns the joined readings of s, or nil when s has no
// break to join.
//
// A value a line break runs through reaches the PII rules with the break
// still in it: the page text gives "555-321-\n7788", and a report block
// that joined its lines gives "555-321- 7788". Neither matches a phone
// pattern, and the number went out in every export. Where a word ends in a
// hyphen and whitespace follows, two readings close the gap: one keeps the
// hyphen ("555-321-7788"), the other drops it, as a hyphenated word
// ("Zephy-" / "rus") is read ("Zephyrus").
func piiTextViews(s string) []piiTextView {
	type brk struct{ hyphen, ws, next int } // hyphen start, whitespace start, next word start
	var breaks []brk
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !isPIIBreakHyphen(r) || i == 0 {
			i += size
			continue
		}
		prev, _ := utf8.DecodeLastRuneInString(s[:i])
		j := i + size
		k := j
		for k < len(s) {
			wr, ws := utf8.DecodeRuneInString(s[k:])
			if !unicode.IsSpace(wr) {
				break
			}
			k += ws
		}
		if k > j && k < len(s) && !unicode.IsSpace(prev) {
			breaks = append(breaks, brk{i, j, k})
		}
		i = j
	}
	if len(breaks) == 0 {
		return nil
	}
	build := func(dropHyphen bool) piiTextView {
		var b strings.Builder
		orig := make([]int, 0, len(s))
		pos := 0
		for _, bk := range breaks {
			end := bk.ws
			if dropHyphen {
				end = bk.hyphen
			}
			b.WriteString(s[pos:end])
			for o := pos; o < end; o++ {
				orig = append(orig, o)
			}
			pos = bk.next
		}
		b.WriteString(s[pos:])
		for o := pos; o < len(s); o++ {
			orig = append(orig, o)
		}
		return piiTextView{text: b.String(), orig: orig}
	}
	return []piiTextView{build(false), build(true)}
}

// viewSpan maps a span of a view back to the original string.
func (v piiTextView) viewSpan(sp [2]int) [2]int {
	return [2]int{v.orig[sp[0]], v.orig[sp[1]-1] + 1}
}

// findSpansAcrossBreaks runs find over s and over its joined readings, and
// returns the matches as merged spans of s.
func findSpansAcrossBreaks(s string, find func(string) [][2]int) [][2]int {
	spans := find(s)
	for _, v := range piiTextViews(s) {
		for _, sp := range find(v.text) {
			if sp[1] > sp[0] {
				spans = append(spans, v.viewSpan(sp))
			}
		}
	}
	return mergePIISpans(spans)
}

// mergePIISpans sorts spans and merges the overlapping ones.
func mergePIISpans(spans [][2]int) [][2]int {
	if len(spans) == 0 {
		return nil
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i][0] != spans[j][0] {
			return spans[i][0] < spans[j][0]
		}
		return spans[i][1] > spans[j][1]
	})
	merged := make([][2]int, 0, len(spans))
	for _, sp := range spans {
		if n := len(merged); n > 0 && sp[0] < merged[n-1][1] {
			if sp[1] > merged[n-1][1] {
				merged[n-1][1] = sp[1]
			}
			continue
		}
		merged = append(merged, sp)
	}
	return merged
}

// tightPIIJoin reports whether OCR split one token into prev and cur: the
// two sit on one line with next to no gap between them, or one side of the
// split is an "@". Tesseract reads "alice@corp.example" as "alice" and
// "@corp.example" 1.9pt apart, where the words around them are 4-5pt apart;
// joined with a space, no e-mail pattern matched it and its pixels were
// left in the searchable scan.
func tightPIIJoin(prev, cur ConvertedWord) bool {
	minH := prev.H
	if cur.H < minH {
		minH = cur.H
	}
	if minH <= 0 {
		return false
	}
	dy := cur.Y - prev.Y
	if dy < 0 {
		dy = -dy
	}
	if dy > minH*0.6 {
		return false
	}
	gap := cur.X - (prev.X + prev.W)
	if gap < -minH || gap > minH*3 {
		return false
	}
	if strings.HasPrefix(cur.Text, "@") || strings.HasSuffix(prev.Text, "@") {
		return true
	}
	return gap <= minH*0.3
}

// joinConvertedWordsTight joins words[start:end] as joinConvertedWordsWindow
// does, but without a space between two words OCR split out of one token.
// It returns false when no pair in the window is such a split, since the
// result would then be the plain join.
func joinConvertedWordsTight(words []ConvertedWord, start, end int) (string, [][2]int, bool) {
	n := end - start
	ranges := make([][2]int, n)
	var b strings.Builder
	tight := false
	for i := 0; i < n; i++ {
		if i > 0 {
			if tightPIIJoin(words[start+i-1], words[start+i]) {
				tight = true
			} else {
				b.WriteByte(' ')
			}
		}
		lo := b.Len()
		b.WriteString(words[start+i].Text)
		ranges[i] = [2]int{lo, b.Len()}
	}
	return b.String(), ranges, tight
}

// matchPIIWordWindow reports whether a single PII match covers every word of
// words[start:end], trying the plain join, the hyphen-closed join and the
// tight join in turn. It returns the joined text and the span it matched.
func matchPIIWordWindow(words []ConvertedWord, start, end int, findSpans func(string) [][2]int) (string, [2]int, bool) {
	joined, ranges := joinConvertedWordsWindow(words, start, end, false)
	if sp, ok := spanCoversFullWindow(findSpans(joined), ranges); ok {
		return joined, sp, true
	}
	if end > start+1 && windowHasTrailingHyphen(words, start, end) {
		joinedH, rangesH := joinConvertedWordsWindow(words, start, end, true)
		if sp, ok := spanCoversFullWindow(findSpans(joinedH), rangesH); ok {
			return joinedH, sp, true
		}
	}
	if end > start+1 {
		if joinedT, rangesT, tight := joinConvertedWordsTight(words, start, end); tight {
			if sp, ok := spanCoversFullWindow(findSpans(joinedT), rangesT); ok {
				return joinedT, sp, true
			}
		}
	}
	return "", [2]int{}, false
}

// checkMetadataStripConformance refuses StripMetadata together with PDF/A or
// PDF/UA output. Both standards require the XMP metadata packet (PDF/A also
// the trailer /ID) that stripping removes, so the combination always failed
// the output's own verification, after the whole document had been read.
func checkMetadataStripConformance(opts ScanConvertOptions) error {
	strip := (opts.RedactPII != nil && opts.RedactPII.StripMetadata) ||
		(opts.PseudonymizePII != nil && opts.PseudonymizePII.StripMetadata)
	if !strip {
		return nil
	}
	var std []string
	if opts.PDFA != "" {
		std = append(std, "PDF/A-"+string(opts.PDFA))
	}
	if opts.PDFUA {
		std = append(std, "PDF/UA-1")
	}
	if opts.PDFUA2 {
		std = append(std, "PDF/UA-2")
	}
	if len(std) == 0 {
		return nil
	}
	return fmt.Errorf("gopdf: StripMetadata cannot be combined with %s output: "+
		"the standard requires the XMP metadata (and file identifier) that "+
		"stripping removes", strings.Join(std, " and "))
}

// residualPseudonyms returns the substitutions whose From value can still be
// read in pdfBytes, either as written or across a line break.
func residualPseudonyms(src *Reader, pdfBytes []byte, subs []Pseudonym) []Pseudonym {
	r, err := src.derived(pdfBytes)
	if err != nil {
		return nil
	}
	var readings []string
	for p := 0; p < r.NumPages(); p++ {
		txt, err := r.PageText(p)
		if err != nil || txt == "" {
			continue
		}
		readings = append(readings, txt)
		for _, v := range piiTextViews(txt) {
			readings = append(readings, v.text)
		}
	}
	var left []Pseudonym
	for _, s := range subs {
		for _, t := range readings {
			if strings.Contains(t, s.From) {
				left = append(left, s)
				break
			}
		}
	}
	return left
}

// pseudonymResidue reports whether any From value of subs can still be read.
func pseudonymResidue(src *Reader, pdfBytes []byte, subs []Pseudonym) bool {
	return len(residualPseudonyms(src, pdfBytes, subs)) > 0
}

// redactResidualPseudonyms removes the text of every value in left, as a
// redaction does, keeping the document's metadata (the redaction rules
// scrub matches from it).
func redactResidualPseudonyms(src *Reader, pdfBytes []byte, left []Pseudonym) ([]byte, error) {
	r, err := src.derived(pdfBytes)
	if err != nil {
		return nil, err
	}
	rd := Redact(r)
	rd.StripMetadata(false)
	for _, s := range left {
		rd.Text(s.From)
	}
	var buf bytes.Buffer
	if _, err := rd.WriteTo(&buf); err != nil {
		return nil, err
	}
	if residualPseudonyms(r, buf.Bytes(), left) != nil {
		return nil, fmt.Errorf("a value is still readable after redaction")
	}
	return buf.Bytes(), nil
}

type pseudonymRerun struct {
	out   []byte
	count int
}

// pseudonymizeAcrossLines runs the line-crossing pass of Pseudonymize on a
// fresh copy of r, and keeps its result only if no value is left readable.
func pseudonymizeAcrossLines(r *Reader, subs []Pseudonym) (pseudonymRerun, bool) {
	if r == nil || r.crypt != nil {
		return pseudonymRerun{}, false
	}
	raw, err := r.materialize()
	if err != nil {
		return pseudonymRerun{}, false
	}
	fresh, err := r.derived(raw)
	if err != nil {
		return pseudonymRerun{}, false
	}
	var buf bytes.Buffer
	res, err := pseudonymize(fresh, &buf, subs, true)
	if err != nil || pseudonymResidue(r, buf.Bytes(), subs) {
		return pseudonymRerun{}, false
	}
	return pseudonymRerun{out: buf.Bytes(), count: res.Total()}, true
}

// piiWindowPrefilter returns a test that tells, from the longest window of
// words a PII search starts at, whether any shorter window starting there
// can match: the plain and hyphen-closed joins of a shorter window are
// substrings of the longer one's, bounded by spaces. The test is loose (a
// credit-card candidate without its checksum, which a longer run of digit
// groups can fail where a shorter one passes) and is nil, meaning every
// window is tried, when a pattern is anchored to the start or end of the
// text.
//
// Without it every word of a page was tried as the start of up to twelve
// windows, each joined three ways and searched with every rule: scrubbing
// the report of a 120-page conversion took 27 s.
func piiWindowPrefilter(cfg piiResolvedConfig, literals []string) func(string) bool {
	for _, re := range cfg.patterns {
		if regexpAnchored(re) {
			return nil
		}
	}
	return func(s string) bool {
		texts := []string{s}
		for _, v := range piiTextViews(s) {
			texts = append(texts, v.text)
		}
		for _, t := range texts {
			if cfg.creditCard && piiCreditCardCandidateRe.MatchString(t) {
				return true
			}
			for _, re := range cfg.patterns {
				if re.MatchString(t) {
					return true
				}
			}
			for _, lit := range literals {
				if len(literalRanges(t, lit, matchWords)) > 0 {
					return true
				}
			}
		}
		return false
	}
}

// piiWindowCannotMatch reports whether no window words[start:e], e <= end,
// can match: the prefilter finds nothing in the window's joins, and no pair
// of its words is an OCR split joined without a space (whose join is not a
// substring of the longer one's).
func piiWindowCannotMatch(words []ConvertedWord, start, end int, may func(string) bool) bool {
	if may == nil {
		return false
	}
	for k := start + 1; k < end; k++ {
		if tightPIIJoin(words[k-1], words[k]) {
			return false
		}
	}
	joined, _ := joinConvertedWordsWindow(words, start, end, false)
	if may(joined) {
		return false
	}
	if windowHasTrailingHyphen(words, start, end) {
		if joinedH, _ := joinConvertedWordsWindow(words, start, end, true); may(joinedH) {
			return false
		}
	}
	return true
}

// regexpAnchored reports whether re matches at the start or end of the text
// or of a line (^, $, \A, \z), or cannot be parsed to tell.
func regexpAnchored(re *regexp.Regexp) bool {
	tree, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		return true
	}
	var walk func(*syntax.Regexp) bool
	walk = func(n *syntax.Regexp) bool {
		switch n.Op {
		case syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText:
			return true
		}
		for _, s := range n.Sub {
			if walk(s) {
				return true
			}
		}
		return false
	}
	return walk(tree)
}
