package gopdf

import (
	"bytes"
	"fmt"
	"image"
	"sort"
)

// Document-level navigation and interactive structures (ISO 32000-1
// §12.2–12.6): ViewerPreferences, PageLayout, PageMode, Named Destinations,
// Actions, OpenAction, Page Thumbnails, Collections/Portfolios, Article
// Threads, and Presentation Page Transitions.
//
// All structures are pure local PDF dictionary readers and writers — nothing
// ever triggers external commands or network I/O.

// --- Destinations (§12.3.2) ---

// Destination describes a target view inside a PDF document.
type Destination struct {
	// Page is the 0-based target page index, or -1 if unresolved.
	Page int
	// Fit is the view mode: "XYZ", "Fit", "FitH", "FitV", "FitR",
	// "FitB", "FitBH", or "FitBV".
	Fit string
	// Optional coordinate/zoom parameters (nil means PDF null / unchanged).
	Left   *float64
	Top    *float64
	Right  *float64
	Bottom *float64
	Zoom   *float64
}

type namedDest struct {
	name string
	page *Page
	y    float64
}

// AddNamedDestination registers a named destination pointing to y points
// from the top of page, written into the catalog's /Names /Dests name tree.
func (d *Document) AddNamedDestination(name string, page *Page, y float64) {
	if name == "" || page == nil {
		return
	}
	d.namedDests = append(d.namedDests, namedDest{name: name, page: page, y: y})
}

// NamedDestinations returns all named destinations declared in the document's
// catalog /Dests dictionary (PDF 1.1) and /Names /Dests name tree (PDF 1.2+).
func (r *Reader) NamedDestinations() map[string]Destination {
	out := make(map[string]Destination)
	cat := r.Catalog()
	if cat == nil {
		return out
	}
	// PDF 1.1 catalog /Dests dictionary.
	if dests, ok := r.resolve(cat["Dests"]).(Dict); ok {
		for k, v := range dests {
			if dest, ok := r.parseDestination(v); ok {
				out[string(k)] = dest
			}
		}
	}
	// PDF 1.2+ /Names /Dests name tree.
	if names, ok := r.resolve(cat["Names"]).(Dict); ok {
		for _, e := range r.nameTree(names["Dests"], 0) {
			if dest, ok := r.parseDestination(e.value); ok {
				out[e.key] = dest
			}
		}
	}
	return out
}

func (r *Reader) parseDestination(v any) (Destination, bool) {
	val := r.resolve(v)
	if d, ok := val.(Dict); ok {
		val = r.resolve(d["D"])
	}
	arr, ok := val.(Array)
	if !ok || len(arr) < 2 {
		return Destination{}, false
	}
	dest := Destination{Page: -1}
	switch p := arr[0].(type) {
	case Ref:
		dest.Page = r.pageIndexByRef(p)
	case int64:
		dest.Page = int(p)
	case int:
		dest.Page = p
	}
	if fit, ok := r.resolve(arr[1]).(Name); ok {
		dest.Fit = string(fit)
	}
	optFloat := func(idx int) *float64 {
		if idx >= len(arr) {
			return nil
		}
		if f, ok := toFloat(r.resolve(arr[idx])); ok {
			return &f
		}
		return nil
	}
	switch dest.Fit {
	case "XYZ":
		dest.Left = optFloat(2)
		dest.Top = optFloat(3)
		dest.Zoom = optFloat(4)
	case "FitH", "FitBH":
		dest.Top = optFloat(2)
	case "FitV", "FitBV":
		dest.Left = optFloat(2)
	case "FitR":
		dest.Left = optFloat(2)
		dest.Bottom = optFloat(3)
		dest.Right = optFloat(4)
		dest.Top = optFloat(5)
	}
	return dest, true
}

func (r *Reader) pageIndexByObjNum(objNum int) int {
	for i := range r.pages {
		if n, ok := r.pageObjectNumber(i); ok && n == objNum {
			return i
		}
	}
	return -1
}

func (r *Reader) pageIndexByRef(ref Ref) int {
	for i := range r.pages {
		if n, ok := r.pageObjectNumber(i); ok && n == ref.Num {
			if r.refFor(n) == ref {
				return i
			}
			return -1
		}
	}
	return -1
}

// SetNamedDestination adds or updates a named destination in an incremental
// update, pointing to y points from the top of the 0-based page.
func (u *Updater) SetNamedDestination(name string, page int, y float64) error {
	if name == "" {
		return fmt.Errorf("gopdf: empty destination name")
	}
	if page < 0 || page >= u.r.NumPages() {
		return fmt.Errorf("gopdf: page %d out of range", page)
	}
	pNum, ok := u.r.pageObjectNumber(page)
	if !ok {
		return fmt.Errorf("gopdf: page %d is not an indirect object", page)
	}
	pageH := u.r.pages[page].mediaBox[3]
	destArr := Array{u.refFor(pNum), Name("XYZ"), nil, pageH - y, nil}

	catNum, cat, err := u.catalogForEdit()
	if err != nil {
		return err
	}
	names := Dict{}
	if existing, ok := u.resolveForEdit(cat["Names"]).(Dict); ok {
		names = cloneDict(existing)
	}
	// Flatten existing /Dests entries (consulting pending updates), insert/replace name,
	// encode keys consistently with GoTo /D, and write a byte-order sorted leaf tree.
	type encodedDest struct {
		keyBytes []byte
		val      any
	}
	dedup := make(map[string]int)
	var items []encodedDest
	putEntry := func(k string, v any) {
		kb := textStringBytes(k)
		ks := string(kb)
		if idx, exists := dedup[ks]; exists {
			items[idx].val = v
			return
		}
		dedup[ks] = len(items)
		items = append(items, encodedDest{keyBytes: kb, val: v})
	}
	existing, err := u.nameTree(names["Dests"])
	if err != nil {
		return err
	}
	for _, e := range existing {
		putEntry(e.key, e.value)
	}
	putEntry(name, destArr)
	sort.Slice(items, func(i, j int) bool { return bytes.Compare(items[i].keyBytes, items[j].keyBytes) < 0 })
	arr := make(Array, 0, len(items)*2)
	for _, it := range items {
		arr = append(arr, String(it.keyBytes), it.val)
	}
	destTreeNum := u.add(Dict{"Names": arr})
	names["Dests"] = Ref{Num: destTreeNum}
	cat["Names"] = names
	u.set(catNum, cat)
	return nil
}

