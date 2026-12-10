package gopdf

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"math/big"
	"testing"
	"time"
)

// purposeSigner makes a self-signed signing certificate with the given
// extended key usages (known and unknown OIDs).
func purposeSigner(t *testing.T, ekus []x509.ExtKeyUsage, unknown []asn1.ObjectIdentifier) (*x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:       big.NewInt(20261210),
		Subject:            pkix.Name{CommonName: "Purpose Signer", Organization: []string{"gopdf tests"}},
		NotBefore:          time.Now().Add(-time.Hour),
		NotAfter:           time.Now().Add(24 * time.Hour),
		KeyUsage:           x509.KeyUsageDigitalSignature,
		ExtKeyUsage:        ekus,
		UnknownExtKeyUsage: unknown,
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

// A certificate issued only for time-stamping (or TLS) passes VerifyWith,
// whose default accepts any purpose, but VerifyWithPolicy with
// RequireDocumentSigningEKU refuses it. Document-signing purposes pass.
func TestReviewVerifyWithPolicyDocumentSigningEKU(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ekus    []x509.ExtKeyUsage
		unknown []asn1.ObjectIdentifier
		ok      bool
	}{
		{"timestamp only", []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping}, nil, false},
		{"tls server only", []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, nil, false},
		{"code signing only", []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}, nil, false},
		{"no eku extension", nil, nil, false},
		{"email protection", []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection}, nil, true},
		{"any purpose", []x509.ExtKeyUsage{x509.ExtKeyUsageAny}, nil, true},
		{"client auth + email", []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageEmailProtection}, nil, true},
		{"rfc 9336 document signing", nil, []asn1.ObjectIdentifier{oidEKUDocumentSigning}, true},
		{"adobe authentic documents", nil, []asn1.ObjectIdentifier{oidEKUAdobeAuthenticDocuments}, true},
		{"microsoft document signing", nil, []asn1.ObjectIdentifier{oidEKUMicrosoftDocumentSigning}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cert, key := purposeSigner(t, tc.ekus, tc.unknown)
			_, out := signedFixture(t, SignOptions{Certificate: cert, Key: key})
			r, err := NewReader(out)
			if err != nil {
				t.Fatal(err)
			}
			sigs := r.Signatures()
			if len(sigs) != 1 {
				t.Fatalf("got %d signatures, want 1", len(sigs))
			}
			roots := x509.NewCertPool()
			roots.AddCert(cert)
			opts := x509.VerifyOptions{Roots: roots}

			// The default is unchanged: any purpose is accepted.
			if _, err := sigs[0].VerifyWith(opts); err != nil {
				t.Fatalf("VerifyWith (default policy) failed: %v", err)
			}
			if _, err := sigs[0].VerifyWithPolicy(opts, SignerPolicy{}); err != nil {
				t.Fatalf("VerifyWithPolicy with the zero policy failed: %v", err)
			}

			chains, err := sigs[0].VerifyWithPolicy(opts, SignerPolicy{RequireDocumentSigningEKU: true})
			if tc.ok {
				if err != nil {
					t.Fatalf("document-signing certificate refused: %v", err)
				}
				if len(chains) == 0 || !chains[0][0].Equal(cert) {
					t.Fatalf("unexpected chains %v", chains)
				}
				return
			}
			if !errors.Is(err, ErrSignerPurpose) {
				t.Fatalf("err = %v, want ErrSignerPurpose", err)
			}
			if chains != nil {
				t.Fatal("chains returned alongside a purpose error")
			}
		})
	}
}

// A signature that fails cryptographic or chain verification still fails
// under the policy (the policy never relaxes VerifyWith).
func TestReviewVerifyWithPolicyKeepsChainCheck(t *testing.T) {
	cert, key := purposeSigner(t, []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection}, nil)
	_, out := signedFixture(t, SignOptions{Certificate: cert, Key: key})
	r, err := NewReader(out)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := purposeSigner(t, []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection}, nil)
	roots := x509.NewCertPool()
	roots.AddCert(other)
	if _, err := r.Signatures()[0].VerifyWithPolicy(x509.VerifyOptions{Roots: roots}, SignerPolicy{RequireDocumentSigningEKU: true}); err == nil {
		t.Fatal("untrusted signer accepted")
	}
	if _, err := r.Signatures()[0].VerifyWithPolicy(x509.VerifyOptions{}, SignerPolicy{RequireDocumentSigningEKU: true}); err == nil {
		t.Fatal("nil roots accepted")
	}
}
