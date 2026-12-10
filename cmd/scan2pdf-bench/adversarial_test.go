package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

// parseJPEGExifOrientation inspects raw JPEG bytes and extracts the TIFF IFD
// Tag 274 (Orientation) value from an APP1 Exif header if present.
func parseJPEGExifOrientation(raw []byte) (uint16, bool) {
	pos := 2
	for pos+4 <= len(raw) && raw[pos] == 0xFF {
		marker := raw[pos+1]
		pos += 2
		if marker == 0xD9 || marker == 0xDA {
			break
		}
		if marker >= 0xD0 && marker <= 0xD8 {
			continue
		}
		if pos+2 > len(raw) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(raw) {
			break
		}
		seg := raw[pos+2 : pos+segLen]
		pos += segLen
		if marker == 0xE1 && len(seg) >= 14 && bytes.Equal(seg[:6], []byte("Exif\x00\x00")) {
			tiff := seg[6:]
			if len(tiff) < 10 {
				continue
			}
			var bo binary.ByteOrder
			if tiff[0] == 'M' && tiff[1] == 'M' {
				bo = binary.BigEndian
			} else if tiff[0] == 'I' && tiff[1] == 'I' {
				bo = binary.LittleEndian
			} else {
				continue
			}
			ifdOff := int(bo.Uint32(tiff[4:8]))
			if ifdOff+2 > len(tiff) {
				continue
			}
			n := int(bo.Uint16(tiff[ifdOff : ifdOff+2]))
			for i := 0; i < n; i++ {
				eo := ifdOff + 2 + i*12
				if eo+12 > len(tiff) {
					break
				}
				tag := bo.Uint16(tiff[eo : eo+2])
				if tag == 274 {
					return bo.Uint16(tiff[eo+8 : eo+10]), true
				}
			}
		}
	}
	return 0, false
}

