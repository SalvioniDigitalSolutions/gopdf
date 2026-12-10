package gopdf

import (
	"image"
	"math"
)

// Drawing text.
//
// A glyph is a path like any other, so once its outline can be read the
// rest is bookkeeping: where the pen is, how far each glyph moves it, and
// which of the eight rendering modes decides whether the shape is filled,
// stroked, added to the clip, or merely stepped over.
//
// The bookkeeping is the same arithmetic the text extractor already does,
// but it cannot be shared: extraction wants a string and stops at the
// glyph, and drawing wants a matrix per glyph and does not care what the
// glyph means. The two agree on the formula, which is the thing worth
// keeping the same.

// glyphState is the part of the graphics state that only text uses.
type glyphState struct {
	tm, tlm    matrix // the text matrix and the line matrix
	font       *glyphFont
	type3      *type3Font
	fontDict   Dict
	size       float64
	charSp     float64
	wordSp     float64
	hScale     float64 // /Tz, as a fraction
	leading    float64
	rise       float64
	mode       int
	singleByte bool // a simple font takes one byte per code
	vertical   bool // WMode == 1 (vertical writing, §9.7.4.3)
	widths     *fontInfo
}

// type3Font holds the glyph procedures and geometry of a Type 3 font.
type type3Font struct {
	fontMatrix matrix
	charProcs  Dict
	resources  any
	names      [256]string
	decoded    map[*rawStream][]byte
	decodeErr  map[*rawStream]bool
}

func newGlyphState() glyphState {
	return glyphState{hScale: 1, tm: identity(), tlm: identity()}
}

// textRenderer carries what drawing text needs across a content stream.
type textRenderer struct {
	// fonts and info are keyed by the font's own object identity, never
	// by the resource name. A form XObject carries its own /Font
	// dictionary and producers reuse the same short names inside it, so
	// /TT0 on the page and /TT0 inside a form are routinely two
	// different fonts. Keying by name handed the second one the first
	// one's widths and glyph program — widths that did not cover the
	// codes being drawn, an advance of zero for each, and a whole run of
	// glyphs painted one on top of another as a single blot.
	fonts map[any]*glyphFont
	type3 map[any]*type3Font
	// clip accumulates the glyphs of modes 4 to 7, which do not take
	// effect until the text object ends.
	clip    *rasterPath
	clipAny bool
	// missing counts glyphs that could not be drawn, so the caller can be
	// told rather than left to wonder.
	missing int
	drawn   int
	info    map[any]*fontInfo
}

// fontKey identifies a font by the object it is, so two resource
// dictionaries using the same name cannot be taken for one another. An
// indirect reference names the object outright; a font written directly
// into its resource dictionary is reachable only through that
// dictionary, so within it the name is identity enough.
func fontKey(fonts Dict, name Name) any {
	if ref, ok := fonts[name].(Ref); ok {
		return ref
	}
	return name
}

