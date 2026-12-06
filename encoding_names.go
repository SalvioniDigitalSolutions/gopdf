package gopdf

// Adobe / ISO 32000-1 Annex D glyph-name encoding tables.
//
// Simple PostScript fonts (Type 1, bare CFF / Type1C) and Type 3 fonts
// address glyphs by name rather than by Unicode code point. These tables
// map single-byte character codes (0..255) to standard Adobe glyph names
// for StandardEncoding, WinAnsiEncoding, MacRomanEncoding,
// MacExpertEncoding, and PDFDocEncoding, and apply a PDF /Encoding
// dictionary's /BaseEncoding and /Differences overrides.

// asciiGlyphNames maps printable ASCII codes (0x20..0x7E) to their
// Adobe glyph names (WinAnsi / MacRoman / PDFDoc base; StandardEncoding
// overrides 0x27 -> quoteright and 0x60 -> quoteleft).
var asciiGlyphNames = [128]string{
	0x20: "space", 0x21: "exclam", 0x22: "quotedbl", 0x23: "numbersign",
	0x24: "dollar", 0x25: "percent", 0x26: "ampersand", 0x27: "quotesingle",
	0x28: "parenleft", 0x29: "parenright", 0x2A: "asterisk", 0x2B: "plus",
	0x2C: "comma", 0x2D: "hyphen", 0x2E: "period", 0x2F: "slash",
	0x30: "zero", 0x31: "one", 0x32: "two", 0x33: "three",
	0x34: "four", 0x35: "five", 0x36: "six", 0x37: "seven",
	0x38: "eight", 0x39: "nine", 0x3A: "colon", 0x3B: "semicolon",
	0x3C: "less", 0x3D: "equal", 0x3E: "greater", 0x3F: "question",
	0x40: "at", 0x41: "A", 0x42: "B", 0x43: "C",
	0x44: "D", 0x45: "E", 0x46: "F", 0x47: "G",
	0x48: "H", 0x49: "I", 0x4A: "J", 0x4B: "K",
	0x4C: "L", 0x4D: "M", 0x4E: "N", 0x4F: "O",
	0x50: "P", 0x51: "Q", 0x52: "R", 0x53: "S",
	0x54: "T", 0x55: "U", 0x56: "V", 0x57: "W",
	0x58: "X", 0x59: "Y", 0x5A: "Z", 0x5B: "bracketleft",
	0x5C: "backslash", 0x5D: "bracketright", 0x5E: "asciicircum", 0x5F: "underscore",
	0x60: "grave", 0x61: "a", 0x62: "b", 0x63: "c",
	0x64: "d", 0x65: "e", 0x66: "f", 0x67: "g",
	0x68: "h", 0x69: "i", 0x6A: "j", 0x6B: "k",
	0x6C: "l", 0x6D: "m", 0x6E: "n", 0x6F: "o",
	0x70: "p", 0x71: "q", 0x72: "r", 0x73: "s",
	0x74: "t", 0x75: "u", 0x76: "v", 0x77: "w",
	0x78: "x", 0x79: "y", 0x7A: "z", 0x7B: "braceleft",
	0x7C: "bar", 0x7D: "braceright", 0x7E: "asciitilde",
}

// latin1UpperGlyphNames maps 0xA0..0xFF for WinAnsiEncoding / Latin-1.
var latin1UpperGlyphNames = [96]string{
	"space", "exclamdown", "cent", "sterling", "currency", "yen", "brokenbar", "section",
	"dieresis", "copyright", "ordfeminine", "guillemotleft", "logicalnot", "hyphen", "registered", "macron",
	"degree", "plusminus", "twosuperior", "threesuperior", "acute", "mu", "paragraph", "periodcentered",
	"cedilla", "onesuperior", "ordmasculine", "guillemotright", "onequarter", "onehalf", "threequarters", "questiondown",
	"Agrave", "Aacute", "Acircumflex", "Atilde", "Adieresis", "Aring", "AE", "Ccedilla",
	"Egrave", "Eacute", "Ecircumflex", "Edieresis", "Igrave", "Iacute", "Icircumflex", "Idieresis",
	"Eth", "Ntilde", "Ograve", "Oacute", "Ocircumflex", "Otilde", "Odieresis", "multiply",
	"Oslash", "Ugrave", "Uacute", "Ucircumflex", "Udieresis", "Yacute", "Thorn", "germandbls",
	"agrave", "aacute", "acircumflex", "atilde", "adieresis", "aring", "ae", "ccedilla",
	"egrave", "eacute", "ecircumflex", "edieresis", "igrave", "iacute", "icircumflex", "idieresis",
	"eth", "ntilde", "ograve", "oacute", "ocircumflex", "otilde", "odieresis", "divide",
	"oslash", "ugrave", "uacute", "ucircumflex", "udieresis", "yacute", "thorn", "ydieresis",
}