// --- ViewerPreferences, PageLayout, PageMode (§12.2) ---

// ViewerPreferences holds PDF catalog /ViewerPreferences settings (ISO 32000-1 §12.2).
type ViewerPreferences struct {
	HideToolbar           bool
	HideMenubar           bool
	HideWindowUI          bool
	FitWindow             bool
	CenterWindow          bool
	DisplayDocTitle       bool
	NonFullScreenPageMode string // UseNone, UseOutlines, UseThumbs, UseOC
	Direction             string // L2R or R2L
	ViewArea              string
	ViewClip              string
	PrintArea             string
	PrintClip             string
	PrintScaling          string // None or AppDefault
	Duplex                string // Simplex, DuplexFlipShortEdge, DuplexFlipLongEdge
	PickTrayByPDFSize     *bool
	NumCopies             int
}

func (vp ViewerPreferences) isEmpty() bool {
	return !vp.HideToolbar && !vp.HideMenubar && !vp.HideWindowUI &&
		!vp.FitWindow && !vp.CenterWindow && !vp.DisplayDocTitle &&
		vp.NonFullScreenPageMode == "" && vp.Direction == "" &&
		vp.ViewArea == "" && vp.ViewClip == "" &&
		vp.PrintArea == "" && vp.PrintClip == "" &&
		vp.PrintScaling == "" && vp.Duplex == "" &&
		vp.PickTrayByPDFSize == nil && vp.NumCopies <= 0
}

func (vp ViewerPreferences) toDict() Dict {
	d := Dict{}
	if vp.HideToolbar {
		d["HideToolbar"] = true
	}
	if vp.HideMenubar {
		d["HideMenubar"] = true
	}
	if vp.HideWindowUI {
		d["HideWindowUI"] = true
	}
	if vp.FitWindow {
		d["FitWindow"] = true
	}
	if vp.CenterWindow {
		d["CenterWindow"] = true
	}
	if vp.DisplayDocTitle {
		d["DisplayDocTitle"] = true
	}
	if vp.NonFullScreenPageMode != "" {
		d["NonFullScreenPageMode"] = Name(vp.NonFullScreenPageMode)
	}
	if vp.Direction != "" {
		d["Direction"] = Name(vp.Direction)
	}
	if vp.ViewArea != "" {
		d["ViewArea"] = Name(vp.ViewArea)
	}
	if vp.ViewClip != "" {
		d["ViewClip"] = Name(vp.ViewClip)
	}
	if vp.PrintArea != "" {
		d["PrintArea"] = Name(vp.PrintArea)
	}
	if vp.PrintClip != "" {
		d["PrintClip"] = Name(vp.PrintClip)
	}
	if vp.PrintScaling != "" {
		d["PrintScaling"] = Name(vp.PrintScaling)
	}
	if vp.Duplex != "" {
		d["Duplex"] = Name(vp.Duplex)
	}
	if vp.PickTrayByPDFSize != nil {
		d["PickTrayByPDFSize"] = *vp.PickTrayByPDFSize
	}
	if vp.NumCopies > 0 {
		d["NumCopies"] = int64(vp.NumCopies)
	}
	return d
}

// ViewerPreferences returns the document's /ViewerPreferences dictionary.
func (r *Reader) ViewerPreferences() ViewerPreferences {
	var vp ViewerPreferences
	cat := r.Catalog()
	if cat == nil {
		return vp
	}
	d, ok := r.resolve(cat["ViewerPreferences"]).(Dict)
	if !ok {
		return vp
	}
	vp.HideToolbar, _ = r.resolve(d["HideToolbar"]).(bool)
	vp.HideMenubar, _ = r.resolve(d["HideMenubar"]).(bool)
	vp.HideWindowUI, _ = r.resolve(d["HideWindowUI"]).(bool)
	vp.FitWindow, _ = r.resolve(d["FitWindow"]).(bool)
	vp.CenterWindow, _ = r.resolve(d["CenterWindow"]).(bool)
	vp.DisplayDocTitle, _ = r.resolve(d["DisplayDocTitle"]).(bool)
	nameStr := func(k Name) string {
		if n, ok := r.resolve(d[k]).(Name); ok {
			return string(n)
		}
		return ""
	}
	vp.NonFullScreenPageMode = nameStr("NonFullScreenPageMode")
	vp.Direction = nameStr("Direction")
	vp.ViewArea = nameStr("ViewArea")
	vp.ViewClip = nameStr("ViewClip")
	vp.PrintArea = nameStr("PrintArea")
	vp.PrintClip = nameStr("PrintClip")
	vp.PrintScaling = nameStr("PrintScaling")
	vp.Duplex = nameStr("Duplex")
	if b, ok := r.resolve(d["PickTrayByPDFSize"]).(bool); ok {
		vp.PickTrayByPDFSize = &b
	}
	if n, ok := toInt(r.resolve(d["NumCopies"])); ok {
		vp.NumCopies = n
	}
	return vp
}

