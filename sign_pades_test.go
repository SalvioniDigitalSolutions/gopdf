package gopdf

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func makeLocalSignerAndTSA(t *testing.T) (
	rootCert *x509.Certificate,
	signerCert *x509.Certificate, signerKey *rsa.PrivateKey,
	tsaCert *x509.Certificate, tsaKey *ecdsa.PrivateKey,
) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)

	rootKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Local Offline Root CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	rootCert, err = x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatal(err)
	}

	signerKey, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signerTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "Local Document Signer"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}
	signerDER, err := x509.CreateCertificate(rand.Reader, signerTmpl, rootCert, &signerKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	signerCert, err = x509.ParseCertificate(signerDER)
	if err != nil {
		t.Fatal(err)
	}

	tsaKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tsaTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "Local Offline TSA"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
	}
	tsaDER, err := x509.CreateCertificate(rand.Reader, tsaTmpl, rootCert, &tsaKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	tsaCert, err = x509.ParseCertificate(tsaDER)
	if err != nil {
		t.Fatal(err)
	}
	return rootCert, signerCert, signerKey, tsaCert, tsaKey
}

func TestPAdESCertifyTimestampAndDSSOffline(t *testing.T) {
	rootCert, signerCert, signerKey, tsaCert, tsaKey := makeLocalSignerAndTSA(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "PAdES LTV Local Offline Test")
	base := docBytes(t, doc)

	// 1. Apply certifying PAdES signature (DocMDP P=2) with an offline RFC 3161 timestamp.
	r0 := NewReaderOrFail(t, base)
	u1 := Update(r0)
	tsTime := time.Now().UTC().Truncate(time.Second)
	if err := u1.Sign(SignOptions{
		Certificate:        signerCert,
		Key:                signerKey,
		Chain:              []*x509.Certificate{rootCert},
		Name:               "Local Document Signer",
		Reason:             "Certify contract",
		CertifyPermissions: 2,
		PAdES:              true,
		ReservedBytes:      16384,
		TimestampFunc: func(signature []byte) ([]byte, error) {
			return BuildTimestampToken(LocalTimestampOptions{
				Certificate: tsaCert,
				Key:         tsaKey,
				GenTime:     tsTime,
			}, signature)
		},
	}); err != nil {
		t.Fatalf("Sign PAdES+DocMDP+Timestamp: %v", err)
	}
	var signed1 bytes.Buffer
	if _, err := u1.WriteTo(&signed1); err != nil {
		t.Fatalf("WriteTo signed1: %v", err)
	}

	r1 := NewReaderOrFail(t, signed1.Bytes())
	sigs1 := r1.Signatures()
	if len(sigs1) != 1 {
		t.Fatalf("expected 1 signature, got %d", len(sigs1))
	}
	s := sigs1[0]
	if !s.Certified || s.Permissions != 2 {
		t.Errorf("Certified=%v Permissions=%d, want true/2", s.Certified, s.Permissions)
	}
	if s.SubFilter != "ETSI.CAdES.detached" {
		t.Errorf("SubFilter = %q, want ETSI.CAdES.detached", s.SubFilter)
	}
	if err := s.Verify(); err != nil {
		t.Fatalf("Signature.Verify: %v", err)
	}
	if _, err := s.VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("Signature.VerifyWith: %v", err)
	}
	if s.Timestamp == nil {
		t.Fatal("expected parsed RFC 3161 TimestampInfo")
	}
	if !s.Timestamp.GenTime.Equal(tsTime) {
		t.Errorf("Timestamp.GenTime = %v, want %v", s.Timestamp.GenTime, tsTime)
	}
	if err := s.VerifyTimestamp(); err != nil {
		t.Fatalf("VerifyTimestamp: %v", err)
	}
	if _, err := s.VerifyTimestampWith(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("VerifyTimestampWith: %v", err)
	}
	if _, err := s.VerifyTimestampWith(x509.VerifyOptions{}); err == nil {
		t.Error("VerifyTimestampWith accepted nil Roots")
	}
	if sysPool, err := x509.SystemCertPool(); err == nil && isSystemCertPool(sysPool) {
		if _, err := s.VerifyTimestampWith(x509.VerifyOptions{Roots: sysPool}); err == nil {
			t.Error("VerifyTimestampWith accepted OS-backed SystemCertPool")
		}
	}

	// Tampering with Timestamp.Raw must cause VerifyTimestamp to fail.
	tampered := s
	badTS := *s.Timestamp
	badTS.Raw = append([]byte(nil), s.Timestamp.Raw...)
	badTS.Raw[len(badTS.Raw)-3] ^= 0xFF
	tampered.Timestamp = &badTS
	if err := tampered.VerifyTimestamp(); err == nil {
		t.Error("expected tampered timestamp verification to fail")
	}

	// Verify catalog /Perms /DocMDP was written.
	if perms, ok := r1.resolve(r1.Catalog()["Perms"]).(Dict); !ok || perms["DocMDP"] == nil {
		t.Errorf("catalog missing /Perms /DocMDP: %+v", r1.Catalog()["Perms"])
	}

	// 2. Append /DSS (Document Security Store) for PAdES-LTV in an incremental update.
	vriKey := s.VRIKey()
	if len(vriKey) != 40 {
		t.Fatalf("VRIKey = %q, want 40-char uppercase SHA-1 hex", vriKey)
	}
	fakeCRL := []byte("LOCAL-OFFLINE-CRL-DER-PLACEHOLDER")
	fakeOCSP := []byte("LOCAL-OFFLINE-OCSP-DER-PLACEHOLDER")
	u2 := Update(r1)
	if err := u2.AddDSS(DSSData{
		Certs: [][]byte{signerCert.Raw, tsaCert.Raw, rootCert.Raw},
		CRLs:  [][]byte{fakeCRL},
		OCSPs: [][]byte{fakeOCSP},
		VRI: map[string]VRIEntry{
			vriKey: {
				Certs:     [][]byte{signerCert.Raw},
				CRLs:      [][]byte{fakeCRL},
				OCSPs:     [][]byte{fakeOCSP},
				Timestamp: tsTime,
			},
		},
	}); err != nil {
		t.Fatalf("AddDSS: %v", err)
	}
	var ltv bytes.Buffer
	if _, err := u2.WriteTo(&ltv); err != nil {
		t.Fatalf("WriteTo LTV: %v", err)
	}

	r2 := NewReaderOrFail(t, ltv.Bytes())
	// Original signature MUST still verify cryptographically after /DSS update!
	sigs2 := r2.Signatures()
	if len(sigs2) != 1 {
		t.Fatalf("expected 1 signature after DSS, got %d", len(sigs2))
	}
	if err := sigs2[0].Verify(); err != nil {
		t.Fatalf("Signature.Verify after DSS update: %v", err)
	}
	if err := sigs2[0].VerifyTimestamp(); err != nil {
		t.Fatalf("VerifyTimestamp after DSS update: %v", err)
	}
	dss := r2.DSS()
	if dss == nil || len(dss.Certs) != 3 || len(dss.CRLs) != 1 || len(dss.OCSPs) != 1 {
		t.Fatalf("DSS = %+v", dss)
	}
	if !bytes.Equal(dss.CRLs[0], fakeCRL) || !bytes.Equal(dss.OCSPs[0], fakeOCSP) {
		t.Error("DSS CRL/OCSP bytes mismatch")
	}
	vri, ok := dss.VRI[vriKey]
	if !ok || len(vri.Certs) != 1 || len(vri.CRLs) != 1 || len(vri.OCSPs) != 1 || vri.Timestamp.IsZero() {
		t.Fatalf("DSS VRI[%s] = %+v", vriKey, vri)
	}

	// 3. Certifying with P=1 forbids any subsequent signing; certifying on an already-signed doc fails.
	uDenyCert := Update(r1)
	if err := uDenyCert.Sign(SignOptions{
		Certificate:        signerCert,
		Key:                signerKey,
		CertifyPermissions: 2,
	}); err == nil {
		t.Error("expected certifying on already-signed document to fail")
	}

	uLock := Update(r0)
	if err := uLock.Sign(SignOptions{
		Certificate:        signerCert,
		Key:                signerKey,
		CertifyPermissions: 1,
	}); err != nil {
		t.Fatalf("Sign P=1: %v", err)
	}
	var locked bytes.Buffer
	if _, err := uLock.WriteTo(&locked); err != nil {
		t.Fatal(err)
	}
	rLocked := NewReaderOrFail(t, locked.Bytes())
	uAfterLock := Update(rLocked)
	if err := uAfterLock.Sign(SignOptions{Certificate: signerCert, Key: signerKey}); err == nil {
		t.Error("expected signing after DocMDP P=1 certification to be refused")
	}

	// Cross-check the PAdES+Timestamp signature with Poppler pdfsig.
	t.Run("pdfsig", func(t *testing.T) {
		verifyPDFSigBlocks(t, signed1.Bytes(), []string{"Signature1"}, nil, false)
	})
}

