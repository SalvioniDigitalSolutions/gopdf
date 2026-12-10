package gopdf

import (
	"math"
	"strings"
)

// The structure tree.
//
// A tagged PDF says what its content is, not just where it sits: this
// run of glyphs is a heading, that one is a table cell in the second
// row, this image means "quarterly revenue, rising". The page tells you
// none of that — the words come off it in the order the operators drew
// them, which for a two-column page is both columns interleaved.
//
// Reading the tree is what makes the difference between extracting the
// text of a document and extracting the document. It is also the only
// place the alternate text of an image lives, which is the whole of what
// a screen reader has to work with.

// StructUserProperty represents a single entry in a /UserProperties structure
// attribute array (/O /UserProperties /P [...], ISO 32000-1 §14.7.6.4).
type StructUserProperty struct {
	Name      string // /N property name
	Value     any    // /V property value
	Formatted string // /F optional formatted representation
	Hidden    bool   // /H whether hidden from user display
}

// StructObjectRef represents a PDF Object Reference dictionary (/Type /OBJR,
// ISO 32000-1 §14.7.4.4) linking an annotation or XObject into a StructNode.
type StructObjectRef struct {
	Page    int    // 0-based page index from /Pg, or -1 if unspecified
	ObjRef  Ref    // indirect object reference from /Obj
	Subtype string // resolved /Subtype of the referenced object (e.g. "Link", "Widget", "Form")
}

// StructAttr represents a PDF structure attribute object (/A or /ClassMap
// entry, ISO 32000-1 §14.7.6, ISO 32000-2 §14.7.6, PDF/UA-2).
type StructAttr struct {
	// Owner is the required /O attribute owner name (e.g. "Layout", "Table",
	// "List", "PrintField", "UserProperties", "XML-1.00", "HTML-4.01").
	Owner string
	// Layout attributes (§14.8.5.4)
	BBox        *[4]float64 // /BBox [llx lly urx ury]
	Placement   string      // /Placement ("Block", "Inline", "Before", "Start", "End")
	WritingMode string      // /WritingMode ("LrTb", "RlTb", "TbRl")
	// Table attributes (§14.8.5.7)
	ColSpan int      // /ColSpan (>= 1)
	RowSpan int      // /RowSpan (>= 1)
	Scope   string   // /Scope ("Row", "Column", "Both")
	Headers []string // /Headers (array of element /ID strings)
	// List attributes (§14.8.5.5)
	ListNumbering string // /ListNumbering ("None", "Disc", "Circle", "Square", "Decimal", "UpperRoman", "LowerRoman", "UpperAlpha", "LowerAlpha")
	// PrintField attributes (§14.8.5.6)
	Role    string // /Role ("rb", "cb", "pb", "tv")
	Checked string // /Checked ("on", "off", "neutral")
	Desc    string // /Desc
	// UserProperties attributes (§14.7.6.4, /O /UserProperties /P [...])
	UserProperties []StructUserProperty
	// Extra carries any additional custom attribute entries beyond the typed
	// standard fields above.
	Extra map[string]any
}

// StructNode is one element of the structure tree.
type StructNode struct {
	// Type is the element's role: "P", "H1", "Table", "Figure". A
	// document may define its own and map them to the standard ones,
	// which Role resolves.
	Type string
	// Role is Type mapped through the document's role map to a standard
	// type, or Type itself where there is no mapping.
	Role string
	// ID is the element's optional unique identifier (/ID), referenced by
	// Table /Headers attributes.
	ID string
	// Title is the element's own title, where it has one.
	Title string
	// Alt is the alternate text: what an image means, for a reader that
	// cannot see it.
	Alt string
	// ActualText is what the element really says, where the glyphs do
	// not spell it — a ligature drawn as one glyph, a word broken by a
	// decorative rule.
	ActualText string
	// Expansion is the expanded form of an abbreviation (/E, ISO 32000-1 §14.9.5).
	Expansion string
	// Lang is the element's language, where it differs from the
	// document's.
	Lang string
	// Namespace is the PDF 2.0 namespace URI (/NS) of this element, if any.
	Namespace string
	// Classes holds class names attached to this element via /C (resolved
	// through /StructTreeRoot /ClassMap).
	Classes []string
	// Attributes holds structure attribute objects attached to this element
	// via /C (ClassMap) followed by /A (direct attributes, overriding /C).
	Attributes []StructAttr
	// AssociatedFiles holds PDF 2.0 /AF associated files attached to this
	// structure element (ISO 32000-2 §14.13).
	AssociatedFiles []AssociatedFile
	// ObjectRefs holds /Type /OBJR object references (e.g. Link/Widget
	// annotations or XObjects) directly associated with this element (§14.7.4.4).
	ObjectRefs []StructObjectRef
	// Page is the page the element's content sits on, or -1 when the
	// element has no content of its own.
	Page int
	// Children are the elements below this one.
	Children []*StructNode
	// items preserves the exact /K ordering of child StructNodes and MCID/MCR
	// content leaves so StructText reads tagged PDFs in logical reading order.
	items []structItem
}

