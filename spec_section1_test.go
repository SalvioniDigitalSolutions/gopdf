package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"
)

// TestSection1MCIDStructTextReadingOrder verifies true Tagged PDF reading-order
// extraction via MCIDs, /MCR dictionaries across pages, /Artifact exclusion,
// /ActualText overrides, and MCID-backed StructOutline headings.
func TestSection1MCIDStructTextReadingOrder(t *testing.T) {
	// Build a 2-page PDF where Page 0 paints:
	//   - Artifact header "PAGE HEADER" (must be excluded from StructText)
	//   - Column 2 FIRST in content stream (MCID 0): "Second column body."
	//   - Column 1 SECOND in content stream (MCID 1): "First column body."
	//   - Heading with NO /T title (MCID 2): "Executive Summary"
	// And Page 1 paints MCID 0: "Page two continuation."
	// Structure tree orders: H1(MCID 2) -> P(MCID 1) -> P(MCID 0) -> P(MCR Pg=1, MCID 0) -> P(ActualText="Override").
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offs := make([]int, 16)
	offs[1] = buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R /MarkInfo << /Marked true >> /StructTreeRoot 8 0 R >>\nendobj\n")
	offs[2] = buf.Len()
	buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>\nendobj\n")
	offs[3] = buf.Len()
	buf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 7 0 R >> >> /Contents 5 0 R >>\nendobj\n")
	offs[4] = buf.Len()
	buf.WriteString("4 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 7 0 R >> >> /Contents 6 0 R >>\nendobj\n")

	p0Stm := strings.Join([]string{
		"BT /F1 10 Tf",
		"/Artifact BMC 20 780 Td (PAGE HEADER) Tj EMC",
		"/P <</MCID 0>> BDC 320 700 Td (Second column body.) Tj EMC",
		"/P <</MCID 1>> BDC 40 700 Td (First column body.) Tj EMC",
		"/H1 <</MCID 2>> BDC 40 740 Td (Executive Summary) Tj EMC",
		"ET",
	}, "\n")
	offs[5] = buf.Len()
	fmt.Fprintf(&buf, "5 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(p0Stm), p0Stm)

	p1Stm := "BT /F1 12 Tf /P <</MCID 0>> BDC 40 700 Td (Page two continuation.) Tj EMC ET"
	offs[6] = buf.Len()
	fmt.Fprintf(&buf, "6 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(p1Stm), p1Stm)

	offs[7] = buf.Len()
	buf.WriteString("7 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n")
	offs[8] = buf.Len()
	buf.WriteString("8 0 obj\n<< /Type /StructTreeRoot /K 9 0 R >>\nendobj\n")
	offs[9] = buf.Len()
	buf.WriteString("9 0 obj\n<< /Type /StructElem /S /Document /P 8 0 R /K [10 0 R 11 0 R 12 0 R 13 0 R 14 0 R] >>\nendobj\n")
	offs[10] = buf.Len()
	buf.WriteString("10 0 obj\n<< /Type /StructElem /S /H1 /P 9 0 R /Pg 3 0 R /K 2 >>\nendobj\n")
	offs[11] = buf.Len()
	buf.WriteString("11 0 obj\n<< /Type /StructElem /S /P /P 9 0 R /Pg 3 0 R /K 1 >>\nendobj\n")
	offs[12] = buf.Len()
	buf.WriteString("12 0 obj\n<< /Type /StructElem /S /P /P 9 0 R /Pg 3 0 R /K 0 >>\nendobj\n")
	offs[13] = buf.Len()
	buf.WriteString("13 0 obj\n<< /Type /StructElem /S /P /P 9 0 R /K << /Type /MCR /Pg 4 0 R /MCID 0 >> >>\nendobj\n")
	offs[14] = buf.Len()
	buf.WriteString("14 0 obj\n<< /Type /StructElem /S /P /P 9 0 R /Pg 3 0 R /ActualText (Override Text) /K 0 >>\nendobj\n")

	xref := buf.Len()
	buf.WriteString("xref\n0 15\n0000000000 65535 f \n")
	for i := 1; i <= 14; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 15 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)

	r := NewReaderOrFail(t, buf.Bytes())
	got := r.StructText()
	want := "Executive Summary\nFirst column body.\nSecond column body.\nPage two continuation.\nOverride Text"
	if got != want {
		t.Errorf("StructText() =\n%q\nwant:\n%q", got, want)
	}
	if strings.Contains(got, "PAGE HEADER") {
		t.Errorf("StructText() leaked /Artifact text: %q", got)
	}
	outline := r.StructOutline()
	if len(outline) != 1 || outline[0].Level != 1 || outline[0].Text != "Executive Summary" || outline[0].Page != 0 {
		t.Errorf("MCID-backed StructOutline() = %+v, want H1 'Executive Summary' on page 0", outline)
	}
}

// TestSection1ISOTS32004EncryptedMAC verifies ISO/TS 32004:2024 whole-file MAC
// integrity protection across AES256, AES256GCM, compressed /XRef streams,
// public-key encryption, SHA-256/384/512 HMACs, tamper detection, and
// downgrade-attack rejection.
func TestSection1ISOTS32004EncryptedMAC(t *testing.T) {
	cases := []struct {
		name      string
		method    EncryptionMethod
		macAlg    MACAlgorithm
		compressO bool
	}{
		{"AES256_MACSHA256_ClassicXRef", AES256, MACSHA256, false},
		{"AES256_MACSHA384_XRefStream", AES256, MACSHA384, true},
		{"AES256GCM_MACSHA512_Coexist32003", AES256GCM, MACSHA512, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			doc.CompressObjects = tc.compressO
			doc.AddPage().Text(72, 72, "ISO/TS 32004 Integrity Protected Content")
			doc.Encrypt("mac-user", "mac-owner", AllowPrint|AllowCopy, tc.method)
			doc.EnableEncryptionMAC(tc.macAlg)
			raw := docBytes(t, doc)

			r, err := NewReaderPassword(raw, "mac-user")
			if err != nil {
				t.Fatalf("NewReaderPassword: %v", err)
			}
			if !r.HasMAC() || !r.MACRequired() {
				t.Fatalf("HasMAC=%v MACRequired=%v, want true/true", r.HasMAC(), r.MACRequired())
			}
			if !r.PermissionsVerified() {
				t.Error("PermissionsVerified() = false with MAC bit 13 cleared")
			}
			if err := r.VerifyMAC(); err != nil {
				t.Fatalf("VerifyMAC failed on valid PDF: %v", err)
			}
			if txt, err := r.PageText(0); err != nil || !strings.Contains(txt, "ISO/TS 32004 Integrity Protected Content") {
				t.Errorf("PageText = %q (err=%v)", txt, err)
			}
			var got32004, got32003 bool
			for _, ext := range r.Extensions() {
				if ext.Prefix == "ISO_" && ext.BaseVersion == "2.0" {
					if ext.ExtensionLevel == 32004 {
						got32004 = true
					}
					if ext.ExtensionLevel == 32003 {
						got32003 = true
					}
				}
			}
			if !got32004 {
				t.Errorf("Extensions missing ISO_ 32004: %+v", r.Extensions())
			}
			if tc.method == AES256GCM && !got32003 {
				t.Errorf("AES256GCM+MAC Extensions missing ISO_ 32003 coexistence: %+v", r.Extensions())
			}

			// 1-bit tamper anywhere in the encrypted PDF must fail VerifyMAC with ErrMACTampered!
			tampered := append([]byte(nil), raw...)
			stmIdx := bytes.Index(tampered, []byte("stream\n"))
			if stmIdx < 0 {
				t.Fatal("missing stream in PDF")
			}
			tampered[stmIdx+10] ^= 0x01
			rTampered, err := NewReaderPassword(tampered, "mac-user")
			if err != nil {
				t.Fatalf("open tampered PDF: %v", err)
			}
			if err := rTampered.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
				t.Errorf("tampered VerifyMAC err = %v, want ErrMACTampered", err)
			}
		})
	}

	// Public-key V=5 encryption with ISO/TS 32004 MAC!
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(55), Subject: pkix.Name{CommonName: "PK MAC"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
	}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &rsaKey.PublicKey, rsaKey)
	cert, _ := x509.ParseCertificate(der)
	pkDoc := New()
	pkDoc.AddPage().Text(72, 72, "PubKey MAC Protected")
	pkDoc.EnableEncryptionMAC(MACSHA256)
	pkDoc.EncryptPublicKey([]Recipient{{Certificate: cert, Permissions: AllowAll}}, AES256)
	pkBytes := docBytes(t, pkDoc)
	rPK, err := NewReaderPublicKey(pkBytes, cert, rsaKey)
	if err != nil {
		t.Fatalf("NewReaderPublicKey(MAC): %v", err)
	}
	if err := rPK.VerifyMAC(); err != nil {
		t.Fatalf("PubKey VerifyMAC failed: %v", err)
	}

	// Downgrade attack: strip /AuthCode from a MAC-mandatory encrypted PDF -> ErrMACTampered!
	stripped := bytes.ReplaceAll(pkBytes, []byte("/AuthCode"), []byte("/AuthXode"))
	rStrip, err := NewReaderPublicKey(stripped, cert, rsaKey)
	if err != nil {
		t.Fatalf("open stripped PDF: %v", err)
	}
	if !rStrip.MACRequired() {
		t.Error("stripped PDF should still report MACRequired() = true")
	}
	if err := rStrip.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
		t.Errorf("stripped-AuthCode VerifyMAC err = %v, want ErrMACTampered", err)
	}
}