func TestBuildAdversarialBenchCases(t *testing.T) {
	cases, err := buildAdversarialBenchCases(72)
	if err != nil {
		t.Fatalf("buildAdversarialBenchCases: %v", err)
	}
	if len(cases) != 6 {
		t.Fatalf("got %d adversarial cases, want 6", len(cases))
	}

	wantCategories := []string{
		"auto-rotate",
		"watermark",
		"barcode-pii",
		"perspective-dewarp",
		"multilingual-rtl",
		"duplex-exif",
	}

	for i, c := range cases {
		if c.Category != wantCategories[i] {
			t.Errorf("case[%d].Category = %q, want %q", i, c.Category, wantCategories[i])
		}
		if strings.TrimSpace(c.Spec.Name) == "" {
			t.Errorf("case[%d] has empty Name", i)
		}
		if strings.TrimSpace(c.Spec.GroundTruth) == "" {
			t.Errorf("case[%d] (%s) has empty GroundTruth", i, c.Spec.Name)
		}
		r, err := gopdf.NewReader(c.Spec.PDFBytes)
		if err != nil {
			t.Fatalf("case[%d] (%s) NewReader failed: %v", i, c.Spec.Name, err)
		}
		if c.Category == "duplex-exif" {
			if r.NumPages() != 3 {
				t.Errorf("duplex-exif case pages = %d, want 3", r.NumPages())
			}
		} else if r.NumPages() != 1 {
			t.Errorf("case %q pages = %d, want 1", c.Spec.Name, r.NumPages())
		}
	}

	// Case 1: Rotated 90° scan has landscape page dimensions (W > H).
	r0, err := gopdf.NewReader(cases[0].Spec.PDFBytes)
	if err != nil {
		t.Fatal(err)
	}
	ps0, err := r0.PageSize(0)
	if err != nil || ps0.W <= ps0.H {
		t.Errorf("rotated 90 case expected landscape page (W>H), got %+v (err=%v)", ps0, err)
	}

	// Case 2: Watermarked stamp has both red chroma pixels and dark text ink.
	r1, _ := gopdf.NewReader(cases[1].Spec.PDFBytes)
	imgs1, err := r1.PageImages(0)
	if err != nil || len(imgs1) != 1 {
		t.Fatalf("watermark case PageImages: len=%d err=%v", len(imgs1), err)
	}
	wmImg, err := imgs1[0].Decode()
	if err != nil {
		t.Fatalf("watermark case image decode: %v", err)
	}
	wmNRGBA := toNRGBA(wmImg)
	redPx, darkPx := 0, 0
	for i := 0; i+3 < len(wmNRGBA.Pix); i += 4 {
		R, G, B := int(wmNRGBA.Pix[i]), int(wmNRGBA.Pix[i+1]), int(wmNRGBA.Pix[i+2])
		if R-G > 50 && R-B > 50 {
			redPx++
		}
		if R < 45 && G < 45 && B < 45 {
			darkPx++
		}
	}
	if redPx < 500 || darkPx < 200 {
		t.Errorf("watermark case expected red stamp (%d px) and dark text (%d px)", redPx, darkPx)
	}

	// Case 4: Perspective photo has dark desk corners and bright sheet center.
	r3, _ := gopdf.NewReader(cases[3].Spec.PDFBytes)
	imgs3, _ := r3.PageImages(0)
	pImg, err := imgs3[0].Decode()
	if err != nil {
		t.Fatal(err)
	}
	pN := toNRGBA(pImg)
	corner := pN.NRGBAAt(4, 4)
	center := pN.NRGBAAt(pN.Bounds().Dx()/2, pN.Bounds().Dy()/2)
	if corner.R > 70 || corner.G > 70 || corner.B > 70 {
		t.Errorf("perspective corner = %+v, want dark desk border", corner)
	}
	if center.R < 200 || center.G < 200 || center.B < 200 {
		t.Errorf("perspective center = %+v, want bright paper interior", center)
	}

	// Case 5: Multilingual ground truth includes Arabic and Hebrew Unicode scripts.
	hasArabic, hasHebrew := false, false
	for _, r := range cases[4].Spec.GroundTruth {
		if unicode.In(r, unicode.Arabic) {
			hasArabic = true
		}
		if unicode.In(r, unicode.Hebrew) {
			hasHebrew = true
		}
	}
	if !hasArabic || !hasHebrew {
		t.Errorf("multilingual case missing RTL scripts: arabic=%v hebrew=%v", hasArabic, hasHebrew)
	}

	// Case 6: Raw EXIF JPEG carries valid APP1 Orientation=6 and decodes via image/jpeg.
	if len(cases[5].RawImageBytes) != 3 {
		t.Fatalf("duplex-exif RawImageBytes len = %d, want 3", len(cases[5].RawImageBytes))
	}
	exifJPG := cases[5].RawImageBytes[2]
	orient, ok := parseJPEGExifOrientation(exifJPG)
	if !ok || orient != 6 {
		t.Fatalf("EXIF JPEG Orientation = (%d, %v), want (6, true)", orient, ok)
	}
	if _, err := jpeg.Decode(bytes.NewReader(exifJPG)); err != nil {
		t.Fatalf("jpeg.Decode on EXIF-rotated JPEG failed: %v", err)
	}
}

// ptTextLine describes a line of text rendered onto a bitmapCanvas in PDF
// points so staticAdvOCR can emit pixel-exact word bounding boxes regardless
// of input DPI or internal OCR upscaling.
type ptTextLine struct {
	xPt, yPt, sizePt float64
	text             string
}

// staticAdvOCR returns deterministic layout words aligned to the actual drawn
// glyphs on the page, without shelling out to external OCR binaries.
type staticAdvOCR struct {
	pageW, pageH     float64
	lines            []ptTextLine
	rotWhenLandscape int // if non-zero and img is landscape (W > H), report this CW correction angle
}

