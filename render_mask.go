package gopdf

import "image"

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
	sub := &renderer{
		r: rn.r, w: rn.w, h: rn.h, opts: rn.opts,
		dst:            canvas,
		maskDepth:      rn.maskDepth + 1,
		patternDepth:   rn.patternDepth,
		activePatterns: rn.activePatterns,
		patternBudget:  rn.patternBudget,
	}
	inner := gs.ctm
	if m := floatArray(rn.r, group.dict["Matrix"]); len(m) == 6 {
		inner = matrix{m[0], m[1], m[2], m[3], m[4], m[5]}.mul(gs.ctm)
	}
	st := newRenderState()
	st.ctm = inner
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
	// A top-level pattern fill opens its own work budget, scaled to the
	// area it covers; everything drawn in its cells, nested patterns
	// included, spends from that. One fill running out never touches the
	// next fill on the page.
	if rn.patternDepth == 0 {
		b := patternWorkPerPixel * area.Dx() * area.Dy()
		if b < patternWorkFloor {
			b = patternWorkFloor
		}
		prev := rn.patternBudget
		rn.patternBudget = &b
		defer func() { rn.patternBudget = prev }()
	} else if !rn.chargePattern(area.Dx() * area.Dy()) {
		return true // the enclosing fill's budget is spent: draw no more
	}
	content, err := rn.r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return false
	}
	xstep, _ := toFloat(rn.r.resolve(stm.dict["XStep"]))
	ystep, _ := toFloat(rn.r.resolve(stm.dict["YStep"]))
	bbox := floatArray(rn.r, stm.dict["BBox"])
	if len(bbox) != 4 {
		return false
	}
	if xstep == 0 {
		xstep = bbox[2] - bbox[0]
	}
	if ystep == 0 {
		ystep = bbox[3] - bbox[1]
	}
	if xstep == 0 || ystep == 0 {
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

	// Only the cells that fall inside the visible area are worth drawing.
	lo, hi := patternRange(inv, float64(area.Min.X), float64(area.Min.Y),
		float64(area.Max.X), float64(area.Max.Y), xstep, ystep)
	const maxCells = 4096
	nx := hi[0] - lo[0] + 1
	ny := hi[1] - lo[1] + 1
	if nx <= 0 || ny <= 0 || nx > maxCells || ny > maxCells || nx*ny > maxCells {
		return false // too fine to tile pixel by pixel; the caller falls back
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
	// Running a cell's content costs something however little it paints:
	// the instructions are read again every time.
	cellCost := 64 + len(content)/16
	for iy := lo[1]; iy <= hi[1]; iy++ {
		for ix := lo[0]; ix <= hi[0]; ix++ {
			if !rn.chargePattern(cellCost) {
				return true
			}
			cell := matrix{1, 0, 0, 1, float64(ix) * xstep, float64(iy) * ystep}.mul(base)
			st := sub
			st.ctm = cell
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
// page, in the pattern's own space.
func patternRange(inv matrix, minX, minY, maxX, maxY, xstep, ystep float64) (lo, hi [2]int) {
	first := true
	var x0, y0, x1, y1 float64
	for _, c := range [][2]float64{{minX, minY}, {maxX, minY}, {minX, maxY}, {maxX, maxY}} {
		ux, uy := inv.apply(c[0], c[1])
		if first {
			x0, y0, x1, y1, first = ux, uy, ux, uy, false
			continue
		}
		x0, x1 = minF(x0, ux), maxF(x1, ux)
		y0, y1 = minF(y0, uy), maxF(y1, uy)
	}
	return [2]int{int(x0/xstep) - 1, int(y0/ystep) - 1},
		[2]int{int(x1/xstep) + 1, int(y1/ystep) + 1}
}
