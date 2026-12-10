package gopdf

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
)

// Pure-Go PDF Linearization ("Fast Web View", ISO 32000-1 Annex F).
//
// LinearizePDF reorders a PDF document's indirect objects into the Annex F
// Fast Web View layout so streaming viewers can render Page 1 immediately
// after reading the opening bytes, and appends valid Page Offset and Shared
// Object Hint Tables inside a Primary Hint Stream (/Type /Hint, /S <offset>).

// IsLinearized reports whether pdfBytes is a valid Linearized PDF (ISO 32000-1
// Annex F): it checks for a %PDF- header, a first indirect object within the
// first 1024 bytes containing a Linearization Parameter Dictionary with
// /Linearized 1 (or 1.0), exact /L == len(pdfBytes), and required keys
// /H, /O, /E, /N, and /T.
func IsLinearized(pdfBytes []byte) bool {
	if len(pdfBytes) < 64 {
		return false
	}
	prefix := head(pdfBytes, 1024)
	hdrIdx := bytes.Index(prefix, []byte("%PDF-"))
	if hdrIdx < 0 {
		return false
	}

	// Scan forward past header and comments to the first indirect object.
	p := &parser{data: prefix, pos: hdrIdx}
	// Skip %PDF-... line.
	for p.pos < len(p.data) && p.data[p.pos] != '\n' && p.data[p.pos] != '\r' {
		p.pos++
	}
	p.skipWS()
	if _, err := p.expectInt(); err != nil {
		return false
	}
	if _, err := p.expectInt(); err != nil {
		return false
	}
	if err := p.expectKeyword("obj"); err != nil {
		return false
	}
	v, err := p.next()
	if err != nil {
		return false
	}
	d, ok := v.(Dict)
	if !ok {
		return false
	}

	// /Linearized must be numeric 1 (or 1.0).
	linVer, ok := toFloat(d["Linearized"])
	if !ok || linVer < 0.99 || linVer > 1.01 {
		return false
	}
	// /L must exactly equal the file length in bytes.
	fileLen, ok := toInt(d["L"])
	if !ok || int64(fileLen) != int64(len(pdfBytes)) {
		return false
	}
	// /H must be a 2- or 4-element integer array [offset length ...].
	hArr, ok := d["H"].(Array)
	if !ok || len(hArr) < 2 {
		return false
	}
	if _, ok := toInt(hArr[0]); !ok {
		return false
	}
	if _, ok := toInt(hArr[1]); !ok {
		return false
	}
	// /O, /E, /N, /T must all be positive integers.
	for _, k := range []Name{"O", "E", "N", "T"} {
		val, ok := toInt(d[k])
		if !ok || val <= 0 {
			return false
		}
	}
	return true
}

