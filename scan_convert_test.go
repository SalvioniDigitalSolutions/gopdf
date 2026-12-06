package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"strings"
	"testing"
)

// mockLayoutOCR is a deterministic local OCR stub for fast unit tests.
type mockLayoutOCR struct {
	fn  func(img image.Image) OCRPageLayout
	rot int
}

func (m *mockLayoutOCR) Recognize(img image.Image) ([]OCRWord, error) {
	lay := m.fn(img)
	out := make([]OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

func (m *mockLayoutOCR) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	return m.fn(img), nil
}

func (m *mockLayoutOCR) DetectOrientation(img image.Image) (int, error) {
	return m.rot, nil
}

// drawFilledRect paints a solid rectangle on an NRGBA canvas.
func drawFilledRect(img *image.NRGBA, x0, y0, x1, y1 int, c color.NRGBA) {
	b := img.Bounds()
	for y := max(b.Min.Y, y0); y < min(b.Max.Y, y1); y++ {
		for x := max(b.Min.X, x0); x < min(b.Max.X, x1); x++ {
			img.SetNRGBA(x, y, c)
		}
	}
}

// drawFakeGlyphStripes paints simple dark/colored vertical-bar "letter" shapes
// inside a word bounding box so ink analysis and inpainting have real pixels.
func drawFakeGlyphStripes(img *image.NRGBA, x, y, w, h int, c color.NRGBA) {
	for gx := x + 2; gx < x+w-2; gx += 6 {
		drawFilledRect(img, gx, y+2, gx+3, y+h-2, c)
		drawFilledRect(img, gx, y+2, min(gx+5, x+w-2), y+4, c)
	}
}

func TestScanInpaintingPreservesTemplatesAndRules(t *testing.T) {
	// 400x300 template:
	// - Cream paper background (250, 246, 236)
	// - Navy banner (20, 50, 110) at y=10..70 with WHITE text at (30,25,140,28)
	// - Red decorative logo square at (330,18,380,62)
	// - Crisp 2px dark table horizontal rule at y=140, x=20..380
	// - Dark text right above the rule at (30, 115, 160, 22)
	img := image.NewNRGBA(image.Rect(0, 0, 400, 300))
	cream := color.NRGBA{250, 246, 236, 255}
	navy := color.NRGBA{20, 50, 110, 255}
	redLogo := color.NRGBA{200, 30, 40, 255}
	ruleCol := color.NRGBA{40, 40, 40, 255}
	white := color.NRGBA{255, 255, 255, 255}
	darkInk := color.NRGBA{25, 25, 25, 255}

	drawFilledRect(img, 0, 0, 400, 300, cream)
	drawFilledRect(img, 10, 10, 390, 70, navy)
	drawFilledRect(img, 330, 18, 380, 62, redLogo)
	drawFilledRect(img, 20, 140, 380, 142, ruleCol) // 2px table border

	drawFakeGlyphStripes(img, 30, 25, 140, 28, white)
	drawFakeGlyphStripes(img, 30, 115, 160, 22, darkInk)

	bg := estimatePaperBackground(img)
	if absInt(int(bg[0])-250) > 6 || absInt(int(bg[1])-246) > 6 || absInt(int(bg[2])-236) > 6 {
		t.Fatalf("estimatePaperBackground = %v, want ~(250,246,236)", bg)
	}

	sl := detectStructuralLines(img, bg)
	if len(sl.hLines) == 0 {
		t.Fatalf("expected horizontal rule at y=140 to be detected")
	}
	if !sl.isProtected(100, 140) || !sl.isProtected(100, 141) {
		t.Fatalf("table rule at y=140..141 was not protected")
	}
	// Thick navy banner must NOT be misclassified as a thin structural line.
	if sl.isProtected(80, 40) {
		t.Fatalf("solid navy banner interior should not be protected as a thin rule")
	}

	raw := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "HEADER", X: 28, Y: 23, W: 144, H: 32, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1},
		{OCRWord: OCRWord{Text: "Invoice", X: 28, Y: 113, W: 164, H: 27, Confidence: 0.95}, Block: 2, Paragraph: 1, Line: 1},
	}
	analyzed := analyzeOCRWords(img, raw, sl, 0.25)
	if len(analyzed) != 2 {
		t.Fatalf("analyzed %d words, want 2", len(analyzed))
	}
	// White text on navy banner must detect white ink color!
	if analyzed[0].fg.R < 220 || analyzed[0].fg.G < 220 || analyzed[0].fg.B < 220 {
		t.Errorf("banner white text fg = %+v, want white", analyzed[0].fg)
	}
	// Dark text on cream paper must detect near-black ink color!
	if analyzed[1].fg.R > 40 || analyzed[1].fg.G > 40 || analyzed[1].fg.B > 40 {
		t.Errorf("paper dark text fg = %+v, want black", analyzed[1].fg)
	}

	out := inpaintRecognizedText(img, analyzed, sl)

	// 1. Inside banner where white text sat -> must now be navy blue, NOT white!
	cBanner := out.NRGBAAt(50, 35)
	if absInt(int(cBanner.R)-20) > 12 || absInt(int(cBanner.G)-50) > 12 || absInt(int(cBanner.B)-110) > 12 {
		t.Errorf("inpainted banner pixel = %+v, want navy ~(20,50,110)", cBanner)
	}
	// 2. On cream paper where dark text sat -> must now be cream!
	cPaper := out.NRGBAAt(50, 125)
	if absInt(int(cPaper.R)-250) > 10 || absInt(int(cPaper.G)-246) > 10 || absInt(int(cPaper.B)-236) > 10 {
		t.Errorf("inpainted paper pixel = %+v, want cream ~(250,246,236)", cPaper)
	}
	// 3. Table horizontal rule right next to word box -> must stay unbroken!
	cRule := out.NRGBAAt(80, 140)
	if cRule != ruleCol {
		t.Errorf("table rule pixel = %+v, want untouched %+v", cRule, ruleCol)
	}
	// 4. Red logo untouched bit-for-bit!
	if got := out.NRGBAAt(350, 40); got != redLogo {
		t.Errorf("logo pixel = %+v, want untouched %+v", got, redLogo)
	}
}

