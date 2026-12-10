package gopdf

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"unicode/utf16"
)

// Reader provides read access to an existing PDF file: page inspection,
// text extraction, and importing pages into a Document.
//
// A Reader is not safe for concurrent use.
type Reader struct {
	// ctx, when set, stops the passes that read the document page by
	// page (text extraction, updating, redaction, rewriting) once it is
	// cancelled. The converter sets it; see readerCtxErr.
	ctx context.Context

	data    []byte
	src     io.ReaderAt // non-nil for lazy streaming readers (NewReaderFrom / OpenStreaming)
	srcSize int64
	closer  io.Closer
	xref    map[int]xrefEntry
	trailer Dict
	cache   map[int]any
	loading map[int]bool
	objStms map[int]*objStm
	pages   []pageInfo

	// Set for encrypted files. encryptNum is the object number of the
	// /Encrypt dictionary, whose own strings are never encrypted.
	crypt      *stdCrypt
	encryptNum int
	pubCert    *x509.Certificate
	pubKeyDec  crypto.PrivateKey

	// startXref is the offset of the most recent cross-reference section
	// and xrefIsStream records its form, so an incremental update can
	// chain onto it in the same style.
	startXref    int64
	xrefIsStream bool

	// pageRefs holds each page's object number, in page order.
	pageRefs []int

	// repaired records that the file's cross-reference table was unusable
	// and the objects were found by scanning instead.
	repaired bool

	// doNames remembers which names each content stream passes to Do,
	// by object number, so PageForms decodes a stream shared by many
	// pages once.
	doNames map[int]doNames
}

// maxObjectNumber returns the highest object number the file defines.
func (r *Reader) maxObjectNumber() int {
	max := 0
	for num := range r.xref {
		if num > max {
			max = num
		}
	}
	if size, ok := toInt(r.resolve(r.trailer["Size"])); ok && size-1 > max {
		max = size - 1
	}
	return max
}

// pageObjectNumber returns the object number of a page, if the page is an
// indirect object (which it is in every real document).
func (r *Reader) pageObjectNumber(index int) (int, bool) {
	if index < 0 || index >= len(r.pageRefs) || r.pageRefs[index] == 0 {
		return 0, false
	}
	return r.pageRefs[index], true
}

// xrefEntry locates one object: either a byte offset in the file, or a
// position inside an object stream. offset < 0 marks a freed object.
type xrefEntry struct {
	offset   int64
	gen      int
	inObjStm bool
	stmNum   int
	stmIdx   int
}

// objStm is a parsed /ObjStm container (ISO 32000-1 §7.5.7).
type objStm struct {
	data       []byte
	first      int
	offsets    map[int]int // object number -> offset after first
	byIndexNum []int       // header entry index -> object number
	byIndexOff []int       // header entry index -> offset after first
	extends    int         // optional /Extends object stream number (0 if none)
}

// pageInfo is one leaf of the page tree with inherited attributes applied.
type pageInfo struct {
	dict      Dict
	mediaBox  [4]float64
	cropBox   *[4]float64
	userUnit  float64
	resources any
	rotate    int
}

const (
	maxObjects        = 1 << 23
	maxObjStmPrealloc = 4096
	maxObjStmEntries  = 1 << 19
)

// Open reads a PDF file from disk. Encrypted files open when they have an
// empty user password; otherwise Open returns ErrPasswordRequired and the
// file must be opened with OpenPassword.
func Open(path string) (*Reader, error) {
	return OpenPassword(path, "")
}

// OpenPassword reads an encrypted PDF file from disk. Either the user or
// the owner password is accepted.
func OpenPassword(path, password string) (*Reader, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r, err := NewReaderPassword(data, password)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, path)
	}
	return r, nil
}

// NewReader parses a PDF file held in memory. The Reader keeps a reference
// to data; it must not be modified afterwards.
func NewReader(data []byte) (*Reader, error) {
	return NewReaderPassword(data, "")
}

// NewReaderPassword parses an encrypted PDF file held in memory. Either
// the user or the owner password is accepted.
func NewReaderPassword(data []byte, password string) (*Reader, error) {
	if !bytes.Contains(head(data, 1024), []byte("%PDF-")) {
		return nil, errors.New("gopdf: not a PDF file")
	}
	r := &Reader{
		data:    data,
		xref:    make(map[int]xrefEntry),
		trailer: make(Dict),
		cache:   make(map[int]any),
		loading: make(map[int]bool),
		objStms: make(map[int]*objStm),
	}
	if err := r.load(password); err != nil {
		return nil, err
	}
	return r, nil
}

// newReaderWithCrypt parses an encrypted PDF using a pre-constructed stdCrypt
// (used internally when linearizing a freshly serialized public-key PDF).
func newReaderWithCrypt(data []byte, crypt *stdCrypt) (*Reader, error) {
	if !bytes.Contains(head(data, 1024), []byte("%PDF-")) {
		return nil, errors.New("gopdf: not a PDF file")
	}
	r := &Reader{
		data:    data,
		xref:    make(map[int]xrefEntry),
		trailer: make(Dict),
		cache:   make(map[int]any),
		loading: make(map[int]bool),
		objStms: make(map[int]*objStm),
	}
	if err := r.parseXrefChain(); err != nil {
		return nil, err
	}
	if encRef, ok := r.trailer["Encrypt"].(Ref); ok {
		r.encryptNum = encRef.Num
	}
	r.crypt = crypt
	if err := r.loadPages(); err != nil {
		return nil, err
	}
	return r, nil
}

