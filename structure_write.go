package gopdf

import (
	"fmt"
	"sort"
	"strings"
)

// Tagged PDF & PDF/UA authoring and conformance checking (ISO 32000-1
// §14.7–14.8, ISO 14289-1).

// TagOptions configures a structure element created via Document.AddStructContainer
// or Page.BeginTag.
type TagOptions struct {
	// ID is the optional unique element identifier (/ID), used e.g. by Table
	// cell /Headers references.
	ID string
	// Title is the element's /T title.
	Title string
	// Alt is alternate text (/Alt), required for Figure elements in PDF/UA.
	Alt string
	// ActualText overrides the glyph text (/ActualText).
	ActualText string
	// Expansion provides the expanded form of an abbreviation (/E, §14.9.5).
	Expansion string
	// Lang overrides the document language (/Lang) for this element.
	Lang string
	// Parent explicitly nests this element under another container StructTag.
	// When nil, Page.BeginTag nests under the currently open tag on the page
	// (if any) or under the root Document structure element.
	Parent *StructTag
	// Namespace optionally associates a PDF 2.0 namespace URI (/NS) with this
	// structure element (ISO 32000-2 §14.7.4).
	Namespace string
	// Attributes attaches one or more structure attribute objects (/A, §14.7.6).
	Attributes []StructAttr
	// Classes attaches one or more attribute class names (/C) defined in
	// Document.SetStructClassMap.
	Classes []string
	// AssociatedFiles optionally attaches PDF 2.0 /AF associated files to this
	// structure element (ISO 32000-2 §14.13).
	AssociatedFiles []AssociatedFileSpec
}

// StructTag represents a structure element being authored in a Document's
// logical structure tree.
type StructTag struct {
	role      string
	opts      TagOptions
	page      *Page
	mcids     []int
	objrLinks []int // indices into page.links for /Type /OBJR children
	children  []*StructTag
	parent    *StructTag
	objNum    int
	afRefs    []rawRef
}

// AttachAssociated attaches a PDF 2.0 /AF associated file directly to this
// structure element (ISO 32000-2 §14.13).
func (t *StructTag) AttachAssociated(spec AssociatedFileSpec) {
	if t == nil {
		return
	}
	t.opts.AssociatedFiles = append(t.opts.AssociatedFiles, spec)
}

// EnableTagging turns on Tagged PDF generation for the document, writing
// /StructTreeRoot, /ParentTree, /MarkInfo << /Marked true >>, catalog /Lang,
// /Tabs /S on pages, and /ViewerPreferences << /DisplayDocTitle true >>.
func (d *Document) EnableTagging(lang string) {
	d.tagged = true
	if lang != "" {
		d.lang = lang
	}
	if d.structRoot == nil {
		d.structRoot = &StructTag{role: "Document"}
	}
	if d.viewerPrefs == nil {
		d.viewerPrefs = &ViewerPreferences{DisplayDocTitle: true}
	} else {
		d.viewerPrefs.DisplayDocTitle = true
	}
}

// SetRoleMap defines custom structure role mappings (/RoleMap in /StructTreeRoot),
// e.g. map[string]string{"Subtitle": "H2"}.
func (d *Document) SetRoleMap(m map[string]string) {
	d.roleMap = make(map[string]string, len(m))
	for k, v := range m {
		d.roleMap[k] = v
	}
}

// SetStructClassMap defines reusable structure attribute classes (/ClassMap in
// /StructTreeRoot, ISO 32000-1 §14.7.6.1) referenced by TagOptions.Classes.
func (d *Document) SetStructClassMap(m map[string]StructAttr) {
	d.classMap = make(map[string]StructAttr, len(m))
	for k, v := range m {
		d.classMap[k] = v
	}
}

