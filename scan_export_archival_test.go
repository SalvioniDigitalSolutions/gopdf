package gopdf

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"image"
	"image/color"
	"image/png"
	"io"
	"strings"
	"testing"
)

func mustEncodeTestPNG(t *testing.T, w, h int, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode failed: %v", err)
	}
	return buf.Bytes()
}

func assertValidXMLDocument(t *testing.T, label, doc string) {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(doc))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatalf("%s is not well-formed XML: %v\n--- snippet ---\n%s", label, err, doc)
		}
	}
}

func TestHOCRFromBlocksAndWords(t *testing.T) {
	report := &ScanConvertReport{
		TotalPages: 2,
		Pages: []PageConvertReport{
			{
				Page:           0,
				DetectedScript: "Latin",
				Blocks: []ConvertedBlock{
					{
						Role:     "H1",
						Text:     "Archival Report & Summary",
						X:        72,
						Y:        60,
						W:        300,
						H:        24,
						FontSize: 18,
						Lines:    1,
					},
					{
						Role:     "P",
						Text:     "Line one text\nLine two blur\x00red",
						X:        72,
						Y:        100,
						W:        260,
						H:        32,
						FontSize: 12,
						Lines:    2,
					},
				},
				LowConfidenceWords: []LowConfidenceWord{
					{Text: "blurred", Confidence: 0.42, X: 180, Y: 116, W: 70, H: 16},
				},
			},
			{
				Page:           1,
				DetectedScript: "Arabic",
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Second page body", X: 72, Y: 80, W: 200, H: 16, FontSize: 11, Lines: 1},
				},
			},
		},
	}

	// 1. Synthesized word-level hOCR via report.HOCR()
	hocr := report.HOCR()
	assertValidXMLDocument(t, "HOCR()", hocr)

	for _, want := range []string{
		`xmlns="http://www.w3.org/1999/xhtml"`,
		`name="ocr-capabilities" content="ocr_page ocr_carea ocr_par ocr_line ocrx_word"`,
		`class="ocr_page" id="page_1"`,
		`ppageno 0`,
		`class="ocr_page" id="page_2"`,
		`ppageno 1`,
		`class="ocr_carea"`,
		`class="ocr_par"`,
		`class="ocr_line"`,
		`class="ocrx_word"`,
		`Archival`,
		`&amp;`,
		`x_wconf 42`,
		`x_wconf 95`,
		`lang="ar"`,
	} {
		if !strings.Contains(hocr, want) {
			t.Errorf("HOCR() missing expected fragment %q\nfull output:\n%s", want, hocr)
		}
	}

	// 2. Explicit ConvertedWord boxes via renderHOCR
	pageWords := [][]ConvertedWord{
		{
			{Text: "Exact", X: 72, Y: 100, W: 44, H: 14, Confidence: 0.98},
			{Text: "Word", X: 122, Y: 100, W: 38, H: 14, Confidence: 0.87},
			{Text: "Outside", X: 400, Y: 500, W: 55, H: 15, Confidence: 0.73},
		},
		{
			{Text: "PageTwo", X: 80, Y: 90, W: 60, H: 14, Confidence: 0.91},
		},
	}
	hocrExact := renderHOCR(report, pageWords)
	assertValidXMLDocument(t, "renderHOCR(exact)", hocrExact)
	for _, want := range []string{
		`title="bbox 72 100 116 114; x_wconf 98">Exact</span>`,
		`title="bbox 122 100 160 114; x_wconf 87">Word</span>`,
		`title="bbox 400 500 455 515; x_wconf 73">Outside</span>`,
		`title="bbox 80 90 140 104; x_wconf 91">PageTwo</span>`,
	} {
		if !strings.Contains(hocrExact, want) {
			t.Errorf("renderHOCR(exact) missing %q\noutput:\n%s", want, hocrExact)
		}
	}

	// 3. Nil report should still return valid empty hOCR XHTML.
	emptyHOCR := (*ScanConvertReport)(nil).HOCR()
	assertValidXMLDocument(t, "nil HOCR()", emptyHOCR)
}

