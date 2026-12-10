package gopdf

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"fmt"
	"math/big"
	"time"
)

// Pure-Go, 100% local offline RFC 3161 TimeStampToken parsing, verification,
// and construction. No network I/O is ever performed.

var (
	oidTimestampToken = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 2, 14} // id-aa-timeStampToken
	oidTSTInfo        = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 1, 4}  // id-ct-TSTInfo
	oidDefaultTSAPol  = asn1.ObjectIdentifier{1, 2, 3, 4, 1}
)

// TimestampInfo describes an RFC 3161 TimeStampToken attached to a PDF
// signature (via CMS unsigned attribute id-aa-timeStampToken) or carried
// directly as an ETSI.RFC3161 document timestamp.
type TimestampInfo struct {
	// GenTime is the timestamp generation time recorded inside TSTInfo.
	GenTime time.Time
	// Serial is the TSTInfo serial number.
	Serial *big.Int
	// Policy is the TSA policy OID.
	Policy asn1.ObjectIdentifier
	// DigestAlgorithm is the hash algorithm of MessageImprint.
	DigestAlgorithm crypto.Hash
	// MessageImprint is the hashed message bound by the timestamp.
	MessageImprint []byte
	// TSA is the timestamp authority certificate embedded in the token.
	TSA *x509.Certificate
	// Certificates holds all X.509 certificates carried in the token.
	Certificates []*x509.Certificate
	// Raw is the DER-encoded RFC 3161 TimeStampToken (CMS ContentInfo).
	Raw []byte
}

type messageImprintASN1 struct {
	HashAlgorithm pkix.AlgorithmIdentifier
	HashedMessage []byte
}

type tstInfoASN1 struct {
	Version        int
	Policy         asn1.ObjectIdentifier
	MessageImprint messageImprintASN1
	SerialNumber   *big.Int
	GenTime        time.Time `asn1:"generalized"`
	Nonce          *big.Int  `asn1:"optional"`
}

// LocalTimestampOptions configures BuildTimestampToken for 100% local offline
// RFC 3161 timestamp generation.
type LocalTimestampOptions struct {
	// Certificate is the local TSA certificate, and Key its private key.
	Certificate *x509.Certificate
	Key         crypto.Signer
	// Chain holds optional intermediate certificates to embed in the token.
	Chain []*x509.Certificate
	// Policy is the TSA policy OID; a default OID is used when empty.
	Policy asn1.ObjectIdentifier
	// Serial is the TSTInfo serial number; a random 64-bit integer is used when nil.
	Serial *big.Int
	// GenTime is the timestamp time; time.Now().UTC() is used when zero.
	GenTime time.Time
}

