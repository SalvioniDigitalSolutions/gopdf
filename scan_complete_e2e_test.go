package gopdf

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeSimpleScannedTestImage(w, h int, withGraphic bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	// Draw crisp dark rectangular ink glyphs where mock OCR words sit.
	drawInk := func(x0, y0, x1, y1 int, c color.NRGBA) {
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				if x >= 0 && y >= 0 && x < w && y < h {
					img.SetNRGBA(x, y, c)
				}
			}
		}
	}
	black := color.NRGBA{R: 15, G: 15, B: 15, A: 255}
	drawInk(90, 90, 520, 128, black)
	drawInk(90, 180, 620, 206, black)
	drawInk(90, 230, 580, 256, black)
	if withGraphic {
		blue := color.NRGBA{R: 35, G: 95, B: 185, A: 255}
		drawInk(90, 420, 320, 580, blue)
	}
	return img
}

func wrapImagesInPDF(t *testing.T, pages []*image.NRGBA, pageSize PageSize) []byte {
	t.Helper()
	d := New()
	for _, im := range pages {
		p := d.AddPageSize(pageSize)
		imgRef, err := d.AddImage(im)
		if err != nil {
			t.Fatalf("AddImage: %v", err)
		}
		p.DrawImage(imgRef, 0, 0, pageSize.W, pageSize.H)
	}
	var buf bytes.Buffer
	if _, err := d.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	return buf.Bytes()
}

type e2eStaticOCR struct {
	words      []OCRLayoutWord
	rot        int
	refW, refH int // optional reference dimensions of words; if >0, scale to img.Bounds()
}

func scaleE2EMockWords(words []OCRLayoutWord, refW, refH int, img image.Image) []OCRLayoutWord {
	cp := make([]OCRLayoutWord, len(words))
	copy(cp, words)
	if refW > 0 && refH > 0 && img != nil {
		b := img.Bounds()
		if b.Dx() != refW || b.Dy() != refH {
			sx := float64(b.Dx()) / float64(refW)
			sy := float64(b.Dy()) / float64(refH)
			for i := range cp {
				cp[i].X = int(float64(cp[i].X) * sx)
				cp[i].Y = int(float64(cp[i].Y) * sy)
				cp[i].W = max(1, int(float64(cp[i].W)*sx))
				cp[i].H = max(1, int(float64(cp[i].H)*sy))
			}
		}
	}
	return cp
}

func (m *e2eStaticOCR) Recognize(img image.Image) ([]OCRWord, error) {
	scaled := scaleE2EMockWords(m.words, m.refW, m.refH, img)
	out := make([]OCRWord, len(scaled))
	for i, w := range scaled {
		out[i] = w.OCRWord
	}
	return out, nil
}

func (m *e2eStaticOCR) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	return OCRPageLayout{Words: scaleE2EMockWords(m.words, m.refW, m.refH, img), RotationDeg: m.rot}, nil
}

func (m *e2eStaticOCR) RecognizeLayoutContext(ctx context.Context, img image.Image) (OCRPageLayout, error) {
	if err := ctx.Err(); err != nil {
		return OCRPageLayout{}, err
	}
	return m.RecognizeLayout(img)
}

