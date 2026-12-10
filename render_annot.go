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
		annotBase := rn.annotationTransform(a, rect, base)
		stm := rn.appearanceStream(a)
		if stm == nil {
			if _, hasAP := rn.r.resolve(a["AP"]).(Dict); !hasAP {
				rn.drawSynthesizedAnnotation(a, rect, annotBase)
			}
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
		gs.ctm = m.mul(annotBase)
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

// annotationTransform applies ISO 32000-1 §12.5.3 NoZoom (bit 4) and NoRotate
// (bit 5) annotation flags anchored at the annotation's upper-left corner
// (rect[0], rect[3]) in default user space.
func (rn *renderer) annotationTransform(a Dict, rect []float64, base matrix) matrix {
	flags, _ := toInt(rn.r.resolve(a["F"]))
	const (
		noZoom   = 1 << 3
		noRotate = 1 << 4
	)
	hasNoZoom := flags&noZoom != 0 && rn.dpiScale > 0 && math.Abs(rn.dpiScale-1) > 1e-6
	hasNoRotate := flags&noRotate != 0 && rn.pageRotate != 0
	if !hasNoZoom && !hasNoRotate {
		return base
	}
	// Upper-left corner of rect in user space maps to device anchor (ax, ay).
	ux, uy := rect[0], rect[3]
	ax, ay := base.apply(ux, uy)
	// Start from base, translate anchor to origin, cancel rotation and/or zoom
	// in device space, then translate back to (ax, ay).
	adj := matrix{1, 0, 0, 1, -ax, -ay}
	if hasNoRotate {
		// Cancel clockwise page rotation (pageRotate degrees) in top-down device space.
		rad := -float64(rn.pageRotate) * math.Pi / 180
		c, s := math.Cos(rad), math.Sin(rad)
		adj = adj.mul(matrix{c, s, -s, c, 0, 0})
	}
	if hasNoZoom {
		inv := 1.0 / rn.dpiScale
		adj = adj.mul(matrix{inv, 0, 0, inv, 0, 0})
	}
	adj = adj.mul(matrix{1, 0, 0, 1, ax, ay})
	return base.mul(adj)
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
	for _, f := range rect {
		if !isFinite(f) {
			return
		}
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
		if w, ok := toFloat(rn.r.resolve(bs["W"])); ok && isFinite(w) && w >= 0 {
			borderW = w
		}
	} else if bd := floatArray(rn.r, a["Border"]); len(bd) >= 3 && isFinite(bd[2]) && bd[2] >= 0 {
		borderW = bd[2]
	}

	scale := matrixScale(base)
	strokeW := borderW * scale
	if !isFinite(strokeW) {
		strokeW = 1.0
	}
	maxStrokeW := float64(rn.w+rn.h)*2 + 1024
	if strokeW > maxStrokeW {
		strokeW = maxStrokeW
	}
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
		const (
			maxQuadSquigglySteps  = 4096
			maxAnnotSquigglySteps = 8192
		)
		totalSteps := 0
		for _, q := range quads() {
			if totalSteps >= maxAnnotSquigglySteps {
				break
			}
			if !isFinite(q[0]) || !isFinite(q[1]) || !isFinite(q[2]) || !isFinite(q[3]) || q[0] > q[2] {
				continue
			}
			step := 3.0
			amp := 1.5
			padX := strokeW + math.Abs(base[2])*amp + 4
			padY := strokeW + math.Abs(base[3])*amp + 4
			lo, hi, vis := clipIntervalLinear(q[0], q[2], base[0], base[2]*q[1]+base[4], -padX, float64(rn.w)+padX)
			if vis {
				lo, hi, vis = clipIntervalLinear(lo, hi, base[1], base[3]*q[1]+base[5], -padY, float64(rn.h)+padY)
			}
			if !vis {
				continue
			}
			// Preserve zig-zag phase relative to q[0] when clipping the start.
			uxStart := lo
			up := false
			if k := math.Floor((lo - q[0]) / step); isFinite(k) && k > 0 && k < 1e15 {
				uxStart = q[0] + k*step
				if uxStart < q[0] {
					uxStart = q[0]
				}
				up = int64(k)&1 != 0
			}
			rem := maxAnnotSquigglySteps - totalSteps
			if rem > maxQuadSquigglySteps {
				rem = maxQuadSquigglySteps
			}
			if span := hi - uxStart; isFinite(span) && span > 0 && span/step > float64(rem) {
				step = span / float64(rem)
			}
			var p rasterPath
			first := true
			steps := 0
			for ux := uxStart; ux <= hi && steps < rem; {
				uy := q[1]
				if up {
					uy += amp
				}
				up = !up
				dx, dy := base.apply(ux, uy)
				if !isFinite(dx) || !isFinite(dy) {
					break
				}
				if first {
					p.moveTo(point{dx, dy})
					first = false
				} else {
					p.lineTo(point{dx, dy})
				}
				steps++
				totalSteps++
				next := ux + step
				if next <= ux || !isFinite(next) {
					break
				}
				ux = next
			}
			strokePath(&p, rgb, alpha)
		}
	case "Square", "FreeText", "Stamp", "Redact", "Watermark":
		outline := rn.annotBorderPath(a, boxPath(rect, base), rect, base, false)
		if ic := floatArray(rn.r, a["IC"]); len(ic) > 0 {
			fillAl := alpha
			if sub == "Redact" {
				fillAl = alpha * 0.25
			}
			rn.paint(outline, false, componentsToRGB(ic, rgb), fillAl, nil, blendNormal)
		} else if sub == "FreeText" || sub == "Watermark" {
			fillAl := alpha
			if sub == "Watermark" {
				fillAl = alpha * 0.35
			}
			rn.paint(outline, false, rgb, fillAl, nil, blendNormal)
		}
		strokePath(outline, rgb, alpha)
		// ISO 32000-1 §12.5.6.6: FreeText callout line /CL and optional /LE tip.
		if sub == "FreeText" {
			if cl := floatArray(rn.r, a["CL"]); len(cl) >= 4 {
				var cp rasterPath
				for i := 0; i+1 < len(cl); i += 2 {
					dx, dy := base.apply(cl[i], cl[i+1])
					if i == 0 {
						cp.moveTo(point{dx, dy})
					} else {
						cp.lineTo(point{dx, dy})
					}
				}
				strokePath(&cp, rgb, alpha)
				if le, ok := rn.r.resolve(a["LE"]).(Name); ok && le != "" && le != "None" {
					x0, y0 := base.apply(cl[0], cl[1])
					x1, y1 := base.apply(cl[2], cl[3])
					rn.drawLineEnding(le, x0, y0, x1, y1, strokeW, rgb, nil, alpha)
				}
			}
		}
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
		outline := rn.annotBorderPath(a, &p, rect, base, true)
		if ic := floatArray(rn.r, a["IC"]); len(ic) > 0 {
			rn.paint(outline, false, componentsToRGB(ic, rgb), alpha, nil, blendNormal)
		}
		strokePath(outline, rgb, alpha)
	case "Line":
		if l := floatArray(rn.r, a["L"]); len(l) >= 4 {
			var p rasterPath
			x0, y0 := base.apply(l[0], l[1])
			x1, y1 := base.apply(l[2], l[3])
			p.moveTo(point{x0, y0})
			p.lineTo(point{x1, y1})
			strokePath(&p, rgb, alpha)
			rn.drawAnnotLineEndings(a, x0, y0, x1, y1, strokeW, rgb, alpha)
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
				outline := rn.annotBorderPath(a, &p, rect, base, false)
				if ic := floatArray(rn.r, a["IC"]); len(ic) > 0 {
					rn.paint(outline, false, componentsToRGB(ic, rgb), alpha, nil, blendNormal)
				}
				strokePath(outline, rgb, alpha)
			} else {
				strokePath(&p, rgb, alpha)
				n := len(v) / 2
				x0, y0 := base.apply(v[0], v[1])
				x1, y1 := base.apply(v[2], v[3])
				xe, ye := base.apply(v[2*(n-1)], v[2*(n-1)+1])
				xp, yp := base.apply(v[2*(n-2)], v[2*(n-2)+1])
				le := rn.annotLineEndingPair(a)
				var icCol *[3]float64
				if ic := floatArray(rn.r, a["IC"]); len(ic) > 0 {
					c := componentsToRGB(ic, rgb)
					icCol = &c
				}
				if le[0] != "" && le[0] != "None" {
					rn.drawLineEnding(le[0], x0, y0, x1, y1, strokeW, rgb, icCol, alpha)
				}
				if le[1] != "" && le[1] != "None" {
					rn.drawLineEnding(le[1], xe, ye, xp, yp, strokeW, rgb, icCol, alpha)
				}
			}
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
	case "Widget":
		rn.drawSynthesizedWidget(a, rect, base, strokePath, alpha)
	}
}

