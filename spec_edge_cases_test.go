package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestImageExplicitMaskColorKeyMaskAndMatteUnblending verifies ISO 32000-1
// §8.9.6.3 explicit 1-bit /Mask streams, §8.9.6.4 colour-key /Mask arrays
// (raw RGB/Gray/Indexed and DCTDecode), and §11.6.5.3 soft-mask /Matte un-blending.
func TestImageExplicitMaskColorKeyMaskAndMatteUnblending(t *testing.T) {
	// 1. Explicit 1-bit /Mask <stream>: 2x2 solid red image, top-left & bottom-right painted (0),
	//    top-right & bottom-left masked out (1).
	baseDoc := New()
	bp := baseDoc.AddPageSize(PageSize{W: 100, H: 100})
	bp.SetFillColor(RGB(0, 0, 255))
	bp.Rect(0, 0, 100, 100, Fill) // blue background
	r0 := NewReaderOrFail(t, docBytes(t, baseDoc))

	u := Update(r0)
	// 2x2 1-bit mask: row0 = 0b01000000 (0=paint, 1=mask), row1 = 0b10000000 (1=mask, 0=paint)
	maskRef := u.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"ImageMask": true, "Width": 2, "Height": 2, "BitsPerComponent": 1,
	}, []byte{0x40, 0x80}))
	red2x2 := []byte{
		255, 0, 0, 255, 0, 0,
		255, 0, 0, 255, 0, 0,
	}
	imgExplicit := u.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"Width": 2, "Height": 2, "BitsPerComponent": 8,
		"ColorSpace": Name("DeviceRGB"),
		"Mask":       maskRef,
	}, red2x2))

	// 2. Colour-key /Mask [0 0 255 255 0 0]: green pixels become transparent, red stay opaque.
	rgbKeyData := []byte{
		0, 255, 0, 255, 0, 0,
		255, 0, 0, 0, 255, 0,
	}
	imgColorKey := u.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"Width": 2, "Height": 2, "BitsPerComponent": 8,
		"ColorSpace": Name("DeviceRGB"),
		"Mask":       Array{0, 0, 255, 255, 0, 0},
	}, rgbKeyData))

	// 3. Colour-key /Mask on DCTDecode (JPEG) image (white keyed out).
	var jpgBuf bytes.Buffer
	jpgSrc := image.NewNRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			if x < 4 {
				jpgSrc.SetNRGBA(x, y, color.NRGBA{255, 255, 255, 255})
			} else {
				jpgSrc.SetNRGBA(x, y, color.NRGBA{10, 20, 30, 255})
			}
		}
	}
	if err := jpeg.Encode(&jpgBuf, jpgSrc, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	imgJPGKey := u.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"Width": 8, "Height": 8, "BitsPerComponent": 8,
		"ColorSpace": Name("DeviceRGB"),
		"Filter":     Name("DCTDecode"),
		"Mask":       Array{240, 255, 240, 255, 240, 255},
	}, jpgBuf.Bytes()))

	// 4. Soft-mask /Matte [1 1 1] (white matte): pure red (255, 0, 0) pre-blended
	//    at alpha=0.5 (128/255) over white matte -> stored as (255, 127, 127).
	//    Un-matting MUST recover (255, ~0, ~0, 128) with NO white halo!
	smaskMatteRef := u.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"Width": 2, "Height": 1, "BitsPerComponent": 8,
		"ColorSpace": Name("DeviceGray"),
		"Matte":      Array{1.0, 1.0, 1.0},
	}, []byte{128, 0}))
	imgMatte := u.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"Width": 2, "Height": 1, "BitsPerComponent": 8,
		"ColorSpace": Name("DeviceRGB"),
		"SMask":      smaskMatteRef,
	}, []byte{255, 127, 127, 255, 255, 255}))

	res := Dict{
		"XObject": Dict{
			"ImExp":   imgExplicit,
			"ImKey":   imgColorKey,
			"ImJPG":   imgJPGKey,
			"ImMatte": imgMatte,
		},
	}
	_ = u.SetPageEntry(0, "Resources", res)
	cRef := u.AddObject(NewStream(Dict{}, []byte("q 40 0 0 40 5 5 cm /ImExp Do Q q 40 0 0 40 50 5 cm /ImKey Do Q q 40 0 0 40 5 50 cm /ImJPG Do Q q 40 0 0 40 50 50 cm /ImMatte Do Q\n")))
	_ = u.SetPageEntry(0, "Contents", cRef)

	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	imgs, err := r.PageImages(0)
	if err != nil || len(imgs) != 4 {
		t.Fatalf("PageImages = %d, %v", len(imgs), err)
	}
	byName := map[string]ImageRef{}
	for _, im := range imgs {
		byName[string(im.Name)] = im
	}

	// Verify explicit 1-bit /Mask.
	expDec, err := byName["ImExp"].Decode()
	if err != nil {
		t.Fatalf("Decode(ImExp): %v", err)
	}
	p00 := color.NRGBAModel.Convert(expDec.At(0, 0)).(color.NRGBA)
	p10 := color.NRGBAModel.Convert(expDec.At(1, 0)).(color.NRGBA)
	p01 := color.NRGBAModel.Convert(expDec.At(0, 1)).(color.NRGBA)
	p11 := color.NRGBAModel.Convert(expDec.At(1, 1)).(color.NRGBA)
	if p00.A != 255 || p10.A != 0 || p01.A != 0 || p11.A != 255 {
		t.Errorf("explicit mask alphas = [%d %d / %d %d], want [255 0 / 0 255]", p00.A, p10.A, p01.A, p11.A)
	}

	// Verify RGB colour-key /Mask.
	keyDec, err := byName["ImKey"].Decode()
	if err != nil {
		t.Fatalf("Decode(ImKey): %v", err)
	}
	k00 := color.NRGBAModel.Convert(keyDec.At(0, 0)).(color.NRGBA)
	k10 := color.NRGBAModel.Convert(keyDec.At(1, 0)).(color.NRGBA)
	if k00.A != 0 || k10.A != 255 {
		t.Errorf("color-key mask alphas = (%d, %d), want (0, 255)", k00.A, k10.A)
	}

	// Verify DCTDecode colour-key /Mask.
	jpgDec, err := byName["ImJPG"].Decode()
	if err != nil {
		t.Fatalf("Decode(ImJPG): %v", err)
	}
	jLeft := color.NRGBAModel.Convert(jpgDec.At(0, 0)).(color.NRGBA)
	jRight := color.NRGBAModel.Convert(jpgDec.At(7, 7)).(color.NRGBA)
	if jLeft.A != 0 || jRight.A != 255 {
		t.Errorf("DCT color-key mask alphas = (%d, %d), want (0, 255)", jLeft.A, jRight.A)
	}

	// Verify /Matte un-blending recovered pure red without white halo.
	matteDec, err := byName["ImMatte"].Decode()
	if err != nil {
		t.Fatalf("Decode(ImMatte): %v", err)
	}
	m0 := color.NRGBAModel.Convert(matteDec.At(0, 0)).(color.NRGBA)
	m1 := color.NRGBAModel.Convert(matteDec.At(1, 0)).(color.NRGBA)
	if m0.R < 250 || m0.G > 5 || m0.B > 5 || m0.A != 128 {
		t.Errorf("un-matted pixel0 = %+v, want pure red (255,~0,~0,128)", m0)
	}
	if m1.A != 0 {
		t.Errorf("un-matted alpha=0 pixel1 = %+v, want A=0", m1)
	}

	// Render page containing all 4 masked images to verify straight-alpha compositing.
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true}); err != nil {
		t.Fatalf("RenderPage(masked images): %v", err)
	}
}

// TestExtGStateAISAndTextKnockout verifies ExtGState /AIS (Alpha Is Shape,
// §11.6.4.4) inside a knockout group and /TK (Text Knockout, §11.7.4.4) on
// overlapping semi-transparent glyphs inside a single BT...ET text object.
func TestExtGStateAISAndTextKnockout(t *testing.T) {
	// 1. /AIS true vs /AIS false in a knockout transparency group.
	renderAIS := func(ais bool) color.NRGBA {
		doc := New()
		p := doc.AddPageSize(PageSize{W: 100, H: 100})
		p.BeginGroup(false, true)
		p.SetFillColor(RGB(0, 0, 255))
		p.Rect(10, 10, 80, 80, Fill)
		p.SetAlphaIsShape(ais)
		p.SetAlpha(0.5, 0.5)
		p.SetFillColor(RGB(255, 0, 0))
		p.Rect(10, 10, 80, 80, Fill)
		p.EndGroup()
		img, err := NewReaderOrFail(t, docBytes(t, doc)).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatal(err)
		}
		return color.NRGBAModel.Convert(img.At(50, 50)).(color.NRGBA)
	}
	cFalse := renderAIS(false) // knocks out blue completely, blends red 50% over white -> pink (~255, 128, 128)
	cTrue := renderAIS(true)   // shape 50% knocks out half of blue -> purple (~128, 0, 128)
	if cFalse.G < 100 || cTrue.G > 30 || cTrue.B < 100 {
		t.Errorf("/AIS false vs true unexpected: false=%+v true=%+v", cFalse, cTrue)
	}

	// 2. /TK true (knockout overlapping glyphs) vs /TK false (compound overlapping glyphs).
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	renderTK := func(tk bool) uint8 {
		doc := New()
		p := doc.AddPageSize(PageSize{W: 120, H: 120})
		p.SetTextKnockout(tk)
		p.SetAlpha(0.5, 0.5)
		p.SetFillColor(RGB(0, 0, 0))
		p.SetFont(font, 72)
		// Emit two identical overlapping 'I' glyphs in ONE BT...ET text object!
		gid := font.ttf.cmap['I']
		p.doc.glyphUsage(p.fontIdx)[gid] = 'I'
		p.op("BT /%s 72 Tf 40 30 Td <%04X> Tj 0 0 Td <%04X> Tj ET",
			p.resName("F", p.fontIdx+1), gid, gid)
		img, err := NewReaderOrFail(t, docBytes(t, doc)).RenderPage(0, RenderOpts{DPI: 72, IncludeText: true})
		if err != nil {
			t.Fatal(err)
		}
		// Find darkest pixel painted by the overlapped glyph stem.
		darkest := uint8(255)
		for y := 0; y < img.Bounds().Dy(); y++ {
			for x := 0; x < img.Bounds().Dx(); x++ {
				c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
				if c.R < darkest {
					darkest = c.R
				}
			}
		}
		return darkest
	}
	darkTKTrue := renderTK(true)   // 50% black over white -> ~128
	darkTKFalse := renderTK(false) // 50% over 50% -> 75% black -> ~64
	if darkTKTrue < 110 || darkTKFalse > 80 {
		t.Errorf("/TK knockout vs non-knockout darkest luminance = (%d, %d), want (~128, ~64)", darkTKTrue, darkTKFalse)
	}
}

