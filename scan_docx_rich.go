package gopdf

import (
	"fmt"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"
)

// ===========================================================================
// Rich OOXML DOCX Formatting, Hyperlink & Footnote Helpers
// ===========================================================================

const (
	docxRelTypeHyperlink = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/hyperlink"
	docxRelTypeFootnotes = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/footnotes"
	docxCTFootnotes      = "application/vnd.openxmlformats-officedocument.wordprocessingml.footnotes+xml"
	docxHyperlinkColor   = "0563C1"
)

// docxRunStyle specifies inline WordprocessingML run formatting (<w:rPr>).
type docxRunStyle struct {
	Bold, Italic, Underline, Strike bool
	ColorHex                        string
	FontSizePt                      float64
}

// docxHyperlinkRel records one external hyperlink relationship to emit in
// word/_rels/document.xml.rels with TargetMode="External".
type docxHyperlinkRel struct {
	ID     string
	Target string
}

// docxFootnoteItem represents one numbered footnote to serialize into
// word/footnotes.xml.
type docxFootnoteItem struct {
	ID    int
	Label string
	Text  string
}

type docxLinkMatch struct {
	start int
	end   int
	href  string
}

// findDOCXLinkMatches locates http(s) URLs, mailto: URIs, bare www. domains,
// and bare email addresses in s, returning non-overlapping sorted byte ranges.
func findDOCXLinkMatches(s string) []docxLinkMatch {
	if s == "" {
		return nil
	}
	var matches []docxLinkMatch
	overlaps := func(start, end int) bool {
		for _, m := range matches {
			if start < m.end && end > m.start {
				return true
			}
		}
		return false
	}

	for _, loc := range reHTTPURL.FindAllStringIndex(s, -1) {
		st, en := loc[0], loc[1]
		cleaned := trimTrailingLinkPunct(s[st:en])
		en = st + len(cleaned)
		if !hasValidHTTPURLHost(cleaned) {
			continue
		}
		matches = append(matches, docxLinkMatch{start: st, end: en, href: normalizeURLScheme(cleaned)})
	}

	for _, loc := range reMailtoURL.FindAllStringSubmatchIndex(s, -1) {
		st := loc[0]
		email := trimTrailingLinkPunct(s[loc[2]:loc[3]])
		if !isValidEmailAddress(email) {
			continue
		}
		en := loc[2] + len(email)
		if overlaps(st, en) {
			continue
		}
		matches = append(matches, docxLinkMatch{start: st, end: en, href: "mailto:" + email})
	}

	for _, loc := range reWWWURL.FindAllStringSubmatchIndex(s, -1) {
		st, en := loc[2], loc[3]
		cleaned := trimTrailingLinkPunct(s[st:en])
		en = st + len(cleaned)
		if len(cleaned) <= 4 || overlaps(st, en) {
			continue
		}
		matches = append(matches, docxLinkMatch{start: st, end: en, href: "https://" + cleaned})
	}

	for _, loc := range reEmailAddr.FindAllStringIndex(s, -1) {
		st, en := loc[0], loc[1]
		tok := s[st:en]
		for len(tok) > 0 && tok[0] == '.' {
			tok = tok[1:]
			st++
		}
		tok = trimTrailingLinkPunct(tok)
		en = st + len(tok)
		if !isValidEmailAddress(tok) || overlaps(st, en) {
			continue
		}
		matches = append(matches, docxLinkMatch{start: st, end: en, href: "mailto:" + tok})
	}

	if len(matches) == 0 {
		return nil
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].start < matches[j].start })
	return matches
}

func normalizeDOCXColorHex(hex string) string {
	s := strings.TrimSpace(hex)
	s = strings.TrimPrefix(s, "#")
	if len(s) == 3 {
		// Expand 3-digit shorthand (#abc -> AABBCC).
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	if len(s) != 6 {
		return ""
	}
	var out [6]byte
	for i := 0; i < 6; i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			out[i] = c
		case c >= 'a' && c <= 'f':
			out[i] = c - ('a' - 'A')
		case c >= 'A' && c <= 'F':
			out[i] = c
		default:
			return ""
		}
	}
	return string(out[:])
}