func TestALTOv4FromBlocksAndWords(t *testing.T) {
	type altoString struct {
		ID      string `xml:"ID,attr"`
		Content string `xml:"CONTENT,attr"`
		HPOS    string `xml:"HPOS,attr"`
		VPOS    string `xml:"VPOS,attr"`
		Width   string `xml:"WIDTH,attr"`
		Height  string `xml:"HEIGHT,attr"`
		WC      string `xml:"WC,attr"`
	}
	type altoTextLine struct {
		ID      string       `xml:"ID,attr"`
		Strings []altoString `xml:"String"`
	}
	type altoTextBlock struct {
		ID    string         `xml:"ID,attr"`
		Lines []altoTextLine `xml:"TextLine"`
	}
	type altoPage struct {
		ID         string `xml:"ID,attr"`
		PhysImgNr  int    `xml:"PHYSICAL_IMG_NR,attr"`
		Width      string `xml:"WIDTH,attr"`
		Height     string `xml:"HEIGHT,attr"`
		PrintSpace struct {
			Blocks []altoTextBlock `xml:"TextBlock"`
		} `xml:"PrintSpace"`
	}
	type altoDoc struct {
		XMLName     xml.Name `xml:"http://www.loc.gov/standards/alto/ns-v4# alto"`
		Description struct {
			Unit string `xml:"MeasurementUnit"`
		} `xml:"Description"`
		Layout struct {
			Pages []altoPage `xml:"Page"`
		} `xml:"Layout"`
	}

	report := &ScanConvertReport{
		TotalPages: 1,
		Pages: []PageConvertReport{
			{
				Page: 0,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Hello <ALTO> world", X: 72, Y: 100, W: 180, H: 14, FontSize: 12, Lines: 1},
				},
			},
		},
	}

	// 1. Synthesized ALTO via report.ALTO()
	altoXML := report.ALTO()
	assertValidXMLDocument(t, "ALTO()", altoXML)

	var parsed altoDoc
	if err := xml.Unmarshal([]byte(altoXML), &parsed); err != nil {
		t.Fatalf("xml.Unmarshal(ALTO) failed: %v\n%s", err, altoXML)
	}
	if parsed.Description.Unit != "pixel" {
		t.Errorf("MeasurementUnit = %q, want pixel", parsed.Description.Unit)
	}
	if len(parsed.Layout.Pages) != 1 || parsed.Layout.Pages[0].PhysImgNr != 1 {
		t.Fatalf("expected 1 ALTO page with PHYSICAL_IMG_NR=1, got %+v", parsed.Layout.Pages)
	}
	blocks := parsed.Layout.Pages[0].PrintSpace.Blocks
	if len(blocks) != 1 || len(blocks[0].Lines) != 1 || len(blocks[0].Lines[0].Strings) != 3 {
		t.Fatalf("unexpected ALTO hierarchy: %+v", blocks)
	}
	if got := blocks[0].Lines[0].Strings[1].Content; got != "<ALTO>" {
		t.Errorf("string[1] CONTENT = %q, want <ALTO>", got)
	}

	// 2. Explicit ConvertedWord input via renderALTO
	words := [][]ConvertedWord{
		{
			{Text: "Invoice", X: 50, Y: 80, W: 64, H: 16, Confidence: 0.99},
			{Text: "#42", X: 120, Y: 80, W: 30, H: 16, Confidence: 0.84},
		},
	}
	altoExact := renderALTO(report, words)
	assertValidXMLDocument(t, "renderALTO(exact)", altoExact)

	var parsedExact altoDoc
	if err := xml.Unmarshal([]byte(altoExact), &parsedExact); err != nil {
		t.Fatalf("xml.Unmarshal(renderALTO) failed: %v", err)
	}
	strs := parsedExact.Layout.Pages[0].PrintSpace.Blocks[0].Lines[0].Strings
	if len(strs) != 2 {
		t.Fatalf("expected 2 ALTO Strings, got %d", len(strs))
	}
	if strs[0].Content != "Invoice" || strs[0].HPOS != "50" || strs[0].VPOS != "80" || strs[0].Width != "64" || strs[0].Height != "16" || strs[0].WC != "0.99" {
		t.Errorf("unexpected first ALTO String: %+v", strs[0])
	}
	if strs[1].Content != "#42" || strs[1].WC != "0.84" {
		t.Errorf("unexpected second ALTO String: %+v", strs[1])
	}
	if !strings.Contains(altoExact, `<SP WIDTH="6" VPOS="80" HPOS="114"/>`) {
		t.Errorf("expected <SP> element between words in ALTO output:\n%s", altoExact)
	}

	// 3. Nil report safety
	assertValidXMLDocument(t, "nil ALTO()", (*ScanConvertReport)(nil).ALTO())
}