// LinearizePDF transforms pdfBytes into an ISO 32000-1 Annex F Linearized
// ("Fast Web View") PDF with exact 2-pass byte offsets and a Primary Hint
// Stream containing both the Page Offset Hint Table and Shared Object Hint
// Table. Encrypted PDFs are rejected cleanly with an error.
func LinearizePDF(pdfBytes []byte) ([]byte, error) {
	if len(pdfBytes) == 0 {
		return nil, errors.New("gopdf: empty PDF input for linearization")
	}
	r, err := NewReader(pdfBytes)
	if err != nil {
		return nil, fmt.Errorf("gopdf: linearize: %w", err)
	}
	if r.IsEncrypted() || r.trailer["Encrypt"] != nil {
		return nil, errors.New("gopdf: cannot linearize encrypted PDF")
	}
	numPages := r.NumPages()
	if numPages == 0 {
		return nil, errors.New("gopdf: cannot linearize PDF with no pages")
	}

	rootRef, ok := r.trailer["Root"].(Ref)
	if !ok || rootRef.Num <= 0 {
		return nil, errors.New("gopdf: linearize: catalog is not an indirect object")
	}
	rootObj, err := r.object(rootRef.Num)
	if err != nil {
		return nil, fmt.Errorf("gopdf: linearize: loading catalog: %w", err)
	}
	rootDict, ok := rootObj.(Dict)
	if !ok {
		return nil, errors.New("gopdf: linearize: catalog is not a dictionary")
	}

	infoOldNum := 0
	if ir, ok := r.trailer["Info"].(Ref); ok && ir.Num > 0 {
		if _, err := r.object(ir.Num); err == nil {
			infoOldNum = ir.Num
		}
	}

	// Collect all page object numbers and materialize inherited page attributes
	// directly onto cloned page dicts so Page 1 is 100% self-contained.
	pageOldNums := make([]int, numPages)
	pageObjSet := make(map[int]bool, numPages)
	prepared := make(map[int]any, numPages+1)

	for p := 0; p < numPages; p++ {
		pNum, ok := r.pageObjectNumber(p)
		if !ok || pNum <= 0 {
			return nil, fmt.Errorf("gopdf: linearize: page %d is not an indirect object", p+1)
		}
		pageOldNums[p] = pNum
		pageObjSet[pNum] = true

		pd := r.pages[p].dict.Clone()
		// Push down inherited /MediaBox, /CropBox, /Rotate, and /Resources when
		// absent directly on the /Page dict so Page 1 needs no /Pages ancestor.
		for _, inhKey := range []Name{"MediaBox", "CropBox", "Rotate", "Resources"} {
			if _, has := pd[inhKey]; !has {
				if v, found := linInheritedRaw(r, pd, inhKey); found && v != nil {
					pd[inhKey] = v
				}
			}
		}
		prepared[pNum] = pd
	}
	prepared[rootRef.Num] = rootDict.Clone()

	// Pre-identify structural tree / pages tree / document-level anchor objects
	// that must NOT be pulled into a page's private rendering dependencies.
	pagesTreeSet := make(map[int]bool)
	linCollectPagesTree(r, rootDict["Pages"], pagesTreeSet, 0)

	stopSet := make(map[int]bool, len(pageObjSet)+len(pagesTreeSet)+8)
	stopSet[rootRef.Num] = true
	if infoOldNum > 0 {
		stopSet[infoOldNum] = true
	}
	for n := range pageObjSet {
		stopSet[n] = true
	}
	for n := range pagesTreeSet {
		stopSet[n] = true
	}
	for _, docKey := range []Name{"Outlines", "StructTreeRoot", "Threads", "Dests", "Names", "AF", "AcroForm", "Metadata", "OutputIntents", "PageLabels"} {
		if ref, ok := rootDict[docKey].(Ref); ok && ref.Num > 0 {
			stopSet[ref.Num] = true
		}
	}

	// Helper returning the prepared override or raw object for oldNum.
	getObj := func(oldNum int) (any, error) {
		if v, ok := prepared[oldNum]; ok {
			return v, nil
		}
		return r.object(oldNum)
	}

	// Collect /Outlines hierarchy (root + outline items) iteratively if present
	// on Catalog so chains of arbitrary length (65+ sibling bookmarks via /Next)
	// never truncate.
	// Per ISO 32000-1 §F.2.6 & Table F.8:
	//   - When /PageMode is /UseOutlines, the outline hierarchy belongs at the
	//     end of Part 6 (included in /E and Page 0 object count).
	//   - Otherwise, it lives contiguously in Part 9.
	//   - In both cases, we emit the 16-byte Outline Hint Table (/O in the
	//     Primary Hint Stream dictionary).
	var outlineOldNums []int
	outlineSet := make(map[int]bool)
	useOutlinesOnOpen := r.resolve(rootDict["PageMode"]) == Name("UseOutlines")
	if outRef, ok := rootDict["Outlines"].(Ref); ok && outRef.Num > 0 {
		queue := []any{outRef}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if cur == nil {
				continue
			}
			switch t := cur.(type) {
			case Ref:
				if t.Num <= 0 || outlineSet[t.Num] || pageObjSet[t.Num] || pagesTreeSet[t.Num] || t.Num == rootRef.Num || t.Num == infoOldNum {
					continue
				}
				obj, err := getObj(t.Num)
				if err != nil || obj == nil {
					continue
				}
				if d, ok := obj.(Dict); ok {
					if typ, ok := r.resolve(d["Type"]).(Name); ok {
						if typ == "Page" || typ == "Pages" || typ == "Catalog" || typ == "StructTreeRoot" || typ == "StructElem" {
							continue
						}
					}
				}
				outlineSet[t.Num] = true
				outlineOldNums = append(outlineOldNums, t.Num)
				queue = append(queue, obj)
			case Dict:
				for _, k := range sortedKeys(t) {
					if k == "Dest" || k == "Parent" || k == "P" {
						continue
					}
					queue = append(queue, t[k])
				}
			case Array:
				for _, elem := range t {
					queue = append(queue, elem)
				}
			}
		}
		for n := range outlineSet {
			stopSet[n] = true
		}
	}

	// Document-open objects (ISO 32000-1 §F.3.4 Part 4): everything reachable
	// from the catalog's /ViewerPreferences, /PageMode, /Threads, /OpenAction
	// and /AcroForm belongs right after the catalog, not to any page. Widget
	// annotations are reachable both from /AcroForm and from a page's
	// /Annots; counting them as page objects makes the page offset and
	// shared object hint tables disagree with the file's real layout.
	var part4OldNums []int
	part4Set := make(map[int]bool)
	{
		var queue []any
		for _, k := range []Name{"ViewerPreferences", "PageMode", "Threads", "OpenAction", "AcroForm"} {
			if v, ok := rootDict[k]; ok {
				queue = append(queue, v)
			}
		}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			switch t := cur.(type) {
			case Ref:
				if t.Num <= 0 || part4Set[t.Num] || t.Num == rootRef.Num || t.Num == infoOldNum ||
					pageObjSet[t.Num] || pagesTreeSet[t.Num] || outlineSet[t.Num] {
					continue
				}
				obj, err := getObj(t.Num)
				if err != nil || obj == nil {
					continue
				}
				if d, ok := obj.(Dict); ok {
					if typ, ok := r.resolve(d["Type"]).(Name); ok && (typ == "Page" || typ == "Pages" || typ == "Catalog") {
						continue
					}
				}
				part4Set[t.Num] = true
				part4OldNums = append(part4OldNums, t.Num)
				queue = append(queue, obj)
			case Dict:
				for _, k := range sortedKeys(t) {
					queue = append(queue, t[k])
				}
			case Array:
				queue = append(queue, []any(t)...)
			case *rawStream:
				for _, k := range sortedKeys(t.dict) {
					if k != "Length" {
						queue = append(queue, t.dict[k])
					}
				}
			}
		}
		for n := range part4Set {
			stopSet[n] = true
		}
	}

	// Trace per-page rendering dependencies (Contents, Resources, Annots, etc.).
	pageDeps := make([][]int, numPages)
	pageDepSets := make([]map[int]bool, numPages)
	pageContentNums := make([][]int, numPages)
	refPageCount := make(map[int]int)

	for p := 0; p < numPages; p++ {
		pNum := pageOldNums[p]
		pd := prepared[pNum].(Dict)
		depSet := make(map[int]bool)
		var depOrder []int

		// Collect direct /Contents stream refs first so they sit right after the
		// page dictionary in the file (optimal for streaming Page 1 rendering).
		var cRefs []int
		switch cv := pd["Contents"].(type) {
		case Ref:
			if cv.Num > 0 && !stopSet[cv.Num] {
				cRefs = append(cRefs, cv.Num)
			}
		case Array:
			for _, elem := range cv {
				if cr, ok := elem.(Ref); ok && cr.Num > 0 && !stopSet[cr.Num] {
					cRefs = append(cRefs, cr.Num)
				}
			}
		}
		pageContentNums[p] = cRefs

		var visit func(v any, depth int)
		visit = func(v any, depth int) {
			if depth > 128 || v == nil {
				return
			}
			switch t := v.(type) {
			case Ref:
				if t.Num <= 0 || stopSet[t.Num] || depSet[t.Num] {
					return
				}
				obj, err := getObj(t.Num)
				if err != nil || obj == nil {
					return
				}
				// Never pull document-level/page-tree/structure objects into a page block.
				if linIsStopObject(r, obj) {
					stopSet[t.Num] = true
					return
				}
				depSet[t.Num] = true
				depOrder = append(depOrder, t.Num)
				visit(obj, depth+1)
			case Dict:
				for _, k := range sortedKeys(t) {
					switch k {
					case "Parent", "P", "Dest", "StructParents", "B", "Prev", "Next":
						continue
					}
					visit(t[k], depth+1)
				}
			case Array:
				for _, elem := range t {
					visit(elem, depth+1)
				}
			case *rawStream:
				for _, k := range sortedKeys(t.dict) {
					if k == "Length" || k == "Parent" || k == "P" {
						continue
					}
					visit(t.dict[k], depth+1)
				}
			}
		}

		// Visit /Contents first, then remaining page entries.
		for _, cNum := range cRefs {
			visit(Ref{Num: cNum}, 0)
		}
		visit(pd, 0)

		pageDeps[p] = depOrder
		pageDepSets[p] = depSet
		for _, num := range depOrder {
			refPageCount[num]++
		}
	}

	// Identify the first-page group (Catalog + Page 0 + Page 0 dependencies +
	// Outlines when /PageMode /UseOutlines) up front so Parts 7, 8, and 9 can be
	// assigned object numbers 1..M-1 first per ISO 32000-1 Annex F:
	//   Objects 1..part7End:        Part 7 — Pages 1..N-1 + each page's exclusive objects (Page 2 = obj 1)
	//   Objects part7End+1..p8End:  Part 8 — Objects shared by >= 2 non-first pages
	//   Objects p8End+1..M-1:       Part 9 — Pages tree, Info, Outlines, StructTree, Metadata, AF, etc.
	//   Object M:                   Part 2 — Linearization Parameter Dictionary
	//   Object M+1:                 Part 4 — Document Catalog
	//   Objects M+2..hintObjNum-1:  Part 6 — Page 0 dict + all Page 0 dependencies
	//   Object hintObjNum (Size-1): Part 5 — Primary Hint Stream (/Type /Hint)
	firstPageGroupOldSet := make(map[int]bool, len(pageDeps[0])+len(outlineOldNums)+2)
	firstPageGroupOldSet[rootRef.Num] = true
	for n := range part4Set {
		firstPageGroupOldSet[n] = true
	}
	part6OldNums := make([]int, 0, len(pageDeps[0])+len(outlineOldNums)+1)
	part6OldNums = append(part6OldNums, pageOldNums[0])
	firstPageGroupOldSet[pageOldNums[0]] = true
	for _, oldNum := range pageDeps[0] {
		if !firstPageGroupOldSet[oldNum] {
			firstPageGroupOldSet[oldNum] = true
			part6OldNums = append(part6OldNums, oldNum)
		}
	}
	if useOutlinesOnOpen && len(outlineOldNums) > 0 {
		for _, oldNum := range outlineOldNums {
			if !firstPageGroupOldSet[oldNum] {
				firstPageGroupOldSet[oldNum] = true
				part6OldNums = append(part6OldNums, oldNum)
			}
		}
	}

	oldToNew := make(map[int]int)
	newToOld := make(map[int]int)
	nextNum := 1

	assign := func(oldNum int) int {
		if n, exists := oldToNew[oldNum]; exists {
			return n
		}
		n := nextNum
		nextNum++
		oldToNew[oldNum] = n
		newToOld[n] = oldNum
		return n
	}

	// Part 7: Remaining pages (1..N-1) and their private (exclusive) objects.
	// Page 2 (index 1) receives object number 1 per ISO 32000-1 §F.3.2.
	pageNewBlocks := make([][]int, numPages)
	for p := 1; p < numPages; p++ {
		pNew := assign(pageOldNums[p])
		block := []int{pNew}
		for _, oldNum := range pageDeps[p] {
			if refPageCount[oldNum] == 1 && !firstPageGroupOldSet[oldNum] {
				if _, exists := oldToNew[oldNum]; !exists {
					block = append(block, assign(oldNum))
				}
			}
		}
		pageNewBlocks[p] = block
	}

	// Part 8: Objects shared among pages 1..N-1 (not already in Part 6).
	var part8NewNums []int
	for p := 1; p < numPages; p++ {
		for _, oldNum := range pageDeps[p] {
			if refPageCount[oldNum] >= 2 && !firstPageGroupOldSet[oldNum] {
				if _, exists := oldToNew[oldNum]; !exists {
					part8NewNums = append(part8NewNums, assign(oldNum))
				}
			}
		}
	}

	// Part 9: All remaining objects reachable from Catalog, Info, and Pages tree
	// (including /Pages, /Info, /Outlines if not in Part 6, /StructTreeRoot, /Metadata, /AF, etc.).
	var part9NewNums []int
	var outlineNewNums []int
	if !useOutlinesOnOpen && len(outlineOldNums) > 0 {
		for _, oldNum := range outlineOldNums {
			if !firstPageGroupOldSet[oldNum] {
				if _, exists := oldToNew[oldNum]; !exists {
					n := assign(oldNum)
					part9NewNums = append(part9NewNums, n)
					outlineNewNums = append(outlineNewNums, n)
				}
			}
		}
	}
	visitedAll := make(map[int]bool)
	restQueue := []any{Ref{Num: rootRef.Num}}
	if infoOldNum > 0 {
		restQueue = append(restQueue, Ref{Num: infoOldNum})
	}
	for len(restQueue) > 0 {
		cur := restQueue[0]
		restQueue = restQueue[1:]
		if cur == nil {
			continue
		}
		switch t := cur.(type) {
		case Ref:
			if t.Num <= 0 || visitedAll[t.Num] {
				continue
			}
			visitedAll[t.Num] = true
			obj, err := getObj(t.Num)
			if err != nil || obj == nil {
				continue
			}
			if !firstPageGroupOldSet[t.Num] {
				if _, exists := oldToNew[t.Num]; !exists {
					part9NewNums = append(part9NewNums, assign(t.Num))
				}
			}
			restQueue = append(restQueue, obj)
		case Dict:
			for _, k := range sortedKeys(t) {
				restQueue = append(restQueue, t[k])
			}
		case Array:
			for _, elem := range t {
				restQueue = append(restQueue, elem)
			}
		case *rawStream:
			for _, k := range sortedKeys(t.dict) {
				if k == "Length" {
					continue
				}
				restQueue = append(restQueue, t.dict[k])
			}
		}
	}

	// First-page group receives contiguous object numbers M..Size-1 so Part 3
	// xref is a single subsection "M (Size-M)" and Part 11 main xref is a
	// single subsection "0 M" (ISO 32000-1 §F.2.4, §F.2.10).
	firstPageStartObj := nextNum // M (1 when Parts 7–9 are empty)
	linObjNum := nextNum
	nextNum++
	catObjNum := nextNum
	nextNum++
	oldToNew[rootRef.Num] = catObjNum
	newToOld[catObjNum] = rootRef.Num

	// Part 4 (continued): document-open objects follow the catalog.
	part4NewNums := make([]int, 0, len(part4OldNums))
	for _, oldNum := range part4OldNums {
		part4NewNums = append(part4NewNums, assign(oldNum))
	}

	// Part 6: Page 0 dict + all Page 0 dependencies (+ Outlines when /PageMode /UseOutlines).
	part6NewNums := make([]int, 0, len(part6OldNums))
	for _, oldNum := range part6OldNums {
		part6NewNums = append(part6NewNums, assign(oldNum))
	}
	firstPageObjNum := oldToNew[pageOldNums[0]]
	pageNewBlocks[0] = part6NewNums
	if useOutlinesOnOpen && len(outlineOldNums) > 0 {
		for _, oldNum := range outlineOldNums {
			if n, ok := oldToNew[oldNum]; ok {
				outlineNewNums = append(outlineNewNums, n)
			}
		}
	}

	// Part 5: Primary Hint Stream object number (placed right after Part 6).
	hintObjNum := nextNum
	nextNum++
	totalObjs := nextNum - 1

	// Build Shared Object index table (Part 6 objects first, then Part 8 objects).
	// Every object in Part 6 or Part 8 is a 1-object shared group.
	sharedNewNums := make([]int, 0, len(part6NewNums)+len(part8NewNums))
	sharedNewNums = append(sharedNewNums, part6NewNums...)
	sharedNewNums = append(sharedNewNums, part8NewNums...)
	sharedIdxByNew := make(map[int]int, len(sharedNewNums))
	for idx, n := range sharedNewNums {
		sharedIdxByNew[n] = idx
	}

	// Compute shared object references for pages 1..N-1 (Page 0 MUST have 0).
	pageSharedIDs := make([][]int, numPages)
	for p := 1; p < numPages; p++ {
		seenSH := make(map[int]bool)
		var ids []int
		for _, oldNum := range pageDeps[p] {
			if newNum, ok := oldToNew[oldNum]; ok {
				if sid, isShared := sharedIdxByNew[newNum]; isShared && !seenSH[sid] {
					seenSH[sid] = true
					ids = append(ids, sid)
				}
			}
		}
		sort.Ints(ids)
		pageSharedIDs[p] = ids
	}

	// Serialize every indirect object (except LinDict and Hint Stream)
	// once into exact byte slices with remapped references.
	objBytes := make([][]byte, totalObjs+1)
	wCtx := &writeCtx{refsAreLiteral: true, exactReals: true}
	for newNum := 1; newNum <= totalObjs; newNum++ {
		if newNum == linObjNum || newNum == hintObjNum {
			continue
		}
		oldNum, ok := newToOld[newNum]
		if !ok {
			continue
		}
		rawObj, err := getObj(oldNum)
		if err != nil {
			return nil, fmt.Errorf("gopdf: linearize: reading object %d: %w", oldNum, err)
		}
		remapped := linRemapRefs(rawObj, oldToNew, 0)
		objBytes[newNum] = linSerializeObject(newNum, remapped, wCtx)
	}

	// Determine PDF version header (preserve source version; default 1.7).
	version := "1.7"
	if maj, min, verStr, ok := pdfEffectiveVersion(r); ok {
		if maj > 1 || min >= 4 {
			version = verStr
		} else {
			version = "1.4"
		}
	}
	headerBytes := []byte(fmt.Sprintf("%%PDF-%s\n%%\xe2\xe3\xcf\xd3\n", version))

	// Determine trailer /ID (preserve original 2-element ID when valid, else derive
	// deterministic 16-byte SHA-256 ID).
	idA, idB := linExtractOrDeriveID(r, pdfBytes)

	infoNewNum := 0
	if infoOldNum > 0 {
		infoNewNum = oldToNew[infoOldNum]
	}

	// Fixed-width formatters guarantee exact byte-length stability across passes.
	formatLinDict := func(fileLen, hOff, hLen, firstPageObj, endFirstPage, nPages, mainT int64) []byte {
		return []byte(fmt.Sprintf(
			"%d 0 obj\n<< /Linearized 1 /L %10d /H [%10d %10d] /O %10d /E %10d /N %10d /T %10d >>\nendobj\n",
			linObjNum, fileLen, hOff, hLen, firstPageObj, endFirstPage, nPages, mainT,
		))
	}

	formatFirstXRefAndTrailer := func(offs []int64, prevXref int64) []byte {
		var b bytes.Buffer
		fmt.Fprintf(&b, "xref\n%d %d\n", firstPageStartObj, totalObjs-firstPageStartObj+1)
		for n := firstPageStartObj; n <= totalObjs; n++ {
			off := int64(0)
			if n < len(offs) {
				off = offs[n]
			}
			fmt.Fprintf(&b, "%010d 00000 n \n", off)
		}
		fmt.Fprintf(&b, "trailer\n<< /Size %d /Root %d 0 R", totalObjs+1, catObjNum)
		if infoNewNum > 0 {
			fmt.Fprintf(&b, " /Info %d 0 R", infoNewNum)
		}
		fmt.Fprintf(&b, " /ID [<%X> <%X>] /Prev %10d >>\nstartxref\n0\n%%%%EOF\n", idA, idB, prevXref)
		return b.Bytes()
	}

	// Pass 1: compute exact byte offsets for Header, LinDict, FirstXRef, Part 4,
	// Part 6, and Part 5 (Primary Hint Stream). Because Part 5 sits immediately
	// after Part 6, neither firstPageOffset nor the adjusted firstSharedOffset
	// depends on hintLen, guaranteeing exact single-step convergence!
	offs := make([]int64, totalObjs+1)
	cursor := int64(len(headerBytes))
	offs[linObjNum] = cursor
	linPlaceholder := formatLinDict(0, 0, 0, int64(firstPageObjNum), 0, int64(numPages), 0)
	cursor += int64(len(linPlaceholder))

	firstXrefOff := cursor
	firstXrefPlaceholder := formatFirstXRefAndTrailer(offs, 0)
	cursor += int64(len(firstXrefPlaceholder))

	// Part 4: Catalog (Object 2).
	offs[catObjNum] = cursor
	cursor += int64(len(objBytes[catObjNum]))
	for _, n := range part4NewNums {
		offs[n] = cursor
		cursor += int64(len(objBytes[n]))
	}

	// Part 6: First page (Page 0) + all Page 0 dependencies.
	for _, n := range part6NewNums {
		offs[n] = cursor
		cursor += int64(len(objBytes[n]))
	}
	endOfFirstPageOff := cursor

	// Part 5: Primary Hint Stream starts at endOfFirstPageOff.
	hintOff := endOfFirstPageOff
	offs[hintObjNum] = hintOff

	// Precompute Part 7 and Part 8 byte lengths so we can compute exact adjusted
	// offsets for Part 8 and (when in Part 9) Outlines without depending on hintLen.
	var part7Bytes, part8Bytes int64
	for p := 1; p < numPages; p++ {
		for _, n := range pageNewBlocks[p] {
			part7Bytes += int64(len(objBytes[n]))
		}
	}
	for _, n := range part8NewNums {
		part8Bytes += int64(len(objBytes[n]))
	}

	// Compute per-page lengths, content offsets/lengths, and group lengths for
	// the Page Offset and Shared Object Hint Tables.
	pageLens := make([]int64, numPages)
	contentOffs := make([]int64, numPages)
	contentLens := make([]int64, numPages)

	for p := 0; p < numPages; p++ {
		block := pageNewBlocks[p]
		blockSet := make(map[int]int64, len(block))
		var rel int64
		for _, n := range block {
			blockSet[n] = rel
			rel += int64(len(objBytes[n]))
		}
		pageLens[p] = rel

		// Compute content stream span relative to page start if all /Contents
		// streams live inside this page's own block; otherwise use full-page span
		// (ISO 32000-1 §F.3.2).
		minC := int64(-1)
		maxCEnd := int64(-1)
		allInBlock := len(pageContentNums[p]) > 0
		for _, cOld := range pageContentNums[p] {
			cNew, ok := oldToNew[cOld]
			if !ok {
				allInBlock = false
				break
			}
			rOff, inBlk := blockSet[cNew]
			if !inBlk {
				allInBlock = false
				break
			}
			cEnd := rOff + int64(len(objBytes[cNew]))
			if minC < 0 || rOff < minC {
				minC = rOff
			}
			if cEnd > maxCEnd {
				maxCEnd = cEnd
			}
		}
		if allInBlock && minC >= 0 && maxCEnd > minC {
			contentOffs[p] = minC
			contentLens[p] = maxCEnd - minC
		} else {
			contentOffs[p] = 0
			contentLens[p] = pageLens[p]
		}
	}

	groupLens := make([]int64, len(sharedNewNums))
	for i, n := range sharedNewNums {
		groupLens[i] = int64(len(objBytes[n]))
	}

	firstSharedObj := uint32(0)
	firstSharedOffAdj := uint32(0)
	if len(part8NewNums) > 0 {
		var err error
		firstSharedObj, err = checkHintUint32("firstSharedObj", int64(part8NewNums[0]))
		if err != nil {
			return nil, err
		}
		// Per ISO 32000-1 §F.3.1, offsets >= hintOff subtract hintLen:
		// (hintOff + hintLen + part7Bytes) - hintLen == hintOff + part7Bytes.
		firstSharedOffAdj, err = checkHintUint32("firstSharedOffAdj", hintOff+part7Bytes)
		if err != nil {
			return nil, err
		}
	}

	var outlineHint *linGenericHint
	if len(outlineNewNums) > 0 {
		var outBytes int64
		for _, n := range outlineNewNums {
			outBytes += int64(len(objBytes[n]))
		}
		firstOutObj := outlineNewNums[0]
		var firstOutOffRaw int64
		if useOutlinesOnOpen {
			firstOutOffRaw = offs[firstOutObj]
		} else {
			// Outlines start at the beginning of Part 9: actual offset is
			// hintOff + hintLen + part7Bytes + part8Bytes, so adjusted offset
			// (subtracting hintLen per ISO 32000-1 §F.3.1) is hintOff + part7Bytes + part8Bytes.
			firstOutOffRaw = hintOff + part7Bytes + part8Bytes
		}
		outObjU32, err := checkHintUint32("outlineFirstObj", int64(firstOutObj))
		if err != nil {
			return nil, err
		}
		outOffU32, err := checkHintUint32("outlineFirstOffAdj", firstOutOffRaw)
		if err != nil {
			return nil, err
		}
		outNObjsU32, err := checkHintUint32("outlineNObjs", int64(len(outlineNewNums)))
		if err != nil {
			return nil, err
		}
		outLenU32, err := checkHintUint32("outlineGroupLen", outBytes)
		if err != nil {
			return nil, err
		}
		outlineHint = &linGenericHint{
			firstObj:    outObjU32,
			firstOffAdj: outOffU32,
			nObjs:       outNObjsU32,
			groupLen:    outLenU32,
		}
	}

	hintStreamData, sOffset, oOffset, err := buildLinearizationHintTables(
		offs[firstPageObjNum],
		pageNewBlocks,
		pageLens,
		contentOffs,
		contentLens,
		pageSharedIDs,
		firstSharedObj,
		firstSharedOffAdj,
		len(part6NewNums),
		groupLens,
		outlineHint,
	)
	if err != nil {
		return nil, err
	}
	hintObjBytes := buildHintStreamObject(hintObjNum, hintStreamData, sOffset, oOffset)
	hintLen := int64(len(hintObjBytes))

	// Now compute exact offsets for Parts 7, 8, and 9 after the hint stream.
	cursor = hintOff + hintLen
	for p := 1; p < numPages; p++ {
		for _, n := range pageNewBlocks[p] {
			offs[n] = cursor
			cursor += int64(len(objBytes[n]))
		}
	}
	for _, n := range part8NewNums {
		offs[n] = cursor
		cursor += int64(len(objBytes[n]))
	}
	for _, n := range part9NewNums {
		offs[n] = cursor
		cursor += int64(len(objBytes[n]))
	}

	// Part 11: Main Cross-Reference Table as a single contiguous subsection
	// "0 M" covering object 0 (free) + objects 1..M-1 (Parts 7, 8, 9), followed
	// by trailer, startxref <firstXrefOff>, %%EOF (ISO 32000-1 §F.2.10).
	mainXrefOff := cursor
	var mainTail bytes.Buffer
	mainHdr := fmt.Sprintf("xref\n0 %d\n", firstPageStartObj)
	// Per ISO 32000-1 Table F.1, /T is the offset of whitespace immediately
	// preceding the first entry (object 0) in the main cross-reference table.
	mainT := mainXrefOff + int64(len(mainHdr)) - 1
	mainTail.WriteString(mainHdr)
	mainTail.WriteString("0000000000 65535 f \n")
	for n := 1; n < firstPageStartObj; n++ {
		fmt.Fprintf(&mainTail, "%010d 00000 n \n", offs[n])
	}
	fmt.Fprintf(&mainTail, "trailer\n<< /Size %d >>\nstartxref\n%d\n%%%%EOF\n", totalObjs+1, firstXrefOff)
	mainTailBytes := mainTail.Bytes()

	exactFileLen := mainXrefOff + int64(len(mainTailBytes))
	if _, err := checkHintUint32("fileLength", exactFileLen); err != nil {
		return nil, err
	}

	// Pass 2: Assemble final linearized PDF with exact patched values.
	linDictFinal := formatLinDict(
		exactFileLen,
		hintOff,
		hintLen,
		int64(firstPageObjNum),
		endOfFirstPageOff,
		int64(numPages),
		mainT,
	)
	firstXrefFinal := formatFirstXRefAndTrailer(offs, mainXrefOff)
	if len(linDictFinal) != len(linPlaceholder) || len(firstXrefFinal) != len(firstXrefPlaceholder) {
		return nil, errors.New("gopdf: linearize: internal fixed-width placeholder size mismatch")
	}

	out := bytes.NewBuffer(make([]byte, 0, exactFileLen))
	out.Write(headerBytes)
	out.Write(linDictFinal)
	out.Write(firstXrefFinal)
	out.Write(objBytes[catObjNum])
	for _, n := range part4NewNums {
		out.Write(objBytes[n])
	}
	for _, n := range part6NewNums {
		out.Write(objBytes[n])
	}
	out.Write(hintObjBytes)
	for p := 1; p < numPages; p++ {
		for _, n := range pageNewBlocks[p] {
			out.Write(objBytes[n])
		}
	}
	for _, n := range part8NewNums {
		out.Write(objBytes[n])
	}
	for _, n := range part9NewNums {
		out.Write(objBytes[n])
	}
	out.Write(mainTailBytes)

	result := out.Bytes()
	if int64(len(result)) != exactFileLen {
		return nil, fmt.Errorf("gopdf: linearize: final length %d != expected %d", len(result), exactFileLen)
	}
	return result, nil
}

