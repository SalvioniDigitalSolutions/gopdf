package gopdf

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// AnnotType classifies an annotation.
type AnnotType string

const (
	AnnotText           AnnotType = "Text" // a sticky note
	AnnotLink           AnnotType = "Link"
	AnnotHighlight      AnnotType = "Highlight"
	AnnotUnderline      AnnotType = "Underline"
	AnnotStrikeOut      AnnotType = "StrikeOut"
	AnnotSquiggly       AnnotType = "Squiggly"
	AnnotSquare         AnnotType = "Square"
	AnnotCircle         AnnotType = "Circle"
	AnnotFreeText       AnnotType = "FreeText"
	AnnotLine           AnnotType = "Line"
	AnnotPolygon        AnnotType = "Polygon"
	AnnotPolyLine       AnnotType = "PolyLine"
	AnnotStamp          AnnotType = "Stamp"
	AnnotCaret          AnnotType = "Caret"
	AnnotInk            AnnotType = "Ink"
	AnnotRedact         AnnotType = "Redact"
	AnnotWatermark      AnnotType = "Watermark"
	AnnotFileAttachment AnnotType = "FileAttachment"
	AnnotSound          AnnotType = "Sound"
	AnnotMovie          AnnotType = "Movie"
	AnnotScreen         AnnotType = "Screen"
	AnnotPrinterMark    AnnotType = "PrinterMark"
	AnnotTrapNet        AnnotType = "TrapNet"
	Annot3D             AnnotType = "3D"
	AnnotRichMedia      AnnotType = "RichMedia"
	AnnotWidget         AnnotType = "Widget" // a form field control
	AnnotPopup          AnnotType = "Popup"
	AnnotOther          AnnotType = "Other"
)

// Annotation describes an annotation found on a page.
type Annotation struct {
	// Type is the annotation's subtype.
	Type AnnotType
	// Rect is its rectangle in points, from the top-left of the page.
	Rect [4]float64
	// Contents is the note text, where the annotation has any.
	Contents string
	// Author is the /T entry, the name shown as the note's author.
	Author string
	// Color is the annotation's colour, if it declares one.
	Color *Color
	// InteriorColor is the /IC fill colour for shapes and redact annotations.
	InteriorColor *Color
	// URL is a link annotation's destination.
	URL string
	// Action is the annotation's /A action dictionary, if any.
	Action *Action
	// AdditionalActions holds the annotation's /AA trigger actions (§12.6.3), if any.
	AdditionalActions *AnnotActions
	// StampName is the /Name entry on Stamp, Text, or FileAttachment annotations.
	StampName string
	// Line holds [x1, y1, x2, y2] in top-left points for AnnotLine.
	Line [4]float64
	// Vertices holds polygon/polyline vertices in top-left points.
	Vertices [][2]float64
	// InkList holds freehand strokes in top-left points for AnnotInk.
	InkList [][][2]float64
	// OverlayText holds /OverlayText for AnnotRedact.
	OverlayText string
	// Measure holds the optional /Measure dictionary (§12.9) on measuring annotations.
	Measure *MeasureDict
	// Subject (/Subj), Name (/NM), Modified (/M), and Flags (/F) carry standard
	// annotation metadata (ISO 32000-1 Tables 164 & 170).
	Subject  string
	Name     string
	Modified time.Time
	Flags    int
	// BorderStyle holds the optional /BS border style dictionary (Table 166).
	BorderStyle *BorderStyle
	// LineEndings holds /LE start and end styles for Line/PolyLine annotations.
	LineEndings [2]string
	// ReplyTo holds the parent annotation's /NM (or /Contents) from /IRT,
	// ReplyType holds /RT ("R" or "Group"), and State / StateModel hold review status.
	ReplyTo    string
	ReplyType  string
	State      string
	StateModel string
	// HasPopup and PopupOpen report a linked /Popup annotation.
	HasPopup  bool
	PopupOpen bool
	// AssociatedFiles holds PDF 2.0 /AF associated files attached to this
	// annotation (ISO 32000-2 §14.13).
	AssociatedFiles []AssociatedFile
	// Page is the 0-based index of the page it belongs to.
	Page int

	ref Ref // the source object, for removal
}