// showText draws one string and advances the text matrix.
func (rn *renderer) showText(s []byte, gs *renderState, ts *glyphState, res Dict, depth int) {
	if ts.size == 0 && ts.mode != 7 {
		// A zero size still advances nothing and draws nothing.
		return
	}
	// Mode 3 draws nothing and clips nothing, so it only advances. With
	// text switched off the same is true of every painting mode: only
	// the clipping modes still have work to do, because what a text clip
	// removes from the artwork is part of the artwork.
	quiet := ts.mode == 3 || (!rn.opts.IncludeText && ts.mode < 4)
	// A threshold turns off everything below it, clipping included. The
	// scale is the text matrix's and the CTM's, and neither changes as
	// the pen advances through the string, so it is asked once.
	if rn.opts.MinTextSize > 0 && ts.effectiveSize(gs) < rn.opts.MinTextSize {
		quiet = true
	}
	// ISO 32000-1 §11.7.4.4 Text Knockout (/TK true): freeze the backdrop at
	// the first translucent or blended show-text operation inside BT...ET so
	// overlapping glyphs in the same text object knock each other out.
	// Restrict the snapshot to the active clip box and charge patternBudget.
	paintsText := !quiet && rn.opts.IncludeText && len(s) > 0 && ts.mode != 3 && ts.mode != 7
	needsTK := false
	if paintsText && gs.textKnockout && rn.knockoutBase == nil {
		switch ts.mode {
		case 0, 4:
			needsTK = gs.fillAlpha < 1 || gs.mode != blendNormal || ts.type3 != nil
		case 1, 5:
			needsTK = gs.strokeAlpha < 1 || gs.mode != blendNormal || ts.type3 != nil
		default:
			needsTK = gs.fillAlpha < 1 || gs.strokeAlpha < 1 || gs.mode != blendNormal || ts.type3 != nil
		}
	}
	if needsTK {
		lim := rn.paintLimit(gs.clip)
		if !lim.Empty() {
			if !rn.chargePattern(lim.Dx() * lim.Dy()) {
				return
			}
			base := image.NewNRGBA(lim)
			rowBytes := lim.Dx() * 4
			for y := lim.Min.Y; y < lim.Max.Y; y++ {
				srcOff := rn.dst.PixOffset(lim.Min.X, y)
				dstOff := base.PixOffset(lim.Min.X, y)
				copy(base.Pix[dstOff:dstOff+rowBytes], rn.dst.Pix[srcOff:srcOff+rowBytes])
			}
			rn.knockoutBase = base
			rn.textKnockoutActive = true
		}
	}
	for _, code := range textCodes(s, ts) {
		if !quiet {
			switch {
			case ts.type3 != nil:
				rn.drawType3Glyph(code.code, gs, ts, res, depth)
			case ts.font == nil:
				rn.text.missing++
				rn.noteClipMode(ts)
			default:
				rn.drawGlyph(code.code, gs, ts, res)
			}
		}
		if ts.vertical {
			// Vertical writing mode (ISO 32000-1 §9.4.4): advance along y by
			// w1y (usually negative, moving downward) plus character spacing.
			w1y, _, _ := ts.verticalMetrics(code.code)
			ty := w1y/1000*ts.size + ts.charSp
			if code.isSpace {
				ty += ts.wordSp
			}
			ts.tm = matrix{1, 0, 0, 1, 0, ty}.mul(ts.tm)
			continue
		}
		w := ts.advance(code.code)
		// The advance is in text space: the glyph's width scaled by the
		// size, plus the spacing that applies between characters, all
		// stretched horizontally by /Tz.
		adv := (w*ts.size + ts.charSp) * ts.hScale
		if code.isSpace {
			adv += ts.wordSp * ts.hScale
		}
		ts.tm = matrix{1, 0, 0, 1, adv, 0}.mul(ts.tm)
	}
}

// textCode is one character code taken from a shown string.
type textCode struct {
	code    uint32
	isSpace bool
}

// textCodes splits a string into character codes. A composite font uses its
// encoding CMap's code lengths (fixed 2-byte for Identity/UTF-16 or variable
// 1/2-byte for Shift-JIS/GBK/Big5/EUC); a simple one takes a byte, and only
// a simple font's single byte 32 counts as the word space /Tw applies to.
func textCodes(s []byte, ts *glyphState) []textCode {
	if ts.singleByte {
		out := make([]textCode, 0, len(s))
		for _, b := range s {
			out = append(out, textCode{code: uint32(b), isSpace: b == 32})
		}
		return out
	}
	if ts.widths != nil && ts.widths.cmap != nil && (ts.widths.cmap.varLen || len(ts.widths.cmap.codeRanges) > 0) {
		var out []textCode
		for i := 0; i < len(s); {
			c, n := ts.widths.cmap.nextCode(s, i)
			if n <= 0 {
				break
			}
			out = append(out, textCode{code: c, isSpace: n == 1 && c == 32})
			i += n
		}
		return out
	}
	out := make([]textCode, 0, len(s)/2+1)
	for i := 0; i+1 < len(s); i += 2 {
		out = append(out, textCode{code: uint32(s[i])<<8 | uint32(s[i+1])})
	}
	if len(s)%2 == 1 {
		out = append(out, textCode{code: uint32(s[len(s)-1])})
	}
	return out
}

