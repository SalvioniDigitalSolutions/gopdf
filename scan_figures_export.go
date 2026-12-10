package gopdf

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"image"
	"image/png"
	"math"
	"path"
	"sort"
	"strings"
	"unicode"
)

// ===========================================================================
// Embedded Figures, Caption Linking, OOXML Drawing & HTML5 Footnote Helpers
// ===========================================================================

const (
	defaultFigureMaxDim      = 1200
	unmatchedCaptionMaxVGap  = 80.0
	unmatchedCaptionMaxHGap  = 24.0
	docxEMUPerPt             = 12700
	docxMaxFigureWidthPt     = 468.0 // 6.5 inches (US Letter 8.5" minus 1" margins)
	docxDefaultFigureWidthPt = 216.0
	docxRelTypeImage         = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/image"
	docxPictureURI           = "http://schemas.openxmlformats.org/drawingml/2006/picture"
	docxNSWordprocessing     = "http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing"
	docxNSDrawingMain        = "http://schemas.openxmlformats.org/drawingml/2006/main"
	docxNSPicture            = "http://schemas.openxmlformats.org/drawingml/2006/picture"
	docxNSRelationships      = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
)

// ConvertedFigure represents an extracted non-text visual figure (logo, chart,
// diagram, photo, or stamp) on a converted page, with top-left PDF point
// geometry, encoded raster pixel dimensions, optional caption/alt text, and
// raw PNG bytes retained in memory for DOCX and HTML5 embedding while excluded
// from JSON reports.
//
// Page and Index are 0-based (matching PageConvertReport.Page and
// ConvertedCaption.TargetIndex).
type ConvertedFigure struct {
	Page    int     `json:"page"`
	Index   int     `json:"index"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	W       float64 `json:"w"`
	H       float64 `json:"h"`
	PixelW  int     `json:"pixel_w,omitempty"`
	PixelH  int     `json:"pixel_h,omitempty"`
	Caption string  `json:"caption,omitempty"`
	AltText string  `json:"alt_text,omitempty"`
	PNG     []byte  `json:"-"`
}

// encodeConvertedFigurePNG downscales img proportionally via exact-area box
// averaging whenever max(width, height) > maxDim (defaulting to 1200 when
// maxDim <= 0), encodes it as a standard PNG, and returns the encoded bytes
// along with the output pixel width and height.
func encodeConvertedFigurePNG(img *image.NRGBA, maxDim int) ([]byte, int, int, error) {
	if img == nil {
		return nil, 0, 0, errors.New("gopdf: nil figure image")
	}
	b := img.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 {
		return nil, 0, 0, errors.New("gopdf: empty figure image")
	}
	if maxDim <= 0 {
		maxDim = defaultFigureMaxDim
	}

	target := img
	if sw > maxDim || sh > maxDim {
		longSide := max(sw, sh)
		scale := float64(maxDim) / float64(longSide)
		dw := max(1, int(math.Round(float64(sw)*scale)))
		dh := max(1, int(math.Round(float64(sh)*scale)))
		if dw > maxDim {
			dw = maxDim
		}
		if dh > maxDim {
			dh = maxDim
		}
		target = downscaleAreaBox(img, dw, dh)
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, target); err != nil {
		return nil, 0, 0, fmt.Errorf("gopdf: encoding figure png: %w", err)
	}
	tb := target.Bounds()
	return buf.Bytes(), tb.Dx(), tb.Dy(), nil
}

// linkCaptionsToFigures matches "figure" captions (and unmatched captions
// vertically adjacent within ~80pt above or below a figure) 1-to-1 to the
// closest figure in figs, populating figs[i].Caption and figs[i].AltText
// (falling back to "Figure N on page P" when no caption matches) and updating
// caps[j].TargetIndex = i for every matched caption.
func linkCaptionsToFigures(figs []ConvertedFigure, caps []ConvertedCaption) {
	if len(figs) == 0 {
		return
	}

	type capFigPair struct {
		capIdx   int
		figIdx   int
		isFigure bool
		dist     float64
		below    bool
	}

	var pairs []capFigPair
	for ci, cap := range caps {
		capText := formatFigureCaptionText(cap)
		if capText == "" {
			continue
		}
		isFigCap := strings.EqualFold(strings.TrimSpace(cap.Kind), "figure")
		if !isFigCap && cap.TargetIndex >= 0 {
			// Already matched to another target (e.g. a table); never steal it.
			continue
		}
		for fi, fig := range figs {
			vGap, hGap, below := captionFigureGaps(cap, fig)
			if !isFigCap {
				if vGap > unmatchedCaptionMaxVGap {
					continue
				}
				if cap.W > 0 && fig.W > 0 && hGap > unmatchedCaptionMaxHGap {
					continue
				}
			}
			pairs = append(pairs, capFigPair{
				capIdx:   ci,
				figIdx:   fi,
				isFigure: isFigCap,
				dist:     vGap + hGap*2.0,
				below:    below,
			})
		}
	}

	sort.SliceStable(pairs, func(i, j int) bool {
		if pairs[i].isFigure != pairs[j].isFigure {
			return pairs[i].isFigure
		}
		if math.Abs(pairs[i].dist-pairs[j].dist) > 1e-6 {
			return pairs[i].dist < pairs[j].dist
		}
		if pairs[i].below != pairs[j].below {
			return pairs[i].below
		}
		if pairs[i].figIdx != pairs[j].figIdx {
			return pairs[i].figIdx < pairs[j].figIdx
		}
		return pairs[i].capIdx < pairs[j].capIdx
	})

	usedCap := make([]bool, len(caps))
	usedFig := make([]bool, len(figs))
	for _, p := range pairs {
		if usedCap[p.capIdx] || usedFig[p.figIdx] {
			continue
		}
		capText := formatFigureCaptionText(caps[p.capIdx])
		figs[p.figIdx].Caption = capText
		figs[p.figIdx].AltText = capText
		caps[p.capIdx].TargetIndex = p.figIdx
		usedCap[p.capIdx] = true
		usedFig[p.figIdx] = true
	}

	// Ensure every figure has descriptive AltText (using any pre-existing
	// caption or falling back to "Figure N on page P").
	for i := range figs {
		if usedFig[i] {
			continue
		}
		if strings.TrimSpace(figs[i].AltText) != "" {
			continue
		}
		if capText := strings.TrimSpace(figs[i].Caption); capText != "" {
			figs[i].AltText = capText
			continue
		}
		figs[i].AltText = defaultFigureAltText(figs[i], i)
	}
}

func defaultFigureAltText(fig ConvertedFigure, sliceIdx int) string {
	figNum := fig.Index + 1
	if fig.Index == 0 && sliceIdx > 0 {
		figNum = sliceIdx + 1
	}
	if figNum < 1 {
		figNum = sliceIdx + 1
	}
	pageNum := fig.Page + 1
	if pageNum < 1 {
		pageNum = 1
	}
	return fmt.Sprintf("Figure %d on page %d", figNum, pageNum)
}

func formatFigureCaptionText(cap ConvertedCaption) string {
	label := cleanOCRProseText(strings.TrimSpace(cap.Label))
	text := cleanOCRProseText(strings.TrimSpace(cap.Text))
	switch {
	case label == "" && text == "":
		return ""
	case label == "":
		return text
	case text == "":
		return label
	default:
		if strings.HasPrefix(strings.ToLower(text), strings.ToLower(label)) {
			return text
		}
		return label + ": " + text
	}
}

// captionFigureGaps computes the vertical gap, horizontal gap, and whether the
// caption sits below the figure in top-left PDF point coordinates.
func captionFigureGaps(c ConvertedCaption, f ConvertedFigure) (vGap, hGap float64, below bool) {
	cTop, cBot := c.Y, c.Y+c.H
	fTop, fBot := f.Y, f.Y+f.H

	if cBot <= fTop {
		vGap = fTop - cBot
		below = false
	} else if cTop >= fBot {
		vGap = cTop - fBot
		below = true
	} else {
		vGap = 0
		below = cTop > fTop
	}

	if c.W > 0 && f.W > 0 {
		cLeft, cRight := c.X, c.X+c.W
		fLeft, fRight := f.X, f.X+f.W
		if cRight < fLeft {
			hGap = fLeft - cRight
		} else if fRight < cLeft {
			hGap = cLeft - fRight
		}
	}
	return vGap, hGap, below
}

// ===========================================================================
// OOXML DOCX Drawing Embedding Helpers (WordprocessingML + DrawingML)
// ===========================================================================

// docxMediaItem describes one embedded PNG figure packaged inside a DOCX
// archive under word/media/<FileName> and referenced from word/document.xml
// via RelID.
type docxMediaItem struct {
	RelID    string
	FileName string
	PNG      []byte
	WidthPt  float64
	HeightPt float64
	AltText  string
	Caption  string
}

// buildDOCXFigureParagraphXML emits a valid OOXML WordprocessingML paragraph
// containing an inline DrawingML picture referencing item.RelID, converting
// PDF points to EMUs (1 pt = 12700 EMU) and clamping display width to <= 468 pt
// (6.5 inches) while preserving aspect ratio. When item.Caption is non-empty,
// an italicized caption paragraph immediately follows.
func buildDOCXFigureParagraphXML(item docxMediaItem, docPrID int) string {
	if docPrID < 1 {
		docPrID = 1
	}

	cx, cy := computeDOCXFigureExtentEMU(item)

	name := strings.TrimSpace(item.FileName)
	if name != "" {
		name = path.Base(strings.ReplaceAll(name, `\`, `/`))
	}
	if name == "" || name == "." || name == "/" {
		name = fmt.Sprintf("Picture %d", docPrID)
	}

	descr := strings.TrimSpace(item.AltText)
	if descr == "" {
		descr = strings.TrimSpace(item.Caption)
	}
	if descr == "" {
		descr = name
	}

	caption := strings.TrimSpace(item.Caption)
	relID := strings.TrimSpace(item.RelID)

	var b strings.Builder
	b.Grow(1024 + len(caption)*2)

	b.WriteString("  <w:p><w:pPr>")
	if caption != "" {
		b.WriteString("<w:keepNext/>")
	}
	b.WriteString(`<w:jc w:val="center"/></w:pPr><w:r><w:drawing>`)
	b.WriteString(`<wp:inline distT="0" distB="0" distL="0" distR="0"`)
	b.WriteString(` xmlns:wp="` + docxNSWordprocessing + `"`)
	b.WriteString(` xmlns:r="` + docxNSRelationships + `">`)
	fmt.Fprintf(&b, `<wp:extent cx="%d" cy="%d"/>`, cx, cy)
	b.WriteString(`<wp:effectExtent l="0" t="0" r="0" b="0"/>`)
	fmt.Fprintf(&b, `<wp:docPr id="%d" name="`, docPrID)
	writeXMLEscaped(&b, name)
	b.WriteString(`" descr="`)
	writeXMLEscaped(&b, descr)
	b.WriteString(`"/>`)
	b.WriteString(`<wp:cNvGraphicFramePr><a:graphicFrameLocks xmlns:a="` + docxNSDrawingMain + `" noChangeAspect="1"/></wp:cNvGraphicFramePr>`)
	b.WriteString(`<a:graphic xmlns:a="` + docxNSDrawingMain + `">`)
	b.WriteString(`<a:graphicData uri="` + docxPictureURI + `">`)
	b.WriteString(`<pic:pic xmlns:pic="` + docxNSPicture + `">`)
	b.WriteString(`<pic:nvPicPr>`)
	fmt.Fprintf(&b, `<pic:cNvPr id="%d" name="`, docPrID)
	writeXMLEscaped(&b, name)
	b.WriteString(`" descr="`)
	writeXMLEscaped(&b, descr)
	b.WriteString(`"/>`)
	b.WriteString(`<pic:cNvPicPr><a:picLocks noChangeAspect="1"/></pic:cNvPicPr>`)
	b.WriteString(`</pic:nvPicPr>`)
	b.WriteString(`<pic:blipFill><a:blip r:embed="`)
	writeXMLEscaped(&b, relID)
	b.WriteString(`"/><a:stretch><a:fillRect/></a:stretch></pic:blipFill>`)
	b.WriteString(`<pic:spPr>`)
	fmt.Fprintf(&b, `<a:xfrm><a:off x="0" y="0"/><a:ext cx="%d" cy="%d"/></a:xfrm>`, cx, cy)
	b.WriteString(`<a:prstGeom prst="rect"><a:avLst/></a:prstGeom>`)
	b.WriteString(`</pic:spPr>`)
	b.WriteString(`</pic:pic>`)
	b.WriteString(`</a:graphicData>`)
	b.WriteString(`</a:graphic>`)
	b.WriteString(`</wp:inline>`)
	b.WriteString("</w:drawing></w:r></w:p>\n")

	if caption != "" {
		b.WriteString(`  <w:p><w:pPr><w:spacing w:before="40" w:after="120"/><w:jc w:val="center"/></w:pPr>`)
		b.WriteString(`<w:r><w:rPr><w:i/><w:iCs/><w:color w:val="595959"/><w:sz w:val="18"/><w:szCs w:val="18"/></w:rPr>`)
		lines := strings.Split(strings.ReplaceAll(caption, "\r\n", "\n"), "\n")
		for i, line := range lines {
			if i > 0 {
				b.WriteString("<w:br/>")
			}
			b.WriteString(`<w:t xml:space="preserve">`)
			writeXMLEscaped(&b, line)
			b.WriteString(`</w:t>`)
		}
		b.WriteString("</w:r></w:p>\n")
	}

	return b.String()
}

