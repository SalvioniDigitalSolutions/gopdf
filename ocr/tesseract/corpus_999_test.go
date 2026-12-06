package tesseract_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/SalvioniDigitalSolutions/gopdf"
	"github.com/SalvioniDigitalSolutions/gopdf/internal/ccitt"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/tesseract"
)

// corpusEnv caches discovered local binaries and shared immutable OCR engines
// so all 25 real-world archetypes run comfortably in ~25-45s in CI.
type corpusEnv struct {
	pdftoppm    string
	pdftotext   string
	qpdf        string
	opjCompress string
	eng         *tesseract.Engine
	engMulti    *tesseract.Engine
	multiLangs  []string
	ttfSans     *gopdf.Font
	ttfBold     *gopdf.Font
	sem         chan struct{}
}

func setupCorpusEnv(t *testing.T) *corpusEnv {
	t.Helper()
	if !tesseract.Available() {
		t.Skip("tesseract is not installed")
	}
	pdftoppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip("pdftoppm is not installed")
	}
	pdftotext, _ := exec.LookPath("pdftotext")
	qpdf, _ := exec.LookPath("qpdf")
	opjCompress, _ := exec.LookPath("opj_compress")

	// DetectOrientation(img) still runs once per page via OrientationOCREngine
	// whenever ScanConvertOptions.NoAutoRotate is false; keeping
	// Options.DetectOrientation false avoids redundant second OSD subprocesses
	// inside RecognizeLayout and dark-banner crops, keeping CI fast (~35-55s).
	eng, err := tesseract.New(tesseract.Options{
		Languages:         []string{"eng"},
		DPI:               180,
		DetectOrientation: false,
	})
	if err != nil {
		t.Fatalf("tesseract.New(eng): %v", err)
	}

	// Discover installed European languages for Archetype 22. Put European
	// models first because Tesseract's LSTM prioritizes the leading language's
	// unicharset/diacritics (e.g. German umlauts ü/ä/ö and Italian à).
	avail := availableTesseractLangs()
	var multiLangs []string
	for _, want := range []string{"deu", "fra", "ita"} {
		if avail[want] {
			multiLangs = append(multiLangs, want)
		}
	}
	if len(multiLangs) == 0 {
		multiLangs = []string{"eng"}
	}
	engMulti := eng
	if !(len(multiLangs) == 1 && multiLangs[0] == "eng") {
		if em, err := tesseract.New(tesseract.Options{
			Languages:         multiLangs,
			DPI:               200,
			DetectOrientation: false,
		}); err == nil {
			engMulti = em
		}
	}

	// Load local system TrueType fonts for authoring Unicode test PDFs (e.g. €, ü, é, •).
	var ttfSans, ttfBold *gopdf.Font
	resolve := gopdf.SystemFonts()
	if b := resolve(gopdf.FontRequest{BaseFont: "Helvetica"}); len(b) > 0 {
		ttfSans, _ = gopdf.ParseFont(b)
	}
	if b := resolve(gopdf.FontRequest{BaseFont: "Helvetica-Bold", Bold: true}); len(b) > 0 {
		ttfBold, _ = gopdf.ParseFont(b)
	}

	maxConc := min(8, max(2, runtime.NumCPU()))
	return &corpusEnv{
		pdftoppm:    pdftoppm,
		pdftotext:   pdftotext,
		qpdf:        qpdf,
		opjCompress: opjCompress,
		eng:         eng,
		engMulti:    engMulti,
		multiLangs:  multiLangs,
		ttfSans:     ttfSans,
		ttfBold:     ttfBold,
		sem:         make(chan struct{}, maxConc),
	}
}

func (e *corpusEnv) acquire(t *testing.T) {
	t.Helper()
	e.sem <- struct{}{}
	t.Cleanup(func() { <-e.sem })
}

func availableTesseractLangs() map[string]bool {
	out, err := exec.Command("tesseract", "--list-langs").CombinedOutput()
	if err != nil {
		return nil
	}
	res := make(map[string]bool)
	for _, line := range strings.Split(string(out), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "List of") {
			continue
		}
		res[s] = true
	}
	return res
}

// mustSaveDocBytes serializes a *gopdf.Document to PDF bytes.
func mustSaveDocBytes(t *testing.T, doc *gopdf.Document) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("doc.WriteTo: %v", err)
	}
	return buf.Bytes()
}

// rasterizePDF renders page 1 (or single-page PDF) via Poppler pdftoppm to *image.NRGBA.
func (e *corpusEnv) rasterizePDF(t *testing.T, pdfBytes []byte, dpi int) *image.NRGBA {
	t.Helper()
	dir := t.TempDir()
	inPath := filepath.Join(dir, "in.pdf")
	if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(dir, "page")
	out, err := exec.Command(e.pdftoppm, "-png", "-r", fmt.Sprintf("%d", dpi), "-singlefile", inPath, prefix).CombinedOutput()
	if err != nil {
		t.Fatalf("pdftoppm -r %d failed: %v (%s)", dpi, err, out)
	}
	return imageToNRGBA(mustDecodePNG(t, prefix+".png"))
}

// rasterizePDFPageNum renders 1-based pageNum via Poppler pdftoppm to *image.NRGBA.
func (e *corpusEnv) rasterizePDFPageNum(t *testing.T, pdfBytes []byte, pageNum, dpi int) *image.NRGBA {
	t.Helper()
	dir := t.TempDir()
	inPath := filepath.Join(dir, "in.pdf")
	if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(dir, "page")
	pStr := fmt.Sprintf("%d", pageNum)
	out, err := exec.Command(e.pdftoppm, "-png", "-r", fmt.Sprintf("%d", dpi), "-f", pStr, "-l", pStr, "-singlefile", inPath, prefix).CombinedOutput()
	if err != nil {
		t.Fatalf("pdftoppm page %d failed: %v (%s)", pageNum, err, out)
	}
	return imageToNRGBA(mustDecodePNG(t, prefix+".png"))
}

// wrapScanImage creates a 1-page image-only scanned PDF from img at the given page size.
func wrapScanImage(t *testing.T, img image.Image, sz gopdf.PageSize) []byte {
	t.Helper()
	doc := gopdf.New()
	p := doc.AddPageSize(sz)
	im, err := doc.AddImage(img)
	if err != nil {
		t.Fatalf("AddImage: %v", err)
	}
	p.DrawImage(im, 0, 0, p.Width(), p.Height())
	return mustSaveDocBytes(t, doc)
}

// wrapScanJPEG encodes img as JPEG and embeds it as a 1-page image-only scanned PDF.
func wrapScanJPEG(t *testing.T, img image.Image, sz gopdf.PageSize, quality int) []byte {
	t.Helper()
	var jbuf bytes.Buffer
	if err := jpeg.Encode(&jbuf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	doc := gopdf.New()
	p := doc.AddPageSize(sz)
	im, err := doc.AddImageReader(bytes.NewReader(jbuf.Bytes()))
	if err != nil {
		t.Fatalf("AddImageReader: %v", err)
	}
	p.DrawImage(im, 0, 0, p.Width(), p.Height())
	return mustSaveDocBytes(t, doc)
}

func imageToNRGBA(src image.Image) *image.NRGBA {
	if n, ok := src.(*image.NRGBA); ok && n.Rect.Min.X == 0 && n.Rect.Min.Y == 0 {
		return n
	}
	b := src.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			dst.Set(x, y, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

// verifiedResult holds parsed outputs from independent verification tools.
type verifiedResult struct {
	reader    *gopdf.Reader
	pdftotext string
	pageTexts []string
	flows     [][]*gopdf.Flow
	frags     [][]gopdf.TextFragment
}

// verifyOutput runs qpdf --check, pdftotext, gopdf.NewReader, PageText,
// PageTextFragments, and Flows() against every converted PDF.
func (e *corpusEnv) verifyOutput(t *testing.T, pdfBytes []byte, rep *gopdf.ScanConvertReport, expectTextPages ...int) *verifiedResult {
	t.Helper()
	if rep != nil && !rep.Verified {
		t.Errorf("expected report.Verified == true, got false")
	}

	dir := t.TempDir()
	outPath := filepath.Join(dir, "converted.pdf")
	if err := os.WriteFile(outPath, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	if e.qpdf != "" {
		if qOut, err := exec.Command(e.qpdf, "--check", outPath).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check failed: %v\n%s", err, qOut)
		}
	}

	var ptxt string
	if e.pdftotext != "" {
		txtOut, err := exec.Command(e.pdftotext, outPath, "-").CombinedOutput()
		if err != nil {
			t.Fatalf("pdftotext failed: %v\n%s", err, txtOut)
		}
		ptxt = string(txtOut)
	}

	r, err := gopdf.NewReader(pdfBytes)
	if err != nil {
		t.Fatalf("gopdf.NewReader failed on converted PDF: %v", err)
	}
	if rep != nil && r.NumPages() != rep.TotalPages {
		t.Errorf("NumPages = %d, report.TotalPages = %d", r.NumPages(), rep.TotalPages)
	}

	u := gopdf.Update(r)
	vr := &verifiedResult{
		reader:    r,
		pdftotext: ptxt,
		pageTexts: make([]string, r.NumPages()),
		flows:     make([][]*gopdf.Flow, r.NumPages()),
		frags:     make([][]gopdf.TextFragment, r.NumPages()),
	}
	for i := 0; i < r.NumPages(); i++ {
		txt, err := r.PageText(i)
		if err != nil {
			t.Fatalf("PageText(%d): %v", i, err)
		}
		vr.pageTexts[i] = txt
		frags, err := r.PageTextFragments(i)
		if err != nil {
			t.Fatalf("PageTextFragments(%d): %v", i, err)
		}
		vr.frags[i] = frags
		pg, err := u.Page(i)
		if err != nil {
			t.Fatalf("Update.Page(%d): %v", i, err)
		}
		vr.flows[i] = pg.Flows()
	}

	for _, pi := range expectTextPages {
		if pi < 0 || pi >= r.NumPages() {
			t.Fatalf("expectTextPage %d out of range [0,%d)", pi, r.NumPages())
		}
		if len(vr.frags[pi]) == 0 {
			t.Errorf("page %d: PageTextFragments is empty", pi)
		}
		if len(vr.flows[pi]) == 0 {
			t.Errorf("page %d: Flows() is empty", pi)
		}
		if rep != nil && pi < len(rep.Pages) && !rep.Pages[pi].PreservedDigital && len(rep.Pages[pi].Blocks) == 0 {
			t.Errorf("page %d: report.Pages[%d].Blocks is empty", pi, pi)
		}
	}
	return vr
}

func assertContainsAll(t *testing.T, label, text string, wants []string) {
	t.Helper()
	norm := strings.Join(strings.Fields(text), " ")
	for _, w := range wants {
		if !strings.Contains(norm, w) {
			t.Errorf("%s missing %q;\nfull normalized text:\n%s", label, w, norm)
		}
	}
}

func assertContainsAllFold(t *testing.T, label, text string, wants []string) {
	t.Helper()
	norm := strings.ToLower(strings.Join(strings.Fields(text), " "))
	for _, w := range wants {
		if !strings.Contains(norm, strings.ToLower(w)) {
			t.Errorf("%s missing %q (case-insensitive);\nfull normalized text:\n%s", label, w, norm)
		}
	}
}

// buildRawPDF constructs a minimal valid binary PDF with numbered indirect objects.
func buildRawPDF(objs map[int][]byte, rootNum int) []byte {
	maxNum := 0
	for n := range objs {
		if n > maxNum {
			maxNum = n
		}
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n%\xE2\xE3\xCF\xD3\n")
	offsets := make([]int, maxNum+1)
	for i := 1; i <= maxNum; i++ {
		body, ok := objs[i]
		if !ok {
			continue
		}
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n", i)
		buf.Write(body)
		buf.WriteString("\nendobj\n")
	}
	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", maxNum+1)
	for i := 1; i <= maxNum; i++ {
		if offsets[i] == 0 {
			buf.WriteString("0000000000 65535 f \n")
		} else {
			fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
		}
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n",
		maxNum+1, rootNum, xrefOff)
	return buf.Bytes()
}

func rawStreamObj(dictContent string, data []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "<< %s /Length %d >>\nstream\n", dictContent, len(data))
	b.Write(data)
	b.WriteString("\nendstream")
	return b.Bytes()
}

// buildSingleRawImagePDF builds a 1-page PDF embedding raw image stream data.
func buildSingleRawImagePDF(pageW, pageH float64, imgDict string, imgData []byte, extraContent string) []byte {
	content := fmt.Sprintf("q %.4f 0 0 %.4f 0 0 cm /Im0 Do Q\n%s", pageW, pageH, extraContent)
	objs := map[int][]byte{
		1: []byte("<< /Type /Catalog /Pages 2 0 R >>"),
		2: []byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>"),
		3: []byte(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.4f %.4f] /Contents 4 0 R /Resources << /XObject << /Im0 5 0 R >> /Font << /F1 << /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> >> >> >>", pageW, pageH)),
		4: rawStreamObj("", []byte(content)),
		5: rawStreamObj("/Type /XObject /Subtype /Image "+imgDict, imgData),
	}
	return buildRawPDF(objs, 1)
}

// binarizeImage converts img to a 1-byte-per-pixel mask where 1 = black ink and 0 = white paper.
func binarizeImage(img *image.NRGBA, thresh uint8) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	pix := make([]byte, w*h)
	for y := 0; y < h; y++ {
		row := y * img.Stride
		for x := 0; x < w; x++ {
			o := row + x*4
			lum := uint8((299*int(img.Pix[o]) + 587*int(img.Pix[o+1]) + 114*int(img.Pix[o+2])) / 1000)
			if lum < thresh {
				pix[y*w+x] = 1
			}
		}
	}
	return pix
}

// encodeJBIG2MMR wraps a 1-bit pixel bitmap (1=black, 0=white) into a compliant
// PDF-embedded JBIG2 stream (Page Info seg 48 + Immediate Generic MMR seg 38 + End of Page seg 49).
func encodeJBIG2MMR(pix []byte, w, h int) []byte {
	put32 := func(b *bytes.Buffer, v int) {
		b.Write([]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
	}
	wrapSeg := func(num, kind int, body []byte) []byte {
		var s bytes.Buffer
		put32(&s, num)
		s.WriteByte(byte(kind))
		s.WriteByte(0) // 0 referred-to segments
		s.WriteByte(1) // page 1
		put32(&s, len(body))
		s.Write(body)
		return s.Bytes()
	}

	// Segment 0: Page Information (type 48, 19 bytes).
	var pInfo bytes.Buffer
	put32(&pInfo, w)
	put32(&pInfo, h)
	put32(&pInfo, 0)          // X resolution unknown
	put32(&pInfo, 0)          // Y resolution unknown
	pInfo.WriteByte(0x01)     // lossless, default pixel 0 (white), combOp OR
	pInfo.Write([]byte{0, 0}) // not striped

	// Segment 1: Immediate Generic Region (type 38, MMR flag = 1).
	var gen bytes.Buffer
	put32(&gen, w)
	put32(&gen, h)
	put32(&gen, 0)   // x = 0
	put32(&gen, 0)   // y = 0
	gen.WriteByte(0) // combOp = OR
	gen.WriteByte(1) // MMR = 1
	gen.Write(ccitt.EncodeMMR(pix, w, h, true))

	var out bytes.Buffer
	out.Write(wrapSeg(0, 48, pInfo.Bytes()))
	out.Write(wrapSeg(1, 38, gen.Bytes()))
	out.Write(wrapSeg(2, 49, nil))
	return out.Bytes()
}

// rotateNRGBA rotates src clockwise by deg in {90, 180, 270}.
func rotateNRGBACW(src *image.NRGBA, deg int) *image.NRGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	switch ((deg % 360) + 360) % 360 {
	case 90:
		dst := image.NewNRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetNRGBA(h-1-y, x, src.NRGBAAt(x, y))
			}
		}
		return dst
	case 180:
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetNRGBA(w-1-x, h-1-y, src.NRGBAAt(x, y))
			}
		}
		return dst
	case 270:
		dst := image.NewNRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetNRGBA(y, w-1-x, src.NRGBAAt(x, y))
			}
		}
		return dst
	default:
		return src
	}
}