// TestSection1ISOTS32002EllipticCurves verifies pure-Go ISO/TS 32002:2022
// elliptic curves (secp256k1, Brainpool P256r1/P384r1/P512r1, and Ed448),
// RFC 8032 §7.4 Ed448 vector compliance, CMS signing & verification, CA chain
// verification, Catalog /Extensions 32002, and tamper rejection.
func TestSection1ISOTS32002EllipticCurves(t *testing.T) {
	// 1. Official RFC 8032 §7.4 Test Vector 1 for Ed448 (bit-for-bit!).
	seed, _ := hex.DecodeString("6c82a562cb808d10d632be89c8513ebf6c929f34ddfa8c9f63c9960ef6e348a3528c8a3fcc2f044e39a3fc5b94492f8f032e7549a20098f95b")
	wantPub := "5fd7449b59b461fd2ce787ec616ad46a1da1342485a70e1f8a0ea75d80e96778edf124769b46c7061bd6783df1e50f6cd1fa1abeafe8256180"
	wantSig := "533a37f6bbe457251f023c0d88f976ae2dfb504a843e34d2074fd823d41a591f2b233f034f628281f2fd7a22ddd47d7828c59bd0a21bfd3980ff0d2028d4b18a9df63e006c5d1c2d345b925d8dc00b4104852db99ac5c7cdda8530a113a0f4dbb61149f05a7363268c71d95808ff2e652600"
	_, _, gotPub := ed448ExpandSeed(seed)
	if hex.EncodeToString(gotPub) != wantPub {
		t.Fatalf("RFC 8032 Ed448 pub:\ngot:  %x\nwant: %s", gotPub, wantPub)
	}
	gotSig := ed448Sign(seed, nil)
	if hex.EncodeToString(gotSig) != wantSig {
		t.Fatalf("RFC 8032 Ed448 sig:\ngot:  %x\nwant: %s", gotSig, wantSig)
	}
	if !ed448Verify(gotPub, nil, gotSig) {
		t.Fatal("RFC 8032 Ed448 verify failed")
	}
	badSig := append([]byte(nil), gotSig...)
	badSig[0] ^= 0x01
	if ed448Verify(gotPub, nil, badSig) {
		t.Fatal("RFC 8032 Ed448 verified tampered signature")
	}
	// Verify SHAKE256 Hash interface methods + multi-block squeeze (>136 bytes).
	sk := newSHAKE256(200)
	sk.Write([]byte("hello"))
	sk.Write(bytes.Repeat([]byte("x"), 200))
	if out := sk.Sum(nil); len(out) != 200 || sk.Size() != 200 || sk.BlockSize() != 136 {
		t.Errorf("SHAKE256 len=%d size=%d block=%d", len(out), sk.Size(), sk.BlockSize())
	}
	sk.Reset()

	// 2. Build a standard RSA Root CA to issue ISO/TS 32002 leaf certificates
	//    so BOTH Verify() AND offline VerifyWith(Roots) pass!
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ISO32002 Test Root CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(48 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, BasicConstraintsValid: true, IsCA: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	baseDoc := New()
	baseDoc.SetPDF20()
	baseDoc.AddPage().Text(72, 72, "ISO/TS 32002 Curve Signed PDF 2.0")
	baseBytes := docBytes(t, baseDoc)

	curves := []struct {
		name     string
		curve    ISO32002Curve
		hash     crypto.Hash
		withCA   bool
		want3201 bool
	}{
		{"secp256k1_SHA256", CurveSecp256k1, crypto.SHA256, true, false},
		{"secp256k1_SHA3_256", CurveSecp256k1, crypto.SHA3_256, false, true},
		{"BrainpoolP256r1_SHA256", CurveBrainpoolP256r1, crypto.SHA256, true, false},
		{"BrainpoolP384r1_SHA384", CurveBrainpoolP384r1, crypto.SHA384, false, false},
		{"BrainpoolP512r1_SHA512", CurveBrainpoolP512r1, crypto.SHA512, false, false},
		{"Ed448_SHAKE256", CurveEd448, 0, true, false},
	}
	for _, tc := range curves {
		t.Run(tc.name, func(t *testing.T) {
			key, err := GenerateISO32002Key(tc.curve)
			if err != nil {
				t.Fatalf("GenerateISO32002Key: %v", err)
			}
			// Verify compressed point round-trip for Weierstrass curves.
			if sw := swCurveFor(tc.curve); sw != nil {
				comp := make([]byte, 1+sw.byteLen())
				if key.Pub.Y.Bit(0) == 1 {
					comp[0] = 0x03
				} else {
					comp[0] = 0x02
				}
				xb := key.Pub.X.Bytes()
				copy(comp[1+sw.byteLen()-len(xb):], xb)
				ux, uy, ok := sw.unmarshalPoint(comp)
				if !ok || ux.Cmp(key.Pub.X) != 0 || uy.Cmp(key.Pub.Y) != 0 {
					t.Errorf("compressed point round-trip failed for %s", tc.name)
				}
			}
			var issuer *x509.Certificate
			var issuerKey crypto.Signer
			if tc.withCA {
				issuer, issuerKey = caCert, caKey
			}
			cert, err := BuildISO32002Certificate("Signer "+tc.name, key, 24*time.Hour, issuer, issuerKey)
			if err != nil {
				t.Fatalf("BuildISO32002Certificate: %v", err)
			}

			r := NewReaderOrFail(t, baseBytes)
			up := Update(r)
			if err := up.Sign(SignOptions{
				Certificate: cert,
				Key:         key,
				Hash:        tc.hash,
				Reason:      "ISO/TS 32002 test",
			}); err != nil {
				t.Fatalf("Sign: %v", err)
			}
			var out bytes.Buffer
			if _, err := up.WriteTo(&out); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			signed := out.Bytes()
			r2 := NewReaderOrFail(t, signed)
			sigs := r2.Signatures()
			if len(sigs) != 1 {
				t.Fatalf("Signatures len = %d, want 1", len(sigs))
			}
			if err := sigs[0].Verify(); err != nil {
				t.Fatalf("Verify failed: %v", err)
			}
			if tc.withCA {
				if _, err := sigs[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil {
					t.Fatalf("VerifyWith(CA) failed: %v", err)
				}
			}
			var got32002, got32001 bool
			for _, ext := range r2.Extensions() {
				if ext.Prefix == "ISO_" && ext.BaseVersion == "2.0" {
					if ext.ExtensionLevel == 32002 {
						got32002 = true
					}
					if ext.ExtensionLevel == 32001 {
						got32001 = true
					}
				}
			}
			if !got32002 {
				t.Errorf("Extensions missing ISO_ 32002: %+v", r2.Extensions())
			}
			if tc.want3201 && !got32001 {
				t.Errorf("Extensions missing ISO_ 32001 coexistence: %+v", r2.Extensions())
			}
			// Flip a covered byte and verify rejection!
			bad := append([]byte(nil), signed...)
			bad[12] ^= 0xFF
			if err := NewReaderOrFail(t, bad).Signatures()[0].Verify(); err == nil {
				t.Error("tampered ISO/TS 32002 signature unexpectedly verified")
			}
		})
	}
}

// TestSection1CompositeGvarAndCFF2StaticBaking verifies:
//   - OpenType gvar component-offset deltas & phantom advance deltas on composite TrueType glyphs
//   - Static CFF1 subset baking of active CFF2 variable-font coordinates on PDF embed
func TestSection1CompositeGvarAndCFF2StaticBaking(t *testing.T) {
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

	// --- 1. Composite TrueType glyph gvar component-offset & advance deltas ---
	baseFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	gidA := baseFont.ttf.cmap['A']
	gidO := baseFont.ttf.cmap['O']
	if gidA == 0 || gidO == 0 {
		t.Skip("test font missing A or O")
	}

	// Build a composite glyph record for gidO consisting of 2 components: gidA (offset 0,0) and gidA (offset 100,0).
	var comp bytes.Buffer
	put16(&comp, 0xFFFF) // numberOfContours = -1 (composite)
	put16(&comp, 0)
	put16(&comp, 0)
	put16(&comp, 1000)
	put16(&comp, 1000)
	// Component 0: flags = ARG_1_AND_2_ARE_WORDS(1) | ARGS_ARE_XY_VALUES(2) | MORE_COMPONENTS(0x20)
	put16(&comp, 0x0001|0x0002|0x0020)
	put16(&comp, gidA)
	put16(&comp, 0)
	put16(&comp, 0)
	// Component 1: flags = ARG_1_AND_2_ARE_WORDS(1) | ARGS_ARE_XY_VALUES(2)
	put16(&comp, 0x0001|0x0002)
	put16(&comp, gidA)
	put16(&comp, 100)
	put16(&comp, 0)
	compBytes := comp.Bytes()
	for len(compBytes)%4 != 0 {
		compBytes = append(compBytes, 0)
	}

	// Build fvar (1 axis 'wght' 100..900 def 400) + gvar shifting gidO's component 1 by (+75, -30) and phantom advance (point 2+1=3) by +95!
	var fvar bytes.Buffer
	put16(&fvar, 1)
	put16(&fvar, 0)
	put16(&fvar, 16)
	put16(&fvar, 2)
	put16(&fvar, 1)
	put16(&fvar, 20)
	put16(&fvar, 0)
	put16(&fvar, 0)
	fvar.WriteString("wght")
	put32(&fvar, 100<<16)
	put32(&fvar, 400<<16)
	put32(&fvar, 900<<16)
	put16(&fvar, 0)
	put16(&fvar, 256)

	// 2 components -> total points in gvar = 2 + 4 = 6.
	// Private points: [1, 3] (comp 1, phantom right sidebearing).
	// dx = [+75, +95], dy = [-30, 0].
	var ser bytes.Buffer
	ser.WriteByte(2)              // 2 points
	ser.WriteByte(0x01)           // run of 2 8-bit point deltas
	ser.WriteByte(1)              // point 1 (comp 1)
	ser.WriteByte(2)              // delta +2 -> point 3 (phantom right sidebearing)
	ser.WriteByte(0x01)           // 2 int8 X deltas
	ser.WriteByte(75)             // dx[1] = +75
	ser.WriteByte(95)             // dx[3] = +95
	ser.WriteByte(0x01)           // 2 int8 Y deltas
	ser.WriteByte(byte(256 - 30)) // dy[1] = -30
	ser.WriteByte(0)              // dy[3] = 0

	var gd bytes.Buffer
	put16(&gd, 1)
	put16(&gd, 10)
	put16(&gd, uint16(ser.Len()))
	put16(&gd, 0x8000|0x2000)
	put16(&gd, 16384)
	gd.Write(ser.Bytes())
	if gd.Len()%2 == 1 {
		gd.WriteByte(0)
	}

	gCount := baseFont.ttf.numGlyphs
	var gvar bytes.Buffer
	put16(&gvar, 1)
	put16(&gvar, 0)
	put16(&gvar, 1)
	put16(&gvar, 0)
	put32(&gvar, 0)
	put16(&gvar, uint16(gCount))
	put16(&gvar, 1)
	put32(&gvar, uint32(20+(gCount+1)*4))
	for i := 0; i <= gCount; i++ {
		if i <= int(gidO) {
			put32(&gvar, 0)
		} else {
			put32(&gvar, uint32(gd.Len()))
		}
	}
	gvar.Write(gd.Bytes())

	// Splice compBytes into a copy of glyf/loca for gidO.
	ttfComp := *baseFont.ttf
	ttfComp.tables = make(map[string][]byte, len(baseFont.ttf.tables)+2)
	for k, v := range baseFont.ttf.tables {
		ttfComp.tables[k] = v
	}
	newGlyf := append([]byte(nil), baseFont.ttf.glyf...)
	newLoca := append([]uint32(nil), baseFont.ttf.loca...)
	compOff := uint32(len(newGlyf))
	newGlyf = append(newGlyf, compBytes...)
	// Update gidO's loca span without touching others by building fresh contiguous glyf/loca.
	var rebuiltGlyf []byte
	rebuiltLoca := make([]uint32, gCount+1)
	for g := 0; g < gCount; g++ {
		rebuiltLoca[g] = uint32(len(rebuiltGlyf))
		if uint16(g) == gidO {
			rebuiltGlyf = append(rebuiltGlyf, compBytes...)
		} else {
			rebuiltGlyf = append(rebuiltGlyf, baseFont.ttf.glyphData(uint16(g))...)
		}
	}
	rebuiltLoca[gCount] = uint32(len(rebuiltGlyf))
	_ = compOff
	_ = newLoca
	ttfComp.glyf = rebuiltGlyf
	ttfComp.loca = rebuiltLoca
	ttfComp.tables["fvar"] = fvar.Bytes()
	ttfComp.tables["gvar"] = gvar.Bytes()
	ttfComp.parseVariationAndColorTables()
	compFont := *baseFont
	compFont.ttf = &ttfComp

	defOl := compFont.ttf.outline(gidO)
	_, _, defMaxX, _ := outlineBounds(defOl)
	origAdvO := compFont.ttf.advances[gidO]

	boldComp := compFont.WithVariations(map[string]float64{"wght": 900})
	varOl := boldComp.ttf.outline(gidO)
	_, _, varMaxX, _ := outlineBounds(varOl)
	if math.Abs((varMaxX-defMaxX)-75) > 1.0 {
		t.Errorf("composite gvar component 1 X delta = %.1f, want +75", varMaxX-defMaxX)
	}
	if int(boldComp.ttf.advances[gidO])-int(origAdvO) != 95 {
		t.Errorf("composite gvar advance delta = %d, want +95", int(boldComp.ttf.advances[gidO])-int(origAdvO))
	}

	// --- 2. CFF2 static baking into CFF1 subset on PDF embed ---
	buildCFF2Idx := func(items [][]byte) []byte {
		var b bytes.Buffer
		put32(&b, uint32(len(items)))
		if len(items) == 0 {
			return b.Bytes()
		}
		b.WriteByte(2)
		off := 1
		put16(&b, uint16(off))
		for _, it := range items {
			off += len(it)
			put16(&b, uint16(off))
		}
		for _, it := range items {
			b.Write(it)
		}
		return b.Bytes()
	}
	encNum := func(n int) []byte {
		if n >= -107 && n <= 107 {
			return []byte{byte(n + 139)}
		}
		var b [3]byte
		b[0] = 28
		binary.BigEndian.PutUint16(b[1:], uint16(int16(n)))
		return b[:]
	}
	// GID 0 (.notdef) + GID 1 ('A'): square width 100 + blend(+60) = 160 at wght=900!
	var csA bytes.Buffer
	csA.Write(encNum(0))
	csA.Write(encNum(0))
	csA.WriteByte(21) // rmoveto
	csA.Write(encNum(100))
	csA.Write(encNum(60))
	csA.Write(encNum(1))
	csA.WriteByte(16) // blend
	csA.WriteByte(6)  // hlineto
	csA.Write(encNum(120))
	csA.WriteByte(7) // vlineto
	csA.Write(encNum(-100))
	csA.Write(encNum(-60))
	csA.Write(encNum(1))
	csA.WriteByte(16) // blend
	csA.WriteByte(6)  // hlineto

	csIdx := buildCFF2Idx([][]byte{{}, csA.Bytes()})
	gsubrs := buildCFF2Idx(nil)
	var ivs bytes.Buffer
	put16(&ivs, 1)
	put32(&ivs, 12)
	put16(&ivs, 1)
	put32(&ivs, 22)
	put16(&ivs, 1)
	put16(&ivs, 1)
	put16(&ivs, 0)
	put16(&ivs, 16384)
	put16(&ivs, 16384)
	put16(&ivs, 0)
	put16(&ivs, 0)
	put16(&ivs, 1)
	put16(&ivs, 0)
	var vstore bytes.Buffer
	put16(&vstore, uint16(ivs.Len()))
	vstore.Write(ivs.Bytes())

	csOff := 5 + 8 + len(gsubrs)
	vsOff := csOff + len(csIdx)
	var td bytes.Buffer
	td.WriteByte(28)
	put16(&td, uint16(csOff))
	td.WriteByte(17)
	td.WriteByte(28)
	put16(&td, uint16(vsOff))
	td.WriteByte(24)

	var cff2 bytes.Buffer
	cff2.Write([]byte{2, 0, 5})
	put16(&cff2, uint16(td.Len()))
	cff2.Write(td.Bytes())
	cff2.Write(gsubrs)
	cff2.Write(csIdx)
	cff2.Write(vstore.Bytes())

	// Build a minimal complete 'OTTO' CFF2 SFNT with head, hhea, hmtx, maxp, cmap ('A'->1), fvar, CFF2.
	head := make([]byte, 54)
	binary.BigEndian.PutUint32(head[0:], 0x00010000)
	binary.BigEndian.PutUint32(head[12:], 0x5F0F3CF5)
	binary.BigEndian.PutUint16(head[18:], 1000) // unitsPerEm
	binary.BigEndian.PutUint16(head[40:], 1000)
	binary.BigEndian.PutUint16(head[42:], 1000)
	maxp := make([]byte, 6)
	binary.BigEndian.PutUint32(maxp[0:], 0x00005000)
	binary.BigEndian.PutUint16(maxp[4:], 2) // numGlyphs = 2
	hhea := make([]byte, 36)
	binary.BigEndian.PutUint32(hhea[0:], 0x00010000)
	binary.BigEndian.PutUint16(hhea[4:], 800)
	binary.BigEndian.PutUint16(hhea[34:], 2) // numberOfHMetrics = 2
	hmtx := make([]byte, 8)
	binary.BigEndian.PutUint16(hmtx[0:], 500)
	binary.BigEndian.PutUint16(hmtx[4:], 600)
	// cmap format 6 mapping 'A' (65) -> GID 1
	var cmap bytes.Buffer
	put16(&cmap, 0)  // version
	put16(&cmap, 1)  // numTables
	put16(&cmap, 3)  // platform Windows
	put16(&cmap, 1)  // encoding BMP
	put32(&cmap, 12) // subtable offset
	put16(&cmap, 6)  // format 6
	put16(&cmap, 12) // length
	put16(&cmap, 0)  // language
	put16(&cmap, 'A')
	put16(&cmap, 1) // entryCount
	put16(&cmap, 1) // GID 1

	sfntBytes := buildSfnt(0x4F54544F, [][2]interface{}{
		{"CFF2", cff2.Bytes()},
		{"cmap", cmap.Bytes()},
		{"fvar", fvar.Bytes()},
		{"head", head},
		{"hhea", hhea},
		{"hmtx", hmtx},
		{"maxp", maxp},
	})
	cff2Font, err := ParseFont(sfntBytes)
	if err != nil {
		t.Fatalf("ParseFont(CFF2 OTTO): %v", err)
	}
	bakedCFF2 := cff2Font.WithVariations(map[string]float64{"wght": 900})
	subOTF, err := bakedCFF2.ttf.subset(map[uint16]bool{1: true})
	if err != nil {
		t.Fatalf("CFF2 subset: %v", err)
	}
	parsedSub, err := parseTTF(subOTF)
	if err != nil {
		t.Fatalf("parseTTF(baked CFF2 subset): %v", err)
	}
	if parsedSub.tables["CFF "] == nil || parsedSub.tables["CFF2"] != nil {
		t.Fatalf("baked CFF2 subset expected static CFF1 table, got CFF=%v CFF2=%v",
			parsedSub.tables["CFF "] != nil, parsedSub.tables["CFF2"] != nil)
	}
	cff1Out, err := parseCFFOutlines(parsedSub.tables["CFF "])
	if err != nil {
		t.Fatalf("parseCFFOutlines(baked CFF1): %v", err)
	}
	ol1 := cff1Out.outline(1)
	if ol1 == nil {
		t.Fatal("baked CFF1 GID 1 outline is nil")
	}
	_, _, maxX1, _ := outlineBounds(ol1)
	if math.Abs(maxX1-160) > 1.0 {
		t.Errorf("baked CFF1 GID 1 maxX = %.1f, want 160 (100 + blend 60)", maxX1)
	}
}

// TestSection1CMSRevocationPSSSHA3OCSPAndUR3 verifies:
//   - Offline revocation checking from CMS SignedData.CRLs (without /DSS)
//   - Bare BasicOCSPResponse inside CAdES id-aa-ets-revocationValues signed with RSA-PSS
//   - OCSPResponse signed with RSA SHA3-256, ECDSA SHA3-256, and Ed448
//   - Legacy /UR3 Usage Rights transform parsing & Reader.HasUsageRights()
func TestSection1CMSRevocationPSSSHA3OCSPAndUR3(t *testing.T) {
	// 1. CA + leaf certificate pair (RSA) + ECDSA responder + Ed448 responder.
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Revocation Test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(48 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true, IsCA: true,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)

	leafKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42), Subject: pkix.Name{CommonName: "Revoked Leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature,
	}
	leafDER, _ := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	leafCert, _ := x509.ParseCertificate(leafDER)

	// Build DER CRL revoking leafCert (serial 42).
	crlDER, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(1),
		ThisUpdate: time.Now().Add(-time.Minute),
		NextUpdate: time.Now().Add(24 * time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{
			SerialNumber:   leafCert.SerialNumber,
			RevocationTime: time.Now().Add(-time.Minute),
		}},
	}, caCert, caKey)
	if err != nil {
		t.Fatal(err)
	}

	// Build a CMS SignedData carrying crlDER directly inside SignedData.CRLs ([1] IMPLICIT) with NO /DSS!
	sdBytes, err := asn1.Marshal(signedData{
		Version:          1,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{{Algorithm: oidSHA256}},
		EncapContentInfo: encapContentInfo{EContentType: oidData},
		CRLs: asn1.RawValue{
			Class: asn1.ClassContextSpecific, Tag: 1, IsCompound: true,
			Bytes:     crlDER,
			FullBytes: append(derHeader(0xA1, len(crlDER)), crlDER...),
		},
		SignerInfos: []signerInfo{{
			Version:            1,
			DigestAlgorithm:    pkix.AlgorithmIdentifier{Algorithm: oidSHA256},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256WithRSA},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cmsBlob, err := asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
	})
	if err != nil {
		t.Fatal(err)
	}
	dummyR := NewReaderOrFail(t, docBytes(t, func() *Document { d := New(); d.AddPage(); return d }()))
	sigWithCMSCRL := Signature{r: dummyR, blob: cmsBlob}
	status, err := sigWithCMSCRL.CheckRevocation([][]*x509.Certificate{{leafCert, caCert}}, time.Now())
	if status != RevocationRevoked || !errors.Is(err, ErrCertificateRevoked) {
		t.Errorf("CMS SignedData.CRLs CheckRevocation = (%v, %v), want (RevocationRevoked, ErrCertificateRevoked)", status, err)
	}

	// 2. Test RSA-PSS, RSA SHA3-256, ECDSA SHA3-256, and Ed448 OCSP responder signatures + CAdES revocationValues!
	var spki struct {
		Alg pkix.AlgorithmIdentifier
		Key asn1.BitString
	}
	_, _ = asn1.Unmarshal(caCert.RawSubjectPublicKeyInfo, &spki)
	nameHash := sha256.Sum256(caCert.RawSubject)
	keyHash := sha256.Sum256(spki.Key.Bytes)
	tbsOCSP, err := asn1.Marshal(ocspTBSResponseData{
		Version:     0,
		ResponderID: asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 1, IsCompound: true, Bytes: caCert.RawSubject},
		ProducedAt:  time.Now().UTC().Truncate(time.Second),
		Responses: []ocspSingleResponse{{
			CertID: ocspCertID{
				HashAlgorithm:  pkix.AlgorithmIdentifier{Algorithm: oidSHA256},
				IssuerNameHash: nameHash[:],
				IssuerKeyHash:  keyHash[:],
				SerialNumber:   leafCert.SerialNumber,
			},
			CertStatus: asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0}, // good
			ThisUpdate: time.Now().UTC().Add(-time.Minute).Truncate(time.Second),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2a. RSA-PSS SHA-256 BasicOCSPResponse inside CAdES id-aa-ets-revocationValues unsigned attribute!
	pssDigest := sha256.Sum256(tbsOCSP)
	pssSig, err := rsa.SignPSS(rand.Reader, caKey, crypto.SHA256, pssDigest[:], &rsa.PSSOptions{
		SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: crypto.SHA256,
	})
	if err != nil {
		t.Fatal(err)
	}
	hAlgID := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
	mgfP, _ := asn1.Marshal(hAlgID)
	pssP, _ := asn1.Marshal(rsassaPSSParams{
		HashAlgorithm:    hAlgID,
		MaskGenAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: mgfP}},
		SaltLength:       32,
		TrailerField:     1,
	})
	basicPSSDER, err := asn1.Marshal(ocspBasicResponse{
		TBSResponseData:    asn1.RawValue{FullBytes: tbsOCSP},
		SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: pssP}},
		Signature:          asn1.BitString{Bytes: pssSig, BitLength: len(pssSig) * 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Wrap bare BasicOCSPResponse inside CAdES RevocationValues unsigned attribute!
	rvDER, err := asn1.Marshal(struct {
		OCSPs []asn1.RawValue `asn1:"explicit,tag:1"`
	}{OCSPs: []asn1.RawValue{{FullBytes: basicPSSDER}}})
	if err != nil {
		t.Fatal(err)
	}
	rvAttrDER, err := asn1.Marshal(attribute{
		Type:   oidRevocationValues,
		Values: asn1.RawValue{FullBytes: append(derHeader(0x31, len(rvDER)), rvDER...)},
	})
	if err != nil {
		t.Fatal(err)
	}
	uaBytes := derSet(0xA1, [][]byte{rvAttrDER})
	sdOCSPBytes, err := asn1.Marshal(signedData{
		Version:          1,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{{Algorithm: oidSHA256}},
		EncapContentInfo: encapContentInfo{EContentType: oidData},
		SignerInfos: []signerInfo{{
			Version:            1,
			DigestAlgorithm:    pkix.AlgorithmIdentifier{Algorithm: oidSHA256},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256WithRSA},
			UnsignedAttrs:      asn1.RawValue{FullBytes: uaBytes},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cmsOCSPBlob, _ := asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdOCSPBytes)), sdOCSPBytes...)},
	})
	sigCAdESOCSP := Signature{r: dummyR, blob: cmsOCSPBlob}
	if st, err := sigCAdESOCSP.CheckRevocation([][]*x509.Certificate{{leafCert, caCert}}, time.Now()); st != RevocationGood || err != nil {
		t.Errorf("CAdES revocationValues RSA-PSS OCSP = (%v, %v), want (RevocationGood, nil)", st, err)
	}

	// 2b. Verify RSA SHA3-256, ECDSA SHA3-256, and Ed448 directly through verifyOCSPSignatureWithSPKI.
	diSHA3, _ := buildSHA3DigestInfo(crypto.SHA3_256, sumSHA3_256(tbsOCSP), false)
	rsaSHA3Sig, _ := rsa.SignPKCS1v15(rand.Reader, caKey, 0, diSHA3)
	if err := verifyOCSPSignatureWithSPKI(&caKey.PublicKey, nil, pkix.AlgorithmIdentifier{Algorithm: oidSHA3_256WithRSA}, tbsOCSP, rsaSHA3Sig); err != nil {
		t.Errorf("OCSP RSA SHA3-256 failed: %v", err)
	}
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecSHA3Sig, _ := ecdsa.SignASN1(rand.Reader, ecKey, sumSHA3_256(tbsOCSP))
	if err := verifyOCSPSignatureWithSPKI(&ecKey.PublicKey, nil, pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA3_256}, tbsOCSP, ecSHA3Sig); err != nil {
		t.Errorf("OCSP ECDSA SHA3-256 failed: %v", err)
	}
	ed448Key, _ := GenerateISO32002Key(CurveEd448)
	ed448SPKI, _ := ed448Key.Pub.marshalSPKI()
	ed448Sig, _ := ed448Key.Sign(rand.Reader, tbsOCSP, crypto.Hash(0))
	if err := verifyOCSPSignatureWithSPKI(nil, ed448SPKI, pkix.AlgorithmIdentifier{Algorithm: oidEd448}, tbsOCSP, ed448Sig); err != nil {
		t.Errorf("OCSP Ed448 failed: %v", err)
	}
	bpKey, _ := GenerateISO32002Key(CurveBrainpoolP256r1)
	bpSPKI, _ := bpKey.Pub.marshalSPKI()
	bpSig, _ := bpKey.Sign(rand.Reader, hashBytes(crypto.SHA256, tbsOCSP), crypto.SHA256)
	if err := verifyOCSPSignatureWithSPKI(nil, bpSPKI, pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256}, tbsOCSP, bpSig); err != nil {
		t.Errorf("OCSP BrainpoolP256r1 failed: %v", err)
	}

	// 3. Legacy /UR3 Usage Rights signature transform parsing (§12.8.2.3).
	var urBuf bytes.Buffer
	urBuf.WriteString("%PDF-1.7\n")
	offs := make([]int, 6)
	offs[1] = urBuf.Len()
	urBuf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R /Perms << /UR3 5 0 R >> /AcroForm << /Fields [4 0 R] >> >>\nendobj\n")
	offs[2] = urBuf.Len()
	urBuf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
	offs[3] = urBuf.Len()
	urBuf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Annots [4 0 R] >>\nendobj\n")
	offs[4] = urBuf.Len()
	urBuf.WriteString("4 0 obj\n<< /Type /Annot /Subtype /Widget /FT /Sig /T (UR3Sig) /Rect [0 0 0 0] /V 5 0 R >>\nendobj\n")
	offs[5] = urBuf.Len()
	urBuf.WriteString("5 0 obj\n<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange [0 10 20 10] /Contents <00> /Reference [<< /Type /SigRef /TransformMethod /UR3 /TransformParams << /Type /TransformParams /V /2.2 /Document [/FullSave] /Form [/FillIn /Add] /Annots [/Create /Modify] /EF [/Create] /Signature [/Modify] /Msg (Reader Enabled) /P true >> >>] >>\nendobj\n")
	xref := urBuf.Len()
	urBuf.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&urBuf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&urBuf, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)

	rUR := NewReaderOrFail(t, urBuf.Bytes())
	if !rUR.HasUsageRights() {
		t.Error("HasUsageRights() = false, want true")
	}
	sigs := rUR.Signatures()
	if len(sigs) != 1 || sigs[0].UsageRights == nil {
		t.Fatalf("UR3 Signatures = %+v", sigs)
	}
	ur := sigs[0].UsageRights
	if !ur.P || ur.Msg != "Reader Enabled" || len(ur.Document) != 1 || ur.Document[0] != "FullSave" ||
		len(ur.Form) != 2 || len(ur.Annots) != 2 || len(ur.EF) != 1 || len(ur.Signature) != 1 {
		t.Errorf("UsageRights = %+v", ur)
	}
}

