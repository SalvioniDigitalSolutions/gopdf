package gopdf

import (
	"fmt"
	"image"
	"image/color"
	"math"
)

// Drawing a page's artwork.
//
// Some of what a page holds has no other form. Text can be extracted, a
// photograph can be pulled out and re-anchored, but a logo drawn as two
// hundred Bézier curves, a rule, a checkbox, a watermark across the
// diagonal — those are instructions, and the only way to carry them
// anywhere else is to draw them.
//
// So this draws them, and deliberately little else. With text and
// photographs turned off what remains is the vector layer: a picture of
// everything on the page that cannot travel any other way, which can sit
// behind live text rather than replacing it.

// RenderOpts says what to draw and how large.
type RenderOpts struct {
	// DPI is the resolution. Zero means 150, which is where a rule stops
	// looking soft.
	DPI float64
	// IncludeText draws glyphs, using the outlines the document's own
	// fonts carry (TrueType, OpenType/CFF, embedded Type 1, and Type 3
	// glyph procedures). Unembedded fonts require SubstituteFont; any
	// glyph without outlines is left undrawn and counted in
	// RenderReport.Missing.
	//
	// Text that clips is followed whether or not this is set, because
	// what a text clip removes is part of the artwork.
	IncludeText bool
	// IncludeRasterImages draws photographs and scans. Off by default:
	// they can be pulled out and placed separately, and leaving them out
	// keeps the layer small.
	IncludeRasterImages bool
	// IncludeVector draws paths — fills, strokes and shadings. This is
	// the point; with everything off the result is blank.
	IncludeVector bool
	// IncludeAnnotations draws the appearance streams of the page's
	// annotations: a filled form field, a signature block, a stamp, a
	// highlight, a sticky note. Much of what a reader sees is not in the
	// content stream at all, so a render of a form without this is a
	// render of an empty form.
	IncludeAnnotations bool
	// MinTextSize draws only glyphs whose effective size is at least this
	// many points — the /Tf operand after the text matrix and the current
	// transformation have scaled it, which is the size
	// PageTextFragments reports for the same glyph. Zero draws them all.
	//
	// A page's watermark is set many times larger than its body, so a
	// threshold between the two draws the watermark and nothing else,
	// from the document's own matrices and so in exactly the place the
	// document puts it. The body glyphs are never drawn at all rather
	// than drawn and painted over, which is the difference between a
	// backdrop that can be handed on and one that has the text in it.
	//
	// A glyph below the threshold neither paints nor clips, and is
	// counted neither drawn nor missing: it was not attempted. It still
	// advances the pen, so the glyphs that do draw land where they
	// would have.
	MinTextSize float64
	// Transparent leaves untouched pixels clear instead of white.
	Transparent bool
	// ApplyHalftones screens fills and strokes through any active PDF /HT
	// halftone (Types 1, 5, 6, 10, 16) and PDF 2.0 /HTO halftone origin
	// (ISO 32000-1 §10.5). Off by default for continuous-tone RGB output.
	ApplyHalftones bool
	// ApplyOutputIntent uses any page-level (PDF 2.0) or catalog-level
	// /OutputIntents /DestOutputProfile ICC profile as the working colour space
	// for uncalibrated DeviceRGB/DeviceCMYK/DeviceGray when no explicit
	// DefaultRGB/DefaultCMYK/DefaultGray resource is declared (§14.11.5).
	ApplyOutputIntent bool
	// OCConfig selects a named alternate optional-content configuration from
	// /OCProperties /Configs (§8.11.4.3); empty uses the default /D config.
	OCConfig string
	// OCEvent applies /AS usage application dictionaries for "View", "Print",
	// or "Export" (§8.11.4.4); empty uses static configuration states only.
	OCEvent string
	// SubstituteFont supplies a font program for a font the document
	// names but does not embed. It is asked for TrueType or OpenType
	// bytes and may return nil, in which case that font's glyphs are
	// left undrawn.
	//
	// A substitute provides shapes only: every advance still comes from
	// the widths in the document, so the text lands where the document
	// says. SystemFonts returns one built on the machine's own fonts.
	SubstituteFont func(FontRequest) []byte
}

func (o RenderOpts) dpi() float64 {
	if o.DPI <= 0 {
		return 150
	}
	return o.DPI
}

// RenderPage draws a page and returns the picture.
//
// A page is measured in points and the result in pixels, so the size
// follows from the DPI: an A4 page at 150 comes out 1240 by 1754.
//
// What is drawn is chosen by the options, and nothing is drawn that they
// do not ask for. A malformed content stream is reported for that page
// rather than panicking.
func (r *Reader) RenderPage(page int, opts RenderOpts) (image.Image, error) {
	img, _, err := r.RenderPageDetail(page, opts)
	return img, err
}

// RenderReport says what a render managed.
//
// Glyphs is how many were drawn and Missing how many were asked for and
// could not be (for example, a font whose program is not embedded and
// has no substitute). A page that reports missing glyphs is a page with
// holes in it, and the count is the only way to tell that apart from a
// page that simply had little text.
//
// ImagesMissing is how many images the page asked to be drawn and could
// not be, because their data could not be decoded. Each one is a hole
// the size of the picture; on a scanned page it is usually the whole
// page, which is otherwise indistinguishable from a blank sheet.
type RenderReport struct {
	Glyphs        int
	Missing       int
	ImagesMissing int
}

// RenderPageDetail draws a page and says what it managed, which matters
// when text is switched on: a font this package cannot read leaves holes,
// and silence about them would be the wrong answer.
func (r *Reader) RenderPageDetail(page int, opts RenderOpts) (img image.Image, rep RenderReport, err error) {
	if page < 0 || page >= len(r.pages) {
		return nil, rep, fmt.Errorf("gopdf: page %d out of range (document has %d pages)",
			page, r.NumPages())
	}
	defer func() {
		if e := recover(); e != nil {
			img, err = nil, fmt.Errorf("gopdf: page %d could not be drawn: %v", page+1, e)
		}
	}()

	pi := r.pages[page]
	pb, err := r.PageBoxes(page)
	if err != nil {
		return nil, rep, err
	}
	vis := pb.EffectiveCropBox()
	userUnit := pb.UserUnit
	if userUnit <= 0 {
		userUnit = 1
	}
	// Physical dimensions in points after applying /CropBox and /UserUnit.
	visSize := PageSize{W: vis.Width() * userUnit, H: vis.Height() * userUnit}
	if pi.rotate == 90 || pi.rotate == 270 {
		visSize.W, visSize.H = visSize.H, visSize.W
	}
	dpiScale := opts.dpi() / 72
	scale := dpiScale * userUnit
	w := int(math.Ceil(visSize.W * dpiScale))
	h := int(math.Ceil(visSize.H * dpiScale))
	if w <= 0 || h <= 0 {
		return nil, rep, fmt.Errorf("gopdf: page %d has no area", page+1)
	}
	const maxSide = 20000
	if w > maxSide || h > maxSide {
		return nil, rep, fmt.Errorf("gopdf: page %d would be %dx%d pixels at %g DPI",
			page+1, w, h, opts.dpi())
	}

	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if !opts.Transparent {
		fillWhite(dst)
	}
	if !opts.IncludeVector && !opts.IncludeRasterImages && !opts.IncludeText &&
		!opts.IncludeAnnotations {
		return dst, rep, nil
	}

	content, err := r.pageContent(pi.dict)
	if err != nil {
		return nil, rep, fmt.Errorf("gopdf: page %d: %w", page+1, err)
	}

	// PDF space has its origin at the bottom left of the visible box and
	// runs upwards; the picture runs downwards from the top left.
	base := matrix{scale, 0, 0, -scale, -vis.LLX * scale, vis.URY * scale}
	if pi.rotate != 0 {
		base = base.mul(rotationMatrix(pi.rotate, visSize, dpiScale))
	}

	subRuns := maxSubRuns
	nestedRuns := maxNestedSubRuns
	patCells, imgMissing := 0, 0
	rn := &renderer{r: r, dst: dst, w: w, h: h, opts: opts, baseCTM: base,
		pageRotate: pi.rotate, dpiScale: dpiScale,
		hidden:          hiddenLayersFor(r, opts.OCConfig, opts.OCEvent),
		subRunBudget:    &subRuns,
		nestedRunBudget: &nestedRuns,
		patternCells:    &patCells,
		imagesMissing:   &imgMissing,
		gsLoaded:        make(map[any]any),
		htThresholds:    make(map[*rawStream][]byte),
		iccCache:        make(map[Ref]*iccColorProfile),
		csCache:         make(map[Ref]*colorSpace),
		ocHiddenMemo:    make(map[int]bool),
		ocVEMemo:        make(map[int]bool),
	}
	rn.loadOutputIntentSpaces(pi.dict)
	if kind, ok := rn.transparencyGroup(pi.dict); ok {
		// ISO 32000-1 §11.4.7: Page-level transparency group establishes the
		// page's blending colour space and backdrop compositing.
		kind.isolated = true
		rn.drawGroup(content, pi.resources, base, newRenderState(), 0, kind, nil)
	} else {
		rn.run(content, pi.resources, base, newRenderState(), 0)
	}
	if opts.IncludeAnnotations {
		rn.drawAnnotations(pi.dict, base, 0)
	}
	rep = RenderReport{Glyphs: rn.text.drawn, Missing: rn.text.missing, ImagesMissing: imgMissing}
	return dst, rep, nil
}

// rotationMatrix turns the page as its /Rotate asks.
func rotationMatrix(deg int, size PageSize, scale float64) matrix {
	deg = ((deg % 360) + 360) % 360
	w, h := size.W*scale, size.H*scale
	switch deg {
	case 90:
		return matrix{0, 1, -1, 0, w, 0}
	case 180:
		return matrix{-1, 0, 0, -1, w, h}
	case 270:
		return matrix{0, -1, 1, 0, 0, h}
	}
	return identityMatrix
}

