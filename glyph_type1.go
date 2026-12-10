package gopdf

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
)

// Type 1 font outlines.
//
// Embedded PostScript Type 1 font programs (/FontFile in a FontDescriptor)
// carry their glyph outlines as encrypted Type 1 charstrings inside an
// eexec-encrypted Private dictionary, preceded by a clear-text PostScript
// header defining /FontMatrix and /Encoding.
//
// This parses PFA, PFB and raw PDF /FontFile streams, decrypts the Private
// dictionary and charstrings, and interprets Type 1 charstring programs
// (including subroutines, Flex OtherSubrs, and seac accented composites)
// into glyphOutline contours for the page renderer.

var errType1 = errors.New("gopdf: malformed Type 1 font program")

// type1Outlines draws glyphs from an embedded Type 1 (or Multiple Master Type 1)
// font program.
type type1Outlines struct {
	fontMatrix           matrix
	encoding             [256]string
	hasEncoding          bool
	weightVector         []float64      // Multiple Master Type 1 /WeightVector (§9.6.2.3)
	blendDesignPositions [][]float64    // /BlendDesignPositions [ [p0...] ... ]
	blendDesignMap       [][][2]float64 // /BlendDesignMap [ [ [u0 n0] ... ] ... ]
	subrs                [][]byte
	charstrings          [][]byte
	nameToGID            map[string]uint16
}

func (t *type1Outlines) numGlyphs() int { return len(t.charstrings) }

// parseType1Outlines parses a Type 1 font program (PFB, PFA, or PDF
// /FontFile stream with optional Length1 and Length2 hints).
func parseType1Outlines(data []byte, len1, len2 int) (*type1Outlines, error) {
	if len(data) < 16 {
		return nil, errType1
	}
	header, eexecRaw, ok := splitType1Segments(data, len1, len2)
	if !ok || len(eexecRaw) < 4 {
		return nil, errType1
	}

	eexecBin := decodeEexecBytes(eexecRaw)
	if len(eexecBin) <= 4 {
		return nil, errType1
	}
	plain := t1Decrypt(eexecBin, 55665)[4:]

	out := &type1Outlines{
		fontMatrix: matrix{0.001, 0, 0, 0.001, 0, 0},
		nameToGID:  make(map[string]uint16),
	}
	parseType1Header(header, out)
	if err := parseType1Private(plain, out); err != nil {
		return nil, err
	}
	if len(out.charstrings) == 0 {
		return nil, errType1
	}
	return out, nil
}

// splitType1Segments separates the clear-text PostScript header from the
// eexec-encrypted private section.
func splitType1Segments(data []byte, len1, len2 int) (header, eexec []byte, ok bool) {
	// PFB framing: 0x80 <type: 1=ASCII, 2=binary, 3=EOF> <uint32 LE length>.
	if len(data) >= 6 && data[0] == 0x80 && (data[1] == 1 || data[1] == 2) {
		var hdr, bin []byte
		seenBin := false
		for pos := 0; pos+2 <= len(data); {
			if data[pos] != 0x80 {
				break
			}
			typ := data[pos+1]
			if typ == 3 {
				break
			}
			if pos+6 > len(data) {
				break
			}
			rawSegLen := uint32(data[pos+2]) | uint32(data[pos+3])<<8 |
				uint32(data[pos+4])<<16 | uint32(data[pos+5])<<24
			pos += 6
			rem := len(data) - pos
			segLen := rem
			if uint64(rawSegLen) < uint64(rem) {
				segLen = int(rawSegLen)
			}
			chunk := data[pos : pos+segLen]
			pos += segLen
			switch typ {
			case 1:
				if !seenBin {
					hdr = append(hdr, chunk...)
				}
			case 2:
				seenBin = true
				bin = append(bin, chunk...)
			}
		}
		if len(hdr) > 0 && len(bin) > 0 {
			return hdr, bin, true
		}
	}

	// PDF /FontFile carries /Length1 (header) and /Length2 (eexec body).
	if len1 > 0 && len1 < len(data) {
		hdr := data[:len1]
		rest := data[len1:]
		if len2 > 0 && len2 <= len(rest) {
			rest = rest[:len2]
		}
		return hdr, rest, true
	}

	// PFA or /FontFile without valid Length1: locate the "eexec" keyword.
	idx := bytes.Index(data, []byte("eexec"))
	if idx < 0 {
		return nil, nil, false
	}
	hdr := data[:idx+5]
	rest := data[idx+5:]
	// Skip the single line break or space separating "eexec" from its payload.
	if len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\r' || rest[0] == '\n') {
		if rest[0] == '\r' && len(rest) > 1 && rest[1] == '\n' {
			rest = rest[2:]
		} else {
			rest = rest[1:]
		}
	}
	return hdr, rest, true
}

