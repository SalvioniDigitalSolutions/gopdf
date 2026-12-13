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
	font       int // Type1 dict, Type3 dict, or Type0 dict for embedded fonts
	cid        int
	descriptor int
	fontFile   int
	toUnicode  int
	cmapStream int   // optional embedded /Type /CMap encoding stream
	notdefProc int   // Type 3 /.notdef glyph stream object number
	charProcs  []int // Type 3 glyph stream object numbers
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

// useDocStructElems reports whether the structure tree written is the one
// the scan converter built (d.structElems) rather than one authored through
// EnableTagging. A document carries one tree, so the two are exclusive: an
// authored tree wins once it has an element, while a tagging call that
// tagged nothing (SetPDFUA enables tagging) leaves the converter's tree in
// place.
func (d *Document) useDocStructElems() bool {
	if len(d.structElems) == 0 {
		return false
	}
	return !(d.tagged && d.structRoot != nil && len(d.structRoot.children) > 0)
}

// WriteTo serializes the document as a complete PDF file.
func (d *Document) WriteTo(w io.Writer) (n int64, err error) {
	// WriteTo serializes the document as a complete PDF file.
	defer func() {
		if rec := recover(); rec != nil {
			wc, ok := rec.(writeCanceled)
			if !ok {
				panic(rec)
			}
			n, err = 0, wc.err
		}
	}()
	d.checkWriteCtx()
	if d.Linearize {
		return d.writeLinearized(w)
	}
	if len(d.pages) == 0 {
		return 0, errors.New("gopdf: document has no pages")
	}
	// A document that asked for the archival or prepress profile is checked before
	// anything is written, so it cannot end up claiming a conformance it
	// does not meet.
	if err := d.pdfaCheck(); err != nil {
		return 0, err
	}
	if err := d.pdfxCheck(); err != nil {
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
	// Pages created by this library share one resource dictionary listing
	// every font, image and graphics state in the document. Written into
	// each page it made the file grow with pages times images: a scan of
	// 3000 pages, one image each, wrote 9 million XObject entries, and past
	// a couple of thousand pages the file could no longer be read back. It
	// is written once and referenced.
	sharedResNum := 0
	if ownless := 0; true {
		for _, p := range d.pages {
			if p.ownResources == nil {
				ownless++
			}
		}
		if ownless >= 2 {
			sharedResNum = alloc()
		}
	}

	docID := d.documentID()
	var crypt *stdCrypt
	encryptNum := 0
	if d.encryptSetup != nil {
		setup := *d.encryptSetup
		if d.encryptMAC != MACNone {
			setup.macAlg = d.encryptMAC
		}
		var err error
		if crypt, err = setup.build(docID); err != nil {
			return 0, err
		}
		d.lastCrypt = crypt
		encryptNum = alloc()
	}
	// When ISO/TS 32004 MAC protection is enabled, buffer serialization so the
	// /AuthCode /ByteRange and /MAC token can be patched in place cleanly.
	var macBuf bytes.Buffer
	finalOut := w
	if crypt != nil && crypt.macAlg != MACNone {
		w = &macBuf
	}

	rs := d.allocResources(alloc)
	fontNums := rs.fontNums

	// Attachments become objects before the numbers are handed out,
	// since they go into the same pool as everything else copied in.
	attachTree, afRefs := d.buildAttachmentsWithAF()
	renditionsTree := d.buildRenditionsTree()
	altPresTree := d.buildAltPresentationsTree()
	webCaptureRef, webIDSTree, webURLSTree := d.buildWebCapture()
	catAFRefs := d.buildAFSpecs(d.associatedFiles)
	// Include catalog Associated Files in /Names /EmbeddedFiles reusing the
	// exact same indirect Filespec rawRefs shared with catalog /AF, sorted by
	// encoded PDF key bytes per ISO 32000-1 §7.9.6 & ISO 32000-2 §7.6.7.
	if len(catAFRefs) > 0 {
		type efEntry struct {
			key []byte
			ref any
		}
		var combined []efEntry
		seenKey := make(map[string]int)
		addEF := func(k []byte, ref any) {
			ks := string(k)
			if idx, dup := seenKey[ks]; dup {
				combined[idx].ref = ref
				return
			}
			seenKey[ks] = len(combined)
			combined = append(combined, efEntry{key: k, ref: ref})
		}
		if rr, ok := attachTree.(rawRef); ok && int(rr) < len(d.raw) {
			if td, ok := d.raw[rr].(Dict); ok {
				if flat, ok := td["Names"].(Array); ok {
					for i := 0; i+1 < len(flat); i += 2 {
						if ks, ok := flat[i].(String); ok {
							addEF([]byte(ks), flat[i+1])
						}
					}
				}
			}
		}
		for i, afRef := range catAFRefs {
			addEF(textStringBytes(d.associatedFiles[i].name), afRef)
		}
		sort.Slice(combined, func(i, j int) bool {
			return bytes.Compare(combined[i].key, combined[j].key) < 0
		})
		mergedFlat := make(Array, 0, len(combined)*2)
		for _, e := range combined {
			mergedFlat = append(mergedFlat, String(e.key), e.ref)
		}
		if rr, ok := attachTree.(rawRef); ok && int(rr) < len(d.raw) {
			d.raw[rr] = Dict{"Names": mergedFlat}
		} else {
			treeRef := rawRef(len(d.raw))
			d.raw = append(d.raw, Dict{"Names": mergedFlat})
			attachTree = treeRef
		}
	}
	d.buildStructAFSpecs()
	catIntentRefs := d.buildOutputIntentRefs(d.outputIntents)
	pageAFRefs := make([][]rawRef, len(d.pages))
	pageMCAFRefs := make([][]rawRef, len(d.pages))
	pageIntentRefs := make([][]rawRef, len(d.pages))
	for i, p := range d.pages {
		pageAFRefs[i] = d.buildAFSpecs(p.associatedFiles)
		pageMCAFRefs[i] = d.buildMarkedContentAFProps(p.mcAFProps)
		pageIntentRefs[i] = d.buildOutputIntentRefs(p.outputIntents)
	}
	for _, xo := range d.xobjects {
		xo.mcAFRefs = d.buildMarkedContentAFProps(xo.mcAFProps)
	}
	for _, pat := range d.patterns {
		pat.mcAFRefs = d.buildMarkedContentAFProps(pat.mcAFProps)
	}
	labelTree := d.buildPageLabels()
	layerProps := d.buildLayers()
	xmpRef := d.buildDocumentXMP()
	intentRef := d.buildPDFAExtras()
	pdfxIntentRef := d.buildPDFXOutputIntent()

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
		var walk func(items []*Outline, parentNum int) (first, last, visible int)
		walk = func(items []*Outline, parentNum int) (int, int, int) {
			if len(items) == 0 {
				return 0, 0, 0
			}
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
			visible := 0
			for i, o := range items {
				f, l, openDesc := walk(o.children, nums[i])
				entries[i].first, entries[i].last = f, l
				if o.closed && openDesc > 0 {
					entries[i].count = -openDesc
				} else {
					entries[i].count = openDesc
				}
				visible++
				if !o.closed {
					visible += openDesc
				}
			}
			return nums[0], nums[len(nums)-1], visible
		}
		first, last, visible := walk(d.outlines, outlineRootNum)
		// Stash the root's wiring in a sentinel entry written specially.
		flatOutlines = append([]*flatOutline{{num: outlineRootNum, first: first, last: last, count: visible}}, flatOutlines...)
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
	thumbNums := make([]int, len(d.pages))
	annotNums := make([][]int, len(d.pages))
	pageIndex := make(map[*Page]int, len(d.pages))
	for i, p := range d.pages {
		pageNums[i] = alloc()
		contentNums[i] = alloc()
		if p.thumb != nil {
			thumbNums[i] = alloc()
		}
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
	// Named destinations leaf tree object, when present.
	destsTreeNum := 0
	if len(d.namedDests) > 0 {
		destsTreeNum = alloc()
	}
	// Article threads & circularly-linked beads.
	type articleAlloc struct {
		threadNum int
		beadNums  []int
	}
	var artAllocs []articleAlloc
	for _, art := range d.articles {
		if len(art.Beads) == 0 {
			continue
		}
		aa := articleAlloc{
			threadNum: alloc(),
			beadNums:  make([]int, len(art.Beads)),
		}
		for j := range art.Beads {
			aa.beadNums[j] = alloc()
		}
		artAllocs = append(artAllocs, aa)
	}
	// Tagged PDF structure tree objects. A tree authored through
	// EnableTagging and the one the scan converter builds (d.structElems)
	// are exclusive; useDocStructElems picks which one is written, and
	// only that one gets object numbers.
	useDocTree := d.useDocStructElems()
	var structTree *structTreeAlloc
	if !useDocTree {
		structTree = d.allocStructTree(alloc)
	}
	// PDF 2.0 Document Parts tree, when present.
	dpartsTree := d.allocDParts(alloc)
	// Sub-page presentation navigation node chains (/PresSteps, §12.4.4.2).
	presStepNums := make([][]int, len(d.pages))
	for i, p := range d.pages {
		if len(p.presSteps) > 0 {
			presStepNums[i] = make([]int, len(p.presSteps))
			for j := range p.presSteps {
				presStepNums[i][j] = alloc()
			}
		}
	}
	var structRootNum, structDocNum, structParentTreeNum int
	var structTopNums []int
	var flatStructNodes []*flatStructNode
	pageHasStructLeaf := make([]bool, len(d.pages))
	if useDocTree {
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
	// Packing objects requires two extra objects of its own (ObjStm + XRef).
	// Per ISO 32000-1 §7.5.7 & §7.6.1, /ObjStm works with encryption: strings
	// inside packed objects are left unencrypted and covered once by encrypting
	// the /ObjStm stream itself, while /Encrypt and /XRef stay top-level unencrypted.
	// PDF/A-1 forbids both kinds of stream (pdfaCheck refuses the combination;
	// the guard keeps the file valid regardless).
	useObjStm := d.CompressObjects && d.pdfa != PDFA1b && d.pdfa != PDFA1a
	objStmNum, xrefStmNum := 0, 0
	if useObjStm {
		objStmNum = alloc()
		xrefStmNum = alloc()
	}
	totalObjs := next - 1

	ow := &offsetWriter{w: w, crypt: crypt, utf8Strings: d.UseUTF8Strings}
	version := "1.4"
	if useObjStm {
		version = "1.5" // object and cross-reference streams
	}
	if d.pdfa == PDFA3b || d.pdfa == PDFA3u || d.pdfa == PDFA3a {
		version = "1.7" // PDF/A-3 (ISO 19005-3) is based on PDF 1.7
	}
	if isPDFA4 || d.pdfua == PDFUA2 {
		version = "2.0" // PDF/A-4 (ISO 19005-4) and PDF/UA-2 (ISO 14289-2) require PDF 2.0
	}
	if d.pdfVersion != "" && (version != "2.0" || d.pdfVersion == "2.0") {
		// An explicit version wins, except that it cannot lower a file a
		// profile above requires to be PDF 2.0.
		version = d.pdfVersion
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
		d.checkWriteCtx()
		ow.obj = num
		if useObjStm {
			capture.Reset()
			ow.skipStrEncrypt = true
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
		ow.skipStrEncrypt = false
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
			if ow.skipStrEncrypt {
				return b
			}
			return ow.encryptBytes(b, ow.strMethod())
		}

		// The /Encrypt dictionary is never encrypted and never placed in an /ObjStm.
		offsets[encryptNum] = ow.n
		ow.obj = encryptNum
		ow.printf("%d 0 obj\n", encryptNum)
		saved := ow.crypt
		ow.crypt = nil
		writeValue(ow, crypt.encDict, &writeCtx{})
		ow.crypt = saved
		ow.str("\nendobj\n")
	}

	pageRefFn := func(idx int) any {
		if idx >= 0 && idx < len(pageNums) {
			return Ref{Num: pageNums[idx]}
		}
		return nil
	}
	pageNumFn := func(idx int) int {
		if idx >= 0 && idx < len(pageNums) {
			return pageNums[idx]
		}
		return 0
	}

	beginObj(catalogNum)
	ow.printf("<< /Type /Catalog /Pages %d 0 R", pagesNum)
	if outlineRootNum != 0 {
		ow.printf(" /Outlines %d 0 R", outlineRootNum)
		if d.pageMode == "" {
			ow.str(" /PageMode /UseOutlines")
		}
	}
	if d.pageMode != "" {
		ow.str(" /PageMode ")
		writeName(ow, Name(d.pageMode))
	}
	if d.pageLayout != "" {
		ow.str(" /PageLayout ")
		writeName(ow, Name(d.pageLayout))
	}
	// PDF/UA (ISO 14289-1 §7.1) requires /DisplayDocTitle true, on top of
	// whatever viewer preferences the document set.
	vp := d.viewerPrefs
	if d.pdfua != "" && (vp == nil || !vp.DisplayDocTitle) {
		withTitle := ViewerPreferences{}
		if vp != nil {
			withTitle = *vp
		}
		withTitle.DisplayDocTitle = true
		vp = &withTitle
	}
	if vp != nil && !vp.isEmpty() {
		ow.str(" /ViewerPreferences ")
		writeValue(ow, vp.toDict(), ctx)
	}
	litCtx := *ctx
	litCtx.refsAreLiteral = true

	if d.openAction != nil {
		ow.str(" /OpenAction ")
		writeValue(ow, d.openAction.toDict(pageRefFn), &litCtx)
	}
	if !d.catalogActions.isEmpty() {
		ow.str(" /AA ")
		writeValue(ow, d.catalogActions.toDict(pageRefFn), &litCtx)
	}
	if d.collection != nil {
		ow.str(" /Collection ")
		writeValue(ow, d.collection.toDict(), ctx)
	}
	if len(artAllocs) > 0 {
		ow.str(" /Threads [")
		for i, aa := range artAllocs {
			if i > 0 {
				ow.str(" ")
			}
			ow.printf("%d 0 R", aa.threadNum)
		}
		ow.str("]")
	}
	if d.acroForm != nil || len(d.acroFields) > 0 {
		ow.str(" /AcroForm ")
		d.writeAcroForm(ow, ctx, fontNums)
	}
	if attachTree != nil || destsTreeNum != 0 || renditionsTree != nil || altPresTree != nil || webIDSTree != nil || webURLSTree != nil {
		ow.str(" /Names <<")
		if attachTree != nil {
			ow.str(" /EmbeddedFiles ")
			writeValue(ow, attachTree, ctx)
		}
		if destsTreeNum != 0 {
			ow.printf(" /Dests %d 0 R", destsTreeNum)
		}
		if renditionsTree != nil {
			ow.str(" /Renditions ")
			writeValue(ow, renditionsTree, ctx)
		}
		if altPresTree != nil {
			ow.str(" /AlternatePresentations ")
			writeValue(ow, altPresTree, ctx)
		}
		if webIDSTree != nil {
			ow.str(" /IDS ")
			writeValue(ow, webIDSTree, ctx)
		}
		if webURLSTree != nil {
			ow.str(" /URLS ")
			writeValue(ow, webURLSTree, ctx)
		}
		ow.str(" >>")
	}
	if labelTree != nil {
		ow.str(" /PageLabels ")
		writeValue(ow, labelTree, ctx)
	}
	if layerProps != nil {
		ow.str(" /OCProperties ")
		writeValue(ow, layerProps, ctx)
	}
	if structTree != nil {
		if structTree.hasUserProps {
			ow.printf(" /StructTreeRoot %d 0 R /MarkInfo << /Marked true /UserProperties true >>", structTree.rootNum)
		} else {
			ow.printf(" /StructTreeRoot %d 0 R /MarkInfo << /Marked true >>", structTree.rootNum)
		}
	} else if structRootNum != 0 {
		ow.printf(" /MarkInfo << /Marked true >> /StructTreeRoot %d 0 R", structRootNum)
	}
	if dpartsTree != nil {
		ow.printf(" /DPartRoot %d 0 R", dpartsTree.rootNum)
	}
	// Catalog /AF: the attachments given an /AFRelationship
	// (AttachAssociatedFile) and the associated files (AttachAssociated),
	// in one array.
	if len(afRefs)+len(catAFRefs) > 0 {
		ow.str(" /AF [")
		sep := ""
		for _, ref := range afRefs {
			ow.str(sep)
			writeValue(ow, ref, ctx)
			sep = " "
		}
		for _, ref := range catAFRefs {
			ow.str(sep)
			writeValue(ow, ref, ctx)
			sep = " "
		}
		ow.str("]")
	}
	extDict := d.buildExtensionsDict()
	if crypt != nil && (crypt.stmF == cryptAESGCM || crypt.strF == cryptAESGCM || crypt.eff == cryptAESGCM) {
		catTmp := Dict{}
		if len(extDict) > 0 {
			catTmp["Extensions"] = extDict
		}
		addISOExtension(nil, catTmp, 32003)
		extDict, _ = catTmp["Extensions"].(Dict)
	}
	if crypt != nil && crypt.macAlg != MACNone {
		catTmp := Dict{}
		if len(extDict) > 0 {
			catTmp["Extensions"] = extDict
		}
		addISOExtension(nil, catTmp, 32004)
		extDict, _ = catTmp["Extensions"].(Dict)
	}
	if len(extDict) > 0 {
		ow.str(" /Extensions ")
		writeValue(ow, extDict, ctx)
	}
	if reqArr := d.buildRequirementsArray(); len(reqArr) > 0 {
		ow.str(" /Requirements ")
		writeValue(ow, reqArr, ctx)
	}
	if piDict := buildPieceInfoDict(d.pieceInfo); len(piDict) > 0 {
		ow.str(" /PieceInfo ")
		writeValue(ow, piDict, ctx)
	}
	if webCaptureRef != nil {
		ow.str(" /SpiderInfo ")
		writeValue(ow, webCaptureRef, ctx)
	}
	if d.legal != nil {
		if ld := d.legal.toDict(); len(ld) > 0 {
			ow.str(" /Legal ")
			writeValue(ow, ld, ctx)
		}
	}
	// The language EnableTagging was given, or else the one the scan
	// converter recorded.
	if lang := d.lang; lang != "" || d.docLang != "" {
		if lang == "" {
			lang = d.docLang
		}
		ow.str(" /Lang ")
		ow.pdfString(lang)
	}
	if xmpRef != nil {
		ow.str(" /Metadata ")
		writeValue(ow, xmpRef, ctx)
	}
	if intentRef != nil || pdfxIntentRef != nil || len(catIntentRefs) > 0 {
		ow.str(" /OutputIntents [")
		sep := ""
		if intentRef != nil {
			writeValue(ow, intentRef, ctx)
			sep = " "
		}
		if pdfxIntentRef != nil {
			ow.str(sep)
			writeValue(ow, pdfxIntentRef, ctx)
			sep = " "
		}
		for _, ref := range catIntentRefs {
			ow.str(sep)
			writeValue(ow, ref, ctx)
			sep = " "
		}
		ow.str("]")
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
				if isPDFA123 || d.pdfx != "" {
					ow.str(" /ModDate ")
					ow.pdfString(dateStr)
				}
			}
			if d.pdfx != "" {
				ow.str(" /GTS_PDFXVersion ")
				ow.pdfString(string(d.pdfx))
				if d.pdfx == PDFX1a {
					ow.str(" /GTS_PDFXConformance ")
					ow.pdfString("PDF/X-1a:2001")
				}
				if d.info.Trapped == "" {
					ow.str(" /Trapped /False")
				}
			}
			if d.pdfvt != "" {
				ow.str(" /GTS_PDFVTVersion ")
				ow.pdfString(string(d.pdfvt))
			}
			if d.info.Trapped != "" {
				ow.str(" /Trapped ")
				writeName(ow, Name(d.info.Trapped))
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
			// Streams stay top-level (never packed into /ObjStm, ISO 32000-1
			// §7.5.7), so their dictionary strings use normal per-object
			// encryption.
			ow.skipStrEncrypt = false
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
			// Imported/embedded streams keep their original encoding; only the
			// length is recomputed (and encryption re-applied per /EFF / /EncryptMetadata).
			method := ow.stmMethod()
			if ow.crypt != nil {
				switch rs.dict["Type"] {
				case Name("EmbeddedFile"):
					method = ow.crypt.eff
				case Name("Metadata"):
					if !ow.crypt.encryptMetadata {
						method = cryptNone
					}
				}
			}
			data := ow.encryptBytes(rs.data, method)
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
		if e.o.color != nil {
			ow.printf(" /C [%s]", e.o.color.components())
		}
		flags := 0
		if e.o.italic {
			flags |= 1
		}
		if e.o.bold {
			flags |= 2
		}
		if flags != 0 {
			ow.printf(" /F %d", flags)
		}
		if e.o.action != nil {
			ow.str(" /A ")
			writeValue(ow, e.o.action.toDict(pageRefFn), &litCtx)
		} else if idx, ok := pageIndex[e.o.page]; ok {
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
	if len(d.patterns)+len(d.shadingPatterns) > 0 {
		res.WriteString(" /Pattern <<" + ownEntries("", "Pattern") + " >>")
	}
	if len(d.spotColors)+len(d.iccSpaces)+len(d.customCS) > 0 {
		res.WriteString(" /ColorSpace <<" + ownEntries("", "ColorSpace") + " >>")
	}
	// A layer is named in the content stream and resolved through
	// /Properties, so a page that draws on one has to carry the entry.
	layerPropMap := d.layerProperties()
	layerEntries := ""
	if len(layerPropMap) > 0 {
		var b strings.Builder
		for _, k := range sortedKeys(layerPropMap) {
			b.WriteByte(' ')
			writeName(&b, k)
			fmt.Fprintf(&b, " %d 0 R", ctx.ref(layerPropMap[k].(rawRef)))
		}
		layerEntries = b.String()
		res.WriteString(" /Properties <<" + layerEntries + " >>")
	}
	if sharedResNum != 0 {
		beginObj(sharedResNum)
		ow.printf("<< %s >>\n", res.String())
		endObj()
	}

	resolveOwnDict := func(v any) (Dict, bool) {
		for step := 0; step < 16; step++ {
			switch t := v.(type) {
			case Dict:
				return t, true
			case rawRef:
				if int(t) >= 0 && int(t) < len(d.raw) {
					v = d.raw[t]
					continue
				}
				return nil, false
			default:
				return nil, false
			}
		}
		return nil, false
	}

	// writePageResources emits the resource dictionary for one page. An
	// imported page keeps its own dictionary, with this library's entries
	// merged in under prefixed names.
	writePageResources := func(p *Page, pIdx int) {
		var mcAFEntries strings.Builder
		for idx, pObj := range pageMCAFRefs[pIdx] {
			mcAFEntries.WriteByte(' ')
			writeName(&mcAFEntries, Name(p.mcAFProps[idx].resName))
			fmt.Fprintf(&mcAFEntries, " %d 0 R", rawNum(pObj))
		}
		if p.ownResources == nil {
			if mcAFEntries.Len() == 0 {
				if sharedResNum != 0 {
					ow.printf("%d 0 R", sharedResNum)
				} else {
					ow.printf("<< %s >>", res.String())
				}
			} else if layerEntries != "" {
				// Inject marked-content /AF property dicts alongside existing layer /Properties.
				s := strings.Replace(res.String(), "/Properties <<"+layerEntries+" >>",
					"/Properties <<"+layerEntries+mcAFEntries.String()+" >>", 1)
				ow.printf("<< %s >>", s)
			} else {
				ow.printf("<< %s /Properties <<%s >> >>", res.String(), mcAFEntries.String())
			}
			return
		}
		ow.str("<<")
		var prefixedLayerEntries strings.Builder
		if len(layerPropMap) > 0 {
			for _, lk := range sortedKeys(layerPropMap) {
				prefixedLayerEntries.WriteByte(' ')
				writeName(&prefixedLayerEntries, Name(p.resPrefix)+lk)
				fmt.Fprintf(&prefixedLayerEntries, " %d 0 R", ctx.ref(layerPropMap[lk].(rawRef)))
			}
		}
		propEntries := prefixedLayerEntries.String() + mcAFEntries.String()
		for _, k := range sortedKeys(p.ownResources) {
			if k == "Properties" && (len(layerPropMap) > 0 || len(pageMCAFRefs[pIdx]) > 0) {
				merged := Dict{}
				if sub, isDict := resolveOwnDict(p.ownResources[k]); isDict {
					for sk, sv := range sub {
						merged[sk] = sv
					}
				}
				for lk, lv := range layerPropMap {
					merged[Name(p.resPrefix)+lk] = lv
				}
				for idx, pObj := range pageMCAFRefs[pIdx] {
					merged[Name(p.mcAFProps[idx].resName)] = pObj
				}
				ow.str(" /Properties ")
				writeValue(ow, merged, ctx)
				continue
			}
			own := ownEntries(p.resPrefix, string(k))
			sub, isDict := resolveOwnDict(p.ownResources[k])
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
		for _, cat := range []string{"Font", "XObject", "ExtGState", "Shading", "Pattern", "ColorSpace"} {
			if _, exists := p.ownResources[Name(cat)]; exists {
				continue
			}
			if own := ownEntries(p.resPrefix, cat); own != "" {
				ow.printf(" /%s <<%s >>", cat, own)
			}
		}
		if _, exists := p.ownResources["Properties"]; !exists && propEntries != "" {
			ow.printf(" /Properties <<%s >>", propEntries)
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
		writePageResources(p, i)
		ow.printf(" /Contents %d 0 R", contentNums[i])
		if p.rotate != 0 {
			ow.printf(" /Rotate %d", p.rotate)
		}
		if thumbNums[i] != 0 {
			ow.printf(" /Thumb %d 0 R", thumbNums[i])
		}
		if p.transition != nil {
			ow.str(" /Trans ")
			writeValue(ow, p.transition.toDict(), ctx)
			if p.transition.PageDuration > 0 {
				ow.printf(" /Dur %s", fl(p.transition.PageDuration))
			}
		}
		if !p.pageActions.isEmpty() {
			ow.str(" /AA ")
			writeValue(ow, p.pageActions.toDict(pageRefFn), &litCtx)
		}
		if vpArr := p.buildViewportsArray(); len(vpArr) > 0 {
			vpCtx := *ctx
			vpCtx.exactReals = true
			ow.str(" /VP ")
			writeValue(ow, vpArr, &vpCtx)
		}
		if piDict := buildPieceInfoDict(p.pieceInfo); len(piDict) > 0 {
			ow.str(" /PieceInfo ")
			writeValue(ow, piDict, ctx)
		}
		if p.boxColorInfo != nil {
			if bci := p.boxColorInfo.toDict(); len(bci) > 0 {
				ow.str(" /BoxColorInfo ")
				writeValue(ow, bci, &litCtx)
			}
		}
		if len(presStepNums[i]) > 0 {
			ow.printf(" /PresSteps %d 0 R", presStepNums[i][0])
		}
		if p.separationInfo != nil {
			si := p.separationInfo
			siDict := Dict{
				"DeviceColorant": Name(si.DeviceColorant),
			}
			if si.ColorSpace != "" {
				siDict["ColorSpace"] = d.separationColorSpaceArray(si)
			}
			var pgRefs Array
			for _, idx := range si.Pages {
				if idx >= 0 && idx < len(pageNums) {
					pgRefs = append(pgRefs, Ref{Num: pageNums[idx]})
				}
			}
			if len(pgRefs) == 0 {
				pgRefs = Array{Ref{Num: pageNums[i]}}
			}
			siDict["Pages"] = pgRefs
			ow.str(" /SeparationInfo ")
			writeValue(ow, siDict, &litCtx)
		}
		if structTree != nil || (structRootNum != 0 && pageHasStructLeaf[i]) {
			ow.printf(" /StructParents %d", i)
		}
		if structTree != nil || d.pdfua != "" || annotPlan.tabsS(i) {
			ow.str(" /Tabs /S")
		}
		if dpartsTree != nil {
			if dpNum, ok := dpartsTree.leafPagePart[i]; ok {
				ow.printf(" /DPart %d 0 R", dpNum)
			}
		}
		if len(pageAFRefs[i]) > 0 {
			ow.str(" /AF [")
			for j, ref := range pageAFRefs[i] {
				if j > 0 {
					ow.str(" ")
				}
				writeValue(ow, ref, ctx)
			}
			ow.str("]")
		}
		if len(pageIntentRefs[i]) > 0 {
			ow.str(" /OutputIntents [")
			for j, ref := range pageIntentRefs[i] {
				if j > 0 {
					ow.str(" ")
				}
				writeValue(ow, ref, ctx)
			}
			ow.str("]")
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

		if thumbNums[i] != 0 && p.thumb != nil {
			beginObj(thumbNums[i])
			var hdr strings.Builder
			for _, k := range sortedKeys(p.thumb.dict) {
				writeName(&hdr, k)
				hdr.WriteByte(' ')
				writeValue(&hdr, p.thumb.dict[k], ctx)
				hdr.WriteByte(' ')
			}
			if err := ow.writeStream(hdr.String(), p.thumb.data, d.Compress); err != nil {
				return ow.n, err
			}
			endObj()
		}

		for _, a := range p.annots {
			if a.ap != nil && a.apResources == nil {
				ac := *a
				props := rs.subProps(ctx, p.mcAFProps, pageMCAFRefs[i])
				apRes := rs.subResourceDictObj(p.resPrefix, -1, -1, props)
				if p.resPrefix != "" {
					// Also expose unprefixed resource names for appearance callbacks
					// drawn on an isolated scratch Page (e.g. PrinterMark, TrapNet).
					unpref := rs.subResourceDictObj("", -1, -1, nil)
					for _, cat := range resourceCategories {
						uSub, ok := unpref[Name(cat)].(Dict)
						if !ok {
							continue
						}
						if existing, ok := apRes[Name(cat)].(Dict); ok {
							for uk, uv := range uSub {
								if _, dup := existing[uk]; !dup {
									existing[uk] = uv
								}
							}
						} else {
							apRes[Name(cat)] = uSub
						}
					}
				}
				ac.apResources = apRes
				if err := writeAnnotationWithPageRef(ow, &litCtx, &ac, beginObj, endObj, d.Compress, pageNumFn); err != nil {
					return ow.n, err
				}
				continue
			}
			if err := writeAnnotationWithPageRef(ow, ctx, a, beginObj, endObj, d.Compress, pageNumFn); err != nil {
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
			treeTagged := false
			if structTree != nil {
				if spKey, ok := structTree.linkParents[p][j]; ok {
					ow.printf(" /StructParent %d", spKey)
					treeTagged = true
				}
			}
			if l.action != nil {
				ow.str(" /A ")
				writeValue(ow, l.action.toDict(pageRefFn), &litCtx)
			} else if l.url != "" {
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
			} else if treeTagged {
				// ISO 14289-1 §7.18.5: a tagged link needs an alternate
				// description; the /Link element's /Alt is the natural one.
				desc := strings.TrimSpace(l.contents)
				if desc == "" {
					desc = structTree.linkAlt[p][j]
				}
				if desc == "" {
					desc = linkContents(l, pageIndex)
				}
				ow.str(" /Contents ")
				ow.pdfString(desc)
			} else if l.contents != "" {
				ow.str(" /Contents ")
				ow.pdfString(l.contents)
			}
			ow.str(" >>\n")
			endObj()
		}
	}

	if destsTreeNum != 0 {
		type destEntry struct {
			key []byte
			val Array
		}
		byKey := make(map[string]destEntry, len(d.namedDests))
		for _, nd := range d.namedDests {
			idx, ok := pageIndex[nd.page]
			if !ok {
				continue
			}
			kb := textStringBytes(nd.name)
			byKey[string(kb)] = destEntry{
				key: kb,
				val: Array{Ref{Num: pageNums[idx]}, Name("XYZ"), nil, nd.page.h - nd.y, nil},
			}
		}
		entries := make([]destEntry, 0, len(byKey))
		for _, e := range byKey {
			entries = append(entries, e)
		}
		sort.Slice(entries, func(i, j int) bool {
			return bytes.Compare(entries[i].key, entries[j].key) < 0
		})
		arr := make(Array, 0, len(entries)*2)
		for _, e := range entries {
			arr = append(arr, String(e.key), e.val)
		}
		beginObj(destsTreeNum)
		writeValue(ow, Dict{"Names": arr}, &litCtx)
		ow.str("\n")
		endObj()
	}

	for ai, art := range d.articles {
		if ai >= len(artAllocs) {
			break
		}
		aa := artAllocs[ai]
		beginObj(aa.threadNum)
		td := Dict{"Type": Name("Thread"), "F": Ref{Num: aa.beadNums[0]}}
		info := Dict{}
		if art.Title != "" {
			info["Title"] = String(textStringBytes(art.Title))
		}
		if art.Author != "" {
			info["Author"] = String(textStringBytes(art.Author))
		}
		if art.Subject != "" {
			info["Subject"] = String(textStringBytes(art.Subject))
		}
		if art.Keywords != "" {
			info["Keywords"] = String(textStringBytes(art.Keywords))
		}
		if len(info) > 0 {
			td["I"] = info
		}
		writeValue(ow, td, &litCtx)
		ow.str("\n")
		endObj()

		nb := len(art.Beads)
		for bi, bead := range art.Beads {
			beginObj(aa.beadNums[bi])
			pIdx := bead.Page
			if pIdx < 0 || pIdx >= len(d.pages) {
				pIdx = 0
			}
			pg := d.pages[pIdx]
			r := pg.pdfRect(bead.Rect[0], bead.Rect[1], bead.Rect[2], bead.Rect[3])
			bd := Dict{
				"Type": Name("Bead"),
				"T":    Ref{Num: aa.threadNum},
				"N":    Ref{Num: aa.beadNums[(bi+1)%nb]},
				"V":    Ref{Num: aa.beadNums[(bi-1+nb)%nb]},
				"P":    Ref{Num: pageNums[pIdx]},
				"R":    Array{r[0], r[1], r[2], r[3]},
			}
			writeValue(ow, bd, &litCtx)
			ow.str("\n")
			endObj()
		}
	}

	for _, f := range d.acroFields {
		if err := d.writeAcroFieldWithPageRef(ow, ctx, f, beginObj, endObj, pageNumFn); err != nil {
			return ow.n, err
		}
	}

	if structTree != nil {
		d.writeStructTree(ow, ctx, structTree, pageNums, annotNums, pageIndex, beginObj, endObj)
	}
	if dpartsTree != nil {
		d.writeDParts(ow, ctx, dpartsTree, pageNums, beginObj, endObj)
	}
	for i, p := range d.pages {
		for j, step := range p.presSteps {
			beginObj(presStepNums[i][j])
			nd := Dict{"Type": Name("NavNode")}
			if j+1 < len(p.presSteps) {
				nd["Next"] = Ref{Num: presStepNums[i][j+1]}
			}
			if j > 0 {
				nd["Prev"] = Ref{Num: presStepNums[i][j-1]}
			}
			if step.NextAction != nil {
				nd["NA"] = step.NextAction.toDict(pageRefFn)
			}
			if step.PrevAction != nil {
				nd["PA"] = step.PrevAction.toDict(pageRefFn)
			}
			if step.Duration > 0 {
				nd["Dur"] = step.Duration
			}
			writeValue(ow, nd, &litCtx)
			ow.str("\n")
			endObj()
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
			hasTableSpan := node.el.colSpan > 1 || node.el.rowSpan > 1 || node.el.scope != ""
			hasBBox := node.el.hasBBox
			tableAttrs := func() {
				ow.str("<< /O /Table")
				if node.el.colSpan > 1 {
					ow.printf(" /ColSpan %d", node.el.colSpan)
				}
				if node.el.rowSpan > 1 {
					ow.printf(" /RowSpan %d", node.el.rowSpan)
				}
				if node.el.scope != "" {
					ow.printf(" /Scope /%s", node.el.scope)
				}
				ow.str(" >>")
			}
			if hasTableSpan && hasBBox {
				ow.str(" /A [")
				tableAttrs()
				ow.printf(" << /O /Layout /BBox [%s %s %s %s] >>]",
					fl(node.el.bbox[0]), fl(node.el.bbox[1]), fl(node.el.bbox[2]), fl(node.el.bbox[3]))
			} else if hasTableSpan {
				ow.str(" /A ")
				tableAttrs()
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
			objStmNum, xrefStmNum, totalObjs, catalogNum, infoNum, encryptNum, docID, crypt != nil && crypt.macAlg != MACNone); err != nil {
			return ow.n, err
		}
		if ow.err != nil {
			return ow.n, ow.err
		}
		if crypt != nil && crypt.macAlg != MACNone {
			patched, err := patchPDFMAC(macBuf.Bytes(), crypt.key, crypt.kdfSalt, crypt.macAlg)
			if err != nil {
				return 0, err
			}
			n, err := finalOut.Write(patched)
			return int64(n), err
		}
		return ow.n, ow.err
	}

	trailer := func(ow *offsetWriter) {
		ow.printf(" /Root %d 0 R", catalogNum)
		if infoNum != 0 {
			ow.printf(" /Info %d 0 R", infoNum)
		}
		// The file identifier is not encrypted, even in a protected document.
		ow.printf(" /ID [<%X> <%X>]", docID, docID)
		if crypt != nil {
			ow.printf(" /Encrypt %d 0 R", encryptNum)
			if crypt.macAlg != MACNone {
				ow.str(formatAuthCodePlaceholder())
			}
		}
	}
	if ow.n > classicXrefMaxOffset {
		// Objects lie past what a classic table can address.
		if d.pdfa == PDFA1a || d.pdfa == PDFA1b {
			return ow.n, fmt.Errorf("gopdf: a PDF/A-1 file cannot be larger than %d bytes: "+
				"a classic cross-reference table cannot address it and PDF/A-1 forbids cross-reference streams", int64(classicXrefMaxOffset))
		}
		nums := make([]int, totalObjs)
		for i := range nums {
			nums[i] = i + 1
		}
		if err := writeXrefStream(ow, totalObjs+1, nums, func(n int) int64 { return offsets[n] }, totalObjs+2, trailer); err != nil {
			return ow.n, err
		}
	} else {
		xrefOffset := ow.n
		ow.printf("xref\n0 %d\n", totalObjs+1)
		ow.str("0000000000 65535 f \n")
		for num := 1; num <= totalObjs; num++ {
			ow.printf("%010d 00000 n \n", offsets[num])
		}
		ow.printf("trailer\n<< /Size %d", totalObjs+1)
		trailer(ow)
		ow.printf(" >>\nstartxref\n%d\n%%%%EOF\n", xrefOffset)
	}
	if ow.err != nil {
		return ow.n, ow.err
	}
	if crypt != nil && crypt.macAlg != MACNone {
		patched, err := patchPDFMAC(macBuf.Bytes(), crypt.key, crypt.kdfSalt, crypt.macAlg)
		if err != nil {
			return 0, err
		}
		n, err := finalOut.Write(patched)
		return int64(n), err
	}
	return ow.n, ow.err
}

// separationColorSpaceArray builds a valid ISO 32000-1 §8.6.6.4 / Table 364
// (ISO 32000-2 Table 366) /Separation colour space array for /SeparationInfo.
func (d *Document) separationColorSpaceArray(si *SeparationInfo) Array {
	colorant := si.DeviceColorant
	if colorant == "" {
		colorant = "All"
	}
	alt := si.ColorSpace
	var c0, c1 Array
	switch alt {
	case "DeviceGray", "CalGray":
		c0 = Array{float64(1)}
		c1 = Array{float64(0)}
	case "DeviceRGB", "CalRGB":
		c0 = Array{float64(1), float64(1), float64(1)}
		switch colorant {
		case "Cyan":
			c1 = Array{float64(0), float64(1), float64(1)}
		case "Magenta":
			c1 = Array{float64(1), float64(0), float64(1)}
		case "Yellow":
			c1 = Array{float64(1), float64(1), float64(0)}
		default:
			c1 = Array{float64(0), float64(0), float64(0)}
		}
	default:
		c0 = Array{float64(0), float64(0), float64(0), float64(0)}
		switch colorant {
		case "Cyan":
			c1 = Array{float64(1), float64(0), float64(0), float64(0)}
		case "Magenta":
			c1 = Array{float64(0), float64(1), float64(0), float64(0)}
		case "Yellow":
			c1 = Array{float64(0), float64(0), float64(1), float64(0)}
		case "Black":
			c1 = Array{float64(0), float64(0), float64(0), float64(1)}
		default:
			c1 = Array{float64(0), float64(0), float64(0), float64(1)}
			for _, sc := range d.spotColors {
				if sc.name == colorant {
					c1 = Array{sc.fallback[0], sc.fallback[1], sc.fallback[2], sc.fallback[3]}
					break
				}
			}
		}
	}
	return Array{
		Name("Separation"),
		Name(colorant),
		Name(alt),
		Dict{
			"FunctionType": int64(2),
			"Domain":       Array{int64(0), int64(1)},
			"C0":           c0,
			"C1":           c1,
			"N":            int64(1),
		},
	}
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
	if f.predefCMap != "" {
		clean := sanitizeName(f.predefCMap)
		if clean == "Identity-H" || clean == "Identity-V" {
			encodingName = clean
		}
	}
	beginObj(refs.font)
	if refs.cmapStream != 0 {
		ow.printf("<< /Type /Font /Subtype /Type0 /BaseFont /%s /Encoding %d 0 R /DescendantFonts [%d 0 R] /ToUnicode %d 0 R >>\n",
			base, refs.cmapStream, refs.cid, refs.toUnicode)
	} else {
		ow.printf("<< /Type /Font /Subtype /Type0 /BaseFont /%s /Encoding /%s /DescendantFonts [%d 0 R] /ToUnicode %d 0 R >>\n",
			base, encodingName, refs.cid, refs.toUnicode)
	}
	endObj()

	registry, ordering, supplement := "Adobe", "Identity", 0
	if refs.cmapStream == 0 {
		registry, ordering, supplement = predefinedCMapROS(encodingName)
	}

	// CFF outlines are described as CIDFontType0; TrueType as type 2.
	cidSubtype := "CIDFontType2"
	if t.cff {
		cidSubtype = "CIDFontType0"
	}
	beginObj(refs.cid)
	ow.printf("<< /Type /Font /Subtype /%s /BaseFont /%s /CIDSystemInfo << /Registry ", cidSubtype, base)
	ow.pdfString(registry)
	ow.str(" /Ordering ")
	ow.pdfString(ordering)
	ow.printf(" /Supplement %d >> /FontDescriptor %d 0 R /DW 1000", supplement, refs.descriptor)
	if f.vertical {
		ow.str(" /DW2 [880 -1000]")
	}
	if !t.cff {
		// CIDToGIDMap applies only to TrueType-outlined CID fonts.
		ow.str(" /CIDToGIDMap /Identity")
	}
	// A character the font has no glyph for is drawn with glyph 0, which
	// is in every subset but in no usage map. Without a /W entry it took
	// the /DW of 1000 while the text was measured, and laid out, at its
	// own advance (1536 of 2048 in Arial): a line of Chinese set in a
	// font without Chinese ran a third past its box, off the page.
	wGIDs := gids
	if len(gids) == 0 || gids[0] != 0 {
		wGIDs = append([]uint16{0}, gids...)
	}
	if len(wGIDs) > 0 {
		gids := wGIDs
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
				adv := 0
				if int(gids[k]) < len(t.advances) {
					adv = t.toEm(int(t.advances[gids[k]]))
				}
				ow.printf("%d", adv)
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

	var runeToGID map[rune]uint16
	if refs.cmapStream != 0 {
		runeToGID = d.collectFontRunes(f, usage)
	}

	beginObj(refs.toUnicode)
	if refs.cmapStream != 0 {
		if err := ow.writeStream("", buildUTF16ToUnicode(runeToGID), d.Compress); err != nil {
			return err
		}
	} else {
		if err := ow.writeStream("", buildToUnicode(usage, gids), d.Compress); err != nil {
			return err
		}
	}
	endObj()
	if refs.cmapStream != 0 {
		beginObj(refs.cmapStream)
		// Streams stay top-level (never packed into /ObjStm), so dictionary
		// strings (/Registry, /Ordering) must use normal per-object encryption.
		ow.skipStrEncrypt = false
		wmode := 0
		if f.vertical {
			wmode = 1
		}
		fmtStr := func(s string) string {
			if ow.crypt == nil {
				return pdfTextString(s)
			}
			return fmt.Sprintf("<%X>", ow.encryptBytes(textStringBytes(s), ow.strMethod()))
		}
		extra := fmt.Sprintf("/Type /CMap /CMapName /%s /CIDSystemInfo << /Registry %s /Ordering %s /Supplement 0 >> /WMode %d ",
			f.customCMap, fmtStr("Adobe"), fmtStr("Identity"), wmode)
		if err := ow.writeStream(extra, buildEncodingCMap(f.customCMap, wmode, runeToGID), d.Compress); err != nil {
			return err
		}
		endObj()
	}
	return nil
}

// collectFontRunes gathers all rune -> GID pairs drawn with font f across the
// document's pages (preserving duplicate-GID runes and non-BMP runes) plus any
// fallback mappings recorded in usage.
func (d *Document) collectFontRunes(f *Font, usage map[uint16]rune) map[rune]uint16 {
	out := make(map[rune]uint16, len(usage))
	if idx, ok := d.fontIndex[f]; ok {
		for _, p := range d.pages {
			if m := p.fontRunes[idx]; m != nil {
				for r, gid := range m {
					out[r] = gid
				}
			}
		}
	}
	for gid, r := range usage {
		if r == 0 {
			continue
		}
		if _, exists := out[r]; !exists {
			out[r] = gid
		}
	}
	return out
}

func formatUTF16HexCode(r rune) string {
	if r <= 0xFFFF {
		return fmt.Sprintf("%04X", uint16(r))
	}
	r1, r2 := utf16.EncodeRune(r)
	return fmt.Sprintf("%04X%04X", uint16(r1), uint16(r2))
}

func predefinedCMapROS(name string) (registry, ordering string, supplement int) {
	switch {
	case strings.HasPrefix(name, "UniJIS"), strings.Contains(name, "RKSJ"), strings.Contains(name, "90ms"), strings.Contains(name, "90pv"), name == "H", name == "V":
		return "Adobe", "Japan1", 6
	case strings.HasPrefix(name, "UniGB"), strings.Contains(name, "GB"):
		return "Adobe", "GB1", 5
	case strings.HasPrefix(name, "UniCNS"), strings.Contains(name, "B5"), strings.Contains(name, "CNS"):
		return "Adobe", "CNS1", 6
	case strings.HasPrefix(name, "UniKS"), strings.Contains(name, "KSC"), strings.Contains(name, "UHC"):
		return "Adobe", "Korea1", 2
	default:
		return "Adobe", "Identity", 0
	}
}

func buildEncodingCMap(name string, wmode int, runeToGID map[rune]uint16) []byte {
	runes := make([]rune, 0, len(runeToGID))
	for r := range runeToGID {
		runes = append(runes, r)
	}
	sort.Slice(runes, func(i, j int) bool { return runes[i] < runes[j] })

	var b strings.Builder
	fmt.Fprintf(&b, `/CIDInit /ProcSet findresource begin
12 dict begin
begincmap
/CIDSystemInfo << /Registry (Adobe) /Ordering (Identity) /Supplement 0 >> def
/CMapName /%s def
/CMapType 1 def
/WMode %d def
3 begincodespacerange
<0000> <D7FF>
<E000> <FFFF>
<D800DC00> <DBFFDFFF>
endcodespacerange
`, name, wmode)
	for start := 0; start < len(runes); start += 100 {
		end := start + 100
		if end > len(runes) {
			end = len(runes)
		}
		fmt.Fprintf(&b, "%d begincidchar\n", end-start)
		for _, r := range runes[start:end] {
			fmt.Fprintf(&b, "<%s> %d\n", formatUTF16HexCode(r), runeToGID[r])
		}
		b.WriteString("endcidchar\n")
	}
	b.WriteString(`endcmap
CMapName currentdict /CMap defineresource pop
end
end
`)
	return []byte(b.String())
}

func buildUTF16ToUnicode(runeToGID map[rune]uint16) []byte {
	runes := make([]rune, 0, len(runeToGID))
	for r := range runeToGID {
		runes = append(runes, r)
	}
	sort.Slice(runes, func(i, j int) bool { return runes[i] < runes[j] })

	var b strings.Builder
	b.WriteString(`/CIDInit /ProcSet findresource begin
12 dict begin
begincmap
/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def
/CMapName /Adobe-Identity-UCS def
/CMapType 2 def
3 begincodespacerange
<0000> <D7FF>
<E000> <FFFF>
<D800DC00> <DBFFDFFF>
endcodespacerange
`)
	for start := 0; start < len(runes); start += 100 {
		end := start + 100
		if end > len(runes) {
			end = len(runes)
		}
		fmt.Fprintf(&b, "%d beginbfchar\n", end-start)
		for _, r := range runes[start:end] {
			code := formatUTF16HexCode(r)
			fmt.Fprintf(&b, "<%s> <%s>\n", code, code)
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

// toUnicodeRunes returns the text a glyph drawn for r reads as. An Arabic
// presentation form (the contextual shape a shaper picked, U+FB50..U+FEFF)
// reads as the letter it shapes: otherwise shaped Arabic extracted as
// presentation forms that no search for the word, and no copy into another
// program, could match. A lam-alef ligature reads as its two letters in
// visual order, alef then lam, like the glyph run it sits in: extractors
// reverse a right-to-left run character by character, which gives lam-alef.
func toUnicodeRunes(r rune) []rune {
	if lam, alef, ok := lamAlefLigatureLetters(r); ok {
		return []rune{alef, lam}
	}
	if base, ok := arabicFormToBase[r]; ok {
		return []rune{base}
	}
	return []rune{r}
}

// lamAlefLigatureLetters splits a lam-alef ligature into its letters.
func lamAlefLigatureLetters(r rune) (lam, alef rune, ok bool) {
	for a, ligs := range lamAlefLigatures {
		if r == ligs[0] || r == ligs[1] {
			return 0x0644, a, true
		}
	}
	return 0, 0, false
}

// buildToUnicode builds a ToUnicode CMap so text in an embedded font can be
// extracted, searched and copied.
func buildToUnicode(usage map[uint16]rune, gids []uint16) []byte {
	mapped := make([]uint16, 0, len(gids))
	for _, gid := range gids {
		if usage[gid] != 0 {
			mapped = append(mapped, gid)
		}
	}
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
	for start := 0; start < len(mapped); start += 100 {
		end := start + 100
		if end > len(mapped) {
			end = len(mapped)
		}
		fmt.Fprintf(&b, "%d beginbfchar\n", end-start)
		for _, gid := range mapped[start:end] {
			fmt.Fprintf(&b, "<%04X> <", gid)
			for _, u := range utf16.Encode(toUnicodeRunes(usage[gid])) {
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

// Bounds on one object stream. A reader decodes a whole object stream to
// reach any object in it, and gopdf's reader refuses a stream that
// decodes past 64 MiB or lists more than 2^19 objects: a document with
// enough objects packed in a single stream could not be read back.
const (
	objStmMaxObjects = 10000
	objStmMaxBytes   = 8 << 20
)

// writePackedTail emits the object streams holding the document's
// dictionaries, then the cross-reference stream that indexes everything.
// The first object stream is objStmNum; when the objects need more than
// one, the others take the numbers after totalObjs.
func (d *Document) writePackedTail(ow *offsetWriter, offsets []int64,
	packed map[int]int, packedNums []int, packedBodies [][]byte,
	objStmNum, xrefStmNum, totalObjs, catalogNum, infoNum, encryptNum int, docID []byte, withMAC bool) error {

	type location struct{ stm, idx int }
	where := make(map[int]location, len(packedNums))
	var extraNums []int
	extraOffsets := map[int]int64{}
	maxIdx := 0
	for start := 0; start < len(packedNums) || start == 0; {
		end, size := start, 0
		for end < len(packedNums) && end-start < objStmMaxObjects &&
			(end == start || size+len(packedBodies[end])+1 <= objStmMaxBytes) {
			size += len(packedBodies[end]) + 1
			end++
		}
		stmNum := objStmNum
		if start > 0 {
			stmNum = totalObjs + 1 + len(extraNums)
			extraNums = append(extraNums, stmNum)
		}
		// An object stream is a header of number/offset pairs followed
		// by the objects themselves.
		var header, body bytes.Buffer
		for i := start; i < end; i++ {
			num := packedNums[i]
			fmt.Fprintf(&header, "%d %d ", num, body.Len())
			body.Write(packedBodies[i])
			body.WriteByte('\n')
			where[num] = location{stmNum, i - start}
			maxIdx = max(maxIdx, i-start)
		}
		payload := append(header.Bytes(), body.Bytes()...)
		if stmNum == objStmNum {
			offsets[stmNum] = ow.n
		} else {
			extraOffsets[stmNum] = ow.n
		}
		ow.obj = stmNum
		ow.printf("%d 0 obj\n", stmNum)
		extra := fmt.Sprintf("/Type /ObjStm /N %d /First %d ", end-start, header.Len())
		if err := ow.writeStream(extra, payload, d.Compress); err != nil {
			return err
		}
		ow.str("endobj\n")
		if end == start {
			break
		}
		start = end
	}
	lastNum := totalObjs + len(extraNums)

	// The cross-reference stream indexes every object: those in the file
	// body by offset, those in an object stream by their index in it.
	xrefOffset := ow.n
	// Field 2 holds byte offsets, which outgrow four bytes in a file past
	// 4 GiB. Field 3 of a packed entry is the object's index in its
	// stream; it grows a byte at a time so the index never wraps.
	maxF2 := xrefOffset
	if int64(lastNum) > maxF2 {
		maxF2 = int64(lastNum)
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
	for n := maxIdx; n > 0xFFFF; n >>= 8 {
		w3++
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
	for num := 1; num <= lastNum; num++ {
		loc, isPacked := where[num]
		switch {
		case num == xrefStmNum:
			put(1, xrefOffset, 0)
		case isPacked:
			put(2, int64(loc.stm), int64(loc.idx))
		case num > totalObjs:
			put(1, extraOffsets[num], 0)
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
		xrefStmNum, lastNum+1, w2, w3, catalogNum)
	if infoNum != 0 {
		ow.printf(" /Info %d 0 R", infoNum)
	}
	if encryptNum != 0 {
		ow.printf(" /Encrypt %d 0 R", encryptNum)
		if withMAC {
			ow.str(formatAuthCodePlaceholder())
		}
	}
	ow.printf(" /ID [<%X> <%X>] %s/Length %d >>\nstream\n", docID, docID, filter, len(data))
	ow.Write(data)
	ow.str("\nendstream\nendobj\n")
	ow.printf("startxref\n%d\n%%%%EOF\n", xrefOffset)
	return ow.err
}
