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
	"encoding/json"
	"image"
	"image/color"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScanV5PDFA4fPDFUA2LinearizeMRCJBIG2AndArchivalExports(t *testing.T) {
	words := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "ANNUAL", X: 90, Y: 90, W: 140, H: 34, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "REPORT", X: 245, Y: 90, W: 145, H: 34, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "Visit", X: 90, Y: 180, W: 70, H: 22, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "https://example.org", X: 170, Y: 180, W: 260, H: 22, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "verified¹", X: 445, Y: 180, W: 120, H: 22, Confidence: 0.96}, Block: 2, Paragraph: 1, Line: 1, WordNum: 3},
		{OCRWord: OCRWord{Text: "Figure", X: 90, Y: 600, W: 72, H: 20, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "1:", X: 168, Y: 600, W: 22, H: 20, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "Revenue", X: 198, Y: 600, W: 95, H: 20, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 3},
		{OCRWord: OCRWord{Text: "chart", X: 300, Y: 600, W: 65, H: 20, Confidence: 0.96}, Block: 3, Paragraph: 1, Line: 1, WordNum: 4},
		{OCRWord: OCRWord{Text: "1.", X: 90, Y: 1040, W: 22, H: 18, Confidence: 0.95}, Block: 4, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "Audited", X: 120, Y: 1040, W: 82, H: 18, Confidence: 0.95}, Block: 4, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "locally.", X: 210, Y: 1040, W: 78, H: 18, Confidence: 0.95}, Block: 4, Paragraph: 1, Line: 1, WordNum: 3},
	}
	img := makeCleanWordCanvas(900, 1200, words)
	blue := color.NRGBA{R: 35, G: 95, B: 185, A: 255}
	for y := 420; y < 580; y++ {
		for x := 90; x < 340; x++ {
			img.SetNRGBA(x, y, blue)
		}
	}
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)
	mock := &e2eStaticOCR{refW: 900, refH: 1200, words: words}

	outBytes, rep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		OCR:                 mock,
		PDFA:                PDFA4f,
		PDFUA2:              true,
		EmbedStructuredData: true,
		ExtractFigures:      true,
		Linearize:           true,
		MRC:                 true,
		JBIG2:               true,
		MetadataOverride: &MetadataOverride{
			Title:    "Annual Financial Report 2026",
			Author:   "Local Archive Team",
			Subject:  "PDF/A-4f + PDF/UA-2 Verification",
			Keywords: "archival,accessible,offline",
		},
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(PDF/A-4f + PDF/UA-2 + Linearize + MRC + JBIG2): %v", err)
	}
	if !rep.PDFAVerified || !rep.PDFUA2Verified || !rep.Linearized || !rep.StructuredDataEmbedded {
		t.Fatalf("expected PDFA4f/PDFUA2/Linearized/EmbeddedJSON, got pdfa=%v pdfua2=%v lin=%v emb=%v",
			rep.PDFAVerified, rep.PDFUA2Verified, rep.Linearized, rep.StructuredDataEmbedded)
	}
	if !IsLinearized(outBytes) {
		t.Fatalf("expected IsLinearized(outBytes) == true")
	}

	r2, err := NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	if issues := r2.CheckPDFA(PDFA4f); len(issues) > 0 {
		t.Fatalf("CheckPDFA(PDFA4f) issues: %v", issues)
	}
	if issues := r2.CheckPDFUA2(); len(issues) > 0 {
		t.Fatalf("CheckPDFUA2() issues: %v", issues)
	}
	info := r2.Info()
	if info.Title != "Annual Financial Report 2026" || info.Author != "Local Archive Team" {
		t.Fatalf("metadata override mismatch: %+v", info)
	}
	atts := r2.Attachments()
	if len(atts) != 1 || atts[0].Name != "report.json" || atts[0].AFRelationship != "Data" {
		t.Fatalf("expected associated report.json, got %+v", atts)
	}

	// Verify hOCR 1.2, ALTO XML v4, EPUB 3, and rich DOCX (hyperlink + native footnotes + media PNG).
	hocr := rep.HOCR()
	if !strings.Contains(hocr, `class="ocr_page"`) || !strings.Contains(hocr, `class="ocrx_word"`) || !strings.Contains(hocr, "ANNUAL") {
		t.Fatalf("unexpected hOCR output:\n%s", hocr)
	}
	alto := rep.ALTO()
	if !strings.Contains(alto, `http://www.loc.gov/standards/alto/ns-v4#`) || !strings.Contains(alto, `CONTENT="ANNUAL"`) {
		t.Fatalf("unexpected ALTO output:\n%s", alto)
	}
	epubBytes, err := rep.EPUB()
	if err != nil {
		t.Fatalf("EPUB: %v", err)
	}
	ezr, err := zip.NewReader(bytes.NewReader(epubBytes), int64(len(epubBytes)))
	if err != nil {
		t.Fatalf("EPUB zip open: %v", err)
	}
	if len(ezr.File) == 0 || ezr.File[0].Name != "mimetype" || ezr.File[0].Method != zip.Store {
		t.Fatalf("EPUB must start with uncompressed mimetype entry")
	}

	docxBytes, err := rep.DOCX()
	if err != nil {
		t.Fatalf("DOCX: %v", err)
	}
	dzr, err := zip.NewReader(bytes.NewReader(docxBytes), int64(len(docxBytes)))
	if err != nil {
		t.Fatalf("DOCX zip open: %v", err)
	}
	var docXML, relsXML, fnXML string
	hasMedia := false
	for _, f := range dzr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		_, _ = b.ReadFrom(rc)
		_ = rc.Close()
		switch f.Name {
		case "word/document.xml":
			docXML = b.String()
		case "word/_rels/document.xml.rels":
			relsXML = b.String()
		case "word/footnotes.xml":
			fnXML = b.String()
		case "word/media/image1.png":
			hasMedia = true
		}
	}
	if !strings.Contains(docXML, "<w:hyperlink") || !strings.Contains(relsXML, "https://example.org") {
		t.Fatalf("expected rich DOCX hyperlink in document.xml & rels")
	}
	if !strings.Contains(fnXML, "Audited locally.") || !strings.Contains(docXML, "<w:footnoteReference") {
		t.Fatalf("expected native DOCX footnotes.xml + footnoteReference")
	}
	if !hasMedia {
		t.Fatalf("expected embedded word/media/image1.png in DOCX")
	}

	if qpdf, err := exec.LookPath("qpdf"); err == nil {
		p := filepath.Join(t.TempDir(), "v5_pdfa4f_lin.pdf")
		if err := os.WriteFile(p, outBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(qpdf, "--check", p).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check failed: %v\n%s", err, out)
		}
		if out, err := exec.Command(qpdf, "--check-linearization", p).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check-linearization failed: %v\n%s", err, out)
		}
	}
}