func TestEPUB3RoundTripAndCompliance(t *testing.T) {
	figPNG := mustEncodeTestPNG(t, 24, 16, color.NRGBA{R: 30, G: 100, B: 200, A: 255})

	report := &ScanConvertReport{
		TotalPages: 2,
		Pages: []PageConvertReport{
			{
				Page:           0,
				DetectedScript: "Latin",
				Blocks: []ConvertedBlock{
					{Role: "Header", Text: "Running Header 1", X: 72, Y: 20, W: 200, H: 12},
					{Role: "H1", Text: "Quarterly Review", X: 72, Y: 60, W: 300, H: 24},
					{Role: "P", Text: "Revenue rose sharply¹ and see https://example.com for details.", X: 72, Y: 100, W: 400, H: 20},
					{Role: "LI", Text: "- First bullet item", X: 80, Y: 130, W: 200, H: 14},
					{Role: "LI", Text: "- Second bullet item", X: 80, Y: 146, W: 200, H: 14},
					{Role: "Note", Text: "1 Audited GAAP basis.", X: 72, Y: 700, W: 240, H: 12},
					{Role: "Footer", Text: "Page 1", X: 280, Y: 760, W: 60, H: 12},
				},
				TablesDetail: []ConvertedTable{
					{
						X: 72, Y: 180, W: 400, H: 80,
						NumRows: 2, NumCols: 2,
						Rows: [][]string{
							{"Metric", "Value\x07"},
							{"Net Income", "$1.2M"},
						},
						Spans: []TableCellSpan{
							{Row: 0, Col: 0, RowSpan: 1, ColSpan: 1, Text: "Metric", IsHeader: true},
							{Row: 0, Col: 1, RowSpan: 1, ColSpan: 1, Text: "Value\x07", IsHeader: true},
							{Row: 1, Col: 0, RowSpan: 1, ColSpan: 2, Text: "Combined $1.2M", IsHeader: false},
						},
					},
				},
				FiguresDetail: []ConvertedFigure{
					{
						Page: 0, Index: 0, X: 72, Y: 290, W: 180, H: 120,
						PixelW: 24, PixelH: 16,
						Caption: "Figure 1: Revenue trend",
						AltText: "Revenue trend chart",
						PNG:     figPNG,
					},
				},
				Footnotes: []ConvertedFootnote{
					{Marker: "1", Text: "Audited GAAP basis.", BlockIndex: 5, RefBlockIndex: 2},
				},
			},
			{
				Page:           1,
				DetectedScript: "Latin",
				Blocks: []ConvertedBlock{
					{Role: "H2", Text: "Appendix & Notes", X: 72, Y: 60, W: 220, H: 18},
					{Role: "P", Text: "Supplemental methodology [2].", X: 72, Y: 95, W: 300, H: 16},
				},
				Footnotes: []ConvertedFootnote{
					{Marker: "2", Text: "Standalone footnote without Note block.", BlockIndex: -1, RefBlockIndex: 1},
				},
			},
		},
	}

	if err := report.WriteEPUB(nil); err == nil {
		t.Fatal("WriteEPUB(nil) should return an error")
	}

	epubBytes, err := report.EPUB()
	if err != nil {
		t.Fatalf("EPUB() failed: %v", err)
	}

	// Verify OCF magic offset: uncompressed "mimetype" right after 30-byte LFH + 8-byte filename = offset 38.
	if idx := bytes.Index(epubBytes, []byte("application/epub+zip")); idx != 38 {
		t.Errorf("mimetype payload offset = %d, want 38 (uncompressed first entry with no extra fields)", idx)
	}

	zr, err := zip.NewReader(bytes.NewReader(epubBytes), int64(len(epubBytes)))
	if err != nil {
		t.Fatalf("zip.NewReader(EPUB) failed: %v", err)
	}
	if len(zr.File) == 0 {
		t.Fatal("EPUB archive has no entries")
	}
	if zr.File[0].Name != "mimetype" {
		t.Fatalf("first ZIP entry = %q, want mimetype", zr.File[0].Name)
	}
	if zr.File[0].Method != zip.Store {
		t.Errorf("mimetype Method = %d, want zip.Store (%d)", zr.File[0].Method, zip.Store)
	}

	entries := make(map[string][]byte, len(zr.File))
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("opening %s: %v", f.Name, err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("reading %s: %v", f.Name, err)
		}
		entries[f.Name] = data
	}

	if string(entries["mimetype"]) != "application/epub+zip" {
		t.Errorf("mimetype content = %q, want application/epub+zip", string(entries["mimetype"]))
	}

	requiredFiles := []string{
		"META-INF/container.xml",
		"OEBPS/content.opf",
		"OEBPS/nav.xhtml",
		"OEBPS/style.css",
		"OEBPS/page1.xhtml",
		"OEBPS/page2.xhtml",
		"OEBPS/images/fig1.png",
	}
	for _, name := range requiredFiles {
		if len(entries[name]) == 0 {
			t.Fatalf("missing or empty EPUB entry %q", name)
		}
	}

	// Validate XML well-formedness of every XML/XHTML/OPF file.
	for _, xmlName := range []string{
		"META-INF/container.xml",
		"OEBPS/content.opf",
		"OEBPS/nav.xhtml",
		"OEBPS/page1.xhtml",
		"OEBPS/page2.xhtml",
	} {
		assertValidXMLDocument(t, xmlName, string(entries[xmlName]))
	}

	// Verify container.xml points to OEBPS/content.opf
	if !strings.Contains(string(entries["META-INF/container.xml"]), `full-path="OEBPS/content.opf"`) {
		t.Errorf("container.xml missing OEBPS/content.opf reference")
	}

	// Verify OPF package metadata, manifest, and spine.
	opf := string(entries["OEBPS/content.opf"])
	for _, want := range []string{
		`version="3.0"`,
		`<dc:title>Quarterly Review</dc:title>`,
		`<dc:language>en</dc:language>`,
		`dcterms:modified`,
		`id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"`,
		`id="css" href="style.css" media-type="text/css"`,
		`id="page1" href="page1.xhtml"`,
		`id="page2" href="page2.xhtml"`,
		`id="fig1" href="images/fig1.png" media-type="image/png"`,
		`<itemref idref="page1"/>`,
		`<itemref idref="page2"/>`,
	} {
		if !strings.Contains(opf, want) {
			t.Errorf("OEBPS/content.opf missing %q\n%s", want, opf)
		}
	}

	// Verify nav.xhtml lists both chapters.
	nav := string(entries["OEBPS/nav.xhtml"])
	if !strings.Contains(nav, `href="page1.xhtml">Quarterly Review</a>`) ||
		!strings.Contains(nav, `href="page2.xhtml">Appendix &amp; Notes</a>`) {
		t.Errorf("nav.xhtml missing expected TOC links:\n%s", nav)
	}

	// Verify page1.xhtml content: semantic table with colspan, embedded figure, clickable footnote, skipped header/footer.
	p1 := string(entries["OEBPS/page1.xhtml"])
	for _, want := range []string{
		`<h1>Quarterly Review</h1>`,
		`<a href="https://example.com">https://example.com</a>`,
		`href="#fn-p1-1"`,
		`id="fn-p1-1"`,
		`epub:type="noteref"`,
		`epub:type="footnote"`,
		`colspan="2"`,
		`<img src="images/fig1.png" alt="Revenue trend chart" width="24" height="16"/>`,
		`<figcaption>Figure 1: Revenue trend</figcaption>`,
		`<li>First bullet item</li>`,
	} {
		if !strings.Contains(p1, want) {
			t.Errorf("page1.xhtml missing %q\n%s", want, p1)
		}
	}
	if strings.Contains(p1, "Running Header 1") {
		t.Errorf("page1.xhtml should omit running Header block")
	}

	// Verify page2.xhtml emits standalone footnote target for [2].
	p2 := string(entries["OEBPS/page2.xhtml"])
	if !strings.Contains(p2, `href="#fn-p2-2"`) || !strings.Contains(p2, `id="fn-p2-2"`) {
		t.Errorf("page2.xhtml missing clickable footnote link/target:\n%s", p2)
	}

	// Verify embedded PNG decodes accurately.
	decodedImg, err := png.Decode(bytes.NewReader(entries["OEBPS/images/fig1.png"]))
	if err != nil {
		t.Fatalf("png.Decode(OEBPS/images/fig1.png) failed: %v", err)
	}
	if decodedImg.Bounds().Dx() != 24 || decodedImg.Bounds().Dy() != 16 {
		t.Errorf("decoded figure dims = %dx%d, want 24x16", decodedImg.Bounds().Dx(), decodedImg.Bounds().Dy())
	}

	// Verify empty/nil report still builds a valid EPUB 3 archive.
	nilBytes, err := (*ScanConvertReport)(nil).EPUB()
	if err != nil || len(nilBytes) == 0 {
		t.Fatalf("nil report EPUB() failed: err=%v len=%d", err, len(nilBytes))
	}
}
