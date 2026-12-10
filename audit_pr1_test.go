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
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func auditMakeCert(t *testing.T, tmpl, parent *x509.Certificate, pub any, signer crypto.Signer) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	return c
}

func auditMakePKI(t *testing.T) (
	rootCert *x509.Certificate, rootKey *ecdsa.PrivateKey,
	interCert *x509.Certificate, interKey *ecdsa.PrivateKey,
	leafCert *x509.Certificate, leafKey *ecdsa.PrivateKey,
	tsaCert *x509.Certificate, tsaKey *ecdsa.PrivateKey,
) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)

	var err error
	rootKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(100),
		Subject:               pkix.Name{CommonName: "Audit Root CA"},
		NotBefore:             now.Add(-2 * time.Hour),
		NotAfter:              now.Add(48 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	rootCert = auditMakeCert(t, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)

	interKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	interTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(200),
		Subject:               pkix.Name{CommonName: "Audit Intermediate CA"},
		NotBefore:             now.Add(-2 * time.Hour),
		NotAfter:              now.Add(48 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	interCert = auditMakeCert(t, interTmpl, rootCert, &interKey.PublicKey, rootKey)

	leafKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(300),
		Subject:      pkix.Name{CommonName: "Audit Leaf Signer"},
		NotBefore:    now.Add(-2 * time.Hour),
		NotAfter:     now.Add(48 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	leafCert = auditMakeCert(t, leafTmpl, interCert, &leafKey.PublicKey, interKey)

	tsaKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tsaTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(400),
		Subject:      pkix.Name{CommonName: "Audit TSA"},
		NotBefore:    now.Add(-2 * time.Hour),
		NotAfter:     now.Add(48 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
	}
	tsaCert = auditMakeCert(t, tsaTmpl, interCert, &tsaKey.PublicKey, interKey)
	return
}

// buildCraftedPDF builds a minimal raw PDF from numbered object bodies and a
// root object number, returning valid xref offsets.
func buildCraftedPDF(objs map[int]string, rootNum int) []byte {
	maxNum := 0
	for n := range objs {
		if n > maxNum {
			maxNum = n
		}
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offsets := make([]int, maxNum+1)
	for n := 1; n <= maxNum; n++ {
		body, ok := objs[n]
		if !ok {
			continue
		}
		offsets[n] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", n, body)
	}
	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", maxNum+1)
	for n := 1; n <= maxNum; n++ {
		if _, ok := objs[n]; ok {
			fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[n])
		} else {
			buf.WriteString("0000000000 65535 f \n")
		}
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", maxNum+1, rootNum, xrefOff)
	return buf.Bytes()
}

// patchSignedContents replaces the hex CMS blob in a gopdf-signed PDF's
// /Contents <...> slot in place without shifting any byte offsets.
func patchSignedContents(t *testing.T, signed []byte, blob []byte) []byte {
	t.Helper()
	buf := append([]byte(nil), signed...)
	at := bytes.LastIndex(buf, []byte(sigContentsKey+"<"))
	if at < 0 {
		t.Fatal("missing /Contents <")
	}
	open := at + len(sigContentsKey)
	closeIdx := bytes.IndexByte(buf[open+1:], '>') + open + 1
	reserved := closeIdx - open - 1
	hexBlob := strings.ToUpper(hex.EncodeToString(blob))
	if len(hexBlob) > reserved {
		t.Fatalf("patched CMS blob (%d hex) exceeds reserve (%d)", len(hexBlob), reserved)
	}
	copy(buf[open+1:closeIdx], hexBlob+strings.Repeat("0", reserved-len(hexBlob)))
	return buf
}

// --- Findings [0] & [227]: ByteRange-to-/Contents exact token binding ---

func TestAuditPR1_ByteRangeContentsDecoupling_PageTamper(t *testing.T) {
	rootCert, _, interCert, _, leafCert, leafKey, _, _ := auditMakePKI(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	// Build a PDF whose page stream draws a space-prefixed hex string " <313030>" ("100"),
	// while the signature dict uses an indirect /Contents 7 0 R and points /ByteRange
	// at " <313030>" in the page stream.
	streamBody := "BT /F1 12 Tf 72 720 Td <313030> Tj ET"
	const brPlaceholder = "[0          0          0          0         ]"
	base := buildCraftedPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [6 0 R] /SigFlags 3 >> >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R /Annots [6 0 R] >>",
		4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		5: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(streamBody), streamBody),
		6: fmt.Sprintf("<< /Type /Annot /Subtype /Widget /FT /Sig /T (Sig1) /Rect [0 0 0 0] /V << /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange %s /Contents 7 0 R >> >>", brPlaceholder),
	}, 1)

	// Point ByteRange at " <313030>" (space + hex string) inside page stream.
	gap := []byte(" <313030>")
	gapStart := bytes.Index(base, gap)
	if gapStart < 0 {
		t.Fatal("missing page hex string")
	}
	gapEnd := gapStart + len(gap)

	brOff := bytes.Index(base, []byte(brPlaceholder))
	brStr := fmt.Sprintf("[%-10d %-10d %-10d %-10d]", 0, gapStart, gapEnd, len(base)-gapEnd)
	copy(base[brOff:], brStr)

	// Sign the spans [0, gapStart) and [gapEnd, len(base)) and append indirect object 7
	// holding the real CMS signature in an incremental update.
	h := sha256.New()
	h.Write(base[:gapStart])
	h.Write(base[gapEnd:])
	blob, err := buildCMS(SignOptions{
		Certificate: leafCert,
		Key:         leafKey,
		Chain:       []*x509.Certificate{interCert},
	}, h.Sum(nil))
	if err != nil {
		t.Fatal(err)
	}

	rBase, err := NewReader(base)
	if err != nil {
		t.Fatal(err)
	}
	var inc bytes.Buffer
	inc.Write(base)
	obj7Off := inc.Len()
	fmt.Fprintf(&inc, "7 0 obj\n<%X>\nendobj\n", blob)
	xrefOff := inc.Len()
	fmt.Fprintf(&inc, "xref\n7 1\n%010d 00000 n \ntrailer\n<< /Size 8 /Root 1 0 R /Prev %d >>\nstartxref\n%d\n%%%%EOF\n",
		obj7Off, rBase.startXref, xrefOff)
	crafted := inc.Bytes()

	// Both before and after mutating "100" -> "999" in the page stream, Verify and VerifyWith must reject.
	for _, mutate := range []bool{false, true} {
		data := append([]byte(nil), crafted...)
		if mutate {
			idx := bytes.Index(data, []byte("<313030>"))
			copy(data[idx:], []byte("<393939>"))
		}
		r, err := NewReader(data)
		if err != nil {
			t.Fatalf("NewReader(mutate=%v): %v", mutate, err)
		}
		sigs := r.Signatures()
		if len(sigs) != 1 {
			t.Fatalf("mutate=%v: got %d sigs, want 1", mutate, len(sigs))
		}
		if err := sigs[0].Verify(); err == nil {
			t.Fatalf("mutate=%v: Verify() accepted decoupled ByteRange / indirect Contents", mutate)
		}
		if _, err := sigs[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil {
			t.Fatalf("mutate=%v: VerifyWith() accepted decoupled ByteRange / indirect Contents", mutate)
		}
	}
}

func TestAuditPR1_ByteRangeDecoupledFromDirectContentsAndLeadingSpace(t *testing.T) {
	cert, key := testSigner(t, "Direct Decouple")

	t.Run("DecoupledDirectContentsToPageHex", func(t *testing.T) {
		streamBody := "BT /F1 12 Tf 72 720 Td <313030> Tj ET"
		const brPlaceholder = "[0          0          0          0         ]"
		reserve := strings.Repeat("0", 4096)
		pdf := buildCraftedPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [6 0 R] /SigFlags 3 >> >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R /Annots [6 0 R] >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(streamBody), streamBody),
			6: "<< /Type /Annot /Subtype /Widget /FT /Sig /T (Sig1) /Rect [0 0 0 0] /V 7 0 R >>",
			7: fmt.Sprintf("<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange %s /Contents <%s> >>", brPlaceholder, reserve),
		}, 1)

		// Point ByteRange at <313030> in page stream while placing valid CMS in /Contents of obj 7.
		gapStart := bytes.Index(pdf, []byte("<313030>"))
		gapEnd := gapStart + len("<313030>")
		brOff := bytes.Index(pdf, []byte(brPlaceholder))
		copy(pdf[brOff:], fmt.Sprintf("[%-10d %-10d %-10d %-10d]", 0, gapStart, gapEnd, len(pdf)-gapEnd))

		// Even if the attacker puts a real CMS in /Contents, /Contents is NOT the ByteRange gap.
		h := sha256.New()
		h.Write(pdf[:gapStart])
		h.Write(pdf[gapEnd:])
		blob, err := buildCMS(SignOptions{Certificate: cert, Key: key}, h.Sum(nil))
		if err != nil {
			t.Fatal(err)
		}
		pdf = patchSignedContents(t, pdf, blob)

		r, err := NewReader(pdf)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Signatures()[0].Verify(); err == nil {
			t.Fatal("Verify() accepted ByteRange pointing at page hex string instead of /Contents")
		}
	})

	t.Run("LeadingSpaceInByteRangeAroundRealContents", func(t *testing.T) {
		_, signed := signedFixture(t, SignOptions{Certificate: cert, Key: key})
		buf := append([]byte(nil), signed...)

		brKey := bytes.Index(buf, []byte(sigByteRangeKey))
		contentsAt := bytes.Index(buf[brKey:], []byte(sigContentsKey+"<")) + brKey
		open := contentsAt + len(sigContentsKey)
		closeIdx := bytes.IndexByte(buf[open+1:], '>') + open + 1

		// Shift gap start left by 1 byte to include the space before '<'.
		badOpen := open - 1
		brEnd := bytes.IndexByte(buf[brKey:], ']') + brKey + 1
		brStr := fmt.Sprintf("[0 %d %d %d]", badOpen, closeIdx+1, len(buf)-(closeIdx+1))
		slotLen := brEnd - (brKey + len(sigByteRangeKey))
		copy(buf[brKey+len(sigByteRangeKey):brEnd], brStr+strings.Repeat(" ", slotLen-len(brStr)))

		h := sha256.New()
		h.Write(buf[:badOpen])
		h.Write(buf[closeIdx+1:])
		blob, err := buildCMS(SignOptions{Certificate: cert, Key: key}, h.Sum(nil))
		if err != nil {
			t.Fatal(err)
		}
		buf = patchSignedContents(t, buf, blob)

		r, err := NewReader(buf)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Signatures()[0].Verify(); err == nil {
			t.Fatal("Verify() accepted ByteRange including leading whitespace outside /Contents '<'")
		}
	})

	t.Run("InlineVInIndirectFieldAcceptedAndDuplicateContentsRejected", func(t *testing.T) {
		const brPlaceholder = "[0          0          0          0         ]"
		reserve := strings.Repeat("0", 8192)
		pdf := buildCraftedPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [5 0 R] /SigFlags 3 >> >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Annots [5 0 R] >>",
			4: "<< /Length 0 >>\nstream\n\nendstream",
			5: fmt.Sprintf("<< /Type /Annot /Subtype /Widget /FT /Sig /T (InlineSig) /Rect [0 0 0 0] /V << /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange %s /Contents <%s> >> >>", brPlaceholder, reserve),
		}, 1)

		open := bytes.Index(pdf, []byte("/Contents <")) + len("/Contents ")
		closeEnd := bytes.IndexByte(pdf[open+1:], '>') + open + 2
		brOff := bytes.Index(pdf, []byte(brPlaceholder))
		copy(pdf[brOff:], fmt.Sprintf("[%-10d %-10d %-10d %-10d]", 0, open, closeEnd, len(pdf)-closeEnd))
		h := sha256.New()
		h.Write(pdf[:open])
		h.Write(pdf[closeEnd:])
		blob, err := buildCMS(SignOptions{Certificate: cert, Key: key}, h.Sum(nil))
		if err != nil {
			t.Fatal(err)
		}
		pdf = patchSignedContents(t, pdf, blob)

		r, err := NewReader(pdf)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Signatures()[0].Verify(); err != nil {
			t.Fatalf("inline /V in indirect field should verify, got: %v", err)
		}

		// Duplicate /Contents keys in signature dict must be rejected.
		dupPDF := buildCraftedPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [5 0 R] /SigFlags 3 >> >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Annots [5 0 R] >>",
			4: "<< /Length 0 >>\nstream\n\nendstream",
			5: "<< /Type /Annot /Subtype /Widget /FT /Sig /T (DupSig) /Rect [0 0 0 0] /V 6 0 R >>",
			6: fmt.Sprintf("<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange %s /Contents <AABB> /Contents <%s> >>", brPlaceholder, reserve),
		}, 1)
		open2 := bytes.LastIndex(dupPDF, []byte("/Contents <")) + len("/Contents ")
		closeEnd2 := bytes.IndexByte(dupPDF[open2+1:], '>') + open2 + 2
		brOff2 := bytes.Index(dupPDF, []byte(brPlaceholder))
		copy(dupPDF[brOff2:], fmt.Sprintf("[%-10d %-10d %-10d %-10d]", 0, open2, closeEnd2, len(dupPDF)-closeEnd2))
		h2 := sha256.New()
		h2.Write(dupPDF[:open2])
		h2.Write(dupPDF[closeEnd2:])
		blob2, err := buildCMS(SignOptions{Certificate: cert, Key: key}, h2.Sum(nil))
		if err != nil {
			t.Fatal(err)
		}
		dupPDF = patchSignedContents(t, dupPDF, blob2)
		rDup, err := NewReader(dupPDF)
		if err != nil {
			t.Fatal(err)
		}
		if err := rDup.Signatures()[0].Verify(); err == nil {
			t.Fatal("Verify() accepted signature dict with duplicate /Contents keys")
		}
	})
}

