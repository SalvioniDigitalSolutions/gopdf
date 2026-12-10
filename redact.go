package gopdf

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Redaction removes content from a document permanently.
//
// The distinction that matters: covering something with a black rectangle
// hides it from a reader and leaves it in the file, where any parser will
// still hand it over. Redaction here deletes the content — the glyphs
// come out of the content stream, the pixels come out of the image, the
// annotation is dropped — and the result is written as a fresh file
// rather than appended as an incremental update, so the original bytes do
// not survive alongside the new ones.

// RedactionKind says what a mark will remove.
type RedactionKind string

const (
	// RedactText marks glyphs in a content stream.
	RedactText RedactionKind = "text"
	// RedactImage marks all or part of an image's pixels.
	RedactImage RedactionKind = "image"
	// RedactAnnotation marks an annotation, with whatever text it holds.
	RedactAnnotation RedactionKind = "annotation"
	// RedactPath marks vector artwork.
	RedactPath RedactionKind = "path"
	// RedactImageText marks words an OCR engine read inside an image.
	RedactImageText RedactionKind = "image-text"
	// RedactCopy marks a second copy of the page or an image — a
	// thumbnail, an alternate, a producer's private cache — dropped
	// because it would still show what was removed.
	RedactCopy RedactionKind = "copy"
)

// RedactionMark describes one piece of content that will be removed.
// Marks are what a caller should show for review before writing, since
// afterwards the content is gone.
type RedactionMark struct {
	// Kind is what sort of content this is.
	Kind RedactionKind
	// Page is the 0-based page index.
	Page int
	// X, Y, W and H bound the affected area, in points from the
	// top-left of the page.
	X, Y, W, H float64
	// Text is the text that will be removed, where the content has any.
	Text string
	// Partial reports that only part of the object is affected: some
	// characters of a run, or a region of an image.
	Partial bool
}

// rect is an axis-aligned rectangle in top-left page coordinates.
type rect struct{ x0, y0, x1, y1 float64 }

func (r rect) intersects(o rect) bool {
	return r.x0 < o.x1 && o.x0 < r.x1 && r.y0 < o.y1 && o.y0 < r.y1
}

func (r rect) contains(o rect) bool {
	return r.x0 <= o.x0 && r.y0 <= o.y0 && r.x1 >= o.x1 && r.y1 >= o.y1
}

func (r rect) valid() bool { return r.x1 > r.x0 && r.y1 > r.y0 }

// Redactor collects what to remove from a document and writes the
// redacted result. Create one with Redact, mark content with Area, Text,
// Pattern, Match or Image, then call Save or WriteTo.
//
// A Redactor is not safe for concurrent use.
type Redactor struct {
	r *Reader

	areas    map[int][]rect
	bars     map[int][]redactBar // boxes to paint, derived while planning
	literals []string
	patterns []*regexp.Regexp
	matchFn  func(*TextRun) bool
	images   []ImageRef

	// ocr, when set, reads the text in images so the literal and pattern
	// rules also reach words in a scan.
	ocr        OCREngine
	ocrMinConf float64
	// ocrAlone, when set, says which words of a longer literal may match
	// by themselves in an image. See SetOCRWordFilter.
	ocrAlone func(word string) bool
	// label is written into each bar, and labelColor is its colour.
	label        string
	tokens       []Pseudonym
	labelColor   Color
	labelFontRef Ref

	fill   Color
	verify bool
	// substrings relaxes matching so a literal is found inside a longer
	// word, which is what this package used to do.
	substrings   bool
	overlay      bool
	stripMeta    bool
	keepAnnots   bool
	planned      bool
	marks        []RedactionMark
	rw           *rewriter
	nextNum      int
	removedText  []string
	partialPaths int
	err          error

	// Forms a page rewrote as its own copy (see planPage): the splices
	// every page made to each original, the original's decoded stream,
	// and which originals some page still draws unchanged.
	formSplices map[int][]splice
	formBase    map[int]*rawStream
	formKept    map[int]bool
}

// Redact opens a document for redaction.
func Redact(r *Reader) *Redactor {
	return &Redactor{
		r:          r,
		areas:      make(map[int][]rect),
		bars:       make(map[int][]redactBar),
		fill:       Black,
		labelColor: White,
		overlay:    true,
		verify:     true,
		stripMeta:  true,
	}
}

// Area marks a rectangle on a page. Every piece of content that falls
// inside it is removed: text, images, vector artwork and annotations.
// Coordinates are in points from the top-left of the page.
func (rd *Redactor) Area(page int, x, y, w, h float64) {
	if w <= 0 || h <= 0 {
		return
	}
	rd.areas[page] = append(rd.areas[page], rect{x, y, x + w, y + h})
	rd.planned = false
}

// Text marks every occurrence of a literal string, on every page. The
// match is made against the text as extracted, so it sees the document's
// reading order rather than its visual layout.
// Text marks every occurrence of a literal string, on every page.
//
// An occurrence counts where the literal stands on its own: "Rossi" is
// found in "Sig. Rossi," and not inside "Rossini". For personal data
// removing too much is the lesser mistake, but removing the wrong thing
// is still a mistake, and a surname inside a longer surname is the wrong
// thing. MatchSubstrings turns that off.
//
// The literal is also sought in the spellings a document might have used
// instead — a non-breaking space for a space, a soft hyphen for a hyphen
// — so a caller need not know which the producer chose.
func (rd *Redactor) Text(s string) {
	if s == "" {
		return
	}
	for _, v := range expandVariants(Pseudonym{From: s}) {
		rd.literals = append(rd.literals, v.From)
	}
	rd.planned = false
}

// MatchSubstrings finds a literal wherever it appears, including inside a
// longer word. It is off by default.
func (rd *Redactor) MatchSubstrings(on bool) {
	rd.substrings = on
	rd.planned = false
}

// mode returns how strictly this redaction matches.
func (rd *Redactor) mode() matchMode {
	if rd.substrings {
		return matchAnywhere
	}
	return matchWords
}

// Pattern marks every match of a regular expression. Use it for the
// shapes personal data comes in — account numbers, dates of birth, email
// addresses.
func (rd *Redactor) Pattern(re *regexp.Regexp) {
	if re == nil {
		return
	}
	rd.patterns = append(rd.patterns, re)
	rd.planned = false
}

// Match marks whole runs chosen by a callback, for decisions the other
// methods cannot express — a particular font, a position, a size.
func (rd *Redactor) Match(fn func(*TextRun) bool) {
	rd.matchFn = fn
	rd.planned = false
}

// Image marks an entire image for removal, wherever it is drawn.
func (rd *Redactor) Image(img ImageRef) {
	rd.images = append(rd.images, img)
	rd.planned = false
}

// SetFill sets the colour of the box painted over a redacted area. The
// default is black.
func (rd *Redactor) SetFill(c Color) { rd.fill = c }

// SetVerify controls whether the written document is read back and
// checked. It is on by default: a redaction that quietly leaves one
// occurrence behind is the worst way for this to fail, so the result is
// proved rather than assumed. Turn it off only where the cost of parsing
// the output again matters more than that.
func (rd *Redactor) SetVerify(on bool) { rd.verify = on }

// SetOverlay controls whether a box is painted over each redacted area.
// It is on by default, so a redaction is visible as one. Turning it off
// still removes the content; it just leaves no mark.
func (rd *Redactor) SetOverlay(on bool) { rd.overlay = on }

// StripMetadata controls whether the document information dictionary and
// XMP metadata stream are discarded. They are, by default: metadata
// routinely carries author names, file paths and earlier titles that the
// visible content no longer does.
func (rd *Redactor) StripMetadata(on bool) { rd.stripMeta = on }

// KeepAnnotations leaves annotations in place even where they fall inside
// a redacted area. Off by default, since an annotation's text is content
// like any other.
func (rd *Redactor) KeepAnnotations(on bool) { rd.keepAnnots = on }

// Attachments lists the files the document carries inside it.
//
// They are worth looking at before redacting. An attachment is not
// content on a page and no rule here reaches into one, so a spreadsheet
// attached to a report still holds whatever the report said — the whole
// point of redacting having been to remove it. RemoveAttachments takes
// them out.
func (rd *Redactor) Attachments() []Attachment { return rd.r.Attachments() }

// Marks lists what will be removed, without removing it. Call it to show
// a reviewer what is about to happen.
func (rd *Redactor) Marks() ([]RedactionMark, error) {
	if err := rd.plan(); err != nil {
		return nil, err
	}
	return rd.marks, nil
}

