package gopdf

import (
	"bytes"
	"encoding/csv"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// renderRotatedMarginTestPage builds a clean PDF page with horizontal body
// text, a vertical border rule, a bottom-to-top left margin label (+90 CCW),
// and a top-to-bottom right margin label (-90 CW), then rasterizes it at dpi.
func renderRotatedMarginTestPage(t *testing.T, pageW, pageH, dpi float64, leftLabel, rightLabel string, leftColor Color) *image.NRGBA {
	t.Helper()

	doc := New()
	p := doc.AddPageSize(PageSize{W: pageW, H: pageH})
	p.SetFillColor(White)
	p.Rect(0, 0, pageW, pageH, Fill)

	// Thin crisp vertical border rule near the left margin (x = 46pt).
	p.SetStrokeColor(Color{R: 40, G: 40, B: 40})
	p.SetLineWidth(1.2)
	p.Line(46, 30, 46, pageH-30)

	// Horizontal body paragraphs strictly inside the main content column.
	p.SetFillColor(Black)
	p.SetFont(Helvetica, 11)
	p.Text(64, 90, "QUARTERLY COMPLIANCE AGREEMENT")
	p.Text(64, 120, "Standard local document handling policy.")
	p.Text(64, 144, "Retain all page revision identifiers intact.")

	// Emit bottom-to-top left margin label (+90 CCW) at x = 26pt, starting near y = 460pt going up.
	if leftLabel != "" {
		fIdx := doc.addFont(Helvetica)
		p.op("BT 0 1 -1 0 %s %s Tm /%s 11 Tf %s rg (%s) Tj ET",
			fl(26), fl(p.flip(460)), p.resName("F", fIdx+1), leftColor.components(),
			string(escapeString(winAnsiEncode(leftLabel))))
	}

	// Emit top-to-bottom right margin label (-90 CW) at x = pageW-26pt, starting near y = 130pt going down.
	if rightLabel != "" {
		fIdx := doc.addFont(Helvetica)
		p.op("BT 0 -1 1 0 %s %s Tm /%s 11 Tf 0 0 0 rg (%s) Tj ET",
			fl(pageW-26), fl(p.flip(130)), p.resName("F", fIdx+1),
			string(escapeString(winAnsiEncode(rightLabel))))
	}

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)
	rendered, err := r.RenderPage(0, RenderOpts{
		DPI:            dpi,
		IncludeText:    true,
		IncludeVector:  true,
		SubstituteFont: SystemFonts(),
	})
	if err != nil {
		t.Fatalf("RenderPage failed: %v", err)
	}
	return toNRGBA(rendered)
}

