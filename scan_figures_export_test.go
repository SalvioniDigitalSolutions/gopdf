package gopdf

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"image"
	"image/color"
	"image/png"
	"io"
	"strings"
	"testing"
)

func makeCheckerboardNRGBA(w, h int, c1, c2 color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if (x+y)%2 == 0 {
				img.SetNRGBA(x, y, c1)
			} else {
				img.SetNRGBA(x, y, c2)
			}
		}
	}
	return img
}

func makeSolidNRGBA(w, h int, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

func validateXMLString(t *testing.T, label, data string) {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(data))
	for {
		if _, err := dec.Token(); err != nil {
			if err == io.EOF {
				return
			}
			t.Fatalf("invalid XML in %s: %v\n%s", label, err, data)
		}
	}
}

// ===========================================================================
// 1. ConvertedFigure JSON Serialization & PNG Encoding / Downscaling
// ===========================================================================

func TestConvertedFigureJSONOmitsPNGAndPreservesMetadata(t *testing.T) {
	pngBytes, pw, ph, err := encodeConvertedFigurePNG(makeSolidNRGBA(64, 48, color.NRGBA{R: 30, G: 110, B: 200, A: 255}), 1200)
	if err != nil {
		t.Fatalf("encodeConvertedFigurePNG failed: %v", err)
	}

	fig := ConvertedFigure{
		Page:    2,
		Index:   1,
		X:       72.5,
		Y:       140.25,
		W:       240,
		H:       180,
		PixelW:  pw,
		PixelH:  ph,
		Caption: "Figure 2: Quarterly revenue",
		AltText: "Figure 2: Quarterly revenue",
		PNG:     pngBytes,
	}

	raw, err := json.Marshal(fig)
	if err != nil {
		t.Fatalf("json.Marshal(ConvertedFigure): %v", err)
	}
	js := string(raw)

	for _, want := range []string{
		`"page":2`,
		`"index":1`,
		`"x":72.5`,
		`"y":140.25`,
		`"w":240`,
		`"h":180`,
		`"pixel_w":64`,
		`"pixel_h":48`,
		`"caption":"Figure 2: Quarterly revenue"`,
		`"alt_text":"Figure 2: Quarterly revenue"`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("ConvertedFigure JSON missing %s:\n%s", want, js)
		}
	}

	// PNG must NEVER be serialized into JSON.
	if strings.Contains(strings.ToLower(js), "png") || strings.Contains(js, base64.StdEncoding.EncodeToString(pngBytes)) {
		t.Errorf("ConvertedFigure JSON leaked PNG field/bytes:\n%s", js)
	}

	// Verify omitempty drops optional fields when zero/empty.
	minimal := ConvertedFigure{Page: 0, Index: 0, X: 10, Y: 20, W: 100, H: 50, PNG: pngBytes}
	minRaw, err := json.Marshal(minimal)
	if err != nil {
		t.Fatalf("json.Marshal(minimal): %v", err)
	}
	minJS := string(minRaw)
	for _, forbidden := range []string{`"pixel_w"`, `"pixel_h"`, `"caption"`, `"alt_text"`, `"PNG"`, `"png"`} {
		if strings.Contains(minJS, forbidden) {
			t.Errorf("minimal ConvertedFigure JSON unexpectedly contains %s: %s", forbidden, minJS)
		}
	}
}

