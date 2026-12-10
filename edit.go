package gopdf

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FitMode controls how a text replacement of a different width is fitted
// back into the original layout.
type FitMode int

const (
	// FitAdvance keeps everything that follows the replaced text exactly
	// where it was, by compensating for the width difference. The
	// replacement itself may be shorter or longer than the text it
	// replaced. This is the default and the safest choice.
	FitAdvance FitMode = iota
	// FitScale additionally scales the replacement horizontally so it
	// occupies precisely the original width. Use it when the replacement
	// would otherwise overlap adjacent content.
	FitScale
	// FitNone writes the replacement at its natural width and lets the
	// rest of the line shift, as a word processor would.
	FitNone
)

// textPiece is one string of a show-text operation: where it sits in the
// content stream, and the range of the run's Text it produced.
type textPiece struct {
	start, end int // byte span of the string literal in the stream
	from, to   int // byte range within the run's Text
}

// TextRun is one run of text in an existing page, as the page's content
// stream draws it: a single show-text operation with its position, font
// and size. Runs are the unit of editing.
type TextRun struct {
	// Text is the run's decoded text.
	Text string
	// X and Y are the position of the run's baseline origin in points,
	// measured from the top-left of the page like the rest of this
	// package's coordinates.
	X, Y float64
	// FontSize is the effective size in points, after transforms.
	FontSize float64
	// FontName is the run's font resource name in the source file.
	FontName string
	// Width is the run's advance width in points.
	Width float64

	target     *editTarget
	start, end int // byte span of the whole operation in the content stream
	font       *fontInfo
	tm         matrix // text matrix at the start of the run
	// lm is the text line matrix in force when the run was drawn: what
	// the moves that follow it in the stream (Td, T*) start from.
	lm          matrix
	advance     float64 // original advance in 1/1000 em
	charSpacing float64
	wordSpacing float64
	horizScale  float64 // Tz as a fraction (1.0 = 100%)
	fontSizeRaw float64 // the Tf operand, before transforms
	fillOp      string  // the fill-colour operation in force, verbatim
	replaced    bool

	// codes holds the character codes the run originally drew, codeText
	// how many bytes of Text each of them produced, and codeBytes how many
	// raw input bytes in codes each code consumed. Together they let a
	// range of the text be mapped back to the codes behind it, so
	// characters can be removed without re-encoding the rest.
	codes     []byte
	codeStep  int
	codeText  []int
	codeBytes []int
	// op is the show-text operator that drew this run. A lone Tj has
	// nothing around its string to preserve, so it can be rewritten
	// freely; a TJ array carries the kerns that justify a line, and only
	// its strings may be touched.
	op string
	// pieces records, for each string this operation drew, where that
	// string sits in the content stream and which part of Text it
	// produced. A show-text operation is often an array of strings with
	// kerns between them, and an edit that rewrites the whole operation
	// throws those kerns away — which on a justified line is every gap
	// between its words. Knowing the pieces lets a replacement touch one
	// string and leave the rest of the operation byte for byte.
	pieces []textPiece
	// spaceAt holds the byte offsets in Text where the operation moved
	// the pen far enough that a reader sees a word break. The text is
	// left as the document encoded it; anything matching against a run
	// reads it through these.
	spaceAt []int
	// tightAt holds the byte offsets in Text where the operation moved
	// the pen less than a reader of this package takes for a word break
	// but more than a kern: a word space by another reader's rule
	// (redact_match.go, tightGaps). A journal set "40 µM flavodoxin" with
	// a sixth of an em between the words, two thirds of its font's space:
	// pdftotext read three words, this package one, and the marked
	// "flavodoxin" inside it was neither removed nor found by the check.
	tightAt []int
	// codeAt and codeW place each code of codes along the baseline: where
	// the pen stood when it was drawn and how far it moved the pen, in
	// thousandths of an em with spacing applied, the moves of a show-text
	// array between its strings counted in. emPts turns them into points.
	// A row of table headers drawn as one array, "First Fourth First" with
	// a column's width between the words, is one run; only these say
	// which column each word stands in. nil when the codes could not be
	// told apart.
	codeAt, codeW []float64
	emPts         float64
	// renderMode is the Tr in force, and baseFont the font's /BaseFont
	// with its subset prefix, which is what identifies the face rather
	// than the resource name the page happens to give it.
	renderMode int
	baseFont   string
	// clip is the box the page cuts its drawing to where the run is
	// drawn (clipBox), nil where it cuts to nothing narrower than the
	// page; upright says its baseline runs from left to right across
	// the page, which is what the box is measured against.
	clip    *clipBox
	upright bool
	// paint is the record of what the page paints (paintLog), and
	// painted how much of it had been painted when the run was drawn.
	paint   *paintLog
	painted int

	// span is the marked-content sequence with replacement text the run
	// stands in, nil for any other run; glyphs is what the run read as
	// before that text was put over it (actualtext.go), and glyphOf, on
	// the copy of a run made to match that reading, the run it is of.
	// pieceCodes gives, for each of pieces, the codes it drew.
	span       *actualSpan
	glyphs     *glyphReading
	glyphOf    *TextRun
	pieceCodes [][2]int
	// unreadAt holds the places, among the run's codes, of those that
	// read as nothing and draw something (unread.go).
	unreadAt []int

	// style carries a pending restyle, applied when the run is written.
	style *TextStyle
	// owner registers new fonts when a restyle changes the typeface.
	owner styleHost
}

// editTarget is one editable content stream: either the page's own, or
// that of a form XObject the page draws.
type editTarget struct {
	content   []byte
	resources any
	stream    *rawStream // nil for the page's own content
	splices   []splice
	// tiled marks the cell of a tiling pattern: what it draws stands
	// wherever the pattern is painted, not at one place on the page.
	tiled bool
	// spans are the marked-content sequences with replacement text that
	// hold a show-text operation (actualtext.go).
	spans []*actualSpan
}

