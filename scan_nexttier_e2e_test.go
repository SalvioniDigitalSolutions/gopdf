package gopdf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScanConvertPDFA2uComplianceWithForms(t *testing.T) {
	const imgW, imgH = 600, 800
	sz := PageSize{W: 600, H: 800}

	words := makeLineWords(1, 1, 1, 80, 20, 60, "ARCHIVAL", "RECORD", "2026")
	words = append(words, makeLineWords(2, 1, 1, 140, 14, 60, "Applicant:")...)
	img := makeSyntheticScanPage(imgW, imgH, words)
	// Draw crisp underline blank next to "Applicant:" so DetectForms emits a text field.
	for y := 152; y <= 154; y++ {
		for x := 190; x <= 480; x++ {
			img.SetNRGBA(x, y, color.NRGBA{20, 20, 20, 255})
		}
	}

	pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img}, sz)
	outBytes, rep, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR: &mockLayoutOCR{fn: func(im image.Image) OCRPageLayout {
			return OCRPageLayout{Words: scaleMockWords(words, im, imgW, imgH)}
		}},
		DPI:               72,
		Workers:           1,
		PDFA:              PDFA2u,
		DetectForms:       true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes(PDFA2u): %v", err)
	}
	if rep.PDFA != PDFA2u || !rep.PDFAVerified || !rep.Verified {
		t.Fatalf("expected PDFA=2U PDFAVerified=true Verified=true, got %+v", rep)
	}

	r, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	if issues := r.CheckPDFA(PDFA2u); len(issues) > 0 {
		t.Fatalf("CheckPDFA(2U) reported issues: %v", issues)
	}
	if qpdf, err := exec.LookPath("qpdf"); err == nil {
		tmp := filepath.Join(t.TempDir(), "pdfa2u.pdf")
		if err := os.WriteFile(tmp, outBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(qpdf, "--check", tmp).CombinedOutput(); err != nil {
			t.Errorf("qpdf --check failed on PDF/A-2u output: %v\n%s", err, out)
		}
	}
}

