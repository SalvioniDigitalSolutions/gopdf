package gopdf

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// fontProgramProblem says why the font program the font descriptor fd
// embeds cannot be used, or "" when it is sound or fd embeds none.
// PDF/A requires embedded font programs to be valid (ISO 19005-2
// §6.2.11.4.1); a damaged one copied from the input still counted as
// embedded and passed.
//
// The check is structural and lenient, so that programs readers draw are
// not refused: a TrueType program needs its table directory, the head,
// maxp, loca and glyf tables inside the data and a head table with its
// magic number (no cmap: CID-keyed subsets leave it out); an OpenType
// program the same with CFF or CFF2 outlines in place of loca and glyf; a
// bare CFF program must parse; a Type 1 program must start as one, with
// /Length1 and /Length2 inside the data.
func fontProgramProblem(resolve func(any) any, decode func(*rawStream) ([]byte, error), fd Dict) string {
	for _, key := range []Name{"FontFile", "FontFile2", "FontFile3"} {
		stm, ok := resolve(fd[key]).(*rawStream)
		if !ok || stm == nil {
			continue
		}
		data, err := decode(stm)
		if err != nil {
			return fmt.Sprintf("its /%s stream cannot be decoded", key)
		}
		var p string
		switch key {
		case "FontFile":
			l1, _ := toInt(resolve(stm.dict["Length1"]))
			l2, _ := toInt(resolve(stm.dict["Length2"]))
			p = type1ProgramProblem(data, l1, l2)
		case "FontFile2":
			p = sfntProgramProblem(data)
		case "FontFile3":
			if sub, _ := resolve(stm.dict["Subtype"]).(Name); sub == "OpenType" {
				p = sfntProgramProblem(data)
			} else if _, err := parseCFFOutlines(data); err != nil {
				p = "is not a CFF program that can be read"
			}
		}
		if p != "" {
			return fmt.Sprintf("its /%s %s", key, p)
		}
		return ""
	}
	return ""
}

// sfntProgramProblem checks a TrueType or OpenType program's table
// directory and the tables needed to draw its glyphs.
func sfntProgramProblem(data []byte) string {
	if len(data) < 12 {
		return "is too short to be a font program"
	}
	base := 0
	if string(data[:4]) == "ttcf" {
		if len(data) < 16 {
			return "is too short to be a font collection"
		}
		base = int(binary.BigEndian.Uint32(data[12:16]))
		if base < 0 || base+12 > len(data) {
			return "names a font outside the collection"
		}
	}
	cff := false
	switch binary.BigEndian.Uint32(data[base:]) {
	case 0x00010000, 0x74727565: // 1.0, 'true'
	case 0x4F54544F: // 'OTTO'
		cff = true
	default:
		return "does not start as a TrueType or OpenType program"
	}
	n := int(binary.BigEndian.Uint16(data[base+4:]))
	if base+12+n*16 > len(data) {
		return "is cut off inside its table directory"
	}
	tables := map[string][]byte{}
	for i := 0; i < n; i++ {
		rec := data[base+12+i*16:]
		off, length := int64(binary.BigEndian.Uint32(rec[8:])), int64(binary.BigEndian.Uint32(rec[12:]))
		tag := string(rec[:4])
		if off+length > int64(len(data)) {
			// Only the tables needed below must be whole.
			tables[tag] = nil
			continue
		}
		tables[tag] = data[off : off+length]
	}
	need := []string{"head", "maxp", "loca", "glyf"}
	if cff {
		need = []string{"head", "maxp"}
		if tables["CFF "] == nil && tables["CFF2"] == nil {
			return "has no whole CFF outline table"
		}
	}
	for _, tag := range need {
		t, ok := tables[tag]
		if !ok {
			return fmt.Sprintf("has no %q table", tag)
		}
		if t == nil {
			return fmt.Sprintf("is cut off inside its %q table", tag)
		}
	}
	if head := tables["head"]; len(head) < 54 || binary.BigEndian.Uint32(head[12:]) != 0x5F0F3CF5 {
		return "has a damaged \"head\" table"
	}
	if maxp := tables["maxp"]; len(maxp) < 6 || binary.BigEndian.Uint16(maxp[4:]) == 0 {
		return "has a damaged \"maxp\" table"
	}
	return ""
}

// type1ProgramProblem checks the start of a Type 1 program and the
// lengths of its parts.
func type1ProgramProblem(data []byte, length1, length2 int) string {
	if !bytes.HasPrefix(data, []byte("%!")) && !bytes.HasPrefix(data, []byte{0x80, 0x01}) {
		return "does not start as a Type 1 program"
	}
	if length1 < 0 || length2 < 0 || length1 > len(data) || length1+length2 > len(data) {
		return "is shorter than its /Length1 and /Length2 say"
	}
	return ""
}

// readerFontProgramProblem is fontProgramProblem for a font descriptor
// read from r.
func readerFontProgramProblem(r *Reader, fd Dict) string {
	return fontProgramProblem(r.resolve, func(s *rawStream) ([]byte, error) {
		return r.decodeStream(s.dict, s.data)
	}, fd)
}

// rawFontProgramProblem is fontProgramProblem for a font descriptor among
// the objects d imported.
func (d *Document) rawFontProgramProblem(fd Dict) string {
	return fontProgramProblem(d.resolveRaw, func(s *rawStream) ([]byte, error) {
		// The filter names and parameters may be indirect objects of d,
		// which a Reader cannot resolve: resolve them first.
		dict := Dict{}
		for _, k := range []Name{"Filter", "DecodeParms"} {
			switch v := d.resolveRaw(s.dict[k]).(type) {
			case Array:
				out := make(Array, len(v))
				for i, e := range v {
					out[i] = d.resolveRawDict(d.resolveRaw(e))
				}
				dict[k] = out
			case nil:
			default:
				dict[k] = d.resolveRawDict(v)
			}
		}
		return (&Reader{}).decodeStream(dict, s.data)
	}, fd)
}

// resolveRawDict returns v with the values of a dictionary resolved.
func (d *Document) resolveRawDict(v any) any {
	dict, ok := v.(Dict)
	if !ok {
		return v
	}
	out := make(Dict, len(dict))
	for k, e := range dict {
		out[k] = d.resolveRaw(e)
	}
	return out
}

// fontDescriptorOf returns the descriptor of a font dictionary, the
// descendant font's for a composite font.
func fontDescriptorOf(resolve func(any) any, dict Dict) Dict {
	target := dict
	if resolve(dict["Subtype"]) == Name("Type0") {
		if desc, ok := resolve(dict["DescendantFonts"]).(Array); ok && len(desc) > 0 {
			if sub, ok := resolve(desc[0]).(Dict); ok {
				target = sub
			}
		}
	}
	fd, _ := resolve(target["FontDescriptor"]).(Dict)
	return fd
}
