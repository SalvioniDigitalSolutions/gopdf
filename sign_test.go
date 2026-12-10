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
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// testSigner builds a self-signed certificate and its key.
func testSigner(t *testing.T, commonName string) (*x509.Certificate, crypto.Signer) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(20260806),
		Subject: pkix.Name{
			CommonName:   commonName,
			Organization: []string{"gopdf tests"},
		},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func signedFixture(t *testing.T, opts SignOptions) ([]byte, []byte) {
	t.Helper()
	doc := New()
	doc.Compress = false
	page := doc.AddPage()
	page.SetFont(Helvetica, 12)
	page.Text(60, 80, "This document is signed.")
	src := docBytes(t, doc)

	r, err := NewReader(src)
	if err != nil {
		t.Fatal(err)
	}
	u := Update(r)
	if err := u.Sign(opts); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	return src, buf.Bytes()
}

func TestSignByteRangeCoversEverything(t *testing.T) {
	cert, key := testSigner(t, "Ada Lovelace")
	src, out := signedFixture(t, SignOptions{
		Certificate: cert, Key: key,
		Name: "Ada Lovelace", Reason: "Approval", Location: "London",
	})

	if !bytes.HasPrefix(out, src) {
		t.Fatal("signing did not preserve the original bytes")
	}
	r, err := NewReader(out)
	if err != nil {
		t.Fatal(err)
	}
	sigs := r.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("found %d signatures, want 1", len(sigs))
	}
	s := sigs[0]
	if s.Field != "Signature1" {
		t.Errorf("field = %q", s.Field)
	}
	if s.Name != "Ada Lovelace" || s.Reason != "Approval" || s.Location != "London" {
		t.Errorf("declared details = %+v", s)
	}
	if s.Signer != "Ada Lovelace" {
		t.Errorf("signer from the certificate = %q", s.Signer)
	}
	if !s.CoversWholeFile {
		t.Errorf("byte range %v does not reach the end of the %d-byte file",
			s.ByteRange, len(out))
	}
	if len(s.ByteRange) != 4 {
		t.Fatalf("byte range = %v, want four numbers", s.ByteRange)
	}
	// The two covered spans must meet exactly around the blob, leaving no
	// byte of the file unsigned except the blob itself.
	gapStart := s.ByteRange[0] + s.ByteRange[1]
	gapEnd := s.ByteRange[2]
	if out[gapStart] != '<' || out[gapEnd-1] != '>' {
		t.Errorf("the unsigned gap is not the signature blob: %q...%q",
			out[gapStart], out[gapEnd-1])
	}
	if s.ByteRange[2]+s.ByteRange[3] != len(out) {
		t.Errorf("the second span ends at %d, but the file is %d bytes",
			s.ByteRange[2]+s.ByteRange[3], len(out))
	}
}

// TestSignatureVerifies is the substance of the feature: the signature
// must actually verify against the digest of the bytes it claims to
// cover, using the certificate it embeds.
func TestSignatureVerifies(t *testing.T) {
	cert, key := testSigner(t, "Grace Hopper")
	_, out := signedFixture(t, SignOptions{Certificate: cert, Key: key})

	r, err := NewReader(out)
	if err != nil {
		t.Fatal(err)
	}
	sigs := r.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("found %d signatures, want 1", len(sigs))
	}
	verifySignature(t, out, sigs[0].ByteRange, cert)
}