func TestScanV5PIIScrubbedReportAndSidecarsPlusPseudonymEncryptSign(t *testing.T) {
	words := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "PATIENT", X: 90, Y: 90, W: 140, H: 32, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "INTAKE", X: 245, Y: 90, W: 130, H: 32, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "SSN:", X: 90, Y: 180, W: 64, H: 24, Confidence: 0.97}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "123-45-6789", X: 164, Y: 180, W: 180, H: 24, Confidence: 0.97}, Block: 2, Paragraph: 1, Line: 1, WordNum: 2},
		{OCRWord: OCRWord{Text: "Email:", X: 90, Y: 230, W: 84, H: 24, Confidence: 0.97}, Block: 3, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "alice@clinic.example", X: 184, Y: 230, W: 280, H: 24, Confidence: 0.97}, Block: 3, Paragraph: 1, Line: 1, WordNum: 2},
	}
	img := makeCleanWordCanvas(900, 1200, words)
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)
	mock := &e2eStaticOCR{refW: 900, refH: 1200, words: words}

	// Part A: RedactPII + EmbedStructuredData + PDF/A-3u -> zero PII in PDF,
	// zero PII in re-attached report.json, AND zero PII in EVERY sidecar export!
	redBytes, redRep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		OCR:                 mock,
		PDFA:                PDFA3u,
		EmbedStructuredData: true,
		RedactPII: &PIIRedactOptions{
			BuiltinTypes: []string{"ssn", "email"},
		},
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(PDF/A-3u + EmbedJSON + RedactPII): %v", err)
	}
	if !redRep.PDFAVerified || !redRep.StructuredDataEmbedded || redRep.PIIRedactions < 2 {
		t.Fatalf("unexpected redacted report flags: pdfa=%v emb=%v red=%d",
			redRep.PDFAVerified, redRep.StructuredDataEmbedded, redRep.PIIRedactions)
	}
	rRed, err := NewReader(redBytes)
	if err != nil {
		t.Fatal(err)
	}
	if issues := rRed.CheckPDFA(PDFA3u); len(issues) > 0 {
		t.Fatalf("CheckPDFA(PDFA3u) after scrubbed report.json re-attachment: %v", issues)
	}
	atts := rRed.Attachments()
	if len(atts) != 1 || atts[0].Name != "report.json" {
		t.Fatalf("expected scrubbed report.json re-attached, got %+v", atts)
	}
	attBytes, err := atts[0].Data()
	if err != nil {
		t.Fatal(err)
	}
	var parsedAtt ScanConvertReport
	if err := json.Unmarshal(attBytes, &parsedAtt); err != nil {
		t.Fatalf("invalid re-attached report.json: %v", err)
	}
	sidecars := map[string]string{
		"reattached_json": string(attBytes),
		"markdown":        redRep.Markdown(),
		"plaintext":       redRep.PlainText(),
		"html":            redRep.HTML(),
		"hocr":            redRep.HOCR(),
		"alto":            redRep.ALTO(),
		"rag_jsonl":       redRep.RAGJSONL(RAGChunkOptions{}),
	}
	for name, content := range sidecars {
		if strings.Contains(content, "123-45-6789") || strings.Contains(content, "alice@clinic.example") {
			t.Fatalf("PII leaked into %s sidecar export:\n%s", name, content)
		}
	}

	// Part B: PseudonymizePII + AES-256 OutputEncryption + PKCS#7/PAdES Digital Signature!
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "Local Scan Signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	derCert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(derCert)
	if err != nil {
		t.Fatal(err)
	}

	secBytes, secRep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		OCR: mock,
		PseudonymizePII: &PIIPseudonymizeOptions{
			BuiltinTypes: []string{"ssn", "email"},
		},
		OutputEncryption: &ScanEncryptionOptions{
			UserPassword:  "read-pw",
			OwnerPassword: "admin-pw",
			Permissions:   AllowAll,
			Method:        AES256,
		},
		Sign: &ScanSignOptions{
			Certificate: cert,
			Signer:      key,
			Name:        "Local Scan Signer",
			Reason:      "Certified archival conversion",
			Location:    "Offline",
		},
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(Pseudonymize + Encrypt + Sign): %v", err)
	}
	if secRep.PseudonymCount < 2 || len(secRep.PseudonymMap) < 2 || !secRep.Encrypted || !secRep.Signed {
		t.Fatalf("unexpected security report: pseudo=%d map=%d enc=%v sig=%v",
			secRep.PseudonymCount, len(secRep.PseudonymMap), secRep.Encrypted, secRep.Signed)
	}
	if _, err := NewReader(secBytes); err == nil {
		t.Fatalf("expected encrypted PDF to fail without password")
	}
	rSec, err := NewReaderPassword(secBytes, "read-pw")
	if err != nil {
		t.Fatalf("NewReaderPassword: %v", err)
	}
	secTxt, _ := rSec.PageText(0)
	if strings.Contains(secTxt, "123-45-6789") || strings.Contains(secTxt, "alice@clinic.example") {
		t.Fatalf("original PII survived pseudonymization: %q", secTxt)
	}
	sigs := rSec.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("expected 1 digital signature, got %d", len(sigs))
	}
}

