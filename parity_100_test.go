package gopdf

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUncoloredTilingPatternsAndExactTensorPatch(t *testing.T) {
	// 1. Uncoloured (/PaintType 2) tiling pattern: same pattern cell painted red, blue, and green-stroked!
	doc := New()
	doc.SetPageSize(PageSize{W: 200, H: 120})
	pat := doc.NewUncoloredTilingPattern(20, 20, func(cell *Page) {
		// No colour operators inside PaintType 2 cell — geometry inherits caller's scn/SCN colour.
		cell.Rect(0, 0, 12, 20, Fill)
	})
	p := doc.AddPage()
	// Left box [0..100, 0..80]: red stripes via PaintType 2 fill.
	p.SetFillUncoloredPattern(pat, RGB(220, 20, 20))
	p.Rect(0, 0, 100, 80, Fill)
	// Right box [100..200, 0..80]: blue stripes via PaintType 2 fill.
	p.SetFillUncoloredPattern(pat, RGB(20, 50, 220))
	p.Rect(100, 0, 100, 80, Fill)
	// Bottom line y=100: green stripes via PaintType 2 stroke!
	p.SetStrokeUncoloredPattern(pat, RGB(20, 180, 40))
	p.SetLineWidth(20)
	p.Line(0, 100, 200, 100)

	pdfBytes := docBytes(t, doc)
	img, err := NewReaderOrFail(t, pdfBytes).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage PaintType 2: %v", err)
	}
	check := func(label string, x, y int, wantR, wantG, wantB uint8) {
		t.Helper()
		r, g, b, _ := img.At(x, y).RGBA()
		r8, g8, b8 := uint8(r>>8), uint8(g>>8), uint8(b>>8)
		diff := func(a, b uint8) int {
			d := int(a) - int(b)
			if d < 0 {
				return -d
			}
			return d
		}
		if diff(r8, wantR) > 15 || diff(g8, wantG) > 15 || diff(b8, wantB) > 15 {
			t.Errorf("%s (%d,%d) = rgb(%d,%d,%d), want ~rgb(%d,%d,%d)", label, x, y, r8, g8, b8, wantR, wantG, wantB)
		}
	}
	check("red stripe", 6, 40, 220, 20, 20)
	check("red gap", 16, 40, 255, 255, 255)
	check("blue stripe", 106, 40, 20, 50, 220)
	check("blue gap", 116, 40, 255, 255, 255)
	check("green stroked stripe", 6, 100, 20, 180, 40)
	check("green stroked gap", 16, 100, 255, 255, 255)

	// Cross-check PaintType 2 against Poppler pdftoppm!
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		inPath := filepath.Join(dir, "pat2.pdf")
		outPrefix := filepath.Join(dir, "page")
		if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(pdftoppm, "-png", "-r", "72", inPath, outPrefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm PaintType 2 failed: %v\n%s", err, out)
		}
		f, err := os.Open(outPrefix + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		popImg, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, pt := range [][2]int{{6, 40}, {16, 40}, {106, 40}, {116, 40}, {6, 100}, {16, 100}} {
			r1, g1, b1, _ := img.At(pt[0], pt[1]).RGBA()
			r2, g2, b2, _ := popImg.At(pt[0], pt[1]).RGBA()
			d := func(a, b uint32) int {
				x := int(a>>8) - int(b>>8)
				if x < 0 {
					return -x
				}
				return x
			}
			if d(r1, r2) > 10 || d(g1, g2) > 10 || d(b1, b2) > 10 {
				t.Errorf("PaintType 2 Poppler diff at (%d,%d): gopdf=rgb(%d,%d,%d) vs poppler=rgb(%d,%d,%d)",
					pt[0], pt[1], r1>>8, g1>>8, b1>>8, r2>>8, g2>>8, b2>>8)
			}
		}
	}

	// 2. Exact Type 7 Tensor-Product Patch: boundary is [10..90]x[10..90],
	//    but all 4 interior control points are pulled to x=260!
	//    A Coons approximation stays strictly inside x<=90 (leaving (135,50) white),
	//    while the exact bicubic tensor-product surface bulges past x=150!
	docT := New()
	docT.SetPageSize(PageSize{W: 200, H: 100})
	pt := docT.AddPage()
	lerp := func(a, b, f float64) float64 { return a + (b-a)*f }
	pts16 := [16][2]float64{
		{10, 10}, {10, lerp(10, 90, 1.0/3)}, {10, lerp(10, 90, 2.0/3)}, {10, 90},
		{lerp(10, 90, 1.0/3), 90}, {lerp(10, 90, 2.0/3), 90}, {90, 90},
		{90, lerp(90, 10, 1.0/3)}, {90, lerp(90, 10, 2.0/3)}, {90, 10},
		{lerp(90, 10, 1.0/3), 10}, {lerp(90, 10, 2.0/3), 10},
		// 4 interior control points pulled dramatically to the right (x=260):
		{260, 35}, {260, 65}, {260, 65}, {260, 35},
	}
	if err := pt.PaintTensorPatchMesh([]TensorPatch{{
		Points: pts16,
		Colors: [4]Color{RGB(220, 20, 20), RGB(220, 20, 20), RGB(20, 20, 220), RGB(20, 20, 220)},
	}}); err != nil {
		t.Fatalf("PaintTensorPatchMesh bulging: %v", err)
	}
	tBytes := docBytes(t, docT)
	tImg, err := NewReaderOrFail(t, tBytes).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage exact tensor patch: %v", err)
	}
	// At (135, 50) — well outside the [10..90] boundary — exact bicubic surface MUST be painted (non-white)!
	tr, tg, tb, _ := tImg.At(135, 50).RGBA()
	if tr>>8 > 230 && tg>>8 > 230 && tb>>8 > 230 {
		t.Fatalf("Type 7 tensor bulge at (135,50) is white — interior control points were ignored!")
	}
	// Cross-check exact Type 7 bulge against Poppler pdftoppm!
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		inPath := filepath.Join(dir, "tensor7.pdf")
		outPrefix := filepath.Join(dir, "page")
		if err := os.WriteFile(inPath, tBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(pdftoppm, "-png", "-r", "72", inPath, outPrefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm tensor7 failed: %v\n%s", err, out)
		}
		f, err := os.Open(outPrefix + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		popImg, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, pt := range [][2]int{{50, 50}, {120, 50}, {135, 50}, {190, 50}} {
			r1, g1, b1, _ := tImg.At(pt[0], pt[1]).RGBA()
			r2, g2, b2, _ := popImg.At(pt[0], pt[1]).RGBA()
			d := func(a, b uint32) int {
				x := int(a>>8) - int(b>>8)
				if x < 0 {
					return -x
				}
				return x
			}
			if d(r1, r2) > 25 || d(g1, g2) > 25 || d(b1, b2) > 25 {
				t.Errorf("Type 7 Poppler diff at (%d,%d): gopdf=rgb(%d,%d,%d) vs poppler=rgb(%d,%d,%d)",
					pt[0], pt[1], r1>>8, g1>>8, b1>>8, r2>>8, g2>>8, b2>>8)
			}
		}
	}
}

