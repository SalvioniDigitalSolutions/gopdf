package gopdf

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ===========================================================================
// Shared Helpers (XML Safety, Artifact Detection, Page Numbering)
// ===========================================================================

// sanitizeXMLText removes invalid UTF-8 bytes and characters that are illegal
// in XML 1.0 (control bytes < 0x20 other than \t, \n, \r, plus U+FFFE and U+FFFF).
func sanitizeXMLText(s string) string {
	if s == "" {
		return ""
	}
	clean := utf8.ValidString(s)
	if clean {
		for _, r := range s {
			if !isValidXML10Rune(r) {
				clean = false
				break
			}
		}
		if clean {
			return s
		}
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if isValidXML10Rune(r) {
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

// maxTableSpanCells caps the total grid cells (nRows * nCols) allocated when
// materializing explicit TableCellSpan grids across DOCX, XLSX, and HTML/EPUB.
const maxTableSpanCells = 1_000_000

func isValidXML10Rune(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

func writeXMLEscaped(b *strings.Builder, s string) {
	s = sanitizeXMLText(s)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			b.WriteByte(s[i])
		}
	}
}

func xmlEscapedString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	writeXMLEscaped(&b, s)
	return b.String()
}

func writeZipStringEntry(zw *zip.Writer, name, content string) error {
	fw, err := zw.Create(name)
	if err != nil {
		return fmt.Errorf("gopdf: creating zip entry %s: %w", name, err)
	}
	if _, err := io.WriteString(fw, content); err != nil {
		return fmt.Errorf("gopdf: writing zip entry %s: %w", name, err)
	}
	return nil
}

func isOfficeSkippedBlock(pIdx, bIdx int, b ConvertedBlock, hf map[int]map[int]string) bool {
	switch b.Role {
	case "Artifact", "Header", "Footer":
		return true
	}
	if hf != nil && hf[pIdx] != nil && hf[pIdx][bIdx] != "" {
		return true
	}
	return false
}

func officeDisplayPageNum(pg PageConvertReport, pIdx int) int {
	if pg.Page == 0 && pIdx > 0 {
		return pIdx + 1
	}
	return pg.Page + 1
}

func officeReportPageIndex(pg PageConvertReport, pIdx int) int {
	if pg.Page == 0 && pIdx > 0 {
		return pIdx
	}
	return pg.Page
}

// ===========================================================================
// 1. Pure-Go Native OOXML DOCX Exporter
// ===========================================================================

// DOCX serializes the converted report as a valid Office Open XML (.docx)
// document using only the Go standard library.
func (r *ScanConvertReport) DOCX() ([]byte, error) {
	var buf bytes.Buffer
	if err := r.WriteDOCX(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteDOCX writes a valid Office Open XML (.docx) archive representing the
// converted report to w. It maps H1-H3 headings to Heading1-Heading3 styles,
// LI blocks to Word bullet/numbered lists, paragraphs with cleanOCRProseText
// normalization, structured tables with <w:tblHeader/>, <w:gridSpan>, and
// <w:vMerge>, skips running headers/footers and Artifact blocks, inserts page
// breaks between pages, and appends a structured Key-Values table when present.
func (r *ScanConvertReport) WriteDOCX(w io.Writer) error {
	if w == nil {
		return errors.New("gopdf: nil writer")
	}

	docXML, media, hyperlinks, footnotes := buildDOCXDocumentXMLFull(r)
	hasFootnotes := len(footnotes) > 0
	zw := zip.NewWriter(w)

	if err := writeZipStringEntry(zw, "[Content_Types].xml", buildDOCXContentTypesXMLFull(media, hasFootnotes)); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipStringEntry(zw, "_rels/.rels", docxRootRelsXML); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipStringEntry(zw, "word/_rels/document.xml.rels", buildDOCXDocumentRelsXMLFull(media, hyperlinks, hasFootnotes)); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipStringEntry(zw, "word/styles.xml", docxStylesXML); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipStringEntry(zw, "word/numbering.xml", docxNumberingXML); err != nil {
		_ = zw.Close()
		return err
	}
	if hasFootnotes {
		if err := writeZipStringEntry(zw, "word/footnotes.xml", buildDOCXFootnotesXML(footnotes)); err != nil {
			_ = zw.Close()
			return err
		}
	}
	for _, m := range media {
		ew, err := zw.Create("word/media/" + m.FileName)
		if err != nil {
			_ = zw.Close()
			return err
		}
		if _, err := ew.Write(m.PNG); err != nil {
			_ = zw.Close()
			return err
		}
	}
	if err := writeZipStringEntry(zw, "word/document.xml", docXML); err != nil {
		_ = zw.Close()
		return err
	}

	if err := zw.Close(); err != nil {
		return fmt.Errorf("gopdf: closing docx archive: %w", err)
	}
	return nil
}

const docxContentTypesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
  <Default Extension="xml" ContentType="application/xml"/>
  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>
  <Override PartName="/word/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.styles+xml"/>
  <Override PartName="/word/numbering.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.numbering+xml"/>
</Types>
`

const docxRootRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/>
</Relationships>
`

const docxDocumentRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/numbering" Target="numbering.xml"/>
</Relationships>
`

const docxStylesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:docDefaults>
    <w:rPrDefault>
      <w:rPr>
        <w:rFonts w:ascii="Calibri" w:hAnsi="Calibri" w:cs="Calibri"/>
        <w:sz w:val="22"/>
        <w:szCs w:val="22"/>
      </w:rPr>
    </w:rPrDefault>
    <w:pPrDefault>
      <w:pPr>
        <w:spacing w:after="120" w:line="276" w:lineRule="auto"/>
      </w:pPr>
    </w:pPrDefault>
  </w:docDefaults>
  <w:style w:type="paragraph" w:default="1" w:styleId="Normal">
    <w:name w:val="Normal"/>
    <w:qFormat/>
  </w:style>
  <w:style w:type="paragraph" w:styleId="Heading1">
    <w:name w:val="heading 1"/>
    <w:basedOn w:val="Normal"/>
    <w:next w:val="Normal"/>
    <w:qFormat/>
    <w:pPr>
      <w:keepNext/>
      <w:spacing w:before="240" w:after="120"/>
      <w:outlineLvl w:val="0"/>
    </w:pPr>
    <w:rPr>
      <w:b/>
      <w:color w:val="1F3864"/>
      <w:sz w:val="32"/>
      <w:szCs w:val="32"/>
    </w:rPr>
  </w:style>
  <w:style w:type="paragraph" w:styleId="Heading2">
    <w:name w:val="heading 2"/>
    <w:basedOn w:val="Normal"/>
    <w:next w:val="Normal"/>
    <w:qFormat/>
    <w:pPr>
      <w:keepNext/>
      <w:spacing w:before="200" w:after="80"/>
      <w:outlineLvl w:val="1"/>
    </w:pPr>
    <w:rPr>
      <w:b/>
      <w:color w:val="2F5496"/>
      <w:sz w:val="26"/>
      <w:szCs w:val="26"/>
    </w:rPr>
  </w:style>
  <w:style w:type="paragraph" w:styleId="Heading3">
    <w:name w:val="heading 3"/>
    <w:basedOn w:val="Normal"/>
    <w:next w:val="Normal"/>
    <w:qFormat/>
    <w:pPr>
      <w:keepNext/>
      <w:spacing w:before="160" w:after="60"/>
      <w:outlineLvl w:val="2"/>
    </w:pPr>
    <w:rPr>
      <w:b/>
      <w:color w:val="1F4E79"/>
      <w:sz w:val="24"/>
      <w:szCs w:val="24"/>
    </w:rPr>
  </w:style>
  <w:style w:type="paragraph" w:styleId="ListParagraph">
    <w:name w:val="List Paragraph"/>
    <w:basedOn w:val="Normal"/>
    <w:qFormat/>
    <w:pPr>
      <w:ind w:left="720" w:hanging="360"/>
      <w:spacing w:after="60"/>
    </w:pPr>
  </w:style>
  <w:style w:type="table" w:styleId="TableGrid">
    <w:name w:val="Table Grid"/>
    <w:tblPr>
      <w:tblBorders>
        <w:top w:val="single" w:sz="4" w:space="0" w:color="BFBFBF"/>
        <w:left w:val="single" w:sz="4" w:space="0" w:color="BFBFBF"/>
        <w:bottom w:val="single" w:sz="4" w:space="0" w:color="BFBFBF"/>
        <w:right w:val="single" w:sz="4" w:space="0" w:color="BFBFBF"/>
        <w:insideH w:val="single" w:sz="4" w:space="0" w:color="D9D9D9"/>
        <w:insideV w:val="single" w:sz="4" w:space="0" w:color="D9D9D9"/>
      </w:tblBorders>
    </w:tblPr>
  </w:style>
</w:styles>
`

const docxNumberingXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:numbering xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:abstractNum w:abstractNumId="0">
    <w:multiLevelType w:val="hybridMultilevel"/>
    <w:lvl w:ilvl="0">
      <w:start w:val="1"/>
      <w:numFmt w:val="bullet"/>
      <w:lvlText w:val="•"/>
      <w:lvlJc w:val="left"/>
      <w:pPr>
        <w:ind w:left="720" w:hanging="360"/>
      </w:pPr>
    </w:lvl>
  </w:abstractNum>
  <w:abstractNum w:abstractNumId="1">
    <w:multiLevelType w:val="hybridMultilevel"/>
    <w:lvl w:ilvl="0">
      <w:start w:val="1"/>
      <w:numFmt w:val="decimal"/>
      <w:lvlText w:val="%1."/>
      <w:lvlJc w:val="left"/>
      <w:pPr>
        <w:ind w:left="720" w:hanging="360"/>
      </w:pPr>
    </w:lvl>
  </w:abstractNum>
  <w:num w:numId="1">
    <w:abstractNumId w:val="0"/>
  </w:num>
  <w:num w:numId="2">
    <w:abstractNumId w:val="1"/>
  </w:num>
</w:numbering>
`

func buildDOCXDocumentXML(r *ScanConvertReport) string {
	xmlStr, _ := buildDOCXDocumentXMLWithMedia(r)
	return xmlStr
}

func buildDOCXDocumentXMLWithMedia(r *ScanConvertReport) (string, []docxMediaItem) {
	xmlStr, media, _, _ := buildDOCXDocumentXMLFull(r)
	return xmlStr, media
}

func buildDOCXDocumentXMLFull(r *ScanConvertReport) (string, []docxMediaItem, []docxHyperlinkRel, []docxFootnoteItem) {
	var body strings.Builder
	var media []docxMediaItem
	var hyperlinks []docxHyperlinkRel
	var footnotes []docxFootnoteItem
	nextRelNum := 4 // rId1 = styles.xml, rId2 = numbering.xml, rId3 reserved for footnotes.xml when present
	nextDocPrID := 1
	nextFootnoteID := 1
	emittedAnyPage := false

	type kvRow struct {
		page int
		kv   ConvertedKeyValue
	}
	var allKVs []kvRow

	if r != nil && len(r.Pages) > 0 {
		hf := detectRunningHeaderFooterFromReports(r.Pages)

		for pIdx, pg := range r.Pages {
			pageNum := officeDisplayPageNum(pg, pIdx)
			for _, kv := range pg.KeyValues {
				if strings.TrimSpace(kv.Key) == "" && strings.TrimSpace(kv.Value) == "" {
					continue
				}
				allKVs = append(allKVs, kvRow{page: pageNum, kv: kv})
			}

			var pageBuf strings.Builder
			emittedTbl := make([]bool, len(pg.TablesDetail))

			// Register page footnotes into native word/footnotes.xml and build
			// marker -> footnote ID map for inline <w:footnoteReference> links.
			fnRefMap := make(map[string]int, len(pg.Footnotes))
			fnBlockSet := make(map[int]bool, len(pg.Footnotes))
			for _, fn := range pg.Footnotes {
				marker := strings.TrimSpace(fn.Marker)
				fnText := cleanOCRProseText(strings.TrimSpace(fn.Text))
				if marker == "" || fnText == "" {
					continue
				}
				id := nextFootnoteID
				nextFootnoteID++
				footnotes = append(footnotes, docxFootnoteItem{
					ID:    id,
					Label: marker,
					Text:  fnText,
				})
				if _, exists := fnRefMap[marker]; !exists {
					fnRefMap[marker] = id
				}
				if fn.BlockIndex >= 0 {
					fnBlockSet[fn.BlockIndex] = true
				}
			}

			tblOrder := make([]int, len(pg.TablesDetail))
			for k := range pg.TablesDetail {
				tblOrder[k] = k
			}
			sort.SliceStable(tblOrder, func(a, b int) bool {
				return pg.TablesDetail[tblOrder[a]].Y < pg.TablesDetail[tblOrder[b]].Y
			})

			emitTable := func(tIdx int) {
				if tIdx < 0 || tIdx >= len(pg.TablesDetail) || emittedTbl[tIdx] {
					return
				}
				emittedTbl[tIdx] = true
				writeDOCXTable(&pageBuf, pg.TablesDetail[tIdx])
			}

			matchTableForBlock := func(b ConvertedBlock) int {
				cx := b.X + b.W*0.5
				cy := b.Y + b.H*0.5
				for _, tIdx := range tblOrder {
					tb := pg.TablesDetail[tIdx]
					if tb.W > 0 && tb.H > 0 {
						if cx >= tb.X-6 && cx <= tb.X+tb.W+6 && cy >= tb.Y-6 && cy <= tb.Y+tb.H+6 {
							return tIdx
						}
					}
				}
				for _, tIdx := range tblOrder {
					if !emittedTbl[tIdx] {
						return tIdx
					}
				}
				return -1
			}

			linkedFigCapBlock := make(map[int]bool)
			for _, cp := range pg.Captions {
				if cp.Kind == "figure" && cp.TargetIndex >= 0 && cp.TargetIndex < len(pg.FiguresDetail) &&
					len(pg.FiguresDetail[cp.TargetIndex].PNG) > 0 &&
					strings.TrimSpace(pg.FiguresDetail[cp.TargetIndex].Caption) != "" {
					linkedFigCapBlock[cp.BlockIndex] = true
				}
			}

			for bIdx, b := range pg.Blocks {
				if isOfficeSkippedBlock(pIdx, bIdx, b, hf) || linkedFigCapBlock[bIdx] {
					continue
				}
				if fnBlockSet[bIdx] {
					// Footnote body already emitted into native word/footnotes.xml.
					continue
				}
				if len(pg.TablesDetail) > 0 && (b.InTable || b.Role == "TH" || b.Role == "TD") {
					if tIdx := matchTableForBlock(b); tIdx >= 0 {
						emitTable(tIdx)
					}
					continue
				}
				if b.Y > 0 {
					for _, tIdx := range tblOrder {
						if emittedTbl[tIdx] {
							continue
						}
						tb := pg.TablesDetail[tIdx]
						if (tb.Y > 0 || tb.H > 0) && tb.Y+tb.H*0.5 < b.Y {
							emitTable(tIdx)
						}
					}
				}

				txt := cleanOCRProseText(strings.TrimSpace(b.Text))
				if txt == "" {
					continue
				}

				runStyle := docxRunStyle{
					Bold:       b.Bold,
					Italic:     b.Italic,
					Underline:  b.Underline,
					Strike:     b.Strike,
					ColorHex:   b.ColorHex,
					FontSizePt: b.FontSize,
				}
				switch b.Role {
				case "H1":
					runStyle.Bold = false // Heading1 style already bold
					writeRichDOCXParagraph(&pageBuf, "Heading1", b.Align, 0, txt, runStyle, &hyperlinks, &nextRelNum, fnRefMap)
				case "H2":
					runStyle.Bold = false // Heading2 style already bold
					writeRichDOCXParagraph(&pageBuf, "Heading2", b.Align, 0, txt, runStyle, &hyperlinks, &nextRelNum, fnRefMap)
				case "H3", "H4", "H5", "H6":
					runStyle.Bold = false
					writeRichDOCXParagraph(&pageBuf, "Heading3", b.Align, 0, txt, runStyle, &hyperlinks, &nextRelNum, fnRefMap)
				case "LI":
					numID := 1 // bullet list default
					itemTxt := txt
					if marker, isBullet, ok := hasListItemPrefix(txt); ok {
						if !isBullet {
							numID = 2 // ordered decimal list
						}
						if rest := strings.TrimSpace(strings.TrimPrefix(txt, marker)); rest != "" {
							itemTxt = rest
						}
					}
					writeRichDOCXParagraph(&pageBuf, "ListParagraph", b.Align, numID, itemTxt, runStyle, &hyperlinks, &nextRelNum, fnRefMap)
				default:
					writeRichDOCXParagraph(&pageBuf, "", b.Align, 0, txt, runStyle, &hyperlinks, &nextRelNum, fnRefMap)
				}
			}

			for _, tIdx := range tblOrder {
				if !emittedTbl[tIdx] {
					emitTable(tIdx)
				}
			}

			// Embed any cropped visual figures with PNG payloads on this page.
			for _, fig := range pg.FiguresDetail {
				if len(fig.PNG) == 0 {
					continue
				}
				relID := fmt.Sprintf("rId%d", nextRelNum)
				nextRelNum++
				item := docxMediaItem{
					RelID:    relID,
					FileName: fmt.Sprintf("image%d.png", len(media)+1),
					PNG:      fig.PNG,
					WidthPt:  fig.W,
					HeightPt: fig.H,
					AltText:  fig.AltText,
					Caption:  fig.Caption,
				}
				media = append(media, item)
				pageBuf.WriteString(buildDOCXFigureParagraphXML(item, nextDocPrID))
				nextDocPrID++
			}

			if pageBuf.Len() > 0 {
				if emittedAnyPage {
					body.WriteString(`  <w:p><w:r><w:br w:type="page"/></w:r></w:p>` + "\n")
				}
				body.WriteString(pageBuf.String())
				emittedAnyPage = true
			}
		}

		// Append a structured Key-Values summary table when any KeyValues exist.
		if len(allKVs) > 0 {
			if emittedAnyPage {
				body.WriteString(`  <w:p><w:r><w:br w:type="page"/></w:r></w:p>` + "\n")
			}
			writeDOCXParagraph(&body, "Heading2", "", 0, "Extracted Key-Value Fields", false)
			kvRows := make([][]string, 0, len(allKVs)+1)
			kvRows = append(kvRows, []string{"Page", "Key", "Value", "Confidence"})
			for _, item := range allKVs {
				confStr := ""
				if item.kv.Confidence > 0 {
					confStr = fmt.Sprintf("%.2f", item.kv.Confidence)
				}
				kvRows = append(kvRows, []string{
					strconv.Itoa(item.page),
					cleanOCRProseText(strings.TrimSpace(item.kv.Key)),
					cleanOCRProseText(strings.TrimSpace(item.kv.Value)),
					confStr,
				})
			}
			writeDOCXTable(&body, ConvertedTable{
				NumRows: len(kvRows),
				NumCols: 4,
				Rows:    kvRows,
			})
			emittedAnyPage = true
		}

		// Append decoded Barcodes / QR codes table when present on any page.
		type pageBC struct {
			page int
			bc   ConvertedBarcode
		}
		var allBCs []pageBC
		for pIdx, pg := range r.Pages {
			pNum := officeDisplayPageNum(pg, pIdx)
			for _, bc := range pg.Barcodes {
				allBCs = append(allBCs, pageBC{page: pNum, bc: bc})
			}
		}
		if len(allBCs) > 0 {
			writeDOCXParagraph(&body, "Heading2", "", 0, "Extracted Barcodes & QR Codes", false)
			bcRows := make([][]string, 0, len(allBCs)+1)
			bcRows = append(bcRows, []string{"Page", "Format", "Value"})
			for _, item := range allBCs {
				bcRows = append(bcRows, []string{
					strconv.Itoa(item.page),
					item.bc.Format,
					item.bc.Value,
				})
			}
			writeDOCXTable(&body, ConvertedTable{
				NumRows: len(bcRows),
				NumCols: 3,
				Rows:    bcRows,
			})
			emittedAnyPage = true
		}
	}

	if !emittedAnyPage {
		body.WriteString("  <w:p/>\n")
	}

	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	doc.WriteString(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` + "\n")
	doc.WriteString("<w:body>\n")
	doc.WriteString(body.String())
	doc.WriteString(`  <w:sectPr><w:pgSz w:w="12240" w:h="15840"/><w:pgMar w:top="1440" w:right="1440" w:bottom="1440" w:left="1440" w:header="720" w:footer="720" w:gutter="0"/></w:sectPr>` + "\n")
	doc.WriteString("</w:body>\n</w:document>\n")
	return doc.String(), media, hyperlinks, footnotes
}

func writeDOCXParagraph(b *strings.Builder, styleID, align string, numID int, text string, bold bool) {
	b.WriteString("  <w:p>")
	hasPPr := styleID != "" || numID > 0 || align == "center" || align == "right"
	if hasPPr {
		b.WriteString("<w:pPr>")
		if styleID != "" {
			b.WriteString(`<w:pStyle w:val="`)
			b.WriteString(styleID)
			b.WriteString(`"/>`)
		}
		if numID > 0 {
			fmt.Fprintf(b, `<w:numPr><w:ilvl w:val="0"/><w:numId w:val="%d"/></w:numPr>`, numID)
		}
		switch align {
		case "center":
			b.WriteString(`<w:jc w:val="center"/>`)
		case "right":
			b.WriteString(`<w:jc w:val="right"/>`)
		}
		b.WriteString("</w:pPr>")
	}
	writeDOCXRunText(b, text, bold)
	b.WriteString("</w:p>\n")
}

func writeDOCXRunText(b *strings.Builder, text string, bold bool) {
	if text == "" {
		return
	}
	b.WriteString("<w:r>")
	if bold {
		b.WriteString("<w:rPr><w:b/></w:rPr>")
	}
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

// docxCellPlan represents a single grid slot when laying out an OOXML <w:tbl>.
type docxCellPlan struct {
	skip        bool // covered horizontally by a preceding cell's gridSpan
	vMergeState int  // 0 = none, 1 = restart, 2 = continue
	colSpan     int
	text        string
	isHeader    bool
}

func writeDOCXTable(b *strings.Builder, tb ConvertedTable) {
	nRows, nCols, grid, headerRows := planDOCXTableGrid(tb)
	if nRows == 0 || nCols == 0 {
		return
	}

	const totalWidthDxa = 9360
	colWidths := computeDOCXColWidths(tb, nCols, totalWidthDxa)

	b.WriteString("  <w:tbl>\n")
	b.WriteString("    <w:tblPr>")
	b.WriteString(`<w:tblStyle w:val="TableGrid"/>`)
	fmt.Fprintf(b, `<w:tblW w:w="%d" w:type="dxa"/>`, totalWidthDxa)
	b.WriteString(`<w:tblBorders>`)
	b.WriteString(`<w:top w:val="single" w:sz="4" w:space="0" w:color="BFBFBF"/>`)
	b.WriteString(`<w:left w:val="single" w:sz="4" w:space="0" w:color="BFBFBF"/>`)
	b.WriteString(`<w:bottom w:val="single" w:sz="4" w:space="0" w:color="BFBFBF"/>`)
	b.WriteString(`<w:right w:val="single" w:sz="4" w:space="0" w:color="BFBFBF"/>`)
	b.WriteString(`<w:insideH w:val="single" w:sz="4" w:space="0" w:color="D9D9D9"/>`)
	b.WriteString(`<w:insideV w:val="single" w:sz="4" w:space="0" w:color="D9D9D9"/>`)
	b.WriteString(`</w:tblBorders>`)
	b.WriteString(`<w:tblCellMar><w:top w:w="60" w:type="dxa"/><w:left w:w="100" w:type="dxa"/><w:bottom w:w="60" w:type="dxa"/><w:right w:w="100" w:type="dxa"/></w:tblCellMar>`)
	b.WriteString("</w:tblPr>\n")

	b.WriteString("    <w:tblGrid>")
	for _, cw := range colWidths {
		fmt.Fprintf(b, `<w:gridCol w:w="%d"/>`, cw)
	}
	b.WriteString("</w:tblGrid>\n")

	for r := 0; r < nRows; r++ {
		b.WriteString("    <w:tr>")
		if headerRows[r] {
			b.WriteString("<w:trPr><w:tblHeader/></w:trPr>")
		}
		for c := 0; c < nCols; c++ {
			cell := grid[r][c]
			if cell.skip {
				continue
			}
			span := max(1, cell.colSpan)
			cellW := 0
			for dc := 0; dc < span && c+dc < nCols; dc++ {
				cellW += colWidths[c+dc]
			}
			b.WriteString("<w:tc><w:tcPr>")
			fmt.Fprintf(b, `<w:tcW w:w="%d" w:type="dxa"/>`, cellW)
			if span > 1 {
				fmt.Fprintf(b, `<w:gridSpan w:val="%d"/>`, span)
			}
			switch cell.vMergeState {
			case 1:
				b.WriteString(`<w:vMerge w:val="restart"/>`)
			case 2:
				b.WriteString(`<w:vMerge/>`)
			}
			if cell.isHeader || headerRows[r] {
				b.WriteString(`<w:shd w:val="clear" w:color="auto" w:fill="F2F4F8"/>`)
			}
			b.WriteString("</w:tcPr>")

			if cell.vMergeState == 2 || cell.text == "" {
				b.WriteString("<w:p/>")
			} else {
				b.WriteString("<w:p>")
				writeDOCXRunText(b, cell.text, cell.isHeader || headerRows[r])
				b.WriteString("</w:p>")
			}
			b.WriteString("</w:tc>")
		}
		b.WriteString("</w:tr>\n")
	}

	b.WriteString("  </w:tbl>\n")
}

func computeDOCXColWidths(tb ConvertedTable, nCols, totalDxa int) []int {
	widths := make([]int, nCols)
	if len(tb.ColBounds) == nCols {
		sumPt := 0.0
		colPts := make([]float64, nCols)
		for i, cb := range tb.ColBounds {
			w := cb[1] - cb[0]
			if w > 0 {
				colPts[i] = w
				sumPt += w
			}
		}
		if sumPt > 0 {
			used := 0
			for i := 0; i < nCols; i++ {
				if i == nCols-1 {
					widths[i] = max(360, totalDxa-used)
				} else {
					w := int(math.Round(colPts[i] / sumPt * float64(totalDxa)))
					if w < 360 {
						w = 360
					}
					widths[i] = w
					used += w
				}
			}
			return widths
		}
	}
	base := totalDxa / nCols
	rem := totalDxa - base*nCols
	for i := 0; i < nCols; i++ {
		widths[i] = base
		if i < rem {
			widths[i]++
		}
	}
	return widths
}

func planDOCXTableGrid(tb ConvertedTable) (nRows, nCols int, grid [][]docxCellPlan, headerRows []bool) {
	if len(tb.Spans) > 0 {
		for _, s := range tb.Spans {
			if s.Row < 0 || s.Col < 0 || s.Row > maxTableSpanCells || s.Col > maxTableSpanCells {
				continue
			}
			rs := max(1, s.RowSpan)
			cs := max(1, s.ColSpan)
			if rs > maxTableSpanCells || cs > maxTableSpanCells {
				continue
			}
			if endR := s.Row + rs; endR > nRows {
				nRows = endR
			}
			if endC := s.Col + cs; endC > nCols {
				nCols = endC
			}
		}
		if len(tb.Rows) > nRows {
			nRows = len(tb.Rows)
		}
		if ec := effectiveTableCols(tb); ec > nCols {
			nCols = ec
		}
		if nRows <= 0 || nCols <= 0 || nRows > maxTableSpanCells || nCols > maxTableSpanCells || nRows > maxTableSpanCells/nCols {
			return 0, 0, nil, nil
		}

		grid = make([][]docxCellPlan, nRows)
		for r := range grid {
			grid[r] = make([]docxCellPlan, nCols)
			for c := range grid[r] {
				grid[r][c].colSpan = 1
			}
		}
		assigned := make([][]bool, nRows)
		for r := range assigned {
			assigned[r] = make([]bool, nCols)
		}

		spans := make([]TableCellSpan, len(tb.Spans))
		copy(spans, tb.Spans)
		sort.SliceStable(spans, func(i, j int) bool {
			if spans[i].Row != spans[j].Row {
				return spans[i].Row < spans[j].Row
			}
			return spans[i].Col < spans[j].Col
		})

		anyExplicitHeader := false
		for _, s := range spans {
			if s.Row < 0 || s.Col < 0 || s.Row >= nRows || s.Col >= nCols {
				continue
			}
			if assigned[s.Row][s.Col] {
				continue
			}
			rs := max(1, s.RowSpan)
			cs := max(1, s.ColSpan)
			if s.Row+rs > nRows {
				rs = nRows - s.Row
			}
			if s.Col+cs > nCols {
				cs = nCols - s.Col
			}
			// Trim span if it would collide with an already assigned cell.
			for dc := 1; dc < cs; dc++ {
				if assigned[s.Row][s.Col+dc] {
					cs = dc
					break
				}
			}
			for dr := 1; dr < rs; dr++ {
				collision := false
				for dc := 0; dc < cs; dc++ {
					if assigned[s.Row+dr][s.Col+dc] {
						collision = true
						break
					}
				}
				if collision {
					rs = dr
					break
				}
			}

			if s.IsHeader {
				anyExplicitHeader = true
			}
			txt := cleanOCRProseText(strings.TrimSpace(s.Text))
			for dr := 0; dr < rs; dr++ {
				rr := s.Row + dr
				for dc := 0; dc < cs; dc++ {
					cc := s.Col + dc
					assigned[rr][cc] = true
					if dc > 0 {
						grid[rr][cc].skip = true
						continue
					}
					grid[rr][cc].colSpan = cs
					grid[rr][cc].isHeader = s.IsHeader
					if rs > 1 {
						if dr == 0 {
							grid[rr][cc].vMergeState = 1
							grid[rr][cc].text = txt
						} else {
							grid[rr][cc].vMergeState = 2
						}
					} else {
						grid[rr][cc].text = txt
					}
				}
			}
		}

		// Fill any uncovered cells from tb.Rows defensively.
		for r := 0; r < nRows; r++ {
			for c := 0; c < nCols; c++ {
				if !assigned[r][c] && r < len(tb.Rows) && c < len(tb.Rows[r]) {
					grid[r][c].text = cleanOCRProseText(strings.TrimSpace(tb.Rows[r][c]))
				}
			}
		}

		headerRows = make([]bool, nRows)
		if anyExplicitHeader {
			for r := 0; r < nRows; r++ {
				hasNonSkip := false
				allHdr := true
				for c := 0; c < nCols; c++ {
					if grid[r][c].skip {
						continue
					}
					hasNonSkip = true
					if !grid[r][c].isHeader {
						allHdr = false
						break
					}
				}
				if hasNonSkip && allHdr {
					headerRows[r] = true
				} else if r == 0 {
					// If row 0 has at least one explicit header cell, mark row 0 as tblHeader.
					for c := 0; c < nCols; c++ {
						if !grid[0][c].skip && grid[0][c].isHeader {
							headerRows[0] = true
							break
						}
					}
					if !headerRows[0] {
						break
					}
				} else {
					break
				}
			}
		} else if nRows > 0 {
			headerRows[0] = true
		}
		return nRows, nCols, grid, headerRows
	}

	// Plain Rows-based table (no explicit spans).
	nRows = len(tb.Rows)
	nCols = effectiveTableCols(tb)
	if nRows <= 0 || nCols <= 0 || nRows > maxTableSpanCells || nCols > maxTableSpanCells || nRows > maxTableSpanCells/nCols {
		return 0, 0, nil, nil
	}
	grid = make([][]docxCellPlan, nRows)
	headerRows = make([]bool, nRows)
	headerRows[0] = true
	for r := 0; r < nRows; r++ {
		grid[r] = make([]docxCellPlan, nCols)
		for c := 0; c < nCols; c++ {
			txt := ""
			if c < len(tb.Rows[r]) {
				txt = cleanOCRProseText(strings.TrimSpace(tb.Rows[r][c]))
			}
			grid[r][c] = docxCellPlan{
				colSpan:  1,
				text:     txt,
				isHeader: r == 0,
			}
		}
	}
	return nRows, nCols, grid, headerRows
}

// ===========================================================================
// 2. Pure-Go Multi-Sheet OOXML XLSX Workbook Exporter
// ===========================================================================

// XLSX serializes the converted report as a valid multi-sheet Office Open XML
// (.xlsx) spreadsheet workbook using only the Go standard library.
func (r *ScanConvertReport) XLSX() ([]byte, error) {
	var buf bytes.Buffer
	if err := r.WriteXLSX(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteXLSX writes a valid multi-sheet Office Open XML (.xlsx) workbook to w.
// Sheet 1 ("Summary") contains document statistics and all extracted KeyValues
// across pages. Subsequent sheets contain one worksheet per logical table,
// automatically stitching cross-page MergedTables into a single combined
// worksheet and emitting all remaining non-merged TablesDetail tables.
func (r *ScanConvertReport) WriteXLSX(w io.Writer) error {
	if w == nil {
		return errors.New("gopdf: nil writer")
	}

	sst := newXLSXSharedStrings()
	usedNames := make(map[string]bool)

	type builtSheet struct {
		name string
		xml  string
	}
	var sheets []builtSheet

	// Sheet 1: Summary (document stats + all KeyValues across pages).
	summaryName := sanitizeExcelSheetName("Summary", usedNames)
	sheets = append(sheets, builtSheet{
		name: summaryName,
		xml:  buildXLSXSummarySheetXML(r, sst),
	})

	// Subsequent sheets: one worksheet per logical table (merged + non-merged).
	tableSpecs := collectXLSXTables(r)
	for _, spec := range tableSpecs {
		sheetName := sanitizeExcelSheetName(spec.name, usedNames)
		sheetXML := buildXLSXTableSheetXML(spec, sst)
		sheets = append(sheets, builtSheet{
			name: sheetName,
			xml:  sheetXML,
		})
	}

	names := make([]string, len(sheets))
	for i, s := range sheets {
		names[i] = s.name
	}

	zw := zip.NewWriter(w)

	if err := writeZipStringEntry(zw, "[Content_Types].xml", buildXLSXContentTypesXML(len(sheets))); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipStringEntry(zw, "_rels/.rels", xlsxRootRelsXML); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipStringEntry(zw, "xl/workbook.xml", buildXLSXWorkbookXML(names)); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipStringEntry(zw, "xl/_rels/workbook.xml.rels", buildXLSXWorkbookRelsXML(len(sheets))); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipStringEntry(zw, "xl/styles.xml", xlsxStylesXML); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipStringEntry(zw, "xl/sharedStrings.xml", sst.xml()); err != nil {
		_ = zw.Close()
		return err
	}
	for i, sh := range sheets {
		entryPath := fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1)
		if err := writeZipStringEntry(zw, entryPath, sh.xml); err != nil {
			_ = zw.Close()
			return err
		}
	}

	if err := zw.Close(); err != nil {
		return fmt.Errorf("gopdf: closing xlsx archive: %w", err)
	}
	return nil
}

const xlsxRootRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>
</Relationships>
`

// Note: SpreadsheetML reserves fillId 0 (none) and fillId 1 (gray125);
// custom solid fills must start at fillId 2.
const xlsxStylesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <fonts count="2">
    <font>
      <sz val="11"/>
      <name val="Calibri"/>
    </font>
    <font>
      <b/>
      <sz val="11"/>
      <name val="Calibri"/>
    </font>
  </fonts>
  <fills count="3">
    <fill><patternFill patternType="none"/></fill>
    <fill><patternFill patternType="gray125"/></fill>
    <fill>
      <patternFill patternType="solid">
        <fgColor rgb="FFE8EEF5"/>
        <bgColor indexed="64"/>
      </patternFill>
    </fill>
  </fills>
  <borders count="2">
    <border><left/><right/><top/><bottom/><diagonal/></border>
    <border>
      <left/><right/><top/>
      <bottom style="thin"><color rgb="FFB8C4D4"/></bottom>
      <diagonal/>
    </border>
  </borders>
  <cellStyleXfs count="1">
    <xf numFmtId="0" fontId="0" fillId="0" borderId="0"/>
  </cellStyleXfs>
  <cellXfs count="2">
    <xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/>
    <xf numFmtId="0" fontId="1" fillId="2" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>
  </cellXfs>
  <cellStyles count="1">
    <cellStyle name="Normal" xfId="0" builtinId="0"/>
  </cellStyles>
</styleSheet>
`

func buildXLSXContentTypesXML(numSheets int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` + "\n")
	b.WriteString(`  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` + "\n")
	b.WriteString(`  <Default Extension="xml" ContentType="application/xml"/>` + "\n")
	b.WriteString(`  <Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` + "\n")
	b.WriteString(`  <Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>` + "\n")
	b.WriteString(`  <Override PartName="/xl/sharedStrings.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sharedStrings+xml"/>` + "\n")
	for i := 1; i <= numSheets; i++ {
		fmt.Fprintf(&b, `  <Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`+"\n", i)
	}
	b.WriteString("</Types>\n")
	return b.String()
}

func buildXLSXWorkbookXML(names []string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` + "\n")
	b.WriteString("  <sheets>\n")
	for i, name := range names {
		fmt.Fprintf(&b, `    <sheet name="%s" sheetId="%d" r:id="rId%d"/>`+"\n", xmlEscapedString(name), i+1, i+1)
	}
	b.WriteString("  </sheets>\n")
	b.WriteString("</workbook>\n")
	return b.String()
}

func buildXLSXWorkbookRelsXML(numSheets int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` + "\n")
	for i := 1; i <= numSheets; i++ {
		fmt.Fprintf(&b, `  <Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`+"\n", i, i)
	}
	fmt.Fprintf(&b, `  <Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>`+"\n", numSheets+1)
	fmt.Fprintf(&b, `  <Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/sharedStrings" Target="sharedStrings.xml"/>`+"\n", numSheets+2)
	b.WriteString("</Relationships>\n")
	return b.String()
}

type xlsxSharedStrings struct {
	index map[string]int
	list  []string
	count int
}

func newXLSXSharedStrings() *xlsxSharedStrings {
	return &xlsxSharedStrings{
		index: make(map[string]int),
	}
}

func (s *xlsxSharedStrings) add(val string) int {
	val = sanitizeXMLText(val)
	s.count++
	if idx, ok := s.index[val]; ok {
		return idx
	}
	idx := len(s.list)
	s.index[val] = idx
	s.list = append(s.list, val)
	return idx
}

func (s *xlsxSharedStrings) xml() string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	fmt.Fprintf(&b, `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="%d" uniqueCount="%d">`+"\n", s.count, len(s.list))
	for _, str := range s.list {
		b.WriteString(`  <si><t xml:space="preserve">`)
		writeXMLEscaped(&b, str)
		b.WriteString("</t></si>\n")
	}
	b.WriteString("</sst>\n")
	return b.String()
}

// sanitizeExcelSheetName enforces Excel worksheet name rules:
//   - strips illegal characters (\ / ? * [ ] :)
//   - trims surrounding whitespace and single quotes
//   - truncates to <= 31 characters
//   - guarantees case-insensitive uniqueness against used
func sanitizeExcelSheetName(raw string, used map[string]bool) string {
	var b strings.Builder
	for _, r := range raw {
		switch r {
		case '\\', '/', '?', '*', '[', ']', ':':
			continue
		default:
			if isValidXML10Rune(r) && !unicode.IsControl(r) {
				b.WriteRune(r)
			}
		}
	}
	base := strings.TrimSpace(b.String())
	base = strings.Trim(base, "'")
	base = strings.TrimSpace(base)
	if base == "" {
		base = "Sheet"
	}
	base = truncateRunes(base, 31)
	base = strings.TrimRight(strings.TrimSpace(base), "'")
	if base == "" {
		base = "Sheet"
	}

	if used == nil {
		return base
	}
	key := strings.ToLower(base)
	if !used[key] {
		used[key] = true
		return base
	}
	for n := 2; ; n++ {
		suffix := fmt.Sprintf(" (%d)", n)
		maxBase := 31 - utf8.RuneCountInString(suffix)
		cand := strings.TrimRight(strings.TrimSpace(truncateRunes(base, maxBase)), "'")
		if cand == "" {
			cand = "Sheet"
		}
		cand += suffix
		ck := strings.ToLower(cand)
		if !used[ck] {
			used[ck] = true
			return cand
		}
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

func excelColName(col int) string {
	var buf [8]byte
	pos := len(buf)
	n := col + 1
	for n > 0 {
		n--
		pos--
		buf[pos] = byte('A' + (n % 26))
		n /= 26
	}
	return string(buf[pos:])
}

func excelCellRef(row0, col0 int) string {
	return excelColName(col0) + strconv.Itoa(row0+1)
}

// parseExcelNumeric parses unambiguous numeric cell strings (integers, floats,
// optional thousands commas, optional leading $, €, £ currency symbols) into
// a float64 value suitable for SpreadsheetML t="n" cells. Leading-zero IDs,
// dates, invalid comma groupings, percentages, and >15-digit identifiers are
// preserved as shared strings.
func parseExcelNumeric(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}

	neg := false
	// Allow leading sign before currency ("-$1,234.56") or after currency ("$-1,234.56").
	if s[0] == '-' || s[0] == '+' {
		neg = s[0] == '-'
		s = strings.TrimSpace(s[1:])
		if s == "" {
			return 0, false
		}
	}

	// Optional leading currency symbol ($, €, £).
	r0, sz0 := utf8.DecodeRuneInString(s)
	if r0 == '$' || r0 == '€' || r0 == '£' {
		s = strings.TrimSpace(s[sz0:])
		if s == "" {
			return 0, false
		}
		if s[0] == '-' || s[0] == '+' {
			if neg {
				return 0, false // double sign like "-$-5"
			}
			neg = s[0] == '-'
			s = strings.TrimSpace(s[1:])
			if s == "" {
				return 0, false
			}
		}
	}

	// Split integer and optional fractional parts.
	dotIdx := strings.IndexByte(s, '.')
	intPart := s
	fracPart := ""
	hasDot := false
	if dotIdx >= 0 {
		if strings.IndexByte(s[dotIdx+1:], '.') >= 0 {
			return 0, false // multiple dots (e.g. version "1.2.3" or IP)
		}
		hasDot = true
		intPart = s[:dotIdx]
		fracPart = s[dotIdx+1:]
		if fracPart == "" {
			return 0, false // trailing dot like "1."
		}
		for i := 0; i < len(fracPart); i++ {
			if fracPart[i] < '0' || fracPart[i] > '9' {
				return 0, false
			}
		}
	}

	if intPart == "" && !hasDot {
		return 0, false
	}

	// Validate integer part (either pure digits or strict 3-digit comma groups).
	var digits strings.Builder
	if intPart != "" {
		if strings.ContainsRune(intPart, ',') {
			groups := strings.Split(intPart, ",")
			if len(groups) < 2 || len(groups[0]) < 1 || len(groups[0]) > 3 {
				return 0, false
			}
			// Reject leading zero with comma grouping like "01,234".
			if len(groups[0]) > 1 && groups[0][0] == '0' {
				return 0, false
			}
			for gi, g := range groups {
				if gi > 0 && len(g) != 3 {
					return 0, false
				}
				for i := 0; i < len(g); i++ {
					if g[i] < '0' || g[i] > '9' {
						return 0, false
					}
				}
				digits.WriteString(g)
			}
		} else {
			// Reject leading-zero integer identifiers like "00123" or "07001".
			if len(intPart) > 1 && intPart[0] == '0' {
				return 0, false
			}
			for i := 0; i < len(intPart); i++ {
				if intPart[i] < '0' || intPart[i] > '9' {
					return 0, false
				}
			}
			digits.WriteString(intPart)
		}
	}

	sigDigits := digits.Len() + len(fracPart)
	if sigDigits == 0 || sigDigits > 15 {
		return 0, false
	}

	var numBuf strings.Builder
	if neg {
		numBuf.WriteByte('-')
	}
	if digits.Len() == 0 {
		numBuf.WriteByte('0')
	} else {
		numBuf.WriteString(digits.String())
	}
	if hasDot {
		numBuf.WriteByte('.')
		numBuf.WriteString(fracPart)
	}

	v, err := strconv.ParseFloat(numBuf.String(), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	if v == 0 {
		v = 0 // normalize -0 to 0
	}
	return v, true
}

func writeXLSXCell(b *strings.Builder, row0, col0 int, raw string, isHeader bool, forceString bool, sst *xlsxSharedStrings) {
	ref := excelCellRef(row0, col0)
	styleAttr := ""
	if isHeader {
		styleAttr = ` s="1"`
	}
	val := cleanOCRProseText(strings.TrimSpace(raw))
	if val == "" {
		if isHeader {
			fmt.Fprintf(b, `<c r="%s"%s/>`, ref, styleAttr)
		}
		return
	}
	if !forceString {
		if num, ok := parseExcelNumeric(val); ok {
			fmt.Fprintf(b, `<c r="%s"%s t="n"><v>%s</v></c>`, ref, styleAttr, strconv.FormatFloat(num, 'f', -1, 64))
			return
		}
	}
	idx := sst.add(val)
	fmt.Fprintf(b, `<c r="%s"%s t="s"><v>%d</v></c>`, ref, styleAttr, idx)
}

func writeXLSXNumericCell(b *strings.Builder, row0, col0 int, num float64, isHeader bool) {
	ref := excelCellRef(row0, col0)
	styleAttr := ""
	if isHeader {
		styleAttr = ` s="1"`
	}
	if math.IsNaN(num) || math.IsInf(num, 0) {
		if isHeader {
			fmt.Fprintf(b, `<c r="%s"%s/>`, ref, styleAttr)
		}
		return
	}
	fmt.Fprintf(b, `<c r="%s"%s t="n"><v>%s</v></c>`, ref, styleAttr, strconv.FormatFloat(num, 'f', -1, 64))
}

func buildXLSXSummarySheetXML(r *ScanConvertReport, sst *xlsxSharedStrings) string {
	totalPages := 0
	scannedPages := 0
	digitalPages := 0
	hybridPages := 0
	blankPages := 0
	totalWords := 0
	totalTables := 0
	totalForms := 0

	type kvEntry struct {
		page int
		kv   ConvertedKeyValue
	}
	var kvs []kvEntry

	if r != nil {
		totalPages = max(r.TotalPages, len(r.Pages))
		scannedPages = r.ScannedPages
		digitalPages = r.DigitalPages
		hybridPages = r.HybridPages
		blankPages = r.BlankPages
		totalWords = r.TotalWords
		totalTables = r.TotalTables
		totalForms = r.TotalForms

		countedTables := 0
		countedWords := 0
		for pIdx, pg := range r.Pages {
			countedTables += len(pg.TablesDetail)
			countedWords += pg.WordsConverted
			pageNum := officeDisplayPageNum(pg, pIdx)
			for _, kv := range pg.KeyValues {
				if strings.TrimSpace(kv.Key) == "" && strings.TrimSpace(kv.Value) == "" {
					continue
				}
				kvs = append(kvs, kvEntry{page: pageNum, kv: kv})
			}
		}
		if totalTables == 0 {
			totalTables = countedTables
		}
		if totalWords == 0 {
			totalWords = countedWords
		}
	}
	totalKVs := len(kvs)
	if r != nil && r.TotalKeyValues > totalKVs {
		totalKVs = r.TotalKeyValues
	}

	var rows strings.Builder
	rowIdx := 0

	// Section 1: Document summary statistics.
	fmt.Fprintf(&rows, `    <row r="%d">`, rowIdx+1)
	writeXLSXCell(&rows, rowIdx, 0, "Metric", true, true, sst)
	writeXLSXCell(&rows, rowIdx, 1, "Value", true, true, sst)
	rows.WriteString("</row>\n")
	rowIdx++

	stats := []struct {
		label string
		val   int
	}{
		{"Total Pages", totalPages},
		{"Scanned Pages", scannedPages},
		{"Digital Pages", digitalPages},
		{"Hybrid Pages", hybridPages},
		{"Blank Pages", blankPages},
		{"Total Words", totalWords},
		{"Total Tables", totalTables},
		{"Total Forms", totalForms},
		{"Total Key-Values", totalKVs},
	}
	for _, st := range stats {
		fmt.Fprintf(&rows, `    <row r="%d">`, rowIdx+1)
		writeXLSXCell(&rows, rowIdx, 0, st.label, false, true, sst)
		writeXLSXNumericCell(&rows, rowIdx, 1, float64(st.val), false)
		rows.WriteString("</row>\n")
		rowIdx++
	}

	maxCols := 2
	// Section 2: Extracted Key-Values across pages.
	if len(kvs) > 0 {
		maxCols = 4
		rowIdx++ // blank separator row
		fmt.Fprintf(&rows, `    <row r="%d">`, rowIdx+1)
		writeXLSXCell(&rows, rowIdx, 0, "Page", true, true, sst)
		writeXLSXCell(&rows, rowIdx, 1, "Key", true, true, sst)
		writeXLSXCell(&rows, rowIdx, 2, "Value", true, true, sst)
		writeXLSXCell(&rows, rowIdx, 3, "Confidence", true, true, sst)
		rows.WriteString("</row>\n")
		rowIdx++

		for _, item := range kvs {
			fmt.Fprintf(&rows, `    <row r="%d">`, rowIdx+1)
			writeXLSXNumericCell(&rows, rowIdx, 0, float64(item.page), false)
			writeXLSXCell(&rows, rowIdx, 1, item.kv.Key, false, true, sst)
			writeXLSXCell(&rows, rowIdx, 2, item.kv.Value, false, false, sst)
			writeXLSXNumericCell(&rows, rowIdx, 3, item.kv.Confidence, false)
			rows.WriteString("</row>\n")
			rowIdx++
		}
	}

	type pageBC struct {
		page int
		bc   ConvertedBarcode
	}
	var bcs []pageBC
	if r != nil {
		for pIdx, pg := range r.Pages {
			pNum := officeDisplayPageNum(pg, pIdx)
			for _, bc := range pg.Barcodes {
				bcs = append(bcs, pageBC{page: pNum, bc: bc})
			}
		}
	}

	// Section 3: Extracted Barcodes & QR Codes across pages.
	if len(bcs) > 0 {
		if maxCols < 3 {
			maxCols = 3
		}
		rowIdx++ // blank separator row
		fmt.Fprintf(&rows, `    <row r="%d">`, rowIdx+1)
		writeXLSXCell(&rows, rowIdx, 0, "Page", true, true, sst)
		writeXLSXCell(&rows, rowIdx, 1, "Barcode Format", true, true, sst)
		writeXLSXCell(&rows, rowIdx, 2, "Barcode Value", true, true, sst)
		rows.WriteString("</row>\n")
		rowIdx++

		for _, item := range bcs {
			fmt.Fprintf(&rows, `    <row r="%d">`, rowIdx+1)
			writeXLSXNumericCell(&rows, rowIdx, 0, float64(item.page), false)
			writeXLSXCell(&rows, rowIdx, 1, item.bc.Format, false, true, sst)
			writeXLSXCell(&rows, rowIdx, 2, item.bc.Value, false, true, sst)
			rows.WriteString("</row>\n")
			rowIdx++
		}
	}

	dimRef := fmt.Sprintf("A1:%s", excelCellRef(max(0, rowIdx-1), maxCols-1))
	return wrapXLSXWorksheetXML(dimRef, rows.String(), nil)
}

type xlsxTableSpec struct {
	name    string
	numCols int
	rows    [][]string
	spans   []TableCellSpan
	extra   [][]string
}

type reportTableRef struct {
	pageIdx  int
	tableIdx int
}

// resolveLogicalTables reconciles r.MergedTables, r.CrossPageLinks, and
// auto-detected cross-page continuations so exporters (XLSX, RAG) emit each
// multi-page table once without duplicating its constituent fragments.
func resolveLogicalTables(r *ScanConvertReport, hf map[int]map[int]string) (
	mergedByStart map[reportTableRef]MergedTable,
	mergedCovered map[reportTableRef]bool,
	standaloneMerged []MergedTable,
) {
	mergedByStart = make(map[reportTableRef]MergedTable)
	mergedCovered = make(map[reportTableRef]bool)
	if r == nil {
		return mergedByStart, mergedCovered, nil
	}

	autoLinks, autoMerged := analyzeCrossPageContinuity(r.Pages, hf)

	tblLinks := make([]CrossPageLink, 0)
	if len(r.CrossPageLinks) > 0 {
		for _, lk := range r.CrossPageLinks {
			if lk.Kind == "table" {
				tblLinks = append(tblLinks, lk)
			}
		}
	}
	if len(tblLinks) == 0 {
		for _, lk := range autoLinks {
			if lk.Kind == "table" {
				tblLinks = append(tblLinks, lk)
			}
		}
	}

	tblNext := make(map[reportTableRef]reportTableRef)
	tblHasPrev := make(map[reportTableRef]bool)
	for _, lk := range tblLinks {
		from := reportTableRef{lk.FromPage, lk.FromBlock}
		to := reportTableRef{lk.ToPage, lk.ToBlock}
		tblNext[from] = to
		tblHasPrev[to] = true
	}

	mergedSrc := r.MergedTables
	if len(mergedSrc) == 0 {
		mergedSrc = autoMerged
	}
	if len(mergedSrc) == 0 {
		return mergedByStart, mergedCovered, nil
	}

	// Build deterministic list of chain heads from table links.
	var chainHeads []reportTableRef
	for from := range tblNext {
		if !tblHasPrev[from] {
			chainHeads = append(chainHeads, from)
		}
	}
	sort.Slice(chainHeads, func(i, j int) bool {
		if chainHeads[i].pageIdx != chainHeads[j].pageIdx {
			return chainHeads[i].pageIdx < chainHeads[j].pageIdx
		}
		return chainHeads[i].tableIdx < chainHeads[j].tableIdx
	})
	usedHead := make(map[reportTableRef]bool)

	for _, mt := range mergedSrc {
		matched := false
		// 1. Prefer an exact cross-page table link chain starting at mt.StartPage.
		for _, head := range chainHeads {
			if usedHead[head] || head.pageIdx != mt.StartPage {
				continue
			}
			// Walk chain to verify end page and mark every linked fragment covered.
			cur := head
			seen := map[reportTableRef]bool{cur: true}
			lastPage := cur.pageIdx
			chain := []reportTableRef{cur}
			for {
				nxt, ok := tblNext[cur]
				if !ok || seen[nxt] {
					break
				}
				seen[nxt] = true
				chain = append(chain, nxt)
				lastPage = nxt.pageIdx
				cur = nxt
			}
			if lastPage == mt.EndPage || mt.EndPage < mt.StartPage {
				usedHead[head] = true
				mergedByStart[head] = mt
				for _, ref := range chain {
					mergedCovered[ref] = true
				}
				matched = true
				break
			}
		}
		if matched {
			continue
		}

		// 2. Fallback when r.MergedTables was supplied manually without
		// matching CrossPageLinks: associate matching TablesDetail fragments
		// across [StartPage..EndPage] so fragments are not emitted twice.
		var anchor reportTableRef
		hasAnchor := false
		for p := mt.StartPage; p <= mt.EndPage && p < len(r.Pages); p++ {
			if p < 0 || len(r.Pages[p].TablesDetail) == 0 {
				continue
			}
			bestIdx := -1
			for ti, tb := range r.Pages[p].TablesDetail {
				ref := reportTableRef{p, ti}
				if mergedCovered[ref] {
					continue
				}
				if mt.NumCols > 0 && effectiveTableCols(tb) != mt.NumCols {
					continue
				}
				if bestIdx < 0 {
					bestIdx = ti
				}
				if p == mt.StartPage {
					// On StartPage, prefer the table whose header/first row matches mt.Rows[0] or the lowest table.
					if len(mt.Rows) > 0 && len(tb.Rows) > 0 && tableRowsEqual(tb.Rows[0], mt.Rows[0]) {
						bestIdx = ti
					}
				}
			}
			if bestIdx >= 0 {
				ref := reportTableRef{p, bestIdx}
				mergedCovered[ref] = true
				if !hasAnchor {
					anchor = ref
					hasAnchor = true
				}
			}
		}
		if hasAnchor {
			mergedByStart[anchor] = mt
		} else {
			standaloneMerged = append(standaloneMerged, mt)
		}
	}

	return mergedByStart, mergedCovered, standaloneMerged
}

func collectXLSXTables(r *ScanConvertReport) []xlsxTableSpec {
	if r == nil {
		return nil
	}
	hf := detectRunningHeaderFooterFromReports(r.Pages)
	mergedByStart, mergedCovered, standaloneMerged := resolveLogicalTables(r, hf)

	var specs []xlsxTableSpec
	mergedSeq := 0

	for pIdx, pg := range r.Pages {
		pageNum := officeDisplayPageNum(pg, pIdx)
		pageTblSeq := 0
		for tIdx, tb := range pg.TablesDetail {
			ref := reportTableRef{pIdx, tIdx}
			if mt, ok := mergedByStart[ref]; ok {
				mergedSeq++
				startDisp := mt.StartPage + 1
				endDisp := mt.EndPage + 1
				if mt.StartPage >= 0 && mt.StartPage < len(r.Pages) {
					startDisp = officeDisplayPageNum(r.Pages[mt.StartPage], mt.StartPage)
				}
				if mt.EndPage >= 0 && mt.EndPage < len(r.Pages) {
					endDisp = officeDisplayPageNum(r.Pages[mt.EndPage], mt.EndPage)
				}
				spec := xlsxTableSpec{
					name:    fmt.Sprintf("Merged Table %d (P%d-P%d)", mergedSeq, startDisp, endDisp),
					numCols: mt.NumCols,
					rows:    mt.Rows,
				}
				if len(tb.Spans) > 0 {
					spec.spans = tb.Spans
					if len(mt.Rows) > len(tb.Rows) {
						spec.extra = mt.Rows[len(tb.Rows):]
					}
				}
				if len(spec.rows) > 0 || len(spec.spans) > 0 {
					specs = append(specs, spec)
				}
				continue
			}
			if mergedCovered[ref] {
				continue
			}
			if len(tb.Rows) == 0 && len(tb.Spans) == 0 {
				continue
			}
			pageTblSeq++
			specs = append(specs, xlsxTableSpec{
				name:    fmt.Sprintf("Page %d Table %d", pageNum, pageTblSeq),
				numCols: effectiveTableCols(tb),
				rows:    tb.Rows,
				spans:   tb.Spans,
			})
		}
	}

	for _, mt := range standaloneMerged {
		if len(mt.Rows) == 0 {
			continue
		}
		mergedSeq++
		specs = append(specs, xlsxTableSpec{
			name:    fmt.Sprintf("Merged Table %d (P%d-P%d)", mergedSeq, mt.StartPage+1, mt.EndPage+1),
			numCols: mt.NumCols,
			rows:    mt.Rows,
		})
	}

	return specs
}

func buildXLSXTableSheetXML(spec xlsxTableSpec, sst *xlsxSharedStrings) string {
	var rowsBuf strings.Builder
	var merges []string
	maxRow := 0
	maxCols := spec.numCols

	if len(spec.spans) > 0 {
		// Determine span grid bounds (rejecting out-of-range or oversized grids).
		spanRows := 0
		for _, s := range spec.spans {
			if s.Row < 0 || s.Col < 0 || s.Row > maxTableSpanCells || s.Col > maxTableSpanCells {
				continue
			}
			rs := max(1, s.RowSpan)
			cs := max(1, s.ColSpan)
			if rs > maxTableSpanCells || cs > maxTableSpanCells {
				continue
			}
			if endR := s.Row + rs; endR > spanRows {
				spanRows = endR
			}
			if endC := s.Col + cs; endC > maxCols {
				maxCols = endC
			}
		}
		for _, er := range spec.extra {
			if len(er) > maxCols {
				maxCols = len(er)
			}
		}
		if spanRows <= 0 || maxCols <= 0 || spanRows > maxTableSpanCells || maxCols > maxTableSpanCells || spanRows > maxTableSpanCells/maxCols {
			return wrapXLSXWorksheetXML("A1", "", nil)
		}

		type cellSlot struct {
			hasValue bool
			covered  bool
			text     string
			isHeader bool
		}
		grid := make([][]cellSlot, spanRows)
		for r := range grid {
			grid[r] = make([]cellSlot, maxCols)
		}

		spans := make([]TableCellSpan, len(spec.spans))
		copy(spans, spec.spans)
		sort.SliceStable(spans, func(i, j int) bool {
			if spans[i].Row != spans[j].Row {
				return spans[i].Row < spans[j].Row
			}
			return spans[i].Col < spans[j].Col
		})

		anyHeader := false
		for _, s := range spans {
			if s.Row < 0 || s.Col < 0 || s.Row >= spanRows || s.Col >= maxCols {
				continue
			}
			if grid[s.Row][s.Col].hasValue || grid[s.Row][s.Col].covered {
				continue
			}
			rs := max(1, s.RowSpan)
			cs := max(1, s.ColSpan)
			if s.Row+rs > spanRows {
				rs = spanRows - s.Row
			}
			if s.Col+cs > maxCols {
				cs = maxCols - s.Col
			}
			// Trim span if it would collide with an already assigned/covered cell,
			// ensuring emitted <mergeCell> ranges never overlap.
			for dc := 1; dc < cs; dc++ {
				if grid[s.Row][s.Col+dc].hasValue || grid[s.Row][s.Col+dc].covered {
					cs = dc
					break
				}
			}
			for dr := 1; dr < rs; dr++ {
				collision := false
				for dc := 0; dc < cs; dc++ {
					if grid[s.Row+dr][s.Col+dc].hasValue || grid[s.Row+dr][s.Col+dc].covered {
						collision = true
						break
					}
				}
				if collision {
					rs = dr
					break
				}
			}
			if s.IsHeader {
				anyHeader = true
			}
			grid[s.Row][s.Col] = cellSlot{
				hasValue: true,
				text:     s.Text,
				isHeader: s.IsHeader,
			}
			for dr := 0; dr < rs; dr++ {
				for dc := 0; dc < cs; dc++ {
					if dr == 0 && dc == 0 {
						continue
					}
					grid[s.Row+dr][s.Col+dc].covered = true
					grid[s.Row+dr][s.Col+dc].isHeader = s.IsHeader
				}
			}
			if rs > 1 || cs > 1 {
				merges = append(merges, fmt.Sprintf("%s:%s", excelCellRef(s.Row, s.Col), excelCellRef(s.Row+rs-1, s.Col+cs-1)))
			}
		}

		for r := 0; r < spanRows; r++ {
			fmt.Fprintf(&rowsBuf, `    <row r="%d">`, r+1)
			for c := 0; c < maxCols; c++ {
				slot := grid[r][c]
				hdr := slot.isHeader || (!anyHeader && r == 0)
				if slot.covered {
					if hdr {
						fmt.Fprintf(&rowsBuf, `<c r="%s" s="1"/>`, excelCellRef(r, c))
					}
					continue
				}
				if slot.hasValue {
					writeXLSXCell(&rowsBuf, r, c, slot.text, hdr, false, sst)
				} else if r < len(spec.rows) && c < len(spec.rows[r]) {
					writeXLSXCell(&rowsBuf, r, c, spec.rows[r][c], hdr, false, sst)
				}
			}
			rowsBuf.WriteString("</row>\n")
		}
		maxRow = spanRows

		for _, er := range spec.extra {
			r := maxRow
			fmt.Fprintf(&rowsBuf, `    <row r="%d">`, r+1)
			for c := 0; c < maxCols; c++ {
				cell := ""
				if c < len(er) {
					cell = er[c]
				}
				writeXLSXCell(&rowsBuf, r, c, cell, false, false, sst)
			}
			rowsBuf.WriteString("</row>\n")
			maxRow++
		}
	} else {
		for _, row := range spec.rows {
			if len(row) > maxCols {
				maxCols = len(row)
			}
		}
		if len(spec.rows) == 0 || maxCols == 0 {
			return wrapXLSXWorksheetXML("A1", "", nil)
		}
		for r, row := range spec.rows {
			fmt.Fprintf(&rowsBuf, `    <row r="%d">`, r+1)
			isHdr := r == 0
			for c := 0; c < maxCols; c++ {
				cell := ""
				if c < len(row) {
					cell = row[c]
				}
				writeXLSXCell(&rowsBuf, r, c, cell, isHdr, false, sst)
			}
			rowsBuf.WriteString("</row>\n")
		}
		maxRow = len(spec.rows)
	}

	dimRef := fmt.Sprintf("A1:%s", excelCellRef(max(0, maxRow-1), max(0, maxCols-1)))
	return wrapXLSXWorksheetXML(dimRef, rowsBuf.String(), merges)
}

func wrapXLSXWorksheetXML(dimRef, sheetDataRows string, merges []string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` + "\n")
	fmt.Fprintf(&b, `  <dimension ref="%s"/>`+"\n", dimRef)
	b.WriteString(`  <sheetViews><sheetView workbookViewId="0"/></sheetViews>` + "\n")
	b.WriteString("  <sheetData>\n")
	b.WriteString(sheetDataRows)
	b.WriteString("  </sheetData>\n")
	if len(merges) > 0 {
		fmt.Fprintf(&b, `  <mergeCells count="%d">`+"\n", len(merges))
		for _, m := range merges {
			fmt.Fprintf(&b, `    <mergeCell ref="%s"/>`+"\n", m)
		}
		b.WriteString("  </mergeCells>\n")
	}
	b.WriteString("</worksheet>\n")
	return b.String()
}

// ===========================================================================
// 3. RAG / LLM-Ready JSONL Chunk Exporter
// ===========================================================================

// RAGChunkOptions configures RAG / LLM document chunking for ScanConvertReport.
// A zero-valued RAGChunkOptions applies defaults: MaxChars=1200,
// OverlapChars=150, IncludeTables=true, IncludeKeyValues=true.
type RAGChunkOptions struct {
	MaxChars         int
	OverlapChars     int
	IncludeTables    bool
	IncludeKeyValues bool
}

func (o RAGChunkOptions) normalized() RAGChunkOptions {
	if o == (RAGChunkOptions{}) {
		return RAGChunkOptions{
			MaxChars:         1200,
			OverlapChars:     150,
			IncludeTables:    true,
			IncludeKeyValues: true,
		}
	}
	out := o
	if out.MaxChars <= 0 {
		out.MaxChars = 1200
		if out.OverlapChars == 0 {
			out.OverlapChars = 150
		}
	}
	if out.OverlapChars < 0 {
		out.OverlapChars = 0
	}
	if out.OverlapChars >= out.MaxChars {
		out.OverlapChars = out.MaxChars / 4
	}
	return out
}

// RAGChunk is one self-contained, structure-aware document chunk suitable for
// vector indexing and LLM retrieval-augmented generation (RAG) pipelines.
type RAGChunk struct {
	ID          string              `json:"id"`
	Page        int                 `json:"page"`
	Pages       []int               `json:"pages,omitempty"`
	SectionPath []string            `json:"section_path,omitempty"`
	Role        string              `json:"role"`
	Text        string              `json:"text"`
	Markdown    string              `json:"markdown,omitempty"`
	BBox        [4]float64          `json:"bbox,omitempty"`
	KeyValues   []ConvertedKeyValue `json:"key_values,omitempty"`
	Metadata    map[string]string   `json:"metadata,omitempty"`
}

// RAGJSONL exports the report's structure-aware chunks as newline-delimited
// JSON (JSONL), with one serialized RAGChunk object per line.
func (r *ScanConvertReport) RAGJSONL(opts RAGChunkOptions) string {
	chunks := r.RAGChunks(opts)
	if len(chunks) == 0 {
		return ""
	}
	var out strings.Builder
	var lineBuf bytes.Buffer
	for i, ch := range chunks {
		lineBuf.Reset()
		enc := json.NewEncoder(&lineBuf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(ch); err != nil {
			continue
		}
		line := strings.TrimRight(lineBuf.String(), "\r\n")
		if i > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(line)
	}
	return out.String()
}

// RAGChunks produces structure-aware, word-boundary-safe chunks from the
// converted report: tracking live heading SectionPath ([H1, H2, H3]) across
// pages, stitching CrossPageLinks paragraphs with Pages=[p1, p2], emitting
// structured tables as clean GFM Markdown chunks, emitting optional KeyValues
// chunks, skipping running headers/footers/artifacts, and respecting MaxChars
// and OverlapChars without splitting mid-word.
func (r *ScanConvertReport) RAGChunks(opts RAGChunkOptions) []RAGChunk {
	if r == nil || len(r.Pages) == 0 {
		return nil
	}
	opts = opts.normalized()

	hf := detectRunningHeaderFooterFromReports(r.Pages)
	autoLinks, _ := analyzeCrossPageContinuity(r.Pages, hf)
	mergedByStart, mergedCovered, standaloneMerged := resolveLogicalTables(r, hf)

	type blkRef struct {
		pageIdx  int
		blockIdx int
	}
	paraNext := make(map[blkRef]blkRef)
	paraConsumed := make(map[blkRef]bool)

	var paraLinks []CrossPageLink
	if len(r.CrossPageLinks) > 0 {
		for _, lk := range r.CrossPageLinks {
			if lk.Kind == "paragraph" {
				paraLinks = append(paraLinks, lk)
			}
		}
	}
	if len(paraLinks) == 0 {
		for _, lk := range autoLinks {
			if lk.Kind == "paragraph" {
				paraLinks = append(paraLinks, lk)
			}
		}
	}
	for _, lk := range paraLinks {
		from := blkRef{lk.FromPage, lk.FromBlock}
		to := blkRef{lk.ToPage, lk.ToBlock}
		paraNext[from] = to
		paraConsumed[to] = true
	}

	var chunks []RAGChunk
	nextID := func() string {
		return fmt.Sprintf("chunk-%04d", len(chunks)+1)
	}

	// Track live heading hierarchy across pages: levels 1..6 (H1..H6).
	var sectionLevels [6]string
	currentSectionPath := func() []string {
		var path []string
		for _, h := range sectionLevels {
			if h != "" {
				path = append(path, h)
			}
		}
		return path
	}

	// Track whether the most recently opened heading has emitted any body/table
	// content so standalone headings (e.g. cover pages) are never silently lost.
	type pendingHeading struct {
		active bool
		page   int
		role   string
		text   string
		bbox   [4]float64
		path   []string
	}
	var lastHeading pendingHeading

	flushStandaloneHeading := func() {
		if !lastHeading.active {
			return
		}
		level := ragHeadingLevel(lastHeading.role)
		mdPrefix := strings.Repeat("#", max(1, level)) + " "
		chunks = append(chunks, RAGChunk{
			ID:          nextID(),
			Page:        lastHeading.page,
			SectionPath: cloneStringSlice(lastHeading.path),
			Role:        "heading",
			Text:        lastHeading.text,
			Markdown:    mdPrefix + lastHeading.text,
			BBox:        lastHeading.bbox,
			Metadata:    map[string]string{"heading_role": lastHeading.role},
		})
		lastHeading.active = false
	}

	// Accumulator for consecutive list items on the same page under one section.
	type listAcc struct {
		page  int
		items []string
		bbox  [4]float64
		hasBB bool
		path  []string
	}
	var curList listAcc
	flushList := func() {
		if len(curList.items) == 0 {
			return
		}
		lastHeading.active = false
		var plainB, mdB strings.Builder
		for i, item := range curList.items {
			if i > 0 {
				plainB.WriteByte('\n')
				mdB.WriteByte('\n')
			}
			plainB.WriteString(item)
			mdB.WriteString("- ")
			mdB.WriteString(item)
		}
		parts := splitTextWithOverlap(mdB.String(), opts.MaxChars, opts.OverlapChars)
		for _, part := range parts {
			if part == "" {
				continue
			}
			chunks = append(chunks, RAGChunk{
				ID:          nextID(),
				Page:        curList.page,
				SectionPath: cloneStringSlice(curList.path),
				Role:        "list",
				Text:        part,
				Markdown:    part,
				BBox:        curList.bbox,
			})
		}
		curList = listAcc{}
	}

	emitTableChunks := func(rows [][]string, numCols int, pageNum int, pages []int, bbox [4]float64) {
		if !opts.IncludeTables || len(rows) == 0 {
			return
		}
		flushList()
		lastHeading.active = false
		mdParts := splitMarkdownTableChunks(rows, numCols, opts.MaxChars)
		secPath := currentSectionPath()
		for pi, md := range mdParts {
			meta := map[string]string{
				"rows": strconv.Itoa(len(rows)),
				"cols": strconv.Itoa(max(numCols, len(rows[0]))),
			}
			if len(mdParts) > 1 {
				meta["part"] = fmt.Sprintf("%d/%d", pi+1, len(mdParts))
			}
			ch := RAGChunk{
				ID:          nextID(),
				Page:        pageNum,
				SectionPath: cloneStringSlice(secPath),
				Role:        "table",
				Text:        md,
				Markdown:    md,
				BBox:        bbox,
				Metadata:    meta,
			}
			if len(pages) > 1 {
				ch.Pages = append([]int(nil), pages...)
			}
			chunks = append(chunks, ch)
		}
	}

	for pIdx, pg := range r.Pages {
		pageNum := officeReportPageIndex(pg, pIdx)
		emittedTbl := make([]bool, len(pg.TablesDetail))

		tblOrder := make([]int, len(pg.TablesDetail))
		for k := range pg.TablesDetail {
			tblOrder[k] = k
		}
		sort.SliceStable(tblOrder, func(a, b int) bool {
			return pg.TablesDetail[tblOrder[a]].Y < pg.TablesDetail[tblOrder[b]].Y
		})

		emitPageTable := func(tIdx int) {
			if tIdx < 0 || tIdx >= len(pg.TablesDetail) || emittedTbl[tIdx] {
				return
			}
			emittedTbl[tIdx] = true
			ref := reportTableRef{pIdx, tIdx}
			tb := pg.TablesDetail[tIdx]
			bbox := [4]float64{tb.X, tb.Y, tb.W, tb.H}
			if mt, ok := mergedByStart[ref]; ok {
				var spanPages []int
				for sp := mt.StartPage; sp <= mt.EndPage; sp++ {
					if sp >= 0 && sp < len(r.Pages) {
						spanPages = append(spanPages, officeReportPageIndex(r.Pages[sp], sp))
					} else {
						spanPages = append(spanPages, sp)
					}
				}
				emitTableChunks(mt.Rows, mt.NumCols, pageNum, spanPages, bbox)
				return
			}
			if mergedCovered[ref] {
				return
			}
			emitTableChunks(tb.Rows, effectiveTableCols(tb), pageNum, nil, bbox)
		}

		matchTableForBlock := func(b ConvertedBlock) int {
			cx := b.X + b.W*0.5
			cy := b.Y + b.H*0.5
			for _, tIdx := range tblOrder {
				tb := pg.TablesDetail[tIdx]
				if tb.W > 0 && tb.H > 0 {
					if cx >= tb.X-6 && cx <= tb.X+tb.W+6 && cy >= tb.Y-6 && cy <= tb.Y+tb.H+6 {
						return tIdx
					}
				}
			}
			for _, tIdx := range tblOrder {
				if !emittedTbl[tIdx] {
					return tIdx
				}
			}
			return -1
		}

		for bIdx, b := range pg.Blocks {
			if isOfficeSkippedBlock(pIdx, bIdx, b, hf) {
				continue
			}
			ref := blkRef{pIdx, bIdx}
			if paraConsumed[ref] {
				continue
			}

			if len(pg.TablesDetail) > 0 && (b.InTable || b.Role == "TH" || b.Role == "TD") {
				if tIdx := matchTableForBlock(b); tIdx >= 0 {
					emitPageTable(tIdx)
				}
				continue
			}

			if b.Y > 0 {
				for _, tIdx := range tblOrder {
					if emittedTbl[tIdx] {
						continue
					}
					tb := pg.TablesDetail[tIdx]
					if (tb.Y > 0 || tb.H > 0) && tb.Y+tb.H*0.5 < b.Y {
						emitPageTable(tIdx)
					}
				}
			}

			rawTxt := cleanOCRProseText(strings.TrimSpace(b.Text))
			if rawTxt == "" {
				continue
			}

			// Headings update live SectionPath across pages.
			if lvl := ragHeadingLevel(b.Role); lvl > 0 {
				flushList()
				// If a sibling or higher heading arrives while a leaf heading
				// had no body content at all, flush the empty leaf heading so
				// its text isn't dropped.
				if lastHeading.active && lvl <= ragHeadingLevel(lastHeading.role) {
					flushStandaloneHeading()
				}
				sectionLevels[lvl-1] = rawTxt
				for k := lvl; k < len(sectionLevels); k++ {
					sectionLevels[k] = ""
				}
				lastHeading = pendingHeading{
					active: true,
					page:   pageNum,
					role:   b.Role,
					text:   rawTxt,
					bbox:   [4]float64{b.X, b.Y, b.W, b.H},
					path:   currentSectionPath(),
				}
				continue
			}

			// List items: batch consecutive LI blocks on the same page.
			if b.Role == "LI" {
				itemTxt := stripBulletMarker(rawTxt)
				if len(curList.items) > 0 && curList.page != pageNum {
					flushList()
				}
				if len(curList.items) == 0 {
					curList.page = pageNum
					curList.path = currentSectionPath()
					curList.bbox = [4]float64{b.X, b.Y, b.W, b.H}
					curList.hasBB = true
				} else {
					curList.bbox = unionBBox(curList.bbox, [4]float64{b.X, b.Y, b.W, b.H})
				}
				curList.items = append(curList.items, itemTxt)
				continue
			}

			flushList()
			lastHeading.active = false

			// Follow any cross-page stitched paragraph chain.
			chainTexts := []string{b.Text}
			chainPages := []int{pageNum}
			cur := ref
			seen := map[blkRef]bool{cur: true}
			for {
				nxt, ok := paraNext[cur]
				if !ok || seen[nxt] {
					break
				}
				seen[nxt] = true
				if nxt.pageIdx >= 0 && nxt.pageIdx < len(r.Pages) &&
					nxt.blockIdx >= 0 && nxt.blockIdx < len(r.Pages[nxt.pageIdx].Blocks) {
					nxtPg := r.Pages[nxt.pageIdx]
					chainTexts = append(chainTexts, nxtPg.Blocks[nxt.blockIdx].Text)
					nxtPageNum := officeReportPageIndex(nxtPg, nxt.pageIdx)
					if len(chainPages) == 0 || chainPages[len(chainPages)-1] != nxtPageNum {
						chainPages = append(chainPages, nxtPageNum)
					}
				}
				cur = nxt
			}

			var fullTxt string
			if len(chainTexts) == 1 {
				fullTxt = rawTxt
			} else {
				fullTxt = joinWrappedLineTexts(chainTexts)
			}
			if fullTxt == "" {
				continue
			}

			parts := splitTextWithOverlap(fullTxt, opts.MaxChars, opts.OverlapChars)
			secPath := currentSectionPath()
			bbox := [4]float64{b.X, b.Y, b.W, b.H}
			for pi, part := range parts {
				if part == "" {
					continue
				}
				ch := RAGChunk{
					ID:          nextID(),
					Page:        pageNum,
					SectionPath: cloneStringSlice(secPath),
					Role:        "paragraph",
					Text:        part,
					Markdown:    part,
					BBox:        bbox,
				}
				if len(chainPages) > 1 {
					ch.Pages = append([]int(nil), chainPages...)
				}
				if len(parts) > 1 {
					ch.Metadata = map[string]string{
						"part": fmt.Sprintf("%d/%d", pi+1, len(parts)),
					}
				}
				chunks = append(chunks, ch)
			}
		}

		flushList()

		for _, tIdx := range tblOrder {
			if !emittedTbl[tIdx] {
				emitPageTable(tIdx)
			}
		}

		// Optional per-page KeyValues chunks.
		if opts.IncludeKeyValues && len(pg.KeyValues) > 0 {
			emitKeyValuesChunks(&chunks, pg.KeyValues, pageNum, currentSectionPath(), opts.MaxChars, nextID)
			lastHeading.active = false
		}

		// Per-page decoded Barcodes & QR codes chunks.
		for _, bc := range pg.Barcodes {
			txt := fmt.Sprintf("%s: %s", bc.Format, bc.Value)
			chunks = append(chunks, RAGChunk{
				ID:          nextID(),
				Page:        pageNum,
				SectionPath: currentSectionPath(),
				Role:        "barcode",
				Text:        txt,
				Markdown:    fmt.Sprintf("**%s**: %s", bc.Format, markdownCodeSpan(bc.Value)),
				BBox:        [4]float64{bc.X, bc.Y, bc.W, bc.H},
				Metadata: map[string]string{
					"format": bc.Format,
					"value":  bc.Value,
				},
			})
		}

		// Per-page detected mathematical formula chunks.
		for _, fmItem := range pg.Formulas {
			md := fmItem.Text
			if fmItem.LaTeX != "" {
				md = "$$\n" + fmItem.LaTeX + "\n$$"
			}
			meta := map[string]string{}
			if fmItem.LaTeX != "" {
				meta["latex"] = fmItem.LaTeX
			}
			if fmItem.Display {
				meta["display"] = "true"
			}
			chunks = append(chunks, RAGChunk{
				ID:          nextID(),
				Page:        pageNum,
				SectionPath: currentSectionPath(),
				Role:        "formula",
				Text:        fmItem.Text,
				Markdown:    md,
				BBox:        [4]float64{fmItem.X, fmItem.Y, fmItem.W, fmItem.H},
				Metadata:    meta,
			})
		}
	}

	// Emit any standalone MergedTables not represented in TablesDetail.
	for _, mt := range standaloneMerged {
		if len(mt.Rows) == 0 {
			continue
		}
		var spanPages []int
		for sp := mt.StartPage; sp <= mt.EndPage; sp++ {
			spanPages = append(spanPages, sp)
		}
		emitTableChunks(mt.Rows, mt.NumCols, mt.StartPage, spanPages, [4]float64{})
	}

	flushStandaloneHeading()
	return chunks
}

func emitKeyValuesChunks(chunks *[]RAGChunk, kvs []ConvertedKeyValue, pageNum int, secPath []string, maxChars int, nextID func() string) {
	var batch []ConvertedKeyValue
	var textB, mdB strings.Builder
	var bbox [4]float64
	hasBB := false

	flush := func() {
		if len(batch) == 0 {
			return
		}
		kvCopy := make([]ConvertedKeyValue, len(batch))
		copy(kvCopy, batch)
		*chunks = append(*chunks, RAGChunk{
			ID:          nextID(),
			Page:        pageNum,
			SectionPath: cloneStringSlice(secPath),
			Role:        "key_values",
			Text:        textB.String(),
			Markdown:    mdB.String(),
			BBox:        bbox,
			KeyValues:   kvCopy,
		})
		batch = nil
		textB.Reset()
		mdB.Reset()
		bbox = [4]float64{}
		hasBB = false
	}

	for _, kv := range kvs {
		k := cleanOCRProseText(strings.TrimSpace(kv.Key))
		v := cleanOCRProseText(strings.TrimSpace(kv.Value))
		if k == "" && v == "" {
			continue
		}
		plainLine := k + ": " + v
		mdLine := "- **" + k + "**: " + v
		sepLen := 0
		if textB.Len() > 0 {
			sepLen = 1
		}
		if len(batch) > 0 && utf8.RuneCountInString(textB.String())+sepLen+utf8.RuneCountInString(plainLine) > maxChars {
			flush()
		}
		if textB.Len() > 0 {
			textB.WriteByte('\n')
			mdB.WriteByte('\n')
		}
		textB.WriteString(plainLine)
		mdB.WriteString(mdLine)
		batch = append(batch, kv)
		kvBB := [4]float64{kv.X, kv.Y, kv.W, kv.H}
		if !hasBB {
			bbox = kvBB
			hasBB = true
		} else {
			bbox = unionBBox(bbox, kvBB)
		}
	}
	flush()
}

func ragHeadingLevel(role string) int {
	switch role {
	case "H1":
		return 1
	case "H2":
		return 2
	case "H3":
		return 3
	case "H4":
		return 4
	case "H5":
		return 5
	case "H6":
		return 6
	default:
		return 0
	}
}

func unionBBox(a, b [4]float64) [4]float64 {
	if a[2] <= 0 && a[3] <= 0 {
		return b
	}
	if b[2] <= 0 && b[3] <= 0 {
		return a
	}
	x0 := math.Min(a[0], b[0])
	y0 := math.Min(a[1], b[1])
	x1 := math.Max(a[0]+a[2], b[0]+b[2])
	y1 := math.Max(a[1]+a[3], b[1]+b[3])
	return [4]float64{x0, y0, x1 - x0, y1 - y0}
}

// splitTextWithOverlap splits text into chunks of at most maxChars runes
// without splitting mid-word, preserving up to overlapChars runes of
// word-aligned overlap between adjacent chunks.
func splitTextWithOverlap(text string, maxChars, overlapChars int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	runes := []rune(text)
	n := len(runes)
	if maxChars <= 0 || n <= maxChars {
		return []string{text}
	}
	if overlapChars < 0 {
		overlapChars = 0
	}
	if overlapChars >= maxChars {
		overlapChars = maxChars / 4
	}

	var out []string
	start := 0
	for start < n {
		// Skip leading whitespace.
		for start < n && unicode.IsSpace(runes[start]) {
			start++
		}
		if start >= n {
			break
		}
		if n-start <= maxChars {
			if piece := strings.TrimSpace(string(runes[start:])); piece != "" {
				out = append(out, piece)
			}
			break
		}

		limit := start + maxChars
		minPrefer := start + maxChars/2
		end := -1

		// 1. Prefer newline boundary in the second half of the window.
		for i := limit; i >= minPrefer; i-- {
			if runes[i] == '\n' {
				end = i
				break
			}
		}
		// 2. Prefer sentence boundary ('.', '!', '?') followed by space.
		if end < 0 {
			for i := limit; i >= minPrefer; i-- {
				if unicode.IsSpace(runes[i]) && i > start {
					prev := runes[i-1]
					if prev == '.' || prev == '!' || prev == '?' {
						end = i
						break
					}
				}
			}
		}
		// 3. Last whitespace at or before limit (guarantees no mid-word split).
		if end < 0 {
			for i := limit; i > start; i-- {
				if unicode.IsSpace(runes[i]) {
					end = i
					break
				}
			}
		}
		// 4. Single unbroken token exceeding maxChars: keep the whole token
		// intact rather than splitting mid-word.
		if end < 0 {
			end = limit
			for end < n && !unicode.IsSpace(runes[end]) {
				end++
			}
		}

		piece := strings.TrimSpace(string(runes[start:end]))
		if piece != "" {
			out = append(out, piece)
		}

		// Advance past whitespace after end.
		afterEnd := end
		for afterEnd < n && unicode.IsSpace(runes[afterEnd]) {
			afterEnd++
		}
		if afterEnd >= n {
			break
		}

		nextStart := afterEnd
		if overlapChars > 0 {
			target := end - overlapChars
			if target <= start {
				target = start + 1
			}
			// Snap target forward to a word boundary so overlap never begins mid-word.
			if target > 0 && target < afterEnd && !unicode.IsSpace(runes[target-1]) {
				for target < afterEnd && !unicode.IsSpace(runes[target]) {
					target++
				}
				for target < afterEnd && unicode.IsSpace(runes[target]) {
					target++
				}
			}
			if target > start && target < afterEnd {
				nextStart = target
			}
		}
		if nextStart <= start {
			nextStart = afterEnd
		}
		start = nextStart
	}

	return out
}

// splitMarkdownTableChunks renders rows as one or more valid GFM Markdown
// table chunks, repeating the header and separator row whenever a large table
// must be split across row boundaries to respect maxChars.
func splitMarkdownTableChunks(rows [][]string, numCols, maxChars int) []string {
	if len(rows) == 0 {
		return nil
	}
	full := formatMarkdownTable(rows, numCols)
	if full == "" {
		return nil
	}
	if maxChars <= 0 || utf8.RuneCountInString(full) <= maxChars || len(rows) <= 2 {
		return []string{full}
	}

	header := rows[0]
	var parts []string
	curRows := [][]string{header}
	for _, row := range rows[1:] {
		cand := append(curRows, row)
		rendered := formatMarkdownTable(cand, numCols)
		if len(curRows) > 1 && utf8.RuneCountInString(rendered) > maxChars {
			parts = append(parts, formatMarkdownTable(curRows, numCols))
			curRows = [][]string{header, row}
		} else {
			curRows = cand
		}
	}
	if len(curRows) > 1 {
		parts = append(parts, formatMarkdownTable(curRows, numCols))
	}
	return parts
}
