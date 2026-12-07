package gopdf

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"testing"
)

func TestAddCheckboxPDFAUsesVectorAppearance(t *testing.T) {
	f, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	doc := New()
	doc.SetPDFA(PDFA3u)
	p := doc.AddPageSize(A4)
	p.SetFont(f, 12)
	p.Text(48, 72, "Compliance Checklist")
	if err := p.AddCheckbox("agree", 48, 100, 14, FieldOptions{
		Selected: true,
		Tooltip:  "Agree to terms",
	}); err != nil {
		t.Fatalf("AddCheckbox under PDFA3u: %v", err)
	}
	if err := p.AddTextField("notes", 48, 130, 200, 20, FieldOptions{
		Tooltip: "Notes",
	}); err != nil {
		t.Fatalf("AddTextField under PDFA3u: %v", err)
	}

	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo PDFA3u with checkbox: %v", err)
	}
	if bytes.Contains(buf.Bytes(), []byte("ZapfDingbats")) {
		t.Fatalf("PDFA3u PDF unexpectedly references unembedded ZapfDingbats font")
	}
	r, err := NewReader(buf.Bytes())
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	if iss := r.CheckPDFA(PDFA3u); len(iss) > 0 {
		t.Fatalf("CheckPDFA(PDFA3u) failed on checkbox form: %v", iss)
	}
}

func TestDarkRegionOCREvictsGiantHallucination(t *testing.T) {
	// Light page with a dark navy table header strip at y=200..260.
	img := image.NewNRGBA(image.Rect(0, 0, 800, 500))
	white := color.NRGBA{255, 255, 255, 255}
	navy := color.NRGBA{22, 52, 92, 255}
	for y := 0; y < 500; y++ {
		for x := 0; x < 800; x++ {
			img.SetNRGBA(x, y, white)
		}
	}
	for y := 200; y < 260; y++ {
		for x := 50; x < 750; x++ {
			img.SetNRGBA(x, y, navy)
		}
	}
	// Draw contrasting white glyph blocks inside the dark table header.
	for _, bx := range []int{80, 110, 140, 420, 450, 480} {
		for y := 218; y < 242; y++ {
			for x := bx; x < bx+14; x++ {
				img.SetNRGBA(x, y, white)
			}
		}
	}

	// Main OCR pass hallucinated giant low-confidence "eee" over the dark bar.
	existing := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "eee", X: 360, Y: 196, W: 360, H: 110, Confidence: 0.27}, Block: 6},
		{OCRWord: OCRWord{Text: "$420.00", X: 460, Y: 280, W: 70, H: 20, Confidence: 0.96}, Block: 8},
	}

	mockEng := ocrFunc(func(ctx context.Context, crop image.Image) (OCRPageLayout, error) {
		return OCRPageLayout{
			Words: []OCRLayoutWord{
				{OCRWord: OCRWord{Text: "Description", X: 46, Y: 34, W: 90, H: 20, Confidence: 0.95}, Block: 1},
				{OCRWord: OCRWord{Text: "Price", X: 386, Y: 34, W: 55, H: 20, Confidence: 0.96}, Block: 1},
			},
		}, nil
	})

	bg := [3]uint8{255, 255, 255}
	got := augmentDarkRegionOCRContext(context.Background(), img, 220, bg, mockEng, existing)

	var foundDesc, foundPrice, foundHallucination bool
	for _, w := range got {
		switch w.Text {
		case "Description":
			foundDesc = true
		case "Price":
			foundPrice = true
		case "eee":
			foundHallucination = true
		}
	}
	if !foundDesc || !foundPrice {
		t.Fatalf("expected inverted dark-region recovery of Description & Price, got %+v", got)
	}
	if foundHallucination {
		t.Fatalf("expected low-confidence giant hallucination 'eee' to be evicted, got %+v", got)
	}
}