func TestVisibleSignatureExistingFieldRSAPSSAndLock(t *testing.T) {
	// Generate local RSA-2048 key & self-signed cert for RSASSA-PSS signing.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               pkix.Name{CommonName: "RSAPSS Signer"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &rsaKey.PublicKey, rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	rsaCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(rsaCert)

	// 1. Author 2-page PDF with text field "amount" and unsigned signature field "CFOApproval" carrying /Lock + /SV.
	doc := New()
	doc.SetPageSize(PageSize{W: 300, H: 200})
	p0 := doc.AddPage()
	if err := p0.AddTextField("amount", 20, 20, 120, 24, FieldOptions{Value: "42000"}); err != nil {
		t.Fatal(err)
	}
	if err := p0.AddSignatureField("CFOApproval", 20, 60, 200, 60, FieldOptions{
		SignatureLock: &FieldMDP{Action: "Include", Fields: []string{"amount"}},
	}, &SignatureSeedValue{Filter: "Adobe.PPKLite", DigestMethods: []string{"SHA256"}}); err != nil {
		t.Fatalf("AddSignatureField with /Lock: %v", err)
	}
	doc.AddPage() // page 1 for second visible signature

	r0 := NewReaderOrFail(t, docBytes(t, doc))
	var foundLock bool
	for _, f := range r0.FormFields() {
		if f.Name == "CFOApproval" && f.Lock != nil && f.Lock.Action == "Include" && len(f.Lock.Fields) == 1 && f.Lock.Fields[0] == "amount" {
			foundLock = true
		}
	}
	if !foundLock {
		t.Fatalf("expected FormField.Lock on CFOApproval")
	}

	// 2. Sign INTO existing "CFOApproval" field with RSASSA-PSS + visible appearance (reusing existing Rect).
	bg := RGB(210, 230, 255)
	border := RGB(20, 60, 160)
	u1 := Update(r0)
	if err := u1.Sign(SignOptions{
		Certificate: rsaCert,
		Key:         rsaKey,
		FieldName:   "CFOApproval",
		Name:        "Ada CFO",
		Reason:      "Approved Budget",
		Location:    "Zurich",
		PAdES:       true,
		UsePSS:      true,
		Appearance: &SignatureAppearance{
			Background:  &bg,
			BorderColor: &border,
		},
	}); err != nil {
		t.Fatalf("Updater.Sign existing field RSASSA-PSS: %v", err)
	}
	var signed1 bytes.Buffer
	if _, err := u1.WriteTo(&signed1); err != nil {
		t.Fatalf("WriteTo signed1: %v", err)
	}
	r1 := NewReaderOrFail(t, signed1.Bytes())
	sigs := r1.Signatures()
	if len(sigs) != 1 || sigs[0].Field != "CFOApproval" {
		t.Fatalf("expected single signature CFOApproval, got %+v", sigs)
	}
	if sigs[0].FieldMDP == nil || sigs[0].FieldMDP.Action != "Include" || len(sigs[0].FieldMDP.Fields) != 1 || sigs[0].FieldMDP.Fields[0] != "amount" {
		t.Errorf("expected /Lock auto-promoted to /FieldMDP, got %+v", sigs[0].FieldMDP)
	}
	if err := sigs[0].Verify(); err != nil {
		t.Fatalf("RSASSA-PSS Verify failed: %v", err)
	}
	if _, err := sigs[0].VerifyWith(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Fatalf("RSASSA-PSS VerifyWith failed: %v", err)
	}
	// Verify SeedValue survived signing into the existing field!
	if sv := r1.SignatureSeedValues(); sv["CFOApproval"].Filter != "Adobe.PPKLite" {
		t.Errorf("SeedValue lost after signing existing field: %+v", sv)
	}
	// Verify visible signature box renders light blue inside [20..220, 60..120]!
	img0, err := r1.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeAnnotations: true})
	if err != nil {
		t.Fatalf("RenderPage visible sig: %v", err)
	}
	vr, vg, vb, _ := img0.At(210, 110).RGBA()
	if vb>>8 < 230 || vr>>8 > 235 || vg>>8 < 210 {
		t.Errorf("visible signature box bg at (210,110) = rgb(%d,%d,%d), want light blue ~(210,230,255)", vr>>8, vg>>8, vb>>8)
	}

	// Verify Poppler pdfsig -nocert validates RSASSA-PSS PAdES signature on existing field!
	if pdfsig, err := exec.LookPath("pdfsig"); err == nil {
		dir := t.TempDir()
		pPath := filepath.Join(dir, "pss_visible.pdf")
		if err := os.WriteFile(pPath, signed1.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		out, _ := exec.Command(pdfsig, "-nocert", pPath).CombinedOutput()
		sOut := string(out)
		if !strings.Contains(sOut, "CFOApproval") || !strings.Contains(sOut, "Signature is Valid.") {
			t.Errorf("pdfsig failed to validate RSASSA-PSS CFOApproval:\n%s", sOut)
		}
	}

	// 3. Add a brand-new visible signature on page 1 (2nd page) with custom Lines.
	u2 := Update(r1)
	if err := u2.Sign(SignOptions{
		Certificate: rsaCert,
		Key:         rsaKey,
		FieldName:   "WitnessSig",
		Appearance: &SignatureAppearance{
			Page:        1,
			Rect:        [4]float64{30, 40, 180, 50},
			Lines:       []string{"Witnessed by Bob", "Verified Locally"},
			Background:  &bg,
			BorderColor: &border,
		},
	}); err != nil {
		t.Fatalf("second visible sig: %v", err)
	}
	var signed2 bytes.Buffer
	if _, err := u2.WriteTo(&signed2); err != nil {
		t.Fatalf("WriteTo signed2: %v", err)
	}
	r2 := NewReaderOrFail(t, signed2.Bytes())
	sigs2 := r2.Signatures()
	if len(sigs2) != 2 {
		t.Fatalf("expected 2 signatures, got %d", len(sigs2))
	}
	for _, s := range sigs2 {
		if err := s.Verify(); err != nil {
			t.Errorf("sig %q Verify failed: %v", s.Field, err)
		}
	}
	img1, err := r2.RenderPage(1, RenderOpts{DPI: 72, IncludeVector: true, IncludeAnnotations: true})
	if err != nil {
		t.Fatalf("RenderPage page 1 visible sig: %v", err)
	}
	r1p, g1p, b1p, _ := img1.At(190, 80).RGBA()
	if b1p>>8 < 230 || r1p>>8 > 235 || g1p>>8 < 210 {
		t.Errorf("page 1 visible sig bg at (190,80) = rgb(%d,%d,%d), want light blue", r1p>>8, g1p>>8, b1p>>8)
	}
}