func computeDOCXFigureExtentEMU(item docxMediaItem) (cx, cy int64) {
	wPt := item.WidthPt
	hPt := item.HeightPt

	if (wPt <= 0 || hPt <= 0) && len(item.PNG) > 0 {
		if cfg, err := png.DecodeConfig(bytes.NewReader(item.PNG)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
			switch {
			case wPt <= 0 && hPt <= 0:
				wPt = float64(cfg.Width) * 72.0 / 96.0
				hPt = float64(cfg.Height) * 72.0 / 96.0
			case wPt <= 0:
				wPt = hPt * float64(cfg.Width) / float64(cfg.Height)
			case hPt <= 0:
				hPt = wPt * float64(cfg.Height) / float64(cfg.Width)
			}
		}
	}

	if wPt <= 0 && hPt <= 0 {
		wPt = docxDefaultFigureWidthPt
		hPt = docxDefaultFigureWidthPt * 0.75
	} else if wPt <= 0 {
		wPt = hPt
	} else if hPt <= 0 {
		hPt = wPt * 0.75
	}

	if wPt > docxMaxFigureWidthPt {
		scale := docxMaxFigureWidthPt / wPt
		wPt = docxMaxFigureWidthPt
		hPt *= scale
	}

	cx = int64(math.Round(wPt * docxEMUPerPt))
	cy = int64(math.Round(hPt * docxEMUPerPt))
	if cx < 1 {
		cx = 1
	}
	if cy < 1 {
		cy = 1
	}
	return cx, cy
}

