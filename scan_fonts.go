package gopdf

import (
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Local font resolution and editable glyph repertoire management for
// scanned-to-editable PDF conversion.
//
// When embedding local TrueType/OpenType system fonts, each face is pre-seeded
// with printable ASCII, Latin-1, common typography/currency/math symbols, and
// script-specific digits/punctuation so the output PDF remains freely editable
// in desktop PDF editors and gopdf's Flow engine even when typing characters
// that never appeared in the original scan.

type unicodeScript string

const (
	scriptLatin      unicodeScript = "Latin"
	scriptCyrillic   unicodeScript = "Cyrillic"
	scriptGreek      unicodeScript = "Greek"
	scriptArabic     unicodeScript = "Arabic"
	scriptHebrew     unicodeScript = "Hebrew"
	scriptDevanagari unicodeScript = "Devanagari"
	scriptCJK        unicodeScript = "CJK"
	scriptSymbols    unicodeScript = "Symbols"
)

var allUnicodeScripts = []unicodeScript{
	scriptLatin,
	scriptCyrillic,
	scriptGreek,
	scriptArabic,
	scriptHebrew,
	scriptDevanagari,
	scriptCJK,
	scriptSymbols,
}

// Representative probe runes used to verify genuine glyph coverage for each
// Unicode script during one-time local font indexing.
var scriptProbeRunes = map[unicodeScript][]rune{
	scriptLatin:      {'A', 'a', 'e', '0', 'é'},
	scriptCyrillic:   {'А', 'Б', 'Д', 'Ж', 'я'},
	scriptGreek:      {'Α', 'Ω', 'α', 'π', 'ω'},
	scriptArabic:     {'ا', 'ب', 'ت', 'م', 'ن'},
	scriptHebrew:     {'א', 'ב', 'ג', 'ש', 'ת'},
	scriptDevanagari: {'अ', 'क', 'ख', 'न', 'म'},
	scriptCJK:        {'中', '国', '日', '本', '語'},
	scriptSymbols:    {'€', '£', '¥', '±', '×', '÷', '≤', '≥', '≠'},
}

type scriptFontIndex struct {
	byScript map[unicodeScript][]string
	allPaths []string
}

var (
	globalScriptIndexOnce sync.Once
	globalScriptIndex     *scriptFontIndex

	globalFontCacheMu sync.RWMutex
	globalFontCache   = make(map[string]*Font)
)

// getScriptFontIndex lazily builds the process-wide script-to-font-path index
// once per process in a thread-safe manner.
func getScriptFontIndex() *scriptFontIndex {
	globalScriptIndexOnce.Do(func() {
		globalScriptIndex = buildScriptFontIndex(systemFontDirs())
	})
	return globalScriptIndex
}

// lookupScriptFontPaths returns the verified local TTF/OTF/TTC paths indexed
// for script in O(1) after the one-time index initialization.
func lookupScriptFontPaths(script unicodeScript) []string {
	idx := getScriptFontIndex()
	if idx == nil {
		return nil
	}
	return idx.byScript[script]
}

// loadCachedSystemFont reads and parses a system font path once per process
// and caches the immutable *Font safely across goroutines.
func loadCachedSystemFont(path string) *Font {
	if path == "" {
		return nil
	}
	globalFontCacheMu.RLock()
	f, seen := globalFontCache[path]
	globalFontCacheMu.RUnlock()
	if seen {
		return f
	}
	var parsed *Font
	if data, err := os.ReadFile(path); err == nil {
		if pf, err := ParseFont(data); err == nil && pf.ttf != nil && len(pf.ttf.cmap) > 0 {
			parsed = pf
		}
	}
	globalFontCacheMu.Lock()
	if existing, ok := globalFontCache[path]; ok {
		globalFontCacheMu.Unlock()
		return existing
	}
	globalFontCache[path] = parsed
	globalFontCacheMu.Unlock()
	return parsed
}

// buildScriptFontIndex scans dirs once and probes only lightweight SFNT/TTC
// headers + cmap tables to map each Unicode script to verified local font paths.
func buildScriptFontIndex(dirs []string) *scriptFontIndex {
	rawPaths := scanFontFiles(dirs)
	idx := &scriptFontIndex{
		byScript: make(map[unicodeScript][]string, len(allUnicodeScripts)),
		allPaths: rawPaths,
	}
	if len(rawPaths) == 0 {
		return idx
	}

	// Build flat deduplicated list of all probe runes across scripts so each
	// candidate font file is opened at most once.
	probeSeen := make(map[rune]bool, 64)
	allProbes := make([]rune, 0, 64)
	for _, sc := range allUnicodeScripts {
		for _, r := range scriptProbeRunes[sc] {
			if !probeSeen[r] {
				probeSeen[r] = true
				allProbes = append(allProbes, r)
			}
		}
	}

	// Prioritize clean, regular-weight, broad-coverage system fonts first so
	// all 8 scripts resolve within the first few dozen files.
	type scoredPath struct {
		path  string
		score int
	}
	candidates := make([]scoredPath, 0, len(rawPaths))
	for _, p := range rawPaths {
		if isExcludedFallbackFont(p) {
			continue
		}
		candidates = append(candidates, scoredPath{
			path:  p,
			score: scriptCandidatePriority(p),
		})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].score > candidates[j].score
	})

	const maxPerScript = 3
	allFull := func() bool {
		for _, sc := range allUnicodeScripts {
			if len(idx.byScript[sc]) < maxPerScript {
				return false
			}
		}
		return true
	}

	for _, cand := range candidates {
		if allFull() {
			break
		}
		hits, symbolCmap, ok := probeFontCmapRunes(cand.path, allProbes)
		if !ok {
			continue
		}
		for _, sc := range allUnicodeScripts {
			if len(idx.byScript[sc]) >= maxPerScript {
				continue
			}
			// Never use a symbolic-encoding font for text scripts.
			if symbolCmap && sc != scriptSymbols {
				continue
			}
			if scriptProbeMatches(sc, hits) {
				idx.byScript[sc] = append(idx.byScript[sc], cand.path)
			}
		}
	}
	return idx
}

