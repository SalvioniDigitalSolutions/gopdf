package gopdf

import (
	"math"
	"strconv"
)

// CFF glyph outlines.
//
// A CFF glyph is a small stack program — a Type 2 charstring — that draws
// its own shape. The package already walks these programs to work out
// which subroutines a subset has to keep; this runs them properly and
// records where the pen went.
//
// Only the drawing operators matter here. Hints are read and discarded,
// because hinting decides which side of a pixel boundary a stem lands on
// and has nothing to say about the shape. The two operators that are not
// merely decorative are hintmask, whose operand bytes have to be skipped
// by counting the stems declared so far, and the four seac-style endchar
// forms that build an accented letter out of two others.

// cffOutlines draws glyphs from a CFF font program.
type cffOutlines struct {
	charstrings [][]byte
	gsubrs      [][]byte
	lsubrs      [][]byte // the font's own local subroutines
	nominalW    float64
	defaultW    float64

	// A CID-keyed font has one private dictionary per group of glyphs,
	// so which local subroutines apply depends on the glyph.
	fdSelect   []uint8    // glyph -> font dict index (CFF1 / <=255 FDs)
	fdSelect16 []uint16   // glyph -> 16-bit font dict index (CFF2 Format 4)
	fdSubrs    [][][]byte // font dict index -> local subroutines

	// fontMatrix maps charstring units to text space. It is almost
	// always 1/1000, but a font is free to say otherwise and some do.
	fontMatrix matrix

	// charsetCIDs maps a glyph to the CID it stands for in a CID-keyed
	// font, which is how a Type 0 font addresses it.
	charsetCIDs []uint16

	// For a name-keyed (simple) CFF font, nameToGID maps each glyph name
	// from the charset to its glyph ID, and encoding/encodingNames hold
	// the font's built-in single-byte encoding.
	nameToGID     map[string]uint16
	encoding      [256]uint16
	encodingNames [256]string
	hasEncoding   bool

	// CFF2 variable outlines (OpenType CFF2 + ItemVariationStore).
	isCFF2    bool
	vstore    *cff2VarStore
	varCoords []float64
	fdVSIndex []int
}

// cff2VarStore holds an OpenType ItemVariationStore parsed from a CFF2 vstore.
type cff2VarStore struct {
	axisCount int
	regions   [][]cff2AxisRegion // [regionIdx][axisIdx]
	dataRegs  [][]int            // [vsindex] -> region indices
}

type cff2AxisRegion struct {
	start, peak, end float64
}

func (vs *cff2VarStore) numRegions(vsIdx int) int {
	if vs == nil || vsIdx < 0 || vsIdx >= len(vs.dataRegs) {
		return 0
	}
	return len(vs.dataRegs[vsIdx])
}

func (vs *cff2VarStore) scalarsFor(vsIdx int, coords []float64) []float64 {
	if vs == nil || vsIdx < 0 || vsIdx >= len(vs.dataRegs) {
		return nil
	}
	regIdxs := vs.dataRegs[vsIdx]
	if len(regIdxs) == 0 {
		return nil
	}
	out := make([]float64, len(regIdxs))
	if len(coords) == 0 {
		return out
	}
	for i, rIdx := range regIdxs {
		if rIdx < 0 || rIdx >= len(vs.regions) {
			continue
		}
		reg := vs.regions[rIdx]
		s := 1.0
		for a := 0; a < len(reg) && a < len(coords); a++ {
			c := coords[a]
			r := reg[a]
			if r.peak == 0 || c == r.peak {
				continue
			}
			if c == 0 || c < r.start || c > r.end {
				s = 0
				break
			}
			if c < r.peak && r.peak > r.start {
				s *= (c - r.start) / (r.peak - r.start)
			} else if c > r.peak && r.end > r.peak {
				s *= (r.end - c) / (r.end - r.peak)
			}
		}
		out[i] = s
	}
	return out
}

const (
	maxCFFFDArraySubrs  = 262144
	maxCFF2VarStoreRegs = 65536
	maxCFF2BlendRegions = 1024
)

// numGlyphs is how many glyphs the font defines.
func (c *cffOutlines) numGlyphs() int { return len(c.charstrings) }

// gidForCID finds the glyph that carries a CID in a CID-keyed font.
func (c *cffOutlines) gidForCID(cid uint16) (uint16, bool) {
	if c.charsetCIDs == nil {
		return cid, true // an identity charset, which is the common case
	}
	for gid, v := range c.charsetCIDs {
		if v == cid {
			return uint16(gid), true
		}
	}
	return 0, false
}

// parseCFFOutlines reads a bare CFF or CFF2 font program.
func parseCFFOutlines(data []byte) (*cffOutlines, error) {
	if len(data) < 4 {
		return nil, errTTF
	}
	if data[0] == 2 {
		return parseCFF2Outlines(data, nil)
	}
	hdrSize := int(data[2])
	names, err := parseCFFIndex(data, hdrSize)
	if err != nil {
		return nil, err
	}
	topIdx, err := parseCFFIndex(data, names.end)
	if err != nil {
		return nil, err
	}
	strs, err := parseCFFIndex(data, topIdx.end)
	if err != nil {
		return nil, err
	}
	gsubrIdx, err := parseCFFIndex(data, strs.end)
	if err != nil {
		return nil, err
	}
	if len(topIdx.items) == 0 {
		return nil, errTTF
	}
	top, err := parseCFFDict(topIdx.items[0])
	if err != nil {
		return nil, err
	}

	out := &cffOutlines{
		gsubrs:     gsubrIdx.items,
		fontMatrix: matrix{0.001, 0, 0, 0.001, 0, 0},
	}
	if e := dictEntry(top, 1207); e != nil {
		if o := cffReals(e.operands); len(o) == 6 {
			out.fontMatrix = matrix{o[0], o[1], o[2], o[3], o[4], o[5]}
		}
	}

	cs := dictEntry(top, 17)
	if cs == nil || len(cs.values) != 1 {
		return nil, errTTF
	}
	csIdx, err := parseCFFIndex(data, cs.values[0])
	if err != nil {
		return nil, err
	}
	out.charstrings = csIdx.items

	// The font's own private dictionary, and the local subroutines it
	// points at.
	out.lsubrs, out.defaultW, out.nominalW = readPrivate(data, top)

	// A CID-keyed font distributes its private dictionaries across an
	// FDArray, chosen per glyph by FDSelect. Deduplicate aliased local Subrs
	// INDEXes by offset and enforce a cumulative entry budget.
	if e := dictEntry(top, 1236); e != nil && len(e.values) == 1 { // FDArray
		if fdIdx, err := parseCFFIndex(data, e.values[0]); err == nil {
			subrCache := make(map[int][][]byte)
			subrBudget := maxCFFFDArraySubrs
			for _, item := range fdIdx.items {
				fd, err := parseCFFDict(item)
				if err != nil {
					out.fdSubrs = append(out.fdSubrs, nil)
					continue
				}
				subrs, _, _ := readPrivateCached(data, fd, subrCache, &subrBudget)
				out.fdSubrs = append(out.fdSubrs, subrs)
			}
		}
	}
	if e := dictEntry(top, 1237); e != nil && len(e.values) == 1 { // FDSelect
		out.fdSelect = parseFDSelect(data, e.values[0], len(out.charstrings))
	}
	// ROS marks a CID-keyed font, whose charset holds CIDs rather than
	// glyph-name identifiers.
	if dictEntry(top, 1230) != nil {
		if e := dictEntry(top, 15); e != nil && len(e.values) == 1 && e.values[0] > 2 {
			if sids, err := parseCharsetSIDs(data, e.values[0], len(out.charstrings)); err == nil {
				out.charsetCIDs = sids
			}
		}
	} else {
		out.loadNameCharsetAndEncoding(data, top, strs.items)
	}
	return out, nil
}