func TestScanMarginDetectVerticalBands(t *testing.T) {
	const (
		pageW = 400.0
		pageH = 600.0
		dpi   = 144.0 // 2 px per pt -> 800 x 1200 image
	)
	img := renderRotatedMarginTestPage(t, pageW, pageH, dpi,
		"FORM REV 2026-04 - DO NOT DETACH",
		"CONFIDENTIAL ARCHIVE COPY",
		Color{R: 150, G: 20, B: 20})

	// Paint a solid 24px-wide decorative blue vertical bar in the right margin
	// strip (fill density 1.0 > 0.65 -> must be rejected!).
	drawFilledRect(img, 700, 180, 724, 760, color.NRGBA{30, 80, 170, 255})
	// Paint a small stray speckle in the left margin (too small -> rejected!).
	drawFilledRect(img, 10, 1080, 15, 1085, color.NRGBA{20, 20, 20, 255})
	// Paint a horizontal body word that intrudes into the left 14% strip, and
	// mark it in existing OCR words so it must be ignored.
	drawFakeGlyphStripes(img, 72, 420, 120, 18, color.NRGBA{20, 20, 20, 255})

	bg := estimatePaperBackground(img)
	sl := detectStructuralLines(img, bg)
	if len(sl.vLines) == 0 {
		t.Fatalf("expected vertical border rule at x~92px to be detected")
	}

	existing := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "QUARTERLY", X: 120, Y: 150, W: 520, H: 40, Confidence: 0.95}},
		{OCRWord: OCRWord{Text: "agreement", X: 120, Y: 215, W: 580, H: 40, Confidence: 0.95}},
		{OCRWord: OCRWord{Text: "revision", X: 120, Y: 265, W: 580, H: 40, Confidence: 0.95}},
		{OCRWord: OCRWord{Text: "BodyMarginWord", X: 70, Y: 418, W: 124, H: 22, Confidence: 0.95}},
	}

	bands := detectVerticalMarginBands(img, bg, sl, existing)
	if len(bands) != 2 {
		t.Fatalf("detectVerticalMarginBands returned %d bands, want 2: %+v", len(bands), bands)
	}

	var foundLeft, foundRight bool
	for _, b := range bands {
		if b.rect.Dx() < 10 || b.rect.Dx() > 96 {
			t.Errorf("band width %d out of [10..96]: %+v", b.rect.Dx(), b)
		}
		if b.rect.Dy() < 60 || float64(b.rect.Dy()) < 2.5*float64(b.rect.Dx()) {
			t.Errorf("band aspect ratio invalid: %+v", b)
		}
		switch b.side {
		case "left":
			foundLeft = true
			// Left label sits near x=26pt -> ~32..56px, well left of the border at x=92px.
			if b.rect.Max.X > 88 {
				t.Errorf("left margin band unexpectedly crossed border/body: %+v", b.rect)
			}
		case "right":
			foundRight = true
			// Must be the right label near x=748..772px, NOT the solid blue bar at x=700..724.
			if b.rect.Min.X < 730 {
				t.Errorf("right margin band erroneously matched solid decorative bar: %+v", b.rect)
			}
		}
	}
	if !foundLeft || !foundRight {
		t.Errorf("expected both left and right vertical bands, got %+v", bands)
	}

	// Verify 4-band per-page cap when many valid vertical bands are present.
	crowded := image.NewNRGBA(image.Rect(0, 0, 1000, 1200))
	drawFilledRect(crowded, 0, 0, 1000, 1200, color.NRGBA{255, 255, 255, 255})
	for i := 0; i < 6; i++ {
		x0 := 15 + (i%2)*45
		if i >= 3 {
			x0 = 900 + ((i-3)%2)*45
		}
		y0 := 60 + (i%3)*340
		// Draw dashed/glyph-like vertical ink (~25% density) of size 20x200.
		for y := y0; y < y0+200; y += 8 {
			drawFilledRect(crowded, x0+2, y, x0+18, y+3, color.NRGBA{20, 20, 20, 255})
			drawFilledRect(crowded, x0+2, y, x0+5, y+6, color.NRGBA{20, 20, 20, 255})
		}
	}
	capped := detectVerticalMarginBands(crowded, [3]uint8{255, 255, 255}, nil, nil)
	if len(capped) > 4 {
		t.Errorf("expected at most 4 bands per page, got %d", len(capped))
	}
	if len(capped) < 4 {
		t.Errorf("expected 4 bands from 6 synthetic strips, got %d", len(capped))
	}
}