type splice struct {
	start, end int
	repl       []byte
}

// EditablePage is a page imported from an existing document with its
// content left editable. It embeds *Page, so the whole drawing API is
// available for adding content on top; the text-editing methods rewrite
// the content the source file already had.
//
// Changes are materialized when the document is written.
type EditablePage struct {
	*Page

	doc           *Document
	r             *Reader
	targets       []*editTarget
	runs          []*TextRun
	fit           FitMode
	maxExtraLines int
	// flows caches the page's paragraphs so repeated edits accumulate.
	flows   []*Flow
	apCount int // appearance streams placed on this page
	flushed bool
}

// rawOp appends a raw content-stream operator to the page. It is used for
// content that references resources registered directly in the page's own
// resource dictionary.
func (e *EditablePage) rawOp(s string) {
	e.Page.op("%s", s)
}

// SetFitMode selects how replacements of a different width are fitted.
func (e *EditablePage) SetFitMode(m FitMode) { e.fit = m }

// Runs returns every text run on the page, in content order, including
// runs inside form XObjects the page draws.
func (e *EditablePage) Runs() []*TextRun {
	return e.runs
}

// ExtractText returns the page's current text, with line breaks inferred
// from the runs' positions. It reflects any replacements made so far.
//
// This is deliberately not called Text: the embedded Page's Text method
// draws new text on top of the page.
func (e *EditablePage) ExtractText() string {
	var sb strings.Builder
	lastY := math.Inf(1)
	for i, run := range e.runs {
		if i > 0 && math.Abs(run.Y-lastY) > 0.5 {
			sb.WriteByte('\n')
		}
		sb.WriteString(run.Text)
		lastY = run.Y
	}
	return sb.String()
}

// EditPage imports a page from an existing document with its content
// stream left editable, preserving the page's own resources, media box
// and rotation exactly.
//
// Unlike ImportPage, which places the source page as an opaque form
// XObject, EditPage keeps the original operators so their text can be
// rewritten in place.
func (d *Document) EditPage(r *Reader, index int) (*EditablePage, error) {
	if index < 0 || index >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range (document has %d pages)", index, r.NumPages())
	}
	pi := r.pages[index]
	content, err := r.pageContent(pi.dict)
	if err != nil {
		return nil, fmt.Errorf("gopdf: editing page %d: %w", index, err)
	}
	im := &importer{r: r, d: d, memo: d.importMemo(r)}

	// Resources are copied as a direct dictionary (with its category
	// sub-dictionaries also direct) so new resources can be merged in.
	resources, err := im.copyResourcesFlat(pi.resources)
	if err != nil {
		return nil, fmt.Errorf("gopdf: editing page %d: %w", index, err)
	}

	w := pi.mediaBox[2] - pi.mediaBox[0]
	h := pi.mediaBox[3] - pi.mediaBox[1]
	p := d.AddPageSize(PageSize{W: w, H: h})
	p.rotate = pi.rotate
	p.mediaBox = &[4]float64{pi.mediaBox[0], pi.mediaBox[1], pi.mediaBox[2], pi.mediaBox[3]}
	p.ownResources = resources
	p.resPrefix = freeResourcePrefix(resources)

	e := &EditablePage{Page: p, doc: d, r: r, fit: FitAdvance}
	pageTarget := &editTarget{content: content, resources: pi.resources}

	// Collect the page's own runs, descending into form XObjects, whose
	// copied streams stay editable too.
	sc := &runScanner{
		r:         r,
		mediaBox:  p.mediaBox,
		targets:   []*editTarget{pageTarget},
		seen:      make(map[Ref]bool),
		infos:     make(map[any]*fontInfo),
		adoptForm: im.copiedStream,
	}
	sc.scan(pageTarget, pi.resources, identityMatrix, 0)
	e.targets, e.runs = sc.targets, sc.runs
	for _, run := range e.runs {
		run.owner = e
	}

	d.editables = append(d.editables, e)
	return e, nil
}

// copyResourcesFlat deep-copies a resource dictionary, keeping the top
// level and its category sub-dictionaries direct so entries can be merged.
func (im *importer) copyResourcesFlat(res any) (Dict, error) {
	src, ok := im.r.resolve(res).(Dict)
	if !ok {
		return Dict{}, nil
	}
	out := make(Dict, len(src))
	for k, v := range src {
		switch k {
		case "Font", "XObject", "ExtGState", "Shading", "Pattern", "ColorSpace":
			sub, ok := im.r.resolve(v).(Dict)
			if !ok {
				break
			}
			cp := make(Dict, len(sub))
			for sk, sv := range sub {
				c, err := im.copy(sv, 0)
				if err != nil {
					return nil, err
				}
				cp[sk] = c
			}
			out[k] = cp
			continue
		}
		c, err := im.copy(v, 0)
		if err != nil {
			return nil, err
		}
		out[k] = c
	}
	return out, nil
}

// freeResourcePrefix picks a prefix for this library's own resource names
// that cannot collide with any name the source page already uses.
func freeResourcePrefix(res Dict) string {
	used := make(map[string]bool)
	for _, cat := range []Name{"Font", "XObject", "ExtGState"} {
		if sub, ok := res[cat].(Dict); ok {
			for k := range sub {
				used[string(k)] = true
			}
		}
	}
	for _, prefix := range []string{"Gp", "GpX", "GpXX", "GpXXX"} {
		clash := false
		for name := range used {
			if strings.HasPrefix(name, prefix) {
				clash = true
				break
			}
		}
		if !clash {
			return prefix
		}
	}
	return "GopdfGenerated"
}

// --- scanning runs out of content streams ---