func TestScanDeskewDetectionAndCorrection(t *testing.T) {
	// Render a crisp multi-line text document, tilt it by +3.5 deg, and verify
	// detectSkewAngle finds approximately -3.5 deg to bring it back upright.
	doc := New()
	p := doc.AddPageSize(A4)
	p.SetFont(Helvetica, 13)
	for i := 0; i < 18; i++ {
		p.Text(60, 80+float64(i)*28, "The quick brown fox jumps over the lazy dog across the scanned page.")
	}
	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)
	rendered, err := r.RenderPage(0, RenderOpts{
		DPI:            150,
		IncludeText:    true,
		IncludeVector:  true,
		SubstituteFont: SystemFonts(),
	})
	if err != nil {
		t.Fatal(err)
	}
	straight := toNRGBA(rendered)
	bg := estimatePaperBackground(straight)

	// Straight page should return 0 (no needless resampling).
	if deg := detectSkewAngle(straight, bg); deg != 0 {
		t.Errorf("straight page skew = %.2f, want 0", deg)
	}

	// Tilt by +3.5 degrees clockwise; correction should be approximately -3.5 deg.
	tilted := rotateBilinear(straight, 3.5, bg)
	corr := detectSkewAngle(tilted, bg)
	if math.Abs(corr-(-3.5)) > 0.75 {
		t.Errorf("detected deskew angle = %.2f deg, want ~ -3.50 deg", corr)
	}
}

