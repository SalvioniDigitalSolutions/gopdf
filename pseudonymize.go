package gopdf

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// Pseudonymization: swapping identifying text for tokens.
//
// This is not redaction, and not an edit either. Redaction takes content
// out and leaves a gap; an edit puts new text in but appends it, leaving
// the original readable in the revision underneath. Pseudonymization
// needs both halves — the token has to appear and the original has to be
// gone — so the substitution is reflowed into the page and the result is
// written as a fresh file rather than appended.
//
// Doing that in one call matters: the two steps are easy to write
// separately and easy to stop after the first, which produces a document
// that looks anonymous and hands the original back to anyone who
// truncates it at the first end-of-file marker.

// Pseudonym is one substitution: every occurrence of From becomes To.
type Pseudonym struct {
	From, To string
	// FitWidth keeps the whole token and makes it fit, instead of
	// re-wrapping the paragraph around it.
	//
	// When To would set wider than From did — measured with the replaced
	// occurrence's own font and size — To is set at a smaller size, so
	// that it takes exactly the width From took and every line break in
	// the paragraph stays where it was. It never enlarges: a token
	// narrower than what it replaces keeps its size, and the line gains
	// slack. It never goes below 45% of the run's size either; where
	// even that leaves the token wider, it is set at the floor and the
	// paragraph re-wraps as it otherwise would, because a token nobody
	// can read is the worse of the two failures.
	//
	// On a page that is laid out again, the paragraph's lines are kept
	// wherever their words still fit: a line a shorter token left short
	// does not take the first words of the next, an empty line stays
	// one, and a line nothing was replaced in is not written again.
	// What a line can no longer hold goes to the line under it. A page
	// with no room for the line that may cost is wrapped anew.
	//
	// Reverse drops it: restoring the original text has no width to fit.
	FitWidth bool
	// MinScale is how far FitWidth may shrink this token, as a fraction
	// of the size the run is set in. Zero means the default of 0.45.
	//
	// The default suits a marker meant to be read. It does not suit one
	// meant to be matched: a key-reversible stand-in is long by
	// construction, and dropped over a short word — "[[PII_LOCATION_001]]"
	// where "Milo" was — it needs a fifth of the size, not a half.
	// Refusing to go that small means the paragraph re-wraps, and a
	// caller who would rather have a small marker than a moved page can
	// say so here. The marker is still text: searchable, extractable,
	// and exactly what the key file holds.
	MinScale float64
	// FitFallback, with FitWidth, is a shorter stand-in for To, used
	// when even the floor cannot hold To in the room the occurrence
	// occupies — "[RED]" where "[REDACTED]" was asked. Without one, a
	// token the floor cannot hold sends the whole page to the
	// paragraph engine, whose re-wrap moves text; on a form-shaped
	// page it merges the form's lines. A caller who would rather keep
	// the page exactly as it was can name the shorter marker to fall
	// back to. The paragraph engine takes it too, on a page that came
	// to it for another reason and has no room for the lines To costs
	// there: set at the floor, To is a little wider than every short
	// value it stands for, and the paragraphs grow. Empty means no
	// fallback.
	FitFallback string
}

// floor is how far this substitution's token may be shrunk, as a
// fraction of the run's size.
func (s Pseudonym) floor() float64 {
	switch {
	case s.MinScale <= 0:
		return fitWidthFloor
	case s.MinScale > 1:
		return 1 // never enlarged, whatever is asked for
	case s.MinScale < minFitScale:
		return minFitScale
	}
	return s.MinScale
}

// PseudonymizeResult reports what a substitution pass did.
type PseudonymizeResult struct {
	// Replaced counts the paragraphs rewritten, per original string.
	Replaced map[string]int
	// Pages is how many pages were touched.
	Pages int
}

// Total returns the number of paragraphs rewritten across every mapping.
func (r PseudonymizeResult) Total() int {
	n := 0
	for _, v := range r.Replaced {
		n += v
	}
	return n
}