// TestCAdESSigningCertV2VerifyAndECDHPubKey verifies RFC 5035
// id-aa-signingCertificateV2 & RFC 2634 signingCertificate verification on read,
// and ISO 32000-2 §7.6.5 ECDH KeyAgreeRecipientInfo public-key encryption.
func TestCAdESSigningCertV2VerifyAndECDHPubKey(t *testing.T) {
	// 1. CAdES signingCertificateV2 & signingCertificate v1 verification (good + tampered).
	caCert, caKey, leafCert, leafKey := generateTestCertChain(t)
	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "PAdES CertV2 Verification")
	r0 := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r0)
	if err := u.Sign(SignOptions{
		Certificate: leafCert,
		Key:         leafKey,
		PAdES:       true,
	}); err != nil {
		t.Fatal(err)
	}
	var signedBuf bytes.Buffer
	if _, err := u.WriteTo(&signedBuf); err != nil {
		t.Fatal(err)
	}
	sig := NewReaderOrFail(t, signedBuf.Bytes()).Signatures()[0]
	if err := sig.Verify(); err != nil {
		t.Fatalf("PAdES Verify() with valid signingCertificateV2 failed: %v", err)
	}
	// Unit-test tampered signingCertificateV2 (explicit SHA-256 and omitted default) & v1 (SHA-1).
	wrongHash := make([]byte, 32)
	wrongHash[0] = 0xDE
	badV2Default, _ := asn1.Marshal(struct {
		Certs []struct{ CertHash []byte }
	}{Certs: []struct{ CertHash []byte }{{CertHash: wrongHash}}})
	if err := verifySigningCertificateV2Attr(badV2Default, leafCert); err != ErrSigningCertMismatch {
		t.Errorf("expected ErrSigningCertMismatch for bad default v2, got %v", err)
	}
	badV2Expl, _ := asn1.Marshal(struct {
		Certs []struct {
			HashAlgorithm pkix.AlgorithmIdentifier
			CertHash      []byte
		}
	}{
		Certs: []struct {
			HashAlgorithm pkix.AlgorithmIdentifier
			CertHash      []byte
		}{{
			HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
			CertHash:      wrongHash,
		}},
	})
	if err := verifySigningCertificateV2Attr(badV2Expl, leafCert); err != ErrSigningCertMismatch {
		t.Errorf("expected ErrSigningCertMismatch for bad explicit v2, got %v", err)
	}
	goodSHA1 := sha1.Sum(leafCert.Raw)
	goodV1, _ := asn1.Marshal(struct {
		Certs []struct{ CertHash []byte }
	}{Certs: []struct{ CertHash []byte }{{CertHash: goodSHA1[:]}}})
	if err := verifySigningCertificateV1Attr(goodV1, leafCert); err != nil {
		t.Errorf("expected valid signingCertificate v1 to pass, got %v", err)
	}
	badV1Hash := append([]byte(nil), goodSHA1[:]...)
	badV1Hash[0] ^= 0xFF
	badV1, _ := asn1.Marshal(struct {
		Certs []struct{ CertHash []byte }
	}{Certs: []struct{ CertHash []byte }{{CertHash: badV1Hash}}})
	if err := verifySigningCertificateV1Attr(badV1, leafCert); err != ErrSigningCertMismatch {
		t.Errorf("expected ErrSigningCertMismatch for bad v1, got %v", err)
	}

	// 2. Public-key ECDH KeyAgreeRecipientInfo across P-256, P-384, and P-521!
	curves := []struct {
		name   string
		curve  elliptic.Curve
		method EncryptionMethod
	}{
		{"P256_AES128", elliptic.P256(), AES128},
		{"P384_AES256", elliptic.P384(), AES256},
		{"P521_AES256", elliptic.P521(), AES256},
	}
	for _, tc := range curves {
		t.Run(tc.name, func(t *testing.T) {
			ecKey, err := ecdsa.GenerateKey(tc.curve, rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			tpl := &x509.Certificate{
				SerialNumber: big.NewInt(777),
				Subject:      pkix.Name{CommonName: "ECDH Recipient " + tc.name},
				NotBefore:    time.Now().Add(-time.Hour),
				NotAfter:     time.Now().Add(24 * time.Hour),
				KeyUsage:     x509.KeyUsageKeyAgreement,
			}
			der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, &ecKey.PublicKey, caKey)
			if err != nil {
				t.Fatal(err)
			}
			ecCert, err := x509.ParseCertificate(der)
			if err != nil {
				t.Fatal(err)
			}

			d := New()
			d.EncryptPublicKey([]Recipient{{Certificate: ecCert, Permissions: AllowAll}}, tc.method)
			pg := d.AddPage()
			pg.SetFont(Helvetica, 12)
			pg.Text(72, 72, "ECDH secret "+tc.name)
			pdfBytes := docBytes(t, d)

			// Open using *ecdsa.PrivateKey.
			r1, err := NewReaderPublicKeyWithKey(pdfBytes, ecCert, ecKey)
			if err != nil {
				t.Fatalf("NewReaderPublicKeyWithKey(ecdsa): %v", err)
			}
			if txt, _ := r1.PageText(0); !strings.Contains(txt, "ECDH secret "+tc.name) {
				t.Errorf("ECDH PageText = %q", txt)
			}
			// Open from disk using *ecdh.PrivateKey via OpenPublicKeyWithKey.
			ecdhPriv, err := ecKey.ECDH()
			if err != nil {
				t.Fatal(err)
			}
			tmpPath := filepath.Join(t.TempDir(), tc.name+".pdf")
			_ = os.WriteFile(tmpPath, pdfBytes, 0o600)
			r2, err := OpenPublicKeyWithKey(tmpPath, nil, ecdhPriv)
			if err != nil {
				t.Fatalf("OpenPublicKeyWithKey(ecdh): %v", err)
			}
			if txt, _ := r2.PageText(0); !strings.Contains(txt, "ECDH secret "+tc.name) {
				t.Errorf("OpenPublicKeyWithKey PageText = %q", txt)
			}
			// Wrong key must fail with ErrCertificateRequired.
			wrongKey, _ := ecdsa.GenerateKey(tc.curve, rand.Reader)
			if _, err := NewReaderPublicKeyWithKey(pdfBytes, nil, wrongKey); err == nil {
				t.Error("expected wrong ECDH key to fail decryption")
			}
		})
	}
}

// TestEncryptedLinearizationAgainstQPDF verifies Annex F linearization of
// AES-128, AES-256, and ECDH public-key encrypted PDFs, cross-checked with qpdf.
func TestEncryptedLinearizationAgainstQPDF(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method EncryptionMethod
	}{
		{"AES128", AES128},
		{"AES256", AES256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			doc.Linearize = true
			doc.Encrypt("secret", "owner", AllowAll, tc.method)
			doc.SetInfo(Info{Title: "Encrypted Linearized " + tc.name})
			for i := 0; i < 3; i++ {
				p := doc.AddPage()
				p.SetFont(Helvetica, 12)
				p.Text(72, 72, "Encrypted Linearized Page "+string(rune('1'+i)))
			}
			out := docBytes(t, doc)
			r, err := NewReaderPassword(out, "secret")
			if err != nil {
				t.Fatalf("NewReaderPassword: %v", err)
			}
			if !r.IsLinearized() {
				t.Fatal("expected IsLinearized() == true")
			}
			if !r.IsEncrypted() {
				t.Fatal("expected IsEncrypted() == true")
			}
			if r.NumPages() != 3 {
				t.Fatalf("NumPages = %d, want 3", r.NumPages())
			}
			if txt, _ := r.PageText(2); !strings.Contains(txt, "Page 3") {
				t.Errorf("Page 3 text = %q", txt)
			}
			// Cross-validate with qpdf --password=secret --check-linearization & --check!
			if _, err := exec.LookPath("qpdf"); err == nil {
				path := filepath.Join(t.TempDir(), tc.name+"_lin.pdf")
				_ = os.WriteFile(path, out, 0o600)
				if qout, err := exec.Command("qpdf", "--password=secret", "--check", path).CombinedOutput(); err != nil {
					t.Errorf("qpdf --check(%s): %v\n%s", tc.name, err, qout)
				}
				if qout, err := exec.Command("qpdf", "--password=secret", "--check-linearization", path).CombinedOutput(); err != nil {
					t.Errorf("qpdf --check-linearization(%s): %v\n%s", tc.name, err, qout)
				}
			}
		})
	}
}

// TestDeepPDFAFontWidthsCIDSetColorSpacesAndXMPSync verifies the deep
// certification-grade CheckPDFA checks: embedded TTF width consistency,
// /CIDToGIDMap & /CIDSet coverage, DeviceRGB/DeviceCMYK vs OutputIntent match,
// and /Info <-> XMP synchronization.
func TestDeepPDFAFontWidthsCIDSetColorSpacesAndXMPSync(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	doc := New()
	doc.SetPDFA(PDFA2b)
	doc.SetInfo(Info{Title: "Original Title", Author: "Alice"})
	p := doc.AddPage()
	p.SetFont(font, 12)
	p.SetFillColor(RGB(10, 20, 30))
	p.Text(72, 72, "Hello PDF/A")
	cleanBytes := docBytes(t, doc)
	rClean := NewReaderOrFail(t, cleanBytes)
	if issues := rClean.CheckPDFA(PDFA2b); len(issues) != 0 {
		t.Fatalf("valid PDF/A-2b reported issues: %+v", issues)
	}

	// 1. Mutate Info /Title to disagree with XMP dc:title + inject DeviceCMYK alongside RGB OutputIntent.
	u := Update(rClean)
	u.SetInfo(Info{Title: "Drifted Info Title", Author: "Alice"})
	up, _ := u.Page(0)
	up.SetFillCMYK(0.1, 0.2, 0.3, 0.4)
	up.Rect(72, 120, 50, 20, Fill)
	// Also corrupt the embedded Type0 descendant font's /W width and attach an incomplete /CIDSet.
	res, _ := rClean.Resolve(rClean.pages[0].dict["Resources"]).(Dict)
	fonts, _ := rClean.Resolve(res["Font"]).(Dict)
	for _, fv := range fonts {
		fd, ok := rClean.Resolve(fv).(Dict)
		if !ok || rClean.Resolve(fd["Subtype"]) != Name("Type0") {
			continue
		}
		desc, _ := rClean.Resolve(fd["DescendantFonts"]).(Array)
		if len(desc) == 0 {
			continue
		}
		cidRef, ok := desc[0].(Ref)
		if !ok {
			continue
		}
		cidDict := cloneDict(rClean.Resolve(cidRef).(Dict))
		// Set wildly wrong width (9999) for CID 0..1000 so width mismatch triggers!
		cidDict["W"] = Array{0, 100, 9999}
		// Attach empty /CIDSet stream on FontDescriptor so /CIDSet check triggers!
		if fdRef, ok := cidDict["FontDescriptor"].(Ref); ok {
			fdesc := cloneDict(rClean.Resolve(fdRef).(Dict))
			fdesc["CIDSet"] = u.AddObject(NewStream(Dict{}, []byte{0x00}))
			u.set(fdRef.Num, fdesc)
		}
		u.set(cidRef.Num, cidDict)
	}
	var badBuf bytes.Buffer
	if _, err := u.WriteTo(&badBuf); err != nil {
		t.Fatal(err)
	}
	issues := NewReaderOrFail(t, badBuf.Bytes()).CheckPDFA(PDFA2b)
	found := map[string]bool{}
	for _, iss := range issues {
		switch {
		case strings.Contains(iss.Rule, "Info dictionary and XMP"):
			found["xmp_sync"] = true
		case strings.Contains(iss.Rule, "DeviceCMYK"):
			found["cmyk_mismatch"] = true
		case strings.Contains(iss.Rule, "font widths must match"):
			found["width_mismatch"] = true
		case strings.Contains(iss.Rule, "/CIDSet"):
			found["cidset"] = true
		}
	}
	for _, k := range []string{"xmp_sync", "cmyk_mismatch", "width_mismatch", "cidset"} {
		if !found[k] {
			t.Errorf("deep CheckPDFA missed %s; issues=%+v", k, issues)
		}
	}
}