func (rn *renderer) drawSynthesizedWidget(a Dict, rect []float64, base matrix,
	strokePath func(*rasterPath, [3]float64, float64), alpha float64) {
	// Resolve inherited field entries (/FT, /Ff, /V) from /Parent if needed.
	getFieldEntry := func(key Name) any {
		if v, ok := a[key]; ok {
			return rn.r.resolve(v)
		}
		if p, ok := rn.r.resolve(a["Parent"]).(Dict); ok {
			return rn.r.resolve(p[key])
		}
		return nil
	}
	ft, _ := getFieldEntry("FT").(Name)
	ff, _ := toInt(getFieldEntry("Ff"))

	bg := [3]float64{0.96, 0.97, 1.0}
	bc := [3]float64{0.35, 0.35, 0.35}
	hasBG := false
	if mk, ok := rn.r.resolve(a["MK"]).(Dict); ok {
		if arr := floatArray(rn.r, mk["BG"]); len(arr) > 0 {
			bg = componentsToRGB(arr, bg)
			hasBG = true
		}
		if arr := floatArray(rn.r, mk["BC"]); len(arr) > 0 {
			bc = componentsToRGB(arr, bc)
		}
	}
	isRadio := ft == "Btn" && ff&(1<<15) != 0
	isPush := ft == "Btn" && ff&(1<<16) != 0
	if isRadio {
		cx, cy := (rect[0]+rect[2])/2, (rect[1]+rect[3])/2
		rx, ry := (rect[2]-rect[0])/2, (rect[3]-rect[1])/2
		const k = 0.5522847498
		circle := func(rScale float64) *rasterPath {
			sx, sy := rx*rScale, ry*rScale
			var p rasterPath
			pt := func(ux, uy float64) point {
				x, y := base.apply(ux, uy)
				return point{x, y}
			}
			p.moveTo(pt(cx+sx, cy))
			p.curveTo(pt(cx+sx, cy+sy*k), pt(cx+sx*k, cy+sy), pt(cx, cy+sy))
			p.curveTo(pt(cx-sx*k, cy+sy), pt(cx-sx, cy+sy*k), pt(cx-sx, cy))
			p.curveTo(pt(cx-sx, cy-sy*k), pt(cx-sx*k, cy-sy), pt(cx, cy-sy))
			p.curveTo(pt(cx+sx*k, cy-sy), pt(cx+sx, cy-sy*k), pt(cx+sx, cy))
			p.close()
			return &p
		}
		rn.paint(circle(1.0), false, bg, alpha, nil, blendNormal)
		strokePath(circle(1.0), bc, alpha)
		as, _ := rn.r.resolve(a["AS"]).(Name)
		if as != "" && as != "Off" {
			rn.paint(circle(0.45), false, [3]float64{0.1, 0.1, 0.1}, alpha, nil, blendNormal)
		}
		return
	}
	if hasBG || isPush || ft == "Tx" || ft == "Ch" || ft == "Btn" {
		rn.paint(boxPath(rect, base), false, bg, alpha, nil, blendNormal)
	}
	strokePath(boxPath(rect, base), bc, alpha)
	if ft == "Btn" && !isPush {
		as, _ := rn.r.resolve(a["AS"]).(Name)
		v, _ := getFieldEntry("V").(Name)
		checked := (as != "" && as != "Off") || (as == "" && v != "" && v != "Off")
		if checked {
			w, h := rect[2]-rect[0], rect[3]-rect[1]
			var p rasterPath
			x0, y0 := base.apply(rect[0]+w*0.2, rect[1]+h*0.48)
			x1, y1 := base.apply(rect[0]+w*0.42, rect[1]+h*0.24)
			x2, y2 := base.apply(rect[0]+w*0.82, rect[1]+h*0.76)
			p.moveTo(point{x0, y0})
			p.lineTo(point{x1, y1})
			p.lineTo(point{x2, y2})
			strokePath(&p, [3]float64{0.1, 0.1, 0.1}, alpha)
		}
	}
}