// load reads the cross-reference table and the page tree. A file whose
// table is missing, unparseable or simply wrong is repaired by scanning
// for the objects, which is the only way some real files can be read at
// all. The error reported on total failure is the first one, since it
// describes the file as its producer left it.
func (r *Reader) load(password string) error {
	err := r.parseXrefChain()
	if err == nil {
		if r.src == nil && r.patchXref() {
			r.repaired = true
		}
		err = r.finishLoad(password)
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrPasswordRequired) || errors.Is(err, ErrCertificateRequired) {
		return err // repairing cannot supply credentials
	}
	if rerr := r.repair(password); rerr != nil {
		if errors.Is(rerr, ErrPasswordRequired) || errors.Is(rerr, ErrCertificateRequired) {
			return rerr
		}
		return err
	}
	r.repaired = true
	return nil
}

// repair throws away what was read and rebuilds it from a scan.
func (r *Reader) repair(password string) error {
	if r.src != nil && r.data == nil {
		if _, err := r.materialize(); err != nil {
			return err
		}
	}
	r.xref = make(map[int]xrefEntry)
	r.trailer = make(Dict)
	r.cache = make(map[int]any)
	r.loading = make(map[int]bool)
	r.objStms = make(map[int]*objStm)
	r.crypt, r.encryptNum = nil, 0
	r.pages, r.pageRefs = nil, nil
	if err := r.reconstructXrefWithPassword(password); err != nil {
		return err
	}
	return r.finishLoad(password)
}

// initCrypt configures r.crypt from r.trailer["Encrypt"] if present and not
// yet initialized.
func (r *Reader) initCrypt(password string) error {
	if r.crypt != nil {
		return nil
	}
	if encRef := r.trailer["Encrypt"]; encRef != nil {
		if ref, ok := encRef.(Ref); ok {
			r.encryptNum = ref.Num
		}
		// Resolved while r.crypt is still nil, so the dictionary's own
		// strings are read (and cached) undecrypted, as required.
		encDict, ok := r.resolve(encRef).(Dict)
		if !ok {
			return errors.New("gopdf: malformed /Encrypt entry")
		}
		crypt, err := r.newStdCrypt(encDict, password)
		if err != nil {
			return err
		}
		r.crypt = crypt
		// Objects cached during setup were read without decryption.
		for num := range r.cache {
			if num != r.encryptNum {
				delete(r.cache, num)
			}
		}
		r.objStms = make(map[int]*objStm)
	}
	return nil
}

// finishLoad sets up decryption and walks the page tree.
func (r *Reader) finishLoad(password string) error {
	if err := r.initCrypt(password); err != nil {
		return err
	}
	return r.loadPages()
}

// IsEncrypted reports whether the source file was encrypted.
func (r *Reader) IsEncrypted() bool { return r.crypt != nil }

// Repaired reports whether the file's cross-reference table was missing
// or wrong, and the objects had to be found by scanning the file. Such a
// document reads normally, but it was damaged, and anything the scan
// could not reach is gone.
func (r *Reader) Repaired() bool { return r.repaired }

// Version returns the effective PDF version string (such as "1.4", "1.7", or
// "2.0"), honouring a catalog /Version entry when newer than the %PDF- header
// (ISO 32000-1 §7.5.2, §7.7.2).
func (r *Reader) Version() string {
	hdr := ""
	hdrBytes := r.headBytes(1024)
	if idx := bytes.Index(hdrBytes, []byte("%PDF-")); idx >= 0 {
		rest := hdrBytes[idx+5:]
		end := 0
		for end < len(rest) && end < 8 && (rest[end] >= '0' && rest[end] <= '9' || rest[end] == '.') {
			end++
		}
		hdr = string(rest[:end])
	}
	if cat := r.Catalog(); cat != nil {
		if v, ok := r.resolve(cat["Version"]).(Name); ok && len(v) > 0 {
			if string(v) > hdr {
				return string(v)
			}
		}
	}
	return hdr
}

func head(b []byte, n int) []byte {
	if len(b) < n {
		return b
	}
	return b[:n]
}

// NumPages returns the number of pages in the file.
func (r *Reader) NumPages() int {
	return len(r.pages)
}

// PageSize returns the display size of a page in points, accounting for
// the page's rotation.
func (r *Reader) PageSize(index int) (PageSize, error) {
	if index < 0 || index >= len(r.pages) {
		return PageSize{}, fmt.Errorf("gopdf: page %d out of range", index)
	}
	p := r.pages[index]
	w := p.mediaBox[2] - p.mediaBox[0]
	h := p.mediaBox[3] - p.mediaBox[1]
	if p.rotate == 90 || p.rotate == 270 {
		w, h = h, w
	}
	return PageSize{W: w, H: h}, nil
}