func TestScanMarginRecognizeInpaintAndEmitRoundTrip(t *testing.T) {
	const (
		pageW = 400.0
		pageH = 600.0
		dpi   = 144.0 // 800 x 1200 px
	)
	const (
		leftText  = "FORM REV 2026-04 - DO NOT DETACH"
		rightText = "CONFIDENTIAL ARCHIVE COPY"
	)
	darkRed := Color{R: 150, G: 20, B: 20}
	img := renderRotatedMarginTestPage(t, pageW, pageH, dpi, leftText, rightText, darkRed)
	bg := estimatePaperBackground(img)
	sl := detectStructuralLines(img, bg)
	existing := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "QUARTERLY", X: 120, Y: 150, W: 520, H: 40, Confidence: 0.95}},
		{OCRWord: OCRWord{Text: "agreement", X: 120, Y: 215, W: 580, H: 40, Confidence: 0.95}},
		{OCRWord: OCRWord{Text: "revision", X: 120, Y: 265, W: 580, H: 40, Confidence: 0.95}},
	}

	// Orientation-aware deterministic OCR stub:
	// Inspects ink pixel color & vertical center of mass in the rotated crop:
	// - Dark red ink belongs to the left (+90 CCW) label; recognizes upright on the
	//   1st call (90° CW) and returns low-confidence gibberish on the 2nd (270° CW).
	// - Black ink belongs to the right (-90 CW) label; returns low-confidence on the
	//   1st call (90° CW) and recognizes upright on the 2nd (270° CW).
	callCount := map[string]int{}
	stub := &mockLayoutOCR{
		fn: func(m image.Image) OCRPageLayout {
			b := m.Bounds()
			mw, mh := b.Dx(), b.Dy()
			minX, minY := mw, mh
			maxX, maxY := -1, -1
			redInk := 0
			darkInk := 0
			for y := 0; y < mh; y++ {
				for x := 0; x < mw; x++ {
					r, g, bl, _ := m.At(b.Min.X+x, b.Min.Y+y).RGBA()
					r8, g8, b8 := uint8(r>>8), uint8(g>>8), uint8(bl>>8)
					if colorDistSq(r8, g8, b8, 255, 255, 255) < 40*40 {
						continue
					}
					if x < minX {
						minX = x
					}
					if x > maxX {
						maxX = x
					}
					if y < minY {
						minY = y
					}
					if y > maxY {
						maxY = y
					}
					if int(r8)-int(b8) > 60 {
						redInk++
					} else {
						darkInk++
					}
				}
			}
			if maxX < minX || maxY < minY {
				return OCRPageLayout{}
			}
			isLeft := redInk > darkInk
			key := "right"
			if isLeft {
				key = "left"
			}
			callCount[key]++
			attempt := callCount[key]

			// Split text across the actual ink span so word boxes match real glyphs.
			mkWords := func(phrase string, conf float64) OCRPageLayout {
				parts := strings.Fields(phrase)
				totalW := max(1, maxX-minX+1)
				h := max(4, maxY-minY+1)
				words := make([]OCRLayoutWord, 0, len(parts))
				step := float64(totalW) / float64(len(parts))
				for i, part := range parts {
					wx := minX + int(math.Round(float64(i)*step))
					ww := max(4, int(math.Round(step*0.85)))
					words = append(words, OCRLayoutWord{
						OCRWord: OCRWord{
							Text:       part,
							X:          wx,
							Y:          minY,
							W:          ww,
							H:          h,
							Confidence: conf,
						},
						Block: 1, Paragraph: 1, Line: 1, WordNum: i + 1,
					})
				}
				return OCRPageLayout{Words: words}
			}

			if isLeft {
				if attempt == 1 {
					return mkWords(leftText, 0.94)
				}
				return mkWords("xx", 0.30) // upside down: rejected
			}
			if attempt == 1 {
				return mkWords("yy", 0.32) // upside down: rejected
			}
			return mkWords(rightText, 0.92)
		},
	}

	items := recognizeVerticalMarginBands(img, dpi, bg, sl, stub, pageW, pageH, existing)
	if len(items) != 2 {
		t.Fatalf("recognizeVerticalMarginBands returned %d items, want 2: %+v", len(items), items)
	}

	var leftItem, rightItem *verticalMarginText
	for i := range items {
		it := &items[i]
		switch {
		case strings.Contains(it.Text, "FORM REV"):
			leftItem = it
		case strings.Contains(it.Text, "CONFIDENTIAL"):
			rightItem = it
		}
	}
	if leftItem == nil || rightItem == nil {
		t.Fatalf("missing expected left/right items: %+v", items)
	}
	if leftItem.AngleDeg != 90 {
		t.Errorf("leftItem.AngleDeg = %d, want 90", leftItem.AngleDeg)
	}
	if rightItem.AngleDeg != -90 {
		t.Errorf("rightItem.AngleDeg = %d, want -90", rightItem.AngleDeg)
	}
	if leftItem.Color.R < 100 || leftItem.Color.G > 60 || leftItem.Color.B > 60 {
		t.Errorf("leftItem ink color = %+v, want dark red ~(150,20,20)", leftItem.Color)
	}
	if leftItem.FontSizePt < 7 || leftItem.FontSizePt > 16 {
		t.Errorf("leftItem FontSizePt = %.1f, want ~11pt", leftItem.FontSizePt)
	}
	if rightItem.FontSizePt < 7 || rightItem.FontSizePt > 16 {
		t.Errorf("rightItem FontSizePt = %.1f, want ~11pt", rightItem.FontSizePt)
	}

	// Verify graphic noise / low-confidence / <3 alnum bands are rejected.
	rejectStub := &mockLayoutOCR{
		fn: func(m image.Image) OCRPageLayout {
			return OCRPageLayout{
				Words: []OCRLayoutWord{
					{OCRWord: OCRWord{Text: "AB", X: 20, Y: 20, W: 20, H: 12, Confidence: 0.95}},
				},
			}
		},
	}
	if rejected := recognizeVerticalMarginBands(img, dpi, bg, sl, rejectStub, pageW, pageH, existing); len(rejected) != 0 {
		t.Errorf("expected <3 alnum OCR output to be rejected, got %+v", rejected)
	}
	lowConfStub := &mockLayoutOCR{
		fn: func(m image.Image) OCRPageLayout {
			return OCRPageLayout{
				Words: []OCRLayoutWord{
					{OCRWord: OCRWord{Text: "NOISEWORD", X: 20, Y: 20, W: 80, H: 14, Confidence: 0.48}},
				},
			}
		},
	}
	if rejected := recognizeVerticalMarginBands(img, dpi, bg, sl, lowConfStub, pageW, pageH, existing); len(rejected) != 0 {
		t.Errorf("expected low-confidence (<0.55) OCR output to be rejected, got %+v", rejected)
	}

	// Count dark ink pixels inside leftItem.PixelRect BEFORE inpainting.
	countNonWhite := func(src *image.NRGBA, rc image.Rectangle) int {
		n := 0
		for y := rc.Min.Y; y < rc.Max.Y; y++ {
			for x := rc.Min.X; x < rc.Max.X; x++ {
				c := src.NRGBAAt(x, y)
				if colorDistSq(c.R, c.G, c.B, 255, 255, 255) >= 35*35 {
					n++
				}
			}
		}
		return n
	}

	beforeLeftInk := countNonWhite(img, leftItem.PixelRect)
	beforeRightInk := countNonWhite(img, rightItem.PixelRect)
	if beforeLeftInk < 50 || beforeRightInk < 50 {
		t.Fatalf("expected real ink before inpainting: left=%d right=%d", beforeLeftInk, beforeRightInk)
	}

	// Record vertical border pixel color before inpainting to verify protection.
	ruleX := sl.vLines[0].x0
	ruleY := (sl.vLines[0].y0 + sl.vLines[0].y1) / 2
	ruleBefore := img.NRGBAAt(ruleX, ruleY)

	backdrop := cloneNRGBA(img)
	inpaintVerticalMarginText(backdrop, items, sl)

	afterLeftInk := countNonWhite(backdrop, leftItem.PixelRect)
	afterRightInk := countNonWhite(backdrop, rightItem.PixelRect)
	if afterLeftInk > 0 {
		t.Errorf("left vertical margin text left %d un-inpainted pixels (had %d)", afterLeftInk, beforeLeftInk)
	}
	if afterRightInk > 0 {
		t.Errorf("right vertical margin text left %d un-inpainted pixels (had %d)", afterRightInk, beforeRightInk)
	}
	if ruleAfter := backdrop.NRGBAAt(ruleX, ruleY); ruleAfter != ruleBefore {
		t.Errorf("protected vertical rule altered by inpainting: got %+v, want %+v", ruleAfter, ruleBefore)
	}

	// Emit inpainted backdrop + rotated vertical margin vector text onto a PDF page.
	outDoc := New()
	outDoc.docLang = "en"
	pOut := outDoc.AddPageSize(PageSize{W: pageW, H: pageH})
	imObj, err := outDoc.AddImage(backdrop)
	if err != nil {
		t.Fatal(err)
	}
	pOut.op("/Artifact BMC")
	pOut.DrawImage(imObj, 0, 0, pageW, pageH)
	pOut.op("EMC")

	fm := newScanFontManager(outDoc, true, SystemFonts())
	for _, it := range items {
		emitVerticalMarginText(outDoc, pOut, fm, it, false, true)
	}

	contentStr := pOut.buf.String()
	if !strings.Contains(contentStr, "0 1 -1 0 ") {
		t.Errorf("expected +90 CCW Tm operator '0 1 -1 0 ' in content stream")
	}
	if !strings.Contains(contentStr, "0 -1 1 0 ") {
		t.Errorf("expected -90 CW Tm operator '0 -1 1 0 ' in content stream")
	}
	if !strings.Contains(contentStr, "/P << /MCID ") || !strings.Contains(contentStr, "BDC") {
		t.Errorf("expected Tagged PDF /P MCID wrapper in content stream")
	}

	outBytes := docBytes(t, outDoc)
	rOut := NewReaderOrFail(t, outBytes)
	if !rOut.Tagged() || !rOut.MarkedTagged() {
		t.Error("expected output PDF to be marked Tagged")
	}

	extracted, err := rOut.PageText(0)
	if err != nil {
		t.Fatalf("PageText(0): %v", err)
	}
	if !strings.Contains(extracted, leftText) {
		t.Errorf("PageText(0) = %q, missing left margin text %q", extracted, leftText)
	}
	if !strings.Contains(extracted, rightText) {
		t.Errorf("PageText(0) = %q, missing right margin text %q", extracted, rightText)
	}

	// Render the output PDF back to pixels and confirm the vector rotated margin
	// text landed visually inside the left and right margin boxes!
	reRendered, err := rOut.RenderPage(0, RenderOpts{
		DPI:            dpi,
		IncludeText:    true,
		IncludeVector:  true,
		SubstituteFont: SystemFonts(),
	})
	if err != nil {
		t.Fatalf("re-RenderPage: %v", err)
	}
	reImg := toNRGBA(reRendered)
	padRect := func(rc image.Rectangle, pad int) image.Rectangle {
		return image.Rect(
			max(0, rc.Min.X-pad), max(0, rc.Min.Y-pad),
			min(reImg.Bounds().Dx(), rc.Max.X+pad), min(reImg.Bounds().Dy(), rc.Max.Y+pad),
		)
	}
	reLeftInk := countNonWhite(reImg, padRect(leftItem.PixelRect, 12))
	reRightInk := countNonWhite(reImg, padRect(rightItem.PixelRect, 12))
	if reLeftInk < 50 {
		t.Errorf("re-rendered PDF missing visible left margin text ink (got %d px in %v)", reLeftInk, leftItem.PixelRect)
	}
	if reRightInk < 50 {
		t.Errorf("re-rendered PDF missing visible right margin text ink (got %d px in %v)", reRightInk, rightItem.PixelRect)
	}

	// Also confirm invisible (searchable overlay) mode emits '3 Tr' and extracts cleanly.
	invDoc := New()
	pInv := invDoc.AddPageSize(PageSize{W: pageW, H: pageH})
	fmInv := newScanFontManager(invDoc, false, nil)
	emitVerticalMarginText(invDoc, pInv, fmInv, *leftItem, true, false)
	if !strings.Contains(pInv.buf.String(), "3 Tr ") {
		t.Errorf("invisible mode missing '3 Tr ' render mode")
	}
	rInv := NewReaderOrFail(t, docBytes(t, invDoc))
	if invTxt, _ := rInv.PageText(0); !strings.Contains(invTxt, leftText) {
		t.Errorf("invisible PageText(0) = %q, want %q", invTxt, leftText)
	}
}