// loadNameCharsetAndEncoding reads the charset (GID -> glyph name) and
// built-in encoding (code -> GID / glyph name) of a simple CFF font.
func (c *cffOutlines) loadNameCharsetAndEncoding(data []byte, top []cffDictEntry, customStrings [][]byte) {
	nGlyphs := len(c.charstrings)
	if nGlyphs == 0 {
		return
	}
	charsetOff := 0 // CFF default: ISOAdobe predefined charset
	if e := dictEntry(top, cffOpCharset); e != nil && len(e.values) == 1 {
		charsetOff = e.values[0]
	}
	var sids []uint16
	switch charsetOff {
	case 0: // ISOAdobe: SIDs 1..228
		sids = make([]uint16, nGlyphs)
		for g := 1; g < nGlyphs && g <= 228; g++ {
			sids[g] = uint16(g)
		}
	case 1: // Expert predefined charset
		sids = make([]uint16, nGlyphs)
		for g := 1; g < nGlyphs && g-1 < len(cffExpertCharset); g++ {
			sids[g] = cffExpertCharset[g-1]
		}
	case 2: // ExpertSubset predefined charset
		sids = make([]uint16, nGlyphs)
		for g := 1; g < nGlyphs && g-1 < len(cffExpertSubsetCharset); g++ {
			sids[g] = cffExpertSubsetCharset[g-1]
		}
	default:
		if parsed, err := parseCharsetSIDs(data, charsetOff, nGlyphs); err == nil {
			sids = parsed
		}
	}

	c.nameToGID = make(map[string]uint16, nGlyphs)
	gidNames := make([]string, nGlyphs)
	c.nameToGID[".notdef"] = 0
	gidNames[0] = ".notdef"
	for gid := 1; gid < len(sids) && gid < nGlyphs; gid++ {
		name := cffString(int(sids[gid]), customStrings)
		if name != "" {
			gidNames[gid] = name
			if _, exists := c.nameToGID[name]; !exists {
				c.nameToGID[name] = uint16(gid)
			}
		}
	}

	// CFF Encoding (Top DICT operator 16): default 0 = StandardEncoding,
	// 1 = ExpertEncoding, >1 = byte offset to a custom Encoding table.
	encOff := 0
	if e := dictEntry(top, cffOpEncoding); e != nil && len(e.values) == 1 {
		encOff = e.values[0]
	}
	switch encOff {
	case 0:
		c.encodingNames = standardEncodingNames
		c.hasEncoding = true
		for code, name := range c.encodingNames {
			if name != "" {
				if gid, ok := c.nameToGID[name]; ok {
					c.encoding[code] = gid
				}
			}
		}
	case 1:
		c.encodingNames = cffExpertEncodingNames
		c.hasEncoding = true
		for code, name := range c.encodingNames {
			if name != "" {
				if gid, ok := c.nameToGID[name]; ok {
					c.encoding[code] = gid
				}
			}
		}
	default:
		c.parseCustomEncoding(data, encOff, gidNames, customStrings)
	}
}

func (c *cffOutlines) parseCustomEncoding(data []byte, off int, gidNames []string, customStrings [][]byte) {
	if off < 0 || off > len(data) || 2 > len(data)-off {
		return
	}
	format := data[off]
	pos := off + 1
	nGlyphs := len(c.charstrings)
	c.hasEncoding = true

	switch format & 0x7F {
	case 0:
		nCodes := int(data[pos])
		pos++
		if pos+nCodes > len(data) {
			return
		}
		for i := 0; i < nCodes; i++ {
			code := int(data[pos+i])
			gid := i + 1
			if gid < nGlyphs {
				c.encoding[code] = uint16(gid)
				if gid < len(gidNames) {
					c.encodingNames[code] = gidNames[gid]
				}
			}
		}
		pos += nCodes
	case 1:
		nRanges := int(data[pos])
		pos++
		if pos+nRanges*2 > len(data) {
			return
		}
		gid := 1
		for i := 0; i < nRanges; i++ {
			first := int(data[pos])
			nLeft := int(data[pos+1])
			pos += 2
			for j := 0; j <= nLeft; j++ {
				code := first + j
				if code < 256 && gid < nGlyphs {
					c.encoding[code] = uint16(gid)
					if gid < len(gidNames) {
						c.encodingNames[code] = gidNames[gid]
					}
				}
				gid++
			}
		}
	default:
		return
	}
	// Supplemental encoding entries (format bit 7 set): additional code -> SID mappings.
	if format&0x80 != 0 && pos < len(data) {
		nSups := int(data[pos])
		pos++
		for i := 0; i < nSups && pos+3 <= len(data); i++ {
			code := int(data[pos])
			sid := int(be16(data, pos+1))
			pos += 3
			name := cffString(sid, customStrings)
			if name != "" {
				c.encodingNames[code] = name
				if gid, ok := c.nameToGID[name]; ok {
					c.encoding[code] = gid
				}
			}
		}
	}
}

func cffString(sid int, custom [][]byte) string {
	if sid < 0 {
		return ""
	}
	if sid < len(cffStdStrings) {
		return cffStdStrings[sid]
	}
	idx := sid - len(cffStdStrings)
	if idx < len(custom) {
		return string(custom[idx])
	}
	return ""
}

// readPrivate reads a private dictionary's local subroutines and widths.
func readPrivate(data []byte, owner []cffDictEntry) (subrs [][]byte, defaultW, nominalW float64) {
	budget := maxCFFFDArraySubrs
	return readPrivateCached(data, owner, nil, &budget)
}

func readPrivateCached(data []byte, owner []cffDictEntry, subrCache map[int][][]byte, budget *int) (subrs [][]byte, defaultW, nominalW float64) {
	e := dictEntry(owner, 18)
	if e == nil || len(e.values) != 2 {
		return nil, 0, 0
	}
	size, off := e.values[0], e.values[1]
	if off < 0 || size < 0 || off > len(data) || size > len(data)-off {
		return nil, 0, 0
	}
	priv, err := parseCFFDict(data[off : off+size])
	if err != nil {
		return nil, 0, 0
	}
	if w := dictEntry(priv, 20); w != nil && len(w.values) == 1 {
		defaultW = float64(w.values[0])
	}
	if w := dictEntry(priv, 21); w != nil && len(w.values) == 1 {
		nominalW = float64(w.values[0])
	}
	if s := dictEntry(priv, 19); s != nil && len(s.values) == 1 {
		subOff := s.values[0]
		if subOff < 0 || subOff > len(data)-off {
			return nil, defaultW, nominalW
		}
		subrOff := off + subOff
		if subrCache != nil {
			if cached, ok := subrCache[subrOff]; ok {
				return cached, defaultW, nominalW
			}
		}
		if 2 <= len(data)-subrOff {
			cnt := int(be16(data, subrOff))
			if budget != nil && cnt > *budget {
				if subrCache != nil {
					subrCache[subrOff] = nil
				}
				return nil, defaultW, nominalW
			}
			if idx, err := parseCFFIndex(data, subrOff); err == nil {
				subrs = idx.items
				if budget != nil {
					*budget -= len(subrs)
				}
			}
		}
		if subrCache != nil {
			subrCache[subrOff] = subrs
		}
	}
	return subrs, defaultW, nominalW
}

// parseFDSelect reads which font dictionary each glyph belongs to.
func parseFDSelect(data []byte, off, nGlyphs int) []uint8 {
	if off < 0 || off >= len(data) || nGlyphs <= 0 {
		return nil
	}
	out := make([]uint8, nGlyphs)
	switch data[off] {
	case 0:
		if nGlyphs > len(data)-(off+1) {
			return nil
		}
		copy(out, data[off+1:off+1+nGlyphs])
	case 3:
		if 5 > len(data)-off {
			return nil
		}
		nRanges := int(be16(data, off+1))
		p := off + 3
		if nRanges <= 0 || nRanges > nGlyphs || nRanges*3+2 > len(data)-p {
			return nil
		}
		prevNext := 0
		for i := 0; i < nRanges; i++ {
			first := int(be16(data, p))
			fd := data[p+2]
			next := int(be16(data, p+3))
			if first < prevNext || next <= first || next > nGlyphs {
				return nil
			}
			for g := first; g < next; g++ {
				out[g] = fd
			}
			prevNext = next
			p += 3
		}
	default:
		return nil
	}
	return out
}

// outline runs a glyph's charstring and returns the shape it draws.
func (c *cffOutlines) outline(gid uint16) *glyphOutline {
	return c.outlineWithSeac(gid, true)
}