func TestPDFAAllLevelsAndPDFX6(t *testing.T) {
	// Test all PDF/A levels (1B, 1A, 2A, 3B, 3A, 4, 4F, 4E) and PDF/X-6 (PDF 2.0 prepress).
	for _, tc := range []struct {
		level    PDFAConformance
		tagged   bool
		wantPart string
		wantConf string
		wantRev  string
		wantVer  string
	}{
		{PDFA1b, false, "1", "B", "", "1."},
		{PDFA1a, true, "1", "A", "", "1."},
		{PDFA2a, true, "2", "A", "", "1."},
		{PDFA3b, false, "3", "B", "", "1."},
		{PDFA3u, false, "3", "U", "", "1."},
		{PDFA3a, true, "3", "A", "", "1."},
		{PDFA4, false, "4", "", "2020", "2.0"},
		{PDFA4f, false, "4", "f", "2020", "2.0"},
		{PDFA4e, false, "4", "e", "2020", "2.0"},
	} {
		doc := New()
		doc.SetPDFA(tc.level)
		if tc.tagged {
			doc.EnableTagging("en")
		}
		p := doc.AddPage()
		p.SetFillColor(RGB(20, 40, 80))
		p.Rect(10, 10, 50, 50, Fill)
		raw := docBytes(t, doc)
		r := NewReaderOrFail(t, raw)
		if issues := r.CheckPDFA(tc.level); len(issues) != 0 {
			t.Errorf("PDFA %s unexpectedly reported issues: %v", tc.level, issues)
		}
		if tc.wantVer == "2.0" && r.Version() != "2.0" {
			t.Errorf("PDFA %s version = %q, want 2.0", tc.level, r.Version())
		}
		x := r.XMP()
		if x.PDFAPart != tc.wantPart || x.PDFAConformance != tc.wantConf || x.PDFARev != tc.wantRev {
			t.Errorf("PDFA %s XMP = (part=%q conf=%q rev=%q), want (%q,%q,%q)",
				tc.level, x.PDFAPart, x.PDFAConformance, x.PDFARev, tc.wantPart, tc.wantConf, tc.wantRev)
		}
	}

	// Verify PDF/A-1b rejects transparency at write time AND CheckPDFA flags transparency & missing tags & PDF/A-4 version mismatch!
	bad1b := New()
	bad1b.SetPDFA(PDFA1b)
	bp := bad1b.AddPage()
	bp.SetAlpha(0.5, 0.5)
	bp.Rect(0, 0, 20, 20, Fill)
	var tmp bytes.Buffer
	if _, err := bad1b.WriteTo(&tmp); err == nil {
		t.Error("expected PDFA1b WriteTo to reject transparency")
	}
	bad2a := New()
	bad2a.SetPDFA(PDFA2a)
	bad2a.AddPage()
	if _, err := bad2a.WriteTo(&tmp); err == nil {
		t.Error("expected PDFA2a WriteTo to reject untagged document")
	}

	// CheckPDFA detects transparency in an existing non-1b doc, untagged doc for 2A, and non-2.0 for 4.
	transDoc := New()
	tp := transDoc.AddPage()
	tp.SetAlpha(0.5, 0.5)
	tp.Rect(0, 0, 20, 20, Fill)
	rTrans := NewReaderOrFail(t, docBytes(t, transDoc))
	if issues := rTrans.CheckPDFA(PDFA1b); len(issues) == 0 {
		t.Error("expected CheckPDFA(PDFA1b) to flag transparency and missing metadata")
	}
	if issues := rTrans.CheckPDFA(PDFA4); len(issues) == 0 {
		t.Error("expected CheckPDFA(PDFA4) to flag version != 2.0")
	}

	// PDF/X-6 (PDF 2.0 prepress):
	x6 := New()
	x6.SetPDFX(PDFX6, "FOGRA51")
	p6 := x6.AddPage()
	p6.SetAlpha(0.7, 0.7) // transparency allowed in PDF/X-6!
	p6.Rect(10, 10, 50, 50, Fill)
	x6Bytes := docBytes(t, x6)
	rx6 := NewReaderOrFail(t, x6Bytes)
	if rx6.Version() != "2.0" {
		t.Errorf("PDF/X-6 version = %q, want 2.0", rx6.Version())
	}
	if rx6.XMP().PDFXVersion != "PDF/X-6" {
		t.Errorf("PDF/X-6 XMP version = %q, want PDF/X-6", rx6.XMP().PDFXVersion)
	}
	if issues := rx6.CheckPDFX(PDFX6); len(issues) != 0 {
		t.Errorf("CheckPDFX(PDFX6) issues = %v, want none", issues)
	}
	// Non-2.0 doc fails CheckPDFX(PDFX6).
	if issues := rTrans.CheckPDFX(PDFX6); len(issues) == 0 {
		t.Error("expected CheckPDFX(PDFX6) to flag non-2.0 doc")
	}
}

