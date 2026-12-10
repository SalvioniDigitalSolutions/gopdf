package gopdf

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ConvertedFootnote represents a footnote detected in the lower zone of a
// converted page, linked back to the nearest body block referencing its marker.
// RefBlockIndex is -1 when no referencing body block was found on the page.
type ConvertedFootnote struct {
	Marker        string  `json:"marker"`
	Text          string  `json:"text"`
	BlockIndex    int     `json:"block_index"`
	RefBlockIndex int     `json:"ref_block_index"`
	X             float64 `json:"x"`
	Y             float64 `json:"y"`
	W             float64 `json:"w"`
	H             float64 `json:"h"`
}

// ConvertedCaption represents a table or figure caption detected on a
// converted page. Kind is "table" or "figure". TargetIndex is the index into
// the page's TablesDetail slice for matched table captions, or -1 for figure
// captions and unmatched table captions.
type ConvertedCaption struct {
	Kind        string  `json:"kind"`
	Label       string  `json:"label"`
	Text        string  `json:"text"`
	TargetIndex int     `json:"target_index"`
	BlockIndex  int     `json:"block_index"`
	X           float64 `json:"x"`
	Y           float64 `json:"y"`
	W           float64 `json:"w"`
	H           float64 `json:"h"`
}

// detectFootnotesAndCaptions scans a page's blocks and tables to identify:
//  1. Bottom-zone footnotes (lower ~28% of page, skipping running headers,
//     footers, and artifacts) starting with numeric, bracketed, symbolic, or
//     Unicode superscript markers, linked to the nearest referencing body block.
//  2. Table and figure captions (Table, Figure, Fig., Chart, Exhibit) with
//     table captions linked 1-to-1 to the closest table on the page.
func detectFootnotesAndCaptions(blocks []ConvertedBlock, tables []ConvertedTable, pageH float64) ([]ConvertedFootnote, []ConvertedCaption) {
	if len(blocks) == 0 {
		return nil, nil
	}

	effPageH := pageH
	if effPageH <= 0 {
		maxY := 0.0
		for _, b := range blocks {
			if bot := b.Y + b.H; bot > maxY {
				maxY = bot
			}
			if b.Y > maxY {
				maxY = b.Y
			}
		}
		for _, tb := range tables {
			if bot := tb.Y + tb.H; bot > maxY {
				maxY = bot
			}
			if tb.Y > maxY {
				maxY = tb.Y
			}
		}
		if maxY > 100 {
			effPageH = maxY / 0.95
		}
	}

	// Pass 1: Detect captions across the whole page (excluding running
	// headers/footers/artifacts and interior table cells).
	var captions []ConvertedCaption
	captionBlockSet := make(map[int]bool)
	for i, b := range blocks {
		if isIgnoredStructuralRole(b.Role) || b.InTable || b.Role == "TH" || b.Role == "TD" {
			continue
		}
		kind, label, text, ok := parseCaptionBlock(b.Text)
		if !ok {
			continue
		}
		captionBlockSet[i] = true
		captions = append(captions, ConvertedCaption{
			Kind:        kind,
			Label:       label,
			Text:        text,
			TargetIndex: -1,
			BlockIndex:  i,
			X:           b.X,
			Y:           b.Y,
			W:           b.W,
			H:           b.H,
		})
	}

	// Link table captions 1-to-1 to the closest table by vertical/horizontal gap.
	if len(captions) > 0 && len(tables) > 0 {
		type capTblPair struct {
			capIdx int
			tblIdx int
			dist   float64
			above  bool
		}
		var pairs []capTblPair
		for ci, cap := range captions {
			if cap.Kind != "table" {
				continue
			}
			for ti, tb := range tables {
				dist, above := captionTableDistance(cap, tb)
				pairs = append(pairs, capTblPair{
					capIdx: ci,
					tblIdx: ti,
					dist:   dist,
					above:  above,
				})
			}
		}
		sort.SliceStable(pairs, func(i, j int) bool {
			if math.Abs(pairs[i].dist-pairs[j].dist) > 1e-6 {
				return pairs[i].dist < pairs[j].dist
			}
			if pairs[i].above != pairs[j].above {
				return pairs[i].above
			}
			if pairs[i].tblIdx != pairs[j].tblIdx {
				return pairs[i].tblIdx < pairs[j].tblIdx
			}
			return pairs[i].capIdx < pairs[j].capIdx
		})
		usedCap := make([]bool, len(captions))
		usedTbl := make([]bool, len(tables))
		for _, p := range pairs {
			if usedCap[p.capIdx] || usedTbl[p.tblIdx] {
				continue
			}
			captions[p.capIdx].TargetIndex = p.tblIdx
			usedCap[p.capIdx] = true
			usedTbl[p.tblIdx] = true
		}
	}

	// Pass 2: Detect bottom-zone footnotes (lower ~28% of page).
	var footnotes []ConvertedFootnote
	footnoteBlockSet := make(map[int]bool)
	if effPageH > 0 {
		bottomZoneY := effPageH * 0.72
		for i, b := range blocks {
			if captionBlockSet[i] || isIgnoredStructuralRole(b.Role) || isHeadingRole(b.Role) ||
				b.InTable || b.Role == "TH" || b.Role == "TD" {
				continue
			}
			if b.Y < bottomZoneY-1e-6 {
				continue
			}
			marker, body, ok := parseFootnoteMarker(b.Text)
			if !ok {
				continue
			}
			footnoteBlockSet[i] = true
			footnotes = append(footnotes, ConvertedFootnote{
				Marker:        marker,
				Text:          body,
				BlockIndex:    i,
				RefBlockIndex: -1,
				X:             b.X,
				Y:             b.Y,
				W:             b.W,
				H:             b.H,
			})
		}
	}

	// Pass 3: Link each footnote to the nearest referencing body block.
	for fi := range footnotes {
		fn := &footnotes[fi]
		bestIdx := -1
		bestTier := 0
		bestAbove := false
		bestDist := math.Inf(1)
		bestIdxDist := math.MaxInt

		for bi, b := range blocks {
			if footnoteBlockSet[bi] || isIgnoredStructuralRole(b.Role) {
				continue
			}
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			tier := matchFootnoteReference(b.Text, fn.Marker)
			if tier == 0 {
				continue
			}

			above := b.Y <= fn.Y+2.0
			var dist float64
			if b.Y > 0 || b.H > 0 {
				if above {
					dist = fn.Y - (b.Y + b.H)
					if dist < 0 {
						dist = 0
					}
				} else {
					dist = b.Y - (fn.Y + fn.H)
					if dist < 0 {
						dist = 0
					}
				}
			}
			idxDist := fn.BlockIndex - bi
			if idxDist < 0 {
				idxDist = -idxDist
			}

			better := false
			switch {
			case bestIdx < 0:
				better = true
			case tier != bestTier:
				better = tier > bestTier
			case above != bestAbove:
				better = above
			case math.Abs(dist-bestDist) > 1e-6:
				better = dist < bestDist
			default:
				better = idxDist < bestIdxDist
			}
			if better {
				bestIdx = bi
				bestTier = tier
				bestAbove = above
				bestDist = dist
				bestIdxDist = idxDist
			}
		}
		fn.RefBlockIndex = bestIdx
	}

	return footnotes, captions
}

