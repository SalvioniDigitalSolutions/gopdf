package gopdf

import (
	"image"
	"math"
)

// Soft masks and tiling patterns.
//
// Both are ways of saying "paint this, but not evenly", and ignoring
// either does not produce a slightly wrong picture — it produces a
// confidently wrong one. A watermark faded behind a page by a soft mask,
// drawn without the mask, is a solid grey slab across the text. A table
// shaded with a light hatch, drawn without the pattern, is whatever
// colour happened to be set last.
//
// So both are drawn. A soft mask is rendered to its own canvas and its
// luminosity folded into the clip, which is exactly what a clip already
// is: a coverage per pixel. A tiling pattern is its cell run again and
// again across the area it fills, clipped to it.

// applySoftMask reads an /SMask from a graphics state dictionary and
// folds it into the clip.
//
// The mask is a form drawn on its own, and how much of it shows through
// is either how bright it came out or how opaque it was. Either way the
// answer is one number per pixel, which is what a clip holds.
func (rn *renderer) applySoftMask(gs *renderState, v any) {
	switch t := rn.r.resolve(v).(type) {
	case Name:
		if t == "None" {
			gs.softMask = nil
			gs.clip = gs.baseClip
		}
		return
	case Dict:
		group, ok := rn.r.resolve(t["G"]).(*rawStream)
		if !ok {
			return
		}
		luminosity := rn.r.resolve(t["S"]) != Name("Alpha")
		var tr pdfFunction
		if trObj, has := t["TR"]; has {
			if n, ok := rn.r.resolve(trObj).(Name); !ok || n != "Identity" {
				tr = loadFunction(rn.r, trObj)
			}
		}
		var bc []float64
		if luminosity {
			bc = floatArray(rn.r, t["BC"])
		}
		mask := rn.renderMaskGroup(group, gs, luminosity, bc, tr)
		if mask == nil {
			return
		}
		gs.softMask = mask
		gs.clip = combineMasks(gs.baseClip, mask)
	}
}