func TestScanV5DropBlankDropDuplicatesJP2AndDigitalImageOCR(t *testing.T) {
	// 1. 3-page stack: [Content, Identical Duplicate, Blank Back Page] -> drops 1 dup + 1 blank -> 1 page!
	words := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "UNIQUE", X: 90, Y: 90, W: 140, H: 32, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "CONTENT", X: 245, Y: 90, W: 165, H: 32, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
	}
	contentImg := makeCleanWordCanvas(900, 1200, words)
	blankImg := image.NewNRGBA(image.Rect(0, 0, 900, 1200))
	for y := 0; y < 1200; y++ {
		for x := 0; x < 900; x++ {
			blankImg.SetNRGBA(x, y, color.NRGBA{R: 252, G: 252, B: 252, A: 255})
		}
	}
	stackPDF := wrapImagesInPDF(t, []*image.NRGBA{contentImg, cloneNRGBA(contentImg), blankImg}, A4)
	mockStack := &blankAwareStaticOCR{refW: 900, refH: 1200, words: words}

	outStack, repStack, err := ConvertScannedBytesContext(context.Background(), stackPDF, ScanConvertOptions{
		OCR:                mockStack,
		DropBlankPages:     true,
		DropDuplicatePages: true,
		Workers:            1,
		NoAutoRotate:       true,
		NoDeskew:           true,
		NoVerticalMargins:  true,
	})
	if err != nil {
		t.Fatalf("DropBlank+DropDuplicate: %v", err)
	}
	if repStack.TotalPages != 1 || repStack.BlankPagesDropped != 1 || repStack.DuplicatePagesDropped != 1 {
		t.Fatalf("expected 1 page kept (1 blank + 1 dup dropped), got pages=%d blankDrop=%d dupDrop=%d",
			repStack.TotalPages, repStack.BlankPagesDropped, repStack.DuplicatePagesDropped)
	}
	rStack, err := NewReader(outStack)
	if err != nil || rStack.NumPages() != 1 {
		t.Fatalf("read-back stack failed: err=%v pages=%d", err, rStack.NumPages())
	}

	// 2. Direct JPEG 2000 (.j2k) scan image input via ConvertScannedImageBytesContext!
	j2kBytes, err := os.ReadFile(filepath.Join("testdata", "jpx", "ll_colour.j2k"))
	if err != nil {
		t.Fatalf("reading testdata/jpx/ll_colour.j2k: %v", err)
	}
	j2kPDF, j2kRep, err := ConvertScannedImageBytesContext(context.Background(), j2kBytes, ScanConvertOptions{
		OCR:               &e2eStaticOCR{refW: 900, refH: 1200, words: words},
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedImageBytesContext(j2k): %v", err)
	}
	if j2kRep.TotalPages != 1 || len(j2kPDF) < 100 {
		t.Fatalf("unexpected j2k conversion result: pages=%d bytes=%d", j2kRep.TotalPages, len(j2kPDF))
	}

	// 3. OCRDigitalImages on a born-digital page with an embedded scanned image!
	digDoc := New()
	pg := digDoc.AddPageSize(A4)
	pg.SetFont(HelveticaBold, 14)
	pg.Text(56, 60, "Born-digital financial summary header text with plenty of characters to stay digital.")
	pg.SetFont(Helvetica, 11)
	pg.Text(56, 90, "Additional digital paragraph ensuring this page is classified strictly as PageDigital.")
	embedImg := makeCleanWordCanvas(400, 200, []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "RECEIPT99", X: 30, Y: 70, W: 200, H: 40, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
	})
	imgRef, err := digDoc.AddImage(embedImg)
	if err != nil {
		t.Fatal(err)
	}
	pg.DrawImage(imgRef, 56, 200, 220, 110)
	var digBuf bytes.Buffer
	if _, err := digDoc.WriteTo(&digBuf); err != nil {
		t.Fatal(err)
	}

	digOut, digRep, err := ConvertScannedBytesContext(context.Background(), digBuf.Bytes(), ScanConvertOptions{
		OCR: &e2eStaticOCR{
			refW: 400,
			refH: 200,
			words: []OCRLayoutWord{
				{OCRWord: OCRWord{Text: "RECEIPT99", X: 30, Y: 70, W: 200, H: 40, Confidence: 0.97}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			},
		},
		OCRDigitalImages:  true,
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytesContext(OCRDigitalImages): %v", err)
	}
	if !digRep.Pages[0].PreservedDigital || digRep.Pages[0].DigitalImagesOCRed != 1 {
		t.Fatalf("expected PreservedDigital=true and DigitalImagesOCRed=1, got %+v", digRep.Pages[0])
	}
	rDig, err := NewReader(digOut)
	if err != nil {
		t.Fatal(err)
	}
	digTxt, _ := rDig.PageText(0)
	if !strings.Contains(digTxt, "Born-digital financial summary") || !strings.Contains(digTxt, "RECEIPT99") {
		t.Fatalf("expected both original digital text and embedded raster OCR text, got: %q", digTxt)
	}
}

type blankAwareStaticOCR struct {
	refW, refH int
	words      []OCRLayoutWord
}

func (m *blankAwareStaticOCR) Recognize(img image.Image) ([]OCRWord, error) {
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

func (m *blankAwareStaticOCR) RecognizeLayout(img image.Image) (OCRPageLayout, error) {
	nrgba := toNRGBA(img)
	dark := 0
	b := nrgba.Bounds()
	for y := 0; y < b.Dy(); y += 4 {
		for x := 0; x < b.Dx(); x += 4 {
			o := y*nrgba.Stride + x*4
			if nrgba.Pix[o] < 160 && nrgba.Pix[o+1] < 160 && nrgba.Pix[o+2] < 160 {
				dark++
			}
		}
	}
	if dark < 15 {
		return OCRPageLayout{}, nil
	}
	return OCRPageLayout{Words: scaleE2EMockWords(m.words, m.refW, m.refH, img)}, nil
}

func TestBuildSRGBICCProfileAndPDFA2a3a(t *testing.T) {
	// 1. Verify our pure-Go sRGB ICC v2.1.0 profile parses cleanly through gopdf's
	// own ICC color engine and maps sRGB primaries accurately.
	iccRaw := buildSRGBICCProfile()
	if len(iccRaw) < 128 || string(iccRaw[36:40]) != "acsp" {
		t.Fatalf("invalid ICC header: len=%d", len(iccRaw))
	}
	prof, err := parseICCProfile(iccRaw)
	if err != nil {
		t.Fatalf("parseICCProfile(buildSRGBICCProfile()): %v", err)
	}
	if prof.channels != 3 || !prof.hasRGBMatrix {
		t.Fatalf("expected 3-component matrix RGB ICC profile, got channels=%d matrix=%v", prof.channels, prof.hasRGBMatrix)
	}
	checkRGB := func(name string, in [3]float64) {
		got := prof.toRGB(in[:])
		for i := 0; i < 3; i++ {
			diff := got[i] - in[i]
			if diff < 0 {
				diff = -diff
			}
			if diff > 0.03 {
				t.Errorf("ICC round-trip %s channel %d: got %.3f, want %.3f", name, i, got[i], in[i])
			}
		}
	}
	checkRGB("black", [3]float64{0, 0, 0})
	checkRGB("white", [3]float64{1, 1, 1})
	checkRGB("red", [3]float64{1, 0, 0})
	checkRGB("green", [3]float64{0, 1, 0})
	checkRGB("blue", [3]float64{0, 0, 1})

	// 2. Verify PDF/A-2a and PDF/A-3a (+ embedded /AF report.json) emit embedded
	// /DestOutputProfile ICC streams and pass CheckPDFA + qpdf --check.
	words := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "ACCESSIBLE", X: 90, Y: 90, W: 200, H: 32, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "ARCHIVE", X: 305, Y: 90, W: 160, H: 32, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
	}
	img := makeCleanWordCanvas(900, 1200, words)
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)
	mock := &e2eStaticOCR{refW: 900, refH: 1200, words: words}

	for _, level := range []PDFAConformance{PDFA2a, PDFA3a} {
		outBytes, rep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
			OCR:                 mock,
			PDFA:                level,
			EmbedStructuredData: level == PDFA3a,
			NoAutoRotate:        true,
			NoDeskew:            true,
			NoVerticalMargins:   true,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytesContext(%s): %v", level, err)
		}
		if !rep.PDFAVerified {
			t.Fatalf("expected PDFAVerified=true for %s", level)
		}
		r, err := NewReader(outBytes)
		if err != nil {
			t.Fatal(err)
		}
		if issues := r.CheckPDFA(level); len(issues) > 0 {
			t.Fatalf("CheckPDFA(%s) returned issues: %v", level, issues)
		}
		// Verify /OutputIntents[0] carries a valid /DestOutputProfile ICC stream.
		intents, ok := r.resolve(r.Catalog()["OutputIntents"]).(Array)
		if !ok || len(intents) == 0 {
			t.Fatalf("%s missing /OutputIntents", level)
		}
		oiDict, ok := r.resolve(intents[0]).(Dict)
		if !ok {
			t.Fatalf("%s OutputIntent not a dict", level)
		}
		profStm, ok := r.resolve(oiDict["DestOutputProfile"]).(*rawStream)
		if !ok {
			t.Fatalf("%s OutputIntent missing /DestOutputProfile stream", level)
		}
		profBytes, err := r.decodeStream(profStm.dict, profStm.data)
		if err != nil || len(profBytes) < 128 || string(profBytes[36:40]) != "acsp" {
			t.Fatalf("%s invalid /DestOutputProfile ICC payload: err=%v len=%d", level, err, len(profBytes))
		}
		if qpdf, err := exec.LookPath("qpdf"); err == nil {
			p := filepath.Join(t.TempDir(), "pdfa_"+string(level)+".pdf")
			_ = os.WriteFile(p, outBytes, 0o644)
			if out, err := exec.Command(qpdf, "--check", p).CombinedOutput(); err != nil {
				t.Fatalf("qpdf --check(%s) failed: %v\n%s", level, err, out)
			}
		}
	}

	// 3. Negative check: untagged PDF/A-2b document must fail CheckPDFA(PDFA2a).
	// (The writer itself refuses an untagged PDF/A-2a, so write it as 2b.)
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	untaggedDoc := New()
	untaggedDoc.SetPDFA(PDFA2b)
	p := untaggedDoc.AddPage()
	p.SetFont(font, 12)
	p.Text(72, 72, "Untagged text")
	var uBuf bytes.Buffer
	if _, err := untaggedDoc.WriteTo(&uBuf); err != nil {
		t.Fatal(err)
	}
	rUntagged, err := NewReader(uBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	issues := rUntagged.CheckPDFA(PDFA2a)
	hasStructIssue := false
	for _, iss := range issues {
		if strings.Contains(iss.Rule, "StructTreeRoot") || strings.Contains(iss.Rule, "MarkInfo") {
			hasStructIssue = true
		}
	}
	if !hasStructIssue {
		t.Fatalf("expected Level A structural violations on untagged PDF, got %v", issues)
	}
}