// --- Findings [1] & [228]: VerifyTimestampWith TSA EKU enforcement ---

func TestAuditPR1_VerifyTimestampWith_EKUEnforcement(t *testing.T) {
	rootCert, _, interCert, interKey, leafCert, leafKey, validTSACert, validTSAKey := auditMakePKI(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)
	now := time.Now().UTC().Truncate(time.Second)

	makeCertWithEKU := func(cn string, ekus []x509.ExtKeyUsage) (*x509.Certificate, *ecdsa.PrivateKey) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(500 + int64(len(cn))),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    now.Add(-2 * time.Hour),
			NotAfter:     now.Add(48 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  ekus,
		}
		return auditMakeCert(t, tmpl, interCert, &k.PublicKey, interKey), k
	}

	serverAuthCert, serverAuthKey := makeCertWithEKU("TLS Server Only", []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	emailCert, emailKey := makeCertWithEKU("Email Signer", []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection})
	noEKUCert, noEKUKey := makeCertWithEKU("No EKU Leaf", nil)

	signWithTSA := func(tsaC *x509.Certificate, tsaK crypto.Signer, genTime time.Time) Signature {
		_, out := signedFixture(t, SignOptions{
			Certificate:   leafCert,
			Key:           leafKey,
			Chain:         []*x509.Certificate{interCert},
			ReservedBytes: 16384,
			TimestampFunc: func(sig []byte) ([]byte, error) {
				return BuildTimestampToken(LocalTimestampOptions{
					Certificate: tsaC,
					Key:         tsaK,
					Chain:       []*x509.Certificate{interCert},
					GenTime:     genTime,
				}, sig)
			},
		})
		r, err := NewReader(out)
		if err != nil {
			t.Fatal(err)
		}
		return r.Signatures()[0]
	}

	// Valid TSA with ExtKeyUsageTimeStamping succeeds.
	validSig := signWithTSA(validTSACert, validTSAKey, now)
	if _, err := validSig.VerifyTimestampWith(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("VerifyTimestampWith rejected valid TSA: %v", err)
	}

	// ServerAuth-only, EmailProtection-only, and no-EKU certs must all fail.
	for _, tc := range []struct {
		name string
		cert *x509.Certificate
		key  crypto.Signer
		time time.Time
	}{
		{"ServerAuthOnly", serverAuthCert, serverAuthKey, now},
		{"EmailProtectionOnly", emailCert, emailKey, now},
		{"NoEKUExtension", noEKUCert, noEKUKey, now},
		{"BackdatedBeforeTSANotBefore", validTSACert, validTSAKey, now.Add(-24 * time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := signWithTSA(tc.cert, tc.key, tc.time)
			if _, err := s.VerifyTimestampWith(x509.VerifyOptions{Roots: roots}); err == nil {
				t.Fatalf("VerifyTimestampWith accepted %s timestamp", tc.name)
			}
		})
	}
}

// --- Findings [9] & [237]: Updater.Sign + AddDSS catalog clobbering, VRI merge, determinism ---