func fillWhite(m *image.NRGBA) {
	for i := 0; i < len(m.Pix); i += 4 {
		m.Pix[i], m.Pix[i+1], m.Pix[i+2], m.Pix[i+3] = 0xFF, 0xFF, 0xFF, 0xFF
	}
}

// renderState is the part of the graphics state that drawing depends on.
type renderState struct {
	ctm         matrix
	fill        [3]float64
	stroke      [3]float64
	fillAlpha   float64
	strokeAlpha float64
	line        strokeStyle
	clip        *clipMask
	fillSpace   *colorSpace
	strokeSpace *colorSpace
	// baseClip is the clip without any soft mask, so a later /SMask
	// replaces the mask rather than compounding with the last one.
	baseClip *clipMask
	softMask *clipMask
	// fillPattern / strokePattern name the tiling or shading pattern used when
	// the corresponding colour space is /Pattern; fillPatternRGB / strokePatternRGB
	// carry the colour supplied to scn/SCN for uncoloured (/PaintType 2) patterns.
	fillPattern      Name
	strokePattern    Name
	fillPatternRGB   [3]float64
	strokePatternRGB [3]float64
	// mode is how a paint combines with what is under it.
	mode blendMode
	// Colour reproduction & overprint state (ISO 32000-1 §8.6.7, §10.3-10.5).
	intent          Name
	strokeOverprint bool
	fillOverprint   bool
	overprintMode   int
	fillCMYK        [4]float64
	fillIsCMYK      bool
	strokeCMYK      [4]float64
	strokeIsCMYK    bool
	transfer        [4]pdfFunction
	hasTransfer     bool
	bgFunc          pdfFunction
	ucrFunc         pdfFunction
	halftone        *Halftone
	halftoneOrigin  [2]float64
	hasHalftoneOrig bool
	blackPtComp     Name
	flatness        float64
	smoothness      float64
	strokeAdjust    bool
	alphaIsShape    bool
	textKnockout    bool
}

func newRenderState() renderState {
	return renderState{
		fillAlpha:    1,
		strokeAlpha:  1,
		line:         strokeStyle{width: 1, miterLimit: 10},
		intent:       "RelativeColorimetric",
		flatness:     1,
		textKnockout: true, // ISO 32000-1 Table 58 default
	}
}

// applyTransferRGB runs the active transfer function(s) over an RGB triple.
func (gs *renderState) applyTransferRGB(rgb [3]float64) [3]float64 {
	if !gs.hasTransfer {
		return rgb
	}
	out := rgb
	for i := 0; i < 3; i++ {
		if fn := gs.transfer[i]; fn != nil {
			out[i] = clamp01(evalScalarFunction(fn, rgb[i]))
		}
	}
	return out
}

// applyTransferCMYK converts CMYK to RGB with optional per-channel transfer
// functions and BG/UCR state applied.
func (gs *renderState) applyTransferCMYK(c, m, y, k float64) [3]float64 {
	c, m, y, k = clamp01(c), clamp01(m), clamp01(y), clamp01(k)
	if gs.hasTransfer {
		vals := [4]float64{c, m, y, k}
		for i := 0; i < 4; i++ {
			if fn := gs.transfer[i]; fn != nil {
				vals[i] = clamp01(evalScalarFunction(fn, vals[i]))
			}
		}
		return cmykRGB(vals[0], vals[1], vals[2], vals[3])
	}
	return cmykRGB(c, m, y, k)
}

// clipMask is the coverage every later paint is multiplied by. A nil mask
// means nothing is clipped, which costs nothing to carry.
//
// A mask holds its coverage over a box of the page only, and outside the
// box the coverage is nothing: a clip is mostly a block of text, a
// picture's frame or a cell of a table, and a page of them held one copy
// of the whole page each, filled pixel by pixel. A mask that is whole all
// over its box (one) holds no coverage at all.
type clipMask struct {
	w, h int             // the page, in pixels
	box  image.Rectangle // where the coverage may be more than nothing, inside the page
	a    []float32       // the coverage over box, row by row; nil when one or rect
	one  bool            // the coverage is whole all over box
	rect *rectCover      // a rectangle's coverage times the clip it narrowed
}

// rectCover is the coverage of a rectangle with its sides along the pixel
// grid, held as what it is: the same along every row and every column. A
// clip to the page whose sides fall inside its last pixels — 1,257.75
// pixels of a page 1,258 wide — is such a rectangle, and a page set clips
// it hundreds of times, each one a page of coverage filled pixel by pixel.
type rectCover struct {
	cols  [subSamples + 1][]float64 // the coverage of each column of box after k of a row's sub-scanlines, k from 0
	rows  []uint8                   // how many sub-scanlines of each row of box the rectangle spans
	under *clipMask                 // the clip it narrowed; nil for none
	depth int                       // rectangles behind it, itself among them
}

// maxRectDepth bounds the rectangles one mask reads through before its
// coverage is worked out pixel by pixel and held.
const maxRectDepth = 6

// fullMask is a mask of the whole page with coverage a, row by row.
func fullMask(w, h int, a []float32) *clipMask {
	return &clipMask{w: w, h: h, box: image.Rect(0, 0, w, h), a: a}
}

func (c *clipMask) at(x, y int) float64 {
	if c == nil {
		return 1
	}
	return float64(c.raw(x, y))
}

// raw is the coverage at a pixel as the mask holds it.
func (c *clipMask) raw(x, y int) float32 {
	if x < c.box.Min.X || y < c.box.Min.Y || x >= c.box.Max.X || y >= c.box.Max.Y {
		return 0
	}
	if c.one {
		return 1
	}
	if r := c.rect; r != nil {
		k := r.rows[y-c.box.Min.Y]
		if k == 0 {
			return 0
		}
		v := r.cols[k][x-c.box.Min.X]
		if v <= 0 {
			return 0
		}
		if v > 1 {
			v = 1
		}
		return float32(v * r.under.at(x, y))
	}
	return c.a[(y-c.box.Min.Y)*c.box.Dx()+x-c.box.Min.X]
}

// rectMask is intersectClip for a rectangle (minX, minY, maxX, maxY, from
// axisRect): the same coverage fillPath gives it, sub-scanline by
// sub-scanline the same span added to a row by addSpan, worked out for one
// row and held by column, and for each row how many of its sub-scanlines
// the rectangle spans.
func (rn *renderer) rectMask(old *clipMask, r [4]float64, box image.Rectangle) *clipMask {
	rc := &rectCover{under: old, depth: 1, rows: make([]uint8, box.Dy())}
	if old != nil && old.rect != nil {
		rc.depth = old.rect.depth + 1
	}
	row := make([]float64, rn.w)
	weight := 1.0 / subSamples
	rc.cols[0] = make([]float64, box.Dx())
	for k := 1; k <= subSamples; k++ {
		addSpan(row, rn.w, r[0], r[2], weight)
		rc.cols[k] = append([]float64(nil), row[box.Min.X:box.Max.X]...)
	}
	for y := box.Min.Y; y < box.Max.Y; y++ {
		n := uint8(0)
		for s := 0; s < subSamples; s++ {
			// The sides are the rectangle's only edges a sub-scanline
			// crosses: each spans [minY, maxY).
			if sy := subScanline(y, s); r[1] <= sy && sy < r[3] {
				n++
			}
		}
		rc.rows[y-box.Min.Y] = n
	}
	m := &clipMask{w: rn.w, h: rn.h, box: box, rect: rc}
	if rc.depth > maxRectDepth {
		a := make([]float32, box.Dx()*box.Dy())
		i := 0
		for y := box.Min.Y; y < box.Max.Y; y++ {
			for x := box.Min.X; x < box.Max.X; x++ {
				a[i] = m.raw(x, y)
				i++
			}
		}
		m = &clipMask{w: rn.w, h: rn.h, box: box, a: a}
	}
	return m
}

// renderer walks a content stream and paints what it says.
type renderer struct {
	r    *Reader
	dst  *image.NRGBA
	w, h int
	opts RenderOpts
	// baseCTM is the transform the page began with, which is the space a
	// pattern is placed in however deep it is used.
	baseCTM         matrix
	pageRotate      int
	dpiScale        float64
	maskDepth       int
	patternDepth    int
	activePatterns  map[*rawStream]bool
	activeForms     map[*rawStream]bool
	activeType3     map[*rawStream]bool
	patternBudget   *int
	subRunBudget    *int
	nestedRunBudget *int
	// patternCells counts the cells of nested tiling patterns (a pattern
	// used inside another pattern's cell) drawn on the page so far,
	// shared with every sub-renderer like subRunBudget.
	patternCells *int
	// gsLoaded remembers the functions and halftones graphics-state
	// dictionaries have loaded, by the object they came from, so a content
	// stream that sets the same state a thousand times decodes its
	// transfer function or threshold array once and not a thousand times.
	gsLoaded map[any]any
	// htThresholds shares a threshold array between the halftones that
	// name the same stream.
	htThresholds map[*rawStream][]byte
	// iccCache and csCache memoize parsed ICC profiles and colour spaces by
	// indirect object Ref across a page render (including patterns and groups).
	iccCache map[Ref]*iccColorProfile
	csCache  map[Ref]*colorSpace
	// ocHiddenMemo and ocVEMemo memoize OCMD and /VE evaluation results by
	// indirect object number for the current page render.
	ocHiddenMemo map[int]bool
	ocVEMemo     map[int]bool
	// groupDepth bounds how deep a transparency group may nest before
	// its own surface stops being worth allocating.
	groupDepth int
	// knockoutBase is what a knockout group started with. Every paint
	// inside it composites against this rather than against the paints
	// before it.
	knockoutBase *image.NRGBA
	// textKnockoutActive marks a temporary knockout backdrop frozen at BT
	// for translucent/blended text objects with /TK true (§11.7.4.4).
	textKnockoutActive bool
	// groupShape tracks accumulated per-pixel group alpha for non-isolated
	// transparency groups so initial backdrop colour can be removed per
	// ISO 32000-1 §11.4.4.
	groupShape []float32
	// blendSpace holds the active transparency group blending colour space /CS
	// ("", "DeviceRGB", "DeviceCMYK", "DeviceGray") per ISO 32000-1 §11.4.3.
	blendSpace Name
	// oiGray / oiRGB / oiCMYK hold the active OutputIntent ICC profile (when
	// RenderOpts.ApplyOutputIntent is set) as fallback calibrated device spaces.
	oiGray, oiRGB, oiCMYK *colorSpace
	// hidden holds the optional-content groups the document switches
	// off, by object number.
	hidden map[int]bool
	// text carries the font cache and the pending text clip across a
	// content stream.
	text textRenderer
	// inType3 marks execution inside a Type 3 glyph procedure, where d0/d1
	// govern colour inheritance and vector/image operators represent text.
	inType3     bool
	ignoreColor bool
	// imagesMissing counts the images that could not be decoded and so
	// were not drawn, shared with every sub-renderer like patternCells.
	imagesMissing *int
}

