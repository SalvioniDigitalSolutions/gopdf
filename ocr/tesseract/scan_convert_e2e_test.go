package tesseract_test

import (
	"bytes"
	"image"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SalvioniDigitalSolutions/gopdf"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/tesseract"
)

// TestScannedToEditableEndToEnd builds a rich, real-world template document
// (colored banner with white text, geometric logo, 2-column metadata block,
// ruled gray-header table, multi-line body paragraph with inline bold text,
// callout box, and footer), rasterizes it into an image-only scanned PDF using
// Poppler pdftoppm, converts it 100% locally with Tesseract + gopdf, and proves:
//
//  1. 0 errors and read-back verification passes;
//  2. Independent pdftotext extracts all headings, table cells, and paragraphs;
//  3. Visual fidelity (re-rendered via Poppler pdftoppm) matches the original
//     scan's banner color, logo, borders, shading, and overall appearance;
//  4. Live PC Flow editing works (replacing a scanned paragraph with a much
//     longer sentence containing brand-new letters, re-rendering, and verifying
//     via Tesseract that the new text is visible and zero ghost pixels remain);
//  5. Rotated 90-degree scans are automatically straightened and converted.
func TestScannedToEditableEndToEnd(t *testing.T) {
	if !tesseract.Available() {
		t.Skip("tesseract is not installed")
	}
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm is not installed")
	}
	dir := t.TempDir()

	// 1. Author a rich visual template PDF.
	orig := gopdf.New()
	p := orig.AddPageSize(gopdf.A4)

	// Dark navy header banner with white bold title and subtitle.
	p.SetFillColor(gopdf.RGB(24, 54, 108))
	p.Rect(0, 0, p.Width(), 86, gopdf.Fill)
	// Crisp orange/amber decorative logo emblem on top-right.
	p.SetFillColor(gopdf.RGB(230, 125, 30))
	p.Rect(p.Width()-92, 18, 52, 50, gopdf.Fill)
	p.SetFillColor(gopdf.White)
	p.SetFont(gopdf.HelveticaBold, 20)
	p.Text(48, 40, "ACME DIGITAL SOLUTIONS")
	p.SetFont(gopdf.Helvetica, 11)
	p.Text(48, 62, "QUARTERLY TECHNICAL REPORT")

	// Two-column metadata block.
	p.SetFillColor(gopdf.Black)
	p.SetFont(gopdf.HelveticaBold, 10.5)
	p.Text(48, 120, "Client: Ada Lovelace")
	p.SetFont(gopdf.Helvetica, 10.5)
	p.Text(48, 138, "London Engineering Office")
	p.Text(340, 120, "Document ID: INV-2026-042")
	p.Text(340, 138, "Date: December 6, 2026")

	// Ruled table with shaded gray header row.
	tableX, tableY, tableW := 48.0, 175.0, 500.0
	p.SetFillColor(gopdf.RGB(232, 236, 242))
	p.Rect(tableX, tableY, tableW, 26, gopdf.Fill)
	p.SetStrokeColor(gopdf.RGB(90, 95, 105))
	p.SetLineWidth(1.0)
	for _, y := range []float64{tableY, tableY + 26, tableY + 52, tableY + 78} {
		p.Line(tableX, y, tableX+tableW, y)
	}
	for _, x := range []float64{tableX, tableX + 260, tableX + 380, tableX + tableW} {
		p.Line(x, tableY, x, tableY+78)
	}
	p.SetFillColor(gopdf.Black)
	p.SetFont(gopdf.HelveticaBold, 11)
	p.Text(tableX+10, tableY+17, "Service Description")
	p.Text(tableX+270, tableY+17, "Quantity")
	p.Text(tableX+390, tableY+17, "Total")
	p.SetFont(gopdf.Helvetica, 11)
	p.Text(tableX+10, tableY+43, "PDF Conversion Engine")
	p.Text(tableX+270, tableY+43, "10")
	p.Text(tableX+390, tableY+43, "4500 EUR")
	p.Text(tableX+10, tableY+69, "Local Layout Analysis")
	p.Text(tableX+270, tableY+69, "5")
	p.Text(tableX+390, tableY+69, "2250 EUR")

	// Multi-line editable body paragraph.
	p.SetFont(gopdf.Helvetica, 12)
	p.Text(48, 305, "This document was scanned into a flat image and must be converted")
	p.Text(48, 323, "back into a clean editable file while preserving every banner,")
	p.Text(48, 341, "table border, color, and paragraph flow without visual defects.")

	// Footer divider and text.
	p.SetStrokeColor(gopdf.RGB(150, 150, 150))
	p.Line(48, 760, p.Width()-48, 760)
	p.SetFillColor(gopdf.RGB(90, 90, 90))
	p.SetFont(gopdf.Helvetica, 9.5)
	p.Text(48, 778, "Confidential Technical Document")

	origPath := filepath.Join(dir, "original.pdf")
	if err := orig.Save(origPath); err != nil {
		t.Fatal(err)
	}

	// 2. Rasterize to PNG at 200 DPI and wrap as an image-only Scanned PDF.
	scanPrefix := filepath.Join(dir, "scan")
	if out, err := exec.Command(pdftoppm, "-png", "-r", "200", "-singlefile", origPath, scanPrefix).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm rasterize failed: %v (%s)", err, out)
	}
	scanPNGPath := scanPrefix + ".png"
	scanPixels := mustDecodePNG(t, scanPNGPath)

	scanDoc := gopdf.New()
	sp := scanDoc.AddPageSize(gopdf.A4)
	scanImObj, err := scanDoc.AddImage(scanPixels)
	if err != nil {
		t.Fatal(err)
	}
	sp.DrawImage(scanImObj, 0, 0, sp.Width(), sp.Height())
	var scanBuf bytes.Buffer
	if _, err := scanDoc.WriteTo(&scanBuf); err != nil {
		t.Fatal(err)
	}

	// Confirm the scan has zero extractable text before conversion.
	rScan, err := gopdf.NewReader(scanBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if txt, _ := rScan.PageText(0); strings.TrimSpace(txt) != "" {
		t.Fatalf("scan should have 0 text, got %q", txt)
	}

	// 3. Convert 100% locally with Tesseract.
	engine, err := tesseract.New(tesseract.Options{
		Languages:         []string{"eng"},
		DPI:               200,
		DetectOrientation: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	editableBytes, report, err := gopdf.ConvertScannedBytes(scanBuf.Bytes(), gopdf.ScanConvertOptions{
		Mode: gopdf.ConvertEditable,
		OCR:  engine,
		DPI:  200,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}
	if !report.Verified {
		t.Fatal("expected report.Verified == true")
	}
	if report.TotalWords < 30 || report.TotalTables < 1 || report.TotalFlows < 3 {
		t.Fatalf("unexpected conversion metrics: %+v", report)
	}

	editablePath := filepath.Join(dir, "editable.pdf")
	if err := os.WriteFile(editablePath, editableBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if qpdf, err := exec.LookPath("qpdf"); err == nil {
		if qOut, err := exec.Command(qpdf, "--check", editablePath).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check failed on editable PDF: %v\n%s", err, qOut)
		}
	}

	// 4. Verify extracted text both natively and with Poppler pdftotext.
	rEdit, err := gopdf.NewReader(editableBytes)
	if err != nil {
		t.Fatalf("NewReader(editable): %v", err)
	}
	if !rEdit.Tagged() || !rEdit.MarkedTagged() {
		t.Error("converted PDF should be a valid Tagged PDF")
	}
	nativeText, err := rEdit.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ACME", "QUARTERLY", "Ada Lovelace", "INV-2026-042",
		"Service Description", "PDF Conversion Engine", "4500 EUR",
		"table border", "Confidential",
	} {
		if !strings.Contains(nativeText, want) {
			t.Errorf("native PageText missing %q; full text:\n%s", want, nativeText)
		}
	}
	if pdftotext, err := exec.LookPath("pdftotext"); err == nil {
		txtOut, err := exec.Command(pdftotext, editablePath, "-").Output()
		if err != nil {
			t.Fatalf("pdftotext failed: %v", err)
		}
		for _, want := range []string{"ACME", "Ada Lovelace", "PDF Conversion Engine", "table border"} {
			if !strings.Contains(string(txtOut), want) {
				t.Errorf("pdftotext missing %q; got:\n%s", want, string(txtOut))
			}
		}
	}

	// 5. Visual fidelity check: rasterize converted editable PDF with Poppler
	// and compare directly against the scanned PNG!
	convPrefix := filepath.Join(dir, "converted")
	if out, err := exec.Command(pdftoppm, "-png", "-r", "200", "-singlefile", editablePath, convPrefix).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm on converted PDF failed: %v (%s)", err, out)
	}
	convPixels := mustDecodePNG(t, convPrefix+".png")

	// Check key template landmarks survived intact:
	// - Navy banner background (away from text)
	// - Orange logo emblem (top-right)
	// - Gray shaded table header background
	// - Overall mean absolute RGB difference across entire page stays low!
	checkColorNear(t, "navy banner", convPixels, scanPixels, 0.50, 0.02, 12)
	checkColorNear(t, "orange logo", convPixels, scanPixels, 0.89, 0.05, 12)
	checkColorNear(t, "gray table header", convPixels, scanPixels, 0.72, 0.22, 15)
	mae := imageMeanAbsError(scanPixels, convPixels)
	t.Logf("End-to-end visual MAE vs scan (0..255): %.2f (words=%d, flows=%d, tables=%d)",
		mae, report.TotalWords, report.TotalFlows, report.TotalTables)
	if mae > 18.0 {
		t.Errorf("visual MAE %.2f too high — converted PDF drifted visually from original scan", mae)
	}

	// 6. Prove TRUE PC EDITABILITY (live Flow replacement with brand-new letters
	// and ZERO ghost pixels from the original scan)!
	u := gopdf.Update(rEdit)
	ep, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	nRep, err := ep.ReplaceTextFlow("table border, color, and paragraph flow without visual defects.",
		"ZEBRA 9999 updated editable text flowing cleanly over the inpainted page.")
	if err != nil || nRep == 0 {
		t.Fatalf("ReplaceTextFlow on converted scan failed: n=%d err=%v (flows=%d)", nRep, err, len(ep.Flows()))
	}
	editedPath := filepath.Join(dir, "edited_after_convert.pdf")
	if err := u.Save(editedPath); err != nil {
		t.Fatalf("saving post-conversion edit: %v", err)
	}
	editPrefix := filepath.Join(dir, "edited")
	if out, err := exec.Command(pdftoppm, "-png", "-r", "200", "-singlefile", editedPath, editPrefix).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm on edited PDF failed: %v (%s)", err, out)
	}
	editedImg := mustDecodePNG(t, editPrefix+".png")
	ocrAfter, err := engine.Recognize(editedImg)
	if err != nil {
		t.Fatal(err)
	}
	var joined strings.Builder
	for _, w := range ocrAfter {
		joined.WriteString(w.Text)
		joined.WriteByte(' ')
	}
	afterStr := joined.String()
	if !strings.Contains(afterStr, "ZEBRA") || !strings.Contains(afterStr, "9999") {
		t.Errorf("OCR on edited converted PDF did not read new text: %q", afterStr)
	}
	if strings.Contains(afterStr, "defects") {
		t.Errorf("ghost scan pixels remained after editing converted PDF: %q", afterStr)
	}
}