func isIgnoredStructuralRole(role string) bool {
	switch role {
	case "Header", "Footer", "Artifact", "Margin":
		return true
	default:
		return false
	}
}

func isHeadingRole(role string) bool {
	switch role {
	case "H1", "H2", "H3", "H4", "H5", "H6":
		return true
	default:
		return false
	}
}

// captionTableDistance computes a combined vertical + horizontal gap between a
// caption block and a table, plus whether the caption sits above the table.
func captionTableDistance(c ConvertedCaption, t ConvertedTable) (dist float64, above bool) {
	cTop, cBot := c.Y, c.Y+c.H
	tTop, tBot := t.Y, t.Y+t.H

	if cBot <= tTop {
		dist = tTop - cBot
		above = true
	} else if cTop >= tBot {
		dist = cTop - tBot
		above = false
	} else {
		// Vertical overlap.
		dist = 0
		above = cTop <= tTop
	}

	// Add horizontal gap penalty for multi-column pages when widths are present.
	if c.W > 0 && t.W > 0 {
		cLeft, cRight := c.X, c.X+c.W
		tLeft, tRight := t.X, t.X+t.W
		hGap := 0.0
		if cRight < tLeft {
			hGap = tLeft - cRight
		} else if tRight < cLeft {
			hGap = cLeft - tRight
		}
		dist += hGap * 2.0
	}
	return dist, above
}

