package gopdf

import (
	"fmt"
	"strings"
)

// Tagging of annotations in a document that has a structure tree.
//
// ISO 32000-1 §14.7.4.4 and §14.8.4.4.2 and ISO 14289-1 §7.18 ask that every
// annotation a reader can see belongs to the structure tree: the annotation
// carries a /StructParent key, the /ParentTree maps that key to a structure
// element, and the element points back at the annotation with an object
// reference (/OBJR). Links sit in a /Link element next to the text they make
// clickable, form widgets in a /Form element and anything else in an /Annot
// element.

// annotTag is the structure element planned for one annotation.
type annotTag struct {
	page   int        // page index
	annot  int        // annotation object number
	role   string     // "Link", "Form" or "Annot"
	key    int        // /StructParent key
	elem   int        // structure element object number
	parent int        // parent structure element object number
	mcid   int        // marked-content ID of the annotation's text, or -1
	rect   [4]float64 // annotation rectangle, PDF user space
	alt    string     // a link's description, written as /Alt when it has no text (mcid < 0)
	placed bool
}

// leafKid is one entry of a structure leaf's /K: a marked-content reference
// when tag is nil, otherwise a nested annotation element.
type leafKid struct {
	mcid int
	tag  *annotTag
}

// topStructNum is a Document-level structure element and the page its
// content starts on.
type topStructNum struct {
	num, page int
}

// annotTagPlan wires a document's annotations into its structure tree for
// one WriteTo call.
type annotTagPlan struct {
	tags []*annotTag
	// links locates the tag of a link drawn through Page.LinkURL or
	// LinkPage; widgets and annotations added through the page API carry
	// theirs in their structParent field.
	links map[[2]int]*annotTag // (page, index into Page.links)
	// raw holds tags for imported annotation dictionaries stored in d.raw,
	// keyed by their index there; direct is for annotation dictionaries
	// stored directly in Page.rawAnnots, keyed by (page, index), which are
	// written as objects of their own so that an /OBJR can point at them.
	raw    map[int]*annotTag
	direct map[[2]int]*annotTag
	// leafKids replaces the /K of a structure leaf, keyed by its object
	// number; dropActual lists leaves whose /ActualText would hide a
	// nested link's own text from assistive technology.
	leafKids   map[int][]leafKid
	dropActual map[int]bool
	top        []topStructNum
	pageTabs   []bool
	nextKey    int
}

// annotSkipTagging reports whether an annotation is exempt from tagging:
// a popup (ISO 14289-1 §7.18.1), printer's marks and trap networks, which
// are not content, and hidden annotations.
func annotSkipTagging(sub Name, flags int) bool {
	switch sub {
	case "Popup", "PrinterMark", "TrapNet":
		return true
	}
	return flags&2 != 0
}

// annotRoleFor is the structure type an annotation of subtype sub belongs to.
func annotRoleFor(sub Name) string {
	switch sub {
	case "Link":
		return "Link"
	case "Widget":
		return "Form"
	}
	return "Annot"
}

// annotFallbackContents is the /Contents given to a tagged annotation that
// came without one.
func annotFallbackContents(d Dict) string {
	sub, _ := d["Subtype"].(Name)
	if sub == "Link" {
		if a, ok := d["A"].(Dict); ok {
			if u, ok := a["URI"].(String); ok && len(u) > 0 {
				return decodeTextString(u)
			}
		}
		return "Link"
	}
	if sub == "" {
		return "Annotation"
	}
	return string(sub) + " annotation"
}

// dictFlags reads an annotation's /F flags from a dictionary the document
// holds in memory.
func dictFlags(d Dict) int {
	switch f := d["F"].(type) {
	case int64:
		return int(f)
	case int:
		return f
	case float64:
		return int(f)
	}
	return 0
}

// dictRect reads an annotation's /Rect from a dictionary the document holds
// in memory.
func dictRect(d Dict) [4]float64 {
	var out [4]float64
	arr, ok := d["Rect"].(Array)
	if !ok || len(arr) != 4 {
		return out
	}
	for i, v := range arr {
		f, _ := toFloat(v)
		out[i] = f
	}
	if out[0] > out[2] {
		out[0], out[2] = out[2], out[0]
	}
	if out[1] > out[3] {
		out[1], out[3] = out[3], out[1]
	}
	return out
}

