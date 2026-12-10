package gopdf

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// Pure-Go Unicode Bidirectional Algorithm (UAX #9), Arabic contextual shaping
// (Presentation Forms-B & Lam-Alef ligatures), and shaped text authoring with
// /Span << /ActualText ... >> BDC ... EMC so visual order matches RTL/complex
// scripts while logical Unicode extraction and copy-paste remain exact.

// Direction selects the base paragraph direction for shaped/BiDi text.
type Direction int

const (
	// DirAuto detects paragraph direction from the first strong character (UAX #9 P2-P3).
	DirAuto Direction = iota
	// DirLTR forces a left-to-right base paragraph direction.
	DirLTR
	// DirRTL forces a right-to-left base paragraph direction.
	DirRTL
)

// ShapeText shapes Arabic contextual forms, reorders Indic (Devanagari,
// Bengali, Gurmukhi, Gujarati, Oriya, Tamil, Telugu, Kannada, Malayalam) and
// Khmer/Thai pre-base vowel/Reph clusters, and reorders mixed LTR/RTL runs into
// visual left-to-right display order per UAX #9 (including RTL bracket mirroring).
func ShapeText(s string, dir Direction) string {
	shaped := shapeArabic(s)
	shaped = reorderIndicAndKhmer(shaped)
	return reorderBiDi(shaped, dir)
}

// DrawShapedText draws s with baseline at (x, y), applying Unicode BiDi
// reordering, Arabic contextual shaping, and OpenType GSUB ligatures (for
// embedded fonts), wrapped in /Span << /ActualText ... >> BDC ... EMC so text
// extraction, search, and accessibility preserve the exact logical string s.
func (p *Page) DrawShapedText(x, y float64, s string, dir Direction) {
	p.ensureFont()
	actual := p.doc.encodeActualText(s)
	p.op("/Span << /ActualText %s >> BDC", actual)
	if p.font.ttf != nil {
		visual := ShapeText(s, dir)
		p.op("BT /%s %s Tf %s %s Td %s ET",
			p.resName("F", p.fontIdx+1), fl(p.fontSize), fl(x), fl(p.flip(y)), p.showShapedTTFText(visual))
	} else {
		visual := ShapeText(s, dir)
		p.op("BT /%s %s Tf %s %s Td %s ET",
			p.resName("F", p.fontIdx+1), fl(p.fontSize), fl(x), fl(p.flip(y)), p.showText(visual))
	}
	p.op("EMC")
}

func (d *Document) encodeActualText(s string) string {
	if d.UseUTF8Strings && !isASCII(s) {
		raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte(s)...)
		return fmt.Sprintf("<%X>", raw)
	}
	return pdfTextString(s)
}