// Pseudonymize replaces identifying text with tokens throughout a
// document and writes the result.
//
// Each paragraph it changes is re-wrapped, so a token need not be the
// same length as the name it replaces, and each part of the paragraph
// keeps the styling it had. The output is a complete file rather than an
// incremental update, so the original text cannot be recovered from an
// earlier revision, and it is read back and checked before being handed
// over: if any original is still readable, Pseudonymize reports that and
// writes nothing.
//
// It reports an error, and writes nothing, if a document's fonts cannot
// represent a token — writing one that renders as blank boxes would be
// worse than declining.
func Pseudonymize(r *Reader, w io.Writer, subs []Pseudonym) (PseudonymizeResult, error) {
	res, err := pseudonymize(r, w, subs, false)
	if err == nil || !errors.Is(err, errResidue) || r == nil || r.crypt != nil {
		return res, err
	}
	// The read-back found a value still on a page. Where the value runs
	// over a line break the flow engine did not join — it joins the lines
	// it takes for one paragraph — the fitted plan takes it on the second
	// try, the bar engine's way (planAcrossLines). A copy that went
	// through the first time is never made this way; a copy that does not
	// go through the second time is refused as before, for what the first
	// try left.
	raw, merr := r.materialize()
	if merr != nil {
		return res, err
	}
	fresh, ferr := r.derived(raw)
	if ferr != nil {
		return res, err
	}
	var again bytes.Buffer
	res2, err2 := pseudonymize(fresh, &again, subs, true)
	if err2 != nil {
		return res, err
	}
	if _, werr := w.Write(again.Bytes()); werr != nil {
		return PseudonymizeResult{}, werr
	}
	return res2, nil
}

// errResidue marks a refusal of the read-back: a value is still readable.
var errResidue = errors.New("a value is still readable")

func pseudonymize(r *Reader, w io.Writer, subs []Pseudonym, acrossLines bool) (PseudonymizeResult, error) {
	var out PseudonymizeResult
	if r == nil {
		return out, fmt.Errorf("gopdf: no document to pseudonymize")
	}
	clean := make([]Pseudonym, 0, len(subs))
	for _, s := range subs {
		if s.From == "" {
			return out, fmt.Errorf("gopdf: a substitution has no text to replace")
		}
		if strings.Contains(s.To, s.From) {
			return out, fmt.Errorf("gopdf: replacing %q with %q would leave the "+
				"original inside the token", s.From, s.To)
		}
		if s.FitFallback != "" && strings.Contains(s.FitFallback, s.From) {
			return out, fmt.Errorf("gopdf: the fallback %q would leave the "+
				"original inside the token", s.FitFallback)
		}
		clean = append(clean, s)
	}
	if len(clean) == 0 {
		return out, fmt.Errorf("gopdf: no substitutions given")
	}
	// A document may have written the same words with a non-breaking
	// space or a soft hyphen, which extraction reports as it finds them.
	// Each mapping is expanded into those spellings, so a caller need not
	// know which one the producer chose.
	clean = withDocumentSpellings(r, expandAllVariants(clean))
	// Longer originals first, so replacing "Ada Lovelace" is not
	// pre-empted by a rule for "Ada".
	sort.SliceStable(clean, func(i, j int) bool {
		return len(clean[i].From) > len(clean[j].From)
	})
	out.Replaced = make(map[string]int, len(clean))

	u := Update(r)
	touched := make(map[int]bool)
	for i := 0; i < r.NumPages(); i++ {
		page, err := u.Page(i)
		if err != nil {
			return PseudonymizeResult{}, fmt.Errorf("gopdf: page %d: %w", i, err)
		}
		// A value drawn under replacement text that says something else
		// is in no text this writes again (actualtext.go).
		if err := page.valueUnderOtherText(clean, matchWords); err != nil {
			return PseudonymizeResult{}, fmt.Errorf("gopdf: page %d: %w", i, err)
		}
		// Every width-fitted substitution on the page is settled at once.
		// Each run is rewritten from the bytes the document holds, so
		// doing one mapping and then another would build the second
		// rewrite from the original operation and undo the first; and
		// the paragraph engine, which rebuilds whole paragraphs, would
		// write over any splice it followed.
		if counts, ok := page.replacePageFitted(clean, matchWords, acrossLines); ok {
			for from, n := range counts {
				out.Replaced[from] += n
				touched[i] = true
			}
			continue
		}
		// The paragraph engine takes one value after the other, longest
		// first. Two that cross — "Keller Treuhand Bern" and "Anna
		// Keller" in "Anna Keller Treuhand Bern" — left the shorter
		// one's own words standing once the longer had gone: "Anna
		// [[ORG_1]]". What they cover together is replaced as one.
		flow := clean
		if joined := crossingUnions(page, clean, matchWords); len(joined) > 0 {
			flow = append(joined, clean...)
		}
		for _, s := range flow {
			n, err := page.replaceTextFlowFit(s.From, s.To, s.FitWidth, s.floor(), s.FitFallback)
			if err != nil {
				return PseudonymizeResult{}, fmt.Errorf(
					"gopdf: replacing %q on page %d: %w", s.From, i, err)
			}
			if n > 0 {
				out.Replaced[s.From] += n
				touched[i] = true
			}
		}
	}
	out.Pages = len(touched)

	// The update carries the original text in the bytes it appends to, so
	// it is never what the caller receives; the rewrite drops it.
	var updated bytes.Buffer
	if _, err := u.WriteTo(&updated); err != nil {
		return PseudonymizeResult{}, err
	}
	reread, err := r.derived(updated.Bytes())
	if err != nil {
		return PseudonymizeResult{}, fmt.Errorf(
			"gopdf: the substituted document could not be read back: %w", err)
	}
	// The page text is only the visible half. A name also sits in the
	// metadata, in annotations, bookmarks and field values, none of which
	// is drawn and all of which is read back by anything that opens the
	// file.
	rw := newRewriter(reread)
	if err := scrubStrings(rw, clean); err != nil {
		return PseudonymizeResult{}, err
	}
	// And the strings content streams carry as operands — the
	// ActualText of tagged text, which is the page's words a second
	// time (pseudonymize_content.go).
	if err := scrubContentStrings(rw, clean); err != nil {
		return PseudonymizeResult{}, err
	}
	// The XML of an XFA form, and the copies of a page or an image a
	// file may carry beside what it draws (thumbnails, alternates,
	// producer private data).
	if err := scrubXFA(rw, clean); err != nil {
		return PseudonymizeResult{}, err
	}
	if err := stripLeakRoutesInGraph(rw); err != nil {
		return PseudonymizeResult{}, err
	}
	var final bytes.Buffer
	if _, err := rw.writeTo(&final); err != nil {
		return PseudonymizeResult{}, err
	}
	if err := checkPseudonymized(r, final.Bytes(), clean, out); err != nil {
		return PseudonymizeResult{}, err
	}
	if _, err := w.Write(final.Bytes()); err != nil {
		return PseudonymizeResult{}, err
	}
	return out, nil
}

