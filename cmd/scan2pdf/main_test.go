package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/SalvioniDigitalSolutions/gopdf"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/tesseract"
)

func TestCLIHelpAndDigitalPassThrough(t *testing.T) {
	if code := run([]string{"-h"}); code != 0 {
		t.Fatalf("-h exited with %d, want 0", code)
	}

	dir := t.TempDir()
	inPath := filepath.Join(dir, "digital.pdf")
	outPath := filepath.Join(dir, "out.pdf")

	doc := gopdf.New()
	p := doc.AddPage()
	p.SetFont(gopdf.Helvetica, 12)
	p.Text(72, 100, "Already born-digital PDF content preserved losslessly.")
	if err := doc.Save(inPath); err != nil {
		t.Fatal(err)
	}

	if code := run([]string{"-quiet", "-in", inPath, "-out", outPath}); code != 0 {
		t.Fatalf("CLI exited with %d on digital PDF", code)
	}
	r, err := gopdf.Open(outPath)
	if err != nil {
		t.Fatalf("Open(outPath): %v", err)
	}
	txt, err := r.PageText(0)
	if err != nil || !strings.Contains(txt, "Already born-digital") {
		t.Fatalf("PageText = %q, err=%v", txt, err)
	}
}

func TestCLIScannedPDFEndToEnd(t *testing.T) {
	if !tesseract.Available() {
		t.Skip("tesseract not installed")
	}
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm not installed")
	}
	dir := t.TempDir()

	// Create a digital PDF, rasterize to PNG, pack as scanned PDF.
	orig := gopdf.New()
	p := orig.AddPage()
	p.SetFont(gopdf.HelveticaBold, 18)
	p.Text(60, 80, "LOCAL CLI CONVERSION TEST")
	p.SetFont(gopdf.Helvetica, 13)
	p.Text(60, 120, "Everything runs locally with zero errors.")
	origPath := filepath.Join(dir, "orig.pdf")
	if err := orig.Save(origPath); err != nil {
		t.Fatal(err)
	}
	pngPrefix := filepath.Join(dir, "page")
	if out, err := exec.Command(pdftoppm, "-png", "-r", "180", "-singlefile", origPath, pngPrefix).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm: %v (%s)", err, out)
	}
	f, err := os.Open(pngPrefix + ".png")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	scanDoc := gopdf.New()
	sp := scanDoc.AddPage()
	im, err := scanDoc.AddImage(img)
	if err != nil {
		t.Fatal(err)
	}
	sp.DrawImage(im, 0, 0, sp.Width(), sp.Height())
	scanPath := filepath.Join(dir, "scanned.pdf")
	if err := scanDoc.Save(scanPath); err != nil {
		t.Fatal(err)
	}

	outPath := filepath.Join(dir, "scanned_editable.pdf")
	if code := run([]string{"-quiet", "-report", scanPath, outPath}); code != 0 {
		t.Fatalf("scan2pdf CLI exited with code %d", code)
	}
	r, err := gopdf.Open(outPath)
	if err != nil {
		t.Fatalf("opening CLI output: %v", err)
	}
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(txt, "LOCAL CLI CONVERSION") || !strings.Contains(txt, "zero errors") {
		t.Fatalf("CLI output text missing expected content: %q", txt)
	}
}

func TestCLIJSONReport(t *testing.T) {
	if !tesseract.Available() {
		t.Skip("tesseract not installed")
	}
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm not installed")
	}
	dir := t.TempDir()

	// Create a crisp scanned PDF with heading + paragraph.
	orig := gopdf.New()
	p := orig.AddPageSize(gopdf.A4)
	p.SetFont(gopdf.HelveticaBold, 18)
	p.Text(60, 80, "CLI JSON REPORT VERIFICATION")
	p.SetFont(gopdf.Helvetica, 12.5)
	p.Text(60, 124, "Structured JSON output exposes verified pages and layout blocks.")
	p.Text(60, 144, "Every field round trips cleanly into gopdf ScanConvertReport.")
	origPath := filepath.Join(dir, "orig.pdf")
	if err := orig.Save(origPath); err != nil {
		t.Fatal(err)
	}
	pngPrefix := filepath.Join(dir, "page")
	if out, err := exec.Command(pdftoppm, "-png", "-r", "180", "-singlefile", origPath, pngPrefix).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm: %v (%s)", err, out)
	}
	f, err := os.Open(pngPrefix + ".png")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	scanDoc := gopdf.New()
	sp := scanDoc.AddPageSize(gopdf.A4)
	im, err := scanDoc.AddImage(img)
	if err != nil {
		t.Fatal(err)
	}
	sp.DrawImage(im, 0, 0, sp.Width(), sp.Height())
	scanPath := filepath.Join(dir, "scanned.pdf")
	if err := scanDoc.Save(scanPath); err != nil {
		t.Fatal(err)
	}

	outPath := filepath.Join(dir, "editable.pdf")
	jsonPath := filepath.Join(dir, "report.json")
	if code := run([]string{"-quiet", "-dpi", "180", "-json-report", jsonPath, scanPath, outPath}); code != 0 {
		t.Fatalf("scan2pdf CLI exited with code %d", code)
	}

	rawJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("reading JSON report %s: %v", jsonPath, err)
	}
	var rep gopdf.ScanConvertReport
	if err := json.Unmarshal(rawJSON, &rep); err != nil {
		t.Fatalf("unmarshaling JSON report into ScanConvertReport: %v\n%s", err, rawJSON)
	}
	if !rep.Verified {
		t.Fatalf("expected rep.Verified == true, got false: %+v", rep)
	}
	if rep.TotalPages != 1 || len(rep.Pages) != 1 {
		t.Fatalf("expected 1 page in JSON report, got total=%d len=%d", rep.TotalPages, len(rep.Pages))
	}
	if len(rep.Pages[0].Blocks) == 0 {
		t.Fatalf("expected populated Pages[0].Blocks in JSON report, got empty: %+v", rep.Pages[0])
	}
	var allText strings.Builder
	for _, blk := range rep.Pages[0].Blocks {
		allText.WriteString(blk.Text)
		allText.WriteByte(' ')
	}
	if !strings.Contains(allText.String(), "CLI JSON REPORT") || !strings.Contains(allText.String(), "ScanConvertReport") {
		t.Errorf("JSON report Blocks missing expected text: %q", allText.String())
	}
}

