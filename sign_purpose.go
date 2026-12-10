package gopdf

import (
	"crypto/x509"
	"encoding/asn1"
	"errors"
)

// ErrSignerPurpose is returned by VerifyWithPolicy when the signing
// certificate's extended key usage does not allow signing documents.
var ErrSignerPurpose = errors.New("gopdf: signing certificate is not issued for document signing")

// SignerPolicy holds optional checks that VerifyWithPolicy applies on top of
// VerifyWith. The zero value adds nothing.
type SignerPolicy struct {
	// RequireDocumentSigningEKU rejects a signature whose signing certificate
	// does not carry an extended key usage that allows signing documents:
	// anyExtendedKeyUsage, emailProtection (S/MIME, the purpose most
	// document-signing certificates are issued under), id-kp-documentSigning
	// (RFC 9336), Adobe Authentic Documents Trust (1.2.840.113583.1.1.5) or
	// Microsoft Document Signing (1.3.6.1.4.1.311.10.3.12). A certificate
	// issued only for time-stamping, TLS or code signing is refused, and so is
	// a certificate with no extended key usage extension at all.
	//
	// Document time-stamp signatures (ETSI.RFC3161) are not affected: their
	// certificate is checked for the time-stamping purpose as before.
	RequireDocumentSigningEKU bool
}

var (
	oidEKUDocumentSigning          = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 36}
	oidEKUAdobeAuthenticDocuments  = asn1.ObjectIdentifier{1, 2, 840, 113583, 1, 1, 5}
	oidEKUMicrosoftDocumentSigning = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 311, 10, 3, 12}
)

// VerifyWithPolicy verifies the signature exactly as VerifyWith does, then
// applies the stricter checks selected in policy. VerifyWith itself keeps
// accepting any extended key usage.
func (s Signature) VerifyWithPolicy(opts x509.VerifyOptions, policy SignerPolicy) ([][]*x509.Certificate, error) {
	chains, err := s.VerifyWith(opts)
	if err != nil {
		return nil, err
	}
	if s.subFilter == "ETSI.RFC3161" || !policy.RequireDocumentSigningEKU {
		return chains, nil
	}
	if len(chains) == 0 || len(chains[0]) == 0 {
		return nil, errors.New("gopdf: certificate verification returned no chain")
	}
	if !allowsDocumentSigning(chains[0][0]) {
		return nil, ErrSignerPurpose
	}
	return chains, nil
}

// allowsDocumentSigning reports whether cert's extended key usage extension
// lists a purpose that covers signing documents.
func allowsDocumentSigning(cert *x509.Certificate) bool {
	for _, u := range cert.ExtKeyUsage {
		if u == x509.ExtKeyUsageAny || u == x509.ExtKeyUsageEmailProtection {
			return true
		}
	}
	for _, oid := range cert.UnknownExtKeyUsage {
		if oid.Equal(oidEKUDocumentSigning) || oid.Equal(oidEKUAdobeAuthenticDocuments) ||
			oid.Equal(oidEKUMicrosoftDocumentSigning) {
			return true
		}
	}
	return false
}
