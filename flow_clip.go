package gopdf

import (
	"fmt"
	"math"
)

// A paragraph inside a box of its own.
//
// Where a page cuts its drawing to a box before it draws a piece of
// text — a cell of a table, a field of a form (clip.go) — the text is
// a paragraph of its own, and what is written there stays inside the
// box or is not seen. A row of such cells used to be read as one line
// and written again into the first cell's place: the rest of the row
// was in the file and cut away on the page, the rows of a budget blank
// but for their first column.
//
// A paragraph set in such a box is now kept to it. A replacement that
// would take a line more than the box holds, or reach past its side, has
// no room there, which is said the way a page with no room says it: the
// caller then takes its shorter stand-in, or covers the value.

// clip is the box the page cuts the paragraph to, nil where it cuts it
// to none. A paragraph's lines stand in one box (groupLines,
// continuesFlow).
func (f *Flow) clip() *clipBox {
	if len(f.lines) == 0 || len(f.lines[0].runs) == 0 {
		return nil
	}
	return f.lines[0].runs[0].clip
}

// clipRoom is how far past its box a line may reach and still be shown
// as the document showed it: the document's own lines often end on the
// edge, or a hair over it.
const clipRoom = 1.0

// outOfClip says how far a paragraph standing at s, its lines written
// as p has them (nil: as the document set them), leaves the box the
// page cuts it to, in points; nothing where it stays inside, or the
// page cuts it to no box.
//
// Down the page, it has left the box where its last baseline stands
// lower than the document set it and under the box's lower edge. Across
// it, where a line that is written again ends further right than the
// box does and than the line did.
func (f *Flow) outOfClip(s standing, p *flowPlan) (float64, bool) {
	box := f.clip()
	if box == nil || len(f.lines) == 0 {
		return 0, false
	}
	head := f.lines[0].runs[0]
	lines := s.lines
	if lines == 0 {
		lines = len(f.lines)
	}
	if !head.upright {
		// Text set at an angle is measured against no box: it keeps
		// its lines, its place and its length, or has no room.
		if lines > len(f.lines) || s.shift > 0.1 {
			return f.LineHeight, true
		}
	} else if f.LineHeight > 0 {
		was := f.Y + float64(len(f.lines)-1)*f.LineHeight
		now := f.Y + s.shift + float64(lines-1)*f.LineHeight
		if now > was+0.1 && now > box.y1+clipTolerance {
			return now - box.y1, true
		}
	}
	if p == nil {
		return 0, false
	}
	for i, reach := range p.reach {
		if p.keeps(i) {
			continue
		}
		// The line it is written at: its own, or the last for the lines
		// the paragraph has grown by.
		at := i
		if at >= len(f.lines) {
			at = len(f.lines) - 1
		}
		first := f.lines[at].runs[0]
		end := first.X + tsToPoints(first, reach)
		// Where the line ended as the document set it.
		stood := 0.0
		if i < len(f.lines) {
			for _, run := range f.lines[i].runs {
				stood = math.Max(stood, run.X+run.Width)
			}
		}
		if !head.upright {
			// Measured along its own baseline: no longer than the
			// line's runs were, set one after the other.
			was := 0.0
			if i < len(f.drawn) {
				was = f.drawn[i]
			}
			if over := tsToPoints(first, reach-was*kernSlack); over > clipRoom {
				return over, true
			}
			continue
		}
		if limit := math.Max(box.x1, stood) + clipRoom; end > limit {
			return end - limit, true
		}
	}
	return 0, false
}

// checkClips reports the first paragraph that has left the box its page
// cuts it to. The words are those of checkPageOverflow: for the caller
// it is the same thing, a replacement that has no room where its value
// stood.
func checkClips(flows []*Flow) error {
	for _, f := range flows {
		if by, out := f.outOfClip(f.stands(), f.lastPlan); out {
			return fmt.Errorf("gopdf: the text no longer fits the page: a paragraph set "+
				"in a box of its own (a table cell) now runs %.0f points out of it; "+
				"shorten the replacement", by)
		}
	}
	return nil
}

// matched reports whether a replacement set at the floor asked for (or
// the paragraph's own) is a stand-in that is matched and not read: one
// that may be set below the size the engine takes for legible
// (fitWidthFloor). A token meant to be read is not drawn narrower than
// the hair a line is allowed, in a box: alone on its line it was drawn
// as narrow as its value, at any cost to its letters, where the shorter
// stand-in or the caller's bar was the answer. A stand-in that only has
// to be found again is drawn into its value's place, as it always was.
func matched(floor float64, f *Flow) bool {
	at := floorOr(floor, f.fitFloor)
	return at > 0 && at < fitWidthFloor
}
