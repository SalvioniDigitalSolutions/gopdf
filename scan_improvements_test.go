package gopdf

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// makeSyntheticScanPage creates a crisp white NRGBA raster with dark glyph-like
// ink blocks at every provided OCRLayoutWord rectangle so analyzeOCRWords,
// buildPageLayout, and inpainting treat them as authentic scanned ink.
func makeSyntheticScanPage(w, h int, words []OCRLayoutWord) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = 252
		img.Pix[i+1] = 252
		img.Pix[i+2] = 252
		img.Pix[i+3] = 255
	}
	ink := color.NRGBA{20, 20, 20, 255}
	for _, wd := range words {
		// Paint crisp stroke-like vertical bars inside each word box so ink
		// sampling, cap-height measurement, and stroke-width estimators see
		// realistic glyph pixels.
		x0 := max(0, wd.X+1)
		y0 := max(0, wd.Y+1)
		x1 := min(w-1, wd.X+wd.W-1)
		y1 := min(h-1, wd.Y+wd.H-1)
		if x1 <= x0 || y1 <= y0 {
			continue
		}
		for x := x0; x <= x1; x++ {
			bar := (x-x0)%6 < 2
			for y := y0; y <= y1; y++ {
				if bar || y == y0 || y == y0+1 || y == (y0+y1)/2 {
					img.SetNRGBA(x, y, ink)
				}
			}
		}
	}
	return img
}

func wrapSyntheticScanPages(t *testing.T, pages []*image.NRGBA, sz PageSize) []byte {
	t.Helper()
	doc := New()
	for _, img := range pages {
		p := doc.AddPageSize(sz)
		im, err := doc.AddImage(img)
		if err != nil {
			t.Fatalf("AddImage: %v", err)
		}
		p.DrawImage(im, 0, 0, sz.W, sz.H)
	}
	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	return buf.Bytes()
}

// perPageFingerprintOCR distinguishes pages via a unique small RGB color patch
// in the top-left corner (0..8, 0..8) — making parallel & sliding-batch mock
// OCR 100% deterministic regardless of goroutine scheduling order.
type perPageFingerprintOCR struct {
	pages map[uint8]func() (OCRPageLayout, error)
}

func stampPageTag(img *image.NRGBA, tag uint8) {
	// Stamp an 8-bit black/white barcode in the bottom-right corner
	// (x = 90%..98% of width, y = 96%..98% of height) so it survives both
	// illumination normalization and low-DPI upscaling deterministically.
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	y0 := int(float64(h) * 0.96)
	y1 := int(float64(h) * 0.985)
	for bit := 0; bit < 8; bit++ {
		c := color.NRGBA{252, 252, 252, 255}
		if (tag>>uint(bit))&1 != 0 {
			c = color.NRGBA{15, 15, 15, 255}
		}
		x0 := int(float64(w) * (0.86 + float64(bit)*0.015))
		x1 := int(float64(w) * (0.86 + float64(bit+1)*0.015))
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				if x >= 0 && x < w && y >= 0 && y < h {
					img.SetNRGBA(x, y, c)
				}
			}
		}
	}
}

func readPageTag(img image.Image) uint8 {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	cy := b.Min.Y + int(float64(h)*0.972)
	var tag uint8
	for bit := 0; bit < 8; bit++ {
		cx := b.Min.X + int(float64(w)*(0.8675+float64(bit)*0.015))
		r, g, bl, _ := img.At(cx, cy).RGBA()
		lum := (r>>8 + g>>8 + bl>>8) / 3
		if lum < 128 {
			tag |= 1 << uint(bit)
		}
	}
	return tag
}

func scaleMockWords(words []OCRLayoutWord, img image.Image, baseW, baseH int) []OCRLayoutWord {
	b := img.Bounds()
	sx := float64(b.Dx()) / float64(baseW)
	sy := float64(b.Dy()) / float64(baseH)
	out := make([]OCRLayoutWord, len(words))
	for i, wd := range words {
		wd.X = int(float64(wd.X)*sx + 0.5)
		wd.Y = int(float64(wd.Y)*sy + 0.5)
		wd.W = max(1, int(float64(wd.W)*sx+0.5))
		wd.H = max(1, int(float64(wd.H)*sy+0.5))
		out[i] = wd
	}
	return out
}

func (m *perPageFingerprintOCR) Recognize(img image.Image) ([]OCRWord, error) {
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

func (m *perPageFingerprintOCR) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	tag := readPageTag(img)
	if fn, ok := m.pages[tag]; ok {
		lay, err := fn()
		if err != nil {
			return OCRPageLayout{}, err
		}
		lay.Words = scaleMockWords(lay.Words, img, 600, 800)
		return lay, nil
	}
	return OCRPageLayout{}, nil
}