// Info returns the document metadata. When the trailer /Info dictionary omits
// document fields (as in PDF 2.0 / PDF/A-4), it falls back to XMP metadata.
func (r *Reader) Info() Info {
	info, _ := r.resolve(r.trailer["Info"]).(Dict)
	get := func(key Name) string {
		s, _ := r.resolve(info[key]).(String)
		return decodeTextString(s)
	}
	trapped := ""
	if tr, ok := r.resolve(info["Trapped"]).(Name); ok {
		trapped = string(tr)
	}
	out := Info{
		Title:    get("Title"),
		Author:   get("Author"),
		Subject:  get("Subject"),
		Keywords: get("Keywords"),
		Creator:  get("Creator"),
		Producer: get("Producer"),
		Trapped:  trapped,
	}
	if (out == Info{Trapped: trapped}) {
		if x := r.XMP(); len(x.Raw) > 0 {
			out = Info{
				Title:    x.Title,
				Author:   x.Author,
				Subject:  x.Subject,
				Keywords: x.Keywords,
				Creator:  x.Creator,
				Producer: x.Producer,
				Trapped:  trapped,
			}
		}
	}
	return out
}

// pdfDocEncoding maps non-ASCII/special byte codes of ISO 32000-1 Annex D.2
// (PDFDocEncoding) to Unicode. Entries that are 0 fall through to rune(b)
// (matching ASCII 0x00..0x7F and Latin-1 0xA1..0xFF).
var pdfDocEncoding = [256]rune{
	0x18: 0x02D8, // BREVE
	0x19: 0x02C7, // CARON
	0x1A: 0x02C6, // MODIFIER LETTER CIRCUMFLEX ACCENT
	0x1B: 0x02D9, // DOT ABOVE
	0x1C: 0x02DD, // DOUBLE ACUTE ACCENT
	0x1D: 0x02DB, // OGONEK
	0x1E: 0x02DA, // RING ABOVE
	0x1F: 0x02DC, // SMALL TILDE

	0x80: 0x2022, // BULLET
	0x81: 0x2020, // DAGGER
	0x82: 0x2021, // DOUBLE DAGGER
	0x83: 0x2026, // HORIZONTAL ELLIPSIS
	0x84: 0x2014, // EM DASH
	0x85: 0x2013, // EN DASH
	0x86: 0x0192, // LATIN SMALL LETTER F WITH HOOK
	0x87: 0x2044, // FRACTION SLASH
	0x88: 0x2039, // SINGLE LEFT-POINTING ANGLE QUOTATION MARK
	0x89: 0x203A, // SINGLE RIGHT-POINTING ANGLE QUOTATION MARK
	0x8A: 0x2212, // MINUS SIGN
	0x8B: 0x2030, // PER MILLE SIGN
	0x8C: 0x201E, // DOUBLE LOW-9 QUOTATION MARK
	0x8D: 0x201C, // LEFT DOUBLE QUOTATION MARK
	0x8E: 0x201D, // RIGHT DOUBLE QUOTATION MARK
	0x8F: 0x2018, // LEFT SINGLE QUOTATION MARK
	0x90: 0x2019, // RIGHT SINGLE QUOTATION MARK
	0x91: 0x201A, // SINGLE LOW-9 QUOTATION MARK
	0x92: 0x2122, // TRADE MARK SIGN
	0x93: 0xFB01, // LATIN SMALL LIGATURE FI
	0x94: 0xFB02, // LATIN SMALL LIGATURE FL
	0x95: 0x0141, // LATIN CAPITAL LETTER L WITH STROKE
	0x96: 0x0152, // LATIN CAPITAL LIGATURE OE
	0x97: 0x0160, // LATIN CAPITAL LETTER S WITH CARON
	0x98: 0x0178, // LATIN CAPITAL LETTER Y WITH DIAERESIS
	0x99: 0x017D, // LATIN CAPITAL LETTER Z WITH CARON
	0x9A: 0x0131, // LATIN SMALL LETTER DOTLESS I
	0x9B: 0x0142, // LATIN SMALL LETTER L WITH STROKE
	0x9C: 0x0153, // LATIN SMALL LIGATURE OE
	0x9D: 0x0161, // LATIN SMALL LETTER S WITH CARON
	0x9E: 0x017E, // LATIN SMALL LETTER Z WITH CARON
	0x9F: 0xFFFD, // undefined in PDFDocEncoding
	0xA0: 0x20AC, // EURO SIGN
}

// decodeTextString decodes a PDF text string: UTF-16BE when it carries a
// FE FF BOM, UTF-8 when it carries a PDF 2.0 EF BB BF BOM, otherwise
// PDFDocEncoding (ISO 32000-1 Annex D.2).
func decodeTextString(s String) string {
	if len(s) >= 2 && s[0] == 0xFE && s[1] == 0xFF {
		units := make([]uint16, 0, len(s)/2)
		for i := 2; i+1 < len(s); i += 2 {
			units = append(units, uint16(s[i])<<8|uint16(s[i+1]))
		}
		return string(utf16.Decode(units))
	}
	if len(s) >= 3 && s[0] == 0xEF && s[1] == 0xBB && s[2] == 0xBF {
		return string(s[3:])
	}
	runes := make([]rune, len(s))
	for i := 0; i < len(s); i++ {
		b := s[i]
		if r := pdfDocEncoding[b]; r != 0 {
			runes[i] = r
		} else {
			runes[i] = rune(b)
		}
	}
	return string(runes)
}

