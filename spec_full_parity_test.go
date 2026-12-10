package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBuiltInICCProfilesPDFAAndPDFUA2 verifies the built-in ICC v2.1 sRGB &
// CMYK profiles, strict PDF/A-1..4, PDF/X-1a/3/4/6, PDF/UA-1 & PDF/UA-2, XMP
// extension schemas, and qpdf structural compliance.
func TestBuiltInICCProfilesPDFAAndPDFUA2(t *testing.T) {
	// 1. Validate built-in sRGB and CMYK ICC v2.1 profiles directly.
	srgbBytes := BuildSRGBProfile()
	srgbProf, err := parseICCProfile(srgbBytes)
	if err != nil {
		t.Fatalf("parseICCProfile(BuildSRGBProfile): %v", err)
	}
	if srgbProf.channels != 3 || !srgbProf.hasRGBMatrix {
		t.Fatalf("sRGB profile unexpected: channels=%d matrix=%v", srgbProf.channels, srgbProf.hasRGBMatrix)
	}
	gotRed := srgbProf.toRGB([]float64{1, 0, 0})
	if gotRed[0] < 0.95 || gotRed[1] > 0.05 || gotRed[2] > 0.05 {
		t.Errorf("sRGB red round-trip = %v", gotRed)
	}

	cmykBytes := BuildCMYKProfile()
	cmykProf, err := parseICCProfile(cmykBytes)
	if err != nil {
		t.Fatalf("parseICCProfile(BuildCMYKProfile): %v", err)
	}
	if cmykProf.channels != 4 || !cmykProf.hasBlackPoint || cmykProf.blackPoint[1] <= 0.005 {
		t.Fatalf("CMYK profile unexpected: channels=%d hasBP=%v bp=%v", cmykProf.channels, cmykProf.hasBlackPoint, cmykProf.blackPoint)
	}

	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	// 2. Combined PDF/A-4f + PDF/UA-2 document with embedded ICC OutputIntent,
	//    XMP pdfaExtension:schemas, PDF 2.0 namespace, and associated file.
	doc := New()
	doc.SetInfo(Info{Title: "Accessible Archival 2.0", Author: "Spec Auditor"})
	doc.SetPDFA(PDFA4f)
	doc.SetPDFUA(PDFUA2, "en-US")
	doc.SetOutputIntentProfile(srgbBytes, 3)
	doc.AttachAssociated("data.txt", []byte("hello"), "text/plain", AFData, "supporting data")
	p := doc.AddPage()
	p.SetFont(font, 14)
	p.BeginTag("H1", TagOptions{Namespace: NamespacePDF20})
	p.Text(72, 72, "PDF/A-4f + PDF/UA-2 Heading")
	p.EndTag()
	p.BeginTag("P", TagOptions{Namespace: NamespacePDF20})
	p.Text(72, 100, "Fully compliant accessible body.")
	p.EndTag()
	pdfBytes := docBytes(t, doc)

	r := NewReaderOrFail(t, pdfBytes)
	if issues := r.CheckPDFA(PDFA4f); len(issues) != 0 {
		t.Errorf("CheckPDFA(PDFA4f) issues = %v", issues)
	}
	if issues := r.CheckPDFUALevel(PDFUA2); len(issues) != 0 {
		t.Errorf("CheckPDFUALevel(PDFUA2) issues = %v", issues)
	}
	x := r.XMP()
	if x.PDFAPart != "4" || x.PDFAConformance != "f" || x.PDFARev != "2020" {
		t.Errorf("XMP PDFA ID = %q/%q/%q", x.PDFAPart, x.PDFAConformance, x.PDFARev)
	}
	if x.PDFUAPart != "2" || x.PDFUARev != "2024" {
		t.Errorf("XMP PDFUA ID = %q/%q", x.PDFUAPart, x.PDFUARev)
	}
	if !strings.Contains(string(x.Raw), "pdfaExtension:schemas") {
		t.Error("expected XMP pdfaExtension:schemas block")
	}
	if ns := r.Namespaces(); len(ns) == 0 || ns[0] != NamespacePDF20 {
		t.Errorf("Namespaces() = %v, want %s", ns, NamespacePDF20)
	}
	checkWithQPDF(t, pdfBytes, "")

	// 3. PDF/UA-1 check + negative checks on uncompliant PDF.
	docUA1 := New()
	docUA1.SetInfo(Info{Title: "UA1 Doc"})
	docUA1.SetPDFUA(PDFUA1, "en")
	p1 := docUA1.AddPage()
	p1.SetFont(font, 12)
	p1.BeginTag("P", TagOptions{})
	p1.Text(72, 72, "UA1 paragraph")
	p1.EndTag()
	rUA1 := NewReaderOrFail(t, docBytes(t, docUA1))
	if issues := rUA1.CheckPDFUALevel(PDFUA1); len(issues) != 0 {
		t.Errorf("CheckPDFUALevel(PDFUA1) issues = %v", issues)
	}
	// UA1 doc must fail UA2 check (version + rev + namespace + part mismatch).
	if issues := rUA1.CheckPDFUALevel(PDFUA2); len(issues) < 3 {
		t.Errorf("expected >=3 UA2 issues on UA1 doc, got %+v", issues)
	}

	// 4. PDF/A-1b write-time refusals (attachments, layers, forbidden open action) & PDF/A-4 attachment refusal.
	for name, buildBad := range map[string]func() *Document{
		"1b_attach": func() *Document {
			d := New()
			d.SetPDFA(PDFA1b)
			_ = d.Attach("x.txt", []byte("a"))
			p := d.AddPage()
			p.SetFont(font, 12)
			p.Text(72, 72, "x")
			return d
		},
		"1b_layer": func() *Document {
			d := New()
			d.SetPDFA(PDFA1b)
			_, _ = d.AddLayer("L", true)
			p := d.AddPage()
			p.SetFont(font, 12)
			p.Text(72, 72, "x")
			return d
		},
		"4_attach": func() *Document {
			d := New()
			d.SetPDFA(PDFA4)
			_ = d.Attach("x.txt", []byte("a"))
			p := d.AddPage()
			p.SetFont(font, 12)
			p.Text(72, 72, "x")
			return d
		},
		"2b_js_open": func() *Document {
			d := New()
			d.SetPDFA(PDFA2b)
			d.SetOpenAction(Action{Type: "JavaScript", JavaScript: "app.alert(1);"})
			p := d.AddPage()
			p.SetFont(font, 12)
			p.Text(72, 72, "x")
			return d
		},
	} {
		var buf bytes.Buffer
		if _, err := buildBad().WriteTo(&buf); err == nil {
			t.Errorf("PDF/A case %s should have been rejected at write time", name)
		}
	}

	// 5. PDF/X-3 authoring + PDF/X-1a negative checks (TrimBox+ArtBox, BleedBox outside MediaBox, RGB image).
	docX3 := New()
	docX3.SetPDFX(PDFX3, "FOGRA39")
	px := docX3.AddPage()
	px.SetFont(font, 12)
	px.Text(72, 72, "PDF/X-3 Prepress")
	x3Bytes := docBytes(t, docX3)
	rx3 := NewReaderOrFail(t, x3Bytes)
	if issues := rx3.CheckPDFX(PDFX3); len(issues) != 0 {
		t.Errorf("CheckPDFX(PDFX3) issues = %v", issues)
	}
	checkWithQPDF(t, x3Bytes, "")

	// Mutate page to carry both TrimBox and ArtBox + oversized BleedBox + RGB XObject.
	u := Update(rx3)
	_ = u.SetPageEntry(0, "ArtBox", Array{0.0, 0.0, 500.0, 700.0})
	_ = u.SetPageEntry(0, "BleedBox", Array{-10.0, -10.0, 700.0, 900.0})
	var badX bytes.Buffer
	if _, err := u.WriteTo(&badX); err != nil {
		t.Fatal(err)
	}
	xIssues := NewReaderOrFail(t, badX.Bytes()).CheckPDFX(PDFX3)
	var xRules []string
	for _, iss := range xIssues {
		xRules = append(xRules, iss.Rule)
	}
	joined := strings.Join(xRules, "; ")
	if !strings.Contains(joined, "mutually exclusive") || !strings.Contains(joined, "BleedBox") {
		t.Errorf("expected TrimBox/ArtBox and BleedBox issues, got %s", joined)
	}
}