func (c *cffOutlines) outlineWithSeac(gid uint16, allowSeac bool) *glyphOutline {
	if int(gid) >= len(c.charstrings) {
		return nil
	}
	local := c.lsubrs
	vsIdx := 0
	if c.fdSelect16 != nil && int(gid) < len(c.fdSelect16) {
		if fd := int(c.fdSelect16[gid]); fd < len(c.fdSubrs) {
			local = c.fdSubrs[fd]
			if fd < len(c.fdVSIndex) {
				vsIdx = c.fdVSIndex[fd]
			}
		}
	} else if c.fdSelect != nil && int(gid) < len(c.fdSelect) {
		if fd := int(c.fdSelect[gid]); fd < len(c.fdSubrs) {
			local = c.fdSubrs[fd]
			if fd < len(c.fdVSIndex) {
				vsIdx = c.fdVSIndex[fd]
			}
		}
	} else {
		if local == nil && len(c.fdSubrs) > 0 {
			local = c.fdSubrs[0]
		}
		if len(c.fdVSIndex) > 0 {
			vsIdx = c.fdVSIndex[0]
		}
	}
	r := &type2Run{font: c, local: local, inSeac: !allowSeac, haveW: c.isCFF2, vsIndex: vsIdx, cachedVSIdx: -1}
	r.exec(c.charstrings[gid], 0)
	r.closeContour()
	if len(r.out.contours) == 0 {
		return nil
	}
	return &r.out
}

// type2Run is one charstring being interpreted.
type type2Run struct {
	font  *cffOutlines
	local [][]byte

	stack   []float64
	out     glyphOutline
	cur     glyphContour
	x, y    float64
	nStems  int
	haveW   bool
	inSeac  bool
	ops     int
	trans   []float64 // the transient array used by put/get
	started bool
	vsIndex int // active CFF2 ItemVariationStore index

	// Per-glyph cached CFF2 blend scalars so repeated blend ops do not
	// allocate a fresh scalar slice on every operator.
	hasCachedScalars bool
	cachedVSIdx      int
	cachedScalars    []float64
	scalarsByVS      map[int][]float64
}

func (r *type2Run) blendScalars() []float64 {
	if r.hasCachedScalars && r.cachedVSIdx == r.vsIndex {
		return r.cachedScalars
	}
	if r.scalarsByVS != nil {
		if s, ok := r.scalarsByVS[r.vsIndex]; ok {
			r.hasCachedScalars = true
			r.cachedVSIdx = r.vsIndex
			r.cachedScalars = s
			return s
		}
	}
	s := r.font.vstore.scalarsFor(r.vsIndex, r.font.varCoords)
	if r.hasCachedScalars {
		if r.scalarsByVS == nil {
			r.scalarsByVS = make(map[int][]float64)
			r.scalarsByVS[r.cachedVSIdx] = r.cachedScalars
		}
		r.scalarsByVS[r.vsIndex] = s
	}
	r.hasCachedScalars = true
	r.cachedVSIdx = r.vsIndex
	r.cachedScalars = s
	return s
}

const (
	maxCharstringDepth = 10
	maxCharstringOps   = 20000
)

func (r *type2Run) closeContour() {
	if len(r.cur.pts) > 0 {
		r.out.contours = append(r.out.contours, r.cur)
		r.cur = glyphContour{}
	}
}

func (r *type2Run) moveTo(x, y float64) {
	r.closeContour()
	r.x, r.y = x, y
	r.cur.pts = append(r.cur.pts, glyphPoint{x: x, y: y, on: true})
	r.started = true
}

func (r *type2Run) lineTo(x, y float64) {
	r.x, r.y = x, y
	r.cur.pts = append(r.cur.pts, glyphPoint{x: x, y: y, on: true})
}

// curveTo records a cubic. Contours here hold points that are all on the
// curve, so the cubic is flattened as it is added.
func (r *type2Run) curveTo(x1, y1, x2, y2, x3, y3 float64) {
	const steps = 8
	x0, y0 := r.x, r.y
	for i := 1; i <= steps; i++ {
		t := float64(i) / steps
		u := 1 - t
		x := u*u*u*x0 + 3*u*u*t*x1 + 3*u*t*t*x2 + t*t*t*x3
		y := u*u*u*y0 + 3*u*u*t*y1 + 3*u*t*t*y2 + t*t*t*y3
		r.cur.pts = append(r.cur.pts, glyphPoint{x: x, y: y, on: true})
	}
	r.x, r.y = x3, y3
}

// takeWidth drops the optional leading width argument. A charstring may
// begin with its own advance width, told apart from the drawing operands
// only by the argument count being odd where the operator expects even.
func (r *type2Run) takeWidth(even bool) {
	if r.haveW {
		return
	}
	r.haveW = true
	odd := len(r.stack)%2 == 1
	if (even && odd) || (!even && !odd && len(r.stack) > 0) {
		r.stack = r.stack[1:]
	}
}