func makeLineWords(block, para, line, y, h int, startX int, texts ...string) []OCRLayoutWord {
	x := startX
	out := make([]OCRLayoutWord, 0, len(texts))
	for i, txt := range texts {
		w := max(18, len([]rune(txt))*int(float64(h)*0.55))
		out = append(out, OCRLayoutWord{
			OCRWord: OCRWord{
				Text:       txt,
				X:          x,
				Y:          y,
				W:          w,
				H:          h,
				Confidence: 0.96,
			},
			Block:     block,
			Paragraph: para,
			Line:      line,
			WordNum:   i + 1,
		})
		x += w + max(8, h/3)
	}
	return out
}

func TestScanConvertSlidingBatchParity(t *testing.T) {
	const (
		imgW, imgH = 600, 800
		nPages     = 7
	)
	sz := PageSize{W: 600, H: 800}
	imgs := make([]*image.NRGBA, nPages)
	ocr := &perPageFingerprintOCR{pages: make(map[uint8]func() (OCRPageLayout, error))}

	for i := 0; i < nPages; i++ {
		tag := uint8(10 + i*20)
		words := makeLineWords(1, 1, 1, 120, 18, 60, "SLIDING", "BATCH", fmt.Sprintf("PAGE_%02d", i+1))
		words = append(words, makeLineWords(1, 1, 2, 150, 18, 60, "Bounded", "memory", "pipeline", "verified.")...)
		img := makeSyntheticScanPage(imgW, imgH, words)
		stampPageTag(img, tag)
		imgs[i] = img
		wCopy := words
		ocr.pages[tag] = func() (OCRPageLayout, error) {
			return OCRPageLayout{Words: wCopy}, nil
		}
	}
	pdfBytes := wrapSyntheticScanPages(t, imgs, sz)

	var progMu sync.Mutex
	seenProg := make(map[int]bool)

	outSmall, repSmall, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR:               ocr,
		DPI:               72,
		Workers:           3,
		BatchSize:         2,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
		Progress: func(idx, total int, _ PageConvertReport) {
			progMu.Lock()
			defer progMu.Unlock()
			if total != nPages {
				t.Errorf("Progress total = %d, want %d", total, nPages)
			}
			seenProg[idx] = true
		},
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes(BatchSize=2): %v", err)
	}
	if len(seenProg) != nPages {
		t.Fatalf("Progress fired for %d pages, want %d", len(seenProg), nPages)
	}

	outSingle, repSingle, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR:               ocr,
		DPI:               72,
		Workers:           1,
		BatchSize:         16,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes(BatchSize=16): %v", err)
	}

	if repSmall.TotalPages != nPages || repSingle.TotalPages != nPages {
		t.Fatalf("TotalPages mismatch: small=%d single=%d", repSmall.TotalPages, repSingle.TotalPages)
	}
	if repSmall.TotalWords != repSingle.TotalWords || !repSmall.Verified {
		t.Fatalf("TotalWords/Verified mismatch: small=%+v single=%+v", repSmall, repSingle)
	}

	rSmall, err := NewReader(outSmall)
	if err != nil {
		t.Fatal(err)
	}
	rSingle, err := NewReader(outSingle)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < nPages; i++ {
		t1, _ := rSmall.PageText(i)
		t2, _ := rSingle.PageText(i)
		wantToken := fmt.Sprintf("PAGE_%02d", i+1)
		if !strings.Contains(t1, wantToken) {
			t.Errorf("page %d missing %q in sliding-batch output: %q", i+1, wantToken, t1)
		}
		if strings.TrimSpace(t1) != strings.TrimSpace(t2) {
			t.Errorf("page %d parity mismatch:\nBatchSize=2:  %q\nBatchSize=16: %q", i+1, t1, t2)
		}
	}
}