// writeDOCXRunProperties writes a schema-ordered <w:rPr>...</w:rPr> element
// (ISO/IEC 29500-1 CT_RPr: b, i, strike, color, sz, szCs, u) when any property
// is active.
func writeDOCXRunProperties(b *strings.Builder, st docxRunStyle) {
	colorHex := normalizeDOCXColorHex(st.ColorHex)
	halfPts := 0
	if st.FontSizePt > 0 && !math.IsNaN(st.FontSizePt) && !math.IsInf(st.FontSizePt, 0) {
		halfPts = int(math.Round(st.FontSizePt * 2.0))
	}
	if !st.Bold && !st.Italic && !st.Strike && colorHex == "" && halfPts <= 0 && !st.Underline {
		return
	}
	b.WriteString("<w:rPr>")
	if st.Bold {
		b.WriteString("<w:b/>")
	}
	if st.Italic {
		b.WriteString("<w:i/>")
	}
	if st.Strike {
		b.WriteString("<w:strike/>")
	}
	if colorHex != "" {
		b.WriteString(`<w:color w:val="`)
		b.WriteString(colorHex)
		b.WriteString(`"/>`)
	}
	if halfPts > 0 {
		fmt.Fprintf(b, `<w:sz w:val="%d"/><w:szCs w:val="%d"/>`, halfPts, halfPts)
	}
	if st.Underline {
		b.WriteString(`<w:u w:val="single"/>`)
	}
	b.WriteString("</w:rPr>")
}

func writeStyledDOCXRun(b *strings.Builder, text string, st docxRunStyle) {
	if text == "" {
		return
	}
	b.WriteString("<w:r>")
	writeDOCXRunProperties(b, st)
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i, line := range lines {
		if i > 0 {
			b.WriteString("<w:br/>")
		}
		b.WriteString(`<w:t xml:space="preserve">`)
		writeXMLEscaped(b, line)
		b.WriteString("</w:t>")
	}
	b.WriteString("</w:r>")
}

func writeDOCXFootnoteRefRun(b *strings.Builder, fnID int) {
	fmt.Fprintf(b, `<w:r><w:rPr><w:vertAlign w:val="superscript"/></w:rPr><w:footnoteReference w:id="%d"/></w:r>`, fnID)
}

func writeDOCXSegmentWithFootnotes(b *strings.Builder, seg string, st docxRunStyle, fnRefMap map[string]int, hasPrecedingContent bool) {
	if seg == "" {
		return
	}
	if len(fnRefMap) == 0 {
		writeStyledDOCXRun(b, seg, st)
		return
	}

	runes := []rune(seg)
	n := len(runes)
	var plain strings.Builder
	flushPlain := func() {
		if plain.Len() > 0 {
			writeStyledDOCXRun(b, plain.String(), st)
			plain.Reset()
		}
	}

	i := 0
	for i < n {
		r := runes[i]

		// 1. Unicode superscript digit run (e.g. ¹, ², ¹²).
		if _, ok := superscriptDigitToASCII(r); ok {
			var digits strings.Builder
			j := i
			for j < n {
				d, isSup := superscriptDigitToASCII(runes[j])
				if !isSup {
					break
				}
				digits.WriteByte(d)
				j++
			}
			rawSup := string(runes[i:j])
			if fnID, found := fnRefMap[digits.String()]; found && fnID > 0 {
				flushPlain()
				writeDOCXFootnoteRefRun(b, fnID)
				i = j
				continue
			}
			if fnID, found := fnRefMap[rawSup]; found && fnID > 0 {
				flushPlain()
				writeDOCXFootnoteRefRun(b, fnID)
				i = j
				continue
			}
			plain.WriteString(rawSup)
			i = j
			continue
		}

		// 2. Bracketed numeric footnote reference ("[1]" or "[1, 2]").
		if r == '[' {
			closeIdx := -1
			for j := i + 1; j < n && j-i <= 24; j++ {
				if runes[j] == ']' {
					closeIdx = j
					break
				}
				if runes[j] == '[' {
					break
				}
			}
			if closeIdx > i+1 {
				fullBracket := string(runes[i : closeIdx+1])
				if fnID, found := fnRefMap[fullBracket]; found && fnID > 0 {
					flushPlain()
					writeDOCXFootnoteRefRun(b, fnID)
					i = closeIdx + 1
					continue
				}
				inner := strings.TrimSpace(string(runes[i+1 : closeIdx]))
				if ids, ok := matchDOCXBracketFootnotes(inner, fnRefMap); ok {
					flushPlain()
					for idx, fnID := range ids {
						if idx > 0 {
							writeStyledDOCXRun(b, ",", st)
						}
						writeDOCXFootnoteRefRun(b, fnID)
					}
					i = closeIdx + 1
					continue
				}
			}
		}

		// 3. Trailing symbolic footnote marker (*, **, †, ‡, §).
		if isFootnoteSymbol(r) {
			j := i
			for j < n && runes[j] == r {
				j++
			}
			symRun := string(runes[i:j])
			if fnID, found := fnRefMap[symRun]; found && fnID > 0 &&
				isValidTrailingFootnoteSymbol(runes, i, j, r, hasPrecedingContent || plain.Len() > 0) {
				flushPlain()
				writeDOCXFootnoteRefRun(b, fnID)
				i = j
				continue
			}
			plain.WriteString(symRun)
			i = j
			continue
		}

		plain.WriteRune(r)
		i++
	}
	flushPlain()
}