func TestBackdropPreservesSmallRedStampNotBitonal(t *testing.T) {
	// 1000x1000 white page with black text and a small (<1% area) translucent
	// red rubber stamp; must NOT be crushed to 1-bit CCITT bitonal.
	img := image.NewNRGBA(image.Rect(0, 0, 1000, 1000))
	white := color.NRGBA{255, 255, 255, 255}
	pink := color.NRGBA{235, 175, 175, 255}
	for y := 0; y < 1000; y++ {
		for x := 0; x < 1000; x++ {
			img.SetNRGBA(x, y, white)
		}
	}
	// 40x40 = 1600 pink pixels = 0.16% of page (well under 1.5% bitonal slack).
	for y := 200; y < 240; y++ {
		for x := 200; x < 240; x++ {
			img.SetNRGBA(x, y, pink)
		}
	}
	cache := buildPageImageCache(img)
	res := &convertedPageData{}
	prepareBackdropEncodingCached(res, img, 200, cache, ScanConvertOptions{})
	if res.backdropBitonal != nil {
		t.Fatalf("expected chromatic stamp page to preserve RGB backdrop, but it was flattened to 1-bit CCITT")
	}
	if res.backdropImg == nil {
		t.Fatalf("expected lossless RGB backdrop for page with small red stamp")
	}
}

func TestStrikethroughRejectsDigitCrossbarAndCheckboxArtifactFilter(t *testing.T) {
	// Ensure low-confidence square "[_]" checkbox OCR noise is filtered out.
	if !isLikelyCheckboxArtifact(OCRLayoutWord{OCRWord: OCRWord{Text: "[_]", Confidence: 0.38}}, "[_]", 45, 46) {
		t.Errorf("expected low-confidence square '[_]' to be filtered as checkbox artifact")
	}
	if isLikelyCheckboxArtifact(OCRLayoutWord{OCRWord: OCRWord{Text: "[_]", Confidence: 0.92}}, "[_]", 24, 24) {
		t.Errorf("high-confidence literal '[_]' should not be filtered")
	}

	// Ensure stretched giant low-confidence hallucination is rejected.
	if !isLikelyGiantHallucinationWord(OCRLayoutWord{OCRWord: OCRWord{Text: "eee", Confidence: 0.27}}, "eee", 726, 142) {
		t.Errorf("expected 726x142 low-conf 'eee' to be rejected as giant hallucination")
	}

	// Ensure proportional Helvetica word widths reject false monospace flip.
	words := []analyzedWord{
		{text: "All", inkX0: 0, inkX1: 33},
		{text: "processed", inkX0: 50, inkX1: 201},
		{text: "this", inkX0: 215, inkX1: 265},
		{text: "quarter", inkX0: 280, inkX1: 384},
	}
	if wordsConsistentWithMonospace(words, 72.0/220.0) {
		t.Errorf("proportional word widths were falsely accepted as monospace")
	}

	// Ensure true Courier word widths pass monospace verification.
	monoWords := []analyzedWord{
		{text: "All", inkX0: 0, inkX1: 54},
		{text: "processed", inkX0: 70, inkX1: 232},
		{text: "this", inkX0: 250, inkX1: 322},
		{text: "quarter", inkX0: 340, inkX1: 466},
	}
	if !wordsConsistentWithMonospace(monoWords, 72.0/220.0) {
		t.Errorf("true monospace word widths were falsely rejected")
	}

	// Ensure overhanging crossbar like "44," does not trigger strikethrough.
	img := image.NewNRGBA(image.Rect(0, 0, 100, 60))
	white := color.NRGBA{255, 255, 255, 255}
	black := color.NRGBA{15, 15, 15, 255}
	for y := 0; y < 60; y++ {
		for x := 0; x < 100; x++ {
			img.SetNRGBA(x, y, white)
		}
	}
	// Draw two adjacent '4' shapes at x=10..24 and x=26..40, plus a comma at x=45..48.
	drawFour := func(ox int) {
		for y := 10; y <= 34; y++ {
			img.SetNRGBA(ox+10, y, black)
			img.SetNRGBA(ox+11, y, black)
		}
		for x := ox; x <= ox+14; x++ {
			img.SetNRGBA(x, 25, black)
			img.SetNRGBA(x, 26, black)
		}
		for i := 0; i < 10; i++ {
			img.SetNRGBA(ox+10-i, 10+i*15/10, black)
		}
	}
	drawFour(10)
	drawFour(26)
	for y := 31; y <= 37; y++ {
		img.SetNRGBA(45, y, black)
		img.SetNRGBA(46, y, black)
	}
	if _, _, _, ok := detectWordStrikethroughPx(img, [3]uint8{255, 255, 255}, 10, 10, 48, 37, "44,", 2); ok {
		t.Errorf("digit sequence '44,' falsely triggered strikethrough detection")
	}
}

