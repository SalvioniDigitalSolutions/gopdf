package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"strings"
	"testing"
)

func TestScanAllFormatsTiledStripedInlineDark(t *testing.T) {
	// Master 400x400 scan image with clear fake text stripes.
	full := image.NewNRGBA(image.Rect(0, 0, 400, 400))
	drawFilledRect(full, 0, 0, 400, 400, color.NRGBA{255, 255, 255, 255})
	drawFakeGlyphStripes(full, 40, 120, 200, 22, color.NRGBA{15, 15, 15, 255})
	drawFakeGlyphStripes(full, 40, 160, 200, 22, color.NRGBA{15, 15, 15, 255})

	cropSub := func(src *image.NRGBA, x0, y0, w, h int) *image.NRGBA {
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			so := (y0+y)*src.Stride + x0*4
			do := y * dst.Stride
			copy(dst.Pix[do:do+w*4], src.Pix[so:so+w*4])
		}
		return dst
	}

	doc := New()

	// Page 0: 4x4 = 16 independent tiles + 28-char digital Bates header.
	// Must classify as PageHybrid (NOT PageDigital!) thanks to totalCoverage.
	p0 := doc.AddPageSize(PageSize{W: 200, H: 200})
	for ty := 0; ty < 4; ty++ {
		for tx := 0; tx < 4; tx++ {
			tile := cropSub(full, tx*100, ty*100, 100, 100)
			im, err := doc.AddImage(tile)
			if err != nil {
				t.Fatal(err)
			}
			p0.DrawImage(im, float64(tx*50), float64(ty*50), 50, 50)
		}
	}
	p0.SetFont(Helvetica, 8)
	p0.SetFillColor(Black)
	p0.Text(10, 14, "BATES-0001 CONFIDENTIAL COPY")

	// Page 1: 10 horizontal stripes (each 40px tall).
	p1 := doc.AddPageSize(PageSize{W: 200, H: 200})
	for s := 0; s < 10; s++ {
		strip := cropSub(full, 0, s*40, 400, 40)
		im, err := doc.AddImage(strip)
		if err != nil {
			t.Fatal(err)
		}
		p1.DrawImage(im, 0, float64(s*20), 200, 20)
	}

	// Page 2: Inline image (BI ... ID ... EI) covering the page.
	p2 := doc.AddPageSize(PageSize{W: 200, H: 200})
	// 20x20 grayscale raw inline image with dark horizontal glyph band in middle.
	var rawInline bytes.Buffer
	for y := 0; y < 20; y++ {
		for x := 0; x < 20; x++ {
			if y >= 7 && y <= 11 && x >= 3 && x <= 16 && x%2 == 0 {
				rawInline.WriteByte(20)
			} else {
				rawInline.WriteByte(255)
			}
		}
	}
	p2.op("q 200 0 0 200 0 0 cm BI /W 20 /H 20 /CS /G /BPC 8 ID ")
	p2.buf.Write(rawInline.Bytes())
	p2.op(" EI Q")

	// Page 3: Dark-background / inverted scan (white text on dark charcoal background).
	dark := image.NewNRGBA(image.Rect(0, 0, 400, 400))
	drawFilledRect(dark, 0, 0, 400, 400, color.NRGBA{18, 22, 30, 255})
	drawFakeGlyphStripes(dark, 40, 120, 200, 24, color.NRGBA{250, 250, 250, 255})
	p3 := doc.AddPageSize(PageSize{W: 200, H: 200})
	darkIm, err := doc.AddImage(dark)
	if err != nil {
		t.Fatal(err)
	}
	p3.DrawImage(darkIm, 0, 0, 200, 200)

	srcBytes := docBytes(t, doc)

	// Verify OCR receives an INVERTED (light-background!) image for Page 3!
	sawInvertedDarkPage := false
	stub := &mockLayoutOCR{
		fn: func(img image.Image) OCRPageLayout {
			b := img.Bounds()
			// Check corner brightness: even for the dark page, OCR must see light paper (> 200)!
			r0, g0, b0, _ := img.At(b.Min.X+2, b.Min.Y+2).RGBA()
			if r0>>8 > 200 && g0>>8 > 200 && b0>>8 > 200 {
				// On dark page (where inverted corner is ~(237, 233, 225)), detect it.
				if r0>>8 < 248 && b0>>8 < 238 {
					sawInvertedDarkPage = true
				}
			}
			sx, sy := float64(b.Dx())/400.0, float64(b.Dy())/400.0
			return OCRPageLayout{
				Words: []OCRLayoutWord{
					{
						OCRWord: OCRWord{
							Text: "FormatOK", X: int(math.Round(40 * sx)), Y: int(math.Round(120 * sy)),
							W: int(math.Round(200 * sx)), H: int(math.Round(24 * sy)), Confidence: 0.95,
						},
						Block: 1, Paragraph: 1, Line: 1,
					},
				},
			}
		},
	}

	outBytes, rep, err := ConvertScannedBytes(srcBytes, ScanConvertOptions{
		OCR:     stub,
		DPI:     150,
		Workers: 2,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}
	if !rep.Verified {
		t.Fatal("expected report.Verified == true")
	}
	if rep.Pages[0].Kind != PageHybrid {
		t.Errorf("tiled page with Bates stamp kind = %s, want hybrid", rep.Pages[0].Kind)
	}
	if rep.Pages[1].Kind != PageScanned {
		t.Errorf("striped page kind = %s, want scanned", rep.Pages[1].Kind)
	}
	if rep.Pages[2].Kind != PageScanned {
		t.Errorf("inline-image page kind = %s, want scanned", rep.Pages[2].Kind)
	}
	if rep.Pages[3].Kind != PageScanned {
		t.Errorf("dark-background page kind = %s, want scanned", rep.Pages[3].Kind)
	}
	if !sawInvertedDarkPage {
		t.Error("expected dark-background scan to be auto-inverted before passing to OCR")
	}

	rOut := NewReaderOrFail(t, outBytes)
	for i := 0; i < 4; i++ {
		txt, err := rOut.PageText(i)
		if err != nil {
			t.Fatalf("PageText(%d): %v", i, err)
		}
		if !strings.Contains(txt, "FormatOK") {
			t.Errorf("page %d missing converted text 'FormatOK': %q", i, txt)
		}
	}
}