func TestInteractiveFormCompleteness(t *testing.T) {
	doc := New()
	doc.SetPageSize(PageSize{W: 400, H: 300})
	p := doc.AddPage()

	if err := p.AddTextField("pin", 20, 20, 120, 24, FieldOptions{
		Value:    "1234",
		MaxLen:   4,
		Password: true,
		Comb:     true,
	}); err != nil {
		t.Fatalf("AddTextField password+comb: %v", err)
	}
	if err := p.AddTextField("badcomb", 20, 50, 120, 24, FieldOptions{Comb: true}); err == nil {
		t.Error("expected error for Comb without MaxLen")
	}
	if err := p.AddTextField("notes", 20, 60, 200, 40, FieldOptions{
		Value:     "Bold note",
		Multiline: true,
		RichText:  `<body xmlns="http://www.w3.org/1999/xhtml"><p><b>Bold note</b></p></body>`,
	}); err != nil {
		t.Fatalf("AddTextField RichText: %v", err)
	}
	if err := p.AddListBox("tags", 20, 110, 140, 70, []string{"Alpha", "Beta", "Gamma"}, FieldOptions{
		Value:       "Beta",
		MultiSelect: true,
	}); err != nil {
		t.Fatalf("AddListBox: %v", err)
	}
	if err := p.AddListBox("", 0, 0, 10, 10, []string{"x"}, FieldOptions{}); err == nil {
		t.Error("expected error for empty listbox name")
	}
	if err := p.AddListBox("e", 0, 0, 0, 10, []string{"x"}, FieldOptions{}); err == nil {
		t.Error("expected error for empty listbox rect")
	}
	if err := p.AddListBox("e2", 0, 0, 10, 10, nil, FieldOptions{}); err == nil {
		t.Error("expected error for empty listbox options")
	}
	if err := p.AddPushButton("resetBtn", 200, 110, 100, 28, "Reset Form", &Action{
		Type:   "ResetForm",
		Fields: []string{"pin", "notes"},
	}, FieldOptions{Tooltip: "Clear inputs"}); err != nil {
		t.Fatalf("AddPushButton: %v", err)
	}
	if err := p.AddPushButton("", 0, 0, 10, 10, "x", nil, FieldOptions{}); err == nil {
		t.Error("expected error for empty pushbutton name")
	}
	if err := p.AddPushButton("b2", 0, 0, 0, 10, "x", nil, FieldOptions{}); err == nil {
		t.Error("expected error for empty pushbutton rect")
	}
	doc.SetCalculationOrder("pin", "notes")

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)

	byName := make(map[string]FormField)
	for _, f := range r.FormFields() {
		byName[f.Name] = f
	}
	if pin := byName["pin"]; !pin.Password || !pin.Comb || pin.MaxLen != 4 {
		t.Errorf("pin field mismatch: %+v", pin)
	}
	if notes := byName["notes"]; !notes.Multiline || !strings.Contains(notes.RichText, "<b>Bold note</b>") {
		t.Errorf("notes field mismatch: %+v", notes)
	}
	if tags := byName["tags"]; tags.Type != FieldChoice || !tags.MultiSelect || len(tags.Options) != 3 {
		t.Errorf("tags listbox mismatch: %+v", tags)
	}
	if btn := byName["resetBtn"]; btn.Type != FieldButton || btn.Caption != "Reset Form" || btn.Action == nil || btn.Action.Type != "ResetForm" {
		t.Errorf("resetBtn pushbutton mismatch: %+v", btn)
	}
	co := r.CalculationOrder()
	if len(co) != 2 || co[0] != "pin" || co[1] != "notes" {
		t.Errorf("CalculationOrder = %v, want [pin notes]", co)
	}
	// Render page with annotations enabled to ensure pushbutton and listbox appearances render cleanly.
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeAnnotations: true}); err != nil {
		t.Fatalf("RenderPage interactive forms: %v", err)
	}
}