// newCanvas makes a surface for a mask group: black where a luminosity
// mask has drawn nothing, clear where an alpha mask has.
func newCanvas(w, h int, opaqueBlack bool) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	if opaqueBlack {
		for i := 3; i < len(m.Pix); i += 4 {
			m.Pix[i] = 0xFF
		}
	}
	return m
}

const (
	maxRenderDepth   = 12
	maxSubRuns       = 32768
	maxNestedSubRuns = 4096
	// maxPatternCells bounds the cells of nested tiling patterns drawn on
	// one page. A pattern whose cell fills with another pattern multiplies
	// the cells of the two, so without a total a handful of patterns
	// nested a few deep asks for more cells than there are atoms. Cells of
	// a pattern used directly on the page are bounded by its fill's work
	// budget instead, which grows with the area filled.
	maxPatternCells = 1 << 18
)

// consumeSubRun bounds total Form XObject and Type 3 glyph stream invocations
// per page (and strictly bounds depth >= 2 recursive DAG fan-out).
func (rn *renderer) consumeSubRun(depth int) bool {
	if depth <= 0 {
		return true
	}
	if rn.subRunBudget == nil {
		b := maxSubRuns
		rn.subRunBudget = &b
	}
	if rn.nestedRunBudget == nil {
		b := maxNestedSubRuns
		rn.nestedRunBudget = &b
	}
	if *rn.subRunBudget <= 0 {
		return false
	}
	*rn.subRunBudget--
	if depth >= 2 {
		if *rn.nestedRunBudget <= 0 {
			return false
		}
		*rn.nestedRunBudget--
	}
	return true
}