// parseCaptionBlock checks whether raw text starts with a table or figure
// caption label (Table, Figure, Fig., Chart, Exhibit) followed by an
// identifier and a delimiter (':', '.', '-', '–', '—').
func parseCaptionBlock(raw string) (kind, label, text string, ok bool) {
	s := cleanOCRProseText(strings.TrimSpace(raw))
	if s == "" {
		return "", "", "", false
	}

	lower := strings.ToLower(s)
	var kwLen int
	var allowNoSpace bool
	switch {
	case strings.HasPrefix(lower, "table"):
		kwLen = len("table")
		kind = "table"
	case strings.HasPrefix(lower, "figure"):
		kwLen = len("figure")
		kind = "figure"
	case strings.HasPrefix(lower, "fig."):
		kwLen = len("fig.")
		kind = "figure"
		allowNoSpace = true
	case strings.HasPrefix(lower, "fig"):
		kwLen = len("fig")
		kind = "figure"
	case strings.HasPrefix(lower, "chart"):
		kwLen = len("chart")
		kind = "figure"
	case strings.HasPrefix(lower, "exhibit"):
		kwLen = len("exhibit")
		kind = "figure"
	default:
		return "", "", "", false
	}

	if len(s) <= kwLen {
		return "", "", "", false
	}
	kwOrig := s[:kwLen]
	rest := s[kwLen:]

	// Require whitespace after keyword (except "Fig." which may be followed
	// directly by digits in OCR like "Fig.2:").
	r0, sz0 := utf8.DecodeRuneInString(rest)
	if !unicode.IsSpace(r0) {
		if !(allowNoSpace && r0 >= '0' && r0 <= '9') {
			return "", "", "", false
		}
	} else {
		rest = rest[sz0:]
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
	}
	if rest == "" {
		return "", "", "", false
	}

	// Parse caption number/identifier:
	// - Numeric with optional sub-sections and letter suffix: 1, 12, 1.2, 2.3.1, 1a, 1A
	// - Letter/appendix identifier: A, B.1, S1, S2.1
	// - Uppercase Roman numeral: I, II, III, IV, V, ...
	id, afterID, idOK := parseCaptionNumber(rest)
	if !idOK {
		return "", "", "", false
	}

	afterSpaces := strings.TrimLeftFunc(afterID, func(r rune) bool {
		return r == ' ' || r == '\t'
	})
	if afterSpaces == "" {
		return "", "", "", false
	}

	delim, delimSz := utf8.DecodeRuneInString(afterSpaces)
	switch delim {
	case ':', '\u2013', '\u2014': // ':', en-dash, em-dash
		// Always valid caption delimiters.
	case '.':
		// A period delimiter must end the string or be followed by whitespace
		// (so "Table 1.2 shows..." does not split inside "1.2").
		rem := afterSpaces[delimSz:]
		if rem != "" {
			nr, _ := utf8.DecodeRuneInString(rem)
			if !unicode.IsSpace(nr) {
				return "", "", "", false
			}
		}
	case '-':
		// ASCII hyphen delimiter must be followed by whitespace, end, or a letter
		// (so range prose like "Table 1-2 shows..." is not falsely split).
		rem := afterSpaces[delimSz:]
		if rem != "" {
			nr, _ := utf8.DecodeRuneInString(rem)
			if !unicode.IsSpace(nr) && !unicode.IsLetter(nr) {
				return "", "", "", false
			}
		}
	default:
		return "", "", "", false
	}

	desc := strings.TrimSpace(afterSpaces[delimSz:])
	label = kwOrig + " " + id
	return kind, label, desc, true
}