// Save writes the redacted document to a file.
func (rd *Redactor) Save(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := rd.WriteTo(f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// WriteTo writes the redacted document. The output is a complete file,
// not an incremental update, so the removed content is not left behind in
// an earlier revision.
func (rd *Redactor) WriteTo(w io.Writer) (int64, error) {
	if err := rd.plan(); err != nil {
		return 0, err
	}
	if !rd.verify {
		return rd.rw.writeTo(w)
	}
	// Written to memory first: a document that fails its own check must
	// not reach the caller looking redacted when it is not.
	var buf bytes.Buffer
	if _, err := rd.rw.writeTo(&buf); err != nil {
		return 0, err
	}
	if err := rd.checkRemoved(buf.Bytes()); err != nil {
		return 0, err
	}
	if err := rd.verifyOCR(buf.Bytes()); err != nil {
		return 0, err
	}
	if err := rd.checkAttachments(buf.Bytes()); err != nil {
		return 0, err
	}
	n, err := w.Write(buf.Bytes())
	return int64(n), err
}

// checkRemoved re-reads the output and confirms that nothing a global
// rule was supposed to remove can still be extracted.
//
// Only the literals and patterns are checked. Those apply to the whole
// document, so no occurrence should survive anywhere. An area or an image
// covers one place, and the same words may legitimately appear elsewhere.
func (rd *Redactor) checkRemoved(out []byte) error {
	if len(rd.literals) == 0 && len(rd.patterns) == 0 {
		return nil
	}
	r, err := rd.r.derived(out)
	if err != nil {
		return fmt.Errorf("gopdf: the redacted document could not be read back: %w", err)
	}
	var text strings.Builder
	for i := 0; i < r.NumPages(); i++ {
		t, err := r.PageText(i)
		if err != nil {
			return fmt.Errorf("gopdf: the redacted document could not be read back: %w", err)
		}
		text.WriteString(t)
		text.WriteString("\n")
		// Annotations draw their words as well as holding them.
		text.WriteString(r.annotationText(i))
		text.WriteString("\n")
	}
	if st := r.StructText(); st != "" {
		text.WriteString(st)
		text.WriteString("\n")
	}
	if stStr := structTreeStrings(r); stStr != "" {
		text.WriteString(stStr)
		text.WriteString("\n")
	}
	if outStr := outlineStrings(r); outStr != "" {
		text.WriteString(outStr)
		text.WriteString("\n")
	}
	// A word the document split across a line break is one word, and the
	// matcher joins the halves before deciding anything about them. The
	// check has to read the page the same way or the two disagree in
	// both directions: reading the halves apart finds a word the matcher
	// was right to leave alone and refuses a correct redaction, and it
	// would miss a survivor that only reads as itself once joined.
	//
	// Joining loses nothing. Away from a hyphenated break the reading is
	// the raw text, so a survivor standing on its own is still found.
	//
	// And a name the document wrapped between two words is one name:
	// read line by line it is on neither, and the check passed a page
	// that still said it. It is read once more with every line break a
	// space.
	got := dehyphenate(text.String())
	flat := flattenSpace(got)
	for _, lit := range rd.literals {
		if containsBounded(got, lit, rd.mode()) || containsBounded(flat, flattenSpace(lit), rd.mode()) {
			return fmt.Errorf("gopdf: %q is still readable after redaction; "+
				"the document draws it in a way this could not reach, and the "+
				"output has been withheld", lit)
		}
	}
	for _, re := range rd.patterns {
		if m := re.FindString(got); m != "" {
			return fmt.Errorf("gopdf: %q still matches %v after redaction; "+
				"the document draws it in a way this could not reach, and the "+
				"output has been withheld", m, re)
		}
		if m := re.FindString(flat); m != "" {
			return fmt.Errorf("gopdf: %q still matches %v after redaction; "+
				"the document draws it in a way this could not reach, and the "+
				"output has been withheld", m, re)
		}
	}
	if err := findObjectGraphResidue(r, rd.scrubber()); err != nil {
		return err
	}
	return nil
}

// scrubber returns a pattern- and literal-aware textScrubber matching this
// Redactor's global text rules.
func (rd *Redactor) scrubber() textScrubber {
	subs := make([]Pseudonym, 0, len(rd.literals))
	for _, lit := range rd.literals {
		subs = append(subs, Pseudonym{From: lit, To: ""})
	}
	return textScrubber{
		subs:     subs,
		patterns: rd.patterns,
		mode:     rd.mode(),
	}
}

// checkAttachments looks for the redacted words inside the files the
// document carries.
//
// A page is text this package can read; an attachment is a file in
// whatever format its producer chose. Its bytes are searched as they
// are, which finds the words in a plain-text or comma-separated or XML
// attachment and does not find them in a compressed container. That
// asymmetry is the reason the error says what it says: what is found is
// proof of a leak, and finding nothing is not proof of the opposite.
func (rd *Redactor) checkAttachments(out []byte) error {
	if len(rd.literals) == 0 && len(rd.patterns) == 0 {
		return nil
	}
	r, err := rd.r.derived(out)
	if err != nil {
		return nil // the document itself was already checked
	}
	checkBlob := func(name string, data []byte) error {
		text := string(data)
		for _, lit := range rd.literals {
			if !containsBounded(text, lit, rd.mode()) {
				continue
			}
			return fmt.Errorf("gopdf: %q is still in the attached file %q, which "+
				"redaction does not reach into; remove that attachment before "+
				"redacting, and the output has been withheld", lit, name)
		}
		for _, re := range rd.patterns {
			if m := re.FindString(text); m != "" {
				return fmt.Errorf("gopdf: %q in the attached file %q still matches "+
					"%v; redaction does not reach into an attachment, so remove "+
					"that attachment before redacting, and the output has been "+
					"withheld", m, name, re)
			}
		}
		return nil
	}
	checked := make(map[*rawStream]bool)
	for _, a := range r.Attachments() {
		if a.stream != nil {
			checked[a.stream] = true
		}
		if data, err := a.Data(); err == nil {
			if err := checkBlob(a.Name, data); err != nil {
				return err
			}
		}
		for _, rf := range a.RelatedFiles {
			if rf.stream != nil {
				checked[rf.stream] = true
			}
			if data, err := rf.Data(); err == nil {
				rfName := rf.Name
				if rfName == "" {
					rfName = a.Name
				}
				if err := checkBlob(rfName, data); err != nil {
					return err
				}
			}
		}
	}
	for _, entry := range collectEmbeddedStreams(r) {
		if checked[entry.stream] {
			continue
		}
		checked[entry.stream] = true
		data, err := r.decodeStream(entry.stream.dict, entry.stream.data)
		if err != nil {
			continue
		}
		name := entry.name
		if name == "" {
			name = "associated file"
		}
		if err := checkBlob(name, data); err != nil {
			return err
		}
	}
	return nil
}

// structTreeStrings collects /Alt, /ActualText, /E, and /T strings from the
// document's /StructTreeRoot hierarchy for redaction verification.
func structTreeStrings(r *Reader) string {
	cat := r.Catalog()
	if cat == nil || cat["StructTreeRoot"] == nil {
		return ""
	}
	var sb strings.Builder
	seen := make(map[int]bool)
	visited := 0
	const maxNodes = 1 << 15
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > 64 || visited >= maxNodes {
			return
		}
		if ref, ok := v.(Ref); ok {
			if seen[ref.Num] {
				return
			}
			seen[ref.Num] = true
		}
		visited++
		switch t := r.resolve(v).(type) {
		case Dict:
			for _, key := range []Name{"Alt", "ActualText", "E", "T"} {
				if s, ok := r.resolve(t[key]).(String); ok {
					if dec := decodeTextString(s); dec != "" {
						sb.WriteString(dec)
						sb.WriteByte('\n')
					}
				}
			}
			if k, has := t["K"]; has {
				walk(k, depth+1)
			}
		case Array:
			for _, elem := range t {
				walk(elem, depth+1)
			}
		}
	}
	walk(cat["StructTreeRoot"], 0)
	return sb.String()
}

// outlineStrings collects /Title strings from the document's /Outlines tree
// for redaction verification.
func outlineStrings(r *Reader) string {
	cat := r.Catalog()
	if cat == nil || cat["Outlines"] == nil {
		return ""
	}
	var sb strings.Builder
	seen := make(map[int]bool)
	visited := 0
	const maxNodes = 1 << 14
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > 64 || visited >= maxNodes {
			return
		}
		for cur := v; cur != nil && visited < maxNodes; {
			if ref, ok := cur.(Ref); ok {
				if seen[ref.Num] {
					return
				}
				seen[ref.Num] = true
			}
			visited++
			d, ok := r.resolve(cur).(Dict)
			if !ok {
				return
			}
			if s, ok := r.resolve(d["Title"]).(String); ok {
				if dec := decodeTextString(s); dec != "" {
					sb.WriteString(dec)
					sb.WriteByte('\n')
				}
			}
			if first, has := d["First"]; has {
				walk(first, depth+1)
			}
			cur = d["Next"]
		}
	}
	if root, ok := r.resolve(cat["Outlines"]).(Dict); ok {
		walk(root["First"], 0)
	}
	return sb.String()
}

// --- planning ---

func (rd *Redactor) plan() error {
	if rd.planned {
		return rd.err
	}
	rd.marks = nil
	rd.removedText = nil
	rd.bars = make(map[int][]redactBar)
	rd.partialPaths = 0
	rd.rw = newRewriter(rd.r)
	rd.nextNum = rd.r.maxObjectNumber() + 1
	rd.addDocumentSpellings()
	rd.err = rd.buildPlan()
	rd.planned = true
	return rd.err
}

// addDocumentSpellings adds the spacings the document gives a literal
// to the literals sought (documentSpellings). Planning again adds none
// twice.
func (rd *Redactor) addDocumentSpellings() {
	found := documentSpellings(rd.r, rd.literals)
	have := map[string]bool{}
	for _, lit := range rd.literals {
		have[lit] = true
	}
	for _, lit := range append([]string(nil), rd.literals...) {
		for _, spelling := range found[lit] {
			if !have[spelling] {
				have[spelling] = true
				rd.literals = append(rd.literals, spelling)
			}
		}
	}
}

// dropAttachments takes every embedded file out of the rewritten
// document.
//
// The catalog's collection is unlinked and the file specifications and
// their streams are dropped outright, so the bytes are not merely
// unreachable but absent: a rewrite keeps what is reachable, and an
// object left in place with nothing pointing at it would still be in the
// file for anyone who looked.
func (rd *Redactor) dropAttachments() {
	r := rd.r
	if cat := r.Catalog(); cat != nil {
		if af, hasAF := cat["AF"]; hasAF {
			dropAFValueRW(rd.rw, af)
			newRoot := rd.pendingRoot(cat)
			delete(newRoot, "AF")
			if num := refNumOr(r.trailer["Root"]); num != 0 {
				rd.rw.replace[num] = newRoot
			}
		}
	}
	names, _ := r.resolve(r.Catalog()["Names"]).(Dict)
	if names != nil {
		if _, has := names["EmbeddedFiles"]; has {
			trimmed := names.Clone()
			delete(trimmed, "EmbeddedFiles")
			cat := rd.pendingRoot(r.Catalog())
			if len(trimmed) == 0 {
				delete(cat, "Names")
			} else {
				cat["Names"] = trimmed
			}
			if num := refNumOr(r.trailer["Root"]); num != 0 {
				rd.rw.replace[num] = cat
			}
		}
		dropTree(r, rd.rw, names["EmbeddedFiles"], 0)
	}
	// And the ones a page carries as a paperclip or page-level /AF.
	for page := 0; page < len(r.pages); page++ {
		if af, hasAF := r.pages[page].dict["AF"]; hasAF {
			dropAFValueRW(rd.rw, af)
			if num, ok := r.pageObjectNumber(page); ok && num != 0 {
				pd, _ := rd.rw.replace[num].(Dict)
				if pd == nil {
					pd = r.pages[page].dict.Clone()
				}
				delete(pd, "AF")
				rd.rw.replace[num] = pd
			}
		}
		annots, ok := r.resolve(r.pages[page].dict["Annots"]).(Array)
		if !ok {
			continue
		}
		for _, entry := range annots {
			d, ok := r.resolve(entry).(Dict)
			if !ok || r.resolve(d["Subtype"]) != Name("FileAttachment") {
				continue
			}
			if num := refNumOr(entry); num != 0 {
				rd.rw.drop[num] = true
			}
			dropFilespec(r, rd.rw, d["FS"])
		}
	}
}

// dropTree marks a name tree and everything it names for removal.
func dropTree(r *Reader, rw *rewriter, v any, depth int) {
	if depth > 32 {
		return
	}
	if num := refNumOr(v); num != 0 {
		if rw.drop[num] {
			return
		}
		rw.drop[num] = true
	}
	node, ok := r.resolve(v).(Dict)
	if !ok {
		return
	}
	if arr, ok := r.resolve(node["Names"]).(Array); ok {
		for i := 1; i < len(arr); i += 2 {
			dropFilespec(r, rw, arr[i])
		}
	}
	for _, kid := range arrayOf(r, node["Kids"]) {
		dropTree(r, rw, kid, depth+1)
	}
}