func TestScanConvertStreamMediaEndToEnd(t *testing.T) {
	const imgW, imgH = 600, 800
	sz := PageSize{W: 600, H: 800}

	imgs := make([]*image.NRGBA, 4)
	ocr := &perPageFingerprintOCR{pages: make(map[uint8]func() (OCRPageLayout, error))}
	for i := 0; i < 4; i++ {
		tag := uint8(15 + i*30)
		words := makeLineWords(1, 1, 1, 120, 18, 60, "SPOOL", "STREAM", fmt.Sprintf("ARCHIVE_%d", i+1))
		img := makeSyntheticScanPage(imgW, imgH, words)
		stampPageTag(img, tag)
		imgs[i] = img
		wCopy := words
		ocr.pages[tag] = func() (OCRPageLayout, error) {
			return OCRPageLayout{Words: wCopy}, nil
		}
	}

	dir := t.TempDir()
	spoolDir := filepath.Join(dir, "spool")
	if err := os.MkdirAll(spoolDir, 0o755); err != nil {
		t.Fatal(err)
	}
	inPath := filepath.Join(dir, "in.pdf")
	outPath := filepath.Join(dir, "out.pdf")
	if err := os.WriteFile(inPath, wrapSyntheticScanPages(t, imgs, sz), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := ConvertScannedFileContext(context.Background(), inPath, outPath, ScanConvertOptions{
		OCR:               ocr,
		DPI:               72,
		Workers:           2,
		BatchSize:         2,
		StreamMedia:       true,
		SpoolTempDir:      spoolDir,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedFileContext(StreamMedia): %v", err)
	}
	if !rep.Verified || rep.TotalPages != 4 {
		t.Fatalf("unexpected report: %+v", rep)
	}

	// Spool temp directory MUST be empty (temp file cleanly unlinked on Close).
	entries, err := os.ReadDir(spoolDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("expected spool temp file cleaned up, found lingering entries: %v", entries)
	}

	r, err := Open(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if r.NumPages() != 4 {
		t.Fatalf("NumPages = %d, want 4", r.NumPages())
	}
	for i := 0; i < 4; i++ {
		txt, _ := r.PageText(i)
		want := fmt.Sprintf("ARCHIVE_%d", i+1)
		if !strings.Contains(txt, want) {
			t.Errorf("page %d missing %q: %q", i+1, want, txt)
		}
	}
}

type blockingContextOCR struct {
	started chan struct{}
}

func (b *blockingContextOCR) Recognize(img image.Image) ([]OCRWord, error) {
	return nil, nil
}

func (b *blockingContextOCR) RecognizeLayoutContext(ctx context.Context, img image.Image) (OCRPageLayout, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return OCRPageLayout{}, ctx.Err()
}

func TestScanConvertContextCancellation(t *testing.T) {
	const imgW, imgH = 600, 800
	sz := PageSize{W: 600, H: 800}
	img := makeSyntheticScanPage(imgW, imgH, makeLineWords(1, 1, 1, 120, 18, 60, "CANCEL", "ME"))
	pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img}, sz)

	// 1. Pre-canceled context returns immediately.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if _, _, err := ConvertScannedBytesContext(preCtx, pdfBytes, ScanConvertOptions{
		OCR: &blockingContextOCR{started: make(chan struct{}, 1)},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled ctx err = %v, want context.Canceled", err)
	}

	// 2. Mid-flight cancellation interrupts OCR and cleans up spool file.
	spoolDir := filepath.Join(t.TempDir(), "spool")
	_ = os.MkdirAll(spoolDir, 0o755)
	ctx, cancel := context.WithCancel(context.Background())
	eng := &blockingContextOCR{started: make(chan struct{}, 1)}
	go func() {
		select {
		case <-eng.started:
			cancel()
		case <-time.After(5 * time.Second):
			cancel()
		}
	}()

	_, _, err := ConvertScannedBytesContext(ctx, pdfBytes, ScanConvertOptions{
		OCR:               eng,
		DPI:               72,
		Workers:           1,
		StreamMedia:       true,
		SpoolTempDir:      spoolDir,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight cancel err = %v, want context.Canceled", err)
	}
	if entries, _ := os.ReadDir(spoolDir); len(entries) != 0 {
		t.Errorf("canceled conversion leaked spool files: %v", entries)
	}
}

func TestScanConvertSplitSpreadsDewarpAndCleanBorders(t *testing.T) {
	// A. SplitSpreads: 1-page landscape 2-up book spread -> 2 upright pages.
	t.Run("SplitSpreads", func(t *testing.T) {
		const sw, sh = 1000, 700
		spread := image.NewNRGBA(image.Rect(0, 0, sw, sh))
		for i := 0; i < len(spread.Pix); i += 4 {
			spread.Pix[i], spread.Pix[i+1], spread.Pix[i+2], spread.Pix[i+3] = 250, 250, 250, 255
		}
		// Paint left page text bars (x=70..410) and right page text bars (x=590..930),
		// leaving a crisp white center book gutter at x=450..550!
		ink := color.NRGBA{20, 20, 20, 255}
		for row := 0; row < 12; row++ {
			y0 := 80 + row*45
			for y := y0; y < y0+14; y++ {
				for x := 70; x < 410; x++ {
					if x%7 < 3 {
						spread.SetNRGBA(x, y, ink)
					}
				}
				for x := 590; x < 930; x++ {
					if x%7 < 3 {
						spread.SetNRGBA(x, y, ink)
					}
				}
			}
		}

		pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{spread}, PageSize{W: 1000, H: 700})
		mockOCR := &mockLayoutOCR{fn: func(im image.Image) OCRPageLayout {
			b := im.Bounds()
			return OCRPageLayout{
				Words: scaleMockWords(makeLineWords(1, 1, 1, 100, 20, 80, "BOOK", "HALF", "PAGE"), im, b.Dx(), b.Dy()),
			}
		}}

		outBytes, rep, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
			OCR:               mockOCR,
			DPI:               72,
			Workers:           1,
			SplitSpreads:      true,
			NoEmbedFonts:      true,
			NoDeskew:          true,
			NoAutoRotate:      true,
			NoVerticalMargins: true,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(SplitSpreads): %v", err)
		}
		if rep.SpreadsSplit != 1 || rep.TotalPages != 2 {
			t.Fatalf("expected SpreadsSplit=1 TotalPages=2, got spreads=%d pages=%d", rep.SpreadsSplit, rep.TotalPages)
		}
		if rep.Pages[0].SpreadHalf != 1 || rep.Pages[1].SpreadHalf != 2 {
			t.Errorf("SpreadHalf = (%d, %d), want (1, 2)", rep.Pages[0].SpreadHalf, rep.Pages[1].SpreadHalf)
		}
		r, err := NewReader(outBytes)
		if err != nil || r.NumPages() != 2 {
			t.Fatalf("output reader NumPages=%d err=%v", r.NumPages(), err)
		}
	})

	// B. CleanBorders: flatbed black edges + 3 binder punch holes cleaned cleanly.
	t.Run("CleanBorders", func(t *testing.T) {
		const w, h = 600, 800
		words := makeLineWords(1, 1, 1, 160, 18, 120, "CLEAN", "BORDERS", "DOCUMENT")
		img := makeSyntheticScanPage(w, h, words)
		black := color.NRGBA{10, 10, 10, 255}
		// Black top & left flatbed borders (20px thick).
		for y := 0; y < 20; y++ {
			for x := 0; x < w; x++ {
				img.SetNRGBA(x, y, black)
			}
		}
		for y := 0; y < h; y++ {
			for x := 0; x < 18; x++ {
				img.SetNRGBA(x, y, black)
			}
		}
		// 3 binder punch holes along left margin at x=36, y=180, 400, 620 (radius 11).
		for _, cy := range []int{180, 400, 620} {
			for y := cy - 11; y <= cy+11; y++ {
				for x := 36 - 11; x <= 36+11; x++ {
					dx, dy := x-36, y-cy
					if dx*dx+dy*dy <= 11*11 {
						img.SetNRGBA(x, y, black)
					}
				}
			}
		}
		pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img}, PageSize{W: w, H: h})
		_, rep, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
			OCR: &mockLayoutOCR{fn: func(im image.Image) OCRPageLayout {
				return OCRPageLayout{Words: scaleMockWords(words, im, w, h)}
			}},
			DPI:               72,
			Workers:           1,
			CleanBorders:      true,
			NoEmbedFonts:      true,
			NoDeskew:          true,
			NoAutoRotate:      true,
			NoVerticalMargins: true,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(CleanBorders): %v", err)
		}
		if rep.Pages[0].ArtifactsCleaned < 4 {
			t.Errorf("expected >= 4 scanner artifacts cleaned (borders + 3 punches), got %d", rep.Pages[0].ArtifactsCleaned)
		}
	})

	// C. DewarpPerspective: trapezoidal document quad on dark desk triggers dewarping.
	t.Run("DewarpPerspective", func(t *testing.T) {
		const w, h = 600, 800
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		// Dark desk background
		for i := 0; i < len(img.Pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 28, 30, 34, 255
		}
		// Paint bright white trapezoidal page quad: TL(110,60), TR(490,60), BR(550,740), BL(50,740).
		for y := 60; y <= 740; y++ {
			frac := float64(y-60) / 680.0
			xL := int(110.0*(1-frac) + 50.0*frac)
			xR := int(490.0*(1-frac) + 550.0*frac)
			for x := xL; x <= xR; x++ {
				img.SetNRGBA(x, y, color.NRGBA{248, 248, 248, 255})
			}
		}
		pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img}, PageSize{W: w, H: h})
		_, rep, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
			OCR:               &mockLayoutOCR{fn: func(image.Image) OCRPageLayout { return OCRPageLayout{} }},
			DPI:               72,
			Workers:           1,
			DewarpPerspective: true,
			NoEmbedFonts:      true,
			NoDeskew:          true,
			NoAutoRotate:      true,
			NoVerticalMargins: true,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(DewarpPerspective): %v", err)
		}
		if !rep.Pages[0].Dewarped {
			t.Errorf("expected Pages[0].Dewarped == true for trapezoidal page on dark desk")
		}
	})
}