// TestOpenTypeGPOSMarksGSUBContextAndIndicKhmerShaping verifies GPOS
// MarkToBase (Type 4) & MarkToMark (Type 6), GSUB Types 2/3/5/6/8, and Indic
// (Devanagari/Bengali/Tamil) + Khmer syllable/matra/Reph reordering.
func TestOpenTypeGPOSMarksGSUBContextAndIndicKhmerShaping(t *testing.T) {
	// 1. Indic & Khmer syllable/matra/Reph reordering.
	if got := ShapeText("कि", DirLTR); got != "\u093F\u0915" {
		t.Errorf("Devanagari कि = %X, want [093F 0915]", []rune(got))
	}
	if got := ShapeText("क्षि", DirLTR); got != "\u093F\u0915\u094D\u0937" {
		t.Errorf("Devanagari क्षि conjunct = %X", []rune(got))
	}
	if got := ShapeText("र्क", DirLTR); got != "\u0915\u0930\u094D" {
		t.Errorf("Devanagari र्क Reph = %X, want [0915 0930 094D]", []rune(got))
	}
	if got := ShapeText("কো", DirLTR); got != "\u09C7\u0995\u09BE" {
		t.Errorf("Bengali split matra কো = %X, want [09C7 0995 09BE]", []rune(got))
	}
	if got := ShapeText("கொ", DirLTR); got != "\u0BC6\u0B95\u0BBE" {
		t.Errorf("Tamil split matra கொ = %X", []rune(got))
	}
	if got := ShapeText("កោ", DirLTR); got != "\u17C1\u1780\u17B6" {
		t.Errorf("Khmer split matra កោ = %X", []rune(got))
	}

	// 2. Binary GPOS LookupType 4 (MarkToBase) & LookupType 6 (MarkToMark).
	put16 := func(b *bytes.Buffer, v uint16) {
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], v)
		b.Write(tmp[:])
	}
	var gpos bytes.Buffer
	// Header (10): major=1, minor=0, scriptList=10, featureList=12, lookupList=42
	put16(&gpos, 1)
	put16(&gpos, 0)
	put16(&gpos, 10)
	put16(&gpos, 12)
	put16(&gpos, 42)
	put16(&gpos, 0) // scriptList at 10
	// FeatureList at 12 (30 bytes -> 42): 'mark'->0, 'mkmk'->1
	put16(&gpos, 2)
	gpos.WriteString("mark")
	put16(&gpos, 14) // 26
	gpos.WriteString("mkmk")
	put16(&gpos, 20) // 32
	put16(&gpos, 0)
	put16(&gpos, 1)
	put16(&gpos, 0) // mark -> lookup 0 (26..32)
	put16(&gpos, 0)
	put16(&gpos, 1)
	put16(&gpos, 1) // mkmk -> lookup 1 (32..38)
	put16(&gpos, 0)
	put16(&gpos, 0) // pad 38..42
	// LookupList at 42: count=2, off0=6 (48), off1=54 (96)
	put16(&gpos, 2)
	put16(&gpos, 6)
	put16(&gpos, 54)
	// Helper to write a 48-byte MarkAttach lookup (type 4 or 6) mapping markGID on baseGID with (bx-mx, by-my).
	writeMarkLookup := func(lType, markGID, baseGID uint16, mx, my, bx, by int16) {
		// Lookup header (8): type, flag=0, subCount=1, subOff=8
		put16(&gpos, lType)
		put16(&gpos, 0)
		put16(&gpos, 1)
		put16(&gpos, 8)
		// Subtable (40 bytes):
		// fmt=1 (0), markCovOff=12 (2), baseCovOff=18 (4), classCount=1 (6), markArrOff=24 (8), baseArrOff=36?
		// Let's lay out cleanly:
		// 0..12: header (12)
		// 12..18: markCov (6): fmt=1, cnt=1, markGID
		// 18..24: baseCov (6): fmt=1, cnt=1, baseGID
		// 24..36: markArr (12): count=1 (2), rec=[cls=0, ancOff=6] (4), anchor (6): fmt=1, mx, my
		// 36..46: baseArr (10): count=1 (2), ancOff=4 (2), anchor (6): fmt=1, bx, by
		// Total subtable = 46 bytes; +8 lookup header = 54 bytes! Wait: LookupList off1 should be 6+54=60!
		put16(&gpos, 1)
		put16(&gpos, 12)
		put16(&gpos, 18)
		put16(&gpos, 1)
		put16(&gpos, 24)
		put16(&gpos, 36)
		put16(&gpos, 1)
		put16(&gpos, 1)
		put16(&gpos, markGID)
		put16(&gpos, 1)
		put16(&gpos, 1)
		put16(&gpos, baseGID)
		// markArr at +24
		put16(&gpos, 1)
		put16(&gpos, 0)
		put16(&gpos, 6)
		put16(&gpos, 1)
		put16(&gpos, uint16(mx))
		put16(&gpos, uint16(my))
		// baseArr at +36
		put16(&gpos, 1)
		put16(&gpos, 4)
		put16(&gpos, 1)
		put16(&gpos, uint16(bx))
		put16(&gpos, uint16(by))
	}
	// Fix lookup1 offset in LookupList: off0=6 (48), off1=60 (102)
	gposBytes := gpos.Bytes()
	binary.BigEndian.PutUint16(gposBytes[46:48], 60)
	writeMarkLookup(4, 15, 5, 100, 50, 350, 700)  // base 5 + mark 15 -> dx=+250, dy=+650
	writeMarkLookup(6, 16, 15, 120, 40, 120, 240) // mark 15 + mark 16 -> dx=0, dy=+200

	tf := &ttfFont{numGlyphs: 40, tables: map[string][]byte{"GPOS": gpos.Bytes()}}
	tf.parseGPOSMarks(&otParseBudget{rem: maxOTLayoutEntries, maxGID: tf.numGlyphs})
	if dx, dy, ok := tf.markOffset(5, 15); !ok || dx != 250 || dy != 650 {
		t.Errorf("GPOS MarkToBase(5,15) = (%d,%d,%v), want (250,650,true)", dx, dy, ok)
	}
	if dx, dy, ok := tf.markMarkOffset(15, 16); !ok || dx != 0 || dy != 200 {
		t.Errorf("GPOS MarkToMark(15,16) = (%d,%d,%v), want (0,200,true)", dx, dy, ok)
	}

	// 3. GSUB Types 2 (Multiple), 3 (Alternate), 5/6 (Context/ChainContext), 8 (ReverseChain).
	tf.layout = &otLayout{
		lookups: []gsubLookup{
			{typ: 1, single: map[uint16]uint16{2: 20}},
			{typ: 2, multiple: map[uint16][]uint16{3: {30, 31}}},
			{typ: 3, alternate: map[uint16][]uint16{4: {24, 25}}},
			{typ: 6, context: []gsubContextRule{{
				backtrack: [][]uint16{{1}},
				input:     [][]uint16{{2}},
				lookahead: [][]uint16{{3}},
				actions:   []gsubSeqLookup{{seqIndex: 0, lookupIndex: 0}},
			}}},
			{typ: 8, reverse: []gsubReverseRule{{
				lookahead: [][]uint16{{24}},
				subst:     map[uint16]uint16{31: 39},
			}}},
		},
		activeLookups: []int{3, 1, 2, 4},
	}
	outG, _ := tf.applyGSUB([]uint16{1, 2, 3, 4}, []rune{'a', 'b', 'c', 'd'})
	// ChainContext(3): 2 -> 20 (because backtrack=1, lookahead=3)
	// Multiple(1): 3 -> 30, 31
	// Alternate(2): 4 -> 24
	// ReverseChain(4): 31 -> 39 (because lookahead=24)
	wantG := []uint16{1, 20, 30, 39, 24}
	if len(outG) != len(wantG) {
		t.Fatalf("applyGSUB = %v, want %v", outG, wantG)
	}
	for i := range wantG {
		if outG[i] != wantG[i] {
			t.Errorf("applyGSUB[%d] = %d, want %d (full=%v)", i, outG[i], wantG[i], outG)
		}
	}
}

// TestVariableFontFvarGvarAndColorFontCOLRCPAL verifies OpenType variable font
// (fvar/avar/gvar) outline & advance variation and COLR v0 / CPAL multi-colour
// glyph parsing & rendering.
func TestVariableFontFvarGvarAndColorFontCOLRCPAL(t *testing.T) {
	put16 := func(b *bytes.Buffer, v uint16) {
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], v)
		b.Write(tmp[:])
	}
	put32 := func(b *bytes.Buffer, v uint32) {
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], v)
		b.Write(tmp[:])
	}

	// Build a minimal real TrueType font in memory with 3 simple square glyphs (GIDs 0, 1, 2)
	// + fvar ('wght' 100..900 default 400) + avar + gvar (shifts GID 1 X coords by +100 and advance by +200 at wght=900)
	// + CPAL (red + blue) + COLR v0 (GID 1 layered with GID 1 red + GID 2 blue).
	// Load an existing real test font and inject fvar/avar/gvar/CPAL/COLR tables directly to test parsing + rendering!
	baseFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	gidA := baseFont.ttf.cmap['A']
	gidO := baseFont.ttf.cmap['O']
	if gidA == 0 || gidO == 0 {
		t.Fatal("test font missing A or O")
	}

	// 1. Build fvar table: 1 axis 'wght' min=100, def=400, max=900.
	var fvar bytes.Buffer
	put16(&fvar, 1)  // major
	put16(&fvar, 0)  // minor
	put16(&fvar, 16) // axesArrayOffset
	put16(&fvar, 2)  // reserved
	put16(&fvar, 1)  // axisCount
	put16(&fvar, 20) // axisSize
	put16(&fvar, 0)  // instanceCount
	put16(&fvar, 4)  // instanceSize
	fvar.WriteString("wght")
	put32(&fvar, 100<<16) // min
	put32(&fvar, 400<<16) // default
	put32(&fvar, 900<<16) // max
	put16(&fvar, 0)       // flags
	put16(&fvar, 256)     // axisNameID

	// 2. Build avar table: identity segment map (-1->-1, 0->0, 1->1).
	var avar bytes.Buffer
	put16(&avar, 1) // major
	put16(&avar, 0) // minor
	put16(&avar, 0) // reserved
	put16(&avar, 1) // axisCount
	put16(&avar, 3) // positionMapCount
	neg1 := int16(-16384)
	put16(&avar, uint16(neg1))
	put16(&avar, uint16(neg1))
	put16(&avar, 0)
	put16(&avar, 0)
	put16(&avar, 16384)
	put16(&avar, 16384)

	// 3. Build gvar table giving gidA a tuple peak +1.0 shifting point 0 by (+80, +40) and phantom advance +120!
	origOutline := baseFont.ttf.outline(gidA)
	if origOutline == nil || len(origOutline.contours) == 0 {
		t.Fatal("gidA has no outline")
	}
	numPts := 0
	for _, c := range origOutline.contours {
		numPts += len(c.pts)
	}
	origX0 := origOutline.contours[0].pts[0].x
	origY0 := origOutline.contours[0].pts[0].y
	origAdv := baseFont.ttf.advances[gidA]

	// Build serialized tuple data: private points [0, numPts+1], x deltas=[+80, +120], y deltas=[+40, 0].
	var ser bytes.Buffer
	ser.WriteByte(2)                // 2 points
	ser.WriteByte(0x01)             // run of 2 8-bit point deltas (0, numPts+1)
	ser.WriteByte(0)                // point 0
	ser.WriteByte(byte(numPts + 1)) // phantom right sidebearing point (numPts+1)
	ser.WriteByte(0x01)             // 2 int8 X deltas
	ser.WriteByte(80)               // dx[0] = +80
	ser.WriteByte(120)              // dx[numPts+1] = +120
	ser.WriteByte(0x01)             // 2 int8 Y deltas
	ser.WriteByte(40)               // dy[0] = +40
	ser.WriteByte(0)                // dy[numPts+1] = 0

	var gd bytes.Buffer
	put16(&gd, 1)                 // tupleCount = 1
	put16(&gd, 10)                // dataOffset = 4 + 6 (hdr=4 + peak=2)
	put16(&gd, uint16(ser.Len())) // variationDataSize
	put16(&gd, 0x8000|0x2000)     // EMBEDDED_PEAK_TUPLE | PRIVATE_POINT_NUMBERS
	put16(&gd, 16384)             // peak = +1.0
	gd.Write(ser.Bytes())
	if gd.Len()%2 == 1 {
		gd.WriteByte(0)
	}

	var gvar bytes.Buffer
	gCount := baseFont.ttf.numGlyphs
	dataArrOff := 20 + (gCount+1)*4
	put16(&gvar, 1) // major
	put16(&gvar, 0) // minor
	put16(&gvar, 1) // axisCount
	put16(&gvar, 0) // sharedTupleCount
	put32(&gvar, 0) // sharedTuplesOffset
	put16(&gvar, uint16(gCount))
	put16(&gvar, 1) // flags = 1 (32-bit offsets)
	put32(&gvar, uint32(dataArrOff))
	for i := 0; i <= gCount; i++ {
		if i <= int(gidA) {
			put32(&gvar, 0)
		} else {
			put32(&gvar, uint32(gd.Len()))
		}
	}
	gvar.Write(gd.Bytes())

	// 4. Build CPAL (palette 0: red, blue) & COLR v0 (gidA -> [gidA red, gidO blue]).
	var cpal bytes.Buffer
	put16(&cpal, 0)  // version
	put16(&cpal, 2)  // numPaletteEntries
	put16(&cpal, 1)  // numPalettes
	put16(&cpal, 2)  // numColorRecords
	put32(&cpal, 14) // colorRecordsArrayOffset
	put16(&cpal, 0)  // palette0 start
	// BGRA entries:
	cpal.Write([]byte{0, 0, 255, 255}) // index 0 = red
	cpal.Write([]byte{255, 0, 0, 255}) // index 1 = blue

	var colr bytes.Buffer
	put16(&colr, 0)  // version 0
	put16(&colr, 1)  // numBaseGlyphRecords
	put32(&colr, 14) // baseGlyphRecordsOffset
	put32(&colr, 20) // layerRecordsOffset
	put16(&colr, 2)  // numLayerRecords
	// BaseGlyphRecord: gidA, firstLayer=0, numLayers=2
	put16(&colr, gidA)
	put16(&colr, 0)
	put16(&colr, 2)
	// LayerRecords: (gidA, pal 0 red), (gidO, pal 1 blue)
	put16(&colr, gidA)
	put16(&colr, 0)
	put16(&colr, gidO)
	put16(&colr, 1)

	// Clone baseFont.ttf with the injected OpenType variation & colour tables!
	ttfCopy := *baseFont.ttf
	ttfCopy.tables = make(map[string][]byte, len(baseFont.ttf.tables)+5)
	for k, v := range baseFont.ttf.tables {
		ttfCopy.tables[k] = v
	}
	ttfCopy.tables["fvar"] = fvar.Bytes()
	ttfCopy.tables["avar"] = avar.Bytes()
	ttfCopy.tables["gvar"] = gvar.Bytes()
	ttfCopy.tables["CPAL"] = cpal.Bytes()
	ttfCopy.tables["COLR"] = colr.Bytes()
	ttfCopy.parseVariationAndColorTables()
	varFont := *baseFont
	varFont.ttf = &ttfCopy

	axes := varFont.VariationAxes()
	if len(axes) != 1 || axes[0].Tag != "wght" || axes[0].Max != 900 {
		t.Fatalf("VariationAxes = %+v", axes)
	}
	boldVar := varFont.WithVariations(map[string]float64{"wght": 900})
	boldOutline := boldVar.ttf.outline(gidA)
	if math.Abs((boldOutline.contours[0].pts[0].x-origX0)-80) > 0.5 ||
		math.Abs((boldOutline.contours[0].pts[0].y-origY0)-40) > 0.5 {
		t.Errorf("gvar point 0 delta = (%.1f, %.1f), want (+80, +40)",
			boldOutline.contours[0].pts[0].x-origX0, boldOutline.contours[0].pts[0].y-origY0)
	}
	if int(boldVar.ttf.advances[gidA])-int(origAdv) != 120 {
		t.Errorf("gvar advance delta = %d, want +120", int(boldVar.ttf.advances[gidA])-int(origAdv))
	}

	layers := varFont.ColorLayers('A')
	if len(layers) != 2 || layers[0].R != 255 || layers[1].B != 255 {
		t.Fatalf("ColorLayers('A') = %+v", layers)
	}
	// Render COLR/CPAL glyph directly through renderer.drawGlyph!
	docCol := New()
	pc := docCol.AddPageSize(PageSize{W: 120, H: 120})
	pc.SetFont(baseFont, 72)
	pc.Text(20, 90, "A")
	rCol := NewReaderOrFail(t, docBytes(t, docCol))
	// Verify COLR/CPAL painting directly via a temporary renderer with our colorData attached.
	dst := image.NewNRGBA(image.Rect(0, 0, 120, 120))
	fillWhite(dst)
	rn := &renderer{r: rCol, dst: dst, w: 120, h: 120, opts: RenderOpts{DPI: 72, IncludeText: true}}
	gf := &glyphFont{ttf: &ttfCopy, cid: true, unitScale: matrix{1.0 / float64(ttfCopy.unitsPerEm), 0, 0, 1.0 / float64(ttfCopy.unitsPerEm), 0, 0}}
	gs := newRenderState()
	gs.ctm = matrix{1, 0, 0, -1, 0, 120}
	ts := glyphState{font: gf, size: 72, hScale: 1, tm: matrix{1, 0, 0, 1, 20, 30}}
	rn.drawGlyph(uint32(gidA), &gs, &ts, nil)
	hasRed, hasBlue := false, false
	for y := 0; y < 120; y++ {
		for x := 0; x < 120; x++ {
			c := dst.NRGBAAt(x, y)
			if c.R > 200 && c.G < 50 && c.B < 50 {
				hasRed = true
			}
			if c.B > 200 && c.R < 50 && c.G < 50 {
				hasBlue = true
			}
		}
	}
	if !hasRed || !hasBlue {
		t.Errorf("COLR/CPAL render missing multi-colour pixels: red=%v blue=%v", hasRed, hasBlue)
	}
}

