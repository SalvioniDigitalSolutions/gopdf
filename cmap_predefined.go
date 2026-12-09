package gopdf

import (
	"io"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Predefined CJK CMaps (ISO 32000-1 §9.7.5, Table 118), custom encoding
// CMap streams, and vertical writing mode detection (WMode, §9.7.4.3).

type cmapSpec struct {
	name     Name
	vertical bool
	utf16    bool // character codes are UTF-16BE / UCS-2 Unicode code units
	varLen   bool // 1-byte ASCII + 2-byte CJK lead bytes (Shift-JIS, Big5, GBK, EUC, UHC)
	sjis     bool // Shift-JIS half-width katakana 0xA1..0xDF are 1 byte
	// Custom CMap stream fields (when /Encoding is a CMap stream rather than a name).
	codeRanges []cmapCodeRange
	cidMap     map[uint32]uint16
}

type cmapCodeRange struct {
	lo, hi uint32
	nbytes int
}

// lookupPredefinedCMap classifies every ISO 32000-1 Table 118 predefined CMap.
func lookupPredefinedCMap(name Name) (*cmapSpec, bool) {
	s := string(name)
	if s == "" {
		return nil, false
	}
	spec := &cmapSpec{
		name:     name,
		vertical: s == "V" || strings.HasSuffix(s, "-V"),
	}
	switch {
	case s == "Identity-H" || s == "Identity-V":
		return spec, true
	case strings.HasPrefix(s, "UniGB-UCS2-"), strings.HasPrefix(s, "UniGB-UTF16-"),
		strings.HasPrefix(s, "UniCNS-UCS2-"), strings.HasPrefix(s, "UniCNS-UTF16-"),
		strings.HasPrefix(s, "UniJIS-UCS2-"), strings.HasPrefix(s, "UniJIS-UTF16-"),
		strings.HasPrefix(s, "UniKS-UCS2-"), strings.HasPrefix(s, "UniKS-UTF16-"):
		spec.utf16 = true
		return spec, true
	case strings.Contains(s, "RKSJ"):
		spec.varLen = true
		spec.sjis = true
		return spec, true
	case s == "H" || s == "V":
		return spec, true
	case strings.Contains(s, "EUC"), strings.Contains(s, "GBK"),
		strings.Contains(s, "B5"), strings.Contains(s, "UHC"):
		spec.varLen = true
		return spec, true
	}
	return nil, false
}

// loadEncodingCMap resolves a Type 0 font's /Encoding entry (either a
// predefined CMap name or an embedded CMap stream).
func loadEncodingCMap(r *Reader, encoding any) *cmapSpec {
	switch v := r.resolve(encoding).(type) {
	case Name:
		if spec, ok := lookupPredefinedCMap(v); ok {
			return spec
		}
		return &cmapSpec{name: v, vertical: v == "V" || strings.HasSuffix(string(v), "-V")}
	case *rawStream:
		spec := &cmapSpec{}
		if wm, ok := toInt(r.resolve(v.dict["WMode"])); ok && wm == 1 {
			spec.vertical = true
		}
		if use, ok := r.resolve(v.dict["UseCMap"]).(Name); ok {
			if base, ok := lookupPredefinedCMap(use); ok {
				spec.vertical = spec.vertical || base.vertical
				spec.utf16 = base.utf16
				spec.varLen = base.varLen
				spec.sjis = base.sjis
			}
		}
		if data, err := r.decodeStream(v.dict, v.data); err == nil {
			parseEncodingCMapStream(data, spec)
		}
		return spec
	}
	return nil
}

// parseEncodingCMapStream parses /WMode, begincodespacerange, begincidchar,
// and begincidrange from a Type 0 encoding CMap stream.
func parseEncodingCMapStream(data []byte, spec *cmapSpec) {
	p := &parser{data: data}
	budget := 1 << 17
	var prev any
	for {
		tok, err := p.next()
		if err == io.EOF {
			return
		}
		if err != nil {
			p.pos++
			continue
		}
		if n, ok := tok.(Name); ok && n == "WMode" {
			if v, err := p.next(); err == nil {
				if wm, ok := toInt(v); ok && wm == 1 {
					spec.vertical = true
				}
			}
			continue
		}
		op, isOp := tok.(opKeyword)
		if !isOp {
			prev = tok
			continue
		}
		_ = prev
		switch string(op) {
		case "begincodespacerange":
			for {
				lo, err1 := p.next()
				if _, done := lo.(opKeyword); done || err1 != nil {
					break
				}
				hi, err2 := p.next()
				if err2 != nil {
					break
				}
				loS, ok1 := lo.(String)
				hiS, ok2 := hi.(String)
				if ok1 && ok2 && len(loS) > 0 && len(loS) == len(hiS) && len(loS) <= 4 {
					spec.codeRanges = append(spec.codeRanges, cmapCodeRange{
						lo: beCode(loS), hi: beCode(hiS), nbytes: len(loS),
					})
				}
				if budget--; budget < 0 {
					return
				}
			}
		case "begincidchar":
			if spec.cidMap == nil {
				spec.cidMap = make(map[uint32]uint16)
			}
			for {
				src, err1 := p.next()
				if _, done := src.(opKeyword); done || err1 != nil {
					break
				}
				dst, err2 := p.next()
				if err2 != nil {
					break
				}
				if s, ok := src.(String); ok && len(s) > 0 && len(s) <= 4 {
					if cid, ok := toInt(dst); ok && cid >= 0 && cid <= 65535 {
						spec.cidMap[beCode(s)] = uint16(cid)
					}
				}
				if budget--; budget < 0 {
					return
				}
			}
		case "begincidrange":
			if spec.cidMap == nil {
				spec.cidMap = make(map[uint32]uint16)
			}
			for {
				lo, err1 := p.next()
				if _, done := lo.(opKeyword); done || err1 != nil {
					break
				}
				hi, err2 := p.next()
				dst, err3 := p.next()
				if err2 != nil || err3 != nil {
					break
				}
				loS, ok1 := lo.(String)
				hiS, ok2 := hi.(String)
				cidStart, ok3 := toInt(dst)
				if !ok1 || !ok2 || !ok3 || len(loS) == 0 || len(loS) != len(hiS) || len(loS) > 4 {
					continue
				}
				start, end := uint64(beCode(loS)), uint64(beCode(hiS))
				if end < start || end-start > 1<<16 {
					continue
				}
				for c := start; c <= end; c++ {
					cid := cidStart + int(c-start)
					if cid >= 0 && cid <= 65535 {
						spec.cidMap[uint32(c)] = uint16(cid)
					}
					if budget--; budget < 0 {
						return
					}
				}
			}
		}
	}
}

// nextCode reads the next character code from s starting at offset i,
// returning (code, bytesConsumed).
func (c *cmapSpec) nextCode(s []byte, i int) (uint32, int) {
	rem := len(s) - i
	if rem <= 0 {
		return 0, 0
	}
	if c != nil && len(c.codeRanges) > 0 {
		for n := 1; n <= 4 && n <= rem; n++ {
			var v uint32
			for k := 0; k < n; k++ {
				v = v<<8 | uint32(s[i+k])
			}
			for _, cr := range c.codeRanges {
				if cr.nbytes == n && v >= cr.lo && v <= cr.hi {
					return v, n
				}
			}
		}
	}
	if c != nil && c.varLen {
		b := s[i]
		if b < 0x80 || (c.sjis && b >= 0xA1 && b <= 0xDF) {
			return uint32(b), 1
		}
		if rem >= 2 {
			return uint32(b)<<8 | uint32(s[i+1]), 2
		}
		return uint32(b), 1
	}
	// Fixed 2-byte composite encoding (Identity-H/V, UTF-16BE, UCS-2).
	if rem >= 2 {
		return uint32(s[i])<<8 | uint32(s[i+1]), 2
	}
	return uint32(s[i]), 1
}

// mapCID turns a character code into its CID when a custom CMap stream
// defines cidchar/cidrange mappings.
func (c *cmapSpec) mapCID(code uint32) uint32 {
	if c != nil && c.cidMap != nil {
		if cid, ok := c.cidMap[code]; ok {
			return uint32(cid)
		}
	}
	return code
}

// decodeUTF16 decodes a byte slice encoded with a predefined UTF-16BE /
// UCS-2 CJK CMap (e.g. UniJIS-UTF16-H/V, UniGB-UCS2-H/V) into Unicode
// text along with per-code byte spans.
func decodePredefinedUTF16(s []byte) (string, []int) {
	var sb strings.Builder
	var spans []int
	for i := 0; i+1 < len(s); {
		u1 := uint16(s[i])<<8 | uint16(s[i+1])
		before := sb.Len()
		if u1 >= 0xD800 && u1 <= 0xDBFF && i+3 < len(s) {
			u2 := uint16(s[i+2])<<8 | uint16(s[i+3])
			if u2 >= 0xDC00 && u2 <= 0xDFFF {
				r := utf16.DecodeRune(rune(u1), rune(u2))
				sb.WriteRune(r)
				// Emit one span entry per 2-byte code unit so edit/redact's
				// codeStep=2 stays aligned for every following glyph, splitting
				// the 4-byte UTF-8 rune evenly (2, 2) so neither half appears
				// as an unmapped 0-byte hole or gets orphaned by codeSlice.
				n := sb.Len() - before
				half := n / 2
				spans = append(spans, half, n-half)
				i += 4
				continue
			}
		}
		if u1 >= 0xD800 && u1 <= 0xDFFF {
			sb.WriteRune(utf8.RuneError)
		} else {
			sb.WriteRune(rune(u1))
		}
		spans = append(spans, sb.Len()-before)
		i += 2
	}
	return sb.String(), spans
}
