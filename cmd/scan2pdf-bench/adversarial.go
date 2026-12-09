package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

// adversarialCaseSpec packages one realistic adversarial synthetic scanned
// document benchmark case along with its recommended ScanConvertOptions
// configuration and verification expectations.
type adversarialCaseSpec struct {
	Spec             benchCaseSpec
	Category         string
	ConfigureOpts    func(*gopdf.ScanConvertOptions)
	RawImageBytes    [][]byte // optional direct image inputs (e.g., EXIF-rotated JPEG)
	ForbiddenPII     []string // strings that must be absent after PII redaction
	ExpectedBarcodes []string // barcode values expected to decode (QR / Code 128)
	ExpectedLang     string   // expected /Lang catalog entry
	ExpectBlankPages int      // expected blank pages in stack
	ExpectRotation   int      // expected physical scan rotation in degrees CW
	ExpectDewarp     bool
	ExpectWatermark  bool
}

// buildAdversarialBenchCases constructs 6 realistic adversarial synthetic
// scanned benchmark cases using 100% pure Go (offline, zero third-party deps):
//  1. Rotated 90° Scan (sideways scan without /Rotate metadata)
//  2. Watermarked Stamp Document (red diagonal "CONFIDENTIAL" watermark over dark text)
//  3. Dense Barcode + PII Redaction Form (real QR + Code 128 + SSN & Email)
//  4. Angled Smartphone Perspective Photo (dark desk border + trapezoidal tilt)
//  5. Multilingual RTL/LTR Bilingual Notice (English + Arabic/Hebrew + /Lang)
//  6. Duplex Stack with Blank Back Page & EXIF-Rotated JPEG
func buildAdversarialBenchCases(dpi float64) ([]adversarialCaseSpec, error) {
	if dpi <= 0 {
		dpi = 150
	}

	c1, err := buildAdvRotated90Case(dpi)
	if err != nil {
		return nil, err
	}
	c2, err := buildAdvWatermarkedStampCase(dpi)
	if err != nil {
		return nil, err
	}
	c3, err := buildAdvBarcodePIICase(dpi)
	if err != nil {
		return nil, err
	}
	c4, err := buildAdvPerspectivePhotoCase(dpi)
	if err != nil {
		return nil, err
	}
	c5, err := buildAdvBilingualRTLCase(dpi)
	if err != nil {
		return nil, err
	}
	c6, err := buildAdvDuplexEXIFCase(dpi)
	if err != nil {
		return nil, err
	}

	return []adversarialCaseSpec{c1, c2, c3, c4, c5, c6}, nil
}

// adversarialBenchCaseSpecs returns the 6 adversarial cases as standard
// benchCaseSpec values ready for runBenchCases.
func adversarialBenchCaseSpecs(dpi float64) ([]benchCaseSpec, error) {
	adv, err := buildAdversarialBenchCases(dpi)
	if err != nil {
		return nil, err
	}
	out := make([]benchCaseSpec, len(adv))
	for i, a := range adv {
		out[i] = a.Spec
	}
	return out, nil
}

// --- Case 1: Rotated 90° Scan ---

func buildAdvRotated90Case(dpi float64) (adversarialCaseSpec, error) {
	truth := strings.Join([]string{
		"ROTATED SCAN RECOVERY NOTICE",
		"Document ID: ROT-2026-090",
		"Status: Auto-Rotation Verification Required",
		"All upright text lines must recover cleanly after 90 degree scan rotation.",
	}, "\n")

	c := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{255, 255, 255, 255})
	ink := color.NRGBA{15, 15, 15, 255}
	c.fillRectPt(48, 48, 499, 4, color.NRGBA{28, 78, 148, 255})
	c.drawTextPt(48, 72, 16, "ROTATED SCAN RECOVERY NOTICE", ink)
	c.drawTextPt(48, 118, 12, "Document ID: ROT-2026-090", ink)
	c.drawTextPt(48, 146, 12, "Status: Auto-Rotation Verification Required", ink)
	c.drawWrappedTextPt(48, 190, 480, 18, 11, "All upright text lines must recover cleanly after 90 degree scan rotation.", ink)

	// Physically rotate pixels 90 degrees clockwise (landscape scanned sheet,
	// no PDF /Rotate attribute).
	rotImg := rotateNRGBA90CW(c.img)
	rotSize := gopdf.PageSize{W: gopdf.A4.H, H: gopdf.A4.W}
	pdfBytes, err := wrapImageInScannedPDF(rotImg, rotSize)
	if err != nil {
		return adversarialCaseSpec{}, fmt.Errorf("rotated 90 case: %w", err)
	}

	return adversarialCaseSpec{
		Spec: benchCaseSpec{
			Name:        "Adversarial: Rotated 90deg Scan",
			PDFBytes:    pdfBytes,
			GroundTruth: truth,
		},
		Category:       "auto-rotate",
		ExpectRotation: 90,
		ConfigureOpts: func(opts *gopdf.ScanConvertOptions) {
			opts.NoAutoRotate = false
		},
	}, nil
}

// --- Case 2: Watermarked Stamp Document ---

func buildAdvWatermarkedStampCase(dpi float64) (adversarialCaseSpec, error) {
	truth := strings.Join([]string{
		"CONFIDENTIALITY AND AUDIT POLICY",
		"Account Reference: POL-88421-A",
		"Effective Date: April 18, 2026",
		"All quarterly financial statements and supporting records must be archived locally.",
		"Unauthorized external transmission of client records is strictly prohibited.",
	}, "\n")

	c := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{255, 255, 255, 255})
	ink := color.NRGBA{14, 14, 14, 255}
	c.drawTextPt(48, 64, 16, "CONFIDENTIALITY AND AUDIT POLICY", ink)
	c.fillRectPt(48, 96, 499, 1.5, color.NRGBA{40, 40, 40, 255})
	c.drawTextPt(48, 120, 11.5, "Account Reference: POL-88421-A", ink)
	c.drawTextPt(48, 144, 11.5, "Effective Date: April 18, 2026", ink)
	y := c.drawWrappedTextPt(48, 188, 490, 18, 11.5, "All quarterly financial statements and supporting records must be archived locally.", ink)
	c.drawWrappedTextPt(48, y+18, 490, 18, 11.5, "Unauthorized external transmission of client records is strictly prohibited.", ink)

	// Overlay a realistic red diagonal "CONFIDENTIAL" rubber-stamp watermark
	// directly across the dark body text.
	overlayDiagonalWatermark(c.img, "CONFIDENTIAL", color.NRGBA{215, 34, 34, 255}, 0.42, -32.0)

	pdfBytes, err := wrapImageInScannedPDF(c.img, gopdf.A4)
	if err != nil {
		return adversarialCaseSpec{}, fmt.Errorf("watermarked stamp case: %w", err)
	}

	return adversarialCaseSpec{
		Spec: benchCaseSpec{
			Name:        "Adversarial: Watermarked Stamp Document",
			PDFBytes:    pdfBytes,
			GroundTruth: truth,
		},
		Category:        "watermark",
		ExpectWatermark: true,
		ConfigureOpts: func(opts *gopdf.ScanConvertOptions) {
			opts.NoStripWatermarks = false
		},
	}, nil
}