// run interprets one content stream.
func (rn *renderer) run(content []byte, resources any, base matrix, gs renderState, depth int) {
	if depth > maxRenderDepth {
		return
	}
	prevKO := rn.knockoutBase
	prevTKO := rn.textKnockoutActive
	defer func() {
		rn.knockoutBase = prevKO
		rn.textKnockoutActive = prevTKO
	}()
	gs.ctm = base
	res, _ := rn.r.resolve(resources).(Dict)

	var stack []renderState
	var path rasterPath
	var start point
	pendingClip := 0 // 0 none, 1 nonzero, 2 even-odd
	ts := newGlyphState()
	var tsStack []glyphState
	// mcDepth counts marked-content nesting; hideFrom is the depth a
	// hidden layer began at, and everything until its EMC is skipped.
	mcDepth, hideFrom := 0, 0

	tokens := tokenizeContent(content)
	var operands []contentToken
	num := func(i int) float64 {
		if i >= len(operands) {
			return 0
		}
		v, _ := toFloat(operands[i].val)
		return v
	}
	nums := func() []float64 {
		out := make([]float64, len(operands))
		for i := range operands {
			out[i] = num(i)
		}
		return out
	}
	dev := func(x, y float64) point {
		px, py := gs.ctm.apply(x, y)
		return point{px, py}
	}

	// skipTo is where lexing resumes after an inline image: its data is
	// not instructions, though the lexer made tokens of it.
	skipTo := 0
	for _, tok := range tokens {
		if tok.start < skipTo {
			continue
		}
		op, isOp := tok.val.(opKeyword)
		if !isOp {
			if len(operands) < 64 {
				operands = append(operands, tok)
			}
			continue
		}
		if op == "ID" {
			// A picture written into the instructions themselves: what
			// stands between BI and here describes it, and its data
			// runs from here to EI (render_inline.go).
			dict := inlineImageDict(rn.r, operands, res)
			from := tok.end
			if from < len(content) && isWS(content[from]) {
				from++
			}
			to, after := inlineImageData(rn.r, content, from, dict)
			skipTo = after
			if hideFrom == 0 && rn.opts.IncludeRasterImages && to > from {
				rn.drawImage(&rawStream{dict: dict, data: content[from:to]}, nil, gs, res)
			}
			operands = operands[:0]
			continue
		}
		// A layer switched off is not drawn, but its state still has to
		// be followed: what it leaves behind applies to what comes after.
		if hideFrom != 0 {
			switch string(op) {
			case "BDC", "BMC":
				mcDepth++
				operands = operands[:0]
				continue
			case "EMC":
				if hideFrom == mcDepth {
					hideFrom = 0
				}
				if mcDepth > 0 {
					mcDepth--
				}
				operands = operands[:0]
				continue
			case "f", "F", "f*", "S", "s", "B", "B*", "b", "b*", "sh", "Do",
				"Tj", "TJ", "'", "\"", "EI":
				// The painting operators are the ones to drop. A path
				// operator that also ends a path still has to end it.
				switch string(op) {
				case "f", "F", "f*", "S", "s", "B", "B*", "b", "b*":
					rn.endPath(&path, &gs, &pendingClip)
				}
				operands = operands[:0]
				continue
			}
		}
		switch string(op) {
		case "q":
			if len(stack) < 64 {
				stack = append(stack, gs)
				tsStack = append(tsStack, ts)
			}
		case "Q":
			if n := len(stack); n > 0 {
				gs = stack[n-1]
				stack = stack[:n-1]
				ts = tsStack[n-1]
				tsStack = tsStack[:n-1]
			}
		case "cm":
			if len(operands) >= 6 {
				var m matrix
				for i := 0; i < 6; i++ {
					m[i] = num(i)
				}
				gs.ctm = m.mul(gs.ctm)
			}

		// Path construction.
		case "m":
			start = dev(num(0), num(1))
			path.moveTo(start)
		case "l":
			path.lineTo(dev(num(0), num(1)))
		case "c":
			path.curveTo(dev(num(0), num(1)), dev(num(2), num(3)), dev(num(4), num(5)))
		case "v":
			if cur, ok := path.current(); ok {
				path.curveTo(cur, dev(num(0), num(1)), dev(num(2), num(3)))
			}
		case "y":
			to := dev(num(2), num(3))
			path.curveTo(dev(num(0), num(1)), to, to)
		case "h":
			path.close()
		case "re":
			x, y, rw, rh := num(0), num(1), num(2), num(3)
			path.moveTo(dev(x, y))
			path.lineTo(dev(x+rw, y))
			path.lineTo(dev(x+rw, y+rh))
			path.lineTo(dev(x, y+rh))
			path.close()

		// Painting.
		case "n":
			rn.endPath(&path, &gs, &pendingClip)
		case "f", "F", "f*":
			rn.fillArt(&path, &gs, string(op) == "f*", res)
			rn.endPath(&path, &gs, &pendingClip)
		case "S":
			rn.strokeArt(&path, &gs, res)
			rn.endPath(&path, &gs, &pendingClip)
		case "s":
			path.close()
			rn.strokeArt(&path, &gs, res)
			rn.endPath(&path, &gs, &pendingClip)
		case "B", "B*":
			rn.fillArt(&path, &gs, string(op) == "B*", res)
			rn.strokeArt(&path, &gs, res)
			rn.endPath(&path, &gs, &pendingClip)
		case "b", "b*":
			path.close()
			rn.fillArt(&path, &gs, string(op) == "b*", res)
			rn.strokeArt(&path, &gs, res)
			rn.endPath(&path, &gs, &pendingClip)
		case "W":
			pendingClip = 1
		case "W*":
			pendingClip = 2

		// Line style.
		case "w":
			gs.line.width = num(0)
		case "J":
			gs.line.cap = int(num(0))
		case "j":
			gs.line.join = int(num(0))
		case "M":
			gs.line.miterLimit = num(0)
		case "d":
			if len(operands) >= 2 {
				if arr, ok := operands[0].val.(Array); ok {
					gs.line.dash = nil
					for _, e := range arr {
						if f, ok := toFloat(e); ok {
							gs.line.dash = append(gs.line.dash, f)
						}
					}
					gs.line.dashPhase = num(1)
				}
			}
		case "gs":
			if len(operands) >= 1 {
				if n, ok := operands[0].val.(Name); ok {
					rn.applyExtGState(&gs, res, n)
				}
			}

		// Type 3 glyph metrics (ISO 32000-1 §9.6.5).
		case "d0":
			if rn.inType3 {
				rn.ignoreColor = false
			}
		case "d1":
			if rn.inType3 {
				rn.ignoreColor = true
			}

		// Colour.
		case "i":
			if len(operands) >= 1 {
				if v := num(0); v >= 0 && v <= 100 {
					gs.flatness = v
				}
			}
		case "ri":
			if len(operands) >= 1 {
				if n, ok := operands[0].val.(Name); ok {
					gs.intent = n
				}
			}
		case "g":
			if !rn.ignoreColor {
				gs.fillPattern, gs.fillIsCMYK = "", false
				if def := rn.defaultSpace(res, "DefaultGray"); def != nil {
					gs.fillSpace = def
					gs.fill = gs.applyTransferRGB(def.toRGBWithOptions([]float64{num(0)}, gs.fill, gs.intent, gs.blackPtComp))
				} else {
					gs.fillSpace = nil
					gs.fill = gs.applyTransferRGB(grayRGB(num(0)))
				}
			}
		case "G":
			if !rn.ignoreColor {
				gs.strokePattern, gs.strokeIsCMYK = "", false
				if def := rn.defaultSpace(res, "DefaultGray"); def != nil {
					gs.strokeSpace = def
					gs.stroke = gs.applyTransferRGB(def.toRGBWithOptions([]float64{num(0)}, gs.stroke, gs.intent, gs.blackPtComp))
				} else {
					gs.strokeSpace = nil
					gs.stroke = gs.applyTransferRGB(grayRGB(num(0)))
				}
			}
		case "rg":
			if !rn.ignoreColor {
				gs.fillPattern, gs.fillIsCMYK = "", false
				if def := rn.defaultSpace(res, "DefaultRGB"); def != nil {
					gs.fillSpace = def
					gs.fill = gs.applyTransferRGB(def.toRGBWithOptions([]float64{num(0), num(1), num(2)}, gs.fill, gs.intent, gs.blackPtComp))
				} else {
					gs.fillSpace = nil
					gs.fill = gs.applyTransferRGB([3]float64{clamp01(num(0)), clamp01(num(1)), clamp01(num(2))})
				}
			}
		case "RG":
			if !rn.ignoreColor {
				gs.strokePattern, gs.strokeIsCMYK = "", false
				if def := rn.defaultSpace(res, "DefaultRGB"); def != nil {
					gs.strokeSpace = def
					gs.stroke = gs.applyTransferRGB(def.toRGBWithOptions([]float64{num(0), num(1), num(2)}, gs.stroke, gs.intent, gs.blackPtComp))
				} else {
					gs.strokeSpace = nil
					gs.stroke = gs.applyTransferRGB([3]float64{clamp01(num(0)), clamp01(num(1)), clamp01(num(2))})
				}
			}
		case "k":
			if !rn.ignoreColor {
				gs.fillPattern = ""
				if def := rn.defaultSpace(res, "DefaultCMYK"); def != nil {
					gs.fillSpace, gs.fillIsCMYK = def, false
					gs.fill = gs.applyTransferRGB(def.toRGBWithOptions([]float64{num(0), num(1), num(2), num(3)}, gs.fill, gs.intent, gs.blackPtComp))
				} else {
					gs.fillSpace, gs.fillIsCMYK = nil, true
					gs.fillCMYK = [4]float64{clamp01(num(0)), clamp01(num(1)), clamp01(num(2)), clamp01(num(3))}
					gs.fill = gs.applyTransferCMYK(gs.fillCMYK[0], gs.fillCMYK[1], gs.fillCMYK[2], gs.fillCMYK[3])
				}
			}
		case "K":
			if !rn.ignoreColor {
				gs.strokePattern = ""
				if def := rn.defaultSpace(res, "DefaultCMYK"); def != nil {
					gs.strokeSpace, gs.strokeIsCMYK = def, false
					gs.stroke = gs.applyTransferRGB(def.toRGBWithOptions([]float64{num(0), num(1), num(2), num(3)}, gs.stroke, gs.intent, gs.blackPtComp))
				} else {
					gs.strokeSpace, gs.strokeIsCMYK = nil, true
					gs.strokeCMYK = [4]float64{clamp01(num(0)), clamp01(num(1)), clamp01(num(2)), clamp01(num(3))}
					gs.stroke = gs.applyTransferCMYK(gs.strokeCMYK[0], gs.strokeCMYK[1], gs.strokeCMYK[2], gs.strokeCMYK[3])
				}
			}
		case "cs":
			if !rn.ignoreColor {
				gs.fillSpace, gs.fillPattern, gs.fillIsCMYK = rn.lookupSpace(res, operands), "", false
				gs.fill = gs.applyTransferRGB(gs.fillSpace.initial())
			}
		case "CS":
			if !rn.ignoreColor {
				gs.strokeSpace, gs.strokePattern, gs.strokeIsCMYK = rn.lookupSpace(res, operands), "", false
				gs.stroke = gs.applyTransferRGB(gs.strokeSpace.initial())
			}
		case "sc", "scn":
			if !rn.ignoreColor {
				gs.fillPattern = ""
				if len(operands) > 0 {
					if n, ok := operands[len(operands)-1].val.(Name); ok {
						gs.fillPattern = n
						if len(operands) > 1 {
							var vals []float64
							for _, o := range operands[:len(operands)-1] {
								if f, ok := toFloat(o.val); ok {
									vals = append(vals, f)
								}
							}
							var base *colorSpace
							if gs.fillSpace != nil {
								base = gs.fillSpace.base
							}
							gs.fillPatternRGB = gs.applyTransferRGB(base.toRGBWithOptions(vals, gs.fill, gs.intent, gs.blackPtComp))
						}
					}
				}
				if gs.fillPattern == "" {
					vals := nums()
					if gs.fillSpace != nil && gs.fillSpace.family == "DeviceCMYK" && len(vals) >= 4 {
						gs.fillIsCMYK = true
						gs.fillCMYK = [4]float64{clamp01(vals[0]), clamp01(vals[1]), clamp01(vals[2]), clamp01(vals[3])}
						gs.fill = gs.applyTransferCMYK(gs.fillCMYK[0], gs.fillCMYK[1], gs.fillCMYK[2], gs.fillCMYK[3])
					} else {
						gs.fillIsCMYK = false
						gs.fill = gs.applyTransferRGB(gs.fillSpace.toRGBWithOptions(vals, gs.fill, gs.intent, gs.blackPtComp))
					}
				}
			}
		case "SC", "SCN":
			if !rn.ignoreColor {
				gs.strokePattern = ""
				if len(operands) > 0 {
					if n, ok := operands[len(operands)-1].val.(Name); ok {
						gs.strokePattern = n
						if len(operands) > 1 {
							var vals []float64
							for _, o := range operands[:len(operands)-1] {
								if f, ok := toFloat(o.val); ok {
									vals = append(vals, f)
								}
							}
							var base *colorSpace
							if gs.strokeSpace != nil {
								base = gs.strokeSpace.base
							}
							gs.strokePatternRGB = gs.applyTransferRGB(base.toRGBWithOptions(vals, gs.stroke, gs.intent, gs.blackPtComp))
						}
					}
				}
				if gs.strokePattern == "" {
					vals := nums()
					if gs.strokeSpace != nil && gs.strokeSpace.family == "DeviceCMYK" && len(vals) >= 4 {
						gs.strokeIsCMYK = true
						gs.strokeCMYK = [4]float64{clamp01(vals[0]), clamp01(vals[1]), clamp01(vals[2]), clamp01(vals[3])}
						gs.stroke = gs.applyTransferCMYK(gs.strokeCMYK[0], gs.strokeCMYK[1], gs.strokeCMYK[2], gs.strokeCMYK[3])
					} else {
						gs.strokeIsCMYK = false
						gs.stroke = gs.applyTransferRGB(gs.strokeSpace.toRGBWithOptions(vals, gs.stroke, gs.intent, gs.blackPtComp))
					}
				}
			}

		// Shading, forms and images.
		case "sh":
			if !rn.ignoreColor && len(operands) >= 1 && rn.opts.IncludeVector {
				if n, ok := operands[0].val.(Name); ok {
					rn.shade(res, n, &gs)
				}
			}
		case "Do":
			if len(operands) >= 1 {
				if n, ok := operands[0].val.(Name); ok {
					rn.doXObject(res, n, gs, depth)
				}
			}

		// Compatibility sections (ISO 32000-1 §7.8.2): unknown operators
		// between BX and EX are already silently ignored by the interpreter.
		case "BX", "EX":
		// --- marked content ---
		case "BDC", "BMC":
			mcDepth++
			if hideFrom == 0 && len(operands) >= 2 &&
				operands[0].val == Name("OC") && rn.ocHidden(res, operands[1].val) {
				hideFrom = mcDepth
			}
		case "EMC":
			if hideFrom == mcDepth {
				hideFrom = 0
			}
			if mcDepth > 0 {
				mcDepth--
			}

		// --- text ---
		case "BT":
			if rn.textKnockoutActive {
				rn.knockoutBase = nil
				rn.textKnockoutActive = false
			}
			ts.tm, ts.tlm = identity(), identity()
		case "ET":
			rn.endTextObject(&gs)
		case "Tf":
			if len(operands) >= 2 {
				if n, ok := operands[0].val.(Name); ok {
					rn.setFont(res, n, num(1), &ts)
				}
			}
		case "Td":
			ts.tlm = matrix{1, 0, 0, 1, num(0), num(1)}.mul(ts.tlm)
			ts.tm = ts.tlm
		case "TD":
			ts.leading = -num(1)
			ts.tlm = matrix{1, 0, 0, 1, num(0), num(1)}.mul(ts.tlm)
			ts.tm = ts.tlm
		case "Tm":
			if len(operands) >= 6 {
				ts.tlm = matrix{num(0), num(1), num(2), num(3), num(4), num(5)}
				ts.tm = ts.tlm
			}
		case "T*":
			ts.nextLine()
		case "TL":
			ts.leading = num(0)
		case "Tc":
			ts.charSp = num(0)
		case "Tw":
			ts.wordSp = num(0)
		case "Tz":
			ts.hScale = num(0) / 100
		case "Ts":
			ts.rise = num(0)
		case "Tr":
			ts.mode = int(num(0))
		case "Tj":
			if len(operands) >= 1 {
				if str, ok := operands[0].val.(String); ok {
					rn.showText([]byte(str), &gs, &ts, res, depth)
				}
			}
		case "'":
			ts.nextLine()
			if len(operands) >= 1 {
				if str, ok := operands[0].val.(String); ok {
					rn.showText([]byte(str), &gs, &ts, res, depth)
				}
			}
		case "\"":
			if len(operands) >= 3 {
				ts.wordSp, ts.charSp = num(0), num(1)
				ts.nextLine()
				if str, ok := operands[2].val.(String); ok {
					rn.showText([]byte(str), &gs, &ts, res, depth)
				}
			}
		case "TJ":
			if len(operands) >= 1 {
				if arr, ok := operands[0].val.(Array); ok {
					rn.showAdjusted(arr, &gs, &ts, res, depth)
				}
			}
		}
		_ = start
		operands = operands[:0]
	}
}