// PageLayout returns the catalog's /PageLayout (e.g. "SinglePage", "OneColumn",
// "TwoColumnLeft", "TwoPageRight"), defaulting to "SinglePage".
func (r *Reader) PageLayout() string {
	if cat := r.Catalog(); cat != nil {
		if n, ok := r.resolve(cat["PageLayout"]).(Name); ok {
			return string(n)
		}
	}
	return "SinglePage"
}

// PageMode returns the catalog's /PageMode (e.g. "UseNone", "UseOutlines",
// "UseThumbs", "FullScreen", "UseOC", "UseAttachments"), defaulting to "UseNone".
func (r *Reader) PageMode() string {
	if cat := r.Catalog(); cat != nil {
		if n, ok := r.resolve(cat["PageMode"]).(Name); ok {
			return string(n)
		}
	}
	return "UseNone"
}

// SetViewerPreferences sets the catalog's /ViewerPreferences dictionary.
func (d *Document) SetViewerPreferences(vp ViewerPreferences) { d.viewerPrefs = &vp }

// SetPageLayout sets the catalog's /PageLayout entry.
func (d *Document) SetPageLayout(layout string) { d.pageLayout = layout }

// SetPageMode sets the catalog's /PageMode entry.
func (d *Document) SetPageMode(mode string) { d.pageMode = mode }

// SetViewerPreferences updates /ViewerPreferences in an incremental update.
func (u *Updater) SetViewerPreferences(vp ViewerPreferences) error {
	catNum, cat, err := u.catalogForEdit()
	if err != nil {
		return err
	}
	if vp.isEmpty() {
		delete(cat, "ViewerPreferences")
	} else {
		cat["ViewerPreferences"] = vp.toDict()
	}
	u.set(catNum, cat)
	return nil
}

// SetPageLayout updates /PageLayout in an incremental update.
func (u *Updater) SetPageLayout(layout string) error {
	catNum, cat, err := u.catalogForEdit()
	if err != nil {
		return err
	}
	if layout == "" {
		delete(cat, "PageLayout")
	} else {
		cat["PageLayout"] = Name(layout)
	}
	u.set(catNum, cat)
	return nil
}

// SetPageMode updates /PageMode in an incremental update.
func (u *Updater) SetPageMode(mode string) error {
	catNum, cat, err := u.catalogForEdit()
	if err != nil {
		return err
	}
	if mode == "" {
		delete(cat, "PageMode")
	} else {
		cat["PageMode"] = Name(mode)
	}
	u.set(catNum, cat)
	return nil
}

// --- Actions (§12.6) ---

// OCGStateChange describes one state transition inside a SetOCGState action
// (ISO 32000-1 §12.6.4.12): State is "ON", "OFF", or "Toggle".
type OCGStateChange struct {
	State  string
	Layers []string
}

// Action represents a PDF action dictionary (ISO 32000-1 §12.6.4).
type Action struct {
	// Type is the /S action subtype: "GoTo", "GoToR", "GoToE", "Launch",
	// "Thread", "URI", "Sound", "Movie", "Hide", "Named", "SubmitForm",
	// "ResetForm", "ImportData", "JavaScript", "SetOCGState", "Rendition",
	// "Trans", "GoTo3DView", or "RichMediaExecute".
	Type string
	// URI is the target URL for URI or SubmitForm actions.
	URI string
	// File is the target file specification string for GoToR, GoToE, Launch,
	// Thread, or ImportData.
	File string
	// Named is the action name for Named actions (e.g., "NextPage", "PrevPage", "FirstPage", "LastPage").
	Named string
	// JavaScript is the script text for JavaScript or Rendition actions.
	JavaScript string
	// DestName is a named destination string for GoTo / GoToR / GoToE.
	DestName string
	// Dest is an explicit destination for GoTo / GoToR / GoToE.
	Dest *Destination
	// Fields lists field names for ResetForm, SubmitForm, or Hide actions.
	Fields []string
	// Flags holds the /Flags bitmask for ResetForm or SubmitForm.
	Flags int
	// Hide holds the /H flag for Hide actions (default true).
	Hide bool
	// NewWindow holds the optional /NewWindow boolean for GoToR/Launch.
	NewWindow *bool
	// ThreadTitle and ThreadIndex / BeadIndex describe Thread actions (§12.6.4.6).
	ThreadTitle string
	ThreadIndex int
	BeadIndex   int
	// Volume, Synchronous, Repeat, Mix describe Sound actions (§12.6.4.8).
	Volume      float64
	Synchronous bool
	Repeat      bool
	Mix         bool
	// MovieTitle and Operation describe Movie actions (§12.6.4.9: "Play", "Stop", "Pause", "Resume").
	MovieTitle string
	Operation  string
	// OCGStates and PreserveRB describe SetOCGState actions (§12.6.4.12).
	OCGStates  []OCGStateChange
	PreserveRB bool
	// RenditionOp (0..4) and RenditionName describe Rendition actions (§12.6.4.13).
	RenditionOp   int
	RenditionName string
	// Transition holds /Trans for Trans actions (§12.6.4.14).
	Transition *PageTransition
	// View3DName, View3DIndex, and TargetAnnot describe GoTo3DView actions (§12.6.4.15).
	View3DName  string
	View3DIndex int
	TargetAnnot string
	// Command and CommandArgs describe PDF 2.0 RichMediaExecute actions (§12.6.4.17).
	Command     string
	CommandArgs string
	// Next holds chained follow-up actions from /Next.
	Next []Action

	// doc, when bound by Document/Page setters, resolves SetOCGState layer names
	// to indirect OCG dictionary references during serialization.
	doc *Document
}