func (ts *glyphState) verticalMetrics(code uint32) (w1y, vx, vy float64) {
	if ts.widths != nil {
		return ts.widths.verticalMetrics(code)
	}
	return -1000, 500, 880
}

// effectiveSize is the size a glyph is drawn at on the page: the size
// the text state carries, after the text matrix and the current
// transformation have scaled it. It is the number PageTextFragments
// reports, so a threshold taken from extracted text means the same thing
// here.
func (ts *glyphState) effectiveSize(gs *renderState) float64 {
	m := ts.tm.mul(gs.ctm)
	return ts.size * math.Hypot(m[2], m[3])
}

// advance is a glyph's width in text space, where an em is 1.
func (ts *glyphState) advance(code uint32) float64 {
	if ts.widths != nil {
		return ts.widths.codeWidth(code) / 1000
	}
	return 0.5
}

// drawGlyph paints one glyph at the current pen position.
func (rn *renderer) drawGlyph(code uint32, gs *renderState, ts *glyphState, res Dict) {
	gid, ok := ts.font.gid(code)
	if !ok {
		rn.text.missing++
		rn.noteClipMode(ts)
		return
	}
	// OpenType COLR v1, COLR v0, and sbix/CBDT colour glyphs.
	if rn.opts.IncludeText && ts.font.ttf != nil && (ts.mode == 0 || ts.mode == 2) {
		m := ts.font.unitScale
		if ts.vertical {
			_, vx, vy := ts.verticalMetrics(code)
			m = m.mul(matrix{1, 0, 0, 1, -vx / 1000, -vy / 1000})
		}
		m = m.
			mul(matrix{ts.size * ts.hScale, 0, 0, ts.size, 0, ts.rise}).
			mul(ts.tm).
			mul(gs.ctm)

		// 1. OpenType COLR v1 paint graphs (layers, gradients, transforms, composites).
		if ts.font.ttf.hasColrV1(gid) {
			cmds := ts.font.ttf.evalColrV1(gid, gs.fill, gs.fillAlpha)
			if rn.paintColrV1(ts.font, cmds, m, gs, res) {
				rn.text.drawn++
				return
			}
		}

		// 2. OpenType COLR v0 / CPAL multi-colour layered glyphs.
		if layers := ts.font.ttf.colorGlyphLayers(gid); len(layers) > 0 {
			painted := false
			for _, layer := range layers {
				lo := ts.font.outline(layer.GlyphID)
				if lo == nil {
					continue
				}
				var lp rasterPath
				lo.appendTo(&lp, m)
				if lp.empty() {
					continue
				}
				painted = true
				if layer.UseForeground {
					rn.fill(&lp, gs, false, res)
				} else {
					rgb := [3]float64{float64(layer.R) / 255, float64(layer.G) / 255, float64(layer.B) / 255}
					a := gs.fillAlpha * float64(layer.A) / 255
					rn.paintState(&lp, false, rgb, a, gs, gs.mode)
				}
			}
			if painted {
				rn.text.drawn++
				return
			}
		}

		// 3. OpenType sbix or CBDT/CBLC PNG colour bitmap glyphs.
		if bmp, ok := ts.font.ttf.colorBitmap(gid); ok {
			if rn.paintColorBitmapGlyph(bmp, ts.font.ttf, gid, m, gs) {
				rn.text.drawn++
				return
			}
		}
	}

	outline := ts.font.outline(gid)
	if outline == nil {
		// An empty glyph — a space, most often — is not a failure.
		return
	}
	// Font units to device: the font's own scale, then vertical origin shift
	// (when WMode == 1), then the text state's size, horizontal scale and rise,
	// then the text matrix and the CTM.
	m := ts.font.unitScale
	if ts.vertical {
		_, vx, vy := ts.verticalMetrics(code)
		m = m.mul(matrix{1, 0, 0, 1, -vx / 1000, -vy / 1000})
	}
	m = m.
		mul(matrix{ts.size * ts.hScale, 0, 0, ts.size, 0, ts.rise}).
		mul(ts.tm).
		mul(gs.ctm)

	var path rasterPath
	outline.appendTo(&path, m)
	if path.empty() {
		return
	}
	rn.text.drawn++

	if rn.opts.IncludeText {
		switch ts.mode {
		case 0, 4:
			rn.fill(&path, gs, false, res)
		case 1, 5:
			rn.strokeText(&path, gs, res)
		case 2, 6:
			rn.fill(&path, gs, false, res)
			rn.strokeText(&path, gs, res)
		}
	}
	if ts.mode >= 4 {
		if rn.text.clip == nil {
			rn.text.clip = &rasterPath{}
		}
		rn.text.clip.subs = append(rn.text.clip.subs, path.subs...)
		rn.text.clipAny = true
	}
}