// buildDOCXDocumentRelsXML emits word/_rels/document.xml.rels including the
// standard styles and numbering relationships plus an image relationship for
// every item in media.
func buildDOCXDocumentRelsXML(media []docxMediaItem) string {
	var b strings.Builder
	b.Grow(320 + len(media)*140)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` + "\n")
	b.WriteString(`  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>` + "\n")
	b.WriteString(`  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/numbering" Target="numbering.xml"/>` + "\n")
	for i, item := range media {
		relID := strings.TrimSpace(item.RelID)
		if relID == "" {
			relID = fmt.Sprintf("rId%d", i+3)
		}
		target := normalizeDOCXMediaTarget(item.FileName, i+1)
		b.WriteString(`  <Relationship Id="`)
		writeXMLEscaped(&b, relID)
		b.WriteString(`" Type="` + docxRelTypeImage + `" Target="`)
		writeXMLEscaped(&b, target)
		b.WriteString(`"/>` + "\n")
	}
	b.WriteString("</Relationships>\n")
	return b.String()
}

func normalizeDOCXMediaTarget(fileName string, fallbackNum int) string {
	t := strings.TrimSpace(strings.ReplaceAll(fileName, `\`, `/`))
	t = strings.TrimPrefix(t, "/")
	t = strings.TrimPrefix(t, "word/")
	if t == "" {
		return fmt.Sprintf("media/figure%d.png", fallbackNum)
	}
	if !strings.HasPrefix(t, "media/") {
		t = "media/" + t
	}
	return t
}

// buildDOCXContentTypesXML emits [Content_Types].xml for a DOCX package,
// adding `<Default Extension="png" ContentType="image/png"/>` whenever hasPNG
// is true.
func buildDOCXContentTypesXML(hasPNG bool) string {
	var b strings.Builder
	b.Grow(580)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` + "\n")
	b.WriteString(`  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` + "\n")
	b.WriteString(`  <Default Extension="xml" ContentType="application/xml"/>` + "\n")
	if hasPNG {
		b.WriteString(`  <Default Extension="png" ContentType="image/png"/>` + "\n")
	}
	b.WriteString(`  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>` + "\n")
	b.WriteString(`  <Override PartName="/word/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.styles+xml"/>` + "\n")
	b.WriteString(`  <Override PartName="/word/numbering.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.numbering+xml"/>` + "\n")
	b.WriteString("</Types>\n")
	return b.String()
}

// ===========================================================================
// HTML5 Embedded Figure & Clickable Footnote Link Helpers
// ===========================================================================

// renderHTMLFigureElement emits a standalone HTML5 <figure> element embedding
// fig.PNG as a base64 PNG data URI with alt, width, and height attributes and
// an optional <figcaption> when fig.Caption is non-empty.
func renderHTMLFigureElement(fig ConvertedFigure) string {
	if len(fig.PNG) == 0 {
		return ""
	}

	w, h := fig.PixelW, fig.PixelH
	if w <= 0 || h <= 0 {
		if cfg, err := png.DecodeConfig(bytes.NewReader(fig.PNG)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
			if w <= 0 {
				w = cfg.Width
			}
			if h <= 0 {
				h = cfg.Height
			}
		}
	}
	if w <= 0 && fig.W > 0 {
		w = int(math.Round(fig.W))
	}
	if h <= 0 && fig.H > 0 {
		h = int(math.Round(fig.H))
	}

	alt := strings.TrimSpace(fig.AltText)
	if alt == "" {
		alt = strings.TrimSpace(fig.Caption)
	}
	if alt == "" {
		alt = defaultFigureAltText(fig, fig.Index)
	}

	capText := strings.TrimSpace(fig.Caption)
	b64 := base64.StdEncoding.EncodeToString(fig.PNG)

	var b strings.Builder
	b.Grow(len(b64) + len(alt) + len(capText) + 128)
	b.WriteString(`<figure><img src="data:image/png;base64,`)
	b.WriteString(b64)
	b.WriteString(`" alt="`)
	b.WriteString(html.EscapeString(alt))
	b.WriteByte('"')
	if w > 0 {
		fmt.Fprintf(&b, ` width="%d"`, w)
	}
	if h > 0 {
		fmt.Fprintf(&b, ` height="%d"`, h)
	}
	b.WriteByte('>')
	if capText != "" {
		b.WriteString("<figcaption>")
		b.WriteString(html.EscapeString(capText))
		b.WriteString("</figcaption>")
	}
	b.WriteString("</figure>")
	return b.String()
}

// htmlFootnoteAnchorID formats a deterministic, valid XML xs:ID / NCName
// anchor/fragment ID linking a body footnote reference to its corresponding
// <aside> element across both HTML5 and EPUB 3 XHTML.
func htmlFootnoteAnchorID(pageNum int, marker string) string {
	m := strings.TrimSpace(marker)
	if m == "" {
		return ""
	}
	var cleaned strings.Builder
	cleaned.Grow(len(m) + 8)
	for _, r := range m {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-':
			cleaned.WriteRune(r)
		case unicode.IsSpace(r):
			cleaned.WriteByte('-')
		default:
			fmt.Fprintf(&cleaned, "_x%x_", r)
		}
	}
	return fmt.Sprintf("fn-p%d-%s", pageNum, cleaned.String())
}