func TestScanConvertPageRangeAndOutlines(t *testing.T) {
	doc := New()
	pages := make([]*Page, 5)
	for i := 0; i < 5; i++ {
		p := doc.AddPageSize(Letter)
		p.SetFont(Helvetica, 14)
		p.Text(72, 100, fmt.Sprintf("Digital Chapter %d body content with enough characters to stay digital.", i+1))
		pages[i] = p
		doc.AddOutline(nil, fmt.Sprintf("Chapter %d", i+1), p, 72)
	}
	var srcBuf bytes.Buffer
	if _, err := doc.WriteTo(&srcBuf); err != nil {
		t.Fatal(err)
	}

	outBytes, rep, err := ConvertScannedBytes(srcBuf.Bytes(), ScanConvertOptions{
		PageRange: "2-3,5",
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes(PageRange): %v", err)
	}
	if rep.TotalPages != 3 || !rep.Verified {
		t.Fatalf("rep.TotalPages=%d Verified=%v, want 3 / true", rep.TotalPages, rep.Verified)
	}
	wantSrcPages := []int{1, 2, 4}
	r, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	if r.NumPages() != 3 {
		t.Fatalf("output NumPages = %d, want 3", r.NumPages())
	}
	for outIdx, srcIdx := range wantSrcPages {
		if rep.Pages[outIdx].Page != srcIdx {
			t.Errorf("Pages[%d].Page = %d, want %d", outIdx, rep.Pages[outIdx].Page, srcIdx)
		}
		txt, _ := r.PageText(outIdx)
		want := fmt.Sprintf("Chapter %d", srcIdx+1)
		if !strings.Contains(txt, want) {
			t.Errorf("output page %d missing %q: %q", outIdx, want, txt)
		}
	}

	// Verify only kept chapters remain in /Outlines and resolve cleanly.
	titles := collectOutlineTitles(r)
	wantTitles := []string{"Chapter 2", "Chapter 3", "Chapter 5"}
	if strings.Join(titles, "|") != strings.Join(wantTitles, "|") {
		t.Errorf("remapped outline titles = %v, want %v", titles, wantTitles)
	}

	// Invalid page range must fail clearly.
	if _, _, err := ConvertScannedBytes(srcBuf.Bytes(), ScanConvertOptions{PageRange: "9-10"}); err == nil {
		t.Error("expected error for out-of-range PageRange 9-10")
	}
}

func TestScanConvertBestEffortRecovery(t *testing.T) {
	const imgW, imgH = 600, 800
	sz := PageSize{W: 600, H: 800}

	w1 := makeLineWords(1, 1, 1, 120, 18, 60, "FIRST", "PAGE", "CLEANLY", "CONVERTED")
	w2 := makeLineWords(1, 1, 1, 120, 18, 60, "SECOND", "PAGE", "TRIGGERS", "PANIC")
	w3 := makeLineWords(1, 1, 1, 120, 18, 60, "THIRD", "PAGE", "TRIGGERS", "ERROR")
	w4 := makeLineWords(1, 1, 1, 120, 18, 60, "FOURTH", "PAGE", "STILL", "SUCCEEDS")

	img1 := makeSyntheticScanPage(imgW, imgH, w1)
	img2 := makeSyntheticScanPage(imgW, imgH, w2)
	img3 := makeSyntheticScanPage(imgW, imgH, w3)
	img4 := makeSyntheticScanPage(imgW, imgH, w4)
	stampPageTag(img1, 20)
	stampPageTag(img2, 60)
	stampPageTag(img3, 100)
	stampPageTag(img4, 140)
	pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img1, img2, img3, img4}, sz)

	ocr := &perPageFingerprintOCR{
		pages: map[uint8]func() (OCRPageLayout, error){
			20:  func() (OCRPageLayout, error) { return OCRPageLayout{Words: w1}, nil },
			60:  func() (OCRPageLayout, error) { panic("simulated codec crash on page 2") },
			100: func() (OCRPageLayout, error) { return OCRPageLayout{}, errors.New("simulated OCR timeout on page 3") },
			140: func() (OCRPageLayout, error) { return OCRPageLayout{Words: w4}, nil },
		},
	}

	// Strict mode must fail on page 3's OCR error without swallowing it.
	if _, _, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR:               ocr,
		DPI:               72,
		Workers:           1,
		PageRange:         "3",
		BestEffort:        false,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
	}); err == nil || !strings.Contains(err.Error(), "simulated OCR timeout") {
		t.Fatalf("expected OCR timeout error in strict mode, got %v", err)
	}

	// BestEffort mode must catch both the panic (page 2) and error (page 3),
	// preserve their original pages via ImportPage, and convert pages 1 & 4 cleanly.
	outBytes, rep, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR:               ocr,
		DPI:               72,
		Workers:           2,
		BatchSize:         2,
		BestEffort:        true,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes(BestEffort=true): %v", err)
	}
	if rep.TotalPages != 4 || !rep.Verified {
		t.Fatalf("TotalPages=%d Verified=%v, want 4 / true", rep.TotalPages, rep.Verified)
	}
	if rep.Pages[0].FallbackPreserved || rep.Pages[3].FallbackPreserved {
		t.Errorf("pages 1 and 4 should convert cleanly without fallback: p0=%+v p3=%+v", rep.Pages[0], rep.Pages[3])
	}
	if !rep.Pages[1].FallbackPreserved || len(rep.Pages[1].Warnings) == 0 ||
		!strings.Contains(strings.Join(rep.Pages[1].Warnings, " "), "simulated codec crash") {
		t.Errorf("page 2 expected FallbackPreserved with panic warning, got %+v", rep.Pages[1])
	}
	if !rep.Pages[2].FallbackPreserved || len(rep.Pages[2].Warnings) == 0 ||
		!strings.Contains(strings.Join(rep.Pages[2].Warnings, " "), "simulated OCR timeout") {
		t.Errorf("page 3 expected FallbackPreserved with error warning, got %+v", rep.Pages[2])
	}

	r, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	t0, _ := r.PageText(0)
	t3, _ := r.PageText(3)
	if !strings.Contains(t0, "CLEANLY CONVERTED") || !strings.Contains(t3, "STILL SUCCEEDS") {
		t.Errorf("expected converted text on pages 1 & 4, got p1=%q p4=%q", t0, t3)
	}
	// Pages 2 and 3 must still contain their preserved original scan image!
	if imgs2, _ := r.PageImages(1); len(imgs2) == 0 {
		t.Errorf("fallback page 2 lost its original image")
	}
	if imgs3, _ := r.PageImages(2); len(imgs3) == 0 {
		t.Errorf("fallback page 3 lost its original image")
	}
}