func matchDOCXBracketFootnotes(inner string, fnRefMap map[string]int) ([]int, bool) {
	if inner == "" {
		return nil, false
	}
	parts := strings.Split(inner, ",")
	ids := make([]int, 0, len(parts))
	for _, p := range parts {
		tok := strings.TrimSpace(p)
		if !isPositiveFootnoteNumber(tok, 999) {
			return nil, false
		}
		fnID, ok := fnRefMap[tok]
		if !ok || fnID <= 0 {
			return nil, false
		}
		ids = append(ids, fnID)
	}
	return ids, len(ids) > 0
}

// writeRichDOCXParagraph writes one WordprocessingML <w:p> element with rich
// inline styling (<w:rPr> supporting bold, italic, underline, strike, color,
// and half-point <w:sz>), automatic URL/email splitting into <w:hyperlink>
// runs (recording relationships into hyperlinks using nextRelID), and inline
// <w:footnoteReference w:id="N"/> runs for matched footnote markers in fnRefMap.
func writeRichDOCXParagraph(
	b *strings.Builder,
	styleID, align string,
	numID int,
	text string,
	st docxRunStyle,
	hyperlinks *[]docxHyperlinkRel,
	nextRelID *int,
	fnRefMap map[string]int,
) {
	if b == nil {
		return
	}

	b.WriteString("  <w:p>")
	normAlign := strings.ToLower(strings.TrimSpace(align))
	jcVal := ""
	switch normAlign {
	case "center":
		jcVal = "center"
	case "right":
		jcVal = "right"
	case "both", "justify":
		jcVal = "both"
	}
	if styleID != "" || numID > 0 || jcVal != "" {
		b.WriteString("<w:pPr>")
		if styleID != "" {
			b.WriteString(`<w:pStyle w:val="`)
			writeXMLEscaped(b, styleID)
			b.WriteString(`"/>`)
		}
		if numID > 0 {
			fmt.Fprintf(b, `<w:numPr><w:ilvl w:val="0"/><w:numId w:val="%d"/></w:numPr>`, numID)
		}
		if jcVal != "" {
			b.WriteString(`<w:jc w:val="`)
			b.WriteString(jcVal)
			b.WriteString(`"/>`)
		}
		b.WriteString("</w:pPr>")
	}

	if text != "" {
		var linkMatches []docxLinkMatch
		if hyperlinks != nil {
			linkMatches = findDOCXLinkMatches(text)
		}

		if len(linkMatches) == 0 {
			writeDOCXSegmentWithFootnotes(b, text, st, fnRefMap, false)
		} else {
			linkStyle := st
			linkStyle.ColorHex = docxHyperlinkColor
			linkStyle.Underline = true

			cursor := 0
			hasPreceding := false
			for _, m := range linkMatches {
				if m.start < cursor {
					continue
				}
				if m.start > cursor {
					seg := text[cursor:m.start]
					writeDOCXSegmentWithFootnotes(b, seg, st, fnRefMap, hasPreceding)
					if strings.TrimSpace(seg) != "" {
						hasPreceding = true
					}
				}

				var relNum int
				if nextRelID != nil {
					if *nextRelID < 1 {
						*nextRelID = 1
					}
					relNum = *nextRelID
					*nextRelID++
				} else {
					relNum = len(*hyperlinks) + 1
				}
				relID := fmt.Sprintf("rId%d", relNum)
				*hyperlinks = append(*hyperlinks, docxHyperlinkRel{
					ID:     relID,
					Target: m.href,
				})

				b.WriteString(`<w:hyperlink r:id="`)
				writeXMLEscaped(b, relID)
				b.WriteString(`">`)
				writeStyledDOCXRun(b, text[m.start:m.end], linkStyle)
				b.WriteString(`</w:hyperlink>`)
				hasPreceding = true
				cursor = m.end
			}
			if cursor < len(text) {
				writeDOCXSegmentWithFootnotes(b, text[cursor:], st, fnRefMap, hasPreceding)
			}
		}
	}

	b.WriteString("</w:p>\n")
}