func (r *type2Run) exec(cs []byte, depth int) {
	if depth > maxCharstringDepth || r.ops > maxCharstringOps {
		return
	}
	for i := 0; i < len(cs); {
		r.ops++
		if r.ops > maxCharstringOps {
			return
		}
		b := cs[i]
		if b >= 32 || b == 28 {
			var v float64
			switch {
			case b == 28:
				if i+3 > len(cs) {
					return
				}
				v = float64(int16(be16(cs, i+1)))
				i += 3
			case b <= 246:
				v = float64(int(b) - 139)
				i++
			case b <= 250:
				if i+2 > len(cs) {
					return
				}
				v = float64((int(b)-247)*256 + int(cs[i+1]) + 108)
				i += 2
			case b <= 254:
				if i+2 > len(cs) {
					return
				}
				v = float64(-(int(b)-251)*256 - int(cs[i+1]) - 108)
				i += 2
			default: // 255: a 16.16 fixed-point number
				if i+5 > len(cs) {
					return
				}
				v = float64(int32(be32(cs, i+1))) / 65536
				i += 5
			}
			maxStack := 48
			if r.font.isCFF2 {
				maxStack = 513
			}
			if len(r.stack) < maxStack {
				r.stack = append(r.stack, v)
			}
			continue
		}

		op := int(b)
		i++
		if op == 12 {
			if i >= len(cs) {
				return
			}
			op = 0xC00 | int(cs[i])
			i++
		}

		switch op {
		case 1, 3, 18, 23: // hstem, vstem, hstemhm, vstemhm
			r.takeWidth(true)
			r.nStems += len(r.stack) / 2
			r.stack = r.stack[:0]

		case 19, 20: // hintmask, cntrmask
			r.takeWidth(true)
			r.nStems += len(r.stack) / 2
			r.stack = r.stack[:0]
			i += (r.nStems + 7) / 8
			if i > len(cs) {
				return
			}

		case 21: // rmoveto
			r.takeWidth(true)
			if len(r.stack) >= 2 {
				n := len(r.stack)
				r.moveTo(r.x+r.stack[n-2], r.y+r.stack[n-1])
			}
			r.stack = r.stack[:0]

		case 22: // hmoveto
			r.takeWidth(false)
			if len(r.stack) >= 1 {
				r.moveTo(r.x+r.stack[len(r.stack)-1], r.y)
			}
			r.stack = r.stack[:0]

		case 4: // vmoveto
			r.takeWidth(false)
			if len(r.stack) >= 1 {
				r.moveTo(r.x, r.y+r.stack[len(r.stack)-1])
			}
			r.stack = r.stack[:0]

		case 5: // rlineto
			for j := 0; j+1 < len(r.stack); j += 2 {
				r.lineTo(r.x+r.stack[j], r.y+r.stack[j+1])
			}
			r.stack = r.stack[:0]

		case 6, 7: // hlineto, vlineto
			horiz := op == 6
			for _, d := range r.stack {
				if horiz {
					r.lineTo(r.x+d, r.y)
				} else {
					r.lineTo(r.x, r.y+d)
				}
				horiz = !horiz
			}
			r.stack = r.stack[:0]

		case 8: // rrcurveto
			for j := 0; j+5 < len(r.stack); j += 6 {
				r.relCurve(r.stack[j : j+6])
			}
			r.stack = r.stack[:0]

		case 24: // rcurveline
			j := 0
			for ; j+5 < len(r.stack)-2; j += 6 {
				r.relCurve(r.stack[j : j+6])
			}
			if j+1 < len(r.stack) {
				r.lineTo(r.x+r.stack[j], r.y+r.stack[j+1])
			}
			r.stack = r.stack[:0]

		case 25: // rlinecurve
			j := 0
			for ; len(r.stack)-j > 6; j += 2 {
				r.lineTo(r.x+r.stack[j], r.y+r.stack[j+1])
			}
			if j+5 < len(r.stack) {
				r.relCurve(r.stack[j : j+6])
			}
			r.stack = r.stack[:0]

		case 26, 27: // vvcurveto, hhcurveto
			j := 0
			d1 := 0.0
			if len(r.stack)%4 == 1 {
				d1 = r.stack[0]
				j = 1
			}
			for ; j+3 < len(r.stack); j += 4 {
				if op == 26 {
					r.relCurve([]float64{d1, r.stack[j], r.stack[j+1], r.stack[j+2], 0, r.stack[j+3]})
				} else {
					r.relCurve([]float64{r.stack[j], d1, r.stack[j+1], r.stack[j+2], r.stack[j+3], 0})
				}
				d1 = 0
			}
			r.stack = r.stack[:0]

		case 30, 31: // vhcurveto, hvcurveto
			horiz := op == 31
			j := 0
			for j+3 < len(r.stack) {
				last := j+8 > len(r.stack)
				extra := 0.0
				if last && j+5 == len(r.stack) {
					extra = r.stack[j+4]
				}
				if horiz {
					r.relCurve([]float64{r.stack[j], 0, r.stack[j+1], r.stack[j+2], extra, r.stack[j+3]})
				} else {
					r.relCurve([]float64{0, r.stack[j], r.stack[j+1], r.stack[j+2], r.stack[j+3], extra})
				}
				horiz = !horiz
				j += 4
			}
			r.stack = r.stack[:0]

		case 10: // callsubr
			if len(r.stack) == 0 {
				break
			}
			idx := int(r.stack[len(r.stack)-1]) + subrBias(len(r.local))
			r.stack = r.stack[:len(r.stack)-1]
			if idx >= 0 && idx < len(r.local) {
				r.exec(r.local[idx], depth+1)
			}

		case 29: // callgsubr
			if len(r.stack) == 0 {
				break
			}
			idx := int(r.stack[len(r.stack)-1]) + subrBias(len(r.font.gsubrs))
			r.stack = r.stack[:len(r.stack)-1]
			if idx >= 0 && idx < len(r.font.gsubrs) {
				r.exec(r.font.gsubrs[idx], depth+1)
			}

		case 11: // return
			return

		case 14: // endchar (including deprecated 4-arg seac form: adx ady bchar achar)
			r.takeWidth(true)
			r.closeContour()
			if len(r.stack) >= 4 && !r.inSeac && r.font.nameToGID != nil {
				n := len(r.stack)
				adx, ady := r.stack[n-4], r.stack[n-3]
				bchar, achar := int(r.stack[n-2]), int(r.stack[n-1])
				r.inSeac = true
				if bchar >= 0 && bchar < 256 {
					if bgid, ok := r.font.nameToGID[standardEncodingNames[bchar]]; ok {
						if bo := r.font.outlineWithSeac(bgid, false); bo != nil {
							r.out.contours = append(r.out.contours, bo.contours...)
						}
					}
				}
				if achar >= 0 && achar < 256 {
					if agid, ok := r.font.nameToGID[standardEncodingNames[achar]]; ok {
						if ao := r.font.outlineWithSeac(agid, false); ao != nil {
							for _, cont := range ao.contours {
								shifted := glyphContour{pts: make([]glyphPoint, len(cont.pts))}
								for k, pt := range cont.pts {
									shifted.pts[k] = glyphPoint{x: pt.x + adx, y: pt.y + ady, on: pt.on}
								}
								r.out.contours = append(r.out.contours, shifted)
							}
						}
					}
				}
			}
			return

		case 0xC23: // flex
			if len(r.stack) >= 13 {
				r.relCurve(r.stack[0:6])
				r.relCurve(r.stack[6:12])
			}
			r.stack = r.stack[:0]

		case 0xC22: // hflex
			if len(r.stack) >= 7 {
				y0 := r.y
				r.relCurve([]float64{r.stack[0], 0, r.stack[1], r.stack[2], r.stack[3], 0})
				r.relCurve([]float64{r.stack[4], 0, r.stack[5], y0 - r.y, r.stack[6], 0})
				r.y = y0
			}
			r.stack = r.stack[:0]

		case 0xC24: // hflex1
			if len(r.stack) >= 9 {
				y0 := r.y
				r.relCurve([]float64{r.stack[0], r.stack[1], r.stack[2], r.stack[3], r.stack[4], 0})
				dy6 := y0 - r.y - r.stack[7]
				r.relCurve([]float64{r.stack[5], 0, r.stack[6], r.stack[7], r.stack[8], dy6})
			}
			r.stack = r.stack[:0]

		case 0xC25: // flex1
			if len(r.stack) >= 11 {
				var dx, dy float64
				for j := 0; j < 10; j += 2 {
					dx += r.stack[j]
					dy += r.stack[j+1]
				}
				var dx6, dy6 float64
				if math.Abs(dx) > math.Abs(dy) {
					dx6, dy6 = r.stack[10], -dy
				} else {
					dx6, dy6 = -dx, r.stack[10]
				}
				r.relCurve(r.stack[0:6])
				r.relCurve([]float64{r.stack[6], r.stack[7], r.stack[8], r.stack[9], dx6, dy6})
			}
			r.stack = r.stack[:0]

		case 15: // CFF2 vsindex
			if r.font.isCFF2 && len(r.stack) >= 1 {
				r.vsIndex = int(r.stack[len(r.stack)-1])
				r.stack = r.stack[:len(r.stack)-1]
			}

		case 16: // CFF2 blend
			if r.font.isCFF2 && len(r.stack) >= 1 {
				k := int(r.stack[len(r.stack)-1])
				r.stack = r.stack[:len(r.stack)-1]
				if k <= 0 {
					break
				}
				nReg := r.font.vstore.numRegions(r.vsIndex)
				if nReg <= 0 || k > len(r.stack) || nReg > (len(r.stack)-k)/k {
					break
				}
				need := k * (1 + nReg)
				baseOff := len(r.stack) - need
				if len(r.font.varCoords) > 0 {
					scalars := r.blendScalars()
					deltaOff := baseOff + k
					for j := 0; j < k; j++ {
						sum := r.stack[baseOff+j]
						for reg := 0; reg < nReg && reg < len(scalars); reg++ {
							sum += r.stack[deltaOff+j*nReg+reg] * scalars[reg]
						}
						r.stack[baseOff+j] = sum
					}
				}
				r.stack = r.stack[:baseOff+k]
			}

		default:
			// Arithmetic and storage operators appear in almost no real
			// font; clearing the stack keeps a charstring that uses one
			// from drawing nonsense.
			r.stack = r.stack[:0]
		}
	}
}

// relCurve draws a cubic given as three relative point offsets.
func (r *type2Run) relCurve(d []float64) {
	x1, y1 := r.x+d[0], r.y+d[1]
	x2, y2 := x1+d[2], y1+d[3]
	r.curveTo(x1, y1, x2, y2, x2+d[4], y2+d[5])
}

