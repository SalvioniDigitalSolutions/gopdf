package gopdf

import (
	"fmt"
	"math"
	"strings"
)

// Rich Document Outlines (ISO 32000-1 §12.3.3, Table 153) and Rich Annotation
// Properties (ISO 32000-1 §12.5.6: /BS border styles, /LE line endings, /Subj,
// /NM, /M, /F, /IRT review replies, /State, /StateModel, and /Popup).

// --- Outline styling setters & typed Reader.Outlines() ---

// SetColor sets the RGB display colour (/C) of this outline item (Table 153).
func (o *Outline) SetColor(c Color) *Outline {
	cp := c
	o.color = &cp
	return o
}

// SetStyle sets bold and/or italic display flags (/F) on this outline item
// (ISO 32000-1 Table 153: bit 1 = italic, bit 2 = bold).
func (o *Outline) SetStyle(bold, italic bool) *Outline {
	o.bold = bold
	o.italic = italic
	return o
}

// SetClosed collapses this outline item's children initially (writes a negative
// /Count when the item has descendants).
func (o *Outline) SetClosed(closed bool) *Outline {
	o.closed = closed
	return o
}

// SetAction binds a PDF Action (/A) to this outline item instead of or in
// addition to a page destination.
func (o *Outline) SetAction(a Action) *Outline {
	var doc *Document
	if o.page != nil {
		doc = o.page.doc
	}
	cp := a.withDoc(doc)
	o.action = &cp
	return o
}

// OutlineItem describes one bookmark entry read from /Catalog /Outlines
// (ISO 32000-1 §12.3.3, Table 153).
type OutlineItem struct {
	Title    string
	Page     int          // 0-based target page index, or -1 if none/unresolved
	Dest     *Destination // explicit destination, if present
	DestName string       // named destination key, if /Dest is a string or name
	Action   *Action      // /A action dictionary, if present
	Color    *Color       // /C display RGB colour, if present
	Bold     bool         // /F bit 2
	Italic   bool         // /F bit 1
	Closed   bool         // true when /Count < 0
	Children []OutlineItem
}

// Outlines returns the document's hierarchical bookmark tree from
// /Catalog /Outlines (ISO 32000-1 §12.3.3).
func (r *Reader) Outlines() []OutlineItem {
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	root, ok := r.resolve(cat["Outlines"]).(Dict)
	if !ok {
		return nil
	}
	named := r.NamedDestinations()
	seen := make(map[Ref]bool)
	return r.readOutlineSiblings(root["First"], named, seen, 0)
}

func (r *Reader) readOutlineSiblings(first any, named map[string]Destination, seen map[Ref]bool, depth int) []OutlineItem {
	if depth > 32 || first == nil {
		return nil
	}
	var out []OutlineItem
	cur := first
	for cur != nil && len(out) < 4096 {
		if ref, ok := cur.(Ref); ok {
			if seen[ref] {
				break
			}
			seen[ref] = true
		}
		d, ok := r.resolve(cur).(Dict)
		if !ok {
			break
		}
		item := OutlineItem{Page: -1}
		if s, ok := r.resolve(d["Title"]).(String); ok {
			item.Title = decodeTextString(s)
		}
		if c := colorFromArray(r, d["C"]); c != nil {
			item.Color = c
		}
		if f, ok := toInt(r.resolve(d["F"])); ok {
			item.Italic = f&1 != 0
			item.Bold = f&2 != 0
		}
		if cnt, ok := toInt(r.resolve(d["Count"])); ok && cnt < 0 {
			item.Closed = true
		}
		if destObj := d["Dest"]; destObj != nil {
			switch dt := r.resolve(destObj).(type) {
			case String:
				item.DestName = decodeTextString(dt)
				if nd, ok := named[item.DestName]; ok {
					cp := nd
					item.Dest = &cp
					item.Page = nd.Page
				}
			case Name:
				item.DestName = string(dt)
				if nd, ok := named[item.DestName]; ok {
					cp := nd
					item.Dest = &cp
					item.Page = nd.Page
				}
			default:
				if dest, ok := r.parseDestination(destObj); ok {
					cp := dest
					item.Dest = &cp
					item.Page = dest.Page
				}
			}
		}
		if act := parseAction(r, d["A"]); act != nil {
			item.Action = act
			if item.Page < 0 && act.Type == "GoTo" {
				if act.Dest != nil {
					item.Page = act.Dest.Page
				} else if act.DestName != "" {
					if nd, ok := named[act.DestName]; ok {
						item.Page = nd.Page
					}
				}
			}
		}
		if d["First"] != nil {
			item.Children = r.readOutlineSiblings(d["First"], named, seen, depth+1)
		}
		out = append(out, item)
		cur = d["Next"]
	}
	return out
}

// --- Rich Annotation Helpers (/BS, /LE, /IRT, /Popup) ---

// BorderStyle describes an annotation's /BS border style dictionary
// (ISO 32000-1 §12.5.4, Table 166).
type BorderStyle struct {
	// Width is the border width in points (/W, defaults to 1).
	Width float64
	// Style is "S" (Solid), "D" (Dashed), "B" (Beveled), "I" (Inset), or
	// "U" (Underline).
	Style string
	// Dash holds the dash array (/D) when Style is "D".
	Dash []float64
}

