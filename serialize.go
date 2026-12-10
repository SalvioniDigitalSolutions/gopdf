package gopdf

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"sort"
	"strings"
	"unicode/utf16"
)

// fontRefs holds the object numbers backing one registered font. Standard
// fonts use a single object; embedded TrueType fonts use five.
type fontRefs struct {
	font       int // Type1 dict, or Type0 dict for embedded fonts
	cid        int
	descriptor int
	fontFile   int
	toUnicode  int
}

// flatOutline is an outline tree node with its object-number wiring.
type flatOutline struct {
	o           *Outline
	num         int
	parent      int
	prev, next  int
	first, last int
	count       int
}

// flatStructNode is a logical structure tree node with its pre-allocated
// indirect object wiring for Tagged PDF serialization.
type flatStructNode struct {
	el        docStructElem
	num       int
	parentNum int
	childNums []int
	pageIdx   int // >= 0 for leaf nodes bound to a page MCID; -1 for containers
}

// hasValidStructElem reports whether el contains at least one valid leaf bound
// to a page in pageIndex, so serialization never allocates dangling objects.
func hasValidStructElem(el docStructElem, pageIndex map[*Page]int) bool {
	if len(el.children) == 0 {
		_, ok := pageIndex[el.page]
		return ok && el.mcid >= 0
	}
	for _, ch := range el.children {
		if hasValidStructElem(ch, pageIndex) {
			return true
		}
	}
	return false
}