func TestTzResetBoldCacheEmDashWatermarkAndCheckboxes(t *testing.T) {
	// 1. SystemFonts cache must distinguish Bold from Regular for the same family.
	sf := SystemFonts()
	regData := sf(FontRequest{BaseFont: "Arial", Bold: false})
	boldData := sf(FontRequest{BaseFont: "Arial", Bold: true})
	if len(regData) > 0 && len(boldData) > 0 {
		regF, err1 := ParseFont(regData)
		boldF, err2 := ParseFont(boldData)
		if err1 == nil && err2 == nil && regF.Name() == boldF.Name() && bytes.Equal(regData, boldData) {
			t.Errorf("SystemFonts cached Regular and Bold under same key: both returned %q", regF.Name())
		}
	}

	// 2. emitConvertedLine must reset 100 Tz before ET so scaling never leaks.
	doc := New()
	p := doc.AddPageSize(A4)
	fm := newScanFontManager(doc, false, nil)
	para := convParagraph{
		fontSizePt: 12,
		lines: []convLine{
			{
				x0Pt: 40, x1Pt: 110, y0Pt: 40, y1Pt: 52, baselinePt: 50, fontSizePt: 12,
				spans: []convSpan{{text: "Bill To:", x0Pt: 40, x1Pt: 110, color: Black}},
			},
			{
				x0Pt: 40, x1Pt: 180, y0Pt: 60, y1Pt: 72, baselinePt: 70, fontSizePt: 12,
				spans: []convSpan{{text: "Regular line text", x0Pt: 40, x1Pt: 180, color: Black}},
			},
		},
	}
	emitConvertedParagraphFull(doc, p, fm, para, false, false, false, false, -1)
	stream := string(p.buf.Bytes())
	if !bytes.Contains([]byte(stream), []byte("Tz ")) || !bytes.Contains([]byte(stream), []byte("100 Tz ET")) {
		t.Errorf("expected scaled line to reset '100 Tz ET' before next block, got:\n%s", stream)
	}

	// 3. Standalone em-dash (24x2px) must not be rejected as a rule artifact.
	if isLikelyRuleArtifact("—", 24, 2, 100, 100, 123, 101, nil) {
		t.Errorf("standalone em-dash '—' (24x2) was falsely dropped by isLikelyRuleArtifact")
	}

	// 4. Dollar sign has vertical overhang below baseline (hasDesc=true).
	if hasDesc, _, _, _ := classifyWordGlyphShapes("$420.00"); !hasDesc {
		t.Errorf("classifyWordGlyphShapes(\"$420.00\") hasDesc=false, want true")
	}

	// 5. Split email address ("billing" + "@alpine-mfg.example") is rescued.
	rawEmail := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "billing", X: 100, Y: 200, W: 70, H: 24, Confidence: 0.11}},
		{OCRWord: OCRWord{Text: "@alpine-mfg.example", X: 175, Y: 200, W: 220, H: 24, Confidence: 0.11}},
	}
	if !isLikelyEmailOrURLToken(rawEmail, 0, "billing") || !isLikelyEmailOrURLToken(rawEmail, 1, "@alpine-mfg.example") {
		t.Errorf("expected split email tokens to be recognized by isLikelyEmailOrURLToken")
	}

	// 6. Translucent pink rubber stamp border is excluded from structural line
	//    mask, and dark text crossing pink stamp preserves pink pixels on inpaint.
	wmImg := image.NewNRGBA(image.Rect(0, 0, 300, 120))
	white := color.NRGBA{255, 255, 255, 255}
	pink := color.NRGBA{240, 185, 185, 255}
	black := color.NRGBA{15, 15, 15, 255}
	for y := 0; y < 120; y++ {
		for x := 0; x < 300; x++ {
			wmImg.SetNRGBA(x, y, white)
		}
	}
	for y := 40; y <= 45; y++ {
		for x := 40; x <= 260; x++ {
			wmImg.SetNRGBA(x, y, pink)
		}
	}
	sl := detectStructuralLines(wmImg, [3]uint8{255, 255, 255})
	if sl.isProtected(150, 42) {
		t.Errorf("translucent pastel pink stamp border was falsely marked in structuralLines mask")
	}
	// Draw black ascender crossing the pink bar and verify inpainting heals it back to pink.
	for y := 38; y <= 65; y++ {
		for x := 120; x <= 123; x++ {
			wmImg.SetNRGBA(x, y, black)
		}
	}
	words := []analyzedWord{{
		raw:        OCRLayoutWord{OCRWord: OCRWord{Text: "test", X: 118, Y: 38, W: 10, H: 28, Confidence: 0.95}},
		text:       "test",
		inkX0:      120,
		inkY0:      38,
		inkX1:      123,
		inkY1:      65,
		bg:         [3]uint8{255, 255, 255},
		bgUniform:  false,
		bgChecked:  true,
		fg:         Black,
		fringeDist: 25,
	}}
	healed := inpaintRecognizedText(wmImg, words, sl)
	c := healed.NRGBAAt(121, 42)
	if c.R < 200 || int(c.R)-int(c.G) < 25 {
		t.Errorf("crossing pixel (121,42) after inpaint = %+v, want healed pink stamp color", c)
	}

	// 7. cleanDetectedCheckboxInteriors cleans checked interior only, leaving
	//    unchecked boxes and checked box borders completely intact.
	cbImg := image.NewNRGBA(image.Rect(0, 0, 200, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 200; x++ {
			cbImg.SetNRGBA(x, y, white)
		}
	}
	drawBox := func(ox, oy int, checked bool) {
		for i := 0; i < 30; i++ {
			for t := 0; t < 2; t++ {
				cbImg.SetNRGBA(ox+i, oy+t, black)
				cbImg.SetNRGBA(ox+i, oy+29-t, black)
				cbImg.SetNRGBA(ox+t, oy+i, black)
				cbImg.SetNRGBA(ox+29-t, oy+i, black)
			}
		}
		if checked {
			for i := 6; i < 24; i++ {
				cbImg.SetNRGBA(ox+i, oy+i, black)
				cbImg.SetNRGBA(ox+29-i, oy+i, black)
			}
		}
	}
	drawBox(20, 20, true)
	drawBox(100, 20, false)
	fields := []detectedFormField{
		{name: "cb1", kind: "checkbox", x: 20, y: 20, w: 30, h: 30, selected: true},
		{name: "cb2", kind: "checkbox", x: 100, y: 20, w: 30, h: 30, selected: false},
	}
	cleanDetectedCheckboxInteriors(cbImg, fields, 200, 100)
	// Checked interior center should be clean white; checked border stays dark.
	if rgbLuminance(cbImg.NRGBAAt(35, 35).R, cbImg.NRGBAAt(35, 35).G, cbImg.NRGBAAt(35, 35).B) < 230 {
		t.Errorf("checked box interior (35,35) was not cleaned: %+v", cbImg.NRGBAAt(35, 35))
	}
	if rgbLuminance(cbImg.NRGBAAt(20, 35).R, cbImg.NRGBAAt(20, 35).G, cbImg.NRGBAAt(20, 35).B) > 60 {
		t.Errorf("checked box left border (20,35) was damaged: %+v", cbImg.NRGBAAt(20, 35))
	}
	// Unchecked right border stays untouched dark.
	if rgbLuminance(cbImg.NRGBAAt(129, 35).R, cbImg.NRGBAAt(129, 35).G, cbImg.NRGBAAt(129, 35).B) > 60 {
		t.Errorf("unchecked box right border (129,35) was damaged: %+v", cbImg.NRGBAAt(129, 35))
	}
}