// AddStructContainer creates a logical container element (such as "Sect",
// "Table", "TR", "L", or "LI") that groups child structure elements without
// emitting its own marked-content sequence.
func (d *Document) AddStructContainer(role string, opts TagOptions) *StructTag {
	if !d.tagged {
		d.EnableTagging(d.lang)
	}
	if role == "" {
		role = "Div"
	}
	parent := opts.Parent
	if parent == nil {
		parent = d.structRoot
	}
	tag := &StructTag{role: role, opts: opts, parent: parent}
	parent.children = append(parent.children, tag)
	return tag
}

// BeginTag opens a tagged marked-content sequence on this page and registers a
// structure element in the document's structure tree. Call EndTag to close it.
func (p *Page) BeginTag(role string, opts TagOptions) *StructTag {
	if !p.doc.tagged {
		p.doc.EnableTagging(p.doc.lang)
	}
	if role == "" {
		role = "P"
	}
	parent := opts.Parent
	if parent == nil {
		if n := len(p.tagStack); n > 0 {
			parent = p.tagStack[n-1]
		} else {
			parent = p.doc.structRoot
		}
	}
	mcid := len(p.mcidTags)
	tag := &StructTag{
		role:   role,
		opts:   opts,
		page:   p,
		mcids:  []int{mcid},
		parent: parent,
	}
	parent.children = append(parent.children, tag)
	p.mcidTags = append(p.mcidTags, tag)
	p.tagStack = append(p.tagStack, tag)
	p.op("%s <</MCID %d>> BDC", formatPDFName(role), mcid)
	return tag
}

// EndTag closes the innermost BeginTag opened on this page.
func (p *Page) EndTag() {
	if len(p.tagStack) == 0 {
		return
	}
	p.tagStack = p.tagStack[:len(p.tagStack)-1]
	p.op("EMC")
}

// TagLastLink wraps the most recently added link annotation on this page in a
// /Link structure element containing an ISO 32000-1 §14.7.4.4 /Type /OBJR
// object reference and assigns it a matching /StructParent + /ParentTree entry.
func (p *Page) TagLastLink(opts TagOptions) *StructTag {
	if len(p.links) == 0 {
		return nil
	}
	if !p.doc.tagged {
		p.doc.EnableTagging(p.doc.lang)
	}
	parent := opts.Parent
	if parent == nil {
		if n := len(p.tagStack); n > 0 {
			parent = p.tagStack[n-1]
		} else {
			parent = p.doc.structRoot
		}
	}
	linkIdx := len(p.links) - 1
	tag := &StructTag{
		role:      "Link",
		opts:      opts,
		page:      p,
		objrLinks: []int{linkIdx},
		parent:    parent,
	}
	parent.children = append(parent.children, tag)
	return tag
}

// BeginArtifact marks decorative or non-structural content (e.g. "Header",
// "Footer", "Pagination", "Background", or "" for a plain artifact). Call
// EndArtifact to close it.
func (p *Page) BeginArtifact(kind string) {
	p.artifactDepth++
	if kind == "" {
		p.op("/Artifact BMC")
	} else {
		p.op("/Artifact <</Type %s>> BDC", formatPDFName(kind))
	}
}

// formatPDFName escapes name with PDF #XX name syntax matching writeName so
// content-stream operators stay syntactically valid even when role or artifact
// names contain spaces, delimiters, or non-ASCII bytes.
func formatPDFName(name string) string {
	var b strings.Builder
	writeName(&b, Name(name))
	return b.String()
}

// EndArtifact closes the innermost BeginArtifact opened on this page.
func (p *Page) EndArtifact() {
	if p.artifactDepth <= 0 {
		return
	}
	p.artifactDepth--
	p.op("EMC")
}