// linkifyHTMLFootnoteMarkers transforms matching footnote references in
// already-escaped HTML text (Unicode superscript runs like ¹²³, bracketed
// references like [1], or trailing symbolic markers like */†/‡/§) into
// clickable `<a href="#fn-p<page>-<marker>" class="fn-ref"><sup><marker></sup></a>`
// links while preserving all HTML tags and leaving existing `<a ...>...</a>`
// elements untouched.
func linkifyHTMLFootnoteMarkers(escapedHTML string, footnotes []ConvertedFootnote, pageNum int) string {
	if escapedHTML == "" || len(footnotes) == 0 {
		return escapedHTML
	}

	markers := make(map[string]string, len(footnotes))
	for _, fn := range footnotes {
		m := strings.TrimSpace(fn.Marker)
		if m != "" {
			markers[m] = m
		}
	}
	if len(markers) == 0 {
		return escapedHTML
	}

	var out strings.Builder
	out.Grow(len(escapedHTML) + len(footnotes)*48)

	anchorDepth := 0
	hasPrecedingContent := false
	n := len(escapedHTML)
	i := 0

	for i < n {
		if escapedHTML[i] == '<' {
			tagEnd := findHTMLTagEnd(escapedHTML, i)
			if tagEnd < 0 {
				// Unterminated '<'; emit remainder as text if outside <a>.
				seg := escapedHTML[i:]
				if anchorDepth > 0 {
					out.WriteString(seg)
				} else {
					writeLinkifiedFootnoteSegment(&out, seg, hasPrecedingContent, markers, pageNum)
				}
				break
			}
			tag := escapedHTML[i : tagEnd+1]
			switch classifyAnchorTag(tag) {
			case 1:
				anchorDepth++
			case -1:
				if anchorDepth > 0 {
					anchorDepth--
				}
			}
			if isBlockBreakHTMLTag(tag) {
				hasPrecedingContent = false
			}
			out.WriteString(tag)
			i = tagEnd + 1
			continue
		}

		// Plain text segment up to next '<'.
		segStart := i
		for i < n && escapedHTML[i] != '<' {
			i++
		}
		seg := escapedHTML[segStart:i]
		if anchorDepth > 0 {
			out.WriteString(seg)
		} else {
			writeLinkifiedFootnoteSegment(&out, seg, hasPrecedingContent, markers, pageNum)
		}
		if strings.TrimSpace(seg) != "" {
			hasPrecedingContent = true
		}
	}

	return out.String()
}