// planAnnotTags assigns a /StructParent key and a structure element to every
// annotation the document writes, and decides where each element sits in
// the tree. Keys start after the page /StructParents numbers, which are the
// page indexes.
func (d *Document) planAnnotTags(annotNums [][]int, rawNums []int,
	nodes []*flatStructNode, structDocNum int, topNums []int,
	alloc func() int) *annotTagPlan {

	plan := &annotTagPlan{
		links:      map[[2]int]*annotTag{},
		raw:        map[int]*annotTag{},
		direct:     map[[2]int]*annotTag{},
		leafKids:   map[int][]leafKid{},
		dropActual: map[int]bool{},
		pageTabs:   make([]bool, len(d.pages)),
		nextKey:    len(d.pages),
	}
	newTag := func(page, annot int, sub Name, rect [4]float64) *annotTag {
		t := &annotTag{
			page: page, annot: annot, role: annotRoleFor(sub),
			key: plan.nextKey, elem: alloc(), mcid: -1, rect: rect,
		}
		plan.nextKey++
		plan.tags = append(plan.tags, t)
		plan.pageTabs[page] = true
		return t
	}

	// 1. One tag per annotation, in /Annots order.
	for i, p := range d.pages {
		for j, l := range p.links {
			t := newTag(i, annotNums[i][j], "Link", p.pdfRect(l.x, l.y, l.w, l.h))
			t.alt = strings.TrimSpace(l.contents)
			if t.alt == "" {
				t.alt = l.url
			}
			plan.links[[2]int{i, j}] = t
		}
		for k, a := range p.rawAnnots {
			switch v := a.(type) {
			case rawRef:
				idx := int(v)
				if idx >= len(d.raw) || idx >= len(rawNums) || plan.raw[idx] != nil {
					continue
				}
				ad, ok := d.raw[idx].(Dict)
				if !ok {
					continue
				}
				sub, _ := ad["Subtype"].(Name)
				if annotSkipTagging(sub, dictFlags(ad)) {
					continue
				}
				plan.raw[idx] = newTag(i, rawNums[idx], sub, dictRect(ad))
			case Dict:
				sub, _ := v["Subtype"].(Name)
				if annotSkipTagging(sub, dictFlags(v)) {
					continue
				}
				plan.direct[[2]int{i, k}] = newTag(i, alloc(), sub, dictRect(v))
			}
		}
		for _, f := range d.acroFields {
			for _, w := range f.widgets {
				if w.page == p {
					t := newTag(i, w.num, "Widget", w.rect)
					w.structParent = t.key
				}
			}
		}
		for _, a := range p.annots {
			sub, _ := a.dict["Subtype"].(Name)
			if annotSkipTagging(sub, dictFlags(a.dict)) {
				continue
			}
			t := newTag(i, a.num, sub, dictRect(a.dict))
			a.structParent = t.key
		}
	}
	if len(plan.tags) == 0 {
		plan.top = nil
		for _, n := range topNums {
			plan.top = append(plan.top, topStructNum{num: n})
		}
		return plan
	}

	// 2. Links the converter tied to marked content of their own sit inside
	// the leaf that holds their text, in reading order.
	type leafRef struct {
		node *flatStructNode
		rect [4]float64
	}
	leavesByPage := make([][]leafRef, len(d.pages))
	for _, n := range nodes {
		if n.pageIdx < 0 {
			continue
		}
		p := d.pages[n.pageIdx]
		kids := []leafKid{{mcid: n.el.mcid}}
		if spec, ok := p.tagKids[n.el.mcid]; ok {
			kids = kids[:0]
			for _, k := range spec {
				if k.link < 0 {
					kids = append(kids, leafKid{mcid: k.mcid})
					continue
				}
				t := plan.links[[2]int{n.pageIdx, k.link}]
				if t == nil || t.placed {
					continue
				}
				t.mcid, t.parent, t.placed = k.mcid, n.num, true
				kids = append(kids, leafKid{tag: t})
				if k.mcid >= 0 {
					plan.dropActual[n.num] = true
				}
			}
		}
		plan.leafKids[n.num] = kids
		if r, ok := p.tagRects[n.el.mcid]; ok {
			leavesByPage[n.pageIdx] = append(leavesByPage[n.pageIdx], leafRef{node: n, rect: r})
		}
	}

	// 3. Every other annotation goes into the leaf whose text it covers
	// most, after that text.
	for _, t := range plan.tags {
		if t.placed {
			continue
		}
		h := d.pages[t.page].h
		r := [4]float64{t.rect[0], h - t.rect[3], t.rect[2], h - t.rect[1]}
		var best *flatStructNode
		bestArea := 0.0
		for _, lr := range leavesByPage[t.page] {
			w := minF(r[2], lr.rect[2]) - maxF(r[0], lr.rect[0])
			ht := minF(r[3], lr.rect[3]) - maxF(r[1], lr.rect[1])
			if w <= 0 || ht <= 0 {
				continue
			}
			if a := w * ht; a > bestArea {
				best, bestArea = lr.node, a
			}
		}
		if best != nil {
			t.parent, t.placed = best.num, true
			plan.leafKids[best.num] = append(plan.leafKids[best.num], leafKid{tag: t})
		}
	}

	// 4. The rest become Document-level elements after the content of their
	// page.
	pageOfTop := map[int]int{}
	cur := -1
	for _, n := range nodes {
		if n.parentNum == structDocNum {
			cur = n.num
			pageOfTop[cur] = -1
		}
		if n.pageIdx >= 0 && cur >= 0 && pageOfTop[cur] < 0 {
			pageOfTop[cur] = n.pageIdx
		}
	}
	for _, n := range topNums {
		plan.top = append(plan.top, topStructNum{num: n, page: pageOfTop[n]})
	}
	for _, t := range plan.tags {
		if t.placed {
			continue
		}
		t.parent, t.placed = structDocNum, true
		at := 0
		for idx, e := range plan.top {
			if e.page <= t.page {
				at = idx + 1
			}
		}
		plan.top = append(plan.top, topStructNum{})
		copy(plan.top[at+1:], plan.top[at:])
		plan.top[at] = topStructNum{num: t.elem, page: t.page}
	}
	return plan
}