// verifySignature recomputes the digest over the bytes a signature claims
// to cover and checks the embedded signature against it, independently of
// the code that produced either.
func verifySignature(t *testing.T, out []byte, br []int, cert *x509.Certificate) {
	t.Helper()

	// Recompute the digest over exactly the covered spans.
	digest := sha256.New()
	digest.Write(out[br[0] : br[0]+br[1]])
	digest.Write(out[br[2] : br[2]+br[3]])
	want := digest.Sum(nil)

	blob := signatureBlob(t, out)
	var ci contentInfo
	if _, err := asn1.Unmarshal(blob, &ci); err != nil {
		t.Fatalf("the signature blob is not well-formed CMS: %v", err)
	}
	if !ci.ContentType.Equal(oidSignedData) {
		t.Errorf("content type = %v, want signedData", ci.ContentType)
	}
	var sd signedData
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &sd); err != nil {
		t.Fatalf("SignedData is not well-formed: %v", err)
	}
	if len(sd.SignerInfos) != 1 {
		t.Fatalf("%d signer infos, want 1", len(sd.SignerInfos))
	}
	si := sd.SignerInfos[0]

	// The signature is computed over the attributes tagged as a SET; Go's
	// asn1 needs a SEQUENCE to unmarshal them into a slice, so the two
	// forms differ only in that first tag byte.
	signedForm := append([]byte(nil), si.SignedAttrs.FullBytes...)
	signedForm[0] = 0x31
	seqForm := append([]byte(nil), si.SignedAttrs.FullBytes...)
	seqForm[0] = 0x30

	var attrs []attribute
	if _, err := asn1.Unmarshal(seqForm, &attrs); err != nil {
		t.Fatalf("signed attributes are not well-formed: %v", err)
	}
	if len(attrs) != 3 {
		t.Errorf("%d signed attributes, want content type, digest and time", len(attrs))
	}
	var gotDigest []byte
	for _, a := range attrs {
		if a.Type.Equal(oidMessageDigest) {
			if _, err := asn1.Unmarshal(a.Values.Bytes, &gotDigest); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !bytes.Equal(gotDigest, want) {
		t.Fatalf("the signed digest does not match the covered bytes\n got %x\nwant %x",
			gotDigest, want)
	}

	// And the signature itself must verify over those attributes.
	sum := sha256.Sum256(signedForm)
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		t.Fatal("expected an RSA certificate")
	}
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], si.Signature); err != nil {
		t.Fatalf("the signature does not verify: %v", err)
	}
}

// signatureBlob extracts the CMS bytes from the file's /Contents.
func signatureBlob(t *testing.T, file []byte) []byte {
	t.Helper()
	at := bytes.Index(file, []byte(sigContentsKey+"<"))
	if at < 0 {
		t.Fatal("no signature contents found")
	}
	start := at + len(sigContentsKey) + 1
	end := bytes.IndexByte(file[start:], '>')
	if end < 0 {
		t.Fatal("unterminated signature contents")
	}
	hexed := file[start : start+end]
	out := make([]byte, len(hexed)/2)
	for i := range out {
		hi, err1 := hexVal(hexed[i*2])
		lo, err2 := hexVal(hexed[i*2+1])
		if err1 != nil || err2 != nil {
			t.Fatal("the signature blob is not hexadecimal")
		}
		out[i] = hi<<4 | lo
	}
	// The reserve's zero padding is left alone: DER carries its own
	// length, so the parser stops where the data does. Trimming would
	// bite into a blob whose own last byte is zero.
	return out
}

func TestSignTamperingIsDetectable(t *testing.T) {
	cert, key := testSigner(t, "Ada Lovelace")
	_, out := signedFixture(t, SignOptions{Certificate: cert, Key: key})

	r, err := NewReader(out)
	if err != nil {
		t.Fatal(err)
	}
	br := r.Signatures()[0].ByteRange

	before := sha256.New()
	before.Write(out[br[0] : br[0]+br[1]])
	before.Write(out[br[2] : br[2]+br[3]])
	original := before.Sum(nil)

	// Change one byte of the signed content.
	tampered := append([]byte(nil), out...)
	idx := bytes.Index(tampered, []byte("This document is signed."))
	if idx < 0 {
		t.Fatal("could not find the page text to tamper with")
	}
	tampered[idx] = 'X'

	after := sha256.New()
	after.Write(tampered[br[0] : br[0]+br[1]])
	after.Write(tampered[br[2] : br[2]+br[3]])
	if bytes.Equal(after.Sum(nil), original) {
		t.Error("a change inside the signed range did not change the digest")
	}
}