func scriptProbeMatches(sc unicodeScript, hits map[rune]bool) bool {
	probes := scriptProbeRunes[sc]
	if len(probes) == 0 {
		return false
	}
	matched := 0
	for _, r := range probes {
		if hits[r] {
			matched++
		}
	}
	switch sc {
	case scriptSymbols:
		// Require at least 5 of the 9 currency/math/operator probes.
		return matched >= 5
	case scriptCJK:
		// Require at least 4 of the 5 common CJK ideograph probes.
		return matched >= 4
	default:
		return matched == len(probes)
	}
}

func isExcludedFallbackFont(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	for _, bad := range []string{
		"lastresort", "emoji", "dingbat", "wingding", "webding",
		"braille", "ornament", "zapfdingbats", "bodoniornaments",
		"hoefler text ornaments", "apple color emoji",
	} {
		if strings.Contains(base, bad) {
			return true
		}
	}
	return false
}

func scriptCandidatePriority(path string) int {
	name := strings.ToLower(filepath.Base(path))
	name = strings.TrimSuffix(name, filepath.Ext(name))
	flat := strings.ReplaceAll(strings.ReplaceAll(name, " ", ""), "-", "")
	score := 0

	// Strongly prefer clean, standard cross-script and script-specific system faces.
	for _, good := range []string{
		"arialunicode", "arial", "helvetica", "dejavusans", "liberationsans",
		"notosans", "notoserif", "segoeui", "tahoma", "lucidagrande", "geneva",
		"timesnewroman", "times", "geezapro", "damascus", "alnile", "baghdad",
		"arialhebrew", "raanana", "newpeninim", "kohinoor", "devanagari",
		"pingfang", "hiragino", "songti", "stheiti", "stsong", "yugothic",
		"meiryo", "msgothic", "sourcehan", "wenquanyi", "applesymbols", "stix",
		"cambria", "menlo", "symbol",
	} {
		if strings.Contains(flat, good) {
			score += 20
			break
		}
	}
	// Prefer .ttf/.otf over large multi-face .ttc collections when tied.
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ttf":
		score += 4
	case ".otf":
		score += 2
	}
	// Penalize decorative/extreme weights for general fallback readability.
	for _, pen := range []string{
		"italic", "oblique", "bold", "black", "heavy", "thin", "ultralight",
		"condensed", "compressed", "narrow", "rounded", "chalk", "handwriting",
		"marker", "brush", "script", "poster", "display",
	} {
		if strings.Contains(flat, pen) {
			score -= 5
		}
	}
	return score
}