func TestScanMRCExplicitMaskAndColorKeyMask(t *testing.T) {
	// Build a true MRC page:
	// 1) Coarse 2x2 warm cream background layer
	// 2) Coarse 2x2 deep blue foreground ink layer with an explicit 1-bit /Mask
	//    XObject (32x32) cutting out crisp foreground text pixels in the middle!
	// Plus a second image with a colour-key /Mask [250 255 250 255 250 255] hiding white!
	baseDoc := New()
	baseDoc.AddPageSize(PageSize{W: 200, H: 200})
	r0 := NewReaderOrFail(t, docBytes(t, baseDoc))
	u := Update(r0)

	// Background 2x2 warm cream.
	bgRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(2),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceRGB"),
		},
		data: []byte{
			250, 245, 230, 250, 245, 230,
			250, 245, 230, 250, 245, 230,
		},
	})}

	// 1-bit explicit mask 32x32 (4 bytes/row): 0-bit paints foreground ink, 1-bit is transparent!
	maskBits := make([]byte, 32*4)
	for i := range maskBits {
		maskBits[i] = 0xFF // transparent everywhere by default
	}
	for y := 10; y <= 20; y++ {
		maskBits[y*4+1] = 0x00 // crisp painted horizontal band in center
		maskBits[y*4+2] = 0x00
	}
	maskRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(32), "Height": int64(32),
			"BitsPerComponent": int64(1), "ImageMask": true,
		},
		data: maskBits,
	})}

	// Coarse 2x2 deep blue foreground image referencing the 32x32 explicit /Mask.
	fgRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(2),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceRGB"),
			"Mask": maskRef,
		},
		data: []byte{
			10, 30, 140, 10, 30, 140,
			10, 30, 140, 10, 30, 140,
		},
	})}

	// Colour-key masked 2x2 image: pure white pixels [250..255] are transparent, red pixel stays opaque.
	ckRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(2),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceRGB"),
			"Mask": Array{int64(250), int64(255), int64(250), int64(255), int64(250), int64(255)},
		},
		data: []byte{
			255, 255, 255, 220, 20, 20,
			255, 255, 255, 255, 255, 255,
		},
	})}

	contentRef := Ref{Num: u.add(&rawStream{
		dict: Dict{},
		data: []byte("q 200 0 0 200 0 0 cm /BG Do /FG Do Q\nq 20 0 0 20 170 170 cm /CK Do Q\n"),
	})}
	pageNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pageNum, 0))
	pd["Contents"] = contentRef
	pd["Resources"] = Dict{"XObject": Dict{"BG": bgRef, "FG": fgRef, "CK": ckRef}}
	u.set(pageNum, pd)

	var mrcBuf bytes.Buffer
	if _, err := u.WriteTo(&mrcBuf); err != nil {
		t.Fatal(err)
	}
	rMRC := NewReaderOrFail(t, mrcBuf.Bytes())

	// 1. Verify ImageRef.Decode() upsamples explicit /Mask and applies colour-key /Mask.
	imgs, err := rMRC.PageImages(0)
	if err != nil || len(imgs) != 3 {
		t.Fatalf("PageImages: got %d, err=%v", len(imgs), err)
	}
	fgDec, err := imgs[1].Decode()
	if err != nil {
		t.Fatalf("Decode MRC explicit /Mask: %v", err)
	}
	if fgDec.Bounds().Dx() != 32 || fgDec.Bounds().Dy() != 32 {
		t.Fatalf("MRC foreground did not upsample to 32x32 mask grid: got %v", fgDec.Bounds())
	}
	_, _, _, aCorner := fgDec.At(0, 0).RGBA()
	_, _, bCenter, aCenter := fgDec.At(16, 15).RGBA()
	if aCorner != 0 || aCenter < 0xF000 || bCenter>>8 < 120 {
		t.Errorf("MRC explicit mask pixels wrong: cornerA=%d centerB=%d centerA=%d", aCorner, bCenter>>8, aCenter)
	}
	ckDec, err := imgs[2].Decode()
	if err != nil {
		t.Fatalf("Decode colour-key /Mask: %v", err)
	}
	_, _, _, aWhite := ckDec.At(0, 0).RGBA()
	rRed, _, _, aRed := ckDec.At(1, 0).RGBA()
	if aWhite != 0 || aRed < 0xF000 || rRed>>8 < 200 {
		t.Errorf("colour-key mask wrong: whiteA=%d redR=%d redA=%d", aWhite, rRed>>8, aRed)
	}

	// 2. Verify full ConvertScannedBytes on this MRC PDF!
	stub := &mockLayoutOCR{
		fn: func(img image.Image) OCRPageLayout {
			b := img.Bounds()
			return OCRPageLayout{
				Words: []OCRLayoutWord{{
					OCRWord: OCRWord{
						Text: "MRCText",
						X:    b.Dx() / 4, Y: b.Dy() * 10 / 32,
						W: b.Dx() / 2, H: b.Dy() * 11 / 32,
						Confidence: 0.96,
					},
					Block: 1, Paragraph: 1, Line: 1,
				}},
			}
		},
	}
	outBytes, rep, err := ConvertScannedBytes(mrcBuf.Bytes(), ScanConvertOptions{
		OCR: stub,
		DPI: 144,
	})
	if err != nil || !rep.Verified {
		t.Fatalf("ConvertScannedBytes(MRC): err=%v rep=%+v", err, rep)
	}
	rOut := NewReaderOrFail(t, outBytes)
	if txt, _ := rOut.PageText(0); !strings.Contains(txt, "MRCText") {
		t.Errorf("MRC converted text = %q", txt)
	}
}