// WriteTo serializes the document as a complete PDF file.
func (d *Document) WriteTo(w io.Writer) (int64, error) {
	if len(d.pages) == 0 {
		return 0, errors.New("gopdf: document has no pages")
	}
	// A document that asked for the archival profile is checked before
	// anything is written, so it cannot end up claiming a conformance it
	// does not meet.
	if err := d.pdfaCheck(); err != nil {
		return 0, err
	}
	// Materialize pending text edits before anything is serialized.
	for _, e := range d.editables {
		if err := e.flush(); err != nil {
			return 0, err
		}
	}

	// Snapshot d.raw before transient serialization objects (attachments,
	// page labels, layers, XMP, PDF/A output intents) are appended, so
	// repeated WriteTo/Save calls remain idempotent.
	origRawLen := len(d.raw)
	defer func() {
		d.raw = d.raw[:origRawLen]
	}()

	isPDFA4 := d.pdfa == PDFA4 || d.pdfa == PDFA4f || d.pdfa == PDFA4e
	isPDFA123 := d.pdfa != "" && !isPDFA4

	// Assign every object number up front so objects can reference each
	// other while being written in a single pass.
	const catalogNum, pagesNum = 1, 2
	next := 3
	alloc := func() int {
		n := next
		next++
		return n
	}
	infoNum := 0
	if !isPDFA4 || !d.CreationDate.IsZero() {
		infoNum = alloc()
	}

	docID := d.documentID()
	var crypt *stdCrypt
	encryptNum := 0
	if d.encryptSetup != nil {
		var err error
		if crypt, err = d.encryptSetup.build(docID); err != nil {
			return 0, err
		}
		encryptNum = alloc()
	}

	rs := d.allocResources(alloc)
	fontNums := rs.fontNums

	// Attachments become objects before the numbers are handed out,
	// since they go into the same pool as everything else copied in.
	attachTree, afRefs := d.buildAttachmentsWithAF()
	labelTree := d.buildPageLabels()
	layerProps := d.buildLayers()
	xmpRef := d.buildDocumentXMP()
	intentRef := d.buildPDFAExtras()

	rawNums := make([]int, len(d.raw))
	for i := range d.raw {
		rawNums[i] = alloc()
	}
	rawNum := func(rr rawRef) int {
		if int(rr) < len(rawNums) {
			return rawNums[rr]
		}
		return 0
	}

	var outlineRootNum int
	var flatOutlines []*flatOutline
	if len(d.outlines) > 0 {
		outlineRootNum = alloc()
		var walk func(items []*Outline, parentNum int) (first, last, total int)
		walk = func(items []*Outline, parentNum int) (int, int, int) {
			nums := make([]int, len(items))
			entries := make([]*flatOutline, len(items))
			for i := range items {
				nums[i] = alloc()
			}
			for i, o := range items {
				e := &flatOutline{o: o, num: nums[i], parent: parentNum}
				if i > 0 {
					e.prev = nums[i-1]
				}
				if i < len(items)-1 {
					e.next = nums[i+1]
				}
				entries[i] = e
				flatOutlines = append(flatOutlines, e)
			}
			total := len(items)
			for i, o := range items {
				f, l, t := walk(o.children, nums[i])
				entries[i].first, entries[i].last, entries[i].count = f, l, t
				total += t
			}
			if len(nums) == 0 {
				return 0, 0, 0
			}
			return nums[0], nums[len(nums)-1], total
		}
		first, last, total := walk(d.outlines, outlineRootNum)
		// Stash the root's wiring in a sentinel entry written specially.
		flatOutlines = append([]*flatOutline{{num: outlineRootNum, first: first, last: last, count: total}}, flatOutlines...)
	}

	// Authored form fields: one object per field, plus a separate object
	// for each widget of a multi-widget field, plus its appearances.
	for _, f := range d.acroFields {
		f.num = alloc()
		for _, w := range f.widgets {
			if len(f.widgets) == 1 {
				w.num = f.num // the field is its own widget
			} else {
				w.num = alloc()
			}
			for _, state := range w.order {
				w.apNums[state] = alloc()
			}
		}
	}

	pageNums := make([]int, len(d.pages))
	contentNums := make([]int, len(d.pages))
	annotNums := make([][]int, len(d.pages))
	pageIndex := make(map[*Page]int, len(d.pages))
	for i, p := range d.pages {
		pageNums[i] = alloc()
		contentNums[i] = alloc()
		annotNums[i] = make([]int, len(p.links))
		for j := range p.links {
			annotNums[i][j] = alloc()
		}
		for _, a := range p.annots {
			a.num = alloc()
			if a.ap != nil {
				a.apNum = alloc()
			}
		}
		pageIndex[p] = i
	}
	var structRootNum, structDocNum, structParentTreeNum int
	var structTopNums []int
	var flatStructNodes []*flatStructNode
	pageHasStructLeaf := make([]bool, len(d.pages))
	if len(d.structElems) > 0 {
		anyValid := false
		for _, el := range d.structElems {
			if hasValidStructElem(el, pageIndex) {
				anyValid = true
				break
			}
		}
		if anyValid {
			structRootNum = alloc()
			structDocNum = alloc()
			structParentTreeNum = alloc()
			var walkStruct func(elems []docStructElem, parentNum int) []int
			walkStruct = func(elems []docStructElem, parentNum int) []int {
				var nums []int
				for _, el := range elems {
					if !hasValidStructElem(el, pageIndex) {
						continue
					}
					num := alloc()
					node := &flatStructNode{
						el:        el,
						num:       num,
						parentNum: parentNum,
						pageIdx:   -1,
					}
					flatStructNodes = append(flatStructNodes, node)
					if len(el.children) > 0 {
						node.childNums = walkStruct(el.children, num)
					} else {
						pIdx := pageIndex[el.page]
						node.pageIdx = pIdx
						pageHasStructLeaf[pIdx] = true
					}
					nums = append(nums, num)
				}
				return nums
			}
			structTopNums = walkStruct(d.structElems, structDocNum)
		}
	}
	// Annotations of a tagged document belong to its structure tree
	// (ISO 32000-1 §14.7.4.4, ISO 14289-1 §7.18).
	for _, p := range d.pages {
		for _, a := range p.annots {
			a.structParent = 0
		}
	}
	for _, f := range d.acroFields {
		for _, w := range f.widgets {
			w.structParent = 0
		}
	}
	var annotPlan *annotTagPlan
	if structRootNum != 0 {
		annotPlan = d.planAnnotTags(annotNums, rawNums, flatStructNodes,
			structDocNum, structTopNums, alloc)
	}
	// Packing objects requires two extra objects of its own, and is not
	// combined with encryption: strings inside an object stream are
	// covered by the stream's encryption, not their own.
	useObjStm := d.CompressObjects && crypt == nil && d.pdfa != PDFA1b
	objStmNum, xrefStmNum := 0, 0
	if useObjStm {
		objStmNum = alloc()
		xrefStmNum = alloc()
	}
	totalObjs := next - 1

	ow := &offsetWriter{w: w, crypt: crypt}
	version := "1.4"
	if useObjStm {
		version = "1.5" // object and cross-reference streams
	}
	if d.pdfa == PDFA3b || d.pdfa == PDFA3u || d.pdfa == PDFA3a {
		version = "1.7" // PDF/A-3 (ISO 19005-3) is based on PDF 1.7
	}
	if d.pdfa == PDFA4 || d.pdfa == PDFA4f || d.pdfa == PDFA4e || d.pdfua2 {
		version = "2.0" // PDF/A-4 (ISO 19005-4) and PDF/UA-2 (ISO 14289-2) require PDF 2.0
	}
	if crypt != nil && crypt.r >= 6 {
		version = "2.0" // AES-256 requires PDF 2.0
	}
	// The second comment line carries high bytes so transfer tools treat
	// the file as binary.
	ow.printf("%%PDF-%s\n%%\xe2\xe3\xcf\xd3\n", version)

	offsets := make([]int64, totalObjs+1)
	packed := make(map[int]int) // object number -> index within the object stream
	var packedBodies [][]byte
	var packedNums []int
	var capture bytes.Buffer

	beginObj := func(num int) {
		ow.obj = num
		if useObjStm {
			capture.Reset()
			ow.beginCapture(&capture)
			return
		}
		offsets[num] = ow.n
		ow.printf("%d 0 obj\n", num)
	}
	endObj := func() {
		if !useObjStm {
			ow.str("endobj\n")
			return
		}
		ow.endCapture()
		if ow.wroteStream {
			// Streams stay in the file body; only their offset is recorded.
			offsets[ow.obj] = ow.n
			ow.printf("%d 0 obj\n", ow.obj)
			ow.Write(capture.Bytes())
			ow.str("endobj\n")
			if capture.Cap() > 1<<20 {
				capture = bytes.Buffer{}
			}
			return
		}
		body := append([]byte(nil), capture.Bytes()...)
		packed[ow.obj] = len(packedNums)
		packedNums = append(packedNums, ow.obj)
		packedBodies = append(packedBodies, bytes.TrimRight(body, " \r\n"))
	}
	d.fontNums = make([]int, len(fontNums))
	for i, fr := range fontNums {
		d.fontNums[i] = fr.font
	}
	ctx := &writeCtx{
		num: rawNum,
		fontNum: func(fr docFontRef) int {
			if int(fr) < len(fontNums) {
				return fontNums[fr].font
			}
			return 0
		},
	}
	if crypt != nil {
		ctx.encrypt = func(b []byte) []byte {
			return ow.encryptBytes(b, ow.strMethod())
		}

		// The /Encrypt dictionary is never itself encrypted.
		beginObj(encryptNum)
		saved := ow.crypt
		ow.crypt = nil
		writeValue(ow, crypt.encDict, &writeCtx{})
		ow.crypt = saved
		ow.str("\n")
		endObj()
	}

	beginObj(catalogNum)
	ow.printf("<< /Type /Catalog /Pages %d 0 R", pagesNum)
	if outlineRootNum != 0 {
		ow.printf(" /Outlines %d 0 R /PageMode /UseOutlines", outlineRootNum)
	}
	if d.acroForm != nil || len(d.acroFields) > 0 {
		ow.str(" /AcroForm ")
		d.writeAcroForm(ow, ctx, fontNums)
	}
	if attachTree != nil {
		ow.str(" /Names << /EmbeddedFiles ")
		writeValue(ow, attachTree, ctx)
		ow.str(" >>")
	}
	if len(afRefs) > 0 {
		ow.str(" /AF ")
		writeValue(ow, afRefs, ctx)
	}
	if labelTree != nil {
		ow.str(" /PageLabels ")
		writeValue(ow, labelTree, ctx)
	}
	if layerProps != nil {
		ow.str(" /OCProperties ")
		writeValue(ow, layerProps, ctx)
	}
	if xmpRef != nil {
		ow.str(" /Metadata ")
		writeValue(ow, xmpRef, ctx)
	}
	if intentRef != nil {
		ow.str(" /OutputIntents [")
		writeValue(ow, intentRef, ctx)
		ow.str("]")
	}
	if d.docLang != "" {
		ow.str(" /Lang ")
		ow.pdfString(d.docLang)
	}
	if d.pdfua || d.pdfua2 {
		ow.str(" /ViewerPreferences << /DisplayDocTitle true >>")
	}
	if structRootNum != 0 {
		ow.printf(" /MarkInfo << /Marked true >> /StructTreeRoot %d 0 R", structRootNum)
	}
	ow.str(" >>\n")
	endObj()

	beginObj(pagesNum)
	ow.str("<< /Type /Pages /Kids [")
	for i, num := range pageNums {
		if i > 0 {
			ow.str(" ")
		}
		ow.printf("%d 0 R", num)
	}
	ow.printf("] /Count %d >>\n", len(d.pages))
	endObj()

	if infoNum != 0 {
		beginObj(infoNum)
		ow.str("<<")
		if isPDFA4 {
			// ISO 19005-4 §6.1.3: a PDF/A-4 /Info dictionary may contain only /ModDate.
			ow.str(" /ModDate ")
			ow.pdfString(strings.Trim(pdfDate(d.CreationDate), "()"))
		} else {
			writeInfoEntry(ow, "Title", d.info.Title)
			writeInfoEntry(ow, "Author", d.info.Author)
			writeInfoEntry(ow, "Subject", d.info.Subject)
			writeInfoEntry(ow, "Keywords", d.info.Keywords)
			writeInfoEntry(ow, "Creator", d.info.Creator)
			producer := d.info.Producer
			if isPDFA123 && producer == "" {
				producer = "gopdf"
			}
			writeInfoEntry(ow, "Producer", producer)
			if !d.CreationDate.IsZero() {
				dateStr := strings.Trim(pdfDate(d.CreationDate), "()")
				ow.str(" /CreationDate ")
				ow.pdfString(dateStr)
				if isPDFA123 {
					ow.str(" /ModDate ")
					ow.pdfString(dateStr)
				}
			}
		}
		ow.str(" >>\n")
		endObj()
	}

	if err := rs.write(ow, ctx, beginObj, endObj); err != nil {
		return ow.n, err
	}

	for i, v := range d.raw {
		beginObj(rawNums[i])
		if t := annotPlan.rawTag(i); t != nil {
			if ad, ok := v.(Dict); ok {
				v = annotPlan.taggedDict(t, ad)
			}
		}
		if rs, ok := v.(*rawStream); ok {
			// Stream objects may never be placed inside an /ObjStm (ISO 32000-1 §7.5.7).
			ow.wroteStream = true
			// Copied streams keep their original encoding; only the
			// length is recomputed.
			ow.str("<<")
			for _, k := range sortedKeys(rs.dict) {
				ow.str(" ")
				writeName(ow, k)
				ow.str(" ")
				writeValue(ow, rs.dict[k], ctx)
			}
			// Imported streams keep their original encoding; only the
			// length is recomputed (and encryption re-applied).
			data := ow.encryptBytes(rs.data, ow.stmMethod())
			ow.printf(" /Length %d >>\nstream\n", len(data))
			ow.Write(data)
			ow.str("\nendstream\n")
		} else {
			writeValue(ow, v, ctx)
			ow.str("\n")
		}
		endObj()
	}

	for i, e := range flatOutlines {
		beginObj(e.num)
		if i == 0 { // sentinel: the outline tree root
			ow.printf("<< /Type /Outlines /First %d 0 R /Last %d 0 R /Count %d >>\n", e.first, e.last, e.count)
			endObj()
			continue
		}
		ow.str("<< /Title ")
		ow.pdfString(e.o.title)
		ow.printf(" /Parent %d 0 R", e.parent)
		if e.prev != 0 {
			ow.printf(" /Prev %d 0 R", e.prev)
		}
		if e.next != 0 {
			ow.printf(" /Next %d 0 R", e.next)
		}
		if e.first != 0 {
			ow.printf(" /First %d 0 R /Last %d 0 R /Count %d", e.first, e.last, e.count)
		}
		if idx, ok := pageIndex[e.o.page]; ok {
			ow.printf(" /Dest [%d 0 R /XYZ null %s null]", pageNums[idx], fl(e.o.page.h-e.o.y))
		}
		ow.str(" >>\n")
		endObj()
	}

	// ownEntries lists this library's resources for one category, using
	// the page's name prefix.
	ownEntries := rs.entries

	// Pages created by this library share one resource dictionary listing
	// every font, image and graphics state in the document.
	var res strings.Builder
	res.WriteString("/ProcSet [/PDF /Text /ImageB /ImageC]")
	if len(d.fonts) > 0 {
		res.WriteString(" /Font <<" + ownEntries("", "Font") + " >>")
	}
	if len(d.images)+len(d.xobjects) > 0 {
		res.WriteString(" /XObject <<" + ownEntries("", "XObject") + " >>")
	}
	if len(d.alphas) > 0 {
		res.WriteString(" /ExtGState <<" + ownEntries("", "ExtGState") + " >>")
	}
	if len(d.shadings) > 0 {
		res.WriteString(" /Shading <<" + ownEntries("", "Shading") + " >>")
	}
	// A layer is named in the content stream and resolved through
	// /Properties, so a page that draws on one has to carry the entry.
	layerEntries := ""
	if props := d.layerProperties(); len(props) > 0 {
		var b strings.Builder
		for _, k := range sortedKeys(props) {
			fmt.Fprintf(&b, " /%s %d 0 R", k, ctx.ref(props[k].(rawRef)))
		}
		layerEntries = b.String()
		res.WriteString(" /Properties <<" + layerEntries + " >>")
	}

	// writePageResources emits the resource dictionary for one page. An
	// imported page keeps its own dictionary, with this library's entries
	// merged in under prefixed names.
	writePageResources := func(p *Page) {
		if p.ownResources == nil {
			ow.printf("<< %s >>", res.String())
			return
		}
		ow.str("<<")
		for _, k := range sortedKeys(p.ownResources) {
			own := ownEntries(p.resPrefix, string(k))
			sub, isDict := p.ownResources[k].(Dict)
			if own == "" || !isDict {
				ow.str(" ")
				writeName(ow, k)
				ow.str(" ")
				writeValue(ow, p.ownResources[k], ctx)
				continue
			}
			// Merge our entries into the source's category dictionary.
			ow.str(" ")
			writeName(ow, k)
			ow.str(" <<")
			for _, sk := range sortedKeys(sub) {
				ow.str(" ")
				writeName(ow, sk)
				ow.str(" ")
				writeValue(ow, sub[sk], ctx)
			}
			ow.printf("%s >>", own)
		}
		for _, cat := range []string{"Font", "XObject", "ExtGState", "Shading"} {
			if _, exists := p.ownResources[Name(cat)]; exists {
				continue
			}
			if own := ownEntries(p.resPrefix, cat); own != "" {
				ow.printf(" /%s <<%s >>", cat, own)
			}
		}
		if _, exists := p.ownResources["Properties"]; !exists && layerEntries != "" {
			ow.printf(" /Properties <<%s >>", layerEntries)
		}
		if _, exists := p.ownResources["ProcSet"]; !exists {
			ow.str(" /ProcSet [/PDF /Text /ImageB /ImageC]")
		}
		ow.str(" >>")
	}

	for i, p := range d.pages {
		beginObj(pageNums[i])
		box := [4]float64{0, 0, p.w, p.h}
		if p.mediaBox != nil {
			box = *p.mediaBox
		}
		ow.printf("<< /Type /Page /Parent %d 0 R /MediaBox [%s %s %s %s]",
			pagesNum, fl(box[0]), fl(box[1]), fl(box[2]), fl(box[3]))
		writeOptBox := func(key string, b *Box) {
			if b != nil {
				n := b.Normalized()
				ow.printf(" /%s [%s %s %s %s]", key, fl(n.LLX), fl(n.LLY), fl(n.URX), fl(n.URY))
			}
		}
		writeOptBox("CropBox", p.cropBox)
		writeOptBox("BleedBox", p.bleedBox)
		writeOptBox("TrimBox", p.trimBox)
		writeOptBox("ArtBox", p.artBox)
		if p.userUnit > 0 && p.userUnit != 1 {
			ow.printf(" /UserUnit %s", fl(p.userUnit))
		}
		ow.str(" /Resources ")
		writePageResources(p)
		ow.printf(" /Contents %d 0 R", contentNums[i])
		if p.rotate != 0 {
			ow.printf(" /Rotate %d", p.rotate)
		}
		if structRootNum != 0 && pageHasStructLeaf[i] {
			ow.printf(" /StructParents %d", i)
		}
		if d.pdfua || d.pdfua2 || annotPlan.tabsS(i) {
			ow.str(" /Tabs /S")
		}
		// Widgets of authored form fields belong to this page's /Annots.
		var fieldWidgets []int
		for _, f := range d.acroFields {
			for _, wd := range f.widgets {
				if wd.page == p {
					fieldWidgets = append(fieldWidgets, wd.num)
				}
			}
		}
		for _, a := range p.annots {
			fieldWidgets = append(fieldWidgets, a.num)
		}
		if len(p.links)+len(p.rawAnnots)+len(fieldWidgets) > 0 {
			ow.str(" /Annots [")
			sep := ""
			for _, num := range annotNums[i] {
				ow.printf("%s%d 0 R", sep, num)
				sep = " "
			}
			for k, a := range p.rawAnnots {
				ow.str(sep)
				sep = " "
				if t := annotPlan.directTag(i, k); t != nil {
					ow.printf("%d 0 R", t.annot)
					continue
				}
				writeValue(ow, a, ctx)
			}
			for _, num := range fieldWidgets {
				ow.printf("%s%d 0 R", sep, num)
				sep = " "
			}
			ow.str("]")
		}
		ow.str(" >>\n")
		endObj()

		beginObj(contentNums[i])
		if err := ow.writeStream("", p.content(), d.Compress); err != nil {
			return ow.n, err
		}
		endObj()

		for _, a := range p.annots {
			if err := writeAnnotation(ow, ctx, a, beginObj, endObj, d.Compress); err != nil {
				return ow.n, err
			}
		}

		// Annotation dictionaries stored in the page itself get objects of
		// their own once tagged, so that an /OBJR can point at them.
		for k, a := range p.rawAnnots {
			t := annotPlan.directTag(i, k)
			ad, ok := a.(Dict)
			if t == nil || !ok {
				continue
			}
			beginObj(t.annot)
			writeValue(ow, annotPlan.taggedDict(t, ad), ctx)
			ow.str("\n")
			endObj()
		}

		for j, l := range p.links {
			beginObj(annotNums[i][j])
			ow.printf("<< /Type /Annot /Subtype /Link /Rect [%s %s %s %s] /Border [0 0 0]",
				fl(l.x), fl(p.h-l.y-l.h), fl(l.x+l.w), fl(p.h-l.y))
			if d.pdfa != "" {
				// ISO 19005 (PDF/A-1 6.5.3, PDF/A-2/3/4 6.3.2): every annotation
				// needs /F with the Print flag set.
				ow.str(" /F 4")
			}
			if l.url != "" {
				ow.str(" /A << /S /URI /URI ")
				ow.pdfString(l.url)
				ow.str(" >>")
			} else if idx, ok := pageIndex[l.target]; ok {
				ow.printf(" /Dest [%d 0 R /XYZ null %s null]", pageNums[idx], fl(l.target.h-l.targetY))
			}
			if t := annotPlan.linkTag(i, j); t != nil {
				// ISO 14289-1 §7.18.5: a link needs an alternate description.
				ow.printf(" /StructParent %d /Contents ", t.key)
				ow.pdfString(linkContents(l, pageIndex))
			} else if l.contents != "" {
				ow.str(" /Contents ")
				ow.pdfString(l.contents)
			}
			ow.str(" >>\n")
			endObj()
		}
	}

	for _, f := range d.acroFields {
		if err := d.writeAcroField(ow, ctx, f, beginObj, endObj); err != nil {
			return ow.n, err
		}
	}

	if structRootNum != 0 {
		beginObj(structRootNum)
		ow.printf("<< /Type /StructTreeRoot /K [%d 0 R] /ParentTree %d 0 R /ParentTreeNextKey %d >>\n",
			structDocNum, structParentTreeNum, annotPlan.nextKey)
		endObj()

		beginObj(structDocNum)
		ow.printf("<< /Type /StructElem /S /Document /P %d 0 R /K [", structRootNum)
		for i, e := range annotPlan.top {
			if i > 0 {
				ow.str(" ")
			}
			ow.printf("%d 0 R", e.num)
		}
		ow.str("] >>\n")
		endObj()

		// Build per-page parent arrays mapping leaf MCID -> StructElem ref.
		byPage := make([][]int, len(d.pages))
		for _, node := range flatStructNodes {
			beginObj(node.num)
			role := node.el.role
			if role == "" {
				if len(node.childNums) > 0 {
					role = "Sect"
				} else {
					role = "P"
				}
			}
			ow.str("<< /Type /StructElem /S ")
			writeName(ow, Name(role))
			ow.printf(" /P %d 0 R", node.parentNum)
			if len(node.childNums) > 0 {
				ow.str(" /K [")
				for i, childNum := range node.childNums {
					if i > 0 {
						ow.str(" ")
					}
					ow.printf("%d 0 R", childNum)
				}
				ow.str("]")
			} else {
				pIdx := node.pageIdx
				setParent := func(mcid, num int) {
					for len(byPage[pIdx]) <= mcid {
						byPage[pIdx] = append(byPage[pIdx], 0)
					}
					byPage[pIdx][mcid] = num
				}
				kids := annotPlan.leafKids[node.num]
				if len(kids) == 1 && kids[0].tag == nil && kids[0].mcid == node.el.mcid {
					kids = nil // the common case: one marked-content sequence
				}
				if kids == nil {
					setParent(node.el.mcid, node.num)
					ow.printf(" /Pg %d 0 R /K %d", pageNums[pIdx], node.el.mcid)
				} else {
					ow.printf(" /Pg %d 0 R /K [", pageNums[pIdx])
					for k, kid := range kids {
						if k > 0 {
							ow.str(" ")
						}
						if kid.tag == nil {
							setParent(kid.mcid, node.num)
							ow.printf("%d", kid.mcid)
							continue
						}
						if kid.tag.mcid >= 0 {
							setParent(kid.tag.mcid, kid.tag.elem)
						}
						ow.printf("%d 0 R", kid.tag.elem)
					}
					ow.str("]")
				}
			}
			hasTableSpan := node.el.colSpan > 1 || node.el.rowSpan > 1
			hasBBox := node.el.hasBBox
			if hasTableSpan && hasBBox {
				ow.str(" /A [<< /O /Table")
				if node.el.colSpan > 1 {
					ow.printf(" /ColSpan %d", node.el.colSpan)
				}
				if node.el.rowSpan > 1 {
					ow.printf(" /RowSpan %d", node.el.rowSpan)
				}
				ow.printf(" >> << /O /Layout /BBox [%s %s %s %s] >>]",
					fl(node.el.bbox[0]), fl(node.el.bbox[1]), fl(node.el.bbox[2]), fl(node.el.bbox[3]))
			} else if hasTableSpan {
				ow.str(" /A << /O /Table")
				if node.el.colSpan > 1 {
					ow.printf(" /ColSpan %d", node.el.colSpan)
				}
				if node.el.rowSpan > 1 {
					ow.printf(" /RowSpan %d", node.el.rowSpan)
				}
				ow.str(" >>")
			} else if hasBBox {
				ow.printf(" /A << /O /Layout /BBox [%s %s %s %s] >>",
					fl(node.el.bbox[0]), fl(node.el.bbox[1]), fl(node.el.bbox[2]), fl(node.el.bbox[3]))
			}
			if node.el.lang != "" {
				ow.str(" /Lang ")
				ow.pdfString(node.el.lang)
			}
			if node.el.altText != "" {
				ow.str(" /Alt ")
				ow.pdfString(node.el.altText)
			}
			if node.el.actualText != "" && !annotPlan.dropActual[node.num] {
				ow.str(" /ActualText ")
				ow.pdfString(node.el.actualText)
			}
			ow.str(" >>\n")
			endObj()
		}

		for _, t := range annotPlan.tags {
			beginObj(t.elem)
			t.writeElem(ow, pageNums[t.page])
			endObj()
		}

		beginObj(structParentTreeNum)
		ow.str("<< /Nums [")
		firstEntry := true
		for pIdx, refs := range byPage {
			if len(refs) == 0 {
				continue
			}
			if !firstEntry {
				ow.str(" ")
			}
			firstEntry = false
			ow.printf("%d [", pIdx)
			for k, refNum := range refs {
				if k > 0 {
					ow.str(" ")
				}
				if refNum > 0 {
					ow.printf("%d 0 R", refNum)
				} else {
					ow.str("null")
				}
			}
			ow.str("]")
		}
		// Annotation keys follow the page keys, so /Nums stays sorted.
		for _, t := range annotPlan.tags {
			if !firstEntry {
				ow.str(" ")
			}
			firstEntry = false
			ow.printf("%d %d 0 R", t.key, t.elem)
		}
		ow.str("] >>\n")
		endObj()
	}

	if useObjStm {
		if err := d.writePackedTail(ow, offsets, packed, packedNums, packedBodies,
			objStmNum, xrefStmNum, totalObjs, catalogNum, infoNum, docID); err != nil {
			return ow.n, err
		}
		return ow.n, ow.err
	}

	xrefOffset := ow.n
	ow.printf("xref\n0 %d\n", totalObjs+1)
	ow.str("0000000000 65535 f \n")
	for num := 1; num <= totalObjs; num++ {
		ow.printf("%010d 00000 n \n", offsets[num])
	}
	ow.printf("trailer\n<< /Size %d /Root %d 0 R",
		totalObjs+1, catalogNum)
	if infoNum != 0 {
		ow.printf(" /Info %d 0 R", infoNum)
	}
	// The file identifier is not encrypted, even in a protected document.
	ow.printf(" /ID [<%X> <%X>]", docID, docID)
	if crypt != nil {
		ow.printf(" /Encrypt %d 0 R", encryptNum)
	}
	ow.printf(" >>\nstartxref\n%d\n%%%%EOF\n", xrefOffset)

	return ow.n, ow.err
}