// decodeEexecBytes returns raw binary eexec bytes, hex-decoding when the
// stream is ASCII-hex encoded (Adobe Type 1 spec §7.2).
func decodeEexecBytes(raw []byte) []byte {
	// Skip leading ASCII whitespace to inspect the first four payload bytes.
	start := 0
	for start < len(raw) && isT1WS(raw[start]) {
		start++
	}
	if start+8 <= len(raw) && isHexPrefix(raw[start:], 4) {
		out := make([]byte, 0, (len(raw)-start)/2)
		var hi byte
		have := false
		for i := start; i < len(raw); i++ {
			b := raw[i]
			if isT1WS(b) {
				continue
			}
			v, err := hexVal(b)
			if err != nil {
				break
			}
			if have {
				out = append(out, hi<<4|v)
				have = false
			} else {
				hi, have = v, true
			}
		}
		return out
	}
	return raw
}

func isHexPrefix(b []byte, need int) bool {
	found := 0
	for i := 0; i < len(b) && found < need; i++ {
		if isT1WS(b[i]) {
			continue
		}
		if _, err := hexVal(b[i]); err != nil {
			return false
		}
		found++
	}
	return found == need
}

func isT1WS(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' || b == 0
}

// t1Decrypt applies Adobe Type 1's eexec (r=55665) or charstring (r=4330)
// stream cipher.
func t1Decrypt(src []byte, key uint16) []byte {
	out := make([]byte, len(src))
	r := key
	for i, c := range src {
		out[i] = c ^ byte(r>>8)
		r = (uint16(c)+r)*52845 + 22719
	}
	return out
}

// --- PostScript scanner for Type 1 clear-text & Private dicts ---

type t1Scanner struct {
	data []byte
	pos  int
}

func (s *t1Scanner) skipWSAndComments() {
	for s.pos < len(s.data) {
		b := s.data[s.pos]
		if isT1WS(b) {
			s.pos++
			continue
		}
		if b == '%' {
			for s.pos < len(s.data) && s.data[s.pos] != '\n' && s.data[s.pos] != '\r' {
				s.pos++
			}
			continue
		}
		break
	}
}

func (s *t1Scanner) nextToken() (string, bool) {
	s.skipWSAndComments()
	if s.pos >= len(s.data) {
		return "", false
	}
	b := s.data[s.pos]
	switch b {
	case '[', ']', '{', '}', '<', '>', ')':
		s.pos++
		return string(b), true
	case '(':
		// PostScript string literal (balanced parentheses, backslash escapes).
		start := s.pos
		s.pos++
		depth := 1
		for s.pos < len(s.data) && depth > 0 {
			c := s.data[s.pos]
			s.pos++
			if c == '\\' && s.pos < len(s.data) {
				s.pos++
				continue
			}
			if c == '(' {
				depth++
			} else if c == ')' {
				depth--
			}
		}
		return string(s.data[start:s.pos]), true
	case '/':
		start := s.pos
		s.pos++
		for s.pos < len(s.data) && !isT1Delim(s.data[s.pos]) {
			s.pos++
		}
		return string(s.data[start:s.pos]), true
	default:
		start := s.pos
		for s.pos < len(s.data) && !isT1Delim(s.data[s.pos]) {
			s.pos++
		}
		return string(s.data[start:s.pos]), true
	}
}

