package gopdf

import (
	"bytes"
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
)

// Lazy io.ReaderAt-backed PDF parsing (OpenStreaming / NewReaderFrom).
//
// When a Reader is constructed from an io.ReaderAt + size, only the header,
// trailer/xref tables, and the specific indirect objects / streams accessed by
// the caller are read via ReadAt — avoiding loading multi-hundred-MB or
// multi-GB PDFs completely into memory.

// OpenStreaming opens a PDF file on disk lazily via os.File's io.ReaderAt
// without reading the whole file into memory. Call Close when finished.
func OpenStreaming(path string) (*Reader, error) {
	return OpenStreamingPassword(path, "")
}

// OpenStreamingPassword opens an encrypted PDF file on disk lazily via
// io.ReaderAt. Call Close when finished.
func OpenStreamingPassword(path, password string) (*Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	r, err := NewReaderFromPassword(f, st.Size(), password)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%w (%s)", err, path)
	}
	r.closer = f
	return r, nil
}

// NewReaderFrom parses a PDF lazily from an io.ReaderAt of the given byte size.
func NewReaderFrom(ra io.ReaderAt, size int64) (*Reader, error) {
	return NewReaderFromPassword(ra, size, "")
}

// NewReaderFromPassword parses an encrypted PDF lazily from an io.ReaderAt of
// the given byte size.
func NewReaderFromPassword(ra io.ReaderAt, size int64, password string) (*Reader, error) {
	if ra == nil || size <= 0 {
		return nil, errors.New("gopdf: not a PDF file")
	}
	r := &Reader{
		src:     ra,
		srcSize: size,
		xref:    make(map[int]xrefEntry),
		trailer: make(Dict),
		cache:   make(map[int]any),
		loading: make(map[int]bool),
		objStms: make(map[int]*objStm),
	}
	if !bytes.Contains(r.headBytes(1024), []byte("%PDF-")) {
		return nil, errors.New("gopdf: not a PDF file")
	}
	if err := r.load(password); err != nil {
		return nil, err
	}
	return r, nil
}

// NewReaderFromPublicKey parses a public-key encrypted PDF lazily from an
// io.ReaderAt using an RSA (crypto.Decrypter) or ECDH (*ecdsa.PrivateKey /
// *ecdh.PrivateKey) private key.
func NewReaderFromPublicKey(ra io.ReaderAt, size int64, cert *x509.Certificate, key crypto.PrivateKey) (*Reader, error) {
	if ra == nil || size <= 0 {
		return nil, errors.New("gopdf: not a PDF file")
	}
	r := &Reader{
		src:       ra,
		srcSize:   size,
		xref:      make(map[int]xrefEntry),
		trailer:   make(Dict),
		cache:     make(map[int]any),
		loading:   make(map[int]bool),
		objStms:   make(map[int]*objStm),
		pubCert:   cert,
		pubKeyDec: key,
	}
	if !bytes.Contains(r.headBytes(1024), []byte("%PDF-")) {
		return nil, errors.New("gopdf: not a PDF file")
	}
	if err := r.load(""); err != nil {
		return nil, err
	}
	return r, nil
}

// Close releases any underlying file handle opened by OpenStreaming /
// OpenStreamingPassword. It is a safe no-op for in-memory Readers.
func (r *Reader) Close() error {
	if r == nil || r.closer == nil {
		return nil
	}
	c := r.closer
	r.closer = nil
	return c.Close()
}

func (r *Reader) fileSize() int64 {
	if r.src != nil {
		return r.srcSize
	}
	return int64(len(r.data))
}

func (r *Reader) readAtRange(off, n int64) ([]byte, error) {
	sz := r.fileSize()
	if off < 0 || n < 0 || off > sz {
		return nil, io.EOF
	}
	if off+n > sz {
		n = sz - off
	}
	if r.src == nil {
		return r.data[off : off+n], nil
	}
	buf := make([]byte, n)
	got, err := r.src.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:got], nil
}

func (r *Reader) headBytes(n int) []byte {
	if r.src == nil {
		return head(r.data, n)
	}
	b, _ := r.readAtRange(0, int64(n))
	return b
}

func (r *Reader) tailBytes(n int) []byte {
	if r.src == nil {
		if len(r.data) <= n {
			return r.data
		}
		return r.data[len(r.data)-n:]
	}
	sz := r.srcSize
	off := sz - int64(n)
	if off < 0 {
		off = 0
	}
	b, _ := r.readAtRange(off, sz-off)
	return b
}

// materialize ensures r.data holds the complete PDF bytes for operations that
// inherently scan or copy the entire file (such as repair or incremental update).
func (r *Reader) materialize() ([]byte, error) {
	if r.data != nil || r.src == nil {
		return r.data, nil
	}
	buf := make([]byte, r.srcSize)
	var done int64
	for done < r.srcSize {
		n, err := r.src.ReadAt(buf[done:], done)
		done += int64(n)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if n == 0 {
			break
		}
	}
	r.data = buf[:done]
	return r.data, nil
}