func (bs *BorderStyle) toDict() Dict {
	if bs == nil {
		return nil
	}
	d := Dict{"Type": Name("Border")}
	if bs.Width >= 0 {
		d["W"] = bs.Width
	}
	st := bs.Style
	if st == "" {
		st = "S"
	}
	d["S"] = Name(st)
	if len(bs.Dash) > 0 {
		arr := make(Array, len(bs.Dash))
		for i, v := range bs.Dash {
			arr[i] = v
		}
		d["D"] = arr
	}
	return d
}

func parseBorderStyle(r *Reader, v any) *BorderStyle {
	d, ok := r.resolve(v).(Dict)
	if !ok {
		return nil
	}
	bs := &BorderStyle{Width: 1, Style: "S"}
	if w, ok := toFloat(r.resolve(d["W"])); ok {
		bs.Width = w
	}
	if s, ok := r.resolve(d["S"]).(Name); ok && s != "" {
		bs.Style = string(s)
	}
	if dash := floatArray(r, d["D"]); len(dash) > 0 {
		bs.Dash = dash
	}
	return bs
}

// attachPopup creates a linked /Subtype /Popup annotation for parent when
// opts.WithPopup is true.
func (p *Page) attachPopup(parent *pendingAnnot, x, y float64, opts NoteOptions) {
	if !opts.WithPopup || parent == nil {
		return
	}
	popRect := p.pdfRect(x+24, y, 180, 90)
	popDict := Dict{
		"Type":    Name("Annot"),
		"Subtype": Name("Popup"),
		"Rect":    Array{popRect[0], popRect[1], popRect[2], popRect[3]},
		"Open":    opts.Open,
	}
	pop := &pendingAnnot{dict: popDict, parent: parent}
	parent.popup = pop
	p.annots = append(p.annots, pop)
}

// AddReply attaches a sticky-note review reply linked via /IRT (/RT /R) to an
// existing annotation on this page whose NoteOptions.Name (/NM) equals
// parentName (ISO 32000-1 §12.5.6.2, Table 170).
func (p *Page) AddReply(parentName string, x, y float64, contents string, opts NoteOptions) error {
	var target *pendingAnnot
	for _, a := range p.annots {
		if nm, ok := a.dict["NM"].(String); ok && decodeTextString(nm) == parentName {
			target = a
			break
		}
	}
	if target == nil {
		return fmt.Errorf("gopdf: no annotation with Name %q on page to reply to", parentName)
	}
	const icon = 20
	pa := p.addAnnotation(p.pdfRect(x, y, icon, icon), AnnotText, contents, opts, defaultNote, 1)
	pa.replyTo = target
	pa.dict["RT"] = Name("R")
	p.annots = append(p.annots, pa)
	return nil
}

// appendLineEndingAppearance draws simple PDF line-ending symbols (OpenArrow,
// ClosedArrow, Circle, Square, Diamond) at tip (x2,y2) pointing along (dx,dy).
func appendLineEndingAppearance(b *strings.Builder, kind string, x, y, dx, dy, sz float64, c Color) {
	if kind == "" || kind == "None" {
		return
	}
	l := math.Hypot(dx, dy)
	if l == 0 {
		return
	}
	ux, uy := dx/l, dy/l
	px, py := -uy, ux
	switch kind {
	case "OpenArrow":
		bx, by := x-ux*sz, y-uy*sz
		fmt.Fprintf(b, "%s %s m %s %s l %s %s l S\n",
			fl(bx+px*sz*0.5), fl(by+py*sz*0.5), fl(x), fl(y), fl(bx-px*sz*0.5), fl(by-py*sz*0.5))
	case "ClosedArrow":
		bx, by := x-ux*sz, y-uy*sz
		fmt.Fprintf(b, "%s rg %s %s m %s %s l %s %s l h B\n",
			c.components(), fl(bx+px*sz*0.5), fl(by+py*sz*0.5), fl(x), fl(y), fl(bx-px*sz*0.5), fl(by-py*sz*0.5))
	case "Diamond":
		r := sz * 0.45
		fmt.Fprintf(b, "%s rg %s %s m %s %s l %s %s l %s %s l h B\n",
			c.components(), fl(x+r), fl(y), fl(x), fl(y+r), fl(x-r), fl(y), fl(x), fl(y-r))
	case "Square":
		r := sz * 0.4
		fmt.Fprintf(b, "%s rg %s %s %s %s re B\n", c.components(), fl(x-r), fl(y-r), fl(2*r), fl(2*r))
	case "Circle":
		r := sz * 0.4
		k := r * kappa
		fmt.Fprintf(b, "%s rg %s %s m %s %s %s %s %s %s c %s %s %s %s %s %s c %s %s %s %s %s %s c %s %s %s %s %s %s c h B\n",
			c.components(),
			fl(x+r), fl(y),
			fl(x+r), fl(y+k), fl(x+k), fl(y+r), fl(x), fl(y+r),
			fl(x-k), fl(y+r), fl(x-r), fl(y+k), fl(x-r), fl(y),
			fl(x-r), fl(y-k), fl(x-k), fl(y-r), fl(x), fl(y-r),
			fl(x+k), fl(y-r), fl(x+r), fl(y-k), fl(x+r), fl(y))
	}
}