// BuildTimestampToken creates a DER-encoded RFC 3161 TimeStampToken (CMS
// SignedData encapsulating TSTInfo with SHA-256 MessageImprint of message)
// completely locally without any network call.
func BuildTimestampToken(opts LocalTimestampOptions, message []byte) ([]byte, error) {
	if opts.Certificate == nil || opts.Key == nil {
		return nil, errors.New("gopdf: timestamp generation needs a TSA certificate and key")
	}
	pol := opts.Policy
	if len(pol) == 0 {
		pol = oidDefaultTSAPol
	}
	serial := opts.Serial
	if serial == nil {
		n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
		if err != nil {
			return nil, err
		}
		serial = n.Add(n, big.NewInt(1))
	}
	genTime := opts.GenTime
	if genTime.IsZero() {
		genTime = time.Now().UTC()
	} else {
		genTime = genTime.UTC()
	}

	imprint := sha256Sum(message)
	tst := tstInfoASN1{
		Version: 1,
		Policy:  pol,
		MessageImprint: messageImprintASN1{
			HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
			HashedMessage: imprint,
		},
		SerialNumber: serial,
		GenTime:      genTime.Truncate(time.Second),
	}
	tstBytes, err := asn1.Marshal(tst)
	if err != nil {
		return nil, err
	}
	// Wrap tstBytes in OCTET STRING inside explicit [0] of EncapContentInfo.
	octet, err := asn1.Marshal(tstBytes)
	if err != nil {
		return nil, err
	}

	// Select digest and signature algorithms per RFC 5652 / RFC 8419 §3.
	var (
		digestAlg pkix.AlgorithmIdentifier
		sigAlg    pkix.AlgorithmIdentifier
		tstDigest []byte
	)
	switch opts.Certificate.PublicKeyAlgorithm {
	case x509.ECDSA:
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256}
		tstDigest = sha256Sum(tstBytes)
	case x509.Ed25519:
		// RFC 8419 §3: Ed25519 in CMS uses SHA-512 with absent parameters.
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHA512}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidEd25519}
		sum := sha512.Sum512(tstBytes)
		tstDigest = sum[:]
	default:
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue}
		tstDigest = sha256Sum(tstBytes)
	}

	// Build SignedAttributes referencing oidTSTInfo, H(tstBytes), and the
	// mandatory RFC 3161 §2.4.2 / RFC 5816 id-aa-signingCertificateV2.
	rawAttrVal := func(v any) (asn1.RawValue, error) {
		b, err := asn1.Marshal(v)
		if err != nil {
			return asn1.RawValue{}, err
		}
		return asn1.RawValue{FullBytes: append(derHeader(0x31, len(b)), b...)}, nil
	}
	ctVal, err := rawAttrVal(oidTSTInfo)
	if err != nil {
		return nil, err
	}
	mdVal, err := rawAttrVal(tstDigest)
	if err != nil {
		return nil, err
	}
	scVal, err := rawAttrVal(signingCertificateV2{
		Certs: []essCertIDv2{{CertHash: sha256Sum(opts.Certificate.Raw)}},
	})
	if err != nil {
		return nil, err
	}
	var encAttrs [][]byte
	for _, a := range []attribute{
		{Type: oidContentType, Values: ctVal},
		{Type: oidMessageDigest, Values: mdVal},
		{Type: oidSigningCertV2, Values: scVal},
	} {
		b, err := asn1.Marshal(a)
		if err != nil {
			return nil, err
		}
		encAttrs = append(encAttrs, b)
	}
	signedForm := derSet(0x31, encAttrs)
	carriedForm := derSet(0xA0, encAttrs)

	var sig []byte
	switch opts.Certificate.PublicKeyAlgorithm {
	case x509.Ed25519:
		sig, err = opts.Key.Sign(rand.Reader, signedForm, crypto.Hash(0))
	default:
		sig, err = opts.Key.Sign(rand.Reader, sha256Sum(signedForm), crypto.SHA256)
	}
	if err != nil {
		return nil, fmt.Errorf("gopdf: TSA signing failed: %w", err)
	}

	sidBytes, err := asn1.Marshal(issuerAndSerial{
		Issuer:       asn1.RawValue{FullBytes: opts.Certificate.RawIssuer},
		SerialNumber: opts.Certificate.SerialNumber,
	})
	if err != nil {
		return nil, err
	}
	var certBytes []byte
	certBytes = append(certBytes, opts.Certificate.Raw...)
	for _, c := range opts.Chain {
		certBytes = append(certBytes, c.Raw...)
	}

	sd := signedData{
		Version:          3, // RFC 5652 §5.1: v3 when eContentType != id-data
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
		SignerInfos: []signerInfo{{
			Version:            1,
			SID:                asn1.RawValue{FullBytes: sidBytes},
			DigestAlgorithm:    digestAlg,
			SignedAttrs:        asn1.RawValue{FullBytes: carriedForm},
			SignatureAlgorithm: sigAlg,
			Signature:          sig,
		}},
	}
	sdBytes, err := asn1.Marshal(sd)
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
	})
}

func encodeUnsignedTimestampAttr(tsToken []byte) ([]byte, error) {
	attr := attribute{
		Type:   oidTimestampToken,
		Values: asn1.RawValue{FullBytes: append(derHeader(0x31, len(tsToken)), tsToken...)},
	}
	b, err := asn1.Marshal(attr)
	if err != nil {
		return nil, err
	}
	return derSet(0xA1, [][]byte{b}), nil
}

// extractSignatureTimestamp extracts RFC 3161 TimestampInfo from either an
// ETSI.RFC3161 document timestamp blob or an outer signature's
// id-aa-timeStampToken unsigned attribute.
func extractSignatureTimestamp(blob []byte, subFilter string) *TimestampInfo {
	if len(blob) == 0 {
		return nil
	}
	if subFilter == "ETSI.RFC3161" {
		ts, _, err := parseTimestampToken(blob)
		if err == nil {
			return ts
		}
		return nil
	}
	sd, err := parseCMSSignedData(blob)
	if err != nil || len(sd.SignerInfos) == 0 {
		return nil
	}
	rawToken := findUnsignedTimestampToken(sd.SignerInfos[0].UnsignedAttrs)
	if len(rawToken) == 0 {
		return nil
	}
	ts, _, err := parseTimestampToken(rawToken)
	if err != nil {
		return nil
	}
	return ts
}