// findHTMLTagEnd returns the index of the closing '>' for the HTML tag
// starting at start (where s[start] == '<'), honoring quoted attributes.
func findHTMLTagEnd(s string, start int) int {
	var quote byte
	for i := start + 1; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return i
		}
	}
	return -1
}

// classifyAnchorTag returns +1 for an opening <a>/<a ...> tag, -1 for a
// closing </a> tag, and 0 for all other tags (including <aside>, <abbr>, and
// self-closing <a/>).
func classifyAnchorTag(tag string) int {
	if len(tag) < 3 || tag[0] != '<' || tag[len(tag)-1] != '>' {
		return 0
	}
	inner := strings.TrimSpace(tag[1 : len(tag)-1])
	if inner == "" {
		return 0
	}
	if inner[0] == '/' {
		name := strings.TrimSpace(inner[1:])
		if strings.EqualFold(name, "a") {
			return -1
		}
		return 0
	}
	if strings.HasSuffix(inner, "/") {
		return 0
	}
	if inner[0] != 'a' && inner[0] != 'A' {
		return 0
	}
	if len(inner) == 1 {
		return 1
	}
	next := inner[1]
	if next == ' ' || next == '\t' || next == '\n' || next == '\r' || next == '/' {
		return 1
	}
	return 0
}