// cffReals reads a dictionary's operands as numbers, including the
// nibble-encoded reals the subsetting parser has no use for and skips.
// A font matrix is written in reals, so without them every CFF font
// would be assumed to be the usual thousandth of an em — which most are,
// and the ones that are not would come out at the wrong size entirely.
func cffReals(operands []byte) []float64 {
	var out []float64
	for i := 0; i < len(operands); {
		b := operands[i]
		switch {
		case b == 28:
			if i+3 > len(operands) {
				return out
			}
			out = append(out, float64(int16(be16(operands, i+1))))
			i += 3
		case b == 29:
			if i+5 > len(operands) {
				return out
			}
			out = append(out, float64(int32(be32(operands, i+1))))
			i += 5
		case b == 30:
			v, n := cffReal(operands[i+1:])
			out = append(out, v)
			i += 1 + n
		case b >= 32 && b <= 246:
			out = append(out, float64(int(b)-139))
			i++
		case b >= 247 && b <= 250:
			if i+2 > len(operands) {
				return out
			}
			out = append(out, float64((int(b)-247)*256+int(operands[i+1])+108))
			i += 2
		case b >= 251 && b <= 254:
			if i+2 > len(operands) {
				return out
			}
			out = append(out, float64(-(int(b)-251)*256-int(operands[i+1])-108))
			i += 2
		default:
			return out
		}
	}
	return out
}

// cffReal decodes one nibble-encoded real and reports how many bytes it
// took. The nibbles spell the number out as text: digits, a point, an
// exponent marker, a minus sign, and 0xF to end.
func cffReal(b []byte) (float64, int) {
	var s []byte
	for i := 0; i < len(b); i++ {
		for _, n := range [2]byte{b[i] >> 4, b[i] & 0x0F} {
			switch {
			case n <= 9:
				s = append(s, '0'+n)
			case n == 0x0A:
				s = append(s, '.')
			case n == 0x0B:
				s = append(s, 'E')
			case n == 0x0C:
				s = append(s, 'E', '-')
			case n == 0x0E:
				s = append(s, '-')
			case n == 0x0F:
				v, err := strconv.ParseFloat(string(s), 64)
				if err != nil {
					return 0, i + 1
				}
				return v, i + 1
			}
		}
	}
	return 0, len(b)
}

// cffStdStrings are the 391 predefined CFF strings (SIDs 0..390) from
// Adobe Technical Note #5176 Appendix A.
var cffStdStrings = [391]string{
	".notdef", "space", "exclam", "quotedbl", "numbersign", "dollar", "percent", "ampersand",
	"quoteright", "parenleft", "parenright", "asterisk", "plus", "comma", "hyphen", "period",
	"slash", "zero", "one", "two", "three", "four", "five", "six",
	"seven", "eight", "nine", "colon", "semicolon", "less", "equal", "greater",
	"question", "at", "A", "B", "C", "D", "E", "F",
	"G", "H", "I", "J", "K", "L", "M", "N",
	"O", "P", "Q", "R", "S", "T", "U", "V",
	"W", "X", "Y", "Z", "bracketleft", "backslash", "bracketright", "asciicircum",
	"underscore", "quoteleft", "a", "b", "c", "d", "e", "f",
	"g", "h", "i", "j", "k", "l", "m", "n",
	"o", "p", "q", "r", "s", "t", "u", "v",
	"w", "x", "y", "z", "braceleft", "bar", "braceright", "asciitilde",
	"exclamdown", "cent", "sterling", "fraction", "yen", "florin", "section", "currency",
	"quotesingle", "quotedblleft", "guillemotleft", "guilsinglleft", "guilsinglright", "fi", "fl", "endash",
	"dagger", "daggerdbl", "periodcentered", "paragraph", "bullet", "quotesinglbase", "quotedblbase", "quotedblright",
	"guillemotright", "ellipsis", "perthousand", "questiondown", "grave", "acute", "circumflex", "tilde",
	"macron", "breve", "dotaccent", "dieresis", "ring", "cedilla", "hungarumlaut", "ogonek",
	"caron", "emdash", "AE", "ordfeminine", "Lslash", "Oslash", "OE", "ordmasculine",
	"ae", "dotlessi", "lslash", "oslash", "oe", "germandbls", "onesuperior", "logicalnot",
	"mu", "trademark", "Eth", "onehalf", "plusminus", "Thorn", "onequarter", "divide",
	"brokenbar", "degree", "thorn", "threequarters", "twosuperior", "registered", "minus", "eth",
	"multiply", "threesuperior", "copyright", "Aacute", "Acircumflex", "Adieresis", "Agrave", "Aring",
	"Atilde", "Ccedilla", "Eacute", "Ecircumflex", "Edieresis", "Egrave", "Iacute", "Icircumflex",
	"Idieresis", "Igrave", "Ntilde", "Oacute", "Ocircumflex", "Odieresis", "Ograve", "Otilde",
	"Scaron", "Uacute", "Ucircumflex", "Udieresis", "Ugrave", "Yacute", "Ydieresis", "Zcaron",
	"aacute", "acircumflex", "adieresis", "agrave", "aring", "atilde", "ccedilla", "eacute",
	"ecircumflex", "edieresis", "egrave", "iacute", "icircumflex", "idieresis", "igrave", "ntilde",
	"oacute", "ocircumflex", "odieresis", "ograve", "otilde", "scaron", "uacute", "ucircumflex",
	"udieresis", "ugrave", "yacute", "ydieresis", "zcaron", "exclamsmall", "Hungarumlautsmall", "dollaroldstyle",
	"dollarsuperior", "ampersandsmall", "Acutesmall", "parenleftsuperior", "parenrightsuperior", "twodotenleader", "onedotenleader", "zerooldstyle",
	"oneoldstyle", "twooldstyle", "threeoldstyle", "fouroldstyle", "fiveoldstyle", "sixoldstyle", "sevenoldstyle", "eightoldstyle",
	"nineoldstyle", "commasuperior", "threequartersemdash", "periodsuperior", "questionsmall", "asuperior", "bsuperior", "centsuperior",
	"dsuperior", "esuperior", "isuperior", "lsuperior", "msuperior", "nsuperior", "osuperior", "rsuperior",
	"ssuperior", "tsuperior", "ff", "ffi", "ffl", "parenleftinferior", "parenrightinferior", "Circumflexsmall",
	"hyphensuperior", "Gravesmall", "Asmall", "Bsmall", "Csmall", "Dsmall", "Esmall", "Fsmall",
	"Gsmall", "Hsmall", "Ismall", "Jsmall", "Ksmall", "Lsmall", "Msmall", "Nsmall",
	"Osmall", "Psmall", "Qsmall", "Rsmall", "Ssmall", "Tsmall", "Usmall", "Vsmall",
	"Wsmall", "Xsmall", "Ysmall", "Zsmall", "colonmonetary", "onefitted", "rupiah", "Tildesmall",
	"exclamdownsmall", "centoldstyle", "Lslashsmall", "Scaronsmall", "Zcaronsmall", "Dieresissmall", "Brevesmall", "Caronsmall",
	"Dotaccentsmall", "Macronsmall", "figuredash", "hypheninferior", "Ogoneksmall", "Ringsmall", "Cedillasmall", "questiondownsmall",
	"oneeighth", "threeeighths", "fiveeighths", "seveneighths", "onethird", "twothirds", "zerosuperior", "foursuperior",
	"fivesuperior", "sixsuperior", "sevensuperior", "eightsuperior", "ninesuperior", "zeroinferior", "oneinferior", "twoinferior",
	"threeinferior", "fourinferior", "fiveinferior", "sixinferior", "seveninferior", "eightinferior", "nineinferior", "centinferior",
	"dollarinferior", "periodinferior", "commainferior", "Agravesmall", "Aacutesmall", "Acircumflexsmall", "Atildesmall", "Adieresissmall",
	"Aringsmall", "AEsmall", "Ccedillasmall", "Egravesmall", "Eacutesmall", "Ecircumflexsmall", "Edieresissmall", "Igravesmall",
	"Iacutesmall", "Icircumflexsmall", "Idieresissmall", "Ethsmall", "Ntildesmall", "Ogravesmall", "Oacutesmall", "Ocircumflexsmall",
	"Otildesmall", "Odieresissmall", "OEsmall", "Oslashsmall", "Ugravesmall", "Uacutesmall", "Ucircumflexsmall", "Udieresissmall",
	"Yacutesmall", "Thornsmall", "Ydieresissmall", "001.000", "001.001", "001.002", "001.003", "Black",
	"Bold", "Book", "Light", "Medium", "Regular", "Roman", "Semibold",
}