// dropFilespec marks a file specification and its /EF and /RF streams for removal.
func dropFilespec(r *Reader, rw *rewriter, v any) {
	dropFilespecRW(rw, v)
}

// settleCopiedForms deals with the originals of the forms pages rewrote
// as copies. Every page that draws such a form now draws its own copy,
// but the original can still be reachable — from a resource dictionary
// several pages share, say, where a page that never draws it names it —
// and it is written out with everything the redaction took from the
// copies. Where no page draws the original unchanged any more, it is
// replaced by its content less every cut any page made to it, or dropped
// when those cuts cannot be combined.
func (rd *Redactor) settleCopiedForms() {
	for num, cuts := range rd.formSplices {
		if rd.formKept[num] {
			continue
		}
		base := rd.formBase[num]
		data, err := applySplices(base.data, dedupSplices(cuts))
		if err != nil {
			rd.rw.drop[num] = true
			continue
		}
		data = rd.cleanContent(data)
		rd.rw.replace[num] = compressedStreamWith(cloneDict(base.dict), data)
	}
}

func (rd *Redactor) newObject(v any) Ref {
	num := rd.nextNum
	rd.nextNum++
	rd.rw.replace[num] = v
	return Ref{Num: num}
}

func (rd *Redactor) buildPlan() error {
	if rd.stripMeta {
		rd.rw.stripInfo = true
	}
	// A redaction always removes the files a document carries: no rule
	// here reaches into an attachment, and a spreadsheet attached to a
	// report holds whatever the report said. There is no option to keep
	// them.
	rd.dropAttachments()
	rd.hardenCatalog()
	byImage := make(map[Ref][]rect)
	for _, img := range rd.images {
		byImage[img.ref] = nil // nil means the whole image
	}

	for page := 0; page < rd.r.NumPages(); page++ {
		if err := rd.planPage(page, byImage); err != nil {
			return fmt.Errorf("gopdf: redacting page %d: %w", page, err)
		}
	}
	rd.settleCopiedForms()
	if err := rd.r.ctxErr(); err != nil {
		return err
	}
	if err := rd.planUnscannedForms(); err != nil {
		return err
	}
	if err := rd.planImages(byImage); err != nil {
		return err
	}
	if rd.stripMeta {
		rd.stripDocumentMetadata()
	}
	// Strings neither the page rewrite nor the metadata strip reaches.
	// scrubRedactedStrings deletes the matches from the strings of the
	// object graph (/StructTreeRoot /Alt, /ActualText, /E; /Outlines
	// /Title; annotations; form values) and from the text streams nothing
	// marks as text (/JS streams, XFA packets, Flate-compressed XMP). The
	// scrubber then covers the rest: object-graph strings such as /Link
	// /URI and AcroForm /V arrays and /Opt, the inline dictionaries of
	// marked content (/ActualText, /Alt, /E), XFA XML, and rendered
	// annotation appearances. Both literal and pattern rules run in each,
	// and matches are deleted, since a redaction has no replacement to
	// offer.
	if len(rd.literals) > 0 || len(rd.patterns) > 0 {
		if err := rd.scrubRedactedStrings(); err != nil {
			return err
		}
	}
	if sc := rd.scrubber(); !sc.empty() {
		if err := scrubObjectStringsWith(rd.rw, sc); err != nil {
			return err
		}
		if err := scrubContentStringsWith(rd.rw, sc); err != nil {
			return err
		}
		if err := scrubXFAWith(rd.rw, sc); err != nil {
			return err
		}
		if err := dropTaintedAppearancesWith(rd.rw, sc); err != nil {
			return err
		}
	}
	// Every image and page sheds its alternates, thumbnails, private data
	// and XMP, and the entire reachable graph sheds all PDF 2.0 /AF
	// Associated Files (Catalog, Pages, StructTreeRoot, XObjects, Annots,
	// marked-content properties).
	if err := stripLeakRoutesInGraph(rd.rw); err != nil {
		return err
	}
	if err := stripAssociatedFilesInGraph(rd.rw); err != nil {
		return err
	}
	return nil
}

// planUnscannedForms removes the literal and pattern matches from every
// form XObject the page scans did not reach: one a page lists in its
// resources but never paints, the luminosity group of a soft mask, an
// appearance stream. What such a form shows is still in the file, and a
// soft mask's text is even drawn — as the shape of what it masks.
func (rd *Redactor) planUnscannedForms() error {
	if len(rd.literals) == 0 && len(rd.patterns) == 0 {
		return nil
	}
	live, err := rd.rw.reachableFromTrailer()
	if err != nil {
		return err
	}
	nums := make([]int, 0, len(live))
	for num := range live {
		nums = append(nums, num)
	}
	sort.Ints(nums)
	for _, num := range nums {
		if _, done := rd.rw.replace[num]; done || rd.rw.drop[num] {
			continue // already rewritten by a page scan, or going
		}
		stm, ok := rd.r.resolve(Ref{Num: num}).(*rawStream)
		if !ok || rd.r.resolve(stm.dict["Subtype"]) != Name("Form") {
			continue
		}
		data, err := rd.r.decodeStream(stm.dict, stm.data)
		if err != nil {
			continue
		}
		target := &editTarget{content: data, resources: stm.dict["Resources"], stream: stm}
		box := [4]float64{-1e6, -1e6, 1e6, 1e6}
		sc := &runScanner{
			r:         rd.r,
			mediaBox:  &box,
			targets:   []*editTarget{target},
			seen:      make(map[Ref]bool),
			infos:     make(map[any]*fontInfo),
			adoptForm: func(any) *rawStream { return nil }, // nested forms get their own turn
		}
		sc.scan(target, stm.dict["Resources"], identityMatrix, 0)
		matched := rd.matchesInChains(sc.runs)
		for _, run := range sc.runs {
			ranges := mergeRanges(matched[run], len(run.Text))
			if len(ranges) == 0 || run.target != target {
				continue
			}
			repl, removed, err := redactedOps(run, ranges)
			if err != nil {
				repl, removed = []byte(""), run.Text
			}
			target.splices = append(target.splices, splice{run.start, run.end, repl})
			run.replaced = true
			rd.removedText = append(rd.removedText, removed)
		}
		out, err := applySplices(target.content, target.settledSplices())
		if err != nil {
			return err
		}
		out = rd.cleanContent(out)
		if len(target.splices) == 0 && bytes.Equal(out, data) {
			continue
		}
		rd.rw.replace[num] = compressedStreamWith(stm.dict, out)
	}
	return nil
}

// cleanContent removes from a rewritten content stream what no page
// scan reads: the comments, and the strings of the inline dictionaries
// of marked content (/Alt, /ActualText, /E) where no text is shown —
// scrubContentStrings applies the literals there but not the patterns.
func (rd *Redactor) cleanContent(data []byte) []byte {
	data = rd.dropTaintedComments(data)
	if len(rd.patterns) == 0 {
		return data
	}
	toks, truncated := tokenizeContentLimited(data)
	if truncated {
		return data
	}
	var scrub func(v any, depth int) (any, bool)
	scrub = func(v any, depth int) (any, bool) {
		if depth > maxCopyDepth {
			return v, false
		}
		switch t := v.(type) {
		case String:
			text := decodeTextString(t)
			got := redactString(text, rd.literals, rd.patterns, rd.mode())
			if got == text {
				return t, false
			}
			return String(textStringBytes(got)), true
		case Dict:
			var out Dict
			for _, k := range sortedKeys(t) {
				if cp, ch := scrub(t[k], depth+1); ch {
					if out == nil {
						out = cloneDict(t)
					}
					out[k] = cp
				}
			}
			if out == nil {
				return t, false
			}
			return out, true
		case Array:
			var out Array
			for i, e := range t {
				if cp, ch := scrub(e, depth+1); ch {
					if out == nil {
						out = append(Array{}, t...)
					}
					out[i] = cp
				}
			}
			if out == nil {
				return t, false
			}
			return out, true
		}
		return v, false
	}
	var out bytes.Buffer
	cursor := 0
	for _, t := range toks {
		d, ok := t.val.(Dict)
		if !ok {
			continue
		}
		nd, ch := scrub(d, 0)
		if !ch {
			continue
		}
		out.Write(data[cursor:t.start])
		writeValue(&out, nd, &writeCtx{})
		cursor = t.end
	}
	if cursor == 0 {
		return data
	}
	out.Write(data[cursor:])
	return out.Bytes()
}

// dropTaintedComments removes the comments of a content stream that hold
// what the redaction takes out. A comment draws nothing, so no page scan
// sees it, but its bytes are in the file for anyone who decompresses it.
func (rd *Redactor) dropTaintedComments(data []byte) []byte {
	if len(rd.literals) == 0 && len(rd.patterns) == 0 || bytes.IndexByte(data, '%') < 0 {
		return data
	}
	toks, truncated := tokenizeContentLimited(data)
	if truncated {
		return data
	}
	var out []byte
	cursor, prevEnd := 0, 0
	afterID := false
	gap := func(end int) {
		g := data[prevEnd:end]
		if afterID || bytes.IndexByte(g, '%') < 0 {
			return
		}
		text := string(g)
		if redactString(text, rd.literals, rd.patterns, rd.mode()) == text {
			return
		}
		out = append(out, data[cursor:prevEnd]...)
		out = append(out, '\n')
		cursor = end
	}
	for _, t := range toks {
		gap(t.start)
		op, isOp := t.val.(opKeyword)
		afterID = isOp && op == "ID" // inline image data follows, not a comment
		prevEnd = t.end
	}
	gap(len(data))
	if out == nil {
		return data
	}
	return append(out, data[cursor:]...)
}