func isT1Delim(b byte) bool {
	return isT1WS(b) || b == '/' || b == '[' || b == ']' || b == '{' || b == '}' ||
		b == '(' || b == ')' || b == '<' || b == '>' || b == '%'
}

// parseType1Header reads /FontMatrix and /Encoding from the clear-text header.
func parseType1Header(header []byte, out *type1Outlines) {
	sc := &t1Scanner{data: header}
	for {
		tok, ok := sc.nextToken()
		if !ok {
			break
		}
		switch tok {
		case "/FontMatrix":
			open, ok := sc.nextToken()
			if !ok || (open != "[" && open != "{") {
				continue
			}
			var vals [6]float64
			valid := true
			for i := 0; i < 6; i++ {
				nt, ok := sc.nextToken()
				if !ok {
					valid = false
					break
				}
				v, err := strconv.ParseFloat(nt, 64)
				if err != nil {
					valid = false
					break
				}
				vals[i] = v
			}
			if valid {
				out.fontMatrix = matrix{vals[0], vals[1], vals[2], vals[3], vals[4], vals[5]}
			}

		case "/WeightVector":
			if wv := parseType1FloatArray(sc); len(wv) > 0 {
				out.weightVector = wv
			}

		case "/BlendDesignPositions":
			if pos := parseType1NestedFloatArrays(sc); len(pos) > 0 {
				out.blendDesignPositions = pos
			}

		case "/BlendDesignMap":
			if dm := parseType1DesignMap(sc); len(dm) > 0 {
				out.blendDesignMap = dm
			}

		case "/Encoding":
			next, ok := sc.nextToken()
			if !ok {
				continue
			}
			if next == "StandardEncoding" {
				out.encoding = standardEncodingNames
				out.hasEncoding = true
				continue
			}
			// Custom encoding: scan "dup <code> /<name> put" until "def" / "readonly".
			for {
				t, ok := sc.nextToken()
				if !ok || t == "def" || t == "readonly" || t == "/FontBBox" || t == "/FontMatrix" {
					break
				}
				if t != "dup" {
					continue
				}
				codeTok, ok1 := sc.nextToken()
				nameTok, ok2 := sc.nextToken()
				if !ok1 || !ok2 || len(nameTok) < 2 || nameTok[0] != '/' {
					continue
				}
				code, err := strconv.Atoi(codeTok)
				if err == nil && code >= 0 && code < 256 {
					out.encoding[code] = nameTok[1:]
					out.hasEncoding = true
				}
			}
		}
	}
}

const maxType1Subrs = 65536
const maxType1Glyphs = 65536