// PseudonymizeFile is Pseudonymize between two paths.
func PseudonymizeFile(src, dst string, subs []Pseudonym) (PseudonymizeResult, error) {
	r, err := Open(src)
	if err != nil {
		return PseudonymizeResult{}, err
	}
	var buf bytes.Buffer
	res, err := Pseudonymize(r, &buf, subs)
	if err != nil {
		return res, err
	}
	// Written only once the substitution has proved itself, so a failure
	// cannot leave a half-anonymous file on disk.
	return res, os.WriteFile(dst, buf.Bytes(), 0o644)
}

// checkPseudonymized confirms that nothing a mapping was meant to remove
// can still be found — on the page, in a string anywhere in the object
// graph, or in a metadata packet — and that what was meant to replace it
// arrived.
func checkPseudonymized(src *Reader, out []byte, subs []Pseudonym, res PseudonymizeResult) error {
	r, err := src.derived(out)
	if err != nil {
		return fmt.Errorf("gopdf: the pseudonymized document could not be read back: %w", err)
	}
	where, err := findResidue(r, subs)
	if err != nil {
		return err
	}
	if where != "" {
		return &residueError{fmt.Sprintf("gopdf: %s; the output has been withheld", where)}
	}
	return checkTokensArrived(r, subs, res)
}

