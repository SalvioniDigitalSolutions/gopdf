package gopdf

import "image"

// Transparency groups.
//
// A group is a set of drawing operations composited as one thing rather
// than one at a time. Most of the time that makes no difference and
// drawing straight onto the page gives the same picture. Two flags make
// it matter.
//
// An isolated group starts from nothing rather than from what is already
// on the page. Its own overlaps are resolved among themselves and only
// the result reaches the page, so a Multiply inside it multiplies with
// the group's own contents and not with the page beneath — and a group
// meant to darken only itself does not darken the whole document.
//
// A knockout group lets each operation cover the ones before it rather
// than blend with them, which is how a diagram of overlapping shapes
// keeps its shapes opaque to one another while the group as a whole is
// half transparent.
//
// Both are drawn by giving the group a canvas of its own and compositing
// the result. That costs a surface per group, so it is done only when
// one of the flags is set: an ordinary group is drawn straight onto the
// page, which is both faster and identical.

// groupKind says how a form's transparency group has to be drawn.
type groupKind struct {
	isolated bool
	knockout bool
	blendCS  Name // "", "DeviceRGB", "DeviceCMYK", "DeviceGray" (§11.4.3)
}

// needsOwnSurface reports whether the group cannot simply be drawn onto
// the page.
func (g groupKind) needsOwnSurface() bool {
	return g.isolated || g.knockout || g.blendCS == "DeviceCMYK" || g.blendCS == "DeviceGray"
}

// transparencyGroup reads a form's group dictionary.
func (rn *renderer) transparencyGroup(d Dict) (groupKind, bool) {
	grp, ok := rn.r.resolve(d["Group"]).(Dict)
	if !ok || rn.r.resolve(grp["S"]) != Name("Transparency") {
		return groupKind{}, false
	}
	var g groupKind
	g.isolated, _ = rn.r.resolve(grp["I"]).(bool)
	g.knockout, _ = rn.r.resolve(grp["K"]).(bool)
	if cs := grp["CS"]; cs != nil {
		switch t := rn.r.resolve(cs).(type) {
		case Name:
			if t == "DeviceCMYK" || t == "CMYK" {
				g.blendCS = "DeviceCMYK"
			} else if t == "DeviceGray" || t == "G" || t == "CalGray" {
				g.blendCS = "DeviceGray"
			} else if t == "DeviceRGB" || t == "RGB" || t == "CalRGB" {
				g.blendCS = "DeviceRGB"
			}
		case Array:
			if parsed := rn.readSpace(t, 0); parsed != nil {
				switch parsed.components() {
				case 1:
					g.blendCS = "DeviceGray"
				case 4:
					g.blendCS = "DeviceCMYK"
				default:
					g.blendCS = "DeviceRGB"
				}
			}
		}
	}
	return g, true
}

// drawGroup renders a form onto a surface of its own and composites the
// result onto the page.
//
// The group's alpha is applied once, to the composite, rather than to
// every operation inside it. That is the visible difference: two
// overlapping shapes in a half-transparent group show the page through
// the pair of them, not through each in turn with a darker seam where
// they cross.
func (rn *renderer) drawGroup(content []byte, resources any, inner matrix,
	gs renderState, depth int, kind groupKind, bboxPath *rasterPath) {

	if rn.groupDepth >= 6 {
		// A group inside a group inside a group is real; a hundred of
		// them is a file trying to make a renderer allocate for ever.
		st := gs
		if st.softMask != nil {
			st.baseClip = combineMasks(st.baseClip, st.softMask)
			st.softMask = nil
			st.clip = st.baseClip
		}
		if bboxPath != nil {
			st.baseClip = rn.intersectClip(st.baseClip, bboxPath, false)
			st.clip = st.baseClip
		}
		rn.run(content, resources, inner, st, depth+1)
		return
	}
	// A group draws on a surface of its own and composites it back. Only
	// the part of the page its clip and box let through can show, so the
	// surface covers only that: a small group inside a pattern cell costs
	// its cell, not the page, and is paid for per cell.
	area := rn.paintLimit(gs.clip)
	if bboxPath != nil {
		area = area.Intersect(fillBox(bboxPath, rn.w, rn.h))
	}
	if area.Empty() {
		return
	}
	if !rn.chargePattern(2 * area.Dx() * area.Dy()) {
		return
	}
	sub := &renderer{
		r: rn.r, w: rn.w, h: rn.h, opts: rn.opts,
		// An isolated group starts from nothing. A knockout group that
		// is not isolated starts from the page, which is what it knocks
		// out of; the copy is what lets each operation cover the last.
		dst:             rn.groupCanvas(kind, area),
		baseCTM:         rn.baseCTM,
		maskDepth:       rn.maskDepth,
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
		groupDepth:      rn.groupDepth + 1,
		blendSpace:      kind.blendCS,
		oiGray:          rn.oiGray,
		oiRGB:           rn.oiRGB,
		oiCMYK:          rn.oiCMYK,
		hidden:          rn.hidden,
		text:            textRenderer{fonts: rn.text.fonts, type3: rn.text.type3, info: rn.text.info},
		imagesMissing:   rn.imagesMissing,
	}
	if !kind.isolated {
		sub.groupShape = make([]float32, area.Dx()*area.Dy())
	}
	// ISO 32000-1 §11.6.6: inside a transparency group, the blend mode starts
	// at Normal, stroking/nonstroking alpha constants start at 1.0, and the
	// soft mask starts at None. Caller blend mode, alpha, geometric clip, and
	// soft mask apply once when compositing the finished group onto the backdrop.
	st := gs
	st.fillAlpha, st.strokeAlpha = 1, 1
	st.mode = blendNormal
	st.softMask = nil
	st.baseClip = nil
	if gs.clip != nil {
		// Restrict interior rasterization to the integer bounding box of the
		// caller's clip without double-applying anti-aliased clip edges or
		// soft masks.
		lim := rn.paintLimit(gs.clip)
		st.baseClip = &clipMask{w: rn.w, h: rn.h, box: lim, one: true}
	}
	if bboxPath != nil {
		st.baseClip = sub.intersectClip(st.baseClip, bboxPath, false)
	}
	st.clip = st.baseClip
	if kind.knockout {
		// The backdrop is frozen: everything the group draws composites
		// against this copy, so the last shape covers the first instead
		// of showing through it.
		base := image.NewNRGBA(sub.dst.Rect)
		copy(base.Pix, sub.dst.Pix)
		sub.knockoutBase = base
	}
	sub.run(content, resources, inner, st, depth+1)

	rn.text.drawn += sub.text.drawn
	rn.text.missing += sub.text.missing
	rn.compositeGroup(sub.dst, sub.groupShape, gs, kind)
}