func TestConvertSearchableForensicRasterPIIScrubRedactAndPseudonymize(t *testing.T) {
	// Build a white page with black header strokes ("PUBLIC") and bright RED
	// strokes inside the SSN bbox ("123-45-6789") so we can forensically verify
	// that ZERO red SSN pixels remain inside the embedded scan image XObject!
	words := []OCRLayoutWord{
		{OCRWord: OCRWord{Text: "PUBLIC", X: 90, Y: 90, W: 160, H: 36, Confidence: 0.98}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		{OCRWord: OCRWord{Text: "123-45-6789", X: 90, Y: 220, W: 240, H: 36, Confidence: 0.98}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
	}
	img := makeCleanWordCanvas(900, 1200, words[:1])
	red := color.NRGBA{R: 210, G: 20, B: 20, A: 255}
	for y := 224; y < 252; y++ {
		for x := 94; x < 326; x++ {
			if (x-94)%6 < 3 || y == 224 || y == 251 {
				img.SetNRGBA(x, y, red)
			}
		}
	}
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)
	mock := &e2eStaticOCR{refW: 900, refH: 1200, words: words}

	countRedInSSNBox := func(t *testing.T, pdfData []byte) (redPixels int, darkHeaderPixels int) {
		t.Helper()
		r, err := NewReader(pdfData)
		if err != nil {
			t.Fatal(err)
		}
		imgs, err := r.PageImages(0)
		if err != nil || len(imgs) == 0 {
			t.Fatalf("expected embedded scan image on searchable page, got err=%v len=%d", err, len(imgs))
		}
		dec, err := imgs[0].Decode()
		if err != nil {
			t.Fatalf("decoding embedded scan image: %v", err)
		}
		nrgba := toNRGBA(dec)
		b := nrgba.Bounds()
		sx := float64(b.Dx()) / 900.0
		sy := float64(b.Dy()) / 1200.0
		for y := int(224 * sy); y < int(252*sy) && y < b.Dy(); y++ {
			for x := int(94 * sx); x < int(326*sx) && x < b.Dx(); x++ {
				o := y*nrgba.Stride + x*4
				if int(nrgba.Pix[o])-int(nrgba.Pix[o+1]) > 80 {
					redPixels++
				}
			}
		}
		for y := int(92 * sy); y < int(124*sy) && y < b.Dy(); y++ {
			for x := int(92 * sx); x < int(248*sx) && x < b.Dx(); x++ {
				o := y*nrgba.Stride + x*4
				if nrgba.Pix[o] < 80 && nrgba.Pix[o+1] < 80 && nrgba.Pix[o+2] < 80 {
					darkHeaderPixels++
				}
			}
		}
		return redPixels, darkHeaderPixels
	}

	// Subtest A: ConvertSearchable + RedactPII -> ZERO red SSN pixels survive in image XObject!
	redOut, redRep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		Mode:              ConvertSearchable,
		OCR:               mock,
		RedactPII:         &PIIRedactOptions{BuiltinTypes: []string{"ssn"}},
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertSearchable + RedactPII: %v", err)
	}
	if redRep.PIIRedactions < 1 {
		t.Fatalf("expected >= 1 redaction mark, got %d", redRep.PIIRedactions)
	}
	if redPx, hdrPx := countRedInSSNBox(t, redOut); redPx != 0 || hdrPx == 0 {
		t.Fatalf("ConvertSearchable + RedactPII raster check failed: redSSN=%d (want 0), darkHeader=%d (want >0)", redPx, hdrPx)
	}
	rRed, err := NewReader(redOut)
	if err != nil {
		t.Fatal(err)
	}
	txt, terr := rRed.PageText(0)
	if strings.Contains(txt, "123-45-6789") || !strings.Contains(txt, "PUBLIC") {
		rawC, _ := rRed.pageContent(rRed.pages[0].dict)
		t.Fatalf("ConvertSearchable + RedactPII text check failed: txt=%q err=%v words=%+v content=%q", txt, terr, redRep.Pages[0].Words, string(rawC))
	}

	// Subtest B: ConvertSearchable + PseudonymizePII -> ZERO red SSN pixels survive in image XObject,
	// while the invisible text layer carries the reversible token [SSN_1]!
	psOut, psRep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
		Mode:              ConvertSearchable,
		OCR:               mock,
		PseudonymizePII:   &PIIPseudonymizeOptions{BuiltinTypes: []string{"ssn"}},
		NoAutoRotate:      true,
		NoDeskew:          true,
		NoVerticalMargins: true,
	})
	if err != nil {
		t.Fatalf("ConvertSearchable + PseudonymizePII: %v", err)
	}
	if psRep.PseudonymCount < 1 || len(psRep.PseudonymMap) < 1 {
		t.Fatalf("expected >= 1 pseudonym, got count=%d map=%+v", psRep.PseudonymCount, psRep.PseudonymMap)
	}
	if redPx, hdrPx := countRedInSSNBox(t, psOut); redPx != 0 || hdrPx == 0 {
		t.Fatalf("ConvertSearchable + PseudonymizePII raster check failed: redSSN=%d (want 0), darkHeader=%d (want >0)", redPx, hdrPx)
	}
	rPs, _ := NewReader(psOut)
	if txt, _ := rPs.PageText(0); strings.Contains(txt, "123-45-6789") || !strings.Contains(txt, "[SSN_1]") {
		t.Fatalf("ConvertSearchable + PseudonymizePII text check failed: %q", txt)
	}
}