func findUnsignedTimestampToken(ua asn1.RawValue) []byte {
	if len(ua.FullBytes) == 0 {
		return nil
	}
	seqForm := append([]byte(nil), ua.FullBytes...)
	seqForm[0] = 0x30
	var attrs []attribute
	if _, err := asn1.Unmarshal(seqForm, &attrs); err != nil {
		return nil
	}
	for _, a := range attrs {
		if a.Type.Equal(oidTimestampToken) && len(a.Values.Bytes) > 0 {
			return a.Values.Bytes
		}
	}
	return nil
}

func parseTimestampToken(raw []byte) (*TimestampInfo, *signedData, error) {
	sd, err := parseCMSSignedData(raw)
	if err != nil {
		return nil, nil, err
	}
	if !sd.EncapContentInfo.EContentType.Equal(oidTSTInfo) {
		return nil, nil, fmt.Errorf("gopdf: timestamp token has unexpected content type %v", sd.EncapContentInfo.EContentType)
	}
	var tstOctets []byte
	if rest, err := asn1.Unmarshal(sd.EncapContentInfo.EContent.Bytes, &tstOctets); err != nil || len(rest) != 0 {
		return nil, nil, errors.New("gopdf: malformed TSTInfo octet string")
	}
	var tst tstInfoASN1
	if _, err := asn1.Unmarshal(tstOctets, &tst); err != nil {
		return nil, nil, fmt.Errorf("gopdf: malformed TSTInfo: %w", err)
	}
	hashAlg, _, err := cmsDigestHash(tst.MessageImprint.HashAlgorithm.Algorithm)
	if err != nil {
		return nil, nil, err
	}
	certs := parseCMSCertificates(sd.Certificates.Bytes)
	var tsa *x509.Certificate
	if len(sd.SignerInfos) > 0 {
		tsa = findSignerCert(certs, sd.SignerInfos[0].SID)
	}
	return &TimestampInfo{
		GenTime:         tst.GenTime,
		Serial:          tst.SerialNumber,
		Policy:          tst.Policy,
		DigestAlgorithm: hashAlg,
		MessageImprint:  tst.MessageImprint.HashedMessage,
		TSA:             tsa,
		Certificates:    certs,
		Raw:             append([]byte(nil), raw...),
	}, sd, nil
}

// VerifyTimestamp verifies the RFC 3161 timestamp attached to the signature:
// the token's own CMS signature verifies under its embedded TSA certificate,
// and its TSTInfo.MessageImprint matches the hash of the outer signature bytes
// (or the PDF ByteRange bytes for an ETSI.RFC3161 document timestamp).
func (s Signature) VerifyTimestamp() error {
	_, _, _, err := s.verifyTimestampCMS()
	return err
}