func TestCLIAdvancedFlagsAndExporters(t *testing.T) {
	if !tesseract.Available() {
		t.Skip("tesseract not installed")
	}
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm not installed")
	}
	dir := t.TempDir()

	// Build a 3-page scanned PDF:
	// - Page 1: H1 heading + clickable URL/email + 3-column table
	// - Page 2: H2 heading + body paragraph
	// - Page 3: excluded by -pages 1-2
	orig := gopdf.New()

	p1 := orig.AddPageSize(gopdf.A4)
	p1.SetFont(gopdf.HelveticaBold, 20)
	p1.Text(56, 68, "QUARTERLY CLI EXPORT")
	p1.SetFont(gopdf.Helvetica, 12)
	p1.Text(56, 108, "Portal https://docs.gopdf.dev/cli and billing@gopdf.dev")
	cols := []float64{56, 220, 380}
	p1.SetFont(gopdf.HelveticaBold, 11.5)
	for i, h := range []string{"Product", "Units", "Amount"} {
		p1.Text(cols[i], 160, h)
	}
	p1.SetFont(gopdf.Helvetica, 11.5)
	rows := [][3]string{
		{"Widget", "12", "1200"},
		{"Gadget", "24", "3600"},
		{"Module", "36", "5400"},
	}
	for rIdx, row := range rows {
		y := 188.0 + float64(rIdx)*26.0
		for cIdx, cell := range row {
			p1.Text(cols[cIdx], y, cell)
		}
	}

	p2 := orig.AddPageSize(gopdf.A4)
	p2.SetFont(gopdf.HelveticaBold, 18)
	p2.Text(56, 72, "SECOND SECTION DETAILS")
	p2.SetFont(gopdf.Helvetica, 12.5)
	p2.Text(56, 118, "Selected cleanly by the page range flag and sliding batch mode.")

	p3 := orig.AddPageSize(gopdf.A4)
	p3.SetFont(gopdf.HelveticaBold, 18)
	p3.Text(56, 72, "EXCLUDED THIRD PAGE")

	origPath := filepath.Join(dir, "multi.pdf")
	if err := orig.Save(origPath); err != nil {
		t.Fatal(err)
	}
	pngPrefix := filepath.Join(dir, "pg")
	if out, err := exec.Command(pdftoppm, "-png", "-r", "180", origPath, pngPrefix).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm: %v (%s)", err, out)
	}
	scanDoc := gopdf.New()
	for i := 1; i <= 3; i++ {
		f, err := os.Open(filepath.Join(dir, "pg-"+string(rune('0'+i))+".png"))
		if err != nil {
			t.Fatalf("open pg-%d.png: %v", i, err)
		}
		img, err := png.Decode(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		sp := scanDoc.AddPageSize(gopdf.A4)
		im, err := scanDoc.AddImage(img)
		if err != nil {
			t.Fatal(err)
		}
		sp.DrawImage(im, 0, 0, sp.Width(), sp.Height())
	}
	scanPath := filepath.Join(dir, "scanned_multi.pdf")
	if err := scanDoc.Save(scanPath); err != nil {
		t.Fatal(err)
	}

	outPath := filepath.Join(dir, "out.pdf")
	mdPath := filepath.Join(dir, "out.md")
	csvDir := filepath.Join(dir, "csv_tables")
	jsonPath := filepath.Join(dir, "out.json")

	code := run([]string{
		"-quiet",
		"-dpi", "180",
		"-lang", "auto",
		"-pages", "1-2",
		"-batch-size", "1",
		"-best-effort",
		"-auto-bookmarks",
		"-markdown", mdPath,
		"-csv-tables", csvDir,
		"-json-report", jsonPath,
		scanPath, outPath,
	})
	if code != 0 {
		t.Fatalf("scan2pdf CLI exited with code %d", code)
	}

	// 1. Verify exactly 2 pages converted (page 3 excluded).
	r, err := gopdf.Open(outPath)
	if err != nil {
		t.Fatalf("Open(outPath): %v", err)
	}
	if r.NumPages() != 2 {
		t.Fatalf("NumPages = %d, want 2", r.NumPages())
	}
	t0, _ := r.PageText(0)
	t1, _ := r.PageText(1)
	if !strings.Contains(t0, "QUARTERLY CLI EXPORT") || !strings.Contains(t1, "SECOND SECTION") {
		t.Errorf("converted pages missing expected text:\np0=%q\np1=%q", t0, t1)
	}

	// 2. Verify clickable links attached on page 1.
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatal(err)
	}
	foundHTTP, foundMail := false, false
	for _, a := range annots {
		if strings.Contains(a.URL, "docs.gopdf.dev/cli") {
			foundHTTP = true
		}
		if a.URL == "mailto:billing@gopdf.dev" {
			foundMail = true
		}
	}
	if !foundHTTP || !foundMail {
		t.Errorf("expected clickable HTTP & mailto links, got annots=%+v", annots)
	}

	// 3. Verify auto-generated bookmarks (/Outlines) exist in catalog.
	if cat := r.Catalog(); cat == nil || cat["Outlines"] == nil {
		t.Errorf("expected /Outlines in catalog when -auto-bookmarks is set")
	}

	// 4. Verify Markdown export file.
	mdBytes, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("reading Markdown %s: %v", mdPath, err)
	}
	md := string(mdBytes)
	if !strings.Contains(md, "QUARTERLY CLI EXPORT") || !strings.Contains(md, "| Widget |") || strings.Contains(md, "EXCLUDED THIRD PAGE") {
		t.Errorf("unexpected Markdown output:\n%s", md)
	}

	// 5. Verify CSV table export file.
	csvEntries, err := os.ReadDir(csvDir)
	if err != nil || len(csvEntries) < 1 {
		t.Fatalf("expected >= 1 CSV table file in %s, got entries=%v err=%v", csvDir, csvEntries, err)
	}
	csvBytes, err := os.ReadFile(filepath.Join(csvDir, csvEntries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(csvBytes), "Widget") || !strings.Contains(string(csvBytes), "3600") {
		t.Errorf("CSV export missing table cells:\n%s", string(csvBytes))
	}
}