func isBlockBreakHTMLTag(tag string) bool {
	if len(tag) < 3 || tag[0] != '<' || tag[len(tag)-1] != '>' {
		return false
	}
	inner := strings.TrimSpace(tag[1 : len(tag)-1])
	if inner == "" {
		return false
	}
	if inner[0] == '/' {
		inner = strings.TrimSpace(inner[1:])
	}
	end := 0
	for end < len(inner) && ((inner[end] >= 'a' && inner[end] <= 'z') || (inner[end] >= 'A' && inner[end] <= 'Z') || (inner[end] >= '0' && inner[end] <= '9')) {
		end++
	}
	switch strings.ToLower(inner[:end]) {
	case "p", "div", "li", "ul", "ol", "td", "th", "tr", "br", "hr",
		"h1", "h2", "h3", "h4", "h5", "h6", "aside", "section",
		"article", "header", "footer", "blockquote", "figcaption":
		return true
	default:
		return false
	}
}

func writeFootnoteRefLink(out *strings.Builder, marker string, pageNum int) {
	id := htmlFootnoteAnchorID(pageNum, marker)
	out.WriteString(`<a href="#`)
	out.WriteString(html.EscapeString(id))
	out.WriteString(`" class="fn-ref"><sup>`)
	out.WriteString(html.EscapeString(marker))
	out.WriteString(`</sup></a>`)
}