// structTreeAlloc holds pre-allocated object numbers for /StructTreeRoot and
// all structure elements, namespace dictionaries, and the /ParentTree.
type structTreeAlloc struct {
	rootNum       int
	parentTreeNum int
	idTreeNum     int
	hasUserProps  bool
	nodes         []*StructTag
	nsNums        map[string]int // namespace URI -> objNum
	nsOrder       []string
	linkParents   map[*Page]map[int]int    // page -> linkIdx -> StructParent key
	linkAlt       map[*Page]map[int]string // page -> linkIdx -> its /Link element's /Alt
	objrEntries   []struct {
		key    int
		objNum int
	}
	parentNextKey int
}

func (d *Document) allocStructTree(alloc func() int) *structTreeAlloc {
	if !d.tagged || d.structRoot == nil {
		return nil
	}
	st := &structTreeAlloc{
		rootNum:       alloc(),
		parentTreeNum: alloc(),
		nsNums:        make(map[string]int),
		linkParents:   make(map[*Page]map[int]int),
		linkAlt:       make(map[*Page]map[int]string),
		parentNextKey: len(d.pages),
	}
	for _, uri := range d.namespaces {
		if uri != "" {
			if _, ok := st.nsNums[uri]; !ok {
				st.nsNums[uri] = alloc()
				st.nsOrder = append(st.nsOrder, uri)
			}
		}
	}
	hasIDs := false
	var walk func(n *StructTag)
	walk = func(n *StructTag) {
		n.objNum = alloc()
		st.nodes = append(st.nodes, n)
		if n.opts.ID != "" {
			hasIDs = true
		}
		for _, a := range n.opts.Attributes {
			if a.Owner == "UserProperties" || len(a.UserProperties) > 0 {
				st.hasUserProps = true
			}
		}
		if n.page != nil && len(n.objrLinks) > 0 {
			if st.linkParents[n.page] == nil {
				st.linkParents[n.page] = make(map[int]int)
			}
			for _, li := range n.objrLinks {
				key := st.parentNextKey
				st.parentNextKey++
				st.linkParents[n.page][li] = key
				if alt := strings.TrimSpace(n.opts.Alt); alt != "" {
					if st.linkAlt[n.page] == nil {
						st.linkAlt[n.page] = make(map[int]string)
					}
					st.linkAlt[n.page][li] = alt
				}
				st.objrEntries = append(st.objrEntries, struct {
					key    int
					objNum int
				}{key: key, objNum: n.objNum})
			}
		}
		if uri := n.opts.Namespace; uri != "" {
			if _, ok := st.nsNums[uri]; !ok {
				st.nsNums[uri] = alloc()
				st.nsOrder = append(st.nsOrder, uri)
			}
		}
		for _, c := range n.children {
			walk(c)
		}
	}
	walk(d.structRoot)
	if hasIDs {
		st.idTreeNum = alloc()
	}
	return st
}