func TestCLIV2ArchivalHTMLStreamAndResume(t *testing.T) {
	if !tesseract.Available() {
		t.Skip("tesseract not installed")
	}
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm not installed")
	}
	dir := t.TempDir()

	// Create a crisp scanned invoice PDF.
	orig := gopdf.New()
	p := orig.AddPageSize(gopdf.A4)
	p.SetFont(gopdf.HelveticaBold, 18)
	p.Text(56, 72, "ARCHIVAL INVOICE RECORD")
	p.SetFont(gopdf.Helvetica, 12.5)
	p.Text(56, 118, "Invoice Number: INV-2026-441")
	p.Text(56, 144, "Total Due: $1,850.00")
	origPath := filepath.Join(dir, "orig.pdf")
	if err := orig.Save(origPath); err != nil {
		t.Fatal(err)
	}
	pngPrefix := filepath.Join(dir, "inv")
	if out, err := exec.Command(pdftoppm, "-png", "-r", "180", "-singlefile", origPath, pngPrefix).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm: %v (%s)", err, out)
	}
	f, err := os.Open(pngPrefix + ".png")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	scanDoc := gopdf.New()
	sp := scanDoc.AddPageSize(gopdf.A4)
	im, err := scanDoc.AddImage(img)
	if err != nil {
		t.Fatal(err)
	}
	sp.DrawImage(im, 0, 0, sp.Width(), sp.Height())
	inDir := filepath.Join(dir, "in_batch")
	outDir := filepath.Join(dir, "out_batch")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scanPath := filepath.Join(inDir, "invoice.pdf")
	if err := scanDoc.Save(scanPath); err != nil {
		t.Fatal(err)
	}

	// 1. Single-file run with -pdfa 2u, -html, -stream-media, -clean-borders, -highlight-low-conf.
	outPDF := filepath.Join(dir, "invoice_pdfa.pdf")
	outHTML := filepath.Join(dir, "invoice.html")
	outJSON := filepath.Join(dir, "invoice.json")
	if code := run([]string{
		"-quiet",
		"-dpi", "180",
		"-pdfa", "2u",
		"-stream-media",
		"-clean-borders",
		"-highlight-low-conf",
		"-html", outHTML,
		"-json-report", outJSON,
		scanPath, outPDF,
	}); code != 0 {
		t.Fatalf("scan2pdf CLI (-pdfa 2u -stream-media -html) exited with %d", code)
	}

	r, err := gopdf.Open(outPDF)
	if err != nil {
		t.Fatalf("Open(outPDF): %v", err)
	}
	if issues := r.CheckPDFA(gopdf.PDFA2u); len(issues) > 0 {
		t.Errorf("CLI PDF/A-2u output has issues: %v", issues)
	}
	htmlBytes, err := os.ReadFile(outHTML)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(htmlBytes), "<!DOCTYPE html>") || !strings.Contains(string(htmlBytes), "ARCHIVAL INVOICE RECORD") {
		t.Errorf("HTML export missing expected content:\n%s", string(htmlBytes))
	}
	rawJSON, err := os.ReadFile(outJSON)
	if err != nil {
		t.Fatal(err)
	}
	var rep gopdf.ScanConvertReport
	if err := json.Unmarshal(rawJSON, &rep); err != nil {
		t.Fatal(err)
	}
	if !rep.PDFAVerified || rep.TotalKeyValues < 1 {
		t.Errorf("expected PDFAVerified=true and >=1 KeyValue, got pdfa=%v kvs=%d", rep.PDFAVerified, rep.TotalKeyValues)
	}

	// 2. Batch directory run + -resume skipping already converted file!
	if code := run([]string{"-quiet", "-dpi", "180", "-in", inDir, "-out", outDir}); code != 0 {
		t.Fatalf("batch run 1 exited with %d", code)
	}
	outBatchPDF := filepath.Join(outDir, "invoice.pdf")
	fi1, err := os.Stat(outBatchPDF)
	if err != nil {
		t.Fatal(err)
	}
	// Second run with -resume MUST skip invoice.pdf cleanly without rewriting it.
	if code := run([]string{"-quiet", "-dpi", "180", "-resume", "-in", inDir, "-out", outDir}); code != 0 {
		t.Fatalf("batch run 2 (-resume) exited with %d", code)
	}
	fi2, err := os.Stat(outBatchPDF)
	if err != nil {
		t.Fatal(err)
	}
	if !fi2.ModTime().Equal(fi1.ModTime()) {
		t.Errorf("-resume rewrote already-converted PDF (%v -> %v)", fi1.ModTime(), fi2.ModTime())
	}
}