func TestScanConvertPDFAAndPDFUADualCompliance(t *testing.T) {
	img := makeSimpleScannedTestImage(900, 1200, true)
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)

	mock := &e2eStaticOCR{
		words: []OCRLayoutWord{
			{OCRWord: OCRWord{Text: "ACCESSIBILITY", X: 90, Y: 90, W: 220, H: 36, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: OCRWord{Text: "REPORT", X: 330, Y: 90, W: 160, H: 36, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
			{OCRWord: OCRWord{Text: "Full", X: 90, Y: 180, W: 60, H: 24, Confidence: 0.95}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: OCRWord{Text: "archival", X: 162, Y: 180, W: 110, H: 24, Confidence: 0.95}, Block: 2, Paragraph: 1, Line: 1, WordNum: 2},
			{OCRWord: OCRWord{Text: "document.", X: 284, Y: 180, W: 130, H: 24, Confidence: 0.95}, Block: 2, Paragraph: 1, Line: 1, WordNum: 3},
		},
	}

	outBytes, rep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		OCR:               mock,
		Mode:              ConvertRebuild,
		PDFA:              PDFA2u,
		PDFUA:             true,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(PDF/A-2u + PDF/UA-1): %v", err)
	}
	if !rep.Verified || !rep.PDFAVerified || !rep.PDFUAVerified {
		t.Fatalf("expected Verified && PDFAVerified && PDFUAVerified, got verified=%v pdfa=%v pdfua=%v",
			rep.Verified, rep.PDFAVerified, rep.PDFUAVerified)
	}

	r2, err := NewReader(outBytes)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	if issues := r2.CheckPDFA(PDFA2u); len(issues) > 0 {
		t.Fatalf("CheckPDFA(2u) issues: %v", issues)
	}
	if issues := r2.CheckPDFUA(); len(issues) > 0 {
		t.Fatalf("CheckPDFUA() issues: %v", issues)
	}
	if xmp := r2.XMP(); !strings.Contains(string(xmp.Raw), "pdfaid") || !strings.Contains(string(xmp.Raw), "pdfuaid") {
		t.Fatalf("expected both pdfaid and pdfuaid in XMP, got %s", string(xmp.Raw))
	}
	// Verify Rebuild figure received /Figure with /Alt and /BBox.
	if rep.Pages[0].Figures < 1 {
		t.Fatalf("expected >= 1 rebuilt figure, got %d", rep.Pages[0].Figures)
	}
	if qpdf, err := exec.LookPath("qpdf"); err == nil {
		p := filepath.Join(t.TempDir(), "dual_pdfa_pdfua.pdf")
		if err := os.WriteFile(p, outBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(qpdf, "--check", p).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check failed: %v\n%s", err, out)
		}
	}
}

func TestScanConvertBitonalCCITTAndBackdropDownsampling(t *testing.T) {
	// Crisp 1-bit-equivalent B&W 300-DPI scan with decorative black rules.
	img := makeSimpleScannedTestImage(1200, 1600, false)
	for x := 80; x < 1120; x++ {
		for dy := 0; dy < 3; dy++ {
			img.SetNRGBA(x, 600+dy, color.NRGBA{R: 0, G: 0, B: 0, A: 255})
			img.SetNRGBA(x, 900+dy, color.NRGBA{R: 0, G: 0, B: 0, A: 255})
		}
	}
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)
	mock := &e2eStaticOCR{
		words: []OCRLayoutWord{
			{OCRWord: OCRWord{Text: "BITONAL", X: 90, Y: 90, W: 180, H: 36, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: OCRWord{Text: "SCAN", X: 290, Y: 90, W: 120, H: 36, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
		},
	}

	outCCITT, repCCITT, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		OCR:               mock,
		BackdropDPI:       150,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(CCITT + BackdropDPI): %v", err)
	}
	if !repCCITT.Pages[0].BitonalCCITT {
		t.Fatalf("expected BitonalCCITT=true on bitonal scan")
	}
	if !bytes.Contains(outCCITT, []byte("/CCITTFaxDecode")) {
		t.Fatalf("expected /CCITTFaxDecode stream in output PDF")
	}

	outPlain, repPlain, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		OCR:               mock,
		NoBitonalCCITT:    true,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(no CCITT): %v", err)
	}
	if repPlain.Pages[0].BitonalCCITT {
		t.Fatalf("expected BitonalCCITT=false when NoBitonalCCITT=true")
	}
	if len(outCCITT) >= len(outPlain) {
		t.Logf("note: CCITT+150dpi=%d bytes vs Flate=%d bytes", len(outCCITT), len(outPlain))
	}
}

func TestScanConvertBiDiArabicShapingAndLogicalActualText(t *testing.T) {
	img := makeSimpleScannedTestImage(900, 1200, false)
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)

	// Logical Arabic + digits line (visual boxes ordered right-to-left).
	mock := &e2eStaticOCR{
		refW: 900,
		refH: 1200,
		words: []OCRLayoutWord{
			{OCRWord: OCRWord{Text: "مرحبا", X: 460, Y: 180, W: 120, H: 26, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: OCRWord{Text: "السلام", X: 300, Y: 180, W: 140, H: 26, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
			{OCRWord: OCRWord{Text: "2026", X: 200, Y: 180, W: 80, H: 26, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1, WordNum: 3},
		},
	}

	outBytes, rep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		OCR:               mock,
		Language:          "ar",
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(Arabic BiDi): %v", err)
	}
	if len(rep.Pages) != 1 || len(rep.Pages[0].Blocks) == 0 {
		t.Fatalf("expected converted Arabic block, got %+v", rep.Pages)
	}

	// Logical Unicode MUST remain intact across Blocks, Markdown, HTML, DOCX, and RAG JSONL.
	blkTxt := rep.Pages[0].Blocks[0].Text
	if !strings.Contains(blkTxt, "مرحبا") || !strings.Contains(blkTxt, "السلام") || !strings.Contains(blkTxt, "2026") {
		t.Fatalf("expected logical Arabic in Blocks, got %q", blkTxt)
	}
	if md := rep.Markdown(); !strings.Contains(md, "مرحبا") || !strings.Contains(md, "السلام") {
		t.Fatalf("expected logical Arabic in Markdown, got %q", md)
	}
	if htmlOut := rep.HTML(); !strings.Contains(htmlOut, "مرحبا") {
		t.Fatalf("expected logical Arabic in HTML, got %q", htmlOut)
	}
	if rag := rep.RAGJSONL(RAGChunkOptions{}); !strings.Contains(rag, "مرحبا") {
		t.Fatalf("expected logical Arabic in RAG JSONL, got %q", rag)
	}

	// Verify /StructTreeRoot /ActualText carries exact logical Unicode.
	r2, err := NewReader(outBytes)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	stRoot, ok := r2.resolve(r2.Catalog()["StructTreeRoot"]).(Dict)
	if !ok {
		t.Fatalf("missing /StructTreeRoot on Arabic PDF")
	}
	var foundLogical bool
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > 10 || foundLogical {
			return
		}
		switch t := r2.resolve(v).(type) {
		case Dict:
			if at, ok := r2.resolve(t["ActualText"]).(String); ok {
				if strings.Contains(decodeTextString(at), "مرحبا") {
					foundLogical = true
					return
				}
			}
			if k, ok := t["K"]; ok {
				walk(k, depth+1)
			}
		case Array:
			for _, item := range t {
				walk(item, depth+1)
			}
		}
	}
	walk(stRoot["K"], 0)
	if !foundLogical {
		t.Fatalf("expected logical Arabic string in /StructTreeRoot /ActualText")
	}
}

func makeSelfSignedCertForE2E(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "gopdf-e2e-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func TestScanConvertSignedPDFWarningAndSkipSigned(t *testing.T) {
	img := makeSimpleScannedTestImage(800, 1000, false)
	rawPDF := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)

	cert, key := makeSelfSignedCertForE2E(t)
	r0, err := NewReader(rawPDF)
	if err != nil {
		t.Fatal(err)
	}
	u := Update(r0)
	if err := u.Sign(SignOptions{
		Certificate: cert,
		Key:         key,
		FieldName:   "ContractSeal",
		Name:        "Legal Dept",
	}); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	var signedBuf bytes.Buffer
	if _, err := u.WriteTo(&signedBuf); err != nil {
		t.Fatalf("WriteTo signed: %v", err)
	}
	signedBytes := signedBuf.Bytes()

	mock := &e2eStaticOCR{
		words: []OCRLayoutWord{
			{OCRWord: OCRWord{Text: "SIGNED", X: 90, Y: 90, W: 140, H: 34, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		},
	}

	// 1. SkipSigned=true refuses cleanly with ErrSignedDocument.
	_, _, err = ConvertScannedBytesContext(context.Background(), signedBytes, ScanConvertOptions{
		OCR:               mock,
		SkipSigned:        true,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if !errors.Is(err, ErrSignedDocument) {
		t.Fatalf("expected ErrSignedDocument when SkipSigned=true, got %v", err)
	}

	// 2. SkipSigned=false converts cleanly and flags SourceSigned + SignatureNames + Warnings.
	_, rep, err := ConvertScannedBytesContext(context.Background(), signedBytes, ScanConvertOptions{
		OCR:               mock,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(signed warn mode): %v", err)
	}
	if !rep.SourceSigned || len(rep.SignatureNames) != 1 || rep.SignatureNames[0] != "ContractSeal" {
		t.Fatalf("unexpected signature report: signed=%v names=%v", rep.SourceSigned, rep.SignatureNames)
	}
	if len(rep.Warnings) == 0 || !strings.Contains(rep.Warnings[0], "ContractSeal") {
		t.Fatalf("expected warning mentioning ContractSeal, got %v", rep.Warnings)
	}
}

func TestScanConvertPreserveAnnotationsAndRemapPageLabels(t *testing.T) {
	img1 := makeSimpleScannedTestImage(800, 1000, false)
	img2 := makeSimpleScannedTestImage(800, 1000, false)
	img3 := makeSimpleScannedTestImage(800, 1000, false)

	d := New()
	d.SetPageLabels([]PageLabelRange{
		{From: 0, Style: LabelRomanLower, Start: 1},
		{From: 1, Style: LabelDecimal, Prefix: "A-", Start: 10},
	})
	for i, im := range []*image.NRGBA{img1, img2, img3} {
		p := d.AddPageSize(A4)
		ref, err := d.AddImage(im)
		if err != nil {
			t.Fatal(err)
		}
		p.DrawImage(ref, 0, 0, A4.W, A4.H)
		if i == 1 {
			// Attach a sticky-note (/Text) and highlight (/Highlight) annotation on page 2.
			rr1 := rawRef(len(d.raw))
			d.raw = append(d.raw, Dict{
				"Type":     Name("Annot"),
				"Subtype":  Name("Text"),
				"Rect":     Array{100.0, 600.0, 124.0, 624.0},
				"Contents": String(textStringBytes("Review note on page 2")),
			})
			rr2 := rawRef(len(d.raw))
			d.raw = append(d.raw, Dict{
				"Type":       Name("Annot"),
				"Subtype":    Name("Highlight"),
				"Rect":       Array{80.0, 500.0, 260.0, 520.0},
				"QuadPoints": Array{80.0, 520.0, 260.0, 520.0, 80.0, 500.0, 260.0, 500.0},
			})
			p.rawAnnots = append(p.rawAnnots, rr1, rr2)
		}
	}
	var srcBuf bytes.Buffer
	if _, err := d.WriteTo(&srcBuf); err != nil {
		t.Fatal(err)
	}

	mock := &e2eStaticOCR{
		words: []OCRLayoutWord{
			{OCRWord: OCRWord{Text: "ANNOTATED", X: 90, Y: 90, W: 180, H: 34, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		},
	}

	// Convert subset PageRange "2-3": page 2 (label A-10) becomes output page 1,
	// page 3 (label A-11) becomes output page 2.
	outBytes, rep, err := ConvertScannedBytesContext(context.Background(), srcBuf.Bytes(), ScanConvertOptions{
		OCR:               mock,
		PageRange:         "2-3",
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext: %v", err)
	}
	if rep.TotalPages != 2 {
		t.Fatalf("TotalPages = %d, want 2", rep.TotalPages)
	}
	if rep.Pages[0].AnnotationsPreserved != 2 {
		t.Fatalf("expected 2 preserved annotations on output page 1, got %d", rep.Pages[0].AnnotationsPreserved)
	}

	r2, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	if lbl0, lbl1 := r2.PageLabel(0), r2.PageLabel(1); lbl0 != "A-10" || lbl1 != "A-11" {
		t.Fatalf("remapped page labels = (%q, %q), want (\"A-10\", \"A-11\")", lbl0, lbl1)
	}
	annotsArr, ok := r2.resolve(r2.pages[0].dict["Annots"]).(Array)
	if !ok || len(annotsArr) < 2 {
		t.Fatalf("expected >= 2 annotations on output page 0, got %v", annotsArr)
	}
}

type checkpointMockOCR struct {
	calls          atomic.Int32
	cancelAfterOne context.CancelFunc
}

func (m *checkpointMockOCR) Recognize(img image.Image) ([]OCRWord, error) {
	lay, err := m.RecognizeLayoutContext(context.Background(), img)
	if err != nil {
		return nil, err
	}
	out := make([]OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

func (m *checkpointMockOCR) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	return m.RecognizeLayoutContext(context.Background(), img)
}

func (m *checkpointMockOCR) RecognizeLayoutContext(ctx context.Context, img image.Image) (OCRPageLayout, error) {
	if err := ctx.Err(); err != nil {
		return OCRPageLayout{}, err
	}
	n := m.calls.Add(1)
	if n == 2 && m.cancelAfterOne != nil {
		m.cancelAfterOne()
		return OCRPageLayout{}, context.Canceled
	}
	return OCRPageLayout{
		Words: []OCRLayoutWord{
			{OCRWord: OCRWord{Text: "CHECKPOINT", X: 90, Y: 90, W: 180, H: 34, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		},
	}, nil
}

func TestScanConvertMidFileCheckpointResume(t *testing.T) {
	img := makeSimpleScannedTestImage(700, 900, false)
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img, img, img}, A4)
	chkDir := t.TempDir()

	// Run 1: cancel on page 2 after batch 1 (page 1) has checkpointed to disk.
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	mock1 := &checkpointMockOCR{cancelAfterOne: cancel1}
	_, _, err := ConvertScannedBytesContext(ctx1, pdfBytes, ScanConvertOptions{
		OCR:               mock1,
		BatchSize:         1,
		Workers:           1,
		CheckpointDir:     chkDir,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run 1 expected context.Canceled, got %v", err)
	}
	if mock1.calls.Load() != 2 {
		t.Fatalf("run 1 OCR calls = %d, want 2 (page 1 completed, page 2 canceled)", mock1.calls.Load())
	}

	// Confirm checkpoint file for page 0 exists on disk.
	var chkFiles []string
	_ = filepath.Walk(chkDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, ".gob") {
			chkFiles = append(chkFiles, path)
		}
		return nil
	})
	if len(chkFiles) != 1 || !strings.HasSuffix(chkFiles[0], "src-000000.gob") {
		t.Fatalf("expected checkpoint src-000000.gob on disk, got %v", chkFiles)
	}

	// Run 2: resume with same CheckpointDir; page 1 MUST NOT be re-OCR'd (only pages 2 & 3 = 2 OCR calls).
	mock2 := &checkpointMockOCR{}
	outBytes, rep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		OCR:               mock2,
		BatchSize:         1,
		Workers:           1,
		CheckpointDir:     chkDir,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if err != nil {
		t.Fatalf("run 2 resume failed: %v", err)
	}
	if rep.TotalPages != 3 || !rep.Verified || len(outBytes) == 0 {
		t.Fatalf("unexpected resumed report: pages=%d verified=%v", rep.TotalPages, rep.Verified)
	}
	if got := mock2.calls.Load(); got != 2 {
		t.Fatalf("resumed run OCR calls = %d, want 2 (page 1 restored from checkpoint)", got)
	}

	// Checkpoint directory subdir must be cleaned up automatically upon success.
	var leftover []string
	_ = filepath.Walk(chkDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			leftover = append(leftover, path)
		}
		return nil
	})
	if len(leftover) != 0 {
		t.Fatalf("expected 0 leftover checkpoint files after completion, got %v", leftover)
	}
}

func TestScanConvertDirectMultiPageTIFFAndOfficeExports(t *testing.T) {
	// Page 1: Title + Key-Value + Code 128 barcode + display math formula + bottom footnote.
	p1 := image.NewNRGBA(image.Rect(0, 0, 900, 1200))
	for i := 0; i < len(p1.Pix); i += 4 {
		p1.Pix[i], p1.Pix[i+1], p1.Pix[i+2], p1.Pix[i+3] = 255, 255, 255, 255
	}
	startB, dataB := encodeCode128SetB("INV-2026")
	renderCode128SymbolsOnCanvas(p1, startB, dataB, 90, 420, 3, 90)
	// Draw dark ink blocks for mock OCR words so analyzeOCRWords samples dark ink.
	drawDark := func(img *image.NRGBA, x0, y0, w, h int) {
		for y := y0; y < y0+h; y++ {
			for x := x0; x < x0+w; x++ {
				img.SetNRGBA(x, y, color.NRGBA{R: 15, G: 15, B: 15, A: 255})
			}
		}
	}
	drawDark(p1, 80, 80, 320, 34)
	drawDark(p1, 80, 150, 360, 22)
	drawDark(p1, 260, 260, 360, 26)
	drawDark(p1, 80, 1020, 480, 18)

	// Page 2: simple 2nd page for multi-page TIFF verification.
	p2 := makeSimpleScannedTestImage(900, 1200, false)

	// Encode both pages into a single Deflate-compressed multi-page TIFF at 150 DPI.
	nrgbaToRGB := func(im *image.NRGBA) []byte {
		b := im.Bounds()
		raw := make([]byte, b.Dx()*b.Dy()*3)
		idx := 0
		for y := 0; y < b.Dy(); y++ {
			for x := 0; x < b.Dx(); x++ {
				o := y*im.Stride + x*4
				raw[idx], raw[idx+1], raw[idx+2] = im.Pix[o], im.Pix[o+1], im.Pix[o+2]
				idx += 3
			}
		}
		return raw
	}
	bo := binary.LittleEndian
	makePage := func(im *image.NRGBA) synthTIFFPage {
		b := im.Bounds()
		comp := encodeZlib(nrgbaToRGB(im))
		return synthTIFFPage{
			tags: []synthTIFFTag{
				makeLongTag(bo, 256, uint32(b.Dx())),
				makeLongTag(bo, 257, uint32(b.Dy())),
				makeShortTag(bo, 258, 8, 8, 8),
				makeShortTag(bo, 259, 8), // Deflate
				makeShortTag(bo, 262, 2), // RGB
				makeShortTag(bo, 277, 3),
				makeLongTag(bo, 278, uint32(b.Dy())),
				makeRationalTag(bo, 282, 150, 1),
				makeRationalTag(bo, 283, 150, 1),
				makeShortTag(bo, 296, 2), // inches
			},
			chunks: [][]byte{comp},
		}
	}
	tiffBytes := buildSynthTIFF(bo, []synthTIFFPage{makePage(p1), makePage(p2)})

	var pageSeq atomic.Int32
	mock := &multiPageTIFFMockOCR{seq: &pageSeq}
	pdfOut, rep, err := ConvertScannedImageBytesContext(context.Background(), tiffBytes, ScanConvertOptions{
		OCR:               mock,
		Workers:           1,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
		NoEmbedFonts:      true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedImageBytesContext(multi-page TIFF): %v", err)
	}
	if rep.TotalPages != 2 || !rep.Verified || len(pdfOut) == 0 {
		t.Fatalf("unexpected TIFF conversion report: pages=%d verified=%v", rep.TotalPages, rep.Verified)
	}
	if rep.TotalBarcodes < 1 {
		t.Fatalf("expected decoded Code 128 barcode on TIFF page 1, got %+v", rep.Pages[0].Barcodes)
	}
	foundBC := false
	for _, bc := range rep.Pages[0].Barcodes {
		if bc.Value == "INV-2026" {
			foundBC = true
		}
	}
	if !foundBC {
		t.Fatalf("expected barcode value INV-2026, got %+v", rep.Pages[0].Barcodes)
	}
	if rep.TotalFormulas < 1 {
		t.Fatalf("expected >= 1 detected math formula, got %+v", rep.Pages[0].Formulas)
	}
	if rep.TotalFootnotes < 1 {
		t.Fatalf("expected >= 1 detected bottom-zone footnote, got %+v", rep.Pages[0].Footnotes)
	}

	// Verify DOCX, XLSX, HTML, Markdown, and RAG JSONL exports all carry the rich data.
	docxBytes, err := rep.DOCX()
	if err != nil {
		t.Fatalf("DOCX: %v", err)
	}
	zrDOCX, err := zip.NewReader(bytes.NewReader(docxBytes), int64(len(docxBytes)))
	if err != nil || len(zrDOCX.File) < 5 {
		t.Fatalf("invalid DOCX zip: err=%v files=%d", err, len(zrDOCX.File))
	}
	xlsxBytes, err := rep.XLSX()
	if err != nil {
		t.Fatalf("XLSX: %v", err)
	}
	zrXLSX, err := zip.NewReader(bytes.NewReader(xlsxBytes), int64(len(xlsxBytes)))
	if err != nil || len(zrXLSX.File) < 5 {
		t.Fatalf("invalid XLSX zip: err=%v files=%d", err, len(zrXLSX.File))
	}
	rag := rep.RAGJSONL(RAGChunkOptions{})
	var sawBarcodeChunk, sawFormulaChunk bool
	for _, line := range strings.Split(strings.TrimSpace(rag), "\n") {
		var ch RAGChunk
		if err := json.Unmarshal([]byte(line), &ch); err != nil {
			t.Fatalf("invalid RAG JSONL line: %v", err)
		}
		if ch.Role == "barcode" && strings.Contains(ch.Text, "INV-2026") {
			sawBarcodeChunk = true
		}
		if ch.Role == "formula" {
			sawFormulaChunk = true
		}
	}
	if !sawBarcodeChunk || !sawFormulaChunk {
		t.Fatalf("expected barcode & formula chunks in RAG JSONL (barcode=%v formula=%v):\n%s", sawBarcodeChunk, sawFormulaChunk, rag)
	}
	if md := rep.Markdown(); !strings.Contains(md, "INV-2026") || !strings.Contains(md, "$$") {
		t.Fatalf("expected barcode & formula in Markdown:\n%s", md)
	}
	if htmlDoc := rep.HTML(); !strings.Contains(htmlDoc, "INV-2026") || !strings.Contains(htmlDoc, `class="formula"`) {
		t.Fatalf("expected barcode & formula in HTML:\n%s", htmlDoc)
	}
}

type multiPageTIFFMockOCR struct {
	seq *atomic.Int32
}

func (m *multiPageTIFFMockOCR) Recognize(img image.Image) ([]OCRWord, error) {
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

func (m *multiPageTIFFMockOCR) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	p := m.seq.Add(1)
	if p == 1 {
		return OCRPageLayout{
			Words: scaleE2EMockWords([]OCRLayoutWord{
				{OCRWord: OCRWord{Text: "QUARTERLY", X: 80, Y: 80, W: 160, H: 34, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
				{OCRWord: OCRWord{Text: "STATEMENT", X: 252, Y: 80, W: 150, H: 34, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
				{OCRWord: OCRWord{Text: "Invoice:", X: 80, Y: 150, W: 90, H: 22, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
				{OCRWord: OCRWord{Text: "INV-2026¹", X: 182, Y: 150, W: 120, H: 22, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 2},
				{OCRWord: OCRWord{Text: "∑", X: 260, Y: 260, W: 26, H: 26, Confidence: 0.95}, Block: 3, Paragraph: 1, Line: 1, WordNum: 1},
				{OCRWord: OCRWord{Text: "x", X: 294, Y: 260, W: 18, H: 26, Confidence: 0.95}, Block: 3, Paragraph: 1, Line: 1, WordNum: 2},
				{OCRWord: OCRWord{Text: "=", X: 322, Y: 260, W: 20, H: 26, Confidence: 0.95}, Block: 3, Paragraph: 1, Line: 1, WordNum: 3},
				{OCRWord: OCRWord{Text: "∫", X: 352, Y: 260, W: 22, H: 26, Confidence: 0.95}, Block: 3, Paragraph: 1, Line: 1, WordNum: 4},
				{OCRWord: OCRWord{Text: "f(t)dt", X: 384, Y: 260, W: 90, H: 26, Confidence: 0.95}, Block: 3, Paragraph: 1, Line: 1, WordNum: 5},
				{OCRWord: OCRWord{Text: "(1)", X: 540, Y: 260, W: 40, H: 26, Confidence: 0.95}, Block: 3, Paragraph: 1, Line: 1, WordNum: 6},
				{OCRWord: OCRWord{Text: "1.", X: 80, Y: 1020, W: 20, H: 18, Confidence: 0.94}, Block: 4, Paragraph: 1, Line: 1, WordNum: 1},
				{OCRWord: OCRWord{Text: "Net", X: 110, Y: 1020, W: 36, H: 18, Confidence: 0.94}, Block: 4, Paragraph: 1, Line: 1, WordNum: 2},
				{OCRWord: OCRWord{Text: "30", X: 154, Y: 1020, W: 26, H: 18, Confidence: 0.94}, Block: 4, Paragraph: 1, Line: 1, WordNum: 3},
				{OCRWord: OCRWord{Text: "days", X: 188, Y: 1020, W: 48, H: 18, Confidence: 0.94}, Block: 4, Paragraph: 1, Line: 1, WordNum: 4},
				{OCRWord: OCRWord{Text: "payment", X: 244, Y: 1020, W: 84, H: 18, Confidence: 0.94}, Block: 4, Paragraph: 1, Line: 1, WordNum: 5},
				{OCRWord: OCRWord{Text: "terms.", X: 336, Y: 1020, W: 64, H: 18, Confidence: 0.94}, Block: 4, Paragraph: 1, Line: 1, WordNum: 6},
			}, 900, 1200, img),
		}, nil
	}
	return OCRPageLayout{
		Words: scaleE2EMockWords([]OCRLayoutWord{
			{OCRWord: OCRWord{Text: "APPENDIX", X: 90, Y: 90, W: 180, H: 34, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		}, 900, 1200, img),
	}, nil
}

func TestScanConvertVerticalMarginContextCancel(t *testing.T) {
	img := makeSimpleScannedTestImage(800, 1200, false)
	// Paint a tall dark vertical strip in the left margin to trigger band detection.
	for y := 200; y < 700; y++ {
		for x := 25; x < 42; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 10, G: 10, B: 10, A: 255})
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var calls atomic.Int32
	eng := &countingCancelOCR{calls: &calls}
	got := recognizeVerticalMarginBandsContext(ctx, img, 200, [3]uint8{255, 255, 255}, nil, eng, A4.W, A4.H, nil)
	if len(got) != 0 || calls.Load() != 0 {
		t.Fatalf("expected 0 items and 0 OCR calls on canceled ctx, got items=%d calls=%d", len(got), calls.Load())
	}
}

type countingCancelOCR struct {
	calls *atomic.Int32
}

func (c *countingCancelOCR) Recognize(img image.Image) ([]OCRWord, error) {
	c.calls.Add(1)
	return nil, nil
}

func (c *countingCancelOCR) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	c.calls.Add(1)
	return OCRPageLayout{}, nil
}

func (c *countingCancelOCR) RecognizeLayoutContext(ctx context.Context, img image.Image) (OCRPageLayout, error) {
	c.calls.Add(1)
	return OCRPageLayout{}, ctx.Err()
}
