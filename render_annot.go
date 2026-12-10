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
// annotation dictionary that omits /AP /N (ISO 32000-1 §12.5.5). Markup,
// geometric, ink, redaction, stamp and free-text annotations are drawn by
// drawFallbackAnnotation; notes, carets, watermarks and form widgets here.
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
	switch sub {
	case "Highlight", "Underline", "StrikeOut", "Squiggly", "Square", "Circle", "Line",
		"Polygon", "PolyLine", "Ink", "Redact", "Stamp", "FreeText":
		rn.drawFallbackAnnotation(a, rect, base)
		return
	}
	rgb := [3]float64{1, 0.92, 0.24} // sensible default yellow
	switch sub {
	case "Caret":
		rgb = [3]float64{0, 0.47, 0.84}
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

	switch sub {
	case "Watermark":
		outline := rn.annotBorderPath(a, boxPath(rect, base), rect, base, false)
		fillRGB, fillAl := rgb, alpha*0.35
		if ic := floatArray(rn.r, a["IC"]); len(ic) > 0 {
			fillRGB, fillAl = componentsToRGB(ic, rgb), alpha
		}
		rn.paint(outline, false, fillRGB, fillAl, nil, blendNormal)
		strokePath(outline, rgb, alpha)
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

	// devWidth is a border width in device space, for the pieces drawn
	// there directly: line endings and callouts.
	devWidth := func(bw float64) float64 {
		w := bw * matrixScale(base)
		if !isFinite(w) {
			return 1
		}
		return math.Min(math.Max(w, 0.75), float64(rn.w+rn.h)*2+1024)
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
		// A long run of quads is bounded as a whole, not only quad by quad.
		const maxAnnotSquigglySteps = 8192
		squiggleSteps := 0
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
				rn.stroke(&p, &gs, nil)
			case "StrikeOut":
				gs.line.width = math.Max(0.8, qh*0.07)
				p0 := lerp2(q.bl, q.tl, 0.48)
				p1 := lerp2(q.br, q.tr, 0.48)
				var p rasterPath
				p.moveTo(dev(p0[0], p0[1]))
				p.lineTo(dev(p1[0], p1[1]))
				rn.stroke(&p, &gs, nil)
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
				if squiggleSteps+steps > maxAnnotSquigglySteps {
					return
				}
				squiggleSteps += steps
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
				rn.stroke(&p, &gs, nil)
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
		path = rn.annotBorderPath(a, path, box[:], base, sub == "Circle")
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
			rn.stroke(path, &gs, nil)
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
		p0, p1 := dev(pts[0], pts[1]), dev(pts[2], pts[3])
		var p rasterPath
		p.moveTo(p0)
		p.lineTo(p1)
		rn.stroke(&p, &gs, nil)
		rn.drawAnnotLineEndings(a, p0.x, p0.y, p1.x, p1.y, devWidth(bw), col, alpha)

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
		outline := &p
		if sub == "Polygon" {
			p.close()
			outline = rn.annotBorderPath(a, &p, rect, base, false)
			if hasFill {
				rn.paint(outline, false, ic, alpha, nil, blendNormal)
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
			rn.stroke(outline, &gs, nil)
			if sub == "PolyLine" {
				// ISO 32000-1 §12.5.6.9: /LE applies to the first and last
				// segments of a polyline.
				n := len(verts) / 2
				first, second := dev(verts[0], verts[1]), dev(verts[2], verts[3])
				last, prev := dev(verts[2*(n-1)], verts[2*(n-1)+1]), dev(verts[2*(n-2)], verts[2*(n-2)+1])
				le := rn.annotLineEndingPair(a)
				var icCol *[3]float64
				if hasFill {
					icCol = &ic
				}
				if le[0] != "" && le[0] != "None" {
					rn.drawLineEnding(le[0], first.x, first.y, second.x, second.y, devWidth(bw), col, icCol, alpha)
				}
				if le[1] != "" && le[1] != "None" {
					rn.drawLineEnding(le[1], last.x, last.y, prev.x, prev.y, devWidth(bw), col, icCol, alpha)
				}
			}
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
		rn.stroke(&p, &gs, nil)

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
		quadBased := len(floatArray(rn.r, a["QuadPoints"])) >= 8
		for _, q := range annotQuads(rn.r, a, rect) {
			var p rasterPath
			p.moveTo(dev(q.tl[0], q.tl[1]))
			p.lineTo(dev(q.tr[0], q.tr[1]))
			p.lineTo(dev(q.br[0], q.br[1]))
			p.lineTo(dev(q.bl[0], q.bl[1]))
			p.close()
			outline := &p
			if !quadBased {
				// A redaction drawn over its /Rect takes the rectangle's
				// border effect (§12.5.4).
				outline = rn.annotBorderPath(a, &p, rect, base, false)
			}
			if hasFill {
				rn.paint(outline, false, ic, alpha, nil, blendNormal)
			}
			if drawStroke {
				gs := newRenderState()
				gs.ctm = base
				gs.stroke = col
				gs.strokeAlpha = alpha
				gs.line.width = bw
				gs.line.dash = dash
				rn.stroke(outline, &gs, nil)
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
		path := rn.annotBorderPath(a, boxPath(box[:], base), box[:], base, false)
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
			rn.stroke(path, &gs, nil)
		}
		// ISO 32000-1 §12.5.6.6: a free-text callout line /CL, with an
		// optional /LE at the point it starts from.
		if cl := floatArray(rn.r, a["CL"]); sub == "FreeText" && len(cl) >= 4 {
			var cp rasterPath
			for i := 0; i+1 < len(cl); i += 2 {
				if i == 0 {
					cp.moveTo(dev(cl[i], cl[i+1]))
				} else {
					cp.lineTo(dev(cl[i], cl[i+1]))
				}
			}
			gs := newRenderState()
			gs.ctm = base
			gs.stroke = borderCol
			gs.strokeAlpha = alpha
			gs.line.width = math.Max(bw, 1)
			gs.line.cap, gs.line.join = 1, 1
			rn.stroke(&cp, &gs, nil)
			if le, ok := rn.r.resolve(a["LE"]).(Name); ok && le != "" && le != "None" {
				p0, p1 := dev(cl[0], cl[1]), dev(cl[2], cl[3])
				rn.drawLineEnding(le, p0.x, p0.y, p1.x, p1.y, devWidth(math.Max(bw, 1)), borderCol, nil, alpha)
			}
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