func TestAuditPR1_AddDSSAndSignPreserveCatalogAndMergeDeterministically(t *testing.T) {
	rootCert, _, interCert, _, leafCert, leafKey, _, _ := auditMakePKI(t)

	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "Catalog and DSS Preservation")
	base := docBytes(t, doc)

	t.Run("AddDSSThenSignSameUpdater", func(t *testing.T) {
		r, err := NewReader(base)
		if err != nil {
			t.Fatal(err)
		}
		u := Update(r)
		if err := u.AddDSS(DSSData{
			Certs: [][]byte{interCert.Raw},
			CRLs:  [][]byte{[]byte("crl-1")},
		}); err != nil {
			t.Fatal(err)
		}
		if err := u.Sign(SignOptions{
			Certificate: leafCert,
			Key:         leafKey,
		}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatal(err)
		}
		r2, err := NewReader(out.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		sigs := r2.Signatures()
		if len(sigs) != 1 {
			t.Fatalf("got %d sigs, want 1", len(sigs))
		}
		if err := sigs[0].Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		dss := r2.DSS()
		if dss == nil || len(dss.Certs) != 1 || len(dss.CRLs) != 1 {
			t.Fatalf("DSS clobbered by Sign: %+v", dss)
		}
	})

	t.Run("SignThenAddDSSSameUpdater", func(t *testing.T) {
		r, err := NewReader(base)
		if err != nil {
			t.Fatal(err)
		}
		u := Update(r)
		if err := u.Sign(SignOptions{
			Certificate: leafCert,
			Key:         leafKey,
		}); err != nil {
			t.Fatal(err)
		}
		if err := u.AddDSS(DSSData{
			Certs: [][]byte{interCert.Raw},
			OCSPs: [][]byte{[]byte("ocsp-1")},
		}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatal(err)
		}
		r2, err := NewReader(out.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		sigs := r2.Signatures()
		if len(sigs) != 1 {
			t.Fatalf("got %d sigs, want 1", len(sigs))
		}
		if err := sigs[0].Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		dss := r2.DSS()
		if dss == nil || len(dss.Certs) != 1 || len(dss.OCSPs) != 1 {
			t.Fatalf("DSS missing after Sign+AddDSS: %+v", dss)
		}
	})

	t.Run("ConsecutiveAddDSSAndVRIMerge", func(t *testing.T) {
		r, err := NewReader(base)
		if err != nil {
			t.Fatal(err)
		}
		ts1 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		vriK1 := strings.Repeat("A", 40)
		vriK2 := strings.Repeat("B", 40)

		u := Update(r)
		if err := u.AddDSS(DSSData{
			Certs: [][]byte{rootCert.Raw},
			CRLs:  [][]byte{[]byte("crl-a")},
			OCSPs: [][]byte{[]byte("ocsp-a")},
			VRI: map[string]VRIEntry{
				vriK1: {
					Certs:     [][]byte{rootCert.Raw},
					Timestamp: ts1,
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		// Second AddDSS on the SAME Updater must merge global arrays AND merge VRI[vriK1].
		if err := u.AddDSS(DSSData{
			Certs: [][]byte{interCert.Raw},
			CRLs:  [][]byte{[]byte("crl-b")},
			OCSPs: [][]byte{[]byte("ocsp-b")},
			VRI: map[string]VRIEntry{
				strings.ToLower(vriK1): {
					Certs: [][]byte{interCert.Raw},
					CRLs:  [][]byte{[]byte("vri-crl-1")},
					OCSPs: [][]byte{[]byte("vri-ocsp-1")},
				},
				vriK2: {
					Certs: [][]byte{leafCert.Raw},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		var out1 bytes.Buffer
		if _, err := u.WriteTo(&out1); err != nil {
			t.Fatal(err)
		}

		r1, err := NewReader(out1.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		dss1 := r1.DSS()
		if dss1 == nil || len(dss1.Certs) != 2 || len(dss1.CRLs) != 2 || len(dss1.OCSPs) != 2 {
			t.Fatalf("consecutive AddDSS lost global entries: %+v", dss1)
		}
		ent1, ok := dss1.VRI[vriK1]
		if !ok || len(ent1.Certs) != 2 || len(ent1.CRLs) != 1 || len(ent1.OCSPs) != 1 || !ent1.Timestamp.Equal(ts1) {
			t.Fatalf("VRI[%s] not merged properly: %+v", vriK1, ent1)
		}
		if ent2, ok := dss1.VRI[vriK2]; !ok || len(ent2.Certs) != 1 {
			t.Fatalf("VRI[%s] missing: %+v", vriK2, ent2)
		}

		// Merging into an already-saved /DSS in a second incremental update must also preserve VRI entries.
		u2 := Update(r1)
		if err := u2.AddDSS(DSSData{
			VRI: map[string]VRIEntry{
				vriK1: {
					CRLs: [][]byte{[]byte("vri-crl-2")},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		var out2 bytes.Buffer
		if _, err := u2.WriteTo(&out2); err != nil {
			t.Fatal(err)
		}
		r2, err := NewReader(out2.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		ent1After := r2.DSS().VRI[vriK1]
		if len(ent1After.Certs) != 2 || len(ent1After.CRLs) != 2 || len(ent1After.OCSPs) != 1 || !ent1After.Timestamp.Equal(ts1) {
			t.Fatalf("second-revision VRI merge lost data: %+v", ent1After)
		}
	})

	t.Run("DeterministicOutputAcrossMapIterations", func(t *testing.T) {
		vri := make(map[string]VRIEntry)
		for i := 0; i < 12; i++ {
			k := fmt.Sprintf("%040X", i+1)
			vri[k] = VRIEntry{
				Certs: [][]byte{[]byte(fmt.Sprintf("cert-%02d", i))},
				CRLs:  [][]byte{[]byte(fmt.Sprintf("crl-%02d", i))},
			}
		}
		var first []byte
		for run := 0; run < 10; run++ {
			r, err := NewReader(base)
			if err != nil {
				t.Fatal(err)
			}
			u := Update(r)
			if err := u.AddDSS(DSSData{VRI: vri}); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			if _, err := u.WriteTo(&buf); err != nil {
				t.Fatal(err)
			}
			if run == 0 {
				first = buf.Bytes()
			} else if !bytes.Equal(first, buf.Bytes()) {
				t.Fatalf("AddDSS output was non-deterministic on run %d", run)
			}
		}
	})
}

// --- Findings [10], [230], [234]: BuildTimestampToken & verifyTimestampCMS ---

func TestAuditPR1_BuildTimestampToken_SigningCertV2Ed25519AndOpenSSL(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	// Build a CA and RSA/ECDSA/Ed25519 TSA certs (with critical EKU id-kp-timeStamping for OpenSSL).
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "OpenSSL TSA Root CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caCert := auditMakeCert(t, caTmpl, caTmpl, &caKey.PublicKey, caKey)

	// Critical EKU = { id-kp-timeStamping } extension per RFC 3161 §2.3.
	critTSAEKUVal, err := asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 8}})
	if err != nil {
		t.Fatal(err)
	}
	critTSAEKUExt := pkix.Extension{
		Id:       asn1.ObjectIdentifier{2, 5, 29, 37},
		Critical: true,
		Value:    critTSAEKUVal,
	}

	rsaTSAKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsaTSACert := auditMakeCert(t, &x509.Certificate{
		SerialNumber:    big.NewInt(10),
		Subject:         pkix.Name{CommonName: "RSA TSA"},
		NotBefore:       now.Add(-time.Hour),
		NotAfter:        now.Add(24 * time.Hour),
		KeyUsage:        x509.KeyUsageDigitalSignature,
		ExtraExtensions: []pkix.Extension{critTSAEKUExt},
	}, caCert, &rsaTSAKey.PublicKey, caKey)

	ecTSAKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecTSACert := auditMakeCert(t, &x509.Certificate{
		SerialNumber:    big.NewInt(11),
		Subject:         pkix.Name{CommonName: "ECDSA TSA"},
		NotBefore:       now.Add(-time.Hour),
		NotAfter:        now.Add(24 * time.Hour),
		KeyUsage:        x509.KeyUsageDigitalSignature,
		ExtraExtensions: []pkix.Extension{critTSAEKUExt},
	}, caCert, &ecTSAKey.PublicKey, caKey)

	edPub, edTSAKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edTSACert := auditMakeCert(t, &x509.Certificate{
		SerialNumber:    big.NewInt(12),
		Subject:         pkix.Name{CommonName: "Ed25519 TSA"},
		NotBefore:       now.Add(-time.Hour),
		NotAfter:        now.Add(24 * time.Hour),
		KeyUsage:        x509.KeyUsageDigitalSignature,
		ExtraExtensions: []pkix.Extension{critTSAEKUExt},
	}, caCert, edPub, caKey)

	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	for _, tc := range []struct {
		name           string
		cert           *x509.Certificate
		key            crypto.Signer
		wantDigestOID  asn1.ObjectIdentifier
		wantAbsentParm bool
		checkOpenSSL   bool
	}{
		{"RSA", rsaTSACert, rsaTSAKey, oidSHA256, false, true},
		{"ECDSA", ecTSACert, ecTSAKey, oidSHA256, false, true},
		{"Ed25519", edTSACert, edTSAKey, oidSHA512, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := []byte("rfc3161-timestamp-message-" + tc.name)
			tok, err := BuildTimestampToken(LocalTimestampOptions{
				Certificate: tc.cert,
				Key:         tc.key,
				GenTime:     now,
			}, msg)
			if err != nil {
				t.Fatalf("BuildTimestampToken: %v", err)
			}
			_, sd, err := parseTimestampToken(tok)
			if err != nil {
				t.Fatalf("parseTimestampToken: %v", err)
			}
			si := sd.SignerInfos[0]
			if !si.DigestAlgorithm.Algorithm.Equal(tc.wantDigestOID) {
				t.Fatalf("DigestAlgorithm = %v, want %v", si.DigestAlgorithm.Algorithm, tc.wantDigestOID)
			}
			if tc.wantAbsentParm && len(si.DigestAlgorithm.Parameters.FullBytes) != 0 {
				t.Fatalf("RFC 8419 requires absent digestAlgorithm parameters for Ed25519, got %x", si.DigestAlgorithm.Parameters.FullBytes)
			}
			// Confirm id-aa-signingCertificateV2 is present and matches tc.cert,
			// and for Ed25519 confirm messageDigest is SHA-512(tstOctets).
			var tstOctets []byte
			if _, err := asn1.Unmarshal(sd.EncapContentInfo.EContent.Bytes, &tstOctets); err != nil {
				t.Fatal(err)
			}
			seqForm := append([]byte(nil), si.SignedAttrs.FullBytes...)
			seqForm[0] = 0x30
			var attrs []attribute
			if _, err := asn1.Unmarshal(seqForm, &attrs); err != nil {
				t.Fatal(err)
			}
			foundSCV2 := false
			for _, a := range attrs {
				if a.Type.Equal(oidSigningCertV2) {
					foundSCV2 = true
					if err := verifySigningCertificateV2Attr(a.Values.Bytes, tc.cert); err != nil {
						t.Fatalf("signingCertificateV2 verification failed: %v", err)
					}
				}
				if a.Type.Equal(oidMessageDigest) && tc.wantDigestOID.Equal(oidSHA512) {
					var gotMD []byte
					if _, err := asn1.Unmarshal(a.Values.Bytes, &gotMD); err != nil {
						t.Fatal(err)
					}
					wantMD := sha512.Sum512(tstOctets)
					if !bytes.Equal(gotMD, wantMD[:]) {
						t.Fatalf("Ed25519 timestamp messageDigest mismatch: got %x, want SHA-512 %x", gotMD, wantMD)
					}
				}
			}
			if !foundSCV2 {
				t.Fatal("BuildTimestampToken omitted mandatory RFC 5816 id-aa-signingCertificateV2")
			}

			// End-to-end verification in a signed PDF.
			signerCert, signerKey := testSigner(t, "Doc Signer")
			_, signed := signedFixture(t, SignOptions{
				Certificate:   signerCert,
				Key:           signerKey,
				ReservedBytes: 16384,
				TimestampFunc: func(sig []byte) ([]byte, error) {
					return BuildTimestampToken(LocalTimestampOptions{
						Certificate: tc.cert,
						Key:         tc.key,
						GenTime:     now,
					}, sig)
				},
			})
			r, err := NewReader(signed)
			if err != nil {
				t.Fatal(err)
			}
			s := r.Signatures()[0]
			if err := s.VerifyTimestamp(); err != nil {
				t.Fatalf("VerifyTimestamp(%s): %v", tc.name, err)
			}
			if _, err := s.VerifyTimestampWith(x509.VerifyOptions{Roots: roots}); err != nil {
				t.Fatalf("VerifyTimestampWith(%s): %v", tc.name, err)
			}

			// Cross-verify with OpenSSL when installed.
			if tc.checkOpenSSL {
				if opensslBin, err := exec.LookPath("openssl"); err == nil {
					tmp := t.TempDir()
					caPath := filepath.Join(tmp, "ca.pem")
					dataPath := filepath.Join(tmp, "data.bin")
					tokPath := filepath.Join(tmp, "token.der")
					caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw})
					if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(dataPath, msg, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(tokPath, tok, 0o600); err != nil {
						t.Fatal(err)
					}
					out, err := exec.Command(opensslBin, "ts", "-verify", "-data", dataPath, "-in", tokPath, "-token_in", "-CAfile", caPath).CombinedOutput()
					if err != nil {
						t.Fatalf("openssl ts -verify (%s) failed: %v\n%s", tc.name, err, out)
					}
				}
			}
		})
	}
}

func TestAuditPR1_VerifyTimestampCMS_Hardening(t *testing.T) {
	_, _, interCert, interKey, leafCert, leafKey, tsaCert, tsaKey := auditMakePKI(t)
	now := time.Now().UTC().Truncate(time.Second)

	// Produce a baseline valid signed PDF to supply a real outer signature.
	_, signed := signedFixture(t, SignOptions{
		Certificate:   leafCert,
		Key:           leafKey,
		Chain:         []*x509.Certificate{interCert},
		ReservedBytes: 16384,
		TimestampFunc: func(sig []byte) ([]byte, error) {
			return BuildTimestampToken(LocalTimestampOptions{
				Certificate: tsaCert,
				Key:         tsaKey,
				GenTime:     now,
			}, sig)
		},
	})
	r, err := NewReader(signed)
	if err != nil {
		t.Fatal(err)
	}
	baseSig := r.Signatures()[0]
	outerSD, err := parseCMSSignedData(baseSig.blob)
	if err != nil {
		t.Fatal(err)
	}
	outerSigBytes := outerSD.SignerInfos[0].Signature

	// Helper to build custom TimeStampToken CMS blobs for negative tests.
	buildCustomTST := func(attrs []attribute, includeSignedAttrs bool, sidCert *x509.Certificate, embedCerts []*x509.Certificate, extraSignerInfo bool) []byte {
		tst := tstInfoASN1{
			Version: 1,
			Policy:  oidDefaultTSAPol,
			MessageImprint: messageImprintASN1{
				HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
				HashedMessage: sha256Sum(outerSigBytes),
			},
			SerialNumber: big.NewInt(999),
			GenTime:      now,
		}
		tstBytes, err := asn1.Marshal(tst)
		if err != nil {
			t.Fatal(err)
		}
		octet, _ := asn1.Marshal(tstBytes)

		var carriedForm []byte
		var sigBytes []byte
		if includeSignedAttrs {
			var enc [][]byte
			for _, a := range attrs {
				b, err := asn1.Marshal(a)
				if err != nil {
					t.Fatal(err)
				}
				enc = append(enc, b)
			}
			signedForm := derSet(0x31, enc)
			carriedForm = derSet(0xA0, enc)
			sigBytes, err = tsaKey.Sign(rand.Reader, sha256Sum(signedForm), crypto.SHA256)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			sigBytes, err = tsaKey.Sign(rand.Reader, sha256Sum(tstBytes), crypto.SHA256)
			if err != nil {
				t.Fatal(err)
			}
		}

		sidBytes, _ := asn1.Marshal(issuerAndSerial{
			Issuer:       asn1.RawValue{FullBytes: sidCert.RawIssuer},
			SerialNumber: sidCert.SerialNumber,
		})
		digestAlg := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		si := signerInfo{
			Version:            1,
			SID:                asn1.RawValue{FullBytes: sidBytes},
			DigestAlgorithm:    digestAlg,
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
			Signature:          sigBytes,
		}
		if includeSignedAttrs {
			si.SignedAttrs = asn1.RawValue{FullBytes: carriedForm}
		}
		sis := []signerInfo{si}
		if extraSignerInfo {
			sis = append(sis, si)
		}
		var certBytes []byte
		for _, c := range embedCerts {
			certBytes = append(certBytes, c.Raw...)
		}
		sd := signedData{
			Version:          3,
			DigestAlgorithms: []pkix.AlgorithmIdentifier{digestAlg},
			EncapContentInfo: encapContentInfo{
				EContentType: oidTSTInfo,
				EContent:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(octet)), octet...)},
			},
			Certificates: asn1.RawValue{
				Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true,
				Bytes:     certBytes,
				FullBytes: append(derHeader(0xA0, len(certBytes)), certBytes...),
			},
			SignerInfos: sis,
		}
		sdBytes, err := asn1.Marshal(sd)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := asn1.Marshal(contentInfo{
			ContentType: oidSignedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	// Precompute tstBytes digest matching buildCustomTST.
	tstTemplate := tstInfoASN1{
		Version: 1,
		Policy:  oidDefaultTSAPol,
		MessageImprint: messageImprintASN1{
			HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
			HashedMessage: sha256Sum(outerSigBytes),
		},
		SerialNumber: big.NewInt(999),
		GenTime:      now,
	}
	tstBytes, _ := asn1.Marshal(tstTemplate)
	tstDigest := sha256Sum(tstBytes)

	mkSet := func(vals ...any) asn1.RawValue {
		var body []byte
		for _, v := range vals {
			b, err := asn1.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			body = append(body, b...)
		}
		return asn1.RawValue{FullBytes: append(derHeader(0x31, len(body)), body...)}
	}

	// Build a second cert sharing tsaKey's public key (for signingCertificateV2 substitution test).
	swappedTSA := auditMakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(401),
		Subject:      pkix.Name{CommonName: "Substituted TSA"},
		NotBefore:    now.Add(-2 * time.Hour),
		NotAfter:     now.Add(48 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
	}, interCert, &tsaKey.PublicKey, interKey)

	cases := []struct {
		name string
		tok  []byte
	}{
		{
			name: "CrossProtocolContentTypeOidData",
			tok: buildCustomTST([]attribute{
				{Type: oidContentType, Values: mkSet(oidData)},
				{Type: oidMessageDigest, Values: mkSet(tstDigest)},
			}, true, tsaCert, []*x509.Certificate{tsaCert}, false),
		},
		{
			name: "MissingContentTypeAttr",
			tok: buildCustomTST([]attribute{
				{Type: oidMessageDigest, Values: mkSet(tstDigest)},
			}, true, tsaCert, []*x509.Certificate{tsaCert}, false),
		},
		{
			name: "DuplicateMessageDigestAttr",
			tok: buildCustomTST([]attribute{
				{Type: oidContentType, Values: mkSet(oidTSTInfo)},
				{Type: oidMessageDigest, Values: mkSet(make([]byte, 32))},
				{Type: oidMessageDigest, Values: mkSet(tstDigest)},
			}, true, tsaCert, []*x509.Certificate{tsaCert}, false),
		},
		{
			name: "MultiValuedMessageDigestSet",
			tok: buildCustomTST([]attribute{
				{Type: oidContentType, Values: mkSet(oidTSTInfo)},
				{Type: oidMessageDigest, Values: mkSet(tstDigest, make([]byte, 32))},
			}, true, tsaCert, []*x509.Certificate{tsaCert}, false),
		},
		{
			name: "OmittedSignedAttrs",
			tok:  buildCustomTST(nil, false, tsaCert, []*x509.Certificate{tsaCert}, false),
		},
		{
			name: "MismatchedSIDNoFallbackToCerts0",
			tok: buildCustomTST([]attribute{
				{Type: oidContentType, Values: mkSet(oidTSTInfo)},
				{Type: oidMessageDigest, Values: mkSet(tstDigest)},
			}, true, leafCert, []*x509.Certificate{tsaCert}, false),
		},
		{
			name: "ExtraSignerInfo",
			tok: buildCustomTST([]attribute{
				{Type: oidContentType, Values: mkSet(oidTSTInfo)},
				{Type: oidMessageDigest, Values: mkSet(tstDigest)},
			}, true, tsaCert, []*x509.Certificate{tsaCert}, true),
		},
		{
			name: "SigningCertV2Mismatch",
			tok: buildCustomTST([]attribute{
				{Type: oidContentType, Values: mkSet(oidTSTInfo)},
				{Type: oidMessageDigest, Values: mkSet(tstDigest)},
				{Type: oidSigningCertV2, Values: mkSet(signingCertificateV2{
					Certs: []essCertIDv2{{CertHash: sha256Sum(tsaCert.Raw)}},
				})},
			}, true, swappedTSA, []*x509.Certificate{swappedTSA}, false),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := baseSig
			s.Timestamp = &TimestampInfo{Raw: tc.tok}
			if err := s.VerifyTimestamp(); err == nil {
				t.Fatalf("VerifyTimestamp() accepted malformed token (%s)", tc.name)
			}
		})
	}
}

// --- Finding [11]: signBuffer must not corrupt Catalog containing /ByteRange [ ---

func TestAuditPR1_SignBufferDoesNotCorruptCatalogWithInlineByteRange(t *testing.T) {
	rootCert, _, interCert, _, leafCert, leafKey, _, _ := auditMakePKI(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	// Object 1 (Catalog) contains an inline /Perms /UR3 dict with BOTH /ByteRange [
	// and a zero-filled /Contents <0000...> string that would fool naive bytes.Index.
	fakeContentsHex := strings.Repeat("0", 64)
	src := buildCraftedPDF(map[int]string{
		1: fmt.Sprintf("<< /Type /Catalog /Pages 2 0 R /Perms << /UR3 << /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange [0 10 20 10] /Contents <%s> >> >> >>", fakeContentsHex),
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R >>",
		4: "<< /Length 0 >>\nstream\n\nendstream",
	}, 1)

	r, err := NewReader(src)
	if err != nil {
		t.Fatal(err)
	}
	u := Update(r)
	if err := u.Sign(SignOptions{
		Certificate: leafCert,
		Key:         leafKey,
		Chain:       []*x509.Certificate{interCert},
	}); err != nil {
		t.Fatal(err)
	}
	var signed bytes.Buffer
	if _, err := u.WriteTo(&signed); err != nil {
		t.Fatal(err)
	}

	r2, err := NewReader(signed.Bytes())
	if err != nil {
		t.Fatalf("signed PDF failed to parse (Catalog corrupted): %v", err)
	}
	// Verify /Perms /UR3 /ByteRange in Catalog was NOT overwritten.
	perms, ok := r2.resolve(r2.Catalog()["Perms"]).(Dict)
	if !ok {
		t.Fatal("missing /Perms in signed PDF catalog")
	}
	ur3, ok := r2.resolve(perms["UR3"]).(Dict)
	if !ok {
		t.Fatal("missing /Perms /UR3 in signed PDF catalog")
	}
	ur3BR, ok := r2.resolve(ur3["ByteRange"]).(Array)
	if !ok || len(ur3BR) != 4 || ur3BR[0] != int64(0) || ur3BR[1] != int64(10) || ur3BR[2] != int64(20) || ur3BR[3] != int64(10) {
		t.Fatalf("/Perms /UR3 /ByteRange corrupted: %+v", ur3BR)
	}
	sigs := r2.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("got %d sigs, want 1", len(sigs))
	}
	if err := sigs[0].Verify(); err != nil {
		t.Fatalf("Verify() failed: %v", err)
	}
	if _, err := sigs[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("VerifyWith() failed: %v", err)
	}
}

// --- Finding [229]: id-aa-signingCertificate / V2 verification ---

func TestAuditPR1_SigningCertificateSubstitutionRejected(t *testing.T) {
	rootCert, _, interCert, interKey, _, _, _, _ := auditMakePKI(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)
	now := time.Now().UTC().Truncate(time.Second)

	sharedKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certA := auditMakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(601),
		Subject:      pkix.Name{CommonName: "Alice (Original)"},
		NotBefore:    now.Add(-2 * time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}, interCert, &sharedKey.PublicKey, interKey)
	certB := auditMakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(602),
		Subject:      pkix.Name{CommonName: "Mallory (Substituted)"},
		NotBefore:    now.Add(-2 * time.Hour),
		NotAfter:     now.Add(48 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}, interCert, &sharedKey.PublicKey, interKey)

	// Swap unsigned SignedData.certificates and SignerInfo.SID from certA to certB.
	swapUnsignedCert := func(signed []byte) []byte {
		r, err := NewReader(signed)
		if err != nil {
			t.Fatal(err)
		}
		sd, err := parseCMSSignedData(r.Signatures()[0].blob)
		if err != nil {
			t.Fatal(err)
		}
		sidB, _ := asn1.Marshal(issuerAndSerial{
			Issuer:       asn1.RawValue{FullBytes: certB.RawIssuer},
			SerialNumber: certB.SerialNumber,
		})
		sd.SignerInfos[0].SID = asn1.RawValue{FullBytes: sidB}
		var certBytes []byte
		certBytes = append(certBytes, certB.Raw...)
		certBytes = append(certBytes, interCert.Raw...)
		sd.Certificates = asn1.RawValue{
			Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true,
			Bytes:     certBytes,
			FullBytes: append(derHeader(0xA0, len(certBytes)), certBytes...),
		}
		sdBytes, err := asn1.Marshal(*sd)
		if err != nil {
			t.Fatal(err)
		}
		ciBytes, err := asn1.Marshal(contentInfo{
			ContentType: oidSignedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return patchSignedContents(t, signed, ciBytes)
	}

	t.Run("PAdES_SigningCertV2_IdentitySwap", func(t *testing.T) {
		_, signed := signedFixture(t, SignOptions{
			Certificate: certA,
			Key:         sharedKey,
			Chain:       []*x509.Certificate{interCert},
			PAdES:       true,
		})
		swapped := swapUnsignedCert(signed)
		r, err := NewReader(swapped)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Signatures()[0].Verify(); !errors.Is(err, ErrSigningCertMismatch) {
			t.Fatalf("Verify() error = %v, want ErrSigningCertMismatch", err)
		}
		if _, err := r.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); !errors.Is(err, ErrSigningCertMismatch) {
			t.Fatalf("VerifyWith() error = %v, want ErrSigningCertMismatch", err)
		}
	})

	t.Run("RFC2634_SigningCertV1_IdentitySwap", func(t *testing.T) {
		_, signed := signedFixture(t, SignOptions{
			Certificate: certA,
			Key:         sharedKey,
			Chain:       []*x509.Certificate{interCert},
		})
		r0, _ := NewReader(signed)
		br := r0.Signatures()[0].ByteRange
		h := sha256.New()
		h.Write(signed[br[0] : br[0]+br[1]])
		h.Write(signed[br[2] : br[2]+br[3]])
		fileDigest := h.Sum(nil)

		// Build CMS with RFC 2634 id-aa-signingCertificate (V1, SHA-1 of certA).
		certSHA1 := sha1.Sum(certA.Raw)
		type essCertID struct {
			CertHash []byte
		}
		type signingCertV1 struct {
			Certs []essCertID
		}
		mkSet := func(v any) asn1.RawValue {
			b, err := asn1.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			return asn1.RawValue{FullBytes: append(derHeader(0x31, len(b)), b...)}
		}
		attrs := []attribute{
			{Type: oidContentType, Values: mkSet(oidData)},
			{Type: oidMessageDigest, Values: mkSet(fileDigest)},
			{Type: oidSigningCertV1, Values: mkSet(signingCertV1{Certs: []essCertID{{CertHash: certSHA1[:]}}})},
		}
		var enc [][]byte
		for _, a := range attrs {
			b, _ := asn1.Marshal(a)
			enc = append(enc, b)
		}
		signedForm := derSet(0x31, enc)
		carriedForm := derSet(0xA0, enc)
		sigBytes, err := sharedKey.Sign(rand.Reader, sha256Sum(signedForm), crypto.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		sidA, _ := asn1.Marshal(issuerAndSerial{
			Issuer:       asn1.RawValue{FullBytes: certA.RawIssuer},
			SerialNumber: certA.SerialNumber,
		})
		digestAlg := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		var certBytes []byte
		certBytes = append(certBytes, certA.Raw...)
		certBytes = append(certBytes, interCert.Raw...)
		sd := signedData{
			Version:          1,
			DigestAlgorithms: []pkix.AlgorithmIdentifier{digestAlg},
			EncapContentInfo: encapContentInfo{EContentType: oidData},
			Certificates: asn1.RawValue{
				Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true,
				Bytes:     certBytes,
				FullBytes: append(derHeader(0xA0, len(certBytes)), certBytes...),
			},
			SignerInfos: []signerInfo{{
				Version:            1,
				SID:                asn1.RawValue{FullBytes: sidA},
				DigestAlgorithm:    digestAlg,
				SignedAttrs:        asn1.RawValue{FullBytes: carriedForm},
				SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
				Signature:          sigBytes,
			}},
		}
		sdBytes, _ := asn1.Marshal(sd)
		ciBytes, _ := asn1.Marshal(contentInfo{
			ContentType: oidSignedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
		})
		v1PDF := patchSignedContents(t, signed, ciBytes)

		// Valid V1 must pass.
		rValid, err := NewReader(v1PDF)
		if err != nil {
			t.Fatal(err)
		}
		if err := rValid.Signatures()[0].Verify(); err != nil {
			t.Fatalf("valid RFC 2634 V1 signature failed Verify(): %v", err)
		}

		// Swapping certA -> certB must fail with ErrSigningCertMismatch.
		swapped := swapUnsignedCert(v1PDF)
		rBad, err := NewReader(swapped)
		if err != nil {
			t.Fatal(err)
		}
		if err := rBad.Signatures()[0].Verify(); !errors.Is(err, ErrSigningCertMismatch) {
			t.Fatalf("swapped V1 Verify() = %v, want ErrSigningCertMismatch", err)
		}
	})
}

// --- Finding [231]: VerifyWith /DSS intermediates & offline CRL/OCSP revocation ---

func buildAuditOCSPResponse(t *testing.T, cert, issuer, responderCert *x509.Certificate, responderKey *ecdsa.PrivateKey, revoked bool, revTime time.Time) []byte {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)

	hName := sha256.Sum256(issuer.RawSubject)
	var spki struct {
		Alg pkix.AlgorithmIdentifier
		Key asn1.BitString
	}
	if _, err := asn1.Unmarshal(issuer.RawSubjectPublicKeyInfo, &spki); err != nil {
		t.Fatal(err)
	}
	hKey := sha256.Sum256(spki.Key.Bytes)

	var status asn1.RawValue
	if revoked {
		riBytes, err := asn1.Marshal(dssOCSPRevokedInfo{RevocationTime: revTime.UTC()})
		if err != nil {
			t.Fatal(err)
		}
		// Tag [1] IMPLICIT RevokedInfo (replace outer SEQUENCE 0x30 with 0xA1).
		riBytes[0] = 0xA1
		status = asn1.RawValue{FullBytes: riBytes}
	} else {
		// Tag [0] IMPLICIT NULL -> 0x80 0x00.
		status = asn1.RawValue{FullBytes: []byte{0x80, 0x00}}
	}

	respID := asn1.RawValue{
		FullBytes: append(derHeader(0xA1, len(responderCert.RawSubject)), responderCert.RawSubject...),
	}
	tbs := dssOCSPTBSResponseData{
		Version:     0,
		ResponderID: respID,
		ProducedAt:  now,
		Responses: []dssOCSPSingleResponse{{
			CertID: dssOCSPCertID{
				HashAlgorithm:  pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
				IssuerNameHash: hName[:],
				IssuerKeyHash:  hKey[:],
				SerialNumber:   cert.SerialNumber,
			},
			CertStatus: status,
			ThisUpdate: now.Add(-time.Hour),
			NextUpdate: now.Add(24 * time.Hour),
		}},
	}
	tbsBytes, err := asn1.Marshal(tbs)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := responderKey.Sign(rand.Reader, sha256Sum(tbsBytes), crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	var certs []asn1.RawValue
	if !bytes.Equal(responderCert.Raw, issuer.Raw) {
		certs = append(certs, asn1.RawValue{FullBytes: responderCert.Raw})
	}
	basic := dssOCSPBasicResponse{
		TBSResponseData:    asn1.RawValue{FullBytes: tbsBytes},
		SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
		Signature:          asn1.BitString{Bytes: sig, BitLength: len(sig) * 8},
		Certs:              certs,
	}
	basicBytes, err := asn1.Marshal(basic)
	if err != nil {
		t.Fatal(err)
	}
	resp := dssOCSPResponse{
		Status: 0,
		ResponseBytes: dssOCSPResponseBytes{
			ResponseType: oidOCSPBasicResponse,
			Response:     basicBytes,
		},
	}
	der, err := asn1.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func TestAuditPR1_VerifyWith_DSSIntermediatesAndOfflineRevocation(t *testing.T) {
	rootCert, rootKey, interCert, interKey, leafCert, leafKey, _, _ := auditMakePKI(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)
	now := time.Now().UTC().Truncate(time.Second)

	// Sign WITHOUT embedding interCert in CMS: VerifyWith must fail until /DSS supplies interCert.
	_, signedNoInter := signedFixture(t, SignOptions{
		Certificate: leafCert,
		Key:         leafKey,
	})
	rNoInter, err := NewReader(signedNoInter)
	if err != nil {
		t.Fatal(err)
	}
	sigNoInter := rNoInter.Signatures()[0]
	if _, err := sigNoInter.VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Fatal("VerifyWith unexpectedly succeeded without intermediate CA")
	}

	// 1. Supply intermediate via /DSS /Certs -> VerifyWith succeeds.
	uDSSCert := Update(rNoInter)
	if err := uDSSCert.AddDSS(DSSData{Certs: [][]byte{interCert.Raw}}); err != nil {
		t.Fatal(err)
	}
	var withGlobalDSS bytes.Buffer
	if _, err := uDSSCert.WriteTo(&withGlobalDSS); err != nil {
		t.Fatal(err)
	}
	rGlobalDSS, err := NewReader(withGlobalDSS.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if chains, err := rGlobalDSS.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil || len(chains) == 0 {
		t.Fatalf("VerifyWith with /DSS /Certs intermediate failed: %v", err)
	}

	// 2. Supply intermediate ONLY via /DSS /VRI[vriKey] /Cert -> VerifyWith succeeds.
	uVRICert := Update(rNoInter)
	if err := uVRICert.AddDSS(DSSData{
		VRI: map[string]VRIEntry{
			sigNoInter.VRIKey(): {Certs: [][]byte{interCert.Raw}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var withVRIDSS bytes.Buffer
	if _, err := uVRICert.WriteTo(&withVRIDSS); err != nil {
		t.Fatal(err)
	}
	rVRIDSS, err := NewReader(withVRIDSS.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rVRIDSS.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("VerifyWith with /DSS /VRI intermediate failed: %v", err)
	}

	// 3. Revoke leaf cert via CA-signed CRL in /DSS -> VerifyWith must reject at now, accept before revocation.
	revTime := now.Add(-10 * time.Minute)
	leafCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(1),
		ThisUpdate: now.Add(-time.Hour),
		NextUpdate: now.Add(24 * time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{
			SerialNumber:   leafCert.SerialNumber,
			RevocationTime: revTime,
		}},
	}, interCert, interKey)
	if err != nil {
		t.Fatal(err)
	}
	uRevCRL := Update(rGlobalDSS)
	if err := uRevCRL.AddDSS(DSSData{CRLs: [][]byte{leafCRL}}); err != nil {
		t.Fatal(err)
	}
	var revokedCRLPDF bytes.Buffer
	if _, err := uRevCRL.WriteTo(&revokedCRLPDF); err != nil {
		t.Fatal(err)
	}
	rRevCRL, err := NewReader(revokedCRLPDF.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rRevCRL.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Fatal("VerifyWith accepted certificate revoked by embedded /DSS CRL")
	}
	// Verification time prior to RevocationTime is still valid.
	if _, err := rRevCRL.Signatures()[0].VerifyWith(x509.VerifyOptions{
		Roots:       roots,
		CurrentTime: revTime.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("VerifyWith rejected certificate prior to CRL revocation time: %v", err)
	}

	// 4. Revoke intermediate CA via root-signed CRL -> VerifyWith must reject.
	interCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(2),
		ThisUpdate: now.Add(-time.Hour),
		NextUpdate: now.Add(24 * time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{
			SerialNumber:   interCert.SerialNumber,
			RevocationTime: revTime,
		}},
	}, rootCert, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	uInterRev := Update(rGlobalDSS)
	if err := uInterRev.AddDSS(DSSData{CRLs: [][]byte{interCRL}}); err != nil {
		t.Fatal(err)
	}
	var interRevPDF bytes.Buffer
	if _, err := uInterRev.WriteTo(&interRevPDF); err != nil {
		t.Fatal(err)
	}
	rInterRev, _ := NewReader(interRevPDF.Bytes())
	if _, err := rInterRev.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Fatal("VerifyWith accepted signature whose intermediate CA is revoked in /DSS CRL")
	}

	// 5. Revoke leaf cert via delegated RFC 6960 OCSP response in /DSS /VRI -> VerifyWith must reject.
	ocspKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ocspCert := auditMakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(700),
		Subject:      pkix.Name{CommonName: "Delegated OCSP Responder"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageOCSPSigning},
	}, interCert, &ocspKey.PublicKey, interKey)

	revokedOCSP := buildAuditOCSPResponse(t, leafCert, interCert, ocspCert, ocspKey, true, revTime)
	uRevOCSP := Update(rGlobalDSS)
	if err := uRevOCSP.AddDSS(DSSData{
		VRI: map[string]VRIEntry{
			rGlobalDSS.Signatures()[0].VRIKey(): {OCSPs: [][]byte{revokedOCSP}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var revOCSPPDF bytes.Buffer
	if _, err := uRevOCSP.WriteTo(&revOCSPPDF); err != nil {
		t.Fatal(err)
	}
	rRevOCSP, _ := NewReader(revOCSPPDF.Bytes())
	if _, err := rRevOCSP.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Fatal("VerifyWith accepted certificate revoked by embedded /DSS /VRI OCSP response")
	}

	// 6. Direct CA-signed OCSP revocation response in /DSS /OCSPs -> VerifyWith must reject.
	directRevOCSP := buildAuditOCSPResponse(t, leafCert, interCert, interCert, interKey, true, revTime)
	uDirectOCSP := Update(rGlobalDSS)
	if err := uDirectOCSP.AddDSS(DSSData{OCSPs: [][]byte{directRevOCSP}}); err != nil {
		t.Fatal(err)
	}
	var directOCSPPDF bytes.Buffer
	if _, err := uDirectOCSP.WriteTo(&directOCSPPDF); err != nil {
		t.Fatal(err)
	}
	rDirectOCSP, _ := NewReader(directOCSPPDF.Bytes())
	if _, err := rDirectOCSP.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Fatal("VerifyWith accepted certificate revoked by issuer-signed OCSP response")
	}

	// 7. Good OCSP response & forged OCSP response from rogue key must not reject valid cert.
	goodOCSP := buildAuditOCSPResponse(t, leafCert, interCert, ocspCert, ocspKey, false, time.Time{})
	rogueKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rogueCert := auditMakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(701),
		Subject:      pkix.Name{CommonName: "Rogue OCSP"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageOCSPSigning},
	}, rootCert, &rogueKey.PublicKey, rootKey) // signed by root, NOT interCert
	forgedRevOCSP := buildAuditOCSPResponse(t, leafCert, interCert, rogueCert, rogueKey, true, revTime)
	uGoodOCSP := Update(rGlobalDSS)
	if err := uGoodOCSP.AddDSS(DSSData{OCSPs: [][]byte{goodOCSP, forgedRevOCSP}}); err != nil {
		t.Fatal(err)
	}
	var goodOCSPPDF bytes.Buffer
	if _, err := uGoodOCSP.WriteTo(&goodOCSPPDF); err != nil {
		t.Fatal(err)
	}
	rGoodOCSP, _ := NewReader(goodOCSPPDF.Bytes())
	if _, err := rGoodOCSP.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("VerifyWith rejected valid cert with good + forged-revoked OCSP: %v", err)
	}
}

// --- Finding [232]: Verify() and VerifyWith() dispatch ETSI.RFC3161 ---

func TestAuditPR1_DocTimestampVerifyAndVerifyWith(t *testing.T) {
	rootCert, _, interCert, interKey, _, _, tsaCert, tsaKey := auditMakePKI(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)
	now := time.Now().UTC().Truncate(time.Second)

	const brPlaceholder = "[0          0          0          0         ]"
	reserve := strings.Repeat("0", 16384)
	pdf := buildCraftedPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [5 0 R] /SigFlags 3 >> >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Annots [5 0 R] >>",
		4: "<< /Length 14 >>\nstream\n% doc ts body\nendstream",
		5: "<< /Type /Annot /Subtype /Widget /FT /Sig /T (DocTS1) /Rect [0 0 0 0] /V 6 0 R >>",
		6: fmt.Sprintf("<< /Type /DocTimeStamp /Filter /Adobe.PPKLite /SubFilter /ETSI.RFC3161 /ByteRange %s /Contents <%s> >>", brPlaceholder, reserve),
	}, 1)

	open := bytes.Index(pdf, []byte("/Contents <")) + len("/Contents ")
	closeEnd := bytes.IndexByte(pdf[open+1:], '>') + open + 2
	brOff := bytes.Index(pdf, []byte(brPlaceholder))
	copy(pdf[brOff:], fmt.Sprintf("[%-10d %-10d %-10d %-10d]", 0, open, closeEnd, len(pdf)-closeEnd))

	var covered bytes.Buffer
	covered.Write(pdf[:open])
	covered.Write(pdf[closeEnd:])
	tok, err := BuildTimestampToken(LocalTimestampOptions{
		Certificate: tsaCert,
		Key:         tsaKey,
		Chain:       []*x509.Certificate{interCert},
		GenTime:     now,
	}, covered.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	pdf = patchSignedContents(t, pdf, tok)

	r, err := NewReader(pdf)
	if err != nil {
		t.Fatal(err)
	}
	sigs := r.Signatures()
	if len(sigs) != 1 || sigs[0].SubFilter != "ETSI.RFC3161" {
		t.Fatalf("unexpected signatures: %+v", sigs)
	}
	if err := sigs[0].Verify(); err != nil {
		t.Fatalf("Verify() rejected valid ETSI.RFC3161 document timestamp: %v", err)
	}
	chains, err := sigs[0].VerifyWith(x509.VerifyOptions{Roots: roots})
	if err != nil || len(chains) == 0 {
		t.Fatalf("VerifyWith() rejected valid ETSI.RFC3161 document timestamp: %v", err)
	}

	// Tamper a covered byte: both Verify and VerifyWith must fail.
	tampered := append([]byte(nil), pdf...)
	idx := bytes.Index(tampered, []byte("doc ts body"))
	tampered[idx] = 'X'
	rBad, _ := NewReader(tampered)
	if err := rBad.Signatures()[0].Verify(); err == nil {
		t.Fatal("Verify() accepted tampered ETSI.RFC3161 document timestamp")
	}

	// Revoke TSA cert via /DSS CRL: VerifyWith must fail.
	tsaCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(1),
		ThisUpdate: now.Add(-time.Hour),
		NextUpdate: now.Add(24 * time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{
			SerialNumber:   tsaCert.SerialNumber,
			RevocationTime: now.Add(-5 * time.Minute),
		}},
	}, interCert, interKey)
	if err != nil {
		t.Fatal(err)
	}
	u := Update(r)
	if err := u.AddDSS(DSSData{CRLs: [][]byte{tsaCRL}}); err != nil {
		t.Fatal(err)
	}
	var revTS bytes.Buffer
	if _, err := u.WriteTo(&revTS); err != nil {
		t.Fatal(err)
	}
	rRev, _ := NewReader(revTS.Bytes())
	if _, err := rRev.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Fatal("VerifyWith() accepted ETSI.RFC3161 document timestamp with revoked TSA cert")
	}
}

// --- Finding [233]: Leaf KeyUsage enforcement ---

func TestAuditPR1_LeafKeyUsageEnforcement(t *testing.T) {
	rootCert, _, interCert, interKey, leafCert, leafKey, _, _ := auditMakePKI(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)
	now := time.Now().UTC().Truncate(time.Second)

	makeLeaf := func(cn string, ku x509.KeyUsage, isCA bool, ekus []x509.ExtKeyUsage) (*x509.Certificate, *ecdsa.PrivateKey) {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(800 + int64(len(cn))),
			Subject:               pkix.Name{CommonName: cn},
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(24 * time.Hour),
			KeyUsage:              ku,
			IsCA:                  isCA,
			BasicConstraintsValid: isCA,
			ExtKeyUsage:           ekus,
		}
		return auditMakeCert(t, tmpl, interCert, &k.PublicKey, interKey), k
	}

	for _, tc := range []struct {
		name    string
		ku      x509.KeyUsage
		isCA    bool
		wantErr bool
	}{
		{"KeyEnciphermentOnly", x509.KeyUsageKeyEncipherment, false, true},
		{"CertSignOnlyCA", x509.KeyUsageCertSign, true, true},
		{"DataEnciphermentOnly", x509.KeyUsageDataEncipherment, false, true},
		{"ContentCommitmentAllowed", x509.KeyUsageContentCommitment, false, false},
		{"NoKeyUsageExtensionAllowed", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, k := makeLeaf(tc.name, tc.ku, tc.isCA, nil)
			_, out := signedFixture(t, SignOptions{
				Certificate: c,
				Key:         k,
				Chain:       []*x509.Certificate{interCert},
			})
			r, err := NewReader(out)
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots})
			if tc.wantErr && err == nil {
				t.Fatalf("VerifyWith accepted certificate with disallowed KeyUsage (%s)", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("VerifyWith rejected valid certificate (%s): %v", tc.name, err)
			}
		})
	}

	// TSA cert with KeyEncipherment-only (despite having ExtKeyUsageTimeStamping) must fail VerifyTimestampWith.
	badTSACert, badTSAKey := makeLeaf("EncOnlyTSA", x509.KeyUsageKeyEncipherment, false, []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping})
	_, out := signedFixture(t, SignOptions{
		Certificate:   leafCert,
		Key:           leafKey,
		Chain:         []*x509.Certificate{interCert},
		ReservedBytes: 16384,
		TimestampFunc: func(sig []byte) ([]byte, error) {
			return BuildTimestampToken(LocalTimestampOptions{
				Certificate: badTSACert,
				Key:         badTSAKey,
				Chain:       []*x509.Certificate{interCert},
				GenTime:     now,
			}, sig)
		},
	})
	r, _ := NewReader(out)
	if _, err := r.Signatures()[0].VerifyTimestampWith(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Fatal("VerifyTimestampWith accepted TSA cert with KeyEncipherment-only KeyUsage")
	}
}