func TestRichOutlinesAndAnnotations(t *testing.T) {
	doc := New()
	doc.SetPageSize(PageSize{W: 300, H: 200})
	p0 := doc.AddPage()
	p1 := doc.AddPage()

	ch1 := doc.AddOutline(nil, "Chapter 1", p0, 20).
		SetColor(RGB(200, 30, 40)).
		SetStyle(true, true).
		SetClosed(true)
	doc.AddOutline(ch1, "Section 1.1", p1, 40).
		SetStyle(false, true)
	doc.AddOutline(nil, "External Ref", nil, 0).
		SetAction(Action{Type: "URI", URI: "https://example.invalid/spec"}).
		SetStyle(true, false)

	modTime := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)
	p0.AddNote(20, 20, "Review this clause", NoteOptions{
		Author:    "Alice",
		Subject:   "Legal Review",
		Name:      "note-1",
		Modified:  modTime,
		Flags:     4 | 32, // Print | NoView/Toggle
		WithPopup: true,
		Open:      true,
	})
	if err := p0.AddReply("note-1", 20, 20, "Looks good to me", NoteOptions{
		Author:     "Bob",
		State:      "Accepted",
		StateModel: "Review",
	}); err != nil {
		t.Fatalf("AddReply: %v", err)
	}
	if err := p0.AddReply("missing-id", 0, 0, "x", NoteOptions{}); err == nil {
		t.Error("expected error for AddReply with missing parentName")
	}
	p0.AddLineAnnotation(20, 100, 260, 100, "Callout arrow", NoteOptions{
		Color:       RGB(10, 80, 200),
		BorderStyle: &BorderStyle{Width: 2, Style: "D", Dash: []float64{6, 3}},
		LineEndings: [2]string{"Circle", "ClosedArrow"},
	})
	p0.AddLineAnnotation(20, 140, 260, 140, "Other endings", NoteOptions{
		LineEndings: [2]string{"Diamond", "OpenArrow"},
	})
	p0.AddLineAnnotation(20, 170, 260, 170, "Square ending", NoteOptions{
		LineEndings: [2]string{"Square", "None"},
	})

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)

	// 1. Verify Outlines() hierarchy, styling, closed state, and actions.
	outs := r.Outlines()
	if len(outs) != 2 {
		t.Fatalf("Outlines count = %d, want 2", len(outs))
	}
	if outs[0].Title != "Chapter 1" || outs[0].Page != 0 || !outs[0].Bold || !outs[0].Italic || !outs[0].Closed ||
		outs[0].Color == nil || outs[0].Color.R < 190 || outs[0].Color.G > 40 {
		t.Errorf("Outline[0] mismatch: %+v", outs[0])
	}
	if len(outs[0].Children) != 1 || outs[0].Children[0].Title != "Section 1.1" || outs[0].Children[0].Page != 1 || !outs[0].Children[0].Italic || outs[0].Children[0].Bold {
		t.Errorf("Outline[0].Children mismatch: %+v", outs[0].Children)
	}
	if outs[1].Title != "External Ref" || !outs[1].Bold || outs[1].Action == nil || outs[1].Action.URI != "https://example.invalid/spec" {
		t.Errorf("Outline[1] mismatch: %+v", outs[1])
	}

	// 2. Verify Annotations() /Subj, /NM, /M, /F, /BS, /LE, /Popup, /IRT, /State.
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatalf("Annotations(0): %v", err)
	}
	var foundNote, foundReply, foundLine bool
	for _, a := range annots {
		switch {
		case a.Type == AnnotText && a.Name == "note-1":
			foundNote = true
			if a.Subject != "Legal Review" || a.Flags != 36 || !a.HasPopup || !a.PopupOpen || !a.Modified.Equal(modTime) {
				t.Errorf("note-1 metadata mismatch: %+v", a)
			}
		case a.Type == AnnotText && a.ReplyTo == "note-1":
			foundReply = true
			if a.ReplyType != "R" || a.State != "Accepted" || a.StateModel != "Review" {
				t.Errorf("reply metadata mismatch: %+v", a)
			}
		case a.Type == AnnotLine && a.Contents == "Callout arrow":
			foundLine = true
			if a.BorderStyle == nil || a.BorderStyle.Style != "D" || a.BorderStyle.Width != 2 || len(a.BorderStyle.Dash) != 2 {
				t.Errorf("line BorderStyle mismatch: %+v", a.BorderStyle)
			}
			if a.LineEndings != [2]string{"Circle", "ClosedArrow"} {
				t.Errorf("line LineEndings = %v, want [Circle ClosedArrow]", a.LineEndings)
			}
		}
	}
	if !foundNote || !foundReply || !foundLine {
		t.Errorf("missing expected annotations: note=%v reply=%v line=%v", foundNote, foundReply, foundLine)
	}

	// 3. Render page 0 with annotations to verify dashed line + arrowheads draw cleanly.
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeAnnotations: true}); err != nil {
		t.Fatalf("RenderPage rich annotations: %v", err)
	}
}