func TestScanConvertHybridTrueVectorPreservation(t *testing.T) {
	const imgW, imgH = 600, 800
	sz := PageSize{W: 600, H: 800}

	scannedWords := makeLineWords(1, 1, 1, 220, 18, 60, "SCANNED", "BODY", "CONTRACT", "CLAUSE")
	scanImg := makeSyntheticScanPage(imgW, imgH, scannedWords)

	// Build a true hybrid PDF: full-page scan image + born-digital Bates header
	// (> 20 visible chars) + crisp green vector line + clickable URI link!
	doc := New()
	p := doc.AddPageSize(sz)
	im, err := doc.AddImage(scanImg)
	if err != nil {
		t.Fatal(err)
	}
	p.DrawImage(im, 0, 0, sz.W, sz.H)
	p.SetStrokeColor(RGB(0, 150, 60))
	p.SetLineWidth(2)
	p.Line(50, 72, 550, 72)
	p.SetFont(HelveticaBold, 11)
	p.SetFillColor(RGB(180, 20, 20))
	p.Text(60, 56, "BATES-2026-HYBRID-0099 CONFIDENTIAL RECORD")
	p.LinkURL(60, 44, 260, 16, "https://legal.example.org/bates/0099")

	var srcBuf bytes.Buffer
	if _, err := doc.WriteTo(&srcBuf); err != nil {
		t.Fatal(err)
	}

	// Mock OCR returns BOTH the scanned body words AND a duplicate hit right on
	// top of the Bates stamp to verify filterWordsOverlappingDigital strips it!
	dupBates := makeLineWords(2, 1, 1, 44, 14, 60, "BATES-2026-HYBRID-0099", "CONFIDENTIAL")
	allWords := append(append([]OCRLayoutWord(nil), scannedWords...), dupBates...)
	ocr := &mockLayoutOCR{fn: func(img image.Image) OCRPageLayout {
		return OCRPageLayout{Words: scaleMockWords(allWords, img, imgW, imgH)}
	}}

	outBytes, rep, err := ConvertScannedBytes(srcBuf.Bytes(), ScanConvertOptions{
		OCR:               ocr,
		DPI:               72,
		Workers:           1,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes(hybrid): %v", err)
	}
	if rep.Pages[0].Kind != PageHybrid {
		t.Fatalf("Kind = %s, want hybrid", rep.Pages[0].Kind)
	}
	if !rep.Pages[0].HybridPreserved {
		t.Fatalf("expected HybridPreserved == true, got false: %+v", rep.Pages[0])
	}

	r, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(txt, "SCANNED BODY CONTRACT CLAUSE") {
		t.Errorf("missing converted scanned text: %q", txt)
	}
	if cnt := strings.Count(txt, "BATES-2026-HYBRID-0099"); cnt != 1 {
		t.Errorf("digital Bates stamp count = %d, want exactly 1 (zero duplication); text=%q", cnt, txt)
	}
	// Original URI link annotation must survive verbatim!
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatal(err)
	}
	foundLink := false
	for _, a := range annots {
		if a.URL == "https://legal.example.org/bates/0099" {
			foundLink = true
			break
		}
	}
	if !foundLink {
		t.Errorf("original hybrid URI link did not survive preservation; annots=%+v", annots)
	}

	// Verify opt-out NoPreserveHybridVectors disables hybrid vector preservation.
	_, repOptOut, err := ConvertScannedBytes(srcBuf.Bytes(), ScanConvertOptions{
		OCR:                     ocr,
		DPI:                     72,
		Workers:                 1,
		NoEmbedFonts:            true,
		NoDeskew:                true,
		NoAutoRotate:            true,
		NoVerticalMargins:       true,
		NoPreserveHybridVectors: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes(NoPreserveHybridVectors): %v", err)
	}
	if repOptOut.Pages[0].HybridPreserved {
		t.Errorf("expected HybridPreserved == false when NoPreserveHybridVectors is true")
	}
}

func TestScanConvertNestedStructTreeAndAutoBookmarks(t *testing.T) {
	const imgW, imgH = 600, 800
	sz := PageSize{W: 600, H: 800}

	var words []OCRLayoutWord
	// H1 heading (large font)
	words = append(words, makeLineWords(1, 1, 1, 60, 26, 60, "ANNUAL", "FINANCIAL", "REVIEW")...)
	// H2 heading (1.33x body -> classified as H2)
	words = append(words, makeLineWords(2, 1, 1, 118, 16, 60, "Executive", "Summary")...)
	// Body paragraph (12pt baseline)
	words = append(words, makeLineWords(3, 1, 1, 160, 12, 60, "Revenue", "grew", "steadily", "across", "every", "region", "this", "year.")...)
	// Bulleted list items
	words = append(words, makeLineWords(4, 1, 1, 200, 12, 60, "-", "Expanded", "local", "processing", "coverage")...)
	words = append(words, makeLineWords(4, 2, 1, 224, 12, 60, "-", "Zero", "cloud", "dependencies", "required")...)
	// Borderless aligned 3-column x 3-row table
	tableY := []int{280, 308, 336}
	tableRows := [][3]string{
		{"Region", "Quarter", "Revenue"},
		{"Europe", "Q1", "12400"},
		{"Americas", "Q2", "18900"},
	}
	colX := []int{60, 230, 400}
	for rIdx, row := range tableRows {
		for cIdx, cell := range row {
			words = append(words, OCRLayoutWord{
				OCRWord: OCRWord{
					Text:       cell,
					X:          colX[cIdx],
					Y:          tableY[rIdx],
					W:          72,
					H:          12,
					Confidence: 0.96,
				},
				Block:     10 + rIdx*3 + cIdx,
				Paragraph: 1,
				Line:      1,
				WordNum:   1,
			})
		}
	}

	img := makeSyntheticScanPage(imgW, imgH, words)
	pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img}, sz)

	outBytes, rep, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR: &mockLayoutOCR{fn: func(img image.Image) OCRPageLayout {
			return OCRPageLayout{Words: scaleMockWords(words, img, imgW, imgH)}
		}},
		DPI:               72,
		Workers:           1,
		GenerateOutlines:  true,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}
	if !rep.Verified || rep.TotalTables < 1 {
		t.Fatalf("expected verified output with >=1 table, got %+v", rep)
	}

	r, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}

	// Verify nested /StructTreeRoot has /Table -> /TR -> (/TH|/TD) and /L -> /LI!
	roles := collectStructTreeRoles(r)
	for _, want := range []string{"Document", "H1", "H2", "L", "LI", "Table", "TR", "TH", "TD"} {
		if !roles[want] {
			t.Errorf("StructTreeRoot missing nested role %q; found roles=%v", want, roles)
		}
	}

	// Verify GenerateOutlines created H1 & H2 bookmarks!
	titles := collectOutlineTitles(r)
	if len(titles) < 2 {
		t.Fatalf("expected >= 2 auto-generated outlines (H1 + H2), got %v", titles)
	}
	joined := strings.Join(titles, " | ")
	if !strings.Contains(joined, "ANNUAL FINANCIAL REVIEW") || !strings.Contains(joined, "Executive Summary") {
		t.Errorf("auto-generated outlines missing H1/H2 titles: %v", titles)
	}

	// Validate PDF syntax & structure tree with qpdf if installed.
	if qpdf, err := exec.LookPath("qpdf"); err == nil {
		tmp := filepath.Join(t.TempDir(), "nested.pdf")
		if err := os.WriteFile(tmp, outBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(qpdf, "--check", tmp).CombinedOutput(); err != nil {
			t.Errorf("qpdf --check failed on nested Tagged PDF + Outlines: %v\n%s", err, out)
		}
	}
}

