package gopdf

import (
	"errors"
	"unicode"
)

// Pure-Go RFC 4013 SASLprep + Unicode NFKC password normalization for PDF 2.0
// R=6 encryption (ISO 32000-2 §7.6.3.3.2). Zero external dependencies.

var errSASLprepProhibited = errors.New("gopdf: password contains SASLprep-prohibited character")

// saslprepPassword applies RFC 4013 SASLprep (map, NFKC normalize, prohibit
// check) and truncates the resulting UTF-8 encoding to 127 bytes as required
// by ISO 32000-2 §7.6.3.3.2.
func saslprepPassword(s string) ([]byte, error) {
	prep, err := saslprep(s)
	if err != nil {
		return nil, err
	}
	b := []byte(prep)
	if len(b) > 127 {
		b = b[:127]
	}
	return b, nil
}

// saslprep normalizes s according to RFC 4013 (SASLprep).
func saslprep(s string) (string, error) {
	// Step 1: Map (RFC 4013 §2.1).
	var mapped []rune
	for _, r := range s {
		if isSASLMapToNothing(r) {
			continue
		}
		if isSASLNonASCIISpace(r) {
			mapped = append(mapped, ' ')
			continue
		}
		mapped = append(mapped, r)
	}

	// Step 2: Unicode NFKC normalization (RFC 4013 §2.2).
	norm := normalizeNFKC(mapped)

	// Step 3: Prohibit check (RFC 4013 §2.3) + bidirectional check (§2.4).
	hasRandAL := false
	hasL := false
	for i, r := range norm {
		if isSASLProhibited(r) {
			return "", errSASLprepProhibited
		}
		if isRandALCat(r) {
			hasRandAL = true
			if i == 0 || i == len(norm)-1 {
				// ok at boundary
			}
		} else if unicode.Is(unicode.Latin, r) || unicode.Is(unicode.Greek, r) || unicode.Is(unicode.Cyrillic, r) {
			hasL = true
		}
	}
	if hasRandAL {
		if hasL || !isRandALCat(norm[0]) || !isRandALCat(norm[len(norm)-1]) {
			return "", errSASLprepProhibited
		}
	}
	return string(norm), nil
}

// RFC 3454 Table B.1: Commonly mapped to nothing.
func isSASLMapToNothing(r rune) bool {
	switch r {
	case 0x00AD, 0x034F, 0x1806, 0x200B, 0x200C, 0x200D, 0x2060, 0xFEFF:
		return true
	}
	return (r >= 0x180B && r <= 0x180D) || (r >= 0xFE00 && r <= 0xFE0F)
}