// renderMaskGroup draws the mask's form to a canvas of its own and
// returns what it says about every pixel.
func (rn *renderer) renderMaskGroup(group *rawStream, gs *renderState,
	luminosity bool, bc []float64, tr pdfFunction) *clipMask {
	if rn.maskDepth >= 4 {
		return nil // a mask that masks itself is not worth chasing
	}
	// A soft mask is drawn on a page-sized canvas of its own: inside a
	// pattern cell that is paid for per cell.
	if !rn.chargePattern(2 * rn.w * rn.h) {
		return nil
	}
	content, err := rn.r.decodeStream(group.dict, group.data)
	if err != nil {
		return nil
	}
	// A luminosity mask starts black (or /BC when provided), since anything
	// the group does not paint contributes nothing; an alpha mask starts clear.
	canvas := newCanvas(rn.w, rn.h, luminosity)
	if luminosity && len(bc) > 0 {
		var cs *colorSpace
		if grp, ok := rn.r.resolve(group.dict["Group"]).(Dict); ok {
			cs = rn.readSpace(grp["CS"], 0)
		}
		rgb := cs.toRGB(bc, [3]float64{0, 0, 0})
		br := uint8(clamp01(rgb[0])*255 + 0.5)
		bg := uint8(clamp01(rgb[1])*255 + 0.5)
		bb := uint8(clamp01(rgb[2])*255 + 0.5)
		for i := 0; i < len(canvas.Pix); i += 4 {
			canvas.Pix[i], canvas.Pix[i+1], canvas.Pix[i+2], canvas.Pix[i+3] = br, bg, bb, 0xFF
		}
	}
	// The mask shares the page's limits and memos: a form or pattern it
	// draws counts against the same budgets, recursion through it is
	// still seen, and a pattern in it is placed in the page's space.
	sub := &renderer{
		r: rn.r, w: rn.w, h: rn.h, opts: rn.opts,
		dst:             canvas,
		baseCTM:         rn.baseCTM,
		pageRotate:      rn.pageRotate,
		dpiScale:        rn.dpiScale,
		maskDepth:       rn.maskDepth + 1,
		patternDepth:    rn.patternDepth,
		activePatterns:  rn.activePatterns,
		activeForms:     rn.activeForms,
		activeType3:     rn.activeType3,
		patternBudget:   rn.patternBudget,
		subRunBudget:    rn.subRunBudget,
		nestedRunBudget: rn.nestedRunBudget,
		patternCells:    rn.patternCells,
		gsLoaded:        rn.gsLoaded,
		htThresholds:    rn.htThresholds,
		iccCache:        rn.iccCache,
		csCache:         rn.csCache,
		ocHiddenMemo:    rn.ocHiddenMemo,
		ocVEMemo:        rn.ocVEMemo,
		oiGray:          rn.oiGray,
		oiRGB:           rn.oiRGB,
		oiCMYK:          rn.oiCMYK,
		hidden:          rn.hidden,
		text:            textRenderer{fonts: rn.text.fonts, type3: rn.text.type3, info: rn.text.info},
		imagesMissing:   rn.imagesMissing,
	}
	inner := gs.ctm
	if m := floatArray(rn.r, group.dict["Matrix"]); len(m) == 6 {
		inner = matrix{m[0], m[1], m[2], m[3], m[4], m[5]}.mul(gs.ctm)
	}
	st := newRenderState()
	st.ctm = inner
	// The mask is a form, and a form is clipped to its box: outside it
	// the mask is its backdrop (§11.6.5.2), not whatever the form drew
	// past its edge.
	if bb := floatArray(rn.r, group.dict["BBox"]); len(bb) == 4 {
		st.baseClip = sub.intersectClip(nil, boxPath(bb, inner), false)
		st.clip = st.baseClip
	}
	sub.run(content, group.dict["Resources"], inner, st, rn.maskDepth+1)

	out := fullMask(rn.w, rn.h, make([]float32, rn.w*rn.h))
	pix := sub.dst.Pix
	for i, j := 0, 0; j < len(out.a); i, j = i+4, j+1 {
		var v float64
		if luminosity {
			// Rec. 601 luminance, which is what a viewer uses.
			lum := (0.299*float64(pix[i]) + 0.587*float64(pix[i+1]) +
				0.114*float64(pix[i+2])) / 255
			// An unpainted pixel of a luminosity mask is black, and black
			// hides; the alpha channel says which those were.
			v = lum * float64(pix[i+3]) / 255
		} else {
			v = float64(pix[i+3]) / 255
		}
		if tr != nil {
			v = clamp01(evalScalarFunction(tr, v))
		}
		out.a[j] = float32(v)
	}
	return out
}

// combineMasks multiplies a clip by a mask, either of which may be
// absent.
func combineMasks(clip, mask *clipMask) *clipMask {
	if mask == nil {
		return clip
	}
	if clip == nil {
		return mask
	}
	box := clip.box.Intersect(mask.box)
	out := &clipMask{w: clip.w, h: clip.h, box: box}
	if clip.one && mask.one {
		out.one = true
		return out
	}
	out.a = make([]float32, box.Dx()*box.Dy())
	i := 0
	for y := box.Min.Y; y < box.Max.Y; y++ {
		for x := box.Min.X; x < box.Max.X; x++ {
			out.a[i] = clip.raw(x, y) * mask.raw(x, y)
			i++
		}
	}
	return out
}