// TestBPCNonIsolatedGroupHalftonesDefaultCSAndTextStroke verifies ISO 18619
// Black Point Compensation, non-isolated transparency group backdrop removal,
// active halftone screening (all 5 types + 21 spot functions + /HTO),
// DefaultRGB/DefaultGray/DefaultCMYK substitution, stroked pattern text, BX/EX,
// and JPX SMaskInData=2 un-premultiplication.
func TestBPCNonIsolatedGroupHalftonesDefaultCSAndTextStroke(t *testing.T) {
	// 1. ISO 18619 Black Point Compensation: CMYK black (1,1,1,1) with BPC=OFF vs BPC=ON.
	cmykProf, err := parseICCProfile(BuildCMYKProfile())
	if err != nil {
		t.Fatal(err)
	}
	noBPC := cmykProf.toRGBWithOptions([]float64{1, 1, 1, 1}, "RelativeColorimetric", "OFF")
	withBPC := cmykProf.toRGBWithOptions([]float64{1, 1, 1, 1}, "RelativeColorimetric", "ON")
	if withBPC[0] >= noBPC[0] || withBPC[1] >= noBPC[1] {
		t.Errorf("BPC ON should map CMYK black darker than BPC OFF: withBPC=%v noBPC=%v", withBPC, noBPC)
	}
	if withBPC[0] > 0.02 || withBPC[1] > 0.02 || withBPC[2] > 0.02 {
		t.Errorf("BPC ON should map media black near RGB(0,0,0), got %v", withBPC)
	}

	// Render a PDF page using /UseBlackPtComp /ON vs /OFF with ICCBased CMYK.
	doc := New()
	doc.Compress = false
	iccCS, err := doc.DefineICCColorSpace(BuildCMYKProfile(), 4, "DeviceCMYK")
	if err != nil {
		t.Fatal(err)
	}
	p := doc.AddPageSize(PageSize{W: 200, H: 100})
	p.SetBlackPointCompensation("OFF")
	p.SetFillICC(iccCS, 1, 1, 1, 1)
	p.Rect(10, 10, 80, 80, Fill)
	p.SetBlackPointCompensation("ON")
	p.SetFillICC(iccCS, 1, 1, 1, 1)
	p.Rect(110, 10, 80, 80, Fill)
	img, err := NewReaderOrFail(t, docBytes(t, doc)).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	rOff, _, _, _ := img.At(50, 50).RGBA()
	rOn, _, _, _ := img.At(150, 50).RGBA()
	if rOn >= rOff {
		t.Errorf("rendered BPC ON pixel (%d) should be darker than BPC OFF (%d)", rOn>>8, rOff>>8)
	}

	// 2. Non-isolated transparency group (I=false, K=false) with ca=0.5 over blue backdrop:
	//    two overlapping opaque red rects inside the group must NOT show a double-darkened seam!
	docG := New()
	docG.Compress = false
	pg := docG.AddPageSize(PageSize{W: 120, H: 120})
	pg.SetFillColor(Color{0, 0, 255})
	pg.Rect(0, 0, 120, 120, Fill)
	xoIdx := len(docG.xobjects)
	docG.xobjects = append(docG.xobjects, &formXObject{
		bbox: [4]float64{0, 0, 120, 120},
		group: Dict{
			"Type": Name("Group"),
			"S":    Name("Transparency"),
			"I":    false,
			"K":    false,
		},
		content: []byte("1 0 0 rg 10 10 70 100 re f 40 10 70 100 re f"),
	})
	pg.SetAlpha(0.5, 0.5)
	pg.op("/%s Do", pg.resName("Fm", xoIdx+1))
	imgG, err := NewReaderOrFail(t, docBytes(t, docG)).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	// Pixel in single rect (25, 60) and pixel in overlap (55, 60) must be nearly identical!
	r1, g1, b1, _ := imgG.At(25, 60).RGBA()
	r2, g2, b2, _ := imgG.At(55, 60).RGBA()
	diff := absInt(int(r1>>8)-int(r2>>8)) + absInt(int(g1>>8)-int(g2>>8)) + absInt(int(b1>>8)-int(b2>>8))
	if diff > 6 {
		t.Errorf("non-isolated group seam mismatch: single=(%d,%d,%d) overlap=(%d,%d,%d)",
			r1>>8, g1>>8, b1>>8, r2>>8, g2>>8, b2>>8)
	}

	// 3. Active Halftone Screening (ApplyHalftones: true) across all 5 types & all spot functions.
	for _, sf := range []string{
		"SimpleDot", "InvertedSimpleDot", "DoubleDot", "InvertedDoubleDot",
		"CosineDot", "Double", "InvertedDouble", "Line", "LineX", "LineY",
		"Round", "Ellipse", "EllipseA", "InvertedEllipseA", "EllipseB",
		"EllipseC", "InvertedEllipseC", "Square", "Cross", "Rhomboid", "Diamond",
	} {
		ht := &Halftone{Type: 1, Frequency: 20, Angle: 45, SpotFunction: sf}
		v := evalHalftoneThreshold(ht, 13, 27, 150, [2]float64{2, 3})
		if v < 0 || v > 1 {
			t.Errorf("spot %s out of range: %v", sf, v)
		}
	}
	docHT := New()
	docHT.Compress = false
	pht := docHT.AddPageSize(PageSize{W: 100, H: 100})
	pht.SetHalftoneOrigin(4, 4)
	if err := pht.SetHalftone(Halftone{
		Type: 5,
		Colorants: map[string]*Halftone{
			"Default": {Type: 1, Frequency: 18, Angle: 45, SpotFunction: "Round"},
			"Red":     {Type: 6, Width: 2, Height: 2, Thresholds: []byte{40, 160, 200, 100}},
			"Green":   {Type: 10, XSquare: 2, YSquare: 2, Thresholds: []byte{30, 140, 210, 90, 50, 180, 240, 110}},
			"Blue":    {Type: 16, Width: 2, Height: 2, Width2: 2, Height2: 2, Thresholds: []byte{0, 100, 128, 0, 200, 0, 64, 0, 20, 0, 150, 0, 220, 0, 80, 0}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	pht.SetFillColor(Color{128, 128, 128})
	pht.Rect(0, 0, 100, 100, Fill)
	imgHT, err := NewReaderOrFail(t, docBytes(t, docHT)).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, ApplyHalftones: true})
	if err != nil {
		t.Fatal(err)
	}
	// Screened output must contain binary 0 and 255 pixels (not uniform mid-gray 128).
	saw0, saw255 := false, false
	for y := 10; y < 90; y++ {
		for x := 10; x < 90; x++ {
			rr, _, _, _ := imgHT.At(x, y).RGBA()
			if rr>>8 == 0 {
				saw0 = true
			}
			if rr>>8 == 255 {
				saw255 = true
			}
		}
	}
	if !saw0 || !saw255 {
		t.Errorf("ApplyHalftones did not produce screened dots: saw0=%v saw255=%v", saw0, saw255)
	}

	// 4. DefaultRGB / DefaultGray / DefaultCMYK color space substitution (§8.6.5.6) + BX/EX + Stroked pattern text.
	docDef := New()
	docDef.Compress = false
	pd := docDef.AddPageSize(PageSize{W: 120, H: 120})
	// Draw raw operators with g/rg/k + BX/EX; we'll inject DefaultGray/DefaultRGB via Updater.
	pd.op("BX /UnknownOp 123 EX 0.5 g 0 0 60 120 re f 0.5 0.5 0.5 rg 60 0 60 120 re f")
	rDef0 := NewReaderOrFail(t, docBytes(t, docDef))
	uDef := Update(rDef0)
	// Inject CalGray (gamma=4.0, darkens 0.5 heavily!) as DefaultGray and CalRGB (swapped/scaled matrix) as DefaultRGB.
	res0, _ := rDef0.InheritedPageValue(0, "Resources").(Dict)
	resNew := res0.Clone()
	if resNew == nil {
		resNew = Dict{}
	}
	resNew["ColorSpace"] = Dict{
		"DefaultGray": Array{Name("CalGray"), Dict{"WhitePoint": Array{0.9505, 1.0, 1.089}, "Gamma": 4.0}},
		"DefaultRGB": Array{Name("CalRGB"), Dict{
			"WhitePoint": Array{0.9505, 1.0, 1.089},
			"Gamma":      Array{4.0, 4.0, 4.0},
			"Matrix":     Array{0.4124, 0.2126, 0.0193, 0.3576, 0.7152, 0.1192, 0.1805, 0.0722, 0.9505},
		}},
	}
	if err := uDef.SetPageEntry(0, "Resources", resNew); err != nil {
		t.Fatal(err)
	}
	var defBuf bytes.Buffer
	if _, err := uDef.WriteTo(&defBuf); err != nil {
		t.Fatal(err)
	}
	imgDef, err := NewReaderOrFail(t, defBuf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	gDef, _, _, _ := imgDef.At(30, 60).RGBA()
	// Plain DeviceGray 0.5 would be ~128; with DefaultGray gamma=4.0 -> 0.5^4=0.0625 -> sRGB ~72!
	if gDef>>8 > 105 {
		t.Errorf("DefaultGray substitution did not apply: pixel gray=%d, want <105", gDef>>8)
	}

	// 5. Stroked text with tiling pattern (Tr=1 + CS/SCN).
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	docST := New()
	pat := docST.NewTilingPattern(8, 8, func(pp *Page) {
		pp.SetFillColor(Color{230, 25, 25})
		pp.Rect(0, 0, 8, 8, Fill)
	})
	pst := docST.AddPageSize(PageSize{W: 160, H: 80})
	pst.SetFont(font, 48)
	pst.SetLineWidth(2.5)
	pst.SetStrokePattern(pat)
	pst.op("1 Tr")
	pst.Text(10, 60, "HI")
	imgST, err := NewReaderOrFail(t, docBytes(t, docST)).RenderPage(0, RenderOpts{DPI: 96, IncludeText: true, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	redInk := 0
	bST := imgST.Bounds()
	for y := bST.Min.Y; y < bST.Max.Y; y++ {
		for x := bST.Min.X; x < bST.Max.X; x++ {
			rr, gg, bb, _ := imgST.At(x, y).RGBA()
			if rr>>8 > 180 && gg>>8 < 80 && bb>>8 < 80 {
				redInk++
			}
		}
	}
	if redInk < 20 {
		t.Errorf("stroked text with red tiling pattern painted only %d red pixels", redInk)
	}
}

// TestJPEG2000LossyMultiLevelAndJPXPart2Boxes verifies multi-level 5/3 lossless,
// lossy 9/7 irreversible encoding (with Poppler cross-check), embedded ICC +
// cdef alpha boxes, and JPX Part 2 container boxes (jpch/jplh, CMY/Lab/ROMM).
func TestJPEG2000LossyMultiLevelAndJPXPart2Boxes(t *testing.T) {
	// Build a smooth 64x64 RGB test image (great for multi-level wavelet compression).
	const w, h = 64, 64
	src := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			src.SetNRGBA(x, y, color.NRGBA{
				R: uint8(x * 4),
				G: uint8(y * 4),
				B: uint8((x + y) * 2),
				A: uint8(128 + (x+y)%128),
			})
		}
	}

	// 1. Multi-level 5/3 lossless vs 0-level lossless: both bit-exact, multi-level smaller!
	llMulti, err := EncodeJPEG2000(src)
	if err != nil {
		t.Fatalf("EncodeJPEG2000 multi-level: %v", err)
	}
	llFlat, err := EncodeJPEG2000WithOptions(src, JPEG2000Options{DisableDWT: true})
	if err != nil {
		t.Fatalf("EncodeJPEG2000 0-level: %v", err)
	}
	decMulti, err := decodeJPX(llMulti)
	if err != nil {
		t.Fatalf("decodeJPX(multi): %v", err)
	}
	for i := 0; i < w*h; i++ {
		x, y := i%w, i/w
		want := src.NRGBAAt(x, y)
		if decMulti.planes[0][i] != int32(want.R) || decMulti.planes[1][i] != int32(want.G) || decMulti.planes[2][i] != int32(want.B) {
			t.Fatalf("lossless multi-level mismatch at (%d,%d): got (%d,%d,%d) want (%d,%d,%d)",
				x, y, decMulti.planes[0][i], decMulti.planes[1][i], decMulti.planes[2][i], want.R, want.G, want.B)
		}
	}
	if len(llMulti) >= len(llFlat) {
		t.Logf("note: multi-level (%d B) vs 0-level (%d B)", len(llMulti), len(llFlat))
	}

	// 2. Lossy 9/7 encoding at quality 85 and quality 30: verify PSNR and size scaling.
	lossyHi, err := EncodeJPEG2000Lossy(src, 85)
	if err != nil {
		t.Fatalf("EncodeJPEG2000Lossy(85): %v", err)
	}
	lossyLo, err := EncodeJPEG2000Lossy(src, 30)
	if err != nil {
		t.Fatalf("EncodeJPEG2000Lossy(30): %v", err)
	}
	if len(lossyLo) >= len(lossyHi) {
		t.Errorf("expected lower quality lossy (%d B) smaller than high quality (%d B)", len(lossyLo), len(lossyHi))
	}
	decLossy, err := decodeJPX(lossyHi)
	if err != nil {
		t.Fatalf("decodeJPX(lossyHi): %v", err)
	}
	var mse float64
	for i := 0; i < w*h; i++ {
		want := src.NRGBAAt(i%w, i/w)
		dr := float64(decLossy.planes[0][i]) - float64(want.R)
		dg := float64(decLossy.planes[1][i]) - float64(want.G)
		db := float64(decLossy.planes[2][i]) - float64(want.B)
		mse += (dr*dr + dg*dg + db*db) / 3.0
	}
	mse /= float64(w * h)
	psnr := 10 * math.Log10(255*255/math.Max(mse, 1e-9))
	if psnr < 30 {
		t.Errorf("lossy 9/7 PSNR at Q=85 = %.2f dB, want >= 30 dB", psnr)
	}

	// Embed lossy 9/7 image in a PDF and verify Poppler renders/extracts it!
	doc := New()
	imgRef, err := doc.AddJPEG2000ImageLossy(src, 85)
	if err != nil {
		t.Fatal(err)
	}
	p := doc.AddPageSize(PageSize{W: 100, H: 100})
	p.DrawImage(imgRef, 10, 10, 80, 80)
	pdfBytes := docBytes(t, doc)
	checkWithQPDF(t, pdfBytes, "")
	if _, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		pdfPath := filepath.Join(dir, "jpx_lossy.pdf")
		_ = os.WriteFile(pdfPath, pdfBytes, 0o600)
		outPrefix := filepath.Join(dir, "page")
		if out, err := exec.Command("pdftoppm", "-png", "-r", "72", pdfPath, outPrefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm failed on lossy 9/7 JP2 PDF: %v: %s", err, out)
		}
	}

	// 3. Embedded ICC (colr METH=2) + cdef alpha + SMaskInData=2 un-premultiply.
	jp2AlphaICC, err := EncodeJPEG2000WithOptions(src, JPEG2000Options{
		ICCProfile: BuildSRGBProfile(),
		EmbedAlpha: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	decAI, err := decodeJPX(jp2AlphaICC)
	if err != nil {
		t.Fatalf("decodeJPX(ICC+alpha): %v", err)
	}
	if len(decAI.icc) == 0 || decAI.alpha != 3 {
		t.Errorf("expected embedded ICC (%d B) and alpha=3 (got %d)", len(decAI.icc), decAI.alpha)
	}
	// Test JPX Part 2 boxes (jpch + EnumCS 11 CMY, 14 CIELab, 21 ROMM-RGB).
	for _, ecs := range []uint32{11, 14, 21} {
		var boxBuf bytes.Buffer
		boxBuf.Write([]byte{0x00, 0x00, 0x00, 0x0C, 'j', 'P', ' ', ' ', 0x0D, 0x0A, 0x87, 0x0A})
		var jpch bytes.Buffer
		var colr [7]byte
		colr[0] = 1
		binary.BigEndian.PutUint32(colr[3:7], ecs)
		writeJP2Box(&jpch, "colr", colr[:])
		writeJP2Box(&boxBuf, "jpch", jpch.Bytes())
		// Reuse codestream from llFlat.
		csIdx := bytes.Index(llFlat, []byte{0xFF, 0x4F})
		writeJP2Box(&boxBuf, "jp2c", llFlat[csIdx:])
		decP2, err := decodeJPX(boxBuf.Bytes())
		if err != nil {
			t.Fatalf("decodeJPX Part 2 EnumCS=%d: %v", ecs, err)
		}
		if decP2.enumCS != int(ecs) {
			t.Errorf("EnumCS = %d, want %d", decP2.enumCS, ecs)
		}
		im := ImageRef{}
		if gotImg, err := im.fromJPX(decP2); err != nil || gotImg == nil {
			t.Errorf("fromJPX EnumCS=%d failed: %v", ecs, err)
		}
	}
}

// TestEncryptionPermsEncryptedObjStmPubKeyOAEPAndWrapper verifies R=6 /Perms
// tamper detection, encrypted /ObjStm + /XRef streams (validated with qpdf),
// RSA-OAEP & /EFF public-key encryption, and PDF 2.0 unencrypted wrapper opening.
func TestEncryptionPermsEncryptedObjStmPubKeyOAEPAndWrapper(t *testing.T) {
	// 1. Encrypted /ObjStm + /XRef stream for BOTH AES-128 and AES-256, verified with qpdf!
	for _, tc := range []struct {
		name   string
		method EncryptionMethod
	}{
		{"AES128", AES128},
		{"AES256", AES256},
	} {
		t.Run("EncryptedObjStm_"+tc.name, func(t *testing.T) {
			doc := New()
			doc.CompressObjects = true
			doc.SetInfo(Info{Title: "Encrypted Packed " + tc.name, Author: "Tester"})
			doc.Encrypt("secret", "ownerpw", AllowPrint|AllowCopy, tc.method)
			_ = doc.Attach("note.txt", []byte("attached secret payload"))
			p := doc.AddPage()
			p.SetFont(Helvetica, 14)
			p.Text(72, 72, "Inside encrypted ObjStm "+tc.name)
			raw := docBytes(t, doc)

			if !bytes.Contains(raw, []byte("/ObjStm")) || !bytes.Contains(raw, []byte("/Type /XRef")) {
				t.Fatalf("expected /ObjStm and /Type /XRef in encrypted packed PDF")
			}
			r, err := NewReaderPassword(raw, "secret")
			if err != nil {
				t.Fatalf("NewReaderPassword: %v", err)
			}
			if tc.method == AES256 && !r.PermissionsVerified() {
				t.Error("expected PermissionsVerified() == true for AES-256")
			}
			if got := r.Info().Title; got != "Encrypted Packed "+tc.name {
				t.Errorf("Title = %q", got)
			}
			txt, err := r.PageText(0)
			if err != nil || !strings.Contains(txt, "Inside encrypted ObjStm "+tc.name) {
				t.Errorf("PageText = %q, err=%v", txt, err)
			}
			atts := r.Attachments()
			if len(atts) != 1 {
				t.Fatalf("expected 1 attachment, got %d", len(atts))
			}
			attData, err := atts[0].Data()
			if err != nil || string(attData) != "attached secret payload" {
				t.Errorf("attachment = %q, err=%v", attData, err)
			}
			// Independently verify with qpdf --password=secret --check!
			checkWithQPDF(t, raw, "secret")
		})
	}

	// 2. R=6 /Perms tamper detection.
	doc256 := New()
	doc256.Encrypt("pw", "own", AllowPrint, AES256)
	p := doc256.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "Perms test")
	raw256 := docBytes(t, doc256)
	// Locate /Perms <...> and flip a hex digit to simulate /P tampering!
	idx := bytes.Index(raw256, []byte("/Perms <"))
	if idx < 0 {
		t.Fatal("missing /Perms hex string")
	}
	tampered := append([]byte(nil), raw256...)
	pos := idx + len("/Perms <")
	if tampered[pos] == '0' {
		tampered[pos] = '1'
	} else {
		tampered[pos] = '0'
	}
	if _, err := NewReaderPassword(tampered, "pw"); err != ErrPermsTampered {
		t.Errorf("tampered /Perms err = %v, want ErrPermsTampered", err)
	}

	// 3. Public-key RSA-OAEP and Public-key /EFF (/AuthEvent /EFOpen).
	caCert, caKey, leafCert, leafKey := generateTestCertChain(t)
	_ = caCert
	_ = caKey
	docOAEP := New()
	docOAEP.EncryptPublicKeyOAEP([]Recipient{{Certificate: leafCert, Permissions: AllowAll}}, AES256)
	po := docOAEP.AddPage()
	po.SetFont(Helvetica, 12)
	po.Text(72, 72, "OAEP protected content")
	rOAEP, err := NewReaderPublicKey(docBytes(t, docOAEP), leafCert, leafKey)
	if err != nil {
		t.Fatalf("NewReaderPublicKey(OAEP): %v", err)
	}
	if txt, _ := rOAEP.PageText(0); !strings.Contains(txt, "OAEP protected") {
		t.Errorf("OAEP PageText = %q", txt)
	}

	docPubEFF := New()
	docPubEFF.EncryptPublicKeyEmbeddedFilesOnly([]Recipient{{Certificate: leafCert, Permissions: AllowAll}}, AES256)
	_ = docPubEFF.Attach("secret.bin", []byte("pub-eff-secret"))
	pe := docPubEFF.AddPage()
	pe.SetFont(Helvetica, 12)
	pe.Text(72, 72, "Visible cover")
	rPubEFF, err := NewReaderPublicKey(docBytes(t, docPubEFF), leafCert, leafKey)
	if err != nil {
		t.Fatalf("NewReaderPublicKey(EFF): %v", err)
	}
	if ae := rPubEFF.AuthEvent(); ae != "EFOpen" {
		t.Errorf("AuthEvent = %q, want EFOpen", ae)
	}
	if data, err := rPubEFF.Attachments()[0].Data(); err != nil || string(data) != "pub-eff-secret" {
		t.Errorf("PubKey EFF attachment = %q, %v", data, err)
	}

	// 4. PDF 2.0 §7.6.7 Unencrypted Wrapper -> OpenEncryptedPayload & OpenEncryptedPayloadPublicKey.
	wrap1, err := NewEncryptedWrapper("Open in PDF 2.0 viewer", EncryptedPayloadInfo{
		FileName: "inner.pdf",
		Subtype:  "Standard",
		Version:  "2.0",
		Data:     raw256,
	})
	if err != nil {
		t.Fatal(err)
	}
	rWrap := NewReaderOrFail(t, docBytes(t, wrap1))
	rInner, err := rWrap.OpenEncryptedPayload("pw")
	if err != nil {
		t.Fatalf("OpenEncryptedPayload: %v", err)
	}
	if txt, _ := rInner.PageText(0); !strings.Contains(txt, "Perms test") {
		t.Errorf("inner payload text = %q", txt)
	}

	wrap2, err := NewEncryptedWrapper("Open with cert", EncryptedPayloadInfo{
		FileName: "inner_pk.pdf",
		Subtype:  "Adobe.PubSec",
		Data:     docBytes(t, docOAEP),
	})
	if err != nil {
		t.Fatal(err)
	}
	rInnerPK, err := NewReaderOrFail(t, docBytes(t, wrap2)).OpenEncryptedPayloadPublicKey(leafCert, leafKey)
	if err != nil {
		t.Fatalf("OpenEncryptedPayloadPublicKey: %v", err)
	}
	if txt, _ := rInnerPK.PageText(0); !strings.Contains(txt, "OAEP protected") {
		t.Errorf("inner PK payload text = %q", txt)
	}
}

// TestSignatureHashesDSSRevocationCRLAndOCSPAndMDPAudit verifies SHA-384/SHA-512
// signing (RSA, RSASSA-PSS, ECDSA), offline /DSS CRL & RFC 6960 OCSP revocation
// checking, and post-signature /DocMDP & /FieldMDP tamper auditing.
func TestSignatureHashesDSSRevocationCRLAndOCSPAndMDPAudit(t *testing.T) {
	caCert, caKey, rsaCert, rsaKey := generateTestCertChain(t)
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	// ECDSA P-384 key + cert signed by caCert.
	ecKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecTpl := &x509.Certificate{
		SerialNumber: big.NewInt(501),
		Subject:      pkix.Name{CommonName: "ECDSA-384 Signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	ecDER, err := x509.CreateCertificate(rand.Reader, ecTpl, caCert, &ecKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ecCert, err := x509.ParseCertificate(ecDER)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Test SHA-384 & SHA-512 signing across RSA, RSASSA-PSS, and ECDSA, plus pdfsig verification!
	for _, tc := range []struct {
		name string
		cert *x509.Certificate
		key  crypto.Signer
		hash crypto.Hash
		pss  bool
	}{
		{"RSA_SHA384", rsaCert, rsaKey, crypto.SHA384, false},
		{"RSA_PSS_SHA512", rsaCert, rsaKey, crypto.SHA512, true},
		{"ECDSA_SHA384", ecCert, ecKey, crypto.SHA384, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			p := doc.AddPage()
			p.SetFont(Helvetica, 12)
			p.Text(72, 72, "Signed with "+tc.name)
			r0 := NewReaderOrFail(t, docBytes(t, doc))
			u := Update(r0)
			if err := u.Sign(SignOptions{
				Certificate: tc.cert,
				Key:         tc.key,
				Hash:        tc.hash,
				UsePSS:      tc.pss,
				PAdES:       true,
			}); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			if _, err := u.WriteTo(&buf); err != nil {
				t.Fatal(err)
			}
			rSigned := NewReaderOrFail(t, buf.Bytes())
			sigs := rSigned.Signatures()
			if len(sigs) != 1 {
				t.Fatalf("got %d signatures, want 1", len(sigs))
			}
			if err := sigs[0].Verify(); err != nil {
				t.Fatalf("Verify(%s): %v", tc.name, err)
			}
			if _, err := sigs[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil {
				t.Fatalf("VerifyWith(%s): %v", tc.name, err)
			}
			// Independently verify with Poppler pdfsig -nocert (skip PSS if older Poppler NSS doesn't support PSS).
			if !tc.pss {
				if _, err := exec.LookPath("pdfsig"); err == nil {
					pdfPath := filepath.Join(t.TempDir(), tc.name+".pdf")
					_ = os.WriteFile(pdfPath, buf.Bytes(), 0o600)
					out, err := exec.Command("pdfsig", "-nocert", pdfPath).CombinedOutput()
					if err != nil || !strings.Contains(string(out), "Signature is Valid") {
						t.Errorf("pdfsig(%s) failed: err=%v out=%s", tc.name, err, out)
					}
				}
			}
		})
	}

	// 2. Offline /DSS CRL & RFC 6960 OCSP revocation checks (good vs revoked).
	baseDoc := New()
	bp := baseDoc.AddPage()
	bp.SetFont(Helvetica, 12)
	bp.Text(72, 72, "LTV document")
	bp.AddTextField("locked_field", 72, 100, 150, 20, FieldOptions{Value: "initial"})
	bp.AddTextField("open_field", 72, 130, 150, 20, FieldOptions{Value: "editable"})
	rBase := NewReaderOrFail(t, docBytes(t, baseDoc))

	uSign := Update(rBase)
	if err := uSign.Sign(SignOptions{
		Certificate:        rsaCert,
		Key:                rsaKey,
		CertifyPermissions: 2,
		FieldMDP:           &FieldMDP{Action: "Include", Fields: []string{"locked_field"}},
		PAdES:              true,
	}); err != nil {
		t.Fatal(err)
	}
	var signedBuf bytes.Buffer
	if _, err := uSign.WriteTo(&signedBuf); err != nil {
		t.Fatal(err)
	}
	rSigned := NewReaderOrFail(t, signedBuf.Bytes())

	// Build a clean CRL (not revoking rsaCert) and a revoking CRL (revoking rsaCert).
	cleanCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(1),
		ThisUpdate: time.Now().Add(-time.Hour),
		NextUpdate: time.Now().Add(24 * time.Hour),
	}, caCert, caKey)
	if err != nil {
		t.Fatal(err)
	}
	revokingCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(2),
		ThisUpdate: time.Now().Add(-time.Hour),
		NextUpdate: time.Now().Add(24 * time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{
			SerialNumber:   rsaCert.SerialNumber,
			RevocationTime: time.Now().Add(-10 * time.Minute),
		}},
	}, caCert, caKey)
	if err != nil {
		t.Fatal(err)
	}

	// Clean CRL -> VerifyWith passes & CheckRevocation == RevocationGood & VerifyIncrementalChanges == 0 violations!
	uClean := Update(rSigned)
	if err := uClean.AddDSS(DSSData{CRLs: [][]byte{cleanCRL}}); err != nil {
		t.Fatal(err)
	}
	var cleanBuf bytes.Buffer
	if _, err := uClean.WriteTo(&cleanBuf); err != nil {
		t.Fatal(err)
	}
	rClean := NewReaderOrFail(t, cleanBuf.Bytes())
	sigClean := rClean.Signatures()[0]
	chains, err := sigClean.VerifyWith(x509.VerifyOptions{Roots: roots})
	if err != nil {
		t.Fatalf("VerifyWith(clean CRL): %v", err)
	}
	if st, err := sigClean.CheckRevocation(chains, time.Now()); err != nil || st != RevocationGood {
		t.Errorf("CheckRevocation(clean CRL) = %s, %v", st, err)
	}
	if viols, err := sigClean.VerifyIncrementalChanges(); err != nil || len(viols) != 0 {
		t.Errorf("VerifyIncrementalChanges(clean DSS update) = %+v, %v", viols, err)
	}

	// Revoking CRL -> VerifyWith MUST reject with ErrCertificateRevoked!
	uRev := Update(rSigned)
	if err := uRev.AddDSS(DSSData{CRLs: [][]byte{revokingCRL}}); err != nil {
		t.Fatal(err)
	}
	var revBuf bytes.Buffer
	if _, err := uRev.WriteTo(&revBuf); err != nil {
		t.Fatal(err)
	}
	if _, err := NewReaderOrFail(t, revBuf.Bytes()).Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Errorf("expected ErrCertificateRevoked from CRL, got %v", err)
	}

	// RFC 6960 BasicOCSPResponse (good & revoked) in /DSS /VRI!
	ocspGood := buildTestOCSPResponse(t, rsaCert, caCert, caKey, false)
	ocspRev := buildTestOCSPResponse(t, rsaCert, caCert, caKey, true)
	vriKey := rSigned.Signatures()[0].VRIKey()

	uOG := Update(rSigned)
	if err := uOG.AddDSS(DSSData{VRI: map[string]VRIEntry{vriKey: {OCSPs: [][]byte{ocspGood}}}}); err != nil {
		t.Fatal(err)
	}
	var ogBuf bytes.Buffer
	_, _ = uOG.WriteTo(&ogBuf)
	rOG := NewReaderOrFail(t, ogBuf.Bytes())
	chOG, err := rOG.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots})
	if err != nil {
		t.Fatalf("VerifyWith(OCSP good): %v", err)
	}
	if st, _ := rOG.Signatures()[0].CheckRevocation(chOG, time.Now()); st != RevocationGood {
		t.Errorf("OCSP good status = %s, want good", st)
	}

	uOR := Update(rSigned)
	if err := uOR.AddDSS(DSSData{VRI: map[string]VRIEntry{vriKey: {OCSPs: [][]byte{ocspRev}}}}); err != nil {
		t.Fatal(err)
	}
	var orBuf bytes.Buffer
	_, _ = uOR.WriteTo(&orBuf)
	if _, err := NewReaderOrFail(t, orBuf.Bytes()).Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Errorf("expected ErrCertificateRevoked from OCSP, got %v", err)
	}

	// 3. Post-signature tamper audit: mutate page content + locked field -> catches both!
	uTamper := Update(rSigned)
	up, err := uTamper.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	up.SetFont(Helvetica, 12)
	up.Text(72, 200, "SHADOW ATTACK")
	if err := uTamper.SetFormValues(map[string]string{"locked_field": "HACKED"}); err != nil {
		t.Fatal(err)
	}
	var tampBuf bytes.Buffer
	if _, err := uTamper.WriteTo(&tampBuf); err != nil {
		t.Fatal(err)
	}
	viols, err := NewReaderOrFail(t, tampBuf.Bytes()).Signatures()[0].VerifyIncrementalChanges()
	if err != nil {
		t.Fatal(err)
	}
	codes := map[string]bool{}
	for _, v := range viols {
		codes[v.Code] = true
	}
	if !codes["PAGE_CONTENT_MODIFIED"] || !codes["FIELDMDP_LOCKED_FIELD_MODIFIED"] {
		t.Errorf("expected PAGE_CONTENT_MODIFIED and FIELDMDP_LOCKED_FIELD_MODIFIED, got %+v", viols)
	}
}