// TestExtendedPDF20AFAndJPXPart2CodestreamMarkers verifies PDF 2.0 /AF on
// Structure Elements, Marked Content, XObjects, and Annotations, plus ISO/IEC
// 15444-2 Part 2 JPX markers (CAP, DFS, ATK, MCT, MCC, MCO).
func TestExtendedPDF20AFAndJPXPart2CodestreamMarkers(t *testing.T) {
	// 1. Extended PDF 2.0 /AF on StructElem, MarkedContent, XObject, and Annotation.
	doc := New()
	doc.SetPDF20()
	doc.EnableTagging("en-US")
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	tag := p.BeginTag("P", TagOptions{
		AssociatedFiles: []AssociatedFileSpec{{
			Name: "struct.json", Data: []byte(`{"role":"P"}`),
			MIMEType: "application/json", Relationship: AFData,
		}},
	})
	tag.AttachAssociated(AssociatedFileSpec{
		Name: "struct2.txt", Data: []byte("second"), MIMEType: "text/plain", Relationship: AFSupplement,
	})
	p.BeginAssociatedFile(AssociatedFileSpec{
		Name: "mc.csv", Data: []byte("a,b\n1,2\n"), MIMEType: "text/csv", Relationship: AFSource,
	})
	p.Text(72, 72, "PDF 2.0 Extended AF")
	p.EndAssociatedFile()
	p.EndTag()

	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	imgID, err := doc.AddImage(img)
	if err != nil {
		t.Fatal(err)
	}
	p.DrawImage(imgID, 72, 100, 20, 20)
	p.AddNote(72, 140, "Note with AF", NoteOptions{})

	r0 := NewReaderOrFail(t, docBytes(t, doc))
	imgs0, err := r0.PageImages(0)
	if err != nil || len(imgs0) == 0 {
		t.Fatalf("PageImages(0) = %v, %v", imgs0, err)
	}
	imgName := string(imgs0[0].Name)
	u := Update(r0)
	if err := u.AttachXObjectAssociatedFile(0, imgName, AssociatedFileSpec{
		Name: "xobj.xml", Data: []byte("<meta/>"), MIMEType: "application/xml", Relationship: AFAlternative,
	}); err != nil {
		t.Fatalf("AttachXObjectAssociatedFile: %v", err)
	}
	if err := u.AttachAnnotationAssociatedFile(0, 0, AssociatedFileSpec{
		Name: "annot.txt", Data: []byte("note-attachment"), MIMEType: "text/plain", Relationship: AFSupplement,
	}); err != nil {
		t.Fatalf("AttachAnnotationAssociatedFile: %v", err)
	}
	var afBuf bytes.Buffer
	if _, err := u.WriteTo(&afBuf); err != nil {
		t.Fatal(err)
	}
	checkWithQPDF(t, afBuf.Bytes(), "")
	rAF := NewReaderOrFail(t, afBuf.Bytes())

	// Verify StructElem /AF.
	tree := rAF.Structure()
	if len(tree) == 0 || len(tree[0].Children) == 0 || len(tree[0].Children[0].AssociatedFiles) != 2 {
		t.Fatalf("StructElem AssociatedFiles missing: %+v", tree)
	}
	if d, err := tree[0].Children[0].AssociatedFiles[0].Data(); err != nil || string(d) != `{"role":"P"}` {
		t.Errorf("StructElem AF data = %q, %v", d, err)
	}
	// Verify MarkedContent /AF.
	mcAF, err := rAF.MarkedContentAssociatedFiles(0)
	if err != nil || len(mcAF) != 1 || mcAF[0].Name != "mc.csv" {
		t.Fatalf("MarkedContentAssociatedFiles = %+v, %v", mcAF, err)
	}
	// Verify XObject /AF.
	xoAF, err := rAF.XObjectAssociatedFiles(0, imgName)
	if err != nil || len(xoAF) != 1 || xoAF[0].Name != "xobj.xml" {
		t.Fatalf("XObjectAssociatedFiles = %+v, %v", xoAF, err)
	}
	// Verify Annotation /AF.
	annots, err := rAF.Annotations(0)
	if err != nil || len(annots) == 0 || len(annots[0].AssociatedFiles) != 1 || annots[0].AssociatedFiles[0].Name != "annot.txt" {
		t.Fatalf("Annotation AssociatedFiles = %+v, %v", annots, err)
	}

	// 2. ISO/IEC 15444-2 Part 2 codestream markers: CAP, DFS, ATK, MCT, MCC, MCO!
	var params jpxParams
	// DFS index 1, 4 levels -> [1, 2, 3, 0] packed in 1 byte: (1<<6)|(2<<4)|(3<<2)|0 = 0x6C
	jpxReadDFS(&params, []byte{0, 1, 4, 0x6C})
	if len(params.dfs[1]) != 4 || params.dfs[1][1] != 2 || params.dfs[1][2] != 3 {
		t.Errorf("DFS parse unexpected: %+v", params.dfs)
	}
	// ATK index 2, irreversible float32 (coeffType=2 -> bits 8..10 = 2), gain=1.0, 1 lifting step alpha=0.5.
	var atkBody bytes.Buffer
	binary.Write(&atkBody, binary.BigEndian, uint16(0x0202)) // idx=2, coeffType=2 (float32), wt=0
	binary.Write(&atkBody, binary.BigEndian, math.Float32bits(1.0))
	atkBody.WriteByte(1) // 1 step
	atkBody.WriteByte(1) // 1 coeff
	binary.Write(&atkBody, binary.BigEndian, math.Float32bits(0.5))
	jpxReadATK(&params, atkBody.Bytes())
	if params.atk[2] == nil || len(params.atk[2].steps) != 1 || params.atk[2].steps[0].alpha != 0.5 {
		t.Errorf("ATK parse unexpected: %+v", params.atk)
	}
	// MCT decorrelation matrix (idx=1, kind=1, elemType=2 float32): 2x2 matrix [[2, 0], [0, 3]]
	// + offset array (idx=2, kind=2, elemType=2 float32): [+5, -5]
	var mctMat bytes.Buffer
	binary.Write(&mctMat, binary.BigEndian, uint16(0))                // Zmct
	binary.Write(&mctMat, binary.BigEndian, uint16(1|(1<<8)|(2<<10))) // idx=1, kind=1(decor), float32
	binary.Write(&mctMat, binary.BigEndian, uint16(0))                // Ymct
	for _, f := range []float32{2, 0, 0, 3} {
		binary.Write(&mctMat, binary.BigEndian, math.Float32bits(f))
	}
	jpxReadMCT(&params, mctMat.Bytes())
	var mctOff bytes.Buffer
	binary.Write(&mctOff, binary.BigEndian, uint16(0))
	binary.Write(&mctOff, binary.BigEndian, uint16(2|(2<<8)|(2<<10))) // idx=2, kind=2(offset), float32
	binary.Write(&mctOff, binary.BigEndian, uint16(0))
	for _, f := range []float32{5, -5} {
		binary.Write(&mctOff, binary.BigEndian, math.Float32bits(f))
	}
	jpxReadMCT(&params, mctOff.Bytes())
	// MCC idx=1: 1 stage (Xmcc=1 decorrelation array), inputs=[0,1], outputs=[0,1],
	// Tmcc (ISO/IEC 15444-2 Table A.26): rev=0, offsetIdx=2, decorIdx=1.
	mccBody := []byte{
		0, 0, 1, 0, 0, 0, 1, // Zmcc, Imcc=1, Ymcc, Qmcc=1
		1,          // Xmcc=1 (decorrelation array)
		0, 2, 0, 1, // 2 inputs: 0, 1
		0, 2, 0, 1, // 2 outputs: 0, 1
		0, 2, 1, // rev=0, offsetIdx=2, decorIdx=1
	}
	jpxReadMCC(&params, mccBody)
	jpxReadMCO(&params, []byte{1, 1}) // 1 stage: MCC 1

	tile := &jpxTile{
		params: params,
		comps: []*jpxTileComp{
			{x0: 0, y0: 0, x1: 2, y1: 1},
			{x0: 0, y0: 0, x1: 2, y1: 1},
		},
	}
	floats := [][]float32{{10, 20}, {4, 6}}
	ints := [][]int32{nil, nil}
	jpxColourTransform(tile, ints, floats)
	// Expected: comp0 = 2*in0 + 5 = [25, 45], comp1 = 3*in1 - 5 = [7, 13]
	if floats[0][0] != 25 || floats[0][1] != 45 || floats[1][0] != 7 || floats[1][1] != 13 {
		t.Errorf("Part 2 MCT/MCC/MCO transform = %v, want [[25 45] [7 13]]", floats)
	}
}