type structItem struct {
	child   *StructNode // non-nil for a child structure element
	hasMCID bool
	page    int
	mcid    int
	stmRef  Ref // non-zero for /MCR with /Stm (Form XObject stream-scoped MCID)
	hasOBJR bool
	objRef  StructObjectRef
}

// Tagged reports whether the document carries a structure tree.
func (r *Reader) Tagged() bool {
	_, ok := r.resolve(r.Catalog()["StructTreeRoot"]).(Dict)
	return ok
}

// MarkedTagged reports whether the document claims to be a tagged PDF,
// which is a stronger statement than merely carrying a tree: it says the
// tree covers the content in reading order.
func (r *Reader) MarkedTagged() bool {
	mark, ok := r.resolve(r.Catalog()["MarkInfo"]).(Dict)
	if !ok {
		return false
	}
	v, _ := r.resolve(mark["Marked"]).(bool)
	return v
}

// Structure returns the document's structure tree, or nil if it has
// none.
func (r *Reader) Structure() []*StructNode {
	s, root, ok := r.newStructReader()
	if !ok {
		return nil
	}
	return s.children(root["K"], 0)
}

const (
	maxStructNodes  = 100000
	maxStructItems  = 250000
	maxStructVisits = 500000
)

// structReader walks the tree, remembering where it has been.
type structReader struct {
	r       *Reader
	roles   map[string]string
	classes map[string][]StructAttr
	seen    map[int]bool
	nodes   int
	items   int
	visits  int
}

func (s *structReader) readK(v any, defaultPage int, depth int) ([]*StructNode, []structItem) {
	if depth > 64 || v == nil || s.nodes >= maxStructNodes || s.items >= maxStructItems || s.visits >= maxStructVisits {
		return nil, nil
	}
	s.visits++
	res := s.r.resolve(v)
	switch t := res.(type) {
	case int64:
		if defaultPage >= 0 && s.items < maxStructItems {
			s.items++
			return nil, []structItem{{hasMCID: true, page: defaultPage, mcid: int(t)}}
		}
		return nil, nil
	case Array:
		if ref, ok := v.(Ref); ok {
			if s.seen[ref.Num] {
				return nil, nil
			}
			s.seen[ref.Num] = true
		}
		var children []*StructNode
		var items []structItem
		for _, e := range t {
			if s.nodes >= maxStructNodes || s.items >= maxStructItems || s.visits >= maxStructVisits {
				break
			}
			c, it := s.readK(e, defaultPage, depth+1)
			children = append(children, c...)
			items = append(items, it...)
		}
		return children, items
	case Dict:
		ty := s.r.resolve(t["Type"])
		if ty == Name("MCR") {
			if s.items >= maxStructItems {
				return nil, nil
			}
			if mcid, ok := toInt(s.r.resolve(t["MCID"])); ok {
				pg := defaultPage
				if pgRef, ok := t["Pg"].(Ref); ok {
					pg = s.r.pageIndexOf(pgRef)
				}
				var stmRef Ref
				if sr, ok := t["Stm"].(Ref); ok {
					stmRef = sr
				}
				if pg >= 0 || stmRef.Num != 0 {
					s.items++
					return nil, []structItem{{hasMCID: true, page: pg, mcid: mcid, stmRef: stmRef}}
				}
			}
			return nil, nil
		}
		if ty == Name("OBJR") {
			if s.items >= maxStructItems {
				return nil, nil
			}
			pg := defaultPage
			if pgRef, ok := t["Pg"].(Ref); ok {
				pg = s.r.pageIndexOf(pgRef)
			}
			var objRef Ref
			if or, ok := t["Obj"].(Ref); ok {
				objRef = or
			}
			var subtype string
			if objDict, ok := s.r.resolve(t["Obj"]).(Dict); ok {
				if sub, ok := s.r.resolve(objDict["Subtype"]).(Name); ok {
					subtype = string(sub)
				}
			} else if stm, ok := s.r.resolve(t["Obj"]).(*rawStream); ok {
				if sub, ok := s.r.resolve(stm.dict["Subtype"]).(Name); ok {
					subtype = string(sub)
				}
			}
			s.items++
			return nil, []structItem{{
				hasOBJR: true,
				objRef:  StructObjectRef{Page: pg, ObjRef: objRef, Subtype: subtype},
			}}
		}
		if t["S"] == nil {
			return nil, nil
		}
		if s.nodes >= maxStructNodes || s.items >= maxStructItems {
			return nil, nil
		}
		if ref, ok := v.(Ref); ok {
			if s.seen[ref.Num] {
				return nil, nil
			}
			s.seen[ref.Num] = true
		}
		s.nodes++
		s.items++
		child := s.node(t, depth)
		return []*StructNode{child}, []structItem{{child: child}}
	}
	return nil, nil
}