func TestConvertedFigureEncodePNGAndDownscale(t *testing.T) {
	// Error cases: nil and empty images.
	if _, _, _, err := encodeConvertedFigurePNG(nil, 1200); err == nil {
		t.Error("expected error for nil image")
	}
	if _, _, _, err := encodeConvertedFigurePNG(image.NewNRGBA(image.Rect(0, 0, 0, 0)), 1200); err == nil {
		t.Error("expected error for empty image")
	}

	// Small image: encoded without scaling, exact dimensions & pixel values preserved.
	small := makeSolidNRGBA(160, 100, color.NRGBA{R: 12, G: 180, B: 95, A: 255})
	smallPNG, sw, sh, err := encodeConvertedFigurePNG(small, 1200)
	if err != nil {
		t.Fatalf("small encode failed: %v", err)
	}
	if sw != 160 || sh != 100 {
		t.Fatalf("small dims = %dx%d, want 160x100", sw, sh)
	}
	decSmall, err := png.Decode(bytes.NewReader(smallPNG))
	if err != nil {
		t.Fatalf("png.Decode(small): %v", err)
	}
	if decSmall.Bounds().Dx() != 160 || decSmall.Bounds().Dy() != 100 {
		t.Fatalf("decoded small bounds = %v, want 160x100", decSmall.Bounds())
	}
	gotC := color.NRGBAModel.Convert(decSmall.At(80, 50)).(color.NRGBA)
	if gotC != (color.NRGBA{R: 12, G: 180, B: 95, A: 255}) {
		t.Errorf("decoded small pixel = %+v, want {12 180 95 255}", gotC)
	}

	// Oversized landscape checkerboard with maxDim=0 (default 1200):
	// 2400x1200 -> 1200x600 via exact-area averaging (black/white checkerboard averages to mid-gray ~127-128).
	checker := makeCheckerboardNRGBA(2400, 1200, color.NRGBA{R: 0, G: 0, B: 0, A: 255}, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
	scaledPNG, ow, oh, err := encodeConvertedFigurePNG(checker, 0)
	if err != nil {
		t.Fatalf("oversized landscape encode failed: %v", err)
	}
	if ow != 1200 || oh != 600 {
		t.Fatalf("scaled landscape dims = %dx%d, want 1200x600", ow, oh)
	}
	decScaled, err := png.Decode(bytes.NewReader(scaledPNG))
	if err != nil {
		t.Fatalf("png.Decode(scaled): %v", err)
	}
	if decScaled.Bounds().Dx() != 1200 || decScaled.Bounds().Dy() != 600 {
		t.Fatalf("decoded scaled bounds = %v, want 1200x600", decScaled.Bounds())
	}
	mid := color.NRGBAModel.Convert(decScaled.At(600, 300)).(color.NRGBA)
	if mid.R < 124 || mid.R > 131 || mid.G < 124 || mid.G > 131 || mid.B < 124 || mid.B > 131 {
		t.Errorf("expected area-averaged checkerboard pixel near 128, got %+v", mid)
	}

	// Oversized portrait image with custom maxDim=800: 400x1600 -> 200x800.
	portrait := makeSolidNRGBA(400, 1600, color.NRGBA{R: 200, G: 50, B: 50, A: 255})
	portPNG, pw, ph, err := encodeConvertedFigurePNG(portrait, 800)
	if err != nil {
		t.Fatalf("portrait encode failed: %v", err)
	}
	if pw != 200 || ph != 800 {
		t.Fatalf("portrait dims = %dx%d, want 200x800", pw, ph)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(portPNG))
	if err != nil {
		t.Fatalf("png.DecodeConfig(portrait): %v", err)
	}
	if cfg.Width != 200 || cfg.Height != 800 {
		t.Errorf("portrait PNG header = %dx%d, want 200x800", cfg.Width, cfg.Height)
	}

	// Sub-image with non-zero origin should encode cleanly.
	sub := small.SubImage(image.Rect(20, 10, 100, 70)).(*image.NRGBA)
	subPNG, subW, subH, err := encodeConvertedFigurePNG(sub, 1200)
	if err != nil {
		t.Fatalf("sub-image encode failed: %v", err)
	}
	if subW != 80 || subH != 60 {
		t.Fatalf("sub-image dims = %dx%d, want 80x60", subW, subH)
	}
	subCfg, err := png.DecodeConfig(bytes.NewReader(subPNG))
	if err != nil {
		t.Fatalf("png.DecodeConfig(sub): %v", err)
	}
	if subCfg.Width != 80 || subCfg.Height != 60 {
		t.Errorf("sub-image PNG header = %dx%d, want 80x60", subCfg.Width, subCfg.Height)
	}
}

// ===========================================================================
// 2. Caption-to-Figure 1-to-1 Linking
// ===========================================================================

func TestConvertedFigureLinkCaptions(t *testing.T) {
	figs := []ConvertedFigure{
		// Fig 0: matched by explicit "figure" caption directly below it
		{Page: 1, Index: 0, X: 72, Y: 80, W: 220, H: 120},
		// Fig 1: matched by explicit "figure" caption directly above it
		{Page: 1, Index: 1, X: 320, Y: 100, W: 220, H: 120},
		// Fig 2: already-matched table caption nearby (ignored), unmatched caption 20pt below (matches!)
		{Page: 1, Index: 2, X: 72, Y: 320, W: 240, H: 120},
		// Fig 3: no eligible caption within 80pt -> fallback AltText "Figure 4 on page 2"
		{Page: 1, Index: 3, X: 72, Y: 560, W: 200, H: 100},
	}

	caps := []ConvertedCaption{
		// Cap 0: explicit figure caption below Fig 0
		{Kind: "figure", Label: "Figure 1", Text: "Revenue growth by quarter", TargetIndex: -1, BlockIndex: 2, X: 72, Y: 208, W: 210, H: 14},
		// Cap 1: explicit figure caption above Fig 1
		{Kind: "figure", Label: "Fig. 2", Text: "Latency distribution", TargetIndex: -1, BlockIndex: 4, X: 320, Y: 78, W: 200, H: 14},
		// Cap 2: already-matched table caption right above Fig 2 (TargetIndex: 0) -> MUST NOT be stolen!
		{Kind: "table", Label: "Table 1", Text: "Already linked table", TargetIndex: 0, BlockIndex: 5, X: 72, Y: 300, W: 220, H: 14},
		// Cap 3: unmatched generic caption 20pt below Fig 2 -> SHOULD match Fig 2!
		{Kind: "", Label: "", Text: "System topology diagram", TargetIndex: -1, BlockIndex: 7, X: 72, Y: 460, W: 220, H: 14},
		// Cap 4: unmatched caption 110pt below Fig 3 (> 80pt) -> MUST NOT match!
		{Kind: "", Label: "", Text: "Too far away caption", TargetIndex: -1, BlockIndex: 9, X: 72, Y: 770, W: 200, H: 14},
		// Cap 5: unmatched caption in another column beside Fig 3 (hGap > 24pt) -> MUST NOT match!
		{Kind: "", Label: "", Text: "Other column note", TargetIndex: -1, BlockIndex: 10, X: 340, Y: 600, W: 180, H: 14},
	}

	linkCaptionsToFigures(figs, caps)

	// Fig 0 <-> Cap 0
	if figs[0].Caption != "Figure 1: Revenue growth by quarter" || figs[0].AltText != "Figure 1: Revenue growth by quarter" {
		t.Errorf("fig[0] = {Caption:%q AltText:%q}, want Figure 1 caption", figs[0].Caption, figs[0].AltText)
	}
	if caps[0].TargetIndex != 0 {
		t.Errorf("caps[0].TargetIndex = %d, want 0", caps[0].TargetIndex)
	}

	// Fig 1 <-> Cap 1
	if figs[1].Caption != "Fig. 2: Latency distribution" || figs[1].AltText != "Fig. 2: Latency distribution" {
		t.Errorf("fig[1] = {Caption:%q AltText:%q}, want Fig. 2 caption", figs[1].Caption, figs[1].AltText)
	}
	if caps[1].TargetIndex != 1 {
		t.Errorf("caps[1].TargetIndex = %d, want 1", caps[1].TargetIndex)
	}

	// Cap 2 (matched table caption) must remain untouched at TargetIndex 0.
	if caps[2].TargetIndex != 0 {
		t.Errorf("caps[2].TargetIndex = %d, want 0 (table caption must not be stolen)", caps[2].TargetIndex)
	}

	// Fig 2 <-> Cap 3
	if figs[2].Caption != "System topology diagram" || figs[2].AltText != "System topology diagram" {
		t.Errorf("fig[2] = {Caption:%q AltText:%q}, want System topology diagram", figs[2].Caption, figs[2].AltText)
	}
	if caps[3].TargetIndex != 2 {
		t.Errorf("caps[3].TargetIndex = %d, want 2", caps[3].TargetIndex)
	}

	// Fig 3 unmatched: Caption stays empty, AltText falls back to "Figure 4 on page 2".
	if figs[3].Caption != "" {
		t.Errorf("fig[3].Caption = %q, want empty", figs[3].Caption)
	}
	if figs[3].AltText != "Figure 4 on page 2" {
		t.Errorf("fig[3].AltText = %q, want %q", figs[3].AltText, "Figure 4 on page 2")
	}
	if caps[4].TargetIndex != -1 || caps[5].TargetIndex != -1 {
		t.Errorf("unmatched caps TargetIndex = (%d, %d), want (-1, -1)", caps[4].TargetIndex, caps[5].TargetIndex)
	}
}

func TestConvertedFigureLinkCaptionsOneToOneCompetition(t *testing.T) {
	figs := []ConvertedFigure{
		{Page: 0, Index: 0, X: 72, Y: 100, W: 300, H: 150},
	}
	caps := []ConvertedCaption{
		// Farther figure caption (45pt below)
		{Kind: "figure", Label: "Figure 1", Text: "Farther caption", TargetIndex: -1, X: 72, Y: 295, W: 300, H: 14},
		// Closer figure caption (10pt below)
		{Kind: "figure", Label: "Figure 2", Text: "Closer caption", TargetIndex: -1, X: 72, Y: 260, W: 300, H: 14},
	}

	linkCaptionsToFigures(figs, caps)

	if figs[0].Caption != "Figure 2: Closer caption" {
		t.Errorf("fig[0].Caption = %q, want closer caption", figs[0].Caption)
	}
	if caps[1].TargetIndex != 0 {
		t.Errorf("caps[1].TargetIndex = %d, want 0", caps[1].TargetIndex)
	}
	if caps[0].TargetIndex != -1 {
		t.Errorf("caps[0].TargetIndex = %d, want -1 (1-to-1)", caps[0].TargetIndex)
	}
}

// ===========================================================================
// 3. OOXML DOCX Drawing Embedding, Rels & Content Types
// ===========================================================================

func TestDOCXFigureParagraphXMLAndEMUClamping(t *testing.T) {
	// Case 1: Normal size (200pt x 100pt -> 2540000 x 1270000 EMU) with caption & special XML chars.
	item := docxMediaItem{
		RelID:    "rId3",
		FileName: "media/figure1.png",
		WidthPt:  200,
		HeightPt: 100,
		AltText:  `Architecture "A & B" <v2>`,
		Caption:  "Figure 1: System <A & B>\nSecond line",
	}
	xmlFrag := buildDOCXFigureParagraphXML(item, 7)

	wrapped := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>` +
		xmlFrag + `</w:body></w:document>`
	validateXMLString(t, "DOCX figure paragraph with caption", wrapped)

	for _, want := range []string{
		`<w:drawing>`,
		`<wp:inline `,
		`<wp:extent cx="2540000" cy="1270000"/>`,
		`<wp:docPr id="7" name="figure1.png" descr="Architecture &quot;A &amp; B&quot; &lt;v2&gt;"/>`,
		`uri="http://schemas.openxmlformats.org/drawingml/2006/picture"`,
		`<a:blip r:embed="rId3"/>`,
		`<a:stretch><a:fillRect/></a:stretch>`,
		`<a:ext cx="2540000" cy="1270000"/>`,
		`<a:prstGeom prst="rect">`,
		`<w:keepNext/>`,
		`<w:i/>`,
		`Figure 1: System &lt;A &amp; B&gt;`,
		`<w:br/>`,
		`Second line`,
	} {
		if !strings.Contains(xmlFrag, want) {
			t.Errorf("figure paragraph XML missing %q:\n%s", want, xmlFrag)
		}
	}
	if gotP := strings.Count(xmlFrag, "<w:p>"); gotP != 2 {
		t.Errorf("expected 2 <w:p> paragraphs (image + caption), got %d", gotP)
	}

	// Case 2: Oversized width (936pt x 468pt -> clamped to 468pt x 234pt = 5943600 x 2971800 EMU).
	wide := docxMediaItem{
		RelID:    "rId4",
		FileName: "wide.png",
		WidthPt:  936,
		HeightPt: 468,
		AltText:  "Wide diagram",
		Caption:  "",
	}
	wideXML := buildDOCXFigureParagraphXML(wide, 2)
	validateXMLString(t, "DOCX wide figure", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`+wideXML+`</w:body></w:document>`)

	if !strings.Contains(wideXML, `<wp:extent cx="5943600" cy="2971800"/>`) {
		t.Errorf("expected clamped 6.5in EMU extent (5943600x2971800), got:\n%s", wideXML)
	}
	if !strings.Contains(wideXML, `<a:ext cx="5943600" cy="2971800"/>`) {
		t.Errorf("expected matching clamped <a:ext> EMU (5943600x2971800), got:\n%s", wideXML)
	}
	if strings.Count(wideXML, "<w:p>") != 1 {
		t.Errorf("expected exactly 1 <w:p> when Caption is empty, got %d", strings.Count(wideXML, "<w:p>"))
	}
	if strings.Contains(wideXML, "<w:i/>") {
		t.Errorf("did not expect italic caption run when Caption is empty")
	}

	// Case 3: Missing WidthPt/HeightPt falls back to PNG config dimensions cleanly.
	pngBytes, _, _, err := encodeConvertedFigurePNG(makeSolidNRGBA(320, 160, color.NRGBA{R: 10, G: 20, B: 30, A: 255}), 1200)
	if err != nil {
		t.Fatalf("encode fallback png: %v", err)
	}
	fallbackXML := buildDOCXFigureParagraphXML(docxMediaItem{RelID: "rId5", PNG: pngBytes}, 0)
	validateXMLString(t, "DOCX fallback extent", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`+fallbackXML+`</w:body></w:document>`)
	// 320px @ 96dpi = 240pt = 3048000 EMU; 160px @ 96dpi = 120pt = 1524000 EMU; docPrID clamped to 1.
	if !strings.Contains(fallbackXML, `<wp:extent cx="3048000" cy="1524000"/>`) || !strings.Contains(fallbackXML, `<wp:docPr id="1"`) {
		t.Errorf("unexpected PNG fallback extent/docPrID:\n%s", fallbackXML)
	}
}

func TestDOCXFigureRelsContentTypesAndZipAssembly(t *testing.T) {
	// 1. Empty media rels.
	emptyRels := buildDOCXDocumentRelsXML(nil)
	validateXMLString(t, "empty document.xml.rels", emptyRels)
	if !strings.Contains(emptyRels, `Target="styles.xml"`) || !strings.Contains(emptyRels, `Target="numbering.xml"`) {
		t.Errorf("empty rels missing styles/numbering:\n%s", emptyRels)
	}
	if strings.Contains(emptyRels, docxRelTypeImage) {
		t.Errorf("empty rels should not contain image relationship:\n%s", emptyRels)
	}

	// 2. Content types with and without PNG.
	ctNoPNG := buildDOCXContentTypesXML(false)
	validateXMLString(t, "[Content_Types].xml no PNG", ctNoPNG)
	if strings.Contains(ctNoPNG, `Extension="png"`) {
		t.Errorf("Content_Types(false) should not declare png:\n%s", ctNoPNG)
	}
	ctWithPNG := buildDOCXContentTypesXML(true)
	validateXMLString(t, "[Content_Types].xml with PNG", ctWithPNG)
	if !strings.Contains(ctWithPNG, `<Default Extension="png" ContentType="image/png"/>`) {
		t.Errorf("Content_Types(true) missing png Default:\n%s", ctWithPNG)
	}

	// 3. Multi-image rels + complete DOCX ZIP package validation.
	png1, _, _, err := encodeConvertedFigurePNG(makeSolidNRGBA(120, 80, color.NRGBA{R: 40, G: 120, B: 210, A: 255}), 1200)
	if err != nil {
		t.Fatalf("encode png1: %v", err)
	}
	png2, _, _, err := encodeConvertedFigurePNG(makeSolidNRGBA(200, 100, color.NRGBA{R: 210, G: 90, B: 40, A: 255}), 1200)
	if err != nil {
		t.Fatalf("encode png2: %v", err)
	}

	media := []docxMediaItem{
		{RelID: "rId3", FileName: "figure1.png", PNG: png1, WidthPt: 180, HeightPt: 120, AltText: "Chart 1", Caption: "Figure 1: Revenue"},
		{RelID: "rId4", FileName: "media/figure2.png", PNG: png2, WidthPt: 300, HeightPt: 150, AltText: "Chart 2"},
	}

	relsXML := buildDOCXDocumentRelsXML(media)
	validateXMLString(t, "media document.xml.rels", relsXML)
	for _, want := range []string{
		`Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"`,
		`Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/numbering" Target="numbering.xml"`,
		`Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="media/figure1.png"`,
		`Id="rId4" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="media/figure2.png"`,
	} {
		if !strings.Contains(relsXML, want) {
			t.Errorf("document.xml.rels missing %s:\n%s", want, relsXML)
		}
	}

	// Build a complete synthetic DOCX ZIP archive and verify every entry.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	mustWrite := func(name, content string) {
		t.Helper()
		if err := writeZipStringEntry(zw, name, content); err != nil {
			t.Fatalf("writeZipStringEntry(%s): %v", name, err)
		}
	}
	mustWrite("[Content_Types].xml", ctWithPNG)
	mustWrite("_rels/.rels", docxRootRelsXML)
	mustWrite("word/_rels/document.xml.rels", relsXML)
	mustWrite("word/styles.xml", docxStylesXML)
	mustWrite("word/numbering.xml", docxNumberingXML)

	var docBody strings.Builder
	docBody.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	docBody.WriteString(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>` + "\n")
	for i, m := range media {
		docBody.WriteString(buildDOCXFigureParagraphXML(m, i+1))
		fw, err := zw.Create("word/" + normalizeDOCXMediaTarget(m.FileName, i+1))
		if err != nil {
			t.Fatalf("create media entry: %v", err)
		}
		if _, err := fw.Write(m.PNG); err != nil {
			t.Fatalf("write media png: %v", err)
		}
	}
	docBody.WriteString("</w:body></w:document>\n")
	mustWrite("word/document.xml", docBody.String())

	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}

	entries := readZipEntries(t, zipBuf.Bytes())
	for _, part := range []string{"word/media/figure1.png", "word/media/figure2.png"} {
		rawPNG, ok := entries[part]
		if !ok {
			t.Fatalf("missing ZIP media entry %s", part)
		}
		if _, err := png.Decode(strings.NewReader(rawPNG)); err != nil {
			t.Fatalf("decoding %s from DOCX ZIP failed: %v", part, err)
		}
	}
}

// ===========================================================================
// 4. HTML5 Embedded Figure Element Rendering
// ===========================================================================

func TestHTMLFigureElementRendering(t *testing.T) {
	// Empty PNG returns empty string.
	if got := renderHTMLFigureElement(ConvertedFigure{Page: 0, Index: 0, Caption: "Empty"}); got != "" {
		t.Errorf("expected empty string for figure without PNG, got %q", got)
	}

	pngBytes, pw, ph, err := encodeConvertedFigurePNG(makeSolidNRGBA(128, 96, color.NRGBA{R: 50, G: 100, B: 150, A: 255}), 1200)
	if err != nil {
		t.Fatalf("encode figure png: %v", err)
	}
	wantB64 := base64.StdEncoding.EncodeToString(pngBytes)

	// With caption and special HTML characters.
	fig := ConvertedFigure{
		Page:    0,
		Index:   0,
		PixelW:  pw,
		PixelH:  ph,
		Caption: `Figure 1: "A & B" <diagram>`,
		AltText: `Chart "A & B" <v1>`,
		PNG:     pngBytes,
	}
	got := renderHTMLFigureElement(fig)
	want := `<figure><img src="data:image/png;base64,` + wantB64 +
		`" alt="Chart &#34;A &amp; B&#34; &lt;v1&gt;" width="128" height="96">` +
		`<figcaption>Figure 1: &#34;A &amp; B&#34; &lt;diagram&gt;</figcaption></figure>`
	if got != want {
		t.Errorf("renderHTMLFigureElement(with caption) mismatch:\ngot:  %s\nwant: %s", got, want)
	}

	// Verify base64 payload round-trips to exact PNG bytes.
	const prefix = `<figure><img src="data:image/png;base64,`
	afterPrefix := strings.TrimPrefix(got, prefix)
	b64End := strings.IndexByte(afterPrefix, '"')
	decoded, err := base64.StdEncoding.DecodeString(afterPrefix[:b64End])
	if err != nil {
		t.Fatalf("base64 decode failed: %v", err)
	}
	if !bytes.Equal(decoded, pngBytes) {
		t.Errorf("round-tripped PNG bytes differ from original")
	}

	// Without caption: omits <figcaption>, recovers width/height from PNG header when PixelW/H == 0.
	noCap := ConvertedFigure{
		Page:  2,
		Index: 1,
		PNG:   pngBytes,
	}
	gotNoCap := renderHTMLFigureElement(noCap)
	if strings.Contains(gotNoCap, "<figcaption>") {
		t.Errorf("expected no <figcaption> when Caption is empty, got %s", gotNoCap)
	}
	for _, wantSub := range []string{
		`<figure><img src="data:image/png;base64,` + wantB64 + `"`,
		`alt="Figure 2 on page 3"`,
		`width="128"`,
		`height="96"`,
		`></figure>`,
	} {
		if !strings.Contains(gotNoCap, wantSub) {
			t.Errorf("renderHTMLFigureElement(no caption) missing %s:\n%s", wantSub, gotNoCap)
		}
	}
}