// verifyPDFSigBlocks cross-checks signed PDF bytes with Poppler's `pdfsig -nocert`
// per signature block, asserting every named CMS signature reports "Signature is Valid."
// and no signature block reports failure or invalid digest. In CI (`CI != ""`)
// on Linux and macOS, where the workflow installs Poppler, a missing `pdfsig`
// binary fails the subtest rather than silently skipping; the Windows runner
// has no Poppler, so it skips there.
func verifyPDFSigBlocks(t *testing.T, pdfBytes []byte, wantValidFields, wantPresentFields []string, allowUnverifiedDocTS bool) string {
	t.Helper()
	pdfsig, err := exec.LookPath("pdfsig")
	if err != nil {
		if os.Getenv("CI") != "" && runtime.GOOS != "windows" {
			t.Fatalf("pdfsig not found in CI environment: %v", err)
		}
		t.Skip("pdfsig not installed")
	}
	tmp := t.TempDir()
	pdfPath := filepath.Join(tmp, "signed.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	out, cmdErr := exec.Command(pdfsig, "-nocert", pdfPath).CombinedOutput()
	sOut := string(out)
	if !allowUnverifiedDocTS && cmdErr != nil {
		t.Fatalf("pdfsig -nocert failed (%v):\n%s", cmdErr, sOut)
	}
	blocks := strings.Split(sOut, "Signature #")
	fieldBlock := make(map[string]string)
	for _, blk := range blocks[1:] {
		if strings.Contains(blk, "Signature is Invalid") ||
			strings.Contains(blk, "Digest Mismatch") ||
			strings.Contains(blk, "Signature Validation: Failed") {
			t.Errorf("pdfsig reported invalid signature block:\nSignature #%s", blk)
		}
		for _, line := range strings.Split(blk, "\n") {
			if idx := strings.Index(line, "Signature Field Name:"); idx >= 0 {
				name := strings.TrimSpace(line[idx+len("Signature Field Name:"):])
				fieldBlock[name] = blk
			}
		}
	}
	for _, want := range wantValidFields {
		blk, ok := fieldBlock[want]
		if !ok {
			t.Errorf("pdfsig did not report field %q:\n%s", want, sOut)
			continue
		}
		if !strings.Contains(blk, "Signature is Valid.") {
			t.Errorf("pdfsig did not validate field %q:\nSignature #%s", want, blk)
		}
	}
	for _, want := range wantPresentFields {
		if _, ok := fieldBlock[want]; !ok {
			t.Errorf("pdfsig did not report field %q:\n%s", want, sOut)
		}
	}
	return sOut
}