// annotBorderPath applies ISO 32000-1 §12.5.4 Border Effect (/BE << /S /C /I n >>)
// cloudy arcs around closed annotation shapes when cloudy borders are requested.
func (rn *renderer) annotBorderPath(a Dict, normal *rasterPath, rect []float64, base matrix, isEllipse bool) *rasterPath {
	be, ok := rn.r.resolve(a["BE"]).(Dict)
	if !ok || rn.r.resolve(be["S"]) != Name("C") {
		return normal
	}
	intensity := 1.0
	if iv, ok := toFloat(rn.r.resolve(be["I"])); ok && iv > 0 {
		intensity = iv
	}
	if intensity > 2 {
		intensity = 2
	}
	// Build a closed polygon of vertices in device space to scallop with outward arcs.
	var verts []point
	if isEllipse {
		cx, cy := (rect[0]+rect[2])/2, (rect[1]+rect[3])/2
		rx, ry := (rect[2]-rect[0])/2, (rect[3]-rect[1])/2
		const n = 24
		verts = make([]point, n)
		for i := 0; i < n; i++ {
			ang := 2 * math.Pi * float64(i) / n
			x, y := base.apply(cx+rx*math.Cos(ang), cy+ry*math.Sin(ang))
			verts[i] = point{x, y}
		}
	} else if v := floatArray(rn.r, a["Vertices"]); len(v) >= 6 {
		for i := 0; i+1 < len(v); i += 2 {
			x, y := base.apply(v[i], v[i+1])
			verts = append(verts, point{x, y})
		}
	} else {
		for _, c := range [][2]float64{{rect[0], rect[1]}, {rect[2], rect[1]}, {rect[2], rect[3]}, {rect[0], rect[3]}} {
			x, y := base.apply(c[0], c[1])
			verts = append(verts, point{x, y})
		}
	}
	if len(verts) < 3 {
		return normal
	}
	for _, pt := range verts {
		if !isFinite(pt.x) || !isFinite(pt.y) {
			return normal
		}
	}
	// Compute signed area to orient outward normal consistently.
	var area float64
	for i := range verts {
		aPt, bPt := verts[i], verts[(i+1)%len(verts)]
		area += aPt.x*bPt.y - bPt.x*aPt.y
	}
	if !isFinite(area) {
		return normal
	}
	outSign := 1.0
	if area < 0 {
		outSign = -1.0
	}
	arcChord := (6.0 + 4.0*intensity) * matrixScale(base)
	if !isFinite(arcChord) || arcChord < 4 {
		arcChord = 4
	}
	const maxCloudyArcs = 2048
	pad := arcChord*2 + 16
	totalArcs := 0
	var cloudy rasterPath
	cloudy.moveTo(verts[0])
	for i := range verts {
		p0, p1 := verts[i], verts[(i+1)%len(verts)]
		dx, dy := p1.x-p0.x, p1.y-p0.y
		segLen := math.Hypot(dx, dy)
		if !isFinite(segLen) {
			return normal
		}
		if segLen < 1e-6 {
			continue
		}
		tMin, tMax, vis := clipSegmentToBox(p0, p1, -pad, -pad, float64(rn.w)+pad, float64(rn.h)+pad)
		if !vis || totalArcs >= maxCloudyArcs {
			cloudy.lineTo(p1)
			continue
		}
		if tMin > 0 {
			cloudy.lineTo(point{p0.x + dx*tMin, p0.y + dy*tMin})
		}
		// Outward unit normal in screen coordinates.
		nx := (dy / segLen) * outSign
		ny := (-dx / segLen) * outSign
		visLen := segLen * (tMax - tMin)
		rem := maxCloudyArcs - totalArcs
		stepsF := math.Round(visLen / arcChord)
		steps := 1
		if stepsF > 1 {
			if stepsF > float64(rem) {
				steps = rem
			} else {
				steps = int(stepsF)
			}
		}
		totalArcs += steps
		chord := visLen / float64(steps)
		if chord > arcChord*2 {
			chord = arcChord * 2
		}
		bulge := chord * 0.55
		spanT := tMax - tMin
		for s := 0; s < steps; s++ {
			t0 := tMin + spanT*float64(s)/float64(steps)
			t1 := tMin + spanT*float64(s+1)/float64(steps)
			a0 := point{p0.x + dx*t0, p0.y + dy*t0}
			a1 := point{p0.x + dx*t1, p0.y + dy*t1}
			c1 := point{a0.x + (a1.x-a0.x)*0.25 + nx*bulge, a0.y + (a1.y-a0.y)*0.25 + ny*bulge}
			c2 := point{a0.x + (a1.x-a0.x)*0.75 + nx*bulge, a0.y + (a1.y-a0.y)*0.75 + ny*bulge}
			cloudy.curveTo(c1, c2, a1)
		}
		if tMax < 1 {
			cloudy.lineTo(p1)
		}
	}
	cloudy.close()
	return &cloudy
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// clipIntervalLinear intersects [lo, hi] with {t : minV <= a*t + b <= maxV}.
func clipIntervalLinear(lo, hi, a, b, minV, maxV float64) (float64, float64, bool) {
	if !isFinite(lo) || !isFinite(hi) || !isFinite(a) || !isFinite(b) || lo > hi {
		return 0, 0, false
	}
	if a == 0 {
		if b < minV || b > maxV {
			return 0, 0, false
		}
		return lo, hi, true
	}
	var t0, t1 float64
	if a > 0 {
		t0 = (minV - b) / a
		t1 = (maxV - b) / a
	} else {
		t0 = (maxV - b) / a
		t1 = (minV - b) / a
	}
	if t0 > lo {
		lo = t0
	}
	if t1 < hi {
		hi = t1
	}
	if !isFinite(lo) || !isFinite(hi) || lo > hi {
		return 0, 0, false
	}
	return lo, hi, true
}

// clipSegmentToBox returns the parameter interval [t0, t1] ⊆ [0, 1] where
// p0 + t*(p1 - p0) lies within [minX, maxX] × [minY, maxY].
func clipSegmentToBox(p0, p1 point, minX, minY, maxX, maxY float64) (float64, float64, bool) {
	lo, hi, ok := clipIntervalLinear(0, 1, p1.x-p0.x, p0.x, minX, maxX)
	if !ok {
		return 0, 0, false
	}
	return clipIntervalLinear(lo, hi, p1.y-p0.y, p0.y, minY, maxY)
}

func (rn *renderer) annotLineEndingPair(a Dict) [2]Name {
	var out [2]Name
	if arr, ok := rn.r.resolve(a["LE"]).(Array); ok {
		if len(arr) >= 1 {
			out[0], _ = rn.r.resolve(arr[0]).(Name)
		}
		if len(arr) >= 2 {
			out[1], _ = rn.r.resolve(arr[1]).(Name)
		}
	}
	return out
}

func (rn *renderer) drawAnnotLineEndings(a Dict, x0, y0, x1, y1, strokeW float64, strokeCol [3]float64, alpha float64) {
	le := rn.annotLineEndingPair(a)
	var icCol *[3]float64
	if ic := floatArray(rn.r, a["IC"]); len(ic) > 0 {
		c := componentsToRGB(ic, strokeCol)
		icCol = &c
	}
	if le[0] != "" && le[0] != "None" {
		rn.drawLineEnding(le[0], x0, y0, x1, y1, strokeW, strokeCol, icCol, alpha)
	}
	if le[1] != "" && le[1] != "None" {
		rn.drawLineEnding(le[1], x1, y1, x0, y0, strokeW, strokeCol, icCol, alpha)
	}
}

// drawLineEnding draws an ISO 32000-1 Table 176 line ending anchored at (tx, ty)
// pointing opposite to the line segment leading toward (fx, fy).
func (rn *renderer) drawLineEnding(style Name, tx, ty, fx, fy, strokeW float64, strokeCol [3]float64, fillCol *[3]float64, alpha float64) {
	dx, dy := fx-tx, fy-ty
	dist := math.Hypot(dx, dy)
	if dist < 1e-6 {
		return
	}
	ux, uy := dx/dist, dy/dist // unit vector pointing from tip into the line
	px, py := -uy, ux          // unit perpendicular
	sz := strokeW * 4.5
	if sz < 5 {
		sz = 5
	}
	paintStroke := func(p *rasterPath) {
		out := strokeOutline(p, strokeStyle{width: strokeW, miterLimit: 10, cap: 1, join: 1})
		rn.paint(out, false, strokeCol, alpha, nil, blendNormal)
	}
	switch style {
	case "OpenArrow", "ClosedArrow":
		w1 := point{tx + ux*sz + px*sz*0.5, ty + uy*sz + py*sz*0.5}
		w2 := point{tx + ux*sz - px*sz*0.5, ty + uy*sz - py*sz*0.5}
		var p rasterPath
		p.moveTo(w1)
		p.lineTo(point{tx, ty})
		p.lineTo(w2)
		if style == "ClosedArrow" {
			p.close()
			if fillCol != nil {
				rn.paint(&p, false, *fillCol, alpha, nil, blendNormal)
			}
		}
		paintStroke(&p)
	case "ROpenArrow", "RClosedArrow":
		w1 := point{tx - ux*sz + px*sz*0.5, ty - uy*sz + py*sz*0.5}
		w2 := point{tx - ux*sz - px*sz*0.5, ty - uy*sz - py*sz*0.5}
		var p rasterPath
		p.moveTo(w1)
		p.lineTo(point{tx, ty})
		p.lineTo(w2)
		if style == "RClosedArrow" {
			p.close()
			if fillCol != nil {
				rn.paint(&p, false, *fillCol, alpha, nil, blendNormal)
			}
		}
		paintStroke(&p)
	case "Butt":
		var p rasterPath
		p.moveTo(point{tx + px*sz*0.5, ty + py*sz*0.5})
		p.lineTo(point{tx - px*sz*0.5, ty - py*sz*0.5})
		paintStroke(&p)
	case "Slash":
		var p rasterPath
		p.moveTo(point{tx + (ux+px)*sz*0.45, ty + (uy+py)*sz*0.45})
		p.lineTo(point{tx - (ux+px)*sz*0.45, ty - (uy+py)*sz*0.45})
		paintStroke(&p)
	case "Square":
		r := sz * 0.45
		var p rasterPath
		p.moveTo(point{tx + (-ux-px)*r, ty + (-uy-py)*r})
		p.lineTo(point{tx + (ux-px)*r, ty + (uy-py)*r})
		p.lineTo(point{tx + (ux+px)*r, ty + (uy+py)*r})
		p.lineTo(point{tx + (-ux+px)*r, ty + (-uy+py)*r})
		p.close()
		if fillCol != nil {
			rn.paint(&p, false, *fillCol, alpha, nil, blendNormal)
		}
		paintStroke(&p)
	case "Diamond":
		r := sz * 0.55
		var p rasterPath
		p.moveTo(point{tx + ux*r, ty + uy*r})
		p.lineTo(point{tx + px*r, ty + py*r})
		p.lineTo(point{tx - ux*r, ty - uy*r})
		p.lineTo(point{tx - px*r, ty - py*r})
		p.close()
		if fillCol != nil {
			rn.paint(&p, false, *fillCol, alpha, nil, blendNormal)
		}
		paintStroke(&p)
	case "Circle":
		r := sz * 0.45
		const k = 0.5522847498
		var p rasterPath
		p.moveTo(point{tx + r, ty})
		p.curveTo(point{tx + r, ty + r*k}, point{tx + r*k, ty + r}, point{tx, ty + r})
		p.curveTo(point{tx - r*k, ty + r}, point{tx - r, ty + r*k}, point{tx - r, ty})
		p.curveTo(point{tx - r, ty - r*k}, point{tx - r*k, ty - r}, point{tx, ty - r})
		p.curveTo(point{tx + r*k, ty - r}, point{tx + r, ty - r*k}, point{tx + r, ty})
		p.close()
		if fillCol != nil {
			rn.paint(&p, false, *fillCol, alpha, nil, blendNormal)
		}
		paintStroke(&p)
	}
}