// --- Case 3: Dense Barcode + PII Redaction Form ---

func buildAdvBarcodePIICase(dpi float64) (adversarialCaseSpec, error) {
	const (
		qrPayload   = "https://audit.example.org"
		code128Val  = "PKG-2026-9941"
		ssnVal      = "123-45-6789"
		emailVal    = "alice.mercer@example.com"
		publicIDVal = "FORM-2026-QA"
	)

	truth := strings.Join([]string{
		"COMPLIANCE INTAKE FORM",
		"Form ID: " + publicIDVal,
		"Department: Compliance Operations",
		"Applicant SSN: " + ssnVal,
		"Contact Email: " + emailVal,
	}, "\n")

	// Render at >= 100 DPI so QR and Code 128 modules have crisp pixel widths.
	effDPI := dpi
	if effDPI < 100 {
		effDPI = 100
	}
	c := newBitmapCanvas(gopdf.A4, effDPI, color.NRGBA{255, 255, 255, 255})
	ink := color.NRGBA{12, 12, 12, 255}

	c.drawTextPt(48, 52, 16, "COMPLIANCE INTAKE FORM", ink)
	c.fillRectPt(48, 82, 499, 1.5, color.NRGBA{60, 60, 60, 255})
	c.drawTextPt(48, 108, 11.5, "Form ID: "+publicIDVal, ink)
	c.drawTextPt(48, 134, 11.5, "Department: Compliance Operations", ink)
	c.drawTextPt(48, 168, 11.5, "Applicant SSN: "+ssnVal, ink)
	c.drawTextPt(48, 194, 11.5, "Contact Email: "+emailVal, ink)

	// Draw real, spec-valid 1D Code 128B barcode with generous quiet zones.
	modW := max(2, int(math.Round(effDPI/40.0)))
	barH := c.ptToPx(54)
	drawCode128B(c.img, code128Val, c.ptToPx(56), c.ptToPx(260), modW, barH)

	// Draw real, spec-valid 2D QR Code (Version 2, ECC Level M, 25x25 modules).
	qrGrid, qrDim := encodeQRVersion2M(qrPayload)
	qrMod := max(5, int(math.Round(effDPI/18.0)))
	drawQRMatrix(c.img, qrGrid, qrDim, c.ptToPx(64), c.ptToPx(360), qrMod)

	pdfBytes, err := wrapImageInScannedPDF(c.img, gopdf.A4)
	if err != nil {
		return adversarialCaseSpec{}, fmt.Errorf("barcode+pii case: %w", err)
	}

	return adversarialCaseSpec{
		Spec: benchCaseSpec{
			Name:        "Adversarial: Dense Barcode + PII Redaction Form",
			PDFBytes:    pdfBytes,
			GroundTruth: truth,
		},
		Category:         "barcode-pii",
		ForbiddenPII:     []string{ssnVal, emailVal},
		ExpectedBarcodes: []string{qrPayload, code128Val},
		ConfigureOpts: func(opts *gopdf.ScanConvertOptions) {
			opts.NoDetectBarcodes = false
			opts.RedactPII = &gopdf.PIIRedactOptions{
				BuiltinTypes:  []string{"ssn", "email"},
				StripMetadata: true,
			}
		},
	}, nil
}

// --- Case 4: Angled Smartphone Perspective Photo ---

func buildAdvPerspectivePhotoCase(dpi float64) (adversarialCaseSpec, error) {
	truth := strings.Join([]string{
		"MOBILE CAPTURE RECEIPT",
		"Merchant: Pacific Supply Co.",
		"Receipt Number: RCP-77310",
		"Subtotal: $315.00",
		"Amount Paid: $342.50",
	}, "\n")

	// 1. Render crisp upright document page.
	sheet := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{248, 246, 240, 255})
	ink := color.NRGBA{18, 18, 22, 255}
	sheet.fillRectPt(36, 36, 523, 6, color.NRGBA{32, 72, 132, 255})
	sheet.drawTextPt(48, 72, 16, "MOBILE CAPTURE RECEIPT", ink)
	sheet.drawTextPt(48, 120, 12, "Merchant: Pacific Supply Co.", ink)
	sheet.drawTextPt(48, 150, 12, "Receipt Number: RCP-77310", ink)
	sheet.drawTextPt(48, 196, 12, "Subtotal: $315.00", ink)
	sheet.drawTextPt(48, 226, 13, "Amount Paid: $342.50", ink)

	// 2. Projectively warp the sheet into a trapezoidal quad sitting on a dark
	// desk surface (simulating an angled overhead smartphone photo).
	sw, sh := sheet.img.Bounds().Dx(), sheet.img.Bounds().Dy()
	photoW := int(math.Round(float64(sw) * 1.24))
	photoH := int(math.Round(float64(sh) * 1.22))
	quad := [4][2]float64{
		{float64(photoW) * 0.16, float64(photoH) * 0.10}, // top-left (narrower top)
		{float64(photoW) * 0.86, float64(photoH) * 0.13}, // top-right (slight tilt)
		{float64(photoW) * 0.92, float64(photoH) * 0.90}, // bottom-right (wider base)
		{float64(photoW) * 0.08, float64(photoH) * 0.88}, // bottom-left
	}
	photo := warpSheetOntoDeskPhoto(sheet.img, photoW, photoH, quad, color.NRGBA{36, 30, 26, 255})

	photoSize := gopdf.PageSize{
		W: float64(photoW) * 72.0 / dpi,
		H: float64(photoH) * 72.0 / dpi,
	}
	pdfBytes, err := wrapImageInScannedPDF(photo, photoSize)
	if err != nil {
		return adversarialCaseSpec{}, fmt.Errorf("perspective photo case: %w", err)
	}

	return adversarialCaseSpec{
		Spec: benchCaseSpec{
			Name:        "Adversarial: Angled Smartphone Perspective Photo",
			PDFBytes:    pdfBytes,
			GroundTruth: truth,
		},
		Category:     "perspective-dewarp",
		ExpectDewarp: true,
		ConfigureOpts: func(opts *gopdf.ScanConvertOptions) {
			opts.DewarpPerspective = true
			opts.CleanBorders = true
		},
	}, nil
}