// localTesseractCLI is a tiny stdlib-only OCREngine wrapper used solely by
// TestScanMarginRealTesseractEndToEnd to avoid an import cycle with ocr/tesseract.
type localTesseractCLI struct {
	bin string
}

func (l *localTesseractCLI) Recognize(img image.Image) ([]OCRWord, error) {
	lay, err := l.RecognizeLayout(img)
	if err != nil {
		return nil, err
	}
	out := make([]OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

func (l *localTesseractCLI) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	dir, err := os.MkdirTemp("", "gopdf-margin-test-")
	if err != nil {
		return OCRPageLayout{}, err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "crop.png")
	f, err := os.Create(in)
	if err != nil {
		return OCRPageLayout{}, err
	}
	if err := png.Encode(f, img); err != nil {
		f.Close()
		return OCRPageLayout{}, err
	}
	f.Close()

	cmd := exec.Command(l.bin, in, "-", "-l", "eng", "--psm", "6", "tsv")
	out, err := cmd.Output()
	if err != nil {
		return OCRPageLayout{}, err
	}
	cr := csv.NewReader(bytes.NewReader(out))
	cr.Comma = '\t'
	cr.LazyQuotes = true
	cr.FieldsPerRecord = -1
	var words []OCRLayoutWord
	first := true
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		if first {
			first = false
			if len(rec) > 0 && rec[0] == "level" {
				continue
			}
		}
		if len(rec) < 12 {
			continue
		}
		txt := strings.TrimSpace(rec[11])
		if txt == "" {
			continue
		}
		x, e1 := strconv.Atoi(rec[6])
		y, e2 := strconv.Atoi(rec[7])
		w, e3 := strconv.Atoi(rec[8])
		h, e4 := strconv.Atoi(rec[9])
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
			continue
		}
		conf, _ := strconv.ParseFloat(rec[10], 64)
		if conf < 0 {
			conf = 0
		}
		blk, _ := strconv.Atoi(rec[2])
		par, _ := strconv.Atoi(rec[3])
		ln, _ := strconv.Atoi(rec[4])
		wn, _ := strconv.Atoi(rec[5])
		words = append(words, OCRLayoutWord{
			OCRWord:   OCRWord{Text: txt, X: x, Y: y, W: w, H: h, Confidence: conf / 100},
			Block:     blk,
			Paragraph: par,
			Line:      ln,
			WordNum:   wn,
		})
	}
	return OCRPageLayout{Words: words}, nil
}