// --- xref parsing ---

func (r *Reader) parseXrefChain() error {
	off, err := r.findStartXref()
	if err != nil {
		return err
	}
	r.startXref = off
	visited := make(map[int64]bool)
	first := true
	for off >= 0 {
		if visited[off] || off >= r.fileSize() {
			break
		}
		visited[off] = true
		var trailer Dict
		var isTable bool
		if r.src != nil {
			probe, err := r.readAtRange(off, 32)
			if err != nil {
				return err
			}
			pp := &parser{data: probe, pos: 0, r: r}
			pp.skipWS()
			isTable = bytes.HasPrefix(probe[pp.pos:], []byte("xref"))
			if first {
				r.xrefIsStream = !isTable
				first = false
			}
			if isTable {
				trailer, err = r.parseClassicXrefStream(off)
			} else {
				trailer, err = r.parseXrefStreamAt(int(off))
			}
			if err != nil {
				return err
			}
		} else {
			p := &parser{data: r.data, pos: int(off), r: r}
			p.skipWS()
			isTable = bytes.HasPrefix(r.data[p.pos:], []byte("xref"))
			if first {
				r.xrefIsStream = !isTable
				first = false
			}
			if isTable {
				trailer, err = r.parseClassicXref(p)
			} else {
				trailer, err = r.parseXrefStreamAt(int(off))
			}
			if err != nil {
				return err
			}
		}
		for k, v := range trailer {
			if _, ok := r.trailer[k]; !ok {
				r.trailer[k] = v
			}
		}
		off = -1
		if prev, ok := toInt(trailer["Prev"]); ok {
			off = int64(prev)
		}
	}
	if r.trailer["Root"] == nil {
		return errors.New("gopdf: no document catalog found")
	}
	return nil
}

func (r *Reader) findStartXref() (int64, error) {
	tail := r.tailBytes(2048)
	i := bytes.LastIndex(tail, []byte("startxref"))
	if i < 0 {
		return 0, errors.New("gopdf: startxref not found")
	}
	p := &parser{data: tail, pos: i + len("startxref")}
	off, err := p.expectInt()
	if err != nil || off < 0 {
		return 0, errors.New("gopdf: invalid startxref")
	}
	return off, nil
}

// setEntry records an xref entry unless a newer table already defined it.
func (r *Reader) setEntry(num int, e xrefEntry) {
	if num < 0 || num > maxObjects {
		return
	}
	if _, ok := r.xref[num]; !ok {
		r.xref[num] = e
	}
}

func (r *Reader) parseClassicXref(p *parser) (Dict, error) {
	if err := p.expectKeyword("xref"); err != nil {
		return nil, err
	}
	for {
		p.skipWS()
		if bytes.HasPrefix(p.data[p.pos:], []byte("trailer")) {
			break
		}
		start, err := p.expectInt()
		if err != nil {
			return nil, errSyntax
		}
		count, err := p.expectInt()
		if err != nil || count < 0 || count > maxObjects {
			return nil, errSyntax
		}
		for i := int64(0); i < count; i++ {
			off, err := p.expectInt()
			if err != nil {
				return nil, errSyntax
			}
			gen, err := p.expectInt()
			if err != nil || gen < 0 || gen > 65535 {
				return nil, errSyntax
			}
			kind, err := p.next()
			if err != nil {
				return nil, errSyntax
			}
			switch kind {
			case opKeyword("n"):
				// Offset zero is where the header lives, so an in-use
				// entry pointing there names an object that does not
				// exist. Quartz writes these; they read as null.
				if off == 0 {
					off = -1
				}
				r.setEntry(int(start+i), xrefEntry{offset: off, gen: int(gen)})
			case opKeyword("f"):
				r.setEntry(int(start+i), xrefEntry{offset: -1, gen: int(gen)})
			default:
				return nil, errSyntax
			}
		}
	}
	if err := p.expectKeyword("trailer"); err != nil {
		return nil, err
	}
	v, err := p.next()
	if err != nil {
		return nil, err
	}
	trailer, ok := v.(Dict)
	if !ok {
		return nil, errSyntax
	}
	// Hybrid-reference files carry additional entries in an xref stream.
	if xs, ok := toInt(trailer["XRefStm"]); ok {
		if _, err := r.parseXrefStreamAt(xs); err != nil {
			return nil, err
		}
	}
	return trailer, nil
}