// --- Finding [235]: verifyCMS structural checks ---

func TestAuditPR1_VerifyCMS_StructuralChecks(t *testing.T) {
	cert, key := testECDSASigner(t, "CMS Struct Signer")
	_, baseSigned := signedFixture(t, SignOptions{Certificate: cert, Key: key})
	r0, _ := NewReader(baseSigned)
	br := r0.Signatures()[0].ByteRange
	h := sha256.New()
	h.Write(baseSigned[br[0] : br[0]+br[1]])
	h.Write(baseSigned[br[2] : br[2]+br[3]])
	fileDigest := h.Sum(nil)

	mkSet := func(vals ...any) asn1.RawValue {
		var body []byte
		for _, v := range vals {
			b, err := asn1.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			body = append(body, b...)
		}
		return asn1.RawValue{FullBytes: append(derHeader(0x31, len(body)), body...)}
	}

	buildCustomCMS := func(eContentType asn1.ObjectIdentifier, attrs []attribute, extraSI bool) []byte {
		var enc [][]byte
		for _, a := range attrs {
			b, err := asn1.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			enc = append(enc, b)
		}
		signedForm := derSet(0x31, enc)
		carriedForm := derSet(0xA0, enc)
		sig, err := key.Sign(rand.Reader, sha256Sum(signedForm), crypto.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		sid, _ := asn1.Marshal(issuerAndSerial{
			Issuer:       asn1.RawValue{FullBytes: cert.RawIssuer},
			SerialNumber: cert.SerialNumber,
		})
		digestAlg := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		si := signerInfo{
			Version:            1,
			SID:                asn1.RawValue{FullBytes: sid},
			DigestAlgorithm:    digestAlg,
			SignedAttrs:        asn1.RawValue{FullBytes: carriedForm},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
			Signature:          sig,
		}
		sis := []signerInfo{si}
		if extraSI {
			sis = append(sis, si)
		}
		sd := signedData{
			Version:          1,
			DigestAlgorithms: []pkix.AlgorithmIdentifier{digestAlg},
			EncapContentInfo: encapContentInfo{EContentType: eContentType},
			Certificates: asn1.RawValue{
				Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true,
				Bytes:     cert.Raw,
				FullBytes: append(derHeader(0xA0, len(cert.Raw)), cert.Raw...),
			},
			SignerInfos: sis,
		}
		sdBytes, _ := asn1.Marshal(sd)
		ciBytes, _ := asn1.Marshal(contentInfo{
			ContentType: oidSignedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
		})
		return ciBytes
	}

	customOID := asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 1, 99}

	// Positive control.
	goodBlob := buildCustomCMS(oidData, []attribute{
		{Type: oidContentType, Values: mkSet(oidData)},
		{Type: oidMessageDigest, Values: mkSet(fileDigest)},
	}, false)
	rGood, _ := NewReader(patchSignedContents(t, baseSigned, goodBlob))
	if err := rGood.Signatures()[0].Verify(); err != nil {
		t.Fatalf("positive control failed: %v", err)
	}

	for _, tc := range []struct {
		name string
		blob []byte
	}{
		{
			name: "NonOidDataEContentType",
			blob: buildCustomCMS(customOID, []attribute{
				{Type: oidContentType, Values: mkSet(customOID)},
				{Type: oidMessageDigest, Values: mkSet(fileDigest)},
			}, false),
		},
		{
			name: "OmittedContentTypeAttr",
			blob: buildCustomCMS(oidData, []attribute{
				{Type: oidMessageDigest, Values: mkSet(fileDigest)},
			}, false),
		},
		{
			name: "MultiValuedMessageDigestSet",
			blob: buildCustomCMS(oidData, []attribute{
				{Type: oidContentType, Values: mkSet(oidData)},
				{Type: oidMessageDigest, Values: mkSet(fileDigest, make([]byte, 32))},
			}, false),
		},
		{
			name: "MultiValuedContentTypeSet",
			blob: buildCustomCMS(oidData, []attribute{
				{Type: oidContentType, Values: mkSet(oidData, customOID)},
				{Type: oidMessageDigest, Values: mkSet(fileDigest)},
			}, false),
		},
		{
			name: "ExtraSignerInfo",
			blob: buildCustomCMS(oidData, []attribute{
				{Type: oidContentType, Values: mkSet(oidData)},
				{Type: oidMessageDigest, Values: mkSet(fileDigest)},
			}, true),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rBad, err := NewReader(patchSignedContents(t, baseSigned, tc.blob))
			if err != nil {
				t.Fatal(err)
			}
			if err := rBad.Signatures()[0].Verify(); err == nil {
				t.Fatalf("Verify() accepted invalid CMS (%s)", tc.name)
			}
		})
	}
}