// endPath clears the current path and applies any clip it established.
func (rn *renderer) endPath(path *rasterPath, gs *renderState, pending *int) {
	if *pending != 0 && !path.empty() {
		gs.baseClip = rn.intersectClip(gs.baseClip, path, *pending == 2)
		gs.clip = combineMasks(gs.baseClip, gs.softMask)
	}
	*pending = 0
	*path = rasterPath{}
}

// intersectClip narrows a clip by a path.
//
// Only the pixels the path can cover and the clip lets through can be
// anything but nothing, and only those are held. A rectangle that covers
// every one of those pixels wholly — every sub-scanline of every row
// inside it, every pixel edge to edge — leaves the clip as it was: the
// usual clip to the page, to a frame larger than what it frames.
func (rn *renderer) intersectClip(old *clipMask, path *rasterPath, evenOdd bool) *clipMask {
	page := image.Rect(0, 0, rn.w, rn.h)
	within := page
	if old != nil {
		within = old.box
	}
	r, isRect := path.axisRect()
	if isRect && rectCoversWholly(r, within) {
		if old != nil {
			return old
		}
		return &clipMask{w: rn.w, h: rn.h, box: page, one: true}
	}
	box := fillBox(path, rn.w, rn.h).Intersect(within)
	if isRect && !box.Empty() {
		return rn.rectMask(old, r, box)
	}
	next := &clipMask{w: rn.w, h: rn.h, box: box, a: make([]float32, box.Dx()*box.Dy())}
	if box.Empty() {
		return next
	}
	rn.chargePattern(box.Dx() * box.Dy())
	fillPathIn(path, rn.w, rn.h, box, evenOdd, func(y, x0, x1 int, cov []float64) {
		if y < box.Min.Y || y >= box.Max.Y {
			return
		}
		row := (y-box.Min.Y)*box.Dx() - box.Min.X
		for x := max(x0, box.Min.X); x < min(x1, box.Max.X); x++ {
			c := cov[x]
			if c <= 0 {
				continue
			}
			if c > 1 {
				c = 1
			}
			next.a[row+x] = float32(c * old.at(x, y))
		}
	})
	return next
}

// fill paints the current path.
// fillArt and strokeArt are the path operators' way in, and are the one
// place the artwork switch is read. A glyph goes to fill directly,
// because it is drawn on the strength of IncludeText instead.
func (rn *renderer) fillArt(path *rasterPath, gs *renderState, evenOdd bool, res Dict) {
	if rn.opts.IncludeVector {
		rn.fill(path, gs, evenOdd, res)
	}
}

func (rn *renderer) strokeArt(path *rasterPath, gs *renderState, res Dict) {
	if rn.opts.IncludeVector {
		rn.stroke(path, gs, res)
	}
}

// fill paints a path. Whether the caller was allowed to draw is the
// caller's business: a glyph is filled because text was asked for, and a
// rectangle because artwork was.
func (rn *renderer) fill(path *rasterPath, gs *renderState, evenOdd bool, res Dict) {
	if path.empty() || gs.fillSpace.isNone() {
		return
	}
	if gs.fillPattern != "" {
		patNone := gs.fillSpace != nil && gs.fillSpace.family == "Pattern" && gs.fillSpace.base.isNone()
		if rn.fillWithPattern(path, gs, evenOdd, res, gs.fillPattern, gs.fillPatternRGB, patNone) {
			return
		}
		// Too fine to tile, or a kind not drawn: a mid grey says
		// something is there without claiming to be it.
		rn.paintState(path, evenOdd, [3]float64{0.6, 0.6, 0.6}, gs.fillAlpha, gs, gs.mode)
		return
	}
	if gs.fillOverprint && gs.overprintMode == 1 && gs.fillIsCMYK &&
		(gs.fillCMYK[0] == 0 || gs.fillCMYK[1] == 0 || gs.fillCMYK[2] == 0 || gs.fillCMYK[3] == 0) {
		rn.paintOverprintCMYK(path, evenOdd, gs.fillCMYK, gs, gs.fillAlpha)
		return
	}
	if gs.fillOverprint && gs.mode == blendNormal && gs.fillSpace != nil &&
		(gs.fillSpace.family == "Separation" || gs.fillSpace.family == "DeviceN") {
		rn.paintState(path, evenOdd, gs.fill, gs.fillAlpha, gs, blendMultiply)
		return
	}
	if rn.opts.ApplyHalftones && gs.halftone != nil {
		rn.paintHalftone(path, evenOdd, gs.fill, gs.fillAlpha, gs)
		return
	}
	rn.paintState(path, evenOdd, gs.fill, gs.fillAlpha, gs, gs.mode)
}

// stroke paints the current path's outline.
func (rn *renderer) stroke(path *rasterPath, gs *renderState, res Dict) {
	if len(path.subs) == 0 || gs.strokeSpace.isNone() {
		return
	}
	st := gs.line
	// A width is given in user space and drawn in device space.
	scale := matrixScale(gs.ctm)
	if !isFinite(gs.line.width) || !isFinite(scale) {
		return
	}
	st.width = gs.line.width * scale
	if !isFinite(st.width) {
		return
	}
	// A dash pattern's work is sized to the part of the path the picture
	// can show.
	st.canvasDiag = math.Hypot(float64(rn.w), float64(rn.h))
	maxW := math.Max(float64(rn.w+rn.h)*4+1024, 1e6)
	if st.width > maxW {
		st.width = maxW
	}
	if gs.strokeAdjust && st.width > 0 && st.width < 1.0 {
		st.width = 1.0
	}
	if len(st.dash) > 0 {
		scaled := make([]float64, len(st.dash))
		for i, d := range st.dash {
			scaled[i] = d * scale
		}
		st.dash = scaled
		st.dashPhase = gs.line.dashPhase * scale
	}
	outline := strokeOutline(path, st)
	if gs.strokePattern != "" {
		patGS := *gs
		patGS.fillAlpha = gs.strokeAlpha
		patNone := gs.strokeSpace != nil && gs.strokeSpace.family == "Pattern" && gs.strokeSpace.base.isNone()
		if rn.fillWithPattern(outline, &patGS, false, res, gs.strokePattern, gs.strokePatternRGB, patNone) {
			return
		}
		rn.paintState(outline, false, [3]float64{0.6, 0.6, 0.6}, gs.strokeAlpha, gs, gs.mode)
		return
	}
	if gs.strokeOverprint && gs.overprintMode == 1 && gs.strokeIsCMYK &&
		(gs.strokeCMYK[0] == 0 || gs.strokeCMYK[1] == 0 || gs.strokeCMYK[2] == 0 || gs.strokeCMYK[3] == 0) {
		rn.paintOverprintCMYK(outline, false, gs.strokeCMYK, gs, gs.strokeAlpha)
		return
	}
	if gs.strokeOverprint && gs.mode == blendNormal && gs.strokeSpace != nil &&
		(gs.strokeSpace.family == "Separation" || gs.strokeSpace.family == "DeviceN") {
		rn.paintState(outline, false, gs.stroke, gs.strokeAlpha, gs, blendMultiply)
		return
	}
	if rn.opts.ApplyHalftones && gs.halftone != nil {
		rn.paintHalftone(outline, false, gs.stroke, gs.strokeAlpha, gs)
		return
	}
	rn.paintState(outline, false, gs.stroke, gs.strokeAlpha, gs, gs.mode)
}

// rgbToCMYKWithState converts a device RGB triple to CMYK applying any active
// black-generation (/BG, /BG2) and undercolor-removal (/UCR, /UCR2) functions
// per ISO 32000-1 §10.3.5.
func (gs *renderState) rgbToCMYKWithState(r, g, b float64) (c, m, y, k float64) {
	c0, m0, y0 := 1.0-clamp01(r), 1.0-clamp01(g), 1.0-clamp01(b)
	k0 := math.Min(c0, math.Min(m0, y0))
	if gs.bgFunc == nil && gs.ucrFunc == nil {
		return c0, m0, y0, 0
	}
	ucr := 0.0
	if gs.ucrFunc != nil {
		ucr = evalScalarFunction(gs.ucrFunc, k0)
	}
	bg := 0.0
	if gs.bgFunc != nil {
		bg = clamp01(evalScalarFunction(gs.bgFunc, k0))
	}
	return clamp01(c0 - ucr), clamp01(m0 - ucr), clamp01(y0 - ucr), bg
}