// Annotations lists the annotations on a page, in the order the file
// stores them.
func (r *Reader) Annotations(page int) ([]Annotation, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	arr, _ := r.resolve(r.pages[page].dict["Annots"]).(Array)
	pageH := r.pages[page].mediaBox[3]
	pageLLX := r.pages[page].mediaBox[0]
	out := make([]Annotation, 0, len(arr))
	for _, entry := range arr {
		d, ok := r.resolve(entry).(Dict)
		if !ok {
			continue
		}
		a := Annotation{Page: page, Type: AnnotOther}
		if sub, ok := r.resolve(d["Subtype"]).(Name); ok {
			switch AnnotType(sub) {
			case AnnotText, AnnotLink, AnnotHighlight, AnnotUnderline,
				AnnotStrikeOut, AnnotSquiggly, AnnotSquare, AnnotCircle,
				AnnotFreeText, AnnotLine, AnnotPolygon, AnnotPolyLine,
				AnnotStamp, AnnotCaret, AnnotInk, AnnotRedact,
				AnnotWatermark, AnnotFileAttachment, AnnotSound, AnnotMovie,
				AnnotScreen, AnnotPrinterMark, AnnotTrapNet, Annot3D,
				AnnotRichMedia, AnnotWidget, AnnotPopup:
				a.Type = AnnotType(sub)
			}
		}
		a.Rect = topLeftRect(r, rectOf(r, d["Rect"]), page)
		if s, ok := r.resolve(d["Contents"]).(String); ok {
			a.Contents = decodeTextString(s)
		}
		if s, ok := r.resolve(d["T"]).(String); ok {
			a.Author = decodeTextString(s)
		}
		if s, ok := r.resolve(d["Subj"]).(String); ok {
			a.Subject = decodeTextString(s)
		}
		if s, ok := r.resolve(d["NM"]).(String); ok {
			a.Name = decodeTextString(s)
		}
		if s, ok := r.resolve(d["M"]).(String); ok {
			a.Modified = parsePDFDate(decodeTextString(s))
		}
		if flg, ok := toInt(r.resolve(d["F"])); ok {
			a.Flags = flg
		}
		if bs := parseBorderStyle(r, d["BS"]); bs != nil {
			a.BorderStyle = bs
		}
		if le, ok := r.resolve(d["LE"]).(Array); ok && len(le) >= 2 {
			if n0, ok := r.resolve(le[0]).(Name); ok {
				a.LineEndings[0] = string(n0)
			}
			if n1, ok := r.resolve(le[1]).(Name); ok {
				a.LineEndings[1] = string(n1)
			}
		}
		if irt, ok := r.resolve(d["IRT"]).(Dict); ok {
			if nm, ok := r.resolve(irt["NM"]).(String); ok {
				a.ReplyTo = decodeTextString(nm)
			} else if cs, ok := r.resolve(irt["Contents"]).(String); ok {
				a.ReplyTo = decodeTextString(cs)
			}
			a.ReplyType = "R"
			if rt, ok := r.resolve(d["RT"]).(Name); ok && rt != "" {
				a.ReplyType = string(rt)
			}
		}
		if st, ok := r.resolve(d["State"]).(String); ok {
			a.State = decodeTextString(st)
		}
		if sm, ok := r.resolve(d["StateModel"]).(String); ok {
			a.StateModel = decodeTextString(sm)
		}
		if pop, ok := r.resolve(d["Popup"]).(Dict); ok {
			a.HasPopup = true
			a.PopupOpen, _ = r.resolve(pop["Open"]).(bool)
		}
		if c := colorFromArray(r, d["C"]); c != nil {
			a.Color = c
		}
		if ic := colorFromArray(r, d["IC"]); ic != nil {
			a.InteriorColor = ic
		}
		if n, ok := r.resolve(d["Name"]).(Name); ok {
			a.StampName = string(n)
		}
		if s, ok := r.resolve(d["OverlayText"]).(String); ok {
			a.OverlayText = decodeTextString(s)
		}
		if m, has := d["Measure"]; has {
			a.Measure = parseMeasureDict(r, m)
		}
		if d["AF"] != nil {
			a.AssociatedFiles = r.readAFArray(d["AF"], page)
		}
		if l := floatArray(r, d["L"]); len(l) >= 4 {
			a.Line = [4]float64{l[0] - pageLLX, pageH - l[1], l[2] - pageLLX, pageH - l[3]}
		}
		if v := floatArray(r, d["Vertices"]); len(v) >= 2 {
			pts := make([][2]float64, 0, len(v)/2)
			for i := 0; i+1 < len(v); i += 2 {
				pts = append(pts, [2]float64{v[i] - pageLLX, pageH - v[i+1]})
			}
			a.Vertices = pts
		}
		if il, ok := r.resolve(d["InkList"]).(Array); ok {
			for _, st := range il {
				coords := floatArray(r, st)
				if len(coords) < 2 {
					continue
				}
				pts := make([][2]float64, 0, len(coords)/2)
				for i := 0; i+1 < len(coords); i += 2 {
					pts = append(pts, [2]float64{coords[i] - pageLLX, pageH - coords[i+1]})
				}
				a.InkList = append(a.InkList, pts)
			}
		}
		if act := parseAction(r, d["A"]); act != nil {
			a.Action = act
			if act.Type == "URI" {
				a.URL = act.URI
			}
		}
		if aa := parseAnnotActions(r, d["AA"]); aa != nil {
			a.AdditionalActions = aa
		}
		if ref, ok := entry.(Ref); ok {
			a.ref = ref
		}
		out = append(out, a)
	}
	return out, nil
}

// colorFromArray reads a /C entry, which may be grey, RGB or CMYK.
func colorFromArray(r *Reader, v any) *Color {
	arr, ok := r.resolve(v).(Array)
	if !ok {
		return nil
	}
	comp := make([]float64, 0, len(arr))
	for _, e := range arr {
		f, ok := toFloat(r.resolve(e))
		if !ok {
			return nil
		}
		comp = append(comp, clamp01(f))
	}
	to8 := func(f float64) uint8 { return uint8(f*255 + 0.5) }
	switch len(comp) {
	case 1:
		return &Color{to8(comp[0]), to8(comp[0]), to8(comp[0])}
	case 3:
		return &Color{to8(comp[0]), to8(comp[1]), to8(comp[2])}
	case 4:
		// CMYK to RGB, the usual naive conversion.
		c, m, y, k := comp[0], comp[1], comp[2], comp[3]
		return &Color{
			to8((1 - c) * (1 - k)),
			to8((1 - m) * (1 - k)),
			to8((1 - y) * (1 - k)),
		}
	}
	return nil
}

// --- creating annotations ---

// NoteOptions configures an annotation being added to a page.
type NoteOptions struct {
	// Author is shown as the note's author in a viewer's comment list.
	Author string
	// Color tints the annotation; the zero value picks a sensible default
	// for the annotation's kind.
	Color Color
	// Opacity is the annotation's constant alpha, from 0 to 1. Zero means
	// the default for the kind.
	Opacity float64
	// Open shows a sticky note's popup immediately.
	Open bool
	// Subject (/Subj), Name (/NM), Modified (/M), and Flags (/F; defaults to 4
	// Print when 0) set standard annotation metadata.
	Subject  string
	Name     string
	Modified time.Time
	Flags    int
	// BorderStyle sets the optional /BS border style dictionary (Table 166).
	BorderStyle *BorderStyle
	// LineEndings sets /LE start/end markers on Line and PolyLine annotations
	// (e.g. "None", "OpenArrow", "ClosedArrow", "Circle", "Square", "Diamond").
	LineEndings [2]string
	// State and StateModel record review status (e.g. "Accepted" / "Review").
	State      string
	StateModel string
	// WithPopup creates a linked /Subtype /Popup annotation alongside this note.
	WithPopup bool
	// AdditionalActions attaches optional passive /AA trigger actions (§12.6.3).
	AdditionalActions *AnnotActions
}