func TestScanConvertKeyValuesLowConfHighlightsHTMLAndLigatures(t *testing.T) {
	const imgW, imgH = 600, 800
	sz := PageSize{W: 600, H: 800}

	var words []OCRLayoutWord
	words = append(words, makeLineWords(1, 1, 1, 60, 22, 60, "INVOICE", "SUMMARY")...)
	words = append(words, makeLineWords(2, 1, 1, 110, 13, 60, "Invoice", "Number:", "INV-2026-991")...)
	words = append(words, makeLineWords(3, 1, 1, 136, 13, 60, "Total", "Due:", "$4,250.00")...)
	// Wrapped paragraph with typographic ligature & line-end hyphen + one low-confidence word!
	words = append(words, makeLineWords(4, 1, 1, 180, 13, 60, "Automated", "local", "ef\uFB01-")...)
	line2 := makeLineWords(4, 1, 2, 200, 13, 60, "ciency", "uncertainword", "verified.")
	line2[1].Confidence = 0.42 // triggers LowConfidenceWords + yellow PDF Highlight!
	words = append(words, line2...)

	// 3-column ruled table with a spanning ColSpan=2 header ("Consolidated") across cols 1..2!
	// Columns: col0=[50..210], col1=[210..370], col2=[370..530]
	// Rows: row0=[268..300], row1=[300..332], row2=[332..364]
	words = append(words,
		OCRLayoutWord{OCRWord: OCRWord{Text: "Item", X: 65, Y: 278, W: 60, H: 13, Confidence: 0.96}, Block: 10, Paragraph: 1, Line: 1, WordNum: 1},
		OCRLayoutWord{OCRWord: OCRWord{Text: "Consolidated", X: 250, Y: 278, W: 220, H: 13, Confidence: 0.96}, Block: 11, Paragraph: 1, Line: 1, WordNum: 1},
		// Row 1
		OCRLayoutWord{OCRWord: OCRWord{Text: "Alpha", X: 65, Y: 310, W: 60, H: 13, Confidence: 0.96}, Block: 12, Paragraph: 1, Line: 1, WordNum: 1},
		OCRLayoutWord{OCRWord: OCRWord{Text: "100", X: 230, Y: 310, W: 60, H: 13, Confidence: 0.96}, Block: 13, Paragraph: 1, Line: 1, WordNum: 1},
		OCRLayoutWord{OCRWord: OCRWord{Text: "200", X: 390, Y: 310, W: 60, H: 13, Confidence: 0.96}, Block: 14, Paragraph: 1, Line: 1, WordNum: 1},
		// Row 2
		OCRLayoutWord{OCRWord: OCRWord{Text: "Beta", X: 65, Y: 342, W: 60, H: 13, Confidence: 0.96}, Block: 15, Paragraph: 1, Line: 1, WordNum: 1},
		OCRLayoutWord{OCRWord: OCRWord{Text: "300", X: 230, Y: 342, W: 60, H: 13, Confidence: 0.96}, Block: 16, Paragraph: 1, Line: 1, WordNum: 1},
		OCRLayoutWord{OCRWord: OCRWord{Text: "400", X: 390, Y: 342, W: 60, H: 13, Confidence: 0.96}, Block: 17, Paragraph: 1, Line: 1, WordNum: 1},
	)

	img := makeSyntheticScanPage(imgW, imgH, words)
	// Paint crisp ruled table borders: 4 horizontal lines (y=268, 300, 332, 364),
	// full vertical lines at x=50, 210, 530, and body-only vertical line at x=370 (y=300..364)
	// leaving header cols 1..2 unsplit!
	ruleCol := color.NRGBA{25, 25, 25, 255}
	for _, ry := range []int{268, 300, 332, 364} {
		for y := ry; y <= ry+1; y++ {
			for x := 50; x <= 530; x++ {
				img.SetNRGBA(x, y, ruleCol)
			}
		}
	}
	for _, rx := range []int{50, 210, 530} {
		for y := 268; y <= 365; y++ {
			for x := rx; x <= rx+1; x++ {
				img.SetNRGBA(x, y, ruleCol)
			}
		}
	}
	for y := 300; y <= 365; y++ {
		for x := 370; x <= 371; x++ {
			img.SetNRGBA(x, y, ruleCol)
		}
	}
	pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img}, sz)

	outBytes, rep, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR: &mockLayoutOCR{fn: func(im image.Image) OCRPageLayout {
			return OCRPageLayout{Words: scaleMockWords(words, im, imgW, imgH)}
		}},
		DPI:                    72,
		Workers:                1,
		HighlightLowConfidence: true,
		ReviewConfidence:       0.65,
		NoEmbedFonts:           true,
		NoDeskew:               true,
		NoAutoRotate:           true,
		NoVerticalMargins:      true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}

	// 1. Key-value extraction
	kvMap := make(map[string]string)
	for _, kv := range rep.Pages[0].KeyValues {
		kvMap[kv.Key] = kv.Value
	}
	if kvMap["Invoice Number"] != "INV-2026-991" || kvMap["Total Due"] != "$4,250.00" {
		t.Errorf("KeyValues mismatch: got %+v", rep.Pages[0].KeyValues)
	}

	// 2. Low-confidence QA list + PDF Highlight annotation
	if rep.TotalLowConfidence < 1 || len(rep.Pages[0].LowConfidenceWords) < 1 {
		t.Fatalf("expected >= 1 low-confidence word, got %+v", rep.Pages[0].LowConfidenceWords)
	}
	r, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatal(err)
	}
	foundHighlight := false
	for _, a := range annots {
		if a.Type == AnnotHighlight && strings.Contains(a.Contents, "uncertainword") {
			foundHighlight = true
			break
		}
	}
	if !foundHighlight {
		t.Errorf("expected yellow PDF Highlight review annotation for uncertainword, got annots=%+v", annots)
	}

	// 3. Ligature + wrapped-hyphen cleanup + ColSpan in HTML5 and Markdown!
	htmlOut := rep.HTML()
	if !strings.Contains(htmlOut, "<!DOCTYPE html>") || !strings.Contains(htmlOut, "efficiency") {
		t.Errorf("HTML missing cleaned 'efficiency' or DOCTYPE:\n%s", htmlOut)
	}
	if !strings.Contains(htmlOut, `colspan="2"`) {
		t.Errorf("HTML missing merged colspan=\"2\" table cell:\n%s", htmlOut)
	}
	mdOut := rep.Markdown()
	if !strings.Contains(mdOut, "efficiency") {
		t.Errorf("Markdown missing cleaned 'efficiency':\n%s", mdOut)
	}

	// 4. Tagged PDF /StructTreeRoot must emit /ColSpan 2 attribute!
	if !bytes.Contains(outBytes, []byte("ColSpan")) {
		// Note: with CompressObjects=true, dict objects live inside /ObjStm, so inspect via Reader!
		hasColSpan := structTreeHasAttr(r, "ColSpan")
		if !hasColSpan {
			t.Errorf("expected /ColSpan attribute in /StructTreeRoot")
		}
	}
}

func structTreeHasAttr(r *Reader, attrKey Name) bool {
	cat := r.Catalog()
	if cat == nil {
		return false
	}
	stRoot, ok := r.resolve(cat["StructTreeRoot"]).(Dict)
	if !ok {
		return false
	}
	found := false
	var walk func(v any)
	walk = func(v any) {
		if found {
			return
		}
		switch node := r.resolve(v).(type) {
		case Dict:
			if a, ok := r.resolve(node["A"]).(Dict); ok {
				if _, ok := a[attrKey]; ok {
					found = true
					return
				}
			}
			if k := node["K"]; k != nil {
				walk(k)
			}
		case Array:
			for _, elem := range node {
				walk(elem)
			}
		}
	}
	walk(stRoot["K"])
	return found
}