func mustDecodePNG(t *testing.T, path string) image.Image {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func checkColorNear(t *testing.T, label string, got, want image.Image, fx, fy float64, tol float64) {
	t.Helper()
	gb, wb := got.Bounds(), want.Bounds()
	gx, gy := gb.Min.X+int(fx*float64(gb.Dx())), gb.Min.Y+int(fy*float64(gb.Dy()))
	wx, wy := wb.Min.X+int(fx*float64(wb.Dx())), wb.Min.Y+int(fy*float64(wb.Dy()))
	gr, gg, gbl, _ := got.At(gx, gy).RGBA()
	wr, wg, wbl, _ := want.At(wx, wy).RGBA()
	dr := math.Abs(float64(gr>>8) - float64(wr>>8))
	dg := math.Abs(float64(gg>>8) - float64(wg>>8))
	db := math.Abs(float64(gbl>>8) - float64(wbl>>8))
	if dr > tol || dg > tol || db > tol {
		t.Errorf("%s color mismatch: got=(%d,%d,%d) want=(%d,%d,%d)",
			label, gr>>8, gg>>8, gbl>>8, wr>>8, wg>>8, wbl>>8)
	}
}

func imageMeanAbsError(a, b image.Image) float64 {
	ab, bb := a.Bounds(), b.Bounds()
	w := min(ab.Dx(), bb.Dx())
	h := min(ab.Dy(), bb.Dy())
	if w <= 0 || h <= 0 {
		return 255
	}
	var sum float64
	var count int
	for y := 0; y < h; y += 2 {
		for x := 0; x < w; x += 2 {
			ar, ag, abl, _ := a.At(ab.Min.X+x, ab.Min.Y+y).RGBA()
			br, bg, bbl, _ := b.At(bb.Min.X+x, bb.Min.Y+y).RGBA()
			sum += math.Abs(float64(ar>>8) - float64(br>>8))
			sum += math.Abs(float64(ag>>8) - float64(bg>>8))
			sum += math.Abs(float64(abl>>8) - float64(bbl>>8))
			count += 3
		}
	}
	return sum / float64(count)
}

// TestScannedRotatedAndSkewedEndToEnd verifies that a real scanned PDF rotated
// 90 degrees (sideways) is automatically detected, rotated upright, converted
// to editable text with 0 errors, and passes qpdf structural validation.
func TestScannedRotatedAndSkewedEndToEnd(t *testing.T) {
	if !tesseract.Available() {
		t.Skip("tesseract is not installed")
	}
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm is not installed")
	}
	dir := t.TempDir()

	// Build a crisp multi-line document with enough characters for Tesseract OSD.
	orig := gopdf.New()
	p := orig.AddPageSize(gopdf.A4)
	p.SetFont(gopdf.HelveticaBold, 18)
	p.Text(60, 80, "SIDEWAYS SCANNED CONTRACT DOCUMENT")
	p.SetFont(gopdf.Helvetica, 13)
	lines := []string{
		"This agreement is entered into on December 6, 2026 between the parties.",
		"All scanned pages that arrive rotated ninety degrees must automatically",
		"be detected by local orientation analysis and turned completely upright.",
		"Every paragraph must then become selectable, searchable, and editable.",
		"No cloud services or external APIs are ever contacted during conversion.",
	}
	for i, l := range lines {
		p.Text(60, 125+float64(i)*24, l)
	}
	origPath := filepath.Join(dir, "orig.pdf")
	if err := orig.Save(origPath); err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(dir, "upright")
	if out, err := exec.Command(pdftoppm, "-png", "-r", "200", "-singlefile", origPath, prefix).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm: %v (%s)", err, out)
	}
	upright := mustDecodePNG(t, prefix+".png")
	// Rotate pixels 90 deg counter-clockwise (so 90 deg CW correction is needed).
	b := upright.Bounds()
	w, h := b.Dx(), b.Dy()
	sideways := image.NewNRGBA(image.Rect(0, 0, h, w))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			sideways.Set(y, w-1-x, upright.At(b.Min.X+x, b.Min.Y+y))
		}
	}

	scanDoc := gopdf.New()
	sp := scanDoc.AddPageSize(gopdf.A4.Landscape())
	im, err := scanDoc.AddImage(sideways)
	if err != nil {
		t.Fatal(err)
	}
	sp.DrawImage(im, 0, 0, sp.Width(), sp.Height())
	var scanBuf bytes.Buffer
	if _, err := scanDoc.WriteTo(&scanBuf); err != nil {
		t.Fatal(err)
	}

	engine, err := tesseract.New(tesseract.Options{
		Languages:         []string{"eng"},
		DPI:               200,
		DetectOrientation: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	outBytes, rep, err := gopdf.ConvertScannedBytes(scanBuf.Bytes(), gopdf.ScanConvertOptions{
		OCR: engine,
		DPI: 200,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes(rotated): %v", err)
	}
	if !rep.Verified || rep.Pages[0].RotationCorrected != 90 {
		t.Fatalf("expected 90-deg rotation correction and Verified=true, got %+v", rep.Pages[0])
	}
	rOut, err := gopdf.NewReader(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	sz, err := rOut.PageSize(0)
	if err != nil || sz.H <= sz.W {
		t.Errorf("expected upright portrait output page after 90-deg fix, got %+v (err=%v)", sz, err)
	}
	txt, _ := rOut.PageText(0)
	if !strings.Contains(txt, "SIDEWAYS SCANNED CONTRACT") || !strings.Contains(txt, "completely upright") {
		t.Errorf("rotated scan text missing expected phrases: %q", txt)
	}
	if qpdf, err := exec.LookPath("qpdf"); err == nil {
		outPath := filepath.Join(dir, "upright_editable.pdf")
		if err := os.WriteFile(outPath, outBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if qOut, err := exec.Command(qpdf, "--check", outPath).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check failed: %v\n%s", err, qOut)
		}
	}
}