// --- Finding [236]: RSA-PSS parameter validation & Finding [216] RSA-PSS crypto fail ---

// signPSSZeroSalt computes a genuine RFC 8017 EMSA-PSS signature with salt length 0
// (since Go's crypto/rsa interprets SaltLength: 0 as PSSSaltLengthAuto).
func signPSSZeroSalt(t *testing.T, key *rsa.PrivateKey, h crypto.Hash, digest []byte) []byte {
	t.Helper()
	emBits := key.N.BitLen() - 1
	emLen := (emBits + 7) / 8
	hLen := h.Size()

	// M' = 0x00*8 || mHash || salt(empty)
	hh := h.New()
	hh.Write(make([]byte, 8))
	hh.Write(digest)
	hPrime := hh.Sum(nil)

	dbLen := emLen - hLen - 1
	db := make([]byte, dbLen)
	db[dbLen-1] = 0x01
	mgf1XOR(db, h.New(), hPrime)
	db[0] &= 0xff >> uint(8*emLen-emBits)

	em := make([]byte, 0, emLen)
	em = append(em, db...)
	em = append(em, hPrime...)
	em = append(em, 0xbc)

	m := new(big.Int).SetBytes(em)
	s := new(big.Int).Exp(m, key.D, key.N)
	out := make([]byte, key.Size())
	s.FillBytes(out)
	return out
}