// VerifyTimestampWith verifies the timestamp cryptographically (as
// VerifyTimestamp does) and validates the TSA certificate chain strictly
// offline against opts.Roots. opts.Roots must be an explicit, non-nil
// *x509.CertPool; nil roots and OS-backed system pools are refused so
// verification never delegates to platform verifiers that may perform
// outbound network fetches. When opts.KeyUsages is empty, only
// x509.ExtKeyUsageTimeStamping is permitted per RFC 3161 §2.3.
func (s Signature) VerifyTimestampWith(opts x509.VerifyOptions) ([][]*x509.Certificate, error) {
	if err := checkOfflineVerifyRoots(opts.Roots); err != nil {
		return nil, err
	}
	tsa, allCerts, ts, err := s.verifyTimestampCMS()
	if err != nil {
		return nil, err
	}
	if err := checkSigningKeyUsage(tsa); err != nil {
		return nil, fmt.Errorf("gopdf: TSA certificate verification failed: %w", err)
	}
	requireTSAEKU := false
	if len(opts.KeyUsages) == 0 {
		opts.KeyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping}
		requireTSAEKU = true
	} else {
		hasAny := false
		for _, ku := range opts.KeyUsages {
			if ku == x509.ExtKeyUsageAny {
				hasAny = true
				break
			}
			if ku == x509.ExtKeyUsageTimeStamping {
				requireTSAEKU = true
			}
		}
		if hasAny {
			requireTSAEKU = false
		}
	}
	if requireTSAEKU && !certHasExtKeyUsage(tsa, x509.ExtKeyUsageTimeStamping) {
		return nil, errors.New("gopdf: TSA certificate verification failed: certificate lacks required id-kp-timeStamping extended key usage")
	}
	if !ts.GenTime.IsZero() && (ts.GenTime.Before(tsa.NotBefore) || ts.GenTime.After(tsa.NotAfter)) {
		return nil, errors.New("gopdf: TSA certificate verification failed: timestamp GenTime is outside TSA certificate validity window")
	}
	if opts.Intermediates == nil {
		opts.Intermediates = x509.NewCertPool()
	} else {
		opts.Intermediates = opts.Intermediates.Clone()
	}
	for _, c := range allCerts {
		if !bytes.Equal(c.Raw, tsa.Raw) {
			opts.Intermediates.AddCert(c)
		}
	}
	s.addDSSIntermediates(opts.Intermediates, tsa)
	chains, err := tsa.Verify(opts)
	if err != nil {
		return nil, fmt.Errorf("gopdf: TSA certificate verification failed: %w", err)
	}
	chains, err = s.checkChainsRevocation(chains, opts.CurrentTime, ts.Raw)
	if err != nil {
		return nil, err
	}
	return chains, nil
}