// noteClipMode records that a clipping text object had a glyph it could
// not resolve.
//
// The clip then holds whatever glyphs were readable and no more, so what
// shows through is less than it should be. That is the right way round:
// a text clip that cannot be built is usually a watermark or a headline
// filled with a gradient, and losing it costs a decoration. Ignoring the
// clip instead would paint that gradient across the whole page and bury
// everything under it.
func (rn *renderer) noteClipMode(ts *glyphState) {
	if ts.mode >= 4 {
		rn.text.clipAny = true
	}
}

// strokeText outlines a glyph with the current stroke settings (including
// stroke patterns, overprint, dashes, line width scaling, and stroke adjust).
func (rn *renderer) strokeText(path *rasterPath, gs *renderState, res Dict) {
	rn.stroke(path, gs, res)
}

// endTextObject applies whatever the text object added to the clip.
//
// A text clip is the union of every glyph shown in modes 4 to 7, and it
// takes effect when the object ends. A text object that used a clipping
// mode and showed nothing clips everything away, which is the rule that
// makes an empty ET meaningful rather than a no-op.
func (rn *renderer) endTextObject(gs *renderState) {
	if rn.textKnockoutActive {
		rn.knockoutBase = nil
		rn.textKnockoutActive = false
	}
	if !rn.text.clipAny {
		return
	}
	path := rn.text.clip
	if path == nil {
		path = &rasterPath{}
	}
	gs.baseClip = rn.intersectClip(gs.baseClip, path, false)
	gs.clip = combineMasks(gs.baseClip, gs.softMask)
	rn.text.clip, rn.text.clipAny = nil, false
}