// pendingAnnot is an annotation waiting to be written, with the optional
// appearance stream that makes it render identically everywhere.
type pendingAnnot struct {
	dict Dict
	// ap is the appearance stream's content; nil leaves the viewer to
	// draw the annotation itself, which is right for sticky notes.
	ap   []byte
	bbox [4]float64
	// apResources is the appearance stream's own resource dictionary,
	// self-contained so the annotation needs no external objects.
	apResources Dict

	popup   *pendingAnnot
	parent  *pendingAnnot
	replyTo *pendingAnnot

	// Deferred action and additional actions serialized with page/layer ref callbacks.
	action *Action
	aa     *AnnotActions
	doc    *Document

	num, apNum int // assigned at write time
	// structParent is the annotation's /StructParent key in a tagged
	// document, or 0 for none; assigned at write time.
	structParent int
}

// pdfPoint converts a top-left point on the page to PDF user-space coordinates,
// accounting for a non-zero MediaBox origin on imported or updated pages.
func (p *Page) pdfPoint(x, y float64) (float64, float64) {
	if p.mediaBox != nil {
		return p.mediaBox[0] + x, p.mediaBox[3] - y
	}
	return x, p.h - y
}

// annotBase builds the entries every annotation shares.
func annotBase(sub AnnotType, rect [4]float64, contents string, opts NoteOptions, c Color) Dict {
	flags := opts.Flags
	if flags == 0 {
		flags = 4 // print
	}
	d := Dict{
		"Type":    Name("Annot"),
		"Subtype": Name(string(sub)),
		"Rect":    Array{rect[0], rect[1], rect[2], rect[3]},
		"F":       int64(flags),
		"C": Array{
			float64(c.R) / 255, float64(c.G) / 255, float64(c.B) / 255,
		},
	}
	if contents != "" {
		d["Contents"] = String(textStringBytes(contents))
	}
	if opts.Author != "" {
		d["T"] = String(textStringBytes(opts.Author))
	}
	if opts.Subject != "" {
		d["Subj"] = String(textStringBytes(opts.Subject))
	}
	if opts.Name != "" {
		d["NM"] = String(textStringBytes(opts.Name))
	}
	if !opts.Modified.IsZero() {
		d["M"] = String(strings.Trim(pdfDate(opts.Modified), "()"))
	}
	if opts.Opacity > 0 && opts.Opacity < 1 {
		d["CA"] = opts.Opacity
	}
	if opts.BorderStyle != nil {
		d["BS"] = opts.BorderStyle.toDict()
	}
	if opts.State != "" {
		d["State"] = String(textStringBytes(opts.State))
		sm := opts.StateModel
		if sm == "" {
			sm = "Review"
		}
		d["StateModel"] = String(textStringBytes(sm))
	}
	return d
}

// quadPoints describes the region a text-markup annotation covers, in the
// corner order the specification requires.
func quadPoints(r [4]float64) Array {
	return Array{
		r[0], r[3], r[2], r[3],
		r[0], r[1], r[2], r[1],
	}
}

// markupAppearance draws a text-markup annotation into its own bounding
// box. The blend mode and alpha live in the appearance's own resource
// dictionary, so the annotation needs no external objects.
func markupAppearance(sub AnnotType, w, h float64, c Color, alpha float64) []byte {
	var b strings.Builder
	b.WriteString("/GS gs\n")
	fmt.Fprintf(&b, "%s rg\n", c.components())
	switch sub {
	case AnnotUnderline:
		fmt.Fprintf(&b, "0 0 %s %s re f\n", fl(w), fl(h*0.08+0.5))
	case AnnotStrikeOut:
		fmt.Fprintf(&b, "0 %s %s %s re f\n", fl(h*0.45), fl(w), fl(h*0.08+0.5))
	default: // Highlight
		fmt.Fprintf(&b, "0 0 %s %s re f\n", fl(w), fl(h))
	}
	_ = alpha
	return []byte(b.String())
}

// markupResources is the self-contained resource dictionary a markup
// appearance needs: one graphics state carrying its blend mode and alpha.
func markupResources(sub AnnotType, alpha float64) Dict {
	gs := Dict{"Type": Name("ExtGState"), "ca": alpha, "CA": alpha}
	if sub == AnnotHighlight {
		// Multiply keeps the text underneath legible.
		gs["BM"] = Name("Multiply")
	}
	return Dict{"ExtGState": Dict{"GS": gs}}
}