func (p *Page) showShapedTTFText(visual string) string {
	t := p.font.ttf
	rawRunes := []rune(visual)
	gids := make([]uint16, 0, len(rawRunes))
	keptRunes := make([]rune, 0, len(rawRunes))
	for i := 0; i < len(rawRunes); i++ {
		r := rawRunes[i]
		// Check Unicode Variation Sequence (cmap format 14) if next rune is a VS.
		if i+1 < len(rawRunes) && t.varCmap != nil {
			if vgid, ok := t.varCmap[[2]rune{r, rawRunes[i+1]}]; ok {
				gids = append(gids, vgid)
				keptRunes = append(keptRunes, r)
				i++
				continue
			}
		}
		gid := t.cmap[r]
		// Fallback from Presentation Form-B to base Arabic letter if font lacks PF-B.
		if gid == 0 {
			if base, ok := arabicFormToBase[r]; ok {
				gid = t.cmap[base]
			}
		}
		gids = append(gids, gid)
		keptRunes = append(keptRunes, r)
	}
	gids, runeGroups := t.applyGSUB(gids, keptRunes)
	gposAdj := t.applyGPOS(gids)

	usage := p.doc.glyphUsage(p.fontIdx)
	if len(gids) == 0 {
		return "[<>] TJ"
	}

	var b strings.Builder
	inArray, inHex, arrayHasItem := false, false, false
	openArray := func() {
		if !inArray {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteByte('[')
			inArray = true
			arrayHasItem = false
		}
	}
	closeHex := func() {
		if inHex {
			b.WriteByte('>')
			inHex = false
		}
	}
	closeArray := func() {
		closeHex()
		if inArray {
			b.WriteString("] TJ")
			inArray = false
			arrayHasItem = false
		}
	}
	curRiseEm := 0
	emitRise := func(riseEm int) {
		if riseEm == curRiseEm {
			return
		}
		closeArray()
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%s Ts", fl(float64(riseEm)/1000.0*p.fontSize))
		curRiseEm = riseEm
	}
	emitShift := func(shift int) {
		if shift == 0 {
			return
		}
		openArray()
		closeHex()
		if arrayHasItem {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%d", -shift)
		arrayHasItem = true
	}
	emitGID := func(gid uint16) {
		openArray()
		if !inHex {
			if arrayHasItem {
				b.WriteByte(' ')
			}
			b.WriteByte('<')
			inHex = true
			arrayHasItem = true
		}
		fmt.Fprintf(&b, "%04X", gid)
	}

	curPenX := 0
	logicalX := 0
	prev := uint16(0)
	hasBase := false
	lastBaseGID := uint16(0)
	lastBaseX, lastBaseY := 0, 0
	hasPrevMark := false
	lastMarkGID := uint16(0)
	lastMarkX, lastMarkY := 0, 0

	for i, gid := range gids {
		if i > 0 && !t.hasActiveGPOSPair(prev, gid) {
			logicalX += t.toEm(t.kerning(prev, gid))
		}
		var adj gposVal
		if i < len(gposAdj) {
			adj = gposAdj[i]
		}
		var drawX, drawY int
		if hasPrevMark {
			if dx, dy, ok := t.markMarkOffset(lastMarkGID, gid); ok {
				drawX = lastMarkX + t.toEm(int(dx)) + t.toEm(int(adj.xPlace))
				drawY = lastMarkY + t.toEm(int(dy)) + t.toEm(int(adj.yPlace))
				lastMarkGID, lastMarkX, lastMarkY = gid, drawX, drawY
				goto emitGlyph
			}
		}
		if hasBase {
			if dx, dy, ok := t.markOffset(lastBaseGID, gid); ok {
				drawX = lastBaseX + t.toEm(int(dx)) + t.toEm(int(adj.xPlace))
				drawY = lastBaseY + t.toEm(int(dy)) + t.toEm(int(adj.yPlace))
				lastMarkGID, lastMarkX, lastMarkY, hasPrevMark = gid, drawX, drawY, true
				goto emitGlyph
			}
			if adj.fromMarkLig {
				drawX = lastBaseX + t.toEm(int(adj.xPlace))
				drawY = lastBaseY + t.toEm(int(adj.yPlace))
				lastMarkGID, lastMarkX, lastMarkY, hasPrevMark = gid, drawX, drawY, true
				goto emitGlyph
			}
		}
		drawX = logicalX + t.toEm(int(adj.xPlace))
		drawY = t.toEm(int(adj.yPlace))
		if t.isMarkGlyph(gid) {
			lastMarkGID, lastMarkX, lastMarkY, hasPrevMark = gid, drawX, drawY, true
		} else {
			lastBaseGID, lastBaseX, lastBaseY, hasBase, hasPrevMark = gid, drawX, drawY, true, false
		}

	emitGlyph:
		emitRise(drawY)
		if shift := drawX - curPenX; shift != 0 {
			emitShift(shift)
			curPenX = drawX
		}
		emitGID(gid)

		adv := 0
		if int(gid) < len(t.advances) {
			adv = t.toEm(int(t.advances[gid]))
		}
		curPenX += adv
		logicalX += adv + t.toEm(int(adj.xAdv))

		if len(runeGroups[i]) > 0 {
			if existing, ok := usage[gid]; !ok || existing == 0 {
				usage[gid] = runeGroups[i][0]
			}
		} else if _, ok := usage[gid]; !ok {
			usage[gid] = 0
		}
		prev = gid
	}
	closeArray()
	if curRiseEm != 0 {
		b.WriteString(" 0 Ts")
	}
	return b.String()
}

// --- Indic (Devanagari..Malayalam) & Khmer/Thai Syllable Reordering ---

// splitTwoPartMatra decomposes Indic & Khmer two-part vowel signs into their
// left (pre-base) and right (post-base) code points.
var splitTwoPartMatra = map[rune][2]rune{
	// Bengali
	0x09CB: {0x09C7, 0x09BE},
	0x09CC: {0x09C7, 0x09D7},
	// Oriya
	0x0B4B: {0x0B47, 0x0B3E},
	0x0B4C: {0x0B47, 0x0B57},
	// Tamil
	0x0BCA: {0x0BC6, 0x0BBE},
	0x0BCB: {0x0BC7, 0x0BBE},
	0x0BCC: {0x0BC6, 0x0BD7},
	// Malayalam
	0x0D4A: {0x0D46, 0x0D3E},
	0x0D4B: {0x0D47, 0x0D3E},
	0x0D4C: {0x0D46, 0x0D57},
	// Khmer
	0x17C4: {0x17C1, 0x17B6},
	0x17C5: {0x17C1, 0x17C5}, // visually preceded by U+17C1
}

func isPreBaseMatra(r rune) bool {
	switch r {
	case 0x093F, 0x094E, // Devanagari I, Prishthamatra E
		0x09BF, 0x09C7, 0x09C8, // Bengali I, E, AI
		0x0A3F,         // Gurmukhi I
		0x0ABF,         // Gujarati I
		0x0B47, 0x0B48, // Oriya E, AI
		0x0BC6, 0x0BC7, 0x0BC8, // Tamil E, EE, AI
		0x0D46, 0x0D47, 0x0D48, // Malayalam E, EE, AI
		0x17C1, 0x17C2, 0x17C3: // Khmer E, AE, AI
		return true
	}
	return false
}

func isScriptVirama(r rune) bool {
	switch r {
	case 0x094D, 0x09CD, 0x0A4D, 0x0ACD, 0x0B4D, 0x0BCD, 0x0C4D, 0x0CCD, 0x0D4D, 0x17D2:
		return true
	}
	return false
}

func isIndicRephRa(r rune) bool {
	switch r {
	case 0x0930, 0x09B0, 0x0AB0, 0x0B30, 0x0CB0:
		return true
	}
	return false
}

func isIndicOrKhmerConsonant(r rune) bool {
	return (r >= 0x0915 && r <= 0x0939) || (r >= 0x0958 && r <= 0x095F) ||
		(r >= 0x0995 && r <= 0x09B9) ||
		(r >= 0x0A15 && r <= 0x0A39) ||
		(r >= 0x0A95 && r <= 0x0AB9) ||
		(r >= 0x0B15 && r <= 0x0B39) ||
		(r >= 0x0B95 && r <= 0x0BB9) ||
		(r >= 0x0C15 && r <= 0x0C39) ||
		(r >= 0x0C95 && r <= 0x0CB9) ||
		(r >= 0x0D15 && r <= 0x0D3A) ||
		(r >= 0x1780 && r <= 0x17A2)
}

func reorderIndicAndKhmer(s string) string {
	hasComplex := false
	for _, r := range s {
		if (r >= 0x0900 && r <= 0x0D7F) || (r >= 0x1780 && r <= 0x17FF) {
			hasComplex = true
			break
		}
	}
	if !hasComplex {
		return s
	}
	// Step 1: Decompose two-part split matras into left + right parts.
	src := []rune(s)
	exp := make([]rune, 0, len(src)+4)
	for _, r := range src {
		if pair, ok := splitTwoPartMatra[r]; ok && pair[1] != r {
			exp = append(exp, pair[0], pair[1])
		} else {
			exp = append(exp, r)
		}
	}
	// Step 2: Walk consonant clusters and reorder pre-base matras & Indic Reph.
	out := make([]rune, 0, len(exp))
	n := len(exp)
	for i := 0; i < n; {
		if !isIndicOrKhmerConsonant(exp[i]) {
			out = append(out, exp[i])
			i++
			continue
		}
		// Check for leading Reph: Ra + Virama followed by another consonant (not ZWNJ).
		hasReph := false
		var reph [2]rune
		start := i
		if i+2 < n && isIndicRephRa(exp[i]) && isScriptVirama(exp[i+1]) && isIndicOrKhmerConsonant(exp[i+2]) {
			hasReph = true
			reph = [2]rune{exp[i], exp[i+1]}
			start = i + 2
		}
		// Collect consonant cluster: C (Virama C)*
		end := start + 1
		for end+1 < n && isScriptVirama(exp[end]) && isIndicOrKhmerConsonant(exp[end+1]) {
			end += 2
		}
		// Collect following vowel signs / pre-base matras attached to this cluster.
		var preBase, postBase []rune
		j := end
		for j < n {
			r := exp[j]
			if isPreBaseMatra(r) {
				preBase = append(preBase, r)
				j++
				continue
			}
			// Post-base / above / below dependent vowel signs in the same script block.
			if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) {
				if isScriptVirama(r) {
					break
				}
				postBase = append(postBase, r)
				j++
				continue
			}
			break
		}
		// Visual order: [preBase matras] + [base consonant cluster] + [postBase signs] + [Reph]
		out = append(out, preBase...)
		out = append(out, exp[start:end]...)
		out = append(out, postBase...)
		if hasReph {
			out = append(out, reph[0], reph[1])
		}
		i = j
	}
	return string(out)
}