func writeLinkifiedFootnoteSegment(out *strings.Builder, seg string, hasPrecedingContent bool, markers map[string]string, pageNum int) {
	runes := []rune(seg)
	n := len(runes)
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
			m := digits.String()
			if canon, found := markers[m]; found {
				writeFootnoteRefLink(out, canon, pageNum)
			} else {
				for k := i; k < j; k++ {
					out.WriteRune(runes[k])
				}
			}
			i = j
			continue
		}

		// 2. Bracketed numeric reference "[1]" or numeric citation list "[1, 2]".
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
				inner := strings.TrimSpace(string(runes[i+1 : closeIdx]))
				if linked, ok := matchBracketFootnoteTokens(inner, markers); ok {
					for idx, canon := range linked {
						if idx > 0 {
							out.WriteString(", ")
						}
						writeFootnoteRefLink(out, canon, pageNum)
					}
					i = closeIdx + 1
					continue
				}
			}
		}

		// 3. Trailing symbolic footnote marker (*, **, ***, †, ††, ‡, §).
		if isFootnoteSymbol(r) {
			j := i
			for j < n && runes[j] == r {
				j++
			}
			symRun := string(runes[i:j])
			if canon, found := markers[symRun]; found && isValidTrailingFootnoteSymbol(runes, i, j, r, hasPrecedingContent) {
				writeFootnoteRefLink(out, canon, pageNum)
				i = j
				continue
			}
			for k := i; k < j; k++ {
				out.WriteRune(runes[k])
			}
			i = j
			continue
		}

		out.WriteRune(r)
		i++
	}
}