func (a Action) withDoc(d *Document) Action {
	a.doc = d
	if len(a.Next) > 0 {
		next := make([]Action, len(a.Next))
		for i, n := range a.Next {
			next[i] = n.withDoc(d)
		}
		a.Next = next
	}
	return a
}

func cloneActionWithDoc(a *Action, d *Document) *Action {
	if a == nil {
		return nil
	}
	cp := a.withDoc(d)
	return &cp
}

const maxActionNodes = 512

func parseAction(r *Reader, v any) *Action {
	budget := maxActionNodes
	return parseActionDepth(r, v, 0, make(map[Ref]bool), &budget)
}

func parseActionDepth(r *Reader, v any, depth int, active map[Ref]bool, budget *int) *Action {
	if depth > 8 || r == nil || budget == nil || *budget <= 0 {
		return nil
	}
	*budget--
	if ref, ok := v.(Ref); ok {
		if active[ref] {
			return nil
		}
		active[ref] = true
		defer delete(active, ref)
	}
	d, ok := r.resolve(v).(Dict)
	if !ok {
		return nil
	}
	sub, ok := r.resolve(d["S"]).(Name)
	if !ok {
		return nil
	}
	act := &Action{Type: string(sub)}
	if s, ok := r.resolve(d["URI"]).(String); ok {
		act.URI = string(s)
	}
	if f := r.resolve(d["F"]); f != nil {
		switch ft := f.(type) {
		case String:
			act.File = decodeTextString(ft)
		case Dict:
			if s, ok := r.resolve(ft["UF"]).(String); ok {
				act.File = decodeTextString(s)
			} else if s, ok := r.resolve(ft["F"]).(String); ok {
				act.File = decodeTextString(s)
			}
			if act.URI == "" && r.resolve(ft["FS"]) == Name("URL") {
				if s, ok := r.resolve(ft["F"]).(String); ok {
					act.URI = string(s)
				}
			}
		}
	}
	if n, ok := r.resolve(d["N"]).(Name); ok {
		act.Named = string(n)
	}
	switch js := r.resolve(d["JS"]).(type) {
	case String:
		act.JavaScript = decodeTextString(js)
	case *rawStream:
		if raw, err := r.decodeStream(js.dict, js.data); err == nil {
			act.JavaScript = decodeTextString(raw)
		}
	}
	if act.Type == "GoTo" || act.Type == "GoToR" || act.Type == "GoToE" {
		if destObj := d["D"]; destObj != nil {
			switch dt := r.resolve(destObj).(type) {
			case String:
				act.DestName = decodeTextString(dt)
			case Name:
				act.DestName = string(dt)
			default:
				if dest, ok := r.parseDestination(destObj); ok {
					act.Dest = &dest
				}
			}
		}
	}
	if fields, ok := r.resolve(d["Fields"]).(Array); ok {
		for _, f := range fields {
			if s, ok := r.resolve(f).(String); ok {
				act.Fields = append(act.Fields, decodeTextString(s))
			}
		}
	}
	if act.Type == "Hide" {
		if t := r.resolve(d["T"]); t != nil {
			switch tt := t.(type) {
			case String:
				act.Fields = append(act.Fields, decodeTextString(tt))
			case Dict:
				if s, ok := r.resolve(tt["T"]).(String); ok {
					act.Fields = append(act.Fields, decodeTextString(s))
				}
			case Array:
				for _, e := range tt {
					switch et := r.resolve(e).(type) {
					case String:
						act.Fields = append(act.Fields, decodeTextString(et))
					case Dict:
						if s, ok := r.resolve(et["T"]).(String); ok {
							act.Fields = append(act.Fields, decodeTextString(s))
						}
					}
				}
			}
		}
	}
	if flg, ok := toInt(r.resolve(d["Flags"])); ok {
		act.Flags = flg
	}
	if h, ok := r.resolve(d["H"]).(bool); ok {
		act.Hide = h
	} else if act.Type == "Hide" {
		act.Hide = true
	}
	if nw, ok := r.resolve(d["NewWindow"]).(bool); ok {
		act.NewWindow = &nw
	}
	// Extended action subtypes (§12.6.4.6–12.6.4.17).
	switch act.Type {
	case "Thread":
		switch td := r.resolve(d["D"]).(type) {
		case String:
			act.ThreadTitle = decodeTextString(td)
		case int64:
			act.ThreadIndex = int(td)
		}
		if b, ok := toInt(r.resolve(d["B"])); ok {
			act.BeadIndex = b
		}
	case "Sound":
		if v, ok := toFloat(r.resolve(d["Volume"])); ok {
			act.Volume = v
		}
		act.Synchronous, _ = r.resolve(d["Synchronous"]).(bool)
		act.Repeat, _ = r.resolve(d["Repeat"]).(bool)
		act.Mix, _ = r.resolve(d["Mix"]).(bool)
	case "Movie":
		if t, ok := r.resolve(d["T"]).(String); ok {
			act.MovieTitle = decodeTextString(t)
		}
		if op, ok := r.resolve(d["Operation"]).(Name); ok {
			act.Operation = string(op)
		}
	case "SetOCGState":
		if stArr, ok := r.resolve(d["State"]).(Array); ok {
			var cur *OCGStateChange
			for _, elem := range stArr {
				switch et := r.resolve(elem).(type) {
				case Name:
					act.OCGStates = append(act.OCGStates, OCGStateChange{State: string(et)})
					cur = &act.OCGStates[len(act.OCGStates)-1]
				case Dict:
					if cur != nil {
						if n, ok := r.resolve(et["Name"]).(String); ok {
							cur.Layers = append(cur.Layers, decodeTextString(n))
						}
					}
				case String:
					if cur != nil {
						cur.Layers = append(cur.Layers, decodeTextString(et))
					}
				}
			}
		}
		if prb, ok := r.resolve(d["PreserveRB"]).(bool); ok {
			act.PreserveRB = prb
		} else {
			act.PreserveRB = true
		}
	case "Rendition":
		if op, ok := toInt(r.resolve(d["OP"])); ok {
			act.RenditionOp = op
		}
		if rd, ok := r.resolve(d["R"]).(Dict); ok {
			if n, ok := r.resolve(rd["N"]).(String); ok {
				act.RenditionName = decodeTextString(n)
			}
		} else if rn, ok := r.resolve(d["R"]).(String); ok {
			act.RenditionName = decodeTextString(rn)
		}
	case "Trans":
		if td, ok := r.resolve(d["Trans"]).(Dict); ok {
			tr := parseTransitionDict(r, td)
			act.Transition = &tr
		}
	case "GoTo3DView":
		switch vv := r.resolve(d["V"]).(type) {
		case String:
			act.View3DName = decodeTextString(vv)
		case Name:
			act.View3DName = string(vv)
		case int64:
			act.View3DIndex = int(vv)
		}
		if ta, ok := r.resolve(d["TA"]).(String); ok {
			act.TargetAnnot = decodeTextString(ta)
		}
	case "RichMediaExecute":
		if cmd, ok := r.resolve(d["Command"]).(Dict); ok {
			if c, ok := r.resolve(cmd["C"]).(String); ok {
				act.Command = decodeTextString(c)
			}
			if a, ok := r.resolve(cmd["A"]).(String); ok {
				act.CommandArgs = decodeTextString(a)
			}
		}
	}
	if nxt := d["Next"]; nxt != nil && *budget > 0 {
		switch nt := r.resolve(nxt).(type) {
		case Dict:
			if subAct := parseActionDepth(r, nxt, depth+1, active, budget); subAct != nil {
				act.Next = append(act.Next, *subAct)
			}
		case Array:
			for _, e := range nt {
				if *budget <= 0 {
					break
				}
				if subAct := parseActionDepth(r, e, depth+1, active, budget); subAct != nil {
					act.Next = append(act.Next, *subAct)
				}
			}
		}
	}
	return act
}