// fillWithPattern paints a path with a tiling pattern: the pattern's cell
// run again and again over the area, clipped to it.
//
// The alternative is to paint the area in whatever colour was set last,
// which for a light hatch over white can be solid black.
func (rn *renderer) fillWithPattern(path *rasterPath, gs *renderState,
	evenOdd bool, res Dict, name Name, patRGB [3]float64, patNone bool) bool {
	patterns, ok := rn.r.resolve(res["Pattern"]).(Dict)
	if !ok {
		return false
	}
	stm, ok := rn.r.resolve(patterns[name]).(*rawStream)
	if !ok {
		// A shading pattern has no stream: paint the shading through the
		// path instead.
		if d, ok := rn.r.resolve(patterns[name]).(Dict); ok {
			return rn.fillWithShadingPattern(path, gs, evenOdd, d)
		}
		return false
	}
	if kind, _ := toInt(rn.r.resolve(stm.dict["PatternType"])); kind != 1 {
		return false
	}
	paintType, _ := toInt(rn.r.resolve(stm.dict["PaintType"]))
	uncolored := paintType == 2
	if uncolored && patNone {
		// ISO 32000-1 §8.6.6.4 / §8.7.3.3: an uncoloured pattern over a /None
		// colour space paints nothing at all.
		return true
	}
	if rn.patternDepth >= maxFormDepth || rn.activePatterns[stm] {
		return false
	}
	// Only the part of the path the clip lets through can show, and only
	// that part is worth tiling.
	area := fillBox(path, rn.w, rn.h).Intersect(rn.paintLimit(gs.clip))
	if area.Empty() {
		return true // nothing of it is visible
	}
	content, err := rn.r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return false
	}
	xstep, _ := toFloat(rn.r.resolve(stm.dict["XStep"]))
	ystep, _ := toFloat(rn.r.resolve(stm.dict["YStep"]))
	bbox := floatArray(rn.r, stm.dict["BBox"])
	if len(bbox) != 4 || !allFinite(bbox) {
		return false
	}
	if bbox[0] > bbox[2] {
		bbox[0], bbox[2] = bbox[2], bbox[0]
	}
	if bbox[1] > bbox[3] {
		bbox[1], bbox[3] = bbox[3], bbox[1]
	}
	if xstep == 0 {
		xstep = bbox[2] - bbox[0]
	}
	if ystep == 0 {
		ystep = bbox[3] - bbox[1]
	}
	// Cells are placed every step along each axis; which way the step
	// points does not change where they land.
	xstep, ystep = math.Abs(xstep), math.Abs(ystep)
	if xstep == 0 || ystep == 0 || !isFinite(xstep) || !isFinite(ystep) {
		return false
	}

	// A pattern is placed in the space the page was in when the content
	// stream began, not the space in force where it is used.
	base := rn.baseCTM
	if m := floatArray(rn.r, stm.dict["Matrix"]); len(m) == 6 {
		base = matrix{m[0], m[1], m[2], m[3], m[4], m[5]}.mul(base)
	}
	inv, ok := invert(base)
	if !ok {
		return false
	}

	// Only the cells whose box reaches the visible area are worth drawing.
	areaPx := area.Dx() * area.Dy()
	lo, hi, ok := patternCellRange(inv, area, bbox, xstep, ystep, areaPx+4096)
	if !ok {
		return false // cells finer than the pixels they land on; the caller falls back
	}
	nCells := (hi[0] - lo[0] + 1) * (hi[1] - lo[1] + 1)
	// Running a cell's content costs something however little it paints:
	// the instructions are read again every time.
	cellCost := 64 + len(content)/16

	// A top-level pattern fill opens its own work budget, sized to what
	// it legitimately needs: its cells, and each painting operation in
	// them (and in the forms and patterns they use) covering the area
	// once. Every cell is clipped to its box, so an ordinary pattern
	// spends about that and never runs out; only cells that overlap one
	// another many times over, or nest such cells, do. Everything drawn
	// in its cells, nested patterns included, spends from it, and one fill
	// running out never touches the next fill on the page.
	if rn.patternDepth == 0 {
		weight := rn.patternWeight(content, stm.dict["Resources"], 0, map[*rawStream]bool{stm: true})
		b := patternWorkPerPixel*areaPx*(1+weight) + nCells*cellCost
		if b < patternWorkFloor {
			b = patternWorkFloor
		}
		prev := rn.patternBudget
		rn.patternBudget = &b
		defer func() { rn.patternBudget = prev }()
	} else if !rn.chargePattern(areaPx) {
		return true // the enclosing fill's budget is spent: draw no more
	}

	clip := combineMasks(gs.clip, rn.pathMaskIn(path, evenOdd, area))
	sub := newRenderState()
	sub.clip = clip
	sub.baseClip = clip
	sub.fillAlpha, sub.strokeAlpha = gs.fillAlpha, gs.strokeAlpha
	if uncolored {
		sub.fill = patRGB
		sub.stroke = patRGB
	}
	if rn.activePatterns == nil {
		rn.activePatterns = make(map[*rawStream]bool)
	}
	rn.activePatterns[stm] = true
	rn.patternDepth++
	prevIgnore := rn.ignoreColor
	if uncolored {
		rn.ignoreColor = true
	}
	defer func() {
		rn.ignoreColor = prevIgnore
		rn.patternDepth--
		delete(rn.activePatterns, stm)
	}()
	// A pattern used inside another pattern's cell multiplies the cells of
	// the two; however its fill's budget stands, the page draws at most
	// maxPatternCells such cells.
	nested := rn.patternDepth > 1
	if nested && rn.patternCells == nil {
		n := 0
		rn.patternCells = &n
	}
	for iy := lo[1]; iy <= hi[1]; iy++ {
		for ix := lo[0]; ix <= hi[0]; ix++ {
			cell := matrix{1, 0, 0, 1, float64(ix) * xstep, float64(iy) * ystep}.mul(base)
			// ISO 32000-1 §8.7.3.3: the cell is clipped to its bounding
			// box. Outside the area that box covers nothing of the cell
			// can show.
			cellBox := boxPath(bbox, cell)
			reach := fillBox(cellBox, rn.w, rn.h).Intersect(area)
			if reach.Empty() {
				continue
			}
			if !rn.chargePattern(cellCost + reach.Dx()*reach.Dy()) {
				return true
			}
			if nested {
				if *rn.patternCells >= maxPatternCells {
					return true // the page has drawn all the nested cells it may
				}
				*rn.patternCells++
			}
			st := sub
			st.ctm = cell
			st.baseClip = rn.intersectClip(sub.baseClip, cellBox, false)
			st.clip = st.baseClip
			rn.run(content, stm.dict["Resources"], cell, st, rn.patternDepth)
		}
	}
	return true
}