// --- Case 5: Multilingual RTL/LTR Bilingual Notice ---

func buildAdvBilingualRTLCase(dpi float64) (adversarialCaseSpec, error) {
	truth := strings.Join([]string{
		"PUBLIC ADMINISTRATIVE NOTICE",
		"Reference: BILINGUAL-2026-05",
		"إشعار إداري رسمي 2026",
		"הודעה רשמית דו-לשונית 2026",
	}, "\n")

	c := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{255, 255, 255, 255})
	ink := color.NRGBA{16, 16, 16, 255}
	accent := color.NRGBA{24, 92, 136, 255}

	// LTR English header section.
	c.fillRectPt(48, 44, 499, 3, accent)
	c.drawTextPt(48, 62, 15, "PUBLIC ADMINISTRATIVE NOTICE", ink)
	c.drawTextPt(48, 94, 11, "Reference: BILINGUAL-2026-05", ink)
	c.drawTextPt(48, 118, 10.5, "English LTR and Arabic/Hebrew RTL bilingual filing notice.", ink)
	c.fillRectPt(48, 148, 499, 1, color.NRGBA{180, 190, 200, 255})

	// Right-aligned Arabic RTL visual text band (synthetic stroke blocks).
	for i := 0; i < 14; i++ {
		rx := 520.0 - float64(i)*18.0
		c.fillRectPt(rx, 178, 12, 11, ink)
		if i%3 == 0 {
			c.fillRectPt(rx+3, 172, 4, 3, ink) // diacritic dot
		}
	}
	// Right-aligned Hebrew RTL visual text band.
	for i := 0; i < 12; i++ {
		rx := 520.0 - float64(i)*19.0
		c.fillRectPt(rx, 224, 13, 12, ink)
	}

	pdfBytes, err := wrapImageInScannedPDF(c.img, gopdf.A4)
	if err != nil {
		return adversarialCaseSpec{}, fmt.Errorf("bilingual rtl case: %w", err)
	}

	return adversarialCaseSpec{
		Spec: benchCaseSpec{
			Name:        "Adversarial: Multilingual RTL/LTR Bilingual Notice",
			PDFBytes:    pdfBytes,
			GroundTruth: truth,
		},
		Category:     "multilingual-rtl",
		ExpectedLang: "ar",
		ConfigureOpts: func(opts *gopdf.ScanConvertOptions) {
			opts.Language = "ar"
			opts.NoBiDiShaping = false
			opts.NoTagPDF = false
		},
	}, nil
}

// --- Case 6: Duplex Stack with Blank Back Page & EXIF-Rotated JPEG ---

func buildAdvDuplexEXIFCase(dpi float64) (adversarialCaseSpec, error) {
	truth := strings.Join([]string{
		"DUPLEX PACKET SHEET 1 FRONT",
		"Account: DPX-2026-01",
		"DUPLEX PACKET SHEET 2 EXIF",
		"Batch Reference: EXIF-ORIENT-6",
	}, "\n")

	// Page 1: Crisp front scan.
	p1 := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{255, 255, 255, 255})
	ink := color.NRGBA{15, 15, 15, 255}
	p1.drawTextPt(48, 64, 15, "DUPLEX PACKET SHEET 1 FRONT", ink)
	p1.drawTextPt(48, 108, 12, "Account: DPX-2026-01", ink)

	// Page 2: Blank back page (uniform warm paper with negligible scanner noise).
	p2 := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{251, 250, 248, 255})

	// Page 3: Sideways scanned page encoded as a real JPEG with EXIF Orientation=6 (90° CW).
	p3Upright := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{255, 255, 255, 255})
	p3Upright.drawTextPt(48, 64, 15, "DUPLEX PACKET SHEET 2 EXIF", ink)
	p3Upright.drawTextPt(48, 108, 12, "Batch Reference: EXIF-ORIENT-6", ink)
	// Store pixel matrix rotated 270° CW (90° CCW) so EXIF Orientation=6 (90° CW)
	// restores it upright!
	p3Stored := rotateNRGBA270CW(p3Upright.img)

	p1JPEG, err := encodePlainJPEG(p1.img, 88)
	if err != nil {
		return adversarialCaseSpec{}, err
	}
	p2JPEG, err := encodePlainJPEG(p2.img, 88)
	if err != nil {
		return adversarialCaseSpec{}, err
	}
	p3EXIFJPEG, err := buildEXIFRotatedJPEG(p3Stored, 6, uint32(math.Round(dpi)))
	if err != nil {
		return adversarialCaseSpec{}, err
	}

	// Assemble 3-page duplex PDF:
	//   Page 1: crisp front scan (JPEG)
	//   Page 2: genuinely blank duplex back page (no image/text ops -> PageBlank)
	//   Page 3: sideways EXIF-rotated JPEG (APP1 Orientation=6 preserved in DCTDecode stream)
	doc := gopdf.New()
	{
		pg1 := doc.AddPageSize(gopdf.A4)
		im1, err := doc.AddImageReader(bytes.NewReader(p1JPEG))
		if err != nil {
			return adversarialCaseSpec{}, fmt.Errorf("duplex page 1 image: %w", err)
		}
		pg1.DrawImage(im1, 0, 0, gopdf.A4.W, gopdf.A4.H)
	}
	_ = doc.AddPageSize(gopdf.A4) // Page 2: blank duplex back sheet
	{
		ps3 := gopdf.PageSize{W: gopdf.A4.H, H: gopdf.A4.W}
		pg3 := doc.AddPageSize(ps3)
		im3, err := doc.AddImageReader(bytes.NewReader(p3EXIFJPEG))
		if err != nil {
			return adversarialCaseSpec{}, fmt.Errorf("duplex page 3 image: %w", err)
		}
		pg3.DrawImage(im3, 0, 0, ps3.W, ps3.H)
	}
	var pdfBuf bytes.Buffer
	if _, err := doc.WriteTo(&pdfBuf); err != nil {
		return adversarialCaseSpec{}, fmt.Errorf("duplex pdf serialize: %w", err)
	}

	return adversarialCaseSpec{
		Spec: benchCaseSpec{
			Name:        "Adversarial: Duplex Stack Blank Back + EXIF JPEG",
			PDFBytes:    pdfBuf.Bytes(),
			GroundTruth: truth,
		},
		Category:         "duplex-exif",
		RawImageBytes:    [][]byte{p1JPEG, p2JPEG, p3EXIFJPEG},
		ExpectBlankPages: 1,
		ExpectRotation:   90,
		ConfigureOpts: func(opts *gopdf.ScanConvertOptions) {
			opts.NoAutoRotate = false
		},
	}, nil
}