// paintOverprintCMYK implements ISO 32000-1 §8.6.7.2 non-zero overprint mode
// (OPM = 1): zero-valued CMYK source channels preserve the corresponding
// backdrop channels rather than knocking them out.
func (rn *renderer) paintOverprintCMYK(path *rasterPath, evenOdd bool, cmyk [4]float64,
	gs *renderState, alpha float64) {
	if alpha <= 0 && (rn.knockoutBase == nil || gs.alphaIsShape) {
		return
	}
	clip, mode := gs.clip, gs.mode
	limit := rn.paintLimit(clip)
	if !rn.chargePaint(path, limit) {
		return
	}
	fillPathIn(path, rn.w, rn.h, limit, evenOdd, func(y, x0, x1 int, cov []float64) {
		for x := x0; x < x1; x++ {
			c := cov[x]
			if c <= 0 {
				continue
			}
			if c > 1 {
				c = 1
			}
			f, q := rn.shapeOpacity(c, alpha, clip, gs.softMask, gs.alphaIsShape, x, y)
			if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
				continue
			}
			i := rn.dst.PixOffset(x, y)
			p := rn.dst.Pix
			c0, m, yy, k := gs.rgbToCMYKWithState(
				float64(p[i])/255.0, float64(p[i+1])/255.0, float64(p[i+2])/255.0)
			if cmyk[0] > 0 {
				c0 = cmyk[0]
			}
			if cmyk[1] > 0 {
				m = cmyk[1]
			}
			if cmyk[2] > 0 {
				yy = cmyk[2]
			}
			if cmyk[3] > 0 {
				k = cmyk[3]
			}
			rgb := gs.applyTransferCMYK(c0, m, yy, k)
			rn.blended(x, y,
				uint8(clamp01(rgb[0])*255+0.5),
				uint8(clamp01(rgb[1])*255+0.5),
				uint8(clamp01(rgb[2])*255+0.5), f, q, mode)
		}
	})
}

// matrixScale is how much a transform magnifies, as one number.
func matrixScale(m matrix) float64 {
	det := math.Abs(m[0]*m[3] - m[1]*m[2])
	return math.Sqrt(det)
}

// paintLimit is the part of the page a clip lets paint reach: outside its
// box a clip's coverage is nothing, so nothing there is worth scanning.
func (rn *renderer) paintLimit(clip *clipMask) image.Rectangle {
	page := image.Rect(0, 0, rn.w, rn.h)
	if clip == nil {
		return page
	}
	return clip.box.Intersect(page)
}

// Tiling patterns multiply work: every cell runs the cell's content again,
// and a cell may itself fill with another pattern. Each top-level pattern
// fill gets a budget proportional to the area it covers, and everything
// drawn inside its cells — nested patterns included — spends from it in
// pixels actually scanned. An ordinary pattern costs roughly its area
// once per nesting level; only cells that overlap one another many times
// over, or patterns nested inside such cells, run out.
const (
	patternWorkPerPixel = 32
	patternWorkFloor    = 4 << 20
)

// chargePattern spends cost units of the current pattern fill's budget,
// and reports whether the work may go ahead. Outside a pattern cell
// nothing is charged.
func (rn *renderer) chargePattern(cost int) bool {
	if rn.patternDepth == 0 || rn.patternBudget == nil {
		return true
	}
	if cost < 1 {
		cost = 1
	}
	if *rn.patternBudget < cost {
		*rn.patternBudget = 0
		return false
	}
	*rn.patternBudget -= cost
	return true
}

// chargePaint charges the pixels a path's fill will scan inside limit.
func (rn *renderer) chargePaint(path *rasterPath, limit image.Rectangle) bool {
	if rn.patternDepth == 0 || rn.patternBudget == nil {
		return true
	}
	box := fillBox(path, rn.w, rn.h).Intersect(limit)
	if box.Empty() {
		return true
	}
	return rn.chargePattern(box.Dx() * box.Dy())
}

// paint composites a path's coverage in one colour without a renderState.
func (rn *renderer) paint(path *rasterPath, evenOdd bool, rgb [3]float64,
	alpha float64, clip *clipMask, mode blendMode) {
	rn.paintMask(path, evenOdd, rgb, alpha, clip, nil, false, mode)
}

// paintState composites a path's coverage using the clip, soft mask, and /AIS
// settings of gs.
func (rn *renderer) paintState(path *rasterPath, evenOdd bool, rgb [3]float64,
	alpha float64, gs *renderState, mode blendMode) {
	rn.paintMask(path, evenOdd, rgb, alpha, gs.clip, gs.softMask, gs.alphaIsShape, mode)
}

func (rn *renderer) paintMask(path *rasterPath, evenOdd bool, rgb [3]float64,
	alpha float64, clip, softMask *clipMask, ais bool, mode blendMode) {
	if alpha <= 0 && (rn.knockoutBase == nil || ais) {
		return
	}
	limit := rn.paintLimit(clip)
	if !rn.chargePaint(path, limit) {
		return
	}
	cr := uint8(clamp01(rgb[0])*255 + 0.5)
	cg := uint8(clamp01(rgb[1])*255 + 0.5)
	cb := uint8(clamp01(rgb[2])*255 + 0.5)
	fillPathIn(path, rn.w, rn.h, limit, evenOdd, func(y, x0, x1 int, cov []float64) {
		for x := x0; x < x1; x++ {
			c := cov[x]
			if c <= 0 {
				continue
			}
			if c > 1 {
				c = 1
			}
			f, q := rn.shapeOpacity(c, alpha, clip, softMask, ais, x, y)
			if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
				continue
			}
			rn.blended(x, y, cr, cg, cb, f, q, mode)
		}
	})
}

// shapeOpacity splits element coverage cov, constant/source alpha, clip mask,
// and soft mask into ISO 32000-1 §11.6.4.4 shape f and opacity q.
func (rn *renderer) shapeOpacity(cov, alpha float64, clip, softMask *clipMask, ais bool, x, y int) (f, q float64) {
	c := clip.at(x, y)
	if c <= 0 {
		return 0, 0
	}
	if rn.knockoutBase == nil {
		return cov * c, alpha
	}
	if ais {
		return cov * c * alpha, 1
	}
	if softMask == nil {
		return cov * c, alpha
	}
	sm := softMask.at(x, y)
	if sm <= 0 {
		return 0, 0
	}
	geom := c / sm
	if geom > 1 {
		geom = 1
	}
	return cov * geom, alpha * sm
}

// defaultSpace looks up ISO 32000-1 §8.6.5.6 DefaultGray / DefaultRGB /
// DefaultCMYK substitute colour spaces in the current /Resources /ColorSpace
// dict, falling back to an active OutputIntent ICC space when requested.
func (rn *renderer) defaultSpace(res Dict, defaultName Name) *colorSpace {
	if res != nil {
		if spaces, ok := rn.r.resolve(res["ColorSpace"]).(Dict); ok {
			if raw, ok := spaces[defaultName]; ok && raw != nil {
				if cs := rn.readSpace(raw, 0); cs != nil && cs.isCalibrated() {
					return cs
				}
			}
		}
	}
	if rn.opts.ApplyOutputIntent {
		switch defaultName {
		case "DefaultGray":
			return rn.oiGray
		case "DefaultRGB":
			return rn.oiRGB
		case "DefaultCMYK":
			return rn.oiCMYK
		}
	}
	return nil
}

// loadOutputIntentSpaces populates rn.oiGray/oiRGB/oiCMYK from page-level
// (PDF 2.0) or catalog-level /OutputIntents /DestOutputProfile ICC streams.
func (rn *renderer) loadOutputIntentSpaces(page Dict) {
	if !rn.opts.ApplyOutputIntent {
		return
	}
	load := func(v any) {
		arr, ok := rn.r.resolve(v).(Array)
		if !ok {
			return
		}
		for _, item := range arr {
			od, ok := rn.r.resolve(item).(Dict)
			if !ok {
				continue
			}
			profStm, ok := rn.r.resolve(od["DestOutputProfile"]).(*rawStream)
			if !ok {
				continue
			}
			prof := rn.parseICCStream(od["DestOutputProfile"], profStm)
			if prof == nil {
				continue
			}
			cs := &colorSpace{n: prof.channels, family: "ICCBased", icc: prof}
			switch prof.channels {
			case 1:
				if rn.oiGray == nil {
					rn.oiGray = cs
				}
			case 3:
				if rn.oiRGB == nil {
					rn.oiRGB = cs
				}
			case 4:
				if rn.oiCMYK == nil {
					rn.oiCMYK = cs
				}
			}
		}
	}
	// Page-level /OutputIntents take precedence over catalog-level (ISO 32000-2 §14.11.5).
	load(page["OutputIntents"])
	if cat := rn.r.Catalog(); cat != nil {
		load(cat["OutputIntents"])
	}
}

// blend puts one colour over what is already there, respecting ISO 32000-1
// §11.4.6 knockout compositing when rn.knockoutBase is active.
// f is element shape coverage in [0, 1] and q is element opacity in [0, 1].
func (rn *renderer) blend(x, y int, r, g, b uint8, f, q float64) {
	if !image.Pt(x, y).In(rn.dst.Rect) {
		return // outside a group's surface, which covers all its clip lets through
	}
	di := rn.dst.PixOffset(x, y)
	p := rn.dst.Pix
	if rn.knockoutBase != nil && image.Pt(x, y).In(rn.knockoutBase.Rect) {
		if rn.groupShape != nil {
			idx := shapeIndex(rn.dst.Rect, x, y)
			prev := float64(rn.groupShape[idx])
			rn.groupShape[idx] = float32((1-f)*prev + f*q)
		}
		ki := rn.knockoutBase.PixOffset(x, y)
		bp := rn.knockoutBase.Pix
		// Step 1: composite element opacity q over initial group backdrop (knockoutBase).
		bA := float64(bp[ki+3]) / 255
		tA := q + bA*(1-q)
		tR := float64(r)*q + float64(bp[ki])*bA*(1-q)
		tG := float64(g)*q + float64(bp[ki+1])*bA*(1-q)
		tB := float64(b)*q + float64(bp[ki+2])*bA*(1-q)
		// Step 2: interpolate fraction f of knockout result with fraction (1-f) of dst.
		prevA := float64(p[di+3]) / 255
		outA := (1-f)*prevA + f*tA
		if outA <= 0 {
			p[di], p[di+1], p[di+2], p[di+3] = 0, 0, 0, 0
			return
		}
		mixPremul := func(prevC uint8, tPremul float64) uint8 {
			v := ((1-f)*float64(prevC)*prevA + f*tPremul) / outA
			if v < 0 {
				v = 0
			} else if v > 255 {
				v = 255
			}
			return uint8(v + 0.5)
		}
		p[di] = mixPremul(p[di], tR)
		p[di+1] = mixPremul(p[di+1], tG)
		p[di+2] = mixPremul(p[di+2], tB)
		p[di+3] = uint8(clamp01(outA)*255 + 0.5)
		return
	}
	a := f * q
	if a <= 0 {
		return
	}
	if rn.groupShape != nil {
		idx := shapeIndex(rn.dst.Rect, x, y)
		prev := float64(rn.groupShape[idx])
		rn.groupShape[idx] = float32(prev + a*(1-prev))
	}
	dstA := float64(p[di+3]) / 255
	outA := a + dstA*(1-a)
	if outA <= 0 {
		p[di], p[di+1], p[di+2], p[di+3] = 0, 0, 0, 0
		return
	}
	mix := func(src, dst uint8) uint8 {
		v := (float64(src)*a + float64(dst)*dstA*(1-a)) / outA
		if v < 0 {
			v = 0
		}
		if v > 255 {
			v = 255
		}
		return uint8(v + 0.5)
	}
	p[di] = mix(r, p[di])
	p[di+1] = mix(g, p[di+1])
	p[di+2] = mix(b, p[di+2])
	p[di+3] = uint8(clamp01(outA)*255 + 0.5)
}

