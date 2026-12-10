package gopdf

import (
	"sort"
	"strings"
	"unicode"
)

// Pure-Go Unicode Arabic contextual glyph shaping (Presentation Forms-B &
// Forms-A, mandatory Lam-Alef ligatures, Persian/Urdu extensions, transparent
// combining marks) and Unicode UAX #9 Bidirectional (BiDi) visual reordering
// for Arabic and Hebrew RTL text in PDF content streams.
//
// PDF text operators draw glyphs strictly left-to-right without an OpenType
// GSUB/BiDi shaping engine. Callers pass logical Unicode strings through
// shapeVisualRTLText to obtain visual-order glyphs for PDF drawing while
// retaining the original logical Unicode text for /ActualText structure
// attributes and programmatic exports.

type arabicForm struct {
	isolated rune
	final    rune
	initial  rune
	medial   rune
}

// scanArabicForms maps base Unicode Arabic/Persian/Urdu letters to their Unicode
// Presentation Forms-B (U+FE80..U+FEF4) and Forms-A (U+FB56..U+FBFF) glyphs.
// A zero entry indicates the letter does not join on that side (e.g. non-joining
// Hamza has only isolated; right-joining letters have only isolated and final).
var scanArabicForms = map[rune]arabicForm{
	// Standard Arabic letters U+0621..U+064A (excluding U+0640 Tatweel, handled as join-causing).
	0x0621: {0xFE80, 0, 0, 0},                // ء HAMZA (U)
	0x0622: {0xFE81, 0xFE82, 0, 0},           // آ ALEF WITH MADDA ABOVE (R)
	0x0623: {0xFE83, 0xFE84, 0, 0},           // أ ALEF WITH HAMZA ABOVE (R)
	0x0624: {0xFE85, 0xFE86, 0, 0},           // ؤ WAW WITH HAMZA ABOVE (R)
	0x0625: {0xFE87, 0xFE88, 0, 0},           // إ ALEF WITH HAMZA BELOW (R)
	0x0626: {0xFE89, 0xFE8A, 0xFE8B, 0xFE8C}, // ئ YEH WITH HAMZA ABOVE (D)
	0x0627: {0xFE8D, 0xFE8E, 0, 0},           // ا ALEF (R)
	0x0628: {0xFE8F, 0xFE90, 0xFE91, 0xFE92}, // ب BEH (D)
	0x0629: {0xFE93, 0xFE94, 0, 0},           // ة TEH MARBUTA (R)
	0x062A: {0xFE95, 0xFE96, 0xFE97, 0xFE98}, // ت TEH (D)
	0x062B: {0xFE99, 0xFE9A, 0xFE9B, 0xFE9C}, // ث THEH (D)
	0x062C: {0xFE9D, 0xFE9E, 0xFE9F, 0xFEA0}, // ج JEEM (D)
	0x062D: {0xFEA1, 0xFEA2, 0xFEA3, 0xFEA4}, // ح HAH (D)
	0x062E: {0xFEA5, 0xFEA6, 0xFEA7, 0xFEA8}, // خ KHAH (D)
	0x062F: {0xFEA9, 0xFEAA, 0, 0},           // د DAL (R)
	0x0630: {0xFEAB, 0xFEAC, 0, 0},           // ذ THAL (R)
	0x0631: {0xFEAD, 0xFEAE, 0, 0},           // ر REH (R)
	0x0632: {0xFEAF, 0xFEB0, 0, 0},           // ز ZAIN (R)
	0x0633: {0xFEB1, 0xFEB2, 0xFEB3, 0xFEB4}, // س SEEN (D)
	0x0634: {0xFEB5, 0xFEB6, 0xFEB7, 0xFEB8}, // ش SHEEN (D)
	0x0635: {0xFEB9, 0xFEBA, 0xFEBB, 0xFEBC}, // ص SAD (D)
	0x0636: {0xFEBD, 0xFEBE, 0xFEBF, 0xFEC0}, // ض DAD (D)
	0x0637: {0xFEC1, 0xFEC2, 0xFEC3, 0xFEC4}, // ط TAH (D)
	0x0638: {0xFEC5, 0xFEC6, 0xFEC7, 0xFEC8}, // ظ ZAH (D)
	0x0639: {0xFEC9, 0xFECA, 0xFECB, 0xFECC}, // ع AIN (D)
	0x063A: {0xFECD, 0xFECE, 0xFECF, 0xFED0}, // غ GHAIN (D)
	0x0641: {0xFED1, 0xFED2, 0xFED3, 0xFED4}, // ف FEH (D)
	0x0642: {0xFED5, 0xFED6, 0xFED7, 0xFED8}, // ق QAF (D)
	0x0643: {0xFED9, 0xFEDA, 0xFEDB, 0xFEDC}, // ك KAF (D)
	0x0644: {0xFEDD, 0xFEDE, 0xFEDF, 0xFEE0}, // ل LAM (D)
	0x0645: {0xFEE1, 0xFEE2, 0xFEE3, 0xFEE4}, // م MEEM (D)
	0x0646: {0xFEE5, 0xFEE6, 0xFEE7, 0xFEE8}, // ن NOON (D)
	0x0647: {0xFEE9, 0xFEEA, 0xFEEB, 0xFEEC}, // ه HEH (D)
	0x0648: {0xFEED, 0xFEEE, 0, 0},           // و WAW (R)
	0x0649: {0xFEEF, 0xFEF0, 0, 0},           // ى ALEF MAKSURA (R)
	0x064A: {0xFEF1, 0xFEF2, 0xFEF3, 0xFEF4}, // ي YEH (D)

	// Persian & Urdu extensions (Arabic Presentation Forms-A).
	0x0679: {0xFB66, 0xFB67, 0xFB68, 0xFB69}, // ٹ TTEH (D)
	0x067E: {0xFB56, 0xFB57, 0xFB58, 0xFB59}, // پ PEH (D)
	0x0686: {0xFB7A, 0xFB7B, 0xFB7C, 0xFB7D}, // چ TCHEH (D)
	0x0688: {0xFB88, 0xFB89, 0, 0},           // ڈ DDAL (R)
	0x0691: {0xFB8C, 0xFB8D, 0, 0},           // ڑ RREH (R)
	0x0698: {0xFB8A, 0xFB8B, 0, 0},           // ژ JEH (R)
	0x06A9: {0xFB8E, 0xFB8F, 0xFB90, 0xFB91}, // ک KEHEH (D)
	0x06AF: {0xFB92, 0xFB93, 0xFB94, 0xFB95}, // گ GAF (D)
	0x06BA: {0xFB9E, 0xFB9F, 0, 0},           // ں NOON GHUNNA (R)
	0x06BE: {0xFBAA, 0xFBAB, 0xFBAC, 0xFBAD}, // ھ HEH DOACHASHMEE (D)
	0x06C1: {0xFBA6, 0xFBA7, 0xFBA8, 0xFBA9}, // ہ HEH GOAL (D)
	0x06CC: {0xFBFC, 0xFBFD, 0xFBFE, 0xFBFF}, // ی FARSI YEH (D)
	0x06D2: {0xFBAE, 0xFBAF, 0, 0},           // ے YEH BARREE (R)
}

