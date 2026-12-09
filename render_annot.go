package gopdf

import "math"

// Drawing annotations.
//
// Much of what a reader sees on a page is not in the page's content
// stream at all. A filled form field, a signature block, a stamp, a
// highlight, a sticky note — each is an annotation carrying its own
// appearance stream, and the page says only where to put it.
//
// So a render that draws the content and stops is not a picture of the
// page; it is a picture of the page with the form empty. The appearances
// are drawn the way the specification says to place them: the stream's
// bounding box is transformed by its matrix, and the box that results is
// fitted to the rectangle the annotation occupies.

// drawAnnotations paints the appearance of every annotation on a page.
func (rn *renderer) drawAnnotations(page Dict, base matrix, depth int) {
	annots, ok := rn.r.resolve(page["Annots"]).(Array)
	if !ok {
		return
	}
	for _, entry := range annots {
		a, ok := rn.r.resolve(entry).(Dict)
		if !ok {
			continue
		}
		if rn.annotationSkipped(a) || rn.layerHidden(a["OC"]) {
			continue
		}
		rect := floatArray(rn.r, a["Rect"])
		if len(rect) != 4 {
			continue
		}
		normalizeRect(rect)
		stm := rn.appearanceStream(a)
		if stm == nil {
			rn.drawFallbackAnnotation(a, rect, base)
			continue
		}
		content, err := rn.r.decodeStream(stm.dict, stm.data)
		if err != nil {
			continue
		}
		m, ok := appearanceMatrix(rn.r, stm.dict, rect)
		if !ok {
			continue
		}
		gs := newRenderState()
		gs.ctm = m.mul(base)
		// The bounding box clips the appearance, which is what keeps a
		// stamp inside its own frame.
		if bb := floatArray(rn.r, stm.dict["BBox"]); len(bb) == 4 {
			gs.baseClip = rn.intersectClip(nil, boxPath(bb, gs.ctm), false)
			gs.clip = gs.baseClip
		}
		rn.run(content, stm.dict["Resources"], gs.ctm, gs, depth+1)
	}
}

// annotationSkipped reports the annotations that are never drawn: the
// ones marked hidden, the ones marked not for the screen, and the popup
// windows that only open when a note is clicked.
func (rn *renderer) annotationSkipped(a Dict) bool {
	if rn.r.resolve(a["Subtype"]) == Name("Popup") {
		return true
	}
	if rn.r.resolve(a["Subtype"]) == Name("Link") {
		// A link's appearance is its border, which viewers do not paint.
		return true
	}
	flags, _ := toInt(rn.r.resolve(a["F"]))
	const (
		hidden = 1 << 1
		noView = 1 << 5
	)
	return flags&hidden != 0 || flags&noView != 0
}

// appearanceStream picks the appearance to draw.
//
// /AP /N is either a stream or a set of them, one per state — a checkbox
// has an /Off and an /On — and /AS says which state the annotation is
// in. A set with no /AS and exactly one entry is unambiguous enough to
// draw anyway, which is what a viewer does.
func (rn *renderer) appearanceStream(a Dict) *rawStream {
	ap, ok := rn.r.resolve(a["AP"]).(Dict)
	if !ok {
		return nil
	}
	switch n := rn.r.resolve(ap["N"]).(type) {
	case *rawStream:
		return n
	case Dict:
		if as, ok := rn.r.resolve(a["AS"]).(Name); ok {
			stm, _ := rn.r.resolve(n[as]).(*rawStream)
			return stm
		}
		if len(n) == 1 {
			for _, v := range n {
				stm, _ := rn.r.resolve(v).(*rawStream)
				return stm
			}
		}
	}
	return nil
}