// TestSection1EdgeCasesAndCoverage exercises RFC 8032 Ed448 test vectors,
// ISO/TS 32002 curve arithmetic/error paths, ISO/TS 32004 MAC tamper/downgrade
// branches, Adobe/CAdES embedded revocation attributes, OCSP signature variants,
// composite gvar flags, and Type 2 CFF outline encoding edge cases.
func TestSection1EdgeCasesAndCoverage(t *testing.T) {
	// 1. Official RFC 8032 §7.4 Ed448 Test Vector 1 (empty message).
	seedHex := "6c82a562cb808d10d632be89c8513ebf6c929f34ddfa8c9f63c9960ef6e348a3528c8a3fcc2f044e39a3fc5b94492f8f032e7549a20098f95b"
	wantPubHex := "5fd7449b59b461fd2ce787ec616ad46a1da1342485a70e1f8a0ea75d80e96778edf124769b46c7061bd6783df1e50f6cd1fa1abeafe8256180"
	wantSigHex := "533a37f6bbe457251f023c0d88f976ae2dfb504a843e34d2074fd823d41a591f2b233f034f628281f2fd7a22ddd47d7828c59bd0a21bfd3980ff0d2028d4b18a9df63e006c5d1c2d345b925d8dc00b4104852db99ac5c7cdda8530a113a0f4dbb61149f05a7363268c71d95808ff2e652600"
	seed, _ := hex.DecodeString(seedHex)
	_, _, gotPub := ed448ExpandSeed(seed)
	if hex.EncodeToString(gotPub) != wantPubHex {
		t.Fatalf("RFC 8032 Ed448 pub mismatch:\ngot  %x\nwant %s", gotPub, wantPubHex)
	}
	gotSig := ed448Sign(seed, nil)
	if hex.EncodeToString(gotSig) != wantSigHex {
		t.Fatalf("RFC 8032 Ed448 sig mismatch:\ngot  %x\nwant %s", gotSig, wantSigHex)
	}
	if !ed448Verify(gotPub, nil, gotSig) {
		t.Fatal("RFC 8032 Ed448 Test Vector 1 verify failed")
	}
	// Ed448 negative verification cases.
	if ed448Verify(gotPub[:56], nil, gotSig) || ed448Verify(gotPub, nil, gotSig[:100]) || ed448Verify(gotPub, []byte("x"), gotSig) {
		t.Error("ed448Verify accepted invalid inputs")
	}
	badS := append([]byte(nil), gotSig...)
	for i := 57; i < 114; i++ {
		badS[i] = 0xFF
	}
	if ed448Verify(gotPub, nil, badS) {
		t.Error("ed448Verify accepted S >= L")
	}
	badR := make([]byte, 114)
	for i := 0; i < 57; i++ {
		badR[i] = 0xFF
	}
	if ed448Verify(gotPub, nil, badR) {
		t.Error("ed448Verify accepted invalid R point")
	}

	// 2. ISO/TS 32002 key, Public(), SPKI, compressed points, swCurve math, and cert parsing edge cases.
	if _, err := GenerateISO32002Key(ISO32002Curve(99)); err == nil {
		t.Error("GenerateISO32002Key(99) expected error")
	}
	if _, err := (&ISO32002Key{Curve: ISO32002Curve(99)}).Sign(rand.Reader, []byte("x"), nil); err == nil {
		t.Error("ISO32002Key.Sign invalid curve expected error")
	}
	if (ISO32002PublicKey{Curve: ISO32002Curve(99)}).Verify([]byte("x"), []byte("y")) {
		t.Error("ISO32002PublicKey.Verify invalid curve should be false")
	}
	if _, err := (ISO32002PublicKey{Curve: ISO32002Curve(99)}).marshalSPKI(); err == nil {
		t.Error("marshalSPKI invalid curve expected error")
	}
	if _, err := BuildISO32002Certificate("NilKey", nil, 0, nil, nil); err == nil {
		t.Error("BuildISO32002Certificate(nil) expected error")
	}

	kSecp, err := GenerateISO32002Key(CurveSecp256k1)
	if err != nil {
		t.Fatal(err)
	}
	pubAny := kSecp.Public()
	pubSecp, ok := pubAny.(ISO32002PublicKey)
	if !ok || pubSecp.Curve != CurveSecp256k1 {
		t.Fatalf("Public() = %T, want ISO32002PublicKey", pubAny)
	}
	// marshalSPKI with empty Raw recomputes from X/Y.
	pubNoRaw := ISO32002PublicKey{Curve: CurveSecp256k1, X: pubSecp.X, Y: pubSecp.Y}
	spkiBytes, err := pubNoRaw.marshalSPKI()
	if err != nil {
		t.Fatal(err)
	}
	if parsed, ok := parseISO32002PublicKey(spkiBytes); !ok || parsed.X.Cmp(pubSecp.X) != 0 {
		t.Errorf("parseISO32002PublicKey round-trip failed")
	}
	// swCurve point arithmetic & compressed point unmarshaling.
	sw := swCurveFor(CurveSecp256k1)
	// Point at infinity, doubling, inverse cancellation.
	ix, iy := sw.add(nil, nil, sw.Gx, sw.Gy)
	if ix.Cmp(sw.Gx) != 0 || iy.Cmp(sw.Gy) != 0 {
		t.Error("0 + G != G")
	}
	ix, iy = sw.add(sw.Gx, sw.Gy, nil, nil)
	if ix.Cmp(sw.Gx) != 0 || iy.Cmp(sw.Gy) != 0 {
		t.Error("G + 0 != G")
	}
	d1x, d1y := sw.add(sw.Gx, sw.Gy, sw.Gx, sw.Gy)
	d2x, d2y := sw.double(sw.Gx, sw.Gy)
	if d1x.Cmp(d2x) != 0 || d1y.Cmp(d2y) != 0 {
		t.Error("add(G,G) != double(G)")
	}
	negGy := new(big.Int).Sub(sw.P, sw.Gy)
	zx, zy := sw.add(sw.Gx, sw.Gy, sw.Gx, negGy)
	if zx != nil || zy != nil {
		t.Error("G + (-G) != infinity")
	}
	if ox, oy := sw.double(nil, nil); ox != nil || oy != nil {
		t.Error("double(infinity) != infinity")
	}
	// Compressed points (both 0x02 even and 0x03 odd) & invalid point rejection.
	nBytes := (sw.P.BitLen() + 7) / 8
	compEven := make([]byte, 1+nBytes)
	compEven[0] = 0x02
	sw.Gx.FillBytes(compEven[1:])
	ux, uy, uok := sw.unmarshalPoint(compEven)
	if !uok || ux.Cmp(sw.Gx) != 0 || uy.Bit(0) != 0 {
		t.Error("compressed 0x02 unmarshal failed")
	}
	compOdd := append([]byte(nil), compEven...)
	compOdd[0] = 0x03
	ux, uy, uok = sw.unmarshalPoint(compOdd)
	if !uok || ux.Cmp(sw.Gx) != 0 || uy.Bit(0) != 1 {
		t.Error("compressed 0x03 unmarshal failed")
	}
	if _, _, ok := sw.unmarshalPoint([]byte{0x04, 1, 2}); ok {
		t.Error("unmarshalPoint accepted truncated point")
	}
	if _, _, ok := sw.unmarshalPoint([]byte{0x05, 1, 2}); ok {
		t.Error("unmarshalPoint accepted bad prefix")
	}
	// verifyECDSA edge cases: bad ASN.1, r=0, long digest hashToInt.
	longDigest := make([]byte, 64)
	longDigest[0] = 0xAB
	sigLong, err := kSecp.Sign(rand.Reader, longDigest, crypto.SHA512)
	if err != nil || !pubSecp.Verify(longDigest, sigLong) {
		t.Error("secp256k1 long digest verify failed")
	}
	if pubSecp.Verify(longDigest, []byte("not-asn1")) {
		t.Error("verifyECDSA accepted invalid ASN.1")
	}
	zeroSig, _ := asn1.Marshal(struct{ R, S *big.Int }{big.NewInt(0), big.NewInt(1)})
	if pubSecp.Verify(longDigest, zeroSig) {
		t.Error("verifyECDSA accepted r=0")
	}
	// Self-signed secp256k1 & Ed448 certs, ECDSA-CA & Ed25519-CA certs, default validFor.
	selfSecp, err := BuildISO32002Certificate("Self Secp", kSecp, 0, nil, nil)
	if err != nil {
		t.Fatalf("self-signed secp256k1 cert: %v", err)
	}
	if !isISO32002CertOrKey(SignOptions{Certificate: selfSecp}) || isEd448Sign(SignOptions{Certificate: selfSecp}) {
		t.Error("isISO32002CertOrKey / isEd448Sign mismatch for secp256k1 cert")
	}
	kEd448, _ := GenerateISO32002Key(CurveEd448)
	selfEd448, err := BuildISO32002Certificate("Self Ed448", kEd448, 0, nil, nil)
	if err != nil {
		t.Fatalf("self-signed Ed448 cert: %v", err)
	}
	if !isEd448Sign(SignOptions{Certificate: selfEd448}) {
		t.Error("isEd448Sign false for Ed448 cert")
	}
	ecCAKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecCATmpl := &x509.Certificate{
		SerialNumber: big.NewInt(10), Subject: pkix.Name{CommonName: "EC CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	ecCADER, _ := x509.CreateCertificate(rand.Reader, ecCATmpl, ecCATmpl, &ecCAKey.PublicKey, ecCAKey)
	ecCACert, _ := x509.ParseCertificate(ecCADER)
	if _, err := BuildISO32002Certificate("EC-Issued", kSecp, time.Hour, ecCACert, ecCAKey); err != nil {
		t.Errorf("ECDSA-CA BuildISO32002Certificate: %v", err)
	}
	edPub, edPriv, _ := ed25519.GenerateKey(rand.Reader)
	edCATmpl := &x509.Certificate{
		SerialNumber: big.NewInt(11), Subject: pkix.Name{CommonName: "Ed25519 CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	edCADER, _ := x509.CreateCertificate(rand.Reader, edCATmpl, edCATmpl, edPub, edPriv)
	edCACert, _ := x509.ParseCertificate(edCADER)
	if _, err := BuildISO32002Certificate("Ed-Issued", kSecp, time.Hour, edCACert, edPriv); err != nil {
		t.Errorf("Ed25519-CA BuildISO32002Certificate: %v", err)
	}
	// parseCertificateCompat error paths + v1 (no explicit version) cert.
	if _, err := parseCertificateCompat([]byte("garbage")); err == nil {
		t.Error("parseCertificateCompat accepted garbage")
	}
	v1Subj, _ := asn1.Marshal(pkix.Name{CommonName: "V1 Secp"}.ToRDNSequence())
	type v1Validity struct{ NotBefore, NotAfter time.Time }
	v1TBS, _ := asn1.Marshal(struct {
		Serial   *big.Int
		SigAlg   pkix.AlgorithmIdentifier
		Issuer   asn1.RawValue
		Validity v1Validity
		Subject  asn1.RawValue
		SPKI     asn1.RawValue
	}{
		Serial:   big.NewInt(77),
		SigAlg:   pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
		Issuer:   asn1.RawValue{FullBytes: v1Subj},
		Validity: v1Validity{time.Now().UTC().Add(-time.Hour).Truncate(time.Second), time.Now().UTC().Add(time.Hour).Truncate(time.Second)},
		Subject:  asn1.RawValue{FullBytes: v1Subj},
		SPKI:     asn1.RawValue{FullBytes: spkiBytes},
	})
	v1CertDER, _ := asn1.Marshal(struct {
		TBS       asn1.RawValue
		SigAlg    pkix.AlgorithmIdentifier
		Signature asn1.BitString
	}{
		TBS:       asn1.RawValue{FullBytes: v1TBS},
		SigAlg:    pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
		Signature: asn1.BitString{Bytes: []byte{0x30, 0x06, 0x02, 0x01, 1, 0x02, 0x01, 1}, BitLength: 64},
	})
	if cV1, err := parseCertificateCompat(v1CertDER); err != nil || cV1.Subject.CommonName != "V1 Secp" {
		t.Errorf("parseCertificateCompat v1 cert: (%v, %v)", cV1, err)
	}

	// 3. ISO/TS 32004 MAC edge cases: unencrypted, R=4, downgrade attack, bad ByteRange, aesKeyUnwrap errors.
	plainDoc := New()
	plainDoc.AddPage()
	plainDoc.EnableEncryptionMAC(MACSHA256) // no-op when unencrypted
	rPlain := NewReaderOrFail(t, docBytes(t, plainDoc))
	if rPlain.HasMAC() || rPlain.MACRequired() {
		t.Error("plain doc should not have or require MAC")
	}
	if err := rPlain.VerifyMAC(); err == nil {
		t.Error("VerifyMAC on unencrypted doc expected error")
	}
	r4Doc := New()
	r4Doc.AddPage()
	r4Doc.Encrypt("u", "o", AllowAll, AES128)
	rR4, err := NewReaderPassword(docBytes(t, r4Doc), "u")
	if err != nil {
		t.Fatal(err)
	}
	if rR4.MACRequired() {
		t.Error("R=4 doc should not require MAC")
	}
	r6NoMAC := New()
	r6NoMAC.AddPage()
	r6NoMAC.Encrypt("u", "o", AllowAll, AES256)
	rR6NoMAC, err := NewReaderPassword(docBytes(t, r6NoMAC), "u")
	if err != nil {
		t.Fatal(err)
	}
	if rR6NoMAC.HasMAC() || rR6NoMAC.MACRequired() {
		t.Error("R=6 without MAC should not require MAC")
	}
	if err := rR6NoMAC.VerifyMAC(); err == nil || errors.Is(err, ErrMACTampered) {
		t.Errorf("VerifyMAC without MAC = %v, want non-tampered error", err)
	}
	// Simulate downgrade attack: bit 13 cleared to 0, no /AuthCode.
	encDict := rR6NoMAC.resolve(rR6NoMAC.trailer["Encrypt"]).(Dict)
	encDict["P"] = int64(-4 &^ (1 << 12))
	if !rR6NoMAC.MACRequired() {
		t.Error("MACRequired() should be true when bit 13 is 0")
	}
	if err := rR6NoMAC.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
		t.Errorf("VerifyMAC downgrade = %v, want ErrMACTampered", err)
	}
	// Malformed /AuthCode entries on encrypted reader.
	rR6NoMAC.trailer["AuthCode"] = Dict{"ByteRange": Array{int64(0), int64(5)}}
	if err := rR6NoMAC.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
		t.Errorf("VerifyMAC missing KDFSalt = %v", err)
	}
	encDict["KDFSalt"] = String(make([]byte, 32))
	if err := rR6NoMAC.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
		t.Errorf("VerifyMAC short ByteRange = %v", err)
	}
	rR6NoMAC.trailer["AuthCode"] = Dict{"ByteRange": Array{Name("bad"), int64(1), int64(2), int64(3)}}
	if err := rR6NoMAC.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
		t.Errorf("VerifyMAC non-int ByteRange = %v", err)
	}
	rR6NoMAC.trailer["AuthCode"] = Dict{"ByteRange": Array{int64(0), int64(5), int64(10), int64(5)}, "MAC": String("bad-asn1")}
	if err := rR6NoMAC.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
		t.Errorf("VerifyMAC truncated ByteRange = %v", err)
	}
	if _, err := aesKeyUnwrap(make([]byte, 32), []byte{1, 2, 3}); err == nil {
		t.Error("aesKeyUnwrap short input expected error")
	}
	if _, err := aesKeyUnwrap(make([]byte, 32), make([]byte, 40)); err == nil {
		t.Error("aesKeyUnwrap bad IV expected error")
	}
	if _, _, err := macAlgHashes(oidHMACSHA256, nil); err != nil {
		t.Errorf("macAlgHashes(oidHMACSHA256, nil) = %v", err)
	}
	if _, _, err := macAlgHashes(asn1.ObjectIdentifier{1, 2, 3}, nil); err == nil {
		t.Error("macAlgHashes unsupported OID expected error")
	}
	if _, _, err := macAlgHashes(oidHMACSHA256, asn1.ObjectIdentifier{1, 2, 3}); err == nil {
		t.Error("macAlgHashes unsupported digest OID expected error")
	}

	// 4. Adobe adbe-revocationInfoArchival, CAdES CRL, and full OCSP signature matrix.
	caKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Rev Edge CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(99), Subject: pkix.Name{CommonName: "Rev Edge Leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
	}
	leafDER, _ := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	leafCert, _ := x509.ParseCertificate(leafDER)
	crlDER, _ := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number: big.NewInt(1), ThisUpdate: time.Now().Add(-time.Minute), NextUpdate: time.Now().Add(time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{SerialNumber: big.NewInt(99), RevocationTime: time.Now().Add(-time.Minute)}},
	}, caCert, caKey)

	// Adobe adbe-revocationInfoArchival carrying CRL in SignedAttrs.
	adbeVal, _ := asn1.Marshal(struct {
		CRL []asn1.RawValue `asn1:"explicit,tag:0"`
	}{CRL: []asn1.RawValue{{FullBytes: crlDER}}})
	adbeAttr, _ := asn1.Marshal(attribute{
		Type:   oidAdbeRevocationInfoArchiv,
		Values: asn1.RawValue{FullBytes: append(derHeader(0x31, len(adbeVal)), adbeVal...)},
	})
	saDER := derSet(0xA0, [][]byte{adbeAttr})
	sdAdbe, _ := asn1.Marshal(signedData{
		Version:          1,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{{Algorithm: oidSHA256}},
		EncapContentInfo: encapContentInfo{EContentType: oidData},
		SignerInfos: []signerInfo{{
			Version:            1,
			DigestAlgorithm:    pkix.AlgorithmIdentifier{Algorithm: oidSHA256},
			SignedAttrs:        asn1.RawValue{FullBytes: saDER},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256WithRSA},
		}},
	})
	cmsAdbe, _ := asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdAdbe)), sdAdbe...)},
	})
	sigAdbe := Signature{r: rPlain, blob: cmsAdbe}
	if st, err := sigAdbe.CheckRevocation([][]*x509.Certificate{{leafCert, caCert}}, time.Now()); st != RevocationRevoked || !errors.Is(err, ErrCertificateRevoked) {
		t.Errorf("Adobe adbe-revocationInfoArchival CRL = (%v, %v)", st, err)
	}

	// OCSP signature verification matrix across RSA/SHA-384/512/SHA3-384/512, PSS, ECDSA, Ed25519, secp256k1, and errors.
	tbs := []byte("mock-ocsp-tbs-response-data")
	// RSA SHA-384 & SHA-512
	h384 := sha512.Sum384(tbs)
	sig384, _ := rsa.SignPKCS1v15(rand.Reader, caKey, crypto.SHA384, h384[:])
	if err := verifyOCSPSignature(&caKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidSHA384WithRSA}, tbs, sig384); err != nil {
		t.Errorf("OCSP RSA SHA384: %v", err)
	}
	h512 := sha512.Sum512(tbs)
	sig512, _ := rsa.SignPKCS1v15(rand.Reader, caKey, crypto.SHA512, h512[:])
	if err := verifyOCSPSignature(&caKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidSHA512WithRSA}, tbs, sig512); err != nil {
		t.Errorf("OCSP RSA SHA512: %v", err)
	}
	// RSA SHA3-384 & SHA3-512
	di384, _ := buildSHA3DigestInfo(crypto.SHA3_384, sumSHA3_384(tbs), false)
	sRSA384, _ := rsa.SignPKCS1v15(rand.Reader, caKey, 0, di384)
	if err := verifyOCSPSignature(&caKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidSHA3_384WithRSA}, tbs, sRSA384); err != nil {
		t.Errorf("OCSP RSA SHA3-384: %v", err)
	}
	di512, _ := buildSHA3DigestInfo(crypto.SHA3_512, sumSHA3_512(tbs), false)
	sRSA512, _ := rsa.SignPKCS1v15(rand.Reader, caKey, 0, di512)
	if err := verifyOCSPSignature(&caKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidSHA3_512WithRSA}, tbs, sRSA512); err != nil {
		t.Errorf("OCSP RSA SHA3-512: %v", err)
	}
	// RSA-PSS default SHA1 params & error paths
	pss1Sig, _ := rsa.SignPSS(rand.Reader, caKey, crypto.SHA1, hashBytes(crypto.SHA1, tbs), &rsa.PSSOptions{SaltLength: 20, Hash: crypto.SHA1})
	if err := verifyOCSPSignature(&caKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS}, tbs, pss1Sig); err != nil {
		t.Errorf("OCSP RSA-PSS default SHA1: %v", err)
	}
	if err := verifyOCSPSignature("not-rsa", pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS}, tbs, pss1Sig); err == nil {
		t.Error("OCSP RSA-PSS non-RSA key expected error")
	}
	// Ed25519
	edOCSP := ed25519.Sign(edPriv, tbs)
	if err := verifyOCSPSignature(edPub, pkix.AlgorithmIdentifier{Algorithm: oidEd25519}, tbs, edOCSP); err != nil {
		t.Errorf("OCSP Ed25519: %v", err)
	}
	if err := verifyOCSPSignature(edPub, pkix.AlgorithmIdentifier{Algorithm: oidEd25519}, tbs, []byte("bad")); err == nil {
		t.Error("OCSP Ed25519 invalid sig expected error")
	}
	// ECDSA SHA3-384 & SHA3-512 & unsupported OID
	sEC384, _ := ecdsa.SignASN1(rand.Reader, ecCAKey, sumSHA3_384(tbs))
	if err := verifyOCSPSignature(&ecCAKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA3_384}, tbs, sEC384); err != nil {
		t.Errorf("OCSP ECDSA SHA3-384: %v", err)
	}
	if err := verifyOCSPSignature(&ecCAKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 3, 4}}, tbs, sEC384); err == nil {
		t.Error("OCSP unsupported OID expected error")
	}

	// 5. Type 2 CFF outline encoder (quad curves, large positive & negative deltas, empty outline)
	// and countCompositeComponents across all OpenType composite flags.
	emptyCS := encodeType2Outline(nil)
	if len(emptyCS) != 1 || emptyCS[0] != 14 {
		t.Errorf("empty outline charstring = %x, want [0x0e]", emptyCS)
	}
	richCS := encodeType2Outline(&glyphOutline{
		contours: []glyphContour{
			{},
			{pts: []glyphPoint{
				{x: -400, y: -900},
				{x: -400, y: -900}, // duplicate point (dx=0,dy=0 skipped)
				{x: 1800, y: 900},
				{x: -200, y: 1200},
			}},
		},
	})
	if len(richCS) < 10 || richCS[len(richCS)-1] != 14 {
		t.Errorf("rich outline Type 2 charstring unexpected len=%d", len(richCS))
	}

	var compBuf bytes.Buffer
	// 10-byte glyph header (numberOfContours = -1)
	compBuf.Write([]byte{0xFF, 0xFF, 0, 0, 0, 0, 0, 0, 0, 0})
	// Comp 0: ARG_1_AND_2_ARE_WORDS (0x0001) | WE_HAVE_A_SCALE (0x0008) | MORE_COMPONENTS (0x0020)
	compBuf.Write([]byte{0x00, 0x29, 0x00, 0x01, 0, 10, 0, 20, 0x40, 0x00})
	// Comp 1: WE_HAVE_AN_X_AND_Y_SCALE (0x0040) | MORE_COMPONENTS (0x0020)
	compBuf.Write([]byte{0x00, 0x60, 0x00, 0x02, 5, 6, 0x40, 0x00, 0x40, 0x00})
	// Comp 2: WE_HAVE_A_TWO_BY_TWO (0x0080) (last)
	compBuf.Write([]byte{0x00, 0x80, 0x00, 0x03, 1, 2, 0x40, 0x00, 0, 0, 0, 0, 0x40, 0x00})
	if n := countCompositeComponents(compBuf.Bytes()); n != 3 {
		t.Errorf("countCompositeComponents = %d, want 3", n)
	}
	if n := countCompositeComponents([]byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0}); n != 0 {
		t.Errorf("countCompositeComponents simple glyph = %d, want 0", n)
	}
}