func (s *structReader) children(v any, depth int) []*StructNode {
	c, _ := s.readK(v, -1, depth)
	return c
}

func (s *structReader) node(d Dict, depth int) *StructNode {
	n := &StructNode{Page: -1}
	if ty, ok := s.r.resolve(d["S"]).(Name); ok {
		n.Type = string(ty)
		n.Role = n.Type
		if mapped, ok := s.roles[n.Type]; ok {
			n.Role = mapped
		}
	}
	text := func(key Name) string {
		if v, ok := s.r.resolve(d[key]).(String); ok {
			return decodeTextString(v)
		}
		return ""
	}
	// Per ISO 32000-1 §14.7.2 Table 323, /ID is a byte string (matching /IDTree
	// keys and Table /Headers entries byte-for-byte without PDFDocEncoding).
	if rawID, ok := s.r.resolve(d["ID"]).(String); ok {
		n.ID = string(rawID)
	}
	n.Title, n.Alt = text("T"), text("Alt")
	n.ActualText = text("ActualText")
	n.Expansion = text("E")
	if l, ok := s.r.resolve(d["Lang"]).(String); ok {
		n.Lang = decodeTextString(l)
	}
	if nsDict, ok := s.r.resolve(d["NS"]).(Dict); ok {
		if uri, ok := s.r.resolve(nsDict["NS"]).(String); ok {
			n.Namespace = decodeTextString(uri)
		}
	}
	// Resolve /C class attributes from /ClassMap before direct /A attributes
	// so direct attributes override class attributes in slice order (§14.7.6.1).
	if rawC := d["C"]; rawC != nil {
		switch c := s.r.resolve(rawC).(type) {
		case Name:
			n.Classes = append(n.Classes, string(c))
			n.Attributes = append(n.Attributes, s.classes[string(c)]...)
		case Array:
			for _, item := range c {
				if nm, ok := s.r.resolve(item).(Name); ok {
					n.Classes = append(n.Classes, string(nm))
					n.Attributes = append(n.Attributes, s.classes[string(nm)]...)
				}
			}
		}
	}
	if rawA := d["A"]; rawA != nil {
		n.Attributes = append(n.Attributes, parseStructAttrValue(s.r, rawA)...)
	}
	if pg, ok := d["Pg"].(Ref); ok {
		n.Page = s.r.pageIndexOf(pg)
	}
	if d["AF"] != nil {
		n.AssociatedFiles = s.r.readAFArray(d["AF"], n.Page)
	}
	n.Children, n.items = s.readK(d["K"], n.Page, depth+1)
	for _, it := range n.items {
		if it.hasOBJR {
			n.ObjectRefs = append(n.ObjectRefs, it.objRef)
		}
	}
	// An element with no page of its own sits on the page its content
	// does, which is what a reader means by "where is this heading".
	if n.Page < 0 {
		for _, it := range n.items {
			if it.hasMCID && it.page >= 0 {
				n.Page = it.page
				break
			}
			if it.hasOBJR && it.objRef.Page >= 0 {
				n.Page = it.objRef.Page
				break
			}
			if it.child != nil && it.child.Page >= 0 {
				n.Page = it.child.Page
				break
			}
		}
	}
	return n
}