func (a Action) toDict(pageRef func(pageIdx int) any) Dict {
	return a.toDictWith(pageRef, nil)
}

func (a Action) toDictWith(pageRef func(pageIdx int) any, layerRef func(name string) any) Dict {
	if layerRef == nil && a.doc != nil {
		layerRef = a.doc.layerRefLookup()
	}
	d := Dict{"Type": Name("Action"), "S": Name(a.Type)}
	switch a.Type {
	case "URI":
		d["URI"] = String(a.URI)
	case "Named":
		d["N"] = Name(a.Named)
	case "JavaScript":
		d["JS"] = String(textStringBytes(a.JavaScript))
	case "GoTo", "GoToR", "GoToE":
		if a.File != "" {
			d["F"] = String(textStringBytes(a.File))
		}
		if a.DestName != "" {
			d["D"] = String(textStringBytes(a.DestName))
		} else if a.Dest != nil {
			fit := a.Dest.Fit
			if fit == "" {
				fit = "Fit"
			}
			var pg any = int64(a.Dest.Page)
			if a.Type == "GoTo" && pageRef != nil {
				if ref := pageRef(a.Dest.Page); ref != nil {
					pg = ref
				}
			}
			arr := Array{pg, Name(fit)}
			switch fit {
			case "XYZ":
				arr = append(arr, optFloatVal(a.Dest.Left), optFloatVal(a.Dest.Top), optFloatVal(a.Dest.Zoom))
			case "FitH", "FitBH":
				arr = append(arr, optFloatVal(a.Dest.Top))
			case "FitV", "FitBV":
				arr = append(arr, optFloatVal(a.Dest.Left))
			case "FitR":
				arr = append(arr, optFloatVal(a.Dest.Left), optFloatVal(a.Dest.Bottom), optFloatVal(a.Dest.Right), optFloatVal(a.Dest.Top))
			}
			d["D"] = arr
		}
		if a.NewWindow != nil {
			d["NewWindow"] = *a.NewWindow
		}
	case "Launch":
		if a.File != "" {
			d["F"] = String(textStringBytes(a.File))
		}
		if a.NewWindow != nil {
			d["NewWindow"] = *a.NewWindow
		}
	case "SubmitForm":
		d["F"] = Dict{"Type": Name("Filespec"), "FS": Name("URL"), "F": String(a.URI)}
		if len(a.Fields) > 0 {
			arr := make(Array, len(a.Fields))
			for i, f := range a.Fields {
				arr[i] = String(textStringBytes(f))
			}
			d["Fields"] = arr
		}
		if a.Flags != 0 {
			d["Flags"] = int64(a.Flags)
		}
	case "ResetForm":
		if len(a.Fields) > 0 {
			arr := make(Array, len(a.Fields))
			for i, f := range a.Fields {
				arr[i] = String(textStringBytes(f))
			}
			d["Fields"] = arr
		}
		if a.Flags != 0 {
			d["Flags"] = int64(a.Flags)
		}
	case "Hide":
		if len(a.Fields) == 1 {
			d["T"] = String(textStringBytes(a.Fields[0]))
		} else if len(a.Fields) > 1 {
			arr := make(Array, len(a.Fields))
			for i, f := range a.Fields {
				arr[i] = String(textStringBytes(f))
			}
			d["T"] = arr
		}
		d["H"] = a.Hide
	case "ImportData":
		if a.File != "" {
			d["F"] = String(textStringBytes(a.File))
		}
	case "Thread":
		if a.File != "" {
			d["F"] = String(textStringBytes(a.File))
		}
		if a.ThreadTitle != "" {
			d["D"] = String(textStringBytes(a.ThreadTitle))
		} else {
			d["D"] = int64(a.ThreadIndex)
		}
		if a.BeadIndex != 0 {
			d["B"] = int64(a.BeadIndex)
		}
	case "Sound":
		if a.Volume != 0 {
			d["Volume"] = a.Volume
		}
		if a.Synchronous {
			d["Synchronous"] = true
		}
		if a.Repeat {
			d["Repeat"] = true
		}
		if a.Mix {
			d["Mix"] = true
		}
	case "Movie":
		if a.MovieTitle != "" {
			d["T"] = String(textStringBytes(a.MovieTitle))
		}
		if a.Operation != "" {
			d["Operation"] = Name(a.Operation)
		}
	case "SetOCGState":
		var st Array
		for _, ch := range a.OCGStates {
			if ch.State != "" {
				st = append(st, Name(ch.State))
			}
			for _, ln := range ch.Layers {
				if layerRef != nil {
					if ref := layerRef(ln); ref != nil {
						st = append(st, ref)
						continue
					}
				}
				st = append(st, Dict{"Type": Name("OCG"), "Name": String(textStringBytes(ln))})
			}
		}
		if len(st) > 0 {
			d["State"] = st
		}
		d["PreserveRB"] = a.PreserveRB
	case "Rendition":
		d["OP"] = int64(a.RenditionOp)
		if a.RenditionName != "" {
			d["R"] = Dict{"S": Name("MR"), "N": String(textStringBytes(a.RenditionName))}
		}
		if a.JavaScript != "" {
			d["JS"] = String(textStringBytes(a.JavaScript))
		}
	case "Trans":
		if a.Transition != nil {
			d["Trans"] = a.Transition.toDict()
		}
	case "GoTo3DView":
		if a.View3DName != "" {
			d["V"] = String(textStringBytes(a.View3DName))
		} else {
			d["V"] = int64(a.View3DIndex)
		}
		if a.TargetAnnot != "" {
			d["TA"] = String(textStringBytes(a.TargetAnnot))
		}
	case "RichMediaExecute":
		cmd := Dict{"C": String(textStringBytes(a.Command))}
		if a.CommandArgs != "" {
			cmd["A"] = String(textStringBytes(a.CommandArgs))
		}
		d["Command"] = cmd
	}
	if len(a.Next) == 1 {
		d["Next"] = a.Next[0].toDictWith(pageRef, layerRef)
	} else if len(a.Next) > 1 {
		arr := make(Array, len(a.Next))
		for i, nxt := range a.Next {
			arr[i] = nxt.toDictWith(pageRef, layerRef)
		}
		d["Next"] = arr
	}
	return d
}