// fillWithShadingPattern paints a shading through a path.
func (rn *renderer) fillWithShadingPattern(path *rasterPath, gs *renderState,
	evenOdd bool, d Dict) bool {
	sh := rn.r.resolve(d["Shading"])
	if sh == nil {
		return false
	}
	clip := combineMasks(gs.clip, rn.pathMaskIn(path, evenOdd, rn.paintLimit(gs.clip)))
	st := *gs
	st.clip = clip
	if m := floatArray(rn.r, d["Matrix"]); len(m) == 6 {
		st.ctm = matrix{m[0], m[1], m[2], m[3], m[4], m[5]}.mul(rn.baseCTM)
	}
	rn.shadeDict(sh, &st, true)
	return true
}

// pathMaskIn turns a path into the coverage it covers inside limit, for
// use as a clip. Outside limit the mask covers nothing, which is what a
// clip already lets through there when limit is that clip's box.
func (rn *renderer) pathMaskIn(path *rasterPath, evenOdd bool, limit image.Rectangle) *clipMask {
	box := fillBox(path, rn.w, rn.h).Intersect(limit)
	m := &clipMask{w: rn.w, h: rn.h, box: box, a: make([]float32, box.Dx()*box.Dy())}
	if box.Empty() {
		return m
	}
	rn.chargePattern(box.Dx() * box.Dy())
	fillPathIn(path, rn.w, rn.h, box, evenOdd, func(y, x0, x1 int, cov []float64) {
		row := (y-box.Min.Y)*box.Dx() - box.Min.X
		for x := x0; x < x1; x++ {
			c := cov[x]
			if c <= 0 {
				continue
			}
			if c > 1 {
				c = 1
			}
			m.a[row+x] = float32(c)
		}
	})
	return m
}

// patternRange returns which cells of a pattern can reach a box on the
// page, in the pattern's own space. Returns an empty range (hi < lo) when
// coordinates are non-finite or overflow safe integer bounds.
func patternRange(inv matrix, minX, minY, maxX, maxY, xstep, ystep float64) (lo, hi [2]int) {
	if math.IsNaN(xstep) || math.IsInf(xstep, 0) || xstep == 0 ||
		math.IsNaN(ystep) || math.IsInf(ystep, 0) || ystep == 0 {
		return [2]int{1, 1}, [2]int{0, 0}
	}
	xstep = math.Abs(xstep)
	ystep = math.Abs(ystep)
	first := true
	var x0, y0, x1, y1 float64
	for _, c := range [][2]float64{{minX, minY}, {maxX, minY}, {minX, maxY}, {maxX, maxY}} {
		ux, uy := inv.apply(c[0], c[1])
		if math.IsNaN(ux) || math.IsInf(ux, 0) || math.IsNaN(uy) || math.IsInf(uy, 0) {
			return [2]int{1, 1}, [2]int{0, 0}
		}
		if first {
			x0, y0, x1, y1, first = ux, uy, ux, uy, false
			continue
		}
		x0, x1 = minF(x0, ux), maxF(x1, ux)
		y0, y1 = minF(y0, uy), maxF(y1, uy)
	}
	fx0, fx1 := math.Floor(x0/xstep)-1, math.Ceil(x1/xstep)+1
	fy0, fy1 := math.Floor(y0/ystep)-1, math.Ceil(y1/ystep)+1
	const maxCoord = 1e12
	for _, f := range []float64{fx0, fx1, fy0, fy1} {
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) > maxCoord {
			return [2]int{1, 1}, [2]int{0, 0}
		}
	}
	return [2]int{int(fx0), int(fy0)}, [2]int{int(fx1), int(fy1)}
}