func (d *Document) writeStructTree(ow *offsetWriter, ctx *writeCtx, st *structTreeAlloc,
	pageNums []int, annotNums [][]int, pageIndex map[*Page]int, beginObj func(int), endObj func()) {
	if st == nil {
		return
	}
	litCtx := *ctx
	litCtx.refsAreLiteral = true

	// /StructTreeRoot
	beginObj(st.rootNum)
	rootDict := Dict{
		"Type":              Name("StructTreeRoot"),
		"K":                 Ref{Num: d.structRoot.objNum},
		"ParentTree":        Ref{Num: st.parentTreeNum},
		"ParentTreeNextKey": int64(st.parentNextKey),
	}
	if st.idTreeNum != 0 {
		rootDict["IDTree"] = Ref{Num: st.idTreeNum}
	}
	if len(d.roleMap) > 0 {
		rm := Dict{}
		for k, v := range d.roleMap {
			rm[Name(k)] = Name(v)
		}
		rootDict["RoleMap"] = rm
	}
	if len(d.classMap) > 0 {
		cm := Dict{}
		for k, attr := range d.classMap {
			cm[Name(k)] = structAttrToDict(attr)
		}
		rootDict["ClassMap"] = cm
	}
	if len(st.nsOrder) > 0 {
		arr := make(Array, len(st.nsOrder))
		for i, uri := range st.nsOrder {
			arr[i] = Ref{Num: st.nsNums[uri]}
		}
		rootDict["Namespaces"] = arr
	}
	writeValue(ow, rootDict, &litCtx)
	ow.str("\n")
	endObj()

	// PDF 2.0 /Namespace objects (§14.7.4)
	for _, uri := range st.nsOrder {
		beginObj(st.nsNums[uri])
		writeValue(ow, Dict{
			"Type": Name("Namespace"),
			"NS":   String(textStringBytes(uri)),
		}, &litCtx)
		ow.str("\n")
		endObj()
	}

	// /ParentTree number tree mapping each page's StructParents key -> [structElemRefs...]
	// and each tagged object's /StructParent key -> structElemRef.
	var nums Array
	for i, p := range d.pages {
		if len(p.mcidTags) == 0 {
			continue
		}
		arr := make(Array, len(p.mcidTags))
		for mcid, tag := range p.mcidTags {
			arr[mcid] = Ref{Num: tag.objNum}
		}
		nums = append(nums, int64(i), arr)
	}
	for _, oe := range st.objrEntries {
		nums = append(nums, int64(oe.key), Ref{Num: oe.objNum})
	}
	beginObj(st.parentTreeNum)
	writeValue(ow, Dict{"Nums": nums}, &litCtx)
	ow.str("\n")
	endObj()

	// /IDTree name tree mapping sorted /ID byte strings -> StructElem refs (§14.7.2).
	if st.idTreeNum != 0 {
		type idPair struct {
			id     string
			objNum int
		}
		var pairs []idPair
		for _, n := range st.nodes {
			if n.opts.ID != "" {
				pairs = append(pairs, idPair{id: n.opts.ID, objNum: n.objNum})
			}
		}
		sort.Slice(pairs, func(i, j int) bool { return pairs[i].id < pairs[j].id })
		names := make(Array, 0, len(pairs)*2)
		for _, pr := range pairs {
			names = append(names, String(pr.id), Ref{Num: pr.objNum})
		}
		beginObj(st.idTreeNum)
		writeValue(ow, Dict{"Names": names}, &litCtx)
		ow.str("\n")
		endObj()
	}

	// Structure elements
	for _, n := range st.nodes {
		beginObj(n.objNum)
		parentNum := st.rootNum
		if n.parent != nil {
			parentNum = n.parent.objNum
		}
		el := Dict{
			"Type": Name("StructElem"),
			"S":    Name(n.role),
			"P":    Ref{Num: parentNum},
		}
		if n.page != nil {
			if idx, ok := pageIndex[n.page]; ok {
				el["Pg"] = Ref{Num: pageNums[idx]}
			}
		}
		if n.opts.ID != "" {
			el["ID"] = String(n.opts.ID)
		}
		if n.opts.Title != "" {
			el["T"] = String(textStringBytes(n.opts.Title))
		}
		if n.opts.Alt != "" {
			el["Alt"] = String(textStringBytes(n.opts.Alt))
		}
		if n.opts.ActualText != "" {
			el["ActualText"] = String(textStringBytes(n.opts.ActualText))
		}
		if n.opts.Expansion != "" {
			el["E"] = String(textStringBytes(n.opts.Expansion))
		}
		if n.opts.Lang != "" {
			el["Lang"] = String(textStringBytes(n.opts.Lang))
		}
		if n.opts.Namespace != "" {
			if nsNum, ok := st.nsNums[n.opts.Namespace]; ok {
				el["NS"] = Ref{Num: nsNum}
			}
		}
		if len(n.opts.Classes) == 1 {
			el["C"] = Name(n.opts.Classes[0])
		} else if len(n.opts.Classes) > 1 {
			cArr := make(Array, len(n.opts.Classes))
			for i, cls := range n.opts.Classes {
				cArr[i] = Name(cls)
			}
			el["C"] = cArr
		}
		if len(n.opts.Attributes) == 1 {
			el["A"] = structAttrToDict(n.opts.Attributes[0])
		} else if len(n.opts.Attributes) > 1 {
			aArr := make(Array, len(n.opts.Attributes))
			for i, attr := range n.opts.Attributes {
				aArr[i] = structAttrToDict(attr)
			}
			el["A"] = aArr
		}
		if len(n.afRefs) > 0 {
			afArr := make(Array, len(n.afRefs))
			for i, rr := range n.afRefs {
				afArr[i] = Ref{Num: ctx.ref(rr)}
			}
			el["AF"] = afArr
		}
		var kids Array
		for _, mcid := range n.mcids {
			kids = append(kids, int64(mcid))
		}
		if n.page != nil && len(n.objrLinks) > 0 {
			if pi, ok := pageIndex[n.page]; ok && pi < len(annotNums) {
				for _, li := range n.objrLinks {
					if li >= 0 && li < len(annotNums[pi]) {
						kids = append(kids, Dict{
							"Type": Name("OBJR"),
							"Pg":   Ref{Num: pageNums[pi]},
							"Obj":  Ref{Num: annotNums[pi][li]},
						})
					}
				}
			}
		}
		for _, ch := range n.children {
			kids = append(kids, Ref{Num: ch.objNum})
		}
		if len(kids) == 1 {
			el["K"] = kids[0]
		} else if len(kids) > 1 {
			el["K"] = kids
		}
		writeValue(ow, el, &litCtx)
		ow.str("\n")
		endObj()
	}
}