// cffExpertEncodingNames is Adobe ExpertEncoding (Adobe Technical Note #5176
// Appendix B, Table 12), used for CFF predefined Encoding 1.
var cffExpertEncodingNames = [256]string{
	0x20: "space", 0x21: "exclamsmall", 0x22: "Hungarumlautsmall",
	0x24: "dollaroldstyle", 0x25: "dollarsuperior", 0x26: "ampersandsmall", 0x27: "Acutesmall",
	0x28: "parenleftsuperior", 0x29: "parenrightsuperior", 0x2A: "twodotenleader", 0x2B: "onedotenleader",
	0x2C: "comma", 0x2D: "hyphen", 0x2E: "period", 0x2F: "fraction",
	0x30: "zerooldstyle", 0x31: "oneoldstyle", 0x32: "twooldstyle", 0x33: "threeoldstyle",
	0x34: "fouroldstyle", 0x35: "fiveoldstyle", 0x36: "sixoldstyle", 0x37: "sevenoldstyle",
	0x38: "eightoldstyle", 0x39: "nineoldstyle", 0x3A: "colon", 0x3B: "semicolon",
	0x3C: "commasuperior", 0x3D: "threequartersemdash", 0x3E: "periodsuperior", 0x3F: "questionsmall",
	0x41: "asuperior", 0x42: "bsuperior", 0x43: "centsuperior", 0x44: "dsuperior", 0x45: "esuperior",
	0x49: "isuperior",
	0x4C: "lsuperior", 0x4D: "msuperior", 0x4E: "nsuperior", 0x4F: "osuperior",
	0x52: "rsuperior", 0x53: "ssuperior", 0x54: "tsuperior",
	0x56: "ff", 0x57: "fi", 0x58: "fl", 0x59: "ffi", 0x5A: "ffl",
	0x5B: "parenleftinferior", 0x5D: "parenrightinferior", 0x5E: "Circumflexsmall", 0x5F: "hyphensuperior",
	0x60: "Gravesmall",
	0x61: "Asmall", 0x62: "Bsmall", 0x63: "Csmall", 0x64: "Dsmall", 0x65: "Esmall", 0x66: "Fsmall",
	0x67: "Gsmall", 0x68: "Hsmall", 0x69: "Ismall", 0x6A: "Jsmall", 0x6B: "Ksmall", 0x6C: "Lsmall",
	0x6D: "Msmall", 0x6E: "Nsmall", 0x6F: "Osmall", 0x70: "Psmall", 0x71: "Qsmall", 0x72: "Rsmall",
	0x73: "Ssmall", 0x74: "Tsmall", 0x75: "Usmall", 0x76: "Vsmall", 0x77: "Wsmall", 0x78: "Xsmall",
	0x79: "Ysmall", 0x7A: "Zsmall", 0x7B: "colonmonetary", 0x7C: "onefitted", 0x7D: "rupiah", 0x7E: "Tildesmall",
	0xA1: "exclamdownsmall", 0xA2: "centoldstyle", 0xA3: "Lslashsmall",
	0xA6: "Scaronsmall", 0xA7: "Zcaronsmall", 0xA8: "Dieresissmall", 0xA9: "Brevesmall", 0xAA: "Caronsmall",
	0xAC: "Dotaccentsmall", 0xAF: "Macronsmall",
	0xB2: "figuredash", 0xB3: "hypheninferior",
	0xB6: "Ogoneksmall", 0xB7: "Ringsmall", 0xB8: "Cedillasmall",
	0xBC: "onequarter", 0xBD: "onehalf", 0xBE: "threequarters", 0xBF: "questiondownsmall",
	0xC0: "oneeighth", 0xC1: "threeeighths", 0xC2: "fiveeighths", 0xC3: "seveneighths",
	0xC4: "onethird", 0xC5: "twothirds",
	0xC8: "zerosuperior", 0xC9: "onesuperior", 0xCA: "twosuperior", 0xCB: "threesuperior",
	0xCC: "foursuperior", 0xCD: "fivesuperior", 0xCE: "sixsuperior", 0xCF: "sevensuperior",
	0xD0: "eightsuperior", 0xD1: "ninesuperior",
	0xD2: "zeroinferior", 0xD3: "oneinferior", 0xD4: "twoinferior", 0xD5: "threeinferior",
	0xD6: "fourinferior", 0xD7: "fiveinferior", 0xD8: "sixinferior", 0xD9: "seveninferior",
	0xDA: "eightinferior", 0xDB: "nineinferior",
	0xDC: "centinferior", 0xDD: "dollarinferior", 0xDE: "periodinferior", 0xDF: "commainferior",
	0xE0: "Agravesmall", 0xE1: "Aacutesmall", 0xE2: "Acircumflexsmall", 0xE3: "Atildesmall",
	0xE4: "Adieresissmall", 0xE5: "Aringsmall", 0xE6: "AEsmall", 0xE7: "Ccedillasmall",
	0xE8: "Egravesmall", 0xE9: "Eacutesmall", 0xEA: "Ecircumflexsmall", 0xEB: "Edieresissmall",
	0xEC: "Igravesmall", 0xED: "Iacutesmall", 0xEE: "Icircumflexsmall", 0xEF: "Idieresissmall",
	0xF0: "Ethsmall", 0xF1: "Ntildesmall", 0xF2: "Ogravesmall", 0xF3: "Oacutesmall",
	0xF4: "Ocircumflexsmall", 0xF5: "Otildesmall", 0xF6: "Odieresissmall", 0xF7: "OEsmall",
	0xF8: "Oslashsmall", 0xF9: "Ugravesmall", 0xFA: "Uacutesmall", 0xFB: "Ucircumflexsmall",
	0xFC: "Udieresissmall", 0xFD: "Yacutesmall", 0xFE: "Thornsmall", 0xFF: "Ydieresissmall",
}

// cffExpertCharset (Adobe Tech Note #5176 Appendix C.2, SIDs for GIDs 1..165).
var cffExpertCharset = [...]uint16{
	1, 229, 230, 231, 232, 233, 234, 235, 236, 237, 238, 13, 14, 15, 99, 239,
	240, 241, 242, 243, 244, 245, 246, 247, 248, 27, 28, 249, 250, 251, 252, 253,
	254, 255, 256, 257, 258, 259, 260, 261, 262, 263, 264, 265, 266, 109, 110, 267,
	268, 269, 270, 271, 272, 273, 274, 275, 276, 277, 278, 279, 280, 281, 282, 283,
	284, 285, 286, 287, 288, 289, 290, 291, 292, 293, 294, 295, 296, 297, 298, 299,
	300, 301, 302, 303, 304, 305, 306, 307, 308, 309, 310, 311, 312, 313, 314, 315,
	316, 317, 318, 158, 155, 163, 319, 320, 321, 322, 323, 324, 325, 326, 150, 164,
	169, 327, 328, 329, 330, 331, 332, 333, 334, 335, 336, 337, 338, 339, 340, 341,
	342, 343, 344, 345, 346, 347, 348, 349, 350, 351, 352, 353, 354, 355, 356, 357,
	358, 359, 360, 361, 362, 363, 364, 365, 366, 367, 368, 369, 370, 371, 372, 373,
	374, 375, 376, 377, 378,
}

// cffExpertSubsetCharset (Adobe Tech Note #5176 Appendix C.3, SIDs for GIDs 1..86).
var cffExpertSubsetCharset = [...]uint16{
	1, 231, 232, 235, 236, 237, 238, 13, 14, 15, 99, 239, 240, 241, 242, 243,
	244, 245, 246, 247, 248, 27, 28, 249, 250, 251, 253, 254, 255, 256, 257, 258,
	259, 260, 261, 262, 263, 264, 265, 266, 109, 110, 267, 268, 269, 270, 272, 300,
	301, 302, 305, 314, 315, 158, 155, 163, 320, 321, 322, 323, 324, 325, 326, 150,
	164, 169, 327, 328, 329, 330, 331, 332, 333, 334, 335, 336, 337, 338, 339, 340,
	341, 342, 343, 344, 345, 346,
}

// --- OpenType CFF2 variable outlines ---

