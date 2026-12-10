package gopdf

import (
	"cmp"
	"image"
	"math"
	"slices"
	"sort"
)

// Turning paths into coverage.
//
// A PDF page describes its artwork as paths, and a picture of that page
// needs to know, for every pixel, how much of it a path covers. This is
// that: flatten the curves into line segments, walk the scanlines, and
// accumulate how much of each pixel falls inside.
//
// Coverage is sampled on several sub-scanlines per pixel row and measured
// exactly across each row, so an edge at any angle comes out smooth. The
// two winding rules the specification defines are decided in the same
// walk, since both are questions about the same crossings.

// subSamples is how many sub-scanlines are taken per pixel row. Four is
// the point where a diagonal edge stops looking like a staircase; more
// costs time and shows in nothing.
const subSamples = 4

// point is a position in device space, in pixels.
type point struct{ x, y float64 }

// subpath is one connected run of points, already flattened.
type subpath struct {
	pts    []point
	closed bool
}

// rasterPath is a path ready to be filled: curves gone, coordinates in
// device space.
type rasterPath struct {
	subs []subpath
}

func (p *rasterPath) moveTo(pt point) {
	p.subs = append(p.subs, subpath{pts: []point{pt}})
}

func (p *rasterPath) lineTo(pt point) {
	if len(p.subs) == 0 {
		p.moveTo(pt)
		return
	}
	s := &p.subs[len(p.subs)-1]
	s.pts = append(s.pts, pt)
}

func (p *rasterPath) close() {
	if len(p.subs) > 0 {
		p.subs[len(p.subs)-1].closed = true
	}
}

func (p *rasterPath) current() (point, bool) {
	if len(p.subs) == 0 {
		return point{}, false
	}
	s := p.subs[len(p.subs)-1]
	if len(s.pts) == 0 {
		return point{}, false
	}
	return s.pts[len(s.pts)-1], true
}

func (p *rasterPath) empty() bool {
	for _, s := range p.subs {
		if len(s.pts) > 1 {
			return false
		}
	}
	return true
}

// curveTo appends a cubic Bézier, flattened into line segments.
func (p *rasterPath) curveTo(c1, c2, to point) {
	from, ok := p.current()
	if !ok {
		p.moveTo(to)
		return
	}
	flattenCubic(from, c1, c2, to, 0, func(pt point) { p.lineTo(pt) })
}

// flattenCubic subdivides a cubic until each piece is flat enough to be a
// line, emitting the far end of every piece.
//
// Flatness is judged by how far the control points stray from the chord,
// which is the usual measure and needs no square roots in the common case
// of a curve that is already nearly straight.
func flattenCubic(p0, p1, p2, p3 point, depth int, emit func(point)) {
	const tolerance = 0.12 // pixels
	if depth >= 16 || cubicIsFlat(p0, p1, p2, p3, tolerance) {
		emit(p3)
		return
	}
	// de Casteljau at the midpoint.
	p01 := midpoint(p0, p1)
	p12 := midpoint(p1, p2)
	p23 := midpoint(p2, p3)
	p012 := midpoint(p01, p12)
	p123 := midpoint(p12, p23)
	mid := midpoint(p012, p123)
	flattenCubic(p0, p01, p012, mid, depth+1, emit)
	flattenCubic(mid, p123, p23, p3, depth+1, emit)
}

func midpoint(a, b point) point {
	return point{(a.x + b.x) / 2, (a.y + b.y) / 2}
}

// cubicIsFlat reports whether the control points sit close enough to the
// chord for a straight line to stand in for the curve.
func cubicIsFlat(p0, p1, p2, p3 point, tol float64) bool {
	dx, dy := p3.x-p0.x, p3.y-p0.y
	d1 := math.Abs((p1.x-p3.x)*dy - (p1.y-p3.y)*dx)
	d2 := math.Abs((p2.x-p3.x)*dy - (p2.y-p3.y)*dx)
	dd := d1 + d2
	if math.IsNaN(dd) || math.IsInf(dd, 0) || math.IsNaN(dx) || math.IsInf(dx, 0) || math.IsNaN(dy) || math.IsInf(dy, 0) {
		return true
	}
	return dd*dd <= tol*(dx*dx+dy*dy)
}