// --- PDF/UA Conformance Authoring & Checker (ISO 14289-1 & ISO 14289-2) ---

// PDFUAConformance identifies a PDF/UA accessibility standard part.
type PDFUAConformance string

const (
	// NamespacePDF20 is the ISO 32000-2 standard structure namespace URI.
	NamespacePDF20 = "http://iso.org/pdf2/ssn"
	// PDFUA1 targets ISO 14289-1:2014 (PDF 1.7 universal accessibility).
	PDFUA1 PDFUAConformance = "1"
	// PDFUA2 targets ISO 14289-2:2024 (PDF 2.0 universal accessibility).
	PDFUA2 PDFUAConformance = "2"
)

// Namespaces returns the PDF 2.0 structure namespace URIs declared in
// /StructTreeRoot /Namespaces (ISO 32000-2 §14.7.4).
func (r *Reader) Namespaces() []string {
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	root, ok := r.resolve(cat["StructTreeRoot"]).(Dict)
	if !ok {
		return nil
	}
	arr, ok := r.resolve(root["Namespaces"]).(Array)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range arr {
		if nd, ok := r.resolve(item).(Dict); ok {
			if uri, ok := r.resolve(nd["NS"]).(String); ok {
				if s := decodeTextString(uri); s != "" {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// SetPDFUA configures the document for PDF/UA-1 or PDF/UA-2 accessibility
// conformance, automatically enabling tagging, XMP metadata (with pdfuaid
// identification and XMP extension schema), /DisplayDocTitle, and for PDF/UA-2
// PDF 2.0 mode with the ISO 32000-2 standard structure namespace.
func (d *Document) SetPDFUA(level PDFUAConformance, lang string) {
	d.pdfua = level
	if level != "" {
		d.EnableTagging(lang)
		d.wantXMP = true
		if level == PDFUA2 {
			d.SetPDF20()
			d.AddNamespace(NamespacePDF20)
			if d.structRoot != nil && d.structRoot.opts.Namespace == "" {
				d.structRoot.opts.Namespace = NamespacePDF20
			}
		}
	}
}

func pdfuaXMP(level PDFUAConformance) string {
	switch level {
	case PDFUA1:
		return "   <pdfuaid:part xmlns:pdfuaid=\"http://www.aiim.org/pdfua/ns/id/\">1</pdfuaid:part>\n"
	case PDFUA2:
		return "   <pdfuaid:part xmlns:pdfuaid=\"http://www.aiim.org/pdfua/ns/id/\">2</pdfuaid:part>\n" +
			"   <pdfuaid:rev xmlns:pdfuaid=\"http://www.aiim.org/pdfua/ns/id/\">2024</pdfuaid:rev>\n"
	default:
		return ""
	}
}

// PDFUAIssue describes a single PDF/UA accessibility conformance violation.
// Reader.CheckPDFUA and CheckPDFUALevel set Code; CheckPDFUA(r) and
// CheckPDFUA2 set Rule. Both set Message and Page.
type PDFUAIssue struct {
	Code    string
	Rule    string
	Message string
	Page    int // 0-based page index, or -1 for document-level issues
}

// CheckPDFUA inspects the document against core ISO 14289-1 (PDF/UA-1)
// accessibility requirements and returns any issues found.
func (r *Reader) CheckPDFUA() []PDFUAIssue {
	var issues []PDFUAIssue
	cat := r.Catalog()
	if !r.Tagged() {
		issues = append(issues, PDFUAIssue{
			Code: "NOT_TAGGED", Message: "document catalog lacks /StructTreeRoot", Page: -1,
		})
	}
	if !r.MarkedTagged() {
		issues = append(issues, PDFUAIssue{
			Code: "NOT_MARKED", Message: "document catalog /MarkInfo /Marked is not true", Page: -1,
		})
	}
	lang := ""
	if cat != nil {
		if s, ok := r.resolve(cat["Lang"]).(String); ok {
			lang = strings.TrimSpace(decodeTextString(s))
		}
	}
	if lang == "" {
		issues = append(issues, PDFUAIssue{
			Code: "MISSING_LANG", Message: "document catalog lacks /Lang", Page: -1,
		})
	}
	info := r.Info()
	if strings.TrimSpace(info.Title) == "" {
		issues = append(issues, PDFUAIssue{
			Code: "MISSING_TITLE", Message: "document lacks a non-empty Title in /Info", Page: -1,
		})
	}
	if !r.ViewerPreferences().DisplayDocTitle {
		issues = append(issues, PDFUAIssue{
			Code: "DISPLAY_DOC_TITLE", Message: "/ViewerPreferences /DisplayDocTitle is not true", Page: -1,
		})
	}

	// Check structure tree: Figures need Alt/ActualText; headings must not skip levels.
	lastHeading := 0
	var walk func(nodes []*StructNode, depth int)
	walk = func(nodes []*StructNode, depth int) {
		if depth > 64 {
			return
		}
		for _, n := range nodes {
			if n.Role == "Figure" && strings.TrimSpace(n.Alt) == "" && strings.TrimSpace(n.ActualText) == "" {
				issues = append(issues, PDFUAIssue{
					Code:    "FIGURE_MISSING_ALT",
					Message: "Figure structure element lacks /Alt or /ActualText",
					Page:    n.Page,
				})
			}
			if lvl := headingLevel(n.Role); lvl > 0 {
				if lastHeading > 0 && lvl > lastHeading+1 {
					issues = append(issues, PDFUAIssue{
						Code:    "HEADING_SKIP",
						Message: fmt.Sprintf("heading level skipped from H%d to H%d", lastHeading, lvl),
						Page:    n.Page,
					})
				}
				lastHeading = lvl
			}
			// Table header cells (TH) should specify /Scope or /ID for screen-reader association.
			if n.Role == "TH" {
				hasScope := n.ID != ""
				for _, a := range n.Attributes {
					if a.Scope != "" || len(a.Headers) > 0 {
						hasScope = true
						break
					}
				}
				if !hasScope {
					issues = append(issues, PDFUAIssue{
						Code:    "TABLE_TH_MISSING_SCOPE",
						Message: "TH table header cell lacks /Scope attribute or /ID",
						Page:    n.Page,
					})
				}
			}
			// List containers (L) must only contain LI, Caption, or nested L elements.
			if n.Role == "L" {
				for _, ch := range n.Children {
					if ch.Role != "LI" && ch.Role != "Caption" && ch.Role != "L" {
						issues = append(issues, PDFUAIssue{
							Code:    "LIST_INVALID_CHILD",
							Message: fmt.Sprintf("L list contains unexpected child role %q (expected LI or Caption)", ch.Role),
							Page:    ch.Page,
						})
					}
				}
			}
			// Link structure elements should carry an /OBJR annotation reference and accessible text.
			if n.Role == "Link" {
				if len(n.ObjectRefs) == 0 {
					issues = append(issues, PDFUAIssue{
						Code:    "LINK_MISSING_OBJR",
						Message: "Link structure element lacks /Type /OBJR annotation reference",
						Page:    n.Page,
					})
				}
				if strings.TrimSpace(n.Alt) == "" && strings.TrimSpace(n.ActualText) == "" && len(n.items) == len(n.ObjectRefs) {
					issues = append(issues, PDFUAIssue{
						Code:    "LINK_MISSING_ALT",
						Message: "Link structure element lacks /Alt description or link text",
						Page:    n.Page,
					})
				}
			}
			walk(n.Children, depth+1)
		}
	}
	walk(r.Structure(), 0)

	// Check pages for embedded fonts and /Tabs /S when annotations exist.
	for i := range r.pages {
		pd := r.pages[i].dict
		if annots, ok := r.resolve(pd["Annots"]).(Array); ok && len(annots) > 0 {
			if tabs, ok := r.resolve(pd["Tabs"]).(Name); !ok || tabs != "S" {
				issues = append(issues, PDFUAIssue{
					Code:    "MISSING_PAGE_TABS",
					Message: "page with annotations does not set /Tabs /S",
					Page:    i,
				})
			}
		}
		res, _ := r.resolve(r.pages[i].resources).(Dict)
		fonts, _ := r.resolve(res["Font"]).(Dict)
		keys := make([]string, 0, len(fonts))
		for k := range fonts {
			keys = append(keys, string(k))
		}
		sort.Strings(keys)
		for _, k := range keys {
			fd, ok := r.resolve(fonts[Name(k)]).(Dict)
			if !ok {
				continue
			}
			sub, _ := r.resolve(fd["Subtype"]).(Name)
			if sub == "Type3" {
				continue // Type 3 glyph programs live directly inside /CharProcs
			}
			if !r.fontIsEmbedded(fd) {
				issues = append(issues, PDFUAIssue{
					Code:    "UNEMBEDDED_FONT",
					Message: fmt.Sprintf("font /%s is not embedded", k),
					Page:    i,
				})
			}
		}
	}
	// Annotations must be tagged (ISO 14289-1 §7.18); the same rules as
	// CheckPDFUA(r) apply.
	checkAnnotationTagsPDFUA(r, func(page int, rule, msg string) {
		issues = append(issues, PDFUAIssue{Code: "UNTAGGED_ANNOTATION", Rule: rule, Message: msg, Page: page})
	})
	return issues
}

// CheckPDFUALevel inspects the document against ISO 14289-1 (PDFUA1) or
// ISO 14289-2 (PDFUA2), adding XMP identification, PDF 2.0 version/namespace,
// font ToUnicode, and widget tooltip (/TU) checks to CheckPDFUA.
func (r *Reader) CheckPDFUALevel(level PDFUAConformance) []PDFUAIssue {
	issues := r.CheckPDFUA()
	x := r.XMP()
	if len(x.Raw) == 0 {
		issues = append(issues, PDFUAIssue{
			Code: "MISSING_XMP", Message: "PDF/UA requires an XMP metadata packet", Page: -1,
		})
	} else {
		if strings.TrimSpace(x.Title) == "" {
			issues = append(issues, PDFUAIssue{
				Code: "MISSING_XMP_TITLE", Message: "XMP metadata lacks dc:title", Page: -1,
			})
		}
		if x.PDFUAPart != string(level) {
			issues = append(issues, PDFUAIssue{
				Code:    "PDFUA_ID_MISMATCH",
				Message: fmt.Sprintf("XMP pdfuaid:part is %q, want %q", x.PDFUAPart, level),
				Page:    -1,
			})
		}
		if level == PDFUA2 && strings.TrimSpace(x.PDFUARev) == "" {
			issues = append(issues, PDFUAIssue{
				Code: "PDFUA2_MISSING_REV", Message: "PDF/UA-2 XMP metadata requires pdfuaid:rev", Page: -1,
			})
		}
	}
	if level == PDFUA2 {
		if r.Version() != "2.0" {
			issues = append(issues, PDFUAIssue{
				Code:    "PDFUA2_VERSION",
				Message: fmt.Sprintf("PDF/UA-2 requires PDF 2.0, got %q", r.Version()),
				Page:    -1,
			})
		}
		hasPDF20NS := false
		for _, ns := range r.Namespaces() {
			if ns == NamespacePDF20 {
				hasPDF20NS = true
				break
			}
		}
		if !hasPDF20NS {
			issues = append(issues, PDFUAIssue{
				Code:    "PDFUA2_MISSING_NAMESPACE",
				Message: "PDF/UA-2 requires the PDF 2.0 standard structure namespace in /StructTreeRoot /Namespaces",
				Page:    -1,
			})
		}
	}
	for i := range r.pages {
		res, _ := r.resolve(r.pages[i].resources).(Dict)
		if fonts, ok := r.resolve(res["Font"]).(Dict); ok {
			keys := make([]string, 0, len(fonts))
			for k := range fonts {
				keys = append(keys, string(k))
			}
			sort.Strings(keys)
			for _, k := range keys {
				if fd, ok := r.resolve(fonts[Name(k)]).(Dict); ok {
					if !fontHasToUnicode(r, fd) {
						issues = append(issues, PDFUAIssue{
							Code:    "MISSING_TOUNICODE",
							Message: fmt.Sprintf("font /%s lacks Unicode mapping (/ToUnicode)", k),
							Page:    i,
						})
					}
				}
			}
		}
		if annots, ok := r.resolve(r.pages[i].dict["Annots"]).(Array); ok {
			for _, av := range annots {
				ad, ok := r.resolve(av).(Dict)
				if !ok || r.resolve(ad["Subtype"]) != Name("Widget") {
					continue
				}
				tu, _ := r.resolve(ad["TU"]).(String)
				if strings.TrimSpace(decodeTextString(tu)) == "" {
					if parent, ok := r.resolve(ad["Parent"]).(Dict); ok {
						tu, _ = r.resolve(parent["TU"]).(String)
					}
				}
				if strings.TrimSpace(decodeTextString(tu)) == "" {
					issues = append(issues, PDFUAIssue{
						Code:    "WIDGET_MISSING_TOOLTIP",
						Message: "form widget annotation lacks /TU accessible description",
						Page:    i,
					})
				}
			}
		}
	}
	return issues
}

func (r *Reader) fontIsEmbedded(fd Dict) bool {
	if sub, _ := r.resolve(fd["Subtype"]).(Name); sub == "Type0" {
		if desc, ok := r.resolve(fd["DescendantFonts"]).(Array); ok && len(desc) > 0 {
			if cid, ok := r.resolve(desc[0]).(Dict); ok {
				fd = cid
			}
		}
	}
	desc, ok := r.resolve(fd["FontDescriptor"]).(Dict)
	if !ok {
		return false
	}
	return desc["FontFile"] != nil || desc["FontFile2"] != nil || desc["FontFile3"] != nil
}