// parseCFF2Index reads a CFF2 INDEX (32-bit count followed by 1-byte offSize).
func parseCFF2Index(data []byte, off int) (*cffIndex, error) {
	if off < 0 || off+4 > len(data) {
		return nil, errCFF
	}
	count := int(be32(data, off))
	if count == 0 {
		return &cffIndex{end: off + 4}, nil
	}
	if count < 0 || count > 65536 || off+5 > len(data) {
		return nil, errCFF
	}
	offSize := int(data[off+4])
	if offSize < 1 || offSize > 4 {
		return nil, errCFF
	}
	base := off + 5
	if base+(count+1)*offSize > len(data) {
		return nil, errCFF
	}
	readOff := func(i int) int {
		v := 0
		for k := 0; k < offSize; k++ {
			v = v<<8 | int(data[base+i*offSize+k])
		}
		return v
	}
	dataStart := base + (count+1)*offSize - 1
	idx := &cffIndex{items: make([][]byte, count)}
	for i := 0; i < count; i++ {
		lo, hi := readOff(i), readOff(i+1)
		if lo < 1 || hi < lo || dataStart+hi > len(data) {
			return nil, errCFF
		}
		idx.items[i] = data[dataStart+lo : dataStart+hi]
	}
	idx.end = dataStart + readOff(count)
	if idx.end > len(data) {
		return nil, errCFF
	}
	return idx, nil
}

// parseCFF2Outlines parses an OpenType CFF2 table (header major=2, Top DICT,
// Global Subrs INDEX, CharStrings INDEX, FDArray/FDSelect, and ItemVariationStore).
func parseCFF2Outlines(data []byte, varCoords []float64) (*cffOutlines, error) {
	if len(data) < 5 || data[0] != 2 {
		return nil, errCFF
	}
	hdrSize := int(data[2])
	topDictLen := int(be16(data, 3))
	if hdrSize < 5 || hdrSize+topDictLen > len(data) {
		return nil, errCFF
	}
	top, err := parseCFFDict(data[hdrSize : hdrSize+topDictLen])
	if err != nil {
		return nil, err
	}
	gsubrIdx, err := parseCFF2Index(data, hdrSize+topDictLen)
	if err != nil {
		return nil, err
	}
	out := &cffOutlines{
		gsubrs:     gsubrIdx.items,
		fontMatrix: matrix{0.001, 0, 0, 0.001, 0, 0},
		isCFF2:     true,
		varCoords:  varCoords,
	}
	if e := dictEntry(top, 1207); e != nil {
		if o := cffReals(e.operands); len(o) == 6 {
			out.fontMatrix = matrix{o[0], o[1], o[2], o[3], o[4], o[5]}
		}
	}
	cs := dictEntry(top, 17)
	if cs == nil || len(cs.values) != 1 {
		return nil, errCFF
	}
	csIdx, err := parseCFF2Index(data, cs.values[0])
	if err != nil {
		return nil, err
	}
	out.charstrings = csIdx.items

	// Optional vstore (operator 24): uint16 length followed by ItemVariationStore.
	if vs := dictEntry(top, 24); vs != nil && len(vs.values) == 1 {
		out.vstore = parseCFF2VarStore(data, vs.values[0])
	}

	// FDArray (12 36): CFF2 INDEX of Font DICTs, each carrying Private (18).
	// Deduplicate aliased local Subrs INDEXes by byte offset and enforce a total entry budget.
	if e := dictEntry(top, 1236); e != nil && len(e.values) == 1 {
		if fdIdx, err := parseCFF2Index(data, e.values[0]); err == nil {
			subrCache := make(map[int][][]byte)
			subrBudget := maxCFFFDArraySubrs
			for _, item := range fdIdx.items {
				fd, err := parseCFFDict(item)
				if err != nil {
					out.fdSubrs = append(out.fdSubrs, nil)
					out.fdVSIndex = append(out.fdVSIndex, 0)
					continue
				}
				subrs, vsIdx := readCFF2PrivateCached(data, fd, subrCache, &subrBudget)
				out.fdSubrs = append(out.fdSubrs, subrs)
				out.fdVSIndex = append(out.fdVSIndex, vsIdx)
			}
			if len(out.fdSubrs) == 1 {
				out.lsubrs = out.fdSubrs[0]
			}
		}
	}
	// FDSelect (12 37): format 0, 3, or CFF2 format 4.
	if e := dictEntry(top, 1237); e != nil && len(e.values) == 1 {
		out.fdSelect, out.fdSelect16 = parseCFF2FDSelect16(data, e.values[0], len(out.charstrings))
	}
	return out, nil
}

func readCFF2PrivateCached(data []byte, parent []cffDictEntry, subrCache map[int][][]byte, budget *int) (subrs [][]byte, vsIndex int) {
	priv := dictEntry(parent, 18)
	if priv == nil || len(priv.values) < 2 {
		return nil, 0
	}
	pSize, pOff := priv.values[0], priv.values[1]
	if pOff < 0 || pSize <= 0 || pOff > len(data) || pSize > len(data)-pOff {
		return nil, 0
	}
	pd, err := parseCFFDict(data[pOff : pOff+pSize])
	if err != nil {
		return nil, 0
	}
	if e := dictEntry(pd, 22); e != nil && len(e.values) >= 1 {
		vsIndex = e.values[0]
	}
	if e := dictEntry(pd, 19); e != nil && len(e.values) >= 1 {
		subrOff := pOff + e.values[0]
		if subrCache != nil {
			if cached, ok := subrCache[subrOff]; ok {
				return cached, vsIndex
			}
		}
		if subrOff >= 0 && subrOff+4 <= len(data) {
			cnt := int(be32(data, subrOff))
			if budget != nil && (cnt < 0 || cnt > *budget) {
				if subrCache != nil {
					subrCache[subrOff] = nil
				}
				return nil, vsIndex
			}
			if idx, err := parseCFF2Index(data, subrOff); err == nil {
				subrs = idx.items
				if budget != nil {
					*budget -= len(subrs)
				}
			}
		}
		if subrCache != nil {
			subrCache[subrOff] = subrs
		}
	}
	return subrs, vsIndex
}

func parseCFF2FDSelect(data []byte, off, nGlyphs int) []uint8 {
	fd8, _ := parseCFF2FDSelect16(data, off, nGlyphs)
	return fd8
}

func parseCFF2FDSelect16(data []byte, off, nGlyphs int) ([]uint8, []uint16) {
	if off < 0 || off >= len(data) || nGlyphs <= 0 {
		return nil, nil
	}
	if data[off] == 4 { // CFF2 Format 4 (32-bit range boundaries, 16-bit FD indices)
		if off+5 > len(data) {
			return nil, nil
		}
		nRanges := int(be32(data, off+1))
		if nRanges <= 0 || nRanges > nGlyphs || len(data)-off-5 < 4 || (len(data)-off-9)/6 < nRanges {
			return nil, nil
		}
		out8 := make([]uint8, nGlyphs)
		out16 := make([]uint16, nGlyphs)
		p := off + 5
		prevNext := 0
		for i := 0; i < nRanges; i++ {
			first := int(be32(data, p))
			fd := be16(data, p+4)
			p += 6
			next := int(be32(data, p))
			if first < prevNext || next <= first || next > nGlyphs {
				return nil, nil
			}
			fd8 := uint8(fd)
			for g := first; g < next; g++ {
				out8[g] = fd8
				out16[g] = fd
			}
			prevNext = next
		}
		return out8, out16
	}
	fd8 := parseFDSelect(data, off, nGlyphs)
	return fd8, nil
}