// buildDOCXFootnotesXML emits a valid OOXML word/footnotes.xml document,
// including the mandatory separator (id=-1) and continuationSeparator (id=0)
// footnotes plus one numbered <w:footnote> entry for every item in footnotes.
func buildDOCXFootnotesXML(footnotes []docxFootnoteItem) string {
	var b strings.Builder
	b.Grow(640 + len(footnotes)*180)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<w:footnotes xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">` + "\n")
	b.WriteString(`  <w:footnote w:type="separator" w:id="-1">` + "\n")
	b.WriteString(`    <w:p><w:r><w:separator/></w:r></w:p>` + "\n")
	b.WriteString(`  </w:footnote>` + "\n")
	b.WriteString(`  <w:footnote w:type="continuationSeparator" w:id="0">` + "\n")
	b.WriteString(`    <w:p><w:r><w:continuationSeparator/></w:r></w:p>` + "\n")
	b.WriteString(`  </w:footnote>` + "\n")

	usedIDs := map[int]bool{-1: true, 0: true}
	nextAutoID := 1
	for _, fn := range footnotes {
		id := fn.ID
		if id <= 0 || usedIDs[id] {
			for usedIDs[nextAutoID] {
				nextAutoID++
			}
			id = nextAutoID
		}
		usedIDs[id] = true
		if id >= nextAutoID {
			nextAutoID = id + 1
		}

		label := strings.TrimSpace(fn.Label)
		bodyText := strings.TrimSpace(fn.Text)
		if label != "" && label != strconv.Itoa(id) && !strings.HasPrefix(bodyText, label) {
			if bodyText != "" {
				bodyText = label + " " + bodyText
			} else {
				bodyText = label
			}
		}

		fmt.Fprintf(&b, `  <w:footnote w:id="%d">`+"\n", id)
		b.WriteString(`    <w:p><w:pPr><w:spacing w:after="40"/></w:pPr>`)
		b.WriteString(`<w:r><w:rPr><w:vertAlign w:val="superscript"/></w:rPr><w:footnoteRef/></w:r>`)
		if bodyText != "" {
			writeStyledDOCXRun(&b, " "+bodyText, docxRunStyle{})
		}
		b.WriteString("</w:p>\n")
		b.WriteString("  </w:footnote>\n")
	}

	b.WriteString("</w:footnotes>\n")
	return b.String()
}