// scrubRedactedStrings deletes matches of rd.literals (honoring rd.mode()) and
// rd.patterns from strings across the reachable object graph (such as
// /StructTreeRoot /Alt and /ActualText, /Outlines /Title, annotations, and
// form values), leaving binary signature blobs and CIDSystemInfo intact.
func (rd *Redactor) scrubRedactedStrings() error {
	live, err := rd.rw.reachableFromTrailer()
	if err != nil {
		return err
	}
	mode := rd.mode()
	var walk func(v any, depth int) (any, bool)
	walk = func(v any, depth int) (any, bool) {
		if depth > maxCopyDepth {
			return v, false
		}
		switch t := v.(type) {
		case String:
			text := decodeTextString(t)
			got := redactString(text, rd.literals, rd.patterns, mode)
			if got == text {
				return t, false
			}
			return String(textStringBytes(got)), true
		case Dict:
			isSig := r_isSignature(t)
			_, hasSup := t["Supplement"]
			isCIDInfo := hasSup && (t["Registry"] != nil || t["Ordering"] != nil)
			if isCIDInfo {
				return t, false
			}
			var out Dict
			for _, k := range sortedKeys(t) {
				if isSig && (k == "Contents" || k == "ByteRange") {
					continue
				}
				cp, ch := walk(t[k], depth+1)
				if !ch {
					continue
				}
				if out == nil {
					out = cloneDict(t)
				}
				out[k] = cp
			}
			if out == nil {
				return t, false
			}
			if isAnnotation(t) {
				delete(out, "AP")
				out["NeedAppearances"] = true
			}
			return out, true
		case Array:
			var out Array
			for i, elem := range t {
				cp, ch := walk(elem, depth+1)
				if !ch {
					continue
				}
				if out == nil {
					out = append(Array{}, t...)
				}
				out[i] = cp
			}
			if out == nil {
				return t, false
			}
			return out, true
		case *rawStream:
			d, ch := walk(t.dict, depth+1)
			nd, _ := d.(Dict)
			if nd == nil {
				nd = t.dict
			}
			if (t.dict["Subtype"] == Name("XML") || t.dict["Type"] == Name("Metadata")) && t.dict["Filter"] == nil {
				orig := string(t.data)
				got := redactString(orig, rd.literals, rd.patterns, mode)
				if got != orig {
					return &rawStream{dict: nd, data: []byte(got)}, true
				}
			} else if t.dict["Subtype"] == Name("XML") || t.dict["Type"] == Name("Metadata") {
				// A compressed packet holds the same text once inflated.
				if got, ok := rd.scrubStreamText(t); ok {
					return compressedStreamWith(nd, got), true
				}
			}
			if ch {
				return &rawStream{dict: nd, data: t.data}, true
			}
			return t, false
		}
		return v, false
	}
	// A script given as a stream rather than a string (/JS stream), and
	// the XML packets of an XFA form (/AcroForm /XFA), are text as much as
	// a string is, and nothing marks the stream itself. scrubXFA reaches
	// the latter only for literals, not for patterns.
	jsStreams := map[int]bool{}
	for num := range live {
		obj, err := rd.rw.object(num)
		if err != nil {
			continue
		}
		var find func(v any, depth int)
		find = func(v any, depth int) {
			if depth > maxCopyDepth {
				return
			}
			switch t := v.(type) {
			case Dict:
				if ref, ok := t["JS"].(Ref); ok {
					jsStreams[ref.Num] = true
				}
				xfa := t["XFA"]
				if ref, ok := xfa.(Ref); ok {
					jsStreams[ref.Num] = true
					if arr, err := rd.rw.object(ref.Num); err == nil {
						xfa = arr
					}
				}
				if arr, ok := xfa.(Array); ok {
					for _, e := range arr {
						if ref, ok := e.(Ref); ok {
							jsStreams[ref.Num] = true
						}
					}
				}
				for _, e := range t {
					find(e, depth+1)
				}
			case Array:
				for _, e := range t {
					find(e, depth+1)
				}
			}
		}
		find(obj, 0)
	}
	for num := range live {
		obj, err := rd.rw.object(num)
		if err != nil || obj == nil {
			continue
		}
		if out, changed := walk(obj, 0); changed {
			rd.rw.replace[num] = out
			obj = out
		}
		if stm, ok := obj.(*rawStream); ok && jsStreams[num] {
			if got, ok := rd.scrubStreamText(stm); ok {
				rd.rw.replace[num] = compressedStreamWith(stm.dict, got)
			}
		}
	}
	return nil
}

// scrubStreamText returns a text stream's decoded bytes with every match
// removed, reporting whether anything was.
func (rd *Redactor) scrubStreamText(stm *rawStream) ([]byte, bool) {
	data, err := rd.r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return nil, false
	}
	got := redactString(string(data), rd.literals, rd.patterns, rd.mode())
	if got == string(data) {
		return nil, false
	}
	return []byte(got), true
}

func redactString(text string, literals []string, patterns []*regexp.Regexp, mode matchMode) string {
	if text == "" {
		return text
	}
	var ranges [][2]int
	for _, lit := range literals {
		if lit == "" {
			continue
		}
		ranges = append(ranges, literalRanges(text, lit, mode)...)
	}
	for _, re := range patterns {
		if re == nil {
			continue
		}
		for _, loc := range re.FindAllStringIndex(text, -1) {
			ranges = append(ranges, [2]int{loc[0], loc[1]})
		}
	}
	if len(ranges) == 0 {
		return text
	}
	merged := mergeRanges(ranges, len(text))
	var b strings.Builder
	prev := 0
	for _, rg := range merged {
		b.WriteString(text[prev:rg[0]])
		prev = rg[1]
	}
	b.WriteString(text[prev:])
	return b.String()
}

// planPage works out every change to one page.
func (rd *Redactor) planPage(page int, byImage map[Ref][]rect) error {
	if err := rd.r.ctxErr(); err != nil {
		return err
	}
	pi := rd.r.pages[page]
	areas := rd.areas[page]

	content, err := rd.r.pageContent(pi.dict)
	if err != nil {
		return err
	}
	pageTarget := &editTarget{content: content, resources: pi.resources}

	// Form XObjects are claimed so their contents can be redacted too;
	// modified forms are written as fresh per-page copies so a shared form
	// redacted differently across pages never clobbers another page.
	claimed := make(map[Ref]*rawStream)
	claimedOf := make(map[*rawStream]Ref)
	adoptForm := func(entry any) *rawStream {
		ref, ok := entry.(Ref)
		if !ok {
			return nil
		}
		if s, done := claimed[ref]; done {
			return s
		}
		stm, ok := rd.r.resolve(ref).(*rawStream)
		if !ok {
			return nil
		}
		data, err := rd.r.decodeStream(stm.dict, stm.data)
		if err != nil {
			return nil
		}
		copyStm := &rawStream{dict: cloneDict(stm.dict), data: data}
		claimed[ref] = copyStm
		claimedOf[copyStm] = ref
		return copyStm
	}
	box := pi.mediaBox
	sc := &runScanner{
		r:         rd.r,
		mediaBox:  &box,
		targets:   []*editTarget{pageTarget},
		seen:      make(map[Ref]bool),
		infos:     make(map[any]*fontInfo),
		adoptForm: adoptForm,
	}
	sc.scan(pageTarget, pi.resources, identityMatrix, 0)

	// Text. Literal and pattern matches are found across runs first, so
	// a word a content stream split in two is still caught.
	matched := rd.matchesInChains(sc.runs)
	// And the page as its glyphs read where a span's replacement text
	// says otherwise: a value found in either reading takes the span,
	// whole (actualtext.go).
	var inGlyphs map[*TextRun][][2]int
	if alt := glyphReadingRuns(sc.runs); alt != nil {
		inGlyphs = rd.matchesInChains(alt)
	}
	unread := spansTakenWhole(matched, inGlyphs)
	for _, run := range sc.runs {
		if err := rd.redactRun(page, run, areas, matched[run]); err != nil {
			return err
		}
	}
	for _, run := range unread {
		run.target.splices = append(run.target.splices, splice{run.start, run.end, nil})
		run.replaced = true
		if run.glyphs != nil {
			rd.removedText = append(rd.removedText, run.glyphs.text)
		}
	}

	// Words an engine reads inside an image, where a rule matches them.
	if rd.ocr != nil {
		imgs, err := rd.r.PageImages(page)
		if err == nil {
			for _, img := range imgs {
				// What the Areas take out of this image goes first: the
				// words beside it are read as they will then stand.
				var cleared []rect
				drawn, over := areasOver(img, areas)
				for _, a := range over {
					if reg := imageRegionFor(a, img, drawn); reg.valid() {
						cleared = append(cleared, reg)
					}
				}
				hits, err := rd.ocrRegions(img, cleared)
				if err != nil {
					return err
				}
				for _, hit := range hits {
					if _, whole := byImage[img.ref]; whole && byImage[img.ref] == nil {
						break // already going entirely
					}
					byImage[img.ref] = append(byImage[img.ref], hit.region)
					box := pageRectFor(img, hit.region)
					rd.marks = append(rd.marks, RedactionMark{
						Kind: RedactImageText, Page: page,
						X: box.x0, Y: box.y0,
						W: box.x1 - box.x0, H: box.y1 - box.y0,
						Text: hit.word.Text, Partial: true,
					})
					rd.bars[page] = append(rd.bars[page],
						redactBar{box: box, label: rd.tokenForHit(hit)})
				}
			}
		}
	}

	// Images drawn on this page that fall inside an area.
	if len(areas) > 0 {
		imgs, err := rd.r.PageImages(page)
		if err == nil {
			for _, img := range imgs {
				// Every area that reaches the image, not the first: an
				// area whose pixels stay in the image is only covered,
				// and what is covered can be uncovered.
				drawn, over := areasOver(img, areas)
				for _, a := range over {
					if _, whole := byImage[img.ref]; whole && byImage[img.ref] == nil {
						break // already marked entirely
					}
					reg := imageRegionFor(a, img, drawn)
					if !reg.valid() {
						continue
					}
					byImage[img.ref] = append(byImage[img.ref], reg)
					rd.mark(RedactionMark{
						Kind: RedactImage, Page: page,
						X: maxF(a.x0, drawn.x0), Y: maxF(a.y0, drawn.y0),
						W:       minF(a.x1, drawn.x1) - maxF(a.x0, drawn.x0),
						H:       minF(a.y1, drawn.y1) - maxF(a.y0, drawn.y0),
						Partial: !a.contains(drawn),
					})
				}
			}
		}
	}

	// Index form/pattern targets discovered on this page so path redaction can
	// target them too and modified forms get fresh per-page object copies.
	targetsByRef := make(map[Ref][]*editTarget)
	var formOrder []Ref
	for _, target := range sc.targets {
		if target.stream == nil {
			continue
		}
		ref, ok := claimedOf[target.stream]
		if !ok {
			continue
		}
		if _, seen := targetsByRef[ref]; !seen {
			formOrder = append(formOrder, ref)
		}
		targetsByRef[ref] = append(targetsByRef[ref], target)
	}
	formTarget := func(ref Ref) *editTarget {
		if list := targetsByRef[ref]; len(list) > 0 {
			return list[0]
		}
		copyStm := adoptForm(ref)
		if copyStm == nil {
			return nil
		}
		t := &editTarget{content: copyStm.data, resources: copyStm.dict["Resources"], stream: copyStm}
		formOrder = append(formOrder, ref)
		targetsByRef[ref] = []*editTarget{t}
		return t
	}

	// Vector artwork and inline images inside the areas (page stream and Forms).
	rd.planPathsWithForms(page, pageTarget, pi.resources, areas, pi.mediaBox, formTarget)

	// Write the redacted content back.
	newContent, err := applySplices(pageTarget.content, dedupSplices(pageTarget.settledSplices()))
	if err != nil {
		return err
	}
	newContent = rd.cleanContent(newContent)
	bars := rd.bars[page]
	for _, a := range areas {
		bars = append(bars, redactBar{box: a, label: rd.label})
	}
	needFont := false
	for _, bar := range bars {
		if bar.label != "" {
			needFont = true
			break
		}
	}
	if rd.overlay && len(bars) > 0 {
		newContent = append(closedOff(newContent), rd.labelOps(bars, pi.mediaBox, needFont)...)
	}
	pageDict := cloneDict(pi.dict)
	delete(pageDict, "AF")
	pageDict["Contents"] = rd.newObject(compressedStream(newContent))
	curRes := pi.resources
	if rd.overlay && needFont {
		curRes = rd.withLabelFont(curRes)
		pageDict["Resources"] = curRes
	}

	// Copy-on-write for every modified Form XObject / tiling Pattern on this
	// page: allocate fresh object copies via rd.newObject and re-point parent
	// /Resources dictionaries instead of overwriting shared object numbers.
	type formState struct {
		dict Dict
		data []byte
	}
	formStates := make(map[Ref]*formState, len(formOrder))
	remap := make(map[int]Ref)
	for _, ref := range formOrder {
		list := targetsByRef[ref]
		stm := claimed[ref]
		if len(list) == 0 || stm == nil {
			continue
		}
		var allSplices []splice
		for _, t := range list {
			allSplices = append(allSplices, t.settledSplices()...)
		}
		data := list[0].content
		if len(allSplices) > 0 {
			var err error
			data, err = applySplices(data, dedupSplices(allSplices))
			if err != nil {
				return err
			}
			data = rd.cleanContent(data)
		}
		st := &formState{dict: cloneDict(stm.dict), data: data}
		formStates[ref] = st
		if len(allSplices) > 0 {
			remap[ref.Num] = rd.newObject(compressedStreamWith(st.dict, st.data))
			if rd.formSplices == nil {
				rd.formSplices = make(map[int][]splice)
				rd.formBase = make(map[int]*rawStream)
			}
			rd.formSplices[ref.Num] = append(rd.formSplices[ref.Num], allSplices...)
			if rd.formBase[ref.Num] == nil {
				rd.formBase[ref.Num] = &rawStream{dict: cloneDict(stm.dict), data: list[0].content}
			}
		}
	}
	// Propagate remapped child form/pattern refs upward into enclosing forms.
	for pass := 0; pass < len(formOrder) && len(remap) > 0; pass++ {
		propagated := false
		for _, ref := range formOrder {
			st := formStates[ref]
			if st == nil || st.dict["Resources"] == nil {
				continue
			}
			newRes, ch := remapResources(rd.r, st.dict["Resources"], remap)
			if !ch {
				continue
			}
			st.dict["Resources"] = newRes
			if existing, ok := remap[ref.Num]; ok {
				rd.rw.replace[existing.Num] = compressedStreamWith(st.dict, st.data)
			} else {
				remap[ref.Num] = rd.newObject(compressedStreamWith(st.dict, st.data))
				propagated = true
			}
		}
		if !propagated {
			break
		}
	}
	if len(remap) > 0 {
		if newRes, ch := remapResources(rd.r, curRes, remap); ch {
			pageDict["Resources"] = newRes
		}
	}
	for ref := range claimed {
		if _, copied := remap[ref.Num]; !copied {
			if rd.formKept == nil {
				rd.formKept = make(map[int]bool)
			}
			rd.formKept[ref.Num] = true
		}
	}

	rd.stripFileAttachmentAnnots(pageDict)
	if !rd.keepAnnots && len(areas) > 0 {
		rd.dropAnnotations(page, pageDict, areas)
	}
	rd.hardenPage(page, pageDict)
	num, ok := rd.r.pageObjectNumber(page)
	if !ok {
		return fmt.Errorf("the page is not an indirect object")
	}
	rd.rw.replace[num] = pageDict
	return nil
}