// drawType3Glyph runs a Type 3 font's glyph procedure at the current pen
// position. Each glyph is a miniature PDF content stream scaled by
// /FontMatrix; paths and images inside it represent text, so they are
// painted whenever IncludeText is set.
func (rn *renderer) drawType3Glyph(code uint32, gs *renderState, ts *glyphState, res Dict, depth int) {
	t3 := ts.type3
	if code >= 256 || t3.charProcs == nil {
		rn.text.missing++
		return
	}
	name := t3.names[code]
	if name == "" {
		if code == 32 {
			return
		}
		rn.text.missing++
		return
	}
	stm, ok := rn.r.resolve(t3.charProcs[Name(name)]).(*rawStream)
	if !ok {
		if code == 32 || name == "space" || name == ".notdef" {
			return
		}
		rn.text.missing++
		return
	}
	// Reject direct/indirect Type 3 self-recursion and bound recursive DAG fan-out
	// before decoding or counting the glyph.
	if depth >= maxRenderDepth || rn.activeType3[stm] || !rn.consumeSubRun(depth+1) {
		return
	}
	data, cached := t3.decoded[stm]
	if !cached {
		if t3.decodeErr[stm] {
			rn.text.missing++
			return
		}
		var err error
		data, err = rn.r.decodeStream(stm.dict, stm.data)
		if err != nil {
			if t3.decodeErr == nil {
				t3.decodeErr = make(map[*rawStream]bool)
			}
			t3.decodeErr[stm] = true
			rn.text.missing++
			return
		}
		if t3.decoded == nil {
			t3.decoded = make(map[*rawStream][]byte)
		}
		t3.decoded[stm] = data
	}
	if len(data) == 0 {
		return
	}
	if !rn.chargePattern(64 + len(data)/16) {
		return
	}
	rn.text.drawn++
	if !rn.opts.IncludeText || ts.mode == 3 || ts.mode == 7 {
		return
	}
	m := t3.fontMatrix.
		mul(matrix{ts.size * ts.hScale, 0, 0, ts.size, 0, ts.rise}).
		mul(ts.tm).
		mul(gs.ctm)
	glyphRes := t3.resources
	if glyphRes == nil {
		glyphRes = res
	}
	if rn.activeType3 == nil {
		rn.activeType3 = make(map[*rawStream]bool)
	}
	rn.activeType3[stm] = true

	prevOpts := rn.opts
	prevType3 := rn.inType3
	prevIgnore := rn.ignoreColor
	prevClip := rn.text.clip
	prevClipAny := rn.text.clipAny
	prevKO := rn.knockoutBase
	prevTKO := rn.textKnockoutActive
	defer func() {
		delete(rn.activeType3, stm)
		rn.opts = prevOpts
		rn.inType3 = prevType3
		rn.ignoreColor = prevIgnore
		rn.text.clip = prevClip
		rn.text.clipAny = prevClipAny
		rn.knockoutBase = prevKO
		rn.textKnockoutActive = prevTKO
	}()

	rn.opts.IncludeVector = true
	rn.opts.IncludeRasterImages = true
	rn.inType3 = true
	rn.ignoreColor = false
	rn.text.clip = nil
	rn.text.clipAny = false
	// Keep an enclosing text object's knockoutBase active for the glyph's
	// artwork, but clear textKnockoutActive so an ET inside the CharProc
	// cannot tear down the enclosing text object's knockout backdrop.
	rn.textKnockoutActive = false

	rn.run(data, glyphRes, m, *gs, depth+1)
}

// loadType3Font reads the /FontMatrix, /CharProcs, /Encoding and /Resources
// of a Type 3 font dictionary.
func (rn *renderer) loadType3Font(key any, dict Dict) *type3Font {
	if rn.text.type3 == nil {
		rn.text.type3 = make(map[any]*type3Font)
	}
	if f, seen := rn.text.type3[key]; seen {
		return f
	}
	fm := matrix{0.001, 0, 0, 0.001, 0, 0}
	if arr := floatArray(rn.r, dict["FontMatrix"]); len(arr) == 6 {
		fm = matrix{arr[0], arr[1], arr[2], arr[3], arr[4], arr[5]}
	}
	procs, _ := rn.r.resolve(dict["CharProcs"]).(Dict)
	f := &type3Font{
		fontMatrix: fm,
		charProcs:  procs,
		resources:  dict["Resources"],
		names:      resolveEncodingGlyphNames(rn.r, dict["Encoding"], nil),
	}
	rn.text.type3[key] = f
	return f
}

// setFont looks a font up in the resources and prepares to draw it.
func (rn *renderer) setFont(res Dict, name Name, size float64, ts *glyphState) {
	ts.size = size
	ts.font, ts.type3, ts.fontDict, ts.widths, ts.singleByte, ts.vertical = nil, nil, nil, nil, true, false

	fonts, ok := rn.r.resolve(res["Font"]).(Dict)
	if !ok {
		return
	}
	dict, ok := rn.r.resolve(fonts[name]).(Dict)
	if !ok {
		return
	}
	key := fontKey(fonts, name)
	ts.fontDict = dict
	subtype := rn.r.resolve(dict["Subtype"])
	ts.singleByte = subtype != Name("Type0")
	ts.widths = rn.fontInfoFor(key, name, dict)
	if ts.widths != nil {
		ts.vertical = ts.widths.vertical
	}

	if subtype == Name("Type3") {
		ts.type3 = rn.loadType3Font(key, dict)
		return
	}

	if rn.text.fonts == nil {
		rn.text.fonts = make(map[any]*glyphFont)
	}
	if f, seen := rn.text.fonts[key]; seen {
		ts.font = f
		return
	}
	f := loadGlyphFont(rn.r, dict, rn.opts.SubstituteFont)
	rn.text.fonts[key] = f
	ts.font = f
}