func (r *Reader) newStructReader() (*structReader, Dict, bool) {
	root, ok := r.resolve(r.Catalog()["StructTreeRoot"]).(Dict)
	if !ok {
		return nil, nil, false
	}
	roles := map[string]string{}
	if m, ok := r.resolve(root["RoleMap"]).(Dict); ok {
		for k, v := range m {
			if to, ok := r.resolve(v).(Name); ok {
				roles[string(k)] = string(to)
			}
		}
	}
	classes := map[string][]StructAttr{}
	if cm, ok := r.resolve(root["ClassMap"]).(Dict); ok {
		for k, v := range cm {
			if attrs := parseStructAttrValue(r, v); len(attrs) > 0 {
				classes[string(k)] = attrs
			}
		}
	}
	return &structReader{r: r, roles: roles, classes: classes, seen: map[int]bool{}}, root, true
}

// idTreeLookup searches a /StructTreeRoot /IDTree name tree using raw byte
// string keys per ISO 32000-1 §14.7.2, with cycle and node-budget protection.
func (r *Reader) idTreeLookup(v any, target string) (any, bool) {
	const maxIDTreeNodes = 65536
	seen := make(map[int]bool)
	visited := 0
	var walk func(v any, depth int) (any, bool)
	walk = func(v any, depth int) (any, bool) {
		if depth > 32 || visited >= maxIDTreeNodes {
			return nil, false
		}
		if ref, ok := v.(Ref); ok {
			if seen[ref.Num] {
				return nil, false
			}
			seen[ref.Num] = true
		}
		node, ok := r.resolve(v).(Dict)
		if !ok {
			return nil, false
		}
		visited++
		if arr, ok := r.resolve(node["Names"]).(Array); ok {
			for i := 0; i+1 < len(arr); i += 2 {
				if key, ok := r.resolve(arr[i]).(String); ok && string(key) == target {
					return arr[i+1], true
				}
			}
		}
		for _, kid := range arrayOf(r, node["Kids"]) {
			if val, found := walk(kid, depth+1); found {
				return val, true
			}
		}
		return nil, false
	}
	return walk(v, 0)
}

// StructByID looks up a structure element by its /ID string via the
// /StructTreeRoot /IDTree name tree (ISO 32000-1 §14.7.2), falling back to a
// full tree scan if /IDTree is omitted.
func (r *Reader) StructByID(id string) *StructNode {
	if id == "" {
		return nil
	}
	s, root, ok := r.newStructReader()
	if !ok {
		return nil
	}
	if idTree := root["IDTree"]; idTree != nil {
		if val, found := r.idTreeLookup(idTree, id); found {
			if d, ok := r.resolve(val).(Dict); ok && d["S"] != nil {
				if ref, isRef := val.(Ref); isRef {
					s.seen[ref.Num] = true
				}
				s.nodes++
				return s.node(d, 0)
			}
		}
	}
	var find func([]*StructNode, int) *StructNode
	find = func(nodes []*StructNode, depth int) *StructNode {
		if depth > 64 {
			return nil
		}
		for _, n := range nodes {
			if n.ID == id {
				return n
			}
			if found := find(n.Children, depth+1); found != nil {
				return found
			}
		}
		return nil
	}
	return find(s.children(root["K"], 0), 0)
}