// --- External Local Conformance Verifier ---

// verifyExternalConformance runs local `qpdf --check` and `verapdf` against
// pdfPath ONLY if those binaries are installed in PATH (never failing if
// absent). It derives subprocess timeouts from ctx, resolves an absolute path,
// passes "--" before the target path for qpdf, bounds output buffers, and
// reports qpdf pass status, verapdf pass status, and a concise diagnostic
// detail string.
func verifyExternalConformance(ctx context.Context, pdfPath string) (qpdfOK bool, verapdfOK bool, detail string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, false, fmt.Sprintf("canceled: %v", err)
	}
	if strings.TrimSpace(pdfPath) == "" {
		return false, false, "empty pdf path"
	}
	absPath, err := filepath.Abs(pdfPath)
	if err != nil {
		return false, false, fmt.Sprintf("resolving pdf path: %v", err)
	}
	if _, err := os.Stat(absPath); err != nil {
		return false, false, fmt.Sprintf("pdf not accessible: %v", err)
	}

	var parts []string

	if qpdfBin, err := exec.LookPath("qpdf"); err == nil {
		qCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		cmd := exec.CommandContext(qCtx, qpdfBin, "--check", "--", absPath)
		cmd.WaitDelay = benchWaitDelay
		outBuf := newLimitedBuffer(benchMaxCmdOutputBytes)
		cmd.Stdout = outBuf
		cmd.Stderr = outBuf
		runErr := cmd.Run()
		cancel()
		trimmed := strings.TrimSpace(outBuf.String())
		if runErr == nil {
			qpdfOK = true
			if strings.Contains(trimmed, "File is linearized") {
				parts = append(parts, "qpdf: OK (linearized)")
			} else {
				parts = append(parts, "qpdf: OK")
			}
		} else if ctx.Err() != nil {
			parts = append(parts, fmt.Sprintf("qpdf: FAIL (%v)", ctx.Err()))
		} else {
			parts = append(parts, fmt.Sprintf("qpdf: FAIL (%v: %s)", runErr, compactOneLine(trimmed)))
		}
	} else {
		parts = append(parts, "qpdf: not installed in PATH")
	}

	if err := ctx.Err(); err != nil {
		parts = append(parts, fmt.Sprintf("verapdf: FAIL (%v)", err))
		return qpdfOK, false, strings.Join(parts, "; ")
	}

	if veraBin, err := exec.LookPath("verapdf"); err == nil {
		vCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		cmd := exec.CommandContext(vCtx, veraBin, "--format", "text", absPath)
		cmd.WaitDelay = benchWaitDelay
		outBuf := newLimitedBuffer(benchMaxCmdOutputBytes)
		cmd.Stdout = outBuf
		cmd.Stderr = outBuf
		runErr := cmd.Run()
		cancel()
		trimmed := compactOneLine(outBuf.String())
		if runErr == nil && !strings.HasPrefix(trimmed, "FAIL") {
			verapdfOK = true
			parts = append(parts, fmt.Sprintf("verapdf: PASS (%s)", trimmed))
		} else if ctx.Err() != nil {
			parts = append(parts, fmt.Sprintf("verapdf: FAIL (%v)", ctx.Err()))
		} else if runErr != nil {
			parts = append(parts, fmt.Sprintf("verapdf: FAIL (%v: %s)", runErr, trimmed))
		} else {
			parts = append(parts, fmt.Sprintf("verapdf: FAIL (%s)", trimmed))
		}
	} else {
		parts = append(parts, "verapdf: not installed in PATH")
	}

	return qpdfOK, verapdfOK, strings.Join(parts, "; ")
}

func compactOneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 220 {
		return s[:220] + "..."
	}
	return s
}

// --- Pure-Go Synthetic Adversarial Image / Barcode / EXIF Helpers ---

func rotateNRGBA90CW(src *image.NRGBA) *image.NRGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, h, w))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			so := y*src.Stride + x*4
			dx, dy := h-1-y, x
			do := dy*dst.Stride + dx*4
			copy(dst.Pix[do:do+4], src.Pix[so:so+4])
		}
	}
	return dst
}

func rotateNRGBA270CW(src *image.NRGBA) *image.NRGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, h, w))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			so := y*src.Stride + x*4
			dx, dy := y, w-1-x
			do := dy*dst.Stride + dx*4
			copy(dst.Pix[do:do+4], src.Pix[so:so+4])
		}
	}
	return dst
}

