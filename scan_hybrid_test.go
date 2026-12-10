package gopdf

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"reflect"
	"strings"
	"testing"
)

func TestParsePageRanges(t *testing.T) {
	cases := []struct {
		name  string
		spec  string
		total int
		want  []int
	}{
		{name: "empty returns all", spec: "", total: 5, want: []int{0, 1, 2, 3, 4}},
		{name: "whitespace returns all", spec: "   \t\n ", total: 3, want: []int{0, 1, 2}},
		{name: "empty on zero pages", spec: "", total: 0, want: []int{}},
		{name: "single page", spec: "1", total: 5, want: []int{0}},
		{name: "single last page", spec: "5", total: 5, want: []int{4}},
		{name: "simple range", spec: "1-5", total: 5, want: []int{0, 1, 2, 3, 4}},
		{name: "single-element range", spec: "3-3", total: 5, want: []int{2}},
		{name: "comma list and range", spec: "1,3,5-8", total: 10, want: []int{0, 2, 4, 5, 6, 7}},
		{name: "open start", spec: "-3", total: 10, want: []int{0, 1, 2}},
		{name: "open end", spec: "8-", total: 10, want: []int{7, 8, 9}},
		{name: "open start and open end", spec: "-2, 9-", total: 10, want: []int{0, 1, 8, 9}},
		{name: "whitespace around tokens and hyphen", spec: " 2 , 4 - 6 , - 1 ", total: 8, want: []int{0, 1, 3, 4, 5}},
		{name: "duplicates and overlaps sorted ascending", spec: "5, 2-4, 3-6, 2, 1", total: 10, want: []int{0, 1, 2, 3, 4, 5}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePageRanges(tc.spec, tc.total)
			if err != nil {
				t.Fatalf("parsePageRanges(%q, %d) unexpected error: %v", tc.spec, tc.total, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parsePageRanges(%q, %d) = %v, want %v", tc.spec, tc.total, got, tc.want)
			}
		})
	}

	errCases := []struct {
		name  string
		spec  string
		total int
	}{
		{name: "zero page", spec: "0", total: 5},
		{name: "zero range start", spec: "0-3", total: 5},
		{name: "zero open end", spec: "-0", total: 5},
		{name: "exceeds total", spec: "6", total: 5},
		{name: "range end exceeds total", spec: "3-6", total: 5},
		{name: "open start exceeds total", spec: "-6", total: 5},
		{name: "open end exceeds total", spec: "6-", total: 5},
		{name: "reversed range", spec: "5-2", total: 10},
		{name: "reversed range in list", spec: "1, 7-4, 9", total: 10},
		{name: "bare hyphen", spec: "-", total: 5},
		{name: "double hyphen", spec: "1-3-5", total: 10},
		{name: "negative lookalike", spec: "--3", total: 10},
		{name: "empty trailing segment", spec: "1,2,", total: 5},
		{name: "empty leading segment", spec: ",1", total: 5},
		{name: "empty middle segment", spec: "1,,3", total: 5},
		{name: "non-numeric", spec: "abc", total: 5},
		{name: "plus sign", spec: "+1", total: 5},
		{name: "decimal", spec: "1.5", total: 5},
		{name: "non-empty on empty doc", spec: "1", total: 0},
		{name: "negative total pages", spec: "", total: -1},
	}
	for _, tc := range errCases {
		t.Run("error_"+tc.name, func(t *testing.T) {
			got, err := parsePageRanges(tc.spec, tc.total)
			if err == nil {
				t.Fatalf("parsePageRanges(%q, %d) succeeded with %v, want error", tc.spec, tc.total, got)
			}
		})
	}
}