// checkTokensArrived confirms that a token a substitution reported
// writing can be read back off the page.
//
// Removing the original is half the job. A font that encodes the token's
// characters at codes meaning something else draws it as nonsense that
// still looks like text — "[[TOKEN_1]]" came out as "99PFKENJ1))" —
// and every check that only looks for the original passes, because the
// original is genuinely gone. What is left is a document quietly missing
// the thing it was supposed to say.
func checkTokensArrived(r *Reader, subs []Pseudonym, res PseudonymizeResult) error {
	var pages strings.Builder
	for i := 0; i < r.NumPages(); i++ {
		text, err := r.PageText(i)
		if err != nil {
			return fmt.Errorf("gopdf: page %d could not be read back: %w", i, err)
		}
		pages.WriteString(text)
		pages.WriteString("\n")
		pages.WriteString(r.annotationText(i))
		pages.WriteString("\n")
	}
	// A token long enough to need it is re-wrapped across lines, so the
	// comparison is made with runs of whitespace flattened: the point is
	// whether the words arrived, not where the lines fell.
	got := flattenSpace(dehyphenate(pages.String()))
	for _, s := range subs {
		if res.Replaced[s.From] == 0 || s.To == "" {
			continue // nothing was replaced, so nothing should have arrived
		}
		if strings.Contains(got, flattenSpace(s.To)) {
			continue
		}
		// The exact editor may have written the substitution's shorter
		// fallback instead; either token proves the words arrived.
		if s.FitFallback != "" && strings.Contains(got, flattenSpace(s.FitFallback)) {
			continue
		}
		return fmt.Errorf("gopdf: %q was removed but %q was not written in its "+
			"place; the document's font encodes it as something else, and the "+
			"output has been withheld", s.From, s.To)
	}
	return nil
}

// flattenSpace collapses every run of whitespace to a single space.
func flattenSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// Reverse returns the mappings that undo a substitution, for a caller
// holding the key.
//
// Feed them back through Pseudonymize to restore the original text:
//
//	key := []gopdf.Pseudonym{{From: "Ada Lovelace", To: "[[PII_NAME_1]]"}}
//	gopdf.Pseudonymize(r, w, key)                 // anonymize
//	gopdf.Pseudonymize(r2, w2, gopdf.Reverse(key)) // and back
//
// Only text is restored. A word an OCR engine found in a picture was
// removed by overwriting the pixels, and no key brings those back: the
// token drawn over the hole is all there is. Keep the key somewhere the
// pseudonymized document is not, or there was no point.
func Reverse(subs []Pseudonym) []Pseudonym {
	out := make([]Pseudonym, 0, len(subs))
	for _, s := range subs {
		out = append(out, Pseudonym{From: s.To, To: s.From})
	}
	return out
}

// Key is the record needed to undo a substitution: the mappings, and a
// note of what cannot be undone.
type Key struct {
	// Mappings are the substitutions as they were applied.
	Mappings []Pseudonym
	// PixelsDestroyed counts the words removed from images, which no key
	// restores.
	PixelsDestroyed int
}

// Reverse returns the mappings that undo this key's substitutions.
func (k Key) Reverse() []Pseudonym { return Reverse(k.Mappings) }

// Reversible reports whether everything this key describes can be undone.
// It is false once any pixels were overwritten.
func (k Key) Reversible() bool { return k.PixelsDestroyed == 0 }

// crossingUnions returns, for the values that cross on a page, a
// substitution for the whole stretch they cover together, carrying the
// longer value's token. subs is in the order it is applied in, longest
// first.
func crossingUnions(p *UpdatablePage, subs []Pseudonym, mode matchMode) []Pseudonym {
	var out []Pseudonym
	seen := map[string]bool{}
	for _, chain := range buildChains(p.runs) {
		type taken struct {
			at  [2]int
			sub Pseudonym
		}
		var held []taken
		for _, sub := range subs {
			for _, rg := range literalRanges(chain.text, sub.From, mode) {
				lo, hi, crossed, inside := rg[0], rg[1], -1, false
				for i, h := range held {
					if rg[0] >= h.at[1] || rg[1] <= h.at[0] {
						continue
					}
					if rg[0] >= h.at[0] && rg[1] <= h.at[1] {
						inside = true
						break
					}
					crossed = i
					if h.at[0] < lo {
						lo = h.at[0]
					}
					if h.at[1] > hi {
						hi = h.at[1]
					}
				}
				switch {
				case inside:
				case crossed < 0:
					held = append(held, taken{at: rg, sub: sub})
				default:
					held[crossed].at = [2]int{lo, hi}
					union := held[crossed].sub
					union.From = chain.text[lo:hi]
					if !seen[union.From] && !strings.Contains(union.To, union.From) {
						seen[union.From] = true
						out = append(out, union)
					}
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i].From) > len(out[j].From) })
	return out
}

// residueError is the read-back's refusal, with its own words.
type residueError struct{ msg string }

func (e *residueError) Error() string        { return e.msg }
func (e *residueError) Is(target error) bool { return target == errResidue }