func (s Signature) verifyTimestampCMS() (*x509.Certificate, []*x509.Certificate, *TimestampInfo, error) {
	if s.Timestamp == nil || len(s.Timestamp.Raw) == 0 {
		return nil, nil, nil, errors.New("gopdf: signature has no RFC 3161 timestamp")
	}
	var docGapBlob []byte
	if s.subFilter == "ETSI.RFC3161" {
		var err error
		docGapBlob, err = s.verifyByteRangeBinding()
		if err != nil {
			return nil, nil, nil, err
		}
		if !bytes.Equal(docGapBlob, s.Timestamp.Raw) {
			return nil, nil, nil, errors.New("gopdf: document timestamp does not match ByteRange /Contents gap")
		}
	}
	ts, sd, err := parseTimestampToken(s.Timestamp.Raw)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(sd.SignerInfos) != 1 {
		return nil, nil, nil, fmt.Errorf("gopdf: timestamp token must have exactly one SignerInfo, got %d", len(sd.SignerInfos))
	}
	si := sd.SignerInfos[0]
	tsa := findSignerCert(ts.Certificates, si.SID)
	if tsa == nil {
		return nil, nil, nil, errors.New("gopdf: TSA signing certificate matching SignerIdentifier not found in timestamp token")
	}

	// 1. Verify TSTInfo encapsulated content digest and TSA CMS signature.
	var tstOctets []byte
	if rest, err := asn1.Unmarshal(sd.EncapContentInfo.EContent.Bytes, &tstOctets); err != nil || len(rest) != 0 {
		return nil, nil, nil, errors.New("gopdf: malformed TSTInfo octet string")
	}
	hashAlg, newHash, err := cmsDigestHash(si.DigestAlgorithm.Algorithm)
	if err != nil {
		return nil, nil, nil, err
	}
	th := newHash()
	th.Write(tstOctets)
	tstDigest := th.Sum(nil)

	// RFC 5652 §5.3 mandates signedAttrs whenever eContentType != id-data.
	if len(si.SignedAttrs.FullBytes) == 0 {
		return nil, nil, nil, errors.New("gopdf: timestamp token missing mandatory CMS signed attributes")
	}
	signedForm := append([]byte(nil), si.SignedAttrs.FullBytes...)
	if signedForm[0] != 0xA0 {
		return nil, nil, nil, errors.New("gopdf: malformed timestamp signed attributes")
	}
	signedForm[0] = 0x31
	seqForm := append([]byte(nil), si.SignedAttrs.FullBytes...)
	seqForm[0] = 0x30
	var attrs []attribute
	if rest, err := asn1.Unmarshal(seqForm, &attrs); err != nil || len(rest) != 0 {
		return nil, nil, nil, errors.New("gopdf: malformed timestamp signed attributes")
	}
	var gotDigest []byte
	digestCount := 0
	contentTypeCount := 0
	signingCertV1Count := 0
	signingCertV2Count := 0
	for _, a := range attrs {
		switch {
		case a.Type.Equal(oidMessageDigest):
			digestCount++
			if rest, err := asn1.Unmarshal(a.Values.Bytes, &gotDigest); err != nil || len(rest) != 0 {
				return nil, nil, nil, errors.New("gopdf: malformed or multi-valued timestamp messageDigest attribute")
			}
		case a.Type.Equal(oidContentType):
			contentTypeCount++
			var ct asn1.ObjectIdentifier
			if rest, err := asn1.Unmarshal(a.Values.Bytes, &ct); err != nil || len(rest) != 0 {
				return nil, nil, nil, errors.New("gopdf: malformed or multi-valued timestamp contentType attribute")
			}
			if !ct.Equal(oidTSTInfo) {
				return nil, nil, nil, errors.New("gopdf: timestamp contentType attribute does not match id-ct-TSTInfo")
			}
		case a.Type.Equal(oidSigningCertV2):
			signingCertV2Count++
			var rawVal asn1.RawValue
			if rest, err := asn1.Unmarshal(a.Values.Bytes, &rawVal); err != nil || len(rest) != 0 {
				return nil, nil, nil, errors.New("gopdf: malformed or multi-valued timestamp signingCertificateV2 attribute")
			}
			if err := verifySigningCertificateV2Attr(rawVal.FullBytes, tsa); err != nil {
				return nil, nil, nil, err
			}
		case a.Type.Equal(oidSigningCertV1):
			signingCertV1Count++
			var rawVal asn1.RawValue
			if rest, err := asn1.Unmarshal(a.Values.Bytes, &rawVal); err != nil || len(rest) != 0 {
				return nil, nil, nil, errors.New("gopdf: malformed or multi-valued timestamp signingCertificate attribute")
			}
			if err := verifySigningCertificateV1Attr(rawVal.FullBytes, tsa); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	if digestCount != 1 {
		return nil, nil, nil, errors.New("gopdf: timestamp signed attributes must contain exactly one messageDigest")
	}
	if contentTypeCount != 1 {
		return nil, nil, nil, errors.New("gopdf: timestamp signed attributes must contain exactly one contentType")
	}
	if signingCertV1Count > 1 || signingCertV2Count > 1 {
		return nil, nil, nil, errors.New("gopdf: duplicate signingCertificate attribute in timestamp token")
	}
	if !bytes.Equal(gotDigest, tstDigest) {
		return nil, nil, nil, errors.New("gopdf: timestamp token TSTInfo digest mismatch")
	}
	signedMsg := signedForm
	sh := newHash()
	sh.Write(signedForm)
	signedDigest := sh.Sum(nil)

	if err := verifyCMSSignature(tsa.PublicKey, si.SignatureAlgorithm, hashAlg, signedDigest, signedMsg, si.Signature); err != nil {
		return nil, nil, nil, fmt.Errorf("gopdf: timestamp signature invalid: %w", err)
	}

	// 2. Verify MessageImprint binds the outer signature bytes (or document ByteRange).
	impHash := ts.DigestAlgorithm.New()
	if s.subFilter == "ETSI.RFC3161" {
		for i := 0; i < len(s.ByteRange); i += 2 {
			impHash.Write(s.r.data[s.ByteRange[i] : s.ByteRange[i]+s.ByteRange[i+1]])
		}
	} else {
		outerBlob := s.blob
		if s.r != nil {
			var err error
			outerBlob, err = s.verifyByteRangeBinding()
			if err != nil {
				return nil, nil, nil, err
			}
		}
		outer, err := parseCMSSignedData(outerBlob)
		if err != nil || len(outer.SignerInfos) != 1 {
			return nil, nil, nil, errors.New("gopdf: cannot extract outer signature bytes for timestamp imprint")
		}
		impHash.Write(outer.SignerInfos[0].Signature)
	}
	if !bytes.Equal(impHash.Sum(nil), ts.MessageImprint) {
		return nil, nil, nil, errors.New("gopdf: timestamp MessageImprint does not match signature")
	}
	return tsa, ts.Certificates, ts, nil
}