func TestSafeRecoverError(t *testing.T) {
	if err := safeRecoverError("nil fn", nil); err != nil {
		t.Fatalf("nil fn returned error: %v", err)
	}
	if err := safeRecoverError("ok", func() error { return nil }); err != nil {
		t.Fatalf("ok fn returned error: %v", err)
	}

	sentinel := errors.New("regular failure")
	if err := safeRecoverError("page 2", func() error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("got %v, want sentinel %v", err, sentinel)
	}

	// String panic.
	err := safeRecoverError("page 3", func() error {
		panic("unexpected decoder state")
	})
	if err == nil {
		t.Fatal("expected error from string panic, got nil")
	}
	if !strings.Contains(err.Error(), "page 3") || !strings.Contains(err.Error(), "unexpected decoder state") {
		t.Fatalf("unexpected panic error message: %v", err)
	}

	// Error panic should preserve unwrap chain.
	panicErr := errors.New("corrupt stream")
	err = safeRecoverError("page 4", func() error {
		panic(panicErr)
	})
	if !errors.Is(err, panicErr) {
		t.Fatalf("error panic did not wrap original error: %v", err)
	}

	// Runtime slice bounds panic.
	err = safeRecoverError("page 5", func() error {
		s := []int{1}
		_ = s[5]
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "page 5") {
		t.Fatalf("expected runtime panic error mentioning page 5, got %v", err)
	}
}

func TestScanHybridCanPreserveVectors(t *testing.T) {
	valid := pageClassInfo{
		kind:   PageHybrid,
		rotate: 0,
		pageW:  612,
		pageH:  792,
		boxes: PageBoxes{
			MediaBox: Box{LLX: 0, LLY: 0, URX: 612, URY: 792},
			UserUnit: 1.0,
		},
	}
	if !canPreserveHybridVectors(valid, 0, 0) {
		t.Fatal("expected valid hybrid page to allow vector preservation")
	}
	if !canPreserveHybridVectors(valid, 0, 0.25) {
		t.Fatal("expected small skew < 0.35 to allow vector preservation")
	}
	if !canPreserveHybridVectors(valid, 0, -0.34) {
		t.Fatal("expected small negative skew < 0.35 to allow vector preservation")
	}

	// Matching CropBox at origin is fine.
	matchingCrop := valid
	cbSame := Box{LLX: 0, LLY: 0, URX: 612, URY: 792}
	matchingCrop.boxes.CropBox = &cbSame
	if !canPreserveHybridVectors(matchingCrop, 0, 0) {
		t.Fatal("expected matching origin CropBox to allow vector preservation")
	}

	// Zero UserUnit (unset default) is fine.
	zeroUU := valid
	zeroUU.boxes.UserUnit = 0
	if !canPreserveHybridVectors(zeroUU, 0, 0) {
		t.Fatal("expected zero default UserUnit to allow vector preservation")
	}

	// Rejection cases.
	reject := []struct {
		name string
		info pageClassInfo
		rot  int
		skew float64
	}{
		{name: "not hybrid", info: func() pageClassInfo { c := valid; c.kind = PageScanned; return c }()},
		{name: "rotCorrected 90", info: valid, rot: 90},
		{name: "skew >= 0.35", info: valid, skew: 0.35},
		{name: "skew <= -0.35", info: valid, skew: -0.5},
		{name: "page Rotate 90", info: func() pageClassInfo { c := valid; c.rotate = 90; return c }()},
		{name: "page Rotate 180", info: func() pageClassInfo { c := valid; c.rotate = 180; return c }()},
		{name: "shifted CropBox", info: func() pageClassInfo {
			c := valid
			cb := Box{LLX: 20, LLY: 10, URX: 612, URY: 792}
			c.boxes.CropBox = &cb
			return c
		}()},
		{name: "cropped CropBox", info: func() pageClassInfo {
			c := valid
			cb := Box{LLX: 0, LLY: 0, URX: 500, URY: 700}
			c.boxes.CropBox = &cb
			return c
		}()},
		{name: "shifted MediaBox", info: func() pageClassInfo {
			c := valid
			c.boxes.MediaBox = Box{LLX: 10, LLY: 0, URX: 622, URY: 792}
			return c
		}()},
		{name: "custom UserUnit 1.25", info: func() pageClassInfo { c := valid; c.boxes.UserUnit = 1.25; return c }()},
		{name: "custom UserUnit 0.5", info: func() pageClassInfo { c := valid; c.boxes.UserUnit = 0.5; return c }()},
	}
	for _, tc := range reject {
		t.Run(tc.name, func(t *testing.T) {
			if canPreserveHybridVectors(tc.info, tc.rot, tc.skew) {
				t.Fatalf("canPreserveHybridVectors(%s) = true, want false", tc.name)
			}
		})
	}
}

func TestScanHybridCollectAndFilterDigitalBoxes(t *testing.T) {
	// Build a PDF with:
	// - Visible digital Bates stamp "BATES-0042" near bottom-right (x=200, baseline y=375)
	// - Visible digital header "EXHIBIT A" near top-left (x=20, baseline y=28)
	// - Invisible render-mode-3 OCR fragment "GHOST_OCR" over the body area (x=40, baseline y=150)
	// - Whitespace-only visible fragment "   "
	doc := New()
	p := doc.AddPageSize(PageSize{W: 300, H: 400})
	p.SetFont(CourierBold, 11)
	p.Text(200, 375, "BATES-0042")
	p.SetFont(Helvetica, 10)
	p.Text(20, 28, "EXHIBIT A")
	p.Text(100, 28, "   ")
	p.op("BT 3 Tr /F2 12 Tf 40 250 Td (GHOST_OCR) Tj ET")

	r := NewReaderOrFail(t, docBytes(t, doc))
	boxes := collectVisibleDigitalBoxes(r, 0)
	if len(boxes) != 2 {
		t.Fatalf("collectVisibleDigitalBoxes got %d boxes (%+v), want 2", len(boxes), boxes)
	}
	var batesBox *hybridDigitalBox
	for i := range boxes {
		if boxes[i].Text == "GHOST_OCR" {
			t.Fatalf("invisible render-mode-3 fragment leaked into digital boxes: %+v", boxes[i])
		}
		if boxes[i].Text == "BATES-0042" {
			batesBox = &boxes[i]
		}
	}
	if batesBox == nil {
		t.Fatalf("expected BATES-0042 in digital boxes, got %+v", boxes)
	}
	if batesBox.X0 < 199 || batesBox.X0 > 201 || batesBox.X1 <= batesBox.X0 {
		t.Errorf("unexpected BATES-0042 X range: [%v, %v]", batesBox.X0, batesBox.X1)
	}
	if batesBox.Y0 >= 375 || batesBox.Y1 <= 375 {
		t.Errorf("expected BATES-0042 Y range to bracket baseline 375, got [%v, %v]", batesBox.Y0, batesBox.Y1)
	}

	// Simulate OCR words at 2x pixel scale (600x800 pixels for 300x400 pt page).
	makeWord := func(txt string, ptX, ptY, ptW, ptH float64, withInk bool) analyzedWord {
		px, py := int(ptX*2), int(ptY*2)
		pw, ph := int(ptW*2), int(ptH*2)
		aw := analyzedWord{
			raw:  OCRLayoutWord{OCRWord: OCRWord{Text: txt, X: px, Y: py, W: pw, H: ph, Confidence: 0.95}},
			text: txt,
		}
		if withInk {
			aw.inkX0, aw.inkY0 = px, py
			aw.inkX1, aw.inkY1 = px+pw-1, py+ph-1
		}
		return aw
	}

	words := []analyzedWord{
		// Directly overlaps digital Bates stamp -> MUST be filtered out.
		makeWord("BATES-0042", 200, 366, 65, 11, true),
		// Overlaps digital header (using raw-only box without inkX0..inkY1) -> MUST be filtered out.
		makeWord("EXHIBIT", 20, 20, 42, 10, false),
		// Wide word whose center falls inside BATES box padded by 1.5pt -> MUST be filtered out.
		makeWord("CENTER_HIT", 165, 366, 130, 12, true),
		// Scanned body word over the invisible render-mode-3 region -> MUST survive!
		makeWord("ScannedBody", 40, 140, 80, 12, true),
		// Another scanned body word far from digital boxes -> MUST survive!
		makeWord("ParagraphText", 40, 200, 95, 12, true),
	}

	kept := filterWordsOverlappingDigital(words, 600, 800, 300, 400, boxes)
	if len(kept) != 2 {
		t.Fatalf("filterWordsOverlappingDigital kept %d words, want 2: %+v", len(kept), kept)
	}
	if kept[0].text != "ScannedBody" || kept[1].text != "ParagraphText" {
		t.Fatalf("unexpected surviving words: %q, %q", kept[0].text, kept[1].text)
	}

	// Verify multi-fragment digital text union check: a single OCR word spanning
	// two adjacent kerned fragments (each covering ~24%, combined ~48% >= 30%,
	// with center falling in the tiny gap between them) is still filtered out.
	splitDigital := []hybridDigitalBox{
		{X0: 100, Y0: 50, X1: 124, Y1: 62, Text: "BA"},
		{X0: 176, Y0: 50, X1: 200, Y1: 62, Text: "42"},
	}
	spanWord := []analyzedWord{
		makeWord("BA--42", 100, 50, 100, 12, true), // center at 150 (outside both padded boxes), union overlap = 48%
		makeWord("KeepMe", 100, 90, 60, 12, true),
	}
	keptSplit := filterWordsOverlappingDigital(spanWord, 600, 800, 300, 400, splitDigital)
	if len(keptSplit) != 1 || keptSplit[0].text != "KeepMe" {
		t.Fatalf("split-fragment union filter got %+v, want [KeepMe]", keptSplit)
	}
}

func TestScanHybridStripScannedImageDoOps(t *testing.T) {
	imgStream := &rawStream{dict: Dict{"Type": Name("XObject"), "Subtype": Name("Image")}}
	formStream := &rawStream{dict: Dict{"Type": Name("XObject"), "Subtype": Name("Form")}}
	res := Dict{
		"XObject": Dict{
			"I1":  imgStream,
			"I2":  imgStream,
			"Fm1": formStream,
		},
	}

	// Content has two raster image draws, one Form XObject draw, one inline
	// image, one vector rectangle, and one digital text block.
	content := []byte(
		"q 300 0 0 400 0 0 cm /I1 Do Q\n" +
			"q 100 0 0 100 0 0 cm BI /W 2 /H 1 /CS /G /BPC 8 ID \x11\x22 EI Q\n" +
			"0 0 1 RG 10 10 280 380 re S\n" +
			"q /Fm1 Do Q\n" +
			"q 50 0 0 50 0 0 cm /I2 Do Q\n" +
			"BT /F1 11 Tf 1 0 0 1 180 25 Tm (BATES-0042) Tj ET\n",
	)

	// Even if Fm1 is erroneously included in scanNames, stripScannedImageDoOps
	// MUST NEVER remove Form XObjects. And I2 is omitted from scanNames so it stays.
	got := stripScannedImageDoOps(content, res, nil, map[Name]bool{
		"I1":  true,
		"Fm1": true,
	})
	s := string(got)

	if strings.Contains(s, "/I1 Do") {
		t.Errorf("/I1 Do was not stripped:\n%s", s)
	}
	if strings.Contains(s, "BI ") || strings.Contains(s, " EI") {
		t.Errorf("inline image BI..ID..EI was not stripped:\n%s", s)
	}
	if !strings.Contains(s, "/Fm1 Do") {
		t.Errorf("Form XObject /Fm1 Do was wrongly stripped:\n%s", s)
	}
	if !strings.Contains(s, "/I2 Do") {
		t.Errorf("unlisted Image /I2 Do was wrongly stripped:\n%s", s)
	}
	if !strings.Contains(s, "10 10 280 380 re S") {
		t.Errorf("vector border was lost:\n%s", s)
	}
	if !strings.Contains(s, "(BATES-0042) Tj") {
		t.Errorf("digital text was lost:\n%s", s)
	}
}

func TestScanHybridEmitPreservedPageEndToEnd(t *testing.T) {
	// Create a realistic hybrid PDF:
	// - Full-page scanned image (cream paper with dark-red "scanned text" bar in the middle)
	// - Crisp blue vector border drawn on top of the scan
	// - Digital Bates stamp "BATES-0042" in CourierBold (bottom-right)
	// - Digital header "CONFIDENTIAL EXHIBIT" in TimesBold (top-left) -> >= 20 visible chars -> PageHybrid
	// - Digital clickable URI link annotation over "BATES-0042"
	// - Digital sticky note annotation
	scanImg := image.NewNRGBA(image.Rect(0, 0, 300, 400))
	cream := color.NRGBA{248, 245, 235, 255}
	oldScanInk := color.NRGBA{190, 20, 20, 255}
	drawFilledRect(scanImg, 0, 0, 300, 400, cream)
	drawFilledRect(scanImg, 40, 120, 260, 180, oldScanInk)

	srcDoc := New()
	imObj, err := srcDoc.AddImage(scanImg)
	if err != nil {
		t.Fatal(err)
	}
	sp := srcDoc.AddPageSize(PageSize{W: 300, H: 400})
	sp.DrawImage(imObj, 0, 0, 300, 400)
	sp.SetStrokeColor(RGB(0, 70, 180))
	sp.SetLineWidth(2)
	sp.Rect(10, 10, 280, 380, Stroke)
	sp.SetFillColor(RGB(10, 10, 10))
	sp.SetFont(TimesBold, 10)
	sp.Text(20, 26, "CONFIDENTIAL EXHIBIT")
	sp.SetFont(CourierBold, 11)
	sp.Text(190, 376, "BATES-0042")
	sp.LinkURL(188, 364, 78, 16, "https://example.com/bates/0042")
	sp.AddNote(22, 352, "Verified digital stamp", NoteOptions{Author: "Counsel"})

	srcBytes := docBytes(t, srcDoc)
	r := NewReaderOrFail(t, srcBytes)

	info := classifyPage(r, 0)
	if info.kind != PageHybrid {
		t.Fatalf("classifyPage = %q, want %q (visible=%d cov=%.2f)",
			info.kind, PageHybrid, info.visibleChars, info.totalCoverage)
	}
	if !canPreserveHybridVectors(info, 0, 0) {
		t.Fatal("canPreserveHybridVectors returned false on standard upright hybrid page")
	}

	// Build a text-free inpainted backdrop (same cream paper, WITHOUT oldScanInk!).
	inpainted := image.NewNRGBA(image.Rect(0, 0, 300, 400))
	drawFilledRect(inpainted, 0, 0, 300, 400, cream)

	outDoc := New()
	outDoc.Compress = true
	outDoc.docLang = "en"

	page, ok, err := emitHybridPreservedPage(outDoc, r, 0, info, inpainted, nil, nil)
	if err != nil {
		t.Fatalf("emitHybridPreservedPage error: %v", err)
	}
	if !ok || page == nil {
		t.Fatalf("emitHybridPreservedPage ok=%v page=%v, want ok=true non-nil page", ok, page)
	}

	// Draw newly converted live editable OCR text on top of the preserved page.
	page.SetFont(Helvetica, 12)
	page.SetFillColor(RGB(20, 20, 20))
	page.Text(40, 150, "Scanned body restored cleanly.")

	outBytes := docBytes(t, outDoc)
	rOut := NewReaderOrFail(t, outBytes)
	if rOut.NumPages() != 1 {
		t.Fatalf("output NumPages = %d, want 1", rOut.NumPages())
	}

	// 1. PageText must contain BOTH original digital text AND newly emitted OCR text.
	txt, err := rOut.PageText(0)
	if err != nil {
		t.Fatalf("PageText(0): %v", err)
	}
	for _, want := range []string{"BATES-0042", "CONFIDENTIAL EXHIBIT", "Scanned body restored cleanly."} {
		if !strings.Contains(txt, want) {
			t.Errorf("PageText(0) missing %q; got:\n%s", want, txt)
		}
	}

	// 2. Original digital fragments must keep their exact original PDF fonts!
	frags, err := rOut.PageTextFragments(0)
	if err != nil {
		t.Fatalf("PageTextFragments(0): %v", err)
	}
	foundBatesFont := ""
	foundHeaderFont := ""
	foundOCRFont := ""
	for _, f := range frags {
		switch {
		case strings.Contains(f.Text, "BATES-0042"):
			foundBatesFont = f.FontName
		case strings.Contains(f.Text, "CONFIDENTIAL EXHIBIT"):
			foundHeaderFont = f.FontName
		case strings.Contains(f.Text, "Scanned body restored cleanly."):
			foundOCRFont = f.FontName
		}
	}
	if foundBatesFont != "Courier-Bold" {
		t.Errorf("BATES-0042 FontName = %q, want %q", foundBatesFont, "Courier-Bold")
	}
	if foundHeaderFont != "Times-Bold" {
		t.Errorf("CONFIDENTIAL EXHIBIT FontName = %q, want %q", foundHeaderFont, "Times-Bold")
	}
	if foundOCRFont != "Helvetica" {
		t.Errorf("newly drawn OCR text FontName = %q, want %q", foundOCRFont, "Helvetica")
	}

	// 3. Clickable URI link annotation and sticky note must survive intact!
	annots, err := rOut.Annotations(0)
	if err != nil {
		t.Fatalf("Annotations(0): %v", err)
	}
	var sawLink, sawNote bool
	for _, a := range annots {
		if a.Type == AnnotLink && a.URL == "https://example.com/bates/0042" {
			sawLink = true
		}
		if a.Type == AnnotText && a.Contents == "Verified digital stamp" {
			sawNote = true
		}
	}
	if !sawLink {
		t.Errorf("clickable link annotation lost; got annots=%+v", annots)
	}
	if !sawNote {
		t.Errorf("sticky note annotation lost; got annots=%+v", annots)
	}

	// 4. Underlying scan image must be replaced by the text-free inpainted backdrop!
	imgs, err := rOut.PageImages(0)
	if err != nil {
		t.Fatalf("PageImages(0): %v", err)
	}
	if len(imgs) != 1 {
		t.Fatalf("expected exactly 1 backdrop image after stripping original scan, got %d", len(imgs))
	}
	decoded, err := imgs[0].Decode()
	if err != nil {
		t.Fatalf("decoding replacement backdrop image: %v", err)
	}
	backdropNRGBA := toNRGBA(decoded)
	// Pixel at (100, 150) used to be oldScanInk (190, 20, 20); must now be cream!
	gotPx := backdropNRGBA.NRGBAAt(100, 150)
	if absInt(int(gotPx.R)-int(cream.R)) > 4 || absInt(int(gotPx.G)-int(cream.G)) > 4 || absInt(int(gotPx.B)-int(cream.B)) > 4 {
		t.Errorf("replacement backdrop pixel at (100,150) = %+v, want clean cream %+v (old scan was not replaced!)", gotPx, cream)
	}

	// 5. Render the preserved page to confirm vector border sits ON TOP of the backdrop!
	rendered, err := rOut.RenderPage(0, RenderOpts{
		DPI:                 72,
		IncludeVector:       true,
		IncludeRasterImages: true,
		IncludeText:         true,
	})
	if err != nil {
		t.Fatalf("RenderPage(0): %v", err)
	}
	renNRGBA := toNRGBA(rendered)
	// Top vector border runs along y=10, x=10..290 in blue RGB(0,70,180).
	borderPx := renNRGBA.NRGBAAt(150, 10)
	if borderPx.B < 140 || borderPx.R > 40 {
		t.Errorf("original blue vector border missing or hidden behind backdrop at (150,10): got %+v", borderPx)
	}
}

func TestScanHybridTiledInlineAndEncodedBackdrops(t *testing.T) {
	// 1. Multi-strip (4 horizontal strips) hybrid PDF + JPEG backdrop.
	t.Run("multi-strip with JPEG backdrop", func(t *testing.T) {
		src := New()
		p := src.AddPageSize(PageSize{W: 200, H: 200})
		for s := 0; s < 4; s++ {
			strip := image.NewNRGBA(image.Rect(0, 0, 200, 50))
			drawFilledRect(strip, 0, 0, 200, 50, color.NRGBA{200, 40, 40, 255})
			im, err := src.AddImage(strip)
			if err != nil {
				t.Fatal(err)
			}
			p.DrawImage(im, 0, float64(s*50), 200, 50)
		}
		p.SetFont(Courier, 10)
		p.Text(10, 190, "DIGITAL-STRIP-BATES-001")

		r := NewReaderOrFail(t, docBytes(t, src))
		info := classifyPage(r, 0)
		if info.kind != PageHybrid {
			t.Fatalf("kind = %q, want hybrid", info.kind)
		}

		clean := image.NewNRGBA(image.Rect(0, 0, 200, 200))
		drawFilledRect(clean, 0, 0, 200, 200, color.NRGBA{240, 240, 240, 255})
		var jpegBuf bytes.Buffer
		if err := jpeg.Encode(&jpegBuf, clean, &jpeg.Options{Quality: 92}); err != nil {
			t.Fatal(err)
		}

		outDoc := New()
		pg, ok, err := emitHybridPreservedPage(outDoc, r, 0, info, nil, jpegBuf.Bytes(), nil)
		if err != nil || !ok || pg == nil {
			t.Fatalf("emitHybridPreservedPage failed: ok=%v err=%v", ok, err)
		}
		rOut := NewReaderOrFail(t, docBytes(t, outDoc))
		imgs, err := rOut.PageImages(0)
		if err != nil || len(imgs) != 1 {
			t.Fatalf("expected 1 unified backdrop image replacing 4 strips, got %d (err=%v)", len(imgs), err)
		}
		if imgs[0].Filter != "DCTDecode" {
			t.Errorf("backdrop filter = %q, want DCTDecode", imgs[0].Filter)
		}
		txt, _ := rOut.PageText(0)
		if !strings.Contains(txt, "DIGITAL-STRIP-BATES-001") {
			t.Errorf("digital Bates text lost: %q", txt)
		}
	})

	// 2. Inline image (BI..ID..EI) hybrid PDF + Grayscale backdrop.
	t.Run("inline image with Gray backdrop", func(t *testing.T) {
		src := New()
		p := src.AddPageSize(PageSize{W: 200, H: 200})
		// 2x2 raw 8-bit DeviceGray inline image covering the full 200x200 page.
		p.op("q 200 0 0 200 0 0 cm BI /W 2 /H 2 /CS /G /BPC 8 ID \x10\x20\x30\x40 EI Q")
		p.SetFont(HelveticaBold, 10)
		p.Text(15, 185, "INLINE-HYBRID-BATES-007")

		r := NewReaderOrFail(t, docBytes(t, src))
		info := classifyPage(r, 0)
		if info.kind != PageHybrid {
			t.Fatalf("kind = %q, want hybrid", info.kind)
		}

		gray := image.NewGray(image.Rect(0, 0, 200, 200))
		for i := range gray.Pix {
			gray.Pix[i] = 245
		}

		outDoc := New()
		pg, ok, err := emitHybridPreservedPage(outDoc, r, 0, info, nil, nil, gray)
		if err != nil || !ok || pg == nil {
			t.Fatalf("emitHybridPreservedPage failed: ok=%v err=%v", ok, err)
		}
		rOut := NewReaderOrFail(t, docBytes(t, outDoc))
		outContent, err := rOut.pageContent(rOut.pages[0].dict)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(outContent, []byte("BI ")) {
			t.Errorf("inline image BI operator was not stripped from output content")
		}
		imgs, err := rOut.PageImages(0)
		if err != nil || len(imgs) != 1 || imgs[0].ColorSpace != "DeviceGray" {
			t.Fatalf("expected 1 DeviceGray backdrop image, got %+v (err=%v)", imgs, err)
		}
		txt, _ := rOut.PageText(0)
		if !strings.Contains(txt, "INLINE-HYBRID-BATES-007") {
			t.Errorf("digital text lost: %q", txt)
		}
	})

	// 3. Digital-only Form XObject stamp alongside top-level scan image must be preserved!
	t.Run("preserves digital-only Form XObject stamp", func(t *testing.T) {
		// Create a pure digital stamp page to embed as a Form XObject.
		stampDoc := New()
		sp := stampDoc.AddPageSize(PageSize{W: 200, H: 200})
		sp.SetFont(TimesBold, 11)
		sp.Text(15, 185, "OFFICIAL-FORM-STAMP-99")
		stampReader := NewReaderOrFail(t, docBytes(t, stampDoc))

		// Build hybrid page: top-level scan image + digital-only Form XObject.
		scan := image.NewNRGBA(image.Rect(0, 0, 200, 200))
		drawFilledRect(scan, 0, 0, 200, 200, color.NRGBA{230, 180, 180, 255})

		// ImportPage puts the stamp into a Form XObject /X1 on the page; then
		// we add a top-level scan image on the same page.
		src := New()
		pg, err := src.ImportPage(stampReader, 0)
		if err != nil {
			t.Fatal(err)
		}
		scanIm, err := src.AddImage(scan)
		if err != nil {
			t.Fatal(err)
		}
		pg.DrawImage(scanIm, 0, 0, 200, 200)

		r := NewReaderOrFail(t, docBytes(t, src))
		info := classifyPage(r, 0)
		if info.kind != PageHybrid {
			t.Fatalf("kind = %q, want hybrid", info.kind)
		}

		clean := image.NewNRGBA(image.Rect(0, 0, 200, 200))
		drawFilledRect(clean, 0, 0, 200, 200, color.NRGBA{252, 252, 252, 255})
		outDoc := New()
		outPage, ok, err := emitHybridPreservedPage(outDoc, r, 0, info, clean, nil, nil)
		if err != nil || !ok || outPage == nil {
			t.Fatalf("expected digital-only Form XObject to be preserved cleanly; ok=%v err=%v", ok, err)
		}

		rOut := NewReaderOrFail(t, docBytes(t, outDoc))
		txt, _ := rOut.PageText(0)
		if !strings.Contains(txt, "OFFICIAL-FORM-STAMP-99") {
			t.Errorf("digital Form XObject text lost: %q", txt)
		}
		imgs, _ := rOut.PageImages(0)
		if len(imgs) != 1 {
			t.Fatalf("expected 1 replaced backdrop image, got %d", len(imgs))
		}
	})
}

func TestScanHybridFormXObjectFallbackSafety(t *testing.T) {
	// Helper: build an inner hybrid page (scan image + digital text) and wrap
	// it inside a Form XObject via outer.ImportPage(inner, 0) so the outer
	// page's ONLY top-level op is `/X1 Do` where `/X1` is a Form XObject
	// containing BOTH a raster scan image AND digital text!
	t.Run("scan inside Form XObject mixed with digital text returns ok=false", func(t *testing.T) {
		inner := New()
		scan := image.NewNRGBA(image.Rect(0, 0, 200, 200))
		drawFilledRect(scan, 0, 0, 200, 200, color.NRGBA{240, 240, 240, 255})
		im, err := inner.AddImage(scan)
		if err != nil {
			t.Fatal(err)
		}
		ip := inner.AddPageSize(PageSize{W: 200, H: 200})
		ip.DrawImage(im, 0, 0, 200, 200)
		ip.SetFont(Helvetica, 11)
		ip.Text(15, 185, "FORM-MIXED-DIGITAL-TEXT")
		innerReader := NewReaderOrFail(t, docBytes(t, inner))

		outer := New()
		if _, err := outer.ImportPage(innerReader, 0); err != nil {
			t.Fatal(err)
		}
		r := NewReaderOrFail(t, docBytes(t, outer))
		info := classifyPage(r, 0)
		if info.kind != PageHybrid {
			t.Fatalf("classifyPage = %q, want hybrid", info.kind)
		}

		backdrop := image.NewNRGBA(image.Rect(0, 0, 200, 200))
		drawFilledRect(backdrop, 0, 0, 200, 200, color.NRGBA{255, 255, 255, 255})

		outDoc := New()
		pg, ok, err := emitHybridPreservedPage(outDoc, r, 0, info, backdrop, nil, nil)
		if err != nil {
			t.Fatalf("expected nil error on safe fallback, got %v", err)
		}
		if ok || pg != nil {
			t.Fatalf("expected safe fallback (nil, false, nil) for scan inside Form XObject, got pg=%v ok=%v", pg, ok)
		}
		// Crucial: fallback must NOT leave any orphan page or editable in outDoc!
		if len(outDoc.pages) != 0 || len(outDoc.editables) != 0 {
			t.Fatalf("fallback mutated outDoc: pages=%d editables=%d", len(outDoc.pages), len(outDoc.editables))
		}
	})

	// Even when a page ALSO has a top-level image alongside a Form XObject that
	// wraps a raster scan + digital text, it must STILL refuse and fall back
	// cleanly rather than partially stripping or risking deleting Form text.
	t.Run("mixed Form XObject alongside top-level image still falls back safely", func(t *testing.T) {
		inner := New()
		scan := image.NewNRGBA(image.Rect(0, 0, 200, 200))
		drawFilledRect(scan, 0, 0, 200, 200, color.NRGBA{240, 240, 240, 255})
		im, err := inner.AddImage(scan)
		if err != nil {
			t.Fatal(err)
		}
		ip := inner.AddPageSize(PageSize{W: 200, H: 200})
		ip.DrawImage(im, 0, 0, 200, 200)
		ip.SetFont(Helvetica, 11)
		ip.Text(15, 185, "MIXED-NESTED-TEXT-999")
		innerReader := NewReaderOrFail(t, docBytes(t, inner))

		outer := New()
		op, err := outer.ImportPage(innerReader, 0)
		if err != nil {
			t.Fatal(err)
		}
		topIm, err := outer.AddImage(scan)
		if err != nil {
			t.Fatal(err)
		}
		op.DrawImage(topIm, 0, 0, 50, 50)

		r := NewReaderOrFail(t, docBytes(t, outer))
		info := classifyPage(r, 0)

		backdrop := image.NewNRGBA(image.Rect(0, 0, 200, 200))
		drawFilledRect(backdrop, 0, 0, 200, 200, color.NRGBA{255, 255, 255, 255})

		outDoc := New()
		pg, ok, err := emitHybridPreservedPage(outDoc, r, 0, info, backdrop, nil, nil)
		if err != nil || ok || pg != nil {
			t.Fatalf("expected safe fallback (nil, false, nil), got pg=%v ok=%v err=%v", pg, ok, err)
		}
		if len(outDoc.pages) != 0 || len(outDoc.editables) != 0 {
			t.Fatalf("fallback mutated outDoc: pages=%d editables=%d", len(outDoc.pages), len(outDoc.editables))
		}
	})

	// Image-only Form XObject + top-level digital text must ALSO fall back safely.
	t.Run("image-only Form XObject with top-level digital text falls back safely", func(t *testing.T) {
		imgDoc := New()
		scan := image.NewNRGBA(image.Rect(0, 0, 200, 200))
		drawFilledRect(scan, 0, 0, 200, 200, color.NRGBA{235, 235, 235, 255})
		im, err := imgDoc.AddImage(scan)
		if err != nil {
			t.Fatal(err)
		}
		ip := imgDoc.AddPageSize(PageSize{W: 200, H: 200})
		ip.DrawImage(im, 0, 0, 200, 200)
		imgReader := NewReaderOrFail(t, docBytes(t, imgDoc))

		outer := New()
		op, err := outer.ImportPage(imgReader, 0)
		if err != nil {
			t.Fatal(err)
		}
		op.SetFont(CourierBold, 10)
		op.Text(15, 185, "TOP-LEVEL-DIGITAL-BATES-55")

		r := NewReaderOrFail(t, docBytes(t, outer))
		info := classifyPage(r, 0)
		if info.kind != PageHybrid {
			t.Fatalf("classifyPage = %q, want hybrid", info.kind)
		}

		backdrop := image.NewNRGBA(image.Rect(0, 0, 200, 200))
		drawFilledRect(backdrop, 0, 0, 200, 200, color.NRGBA{255, 255, 255, 255})

		outDoc := New()
		pg, ok, err := emitHybridPreservedPage(outDoc, r, 0, info, backdrop, nil, nil)
		if err != nil || ok || pg != nil {
			t.Fatalf("expected safe fallback (nil, false, nil), got pg=%v ok=%v err=%v", pg, ok, err)
		}
		if len(outDoc.pages) != 0 || len(outDoc.editables) != 0 {
			t.Fatalf("fallback mutated outDoc: pages=%d editables=%d", len(outDoc.pages), len(outDoc.editables))
		}
	})
}

func TestScanHybridCTMIsolationTaggedParagraphAndFlows(t *testing.T) {
	// Verify two tricky real-world interactions on a preserved hybrid page:
	// 1. Original hybrid content leaves a lingering non-identity CTM (0.5 scale)
	//    and an existing /MCID 0 BDC marker without restoring Q.
	// 2. emitConvertedParagraph writes Tagged PDF OCR text on top of ep.Page:
	//    - New OCR text lands at exact unscaled page coordinates (x=40, y=120),
	//      proving closedOff(...) isolated the original page's lingering CTM!
	//    - New OCR paragraph gets MCID >= 1 (zero collision with source MCID 0)!
	//    - Output passes NewReader, Tagged(), PageText, PageTextFragments, and Flows()!
	scan := image.NewNRGBA(image.Rect(0, 0, 300, 400))
	drawFilledRect(scan, 0, 0, 300, 400, color.NRGBA{245, 245, 245, 255})

	src := New()
	im, err := src.AddImage(scan)
	if err != nil {
		t.Fatal(err)
	}
	sp := src.AddPageSize(PageSize{W: 300, H: 400})
	sp.DrawImage(im, 0, 0, 300, 400)
	sp.SetFont(CourierBold, 20)
	// Lingering 0.5x scale CTM + existing /MCID 0 marked content!
	sp.op("0.5 0 0 0.5 0 0 cm /P << /MCID 0 >> BDC BT /F1 20 Tf 1 0 0 1 360 40 Tm (BATES-CTM-0099) Tj ET EMC")
	sp.op("BT /F1 20 Tf 1 0 0 1 40 740 Tm (DIGITAL HEADER TEXT) Tj ET")

	r := NewReaderOrFail(t, docBytes(t, src))
	info := classifyPage(r, 0)
	if info.kind != PageHybrid {
		t.Fatalf("classifyPage = %q, want hybrid", info.kind)
	}

	backdrop := image.NewNRGBA(image.Rect(0, 0, 300, 400))
	drawFilledRect(backdrop, 0, 0, 300, 400, color.NRGBA{255, 255, 255, 255})

	outDoc := New()
	outDoc.docLang = "en"
	fm := newScanFontManager(outDoc, false, nil)

	p, ok, err := emitHybridPreservedPage(outDoc, r, 0, info, backdrop, nil, nil)
	if err != nil || !ok || p == nil {
		t.Fatalf("emitHybridPreservedPage failed: ok=%v err=%v", ok, err)
	}
	if p.nextMCID != 1 {
		t.Fatalf("expected p.nextMCID == 1 to avoid colliding with source MCID 0, got %d", p.nextMCID)
	}

	para := convParagraph{
		xPt:          40,
		rightPt:      240,
		yPt:          120,
		fontSizePt:   12,
		lineHeightPt: 15,
		role:         "P",
		lines: []convLine{
			{
				x0Pt:       40,
				x1Pt:       230,
				y0Pt:       109,
				y1Pt:       123,
				baselinePt: 120,
				fontSizePt: 12,
				spans: []convSpan{
					{text: "Fresh editable scanned paragraph", color: Black, x0Pt: 40, x1Pt: 230},
				},
			},
		},
	}
	emitConvertedParagraph(outDoc, p, fm, para, false, true)

	outBytes := docBytes(t, outDoc)
	rOut := NewReaderOrFail(t, outBytes)
	if !rOut.Tagged() || !rOut.MarkedTagged() {
		t.Error("expected tagged output PDF")
	}

	frags, err := rOut.PageTextFragments(0)
	if err != nil {
		t.Fatalf("PageTextFragments(0): %v", err)
	}
	var foundOCR *TextFragment
	var foundBates bool
	for i := range frags {
		if strings.Contains(frags[i].Text, "BATES-CTM-0099") {
			foundBates = true
		}
		if strings.Contains(frags[i].Text, "Fresh editable scanned paragraph") {
			foundOCR = &frags[i]
		}
	}
	if !foundBates {
		t.Errorf("BATES-CTM-0099 missing from fragments: %+v", frags)
	}
	if foundOCR == nil {
		t.Fatalf("newly emitted OCR paragraph missing from fragments: %+v", frags)
	}
	// Must be at (40, 120) with FontSize ~12, NOT scaled by 0.5x from the source page's lingering CTM!
	if foundOCR.X < 38 || foundOCR.X > 42 || foundOCR.Y < 118 || foundOCR.Y > 122 || foundOCR.FontSize < 11 || foundOCR.FontSize > 13 {
		t.Errorf("lingering CTM leaked into OCR paragraph: got X=%.2f Y=%.2f FontSize=%.2f, want ~(40, 120, 12)",
			foundOCR.X, foundOCR.Y, foundOCR.FontSize)
	}

	// Verify gopdf Update/Flows editability on the hybrid preserved page!
	u := Update(rOut)
	upg, err := u.Page(0)
	if err != nil {
		t.Fatalf("Update.Page(0): %v", err)
	}
	if len(upg.Flows()) == 0 {
		t.Error("expected editable Flows() on preserved hybrid page")
	}
}
