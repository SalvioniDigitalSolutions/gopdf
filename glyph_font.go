package gopdf

import (
	"strconv"
	"strings"
)

// Finding the outline for a character code.
//
// A PDF font dictionary says how text is encoded; the font program it
// carries says what the shapes are. Getting from one to the other is the
// fiddly part, and it goes a different way for each kind of font:
//
//   - A composite font addresses glyphs by CID. With a TrueType program
//     the CID becomes a glyph index through /CIDToGIDMap, which is nearly
//     always the identity. With a CID-keyed CFF program the charset says
//     which glyph carries which CID.
//   - A simple TrueType font addresses glyphs by byte, looked up in the
//     font's own character map — by Unicode where the font is text, and
//     by the code itself where the font is a symbol font, whose cmap is
//     conventionally keyed at F000.
//   - A simple PostScript font (embedded Type 1 /FontFile or bare CFF
//     /FontFile3) addresses glyphs by name through /Differences and the
//     PDF /Encoding (predefined base encoding, falling back to the font
//     program's own built-in encoding, and matching by rune for
//     non-symbolic bare CFF fonts with a named base encoding).

// glyphFont turns character codes into outlines.
type glyphFont struct {
	ttf *ttfFont
	cff *cffOutlines
	t1  *type1Outlines

	// unitScale maps font units to text space, where an em is 1.
	unitScale matrix

	cid      bool
	cidToGID []uint16 // from a /CIDToGIDMap stream
	cmap     *cmapSpec
	symbolic bool

	// encoding is the simple font's code-to-rune table, used to look a
	// glyph up in the font's character map.
	encoding *[256]rune
	// names holds the glyph names a simple font's /Differences gives,
	// which address a glyph directly where a character map cannot.
	names map[uint32]string
	// glyphNameTable maps single-byte codes to Adobe glyph names for
	// simple PostScript fonts (Type 1 and bare CFF).
	glyphNameTable [256]string
	hasGlyphNames  bool

	// cffGlyphs and cffCodes address a bare CFF program's glyphs by name:
	// each glyph by its name, and the name the program's own encoding
	// gives each code.
	cffGlyphs map[string]uint16
	cffCodes  map[int]string
	// cffRunes finds a bare CFF program's glyph by the character its
	// name stands for, where the font dictionary names a base encoding
	// that, not the program's own, says what each code is.
	cffRunes map[rune]uint16
	// baseNamed: the font dictionary names a base encoding.
	baseNamed bool

	// substituted marks a font whose shapes come from a stand-in rather
	// than from the document, in which case codes are resolved through
	// characters instead of through glyph indices.
	substituted bool
	toUnicode   map[uint32]string
	// encodingFirst marks a stand-in for a simple, non-symbolic font
	// whose dictionary states its /Encoding: there the encoding says
	// which glyph a code draws, and /ToUnicode only what a reader is
	// handed when copying it.
	encodingFirst bool
}

// loadGlyphFont reads the font program a font dictionary carries.
// It returns nil when the font has no program this package can draw.
func loadGlyphFont(r *Reader, dict Dict, substitute func(FontRequest) []byte) *glyphFont {
	target := dict
	composite := r.resolve(dict["Subtype"]) == Name("Type0")
	if composite {
		desc, ok := r.resolve(dict["DescendantFonts"]).(Array)
		if !ok || len(desc) == 0 {
			return nil
		}
		if d, ok := r.resolve(desc[0]).(Dict); ok {
			target = d
		}
	}
	fd, _ := r.resolve(target["FontDescriptor"]).(Dict)
	g := &glyphFont{cid: composite}
	if flags, ok := toInt(r.resolve(fd["Flags"])); ok {
		g.symbolic = flags&4 != 0 && flags&32 == 0
	}

	switch {
	case g.loadProgram(r, fd, "FontFile2"):
	case g.loadProgram(r, fd, "FontFile3"):
	case g.loadType1Program(r, fd, dict):
	}
	if composite {
		g.cmap = loadEncodingCMap(r, dict["Encoding"])
		g.loadCIDToGID(r, target)
	} else {
		g.encoding = fontEncoding(r, dict)
		g.names = encodingNames(r, dict["Encoding"])
		g.baseNamed = namesBaseEncoding(r, dict["Encoding"])
		if g.t1 != nil || (g.cff != nil && g.ttf == nil) {
			var base *[256]string
			switch {
			case g.t1 != nil && g.t1.hasEncoding:
				base = &g.t1.encoding
			case g.cff != nil && g.cff.hasEncoding:
				base = &g.cff.encodingNames
			case !g.symbolic:
				base = &standardEncodingNames
			}
			g.glyphNameTable = resolveEncodingGlyphNames(r, dict["Encoding"], base)
			g.hasGlyphNames = true
		}
	}
	if g.addressable() {
		return g
	}

	// The program is missing or unreadable; fall back to a caller-supplied
	// substitute addressed by character through /Encoding or /ToUnicode.
	*g = glyphFont{cid: composite, cmap: g.cmap, encoding: g.encoding, names: g.names,
		encodingFirst: !composite && !g.symbolic && r.resolve(dict["Encoding"]) != nil}
	if substitute == nil || !g.loadSubstitute(r, dict, fd, substitute) {
		return nil
	}
	return g
}