func TestScanMeshShadingAndUncoloredTilingPattern(t *testing.T) {
	// Verify Type 4 Gouraud mesh shading + PaintType 2 uncolored tiling pattern
	// render cleanly in RenderPage and survive conversion on a scanned page.
	baseDoc := New()
	baseDoc.AddPageSize(PageSize{W: 200, H: 200})
	r0 := NewReaderOrFail(t, docBytes(t, baseDoc))
	u := Update(r0)

	// Uncolored tiling pattern (PaintType 2): draws a 6x6 filled square inside 10x10 cell.
	patRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("Pattern"), "PatternType": int64(1),
			"PaintType": int64(2), "TilingType": int64(1),
			"BBox":  Array{0.0, 0.0, 10.0, 10.0},
			"XStep": 10.0, "YStep": 10.0,
		},
		data: []byte("0 0 8 8 re f\n"),
	})}

	// Type 4 Gouraud mesh triangle (BitsPerFlag=8, BitsPerCoordinate=8, BitsPerComponent=8)
	// spanning bottom half (0,0)-(200,0)-(100,80) with pure green vertices.
	meshData := []byte{
		0, 0, 0, 0, 255, 0, // v0: (0,0) green
		0, 255, 0, 0, 255, 0, // v1: (200,0) green
		0, 128, 255, 0, 255, 0, // v2: (100,80) green
	}
	meshRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"ShadingType":       int64(4),
			"ColorSpace":        Name("DeviceRGB"),
			"BitsPerCoordinate": int64(8),
			"BitsPerComponent":  int64(8),
			"BitsPerFlag":       int64(8),
			"Decode":            Array{0.0, 200.0, 0.0, 80.0, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0},
		},
		data: meshData,
	})}

	contentRef := Ref{Num: u.add(&rawStream{
		dict: Dict{},
		data: []byte(
			"q /Mesh1 sh Q\n" +
				"q /CSPat cs 0.0 0.2 0.9 /Pat1 scn 0 120 200 80 re f Q\n",
		),
	})}
	pageNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pageNum, 0))
	pd["Contents"] = contentRef
	pd["Resources"] = Dict{
		"ColorSpace": Dict{"CSPat": Array{Name("Pattern"), Name("DeviceRGB")}},
		"Shading":    Dict{"Mesh1": meshRef},
		"Pattern":    Dict{"Pat1": patRef},
	}
	u.set(pageNum, pd)

	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	rendered, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	// Top area (y=30 in top-left coords -> y=170 in PDF): PaintType 2 pattern colored blue!
	pr, pg, pb, _ := rendered.At(22, 22).RGBA()
	if pb>>8 < 180 || pr>>8 > 40 {
		t.Errorf("uncolored tiling pattern (PaintType 2) pixel = (%d,%d,%d), want blue", pr>>8, pg>>8, pb>>8)
	}
	// Bottom triangle (y=180 in top-left -> y=20 in PDF): Type 4 mesh green!
	mr, mg, mb, _ := rendered.At(100, 180).RGBA()
	if mg>>8 < 200 || mr>>8 > 30 || mb>>8 > 30 {
		t.Errorf("mesh shading pixel = (%d,%d,%d), want green", mr>>8, mg>>8, mb>>8)
	}
}