func (r *Reader) parseXrefStreamAt(off int) (Dict, error) {
	obj, _, err := r.parseIndirectAt(int64(off))
	if err != nil {
		return nil, err
	}
	stm, ok := obj.(*rawStream)
	if !ok {
		return nil, errors.New("gopdf: xref offset does not point at a table or stream")
	}
	data, err := r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return nil, err
	}
	wArr, ok := r.resolve(stm.dict["W"]).(Array)
	if !ok || len(wArr) < 3 {
		return nil, errSyntax
	}
	var w [3]int
	for i := 0; i < 3; i++ {
		v, ok := toInt(r.resolve(wArr[i]))
		if !ok || v < 0 || v > 8 {
			return nil, errSyntax
		}
		w[i] = v
	}
	rowLen := w[0] + w[1] + w[2]
	if rowLen == 0 {
		return nil, errSyntax
	}
	size, _ := toInt(r.resolve(stm.dict["Size"]))
	index := Array{int64(0), int64(size)}
	if ia, ok := r.resolve(stm.dict["Index"]).(Array); ok {
		index = ia
	}
	pos := 0
	readField := func(n, def int) int64 {
		if n == 0 {
			return int64(def)
		}
		var v int64
		for i := 0; i < n; i++ {
			v = v<<8 | int64(data[pos])
			pos++
		}
		return v
	}
	for i := 0; i+1 < len(index); i += 2 {
		start, ok1 := toInt(index[i])
		count, ok2 := toInt(index[i+1])
		if !ok1 || !ok2 || count < 0 || count > maxObjects {
			return nil, errSyntax
		}
		for j := 0; j < count && pos+rowLen <= len(data); j++ {
			typ := readField(w[0], 1)
			f2 := readField(w[1], 0)
			f3 := readField(w[2], 0)
			num := start + j
			switch typ {
			case 0:
				r.setEntry(num, xrefEntry{offset: -1, gen: int(f3)})
			case 1:
				r.setEntry(num, xrefEntry{offset: f2, gen: int(f3)})
			case 2:
				r.setEntry(num, xrefEntry{inObjStm: true, stmNum: int(f2), stmIdx: int(f3)})
			}
		}
	}
	return stm.dict, nil
}

// --- object loading ---

// object loads and caches the indirect object with the given number.
func (r *Reader) object(num int) (any, error) {
	if v, ok := r.cache[num]; ok {
		return v, nil
	}
	entry, ok := r.xref[num]
	if !ok || (!entry.inObjStm && entry.offset < 0) {
		return nil, nil // free or unknown objects read as null
	}
	if r.loading[num] {
		return nil, errors.New("gopdf: circular object reference")
	}
	r.loading[num] = true
	defer delete(r.loading, num)

	var v any
	var err error
	if entry.inObjStm {
		// Objects inside an object stream are covered by the container's
		// encryption and must not be decrypted again.
		v, err = r.objStmObject(entry.stmNum, num, entry.stmIdx)
	} else {
		var gen int
		v, gen, err = r.parseIndirectAt(entry.offset)
		if err == nil && r.crypt != nil && num != r.encryptNum {
			v, err = r.decryptObject(v, num, gen)
		}
	}
	if err != nil {
		return nil, err
	}
	r.cache[num] = v
	return v, nil
}

// decryptObject decrypts every string in a loaded object, and the data of
// a stream object. Cross-reference streams are exempt by specification.
func (r *Reader) decryptObject(v any, num, gen int) (any, error) {
	switch t := v.(type) {
	case String:
		out, err := r.crypt.decrypt(num, gen, []byte(t), r.crypt.strF)
		if err != nil {
			return nil, err
		}
		return String(out), nil
	case Array:
		for i, e := range t {
			cp, err := r.decryptObject(e, num, gen)
			if err != nil {
				return nil, err
			}
			t[i] = cp
		}
		return t, nil
	case Dict:
		// A signature dictionary: typed /Sig or /DocTimeStamp, or untyped
		// with the /ByteRange, /Contents and /Filter or /SubFilter a
		// signature carries.
		isSigDict := t["Type"] == Name("Sig") || t["Type"] == Name("DocTimeStamp") ||
			(t["ByteRange"] != nil && t["Contents"] != nil && (t["SubFilter"] != nil || t["Filter"] != nil))
		for k, e := range t {
			// ISO 32000-1 §7.6.1: signature /Contents is never encrypted.
			if isSigDict && k == "Contents" {
				continue
			}
			cp, err := r.decryptObject(e, num, gen)
			if err != nil {
				return nil, err
			}
			t[k] = cp
		}
		return t, nil
	case *rawStream:
		// ISO 32000-1 §7.5.8.2: cross-reference streams and their dictionary
		// strings (such as /ID and /AuthCode /MAC) are never encrypted.
		if r.resolve(t.dict["Type"]) == Name("XRef") {
			return t, nil
		}
		if _, err := r.decryptObject(t.dict, num, gen); err != nil {
			return nil, err
		}
		method, err := r.streamCryptMethod(t.dict)
		if err != nil {
			return nil, err
		}
		data, err := r.crypt.decrypt(num, gen, t.data, method)
		if err != nil {
			return nil, err
		}
		return &rawStream{dict: t.dict, data: data}, nil
	default:
		return v, nil
	}
}

// streamCryptMethod resolves the per-stream encryption method per ISO 32000-1
// §7.4.10 (/Filter /Crypt), §7.6.5 (/EFF, /EncryptMetadata), and /StmF.
func (r *Reader) streamCryptMethod(d Dict) (cryptMethod, error) {
	return r.streamCryptMethodWith(d, r.resolve)
}