// closedOff returns a page's content with its graphics state ended, so
// that what is drawn after it is drawn in the page's own coordinates.
//
// The bars are placed in page space and appended to the page's content.
// That is only where they land if the content left the page as it found
// it, and much of it does not: a producer that scales the whole page —
// every PDF a browser prints starts with ".24 0 0 -.24 0 842 cm" — sets
// the transform once at the top and never restores it, and others leave
// a "q" open at the end. Appended to that, a bar meant for the middle
// of the page was drawn a quarter of the way in from a corner, upside
// down: the text was gone and the bar covered something else.
//
// The content is wrapped in a save and a restore of its own, and
// whatever it left open is closed first.
func closedOff(content []byte) []byte {
	open := 1 // the save this adds
	for _, t := range tokenizeContent(content) {
		if op, ok := t.val.(opKeyword); ok {
			switch string(op) {
			case "q":
				open++
			case "Q":
				if open > 0 {
					open--
				}
			}
		}
	}
	out := make([]byte, 0, len(content)+3+2*open)
	out = append(out, "q\n"...)
	out = append(out, content...)
	out = append(out, '\n')
	for ; open > 0; open-- {
		out = append(out, "Q\n"...)
	}
	return out
}

// redactRun removes whatever part of a run is marked.
func (rd *Redactor) redactRun(page int, run *TextRun, areas []rect, matched [][2]int) error {
	whole := false
	if rd.matchFn != nil && rd.matchFn(run) {
		whole = true
	}
	runBox := runRect(run)
	var covered []rect
	for _, a := range areas {
		if !a.intersects(runBox) {
			continue
		}
		if a.contains(runBox) || !axisAligned(run) {
			whole = true
			break
		}
		covered = append(covered, a)
	}

	// Character ranges matched by text and patterns, plus anything an
	// area only partly covers.
	var ranges [][2]int
	if !whole {
		ranges = append(ranges, matched...)
		for _, a := range covered {
			if lo, hi, ok := runRangeInArea(run, a); ok {
				ranges = append(ranges, [2]int{lo, hi})
			}
		}
	}
	if !whole && len(ranges) == 0 {
		return nil
	}
	if whole {
		ranges = [][2]int{{0, len(run.Text)}}
	}
	ranges = mergeRanges(ranges, len(run.Text))
	if len(ranges) == 0 {
		return nil
	}

	repl, removed, err := redactedOps(run, ranges)
	if err != nil {
		// A font that cannot re-encode the kept text is not a reason to
		// leave the marked text in place: drop the whole operation.
		repl, removed = []byte(""), run.Text
		ranges = [][2]int{{0, len(run.Text)}}
	}
	run.target.splices = append(run.target.splices, splice{run.start, run.end, repl})
	run.replaced = true
	rd.removedText = append(rd.removedText, removed)

	// One mark per removed span, bounded to the characters that actually
	// went, so a reviewer sees where the gap is and the bar covers it.
	for _, rg := range ranges {
		x0, x1 := runSpanX(run, rg[0], rg[1])
		box := rect{x0, runBox.y0, x1, runBox.y1}
		if !box.valid() {
			box = runBox
		}
		rd.marks = append(rd.marks, RedactionMark{
			Kind: RedactText, Page: page,
			X: box.x0, Y: box.y0, W: box.x1 - box.x0, H: box.y1 - box.y0,
			Text:    run.Text[rg[0]:rg[1]],
			Partial: removed != run.Text,
		})
		// What a pattern's cell wrote is gone from every tile, and no
		// one place on the page is where it stood: a bar over the
		// first tile's position would cover something else.
		if run.target != nil && run.target.tiled {
			continue
		}
		rd.bars[page] = append(rd.bars[page], redactBar{box: box, label: rd.label})
	}
	return nil
}

// runSpanX returns the horizontal extent of a byte range of a run's text,
// measured with the run's own font metrics — and, in a run whose own
// moves part its words, where its codes were drawn (movedCharSpans).
func runSpanX(run *TextRun, lo, hi int) (float64, float64) {
	// A run in a span whose text is not shared out code by code goes
	// whole, and is as wide as it was drawn: its text is not what its
	// codes spell, and measuring it by the font's map measured other
	// glyphs.
	if run.inSpanAsOne() {
		return run.X, run.X + run.Width
	}
	if spans := movedCharSpans(run); spans != nil && lo < hi && hi <= len(spans) {
		return run.X + spans[lo][0], run.X + spans[hi-1][1]
	}
	x0 := run.X + prefixWidth(run, run.Text[:lo])
	return x0, x0 + prefixWidth(run, run.Text[lo:hi])
}

// prefixWidth returns the advance of a piece of a run's text, in points.
func prefixWidth(run *TextRun, s string) float64 {
	if s == "" || run.font == nil || run.fontSizeRaw == 0 {
		return 0
	}
	codes, err := run.font.encodeText(s)
	if err != nil {
		// Fall back to an even share of the run's measured width.
		if n := len([]rune(run.Text)); n > 0 {
			return run.Width * float64(len([]rune(s))) / float64(n)
		}
		return 0
	}
	em := run.font.stringWidth(codes, run.charSpacing, run.wordSpacing, run.fontSizeRaw)
	return em / 1000 * run.FontSize * run.horizScale
}

func (rd *Redactor) mark(m RedactionMark) { rd.marks = append(rd.marks, m) }

// stripFileAttachmentAnnots removes every /FileAttachment annotation (inline
// or indirect) from pageDict's /Annots array and drops its filespec streams.
func (rd *Redactor) stripFileAttachmentAnnots(pageDict Dict) {
	arr, ok := rd.r.resolve(pageDict["Annots"]).(Array)
	if !ok {
		return
	}
	kept := make(Array, 0, len(arr))
	removed := false
	for _, entry := range arr {
		ad, ok := rd.r.resolve(entry).(Dict)
		if ok && rd.r.resolve(ad["Subtype"]) == Name("FileAttachment") {
			removed = true
			if num := refNumOr(entry); num != 0 {
				rd.rw.drop[num] = true
			}
			dropFilespec(rd.r, rd.rw, ad["FS"])
			continue
		}
		kept = append(kept, entry)
	}
	if !removed {
		return
	}
	if len(kept) == 0 {
		delete(pageDict, "Annots")
	} else {
		pageDict["Annots"] = kept
	}
}