func (s *staticAdvOCR) Recognize(img image.Image) ([]gopdf.OCRWord, error) {
	lay, err := s.RecognizeLayout(img)
	if err != nil {
		return nil, err
	}
	out := make([]gopdf.OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

func (s *staticAdvOCR) RecognizeLayout(img image.Image) (gopdf.OCRPageLayout, error) {
	return s.RecognizeLayoutContext(context.Background(), img)
}

func (s *staticAdvOCR) RecognizeLayoutContext(ctx context.Context, img image.Image) (gopdf.OCRPageLayout, error) {
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 120 || h < 120 {
		return gopdf.OCRPageLayout{}, nil
	}
	if s.rotWhenLandscape != 0 && w > h {
		return gopdf.OCRPageLayout{
			RotationDeg: s.rotWhenLandscape,
		}, nil
	}
	pw, ph := s.pageW, s.pageH
	if pw <= 0 || ph <= 0 {
		pw, ph = gopdf.A4.W, gopdf.A4.H
	}
	sx := float64(w) / pw
	sy := float64(h) / ph

	var out []gopdf.OCRLayoutWord
	for li, ln := range s.lines {
		runes := []rune(ln.text)
		charAdvPt := ln.sizePt * (6.0 / 7.0)
		wordIdx := 0
		for i := 0; i < len(runes); {
			for i < len(runes) && unicode.IsSpace(runes[i]) {
				i++
			}
			if i >= len(runes) {
				break
			}
			start := i
			for i < len(runes) && !unicode.IsSpace(runes[i]) {
				i++
			}
			tok := string(runes[start:i])
			wordIdx++
			wx := int(math.Round((ln.xPt + float64(start)*charAdvPt) * sx))
			wy := int(math.Round(ln.yPt * sy))
			ww := maxInt(8, int(math.Round(float64(i-start)*charAdvPt*sx)))
			wh := maxInt(8, int(math.Round(ln.sizePt*sy)))
			out = append(out, gopdf.OCRLayoutWord{
				OCRWord: gopdf.OCRWord{
					Text:       tok,
					X:          wx,
					Y:          wy,
					W:          ww,
					H:          wh,
					Confidence: 0.96,
				},
				Block:     li + 1,
				Paragraph: 1,
				Line:      1,
				WordNum:   wordIdx,
			})
		}
	}
	return gopdf.OCRPageLayout{
		Words: out,
	}, nil
}

func TestAdversarialBenchCasesEndToEnd(t *testing.T) {
	cases, err := buildAdversarialBenchCases(72)
	if err != nil {
		t.Fatalf("buildAdversarialBenchCases: %v", err)
	}

	// 0. Rotated 90° Scan: auto-rotation corrects 90° scan back to portrait and
	// recovers upright text cleanly.
	t.Run("Rotated90ScanRecovered", func(t *testing.T) {
		c := cases[0]
		opts := gopdf.ScanConvertOptions{
			Mode: gopdf.ConvertEditable,
			OCR: &staticAdvOCR{
				pageW:            gopdf.A4.W,
				pageH:            gopdf.A4.H,
				rotWhenLandscape: 270,
				lines: []ptTextLine{
					{48, 72, 16, "ROTATED SCAN RECOVERY NOTICE"},
					{48, 118, 12, "Document ID: ROT-2026-090"},
					{48, 146, 12, "Status: Auto-Rotation Verification Required"},
				},
			},
			DPI:               72,
			NoDeskew:          true,
			NoEmbedFonts:      true,
			NoDetectBarcodes:  true,
			NoDetectMath:      true,
			NoStripWatermarks: true,
			NoVerticalMargins: true,
			NoBitonalCCITT:    true,
		}
		c.ConfigureOpts(&opts)
		outPDF, rep, err := gopdf.ConvertScannedBytesContext(context.Background(), c.Spec.PDFBytes, opts)
		if err != nil {
			t.Fatalf("ConvertScannedBytesContext(rotated90): %v", err)
		}
		if rep == nil || len(rep.Pages) != 1 || rep.Pages[0].RotationCorrected != 270 {
			t.Errorf("expected RotationCorrected=270, got rep=%+v", rep)
		}
		extracted, err := extractAllText(outPDF)
		if err != nil || !strings.Contains(extracted, "ROT-2026-090") {
			t.Errorf("rotated scan recovered text = %q (%v)", extracted, err)
		}
	})

	// 1. Watermarked Stamp Document: watermark stripping activates cleanly.
	t.Run("WatermarkedStampStripped", func(t *testing.T) {
		c := cases[1]
		opts := gopdf.ScanConvertOptions{
			Mode: gopdf.ConvertEditable,
			OCR: &staticAdvOCR{
				pageW: gopdf.A4.W,
				pageH: gopdf.A4.H,
				lines: []ptTextLine{
					{48, 64, 16, "CONFIDENTIALITY AND AUDIT POLICY"},
					{48, 120, 11.5, "Account Reference: POL-88421-A"},
				},
			},
			DPI:               72,
			NoDeskew:          true,
			NoAutoRotate:      true,
			NoEmbedFonts:      true,
			NoDetectBarcodes:  true,
			NoDetectMath:      true,
			NoVerticalMargins: true,
			NoBitonalCCITT:    true,
		}
		c.ConfigureOpts(&opts)
		outPDF, rep, err := gopdf.ConvertScannedBytesContext(context.Background(), c.Spec.PDFBytes, opts)
		if err != nil {
			t.Fatalf("ConvertScannedBytesContext(watermark): %v", err)
		}
		if rep == nil || len(rep.Pages) != 1 || !rep.Pages[0].WatermarkCleaned {
			t.Errorf("expected WatermarkCleaned=true on red CONFIDENTIAL watermark, rep=%+v", rep)
		}
		if len(outPDF) == 0 {
			t.Fatal("empty output PDF")
		}
	})

	// 2. Dense Barcode + PII Redaction Form: decodes BOTH QR & Code 128 AND burns out SSN & Email!
	t.Run("DenseBarcodeAndPIIRedaction", func(t *testing.T) {
		c := cases[2]
		opts := gopdf.ScanConvertOptions{
			Mode: gopdf.ConvertEditable,
			OCR: &staticAdvOCR{
				pageW: gopdf.A4.W,
				pageH: gopdf.A4.H,
				lines: []ptTextLine{
					{48, 52, 16, "COMPLIANCE INTAKE FORM"},
					{48, 108, 11.5, "Form ID: FORM-2026-QA"},
					{48, 134, 11.5, "Department: Compliance Operations"},
					{48, 168, 11.5, "Applicant SSN: 123-45-6789"},
					{48, 194, 11.5, "Contact Email: alice.mercer@example.com"},
				},
			},
			DPI:               100,
			NoDeskew:          true,
			NoAutoRotate:      true,
			NoEmbedFonts:      true,
			NoStripWatermarks: true,
			NoDetectMath:      true,
			NoVerticalMargins: true,
			NoBitonalCCITT:    true,
		}
		c.ConfigureOpts(&opts)
		outPDF, rep, err := gopdf.ConvertScannedBytesContext(context.Background(), c.Spec.PDFBytes, opts)
		if err != nil {
			t.Fatalf("ConvertScannedBytesContext(barcode+pii): %v", err)
		}
		if rep == nil || len(rep.Pages) != 1 {
			t.Fatalf("unexpected report: %+v", rep)
		}

		// Verify real pure-Go barcode decoding found BOTH QR and Code 128!
		foundVals := make(map[string]string)
		for _, bc := range rep.Pages[0].Barcodes {
			foundVals[bc.Value] = bc.Format
		}
		for _, wantVal := range c.ExpectedBarcodes {
			if _, ok := foundVals[wantVal]; !ok {
				t.Errorf("expected barcode %q not decoded; got barcodes: %+v", wantVal, rep.Pages[0].Barcodes)
			}
		}

		// Verify SSN and Email are permanently GONE from converted PDF text and raw bytes!
		extracted, err := extractAllText(outPDF)
		if err != nil {
			t.Fatalf("extractAllText: %v", err)
		}
		for _, pii := range c.ForbiddenPII {
			if strings.Contains(extracted, pii) {
				t.Errorf("PII %q still present in extracted PageText after -redact-pii: %q", pii, extracted)
			}
			if bytes.Contains(outPDF, []byte(pii)) {
				t.Errorf("PII %q still present in raw PDF bytes after -redact-pii", pii)
			}
		}
		if !strings.Contains(extracted, "FORM-2026-QA") {
			t.Errorf("non-PII Form ID missing after PII redaction: %q", extracted)
		}
	})

	// 3. Angled Smartphone Perspective Photo: -dewarp unwarps the trapezoid!
	t.Run("PerspectivePhotoDewarped", func(t *testing.T) {
		c := cases[3]
		opts := gopdf.ScanConvertOptions{
			Mode: gopdf.ConvertEditable,
			OCR: &staticAdvOCR{
				pageW: gopdf.A4.W,
				pageH: gopdf.A4.H,
				lines: []ptTextLine{
					{48, 72, 16, "MOBILE CAPTURE RECEIPT"},
					{48, 226, 13, "Amount Paid: $342.50"},
				},
			},
			DPI:               72,
			NoDeskew:          true,
			NoAutoRotate:      true,
			NoEmbedFonts:      true,
			NoDetectBarcodes:  true,
			NoDetectMath:      true,
			NoStripWatermarks: true,
			NoVerticalMargins: true,
			NoBitonalCCITT:    true,
		}
		c.ConfigureOpts(&opts)
		_, rep, err := gopdf.ConvertScannedBytesContext(context.Background(), c.Spec.PDFBytes, opts)
		if err != nil {
			t.Fatalf("ConvertScannedBytesContext(perspective): %v", err)
		}
		if rep == nil || len(rep.Pages) != 1 || !rep.Pages[0].Dewarped {
			t.Errorf("expected Dewarped=true on angled smartphone perspective photo, rep=%+v", rep)
		}
	})

	// 4. Multilingual RTL/LTR Bilingual Notice: preserves /Lang catalog attribute.
	t.Run("MultilingualRTLLangCatalog", func(t *testing.T) {
		c := cases[4]
		opts := gopdf.ScanConvertOptions{
			Mode: gopdf.ConvertEditable,
			OCR: &staticAdvOCR{
				pageW: gopdf.A4.W,
				pageH: gopdf.A4.H,
				lines: []ptTextLine{
					{48, 62, 15, "PUBLIC ADMINISTRATIVE NOTICE"},
					{48, 94, 11, "Reference: BILINGUAL-2026-05"},
				},
			},
			DPI:               72,
			NoDeskew:          true,
			NoAutoRotate:      true,
			NoEmbedFonts:      true,
			NoDetectBarcodes:  true,
			NoDetectMath:      true,
			NoStripWatermarks: true,
			NoVerticalMargins: true,
			NoBitonalCCITT:    true,
		}
		c.ConfigureOpts(&opts)
		outPDF, _, err := gopdf.ConvertScannedBytesContext(context.Background(), c.Spec.PDFBytes, opts)
		if err != nil {
			t.Fatalf("ConvertScannedBytesContext(bilingual): %v", err)
		}
		r, err := gopdf.NewReader(outPDF)
		if err != nil {
			t.Fatal(err)
		}
		langVal, ok := r.Resolve(r.Catalog()["Lang"]).(gopdf.String)
		if !ok || string(langVal) != c.ExpectedLang {
			t.Errorf("Catalog /Lang = %#v, want %q", r.Catalog()["Lang"], c.ExpectedLang)
		}
	})

	// 5. Duplex Stack: detects blank back page (Page 2) across 3-page duplex PDF
	// and converts raw EXIF-rotated JPEG input cleanly.
	t.Run("DuplexStackDetectsBlankBackPage", func(t *testing.T) {
		c := cases[5]
		opts := gopdf.ScanConvertOptions{
			Mode: gopdf.ConvertEditable,
			OCR: &staticAdvOCR{
				pageW: gopdf.A4.W,
				pageH: gopdf.A4.H,
				lines: []ptTextLine{
					{48, 64, 15, "DUPLEX PACKET SHEET 1 FRONT"},
					{48, 108, 12, "Account: DPX-2026-01"},
				},
			},
			DPI:               72,
			NoDeskew:          true,
			NoAutoRotate:      true,
			NoEmbedFonts:      true,
			NoDetectBarcodes:  true,
			NoDetectMath:      true,
			NoStripWatermarks: true,
			NoVerticalMargins: true,
			NoBitonalCCITT:    true,
		}
		outPDF, rep, err := gopdf.ConvertScannedBytesContext(context.Background(), c.Spec.PDFBytes, opts)
		if err != nil {
			t.Fatalf("ConvertScannedBytesContext(duplex): %v", err)
		}
		if rep == nil || rep.TotalPages != 3 {
			t.Fatalf("duplex TotalPages = %v, want 3", rep)
		}
		if rep.BlankPages != c.ExpectBlankPages {
			t.Errorf("duplex BlankPages = %d, want %d (pages=%+v)", rep.BlankPages, c.ExpectBlankPages, rep.Pages)
		}
		if rep.Pages[1].Kind != gopdf.PageBlank {
			t.Errorf("duplex page 2 Kind = %q, want %q", rep.Pages[1].Kind, gopdf.PageBlank)
		}
		if len(outPDF) == 0 {
			t.Fatal("empty duplex output PDF")
		}
		// Also verify the raw EXIF-rotated JPEG converts cleanly via ConvertScannedImageBytesContext.
		exifPDF, exifRep, err := gopdf.ConvertScannedImageBytesContext(context.Background(), c.RawImageBytes[2], opts)
		if err != nil {
			t.Fatalf("ConvertScannedImageBytesContext(EXIF JPEG): %v", err)
		}
		if exifRep == nil || exifRep.TotalPages != 1 || len(exifPDF) == 0 {
			t.Errorf("EXIF JPEG conversion produced unexpected report=%+v len=%d", exifRep, len(exifPDF))
		}
	})

	// 6. All 6 cases runnable via standard runBenchCases harness.
	t.Run("AllSixCasesRunThroughBenchHarness", func(t *testing.T) {
		specs, err := adversarialBenchCaseSpecs(48)
		if err != nil {
			t.Fatalf("adversarialBenchCaseSpecs: %v", err)
		}
		cfg := benchRunConfig{
			OCR: &staticAdvOCR{
				pageW: gopdf.A4.W,
				pageH: gopdf.A4.H,
				lines: []ptTextLine{
					{48, 64, 15, "ADVERSARIAL BENCHMARK OK"},
				},
			},
			OCRBackend: "mock",
			Mode:       gopdf.ConvertEditable,
			ModeName:   "editable",
			DPI:        48,
			NoVisual:   true,
			configureOpts: func(opts *gopdf.ScanConvertOptions) {
				opts.NoDeskew = true
				opts.NoAutoRotate = true
				opts.NoEmbedFonts = true
				opts.NoDetectBarcodes = true
				opts.NoDetectMath = true
				opts.NoStripWatermarks = true
				opts.NoVerticalMargins = true
				opts.NoBitonalCCITT = true
			},
		}
		summary := runBenchCases(context.Background(), specs, cfg)
		if len(summary.Cases) != 6 {
			t.Fatalf("got %d summary cases, want 6", len(summary.Cases))
		}
		for _, res := range summary.Cases {
			if res.Error != "" {
				t.Errorf("case %q failed in runBenchCases: %s", res.Name, res.Error)
			}
			if !res.Verified {
				t.Errorf("case %q Verified=false, want true", res.Name)
			}
		}
	})
}

func TestVerifyExternalConformance(t *testing.T) {
	doc := gopdf.New()
	p := doc.AddPageSize(gopdf.A4)
	p.SetFont(gopdf.Helvetica, 12)
	p.Text(72, 72, "External conformance check target")

	tmpDir := t.TempDir()
	validPath := filepath.Join(tmpDir, "valid.pdf")
	if err := doc.Save(validPath); err != nil {
		t.Fatal(err)
	}

	_, hasQPDF := exec.LookPath("qpdf")
	_, hasVera := exec.LookPath("verapdf")

	t.Run("ValidPDF", func(t *testing.T) {
		qpdfOK, veraOK, detail := verifyExternalConformance(context.Background(), validPath)
		if detail == "" {
			t.Error("expected non-empty detail string")
		}
		if hasQPDF == nil && !qpdfOK {
			t.Errorf("qpdf is installed in PATH but qpdfOK=false: %s", detail)
		}
		if hasVera != nil && veraOK {
			t.Errorf("verapdf not installed in PATH but veraOK=true (detail=%s)", detail)
		}
		t.Logf("verifyExternalConformance(valid): qpdfOK=%v veraOK=%v detail=%s", qpdfOK, veraOK, detail)
	})

	t.Run("MissingAndCorruptPathsNeverFailOrPanic", func(t *testing.T) {
		qOK, vOK, detail := verifyExternalConformance(context.Background(), filepath.Join(tmpDir, "does-not-exist.pdf"))
		if qOK || vOK || detail == "" {
			t.Errorf("missing file: got (%v, %v, %q), want (false, false, non-empty)", qOK, vOK, detail)
		}
		corruptPath := filepath.Join(tmpDir, "corrupt.pdf")
		if err := os.WriteFile(corruptPath, []byte("not a valid pdf"), 0o644); err != nil {
			t.Fatal(err)
		}
		qOK2, _, detail2 := verifyExternalConformance(context.Background(), corruptPath)
		if qOK2 {
			t.Errorf("corrupt PDF unexpectedly passed qpdf: %s", detail2)
		}
	})

	t.Run("AbsentToolsInPATHNeverFail", func(t *testing.T) {
		t.Setenv("PATH", "")
		qOK, vOK, detail := verifyExternalConformance(context.Background(), validPath)
		if qOK || vOK {
			t.Errorf("with empty PATH expected (false, false), got (%v, %v)", qOK, vOK)
		}
		if !strings.Contains(detail, "not installed in PATH") {
			t.Errorf("expected 'not installed in PATH' in detail, got %q", detail)
		}
	})

	t.Run("PreCanceledContextReturnsImmediately", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		qOK, vOK, detail := verifyExternalConformance(canceledCtx, validPath)
		if qOK || vOK || !strings.Contains(detail, "canceled") {
			t.Errorf("canceled context gave (%v, %v, %q), want (false, false, canceled)", qOK, vOK, detail)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("MockQPDFDoubleDashAndVeraPDFFailure", func(t *testing.T) {
			binDir := t.TempDir()
			qpdfArgsFile := filepath.Join(binDir, "qpdf_args.txt")
			qpdfScript := filepath.Join(binDir, "qpdf")
			qpdfBody := "#!/bin/sh\n" +
				"printf '%s\\n' \"$@\" > \"" + qpdfArgsFile + "\"\n" +
				"echo 'No syntax or stream encoding errors found.'\n" +
				"exit 0\n"
			if err := os.WriteFile(qpdfScript, []byte(qpdfBody), 0o755); err != nil {
				t.Fatal(err)
			}

			veraScript := filepath.Join(binDir, "verapdf")
			veraBody := "#!/bin/sh\n" +
				"echo 'FAIL " + validPath + " rule 6.2.11.4 failed'\n" +
				"exit 1\n"
			if err := os.WriteFile(veraScript, []byte(veraBody), 0o755); err != nil {
				t.Fatal(err)
			}

			t.Setenv("PATH", binDir)
			qOK, vOK, detail := verifyExternalConformance(context.Background(), validPath)
			if !qOK {
				t.Errorf("expected qpdfOK=true, detail=%s", detail)
			}
			if vOK {
				t.Errorf("expected verapdfOK=false on failing verapdf, detail=%s", detail)
			}
			if !strings.Contains(detail, "verapdf: FAIL") {
				t.Errorf("expected verapdf: FAIL in detail, got: %s", detail)
			}
			argBytes, err := os.ReadFile(qpdfArgsFile)
			if err != nil {
				t.Fatal(err)
			}
			argsLines := strings.Split(strings.TrimSpace(string(argBytes)), "\n")
			if len(argsLines) < 3 || argsLines[0] != "--check" || argsLines[1] != "--" || !filepath.IsAbs(argsLines[2]) {
				t.Errorf("qpdf args = %q, want [--check -- <absPath>]", argsLines)
			}
		})

		t.Run("ContextTimeoutCancelsSlowExternalTool", func(t *testing.T) {
			binDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(binDir, "qpdf"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir)
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
			defer cancel()
			t0 := time.Now()
			qOK, _, detail := verifyExternalConformance(ctx, validPath)
			if qOK || !strings.Contains(detail, "FAIL") {
				t.Errorf("expected timed out qpdf failure, got qOK=%v detail=%q", qOK, detail)
			}
			if time.Since(t0) > 3*time.Second {
				t.Errorf("verifyExternalConformance did not cancel promptly: %s", time.Since(t0))
			}
		})
	}
}