func TestScanMarginRealTesseractEndToEnd(t *testing.T) {
	bin, err := exec.LookPath("tesseract")
	if err != nil {
		t.Skip("tesseract binary not on PATH")
	}

	const (
		pageW = 400.0
		pageH = 600.0
		dpi   = 200.0
	)
	img := renderRotatedMarginTestPage(t, pageW, pageH, dpi,
		"FORM REV 2026 DO NOT DETACH",
		"ARCHIVE COPY ONLY",
		Black)
	bg := estimatePaperBackground(img)
	sl := detectStructuralLines(img, bg)

	// Mark horizontal body text area as already recognized.
	sx := float64(img.Bounds().Dx()) / pageW
	sy := float64(img.Bounds().Dy()) / pageH
	existing := []OCRLayoutWord{
		{OCRWord: OCRWord{
			Text: "BODY", X: int(60 * sx), Y: int(70 * sy),
			W: int(300 * sx), H: int(100 * sy), Confidence: 0.95,
		}},
	}

	items := recognizeVerticalMarginBands(img, dpi, bg, sl, &localTesseractCLI{bin: bin}, pageW, pageH, existing)
	if len(items) < 2 {
		t.Fatalf("expected 2 real-Tesseract vertical margin items, got %d: %+v", len(items), items)
	}

	var sawLeft, sawRight bool
	for _, it := range items {
		up := strings.ToUpper(it.Text)
		if strings.Contains(up, "DETACH") && it.AngleDeg == 90 {
			sawLeft = true
		}
		if strings.Contains(up, "ARCHIVE") && it.AngleDeg == -90 {
			sawRight = true
		}
	}
	if !sawLeft || !sawRight {
		t.Errorf("real Tesseract margin recognition missed expected orientation/text: %+v", items)
	}
}
