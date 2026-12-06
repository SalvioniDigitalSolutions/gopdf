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
	// Title is the element's /T title.
	Title string
	// Alt is alternate text (/Alt), required for Figure elements in PDF/UA.
	Alt string
	// ActualText overrides the glyph text (/ActualText).
	ActualText string
	// Lang overrides the document language (/Lang) for this element.
	Lang string
	// Parent explicitly nests this element under another container StructTag.
	// When nil, Page.BeginTag nests under the currently open tag on the page
	// (if any) or under the root Document structure element.
	Parent *StructTag
	// Namespace optionally associates a PDF 2.0 namespace URI (/NS) with this
	// structure element (ISO 32000-2 §14.7.4).
	Namespace string
}

// StructTag represents a structure element being authored in a Document's
// logical structure tree.
type StructTag struct {
	role     string
	opts     TagOptions
	page     *Page
	mcids    []int
	children []*StructTag
	parent   *StructTag
	objNum   int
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
	p.op("/%s <</MCID %d>> BDC", role, mcid)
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

// BeginArtifact marks decorative or non-structural content (e.g. "Header",
// "Footer", "Pagination", "Background", or "" for a plain artifact). Call
// EndArtifact to close it.
func (p *Page) BeginArtifact(kind string) {
	p.artifactDepth++
	if kind == "" {
		p.op("/Artifact BMC")
	} else {
		p.op("/Artifact <</Type /%s>> BDC", kind)
	}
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
	nodes         []*StructTag
	nsNums        map[string]int // namespace URI -> objNum
	nsOrder       []string
}

func (d *Document) allocStructTree(alloc func() int) *structTreeAlloc {
	if !d.tagged || d.structRoot == nil {
		return nil
	}
	st := &structTreeAlloc{
		rootNum:       alloc(),
		parentTreeNum: alloc(),
		nsNums:        make(map[string]int),
	}
	for _, uri := range d.namespaces {
		if uri != "" {
			if _, ok := st.nsNums[uri]; !ok {
				st.nsNums[uri] = alloc()
				st.nsOrder = append(st.nsOrder, uri)
			}
		}
	}
	var walk func(n *StructTag)
	walk = func(n *StructTag) {
		n.objNum = alloc()
		st.nodes = append(st.nodes, n)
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
	return st
}

func (d *Document) writeStructTree(ow *offsetWriter, ctx *writeCtx, st *structTreeAlloc,
	pageNums []int, pageIndex map[*Page]int, beginObj func(int), endObj func()) {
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
		"ParentTreeNextKey": int64(len(d.pages)),
	}
	if len(d.roleMap) > 0 {
		rm := Dict{}
		for k, v := range d.roleMap {
			rm[Name(k)] = Name(v)
		}
		rootDict["RoleMap"] = rm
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
	beginObj(st.parentTreeNum)
	writeValue(ow, Dict{"Nums": nums}, &litCtx)
	ow.str("\n")
	endObj()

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
		if n.opts.Title != "" {
			el["T"] = String(textStringBytes(n.opts.Title))
		}
		if n.opts.Alt != "" {
			el["Alt"] = String(textStringBytes(n.opts.Alt))
		}
		if n.opts.ActualText != "" {
			el["ActualText"] = String(textStringBytes(n.opts.ActualText))
		}
		if n.opts.Lang != "" {
			el["Lang"] = String(textStringBytes(n.opts.Lang))
		}
		if n.opts.Namespace != "" {
			if nsNum, ok := st.nsNums[n.opts.Namespace]; ok {
				el["NS"] = Ref{Num: nsNum}
			}
		}
		var kids Array
		for _, mcid := range n.mcids {
			kids = append(kids, int64(mcid))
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

// --- PDF/UA Conformance Checker (ISO 14289-1) ---

// PDFUAIssue describes a single PDF/UA accessibility conformance violation.
type PDFUAIssue struct {
	Code    string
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