// parseType1Private extracts /lenIV, /Subrs and /CharStrings from the
// decrypted eexec Private section.
func parseType1Private(plain []byte, out *type1Outlines) error {
	lenIV := 4
	sc := &t1Scanner{data: plain}
	for {
		tok, ok := sc.nextToken()
		if !ok {
			break
		}
		switch tok {
		case "/WeightVector":
			if wv := parseType1FloatArray(sc); len(wv) > 0 {
				out.weightVector = wv
			}

		case "/BlendDesignPositions":
			if pos := parseType1NestedFloatArrays(sc); len(pos) > 0 {
				out.blendDesignPositions = pos
			}

		case "/BlendDesignMap":
			if dm := parseType1DesignMap(sc); len(dm) > 0 {
				out.blendDesignMap = dm
			}

		case "/lenIV":
			nt, ok := sc.nextToken()
			if ok {
				if v, err := strconv.Atoi(nt); err == nil && v >= -1 && v <= 64 {
					lenIV = v
				}
			}

		case "/Subrs":
			cntTok, ok := sc.nextToken()
			if !ok {
				break
			}
			count, err := strconv.Atoi(cntTok)
			if err != nil || count < 0 || count > maxType1Subrs {
				continue
			}
			out.subrs = make([][]byte, count)
			for {
				t, ok := sc.nextToken()
				if !ok {
					break
				}
				if t == "ND" || t == "|-" || t == "def" || t == "/CharStrings" {
					if t == "/CharStrings" {
						// Rewind so outer loop handles /CharStrings.
						sc.pos -= len("/CharStrings")
					}
					break
				}
				if t != "dup" {
					continue
				}
				idxTok, ok1 := sc.nextToken()
				lenTok, ok2 := sc.nextToken()
				_, ok3 := sc.nextToken() // RD or -|
				if !ok1 || !ok2 || !ok3 {
					break
				}
				idx, err1 := strconv.Atoi(idxTok)
				nbytes, err2 := strconv.Atoi(lenTok)
				if err1 != nil || err2 != nil || nbytes < 0 {
					continue
				}
				// Exactly one whitespace byte separates RD from binary data.
				if sc.pos < len(sc.data) && isT1WS(sc.data[sc.pos]) {
					sc.pos++
				}
				if sc.pos > len(sc.data) || nbytes > len(sc.data)-sc.pos {
					break
				}
				raw := sc.data[sc.pos : sc.pos+nbytes]
				sc.pos += nbytes
				if idx >= 0 && idx < len(out.subrs) {
					out.subrs[idx] = decryptCharstring(raw, lenIV)
				}
			}

		case "/CharStrings":
			// Skip "<count> dict dup begin" until the first "/<glyphName>".
			for {
				t, ok := sc.nextToken()
				if !ok || t == "begin" || t == "end" {
					break
				}
			}
			for len(out.charstrings) < maxType1Glyphs {
				nameTok, ok := sc.nextToken()
				if !ok || nameTok == "end" {
					break
				}
				if len(nameTok) < 2 || nameTok[0] != '/' {
					continue
				}
				lenTok, ok1 := sc.nextToken()
				_, ok2 := sc.nextToken() // RD or -|
				if !ok1 || !ok2 {
					break
				}
				nbytes, err := strconv.Atoi(lenTok)
				if err != nil || nbytes < 0 {
					continue
				}
				if sc.pos < len(sc.data) && isT1WS(sc.data[sc.pos]) {
					sc.pos++
				}
				if sc.pos > len(sc.data) || nbytes > len(sc.data)-sc.pos {
					break
				}
				raw := sc.data[sc.pos : sc.pos+nbytes]
				sc.pos += nbytes
				gid := uint16(len(out.charstrings))
				out.charstrings = append(out.charstrings, decryptCharstring(raw, lenIV))
				name := nameTok[1:]
				if _, exists := out.nameToGID[name]; !exists {
					out.nameToGID[name] = gid
				}
			}
		}
	}
	return nil
}

func decryptCharstring(raw []byte, lenIV int) []byte {
	if lenIV < 0 {
		return raw
	}
	dec := t1Decrypt(raw, 4330)
	if lenIV >= len(dec) {
		return nil
	}
	return dec[lenIV:]
}

func parseType1FloatArray(sc *t1Scanner) []float64 {
	open, ok := sc.nextToken()
	if !ok || (open != "[" && open != "{") {
		return nil
	}
	closeTok := "]"
	if open == "{" {
		closeTok = "}"
	}
	var out []float64
	for len(out) < 32 {
		nt, ok := sc.nextToken()
		if !ok || nt == closeTok {
			break
		}
		v, err := strconv.ParseFloat(nt, 64)
		if err != nil {
			break
		}
		out = append(out, v)
	}
	return out
}

func parseType1NestedFloatArrays(sc *t1Scanner) [][]float64 {
	open, ok := sc.nextToken()
	if !ok || (open != "[" && open != "{") {
		return nil
	}
	closeTok := "]"
	if open == "{" {
		closeTok = "}"
	}
	var out [][]float64
	for len(out) < 32 {
		sc.skipWSAndComments()
		if sc.pos >= len(sc.data) {
			break
		}
		if string(sc.data[sc.pos]) == closeTok {
			sc.pos++
			break
		}
		inner := parseType1FloatArray(sc)
		if len(inner) == 0 {
			break
		}
		out = append(out, inner)
	}
	return out
}