// documentID derives the file identifier from the document's content, so
// that saving the same document twice yields the same identifier.
func (d *Document) documentID() []byte {
	h := sha256.New()
	fmt.Fprintf(h, "gopdf|%s|%s|%s|%s|%s|%s|%d|%d|%d",
		d.info.Title, d.info.Author, d.info.Subject, d.info.Keywords,
		d.info.Creator, d.info.Producer,
		d.CreationDate.Unix(), len(d.pages), len(d.raw))
	for _, p := range d.pages {
		content := p.content()
		fmt.Fprintf(h, "|%s %s %d", fl(p.w), fl(p.h), len(content))
		h.Write(content)
	}
	return h.Sum(nil)[:16]
}

func writeInfoEntry(ow *offsetWriter, key, value string) {
	if value != "" {
		ow.printf(" /%s ", key)
		ow.pdfString(value)
	}
}

// writeEmbeddedFont emits the five objects backing an embedded TrueType
// font: a Type0 dictionary, its CIDFontType2 descendant, the font
// descriptor, the subset font program, and a ToUnicode CMap.
func (d *Document) writeEmbeddedFont(ow *offsetWriter, f *Font, refs fontRefs, usage map[uint16]rune, beginObj func(int), endObj func()) error {
	t := f.ttf
	gids := make([]uint16, 0, len(usage))
	used := make(map[uint16]bool, len(usage))
	for gid := range usage {
		gids = append(gids, gid)
		used[gid] = true
	}
	sort.Slice(gids, func(i, j int) bool { return gids[i] < gids[j] })

	subsetBytes, err := t.subset(used)
	if err != nil {
		return err
	}
	base := subsetTag(f.name, gids) + "+" + f.name

	encodingName := "Identity-H"
	if f.vertical {
		encodingName = "Identity-V"
	}
	beginObj(refs.font)
	ow.printf("<< /Type /Font /Subtype /Type0 /BaseFont /%s /Encoding /%s /DescendantFonts [%d 0 R] /ToUnicode %d 0 R >>\n",
		base, encodingName, refs.cid, refs.toUnicode)
	endObj()

	// CFF outlines are described as CIDFontType0; TrueType as type 2.
	cidSubtype := "CIDFontType2"
	if t.cff {
		cidSubtype = "CIDFontType0"
	}
	beginObj(refs.cid)
	ow.printf("<< /Type /Font /Subtype /%s /BaseFont /%s /CIDSystemInfo << /Registry ", cidSubtype, base)
	ow.pdfString("Adobe")
	ow.str(" /Ordering ")
	ow.pdfString("Identity")
	ow.printf(" /Supplement 0 >> /FontDescriptor %d 0 R /DW 1000", refs.descriptor)
	if f.vertical {
		ow.str(" /DW2 [880 -1000]")
	}
	if !t.cff {
		// CIDToGIDMap applies only to TrueType-outlined CID fonts.
		ow.str(" /CIDToGIDMap /Identity")
	}
	if len(gids) > 0 {
		// Group consecutive glyph IDs into single /W entries.
		ow.str(" /W [")
		for i := 0; i < len(gids); {
			j := i
			for j+1 < len(gids) && gids[j+1] == gids[j]+1 {
				j++
			}
			ow.printf("%d [", gids[i])
			for k := i; k <= j; k++ {
				if k > i {
					ow.str(" ")
				}
				ow.printf("%d", t.toEm(int(t.advances[gids[k]])))
			}
			ow.str("] ")
			i = j + 1
		}
		ow.str("]")
	}
	ow.str(" >>\n")
	endObj()

	flags := 4 // symbolic: the font carries its own character map
	if t.fixedPitch {
		flags |= 1
	}
	fontFileKey := "FontFile2"
	if t.cff {
		fontFileKey = "FontFile3"
	}
	beginObj(refs.descriptor)
	ow.printf("<< /Type /FontDescriptor /FontName /%s /Flags %d /FontBBox [%d %d %d %d] /ItalicAngle %s /Ascent %d /Descent %d /CapHeight %d /StemV 80 /%s %d 0 R >>\n",
		base, flags,
		t.toEm(t.bbox[0]), t.toEm(t.bbox[1]), t.toEm(t.bbox[2]), t.toEm(t.bbox[3]),
		fl(t.italicAngle), t.toEm(t.ascent), t.toEm(t.descent), t.toEm(t.capHeight),
		fontFileKey, refs.fontFile)
	endObj()

	beginObj(refs.fontFile)
	// A TrueType program declares its unencoded length; an OpenType one
	// declares its flavour instead.
	streamDict := fmt.Sprintf("/Length1 %d ", len(subsetBytes))
	if t.cff {
		streamDict = "/Subtype /OpenType "
	}
	if err := ow.writeStream(streamDict, subsetBytes, d.Compress); err != nil {
		return err
	}
	endObj()

	beginObj(refs.toUnicode)
	if err := ow.writeStream("", buildToUnicode(usage, gids), d.Compress); err != nil {
		return err
	}
	endObj()
	return nil
}