// dropAnnotations removes annotations that fall inside a redacted area.
func (rd *Redactor) dropAnnotations(page int, pageDict Dict, areas []rect) {
	arr, ok := rd.r.resolve(pageDict["Annots"]).(Array)
	if !ok {
		return
	}
	box := rd.r.pages[page].mediaBox
	height := box[3] - box[1]
	kept := make(Array, 0, len(arr))
	for _, entry := range arr {
		ad, ok := rd.r.resolve(entry).(Dict)
		if !ok {
			kept = append(kept, entry)
			continue
		}
		r, ok := annotRect(rd.r, ad, height, box)
		if !ok {
			kept = append(kept, entry)
			continue
		}
		hit := false
		for _, a := range areas {
			if a.intersects(r) {
				hit = true
				break
			}
		}
		if !hit {
			kept = append(kept, entry)
			continue
		}
		text := ""
		if s, ok := rd.r.resolve(ad["Contents"]).(String); ok {
			text = decodeTextString(s)
		}
		rd.mark(RedactionMark{
			Kind: RedactAnnotation, Page: page,
			X: r.x0, Y: r.y0, W: r.x1 - r.x0, H: r.y1 - r.y0,
			Text: text,
		})
		if ref, ok := entry.(Ref); ok {
			rd.rw.drop[ref.Num] = true
		}
	}
	pageDict["Annots"] = kept
}

// annotRect reads an annotation's rectangle in top-left coordinates.
func annotRect(r *Reader, ad Dict, height float64, box [4]float64) (rect, bool) {
	arr, ok := r.resolve(ad["Rect"]).(Array)
	if !ok || len(arr) != 4 {
		return rect{}, false
	}
	var v [4]float64
	for i, e := range arr {
		f, ok := toFloat(r.resolve(e))
		if !ok {
			return rect{}, false
		}
		v[i] = f
	}
	x0, x1 := minF(v[0], v[2])-box[0], maxF(v[0], v[2])-box[0]
	yTop := height - (maxF(v[1], v[3]) - box[1])
	yBot := height - (minF(v[1], v[3]) - box[1])
	return rect{x0, yTop, x1, yBot}, true
}

// planImages rewrites the image objects that redaction touches.
func (rd *Redactor) planImages(byImage map[Ref][]rect) error {
	// The soft masks written so far, by the object they replace.
	masks := map[int]*image.Gray{}
	for ref, regions := range byImage {
		stm, ok := rd.r.resolve(ref).(*rawStream)
		if !ok {
			continue
		}
		// The full description, not just the size: scrubbing decodes
		// the picture and writes it back, and a one-bit scan decoded as
		// eight bits a sample is written back as noise.
		img := rd.r.describeImage(stm, ref)
		m, err := img.Decode()
		if err != nil || regions == nil || img.Width <= 0 || img.Height <= 0 {
			// An image whose pixels cannot be read is removed whole: a
			// partial scrub is not possible, and leaving it is not an
			// option.
			rd.rw.replace[ref.Num] = blankImage(stm, rd.r)
			continue
		}
		if img.IsStencilMask() {
			// A stencil stays a stencil: see encodeStencilStream.
			rd.rw.replace[ref.Num] = encodeStencilStream(m, regions)
			continue
		}
		// A picture with a soft mask keeps one: see scrubMasked.
		if maskRef, isRef := stm.dict["SMask"].(Ref); isRef {
			if masked, isNRGBA := m.(*image.NRGBA); isNRGBA {
				if _, isStream := rd.r.resolve(maskRef).(*rawStream); isStream {
					pic, alpha := scrubMasked(masked, regions, rd.fill)
					if prev, shared := masks[maskRef.Num]; shared {
						// One mask under two pictures. What is opaque
						// for either stays opaque for both; a mask of
						// another size cannot be joined, and this
						// picture goes on white without one.
						if prev.Rect != alpha.Rect {
							rd.rw.replace[ref.Num] = encodeRGBStream(flattenOnWhite(pic, alpha), stm, rd.r)
							continue
						}
						for i, v := range prev.Pix {
							if v > alpha.Pix[i] {
								alpha.Pix[i] = v
							}
						}
					}
					masks[maskRef.Num] = alpha
					out := encodeRGBStream(pic, stm, rd.r)
					out.dict["SMask"] = maskRef
					rd.rw.replace[ref.Num] = out
					rd.rw.replace[maskRef.Num] = encodeGrayStream(alpha)
					continue
				}
			}
		}
		scrubbed := scrubRegions(m, regions, rd.fill)
		rd.rw.replace[ref.Num] = encodeRGBStream(scrubbed, stm, rd.r)
	}
	return nil
}

// scrubMasked paints over the marked fractions of a picture that has a
// soft mask, and returns its colour and its new mask apart.
//
// Such a picture used to come back as every other scrubbed one does:
// plain colour, no mask. Its colour had been multiplied by its
// transparency on the way, so a logo on a clear ground came back on a
// black one, whatever the region covered — and a picture whose ink IS
// its mask, a few pixels of colour under the letters' shapes, came
// back a dark slab.
//
// It keeps a mask now, a new one: under the regions the fill, fully
// opaque, and everywhere else the colour and the transparency it had.
// The old mask is not carried over. Its samples under a region are as
// much the picture as the colour's are — the letters, where the mask
// draws them — and would have let the page show through the bar.
func scrubMasked(m *image.NRGBA, regions []rect, fill Color) (*image.RGBA, *image.Gray) {
	b := m.Bounds()
	pic := image.NewRGBA(b)
	alpha := image.NewGray(b)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := m.NRGBAAt(x, y)
			// The colour as stored, not as shown: the mask says how
			// much of it shows.
			pic.SetRGBA(x, y, color.RGBA{R: c.R, G: c.G, B: c.B, A: 255})
			alpha.SetGray(x, y, color.Gray{Y: c.A})
		}
	}
	c := color.RGBA{R: fill.R, G: fill.G, B: fill.B, A: 255}
	w, h := float64(b.Dx()), float64(b.Dy())
	for _, r := range regions {
		x0 := b.Min.X + int(r.x0*w)
		x1 := b.Min.X + int(r.x1*w+0.999)
		y0 := b.Min.Y + int(r.y0*h)
		y1 := b.Min.Y + int(r.y1*h+0.999)
		for y := maxI(y0, b.Min.Y); y < minI(y1, b.Max.Y); y++ {
			for x := maxI(x0, b.Min.X); x < minI(x1, b.Max.X); x++ {
				pic.SetRGBA(x, y, c)
				alpha.SetGray(x, y, color.Gray{Y: 255})
			}
		}
	}
	return pic, alpha
}

// flattenOnWhite returns a picture as its mask shows it on white paper.
func flattenOnWhite(pic *image.RGBA, alpha *image.Gray) *image.RGBA {
	b := pic.Bounds()
	out := image.NewRGBA(b)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c, a := pic.RGBAAt(x, y), uint32(alpha.GrayAt(x, y).Y)
			over := func(v uint8) uint8 { return uint8((uint32(v)*a + 255*(255-a) + 127) / 255) }
			out.SetRGBA(x, y, color.RGBA{R: over(c.R), G: over(c.G), B: over(c.B), A: 255})
		}
	}
	return out
}

// encodeGrayStream writes a soft mask: one byte a sample, Flate.
func encodeGrayStream(m *image.Gray) *rawStream {
	b := m.Bounds()
	raw := make([]byte, 0, b.Dx()*b.Dy())
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			raw = append(raw, m.GrayAt(x, y).Y)
		}
	}
	return &rawStream{
		dict: Dict{
			"Type":             Name("XObject"),
			"Subtype":          Name("Image"),
			"Width":            int64(b.Dx()),
			"Height":           int64(b.Dy()),
			"ColorSpace":       Name("DeviceGray"),
			"BitsPerComponent": int64(8),
			"Filter":           Name("FlateDecode"),
		},
		data: mustFlate(raw),
	}
}

// encodeStencilStream writes a scrubbed stencil mask back as a
// stencil mask, the marked regions painted solid.
//
// A stencil has no colour of its own and is not there where it does
// not paint; a scan split into a photograph and a layer of crisp text
// stores the text this way, over the photograph. Written back as an
// ordinary picture, as every other scrubbed image is, the layer would
// turn opaque and hide everything under it. Kept as a stencil, the
// scrubbed regions are poured in the same colour as the text they
// held — a solid bar where the words were — and the rest of the page
// keeps showing through.
//
// m is the mask as Decode returns it: painted samples black. The
// result is one bit a sample with the default polarity (a zero bit
// paints), so the original's /Decode is not carried over.
func encodeStencilStream(m image.Image, regions []rect) *rawStream {
	b := m.Bounds()
	w, h := b.Dx(), b.Dy()
	rowBytes := (w + 7) / 8
	bits := make([]byte, rowBytes*h)
	for i := range bits {
		bits[i] = 0xFF // nothing painted
	}
	paint := func(x, y int) { bits[y*rowBytes+x/8] &^= 0x80 >> uint(x%8) }
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if r, _, _, _ := m.At(b.Min.X+x, b.Min.Y+y).RGBA(); r < 0x8000 {
				paint(x, y)
			}
		}
	}
	fw, fh := float64(w), float64(h)
	for _, r := range regions {
		x0, x1 := int(r.x0*fw), int(r.x1*fw+0.999)
		y0, y1 := int(r.y0*fh), int(r.y1*fh+0.999)
		for y := maxI(y0, 0); y < minI(y1, h); y++ {
			for x := maxI(x0, 0); x < minI(x1, w); x++ {
				paint(x, y)
			}
		}
	}
	return &rawStream{
		dict: Dict{
			"Type":             Name("XObject"),
			"Subtype":          Name("Image"),
			"Width":            int64(w),
			"Height":           int64(h),
			"ImageMask":        true,
			"BitsPerComponent": int64(1),
			"Filter":           Name("FlateDecode"),
		},
		data: mustFlate(bits),
	}
}

// stripDocumentMetadata discards the XMP metadata stream, which holds a
// copy of the title, author and history the information dictionary does,
// along with the actions a document can carry.
//
// It used to delete the catalog's whole /Names dictionary, which did
// remove the embedded files hiding in there and took the named
// destinations with them — so every internal link in the document
// stopped working. The entries are now named one at a time: the scripts
// go, because a script is behaviour rather than content and is a way out
// of the document; the destinations stay, because a heading a link
// points at is not metadata. Embedded files always go, with the
// attachments (dropAttachments).
func (rd *Redactor) hardenCatalog() {
	rootRef, ok := rd.r.trailer["Root"].(Ref)
	if !ok {
		return
	}
	root, ok := rd.r.resolve(rootRef).(Dict)
	if !ok {
		return
	}
	newRoot := rd.pendingRoot(root)
	if _, has := newRoot["PieceInfo"]; has {
		delete(newRoot, "PieceInfo")
		rd.rw.replace[rootRef.Num] = newRoot
	}
}

