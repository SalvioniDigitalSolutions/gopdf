package gopdf

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func makeCleanWordCanvas(w, h int, words []OCRLayoutWord) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	black := color.NRGBA{R: 18, G: 18, B: 18, A: 255}
	for _, wd := range words {
		// Draw realistic dark letter-like strokes inside the word bbox with
		// white padding so background estimation sees crisp dark ink on paper.
		x0 := max(0, wd.X+2)
		x1 := min(w, wd.X+wd.W-2)
		y0 := max(0, wd.Y+2)
		y1 := min(h, wd.Y+wd.H-2)
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				if (x-x0)%6 < 3 || y == y0 || y == y1-1 {
					img.SetNRGBA(x, y, black)
				}
			}
		}
	}
	return img
}

func TestScanConvertPDFA3uSelfDescribingAssociatedFileAndFigures(t *testing.T) {
	// Page with title, body text referencing footnote ¹, blue diagram figure,
	// caption "Figure 1: Architecture diagram", and bottom footnote "1. Verified locally."
	words := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "SYSTEM", X: 90, Y: 90, W: 140, H: 36, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "OVERVIEW", X: 245, Y: 90, W: 180, H: 36, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "Runs", X: 90, Y: 180, W: 70, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "offline¹", X: 170, Y: 180, W: 120, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "Figure", X: 90, Y: 600, W: 72, H: 20, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "1:", X: 168, Y: 600, W: 22, H: 20, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "Architecture", X: 198, Y: 600, W: 120, H: 20, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 3},
		{OCRWord: OCRWord{Text: "diagram", X: 326, Y: 600, W: 80, H: 20, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 4},
		{OCRWord: OCRWord{Text: "1.", X: 90, Y: 1040, W: 22, H: 18, Confidence: 0.95}, Block: 4, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "Verified", X: 120, Y: 1040, W: 86, H: 18, Confidence: 0.95}, Block: 4, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "locally.", X: 214, Y: 1040, W: 78, H: 18, Confidence: 0.95}, Block: 4, Paragraph: 1, Line: 1, WordNum: 3},
	}
	img := makeCleanWordCanvas(900, 1200, words)
	blue := color.NRGBA{R: 35, G: 95, B: 185, A: 255}
	for y := 420; y < 580; y++ {
		for x := 90; x < 340; x++ {
			img.SetNRGBA(x, y, blue)
		}
	}
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)

	mock := &e2eStaticOCR{
		refW:  900,
		refH:  1200,
		words: words,
	}

	outBytes, rep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		OCR:                 mock,
		PDFA:                PDFA3u,
		PDFUA:               true,
		EmbedStructuredData: true,
		ExtractFigures:      true,
		NoAutoRotate:        true,
		NoDeskew:            true,
		NoVerticalMargins:   true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(PDF/A-3u + PDF/UA + EmbedJSON + Figures): %v", err)
	}
	if !rep.PDFAVerified || !rep.PDFUAVerified || !rep.StructuredDataEmbedded {
		t.Fatalf("expected PDFAVerified, PDFUAVerified, StructuredDataEmbedded; got %v %v %v",
			rep.PDFAVerified, rep.PDFUAVerified, rep.StructuredDataEmbedded)
	}
	if rep.TotalInternalLinks < 1 {
		t.Fatalf("expected >= 1 clickable internal footnote link, got %d", rep.TotalInternalLinks)
	}
	if len(rep.Pages[0].FiguresDetail) < 1 || len(rep.Pages[0].FiguresDetail[0].PNG) == 0 {
		t.Fatalf("expected extracted PNG figure in FiguresDetail, got %+v", rep.Pages[0].FiguresDetail)
	}
	if !strings.Contains(rep.Pages[0].FiguresDetail[0].Caption, "Architecture diagram") {
		t.Fatalf("expected matched figure caption, got %q (figs=%d captions=%+v blocks=%+v)",
			rep.Pages[0].FiguresDetail[0].Caption, len(rep.Pages[0].FiguresDetail), rep.Pages[0].Captions, rep.Pages[0].Blocks)
	}

	// Verify embedded /AF Associated File ("report.json") inside the PDF/A-3u file!
	r2, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	if issues := r2.CheckPDFA(PDFA3u); len(issues) > 0 {
		t.Fatalf("CheckPDFA(PDFA3u) issues: %v", issues)
	}
	if issues := r2.CheckPDFUA(); len(issues) > 0 {
		t.Fatalf("CheckPDFUA() issues: %v", issues)
	}
	atts := r2.Attachments()
	if len(atts) != 1 || atts[0].Name != "report.json" || atts[0].AFRelationship != "Data" {
		t.Fatalf("expected associated file report.json (Data), got %+v", atts)
	}
	attData, err := atts[0].Data()
	if err != nil {
		t.Fatalf("reading embedded report.json: %v", err)
	}
	var embeddedRep ScanConvertReport
	if err := json.Unmarshal(attData, &embeddedRep); err != nil {
		t.Fatalf("unmarshaling embedded report.json: %v", err)
	}
	if embeddedRep.TotalPages != 1 || !embeddedRep.StructuredDataEmbedded {
		t.Fatalf("unexpected embedded report.json: %+v", embeddedRep)
	}

	// Verify DOCX embeds word/media/image1.png + <w:drawing> and HTML embeds data:image/png + clickable footnote!
	docxBytes, err := rep.DOCX()
	if err != nil {
		t.Fatalf("DOCX: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(docxBytes), int64(len(docxBytes)))
	if err != nil {
		t.Fatal(err)
	}
	hasMediaPNG := false
	for _, f := range zr.File {
		if f.Name == "word/media/image1.png" {
			hasMediaPNG = true
		}
	}
	if !hasMediaPNG {
		t.Fatalf("expected word/media/image1.png inside DOCX archive")
	}

	htmlDoc := rep.HTML()
	if !strings.Contains(htmlDoc, `<img src="data:image/png;base64,`) ||
		!strings.Contains(htmlDoc, `<figcaption>`) ||
		!strings.Contains(htmlDoc, `href="#fn-p1-1"`) ||
		!strings.Contains(htmlDoc, `id="fn-p1-1"`) {
		t.Fatalf("HTML missing embedded figure, figcaption, or clickable footnote anchors:\n%s", htmlDoc)
	}

	if qpdf, err := exec.LookPath("qpdf"); err == nil {
		p := filepath.Join(t.TempDir(), "self_describing_pdfa3u.pdf")
		if err := os.WriteFile(p, outBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(qpdf, "--check", p).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check failed: %v\n%s", err, out)
		}
	}
}

func TestScanConvertPasswordToCLinksMultilingualLangAndOnePassPIIRedact(t *testing.T) {
	// 2-page password-encrypted scanned PDF:
	// Page 1: Table of Contents ("Chapter 1 ...... 2") + Arabic quote (triggers per-element /Lang (ar))
	// Page 2: Heading "Chapter 1" + sensitive SSN 123-45-6789 + email alice@secret.example
	p1Words := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "Chapter", X: 90, Y: 90, W: 110, H: 24, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "1", X: 210, Y: 90, W: 20, H: 24, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "...........", X: 240, Y: 90, W: 160, H: 24, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 3},
		{OCRWord: OCRWord{Text: "2", X: 420, Y: 90, W: 20, H: 24, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 4},
		{OCRWord: OCRWord{Text: "Appendix", X: 90, Y: 180, W: 120, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "...........", X: 220, Y: 180, W: 180, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "2", X: 420, Y: 180, W: 20, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 3},
		{OCRWord: OCRWord{Text: "مرحبا", X: 360, Y: 230, W: 100, H: 24, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "بالعالم", X: 220, Y: 230, W: 120, H: 24, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 2},
	}
	p2Words := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "Chapter", X: 90, Y: 90, W: 120, H: 34, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "1", X: 225, Y: 90, W: 24, H: 34, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "SSN:", X: 90, Y: 180, W: 64, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "123-45-6789", X: 164, Y: 180, W: 180, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "Contact:", X: 90, Y: 230, W: 100, H: 24, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "alice@secret.example", X: 200, Y: 230, W: 260, H: 24, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 2},
	}
	p1 := makeCleanWordCanvas(900, 1200, p1Words)
	p2 := makeCleanWordCanvas(900, 1200, p2Words)

	d := New()
	d.Encrypt("open-sesame", "owner-secret", AllowAll, AES256)
	for _, im := range []*image.NRGBA{p1, p2} {
		pg := d.AddPageSize(A4)
		ref, err := d.AddImage(im)
		if err != nil {
			t.Fatal(err)
		}
		pg.DrawImage(ref, 0, 0, A4.W, A4.H)
	}
	var encBuf bytes.Buffer
	if _, err := d.WriteTo(&encBuf); err != nil {
		t.Fatal(err)
	}

	var seq atomic.Int32
	mock := &tocAndPIIMockOCR{seq: &seq}

	outBytes, rep, err := ConvertScannedBytesContext(context.Background(), encBuf.Bytes(), ScanConvertOptions{
		OCR:               mock,
		Password:          "open-sesame",
		Language:          "en",
		Workers:           1,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		RedactPII: &PIIRedactOptions{
			BuiltinTypes: []string{"ssn", "email"},
		},
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(encrypted + ToC + PII redact): %v", err)
	}
	if rep.TotalPages != 2 || !rep.Verified {
		t.Fatalf("unexpected report: pages=%d verified=%v", rep.TotalPages, rep.Verified)
	}
	if rep.TotalInternalLinks < 2 || len(rep.Pages[0].ToCEntries) < 2 {
		t.Fatalf("expected >= 2 clickable ToC internal links, got links=%d entries=%+v p0blocks=%+v p1blocks=%+v",
			rep.TotalInternalLinks, rep.Pages[0].ToCEntries, rep.Pages[0].Blocks, rep.Pages[1].Blocks)
	}
	if rep.PIIRedactions < 2 {
		t.Fatalf("expected >= 2 PII redaction marks (SSN + email), got %d", rep.PIIRedactions)
	}

	// Verify SSN and email are completely gone from the final PDF text!
	r2, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	p2Text, err := r2.PageText(1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p2Text, "123-45-6789") || strings.Contains(p2Text, "alice@secret.example") {
		t.Fatalf("PII survived one-pass redaction on page 2: %q", p2Text)
	}
	// Verify per-element /Lang (ar) was emitted in StructTreeRoot for the Arabic block on page 1.
	if !bytes.Contains(outBytes, []byte("/Lang (ar)")) {
		// When compressed with ObjStm, inspect resolved StructTreeRoot dicts directly.
		stRoot, ok := r2.resolve(r2.Catalog()["StructTreeRoot"]).(Dict)
		if !ok {
			t.Fatalf("missing /StructTreeRoot")
		}
		foundArLang := false
		var walk func(v any, depth int)
		walk = func(v any, depth int) {
			if depth > 10 || foundArLang {
				return
			}
			switch obj := r2.resolve(v).(type) {
			case Dict:
				if lg, ok := r2.resolve(obj["Lang"]).(String); ok && decodeTextString(lg) == "ar" {
					foundArLang = true
					return
				}
				if k, ok := obj["K"]; ok {
					walk(k, depth+1)
				}
			case Array:
				for _, it := range obj {
					walk(it, depth+1)
				}
			}
		}
		walk(stRoot["K"], 0)
		if !foundArLang {
			t.Fatalf("expected per-element /Lang (ar) on Arabic StructElem inside English document")
		}
	}
}

type tocAndPIIMockOCR struct {
	seq *atomic.Int32
}

func (m *tocAndPIIMockOCR) Recognize(img image.Image) ([]OCRWord, error) {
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

func (m *tocAndPIIMockOCR) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	if m.seq.Add(1) == 1 {
		return OCRPageLayout{
			Words: scaleE2EMockWords([]OCRLayoutWord{
				{OCRWord: OCRWord{Text: "Chapter", X: 90, Y: 90, W: 110, H: 24, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
				{OCRWord: OCRWord{Text: "1", X: 210, Y: 90, W: 20, H: 24, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
				{OCRWord: OCRWord{Text: "...........", X: 240, Y: 90, W: 160, H: 24, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 3},
				{OCRWord: OCRWord{Text: "2", X: 420, Y: 90, W: 20, H: 24, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 4},
				{OCRWord: OCRWord{Text: "Appendix", X: 90, Y: 180, W: 120, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
				{OCRWord: OCRWord{Text: "...........", X: 220, Y: 180, W: 180, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 2},
				{OCRWord: OCRWord{Text: "2", X: 420, Y: 180, W: 20, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 3},
				{OCRWord: OCRWord{Text: "مرحبا", X: 360, Y: 230, W: 100, H: 24, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 1},
				{OCRWord: OCRWord{Text: "بالعالم", X: 220, Y: 230, W: 120, H: 24, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 2},
			}, 900, 1200, img),
		}, nil
	}
	return OCRPageLayout{
		Words: scaleE2EMockWords([]OCRLayoutWord{
			{OCRWord: OCRWord{Text: "Chapter", X: 90, Y: 90, W: 120, H: 34, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: OCRWord{Text: "1", X: 225, Y: 90, W: 24, H: 34, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
			{OCRWord: OCRWord{Text: "SSN:", X: 90, Y: 180, W: 64, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: OCRWord{Text: "123-45-6789", X: 164, Y: 180, W: 180, H: 24, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 2},
			{OCRWord: OCRWord{Text: "Contact:", X: 90, Y: 230, W: 100, H: 24, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: OCRWord{Text: "alice@secret.example", X: 200, Y: 230, W: 260, H: 24, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 2},
		}, 900, 1200, img),
	}, nil
}

func TestScanConvertDirectPPMAndNaturalSortedImageMerge(t *testing.T) {
	// Build two P6 binary PPM scan files named page2.ppm and page10.ppm (testing
	// natural sort order + Linux SANE PNM input directly via ConvertScannedImageFilesContext!).
	dir := t.TempDir()
	writePPM := func(name string) string {
		im := makeSimpleScannedTestImage(600, 800, false)
		var buf bytes.Buffer
		buf.WriteString("P6\n600 800\n255\n")
		for y := 0; y < 800; y++ {
			for x := 0; x < 600; x++ {
				o := y*im.Stride + x*4
				buf.WriteByte(im.Pix[o])
				buf.WriteByte(im.Pix[o+1])
				buf.WriteByte(im.Pix[o+2])
			}
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p10 := writePPM("page10.ppm")
	p2 := writePPM("page2.ppm")
	paths := []string{p10, p2}
	NaturalSortPaths(paths)
	if filepath.Base(paths[0]) != "page2.ppm" || filepath.Base(paths[1]) != "page10.ppm" {
		t.Fatalf("NaturalSortPaths failed: %v", paths)
	}

	mock := &e2eStaticOCR{
		refW: 600,
		refH: 800,
		words: []OCRLayoutWord{
			{OCRWord: OCRWord{Text: "SANE", X: 90, Y: 90, W: 110, H: 32, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: OCRWord{Text: "SCAN", X: 210, Y: 90, W: 110, H: 32, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
		},
	}

	outPDF := filepath.Join(dir, "merged_sane.pdf")
	rep, err := ConvertScannedImageFilesContext(context.Background(), paths, outPDF, ScanConvertOptions{
		OCR:               mock,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedImageFilesContext(PPM merge): %v", err)
	}
	if rep.TotalPages != 2 || !rep.Verified {
		t.Fatalf("expected 2 verified pages from merged PPMs, got pages=%d verified=%v", rep.TotalPages, rep.Verified)
	}
}