// runScanner walks content streams and collects their text runs. It is
// shared by EditPage, which copies content into a new document, and by
// Updater, which rewrites objects in the original file; adoptForm is the
// only difference between them.
type runScanner struct {
	r        *Reader
	mediaBox *[4]float64
	runs     []*TextRun
	targets  []*editTarget
	seen     map[Ref]bool
	// infos caches font metadata across every content stream of the page,
	// so the record of which glyphs the document actually draws is
	// complete before any replacement is encoded.
	infos map[any]*fontInfo
	// adoptForm claims a form XObject for editing and returns the stream
	// whose data should carry the edits back. Returning nil declines the
	// form, which a scanner that edits must respect: runs it cannot write
	// back are runs it must not offer.
	adoptForm func(entry any) *rawStream
	// readOnly descends into a form even when adoptForm declines it,
	// which is what reading a page wants and editing one must not do.
	readOnly bool
	// truncated records that a content stream was too large to lex
	// whole, so what was collected is a prefix and not the page.
	truncated bool
	// patterns holds the tiling patterns already read on this page: a
	// pattern paints its cell as often as the filled area takes, and
	// says what it says once.
	patterns map[*rawStream]bool
	// outer is the clip in force where the form being read is drawn:
	// what it draws is cut to it as well.
	outer *clipBox
	// paint records the areas the page fills, in the order it fills
	// them (clip.go).
	paint *paintLog
	// unread counts the glyphs drawn visibly that read as nothing and
	// stand in no span with replacement text, and unreadAt holds where
	// they are drawn (unread.go).
	unread        int
	unreadAt      [][4]float64
	unreadInWords int
}

// contentToken is a lexed content-stream token with its byte span.
type contentToken struct {
	val        any
	start, end int
}

func tokenizeContent(data []byte) []contentToken {
	out, _ := tokenizeContentLimited(data)
	return out
}

// maxContentTokens bounds how much of a content stream is lexed at once.
//
// The cap is on memory, not on tokens for their own sake: a token costs
// around ninety-six bytes once its value is boxed, so a stream of
// nothing but short tokens allocates some ninety times its own size. A
// content stream arrives decompressed, and a small file can carry a very
// large one.
//
// Where to put it is a measured question. The densest page of a real
// justified document runs to about eight thousand tokens for forty
// kilobytes of operators; the densest this package's own generator makes
// is a few hundred. Two million is two hundred times the first and still
// bounds the list at a couple of hundred megabytes. Beyond it the
// truncation is reported rather than a prefix quietly handed back.
const maxContentTokens = 1 << 21

// tokenizeContentLimited lexes a content stream, reporting whether it had
// to stop early.
func tokenizeContentLimited(data []byte) ([]contentToken, bool) {
	// A token cannot be shorter than a byte, and the shortest useful one
	// is a digit and a space. Starting near the right size keeps the
	// slice from doubling its way there, which at these lengths is the
	// difference between one copy of the list and two.
	guess := len(data)/2 + 8
	if guess > 1<<16 {
		guess = 1 << 16
	}
	out := make([]contentToken, 0, guess)
	p := &parser{data: data}
	for {
		p.skipWS()
		start := p.pos
		v, err := p.next()
		if err == io.EOF {
			return out, false
		}
		if err != nil {
			p.pos = start + 1
			continue
		}
		out = append(out, contentToken{val: v, start: start, end: p.pos})
		if len(out) >= maxContentTokens {
			return out, true
		}
		// The data of a picture written into the instructions is not
		// instructions. Lexed as if it were, a bracket among its bytes
		// opened a string that swallowed everything after it — the rest
		// of the page, text and all (render_inline.go).
		if op, ok := v.(opKeyword); ok && op == "ID" {
			first := len(out) - 1
			for first > 0 {
				if _, isOp := out[first-1].val.(opKeyword); isOp {
					break
				}
				first--
			}
			p.pos = skipInlineData(data, p.pos, out[first:len(out)-1])
		}
	}
}

// textState is the subset of the PDF text state that affects a run's
// position and width.
type textState struct {
	fontName    Name
	fontSize    float64
	charSpacing float64
	wordSpacing float64
	horizScale  float64
	rise        float64
	leading     float64
	// renderMode is Tr. Mode 3 draws nothing, which is how a scanned
	// page carries its OCR layer.
	renderMode int
	// fillOp is the source text of the operations that last set the fill
	// colour, so a restyled run can put it back exactly — whatever colour
	// space it used. An sc or scn is kept with the colour space it was
	// given in: "1 scn" alone means one thing after "/CS1 cs" and is
	// malformed after "0 0 0 1 k", and a rewritten line restates its
	// colour where the space in force may be either.
	fillOp string
	// fillSpace is the operation that set the fill colour space: a cs,
	// or what g, rg and k set by themselves.
	fillSpace string
}