func TestAuditPR1_RSAPSS_ParamValidation(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256Sum([]byte("rsa-pss-test-message"))
	sig32, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest, &rsa.PSSOptions{SaltLength: 32, Hash: crypto.SHA256})
	if err != nil {
		t.Fatal(err)
	}
	sig20, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest, &rsa.PSSOptions{SaltLength: 20, Hash: crypto.SHA256})
	if err != nil {
		t.Fatal(err)
	}
	sig0 := signPSSZeroSalt(t, key, crypto.SHA256, digest)

	sha256Alg := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
	sha256AlgBytes, _ := asn1.Marshal(sha256Alg)
	sha1AlgBytes, _ := asn1.Marshal(pkix.AlgorithmIdentifier{Algorithm: oidSHA1, Parameters: asn1.NullRawValue})

	mgf1SHA256 := pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: sha256AlgBytes}}
	mgf1SHA1 := pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: sha1AlgBytes}}
	bogusMGF := pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 3, 4, 5}, Parameters: asn1.RawValue{FullBytes: sha256AlgBytes}}

	// Build raw RSASSA-PSS-params DER directly so we can explicitly encode SaltLength=0,
	// negative SaltLength, non-1 TrailerField, omitted MGF1, etc.
	buildPSSParamDER := func(hashAlg *pkix.AlgorithmIdentifier, mgfAlg *pkix.AlgorithmIdentifier, salt *int, trailer *int) asn1.RawValue {
		var body []byte
		if hashAlg != nil {
			b, _ := asn1.Marshal(*hashAlg)
			body = append(body, append(derHeader(0xA0, len(b)), b...)...)
		}
		if mgfAlg != nil {
			b, _ := asn1.Marshal(*mgfAlg)
			body = append(body, append(derHeader(0xA1, len(b)), b...)...)
		}
		if salt != nil {
			b, _ := asn1.Marshal(*salt)
			body = append(body, append(derHeader(0xA2, len(b)), b...)...)
		}
		if trailer != nil {
			b, _ := asn1.Marshal(*trailer)
			body = append(body, append(derHeader(0xA3, len(b)), b...)...)
		}
		return asn1.RawValue{FullBytes: append(derHeader(0x30, len(body)), body...)}
	}

	intPtr := func(v int) *int { return &v }
	makeAlg := func(params asn1.RawValue) pkix.AlgorithmIdentifier {
		return pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: params}
	}

	// Valid SHA-256 + MGF1-SHA256 + SaltLength=32 -> passes.
	if err := verifyCMSSignature(&key.PublicKey, makeAlg(buildPSSParamDER(&sha256Alg, &mgf1SHA256, intPtr(32), nil)), crypto.SHA256, digest, nil, sig32); err != nil {
		t.Fatalf("valid RSA-PSS (salt=32) failed: %v", err)
	}
	// Valid explicit SaltLength=0 with genuine 0-salt signature -> passes.
	if err := verifyCMSSignature(&key.PublicKey, makeAlg(buildPSSParamDER(&sha256Alg, &mgf1SHA256, intPtr(0), nil)), crypto.SHA256, digest, nil, sig0); err != nil {
		t.Fatalf("valid RSA-PSS (explicit salt=0) failed: %v", err)
	}
	// Explicit SaltLength=0 with 20-byte salt signature -> MUST fail!
	if err := verifyCMSSignature(&key.PublicKey, makeAlg(buildPSSParamDER(&sha256Alg, &mgf1SHA256, intPtr(0), nil)), crypto.SHA256, digest, nil, sig20); err == nil {
		t.Fatal("RSA-PSS accepted 20-byte salt signature when SaltLength was explicitly 0")
	}
	// Omitted SaltLength (default 20) with 0-byte salt signature -> MUST fail!
	if err := verifyCMSSignature(&key.PublicKey, makeAlg(buildPSSParamDER(&sha256Alg, &mgf1SHA256, nil, nil)), crypto.SHA256, digest, nil, sig0); err == nil {
		t.Fatal("RSA-PSS accepted 0-byte salt signature when SaltLength defaulted to 20")
	}
	// Negative SaltLength -> MUST fail!
	if err := verifyCMSSignature(&key.PublicKey, makeAlg(buildPSSParamDER(&sha256Alg, &mgf1SHA256, intPtr(-1), nil)), crypto.SHA256, digest, nil, sig20); err == nil {
		t.Fatal("RSA-PSS accepted negative SaltLength")
	}
	// TrailerField != 1 -> MUST fail!
	for _, tf := range []int{0, 2} {
		if err := verifyCMSSignature(&key.PublicKey, makeAlg(buildPSSParamDER(&sha256Alg, &mgf1SHA256, intPtr(32), intPtr(tf))), crypto.SHA256, digest, nil, sig32); err == nil {
			t.Fatalf("RSA-PSS accepted TrailerField=%d", tf)
		}
	}
	// Bogus MaskGenAlgorithm OID -> MUST fail!
	if err := verifyCMSSignature(&key.PublicKey, makeAlg(buildPSSParamDER(&sha256Alg, &bogusMGF, intPtr(32), nil)), crypto.SHA256, digest, nil, sig32); err == nil {
		t.Fatal("RSA-PSS accepted bogus MaskGenAlgorithm OID")
	}
	// Mismatched MGF1 hash (SHA-256 hash with MGF1-SHA1) -> MUST fail!
	if err := verifyCMSSignature(&key.PublicKey, makeAlg(buildPSSParamDER(&sha256Alg, &mgf1SHA1, intPtr(32), nil)), crypto.SHA256, digest, nil, sig32); err == nil {
		t.Fatal("RSA-PSS accepted mismatched MGF1 hash (SHA-1 vs SHA-256)")
	}
	// Omitted MGF1 with SHA-256 hash (defaults to MGF1-SHA1 != SHA-256) -> MUST fail!
	if err := verifyCMSSignature(&key.PublicKey, makeAlg(buildPSSParamDER(&sha256Alg, nil, intPtr(32), nil)), crypto.SHA256, digest, nil, sig32); err == nil {
		t.Fatal("RSA-PSS accepted omitted MaskGenAlgorithm (defaults to SHA-1) with SHA-256 hash")
	}
}