// addressable reports whether a character code can be turned into a
// glyph of the program that was loaded.
func (g *glyphFont) addressable() bool {
	if g.ttf == nil && g.cff == nil && g.t1 == nil {
		return false
	}
	if g.cid {
		return true
	}
	if g.t1 != nil {
		return len(g.t1.nameToGID) > 0
	}
	if g.cff != nil && g.ttf == nil {
		// A bare CFF is indexed by glyph name, which a name-keyed
		// program spells out and a broken one may not.
		return len(g.cffGlyphs) > 0 || len(g.cff.nameToGID) > 0
	}
	// A TrueType program can be addressed by its character map, by the
	// glyph names the document gives, or — where it has no map at all —
	// by treating the code as the index, which is what a subsetter that
	// wrote no map expects.
	return g.ttf != nil
}

// namesBaseEncoding reports an /Encoding that names a base encoding: a
// name, or a dictionary with /BaseEncoding.
func namesBaseEncoding(r *Reader, encoding any) bool {
	switch e := r.resolve(encoding).(type) {
	case Name:
		return true
	case Dict:
		_, ok := r.resolve(e["BaseEncoding"]).(Name)
		return ok
	}
	return false
}

// encodingNames reads the glyph names an /Encoding names per code.
func encodingNames(r *Reader, encoding any) map[uint32]string {
	d, ok := r.resolve(encoding).(Dict)
	if !ok {
		return nil
	}
	diff, ok := r.resolve(d["Differences"]).(Array)
	if !ok {
		return nil
	}
	out := make(map[uint32]string)
	code := 0
	for _, e := range diff {
		switch v := r.resolve(e).(type) {
		case Name:
			if code >= 0 && code < 65536 {
				out[uint32(code)] = string(v)
			}
			code++
		default:
			if n, ok := toInt(v); ok {
				code = n
			}
		}
	}
	return out
}

// namedGlyph resolves a glyph name to an index.
//
// Two things can answer: the font's own post table, which spells its
// glyph names out, and the convention by which a subsetter names a glyph
// after its number — "g3", "glyph12", "index7", "cid44". Both are the
// document and the font talking about themselves, with no built-in
// table in between.
func (g *glyphFont) namedGlyph(name string) (uint16, bool) {
	if g.ttf != nil && g.ttf.glyphNames != nil {
		if gid, ok := g.ttf.glyphNames[name]; ok {
			return gid, true
		}
	}
	for _, prefix := range []string{"g", "glyph", "index", "cid", "G"} {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		rest := name[len(prefix):]
		if rest == "" {
			continue
		}
		n, err := strconv.Atoi(rest)
		if err != nil || n < 0 || n > 65535 {
			continue
		}
		return uint16(n), true
	}
	return 0, false
}

// loadType1Program reads an embedded Type 1 (or MMType1) font program from /FontFile.
func (g *glyphFont) loadType1Program(r *Reader, fd Dict, fontDict Dict) bool {
	stm, ok := r.resolve(fd["FontFile"]).(*rawStream)
	if !ok {
		return false
	}
	data, err := r.decodeStream(stm.dict, stm.data)
	if err != nil || len(data) < 16 {
		return false
	}
	len1, _ := toInt(r.resolve(stm.dict["Length1"]))
	len2, _ := toInt(r.resolve(stm.dict["Length2"]))
	t1, err := parseType1Outlines(data, len1, len2)
	if err != nil {
		return false
	}
	if r.resolve(fontDict["Subtype"]) == Name("MMType1") {
		if bf, ok := r.resolve(fontDict["BaseFont"]).(Name); ok {
			t1.applyMMInstance(string(bf))
		}
	}
	g.t1 = t1
	g.unitScale = t1.fontMatrix
	return true
}