func TestCLIV3PDFUAImageInputOfficeAndWatchMode(t *testing.T) {
	if !tesseract.Available() {
		t.Skip("tesseract not installed")
	}
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm not installed")
	}
	dir := t.TempDir()

	// Render a crisp invoice PNG to test direct non-PDF image input (no PDF wrapper!).
	orig := gopdf.New()
	p := orig.AddPageSize(gopdf.A4)
	p.SetFont(gopdf.HelveticaBold, 18)
	p.Text(56, 72, "ACCESSIBLE INVOICE SUMMARY")
	p.SetFont(gopdf.Helvetica, 12.5)
	p.Text(56, 120, "Invoice Number: INV-2026-990")
	p.Text(56, 148, "Amount Due: $2,450.00")
	origPath := filepath.Join(dir, "orig.pdf")
	if err := orig.Save(origPath); err != nil {
		t.Fatal(err)
	}
	pngPrefix := filepath.Join(dir, "scan_page")
	if out, err := exec.Command(pdftoppm, "-png", "-r", "180", "-singlefile", origPath, pngPrefix).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm: %v (%s)", err, out)
	}
	pngPath := pngPrefix + ".png"

	// 1. Direct PNG input -> dual PDF/A-2u + PDF/UA-1 + DOCX + XLSX + RAG JSONL + BackdropDPI.
	outPDF := filepath.Join(dir, "direct_img_editable.pdf")
	outDOCX := filepath.Join(dir, "direct_img.docx")
	outXLSX := filepath.Join(dir, "direct_img.xlsx")
	outRAG := filepath.Join(dir, "direct_img.jsonl")
	outJSON := filepath.Join(dir, "direct_img.json")

	if code := run([]string{
		"-quiet",
		"-dpi", "180",
		"-backdrop-dpi", "120",
		"-pdfa", "2u",
		"-pdfua",
		"-docx", outDOCX,
		"-xlsx", outXLSX,
		"-rag-jsonl", outRAG,
		"-json-report", outJSON,
		pngPath, outPDF,
	}); code != 0 {
		t.Fatalf("scan2pdf CLI (direct image + PDF/A-2u + PDF/UA-1 + Office/RAG) exited with %d", code)
	}

	r, err := gopdf.Open(outPDF)
	if err != nil {
		t.Fatalf("Open(outPDF): %v", err)
	}
	if issues := r.CheckPDFA(gopdf.PDFA2u); len(issues) > 0 {
		t.Errorf("CLI PDF/A-2u issues: %v", issues)
	}
	if issues := gopdf.CheckPDFUA(r); len(issues) > 0 {
		t.Errorf("CLI PDF/UA-1 issues: %v", issues)
	}

	// Verify DOCX & XLSX ZIP structures and RAG JSONL output.
	docxBytes, err := os.ReadFile(outDOCX)
	if err != nil {
		t.Fatal(err)
	}
	if zr, err := zip.NewReader(bytes.NewReader(docxBytes), int64(len(docxBytes))); err != nil || len(zr.File) < 5 {
		t.Fatalf("invalid DOCX archive: err=%v files=%d", err, len(zr.File))
	}
	xlsxBytes, err := os.ReadFile(outXLSX)
	if err != nil {
		t.Fatal(err)
	}
	if zr, err := zip.NewReader(bytes.NewReader(xlsxBytes), int64(len(xlsxBytes))); err != nil || len(zr.File) < 5 {
		t.Fatalf("invalid XLSX archive: err=%v files=%d", err, len(zr.File))
	}
	ragBytes, err := os.ReadFile(outRAG)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ragBytes), "ACCESSIBLE INVOICE SUMMARY") {
		t.Errorf("RAG JSONL missing document text:\n%s", string(ragBytes))
	}

	// 2. Hot-folder -watch mode test with digital PDF drop and clean context cancel.
	watchIn := filepath.Join(dir, "watch_in")
	watchOut := filepath.Join(dir, "watch_out")
	if err := os.MkdirAll(watchIn, 0o755); err != nil {
		t.Fatal(err)
	}
	dropDoc := gopdf.New()
	dp := dropDoc.AddPage()
	dp.SetFont(gopdf.Helvetica, 12)
	dp.Text(72, 100, "Hot-folder dropped document")
	if err := dropDoc.Save(filepath.Join(watchIn, "dropped.pdf")); err != nil {
		t.Fatal(err)
	}

	wCtx, wCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer wCancel()
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- runContext(wCtx, []string{
			"-quiet",
			"-watch",
			"-watch-interval", "40ms",
			"-in", watchIn,
			"-out", watchOut,
		})
	}()

	expectedOut := filepath.Join(watchOut, "dropped.pdf")
	deadline := time.Now().Add(2500 * time.Millisecond)
	converted := false
	for time.Now().Before(deadline) {
		if isValidConvertedOutput(expectedOut, "") {
			converted = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	wCancel()
	code := <-doneCh
	if code != 0 {
		t.Fatalf("-watch exited with %d, want 0", code)
	}
	if !converted {
		t.Fatalf("-watch did not convert dropped.pdf into %s", expectedOut)
	}
}

func TestCLIV4PDFA3EmbedJSONMergeImagesAndRedactPII(t *testing.T) {
	if !tesseract.Available() {
		t.Skip("tesseract not installed")
	}
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm not installed")
	}
	dir := t.TempDir()
	imgDir := filepath.Join(dir, "photos")
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	renderPagePNG := func(title, line1, outName string) {
		doc := gopdf.New()
		p := doc.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 18)
		p.Text(56, 72, title)
		p.SetFont(gopdf.Helvetica, 13)
		p.Text(56, 120, line1)
		pdfTmp := filepath.Join(dir, outName+".pdf")
		if err := doc.Save(pdfTmp); err != nil {
			t.Fatal(err)
		}
		prefix := filepath.Join(imgDir, outName)
		if out, err := exec.Command(pdftoppm, "-png", "-r", "180", "-singlefile", pdfTmp, prefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm: %v (%s)", err, out)
		}
	}
	renderPagePNG("PAGE TWO FIRST", "SSN 123-45-6789 CONFIDENTIAL", "page2")
	renderPagePNG("PAGE TEN SECOND", "Email: billing@acme.test", "page10")

	mergedPDF := filepath.Join(dir, "merged_pdfa3.pdf")
	if code := run([]string{
		"-quiet",
		"-dpi", "180",
		"-merge-images",
		"-pdfa", "3u",
		"-pdfua",
		"-embed-json",
		"-redact-pii", "ssn,email",
		"-in", imgDir,
		"-out", mergedPDF,
	}); code != 0 {
		t.Fatalf("scan2pdf CLI (-merge-images -pdfa 3u -embed-json -redact-pii) exited with %d", code)
	}

	r, err := gopdf.Open(mergedPDF)
	if err != nil {
		t.Fatalf("Open(mergedPDF): %v", err)
	}
	if r.NumPages() != 2 {
		t.Fatalf("expected 2 merged pages, got %d", r.NumPages())
	}
	// Verify natural sort order: page2 came BEFORE page10!
	t0, _ := r.PageText(0)
	t1, _ := r.PageText(1)
	if !strings.Contains(t0, "PAGE TWO") || !strings.Contains(t1, "PAGE TEN") {
		t.Fatalf("natural sort order mismatch:\npage 0: %q\npage 1: %q", t0, t1)
	}
	// Verify PII was burned out in one pass!
	if strings.Contains(t0, "123-45-6789") || strings.Contains(t1, "billing@acme.test") {
		t.Fatalf("PII survived CLI -redact-pii:\npage 0: %q\npage 1: %q", t0, t1)
	}
}