// StructNodeForMCID resolves a (0-based page, MCID) pair back to its owning
// structure element via the page's /StructParents key and /StructTreeRoot
// /ParentTree number tree (ISO 32000-1 §14.7.4.4).
func (r *Reader) StructNodeForMCID(page, mcid int) *StructNode {
	if page < 0 || page >= len(r.pages) || mcid < 0 {
		return nil
	}
	spKey, ok := toInt(r.resolve(r.pages[page].dict["StructParents"]))
	if !ok {
		return nil
	}
	s, root, ok := r.newStructReader()
	if !ok || root["ParentTree"] == nil {
		return nil
	}
	for _, e := range r.numberTree(root["ParentTree"], 0) {
		if e.key != spKey {
			continue
		}
		arr, ok := r.resolve(e.value).(Array)
		if !ok || mcid >= len(arr) {
			return nil
		}
		if d, ok := r.resolve(arr[mcid]).(Dict); ok && d["S"] != nil {
			if ref, isRef := arr[mcid].(Ref); isRef {
				s.seen[ref.Num] = true
			}
			s.nodes++
			return s.node(d, 0)
		}
		return nil
	}
	return nil
}

// StructNodeForObject resolves an annotation or XObject's /StructParent integer
// key back to its owning structure element via /StructTreeRoot /ParentTree
// (ISO 32000-1 §14.7.4.4).
func (r *Reader) StructNodeForObject(structParent int) *StructNode {
	if structParent < 0 {
		return nil
	}
	s, root, ok := r.newStructReader()
	if !ok || root["ParentTree"] == nil {
		return nil
	}
	for _, e := range r.numberTree(root["ParentTree"], 0) {
		if e.key != structParent {
			continue
		}
		if d, ok := r.resolve(e.value).(Dict); ok && d["S"] != nil {
			if ref, isRef := e.value.(Ref); isRef {
				s.seen[ref.Num] = true
			}
			s.nodes++
			return s.node(d, 0)
		}
		return nil
	}
	return nil
}

// pageIndexOf turns a page object reference into a page number.
func (r *Reader) pageIndexOf(ref Ref) int {
	for i, num := range r.pageRefs {
		if num == ref.Num {
			return i
		}
	}
	return -1
}

// StructText walks the tree and returns what the document says, in the
// order the structure puts it rather than the order the operators drew
// it.
//
// Where an element declares its actual text, that is used in place of
// whatever the glyphs spell; where a figure has alternate text, that
// stands in for the picture. An untagged document has no structure to
// walk and gives back nothing, which is the honest answer — PageText is
// what to use there.
func (r *Reader) StructText() string {
	tree := r.Structure()
	if len(tree) == 0 {
		return ""
	}
	type pageMCIDCache struct {
		page map[int]string
		stms map[Ref]map[int]string
	}
	pageCache := make(map[int]pageMCIDCache)
	loadPage := func(page int) pageMCIDCache {
		c, ok := pageCache[page]
		if !ok {
			pm, sm := r.pageMCIDTextFull(page)
			c = pageMCIDCache{page: pm, stms: sm}
			pageCache[page] = c
		}
		return c
	}
	stmFallbackCache := make(map[Ref]map[int]string)
	mcidText := func(it structItem) string {
		if it.stmRef.Num != 0 {
			if it.page >= 0 {
				if sm := loadPage(it.page).stms[it.stmRef]; sm != nil {
					return sm[it.mcid]
				}
			}
			// Fallback: extract directly from the Form XObject stream once if /Pg was omitted.
			sm, cached := stmFallbackCache[it.stmRef]
			if !cached {
				if stm, ok := r.resolve(it.stmRef).(*rawStream); ok {
					if data, err := r.decodeStream(stm.dict, stm.data); err == nil {
						ex := &textExtractor{
							r:          r,
							lastY:      math.Inf(1),
							visited:    make(map[Ref]bool),
							mcidMode:   true,
							mcidBuf:    make(map[int]*strings.Builder),
							mcidStmBuf: make(map[Ref]map[int]*strings.Builder),
							activeStm:  it.stmRef,
						}
						ex.run(data, stm.dict["Resources"], identityMatrix, 0)
						if inner := ex.mcidStmBuf[it.stmRef]; len(inner) > 0 {
							sm = make(map[int]string, len(inner))
							for id, b := range inner {
								sm[id] = b.String()
							}
						}
					}
				}
				stmFallbackCache[it.stmRef] = sm
			}
			return sm[it.mcid]
		}
		return loadPage(it.page).page[it.mcid]
	}
	var out strings.Builder
	full := false
	writePart := func(s string) {
		if s == "" || full {
			return
		}
		sep := 0
		if out.Len() > 0 {
			sep = 1
		}
		rem := maxExtractedText - out.Len() - sep
		if rem <= 0 {
			full = true
			return
		}
		if len(s) > rem {
			s = truncateUTF8(s, rem)
			full = true
			if s == "" {
				return
			}
		}
		if sep == 1 {
			out.WriteByte('\n')
		}
		out.WriteString(s)
		if out.Len() >= maxExtractedText {
			full = true
		}
	}
	var walk func(nodes []*StructNode, depth int)
	walk = func(nodes []*StructNode, depth int) {
		if depth > 64 || full {
			return
		}
		for _, n := range nodes {
			if full {
				return
			}
			if n.ActualText != "" {
				writePart(n.ActualText)
				continue // the element says what it says; the glyphs below do not
			}
			if n.Alt != "" {
				writePart(n.Alt)
				walk(n.Children, depth+1)
				continue
			}
			if len(n.items) == 0 {
				walk(n.Children, depth+1)
				continue
			}
			var run strings.Builder
			var lastByte byte
			flush := func() {
				if run.Len() > 0 {
					writePart(run.String())
					run.Reset()
					lastByte = 0
				}
			}
			for _, it := range n.items {
				if full {
					return
				}
				if it.hasMCID {
					budget := maxExtractedText - out.Len()
					if out.Len() > 0 && budget > 0 {
						budget--
					}
					if budget <= 0 || run.Len() >= budget {
						flush()
						full = true
						return
					}
					if t := mcidText(it); t != "" {
						if run.Len() > 0 && lastByte != ' ' && lastByte != '\n' && t[0] != ' ' {
							if run.Len() < budget {
								run.WriteByte(' ')
								lastByte = ' '
							} else {
								flush()
								full = true
								return
							}
						}
						rem := budget - run.Len()
						if len(t) > rem {
							t = truncateUTF8(t, rem)
							if len(t) > 0 {
								run.WriteString(t)
								lastByte = t[len(t)-1]
							}
							flush()
							full = true
							return
						}
						run.WriteString(t)
						lastByte = t[len(t)-1]
					}
				} else if it.child != nil {
					flush()
					walk([]*StructNode{it.child}, depth+1)
				}
			}
			flush()
		}
	}
	walk(tree, 0)
	return out.String()
}

