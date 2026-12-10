package gopdf

import (
	"errors"
	"fmt"
)

// Authoring optional content.
//
// The renderer already honours layers a document switches off. This is
// the other half: putting content on a layer in the first place, and
// changing which layers a document starts with.
//
// A layer is a group object the catalog lists, and content joins it by
// being bracketed with /OC ... BDC and EMC. Everything about it lives in
// two places at once — the catalog's configuration says whether it is
// on, and the content stream says what belongs to it — so both are
// written here rather than leaving a caller to assemble them.

// LayerUsage describes an OCG's /Usage dictionary (ISO 32000-1 §8.11.4.4,
// Table 102) governing automatic visibility for View, Print, Export, Zoom,
// Language, and User categories.
type LayerUsage struct {
	ViewState    string  // "", "ON", "OFF" (/Usage /View /ViewState)
	PrintState   string  // "", "ON", "OFF" (/Usage /Print /PrintState)
	PrintSubtype string  // optional /Usage /Print /Subtype (e.g. "Watermark", "Trapping")
	ExportState  string  // "", "ON", "OFF" (/Usage /Export /ExportState)
	ZoomMin      float64 // >0 -> /Usage /Zoom /min
	ZoomMax      float64 // >0 -> /Usage /Zoom /max
	Language     string  // /Usage /Language /Lang
	UserType     string  // /Usage /User /Type ("Ind", "Ttl", "Org")
	UserName     string  // /Usage /User /Name
}

func (u LayerUsage) toDict() Dict {
	d := Dict{}
	if u.ViewState == "ON" || u.ViewState == "OFF" {
		d["View"] = Dict{"ViewState": Name(u.ViewState)}
	}
	if u.PrintState == "ON" || u.PrintState == "OFF" || u.PrintSubtype != "" {
		pd := Dict{}
		if u.PrintState == "ON" || u.PrintState == "OFF" {
			pd["PrintState"] = Name(u.PrintState)
		}
		if u.PrintSubtype != "" {
			pd["Subtype"] = Name(u.PrintSubtype)
		}
		d["Print"] = pd
	}
	if u.ExportState == "ON" || u.ExportState == "OFF" {
		d["Export"] = Dict{"ExportState": Name(u.ExportState)}
	}
	if u.ZoomMin > 0 || u.ZoomMax > 0 {
		zd := Dict{}
		if u.ZoomMin > 0 {
			zd["min"] = u.ZoomMin
		}
		if u.ZoomMax > 0 {
			zd["max"] = u.ZoomMax
		}
		d["Zoom"] = zd
	}
	if u.Language != "" {
		d["Language"] = Dict{"Lang": String(textStringBytes(u.Language))}
	}
	if u.UserType != "" || u.UserName != "" {
		ud := Dict{}
		if u.UserType != "" {
			ud["Type"] = Name(u.UserType)
		}
		if u.UserName != "" {
			ud["Name"] = String(textStringBytes(u.UserName))
		}
		d["User"] = ud
	}
	return d
}

func parseLayerUsage(r *Reader, v any) *LayerUsage {
	d, ok := r.resolve(v).(Dict)
	if !ok || len(d) == 0 {
		return nil
	}
	u := &LayerUsage{}
	hasAny := false
	if vd, ok := r.resolve(d["View"]).(Dict); ok {
		if nm, ok := r.resolve(vd["ViewState"]).(Name); ok {
			u.ViewState = string(nm)
			hasAny = true
		}
	}
	if pd, ok := r.resolve(d["Print"]).(Dict); ok {
		if nm, ok := r.resolve(pd["PrintState"]).(Name); ok {
			u.PrintState = string(nm)
			hasAny = true
		}
		if nm, ok := r.resolve(pd["Subtype"]).(Name); ok {
			u.PrintSubtype = string(nm)
			hasAny = true
		}
	}
	if ed, ok := r.resolve(d["Export"]).(Dict); ok {
		if nm, ok := r.resolve(ed["ExportState"]).(Name); ok {
			u.ExportState = string(nm)
			hasAny = true
		}
	}
	if zd, ok := r.resolve(d["Zoom"]).(Dict); ok {
		if f, ok := toFloat(r.resolve(zd["min"])); ok {
			u.ZoomMin = f
			hasAny = true
		}
		if f, ok := toFloat(r.resolve(zd["max"])); ok {
			u.ZoomMax = f
			hasAny = true
		}
	}
	if ld, ok := r.resolve(d["Language"]).(Dict); ok {
		if s, ok := r.resolve(ld["Lang"]).(String); ok {
			u.Language = decodeTextString(s)
			hasAny = true
		}
	}
	if ud, ok := r.resolve(d["User"]).(Dict); ok {
		if nm, ok := r.resolve(ud["Type"]).(Name); ok {
			u.UserType = string(nm)
			hasAny = true
		}
		if s, ok := r.resolve(ud["Name"]).(String); ok {
			u.UserName = decodeTextString(s)
			hasAny = true
		}
	}
	if !hasAny {
		return nil
	}
	return u
}