var (
	standardEncodingNames  = buildStandardEncodingNames()
	winAnsiEncodingNames   = buildWinAnsiEncodingNames()
	macRomanEncodingNames  = buildMacRomanEncodingNames()
	macExpertEncodingNames = buildMacExpertEncodingNames()
	pdfDocEncodingNames    = buildPDFDocEncodingNames()
)

func buildStandardEncodingNames() [256]string {
	var t [256]string
	copy(t[:128], asciiGlyphNames[:])
	t[0x27] = "quoteright"
	t[0x60] = "quoteleft"
	for code, name := range standardEncodingUpper {
		t[code] = name
	}
	return t
}

func buildWinAnsiEncodingNames() [256]string {
	var t [256]string
	copy(t[:128], asciiGlyphNames[:])
	copy(t[0xA0:], latin1UpperGlyphNames[:])
	extra := map[byte]string{
		0x80: "Euro", 0x82: "quotesinglbase", 0x83: "florin", 0x84: "quotedblbase",
		0x85: "ellipsis", 0x86: "dagger", 0x87: "daggerdbl", 0x88: "circumflex",
		0x89: "perthousand", 0x8A: "Scaron", 0x8B: "guilsinglleft", 0x8C: "OE",
		0x8E: "Zcaron", 0x91: "quoteleft", 0x92: "quoteright", 0x93: "quotedblleft",
		0x94: "quotedblright", 0x95: "bullet", 0x96: "endash", 0x97: "emdash",
		0x98: "tilde", 0x99: "trademark", 0x9A: "scaron", 0x9B: "guilsinglright",
		0x9C: "oe", 0x9E: "zcaron", 0x9F: "Ydieresis",
	}
	for code, name := range extra {
		t[code] = name
	}
	return t
}

func buildMacRomanEncodingNames() [256]string {
	var t [256]string
	copy(t[:128], asciiGlyphNames[:])
	upper := [128]string{
		"Adieresis", "Aring", "Ccedilla", "Eacute", "Ntilde", "Odieresis", "Udieresis", "aacute",
		"agrave", "acircumflex", "adieresis", "atilde", "aring", "ccedilla", "eacute", "egrave",
		"ecircumflex", "edieresis", "iacute", "igrave", "icircumflex", "idieresis", "ntilde", "oacute",
		"ograve", "ocircumflex", "odieresis", "otilde", "uacute", "ugrave", "ucircumflex", "udieresis",
		"dagger", "degree", "cent", "sterling", "section", "bullet", "paragraph", "germandbls",
		"registered", "copyright", "trademark", "acute", "dieresis", "notequal", "AE", "Oslash",
		"infinity", "plusminus", "lessequal", "greaterequal", "yen", "mu", "partialdiff", "summation",
		"product", "pi", "integral", "ordfeminine", "ordmasculine", "Omega", "ae", "oslash",
		"questiondown", "exclamdown", "logicalnot", "radical", "florin", "approxequal", "Delta", "guillemotleft",
		"guillemotright", "ellipsis", "space", "Agrave", "Atilde", "Otilde", "OE", "oe",
		"endash", "emdash", "quotedblleft", "quotedblright", "quoteleft", "quoteright", "divide", "lozenge",
		"ydieresis", "Ydieresis", "fraction", "currency", "guilsinglleft", "guilsinglright", "fi", "fl",
		"daggerdbl", "periodcentered", "quotesinglbase", "quotedblbase", "perthousand", "Acircumflex", "Ecircumflex", "Aacute",
		"Edieresis", "Egrave", "Iacute", "Icircumflex", "Idieresis", "Igrave", "Oacute", "Ocircumflex",
		"", "Ograve", "Uacute", "Ucircumflex", "Ugrave", "dotlessi", "circumflex", "tilde",
		"macron", "breve", "dotaccent", "ring", "cedilla", "hungarumlaut", "ogonek", "caron",
	}
	copy(t[0x80:], upper[:])
	return t
}