// --- Arabic Contextual Joining & Shaping (Unicode §9.2) ---

// arabicForms maps base Arabic letters to [isolated, final, initial, medial]
// Unicode Presentation Forms-B code points (0 means form does not exist / right-joining only).
var arabicForms = map[rune][4]rune{
	0x0621: {0xFE80, 0, 0, 0},                // HAMZA
	0x0622: {0xFE81, 0xFE82, 0, 0},           // ALEF WITH MADDA ABOVE
	0x0623: {0xFE83, 0xFE84, 0, 0},           // ALEF WITH HAMZA ABOVE
	0x0624: {0xFE85, 0xFE86, 0, 0},           // WAW WITH HAMZA ABOVE
	0x0625: {0xFE87, 0xFE88, 0, 0},           // ALEF WITH HAMZA BELOW
	0x0626: {0xFE89, 0xFE8A, 0xFE8B, 0xFE8C}, // YEH WITH HAMZA ABOVE
	0x0627: {0xFE8D, 0xFE8E, 0, 0},           // ALEF
	0x0628: {0xFE8F, 0xFE90, 0xFE91, 0xFE92}, // BEH
	0x0629: {0xFE93, 0xFE94, 0, 0},           // TEH MARBUTA
	0x062A: {0xFE95, 0xFE96, 0xFE97, 0xFE98}, // TEH
	0x062B: {0xFE99, 0xFE9A, 0xFE9B, 0xFE9C}, // THEH
	0x062C: {0xFE9D, 0xFE9E, 0xFE9F, 0xFEA0}, // JEEM
	0x062D: {0xFEA1, 0xFEA2, 0xFEA3, 0xFEA4}, // HAH
	0x062E: {0xFEA5, 0xFEA6, 0xFEA7, 0xFEA8}, // KHAH
	0x062F: {0xFEA9, 0xFEAA, 0, 0},           // DAL
	0x0630: {0xFEAB, 0xFEAC, 0, 0},           // THAL
	0x0631: {0xFEAD, 0xFEAE, 0, 0},           // REH
	0x0632: {0xFEAF, 0xFEB0, 0, 0},           // ZAIN
	0x0633: {0xFEB1, 0xFEB2, 0xFEB3, 0xFEB4}, // SEEN
	0x0634: {0xFEB5, 0xFEB6, 0xFEB7, 0xFEB8}, // SHEEN
	0x0635: {0xFEB9, 0xFEBA, 0xFEBB, 0xFEBC}, // SAD
	0x0636: {0xFEBD, 0xFEBE, 0xFEBF, 0xFEC0}, // DAD
	0x0637: {0xFEC1, 0xFEC2, 0xFEC3, 0xFEC4}, // TAH
	0x0638: {0xFEC5, 0xFEC6, 0xFEC7, 0xFEC8}, // ZAH
	0x0639: {0xFEC9, 0xFECA, 0xFECB, 0xFECC}, // AIN
	0x063A: {0xFECD, 0xFECE, 0xFECF, 0xFED0}, // GHAIN
	0x0640: {0x0640, 0x0640, 0x0640, 0x0640}, // TATWEEL (dual-joining)
	0x0641: {0xFED1, 0xFED2, 0xFED3, 0xFED4}, // FEH
	0x0642: {0xFED5, 0xFED6, 0xFED7, 0xFED8}, // QAF
	0x0643: {0xFED9, 0xFEDA, 0xFEDB, 0xFEDC}, // KAF
	0x0644: {0xFEDD, 0xFEDE, 0xFEDF, 0xFEE0}, // LAM
	0x0645: {0xFEE1, 0xFEE2, 0xFEE3, 0xFEE4}, // MEEM
	0x0646: {0xFEE5, 0xFEE6, 0xFEE7, 0xFEE8}, // NOON
	0x0647: {0xFEE9, 0xFEEA, 0xFEEB, 0xFEEC}, // HEH
	0x0648: {0xFEED, 0xFEEE, 0, 0},           // WAW
	0x0649: {0xFEEF, 0xFEF0, 0, 0},           // ALEF MAKSURA
	0x064A: {0xFEF1, 0xFEF2, 0xFEF3, 0xFEF4}, // YEH
}