func (sc *runScanner) scan(target *editTarget, resources any, base matrix, depth int) {
	if depth > maxFormDepth {
		return
	}
	r := sc.r
	fonts := newFontDecoders(r, resources)
	fontInfoFor := func(name Name) *fontInfo {
		// Identify a font by its indirect reference where possible, so
		// the same font reached through different resource dictionaries
		// shares one record.
		entry := fonts.fonts[name]
		key := any(entry)
		if _, isRef := entry.(Ref); !isRef {
			key = fmt.Sprintf("%p/%s", target, name)
		}
		if fi, ok := sc.infos[key]; ok {
			return fi
		}
		dict, _ := r.resolve(entry).(Dict)
		fi := newFontInfo(r, name, dict, fonts.get(name))
		sc.infos[key] = fi
		return fi
	}

	ctm := base
	var ctmStack []matrix
	tm, tlm := identityMatrix, identityMatrix
	st := textState{horizScale: 1}
	var stStack []textState
	// The clip in force, and the path under construction that may
	// become one (clip.go).
	clip := sc.outer
	var clipStack []*clipBox
	var path pathBox
	clipPending := false
	if sc.paint == nil {
		sc.paint = &paintLog{}
	}

	tokens, cut := tokenizeContentLimited(target.content)
	if cut {
		sc.truncated = true
	}
	var operands []contentToken
	opStart := 0

	// The marked-content sequences open at this point of the stream: for
	// each, the span it opened or nil. Of nested spans the outermost is
	// the one read: its text stands for everything inside.
	var marked []*actualSpan
	var active *actualSpan
	spanFrom := 0
	closeSpan := func() {
		span := active
		active = nil
		span.apply()
		// What reads as nothing in a span whose text is read is spoken
		// for by that text.
		if !span.applied {
			for _, run := range span.runs {
				sc.unread += len(run.unreadAt)
				sc.unreadAt = append(sc.unreadAt, run.unreadBoxes()...)
				sc.unreadInWords += run.unreadInWords()
			}
		}
		// The page's runs are those that read as something.
		kept := sc.runs[:spanFrom]
		for _, run := range sc.runs[spanFrom:] {
			if run.Text != "" {
				kept = append(kept, run)
			}
		}
		sc.runs = kept
		if len(span.runs) > 0 {
			target.spans = append(target.spans, span)
		}
	}

	translateLine := func(tx, ty float64) {
		tlm = matrix{tlm[0], tlm[1], tlm[2], tlm[3],
			tx*tlm[0] + ty*tlm[2] + tlm[4], tx*tlm[1] + ty*tlm[3] + tlm[5]}
		tm = tlm
	}
	num := func(i int) float64 {
		if i < len(operands) {
			if f, ok := toFloat(operands[i].val); ok {
				return f
			}
		}
		return 0
	}

	// record builds a TextRun for a show-text operation and advances the
	// text matrix by the run's width.
	record := func(pieces []any, pieceSpans [][2]int, op string, end int) {
		fi := fontInfoFor(st.fontName)
		var text strings.Builder
		var advanceEm float64
		var encoded []byte
		var codeText []int
		var codeBytes []int
		var codeAt, codeW []float64
		placed := true
		// A show-text operation can carry gaps of its own. An operation
		// that draws "9.2.1" and then moves the pen before "Messaggio"
		// reads on the page as two words, and the extractor puts a space
		// between them. Where those gaps fall is recorded here so that
		// everything reading a run reads the same words the page shows;
		// without it a search for "Messaggio" finds nothing, because in
		// the run's own text it follows a digit.
		var spaceAt, tightAt []int
		var drawn []textPiece
		var pieceCodes [][2]int
		var unreadAt []int
		pendingGap := 0.0
		for pi, piece := range pieces {
			switch v := piece.(type) {
			case String:
				part, spans, cBytes := fi.decoder.decodeSpans(v)
				// Each code's place, as stringWidth below measures the
				// whole string (that sum is left as it is: it moves the
				// text matrix).
				if placed {
					off := 0
					pen := advanceEm
					okPlaced := true
					pieceAt := make([]float64, 0, len(spans))
					pieceW := make([]float64, 0, len(spans))
					for _, cb := range cBytes {
						if cb <= 0 || off+cb > len(v) {
							okPlaced = false
							break
						}
						cs := fi.codes(v[off : off+cb])
						if len(cs) == 0 {
							okPlaced = false
							break
						}
						w := 0.0
						if st.fontSize != 0 {
							for _, c := range cs {
								w += fi.codeWidth(c) + st.charSpacing*1000/st.fontSize
								if !fi.cid && c == 32 {
									w += st.wordSpacing * 1000 / st.fontSize
								}
							}
						}
						pieceAt = append(pieceAt, pen)
						pieceW = append(pieceW, w)
						pen += w
						off += cb
					}
					if okPlaced && len(pieceAt) == len(spans) {
						codeAt = append(codeAt, pieceAt...)
						codeW = append(codeW, pieceW...)
					} else {
						placed = false
					}
				}
				at := text.Len()
				if pendingGap > 0 && text.Len() > 0 && part != "" {
					gap := pendingGap / 1000 * st.fontSize * st.horizScale
					space := fi.decoder.spaceWidth(st.fontSize, st.horizScale)
					if needsSpace(text.String(), part, gap, space) {
						spaceAt = append(spaceAt, text.Len())
					} else if tightWordGap(text.String(), part, gap, space, st.fontSize*st.horizScale) {
						tightAt = append(tightAt, text.Len())
					}
				}
				pendingGap = 0
				text.WriteString(part)
				// Word spacing moves the pen after every single-byte code
				// 32, whatever glyph the font draws there. A subset font
				// numbered from 32 draws a letter at it — "M" in a
				// journal's "40 µM flavodoxin" — and the word space the
				// page shows after it is that move, in no kern a reader
				// of the array sees.
				if fi.decoder != nil && !fi.decoder.cid && st.wordSpacing > 0 {
					off := at
					for k := 0; k < len(v) && k < len(spans); k++ {
						off += spans[k]
						if v[k] != 32 || spans[k] == 0 || off >= text.Len() {
							continue
						}
						if r, _ := utf8.DecodeLastRuneInString(text.String()[:off]); unicode.IsSpace(r) {
							continue
						}
						gap := st.wordSpacing * st.horizScale
						space := fi.decoder.spaceWidth(st.fontSize, st.horizScale)
						rest := text.String()[off:]
						switch {
						case needsSpace(text.String()[:off], rest, gap, space):
							spaceAt = append(spaceAt, off)
						case tightWordGap(text.String()[:off], rest, gap, space, st.fontSize*st.horizScale):
							tightAt = append(tightAt, off)
						}
					}
				}
				if pi < len(pieceSpans) {
					drawn = append(drawn, textPiece{
						start: pieceSpans[pi][0], end: pieceSpans[pi][1],
						from: at, to: text.Len(),
					})
					pieceCodes = append(pieceCodes, [2]int{len(codeText), len(codeText) + len(spans)})
				}
				// Mode 3 draws nothing, and mode 7 only cuts.
				if st.renderMode != 3 && st.renderMode != 7 {
					for _, n := range spans {
						if n == 0 {
							for _, k := range fi.unreadCodes(v, spans) {
								unreadAt = append(unreadAt, len(codeText)+k)
							}
							break
						}
					}
				}
				codeText = append(codeText, spans...)
				codeBytes = append(codeBytes, cBytes...)
				consumed := 0
				for _, cb := range cBytes {
					consumed += cb
				}
				encoded = append(encoded, v[:consumed]...)
				fi.observe(v)
				advanceEm += fi.stringWidth(v, st.charSpacing, st.wordSpacing, st.fontSize)
			default:
				if f, ok := toFloat(piece); ok {
					advanceEm -= f
					pendingGap -= f
				}
			}
		}
		full := tm.mul(ctm)
		x, y := full.apply(0, 0)
		// Report positions in this package's top-left origin, matching
		// the coordinates the drawing API uses.
		box := sc.mediaBox
		if box != nil {
			x -= box[0]
			y = box[3] - y
		}
		// The effective size is the text-space scale applied to the font
		// size by the text and current transformation matrices.
		scale := math.Hypot(full[2], full[3])
		widthText := advanceEm / 1000 * st.fontSize * st.horizScale

		run := &TextRun{
			op:          op,
			pieces:      drawn,
			Text:        text.String(),
			X:           x,
			Y:           y,
			tm:          tm,
			lm:          tlm,
			FontSize:    st.fontSize * scale,
			FontName:    string(st.fontName),
			Width:       widthText * math.Hypot(full[0], full[1]),
			codes:       encoded,
			codeStep:    codeStepFor(fi),
			codeText:    codeText,
			codeBytes:   codeBytes,
			spaceAt:     spaceAt,
			tightAt:     tightAt,
			renderMode:  st.renderMode,
			baseFont:    fi.baseFont,
			target:      target,
			start:       opStart,
			end:         end,
			font:        fi,
			advance:     advanceEm,
			charSpacing: st.charSpacing,
			wordSpacing: st.wordSpacing,
			horizScale:  st.horizScale,
			fontSizeRaw: st.fontSize,
			fillOp:      st.fillOp,
			clip:        clip,
			upright:     full[0] > 0 && math.Abs(full[1]) <= 1e-6*math.Abs(full[0]),
			paint:       sc.paint,
			painted:     len(sc.paint.fills),
		}
		if placed {
			run.codeAt, run.codeW = codeAt, codeW
			run.emPts = st.fontSize * st.horizScale / 1000 * math.Hypot(full[0], full[1])
		}
		run.unreadAt = unreadAt
		run.pieceCodes = pieceCodes
		noteUnread := func() {
			sc.unread += len(run.unreadAt)
			sc.unreadAt = append(sc.unreadAt, run.unreadBoxes()...)
			sc.unreadInWords += run.unreadInWords()
		}
		switch {
		case active != nil:
			// A run in a span is kept until the span closes, whatever it
			// reads as: the span's text is put over all of them.
			run.span = active
			active.runs = append(active.runs, run)
			sc.runs = append(sc.runs, run)
		case run.Text != "":
			sc.runs = append(sc.runs, run)
			noteUnread()
		default:
			noteUnread()
		}
		tm = matrix{1, 0, 0, 1, widthText, 0}.mul(tm)
	}

	for _, tok := range tokens {
		op, isOp := tok.val.(opKeyword)
		if !isOp {
			if len(operands) == 0 {
				opStart = tok.start
			}
			if len(operands) < 32 {
				operands = append(operands, tok)
			}
			continue
		}
		if len(operands) == 0 {
			opStart = tok.start
		}
		switch string(op) {
		case "BMC":
			marked = append(marked, nil)
		case "BDC":
			var opened *actualSpan
			if active == nil && len(operands) >= 2 {
				if text, props, ok := actualTextOf(r, resources, operands[1].val); ok {
					opened = &actualSpan{text: text, props: props,
						propStart: operands[1].start, propEnd: operands[1].end}
					active, spanFrom = opened, len(sc.runs)
				}
			}
			marked = append(marked, opened)
		case "EMC":
			if n := len(marked); n > 0 {
				if marked[n-1] != nil && marked[n-1] == active {
					closeSpan()
				}
				marked = marked[:n-1]
			}
		case "q":
			if len(ctmStack) < 64 {
				ctmStack = append(ctmStack, ctm)
				stStack = append(stStack, st)
				clipStack = append(clipStack, clip)
			}
		case "Q":
			if n := len(ctmStack); n > 0 {
				ctm, st, clip = ctmStack[n-1], stStack[n-1], clipStack[n-1]
				ctmStack, stStack, clipStack = ctmStack[:n-1], stStack[:n-1], clipStack[:n-1]
			}
		case "m", "l":
			path.add(ctm, num(0), num(1))
		case "c":
			path.add(ctm, num(0), num(1))
			path.add(ctm, num(2), num(3))
			path.add(ctm, num(4), num(5))
		case "v", "y":
			path.add(ctm, num(0), num(1))
			path.add(ctm, num(2), num(3))
		case "re":
			x, y, w, h := num(0), num(1), num(2), num(3)
			path.add(ctm, x, y)
			path.add(ctm, x+w, y)
			path.add(ctm, x+w, y+h)
			path.add(ctm, x, y+h)
		case "W", "W*":
			clipPending = true
		case "n", "f", "F", "f*", "S", "s", "B", "B*", "b", "b*":
			// A path that is filled covers what was drawn under it.
			if c := string(op)[0]; c == 'f' || c == 'F' || c == 'B' || c == 'b' {
				sc.paint.fill(path.onPage(sc.mediaBox), clip)
			}
			// The operator that ends a path makes the clip asked for
			// while it was built.
			if clipPending {
				clip = path.clipWithin(clip, sc.mediaBox)
			}
			path, clipPending = pathBox{}, false
		case "sh":
			// A shading fills what the clip leaves of the page.
			sc.paint.fill(clip, nil)
		case "EI":
			// An inline image covers the unit square it is drawn in.
			var unit pathBox
			for _, c := range [][2]float64{{0, 0}, {1, 0}, {1, 1}, {0, 1}} {
				unit.add(ctm, c[0], c[1])
			}
			sc.paint.fill(unit.onPage(sc.mediaBox), clip)
		case "cm":
			if len(operands) >= 6 {
				var m matrix
				for i := 0; i < 6; i++ {
					m[i] = num(i)
				}
				ctm = m.mul(ctm)
			}
		case "Do":
			if len(operands) >= 1 {
				if n, ok := operands[0].val.(Name); ok {
					// A picture covers the unit square it is drawn in.
					if sc.isImage(n, resources) {
						var unit pathBox
						for _, c := range [][2]float64{{0, 0}, {1, 0}, {1, 1}, {0, 1}} {
							unit.add(ctm, c[0], c[1])
						}
						sc.paint.fill(unit.onPage(sc.mediaBox), clip)
					}
					was := sc.outer
					sc.outer = clip
					sc.scanForm(n, resources, ctm, depth)
					sc.outer = was
				}
			}
		case "BT":
			tm, tlm = identityMatrix, identityMatrix
		case "Tm":
			if len(operands) >= 6 {
				for i := 0; i < 6; i++ {
					tlm[i] = num(i)
				}
				tm = tlm
			}
		case "Td":
			translateLine(num(0), num(1))
		case "TD":
			st.leading = -num(1)
			translateLine(num(0), num(1))
		case "TL":
			st.leading = num(0)
		case "T*":
			translateLine(0, -st.leading)
		case "cs":
			// A colour space set alone paints in its initial colour.
			if len(operands) > 0 {
				st.fillSpace = string(target.content[operands[0].start:tok.end])
				st.fillOp = st.fillSpace
			}
		case "g", "rg", "k", "sc", "scn":
			// Keep the operation's own source text; restoring it verbatim
			// works for any colour space, given with its space.
			if len(operands) > 0 {
				set := string(target.content[operands[0].start:tok.end])
				switch string(op) {
				case "g":
					st.fillSpace = "/DeviceGray cs"
				case "rg":
					st.fillSpace = "/DeviceRGB cs"
				case "k":
					st.fillSpace = "/DeviceCMYK cs"
				default:
					if st.fillSpace != "" {
						set = st.fillSpace + " " + set
					}
				}
				st.fillOp = set
				// A tiling pattern chosen to paint with says what its
				// cell says (scanPattern).
				if n, ok := operands[len(operands)-1].val.(Name); ok && string(op) == "scn" {
					sc.scanPattern(n, resources, base, depth)
				}
			}
		case "SCN":
			if len(operands) > 0 {
				if n, ok := operands[len(operands)-1].val.(Name); ok {
					sc.scanPattern(n, resources, base, depth)
				}
			}
		case "Tc":
			st.charSpacing = num(0)
		case "Tw":
			st.wordSpacing = num(0)
		case "Tz":
			st.horizScale = num(0) / 100
		case "Ts":
			st.rise = num(0)
		case "Tr":
			st.renderMode = int(num(0))
		case "Tf":
			if len(operands) >= 2 {
				if n, ok := operands[0].val.(Name); ok {
					st.fontName = n
				}
				st.fontSize = num(1)
			}
		case "Tj":
			if len(operands) >= 1 {
				if s, ok := operands[0].val.(String); ok {
					record([]any{s}, operandSpans(operands[0]), "Tj", tok.end)
				}
			}
		case "'":
			translateLine(0, -st.leading)
			if len(operands) >= 1 {
				if s, ok := operands[0].val.(String); ok {
					record([]any{s}, operandSpans(operands[0]), "'", tok.end)
				}
			}
		case "\"":
			if len(operands) >= 3 {
				st.wordSpacing = num(0)
				st.charSpacing = num(1)
				translateLine(0, -st.leading)
				if s, ok := operands[2].val.(String); ok {
					record([]any{s}, operandSpans(operands[2]), "\"", tok.end)
				}
			}
		case "TJ":
			if len(operands) >= 1 {
				if arr, ok := operands[0].val.(Array); ok {
					record([]any(arr), arrayElementSpans(target.content, operands[0]),
						"TJ", tok.end)
				}
			}
		}
		operands = operands[:0]
	}
	// A span the stream never closes ends with the stream.
	if active != nil {
		closeSpan()
	}
}