func TestCheckpointV5FieldsRoundTrip(t *testing.T) {
	mrcSrc := image.NewNRGBA(image.Rect(0, 0, 32, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 32; x++ {
			mrcSrc.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 7), G: uint8(y * 9), B: 180, A: 255})
		}
	}
	orig := convertedPageData{
		index:          2,
		info:           pageClassInfo{kind: PageScanned, pageW: A4.W, pageH: A4.H},
		pageW:          A4.W,
		pageH:          A4.H,
		bgColor:        [3]uint8{250, 248, 245},
		backdropMRCImg: mrcSrc,
		dHash:          0xDEADBEEFCAFE1234,
		diagonalTexts: []ConvertedDiagonalText{
			{Text: "APPROVED", AngleDeg: 45, X: 100, Y: 200, W: 140, H: 40, FontSize: 24, Confidence: 0.94},
		},
		digitalOverlayWords: []OCRLayoutWord{
			{OCRWord: OCRWord{Text: "RECEIPT42", X: 60, Y: 210, W: 90, H: 18, Confidence: 0.96}, PointSize: 14},
		},
		report: PageConvertReport{
			Page: 2,
			Kind: PageScanned,
			Words: []ConvertedWord{
				{Text: "Hello", X: 50, Y: 60, W: 42, H: 12, Confidence: 0.99},
			},
		},
	}

	chk := &scanCheckpointer{dir: t.TempDir()}
	if err := chk.save(2, []convertedPageData{orig}); err != nil {
		t.Fatalf("chk.save: %v", err)
	}
	loaded, ok := chk.load(2)
	if !ok || len(loaded) != 1 {
		t.Fatalf("chk.load failed: ok=%v len=%d", ok, len(loaded))
	}
	got := loaded[0]
	if got.dHash != orig.dHash {
		t.Errorf("dHash mismatch: got 0x%x, want 0x%x", got.dHash, orig.dHash)
	}
	if got.backdropMRCImg == nil || got.backdropMRCImg.Bounds() != mrcSrc.Bounds() {
		t.Fatalf("backdropMRCImg did not round-trip: %v", got.backdropMRCImg)
	}
	if !bytes.Equal(got.backdropMRCImg.Pix, mrcSrc.Pix) {
		t.Errorf("backdropMRCImg pixels altered across checkpoint round-trip")
	}
	if len(got.diagonalTexts) != 1 || got.diagonalTexts[0].Text != "APPROVED" || got.diagonalTexts[0].AngleDeg != 45 {
		t.Errorf("diagonalTexts mismatch: %+v", got.diagonalTexts)
	}
	if len(got.digitalOverlayWords) != 1 || got.digitalOverlayWords[0].Text != "RECEIPT42" {
		t.Errorf("digitalOverlayWords mismatch: %+v", got.digitalOverlayWords)
	}
	if len(got.report.Words) != 1 || got.report.Words[0].Text != "Hello" {
		t.Errorf("report.Words mismatch: %+v", got.report.Words)
	}
}