// OCUsageApp describes a usage application dictionary (/AS entry in an OCG
// configuration dictionary, ISO 32000-1 Table 103) binding an Event ("View",
// "Print", "Export") and Categories (e.g. "View", "Print", "Export") to OCGs.
type OCUsageApp struct {
	Event      string   // "View", "Print", or "Export"
	Layers     []*Layer // for authoring via Document
	LayerNames []string // populated when reading via Reader.OCConfigs
	Categories []string // e.g. ["Print"], ["View"], ["Export"]
}

// OCConfig describes an optional-content configuration dictionary (/D or an
// entry in /OCProperties /Configs, ISO 32000-1 §8.11.4.3, Table 100).
type OCConfig struct {
	Name      string       // /Name
	Creator   string       // /Creator
	BaseState string       // "", "ON", "OFF", "Unchanged"
	ON        []*Layer     // authored layers explicitly switched ON
	OFF       []*Layer     // authored layers explicitly switched OFF
	ONNames   []string     // layer names explicitly ON when reading
	OFFNames  []string     // layer names explicitly OFF when reading
	AS        []OCUsageApp // /AS usage application dictionaries
}

// Layer is a named piece of optional content: a watermark, a set of
// annotations for one audience, a language of labels.
type Layer struct {
	// Name is what a viewer shows in its layers panel.
	Name string
	// On is whether the layer starts visible.
	On bool
	// Usage holds the optional /Usage dictionary (§8.11.4.4) when present.
	Usage *LayerUsage

	// doc links back to the owning Document for SetUsage mutations and ownership checks.
	doc *Document
	// r links back to the owning Reader when returned by Reader.Layers().
	r *Reader
	// ref is the group object, once the document has one.
	ref  rawRef
	uref Ref
	set  bool
}

func (l *Layer) belongsTo(d *Document) bool {
	return l != nil && l.set && d != nil && l.doc == d
}

// SetUsage attaches an ISO 32000-1 §8.11.4.4 /Usage dictionary (View, Print,
// Export, Zoom, Language, User) to this layer.
func (l *Layer) SetUsage(u LayerUsage) {
	if l == nil || !l.set {
		return
	}
	cp := u
	l.Usage = &cp
	if l.doc != nil {
		idx := int(l.ref)
		if idx >= 0 && idx < len(l.doc.raw) {
			if d, ok := l.doc.raw[idx].(Dict); ok {
				if ud := u.toDict(); len(ud) > 0 {
					d["Usage"] = ud
				} else {
					delete(d, "Usage")
				}
			}
		}
	}
}

// AddLayer declares a layer on a document being built.
//
// Draw on it by bracketing content with BeginLayer and EndLayer; a layer
// nothing draws on still appears in a viewer's panel, which is what a
// caller wants for one they mean to fill in later.
func (d *Document) AddLayer(name string, on bool) (*Layer, error) {
	if name == "" {
		return nil, errors.New("gopdf: a layer needs a name")
	}
	l := &Layer{Name: name, On: on, doc: d, set: true}
	l.ref = rawRef(len(d.raw))
	d.raw = append(d.raw, Dict{
		"Type": Name("OCG"),
		"Name": String(textStringBytes(name)),
	})
	d.layers = append(d.layers, l)
	return l, nil
}

// AddOCConfig registers an alternate optional-content configuration in
// /OCProperties /Configs (ISO 32000-1 §8.11.4.3).
func (d *Document) AddOCConfig(cfg OCConfig) {
	d.ocConfigs = append(d.ocConfigs, cfg)
}

// SetDefaultOCUsageApps sets the /AS usage application array on the default
// optional-content configuration (/OCProperties /D /AS, §8.11.4.4).
func (d *Document) SetDefaultOCUsageApps(as []OCUsageApp) {
	d.ocDefaultAS = append([]OCUsageApp(nil), as...)
}