// rotateNRGBABilinear rotates src clockwise by deg (degrees) filling exposed
// corners with fillFn(x, y).
func rotateNRGBABilinear(src *image.NRGBA, deg float64, fillFn func(x, y int) color.NRGBA) *image.NRGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	rad := -deg * math.Pi / 180.0 // inverse map from dst to src
	cosA, sinA := math.Cos(rad), math.Sin(rad)
	cx, cy := float64(w)*0.5, float64(h)*0.5
	for y := 0; y < h; y++ {
		dy := float64(y) - cy
		for x := 0; x < w; x++ {
			dx := float64(x) - cx
			sx := dx*cosA - dy*sinA + cx
			sy := dx*sinA + dy*cosA + cy
			x0, y0 := int(math.Floor(sx)), int(math.Floor(sy))
			if x0 < 0 || y0 < 0 || x0+1 >= w || y0+1 >= h {
				dst.SetNRGBA(x, y, fillFn(x, y))
				continue
			}
			fx, fy := sx-float64(x0), sy-float64(y0)
			c00 := src.NRGBAAt(x0, y0)
			c10 := src.NRGBAAt(x0+1, y0)
			c01 := src.NRGBAAt(x0, y0+1)
			c11 := src.NRGBAAt(x0+1, y0+1)
			interp := func(v00, v10, v01, v11 uint8) uint8 {
				top := float64(v00)*(1-fx) + float64(v10)*fx
				bot := float64(v01)*(1-fx) + float64(v11)*fx
				v := math.Round(top*(1-fy) + bot*fy)
				if v < 0 {
					return 0
				}
				if v > 255 {
					return 255
				}
				return uint8(v)
			}
			dst.SetNRGBA(x, y, color.NRGBA{
				R: interp(c00.R, c10.R, c01.R, c11.R),
				G: interp(c00.G, c10.G, c01.G, c11.G),
				B: interp(c00.B, c10.B, c01.B, c11.B),
				A: 255,
			})
		}
	}
	return dst
}

func cropNRGBA(src *image.NRGBA, x0, y0, w, h int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		so := (y0+y)*src.Stride + x0*4
		do := y * dst.Stride
		copy(dst.Pix[do:do+w*4], src.Pix[so:so+w*4])
	}
	return dst
}

func meanRegionRGB(img *image.NRGBA, fx0, fy0, fx1, fy1 float64) (float64, float64, float64) {
	b := img.Bounds()
	x0 := int(fx0 * float64(b.Dx()))
	y0 := int(fy0 * float64(b.Dy()))
	x1 := int(fx1 * float64(b.Dx()))
	y1 := int(fy1 * float64(b.Dy()))
	var sr, sg, sb float64
	n := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			c := img.NRGBAAt(x, y)
			sr += float64(c.R)
			sg += float64(c.G)
			sb += float64(c.B)
			n++
		}
	}
	if n == 0 {
		return 0, 0, 0
	}
	return sr / float64(n), sg / float64(n), sb / float64(n)
}