func matchBracketFootnoteTokens(inner string, markers map[string]string) ([]string, bool) {
	if inner == "" {
		return nil, false
	}
	parts := strings.Split(inner, ",")
	matched := make([]string, 0, len(parts))
	for _, p := range parts {
		tok := strings.TrimSpace(p)
		if !isPositiveFootnoteNumber(tok, 999) {
			return nil, false
		}
		canon, ok := markers[tok]
		if !ok {
			return nil, false
		}
		matched = append(matched, canon)
	}
	return matched, len(matched) > 0
}

func isValidTrailingFootnoteSymbol(runes []rune, start, end int, sym rune, hasPrecedingContent bool) bool {
	// Skip leading bullet / footnote definition marker when nothing precedes it.
	if !hasPrecedingContent {
		onlySpaces := true
		for k := 0; k < start; k++ {
			if !unicode.IsSpace(runes[k]) {
				onlySpaces = false
				break
			}
		}
		if onlySpaces {
			return false
		}
	}

	// Trailing footnote symbols cannot be directly followed by a letter or
	// digit (avoids matching globs/wildcards like foo*bar or 2*x).
	hasNext := end < len(runes)
	nextIsSpace := false
	if hasNext {
		nr := runes[end]
		if unicode.IsLetter(nr) || unicode.IsDigit(nr) {
			return false
		}
		nextIsSpace = unicode.IsSpace(nr)
	}

	hasPrev := start > 0
	prevIsSpace := false
	if hasPrev {
		prevIsSpace = unicode.IsSpace(runes[start-1])
	}

	if sym == '*' {
		// Reject binary multiplication "a * b" (whitespace on both sides).
		if prevIsSpace && nextIsSpace {
			return false
		}
		// When preceded by whitespace (e.g. "Revenue *" vs "* * *"), only
		// accept if the preceding non-space token ends with a word/number/%)
		// and nothing alphanumeric follows.
		if prevIsSpace {
			p := start - 1
			for p >= 0 && unicode.IsSpace(runes[p]) {
				p--
			}
			if p >= 0 {
				pr := runes[p]
				if !unicode.IsLetter(pr) && !unicode.IsDigit(pr) && pr != ')' && pr != '%' && pr != ';' {
					return false
				}
			} else if !hasPrecedingContent {
				return false
			}
		}
	}

	return true
}

// renderHTMLFootnoteAside emits `<aside id="fn-p<page>-<marker>" class="footnote">...</aside>`
// containing the footnote marker and bodyHTML (falling back to escaped fn.Text
// when bodyHTML is empty).
func renderHTMLFootnoteAside(fn ConvertedFootnote, pageNum int, bodyHTML string) string {
	marker := strings.TrimSpace(fn.Marker)
	body := strings.TrimSpace(bodyHTML)
	if body == "" {
		body = html.EscapeString(cleanOCRProseText(strings.TrimSpace(fn.Text)))
	}

	var b strings.Builder
	b.Grow(len(body) + len(marker) + 64)
	b.WriteString("<aside")
	if id := htmlFootnoteAnchorID(pageNum, marker); id != "" {
		b.WriteString(` id="`)
		b.WriteString(html.EscapeString(id))
		b.WriteByte('"')
	}
	b.WriteString(` class="footnote">`)
	if marker != "" && !strings.HasPrefix(body, "<sup>") {
		b.WriteString("<sup>")
		b.WriteString(html.EscapeString(marker))
		b.WriteString("</sup>")
		if body != "" {
			b.WriteByte(' ')
		}
	}
	b.WriteString(body)
	b.WriteString("</aside>")
	return b.String()
}