func parseType1DesignMap(sc *t1Scanner) [][][2]float64 {
	open, ok := sc.nextToken()
	if !ok || (open != "[" && open != "{") {
		return nil
	}
	closeTok := "]"
	if open == "{" {
		closeTok = "}"
	}
	var axes [][][2]float64
	for len(axes) < 8 {
		sc.skipWSAndComments()
		if sc.pos >= len(sc.data) {
			break
		}
		if string(sc.data[sc.pos]) == closeTok {
			sc.pos++
			break
		}
		pairs := parseType1NestedFloatArrays(sc)
		if len(pairs) == 0 {
			break
		}
		var axis [][2]float64
		for _, p := range pairs {
			if len(p) >= 2 {
				axis = append(axis, [2]float64{p[0], p[1]})
			}
		}
		if len(axis) > 0 {
			axes = append(axes, axis)
		}
	}
	return axes
}

// applyMMInstance derives WeightVector from a PDF /Subtype /MMType1 /BaseFont
// instance name (e.g. "MyriadMM_400_600_") using /BlendDesignMap and
// /BlendDesignPositions (ISO 32000-1 §9.6.2.3, Adobe TN #5015 §4.3).
func (t *type1Outlines) applyMMInstance(baseFont string) {
	if len(t.blendDesignPositions) < 2 || baseFont == "" {
		return
	}
	nAxes := len(t.blendDesignPositions[0])
	if nAxes == 0 {
		return
	}
	// Strip subset tag if present ("ABCDEF+MyriadMM_400_600_").
	if plus := strings.IndexByte(baseFont, '+'); plus >= 0 {
		baseFont = baseFont[plus+1:]
	}
	// Extract trailing underscore-separated numeric coordinates.
	trimmed := strings.TrimSuffix(baseFont, "_")
	parts := strings.Split(trimmed, "_")
	if len(parts) < nAxes+1 {
		return
	}
	userCoords := make([]float64, nAxes)
	for i := 0; i < nAxes; i++ {
		v, err := strconv.ParseFloat(parts[len(parts)-nAxes+i], 64)
		if err != nil {
			return
		}
		userCoords[i] = v
	}
	// Map each user coordinate through BlendDesignMap into normalized [0, 1].
	norm := make([]float64, nAxes)
	for a := 0; a < nAxes; a++ {
		u := userCoords[a]
		if a < len(t.blendDesignMap) && len(t.blendDesignMap[a]) >= 2 {
			dm := t.blendDesignMap[a]
			switch {
			case u <= dm[0][0]:
				norm[a] = dm[0][1]
			case u >= dm[len(dm)-1][0]:
				norm[a] = dm[len(dm)-1][1]
			default:
				for k := 1; k < len(dm); k++ {
					if u <= dm[k][0] {
						span := dm[k][0] - dm[k-1][0]
						frac := 0.0
						if span != 0 {
							frac = (u - dm[k-1][0]) / span
						}
						norm[a] = dm[k-1][1] + frac*(dm[k][1]-dm[k-1][1])
						break
					}
				}
			}
		} else {
			norm[a] = clamp01(u)
		}
	}
	// Compute hypercube master weights: w_m = prod_a (pos==1 ? norm[a] : 1-norm[a]).
	wv := make([]float64, len(t.blendDesignPositions))
	for m, pos := range t.blendDesignPositions {
		w := 1.0
		for a := 0; a < nAxes && a < len(pos); a++ {
			if pos[a] >= 0.5 {
				w *= norm[a]
			} else {
				w *= (1 - norm[a])
			}
		}
		wv[m] = w
	}
	t.weightVector = wv
}