// identity is the transform that changes nothing.
func identity() matrix { return matrix{1, 0, 0, 1, 0, 0} }

// fontInfoFor builds the metric tables for a font, reusing the same
// machinery text extraction uses so a glyph is stepped over by exactly
// the width the extractor would have measured.
func (rn *renderer) fontInfoFor(key any, name Name, dict Dict) *fontInfo {
	if rn.text.info == nil {
		rn.text.info = make(map[any]*fontInfo)
	}
	if fi, seen := rn.text.info[key]; seen {
		return fi
	}
	d := &fontDecoder{cid: rn.r.resolve(dict["Subtype"]) == Name("Type0")}
	if !d.cid {
		d.encoding = textEncoding(rn.r, dict)
	}
	fi := newFontInfo(rn.r, name, dict, d)
	rn.text.info[key] = fi
	return fi
}

// nextLine moves the pen down one line, which is what T* does and what
// the quote operators do before showing their string.
func (ts *glyphState) nextLine() {
	ts.tlm = matrix{1, 0, 0, 1, 0, -ts.leading}.mul(ts.tlm)
	ts.tm = ts.tlm
}

// showAdjusted draws a TJ array: strings with kerning numbers between
// them, each number moving the pen back by that many thousandths of the
// size before the next string.
func (rn *renderer) showAdjusted(arr Array, gs *renderState, ts *glyphState, res Dict, depth int) {
	for _, e := range arr {
		switch v := e.(type) {
		case String:
			rn.showText([]byte(v), gs, ts, res, depth)
		default:
			adj, ok := toFloat(v)
			if !ok {
				continue
			}
			if ts.vertical {
				dy := -adj / 1000 * ts.size
				ts.tm = matrix{1, 0, 0, 1, 0, dy}.mul(ts.tm)
				continue
			}
			d := -adj / 1000 * ts.size * ts.hScale
			ts.tm = matrix{1, 0, 0, 1, d, 0}.mul(ts.tm)
		}
	}
}

// paintColrV1 executes flattened OpenType COLR v1 paint commands (solid fills,
// linear gradients, radial gradients, affine transforms, and blend modes).
func (rn *renderer) paintColrV1(f *glyphFont, cmds []colrV1Command, m matrix, gs *renderState, res Dict) bool {
	painted := false
	for _, cmd := range cmds {
		lo := f.outline(cmd.glyphID)
		if lo == nil {
			continue
		}
		var lp rasterPath
		lo.appendTo(&lp, cmd.glyphMat.mul(m))
		if lp.empty() {
			continue
		}
		painted = true
		mode := cmd.blendMode
		if mode == blendNormal {
			mode = gs.mode
		}
		switch cmd.kind {
		case colrPaintSolid:
			if cmd.useFG {
				rn.paintState(&lp, false, gs.fill, cmd.alpha, gs, mode)
			} else {
				rn.paintState(&lp, false, cmd.rgb, cmd.alpha*gs.fillAlpha, gs, mode)
			}
		case colrPaintLinearGrad, colrPaintRadialGrad:
			inv, ok := invert(cmd.paintMat.mul(m))
			if !ok || len(cmd.stops) == 0 {
				continue
			}
			limit := rn.paintLimit(gs.clip)
			if !rn.chargePaint(&lp, limit) {
				continue
			}
			fillPathIn(&lp, rn.w, rn.h, limit, false, func(y, x0, x1 int, cov []float64) {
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
					gx, gy := inv.apply(float64(x)+0.5, float64(y)+0.5)
					var t float64
					var valid bool
					if cmd.kind == colrPaintLinearGrad {
						t, valid = evalColrLinearT(gx, gy, cmd.x0, cmd.y0, cmd.x1, cmd.y1, cmd.x2, cmd.y2)
					} else {
						t, valid = evalColrRadialT(gx, gy, cmd.x0, cmd.y0, cmd.r0, cmd.x1, cmd.y1, cmd.r1)
					}
					if !valid {
						continue
					}
					rgb, sa := evalColrStops(cmd.stops, cmd.extend, t)
					if sa <= 0 {
						continue
					}
					f, q := rn.shapeOpacity(cv, gs.fillAlpha*sa, gs.clip, gs.softMask, gs.alphaIsShape, x, y)
					if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
						continue
					}
					cr := uint8(clamp01(rgb[0])*255 + 0.5)
					cg := uint8(clamp01(rgb[1])*255 + 0.5)
					cb := uint8(clamp01(rgb[2])*255 + 0.5)
					rn.blended(x, y, cr, cg, cb, f, q, mode)
				}
			})
		}
	}
	return painted
}