func TestScanConvertRunningHeaderFooterCrossPageAndExporters(t *testing.T) {
	const imgW, imgH = 600, 800
	sz := PageSize{W: 600, H: 800}

	makePage := func(pageNum int, bodyWords []OCRLayoutWord) (*image.NRGBA, []OCRLayoutWord) {
		var words []OCRLayoutWord
		// Running top header (y=36 < 0.12*800 = 96)
		words = append(words, makeLineWords(1, 1, 1, 36, 11, 60, "ACME", "ANNUAL", "REPORT", "2026")...)
		words = append(words, bodyWords...)
		// Running bottom footer (y=748 > 0.88*800 = 704)
		words = append(words, makeLineWords(99, 1, 1, 748, 11, 240, "Page", fmt.Sprintf("%d", pageNum), "of", "4")...)
		img := makeSyntheticScanPage(imgW, imgH, words)
		stampPageTag(img, uint8(30*pageNum))
		return img, words
	}

	// Page 1: H1 + realistic 2-line body paragraph ending mid-sentence (no period)
	var p1Body []OCRLayoutWord
	p1Body = append(p1Body, makeLineWords(2, 1, 1, 130, 24, 60, "QUARTERLY", "OPERATIONS")...)
	p1Body = append(p1Body, makeLineWords(3, 1, 1, 600, 12, 60, "This", "paragraph", "describes", "how", "the", "entire", "system", "works.")...)
	p1Body = append(p1Body, makeLineWords(3, 1, 2, 622, 12, 60, "The", "local", "conversion", "pipeline", "handles", "every", "scanned")...)

	// Page 2: lowercase continuation of page 1 paragraph + bottom 3-col table
	var p2Body []OCRLayoutWord
	p2Body = append(p2Body, makeLineWords(2, 1, 1, 120, 12, 60, "document", "cleanly", "without", "external", "servers.")...)
	colX := []int{60, 240, 420}
	addTable := func(startY int, rows [][3]string) []OCRLayoutWord {
		var tw []OCRLayoutWord
		for rIdx, row := range rows {
			for cIdx, cell := range row {
				tw = append(tw, OCRLayoutWord{
					OCRWord: OCRWord{
						Text:       cell,
						X:          colX[cIdx],
						Y:          startY + rIdx*28,
						W:          72,
						H:          12,
						Confidence: 0.96,
					},
					Block:     20 + rIdx*3 + cIdx,
					Paragraph: 1,
					Line:      1,
					WordNum:   1,
				})
			}
		}
		return tw
	}
	p2Body = append(p2Body, addTable(520, [][3]string{
		{"Item", "Unit", "Total"},
		{"Alpha", "10", "100"},
		{"Beta", "20", "200"},
	})...)

	// Page 3: continued table at top with repeated header row!
	p3Body := addTable(120, [][3]string{
		{"Item", "Unit", "Total"},
		{"Gamma", "30", "300"},
		{"Delta", "40", "400"},
	})

	// Page 4: closing paragraph
	p4Body := makeLineWords(2, 1, 1, 140, 12, 60, "All", "quarterly", "figures", "have", "been", "audited.")

	img1, w1 := makePage(1, p1Body)
	img2, w2 := makePage(2, p2Body)
	img3, w3 := makePage(3, p3Body)
	img4, w4 := makePage(4, p4Body)

	ocr := &perPageFingerprintOCR{
		pages: map[uint8]func() (OCRPageLayout, error){
			30:  func() (OCRPageLayout, error) { return OCRPageLayout{Words: w1}, nil },
			60:  func() (OCRPageLayout, error) { return OCRPageLayout{Words: w2}, nil },
			90:  func() (OCRPageLayout, error) { return OCRPageLayout{Words: w3}, nil },
			120: func() (OCRPageLayout, error) { return OCRPageLayout{Words: w4}, nil },
		},
	}

	pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img1, img2, img3, img4}, sz)
	outBytes, rep, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR:               ocr,
		DPI:               72,
		Workers:           2,
		BatchSize:         2,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}

	// 1. Running headers/footers detected on all 4 pages and tagged as /Artifact.
	for i, pg := range rep.Pages {
		if pg.RunningHeadersFooters < 2 {
			t.Errorf("page %d RunningHeadersFooters = %d, want >= 2", i+1, pg.RunningHeadersFooters)
		}
	}
	r, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	// Verify running header/footer text does NOT appear as /ActualText in StructTreeRoot.
	actualTexts := collectStructActualTexts(r)
	for _, at := range actualTexts {
		if strings.Contains(at, "ACME ANNUAL REPORT") || strings.Contains(at, "Page 1 of 4") {
			t.Errorf("running header/footer leaked into StructTreeRoot instead of /Artifact: %q", at)
		}
	}

	// 2. Cross-page paragraph & table continuity detected.
	hasParaLink, hasTableLink := false, false
	for _, lk := range rep.CrossPageLinks {
		if lk.Kind == "paragraph" && lk.FromPage == 0 && lk.ToPage == 1 {
			hasParaLink = true
		}
		if lk.Kind == "table" && lk.FromPage == 1 && lk.ToPage == 2 {
			hasTableLink = true
		}
	}
	if !hasParaLink {
		t.Errorf("expected cross-page paragraph link 0->1, got %+v", rep.CrossPageLinks)
	}
	if !hasTableLink {
		t.Errorf("expected cross-page table link 1->2, got %+v", rep.CrossPageLinks)
	}
	if len(rep.MergedTables) != 1 || len(rep.MergedTables[0].Rows) != 5 {
		t.Errorf("expected 1 merged table with 5 rows (1 header + 4 data), got %+v", rep.MergedTables)
	}

	// 3. Markdown & PlainText omit running headers/footers, stitch paragraph, merge table.
	md := rep.Markdown()
	if strings.Contains(md, "ACME ANNUAL REPORT") || strings.Contains(md, "Page 1 of 4") {
		t.Errorf("Markdown leaked running header/footer:\n%s", md)
	}
	if !strings.Contains(md, "# QUARTERLY OPERATIONS") {
		t.Errorf("Markdown missing H1 heading:\n%s", md)
	}
	if !strings.Contains(md, "every scanned document cleanly") {
		t.Errorf("Markdown did not stitch cross-page paragraph:\n%s", md)
	}
	if !strings.Contains(md, "| Alpha |") || !strings.Contains(md, "| Delta |") {
		t.Errorf("Markdown missing merged table rows:\n%s", md)
	}
	if strings.Count(md, "| Item | Unit | Total |") != 1 {
		t.Errorf("Markdown should emit merged table header exactly once:\n%s", md)
	}

	plain := rep.PlainText()
	if strings.Contains(plain, "ACME ANNUAL REPORT") || !strings.Contains(plain, "every scanned document cleanly") {
		t.Errorf("PlainText mismatch:\n%s", plain)
	}

	// 4. WriteCSVTables writes parseable RFC 4180 CSV files.
	csvDir := filepath.Join(t.TempDir(), "tables")
	csvPaths, err := rep.WriteCSVTables(csvDir)
	if err != nil {
		t.Fatalf("WriteCSVTables: %v", err)
	}
	if len(csvPaths) < 2 {
		t.Fatalf("expected >= 2 CSV files written, got %v", csvPaths)
	}
	rawCSV, err := os.ReadFile(csvPaths[0])
	if err != nil {
		t.Fatal(err)
	}
	records, err := csv.NewReader(bytes.NewReader(rawCSV)).ReadAll()
	if err != nil || len(records) < 3 {
		t.Fatalf("CSV parse failed: err=%v records=%v", err, records)
	}
}