// --- Type 1 Charstring Interpreter ---

const (
	maxType1Depth = 16
	maxType1Ops   = 20000
)

// outline runs glyph gid's Type 1 charstring and returns its outline.
func (t *type1Outlines) outline(gid uint16) *glyphOutline {
	return t.outlineWithSeac(gid, true)
}

func (t *type1Outlines) outlineWithSeac(gid uint16, allowSeac bool) *glyphOutline {
	if int(gid) >= len(t.charstrings) {
		return nil
	}
	r := &type1Run{font: t, inSeac: !allowSeac}
	r.exec(t.charstrings[gid], 0)
	r.closeContour()
	if len(r.out.contours) == 0 {
		return nil
	}
	return &r.out
}

type type1Run struct {
	font *type1Outlines

	stack   []float64
	psStack []float64 // PostScript stack for callothersubr / pop
	out     glyphOutline
	cur     glyphContour
	x, y    float64
	sbx     float64
	ops     int
	done    bool
	inSeac  bool

	// Flex state (OtherSubrs 1 / 2 / 0).
	inFlex  bool
	flexX   float64
	flexY   float64
	flexPts [][2]float64

	// Multiple Master Type 1 BuildCharArray (OtherSubr 19 / storewv).
	buildCharArray [32]float64
}

func (r *type1Run) closeContour() {
	if len(r.cur.pts) > 0 {
		r.out.contours = append(r.out.contours, r.cur)
		r.cur = glyphContour{}
	}
}

func (r *type1Run) moveTo(x, y float64) {
	if r.inFlex {
		// Per Adobe Type 1 §7.2, rmoveto/hmoveto/vmoveto during Flex only
		// accumulate the current flex position; OtherSubr 2 records each point.
		r.flexX, r.flexY = x, y
		return
	}
	r.closeContour()
	r.x, r.y = x, y
	r.cur.pts = append(r.cur.pts, glyphPoint{x: x, y: y, on: true})
}

func (r *type1Run) lineTo(x, y float64) {
	r.x, r.y = x, y
	r.cur.pts = append(r.cur.pts, glyphPoint{x: x, y: y, on: true})
}

