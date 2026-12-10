package gopdf

import (
	"bytes"
	"errors"
	"sort"
)

// Recovering a damaged cross-reference table.
//
// Real files get their offsets wrong: a producer miscounts a header, a
// transfer rewrites line endings, bytes are prepended in front of the
// header. Every serious reader answers the same way — ignore the table and
// find the objects by scanning — and so does this one. Recovery only runs
// once the ordinary path has failed or been caught lying, so a healthy
// file never pays for it.

// patchXref checks every offset the table gives against the bytes it
// points at, and corrects the ones that are wrong from a scan of the
// file. Correcting entries individually keeps whatever the table got
// right, which matters: a scan can be fooled by bytes inside a stream
// that happen to read as an object header, so it is used only where the
// table has already been shown to be wrong.
//
// It reports whether anything had to be corrected.
func (r *Reader) patchXref() bool {
	var bad []int
	for num, e := range r.xref {
		if e.inObjStm || e.offset < 0 {
			continue
		}
		if !r.objectHeaderAt(e.offset, num) {
			bad = append(bad, num)
		}
	}
	if len(bad) == 0 {
		return false
	}
	found := r.scanObjects()
	for _, num := range bad {
		if s, ok := found[num]; ok {
			r.xref[num] = xrefEntry{offset: s.offset, gen: s.gen}
		} else {
			// Nothing of that number is in the file; it reads as null.
			r.xref[num] = xrefEntry{offset: -1}
		}
	}
	// An object the table never mentioned is still worth having, so long
	// as it does not displace one the table located correctly.
	for num, s := range found {
		if _, ok := r.xref[num]; !ok {
			r.xref[num] = xrefEntry{offset: s.offset, gen: s.gen}
		}
	}
	return true
}

// objectHeaderAt reports whether "num gen obj" starts at off.
func (r *Reader) objectHeaderAt(off int64, num int) bool {
	if off < 0 || off >= int64(len(r.data)) {
		return false
	}
	p := &parser{data: r.data, pos: int(off)}
	got, err := p.expectInt()
	if err != nil || int(got) != num {
		return false
	}
	if _, err := p.expectInt(); err != nil {
		return false
	}
	return p.expectKeyword("obj") == nil
}

// reconstructXref rebuilds the cross-reference table by scanning the file
// for object headers. Later definitions win, which is what an incremental
// update means. Objects held in object streams are recovered by expanding
// every /ObjStm the scan turns up.
func (r *Reader) reconstructXref() error {
	return r.reconstructXrefWithPassword("")
}

func (r *Reader) reconstructXrefWithPassword(password string) error {
	found := r.scanObjects()
	if len(found) == 0 {
		return errors.New("gopdf: no objects found while repairing the file")
	}

	r.xref = make(map[int]xrefEntry, len(found))
	for num, s := range found {
		r.xref[num] = xrefEntry{offset: s.offset, gen: s.gen}
	}
	r.cache = make(map[int]any)
	r.objStms = make(map[int]*objStm)

	// Recover the trailer (including /Encrypt, /ID, and /Root from classic
	// trailers or /XRef streams) and initialize decryption BEFORE expanding
	// /ObjStm containers so encrypted /ObjStm streams can be decrypted.
	r.recoverTrailer()
	if r.trailer["Encrypt"] != nil {
		if err := r.initCrypt(password); err != nil {
			return err
		}
	}

	// Object streams hide their contents from the scan, so expand them in
	// deterministic ascending offset order so newer /ObjStm definitions
	// overwrite older ones (matching incremental updates).
	var objStmNums []int
	for num := range found {
		if r.objectIsType(num, "ObjStm") {
			objStmNums = append(objStmNums, num)
		}
	}
	sort.Slice(objStmNums, func(i, j int) bool {
		oi, oj := r.xref[objStmNums[i]].offset, r.xref[objStmNums[j]].offset
		if oi != oj {
			return oi < oj
		}
		return objStmNums[i] < objStmNums[j]
	})
	for _, num := range objStmNums {
		stm, err := r.loadObjStm(num)
		if err != nil {
			continue // a broken container costs only the objects inside it
		}
		for idx, inner := range stm.byIndexNum {
			if inner <= 0 || idx >= len(stm.byIndexOff) || stm.byIndexOff[idx] < 0 {
				continue
			}
			// A directly-defined object outranks one in a stream, since
			// the scan only finds definitions the file really contains.
			if _, ok := found[inner]; !ok {
				r.xref[inner] = xrefEntry{inObjStm: true, stmNum: num, stmIdx: idx}
			}
		}
	}

	// If no trailer or direct catalog was found, search recovered /ObjStm
	// entries from newest to oldest for the document catalog.
	if r.trailer["Root"] == nil {
		for i := len(objStmNums) - 1; i >= 0 && r.trailer["Root"] == nil; i-- {
			stm := r.objStms[objStmNums[i]]
			if stm == nil {
				continue
			}
			for _, inner := range stm.byIndexNum {
				if inner <= 0 {
					continue
				}
				if d, ok := r.resolve(Ref{Num: inner}).(Dict); ok && d["Type"] == Name("Catalog") {
					r.trailer["Root"] = Ref{Num: inner}
					break
				}
			}
		}
	}
	if r.trailer["Root"] == nil {
		return errors.New("gopdf: no document catalog found while repairing the file")
	}
	return nil
}

type scannedObj struct {
	offset int64
	gen    int
}