func TestScanConvertAutoClickableLinks(t *testing.T) {
	const imgW, imgH = 600, 800
	sz := PageSize{W: 600, H: 800}

	words := makeLineWords(1, 1, 1, 140, 13, 50, "Visit", "https://docs.gopdf.dev/guide,", "www.example.org/demo,", "or", "support@gopdf.dev.")
	img := makeSyntheticScanPage(imgW, imgH, words)
	pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img}, sz)

	outBytes, rep, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR: &mockLayoutOCR{fn: func(img image.Image) OCRPageLayout {
			return OCRPageLayout{Words: scaleMockWords(words, img, imgW, imgH)}
		}},
		DPI:               72,
		Workers:           1,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}
	if rep.TotalLinks != 3 || rep.Pages[0].LinksDetected != 3 {
		t.Fatalf("expected 3 detected links, got total=%d page=%d", rep.TotalLinks, rep.Pages[0].LinksDetected)
	}

	r, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatal(err)
	}
	gotURIs := make(map[string]bool)
	for _, a := range annots {
		if a.URL != "" {
			gotURIs[a.URL] = true
		}
	}
	for _, want := range []string{
		"https://docs.gopdf.dev/guide",
		"https://www.example.org/demo",
		"mailto:support@gopdf.dev",
	} {
		if !gotURIs[want] {
			t.Errorf("missing auto-detected clickable link %q; got %v", want, gotURIs)
		}
	}

	// Verify NoDetectLinks opt-out suppresses link annotations.
	outNoLinks, repNoLinks, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR: &mockLayoutOCR{fn: func(img image.Image) OCRPageLayout {
			return OCRPageLayout{Words: scaleMockWords(words, img, imgW, imgH)}
		}},
		DPI:               72,
		Workers:           1,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoVerticalMargins: true,
		NoDetectLinks:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repNoLinks.TotalLinks != 0 {
		t.Errorf("NoDetectLinks=true still reported %d links", repNoLinks.TotalLinks)
	}
	r2, _ := NewReader(outNoLinks)
	if a2, _ := r2.Annotations(0); len(a2) != 0 {
		t.Errorf("NoDetectLinks=true emitted %d annotations, want 0", len(a2))
	}
}

