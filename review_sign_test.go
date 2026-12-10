package gopdf

import (
	"bytes"
	"crypto/x509"
	"strings"
	"testing"
)

// The OS-pool refusal reads crypto/x509.CertPool's unexported flag by
// reflection. Should the flag ever be renamed or retyped, the check must
// refuse to verify rather than wave every pool through (on macOS and
// Windows a system pool hands verification to the platform verifier,
// which may fetch AIA, OCSP and CRL data over the network).
func TestReviewSignSystemPoolCheckFailsClosed(t *testing.T) {
	if err := checkOfflineVerifyRoots(x509.NewCertPool()); err != nil {
		t.Fatalf("an explicit pool was refused: %v", err)
	}
	saved := certPoolSystemField
	defer func() { certPoolSystemField = saved }()
	for _, field := range []string{"noSuchField", "lazyCerts"} {
		certPoolSystemField = field
		if err := checkOfflineVerifyRoots(x509.NewCertPool()); err == nil {
			t.Errorf("with the flag looked up as %q the pool was accepted; want a refusal", field)
		}
	}

	cert, key := testSigner(t, "Pool Probe")
	_, signed := signedFixture(t, SignOptions{Certificate: cert, Key: key})
	r, err := NewReader(signed)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	certPoolSystemField = "noSuchField"
	if _, err := r.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Error("VerifyWith accepted a pool whose system flag could not be read")
	}
}

// Signing a signed document with the default field name created a second
// field named "Signature1": two fields with one fully qualified name are
// one field to a reader, holding two different values.
func TestReviewSignDefaultFieldNameIsUnique(t *testing.T) {
	cert1, key1 := testSigner(t, "First")
	_, once := signedFixture(t, SignOptions{Certificate: cert1, Key: key1})
	r, err := NewReader(once)
	if err != nil {
		t.Fatal(err)
	}
	cert2, key2 := testSigner(t, "Second")
	u := Update(r)
	if err := u.Sign(SignOptions{Certificate: cert2, Key: key2}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r2, err := NewReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sigs := r2.Signatures()
	if len(sigs) != 2 {
		t.Fatalf("found %d signatures, want 2", len(sigs))
	}
	if sigs[0].Field == sigs[1].Field {
		t.Fatalf("both signatures sit in a field named %q", sigs[0].Field)
	}
	for _, s := range sigs {
		if err := s.Verify(); err != nil {
			t.Errorf("%s: %v", s.Field, err)
		}
	}

	// A name that is already taken is refused rather than duplicated.
	u = Update(r)
	err = u.Sign(SignOptions{Certificate: cert2, Key: key2, FieldName: sigs[0].Field})
	if err == nil || !strings.Contains(err.Error(), "already has a field") {
		t.Errorf("signing into a taken field name: err = %v, want a refusal", err)
	}
}