// subsetTag derives a deterministic six-letter subset prefix from the font
// name and glyph set.
func subsetTag(name string, gids []uint16) string {
	h := fnv.New64a()
	io.WriteString(h, name)
	for _, g := range gids {
		h.Write([]byte{byte(g >> 8), byte(g)})
	}
	sum := h.Sum64()
	tag := make([]byte, 6)
	for i := range tag {
		tag[i] = byte('A' + sum%26)
		sum /= 26
	}
	return string(tag)
}

// buildToUnicode builds a ToUnicode CMap so text in an embedded font can be
// extracted, searched and copied.
func buildToUnicode(usage map[uint16]rune, gids []uint16) []byte {
	var b strings.Builder
	b.WriteString(`/CIDInit /ProcSet findresource begin
12 dict begin
begincmap
/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def
/CMapName /Adobe-Identity-UCS def
/CMapType 2 def
1 begincodespacerange
<0000> <FFFF>
endcodespacerange
`)
	for start := 0; start < len(gids); start += 100 {
		end := start + 100
		if end > len(gids) {
			end = len(gids)
		}
		fmt.Fprintf(&b, "%d beginbfchar\n", end-start)
		for _, gid := range gids[start:end] {
			fmt.Fprintf(&b, "<%04X> <", gid)
			for _, u := range utf16.Encode([]rune{usage[gid]}) {
				fmt.Fprintf(&b, "%04X", u)
			}
			b.WriteString(">\n")
		}
		b.WriteString("endbfchar\n")
	}
	b.WriteString(`endcmap
CMapName currentdict /CMap defineresource pop
end
end
`)
	return []byte(b.String())
}