func optFloatVal(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// OpenAction returns the catalog's /OpenAction, which is either an Action
// dictionary or an explicit Destination array.
func (r *Reader) OpenAction() (*Action, *Destination) {
	cat := r.Catalog()
	if cat == nil || cat["OpenAction"] == nil {
		return nil, nil
	}
	if act := parseAction(r, cat["OpenAction"]); act != nil {
		return act, nil
	}
	if dest, ok := r.parseDestination(cat["OpenAction"]); ok {
		return nil, &dest
	}
	return nil, nil
}

// SetOpenAction sets the catalog's /OpenAction dictionary.
func (d *Document) SetOpenAction(a Action) {
	cp := a.withDoc(d)
	d.openAction = &cp
}

// SetOpenAction updates /OpenAction in an incremental update.
func (u *Updater) SetOpenAction(a Action) error {
	catNum, cat, err := u.catalogForEdit()
	if err != nil {
		return err
	}
	cat["OpenAction"] = a.toDictWith(func(idx int) any {
		if n, ok := u.r.pageObjectNumber(idx); ok {
			return u.refFor(n)
		}
		return nil
	}, u.layerRefLookup())
	u.set(catNum, cat)
	return nil
}

// --- Page Thumbnails (§12.3.4) ---

// PageThumbnail decodes the optional /Thumb thumbnail image stream on a page.
// Returns (nil, nil) if the page has no thumbnail.
func (r *Reader) PageThumbnail(page int) (image.Image, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	entry := r.pages[page].dict["Thumb"]
	if entry == nil {
		return nil, nil
	}
	stm, ok := r.resolve(entry).(*rawStream)
	if !ok {
		return nil, nil
	}
	ref := r.describeImage(stm, entry)
	return ref.Decode()
}

// SetThumbnail attaches a thumbnail image (/Thumb) to the page.
func (p *Page) SetThumbnail(img image.Image) {
	if img == nil {
		p.thumb = nil
		return
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return
	}
	rgb := make([]byte, w*h*3)
	i := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			rgb[i] = uint8(r >> 8)
			rgb[i+1] = uint8(g >> 8)
			rgb[i+2] = uint8(bl >> 8)
			i += 3
		}
	}
	p.thumb = &rawStream{
		dict: Dict{
			"Type":             Name("XObject"),
			"Subtype":          Name("Image"),
			"Width":            int64(w),
			"Height":           int64(h),
			"ColorSpace":       Name("DeviceRGB"),
			"BitsPerComponent": int64(8),
		},
		data: rgb,
	}
}

// --- Collections / Portfolios (§12.3.5) ---

// CollectionField describes one column of a PDF Collection /Schema.
type CollectionField struct {
	Subtype string // "S" (text), "D" (date), "N" (number), "F" (file), "Desc", "ModDate", "CreationDate", "Size"
	Name    string
	Order   int
	Visible bool
}