func TestScanVectorOutlinedTextVsPureDiagram(t *testing.T) {
	// Page 0: Pure vector diagram (0 text ops, 0 images) -> OCR finds 0 words -> preserved losslessly!
	// Page 1: Outlined/flattened-font page (vector bars with 0 text ops) -> OCR finds words -> converted!
	doc := New()
	p0 := doc.AddPageSize(PageSize{W: 200, H: 200})
	p0.SetStrokeColor(RGB(20, 80, 160))
	p0.Circle(100, 100, 50, Stroke)

	p1 := doc.AddPageSize(PageSize{W: 200, H: 200})
	p1.SetFillColor(Black)
	for x := 30.0; x < 150.0; x += 5 {
		p1.Rect(x, 60, 2.5, 16, Fill)
	}
	srcBytes := docBytes(t, doc)

	call := 0
	stub := &mockLayoutOCR{
		fn: func(img image.Image) OCRPageLayout {
			b := img.Bounds()
			// Distinguish page 0 (blue circle around center) from page 1 (dark ink bars at y≈30%).
			r, g, bl, _ := img.At(b.Dx()/2, b.Dy()/4).RGBA()
			_ = call
			call++
			if bl>>8 > r>>8+30 && g>>8 > r>>8 {
				return OCRPageLayout{} // pure vector diagram -> no text!
			}
			// Check if dark ink exists near (35%, 34%) -> page 1 outlined text.
			hasDark := false
			for x := b.Dx() * 15 / 100; x < b.Dx()*75/100; x += 2 {
				rr, gg, bb, _ := img.At(x, b.Dy()*34/100).RGBA()
				if rr>>8 < 60 && gg>>8 < 60 && bb>>8 < 60 {
					hasDark = true
					break
				}
			}
			if !hasDark {
				return OCRPageLayout{}
			}
			return OCRPageLayout{
				Words: []OCRLayoutWord{
					{OCRWord: OCRWord{Text: "Outlined", X: b.Dx() * 14 / 100, Y: b.Dy() * 29 / 100, W: b.Dx() * 28 / 100, H: b.Dy() * 10 / 100, Confidence: 0.95}, Block: 1, Paragraph: 1, Line: 1},
					{OCRWord: OCRWord{Text: "Vector", X: b.Dx() * 44 / 100, Y: b.Dy() * 29 / 100, W: b.Dx() * 28 / 100, H: b.Dy() * 10 / 100, Confidence: 0.95}, Block: 1, Paragraph: 1, Line: 1},
				},
			}
		},
	}

	outBytes, rep, err := ConvertScannedBytes(srcBytes, ScanConvertOptions{
		OCR:     stub,
		DPI:     144,
		Workers: 1,
	})
	if err != nil || !rep.Verified {
		t.Fatalf("ConvertScannedBytes(vector): err=%v rep=%+v", err, rep)
	}
	if !rep.Pages[0].PreservedDigital {
		t.Errorf("pure non-text vector diagram should be preserved losslessly, got %+v", rep.Pages[0])
	}
	if rep.Pages[1].PreservedDigital || rep.Pages[1].WordsConverted != 2 {
		t.Errorf("vector-outlined text page should be converted to editable text, got %+v", rep.Pages[1])
	}
	rOut := NewReaderOrFail(t, outBytes)
	if txt, _ := rOut.PageText(1); !strings.Contains(txt, "Outlined Vector") {
		t.Errorf("converted outlined-vector text = %q", txt)
	}
}