func TestRealScanImprovementsBulletsSerifMonoUnderlineAndReOCR(t *testing.T) {
	// 1. Leading solid-blob bullet normalization (square ▪ and round •).
	sq := analyzedWord{
		raw:        OCRLayoutWord{OCRWord: OCRWord{Text: "=", X: 20, Y: 100, W: 10, H: 10, Confidence: 0.60}},
		text:       "=",
		inkX0:      20,
		inkY0:      100,
		inkX1:      29,
		inkY1:      109,
		inkDensity: 0.88,
	}
	item := analyzedWord{
		raw:   OCRLayoutWord{OCRWord: OCRWord{Text: "History", X: 36, Y: 96, W: 60, H: 18, Confidence: 0.96}},
		text:  "History",
		inkX0: 36,
		inkY0: 96,
		inkX1: 95,
		inkY1: 113,
	}
	normalizeLeadingBulletToken(&sq, item, 18, 113)
	if sq.text != "▪" {
		t.Errorf("square bullet '=' normalized to %q, want \"▪\"", sq.text)
	}

	rd := analyzedWord{
		raw:        OCRLayoutWord{OCRWord: OCRWord{Text: "¢", X: 20, Y: 102, W: 9, H: 9, Confidence: 0.30}},
		text:       "¢",
		inkX0:      20,
		inkY0:      102,
		inkX1:      28,
		inkY1:      110,
		inkDensity: 0.68,
	}
	normalizeLeadingBulletToken(&rd, item, 18, 113)
	if rd.text != "•" {
		t.Errorf("round bullet '¢' normalized to %q, want \"•\"", rd.text)
	}

	// 2. Balanced-bracket protection in shouldAcceptReOCR.
	if shouldAcceptReOCR("inputs.[2]", 0.58, "inputs.!2]", 0.82) {
		t.Errorf("shouldAcceptReOCR corrupted balanced citation 'inputs.[2]' into 'inputs.!2]'")
	}
	if !shouldAcceptReOCR("inputs.!2]", 0.45, "inputs.[2]", 0.80) {
		t.Errorf("shouldAcceptReOCR should accept repair into balanced 'inputs.[2]'")
	}

	// 3. Common lowercase prose words ("a") must not become superscripts/subscripts.
	if !isCommonLowerProseWord("a") || isCommonLowerProseWord("1") || isCommonLowerProseWord("TM") {
		t.Errorf("unexpected isCommonLowerProseWord classification")
	}

	// 4. Aged textured paper scan triggers photographic/JPEG encoding while
	//    flat synthetic graphics stay lossless.
	flat := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for i := 0; i < len(flat.Pix); i += 4 {
		flat.Pix[i], flat.Pix[i+1], flat.Pix[i+2], flat.Pix[i+3] = 255, 255, 255, 255
	}
	if isPhotographicScan(flat) {
		t.Errorf("flat white page was falsely classified as photographic scan")
	}
	aged := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			base := 110 + (x*120)/256 + ((x*13 + y*7) % 12)
			r := uint8(min(255, base+14))
			g := uint8(min(255, base+4))
			b := uint8(max(0, base-16))
			aged.SetNRGBA(x, y, color.NRGBA{r, g, b, 255})
		}
	}
	if !isPhotographicScan(aged) {
		t.Errorf("continuous-tone aged textured paper scan was not classified for compact JPEG encoding")
	}

	// 5. Page-level monospace harmonization promotes typewriter pages and
	//    demotes isolated stray prose Courier lines on proportional pages.
	typewriterLines := []convLine{
		{fontSizePt: 12, dominant: fontStyleKey{mono: true}, words: make([]analyzedWord, 4), spans: []convSpan{{text: "De linzen wassen en in", style: fontStyleKey{mono: true}}}},
		{fontSizePt: 12, dominant: fontStyleKey{mono: true}, words: make([]analyzedWord, 4), spans: []convSpan{{text: "ter 1 dag laten weken", style: fontStyleKey{mono: true}}}},
		{fontSizePt: 10, dominant: fontStyleKey{mono: false}, words: make([]analyzedWord, 3), spans: []convSpan{{text: "laurier, kruidnagel, zout", style: fontStyleKey{mono: false}}}},
	}
	harmonizePageMonospace(typewriterLines)
	if !typewriterLines[2].dominant.mono {
		t.Errorf("expected typewriter page harmonization to promote remaining line to monospace")
	}

	proseLines := []convLine{
		{fontSizePt: 11, dominant: fontStyleKey{mono: false}, words: make([]analyzedWord, 5), spans: []convSpan{{text: "Optical character recognition is great"}}},
		{fontSizePt: 11, dominant: fontStyleKey{mono: false}, words: make([]analyzedWord, 5), spans: []convSpan{{text: "Early versions needed training data"}}},
		{fontSizePt: 11, dominant: fontStyleKey{mono: false}, words: make([]analyzedWord, 5), spans: []convSpan{{text: "Modern archival tools work locally"}}},
		{fontSizePt: 11, dominant: fontStyleKey{mono: false}, words: make([]analyzedWord, 5), spans: []convSpan{{text: "Every paragraph keeps reading order"}}},
		{fontSizePt: 13, dominant: fontStyleKey{mono: true}, words: make([]analyzedWord, 4), spans: []convSpan{{text: "from old Miss Watson", style: fontStyleKey{mono: true}}}},
	}
	harmonizePageMonospace(proseLines)
	if proseLines[4].dominant.mono {
		t.Errorf("expected proportional page harmonization to demote stray Courier prose line")
	}

	// 6. Scale-invariant TimesRoman vs Helvetica metric-fit serif classification.
	sampleWords := []string{
		"composition", "performance", "musician", "extremely", "powerful",
		"amazingly", "remarkable", "features", "operation", "similar",
		"sequences", "simultaneous", "polyphonic", "channels", "synthesizers",
	}
	mkFontWords := func(f *Font) []analyzedWord {
		out := make([]analyzedWord, 0, len(sampleWords))
		for _, s := range sampleWords {
			wPx := int(f.TextWidth(s, 30) + 0.5)
			out = append(out, analyzedWord{
				text:       s,
				alnumCount: len(s),
				inkX0:      0,
				inkX1:      wPx - 1,
				inkY0:      0,
				inkY1:      22,
			})
		}
		return out
	}
	timesWords := mkFontWords(TimesRoman)
	calibratePageWordStyles(timesWords)
	if !timesWords[0].style.serif {
		t.Errorf("expected TimesRoman-metric body words to classify as serif=true")
	}
	helvWords := mkFontWords(Helvetica)
	calibratePageWordStyles(helvWords)
	if helvWords[0].style.serif {
		t.Errorf("expected Helvetica-metric body words to classify as serif=false")
	}

	// 7. Detected QR/barcodes protect overlapping OCR hallucinations from being
	//    rendered or inpainted over scannable barcode modules while preserving
	//    nearby captions underneath.
	bcs := []ConvertedBarcode{{Format: "QR", Value: "https://example.com", X: 100, Y: 200, W: 60, H: 60}}
	qrWords := []analyzedWord{
		{text: "ner", inkX0: 110, inkY0: 248, inkX1: 145, inkY1: 261},     // overlaps bottom of QR
		{text: "F", inkX0: 112, inkY0: 215, inkX1: 124, inkY1: 230},       // inside QR
		{text: "Caption", inkX0: 105, inkY0: 270, inkX1: 155, inkY1: 282}, // cleanly below QR
	}
	filtered := filterWordsOverlappingBarcodes(qrWords, 595, 842, 595, 842, bcs)
	if len(filtered) != 1 || filtered[0].text != "Caption" {
		t.Errorf("filterWordsOverlappingBarcodes kept %+v, want only Caption", filtered)
	}

	// 8. Multilingual lowercase prose guard and accented uppercase detection.
	if !isAllLowercaseLetters("è") || !isAllLowercaseLetters("e") || isAllLowercaseLetters("2nd") || isAllLowercaseLetters("TM") {
		t.Errorf("unexpected isAllLowercaseLetters classification")
	}
	if !hasAccentedUpperRune("DISPONIBILITÀ") || hasAccentedUpperRune("FORMAZIONE") {
		t.Errorf("unexpected hasAccentedUpperRune classification")
	}
}

type ocrFunc func(ctx context.Context, img image.Image) (OCRPageLayout, error)

func (f ocrFunc) Recognize(img image.Image) ([]OCRWord, error) {
	lay, err := f(context.Background(), img)
	if err != nil {
		return nil, err
	}
	words := make([]OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		words[i] = w.OCRWord
	}
	return words, nil
}

func (f ocrFunc) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	return f(context.Background(), img)
}