// patternCellRange returns which cells of a pattern have a box that can
// reach area on the page, in the pattern's own space. It reports false
// when there are more than maxCells of them, which only cells smaller
// than the pixels they land on (or a box far larger than its step) make.
func patternCellRange(inv matrix, area image.Rectangle, bbox []float64,
	xstep, ystep float64, maxCells int) (lo, hi [2]int, ok bool) {
	first := true
	var x0, y0, x1, y1 float64
	for _, c := range [][2]float64{
		{float64(area.Min.X), float64(area.Min.Y)}, {float64(area.Max.X), float64(area.Min.Y)},
		{float64(area.Min.X), float64(area.Max.Y)}, {float64(area.Max.X), float64(area.Max.Y)}} {
		ux, uy := inv.apply(c[0], c[1])
		if first {
			x0, y0, x1, y1, first = ux, uy, ux, uy, false
			continue
		}
		x0, x1 = minF(x0, ux), maxF(x1, ux)
		y0, y1 = minF(y0, uy), maxF(y1, uy)
	}
	// Cell (i, j) covers [i*xstep+bbox[0], i*xstep+bbox[2]] across, and
	// likewise up; one more cell each way absorbs rounding.
	fx0 := math.Floor((x0-bbox[2])/xstep) - 1
	fx1 := math.Ceil((x1-bbox[0])/xstep) + 1
	fy0 := math.Floor((y0-bbox[3])/ystep) - 1
	fy1 := math.Ceil((y1-bbox[1])/ystep) + 1
	nx, ny := fx1-fx0+1, fy1-fy0+1
	if !(nx >= 1 && ny >= 1) || nx*ny > float64(maxCells) {
		return lo, hi, false
	}
	return [2]int{int(fx0), int(fy0)}, [2]int{int(fx1), int(fy1)}, true
}

// patternWeight counts the painting operations a pattern cell performs:
// those in its content and, once each, those in the forms and patterns
// its resources hold. It is what a cell legitimately costs per pixel of
// the area it tiles.
func (rn *renderer) patternWeight(content []byte, res any, depth int, seen map[*rawStream]bool) int {
	const maxWeight = 1 << 16
	n := 0
	for _, tok := range tokenizeContent(content) {
		op, ok := tok.val.(opKeyword)
		if !ok {
			continue
		}
		switch string(op) {
		case "f", "F", "f*", "S", "s", "B", "B*", "b", "b*", "sh", "Do",
			"Tj", "TJ", "'", "\"", "EI", "W", "W*":
			n++
		}
	}
	d, _ := rn.r.resolve(res).(Dict)
	if depth >= 4 || d == nil {
		return min(n, maxWeight)
	}
	for _, key := range []Name{"XObject", "Pattern"} {
		sub, _ := rn.r.resolve(d[key]).(Dict)
		for _, v := range sub {
			if n >= maxWeight || len(seen) >= 256 {
				return min(n, maxWeight)
			}
			stm, ok := rn.r.resolve(v).(*rawStream)
			if !ok || seen[stm] {
				continue
			}
			seen[stm] = true
			if key == "XObject" && rn.r.resolve(stm.dict["Subtype"]) != Name("Form") {
				continue
			}
			data, err := rn.r.decodeStream(stm.dict, stm.data)
			if err != nil {
				continue
			}
			n += rn.patternWeight(data, stm.dict["Resources"], depth+1, seen)
		}
	}
	return min(n, maxWeight)
}