// overlayDiagonalWatermark alpha-blends a rotated stamp box + text label across
// the center of img.
func overlayDiagonalWatermark(img *image.NRGBA, text string, col color.NRGBA, alpha float64, angleDeg float64) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	// Render crisp stamp onto a local canvas first.
	scale := max(2, w/180)
	textW := len(text) * 6 * scale
	textH := 7 * scale
	pad := 3 * scale
	stampW := textW + pad*2
	stampH := textH + pad*2
	mask := make([]bool, stampW*stampH)

	// Draw rectangular rubber-stamp border.
	thick := max(1, scale/2)
	for y := 0; y < stampH; y++ {
		for x := 0; x < stampW; x++ {
			if x < thick || x >= stampW-thick || y < thick || y >= stampH-thick {
				mask[y*stampW+x] = true
			}
		}
	}
	// Draw bold 5x7 glyphs inside stamp.
	curX := pad
	for _, r := range text {
		g := lookupGlyph5x7(r)
		for row := 0; row < 7; row++ {
			bits := g[row]
			for bit := 0; bit < 5; bit++ {
				if (bits & (1 << uint(4-bit))) == 0 {
					continue
				}
				for sy := 0; sy < scale; sy++ {
					py := pad + row*scale + sy
					for sx := 0; sx < scale; sx++ {
						px := curX + bit*scale + sx
						if px >= 0 && px < stampW && py >= 0 && py < stampH {
							mask[py*stampW+px] = true
						}
					}
				}
			}
		}
		curX += 6 * scale
	}

	rad := angleDeg * math.Pi / 180.0
	cs, sn := math.Cos(rad), math.Sin(rad)
	cx, cy := float64(w)*0.5, float64(h)*0.34
	scx, scy := float64(stampW)*0.5, float64(stampH)*0.5
	invA := 1.0 - alpha

	// Compute tight axis-aligned bounding box of the rotated stamp in page space.
	halfR := math.Hypot(scx, scy) + 2
	minX := max(0, int(math.Floor(cx-halfR)))
	maxX := min(w-1, int(math.Ceil(cx+halfR)))
	minY := max(0, int(math.Floor(cy-halfR)))
	maxY := min(h-1, int(math.Ceil(cy+halfR)))

	colR := float64(col.R) * alpha
	colG := float64(col.G) * alpha
	colB := float64(col.B) * alpha

	for y := minY; y <= maxY; y++ {
		dy := float64(y) - cy
		rowOff := y * img.Stride
		for x := minX; x <= maxX; x++ {
			dx := float64(x) - cx
			// Inverse rotate from page space to stamp space.
			sx := int(dx*cs + dy*sn + scx + 0.5)
			sy := int(-dx*sn + dy*cs + scy + 0.5)
			if sx < 0 || sy < 0 || sx >= stampW || sy >= stampH || !mask[sy*stampW+sx] {
				continue
			}
			o := rowOff + x*4
			img.Pix[o+0] = uint8(float64(img.Pix[o+0])*invA + colR + 0.5)
			img.Pix[o+1] = uint8(float64(img.Pix[o+1])*invA + colG + 0.5)
			img.Pix[o+2] = uint8(float64(img.Pix[o+2])*invA + colB + 0.5)
		}
	}
}

// warpSheetOntoDeskPhoto maps sheet into quad inside a (photoW x photoH) dark
// desk backdrop using an exact 3x3 projective homography.
func warpSheetOntoDeskPhoto(sheet *image.NRGBA, photoW, photoH int, quad [4][2]float64, desk color.NRGBA) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, photoW, photoH))
	// Precompute 5 wood-desk tile rows and bulk-copy them so filling is fast
	// even under -race.
	var tileRows [5][]byte
	for r := 0; r < 5; r++ {
		row := make([]byte, photoW*4)
		for x := 0; x < photoW; x++ {
			vign := int((x+r)%5) - 2
			row[x*4+0] = clampU8Int(int(desk.R) + vign)
			row[x*4+1] = clampU8Int(int(desk.G) + vign)
			row[x*4+2] = clampU8Int(int(desk.B) + vign)
			row[x*4+3] = 255
		}
		tileRows[r] = row
	}
	for y := 0; y < photoH; y++ {
		copy(dst.Pix[y*dst.Stride:y*dst.Stride+photoW*4], tileRows[y%5])
	}

	sw, sh := sheet.Bounds().Dx(), sheet.Bounds().Dy()
	toRect := [4][2]float64{
		{0, 0},
		{float64(sw - 1), 0},
		{float64(sw - 1), float64(sh - 1)},
		{0, float64(sh - 1)},
	}
	H, ok := solveHomography8(quad, toRect)
	if !ok {
		return dst
	}

	// Only evaluate homography inside the quad's tight bounding box.
	minX, maxX := photoW-1, 0
	minY, maxY := photoH-1, 0
	for _, pt := range quad {
		if ix := int(math.Floor(pt[0])); ix < minX {
			minX = ix
		}
		if ix := int(math.Ceil(pt[0])); ix > maxX {
			maxX = ix
		}
		if iy := int(math.Floor(pt[1])); iy < minY {
			minY = iy
		}
		if iy := int(math.Ceil(pt[1])); iy > maxY {
			maxY = iy
		}
	}
	if minX < 0 {
		minX = 0
	}
	if minY < 0 {
		minY = 0
	}
	if maxX >= photoW {
		maxX = photoW - 1
	}
	if maxY >= photoH {
		maxY = photoH - 1
	}

	maxU, maxV := float64(sw-1), float64(sh-1)
	sPix, sStride := sheet.Pix, sheet.Stride
	dPix, dStride := dst.Pix, dst.Stride
	for y := minY; y <= maxY; y++ {
		dRow := y * dStride
		fy := float64(y)
		h1y2 := H[1]*fy + H[2]
		h4y5 := H[4]*fy + H[5]
		h7y8 := H[7]*fy + H[8]
		for x := minX; x <= maxX; x++ {
			fx := float64(x)
			den := H[6]*fx + h7y8
			if den > -1e-9 && den < 1e-9 {
				continue
			}
			invDen := 1.0 / den
			u := (H[0]*fx + h1y2) * invDen
			v := (H[3]*fx + h4y5) * invDen
			if u < 0 || v < 0 || u > maxU || v > maxV {
				continue
			}
			x0 := int(u)
			y0 := int(v)
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			y1 := y0 + 1
			if y1 >= sh {
				y1 = sh - 1
			}
			wx := u - float64(x0)
			wy := v - float64(y0)
			w00 := (1 - wx) * (1 - wy)
			w10 := wx * (1 - wy)
			w01 := (1 - wx) * wy
			w11 := wx * wy
			o00 := y0*sStride + x0*4
			o10 := y0*sStride + x1*4
			o01 := y1*sStride + x0*4
			o11 := y1*sStride + x1*4
			do := dRow + x*4
			dPix[do+0] = uint8(float64(sPix[o00+0])*w00 + float64(sPix[o10+0])*w10 + float64(sPix[o01+0])*w01 + float64(sPix[o11+0])*w11 + 0.5)
			dPix[do+1] = uint8(float64(sPix[o00+1])*w00 + float64(sPix[o10+1])*w10 + float64(sPix[o01+1])*w01 + float64(sPix[o11+1])*w11 + 0.5)
			dPix[do+2] = uint8(float64(sPix[o00+2])*w00 + float64(sPix[o10+2])*w10 + float64(sPix[o01+2])*w01 + float64(sPix[o11+2])*w11 + 0.5)
			dPix[do+3] = 255
		}
	}
	return dst
}