func (rd *Redactor) stripDocumentMetadata() {
	rootRef, ok := rd.r.trailer["Root"].(Ref)
	if !ok {
		return
	}
	root, ok := rd.r.resolve(rootRef).(Dict)
	if !ok {
		return
	}
	newRoot := rd.pendingRoot(root)
	changed := false
	for _, key := range []Name{"Metadata", "OpenAction", "AA"} {
		if _, has := newRoot[key]; has {
			delete(newRoot, key)
			changed = true
		}
	}
	if names, ok := rd.r.resolve(newRoot["Names"]).(Dict); ok {
		if _, has := names["JavaScript"]; has {
			trimmed := names.Clone()
			delete(trimmed, "JavaScript")
			if len(trimmed) == 0 {
				delete(newRoot, "Names")
			} else {
				newRoot["Names"] = trimmed
			}
			changed = true
		}
	}
	if changed {
		rd.rw.replace[rootRef.Num] = newRoot
	}
}

// pendingRoot returns the catalog this plan is building, so two steps
// that both change it do not undo one another.
func (rd *Redactor) pendingRoot(root Dict) Dict {
	if num := refNumOr(rd.r.trailer["Root"]); num != 0 {
		if pending, ok := rd.rw.replace[num].(Dict); ok {
			return pending
		}
	}
	return cloneDict(root)
}

// --- geometry and text helpers ---

// runRect returns a run's bounding box. The vertical extent is taken from
// the font size, since a run carries no per-glyph outline.
func runRect(run *TextRun) rect {
	const ascender, descender = 0.75, 0.25
	return rect{
		x0: run.X, x1: run.X + run.Width,
		y0: run.Y - run.FontSize*ascender,
		y1: run.Y + run.FontSize*descender,
	}
}

// axisAligned reports whether a run reads left to right, which is what
// splitting it at a character boundary assumes.
func axisAligned(run *TextRun) bool {
	return run.tm[1] == 0 && run.tm[2] == 0 && run.tm[0] > 0
}

// runRangeInArea returns the character range of a run that falls inside
// an area, measured by advancing through the run's own metrics.
func runRangeInArea(run *TextRun, a rect) (int, int, bool) {
	runes := []rune(run.Text)
	if len(runes) == 0 || run.Width <= 0 {
		return 0, 0, false
	}
	if spans := movedCharSpans(run); spans != nil {
		lo, hi := -1, -1
		for b := 0; b < len(run.Text); {
			_, size := utf8.DecodeRuneInString(run.Text[b:])
			if mid := run.X + (spans[b][0]+spans[b][1])/2; mid >= a.x0 && mid <= a.x1 {
				if lo < 0 {
					lo = b
				}
				hi = b + size
			}
			b += size
		}
		if lo < 0 {
			return 0, 0, false
		}
		return lo, hi, true
	}
	lo, hi := -1, -1
	x := run.X
	byteAt := 0
	for i, ch := range runes {
		w := run.Width / float64(len(runes))
		if adv, ok := runeAdvance(run, ch); ok {
			w = adv
		}
		// A character counts as inside when its middle is.
		if mid := x + w/2; mid >= a.x0 && mid <= a.x1 {
			if lo < 0 {
				lo = byteAt
			}
			hi = byteAt + len(string(ch))
		}
		x += w
		byteAt += len(string(ch))
		_ = i
	}
	if lo < 0 {
		return 0, 0, false
	}
	return lo, hi, true
}

// movedCharSpans returns, for each byte of a run's text, where the
// character it belongs to starts and ends along the baseline, in points
// from the run's start, as the run's codes were drawn (codeAt, codeW).
// Only for a run whose own moves part its words (spaceAt, tightAt): there
// the moves of the show-text array are columns and word spaces, and
// measuring the characters one after another, as the rest of this file
// does, put a row of table headers drawn as one array — "First Fourth
// First" — in one column's width, and a line set with moves for spaces
// a space short for every word before the one barred: the bar over
// "world" in "Hello big wide world" stood ten points left of it. nil for
// any other run, which is measured as it always was.
func movedCharSpans(run *TextRun) [][2]float64 {
	if len(run.spaceAt) == 0 && len(run.tightAt) == 0 {
		return nil
	}
	if len(run.codeAt) == 0 || len(run.codeAt) != len(run.codeText) || len(run.codeW) != len(run.codeAt) {
		return nil
	}
	spans := make([][2]float64, 0, len(run.Text))
	off := 0
	for i, k := range run.codeText {
		if k == 0 {
			continue
		}
		if off+k > len(run.Text) {
			return nil
		}
		at, w := run.codeAt[i]*run.emPts, run.codeW[i]*run.emPts
		piece := run.Text[off : off+k]
		m := utf8.RuneCountInString(piece)
		j := 0
		for _, r := range piece {
			s, e := at+w*float64(j)/float64(m), at+w*float64(j+1)/float64(m)
			for n := utf8.RuneLen(r); n > 0; n-- {
				spans = append(spans, [2]float64{s, e})
			}
			j++
		}
		off += k
	}
	if off != len(run.Text) || len(spans) != len(run.Text) {
		return nil
	}
	return spans
}

// runeAdvance returns one character's advance in points, in the run's
// font and size.
func runeAdvance(run *TextRun, ch rune) (float64, bool) {
	if run.font == nil || run.fontSizeRaw == 0 {
		return 0, false
	}
	codes, err := run.font.encodeText(string(ch))
	if err != nil {
		return 0, false
	}
	em := run.font.stringWidth(codes, run.charSpacing, run.wordSpacing, run.fontSizeRaw)
	scale := run.FontSize
	if run.fontSizeRaw != 0 {
		scale = run.FontSize
	}
	return em / 1000 * scale * run.horizScale, true
}