// writePackedTail emits the object stream holding the document's
// dictionaries, then the cross-reference stream that indexes everything.
func (d *Document) writePackedTail(ow *offsetWriter, offsets []int64,
	packed map[int]int, packedNums []int, packedBodies [][]byte,
	objStmNum, xrefStmNum, totalObjs, catalogNum, infoNum int, docID []byte) error {

	// The object stream is a header of number/offset pairs followed by
	// the objects themselves.
	var header, body bytes.Buffer
	for i, num := range packedNums {
		fmt.Fprintf(&header, "%d %d ", num, body.Len())
		body.Write(packedBodies[i])
		body.WriteByte('\n')
	}
	payload := append(header.Bytes(), body.Bytes()...)

	offsets[objStmNum] = ow.n
	ow.obj = objStmNum
	ow.printf("%d 0 obj\n", objStmNum)
	extra := fmt.Sprintf("/Type /ObjStm /N %d /First %d ", len(packedNums), header.Len())
	if err := ow.writeStream(extra, payload, d.Compress); err != nil {
		return err
	}
	ow.str("endobj\n")

	// The cross-reference stream indexes every object: those in the file
	// body by offset, those in the object stream by their index in it.
	xrefOffset := ow.n
	maxF2 := xrefOffset
	if int64(objStmNum) > maxF2 {
		maxF2 = int64(objStmNum)
	}
	for num := 1; num <= totalObjs; num++ {
		if offsets[num] > maxF2 {
			maxF2 = offsets[num]
		}
	}
	w2 := 4
	if maxF2 > 0xFFFFFFFF {
		w2 = 8
	}
	w3 := 2
	if len(packedNums) > 0xFFFF {
		w3 = 4
	}
	var table bytes.Buffer
	writeBE := func(v uint64, width int) {
		for shift := (width - 1) * 8; shift >= 0; shift -= 8 {
			table.WriteByte(byte(v >> uint(shift)))
		}
	}
	put := func(typ byte, f2, f3 int64) {
		table.WriteByte(typ)
		writeBE(uint64(f2), w2)
		writeBE(uint64(f3), w3)
	}
	put(0, 0, 0xFFFF) // the free head of the chain
	for num := 1; num <= totalObjs; num++ {
		idx, isPacked := packed[num]
		switch {
		case num == xrefStmNum:
			put(1, xrefOffset, 0)
		case isPacked:
			put(2, int64(objStmNum), int64(idx))
		default:
			put(1, offsets[num], 0)
		}
	}
	data := table.Bytes()
	filter := ""
	if compressed, err := flateCompress(data); err == nil {
		data = compressed
		filter = "/Filter /FlateDecode "
	}
	ow.obj = xrefStmNum
	ow.printf("%d 0 obj\n<< /Type /XRef /Size %d /W [1 %d %d] /Root %d 0 R",
		xrefStmNum, totalObjs+1, w2, w3, catalogNum)
	if infoNum != 0 {
		ow.printf(" /Info %d 0 R", infoNum)
	}
	ow.printf(" /ID [<%X> <%X>] %s/Length %d >>\nstream\n", docID, docID, filter, len(data))
	ow.Write(data)
	ow.str("\nendstream\nendobj\n")
	ow.printf("startxref\n%d\n%%%%EOF\n", xrefOffset)
	return ow.err
}