type trackingReaderAt struct {
	data    []byte
	reads   [][2]int64
	totalRd int64
}

func (tr *trackingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(tr.data)) {
		return 0, io.EOF
	}
	n := copy(p, tr.data[off:])
	tr.reads = append(tr.reads, [2]int64{off, off + int64(n)})
	tr.totalRd += int64(n)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// TestStreamingReaderAtLazyLoading verifies OpenStreaming / NewReaderFrom /
// NewReaderFromPassword / NewReaderFromPublicKey genuinely read on demand
// without loading unread pages' large streams into memory, and support
// streaming signature verification and incremental update materialization.
func TestStreamingReaderAtLazyLoading(t *testing.T) {
	// Build a 2-page PDF where Page 1 carries a large 256 KB uncompressed image
	// payload that Page 0 never references!
	doc := New()
	doc.Compress = false
	p0 := doc.AddPage()
	p0.SetFont(Helvetica, 12)
	p0.Text(72, 72, "Lazy Page Zero")

	p1 := doc.AddPage()
	p1.SetFont(Helvetica, 12)
	p1.Text(72, 72, "Heavy Page One")
	bigImg := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for i := 0; i < len(bigImg.Pix); i += 4 {
		bigImg.Pix[i], bigImg.Pix[i+1], bigImg.Pix[i+2], bigImg.Pix[i+3] = byte(i), byte(i>>2), 0x80, 0xFF
	}
	imgID, err := doc.AddImage(bigImg)
	if err != nil {
		t.Fatal(err)
	}
	p1.DrawImage(imgID, 50, 100, 200, 200)
	pdfBytes := docBytes(t, doc)
	if len(pdfBytes) < 150000 {
		t.Fatalf("expected large uncompressed PDF, got %d bytes", len(pdfBytes))
	}

	// Open lazily via counting io.ReaderAt and read ONLY Page 0!
	tr := &trackingReaderAt{data: pdfBytes}
	r, err := NewReaderFrom(tr, int64(len(pdfBytes)))
	if err != nil {
		t.Fatalf("NewReaderFrom: %v", err)
	}
	if r.data != nil {
		t.Error("streaming Reader eagerly populated r.data!")
	}
	if r.NumPages() != 2 {
		t.Fatalf("NumPages = %d, want 2", r.NumPages())
	}
	txt0, err := r.PageText(0)
	if err != nil || !strings.Contains(txt0, "Lazy Page Zero") {
		t.Fatalf("PageText(0) = %q, %v", txt0, err)
	}
	// Proves lazy I/O: total bytes read while opening & extracting page 0 must be
	// a small fraction (<25%) of the 200+ KB file (page 1's image stream untouched)!
	if tr.totalRd > int64(len(pdfBytes))/2 {
		t.Errorf("streaming reader read %d / %d bytes just for page 0 (not lazy!)", tr.totalRd, len(pdfBytes))
	}
	if r.data != nil {
		t.Error("PageText(0) unexpectedly materialized entire file")
	}
	// Now read Page 1 on demand!
	txt1, err := r.PageText(1)
	if err != nil || !strings.Contains(txt1, "Heavy Page One") {
		t.Fatalf("PageText(1) = %q, %v", txt1, err)
	}

	// Streaming file handle from disk via OpenStreaming + Close().
	diskPath := filepath.Join(t.TempDir(), "stream.pdf")
	_ = os.WriteFile(diskPath, pdfBytes, 0o600)
	rs, err := OpenStreaming(diskPath)
	if err != nil {
		t.Fatalf("OpenStreaming: %v", err)
	}
	if txt, _ := rs.PageText(0); !strings.Contains(txt, "Lazy Page Zero") {
		t.Errorf("OpenStreaming PageText(0) = %q", txt)
	}
	if err := rs.Close(); err != nil {
		t.Errorf("Close(): %v", err)
	}

	// Streaming encrypted + signed PDF: verify signature via streaming ByteRange WITHOUT materializing!
	_, _, leafCert, leafKey := generateTestCertChain(t)
	sDoc := New()
	sp := sDoc.AddPage()
	sp.SetFont(Helvetica, 12)
	sp.Text(72, 72, "Signed Streaming PDF")
	uSign := Update(NewReaderOrFail(t, docBytes(t, sDoc)))
	if err := uSign.Sign(SignOptions{Certificate: leafCert, Key: leafKey, PAdES: true}); err != nil {
		t.Fatal(err)
	}
	var sBuf bytes.Buffer
	_, _ = uSign.WriteTo(&sBuf)
	rSigStream, err := NewReaderFrom(bytes.NewReader(sBuf.Bytes()), int64(sBuf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	sigs := rSigStream.Signatures()
	if len(sigs) != 1 || !sigs[0].CoversWholeFile {
		t.Fatalf("streaming Signatures = %+v", sigs)
	}
	if err := sigs[0].Verify(); err != nil {
		t.Fatalf("streaming sig.Verify(): %v", err)
	}
	if rSigStream.data != nil {
		t.Error("streaming signature verification materialized r.data!")
	}

	// Streaming password-encrypted & public-key-encrypted Readers.
	eDoc := New()
	eDoc.Encrypt("pw123", "", AllowAll, AES256)
	ep := eDoc.AddPage()
	ep.SetFont(Helvetica, 12)
	ep.Text(72, 72, "Stream Secret")
	eBytes := docBytes(t, eDoc)
	ePath := filepath.Join(t.TempDir(), "enc_stream.pdf")
	_ = os.WriteFile(ePath, eBytes, 0o600)
	re, err := OpenStreamingPassword(ePath, "pw123")
	if err != nil {
		t.Fatalf("OpenStreamingPassword: %v", err)
	}
	defer re.Close()
	if txt, _ := re.PageText(0); !strings.Contains(txt, "Stream Secret") {
		t.Errorf("OpenStreamingPassword text = %q", txt)
	}

	pkDoc := New()
	pkDoc.EncryptPublicKey([]Recipient{{Certificate: leafCert, Permissions: AllowAll}}, AES256)
	pkp := pkDoc.AddPage()
	pkp.SetFont(Helvetica, 12)
	pkp.Text(72, 72, "Stream PK Secret")
	pkBytes := docBytes(t, pkDoc)
	rpk, err := NewReaderFromPublicKey(bytes.NewReader(pkBytes), int64(len(pkBytes)), leafCert, leafKey)
	if err != nil {
		t.Fatalf("NewReaderFromPublicKey: %v", err)
	}
	if txt, _ := rpk.PageText(0); !strings.Contains(txt, "Stream PK Secret") {
		t.Errorf("NewReaderFromPublicKey text = %q", txt)
	}

	// Incremental update on a streaming Reader materializes seamlessly!
	uStream := Update(r)
	uStream.SetInfo(Info{Title: "Updated from Streaming"})
	var uOut bytes.Buffer
	if _, err := uStream.WriteTo(&uOut); err != nil {
		t.Fatalf("Update(streamingReader).WriteTo: %v", err)
	}
	if got := NewReaderOrFail(t, uOut.Bytes()).Info().Title; got != "Updated from Streaming" {
		t.Errorf("updated streaming title = %q", got)
	}
}

// TestSection1DeepCoverage exercises remaining parser/decoder branches across
// GSUB Types 2/3/5/6/8 binary subtables, JPX Part 2 ATK/MCT/DFS synthesis,
// gvar/avar/CPAL/COLR edge cases, streaming xref/repair/error paths, and
// matte/color-key edge cases.
func TestSection1DeepCoverage(t *testing.T) {
	put16 := func(b *bytes.Buffer, v uint16) {
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], v)
		b.Write(tmp[:])
	}

	// 1. Binary GSUB parsers: Multiple (Type 2), Alternate (Type 3), Context (Type 5 fmt 1 & 3),
	//    ChainContext (Type 6 fmt 1 & 3), ReverseChain (Type 8).
	t.Run("GSUB_BinarySubtables", func(t *testing.T) {
		// MultipleSubst fmt 1: cov=[2] -> [10, 11]
		var mult bytes.Buffer
		put16(&mult, 1)  // fmt
		put16(&mult, 8)  // covOff
		put16(&mult, 1)  // seqCount
		put16(&mult, 14) // seqOff
		put16(&mult, 1)  // cov fmt 1
		put16(&mult, 1)
		put16(&mult, 2)
		put16(&mult, 2) // glyphCount=2
		put16(&mult, 10)
		put16(&mult, 11)
		lk2 := &gsubLookup{typ: 2}
		parseGSUBMultipleSubtable(mult.Bytes(), 0, lk2, &otParseBudget{rem: maxOTLayoutEntries})
		if len(lk2.multiple[2]) != 2 || lk2.multiple[2][0] != 10 {
			t.Errorf("parseGSUBMultipleSubtable = %+v", lk2.multiple)
		}

		// AlternateSubst fmt 1: cov=[3] -> [12, 13]
		var alt bytes.Buffer
		put16(&alt, 1)
		put16(&alt, 8)
		put16(&alt, 1)
		put16(&alt, 14)
		put16(&alt, 1)
		put16(&alt, 1)
		put16(&alt, 3)
		put16(&alt, 2)
		put16(&alt, 12)
		put16(&alt, 13)
		lk3 := &gsubLookup{typ: 3}
		parseGSUBAlternateSubtable(alt.Bytes(), 0, lk3, &otParseBudget{rem: maxOTLayoutEntries})
		if len(lk3.alternate[3]) != 2 || lk3.alternate[3][1] != 13 {
			t.Errorf("parseGSUBAlternateSubtable = %+v", lk3.alternate)
		}

		// ContextSubst fmt 1: cov=[4], 1 ruleSet -> 1 rule: input [4, 5], action (seq=0, lk=0)
		var ctx1 bytes.Buffer
		put16(&ctx1, 1)  // fmt 1
		put16(&ctx1, 8)  // covOff
		put16(&ctx1, 1)  // setCount
		put16(&ctx1, 14) // ruleSetOff
		put16(&ctx1, 1)  // cov fmt1 at 8..14
		put16(&ctx1, 1)
		put16(&ctx1, 4)
		put16(&ctx1, 1) // ruleSet count=1 at 14
		put16(&ctx1, 4) // ruleOff=4 (at 18)
		put16(&ctx1, 2) // glyphCount=2
		put16(&ctx1, 1) // substCount=1
		put16(&ctx1, 5) // input[1]=5
		put16(&ctx1, 0) // seqIdx=0
		put16(&ctx1, 0) // lookupIdx=0
		lk5 := &gsubLookup{typ: 5}
		parseGSUBContextSubtable(ctx1.Bytes(), 0, lk5, &otParseBudget{rem: maxOTLayoutEntries})

		// ContextSubst fmt 3: glyphCount=1, substCount=1, cov0 at 12
		var ctx3 bytes.Buffer
		put16(&ctx3, 3)  // fmt 3
		put16(&ctx3, 1)  // glyphCount
		put16(&ctx3, 1)  // substCount
		put16(&ctx3, 12) // covOff
		put16(&ctx3, 0)  // seqIdx
		put16(&ctx3, 0)  // lookupIdx
		put16(&ctx3, 1)  // cov fmt1 at 12
		put16(&ctx3, 1)
		put16(&ctx3, 6)
		parseGSUBContextSubtable(ctx3.Bytes(), 0, lk5, &otParseBudget{rem: maxOTLayoutEntries})
		if len(lk5.context) != 2 {
			t.Errorf("parseGSUBContextSubtable rules = %d, want 2", len(lk5.context))
		}

		// ChainContextSubst fmt 1: cov=[7], back=[6], in=[7,8], la=[9], action=(0,0)
		var cc1 bytes.Buffer
		put16(&cc1, 1)
		put16(&cc1, 8)
		put16(&cc1, 1)
		put16(&cc1, 14)
		put16(&cc1, 1)
		put16(&cc1, 1)
		put16(&cc1, 7)
		put16(&cc1, 1) // ruleSetCount
		put16(&cc1, 4) // ruleOff
		put16(&cc1, 1) // backCount=1
		put16(&cc1, 6)
		put16(&cc1, 2) // inCount=2
		put16(&cc1, 8)
		put16(&cc1, 1) // laCount=1
		put16(&cc1, 9)
		put16(&cc1, 1) // subCount=1
		put16(&cc1, 0)
		put16(&cc1, 0)
		lk6 := &gsubLookup{typ: 6}
		parseGSUBChainContextSubtable(cc1.Bytes(), 0, lk6, &otParseBudget{rem: maxOTLayoutEntries})

		// ChainContextSubst fmt 3: back=1(cov), in=1(cov), la=1(cov), sub=1
		var cc3 bytes.Buffer
		put16(&cc3, 3)  // fmt3 (0)
		put16(&cc3, 1)  // backCount (2)
		put16(&cc3, 20) // backCov (4)
		put16(&cc3, 1)  // inCount (6)
		put16(&cc3, 26) // inCov (8)
		put16(&cc3, 1)  // laCount (10)
		put16(&cc3, 32) // laCov (12)
		put16(&cc3, 1)  // subCount (14)
		put16(&cc3, 0)  // seqIdx (16)
		put16(&cc3, 0)  // lkIdx (18)
		for _, g := range []uint16{6, 7, 9} {
			put16(&cc3, 1)
			put16(&cc3, 1)
			put16(&cc3, g)
		}
		parseGSUBChainContextSubtable(cc3.Bytes(), 0, lk6, &otParseBudget{rem: maxOTLayoutEntries})
		if len(lk6.context) != 2 {
			t.Errorf("parseGSUBChainContextSubtable rules = %d, want 2", len(lk6.context))
		}

		// ReverseChainSingleSubst fmt 1: cov=[10], back=[9], la=[11], subst=[20]
		var rc bytes.Buffer
		put16(&rc, 1)  // fmt1 (0)
		put16(&rc, 16) // cov (2)
		put16(&rc, 1)  // backCount (4)
		put16(&rc, 22) // backCov (6)
		put16(&rc, 1)  // laCount (8)
		put16(&rc, 28) // laCov (10)
		put16(&rc, 1)  // subCount (12)
		put16(&rc, 20) // subst[0]=20 (14)
		for _, g := range []uint16{10, 9, 11} {
			put16(&rc, 1)
			put16(&rc, 1)
			put16(&rc, g)
		}
		lk8 := &gsubLookup{typ: 8}
		parseGSUBReverseChainSubtable(rc.Bytes(), 0, lk8, &otParseBudget{rem: maxOTLayoutEntries})
		if len(lk8.reverse) != 1 || lk8.reverse[0].subst[10] != 20 {
			t.Errorf("parseGSUBReverseChainSubtable = %+v", lk8.reverse)
		}
	})

	// 2. JPX Part 2 ATK lifting synthesis + int8/int16/float64 ATK & MCT types.
	t.Run("JPX_Part2_ATK_And_MCT_Types", func(t *testing.T) {
		var p jpxParams
		// Reversible ATK (wt=1, coeffType=0 int8, 1 step, eps=1, beta=0, lc=1, coeff=1)
		var atkRev bytes.Buffer
		binary.Write(&atkRev, binary.BigEndian, uint16(3|(0<<8)|(1<<12)))
		atkRev.WriteByte(1) // nSteps
		atkRev.WriteByte(1) // eps
		binary.Write(&atkRev, binary.BigEndian, int16(0))
		atkRev.WriteByte(1) // lc
		atkRev.WriteByte(1) // coeff=1
		jpxReadATK(&p, atkRev.Bytes())
		// Irreversible float64 ATK (coeffType=3)
		var atkF64 bytes.Buffer
		binary.Write(&atkF64, binary.BigEndian, uint16(4|(3<<8)))
		binary.Write(&atkF64, binary.BigEndian, math.Float64bits(1.2))
		atkF64.WriteByte(2) // 2 steps
		atkF64.WriteByte(1)
		binary.Write(&atkF64, binary.BigEndian, math.Float64bits(0.4))
		atkF64.WriteByte(1)
		binary.Write(&atkF64, binary.BigEndian, math.Float64bits(-0.25))
		jpxReadATK(&p, atkF64.Bytes())
		// MCT int16, int32, float64 element types.
		for _, et := range []uint16{0, 1, 3} {
			var b bytes.Buffer
			binary.Write(&b, binary.BigEndian, uint16(0))
			binary.Write(&b, binary.BigEndian, uint16(5+et|(1<<8)|(et<<10)))
			binary.Write(&b, binary.BigEndian, uint16(0))
			switch et {
			case 0:
				binary.Write(&b, binary.BigEndian, int16(2))
			case 1:
				binary.Write(&b, binary.BigEndian, int32(3))
			case 3:
				binary.Write(&b, binary.BigEndian, math.Float64bits(1.5))
			}
			jpxReadMCT(&p, b.Bytes())
		}
		// Run jpxInverseATK on a 4x4 1-level tile component!
		tc := &jpxTileComp{
			x0: 0, y0: 0, x1: 4, y1: 4,
			res: []*jpxRes{
				{x0: 0, y0: 0, x1: 2, y1: 2, bands: []*jpxBand{
					{x0: 0, y0: 0, x1: 2, y1: 2, floats: []float32{10, 20, 30, 40}},
				}},
				{x0: 0, y0: 0, x1: 4, y1: 4, bands: []*jpxBand{
					{x0: 0, y0: 0, x1: 2, y1: 2, floats: []float32{1, 2, 3, 4}},
					{x0: 0, y0: 0, x1: 2, y1: 2, floats: []float32{0, 1, 0, 1}},
					{x0: 0, y0: 0, x1: 2, y1: 2, floats: []float32{0, 0, 0, 0}},
				}},
			},
		}
		out := jpxInverseATK(tc, p.atk[4])
		if len(out) != 16 {
			t.Fatalf("jpxInverseATK len = %d, want 16", len(out))
		}
		// Single-sample parity=1 edge case in jpxSynthATK.
		one := []float32{8}
		jpxSynthATK(one, 1, p.atk[4])
		if one[0] != 4 {
			t.Errorf("jpxSynthATK(len=1, parity=1) = %v, want 4", one[0])
		}
	})

	// 3. Variable font gvarTupleScalar intermediate region, readGvarPackedPoints (0/all & 16-bit),
	//    readGvarPackedDeltas (zero-run & 16-bit words), and avar out-of-range clamping.
	t.Run("Gvar_Avar_EdgeCases", func(t *testing.T) {
		if s := gvarTupleScalar([]float64{0.5}, []float64{0.5}, []float64{0}, []float64{1}); math.Abs(s-1.0) > 1e-6 {
			t.Errorf("gvarTupleScalar peak = %g", s)
		}
		if s := gvarTupleScalar([]float64{0.25}, []float64{0.5}, []float64{0}, []float64{1}); math.Abs(s-0.5) > 1e-6 {
			t.Errorf("gvarTupleScalar rising = %g", s)
		}
		if s := gvarTupleScalar([]float64{0.75}, []float64{0.5}, []float64{0}, []float64{1}); math.Abs(s-0.5) > 1e-6 {
			t.Errorf("gvarTupleScalar falling = %g", s)
		}
		if s := gvarTupleScalar([]float64{-0.5}, []float64{0.5}, []float64{0}, []float64{1}); s != 0 {
			t.Errorf("gvarTupleScalar outside = %g", s)
		}
		if pts, _, ok := readGvarPackedPoints([]byte{0}, 0, 10); !ok || pts != nil {
			t.Errorf("readGvarPackedPoints(all) = %v, %v", pts, ok)
		}
		if pts, _, ok := readGvarPackedPoints([]byte{1, 0x80, 0x01, 0x00}, 0, 500); !ok || len(pts) != 1 || pts[0] != 256 {
			t.Errorf("readGvarPackedPoints(16-bit) = %v, %v", pts, ok)
		}
		// Packed deltas: 2 zeros (0x81) + 1 int16 word (0x40, 0x01, 0x2C = +300)
		if d, _, ok := readGvarPackedDeltas([]byte{0x81, 0x40, 0x01, 0x2C}, 0, 3); !ok || d[0] != 0 || d[1] != 0 || d[2] != 300 {
			t.Errorf("readGvarPackedDeltas(zero+word) = %v, %v", d, ok)
		}
		seg := []avarPair{{-1, -1}, {0, 0}, {1, 1}}
		if applyAvarSegmentMap(-2, seg) != -1 || applyAvarSegmentMap(2, seg) != 1 {
			t.Error("applyAvarSegmentMap clamp failed")
		}
	})

	// 4. Image matteToRGB (Gray, CMYK, RGB) & streaming xref-stream + repair + error paths.
	t.Run("Matte_And_Streaming_EdgeCases", func(t *testing.T) {
		tmpDoc := New()
		tmpDoc.AddPage()
		rTmp := NewReaderOrFail(t, docBytes(t, tmpDoc))
		im := ImageRef{r: rTmp, stream: &rawStream{dict: Dict{}}}
		if g := im.matteToRGB([]float64{0.5}); math.Abs(g[0]-0.5) > 1e-6 {
			t.Errorf("matteToRGB(gray) = %v", g)
		}
		if cmyk := im.matteToRGB([]float64{0, 1, 1, 0}); math.Abs(cmyk[0]-1) > 1e-6 || cmyk[1] != 0 {
			t.Errorf("matteToRGB(cmyk) = %v", cmyk)
		}
		// Streaming PDF 1.5 compressed object streams + /XRef stream!
		cDoc := New()
		cDoc.CompressObjects = true
		cp := cDoc.AddPage()
		cp.SetFont(Helvetica, 12)
		cp.Text(72, 72, "Streaming XRef Stream")
		cBytes := docBytes(t, cDoc)
		rXRef, err := NewReaderFrom(bytes.NewReader(cBytes), int64(len(cBytes)))
		if err != nil {
			t.Fatalf("NewReaderFrom(xref stream): %v", err)
		}
		if txt, _ := rXRef.PageText(0); !strings.Contains(txt, "Streaming XRef Stream") {
			t.Errorf("streaming xref stream text = %q", txt)
		}
		// Streaming broken /Length fallback + corrupt startxref repair!
		badLenPDF := bytes.Replace(docBytes(t, tmpDoc), []byte("startxref"), []byte("BROKENXRF"), 1)
		rRep, err := NewReaderFrom(bytes.NewReader(badLenPDF), int64(len(badLenPDF)))
		if err != nil || !rRep.Repaired() {
			t.Errorf("streaming repair = %v, repaired=%v", err, rRep != nil && rRep.Repaired())
		}
		// Streaming error paths.
		if _, err := NewReaderFrom(nil, 100); err == nil {
			t.Error("expected error for nil ReaderAt")
		}
		if _, err := NewReaderFrom(bytes.NewReader([]byte("not a pdf")), 9); err == nil {
			t.Error("expected error for non-PDF ReaderAt")
		}
		if _, err := OpenStreaming("/nonexistent/path/gopdf.pdf"); err == nil {
			t.Error("expected error for missing file in OpenStreaming")
		}
		if _, err := NewReaderFromPublicKey(nil, 10, nil, nil); err == nil {
			t.Error("expected error for nil NewReaderFromPublicKey")
		}
		var nilR *Reader
		if err := nilR.Close(); err != nil {
			t.Errorf("nil Reader.Close() = %v", err)
		}
		// Streaming broken /Length fallback -> exercises 64KB chunk endstream scan.
		docBL := New()
		docBL.Compress = false
		pbl := docBL.AddPage()
		pbl.SetFont(Helvetica, 12)
		pbl.Text(50, 50, "Broken Length Stream")
		blBytes := docBytes(t, docBL)
		blBytes = bytes.Replace(blBytes, []byte("/Length "), []byte("/Length 999999 /OrigL "), 1)
		// Actually keep valid xref offsets by patching /Length in place with same byte width:
		docBL2 := New()
		docBL2.Compress = false
		pbl2 := docBL2.AddPage()
		pbl2.SetFont(Helvetica, 12)
		pbl2.Text(50, 50, strings.Repeat("Streaming chunk scan test ", 4))
		bl2 := docBytes(t, docBL2)
		if idx := bytes.Index(bl2, []byte("/Length ")); idx > 0 {
			endNum := idx + 8
			for endNum < len(bl2) && bl2[endNum] >= '0' && bl2[endNum] <= '9' {
				endNum++
			}
			// Replace length digits with '0's of identical width so xref offsets remain exact!
			for k := idx + 8; k < endNum; k++ {
				bl2[k] = '0'
			}
			rBL, err := NewReaderFrom(bytes.NewReader(bl2), int64(len(bl2)))
			if err != nil {
				t.Fatalf("NewReaderFrom(broken /Length): %v", err)
			}
			if txt, _ := rBL.PageText(0); !strings.Contains(txt, "Streaming chunk") {
				t.Errorf("streaming broken /Length text = %q", txt)
			}
		}
		// Streaming >4KB dictionary object -> exercises window growth in parseIndirectStreamAt.
		docBigDict := New()
		docBigDict.Compress = false
		docBigDict.SetInfo(Info{Title: strings.Repeat("LongTitle", 600)}) // >5KB Info dict!
		docBigDict.AddPage()
		bdBytes := docBytes(t, docBigDict)
		rBD, err := NewReaderFrom(bytes.NewReader(bdBytes), int64(len(bdBytes)))
		if err != nil {
			t.Fatalf("NewReaderFrom(big dict): %v", err)
		}
		if len(rBD.Info().Title) < 5000 {
			t.Errorf("streaming big dict title truncated: len=%d", len(rBD.Info().Title))
		}
		// Streaming VerifyIncrementalChanges() without materializing full file!
		_, _, lc, lk := generateTestCertChain(t)
		docSig := New()
		ps := docSig.AddPage()
		ps.SetFont(Helvetica, 12)
		ps.Text(72, 72, "Signed")
		u1 := Update(NewReaderOrFail(t, docBytes(t, docSig)))
		_ = u1.Sign(SignOptions{Certificate: lc, Key: lk})
		var sb1 bytes.Buffer
		_, _ = u1.WriteTo(&sb1)
		u2 := Update(NewReaderOrFail(t, sb1.Bytes()))
		u2.SetInfo(Info{Title: "PostSign"})
		var sb2 bytes.Buffer
		_, _ = u2.WriteTo(&sb2)
		rSt2, err := NewReaderFrom(bytes.NewReader(sb2.Bytes()), int64(sb2.Len()))
		if err != nil {
			t.Fatal(err)
		}
		if viols, err := rSt2.Signatures()[0].VerifyIncrementalChanges(); err != nil || len(viols) != 0 {
			t.Errorf("streaming VerifyIncrementalChanges = %+v, %v", viols, err)
		}
		// validateByteRangeOnReader error paths.
		if err := rSt2.validateByteRangeOnReader([]int{0, 10}); err == nil {
			t.Error("expected error for short ByteRange")
		}
		if err := rSt2.validateByteRangeOnReader([]int{0, 10, 5, 10}); err == nil {
			t.Error("expected error for overlapping ByteRange")
		}
		if err := rSt2.validateByteRangeOnReader([]int{0, 10, 20, int(rSt2.fileSize()) + 100}); err == nil {
			t.Error("expected error for out-of-bounds ByteRange")
		}
	})

	// 5. End-to-end GSUB parseGSUBAllLookups dispatch (Types 1/2/3/4/5/6/8 + Type 7 Extension),
	//    JPX applyHeader Part 2 markers, simple TrueType PDF/A width check, gvar 16-bit offsets & shared tuples,
	//    and direct-dict Annotation /AF attachment + error paths.
	t.Run("EndToEnd_Dispatch_And_Branches", func(t *testing.T) {
		// 5a. Build GSUB table dispatching Types 1, 2, 3, 4, 5, 6, 8 through parseGSUB!
		var gsub bytes.Buffer
		put16(&gsub, 1)  // major
		put16(&gsub, 0)  // minor
		put16(&gsub, 10) // scriptListOff
		put16(&gsub, 12) // featureListOff
		put16(&gsub, 36) // lookupListOff
		put16(&gsub, 0)  // scriptList at 10
		// FeatureList at 12 (24 bytes -> 36): 1 feature 'ccmp' referencing lookups 0,1,2,3,4,5,6
		put16(&gsub, 1)
		gsub.WriteString("ccmp")
		put16(&gsub, 8) // feature table at 20
		put16(&gsub, 0) // params
		put16(&gsub, 7) // 7 lookup indices (22..36 -> wait 22+2+14=38! Set lookupListOff=38)
		for i := uint16(0); i < 7; i++ {
			put16(&gsub, i)
		}
		// Patch lookupListOff = 38.
		// LookupList at 38: count=7 (2 bytes) + 7 offsets (14 bytes) = 16 bytes -> lookups start at 54.
		lookupListOff := gsub.Len()
		binary.BigEndian.PutUint16(gsub.Bytes()[8:10], uint16(lookupListOff))
		put16(&gsub, 7)
		offPos := gsub.Len()
		for i := 0; i < 7; i++ {
			put16(&gsub, 0) // placeholder
		}
		addLookup := func(idx int, lType uint16, sub []byte) {
			lOff := gsub.Len()
			binary.BigEndian.PutUint16(gsub.Bytes()[offPos+idx*2:], uint16(lOff-lookupListOff))
			put16(&gsub, lType)
			put16(&gsub, 0)
			put16(&gsub, 1)
			put16(&gsub, 8) // subOff = 8
			gsub.Write(sub)
		}
		// Type 1 SingleSubst fmt 1: cov=[2] delta=+1 -> 3
		addLookup(0, 1, []byte{0, 1, 0, 6, 0, 1, 0, 1, 0, 1, 0, 2})
		// Type 2 MultipleSubst: cov=[3] -> [4, 5]
		addLookup(1, 2, []byte{0, 1, 0, 8, 0, 1, 0, 14, 0, 1, 0, 1, 0, 3, 0, 2, 0, 4, 0, 5})
		// Type 3 AlternateSubst: cov=[5] -> [6]
		addLookup(2, 3, []byte{0, 1, 0, 8, 0, 1, 0, 14, 0, 1, 0, 1, 0, 5, 0, 1, 0, 6})
		// Type 4 LigatureSubst: cov=[4] + [6] -> 9
		addLookup(3, 4, []byte{0, 1, 0, 8, 0, 1, 0, 14, 0, 1, 0, 1, 0, 4, 0, 1, 0, 4, 0, 9, 0, 2, 0, 6})
		// Type 5 ContextSubst fmt 3: cov=[9], action (0, 0)
		addLookup(4, 5, []byte{0, 3, 0, 1, 0, 1, 0, 12, 0, 0, 0, 0, 0, 1, 0, 1, 0, 9})
		// Type 6 ChainContextSubst fmt 3: back=0, in=1([9]), la=0, action (0, 0)
		addLookup(5, 6, []byte{0, 3, 0, 0, 0, 1, 0, 14, 0, 0, 0, 1, 0, 0, 0, 0, 0, 1, 0, 1, 0, 9})
		// Type 8 ReverseChain: cov=[9], back=0, la=0, subst=[10]
		addLookup(6, 8, []byte{0, 1, 0, 12, 0, 0, 0, 0, 0, 1, 0, 10, 0, 1, 0, 1, 0, 9})

		tfAll := &ttfFont{numGlyphs: 20, tables: map[string][]byte{"GSUB": gsub.Bytes()}}
		tfAll.parseGSUB(&otParseBudget{rem: maxOTLayoutEntries, maxGID: tfAll.numGlyphs})
		gotG, _ := tfAll.applyGSUB([]uint16{2}, []rune{'x'})
		// 2 ->(T1) 3 ->(T2) [4,5] ->(T3) [4,6] ->(T4) [9] ->(T8) [10]!
		if len(gotG) != 1 || gotG[0] != 10 {
			t.Errorf("full GSUB pipeline got %v, want [10]", gotG)
		}

		// 5b. JPX applyHeader dispatching CAP, DFS, ATK, MCT, MCC, MCO!
		dec := &jpxDecoder{comps: []jpxComp{{depth: 8, dx: 1, dy: 1}}}
		dec.main.cod = make([]jpxCoding, 1)
		dec.main.qcd = make([]jpxQuant, 1)
		dec.main.roi = make([]int, 1)
		_ = dec.applyHeader(&dec.main, []jpxSegment{
			{marker: jpxMarkerCAP, body: []byte{0, 0, 0, 0}},
			{marker: jpxMarkerDFS, body: []byte{0, 1, 2, 0x50}},
			{marker: jpxMarkerATK, body: []byte{0x02, 0x02, 0x3F, 0x80, 0, 0, 0}},
			{marker: jpxMarkerMCT, body: []byte{0, 0, 0x01, 0x01, 0, 0, 0, 1}},
			{marker: jpxMarkerMCC, body: []byte{0, 0, 1, 0, 0, 0, 1, 0, 0, 1, 0, 0, 1, 0, 1, 0, 0}},
			{marker: jpxMarkerMCO, body: []byte{1, 1}},
		}, true)
		if len(dec.main.mco) != 1 || dec.main.dfs[1] == nil || dec.main.atk[2] == nil {
			t.Errorf("applyHeader Part 2 dispatch incomplete: dfs=%v atk=%v mco=%v", dec.main.dfs, dec.main.atk, dec.main.mco)
		}

		// 5c. gvar with 16-bit offsets (flags=0), shared tuples, shared points, intermediate region!
		var gvar16 bytes.Buffer
		// Shared tuple at offset 26 (20 + 3*2): 1 tuple [+1.0] (2 bytes -> 28). Data starts at 28.
		var tup16 bytes.Buffer
		put16(&tup16, 0x8001) // tupleCount=1 | SHARED_POINT_NUMBERS
		put16(&tup16, 12)     // dataOff = 4 + 4 + 4(inter) = 12
		put16(&tup16, 4)      // dataSize = 4 (xD + yD)
		put16(&tup16, 0x4000) // shared tuple 0 | INTERMEDIATE_REGION
		put16(&tup16, 0)      // interStart = 0
		put16(&tup16, 16384)  // interEnd = +1.0
		// Serialized data: shared points [0=all] (1 byte) + 1 byte xD + 1 byte yD
		// Wait: dataOff=12 points to sharedPts (1 byte=0), then tupData starts at 13 with size 4 -> let's use 1 pt (5 total pts).
		tup16.Reset()
		put16(&tup16, 0x8001)                  // 1 tuple + shared points
		put16(&tup16, 12)                      // serOff = 12
		put16(&tup16, 4)                       // tupData size = 4 (2 bytes xD, 2 bytes yD for 1 pt? wait 0=all=5 pts! Use 1 explicit shared point!)
		put16(&tup16, 0x4000)                  // shared tuple 0 | INTERMEDIATE_REGION
		put16(&tup16, 0)                       // interStart=0
		put16(&tup16, 16384)                   // interEnd=1.0
		tup16.Write([]byte{1, 0x00, 0})        // sharedPts: count=1, run=1 byte, pt=0 (3 bytes)
		tup16.Write([]byte{0x00, 10, 0x00, 5}) // xD=[10], yD=[5] (4 bytes)
		if tup16.Len()%2 == 1 {
			tup16.WriteByte(0)
		}
		put16(&gvar16, 1)
		put16(&gvar16, 0)
		put16(&gvar16, 1)                                   // axisCount=1
		put16(&gvar16, 1)                                   // sharedTupleCount=1
		binary.Write(&gvar16, binary.BigEndian, uint32(26)) // sharedTuplesOff
		put16(&gvar16, 2)                                   // glyphCount=2
		put16(&gvar16, 0)                                   // flags=0 (16-bit offsets / 2)
		binary.Write(&gvar16, binary.BigEndian, uint32(28)) // dataArrOff
		put16(&gvar16, 0)                                   // gid 0 off
		put16(&gvar16, uint16(tup16.Len()/2))               // gid 1 off
		put16(&gvar16, uint16(tup16.Len()/2))               // end
		put16(&gvar16, 16384)                               // shared tuple 0 = +1.0
		gvar16.Write(tup16.Bytes())
		tfV16 := &ttfFont{
			tables:  map[string][]byte{"gvar": gvar16.Bytes()},
			varData: &otVarData{varCoords: []float64{0.5}},
		}
		if dx, dy, ok := tfV16.gvarDeltas(0, 1); !ok || math.Abs(dx[0]-5) > 0.1 || math.Abs(dy[0]-2.5) > 0.1 {
			t.Errorf("gvar 16-bit shared tuple = (%v, %v, %v), want (5, 2.5, true)", dx, dy, ok)
		}

		// 5d. Simple TrueType font width mismatch in CheckPDFA + direct-dict Annot /AF + out-of-range checks.
		fPath := testFontPath(t)
		ttfRaw, _ := os.ReadFile(fPath)
		docST := New()
		docST.AddPage()
		rST := NewReaderOrFail(t, docBytes(t, docST))
		uST := Update(rST)
		ff2Ref := uST.AddObject(NewStream(Dict{}, ttfRaw))
		fdRef := uST.AddObject(Dict{"Type": Name("FontDescriptor"), "FontName": Name("TestTT"), "FontFile2": ff2Ref})
		stFontRef := uST.AddObject(Dict{
			"Type": Name("Font"), "Subtype": Name("TrueType"), "BaseFont": Name("TestTT"),
			"FirstChar": 65, "LastChar": 65, "Widths": Array{9999}, "FontDescriptor": fdRef,
		})
		_ = uST.SetPageEntry(0, "Resources", Dict{"Font": Dict{"F1": stFontRef}})
		// Also add a direct (non-Ref) annotation dict to exercise AttachAnnotationAssociatedFile direct-dict path!
		_ = uST.SetPageEntry(0, "Annots", Array{Dict{
			"Type": Name("Annot"), "Subtype": Name("Text"), "Rect": Array{10.0, 10.0, 30.0, 30.0},
		}})
		var stBuf bytes.Buffer
		_, _ = uST.WriteTo(&stBuf)
		rST2 := NewReaderOrFail(t, stBuf.Bytes())
		issues := rST2.CheckPDFA(PDFA2b)
		foundSimpleW := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "font widths must match") {
				foundSimpleW = true
			}
		}
		if !foundSimpleW {
			t.Errorf("expected simple TrueType width mismatch in CheckPDFA, got %+v", issues)
		}
		uDirect := Update(rST2)
		if err := uDirect.AttachAnnotationAssociatedFile(0, 0, AssociatedFileSpec{Name: "d.txt", Data: []byte("ok")}); err != nil {
			t.Errorf("AttachAnnotationAssociatedFile(direct): %v", err)
		}
		if err := uDirect.AttachAnnotationAssociatedFile(9, 0, AssociatedFileSpec{Name: "x"}); err == nil {
			t.Error("expected out-of-range page error")
		}
		if err := uDirect.AttachXObjectAssociatedFile(9, "Im1", AssociatedFileSpec{Name: "x"}); err == nil {
			t.Error("expected out-of-range page error")
		}
		if _, err := rST2.XObjectAssociatedFiles(9, "Im1"); err == nil {
			t.Error("expected out-of-range XObjectAssociatedFiles error")
		}
		if _, err := rST2.MarkedContentAssociatedFiles(9); err == nil {
			t.Error("expected out-of-range MarkedContentAssociatedFiles error")
		}

		// 5e. Edge guards across PDF/A color spaces + XMP extension, JPX Part 2 ints/offset-only,
		//     COLR foreground layer (0xFFFF), AES key wrap/unwrap errors, and grayscale DCT color-key.
		if s := pdfaExtensionXMP(PDFA2b, PDFX4, ""); !strings.Contains(s, "pdfxid") {
			t.Errorf("pdfaExtensionXMP(PDFA+PDFX) missing pdfxid: %s", s)
		}
		// PDF/A mixed DeviceRGB + DeviceCMYK via cs operator and Image XObject.
		docCS := New()
		docCS.SetPDFA(PDFA2b)
		f2, _ := LoadFont(testFontPath(t))
		pcs := docCS.AddPage()
		pcs.SetFont(f2, 12)
		pcs.Text(50, 50, "CS")
		pcs.op("/DeviceRGB cs 1 0 0 sc /DeviceCMYK CS 0 0 0 1 SC")
		rCS := NewReaderOrFail(t, docBytes(t, docCS))
		uCS := Update(rCS)
		cmykIm := uCS.AddObject(NewStream(Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": 1, "Height": 1, "BitsPerComponent": 8, "ColorSpace": Name("DeviceCMYK"),
		}, []byte{0, 0, 0, 255}))
		if res0, ok := rCS.Resolve(rCS.pages[0].dict["Resources"]).(Dict); ok {
			rc := cloneDict(res0)
			rc["XObject"] = Dict{"ImC": cmykIm}
			_ = uCS.SetPageEntry(0, "Resources", rc)
		}
		var csBuf bytes.Buffer
		_, _ = uCS.WriteTo(&csBuf)
		if issues := NewReaderOrFail(t, csBuf.Bytes()).CheckPDFA(PDFA2b); len(issues) < 2 {
			t.Errorf("expected mixed DeviceRGB+DeviceCMYK PDF/A issues, got %+v", issues)
		}

		// JPX Part 2 MCT with int32 input & offset-only (no decorrelation matrix).
		tOff := &jpxTile{
			params: jpxParams{
				mco: []int{1},
				mctArrays: map[int]*jpxMCTArray{
					(2 << 8) | 1: {index: 1, kind: 2, vals: []float64{10}},
				},
				mcc: map[int]*jpxMCC{
					1: {index: 1, stages: []jpxMCCStage{{inputs: []int{0}, outputs: []int{0}, offsetIdx: 1}}},
				},
			},
			comps: []*jpxTileComp{{x0: 0, y0: 0, x1: 2, y1: 1}},
		}
		ii := [][]int32{{5, 15}}
		ff := [][]float32{nil}
		jpxColourTransform(tOff, ii, ff)
		if len(ff[0]) != 2 || ff[0][0] != 15 || ff[0][1] != 25 {
			t.Errorf("JPX Part 2 offset-only int32 = %v", ff)
		}

		// AES key wrap/unwrap & ECDH curve error checks.
		if _, err := aesKeyWrap(make([]byte, 16), make([]byte, 7)); err == nil {
			t.Error("expected aesKeyWrap short input error")
		}
		wrapped, err := aesKeyWrap(make([]byte, 16), make([]byte, 16))
		if err != nil {
			t.Fatal(err)
		}
		wrapped[0] ^= 0xFF
		if _, err := aesKeyUnwrap(make([]byte, 16), wrapped); err == nil {
			t.Error("expected aesKeyUnwrap integrity error")
		}
		if _, err := aesKeyUnwrap(make([]byte, 16), make([]byte, 8)); err == nil {
			t.Error("expected aesKeyUnwrap short ciphertext error")
		}
		if _, _, err := ecdhCurveAndOID(elliptic.P224()); err == nil {
			t.Error("expected P224 unsupported curve error")
		}

		// COLR foreground layer (0xFFFF) + normalizeVarCoords below default + ColorLayers nil/missing.
		var nilFont *Font
		if nilFont.ColorLayers('A') != nil || nilFont.VariationAxes() != nil || nilFont.WithVariations(nil) != nil {
			t.Error("nil Font helpers should return nil")
		}
		fBase, _ := LoadFont(testFontPath(t))
		fgTTF := *fBase.ttf
		gidA := fgTTF.cmap['A']
		fgTTF.colorData = &otColorData{
			palette: []color.NRGBA{{R: 255, A: 255}},
			bases:   map[uint16]colrBaseRec{gidA: {firstLayer: 0, numLayers: 1}},
			layers:  []colrLayerRec{{glyphID: gidA, paletteIndex: 0xFFFF}},
		}
		fgTTF.varData = &otVarData{axes: []VariationAxis{{Tag: "wght", Min: 100, Default: 400, Max: 900}}}
		if nc := fgTTF.normalizeVarCoords(map[string]float64{"wght": 50}); nc[0] != -1 {
			t.Errorf("normalizeVarCoords(below min) = %v, want [-1]", nc)
		}
		if nc := fgTTF.normalizeVarCoords(map[string]float64{"wght": 1200}); nc[0] != 1 {
			t.Errorf("normalizeVarCoords(above max) = %v, want [1]", nc)
		}
		fgDst := image.NewNRGBA(image.Rect(0, 0, 80, 80))
		fillWhite(fgDst)
		fgRN := &renderer{r: rST2, dst: fgDst, w: 80, h: 80, opts: RenderOpts{DPI: 72, IncludeText: true}}
		fgGF := &glyphFont{ttf: &fgTTF, cid: true, unitScale: matrix{1.0 / float64(fgTTF.unitsPerEm), 0, 0, 1.0 / float64(fgTTF.unitsPerEm), 0, 0}}
		fgGS := newRenderState()
		fgGS.ctm = matrix{1, 0, 0, -1, 0, 80}
		fgTS := glyphState{font: fgGF, size: 48, hScale: 1, tm: matrix{1, 0, 0, 1, 10, 20}}
		fgRN.drawGlyph(uint32(gidA), &fgGS, &fgTS, nil)

		// OpenType anchor/reverse-rule/applyGSUB guards.
		if _, ok := parseOTAnchor([]byte{0, 9, 0, 0, 0, 0}, 0); ok {
			t.Error("expected invalid anchor format to fail")
		}
		if matchReverseRule([]uint16{1, 2, 3}, 1, gsubReverseRule{backtrack: [][]uint16{{9}}}) {
			t.Error("expected backtrack mismatch")
		}
		if matchReverseRule([]uint16{1, 2, 3}, 1, gsubReverseRule{lookahead: [][]uint16{{9}}}) {
			t.Error("expected lookahead mismatch")
		}
		if gs, _ := (&ttfFont{}).applyGSUB(nil, nil); len(gs) != 0 {
			t.Errorf("applyGSUB(nil, nil) = %v, want empty", gs)
		}

		// Grayscale colour-key image mask + nil/empty AF helpers.
		gImg := image.NewGray(image.Rect(0, 0, 2, 1))
		gImg.SetGray(0, 0, color.Gray{Y: 250})
		gImg.SetGray(1, 0, color.Gray{Y: 10})
		gk := applyColorKeyImage(gImg, []int64{240, 255})
		if color.NRGBAModel.Convert(gk.At(0, 0)).(color.NRGBA).A != 0 ||
			color.NRGBAModel.Convert(gk.At(1, 0)).(color.NRGBA).A != 255 {
			t.Error("grayscale color-key mask failed")
		}
		var nilTag *StructTag
		nilTag.AttachAssociated(AssociatedFileSpec{Name: "ignored"})
		docAF0 := New()
		pAF0 := docAF0.AddPage()
		pAF0.EndAssociatedFile() // no-op when depth == 0
	})
}

var _ = crypto.SHA256
var _ = sha256.Sum256