// evalColrLinearT evaluates the OpenType COLR v1 3-point linear gradient
// parameter t at (gx, gy).
func evalColrLinearT(gx, gy, x0, y0, x1, y1, x2, y2 float64) (float64, bool) {
	// Per OpenType COLR v1 spec, p0->p1 is projected perpendicular to p0->p2.
	vx, vy := x1-x0, y1-y0
	rx, ry := x2-x0, y2-y0
	rLen2 := rx*rx + ry*ry
	if rLen2 > 1e-9 {
		// Subtract component along rotation vector (p2 - p0).
		proj := (vx*rx + vy*ry) / rLen2
		vx -= proj * rx
		vy -= proj * ry
	}
	denom := vx*vx + vy*vy
	if denom < 1e-9 {
		return 0, false
	}
	return ((gx-x0)*vx + (gy-y0)*vy) / denom, true
}

// evalColrRadialT solves the quadratic for a two-circle radial gradient.
func evalColrRadialT(gx, gy, x0, y0, r0, x1, y1, r1 float64) (float64, bool) {
	dx, dy, dr := x1-x0, y1-y0, r1-r0
	px, py := gx-x0, gy-y0
	A := dx*dx + dy*dy - dr*dr
	B := -2 * (px*dx + py*dy + r0*dr)
	C := px*px + py*py - r0*r0
	if math.Abs(A) < 1e-9 {
		if math.Abs(B) < 1e-9 {
			return 0, false
		}
		t := -C / B
		if r0+t*dr >= 0 {
			return t, true
		}
		return 0, false
	}
	disc := B*B - 4*A*C
	if disc < 0 {
		return 0, false
	}
	sq := math.Sqrt(disc)
	t1 := (-B + sq) / (2 * A)
	t2 := (-B - sq) / (2 * A)
	if t1 < t2 {
		t1, t2 = t2, t1
	}
	if r0+t1*dr >= 0 {
		return t1, true
	}
	if r0+t2*dr >= 0 {
		return t2, true
	}
	return 0, false
}

// evalColrStops maps parameter t with extend mode (0=pad, 1=repeat, 2=reflect)
// onto the sorted COLR ColorLine stops.
func evalColrStops(stops []colrStop, extend uint8, t float64) ([3]float64, float64) {
	if len(stops) == 1 {
		return stops[0].rgb, stops[0].a
	}
	minP, maxP := stops[0].pos, stops[len(stops)-1].pos
	span := maxP - minP
	if span <= 1e-9 {
		return stops[len(stops)-1].rgb, stops[len(stops)-1].a
	}
	switch extend {
	case 1: // repeat
		u := math.Mod((t-minP)/span, 1)
		if u < 0 {
			u += 1
		}
		t = minP + u*span
	case 2: // reflect
		u := math.Mod((t-minP)/span, 2)
		if u < 0 {
			u += 2
		}
		if u > 1 {
			u = 2 - u
		}
		t = minP + u*span
	default: // pad
		if t <= minP {
			return stops[0].rgb, stops[0].a
		}
		if t >= maxP {
			return stops[len(stops)-1].rgb, stops[len(stops)-1].a
		}
	}
	for i := 1; i < len(stops); i++ {
		if t <= stops[i].pos {
			seg := stops[i].pos - stops[i-1].pos
			if seg <= 1e-9 {
				return stops[i].rgb, stops[i].a
			}
			f := (t - stops[i-1].pos) / seg
			return [3]float64{
				stops[i-1].rgb[0] + f*(stops[i].rgb[0]-stops[i-1].rgb[0]),
				stops[i-1].rgb[1] + f*(stops[i].rgb[1]-stops[i-1].rgb[1]),
				stops[i-1].rgb[2] + f*(stops[i].rgb[2]-stops[i-1].rgb[2]),
			}, stops[i-1].a + f*(stops[i].a-stops[i-1].a)
		}
	}
	last := stops[len(stops)-1]
	return last.rgb, last.a
}