func (r *type1Run) curveTo(x1, y1, x2, y2, x3, y3 float64) {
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

func (r *type1Run) exec(cs []byte, depth int) {
	if depth > maxType1Depth || r.done {
		return
	}
	for i := 0; i < len(cs) && !r.done; {
		r.ops++
		if r.ops > maxType1Ops {
			r.done = true
			return
		}
		b := cs[i]
		if b >= 32 {
			var v float64
			switch {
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
			default: // 255: 4-byte signed integer (unlike Type 2's 16.16 fixed)
				if i+5 > len(cs) {
					return
				}
				v = float64(int32(be32(cs, i+1)))
				i += 5
			}
			if len(r.stack) < 128 {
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
		case 1, 3, 0xC00, 0xC01, 0xC02: // hstem, vstem, dotsection, vstem3, hstem3
			r.stack = r.stack[:0]

		case 13: // hsbw: sbx wx
			if len(r.stack) >= 2 {
				r.sbx = r.stack[0]
				r.x, r.y = r.sbx, 0
			}
			r.stack = r.stack[:0]

		case 0xC07: // sbw: sbx sby wx wy
			if len(r.stack) >= 4 {
				r.sbx = r.stack[0]
				r.x, r.y = r.stack[0], r.stack[1]
			}
			r.stack = r.stack[:0]

		case 21: // rmoveto
			if len(r.stack) >= 2 {
				bx, by := r.x, r.y
				if r.inFlex {
					bx, by = r.flexX, r.flexY
				}
				r.moveTo(bx+r.stack[0], by+r.stack[1])
			}
			r.stack = r.stack[:0]

		case 22: // hmoveto
			if len(r.stack) >= 1 {
				bx, by := r.x, r.y
				if r.inFlex {
					bx, by = r.flexX, r.flexY
				}
				r.moveTo(bx+r.stack[0], by)
			}
			r.stack = r.stack[:0]

		case 4: // vmoveto
			if len(r.stack) >= 1 {
				bx, by := r.x, r.y
				if r.inFlex {
					bx, by = r.flexX, r.flexY
				}
				r.moveTo(bx, by+r.stack[0])
			}
			r.stack = r.stack[:0]

		case 5: // rlineto
			if len(r.stack) >= 2 {
				r.lineTo(r.x+r.stack[0], r.y+r.stack[1])
			}
			r.stack = r.stack[:0]

		case 6: // hlineto
			if len(r.stack) >= 1 {
				r.lineTo(r.x+r.stack[0], r.y)
			}
			r.stack = r.stack[:0]

		case 7: // vlineto
			if len(r.stack) >= 1 {
				r.lineTo(r.x, r.y+r.stack[0])
			}
			r.stack = r.stack[:0]

		case 8: // rrcurveto
			if len(r.stack) >= 6 {
				x1, y1 := r.x+r.stack[0], r.y+r.stack[1]
				x2, y2 := x1+r.stack[2], y1+r.stack[3]
				r.curveTo(x1, y1, x2, y2, x2+r.stack[4], y2+r.stack[5])
			}
			r.stack = r.stack[:0]

		case 30: // vhcurveto: dy1 dx2 dy2 dx3
			if len(r.stack) >= 4 {
				x1, y1 := r.x, r.y+r.stack[0]
				x2, y2 := x1+r.stack[1], y1+r.stack[2]
				r.curveTo(x1, y1, x2, y2, x2+r.stack[3], y2)
			}
			r.stack = r.stack[:0]

		case 31: // hvcurveto: dx1 dx2 dy2 dy3
			if len(r.stack) >= 4 {
				x1, y1 := r.x+r.stack[0], r.y
				x2, y2 := x1+r.stack[1], y1+r.stack[2]
				r.curveTo(x1, y1, x2, y2, x2, y2+r.stack[3])
			}
			r.stack = r.stack[:0]

		case 9: // closepath (Type 1 keeps the current point!)
			r.closeContour()
			r.stack = r.stack[:0]

		case 10: // callsubr (Type 1 has no bias)
			if len(r.stack) == 0 {
				break
			}
			idx := int(r.stack[len(r.stack)-1])
			r.stack = r.stack[:len(r.stack)-1]
			if idx >= 0 && idx < len(r.font.subrs) {
				r.exec(r.font.subrs[idx], depth+1)
			}

		case 11: // return
			return

		case 14: // endchar
			r.closeContour()
			r.done = true
			return

		case 0xC06: // seac: asb adx ady bchar achar
			if len(r.stack) >= 5 && !r.inSeac {
				asb := r.stack[0]
				adx, ady := r.stack[1], r.stack[2]
				bchar, achar := int(r.stack[3]), int(r.stack[4])
				r.inSeac = true
				r.closeContour()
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
							dx := adx - asb + r.sbx
							for _, cont := range ao.contours {
								shifted := glyphContour{pts: make([]glyphPoint, len(cont.pts))}
								for k, pt := range cont.pts {
									shifted.pts[k] = glyphPoint{x: pt.x + dx, y: pt.y + ady, on: pt.on}
								}
								r.out.contours = append(r.out.contours, shifted)
							}
						}
					}
				}
			}
			r.done = true
			return

		case 0xC0C: // div: num1 num2 -> num1/num2
			if len(r.stack) >= 2 {
				n := len(r.stack)
				if r.stack[n-1] != 0 {
					r.stack[n-2] /= r.stack[n-1]
				} else {
					r.stack[n-2] = 0
				}
				r.stack = r.stack[:n-1]
			}

		case 0xC10: // callothersubr: arg1..argN n othersubr#
			if len(r.stack) < 2 {
				r.stack = r.stack[:0]
				break
			}
			n := len(r.stack)
			other := int(r.stack[n-1])
			argCount := int(r.stack[n-2])
			r.stack = r.stack[:n-2]
			if argCount < 0 {
				argCount = 0
			}
			if argCount > len(r.stack) {
				argCount = len(r.stack)
			}
			args := append([]float64(nil), r.stack[len(r.stack)-argCount:]...)
			r.stack = r.stack[:len(r.stack)-argCount]

			r.psStack = r.psStack[:0]
			switch other {
			case 1: // begin Flex
				r.inFlex = true
				r.flexX, r.flexY = r.x, r.y
				r.flexPts = r.flexPts[:0]
			case 2: // Flex point marker: record current accumulated flex position
				if r.inFlex && len(r.flexPts) < 16 {
					r.flexPts = append(r.flexPts, [2]float64{r.flexX, r.flexY})
				}
			case 0: // end Flex: args = [flexHeight, finalX, finalY]
				if r.inFlex && len(r.flexPts) >= 7 {
					p := r.flexPts
					r.curveTo(p[1][0], p[1][1], p[2][0], p[2][1], p[3][0], p[3][1])
					r.curveTo(p[4][0], p[4][1], p[5][0], p[5][1], p[6][0], p[6][1])
				}
				r.inFlex = false
				r.flexPts = r.flexPts[:0]
				if len(args) >= 3 {
					// First pop returns finalX, second returns finalY.
					r.psStack = append(r.psStack, args[2], args[1])
				}
			case 3: // hint replacement: leave subr# for following "pop callsubr"
				if len(args) >= 1 {
					r.psStack = append(r.psStack, args[0])
				}
			case 14, 15, 16, 17, 18: // Multiple Master Type 1 Blend (1, 2, 3, 4, 6 values)
				numVals := []int{1, 2, 3, 4, 6}[other-14]
				wv := r.font.weightVector
				numMasters := len(wv)
				if numMasters < 2 && numVals > 0 && len(args)%numVals == 0 && len(args)/numVals >= 2 {
					numMasters = len(args) / numVals
					wv = make([]float64, numMasters)
					wv[0] = 1
				}
				if numMasters >= 2 && len(args) >= numVals*numMasters {
					// Adobe TN #5015 §4.3.5: first numVals are base values for
					// master 0; then for each value j, (numMasters-1) deltas
					// weighted by WeightVector[1..numMasters-1].
					blended := make([]float64, numVals)
					for j := 0; j < numVals; j++ {
						val := args[j]
						deltaOff := numVals + j*(numMasters-1)
						for m := 1; m < numMasters; m++ {
							val += args[deltaOff+m-1] * wv[m]
						}
						blended[j] = val
					}
					// Push in reverse so successive `pop`s deliver blended[0], blended[1], ...
					for j := numVals - 1; j >= 0; j-- {
						r.psStack = append(r.psStack, blended[j])
					}
				}
			case 19: // Multiple Master storewv: copy WeightVector into BuildCharArray at offset
				if len(args) >= 1 {
					off := int(args[0])
					for m, w := range r.font.weightVector {
						if off+m >= 0 && off+m < len(r.buildCharArray) {
							r.buildCharArray[off+m] = w
						}
					}
				}
			default:
				// Generic PostScript OtherSubr convention: push args onto psStack
				// in reverse so pop retrieves arg1 first, then arg2, ...
				for k := len(args) - 1; k >= 0; k-- {
					r.psStack = append(r.psStack, args[k])
				}
			}

		case 0xC11: // pop (from PostScript stack to Type 1 stack)
			if len(r.psStack) > 0 && len(r.stack) < 128 {
				r.stack = append(r.stack, r.psStack[len(r.psStack)-1])
				r.psStack = r.psStack[:len(r.psStack)-1]
			}

		case 0xC21: // setcurrentpoint: x y
			if len(r.stack) >= 2 {
				r.x, r.y = r.stack[0], r.stack[1]
			}
			r.stack = r.stack[:0]

		default:
			r.stack = r.stack[:0]
		}
	}
}