// --- Linearization hint table bit-packing (ISO 32000-1 Tables F.3 – F.6) ---

type linBitWriter struct {
	buf bytes.Buffer
	cur byte
	nb  uint
}

func (w *linBitWriter) writeUint32(v uint32) {
	w.align()
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	w.buf.Write(b[:])
}

func (w *linBitWriter) writeUint16(v uint16) {
	w.align()
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	w.buf.Write(b[:])
}

func (w *linBitWriter) putBits(val uint64, nbits int) {
	for i := nbits - 1; i >= 0; i-- {
		w.cur = (w.cur << 1) | byte((val>>uint(i))&1)
		w.nb++
		if w.nb == 8 {
			w.buf.WriteByte(w.cur)
			w.cur = 0
			w.nb = 0
		}
	}
}

func (w *linBitWriter) align() {
	if w.nb > 0 {
		w.buf.WriteByte(w.cur << (8 - w.nb))
		w.cur = 0
		w.nb = 0
	}
}

func linBitsNeeded(v uint64) int {
	bits := 0
	for v > 0 {
		bits++
		v >>= 1
	}
	return bits
}

func linMinMaxInt64(vals []int64) (minV, maxV int64) {
	if len(vals) == 0 {
		return 0, 0
	}
	minV, maxV = vals[0], vals[0]
	for _, v := range vals[1:] {
		if v < minV {
			minV = v
		}
		if v > maxV {
			maxV = v
		}
	}
	return minV, maxV
}