// applyExtGState reads the entries of a graphics state dictionary that
// change how later paint lands.
func (rn *renderer) applyExtGState(gs *renderState, res Dict, name Name) {
	states, ok := rn.r.resolve(res["ExtGState"]).(Dict)
	if !ok {
		return
	}
	d, ok := rn.r.resolve(states[name]).(Dict)
	if !ok {
		return
	}
	if v, ok := toFloat(rn.r.resolve(d["ca"])); ok {
		gs.fillAlpha = clamp01(v)
	}
	if v, ok := toFloat(rn.r.resolve(d["CA"])); ok {
		gs.strokeAlpha = clamp01(v)
	}
	if v, ok := toFloat(rn.r.resolve(d["LW"])); ok {
		gs.line.width = v
	}
	if v, ok := toInt(rn.r.resolve(d["LC"])); ok {
		gs.line.cap = v
	}
	if v, ok := toInt(rn.r.resolve(d["LJ"])); ok {
		gs.line.join = v
	}
	if v, ok := toFloat(rn.r.resolve(d["ML"])); ok {
		gs.line.miterLimit = v
	}
	if da, ok := rn.r.resolve(d["D"]).(Array); ok && len(da) >= 2 {
		gs.line.dash = floatArray(rn.r, da[0])
		gs.line.dashPhase, _ = toFloat(rn.r.resolve(da[1]))
	}
	if ri, ok := rn.r.resolve(d["RI"]).(Name); ok {
		gs.intent = ri
	}
	if op, ok := rn.r.resolve(d["OP"]).(bool); ok {
		gs.strokeOverprint = op
		if _, hasLower := d["op"]; !hasLower {
			gs.fillOverprint = op
		}
	}
	if op, ok := rn.r.resolve(d["op"]).(bool); ok {
		gs.fillOverprint = op
	}
	if opm, ok := toInt(rn.r.resolve(d["OPM"])); ok {
		gs.overprintMode = opm
	}
	if bpc, ok := rn.r.resolve(d["UseBlackPtComp"]).(Name); ok {
		gs.blackPtComp = bpc
	}
	if tr, has := d["TR2"]; has {
		rn.applyTransferEntry(gs, tr)
	} else if tr, has := d["TR"]; has {
		rn.applyTransferEntry(gs, tr)
	}
	if bg, has := d["BG2"]; has {
		gs.bgFunc = rn.loadOptionalFunc(bg)
	} else if bg, has := d["BG"]; has {
		gs.bgFunc = rn.loadOptionalFunc(bg)
	}
	if ucr, has := d["UCR2"]; has {
		gs.ucrFunc = rn.loadOptionalFunc(ucr)
	} else if ucr, has := d["UCR"]; has {
		gs.ucrFunc = rn.loadOptionalFunc(ucr)
	}
	if rn.opts.ApplyHalftones {
		if ht, has := d["HT"]; has {
			key := rn.gsLoadKey(ht)
			if v, ok := rn.gsLoaded[key]; ok && key != nil {
				gs.halftone, _ = v.(*Halftone)
			} else {
				if rn.htThresholds == nil {
					rn.htThresholds = map[*rawStream][]byte{}
				}
				gs.halftone = parseHalftone(rn.r, ht, 0, rn.htThresholds)
				rn.gsRemember(key, gs.halftone)
			}
		}
	}
	if hto := floatArray(rn.r, d["HTO"]); len(hto) >= 2 {
		gs.halftoneOrigin = [2]float64{hto[0], hto[1]}
		gs.hasHalftoneOrig = true
	}
	if flv, ok := toFloat(rn.r.resolve(d["FL"])); ok && flv >= 0 && flv <= 100 {
		gs.flatness = flv
	}
	if smv, ok := toFloat(rn.r.resolve(d["SM"])); ok {
		gs.smoothness = clamp01(smv)
	}
	if sav, ok := rn.r.resolve(d["SA"]).(bool); ok {
		gs.strokeAdjust = sav
	}
	if ais, ok := rn.r.resolve(d["AIS"]).(bool); ok {
		gs.alphaIsShape = ais
	}
	if tk, ok := rn.r.resolve(d["TK"]).(bool); ok {
		gs.textKnockout = tk
	}
	if sm, has := d["SMask"]; has {
		rn.applySoftMask(gs, sm)
	}
	if bm, has := d["BM"]; has {
		if m, ok := blendModeByName(rn.r, bm); ok {
			gs.mode = m
		}
	}
}

func (rn *renderer) loadOptionalFunc(v any) pdfFunction {
	if n, ok := rn.r.resolve(v).(Name); ok && (n == "Default" || n == "Identity") {
		return nil
	}
	key := rn.gsLoadKey(v)
	if f, ok := rn.gsLoaded[key]; ok && key != nil {
		fn, _ := f.(pdfFunction)
		return fn
	}
	fn := loadFunction(rn.r, v)
	rn.gsRemember(key, fn)
	return fn
}

// gsLoadKey names the object a graphics-state entry loads from: the
// reference, or the stream it resolves to. Anything else is written out
// in the dictionary itself and is not remembered.
func (rn *renderer) gsLoadKey(v any) any {
	if ref, ok := v.(Ref); ok {
		return ref
	}
	if stm, ok := v.(*rawStream); ok {
		return stm
	}
	return nil
}

func (rn *renderer) gsRemember(key, v any) {
	if key == nil {
		return
	}
	if rn.gsLoaded == nil {
		rn.gsLoaded = map[any]any{}
	}
	rn.gsLoaded[key] = v
}

func (rn *renderer) applyTransferEntry(gs *renderState, v any) {
	resolved := rn.r.resolve(v)
	if n, ok := resolved.(Name); ok && (n == "Default" || n == "Identity") {
		gs.transfer = [4]pdfFunction{}
		gs.hasTransfer = false
		return
	}
	if arr, ok := resolved.(Array); ok && len(arr) == 4 {
		var fns [4]pdfFunction
		anySet := false
		for i := 0; i < 4; i++ {
			if f := rn.loadOptionalFunc(arr[i]); f != nil {
				fns[i] = f
				anySet = true
			}
		}
		gs.transfer = fns
		gs.hasTransfer = anySet
		return
	}
	if f := rn.loadOptionalFunc(v); f != nil {
		gs.transfer = [4]pdfFunction{f, f, f, f}
		gs.hasTransfer = true
	}
}

// doXObject draws a form or, where asked, an image.
func (rn *renderer) doXObject(res Dict, name Name, gs renderState, depth int) {
	xobjects, ok := rn.r.resolve(res["XObject"]).(Dict)
	if !ok {
		return
	}
	entry := xobjects[name]
	stm, ok := rn.r.resolve(entry).(*rawStream)
	if !ok {
		return
	}
	if rn.layerHidden(stm.dict["OC"]) {
		return
	}
	switch rn.r.resolve(stm.dict["Subtype"]) {
	case Name("Form"):
		if depth >= maxRenderDepth || rn.activeForms[stm] || !rn.consumeSubRun(depth+1) {
			return
		}
		content, err := rn.r.decodeStream(stm.dict, stm.data)
		if err != nil {
			return
		}
		if !rn.chargePattern(64 + len(content)/16) {
			return
		}
		if rn.activeForms == nil {
			rn.activeForms = make(map[*rawStream]bool)
		}
		rn.activeForms[stm] = true
		defer delete(rn.activeForms, stm)

		inner := gs.ctm
		if m := floatArray(rn.r, stm.dict["Matrix"]); len(m) == 6 {
			inner = matrix{m[0], m[1], m[2], m[3], m[4], m[5]}.mul(gs.ctm)
		}
		var bboxPath *rasterPath
		if bb := floatArray(rn.r, stm.dict["BBox"]); len(bb) == 4 {
			bboxPath = boxPath(bb, inner)
		}
		formRes := stm.dict["Resources"]
		if formRes == nil {
			formRes = res
		}
		// ISO 32000-1 §11.6.6: route transparency groups through drawGroup
		// whenever isolation, knockout, blending space, caller alpha, blend
		// mode, or soft mask must apply once to the finished group composite
		// rather than to each interior paint operation.
		if kind, ok := rn.transparencyGroup(stm.dict); ok &&
			(kind.needsOwnSurface() || gs.fillAlpha < 1 || gs.mode != blendNormal || gs.softMask != nil) {
			rn.drawGroup(content, formRes, inner, gs, depth, kind, bboxPath)
			return
		}
		sub := gs
		if bboxPath != nil {
			sub.baseClip = rn.intersectClip(sub.baseClip, bboxPath, false)
			sub.clip = combineMasks(sub.baseClip, sub.softMask)
		}
		rn.run(content, formRes, inner, sub, depth+1)
	case Name("Image"):
		if rn.opts.IncludeRasterImages {
			rn.drawImage(stm, entry, gs, res)
		}
	}
}