// addAnnotation is the shared entry point for the page-level helpers.
func (p *Page) addAnnotation(rect [4]float64, sub AnnotType, contents string,
	opts NoteOptions, defColor Color, defAlpha float64) *pendingAnnot {

	c := opts.Color
	if c == (Color{}) {
		c = defColor
	}
	alpha := opts.Opacity
	if alpha <= 0 || alpha > 1 {
		alpha = defAlpha
	}
	d := annotBase(sub, rect, contents, opts, c)
	pa := &pendingAnnot{
		dict: d,
		aa:   cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:  p.doc,
	}

	switch sub {
	case AnnotHighlight, AnnotUnderline, AnnotStrikeOut:
		d["QuadPoints"] = quadPoints(rect)
		w, h := rect[2]-rect[0], rect[3]-rect[1]
		pa.ap = markupAppearance(sub, w, h, c, alpha)
		pa.bbox = [4]float64{0, 0, w, h}
		pa.apResources = markupResources(sub, alpha)
	case AnnotText:
		d["Name"] = Name("Comment")
		if opts.Open {
			d["Open"] = true
		}
	case AnnotSquare, AnnotCircle:
		w, h := rect[2]-rect[0], rect[3]-rect[1]
		var b strings.Builder
		fmt.Fprintf(&b, "/GS gs\n%s RG 1 w\n", c.components())
		if sub == AnnotCircle {
			k := 0.5522847498
			cx, cy, rx, ry := w/2, h/2, w/2-0.5, h/2-0.5
			fmt.Fprintf(&b, "%s %s m\n", fl(cx+rx), fl(cy))
			fmt.Fprintf(&b, "%s %s %s %s %s %s c\n", fl(cx+rx), fl(cy+ry*k), fl(cx+rx*k), fl(cy+ry), fl(cx), fl(cy+ry))
			fmt.Fprintf(&b, "%s %s %s %s %s %s c\n", fl(cx-rx*k), fl(cy+ry), fl(cx-rx), fl(cy+ry*k), fl(cx-rx), fl(cy))
			fmt.Fprintf(&b, "%s %s %s %s %s %s c\n", fl(cx-rx), fl(cy-ry*k), fl(cx-rx*k), fl(cy-ry), fl(cx), fl(cy-ry))
			fmt.Fprintf(&b, "%s %s %s %s %s %s c S\n", fl(cx+rx*k), fl(cy-ry), fl(cx+rx), fl(cy-ry*k), fl(cx+rx), fl(cy))
		} else {
			fmt.Fprintf(&b, "0.5 0.5 %s %s re S\n", fl(w-1), fl(h-1))
		}
		pa.ap = []byte(b.String())
		pa.bbox = [4]float64{0, 0, w, h}
		pa.apResources = markupResources(sub, alpha)
	}
	return pa
}

// Default colours for each annotation kind.
var (
	defaultHighlight = Color{255, 235, 60}
	defaultNote      = Color{255, 210, 70}
	defaultMarkup    = Color{220, 50, 50}
)

// AddHighlight marks a rectangle as highlighted. Position it over the text
// you want to mark — Reader.PageText and the editing API report where text
// sits.
func (p *Page) AddHighlight(x, y, w, h float64, contents string, opts NoteOptions) {
	p.annots = append(p.annots, p.addAnnotation(p.pdfRect(x, y, w, h),
		AnnotHighlight, contents, opts, defaultHighlight, 0.4))
}

// AddUnderline draws an underline annotation across a rectangle.
func (p *Page) AddUnderline(x, y, w, h float64, contents string, opts NoteOptions) {
	p.annots = append(p.annots, p.addAnnotation(p.pdfRect(x, y, w, h),
		AnnotUnderline, contents, opts, defaultMarkup, 1))
}

// AddStrikeOut draws a strike-through annotation across a rectangle.
func (p *Page) AddStrikeOut(x, y, w, h float64, contents string, opts NoteOptions) {
	p.annots = append(p.annots, p.addAnnotation(p.pdfRect(x, y, w, h),
		AnnotStrikeOut, contents, opts, defaultMarkup, 1))
}

// AddNote attaches a sticky note at a point. Viewers draw their own icon
// and show the text when it is opened.
func (p *Page) AddNote(x, y float64, contents string, opts NoteOptions) {
	const icon = 20
	pa := p.addAnnotation(p.pdfRect(x, y, icon, icon), AnnotText, contents, opts, defaultNote, 1)
	p.annots = append(p.annots, pa)
	p.attachPopup(pa, x, y, opts)
}

// AddSquareAnnotation outlines a rectangle as an annotation, which stays
// selectable and removable rather than becoming part of the page.
func (p *Page) AddSquareAnnotation(x, y, w, h float64, contents string, opts NoteOptions) {
	p.annots = append(p.annots, p.addAnnotation(p.pdfRect(x, y, w, h),
		AnnotSquare, contents, opts, defaultMarkup, 1))
}

// AddCircleAnnotation outlines an ellipse as an annotation.
func (p *Page) AddCircleAnnotation(x, y, w, h float64, contents string, opts NoteOptions) {
	p.annots = append(p.annots, p.addAnnotation(p.pdfRect(x, y, w, h),
		AnnotCircle, contents, opts, defaultMarkup, 1))
}

// AddSquiggly draws a squiggly underline annotation across a rectangle.
func (p *Page) AddSquiggly(x, y, w, h float64, contents string, opts NoteOptions) {
	rect := p.pdfRect(x, y, w, h)
	c := opts.Color
	if c == (Color{}) {
		c = defaultMarkup
	}
	alpha := opts.Opacity
	if alpha <= 0 || alpha > 1 {
		alpha = 1
	}
	d := annotBase(AnnotSquiggly, rect, contents, opts, c)
	d["QuadPoints"] = quadPoints(rect)
	var b strings.Builder
	fmt.Fprintf(&b, "/GS gs\n%s RG 0.8 w\n", c.components())
	amp := 1.5
	step := 3.0
	fmt.Fprintf(&b, "0 %s m\n", fl(amp))
	if !math.IsNaN(w) && !math.IsInf(w, 0) && w > 0 {
		for idx := 1; ; idx++ {
			px := float64(idx) * step
			py := amp
			if idx%2 == 1 {
				py = 0
			}
			cx := px
			if cx > w {
				cx = w
			}
			fmt.Fprintf(&b, "%s %s l\n", fl(cx), fl(py))
			if px >= w {
				break
			}
		}
	}
	b.WriteString("S\n")
	p.annots = append(p.annots, &pendingAnnot{
		dict:        d,
		ap:          []byte(b.String()),
		bbox:        [4]float64{0, 0, w, h},
		apResources: markupResources(AnnotSquiggly, alpha),
		aa:          cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:         p.doc,
	})
}