// --- Finding [238]: CoversWholeFile bounds/overflow & non-integer ByteRange ---

func TestAuditPR1_ByteRangeNonIntAndCoversWholeFileBounds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		brLiteral string
		wantNilBR bool
	}{
		{"OutOfBoundsLength", "[0 10 50 99999999]", false},
		{"Int64OverflowLength", fmt.Sprintf("[0 10 50 %d]", int64(math.MaxInt64)), false},
		{"ExtraNameElement", "[0 10 20 30 /Evil]", true},
		{"FloatElement", "[0 10.5 20 30]", true},
		{"StringElement", "[0 (10) 20 30]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pdf := buildCraftedPDF(map[int]string{
				1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [5 0 R] /SigFlags 3 >> >>",
				2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
				3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Annots [5 0 R] >>",
				4: "<< /Length 0 >>\nstream\n\nendstream",
				5: "<< /Type /Annot /Subtype /Widget /FT /Sig /T (BadBR) /Rect [0 0 0 0] /V 6 0 R >>",
				6: fmt.Sprintf("<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange %s /Contents <AABB> >>", tc.brLiteral),
			}, 1)
			r, err := NewReader(pdf)
			if err != nil {
				t.Fatal(err)
			}
			sigs := r.Signatures()
			if len(sigs) != 1 {
				t.Fatalf("got %d sigs, want 1", len(sigs))
			}
			if sigs[0].CoversWholeFile {
				t.Fatalf("CoversWholeFile = true for %s, want false", tc.name)
			}
			if tc.wantNilBR && len(sigs[0].ByteRange) != 0 {
				t.Fatalf("ByteRange = %v for %s, want empty", sigs[0].ByteRange, tc.name)
			}
			if err := sigs[0].Verify(); err == nil {
				t.Fatalf("Verify() accepted %s", tc.name)
			}
		})
	}
}