type mockScriptAndMarginOCR struct {
	scriptInfo OCRScriptInfo
	mainWords  []OCRLayoutWord
	marginText string
}

func (m *mockScriptAndMarginOCR) Recognize(img image.Image) ([]OCRWord, error) {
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

func (m *mockScriptAndMarginOCR) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	b := img.Bounds()
	// Rotated margin crops are much wider than tall (landscape strips); full page is portrait.
	if b.Dx() > b.Dy() && m.marginText != "" {
		return OCRPageLayout{
			Words: []OCRLayoutWord{{
				OCRWord: OCRWord{
					Text:       m.marginText,
					X:          24,
					Y:          max(4, b.Dy()/4),
					W:          max(40, b.Dx()-48),
					H:          max(10, b.Dy()/2),
					Confidence: 0.94,
				},
				Block: 1, Paragraph: 1, Line: 1, WordNum: 1,
			}},
		}, nil
	}
	return OCRPageLayout{Words: scaleMockWords(m.mainWords, img, 600, 800)}, nil
}

func (m *mockScriptAndMarginOCR) DetectScript(img image.Image) (OCRScriptInfo, error) {
	return m.scriptInfo, nil
}

func (m *mockScriptAndMarginOCR) RecognizeWithLanguages(img image.Image, _ []string) (OCRPageLayout, error) {
	return m.RecognizeLayout(img)
}