// linGenericHint describes a 16-byte generic/outline hint table (ISO 32000-1 Table F.8).
type linGenericHint struct {
	firstObj    uint32
	firstOffAdj uint32
	nObjs       uint32
	groupLen    uint32
}

func checkHintUint32(name string, v int64) (uint32, error) {
	if v < 0 || v > math.MaxUint32 {
		return 0, fmt.Errorf("gopdf: linearize: hint %s (%d) exceeds uint32 range", name, v)
	}
	return uint32(v), nil
}

func buildLinearizationHintTables(
	firstPageOffset int64,
	pageNewBlocks [][]int,
	pageLens []int64,
	contentOffs []int64,
	contentLens []int64,
	pageSharedIDs [][]int,
	firstSharedObj uint32,
	firstSharedOffAdj uint32,
	nSharedFirstPage int,
	groupLens []int64,
	outlineHint *linGenericHint,
) (rawHintData []byte, sharedTableOffset int, outlineTableOffset int, err error) {
	firstPageOffU32, err := checkHintUint32("firstPageOffset", firstPageOffset)
	if err != nil {
		return nil, 0, -1, err
	}
	numPages := len(pageNewBlocks)
	nObjs := make([]int64, numPages)
	for p, blk := range pageNewBlocks {
		nObjs[p] = int64(len(blk))
	}

	minNObj, maxNObj := linMinMaxInt64(nObjs)
	minNObjU32, err := checkHintUint32("minNObj", minNObj)
	if err != nil {
		return nil, 0, -1, err
	}
	if _, err := checkHintUint32("maxNObj", maxNObj); err != nil {
		return nil, 0, -1, err
	}
	nbDeltaNObj := linBitsNeeded(uint64(maxNObj - minNObj))

	minPLen, maxPLen := linMinMaxInt64(pageLens)
	minPLenU32, err := checkHintUint32("minPageLen", minPLen)
	if err != nil {
		return nil, 0, -1, err
	}
	if _, err := checkHintUint32("maxPageLen", maxPLen); err != nil {
		return nil, 0, -1, err
	}
	nbDeltaPLen := linBitsNeeded(uint64(maxPLen - minPLen))

	minCOff, maxCOff := linMinMaxInt64(contentOffs)
	minCOffU32, err := checkHintUint32("minContentOffset", minCOff)
	if err != nil {
		return nil, 0, -1, err
	}
	if _, err := checkHintUint32("maxContentOffset", maxCOff); err != nil {
		return nil, 0, -1, err
	}
	nbDeltaCOff := linBitsNeeded(uint64(maxCOff - minCOff))

	minCLen, maxCLen := linMinMaxInt64(contentLens)
	minCLenU32, err := checkHintUint32("minContentLen", minCLen)
	if err != nil {
		return nil, 0, -1, err
	}
	if _, err := checkHintUint32("maxContentLen", maxCLen); err != nil {
		return nil, 0, -1, err
	}
	nbDeltaCLen := linBitsNeeded(uint64(maxCLen - minCLen))

	maxNShared := 0
	for _, sids := range pageSharedIDs {
		if len(sids) > maxNShared {
			maxNShared = len(sids)
		}
	}
	nbNShared := linBitsNeeded(uint64(maxNShared))

	nSharedTotal := len(groupLens)
	nSharedFirstU32, err := checkHintUint32("nSharedFirstPage", int64(nSharedFirstPage))
	if err != nil {
		return nil, 0, -1, err
	}
	nSharedTotalU32, err := checkHintUint32("nSharedTotal", int64(nSharedTotal))
	if err != nil {
		return nil, 0, -1, err
	}
	nbSharedID := 0
	if nSharedTotal > 1 {
		nbSharedID = linBitsNeeded(uint64(nSharedTotal - 1))
	} else if nSharedTotal == 1 {
		nbSharedID = 1
	}

	var bw linBitWriter

	// Table F.3 — Page Offset Hint Table Header (36 bytes).
	bw.writeUint32(minNObjU32)          // Item 1: least objects in a page
	bw.writeUint32(firstPageOffU32)     // Item 2: location of first page object
	bw.writeUint16(uint16(nbDeltaNObj)) // Item 3: bits for delta objects per page
	bw.writeUint32(minPLenU32)          // Item 4: least length of a page
	bw.writeUint16(uint16(nbDeltaPLen)) // Item 5: bits for delta page length
	bw.writeUint32(minCOffU32)          // Item 6: least offset of content stream
	bw.writeUint16(uint16(nbDeltaCOff)) // Item 7: bits for delta content offset
	bw.writeUint32(minCLenU32)          // Item 8: least content stream length
	bw.writeUint16(uint16(nbDeltaCLen)) // Item 9: bits for delta content length
	bw.writeUint16(uint16(nbNShared))   // Item 10: bits for number of shared refs
	bw.writeUint16(uint16(nbSharedID))  // Item 11: bits for greatest shared ID
	bw.writeUint16(0)                   // Item 12: bits for numerator (0)
	bw.writeUint16(4)                   // Item 13: denominator (4)

	// Table F.4 — Page Offset Hint Table Per-Page Entries (each array byte-aligned).
	if nbDeltaNObj > 0 {
		for _, n := range nObjs {
			bw.putBits(uint64(n-minNObj), nbDeltaNObj)
		}
		bw.align()
	}
	if nbDeltaPLen > 0 {
		for _, l := range pageLens {
			bw.putBits(uint64(l-minPLen), nbDeltaPLen)
		}
		bw.align()
	}
	if nbNShared > 0 {
		for _, sids := range pageSharedIDs {
			bw.putBits(uint64(len(sids)), nbNShared)
		}
		bw.align()
		if nbSharedID > 0 {
			for _, sids := range pageSharedIDs {
				for _, sid := range sids {
					bw.putBits(uint64(sid), nbSharedID)
				}
			}
			bw.align()
		}
	}
	// Item 5 (shared numerators) has 0 bits per entry -> nothing to emit.
	if nbDeltaCOff > 0 {
		for _, co := range contentOffs {
			bw.putBits(uint64(co-minCOff), nbDeltaCOff)
		}
		bw.align()
	}
	if nbDeltaCLen > 0 {
		for _, cl := range contentLens {
			bw.putBits(uint64(cl-minCLen), nbDeltaCLen)
		}
		bw.align()
	}

	sharedTableOffset = bw.buf.Len()

	// Table F.5 — Shared Object Hint Table Header (24 bytes).
	minGLen, maxGLen := linMinMaxInt64(groupLens)
	minGLenU32, err := checkHintUint32("minGroupLen", minGLen)
	if err != nil {
		return nil, 0, -1, err
	}
	if _, err := checkHintUint32("maxGroupLen", maxGLen); err != nil {
		return nil, 0, -1, err
	}
	nbDeltaGLen := linBitsNeeded(uint64(maxGLen - minGLen))

	bw.writeUint32(firstSharedObj)      // Item 1: first shared object number in Part 8
	bw.writeUint32(firstSharedOffAdj)   // Item 2: adjusted offset of first shared object in Part 8
	bw.writeUint32(nSharedFirstU32)     // Item 3: number of shared entries for first page
	bw.writeUint32(nSharedTotalU32)     // Item 4: total number of shared object entries
	bw.writeUint16(0)                   // Item 5: bits for objects per group (0 => 1 obj/group)
	bw.writeUint32(minGLenU32)          // Item 6: least length of a shared object group
	bw.writeUint16(uint16(nbDeltaGLen)) // Item 7: bits for delta group length

	// Table F.6 — Shared Object Hint Table Per-Group Entries.
	if nbDeltaGLen > 0 {
		for _, gl := range groupLens {
			bw.putBits(uint64(gl-minGLen), nbDeltaGLen)
		}
		bw.align()
	}
	// Item 2: 1-bit MD5 signature presence flags (all 0).
	for range groupLens {
		bw.putBits(0, 1)
	}
	bw.align()

	outlineTableOffset = -1
	if outlineHint != nil {
		outlineTableOffset = bw.buf.Len()
		bw.writeUint32(outlineHint.firstObj)
		bw.writeUint32(outlineHint.firstOffAdj)
		bw.writeUint32(outlineHint.nObjs)
		bw.writeUint32(outlineHint.groupLen)
	}

	return bw.buf.Bytes(), sharedTableOffset, outlineTableOffset, nil
}