// operandSpans is the span list for an operator that shows one string.
func operandSpans(tok contentToken) [][2]int {
	return [][2]int{{tok.start, tok.end}}
}

// arrayElementSpans returns where each element of a shown array sits in
// the content stream, so a replacement can rewrite one of them and leave
// the kerns around it alone.
//
// The lexer hands back an array as a single value, its own span and no
// more, so the body is lexed again to find the elements inside it.
func arrayElementSpans(data []byte, tok contentToken) [][2]int {
	if tok.start < 0 || tok.end > len(data) || tok.end-tok.start < 2 {
		return nil
	}
	body := tok.start + 1 // past the opening bracket
	inner := data[body : tok.end-1]
	toks := tokenizeContent(inner)
	out := make([][2]int, 0, len(toks))
	for _, t := range toks {
		out = append(out, [2]int{body + t.start, body + t.end})
	}
	return out
}

// isImage reports whether a name the page draws with Do is a picture.
func (sc *runScanner) isImage(name Name, resources any) bool {
	res, ok := sc.r.resolve(resources).(Dict)
	if !ok {
		return false
	}
	xobjects, ok := sc.r.resolve(res["XObject"]).(Dict)
	if !ok {
		return false
	}
	stm, ok := sc.r.resolve(xobjects[name]).(*rawStream)
	return ok && sc.r.resolve(stm.dict["Subtype"]) == Name("Image")
}