// Collection describes a PDF portfolio /Collection dictionary (ISO 32000-1 §12.3.5).
type Collection struct {
	View       string // "D" (details), "T" (tile), "H" (hidden), "C" (custom)
	InitialDoc string
	SortKeys   []string
	SortAsc    []bool
	Schema     map[string]CollectionField
}

// Collection returns the catalog's /Collection dictionary, or nil if absent.
func (r *Reader) Collection() *Collection {
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	d, ok := r.resolve(cat["Collection"]).(Dict)
	if !ok {
		return nil
	}
	c := &Collection{View: "D"}
	if v, ok := r.resolve(d["View"]).(Name); ok {
		c.View = string(v)
	}
	if s, ok := r.resolve(d["D"]).(String); ok {
		c.InitialDoc = decodeTextString(s)
	}
	if sortDict, ok := r.resolve(d["Sort"]).(Dict); ok {
		switch s := r.resolve(sortDict["S"]).(type) {
		case Name:
			c.SortKeys = []string{string(s)}
		case Array:
			for _, e := range s {
				if n, ok := r.resolve(e).(Name); ok {
					c.SortKeys = append(c.SortKeys, string(n))
				}
			}
		}
		switch a := r.resolve(sortDict["A"]).(type) {
		case bool:
			c.SortAsc = []bool{a}
		case Array:
			for _, e := range a {
				if b, ok := r.resolve(e).(bool); ok {
					c.SortAsc = append(c.SortAsc, b)
				}
			}
		}
	}
	if sch, ok := r.resolve(d["Schema"]).(Dict); ok {
		c.Schema = make(map[string]CollectionField)
		for k, v := range sch {
			if k == "Type" {
				continue
			}
			fd, ok := r.resolve(v).(Dict)
			if !ok {
				continue
			}
			cf := CollectionField{Visible: true}
			if sub, ok := r.resolve(fd["Subtype"]).(Name); ok {
				cf.Subtype = string(sub)
			}
			if s, ok := r.resolve(fd["N"]).(String); ok {
				cf.Name = decodeTextString(s)
			}
			if o, ok := toInt(r.resolve(fd["O"])); ok {
				cf.Order = o
			}
			if vis, ok := r.resolve(fd["V"]).(bool); ok {
				cf.Visible = vis
			}
			c.Schema[string(k)] = cf
		}
	}
	return c
}

// SetCollection sets the catalog's /Collection portfolio dictionary.
func (d *Document) SetCollection(c Collection) { d.collection = &c }

func (c *Collection) toDict() Dict {
	d := Dict{"Type": Name("Collection")}
	if c.View != "" {
		d["View"] = Name(c.View)
	}
	if c.InitialDoc != "" {
		d["D"] = String(textStringBytes(c.InitialDoc))
	}
	if len(c.SortKeys) > 0 {
		sd := Dict{}
		if len(c.SortKeys) == 1 {
			sd["S"] = Name(c.SortKeys[0])
		} else {
			arr := make(Array, len(c.SortKeys))
			for i, k := range c.SortKeys {
				arr[i] = Name(k)
			}
			sd["S"] = arr
		}
		if len(c.SortAsc) == 1 {
			sd["A"] = c.SortAsc[0]
		} else if len(c.SortAsc) > 1 {
			arr := make(Array, len(c.SortAsc))
			for i, b := range c.SortAsc {
				arr[i] = b
			}
			sd["A"] = arr
		}
		d["Sort"] = sd
	}
	if len(c.Schema) > 0 {
		sd := Dict{"Type": Name("CollectionSchema")}
		for k, f := range c.Schema {
			fd := Dict{
				"Type":    Name("CollectionField"),
				"Subtype": Name(f.Subtype),
				"N":       String(textStringBytes(f.Name)),
				"O":       int64(f.Order),
				"V":       f.Visible,
			}
			sd[Name(k)] = fd
		}
		d["Schema"] = sd
	}
	return d
}

// --- Article Threads (§12.4.3) ---

// ArticleBead is a single reading rectangle in an Article thread.
type ArticleBead struct {
	// Page is the 0-based page index.
	Page int
	// Rect is [x, y, w, h] in points from the top-left of the page.
	Rect [4]float64
}

// Article represents a PDF article thread (ISO 32000-1 §12.4.3).
type Article struct {
	Title    string
	Author   string
	Subject  string
	Keywords string
	Beads    []ArticleBead
}

// AddArticle appends an article thread to the document's /Threads catalog array.
func (d *Document) AddArticle(a Article) {
	if len(a.Beads) == 0 {
		return
	}
	d.articles = append(d.articles, a)
}

// Articles returns all article threads in the document's catalog /Threads array.
func (r *Reader) Articles() []Article {
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	threads, ok := r.resolve(cat["Threads"]).(Array)
	if !ok {
		return nil
	}
	var out []Article
	for _, entry := range threads {
		td, ok := r.resolve(entry).(Dict)
		if !ok {
			continue
		}
		var art Article
		if info, ok := r.resolve(td["I"]).(Dict); ok {
			if s, ok := r.resolve(info["Title"]).(String); ok {
				art.Title = decodeTextString(s)
			}
			if s, ok := r.resolve(info["Author"]).(String); ok {
				art.Author = decodeTextString(s)
			}
			if s, ok := r.resolve(info["Subject"]).(String); ok {
				art.Subject = decodeTextString(s)
			}
			if s, ok := r.resolve(info["Keywords"]).(String); ok {
				art.Keywords = decodeTextString(s)
			}
		}
		seen := make(map[int]bool)
		cur := td["F"]
		for cur != nil && len(art.Beads) < 10000 {
			if ref, ok := cur.(Ref); ok {
				if seen[ref.Num] {
					break
				}
				seen[ref.Num] = true
			}
			bd, ok := r.resolve(cur).(Dict)
			if !ok {
				break
			}
			pg := -1
			if pRef, ok := bd["P"].(Ref); ok {
				pg = r.pageIndexByRef(pRef)
			}
			var rect [4]float64
			if pg >= 0 {
				tl := topLeftRect(r, rectOf(r, bd["R"]), pg)
				rect = [4]float64{tl[0], tl[1], tl[2] - tl[0], tl[3] - tl[1]}
			}
			art.Beads = append(art.Beads, ArticleBead{Page: pg, Rect: rect})
			cur = bd["N"]
			if _, ok := cur.(Ref); !ok {
				break
			}
		}
		out = append(out, art)
	}
	return out
}