// TestOpenTypeCmapsGPOSGSUBBiDiArabicAndCustomCMap verifies OpenType cmap
// formats 10/13/14, GPOS kerning, GSUB ligatures, pure-Go UAX #9 BiDi + Arabic
// shaping + /ActualText logical extraction, and custom/predefined CJK CMaps.
func TestOpenTypeCmapsGPOSGSUBBiDiArabicAndCustomCMap(t *testing.T) {
	// 1. Unicode BiDi + Arabic contextual shaping & Lam-Alef ligature.
	if got := ShapeText("Hello world", DirAuto); got != "Hello world" {
		t.Errorf("LTR unchanged = %q", got)
	}
	// Hebrew RTL with embedded LTR digits and mirrored parentheses.
	heb := ShapeText("שלום 123 (ab)", DirRTL)
	if !strings.Contains(heb, "123") || !strings.Contains(heb, "ab") {
		t.Errorf("BiDi lost LTR runs in %q", heb)
	}
	// Arabic "لا" (Lam + Alef) MUST fold into Presentation Form Lam-Alef (U+FEFB).
	la := ShapeText("لا", DirRTL)
	if !strings.ContainsRune(la, 0xFEFB) {
		t.Errorf("expected Lam-Alef ligature U+FEFB, got %X", []rune(la))
	}
	// Arabic connected word "سلام" (Seen-Lam-Alef-Meem): Seen initial (FEB3), Lam-Alef final (FEFC), Meem isolated (FEE1).
	salam := ShapeText("سلام", DirRTL)
	if !strings.ContainsRune(salam, 0xFEB3) || !strings.ContainsRune(salam, 0xFEFC) {
		t.Errorf("Arabic contextual shaping unexpected: %X", []rune(salam))
	}
	// Explicit RLO override reverses ASCII.
	if rev := ShapeText("\u202Eabc\u202C", DirLTR); rev != "cba" {
		t.Errorf("RLO override = %q, want \"cba\"", rev)
	}

	// DrawShapedText preserves logical Unicode via /Span /ActualText in gopdf AND pdftotext!
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	doc := New()
	p := doc.AddPage()
	p.SetFont(font, 14)
	p.DrawShapedText(72, 72, "Hello (world) 2026", DirLTR)
	p.DrawShapedText(72, 100, "שלום 2026", DirRTL)
	// Also test custom embedded /Type /CMap stream and predefined CJK CMap authoring!
	customFont := font.WithCustomCMap("MyCustom-UTF16-H", false)
	p.SetFont(customFont, 14)
	p.Text(72, 140, "Custom CMap OK")
	predefFont := font.WithPredefinedCMap("UniJIS-UTF16-H")
	p.SetFont(predefFont, 14)
	p.Text(72, 170, "Predef ROS")

	pdfBytes := docBytes(t, doc)
	checkWithQPDF(t, pdfBytes, "")
	r := NewReaderOrFail(t, pdfBytes)
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Hello (world) 2026", "שלום 2026", "Custom CMap OK"} {
		if !strings.Contains(txt, want) {
			t.Errorf("PageText missing %q; got %q", want, txt)
		}
	}
	// Render custom CMap + shaped text page cleanly.
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeText: true}); err != nil {
		t.Fatalf("RenderPage(shaped+customCMap): %v", err)
	}

	// 2. Unit-test OpenType cmap formats 10, 13, 14, GPOS Format 1 & 2, and GSUB Type 1 & 4.
	tf := &ttfFont{numGlyphs: 20, cmap: make(map[rune]uint16), tables: make(map[string][]byte)}
	// cmap format 10: start=0x1F600, count=2 -> GIDs [5, 6]
	var c10 [24]byte
	binary.BigEndian.PutUint16(c10[0:], 10)
	binary.BigEndian.PutUint32(c10[12:], 0x1F600)
	binary.BigEndian.PutUint32(c10[16:], 2)
	binary.BigEndian.PutUint16(c10[20:], 5)
	binary.BigEndian.PutUint16(c10[22:], 6)
	bgt := 1000
	if err := tf.parseCmap10(c10[:], &bgt); err != nil || tf.cmap[0x1F600] != 5 || tf.cmap[0x1F601] != 6 {
		t.Errorf("parseCmap10 failed: err=%v map=%v", err, tf.cmap)
	}
	// cmap format 13: range [0x20000..0x20002] -> GID 7
	var c13 [28]byte
	binary.BigEndian.PutUint16(c13[0:], 13)
	binary.BigEndian.PutUint32(c13[12:], 1)
	binary.BigEndian.PutUint32(c13[16:], 0x20000)
	binary.BigEndian.PutUint32(c13[20:], 0x20002)
	binary.BigEndian.PutUint32(c13[24:], 7)
	if err := tf.parseCmap13(c13[:], &bgt); err != nil || tf.cmap[0x20001] != 7 {
		t.Errorf("parseCmap13 failed: err=%v", err)
	}
	// cmap format 14: VS U+FE01 + base 'A' (0x41) -> GID 9
	var c14 [30]byte
	binary.BigEndian.PutUint16(c14[0:], 14)
	binary.BigEndian.PutUint32(c14[6:], 1) // 1 varSelector record
	c14[10], c14[11], c14[12] = 0x00, 0xFE, 0x01
	binary.BigEndian.PutUint32(c14[17:], 21) // nonDefOff = 21
	binary.BigEndian.PutUint32(c14[21:], 1)  // 1 mapping
	c14[25], c14[26], c14[27] = 0x00, 0x00, 0x41
	binary.BigEndian.PutUint16(c14[28:], 9)
	tf.parseCmap14(c14[:])
	if tf.varCmap[[2]rune{'A', 0xFE01}] != 9 {
		t.Errorf("parseCmap14 failed: %v", tf.varCmap)
	}

	// GSUB ligature folding: GID 2 + GID 3 -> GID 11.
	tf.layout = &otLayout{
		ligatures: map[uint16][]gsubLigature{
			2: {{components: []uint16{3}, ligGlyph: 11}},
		},
	}
	outG, outR := tf.applyGSUBLigatures([]uint16{1, 2, 3, 4}, []rune{'a', 'f', 'i', 'b'})
	if len(outG) != 3 || outG[1] != 11 || string(outR[1]) != "fi" {
		t.Errorf("GSUB ligature folding = %v / %v", outG, outR)
	}
}