// scanForm descends into a form XObject, making its copied content stream
// editable as well.
func (sc *runScanner) scanForm(name Name, resources any, ctm matrix, depth int) {
	r := sc.r
	res, ok := r.resolve(resources).(Dict)
	if !ok {
		return
	}
	xobjects, ok := r.resolve(res["XObject"]).(Dict)
	if !ok {
		return
	}
	entry := xobjects[name]
	if ref, isRef := entry.(Ref); isRef {
		if sc.seen[ref] {
			return
		}
		sc.seen[ref] = true
		defer delete(sc.seen, ref)
	}
	stm, ok := r.resolve(entry).(*rawStream)
	if !ok || r.resolve(stm.dict["Subtype"]) != Name("Form") {
		return
	}
	content, err := r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return
	}
	// Claim a writable stream for this form so edits reach the output.
	// A scanner that only reads descends anyway: the form's text is on
	// the page whether or not anything intends to rewrite it. One that
	// edits cannot, since a form it may not claim is a form whose runs it
	// has no way to write back.
	writable := sc.adoptForm(entry)
	if writable == nil && !sc.readOnly {
		return
	}
	inner := ctm
	if mArr, ok := r.resolve(stm.dict["Matrix"]).(Array); ok && len(mArr) == 6 {
		var m matrix
		valid := true
		for i, e := range mArr {
			f, ok := toFloat(r.resolve(e))
			if !ok {
				valid = false
				break
			}
			m[i] = f
		}
		if valid {
			inner = m.mul(ctm)
		}
	}
	formRes := stm.dict["Resources"]
	if formRes == nil {
		formRes = resources
	}
	target := &editTarget{content: content, resources: formRes, stream: writable}
	sc.targets = append(sc.targets, target)
	sc.scan(target, formRes, inner, depth+1)
}