// AddFreeText adds a FreeText annotation (ISO 32000-1 §12.5.6.6).
func (p *Page) AddFreeText(x, y, w, h float64, text string, opts NoteOptions) {
	rect := p.pdfRect(x, y, w, h)
	c := opts.Color
	if c == (Color{}) {
		c = RGB(255, 250, 220)
	}
	d := annotBase(AnnotFreeText, rect, text, opts, c)
	const fontSize = 10.0
	d["DA"] = String("/Helv 10 Tf 0 0 0 rg")
	var b strings.Builder
	fmt.Fprintf(&b, "%s rg 0 0 %s %s re f 0 0 0 RG 0.5 w 0.25 0.25 %s %s re S\n",
		c.components(), fl(w), fl(h), fl(w-0.5), fl(h-0.5))
	if text != "" {
		pad := 3.0
		maxW := w - 2*pad
		if maxW < 4 {
			maxW = 4
		}
		lines := wrapFormLines(text, maxW, func(s string) float64 {
			return Helvetica.TextWidth(s, fontSize)
		})
		leading := fontSize * 1.2
		b.WriteString("q\n")
		fmt.Fprintf(&b, "0 0 %s %s re W n\n", fl(w), fl(h))
		fmt.Fprintf(&b, "BT\n/Helv %s Tf\n0 0 0 rg\n", fl(fontSize))
		ty := h - pad - fontSize*0.85
		for i, line := range lines {
			if ty < -fontSize {
				break
			}
			if i == 0 {
				fmt.Fprintf(&b, "%s %s Td\n", fl(pad), fl(ty))
			} else {
				fmt.Fprintf(&b, "0 %s Td\n", fl(-leading))
			}
			fmt.Fprintf(&b, "(%s) Tj\n", escapeString(winAnsiEncode(line)))
			ty -= leading
		}
		b.WriteString("ET\nQ\n")
	}
	res := Dict{
		"Font": Dict{
			"Helv": Dict{
				"Type":     Name("Font"),
				"Subtype":  Name("Type1"),
				"BaseFont": Name("Helvetica"),
				"Encoding": Name("WinAnsiEncoding"),
			},
		},
	}
	p.annots = append(p.annots, &pendingAnnot{
		dict:        d,
		ap:          []byte(b.String()),
		bbox:        [4]float64{0, 0, w, h},
		apResources: res,
		aa:          cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:         p.doc,
	})
}

// AddLineAnnotation adds a Line annotation between two points (top-left coordinates).
func (p *Page) AddLineAnnotation(x1, y1, x2, y2 float64, contents string, opts NoteOptions) {
	minX, maxX := x1, x2
	if minX > maxX {
		minX, maxX = maxX, minX
	}
	minY, maxY := y1, y2
	if minY > maxY {
		minY, maxY = maxY, minY
	}
	lw := 1.5
	if opts.BorderStyle != nil && opts.BorderStyle.Width > 0 && !math.IsNaN(opts.BorderStyle.Width) && !math.IsInf(opts.BorderStyle.Width, 0) {
		lw = opts.BorderStyle.Width
	}
	sz := lw * 4
	hasEnding := (opts.LineEndings[0] != "" && opts.LineEndings[0] != "None") ||
		(opts.LineEndings[1] != "" && opts.LineEndings[1] != "None")
	pad := math.Max(4.0, lw*1.5)
	if hasEnding {
		pad = math.Max(pad, sz+lw)
	}
	rect := p.pdfRect(minX-pad, minY-pad, (maxX-minX)+2*pad, (maxY-minY)+2*pad)
	c := opts.Color
	if c == (Color{}) {
		c = defaultMarkup
	}
	alpha := opts.Opacity
	if alpha <= 0 || alpha > 1 {
		alpha = 1
	}
	d := annotBase(AnnotLine, rect, contents, opts, c)
	px1, py1 := p.pdfPoint(x1, y1)
	px2, py2 := p.pdfPoint(x2, y2)
	d["L"] = Array{px1, py1, px2, py2}
	if opts.LineEndings[0] != "" || opts.LineEndings[1] != "" {
		le0, le1 := opts.LineEndings[0], opts.LineEndings[1]
		if le0 == "" {
			le0 = "None"
		}
		if le1 == "" {
			le1 = "None"
		}
		d["LE"] = Array{Name(le0), Name(le1)}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "/GS gs\n%s RG %s w\n", c.components(), fl(lw))
	if opts.BorderStyle != nil && opts.BorderStyle.Style == "D" && len(opts.BorderStyle.Dash) > 0 {
		b.WriteByte('[')
		for i, dv := range opts.BorderStyle.Dash {
			if i > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(fl(dv))
		}
		b.WriteString("] 0 d\n")
	}
	lx1, ly1 := px1-rect[0], py1-rect[1]
	lx2, ly2 := px2-rect[0], py2-rect[1]
	fmt.Fprintf(&b, "%s %s m %s %s l S\n", fl(lx1), fl(ly1), fl(lx2), fl(ly2))
	b.WriteString("[] 0 d\n")
	appendLineEndingAppearance(&b, opts.LineEndings[0], lx1, ly1, lx1-lx2, ly1-ly2, sz, c)
	appendLineEndingAppearance(&b, opts.LineEndings[1], lx2, ly2, lx2-lx1, ly2-ly1, sz, c)
	p.annots = append(p.annots, &pendingAnnot{
		dict:        d,
		ap:          []byte(b.String()),
		bbox:        [4]float64{0, 0, rect[2] - rect[0], rect[3] - rect[1]},
		apResources: markupResources(AnnotLine, alpha),
		aa:          cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:         p.doc,
	})
}

// AddPolygonAnnotation adds a closed Polygon annotation.
func (p *Page) AddPolygonAnnotation(pts [][2]float64, contents string, opts NoteOptions) {
	p.addPolyAnnot(AnnotPolygon, pts, contents, opts)
}

// AddPolyLineAnnotation adds an open PolyLine annotation.
func (p *Page) AddPolyLineAnnotation(pts [][2]float64, contents string, opts NoteOptions) {
	p.addPolyAnnot(AnnotPolyLine, pts, contents, opts)
}