func buildMacExpertEncodingNames() [256]string {
	t := [256]string{
		0x20: "space", 0x21: "exclamsmall", 0x22: "Hungarumlautsmall", 0x23: "centoldstyle",
		0x24: "dollaroldstyle", 0x25: "dollarsuperior", 0x26: "ampersandsmall", 0x27: "Acutesmall",
		0x28: "parenleftsuperior", 0x29: "parenrightsuperior", 0x2A: "twodotenleader", 0x2B: "onedotenleader",
		0x2C: "comma", 0x2D: "hyphen", 0x2E: "period", 0x2F: "fraction",
		0x30: "zerooldstyle", 0x31: "oneoldstyle", 0x32: "twooldstyle", 0x33: "threeoldstyle",
		0x34: "fouroldstyle", 0x35: "fiveoldstyle", 0x36: "sixoldstyle", 0x37: "sevenoldstyle",
		0x38: "eightoldstyle", 0x39: "nineoldstyle", 0x3A: "colon", 0x3B: "semicolon",
		0x3D: "threequartersemdash", 0x3F: "questionsmall",
		0x44: "Ethsmall", 0x47: "onequarter", 0x48: "onehalf", 0x49: "threequarters",
		0x4A: "oneeighth", 0x4B: "threeeighths", 0x4C: "fiveeighths", 0x4D: "seveneighths",
		0x4E: "onethird", 0x4F: "twothirds",
		0x56: "ff", 0x57: "fi", 0x58: "fl", 0x59: "ffi", 0x5A: "ffl",
		0x5B: "parenleftinferior", 0x5D: "parenrightinferior", 0x5E: "Circumflexsmall", 0x5F: "hypheninferior",
		0x60: "Gravesmall", 0x61: "Asmall", 0x62: "Bsmall", 0x63: "Csmall",
		0x64: "Dsmall", 0x65: "Esmall", 0x66: "Fsmall", 0x67: "Gsmall",
		0x68: "Hsmall", 0x69: "Ismall", 0x6A: "Jsmall", 0x6B: "Ksmall",
		0x6C: "Lsmall", 0x6D: "Msmall", 0x6E: "Nsmall", 0x6F: "Osmall",
		0x70: "Psmall", 0x71: "Qsmall", 0x72: "Rsmall", 0x73: "Ssmall",
		0x74: "Tsmall", 0x75: "Usmall", 0x76: "Vsmall", 0x77: "Wsmall",
		0x78: "Xsmall", 0x79: "Ysmall", 0x7A: "Zsmall", 0x7B: "colonmonetary",
		0x7C: "onefitted", 0x7D: "rupiah", 0x7E: "Tildesmall",
		0x81: "asuperior", 0x82: "centsuperior", 0x87: "Aacutesmall", 0x88: "Agravesmall",
		0x89: "Acircumflexsmall", 0x8A: "Adieresissmall", 0x8B: "Atildesmall", 0x8C: "Aringsmall",
		0x8D: "Ccedillasmall", 0x8E: "Eacutesmall", 0x8F: "Egravesmall",
		0x90: "Ecircumflexsmall", 0x91: "Edieresissmall", 0x92: "Iacutesmall", 0x93: "Igravesmall",
		0x94: "Icircumflexsmall", 0x95: "Idieresissmall", 0x96: "Ntildesmall", 0x97: "Oacutesmall",
		0x98: "Ogravesmall", 0x99: "Ocircumflexsmall", 0x9A: "Odieresissmall", 0x9B: "Otildesmall",
		0x9C: "Uacutesmall", 0x9D: "Ugravesmall", 0x9E: "Ucircumflexsmall", 0x9F: "Udieresissmall",
		0xA1: "eightsuperior", 0xA2: "fourinferior", 0xA3: "threeinferior", 0xA4: "sixinferior",
		0xA5: "eightinferior", 0xA6: "seveninferior", 0xA7: "Scaronsmall", 0xA9: "centinferior",
		0xAA: "twoinferior", 0xAC: "Dieresissmall", 0xAE: "Caronsmall", 0xAF: "osuperior",
		0xB0: "fiveinferior", 0xB2: "commainferior", 0xB3: "periodinferior", 0xB4: "Yacutesmall",
		0xB6: "dollarinferior", 0xB9: "Thornsmall", 0xBB: "nineinferior", 0xBC: "zeroinferior",
		0xBD: "Zcaronsmall", 0xBE: "AEsmall", 0xBF: "Oslashsmall",
		0xC0: "questiondownsmall", 0xC1: "oneinferior", 0xC2: "Lslashsmall",
		0xC9: "Cedillasmall", 0xCF: "OEsmall",
		0xD0: "figuredash", 0xD1: "hyphensuperior", 0xD8: "Ydieresissmall",
		0xDA: "onesuperior", 0xDB: "twosuperior", 0xDC: "threesuperior", 0xDD: "foursuperior",
		0xDE: "fivesuperior", 0xDF: "sixsuperior", 0xE0: "sevensuperior", 0xE1: "ninesuperior",
		0xE2: "zerosuperior", 0xE4: "esuperior", 0xE5: "rsuperior", 0xE6: "tsuperior",
		0xE9: "isuperior", 0xEA: "lsuperior", 0xEB: "msuperior", 0xEC: "dsuperior",
		0xED: "nsuperior", 0xEE: "ssuperior", 0xEF: "bsuperior",
		0xF6: "Macronsmall", 0xF7: "Brevesmall", 0xF8: "Dotaccentsmall",
		0xFA: "Ringsmall", 0xFC: "Ogoneksmall",
	}
	return t
}