// TestSignAfterSigningKeepsTheFirst checks that a second signature is
// appended without disturbing the bytes the first one covers.
func TestSignAfterSigningKeepsTheFirst(t *testing.T) {
	cert1, key1 := testSigner(t, "First Signer")
	_, once := signedFixture(t, SignOptions{
		Certificate: cert1, Key: key1, FieldName: "Signature1",
	})

	r, err := NewReader(once)
	if err != nil {
		t.Fatal(err)
	}
	cert2, key2 := testSigner(t, "Second Signer")
	u := Update(r)
	if err := u.Sign(SignOptions{
		Certificate: cert2, Key: key2, FieldName: "Signature2",
	}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	twice := buf.Bytes()

	if !bytes.HasPrefix(twice, once) {
		t.Fatal("the second signature disturbed the bytes the first covers")
	}
	r2, err := NewReader(twice)
	if err != nil {
		t.Fatal(err)
	}
	sigs := r2.Signatures()
	if len(sigs) != 2 {
		t.Fatalf("found %d signatures, want 2", len(sigs))
	}
	names := map[string]bool{}
	for _, s := range sigs {
		names[s.Signer] = true
	}
	if !names["First Signer"] || !names["Second Signer"] {
		t.Errorf("signers = %v", names)
	}
	// The first signature no longer covers the whole file, which is
	// exactly how a reader detects a later revision — yet both signatures
	// still verify cryptographically over the bytes they signed.
	for _, s := range sigs {
		if err := s.Verify(); err != nil {
			t.Errorf("%s failed Verify(): %v", s.Field, err)
		}
		if s.Field == "Signature1" && s.CoversWholeFile {
			t.Error("the first signature should no longer reach the end of the file")
		}
		if s.Field == "Signature2" && !s.CoversWholeFile {
			t.Error("the second signature should cover the whole file")
		}
	}
}

func TestSignValidation(t *testing.T) {
	cert, key := testSigner(t, "Ada")
	src := invoiceFixture(t)
	r, _ := NewReader(src)

	if err := Update(r).Sign(SignOptions{Key: key}); err == nil {
		t.Error("expected an error without a certificate")
	}
	if err := Update(r).Sign(SignOptions{Certificate: cert}); err == nil {
		t.Error("expected an error without a key")
	}

	// Too little room for the blob must be reported, not truncated.
	u := Update(r)
	if err := u.Sign(SignOptions{Certificate: cert, Key: key, ReservedBytes: 64}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, err := u.WriteTo(&buf)
	if err == nil {
		t.Fatal("expected an error when the reservation is too small")
	}
	if !strings.Contains(err.Error(), "ReservedBytes") {
		t.Errorf("unhelpful error: %v", err)
	}
}

func TestSignaturesOnUnsignedDocument(t *testing.T) {
	r, err := NewReader(invoiceFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if r.HasSignatures() {
		t.Error("an unsigned document reports signatures")
	}
	if got := r.Signatures(); len(got) != 0 {
		t.Errorf("got %d signatures", len(got))
	}
}

func TestParsePDFDate(t *testing.T) {
	got := parsePDFDate("D:20260806120000+02'00'")
	if got.Year() != 2026 || got.Month() != 8 || got.Day() != 6 || got.Hour() != 12 {
		t.Errorf("parsed %v", got)
	}
	if got.UTC().Hour() != 10 {
		t.Errorf("+02'00' did not adjust UTC hour: got %v", got.UTC())
	}
	neg := parsePDFDate("D:20260806120000-05'30'")
	if neg.UTC().Hour() != 17 || neg.UTC().Minute() != 30 {
		t.Errorf("-05'30' UTC = %v, want 17:30 UTC", neg.UTC())
	}
	utc := parsePDFDate("D:20260806120000Z")
	if utc.UTC().Hour() != 12 || utc.Location() != time.UTC {
		t.Errorf("Z parsed as %v", utc)
	}
	// Partial PDF dates down to YYYY.
	if yr := parsePDFDate("D:2026"); yr.Year() != 2026 || yr.Month() != 1 || yr.Day() != 1 {
		t.Errorf("year-only date parsed as %v", yr)
	}
	// Round-trip with pdfDate.
	want := time.Date(2026, 11, 20, 14, 35, 10, 0, time.FixedZone("", -4*3600))
	rt := parsePDFDate(strings.Trim(pdfDate(want), "()"))
	if !rt.Equal(want) {
		t.Errorf("pdfDate round-trip: got %v, want %v", rt, want)
	}
	if !parsePDFDate("nonsense").IsZero() {
		t.Error("a malformed date should parse to the zero time")
	}
	if !parsePDFDate("D:20261399").IsZero() {
		t.Error("an out-of-range month/day should parse to the zero time")
	}
}

// TestSignEncryptedDoc covers a signature on a protected document. A
// signature's /Contents is exempt from the document's encryption, so both
// writing and reading it have to step around the cipher.
func TestSignEncryptedDoc(t *testing.T) {
	cert, key := testSigner(t, "Ada Lovelace")
	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(60, 70, "Confidential and signed")
	doc.Encrypt("", "owner", AllowAll, AES128)
	src := docBytes(t, doc)

	r, err := NewReader(src)
	if err != nil {
		t.Fatal(err)
	}
	u := Update(r)
	if err := u.Sign(SignOptions{Certificate: cert, Key: key, Name: "Ada Lovelace"}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	out, err := NewReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sigs := out.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("got %d signatures, want 1", len(sigs))
	}
	if !sigs[0].CoversWholeFile {
		t.Error("signature does not cover the whole file")
	}
	if sigs[0].Signer != "Ada Lovelace" {
		t.Errorf("signer = %q", sigs[0].Signer)
	}
	// The digest must match the bytes on disk, which only holds if
	// /Contents was left out of the encryption.
	verifySignature(t, buf.Bytes(), sigs[0].ByteRange, cert)
	if err := sigs[0].Verify(); err != nil {
		t.Errorf("Verify() failed on encrypted signed PDF: %v", err)
	}
}

// TestSignerCertificateWithZeroTailByte is the regression for a blob
// whose own last byte is zero. The reserve is padded with zeros, and
// trimming them to find the end of the data ate into the data itself
// whenever it ended that way — roughly one signature in 256, which shows
// up as a certificate that cannot be read and a signer with no name.
func TestSignerCertificateWithZeroTailByte(t *testing.T) {
	cert, key := testSigner(t, "Ada Lovelace")
	blob, err := buildCMS(SignOptions{Certificate: cert, Key: key}, sha256Sum([]byte("x")))
	if err != nil {
		t.Fatal(err)
	}
	// However the blob ends, padding it must not change what is read.
	for _, pad := range [][]byte{nil, {0}, {0, 0, 0, 0}, bytes.Repeat([]byte{0}, 512)} {
		got := signerCertificate(append(append([]byte(nil), blob...), pad...))
		if got == nil {
			t.Fatalf("with %d bytes of padding the certificate was not read", len(pad))
		}
		if got.Subject.CommonName != "Ada Lovelace" {
			t.Errorf("with %d bytes of padding the signer is %q", len(pad),
				got.Subject.CommonName)
		}
	}
	// And a blob that genuinely ends in a zero byte still reads, which is
	// the case the trimming used to destroy.
	withZero := append(append([]byte(nil), blob...), 0)
	if got := signerCertificate(withZero); got == nil ||
		got.Subject.CommonName != "Ada Lovelace" {
		t.Error("a blob ending in a zero byte was not read")
	}
}

func testECDSASigner(t *testing.T, commonName string) (*x509.Certificate, crypto.Signer) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(20260807),
		Subject:      pkix.Name{CommonName: commonName, Organization: []string{"gopdf tests"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func testEd25519Signer(t *testing.T, commonName string) (*x509.Certificate, crypto.Signer) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(20260808),
		Subject:      pkix.Name{CommonName: commonName, Organization: []string{"gopdf tests"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func TestSignatureVerifyAlgorithms(t *testing.T) {
	rsaCert, rsaKey := testSigner(t, "RSA Signer")
	ecCert, ecKey := testECDSASigner(t, "ECDSA Signer")
	edCert, edKey := testEd25519Signer(t, "Ed25519 Signer")

	for _, tc := range []struct {
		name string
		cert *x509.Certificate
		key  crypto.Signer
	}{
		{"RSA", rsaCert, rsaKey},
		{"ECDSA", ecCert, ecKey},
		{"Ed25519", edCert, edKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, out := signedFixture(t, SignOptions{Certificate: tc.cert, Key: tc.key})
			r, err := NewReader(out)
			if err != nil {
				t.Fatal(err)
			}
			sigs := r.Signatures()
			if len(sigs) != 1 {
				t.Fatalf("got %d signatures, want 1", len(sigs))
			}
			if err := sigs[0].Verify(); err != nil {
				t.Fatalf("Verify() failed on valid %s signature: %v", tc.name, err)
			}
			// Flip a byte in the signed content: Verify must reject it.
			tampered := append([]byte(nil), out...)
			idx := bytes.Index(tampered, []byte("This document is signed."))
			if idx < 0 {
				t.Fatal("missing text")
			}
			tampered[idx] = 'X'
			rBad, err := NewReader(tampered)
			if err != nil {
				t.Fatal(err)
			}
			if err := rBad.Signatures()[0].Verify(); err == nil {
				t.Fatalf("Verify() accepted tampered %s document", tc.name)
			}
		})
	}
}

func TestSignatureVerifyWithChain(t *testing.T) {
	now := time.Now()
	makeCert := func(tmpl, parent *x509.Certificate, pub any, signer crypto.Signer) *x509.Certificate {
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Root CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	rootCert := makeCert(rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)

	interKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	interTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "Test Intermediate CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	interCert := makeCert(interTmpl, rootCert, &interKey.PublicKey, rootKey)

	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "Ada Lovelace"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	leafCert := makeCert(leafTmpl, interCert, &leafKey.PublicKey, interKey)

	_, out := signedFixture(t, SignOptions{
		Certificate: leafCert,
		Key:         leafKey,
		Chain:       []*x509.Certificate{interCert},
	})
	r, err := NewReader(out)
	if err != nil {
		t.Fatal(err)
	}
	sig := r.Signatures()[0]
	if sig.Signer != "Ada Lovelace" {
		t.Fatalf("signer = %q, want Ada Lovelace", sig.Signer)
	}

	roots := x509.NewCertPool()
	roots.AddCert(rootCert)
	chains, err := sig.VerifyWith(x509.VerifyOptions{Roots: roots})
	if err != nil {
		t.Fatalf("VerifyWith trusted root failed: %v", err)
	}
	if len(chains) == 0 || len(chains[0]) != 3 {
		t.Errorf("expected a 3-cert chain (leaf -> inter -> root), got %d chains", len(chains))
	}

	// Untrusted root pool must fail.
	otherCert, _ := testSigner(t, "Unrelated Root")
	untrusted := x509.NewCertPool()
	untrusted.AddCert(otherCert)
	if _, err := sig.VerifyWith(x509.VerifyOptions{Roots: untrusted}); err == nil {
		t.Error("VerifyWith accepted an untrusted certificate chain")
	}

	// Nil Roots must be refused so verification never falls back to the OS
	// trust engine (which can make outbound AIA/OCSP/CRL fetches).
	if _, err := sig.VerifyWith(x509.VerifyOptions{}); err == nil {
		t.Error("VerifyWith accepted nil Roots")
	}

	// On platforms where x509.SystemCertPool delegates to an OS verifier
	// (macOS/Windows), passing it — even augmented with a local root — must
	// also be refused.
	if sysPool, err := x509.SystemCertPool(); err == nil {
		if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
			if !isSystemCertPool(sysPool) {
				t.Fatal("expected x509.SystemCertPool to be detected as an OS-backed system pool")
			}
		}
		if isSystemCertPool(sysPool) {
			if _, err := sig.VerifyWith(x509.VerifyOptions{Roots: sysPool}); err == nil {
				t.Error("VerifyWith accepted OS-backed SystemCertPool")
			}
			augmented := sysPool.Clone()
			augmented.AddCert(rootCert)
			if _, err := sig.VerifyWith(x509.VerifyOptions{Roots: augmented}); err == nil {
				t.Error("VerifyWith accepted augmented OS-backed SystemCertPool")
			}
		}
	}
}

func TestSignatureVerifyRejectsCorruptSignatureAndBadByteRange(t *testing.T) {
	cert, key := testSigner(t, "Ada Lovelace")
	_, out := signedFixture(t, SignOptions{Certificate: cert, Key: key})

	// Corrupt a byte inside the CMS blob itself.
	corrupt := append([]byte(nil), out...)
	at := bytes.Index(corrupt, []byte(sigContentsKey+"<"))
	pos := at + len(sigContentsKey) + 1 + 40 // inside DER payload
	if corrupt[pos] == 'A' {
		corrupt[pos] = 'B'
	} else {
		corrupt[pos] = 'A'
	}
	r, err := NewReader(corrupt)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Signatures()[0].Verify(); err == nil {
		t.Error("Verify() accepted a corrupted CMS signature blob")
	}

	// ByteRange smuggling: unsigned gap containing non-hex bytes.
	if err := validateByteRange([]byte("0123456789/Evil 1<ABCD>end"), []int{0, 10, 23, 3}); err == nil {
		t.Error("validateByteRange accepted non-hex bytes in the unsigned gap")
	}
	// Multi-span ByteRange bypass: a 6-entry ByteRange leaves a second unsigned
	// gap where an attacker could inject an incremental revision.
	if err := validateByteRange([]byte("01234<ABCD>56789/Evil end"), []int{0, 5, 11, 5, 22, 3}); err == nil {
		t.Error("validateByteRange accepted a 6-entry ByteRange")
	}
	if err := validateByteRange([]byte("skip<ABCD>end"), []int{4, 0, 10, 3}); err == nil {
		t.Error("validateByteRange accepted a ByteRange not starting at offset 0")
	}
}

func TestSignatureVerifyRejectsSixSpanByteRange(t *testing.T) {
	cert, key := testSigner(t, "SixSpan Signer")
	_, signed := signedFixture(t, SignOptions{Certificate: cert, Key: key})

	// Build a cryptographically valid CMS signature over a 6-entry ByteRange
	// that skips an unsigned gap containing an extra comment/revision, and
	// confirm Verify() rejects it and CoversWholeFile is false.
	buf := append([]byte(nil), signed...)
	injected := []byte("\n% unsigned-attacker-gap-payload\n")
	tail := []byte("%%EOF\n")
	origLen := len(buf)
	buf = append(buf, injected...)
	tailStart := len(buf)
	buf = append(buf, tail...)

	brKey := bytes.Index(buf, []byte(sigByteRangeKey))
	contentsAt := bytes.Index(buf[brKey:], []byte(sigContentsKey+"<")) + brKey
	open := contentsAt + len(sigContentsKey)
	closeIdx := bytes.IndexByte(buf[open+1:], '>') + open + 1

	brStr := fmt.Sprintf("[0 %d %d %d %d %d]", open, closeIdx+1, origLen-(closeIdx+1), tailStart, len(tail))
	brEnd := bytes.IndexByte(buf[brKey:], ']') + brKey + 1
	if len(brStr) > brEnd-(brKey+len(sigByteRangeKey)) {
		t.Fatalf("6-span ByteRange %q does not fit in placeholder", brStr)
	}
	paddedBR := brStr + strings.Repeat(" ", brEnd-(brKey+len(sigByteRangeKey))-len(brStr))
	copy(buf[brKey+len(sigByteRangeKey):brEnd], paddedBR)

	// Re-sign over the 3 spans (0..open, closeIdx+1..origLen, tailStart..len(buf)).
	h := sha256.New()
	h.Write(buf[:open])
	h.Write(buf[closeIdx+1 : origLen])
	h.Write(buf[tailStart:])
	blob, err := buildCMS(SignOptions{Certificate: cert, Key: key}, h.Sum(nil))
	if err != nil {
		t.Fatal(err)
	}
	hexBlob := strings.ToUpper(hex.EncodeToString(blob))
	reserved := closeIdx - open - 1
	if len(hexBlob) > reserved {
		t.Fatalf("CMS blob %d > reserved %d", len(hexBlob), reserved)
	}
	copy(buf[open+1:closeIdx], hexBlob+strings.Repeat("0", reserved-len(hexBlob)))

	r, err := NewReader(buf)
	if err != nil {
		t.Fatal(err)
	}
	sigs := r.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("got %d signatures, want 1", len(sigs))
	}
	if sigs[0].CoversWholeFile {
		t.Error("CoversWholeFile = true for 6-span ByteRange, want false")
	}
	if err := sigs[0].Verify(); err == nil {
		t.Error("Verify() accepted a 6-span ByteRange signature")
	}
}

func TestSignatureVerifyAdbePKCS7SHA1WithSignedAttrs(t *testing.T) {
	cert, key := testSigner(t, "PKCS7 SHA1 Signer")
	_, signed := signedFixture(t, SignOptions{Certificate: cert, Key: key})

	// Rewrite SubFilter to /adbe.pkcs7.sha1 (preserving length via trailing spaces)
	// and build a standard adbe.pkcs7.sha1 CMS blob where EncapContentInfo.eContent
	// holds SHA-1(ByteRange) and SignedAttributes carries messageDigest = SHA-1(eContent).
	buf := append([]byte(nil), signed...)
	oldSF := []byte("/adbe.pkcs7.detached")
	newSF := []byte("/adbe.pkcs7.sha1    ")
	sfIdx := bytes.Index(buf, oldSF)
	if sfIdx < 0 {
		t.Fatal("missing /adbe.pkcs7.detached")
	}
	copy(buf[sfIdx:sfIdx+len(oldSF)], newSF)

	brKey := bytes.Index(buf, []byte(sigByteRangeKey))
	contentsAt := bytes.Index(buf[brKey:], []byte(sigContentsKey+"<")) + brKey
	open := contentsAt + len(sigContentsKey)
	closeIdx := bytes.IndexByte(buf[open+1:], '>') + open + 1

	// Compute SHA-1(ByteRange) -> eContent, and SHA-1(eContent) -> messageDigest attr.
	sh1 := sha1.New()
	sh1.Write(buf[:open])
	sh1.Write(buf[closeIdx+1:])
	fileSHA1 := sh1.Sum(nil)

	eContentOctet, err := asn1.Marshal(fileSHA1)
	if err != nil {
		t.Fatal(err)
	}
	eContentHash := sha1.Sum(fileSHA1)

	ctBytes, _ := asn1.Marshal(oidData)
	mdBytes, _ := asn1.Marshal(eContentHash[:])
	attr1, _ := asn1.Marshal(attribute{Type: oidContentType, Values: asn1.RawValue{FullBytes: derSet(0x31, [][]byte{ctBytes})}})
	attr2, _ := asn1.Marshal(attribute{Type: oidMessageDigest, Values: asn1.RawValue{FullBytes: derSet(0x31, [][]byte{mdBytes})}})
	attrs := [][]byte{attr1, attr2}
	if bytes.Compare(attrs[0], attrs[1]) > 0 {
		attrs[0], attrs[1] = attrs[1], attrs[0]
	}
	signedForm := derSet(0x31, attrs)
	signedAttrsImplicit := derSet(0xA0, attrs)

	attrDigest := sha1.Sum(signedForm)
	sigBytes, err := key.Sign(rand.Reader, attrDigest[:], crypto.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	sidBytes, err := asn1.Marshal(issuerAndSerial{
		Issuer:       asn1.RawValue{FullBytes: cert.RawIssuer},
		SerialNumber: cert.SerialNumber,
	})
	if err != nil {
		t.Fatal(err)
	}
	sha1Alg := pkix.AlgorithmIdentifier{Algorithm: oidSHA1, Parameters: asn1.NullRawValue}
	si := signerInfo{
		Version:            1,
		SID:                asn1.RawValue{FullBytes: sidBytes},
		DigestAlgorithm:    sha1Alg,
		SignedAttrs:        asn1.RawValue{FullBytes: signedAttrsImplicit},
		SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue},
		Signature:          sigBytes,
	}
	sd := signedData{
		Version:          1,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{sha1Alg},
		EncapContentInfo: encapContentInfo{
			EContentType: oidData,
			EContent:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: eContentOctet},
		},
		Certificates: asn1.RawValue{FullBytes: derSet(0xA0, [][]byte{cert.Raw})},
		SignerInfos:  []signerInfo{si},
	}
	sdBytes, err := asn1.Marshal(sd)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
	})
	if err != nil {
		t.Fatal(err)
	}

	hexBlob := strings.ToUpper(hex.EncodeToString(blob))
	reserved := closeIdx - open - 1
	copy(buf[open+1:closeIdx], hexBlob+strings.Repeat("0", reserved-len(hexBlob)))

	r, err := NewReader(buf)
	if err != nil {
		t.Fatal(err)
	}
	sigs := r.Signatures()
	if len(sigs) != 1 || sigs[0].SubFilter != "adbe.pkcs7.sha1" {
		t.Fatalf("unexpected signatures: %+v", sigs)
	}
	if err := sigs[0].Verify(); err != nil {
		t.Fatalf("Verify() rejected valid adbe.pkcs7.sha1 signature: %v", err)
	}
	// Cross-check with Poppler's pdfsig when available.
	if pdfsig, err := exec.LookPath("pdfsig"); err == nil {
		p := filepath.Join(t.TempDir(), "pkcs7_sha1.pdf")
		if err := os.WriteFile(p, buf, 0644); err != nil {
			t.Fatal(err)
		}
		got, err := exec.Command(pdfsig, "-nocert", p).CombinedOutput()
		if err != nil {
			t.Fatalf("pdfsig failed on adbe.pkcs7.sha1 fixture: %v\n%s", err, got)
		}
		if !strings.Contains(string(got), "Signature is Valid") {
			t.Errorf("pdfsig did not accept adbe.pkcs7.sha1 fixture:\n%s", got)
		}
	}
	// Tampering the document must cause Verify() to fail.
	tampered := append([]byte(nil), buf...)
	idx := bytes.Index(tampered, []byte("This document is signed."))
	tampered[idx] = 'Z'
	rt, err := NewReader(tampered)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Signatures()[0].Verify(); err == nil {
		t.Error("Verify() accepted tampered adbe.pkcs7.sha1 document")
	}
}

func TestSignatureExternalPoppler(t *testing.T) {
	pdfsig, err := exec.LookPath("pdfsig")
	if err != nil {
		t.Skip("pdfsig not installed")
	}
	rsaCert, rsaKey := testSigner(t, "Poppler RSA")
	ecCert, ecKey := testECDSASigner(t, "Poppler ECDSA")
	for _, tc := range []struct {
		name string
		cert *x509.Certificate
		key  crypto.Signer
	}{
		{"RSA", rsaCert, rsaKey},
		{"ECDSA", ecCert, ecKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, out := signedFixture(t, SignOptions{Certificate: tc.cert, Key: tc.key})
			p := filepath.Join(t.TempDir(), "signed.pdf")
			if err := os.WriteFile(p, out, 0644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(pdfsig, "-nocert", p)
			got, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("pdfsig failed on %s signature: %v\n%s", tc.name, err, got)
			}
			if !strings.Contains(string(got), "Signature is Valid") {
				t.Errorf("pdfsig did not report %s signature valid:\n%s", tc.name, got)
			}
		})
	}
}