const (
	// maxSigGapBytes caps the unsigned ByteRange /Contents gap read into memory
	// so crafted streaming PDFs cannot trigger unbounded allocations.
	maxSigGapBytes = 1 << 20
	// maxStreamObjWindow bounds streaming window growth when parsing an indirect
	// object header/body or classic xref section from an io.ReaderAt.
	maxStreamObjWindow = maxDecodedStream
)

// nearWindowEnd reports whether parser position pos hit (or rolled back from)
// the end of a streaming read window buf. It avoids treating early mid-buffer
// syntax errors as truncated windows while still detecting split tokens,
// comments, and rolled-back "N G R" indirect reference lookahead.
func nearWindowEnd(buf []byte, pos int) bool {
	if pos >= len(buf)-8 {
		return true
	}
	q := &parser{data: buf, pos: pos}
	q.skipWS()
	if q.pos >= len(buf)-8 {
		return true
	}
	if buf[q.pos] >= '0' && buf[q.pos] <= '9' {
		for q.pos < len(buf) && buf[q.pos] >= '0' && buf[q.pos] <= '9' {
			q.pos++
		}
		q.skipWS()
		if q.pos >= len(buf)-8 {
			return true
		}
	}
	return false
}

// hasKeywordPrefix reports whether b begins with the standalone PDF keyword kw
// (terminated by EOF or a non-regular delimiter/whitespace byte).
func hasKeywordPrefix(b []byte, kw string) bool {
	if len(b) < len(kw) || string(b[:len(kw)]) != kw {
		return false
	}
	return len(b) == len(kw) || !isRegular(b[len(kw)])
}

// parseClassicXrefStream reads a classic "xref ... trailer <<...>>" section
// starting at off from r.src using an exponentially growing window.
func (r *Reader) parseClassicXrefStream(off int64) (Dict, error) {
	sz := r.fileSize()
	for win := int64(64 << 10); ; win *= 2 {
		if win > maxStreamObjWindow {
			win = maxStreamObjWindow
		}
		if off+win > sz {
			win = sz - off
		}
		buf, err := r.readAtRange(off, win)
		if err != nil {
			return nil, err
		}
		p := &parser{data: buf, pos: 0, r: r}
		p.skipWS()
		trailer, err := r.parseClassicXref(p)
		if err == nil {
			return trailer, nil
		}
		if off+win >= sz || win >= maxStreamObjWindow {
			return nil, err
		}
		if !errors.Is(err, io.EOF) && !nearWindowEnd(buf, p.pos) {
			return nil, err
		}
	}
}