// streamCryptMethodWith resolves the per-stream encryption method using the
// provided resolver (allowing Updater and Linearize to resolve indirect
// /Filter, /DecodeParms, and /Type entries in their own object graphs).
func (r *Reader) streamCryptMethodWith(d Dict, resolve func(any) any) (cryptMethod, error) {
	if r.crypt == nil {
		return cryptNone, nil
	}
	if resolve == nil {
		resolve = r.resolve
	}
	if resolve(d["Type"]) == Name("XRef") {
		return cryptNone, nil
	}
	// Check if the stream explicitly starts with a /Crypt filter.
	var firstFilter Name
	var firstParms Dict
	switch f := resolve(d["Filter"]).(type) {
	case Name:
		firstFilter = f
		firstParms, _ = resolve(d["DecodeParms"]).(Dict)
	case Array:
		if len(f) > 0 {
			firstFilter, _ = resolve(f[0]).(Name)
		}
		if pa, ok := resolve(d["DecodeParms"]).(Array); ok && len(pa) > 0 {
			firstParms, _ = resolve(pa[0]).(Dict)
		} else if pd, ok := resolve(d["DecodeParms"]).(Dict); ok {
			firstParms = pd
		}
	}
	if firstFilter == "Crypt" {
		cfName := Name("Identity")
		if firstParms != nil {
			if n, ok := resolve(firstParms["Name"]).(Name); ok && n != "" {
				cfName = n
			}
		}
		if cfName == "Identity" {
			return cryptNone, nil
		}
		if m, ok := r.crypt.filters[cfName]; ok {
			return m, nil
		}
		return cryptNone, fmt.Errorf("gopdf: unknown crypt filter /%s", cfName)
	}
	switch resolve(d["Type"]) {
	case Name("Metadata"):
		if !r.crypt.encryptMetadata {
			return cryptNone, nil
		}
	case Name("EmbeddedFile"):
		return r.crypt.eff, nil
	}
	return r.crypt.stmF, nil
}

// refFor returns an indirect reference to object num carrying its current
// generation number from the cross-reference table.
func (r *Reader) refFor(num int) Ref {
	if e, ok := r.xref[num]; ok && !e.inObjStm && e.offset >= 0 {
		return Ref{Num: num, Gen: e.gen}
	}
	return Ref{Num: num}
}

// refMatchesXref reports whether ref identifies a live in-use object in r.xref
// with a matching generation number (ISO 32000-1 §7.3.10, §7.5.7).
func (r *Reader) refMatchesXref(ref Ref) bool {
	entry, exists := r.xref[ref.Num]
	if !exists {
		return false
	}
	if entry.inObjStm {
		return ref.Gen == 0
	}
	return entry.offset >= 0 && entry.gen == ref.Gen
}

// resolveErr follows indirect references up to 32 hops, enforcing strict
// ISO 32000-1 §7.3.10 generation matching and returning object loading errors.
func (r *Reader) resolveErr(v any) (any, error) {
	for i := 0; i < 32; i++ {
		ref, ok := v.(Ref)
		if !ok {
			return v, nil
		}
		if entry, exists := r.xref[ref.Num]; exists {
			if entry.inObjStm {
				if ref.Gen != 0 {
					return nil, nil
				}
			} else if entry.offset < 0 || entry.gen != ref.Gen {
				return nil, nil
			}
		}
		obj, err := r.object(ref.Num)
		if err != nil {
			return nil, err
		}
		v = obj
	}
	return nil, nil
}

// resolveUnseen is resolve for walks of trees that must reach each object
// once: every indirect reference followed is recorded in seen, and a value
// reached through a reference already there reads as nil. Recording the
// whole chain, not only the first reference, keeps an object reached
// through two different objects that merely refer to it ("5 0 obj 7 0 R
// endobj") from being walked twice.
func (r *Reader) resolveUnseen(v any, seen map[Ref]bool) any {
	for i := 0; i < 32; i++ {
		ref, ok := v.(Ref)
		if !ok {
			return v
		}
		if seen[ref] {
			return nil
		}
		seen[ref] = true
		if _, exists := r.xref[ref.Num]; exists && !r.refMatchesXref(ref) {
			return nil
		}
		obj, err := r.object(ref.Num)
		if err != nil {
			return nil
		}
		v = obj
	}
	return nil
}

// resolve follows indirect references until a direct value is reached.
func (r *Reader) resolve(v any) any {
	val, err := r.resolveErr(v)
	if err != nil {
		return nil
	}
	return val
}