// scanPattern descends into a tiling pattern chosen as the colour to
// paint with, the way scanForm descends into a form.
//
// A tiling pattern is a small content stream of its own, painted over
// and over to fill an area — a background of "COPY", a box filled with
// a name. Whatever its cell writes is on the page for anyone to read,
// as often as the cell repeats, and in the file once. A scanner that
// stopped at the page's own instructions never saw it: extraction did
// not show it, and a redaction that had removed the name everywhere
// else left it in the pattern.
//
// The cell is read once per page, placed where its matrix puts the
// first tile. The matrix maps the pattern into the space of the
// content stream that uses it — not into whatever the transform was
// when the colour was chosen — so base, the matrix that stream started
// with, is what it is combined with.
func (sc *runScanner) scanPattern(name Name, resources any, base matrix, depth int) {
	r := sc.r
	res, ok := r.resolve(resources).(Dict)
	if !ok {
		return
	}
	patterns, ok := r.resolve(res["Pattern"]).(Dict)
	if !ok {
		return
	}
	entry := patterns[name]
	stm, ok := r.resolve(entry).(*rawStream)
	if !ok {
		return
	}
	if pt, _ := toInt(r.resolve(stm.dict["PatternType"])); pt != 1 {
		return // a shading pattern has no content of its own
	}
	if sc.patterns[stm] {
		return
	}
	if ref, isRef := entry.(Ref); isRef {
		if sc.seen[ref] {
			return
		}
		sc.seen[ref] = true
		defer delete(sc.seen, ref)
	}
	content, err := r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return
	}
	writable := sc.adoptForm(entry)
	if writable == nil && !sc.readOnly {
		return
	}
	if sc.patterns == nil {
		sc.patterns = make(map[*rawStream]bool)
	}
	sc.patterns[stm] = true
	inner := base
	if mArr, ok := r.resolve(stm.dict["Matrix"]).(Array); ok && len(mArr) == 6 {
		var m matrix
		valid := true
		for i, e := range mArr {
			f, ok := toFloat(r.resolve(e))
			if !ok {
				valid = false
				break
			}
			m[i] = f
		}
		if valid {
			inner = m.mul(base)
		}
	}
	patRes := stm.dict["Resources"]
	if patRes == nil {
		patRes = resources
	}
	target := &editTarget{content: content, resources: patRes, stream: writable, tiled: true}
	sc.targets = append(sc.targets, target)
	// A cell is painted wherever its pattern fills: no one clip of the
	// page is its own.
	was := sc.outer
	sc.outer = nil
	sc.scan(target, patRes, inner, depth+1)
	sc.outer = was
}

// copiedStream returns a document's copy of a source stream, creating it
// if the resource graph has not been copied yet. It is the adoptForm
// implementation used when importing into a new document.
func (im *importer) copiedStream(entry any) *rawStream {
	cp, err := im.copy(entry, 0)
	if err != nil {
		return nil
	}
	if rr, ok := cp.(rawRef); ok {
		stm, _ := im.d.raw[rr].(*rawStream)
		return stm
	}
	stm, _ := cp.(*rawStream)
	return stm
}

// --- replacement ---

// ReplaceText replaces every occurrence of old with new across the page,
// rewriting the original content stream in place. It returns the number of
// occurrences replaced.
//
// Matching happens within a single show-text operation: text that a
// generator split across separate operations is matched per run. Use Runs
// to inspect exactly how the page is laid out.
//
// The replacement is encoded with the run's own font, so it renders
// identically to the surrounding text. If that font has no glyph for one
// of the replacement's characters, ReplaceText reports an error and
// changes nothing.
func (e *EditablePage) ReplaceText(old, new string) (int, error) {
	if old == "" {
		return 0, fmt.Errorf("gopdf: ReplaceText called with empty search text")
	}
	return e.ReplaceFunc(func(run *TextRun) (string, bool) {
		if !strings.Contains(run.Text, old) {
			return "", false
		}
		return strings.ReplaceAll(run.Text, old, new), true
	})
}