func parseCFF2VarStore(data []byte, off int) *cff2VarStore {
	if off < 0 || off+2 > len(data) {
		return nil
	}
	vsLen := int(be16(data, off))
	base := off + 2
	if vsLen < 8 || base+vsLen > len(data) {
		return nil
	}
	end := base + vsLen
	if be16(data, base) != 1 { // format 1
		return nil
	}
	regListOff := base + int(be32(data, base+2))
	dataCount := int(be16(data, base+6))
	if regListOff < base || regListOff+4 > end || base+8+dataCount*4 > end {
		return nil
	}
	axisCount := int(be16(data, regListOff))
	regCount := int(be16(data, regListOff+2))
	if axisCount <= 0 || axisCount > 64 || regCount < 0 || (end-regListOff-4)/(axisCount*6) < regCount {
		return nil
	}
	regions := make([][]cff2AxisRegion, regCount)
	rp := regListOff + 4
	for r := 0; r < regCount; r++ {
		axes := make([]cff2AxisRegion, axisCount)
		for a := 0; a < axisCount; a++ {
			axes[a] = cff2AxisRegion{
				start: f2dot14(data, rp),
				peak:  f2dot14(data, rp+2),
				end:   f2dot14(data, rp+4),
			}
			rp += 6
		}
		regions[r] = axes
	}
	dataRegs := make([][]int, dataCount)
	seen := make(map[int][]int)
	rem := maxCFF2VarStoreRegs
	for i := 0; i < dataCount; i++ {
		rel := int(be32(data, base+8+i*4))
		if rel == 0 {
			continue
		}
		dOff := base + rel
		if prev, ok := seen[dOff]; ok {
			dataRegs[i] = prev
			continue
		}
		if dOff < base || dOff+6 > end {
			seen[dOff] = nil
			continue
		}
		regIdxCount := int(be16(data, dOff+4))
		if regIdxCount == 0 || regIdxCount > maxCFF2BlendRegions || regIdxCount > rem || dOff+6+regIdxCount*2 > end {
			seen[dOff] = nil
			continue
		}
		rem -= regIdxCount
		idxs := make([]int, regIdxCount)
		for k := 0; k < regIdxCount; k++ {
			idxs[k] = int(be16(data, dOff+6+k*2))
		}
		seen[dOff] = idxs
		dataRegs[i] = idxs
	}
	return &cff2VarStore{axisCount: axisCount, regions: regions, dataRegs: dataRegs}
}

// encodeCFFReal encodes v as a CFF nibble-encoded real operand (prefix byte 30).
func encodeCFFReal(v float64) []byte {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		v = 0
	}
	s := strconv.FormatFloat(v, 'g', -1, 64)
	nibbles := make([]byte, 0, len(s)+2)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= '0' && ch <= '9':
			nibbles = append(nibbles, ch-'0')
		case ch == '.':
			nibbles = append(nibbles, 0x0A)
		case ch == '-':
			nibbles = append(nibbles, 0x0E)
		case ch == 'e' || ch == 'E':
			if i+1 < len(s) && s[i+1] == '-' {
				nibbles = append(nibbles, 0x0C)
				i++
			} else {
				nibbles = append(nibbles, 0x0B)
				if i+1 < len(s) && s[i+1] == '+' {
					i++
				}
			}
		}
	}
	nibbles = append(nibbles, 0x0F)
	if len(nibbles)%2 == 1 {
		nibbles = append(nibbles, 0x0F)
	}
	out := make([]byte, 1+len(nibbles)/2)
	out[0] = 30
	for i := 0; i < len(nibbles); i += 2 {
		out[1+i/2] = (nibbles[i] << 4) | nibbles[i+1]
	}
	return out
}

// buildStaticCFF1FromOutlines bakes evaluated CFF2 variable outlines into a
// valid static CFF1 font program (keeping glyph IDs identical for Identity-H
// embedding so every external PDF viewer renders the exact variable instance).
func buildStaticCFF1FromOutlines(src *cffOutlines, used map[uint16]bool, numGlyphs int, psName string) []byte {
	if numGlyphs <= 0 {
		numGlyphs = len(src.charstrings)
	}
	charstrings := make([][]byte, numGlyphs)
	for gid := 0; gid < numGlyphs; gid++ {
		if gid != 0 && !used[uint16(gid)] {
			charstrings[gid] = []byte{14} // endchar
			continue
		}
		ol := src.outline(uint16(gid))
		charstrings[gid] = encodeType2Outline(ol)
	}
	header := []byte{1, 0, 4, 4}
	nameIdx := buildCFFIndex([][]byte{[]byte(psName)})
	strIdx := buildCFFIndex(nil)
	gsubrIdx := buildCFFIndex(nil)
	csIdx := buildCFFIndex(charstrings)
	// Format 0 charset mapping every glyph after .notdef to SID 1 ("space") as
	// placeholder names for Identity-H CID embedding.
	charset := make([]byte, 1)
	if numGlyphs > 1 {
		charset = make([]byte, 1+(numGlyphs-1)*2)
		for g := 1; g < numGlyphs; g++ {
			charset[1+(g-1)*2] = 0
			charset[1+(g-1)*2+1] = 1
		}
	}
	privDict := []byte{139, 20, 139, 21} // defaultWidthX=0, nominalWidthX=0

	defaultMatrix := matrix{0.001, 0, 0, 0.001, 0, 0}
	var fontMatrixBytes []byte
	if src.fontMatrix != defaultMatrix && src.fontMatrix != (matrix{}) {
		for _, v := range src.fontMatrix {
			fontMatrixBytes = append(fontMatrixBytes, encodeCFFReal(v)...)
		}
		fontMatrixBytes = append(fontMatrixBytes, 12, 7) // FontMatrix (12 07)
	}

	encInt32 := func(v int) []byte {
		return []byte{29, byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
	}
	buildTop := func(charsetOff, csOff, privOff int) []byte {
		var d []byte
		d = append(d, fontMatrixBytes...)
		d = append(d, encInt32(charsetOff)...)
		d = append(d, 15) // charset
		d = append(d, encInt32(csOff)...)
		d = append(d, 17) // CharStrings
		d = append(d, encInt32(len(privDict))...)
		d = append(d, encInt32(privOff)...)
		d = append(d, 18) // Private
		return buildCFFIndex([][]byte{d})
	}
	// Fixed 5-byte int32 operands keep topIdx length constant across passes.
	topIdx := buildTop(0, 0, 0)
	base := len(header) + len(nameIdx) + len(topIdx) + len(strIdx) + len(gsubrIdx)
	charsetOff := base
	csOff := charsetOff + len(charset)
	privOff := csOff + len(csIdx)
	topIdx = buildTop(charsetOff, csOff, privOff)

	var out []byte
	out = append(out, header...)
	out = append(out, nameIdx...)
	out = append(out, topIdx...)
	out = append(out, strIdx...)
	out = append(out, gsubrIdx...)
	out = append(out, charset...)
	out = append(out, csIdx...)
	out = append(out, privDict...)
	return out
}

func encodeType2Num(out []byte, v int) []byte {
	switch {
	case v >= -107 && v <= 107:
		return append(out, byte(v+139))
	case v >= 108 && v <= 1131:
		v -= 108
		return append(out, byte(v/256+247), byte(v%256))
	case v >= -1131 && v <= -108:
		v = -v - 108
		return append(out, byte(v/256+251), byte(v%256))
	default:
		return append(out, 28, byte(v>>8), byte(v))
	}
}

func encodeType2Outline(ol *glyphOutline) []byte {
	if ol == nil || len(ol.contours) == 0 {
		return []byte{14} // endchar
	}
	var out []byte
	curX, curY := 0, 0
	for _, c := range ol.contours {
		if len(c.pts) == 0 {
			continue
		}
		x0, y0 := int(c.pts[0].x+0.5), int(c.pts[0].y+0.5)
		if c.pts[0].x < 0 {
			x0 = int(c.pts[0].x - 0.5)
		}
		if c.pts[0].y < 0 {
			y0 = int(c.pts[0].y - 0.5)
		}
		out = encodeType2Num(out, x0-curX)
		out = encodeType2Num(out, y0-curY)
		out = append(out, 21) // rmoveto
		curX, curY = x0, y0
		for _, pt := range c.pts[1:] {
			px, py := int(pt.x+0.5), int(pt.y+0.5)
			if pt.x < 0 {
				px = int(pt.x - 0.5)
			}
			if pt.y < 0 {
				py = int(pt.y - 0.5)
			}
			dx, dy := px-curX, py-curY
			if dx == 0 && dy == 0 {
				continue
			}
			out = encodeType2Num(out, dx)
			out = encodeType2Num(out, dy)
			out = append(out, 5) // rlineto
			curX, curY = px, py
		}
	}
	out = append(out, 14) // endchar
	return out
}