// parseIndirectAt parses "N G obj ... endobj" at a byte offset, returning
// the contained value (or a *rawStream) and the object's generation
// number, which per-object encryption keys depend on.
func (r *Reader) parseIndirectAt(off int64) (any, int, error) {
	if r.src != nil {
		return r.parseIndirectStreamAt(off)
	}
	if off < 0 || off >= int64(len(r.data)) {
		return nil, 0, errSyntax
	}
	p := &parser{data: r.data, pos: int(off), r: r}
	if _, err := p.expectInt(); err != nil {
		return nil, 0, errSyntax
	}
	gen64, err := p.expectInt()
	if err != nil {
		return nil, 0, errSyntax
	}
	gen := int(gen64)
	if err := p.expectKeyword("obj"); err != nil {
		return nil, 0, err
	}
	v, err := p.next()
	if err != nil {
		return nil, 0, errSyntax
	}
	p.skipWS()
	if !bytes.HasPrefix(r.data[p.pos:], []byte("stream")) {
		return v, gen, nil
	}
	dict, ok := v.(Dict)
	if !ok {
		return nil, 0, errSyntax
	}
	p.pos += len("stream")
	if p.pos < len(r.data) && r.data[p.pos] == '\r' {
		p.pos++
	}
	if p.pos < len(r.data) && r.data[p.pos] == '\n' {
		p.pos++
	}
	start := p.pos

	length, hasLen := toInt(r.resolve(dict["Length"]))
	validLen := hasLen && length >= 0 && length <= len(r.data)-start
	var end int
	if validLen {
		end = start + length
	}
	if !validLen || !followedByEndstream(r.data, end) {
		// Broken /Length: recover by scanning for endstream.
		i := bytes.Index(r.data[start:], []byte("endstream"))
		if i < 0 {
			return nil, 0, errSyntax
		}
		end = start + i
		for end > start && (r.data[end-1] == '\n' || r.data[end-1] == '\r') {
			end--
		}
	} else {
		end = start + length
	}
	return &rawStream{dict: dict, data: r.data[start:end]}, gen, nil
}

func followedByEndstream(data []byte, pos int) bool {
	if pos < 0 || pos > len(data) {
		return false
	}
	for pos < len(data) && isWS(data[pos]) {
		pos++
	}
	return bytes.HasPrefix(data[pos:], []byte("endstream"))
}

// loadObjStm decodes an /ObjStm container and indexes the objects in it.
func (r *Reader) loadObjStm(stmNum int) (*objStm, error) {
	if stm, ok := r.objStms[stmNum]; ok {
		return stm, nil
	}
	obj, err := r.object(stmNum)
	if err != nil {
		return nil, err
	}
	raw, isStm := obj.(*rawStream)
	if !isStm {
		return nil, errors.New("gopdf: object stream not found")
	}
	data, err := r.decodeStream(raw.dict, raw.data)
	if err != nil {
		return nil, err
	}
	n, _ := toInt(r.resolve(raw.dict["N"]))
	first, _ := toInt(r.resolve(raw.dict["First"]))
	if n < 0 || n > maxObjects || first < 0 || first > len(data) {
		return nil, errSyntax
	}
	// Each "num off" pair in data[:first] requires at least 3 bytes plus a
	// separator between pairs (4*k - 1 <= first), capping n and preventing
	// unbounded eager pre-allocation from crafted /N values.
	maxPairs := (first + 1) / 4
	if n > maxPairs {
		n = maxPairs
	}
	if n > maxObjStmEntries {
		return nil, errSyntax
	}
	initCap := n
	if initCap > maxObjStmPrealloc {
		initCap = maxObjStmPrealloc
	}
	stm := &objStm{
		data:       data,
		first:      first,
		offsets:    make(map[int]int, initCap),
		byIndexNum: make([]int, 0, initCap),
		byIndexOff: make([]int, 0, initCap),
	}
	if extRef, ok := raw.dict["Extends"].(Ref); ok && extRef.Num != stmNum {
		stm.extends = extRef.Num
	}
	maxOff := int64(len(data) - first)
	hp := &parser{data: data[:first]}
	for i := 0; i < n; i++ {
		num, err1 := hp.expectInt()
		off, err2 := hp.expectInt()
		if err1 != nil || err2 != nil {
			break
		}
		if off < 0 {
			// A negative offset is malformed, not merely out of range.
			return nil, errSyntax
		}
		objNum := -1
		if num >= 0 && num <= int64(maxObjects) {
			objNum = int(num)
		}
		objOff := -1
		if off < maxOff {
			objOff = int(off)
		}
		if objNum >= 0 && objOff >= 0 {
			stm.offsets[objNum] = objOff
		}
		stm.byIndexNum = append(stm.byIndexNum, objNum)
		stm.byIndexOff = append(stm.byIndexOff, objOff)
	}
	r.objStms[stmNum] = stm
	return stm, nil
}

// objStmObject extracts an object from an /ObjStm container, following
// /Extends chains per ISO 32000-1 §7.5.7 Table 16. The optional stmIdx is
// the object's index in stmNum from the cross-reference entry; without it
// the object is looked up by number only.
func (r *Reader) objStmObject(stmNum, objNum int, stmIdxOpt ...int) (any, error) {
	stmIdx := -1
	if len(stmIdxOpt) > 0 {
		stmIdx = stmIdxOpt[0]
	}
	seen := make(map[int]bool)
	cur := stmNum
	totalEntries := 0
	for depth := 0; cur != 0 && depth < 32; depth++ {
		if seen[cur] {
			break
		}
		seen[cur] = true
		stm, err := r.loadObjStm(cur)
		if err != nil {
			return nil, err
		}
		totalEntries += len(stm.byIndexNum)
		if totalEntries > maxObjStmEntries {
			return nil, errors.New("gopdf: object stream /Extends chain exceeds entry limit")
		}
		off := -1
		if cur == stmNum && stmIdx >= 0 && stmIdx < len(stm.byIndexNum) && stm.byIndexNum[stmIdx] == objNum {
			off = stm.byIndexOff[stmIdx]
		} else if o, ok := stm.offsets[objNum]; ok {
			off = o
		}
		if off >= 0 && stm.first >= 0 && stm.first <= len(stm.data) && off < len(stm.data)-stm.first {
			p := &parser{data: stm.data, pos: stm.first + off, r: r}
			v, err := p.next()
			if err != nil {
				return nil, errSyntax
			}
			return v, nil
		}
		cur = stm.extends
	}
	return nil, nil
}