// buildDOCXDocumentRelsXMLFull emits word/_rels/document.xml.rels containing
// the core styles and numbering relationships, all embedded media image
// relationships, all external hyperlink relationships (TargetMode="External"),
// and the footnotes.xml relationship when hasFootnotes is true.
func buildDOCXDocumentRelsXMLFull(media []docxMediaItem, hyperlinks []docxHyperlinkRel, hasFootnotes bool) string {
	used := map[string]bool{
		"rId1": true,
		"rId2": true,
	}
	for _, m := range media {
		if id := strings.TrimSpace(m.RelID); id != "" {
			used[id] = true
		}
	}
	for _, hl := range hyperlinks {
		if id := strings.TrimSpace(hl.ID); id != "" {
			used[id] = true
		}
	}

	nextFreeRelID := func(start int) string {
		for n := start; ; n++ {
			cand := fmt.Sprintf("rId%d", n)
			if !used[cand] {
				used[cand] = true
				return cand
			}
		}
	}

	var b strings.Builder
	b.Grow(360 + len(media)*140 + len(hyperlinks)*160)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` + "\n")
	b.WriteString(`  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>` + "\n")
	b.WriteString(`  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/numbering" Target="numbering.xml"/>` + "\n")

	if hasFootnotes {
		fnRelID := nextFreeRelID(3)
		b.WriteString(`  <Relationship Id="`)
		writeXMLEscaped(&b, fnRelID)
		b.WriteString(`" Type="` + docxRelTypeFootnotes + `" Target="footnotes.xml"/>` + "\n")
	}

	for i, item := range media {
		relID := strings.TrimSpace(item.RelID)
		if relID == "" {
			relID = nextFreeRelID(3)
		}
		target := normalizeDOCXMediaTarget(item.FileName, i+1)
		b.WriteString(`  <Relationship Id="`)
		writeXMLEscaped(&b, relID)
		b.WriteString(`" Type="` + docxRelTypeImage + `" Target="`)
		writeXMLEscaped(&b, target)
		b.WriteString(`"/>` + "\n")
	}

	for _, hl := range hyperlinks {
		target := strings.TrimSpace(hl.Target)
		if target == "" {
			continue
		}
		relID := strings.TrimSpace(hl.ID)
		if relID == "" {
			relID = nextFreeRelID(3)
		}
		b.WriteString(`  <Relationship Id="`)
		writeXMLEscaped(&b, relID)
		b.WriteString(`" Type="` + docxRelTypeHyperlink + `" Target="`)
		writeXMLEscaped(&b, target)
		b.WriteString(`" TargetMode="External"/>` + "\n")
	}

	b.WriteString("</Relationships>\n")
	return b.String()
}

// buildDOCXContentTypesXMLFull emits [Content_Types].xml including media image
// defaults for any embedded media items and the /word/footnotes.xml override
// whenever hasFootnotes is true.
func buildDOCXContentTypesXMLFull(media []docxMediaItem, hasFootnotes bool) string {
	hasPNG := false
	hasJPEG := false
	hasJPG := false
	for _, m := range media {
		ext := strings.ToLower(path.Ext(strings.TrimSpace(strings.ReplaceAll(m.FileName, `\`, `/`))))
		switch ext {
		case ".jpg":
			hasJPG = true
		case ".jpeg":
			hasJPEG = true
		default:
			hasPNG = true
		}
	}

	var b strings.Builder
	b.Grow(720)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` + "\n")
	b.WriteString(`  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` + "\n")
	b.WriteString(`  <Default Extension="xml" ContentType="application/xml"/>` + "\n")
	if hasPNG {
		b.WriteString(`  <Default Extension="png" ContentType="image/png"/>` + "\n")
	}
	if hasJPG {
		b.WriteString(`  <Default Extension="jpg" ContentType="image/jpeg"/>` + "\n")
	}
	if hasJPEG {
		b.WriteString(`  <Default Extension="jpeg" ContentType="image/jpeg"/>` + "\n")
	}
	b.WriteString(`  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>` + "\n")
	b.WriteString(`  <Override PartName="/word/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.styles+xml"/>` + "\n")
	b.WriteString(`  <Override PartName="/word/numbering.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.numbering+xml"/>` + "\n")
	if hasFootnotes {
		b.WriteString(`  <Override PartName="/word/footnotes.xml" ContentType="` + docxCTFootnotes + `"/>` + "\n")
	}
	b.WriteString("</Types>\n")
	return b.String()
}