func joinLines(parts []string) string {
	return strings.Join(parts, "\n")
}

// StructOutline returns the headings a tagged document declares, in
// order, with their level: H1 is 1, H2 is 2. It is the table of contents
// a document has whether or not it also has bookmarks.
func (r *Reader) StructOutline() []StructHeading {
	pageCache := make(map[int]map[int]string)
	mcidText := func(page, mcid int) string {
		m, ok := pageCache[page]
		if !ok {
			m = r.pageMCIDText(page)
			pageCache[page] = m
		}
		return m[mcid]
	}
	var out []StructHeading
	remaining := maxExtractedText
	var walk func(nodes []*StructNode, depth int)
	walk = func(nodes []*StructNode, depth int) {
		if depth > 64 {
			return
		}
		for _, n := range nodes {
			if level := headingLevel(n.Role); level > 0 {
				txt := headingText(n)
				if txt == "" && remaining > 0 {
					txt = nodeMCIDTextBounded(n, mcidText, remaining)
					remaining -= len(txt)
				}
				out = append(out, StructHeading{
					Level: level, Text: txt, Page: n.Page,
				})
			}
			walk(n.Children, depth+1)
		}
	}
	walk(r.Structure(), 0)
	return out
}

func nodeMCIDText(n *StructNode, mcidText func(page, mcid int) string, depth int) string {
	return nodeMCIDTextBounded(n, mcidText, maxExtractedText)
}