// --- page tree ---

func (r *Reader) loadPages() error {
	root, _ := r.resolve(r.trailer["Root"]).(Dict)
	if root == nil {
		return errors.New("gopdf: invalid document catalog")
	}
	visited := make(map[Ref]bool)
	defaultBox := [4]float64{0, 0, Letter.W, Letter.H}
	var walk func(node any, box [4]float64, crop *[4]float64, res any, rotate int, depth int) error
	walk = func(node any, box [4]float64, crop *[4]float64, res any, rotate int, depth int) error {
		if depth > 64 || len(r.pages) > 1<<16 {
			return errors.New("gopdf: page tree too deep or too large")
		}
		if ref, ok := node.(Ref); ok {
			if visited[ref] {
				return nil
			}
			visited[ref] = true
		}
		d, ok := r.resolve(node).(Dict)
		if !ok {
			return nil
		}
		if mb := r.mediaBox(d["MediaBox"]); mb != nil {
			box = *mb
		}
		if cb := r.mediaBox(d["CropBox"]); cb != nil {
			c := *cb
			crop = &c
		}
		if v, ok := d["Resources"]; ok {
			res = v
		}
		if v, ok := toInt(r.resolve(d["Rotate"])); ok {
			rotate = ((v % 360) + 360) % 360
			if rotate%90 != 0 {
				rotate = 0
			}
		}
		kids, hasKids := r.resolve(d["Kids"]).(Array)
		if hasKids && r.resolve(d["Type"]) != Name("Page") {
			for _, kid := range kids {
				if err := walk(kid, box, crop, res, rotate, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		uu := 1.0
		if v, ok := toFloat(r.resolve(d["UserUnit"])); ok && v > 0 {
			uu = v
		}
		r.pages = append(r.pages, pageInfo{
			dict: d, mediaBox: box, cropBox: crop, userUnit: uu, resources: res, rotate: rotate,
		})
		num := 0
		if ref, ok := node.(Ref); ok {
			num = ref.Num
		}
		r.pageRefs = append(r.pageRefs, num)
		return nil
	}
	if err := walk(root["Pages"], defaultBox, nil, nil, 0, 0); err != nil {
		return err
	}
	if len(r.pages) == 0 {
		return errors.New("gopdf: document has no pages")
	}
	return nil
}

func (r *Reader) mediaBox(v any) *[4]float64 {
	arr, ok := r.resolve(v).(Array)
	if !ok || len(arr) != 4 {
		return nil
	}
	var box [4]float64
	for i, e := range arr {
		f, ok := toFloat(r.resolve(e))
		if !ok {
			return nil
		}
		box[i] = f
	}
	if box[0] > box[2] {
		box[0], box[2] = box[2], box[0]
	}
	if box[1] > box[3] {
		box[1], box[3] = box[3], box[1]
	}
	if box[2]-box[0] <= 0 || box[3]-box[1] <= 0 {
		return nil
	}
	return &box
}

// pageContent returns the page's decoded content streams, concatenated.
func (r *Reader) pageContent(page Dict) ([]byte, error) {
	var parts [][]byte
	appendStream := func(v any) error {
		obj, err := r.resolveErr(v)
		if err != nil {
			return err
		}
		stm, ok := obj.(*rawStream)
		if !ok {
			return nil
		}
		data, err := r.decodeStream(stm.dict, stm.data)
		if err != nil {
			return err
		}
		parts = append(parts, data)
		return nil
	}
	c, err := r.resolveErr(page["Contents"])
	if err != nil {
		return nil, err
	}
	switch ct := c.(type) {
	case Array:
		for _, e := range ct {
			if err := appendStream(e); err != nil {
				return nil, err
			}
		}
	default:
		if err := appendStream(ct); err != nil {
			return nil, err
		}
	}
	return bytes.Join(parts, []byte("\n")), nil
}

// ctxErr returns the error of the reader's context once it is cancelled.
func (r *Reader) ctxErr() error {
	if r == nil || r.ctx == nil {
		return nil
	}
	return r.ctx.Err()
}

// withContext sets the context that stops r's page passes and returns r.
func (r *Reader) withContext(ctx context.Context) *Reader {
	if r != nil {
		r.ctx = ctx
	}
	return r
}

// derived opens data, a document produced from r, with r's context.
func (r *Reader) derived(data []byte) (*Reader, error) {
	d, err := NewReader(data)
	if err != nil {
		return nil, err
	}
	if r != nil {
		d.ctx = r.ctx
	}
	return d, nil
}