func buildHintStreamObject(objNum int, raw []byte, sOffset, oOffset int) []byte {
	data := raw
	filter := ""
	if comp, err := flateCompress(raw); err == nil && len(comp) < len(raw) {
		data = comp
		filter = "/Filter /FlateDecode "
	}
	outlineEntry := ""
	if oOffset >= 0 {
		outlineEntry = fmt.Sprintf("/O %d ", oOffset)
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "%d 0 obj\n<< /Type /Hint %s%s/S %d /Length %d >>\nstream\n",
		objNum, filter, outlineEntry, sOffset, len(data))
	b.Write(data)
	b.WriteString("\nendstream\nendobj\n")
	return b.Bytes()
}

// --- Object graph helpers for LinearizePDF ---

func linInheritedRaw(r *Reader, page Dict, key Name) (any, bool) {
	cur := page
	for depth := 0; depth < 64 && cur != nil; depth++ {
		if v, ok := cur[key]; ok {
			return v, true
		}
		parent, ok := r.resolve(cur["Parent"]).(Dict)
		if !ok {
			break
		}
		cur = parent
	}
	return nil, false
}

func linCollectPagesTree(r *Reader, node any, out map[int]bool, depth int) {
	if depth > 64 || node == nil {
		return
	}
	if ref, ok := node.(Ref); ok && ref.Num > 0 {
		if out[ref.Num] {
			return
		}
		d, ok := r.resolve(ref).(Dict)
		if !ok {
			return
		}
		if r.resolve(d["Type"]) == Name("Page") {
			return
		}
		out[ref.Num] = true
		if kids, ok := r.resolve(d["Kids"]).(Array); ok {
			for _, kid := range kids {
				linCollectPagesTree(r, kid, out, depth+1)
			}
		}
	}
}