// tabsS reports whether page i carries tagged annotations and so needs
// /Tabs /S (ISO 14289-1 §7.18.3).
func (plan *annotTagPlan) tabsS(i int) bool {
	return plan != nil && i < len(plan.pageTabs) && plan.pageTabs[i]
}

// taggedDict returns the dictionary to write for an imported annotation
// that is tagged: a copy of d with /StructParent and, when missing,
// /Contents.
func (plan *annotTagPlan) taggedDict(t *annotTag, d Dict) Dict {
	out := make(Dict, len(d)+2)
	for k, v := range d {
		out[k] = v
	}
	out["StructParent"] = int64(t.key)
	if s, ok := d["Contents"].(String); !ok || strings.TrimSpace(decodeTextString(s)) == "" {
		out["Contents"] = String(textStringBytes(annotFallbackContents(d)))
	}
	return out
}

// writeElem writes the structure element of one annotation: its marked
// content, if any, and the object reference to the annotation itself.
func (t *annotTag) writeElem(ow *offsetWriter, pageNum int) {
	ow.printf("<< /Type /StructElem /S /%s /P %d 0 R /Pg %d 0 R", t.role, t.parent, pageNum)
	// A link whose text could not be given marked content of its own
	// (it is drawn shaped, or split across runs) still needs a text
	// alternative for PDF/UA (ISO 14289-1 §7.18.5): its description.
	if t.mcid < 0 && t.alt != "" {
		ow.str(" /Alt ")
		ow.pdfString(t.alt)
	}
	ow.str(" /K [")
	if t.mcid >= 0 {
		ow.printf("%d ", t.mcid)
	}
	ow.printf("<< /Type /OBJR /Obj %d 0 R /Pg %d 0 R >>] >>\n", t.annot, pageNum)
}

// linkContents is a link annotation's alternate description.
func linkContents(l link, pageIndex map[*Page]int) string {
	if s := strings.TrimSpace(l.contents); s != "" {
		return s
	}
	if l.url != "" {
		return l.url
	}
	if idx, ok := pageIndex[l.target]; ok {
		return fmt.Sprintf("Go to page %d", idx+1)
	}
	return "Link"
}

// rawTag, directTag and linkTag look up the tag of an annotation; they are
// nil-safe so that an untagged document needs no checks at the call site.
func (plan *annotTagPlan) rawTag(idx int) *annotTag {
	if plan == nil {
		return nil
	}
	return plan.raw[idx]
}

func (plan *annotTagPlan) directTag(page, k int) *annotTag {
	if plan == nil {
		return nil
	}
	return plan.direct[[2]int{page, k}]
}

func (plan *annotTagPlan) linkTag(page, j int) *annotTag {
	if plan == nil {
		return nil
	}
	return plan.links[[2]int{page, j}]
}