// VisibilityPolicy selects how an optional content membership dictionary
// (/OCMD) combines its referenced layers (ISO 32000-1 Table 97).
type VisibilityPolicy string

const (
	PolicyAnyOn  VisibilityPolicy = "AnyOn"
	PolicyAllOn  VisibilityPolicy = "AllOn"
	PolicyAnyOff VisibilityPolicy = "AnyOff"
	PolicyAllOff VisibilityPolicy = "AllOff"
)

// VisibilityExpr is a boolean visibility expression (/VE, ISO 32000-1
// §8.11.2.2.2) built with OCGExpr, OCNot, OCAnd, and OCOr.
type VisibilityExpr struct {
	op       string // "", "Not", "And", "Or"
	layer    *Layer
	operands []VisibilityExpr
}

// OCGExpr references a single optional content group inside a VisibilityExpr.
func OCGExpr(l *Layer) VisibilityExpr { return VisibilityExpr{layer: l} }

// OCNot negates a visibility expression.
func OCNot(e VisibilityExpr) VisibilityExpr {
	return VisibilityExpr{op: "Not", operands: []VisibilityExpr{e}}
}

// OCAnd requires every operand expression to be visible.
func OCAnd(es ...VisibilityExpr) VisibilityExpr {
	return VisibilityExpr{op: "And", operands: es}
}

// OCOr requires at least one operand expression to be visible.
func OCOr(es ...VisibilityExpr) VisibilityExpr {
	return VisibilityExpr{op: "Or", operands: es}
}

func (e VisibilityExpr) toPDF(d *Document) (any, error) {
	if e.op == "" {
		if !e.layer.belongsTo(d) {
			return nil, errors.New("gopdf: visibility expression references an invalid or foreign layer")
		}
		return e.layer.ref, nil
	}
	if e.op == "Not" && len(e.operands) != 1 {
		return nil, errors.New("gopdf: OCNot requires exactly one operand")
	}
	if (e.op == "And" || e.op == "Or") && len(e.operands) == 0 {
		return nil, errors.New("gopdf: " + e.op + " visibility expression requires at least one operand")
	}
	arr := make(Array, 0, 1+len(e.operands))
	arr = append(arr, Name(e.op))
	for _, sub := range e.operands {
		v, err := sub.toPDF(d)
		if err != nil {
			return nil, err
		}
		arr = append(arr, v)
	}
	return arr, nil
}

// LayerMembership is an optional content membership dictionary (/OCMD) that
// controls visibility from multiple layers via a policy (/P) or boolean
// visibility expression (/VE).
type LayerMembership struct {
	doc *Document
	ref rawRef
	set bool
}

func (m *LayerMembership) belongsTo(d *Document) bool {
	return m != nil && m.set && d != nil && m.doc == d
}

// AddLayerMembership creates an /OCMD combining layers under policy.
func (d *Document) AddLayerMembership(policy VisibilityPolicy, layers ...*Layer) (*LayerMembership, error) {
	if len(layers) == 0 {
		return nil, errors.New("gopdf: layer membership requires at least one layer")
	}
	if policy == "" {
		policy = PolicyAnyOn
	}
	ocgs := make(Array, 0, len(layers))
	for _, l := range layers {
		if !l.belongsTo(d) {
			return nil, errors.New("gopdf: layer membership contains an invalid or foreign layer")
		}
		ocgs = append(ocgs, l.ref)
	}
	m := &LayerMembership{doc: d, set: true}
	m.ref = rawRef(len(d.raw))
	d.raw = append(d.raw, Dict{
		"Type": Name("OCMD"),
		"OCGs": ocgs,
		"P":    Name(policy),
	})
	return m, nil
}

// AddLayerVisibilityExpr creates an /OCMD controlled by a boolean /VE
// visibility expression (ISO 32000-1 §8.11.2.2.2).
func (d *Document) AddLayerVisibilityExpr(expr VisibilityExpr) (*LayerMembership, error) {
	if expr.op == "" {
		return nil, errors.New("gopdf: visibility expression root must be OCNot, OCAnd, or OCOr")
	}
	ve, err := expr.toPDF(d)
	if err != nil {
		return nil, err
	}
	m := &LayerMembership{doc: d, set: true}
	m.ref = rawRef(len(d.raw))
	d.raw = append(d.raw, Dict{
		"Type": Name("OCMD"),
		"VE":   ve,
	})
	return m, nil
}