// lamAlefLigatures maps Alef variants after Lam to [isolated, final] ligatures.
var lamAlefLigatures = map[rune][2]rune{
	0x0622: {0xFEF5, 0xFEF6}, // LAM WITH ALEF WITH MADDA ABOVE
	0x0623: {0xFEF7, 0xFEF8}, // LAM WITH ALEF WITH HAMZA ABOVE
	0x0625: {0xFEF9, 0xFEFA}, // LAM WITH ALEF WITH HAMZA BELOW
	0x0627: {0xFEFB, 0xFEFC}, // LAM WITH ALEF
}

var arabicFormToBase = func() map[rune]rune {
	m := make(map[rune]rune, len(arabicForms)*4)
	for base, forms := range arabicForms {
		for _, f := range forms {
			if f != 0 && f != base {
				m[f] = base
			}
		}
	}
	return m
}()

func isArabicTransparent(r rune) bool {
	return (r >= 0x064B && r <= 0x065F) || r == 0x0670 || unicode.Is(unicode.Mn, r)
}

func arabicJoinsLeft(r rune) bool {
	if forms, ok := arabicForms[r]; ok {
		return forms[2] != 0 // has initial/medial form -> dual-joining
	}
	return false
}

func arabicJoinsRight(r rune) bool {
	if forms, ok := arabicForms[r]; ok {
		return forms[1] != 0
	}
	return false
}

func shapeArabic(s string) string {
	runes := []rune(s)
	hasArabic := false
	for _, r := range runes {
		if _, ok := arabicForms[r]; ok {
			hasArabic = true
			break
		}
	}
	if !hasArabic {
		return s
	}

	// Find previous / next non-transparent rune index.
	prevNonTrans := func(i int) int {
		for j := i - 1; j >= 0; j-- {
			if !isArabicTransparent(runes[j]) {
				return j
			}
		}
		return -1
	}
	nextNonTrans := func(i int) int {
		for j := i + 1; j < len(runes); j++ {
			if !isArabicTransparent(runes[j]) {
				return j
			}
		}
		return -1
	}

	out := make([]rune, 0, len(runes))
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		// Mandatory Lam-Alef ligature (skip transparent combining marks between them if none).
		if r == 0x0644 && i+1 < len(runes) {
			if lig, ok := lamAlefLigatures[runes[i+1]]; ok {
				pi := prevNonTrans(i)
				if pi >= 0 && arabicJoinsLeft(runes[pi]) {
					out = append(out, lig[1]) // final
				} else {
					out = append(out, lig[0]) // isolated
				}
				i++
				continue
			}
		}
		forms, ok := arabicForms[r]
		if !ok {
			out = append(out, r)
			continue
		}
		pi := prevNonTrans(i)
		ni := nextNonTrans(i)
		joinPrev := pi >= 0 && arabicJoinsLeft(runes[pi]) && arabicJoinsRight(r)
		joinNext := ni >= 0 && arabicJoinsLeft(r) && arabicJoinsRight(runes[ni])

		var chosen rune
		switch {
		case joinPrev && joinNext && forms[3] != 0:
			chosen = forms[3] // medial
		case joinPrev && forms[1] != 0:
			chosen = forms[1] // final
		case joinNext && forms[2] != 0:
			chosen = forms[2] // initial
		default:
			chosen = forms[0] // isolated
		}
		out = append(out, chosen)
	}
	return string(out)
}

// --- Unicode Bidirectional Algorithm (UAX #9) ---

type bidiClass uint8

const (
	bcL bidiClass = iota
	bcR
	bcAL
	bcEN
	bcAN
	bcES
	bcET
	bcCS
	bcNSM
	bcBN
	bcWS
	bcON
)

