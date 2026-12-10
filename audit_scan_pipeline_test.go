package gopdf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type auditMockOCR struct {
	fn func(img image.Image) (OCRPageLayout, error)
}

func (m *auditMockOCR) Recognize(img image.Image) ([]OCRWord, error) {
	lay, err := m.RecognizeLayout(img)
	if err != nil {
		return nil, err
	}
	out := make([]OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

func (m *auditMockOCR) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	if m.fn != nil {
		return m.fn(img)
	}
	return OCRPageLayout{}, nil
}

type auditCtxOnlyOCR struct {
	ctxCalled bool
	rawCalled bool
	retErr    error
}

func (e *auditCtxOnlyOCR) Recognize(img image.Image) ([]OCRWord, error) {
	e.rawCalled = true
	return []OCRWord{{Text: "RAW", X: 1, Y: 1, W: 10, H: 10, Confidence: 0.9}}, nil
}

func (e *auditCtxOnlyOCR) RecognizeLayoutContext(ctx context.Context, img image.Image) (OCRPageLayout, error) {
	e.ctxCalled = true
	if e.retErr != nil {
		return OCRPageLayout{}, e.retErr
	}
	return OCRPageLayout{
		Words: []OCRLayoutWord{{OCRWord: OCRWord{Text: "CTX_OK", X: 1, Y: 1, W: 10, H: 10, Confidence: 0.95}}},
	}, nil
}

// ============================================================================
// Item 1: SplitScannedBytesContext Finalization & Windows Reserved Filenames
// ============================================================================

func TestAuditSplitPipelineFinalizationAndReservedFilenames(t *testing.T) {
	// 1. Windows reserved device names must be prefixed with "part_".
	reserved := []string{
		"CON", "con", "Prn", "AUX", "nul",
		"COM1", "com5", "COM9", "LPT1", "lpt4", "LPT9",
	}
	for _, name := range reserved {
		used := make(map[string]int)
		got := buildSafeSplitPartFilename(0, name, "", used)
		if !strings.HasPrefix(strings.ToLower(got), "part_") {
			t.Errorf("buildSafeSplitPartFilename(%q) = %q, want part_ prefix", name, got)
		}
		if !strings.HasSuffix(got, ".pdf") {
			t.Errorf("buildSafeSplitPartFilename(%q) = %q, want .pdf suffix", name, got)
		}
		// Duplicate reserved name must increment cleanly without colliding.
		got2 := buildSafeSplitPartFilename(1, name, "", used)
		if got2 == got || !strings.HasPrefix(strings.ToLower(got2), "part_") {
			t.Errorf("second buildSafeSplitPartFilename(%q) = %q (first %q)", name, got2, got)
		}
	}
	// Non-reserved names remain unprefixed.
	if got := buildSafeSplitPartFilename(0, "INV-2026", "", map[string]int{}); got != "INV-2026.pdf" {
		t.Errorf("buildSafeSplitPartFilename(INV-2026) = %q, want INV-2026.pdf", got)
	}

	// 2. SplitScannedBytesContext must run full finalizeConvertedPDFBytes:
	//    Encryption, Pseudonymization, Linearization, Searchable raster PII scrub,
	//    and full report scrubbing.
	scanImg := makeSimpleScannedTestImage(600, 800, false)
	// Clear the SSN band to white paper and draw crisp dark glyph stripes for
	// both words so OCR ink validation passes and raster scrubbing is verifiable.
	drawFilledRect(scanImg, 15, 95, 270, 145, color.NRGBA{255, 255, 255, 255})
	drawFakeGlyphStripes(scanImg, 20, 100, 35, 36, color.NRGBA{15, 15, 15, 255})
	drawFakeGlyphStripes(scanImg, 65, 100, 190, 36, color.NRGBA{15, 15, 15, 255})

	// Build a 3-page PDF: [scanned p0, blank separator p1, scanned p2].
	srcDoc := New()
	p0Img, err := srcDoc.AddImage(scanImg)
	if err != nil {
		t.Fatal(err)
	}
	p0 := srcDoc.AddPageSize(Letter)
	p0.DrawImage(p0Img, 0, 0, Letter.W, Letter.H)
	_ = srcDoc.AddPageSize(Letter) // blank separator
	p2 := srcDoc.AddPageSize(Letter)
	p2.DrawImage(p0Img, 0, 0, Letter.W, Letter.H)
	srcBytes := docBytes(t, srcDoc)

	ocr := &auditMockOCR{fn: func(img image.Image) (OCRPageLayout, error) {
		b := img.Bounds()
		sx := float64(b.Dx()) / 600.0
		sy := float64(b.Dy()) / 800.0
		return OCRPageLayout{
			Words: []OCRLayoutWord{
				{OCRWord: OCRWord{Text: "SSN:", X: int(math.Round(20 * sx)), Y: int(math.Round(100 * sy)), W: int(math.Round(35 * sx)), H: int(math.Round(36 * sy)), Confidence: 0.95}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
				{OCRWord: OCRWord{Text: "123-45-6789", X: int(math.Round(65 * sx)), Y: int(math.Round(100 * sy)), W: int(math.Round(190 * sx)), H: int(math.Round(36 * sy)), Confidence: 0.95}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
			},
		}, nil
	}}

	// Test A: Encryption + Pseudonymization + Searchable mode raster scrubbing.
	parts, err := SplitScannedBytesContext(context.Background(), srcBytes, ScanConvertOptions{
		OCR:                 ocr,
		Mode:                ConvertSearchable,
		NoAutoRotate:        true,
		NoDeskew:            true,
		NoVerticalMargins:   true,
		NoEmbedFonts:        true,
		EmbedStructuredData: true,
		PseudonymizePII: &PIIPseudonymizeOptions{
			BuiltinTypes: []string{"ssn"},
		},
		OutputEncryption: &ScanEncryptionOptions{
			UserPassword:  "secret-user",
			OwnerPassword: "secret-owner",
			Method:        AES128,
		},
	}, SplitDocumentOptions{
		SplitOnBlank: true,
		OutputPrefix: "doc",
	})
	if err != nil {
		t.Fatalf("SplitScannedBytesContext (encrypt+pseudo): %v", err)
	}
	if len(parts) != 2 {
		t.Fatalf("got %d split parts, want 2", len(parts))
	}
	for i, pt := range parts {
		if !pt.Report.Encrypted {
			t.Errorf("part %d: Report.Encrypted = false, want true", i)
		}
		if pt.Report.PseudonymCount == 0 || len(pt.Report.PseudonymMap) == 0 {
			t.Errorf("part %d: expected pseudonymization to run, got count=%d map=%v", i, pt.Report.PseudonymCount, pt.Report.PseudonymMap)
		}
		// Without password, opening must fail.
		if _, oerr := NewReader(pt.PDFBytes); oerr == nil {
			t.Errorf("part %d: expected encrypted PDF to reject empty password", i)
		}
		rEnc, oerr := NewReaderPassword(pt.PDFBytes, "secret-user")
		if oerr != nil {
			t.Fatalf("part %d: NewReaderPassword failed: %v", i, oerr)
		}
		txt, terr := rEnc.PageText(0)
		if terr != nil {
			t.Fatalf("part %d: PageText: %v", i, terr)
		}
		if strings.Contains(txt, "123-45-6789") {
			t.Errorf("part %d: raw SSN survived in text: %q", i, txt)
		}
		if !strings.Contains(txt, "[SSN_1]") {
			t.Errorf("part %d: expected [SSN_1] pseudonym in text, got: %q", i, txt)
		}
		// Verify raster pixels underneath SSN were scrubbed white in Searchable mode.
		imgs, ierr := rEnc.PageImages(0)
		if ierr != nil || len(imgs) == 0 {
			t.Fatalf("part %d: PageImages failed: %v", i, ierr)
		}
		dec, derr := imgs[0].Decode()
		if derr != nil {
			t.Fatalf("part %d: Decode image: %v", i, derr)
		}
		// Verify raster pixels underneath SSN glyph stripes were scrubbed white.
		for sx := 68; sx < 245; sx += 12 {
			c := color.NRGBAModel.Convert(dec.At(sx, 118)).(color.NRGBA)
			if c.R < 200 || c.G < 200 || c.B < 200 {
				t.Errorf("part %d: expected Searchable raster pixel (%d,118) under pseudonymized SSN to be scrubbed white, got %+v", i, sx, c)
				break
			}
		}
	}

	// Test B: Linearization + Searchable RedactPII raster scrubbing.
	partsLin, err := SplitScannedBytesContext(context.Background(), srcBytes, ScanConvertOptions{
		OCR:               ocr,
		Mode:              ConvertSearchable,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
		Linearize:         true,
		RedactPII: &PIIRedactOptions{
			BuiltinTypes: []string{"ssn"},
		},
	}, SplitDocumentOptions{
		SplitOnBlank: true,
	})
	if err != nil {
		t.Fatalf("SplitScannedBytesContext (linearize+redact): %v", err)
	}
	if len(partsLin) != 2 {
		t.Fatalf("got %d linearized split parts, want 2", len(partsLin))
	}
	for i, pt := range partsLin {
		if !pt.Report.Linearized {
			t.Errorf("part %d: Report.Linearized = false, want true", i)
		}
		if pt.Report.PIIRedactions == 0 {
			t.Errorf("part %d: expected PIIRedactions > 0", i)
		}
	}
}

// ============================================================================
// Item 2a: Hybrid + MRC Silent Loss & Fallback to ImportPage
// ============================================================================

func TestAuditHybridMRCAndFallbackNoDigitalLoss(t *testing.T) {
	// Build a hybrid page: full-page brochure scan + visible born-digital header text.
	brochure := buildSyntheticBrochureImage(420, 480)
	srcDoc := New()
	im, err := srcDoc.AddImage(brochure)
	if err != nil {
		t.Fatal(err)
	}
	p := srcDoc.AddPageSize(A4)
	p.DrawImage(im, 0, 0, A4.W, A4.H)
	p.SetFont(HelveticaBold, 14)
	p.Text(40, 36, "BORN DIGITAL HEADER TEXT PRESERVED")
	srcBytes := docBytes(t, srcDoc)

	r := NewReaderOrFail(t, srcBytes)
	info := classifyPage(r, 0)
	if info.kind != PageHybrid {
		t.Fatalf("expected PageHybrid, got %s", info.kind)
	}

	ocr := &auditMockOCR{fn: func(img image.Image) (OCRPageLayout, error) {
		return OCRPageLayout{
			Words: []OCRLayoutWord{
				{OCRWord: OCRWord{Text: "ScannedBody", X: 60, Y: 200, W: 140, H: 24, Confidence: 0.95}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			},
		}, nil
	}}

	// 1. With MRC: true, hybridCandidate must be disabled so the full composite
	//    (including born-digital header text) is rendered and never silently lost!
	outBytes, rep, err := ConvertScannedBytesContext(context.Background(), srcBytes, ScanConvertOptions{
		OCR:               ocr,
		Mode:              ConvertSearchable,
		MRC:               true,
		JBIG2:             true,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(Hybrid+MRC): %v", err)
	}
	if rep.Pages[0].HybridPreserved {
		t.Errorf("expected HybridPreserved=false when MRC=true so full composite is encoded")
	}
	if !rep.Pages[0].MRCApplied {
		t.Errorf("expected MRCApplied=true on brochure hybrid page")
	}
	rOut := NewReaderOrFail(t, outBytes)
	rendered, err := rOut.RenderPage(0, RenderOpts{DPI: 72, IncludeText: true, IncludeVector: true, IncludeRasterImages: true})
	if err != nil {
		t.Fatalf("RenderPage(Hybrid+MRC): %v", err)
	}
	// Check that non-white ink exists in the header strip where the born-digital text sits (y ~ 24..40pt at 72 DPI).
	headerInk := 0
	for y := 20; y <= 44; y++ {
		for x := 38; x <= 320; x++ {
			c := color.NRGBAModel.Convert(rendered.At(x, y)).(color.NRGBA)
			if rgbLuminance(c.R, c.G, c.B) < 200 {
				headerInk++
			}
		}
	}
	if headerInk < 30 {
		t.Errorf("expected born-digital header ink to be preserved under MRC, got only %d dark pixels", headerInk)
	}

	// 2. Fallback test: if res.useHybridPreserve is true but backdropRef is nil
	//    (causing emitHybridPreservedPageWithImage to fail/return !ok),
	//    assembleConvertedDocument must fall back cleanly to ImportPage so
	//    born-digital text survives verbatim rather than emitting a blank/stripped page.
	doc := New()
	fm := newScanFontManager(doc, false, nil)
	res := convertedPageData{
		index:             0,
		info:              info,
		useHybridPreserve: true,
		backdropRef:       nil, // forces hybrid preservation fallback!
		pageW:             info.pageW,
		pageH:             info.pageH,
		report:            PageConvertReport{Page: 0, Kind: PageHybrid},
	}
	asmRep, err := assembleConvertedDocument(context.Background(), doc, r, fm, []convertedPageData{res}, []int{0}, []int{0}, 0, nil, ScanConvertOptions{
		Mode:         ConvertEditable,
		NoEmbedFonts: true,
	})
	if err != nil {
		t.Fatalf("assembleConvertedDocument fallback: %v", err)
	}
	if !asmRep.Pages[0].PreservedDigital || !asmRep.Pages[0].FallbackPreserved {
		t.Errorf("expected fallback ImportPage flags (PreservedDigital=true, FallbackPreserved=true), got %+v", asmRep.Pages[0])
	}
	fbReader := NewReaderOrFail(t, docBytes(t, doc))
	fbText, err := fbReader.PageText(0)
	if err != nil {
		t.Fatalf("fallback PageText: %v", err)
	}
	if !strings.Contains(fbText, "BORN DIGITAL HEADER TEXT PRESERVED") {
		t.Errorf("fallback ImportPage lost born-digital text, got %q", fbText)
	}
}

// ============================================================================
// Item 2b: Standalone opts.JBIG2 (without MRC) Emits /JBIG2Decode
// ============================================================================

func TestAuditStandaloneJBIG2BitonalEncoding(t *testing.T) {
	// Create a crisp pure black-and-white 1-bit-friendly scan.
	img := makeBlankPaperCanvas(400, 520, color.NRGBA{255, 255, 255, 255})
	drawFilledRect(img, 40, 40, 360, 48, color.NRGBA{0, 0, 0, 255})
	drawFilledRect(img, 40, 100, 220, 124, color.NRGBA{0, 0, 0, 255})

	mask, mw, mh := packBitonalMaskNRGBA(img, 128)
	if mw != 400 || mh != 520 || len(mask) != mw*mh {
		t.Fatalf("packBitonalMaskNRGBA returned (%d bytes, %dx%d), want %d bytes (1 byte/px)", len(mask), mw, mh, 400*520)
	}
	if mask[44*mw+50] != 1 || mask[10*mw+10] != 0 {
		t.Errorf("packBitonalMaskNRGBA polarity mismatch: ink=%d paper=%d", mask[44*mw+50], mask[10*mw+10])
	}

	pdfIn := wrapImagesInPDF(t, []*image.NRGBA{img}, PageSize{W: 200, H: 260})
	ocr := &auditMockOCR{fn: func(im image.Image) (OCRPageLayout, error) {
		return OCRPageLayout{
			Words: []OCRLayoutWord{
				{OCRWord: OCRWord{Text: "BITONAL", X: 40, Y: 100, W: 180, H: 24, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			},
		}, nil
	}}

	outBytes, rep, err := ConvertScannedBytesContext(context.Background(), pdfIn, ScanConvertOptions{
		OCR:               ocr,
		Mode:              ConvertSearchable,
		JBIG2:             true,
		MRC:               false,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(standalone JBIG2): %v", err)
	}
	if !rep.Pages[0].JBIG2Applied {
		t.Fatalf("expected JBIG2Applied=true for standalone opts.JBIG2, got report=%+v", rep.Pages[0])
	}
	rOut := NewReaderOrFail(t, outBytes)
	imgs, err := rOut.PageImages(0)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("PageImages: len=%d err=%v", len(imgs), err)
	}
	if imgs[0].Filter != "JBIG2Decode" {
		t.Errorf("image Filter = %q, want JBIG2Decode", imgs[0].Filter)
	}
	dec, err := imgs[0].Decode()
	if err != nil {
		t.Fatalf("decoding standalone JBIG2 image: %v", err)
	}
	inkPx := color.GrayModel.Convert(dec.At(50, 44)).(color.Gray)
	paperPx := color.GrayModel.Convert(dec.At(10, 10)).(color.Gray)
	if inkPx.Y >= 128 || paperPx.Y < 128 {
		t.Errorf("standalone JBIG2 decoded pixels wrong: ink=%d paper=%d", inkPx.Y, paperPx.Y)
	}
}

// ============================================================================
// Item 2c: Checkpoint Rebuild Figures Preservation & Deferred Cleanup
// ============================================================================

func TestAuditCheckpointRebuildFiguresAndDeferredCleanup(t *testing.T) {
	// Build a scan with a bright colored graphic logo (extracted as a figure in ConvertRebuild)
	// plus text lines.
	makeFigPage := func(pageNum int) *image.NRGBA {
		img := makeBlankPaperCanvas(600, 800, color.NRGBA{255, 255, 255, 255})
		// Bright colored graphic figure at top-left (high chroma, lum > 130 so
		// it is extracted as a visual figure without triggering dark-banner OCR).
		drawFilledRect(img, 50, 50, 210, 170, color.NRGBA{235, 130, 35, 255})
		drawFilledRect(img, 90, 80, 170, 140, color.NRGBA{75, 195, 110, 255})
		// Dark text glyph stripes below figure.
		drawFakeGlyphStripes(img, 50, 250, 190, 30, color.NRGBA{15, 15, 15, 255})
		if pageNum == 1 {
			// Distinct dark ink marker in bottom-right corner so mock OCR knows page 1.
			drawFilledRect(img, 550, 750, 585, 785, color.NRGBA{10, 10, 10, 255})
		}
		return img
	}
	pdfIn := wrapImagesInPDF(t, []*image.NRGBA{makeFigPage(0), makeFigPage(1)}, A4)
	chkDir := t.TempDir()

	// Run 1: cancel on page 2 after page 1 checkpoints in ConvertRebuild mode.
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	makeLayout := func(im image.Image) OCRPageLayout {
		b := im.Bounds()
		sx := float64(b.Dx()) / 600.0
		sy := float64(b.Dy()) / 800.0
		return OCRPageLayout{
			Words: []OCRLayoutWord{
				{OCRWord: OCRWord{Text: "REBUILD", X: int(math.Round(50 * sx)), Y: int(math.Round(250 * sy)), W: int(math.Round(190 * sx)), H: int(math.Round(30 * sy)), Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			},
		}
	}
	ocr1 := &auditMockOCR{fn: func(im image.Image) (OCRPageLayout, error) {
		b := im.Bounds()
		mx := b.Min.X + int(math.Round(568.0*float64(b.Dx())/600.0))
		my := b.Min.Y + int(math.Round(768.0*float64(b.Dy())/800.0))
		c := color.NRGBAModel.Convert(im.At(mx, my)).(color.NRGBA)
		if c.R < 100 && c.G < 100 && c.B < 100 {
			cancel1()
			return OCRPageLayout{}, context.Canceled
		}
		return makeLayout(im), nil
	}}

	opts := ScanConvertOptions{
		OCR:               ocr1,
		Mode:              ConvertRebuild,
		BatchSize:         1,
		Workers:           1,
		CheckpointDir:     chkDir,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	}
	_, _, err := ConvertScannedBytesContext(ctx1, pdfIn, opts)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run 1 expected context.Canceled, got %v", err)
	}

	// Load checkpoint directly and verify figures still have non-nil decoded images!
	rIn := NewReaderOrFail(t, pdfIn)
	chkInspect, err := newScanCheckpointer(chkDir, rIn, []int{0, 1}, opts.normalized())
	if err != nil {
		t.Fatalf("newScanCheckpointer: %v", err)
	}
	loaded, ok := chkInspect.load(0)
	if !ok || len(loaded) != 1 {
		t.Fatalf("expected checkpointed page 0, got len=%d ok=%v", len(loaded), ok)
	}
	if len(loaded[0].figures) == 0 {
		t.Fatalf("expected >= 1 figure extracted on ConvertRebuild page 0")
	}
	for i, fg := range loaded[0].figures {
		if fg.img == nil || fg.img.Bounds().Dx() <= 0 {
			t.Fatalf("checkpoint figure[%d].img was nil/empty after ConvertRebuild save!", i)
		}
	}

	// Run 2: resume to file where finalizeConvertedPDFToFile fails (invalid output dir)
	// -> checkpoint MUST NOT be cleaned up!
	inPath := filepath.Join(t.TempDir(), "in.pdf")
	if err := os.WriteFile(inPath, pdfIn, 0o644); err != nil {
		t.Fatal(err)
	}
	badOutPath := filepath.Join(t.TempDir(), "nonexistent-subdir", "out.pdf")
	ocr2 := &auditMockOCR{fn: func(im image.Image) (OCRPageLayout, error) {
		return makeLayout(im), nil
	}}
	opts2 := opts
	opts2.OCR = ocr2
	if _, err := ConvertScannedFileContext(context.Background(), inPath, badOutPath, opts2); err == nil {
		t.Fatal("expected error writing to nonexistent output dir")
	}
	if _, statErr := os.Stat(chkInspect.pagePath(0)); statErr != nil {
		t.Errorf("checkpoint was prematurely deleted even though finalizeConvertedPDFToFile failed: %v", statErr)
	}

	// Run 3: succeed to valid outPath -> figures restored on page 1 AND checkpoint cleaned up!
	goodOutPath := filepath.Join(t.TempDir(), "out.pdf")
	rep3, err := ConvertScannedFileContext(context.Background(), inPath, goodOutPath, opts2)
	if err != nil {
		t.Fatalf("resumed ConvertScannedFileContext failed: %v", err)
	}
	if rep3.TotalPages != 2 {
		t.Fatalf("TotalPages = %d, want 2", rep3.TotalPages)
	}
	rFinal, err := Open(goodOutPath)
	if err != nil {
		t.Fatalf("Open(goodOutPath): %v", err)
	}
	p0Imgs, err := rFinal.PageImages(0)
	if err != nil || len(p0Imgs) == 0 {
		t.Errorf("resumed ConvertRebuild page 0 lost its figure image! imgs=%d err=%v", len(p0Imgs), err)
	}
	if _, statErr := os.Stat(chkInspect.dir); !os.IsNotExist(statErr) {
		t.Errorf("expected checkpoint dir %s to be cleaned up after success", chkInspect.dir)
	}

	// Run 4: verify chk.save errors are surfaced (never silently swallowed).
	blockedDir := t.TempDir()
	chkErrProbe, err := newScanCheckpointer(blockedDir, rIn, []int{0, 1}, opts2.normalized())
	if err != nil {
		t.Fatalf("newScanCheckpointer(blockedDir): %v", err)
	}
	// Replace page 0 checkpoint path with a non-empty directory so os.Rename fails.
	if err := os.MkdirAll(filepath.Join(chkErrProbe.pagePath(0), "blocker"), 0o700); err != nil {
		t.Fatal(err)
	}
	optsBlocked := opts2
	optsBlocked.CheckpointDir = blockedDir
	if _, _, berr := ConvertScannedBytesContext(context.Background(), pdfIn, optsBlocked); berr == nil {
		t.Errorf("expected ConvertScannedBytesContext to surface chk.save error when target path is blocked")
	}
}

// ============================================================================
// Item 2d: Pseudonymization Scrubbing (MergedTables, Caption Label, Multi-Word)
// ============================================================================

func TestAuditPseudonymizeReportFullScrubbing(t *testing.T) {
	rep := &ScanConvertReport{
		TotalPages: 1,
		Pages: []PageConvertReport{
			{
				Page: 0,
				Captions: []ConvertedCaption{
					{Label: "Table 1 (123-45-6789)", Text: "Owner alice@example.com"},
				},
				Words: []ConvertedWord{
					{Text: "IBAN:", X: 10, Y: 100, W: 30, H: 12},
					{Text: "DE89", X: 45, Y: 100, W: 28, H: 12},
					{Text: "3704", X: 78, Y: 100, W: 28, H: 12},
					{Text: "0044", X: 111, Y: 100, W: 28, H: 12},
					{Text: "0532", X: 144, Y: 100, W: 28, H: 12},
					{Text: "0130", X: 177, Y: 100, W: 28, H: 12},
					{Text: "00", X: 210, Y: 100, W: 16, H: 12},
					{Text: "OK", X: 235, Y: 100, W: 18, H: 12},
				},
			},
		},
		MergedTables: []MergedTable{
			{
				StartPage: 0,
				EndPage:   1,
				Rows: [][]string{
					{"Account", "DE89 3704 0044 0532 0130 00"},
					{"Email", "alice@example.com"},
				},
			},
		},
	}

	tokMap := map[string]string{
		"[SSN_1]":   "123-45-6789",
		"[EMAIL_1]": "alice@example.com",
		"[IBAN_1]":  "DE89 3704 0044 0532 0130 00",
	}
	replacePseudonymsInReport(rep, tokMap)

	// Captions[0].Label and Text must both be scrubbed.
	if strings.Contains(rep.Pages[0].Captions[0].Label, "123-45-6789") ||
		!strings.Contains(rep.Pages[0].Captions[0].Label, "[SSN_1]") {
		t.Errorf("Captions[0].Label not pseudonymized: %q", rep.Pages[0].Captions[0].Label)
	}
	// MergedTables must be scrubbed.
	if rep.MergedTables[0].Rows[0][1] != "[IBAN_1]" || rep.MergedTables[0].Rows[1][1] != "[EMAIL_1]" {
		t.Errorf("MergedTables not pseudonymized: %+v", rep.MergedTables[0].Rows)
	}
	// Multi-word IBAN across Words[1..6] must be completely replaced while keeping Words[0]="IBAN:" and Words[7]="OK".
	words := rep.Pages[0].Words
	if words[0].Text != "IBAN:" || words[7].Text != "OK" {
		t.Errorf("adjacent non-PII words modified: words[0]=%q words[7]=%q", words[0].Text, words[7].Text)
	}
	for k := 1; k <= 6; k++ {
		if words[k].Text != "[IBAN_1]" {
			t.Errorf("Words[%d].Text = %q, want [IBAN_1]", k, words[k].Text)
		}
	}

	// Verify scrubSearchablePDFImageAreas and reattachScrubbedReportJSON surface
	// errors on invalid PDFs instead of swallowing them.
	if _, err := scrubSearchablePDFImageAreas([]byte("not-a-pdf"), []piiPageArea{{page: 0, x: 1, y: 1, w: 10, h: 10}}, White); err == nil {
		t.Error("expected error from scrubSearchablePDFImageAreas on invalid PDF bytes")
	}
	if _, err := reattachScrubbedReportJSON([]byte("not-a-pdf"), rep); err == nil {
		t.Error("expected error from reattachScrubbedReportJSON on invalid PDF bytes")
	}
}

// ============================================================================
// Item 2e: StreamMedia Atomic Save Never Leaves Unverified Output
// ============================================================================

func TestAuditStreamMediaAtomicSave(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "verified-out.pdf")

	// Build a document with unembedded Standard-14 font that fails CheckPDFA(PDFA2u).
	doc := New()
	if err := doc.EnableMediaSpool(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer doc.Close()
	p := doc.AddPageSize(Letter)
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "Unembedded font fails PDF/A")

	rep := &ScanConvertReport{
		TotalPages: 1,
		PDFA:       PDFA2u,
		Pages:      []PageConvertReport{{Page: 0}},
	}
	_, err := finalizeConvertedPDFToFile(context.Background(), doc, outPath, rep, ScanConvertOptions{
		StreamMedia: true,
		PDFA:        PDFA2u,
		NoVerify:    false,
		BestEffort:  false,
	})
	if err == nil {
		t.Fatal("expected PDF/A verification failure")
	}
	if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
		t.Errorf("unverified file was left at %s after verification failure!", outPath)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("leftover temp files in output dir after failure: %v", entries)
	}

	// Succeeding StreamMedia write must atomically commit outPath with no leftover temp files.
	repOK := &ScanConvertReport{
		TotalPages: 1,
		Pages:      []PageConvertReport{{Page: 0}},
	}
	if _, err := finalizeConvertedPDFToFile(context.Background(), doc, outPath, repOK, ScanConvertOptions{
		StreamMedia: true,
		NoVerify:    false,
	}); err != nil {
		t.Fatalf("expected valid StreamMedia atomic save to succeed, got %v", err)
	}
	if _, err := Open(outPath); err != nil {
		t.Fatalf("Open(outPath): %v", err)
	}
	entries, _ = os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "verified-out.pdf" {
		t.Errorf("unexpected files in output dir after atomic commit: %v", entries)
	}
}

// ============================================================================
// Item 2f: emitDiagonalTexts Angle Sign, Center Offset, Tagging & 3 Tr
// ============================================================================

func TestAuditDiagonalTextGeometryTaggingAndRenderMode(t *testing.T) {
	doc := New()
	doc.docLang = "en"
	p := doc.AddPageSize(PageSize{W: 400, H: 400})
	fm := newScanFontManager(doc, false, nil)

	item := ConvertedDiagonalText{
		Text:     "CONFIDENTIAL",
		AngleDeg: 45,
		X:        100,
		Y:        150,
		W:        120,
		H:        100,
		FontSize: 20,
	}
	emitDiagonalTexts(doc, p, []ConvertedDiagonalText{item}, fm, ConvertEditable, true, nil)

	// Verify Tagged PDF structure element was recorded.
	if len(doc.structElems) != 1 || doc.structElems[0].role != "P" || doc.structElems[0].actualText != "CONFIDENTIAL" {
		t.Fatalf("expected Tagged PDF /P StructElem for diagonal text, got %+v", doc.structElems)
	}

	r := NewReaderOrFail(t, docBytes(t, doc))
	rawContent, err := r.pageContent(r.pages[0].dict)
	if err != nil {
		t.Fatalf("pageContent: %v", err)
	}
	cs := string(rawContent)

	if !strings.Contains(cs, "/P << /MCID 0 >> BDC") || !strings.Contains(cs, "EMC") {
		t.Errorf("missing BDC/EMC marked-content wrapper in content stream:\n%s", cs)
	}
	// Editable mode does not inpaint diagonal text from backdrop -> must emit 3 Tr!
	if !strings.Contains(cs, "3 Tr") {
		t.Errorf("expected invisible 3 Tr for un-inpainted diagonal text in ConvertEditable:\n%s", cs)
	}

	// Verify positive +45 deg CCW matrix (cosA > 0, sinA > 0, -sinA < 0, cosA > 0)
	// and baseline-centered start origin (tx < cx, ty < cyPDF).
	// Expected center: cx = 160, cyPDF = 400 - 200 = 200.
	// With +45 deg, cosA = sinA ≈ 0.7071, so "0.7071 0.7071 -0.7071 0.7071 tx ty Tm".
	runs := fm.splitByFont(fontStyleKey{bold: true}, item.Text)
	textW := 0.0
	for _, rn := range runs {
		textW += rn.font.TextWidth(rn.text, item.FontSize)
	}
	rad := 45.0 * math.Pi / 180.0
	cosA, sinA := math.Cos(rad), math.Sin(rad)
	wantTx := 160.0 - 0.5*textW*cosA + 0.35*item.FontSize*sinA
	wantTy := 200.0 - 0.5*textW*sinA - 0.35*item.FontSize*cosA

	wantMatPrefix := fl(cosA) + " " + fl(sinA) + " " + fl(-sinA) + " " + fl(cosA) + " " + fl(wantTx) + " " + fl(wantTy) + " Tm"
	if !strings.Contains(cs, wantMatPrefix) {
		t.Errorf("diagonal Tm mismatch:\nwant substring: %s\ngot stream:\n%s", wantMatPrefix, cs)
	}
}

// ============================================================================
// Item 2g: Multi-Page Form Fields, Unified Tab Order, Checkpoint & Deduplication
// ============================================================================

func TestAuditMultiPageFormsUnifiedTabOrderAndDeduplication(t *testing.T) {
	// 1. Check detectedFormField options & formatHint round-trip through checkpoint gob.
	orig := convertedPageData{
		index: 0,
		info:  pageClassInfo{kind: PageScanned, pageW: 612, pageH: 792},
		pageW: 612,
		pageH: 792,
		layout: pageLayoutPlan{
			formFields: []detectedFormField{
				{
					name:       "priority",
					kind:       "choice",
					x:          60,
					y:          120,
					w:          180,
					h:          22,
					options:    []string{"Low", "Medium", "High"},
					formatHint: "date:YYYY-MM-DD",
				},
			},
		},
	}
	item, err := toChkPageItem(orig)
	if err != nil {
		t.Fatalf("toChkPageItem: %v", err)
	}
	restored, err := fromChkPageItem(item)
	if err != nil {
		t.Fatalf("fromChkPageItem: %v", err)
	}
	if len(restored.layout.formFields) != 1 {
		t.Fatalf("restored formFields = %d, want 1", len(restored.layout.formFields))
	}
	rf := restored.layout.formFields[0]
	if strings.Join(rf.options, ",") != "Low,Medium,High" || rf.formatHint != "date:YYYY-MM-DD" {
		t.Errorf("checkpoint form meta lost: options=%v formatHint=%q", rf.options, rf.formatHint)
	}

	// 2. Check mergeAdvancedFormFields removes overlapped "text" field upgraded to "choice".
	merged := mergeAdvancedFormFields(
		[]detectedFormField{
			{name: "priority", kind: "text", x: 60, y: 120, w: 180, h: 20},
			{name: "full_name", kind: "text", x: 60, y: 60, w: 200, h: 20},
		},
		[]detectedFormField{
			{name: "priority", kind: "choice", x: 60, y: 120, w: 180, h: 20, options: []string{"Low", "High"}},
		},
	)
	if len(merged) != 2 {
		t.Fatalf("mergeAdvancedFormFields len = %d, want 2 (overlapped text removed): %+v", len(merged), merged)
	}
	for _, f := range merged {
		if f.name == "priority" && f.kind != "choice" {
			t.Errorf("expected overlapped text field 'priority' to be replaced by choice, got %+v", f)
		}
	}

	// 3. Check uniqueName collision loop & radio group prefix reservation in detectExtraFormFields
	//    and single selected: true enforcement in detectRadioButtonGroups.
	existing := []detectedFormField{
		{name: "sig", kind: "text", x: 10, y: 10, w: 80, h: 16},
		{name: "sig_2", kind: "text", x: 10, y: 30, w: 80, h: 16},
		{name: "payment:cash", kind: "radio", x: 10, y: 60, w: 12, h: 12, selected: true},
		{name: "payment:card", kind: "radio", x: 80, y: 60, w: 12, h: 12},
	}
	blocks := []ConvertedBlock{
		{Role: "P", Text: "Plan: ● Basic ● Pro ○ Enterprise", X: 60, Y: 140, W: 260, H: 16, FontSize: 12},
		{Role: "P", Text: "Payment: ___________________", X: 60, Y: 200, W: 220, H: 16, FontSize: 12},
	}
	extra := detectExtraFormFields(nil, nil, blocks, existing, 612, 792)
	selectedCount := 0
	for _, f := range extra {
		if f.kind == "radio" && f.selected {
			selectedCount++
		}
	}
	if selectedCount != 1 {
		t.Errorf("detectRadioButtonGroups emitted %d selected buttons in one group, want 1: %+v", selectedCount, extra)
	}

	// 4. Unified multi-page emission: verify exact tab order AND cross-page _p2
	//    disambiguation across text, textarea, choice, checkbox, radio, signature!
	doc := New()
	p0 := doc.AddPageSize(Letter)
	p1 := doc.AddPageSize(Letter)
	pageFields := []detectedFormField{
		{name: "full_name", kind: "text", x: 50, y: 60, w: 200, h: 20},
		{name: "notes", kind: "textarea", x: 50, y: 110, w: 300, h: 70},
		{name: "agree", kind: "checkbox", x: 50, y: 200, w: 14, h: 14, selected: true},
		{name: "tier", kind: "choice", x: 50, y: 240, w: 160, h: 22, options: []string{"A", "B"}},
		{name: "status:yes", kind: "radio", x: 50, y: 290, w: 12, h: 12, selected: true},
		{name: "status:no", kind: "radio", x: 120, y: 290, w: 12, h: 12, selected: true}, // duplicate selected must be normalized!
		{name: "applicant_signature", kind: "signature", x: 50, y: 340, w: 220, h: 24},
	}
	ordered0 := orderFormFieldsForTabNavigation(pageFields, Letter.W)
	detail0 := emitOrderedPageFormFields(doc, p0, ordered0, 0, Helvetica)
	detail1 := emitOrderedPageFormFields(doc, p1, ordered0, 1, Helvetica)

	if len(detail0) != 7 || len(detail1) != 7 {
		t.Fatalf("emitted counts = (%d, %d), want (7, 7)", len(detail0), len(detail1))
	}

	// Verify detail1 has _p2 names for ALL kinds including radio group!
	wantP2Names := []string{
		"full_name_p2", "notes_p2", "agree_p2", "tier_p2",
		"status_p2:yes", "status_p2:no", "applicant_signature_p2",
	}
	for i, want := range wantP2Names {
		if detail1[i].Name != want {
			t.Errorf("page 2 detail[%d].Name = %q, want %q", i, detail1[i].Name, want)
		}
	}
	// Verify second radio button in group had selected coerced to false.
	if !detail0[4].Selected || detail0[5].Selected {
		t.Errorf("page 0 radio selection not enforced to single true: %+v / %+v", detail0[4], detail0[5])
	}

	// Read back AcroForm /Fields and verify exact visual/tab order across both pages!
	// (Note: r.FormFields() intentionally sorts alphabetically by name, so inspect
	// the raw PDF /AcroForm /Fields array which defines viewer tab order.)
	r := NewReaderOrFail(t, docBytes(t, doc))
	fields := r.FormFields()
	if len(fields) != 12 { // 6 AcroForm fields per page (2 radio buttons share 1 group field) * 2 pages
		t.Fatalf("FormFields() count = %d, want 12: %+v", len(fields), fields)
	}
	root := r.resolve(r.trailer["Root"]).(Dict)
	acro := r.resolve(root["AcroForm"]).(Dict)
	rawFields := r.resolve(acro["Fields"]).(Array)
	gotOrder := make([]string, 0, len(rawFields))
	for _, rf := range rawFields {
		fd, _ := r.resolve(rf).(Dict)
		if name, ok := r.resolve(fd["T"]).(String); ok {
			gotOrder = append(gotOrder, string(name))
		}
	}
	wantOrder := []string{
		"full_name", "notes", "agree", "tier", "status", "applicant_signature",
		"full_name_p2", "notes_p2", "agree_p2", "tier_p2", "status_p2", "applicant_signature_p2",
	}
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("/AcroForm /Fields len = %d (%v), want %d (%v)", len(gotOrder), gotOrder, len(wantOrder), wantOrder)
	}
	for i, w := range wantOrder {
		if gotOrder[i] != w {
			t.Fatalf("/AcroForm /Fields tab order = %v, want %v", gotOrder, wantOrder)
		}
	}
	// Also verify page 0 /Annots visual tab order (includes both radio kids in place).
	p0Annots := r.resolve(r.pages[0].dict["Annots"]).(Array)
	if len(p0Annots) != 7 {
		t.Fatalf("page 0 /Annots len = %d, want 7", len(p0Annots))
	}
	var p0AnnotNames []string
	for _, ra := range p0Annots {
		ad, _ := r.resolve(ra).(Dict)
		if name, ok := r.resolve(ad["T"]).(String); ok {
			p0AnnotNames = append(p0AnnotNames, string(name))
		} else if parent, ok := r.resolve(ad["Parent"]).(Dict); ok {
			if pName, ok := r.resolve(parent["T"]).(String); ok {
				p0AnnotNames = append(p0AnnotNames, string(pName))
			}
		}
	}
	wantP0Annots := []string{"full_name", "notes", "agree", "tier", "status", "status", "applicant_signature"}
	for i, w := range wantP0Annots {
		if i >= len(p0AnnotNames) || p0AnnotNames[i] != w {
			t.Fatalf("page 0 /Annots tab order = %v, want %v", p0AnnotNames, wantP0Annots)
		}
	}
}

// ============================================================================
// Item 2h: applyPreservedPageBoxes Coordinate Normalization
// ============================================================================

func TestAuditPreservedPageBoxesTransform(t *testing.T) {
	// Source page: shifted MediaBox [20, 40, 420, 640] (400x600),
	// CropBox [50, 100, 390, 580], TrimBox [60, 110, 380, 570], Rotate = 90.
	// ImportPage normalizes to W=600, H=400 with m = {0, -1, 1, 0, -40, 420}:
	//   (50, 100)  -> (60, 370)
	//   (390, 580) -> (540, 30)
	//   Normalized CropBox = [60, 30, 540, 370].
	mb := Box{LLX: 20, LLY: 40, URX: 420, URY: 640}
	cb := Box{LLX: 50, LLY: 100, URX: 390, URY: 580}
	tb := Box{LLX: 60, LLY: 110, URX: 380, URY: 570}

	got90 := transformPreservedPageBox(cb, mb, 90)
	if math.Abs(got90.LLX-60) > 0.01 || math.Abs(got90.LLY-30) > 0.01 ||
		math.Abs(got90.URX-540) > 0.01 || math.Abs(got90.URY-370) > 0.01 {
		t.Errorf("transformPreservedPageBox(90) = %+v, want [60 30 540 370]", got90)
	}

	// End-to-end: build rotated shifted digital PDF, convert, and read back PageBoxes.
	srcDoc := New()
	p := srcDoc.AddPageSize(PageSize{W: 400, H: 600})
	p.mediaBox = &[4]float64{20, 40, 420, 640}
	p.rotate = 90
	p.SetCropBox(cb)
	p.SetTrimBox(tb)
	p.SetFont(Helvetica, 12)
	p.Text(100, 100, "Born digital rotated shifted page text for box preservation test")

	outBytes, rep, err := ConvertScannedBytesContext(context.Background(), docBytes(t, srcDoc), ScanConvertOptions{
		NoEmbedFonts: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext: %v", err)
	}
	if !rep.Pages[0].PreservedDigital {
		t.Fatalf("expected digital page to be preserved")
	}
	rOut := NewReaderOrFail(t, outBytes)
	pb, err := rOut.PageBoxes(0)
	if err != nil {
		t.Fatalf("PageBoxes: %v", err)
	}
	if pb.CropBox == nil {
		t.Fatal("expected preserved CropBox")
	}
	if math.Abs(pb.CropBox.LLX-60) > 0.1 || math.Abs(pb.CropBox.LLY-30) > 0.1 ||
		math.Abs(pb.CropBox.URX-540) > 0.1 || math.Abs(pb.CropBox.URY-370) > 0.1 {
		t.Errorf("output CropBox = %+v, want [60 30 540 370]", *pb.CropBox)
	}
	if pb.TrimBox == nil || math.Abs(pb.TrimBox.LLX-70) > 0.1 || math.Abs(pb.TrimBox.LLY-40) > 0.1 {
		t.Errorf("output TrimBox = %+v, want [70 40 530 360]", pb.TrimBox)
	}
}

// ============================================================================
// Item 2i: Mixed-Style BiDi Line Base Direction
// ============================================================================

func TestAuditMixedStyleBiDiDirection(t *testing.T) {
	// LTR-base line with a bold Arabic span in the middle MUST NOT reverse span order!
	if isRTLBaseDirection("Hello مرحبا World") {
		t.Fatal("isRTLBaseDirection(\"Hello مرحبا World\") = true, want false")
	}
	if !isRTLBaseDirection("مرحبا Hello عالم") {
		t.Fatal("isRTLBaseDirection(\"مرحبا Hello عالم\") = false, want true")
	}

	doc := New()
	p := doc.AddPageSize(Letter)
	fm := newScanFontManager(doc, false, nil)
	ltrLine := convLine{
		spans: []convSpan{
			{text: "Hello", style: fontStyleKey{}},
			{text: "مرحبا", style: fontStyleKey{bold: true}},
			{text: "World", style: fontStyleKey{}},
		},
		x0Pt:       72,
		x1Pt:       260,
		baselinePt: 100,
		fontSizePt: 12,
	}
	emitConvertedLineFull(doc, p, fm, ltrLine, 12, false, false, true)

	r := NewReaderOrFail(t, docBytes(t, doc))
	raw, err := r.pageContent(r.pages[0].dict)
	if err != nil {
		t.Fatalf("pageContent: %v", err)
	}
	cs := string(raw)
	idxHello := strings.Index(cs, "Hello")
	idxWorld := strings.Index(cs, "World")
	if idxHello < 0 || idxWorld < 0 || idxHello >= idxWorld {
		t.Errorf("LTR-base mixed-style line reversed span order (Hello@%d, World@%d):\n%s", idxHello, idxWorld, cs)
	}
}

// ============================================================================
// Item 2j: DewarpPerspective Proportional Page Dimensions & DPI Update
// ============================================================================

func TestAuditDewarpPerspectiveUpdatesPageDimsAndDPI(t *testing.T) {
	// Build a portrait 600x800 dark desk photo containing a distinctly wider
	// trapezoidal landscape white sheet (~480px wide x 310px tall, ~31% of area).
	img := makeBlankPaperCanvas(600, 800, color.NRGBA{30, 30, 30, 255})
	quad := [4][2]float64{
		{80, 180},  // top-left
		{520, 200}, // top-right (width ~440)
		{560, 510}, // bottom-right (width ~520)
		{40, 490},  // bottom-left (height ~310)
	}
	// Fill convex quad with bright paper using point-in-convex-polygon test.
	pts := []physPt{{quad[0][0], quad[0][1]}, {quad[1][0], quad[1][1]}, {quad[2][0], quad[2][1]}, {quad[3][0], quad[3][1]}}
	for y := 170; y <= 520; y++ {
		for x := 30; x <= 570; x++ {
			pt := physPt{float64(x), float64(y)}
			inside := true
			for i := 0; i < 4; i++ {
				if physCross(pts[i], pts[(i+1)%4], pt) < 0 {
					inside = false
					break
				}
			}
			if inside {
				img.SetNRGBA(x, y, color.NRGBA{245, 245, 245, 255})
			}
		}
	}

	warped, applied := dewarpPerspectivePage(img)
	if !applied || warped == nil {
		t.Fatal("expected dewarpPerspectivePage to trigger on trapezoidal desk photo")
	}
	wb := warped.Bounds()
	wantAspect := float64(wb.Dx()) / float64(wb.Dy())
	if wantAspect <= 1.2 {
		t.Fatalf("expected landscape warped sheet, got %dx%d (aspect=%.2f)", wb.Dx(), wb.Dy(), wantAspect)
	}

	ocr := &auditMockOCR{}
	info := pageClassInfo{kind: PageScanned, pageW: 600, pageH: 800}
	res := processAcquiredPageContext(context.Background(), 0, 0, info, img, 72.0, false, false, nil, ScanConvertOptions{
		OCR:               ocr,
		DewarpPerspective: true,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	}.normalized())
	if res.err != nil {
		t.Fatalf("processAcquiredPageContext: %v", res.err)
	}
	if !res.report.Dewarped {
		t.Fatal("expected res.report.Dewarped=true")
	}
	gotAspect := res.pageW / res.pageH
	if math.Abs(gotAspect-wantAspect) > 0.02 {
		t.Errorf("dewarped page aspect %.3f != warped image aspect %.3f (page=%.1fx%.1f, img=%dx%d)",
			gotAspect, wantAspect, res.pageW, res.pageH, wb.Dx(), wb.Dy())
	}
	wantDPI := float64(wb.Dx()) * 72.0 / res.pageW
	if math.Abs(res.report.EffectiveDPI-wantDPI) > 0.5 {
		t.Errorf("dewarped EffectiveDPI = %.2f, want %.2f", res.report.EffectiveDPI, wantDPI)
	}
}

// ============================================================================
// Item 3: Transparent PNG Flattening & Sub-Image Panic Safety
// ============================================================================

func TestAuditTransparentPNGAndSubImageSafety(t *testing.T) {
	// 1. toNRGBA must flatten transparent *image.NRGBA pixels over white paper.
	trans := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	// Fully transparent black pixel must become opaque white, NOT black!
	trans.SetNRGBA(0, 0, color.NRGBA{0, 0, 0, 0})
	// 50% red over white: (200*128 + 255*127 + 127)/255 = 228, G=127, B=127.
	trans.SetNRGBA(1, 0, color.NRGBA{200, 0, 0, 128})
	// Opaque dark ink stays untouched.
	trans.SetNRGBA(2, 0, color.NRGBA{10, 20, 30, 255})

	flat := toNRGBA(trans)
	if got := flat.NRGBAAt(0, 0); got != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("transparent black flattened to %+v, want white", got)
	}
	if got := flat.NRGBAAt(1, 0); got.A != 255 || got.R < 220 || got.G < 120 || got.B < 120 {
		t.Errorf("semi-transparent red flattened to %+v, want ~{228,127,127,255}", got)
	}
	if got := flat.NRGBAAt(2, 0); got != (color.NRGBA{10, 20, 30, 255}) {
		t.Errorf("opaque ink changed to %+v", got)
	}

	// 2. cloneNRGBA(nil) and invertNRGBA(nil) must return nil without panic.
	if cloneNRGBA(nil) != nil || invertNRGBA(nil) != nil {
		t.Error("expected nil from cloneNRGBA(nil) / invertNRGBA(nil)")
	}

	// 3. Non-zero-origin sub-image with Stride > w*4 must never panic in
	//    cloneNRGBA, invertNRGBA, despeckleForOCR, preprocessForOCR, or ConvertScannedImagesContext!
	parent := makeBlankPaperCanvas(320, 320, color.NRGBA{255, 255, 255, 255})
	// Put an isolated 1px speck inside the sub-rect so speckReplacement runs!
	parent.SetNRGBA(50, 60, color.NRGBA{10, 10, 10, 255})
	// Put a transparent pixel inside the sub-rect too, and draw real dark text
	// glyph stripes at sub-local (20, 80, 110, 24) -> parent (45, 110, 110, 24).
	parent.SetNRGBA(40, 40, color.NRGBA{0, 0, 0, 0})
	drawFakeGlyphStripes(parent, 45, 110, 110, 24, color.NRGBA{15, 15, 15, 255})

	sub := parent.SubImage(image.Rect(25, 30, 225, 250)).(*image.NRGBA)
	if sub.Stride == sub.Bounds().Dx()*4 || sub.Rect.Min.X == 0 {
		t.Fatalf("expected non-zero-origin strided sub-image, got rect=%v stride=%d", sub.Rect, sub.Stride)
	}

	cl := cloneNRGBA(sub)
	if cl.Bounds() != image.Rect(0, 0, 200, 220) || cl.NRGBAAt(25, 30) != (color.NRGBA{10, 10, 10, 255}) {
		t.Errorf("cloneNRGBA(sub) mismatch: bounds=%v px=%+v", cl.Bounds(), cl.NRGBAAt(25, 30))
	}
	inv := invertNRGBA(sub)
	if inv.Bounds() != image.Rect(0, 0, 200, 220) || inv.NRGBAAt(25, 30).R != 245 {
		t.Errorf("invertNRGBA(sub) mismatch: bounds=%v px=%+v", inv.Bounds(), inv.NRGBAAt(25, 30))
	}
	desp := despeckleForOCR(sub)
	if desp.NRGBAAt(25, 30).R < 200 {
		t.Errorf("despeckleForOCR(sub) did not remove isolated speck: %+v", desp.NRGBAAt(25, 30))
	}
	prep := preprocessForOCR(sub, [3]uint8{255, 255, 255})
	if prep.Bounds() != image.Rect(0, 0, 200, 220) || prep.NRGBAAt(25, 30).R < 200 {
		t.Errorf("preprocessForOCR(sub) failed: bounds=%v px=%+v", prep.Bounds(), prep.NRGBAAt(25, 30))
	}

	ocr := &auditMockOCR{fn: func(im image.Image) (OCRPageLayout, error) {
		b := im.Bounds()
		sx := float64(b.Dx()) / 200.0
		sy := float64(b.Dy()) / 220.0
		return OCRPageLayout{
			Words: []OCRLayoutWord{
				{OCRWord: OCRWord{Text: "SUBIMAGE", X: int(math.Round(20 * sx)), Y: int(math.Round(80 * sy)), W: int(math.Round(110 * sx)), H: int(math.Round(24 * sy)), Confidence: 0.95}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			},
		}, nil
	}}
	doc, rep, err := ConvertScannedImagesContext(context.Background(), []*image.NRGBA{sub}, []float64{150}, ScanConvertOptions{
		OCR:               ocr,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedImagesContext(sub-image): %v", err)
	}
	defer doc.Close()
	if rep.TotalPages != 1 || rep.TotalWords != 1 {
		t.Errorf("unexpected sub-image conversion report: %+v", rep)
	}
}

// ============================================================================
// Item 4: tryNativeScanDecode Alignment Guard
// ============================================================================

func TestAuditNativeScanDecodeAlignmentGuard(t *testing.T) {
	// Single dark scan image covering ~93% of page area, inset by 12pt margins.
	dark := makeBlankPaperCanvas(300, 400, color.NRGBA{20, 40, 80, 255})
	doc := New()
	im, err := doc.AddImage(dark)
	if err != nil {
		t.Fatal(err)
	}
	p := doc.AddPageSize(PageSize{W: 300, H: 400})
	// Inset by 10pt on all 4 edges -> (280*380)/(300*400) = 88.7%; inset by 5pt -> (290*390)/(300*400) = 94.25%!
	p.DrawImage(im, 5, 5, 290, 390)
	r := NewReaderOrFail(t, docBytes(t, doc))
	info := classifyPage(r, 0)

	if info.dominantImage == nil || info.dominantCoverage < 0.90 {
		t.Fatalf("expected dominantCoverage >= 0.90, got %.3f", info.dominantCoverage)
	}
	if isFullPageNativeScanRect(*info.dominantImage, info) {
		t.Fatalf("isFullPageNativeScanRect returned true for 5pt-inset image (X=%.1f Y=%.1f W=%.1f H=%.1f)",
			info.dominantImage.X, info.dominantImage.Y, info.dominantImage.W, info.dominantImage.H)
	}

	// acquireScannedPageImage must composite-render, leaving white outer 5pt margin pixels intact!
	acq, _, err := acquireScannedPageImage(r, 0, info, 72, false)
	if err != nil {
		t.Fatalf("acquireScannedPageImage: %v", err)
	}
	corner := acq.NRGBAAt(1, 1)
	if corner.R < 220 || corner.G < 220 || corner.B < 220 {
		t.Errorf("5pt-inset scan stretched to corner (native path taken erroneously): corner=%+v", corner)
	}

	// Exact full-page image MUST allow native path.
	docFull := New()
	imFull, _ := docFull.AddImage(dark)
	pFull := docFull.AddPageSize(PageSize{W: 300, H: 400})
	pFull.DrawImage(imFull, 0, 0, 300, 400)
	rFull := NewReaderOrFail(t, docBytes(t, docFull))
	infoFull := classifyPage(rFull, 0)
	if !isFullPageNativeScanRect(*infoFull.dominantImage, infoFull) {
		t.Error("expected exact full-page scan to pass isFullPageNativeScanRect")
	}
}

// ============================================================================
// Item 5: Hybrid Annot Security/Coords/Rollback & Digital OCR Coordinates
// ============================================================================

func TestAuditHybridAnnotSecurityCoordsAndRollback(t *testing.T) {
	// 1. Security filtering & coordinate composition (CropBox + page /Rotate + autoRot).
	srcDoc := New()
	p := srcDoc.AddPageSize(PageSize{W: 600, H: 800})
	p.SetCropBox(Box{LLX: 50, LLY: 100, URX: 550, URY: 700}) // visible 500x600
	p.rotate = 90                                            // displayed 600x500

	addRawAnnot := func(d Dict) {
		rr := rawRef(len(srcDoc.raw))
		srcDoc.raw = append(srcDoc.raw, d)
		p.rawAnnots = append(p.rawAnnots, rr)
	}
	// Safe https link with malicious /Next and /AA that must be stripped.
	addRawAnnot(Dict{
		"Type":    Name("Annot"),
		"Subtype": Name("Link"),
		"Rect":    Array{60.0, 660.0, 160.0, 680.0},
		"A": Dict{
			"S":    Name("URI"),
			"URI":  String("https://example.com/ok"),
			"Next": Dict{"S": Name("JavaScript"), "JS": String("app.alert(1)")},
		},
		"AA": Dict{"E": Dict{"S": Name("JavaScript"), "JS": String("evil()")}},
	})
	// Safe mailto link.
	addRawAnnot(Dict{
		"Type":    Name("Annot"),
		"Subtype": Name("Link"),
		"Rect":    Array{60.0, 600.0, 160.0, 620.0},
		"A":       Dict{"S": Name("URI"), "URI": String("mailto:support@example.com")},
	})
	// Unsafe javascript: and file: links MUST be dropped.
	addRawAnnot(Dict{
		"Type":    Name("Annot"),
		"Subtype": Name("Link"),
		"Rect":    Array{60.0, 500.0, 160.0, 520.0},
		"A":       Dict{"S": Name("URI"), "URI": String("javascript:alert(1)")},
	})
	addRawAnnot(Dict{
		"Type":    Name("Annot"),
		"Subtype": Name("Link"),
		"Rect":    Array{60.0, 450.0, 160.0, 470.0},
		"A":       Dict{"S": Name("URI"), "URI": String("file:///etc/passwd")},
	})
	// Text sticky note with /A and /AA -> kept, but BOTH /A and /AA stripped!
	addRawAnnot(Dict{
		"Type":     Name("Annot"),
		"Subtype":  Name("Text"),
		"Rect":     Array{60.0, 660.0, 80.0, 680.0},
		"Contents": String("Reviewer note"),
		"A":        Dict{"S": Name("Launch"), "F": String("cmd.exe")},
		"AA":       Dict{"O": Dict{"S": Name("JavaScript"), "JS": String("evil()")}},
	})
	// Dangerous subtypes MUST be skipped.
	for _, sub := range []Name{"Screen", "RichMedia", "FileAttachment", "Sound", "Movie", "3D"} {
		addRawAnnot(Dict{
			"Type":    Name("Annot"),
			"Subtype": sub,
			"Rect":    Array{60.0, 300.0, 160.0, 350.0},
		})
	}

	r := NewReaderOrFail(t, docBytes(t, srcDoc))
	outDoc := New()
	outPage := outDoc.AddPageSize(PageSize{W: 500, H: 600})
	// Compose CropBox(50,100) + page /Rotate(90) + autoRot(90) => total 180 deg in 500x600!
	if err := copyPageMarkupAnnots(outDoc, r, 0, outPage, 90, 600, 500); err != nil {
		t.Fatalf("copyPageMarkupAnnots: %v", err)
	}
	if len(outPage.rawAnnots) != 3 {
		t.Fatalf("preserved %d annotations, want 3 (https, mailto, Text)", len(outPage.rawAnnots))
	}

	rOut := NewReaderOrFail(t, docBytes(t, outDoc))
	annotsArr, ok := rOut.resolve(rOut.pages[0].dict["Annots"]).(Array)
	if !ok || len(annotsArr) != 3 {
		t.Fatalf("output /Annots len = %d, want 3", len(annotsArr))
	}

	// Verify https annot: no /AA, no /Next, exact 180-deg transformed Rect!
	// Source [60, 660, 160, 680] shifted by (-50, -100) => [10, 560, 110, 580] in 500x600.
	// Rotated 180 deg in 500x600 => [390, 20, 490, 40].
	a0 := rOut.resolve(annotsArr[0]).(Dict)
	if _, hasAA := a0["AA"]; hasAA {
		t.Error("Link annotation retained /AA")
	}
	act0 := rOut.resolve(a0["A"]).(Dict)
	if _, hasNext := act0["Next"]; hasNext {
		t.Error("Link /URI action retained /Next")
	}
	rect0 := rOut.resolve(a0["Rect"]).(Array)
	gotX0, _ := toFloat(rect0[0])
	gotY0, _ := toFloat(rect0[1])
	gotX1, _ := toFloat(rect0[2])
	gotY1, _ := toFloat(rect0[3])
	if math.Abs(gotX0-390) > 0.1 || math.Abs(gotY0-20) > 0.1 || math.Abs(gotX1-490) > 0.1 || math.Abs(gotY1-40) > 0.1 {
		t.Errorf("composed annotation Rect = [%.1f %.1f %.1f %.1f], want [390 20 490 40]", gotX0, gotY0, gotX1, gotY1)
	}

	// Verify Text note has neither /A nor /AA.
	a2 := rOut.resolve(annotsArr[2]).(Dict)
	if _, hasA := a2["A"]; hasA {
		t.Error("non-Link Text annotation retained /A")
	}
	if _, hasAA := a2["AA"]; hasAA {
		t.Error("Text annotation retained /AA")
	}

	// 2. Test finishHybridPreservedPage rollback when copyHybridPageAnnots fails.
	hybSrc := New()
	hp := hybSrc.AddPageSize(Letter)
	hp.SetFont(Helvetica, 12)
	hp.Text(72, 72, "Hybrid digital text")
	// Add an annotation whose chain of 140 indirect dicts exceeds the importer's
	// maxCopyDepth (128) while staying flat (depth 1) for the PDF parser, so
	// copyHybridPageAnnots deterministically returns an error.
	var deep any = 1
	for d := 0; d < 140; d++ {
		rrNode := rawRef(len(hybSrc.raw))
		hybSrc.raw = append(hybSrc.raw, Dict{"Next": deep})
		deep = rrNode
	}
	rrBad := rawRef(len(hybSrc.raw))
	hybSrc.raw = append(hybSrc.raw, Dict{
		"Type":    Name("Annot"),
		"Subtype": Name("Text"),
		"Rect":    Array{10.0, 10.0, 30.0, 30.0},
		"Deep":    deep,
	})
	hp.rawAnnots = append(hp.rawAnnots, rrBad)
	rHyb := NewReaderOrFail(t, docBytes(t, hybSrc))

	targetDoc := New()
	backdropImg, _ := targetDoc.AddImage(makeBlankPaperCanvas(100, 100, color.NRGBA{255, 255, 255, 255}))
	_, okHyb, herr := finishHybridPreservedPage(targetDoc, rHyb, 0, pageClassInfo{kind: PageHybrid, pageW: Letter.W, pageH: Letter.H}, []byte(""), nil, backdropImg)
	if herr == nil || okHyb {
		t.Fatalf("expected copyHybridPageAnnots error on overly deep annot graph, got ok=%v err=%v", okHyb, herr)
	}
	if len(targetDoc.pages) != 0 || len(targetDoc.editables) != 0 {
		t.Errorf("finishHybridPreservedPage leaked page on error: pages=%d editables=%d", len(targetDoc.pages), len(targetDoc.editables))
	}
}

func TestAuditOCRDigitalImagesRotatedCroppedUserUnit(t *testing.T) {
	// Build a rotated (Rotate=90), cropped (CropBox=[40,40,360,560] on MediaBox=[0,0,400,600]),
	// custom UserUnit=2.0 PageDigital containing:
	//   - An uncovered embedded raster image at unrotated MediaBox top-left (60, 100, 160, 120)
	//   - A second embedded raster image at (60, 360, 160, 120) covered by visible digital text!
	img := makeBlankPaperCanvas(240, 180, color.NRGBA{255, 255, 255, 255})
	for y := 20; y < 160; y += 14 {
		drawFilledRect(img, 20, y, 220, y+6, color.NRGBA{20, 20, 20, 255})
	}

	doc := New()
	p := doc.AddPageSize(PageSize{W: 400, H: 600})
	p.rotate = 90
	p.SetCropBox(Box{LLX: 40, LLY: 40, URX: 360, URY: 560})
	p.SetUserUnit(2.0)
	imRef, err := doc.AddImage(img)
	if err != nil {
		t.Fatal(err)
	}
	// Image 1 (uncovered): unrotated MediaBox top-left (60, 100, w=160, h=120).
	p.DrawImage(imRef, 60, 100, 160, 120)
	// Image 2 (covered by digital text): unrotated MediaBox top-left (60, 360, w=160, h=120).
	p.DrawImage(imRef, 60, 360, 160, 120)
	p.SetFont(Helvetica, 11)
	for i := 0; i < 6; i++ {
		p.Text(66, 378+float64(i)*18, "Digital text covering second image")
	}

	r := NewReaderOrFail(t, docBytes(t, doc))
	info := classifyPage(r, 0)
	if info.kind != PageDigital {
		t.Fatalf("expected PageDigital, got %s", info.kind)
	}

	// Only Image 1 should be returned (Image 2 is covered by digital text AFTER
	// rotating digitalBoxes into the same CW-90 space as regions!).
	regions := detectDigitalPageRasterRegions(r, 0, info)
	if len(regions) != 1 {
		t.Fatalf("detectDigitalPageRasterRegions returned %d regions, want 1 (covered rotated image must be skipped): %+v", len(regions), regions)
	}

	// Verify OCR overlay word is emitted in ImportPage's unscaled normalized MediaBox space:
	// Image 1 unrotated MediaBox rect (60, 100) -> (220, 220) on 400x600.
	// Rotated CW 90° onto ImportPage 600x400:
	//   rx0 = 600 - 220 = 380, ry0 = 60, rx1 = 600 - 100 = 500, ry1 = 220 (w=120, h=160, UNSCALED!).
	mock := &auditMockOCR{fn: func(im image.Image) (OCRPageLayout, error) {
		b := im.Bounds()
		return OCRPageLayout{
			Words: []OCRLayoutWord{
				{OCRWord: OCRWord{Text: "CHART", X: 0, Y: 0, W: b.Dx(), H: b.Dy() / 2, Confidence: 0.96}},
			},
		}, nil
	}}
	words, nImgs := ocrDigitalPageEmbeddedImagesContext(context.Background(), r, 0, info, mock, 0.25)
	if nImgs != 1 || len(words) != 1 {
		t.Fatalf("expected 1 overlaid word from 1 image, got nImgs=%d words=%+v", nImgs, words)
	}
	w0 := words[0]
	// Must be at ~(380, 60, 120x80) in ImportPage unscaled MediaBox space (NOT scaled by 2x or shifted by CropBox 40!).
	if absInt(w0.X-380) > 2 || absInt(w0.Y-60) > 2 || absInt(w0.W-120) > 2 || absInt(w0.H-80) > 2 {
		t.Errorf("digitalOverlayWord = (%d,%d %dx%d), want ~(380,60 120x80) in ImportPage unscaled MediaBox space",
			w0.X, w0.Y, w0.W, w0.H)
	}
}

// ============================================================================
// Item 6: PII Longest-Span Scrubbing, Hardened Regexes & Short-Circuit/SMask
// ============================================================================

func TestAuditPIIRegexesLongestSpanAndLeakRoutes(t *testing.T) {
	// 1. Hardened regex coverage.
	mustMatch := []struct {
		name string
		re   interface{ MatchString(string) bool }
		in   string
	}{
		{"lowercase_iban", piiIBANRe, "iban de89 3704 0044 0532 0130 00 ok"},
		{"7group_iban_endash", piiIBANRe, "FR76–3000–6000–0112–3456–7890–189"},
		{"phone_spaced_us", piiPhoneRe, "call 555 123 4567 today"},
		{"phone_e164_compact", piiPhoneRe, "tel +15551234567"},
		{"phone_uk_mobile", piiPhoneRe, "mob +44 7911 123456"},
		{"phone_de", piiPhoneRe, "de +49 30 12345678"},
		{"phone_fr", piiPhoneRe, "fr +33 1 23 45 67 89"},
		{"phone_nbsp_endash", piiPhoneRe, "555\u00a0123–4567"},
		{"ipv6_loopback", piiIPRe, "host ::1 ok"},
		{"ipv6_trailing_2001", piiIPRe, "net 2001:db8:: prefix"},
		{"ipv6_trailing_fe80", piiIPRe, "ll fe80:: link"},
		{"ipv6_ipv4_mapped", piiIPRe, "mapped ::ffff:192.0.2.1 end"},
		{"ssn_spaces", piiSSNRe, "ssn 123 45 6789 ok"},
		{"ssn_endash", piiSSNRe, "ssn 123–45–6789 ok"},
		{"ssn_nbhyphen", piiSSNRe, "ssn 123‑45‑6789 ok"},
		{"ssn_emdash", piiSSNRe, "ssn 123—45—6789 ok"},
		{"ssn_nbsp", piiSSNRe, "ssn 123\u00a045\u00a06789 ok"},
	}
	for _, tc := range mustMatch {
		if !tc.re.MatchString(tc.in) {
			t.Errorf("%s: failed to match %q", tc.name, tc.in)
		}
	}
	// Verify Luhn accepts Unicode dashes and NBSP.
	if !isValidLuhn("4532–0151–1283–0366") || !isValidLuhn("4532\u00a00151\u00a01283\u00a00366") {
		t.Error("isValidLuhn rejected valid card with en-dash / NBSP")
	}

	// 2. Longest-span word area & report scrubbing for 7-word IBAN, line-wrapped IBAN,
	//    and hyphenated SSN split across words!
	rep := &ScanConvertReport{
		TotalPages: 1,
		Pages: []PageConvertReport{
			{
				Page: 0,
				Words: []ConvertedWord{
					// 7-word French IBAN on one line preceded by non-PII label.
					{Text: "Account:", X: 10, Y: 50, W: 40, H: 12},
					{Text: "FR76", X: 60, Y: 50, W: 28, H: 12},
					{Text: "3000", X: 92, Y: 50, W: 28, H: 12},
					{Text: "6000", X: 124, Y: 50, W: 28, H: 12},
					{Text: "0112", X: 156, Y: 50, W: 28, H: 12},
					{Text: "3456", X: 188, Y: 50, W: 28, H: 12},
					{Text: "7890", X: 220, Y: 50, W: 28, H: 12},
					{Text: "189", X: 252, Y: 50, W: 22, H: 12},
					// Line-wrapped 6-word German IBAN (3 words on y=100, 3 words on y=118).
					{Text: "DE89", X: 200, Y: 100, W: 28, H: 12},
					{Text: "3704", X: 232, Y: 100, W: 28, H: 12},
					{Text: "0044", X: 264, Y: 100, W: 28, H: 12},
					{Text: "0532", X: 20, Y: 118, W: 28, H: 12},
					{Text: "0130", X: 52, Y: 118, W: 28, H: 12},
					{Text: "00", X: 84, Y: 118, W: 16, H: 12},
					// Hyphenated split SSN across 2 words.
					{Text: "123-45-", X: 20, Y: 160, W: 42, H: 12},
					{Text: "6789", X: 64, Y: 160, W: 28, H: 12},
				},
			},
		},
	}

	opts := PIIRedactOptions{BuiltinTypes: []string{"iban", "ssn"}}
	areas := collectPIIRedactAreasFromReport(rep, opts)
	// Expect 4 tight boxes:
	//   1) FR76..189 (x ~ 58.5 .. 275.5, NOT covering Account: at x=10..50!)
	//   2) DE89..0044 on line y=100
	//   3) 0532..00 on line y=118
	//   4) 123-45-6789 on line y=160
	if len(areas) != 4 {
		t.Fatalf("collectPIIRedactAreasFromReport got %d areas, want 4: %+v", len(areas), areas)
	}
	if areas[0].x < 55 || areas[0].x+areas[0].w < 273 {
		t.Errorf("7-word IBAN area truncated or ate label: %+v", areas[0])
	}

	scrubbed, nScrub := scrubScanConvertReportPII(rep, opts)
	if nScrub < 3 {
		t.Fatalf("scrubScanConvertReportPII scrubbed %d, want >= 3", nScrub)
	}
	if scrubbed.Pages[0].Words[0].Text != "Account:" {
		t.Errorf("non-PII label scrubbed: %q", scrubbed.Pages[0].Words[0].Text)
	}
	for i := 1; i < len(scrubbed.Pages[0].Words); i++ {
		if scrubbed.Pages[0].Words[i].Text != "[REDACTED]" {
			t.Errorf("Words[%d] not scrubbed: %q", i, scrubbed.Pages[0].Words[i].Text)
		}
	}

	// 3. applyPIIRedactionToPDFBytesWithAreas MUST NOT short-circuit when 0 page
	//    marks match but PDF carries an attachment!
	attDoc := New()
	ap := attDoc.AddPageSize(Letter)
	ap.SetFont(Helvetica, 11)
	ap.Text(72, 72, "Clean page with no page-level PII")
	if err := attDoc.Attach("secret.txt", []byte("Hidden attachment data")); err != nil {
		t.Fatal(err)
	}
	attOut, _, err := applyPIIRedactionToPDFBytesWithAreas(docBytes(t, attDoc), PIIRedactOptions{
		BuiltinTypes:  []string{"ssn"},
		StripMetadata: false,
	}, nil)
	if err != nil {
		t.Fatalf("applyPIIRedactionToPDFBytesWithAreas(attachment): %v", err)
	}
	rAtt := NewReaderOrFail(t, attOut)
	if len(rAtt.Attachments()) != 0 {
		t.Errorf("short-circuit left %d attachment(s) unstripped when 0 page marks matched!", len(rAtt.Attachments()))
	}

	// 4. scrubSearchablePDFImageAreas must strip leak routes (/Thumb, /PieceInfo)
	//    and merge shared SMask across two images instead of overwriting!
	smDoc := New()
	smp := smDoc.AddPageSize(PageSize{W: 200, H: 200})
	// Build two translucent images sharing one raw SMask object.
	rgb1 := make([]byte, 40*40*3)
	rgb2 := make([]byte, 40*40*3)
	alphaRaw := make([]byte, 40*40)
	for i := range alphaRaw {
		alphaRaw[i] = 100
	}
	maskRR := rawRef(len(smDoc.raw))
	smDoc.raw = append(smDoc.raw, &rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(40), "Height": int64(40),
			"ColorSpace": Name("DeviceGray"), "BitsPerComponent": int64(8),
			"Filter": Name("FlateDecode"),
		},
		data: mustFlate(alphaRaw),
	})
	img1RR := rawRef(len(smDoc.raw))
	smDoc.raw = append(smDoc.raw, &rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(40), "Height": int64(40),
			"ColorSpace": Name("DeviceRGB"), "BitsPerComponent": int64(8),
			"Filter": Name("FlateDecode"), "SMask": maskRR,
		},
		data: mustFlate(rgb1),
	})
	img2RR := rawRef(len(smDoc.raw))
	smDoc.raw = append(smDoc.raw, &rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(40), "Height": int64(40),
			"ColorSpace": Name("DeviceRGB"), "BitsPerComponent": int64(8),
			"Filter": Name("FlateDecode"), "SMask": maskRR,
		},
		data: mustFlate(rgb2),
	})
	smp.ownResources = Dict{"XObject": Dict{"Im1": img1RR, "Im2": img2RR}}
	smp.op("q 80 0 0 80 10 110 cm /Im1 Do Q")
	smp.op("q 80 0 0 80 110 110 cm /Im2 Do Q")

	// Inject a /PieceInfo leak route on the page by rewriting before scrub.
	smBytes := docBytes(t, smDoc)
	rSM := NewReaderOrFail(t, smBytes)
	rwLeak := newRewriter(rSM)
	pNum, _ := rSM.pageObjectNumber(0)
	pdLeak := cloneDict(rSM.pages[0].dict)
	pdLeak["PieceInfo"] = Dict{"Private": Dict{"LastModified": String("D:20260101")}}
	rwLeak.replace[pNum] = pdLeak
	var leakBuf bytes.Buffer
	if _, err := rwLeak.writeTo(&leakBuf); err != nil {
		t.Fatal(err)
	}

	// Scrub top-left of Im1 (page x=10..30, y=10..30) AND bottom-right of Im2 (page x=170..190, y=70..90).
	scrubbedSM, err := scrubSearchablePDFImageAreas(leakBuf.Bytes(), []piiPageArea{
		{page: 0, x: 10, y: 10, w: 20, h: 20},
		{page: 0, x: 170, y: 70, w: 20, h: 20},
	}, White)
	if err != nil {
		t.Fatalf("scrubSearchablePDFImageAreas: %v", err)
	}
	rScrub := NewReaderOrFail(t, scrubbedSM)
	if _, hasPI := rScrub.pages[0].dict["PieceInfo"]; hasPI {
		t.Error("scrubSearchablePDFImageAreas did not strip /PieceInfo leak route")
	}
	sImgs, err := rScrub.PageImages(0)
	if err != nil || len(sImgs) != 2 {
		t.Fatalf("PageImages after shared-SMask scrub: len=%d err=%v", len(sImgs), err)
	}
	// Shared SMask must have opaque 255 in BOTH Im1's scrubbed corner (2,2) AND Im2's scrubbed corner (37,37)!
	dec1, err := sImgs[0].Decode()
	if err != nil {
		t.Fatal(err)
	}
	aCorner1 := color.NRGBAModel.Convert(dec1.At(2, 2)).(color.NRGBA).A
	aCorner2 := color.NRGBAModel.Convert(dec1.At(37, 37)).(color.NRGBA).A
	if aCorner1 != 255 || aCorner2 != 255 {
		t.Errorf("shared SMask was overwritten instead of merged: corner1.A=%d corner2.A=%d (want 255, 255)", aCorner1, aCorner2)
	}
}

// ============================================================================
// Item 7: Checkpoint Permissions, Full-Byte Hashing & All 11 Batch Key Options
// ============================================================================

func TestAuditCheckpointSecurityAndKeyCompleteness(t *testing.T) {
	// 1. Directory permissions 0o700 on Unix.
	rawA := make([]byte, 200*1024)
	copy(rawA, "%PDF-1.4\n")
	rawB := append([]byte(nil), rawA...)
	rawB[100*1024] = 'X' // interior mutation > 64KB from both start and end!

	rA := &Reader{data: rawA}
	rB := &Reader{data: rawB}

	baseOpts := ScanConvertOptions{OCR: &auditMockOCR{}}
	fpA := computeScanCheckpointFingerprint(rA, []int{0}, baseOpts)
	fpB := computeScanCheckpointFingerprint(rB, []int{0}, baseOpts)
	if fpA == fpB {
		t.Error("computeScanCheckpointFingerprint ignored interior bytes > 64KB from ends")
	}

	optsBE := baseOpts
	optsBE.BestEffort = true
	if computeScanCheckpointFingerprint(rA, []int{0}, optsBE) == fpA {
		t.Error("computeScanCheckpointFingerprint ignored BestEffort")
	}

	optsDiffOCR := baseOpts
	optsDiffOCR.OCR = &auditCtxOnlyOCR{}
	if computeScanCheckpointFingerprint(rA, []int{0}, optsDiffOCR) == fpA {
		t.Error("computeScanCheckpointFingerprint ignored OCR engine type")
	}

	if runtime.GOOS != "windows" {
		chk, err := newScanCheckpointer(t.TempDir(), rA, []int{0}, baseOpts)
		if err != nil {
			t.Fatalf("newScanCheckpointer: %v", err)
		}
		st, err := os.Stat(chk.dir)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o700 {
			t.Errorf("checkpoint dir mode = %#o, want 0o700", st.Mode().Perm())
		}
	}

	// 2. All 11 missing options in computeImageBatchCheckpointKey must change the key!
	baseKey := computeImageBatchCheckpointKey(3, "deadbeef", baseOpts)
	mutators := []struct {
		name string
		fn   func(*ScanConvertOptions)
	}{
		{"PDFUA2", func(o *ScanConvertOptions) { o.PDFUA2 = true }},
		{"MRC", func(o *ScanConvertOptions) { o.MRC = true }},
		{"JBIG2", func(o *ScanConvertOptions) { o.JBIG2 = true }},
		{"NormalizeIllumination", func(o *ScanConvertOptions) { o.NormalizeIllumination = true }},
		{"SuppressBleedThrough", func(o *ScanConvertOptions) { o.SuppressBleedThrough = true }},
		{"DescreenHalftone", func(o *ScanConvertOptions) { o.DescreenHalftone = true }},
		{"ReOCRWeakWords", func(o *ScanConvertOptions) { o.ReOCRWeakWords = true }},
		{"OCRDigitalImages", func(o *ScanConvertOptions) { o.OCRDigitalImages = true }},
		{"DetectDiagonalText", func(o *ScanConvertOptions) { o.DetectDiagonalText = true }},
		{"NoVerticalCJK", func(o *ScanConvertOptions) { o.NoVerticalCJK = true }},
		{"BestEffort", func(o *ScanConvertOptions) { o.BestEffort = true }},
	}
	for _, m := range mutators {
		o := baseOpts
		m.fn(&o)
		if k := computeImageBatchCheckpointKey(3, "deadbeef", o); k == baseKey {
			t.Errorf("computeImageBatchCheckpointKey did not change when %s toggled", m.name)
		}
	}
}

// ============================================================================
// Item 8: Clean JBIG2 Resources, Spooled MRC Layers & ReOCR Context Cancellation
// ============================================================================

func TestAuditJBIG2ResourcesMRCSpoolingAndReOCRCancel(t *testing.T) {
	// 1. addJBIG2MaskImage must NOT attach an anonymous mediaSpool or hack colorSpace.
	doc := New()
	doc.Compress = true
	mask := make([]byte, 32*24)
	mask[5*32+5] = 1
	im, err := addJBIG2MaskImage(doc, mask, 32, 24)
	if err != nil {
		t.Fatalf("addJBIG2MaskImage: %v", err)
	}
	if doc.mediaSpool != nil {
		t.Error("addJBIG2MaskImage unexpectedly created an anonymous mediaSpool")
	}
	imgData := doc.images[im.index]
	if !imgData.jbig2 || imgData.colorSpace != "DeviceGray" {
		t.Errorf("unexpected JBIG2 imageData: jbig2=%v colorSpace=%q", imgData.jbig2, imgData.colorSpace)
	}
	p := doc.AddPageSize(PageSize{W: 32, H: 24})
	p.DrawImage(&im, 0, 0, 32, 24)
	r := NewReaderOrFail(t, docBytes(t, doc))
	imgs, err := r.PageImages(0)
	if err != nil || len(imgs) != 1 || imgs[0].Filter != "JBIG2Decode" {
		t.Fatalf("embedded JBIG2 read-back failed: imgs=%+v err=%v", imgs, err)
	}

	// 2. encodeMRCBackdrop handles strided sub-images AND spills mask + fg to mediaSpool.
	brochure := buildSyntheticBrochureImage(440, 500)
	subBrochure := brochure.SubImage(image.Rect(10, 10, 430, 490)).(*image.NRGBA)
	bg := estimatePaperBackground(toNRGBA(subBrochure))

	spDoc := New()
	if err := spDoc.EnableMediaSpool(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer spDoc.Close()
	spPage := spDoc.AddPageSize(A4)
	layers, err := encodeMRCBackdrop(spDoc, subBrochure, bg, 100, 100, 300, true)
	if err != nil {
		t.Fatalf("encodeMRCBackdrop(sub-image + spool): %v", err)
	}
	if layers.usedFallback {
		t.Fatal("expected 3-layer MRC to activate on sub-imaged brochure")
	}
	if len(spDoc.raw) != 0 {
		t.Errorf("expected spooled MRC to keep doc.raw empty (got %d raw objects)", len(spDoc.raw))
	}
	if layers.fgImg == nil || layers.maskImg == nil {
		t.Fatalf("expected spooled MRC fgImg and maskImg to be registered via addImageData")
	}
	for idx, imd := range spDoc.images {
		if len(imd.data) != 0 || imd.spoolLen == 0 {
			t.Errorf("spDoc.images[%d] was not spooled to disk: len(data)=%d spoolLen=%d", idx, len(imd.data), imd.spoolLen)
		}
	}
	drawMRCBackdrop(spPage, layers, A4.W, A4.H)
	rMRC := NewReaderOrFail(t, docBytes(t, spDoc))
	mrcImgs, err := rMRC.PageImages(0)
	if err != nil || len(mrcImgs) != 2 {
		t.Fatalf("spooled MRC PageImages: len=%d err=%v", len(mrcImgs), err)
	}
	if _, ok := rMRC.resolve(mrcImgs[1].stream.dict["Mask"]).(*rawStream); !ok {
		t.Error("spooled MRC foreground missing explicit /Mask stream")
	}

	// 3. ReOCR honors ContextOCREngine and upscaleBicubicNRGBA(nil, ...) is safe.
	if upscaleBicubicNRGBA(nil, 2.5) != nil {
		t.Error("expected upscaleBicubicNRGBA(nil, 2.5) == nil")
	}
	ctxEng := &auditCtxOnlyOCR{}
	words, err := recognizeCropContext(context.Background(), ctxEng, makeBlankPaperCanvas(30, 20, color.NRGBA{255, 255, 255, 255}), 8)
	if err != nil || !ctxEng.ctxCalled || ctxEng.rawCalled || len(words) != 1 || words[0].Text != "CTX_OK" {
		t.Errorf("recognizeCropContext did not prefer ContextOCREngine: ctxCalled=%v rawCalled=%v words=%+v err=%v",
			ctxEng.ctxCalled, ctxEng.rawCalled, words, err)
	}

	// Ensure json import stays used via an embedded report.json round-trip check.
	var repCheck ScanConvertReport
	if b, jerr := json.Marshal(ScanConvertReport{TotalPages: 1}); jerr != nil || json.Unmarshal(b, &repCheck) != nil {
		t.Fatal("report json sanity check failed")
	}
}