// mergeRanges sorts and merges overlapping character ranges.
func mergeRanges(in [][2]int, n int) [][2]int {
	var clean [][2]int
	for _, r := range in {
		lo, hi := r[0], r[1]
		if lo < 0 {
			lo = 0
		}
		if hi > n {
			hi = n
		}
		if lo < hi {
			clean = append(clean, [2]int{lo, hi})
		}
	}
	for i := 1; i < len(clean); i++ {
		for j := i; j > 0 && clean[j][0] < clean[j-1][0]; j-- {
			clean[j], clean[j-1] = clean[j-1], clean[j]
		}
	}
	var out [][2]int
	for _, r := range clean {
		if len(out) > 0 && r[0] <= out[len(out)-1][1] {
			if r[1] > out[len(out)-1][1] {
				out[len(out)-1][1] = r[1]
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// redactedOps builds the content-stream operation that draws a run with
// the marked characters missing. The gap they occupied is preserved with
// a kern, so nothing else on the line moves.
func redactedOps(run *TextRun, ranges [][2]int) ([]byte, string, error) {
	if len(ranges) == 1 && ranges[0][0] == 0 && ranges[0][1] == len(run.Text) {
		return nil, run.Text, nil
	}
	// The kept characters are written back as the very codes that drew
	// them. Re-encoding through the font would fail on any document
	// whose encoding cannot be inverted, and the fallback for that is to
	// drop the whole run — far more than was asked for.
	if len(run.codes) == 0 || len(run.codeText) == 0 {
		return nil, run.Text, errNoCodes
	}
	// Every kept code where it was drawn (placedRedactedOps), in any run
	// whose codes are placed: a run that only kerns its letters lost its
	// kerns when the kept codes were written one after another, and the
	// rest of the line stood a little left of where it was.
	if placed := len(run.codeAt) > 0 && len(run.codeAt) == len(run.codeText) && len(run.codeW) == len(run.codeAt); placed {
		if ops, removed, ok := placedRedactedOps(run, ranges); ok {
			return ops, removed, nil
		}
	}
	var b strings.Builder
	var removed strings.Builder
	b.WriteString("[")
	at := 0
	emit := func(lo, hi int) {
		if lo >= hi {
			return
		}
		if codes := run.codeSlice(lo, hi); len(codes) > 0 {
			fmt.Fprintf(&b, "<%X>", codes)
		}
	}
	for _, r := range ranges {
		emit(at, r[0])
		removed.WriteString(run.Text[r[0]:r[1]])
		gone := run.codeSlice(r[0], r[1])
		em := run.font.stringWidth(gone, run.charSpacing, run.wordSpacing, run.fontSizeRaw)
		// A negative number in a TJ array advances the pen, leaving the
		// removed text's space empty so nothing after it moves.
		fmt.Fprintf(&b, " %s ", fl(-em))
		at = r[1]
	}
	emit(at, len(run.Text))
	b.WriteString("] TJ")
	return []byte(b.String()), removed.String(), nil
}

// placedRedactedOps is redactedOps for a run whose own moves part its
// words (movedCharSpans): each kept code is written where it was drawn
// (codeAt), with a move wherever the pen would not otherwise stand there,
// and the operation ends where it ended. Written as redactedOps writes
// any other run — the kept codes one after another, a move the width of
// each removed stretch — every move of the array was lost: "Hello big
// wide world" set with moves for spaces, "big" taken out, read "Hello
// wideworld", every word after the cut drawn a space further left for
// each move before it, and a table's header row taken partly out drew
// what it kept in the next column. ok is false when the codes do not
// account for the run.
// codeByteLen returns the raw input byte length of code index i in run.codes.
func (run *TextRun) codeByteLen(i int) int {
	if i >= 0 && i < len(run.codeBytes) && run.codeBytes[i] > 0 {
		return run.codeBytes[i]
	}
	if run.codeStep >= 1 {
		return run.codeStep
	}
	return 1
}

func placedRedactedOps(run *TextRun, ranges [][2]int) (ops []byte, removedText string, ok bool) {
	totalBytes := 0
	for i := range run.codeText {
		totalBytes += run.codeByteLen(i)
	}
	if totalBytes != len(run.codes) {
		return nil, "", false
	}
	var b, removed strings.Builder
	b.WriteString("[")
	var kept []byte
	flush := func() {
		if len(kept) > 0 {
			fmt.Fprintf(&b, "<%X>", kept)
			kept = kept[:0]
		}
	}
	move := func(d float64) {
		// A move of a millionth of an em is the sum of the run's widths
		// taken another way, not a move.
		if math.Abs(d) > 1e-6 {
			flush()
			fmt.Fprintf(&b, " %s ", fl(-d))
		}
	}
	pen, at, byteOff := 0.0, 0, 0
	for i, n := range run.codeText {
		cb := run.codeByteLen(i)
		start, end := byteOff, byteOff+cb
		byteOff = end
		gone := false
		for _, r := range ranges {
			// As codeSlice decides what a range holds.
			if at >= r[0] && (at+n <= r[1] || (n == 0 && at < r[1])) {
				gone = true
				break
			}
		}
		if !gone {
			move(run.codeAt[i] - pen)
			kept = append(kept, run.codes[start:end]...)
			pen = run.codeAt[i] + run.codeW[i]
		}
		at += n
	}
	move(run.advance - pen)
	flush()
	b.WriteString("] TJ")
	for _, r := range ranges {
		removed.WriteString(run.Text[r[0]:r[1]])
	}
	return []byte(b.String()), removed.String(), true
}

// errNoCodes reports a run whose original character codes were not
// recorded, which leaves removing the whole operation as the only option.
var errNoCodes = errors.New("gopdf: the run's character codes are unknown")

// codeSlice returns the character codes that drew a byte range of a run's
// text. The mapping runs through codeText, which records how much text
// each code produced, so a ligature or a multi-character code maps
// correctly rather than by assuming one code per character.
func (run *TextRun) codeSlice(lo, hi int) []byte {
	var out []byte
	at, byteOff := 0, 0
	for i, n := range run.codeText {
		cb := run.codeByteLen(i)
		start, end := byteOff, byteOff+cb
		byteOff = end
		if end > len(run.codes) {
			break
		}
		// A code is kept when the text it produced lies in the range.
		// A code that produced nothing follows the character before it.
		if at >= lo && (at+n <= hi || (n == 0 && at < hi)) {
			out = append(out, run.codes[start:end]...)
		}
		at += n
	}
	return out
}

// --- image scrubbing ---

// areasOver returns the areas that reach a drawn image, with the
// rectangle the image is drawn in.
func areasOver(img ImageRef, areas []rect) (drawn rect, over []rect) {
	if img.W == 0 || img.H == 0 {
		return rect{}, nil
	}
	drawn = rect{img.X, img.Y, img.X + img.W, img.Y + img.H}
	for _, a := range areas {
		if a.intersects(drawn) {
			over = append(over, a)
		}
	}
	return drawn, over
}

// imageRegion converts a page-space area into the image's own pixel-space
// fractions, as a rectangle with coordinates from 0 to 1.
func imageRegion(area, drawn rect) rect {
	w, h := drawn.x1-drawn.x0, drawn.y1-drawn.y0
	if w <= 0 || h <= 0 {
		return rect{0, 0, 1, 1}
	}
	return rect{
		x0: clamp01((maxF(area.x0, drawn.x0) - drawn.x0) / w),
		y0: clamp01((maxF(area.y0, drawn.y0) - drawn.y0) / h),
		x1: clamp01((minF(area.x1, drawn.x1) - drawn.x0) / w),
		y1: clamp01((minF(area.y1, drawn.y1) - drawn.y0) / h),
	}
}

// invertMatrix returns the inverse of a 2D affine matrix, or false if singular.
func invertMatrix(m matrix) (matrix, bool) {
	det := m[0]*m[3] - m[1]*m[2]
	if math.Abs(det) < 1e-12 {
		return matrix{}, false
	}
	return matrix{
		m[3] / det,
		-m[1] / det,
		-m[2] / det,
		m[0] / det,
		(m[2]*m[5] - m[3]*m[4]) / det,
		(m[1]*m[4] - m[0]*m[5]) / det,
	}, true
}

// imagePageOrigin returns the PDF mediaBox lower-left X and upper-right Y
// converting between PDF user space and gopdf's top-left page coordinates:
// x_page = x_pdf - box0, y_page = box3 - y_pdf.
func imagePageOrigin(img ImageRef) (box0, box3 float64) {
	if img.r != nil && img.Page >= 0 && img.Page < len(img.r.pages) {
		mb := img.r.pages[img.Page].mediaBox
		return mb[0], mb[3]
	}
	lo, hi := unitSquareBounds(matrix(img.Matrix))
	return lo[0] - img.X, img.Y + hi[1]
}

// imageRegionFor converts a top-left page-space area into the image's own
// pixel-space fractions [0..1] by inverting img.Matrix, handling rotated,
// mirrored, and Y-flipped image placements accurately.
func imageRegionFor(area rect, img ImageRef, drawn rect) rect {
	if img.Matrix == [6]float64{} {
		return imageRegion(area, drawn)
	}
	inv, ok := invertMatrix(matrix(img.Matrix))
	if !ok {
		return imageRegion(area, drawn)
	}
	clipped := rect{
		x0: maxF(area.x0, drawn.x0),
		y0: maxF(area.y0, drawn.y0),
		x1: minF(area.x1, drawn.x1),
		y1: minF(area.y1, drawn.y1),
	}
	if !clipped.valid() {
		return rect{}
	}
	box0, box3 := imagePageOrigin(img)
	corners := [4][2]float64{
		{clipped.x0, clipped.y0},
		{clipped.x1, clipped.y0},
		{clipped.x0, clipped.y1},
		{clipped.x1, clipped.y1},
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, pt := range corners {
		px := pt[0] + box0
		py := box3 - pt[1]
		u, v := inv.apply(px, py)
		// PDF image space maps (0,1) to top-left pixel (0,0) and (1,0) to bottom-right (1,1).
		rx, ry := u, 1-v
		if rx < minX {
			minX = rx
		}
		if rx > maxX {
			maxX = rx
		}
		if ry < minY {
			minY = ry
		}
		if ry > maxY {
			maxY = ry
		}
	}
	return rect{
		x0: clamp01(minX),
		y0: clamp01(minY),
		x1: clamp01(maxX),
		y1: clamp01(maxY),
	}
}

// remapResources returns a cloned resource dictionary with any /XObject or
// /Pattern references listed in remap replaced by their new per-page copies.
func remapResources(r *Reader, resVal any, remap map[int]Ref) (any, bool) {
	res, ok := r.resolve(resVal).(Dict)
	if !ok || len(remap) == 0 {
		return resVal, false
	}
	var outRes Dict
	for _, cat := range []Name{"XObject", "Pattern"} {
		sub, ok := r.resolve(res[cat]).(Dict)
		if !ok {
			continue
		}
		var outSub Dict
		for k, v := range sub {
			ref, isRef := v.(Ref)
			if !isRef {
				continue
			}
			newRef, hit := remap[ref.Num]
			if !hit || newRef.Num == ref.Num {
				continue
			}
			if outSub == nil {
				outSub = cloneDict(sub)
			}
			outSub[k] = newRef
		}
		if outSub != nil {
			if outRes == nil {
				outRes = cloneDict(res)
			}
			outRes[cat] = outSub
		}
	}
	if outRes == nil {
		return resVal, false
	}
	return outRes, true
}

// dedupSplices removes duplicate or nested splices produced when a shared
// Form XObject is scanned multiple times on the same page.
func dedupSplices(in []splice) []splice {
	if len(in) <= 1 {
		return in
	}
	sorted := append([]splice(nil), in...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].start != sorted[j].start {
			return sorted[i].start < sorted[j].start
		}
		return sorted[i].end > sorted[j].end
	})
	out := make([]splice, 0, len(sorted))
	for _, s := range sorted {
		if len(out) == 0 {
			out = append(out, s)
			continue
		}
		last := &out[len(out)-1]
		if s.start == last.start && s.end == last.end {
			// If one splice deletes the span entirely and another replaces
			// it, prefer the deletion so redacted text never survives.
			if len(s.repl) == 0 {
				last.repl = nil
			}
			continue
		}
		if s.start < last.end {
			if len(last.repl) == 0 && len(s.repl) == 0 {
				if s.end > last.end {
					last.end = s.end
				}
				continue
			}
			if s.end <= last.end && len(last.repl) == 0 {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

// scrubRegions paints over the marked fractions of an image and returns
// the result.
func scrubRegions(m image.Image, regions []rect, fill Color) *image.RGBA {
	b := m.Bounds()
	out := image.NewRGBA(b)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			out.Set(x, y, m.At(x, y))
		}
	}
	c := color.RGBA{R: fill.R, G: fill.G, B: fill.B, A: 255}
	w, h := float64(b.Dx()), float64(b.Dy())
	for _, r := range regions {
		x0 := b.Min.X + int(r.x0*w)
		x1 := b.Min.X + int(r.x1*w+0.999)
		y0 := b.Min.Y + int(r.y0*h)
		y1 := b.Min.Y + int(r.y1*h+0.999)
		for y := maxI(y0, b.Min.Y); y < minI(y1, b.Max.Y); y++ {
			for x := maxI(x0, b.Min.X); x < minI(x1, b.Max.X); x++ {
				out.SetRGBA(x, y, c)
			}
		}
	}
	return out
}

// encodeRGBStream re-encodes a scrubbed image as a plain Flate RGB image,
// dropping whatever filter and colour space it had. Re-encoding is the
// point: the original samples must not survive.
func encodeRGBStream(m *image.RGBA, old *rawStream, r *Reader) *rawStream {
	b := m.Bounds()
	raw := make([]byte, 0, b.Dx()*b.Dy()*3)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := m.RGBAAt(x, y)
			raw = append(raw, c.R, c.G, c.B)
		}
	}
	dict := Dict{
		"Type":             Name("XObject"),
		"Subtype":          Name("Image"),
		"Width":            int64(b.Dx()),
		"Height":           int64(b.Dy()),
		"ColorSpace":       Name("DeviceRGB"),
		"BitsPerComponent": int64(8),
		"Filter":           Name("FlateDecode"),
	}
	// Only the plainest entries carry over. The picture's own mask is
	// not one of them — its samples under a scrubbed area are part of
	// what had to go; planImages gives a masked picture a new one — and
	// /Alternates offers a second, unscrubbed version of the very same
	// picture.
	for _, keep := range []Name{"Intent"} {
		if v, ok := old.dict[keep]; ok {
			dict[keep] = v
		}
	}
	return &rawStream{dict: dict, data: mustFlate(raw)}
}

// blankImage replaces an image whose pixels could not be decoded with a
// single opaque pixel, which removes the samples entirely.
func blankImage(old *rawStream, r *Reader) *rawStream {
	return &rawStream{
		dict: Dict{
			"Type":             Name("XObject"),
			"Subtype":          Name("Image"),
			"Width":            int64(1),
			"Height":           int64(1),
			"ColorSpace":       Name("DeviceGray"),
			"BitsPerComponent": int64(8),
			"Filter":           Name("FlateDecode"),
		},
		data: mustFlate([]byte{0}),
	}
}

// --- stream helpers ---

func compressedStream(data []byte) *rawStream {
	return &rawStream{
		dict: Dict{"Filter": Name("FlateDecode")},
		data: mustFlate(data),
	}
}

func compressedStreamWith(old Dict, data []byte) *rawStream {
	dict := cloneDict(old)
	delete(dict, "DecodeParms")
	delete(dict, "DP")
	dict["Filter"] = Name("FlateDecode")
	return &rawStream{dict: dict, data: mustFlate(data)}
}

func minI(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxI(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// mustFlate compresses, falling back to the raw bytes if compression
// fails, which keeps a stream writable either way.
func mustFlate(b []byte) []byte {
	out, err := flateCompress(b)
	if err != nil {
		return b
	}
	return out
}