func nodeMCIDTextBounded(n *StructNode, mcidText func(page, mcid int) string, limit int) string {
	if n == nil || limit <= 0 {
		return ""
	}
	var out strings.Builder
	var lastByte byte
	full := false
	var appendText func(part string)
	appendText = func(part string) {
		if part == "" || full {
			return
		}
		if out.Len() > 0 && lastByte != ' ' && part[0] != ' ' {
			if out.Len() >= limit {
				full = true
				return
			}
			out.WriteByte(' ')
			lastByte = ' '
		}
		rem := limit - out.Len()
		if rem <= 0 {
			full = true
			return
		}
		if len(part) > rem {
			part = truncateUTF8(part, rem)
			full = true
			if part == "" {
				return
			}
		}
		out.WriteString(part)
		lastByte = part[len(part)-1]
		if out.Len() >= limit {
			full = true
		}
	}
	var walk func(node *StructNode, depth int)
	walk = func(node *StructNode, depth int) {
		if node == nil || depth > 64 || full {
			return
		}
		for _, it := range node.items {
			if full {
				return
			}
			if it.hasMCID {
				appendText(mcidText(it.page, it.mcid))
			} else if it.child != nil {
				walk(it.child, depth+1)
			}
		}
	}
	walk(n, 0)
	return out.String()
}

// StructHeading is one heading of a tagged document.
type StructHeading struct {
	Level int
	Text  string
	Page  int
}

// headingLevel reads the number off H1..H6, and treats a bare H as the
// top level, which is what a document using the untitled form means.
func headingLevel(role string) int {
	if role == "H" {
		return 1
	}
	if len(role) == 2 && role[0] == 'H' && role[1] >= '1' && role[1] <= '6' {
		return int(role[1] - '0')
	}
	return 0
}

// headingText is the best text a heading offers about itself.
func headingText(n *StructNode) string {
	switch {
	case n.ActualText != "":
		return n.ActualText
	case n.Title != "":
		return n.Title
	case n.Alt != "":
		return n.Alt
	}
	for _, c := range n.Children {
		if t := headingText(c); t != "" {
			return t
		}
	}
	return ""
}

// parseStructAttrValue reads a structure attribute object (/A or /ClassMap
// entry): either a single attribute dictionary or an array of attribute
// dictionaries (skipping optional revision integers per ISO 32000-1 §14.7.6.1).
func parseStructAttrValue(r *Reader, raw any) []StructAttr {
	switch v := r.resolve(raw).(type) {
	case Dict:
		if a, ok := parseStructAttrDict(r, v); ok {
			return []StructAttr{a}
		}
	case Array:
		var out []StructAttr
		for _, item := range v {
			if d, ok := r.resolve(item).(Dict); ok {
				if a, ok := parseStructAttrDict(r, d); ok {
					out = append(out, a)
				}
			}
		}
		return out
	}
	return nil
}

func parseStructAttrDict(r *Reader, d Dict) (StructAttr, bool) {
	var a StructAttr
	if o, ok := r.resolve(d["O"]).(Name); ok {
		a.Owner = string(o)
	}
	if a.Owner == "" && len(d) == 0 {
		return a, false
	}
	for k, rawV := range d {
		if k == "O" {
			continue
		}
		v := r.resolve(rawV)
		switch k {
		case "BBox":
			if arr := floatArray(r, v); len(arr) == 4 {
				bb := [4]float64{arr[0], arr[1], arr[2], arr[3]}
				a.BBox = &bb
			}
		case "Placement":
			if nm, ok := v.(Name); ok {
				a.Placement = string(nm)
			}
		case "WritingMode":
			if nm, ok := v.(Name); ok {
				a.WritingMode = string(nm)
			}
		case "ColSpan":
			if f, ok := toFloat(v); ok && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 && f <= 1<<30 {
				a.ColSpan = int(f)
			}
		case "RowSpan":
			if f, ok := toFloat(v); ok && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 && f <= 1<<30 {
				a.RowSpan = int(f)
			}
		case "Scope":
			if nm, ok := v.(Name); ok {
				a.Scope = string(nm)
			}
		case "Headers":
			if arr, ok := v.(Array); ok {
				for _, h := range arr {
					if s, ok := r.resolve(h).(String); ok {
						a.Headers = append(a.Headers, string(s))
					}
				}
			}
		case "ListNumbering":
			if nm, ok := v.(Name); ok {
				a.ListNumbering = string(nm)
			}
		case "Role":
			if nm, ok := v.(Name); ok {
				a.Role = string(nm)
			}
		case "Checked":
			if nm, ok := v.(Name); ok {
				a.Checked = string(nm)
			}
		case "Desc":
			if s, ok := v.(String); ok {
				a.Desc = decodeTextString(s)
			}
		case "P":
			if a.Owner == "UserProperties" {
				if arr, ok := v.(Array); ok {
					for _, item := range arr {
						pd, ok := r.resolve(item).(Dict)
						if !ok {
							continue
						}
						var prop StructUserProperty
						if s, ok := r.resolve(pd["N"]).(String); ok {
							prop.Name = decodeTextString(s)
						}
						if s, ok := r.resolve(pd["F"]).(String); ok {
							prop.Formatted = decodeTextString(s)
						}
						if h, ok := r.resolve(pd["H"]).(bool); ok {
							prop.Hidden = h
						}
						if pv := r.resolve(pd["V"]); pv != nil {
							switch tv := pv.(type) {
							case String:
								prop.Value = decodeTextString(tv)
							case Name:
								prop.Value = string(tv)
							default:
								prop.Value = tv
							}
						}
						a.UserProperties = append(a.UserProperties, prop)
					}
					continue
				}
			}
			if a.Extra == nil {
				a.Extra = make(map[string]any)
			}
			a.Extra["P"] = v
		default:
			if a.Extra == nil {
				a.Extra = make(map[string]any)
			}
			switch tv := v.(type) {
			case Name:
				a.Extra[string(k)] = string(tv)
			case String:
				a.Extra[string(k)] = decodeTextString(tv)
			default:
				a.Extra[string(k)] = tv
			}
		}
	}
	return a, true
}