// bounds returns the path's extent in pixels.
func (p *rasterPath) bounds() (minX, minY, maxX, maxY float64, ok bool) {
	first := true
	for _, s := range p.subs {
		for _, pt := range s.pts {
			if math.IsNaN(pt.x) || math.IsInf(pt.x, 0) || math.IsNaN(pt.y) || math.IsInf(pt.y, 0) {
				continue
			}
			if first {
				minX, minY, maxX, maxY, first = pt.x, pt.y, pt.x, pt.y, false
				continue
			}
			minX, maxX = math.Min(minX, pt.x), math.Max(maxX, pt.x)
			minY, maxY = math.Min(minY, pt.y), math.Max(maxY, pt.y)
		}
	}
	return minX, minY, maxX, maxY, !first
}

// edge is one line segment of a path, prepared for scanning.
type edge struct {
	x0, y0, x1, y1 float64 // y0 < y1 always
	dir            int     // +1 if the original ran downwards, -1 if up
	dxdy           float64
}

// buildEdges turns a path into the edge list a scan needs, closing every
// subpath because filling always treats them as closed.
func buildEdges(p *rasterPath) []edge {
	var out []edge
	add := func(a, b point) {
		if math.IsNaN(a.x) || math.IsInf(a.x, 0) || math.IsNaN(a.y) || math.IsInf(a.y, 0) ||
			math.IsNaN(b.x) || math.IsInf(b.x, 0) || math.IsNaN(b.y) || math.IsInf(b.y, 0) {
			return
		}
		if a.y == b.y {
			return // horizontal edges never cross a scanline
		}
		e := edge{x0: a.x, y0: a.y, x1: b.x, y1: b.y, dir: 1}
		if a.y > b.y {
			e = edge{x0: b.x, y0: b.y, x1: a.x, y1: a.y, dir: -1}
		}
		e.dxdy = (e.x1 - e.x0) / (e.y1 - e.y0)
		if math.IsNaN(e.dxdy) || math.IsInf(e.dxdy, 0) {
			return
		}
		out = append(out, e)
	}
	for _, s := range p.subs {
		if len(s.pts) < 2 {
			continue
		}
		for i := 1; i < len(s.pts); i++ {
			add(s.pts[i-1], s.pts[i])
		}
		add(s.pts[len(s.pts)-1], s.pts[0])
	}
	return out
}

// spanFunc receives one row of coverage, values from 0 to 1, for the
// pixels from x0 up to but not including x1 of row y.
type spanFunc func(y, x0, x1 int, cov []float64)

// fillPath computes coverage for a path and hands it out row by row.
//
// Nothing is allocated per row: one buffer is reused and cleared, so a
// page of many small fills costs no more memory than a page of one.
func fillPath(p *rasterPath, w, h int, evenOdd bool, fn spanFunc) {
	fillPathIn(p, w, h, image.Rect(0, 0, w, h), evenOdd, fn)
}

// fillPathIn is fillPath restricted to the pixels of limit: rows and
// columns outside it are neither scanned nor handed out. A clip covers
// nothing outside its box, so painting through one need not look there;
// a page-sized shape clipped to a small cell costs the cell, not the page.
func fillPathIn(p *rasterPath, w, h int, limit image.Rectangle, evenOdd bool, fn spanFunc) {
	box := fillBox(p, w, h).Intersect(limit)
	if box.Empty() {
		return
	}
	x0, y0, x1, y1 := box.Min.X, box.Min.Y, box.Max.X, box.Max.Y
	edges := buildEdges(p)
	if len(edges) == 0 {
		return
	}
	scan := newEdgeScan(edges)

	cov := make([]float64, w)
	var xs []crossing
	weight := 1.0 / subSamples
	for y := y0; y < y1; y++ {
		touched := false
		for s := 0; s < subSamples; s++ {
			sy := subScanline(y, s)
			xs = scan.crossingsAt(sy, xs[:0])
			if len(xs) < 2 {
				continue
			}
			if spansAt(xs, evenOdd, weight, cov, x0, x1) {
				touched = true
			}
		}
		if !touched {
			continue
		}
		fn(y, x0, x1, cov)
		for i := x0; i < x1; i++ {
			cov[i] = 0
		}
	}
}