// BeginLayerMembership starts a run of content controlled by an /OCMD. Close
// it with EndLayer.
func (p *Page) BeginLayerMembership(m *LayerMembership) {
	if !m.belongsTo(p.doc) {
		return
	}
	name := p.resPrefix + p.doc.layerMembershipResName(m)
	p.op("/OC /%s BDC", name)
	p.layerDepth++
}

func (d *Document) layerMembershipResName(m *LayerMembership) string {
	for i, seen := range d.layerMemUsed {
		if seen == m {
			return fmt.Sprintf("OCM%d", i)
		}
	}
	d.layerMemUsed = append(d.layerMemUsed, m)
	return fmt.Sprintf("OCM%d", len(d.layerMemUsed)-1)
}

// BeginLayer starts a run of content belonging to a layer. Every
// BeginLayer needs an EndLayer, and they may not overlap: a viewer
// reading a stream that closes them out of order draws the wrong things.
func (p *Page) BeginLayer(l *Layer) {
	if !l.belongsTo(p.doc) {
		return
	}
	name := p.resPrefix + p.doc.layerResName(l)
	p.op("/OC /%s BDC", name)
	p.layerDepth++
}

// EndLayer closes the most recent BeginLayer.
func (p *Page) EndLayer() {
	if p.layerDepth == 0 {
		return
	}
	p.layerDepth--
	p.op("EMC")
}

// layerResName is the name a page's resources give a layer, assigned on
// first use so a document that declares a layer and never draws on it
// does not carry a resource for it.
func (d *Document) layerResName(l *Layer) string {
	for i, seen := range d.layerUsed {
		if seen == l {
			return layerName(i)
		}
	}
	d.layerUsed = append(d.layerUsed, l)
	return layerName(len(d.layerUsed) - 1)
}

func layerName(i int) string { return fmt.Sprintf("OC%d", i) }

// buildLayers returns the /OCProperties for the declared layers, or nil
// if there are none. Like the other catalog trees it runs before object
// numbers are handed out.
func buildOCUsageApps(d *Document, as []OCUsageApp) Array {
	if len(as) == 0 {
		return nil
	}
	out := make(Array, 0, len(as))
	for _, a := range as {
		if a.Event == "" || len(a.Categories) == 0 {
			continue
		}
		ad := Dict{"Event": Name(a.Event)}
		cats := make(Array, len(a.Categories))
		for i, c := range a.Categories {
			cats[i] = Name(c)
		}
		ad["Category"] = cats
		if len(a.Layers) > 0 {
			ocgs := make(Array, 0, len(a.Layers))
			for _, l := range a.Layers {
				if l.belongsTo(d) {
					ocgs = append(ocgs, l.ref)
				}
			}
			if len(ocgs) == 0 {
				continue
			}
			ad["OCGs"] = ocgs
		}
		out = append(out, ad)
	}
	return out
}

func (d *Document) buildLayers() any {
	if len(d.layers) == 0 {
		return nil
	}
	all := make(Array, 0, len(d.layers))
	var off Array
	for _, l := range d.layers {
		all = append(all, l.ref)
		if !l.On {
			off = append(off, l.ref)
		}
	}
	cfg := Dict{"Order": all}
	if len(off) > 0 {
		cfg["OFF"] = off
	}
	if as := buildOCUsageApps(d, d.ocDefaultAS); len(as) > 0 {
		cfg["AS"] = as
	}
	ocProps := Dict{"OCGs": all, "D": cfg}
	if len(d.ocConfigs) > 0 {
		cfgs := make(Array, 0, len(d.ocConfigs))
		for _, c := range d.ocConfigs {
			cd := Dict{}
			if c.Name != "" {
				cd["Name"] = String(textStringBytes(c.Name))
			}
			if c.Creator != "" {
				cd["Creator"] = String(textStringBytes(c.Creator))
			}
			if c.BaseState != "" {
				cd["BaseState"] = Name(c.BaseState)
			}
			if len(c.ON) > 0 {
				arr := make(Array, 0, len(c.ON))
				for _, l := range c.ON {
					if l.belongsTo(d) {
						arr = append(arr, l.ref)
					}
				}
				if len(arr) > 0 {
					cd["ON"] = arr
				}
			}
			if len(c.OFF) > 0 {
				arr := make(Array, 0, len(c.OFF))
				for _, l := range c.OFF {
					if l.belongsTo(d) {
						arr = append(arr, l.ref)
					}
				}
				if len(arr) > 0 {
					cd["OFF"] = arr
				}
			}
			if as := buildOCUsageApps(d, c.AS); len(as) > 0 {
				cd["AS"] = as
			}
			cfgs = append(cfgs, cd)
		}
		ocProps["Configs"] = cfgs
	}
	ref := rawRef(len(d.raw))
	d.raw = append(d.raw, ocProps)
	return ref
}