// paintColorBitmapGlyph paints an OpenType sbix or CBDT/CBLC PNG colour bitmap
// into the glyph's em box transformed by m (font units -> device pixels).
func (rn *renderer) paintColorBitmapGlyph(img image.Image, f *ttfFont, gid uint16, m matrix, gs *renderState) bool {
	b := img.Bounds()
	bw, bh := b.Dx(), b.Dy()
	if bw <= 0 || bh <= 0 || f.unitsPerEm <= 0 {
		return false
	}
	em := float64(f.unitsPerEm)
	adv := em
	if int(gid) < len(f.advances) && f.advances[gid] > 0 {
		adv = float64(f.advances[gid])
	}
	yMin := float64(f.descent)
	yMax := float64(f.ascent)
	if yMax <= yMin {
		yMin, yMax = 0, em
	}
	// Map unit square [0,1]x[0,1] -> font box [0,adv] x [yMin,yMax] -> device space.
	toDev := matrix{adv, 0, 0, yMax - yMin, 0, yMin}.mul(m)
	inv, ok := invert(toDev)
	if !ok {
		return false
	}
	xs := [4]float64{}
	ys := [4]float64{}
	corners := [4][2]float64{{0, 0}, {1, 0}, {1, 1}, {0, 1}}
	for i, c := range corners {
		xs[i], ys[i] = toDev.apply(c[0], c[1])
	}
	minX, maxX := xs[0], xs[0]
	minY, maxY := ys[0], ys[0]
	for i := 1; i < 4; i++ {
		if xs[i] < minX {
			minX = xs[i]
		}
		if xs[i] > maxX {
			maxX = xs[i]
		}
		if ys[i] < minY {
			minY = ys[i]
		}
		if ys[i] > maxY {
			maxY = ys[i]
		}
	}
	if !isFinite(minX) || !isFinite(minY) || !isFinite(maxX) || !isFinite(maxY) {
		return false
	}
	x0 := clampFloor(minX, 0, rn.w)
	x1 := clampCeilPlusOne(maxX-1, 0, rn.w)
	y0 := clampFloor(minY, 0, rn.h)
	y1 := clampCeilPlusOne(maxY-1, 0, rn.h)
	if x0 >= x1 || y0 >= y1 {
		return false
	}
	for py := y0; py < y1; py++ {
		for px := x0; px < x1; px++ {
			u, v := inv.apply(float64(px)+0.5, float64(py)+0.5)
			if u < 0 || u >= 1 || v < 0 || v >= 1 {
				continue
			}
			// Bitmap y=0 is top, while v=1 is top (yMax) in font space.
			// sampleBilinearNRGBA takes normalized [0,1] coordinates.
			c := sampleBilinearNRGBA(img, b, u, 1-v)
			if c.A == 0 {
				continue
			}
			imgA := float64(c.A) / 255
			var f, q float64
			if gs.alphaIsShape {
				f, q = rn.shapeOpacity(imgA, gs.fillAlpha, gs.clip, gs.softMask, true, px, py)
			} else {
				f, q = rn.shapeOpacity(1, gs.fillAlpha*imgA, gs.clip, gs.softMask, false, px, py)
			}
			if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
				continue
			}
			rn.blended(px, py, c.R, c.G, c.B, f, q, gs.mode)
		}
	}
	return true
}