// TestCorpus999RealWorldArchetypes stress-tests all 25 real-world scanned PDF
// archetypes end-to-end using 100% local Tesseract, Poppler, and qpdf.
func TestCorpus999RealWorldArchetypes(t *testing.T) {
	env := setupCorpusEnv(t)

	// 1. Corporate invoice (dark navy banner + white title + logo + gray-header ruled table + body paragraph)
	t.Run("01_CorporateInvoice", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		// Dark navy banner with white bold title + amber logo emblem.
		p.SetFillColor(gopdf.RGB(20, 48, 102))
		p.Rect(0, 0, p.Width(), 88, gopdf.Fill)
		p.SetFillColor(gopdf.RGB(235, 130, 25))
		p.Rect(p.Width()-92, 18, 52, 52, gopdf.Fill)
		p.SetFillColor(gopdf.White)
		p.SetFont(gopdf.HelveticaBold, 20)
		p.Text(48, 42, "APEX GLOBAL INVOICE")
		p.SetFont(gopdf.Helvetica, 11)
		p.Text(48, 64, "ENTERPRISE SOFTWARE LICENSING")

		// Invoice metadata.
		p.SetFillColor(gopdf.Black)
		p.SetFont(gopdf.HelveticaBold, 11)
		p.Text(48, 122, "Bill To: Meridian Robotics Corp")
		p.SetFont(gopdf.Helvetica, 11)
		p.Text(48, 140, "Invoice Number: APX-2026-8812")
		p.Text(355, 122, "Issue Date: December 6, 2026")
		p.Text(355, 140, "Payment Terms: Net 30 Days")

		// Gray-header ruled table (4 rows x 3 cols).
		tx, ty, tw := 48.0, 178.0, 500.0
		p.SetFillColor(gopdf.RGB(228, 232, 240))
		p.Rect(tx, ty, tw, 26, gopdf.Fill)
		p.SetStrokeColor(gopdf.RGB(80, 85, 95))
		p.SetLineWidth(1.0)
		for _, y := range []float64{ty, ty + 26, ty + 52, ty + 78, ty + 104} {
			p.Line(tx, y, tx+tw, y)
		}
		for _, x := range []float64{tx, tx + 270, tx + 380, tx + tw} {
			p.Line(x, ty, x, ty+104)
		}
		p.SetFillColor(gopdf.Black)
		p.SetFont(gopdf.HelveticaBold, 11)
		p.Text(tx+10, ty+17, "Item Description")
		p.Text(tx+280, ty+17, "Quantity")
		p.Text(tx+392, ty+17, "Amount")
		p.SetFont(gopdf.Helvetica, 11)
		rows := [][3]string{
			{"Core PDF Engine License", "4", "8400 USD"},
			{"OCR Layout Verification", "2", "3200 USD"},
			{"Annual Support Package", "1", "1900 USD"},
		}
		for i, r := range rows {
			ry := ty + 43 + float64(i)*26
			p.Text(tx+10, ry, r[0])
			p.Text(tx+280, ry, r[1])
			p.Text(tx+392, ry, r[2])
		}

		// Body paragraph.
		p.SetFont(gopdf.Helvetica, 11.5)
		p.Text(48, 330, "Please remit wire payment to our Zurich treasury account within thirty days.")
		p.Text(48, 348, "Reference the invoice number on every remittance advice to prevent posting")
		p.Text(48, 366, "delays across our automated local accounting ledger.")

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		scanPDF := wrapScanImage(t, scanImg, gopdf.A4)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes: %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		wants := []string{
			"APEX GLOBAL INVOICE", "Meridian Robotics", "APX-2026-8812",
			"Item Description", "Core PDF Engine", "8400 USD", "1900 USD", "Zurich treasury",
		}
		assertContainsAll(t, "PageText", vr.pageTexts[0], wants)
		if env.pdftotext != "" {
			assertContainsAll(t, "pdftotext", vr.pdftotext, wants)
		}
		if len(rep.Pages[0].TablesDetail) < 1 {
			t.Fatalf("expected >= 1 table in TablesDetail, got %+v", rep.Pages[0])
		}
		tbl := rep.Pages[0].TablesDetail[0]
		if tbl.NumRows < 3 || tbl.NumCols < 3 {
			t.Errorf("invoice table dimensions = %dx%d, want >= 3x3; rows=%+v", tbl.NumRows, tbl.NumCols, tbl.Rows)
		}

		// Visual fidelity check against scan.
		convImg := env.rasterizePDF(t, outBytes, 180)
		checkColorNear(t, "navy banner", convImg, scanImg, 0.52, 0.02, 14)
		checkColorNear(t, "amber logo", convImg, scanImg, 0.89, 0.05, 14)
		checkColorNear(t, "gray table header", convImg, scanImg, 0.72, 0.22, 16)
		if mae := imageMeanAbsError(scanImg, convImg); mae > 18.0 {
			t.Errorf("corporate invoice MAE = %.2f > 18.0", mae)
		}
	})

	// 2. Borderless 4-column financial / bank statement (verify TablesDetail extracts Rows [][]string!)
	t.Run("02_BorderlessFinancialTable", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 17)
		p.Text(48, 56, "QUARTERLY BANK ACCOUNT STATEMENT")
		p.SetFont(gopdf.Helvetica, 10.5)
		p.Text(48, 80, "Account Holder: Helvetica Capital AG    Account: CH93-0076-2011")

		// Purely borderless 4-column table (zero vertical lines, zero grid boxes).
		colX := []float64{48, 152, 340, 468}
		p.SetFont(gopdf.HelveticaBold, 10.5)
		headers := []string{"Date", "Description", "Reference", "Amount"}
		for i, h := range headers {
			p.Text(colX[i], 130, h)
		}
		p.SetFont(gopdf.Helvetica, 10.5)
		ledger := [][4]string{
			{"2026-01-05", "Payroll Wire", "REF-1042", "12450.00"},
			{"2026-01-12", "Cloud Hosting", "REF-1088", "-1890.50"},
			{"2026-01-19", "Advisory Fee", "REF-1105", "8750.00"},
			{"2026-01-24", "Office Lease", "REF-1140", "-3200.00"},
			{"2026-01-31", "Bond Dividend", "REF-1199", "412.75"},
		}
		for rIdx, row := range ledger {
			y := 158.0 + float64(rIdx)*24.0
			for cIdx, cell := range row {
				p.Text(colX[cIdx], y, cell)
			}
		}

		p.SetFont(gopdf.Helvetica, 10.5)
		p.Text(48, 330, "Closing balance verified at end of quarterly settlement period.")

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		scanPDF := wrapScanImage(t, scanImg, gopdf.A4)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes: %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"QUARTERLY BANK", "REF-1042", "12450.00", "REF-1199", "412.75",
		})
		if len(rep.Pages[0].TablesDetail) < 1 {
			t.Fatalf("expected borderless financial table in TablesDetail, got none (blocks=%+v)", rep.Pages[0].Blocks)
		}
		tbl := rep.Pages[0].TablesDetail[0]
		if tbl.NumCols != 4 || tbl.NumRows < 5 {
			t.Fatalf("borderless table size = %dx%d, want >=5 rows x 4 cols; rows=%+v", tbl.NumRows, tbl.NumCols, tbl.Rows)
		}
		// Verify structured cell extraction across distinct columns.
		foundRow := false
		for _, row := range tbl.Rows {
			if len(row) == 4 && strings.Contains(row[0], "2026-01-05") &&
				strings.Contains(row[2], "REF-1042") && strings.Contains(row[3], "12450") {
				foundRow = true
				break
			}
		}
		if !foundRow {
			t.Errorf("TablesDetail.Rows missing accurately column-aligned ledger row; got Rows=%+v", tbl.Rows)
		}
	})

	// 3. 3-column academic/newsletter layout with full-width title and footer (exact reading order!)
	t.Run("03_ThreeColumnAcademicLayout", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		// Full-width centered title.
		p.SetFont(gopdf.HelveticaBold, 18)
		p.Text(92, 54, "JOURNAL OF DOCUMENT SYSTEMS")
		p.SetFont(gopdf.Helvetica, 10.5)
		p.Text(118, 76, "Annual Symposium on Pure Local Layout Analysis and Typography")
		p.SetStrokeColor(gopdf.RGB(100, 100, 100))
		p.Line(42, 90, p.Width()-42, 90)

		// 3 columns with wide crisp gutters (col widths ~152pt, gutters ~27pt).
		cols := []struct {
			x     float64
			lines []string
		}{
			{42, []string{
				"ALPHAONE",
				"First column begins",
				"with local parsing",
				"and clean geometry",
				"for multi column",
				"academic papers",
				"across modern",
				"ALPHATWO",
			}},
			{221, []string{
				"BETAONE",
				"Second column keeps",
				"every paragraph in",
				"natural top down",
				"sequence without",
				"mixing lines from",
				"adjacent gutters",
				"BETATWO",
			}},
			{400, []string{
				"GAMMAONE",
				"Third column ends",
				"the primary body",
				"before any full",
				"width footer text",
				"is emitted at the",
				"page bottom edge",
				"GAMMATWO",
			}},
		}
		p.SetFont(gopdf.Helvetica, 11)
		for _, c := range cols {
			for i, l := range c.lines {
				p.Text(c.x, 126+float64(i)*20, l)
			}
		}

		// Full-width footer.
		p.Line(42, 742, p.Width()-42, 742)
		p.SetFont(gopdf.Helvetica, 10.5)
		p.Text(110, 764, "FOOTERVOLUME TWELVE COPYRIGHT 2026 ARCHIVE")

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		scanPDF := wrapScanImage(t, scanImg, gopdf.A4)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes: %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)

		markers := []string{"JOURNAL", "ALPHAONE", "ALPHATWO", "BETAONE", "BETATWO", "GAMMAONE", "GAMMATWO", "FOOTERVOLUME"}
		assertContainsAll(t, "PageText", vr.pageTexts[0], markers)
		if env.pdftotext != "" {
			assertContainsAll(t, "pdftotext", vr.pdftotext, markers)
		}
		// Verify exact column reading order in both PageText and report Blocks!
		var blockConcat strings.Builder
		for _, blk := range rep.Pages[0].Blocks {
			blockConcat.WriteString(blk.Text)
			blockConcat.WriteByte('\n')
		}
		for _, src := range []struct{ name, txt string }{
			{"PageText", vr.pageTexts[0]},
			{"ReportBlocks", blockConcat.String()},
		} {
			prev := -1
			for _, m := range markers {
				idx := strings.Index(src.txt, m)
				if idx < 0 {
					t.Errorf("%s missing marker %q", src.name, m)
					continue
				}
				if idx <= prev {
					t.Errorf("%s out-of-order marker %q at %d (prev=%d);\ntext:\n%s", src.name, m, idx, prev, src.txt)
				}
				prev = idx
			}
		}
	})

	// 4. Asymmetric 25%/75% resume/brochure (colored left sidebar + main right column)
	t.Run("04_AsymmetricSidebarResume", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		// 25% colored left sidebar (~148pt wide).
		p.SetFillColor(gopdf.RGB(224, 234, 248))
		p.Rect(0, 0, 150, p.Height(), gopdf.Fill)

		p.SetFillColor(gopdf.RGB(18, 36, 72))
		p.SetFont(gopdf.HelveticaBold, 12)
		p.Text(18, 72, "SIDEBARTOP")
		p.SetFont(gopdf.Helvetica, 10.5)
		sbLines := []string{
			"Zurich, CH",
			"Go Runtime",
			"PDF Codecs",
			"OCR Systems",
			"Font Engine",
			"SIDEBAREND",
		}
		for i, l := range sbLines {
			p.Text(18, 102+float64(i)*22, l)
		}

		// 75% main right column (x = 182..555pt).
		p.SetFillColor(gopdf.Black)
		p.SetFont(gopdf.HelveticaBold, 20)
		p.Text(184, 72, "DR ELENA ROSSI")
		p.SetFont(gopdf.Helvetica, 12)
		p.Text(184, 98, "PRINCIPAL DOCUMENT ARCHITECT")
		p.SetFont(gopdf.Helvetica, 11.5)
		mainLines := []string{
			"MAINBODYSTART Led pure standard library engineering for high volume",
			"archival document pipelines across European financial institutions.",
			"Designed deterministic layout engines capable of reading complex",
			"asymmetric sidebars without interleaving adjacent columns.",
			"MAINBODYEND Delivered zero dependency local PDF conversion.",
		}
		for i, l := range mainLines {
			p.Text(184, 140+float64(i)*22, l)
		}

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		scanPDF := wrapScanImage(t, scanImg, gopdf.A4)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes: %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"SIDEBARTOP", "SIDEBAREND", "ELENA ROSSI", "MAINBODYSTART", "MAINBODYEND",
		})
		// Sidebar must not interleave with main body!
		sbTop := strings.Index(vr.pageTexts[0], "SIDEBARTOP")
		sbEnd := strings.Index(vr.pageTexts[0], "SIDEBAREND")
		mStart := strings.Index(vr.pageTexts[0], "MAINBODYSTART")
		mEnd := strings.Index(vr.pageTexts[0], "MAINBODYEND")
		if !(sbTop < sbEnd && mStart < mEnd && (sbEnd < mStart || mEnd < sbTop)) {
			t.Errorf("asymmetric sidebar interleaved with main column (sb=%d..%d main=%d..%d);\ntext:\n%s",
				sbTop, sbEnd, mStart, mEnd, vr.pageTexts[0])
		}
		// Visual check: left sidebar color preserved!
		convImg := env.rasterizePDF(t, outBytes, 180)
		checkColorNear(t, "sidebar tint", convImg, scanImg, 0.12, 0.65, 14)
	})

	// 5. Shadowed mobile-phone camera photo simulation (245->115 gradient + grain + 2.5 deg tilt)
	t.Run("05_ShadowedMobileCameraPhoto", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 17)
		p.Text(56, 72, "MOBILE CAMERA RECEIPT CAPTURE")
		p.SetFont(gopdf.Helvetica, 12.5)
		lines := []string{
			"Bright left section remains crisp while right shadow drops steeply.",
			"Uneven overhead lighting creates strong gradients across paper.",
			"Adaptive illumination normalization restores clean uniform contrast.",
			"Automatic deskew straightens a handheld camera tilt back to level.",
			"Verification token PHONE_SHADOW_OK must decode cleanly everywhere.",
			"Final receipt total confirmed at FOUR THOUSAND EIGHT HUNDRED.",
		}
		for i, l := range lines {
			p.Text(56, 118+float64(i)*28, l)
		}

		clean := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		b := clean.Bounds()
		w, h := b.Dx(), b.Dy()
		rng := rand.New(rand.NewSource(42))

		// Apply strong illumination gradient (245 top-left -> 115 bottom-right) + paper grain.
		shadowed := image.NewNRGBA(image.Rect(0, 0, w, h))
		illumAt := func(x, y int) float64 {
			tVal := 0.72*(float64(x)/float64(w)) + 0.28*(float64(y)/float64(h))
			return (245.0 - 130.0*tVal) / 255.0
		}
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				c := clean.NRGBAAt(x, y)
				k := illumAt(x, y)
				grain := float64(rng.Intn(11) - 5)
				adj := func(v uint8) uint8 {
					f := float64(v)*k + grain
					if f < 0 {
						return 0
					}
					if f > 255 {
						return 255
					}
					return uint8(math.Round(f))
				}
				shadowed.SetNRGBA(x, y, color.NRGBA{adj(c.R), adj(c.G), adj(c.B), 255})
			}
		}

		// Apply realistic 2.5 degree clockwise handheld camera tilt.
		tilted := rotateNRGBABilinear(shadowed, 2.5, func(x, y int) color.NRGBA {
			v := uint8(math.Round(255.0 * illumAt(x, y)))
			return color.NRGBA{v, v, v, 255}
		})

		scanPDF := wrapScanJPEG(t, tilted, gopdf.A4, 88)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes: %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		t.Logf("Shadowed phone scan: skewCorrected=%.2f deg, words=%d", rep.Pages[0].SkewCorrectedDeg, rep.Pages[0].WordsConverted)
		if math.Abs(rep.Pages[0].SkewCorrectedDeg) < 1.0 {
			t.Errorf("expected deskew correction for 2.5 deg tilt, got %.2f deg", rep.Pages[0].SkewCorrectedDeg)
		}
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"MOBILE CAMERA", "Bright left", "drops steeply", "Adaptive illumination",
			"PHONE_SHADOW_OK", "FOUR THOUSAND",
		})
	})

	// 6. Noisy 1-bit CCITT Group 4 fax scan with salt-and-pepper speckles
	t.Run("06_NoisyCCITTGroup4Fax", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 18)
		p.Text(56, 72, "FACSIMILE TRANSMISSION HEADER")
		p.SetFont(gopdf.Helvetica, 13)
		p.Text(56, 114, "From: Geneva Legal Desk    Pages: 01")
		p.Text(56, 146, "This one bit CCITT Group Four fax document carries speckles")
		p.Text(56, 174, "that must be cleaned cleanly before local character recognition.")
		p.Text(56, 206, "Confirmation Code: FAX-G4-99412")

		img := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		w, h := img.Bounds().Dx(), img.Bounds().Dy()
		pix := binarizeImage(img, 165)

		// Add isolated 1px salt-and-pepper speckles (~0.35% of pixels, away from 2px borders).
		rng := rand.New(rand.NewSource(606))
		for y := 2; y < h-2; y++ {
			for x := 2; x < w-2; x++ {
				if rng.Intn(300) == 0 && pix[y*w+x] == 0 {
					// Ensure isolated 1px speck (all 8 neighbors white).
					if pix[(y-1)*w+x] == 0 && pix[(y+1)*w+x] == 0 && pix[y*w+x-1] == 0 && pix[y*w+x+1] == 0 {
						pix[y*w+x] = 1
					}
				}
			}
		}

		faxBytes := ccitt.EncodeMMR(pix, w, h, true)
		imgDict := fmt.Sprintf("/Width %d /Height %d /BitsPerComponent 1 /ColorSpace /DeviceGray /Filter /CCITTFaxDecode /DecodeParms << /K -1 /Columns %d /Rows %d >>", w, h, w, h)
		scanPDF := buildSingleRawImagePDF(gopdf.A4.W, gopdf.A4.H, imgDict, faxBytes, "")

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(CCITT G4): %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"FACSIMILE TRANSMISSION", "Geneva Legal", "CCITT Group Four", "FAX-G4-99412",
		})
	})

	// 7. JBIG2 bi-level archival scan (real JBIG2 MMR generic region stream)
	t.Run("07_JBIG2BiLevelArchivalScan", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 18)
		p.Text(56, 72, "ARCHIVAL JBIG2 LEDGER RECORD")
		p.SetFont(gopdf.Helvetica, 13)
		p.Text(56, 118, "Bi-level JBIG2 archival compression stores crisp monochrome pages.")
		p.Text(56, 146, "Pure standard library decoding feeds local OCR without external libs.")
		p.Text(56, 178, "Archive Identifier: JBIG2-ARC-7721")

		img := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		w, h := img.Bounds().Dx(), img.Bounds().Dy()
		pix := binarizeImage(img, 165)
		jb2Bytes := encodeJBIG2MMR(pix, w, h)

		imgDict := fmt.Sprintf("/Width %d /Height %d /BitsPerComponent 1 /ColorSpace /DeviceGray /Filter /JBIG2Decode", w, h)
		scanPDF := buildSingleRawImagePDF(gopdf.A4.W, gopdf.A4.H, imgDict, jb2Bytes, "")

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(JBIG2): %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"ARCHIVAL JBIG2", "monochrome pages", "JBIG2-ARC-7721",
		})
	})

	// 8. JPEG 2000 (JPXDecode) scan
	t.Run("08_JPEG2000JPXScan", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		if env.opjCompress != "" {
			orig := gopdf.New()
			p := orig.AddPageSize(gopdf.A4)
			p.SetFont(gopdf.HelveticaBold, 18)
			p.Text(56, 72, "JPEG 2000 ARCHIVAL SCAN")
			p.SetFont(gopdf.Helvetica, 13)
			p.Text(56, 118, "Wavelet compressed JPXDecode image streams decode in pure Go.")
			p.Text(56, 146, "Tracking Reference: JPX-2026-5509")

			img := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 160)
			w, h := img.Bounds().Dx(), img.Bounds().Dy()
			dir := t.TempDir()
			pngPath := filepath.Join(dir, "scan.png")
			jp2Path := filepath.Join(dir, "scan.jp2")
			f, err := os.Create(pngPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := png.Encode(f, img); err != nil {
				f.Close()
				t.Fatal(err)
			}
			f.Close()
			if out, err := exec.Command(env.opjCompress, "-i", pngPath, "-o", jp2Path, "-r", "8").CombinedOutput(); err != nil {
				t.Fatalf("opj_compress failed: %v (%s)", err, out)
			}
			jp2Bytes, err := os.ReadFile(jp2Path)
			if err != nil {
				t.Fatal(err)
			}
			imgDict := fmt.Sprintf("/Width %d /Height %d /BitsPerComponent 8 /ColorSpace /DeviceRGB /Filter /JPXDecode", w, h)
			scanPDF := buildSingleRawImagePDF(gopdf.A4.W, gopdf.A4.H, imgDict, jp2Bytes, "")

			outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
				OCR:     env.eng,
				DPI:     160,
				Workers: 1,
			})
			if err != nil {
				t.Fatalf("ConvertScannedBytes(JPX): %v", err)
			}
			vr := env.verifyOutput(t, outBytes, rep, 0)
			assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
				"JPEG 2000 ARCHIVAL", "JPXDecode", "JPX-2026-5509",
			})
		} else {
			// Fallback when opj_compress is unavailable: embed testdata/jpx/ll_colour.jp2 as a JPXDecode scan.
			jp2Bytes, err := os.ReadFile(filepath.Join("..", "..", "testdata", "jpx", "ll_colour.jp2"))
			if err != nil {
				t.Fatalf("reading testdata/jpx/ll_colour.jp2: %v", err)
			}
			imgDict := "/Width 53 /Height 41 /BitsPerComponent 8 /ColorSpace /DeviceRGB /Filter /JPXDecode"
			scanPDF := buildSingleRawImagePDF(200, 155, imgDict, jp2Bytes, "")
			outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
				OCR:     env.eng,
				DPI:     150,
				Workers: 1,
			})
			if err != nil {
				t.Fatalf("ConvertScannedBytes(JPX fallback): %v", err)
			}
			env.verifyOutput(t, outBytes, rep)
		}
	})

	// 9. MRC 3-layer scan (coarse BG + coarse FG + high-res 1-bit explicit /Mask with real text glyphs!)
	t.Run("09_MRCThreeLayerExplicitMask", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 18)
		p.Text(56, 76, "MIXED RASTER CONTENT LAYER")
		p.SetFont(gopdf.Helvetica, 13)
		p.Text(56, 120, "High resolution monochrome mask cuts sharp text glyphs from")
		p.Text(56, 148, "coarse foreground color over a low resolution cream paper layer.")
		p.Text(56, 182, "MRC Verification Token: LAYER-MASK-309")

		glyphImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		mw, mh := glyphImg.Bounds().Dx(), glyphImg.Bounds().Dy()
		rowBytes := (mw + 7) / 8
		maskData := make([]byte, rowBytes*mh)
		// PDF ImageMask default /Decode [0 1]: 0-bit paints foreground ink, 1-bit is transparent!
		for i := range maskData {
			maskData[i] = 0xFF
		}
		for y := 0; y < mh; y++ {
			for x := 0; x < mw; x++ {
				c := glyphImg.NRGBAAt(x, y)
				if int(c.R)+int(c.G)+int(c.B) < 3*170 {
					maskData[y*rowBytes+x/8] &^= 0x80 >> uint(x&7)
				}
			}
		}

		// Coarse 4x4 warm cream background + coarse 4x4 deep navy foreground.
		bgData := make([]byte, 4*4*3)
		fgData := make([]byte, 4*4*3)
		for i := 0; i < 16; i++ {
			bgData[i*3], bgData[i*3+1], bgData[i*3+2] = 246, 240, 224
			fgData[i*3], fgData[i*3+1], fgData[i*3+2] = 16, 36, 96
		}

		content := fmt.Sprintf("q %.4f 0 0 %.4f 0 0 cm /BG Do /FG Do Q\n", gopdf.A4.W, gopdf.A4.H)
		objs := map[int][]byte{
			1: []byte("<< /Type /Catalog /Pages 2 0 R >>"),
			2: []byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>"),
			3: []byte(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.4f %.4f] /Contents 4 0 R /Resources << /XObject << /BG 5 0 R /FG 6 0 R >> >> >>", gopdf.A4.W, gopdf.A4.H)),
			4: rawStreamObj("", []byte(content)),
			5: rawStreamObj("/Type /XObject /Subtype /Image /Width 4 /Height 4 /BitsPerComponent 8 /ColorSpace /DeviceRGB", bgData),
			6: rawStreamObj("/Type /XObject /Subtype /Image /Width 4 /Height 4 /BitsPerComponent 8 /ColorSpace /DeviceRGB /Mask 7 0 R", fgData),
			7: rawStreamObj(fmt.Sprintf("/Type /XObject /Subtype /Image /Width %d /Height %d /BitsPerComponent 1 /ImageMask true", mw, mh), maskData),
		}
		scanPDF := buildRawPDF(objs, 1)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(MRC): %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"MIXED RASTER CONTENT", "cream paper layer", "LAYER-MASK-309",
		})
		// Warm cream background must survive visually!
		convImg := env.rasterizePDF(t, outBytes, 150)
		rM, gM, bM := meanRegionRGB(convImg, 0.2, 0.6, 0.8, 0.8)
		if math.Abs(rM-246) > 16 || math.Abs(gM-240) > 16 || math.Abs(bM-224) > 16 {
			t.Errorf("MRC cream background drifted: got RGB(%.0f,%.0f,%.0f), want ~(246,240,224)", rM, gM, bM)
		}
	})

	// 10. 4x4 tiled scan (16 tiles) WITH a digital Bates header stamp
	t.Run("10_Tiled4x4WithDigitalBatesStamp", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 17)
		p.Text(56, 110, "DISCOVERY EXHIBIT TILED SCAN")
		p.SetFont(gopdf.Helvetica, 12.5)
		p.Text(56, 150, "This scanned page is split into sixteen independent tiles.")
		p.Text(56, 178, "Every tile boundary must composite seamlessly without gaps.")
		p.Text(56, 206, "Exhibit Control Number: TILE-16-4092")

		full := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		fw, fh := full.Bounds().Dx(), full.Bounds().Dy()

		doc := gopdf.New()
		sp := doc.AddPageSize(gopdf.A4)
		tw, th := fw/4, fh/4
		pw, ph := sp.Width()/4.0, sp.Height()/4.0
		for ty := 0; ty < 4; ty++ {
			for tx := 0; tx < 4; tx++ {
				cw, ch := tw, th
				if tx == 3 {
					cw = fw - tx*tw
				}
				if ty == 3 {
					ch = fh - ty*th
				}
				tile := cropNRGBA(full, tx*tw, ty*th, cw, ch)
				im, err := doc.AddImage(tile)
				if err != nil {
					t.Fatal(err)
				}
				xPt := float64(tx*tw) * sp.Width() / float64(fw)
				yPt := float64(ty*th) * sp.Height() / float64(fh)
				wPt := float64(cw) * sp.Width() / float64(fw)
				hPt := float64(ch) * sp.Height() / float64(fh)
				_ = pw
				_ = ph
				sp.DrawImage(im, xPt, yPt, wPt, hPt)
			}
		}
		// Add visible digital Bates header stamp (> 20 visible chars -> PageHybrid!).
		sp.SetFont(gopdf.HelveticaBold, 11)
		sp.SetFillColor(gopdf.RGB(180, 20, 20))
		sp.Text(310, 36, "BATES-2026-00481 CONFIDENTIAL")

		outBytes, rep, err := gopdf.ConvertScannedBytes(mustSaveDocBytes(t, doc), gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(tiled+Bates): %v", err)
		}
		if rep.Pages[0].Kind != gopdf.PageHybrid {
			t.Errorf("4x4 tiled + digital Bates kind = %s, want hybrid", rep.Pages[0].Kind)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"BATES-2026-00481", "DISCOVERY EXHIBIT", "sixteen independent tiles", "TILE-16-4092",
		})
	})

	// 11. 12-strip horizontal scan
	t.Run("11_TwelveStripHorizontalScan", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 17)
		p.Text(56, 68, "TWELVE STRIP HORIZONTAL SCAN")
		p.SetFont(gopdf.Helvetica, 12.5)
		for i := 0; i < 10; i++ {
			p.Text(56, 115+float64(i)*58, fmt.Sprintf("Strip line number %02d verifies seamless vertical stitching.", i+1))
		}

		full := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		fw, fh := full.Bounds().Dx(), full.Bounds().Dy()

		doc := gopdf.New()
		sp := doc.AddPageSize(gopdf.A4)
		const nStrips = 12
		sh := fh / nStrips
		for s := 0; s < nStrips; s++ {
			y0 := s * sh
			ch := sh
			if s == nStrips-1 {
				ch = fh - y0
			}
			strip := cropNRGBA(full, 0, y0, fw, ch)
			im, err := doc.AddImage(strip)
			if err != nil {
				t.Fatal(err)
			}
			yPt := float64(y0) * sp.Height() / float64(fh)
			hPt := float64(ch) * sp.Height() / float64(fh)
			sp.DrawImage(im, 0, yPt, sp.Width(), hPt)
		}

		outBytes, rep, err := gopdf.ConvertScannedBytes(mustSaveDocBytes(t, doc), gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(12-strip): %v", err)
		}
		if rep.Pages[0].Kind != gopdf.PageScanned {
			t.Errorf("12-strip kind = %s, want scanned", rep.Pages[0].Kind)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"TWELVE STRIP", "Strip line number 01", "Strip line number 05", "Strip line number 10",
		})
	})

	// 12. Inline-image (BI ... ID ... EI) scan
	t.Run("12_InlineImageScan", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 18)
		p.Text(56, 76, "INLINE IMAGE STREAM DOCUMENT")
		p.SetFont(gopdf.Helvetica, 13)
		p.Text(56, 120, "Embedded directly inside the content stream as an inline bitmap.")
		p.Text(56, 150, "Inline Token: STREAM-INLINE-808")

		img := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 150)
		w, h := img.Bounds().Dx(), img.Bounds().Dy()
		grayBytes := make([]byte, w*h)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				c := img.NRGBAAt(x, y)
				grayBytes[y*w+x] = uint8((299*int(c.R) + 587*int(c.G) + 114*int(c.B)) / 1000)
			}
		}

		var content bytes.Buffer
		fmt.Fprintf(&content, "q %.4f 0 0 %.4f 0 0 cm BI /W %d /H %d /CS /G /BPC 8 ID ", gopdf.A4.W, gopdf.A4.H, w, h)
		content.Write(grayBytes)
		content.WriteString(" EI Q\n")

		objs := map[int][]byte{
			1: []byte("<< /Type /Catalog /Pages 2 0 R >>"),
			2: []byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>"),
			3: []byte(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.4f %.4f] /Contents 4 0 R >>", gopdf.A4.W, gopdf.A4.H)),
			4: rawStreamObj("", content.Bytes()),
		}
		scanPDF := buildRawPDF(objs, 1)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     160,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(inline image): %v", err)
		}
		if rep.Pages[0].Kind != gopdf.PageScanned {
			t.Errorf("inline image kind = %s, want scanned", rep.Pages[0].Kind)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"INLINE IMAGE STREAM", "content stream as an inline bitmap", "STREAM-INLINE-808",
		})
	})

	// 13. Dark-mode presentation slide (white & yellow text on deep charcoal #181C24)
	t.Run("13_DarkModePresentationSlide", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		slideSz := gopdf.PageSize{W: 720, H: 405}
		orig := gopdf.New()
		p := orig.AddPageSize(slideSz)
		p.SetFillColor(gopdf.RGB(0x18, 0x1C, 0x24))
		p.Rect(0, 0, slideSz.W, slideSz.H, gopdf.Fill)

		p.SetFillColor(gopdf.White)
		p.SetFont(gopdf.HelveticaBold, 26)
		p.Text(52, 86, "DARK MODE ARCHITECTURE")
		p.SetFillColor(gopdf.RGB(255, 215, 45))
		p.SetFont(gopdf.HelveticaBold, 16)
		p.Text(52, 128, "LOCAL PIPELINE PERFORMANCE METRICS")
		p.SetFillColor(gopdf.White)
		p.SetFont(gopdf.Helvetica, 14)
		p.Text(52, 184, "Deep charcoal slides remain dark visually after conversion.")
		p.Text(52, 216, "White and yellow typography stays crisp and fully editable.")
		p.Text(52, 248, "Slide Reference: DARK-SLIDE-2026")

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 160)
		scanPDF := wrapScanImage(t, scanImg, slideSz)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     160,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(dark slide): %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		wants := []string{
			"DARK MODE ARCHITECTURE", "LOCAL PIPELINE PERFORMANCE",
			"Deep charcoal slides", "DARK-SLIDE-2026",
		}
		assertContainsAll(t, "PageText", vr.pageTexts[0], wants)
		if env.pdftotext != "" {
			assertContainsAll(t, "pdftotext", vr.pdftotext, wants)
		}

		// Visual check: slide background MUST stay deep charcoal (#181C24), NOT white!
		convImg := env.rasterizePDF(t, outBytes, 160)
		rM, gM, bM := meanRegionRGB(convImg, 0.65, 0.72, 0.92, 0.92)
		if rM > 50 || gM > 55 || bM > 65 {
			t.Errorf("dark-mode slide background inverted or lightened: got RGB(%.0f,%.0f,%.0f), want deep charcoal ~(24,28,36)", rM, gM, bM)
		}
		if mae := imageMeanAbsError(scanImg, convImg); mae > 18.0 {
			t.Errorf("dark-mode slide visual MAE = %.2f > 18.0", mae)
		}
	})

	// Helper for Archetypes 14, 15, 16 (90, 180, 270 deg auto-rotation).
	makeRotationTest := func(t *testing.T, inputRotCW, wantCorrCW int, tag string) {
		t.Helper()
		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 18)
		p.Text(56, 76, "ORIENTATION VERIFICATION RECORD "+tag)
		p.SetFont(gopdf.Helvetica, 13)
		lines := []string{
			"Every scanned page arriving sideways or upside down must be",
			"automatically detected by local orientation and script detection.",
			"After straightening the pixels into upright portrait orientation,",
			"every sentence becomes cleanly selectable, searchable, and editable.",
			"Zero external services or cloud endpoints are ever contacted.",
			"Orientation Marker: ROTATE-CHECK-" + tag,
		}
		for i, l := range lines {
			p.Text(56, 120+float64(i)*26, l)
		}

		upright := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		rotated := rotateNRGBACW(upright, inputRotCW)
		pageSz := gopdf.A4
		if inputRotCW == 90 || inputRotCW == 270 {
			pageSz = gopdf.A4.Landscape()
		}
		scanPDF := wrapScanImage(t, rotated, pageSz)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(rot=%s): %v", tag, err)
		}
		if rep.Pages[0].RotationCorrected != wantCorrCW {
			t.Errorf("RotationCorrected = %d, want %d", rep.Pages[0].RotationCorrected, wantCorrCW)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		sz, err := vr.reader.PageSize(0)
		if err != nil || sz.H <= sz.W {
			t.Errorf("expected upright portrait page after %d deg fix, got %+v (err=%v)", wantCorrCW, sz, err)
		}
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"ORIENTATION VERIFICATION", "upright portrait", "ROTATE-CHECK-" + tag,
		})
	}

	// 14. Rotated 90 deg scan (requires 90 deg CW correction to upright)
	t.Run("14_Rotated90AutoStraighten", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)
		makeRotationTest(t, 270, 90, "NINETY")
	})

	// 15. Rotated 180 deg upside-down scan (requires 180 deg correction to upright)
	t.Run("15_Rotated180UpsideDown", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)
		makeRotationTest(t, 180, 180, "UPSIDEDOWN")
	})

	// 16. Rotated 270 deg scan (rotated 90 CW on input -> requires 270 deg CW correction to upright)
	t.Run("16_Rotated270AutoStraighten", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)
		makeRotationTest(t, 90, 270, "TWOSEVENTY")
	})

	// 17. Vector-outlined / flattened-font PDF vs. pure non-text vector chart page
	t.Run("17_VectorOutlinedVsPureChart", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		// Render crisp text to bitmap, then convert every dark horizontal run into pure PDF
		// vector rectangle paths (0 text ops, 0 images -> PageVector!).
		tmpDoc := gopdf.New()
		tp := tmpDoc.AddPageSize(gopdf.A4)
		tp.SetFont(gopdf.HelveticaBold, 20)
		tp.Text(56, 86, "VECTOR OUTLINED SPECIFICATION")
		tp.SetFont(gopdf.Helvetica, 14)
		tp.Text(56, 132, "Flattened glyph outlines contain zero text operators.")
		tp.Text(56, 162, "Pure vector paths convert cleanly into live editable text.")

		const traceDPI = 120
		rast := env.rasterizePDF(t, mustSaveDocBytes(t, tmpDoc), traceDPI)
		rw, rh := rast.Bounds().Dx(), rast.Bounds().Dy()
		sx := gopdf.A4.W / float64(rw)
		sy := gopdf.A4.H / float64(rh)

		vecDoc := gopdf.New()
		// Page 0: Flattened-font vector outlined page (ONLY filled rectangles, zero text ops, zero images!).
		vp0 := vecDoc.AddPageSize(gopdf.A4)
		vp0.SetFillColor(gopdf.Black)
		for y := 0; y < rh; y++ {
			runStart := -1
			for x := 0; x <= rw; x++ {
				dark := false
				if x < rw {
					c := rast.NRGBAAt(x, y)
					dark = (int(c.R)+int(c.G)+int(c.B))/3 < 150
				}
				if dark && runStart < 0 {
					runStart = x
				} else if !dark && runStart >= 0 {
					vp0.Rect(float64(runStart)*sx, float64(y)*sy, float64(x-runStart)*sx, sy+0.05, gopdf.Fill)
					runStart = -1
				}
			}
		}

		// Page 1: Pure non-text vector bar chart + pie circle (0 text, 0 images -> preserved losslessly!).
		vp1 := vecDoc.AddPageSize(gopdf.A4)
		vp1.SetStrokeColor(gopdf.RGB(40, 40, 40))
		vp1.SetLineWidth(1.5)
		vp1.Line(60, 400, 520, 400)
		vp1.Line(60, 120, 60, 400)
		barColors := []gopdf.Color{
			gopdf.RGB(35, 100, 190),
			gopdf.RGB(220, 95, 35),
			gopdf.RGB(45, 160, 85),
			gopdf.RGB(145, 60, 175),
		}
		barHeights := []float64{140, 220, 180, 250}
		for i, bh := range barHeights {
			vp1.SetFillColor(barColors[i])
			vp1.Rect(100+float64(i)*95, 400-bh, 55, bh, gopdf.Fill)
		}
		vp1.SetFillColor(gopdf.RGB(20, 140, 160))
		vp1.Circle(290, 560, 75, gopdf.Fill)

		srcBytes := mustSaveDocBytes(t, vecDoc)
		// Confirm source page 0 truly has 0 text and 0 images!
		rSrc, err := gopdf.NewReader(srcBytes)
		if err != nil {
			t.Fatal(err)
		}
		if txt0, _ := rSrc.PageText(0); strings.TrimSpace(txt0) != "" {
			t.Fatalf("vector outlined source should have 0 text, got %q", txt0)
		}
		if imgs0, _ := rSrc.PageImages(0); len(imgs0) != 0 {
			t.Fatalf("vector outlined source should have 0 images, got %d", len(imgs0))
		}

		outBytes, rep, err := gopdf.ConvertScannedBytes(srcBytes, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 2,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(vector): %v", err)
		}
		if rep.Pages[0].Kind != gopdf.PageVector || rep.Pages[0].PreservedDigital {
			t.Errorf("page 0 (vector-outlined text) should convert from PageVector, got %+v", rep.Pages[0])
		}
		if rep.Pages[1].Kind != gopdf.PageVector || !rep.Pages[1].PreservedDigital {
			t.Errorf("page 1 (pure non-text vector chart) should be preserved losslessly, got %+v", rep.Pages[1])
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText(0)", vr.pageTexts[0], []string{
			"VECTOR OUTLINED", "zero text operators", "editable text",
		})
		// Pure vector chart on page 1 must have 0 raster images (preserved as crisp vector!).
		if imgs1, err := vr.reader.PageImages(1); err != nil || len(imgs1) != 0 {
			t.Errorf("pure vector chart page 1 should have 0 raster images (lossless vector), got %d (err=%v)", len(imgs1), err)
		}
	})

	// 18. Already-OCR'd scan with wrong/stale invisible 3 Tr text "WRONG_STALE_OCR"
	t.Run("18_StaleInvisibleOCRReplaced", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 18)
		p.Text(56, 76, "GENUINE FRESH SCANNED AGREEMENT")
		p.SetFont(gopdf.Helvetica, 13)
		p.Text(56, 122, "Old broken invisible OCR layers must be discarded completely.")
		p.Text(56, 152, "Fresh Token: CLEAN-REOCR-441")

		img := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		var jbuf bytes.Buffer
		if err := jpeg.Encode(&jbuf, img, &jpeg.Options{Quality: 92}); err != nil {
			t.Fatal(err)
		}
		w, h := img.Bounds().Dx(), img.Bounds().Dy()
		imgDict := fmt.Sprintf("/Width %d /Height %d /BitsPerComponent 8 /ColorSpace /DeviceRGB /Filter /DCTDecode", w, h)
		staleOverlay := "BT 3 Tr /F1 14 Tf 56 680 Td (WRONG_STALE_OCR GARBAGE_999) Tj ET\n"
		scanPDF := buildSingleRawImagePDF(gopdf.A4.W, gopdf.A4.H, imgDict, jbuf.Bytes(), staleOverlay)

		// Verify stale text really exists before conversion.
		rPre, err := gopdf.NewReader(scanPDF)
		if err != nil {
			t.Fatal(err)
		}
		if preTxt, _ := rPre.PageText(0); !strings.Contains(preTxt, "WRONG_STALE_OCR") {
			t.Fatalf("expected stale OCR text before conversion, got %q", preTxt)
		}

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(stale OCR): %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		if strings.Contains(vr.pageTexts[0], "WRONG_STALE_OCR") || strings.Contains(vr.pageTexts[0], "GARBAGE_999") {
			t.Errorf("stale invisible OCR text leaked into PageText: %q", vr.pageTexts[0])
		}
		if strings.Contains(vr.pdftotext, "WRONG_STALE_OCR") {
			t.Errorf("stale invisible OCR text leaked into pdftotext: %q", vr.pdftotext)
		}
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"GENUINE FRESH SCANNED", "discarded completely", "CLEAN-REOCR-441",
		})
	})

	// 19. Mixed packet (born-digital cover + scanned body + blank divider + bookmarks + page labels + attachment + metadata)
	t.Run("19_MixedPacketMetadataBookmarksLabelsAttachments", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		bodyOrig := gopdf.New()
		bp := bodyOrig.AddPageSize(gopdf.A4)
		bp.SetFont(gopdf.HelveticaBold, 18)
		bp.Text(56, 76, "SCANNED EXHIBIT BODY CONTENT")
		bp.SetFont(gopdf.Helvetica, 13)
		bp.Text(56, 120, "Packet scanned exhibit converted alongside born digital cover.")
		bodyImg := env.rasterizePDF(t, mustSaveDocBytes(t, bodyOrig), 180)

		pkt := gopdf.New()
		pkt.SetInfo(gopdf.Info{
			Title:   "Annual Audit Packet 2026",
			Author:  "Grace Hopper",
			Subject: "Corpus Verification",
		})
		pkt.SetPageLabels([]gopdf.PageLabelRange{
			{From: 0, Style: gopdf.LabelRomanLower},
			{From: 1, Style: gopdf.LabelDecimal, Prefix: "EX-"},
		})
		attPayload := []byte(`{"packet":"audit-2026","verified":true}`)
		if err := pkt.Attach("manifest.json", attPayload); err != nil {
			t.Fatal(err)
		}

		// Page 0: Born-digital cover.
		p0 := pkt.AddPageSize(gopdf.A4)
		p0.SetFont(gopdf.HelveticaBold, 20)
		p0.Text(56, 100, "MIXED PACKET EXECUTIVE COVER")
		p0.SetFont(gopdf.Helvetica, 12)
		p0.Text(56, 140, "This born-digital cover page must be preserved byte-for-byte.")
		pkt.AddOutline(nil, "Executive Cover", p0, 80)

		// Page 1: Scanned exhibit body.
		p1 := pkt.AddPageSize(gopdf.A4)
		im, err := pkt.AddImage(bodyImg)
		if err != nil {
			t.Fatal(err)
		}
		p1.DrawImage(im, 0, 0, p1.Width(), p1.Height())
		pkt.AddOutline(nil, "Scanned Exhibit", p1, 60)

		// Page 2: Blank divider.
		pkt.AddPageSize(gopdf.A4)

		outBytes, rep, err := gopdf.ConvertScannedBytes(mustSaveDocBytes(t, pkt), gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 2,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(mixed packet): %v", err)
		}
		if rep.TotalPages != 3 || rep.DigitalPages != 1 || rep.ScannedPages != 1 || rep.BlankPages != 1 {
			t.Fatalf("mixed packet counts = %+v, want total=3 digital=1 scanned=1 blank=1", rep)
		}
		if !rep.Pages[0].PreservedDigital {
			t.Error("page 0 digital cover was not preserved")
		}
		vr := env.verifyOutput(t, outBytes, rep, 0, 1)
		assertContainsAll(t, "PageText(0)", vr.pageTexts[0], []string{"MIXED PACKET EXECUTIVE COVER", "born-digital cover"})
		assertContainsAll(t, "PageText(1)", vr.pageTexts[1], []string{"SCANNED EXHIBIT BODY CONTENT", "alongside born digital"})

		// Verify metadata, bookmarks, page labels, and attachment survived!
		info := vr.reader.Info()
		if info.Title != "Annual Audit Packet 2026" || info.Author != "Grace Hopper" || info.Subject != "Corpus Verification" {
			t.Errorf("metadata lost: %+v", info)
		}
		if vr.reader.PageLabel(0) != "i" || vr.reader.PageLabel(1) != "EX-1" || vr.reader.PageLabel(2) != "EX-2" {
			t.Errorf("page labels lost: p0=%q p1=%q p2=%q",
				vr.reader.PageLabel(0), vr.reader.PageLabel(1), vr.reader.PageLabel(2))
		}
		atts := vr.reader.Attachments()
		if len(atts) != 1 || atts[0].Name != "manifest.json" {
			t.Fatalf("attachments lost: %+v", atts)
		}
		if gotData, err := atts[0].Data(); err != nil || !bytes.Equal(gotData, attPayload) {
			t.Errorf("attachment payload mismatch: got=%q err=%v", gotData, err)
		}
		outlinesDict, ok := vr.reader.Resolve(vr.reader.Catalog()["Outlines"]).(gopdf.Dict)
		if !ok || outlinesDict["First"] == nil {
			t.Fatalf("bookmarks /Outlines lost from catalog")
		}
		var bmTitles []string
		for cur := outlinesDict["First"]; cur != nil; {
			d, ok := vr.reader.Resolve(cur).(gopdf.Dict)
			if !ok {
				break
			}
			if s, ok := vr.reader.Resolve(d["Title"]).(gopdf.String); ok {
				bmTitles = append(bmTitles, string(s))
			}
			cur = d["Next"]
		}
		joinedBM := strings.Join(bmTitles, " | ")
		if !strings.Contains(joinedBM, "Executive Cover") || !strings.Contains(joinedBM, "Scanned Exhibit") {
			t.Errorf("bookmark titles lost: got %v", bmTitles)
		}
	})

	// 20. Scanned fillable government/onboarding form (underlines + empty box + checked & unchecked checkbox + FillForm!)
	t.Run("20_ScannedFillableFormAndFillForm", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFillColor(gopdf.Black)
		p.SetStrokeColor(gopdf.RGB(25, 25, 25))
		p.SetLineWidth(1.2)

		p.SetFont(gopdf.HelveticaBold, 17)
		p.Text(52, 64, "EMPLOYEE ONBOARDING FORM")

		// 1) Fill-in underline preceded by label.
		p.SetFont(gopdf.Helvetica, 12)
		p.Text(52, 130, "Full Name:")
		p.Line(124, 132, 430, 132)

		// 2) Empty bordered box preceded by label.
		p.Text(52, 198, "Department:")
		p.Rect(136, 180, 294, 26, gopdf.Stroke)

		// 3) Checked checkbox (14x14pt) with dark X mark inside.
		p.Text(52, 258, "Confirmed:")
		p.Rect(136, 246, 14, 14, gopdf.Stroke)
		p.SetLineWidth(1.8)
		p.Line(138, 248, 148, 258)
		p.Line(148, 248, 138, 258)

		// 4) Unchecked checkbox (14x14pt).
		p.SetLineWidth(1.2)
		p.Text(52, 304, "Optional:")
		p.Rect(136, 292, 14, 14, gopdf.Stroke)

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		scanPDF := wrapScanImage(t, scanImg, gopdf.A4)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:         env.eng,
			DPI:         180,
			DetectForms: true,
			Workers:     1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(form): %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"EMPLOYEE ONBOARDING FORM", "Full Name", "Department",
		})

		fields := vr.reader.FormFields()
		t.Logf("Detected form fields (%d): %+v", len(fields), fields)
		if len(fields) < 4 {
			t.Fatalf("expected >= 4 detected form fields (underline + box + checked + unchecked), got %d: %+v", len(fields), fields)
		}
		var textFields []gopdf.FormField
		var checkedBoxes, uncheckedBoxes int
		for _, f := range fields {
			switch f.Type {
			case gopdf.FieldText:
				textFields = append(textFields, f)
			case gopdf.FieldCheckbox:
				if f.Value != "" {
					checkedBoxes++
				} else {
					uncheckedBoxes++
				}
			}
		}
		if len(textFields) < 2 {
			t.Errorf("expected >= 2 text fields (underline + bordered box), got %d: %+v", len(textFields), fields)
		}
		if checkedBoxes < 1 || uncheckedBoxes < 1 {
			t.Errorf("expected >= 1 checked and >= 1 unchecked checkbox, got checked=%d unchecked=%d; fields=%+v",
				checkedBoxes, uncheckedBoxes, fields)
		}

		// Downstream doc.FillForm(...) proof!
		fillVals := make(map[string]string)
		for i, tf := range textFields {
			if i == 0 {
				fillVals[tf.Name] = "Ada Lovelace"
			} else {
				fillVals[tf.Name] = "Systems Engineering"
			}
		}
		filledDoc := gopdf.New()
		nFilled, err := filledDoc.FillForm(vr.reader, fillVals)
		if err != nil || nFilled < 2 {
			t.Fatalf("FillForm failed: n=%d err=%v (vals=%+v)", nFilled, err, fillVals)
		}
		filledBytes := mustSaveDocBytes(t, filledDoc)
		env.verifyOutput(t, filledBytes, nil)
		rFilled, err := gopdf.NewReader(filledBytes)
		if err != nil {
			t.Fatal(err)
		}
		filledTxt, _ := rFilled.PageText(0)
		assertContainsAll(t, "FilledForm PageText", filledTxt, []string{"Ada Lovelace", "Systems Engineering"})
	})

	// 21. Bulleted & numbered legal contract with inline bold emphasis and multi-line wrapped list items ("LI" role!)
	t.Run("21_BulletedAndNumberedLegalContract", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		p.SetFont(gopdf.HelveticaBold, 17)
		p.Text(52, 64, "MASTER SERVICES AGREEMENT")
		p.SetFont(gopdf.Helvetica, 11.5)
		p.Text(52, 100, "The parties agree to the following binding clauses:")

		// Numbered list items with inline bold emphasis and multi-line wrap!
		p.SetFont(gopdf.Helvetica, 11.5)
		p.Text(52, 134, "1. Vendor shall maintain ")
		p.SetFont(gopdf.HelveticaBold, 11.5)
		p.Text(183, 134, "STRICT CONFIDENTIALITY")
		p.SetFont(gopdf.Helvetica, 11.5)
		p.Text(339, 134, " over all client records")
		p.Text(68, 152, "including scanned contracts and cryptographic keys during the term.")

		p.Text(52, 180, "2. All conversion workflows execute offline on local hardware without")
		p.Text(68, 198, "transmitting private documents across external networks.")

		p.Text(52, 226, "3. Written notice of thirty calendar days is required for termination.")

		// Bulleted list items (using hyphen/bullet markers recognized reliably by OCR).
		p.Text(52, 274, "Deliverables include the following items:")
		p.Text(52, 306, "- Verified editable PDF output passing strict structural validation")
		p.Text(66, 324, "and retaining all original visual elements intact.")
		p.Text(52, 352, "- Structured JSON layout report containing blocks and tables.")
		p.Text(52, 380, "- Complete local regression test coverage with zero dependencies.")

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
		scanPDF := wrapScanImage(t, scanImg, gopdf.A4)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(legal contract): %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"MASTER SERVICES AGREEMENT", "STRICT CONFIDENTIALITY",
			"cryptographic keys", "external networks", "thirty calendar days",
			"structural validation", "zero dependencies",
		})

		// Verify "LI" role AND that consecutive list items remain SEPARATE blocks
		// while multi-line wrapped continuation lines stay joined inside their LI block!
		var liBlocks []gopdf.ConvertedBlock
		for _, blk := range rep.Pages[0].Blocks {
			if blk.Role == "LI" {
				liBlocks = append(liBlocks, blk)
			}
		}
		t.Logf("Legal contract LI blocks (%d): %+v", len(liBlocks), liBlocks)
		if len(liBlocks) < 5 {
			t.Errorf("expected >= 5 separate LI blocks (3 numbered + 3 bulleted), got %d; all blocks=%+v", len(liBlocks), rep.Pages[0].Blocks)
		}
		foundWrappedLI := false
		for _, li := range liBlocks {
			if strings.Contains(li.Text, "STRICT CONFIDENTIALITY") && strings.Contains(li.Text, "cryptographic keys") {
				foundWrappedLI = true
			}
			if strings.Contains(li.Text, "STRICT CONFIDENTIALITY") && strings.Contains(li.Text, "external networks") {
				t.Errorf("list items 1 and 2 were erroneously merged into one LI block: %q", li.Text)
			}
		}
		if !foundWrappedLI {
			t.Errorf("wrapped continuation line of numbered list item 1 was not joined into its LI block; liBlocks=%+v", liBlocks)
		}
	})

	// 22. European multilingual diacritics (German/French/Italian/Euro: Müller, café, €4,500)
	t.Run("22_EuropeanMultilingualDiacritics", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		bodyFont := gopdf.Helvetica
		boldFont := gopdf.HelveticaBold
		if env.ttfSans != nil {
			bodyFont = env.ttfSans
		}
		if env.ttfBold != nil {
			boldFont = env.ttfBold
		}
		p.SetFont(boldFont, 18)
		p.Text(56, 76, "EUROPÄISCHE RECHNUNG")
		p.SetFont(bodyFont, 14)
		p.Text(56, 122, "Kunde: Lukas Müller, Bahnhofstrasse Zürich")
		p.Text(56, 152, "Lieu: Petit café de Paris et résumé technique")
		p.Text(56, 182, "Importo totale da pagare: €4,500")
		p.Text(56, 212, "Città di Milano, qualità certificata")

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 200)
		scanPDF := wrapScanImage(t, scanImg, gopdf.A4)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:      env.engMulti,
			DPI:      200,
			Language: "de",
			Workers:  1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(multilingual): %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		t.Logf("Multilingual langs=%v text=%q", env.multiLangs, vr.pageTexts[0])
		wants := []string{"café", "€4,500"}
		if len(env.multiLangs) > 0 && env.multiLangs[0] == "deu" {
			wants = append(wants, "EUROPÄISCHE", "Müller", "Zürich", "résumé", "Città", "qualità")
		} else {
			wants = append(wants, "Lukas", "Bahnhofstrasse")
		}
		assertContainsAll(t, "PageText", vr.pageTexts[0], wants)
		if env.pdftotext != "" {
			assertContainsAll(t, "pdftotext", vr.pdftotext, wants)
		}
	})

	// 23. Tiny 7.5pt legal fine print + giant 40pt headline on the same page
	t.Run("23_TinyFinePrintAndGiantHeadline", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		// Giant 40pt bold display headline.
		p.SetFont(gopdf.HelveticaBold, 40)
		p.Text(48, 96, "ANNUAL REPORT")
		// Normal 12pt body text.
		p.SetFont(gopdf.Helvetica, 12)
		p.Text(48, 168, "Executive summary covering global financial operations and reserves.")
		// Tiny tightly-packed 7.5pt legal fine print (9.5pt leading).
		p.SetFont(gopdf.Helvetica, 7.5)
		finePrint := []string{
			"Legal Disclosure: All figures presented in this annual disclosure are unaudited estimates subject to",
			"applicable jurisdiction rules, statutory reserve covenants, and mandatory archival retention policies.",
			"Notice reference FINEPRINT-75PT-OK governs every electronic copy distributed to institutional holders.",
		}
		for i, l := range finePrint {
			p.Text(48, 690+float64(i)*9.5, l)
		}

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 200)
		scanPDF := wrapScanImage(t, scanImg, gopdf.A4)

		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     200,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(tiny+giant): %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"ANNUAL REPORT", "Executive summary", "Legal Disclosure", "FINEPRINT-75PT-OK",
		})
		// Check giant headline got a significantly larger font size than tiny fine print!
		var giantSize, tinySize float64
		for _, blk := range rep.Pages[0].Blocks {
			if strings.Contains(blk.Text, "ANNUAL REPORT") {
				giantSize = blk.FontSize
			}
			if strings.Contains(blk.Text, "Legal Disclosure") || strings.Contains(blk.Text, "FINEPRINT") {
				tinySize = blk.FontSize
			}
		}
		t.Logf("Font sizes detected: giant=%.1fpt tiny=%.1fpt", giantSize, tinySize)
		if giantSize < 26 || tinySize <= 0 || tinySize > 10.5 {
			t.Errorf("unexpected font sizing: giant=%.1fpt (want >=26) tiny=%.1fpt (want <=10.5)", giantSize, tinySize)
		}
		// Visual sanity: low MAE (no hollow cores in 40pt text, no dark bar corruption in 7.5pt fine print!).
		convImg := env.rasterizePDF(t, outBytes, 200)
		if mae := imageMeanAbsError(scanImg, convImg); mae > 18.0 {
			t.Errorf("tiny+giant visual MAE = %.2f > 18.0", mae)
		}
	})

	// 24. Non-zero CropBox ([40 50 540 750]) + /Rotate 90 + /UserUnit 1.25 scanned page
	t.Run("24_CropBoxRotate90UserUnit125", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		// Visible cropped region in PDF unrotated coords: [40 50 540 750] => 500x700 unscaled units.
		// After /Rotate 90 CW, visible aspect becomes 700 wide x 500 tall (* UserUnit 1.25 = 875 x 625 pt).
		// Build a clean landscape text page (700x500pt), rasterize upright, then rotate 270 CW (= 90 CCW)
		// so that /Rotate 90 CW displays it upright inside the CropBox!
		cropLandscape := gopdf.PageSize{W: 700, H: 500}
		textDoc := gopdf.New()
		tp := textDoc.AddPageSize(cropLandscape)
		tp.SetFont(gopdf.HelveticaBold, 22)
		tp.Text(56, 92, "CROPPED ROTATED USERUNIT SCAN")
		tp.SetFont(gopdf.Helvetica, 14)
		tp.Text(56, 142, "Non zero CropBox with ninety degree page rotation and UserUnit.")
		tp.Text(56, 174, "Visible region token: CROP-ROT90-UU125")

		uprightCrop := env.rasterizePDF(t, mustSaveDocBytes(t, textDoc), 150)
		// Rotate 270 CW (= 90 CCW) so /Rotate 90 CW brings it back upright!
		preRotCrop := rotateNRGBACW(uprightCrop, 270)

		// Compose full 612x792 MediaBox canvas with bright red margin outside CropBox [40 50 540 750].
		// Note: PDF CropBox [40 50 540 750] has bottom y=50..750 => in top-down coords y = (792-750)=42 to (792-50)=742!
		doc := gopdf.New()
		sp := doc.AddPageSize(gopdf.Letter) // 612 x 792
		sp.SetCropBox(gopdf.Box{LLX: 40, LLY: 50, URX: 540, URY: 750})
		sp.SetRotate(90)
		sp.SetUserUnit(1.25)

		// Paint bright red outside CropBox (must be clipped away!).
		sp.SetFillColor(gopdf.RGB(230, 20, 20))
		sp.Rect(0, 0, 612, 792, gopdf.Fill)

		// Place pre-rotated scan image exactly inside CropBox (top-down x=40..540, y=42..742).
		im, err := doc.AddImage(preRotCrop)
		if err != nil {
			t.Fatal(err)
		}
		sp.DrawImage(im, 40, 792-750, 500, 700)

		scanPDF := mustSaveDocBytes(t, doc)
		outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
			OCR:     env.eng,
			DPI:     160,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(CropBox+Rotate90+UserUnit): %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"CROPPED ROTATED USERUNIT", "CROP-ROT90-UU125",
		})
		// Expected displayed size: (750-50)*1.25 = 875 wide x (540-40)*1.25 = 625 tall.
		sz, err := vr.reader.PageSize(0)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(sz.W-875) > 5 || math.Abs(sz.H-625) > 5 {
			t.Errorf("converted page size = %.1fx%.1f, want ~875x625", sz.W, sz.H)
		}
		// Verify outside-CropBox red margin did NOT bleed into converted page!
		convImg := env.rasterizePDF(t, outBytes, 120)
		rCorner, gCorner, bCorner := meanRegionRGB(convImg, 0.01, 0.01, 0.05, 0.05)
		if rCorner > 180 && gCorner < 80 && bCorner < 80 {
			t.Errorf("red outside-CropBox margin leaked into converted output: RGB(%.0f,%.0f,%.0f)", rCorner, gCorner, bCorner)
		}
	})

	// 25. Empty-user-password owner-locked encrypted scan + damaged/garbage-prefixed scan +
	//     all 3 modes (ConvertEditable, ConvertSearchable, ConvertRebuild) +
	//     downstream ReplaceTextFlow AND pure-text Redact (NO OCR)!
	t.Run("25_EncryptedDamagedAll3ModesFlowEditAndPureRedact", func(t *testing.T) {
		t.Parallel()
		env.acquire(t)

		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		// Colored banner + rule so Rebuild mode extracts figures & rules cleanly too.
		p.SetFillColor(gopdf.RGB(28, 72, 140))
		p.Rect(0, 0, p.Width(), 74, gopdf.Fill)
		p.SetFillColor(gopdf.White)
		p.SetFont(gopdf.HelveticaBold, 18)
		p.Text(48, 45, "SECURITY COMPLIANCE DOSSIER")
		p.SetFillColor(gopdf.Black)
		p.SetStrokeColor(gopdf.RGB(70, 70, 70))
		p.Line(48, 100, p.Width()-48, 100)
		p.SetFont(gopdf.Helvetica, 12.5)
		p.Text(48, 136, "Public Reference: DOSSIER-2026-ALPHA")
		p.Text(48, 164, "Restricted Code: SECRET_TOKEN_7741")
		p.Text(48, 210, "This scanned paragraph will be updated live using ReplaceTextFlow")
		p.Text(48, 230, "without leaving behind any ghost pixels from the source image.")

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)

		// Part A: Empty-user-password owner-locked encrypted scanned PDF (AES-256).
		encDoc := gopdf.New()
		encDoc.Encrypt("", "owner-lock-2026", gopdf.AllowPrint, gopdf.AES256)
		ep := encDoc.AddPageSize(gopdf.A4)
		imEnc, err := encDoc.AddImage(scanImg)
		if err != nil {
			t.Fatal(err)
		}
		ep.DrawImage(imEnc, 0, 0, ep.Width(), ep.Height())
		encPDF := mustSaveDocBytes(t, encDoc)

		encOut, encRep, err := gopdf.ConvertScannedBytes(encPDF, gopdf.ScanConvertOptions{
			Mode:    gopdf.ConvertEditable,
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(owner-locked encrypted): %v", err)
		}
		encVR := env.verifyOutput(t, encOut, encRep, 0)
		assertContainsAll(t, "Encrypted PageText", encVR.pageTexts[0], []string{
			"SECURITY COMPLIANCE", "DOSSIER-2026-ALPHA", "SECRET_TOKEN_7741",
		})

		// Part B: Damaged / garbage-prefixed scanned PDF with broken xref offsets (auto-repaired!).
		plainScanPDF := wrapScanImage(t, scanImg, gopdf.A4)
		damaged := append([]byte("GARBAGE_PREFIX_BYTES_0123456789\x00\x01\x02\n"), plainScanPDF...)
		// Corrupt startxref digits so NewReader MUST auto-repair via object scanning.
		if idx := bytes.LastIndex(damaged, []byte("startxref")); idx >= 0 {
			for k := idx + len("startxref"); k < len(damaged) && k < idx+24; k++ {
				if damaged[k] >= '0' && damaged[k] <= '9' {
					damaged[k] = '9'
				}
			}
		}
		dmgOut, dmgRep, err := gopdf.ConvertScannedBytes(damaged, gopdf.ScanConvertOptions{
			Mode:    gopdf.ConvertEditable,
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(damaged/repaired): %v", err)
		}
		dmgVR := env.verifyOutput(t, dmgOut, dmgRep, 0)
		assertContainsAll(t, "Damaged PageText", dmgVR.pageTexts[0], []string{
			"DOSSIER-2026-ALPHA", "SECRET_TOKEN_7741",
		})

		// Part C1: ConvertEditable -> downstream ReplaceTextFlow AND pure-text Redact (NO OCR!).
		u := gopdf.Update(encVR.reader)
		up, err := u.Page(0)
		if err != nil {
			t.Fatal(err)
		}
		nRep, err := up.ReplaceTextFlow("without leaving behind any ghost pixels from the source image.",
			"QUARTZ 8842 brand new edited flow text verified locally.")
		if err != nil || nRep == 0 {
			t.Fatalf("ReplaceTextFlow failed: n=%d err=%v", nRep, err)
		}
		var editedBuf bytes.Buffer
		if _, err := u.WriteTo(&editedBuf); err != nil {
			t.Fatal(err)
		}
		rEdited, err := gopdf.NewReader(editedBuf.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		editedTxt, _ := rEdited.PageText(0)
		assertContainsAll(t, "Edited PageText", editedTxt, []string{"QUARTZ 8842", "verified locally"})
		if strings.Contains(editedTxt, "ghost pixels") {
			t.Errorf("old text remained after ReplaceTextFlow: %q", editedTxt)
		}

		// Pure-text Redact (NO OCR engine attached!) on the converted scan!
		rd := gopdf.Redact(encVR.reader)
		rd.Text("SECRET_TOKEN_7741")
		var redBuf bytes.Buffer
		if _, err := rd.WriteTo(&redBuf); err != nil {
			t.Fatalf("pure-text Redact on converted scan failed: %v", err)
		}
		redVR := env.verifyOutput(t, redBuf.Bytes(), nil)
		if strings.Contains(redVR.pageTexts[0], "SECRET_TOKEN_7741") || strings.Contains(redVR.pdftotext, "SECRET_TOKEN_7741") {
			t.Errorf("SECRET_TOKEN_7741 survived pure-text Redact: PageText=%q", redVR.pageTexts[0])
		}
		assertContainsAll(t, "Post-Redact PageText", redVR.pageTexts[0], []string{"DOSSIER-2026-ALPHA"})

		// Part C2: ConvertSearchable mode (untouched scan pixels + invisible 3 Tr text layer).
		searchOut, searchRep, err := gopdf.ConvertScannedBytes(plainScanPDF, gopdf.ScanConvertOptions{
			Mode:    gopdf.ConvertSearchable,
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(Searchable): %v", err)
		}
		searchVR := env.verifyOutput(t, searchOut, searchRep, 0)
		assertContainsAll(t, "Searchable PageText", searchVR.pageTexts[0], []string{"DOSSIER-2026-ALPHA", "SECRET_TOKEN_7741"})
		hasInvisible := false
		for _, f := range searchVR.frags[0] {
			if f.Invisible() {
				hasInvisible = true
				break
			}
		}
		if !hasInvisible {
			t.Errorf("ConvertSearchable output should contain invisible (3 Tr) text fragments")
		}
		searchImg := env.rasterizePDF(t, searchOut, 180)
		if mae := imageMeanAbsError(scanImg, searchImg); mae > 5.0 {
			t.Errorf("ConvertSearchable altered visual pixels: MAE = %.2f > 5.0", mae)
		}

		// Part C3: ConvertRebuild mode (clean backdrop + cropped banner figure + vector rule + live text).
		rebuildOut, rebuildRep, err := gopdf.ConvertScannedBytes(plainScanPDF, gopdf.ScanConvertOptions{
			Mode:    gopdf.ConvertRebuild,
			OCR:     env.eng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(Rebuild): %v", err)
		}
		if rebuildRep.Pages[0].Figures < 1 {
			t.Errorf("ConvertRebuild expected >= 1 extracted figure (navy banner), got %d", rebuildRep.Pages[0].Figures)
		}
		rebuildVR := env.verifyOutput(t, rebuildOut, rebuildRep, 0)
		assertContainsAll(t, "Rebuild PageText", rebuildVR.pageTexts[0], []string{"SECURITY COMPLIANCE", "DOSSIER-2026-ALPHA"})
	})
}

// TestCorpusProgrammaticJSONAndDownstreamAPIs verifies JSON serialization and
// round-trip parsing of ScanConvertReport (Blocks, TablesDetail with Rows,
// FormFieldsDetail, Verified) plus downstream Reader/Update APIs.
func TestCorpusProgrammaticJSONAndDownstreamAPIs(t *testing.T) {
	env := setupCorpusEnv(t)

	// Build a single rich document combining heading, borderless table, paragraph, and form blank.
	orig := gopdf.New()
	p := orig.AddPageSize(gopdf.A4)
	p.SetFont(gopdf.HelveticaBold, 18)
	p.Text(48, 60, "PROGRAMMATIC EXTRACTION REPORT")

	colX := []float64{48, 190, 350, 465}
	p.SetFont(gopdf.HelveticaBold, 11)
	for i, h := range []string{"Code", "Category", "Quarter", "Value"} {
		p.Text(colX[i], 116, h)
	}
	p.SetFont(gopdf.Helvetica, 11)
	data := [][4]string{
		{"A-101", "Hardware", "Q1-2026", "14200"},
		{"A-102", "Licensing", "Q2-2026", "28900"},
		{"A-103", "Services", "Q3-2026", "19450"},
		{"A-104", "Training", "Q4-2026", "6300"},
	}
	for rIdx, row := range data {
		y := 142.0 + float64(rIdx)*24.0
		for cIdx, cell := range row {
			p.Text(colX[cIdx], y, cell)
		}
	}

	p.SetStrokeColor(gopdf.RGB(30, 30, 30))
	p.SetLineWidth(1.2)
	p.SetFont(gopdf.Helvetica, 12)
	p.Text(48, 300, "Approver:")
	p.Line(112, 302, 410, 302)
	p.Text(48, 350, "Approved:")
	p.Rect(120, 338, 14, 14, gopdf.Stroke)

	scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)
	scanPDF := wrapScanImage(t, scanImg, gopdf.A4)

	outBytes, rep, err := gopdf.ConvertScannedBytes(scanPDF, gopdf.ScanConvertOptions{
		OCR:         env.eng,
		DPI:         180,
		DetectForms: true,
		Workers:     1,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}
	vr := env.verifyOutput(t, outBytes, rep, 0)

	// Marshal to JSON and unmarshal back into a fresh gopdf.ScanConvertReport.
	rawJSON, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		t.Fatalf("json.MarshalIndent(report): %v", err)
	}
	var decoded gopdf.ScanConvertReport
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(report): %v\n%s", err, rawJSON)
	}

	if !decoded.Verified || decoded.TotalPages != 1 || decoded.ScannedPages != 1 {
		t.Errorf("JSON report top-level mismatch: %+v", decoded)
	}
	if decoded.TotalWords < 15 || decoded.TotalFlows < 1 || decoded.TotalTables < 1 || decoded.TotalForms < 2 {
		t.Errorf("JSON report totals too low: words=%d flows=%d tables=%d forms=%d",
			decoded.TotalWords, decoded.TotalFlows, decoded.TotalTables, decoded.TotalForms)
	}
	pg := decoded.Pages[0]
	if len(pg.Blocks) == 0 {
		t.Error("JSON report Pages[0].Blocks is empty")
	}
	if len(pg.TablesDetail) < 1 || len(pg.TablesDetail[0].Rows) < 4 {
		t.Errorf("JSON report TablesDetail incomplete: %+v", pg.TablesDetail)
	}
	if len(pg.FormFieldsDetail) < 2 {
		t.Errorf("JSON report FormFieldsDetail incomplete: %+v", pg.FormFieldsDetail)
	}
	if !vr.reader.HasForm() || len(vr.reader.FormFields()) < 2 {
		t.Errorf("Reader FormFields mismatch: %+v", vr.reader.FormFields())
	}
}