func TestScanConvertScriptDetectionAndVerticalMargins(t *testing.T) {
	const imgW, imgH = 600, 800
	sz := PageSize{W: 600, H: 800}

	bodyWords := makeLineWords(1, 1, 1, 160, 14, 150, "MAIN", "BODY", "DOCUMENT", "TEXT")
	img := makeSyntheticScanPage(imgW, imgH, bodyWords)

	// Paint a tall, narrow dark glyph-like vertical band in the left margin
	// (x=22..40, y=220..520, w=18, h=300) simulating a 90° rotated form code.
	ink := color.NRGBA{20, 20, 20, 255}
	for y := 220; y < 520; y++ {
		if (y-220)%7 < 2 {
			for x := 22; x < 40; x++ {
				img.SetNRGBA(x, y, ink)
			}
		}
	}
	pdfBytes := wrapSyntheticScanPages(t, []*image.NRGBA{img}, sz)

	eng := &mockScriptAndMarginOCR{
		scriptInfo: OCRScriptInfo{RotationDeg: 0, Script: "Cyrillic", ScriptConfidence: 8.5},
		mainWords:  bodyWords,
		marginText: "FORM-REV-2026-LEFT",
	}

	outBytes, rep, err := ConvertScannedBytes(pdfBytes, ScanConvertOptions{
		OCR:          eng,
		DPI:          72,
		Workers:      1,
		NoEmbedFonts: true,
		NoDeskew:     true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}
	if rep.Pages[0].DetectedScript != "Cyrillic" {
		t.Errorf("DetectedScript = %q, want Cyrillic", rep.Pages[0].DetectedScript)
	}
	if rep.TotalVerticalMargins < 1 || rep.Pages[0].VerticalMargins < 1 {
		t.Fatalf("expected >= 1 vertical margin label, got total=%d page=%d", rep.TotalVerticalMargins, rep.Pages[0].VerticalMargins)
	}

	r, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(txt, "MAIN BODY DOCUMENT TEXT") || !strings.Contains(txt, "FORM-REV-2026-LEFT") {
		t.Errorf("PageText missing body or vertical margin text: %q", txt)
	}
	// Verify margin block has Role=="Margin" in report.
	hasMarginBlk := false
	for _, b := range rep.Pages[0].Blocks {
		if b.Role == "Margin" && strings.Contains(b.Text, "FORM-REV-2026-LEFT") {
			hasMarginBlk = true
			break
		}
	}
	if !hasMarginBlk {
		t.Errorf("expected Role==Margin block in report, got %+v", rep.Pages[0].Blocks)
	}
}

// --- Test inspection helpers ---

func collectOutlineTitles(r *Reader) []string {
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	root, ok := r.resolve(cat["Outlines"]).(Dict)
	if !ok {
		return nil
	}
	var titles []string
	var walk func(ref any)
	walk = func(ref any) {
		for cur := ref; cur != nil; {
			d, ok := r.resolve(cur).(Dict)
			if !ok {
				return
			}
			if s, ok := r.resolve(d["Title"]).(String); ok {
				titles = append(titles, decodeTextString(s))
			}
			if first := d["First"]; first != nil {
				walk(first)
			}
			cur = d["Next"]
		}
	}
	walk(root["First"])
	return titles
}

func collectStructTreeRoles(r *Reader) map[string]bool {
	roles := make(map[string]bool)
	cat := r.Catalog()
	if cat == nil {
		return roles
	}
	stRoot, ok := r.resolve(cat["StructTreeRoot"]).(Dict)
	if !ok {
		return roles
	}
	var walk func(v any)
	walk = func(v any) {
		switch node := r.resolve(v).(type) {
		case Dict:
			if s, ok := r.resolve(node["S"]).(Name); ok {
				roles[string(s)] = true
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
	return roles
}

func collectStructActualTexts(r *Reader) []string {
	var out []string
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	stRoot, ok := r.resolve(cat["StructTreeRoot"]).(Dict)
	if !ok {
		return nil
	}
	var walk func(v any)
	walk = func(v any) {
		switch node := r.resolve(v).(type) {
		case Dict:
			if s, ok := r.resolve(node["ActualText"]).(String); ok {
				out = append(out, decodeTextString(s))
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
	return out
}