// loadProgram reads one font-file entry and keeps whatever outlines it
// finds.
func (g *glyphFont) loadProgram(r *Reader, fd Dict, key Name) bool {
	stm, ok := r.resolve(fd[key]).(*rawStream)
	if !ok {
		return false
	}
	data, err := r.decodeStream(stm.dict, stm.data)
	if err != nil || len(data) < 4 {
		return false
	}
	// A bare CFF program starts with its own one-byte version, not an
	// sfnt tag, so the two are told apart by what the file begins with.
	tag := string(data[:4])
	sfnt := tag == "\x00\x01\x00\x00" || tag == "OTTO" || tag == "true" ||
		tag == "ttcf" || tag == "\x74\x72\x75\x65"
	if !sfnt {
		cff, err := parseCFFOutlines(data)
		if err != nil {
			return false
		}
		g.cff = cff
		g.unitScale = cff.fontMatrix
		if n := cffNamingOf(data); n != nil {
			g.cffGlyphs = make(map[string]uint16, len(n.glyphs))
			g.cffRunes = map[rune]uint16{}
			for gid, name := range n.glyphs {
				if _, dup := g.cffGlyphs[name]; name != "" && !dup {
					g.cffGlyphs[name] = uint16(gid)
				}
				if ru := glyphNameToRune(name); ru != 0 {
					if _, dup := g.cffRunes[ru]; !dup {
						g.cffRunes[ru] = uint16(gid)
					}
				}
			}
			g.cffCodes = cffCodeNames(data)
		}
		return true
	}
	f, err := parseTTF(data)
	if err != nil {
		return false
	}
	if f.cff {
		// An OpenType font with PostScript outlines keeps them in a table
		// of its own (CFF or CFF2), and its character map still applies.
		var cff *cffOutlines
		if f.cff2 {
			var coords []float64
			if f.varData != nil {
				coords = f.varData.varCoords
			}
			cff, err = parseCFF2Outlines(f.tables["CFF2"], coords)
		} else {
			cff, err = parseCFFOutlines(f.tables["CFF "])
		}
		if err != nil {
			return false
		}
		g.cff, g.ttf = cff, f
		g.unitScale = cff.fontMatrix
		return true
	}
	if f.unitsPerEm <= 0 {
		return false
	}
	g.ttf = f
	s := 1 / float64(f.unitsPerEm)
	g.unitScale = matrix{s, 0, 0, s, 0, 0}
	return true
}

// loadSubstitute asks the caller for a stand-in font program.
//
// The substitute supplies shapes and nothing else: widths still come from
// the document, so the text is spaced as the document intends. A
// composite font whose CIDs are glyph indices into a font that is no
// longer there cannot be substituted, because the numbers mean nothing
// in the replacement — unless the document says what the CIDs stand for,
// which is what ToUnicode does.
func (g *glyphFont) loadSubstitute(r *Reader, dict, fd Dict,
	substitute func(FontRequest) []byte) bool {

	data := substitute(fontRequestFor(r, dict, fd))
	if len(data) < 4 {
		return false
	}
	f, err := parseTTF(data)
	if err != nil {
		return false
	}
	if f.cff {
		var cff *cffOutlines
		if f.cff2 {
			var coords []float64
			if f.varData != nil {
				coords = f.varData.varCoords
			}
			cff, err = parseCFF2Outlines(f.tables["CFF2"], coords)
		} else {
			cff, err = parseCFFOutlines(f.tables["CFF "])
		}
		if err != nil {
			return false
		}
		g.cff = cff
		g.unitScale = cff.fontMatrix
	} else {
		if f.unitsPerEm <= 0 {
			return false
		}
		s := 1 / float64(f.unitsPerEm)
		g.unitScale = matrix{s, 0, 0, s, 0, 0}
	}
	g.ttf = f
	g.substituted = true
	g.symbolic = false // the substitute's map is a Unicode one

	// A stand-in is addressed by character, so the codes have to mean
	// characters. A simple font's /Encoding says which glyph a code
	// draws, and that is what a viewer puts on the page; /ToUnicode
	// says what the text is for copying and searching, and is the only
	// source for a composite font, for a symbol font, and for a code
	// whose glyph name means nothing here. Both are read; gid decides
	// between them.
	if tu, ok := r.resolve(dict["ToUnicode"]).(*rawStream); ok {
		if b, err := r.decodeStream(tu.dict, tu.data); err == nil {
			g.toUnicode = parseToUnicodeCMap(b)
		}
	}
	if g.cid && g.toUnicode == nil && (g.cmap == nil || !g.cmap.utf16) {
		// A composite font's codes are glyph numbers in a font that is
		// not here; without /ToUnicode (or a predefined Unicode CMap) they
		// mean nothing at all.
		return false
	}
	return true
}

