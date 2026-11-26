package gopdf

import "math"

// Where a page cuts its drawing.
//
// A page may draw each piece of its text inside a box of its own: q, a
// rectangle, W n, the text, Q. A spreadsheet printed to PDF draws every
// cell of a table that way, and a report generator every field. What is
// written into such a box and does not fit is in the file and not on the
// page: read by every program, seen by no one.
//
// The scanner notes the box in force for each run it reads, so that the
// engine that lays a paragraph out again can keep what it writes inside
// the box it writes it in (flow_clip.go).

// clipBox is the area a page cuts its drawing to, in points from the
// top-left of the page: the bounding box of the clipping path, or of
// several one inside the other. A path that is no rectangle cuts away
// more than its box says; what stands outside the box is cut away by
// any.
type clipBox struct{ x0, y0, x1, y1 float64 }

// clipTolerance is how far two boxes may differ and be the same box: a
// producer writes one box with the digits two calculations left it.
const clipTolerance = 0.5

// same reports whether two clips are one area.
func (c *clipBox) same(o *clipBox) bool {
	if c == o {
		return true
	}
	if c == nil || o == nil {
		return false
	}
	return math.Abs(c.x0-o.x0) <= clipTolerance && math.Abs(c.y0-o.y0) <= clipTolerance &&
		math.Abs(c.x1-o.x1) <= clipTolerance && math.Abs(c.y1-o.y1) <= clipTolerance
}

// pathBox gathers the bounding box of the path a content stream is
// building, in the page's own coordinates (the transformation in force
// applied, y still running up the page).
type pathBox struct {
	x0, y0, x1, y1 float64
	any            bool
}

// add takes a point of the path, given in the coordinates ctm maps to
// the page.
func (p *pathBox) add(ctm matrix, x, y float64) {
	px, py := ctm.apply(x, y)
	if !p.any {
		p.x0, p.y0, p.x1, p.y1, p.any = px, py, px, py, true
		return
	}
	p.x0, p.x1 = math.Min(p.x0, px), math.Max(p.x1, px)
	p.y0, p.y1 = math.Min(p.y0, py), math.Max(p.y1, py)
}

// onPage is the path's box in points from the page's top-left, as a
// run's X and Y are given; nil for a path with no point.
func (p *pathBox) onPage(mediaBox *[4]float64) *clipBox {
	if !p.any {
		return nil
	}
	if mediaBox == nil {
		return &clipBox{p.x0, p.y0, p.x1, p.y1}
	}
	return &clipBox{p.x0 - mediaBox[0], mediaBox[3] - p.y1, p.x1 - mediaBox[0], mediaBox[3] - p.y0}
}

// What a page paints over.
//
// A page is painted in the order of its content: what is drawn later
// lies over what was drawn before. A table with shaded cells draws a
// cell's background and then its text, cell after cell; a marker's
// stroke is drawn before the word it highlights. Text that is written
// again in the place of an earlier piece of the same line — which is
// how a line is written again (Flow.emit) — is then painted over by
// every background drawn between the two: in the file, and under a
// coloured rectangle on the page.

// paintLog is the areas a page has filled, in the order it filled them.
type paintLog struct {
	fills []clipBox
}

// fill notes an area filled: a path, a picture, a shading, cut to the
// clip in force.
func (l *paintLog) fill(box, clip *clipBox) {
	if l == nil || box == nil {
		return
	}
	b := *box
	if clip != nil {
		b.x0, b.y0 = math.Max(b.x0, clip.x0), math.Max(b.y0, clip.y0)
		b.x1, b.y1 = math.Min(b.x1, clip.x1), math.Min(b.y1, clip.y1)
	}
	if b.x1 <= b.x0 || b.y1 <= b.y0 {
		// Nothing of it is seen; it still counts in the order.
		b = clipBox{}
	}
	l.fills = append(l.fills, b)
}

// paintedOver reports whether the page fills an area over the place of
// run b after it has drawn run a and before it draws b: b's text,
// written where a's is, would lie under it. The place is the middle of
// the run's letters — a rule under a word, or a line through it, covers
// no letter; a background does.
func paintedOver(a, b *TextRun) bool {
	if a.paint == nil || a.paint != b.paint || b.painted <= a.painted {
		return false
	}
	y := b.Y - 0.3*b.FontSize
	x0, x1 := b.X, b.X+b.Width
	if x1 < x0 {
		x0, x1 = x1, x0
	}
	for _, f := range a.paint.fills[a.painted:b.painted] {
		if f.y0 <= y && y <= f.y1 && f.x0 < x1 && x0 < f.x1 && f.y1-f.y0 >= 0.5*b.FontSize {
			return true
		}
	}
	return false
}

// clipWithin is the clip a page has once the path is made one, inside
// the clip it had. A path that cuts away nothing of the page leaves the
// clip as it was: a producer that begins every piece of text by
// clipping to the whole sheet has set its text in no box.
func (p *pathBox) clipWithin(outer *clipBox, mediaBox *[4]float64) *clipBox {
	if !p.any {
		return outer
	}
	box := clipBox{p.x0, p.y0, p.x1, p.y1}
	if mediaBox != nil {
		// From the page's own coordinates to points from its top-left,
		// as a run's X and Y are given.
		box = clipBox{p.x0 - mediaBox[0], mediaBox[3] - p.y1, p.x1 - mediaBox[0], mediaBox[3] - p.y0}
		w, h := mediaBox[2]-mediaBox[0], mediaBox[3]-mediaBox[1]
		if outer == nil && box.x0 <= clipTolerance && box.y0 <= clipTolerance &&
			box.x1 >= w-clipTolerance && box.y1 >= h-clipTolerance {
			return nil
		}
	}
	if outer != nil {
		box.x0, box.y0 = math.Max(box.x0, outer.x0), math.Max(box.y0, outer.y0)
		box.x1, box.y1 = math.Min(box.x1, outer.x1), math.Min(box.y1, outer.y1)
		if box.x1 < box.x0 {
			box.x1 = box.x0
		}
		if box.y1 < box.y0 {
			box.y1 = box.y0
		}
		if outer.same(&box) {
			return outer
		}
	}
	return &box
}