// scriptForRune classifies r into one of the indexed Unicode script buckets.
func scriptForRune(r rune) unicodeScript {
	switch {
	case isCJKIdeographOrKana(r) || unicode.Is(unicode.Hangul, r):
		return scriptCJK
	case unicode.Is(unicode.Cyrillic, r):
		return scriptCyrillic
	case unicode.Is(unicode.Greek, r):
		return scriptGreek
	case unicode.Is(unicode.Arabic, r) || (r >= 0xFB50 && r <= 0xFDFF) || (r >= 0xFE70 && r <= 0xFEFF):
		return scriptArabic
	case unicode.Is(unicode.Hebrew, r) || (r >= 0xFB1D && r <= 0xFB4F):
		return scriptHebrew
	case unicode.Is(unicode.Devanagari, r):
		return scriptDevanagari
	case r >= 0x2000 && r <= 0x2BFF || unicode.IsSymbol(r):
		return scriptSymbols
	default:
		return scriptLatin
	}
}

// probeFontCmapRunes reads ONLY the SFNT/TTC table directory, maxp glyph count,
// and cmap table from path to test coverage of probes in microseconds without
// loading multi-megabyte glyph outline tables into memory.
func probeFontCmapRunes(path string, probes []rune) (hits map[rune]bool, symbolCmap bool, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, false, false
	}
	fileSize := info.Size()
	if fileSize < 12 {
		return nil, false, false
	}

	var hdr [16]byte
	nRead := 16
	if fileSize < 16 {
		nRead = 12
	}
	if _, err := f.ReadAt(hdr[:nRead], 0); err != nil && err != io.EOF {
		return nil, false, false
	}

	var base int64
	var sfntHdr [12]byte
	if string(hdr[0:4]) == "ttcf" {
		if fileSize < 16 {
			return nil, false, false
		}
		base = int64(binary.BigEndian.Uint32(hdr[12:16]))
		if base < 0 || base+12 > fileSize {
			return nil, false, false
		}
		if _, err := f.ReadAt(sfntHdr[:], base); err != nil {
			return nil, false, false
		}
	} else {
		copy(sfntHdr[:], hdr[:12])
	}

	cff := false
	switch binary.BigEndian.Uint32(sfntHdr[0:4]) {
	case 0x00010000, 0x74727565: // TrueType 1.0 or 'true'
	case 0x4F54544F: // 'OTTO' CFF OpenType
		cff = true
	default:
		return nil, false, false
	}

	numTables := int(binary.BigEndian.Uint16(sfntHdr[4:6]))
	if numTables <= 0 || numTables > 512 || base+12+int64(numTables)*16 > fileSize {
		return nil, false, false
	}

	dirBuf := make([]byte, numTables*16)
	if _, err := f.ReadAt(dirBuf, base+12); err != nil {
		return nil, false, false
	}

	var (
		hasHead, hasMaxp, hasHhea, hasHmtx, hasLoca, hasGlyf, hasCFF bool
		cmapOff, cmapLen                                             int64
		maxpOff, maxpLen                                             int64
	)
	for i := 0; i < numTables; i++ {
		rec := i * 16
		tag := string(dirBuf[rec : rec+4])
		off := int64(binary.BigEndian.Uint32(dirBuf[rec+8 : rec+12]))
		length := int64(binary.BigEndian.Uint32(dirBuf[rec+12 : rec+16]))
		if off < 0 || length < 0 || off+length > fileSize {
			return nil, false, false
		}
		switch tag {
		case "head":
			hasHead = length >= 54
		case "maxp":
			hasMaxp = length >= 6
			maxpOff, maxpLen = off, length
		case "hhea":
			hasHhea = length >= 36
		case "hmtx":
			hasHmtx = length >= 4
		case "loca":
			hasLoca = length > 0
		case "glyf":
			hasGlyf = length > 0
		case "CFF ":
			hasCFF = length > 0
		case "cmap":
			cmapOff, cmapLen = off, length
		}
	}

	if !hasHead || !hasMaxp || !hasHhea || !hasHmtx || cmapLen < 4 || maxpLen < 6 {
		return nil, false, false
	}
	if cff {
		if !hasCFF {
			return nil, false, false
		}
	} else if !hasLoca || !hasGlyf {
		return nil, false, false
	}
	if cmapLen > 16<<20 {
		return nil, false, false
	}

	var maxpBuf [6]byte
	if _, err := f.ReadAt(maxpBuf[:], maxpOff); err != nil {
		return nil, false, false
	}
	numGlyphs := int(binary.BigEndian.Uint16(maxpBuf[4:6]))
	if numGlyphs <= 0 {
		return nil, false, false
	}

	cmap := make([]byte, cmapLen)
	if _, err := f.ReadAt(cmap, cmapOff); err != nil {
		return nil, false, false
	}

	numSub := int(binary.BigEndian.Uint16(cmap[2:4]))
	if len(cmap) < 4+numSub*8 {
		return nil, false, false
	}
	best, bestScore := -1, -1
	for i := 0; i < numSub; i++ {
		platform := binary.BigEndian.Uint16(cmap[4+i*8 : 4+i*8+2])
		encoding := binary.BigEndian.Uint16(cmap[4+i*8+2 : 4+i*8+4])
		score := -1
		switch {
		case platform == 3 && encoding == 10:
			score = 4
		case platform == 0:
			score = 3
		case platform == 3 && encoding == 1:
			score = 3
		case platform == 3 && encoding == 0:
			score = 2
		case platform == 1 && encoding == 0:
			score = 1
		}
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	if bestScore < 0 {
		return nil, false, false
	}
	symbolCmap = bestScore == 2
	subOff := int(binary.BigEndian.Uint32(cmap[4+best*8+4 : 4+best*8+8]))
	if subOff < 0 || subOff+2 > len(cmap) {
		return nil, false, false
	}
	sub := cmap[subOff:]
	format := binary.BigEndian.Uint16(sub[0:2])
	hits = make(map[rune]bool, len(probes))
	for _, r := range probes {
		if gid := lookupCmapSubtableRune(sub, format, numGlyphs, r); gid != 0 {
			hits[r] = true
		}
	}
	switch format {
	case 0, 4, 6, 12:
		return hits, symbolCmap, true
	default:
		return nil, false, false
	}
}