// appearanceMatrix works out where an appearance stream goes.
//
// The stream draws in its own space. Its /BBox is transformed by its
// /Matrix, and the box that results — the smallest one containing the
// four corners — is scaled and shifted to fit the annotation's /Rect.
// Skipping this and drawing at the rectangle's corner puts a stamp
// designed at the origin in the wrong place and at the wrong size.
func appearanceMatrix(r *Reader, d Dict, rect []float64) (matrix, bool) {
	form := matrix{1, 0, 0, 1, 0, 0}
	if m := floatArray(r, d["Matrix"]); len(m) == 6 {
		form = matrix{m[0], m[1], m[2], m[3], m[4], m[5]}
	}
	bb := floatArray(r, d["BBox"])
	if len(bb) != 4 {
		// With no bounding box there is nothing to fit; the form's own
		// matrix, placed at the rectangle, is the best available guess.
		return matrix{1, 0, 0, 1, rect[0], rect[1]}.mulLeft(form), true
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, c := range [][2]float64{{bb[0], bb[1]}, {bb[2], bb[1]}, {bb[2], bb[3]}, {bb[0], bb[3]}} {
		x, y := form.apply(c[0], c[1])
		minX, maxX = math.Min(minX, x), math.Max(maxX, x)
		minY, maxY = math.Min(minY, y), math.Max(maxY, y)
	}
	sx, sy := 1.0, 1.0
	if w := maxX - minX; w > 1e-9 {
		sx = (rect[2] - rect[0]) / w
	}
	if h := maxY - minY; h > 1e-9 {
		sy = (rect[3] - rect[1]) / h
	}
	if sx == 0 || sy == 0 {
		return matrix{}, false
	}
	fit := matrix{sx, 0, 0, sy, rect[0] - minX*sx, rect[1] - minY*sy}
	return form.mul(fit), true
}

// mulLeft is m applied after other, for the case where only the order
// reads more clearly that way round.
func (m matrix) mulLeft(other matrix) matrix { return other.mul(m) }

// normalizeRect puts a rectangle's corners in ascending order, which a
// document is not obliged to do.
func normalizeRect(r []float64) {
	if r[0] > r[2] {
		r[0], r[2] = r[2], r[0]
	}
	if r[1] > r[3] {
		r[1], r[3] = r[3], r[1]
	}
}

// boxPath is a rectangle in user space as a device-space path.
func boxPath(bb []float64, m matrix) *rasterPath {
	var p rasterPath
	for i, c := range [][2]float64{{bb[0], bb[1]}, {bb[2], bb[1]}, {bb[2], bb[3]}, {bb[0], bb[3]}} {
		x, y := m.apply(c[0], c[1])
		if i == 0 {
			p.moveTo(point{x, y})
		} else {
			p.lineTo(point{x, y})
		}
	}
	p.close()
	return &p
}

// --- synthesized fallback appearances (ISO 32000-1 §12.5.6) ---

// drawFallbackAnnotation synthesizes a clean visual appearance for markup,
// geometric, ink, redaction, stamp, and free-text annotations that lack an
// /AP /N appearance stream.
func (rn *renderer) drawFallbackAnnotation(a Dict, rect []float64, base matrix) {
	sub, ok := rn.r.resolve(a["Subtype"]).(Name)
	if !ok {
		return
	}
	dev := func(x, y float64) point {
		px, py := base.apply(x, y)
		return point{px, py}
	}

	col, hasC, cTransp := annotColor(rn.r, a["C"])
	ic, hasIC, icTransp := annotColor(rn.r, a["IC"])
	hasFill := hasIC && !icTransp

	switch sub {
	case "Highlight":
		if cTransp {
			return
		}
		if !hasC {
			col = [3]float64{1.0, 0.92, 0.24}
		}
		alpha := annotOpacity(rn.r, a, 0.4)
		if alpha <= 0 {
			return
		}
		for _, q := range annotQuads(rn.r, a, rect) {
			var p rasterPath
			p.moveTo(dev(q.tl[0], q.tl[1]))
			p.lineTo(dev(q.tr[0], q.tr[1]))
			p.lineTo(dev(q.br[0], q.br[1]))
			p.lineTo(dev(q.bl[0], q.bl[1]))
			p.close()
			rn.paint(&p, false, col, alpha, nil, blendMultiply)
		}

	case "Underline", "StrikeOut", "Squiggly":
		if cTransp {
			return
		}
		if !hasC {
			if sub == "Underline" {
				col = [3]float64{0.0, 0.4, 0.8}
			} else {
				col = [3]float64{0.86, 0.2, 0.2}
			}
		}
		alpha := annotOpacity(rn.r, a, 1.0)
		if alpha <= 0 {
			return
		}
		for _, q := range annotQuads(rn.r, a, rect) {
			qh := math.Hypot(q.tl[0]-q.bl[0], q.tl[1]-q.bl[1])
			if qh <= 0 {
				qh = rect[3] - rect[1]
			}
			gs := newRenderState()
			gs.ctm = base
			gs.stroke = col
			gs.strokeAlpha = alpha
			switch sub {
			case "Underline":
				gs.line.width = math.Max(0.8, qh*0.07)
				p0 := lerp2(q.bl, q.tl, 0.08)
				p1 := lerp2(q.br, q.tr, 0.08)
				var p rasterPath
				p.moveTo(dev(p0[0], p0[1]))
				p.lineTo(dev(p1[0], p1[1]))
				rn.stroke(&p, &gs)
			case "StrikeOut":
				gs.line.width = math.Max(0.8, qh*0.07)
				p0 := lerp2(q.bl, q.tl, 0.48)
				p1 := lerp2(q.br, q.tr, 0.48)
				var p rasterPath
				p.moveTo(dev(p0[0], p0[1]))
				p.lineTo(dev(p1[0], p1[1]))
				rn.stroke(&p, &gs)
			case "Squiggly":
				if math.IsNaN(qh) || math.IsInf(qh, 0) {
					continue
				}
				gs.line.width = math.Max(0.7, qh*0.06)
				gs.line.join = 1
				p0 := lerp2(q.bl, q.tl, 0.06)
				p1 := lerp2(q.br, q.tr, 0.06)
				dx, dy := p1[0]-p0[0], p1[1]-p0[1]
				segLen := math.Hypot(dx, dy)
				if math.IsNaN(segLen) || math.IsInf(segLen, 0) || segLen < 1e-3 {
					continue
				}
				ux, uy := (q.tl[0]-q.bl[0])/math.Max(qh, 1e-6), (q.tl[1]-q.bl[1])/math.Max(qh, 1e-6)
				if math.IsNaN(ux) || math.IsInf(ux, 0) || math.IsNaN(uy) || math.IsInf(uy, 0) {
					continue
				}
				amp := math.Max(0.8, math.Min(2.4, qh*0.12))
				step := math.Max(1.5, amp*1.4)
				const maxSteps = 4096
				rawSteps := math.Ceil(segLen / step)
				var steps int
				if math.IsNaN(rawSteps) || math.IsInf(rawSteps, 0) || rawSteps > maxSteps {
					steps = maxSteps
				} else {
					steps = int(rawSteps)
				}
				if steps < 2 {
					steps = 2
				}
				var p rasterPath
				for i := 0; i <= steps; i++ {
					t := float64(i) / float64(steps)
					bx := p0[0] + dx*t
					by := p0[1] + dy*t
					if i%2 == 1 {
						bx += ux * amp
						by += uy * amp
					}
					pt := dev(bx, by)
					if i == 0 {
						p.moveTo(pt)
					} else {
						p.lineTo(pt)
					}
				}
				rn.stroke(&p, &gs)
			}
		}

	case "Square", "Circle":
		alpha := annotOpacity(rn.r, a, 1.0)
		if alpha <= 0 {
			return
		}
		bw, dash, _ := annotBorderStyle(rn.r, a, 1.0)
		drawStroke := !cTransp && bw > 0
		if !hasC {
			col = [3]float64{0, 0, 0}
		}
		inset := 0.0
		if drawStroke {
			inset = bw / 2
		}
		box := annotInsetRect(rn.r, a, rect, inset)
		if box[2] <= box[0] || box[3] <= box[1] {
			return
		}
		var path *rasterPath
		if sub == "Circle" {
			path = ellipsePath(box, base)
		} else {
			path = boxPath(box[:], base)
		}
		if hasFill {
			rn.paint(path, false, ic, alpha, nil, blendNormal)
		}
		if drawStroke {
			gs := newRenderState()
			gs.ctm = base
			gs.stroke = col
			gs.strokeAlpha = alpha
			gs.line.width = bw
			gs.line.dash = dash
			rn.stroke(path, &gs)
		}

	case "Line":
		pts := floatArray(rn.r, a["L"])
		if len(pts) < 4 {
			return
		}
		alpha := annotOpacity(rn.r, a, 1.0)
		if alpha <= 0 {
			return
		}
		bw, dash, _ := annotBorderStyle(rn.r, a, 1.0)
		if cTransp || bw <= 0 {
			return
		}
		if !hasC {
			col = [3]float64{0, 0, 0}
		}
		gs := newRenderState()
		gs.ctm = base
		gs.stroke = col
		gs.strokeAlpha = alpha
		gs.line.width = bw
		gs.line.dash = dash
		var p rasterPath
		p.moveTo(dev(pts[0], pts[1]))
		p.lineTo(dev(pts[2], pts[3]))
		rn.stroke(&p, &gs)

		if le, ok := rn.r.resolve(a["LE"]).(Array); ok && len(le) >= 2 {
			startStyle, _ := rn.r.resolve(le[0]).(Name)
			endStyle, _ := rn.r.resolve(le[1]).(Name)
			rn.drawAnnotLineEnding(startStyle, [2]float64{pts[2], pts[3]}, [2]float64{pts[0], pts[1]}, bw, col, ic, hasFill, alpha, base)
			rn.drawAnnotLineEnding(endStyle, [2]float64{pts[0], pts[1]}, [2]float64{pts[2], pts[3]}, bw, col, ic, hasFill, alpha, base)
		}

	case "Polygon", "PolyLine":
		verts := floatArray(rn.r, a["Vertices"])
		if len(verts) < 4 {
			return
		}
		alpha := annotOpacity(rn.r, a, 1.0)
		if alpha <= 0 {
			return
		}
		bw, dash, _ := annotBorderStyle(rn.r, a, 1.0)
		if !hasC {
			col = [3]float64{0, 0, 0}
		}
		var p rasterPath
		for i := 0; i+1 < len(verts); i += 2 {
			pt := dev(verts[i], verts[i+1])
			if i == 0 {
				p.moveTo(pt)
			} else {
				p.lineTo(pt)
			}
		}
		if sub == "Polygon" {
			p.close()
			if hasFill {
				rn.paint(&p, false, ic, alpha, nil, blendNormal)
			}
		}
		if !cTransp && bw > 0 {
			gs := newRenderState()
			gs.ctm = base
			gs.stroke = col
			gs.strokeAlpha = alpha
			gs.line.width = bw
			gs.line.dash = dash
			gs.line.join = 1
			rn.stroke(&p, &gs)
		}

	case "Ink":
		inkList, ok := rn.r.resolve(a["InkList"]).(Array)
		if !ok || len(inkList) == 0 {
			return
		}
		alpha := annotOpacity(rn.r, a, 1.0)
		if alpha <= 0 {
			return
		}
		bw, dash, _ := annotBorderStyle(rn.r, a, 1.0)
		if cTransp || bw <= 0 {
			return
		}
		if !hasC {
			col = [3]float64{0, 0, 0}
		}
		var p rasterPath
		for _, entry := range inkList {
			coords := floatArray(rn.r, entry)
			if len(coords) < 2 {
				continue
			}
			for i := 0; i+1 < len(coords); i += 2 {
				pt := dev(coords[i], coords[i+1])
				if i == 0 {
					p.moveTo(pt)
				} else {
					p.lineTo(pt)
				}
			}
		}
		if len(p.subs) == 0 {
			return
		}
		gs := newRenderState()
		gs.ctm = base
		gs.stroke = col
		gs.strokeAlpha = alpha
		gs.line.width = bw
		gs.line.dash = dash
		gs.line.cap = 1
		gs.line.join = 1
		rn.stroke(&p, &gs)

	case "Redact":
		alpha := annotOpacity(rn.r, a, 1.0)
		if alpha <= 0 {
			return
		}
		bw, dash, _ := annotBorderStyle(rn.r, a, 1.0)
		// ISO 32000-1 §12.5.6.23: Redact uses /IC for fill and /C for border.
		// If neither is declared, draw the conventional red outline.
		drawStroke := hasC && !cTransp && bw > 0
		if !hasFill && !hasC && !icTransp && !cTransp && bw > 0 {
			col = [3]float64{0.85, 0.1, 0.1}
			drawStroke = true
		}
		for _, q := range annotQuads(rn.r, a, rect) {
			var p rasterPath
			p.moveTo(dev(q.tl[0], q.tl[1]))
			p.lineTo(dev(q.tr[0], q.tr[1]))
			p.lineTo(dev(q.br[0], q.br[1]))
			p.lineTo(dev(q.bl[0], q.bl[1]))
			p.close()
			if hasFill {
				rn.paint(&p, false, ic, alpha, nil, blendNormal)
			}
			if drawStroke {
				gs := newRenderState()
				gs.ctm = base
				gs.stroke = col
				gs.strokeAlpha = alpha
				gs.line.width = bw
				gs.line.dash = dash
				rn.stroke(&p, &gs)
			}
		}

	case "Stamp", "FreeText":
		alpha := annotOpacity(rn.r, a, 1.0)
		if alpha <= 0 {
			return
		}
		w, h := rect[2]-rect[0], rect[3]-rect[1]
		if w <= 0 || h <= 0 {
			return
		}
		defWidth := 1.0
		if sub == "Stamp" {
			defWidth = math.Max(1.5, math.Min(3.0, math.Min(w, h)*0.06))
		}
		bw, dash, _ := annotBorderStyle(rn.r, a, defWidth)

		var tintCol, borderCol [3]float64
		tintAlpha := 0.0
		drawBorder := bw > 0
		if hasC && !cTransp {
			tintCol = col
			borderCol = col
			if sub == "Stamp" {
				tintAlpha = alpha * 0.16
			} else {
				tintAlpha = alpha * 0.22
				// Ensure a very bright FreeText /C background still has a visible border.
				if lum(borderCol) > 0.85 {
					borderCol = [3]float64{borderCol[0] * 0.45, borderCol[1] * 0.45, borderCol[2] * 0.45}
				}
			}
		} else if cTransp {
			if sub == "Stamp" {
				return
			}
			borderCol = [3]float64{0.25, 0.25, 0.25}
		} else {
			if sub == "Stamp" {
				tintCol = [3]float64{0.78, 0.14, 0.14}
				borderCol = tintCol
				tintAlpha = alpha * 0.16
			} else {
				tintCol = [3]float64{0.96, 0.96, 0.88}
				borderCol = [3]float64{0.3, 0.3, 0.3}
				tintAlpha = alpha * 0.35
			}
		}

		inset := 0.0
		if drawBorder {
			inset = bw / 2
		}
		box := annotInsetRect(rn.r, a, rect, inset)
		if box[2] <= box[0] || box[3] <= box[1] {
			return
		}
		path := boxPath(box[:], base)
		if tintAlpha > 0 {
			rn.paint(path, false, tintCol, tintAlpha, nil, blendNormal)
		}
		if drawBorder {
			gs := newRenderState()
			gs.ctm = base
			gs.stroke = borderCol
			gs.strokeAlpha = alpha
			gs.line.width = bw
			gs.line.dash = dash
			rn.stroke(path, &gs)
		}
	}
}

// annotColor parses an annotation /C or /IC colour array (0, 1, 3, or 4
// numbers in [0, 1]). An empty array means explicitly transparent.
func annotColor(r *Reader, v any) (rgb [3]float64, present, transparent bool) {
	if v == nil {
		return [3]float64{}, false, false
	}
	arr, ok := r.resolve(v).(Array)
	if !ok {
		return [3]float64{}, false, false
	}
	if len(arr) == 0 {
		return [3]float64{}, true, true
	}
	vals := make([]float64, 0, len(arr))
	for _, e := range arr {
		f, ok := toFloat(r.resolve(e))
		if !ok {
			return [3]float64{}, false, false
		}
		vals = append(vals, clamp01(f))
	}
	switch len(vals) {
	case 1:
		return grayRGB(vals[0]), true, false
	case 3:
		return [3]float64{vals[0], vals[1], vals[2]}, true, false
	case 4:
		return cmykRGB(vals[0], vals[1], vals[2], vals[3]), true, false
	}
	return [3]float64{}, false, false
}

func annotOpacity(r *Reader, a Dict, def float64) float64 {
	if v, ok := toFloat(r.resolve(a["CA"])); ok {
		return clamp01(v)
	}
	return def
}

// annotBorderStyle reads border width and optional dash array from /BS or /Border.
func annotBorderStyle(r *Reader, a Dict, defWidth float64) (width float64, dash []float64, hasExplicit bool) {
	width = defWidth
	if bs, ok := r.resolve(a["BS"]).(Dict); ok {
		hasExplicit = true
		if w, ok := toFloat(r.resolve(bs["W"])); ok {
			width = w
		}
		if s, ok := r.resolve(bs["S"]).(Name); ok && s == "D" {
			dash = floatArray(r, bs["D"])
			if len(dash) == 0 {
				dash = []float64{3}
			}
		}
		return width, dash, hasExplicit
	}
	if border, ok := r.resolve(a["Border"]).(Array); ok && len(border) >= 3 {
		hasExplicit = true
		if w, ok := toFloat(r.resolve(border[2])); ok {
			width = w
		}
		if len(border) >= 4 {
			dash = floatArray(r, border[3])
		}
	}
	return width, dash, hasExplicit
}

// annotInsetRect applies optional /RD (Rect Differences) and half-stroke inset.
func annotInsetRect(r *Reader, a Dict, rect []float64, halfStroke float64) [4]float64 {
	out := [4]float64{rect[0], rect[1], rect[2], rect[3]}
	if rd := floatArray(r, a["RD"]); len(rd) == 4 {
		out[0] += rd[0]
		out[1] += rd[1]
		out[2] -= rd[2]
		out[3] -= rd[3]
	}
	if halfStroke > 0 {
		maxX := (out[2] - out[0]) * 0.45
		maxY := (out[3] - out[1]) * 0.45
		ix := math.Min(halfStroke, maxX)
		iy := math.Min(halfStroke, maxY)
		out[0] += ix
		out[1] += iy
		out[2] -= ix
		out[3] -= iy
	}
	return out
}

type annotQuad struct {
	tl, tr, bl, br [2]float64
}

// annotQuads extracts normalized quadrilaterals from /QuadPoints (handling both
// Adobe Z-order [TL, TR, BL, BR] and ISO CCW order [BL, BR, TR, TL]), falling
// back to the annotation's /Rect when /QuadPoints is absent or malformed.
func annotQuads(r *Reader, a Dict, rect []float64) []annotQuad {
	qp := floatArray(r, a["QuadPoints"])
	if len(qp) >= 8 {
		n := len(qp) / 8
		out := make([]annotQuad, 0, n)
		for i := 0; i < n; i++ {
			o := i * 8
			p0 := [2]float64{qp[o], qp[o+1]}
			p1 := [2]float64{qp[o+2], qp[o+3]}
			p2 := [2]float64{qp[o+4], qp[o+5]}
			p3 := [2]float64{qp[o+6], qp[o+7]}
			// Dot product of (p1-p0) and (p3-p2) distinguishes Z-order (>0) from CCW (<0).
			dot := (p1[0]-p0[0])*(p3[0]-p2[0]) + (p1[1]-p0[1])*(p3[1]-p2[1])
			var q annotQuad
			if dot >= 0 {
				// Z-order: (p0,p1) and (p2,p3) run in the same direction.
				if (p0[1] + p1[1]) >= (p2[1] + p3[1]) {
					q = annotQuad{tl: p0, tr: p1, bl: p2, br: p3}
				} else {
					q = annotQuad{tl: p2, tr: p3, bl: p0, br: p1}
				}
			} else {
				// Cyclic CCW/CW perimeter order: p0->p1->p2->p3.
				if (p0[1] + p1[1]) >= (p2[1] + p3[1]) {
					q = annotQuad{tl: p0, tr: p1, br: p2, bl: p3}
				} else {
					q = annotQuad{bl: p0, br: p1, tr: p2, tl: p3}
				}
			}
			out = append(out, q)
		}
		if len(out) > 0 {
			return out
		}
	}
	return []annotQuad{{
		tl: [2]float64{rect[0], rect[3]},
		tr: [2]float64{rect[2], rect[3]},
		bl: [2]float64{rect[0], rect[1]},
		br: [2]float64{rect[2], rect[1]},
	}}
}

func lerp2(a, b [2]float64, t float64) [2]float64 {
	return [2]float64{a[0] + (b[0]-a[0])*t, a[1] + (b[1]-a[1])*t}
}

// ellipsePath builds an ellipse inscribed in r using four cubic Bézier arcs.
func ellipsePath(r [4]float64, m matrix) *rasterPath {
	const k = 0.5522847498
	cx, cy := (r[0]+r[2])/2, (r[1]+r[3])/2
	rx, ry := (r[2]-r[0])/2, (r[3]-r[1])/2
	dev := func(x, y float64) point {
		px, py := m.apply(x, y)
		return point{px, py}
	}
	var p rasterPath
	p.moveTo(dev(cx+rx, cy))
	p.curveTo(dev(cx+rx, cy+ry*k), dev(cx+rx*k, cy+ry), dev(cx, cy+ry))
	p.curveTo(dev(cx-rx*k, cy+ry), dev(cx-rx, cy+ry*k), dev(cx-rx, cy))
	p.curveTo(dev(cx-rx, cy-ry*k), dev(cx-rx*k, cy-ry), dev(cx, cy-ry))
	p.curveTo(dev(cx+rx*k, cy-ry), dev(cx+rx, cy-ry*k), dev(cx+rx, cy))
	p.close()
	return &p
}

// drawAnnotLineEnding paints simple line-ending markers (/LE) such as
// OpenArrow, ClosedArrow, Circle, Square, and Diamond at tip coming from from.
func (rn *renderer) drawAnnotLineEnding(style Name, from, tip [2]float64, bw float64,
	strokeCol, fillCol [3]float64, hasFill bool, alpha float64, base matrix) {

	if style == "" || style == "None" {
		return
	}
	dx, dy := tip[0]-from[0], tip[1]-from[1]
	segLen := math.Hypot(dx, dy)
	if segLen < 1e-6 {
		return
	}
	ux, uy := dx/segLen, dy/segLen // unit vector pointing toward tip
	px, py := -uy, ux              // perpendicular
	sz := math.Max(4.0, bw*3.5)
	dev := func(x, y float64) point {
		tx, ty := base.apply(x, y)
		return point{tx, ty}
	}
	gs := newRenderState()
	gs.ctm = base
	gs.stroke = strokeCol
	gs.strokeAlpha = alpha
	gs.line.width = bw

	switch style {
	case "OpenArrow", "ClosedArrow":
		backX, backY := tip[0]-ux*sz, tip[1]-uy*sz
		w := sz * 0.55
		left := dev(backX+px*w, backY+py*w)
		right := dev(backX-px*w, backY-py*w)
		apex := dev(tip[0], tip[1])
		var p rasterPath
		p.moveTo(left)
		p.lineTo(apex)
		p.lineTo(right)
		if style == "ClosedArrow" {
			p.close()
			if hasFill {
				rn.paint(&p, false, fillCol, alpha, nil, blendNormal)
			}
		}
		rn.stroke(&p, &gs)
	case "Square":
		r := sz * 0.45
		box := [4]float64{tip[0] - r, tip[1] - r, tip[0] + r, tip[1] + r}
		p := boxPath(box[:], base)
		if hasFill {
			rn.paint(p, false, fillCol, alpha, nil, blendNormal)
		}
		rn.stroke(p, &gs)
	case "Circle":
		r := sz * 0.45
		box := [4]float64{tip[0] - r, tip[1] - r, tip[0] + r, tip[1] + r}
		p := ellipsePath(box, base)
		if hasFill {
			rn.paint(p, false, fillCol, alpha, nil, blendNormal)
		}
		rn.stroke(p, &gs)
	case "Diamond":
		r := sz * 0.5
		var p rasterPath
		p.moveTo(dev(tip[0]+r, tip[1]))
		p.lineTo(dev(tip[0], tip[1]+r))
		p.lineTo(dev(tip[0]-r, tip[1]))
		p.lineTo(dev(tip[0], tip[1]-r))
		p.close()
		if hasFill {
			rn.paint(&p, false, fillCol, alpha, nil, blendNormal)
		}
		rn.stroke(&p, &gs)
	}
}