// fillBox is the box of pixels fillPath hands out coverage for: the
// path's extent, a pixel more below and to the right, inside the page.
// Outside it a path covers nothing.
func fillBox(p *rasterPath, w, h int) image.Rectangle {
	minX, minY, maxX, maxY, ok := p.bounds()
	if !ok || w <= 0 || h <= 0 {
		return image.Rectangle{}
	}
	if maxY < 0 || minY >= float64(h) || maxX < 0 || minX >= float64(w) {
		return image.Rectangle{}
	}
	// Clamp in floating point before converting: a coordinate far off the
	// page (1e300), or NaN, has no int value, and converting it is undefined.
	y0 := clampFloor(minY, 0, h)
	y1 := clampCeilPlusOne(maxY, 0, h)
	x0 := clampFloor(minX, 0, w)
	x1 := clampCeilPlusOne(maxX, 0, w)
	if y0 >= y1 || x0 >= x1 {
		return image.Rectangle{}
	}
	return image.Rect(x0, y0, x1, y1)
}

func clampFloor(v float64, lo, hi int) int {
	if math.IsNaN(v) || v <= float64(lo) {
		return lo
	}
	if v >= float64(hi) {
		return hi
	}
	return clampInt(int(math.Floor(v)), lo, hi)
}

func clampCeilPlusOne(v float64, lo, hi int) int {
	if math.IsNaN(v) || v < float64(lo-1) {
		return lo
	}
	if v >= float64(hi-1) {
		return hi
	}
	return clampInt(int(math.Ceil(v))+1, lo, hi)
}

// subScanline is where sub-scanline s of pixel row y lies.
func subScanline(y, s int) float64 {
	return float64(y) + (float64(s)+0.5)/subSamples
}

// axisRect reports a path that is one rectangle with its sides along the
// pixel grid — its four corners each once, one after the other, the fifth
// back at the first if given — and its extent. Four points on two
// columns and two rows that come back on themselves ((10,0), (10,10),
// (10,0)) enclose nothing, and are no rectangle.
func (p *rasterPath) axisRect() (r [4]float64, ok bool) {
	if len(p.subs) != 1 {
		return r, false
	}
	pts := p.subs[0].pts
	if len(pts) == 5 && pts[4] == pts[0] {
		pts = pts[:4]
	}
	if len(pts) != 4 {
		return r, false
	}
	xs, ys, seen := map[float64]bool{}, map[float64]bool{}, map[point]bool{}
	for i, a := range pts {
		if seen[a] {
			return r, false
		}
		seen[a] = true
		if math.IsNaN(a.x) || math.IsNaN(a.y) || math.IsInf(a.x, 0) || math.IsInf(a.y, 0) {
			return r, false
		}
		b := pts[(i+1)%4]
		if a.x != b.x && a.y != b.y {
			return r, false
		}
		xs[a.x], ys[a.y] = true, true
	}
	if len(xs) != 2 || len(ys) != 2 {
		return r, false
	}
	minX, minY, maxX, maxY, _ := p.bounds()
	return [4]float64{minX, minY, maxX, maxY}, true
}

// rectCoversWholly reports a rectangle (minX, minY, maxX, maxY, from
// axisRect) whose coverage fillPath makes whole at every pixel of box:
// every sub-scanline of every row of box inside it — its two sides are
// the only edges that cross them — and every pixel of box from its left
// side to its right.
func rectCoversWholly(r [4]float64, box image.Rectangle) bool {
	if box.Empty() {
		return true
	}
	return r[1] <= subScanline(box.Min.Y, 0) && subScanline(box.Max.Y-1, subSamples-1) < r[3] &&
		r[0] <= float64(box.Min.X) && r[2] >= float64(box.Max.X)
}

// edgeScan hands out the crossings of a path's edges with sub-scanlines
// taken top to bottom, looking at the edges that span each sub-scanline
// only: a map's path of thousands of edges was searched whole for every
// sub-scanline of every row it covers. The crossings come out as
// crossingsAt gives them, in the same order.
type edgeScan struct {
	edges  []edge
	order  []int // the edges by where they begin, ties in their own order
	next   int   // the first of order not yet begun
	active []int // the edges begun and not ended, in their own order
	plain  bool  // an edge that begins or ends at no number: every edge looked at, as before
}