func lookupCmapSubtableRune(t []byte, format uint16, numGlyphs int, r rune) uint16 {
	switch format {
	case 0:
		if r < 0 || r >= 256 || len(t) < 262 {
			return 0
		}
		gid := uint16(t[6+r])
		if int(gid) < numGlyphs {
			return gid
		}
		return 0

	case 6:
		if len(t) < 10 {
			return 0
		}
		first := rune(binary.BigEndian.Uint16(t[6:8]))
		count := rune(binary.BigEndian.Uint16(t[8:10]))
		if r < first || r >= first+count || 10+int(count)*2 > len(t) {
			return 0
		}
		gid := binary.BigEndian.Uint16(t[10+int(r-first)*2 : 10+int(r-first)*2+2])
		if int(gid) < numGlyphs {
			return gid
		}
		return 0

	case 4:
		if r < 0 || r >= 0xFFFF || len(t) < 14 {
			return 0
		}
		segCount := int(binary.BigEndian.Uint16(t[6:8])) / 2
		if segCount <= 0 || len(t) < 16+segCount*8 {
			return 0
		}
		endOff := 14
		startOff := endOff + segCount*2 + 2
		deltaOff := startOff + segCount*2
		rangeOff := deltaOff + segCount*2
		target := uint16(r)
		// Binary search the sorted endCode array for the first segment with end >= target.
		lo, hi := 0, segCount-1
		for lo < hi {
			mid := lo + (hi-lo)/2
			end := binary.BigEndian.Uint16(t[endOff+mid*2 : endOff+mid*2+2])
			if end < target {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		seg := lo
		end := binary.BigEndian.Uint16(t[endOff+seg*2 : endOff+seg*2+2])
		start := binary.BigEndian.Uint16(t[startOff+seg*2 : startOff+seg*2+2])
		if target < start || target > end {
			return 0
		}
		delta := binary.BigEndian.Uint16(t[deltaOff+seg*2 : deltaOff+seg*2+2])
		ro := int(binary.BigEndian.Uint16(t[rangeOff+seg*2 : rangeOff+seg*2+2]))
		var gid uint16
		if ro == 0 {
			gid = target + delta
		} else {
			idx := rangeOff + seg*2 + ro + int(target-start)*2
			if idx < 0 || idx+2 > len(t) {
				return 0
			}
			gid = binary.BigEndian.Uint16(t[idx : idx+2])
			if gid != 0 {
				gid += delta
			}
		}
		if gid != 0 && int(gid) < numGlyphs {
			return gid
		}
		return 0

	case 12:
		if r < 0 || len(t) < 16 {
			return 0
		}
		nGroups := int(binary.BigEndian.Uint32(t[12:16]))
		if nGroups <= 0 || len(t) < 16+nGroups*12 {
			return 0
		}
		target := uint32(r)
		lo, hi := 0, nGroups-1
		for lo <= hi {
			mid := lo + (hi-lo)/2
			off := 16 + mid*12
			start := binary.BigEndian.Uint32(t[off : off+4])
			end := binary.BigEndian.Uint32(t[off+4 : off+8])
			if target < start {
				hi = mid - 1
			} else if target > end {
				lo = mid + 1
			} else {
				gid := binary.BigEndian.Uint32(t[off+8:off+12]) + (target - start)
				if gid != 0 && gid < uint32(numGlyphs) && gid <= 0xFFFF {
					return uint16(gid)
				}
				return 0
			}
		}
		return 0
	default:
		return 0
	}
}

// isCJKIdeographOrKana reports whether r is a Han ideograph, Hiragana,
// Katakana, or CJK fullwidth punctuation character where adjacent words are
// normally joined without inserting an ASCII space.
func isCJKIdeographOrKana(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		(r >= 0x3000 && r <= 0x303F) ||
		(r >= 0xFF01 && r <= 0xFF60) ||
		(r >= 0xFF65 && r <= 0xFF9F)
}

// joinSpanWords joins prev and next into one text string, inserting a normal
// ASCII space for Latin/European/RTL/Hangul words while joining adjacent CJK
// Han/Hiragana/Katakana ideographs cleanly without an unnatural ASCII space.
func joinSpanWords(prev, next string) string {
	if prev == "" {
		return next
	}
	if next == "" {
		return prev
	}
	rPrev, _ := utf8.DecodeLastRuneInString(prev)
	rNext, _ := utf8.DecodeRuneInString(next)
	if unicode.IsSpace(rPrev) || unicode.IsSpace(rNext) {
		return prev + next
	}
	if isCJKIdeographOrKana(rPrev) && isCJKIdeographOrKana(rNext) {
		return prev + next
	}
	return prev + " " + next
}

// isRTLRune reports whether r belongs to a right-to-left script (Arabic,
// Hebrew, Syriac, Thaana, NKo, and their presentation forms).
func isRTLRune(r rune) bool {
	if r < 0x0590 {
		return false
	}
	if unicode.Is(unicode.Hebrew, r) ||
		unicode.Is(unicode.Arabic, r) ||
		unicode.Is(unicode.Syriac, r) ||
		unicode.Is(unicode.Thaana, r) ||
		unicode.Is(unicode.Nko, r) {
		return true
	}
	if (r >= 0xFB1D && r <= 0xFDFF) || (r >= 0xFE70 && r <= 0xFEFF) {
		return true
	}
	return false
}

func wordVisualX0(w analyzedWord) int {
	if w.inkX1 > w.inkX0 || w.inkX0 > 0 {
		return w.inkX0
	}
	return w.raw.X
}

func wordVisualX1(w analyzedWord) int {
	if w.inkX1 > w.inkX0 || w.inkX1 > 0 {
		return w.inkX1
	}
	if w.raw.W > 0 {
		return w.raw.X + w.raw.W - 1
	}
	return w.raw.X
}

func wordScriptBalance(s string) (rtlCount, ltrCount int) {
	for _, r := range s {
		if isRTLRune(r) {
			rtlCount++
		} else if unicode.IsLetter(r) {
			ltrCount++
		}
	}
	return rtlCount, ltrCount
}

func isEmbeddedLTRWord(s string) bool {
	hasLTR := false
	for _, r := range s {
		if isRTLRune(r) {
			return false
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasLTR = true
		}
	}
	return hasLTR
}

// reorderRTLLineWords ensures that when a line is predominantly Arabic/Hebrew
// RTL, its words are ordered in logical right-to-left reading order (preserving
// internal left-to-right order for embedded LTR/numeric multi-word runs), while
// keeping visual bounds accurate. Non-RTL lines are returned unchanged in order.
func reorderRTLLineWords(words []analyzedWord) []analyzedWord {
	if len(words) <= 1 {
		out := make([]analyzedWord, len(words))
		copy(out, words)
		return out
	}

	totalRTL, totalLTR := 0, 0
	for _, w := range words {
		rc, lc := wordScriptBalance(w.text)
		totalRTL += rc
		totalLTR += lc
	}

	// Copy in visual left-to-right order to inspect rightmost word on ties.
	visLTR := make([]analyzedWord, len(words))
	copy(visLTR, words)
	sort.SliceStable(visLTR, func(i, j int) bool {
		xi, xj := wordVisualX0(visLTR[i]), wordVisualX0(visLTR[j])
		if xi != xj {
			return xi < xj
		}
		return wordVisualX1(visLTR[i]) < wordVisualX1(visLTR[j])
	})

	isRTL := totalRTL > 0 && totalRTL > totalLTR
	if !isRTL && totalRTL > 0 && totalRTL == totalLTR {
		rc, lc := wordScriptBalance(visLTR[len(visLTR)-1].text)
		isRTL = rc > lc
	}
	if !isRTL {
		out := make([]analyzedWord, len(words))
		copy(out, words)
		return out
	}

	// Base direction is RTL: order words right-to-left by descending visual X.
	out := make([]analyzedWord, len(visLTR))
	for i := range visLTR {
		out[i] = visLTR[len(visLTR)-1-i]
	}

	// Keep contiguous embedded multi-word LTR runs (e.g. English phrases or
	// numbers inside an Arabic/Hebrew sentence) in their natural LTR order.
	for i := 0; i < len(out); {
		if !isEmbeddedLTRWord(out[i].text) {
			i++
			continue
		}
		j := i + 1
		for j < len(out) && isEmbeddedLTRWord(out[j].text) {
			j++
		}
		if j-i >= 2 {
			for l, r := i, j-1; l < r; l, r = l+1, r-1 {
				out[l], out[r] = out[r], out[l]
			}
		}
		i = j
	}
	return out
}

type scanFontManager struct {
	doc          *Document
	embed        bool
	resolver     func(FontRequest) []byte
	slots        map[fontStyleKey]*Font
	seeded       map[*Font]bool
	unicodeFB    []*Font // extra local fonts loaded for non-Latin scripts
	scriptFonts  map[unicodeScript]*Font
	missingRunes map[rune]bool
	scannedAll   bool
	allPaths     []string
}

func newScanFontManager(doc *Document, embed bool, resolver func(FontRequest) []byte) *scanFontManager {
	if embed && resolver == nil {
		resolver = SystemFonts()
	}
	return &scanFontManager{
		doc:          doc,
		embed:        embed,
		resolver:     resolver,
		slots:        make(map[fontStyleKey]*Font),
		seeded:       make(map[*Font]bool),
		scriptFonts:  make(map[unicodeScript]*Font),
		missingRunes: make(map[rune]bool),
	}
}

// fontFor returns the best local *Font matching style (embedded TTF when
// enabled and available locally, otherwise the matching Standard 14 font).
func (fm *scanFontManager) fontFor(style fontStyleKey) *Font {
	if f, ok := fm.slots[style]; ok {
		return f
	}
	var chosen *Font
	if fm.embed && fm.resolver != nil {
		req := fontRequestForStyle(style)
		if data := fm.resolver(req); len(data) > 0 {
			if f, err := ParseFont(data); err == nil && f.ttf != nil && len(f.ttf.cmap) > 0 {
				// Verify basic ASCII support before committing.
				if fontCoversBasicASCII(f) {
					chosen = f
				}
			}
		}
	}
	if chosen == nil {
		chosen = standardFontForStyle(style)
	}
	fm.slots[style] = chosen
	fm.seedEditableRepertoire(chosen)
	return chosen
}

func (fm *scanFontManager) registerFallbackFont(sc unicodeScript, f *Font) {
	if f == nil {
		return
	}
	found := false
	for _, existing := range fm.unicodeFB {
		if existing == f {
			found = true
			break
		}
	}
	if !found {
		fm.unicodeFB = append(fm.unicodeFB, f)
	}
	if fm.scriptFonts != nil {
		if _, ok := fm.scriptFonts[sc]; !ok {
			fm.scriptFonts[sc] = f
		}
	}
	fm.seedEditableRepertoire(f)
}

// fontForRune returns a font supporting r (preferring primary, then cached
// Unicode fallback fonts, then O(1) script-indexed local system fonts).
func (fm *scanFontManager) fontForRune(primary *Font, r rune) *Font {
	if fontSupportsRune(primary, r) {
		return primary
	}
	if !fm.embed {
		// Even with embed=false, if the text contains non-WinAnsi Unicode
		// runes and a local font exists, try to resolve a Unicode font so
		// characters are never silently lost as '?'.
		if r < 0x80 {
			return primary
		}
	}
	script := scriptForRune(r)
	if sf, ok := fm.scriptFonts[script]; ok && fontSupportsRune(sf, r) {
		return sf
	}
	for _, fb := range fm.unicodeFB {
		if fontSupportsRune(fb, r) {
			return fb
		}
	}
	if fm.missingRunes != nil && fm.missingRunes[r] {
		return primary
	}

	// O(1) lookup against the lazily initialized process-wide script font index.
	idx := getScriptFontIndex()
	tryPaths := func(paths []string) *Font {
		for _, p := range paths {
			if f := loadCachedSystemFont(p); f != nil && fontSupportsRune(f, r) {
				fm.registerFallbackFont(script, f)
				return f
			}
		}
		return nil
	}

	if f := tryPaths(idx.byScript[script]); f != nil {
		return f
	}
	// Check secondary scripts that frequently cover cross-script symbols/punctuation.
	for _, alt := range []unicodeScript{scriptSymbols, scriptLatin, scriptCJK} {
		if alt == script {
			continue
		}
		if f := tryPaths(idx.byScript[alt]); f != nil {
			return f
		}
	}

	// Rare glyph fallback: probe only cmap tables of remaining system fonts
	// rather than reading and fully parsing hundreds of font files.
	if !fm.scannedAll {
		fm.scannedAll = true
		fm.allPaths = idx.allPaths
	}
	probe := []rune{r}
	for _, p := range fm.allPaths {
		if isExcludedFallbackFont(p) {
			continue
		}
		hits, _, ok := probeFontCmapRunes(p, probe)
		if !ok || !hits[r] {
			continue
		}
		if f := loadCachedSystemFont(p); f != nil && fontSupportsRune(f, r) {
			fm.registerFallbackFont(script, f)
			return f
		}
	}
	if fm.missingRunes != nil {
		fm.missingRunes[r] = true
	}
	return primary
}

type styledFontRun struct {
	font *Font
	text string
}

// splitByFont splits text into contiguous runs each supported by its own font,
// so multilingual scans (e.g. Latin + Greek/Cyrillic/Arabic/Hebrew/CJK/symbols)
// render cleanly with zero missing glyphs.
func (fm *scanFontManager) splitByFont(style fontStyleKey, text string) []styledFontRun {
	primary := fm.fontFor(style)
	if text == "" {
		return nil
	}
	// Fast path: all runes supported by primary.
	allOK := true
	for _, r := range text {
		if !fontSupportsRune(primary, r) {
			allOK = false
			break
		}
	}
	if allOK {
		return []styledFontRun{{font: primary, text: text}}
	}

	var runs []styledFontRun
	var curFont *Font
	var buf strings.Builder
	flush := func() {
		if buf.Len() > 0 && curFont != nil {
			runs = append(runs, styledFontRun{font: curFont, text: buf.String()})
			buf.Reset()
		}
	}
	for _, r := range text {
		f := fm.fontForRune(primary, r)
		if f != curFont {
			flush()
			curFont = f
		}
		buf.WriteRune(r)
	}
	flush()
	return runs
}

// seedEditableRepertoire pre-registers printable ASCII, Latin-1, common
// currency/math/typography glyphs, and basic script-specific digits/punctuation
// in an embedded TTF font so subsequent editing in Acrobat, Preview, Word,
// LibreOffice, or gopdf.Flows() never encounters missing-glyph errors when
// typing characters absent from the original scan.
func (fm *scanFontManager) seedEditableRepertoire(f *Font) {
	if f == nil || f.ttf == nil || fm.seeded[f] {
		return
	}
	fm.seeded[f] = true
	if fm.doc == nil {
		return
	}
	idx := fm.doc.addFont(f)
	usage := fm.doc.glyphUsage(idx)
	addRune := func(r rune) {
		if gid, ok := f.ttf.cmap[r]; ok && gid != 0 {
			if _, exists := usage[gid]; !exists {
				usage[gid] = r
			}
		}
	}
	// Printable ASCII (includes digits 0-9 and basic punctuation for all fonts).
	for r := rune(0x20); r <= 0x7E; r++ {
		addRune(r)
	}
	// Latin-1 Supplement.
	for r := rune(0xA0); r <= 0xFF; r++ {
		addRune(r)
	}
	// Common currency, typography, and mathematical symbols.
	for _, r := range []rune{
		'€', '£', '¥', '₹',
		'–', '—', '‘', '’', '“', '”', '•', '…',
		'™', '©', '®', '°', '±', '×', '÷', '§',
		'≤', '≥', '≠',
	} {
		addRune(r)
	}
	// Script-specific digits and punctuation for non-Latin fallback fonts
	// (only registered when the font's cmap actually carries the glyph).
	for r := rune(0x0660); r <= 0x0669; r++ { // Arabic-Indic digits
		addRune(r)
	}
	for r := rune(0x06F0); r <= 0x06F9; r++ { // Extended Arabic-Indic digits
		addRune(r)
	}
	for r := rune(0x0966); r <= 0x096F; r++ { // Devanagari digits
		addRune(r)
	}
	for r := rune(0xFF10); r <= 0xFF19; r++ { // Fullwidth CJK digits
		addRune(r)
	}
	for _, r := range []rune{
		'،', '؛', '؟', // Arabic punctuation
		'׳', '״', '־', // Hebrew punctuation
		'।', '॥', // Devanagari danda
		'、', '。', '「', '」', '（', '）', '，', '．', '：', '；', '！', '？', // CJK punctuation
		'«', '»', '№', // European/Cyrillic punctuation
	} {
		addRune(r)
	}
	// Pre-seed Arabic Presentation Forms (contextual isolated/initial/medial/final
	// + Lam-Alef ligatures) on Arabic-capable fonts so BiDi-shaped glyphs render
	// cleanly in every PDF viewer.
	if gid, ok := f.ttf.cmap['ا']; ok && gid != 0 {
		for _, r := range arabicShapingRunes() {
			addRune(r)
		}
	}
}

func fontRequestForStyle(s fontStyleKey) FontRequest {
	req := FontRequest{
		Bold:   s.bold,
		Italic: s.italic,
		Serif:  s.serif,
		Fixed:  s.mono,
	}
	var base string
	switch {
	case s.mono:
		base = "CourierNew"
	case s.face != "" && isSerifTypeface(s.face) == s.serif:
		base = compactFamily(s.face)
	case s.serif:
		base = "TimesNewRoman"
	default:
		base = "Arial"
	}
	switch {
	case s.bold && s.italic:
		req.BaseFont = base + "-BoldItalic"
	case s.bold:
		req.BaseFont = base + "-Bold"
	case s.italic:
		req.BaseFont = base + "-Italic"
	default:
		req.BaseFont = base
	}
	return req
}

func standardFontForStyle(s fontStyleKey) *Font {
	switch {
	case s.mono:
		switch {
		case s.bold && s.italic:
			return CourierBoldOblique
		case s.bold:
			return CourierBold
		case s.italic:
			return CourierOblique
		default:
			return Courier
		}
	case s.serif:
		switch {
		case s.bold && s.italic:
			return TimesBoldItalic
		case s.bold:
			return TimesBold
		case s.italic:
			return TimesItalic
		default:
			return TimesRoman
		}
	default:
		switch {
		case s.bold && s.italic:
			return HelveticaBoldOblique
		case s.bold:
			return HelveticaBold
		case s.italic:
			return HelveticaOblique
		default:
			return Helvetica
		}
	}
}

func fontCoversBasicASCII(f *Font) bool {
	if f == nil || f.ttf == nil {
		return false
	}
	for _, r := range []rune{' ', 'A', 'Z', 'a', 'z', '0', '9', '.', ','} {
		if gid, ok := f.ttf.cmap[r]; !ok || gid == 0 {
			return false
		}
	}
	return true
}

func fontSupportsRune(f *Font, r rune) bool {
	if f == nil {
		return false
	}
	if f.ttf != nil {
		gid, ok := f.ttf.cmap[r]
		return ok && gid != 0
	}
	// Standard 14 WinAnsi font: check ASCII or WinAnsi mapping.
	if r >= 0x20 && r <= 0x7E {
		return true
	}
	if r >= 0xA0 && r <= 0xFF {
		return true
	}
	_, ok := winAnsiSpecials[r]
	return ok
}