func solveHomography8(from, to [4][2]float64) ([9]float64, bool) {
	var a [8][8]float64
	var b [8]float64
	for i := 0; i < 4; i++ {
		u, v := from[i][0], from[i][1]
		x, y := to[i][0], to[i][1]
		r0, r1 := 2*i, 2*i+1
		a[r0] = [8]float64{u, v, 1, 0, 0, 0, -x * u, -x * v}
		b[r0] = x
		a[r1] = [8]float64{0, 0, 0, u, v, 1, -y * u, -y * v}
		b[r1] = y
	}
	for col := 0; col < 8; col++ {
		piv := col
		best := math.Abs(a[col][col])
		for row := col + 1; row < 8; row++ {
			if val := math.Abs(a[row][col]); val > best {
				best = val
				piv = row
			}
		}
		if best < 1e-12 {
			return [9]float64{}, false
		}
		if piv != col {
			a[col], a[piv] = a[piv], a[col]
			b[col], b[piv] = b[piv], b[col]
		}
		d := a[col][col]
		for row := col + 1; row < 8; row++ {
			f := a[row][col] / d
			a[row][col] = 0
			for k := col + 1; k < 8; k++ {
				a[row][k] -= f * a[col][k]
			}
			b[row] -= f * b[col]
		}
	}
	var x [8]float64
	for row := 7; row >= 0; row-- {
		s := b[row]
		for k := row + 1; k < 8; k++ {
			s -= a[row][k] * x[k]
		}
		x[row] = s / a[row][row]
	}
	return [9]float64{x[0], x[1], x[2], x[3], x[4], x[5], x[6], x[7], 1}, true
}