// imagePixelBudget is how many pixels an image drawn through ctm is
// worth decoding when it is too large to decode whole: four times the
// device pixels it covers, so the picture is still sampled at about
// twice the resolution it is shown at, and never less than a megapixel.
func (rn *renderer) imagePixelBudget(ctm matrix) int64 {
	x0, y0 := math.Inf(1), math.Inf(1)
	x1, y1 := math.Inf(-1), math.Inf(-1)
	for _, c := range [][2]float64{{0, 0}, {1, 0}, {1, 1}, {0, 1}} {
		x, y := ctm.apply(c[0], c[1])
		x0, y0, x1, y1 = math.Min(x0, x), math.Min(y0, y), math.Max(x1, x), math.Max(y1, y)
	}
	w := math.Min(math.Max(x1-x0, 1), float64(rn.w))
	h := math.Min(math.Max(y1-y0, 1), float64(rn.h))
	return max(int64(4*w*h), 1<<20)
}

// noteImageMissing records an image that could not be drawn.
func (rn *renderer) noteImageMissing() {
	if rn.imagesMissing != nil {
		*rn.imagesMissing++
	}
}

// drawImage paints a raster image into the unit square of the transform.
// res is the resource dictionary in force, which a colour space given by
// name is looked up in.
func (rn *renderer) drawImage(stm *rawStream, entry any, gs renderState, res Dict) {
	// The image's own description — bit depth, colour space, whether
	// it is a stencil — is read the way the page scanner reads it. With
	// only the size filled in, the decoder assumed eight bits a sample
	// and drew every one-bit or indexed scan as noise.
	img := rn.r.describeImage(stm, entry)
	if img.Width <= 0 || img.Height <= 0 {
		return
	}
	// A stencil mask is poured in the fill colour through its painted
	// samples (decoded black); the rest of it is not there, and what
	// lies under it — the photograph of a scan split into picture and
	// text — keeps showing.
	stencil := img.IsStencilMask()
	if stencil {
		if gs.fillSpace.isNone() {
			return
		}
	} else if cs := rn.imageSpace(stm.dict["ColorSpace"], res); cs.isNone() {
		return
	}
	inv, ok := invert(gs.ctm)
	if !ok {
		return
	}
	// The image fills the unit square, so every pixel of the box the
	// square maps to is looked up back through the transform.
	var box rasterPath
	for i, c := range [][2]float64{{0, 0}, {1, 0}, {1, 1}, {0, 1}} {
		x, y := gs.ctm.apply(c[0], c[1])
		if i == 0 {
			box.moveTo(point{x, y})
		} else {
			box.lineTo(point{x, y})
		}
	}
	box.close()
	limit := rn.paintLimit(gs.clip)
	if fillBox(&box, rn.w, rn.h).Intersect(limit).Empty() {
		return
	}
	// Inside a pattern cell, decoding the image again for every cell and
	// sampling it over its box is the work that cell costs.
	if !rn.chargePattern(img.Width*img.Height/8) || !rn.chargePaint(&box, limit) {
		return
	}
	src, err := img.decodeAtMost(rn.imagePixelBudget(gs.ctm))
	if err != nil {
		rn.noteImageMissing()
		return
	}
	ink := [3]uint8{uint8(clamp01(gs.fill[0]) * 255), uint8(clamp01(gs.fill[1]) * 255), uint8(clamp01(gs.fill[2]) * 255)}
	b := src.Bounds()
	interpolate, _ := rn.r.resolve(stm.dict["Interpolate"]).(bool)
	cmykOP := !stencil && gs.fillOverprint && gs.overprintMode == 1 && img.ColorSpace == "DeviceCMYK"
	fillPathIn(&box, rn.w, rn.h, limit, false, func(y, x0, x1 int, cov []float64) {
		for x := x0; x < x1; x++ {
			cv := cov[x]
			if cv <= 0 {
				continue
			}
			if cv > 1 {
				cv = 1
			}
			if gs.clip.at(x, y) <= 0 {
				continue
			}
			u, v := inv.apply(float64(x)+0.5, float64(y)+0.5)
			if u < 0 || u >= 1 || v < 0 || v >= 1 {
				continue
			}
			var c color.NRGBA
			if interpolate && !stencil && b.Dx() > 1 && b.Dy() > 1 {
				c = sampleBilinearNRGBA(src, b, u, 1-v)
			} else {
				sx := b.Min.X + int(u*float64(b.Dx()))
				sy := b.Min.Y + int((1-v)*float64(b.Dy()))
				if sx < b.Min.X || sy < b.Min.Y || sx >= b.Max.X || sy >= b.Max.Y {
					continue
				}
				c = color.NRGBAModel.Convert(src.At(sx, sy)).(color.NRGBA)
			}
			if c.A == 0 {
				continue
			}
			if stencil {
				if c.R >= 128 {
					continue // an unpainted sample
				}
				f, q := rn.shapeOpacity(cv, gs.fillAlpha, gs.clip, gs.softMask, gs.alphaIsShape, x, y)
				if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
					continue
				}
				rn.blended(x, y, ink[0], ink[1], ink[2], f, q, gs.mode)
				continue
			}
			imgA := float64(c.A) / 255
			var f, q float64
			if gs.alphaIsShape {
				f, q = rn.shapeOpacity(cv*imgA, gs.fillAlpha, gs.clip, gs.softMask, true, x, y)
			} else {
				f, q = rn.shapeOpacity(cv, gs.fillAlpha*imgA, gs.clip, gs.softMask, false, x, y)
			}
			if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
				continue
			}
			if cmykOP {
				// ISO 32000-1 §8.6.7.2: OPM=1 overprint for DeviceCMYK images preserves
				// backdrop ink channels wherever the image pixel has zero ink.
				srcC, srcM, srcY, srcK := gs.rgbToCMYKWithState(float64(c.R)/255, float64(c.G)/255, float64(c.B)/255)
				idx := rn.dst.PixOffset(x, y)
				dstC, dstM, dstY, dstK := gs.rgbToCMYKWithState(
					float64(rn.dst.Pix[idx])/255, float64(rn.dst.Pix[idx+1])/255, float64(rn.dst.Pix[idx+2])/255)
				outC, outM, outY, outK := srcC, srcM, srcY, srcK
				if outC == 0 {
					outC = dstC
				}
				if outM == 0 {
					outM = dstM
				}
				if outY == 0 {
					outY = dstY
				}
				if outK == 0 {
					outK = dstK
				}
				rgb := gs.applyTransferCMYK(outC, outM, outY, outK)
				rn.blended(x, y, clampByte(rgb[0]*255), clampByte(rgb[1]*255), clampByte(rgb[2]*255),
					f, q, gs.mode)
				continue
			}
			rn.blended(x, y, c.R, c.G, c.B, f, q, gs.mode)
		}
	})
}

// sampleBilinearNRGBA performs straight-alpha bilinear sampling at normalized
// image coordinates (u, v) in [0, 1]^2 for images with /Interpolate true (§8.9.5.3).
func sampleBilinearNRGBA(src image.Image, b image.Rectangle, u, v float64) color.NRGBA {
	fx := u*float64(b.Dx()) - 0.5
	fy := v*float64(b.Dy()) - 0.5
	x0 := int(math.Floor(fx))
	y0 := int(math.Floor(fy))
	tx := fx - float64(x0)
	ty := fy - float64(y0)
	clamp := func(val, lo, hi int) int {
		if val < lo {
			return lo
		}
		if val > hi {
			return hi
		}
		return val
	}
	cx0, cx1 := clamp(b.Min.X+x0, b.Min.X, b.Max.X-1), clamp(b.Min.X+x0+1, b.Min.X, b.Max.X-1)
	cy0, cy1 := clamp(b.Min.Y+y0, b.Min.Y, b.Max.Y-1), clamp(b.Min.Y+y0+1, b.Min.Y, b.Max.Y-1)
	c00 := color.NRGBAModel.Convert(src.At(cx0, cy0)).(color.NRGBA)
	c10 := color.NRGBAModel.Convert(src.At(cx1, cy0)).(color.NRGBA)
	c01 := color.NRGBAModel.Convert(src.At(cx0, cy1)).(color.NRGBA)
	c11 := color.NRGBAModel.Convert(src.At(cx1, cy1)).(color.NRGBA)
	w00 := (1 - tx) * (1 - ty)
	w10 := tx * (1 - ty)
	w01 := (1 - tx) * ty
	w11 := tx * ty
	blend := func(a, b, c, d uint8) uint8 {
		return clampByte(float64(a)*w00 + float64(b)*w10 + float64(c)*w01 + float64(d)*w11)
	}
	return color.NRGBA{
		R: blend(c00.R, c10.R, c01.R, c11.R),
		G: blend(c00.G, c10.G, c01.G, c11.G),
		B: blend(c00.B, c10.B, c01.B, c11.B),
		A: blend(c00.A, c10.A, c01.A, c11.A),
	}
}

// invert returns the inverse of a transform.
func invert(m matrix) (matrix, bool) {
	det := m[0]*m[3] - m[1]*m[2]
	if math.Abs(det) < 1e-12 {
		return matrix{}, false
	}
	return matrix{
		m[3] / det, -m[1] / det,
		-m[2] / det, m[0] / det,
		(m[2]*m[5] - m[3]*m[4]) / det,
		(m[1]*m[4] - m[0]*m[5]) / det,
	}, true
}

var _ = color.RGBA{}