// --- Finding [216]: Cryptographic verification failures & non-hex ByteRange gap ---

func TestAuditPR1_CryptoVerifyFailureAllAlgorithms(t *testing.T) {
	rsaCert, rsaKey := testSigner(t, "RSA Flip")
	ecCert, ecKey := testECDSASigner(t, "ECDSA Flip")
	edCert, edKey := testEd25519Signer(t, "Ed25519 Flip")

	// Helper that flips a byte ONLY inside SignerInfo.Signature while keeping
	// valid CMS DER and valid SignedAttrs messageDigest.
	flipSignerInfoSignature := func(signed []byte) []byte {
		r, err := NewReader(signed)
		if err != nil {
			t.Fatal(err)
		}
		sd, err := parseCMSSignedData(r.Signatures()[0].blob)
		if err != nil {
			t.Fatal(err)
		}
		sig := append([]byte(nil), sd.SignerInfos[0].Signature...)
		sig[len(sig)/2] ^= 0xFF
		sd.SignerInfos[0].Signature = sig

		sdBytes, err := asn1.Marshal(*sd)
		if err != nil {
			t.Fatal(err)
		}
		ciBytes, err := asn1.Marshal(contentInfo{
			ContentType: oidSignedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return patchSignedContents(t, signed, ciBytes)
	}

	for _, tc := range []struct {
		name    string
		cert    *x509.Certificate
		key     crypto.Signer
		wantSub string
	}{
		{"RSA_PKCS1v15", rsaCert, rsaKey, "RSA signature verification failed"},
		{"ECDSA", ecCert, ecKey, "ECDSA signature verification failed"},
		{"Ed25519", edCert, edKey, "Ed25519 signature verification failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, signed := signedFixture(t, SignOptions{Certificate: tc.cert, Key: tc.key})
			flipped := flipSignerInfoSignature(signed)
			r, err := NewReader(flipped)
			if err != nil {
				t.Fatal(err)
			}
			err = r.Signatures()[0].Verify()
			if err == nil {
				t.Fatalf("Verify() accepted flipped %s SignerInfo.Signature", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Verify() error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}

	// RSA-PSS end-to-end valid + flipped SignerInfo.Signature test.
	t.Run("RSA_PSS", func(t *testing.T) {
		rsaPriv := rsaKey.(*rsa.PrivateKey)
		_, baseSigned := signedFixture(t, SignOptions{Certificate: rsaCert, Key: rsaKey})
		r0, _ := NewReader(baseSigned)
		br := r0.Signatures()[0].ByteRange
		h := sha256.New()
		h.Write(baseSigned[br[0] : br[0]+br[1]])
		h.Write(baseSigned[br[2] : br[2]+br[3]])
		fileDigest := h.Sum(nil)

		signedForm, carriedForm, err := buildSignedAttributes(fileDigest, time.Now().UTC(), rsaCert, false)
		if err != nil {
			t.Fatal(err)
		}
		pssSig, err := rsa.SignPSS(rand.Reader, rsaPriv, crypto.SHA256, sha256Sum(signedForm), &rsa.PSSOptions{
			SaltLength: 32,
			Hash:       crypto.SHA256,
		})
		if err != nil {
			t.Fatal(err)
		}
		sha256Alg := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		sha256AlgBytes, _ := asn1.Marshal(sha256Alg)
		pssParamsBytes, err := asn1.Marshal(rsassaPSSParams{
			HashAlgorithm: sha256Alg,
			MaskGenAlgorithm: pkix.AlgorithmIdentifier{
				Algorithm:  oidMGF1,
				Parameters: asn1.RawValue{FullBytes: sha256AlgBytes},
			},
			SaltLength:   32,
			TrailerField: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		sid, _ := asn1.Marshal(issuerAndSerial{
			Issuer:       asn1.RawValue{FullBytes: rsaCert.RawIssuer},
			SerialNumber: rsaCert.SerialNumber,
		})
		sd := signedData{
			Version:          1,
			DigestAlgorithms: []pkix.AlgorithmIdentifier{sha256Alg},
			EncapContentInfo: encapContentInfo{EContentType: oidData},
			Certificates: asn1.RawValue{
				Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true,
				Bytes:     rsaCert.Raw,
				FullBytes: append(derHeader(0xA0, len(rsaCert.Raw)), rsaCert.Raw...),
			},
			SignerInfos: []signerInfo{{
				Version:         1,
				SID:             asn1.RawValue{FullBytes: sid},
				DigestAlgorithm: sha256Alg,
				SignedAttrs:     asn1.RawValue{FullBytes: carriedForm},
				SignatureAlgorithm: pkix.AlgorithmIdentifier{
					Algorithm:  oidRSASSAPSS,
					Parameters: asn1.RawValue{FullBytes: pssParamsBytes},
				},
				Signature: pssSig,
			}},
		}
		sdBytes, _ := asn1.Marshal(sd)
		ciBytes, _ := asn1.Marshal(contentInfo{
			ContentType: oidSignedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
		})
		pssPDF := patchSignedContents(t, baseSigned, ciBytes)

		rValid, _ := NewReader(pssPDF)
		if err := rValid.Signatures()[0].Verify(); err != nil {
			t.Fatalf("valid RSA-PSS PDF failed Verify(): %v", err)
		}
		flipped := flipSignerInfoSignature(pssPDF)
		rBad, _ := NewReader(flipped)
		err = rBad.Signatures()[0].Verify()
		if err == nil || !strings.Contains(err.Error(), "RSA-PSS signature verification failed") {
			t.Fatalf("flipped RSA-PSS Verify() = %v, want RSA-PSS signature verification failed", err)
		}
	})
}

func TestAuditPR1_ValidateByteRangeNonHexAndWhitespace(t *testing.T) {
	if err := validateByteRange([]byte("0123456789<ABZZ>end"), []int{0, 10, 16, 3}); err == nil || !strings.Contains(err.Error(), "non-hexadecimal") {
		t.Fatalf("validateByteRange non-hex error = %v, want non-hexadecimal error", err)
	}
	if err := validateByteRange([]byte("0123456789 <ABCD>end"), []int{0, 10, 17, 3}); err == nil {
		t.Fatal("validateByteRange accepted leading whitespace outside angle brackets")
	}
	if err := validateByteRange([]byte("0123456789<ABCD> end"), []int{0, 10, 17, 3}); err == nil {
		t.Fatal("validateByteRange accepted trailing whitespace outside angle brackets")
	}
	if err := validateByteRange([]byte("0123456789<ABCD>end"), []int{0, 10, 16, 3}); err != nil {
		t.Fatalf("validateByteRange rejected valid hex gap: %v", err)
	}
}