func TestMMType1AxisBlendingAndAuthEventEFOpen(t *testing.T) {
	// 1. Multiple Master Type 1 with NO /WeightVector — derives weights from
	//    /BlendDesignMap + /BlendDesignPositions + PDF /BaseFont "ABCDEF+MyMM_500_400_".
	//    Axis 0: [200->0, 600->1] => u0=500 -> t0=0.75
	//    Axis 1: [300->0, 700->1] => u1=400 -> t1=0.25
	//    Positions: [0 0], [1 0], [0 1], [1 1]
	//    Weights: w0=0.25*0.75=0.1875, w1=0.75*0.75=0.5625, w2=0.25*0.25=0.0625, w3=0.75*0.25=0.1875
	//    Glyph 'A': base=(100, 100), dx=(+400, 0, +400), dy=(0, +400, +400)
	//    => blended width  = 100 + 400*0.5625 + 0*0.0625 + 400*0.1875 = 100 + 225 + 75 = 400
	//    => blended height = 100 + 0*0.5625 + 400*0.0625 + 400*0.1875 = 100 + 25 + 75  = 200
	var hdr bytes.Buffer
	hdr.WriteString("%!PS-AdobeFont-1.0: MyMM 001.000\n12 dict begin\n")
	hdr.WriteString("/FontName /MyMM def\n/FontType 1 def\n")
	hdr.WriteString("/FontMatrix [0.001 0 0 0.001 0 0] readonly def\n")
	hdr.WriteString("/BlendDesignPositions [ [0 0] [1 0] [0 1] [1 1] ] def\n")
	hdr.WriteString("/BlendDesignMap [ [ [200 0] [600 1] ] [ [300 0] [700 1] ] ] def\n")
	hdr.WriteString("/Encoding 256 array\n0 1 255 {1 index exch /.notdef put} for\ndup 65 /A put\nreadonly def\n")
	hdr.WriteString("currentdict end\ncurrentfile eexec\n")

	glyphA := t1Ops(
		0, 600, byte(13),
		0, 0, byte(21),
		100, 100, 400, 0, 400, 0, 400, 400, 8, 15, byte(12), byte(16),
		byte(12), byte(17), byte(6), // hlineto 400
		byte(12), byte(17), byte(7), // vlineto 200
		-400, byte(6),
		byte(9), byte(14),
	)
	var priv bytes.Buffer
	priv.WriteString("dup /Private 6 dict dup begin\n/lenIV 4 def\n2 index /CharStrings 2 dict dup begin\n")
	nd := t1Encrypt(t1Ops(0, 500, byte(13), byte(14)), 4330, 4)
	fmt.Fprintf(&priv, "/.notdef %d RD ", len(nd))
	priv.Write(nd)
	priv.WriteString(" ND\n")
	encA := t1Encrypt(glyphA, 4330, 4)
	fmt.Fprintf(&priv, "/A %d RD ", len(encA))
	priv.Write(encA)
	priv.WriteString(" ND\nend\nend\nreadonly put\nnoaccess put\ndup /FontName get exch definefont pop\nmark currentfile closefile\n")
	eexec := t1Encrypt(priv.Bytes(), 55665, 4)
	trl := []byte("\n" + strings.Repeat("0", 64) + "\ncleartomark\n")
	full := append(append(append([]byte(nil), hdr.Bytes()...), eexec...), trl...)

	t1, err := parseType1Outlines(full, hdr.Len(), len(eexec))
	if err != nil {
		t.Fatalf("parseType1Outlines axis MM: %v", err)
	}
	t1.applyMMInstance("ABCDEF+MyMM_500_400_")
	if len(t1.weightVector) != 4 || math.Abs(t1.weightVector[0]-0.1875) > 1e-6 || math.Abs(t1.weightVector[1]-0.5625) > 1e-6 {
		t.Fatalf("derived WeightVector = %v, want [0.1875 0.5625 0.0625 0.1875]", t1.weightVector)
	}
	outA := t1.outline(t1.nameToGID["A"])
	var maxX, maxY float64
	for _, pt := range outA.contours[0].pts {
		if pt.x > maxX {
			maxX = pt.x
		}
		if pt.y > maxY {
			maxY = pt.y
		}
	}
	if math.Abs(maxX-400) > 0.5 || math.Abs(maxY-200) > 0.5 {
		t.Errorf("axis-blended glyph A bbox = (%.1f, %.1f), want (400, 200)", maxX, maxY)
	}

	// Embed in PDF with /Subtype /MMType1 and /BaseFont /ABCDEF+MyMM_500_400_ and render!
	dMM := New()
	dMM.SetPageSize(PageSize{W: 100, H: 100})
	dMM.AddPage()
	u := Update(NewReaderOrFail(t, docBytes(t, dMM)))
	ffRef := u.AddObject(NewStream(Dict{"Length1": int64(hdr.Len()), "Length2": int64(len(eexec)), "Length3": int64(len(trl))}, full))
	fdRef := u.AddObject(Dict{"Type": Name("FontDescriptor"), "FontName": Name("MyMM"), "Flags": int64(32), "FontFile": ffRef})
	fRef := u.AddObject(Dict{"Type": Name("Font"), "Subtype": Name("MMType1"), "BaseFont": Name("ABCDEF+MyMM_500_400_"), "FontDescriptor": fdRef})
	if err := u.SetPageEntry(0, "Resources", Dict{"Font": Dict{"F1": fRef}}); err != nil {
		t.Fatal(err)
	}
	up, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	// Font size 100 at PDF (10, 20): 400x200 glyph -> PDF [10..50]x[20..40] -> top-left [10..50]x[60..80].
	up.op("BT /F1 100 Tf 10 20 Td (A) Tj ET")
	var mmBuf bytes.Buffer
	if _, err := u.WriteTo(&mmBuf); err != nil {
		t.Fatal(err)
	}
	img, err := NewReaderOrFail(t, mmBuf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeText: true})
	if err != nil {
		t.Fatal(err)
	}
	if rIn, _, _, _ := img.At(40, 70).RGBA(); rIn>>8 > 30 {
		t.Errorf("MMType1 auto-blended pixel (40,70) = %d, want black", rIn>>8)
	}
	if rOut, _, _, _ := img.At(60, 70).RGBA(); rOut>>8 < 245 {
		t.Errorf("MMType1 auto-blended pixel (60,70) = %d, want white", rOut>>8)
	}

	// 2. /AuthEvent /EFOpen + UTF-8 AES-256 Revision 6 password + >127-byte password truncation.
	plainDoc := New()
	plainDoc.AddPage()
	if ae := NewReaderOrFail(t, docBytes(t, plainDoc)).AuthEvent(); ae != "" {
		t.Errorf("unencrypted AuthEvent = %q, want empty", ae)
	}

	effDoc := New()
	effDoc.AddPage()
	if err := effDoc.Attach("secret.bin", []byte("utf8-protected-attachment")); err != nil {
		t.Fatal(err)
	}
	utf8Pw := "pässwörd-日本語"
	effDoc.EncryptEmbeddedFilesOnly(utf8Pw, "owner-"+utf8Pw, AllowPrint, AES256)
	effBytes := docBytes(t, effDoc)
	if !bytes.Contains(effBytes, []byte("/AuthEvent /EFOpen")) {
		t.Errorf("expected /AuthEvent /EFOpen in EncryptEmbeddedFilesOnly output")
	}
	rEFF, err := NewReaderPassword(effBytes, utf8Pw)
	if err != nil {
		t.Fatalf("NewReaderPassword UTF-8 AES-256: %v", err)
	}
	if ae := rEFF.AuthEvent(); ae != "EFOpen" {
		t.Errorf("EFF AuthEvent = %q, want EFOpen", ae)
	}
	atts := rEFF.Attachments()
	if len(atts) != 1 {
		t.Fatalf("EFF attachments = %d, want 1", len(atts))
	}
	if got, err := atts[0].Data(); err != nil || string(got) != "utf8-protected-attachment" {
		t.Errorf("EFF attachment data = %q err=%v", got, err)
	}

	// Standard Encrypt -> AuthEvent == "DocOpen" + >127 byte password truncation.
	longPw := strings.Repeat("a", 150)
	stdDoc := New()
	stdDoc.AddPage()
	stdDoc.Encrypt(longPw, longPw, AllowAll, AES256)
	rStd, err := NewReaderPassword(docBytes(t, stdDoc), longPw[:127])
	if err != nil {
		t.Fatalf("NewReaderPassword 127-byte truncated AES-256: %v", err)
	}
	if ae := rStd.AuthEvent(); ae != "DocOpen" {
		t.Errorf("standard Encrypt AuthEvent = %q, want DocOpen", ae)
	}
}