// parseIndirectStreamAt parses an indirect object at byte offset off from r.src
// without loading the entire PDF into memory.
func (r *Reader) parseIndirectStreamAt(off int64) (any, int, error) {
	sz := r.fileSize()
	if off < 0 || off >= sz {
		return nil, 0, errSyntax
	}
	// Step 1: Read object header & value/dict with an exponentially growing window
	// starting at 4 KB (enough for almost every PDF dictionary/object).
	var (
		v         any
		gen       int
		dict      Dict
		isStream  bool
		streamOff int64
	)
	for win := int64(4096); ; win *= 2 {
		if win > maxStreamObjWindow {
			win = maxStreamObjWindow
		}
		if off+win > sz {
			win = sz - off
		}
		canGrow := off+win < sz && win < maxStreamObjWindow
		buf, err := r.readAtRange(off, win)
		if err != nil {
			return nil, 0, errSyntax
		}
		p := &parser{data: buf, pos: 0, r: r}
		if _, err := p.expectInt(); err != nil {
			if canGrow && (errors.Is(err, io.EOF) || nearWindowEnd(buf, p.pos)) {
				continue
			}
			return nil, 0, errSyntax
		}
		gen64, err := p.expectInt()
		if err != nil {
			if canGrow && (errors.Is(err, io.EOF) || nearWindowEnd(buf, p.pos)) {
				continue
			}
			return nil, 0, errSyntax
		}
		gen = int(gen64)
		if err := p.expectKeyword("obj"); err != nil {
			if canGrow && (errors.Is(err, io.EOF) || nearWindowEnd(buf, p.pos)) {
				continue
			}
			return nil, 0, errSyntax
		}
		val, err := p.next()
		if err != nil {
			if canGrow && (errors.Is(err, io.EOF) || nearWindowEnd(buf, p.pos)) {
				continue // dictionary, array, string, or header spanned beyond current window
			}
			return nil, 0, errSyntax
		}
		p.skipWS()
		// Require seeing either "stream" (with enough trailing bytes for EOL)
		// or "endobj" before accepting val while more bytes remain in the file,
		// so a bare Ref ("N G R") split across the window boundary cannot be
		// truncated into int64(N).
		if hasKeywordPrefix(buf[p.pos:], "stream") {
			if p.pos+8 > len(buf) && canGrow {
				continue
			}
			d, ok := val.(Dict)
			if !ok {
				return nil, 0, errSyntax
			}
			dict = d
			p.pos += len("stream")
			if p.pos < len(buf) && buf[p.pos] == '\r' {
				p.pos++
			}
			if p.pos < len(buf) && buf[p.pos] == '\n' {
				p.pos++
			}
			isStream = true
			streamOff = off + int64(p.pos)
			v = val
			break
		}
		if hasKeywordPrefix(buf[p.pos:], "endobj") {
			v = val
			break
		}
		if canGrow && nearWindowEnd(buf, p.pos) {
			continue
		}
		v = val
		break
	}
	if !isStream {
		return v, gen, nil
	}

	// Step 2: Read ONLY the exact stream bytes via ReadAt.
	length, hasLen := toInt(r.resolve(dict["Length"]))
	if hasLen && length >= 0 && streamOff+int64(length) <= sz {
		// Verify "endstream" follows streamOff+length using a tiny 32-byte probe.
		probe, _ := r.readAtRange(streamOff+int64(length), 32)
		if followedByEndstream(probe, 0) {
			data, err := r.readAtRange(streamOff, int64(length))
			if err != nil {
				return nil, 0, errSyntax
			}
			return &rawStream{dict: dict, data: data}, gen, nil
		}
	}
	// Broken or missing /Length: scan forward in 64 KB chunks for "endstream".
	const chunk = 64 << 10
	var acc []byte
	for cur := streamOff; cur < sz; {
		n := int64(chunk)
		if cur+n > sz {
			n = sz - cur
		}
		part, err := r.readAtRange(cur, n)
		if err != nil || len(part) == 0 {
			return nil, 0, errSyntax
		}
		prevLen := len(acc)
		acc = append(acc, part...)
		searchFrom := prevLen - len("endstream")
		if searchFrom < 0 {
			searchFrom = 0
		}
		if idx := bytes.Index(acc[searchFrom:], []byte("endstream")); idx >= 0 {
			end := searchFrom + idx
			for end > 0 && (acc[end-1] == '\n' || acc[end-1] == '\r') {
				end--
			}
			return &rawStream{dict: dict, data: acc[:end]}, gen, nil
		}
		cur += int64(len(part))
		if len(acc) > maxDecodedStream {
			return nil, 0, errSyntax
		}
	}
	return nil, 0, errSyntax
}

// validateByteRangeOnReader checks a signature ByteRange against either
// in-memory r.data or streaming r.src without loading the entire file.
func (r *Reader) validateByteRangeOnReader(br []int) error {
	if r.src == nil {
		return validateByteRange(r.data, br)
	}
	if len(br) != 4 || br[0] != 0 {
		return errors.New("gopdf: signature ByteRange must have exactly two spans starting at offset 0")
	}
	sz := r.fileSize()
	b1, b2, b3 := int64(br[1]), int64(br[2]), int64(br[3])
	if b1 < 0 || b2 < b1 || b3 < 0 || b2 > sz || b3 > sz-b2 {
		return errors.New("gopdf: signature ByteRange is out of bounds")
	}
	gapLen := b2 - b1
	if gapLen < 2 || gapLen > maxSigGapBytes {
		return errors.New("gopdf: unsigned gap in ByteRange is not the signature hex string")
	}
	rawGap, err := r.readAtRange(b1, gapLen)
	if err != nil {
		return err
	}
	if len(rawGap) < 2 || rawGap[0] != '<' || rawGap[len(rawGap)-1] != '>' {
		return errors.New("gopdf: unsigned gap in ByteRange is not the signature hex string")
	}
	if _, ok := decodeHexString(rawGap[1 : len(rawGap)-1]); !ok {
		return errors.New("gopdf: unsigned gap in ByteRange contains non-hexadecimal data")
	}
	return nil
}

// writeByteRangeTo streams all spans in br into w (typically a hash.Hash)
// without loading the entire PDF into memory when backed by r.src.
func (r *Reader) writeByteRangeTo(w io.Writer, br []int) error {
	if r.src == nil {
		for i := 0; i < len(br); i += 2 {
			off, length := br[i], br[i+1]
			if _, err := w.Write(r.data[off : off+length]); err != nil {
				return err
			}
		}
		return nil
	}
	buf := make([]byte, 64<<10)
	for i := 0; i < len(br); i += 2 {
		off, rem := int64(br[i]), int64(br[i+1])
		for rem > 0 {
			n := int64(len(buf))
			if n > rem {
				n = rem
			}
			got, err := r.src.ReadAt(buf[:n], off)
			if got > 0 {
				if _, werr := w.Write(buf[:got]); werr != nil {
					return werr
				}
				off += int64(got)
				rem -= int64(got)
			}
			if err != nil {
				if errors.Is(err, io.EOF) && rem == 0 {
					break
				}
				return err
			}
		}
	}
	return nil
}

var _ hash.Hash = nil