// layerProperties is the /Properties entry a page's resources need, or
// nil when no layer or membership dictionary was drawn on.
func (d *Document) layerProperties() Dict {
	return d.layerPropertiesPrefixed("")
}

func (d *Document) layerPropertiesPrefixed(prefix string) Dict {
	if len(d.layerUsed) == 0 && len(d.layerMemUsed) == 0 {
		return nil
	}
	out := Dict{}
	for i, l := range d.layerUsed {
		if l.belongsTo(d) {
			out[Name(prefix+layerName(i))] = l.ref
		}
	}
	for i, m := range d.layerMemUsed {
		if m.belongsTo(d) {
			out[Name(prefix+fmt.Sprintf("OCM%d", i))] = m.ref
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// layerRefLookup returns a callback resolving declared layer names on d to
// their writer-side OCG rawRefs (for SetOCGState actions).
func (d *Document) layerRefLookup() func(string) any {
	if d == nil || len(d.layers) == 0 {
		return nil
	}
	return func(name string) any {
		for _, l := range d.layers {
			if l.belongsTo(d) && l.Name == name {
				return l.ref
			}
		}
		return nil
	}
}

// layerRefLookup returns a callback resolving existing Reader layer names on u
// to their indirect OCG Refs (for SetOCGState actions in incremental updates).
func (u *Updater) layerRefLookup() func(string) any {
	if u == nil || u.r == nil {
		return nil
	}
	layers := u.r.Layers()
	if len(layers) == 0 {
		return nil
	}
	return func(name string) any {
		for _, l := range layers {
			if l.Name == name && l.uref.Num > 0 {
				return l.uref
			}
		}
		return nil
	}
}

// --- reading and changing an existing document ---

// Layers lists the optional content an existing document defines, in the
// order its default configuration puts them.
func (r *Reader) Layers() []Layer {
	props, ok := r.resolve(r.Catalog()["OCProperties"]).(Dict)
	if !ok {
		return nil
	}
	hidden := hiddenLayers(r)
	seen := make(map[int]bool)
	var out []Layer

	add := func(v any) {
		ref, isRef := v.(Ref)
		if !isRef || seen[ref.Num] {
			return
		}
		d, ok := r.resolve(v).(Dict)
		if !ok || r.resolve(d["Type"]) != Name("OCG") {
			return
		}
		seen[ref.Num] = true
		l := Layer{On: !hidden[ref.Num], Usage: parseLayerUsage(r, d["Usage"]), r: r, uref: ref, set: true}
		if n, ok := r.resolve(d["Name"]).(String); ok {
			l.Name = decodeTextString(n)
		}
		out = append(out, l)
	}
	// The configuration's order is what a viewer shows; anything it
	// misses is still a layer and comes after.
	if cfg, ok := r.resolve(props["D"]).(Dict); ok {
		var walk func(v any, depth int)
		walk = func(v any, depth int) {
			if depth > 16 {
				return
			}
			switch t := r.resolve(v).(type) {
			case Array:
				for _, e := range t {
					if _, isRef := e.(Ref); isRef {
						add(e)
						continue
					}
					walk(e, depth+1)
				}
			}
		}
		walk(cfg["Order"], 0)
	}
	for _, e := range arrayOf(r, props["OCGs"]) {
		add(e)
	}
	return out
}

// OCConfigs returns all optional-content configurations defined in
// /OCProperties (the default /D configuration followed by every alternate
// configuration in /Configs, ISO 32000-1 §8.11.4.3).
func (r *Reader) OCConfigs() []OCConfig {
	props, ok := r.resolve(r.Catalog()["OCProperties"]).(Dict)
	if !ok {
		return nil
	}
	ocgName := func(v any) string {
		if d, ok := r.resolve(v).(Dict); ok {
			if s, ok := r.resolve(d["Name"]).(String); ok {
				return decodeTextString(s)
			}
		}
		return ""
	}
	parseOne := func(d Dict) OCConfig {
		var c OCConfig
		if s, ok := r.resolve(d["Name"]).(String); ok {
			c.Name = decodeTextString(s)
		}
		if s, ok := r.resolve(d["Creator"]).(String); ok {
			c.Creator = decodeTextString(s)
		}
		if nm, ok := r.resolve(d["BaseState"]).(Name); ok {
			c.BaseState = string(nm)
		}
		for _, e := range arrayOf(r, d["ON"]) {
			if name := ocgName(e); name != "" {
				c.ONNames = append(c.ONNames, name)
			}
		}
		for _, e := range arrayOf(r, d["OFF"]) {
			if name := ocgName(e); name != "" {
				c.OFFNames = append(c.OFFNames, name)
			}
		}
		for _, entry := range arrayOf(r, d["AS"]) {
			ad, ok := r.resolve(entry).(Dict)
			if !ok {
				continue
			}
			var app OCUsageApp
			if ev, ok := r.resolve(ad["Event"]).(Name); ok {
				app.Event = string(ev)
			}
			for _, cat := range arrayOf(r, ad["Category"]) {
				if nm, ok := r.resolve(cat).(Name); ok {
					app.Categories = append(app.Categories, string(nm))
				}
			}
			for _, g := range arrayOf(r, ad["OCGs"]) {
				if name := ocgName(g); name != "" {
					app.LayerNames = append(app.LayerNames, name)
				}
			}
			c.AS = append(c.AS, app)
		}
		return c
	}
	var out []OCConfig
	if def, ok := r.resolve(props["D"]).(Dict); ok {
		out = append(out, parseOne(def))
	}
	for _, entry := range arrayOf(r, props["Configs"]) {
		if cd, ok := r.resolve(entry).(Dict); ok {
			out = append(out, parseOne(cd))
		}
	}
	return out
}

// SetLayerVisible turns a layer of an existing document on or off,
// appended incrementally. The layer is named as Layers reports it.
func (u *Updater) SetLayerVisible(name string, on bool) error {
	props, ok := u.resolveForEdit(u.catalogEntry("OCProperties")).(Dict)
	if !ok {
		return errors.New("gopdf: the document has no optional content")
	}
	layers := u.r.Layers()
	var target Ref
	for _, l := range layers {
		if l.Name == name {
			target = l.uref
		}
	}
	if target.Num == 0 {
		return errors.New("gopdf: no layer called " + name)
	}
	cfg, _ := u.resolveForEdit(props["D"]).(Dict)
	newCfg := cfg.Clone()
	if newCfg == nil {
		newCfg = Dict{}
	}
	// Derive each layer's current hidden state from the pending configuration
	// rather than u.r.Layers(), so repeated SetLayerVisible calls in the same
	// Updater preserve earlier toggles.
	hidden := make(map[int]bool)
	if cfg != nil {
		if u.resolveForEdit(cfg["BaseState"]) == Name("OFF") {
			if all, ok := u.resolveForEdit(props["OCGs"]).(Array); ok {
				for _, e := range all {
					if ref, ok := e.(Ref); ok {
						hidden[ref.Num] = true
					}
				}
			}
			if onArr, ok := u.resolveForEdit(cfg["ON"]).(Array); ok {
				for _, e := range onArr {
					if ref, ok := e.(Ref); ok {
						delete(hidden, ref.Num)
					}
				}
			}
		} else {
			if offArr, ok := u.resolveForEdit(cfg["OFF"]).(Array); ok {
				for _, e := range offArr {
					if ref, ok := e.(Ref); ok {
						hidden[ref.Num] = true
					}
				}
			}
		}
	}
	// The switched-off list is rebuilt rather than edited, since the one
	// in the file may name the layer more than once or not at all.
	var off Array
	for _, l := range layers {
		hide := hidden[l.uref.Num]
		if l.uref == target {
			hide = !on
		}
		if hide {
			off = append(off, l.uref)
		}
	}
	if len(off) == 0 {
		delete(newCfg, "OFF")
	} else {
		newCfg["OFF"] = off
	}
	// /BaseState OFF inverts the meaning of the lists; rebuilding them
	// under it would hide everything, so it is cleared and the state
	// said outright.
	delete(newCfg, "BaseState")
	delete(newCfg, "ON")

	newProps := props.Clone()
	newProps["D"] = newCfg
	return u.SetCatalogEntry("OCProperties", newProps)
}

// catalogEntry reads a catalog key, preferring what this update wrote.
func (u *Updater) catalogEntry(key Name) any {
	cat := u.r.Catalog()
	if pending, ok := u.changed[refNumOr(u.r.trailer["Root"])].(Dict); ok {
		cat = pending
	}
	return cat[key]
}