func TestScanInvertedJPEGAndProgrammaticRedaction(t *testing.T) {
	// Build an inverted grayscale JPEG scan (/Decode [1 0]) where stored white
	// pixels mean dark ink and stored black pixels mean white paper.
	invImg := image.NewGray(image.Rect(0, 0, 300, 300))
	// Stored black (0) -> after /Decode [1 0] becomes white paper (255)!
	// Stored white stripes (245) -> after /Decode [1 0] becomes dark ink (10)!
	for y := 80; y < 104; y++ {
		for x := 30; x < 210; x++ {
			if (x-30)%6 < 3 {
				invImg.SetGray(x, y, color.Gray{Y: 245})
			}
		}
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, invImg, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}

	baseDoc := New()
	baseDoc.AddPageSize(PageSize{W: 150, H: 150})
	r0 := NewReaderOrFail(t, docBytes(t, baseDoc))
	u := Update(r0)
	imgRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(300), "Height": int64(300),
			"BitsPerComponent": int64(8),
			"ColorSpace":       Name("DeviceGray"),
			"Filter":           Name("DCTDecode"),
			"Decode":           Array{1.0, 0.0},
		},
		data: jpgBuf.Bytes(),
	})}
	cRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte("q 150 0 0 150 0 0 cm /Im0 Do Q\n")})}
	pNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pNum, 0))
	pd["Contents"] = cRef
	pd["Resources"] = Dict{"XObject": Dict{"Im0": imgRef}}
	u.set(pNum, pd)
	var srcBuf bytes.Buffer
	if _, err := u.WriteTo(&srcBuf); err != nil {
		t.Fatal(err)
	}

	stub := &mockLayoutOCR{
		fn: func(img image.Image) OCRPageLayout {
			b := img.Bounds()
			// After /Decode [1 0], the paper corner must be bright white (> 230)!
			r, _, _, _ := img.At(b.Min.X+4, b.Min.Y+4).RGBA()
			if r>>8 < 220 {
				t.Errorf("inverted JPEG /Decode [1 0] did not invert paper to white: corner=%d", r>>8)
			}
			sx, sy := float64(b.Dx())/300.0, float64(b.Dy())/300.0
			return OCRPageLayout{
				Words: []OCRLayoutWord{
					{OCRWord: OCRWord{Text: "Secret", X: int(30 * sx), Y: int(80 * sy), W: int(80 * sx), H: int(24 * sy), Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1},
					{OCRWord: OCRWord{Text: "Account", X: int(120 * sx), Y: int(80 * sy), W: int(90 * sx), H: int(24 * sy), Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1},
				},
			}
		},
	}

	outBytes, rep, err := ConvertScannedBytes(srcBuf.Bytes(), ScanConvertOptions{OCR: stub})
	if err != nil || !rep.Verified {
		t.Fatalf("ConvertScannedBytes(inverted JPEG): err=%v rep=%+v", err, rep)
	}

	// Prove full programmatic usability: open converted PDF and run pure-text
	// Redact (NO OCR needed anymore!) + PageTextFragments!
	rConv := NewReaderOrFail(t, outBytes)
	frags, err := rConv.PageTextFragments(0)
	if err != nil || len(frags) == 0 {
		t.Fatalf("PageTextFragments: len=%d err=%v", len(frags), err)
	}
	rd := Redact(rConv)
	rd.Text("Secret")
	var redBuf bytes.Buffer
	if _, err := rd.WriteTo(&redBuf); err != nil {
		t.Fatalf("programmatic Redact on converted scan failed: %v", err)
	}
	rRed := NewReaderOrFail(t, redBuf.Bytes())
	afterRed, _ := rRed.PageText(0)
	if strings.Contains(afterRed, "Secret") || !strings.Contains(afterRed, "Account") {
		t.Errorf("after programmatic Redact: %q", afterRed)
	}
}