func (p *Page) addPolyAnnot(sub AnnotType, pts [][2]float64, contents string, opts NoteOptions) {
	if len(pts) < 2 {
		return
	}
	minX, maxX := pts[0][0], pts[0][0]
	minY, maxY := pts[0][1], pts[0][1]
	for _, pt := range pts[1:] {
		if pt[0] < minX {
			minX = pt[0]
		}
		if pt[0] > maxX {
			maxX = pt[0]
		}
		if pt[1] < minY {
			minY = pt[1]
		}
		if pt[1] > maxY {
			maxY = pt[1]
		}
	}
	lw := 1.2
	if opts.BorderStyle != nil && opts.BorderStyle.Width > 0 && !math.IsNaN(opts.BorderStyle.Width) && !math.IsInf(opts.BorderStyle.Width, 0) {
		lw = opts.BorderStyle.Width
	}
	sz := lw * 4
	hasEnding := sub == AnnotPolyLine &&
		((opts.LineEndings[0] != "" && opts.LineEndings[0] != "None") ||
			(opts.LineEndings[1] != "" && opts.LineEndings[1] != "None"))
	pad := math.Max(2.0, lw*1.5)
	if hasEnding {
		pad = math.Max(4.0, sz+lw)
	}
	rect := p.pdfRect(minX-pad, minY-pad, (maxX-minX)+2*pad, (maxY-minY)+2*pad)
	c := opts.Color
	if c == (Color{}) {
		c = defaultMarkup
	}
	alpha := opts.Opacity
	if alpha <= 0 || alpha > 1 {
		alpha = 1
	}
	d := annotBase(sub, rect, contents, opts, c)
	if sub == AnnotPolyLine && (opts.LineEndings[0] != "" || opts.LineEndings[1] != "") {
		le0, le1 := opts.LineEndings[0], opts.LineEndings[1]
		if le0 == "" {
			le0 = "None"
		}
		if le1 == "" {
			le1 = "None"
		}
		d["LE"] = Array{Name(le0), Name(le1)}
	}
	verts := make(Array, 0, len(pts)*2)
	localPts := make([][2]float64, 0, len(pts))
	var b strings.Builder
	fmt.Fprintf(&b, "/GS gs\n%s RG %s w\n", c.components(), fl(lw))
	if opts.BorderStyle != nil && opts.BorderStyle.Style == "D" && len(opts.BorderStyle.Dash) > 0 {
		b.WriteByte('[')
		for i, dv := range opts.BorderStyle.Dash {
			if i > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(fl(dv))
		}
		b.WriteString("] 0 d\n")
	}
	for i, pt := range pts {
		px, py := p.pdfPoint(pt[0], pt[1])
		verts = append(verts, px, py)
		lx, ly := px-rect[0], py-rect[1]
		localPts = append(localPts, [2]float64{lx, ly})
		op := "l"
		if i == 0 {
			op = "m"
		}
		fmt.Fprintf(&b, "%s %s %s\n", fl(lx), fl(ly), op)
	}
	if sub == AnnotPolygon {
		b.WriteString("s\n")
	} else {
		b.WriteString("S\n")
	}
	if hasEnding {
		b.WriteString("[] 0 d\n")
		// Start marker points away from the first distinct subsequent vertex.
		for k := 1; k < len(localPts); k++ {
			dx, dy := localPts[0][0]-localPts[k][0], localPts[0][1]-localPts[k][1]
			if dx != 0 || dy != 0 {
				appendLineEndingAppearance(&b, opts.LineEndings[0], localPts[0][0], localPts[0][1], dx, dy, sz, c)
				break
			}
		}
		// End marker points away from the last distinct preceding vertex.
		last := len(localPts) - 1
		for k := last - 1; k >= 0; k-- {
			dx, dy := localPts[last][0]-localPts[k][0], localPts[last][1]-localPts[k][1]
			if dx != 0 || dy != 0 {
				appendLineEndingAppearance(&b, opts.LineEndings[1], localPts[last][0], localPts[last][1], dx, dy, sz, c)
				break
			}
		}
	}
	d["Vertices"] = verts
	p.annots = append(p.annots, &pendingAnnot{
		dict:        d,
		ap:          []byte(b.String()),
		bbox:        [4]float64{0, 0, rect[2] - rect[0], rect[3] - rect[1]},
		apResources: markupResources(sub, alpha),
		aa:          cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:         p.doc,
	})
}

// AddStamp adds a rubber-stamp annotation (e.g., "Approved", "Draft", "Confidential").
func (p *Page) AddStamp(x, y, w, h float64, stampName, contents string, opts NoteOptions) {
	rect := p.pdfRect(x, y, w, h)
	c := opts.Color
	if c == (Color{}) {
		c = defaultMarkup
	}
	alpha := opts.Opacity
	if alpha <= 0 || alpha > 1 {
		alpha = 0.85
	}
	if stampName == "" {
		stampName = "Draft"
	}
	d := annotBase(AnnotStamp, rect, contents, opts, c)
	d["Name"] = Name(stampName)
	var b strings.Builder
	fmt.Fprintf(&b, "/GS gs\n%s RG 2 w 2 2 %s %s re S\n", c.components(), fl(w-4), fl(h-4))
	label := strings.ToUpper(stampName)
	availW := w - 6
	availH := h - 4
	fontSize := availH * 0.65
	if fontSize > 24 {
		fontSize = 24
	}
	if availW > 0 {
		if tw := HelveticaBold.TextWidth(label, fontSize); tw > availW && tw > 0 {
			fontSize = fontSize * availW / tw
		}
	}
	if fontSize < 0.5 {
		fontSize = 0.5
	}
	tw := HelveticaBold.TextWidth(label, fontSize)
	tx := (w - tw) / 2
	if tx < 2 {
		tx = 2
	}
	ty := (h - fontSize*0.72) / 2
	if ty < 2 {
		ty = 2
	}
	b.WriteString("q\n")
	fmt.Fprintf(&b, "0 0 %s %s re W n\n", fl(w), fl(h))
	fmt.Fprintf(&b, "BT\n/HelvB %s Tf\n%s rg\n%s %s Td\n(%s) Tj\nET\nQ\n",
		fl(fontSize), c.components(), fl(tx), fl(ty), escapeString(winAnsiEncode(label)))
	res := markupResources(AnnotStamp, alpha)
	res["Font"] = Dict{
		"HelvB": Dict{
			"Type":     Name("Font"),
			"Subtype":  Name("Type1"),
			"BaseFont": Name("Helvetica-Bold"),
			"Encoding": Name("WinAnsiEncoding"),
		},
	}
	p.annots = append(p.annots, &pendingAnnot{
		dict:        d,
		ap:          []byte(b.String()),
		bbox:        [4]float64{0, 0, w, h},
		apResources: res,
		aa:          cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:         p.doc,
	})
}