func parseCaptionNumber(s string) (id, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}

	// Case 1: Leading ASCII digits (e.g. "1", "12", "1.2", "2.3.1", "1a").
	if s[0] >= '0' && s[0] <= '9' {
		i := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		for i+1 < len(s) && s[i] == '.' && s[i+1] >= '0' && s[i+1] <= '9' {
			i++
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
		// Optional single ASCII letter suffix (e.g. "1a", "2B") if not
		// followed by another letter.
		if i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z')) {
			if i+1 == len(s) || !isASCIILetter(s[i+1]) {
				i++
			}
		}
		return s[:i], s[i:], true
	}

	// Case 2: Uppercase letter / Roman numeral / S-supplement (e.g. "A", "A.1", "S1", "IV").
	if s[0] >= 'A' && s[0] <= 'Z' {
		i := 0
		for i < len(s) && s[i] >= 'A' && s[i] <= 'Z' {
			i++
		}
		prefix := s[:i]
		// Allow "S1", "S2.1", "A1", "A.1"
		if len(prefix) == 1 && i < len(s) && ((s[i] >= '0' && s[i] <= '9') || (s[i] == '.' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9')) {
			if s[i] == '.' {
				i++
			}
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
			for i+1 < len(s) && s[i] == '.' && s[i+1] >= '0' && s[i+1] <= '9' {
				i++
				for i < len(s) && s[i] >= '0' && s[i] <= '9' {
					i++
				}
			}
			return s[:i], s[i:], true
		}
		// Single letter "A".."Z" or valid Roman numeral "I".."CCCXCIX" (not lowercase prose).
		if i == len(s) || !isASCIILetter(s[i]) {
			if len(prefix) == 1 || isStandaloneRomanNumeral(strings.ToLower(prefix)) {
				return prefix, s[i:], true
			}
		}
	}

	return "", "", false
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// superscriptDigitToASCII converts a Unicode superscript digit rune to its
// ASCII digit byte.
func superscriptDigitToASCII(r rune) (byte, bool) {
	switch r {
	case '\u2070':
		return '0', true
	case '\u00B9':
		return '1', true
	case '\u00B2':
		return '2', true
	case '\u00B3':
		return '3', true
	case '\u2074':
		return '4', true
	case '\u2075':
		return '5', true
	case '\u2076':
		return '6', true
	case '\u2077':
		return '7', true
	case '\u2078':
		return '8', true
	case '\u2079':
		return '9', true
	default:
		return 0, false
	}
}

func isFootnoteSymbol(r rune) bool {
	switch r {
	case '*', '†', '‡', '§':
		return true
	default:
		return false
	}
}

var footnoteMonthNames = map[string]bool{
	"january": true, "february": true, "march": true, "april": true,
	"may": true, "june": true, "july": true, "august": true,
	"september": true, "october": true, "november": true, "december": true,
	"jan": true, "feb": true, "mar": true, "apr": true,
	"jun": true, "jul": true, "aug": true, "sep": true, "sept": true,
	"oct": true, "nov": true, "dec": true,
}

// parseFootnoteMarker detects a leading footnote marker in raw text and returns
// the canonical normalized marker ("1", "2", "*", "†", "‡", "§", ...) along
// with the cleaned footnote body text.
func parseFootnoteMarker(raw string) (marker, body string, ok bool) {
	s := cleanOCRProseText(strings.TrimSpace(raw))
	if s == "" {
		return "", "", false
	}

	first, sz := utf8.DecodeRuneInString(s)

	// 1. Unicode superscript digits: ¹ ² ³ ⁴ ... (with optional space).
	if _, isSup := superscriptDigitToASCII(first); isSup {
		var digits strings.Builder
		pos := 0
		for pos < len(s) && digits.Len() < 3 {
			r, rsz := utf8.DecodeRuneInString(s[pos:])
			d, okSup := superscriptDigitToASCII(r)
			if !okSup {
				break
			}
			digits.WriteByte(d)
			pos += rsz
		}
		if digits.Len() == 0 {
			return "", "", false
		}
		m := digits.String()
		if val, err := strconv.Atoi(m); err != nil || val <= 0 {
			return "", "", false
		}
		rest := strings.TrimSpace(s[pos:])
		if !hasFootnoteBodyContent(rest) {
			return "", "", false
		}
		return m, rest, true
	}

	// 2. Symbolic markers: *, **, ***, †, ††, ‡, § (with optional space).
	if isFootnoteSymbol(first) {
		pos := 0
		count := 0
		for pos < len(s) && count < 3 {
			r, rsz := utf8.DecodeRuneInString(s[pos:])
			if r != first {
				break
			}
			pos += rsz
			count++
		}
		// Reject long decorative rules like "*****".
		if pos < len(s) {
			nextR, _ := utf8.DecodeRuneInString(s[pos:])
			if nextR == first {
				return "", "", false
			}
		}
		rest := strings.TrimSpace(s[pos:])
		if !hasFootnoteBodyContent(rest) {
			return "", "", false
		}
		return s[:pos], rest, true
	}

	// 3. Bracketed numeric marker: [1], [12] (with optional space).
	if first == '[' {
		end := strings.IndexByte(s, ']')
		if end > 1 && end <= 4 {
			inner := s[1:end]
			if isPositiveFootnoteNumber(inner, 999) {
				rest := strings.TrimSpace(s[end+1:])
				if hasFootnoteBodyContent(rest) {
					return inner, rest, true
				}
			}
		}
		return "", "", false
	}

	// 4. ASCII numeric markers: "1. Text" or "1 Text".
	if first >= '1' && first <= '9' && sz == 1 {
		i := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		numStr := s[:i]
		if i >= len(s) {
			return "", "", false
		}

		// 4a. Period-delimited: "1. Text" (require whitespace after '.').
		if s[i] == '.' && i <= 3 && isPositiveFootnoteNumber(numStr, 999) {
			afterDot := s[i+1:]
			if afterDot != "" {
				nr, _ := utf8.DecodeRuneInString(afterDot)
				if unicode.IsSpace(nr) {
					rest := strings.TrimSpace(afterDot)
					if hasFootnoteBodyContent(rest) {
						return numStr, rest, true
					}
				}
			}
			return "", "", false
		}

		// 4b. Space-delimited: "1 Text" (1..99, avoid dates like "12 March 2024").
		nr, _ := utf8.DecodeRuneInString(s[i:])
		if unicode.IsSpace(nr) && i <= 2 && isPositiveFootnoteNumber(numStr, 99) {
			rest := strings.TrimSpace(s[i:])
			if !hasFootnoteBodyContent(rest) {
				return "", "", false
			}
			rStart, _ := utf8.DecodeRuneInString(rest)
			if !unicode.IsLetter(rStart) && rStart != '"' && rStart != '\'' &&
				rStart != '“' && rStart != '‘' && rStart != '(' && rStart != '[' {
				return "", "", false
			}
			fields := strings.Fields(rest)
			if len(fields) <= 3 {
				firstWord := strings.ToLower(strings.Trim(fields[0], ".,;:"))
				if footnoteMonthNames[firstWord] {
					return "", "", false
				}
			}
			return numStr, rest, true
		}
	}

	return "", "", false
}

func isPositiveFootnoteNumber(s string, maxVal int) bool {
	if s == "" || s[0] == '0' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	v, err := strconv.Atoi(s)
	return err == nil && v >= 1 && v <= maxVal
}

func hasFootnoteBodyContent(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// matchFootnoteReference returns a confidence tier for whether body text
// contains a reference to canonical footnote marker:
//   - 2: explicit reference (Unicode superscript, [N], [N, M], or symbol *, †, ‡, §)
//   - 1: OCR-flattened superscript numeric reference attached to a word or punctuation
//   - 0: no match
func matchFootnoteReference(text, marker string) int {
	if text == "" || marker == "" {
		return 0
	}
	runes := []rune(text)
	n := len(runes)

	// Symbolic marker (*, **, †, ‡, §).
	mRunes := []rune(marker)
	if isFootnoteSymbol(mRunes[0]) {
		sym := mRunes[0]
		symLen := len(mRunes)
		for i := 0; i+symLen <= n; i++ {
			if runes[i] != sym {
				continue
			}
			// Measure exact contiguous run of sym.
			j := i
			for j < n && runes[j] == sym {
				j++
			}
			runLen := j - i
			if runLen == symLen {
				// Skip leading bullet "* Item" at start of block.
				if i == 0 && j < n && unicode.IsSpace(runes[j]) {
					i = j - 1
					continue
				}
				// For '*', avoid binary multiplication "a * b" (spaces on both sides in mid-text).
				if sym == '*' && i > 0 && j < n && unicode.IsSpace(runes[i-1]) && unicode.IsSpace(runes[j]) {
					i = j - 1
					continue
				}
				return 2
			}
			i = j - 1
		}
		return 0
	}

	// Numeric marker:
	// Tier 2a: Exact Unicode superscript digit run matching marker.
	for i := 0; i < n; i++ {
		if _, ok := superscriptDigitToASCII(runes[i]); !ok {
			continue
		}
		var digits strings.Builder
		j := i
		for j < n {
			d, ok := superscriptDigitToASCII(runes[j])
			if !ok {
				break
			}
			digits.WriteByte(d)
			j++
		}
		if digits.String() == marker {
			return 2
		}
		i = j - 1
	}

	// Tier 2b: Bracketed numeric reference "[1]" or numeric citation list "[1, 2]".
	for i := 0; i < n; i++ {
		if runes[i] != '[' {
			continue
		}
		closeIdx := -1
		for j := i + 1; j < n && j-i <= 24; j++ {
			if runes[j] == ']' {
				closeIdx = j
				break
			}
		}
		if closeIdx > i+1 {
			inner := strings.TrimSpace(string(runes[i+1 : closeIdx]))
			if bracketContainsNumericMarker(inner, marker) {
				return 2
			}
		}
	}

	// Tier 1: OCR-flattened superscript numeric reference attached to
	// sentence/clause punctuation ("details.1", "growth,2") or a lowercase-ending
	// multi-letter word ("revenue1", "statement2.").
	mLen := len(mRunes)
	for i := 0; i+mLen <= n; i++ {
		matched := true
		for k := 0; k < mLen; k++ {
			if runes[i+k] != mRunes[k] {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		// Must be the entire digit run (not part of a larger number).
		if i > 0 && unicode.IsDigit(runes[i-1]) {
			continue
		}
		after := i + mLen
		if after < n && (unicode.IsDigit(runes[after]) || unicode.IsLetter(runes[after]) || runes[after] == '-') {
			continue
		}
		// Reject decimal like ".1.2".
		if after+1 < n && runes[after] == '.' && unicode.IsDigit(runes[after+1]) {
			continue
		}
		if i == 0 {
			continue
		}

		prev := runes[i-1]
		// Punctuation-attached: e.g. "word.1", "word,1", "word)1", "word.”1".
		if isRefAttachPunct(prev) {
			// Ensure preceding character before punctuation run is a letter (not a digit like "3.1").
			p := i - 1
			for p >= 0 && isRefAttachPunct(runes[p]) {
				p--
			}
			if p >= 0 && unicode.IsLetter(runes[p]) {
				return 1
			}
			continue
		}

		// Lowercase-word-attached: at least 2 letters ending in lowercase (avoids Q1, H2, ISO9001).
		if unicode.IsLower(prev) && i >= 2 && unicode.IsLetter(runes[i-2]) {
			return 1
		}
	}

	return 0
}

func bracketContainsNumericMarker(inner, marker string) bool {
	if inner == "" {
		return false
	}
	parts := strings.Split(inner, ",")
	found := false
	for _, p := range parts {
		tok := strings.TrimSpace(p)
		if !isPositiveFootnoteNumber(tok, 999) {
			return false
		}
		if tok == marker {
			found = true
		}
	}
	return found
}

func isRefAttachPunct(r rune) bool {
	switch r {
	case '.', ',', ';', ':', '!', '?', ')', '"', '\'', '”', '’', '»':
		return true
	default:
		return false
	}
}