func classifyBidi(r rune) bidiClass {
	switch {
	// Explicit formatting controls (handled/stripped as BN).
	case r == 0x200E: // LRM
		return bcL
	case r == 0x200F, r == 0x061C: // RLM, ALM
		return bcR
	case r == 0x202A || r == 0x202B || r == 0x202C || r == 0x202D || r == 0x202E ||
		r == 0x2066 || r == 0x2067 || r == 0x2068 || r == 0x2069 || r == 0xFEFF:
		return bcBN
	// Hebrew (0590-05FF, FB1D-FB4F)
	// and the other right-to-left scripts: NKo, Samaritan, Mandaic
	// (07C0-085F) and the supplementary-plane RTL blocks.
	case (r >= 0x0590 && r <= 0x05FF) || (r >= 0xFB1D && r <= 0xFB4F) ||
		(r >= 0x07C0 && r <= 0x085F) || (r >= 0x10800 && r <= 0x10FFF) ||
		(r >= 0x1E800 && r <= 0x1EDFF):
		if unicode.Is(unicode.Mn, r) {
			return bcNSM
		}
		return bcR
	// Arabic, Syriac, Thaana, NKo, Arabic Presentation Forms A/B (excluding U+FEFF BOM)
	case (r >= 0x0600 && r <= 0x074F) || (r >= 0x0750 && r <= 0x077F) ||
		(r >= 0x0780 && r <= 0x07BF) || (r >= 0x0860 && r <= 0x089F) ||
		(r >= 0x08A0 && r <= 0x08FF) || (r >= 0xFB50 && r <= 0xFDFF) ||
		(r >= 0xFE70 && r <= 0xFEFC) || (r >= 0x1EE00 && r <= 0x1EEFF):
		if (r >= 0x0660 && r <= 0x0669) || r == 0x066B || r == 0x066C {
			return bcAN // Arabic-Indic digits and Arabic decimal/thousands separators
		}
		if r == 0x066A {
			return bcET // Arabic percent sign
		}
		if r == 0x060C {
			return bcCS // Arabic comma
		}
		if r >= 0x06F0 && r <= 0x06F9 {
			return bcEN // Extended Arabic-Indic digits
		}
		if unicode.Is(unicode.Mn, r) {
			return bcNSM
		}
		return bcAL
	case r >= '0' && r <= '9':
		return bcEN
	case r == '+' || r == '-':
		return bcES
	case r == '#' || r == '$' || r == '%' || r == '€' || r == '£' || r == '¥':
		return bcET
	case r == ',' || r == '.' || r == ':' || r == '/' || r == 0x00A0:
		return bcCS
	case unicode.Is(unicode.Mn, r):
		return bcNSM
	case r == ' ' || r == '\t' || r == '\f':
		return bcWS
	case unicode.IsLetter(r):
		return bcL
	default:
		return bcON
	}
}

var bidiMirrors = map[rune]rune{
	'(': ')', ')': '(',
	'[': ']', ']': '[',
	'{': '}', '}': '{',
	'<': '>', '>': '<',
	'«': '»', '»': '«',
	'‹': '›', '›': '‹',
	'⟨': '⟩', '⟩': '⟨',
	'⟪': '⟫', '⟫': '⟪',
	'（': '）', '）': '（',
	'［': '］', '］': '［',
	'｛': '｝', '｝': '｛',
}

// bidiPairedOpen maps opening Bidi_Paired_Bracket characters (UAX #9 BD16)
// to their matching closing bracket.
var bidiPairedOpen = map[rune]rune{
	'(': ')', '[': ']', '{': '}',
	'⟨': '⟩', '⟪': '⟫',
	'「': '」', '『': '』',
	'（': '）', '［': '］', '｛': '｝',
}

var bidiPairedClose = map[rune]bool{
	')': true, ']': true, '}': true,
	'⟩': true, '⟫': true,
	'」': true, '』': true,
	'）': true, '］': true, '｝': true,
}

const bidiMaxDepth = 125

func bidiFirstStrongLevel(runes []rune, classes []bidiClass, start int, stopAtPDI bool) int {
	isoDepth := 0
	for j := start; j < len(runes); j++ {
		switch runes[j] {
		case 0x2066, 0x2067, 0x2068: // LRI, RLI, FSI
			isoDepth++
			continue
		case 0x2069: // PDI
			if isoDepth == 0 {
				if stopAtPDI {
					return 0
				}
				continue
			}
			isoDepth--
			continue
		}
		if isoDepth > 0 {
			continue
		}
		switch classes[j] {
		case bcL:
			return 0
		case bcR, bcAL:
			return 1
		}
	}
	return 0
}

func reorderBiDi(s string, dir Direction) string {
	if s == "" {
		return s
	}
	// UAX #9 P1: Split input on paragraph separators (\r\n, \n, \r, U+0085, U+2029)
	// and apply BiDi independently to each paragraph.
	var out strings.Builder
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		sepLen := 0
		if b == '\n' {
			sepLen = 1
		} else if b == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				sepLen = 2
			} else {
				sepLen = 1
			}
		} else if b == 0xC2 && i+1 < len(s) && s[i+1] == 0x85 { // U+0085 NEL
			sepLen = 2
		} else if b == 0xE2 && i+2 < len(s) && s[i+1] == 0x80 && s[i+2] == 0xA9 { // U+2029 PS
			sepLen = 3
		}
		if sepLen > 0 {
			if out.Len() == 0 {
				out.Grow(len(s))
			}
			out.WriteString(reorderBiDiParagraph(s[start:i], dir))
			out.WriteString(s[i : i+sepLen])
			i += sepLen
			start = i
			continue
		}
		i++
	}
	if start == 0 {
		return reorderBiDiParagraph(s, dir)
	}
	out.WriteString(reorderBiDiParagraph(s[start:], dir))
	return out.String()
}