type lamAlefPair struct {
	isolated rune
	final    rune
}

// scanLamAlefLigatures maps the Alef variant following U+0644 LAM to the mandatory
// Unicode Presentation Forms-B Lam-Alef ligature (isolated and final forms).
var scanLamAlefLigatures = map[rune]lamAlefPair{
	0x0622: {0xFEF5, 0xFEF6}, // لآ LAM WITH ALEF WITH MADDA ABOVE
	0x0623: {0xFEF7, 0xFEF8}, // لأ LAM WITH ALEF WITH HAMZA ABOVE
	0x0625: {0xFEF9, 0xFEFA}, // لإ LAM WITH ALEF WITH HAMZA BELOW
	0x0627: {0xFEFB, 0xFEFC}, // لا LAM WITH ALEF
}

var precomputedArabicShapingRunes = func() []rune {
	seen := make(map[rune]bool, 180)
	add := func(r rune) {
		if r != 0 {
			seen[r] = true
		}
	}
	for _, f := range scanArabicForms {
		add(f.isolated)
		add(f.final)
		add(f.initial)
		add(f.medial)
	}
	for _, l := range scanLamAlefLigatures {
		add(l.isolated)
		add(l.final)
	}
	out := make([]rune, 0, len(seen))
	for r := range seen {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}()

// arabicShapingRunes returns the sorted, deduplicated list of Unicode
// Presentation Forms runes emitted by shapeArabicWord for font pre-seeding.
func arabicShapingRunes() []rune {
	out := make([]rune, len(precomputedArabicShapingRunes))
	copy(out, precomputedArabicShapingRunes)
	return out
}

// scanIsArabicTransparent reports whether r is a combining mark that is
// transparent to Arabic contextual joining (harakat / tashkeel / Qur'anic
// marks, including U+064B..U+065F and U+0670).
func scanIsArabicTransparent(r rune) bool {
	return (r >= 0x064B && r <= 0x065F) ||
		r == 0x0670 ||
		(r >= 0x0610 && r <= 0x061A) ||
		(r >= 0x06D6 && r <= 0x06DC) ||
		(r >= 0x06DF && r <= 0x06E4) ||
		r == 0x06E7 || r == 0x06E8 ||
		(r >= 0x06EA && r <= 0x06ED)
}

func arabicCanJoinLeft(r rune) bool {
	if r == 0x0640 || r == 0x200D { // Tatweel / ZWJ (join-causing)
		return true
	}
	f, ok := scanArabicForms[r]
	return ok && f.initial != 0
}

func arabicCanJoinRight(r rune) bool {
	if r == 0x0640 || r == 0x200D { // Tatweel / ZWJ (join-causing)
		return true
	}
	f, ok := scanArabicForms[r]
	return ok && f.final != 0
}

// shapeArabicWord converts logical Unicode Arabic/Persian/Urdu text into
// contextual Unicode Presentation Forms (Forms-B and Forms-A), applying
// mandatory Lam-Alef ligatures while skipping transparent combining marks
// (U+064B..U+065F, U+0670) during joining analysis.
func shapeArabicWord(s string) string {
	return shapeArabicWithFallback(s, nil)
}

func shapeArabicWithFallback(s string, fontHasRune func(rune) bool) string {
	if s == "" {
		return ""
	}
	runes := []rune(s)
	n := len(runes)

	// Fast path: if no rune is in the Arabic shaping range, return unchanged.
	hasArabic := false
	for _, r := range runes {
		if _, ok := scanArabicForms[r]; ok {
			hasArabic = true
			break
		}
	}
	if !hasArabic {
		return s
	}

	prevBase := func(i int) rune {
		for j := i - 1; j >= 0; j-- {
			if !scanIsArabicTransparent(runes[j]) {
				return runes[j]
			}
		}
		return 0
	}
	nextBaseIdx := func(i int) int {
		for j := i + 1; j < n; j++ {
			if !scanIsArabicTransparent(runes[j]) {
				return j
			}
		}
		return -1
	}

	pickRune := func(shaped, base rune) rune {
		if shaped == 0 {
			return base
		}
		if fontHasRune != nil && !fontHasRune(shaped) {
			return base
		}
		return shaped
	}

	shapeSingle := func(r rune, joinPrev, joinNext bool) rune {
		f, ok := scanArabicForms[r]
		if !ok {
			return r
		}
		var shaped rune
		switch {
		case joinPrev && joinNext && f.medial != 0:
			shaped = f.medial
		case joinPrev && f.final != 0:
			shaped = f.final
		case joinNext && f.initial != 0:
			shaped = f.initial
		default:
			shaped = f.isolated
		}
		return pickRune(shaped, r)
	}

	out := make([]rune, 0, n)
	for i := 0; i < n; i++ {
		r := runes[i]
		// Zero-width join controls participate in joining above/below but do
		// not produce visible glyphs once presentation forms are selected.
		if r == 0x200C || r == 0x200D {
			continue
		}
		if scanIsArabicTransparent(r) {
			out = append(out, r)
			continue
		}
		if r == 0x0640 {
			out = append(out, r)
			continue
		}

		// Mandatory Lam-Alef ligature (even across intervening transparent marks).
		if r == 0x0644 {
			if nextIdx := nextBaseIdx(i); nextIdx >= 0 {
				if lig, ok := scanLamAlefLigatures[runes[nextIdx]]; ok {
					joinPrev := arabicCanJoinLeft(prevBase(i))
					chosen := lig.isolated
					if joinPrev {
						chosen = lig.final
					}
					if fontHasRune == nil || fontHasRune(chosen) {
						out = append(out, chosen)
						// Preserve any transparent marks that sat between Lam and Alef.
						for k := i + 1; k < nextIdx; k++ {
							out = append(out, runes[k])
						}
						i = nextIdx
						continue
					}
					// Font lacks the Lam-Alef Presentation Form glyph: fall back
					// cleanly to individual shaped-or-base Lam + intervening marks + Alef.
					out = append(out, shapeSingle(r, joinPrev, true))
					for k := i + 1; k < nextIdx; k++ {
						out = append(out, runes[k])
					}
					out = append(out, shapeSingle(runes[nextIdx], true, false))
					i = nextIdx
					continue
				}
			}
		}

		f, ok := scanArabicForms[r]
		if !ok {
			out = append(out, r)
			continue
		}
		joinPrev := f.final != 0 && arabicCanJoinLeft(prevBase(i))
		nextIdx := nextBaseIdx(i)
		joinNext := false
		if nextIdx >= 0 {
			joinNext = f.initial != 0 && arabicCanJoinRight(runes[nextIdx])
		}
		out = append(out, shapeSingle(r, joinPrev, joinNext))
	}
	return string(out)
}

// isStrongRTLRune reports whether r is a strong right-to-left letter
// (Hebrew, Arabic, Syriac, Thaana, N'Ko, and their presentation forms).
// Arabic-Indic and Extended Arabic-Indic digits are numeric, not strong RTL.
func isStrongRTLRune(r rune) bool {
	switch {
	case r >= 0x0590 && r <= 0x05FF:
		// Hebrew block: exclude combining marks (niqqud/cantillation U+0591..U+05C7).
		return !unicode.Is(unicode.Mn, r) && !unicode.Is(unicode.Me, r)
	case r >= 0xFB1D && r <= 0xFB4F:
		// Hebrew Presentation Forms (excluding U+FB1E Judeo-Spanish Varika Mn).
		return !unicode.Is(unicode.Mn, r)
	case r >= 0x0600 && r <= 0x06FF:
		if (r >= 0x0660 && r <= 0x066C) || (r >= 0x06F0 && r <= 0x06F9) {
			return false // Arabic-Indic / Extended Arabic-Indic digits & numeric punctuation
		}
		if r == 0x060C || r == 0x060B || r == 0x061B || r == 0x061F {
			return false // punctuation / currency
		}
		return !scanIsArabicTransparent(r) && !unicode.Is(unicode.Mn, r) && !unicode.Is(unicode.Cf, r)
	case (r >= 0x0700 && r <= 0x07BF) || (r >= 0x07C0 && r <= 0x07FF) ||
		(r >= 0x0870 && r <= 0x08FF):
		return !unicode.Is(unicode.Mn, r) && !unicode.Is(unicode.Me, r)
	case (r >= 0xFB50 && r <= 0xFDFF) || (r >= 0xFE70 && r <= 0xFEFF):
		// Arabic Presentation Forms-A and Forms-B (excluding U+FEFF BOM and ornate parens).
		if r == 0xFEFF || r == 0xFD3E || r == 0xFD3F {
			return false
		}
		return true
	default:
		return false
	}
}

func containsStrongRTL(s string) bool {
	for _, r := range s {
		if isStrongRTLRune(r) {
			return true
		}
	}
	return false
}

// isBidiSegmentSeparator reports a UAX #9 segment separator (class S).
func isBidiSegmentSeparator(r rune) bool {
	return r == '\t' || r == 0x0B || r == 0x1F
}

// isBidiL1Space reports whitespace (class WS) and the explicit and
// isolate formatting characters, which rule L1 returns to the paragraph
// level before a segment separator and at the end of a line.
func isBidiL1Space(r rune) bool {
	switch {
	case r == ' ', r == '\f', r == 0x1680, r == 0x2028, r == 0x205F, r == 0x3000,
		r >= 0x2000 && r <= 0x200A,
		r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// needsBidiReorder reports whether s may be laid out other than in its
// logical order: it holds right-to-left letters or Arabic-Indic digits.
// Digits alone are enough: "١٢ - ٣٤" shows as "٣٤ - ١٢" (UAX #9 W and N
// rules take the neutral between two Arabic numbers as right-to-left),
// and lines of digits were left in logical order.
func needsBidiReorder(s string) bool {
	for _, r := range s {
		if isStrongRTLRune(r) || classifyBidiRune(r) == bidiAN {
			return true
		}
	}
	return false
}

func mirrorRTLBracket(r rune) rune {
	switch r {
	case '(':
		return ')'
	case ')':
		return '('
	case '[':
		return ']'
	case ']':
		return '['
	case '{':
		return '}'
	case '}':
		return '{'
	case '<':
		return '>'
	case '>':
		return '<'
	case '«':
		return '»'
	case '»':
		return '«'
	default:
		return r
	}
}

type scanBidiClass uint8

const (
	bidiN  scanBidiClass = iota // Neutral / whitespace / punctuation / brackets
	bidiL                       // Strong Left-to-Right (Latin, Greek, Cyrillic, CJK, etc.)
	bidiR                       // Strong Right-to-Left (Hebrew, etc.)
	bidiAL                      // Arabic Letter (strong RTL, influences European numbers)
	bidiEN                      // European Number (0-9, Extended Arabic-Indic digits)
	bidiAN                      // Arabic Number (U+0660..U+0669)
	bidiES                      // European Number Separator (+, -)
	bidiET                      // European Number Terminator ($, %, #, €, £, ¥, °)
	bidiCS                      // Common Number Separator (., ,, :, /)
)

func classifyBidiRune(r rune) scanBidiClass {
	if isStrongRTLRune(r) {
		if (r >= 0x0600 && r <= 0x06FF) ||
			(r >= 0x0750 && r <= 0x077F) ||
			(r >= 0x0870 && r <= 0x08FF) ||
			(r >= 0xFB50 && r <= 0xFDFF) ||
			(r >= 0xFE70 && r <= 0xFEFF) {
			return bidiAL
		}
		return bidiR
	}
	switch {
	case (r >= '0' && r <= '9') || (r >= 0x06F0 && r <= 0x06F9):
		return bidiEN
	case (r >= 0x0660 && r <= 0x0669) || r == 0x066B || r == 0x066C:
		return bidiAN
	case r == '+' || r == '-':
		return bidiES
	case r == '$' || r == '%' || r == '#' || r == '€' || r == '£' || r == '¥' ||
		r == '°' || r == '‰' || r == 0x066A || r == 0x060B:
		return bidiET
	case r == '.' || r == ',' || r == ':' || r == '/':
		return bidiCS
	case unicode.IsLetter(r):
		return bidiL
	default:
		return bidiN
	}
}

type bidiCluster struct {
	runes []rune
	class scanBidiClass
	level int
}

// shapeVisualRTLText detects Arabic/Hebrew RTL text in s, applies Arabic
// contextual glyph shaping (falling back to the base Unicode rune when
// fontHasRune != nil && !fontHasRune(shaped)), mirrors paired brackets
// ()[]{}<>«» inside RTL runs, and reorders RTL runs into visual LTR order
// while keeping embedded ASCII/Latin and numeric runs in LTR order.
//
// Returns (s, false) unchanged when s contains no RTL script characters.
// Callers should keep the original logical string s for /ActualText and
// programmatic exports.
func shapeVisualRTLText(s string, fontHasRune func(rune) bool) (visual string, isRTL bool) {
	if s == "" || !needsBidiReorder(s) {
		return s, false
	}

	shaped := shapeArabicWithFallback(s, fontHasRune)

	// Group each base rune with its trailing combining marks (Arabic tashkeel,
	// Hebrew niqqud, etc.) so visual reversal never detaches marks from their
	// host letter.
	raw := []rune(shaped)
	clusters := make([]bidiCluster, 0, len(raw))
	for _, r := range raw {
		isMark := scanIsArabicTransparent(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r)
		if isMark && len(clusters) > 0 {
			last := &clusters[len(clusters)-1]
			last.runes = append(last.runes, r)
			continue
		}
		clusters = append(clusters, bidiCluster{
			runes: []rune{r},
			class: classifyBidiRune(r),
		})
	}
	if len(clusters) == 0 {
		return s, true
	}

	// Determine paragraph base embedding level from the first strong character
	// (UAX #9 P2/P3): 0 = LTR, 1 = RTL.
	baseLevel := 0
	for i := range clusters {
		switch clusters[i].class {
		case bidiL:
			baseLevel = 0
			goto baseFound
		case bidiR, bidiAL:
			baseLevel = 1
			goto baseFound
		}
	}
baseFound:

	// Weak type resolution (UAX #9 W2-W7, in order; W1 is the clustering
	// of marks above). W4 and W5 ran before W2, which kept "15%", "$12.50"
	// and "2026-12-06" together after Arabic letters, where the scan, set
	// by software that follows UAX #9, shows "%15", "12.50$" and
	// "06-12-2026": the converted text then disagreed with its image.
	//
	// W2 & W3: EN after AL becomes AN; AL becomes R.
	lastStrong := bidiL
	if baseLevel == 1 {
		lastStrong = bidiR
	}
	for i := range clusters {
		switch clusters[i].class {
		case bidiL, bidiR, bidiAL:
			lastStrong = clusters[i].class
		case bidiEN:
			if lastStrong == bidiAL {
				clusters[i].class = bidiAN
			}
		}
	}
	for i := range clusters {
		if clusters[i].class == bidiAL {
			clusters[i].class = bidiR
		}
	}
	// W4: a single separator between two numbers of the same kind joins
	// them.
	for i := 1; i < len(clusters)-1; i++ {
		c := clusters[i].class
		prev, next := clusters[i-1].class, clusters[i+1].class
		if c == bidiES && prev == bidiEN && next == bidiEN {
			clusters[i].class = bidiEN
		} else if c == bidiCS {
			if prev == bidiEN && next == bidiEN {
				clusters[i].class = bidiEN
			} else if prev == bidiAN && next == bidiAN {
				clusters[i].class = bidiAN
			}
		}
	}
	// W5: sequences of ET adjacent to EN become EN.
	for i := 0; i < len(clusters); i++ {
		if clusters[i].class != bidiET {
			continue
		}
		j := i
		for j < len(clusters) && clusters[j].class == bidiET {
			j++
		}
		adjEN := (i > 0 && clusters[i-1].class == bidiEN) ||
			(j < len(clusters) && clusters[j].class == bidiEN)
		if adjEN {
			for k := i; k < j; k++ {
				clusters[k].class = bidiEN
			}
		}
		i = j - 1
	}
	// W6: remaining separators and terminators are neutral.
	for i := range clusters {
		switch clusters[i].class {
		case bidiES, bidiET, bidiCS:
			clusters[i].class = bidiN
		}
	}
	// W7: EN whose previous strong type is L becomes L, at either base
	// level (the start of the line counts as the base direction). Applied
	// only to LTR lines, "המכשיר iPhone 15 Pro" was laid out "Pro 15 iPhone".
	lastStrong = bidiL
	if baseLevel == 1 {
		lastStrong = bidiR
	}
	for i := range clusters {
		switch clusters[i].class {
		case bidiL, bidiR:
			lastStrong = clusters[i].class
		case bidiEN:
			if lastStrong == bidiL {
				clusters[i].class = bidiL
			}
		}
	}

	// Neutral type resolution (UAX #9 N1/N2).
	embedDir := bidiL
	if baseLevel == 1 {
		embedDir = bidiR
	}
	resolveScanBracketPairs(clusters, embedDir)
	neutralSide := func(c scanBidiClass) scanBidiClass {
		if c == bidiEN || c == bidiAN {
			return bidiR
		}
		return c
	}
	for i := 0; i < len(clusters); i++ {
		if clusters[i].class != bidiN {
			continue
		}
		j := i
		for j < len(clusters) && clusters[j].class == bidiN {
			j++
		}
		prevDir := embedDir
		if i > 0 {
			prevDir = neutralSide(clusters[i-1].class)
		}
		nextDir := embedDir
		if j < len(clusters) {
			nextDir = neutralSide(clusters[j].class)
		}
		resolved := embedDir
		if prevDir == nextDir {
			resolved = prevDir
		}
		for k := i; k < j; k++ {
			clusters[k].class = resolved
		}
		i = j - 1
	}

	// Implicit levels (UAX #9 I1/I2).
	maxLevel := baseLevel
	for i := range clusters {
		var lvl int
		if baseLevel == 0 {
			switch clusters[i].class {
			case bidiR:
				lvl = 1
			case bidiEN, bidiAN:
				lvl = 2
			default:
				lvl = 0
			}
		} else {
			switch clusters[i].class {
			case bidiR:
				lvl = 1
			default: // bidiL, bidiEN, bidiAN
				lvl = 2
			}
		}
		clusters[i].level = lvl
		if lvl > maxLevel {
			maxLevel = lvl
		}
	}

	// L1: segment separators, and whitespace before one or at the end of
	// the line, take the paragraph level.
	trailing := true
	for i := len(clusters) - 1; i >= 0; i-- {
		r := clusters[i].runes[0]
		switch {
		case isBidiSegmentSeparator(r):
			clusters[i].level, trailing = baseLevel, true
		case trailing && isBidiL1Space(r):
			clusters[i].level = baseLevel
		default:
			trailing = false
		}
	}

	// Mirror paired brackets at odd (RTL) levels (UAX #9 L4).
	for i := range clusters {
		if clusters[i].level&1 == 1 {
			clusters[i].runes[0] = mirrorRTLBracket(clusters[i].runes[0])
		}
	}

	// Reorder runs from highest embedding level down to 1 (UAX #9 L2).
	for lvl := maxLevel; lvl >= 1; lvl-- {
		for i := 0; i < len(clusters); {
			if clusters[i].level < lvl {
				i++
				continue
			}
			j := i
			for j < len(clusters) && clusters[j].level >= lvl {
				j++
			}
			for lo, hi := i, j-1; lo < hi; lo, hi = lo+1, hi-1 {
				clusters[lo], clusters[hi] = clusters[hi], clusters[lo]
			}
			i = j
		}
	}

	var b strings.Builder
	b.Grow(len(shaped))
	for _, cl := range clusters {
		for _, r := range cl.runes {
			b.WriteRune(r)
		}
	}
	// Arabic-Indic digits alone are reordered only when neutrals between
	// them move: a bare number is not right-to-left text.
	visual = b.String()
	return visual, containsStrongRTL(s) || visual != shaped
}

// resolveScanBracketPairs applies UAX #9 N0 to a line at one embedding
// level: a bracket pair takes the embedding direction when it encloses a
// strong type of that direction; otherwise, when it encloses only the
// opposite direction, it takes that direction if the text before the pair
// is also of it. Without N0, "abc שלום (123) def" came out "abc 123) םולש) def"
// instead of "abc (123) םולש def".
func resolveScanBracketPairs(clusters []bidiCluster, embedDir scanBidiClass) {
	strongSide := func(c scanBidiClass) (scanBidiClass, bool) {
		switch c {
		case bidiL:
			return bidiL, true
		case bidiR, bidiAL, bidiEN, bidiAN:
			return bidiR, true
		}
		return 0, false
	}
	// BD16: pair brackets with a stack of at most 63 openers; a closer
	// matches the nearest opener of its kind and discards those above it.
	type opener struct {
		idx   int
		close rune
	}
	var stack []opener
	var pairs [][2]int
	for i, c := range clusters {
		if c.class != bidiN || len(c.runes) == 0 {
			continue
		}
		r := c.runes[0]
		if closeR, ok := bidiPairedOpen[r]; ok {
			if len(stack) >= 63 {
				break
			}
			stack = append(stack, opener{i, closeR})
		} else if bidiPairedClose[r] {
			for k := len(stack) - 1; k >= 0; k-- {
				if stack[k].close == r {
					pairs = append(pairs, [2]int{stack[k].idx, i})
					stack = stack[:k]
					break
				}
			}
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i][0] < pairs[j][0] })
	opp := bidiR
	if embedDir == bidiR {
		opp = bidiL
	}
	for _, p := range pairs {
		foundE, foundOpp := false, false
		for k := p[0] + 1; k < p[1]; k++ {
			if st, ok := strongSide(clusters[k].class); ok {
				if st == embedDir {
					foundE = true
					break
				}
				foundOpp = true
			}
		}
		var resolved scanBidiClass
		switch {
		case foundE:
			resolved = embedDir
		case foundOpp:
			ctx := embedDir // sos
			for k := p[0] - 1; k >= 0; k-- {
				if st, ok := strongSide(clusters[k].class); ok {
					ctx = st
					break
				}
			}
			resolved = embedDir
			if ctx == opp {
				resolved = opp
			}
		default:
			continue
		}
		clusters[p[0]].class = resolved
		clusters[p[1]].class = resolved
	}
}