// ===========================================================================
// 5. HTML5 Clickable Footnote Reference Links & Aside Elements
// ===========================================================================

func TestHTMLFootnoteLinkifyAndAside(t *testing.T) {
	footnotes := []ConvertedFootnote{
		{Marker: "1", Text: "Audited under IFRS 15."},
		{Marker: "2", Text: "Excludes one-time items."},
		{Marker: "12", Text: "Supplemental multi-digit note."},
		{Marker: "*", Text: "Includes wholly-owned subsidiaries."},
		{Marker: "**", Text: "Preliminary unaudited figure."},
		{Marker: "†", Text: "Restructuring completed in Q3."},
		{Marker: "‡", Text: "Filed with SEC Form 10-K."},
		{Marker: "§", Text: "Statutory disclosure."},
	}

	t.Run("SuperscriptsBracketsAndSymbols", func(t *testing.T) {
		in := "Revenue grew¹ to $4.2B [2] across divisions* and units**, " +
			"with updates¹² and margin [1, 2] after restructuring†, filing‡, and review§."
		got := linkifyHTMLFootnoteMarkers(in, footnotes, 3)

		for _, want := range []string{
			`Revenue grew<a href="#fn-p3-1" class="fn-ref"><sup>1</sup></a> to $4.2B `,
			`<a href="#fn-p3-2" class="fn-ref"><sup>2</sup></a> across divisions<a href="#fn-p3-_x2a_" class="fn-ref"><sup>*</sup></a> `,
			`units<a href="#fn-p3-_x2a__x2a_" class="fn-ref"><sup>**</sup></a>, `,
			`updates<a href="#fn-p3-12" class="fn-ref"><sup>12</sup></a> `,
			`margin <a href="#fn-p3-1" class="fn-ref"><sup>1</sup></a>, <a href="#fn-p3-2" class="fn-ref"><sup>2</sup></a> `,
			`restructuring<a href="#fn-p3-_x2020_" class="fn-ref"><sup>†</sup></a>, `,
			`filing<a href="#fn-p3-_x2021_" class="fn-ref"><sup>‡</sup></a>, `,
			`review<a href="#fn-p3-_xa7_" class="fn-ref"><sup>§</sup></a>.`,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("linkified output missing %q:\n%s", want, got)
			}
		}

		// Idempotency: calling a second time must not double-wrap links.
		if again := linkifyHTMLFootnoteMarkers(got, footnotes, 3); again != got {
			t.Errorf("linkifyHTMLFootnoteMarkers is not idempotent:\nfirst:  %s\nsecond: %s", got, again)
		}
	})

	t.Run("PreservesExistingAnchorsAndTagAttributes", func(t *testing.T) {
		in := `See <a href="https://example.com/a[1]*b">https://example.com/a[1]*b¹†</a>, ` +
			`<span data-ref="[1]" title="note*"><em>revenue</em>*</span>, and report¹.`
		got := linkifyHTMLFootnoteMarkers(in, footnotes, 1)

		want := `See <a href="https://example.com/a[1]*b">https://example.com/a[1]*b¹†</a>, ` +
			`<span data-ref="[1]" title="note*"><em>revenue</em><a href="#fn-p1-_x2a_" class="fn-ref"><sup>*</sup></a></span>, ` +
			`and report<a href="#fn-p1-1" class="fn-ref"><sup>1</sup></a>.`
		if got != want {
			t.Errorf("existing anchor/attribute preservation mismatch:\ngot:  %s\nwant: %s", got, want)
		}
	})

	t.Run("SkipsNonReferencesAndDecoys", func(t *testing.T) {
		cases := []string{
			"Unmatched superscript⁹ and bracket [99] and text [see note].",
			"Multiply 2 * 3 = 6 and glob foo*bar without linkifying.",
			"* Bullet item at line start.",
			"<p>* Bullet inside paragraph tag.</p>",
			"<li>† Leading symbol inside list item.</li>",
			"Decorative separator * * * stays untouched.",
			"Unmatched multi-digit¹³ stays untouched.",
		}
		for _, tc := range cases {
			if got := linkifyHTMLFootnoteMarkers(tc, footnotes, 1); got != tc {
				t.Errorf("decoy was modified:\nin:  %s\ngot: %s", tc, got)
			}
		}
	})

	t.Run("RenderAsideMatchesRefAnchorIDs", func(t *testing.T) {
		aside1 := renderHTMLFootnoteAside(footnotes[0], 3, `Audited under IFRS 15. See <a href="https://ifrs.org">ifrs.org</a>.`)
		want1 := `<aside id="fn-p3-1" class="footnote"><sup>1</sup> Audited under IFRS 15. See <a href="https://ifrs.org">ifrs.org</a>.</aside>`
		if aside1 != want1 {
			t.Errorf("aside1 mismatch:\ngot:  %s\nwant: %s", aside1, want1)
		}

		// Fallback to escaped fn.Text when bodyHTML is empty.
		fnEsc := ConvertedFootnote{Marker: "†", Text: `Notes <A & B> "quoted"`}
		asideFallback := renderHTMLFootnoteAside(fnEsc, 2, "")
		wantFallback := `<aside id="fn-p2-_x2020_" class="footnote"><sup>†</sup> Notes &lt;A &amp; B&gt; &#34;quoted&#34;</aside>`
		if asideFallback != wantFallback {
			t.Errorf("asideFallback mismatch:\ngot:  %s\nwant: %s", asideFallback, wantFallback)
		}

		// Verify every footnote's link href matches its aside id exactly.
		for _, fn := range footnotes {
			aside := renderHTMLFootnoteAside(fn, 4, "")
			wantID := `id="` + htmlFootnoteAnchorID(4, fn.Marker) + `"`
			if !strings.Contains(aside, wantID) {
				t.Errorf("aside for marker %q missing %s: %s", fn.Marker, wantID, aside)
			}
		}
	})
}