// ReplaceFunc rewrites runs for which fn returns true, replacing the run's
// text with the returned string. It returns the number of runs rewritten;
// on error nothing is changed.
func (e *EditablePage) ReplaceFunc(fn func(*TextRun) (string, bool)) (int, error) {
	return replaceRuns(e.runs, fn, e.fit)
}

// replaceRuns rewrites the runs fn selects. Every replacement is encoded
// before any is applied, so a font that cannot represent one of them
// leaves the document untouched.
func replaceRuns(runs []*TextRun, fn func(*TextRun) (string, bool), fit FitMode) (int, error) {
	type pending struct {
		run  *TextRun
		text string
	}
	var todo []pending
	for _, run := range runs {
		if run.replaced {
			continue
		}
		if text, ok := fn(run); ok {
			todo = append(todo, pending{run, text})
		}
	}
	encoded := make([][]byte, len(todo))
	for i, p := range todo {
		codes, err := p.run.font.encodeText(p.text)
		if err != nil {
			return 0, err
		}
		encoded[i] = codes
	}
	for i, p := range todo {
		p.run.applySplice(encoded[i], fit)
		p.run.Text = p.text
		p.run.replaced = true
	}
	return len(todo), nil
}

// SetText rewrites a single run's text. It reports an error, and changes
// nothing, if the run's font cannot represent the new text.
func (run *TextRun) SetText(s string, mode FitMode) error {
	codes, err := run.font.encodeText(s)
	if err != nil {
		return err
	}
	run.applySplice(codes, mode)
	run.Text = s
	run.replaced = true
	return nil
}

// applySplice records the content-stream edit that draws codes in place of
// the run's original operation.
func (run *TextRun) applySplice(codes []byte, mode FitMode) {
	newEm := run.font.stringWidth(codes, run.charSpacing, run.wordSpacing, run.fontSizeRaw)

	var b strings.Builder
	switch mode {
	case FitScale:
		// Scale horizontally so the replacement occupies the original
		// width exactly, then restore the previous scaling.
		scale := 100 * run.horizScale
		if newEm != 0 {
			scale = run.advance / newEm * 100 * run.horizScale
		}
		fmt.Fprintf(&b, "%s Tz <%X> Tj %s Tz", fl(scale), codes, fl(100*run.horizScale))
	case FitNone:
		fmt.Fprintf(&b, "<%X> Tj", codes)
	default: // FitAdvance
		// A trailing TJ adjustment absorbs the width difference, so the
		// next operation starts exactly where it did before.
		delta := newEm - run.advance
		if math.Abs(delta) < 0.001 {
			fmt.Fprintf(&b, "<%X> Tj", codes)
		} else {
			fmt.Fprintf(&b, "[<%X> %s] TJ", codes, fl(delta))
		}
	}
	setup, restore := run.styleOps()
	run.target.splices = append(run.target.splices, splice{
		start: run.start, end: run.end,
		repl: []byte(setup + b.String() + restore),
	})
}

// flush materializes every recorded edit into the page's content and into
// the copied form XObject streams. It is idempotent.
func (e *EditablePage) flush() error {
	for _, t := range e.targets {
		if len(t.splices) > 0 {
			content, err := applySplices(t.content, t.settledSplices())
			if err != nil {
				return err
			}
			t.content = content
			t.splices = nil
			// The spans stood where the content was; it is another now.
			t.spans = nil
			if t.stream != nil {
				// Rewrite the copied XObject with the edited content.
				data, err := flateCompress(content)
				if err != nil {
					return err
				}
				t.stream.data = data
				t.stream.dict["Filter"] = Name("FlateDecode")
				delete(t.stream.dict, "DecodeParms")
			}
		}
	}
	// The page's own stream becomes the page content, ahead of anything
	// drawn on top through the Page API.
	e.Page.prelude = e.targets[0].content
	e.flushed = true
	return nil
}

// applySplices rewrites data with the given non-overlapping replacements.
func applySplices(data []byte, splices []splice) ([]byte, error) {
	sorted := append([]splice(nil), splices...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].start < sorted[j].start })
	for i := 1; i < len(sorted); i++ {
		if sorted[i].start < sorted[i-1].end {
			return nil, fmt.Errorf("gopdf: overlapping text edits at byte %d", sorted[i].start)
		}
	}
	out := make([]byte, 0, len(data)+64*len(sorted))
	prev := 0
	for _, s := range sorted {
		if s.start < prev || s.end > len(data) {
			return nil, fmt.Errorf("gopdf: text edit out of range")
		}
		out = append(out, data[prev:s.start]...)
		// A splice can land immediately after an operator whose trailing
		// whitespace it consumed, and then "Tc" and "1" run together as
		// the single token "Tc1". Readers tolerate it; a strict parser
		// rejects the page, which is worse than it sounds — it stops the
		// caller re-opening its own output to check it.
		out = appendSeparated(out, s.repl)
		// And the mirror at the far end. Comparing what is now the last
		// byte written covers an empty replacement too, where the bytes
		// either side of the removed span come to meet each other.
		if tail := data[s.end:]; len(tail) > 0 && len(out) > 0 &&
			isRegular(out[len(out)-1]) && isRegular(tail[0]) {
			out = append(out, ' ')
		}
		prev = s.end
	}
	return append(out, data[prev:]...), nil
}

// appendSeparated appends add to out, putting a space between them when
// the two would otherwise fuse into one token.
//
// Two regular characters meeting is the whole of the problem: whitespace
// and delimiters already end a token, so only a regular character
// following a regular character changes what the stream says.
func appendSeparated(out, add []byte) []byte {
	if len(out) > 0 && len(add) > 0 &&
		isRegular(out[len(out)-1]) && isRegular(add[0]) {
		out = append(out, ' ')
	}
	return append(out, add...)
}

// codeStepFor returns how many bytes one character code occupies.
func codeStepFor(fi *fontInfo) int {
	if fi != nil && fi.cid {
		return 2
	}
	return 1
}