func buildPDFDocEncodingNames() [256]string {
	var t [256]string
	copy(t[:128], asciiGlyphNames[:])
	copy(t[0xA0:], latin1UpperGlyphNames[:])
	extra := map[byte]string{
		0x18: "breve", 0x19: "caron", 0x1A: "circumflex", 0x1B: "dotaccent",
		0x1C: "hungarumlaut", 0x1D: "ogonek", 0x1E: "ring", 0x1F: "tilde",
		0x80: "bullet", 0x81: "dagger", 0x82: "daggerdbl", 0x83: "ellipsis",
		0x84: "emdash", 0x85: "endash", 0x86: "florin", 0x87: "fraction",
		0x88: "guilsinglleft", 0x89: "guilsinglright", 0x8A: "minus", 0x8B: "perthousand",
		0x8C: "quotedblbase", 0x8D: "quotedblleft", 0x8E: "quotedblright", 0x8F: "quoteleft",
		0x90: "quoteright", 0x91: "quotesinglbase", 0x92: "trademark", 0x93: "fi",
		0x94: "fl", 0x95: "Lslash", 0x96: "OE", 0x97: "Scaron",
		0x98: "Ydieresis", 0x99: "Zcaron", 0x9A: "dotlessi", 0x9B: "lslash",
		0x9C: "oe", 0x9D: "scaron", 0x9E: "zcaron", 0xA0: "Euro",
	}
	for code, name := range extra {
		t[code] = name
	}
	return t
}

// namedEncodingTable returns the 256-entry glyph name table for a PDF
// predefined encoding name, or nil if unknown.
func namedEncodingTable(name Name) *[256]string {
	switch name {
	case "StandardEncoding":
		return &standardEncodingNames
	case "WinAnsiEncoding":
		return &winAnsiEncodingNames
	case "MacRomanEncoding":
		return &macRomanEncodingNames
	case "MacExpertEncoding":
		return &macExpertEncodingNames
	case "PDFDocEncoding":
		return &pdfDocEncodingNames
	default:
		return nil
	}
}

// resolveEncodingGlyphNames resolves a PDF font's /Encoding (a predefined
// name or a dictionary with optional /BaseEncoding and /Differences) into
// a 256-entry byte-to-glyph-name table, falling back to fallback (which
// may be nil for fonts whose encoding starts empty, e.g. Type 3).
func resolveEncodingGlyphNames(r *Reader, encoding any, fallback *[256]string) [256]string {
	var table [256]string
	if fallback != nil {
		table = *fallback
	}
	switch v := r.resolve(encoding).(type) {
	case Name:
		if base := namedEncodingTable(v); base != nil {
			table = *base
		}
	case Dict:
		if baseName, ok := r.resolve(v["BaseEncoding"]).(Name); ok {
			if base := namedEncodingTable(baseName); base != nil {
				table = *base
			}
		}
		if diffs, ok := r.resolve(v["Differences"]).(Array); ok {
			code := 0
			for _, e := range diffs {
				switch item := r.resolve(e).(type) {
				case Name:
					if code >= 0 && code < 256 {
						table[code] = string(item)
					}
					code++
				default:
					if n, ok := toInt(item); ok {
						code = n
					}
				}
			}
		}
	}
	return table
}