// AddCaret adds a Caret text-insertion annotation.
func (p *Page) AddCaret(x, y, w, h float64, contents string, opts NoteOptions) {
	rect := p.pdfRect(x, y, w, h)
	c := opts.Color
	if c == (Color{}) {
		c = RGB(0, 120, 215)
	}
	d := annotBase(AnnotCaret, rect, contents, opts, c)
	var b strings.Builder
	fmt.Fprintf(&b, "%s rg 0 0 m %s %s l %s 0 l f\n", c.components(), fl(w/2), fl(h), fl(w))
	p.annots = append(p.annots, &pendingAnnot{
		dict: d,
		ap:   []byte(b.String()),
		bbox: [4]float64{0, 0, w, h},
		aa:   cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:  p.doc,
	})
}

// AddInk adds a freehand Ink annotation with one or more polyline strokes.
func (p *Page) AddInk(strokes [][][2]float64, contents string, opts NoteOptions) {
	var minX, maxX, minY, maxY float64
	first := true
	for _, s := range strokes {
		for _, pt := range s {
			if first {
				minX, maxX, minY, maxY, first = pt[0], pt[0], pt[1], pt[1], false
				continue
			}
			if pt[0] < minX {
				minX = pt[0]
			}
			if pt[0] > maxX {
				maxX = pt[0]
			}
			if pt[1] < minY {
				minY = pt[1]
			}
			if pt[1] > maxY {
				maxY = pt[1]
			}
		}
	}
	if first {
		return
	}
	lw := 1.5
	if opts.BorderStyle != nil && opts.BorderStyle.Width > 0 && !math.IsNaN(opts.BorderStyle.Width) && !math.IsInf(opts.BorderStyle.Width, 0) {
		lw = opts.BorderStyle.Width
	}
	pad := math.Max(2.0, lw*1.5)
	rect := p.pdfRect(minX-pad, minY-pad, (maxX-minX)+2*pad, (maxY-minY)+2*pad)
	c := opts.Color
	if c == (Color{}) {
		c = RGB(20, 60, 180)
	}
	alpha := opts.Opacity
	if alpha <= 0 || alpha > 1 {
		alpha = 1
	}
	d := annotBase(AnnotInk, rect, contents, opts, c)
	inkList := make(Array, 0, len(strokes))
	var b strings.Builder
	fmt.Fprintf(&b, "/GS gs\n%s RG %s w 1 J 1 j\n", c.components(), fl(lw))
	for _, s := range strokes {
		if len(s) < 2 {
			continue
		}
		arr := make(Array, 0, len(s)*2)
		for i, pt := range s {
			px, py := p.pdfPoint(pt[0], pt[1])
			arr = append(arr, px, py)
			op := "l"
			if i == 0 {
				op = "m"
			}
			fmt.Fprintf(&b, "%s %s %s\n", fl(px-rect[0]), fl(py-rect[1]), op)
		}
		b.WriteString("S\n")
		inkList = append(inkList, arr)
	}
	d["InkList"] = inkList
	p.annots = append(p.annots, &pendingAnnot{
		dict:        d,
		ap:          []byte(b.String()),
		bbox:        [4]float64{0, 0, rect[2] - rect[0], rect[3] - rect[1]},
		apResources: markupResources(AnnotInk, alpha),
		aa:          cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:         p.doc,
	})
}

// AddRedactAnnotation marks a region for redaction (ISO 32000-1 §12.5.6.23).
func (p *Page) AddRedactAnnotation(x, y, w, h float64, overlayText string, opts NoteOptions) {
	rect := p.pdfRect(x, y, w, h)
	c := opts.Color
	if c == (Color{}) {
		c = RGB(220, 0, 0)
	}
	d := annotBase(AnnotRedact, rect, "", opts, c)
	d["IC"] = Array{0.0, 0.0, 0.0}
	d["QuadPoints"] = quadPoints(rect)
	if overlayText != "" {
		d["OverlayText"] = String(textStringBytes(overlayText))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "/GS gs\n%s RG 1 w [3 2] 0 d 0.5 0.5 %s %s re S\n", c.components(), fl(w-1), fl(h-1))
	p.annots = append(p.annots, &pendingAnnot{
		dict:        d,
		ap:          []byte(b.String()),
		bbox:        [4]float64{0, 0, w, h},
		apResources: markupResources(AnnotRedact, 0.9),
		aa:          cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:         p.doc,
	})
}