func structAttrToDict(a StructAttr) Dict {
	owner := a.Owner
	if owner == "" {
		switch {
		case a.ColSpan > 0 || a.RowSpan > 0 || a.Scope != "" || len(a.Headers) > 0:
			owner = "Table"
		case a.ListNumbering != "":
			owner = "List"
		case a.Role != "" || a.Checked != "" || a.Desc != "":
			owner = "PrintField"
		case len(a.UserProperties) > 0:
			owner = "UserProperties"
		default:
			owner = "Layout"
		}
	}
	d := Dict{"O": Name(owner)}
	if a.BBox != nil {
		d["BBox"] = Array{a.BBox[0], a.BBox[1], a.BBox[2], a.BBox[3]}
	}
	if a.Placement != "" {
		d["Placement"] = Name(a.Placement)
	}
	if a.WritingMode != "" {
		d["WritingMode"] = Name(a.WritingMode)
	}
	if a.ColSpan > 0 {
		d["ColSpan"] = int64(a.ColSpan)
	}
	if a.RowSpan > 0 {
		d["RowSpan"] = int64(a.RowSpan)
	}
	if a.Scope != "" {
		d["Scope"] = Name(a.Scope)
	}
	if len(a.Headers) > 0 {
		arr := make(Array, len(a.Headers))
		for i, h := range a.Headers {
			arr[i] = String(h)
		}
		d["Headers"] = arr
	}
	if a.ListNumbering != "" {
		d["ListNumbering"] = Name(a.ListNumbering)
	}
	if a.Role != "" {
		d["Role"] = Name(a.Role)
	}
	if a.Checked != "" {
		d["Checked"] = Name(a.Checked)
	}
	if a.Desc != "" {
		d["Desc"] = String(textStringBytes(a.Desc))
	}
	if len(a.UserProperties) > 0 {
		pArr := make(Array, len(a.UserProperties))
		for i, prop := range a.UserProperties {
			pd := Dict{"N": String(textStringBytes(prop.Name))}
			if prop.Value != nil {
				switch tv := prop.Value.(type) {
				case string:
					pd["V"] = String(textStringBytes(tv))
				case int:
					pd["V"] = int64(tv)
				default:
					pd["V"] = tv
				}
			}
			if prop.Formatted != "" {
				pd["F"] = String(textStringBytes(prop.Formatted))
			}
			if prop.Hidden {
				pd["H"] = true
			}
			pArr[i] = pd
		}
		d["P"] = pArr
	}
	for k, v := range a.Extra {
		if k == "" || k == "O" {
			continue
		}
		switch tv := v.(type) {
		case string:
			d[Name(k)] = String(textStringBytes(tv))
		case int:
			d[Name(k)] = int64(tv)
		default:
			d[Name(k)] = tv
		}
	}
	return d
}