func linIsStopObject(r *Reader, obj any) bool {
	d, ok := obj.(Dict)
	if !ok {
		return false
	}
	typ, ok := r.resolve(d["Type"]).(Name)
	if !ok {
		return false
	}
	switch typ {
	case "Catalog", "Pages", "Page", "StructTreeRoot", "StructElem", "Outlines", "ObjStm", "XRef":
		return true
	}
	return false
}

func linRemapRefs(v any, oldToNew map[int]int, depth int) any {
	if depth > 128 || v == nil {
		return v
	}
	switch t := v.(type) {
	case Ref:
		if newNum, ok := oldToNew[t.Num]; ok && newNum > 0 {
			return Ref{Num: newNum, Gen: 0}
		}
		return nil
	case Dict:
		out := make(Dict, len(t))
		for k, e := range t {
			out[k] = linRemapRefs(e, oldToNew, depth+1)
		}
		return out
	case Array:
		out := make(Array, len(t))
		for i, e := range t {
			out[i] = linRemapRefs(e, oldToNew, depth+1)
		}
		return out
	case *rawStream:
		dict := make(Dict, len(t.dict))
		for k, e := range t.dict {
			if k == "Length" {
				continue
			}
			dict[k] = linRemapRefs(e, oldToNew, depth+1)
		}
		return &rawStream{dict: dict, data: t.data}
	case String:
		return String(append([]byte(nil), t...))
	default:
		return v
	}
}