// RFC 3454 Table C.1.2: Non-ASCII space characters mapped to U+0020.
func isSASLNonASCIISpace(r rune) bool {
	switch r {
	case 0x00A0, 0x1680, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200B
}

// RFC 4013 §2.3 prohibited output tables (C.1.2, C.2.1, C.2.2, C.3..C.9).
func isSASLProhibited(r rune) bool {
	switch {
	case r <= 0x001F || r == 0x007F: // C.2.1 ASCII control
		return true
	case r >= 0x0080 && r <= 0x009F: // C.2.2 Non-ASCII control
		return true
	case r == 0x06DD || r == 0x070F || r == 0x180E || r == 0x2028 || r == 0x2029:
		return true
	case r >= 0x2061 && r <= 0x2063:
		return true
	case r >= 0x206A && r <= 0x206F:
		return true
	case r >= 0xFFF9 && r <= 0xFFFD: // C.2.2 / C.6
		return true
	case r >= 0xE000 && r <= 0xF8FF: // C.3 Private use
		return true
	case r >= 0xF0000 && r <= 0xFFFFD:
		return true
	case r >= 0x100000 && r <= 0x10FFFD:
		return true
	case r >= 0xFDD0 && r <= 0xFDEF: // C.4 Non-character
		return true
	case (r&0xFFFF) == 0xFFFE || (r&0xFFFF) == 0xFFFF: // C.4 Non-character
		return true
	case r >= 0xD800 && r <= 0xDFFF: // C.5 Surrogates
		return true
	case r >= 0x2FF0 && r <= 0x2FFB: // C.6 Ideographic description
		return true
	case r == 0x0340 || r == 0x0341 || r == 0x200E || r == 0x200F: // C.8
		return true
	case r >= 0x202A && r <= 0x202E: // C.8 BiDi overrides
		return true
	case r >= 0xE0001 && r <= 0xE007F: // C.9 Tagging
		return true
	}
	return false
}

func isRandALCat(r rune) bool {
	return (r >= 0x05BE && r <= 0x08FF) || (r >= 0xFB1D && r <= 0xFDFF) || (r >= 0xFE70 && r <= 0xFEFC)
}

// --- Pure-Go Unicode NFKC (Compatibility Decomposition + Canonical Ordering + Composition) ---

const (
	hangulSBase  = 0xAC00
	hangulLBase  = 0x1100
	hangulVBase  = 0x1161
	hangulTBase  = 0x11A7
	hangulLCount = 19
	hangulVCount = 21
	hangulTCount = 28
	hangulNCount = hangulVCount * hangulTCount
	hangulSCount = hangulLCount * hangulNCount
)

func normalizeNFKC(in []rune) []rune {
	// 1. Recursive NFKD decomposition.
	decomp := make([]rune, 0, len(in))
	var pushDecomp func(r rune)
	pushDecomp = func(r rune) {
		// Hangul algorithmic decomposition.
		if r >= hangulSBase && r < hangulSBase+hangulSCount {
			sIdx := r - hangulSBase
			l := hangulLBase + sIdx/hangulNCount
			v := hangulVBase + (sIdx%hangulNCount)/hangulTCount
			t := hangulTBase + sIdx%hangulTCount
			decomp = append(decomp, l, v)
			if t != hangulTBase {
				decomp = append(decomp, t)
			}
			return
		}
		// Fullwidth ASCII forms (U+FF01..U+FF5E -> U+0021..U+007E).
		if r >= 0xFF01 && r <= 0xFF5E {
			decomp = append(decomp, r-0xFEE0)
			return
		}
		if seq, ok := nfkdMap[r]; ok {
			for _, sub := range seq {
				pushDecomp(sub)
			}
			return
		}
		decomp = append(decomp, r)
	}
	for _, r := range in {
		pushDecomp(r)
	}

	// 2. Canonical ordering of non-starter combining marks by CCC.
	// Use O(n) stable counting sort within each contiguous non-starter run so
	// pathological long runs of combining marks never go quadratic.
	for i := 0; i < len(decomp); {
		if combiningClass(decomp[i]) == 0 {
			i++
			continue
		}
		start := i
		for i < len(decomp) && combiningClass(decomp[i]) != 0 {
			i++
		}
		if i-start > 1 {
			stableSortByCCC(decomp[start:i])
		}
	}

	// 3. Canonical composition (NFC pass).
	if len(decomp) < 2 {
		return decomp
	}
	out := make([]rune, 0, len(decomp))
	starterIdx := -1
	lastCC := -1
	for _, ch := range decomp {
		cc := combiningClass(ch)
		if starterIdx >= 0 && (lastCC < cc || lastCC == 0) {
			if comp, ok := canonicalCompose(out[starterIdx], ch); ok {
				out[starterIdx] = comp
				continue
			}
		}
		if cc == 0 {
			starterIdx = len(out)
			lastCC = 0
		} else {
			lastCC = cc
		}
		out = append(out, ch)
	}
	return out
}

// stableSortByCCC performs a stable O(n) sort of a contiguous run of
// non-starter runes by their Unicode Canonical Combining Class (1..254).
func stableSortByCCC(run []rune) {
	if len(run) <= 16 {
		for i := 1; i < len(run); i++ {
			c := combiningClass(run[i])
			for j := i; j > 0 && combiningClass(run[j-1]) > c; j-- {
				run[j-1], run[j] = run[j], run[j-1]
			}
		}
		return
	}
	var counts [256]int
	for _, r := range run {
		c := combiningClass(r)
		if c < 0 {
			c = 0
		} else if c > 255 {
			c = 255
		}
		counts[c]++
	}
	var pos [256]int
	total := 0
	for i := range counts {
		pos[i] = total
		total += counts[i]
	}
	tmp := make([]rune, len(run))
	for _, r := range run {
		c := combiningClass(r)
		if c < 0 {
			c = 0
		} else if c > 255 {
			c = 255
		}
		tmp[pos[c]] = r
		pos[c]++
	}
	copy(run, tmp)
}

func canonicalCompose(a, b rune) (rune, bool) {
	// Hangul L + V -> LV
	if a >= hangulLBase && a < hangulLBase+hangulLCount &&
		b >= hangulVBase && b < hangulVBase+hangulVCount {
		return hangulSBase + ((a-hangulLBase)*hangulVCount+(b-hangulVBase))*hangulTCount, true
	}
	// Hangul LV + T -> LVT
	if a >= hangulSBase && a < hangulSBase+hangulSCount && (a-hangulSBase)%hangulTCount == 0 &&
		b > hangulTBase && b < hangulTBase+hangulTCount {
		return a + (b - hangulTBase), true
	}
	comp, ok := nfcComposeMap[[2]rune{a, b}]
	return comp, ok
}

// combiningClass returns the Unicode Canonical Combining Class (CCC) for
// common combining diacritical marks.
func combiningClass(r rune) int {
	switch r {
	case 0x0334, 0x0335, 0x0336, 0x0337, 0x0338: // overlay
		return 1
	case 0x0327, 0x0328: // cedilla, ogonek
		return 202
	case 0x031B: // horn
		return 216
	case 0x0323, 0x0324, 0x0325, 0x0326, 0x0329, 0x032D, 0x032E, 0x0330, 0x0331, 0x0332: // below
		return 220
	case 0x0300, 0x0301, 0x0302, 0x0303, 0x0304, 0x0305, 0x0306, 0x0307, 0x0308,
		0x0309, 0x030A, 0x030B, 0x030C, 0x030D, 0x030E, 0x030F, 0x0310, 0x0311,
		0x0312, 0x0313, 0x0314, 0x0342, 0x0343, 0x0344: // above
		return 230
	case 0x0345: // Greek ypogegrammeni
		return 240
	}
	return 0
}

// nfkdMap holds canonical and compatibility decompositions for Latin-1,
// Latin Extended-A, common Greek/Cyrillic, superscripts/subscripts, fractions,
// ligatures, and symbols.
var nfkdMap = map[rune][]rune{
	// Compatibility mappings (NFKD)
	0x00A8: {' ', 0x0308},
	0x00AA: {'a'},
	0x00AF: {' ', 0x0304},
	0x00B2: {'2'},
	0x00B3: {'3'},
	0x00B4: {' ', 0x0301},
	0x00B5: {0x03BC}, // micro -> mu
	0x00B8: {' ', 0x0327},
	0x00B9: {'1'},
	0x00BA: {'o'},
	0x00BC: {'1', 0x2044, '4'},
	0x00BD: {'1', 0x2044, '2'},
	0x00BE: {'3', 0x2044, '4'},
	0x0132: {'I', 'J'},
	0x0133: {'i', 'j'},
	0x013F: {'L', 0x00B7},
	0x0140: {'l', 0x00B7},
	0x0149: {0x02BC, 'n'},
	0x017F: {'s'},
	0x01C4: {'D', 0x017D},
	0x01C5: {'D', 0x017E},
	0x01C6: {'d', 0x017E},
	0x01C7: {'L', 'J'},
	0x01C8: {'L', 'j'},
	0x01C9: {'l', 'j'},
	0x01CA: {'N', 'J'},
	0x01CB: {'N', 'j'},
	0x01CC: {'n', 'j'},
	0x01F1: {'D', 'Z'},
	0x01F2: {'D', 'z'},
	0x01F3: {'d', 'z'},
	0x2070: {'0'}, 0x2074: {'4'}, 0x2075: {'5'}, 0x2076: {'6'}, 0x2077: {'7'}, 0x2078: {'8'}, 0x2079: {'9'},
	0x2080: {'0'}, 0x2081: {'1'}, 0x2082: {'2'}, 0x2083: {'3'}, 0x2084: {'4'},
	0x2085: {'5'}, 0x2086: {'6'}, 0x2087: {'7'}, 0x2088: {'8'}, 0x2089: {'9'},
	0x2103: {'°', 'C'},
	0x2109: {'°', 'F'},
	0x2116: {'N', 'o'},
	0x2120: {'S', 'M'},
	0x2122: {'T', 'M'},
	0x2126: {0x03A9}, // Ohm -> Omega
	0x212A: {'K'},    // Kelvin -> K
	0x212B: {'A', 0x030A},
	0xFB00: {'f', 'f'},
	0xFB01: {'f', 'i'},
	0xFB02: {'f', 'l'},
	0xFB03: {'f', 'f', 'i'},
	0xFB04: {'f', 'f', 'l'},
	0xFB05: {'s', 't'},
	0xFB06: {'s', 't'},
}

// canonicalPairs lists (composed, base, combining) entries used to populate BOTH
// nfkdMap (canonical decomposition) and nfcComposeMap (canonical composition).
var canonicalPairs = [][3]rune{
	// Latin-1 Supplement
	{0x00C0, 'A', 0x0300}, {0x00C1, 'A', 0x0301}, {0x00C2, 'A', 0x0302}, {0x00C3, 'A', 0x0303},
	{0x00C4, 'A', 0x0308}, {0x00C5, 'A', 0x030A}, {0x00C7, 'C', 0x0327},
	{0x00C8, 'E', 0x0300}, {0x00C9, 'E', 0x0301}, {0x00CA, 'E', 0x0302}, {0x00CB, 'E', 0x0308},
	{0x00CC, 'I', 0x0300}, {0x00CD, 'I', 0x0301}, {0x00CE, 'I', 0x0302}, {0x00CF, 'I', 0x0308},
	{0x00D1, 'N', 0x0303},
	{0x00D2, 'O', 0x0300}, {0x00D3, 'O', 0x0301}, {0x00D4, 'O', 0x0302}, {0x00D5, 'O', 0x0303}, {0x00D6, 'O', 0x0308},
	{0x00D9, 'U', 0x0300}, {0x00DA, 'U', 0x0301}, {0x00DB, 'U', 0x0302}, {0x00DC, 'U', 0x0308},
	{0x00DD, 'Y', 0x0301},
	{0x00E0, 'a', 0x0300}, {0x00E1, 'a', 0x0301}, {0x00E2, 'a', 0x0302}, {0x00E3, 'a', 0x0303},
	{0x00E4, 'a', 0x0308}, {0x00E5, 'a', 0x030A}, {0x00E7, 'c', 0x0327},
	{0x00E8, 'e', 0x0300}, {0x00E9, 'e', 0x0301}, {0x00EA, 'e', 0x0302}, {0x00EB, 'e', 0x0308},
	{0x00EC, 'i', 0x0300}, {0x00ED, 'i', 0x0301}, {0x00EE, 'i', 0x0302}, {0x00EF, 'i', 0x0308},
	{0x00F1, 'n', 0x0303},
	{0x00F2, 'o', 0x0300}, {0x00F3, 'o', 0x0301}, {0x00F4, 'o', 0x0302}, {0x00F5, 'o', 0x0303}, {0x00F6, 'o', 0x0308},
	{0x00F9, 'u', 0x0300}, {0x00FA, 'u', 0x0301}, {0x00FB, 'u', 0x0302}, {0x00FC, 'u', 0x0308},
	{0x00FD, 'y', 0x0301}, {0x00FF, 'y', 0x0308},
	// Latin Extended-A
	{0x0100, 'A', 0x0304}, {0x0101, 'a', 0x0304}, {0x0102, 'A', 0x0306}, {0x0103, 'a', 0x0306},
	{0x0104, 'A', 0x0328}, {0x0105, 'a', 0x0328}, {0x0106, 'C', 0x0301}, {0x0107, 'c', 0x0301},
	{0x0108, 'C', 0x0302}, {0x0109, 'c', 0x0302}, {0x010A, 'C', 0x0307}, {0x010B, 'c', 0x0307},
	{0x010C, 'C', 0x030C}, {0x010D, 'c', 0x030C}, {0x010E, 'D', 0x030C}, {0x010F, 'd', 0x030C},
	{0x0112, 'E', 0x0304}, {0x0113, 'e', 0x0304}, {0x0114, 'E', 0x0306}, {0x0115, 'e', 0x0306},
	{0x0116, 'E', 0x0307}, {0x0117, 'e', 0x0307}, {0x0118, 'E', 0x0328}, {0x0119, 'e', 0x0328},
	{0x011A, 'E', 0x030C}, {0x011B, 'e', 0x030C}, {0x011C, 'G', 0x0302}, {0x011D, 'g', 0x0302},
	{0x011E, 'G', 0x0306}, {0x011F, 'g', 0x0306}, {0x0120, 'G', 0x0307}, {0x0121, 'g', 0x0307},
	{0x0122, 'G', 0x0327}, {0x0123, 'g', 0x0327}, {0x0124, 'H', 0x0302}, {0x0125, 'h', 0x0302},
	{0x0128, 'I', 0x0303}, {0x0129, 'i', 0x0303}, {0x012A, 'I', 0x0304}, {0x012B, 'i', 0x0304},
	{0x012C, 'I', 0x0306}, {0x012D, 'i', 0x0306}, {0x012E, 'I', 0x0328}, {0x012F, 'i', 0x0328},
	{0x0130, 'I', 0x0307}, {0x0134, 'J', 0x0302}, {0x0135, 'j', 0x0302}, {0x0136, 'K', 0x0327},
	{0x0137, 'k', 0x0327}, {0x0139, 'L', 0x0301}, {0x013A, 'l', 0x0301}, {0x013B, 'L', 0x0327},
	{0x013C, 'l', 0x0327}, {0x013D, 'L', 0x030C}, {0x013E, 'l', 0x030C}, {0x0143, 'N', 0x0301},
	{0x0144, 'n', 0x0301}, {0x0145, 'N', 0x0327}, {0x0146, 'n', 0x0327}, {0x0147, 'N', 0x030C},
	{0x0148, 'n', 0x030C}, {0x014C, 'O', 0x0304}, {0x014D, 'o', 0x0304}, {0x014E, 'O', 0x0306},
	{0x014F, 'o', 0x0306}, {0x0150, 'O', 0x030B}, {0x0151, 'o', 0x030B}, {0x0154, 'R', 0x0301},
	{0x0155, 'r', 0x0301}, {0x0156, 'R', 0x0327}, {0x0157, 'r', 0x0327}, {0x0158, 'R', 0x030C},
	{0x0159, 'r', 0x030C}, {0x015A, 'S', 0x0301}, {0x015B, 's', 0x0301}, {0x015C, 'S', 0x0302},
	{0x015D, 's', 0x0302}, {0x015E, 'S', 0x0327}, {0x015F, 's', 0x0327}, {0x0160, 'S', 0x030C},
	{0x0161, 's', 0x030C}, {0x0162, 'T', 0x0327}, {0x0163, 't', 0x0327}, {0x0164, 'T', 0x030C},
	{0x0165, 't', 0x030C}, {0x0168, 'U', 0x0303}, {0x0169, 'u', 0x0303}, {0x016A, 'U', 0x0304},
	{0x016B, 'u', 0x0304}, {0x016C, 'U', 0x0306}, {0x016D, 'u', 0x0306}, {0x016E, 'U', 0x030A},
	{0x016F, 'u', 0x030A}, {0x0170, 'U', 0x030B}, {0x0171, 'u', 0x030B}, {0x0172, 'U', 0x0328},
	{0x0173, 'u', 0x0328}, {0x0174, 'W', 0x0302}, {0x0175, 'w', 0x0302}, {0x0176, 'Y', 0x0302},
	{0x0177, 'y', 0x0302}, {0x0178, 'Y', 0x0308}, {0x0179, 'Z', 0x0301}, {0x017A, 'z', 0x0301},
	{0x017B, 'Z', 0x0307}, {0x017C, 'z', 0x0307}, {0x017D, 'Z', 0x030C}, {0x017E, 'z', 0x030C},
	// Common Greek & Cyrillic precomposed characters
	{0x0386, 0x0391, 0x0301}, {0x0388, 0x0395, 0x0301}, {0x0389, 0x0397, 0x0301}, {0x038A, 0x0399, 0x0301},
	{0x038C, 0x039F, 0x0301}, {0x038E, 0x03A5, 0x0301}, {0x038F, 0x03A9, 0x0301},
	{0x03AC, 0x03B1, 0x0301}, {0x03AD, 0x03B5, 0x0301}, {0x03AE, 0x03B7, 0x0301}, {0x03AF, 0x03B9, 0x0301},
	{0x03CC, 0x03BF, 0x0301}, {0x03CD, 0x03C5, 0x0301}, {0x03CE, 0x03C9, 0x0301},
	{0x0401, 0x0415, 0x0308}, {0x0407, 0x0406, 0x0308}, {0x040E, 0x0423, 0x0306},
	{0x0419, 0x0418, 0x0306}, {0x0439, 0x0438, 0x0306},
	{0x0451, 0x0435, 0x0308}, {0x0457, 0x0456, 0x0308}, {0x045E, 0x0443, 0x0306},
}

var nfcComposeMap map[[2]rune]rune

func init() {
	nfcComposeMap = make(map[[2]rune]rune, len(canonicalPairs))
	for _, p := range canonicalPairs {
		nfkdMap[p[0]] = []rune{p[1], p[2]}
		nfcComposeMap[[2]rune{p[1], p[2]}] = p[0]
	}
}

// saslprepBytes returns the RFC 4013 SASLprep-normalized UTF-8 bytes (truncated
// to 127 bytes), falling back to raw UTF-8 truncated to 127 bytes if s contains
// a SASLprep-prohibited byte sequence.
func saslprepBytes(s string) []byte {
	if b, err := saslprepPassword(s); err == nil {
		return b
	}
	b := []byte(s)
	if len(b) > 127 {
		b = b[:127]
	}
	return b
}