func TestCLIV5PresetConfigExportsLinearizeAndDoneDir(t *testing.T) {
	if _, err := exec.LookPath("tesseract"); err != nil {
		t.Skip("tesseract not installed")
	}
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm not installed")
	}

	dir := t.TempDir()
	inDir := filepath.Join(dir, "inbox")
	outDir := filepath.Join(dir, "outbox")
	doneDir := filepath.Join(dir, "done")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a 1-page scanned PNG containing an SSN + URL to verify -config,
	// -preset, -pdfa 4f, -pdfua2, -linearize, -txt, -hocr, -alto, -epub,
	// -redact-pii scrubbing sidecars, and -done-dir archiving!
	doc := gopdf.New()
	p := doc.AddPageSize(gopdf.A4)
	p.SetFont(gopdf.HelveticaBold, 18)
	p.Text(56, 72, "ARCHIVE SPECIFICATION")
	p.SetFont(gopdf.Helvetica, 13)
	p.Text(56, 120, "Reference https://example.org SSN 123-45-6789")
	tmpPDF := filepath.Join(dir, "src.pdf")
	if err := doc.Save(tmpPDF); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(pdftoppm, "-png", "-r", "180", "-singlefile", tmpPDF, filepath.Join(inDir, "spec")).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm: %v (%s)", err, out)
	}

	cfgPath := filepath.Join(dir, "scan2pdf.json")
	cfgJSON := `{"dpi":180,"title":"Archive Spec 2026","author":"Local CLI","linearize":true}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	txtOut := filepath.Join(dir, "dummy.txt")
	hocrOut := filepath.Join(dir, "dummy.hocr")
	altoOut := filepath.Join(dir, "dummy.alto.xml")
	epubOut := filepath.Join(dir, "dummy.epub")
	mdOut := filepath.Join(dir, "dummy.md")

	if code := run([]string{
		"-quiet",
		"-config", cfgPath,
		"-pdfa", "4f",
		"-pdfua2",
		"-embed-json",
		"-redact-pii", "ssn",
		"-done-dir", doneDir,
		"-txt", txtOut,
		"-hocr", hocrOut,
		"-alto", altoOut,
		"-epub", epubOut,
		"-markdown", mdOut,
		"-in", inDir,
		"-out", outDir,
	}); code != 0 {
		t.Fatalf("scan2pdf V5 CLI exited with %d", code)
	}

	outPDF := filepath.Join(outDir, "spec.pdf")
	rawPDF, err := os.ReadFile(outPDF)
	if err != nil {
		t.Fatalf("reading output PDF: %v", err)
	}
	if !gopdf.IsLinearized(rawPDF) {
		t.Fatalf("expected linearized PDF from -config linearize:true")
	}
	r, err := gopdf.NewReader(rawPDF)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	if issues := r.CheckPDFA(gopdf.PDFA4f); len(issues) > 0 {
		t.Fatalf("CheckPDFA(PDFA4f): %v", issues)
	}
	if issues := r.CheckPDFUA2(); len(issues) > 0 {
		t.Fatalf("CheckPDFUA2: %v", issues)
	}
	if r.Info().Title != "Archive Spec 2026" {
		t.Fatalf("expected -config Title override, got %q", r.Info().Title)
	}
	// Verify scrubbed report.json re-attached AND zero SSN in all sidecar exports!
	atts := r.Attachments()
	if len(atts) != 1 || atts[0].Name != "report.json" {
		t.Fatalf("expected scrubbed report.json attached, got %+v", atts)
	}
	for _, sidecar := range []string{
		filepath.Join(outDir, "spec.txt"),
		filepath.Join(outDir, "spec.hocr"),
		filepath.Join(outDir, "spec.alto.xml"),
		filepath.Join(outDir, "spec.md"),
	} {
		data, err := os.ReadFile(sidecar)
		if err != nil {
			t.Fatalf("missing sidecar %s: %v", sidecar, err)
		}
		if strings.Contains(string(data), "123-45-6789") {
			t.Fatalf("SSN leaked into sidecar %s", sidecar)
		}
	}
	if fi, err := os.Stat(filepath.Join(outDir, "spec.epub")); err != nil || fi.Size() < 100 {
		t.Fatalf("missing/empty EPUB export: err=%v", err)
	}
	// Verify -done-dir moved source file out of inbox into doneDir!
	if _, err := os.Stat(filepath.Join(doneDir, "spec.png")); err != nil {
		t.Fatalf("expected source spec.png archived into doneDir: %v", err)
	}
}

func TestSplitCommandArgs(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "double_quoted_path_with_spaces",
			in:   `"/Applications/My OCR/bin/ocr" --model "fast v2" {image}`,
			want: []string{"/Applications/My OCR/bin/ocr", "--model", "fast v2", "{image}"},
		},
		{
			name: "single_quoted_path_with_spaces",
			in:   `'/opt/my ocr/run.sh' '--lang={lang}' {image}`,
			want: []string{"/opt/my ocr/run.sh", "--lang={lang}", "{image}"},
		},
		{
			name: "windows_path_in_double_quotes",
			in:   `"C:\Program Files\My OCR\ocr.exe" --flag "a\"b" {image}`,
			want: []string{`C:\Program Files\My OCR\ocr.exe`, "--flag", `a"b`, "{image}"},
		},
		{
			name: "empty_quoted_arg",
			in:   `ocr --prefix "" {image}`,
			want: []string{"ocr", "--prefix", "", "{image}"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := splitCommandArgs(tc.in)
			if err != nil {
				t.Fatalf("splitCommandArgs(%q): %v", tc.in, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("splitCommandArgs(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}

	if runtime.GOOS != "windows" {
		got, err := splitCommandArgs(`/path/with\ spaces/ocr {image}`)
		if err != nil {
			t.Fatalf("escaped space failed: %v", err)
		}
		want := []string{"/path/with spaces/ocr", "{image}"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("escaped space = %#v, want %#v", got, want)
		}
	}

	if _, err := splitCommandArgs(`"/unterminated/path {image}`); err == nil {
		t.Fatal("expected error for unterminated quote")
	}
}

func TestPresetAndConfigPrecedence(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }

	t.Run("ArchivePresetDoesNotClobberExplicitPDFUA2", func(t *testing.T) {
		dpi, bdpi := 300.0, 0.0
		pdfa := "4f"
		pdfua, pdfua2 := false, true
		embedJSON, autoBM, lin, clean := false, false, false, false
		extFig, dropB, dropD, reocr, skipS := false, false, false, false, false
		explicit := map[string]bool{"pdfa": true, "pdfua2": true}

		if err := applyPresetDefaults("archive", nil, explicit,
			&dpi, &bdpi, &pdfa, &pdfua, &pdfua2,
			&embedJSON, &autoBM, &lin, &clean,
			&extFig, &dropB, &dropD, &reocr, &skipS); err != nil {
			t.Fatalf("applyPresetDefaults: %v", err)
		}
		if pdfua {
			t.Error("archive preset enabled pdfua=true despite explicit -pdfua2")
		}
		if !pdfua2 || pdfa != "4f" {
			t.Errorf("unexpected pdfa=%q pdfua2=%v", pdfa, pdfua2)
		}
		if !embedJSON || !lin {
			t.Errorf("expected archive preset defaults embedJSON=%v lin=%v", embedJSON, lin)
		}
	})

	t.Run("ConfigOverridesPresetAndCLIOverridesBoth", func(t *testing.T) {
		cfg := &cliConfigFile{
			Preset:    "archive",
			PDFA:      "4f",
			PDFUA2:    boolPtr(true),
			Linearize: boolPtr(false),
			DPI:       180,
		}
		mode, ocr, lang, pdfa := "editable", "tesseract", "eng", ""
		dpi, bdpi := 300.0, 0.0
		pdfua, pdfua2, lin, mrc, jbig2, embedJSON, extFig := false, false, false, false, false, false, false
		dropB, dropD, reocr, normL, suppB, desc := false, false, false, false, false, false
		ocrDig, diag, dew, dewC, clean, splitSp := false, false, false, false, false, false
		autoBM, streamM, skipS := false, false, false
		redactPII, pseudoPII, title, author, subject, keywords, doneD, errD := "", "", "", "", "", "", "", ""
		workers, watchWorkers := 4, 1

		// Explicit CLI flag -dpi=240 overrides config (180) and preset.
		dpi = 240
		explicit := map[string]bool{"dpi": true}

		if err := applyPresetDefaults(cfg.Preset, cfg, explicit,
			&dpi, &bdpi, &pdfa, &pdfua, &pdfua2,
			&embedJSON, &autoBM, &lin, &clean,
			&extFig, &dropB, &dropD, &reocr, &skipS); err != nil {
			t.Fatalf("applyPresetDefaults: %v", err)
		}
		applyCLIConfigDefaults(cfg, explicit,
			&mode, &ocr, &lang, &dpi, &bdpi, &pdfa, &pdfua, &pdfua2,
			&lin, &mrc, &jbig2, &embedJSON, &extFig, &dropB, &dropD,
			&reocr, &normL, &suppB, &desc, &ocrDig, &diag,
			&dew, &dewC, &clean, &splitSp, &autoBM, &streamM,
			&redactPII, &pseudoPII, &title, &author, &subject, &keywords,
			&workers, &watchWorkers, &doneD, &errD)

		if dpi != 240 {
			t.Errorf("CLI explicit dpi = %v, want 240", dpi)
		}
		if pdfa != "4f" {
			t.Errorf("config pdfa = %q, want 4f (must override archive preset 3u)", pdfa)
		}
		if lin {
			t.Error("config linearize=false was clobbered by archive preset")
		}
		if pdfua {
			t.Error("archive preset enabled pdfua=true despite config pdfua2=true")
		}
		if !pdfua2 {
			t.Error("expected config pdfua2=true")
		}
		if !embedJSON || !autoBM || !clean {
			t.Errorf("unset archive preset fields lost: embedJSON=%v autoBM=%v clean=%v", embedJSON, autoBM, clean)
		}
	})
}

func TestMoveProcessedInputAndCrossDeviceCopy(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "input.pdf")
	dst := filepath.Join(dir, "moved.pdf")
	payload := []byte("%PDF-1.4\nhello cross-device atomic move\n")
	if err := os.WriteFile(src, payload, 0o640); err != nil {
		t.Fatal(err)
	}

	if err := copyFileAtomicAndRemove(src, dst); err != nil {
		t.Fatalf("copyFileAtomicAndRemove: %v", err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source still exists after move: err=%v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("moved content mismatch: err=%v len=%d", err, len(got))
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o640 {
			t.Errorf("preserved mode = %#o, want 0640", fi.Mode().Perm())
		}
	}

	// Missing source must return an error instead of silently succeeding.
	if err := moveProcessedInput(filepath.Join(dir, "missing.pdf"), filepath.Join(dir, "done")); err == nil {
		t.Error("moveProcessedInput on missing file returned nil, want error")
	}
}

func TestBatchStemCollisionDisambiguation(t *testing.T) {
	dir := t.TempDir()
	inDir := filepath.Join(dir, "in")
	outDir := filepath.Join(dir, "out")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Put doc.pdf, doc.png (colliding stem "doc"), and unique.pdf in the same batch dir.
	makeDigitalPDF := func(path, text string) {
		doc := gopdf.New()
		p := doc.AddPage()
		p.SetFont(gopdf.Helvetica, 12)
		p.Text(72, 100, text)
		if err := doc.Save(path); err != nil {
			t.Fatal(err)
		}
	}
	makeDigitalPDF(filepath.Join(inDir, "doc.pdf"), "PDF source document")
	makeDigitalPDF(filepath.Join(inDir, "unique.pdf"), "Unique source document")

	img := image.NewRGBA(image.Rect(0, 0, 120, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 120; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	f, err := os.Create(filepath.Join(inDir, "doc.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Run batch directly with nil-OCR-safe blank image or stub OCR engine.
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	code := runBatchDir(context.Background(), inDir, outDir, "", gopdf.ScanConvertOptions{
		Mode:             gopdf.ConvertEditable,
		OCR:              nopOCREngine{},
		NoDeskew:         true,
		NoAutoRotate:     true,
		NoEmbedFonts:     true,
		NoDetectBarcodes: true,
		NoDetectMath:     true,
	}, nil, exportTargets{}, watchOptions{quiet: true})
	if code != 0 {
		t.Fatalf("runBatchDir exited with %d, want 0", code)
	}

	for _, want := range []string{"doc_pdf.pdf", "doc_png.pdf", "unique.pdf"} {
		if !isValidConvertedOutput(filepath.Join(outDir, want), "") {
			t.Errorf("expected valid output %s in %s", want, outDir)
		}
	}
}

type nopOCREngine struct{}

func (nopOCREngine) Recognize(image.Image) ([]gopdf.OCRWord, error) { return nil, nil }

type blockingOCREngine struct {
	started chan struct{}
}

func (b *blockingOCREngine) Recognize(image.Image) ([]gopdf.OCRWord, error) { return nil, nil }

func (b *blockingOCREngine) RecognizeLayout(img image.Image) (gopdf.OCRPageLayout, error) {
	return b.RecognizeLayoutContext(context.Background(), img)
}

func (b *blockingOCREngine) RecognizeLayoutContext(ctx context.Context, _ image.Image) (gopdf.OCRPageLayout, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return gopdf.OCRPageLayout{}, ctx.Err()
}

func TestResumeEncryptedOutput(t *testing.T) {
	dir := t.TempDir()
	inDir := filepath.Join(dir, "in")
	outDir := filepath.Join(dir, "out")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := gopdf.New()
	p := doc.AddPage()
	p.SetFont(gopdf.Helvetica, 12)
	p.Text(72, 100, "Encrypted resume verification")
	if err := doc.Save(filepath.Join(inDir, "secret.pdf")); err != nil {
		t.Fatal(err)
	}

	const pass = "s3cr3t-pass"
	if code := run([]string{"-quiet", "-out-password", pass, "-in", inDir, "-out", outDir}); code != 0 {
		t.Fatalf("encrypted batch run 1 exited with %d", code)
	}
	outPDF := filepath.Join(outDir, "secret.pdf")
	if isValidConvertedOutput(outPDF, "") {
		t.Fatal("encrypted output unexpectedly opened without password")
	}
	if !isValidConvertedOutput(outPDF, pass) {
		t.Fatal("isValidConvertedOutput failed to validate encrypted output with password")
	}
	fi1, err := os.Stat(outPDF)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if code := run([]string{"-quiet", "-resume", "-out-password", pass, "-in", inDir, "-out", outDir}); code != 0 {
		t.Fatalf("encrypted batch run 2 (-resume) exited with %d", code)
	}
	fi2, err := os.Stat(outPDF)
	if err != nil {
		t.Fatal(err)
	}
	if !fi2.ModTime().Equal(fi1.ModTime()) {
		t.Errorf("-resume rewrote already-converted encrypted PDF (%v -> %v)", fi1.ModTime(), fi2.ModTime())
	}
}

func TestBatchAndWatchCanceledNeverQuarantines(t *testing.T) {
	makeScanPNG := func(path string) {
		img := image.NewRGBA(image.Rect(0, 0, 240, 160))
		for y := 0; y < 160; y++ {
			for x := 0; x < 240; x++ {
				img.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
			}
		}
		// Draw dark text-like strokes so the page is not classified as blank.
		for y := 30; y < 110; y += 20 {
			for x := 24; x < 210; x++ {
				if (x/8)%2 == 0 {
					for dy := 0; dy < 10; dy++ {
						img.SetRGBA(x, y+dy, color.RGBA{R: 15, G: 15, B: 15, A: 255})
					}
				}
			}
		}
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := png.Encode(f, img); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("BatchCancel", func(t *testing.T) {
		dir := t.TempDir()
		inDir := filepath.Join(dir, "in")
		outDir := filepath.Join(dir, "out")
		errDir := filepath.Join(dir, "err")
		if err := os.MkdirAll(inDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(inDir, "scan.png")
		makeScanPNG(src)

		eng := &blockingOCREngine{started: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() {
			done <- runBatchDir(ctx, inDir, outDir, "", gopdf.ScanConvertOptions{
				Mode:             gopdf.ConvertEditable,
				OCR:              eng,
				NoDeskew:         true,
				NoAutoRotate:     true,
				NoEmbedFonts:     true,
				NoDetectBarcodes: true,
				NoDetectMath:     true,
			}, nil, exportTargets{}, watchOptions{errorDir: errDir, quiet: true})
		}()

		select {
		case <-eng.started:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("blocking OCR never started in batch mode")
		}
		cancel()
		code := <-done
		if code != 130 {
			t.Errorf("canceled runBatchDir exit code = %d, want 130", code)
		}
		if _, err := os.Stat(src); err != nil {
			t.Errorf("canceled batch input should remain in inbox, got err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(errDir, "scan.png")); !os.IsNotExist(err) {
			t.Errorf("canceled batch input was wrongly quarantined into errorDir")
		}
	})

	t.Run("WatchCancel", func(t *testing.T) {
		dir := t.TempDir()
		inDir := filepath.Join(dir, "in")
		outDir := filepath.Join(dir, "out")
		errDir := filepath.Join(dir, "err")
		if err := os.MkdirAll(inDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(inDir, "scan.png")
		makeScanPNG(src)

		eng := &blockingOCREngine{started: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() {
			done <- runWatchDir(ctx, inDir, outDir, "", gopdf.ScanConvertOptions{
				Mode:             gopdf.ConvertEditable,
				OCR:              eng,
				NoDeskew:         true,
				NoAutoRotate:     true,
				NoEmbedFonts:     true,
				NoDetectBarcodes: true,
				NoDetectMath:     true,
			}, nil, exportTargets{}, watchOptions{
				interval: 25 * time.Millisecond,
				errorDir: errDir,
				workers:  1,
				quiet:    true,
			})
		}()

		select {
		case <-eng.started:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("blocking OCR never started in watch mode")
		}
		cancel()
		code := <-done
		if code != 0 {
			t.Errorf("canceled runWatchDir exit code = %d, want 0", code)
		}
		if _, err := os.Stat(src); err != nil {
			t.Errorf("canceled watch input should remain in inbox, got err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(errDir, "scan.png")); !os.IsNotExist(err) {
			t.Errorf("canceled watch input was wrongly quarantined into errorDir")
		}
	})
}

func TestPrimaryBCP47LeavesAutoToTheConverter(t *testing.T) {
	for in, want := range map[string]string{"auto": "auto", "script/Latin": "auto", "deu": "de", "chi_sim": "zh-Hans"} {
		if got := primaryBCP47([]string{in}); got != want {
			t.Errorf("primaryBCP47(%q) = %q, want %q", in, got, want)
		}
	}
}