// scanObjects finds every "N G obj" header in the file and maps the
// object number to its offset and generation number. A later definition
// wins, which is what an incremental update means.
func (r *Reader) scanObjects() map[int]scannedObj {
	found := make(map[int]scannedObj)
	for pos := 0; pos < len(r.data); {
		i := bytes.Index(r.data[pos:], []byte("obj"))
		if i < 0 {
			break
		}
		at := pos + i
		pos = at + 3
		if num, gen, off, ok := objectHeaderBefore(r.data, at); ok {
			found[num] = scannedObj{offset: off, gen: gen}
		}
	}
	return found
}

// objectHeaderBefore reads the "N G" preceding an "obj" keyword at at,
// returning the object number, generation number, and the offset the header starts at.
func objectHeaderBefore(data []byte, at int) (num int, gen int, off int64, ok bool) {
	// Only whitespace may separate the generation number from "obj".
	i := at - 1
	if i < 0 || !isWS(data[i]) {
		return 0, 0, 0, false
	}
	for i >= 0 && isWS(data[i]) {
		i--
	}
	genEnd := i + 1
	for i >= 0 && data[i] >= '0' && data[i] <= '9' {
		i--
	}
	genStart := i + 1
	if genStart == genEnd {
		return 0, 0, 0, false
	}
	g := 0
	for _, c := range data[genStart:genEnd] {
		g = g*10 + int(c-'0')
		if g > 65535 {
			return 0, 0, 0, false
		}
	}
	if i < 0 || !isWS(data[i]) {
		return 0, 0, 0, false
	}
	for i >= 0 && isWS(data[i]) {
		i--
	}
	numEnd := i + 1
	for i >= 0 && data[i] >= '0' && data[i] <= '9' {
		i--
	}
	numStart := i + 1
	if numStart == numEnd {
		return 0, 0, 0, false
	}
	// The number must start a token, not end a longer one.
	if numStart > 0 && !isWS(data[numStart-1]) && !isDelim(data[numStart-1]) {
		return 0, 0, 0, false
	}
	n := 0
	for _, c := range data[numStart:numEnd] {
		n = n*10 + int(c-'0')
		if n > maxObjects {
			return 0, 0, 0, false
		}
	}
	if n <= 0 {
		return 0, 0, 0, false
	}
	return n, g, int64(numStart), true
}

// objectIsType reports whether an object is a dictionary or stream with
// the given /Type, without disturbing the object cache.
func (r *Reader) objectIsType(num int, want Name) bool {
	e, ok := r.xref[num]
	if !ok || e.inObjStm || e.offset < 0 {
		return false
	}
	// Look only at the object's opening bytes: parsing every object in a
	// damaged file just to find the streams is needless work.
	end := e.offset + 512
	if end > int64(len(r.data)) {
		end = int64(len(r.data))
	}
	window := r.data[e.offset:end]
	// The window ends where the object does: what follows "endobj" is
	// the next object, and a stream's data is no dictionary. Read on,
	// the pages written before a catalog were each taken for it.
	for _, stop := range [][]byte{[]byte("endobj"), []byte("stream\r"), []byte("stream\n")} {
		if k := bytes.Index(window, stop); k >= 0 {
			window = window[:k]
		}
	}
	if !bytes.Contains(window, []byte("/Type")) {
		return false
	}
	i := bytes.Index(window, []byte("/"+want))
	if i < 0 {
		return false
	}
	// Reject a longer name that merely starts the same way.
	after := i + 1 + len(want)
	return after >= len(window) || isWS(window[after]) || isDelim(window[after])
}

// recoverTrailer finds the document catalog and the encryption
// dictionary. It prefers what a trailer says, and falls back to looking
// for the catalog among the objects the scan found.
func (r *Reader) recoverTrailer() {
	// Later trailers describe the newer state, so search backwards. A
	// trailer's dictionary ends before the next "trailer" keyword, so each
	// is parsed only up to there: parsing on to the end of the file from
	// every occurrence was quadratic in a file of "trailer(" repeated.
	for pos := len(r.data); pos > 0; {
		i := bytes.LastIndex(r.data[:pos], []byte("trailer"))
		if i < 0 {
			break
		}
		end := pos
		pos = i
		p := &parser{data: r.data[:end], pos: i + len("trailer"), r: r}
		d, err := p.next()
		if t, ok := d.(Dict); ok && err == nil {
			r.mergeTrailer(t)
		}
	}
	// A cross-reference stream carries the same entries in its own
	// dictionary, and a repaired file may have no trailer keyword at all.
	if r.trailer["Root"] == nil || r.trailer["Encrypt"] == nil {
		for _, num := range r.newestFirst() {
			if !r.objectIsType(num, "XRef") {
				continue
			}
			if s, ok := r.resolve(r.refFor(num)).(*rawStream); ok {
				r.mergeTrailer(s.dict)
			}
		}
	}
	if r.trailer["Root"] == nil {
		for _, num := range r.newestFirst() {
			if r.objectIsType(num, "Catalog") {
				r.trailer["Root"] = r.refFor(num)
				break
			}
		}
	}
}

// newestFirst returns the numbers of the objects the scan found, the
// one written last first: a file updated in place carries its newer
// catalog and cross-reference further on. A choice made in the order
// of a map was another one at every opening, and the same damaged file
// opened or was refused by chance.
func (r *Reader) newestFirst() []int {
	nums := make([]int, 0, len(r.xref))
	for num := range r.xref {
		nums = append(nums, num)
	}
	sort.Slice(nums, func(i, j int) bool {
		oi, oj := r.xref[nums[i]].offset, r.xref[nums[j]].offset
		if oi != oj {
			return oi > oj
		}
		return nums[i] > nums[j]
	})
	return nums
}

func (r *Reader) mergeTrailer(t Dict) {
	for _, k := range []Name{"Root", "Encrypt", "Info", "ID", "Size"} {
		if v, ok := t[k]; ok && r.trailer[k] == nil {
			r.trailer[k] = v
		}
	}
}