func TestScanMixedDigitalScannedBlankAndStaleOCR(t *testing.T) {
	// Build a 4-page PDF with metadata, bookmark, page labels, and attachment:
	// Page 0: Born-digital page -> preserved losslessly!
	// Page 1: Scanned image-only page -> converted to live editable PDF!
	// Page 2: Scanned page with stale invisible (3 Tr) OCR text "STALE_GHOST" -> stripped & re-converted!
	// Page 3: Blank page -> preserved cleanly!
	scanImg := image.NewNRGBA(image.Rect(0, 0, 600, 800))
	drawFilledRect(scanImg, 0, 0, 600, 800, color.NRGBA{255, 255, 255, 255})
	drawFakeGlyphStripes(scanImg, 60, 80, 220, 24, color.NRGBA{15, 15, 15, 255})
	drawFakeGlyphStripes(scanImg, 60, 120, 320, 16, color.NRGBA{20, 20, 20, 255})
	drawFakeGlyphStripes(scanImg, 60, 144, 300, 16, color.NRGBA{20, 20, 20, 255})

	srcDoc := New()
	srcDoc.SetInfo(Info{Title: "Mixed Packet", Author: "Ada Lovelace"})
	srcDoc.SetPageLabels([]PageLabelRange{{From: 0, Style: LabelDecimal}})
	_ = srcDoc.Attach("notes.txt", []byte("original attachment"))

	p0 := srcDoc.AddPageSize(A4)
	p0.SetFont(Helvetica, 12)
	p0.Text(72, 100, "Born digital page with vector text preserved intact.")
	srcDoc.AddOutline(nil, "Digital Cover", p0, 80)

	imgObj, err := srcDoc.AddImage(scanImg)
	if err != nil {
		t.Fatal(err)
	}
	p1 := srcDoc.AddPageSize(PageSize{W: 300, H: 400})
	p1.DrawImage(imgObj, 0, 0, 300, 400)
	srcDoc.AddOutline(nil, "Scanned Page", p1, 40)

	p2 := srcDoc.AddPageSize(PageSize{W: 300, H: 400})
	p2.DrawImage(imgObj, 0, 0, 300, 400)
	// Add stale invisible render-mode-3 OCR text directly.
	p2.SetFont(Helvetica, 12)
	p2.op("BT 3 Tr /F1 12 Tf 30 350 Td (STALE_GHOST) Tj ET")

	srcDoc.AddPageSize(A4) // Page 3: blank

	srcBytes := docBytes(t, srcDoc)

	stub := &mockLayoutOCR{
		fn: func(img image.Image) OCRPageLayout {
			b := img.Bounds()
			sx := float64(b.Dx()) / 600.0
			sy := float64(b.Dy()) / 800.0
			s := func(x, y, w, h int, txt string, blk, par, ln int) OCRLayoutWord {
				return OCRLayoutWord{
					OCRWord: OCRWord{
						Text:       txt,
						X:          int(math.Round(float64(x) * sx)),
						Y:          int(math.Round(float64(y) * sy)),
						W:          int(math.Round(float64(w) * sx)),
						H:          int(math.Round(float64(h) * sy)),
						Confidence: 0.95,
					},
					Block: blk, Paragraph: par, Line: ln,
				}
			}
			return OCRPageLayout{
				Words: []OCRLayoutWord{
					s(60, 80, 220, 24, "QUARTERLY REPORT", 1, 1, 1),
					s(60, 120, 150, 16, "Editable", 2, 1, 1),
					s(220, 120, 160, 16, "paragraph", 2, 1, 1),
					s(60, 144, 150, 16, "continues", 2, 1, 2),
					s(220, 144, 140, 16, "smoothly.", 2, 1, 2),
				},
			}
		},
	}

	outBytes, rep, err := ConvertScannedBytes(srcBytes, ScanConvertOptions{
		OCR:     stub,
		Workers: 2,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}
	if !rep.Verified {
		t.Fatal("expected report.Verified == true")
	}
	if rep.TotalPages != 4 || rep.DigitalPages != 1 || rep.ScannedPages != 2 || rep.BlankPages != 1 {
		t.Fatalf("unexpected page counts: %+v", rep)
	}
	if !rep.Pages[0].PreservedDigital {
		t.Error("page 0 should have been preserved as digital")
	}

	rOut := NewReaderOrFail(t, outBytes)
	if info := rOut.Info(); info.Title != "Mixed Packet" || info.Author != "Ada Lovelace" {
		t.Errorf("metadata lost: %+v", info)
	}
	if len(rOut.PageLabels()) != 1 {
		t.Errorf("page labels lost: %+v", rOut.PageLabels())
	}
	if atts := rOut.Attachments(); len(atts) != 1 || atts[0].Name != "notes.txt" {
		t.Errorf("attachments lost: %+v", atts)
	}
	if !rOut.Tagged() || !rOut.MarkedTagged() {
		t.Error("converted PDF should be marked as Tagged PDF")
	}
	if headings := rOut.StructOutline(); len(headings) == 0 {
		t.Error("expected H1/H2 heading in StructOutline")
	}

	t0, _ := rOut.PageText(0)
	if !strings.Contains(t0, "Born digital page") {
		t.Errorf("page 0 text = %q", t0)
	}
	t1, _ := rOut.PageText(1)
	if !strings.Contains(t1, "QUARTERLY REPORT") || !strings.Contains(t1, "Editable paragraph") {
		t.Errorf("page 1 text = %q", t1)
	}
	t2, _ := rOut.PageText(2)
	if strings.Contains(t2, "STALE_GHOST") {
		t.Errorf("stale invisible OCR text leaked into page 2: %q", t2)
	}
	if !strings.Contains(t2, "Editable paragraph") {
		t.Errorf("page 2 missing freshly converted text: %q", t2)
	}

	// Verify converted scanned page 1 is genuinely editable with gopdf.Flows()
	// including typing brand-new characters absent from the scan ("ZQX 987")!
	u := Update(rOut)
	pg1, err := u.Page(1)
	if err != nil {
		t.Fatal(err)
	}
	flows := pg1.Flows()
	if len(flows) < 2 {
		t.Fatalf("expected >= 2 editable Flows on page 1, got %d", len(flows))
	}
	n, err := pg1.ReplaceTextFlow("Editable paragraph continues smoothly.",
		"Brand new edited sentence with ZQX 987 numbers that wraps across multiple editable lines.")
	if err != nil || n == 0 {
		t.Fatalf("ReplaceTextFlow on converted scan failed: n=%d err=%v", n, err)
	}
	var editedBuf bytes.Buffer
	if _, err := u.WriteTo(&editedBuf); err != nil {
		t.Fatalf("saving edited converted PDF: %v", err)
	}
	rEdited := NewReaderOrFail(t, editedBuf.Bytes())
	afterTxt, _ := rEdited.PageText(1)
	flatAfter := strings.Join(strings.Fields(afterTxt), " ")
	if !strings.Contains(flatAfter, "ZQX 987") || !strings.Contains(flatAfter, "multiple editable lines") {
		t.Fatalf("edited text missing after Flow replacement: %q", afterTxt)
	}
}

func TestScanConvertModesSearchableAndRebuild(t *testing.T) {
	scanImg := image.NewNRGBA(image.Rect(0, 0, 500, 600))
	drawFilledRect(scanImg, 0, 0, 500, 600, color.NRGBA{255, 255, 255, 255})
	// Decorative blue logo block (non-text figure) + crisp horizontal divider rule.
	drawFilledRect(scanImg, 360, 30, 460, 90, color.NRGBA{30, 90, 180, 255})
	drawFilledRect(scanImg, 40, 110, 460, 113, color.NRGBA{60, 60, 60, 255})
	drawFakeGlyphStripes(scanImg, 40, 60, 200, 24, color.NRGBA{15, 15, 15, 255})

	srcDoc := New()
	p := srcDoc.AddPageSize(PageSize{W: 250, H: 300})
	im, _ := srcDoc.AddImage(scanImg)
	p.DrawImage(im, 0, 0, 250, 300)
	srcBytes := docBytes(t, srcDoc)

	stub := &mockLayoutOCR{
		fn: func(img image.Image) OCRPageLayout {
			b := img.Bounds()
			sx, sy := float64(b.Dx())/500.0, float64(b.Dy())/600.0
			return OCRPageLayout{
				Words: []OCRLayoutWord{{
					OCRWord: OCRWord{
						Text:       "RebuildTest",
						X:          int(math.Round(40 * sx)),
						Y:          int(math.Round(60 * sy)),
						W:          int(math.Round(200 * sx)),
						H:          int(math.Round(24 * sy)),
						Confidence: 0.96,
					},
					Block: 1, Paragraph: 1, Line: 1,
				}},
			}
		},
	}

	// 1. Searchable mode
	searchOut, repS, err := ConvertScannedBytes(srcBytes, ScanConvertOptions{
		Mode: ConvertSearchable,
		OCR:  stub,
	})
	if err != nil || !repS.Verified {
		t.Fatalf("Searchable mode failed: err=%v rep=%+v", err, repS)
	}
	rS := NewReaderOrFail(t, searchOut)
	if txt, _ := rS.PageText(0); !strings.Contains(txt, "RebuildTest") {
		t.Errorf("Searchable mode text = %q", txt)
	}

	// 2. Rebuild mode (vector rule + cropped blue logo figure + live vector text)
	rebuildOut, repR, err := ConvertScannedBytes(srcBytes, ScanConvertOptions{
		Mode: ConvertRebuild,
		OCR:  stub,
	})
	if err != nil || !repR.Verified {
		t.Fatalf("Rebuild mode failed: err=%v rep=%+v", err, repR)
	}
	if repR.Pages[0].Figures < 1 {
		t.Errorf("expected Rebuild mode to extract >= 1 logo figure, got %d", repR.Pages[0].Figures)
	}
	rR := NewReaderOrFail(t, rebuildOut)
	if txt, _ := rR.PageText(0); !strings.Contains(txt, "RebuildTest") {
		t.Errorf("Rebuild mode text = %q", txt)
	}
}

func TestScanDetectTablesAndFormFields(t *testing.T) {
	// 600x800 scan with:
	// - A 2x2 ruled table at (50..550, 60..160)
	// - "Name:" followed by horizontal fill-in underline at y=240
	// - Empty bordered text box at (140..420, 290..330)
	// - Pre-checked square checkbox at (60..84, 370..394)
	img := image.NewNRGBA(image.Rect(0, 0, 600, 800))
	drawFilledRect(img, 0, 0, 600, 800, color.NRGBA{255, 255, 255, 255})
	blk := color.NRGBA{30, 30, 30, 255}

	// Ruled table: 3 H lines + 3 V lines.
	for _, y := range []int{60, 110, 160} {
		drawFilledRect(img, 50, y, 550, y+2, blk)
	}
	for _, x := range []int{50, 300, 548} {
		drawFilledRect(img, x, 60, x+2, 162, blk)
	}
	drawFakeGlyphStripes(img, 65, 76, 120, 18, blk)
	drawFakeGlyphStripes(img, 320, 76, 120, 18, blk)

	// Form underline after "Name:"
	drawFakeGlyphStripes(img, 50, 218, 70, 20, blk)
	drawFilledRect(img, 130, 238, 420, 240, blk)

	// Empty bordered box for "Email:"
	drawFakeGlyphStripes(img, 50, 300, 70, 20, blk)
	drawFilledRect(img, 140, 290, 420, 292, blk)
	drawFilledRect(img, 140, 330, 420, 332, blk)
	drawFilledRect(img, 140, 290, 142, 332, blk)
	drawFilledRect(img, 418, 290, 420, 332, blk)

	// Pre-checked checkbox (24x24px = 12x12pt) with dark X inside.
	drawFilledRect(img, 60, 370, 84, 372, blk)
	drawFilledRect(img, 60, 392, 84, 394, blk)
	drawFilledRect(img, 60, 370, 62, 394, blk)
	drawFilledRect(img, 82, 370, 84, 394, blk)
	for d := 4; d < 20; d++ {
		drawFilledRect(img, 60+d, 370+d, 62+d, 372+d, blk)
		drawFilledRect(img, 84-d, 370+d, 86-d, 372+d, blk)
	}

	srcDoc := New()
	p := srcDoc.AddPageSize(PageSize{W: 300, H: 400})
	im, _ := srcDoc.AddImage(img)
	p.DrawImage(im, 0, 0, 300, 400)
	srcBytes := docBytes(t, srcDoc)

	stub := &mockLayoutOCR{
		fn: func(m image.Image) OCRPageLayout {
			b := m.Bounds()
			sx, sy := float64(b.Dx())/600.0, float64(b.Dy())/800.0
			mk := func(x, y, w, h int, txt string, blkID int) OCRLayoutWord {
				return OCRLayoutWord{
					OCRWord: OCRWord{
						Text: txt, X: int(math.Round(float64(x) * sx)), Y: int(math.Round(float64(y) * sy)),
						W: int(math.Round(float64(w) * sx)), H: int(math.Round(float64(h) * sy)),
						Confidence: 0.95,
					},
					Block: blkID, Paragraph: 1, Line: 1,
				}
			}
			return OCRPageLayout{
				Words: []OCRLayoutWord{
					mk(65, 76, 120, 18, "Item", 1),
					mk(320, 76, 120, 18, "Amount", 1),
					mk(50, 218, 70, 20, "Name:", 2),
					mk(50, 300, 70, 20, "Email:", 3),
				},
			}
		},
	}

	outBytes, rep, err := ConvertScannedBytes(srcBytes, ScanConvertOptions{
		OCR:         stub,
		DetectForms: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}
	if rep.TotalTables < 1 {
		t.Errorf("expected >= 1 detected table, got %d", rep.TotalTables)
	}
	if rep.TotalForms < 2 {
		t.Errorf("expected >= 2 detected form fields, got %d", rep.TotalForms)
	}
	rOut := NewReaderOrFail(t, outBytes)
	fields := rOut.FormFields()
	if len(fields) < 2 {
		t.Fatalf("FormFields() returned %d fields, want >= 2", len(fields))
	}
	hasName := false
	for _, f := range fields {
		if f.Name == "name" {
			hasName = true
		}
	}
	if !hasName {
		t.Errorf("expected form field named 'name' from label 'Name:', got %+v", fields)
	}
}