// groupCanvas is the surface a group draws on, covering area of the page.
func (rn *renderer) groupCanvas(kind groupKind, area image.Rectangle) *image.NRGBA {
	m := image.NewNRGBA(area)
	if kind.isolated {
		return m
	}
	// A non-isolated group sees the page it sits on: the backdrop is
	// copied in so that what it blends with is what is there.
	area = area.Intersect(rn.dst.Rect)
	for y := area.Min.Y; y < area.Max.Y; y++ {
		n := area.Dx() * 4
		copy(m.Pix[m.PixOffset(area.Min.X, y):][:n], rn.dst.Pix[rn.dst.PixOffset(area.Min.X, y):][:n])
	}
	return m
}

// shapeIndex is where the pixel at x, y of the surface is held in the
// group's shape, which covers the same part of the page as the surface.
func shapeIndex(r image.Rectangle, x, y int) int {
	return (y-r.Min.Y)*r.Dx() + (x - r.Min.X)
}

// compositeGroup puts a finished group onto the page, applying ISO 32000-1
// §11.4.4 backdrop removal for non-isolated groups.
func (rn *renderer) compositeGroup(src *image.NRGBA, groupShape []float32, gs renderState, kind groupKind) {
	alpha := gs.fillAlpha
	if alpha <= 0 && (rn.knockoutBase == nil || gs.alphaIsShape) {
		return
	}
	lim := rn.paintLimit(gs.clip).Intersect(src.Rect)
	if lim.Empty() {
		return
	}
	for y := lim.Min.Y; y < lim.Max.Y; y++ {
		for x := lim.Min.X; x < lim.Max.X; x++ {
			i := src.PixOffset(x, y)
			if kind.isolated {
				sa := float64(src.Pix[i+3]) / 255
				if sa <= 0 {
					continue
				}
				f, q := rn.shapeOpacity(sa, alpha, gs.clip, gs.softMask, gs.alphaIsShape, x, y)
				if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
					continue
				}
				rn.blended(x, y, src.Pix[i], src.Pix[i+1], src.Pix[i+2], f, q, gs.mode)
				continue
			}
			// Non-isolated group (ISO 32000-1 §11.4.4): remove initial backdrop C_0
			// from accumulated canvas C_n using net group alpha a_g.
			ag := float64(groupShape[shapeIndex(src.Rect, x, y)])
			if ag <= 1e-6 {
				continue
			}
			j := rn.dst.PixOffset(x, y)
			a0 := float64(rn.dst.Pix[j+3]) / 255
			factor := a0/ag - a0
			unback := func(cn, c0 uint8) uint8 {
				v := float64(cn) + (float64(cn)-float64(c0))*factor
				if v < 0 {
					v = 0
				} else if v > 255 {
					v = 255
				}
				return uint8(v + 0.5)
			}
			r := unback(src.Pix[i], rn.dst.Pix[j])
			g := unback(src.Pix[i+1], rn.dst.Pix[j+1])
			b := unback(src.Pix[i+2], rn.dst.Pix[j+2])
			f, q := rn.shapeOpacity(ag, alpha, gs.clip, gs.softMask, gs.alphaIsShape, x, y)
			if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
				continue
			}
			rn.blended(x, y, r, g, b, f, q, gs.mode)
		}
	}
}