func reorderBiDiParagraph(s string, dir Direction) string {
	runes := []rune(s)
	n := len(runes)
	if n == 0 {
		return s
	}
	origClasses := make([]bidiClass, n)
	classes := make([]bidiClass, n)
	hasRTL := dir == DirRTL
	for i, r := range runes {
		c := classifyBidi(r)
		origClasses[i] = c
		classes[i] = c
		// Arabic numbers count too: in "١٢ - ٣٤" the neutral between
		// them resolves right-to-left, so the line does not keep its
		// logical order, and lines of them were returned unchanged.
		if c == bcR || c == bcAL || c == bcBN || c == bcAN {
			hasRTL = true
		}
	}
	if !hasRTL {
		return s
	}

	// P2-P3: Determine paragraph embedding level (0 = LTR, 1 = RTL).
	baseLevel := 0
	switch dir {
	case DirRTL:
		baseLevel = 1
	case DirLTR:
		baseLevel = 0
	default:
		baseLevel = bidiFirstStrongLevel(runes, classes, 0, false)
	}

	// X1-X8: Resolve explicit embeddings, overrides, and isolates with UAX #9
	// max_depth = 125 and separate embedding/isolate overflow counters.
	type stackEntry struct {
		level    int
		override bidiClass
		isolate  bool
	}
	levels := make([]int, n)
	stack := []stackEntry{{level: baseLevel, override: 255, isolate: false}}
	overflowIsolateCount := 0
	overflowEmbeddingCount := 0
	validIsolateCount := 0

	for i, r := range runes {
		top := stack[len(stack)-1]
		switch r {
		case 0x202A: // LRE (X3)
			levels[i] = top.level
			nextEven := (top.level + 2) &^ 1
			if nextEven <= bidiMaxDepth && overflowIsolateCount == 0 && overflowEmbeddingCount == 0 {
				stack = append(stack, stackEntry{level: nextEven, override: 255})
			} else if overflowIsolateCount == 0 {
				overflowEmbeddingCount++
			}
		case 0x202B: // RLE (X2)
			levels[i] = top.level
			nextOdd := (top.level + 1) | 1
			if nextOdd <= bidiMaxDepth && overflowIsolateCount == 0 && overflowEmbeddingCount == 0 {
				stack = append(stack, stackEntry{level: nextOdd, override: 255})
			} else if overflowIsolateCount == 0 {
				overflowEmbeddingCount++
			}
		case 0x202D: // LRO (X5)
			levels[i] = top.level
			nextEven := (top.level + 2) &^ 1
			if nextEven <= bidiMaxDepth && overflowIsolateCount == 0 && overflowEmbeddingCount == 0 {
				stack = append(stack, stackEntry{level: nextEven, override: bcL})
			} else if overflowIsolateCount == 0 {
				overflowEmbeddingCount++
			}
		case 0x202E: // RLO (X4)
			levels[i] = top.level
			nextOdd := (top.level + 1) | 1
			if nextOdd <= bidiMaxDepth && overflowIsolateCount == 0 && overflowEmbeddingCount == 0 {
				stack = append(stack, stackEntry{level: nextOdd, override: bcR})
			} else if overflowIsolateCount == 0 {
				overflowEmbeddingCount++
			}
		case 0x2066: // LRI (X5b)
			levels[i] = top.level
			nextEven := (top.level + 2) &^ 1
			if nextEven <= bidiMaxDepth && overflowIsolateCount == 0 && overflowEmbeddingCount == 0 {
				validIsolateCount++
				stack = append(stack, stackEntry{level: nextEven, override: 255, isolate: true})
			} else {
				overflowIsolateCount++
			}
		case 0x2067: // RLI (X5a)
			levels[i] = top.level
			nextOdd := (top.level + 1) | 1
			if nextOdd <= bidiMaxDepth && overflowIsolateCount == 0 && overflowEmbeddingCount == 0 {
				validIsolateCount++
				stack = append(stack, stackEntry{level: nextOdd, override: 255, isolate: true})
			} else {
				overflowIsolateCount++
			}
		case 0x2068: // FSI (X5c)
			levels[i] = top.level
			var nextLv int
			if bidiFirstStrongLevel(runes, origClasses, i+1, true) == 1 {
				nextLv = (top.level + 1) | 1
			} else {
				nextLv = (top.level + 2) &^ 1
			}
			if nextLv <= bidiMaxDepth && overflowIsolateCount == 0 && overflowEmbeddingCount == 0 {
				validIsolateCount++
				stack = append(stack, stackEntry{level: nextLv, override: 255, isolate: true})
			} else {
				overflowIsolateCount++
			}
		case 0x2069: // PDI (X6a)
			if overflowIsolateCount > 0 {
				overflowIsolateCount--
			} else if validIsolateCount > 0 {
				overflowEmbeddingCount = 0
				for len(stack) > 1 && !stack[len(stack)-1].isolate {
					stack = stack[:len(stack)-1]
				}
				if len(stack) > 1 {
					stack = stack[:len(stack)-1]
				}
				validIsolateCount--
			}
			levels[i] = stack[len(stack)-1].level
		case 0x202C: // PDF (X7)
			levels[i] = top.level
			if overflowIsolateCount == 0 {
				if overflowEmbeddingCount > 0 {
					overflowEmbeddingCount--
				} else if len(stack) > 1 && !stack[len(stack)-1].isolate {
					stack = stack[:len(stack)-1]
				}
			}
		default: // X6
			levels[i] = top.level
			if top.override != 255 && classes[i] != bcBN {
				classes[i] = top.override
			}
		}
	}

	dirOfLevel := func(lv int) bidiClass {
		if lv%2 == 1 {
			return bcR
		}
		return bcL
	}
	sor := dirOfLevel(baseLevel)

	// W1: NSM takes previous non-BN type (or ON after isolate controls, or sor).
	for i := 0; i < n; i++ {
		if classes[i] == bcNSM {
			prevIdx := i - 1
			for prevIdx >= 0 && classes[prevIdx] == bcBN &&
				runes[prevIdx] != 0x2066 && runes[prevIdx] != 0x2067 &&
				runes[prevIdx] != 0x2068 && runes[prevIdx] != 0x2069 {
				prevIdx--
			}
			if prevIdx < 0 {
				classes[i] = dirOfLevel(levels[i])
			} else if rPrev := runes[prevIdx]; rPrev == 0x2066 || rPrev == 0x2067 || rPrev == 0x2068 || rPrev == 0x2069 {
				classes[i] = bcON
			} else {
				classes[i] = classes[prevIdx]
			}
		}
	}
	// W2: EN becomes AN if last strong type was AL.
	lastStrong := sor
	for i := 0; i < n; i++ {
		switch classes[i] {
		case bcL, bcR, bcAL:
			lastStrong = classes[i]
		case bcEN:
			if lastStrong == bcAL {
				classes[i] = bcAN
			}
		}
	}
	// W3: AL -> R.
	for i := 0; i < n; i++ {
		if classes[i] == bcAL {
			classes[i] = bcR
		}
	}
	// W4: Single ES between EN->EN; single CS between EN->EN or AN->AN.
	for i := 1; i+1 < n; i++ {
		if classes[i] != bcES && classes[i] != bcCS {
			continue
		}
		p := i - 1
		for p >= 0 && classes[p] == bcBN {
			p--
		}
		q := i + 1
		for q < n && classes[q] == bcBN {
			q++
		}
		if p < 0 || q >= n {
			continue
		}
		if classes[i] == bcES && classes[p] == bcEN && classes[q] == bcEN {
			classes[i] = bcEN
		} else if classes[i] == bcCS && classes[p] == classes[q] && (classes[p] == bcEN || classes[p] == bcAN) {
			classes[i] = classes[p]
		}
	}
	// W5: Contiguous ET runs adjacent to EN on either side -> EN.
	for i := 0; i < n; {
		if classes[i] != bcET {
			i++
			continue
		}
		j := i
		for j < n && (classes[j] == bcET || classes[j] == bcBN) {
			j++
		}
		p := i - 1
		for p >= 0 && classes[p] == bcBN {
			p--
		}
		adjEN := (p >= 0 && classes[p] == bcEN) || (j < n && classes[j] == bcEN)
		if adjEN {
			for k := i; k < j; k++ {
				if classes[k] == bcET {
					classes[k] = bcEN
				}
			}
		}
		i = j
	}
	// W6: Remaining ES/ET/CS -> ON.
	for i := 0; i < n; i++ {
		if classes[i] == bcES || classes[i] == bcET || classes[i] == bcCS {
			classes[i] = bcON
		}
	}
	// W7: EN after strong L becomes L.
	lastStrong = sor
	for i := 0; i < n; i++ {
		if classes[i] == bcL || classes[i] == bcR {
			lastStrong = classes[i]
		} else if classes[i] == bcEN && lastStrong == bcL {
			classes[i] = bcL
		}
	}

	// N0: Paired Bracket Algorithm (UAX #9 BD16 & Rule N0).
	strongSide := func(c bidiClass) (bidiClass, bool) {
		switch c {
		case bcL:
			return bcL, true
		case bcR, bcEN, bcAN:
			return bcR, true
		default:
			return 0, false
		}
	}
	{
		type openBr struct {
			idx   int
			close rune
			level int
		}
		type brPair struct {
			openIdx, closeIdx int
		}
		var brStack []openBr
		var pairs []brPair
		for i, r := range runes {
			if classes[i] != bcON {
				continue
			}
			if closeR, isOpen := bidiPairedOpen[r]; isOpen {
				if len(brStack) >= 63 {
					break // UAX #9 BD16 stack limit
				}
				brStack = append(brStack, openBr{idx: i, close: closeR, level: levels[i]})
			} else if bidiPairedClose[r] {
				for sIdx := len(brStack) - 1; sIdx >= 0; sIdx-- {
					if brStack[sIdx].close == r && brStack[sIdx].level == levels[i] {
						pairs = append(pairs, brPair{openIdx: brStack[sIdx].idx, closeIdx: i})
						brStack = brStack[:sIdx]
						break
					}
				}
			}
		}
		sort.Slice(pairs, func(i, j int) bool { return pairs[i].openIdx < pairs[j].openIdx })
		for _, pair := range pairs {
			e := dirOfLevel(levels[pair.openIdx])
			opp := bcL
			if e == bcL {
				opp = bcR
			}
			foundE, foundOpp := false, false
			for k := pair.openIdx + 1; k < pair.closeIdx; k++ {
				if st, ok := strongSide(classes[k]); ok {
					if st == e {
						foundE = true
						break
					}
					if st == opp {
						foundOpp = true
					}
				}
			}
			var resolved bidiClass
			hasResolved := false
			if foundE {
				resolved = e
				hasResolved = true
			} else if foundOpp {
				// Search backwards for preceding strong type in context (sos = e).
				ctx := e
				for k := pair.openIdx - 1; k >= 0; k-- {
					if levels[k] != levels[pair.openIdx] {
						prevLv := levels[k]
						if levels[pair.openIdx] > prevLv {
							prevLv = levels[pair.openIdx]
						}
						ctx = dirOfLevel(prevLv)
						break
					}
					if st, ok := strongSide(classes[k]); ok {
						ctx = st
						break
					}
				}
				if ctx == opp {
					resolved = opp
				} else {
					resolved = e
				}
				hasResolved = true
			}
			if hasResolved {
				classes[pair.openIdx] = resolved
				classes[pair.closeIdx] = resolved
				// Trailing NSMs immediately after resolved brackets take the same type.
				for _, pos := range []int{pair.openIdx, pair.closeIdx} {
					for k := pos + 1; k < n && origClasses[k] == bcNSM; k++ {
						classes[k] = resolved
					}
				}
			}
		}
	}

	// N1-N2: Resolve remaining neutrals (WS, ON, BN) within each embedding level.
	isNeutral := func(c bidiClass) bool { return c == bcWS || c == bcON || c == bcBN }
	for i := 0; i < n; {
		if !isNeutral(classes[i]) {
			i++
			continue
		}
		lv := levels[i]
		j := i
		for j < n && isNeutral(classes[j]) && levels[j] == lv {
			j++
		}
		var prevS bidiClass
		if i > 0 && levels[i-1] == lv {
			if st, ok := strongSide(classes[i-1]); ok {
				prevS = st
			} else {
				prevS = dirOfLevel(lv)
			}
		} else {
			prevLv := baseLevel
			if i > 0 {
				prevLv = levels[i-1]
			}
			if lv > prevLv {
				prevLv = lv
			}
			prevS = dirOfLevel(prevLv)
		}
		var nextS bidiClass
		if j < n && levels[j] == lv {
			if st, ok := strongSide(classes[j]); ok {
				nextS = st
			} else {
				nextS = dirOfLevel(lv)
			}
		} else {
			nextLv := baseLevel
			if j < n {
				nextLv = levels[j]
			}
			if lv > nextLv {
				nextLv = lv
			}
			nextS = dirOfLevel(nextLv)
		}
		fill := dirOfLevel(lv) // N2
		if prevS == nextS {
			fill = prevS // N1
		}
		for k := i; k < j; k++ {
			classes[k] = fill
		}
		i = j
	}

	// I1-I2: Implicit levels.
	maxLevel := baseLevel
	for i := 0; i < n; i++ {
		if levels[i]%2 == 0 {
			switch classes[i] {
			case bcR:
				levels[i]++
			case bcAN, bcEN:
				levels[i] += 2
			}
		} else {
			switch classes[i] {
			case bcL, bcEN, bcAN:
				levels[i]++
			}
		}
		if levels[i] > maxLevel {
			maxLevel = levels[i]
		}
	}

	// L1: segment separators, and whitespace before one or at the end of
	// the line, take the paragraph level. Without it a tab took the level
	// of the text around it, and runs on either side of it were reversed
	// together across it.
	trailing := true
	for i := n - 1; i >= 0; i-- {
		switch {
		case isBidiSegmentSeparator(runes[i]):
			levels[i], trailing = baseLevel, true
		case trailing && (isBidiL1Space(runes[i]) || origClasses[i] == bcBN):
			levels[i] = baseLevel
		default:
			trailing = false
		}
	}

	// L4: Mirror paired punctuation in odd (RTL) levels, and strip explicit bidi controls.
	type item struct {
		r       rune
		level   int
		origIdx int
		isMark  bool
	}
	items := make([]item, 0, n)
	for i, r := range runes {
		if origClasses[i] == bcBN || r == 0x200E || r == 0x200F || r == 0x061C {
			continue
		}
		if levels[i]%2 == 1 {
			if m, ok := bidiMirrors[r]; ok {
				r = m
			}
		}
		items = append(items, item{
			r:       r,
			level:   levels[i],
			origIdx: i,
			isMark:  origClasses[i] == bcNSM || unicode.Is(unicode.Mn, r),
		})
	}

	// L2: Reverse contiguous sequences at or above each level down to 1.
	for lv := maxLevel; lv >= 1; lv-- {
		for i := 0; i < len(items); {
			if items[i].level < lv {
				i++
				continue
			}
			j := i
			for j < len(items) && items[j].level >= lv {
				j++
			}
			for l, r := i, j-1; l < r; l, r = l+1, r-1 {
				items[l], items[r] = items[r], items[l]
			}
			i = j
		}
	}

	// L3: Reorder combining marks in odd (RTL) levels back after their base
	// character in original logical order so glyph engines attach diacritics to
	// the correct preceding base glyph.
	for i := 0; i < len(items); {
		if items[i].level%2 == 1 && items[i].isMark {
			j := i
			for j < len(items) && items[j].isMark && items[j].level == items[i].level {
				j++
			}
			if j < len(items) && !items[j].isMark && items[j].level == items[i].level && items[j].origIdx < items[i].origIdx {
				base := items[j]
				// Reverse the mark run back to logical order and place after base.
				marks := make([]item, j-i)
				for k := 0; k < j-i; k++ {
					marks[k] = items[j-1-k]
				}
				items[i] = base
				copy(items[i+1:j+1], marks)
				i = j + 1
				continue
			}
		}
		i++
	}

	out := make([]rune, len(items))
	for i, it := range items {
		out[i] = it.r
	}
	return string(out)
}
