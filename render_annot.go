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
		if rn.annotationSkipped(a) {
			continue
		}
		if rn.layerHidden(a["OC"]) {
			continue
		}
		rect := floatArray(rn.r, a["Rect"])
		if len(rect) != 4 {
			continue
		}
		normalizeRect(rect)
		stm := rn.appearanceStream(a)
		if stm == nil {
			rn.drawSynthesizedAnnotation(a, rect, base)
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

// drawSynthesizedAnnotation paints a clean fallback appearance for an
// annotation dictionary that omits /AP /N (ISO 32000-1 §12.5.5).
func (rn *renderer) drawSynthesizedAnnotation(a Dict, rect []float64, base matrix) {
	sub, _ := rn.r.resolve(a["Subtype"]).(Name)
	if sub == "" {
		return
	}
	rgb := [3]float64{1, 0.92, 0.24} // sensible default yellow
	switch sub {
	case "Underline", "StrikeOut", "Squiggly", "Square", "Circle", "Line", "Polygon", "PolyLine", "Stamp", "Redact":
		rgb = [3]float64{0.86, 0.2, 0.2}
	case "Ink":
		rgb = [3]float64{0.08, 0.24, 0.7}
	case "Caret":
		rgb = [3]float64{0, 0.47, 0.84}
	case "FreeText":
		rgb = [3]float64{1, 0.98, 0.86}
	case "Watermark":
		rgb = [3]float64{0.6, 0.6, 0.6}
	}
	if arr := floatArray(rn.r, a["C"]); len(arr) > 0 {
		rgb = componentsToRGB(arr, rgb)
	}
	alpha := 1.0
	if ca, ok := toFloat(rn.r.resolve(a["CA"])); ok {
		alpha = clamp01(ca)
	}
	borderW := 1.0
	if bs, ok := rn.r.resolve(a["BS"]).(Dict); ok {
		if w, ok := toFloat(rn.r.resolve(bs["W"])); ok && w >= 0 {
			borderW = w
		}
	} else if bd := floatArray(rn.r, a["Border"]); len(bd) >= 3 {
		borderW = bd[2]
	}

	strokeW := borderW * matrixScale(base)
	if strokeW < 0.75 {
		strokeW = 0.75
	}
	strokePath := func(p *rasterPath, col [3]float64, al float64) {
		if p.empty() {
			return
		}
		out := strokeOutline(p, strokeStyle{width: strokeW, miterLimit: 10, cap: 1, join: 1})
		rn.paint(out, false, col, al, nil, blendNormal)
	}

	// Helper extracting quad rectangles from /QuadPoints, falling back to /Rect.
	quads := func() [][4]float64 {
		qp := floatArray(rn.r, a["QuadPoints"])
		if len(qp) >= 8 {
			var out [][4]float64
			for i := 0; i+7 < len(qp); i += 8 {
				minX, maxX := qp[i], qp[i]
				minY, maxY := qp[i+1], qp[i+1]
				for k := 2; k < 8; k += 2 {
					if qp[i+k] < minX {
						minX = qp[i+k]
					}
					if qp[i+k] > maxX {
						maxX = qp[i+k]
					}
					if qp[i+k+1] < minY {
						minY = qp[i+k+1]
					}
					if qp[i+k+1] > maxY {
						maxY = qp[i+k+1]
					}
				}
				out = append(out, [4]float64{minX, minY, maxX, maxY})
			}
			return out
		}
		return [][4]float64{{rect[0], rect[1], rect[2], rect[3]}}
	}

	switch sub {
	case "Highlight":
		al := alpha
		if _, hasCA := a["CA"]; !hasCA {
			al = 0.4
		}
		for _, q := range quads() {
			rn.paint(boxPath(q[:], base), false, rgb, al, nil, blendMultiply)
		}
	case "Underline":
		for _, q := range quads() {
			var p rasterPath
			x0, y0 := base.apply(q[0], q[1]+0.5)
			x1, y1 := base.apply(q[2], q[1]+0.5)
			p.moveTo(point{x0, y0})
			p.lineTo(point{x1, y1})
			strokePath(&p, rgb, alpha)
		}
	case "StrikeOut":
		for _, q := range quads() {
			var p rasterPath
			ym := (q[1] + q[3]) / 2
			x0, y0 := base.apply(q[0], ym)
			x1, y1 := base.apply(q[2], ym)
			p.moveTo(point{x0, y0})
			p.lineTo(point{x1, y1})
			strokePath(&p, rgb, alpha)
		}
	case "Squiggly":
		for _, q := range quads() {
			var p rasterPath
			step := 3.0
			amp := 1.5
			first := true
			up := false
			for ux := q[0]; ux <= q[2]; ux += step {
				uy := q[1]
				if up {
					uy += amp
				}
				up = !up
				dx, dy := base.apply(ux, uy)
				if first {
					p.moveTo(point{dx, dy})
					first = false
				} else {
					p.lineTo(point{dx, dy})
				}
			}
			strokePath(&p, rgb, alpha)
		}
	case "Square", "FreeText", "Stamp", "Redact", "Watermark":
		if ic := floatArray(rn.r, a["IC"]); len(ic) > 0 {
			fillAl := alpha
			if sub == "Redact" {
				fillAl = alpha * 0.25
			}
			rn.paint(boxPath(rect, base), false, componentsToRGB(ic, rgb), fillAl, nil, blendNormal)
		} else if sub == "FreeText" || sub == "Watermark" {
			fillAl := alpha
			if sub == "Watermark" {
				fillAl = alpha * 0.35
			}
			rn.paint(boxPath(rect, base), false, rgb, fillAl, nil, blendNormal)
		}
		strokePath(boxPath(rect, base), rgb, alpha)
	case "Circle":
		cx, cy := (rect[0]+rect[2])/2, (rect[1]+rect[3])/2
		rx, ry := (rect[2]-rect[0])/2, (rect[3]-rect[1])/2
		const k = 0.5522847498
		var p rasterPath
		pt := func(ux, uy float64) point {
			x, y := base.apply(ux, uy)
			return point{x, y}
		}
		p.moveTo(pt(cx+rx, cy))
		p.curveTo(pt(cx+rx, cy+ry*k), pt(cx+rx*k, cy+ry), pt(cx, cy+ry))
		p.curveTo(pt(cx-rx*k, cy+ry), pt(cx-rx, cy+ry*k), pt(cx-rx, cy))
		p.curveTo(pt(cx-rx, cy-ry*k), pt(cx-rx*k, cy-ry), pt(cx, cy-ry))
		p.curveTo(pt(cx+rx*k, cy-ry), pt(cx+rx, cy-ry*k), pt(cx+rx, cy))
		p.close()
		if ic := floatArray(rn.r, a["IC"]); len(ic) > 0 {
			rn.paint(&p, false, componentsToRGB(ic, rgb), alpha, nil, blendNormal)
		}
		strokePath(&p, rgb, alpha)
	case "Line":
		if l := floatArray(rn.r, a["L"]); len(l) >= 4 {
			var p rasterPath
			x0, y0 := base.apply(l[0], l[1])
			x1, y1 := base.apply(l[2], l[3])
			p.moveTo(point{x0, y0})
			p.lineTo(point{x1, y1})
			strokePath(&p, rgb, alpha)
		}
	case "Polygon", "PolyLine":
		if v := floatArray(rn.r, a["Vertices"]); len(v) >= 4 {
			var p rasterPath
			for i := 0; i+1 < len(v); i += 2 {
				dx, dy := base.apply(v[i], v[i+1])
				if i == 0 {
					p.moveTo(point{dx, dy})
				} else {
					p.lineTo(point{dx, dy})
				}
			}
			if sub == "Polygon" {
				p.close()
				if ic := floatArray(rn.r, a["IC"]); len(ic) > 0 {
					rn.paint(&p, false, componentsToRGB(ic, rgb), alpha, nil, blendNormal)
				}
			}
			strokePath(&p, rgb, alpha)
		}
	case "Ink":
		if il, ok := rn.r.resolve(a["InkList"]).(Array); ok {
			for _, st := range il {
				coords := floatArray(rn.r, st)
				if len(coords) < 4 {
					continue
				}
				var p rasterPath
				for i := 0; i+1 < len(coords); i += 2 {
					dx, dy := base.apply(coords[i], coords[i+1])
					if i == 0 {
						p.moveTo(point{dx, dy})
					} else {
						p.lineTo(point{dx, dy})
					}
				}
				strokePath(&p, rgb, alpha)
			}
		}
	case "Text":
		// Classic sticky-note icon: filled rectangle with dark border + 3 lines.
		rn.paint(boxPath(rect, base), false, rgb, alpha, nil, blendNormal)
		strokePath(boxPath(rect, base), [3]float64{0.2, 0.2, 0.2}, alpha)
		w, h := rect[2]-rect[0], rect[3]-rect[1]
		for _, frac := range []float64{0.3, 0.5, 0.7} {
			var ln rasterPath
			x0, y0 := base.apply(rect[0]+w*0.2, rect[1]+h*frac)
			x1, y1 := base.apply(rect[2]-w*0.2, rect[1]+h*frac)
			ln.moveTo(point{x0, y0})
			ln.lineTo(point{x1, y1})
			strokePath(&ln, [3]float64{0.2, 0.2, 0.2}, alpha)
		}
	case "Caret":
		var p rasterPath
		x0, y0 := base.apply(rect[0], rect[1])
		xm, ym := base.apply((rect[0]+rect[2])/2, rect[3])
		x1, y1 := base.apply(rect[2], rect[1])
		p.moveTo(point{x0, y0})
		p.lineTo(point{xm, ym})
		p.lineTo(point{x1, y1})
		p.close()
		rn.paint(&p, false, rgb, alpha, nil, blendNormal)
	}
}