// loadCIDToGID reads a composite font's mapping from CID to glyph.
func (g *glyphFont) loadCIDToGID(r *Reader, target Dict) {
	stm, ok := r.resolve(target["CIDToGIDMap"]).(*rawStream)
	if !ok {
		return // /Identity, named or absent
	}
	data, err := r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return
	}
	g.cidToGID = make([]uint16, len(data)/2)
	for i := range g.cidToGID {
		g.cidToGID[i] = be16(data, i*2)
	}
}

// gid returns the glyph a character code selects.
func (g *glyphFont) gid(code uint32) (uint16, bool) {
	if g.substituted {
		// A stand-in knows nothing of the original's glyph numbering, so
		// the code has to be turned into a character first.
		if g.ttf == nil || g.ttf.cmap == nil {
			return 0, false
		}
		var byEncoding, byToUnicode rune
		if g.encoding != nil && code < 256 {
			byEncoding = g.encoding[code]
		}
		if s := g.toUnicode[code]; s != "" {
			byToUnicode = []rune(s)[0]
		}
		// What the page shows is the glyph the encoding names. A file
		// whose /ToUnicode says something else — by a broken export or
		// on purpose — shows one text and hands out another, and a
		// rendering that followed /ToUnicode would show the text that
		// is not on the page. The encoding leads where it is the
		// document's own statement about a font that has one: not for
		// a symbol font, whose codes mean its own glyphs, and not for a
		// code given a glyph name that means nothing here, where the
		// table still holds the base encoding's guess.
		if g.encodingFirst && byEncoding != 0 {
			if name := g.names[code]; name == "" || glyphNameToRune(name) != 0 {
				if gid, ok := g.ttf.cmap[byEncoding]; ok && gid != 0 {
					return gid, true
				}
				// The stand-in lacks the glyph the encoding names — a
				// ligature, say. What /ToUnicode spells out is the
				// next best thing, below.
			}
		}
		ru := byToUnicode
		if ru == 0 {
			ru = byEncoding
		}
		if ru == 0 && g.cid && g.cmap != nil && g.cmap.utf16 {
			ru = rune(code)
		}
		if ru == 0 && !g.cid {
			ru = rune(code)
		}
		if ru == 0 {
			return 0, false
		}
		gid, ok := g.ttf.cmap[ru]
		return gid, ok && gid != 0
	}
	if g.cid {
		cid := uint16(code)
		if g.cmap != nil {
			cid = uint16(g.cmap.mapCID(code))
		}
		if g.cidToGID != nil {
			if int(cid) >= len(g.cidToGID) {
				return 0, false
			}
			return g.cidToGID[cid], true
		}
		if g.cff != nil && g.cff.charsetCIDs != nil {
			return g.cff.gidForCID(cid)
		}
		return cid, true
	}

	// Embedded Type 1 and bare CFF simple fonts address glyphs by name.
	if g.t1 != nil {
		return g.psNamedGID(code, g.t1.nameToGID, &g.t1.encoding, g.t1.hasEncoding)
	}
	if g.cff != nil && g.ttf == nil {
		lookupCFF := func(name string) (uint16, bool) {
			if name == "" || name == ".notdef" {
				return 0, false
			}
			if gid, ok := g.cffGlyphs[name]; ok {
				return gid, true
			}
			if gid, ok := g.cff.nameToGID[name]; ok {
				return gid, true
			}
			return 0, false
		}
		// An explicit /Differences entry overrides everything; if the program
		// lacks that glyph, draw nothing rather than falling back to another glyph.
		if name := g.names[code]; name != "" {
			return lookupCFF(name)
		}
		// Where the dictionary names a base encoding on a non-symbolic font,
		// resolve through that encoding's glyph names and character mapping.
		if g.baseNamed && !g.symbolic && code < 256 {
			if g.hasGlyphNames {
				if gid, ok := lookupCFF(g.glyphNameTable[code]); ok {
					return gid, true
				}
			}
			if g.encoding != nil {
				if ru := g.encoding[code]; ru != 0 {
					if gid, ok := g.cffRunes[ru]; ok {
						return gid, true
					}
				}
			}
			return 0, false
		}
		// Otherwise use the program's own encoding (or resolved table).
		if code < 256 {
			if gid, ok := lookupCFF(g.cffCodes[int(code)]); ok {
				return gid, true
			}
			if g.hasGlyphNames {
				if gid, ok := lookupCFF(g.glyphNameTable[code]); ok {
					return gid, true
				}
			}
			if g.cff.hasEncoding {
				if gid, ok := lookupCFF(g.cff.encodingNames[code]); ok {
					return gid, true
				}
			}
			if !g.hasGlyphNames && g.cff.encoding[code] != 0 {
				return g.cff.encoding[code], true
			}
		}
		return 0, false
	}
	// A name the document gave is the most direct answer there is: it
	// names the glyph rather than describing it.
	if name := g.names[code]; name != "" {
		if gid, ok := g.namedGlyph(name); ok {
			return gid, true
		}
	}
	// A simple font otherwise goes through the program's character map.
	if g.ttf != nil && len(g.ttf.cmap) > 0 {
		if g.symbolic || g.ttf.symbolCmap {
			// A symbol font's map is keyed either at F000 or at the code
			// itself, and fonts disagree about which.
			if gid, ok := g.ttf.cmap[rune(0xF000+code)]; ok && gid != 0 {
				return gid, true
			}
			if gid, ok := g.ttf.cmap[rune(code)]; ok && gid != 0 {
				return gid, true
			}
		}
		if g.encoding != nil && code < 256 {
			if ru := g.encoding[code]; ru != 0 {
				if gid, ok := g.ttf.cmap[ru]; ok && gid != 0 {
					return gid, true
				}
			}
		}
		if gid, ok := g.ttf.cmap[rune(code)]; ok && gid != 0 {
			return gid, true
		}
		if gid, ok := g.ttf.cmap[rune(0xF000+code)]; ok && gid != 0 {
			return gid, true
		}
		// A font with a map that does not mention the code has nothing
		// to say; using the code as a glyph index would draw a wrong
		// letter, which is worse than drawing none.
		return 0, false
	}
	if g.ttf != nil {
		// No character map at all. A subsetter that wrote none meant the
		// code to be the glyph index, and that is what viewers do.
		if int(code) < g.ttf.numGlyphs {
			return uint16(code), true
		}
	}
	return 0, false
}