func clampU8Int(v int) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func encodePlainJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// buildEXIFRotatedJPEG encodes img as a standard JPEG and injects an APP1 Exif
// segment carrying TIFF IFD Tag 274 (Orientation) and Tags 282/283/296 (DPI).
func buildEXIFRotatedJPEG(img image.Image, orientation uint16, dpi uint32) ([]byte, error) {
	raw, err := encodePlainJPEG(img, 88)
	if err != nil {
		return nil, err
	}
	if len(raw) < 2 || raw[0] != 0xFF || raw[1] != 0xD8 {
		return nil, fmt.Errorf("unexpected JPEG header")
	}

	// Build minimal big-endian TIFF header + 1 IFD with 4 tags:
	//   274 (Orientation, SHORT)
	//   282 (XResolution, RATIONAL)
	//   283 (YResolution, RATIONAL)
	//   296 (ResolutionUnit, SHORT = 2 inches)
	var tiff bytes.Buffer
	tiff.Write([]byte{'M', 'M', 0x00, 0x2A}) // Big-endian TIFF magic
	_ = binary.Write(&tiff, binary.BigEndian, uint32(8))
	const numEntries = 4
	_ = binary.Write(&tiff, binary.BigEndian, uint16(numEntries))

	// Offsets for out-of-line RATIONAL values (after 8-byte header + 2 + 4*12 + 4 = 62).
	const xResOff = uint32(8 + 2 + numEntries*12 + 4)
	const yResOff = xResOff + 8

	writeShortEntry := func(tag, val uint16) {
		_ = binary.Write(&tiff, binary.BigEndian, tag)
		_ = binary.Write(&tiff, binary.BigEndian, uint16(3)) // SHORT
		_ = binary.Write(&tiff, binary.BigEndian, uint32(1))
		_ = binary.Write(&tiff, binary.BigEndian, val)
		_ = binary.Write(&tiff, binary.BigEndian, uint16(0))
	}
	writeRatEntry := func(tag uint16, valOff uint32) {
		_ = binary.Write(&tiff, binary.BigEndian, tag)
		_ = binary.Write(&tiff, binary.BigEndian, uint16(5)) // RATIONAL
		_ = binary.Write(&tiff, binary.BigEndian, uint32(1))
		_ = binary.Write(&tiff, binary.BigEndian, valOff)
	}

	writeShortEntry(274, orientation)
	writeRatEntry(282, xResOff)
	writeRatEntry(283, yResOff)
	writeShortEntry(296, 2)                              // inches
	_ = binary.Write(&tiff, binary.BigEndian, uint32(0)) // next IFD = 0

	// XResolution and YResolution rationals (dpi / 1).
	_ = binary.Write(&tiff, binary.BigEndian, dpi)
	_ = binary.Write(&tiff, binary.BigEndian, uint32(1))
	_ = binary.Write(&tiff, binary.BigEndian, dpi)
	_ = binary.Write(&tiff, binary.BigEndian, uint32(1))

	payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var out bytes.Buffer
	out.Write([]byte{0xFF, 0xD8, 0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, uint16(len(payload)+2))
	out.Write(payload)
	out.Write(raw[2:])
	return out.Bytes(), nil
}

// --- Pure-Go Code 128B & QR Version 2-M Synthetic Renderers ---

var advCode128Patterns = [106][6]uint8{
	{2, 1, 2, 2, 2, 2}, {2, 2, 2, 1, 2, 2}, {2, 2, 2, 2, 2, 1}, {1, 2, 1, 2, 2, 3},
	{1, 2, 1, 3, 2, 2}, {1, 3, 1, 2, 2, 2}, {1, 2, 2, 2, 1, 3}, {1, 2, 2, 3, 1, 2},
	{1, 3, 2, 2, 1, 2}, {2, 2, 1, 2, 1, 3}, {2, 2, 1, 3, 1, 2}, {2, 3, 1, 2, 1, 2},
	{1, 1, 2, 2, 3, 2}, {1, 2, 2, 1, 3, 2}, {1, 2, 2, 2, 3, 1}, {1, 1, 3, 2, 2, 2},
	{1, 2, 3, 1, 2, 2}, {1, 2, 3, 2, 2, 1}, {2, 2, 3, 2, 1, 1}, {2, 2, 1, 1, 3, 2},
	{2, 2, 1, 2, 3, 1}, {2, 1, 3, 2, 1, 2}, {2, 2, 3, 1, 1, 2}, {3, 1, 2, 1, 3, 1},
	{3, 1, 1, 2, 2, 2}, {3, 2, 1, 1, 2, 2}, {3, 2, 1, 2, 2, 1}, {3, 1, 2, 2, 1, 2},
	{3, 2, 2, 1, 1, 2}, {3, 2, 2, 2, 1, 1}, {2, 1, 2, 1, 2, 3}, {2, 1, 2, 3, 2, 1},
	{2, 3, 2, 1, 2, 1}, {1, 1, 1, 3, 2, 3}, {1, 3, 1, 1, 2, 3}, {1, 3, 1, 3, 2, 1},
	{1, 1, 2, 3, 1, 3}, {1, 3, 2, 1, 1, 3}, {1, 3, 2, 3, 1, 1}, {2, 1, 1, 3, 1, 3},
	{2, 3, 1, 1, 1, 3}, {2, 3, 1, 3, 1, 1}, {1, 1, 2, 1, 3, 3}, {1, 1, 2, 3, 3, 1},
	{1, 3, 2, 1, 3, 1}, {1, 1, 3, 1, 2, 3}, {1, 1, 3, 3, 2, 1}, {1, 3, 3, 1, 2, 1},
	{3, 1, 3, 1, 2, 1}, {2, 1, 1, 3, 3, 1}, {2, 3, 1, 1, 3, 1}, {2, 1, 3, 1, 1, 3},
	{2, 1, 3, 3, 1, 1}, {2, 1, 3, 1, 3, 1}, {3, 1, 1, 1, 2, 3}, {3, 1, 1, 3, 2, 1},
	{3, 3, 1, 1, 2, 1}, {3, 1, 2, 1, 1, 3}, {3, 1, 2, 3, 1, 1}, {3, 3, 2, 1, 1, 1},
	{3, 1, 4, 1, 1, 1}, {2, 2, 1, 4, 1, 1}, {4, 3, 1, 1, 1, 1}, {1, 1, 1, 2, 2, 4},
	{1, 1, 1, 4, 2, 2}, {1, 2, 1, 1, 2, 4}, {1, 2, 1, 4, 2, 1}, {1, 4, 1, 1, 2, 2},
	{1, 4, 1, 2, 2, 1}, {1, 1, 2, 2, 1, 4}, {1, 1, 2, 4, 1, 2}, {1, 2, 2, 1, 1, 4},
	{1, 2, 2, 4, 1, 1}, {1, 4, 2, 1, 1, 2}, {1, 4, 2, 2, 1, 1}, {2, 4, 1, 2, 1, 1},
	{2, 2, 1, 1, 1, 4}, {4, 1, 3, 1, 1, 1}, {2, 4, 1, 1, 1, 2}, {1, 3, 4, 1, 1, 1},
	{1, 1, 1, 2, 4, 2}, {1, 2, 1, 1, 4, 2}, {1, 2, 1, 2, 4, 1}, {1, 1, 4, 2, 1, 2},
	{1, 2, 4, 1, 1, 2}, {1, 2, 4, 2, 1, 1}, {4, 1, 1, 2, 1, 2}, {4, 2, 1, 1, 1, 2},
	{4, 2, 1, 2, 1, 1}, {2, 1, 2, 1, 4, 1}, {2, 1, 4, 1, 2, 1}, {4, 1, 2, 1, 2, 1},
	{1, 1, 1, 1, 4, 3}, {1, 1, 1, 3, 4, 1}, {1, 3, 1, 1, 4, 1}, {1, 1, 4, 1, 1, 3},
	{1, 1, 4, 3, 1, 1}, {4, 1, 1, 1, 1, 3}, {4, 1, 1, 3, 1, 1}, {1, 1, 3, 1, 4, 1},
	{1, 1, 4, 1, 3, 1}, {3, 1, 1, 1, 4, 1}, {4, 1, 1, 1, 3, 1},
	{2, 1, 1, 4, 1, 2}, // 103: Start A
	{2, 1, 1, 2, 1, 4}, // 104: Start B
	{2, 1, 1, 2, 3, 2}, // 105: Start C
}

var advCode128Stop = [7]uint8{2, 3, 3, 1, 1, 1, 2}

func fillBlackBox(img *image.NRGBA, x0, y0, w, h int) {
	b := img.Bounds()
	x1, y1 := x0+w, y0+h
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > b.Dx() {
		x1 = b.Dx()
	}
	if y1 > b.Dy() {
		y1 = b.Dy()
	}
	if x0 >= x1 || y0 >= y1 {
		return
	}
	pix := img.Pix
	stride := img.Stride
	for y := y0; y < y1; y++ {
		off := y*stride + x0*4
		for x := x0; x < x1; x++ {
			pix[off+0] = 0
			pix[off+1] = 0
			pix[off+2] = 0
			pix[off+3] = 255
			off += 4
		}
	}
}

func drawCode128B(img *image.NRGBA, value string, xStart, yStart, modW, barH int) {
	const startB = 104
	sum := startB
	syms := make([]int, 0, len(value)+2)
	syms = append(syms, startB)
	for i := 0; i < len(value); i++ {
		c := int(value[i]) - 32
		if c < 0 || c > 95 {
			c = 0
		}
		syms = append(syms, c)
		sum += (i + 1) * c
	}
	syms = append(syms, sum%103)

	x := xStart
	for _, s := range syms {
		pat := advCode128Patterns[s]
		for i, w := range pat {
			pw := int(w) * modW
			if i%2 == 0 {
				fillBlackBox(img, x, yStart, pw, barH)
			}
			x += pw
		}
	}
	for i, w := range advCode128Stop {
		pw := int(w) * modW
		if i%2 == 0 {
			fillBlackBox(img, x, yStart, pw, barH)
		}
		x += pw
	}
}

// encodeQRVersion2M encodes up to 26 bytes into a spec-compliant 25x25 QR
// Version 2, ECC Level M matrix (1 RS block: 28 data + 16 EC codewords, mask 0).
func encodeQRVersion2M(payload string) ([]uint8, int) {
	const (
		dim        = 25
		dataCWLen  = 28
		ecCWLen    = 16
		formatInfo = uint16(0x5412) // EC=M (00), Mask=0 (000) -> BCH(0) ^ 0x5412 = 0x5412
	)
	var bits []uint8
	put := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, uint8((val>>uint(i))&1))
		}
	}
	// Byte mode (0100), 8-bit length, payload bytes.
	put(4, 4)
	put(len(payload), 8)
	for i := 0; i < len(payload); i++ {
		put(int(payload[i]), 8)
	}
	rem := dataCWLen*8 - len(bits)
	if rem > 4 {
		rem = 4
	}
	if rem > 0 {
		put(0, rem)
	}
	for len(bits)%8 != 0 {
		bits = append(bits, 0)
	}
	dataCW := make([]byte, 0, dataCWLen)
	for i := 0; i < len(bits) && len(dataCW) < dataCWLen; i += 8 {
		var b byte
		for k := 0; k < 8; k++ {
			b = (b << 1) | bits[i+k]
		}
		dataCW = append(dataCW, b)
	}
	pad := [2]byte{0xEC, 0x11}
	for i := 0; len(dataCW) < dataCWLen; i++ {
		dataCW = append(dataCW, pad[i&1])
	}

	// Reed-Solomon GF(256) (poly 0x11D).
	var gfExp [512]uint8
	var gfLog [256]uint8
	v := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = uint8(v)
		gfLog[v] = uint8(i)
		v <<= 1
		if v&0x100 != 0 {
			v ^= 0x11D
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
	gfMul := func(a, b uint8) uint8 {
		if a == 0 || b == 0 {
			return 0
		}
		return gfExp[int(gfLog[a])+int(gfLog[b])]
	}

	gen := []uint8{1}
	for i := 0; i < ecCWLen; i++ {
		next := make([]uint8, len(gen)+1)
		root := gfExp[i]
		for j := range gen {
			next[j] ^= gen[j]
			next[j+1] ^= gfMul(gen[j], root)
		}
		gen = next
	}
	ec := make([]byte, ecCWLen)
	for _, b := range dataCW {
		factor := b ^ ec[0]
		copy(ec, ec[1:])
		ec[ecCWLen-1] = 0
		if factor != 0 {
			for j := 0; j < ecCWLen; j++ {
				ec[j] ^= gfMul(gen[j+1], factor)
			}
		}
	}
	codewords := append(dataCW, ec...)

	grid := make([]uint8, dim*dim)
	isFunc := make([]bool, dim*dim)
	setFunc := func(r, c int, val uint8) {
		if r >= 0 && r < dim && c >= 0 && c < dim {
			grid[r*dim+c] = val
			isFunc[r*dim+c] = true
		}
	}

	drawFinder := func(r0, c0 int) {
		for dr := -1; dr <= 7; dr++ {
			for dc := -1; dc <= 7; dc++ {
				var val uint8
				if dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6 &&
					(dr == 0 || dr == 6 || dc == 0 || dc == 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4)) {
					val = 1
				}
				setFunc(r0+dr, c0+dc, val)
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(0, dim-7)
	drawFinder(dim-7, 0)

	// Timing patterns.
	for i := 8; i < dim-8; i++ {
		val := uint8((i + 1) & 1)
		setFunc(6, i, val)
		setFunc(i, 6, val)
	}
	// Version 2 alignment pattern centered at (18, 18).
	const ac = dim - 7
	for dr := -2; dr <= 2; dr++ {
		for dc := -2; dc <= 2; dc++ {
			var val uint8
			if dr == -2 || dr == 2 || dc == -2 || dc == 2 || (dr == 0 && dc == 0) {
				val = 1
			}
			setFunc(ac+dr, ac+dc, val)
		}
	}
	// Dark module.
	setFunc(dim-8, 8, 1)

	// Format info (both copies).
	coords1 := [15][2]int{
		{8, 0}, {8, 1}, {8, 2}, {8, 3}, {8, 4}, {8, 5}, {8, 7}, {8, 8},
		{7, 8}, {5, 8}, {4, 8}, {3, 8}, {2, 8}, {1, 8}, {0, 8},
	}
	for i, rc := range coords1 {
		setFunc(rc[0], rc[1], uint8((formatInfo>>uint(14-i))&1))
	}
	for i := 0; i < 7; i++ {
		setFunc(dim-1-i, 8, uint8((formatInfo>>uint(14-i))&1))
	}
	for i := 0; i < 8; i++ {
		setFunc(8, dim-8+i, uint8((formatInfo>>uint(7-i))&1))
	}

	// Zigzag data placement with mask 0 ((r+c)%2 == 0).
	bitIdx := 0
	totalBits := len(codewords) * 8
	upward := true
	for col := dim - 1; col >= 0; col -= 2 {
		if col == 6 {
			col = 5
		}
		for step := 0; step < dim; step++ {
			r := step
			if upward {
				r = dim - 1 - step
			}
			for dc := 0; dc < 2; dc++ {
				c := col - dc
				if c < 0 || isFunc[r*dim+c] {
					continue
				}
				var bit uint8
				if bitIdx < totalBits {
					bit = (codewords[bitIdx>>3] >> uint(7-(bitIdx&7))) & 1
					bitIdx++
				}
				if (r+c)%2 == 0 {
					bit ^= 1
				}
				grid[r*dim+c] = bit
			}
		}
		upward = !upward
	}
	return grid, dim
}

func drawQRMatrix(img *image.NRGBA, grid []uint8, dim, x0, y0, modSize int) {
	for r := 0; r < dim; r++ {
		for c := 0; c < dim; c++ {
			if grid[r*dim+c] == 1 {
				fillBlackBox(img, x0+c*modSize, y0+r*modSize, modSize, modSize)
			}
		}
	}
}