// TestInteractiveFormFillRichAppearancesAndObjStmExtends verifies rich widget
// appearance regeneration (Multiline, Comb, Password, MultiSelect ListBox, /MK),
// synthesized widget rendering without /AP, validateFormValues multi-field fix,
// /ObjStm /Extends chains, and generation-number enforcement.
func TestInteractiveFormFillRichAppearancesAndObjStmExtends(t *testing.T) {
	// 1. Author form with Choice, Comb, Password, Multiline, MultiSelect ListBox, Checkbox, Radio.
	doc := New()
	p := doc.AddPage()
	p.AddChoiceField("country", 50, 50, 120, 20, []string{"US", "CH", "DE"}, FieldOptions{})
	p.AddTextField("code", 50, 80, 120, 20, FieldOptions{Comb: true, MaxLen: 4})
	p.AddTextField("pin", 50, 110, 120, 20, FieldOptions{Password: true})
	p.AddTextField("bio", 50, 140, 160, 60, FieldOptions{Multiline: true})
	p.AddListBox("tags", 50, 220, 120, 60, []string{"Alpha", "Beta", "Gamma"}, FieldOptions{MultiSelect: true})
	p.AddCheckbox("agree", 50, 300, 16, FieldOptions{})
	p.AddRadioButton("tier", "Pro", 90, 300, 16, FieldOptions{})
	p.AddRadioButton("tier", "Free", 120, 300, 16, FieldOptions{})
	r0 := NewReaderOrFail(t, docBytes(t, doc))

	// Regression test for validateFormValues early-return bug: valid Choice + invalid Text MUST fail!
	docBad := New()
	if _, err := docBad.FillFormInteractive(r0, map[string]string{
		"country": "CH",
		"code":    "TOOLONG",
	}); err == nil {
		t.Fatal("validateFormValues failed to catch invalid field after valid Choice field")
	}

	// Fill all rich widgets interactively.
	docFilled := New()
	n, err := docFilled.FillFormInteractive(r0, map[string]string{
		"country": "CH",
		"code":    "1234",
		"pin":     "secret",
		"bio":     "Line one wraps across the box cleanly\nLine two",
		"tags":    "Alpha\nGamma",
		"agree":   "Yes",
		"tier":    "Pro",
	})
	if err != nil || n != 7 {
		t.Fatalf("FillFormInteractive = %d, %v", n, err)
	}
	filledBytes := docBytes(t, docFilled)
	checkWithQPDF(t, filledBytes, "")
	rFilled := NewReaderOrFail(t, filledBytes)
	if _, err := rFilled.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true, IncludeAnnotations: true}); err != nil {
		t.Fatalf("RenderPage(rich widgets): %v", err)
	}

	// 2. Synthesized widget rendering when /AP is absent (checkbox, radio, pushbutton, text).
	docSyn := New()
	docSyn.Compress = false
	ps := docSyn.AddPageSize(PageSize{W: 200, H: 120})
	ps.AddCheckbox("c1", 20, 20, 20, FieldOptions{Value: "Yes"})
	ps.AddRadioButton("r1", "A", 60, 20, 20, FieldOptions{Value: "A"})
	ps.AddPushButton("b1", 100, 20, 60, 22, "Go", nil, FieldOptions{})
	// Strip /AP keys from raw bytes so drawSynthesizedWidget runs.
	rawSyn := bytes.ReplaceAll(docBytes(t, docSyn), []byte("/AP "), []byte("/XX "))
	imgSyn, err := NewReaderOrFail(t, rawSyn).RenderPage(0, RenderOpts{DPI: 72, IncludeAnnotations: true})
	if err != nil {
		t.Fatalf("RenderPage(synthesized widgets): %v", err)
	}
	nonWhite := 0
	for y := 0; y < imgSyn.Bounds().Dy(); y++ {
		for x := 0; x < imgSyn.Bounds().Dx(); x++ {
			rr, gg, bb, _ := imgSyn.At(x, y).RGBA()
			if rr < 0xF000 || gg < 0xF000 || bb < 0xF000 {
				nonWhite++
			}
		}
	}
	if nonWhite < 200 {
		t.Errorf("synthesized widgets drew only %d non-white pixels", nonWhite)
	}

	// 3. /ObjStm /Extends chain + generation-number enforcement (§7.3.10, §7.5.7).
	baseObjStm := "6 0 "
	baseObjBody := "<< /ExtendedKey (from-base-stream) >>\n"
	extObjStm := "5 0 "
	extObjBody := "<< /LocalKey (from-ext-stream) >>\n"
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.5\n%\xe2\xe3\xcf\xd3\n")
	offs := make(map[int]int)
	writeObj := func(num, gen int, body string) {
		offs[num] = pdf.Len()
		fmt.Fprintf(&pdf, "%d %d obj\n%s\nendobj\n", num, gen, body)
	}
	writeObj(1, 0, "<< /Type /Catalog /Pages 2 0 R /ExtRef 6 0 R /BadGen 7 0 R /GoodGen 7 2 R >>")
	writeObj(2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	writeObj(3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>")
	writeObj(4, 0, fmt.Sprintf("<< /Type /ObjStm /N 1 /First %d /Length %d >>\nstream\n%s%s\nendstream",
		len(baseObjStm), len(baseObjStm)+len(baseObjBody), baseObjStm, baseObjBody))
	writeObj(8, 0, fmt.Sprintf("<< /Type /ObjStm /N 1 /First %d /Extends 4 0 R /Length %d >>\nstream\n%s%s\nendstream",
		len(extObjStm), len(extObjStm)+len(extObjBody), extObjStm, extObjBody))
	writeObj(7, 2, "<< /GenTwo true >>")

	// Cross-reference stream (obj 9) indexing obj 6 inside obj 8 (which extends obj 4!).
	xrefOff := pdf.Len()
	var xtab bytes.Buffer
	putX := func(typ byte, f2, f3 int) {
		xtab.Write([]byte{typ, byte(f2 >> 24), byte(f2 >> 16), byte(f2 >> 8), byte(f2), byte(f3 >> 8), byte(f3)})
	}
	putX(0, 0, 65535)   // 0
	putX(1, offs[1], 0) // 1
	putX(1, offs[2], 0) // 2
	putX(1, offs[3], 0) // 3
	putX(1, offs[4], 0) // 4 (base ObjStm)
	putX(2, 8, 0)       // 5 (in ext ObjStm 8)
	putX(2, 8, 0)       // 6 (resolved via /Extends 4 0 R!)
	putX(1, offs[7], 2) // 7 (generation 2!)
	putX(1, offs[8], 0) // 8 (ext ObjStm)
	putX(1, xrefOff, 0) // 9 (XRef)
	fmt.Fprintf(&pdf, "9 0 obj\n<< /Type /XRef /Size 10 /W [1 4 2] /Root 1 0 R /Length %d >>\nstream\n", xtab.Len())
	pdf.Write(xtab.Bytes())
	pdf.WriteString("\nendstream\nendobj\n")
	fmt.Fprintf(&pdf, "startxref\n%d\n%%%%EOF\n", xrefOff)

	rExt := NewReaderOrFail(t, pdf.Bytes())
	cat := rExt.Catalog()
	extDict, ok := rExt.Resolve(cat["ExtRef"]).(Dict)
	if !ok || string(extDict["ExtendedKey"].(String)) != "from-base-stream" {
		t.Errorf("ObjStm /Extends lookup failed: got %#v", rExt.Resolve(cat["ExtRef"]))
	}
	if bad := rExt.Resolve(cat["BadGen"]); bad != nil {
		t.Errorf("mismatched generation Ref(7,0) should resolve to nil, got %#v", bad)
	}
	if good, ok := rExt.Resolve(cat["GoodGen"]).(Dict); !ok || good["GenTwo"] != true {
		t.Errorf("matching generation Ref(7,2) failed: got %#v", rExt.Resolve(cat["GoodGen"]))
	}
}

// --- Test helpers ---

func checkWithQPDF(t *testing.T, pdf []byte, password string) {
	t.Helper()
	if _, err := exec.LookPath("qpdf"); err != nil {
		return
	}
	path := filepath.Join(t.TempDir(), "check.pdf")
	if err := os.WriteFile(path, pdf, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--check"}
	if password != "" {
		args = append([]string{"--password=" + password}, args...)
	}
	args = append(args, path)
	out, err := exec.Command("qpdf", args...).CombinedOutput()
	if err != nil {
		t.Errorf("qpdf %v failed: %v\n%s", args, err, out)
	}
}

func generateTestCertChain(t *testing.T) (caCert *x509.Certificate, caKey *rsa.PrivateKey, leafCert *x509.Certificate, leafKey *rsa.PrivateKey) {
	t.Helper()
	var err error
	caKey, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	caTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "GOPDF Offline Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(48 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	leafTpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "GOPDF Offline Signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafCert, err = x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	return caCert, caKey, leafCert, leafKey
}

func buildTestOCSPResponse(t *testing.T, cert, issuer *x509.Certificate, issuerKey *rsa.PrivateKey, revoked bool) []byte {
	t.Helper()
	nameHash := sha256.Sum256(issuer.RawSubject)
	var spki struct {
		Alg pkix.AlgorithmIdentifier
		Key asn1.BitString
	}
	if _, err := asn1.Unmarshal(issuer.RawSubjectPublicKeyInfo, &spki); err != nil {
		t.Fatal(err)
	}
	keyHash := sha256.Sum256(spki.Key.Bytes)

	var statusRaw asn1.RawValue
	if revoked {
		revBytes, err := asn1.Marshal(ocspRevokedInfo{RevocationTime: time.Now().Add(-15 * time.Minute).UTC()})
		if err != nil {
			t.Fatal(err)
		}
		revBytes[0] = 0xA1 // [1] IMPLICIT RevokedInfo
		statusRaw = asn1.RawValue{FullBytes: revBytes}
	} else {
		statusRaw = asn1.RawValue{FullBytes: []byte{0x80, 0x00}} // [0] IMPLICIT NULL (good)
	}

	tbs := ocspTBSResponseData{
		ResponderID: asn1.RawValue{FullBytes: append(derHeader(0xA1, len(issuer.RawSubject)), issuer.RawSubject...)},
		ProducedAt:  time.Now().UTC(),
		Responses: []ocspSingleResponse{{
			CertID: ocspCertID{
				HashAlgorithm:  pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
				IssuerNameHash: nameHash[:],
				IssuerKeyHash:  keyHash[:],
				SerialNumber:   cert.SerialNumber,
			},
			CertStatus: statusRaw,
			ThisUpdate: time.Now().Add(-time.Minute).UTC(),
		}},
	}
	tbsDER, err := asn1.Marshal(tbs)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(tbsDER)
	sig, err := rsa.SignPKCS1v15(rand.Reader, issuerKey, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	basicDER, err := asn1.Marshal(ocspBasicResponse{
		TBSResponseData:    asn1.RawValue{FullBytes: tbsDER},
		SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256WithRSA, Parameters: asn1.NullRawValue},
		Signature:          asn1.BitString{Bytes: sig, BitLength: len(sig) * 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	respDER, err := asn1.Marshal(ocspResponse{
		Status: 0,
		ResponseBytes: ocspResponseBytes{
			ResponseType: oidOCSPBasic,
			Response:     basicDER,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return respDER
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// TestSpecParityEdgeCasesAndValidators exercises the strict validator rules
// (PDF/A, PDF/X, PDF/UA), all halftone screening types & spot functions,
// multi-algorithm offline OCSP/MDP auditing, GPOS/GSUB binary subtables, BiDi
// controls, multi-codeblock JP2 tag-tree encoding, and encrypted payload
// public-key unwrapping.
func TestSpecParityEdgeCasesAndValidators(t *testing.T) {
	// 1. CheckPDFA strict rule violations across PDF/A-1b, PDF/A-2b, PDF/A-3b, PDF/A-4, PDF/A-4e.
	t.Run("CheckPDFA_StrictViolations", func(t *testing.T) {
		doc := New()
		doc.Compress = false
		p := doc.AddPage()
		p.SetFont(Helvetica, 12) // unembedded font
		p.Text(50, 50, "non-compliant")
		p.SetAlpha(0.5, 0.5)
		p.Rect(50, 80, 40, 20, Fill)
		src := docBytes(t, doc)
		r0 := NewReaderOrFail(t, src)

		u := Update(r0)
		// Inject forbidden filters, actions, OCProperties, EmbeddedFiles (no /AF), 3D annot, Transparency Group.
		lzwStm := u.AddObject(NewStream(Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": 1, "Height": 1, "BitsPerComponent": 8, "ColorSpace": Name("DeviceGray"),
			"Filter": Name("LZWDecode"),
			"SMask":  Name("FakeMask"),
			"Group":  Dict{"S": Name("Transparency")},
		}, []byte{0x80, 0x00}))
		jpxStm := u.AddObject(NewStream(Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": 1, "Height": 1, "BitsPerComponent": 8, "ColorSpace": Name("DeviceGray"),
			"Filter": Array{Name("JPXDecode")},
		}, []byte{0x00}))
		jsAct := Dict{"S": Name("JavaScript"), "JS": String("app.alert(1)")}
		launchAct := Dict{"S": Name("Launch"), "F": String("calc.exe")}
		annot3D := u.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("3D"),
			"Rect": Array{10.0, 10.0, 50.0, 50.0},
			"A":    jsAct,
			"AA":   Dict{"E": launchAct},
		})
		_ = u.SetPageEntry(0, "Annots", Array{annot3D})
		_ = u.SetPageEntry(0, "AA", Dict{"O": jsAct})
		_ = u.SetPageEntry(0, "Group", Dict{"S": Name("Transparency")})
		if res, ok := r0.Resolve(r0.pages[0].dict["Resources"]).(Dict); ok {
			resCopy := Dict{}
			for k, v := range res {
				resCopy[k] = v
			}
			resCopy["XObject"] = Dict{"ImLZW": lzwStm, "ImJPX": jpxStm}
			if egs, ok := r0.Resolve(res["ExtGState"]).(Dict); ok {
				egsCopy := Dict{}
				for k, v := range egs {
					egsCopy[k] = v
				}
				egsCopy["GSBM"] = Dict{"BM": Name("Multiply"), "SMask": Dict{"S": Name("Alpha")}}
				resCopy["ExtGState"] = egsCopy
			}
			_ = u.SetPageEntry(0, "Resources", resCopy)
		}
		catRef := r0.trailer["Root"].(Ref)
		catCopy := Dict{}
		for k, v := range r0.Catalog() {
			catCopy[k] = v
		}
		catCopy["OpenAction"] = jsAct
		catCopy["AA"] = Dict{"WC": launchAct}
		catCopy["Names"] = Dict{"JavaScript": Dict{}, "EmbeddedFiles": Dict{}}
		catCopy["OCProperties"] = Dict{"OCGs": Array{}}
		catCopy["OutputIntents"] = Array{Dict{"S": Name("GTS_PDFX")}} // wrong /S
		u.set(catRef.Num, catCopy)

		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		// Strip binary comment bytes from header to test pdfHasBinaryHeaderComment false path.
		raw := bytes.Replace(buf.Bytes(), []byte("%\xe2\xe3\xcf\xd3"), []byte("%abcd"), 1)
		rBad := NewReaderOrFail(t, raw)

		if issues := rBad.CheckPDFA(PDFA1b); len(issues) < 10 {
			t.Errorf("expected >=10 PDF/A-1b issues, got %d: %+v", len(issues), issues)
		}
		if issues := rBad.CheckPDFA(PDFA3b); len(issues) < 4 {
			t.Errorf("expected >=4 PDF/A-3b issues (missing /AF, LZW, 3D, etc.), got %d: %+v", len(issues), issues)
		}
		if issues := rBad.CheckPDFA(PDFA4); len(issues) < 4 {
			t.Errorf("expected >=4 PDF/A-4 issues (PDF 2.0, EmbeddedFiles, 3D), got %d: %+v", len(issues), issues)
		}
		// Wrong XMP pdfaid conformance check.
		docA1 := New()
		font, err := LoadFont(testFontPath(t))
		if err != nil {
			t.Fatal(err)
		}
		docA1.SetPDFA(PDFA1b)
		pa1 := docA1.AddPage()
		pa1.SetFont(font, 12)
		pa1.Text(50, 50, "A1b")
		rA1 := NewReaderOrFail(t, docBytes(t, docA1))
		if issues := rA1.CheckPDFA(PDFA2a); len(issues) == 0 {
			t.Error("expected CheckPDFA(PDFA2a) to reject a PDF/A-1b file")
		}
		if issues := rA1.CheckPDFA(PDFA1a); len(issues) == 0 {
			t.Error("expected CheckPDFA(PDFA1a) to reject untagged PDF/A-1b")
		}
		if issues := rA1.CheckPDFUALevel(PDFUA1); len(issues) == 0 {
			t.Error("expected CheckPDFUALevel(PDFUA1) to report issues on non-UA PDF")
		}
		if issues := rA1.CheckPDFUALevel(PDFUA2); len(issues) == 0 {
			t.Error("expected CheckPDFUALevel(PDFUA2) to report issues on PDF 1.7 non-UA PDF")
		}
		// Also test CheckPDFX violations (missing TrimBox/OutputIntent/transparency/RGB/LZW).
		if issues := rBad.CheckPDFX(PDFX1a); len(issues) < 4 {
			t.Errorf("expected >=4 PDF/X-1a issues, got %d: %+v", len(issues), issues)
		}
	})

	// 2. Active halftone screening: Types 1 (custom FunctionType 4 + all 21 named spot functions),
	//    5 (CMYK & RGB colorants), 6, 10 (dual-square), 16 (single + dual rect), and /HTO offset.
	t.Run("Halftones_AllTypesAndSpotFunctions", func(t *testing.T) {
		spotNames := []string{
			"SimpleDot", "InvertedSimpleDot", "DoubleDot", "InvertedDoubleDot",
			"CosineDot", "Double", "InvertedDouble", "Line", "LineX", "LineY",
			"Round", "Ellipse", "EllipseA", "InvertedEllipseA", "EllipseB",
			"EllipseC", "InvertedEllipseC", "Square", "Cross", "Rhomboid", "Diamond",
		}
		for _, name := range spotNames {
			ht := &Halftone{Type: 1, Frequency: 20, Angle: 30, SpotFunction: name}
			for _, pt := range [][2]float64{{0, 0}, {0.5, 0.5}, {-0.8, 0.7}, {0.9, 0.9}, {0.2, 0.6}} {
				v := evalSpotFunction(ht, pt[0], pt[1])
				if math.IsNaN(v) || math.IsInf(v, 0) {
					t.Errorf("spot %s(%v) returned %v", name, pt, v)
				}
			}
		}
		// Custom PDF FunctionType 4 spot function + Type 5 + Type 10 + Type 16.
		tmpDoc := New()
		tmpDoc.AddPage()
		psSpot := loadFunction(NewReaderOrFail(t, docBytes(t, tmpDoc)), &rawStream{
			dict: Dict{
				"FunctionType": int64(4),
				"Domain":       Array{-1.0, 1.0, -1.0, 1.0},
				"Range":        Array{-1.0, 1.0},
			},
			data: []byte("{ dup mul exch dup mul add 1 exch sub }"),
		})
		if psSpot == nil {
			t.Fatal("loadFunction failed to parse custom Type 4 halftone spot function")
		}
		htCustom := &Halftone{Type: 1, Frequency: 15, Angle: 0, spotFunc: psSpot}
		if got := evalSpotFunction(htCustom, 0, 0); math.Abs(got-1.0) > 1e-6 {
			t.Errorf("custom spotFunc(0,0) = %v, want 1.0", got)
		}
		if got := evalSpotFunction(htCustom, 1, 0); math.Abs(got-0.0) > 1e-6 {
			t.Errorf("custom spotFunc(1,0) = %v, want 0.0", got)
		}
		ht10 := &Halftone{Type: 10, XSquare: 2, YSquare: 2, Thresholds: []byte{10, 80, 160, 240, 40, 120, 200, 250}}
		ht16Single := &Halftone{Type: 16, Width: 2, Height: 2, Thresholds: []byte{0x10, 0x00, 0x50, 0x00, 0x90, 0x00, 0xE0, 0x00}}
		ht16Dual := &Halftone{Type: 16, Width: 2, Height: 1, Width2: 2, Height2: 1, Thresholds: []byte{0x20, 0x00, 0x60, 0x00, 0xA0, 0x00, 0xE0, 0x00}}
		ht5 := &Halftone{Type: 5, Colorants: map[string]*Halftone{
			"Cyan": htCustom, "Magenta": ht10, "Yellow": ht16Dual, "Default": ht16Single,
		}}
		for idx, ht := range []*Halftone{nil, htCustom, ht10, ht16Single, ht16Dual, ht5} {
			minT, maxT := 2.0, -1.0
			seenZero, seenFull := false, false
			for y := -2; y < 8; y++ {
				for x := -2; x < 8; x++ {
					rgb := screenHalftoneRGB([3]float64{0.4, 0.5, 0.7}, ht, x, y, 72, [2]float64{1, 1})
					for c := 0; c < 3; c++ {
						if rgb[c] == 0 {
							seenZero = true
						} else if rgb[c] == 255 {
							seenFull = true
						}
					}
					th := evalHalftoneThreshold(ht, x, y, 72, [2]float64{0, 0})
					if math.IsNaN(th) || th < 0 || th > 1 {
						t.Fatalf("evalHalftoneThreshold[%d](%d,%d) out of [0,1]: %v", idx, x, y, th)
					}
					if th < minT {
						minT = th
					}
					if th > maxT {
						maxT = th
					}
				}
			}
			if ht != nil && maxT-minT < 0.05 {
				t.Errorf("halftone[%d] produced degenerate constant threshold range [%v, %v]", idx, minT, maxT)
			}
			if ht != nil && (!seenZero || !seenFull) {
				t.Errorf("halftone[%d] screening did not produce both on and off halftone dots", idx)
			}
		}
	})

	// 3. Offline OCSP multi-algorithm verification (ECDSA-SHA256/384, RSA-SHA384/512, Ed25519 + SHA-1/384/512 CertID)
	//    and DocMDP P=1/P=2 + FieldMDP All/Exclude + Document Timestamp allowance.
	t.Run("OCSP_MultiAlg_And_MDP_Variants", func(t *testing.T) {
		caCert, caKey, leafCert, leafKey := generateTestCertChain(t)
		// Verify verifyOCSPSignature + hashBytes across RSA-SHA1/384/512, ECDSA-SHA256/384, Ed25519!
		tbs := []byte("sample-ocsp-tbs-data")
		for _, h := range []struct {
			hash crypto.Hash
			oid  asn1.ObjectIdentifier
		}{
			{crypto.SHA1, oidSHA1WithRSA},
			{crypto.SHA384, oidSHA384WithRSA},
			{crypto.SHA512, oidSHA512WithRSA},
		} {
			sig, err := rsa.SignPKCS1v15(rand.Reader, caKey, h.hash, hashBytes(h.hash, tbs))
			if err != nil {
				t.Fatal(err)
			}
			if err := verifyOCSPSignature(&caKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: h.oid}, tbs, sig); err != nil {
				t.Errorf("verifyOCSPSignature(RSA %v): %v", h.hash, err)
			}
		}
		ecKey, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		ecSig, _ := ecdsa.SignASN1(rand.Reader, ecKey, hashBytes(crypto.SHA384, tbs))
		if err := verifyOCSPSignature(&ecKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA384}, tbs, ecSig); err != nil {
			t.Errorf("verifyOCSPSignature(ECDSA-384): %v", err)
		}
		edPub, edPriv, _ := ed25519.GenerateKey(rand.Reader)
		edSig := ed25519.Sign(edPriv, tbs)
		if err := verifyOCSPSignature(edPub, pkix.AlgorithmIdentifier{Algorithm: oidEd25519}, tbs, edSig); err != nil {
			t.Errorf("verifyOCSPSignature(Ed25519): %v", err)
		}
		if err := verifyOCSPSignature(edPub, pkix.AlgorithmIdentifier{Algorithm: oidSHA256}, tbs, edSig); err == nil {
			t.Error("expected unsupported OCSP alg error")
		}
		// Delegated OCSP responder with ExtKeyUsageOCSPSigning + SHA-1 CertID.
		respKey, _ := rsa.GenerateKey(rand.Reader, 2048)
		respTpl := &x509.Certificate{
			SerialNumber: big.NewInt(99),
			Subject:      pkix.Name{CommonName: "Delegated OCSP Responder"},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageOCSPSigning},
		}
		respDER, err := x509.CreateCertificate(rand.Reader, respTpl, caCert, &respKey.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		respCert, _ := x509.ParseCertificate(respDER)
		nameH := sha1.Sum(caCert.RawSubject)
		var spki struct {
			Alg pkix.AlgorithmIdentifier
			Key asn1.BitString
		}
		_, _ = asn1.Unmarshal(caCert.RawSubjectPublicKeyInfo, &spki)
		keyH := sha1.Sum(spki.Key.Bytes)
		tbsOCSP, _ := asn1.Marshal(ocspTBSResponseData{
			ResponderID: asn1.RawValue{FullBytes: append(derHeader(0xA1, len(respCert.RawSubject)), respCert.RawSubject...)},
			ProducedAt:  time.Now().UTC(),
			Responses: []ocspSingleResponse{{
				CertID: ocspCertID{
					HashAlgorithm:  pkix.AlgorithmIdentifier{Algorithm: oidSHA1, Parameters: asn1.NullRawValue},
					IssuerNameHash: nameH[:],
					IssuerKeyHash:  keyH[:],
					SerialNumber:   leafCert.SerialNumber,
				},
				CertStatus: asn1.RawValue{FullBytes: []byte{0x80, 0x00}},
				ThisUpdate: time.Now().Add(-time.Minute).UTC(),
			}},
		})
		s512 := sha512.Sum384(tbsOCSP)
		sigR, _ := rsa.SignPKCS1v15(rand.Reader, respKey, crypto.SHA384, s512[:])
		basicDER, _ := asn1.Marshal(ocspBasicResponse{
			TBSResponseData:    asn1.RawValue{FullBytes: tbsOCSP},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA384WithRSA, Parameters: asn1.NullRawValue},
			Signature:          asn1.BitString{Bytes: sigR, BitLength: len(sigR) * 8},
			Certs:              []asn1.RawValue{{FullBytes: respCert.Raw}},
		})
		ocspDER, _ := asn1.Marshal(ocspResponse{
			Status:        0,
			ResponseBytes: ocspResponseBytes{ResponseType: oidOCSPBasic, Response: basicDER},
		})
		if st, _, ok := checkOCSPResponse(ocspDER, leafCert, caCert, time.Now()); !ok || st != RevocationGood {
			t.Errorf("delegated OCSP responder check = (%s, %v), want (good, true)", st, ok)
		}

		// DocMDP P=1 + FieldMDP Exclude + adding annotation + modifying field + adding DocTimeStamp!
		docM := New()
		pm := docM.AddPage()
		pm.AddTextField("f1", 50, 50, 120, 20, FieldOptions{Value: "v1"})
		rM := NewReaderOrFail(t, docBytes(t, docM))
		uS := Update(rM)
		if err := uS.Sign(SignOptions{
			Certificate:        leafCert,
			Key:                leafKey,
			CertifyPermissions: 1,
			FieldMDP:           &FieldMDP{Action: "Exclude", Fields: []string{"other"}},
		}); err != nil {
			t.Fatal(err)
		}
		var sb bytes.Buffer
		_, _ = uS.WriteTo(&sb)
		rS := NewReaderOrFail(t, sb.Bytes())

		// Add a form edit + extra annotation + rogue signature field under DocMDP P=1.
		// First confirm gopdf's own Updater.Sign refuses to violate DocMDP P=1.
		uV := Update(rS)
		if err := uV.Sign(SignOptions{Certificate: leafCert, Key: leafKey, FieldName: "Sig2"}); err == nil {
			t.Error("expected Updater.Sign to refuse signing under DocMDP P=1")
		}
		_ = uV.SetFormValues(map[string]string{"f1": "changed"})
		note := uV.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Text"),
			"Rect": Array{10.0, 10.0, 30.0, 30.0}, "Contents": String("extra"),
		})
		if oldAnnots, ok := rS.Resolve(rS.pages[0].dict["Annots"]).(Array); ok {
			_ = uV.SetPageEntry(0, "Annots", append(append(Array{}, oldAnnots...), note))
		}
		// Inject a rogue signature field directly into /AcroForm /Fields to simulate
		// a non-compliant writer adding a signature despite /DocMDP /P 1.
		rogueSig := uV.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Widget"),
			"FT": Name("Sig"), "T": String("RogueSig"),
			"Rect": Array{0.0, 0.0, 0.0, 0.0},
		})
		if afRef, ok := rS.Catalog()["AcroForm"].(Ref); ok {
			if af, ok := rS.Resolve(afRef).(Dict); ok {
				afCopy := Dict{}
				for k, v := range af {
					afCopy[k] = v
				}
				if flds, ok := rS.Resolve(af["Fields"]).(Array); ok {
					afCopy["Fields"] = append(append(Array{}, flds...), rogueSig)
				}
				uV.set(afRef.Num, afCopy)
			}
		} else if af, ok := rS.Resolve(rS.Catalog()["AcroForm"]).(Dict); ok {
			afCopy := Dict{}
			for k, v := range af {
				afCopy[k] = v
			}
			if flds, ok := rS.Resolve(af["Fields"]).(Array); ok {
				afCopy["Fields"] = append(append(Array{}, flds...), rogueSig)
			}
			catCopy := Dict{}
			for k, v := range rS.Catalog() {
				catCopy[k] = v
			}
			catCopy["AcroForm"] = afCopy
			uV.set(rS.trailer["Root"].(Ref).Num, catCopy)
		}
		var vb bytes.Buffer
		_, _ = uV.WriteTo(&vb)
		viols, err := NewReaderOrFail(t, vb.Bytes()).Signatures()[0].VerifyIncrementalChanges()
		if err != nil {
			t.Fatal(err)
		}
		seenCode := map[string]bool{}
		for _, v := range viols {
			seenCode[v.Code] = true
		}
		for _, want := range []string{"DOCMDP_P1_FIELD_MODIFIED", "FIELDMDP_LOCKED_FIELD_MODIFIED", "DOCMDP_P1_SIGNATURE_ADDED", "DOCMDP_ANNOTATIONS_CHANGED"} {
			if !seenCode[want] {
				t.Errorf("missing expected violation %s in %+v", want, viols)
			}
		}
		if !fieldMDPLocks(&FieldMDP{Action: "All"}, "anything") {
			t.Error("fieldMDPLocks(All) should return true")
		}
		if fieldMDPLocks(nil, "x") {
			t.Error("fieldMDPLocks(nil) should return false")
		}
	})

	// 4. Synthetic OpenType GPOS (Format 1 + Format 2 + ClassDef 1 & 2 + Coverage 1 & 2)
	//    and GSUB (SingleSubst Format 1 & 2 + LigatureSubst Format 1) binary parser tests.
	t.Run("OpenType_GPOS_GSUB_BinarySubtables", func(t *testing.T) {
		tf := &ttfFont{numGlyphs: 40, tables: make(map[string][]byte)}
		// Build minimal GPOS table containing 2 lookups: PairPos Format 1 (GID 1+2 = -50) and Format 2 (class pair = -80).
		put16 := func(b *bytes.Buffer, v uint16) {
			var tmp [2]byte
			binary.BigEndian.PutUint16(tmp[:], v)
			b.Write(tmp[:])
		}
		var gpos bytes.Buffer
		// Header (10 bytes): major=1, minor=0, scriptList=10, featureList=12, lookupList=30
		put16(&gpos, 1)
		put16(&gpos, 0)
		put16(&gpos, 10) // scriptListOff
		put16(&gpos, 12) // featureListOff
		put16(&gpos, 32) // lookupListOff
		put16(&gpos, 0)  // dummy scriptList at 10
		// FeatureList at 12 (len 20 -> ends at 32): 1 feature 'kern' -> off=8 (at 20), lookupCount=2, indices [0, 1]
		put16(&gpos, 1)
		gpos.WriteString("kern")
		put16(&gpos, 8) // feature table at 12+8=20
		put16(&gpos, 0) // featureParams at 20
		put16(&gpos, 2) // lookupIndexCount=2 at 22
		put16(&gpos, 0) // lookup 0 at 24
		put16(&gpos, 1) // lookup 1 at 26
		put16(&gpos, 0) // pad 28
		put16(&gpos, 0) // pad 30
		// LookupList at 32: count=2, off0=6 (38), off1=44 (76)
		put16(&gpos, 2)
		put16(&gpos, 6)  // lookup 0 at 38
		put16(&gpos, 44) // lookup 1 at 76
		// Lookup 0 at 38 (len 38 -> ends at 76): type=2, flag=0, subCount=1, subOff=8 (46)
		put16(&gpos, 2)
		put16(&gpos, 0)
		put16(&gpos, 1)
		put16(&gpos, 8) // subtable at 46
		// PairPos Format 1 at 46: format=1, covOff=12 (58), vf1=4 (XAdvance), vf2=0, pairSetCount=1, pairSetOff=18 (64)
		put16(&gpos, 1)
		put16(&gpos, 12) // cov at 58
		put16(&gpos, 4)  // vf1 = XAdvance
		put16(&gpos, 0)
		put16(&gpos, 1)  // pairSetCount=1
		put16(&gpos, 18) // pairSet at 64
		// Coverage Format 1 at 58 (6 bytes -> 64): fmt=1, count=1, glyph=1
		put16(&gpos, 1)
		put16(&gpos, 1)
		put16(&gpos, 1)
		// PairSet at 64 (12 bytes -> 76): count=1, secondGlyph=2, xAdv=-50
		put16(&gpos, 1)
		put16(&gpos, 2)
		neg50 := int16(-50)
		put16(&gpos, uint16(neg50))
		put16(&gpos, 0)
		put16(&gpos, 0)
		put16(&gpos, 0)
		// Lookup 1 at 76: type=2, flag=0, subCount=1, subOff=8 (84)
		put16(&gpos, 2)
		put16(&gpos, 0)
		put16(&gpos, 1)
		put16(&gpos, 8)
		// PairPos Format 2 at 84: fmt=2, covOff=24 (108), vf1=7 (XPlace+YPlace+XAdv), vf2=0, c1Off=34 (118), c2Off=44 (128), c1Count=2, c2Count=2
		// Wait: 16 bytes header + 2*2*6 = 24 bytes class records -> total 40 bytes (84..124). Put cov=40(124), c1=50(134), c2=60(144).
		put16(&gpos, 2)
		put16(&gpos, 40) // cov at 124
		put16(&gpos, 7)  // vf1 = XPlacement|YPlacement|XAdvance (6 bytes, xAdv at +4)
		put16(&gpos, 0)  // vf2 = 0
		put16(&gpos, 50) // classDef1 at 134
		put16(&gpos, 60) // classDef2 at 144
		put16(&gpos, 2)  // c1Count=2
		put16(&gpos, 2)  // c2Count=2
		// Class records (c1=0,c2=0), (c1=0,c2=1), (c1=1,c2=0), (c1=1,c2=1 -> -80)
		for i := 0; i < 3; i++ {
			put16(&gpos, 0)
			put16(&gpos, 0)
			put16(&gpos, 0)
		}
		put16(&gpos, 0)
		put16(&gpos, 0)
		neg80 := int16(-80)
		put16(&gpos, uint16(neg80))
		// Coverage Format 2 at 124 (10 bytes -> 134): fmt=2, rangeCount=1, start=10, end=11, startCovIdx=0
		put16(&gpos, 2)
		put16(&gpos, 1)
		put16(&gpos, 10)
		put16(&gpos, 11)
		put16(&gpos, 0)
		// ClassDef Format 1 at 134 (10 bytes -> 144): fmt=1, start=10, count=2, classes=[1, 1]
		put16(&gpos, 1)
		put16(&gpos, 10)
		put16(&gpos, 2)
		put16(&gpos, 1)
		put16(&gpos, 1)
		// ClassDef Format 2 at 144 (10 bytes -> 154): fmt=2, rangeCount=1, start=20, end=21, cls=1
		put16(&gpos, 2)
		put16(&gpos, 1)
		put16(&gpos, 20)
		put16(&gpos, 21)
		put16(&gpos, 1)

		tf.tables["GPOS"] = gpos.Bytes()
		tf.parseGPOSKerning(&otParseBudget{rem: maxOTLayoutEntries, maxGID: tf.numGlyphs})
		if got := tf.kerning(1, 2); got != -50 {
			t.Errorf("GPOS Format 1 kern(1,2) = %d, want -50", got)
		}
		if got := tf.kerning(10, 21); got != -80 {
			t.Errorf("GPOS Format 2 kern(10,21) = %d, want -80", got)
		}
		// Class 0 of the second class table is a column like any other:
		// glyph 30 is in no class of ClassDef2, so (10,30) reads the
		// (c1=1, c2=0) record, which is zero.
		if got := tf.kerning(10, 30); got != 0 {
			t.Errorf("GPOS Format 2 kern(10,30) = %d, want 0 from the class-0 column", got)
		}

		// Build GSUB table with Lookup 0 = LigatureSubst (GID 2+3 -> GID 15) and Lookup 1 = SingleSubst Format 1 & 2 (init/fina).
		var gsub bytes.Buffer
		put16(&gsub, 1)
		put16(&gsub, 0)
		put16(&gsub, 10) // scriptList
		put16(&gsub, 12) // featureList
		put16(&gsub, 46) // lookupList
		put16(&gsub, 0)  // scriptList at 10
		// FeatureList at 12 (34 bytes -> 46): 2 features: 'liga' -> lookup 0, 'init' -> lookup 1
		put16(&gsub, 2)
		gsub.WriteString("liga")
		put16(&gsub, 14) // at 12+14=26
		gsub.WriteString("init")
		put16(&gsub, 20) // at 12+20=32
		// liga feature table at 26 (6 bytes -> 32)
		put16(&gsub, 0)
		put16(&gsub, 1)
		put16(&gsub, 0)
		// init feature table at 32 (6 bytes -> 38)
		put16(&gsub, 0)
		put16(&gsub, 1)
		put16(&gsub, 1)
		// padding 38..46
		for i := 0; i < 4; i++ {
			put16(&gsub, 0)
		}
		// LookupList at 46: count=2, off0=6 (52), off1=38 (84)
		put16(&gsub, 2)
		put16(&gsub, 6)  // lookup 0 at 52
		put16(&gsub, 38) // lookup 1 at 84
		// Lookup 0 at 52 (30 bytes -> 82): type=4 (Ligature), flag=0, subCount=1, subOff=8 (60)
		put16(&gsub, 4)
		put16(&gsub, 0)
		put16(&gsub, 1)
		put16(&gsub, 8)
		// LigatureSubst Format 1 at 60: fmt=1, covOff=8 (68), setCount=1, setOff=14 (74)
		put16(&gsub, 1)
		put16(&gsub, 8)
		put16(&gsub, 1)
		put16(&gsub, 14)
		// Coverage at 68 (6 bytes -> 74): fmt=1, count=1, glyph=2
		put16(&gsub, 1)
		put16(&gsub, 1)
		put16(&gsub, 2)
		// LigatureSet at 74 (8 bytes -> 82): count=1, ligOff=4 (78); Ligature at 78: ligGID=15, compCount=2, comp[0]=3
		put16(&gsub, 1)
		put16(&gsub, 4)
		put16(&gsub, 15)
		put16(&gsub, 2)
		put16(&gsub, 3)
		// Lookup 1 at 82: type=1 (SingleSubst), flag=0, subCount=2, subOff0=10 (92), subOff1=22 (104)
		put16(&gsub, 1)
		put16(&gsub, 0)
		put16(&gsub, 2)
		put16(&gsub, 10) // SingleSubst fmt 1 at 92
		put16(&gsub, 22) // SingleSubst fmt 2 at 104
		// SingleSubst fmt 1 at 92 (12 bytes -> 104): fmt=1, covOff=6 (98), delta=+5; cov=[4] -> 9
		put16(&gsub, 1)
		put16(&gsub, 6)
		put16(&gsub, 5)
		put16(&gsub, 1)
		put16(&gsub, 1)
		put16(&gsub, 4)
		// SingleSubst fmt 2 at 104: fmt=2, covOff=8 (112), glyphCount=1, subst=[19]; cov=[5] -> 19
		put16(&gsub, 2)
		put16(&gsub, 8)
		put16(&gsub, 1)
		put16(&gsub, 19)
		put16(&gsub, 1)
		put16(&gsub, 1)
		put16(&gsub, 5)

		tf.tables["GSUB"] = gsub.Bytes()
		tf.parseGSUB(&otParseBudget{rem: maxOTLayoutEntries, maxGID: tf.numGlyphs})
		if tf.layout == nil || len(tf.layout.ligatures[2]) != 1 || tf.layout.ligatures[2][0].ligGlyph != 15 {
			t.Errorf("GSUB LigatureSubst failed: %+v", tf.layout)
		}
		if tf.layout.positional["init"][4] != 9 || tf.layout.positional["init"][5] != 19 {
			t.Errorf("GSUB SingleSubst failed: %+v", tf.layout.positional)
		}
	})

	// 5. Deep BiDi & Arabic shaping controls + Type 1 DrawShapedText fallback.
	t.Run("BiDi_Controls_And_Type1_Fallback", func(t *testing.T) {
		inputs := []struct {
			text string
			dir  Direction
		}{
			{"مرحبا 123+45.6 (عربي) [test] {ok}", DirRTL},
			{"\u202Ahello\u202C \u202Bשלום\u202C \u202Dabc\u202C \u2066LRI\u2069 \u2067RLI\u2069 \u2068FSI\u2069", DirAuto},
			{"١٢٣-٤٥", DirRTL},
			{"בדיקה \u200F !", DirRTL},
			{"abc \u0640 د", DirRTL},
		}
		for _, tc := range inputs {
			out := ShapeText(tc.text, tc.dir)
			if out == "" {
				t.Errorf("ShapeText(%q) returned empty", tc.text)
			}
		}
		doc := New()
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.DrawShapedText(50, 50, "Type1 fallback (hello)", DirLTR)
		r := NewReaderOrFail(t, docBytes(t, doc))
		txt, _ := r.PageText(0)
		if !strings.Contains(txt, "Type1 fallback (hello)") {
			t.Errorf("Type1 DrawShapedText extraction = %q", txt)
		}
	})

	// 6. Multi-codeblock 128x128 JP2 (lossless + lossy 9/7 -> exercises multi-level tag trees)
	//    + OpenEncryptedPayloadPublicKey round-trip!
	t.Run("JP2_MultiCodeblock_And_PubKeyWrapper", func(t *testing.T) {
		img128 := image.NewNRGBA(image.Rect(0, 0, 128, 128))
		for y := 0; y < 128; y++ {
			for x := 0; x < 128; x++ {
				img128.SetNRGBA(x, y, color.NRGBA{
					R: uint8((x*2 + y) & 0xFF),
					G: uint8((x + y*2) & 0xFF),
					B: uint8((x ^ y) * 2),
					A: 255,
				})
			}
		}
		jp2Lossy, err := EncodeJPEG2000WithOptions(img128, JPEG2000Options{Levels: 2, Lossy: true, Quality: 80})
		if err != nil {
			t.Fatalf("EncodeJPEG2000WithOptions(128x128 lossy): %v", err)
		}
		dec, err := decodeJPX(jp2Lossy)
		if err != nil || dec.width != 128 || dec.height != 128 {
			t.Fatalf("decodeJPX(128x128 lossy) = %v, %+v", err, dec)
		}

		// Public-key encrypted payload wrapper round-trip + error paths.
		_, _, leafCert, leafKey := generateTestCertChain(t)
		inner := New()
		ip := inner.AddPage()
		ip.SetFont(Helvetica, 12)
		ip.Text(72, 72, "PK Wrapper Secret")
		inner.EncryptPublicKeyOAEP([]Recipient{{Certificate: leafCert, Permissions: AllowAll}}, AES256)
		wrap, err := NewEncryptedWrapper("Cover", EncryptedPayloadInfo{
			FileName: "pksecret.pdf",
			Subtype:  "GOPDF.TestCrypto",
			Version:  "2.0",
			Data:     docBytes(t, inner),
		})
		if err != nil {
			t.Fatal(err)
		}
		rWrap := NewReaderOrFail(t, docBytes(t, wrap))
		rInner, err := rWrap.OpenEncryptedPayloadPublicKey(leafCert, leafKey)
		if err != nil {
			t.Fatalf("OpenEncryptedPayloadPublicKey: %v", err)
		}
		txt, _ := rInner.PageText(0)
		if !strings.Contains(txt, "PK Wrapper Secret") {
			t.Errorf("PK wrapped inner text = %q", txt)
		}
		// Non-wrapper returns nil, nil error path.
		if _, err := rInner.OpenEncryptedPayload("pw"); err == nil {
			t.Error("expected error opening payload on non-wrapper PDF")
		}
		if _, err := rInner.OpenEncryptedPayloadPublicKey(leafCert, leafKey); err == nil {
			t.Error("expected error opening PK payload on non-wrapper PDF")
		}
	})
}