// psNamedGID looks up a single-byte code in a PostScript font's glyph-name
// table (Type 1 or bare CFF), honouring /Differences and /Encoding first
// and the font's own built-in encoding otherwise.
func (g *glyphFont) psNamedGID(code uint32, nameToGID map[string]uint16,
	builtin *[256]string, hasBuiltin bool) (uint16, bool) {
	if len(nameToGID) == 0 {
		return 0, false
	}
	if name := g.names[code]; name != "" {
		if name == ".notdef" {
			return 0, false
		}
		gid, ok := nameToGID[name]
		return gid, ok
	}
	if code < 256 {
		if g.hasGlyphNames {
			if name := g.glyphNameTable[code]; name != "" && name != ".notdef" {
				if gid, ok := nameToGID[name]; ok {
					return gid, true
				}
			}
		} else if hasBuiltin {
			if name := builtin[code]; name != "" && name != ".notdef" {
				if gid, ok := nameToGID[name]; ok {
					return gid, true
				}
			}
		}
	}
	return 0, false
}

// outline returns a glyph's shape in font units.
func (g *glyphFont) outline(gid uint16) *glyphOutline {
	if g.t1 != nil {
		return g.t1.outline(gid)
	}
	if g.cff != nil {
		return g.cff.outline(gid)
	}
	if g.ttf != nil {
		return g.ttf.outline(gid)
	}
	return nil
}
