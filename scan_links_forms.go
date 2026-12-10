package gopdf

import (
	"fmt"
	"image"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ConvertedToCEntry represents a single entry detected on a scanned Table of
// Contents page with its resolved 0-based output target page and clickable
// bounding box (top-left origin in PDF points).
type ConvertedToCEntry struct {
	Title      string  `json:"title"`
	PageLabel  string  `json:"page_label"`
	TargetPage int     `json:"target_page"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
}

type rawToCCandidate struct {
	pageIdx   int
	title     string
	pageLabel string
	x, y      float64
	w, h      float64
	strong    bool // true for dot/dash/underscore leaders, tabs, wide spaces, or split-column layout
}

// detectToCEntries scans converted pages for Table of Contents entries (dot
// leaders, tabbed/spaced rows, or split title + right-aligned page label
// columns), resolves each entry's PageLabel against pageLabels or 1-based page
// numbers (inferring any front-matter offset by matching ToC titles to headings
// on shifted pages), and returns per-page entries keyed by 0-based page index.
//
// A page must contain at least 2 ToC entry candidates so ordinary prose lines
// ending in numbers are never falsely linked.
func detectToCEntries(pages []PageConvertReport, pageLabels []string) map[int][]ConvertedToCEntry {
	if len(pages) == 0 {
		return nil
	}

	// Build explicit page label lookup map when supplied.
	labelExact := make(map[string]int, len(pageLabels))
	labelLower := make(map[string]int, len(pageLabels))
	for i, lbl := range pageLabels {
		if i >= len(pages) {
			break
		}
		trimmed := strings.TrimSpace(lbl)
		if trimmed == "" {
			continue
		}
		if _, exists := labelExact[trimmed]; !exists {
			labelExact[trimmed] = i
		}
		low := strings.ToLower(trimmed)
		if _, exists := labelLower[low]; !exists {
			labelLower[low] = i
		}
	}

	// Pass 1: Extract raw ToC candidates per page.
	perPageCands := make(map[int][]rawToCCandidate)
	tocPageSet := make(map[int]bool)
	for pIdx, pg := range pages {
		cands := extractPageToCCandidates(pIdx, pg.Blocks, len(pages), labelLower)
		if len(cands) >= 2 {
			perPageCands[pIdx] = cands
			tocPageSet[pIdx] = true
		}
	}
	if len(perPageCands) == 0 {
		return nil
	}

	// Pass 2: Infer numeric front-matter offset when pageLabels are not supplied
	// (or for numeric entries not present in pageLabels) by matching ToC titles
	// against headings/blocks on non-ToC pages.
	offset := 0
	if len(labelExact) == 0 {
		var allCands []rawToCCandidate
		for pIdx := 0; pIdx < len(pages); pIdx++ {
			allCands = append(allCands, perPageCands[pIdx]...)
		}
		offset = inferToCFrontMatterOffset(allCands, pages, tocPageSet)
	}

	// Pass 3: Resolve each candidate's PageLabel to a 0-based TargetPage.
	out := make(map[int][]ConvertedToCEntry)
	for pIdx := 0; pIdx < len(pages); pIdx++ {
		cands := perPageCands[pIdx]
		if len(cands) < 2 {
			continue
		}
		var resolved []ConvertedToCEntry
		for _, c := range cands {
			target, ok := resolveToCTargetPage(c, pages, tocPageSet, labelExact, labelLower, offset)
			if !ok || target < 0 || target >= len(pages) {
				continue
			}
			resolved = append(resolved, ConvertedToCEntry{
				Title:      c.title,
				PageLabel:  c.pageLabel,
				TargetPage: target,
				X:          c.x,
				Y:          c.y,
				W:          c.w,
				H:          c.h,
			})
		}
		if len(resolved) >= 2 {
			out[pIdx] = resolved
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractPageToCCandidates(pageIdx int, blocks []ConvertedBlock, totalPages int, labelLower map[string]int) []rawToCCandidate {
	if len(blocks) == 0 {
		return nil
	}
	hasToCHeading := false
	for _, b := range blocks {
		if isIgnoredStructuralRole(b.Role) {
			continue
		}
		if isToCHeadingText(b.Text) {
			hasToCHeading = true
			break
		}
	}

	var cands []rawToCCandidate
	consumed := make([]bool, len(blocks))

	// First check single-block entries (single-line and newline-delimited multi-line).
	for i, b := range blocks {
		if isIgnoredStructuralRole(b.Role) || b.InTable || b.Role == "TH" || b.Role == "TD" {
			continue
		}
		rawLines := splitNonEmptyLines(b.Text)
		if len(rawLines) == 0 {
			continue
		}
		if len(rawLines) == 1 {
			if title, label, strong, ok := parseToCLine(rawLines[0], hasToCHeading, totalPages, labelLower); ok {
				cands = append(cands, rawToCCandidate{
					pageIdx:   pageIdx,
					title:     title,
					pageLabel: label,
					x:         b.X,
					y:         b.Y,
					w:         b.W,
					h:         b.H,
					strong:    strong,
				})
				consumed[i] = true
			}
			continue
		}
		// Multi-line block: check each line and interpolate vertical bounds.
		lineH := b.H / float64(len(rawLines))
		matchedInBlock := 0
		var blockCands []rawToCCandidate
		for li, ln := range rawLines {
			if title, label, strong, ok := parseToCLine(ln, hasToCHeading, totalPages, labelLower); ok {
				blockCands = append(blockCands, rawToCCandidate{
					pageIdx:   pageIdx,
					title:     title,
					pageLabel: label,
					x:         b.X,
					y:         b.Y + float64(li)*lineH,
					w:         b.W,
					h:         lineH,
					strong:    strong,
				})
				matchedInBlock++
			}
		}
		if matchedInBlock > 0 {
			cands = append(cands, blockCands...)
			consumed[i] = true
		}
	}

	// Second check split-column pairs: left title block + right-aligned pure
	// page-label block sitting on the same horizontal row.
	for i, left := range blocks {
		if consumed[i] || isIgnoredStructuralRole(left.Role) || left.InTable || left.Role == "TH" || left.Role == "TD" {
			continue
		}
		leftText := strings.TrimSpace(left.Text)
		if leftText == "" || isToCHeadingText(leftText) || isValidToCPageLabel(leftText, totalPages, labelLower) {
			continue
		}
		if strings.Contains(leftText, "\n") || len(leftText) > 140 {
			continue
		}
		lMidY := left.Y + left.H*0.5
		bestJ := -1
		bestGap := math.Inf(1)
		for j, right := range blocks {
			if j == i || consumed[j] || isIgnoredStructuralRole(right.Role) || right.InTable || right.Role == "TH" || right.Role == "TD" {
				continue
			}
			rightText := strings.TrimSpace(right.Text)
			if !isValidToCPageLabel(rightText, totalPages, labelLower) {
				continue
			}
			rMidY := right.Y + right.H*0.5
			maxH := math.Max(left.H, right.H)
			if maxH < 10 {
				maxH = 10
			}
			if math.Abs(lMidY-rMidY) > maxH*0.65 {
				continue
			}
			gap := right.X - (left.X + left.W)
			if gap < 12 {
				continue
			}
			if gap < bestGap {
				bestGap = gap
				bestJ = j
			}
		}
		if bestJ >= 0 {
			right := blocks[bestJ]
			title := cleanToCTitle(leftText)
			if isPlausibleToCTitle(title) {
				x0 := math.Min(left.X, right.X)
				y0 := math.Min(left.Y, right.Y)
				x1 := math.Max(left.X+left.W, right.X+right.W)
				y1 := math.Max(left.Y+left.H, right.Y+right.H)
				cands = append(cands, rawToCCandidate{
					pageIdx:   pageIdx,
					title:     title,
					pageLabel: strings.TrimSpace(right.Text),
					x:         x0,
					y:         y0,
					w:         x1 - x0,
					h:         y1 - y0,
					strong:    true,
				})
				consumed[i] = true
				consumed[bestJ] = true
			}
		}
	}

	if len(cands) < 2 {
		return nil
	}

	// Sort top-to-bottom for deterministic ordering.
	sort.SliceStable(cands, func(i, j int) bool {
		if math.Abs(cands[i].y-cands[j].y) > 2.0 {
			return cands[i].y < cands[j].y
		}
		return cands[i].x < cands[j].x
	})

	// If the page has no ToC heading and none of the candidates used strong ToC
	// formatting (leaders, tabs, wide spaces, split columns), reject to avoid
	// false positives on ordinary prose.
	if !hasToCHeading {
		strongCount := 0
		for _, c := range cands {
			if c.strong {
				strongCount++
			}
		}
		if strongCount < 2 {
			return nil
		}
	}

	return cands
}

func isToCHeadingText(s string) bool {
	norm := strings.ToLower(strings.TrimSpace(s))
	norm = strings.Trim(norm, ".:-—– \t")
	switch norm {
	case "contents", "table of contents", "toc", "brief contents",
		"detailed contents", "summary of contents", "inhaltsverzeichnis",
		"sommaire", "table des matières", "table des matieres",
		"índice", "indice", "sommario", "目次", "目录", "목차":
		return true
	default:
		return false
	}
}

func splitNonEmptyLines(s string) []string {
	raw := strings.Split(s, "\n")
	out := make([]string, 0, len(raw))
	for _, ln := range raw {
		if strings.TrimSpace(ln) != "" {
			out = append(out, ln)
		}
	}
	return out
}

// parseToCLine attempts to split a single ToC line into (title, pageLabel).
func parseToCLine(raw string, hasToCHeading bool, totalPages int, labelLower map[string]int) (title, pageLabel string, strong, ok bool) {
	line := strings.TrimSpace(raw)
	if line == "" || len(line) > 200 || isToCHeadingText(line) {
		return "", "", false, false
	}

	// Find the trailing token (potential page label).
	end := len(line)
	tokStart := end
	for tokStart > 0 {
		r, sz := utf8.DecodeLastRuneInString(line[:tokStart])
		if unicode.IsSpace(r) || isLeaderRune(r) {
			// Allow a single hyphen/dot INSIDE a prefixed page label like "A-1", "Ch1-2", "2-1".
			if (r == '-' || r == '.') && tokStart < end {
				prevR, _ := utf8.DecodeLastRuneInString(line[:tokStart-sz])
				if unicode.IsLetter(prevR) || unicode.IsDigit(prevR) {
					tokStart -= sz
					continue
				}
			}
			break
		}
		tokStart -= sz
	}
	if tokStart == 0 || tokStart == end {
		return "", "", false, false
	}
	candLabel := strings.TrimSpace(line[tokStart:end])
	if !isValidToCPageLabel(candLabel, totalPages, labelLower) {
		return "", "", false, false
	}

	prefix := line[:tokStart]

	// Examine the separator region immediately preceding candLabel.
	sepStart := len(prefix)
	leaderChars := 0
	spaceCount := 0
	hasTab := false
	hasEllipsis := false
	for sepStart > 0 {
		r, sz := utf8.DecodeLastRuneInString(prefix[:sepStart])
		if r == '\t' {
			hasTab = true
			sepStart -= sz
		} else if unicode.IsSpace(r) {
			spaceCount++
			sepStart -= sz
		} else if isLeaderRune(r) {
			if r == '…' {
				hasEllipsis = true
			}
			leaderChars++
			sepStart -= sz
		} else {
			break
		}
	}

	// Strong ToC separator: 2+ leader characters (". . .", ".....", "----", "____", "····"),
	// ellipsis "…", tab "\t", or 2+ spaces.
	if leaderChars >= 2 || hasEllipsis || hasTab || spaceCount >= 2 {
		strong = true
	} else if !hasToCHeading {
		// Single space with no leader and no ToC heading on the page: do not guess.
		return "", "", false, false
	}

	rawTitle := strings.TrimSpace(prefix[:sepStart])
	title = cleanToCTitle(rawTitle)
	if !isPlausibleToCTitle(title) {
		return "", "", false, false
	}

	// For single-space fallback (even under a ToC heading), reject headings like
	// "Chapter 2" or sentences ending in prepositions/verbs right before the number.
	if !strong {
		if endsWithNonToCTrailingWord(title) {
			return "", "", false, false
		}
	}

	return title, candLabel, strong, true
}

func isLeaderRune(r rune) bool {
	switch r {
	case '.', '·', '•', '…', '⋯', '_', '-', '–', '—':
		return true
	default:
		return false
	}
}

func cleanToCTitle(s string) string {
	s = strings.TrimSpace(s)
	// Strip trailing leader runs (e.g. "Chapter 2 . . .") while preserving a
	// single trailing period only if part of an abbreviation? Better to strip
	// trailing dots/leaders and whitespace cleanly.
	for len(s) > 0 {
		r, sz := utf8.DecodeLastRuneInString(s)
		if unicode.IsSpace(r) || r == '.' || r == '·' || r == '•' || r == '…' || r == '⋯' || r == '_' || r == '-' || r == '–' || r == '—' {
			s = s[:len(s)-sz]
		} else {
			break
		}
	}
	return strings.TrimSpace(s)
}

func isPlausibleToCTitle(title string) bool {
	if title == "" {
		return false
	}
	// Reject prose sentences ending in terminal punctuation.
	last, _ := utf8.DecodeLastRuneInString(title)
	if last == '?' || last == '!' || last == ';' || last == ',' {
		return false
	}
	hasAlpha := false
	for _, r := range title {
		if unicode.IsLetter(r) {
			hasAlpha = true
			break
		}
	}
	return hasAlpha
}

func endsWithNonToCTrailingWord(title string) bool {
	fields := strings.Fields(title)
	if len(fields) == 0 {
		return true
	}
	last := strings.ToLower(strings.Trim(fields[len(fields)-1], ".:,;()-"))
	switch last {
	case "chapter", "section", "part", "table", "figure", "fig", "appendix",
		"exhibit", "chart", "page", "p", "pp", "vol", "volume", "no", "number",
		"item", "step", "article", "clause", "rule", "eq", "equation", "theorem",
		"lemma", "year", "day", "month", "in", "on", "at", "of", "to", "for",
		"by", "with", "from", "is", "are", "was", "were", "be", "the", "a", "an",
		"and", "or", "than", "about", "over", "under", "total", "run":
		return true
	default:
		return false
	}
}

// isValidToCPageLabel reports whether tok is a plausible ToC page label:
// an entry in explicit pageLabels, a positive decimal page number, a front-matter
// Roman numeral, or a prefixed label such as "A-1" or "S-12".
func isValidToCPageLabel(tok string, totalPages int, labelLower map[string]int) bool {
	tok = strings.TrimSpace(tok)
	if tok == "" || len(tok) > 16 {
		return false
	}
	if len(labelLower) > 0 {
		if _, ok := labelLower[strings.ToLower(tok)]; ok {
			return true
		}
	}
	// Pure positive decimal integer.
	if n, ok := parsePositiveDecimal(tok); ok {
		maxAllowed := totalPages + 100
		if totalPages*2 > maxAllowed {
			maxAllowed = totalPages * 2
		}
		if maxAllowed < 1000 {
			// Guard against 4-digit calendar years (1900..2099) on short documents.
			if n >= 1900 && n <= 2099 && totalPages < 1900 {
				return false
			}
		}
		return n >= 1 && n <= 9999
	}
	// Canonical Roman numeral (limited to <= 100 unless listed in pageLabels, so
	// English words like "mix", "dim", "mid", "civil" are never misread as numerals).
	if v, ok := parseCanonicalRoman(tok); ok && v >= 1 && v <= 100 {
		return true
	}
	// Prefixed label: e.g. "A-1", "App-2", "I-3", "S-12", "2-1".
	if sep := strings.IndexAny(tok, "-."); sep > 0 && sep < len(tok)-1 {
		pfx := tok[:sep]
		sfx := tok[sep+1:]
		if len(pfx) <= 6 && isAlphaNumPrefix(pfx) {
			if n, ok := parsePositiveDecimal(sfx); ok && n >= 1 && n <= 9999 {
				return true
			}
		}
	}
	return false
}

func isAlphaNumPrefix(s string) bool {
	hasLetter := false
	for _, r := range s {
		if unicode.IsLetter(r) {
			hasLetter = true
		} else if !unicode.IsDigit(r) {
			return false
		}
	}
	// Allow either letter-bearing prefixes ("A-1", "Ch1-2") or short numeric section prefixes ("2-1").
	return hasLetter || (len(s) <= 3 && len(s) > 0)
}

func parsePositiveDecimal(s string) (int, bool) {
	if s == "" || len(s) > 5 {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func parseCanonicalRoman(s string) (int, bool) {
	if s == "" || len(s) > 15 {
		return 0, false
	}
	// Must be all-uppercase or all-lowercase Roman characters (never mixed case like "Ii").
	allUpper, allLower := true, true
	for _, r := range s {
		if unicode.IsUpper(r) {
			allLower = false
		} else if unicode.IsLower(r) {
			allUpper = false
		} else {
			return 0, false
		}
	}
	if !allUpper && !allLower {
		return 0, false
	}
	up := strings.ToUpper(s)
	val := 0
	for i := 0; i < len(up); i++ {
		cur := romanCharVal(up[i])
		if cur == 0 {
			return 0, false
		}
		if i+1 < len(up) {
			next := romanCharVal(up[i+1])
			if next == 0 {
				return 0, false
			}
			if cur < next {
				val -= cur
				continue
			}
		}
		val += cur
	}
	if val <= 0 || val > 3999 {
		return 0, false
	}
	// Verify strict canonical spelling using package helper roman(val).
	if roman(val) != up {
		return 0, false
	}
	return val, true
}

func romanCharVal(c byte) int {
	switch c {
	case 'I':
		return 1
	case 'V':
		return 5
	case 'X':
		return 10
	case 'L':
		return 50
	case 'C':
		return 100
	case 'D':
		return 500
	case 'M':
		return 1000
	default:
		return 0
	}
}

// inferToCFrontMatterOffset compares numeric ToC entry titles against headings
// and prominent blocks on non-ToC pages to infer any constant shift between
// printed 1-based page numbers and 0-based physical output page indices.
func inferToCFrontMatterOffset(cands []rawToCCandidate, pages []PageConvertReport, tocPages map[int]bool) int {
	type vote struct {
		score float64
		hits  int
	}
	votes := make(map[int]*vote)
	numericCands := make([]int, 0, len(cands))

	for _, c := range cands {
		n, ok := parsePositiveDecimal(c.pageLabel)
		if !ok {
			continue
		}
		numericCands = append(numericCands, n)

		bestPage := -1
		bestScore := 0.0
		for pIdx, pg := range pages {
			if tocPages[pIdx] {
				continue
			}
			sc := matchTitleOnPage(c.title, pg.Blocks)
			if sc > bestScore {
				bestScore = sc
				bestPage = pIdx
			}
		}
		if bestPage >= 0 && bestScore >= 0.75 {
			delta := bestPage - (n - 1)
			v := votes[delta]
			if v == nil {
				v = &vote{}
				votes[delta] = v
			}
			v.score += bestScore
			v.hits++
		}
	}

	if len(votes) == 0 || len(numericCands) == 0 {
		return 0
	}

	bestDelta := 0
	bestScore := -1.0
	for delta, v := range votes {
		// Ensure applying delta keeps at least half of numeric ToC entries in bounds.
		inBounds := 0
		for _, n := range numericCands {
			t := (n - 1) + delta
			if t >= 0 && t < len(pages) {
				inBounds++
			}
		}
		if inBounds*2 < len(numericCands) {
			continue
		}
		if v.score > bestScore || (math.Abs(v.score-bestScore) < 1e-6 && absInt(delta) < absInt(bestDelta)) {
			bestScore = v.score
			bestDelta = delta
		}
	}
	return bestDelta
}

func resolveToCTargetPage(c rawToCCandidate, pages []PageConvertReport, tocPages map[int]bool,
	labelExact, labelLower map[string]int, offset int) (int, bool) {

	lbl := strings.TrimSpace(c.pageLabel)
	// 1. Explicit pageLabels match (exact, then case-insensitive).
	if idx, ok := labelExact[lbl]; ok {
		return idx, true
	}
	if idx, ok := labelLower[strings.ToLower(lbl)]; ok {
		return idx, true
	}

	// 2. Numeric page label with inferred front-matter offset.
	if n, ok := parsePositiveDecimal(lbl); ok {
		target := (n - 1) + offset
		if target >= 0 && target < len(pages) {
			return target, true
		}
		// Fallback to unshifted 1-based page number if shifted fell out of bounds.
		if offset != 0 && n-1 >= 0 && n-1 < len(pages) {
			return n - 1, true
		}
		return -1, false
	}

	// 3. Roman numeral or prefixed label without explicit pageLabels: try title
	// matching on non-ToC pages first, then 1-based Roman page index.
	bestPage := -1
	bestScore := 0.0
	for pIdx, pg := range pages {
		if tocPages[pIdx] {
			continue
		}
		if sc := matchTitleOnPage(c.title, pg.Blocks); sc > bestScore {
			bestScore = sc
			bestPage = pIdx
		}
	}
	if bestPage >= 0 && bestScore >= 0.85 {
		return bestPage, true
	}
	if rVal, ok := parseCanonicalRoman(lbl); ok {
		if rVal-1 >= 0 && rVal-1 < len(pages) {
			return rVal - 1, true
		}
	}
	return -1, false
}

func normalizeHeadingForMatch(s string) string {
	var b strings.Builder
	prevSpace := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevSpace = false
		} else if !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// stripLeadingSectionPrefix strips leading markers like "1 ", "1 2 ", "chapter 2 "
// so a ToC title like "2. Methods" matches a heading "Methods" or "Chapter 2: Methods".
func stripLeadingSectionPrefix(norm string) string {
	fields := strings.Fields(norm)
	if len(fields) < 2 {
		return norm
	}
	i := 0
	if fields[0] == "chapter" || fields[0] == "section" || fields[0] == "part" || fields[0] == "appendix" {
		i = 1
	}
	for i < len(fields) && isShortSectionToken(fields[i]) {
		i++
	}
	if i == 0 || i >= len(fields) {
		return norm
	}
	return strings.Join(fields[i:], " ")
}

func isShortSectionToken(tok string) bool {
	if len(tok) == 0 || len(tok) > 4 {
		return false
	}
	allDigits := true
	for _, r := range tok {
		if !unicode.IsDigit(r) {
			allDigits = false
			break
		}
	}
	if allDigits {
		return true
	}
	if len(tok) == 1 && tok[0] >= 'a' && tok[0] <= 'z' {
		return true
	}
	_, isRoman := parseCanonicalRoman(tok)
	return isRoman
}

func matchTitleOnPage(tocTitle string, blocks []ConvertedBlock) float64 {
	normTitle := normalizeHeadingForMatch(tocTitle)
	if normTitle == "" {
		return 0
	}
	strippedTitle := stripLeadingSectionPrefix(normTitle)
	titleTokens := strings.Fields(strippedTitle)
	if len(titleTokens) == 0 {
		titleTokens = strings.Fields(normTitle)
	}

	best := 0.0
	for _, b := range blocks {
		if isIgnoredStructuralRole(b.Role) || b.InTable || b.Role == "TH" || b.Role == "TD" {
			continue
		}
		normBlock := normalizeHeadingForMatch(b.Text)
		if normBlock == "" {
			continue
		}
		// Skip long body paragraphs that happen to mention a heading word.
		if !isHeadingRole(b.Role) && len(normBlock) > len(normTitle)*3+40 {
			continue
		}

		roleBoost := 1.0
		if isHeadingRole(b.Role) {
			roleBoost = 1.5
		}

		score := 0.0
		strippedBlock := stripLeadingSectionPrefix(normBlock)
		switch {
		case normBlock == normTitle:
			score = 2.0 * roleBoost
		case strippedBlock == strippedTitle && len(strippedTitle) >= 3:
			score = 1.6 * roleBoost
		case strings.HasPrefix(normBlock, normTitle+" ") || strings.HasPrefix(normTitle, normBlock+" "):
			if len(normBlock) >= 4 && len(normTitle) >= 4 {
				score = 1.2 * roleBoost
			}
		default:
			if len(titleTokens) >= 2 {
				blockTokens := strings.Fields(strippedBlock)
				if len(blockTokens) > 0 && len(blockTokens) <= len(titleTokens)*2+3 {
					bSet := make(map[string]bool, len(blockTokens))
					for _, t := range blockTokens {
						bSet[t] = true
					}
					hits := 0
					for _, t := range titleTokens {
						if bSet[t] {
							hits++
						}
					}
					cov := float64(hits) / float64(len(titleTokens))
					if cov >= 0.8 {
						score = cov * roleBoost
					}
				}
			}
		}
		if score > best {
			best = score
		}
	}
	return best
}

// ============================================================================
// Clickable Footnote Internal Links
// ============================================================================

// emitFootnoteInternalLinks adds an internal same-page link annotation on p for
// each linked footnote (RefBlockIndex >= 0 && RefBlockIndex < len(blocks)),
// jumping from the referencing body block to (p, fn.Y). Returns the number of
// links added.
func emitFootnoteInternalLinks(p *Page, blocks []ConvertedBlock, footnotes []ConvertedFootnote) int {
	if p == nil || len(blocks) == 0 || len(footnotes) == 0 {
		return 0
	}

	// Group footnotes by referencing block so multiple footnotes citing the same
	// paragraph get non-overlapping clickable sub-regions inside the block.
	refCounts := make(map[int]int)
	for _, fn := range footnotes {
		if fn.RefBlockIndex >= 0 && fn.RefBlockIndex < len(blocks) {
			b := blocks[fn.RefBlockIndex]
			if b.W > 0 && b.H > 0 {
				refCounts[fn.RefBlockIndex]++
			}
		}
	}
	refSeen := make(map[int]int)

	added := 0
	for _, fn := range footnotes {
		if fn.RefBlockIndex < 0 || fn.RefBlockIndex >= len(blocks) {
			continue
		}
		ref := blocks[fn.RefBlockIndex]
		if ref.W <= 0 || ref.H <= 0 {
			continue
		}

		total := refCounts[fn.RefBlockIndex]
		slot := refSeen[fn.RefBlockIndex]
		refSeen[fn.RefBlockIndex] = slot + 1

		lx, ly, lw, lh := ref.X, ref.Y, ref.W, ref.H
		if total > 1 {
			subW := ref.W / float64(total)
			lx = ref.X + float64(slot)*subW
			lw = subW
		}

		targetY := fn.Y
		if targetY < 0 {
			targetY = 0
		}
		if p.h > 0 && targetY > p.h {
			targetY = p.h
		}

		p.LinkPage(lx, ly, lw, lh, p, targetY)
		if m := strings.TrimSpace(fn.Marker); m != "" {
			p.links[len(p.links)-1].contents = "Go to footnote " + m
		} else {
			p.links[len(p.links)-1].contents = "Go to footnote"
		}
		added++
	}
	return added
}

// ============================================================================
// Per-Block BCP-47 Language Inference
// ============================================================================

// inferBlockBCP47Lang inspects text's dominant Unicode script and returns the
// corresponding BCP-47 language tag ("ar", "he", "ru", "el", "hi", "ko", "ja",
// "zh", "th") when it differs from docLang. Returns "" when the text matches
// docLang's script, is Latin-dominant, or contains only digits/punctuation.
func inferBlockBCP47Lang(text, docLang string) string {
	var (
		nArabic     int
		nHebrew     int
		nCyrillic   int
		nGreek      int
		nDevanagari int
		nHangul     int
		nKana       int
		nHan        int
		nThai       int
		nLatin      int
	)

	for _, r := range text {
		switch {
		case unicode.Is(unicode.Arabic, r) || (r >= 0xFB50 && r <= 0xFDFF) || (r >= 0xFE70 && r <= 0xFEFF):
			nArabic++
		case unicode.Is(unicode.Hebrew, r) || (r >= 0xFB1D && r <= 0xFB4F):
			nHebrew++
		case unicode.Is(unicode.Cyrillic, r):
			nCyrillic++
		case unicode.Is(unicode.Greek, r):
			nGreek++
		case unicode.Is(unicode.Devanagari, r):
			nDevanagari++
		case unicode.Is(unicode.Hangul, r):
			nHangul++
		case unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
			nKana++
		case unicode.Is(unicode.Han, r):
			nHan++
		case unicode.Is(unicode.Thai, r):
			nThai++
		case unicode.Is(unicode.Latin, r):
			nLatin++
		}
	}

	total := nArabic + nHebrew + nCyrillic + nGreek + nDevanagari + nHangul + nKana + nHan + nThai + nLatin
	if total == 0 {
		return ""
	}

	// Japanese text routinely mixes Kanji (Han) with Hiragana/Katakana; when any
	// Kana is present, combine Kana + Han under "ja" rather than letting Han
	// misclassify Japanese as "zh".
	nJA := 0
	nZH := nHan
	if nKana > 0 {
		nJA = nKana + nHan
		nZH = 0
	}

	type scriptCount struct {
		lang  string
		count int
	}
	candidates := []scriptCount{
		{"ar", nArabic},
		{"he", nHebrew},
		{"ru", nCyrillic},
		{"el", nGreek},
		{"hi", nDevanagari},
		{"ko", nHangul},
		{"ja", nJA},
		{"zh", nZH},
		{"th", nThai},
		{"", nLatin},
	}

	bestLang := ""
	bestCount := 0
	for _, sc := range candidates {
		if sc.count > bestCount {
			bestCount = sc.count
			bestLang = sc.lang
		}
	}

	// Require clear dominance (>= 50% of script letters) and a non-Latin script.
	if bestLang == "" || bestCount*2 < total {
		return ""
	}

	if langMatchesDocLang(bestLang, docLang) {
		return ""
	}
	return bestLang
}

func normalizePrimaryLang(docLang string) string {
	s := strings.ToLower(strings.TrimSpace(docLang))
	if s == "" {
		return ""
	}
	// Strip region/script subtags (e.g. "en-US", "zh-Hans", "ar_SA").
	if idx := strings.IndexAny(s, "-_"); idx > 0 {
		s = s[:idx]
	}
	// Map common 3-letter ISO-639-2/Tesseract codes and legacy subtags.
	switch s {
	case "eng":
		return "en"
	case "ara":
		return "ar"
	case "heb", "iw":
		return "he"
	case "rus":
		return "ru"
	case "ukr":
		return "uk"
	case "bul":
		return "bg"
	case "srp":
		return "sr"
	case "ell", "gre":
		return "el"
	case "hin":
		return "hi"
	case "kor":
		return "ko"
	case "jpn":
		return "ja"
	case "zho", "chi":
		return "zh"
	case "tha":
		return "th"
	default:
		return s
	}
}

func langMatchesDocLang(inferred, docLang string) bool {
	base := normalizePrimaryLang(docLang)
	if base == "" {
		return false
	}
	if base == inferred {
		return true
	}
	// Avoid overriding a document language that already uses the exact same script.
	switch inferred {
	case "ar":
		switch base {
		case "fa", "ur", "ps", "ku", "sd", "ug":
			return true
		}
	case "he":
		if base == "yi" {
			return true
		}
	case "ru":
		switch base {
		case "uk", "bg", "sr", "be", "mk", "kk", "ky", "mn", "tg":
			return true
		}
	case "hi":
		switch base {
		case "mr", "ne", "sa":
			return true
		}
	case "zh":
		// Pure Kanji (Han-only) headings in a Japanese document are Japanese, not Chinese.
		if base == "ja" {
			return true
		}
	}
	return false
}

// ============================================================================
// Enhanced Form Controls: PDF/UA Tooltips, Radio Button Groups, Signature Fields
// ============================================================================

// formatFormFieldTooltip converts an internal AcroForm field name (such as
// "applicant_email_1", "authorized_representative", or "entity_type:individual")
// and kind ("text", "checkbox", "radio", "signature") into a clean,
// human-readable PDF/UA /TU tooltip string.
func formatFormFieldTooltip(name, kind string) string {
	kindNorm := strings.ToLower(strings.TrimSpace(kind))
	raw := strings.TrimSpace(name)

	// Radio fields follow the "<group>:<option>" naming convention.
	if colon := strings.IndexByte(raw, ':'); colon >= 0 {
		grp := humanizeFieldIdentifier(raw[:colon])
		opt := humanizeFieldIdentifier(raw[colon+1:])
		if grp != "" && opt != "" {
			return grp + ": " + opt
		}
		if opt != "" {
			return opt
		}
		if grp != "" {
			return grp
		}
	}

	clean := humanizeFieldIdentifier(raw)

	if kindNorm == "signature" {
		if clean == "" {
			return "Signature"
		}
		low := strings.ToLower(clean)
		if low == "signature" || low == "sig" || low == "sign" || low == "sign here" {
			return "Signature"
		}
		if strings.Contains(low, "signature") {
			return clean
		}
		return "Signature: " + clean
	}

	if clean != "" {
		return clean
	}
	switch kindNorm {
	case "checkbox":
		return "Checkbox"
	case "radio":
		return "Radio Option"
	default:
		return "Text Field"
	}
}

func humanizeFieldIdentifier(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Insert spaces before camelCase transitions and replace separators.
	var expanded strings.Builder
	var prev rune
	for i, r := range s {
		switch {
		case r == '_' || r == '-' || r == '/' || r == '.':
			expanded.WriteByte(' ')
		case i > 0 && unicode.IsUpper(r) && unicode.IsLower(prev):
			expanded.WriteByte(' ')
			expanded.WriteRune(r)
		default:
			expanded.WriteRune(r)
		}
		prev = r
	}

	tokens := strings.Fields(expanded.String())
	if len(tokens) == 0 {
		return ""
	}

	// Strip trailing deduplication number (e.g. "applicant_email_1" -> "applicant email")
	// unless the remaining prefix is a bare generic placeholder like "field" or "checkbox".
	if len(tokens) >= 2 && isAllDigits(tokens[len(tokens)-1]) {
		prefix := strings.ToLower(strings.Join(tokens[:len(tokens)-1], " "))
		switch prefix {
		case "field", "checkbox", "radio", "option", "input", "box":
			// Keep index for generic names ("Field 1").
		default:
			tokens = tokens[:len(tokens)-1]
		}
	}

	acronyms := map[string]string{
		"id": "ID", "ssn": "SSN", "ein": "EIN", "tin": "TIN",
		"dob": "DOB", "zip": "ZIP", "url": "URL", "ip": "IP",
		"iban": "IBAN", "swift": "SWIFT", "bic": "BIC",
		"pdf": "PDF", "usa": "USA", "us": "US", "uk": "UK", "eu": "EU",
		"po": "PO", "fax": "FAX", "vat": "VAT", "gst": "GST",
	}

	for i, tok := range tokens {
		low := strings.ToLower(tok)
		if acr, ok := acronyms[low]; ok {
			tokens[i] = acr
			continue
		}
		r, sz := utf8.DecodeRuneInString(low)
		tokens[i] = string(unicode.ToUpper(r)) + low[sz:]
	}
	return strings.Join(tokens, " ")
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// detectExtraFormFields detects additional interactive form controls beyond
// standard text boxes and square checkboxes:
//   - Radio button groups (2+ aligned circular rings/dots of 7..20pt diameter or
//     Unicode radio glyphs ○/● adjacent to short option labels), emitted with
//     kind: "radio" and name: "<group>:<option>".
//   - Signature lines and signature boxes adjacent to signature labels
//     ("Signature", "Sign Here", "Signed By", "Authorized Signature"), emitted
//     with kind: "signature".
//
// Existing fields in existing are respected to avoid spatial overlaps and name
// collisions.
func detectExtraFormFields(img *image.NRGBA, sl *structuralLines, blocks []ConvertedBlock, existing []detectedFormField, pageW, pageH float64) []detectedFormField {
	scaleX, scaleY := 1.0, 1.0
	if img != nil && img.Bounds().Dx() > 0 && img.Bounds().Dy() > 0 && pageW > 0 && pageH > 0 {
		scaleX = pageW / float64(img.Bounds().Dx())
		scaleY = pageH / float64(img.Bounds().Dy())
	} else if sl != nil && sl.w > 0 && sl.h > 0 && pageW > 0 && pageH > 0 {
		scaleX = pageW / float64(sl.w)
		scaleY = pageH / float64(sl.h)
	}

	usedNames := make(map[string]int, len(existing)+8)
	for _, f := range existing {
		if f.name != "" {
			usedNames[f.name]++
			if f.kind == "radio" {
				if idx := strings.IndexByte(f.name, ':'); idx > 0 {
					usedNames[f.name[:idx]]++
				}
			}
		}
	}
	uniqueName := func(base, fallback string) string {
		s := sanitizeFieldName(base)
		if s == "" {
			s = fallback
		}
		cand := s
		for suffix := 2; usedNames[cand] > 0; suffix++ {
			cand = fmt.Sprintf("%s_%d", s, suffix)
		}
		usedNames[cand]++
		return cand
	}

	var out []detectedFormField
	overlapsAny := func(x, y, w, h float64) bool {
		for _, f := range existing {
			if rectsSubstantiallyOverlap(x, y, w, h, f.x, f.y, f.w, f.h) {
				return true
			}
		}
		for _, f := range out {
			if rectsSubstantiallyOverlap(x, y, w, h, f.x, f.y, f.w, f.h) {
				return true
			}
		}
		return false
	}

	// 1. Radio button groups (Unicode glyphs + image circle contours).
	radios := detectRadioButtonGroups(img, blocks, scaleX, scaleY, pageW, pageH, overlapsAny, usedNames)
	out = append(out, radios...)

	// 2. Signature lines & signature boxes.
	sigs := detectSignatureFields(sl, blocks, scaleX, scaleY, pageW, pageH, overlapsAny, uniqueName)
	out = append(out, sigs...)

	return out
}

func rectsSubstantiallyOverlap(x1, y1, w1, h1, x2, y2, w2, h2 float64) bool {
	ix0 := math.Max(x1, x2)
	iy0 := math.Max(y1, y2)
	ix1 := math.Min(x1+w1, x2+w2)
	iy1 := math.Min(y1+h1, y2+h2)
	if ix1 <= ix0 || iy1 <= iy0 {
		return false
	}
	inter := (ix1 - ix0) * (iy1 - iy0)
	a1 := w1 * h1
	a2 := w2 * h2
	minA := math.Min(a1, a2)
	if minA <= 0 {
		return false
	}
	return inter >= minA*0.25
}

type radioCandidate struct {
	x, y, w, h float64
	selected   bool
	label      string
	blockIdx   int
}

func detectRadioButtonGroups(img *image.NRGBA, blocks []ConvertedBlock, scaleX, scaleY, pageW, pageH float64,
	overlaps func(x, y, w, h float64) bool, usedNames map[string]int) []detectedFormField {

	var cands []radioCandidate

	// Source A: Unicode radio glyphs (○, ●, ◉, ◎, ◯, etc.) inside blocks.
	cands = append(cands, detectGlyphRadioCandidates(blocks, overlaps)...)

	// Source B: Circular ring/dot contours in the page image adjacent to short option labels.
	if img != nil && scaleX > 0 && scaleY > 0 {
		imgCands := detectImageRadioCandidates(img, blocks, scaleX, scaleY, pageW, pageH, overlaps)
		for _, ic := range imgCands {
			dup := false
			for _, existing := range cands {
				if rectsSubstantiallyOverlap(ic.x, ic.y, ic.w, ic.h, existing.x, existing.y, existing.w, existing.h) {
					dup = true
					break
				}
			}
			if !dup {
				cands = append(cands, ic)
			}
		}
	}

	if len(cands) < 2 {
		return nil
	}

	// Sort top-to-bottom, then left-to-right.
	sort.SliceStable(cands, func(i, j int) bool {
		if math.Abs(cands[i].y-cands[j].y) > 8 {
			return cands[i].y < cands[j].y
		}
		return cands[i].x < cands[j].x
	})

	// Cluster aligned radio candidates into groups (either horizontally aligned
	// on one row, or vertically aligned in one column) using union-find.
	n := len(cands)
	parent := make([]int, n)
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
	}

	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			a, b := cands[i], cands[j]
			if math.Abs(a.w-b.w) > 6 || math.Abs(a.h-b.h) > 6 {
				continue
			}
			aMidY := a.y + a.h*0.5
			bMidY := b.y + b.h*0.5
			// Same horizontal row within reasonable spacing.
			if math.Abs(aMidY-bMidY) <= 12 && math.Abs(b.x-a.x) <= 260 {
				union(i, j)
				continue
			}
			// Same vertical column within reasonable row spacing.
			if math.Abs(a.x-b.x) <= 10 && math.Abs(b.y-a.y) <= 36 {
				union(i, j)
			}
		}
	}

	groups := make(map[int][]radioCandidate)
	var groupOrder []int
	for i := 0; i < n; i++ {
		root := find(i)
		if _, ok := groups[root]; !ok {
			groupOrder = append(groupOrder, root)
		}
		groups[root] = append(groups[root], cands[i])
	}

	var fields []detectedFormField
	groupSeq := 0
	for _, root := range groupOrder {
		grp := groups[root]
		if len(grp) < 2 {
			continue
		}
		// Sort members within group left-to-right / top-to-bottom.
		sort.SliceStable(grp, func(i, j int) bool {
			if math.Abs(grp[i].y-grp[j].y) > 8 {
				return grp[i].y < grp[j].y
			}
			return grp[i].x < grp[j].x
		})

		groupSeq++
		grpName := inferRadioGroupName(grp, blocks, groupSeq)
		baseGrp := grpName
		for suffix := 2; usedNames[grpName] > 0; suffix++ {
			grpName = fmt.Sprintf("%s_%d", baseGrp, suffix)
		}
		usedNames[grpName]++

		seenOpt := make(map[string]int, len(grp))
		hasSelected := false
		for idx, item := range grp {
			opt := sanitizeFieldName(item.label)
			if opt == "" {
				opt = fmt.Sprintf("option_%d", idx+1)
			}
			// "Off" is reserved by PDF radio buttons (AddRadioButton rejects it).
			if strings.EqualFold(opt, "off") {
				opt = "option_off"
			}
			baseOpt := opt
			for suffix := 2; seenOpt[opt] > 0; suffix++ {
				opt = fmt.Sprintf("%s_%d", baseOpt, suffix)
			}
			seenOpt[opt]++
			fullName := grpName + ":" + opt
			usedNames[fullName]++
			sel := item.selected
			if sel {
				if hasSelected {
					sel = false
				} else {
					hasSelected = true
				}
			}
			sz := math.Max(item.w, item.h)
			if sz < 7 {
				sz = 10
			}
			if sz > 20 {
				sz = 20
			}
			fields = append(fields, detectedFormField{
				name:     fullName,
				kind:     "radio",
				x:        item.x,
				y:        item.y,
				w:        sz,
				h:        sz,
				selected: sel,
			})
		}
	}
	return fields
}

func isRadioGlyph(r rune) (ok bool, selected bool) {
	switch r {
	case '○', '◯', '◌', '⚪':
		return true, false
	case '●', '◉', '◎', '⚫', '🔘':
		return true, true
	default:
		return false, false
	}
}

func detectGlyphRadioCandidates(blocks []ConvertedBlock, overlaps func(x, y, w, h float64) bool) []radioCandidate {
	var out []radioCandidate
	for bi, b := range blocks {
		if isIgnoredStructuralRole(b.Role) || b.W <= 0 || b.H <= 0 {
			continue
		}
		lines := splitNonEmptyLines(b.Text)
		if len(lines) == 0 {
			continue
		}
		lineH := b.H / float64(len(lines))
		for li, ln := range lines {
			runes := []rune(ln)
			var positions []struct {
				idx      int
				selected bool
			}
			for ri, r := range runes {
				if ok, sel := isRadioGlyph(r); ok {
					positions = append(positions, struct {
						idx      int
						selected bool
					}{idx: ri, selected: sel})
				}
			}
			if len(positions) == 0 {
				continue
			}

			totalRunes := float64(len(runes))
			if totalRunes < 1 {
				totalRunes = 1
			}
			sz := b.FontSize
			if sz <= 0 {
				sz = lineH * 0.78
			}
			if sz < 8 {
				sz = 10
			}
			if sz > 18 {
				sz = 18
			}

			for pi, pos := range positions {
				nextStart := len(runes)
				if pi+1 < len(positions) {
					nextStart = positions[pi+1].idx
				}
				optText := strings.TrimSpace(string(runes[pos.idx+1 : nextStart]))
				// If the block only holds the glyph itself, look for an adjacent label block to the right.
				if optText == "" {
					optText = findAdjacentOptionLabel(blocks, bi, b.X+b.W, b.Y+float64(li)*lineH, lineH)
				}
				if !isShortOptionLabel(optText) {
					continue
				}
				rx := b.X + (float64(pos.idx)/totalRunes)*b.W
				ry := b.Y + float64(li)*lineH + math.Max(0, (lineH-sz)*0.5)
				if overlaps(rx, ry, sz, sz) {
					continue
				}
				out = append(out, radioCandidate{
					x:        rx,
					y:        ry,
					w:        sz,
					h:        sz,
					selected: pos.selected,
					label:    optText,
					blockIdx: bi,
				})
			}
		}
	}
	return out
}

func findAdjacentOptionLabel(blocks []ConvertedBlock, selfIdx int, rightEdgeX, rowY, rowH float64) string {
	midY := rowY + rowH*0.5
	best := ""
	bestDist := 42.0
	for i, b := range blocks {
		if i == selfIdx || isIgnoredStructuralRole(b.Role) {
			continue
		}
		bMidY := b.Y + b.H*0.5
		if math.Abs(bMidY-midY) > math.Max(10, rowH*0.8) {
			continue
		}
		d := b.X - rightEdgeX
		if d >= -4 && d < bestDist {
			txt := strings.TrimSpace(b.Text)
			if isShortOptionLabel(txt) {
				bestDist = d
				best = txt
			}
		}
	}
	return best
}

func isShortOptionLabel(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 48 {
		return false
	}
	if len(strings.Fields(s)) > 6 {
		return false
	}
	hasAlphaNum := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasAlphaNum = true
			break
		}
	}
	return hasAlphaNum
}

// detectImageRadioCandidates locates circular rings or filled circular dots
// (7..20pt diameter) directly in img immediately adjacent to short option label
// blocks, rejecting square checkboxes and text glyphs.
func detectImageRadioCandidates(img *image.NRGBA, blocks []ConvertedBlock, scaleX, scaleY, pageW, pageH float64,
	overlaps func(x, y, w, h float64) bool) []radioCandidate {

	bnds := img.Bounds()
	imgW, imgH := bnds.Dx(), bnds.Dy()
	if imgW < 24 || imgH < 24 {
		return nil
	}
	bg := estimatePaperBackground(img)
	const contrastSq = 28 * 28

	isInk := func(px, py int) bool {
		if px < 0 || py < 0 || px >= imgW || py >= imgH {
			return false
		}
		o := py*img.Stride + px*4
		return colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2], bg[0], bg[1], bg[2]) >= contrastSq
	}

	minDPxX := max(6, int(math.Floor(6.5/scaleX)))
	maxDPxX := int(math.Ceil(21.0 / scaleX))
	minDPxY := max(6, int(math.Floor(6.5/scaleY)))
	maxDPxY := int(math.Ceil(21.0 / scaleY))

	var out []radioCandidate
	for bi, blk := range blocks {
		if isIgnoredStructuralRole(blk.Role) || blk.InTable || blk.W <= 0 || blk.H <= 0 || blk.H > 34 {
			continue
		}
		labelText := strings.TrimSpace(blk.Text)
		if !isShortOptionLabel(labelText) {
			continue
		}

		// Search immediately to the left of the option label block for a circular glyph.
		roiX0Pt := math.Max(0, blk.X-34)
		roiX1Pt := math.Min(pageW, blk.X+3)
		roiY0Pt := math.Max(0, blk.Y-6)
		roiY1Pt := math.Min(pageH, blk.Y+blk.H+6)

		rx0 := max(0, int(math.Floor(roiX0Pt/scaleX)))
		rx1 := min(imgW-1, int(math.Ceil(roiX1Pt/scaleX)))
		ry0 := max(0, int(math.Floor(roiY0Pt/scaleY)))
		ry1 := min(imgH-1, int(math.Ceil(roiY1Pt/scaleY)))
		if rx1-rx0 < minDPxX || ry1-ry0 < minDPxY {
			continue
		}

		rw, rh := rx1-rx0+1, ry1-ry0+1
		visited := make([]bool, rw*rh)
		queue := make([]int, 0, 128)

		bestFound := false
		var bestCand radioCandidate
		bestGap := math.Inf(1)

		for sy := 0; sy < rh; sy++ {
			for sx := 0; sx < rw; sx++ {
				idx := sy*rw + sx
				if visited[idx] || !isInk(rx0+sx, ry0+sy) {
					continue
				}
				// BFS 8-connected component inside ROI.
				visited[idx] = true
				queue = queue[:0]
				queue = append(queue, idx)
				minX, maxX := sx, sx
				minY, maxY := sy, sy
				pixCount := 0
				for head := 0; head < len(queue); head++ {
					cur := queue[head]
					cx, cy := cur%rw, cur/rw
					pixCount++
					if cx < minX {
						minX = cx
					}
					if cx > maxX {
						maxX = cx
					}
					if cy < minY {
						minY = cy
					}
					if cy > maxY {
						maxY = cy
					}
					for dy := -1; dy <= 1; dy++ {
						ny := cy + dy
						if ny < 0 || ny >= rh {
							continue
						}
						for dx := -1; dx <= 1; dx++ {
							nx := cx + dx
							if nx < 0 || nx >= rw {
								continue
							}
							nIdx := ny*rw + nx
							if !visited[nIdx] && isInk(rx0+nx, ry0+ny) {
								visited[nIdx] = true
								queue = append(queue, nIdx)
							}
						}
					}
				}

				bw := maxX - minX + 1
				bh := maxY - minY + 1
				if bw < minDPxX || bw > maxDPxX || bh < minDPxY || bh > maxDPxY {
					continue
				}
				wPt := float64(bw) * scaleX
				hPt := float64(bh) * scaleY
				if wPt < 7.0 || wPt > 20.5 || hPt < 7.0 || hPt > 20.5 {
					continue
				}
				aspect := wPt / math.Max(1, hPt)
				if aspect < 0.78 || aspect > 1.28 {
					continue
				}

				// Inspect exact circular geometry in full image coordinates.
				gx0, gy0 := rx0+minX, ry0+minY
				gx1, gy1 := rx0+maxX, ry0+maxY
				isCircle, selected := classifyRadioCircle(isInk, gx0, gy0, gx1, gy1)
				if !isCircle {
					continue
				}

				xPt := float64(gx0) * scaleX
				yPt := float64(gy0) * scaleY
				if overlaps(xPt, yPt, wPt, hPt) {
					continue
				}
				gap := blk.X - (xPt + wPt)
				if gap < -2 || gap > 28 {
					continue
				}
				if gap < bestGap {
					bestGap = gap
					bestFound = true
					bestCand = radioCandidate{
						x:        xPt,
						y:        yPt,
						w:        wPt,
						h:        hPt,
						selected: selected,
						label:    labelText,
						blockIdx: bi,
					}
				}
			}
		}

		if bestFound {
			out = append(out, bestCand)
		}
	}
	return out
}

// classifyRadioCircle checks whether the ink inside [x0..x1, y0..y1] forms a
// circular ring (unselected), a ring with a centered dot (selected), or a solid
// circular disk (selected), while rejecting square checkboxes and open strokes.
func classifyRadioCircle(isInk func(x, y int) bool, x0, y0, x1, y1 int) (isCircle bool, selected bool) {
	bw := float64(x1 - x0)
	bh := float64(y1 - y0)
	if bw < 5 || bh < 5 {
		return false, false
	}
	cx := float64(x0) + bw*0.5
	cy := float64(y0) + bh*0.5
	rx := bw * 0.5
	ry := bh * 0.5

	// 1. Reject squares: a circle leaves the 4 extreme bounding-box corners empty,
	// whereas a square checkbox has ink in all 4 corners.
	cornerZones := [4][4]int{
		{x0, y0, x0 + max(1, int(bw*0.14)), y0 + max(1, int(bh*0.14))},
		{x1 - max(1, int(bw*0.14)), y0, x1, y0 + max(1, int(bh*0.14))},
		{x0, y1 - max(1, int(bh*0.14)), x0 + max(1, int(bw*0.14)), y1},
		{x1 - max(1, int(bw*0.14)), y1 - max(1, int(bh*0.14)), x1, y1},
	}
	cornersWithInk := 0
	for _, cz := range cornerZones {
		hit := false
		for py := cz[1]; py <= cz[3] && !hit; py++ {
			for px := cz[0]; px <= cz[2]; px++ {
				dx := (float64(px) - cx) / rx
				dy := (float64(py) - cy) / ry
				// Only count corner pixels strictly outside the inscribed circle (r^2 > 1.25).
				if dx*dx+dy*dy > 1.25 && isInk(px, py) {
					hit = true
					break
				}
			}
		}
		if hit {
			cornersWithInk++
		}
	}
	if cornersWithInk >= 2 {
		return false, false
	}

	// 2. Verify continuous circular perimeter across 24 angular sectors.
	const numSectors = 24
	rimHits := 0
	for s := 0; s < numSectors; s++ {
		ang := float64(s) * (2.0 * math.Pi / float64(numSectors))
		cosA, sinA := math.Cos(ang), math.Sin(ang)
		hit := false
		for _, rFrac := range []float64{0.78, 0.86, 0.94, 1.00, 1.06} {
			px := int(math.Round(cx + rx*rFrac*cosA))
			py := int(math.Round(cy + ry*rFrac*sinA))
			if isInk(px, py) {
				hit = true
				break
			}
		}
		if hit {
			rimHits++
		}
	}
	if rimHits < 19 { // >= ~79% perimeter coverage
		return false, false
	}

	// 3. Measure core fill (r <= 0.42) and mid-ring fill (0.45 < r <= 0.70) to
	// distinguish unselected ring ○, dotted ring ◉, and solid disk ●.
	coreDark, coreTotal := 0, 0
	midDark, midTotal := 0, 0
	allDark, allTotal := 0, 0
	for py := y0; py <= y1; py++ {
		for px := x0; px <= x1; px++ {
			dx := (float64(px) - cx) / rx
			dy := (float64(py) - cy) / ry
			r2 := dx*dx + dy*dy
			ink := isInk(px, py)
			allTotal++
			if ink {
				allDark++
			}
			if r2 <= 0.42*0.42 {
				coreTotal++
				if ink {
					coreDark++
				}
			} else if r2 > 0.45*0.45 && r2 <= 0.70*0.70 {
				midTotal++
				if ink {
					midDark++
				}
			}
		}
	}
	if coreTotal == 0 || allTotal == 0 {
		return false, false
	}
	coreFrac := float64(coreDark) / float64(coreTotal)
	midFrac := 0.0
	if midTotal > 0 {
		midFrac = float64(midDark) / float64(midTotal)
	}
	allFrac := float64(allDark) / float64(allTotal)

	// Unselected hollow circle ○: white core & white mid-ring.
	if coreFrac < 0.22 && midFrac < 0.35 && allFrac <= 0.65 {
		return true, false
	}
	// Selected ringed dot ◉: dark core with lighter gap around it.
	if coreFrac >= 0.35 && midFrac < 0.60 {
		return true, true
	}
	// Selected solid circle ●: filled circular disk (~pi/4 = 0.785 of bbox area, corners empty).
	if coreFrac >= 0.72 && midFrac >= 0.65 && allFrac >= 0.60 && allFrac <= 0.92 {
		return true, true
	}
	return false, false
}

func inferRadioGroupName(grp []radioCandidate, blocks []ConvertedBlock, seq int) string {
	// Bounding box of the radio group.
	minX, minY := grp[0].x, grp[0].y
	maxX, maxY := grp[0].x+grp[0].w, grp[0].y+grp[0].h
	memberBlocks := make(map[int]bool, len(grp))
	for _, g := range grp {
		memberBlocks[g.blockIdx] = true
		if g.x < minX {
			minX = g.x
		}
		if g.y < minY {
			minY = g.y
		}
		if g.x+g.w > maxX {
			maxX = g.x + g.w
		}
		if g.y+g.h > maxY {
			maxY = g.y + g.h
		}
	}

	// 1. Prompt block immediately to the left of the first button on the same row.
	firstMidY := grp[0].y + grp[0].h*0.5
	bestLeft := ""
	bestLeftDist := 180.0
	for i, b := range blocks {
		if memberBlocks[i] || isIgnoredStructuralRole(b.Role) {
			continue
		}
		bMidY := b.Y + b.H*0.5
		if math.Abs(bMidY-firstMidY) <= 14 && b.X+b.W <= minX+6 {
			d := minX - (b.X + b.W)
			if d >= -6 && d < bestLeftDist {
				txt := strings.TrimSpace(b.Text)
				if txt != "" && len(txt) <= 80 {
					bestLeftDist = d
					bestLeft = txt
				}
			}
		}
	}
	if name := sanitizeFieldName(bestLeft); name != "" {
		return name
	}

	// 2. Prompt block immediately above the radio group.
	bestAbove := ""
	bestAboveDist := 36.0
	for i, b := range blocks {
		if memberBlocks[i] || isIgnoredStructuralRole(b.Role) {
			continue
		}
		gap := minY - (b.Y + b.H)
		if gap >= -4 && gap < bestAboveDist && b.X <= maxX+20 && b.X+b.W >= minX-20 {
			txt := strings.TrimSpace(b.Text)
			if txt != "" && len(txt) <= 80 {
				bestAboveDist = gap
				bestAbove = txt
			}
		}
	}
	if name := sanitizeFieldName(bestAbove); name != "" {
		return name
	}

	// 3. Fallback: combine first two options (e.g. "yes_no") or "radio_group_N".
	if len(grp) >= 2 {
		a := sanitizeFieldName(grp[0].label)
		b := sanitizeFieldName(grp[1].label)
		if a != "" && b != "" && len(a)+len(b) <= 28 {
			return a + "_" + b
		}
	}
	return fmt.Sprintf("radio_group_%d", seq)
}

type sigLabelEntry struct {
	idx   int
	block ConvertedBlock
}

// detectSignatureFields locates horizontal underlines, empty bordered boxes, or
// underscore runs adjacent to signature labels ("Signature", "Sign Here",
// "Signed By", "Authorized Signature").
func detectSignatureFields(sl *structuralLines, blocks []ConvertedBlock, scaleX, scaleY, pageW, pageH float64,
	overlaps func(x, y, w, h float64) bool, uniqueName func(base, fallback string) string) []detectedFormField {

	if len(blocks) == 0 {
		return nil
	}

	// Find candidate signature label blocks.
	var sigLabels []sigLabelEntry
	for i, b := range blocks {
		if isIgnoredStructuralRole(b.Role) || b.W <= 0 || b.H <= 0 {
			continue
		}
		if isSignatureLabelText(b.Text) {
			sigLabels = append(sigLabels, sigLabelEntry{idx: i, block: b})
		}
	}
	if len(sigLabels) == 0 {
		return nil
	}

	hasNonXTextInRect := func(x0, y0, x1, y1 float64) bool {
		for _, b := range blocks {
			if isIgnoredStructuralRole(b.Role) {
				continue
			}
			// Ignore lone "X" sign-here markers near the left edge of a signature line.
			t := strings.TrimSpace(b.Text)
			if strings.EqualFold(t, "x") || t == "X:" || t == "x:" {
				continue
			}
			if b.X+b.W > x0+3 && b.X < x1-3 && b.Y+b.H > y0+3 && b.Y < y1-3 {
				return true
			}
		}
		return false
	}

	var fields []detectedFormField
	overlapsAnySig := func(x, y, w, h float64) bool {
		if overlaps(x, y, w, h) {
			return true
		}
		for _, f := range fields {
			if rectsSubstantiallyOverlap(x, y, w, h, f.x, f.y, f.w, f.h) {
				return true
			}
		}
		return false
	}
	usedLabel := make(map[int]bool)

	// 1. Check closed rectangular boxes formed by structural H+V rules.
	if sl != nil && len(sl.hLines) >= 2 && len(sl.vLines) >= 2 {
		const tolPx = 8
		for i := 0; i < len(sl.hLines); i++ {
			top := sl.hLines[i]
			for j := i + 1; j < len(sl.hLines); j++ {
				bot := sl.hLines[j]
				if bot.y0 <= top.y1 {
					continue
				}
				if absInt(top.x0-bot.x0) > tolPx || absInt(top.x1-bot.x1) > tolPx {
					continue
				}
				bx0 := float64(top.x0) * scaleX
				by0 := float64(top.y0) * scaleY
				bx1 := float64(top.x1) * scaleX
				by1 := float64(bot.y1) * scaleY
				wPt := bx1 - bx0
				hPt := by1 - by0
				if wPt < 65 || hPt < 16 || hPt > 110 {
					continue
				}
				hasL, hasR := false, false
				for _, vl := range sl.vLines {
					if vl.y0 <= top.y0+tolPx && vl.y1 >= bot.y1-tolPx {
						if absInt(vl.x0-top.x0) <= tolPx {
							hasL = true
						}
						if absInt(vl.x1-top.x1) <= tolPx {
							hasR = true
						}
					}
				}
				if !hasL || !hasR {
					continue
				}

				// Match against the closest adjacent signature label (above, below, or left).
				matchedIdx := findAdjacentSignatureLabel(sigLabels, usedLabel, bx0, by0, bx1, by1)
				if matchedIdx < 0 {
					continue
				}
				fx, fy, fw, fh := bx0+2, by0+2, wPt-4, hPt-4
				if overlapsAnySig(fx, fy, fw, fh) || hasNonXTextInRect(fx, fy, fx+fw, fy+fh) {
					continue
				}
				usedLabel[matchedIdx] = true
				fields = append(fields, detectedFormField{
					name: uniqueName(cleanSignatureFieldName(sigLabels[matchedIdx].block.Text), "signature"),
					kind: "signature",
					x:    fx,
					y:    fy,
					w:    fw,
					h:    fh,
				})
			}
		}
	}

	// 2. Check horizontal signature underlines in sl.hLines.
	if sl != nil {
		for _, hl := range sl.hLines {
			x0 := float64(hl.x0) * scaleX
			x1 := float64(hl.x1) * scaleX
			yLine := float64(hl.y0) * scaleY
			wPt := x1 - x0
			if wPt < 55 || (pageW > 0 && wPt > pageW*0.85) || yLine < 18 {
				continue
			}

			bestSI := -1
			bestDist := math.Inf(1)
			bestRectY := yLine - 24.0
			bestRectH := 24.0

			for si, slbl := range sigLabels {
				if usedLabel[si] {
					continue
				}
				b := slbl.block
				// Case 2a: Label directly BELOW the underline (most common: "______\nAuthorized Signature").
				if b.Y >= yLine-3 && b.Y-yLine <= 24 {
					hOverlap := math.Min(x1, b.X+b.W) - math.Max(x0, b.X)
					if hOverlap > 0 || (b.X >= x0-16 && b.X <= x1+8) {
						d := math.Abs(b.Y - yLine)
						if d < bestDist {
							bestDist = d
							bestSI = si
							bestRectH = 26.0
							bestRectY = math.Max(0, yLine-bestRectH)
						}
					}
				}
				// Case 2b: Label directly TO THE LEFT of the underline ("Signature: ________").
				bBot := b.Y + b.H
				if math.Abs(bBot-yLine) <= 12 && b.X+b.W <= x0+10 && x0-(b.X+b.W) <= 40 {
					d := math.Abs(x0 - (b.X + b.W))
					if d < bestDist {
						bestDist = d
						bestSI = si
						bestRectH = math.Max(20.0, b.H+6)
						bestRectY = math.Max(0, yLine-bestRectH)
					}
				}
				// Case 2c: Label ABOVE the underline with space to sign between them ("Sign Here:\n\n______").
				if bBot <= yLine-12 && yLine-bBot <= 54 {
					hOverlap := math.Min(x1, b.X+b.W) - math.Max(x0, b.X)
					if hOverlap > 0 || (b.X >= x0-16 && b.X <= x1+8) {
						d := yLine - bBot + 5 // slightly prefer directly-below or inline matches
						if d < bestDist {
							bestDist = d
							bestSI = si
							bestRectY = bBot + 2
							bestRectH = yLine - bestRectY
							if bestRectH > 32 {
								bestRectH = 32
								bestRectY = yLine - bestRectH
							}
						}
					}
				}
			}

			if bestSI < 0 || bestRectH < 10 {
				continue
			}
			if overlapsAnySig(x0, bestRectY, wPt, bestRectH) || hasNonXTextInRect(x0, bestRectY, x1, bestRectY+bestRectH-1) {
				continue
			}
			usedLabel[bestSI] = true
			fields = append(fields, detectedFormField{
				name: uniqueName(cleanSignatureFieldName(sigLabels[bestSI].block.Text), "signature"),
				kind: "signature",
				x:    x0,
				y:    bestRectY,
				w:    wPt,
				h:    bestRectH,
			})
		}
	}

	// 3. Fallback for OCR'd textual underscore runs (e.g. "Signature: ________"
	// or a "____________" block directly above "Authorized Signature").
	for si, slbl := range sigLabels {
		if usedLabel[si] {
			continue
		}
		b := slbl.block
		if idx := strings.Index(b.Text, "____"); idx >= 0 {
			totalLen := float64(len(b.Text))
			if totalLen < 1 {
				totalLen = 1
			}
			frac := float64(idx) / totalLen
			fx := b.X + frac*b.W
			fw := (1.0 - frac) * b.W
			fh := math.Max(20.0, b.H+4)
			fy := math.Max(0, b.Y+b.H-fh)
			if fw >= 45 && !overlapsAnySig(fx, fy, fw, fh) {
				usedLabel[si] = true
				fields = append(fields, detectedFormField{
					name: uniqueName(cleanSignatureFieldName(b.Text[:idx]), "signature"),
					kind: "signature",
					x:    fx,
					y:    fy,
					w:    fw,
					h:    fh,
				})
				continue
			}
		}
		// Check for a pure-underscore block immediately above the signature label.
		for _, other := range blocks {
			t := strings.TrimSpace(other.Text)
			if len(t) < 6 || strings.Trim(t, "_- ") != "" {
				continue
			}
			gap := b.Y - (other.Y + other.H)
			if gap >= -4 && gap <= 20 && other.X <= b.X+b.W && other.X+other.W >= b.X {
				fh := 24.0
				fy := math.Max(0, other.Y+other.H-fh)
				if other.W >= 50 && !overlapsAnySig(other.X, fy, other.W, fh) {
					usedLabel[si] = true
					fields = append(fields, detectedFormField{
						name: uniqueName(cleanSignatureFieldName(b.Text), "signature"),
						kind: "signature",
						x:    other.X,
						y:    fy,
						w:    other.W,
						h:    fh,
					})
					break
				}
			}
		}
	}

	return fields
}

func findAdjacentSignatureLabel(sigLabels []sigLabelEntry, usedLabel map[int]bool, bx0, by0, bx1, by1 float64) int {
	bestSI := -1
	bestDist := 42.0
	boxMidY := 0.5 * (by0 + by1)
	for si, slbl := range sigLabels {
		if usedLabel[si] {
			continue
		}
		b := slbl.block
		// Above the box.
		if b.Y+b.H <= by0+4 && by0-(b.Y+b.H) < bestDist && b.X <= bx1+12 && b.X+b.W >= bx0-12 {
			bestDist = math.Abs(by0 - (b.Y + b.H))
			bestSI = si
		}
		// Below the box.
		if b.Y >= by1-4 && b.Y-by1 < bestDist && b.X <= bx1+12 && b.X+b.W >= bx0-12 {
			bestDist = math.Abs(b.Y - by1)
			bestSI = si
		}
		// Left of the box.
		bMidY := b.Y + b.H*0.5
		if math.Abs(bMidY-boxMidY) <= math.Max(18, (by1-by0)*0.5) && b.X+b.W <= bx0+10 && bx0-(b.X+b.W) < bestDist {
			bestDist = math.Abs(bx0 - (b.X + b.W))
			bestSI = si
		}
	}
	return bestSI
}

func isSignatureLabelText(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || len(trimmed) > 72 {
		return false
	}
	// Strip underscore runs before checking word count so "Signature: ________" counts cleanly.
	noUnder := strings.TrimSpace(strings.ReplaceAll(trimmed, "_", " "))
	if len(strings.Fields(noUnder)) > 8 {
		return false
	}
	low := strings.ToLower(noUnder)
	return strings.Contains(low, "signature") ||
		strings.Contains(low, "sign here") ||
		strings.Contains(low, "signed by") ||
		strings.Contains(low, "authorized signer") ||
		strings.Contains(low, "signatory")
}

func cleanSignatureFieldName(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "_", " "))
	s = strings.TrimRight(s, ":. \t")
	// Strip leading lone "X" sign-here prompt (e.g. "X Authorized Signature").
	if len(s) >= 2 && (s[0] == 'X' || s[0] == 'x') && (s[1] == ' ' || s[1] == ':') {
		s = strings.TrimSpace(s[2:])
	}
	return s
}