func newEdgeScan(edges []edge) *edgeScan {
	s := &edgeScan{edges: edges}
	for _, e := range edges {
		if math.IsNaN(e.y0) || math.IsNaN(e.y1) {
			s.plain = true
			return s
		}
	}
	s.order = make([]int, len(edges))
	for i := range s.order {
		s.order[i] = i
	}
	sort.SliceStable(s.order, func(a, b int) bool { return edges[s.order[a]].y0 < edges[s.order[b]].y0 })
	return s
}

// crossingsAt is crossingsAt for the next sub-scanline down.
func (s *edgeScan) crossingsAt(y float64, out []crossing) []crossing {
	if s.plain {
		return crossingsAt(s.edges, y, out)
	}
	for s.next < len(s.order) && s.edges[s.order[s.next]].y0 <= y {
		i := s.order[s.next]
		s.next++
		k := sort.SearchInts(s.active, i)
		s.active = append(s.active, 0)
		copy(s.active[k+1:], s.active[k:])
		s.active[k] = i
	}
	kept := s.active[:0]
	for _, i := range s.active {
		if y < s.edges[i].y1 {
			kept = append(kept, i)
		}
	}
	s.active = kept
	for _, i := range s.active {
		e := s.edges[i]
		out = append(out, crossing{x: e.x0 + (y-e.y0)*e.dxdy, dir: e.dir})
	}
	sortCrossings(out)
	return out
}

// crossing is where one edge meets a sub-scanline.
type crossing struct {
	x   float64
	dir int
}

// crossingsAt collects and orders the edges crossing a sub-scanline.
func crossingsAt(edges []edge, y float64, out []crossing) []crossing {
	for _, e := range edges {
		if y < e.y0 || y >= e.y1 {
			continue
		}
		out = append(out, crossing{x: e.x0 + (y-e.y0)*e.dxdy, dir: e.dir})
	}
	sortCrossings(out)
	return out
}

// sortCrossings orders crossings left to right, preserving input order for
// ties. Uses insertion sort for small scanlines and O(n log n) stable sort
// when a scanline has many crossings.
func sortCrossings(out []crossing) {
	if len(out) <= 32 {
		for i := 1; i < len(out); i++ {
			for j := i; j > 0 && out[j].x < out[j-1].x; j-- {
				out[j], out[j-1] = out[j-1], out[j]
			}
		}
		return
	}
	slices.SortStableFunc(out, func(a, b crossing) int {
		return cmp.Compare(a.x, b.x)
	})
}

// spansAt walks the crossings and adds the inside runs to the columns
// [lo, hi) of the row.
func spansAt(xs []crossing, evenOdd bool, weight float64, cov []float64, lo, hi int) bool {
	touched := false
	winding := 0
	for i := 0; i+1 <= len(xs)-1; i++ {
		if evenOdd {
			winding ^= 1
		} else {
			winding += xs[i].dir
		}
		inside := winding != 0
		if evenOdd {
			inside = winding&1 != 0
		}
		if !inside {
			continue
		}
		if addSpanIn(cov, lo, hi, xs[i].x, xs[i+1].x, weight) {
			touched = true
		}
	}
	return touched
}

// addSpan adds coverage over [xa,xb) of one row, giving the two end
// pixels only the fraction the span actually covers.
func addSpan(cov []float64, w int, xa, xb, weight float64) bool {
	return addSpanIn(cov, 0, w, xa, xb, weight)
}

// addSpanIn is addSpan over the columns [lo, hi) only. A span with a NaN
// or infinite end covers nothing.
func addSpanIn(cov []float64, lo, hi int, xa, xb, weight float64) bool {
	if hi <= lo || lo < 0 || hi > len(cov) ||
		math.IsNaN(xa) || math.IsInf(xa, 0) || math.IsNaN(xb) || math.IsInf(xb, 0) || xb <= xa {
		return false
	}
	if xa < float64(lo) {
		xa = float64(lo)
	}
	if xb > float64(hi) {
		xb = float64(hi)
	}
	if xb <= xa {
		return false
	}
	ia, ib := int(xa), int(xb)
	if ia < lo || ia >= hi || ib < ia {
		return false
	}
	if ia == ib {
		cov[ia] += (xb - xa) * weight
		return true
	}
	cov[ia] += (float64(ia+1) - xa) * weight
	for i := ia + 1; i < ib && i < hi; i++ {
		cov[i] += weight
	}
	if ib < hi {
		cov[ib] += (xb - float64(ib)) * weight
	}
	return true
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