func TestCoverageZeroPercentAPIsAndEdgePaths(t *testing.T) {
	// 1. PageSize.Portrait / Landscape, Page.Scale, Document.Save (success + error).
	if p := A4.Landscape().Portrait(); p.W > p.H {
		t.Errorf("Portrait() = %+v, want W <= H", p)
	}
	if p := A4.Portrait(); p.W != A4.W {
		t.Errorf("Portrait on portrait = %+v", p)
	}
	doc := New()
	pg := doc.AddPage()
	pg.Push()
	pg.Scale(1.5, 0.75, 40, 40)
	pg.SetFont(Helvetica, 12)
	pg.Text(40, 40, "Hello Alice Wonderland")
	pg.Pop()
	dir := t.TempDir()
	savedPath := filepath.Join(dir, "saved.pdf")
	if err := doc.Save(savedPath); err != nil {
		t.Fatalf("Document.Save: %v", err)
	}
	if err := doc.Save(filepath.Join(dir, "no_such_dir", "fail.pdf")); err == nil {
		t.Error("expected error saving to nonexistent directory")
	}

	// 2. Reader.Repaired, Stream.Reader, Updater.Reader, SetFitMode, SetMaxExtraLines, AddImageFile, AddImageReader.
	raw, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, raw)
	if r.Repaired() {
		t.Error("clean file should not report Repaired()")
	}
	// Trigger repair path by mangling startxref offset.
	damaged := bytes.Replace(raw, []byte("startxref\n"), []byte("startxref\n99999999\n%"), 1)
	if rDam, err := NewReader(damaged); err == nil && !rDam.Repaired() {
		t.Error("expected damaged xref file to report Repaired() == true")
	}

	// Stream.Data() on content stream.
	if stm, ok := r.Resolve(r.PageDict(0)["Contents"]).(*Stream); ok {
		data, err := stm.Data()
		if err != nil || !bytes.Contains(data, []byte("Hello Alice")) {
			t.Errorf("Stream.Data = %q err=%v", data, err)
		}
	}

	// Updater.Reader, SetFitMode, SetMaxExtraLines, AddImageFile, AddImageReader.
	pngImg := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			pngImg.SetRGBA(x, y, color.RGBA{R: 200, G: 50, B: 50, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, pngImg); err != nil {
		t.Fatal(err)
	}
	pngPath := filepath.Join(dir, "swatch.png")
	if err := os.WriteFile(pngPath, pngBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	u := Update(r)
	if u.Reader() != r {
		t.Error("Updater.Reader() did not return source reader")
	}
	u.SetFitMode(FitAdvance)
	u.SetMaxExtraLines(4)
	im1, err := u.AddImageFile(pngPath)
	if err != nil || im1 == nil {
		t.Fatalf("Updater.AddImageFile: %v", err)
	}
	if _, err := u.AddImageFile(filepath.Join(dir, "missing.png")); err == nil {
		t.Error("expected error on missing AddImageFile")
	}
	im2, err := u.AddImageReader(bytes.NewReader(pngBuf.Bytes()))
	if err != nil || im2 == nil {
		t.Fatalf("Updater.AddImageReader: %v", err)
	}
	up, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	up.DrawImage(im1, 20, 80, 16, 16)
	up.DrawImage(im2, 40, 80, 16, 16)
	var updOut bytes.Buffer
	if _, err := u.WriteTo(&updOut); err != nil {
		t.Fatalf("Updater.WriteTo images: %v", err)
	}

	// 3. Flow.SetFitWidthFloor + top-level Pseudonymize + RefusedError.Error/Is.
	rUpd := NewReaderOrFail(t, updOut.Bytes())
	uFlow := Update(rUpd)
	uFlowPg, err := uFlow.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, fl := range uFlowPg.Flows() {
		fl.SetFitWidthFloor(0.35)
		fl.SetFitWidthFloor(-1) // clamped / ignored branch
	}
	var pseudoOut bytes.Buffer
	res, err := Pseudonymize(rUpd, &pseudoOut, []Pseudonym{
		{From: "Alice Wonderland", To: "[[PERSON_1]]", FitWidth: true},
	})
	if err != nil {
		t.Fatalf("Pseudonymize: %v", err)
	}
	if res.Total() < 1 {
		t.Errorf("Pseudonymize total = %d, want >= 1", res.Total())
	}
	// Exercise residueError.Error and Is.
	refErr := &residueError{msg: "test refusal"}
	if !strings.Contains(refErr.Error(), "test refusal") || !errors.Is(refErr, errResidue) {
		t.Errorf("residueError behavior unexpected: %v", refErr)
	}

	// 4. Internal codec/color helpers: jpxWritePassCount all 5 ranges, jpxBitWriter 0xFF align,
	//    rgbToCMYKWithState with BG/UCR, jbig2Error, jpxUnsupported.
	for _, passes := range []int{1, 2, 3, 5, 6, 36, 37, 50} {
		var bw jpxBitWriter
		bw.cap = 8
		jpxWritePassCount(&bw, passes)
		bw.align()
		br := &jpxBits{data: bw.out}
		if got := jpxPassCount(br); got != passes {
			t.Errorf("jpxWritePassCount(%d) -> read %d", passes, got)
		}
	}
	// Test jpxBitWriter 0xFF stuffing + align right after 0xFF.
	var bwFF jpxBitWriter
	bwFF.cap = 8
	bwFF.bits(0xFF, 8)
	bwFF.align()
	if len(bwFF.out) != 2 || bwFF.out[0] != 0xFF || bwFF.out[1] != 0x00 {
		t.Errorf("jpxBitWriter 0xFF align = %x, want FF00", bwFF.out)
	}
	// rgbToCMYKWithState with active BG and UCR functions.
	gs := newRenderState()
	gs.bgFunc = loadFunction(r, Dict{"FunctionType": int64(2), "Domain": Array{0.0, 1.0}, "C0": Array{0.0}, "C1": Array{0.8}, "N": 1.0})
	gs.ucrFunc = loadFunction(r, Dict{"FunctionType": int64(2), "Domain": Array{0.0, 1.0}, "C0": Array{0.0}, "C1": Array{0.5}, "N": 1.0})
	c, m, y, k := gs.rgbToCMYKWithState(0.5, 0.5, 0.5)
	if k <= 0 || c < 0 || m < 0 || y < 0 {
		t.Errorf("rgbToCMYKWithState(0.5,0.5,0.5) = (%v,%v,%v,%v)", c, m, y, k)
	}
	if err := jbig2Error(errors.New("boom")); !strings.Contains(err.Error(), "JBIG2") {
		t.Errorf("jbig2Error = %v", err)
	}
	if err := jpxUnsupported("Part 2"); !strings.Contains(err.Error(), "Part 2") {
		t.Errorf("jpxUnsupported = %v", err)
	}

	// 5. Calibrated CS blackPoint & zero defaults + Radial shading pattern with BBox & Background + Named outline dests.
	dCS := New()
	dCS.SetPageSize(PageSize{W: 120, H: 120})
	if _, err := dCS.DefineCalGrayColorSpace([3]float64{}, [3]float64{0.01, 0.01, 0.01}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := dCS.DefineCalRGBColorSpace([3]float64{}, [3]float64{0.01, 0.01, 0.01}, [3]float64{}, [9]float64{}); err != nil {
		t.Fatal(err)
	}
	if _, err := dCS.DefineLabColorSpace([3]float64{}, [3]float64{0.01, 0.01, 0.01}, [2]float64{}, [2]float64{}); err != nil {
		t.Fatal(err)
	}
	pCS := dCS.AddPage()
	bb := [4]float64{10, 10, 80, 80}
	bg := RGB(240, 240, 240)
	if _, err := pCS.NewRadialShadingPattern(50, 50, 0, 30, ShadingPatternOptions{BBox: &bb, Background: &bg},
		Stop(0, RGB(255, 0, 0)), Stop(1, RGB(0, 0, 255))); err != nil {
		t.Fatal(err)
	}
	if _, err := pCS.NewRadialShadingPattern(50, 50, 0, 30, ShadingPatternOptions{}, Stop(0, Black)); err == nil {
		t.Error("expected error for 1-stop radial shading pattern")
	}
	if _, err := pCS.NewLinearShadingPattern(0, 0, 10, 0, ShadingPatternOptions{}, Stop(0, Black)); err == nil {
		t.Error("expected error for 1-stop linear shading pattern")
	}
	dCS.AddNamedDestination("chap1", pCS, 10)
	dCS.AddOutline(nil, "Named GoTo", nil, 0).SetAction(Action{Type: "GoTo", DestName: "chap1"})
	dCS.AddOutline(nil, "Explicit GoTo", nil, 0).SetAction(Action{Type: "GoTo", Dest: &Destination{Page: 0, Fit: "Fit"}})
	rCS := NewReaderOrFail(t, docBytes(t, dCS))
	outs := rCS.Outlines()
	if len(outs) != 2 || outs[0].Page != 0 || outs[1].Page != 0 {
		t.Errorf("GoTo action outlines = %+v", outs)
	}

	// 6. KeepOnly on a rich document (Outlines, Layers, Tagged PDF, Spot/ICC, Shading, Pattern, Attachments, Scripts).
	dRich := New()
	dRich.EnableTagging("en")
	lyr, _ := dRich.AddLayer("VisibleLayer", true)
	hid, _ := dRich.AddLayer("HiddenLayer", false)
	dRich.SetOpenAction(Action{Type: "JavaScript", JavaScript: "alert(1)"})
	_ = dRich.Attach("junk.txt", []byte("strip me"))
	pR := dRich.AddPage()
	dRich.AddOutline(nil, "Top", pR, 10)
	pR.BeginLayer(lyr)
	pR.BeginTag("P", TagOptions{})
	pR.SetFont(Helvetica, 12)
	pR.Text(40, 40, "Keep this text")
	pR.EndTag()
	pR.FillGradientRect(40, 60, 80, 30, GradientHorizontal, Stop(0, RGB(255, 0, 0)), Stop(1, RGB(0, 0, 255)))
	pR.EndLayer()
	pR.BeginLayer(hid)
	pR.Text(40, 110, "Hidden secret")
	pR.EndLayer()
	pR.AddNote(40, 140, "Strip note", NoteOptions{})

	rRich := NewReaderOrFail(t, docBytes(t, dRich))
	var cleanBuf bytes.Buffer
	rep, err := KeepOnly(rRich, &cleanBuf, KeepPolicy{})
	if err != nil {
		t.Fatalf("KeepOnly rich doc: %v", err)
	}
	if rep.Attachments == 0 || rep.Annotations == 0 {
		t.Errorf("KeepOnly report unexpected: %+v", rep)
	}
	rClean := NewReaderOrFail(t, cleanBuf.Bytes())
	if len(rClean.Attachments()) != 0 {
		t.Errorf("KeepOnly left attachments behind")
	}
}