func linSerializeObject(num int, v any, ctx *writeCtx) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%d 0 obj\n", num)
	if rs, ok := v.(*rawStream); ok {
		b.WriteString("<<")
		for _, k := range sortedKeys(rs.dict) {
			if k == "Length" {
				continue
			}
			b.WriteByte(' ')
			writeName(&b, k)
			b.WriteByte(' ')
			writeValue(&b, rs.dict[k], ctx)
		}
		fmt.Fprintf(&b, " /Length %d >>\nstream\n", len(rs.data))
		b.Write(rs.data)
		b.WriteString("\nendstream\nendobj\n")
		return b.Bytes()
	}
	writeValue(&b, v, ctx)
	b.WriteString("\nendobj\n")
	return b.Bytes()
}

func linExtractOrDeriveID(r *Reader, pdfBytes []byte) ([]byte, []byte) {
	if arr, ok := r.resolve(r.trailer["ID"]).(Array); ok && len(arr) >= 2 {
		s0, ok0 := r.resolve(arr[0]).(String)
		s1, ok1 := r.resolve(arr[1]).(String)
		if ok0 && ok1 && len(s0) > 0 && len(s1) > 0 {
			return append([]byte(nil), s0...), append([]byte(nil), s1...)
		}
	}
	sum := sha256.Sum256(pdfBytes)
	id := append([]byte(nil), sum[:16]...)
	return id, id
}