// --- Presentations & Page Transitions (§12.4.4) ---

// PageTransition describes a presentation slide transition (/Trans) and
// optional display duration (/Dur) on a page (ISO 32000-1 §12.4.4).
type PageTransition struct {
	// Style is /S: "Split", "Blinds", "Box", "Wipe", "Dissolve", "Glitter",
	// "R" (replace), "Fly", "Push", "Cover", "Uncover", or "Fade".
	Style string
	// Duration is /D, the transition effect duration in seconds (default 1).
	Duration float64
	// Dimension is /Dm for Split/Blinds: "H" or "V".
	Dimension string
	// Motion is /M for Split/Box/Fly: "I" (inward) or "O" (outward).
	Motion string
	// Direction is /Di in degrees (0, 90, 180, 270, 315).
	Direction int
	// Scale is /SS for Fly transitions.
	Scale float64
	// PageDuration is /Dur on the page dictionary: seconds to show the page
	// before advancing automatically (0 means manual advance).
	PageDuration float64
}

func (tr PageTransition) toDict() Dict {
	d := Dict{"Type": Name("Trans")}
	if tr.Style != "" {
		d["S"] = Name(tr.Style)
	}
	if tr.Duration > 0 {
		d["D"] = tr.Duration
	}
	if tr.Dimension != "" {
		d["Dm"] = Name(tr.Dimension)
	}
	if tr.Motion != "" {
		d["M"] = Name(tr.Motion)
	}
	if tr.Direction != 0 {
		d["Di"] = int64(tr.Direction)
	}
	if tr.Scale > 0 {
		d["SS"] = tr.Scale
	}
	return d
}

// SetTransition sets the presentation transition (/Trans) and optional
// auto-advance duration (/Dur) for this page.
func (p *Page) SetTransition(tr PageTransition) { p.transition = &tr }

func parseTransitionDict(r *Reader, td Dict) PageTransition {
	tr := PageTransition{Style: "R", Duration: 1}
	if s, ok := r.resolve(td["S"]).(Name); ok {
		tr.Style = string(s)
	}
	if d, ok := toFloat(r.resolve(td["D"])); ok {
		tr.Duration = d
	}
	if dm, ok := r.resolve(td["Dm"]).(Name); ok {
		tr.Dimension = string(dm)
	}
	if m, ok := r.resolve(td["M"]).(Name); ok {
		tr.Motion = string(m)
	}
	if di, ok := toInt(r.resolve(td["Di"])); ok {
		tr.Direction = di
	}
	if ss, ok := toFloat(r.resolve(td["SS"])); ok {
		tr.Scale = ss
	}
	return tr
}

// PageTransition returns the presentation transition (/Trans) and duration
// (/Dur) for the given 0-based page, or (nil, nil) if none is set.
func (r *Reader) PageTransition(page int) (*PageTransition, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	pd := r.pages[page].dict
	dur, hasDur := toFloat(r.resolve(pd["Dur"]))
	td, hasTrans := r.resolve(pd["Trans"]).(Dict)
	if !hasTrans && !hasDur {
		return nil, nil
	}
	tr := &PageTransition{Style: "R", Duration: 1, PageDuration: dur}
	if hasTrans {
		parsed := parseTransitionDict(r, td)
		parsed.PageDuration = dur
		tr = &parsed
	}
	return tr, nil
}

// SetPageTransition updates /Trans and /Dur on a page in an incremental update.
func (u *Updater) SetPageTransition(page int, tr PageTransition) error {
	if page < 0 || page >= u.r.NumPages() {
		return fmt.Errorf("gopdf: page %d out of range", page)
	}
	num, ok := u.r.pageObjectNumber(page)
	if !ok {
		return fmt.Errorf("gopdf: page %d is not an indirect object", page)
	}
	dict := cloneDict(u.pageDict(num, page))
	dict["Trans"] = tr.toDict()
	if tr.PageDuration > 0 {
		dict["Dur"] = tr.PageDuration
	} else {
		delete(dict, "Dur")
	}
	u.set(num, dict)
	return nil
}

// catalogForEdit returns the indirect object number and cloned working dict of
// the document catalog for incremental updates.
func (u *Updater) catalogForEdit() (int, Dict, error) {
	rootRef, ok := u.r.trailer["Root"].(Ref)
	if !ok {
		return 0, nil, fmt.Errorf("gopdf: document catalog is not an indirect object")
	}
	if existing, ok := u.changed[rootRef.Num]; ok {
		if d, ok := existing.(Dict); ok {
			return rootRef.Num, cloneDict(d), nil
		}
	}
	cat := u.r.Catalog()
	if cat == nil {
		return 0, nil, fmt.Errorf("gopdf: document has no catalog")
	}
	return rootRef.Num, cloneDict(cat), nil
}