// AddWatermarkAnnotation adds a Watermark annotation (ISO 32000-1 §12.5.6.22).
func (p *Page) AddWatermarkAnnotation(x, y, w, h float64, contents string, opts NoteOptions) {
	rect := p.pdfRect(x, y, w, h)
	c := opts.Color
	if c == (Color{}) {
		c = RGB(160, 160, 160)
	}
	alpha := opts.Opacity
	if alpha <= 0 || alpha > 1 {
		alpha = 0.35
	}
	d := annotBase(AnnotWatermark, rect, contents, opts, c)
	var b strings.Builder
	fmt.Fprintf(&b, "/GS gs\n%s rg 0 0 %s %s re f\n", c.components(), fl(w), fl(h))
	p.annots = append(p.annots, &pendingAnnot{
		dict:        d,
		ap:          []byte(b.String()),
		bbox:        [4]float64{0, 0, w, h},
		apResources: markupResources(AnnotWatermark, alpha),
		aa:          cloneAnnotActionsForDoc(opts.AdditionalActions, p.doc),
		doc:         p.doc,
	})
}

// AddActionLink adds a clickable Link annotation bound to any PDF Action.
func (p *Page) AddActionLink(x, y, w, h float64, action Action) {
	cp := action.withDoc(p.doc)
	p.links = append(p.links, link{x: x, y: y, w: w, h: h, action: &cp})
}

// writeAnnotation emits an annotation and, when it has one, the
// appearance stream that renders it.
func writeAnnotation(ow *offsetWriter, ctx *writeCtx, a *pendingAnnot,
	beginObj func(int), endObj func(), compress bool) error {
	return writeAnnotationWithPageRef(ow, ctx, a, beginObj, endObj, compress, nil)
}

// writeAnnotationWithPageRef emits an annotation and its optional appearance
// stream, resolving local GoTo destinations in deferred /A and /AA actions via
// pageRefFn (mapping 0-based page index to indirect page object number).
func writeAnnotationWithPageRef(ow *offsetWriter, ctx *writeCtx, a *pendingAnnot,
	beginObj func(int), endObj func(), compress bool, pageRefFn func(int) int) error {

	var litCtx, exactCtx writeCtx
	if ctx != nil {
		litCtx = *ctx
		exactCtx = *ctx
	}
	litCtx.refsAreLiteral = true
	exactCtx.exactReals = true

	var resolvePage func(int) any
	if pageRefFn != nil {
		resolvePage = func(idx int) any {
			if n := pageRefFn(idx); n > 0 {
				return Ref{Num: n}
			}
			return nil
		}
	}
	var layerRefFn func(string) any
	if a.doc != nil {
		layerRefFn = a.doc.layerRefLookup()
	}

	beginObj(a.num)
	ow.str("<<")
	for _, k := range sortedKeys(a.dict) {
		if (k == "A" && a.action != nil) || (k == "AA" && !a.aa.isEmpty()) {
			continue
		}
		ow.str(" ")
		writeName(ow, k)
		ow.str(" ")
		if k == "Measure" {
			writeValue(ow, a.dict[k], &exactCtx)
		} else {
			writeValue(ow, a.dict[k], ctx)
		}
	}
	if a.action != nil {
		ow.str(" /A ")
		writeValue(ow, a.action.toDictWith(resolvePage, layerRefFn), &litCtx)
	}
	if !a.aa.isEmpty() {
		ow.str(" /AA ")
		writeValue(ow, a.aa.toDictWith(resolvePage, layerRefFn), &litCtx)
	}
	if a.structParent > 0 {
		ow.printf(" /StructParent %d", a.structParent)
		if _, ok := a.dict["Contents"]; !ok {
			// ISO 14289-1 §7.18.1: a tagged annotation needs an alternate
			// description.
			ow.str(" /Contents ")
			ow.pdfString(annotFallbackContents(a.dict))
		}
	}
	if a.ap != nil {
		ow.printf(" /AP << /N %d 0 R >>", a.apNum)
	}
	if a.popup != nil && a.popup.num > 0 {
		ow.printf(" /Popup %d 0 R", a.popup.num)
	}
	if a.parent != nil && a.parent.num > 0 {
		ow.printf(" /Parent %d 0 R", a.parent.num)
	}
	if a.replyTo != nil && a.replyTo.num > 0 {
		ow.printf(" /IRT %d 0 R", a.replyTo.num)
	}
	ow.str(" >>\n")
	endObj()

	if a.ap == nil {
		return nil
	}
	beginObj(a.apNum)
	ow.skipStrEncrypt = false
	var extra strings.Builder
	fmt.Fprintf(&extra, "/Type /XObject /Subtype /Form /BBox [%s %s %s %s] ",
		fl(a.bbox[0]), fl(a.bbox[1]), fl(a.bbox[2]), fl(a.bbox[3]))
	if a.apResources != nil {
		extra.WriteString("/Resources ")
		writeValue(&extra, a.apResources, ctx)
		extra.WriteString(" ")
	}
	if err := ow.writeStream(extra.String(), a.ap, compress); err != nil {
		return err
	}
	endObj()
	return nil
}

// linkAnnotDict builds the dictionary for a link the drawing API created.
func linkAnnotDict(p *Page, l link) Dict {
	return linkAnnotDictWith(p, l, nil, nil, nil)
}

func linkAnnotDictWith(p *Page, l link, pageRefFn func(int) any, layerRefFn func(string) any, targetRefFn func(*Page) any) Dict {
	rect := p.pdfRect(l.x, l.y, l.w, l.h)
	d := Dict{
		"Type":    Name("Annot"),
		"Subtype": Name("Link"),
		"Rect":    Array{rect[0], rect[1], rect[2], rect[3]},
		"Border":  Array{int64(0), int64(0), int64(0)},
	}
	if l.action != nil {
		d["A"] = l.action.toDictWith(pageRefFn, layerRefFn)
	} else if l.url != "" {
		d["A"] = Dict{"S": Name("URI"), "URI": String(l.url)}
	} else if l.target != nil && targetRefFn != nil {
		if ref := targetRefFn(l.target); ref != nil {
			_, top := l.target.pdfPoint(0, l.targetY)
			d["Dest"] = Array{ref, Name("XYZ"), nil, top, nil}
		}
	}
	return d
}
