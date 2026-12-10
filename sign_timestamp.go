package gopdf

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"math/big"
	"strings"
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

	imprintAlgOID asn1.ObjectIdentifier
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
	// Hash selects the MessageImprint and TSA digest algorithm (SHA256, SHA384,
	// SHA512, or ISO/TS 32001 SHA3_256/384/512; zero defaults to SHA256).
	Hash crypto.Hash
	// UsePSS signs RSA TSA tokens with RSASSA-PSS instead of PKCS#1 v1.5.
	UsePSS bool
}

func newHashForCrypto(h crypto.Hash) hash.Hash {
	switch h {
	case crypto.SHA1:
		return sha1.New()
	case crypto.SHA384:
		return sha512.New384()
	case crypto.SHA512:
		return sha512.New()
	case crypto.SHA3_256:
		return newSHA3_256()
	case crypto.SHA3_384:
		return newSHA3_384()
	case crypto.SHA3_512:
		return newSHA3_512()
	default:
		return sha256.New()
	}
}

// BuildTimestampToken creates a DER-encoded RFC 3161 TimeStampToken (CMS
// SignedData encapsulating TSTInfo with MessageImprint of message) completely
// locally without any network call. Supports SHA-256/384/512, ISO/TS 32001
// SHA-3-256/384/512, RSA (PKCS#1 v1.5 & PSS), ECDSA, Ed25519, and ISO/TS 32002
// elliptic curves (secp256k1, Brainpool, Ed448).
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

	hAlg := opts.Hash
	if hAlg == crypto.SHA1 {
		return nil, errors.New("gopdf: refusing to sign RFC 3161 timestamp with weak hash SHA-1")
	}
	switch hAlg {
	case crypto.SHA384, crypto.SHA512, crypto.SHA3_256, crypto.SHA3_384, crypto.SHA3_512:
	default:
		hAlg = crypto.SHA256
	}
	impOID, impSumFn := hashOIDAndFunc(hAlg)
	impAlgID := pkix.AlgorithmIdentifier{Algorithm: impOID}
	if !isSHA3Hash(hAlg) {
		impAlgID.Parameters = asn1.NullRawValue
	}

	imprint := impSumFn(message)
	tst := tstInfoASN1{
		Version: 1,
		Policy:  pol,
		MessageImprint: messageImprintASN1{
			HashAlgorithm: impAlgID,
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

	var isoCurve ISO32002Curve
	if k, ok := opts.Key.(*ISO32002Key); ok {
		isoCurve = k.Curve
	} else if pub, ok := parseISO32002PublicKey(opts.Certificate.RawSubjectPublicKeyInfo); ok {
		isoCurve = pub.Curve
	}

	cmsHash := hAlg
	cmsSumFn := impSumFn
	cmsDigOID := impOID
	if opts.Certificate.PublicKeyAlgorithm == x509.Ed25519 {
		cmsHash = crypto.SHA512
		cmsDigOID, cmsSumFn = hashOIDAndFunc(crypto.SHA512)
	} else if isoCurve == CurveEd448 {
		cmsDigOID = oidSHAKE256
		cmsSumFn = func(b []byte) []byte { return shake256(64, b) }
	}

	// Build SignedAttributes referencing oidTSTInfo, digest(tstBytes), and
	// RFC 3161 §2.4.2 / RFC 5816 mandatory id-aa-signingCertificateV2.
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
	mdVal, err := rawAttrVal(cmsSumFn(tstBytes))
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

	var (
		sig       []byte
		digestAlg pkix.AlgorithmIdentifier
		sigAlg    pkix.AlgorithmIdentifier
	)
	switch {
	case isoCurve == CurveEd448:
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHAKE256}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidEd448}
		sig, err = opts.Key.Sign(rand.Reader, signedForm, crypto.Hash(0))
	case opts.Certificate.PublicKeyAlgorithm == x509.ECDSA || isoCurve != 0:
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: cmsDigOID}
		if !isSHA3Hash(cmsHash) {
			digestAlg.Parameters = asn1.NullRawValue
		}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: ecdsaSigOID(cmsHash)}
		sig, err = opts.Key.Sign(rand.Reader, cmsSumFn(signedForm), cmsHash)
	case opts.Certificate.PublicKeyAlgorithm == x509.Ed25519:
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHA512}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidEd25519}
		sig, err = opts.Key.Sign(rand.Reader, signedForm, crypto.Hash(0))
	default:
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: cmsDigOID}
		if !isSHA3Hash(cmsHash) {
			digestAlg.Parameters = asn1.NullRawValue
		}
		if opts.UsePSS {
			mgfParam, mErr := asn1.Marshal(digestAlg)
			if mErr != nil {
				return nil, mErr
			}
			pssParams, mErr := asn1.Marshal(rsassaPSSParams{
				HashAlgorithm: digestAlg,
				MaskGenAlgorithm: pkix.AlgorithmIdentifier{
					Algorithm:  oidMGF1,
					Parameters: asn1.RawValue{FullBytes: mgfParam},
				},
				SaltLength: cmsHash.Size(),
			})
			if mErr != nil {
				return nil, mErr
			}
			sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: pssParams}}
			sig, err = opts.Key.Sign(rand.Reader, cmsSumFn(signedForm), &rsa.PSSOptions{
				SaltLength: rsa.PSSSaltLengthEqualsHash,
				Hash:       cmsHash,
			})
		} else if isSHA3Hash(cmsHash) {
			sigAlg = pkix.AlgorithmIdentifier{Algorithm: rsaSHA3SigOID(cmsHash)}
			di, mErr := buildSHA3DigestInfo(cmsHash, cmsSumFn(signedForm), false)
			if mErr != nil {
				return nil, mErr
			}
			sig, err = opts.Key.Sign(rand.Reader, di, crypto.Hash(0))
		} else {
			sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue}
			sig, err = opts.Key.Sign(rand.Reader, cmsSumFn(signedForm), cmsHash)
		}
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
	if _, err := asn1.Unmarshal(sd.EncapContentInfo.EContent.Bytes, &tstOctets); err != nil {
		return nil, nil, fmt.Errorf("gopdf: malformed TSTInfo octet string: %w", err)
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
	if tsa == nil && len(certs) > 0 {
		tsa = certs[0]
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
		imprintAlgOID:   tst.MessageImprint.HashAlgorithm.Algorithm,
	}, sd, nil
}

// VerifyTimestamp verifies the RFC 3161 timestamp attached to the signature:
// the token's own CMS signature verifies under its embedded TSA certificate,
// and its TSTInfo.MessageImprint matches the hash of the outer signature bytes
// (or the PDF ByteRange bytes for an ETSI.RFC3161 document timestamp).
func (s Signature) VerifyTimestamp() error {
	_, _, err := s.verifyTimestampCMS()
	return err
}

func certHasExtKeyUsage(cert *x509.Certificate, want x509.ExtKeyUsage) bool {
	if cert == nil {
		return false
	}
	for _, u := range cert.ExtKeyUsage {
		if u == want {
			return true
		}
	}
	return false
}

func vriKeyForBytes(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	sum := sha1.Sum(raw)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func (s Signature) dssCertsForTimestamp() []*x509.Certificate {
	if s.r == nil {
		return nil
	}
	dss := s.r.DSS()
	if dss == nil {
		return nil
	}
	var out []*x509.Certificate
	add := func(raws [][]byte) {
		for _, raw := range raws {
			if c, err := parseCertificateCompat(raw); err == nil {
				out = append(out, c)
			}
		}
	}
	add(dss.Certs)
	if vk := s.VRIKey(); vk != "" {
		if vri, ok := dss.VRI[vk]; ok {
			add(vri.Certs)
		}
	}
	if s.Timestamp != nil && len(s.Timestamp.Raw) > 0 {
		if tvk := vriKeyForBytes(s.Timestamp.Raw); tvk != "" && tvk != s.VRIKey() {
			if vri, ok := dss.VRI[tvk]; ok {
				add(vri.Certs)
			}
		}
	}
	return out
}

// VerifyTimestampWith verifies the timestamp cryptographically (as
// VerifyTimestamp does) and validates the TSA certificate chain strictly
// offline against opts.Roots. opts.Roots must be an explicit, non-nil
// *x509.CertPool; nil roots and OS-backed system pools are refused so
// verification never delegates to platform verifiers that may perform
// outbound network fetches.
func (s Signature) VerifyTimestampWith(opts x509.VerifyOptions) ([][]*x509.Certificate, error) {
	if err := checkOfflineVerifyRoots(opts.Roots); err != nil {
		return nil, err
	}
	tsa, allCerts, err := s.verifyTimestampCMS()
	if err != nil {
		return nil, err
	}
	if err := checkLeafSigningKeyUsage(tsa); err != nil {
		return nil, err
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
	for _, c := range s.dssCertsForTimestamp() {
		if !bytes.Equal(c.Raw, tsa.Raw) {
			opts.Intermediates.AddCert(c)
		}
	}
	if len(opts.KeyUsages) == 0 {
		opts.KeyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping}
		if !certHasExtKeyUsage(tsa, x509.ExtKeyUsageTimeStamping) {
			return nil, errors.New("gopdf: TSA certificate lacks required id-kp-timeStamping extended key usage")
		}
	}
	chains, err := tsa.Verify(opts)
	if err != nil {
		return nil, fmt.Errorf("gopdf: TSA certificate verification failed: %w", err)
	}
	if status, revErr := s.CheckRevocation(chains, opts.CurrentTime); status == RevocationRevoked {
		return nil, revErr
	}
	return chains, nil
}

// VerifyTimestampChain verifies the RFC 3161 timestamp and builds/validates the
// TSA certificate chain completely offline against roots and intermediates,
// supporting both standard CAs and ISO/TS 32002 CAs (secp256k1, Brainpool, Ed448).
func (s Signature) VerifyTimestampChain(roots, intermediates []*x509.Certificate, at time.Time) ([][]*x509.Certificate, error) {
	if len(roots) == 0 {
		return nil, errors.New("gopdf: VerifyTimestampChain requires at least one trusted root certificate")
	}
	tsa, allCerts, err := s.verifyTimestampCMS()
	if err != nil {
		return nil, err
	}
	if err := checkLeafSigningKeyUsage(tsa); err != nil {
		return nil, err
	}
	// RFC 3161 §2.3 requires id-kp-timeStamping EKU on the TSA certificate.
	// Tolerate EKU-less certificates only for pure ISO/TS 32002 leaf certificates
	// generated without extensions (e.g. BuildISO32002Certificate), while still
	// rejecting any certificate carrying a non-TSA EKU (including ExtKeyUsageAny).
	if len(tsa.ExtKeyUsage) > 0 || len(tsa.UnknownExtKeyUsage) > 0 {
		if !certHasExtKeyUsage(tsa, x509.ExtKeyUsageTimeStamping) {
			return nil, errors.New("gopdf: TSA certificate lacks required id-kp-timeStamping extended key usage")
		}
	} else if !isISO32002Cert(tsa) {
		return nil, errors.New("gopdf: TSA certificate lacks required id-kp-timeStamping extended key usage")
	}
	combinedInter := append([]*x509.Certificate(nil), intermediates...)
	for _, c := range allCerts {
		if !bytes.Equal(c.Raw, tsa.Raw) {
			combinedInter = append(combinedInter, c)
		}
	}
	for _, c := range s.dssCertsForTimestamp() {
		if !bytes.Equal(c.Raw, tsa.Raw) {
			combinedInter = append(combinedInter, c)
		}
	}
	chains, err := verifyCertChainCompatOpts(tsa, roots, combinedInter, at, []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping})
	if err != nil {
		return nil, err
	}
	if status, revErr := s.CheckRevocation(chains, at); status == RevocationRevoked {
		return nil, revErr
	}
	return chains, nil
}

func (s Signature) verifyTimestampCMS() (*x509.Certificate, []*x509.Certificate, error) {
	if s.Timestamp == nil || len(s.Timestamp.Raw) == 0 {
		return nil, nil, errors.New("gopdf: signature has no RFC 3161 timestamp")
	}
	ts, sd, err := parseTimestampToken(s.Timestamp.Raw)
	if err != nil {
		return nil, nil, err
	}
	if len(sd.SignerInfos) != 1 {
		return nil, nil, fmt.Errorf("gopdf: timestamp token must contain exactly one SignerInfo (got %d)", len(sd.SignerInfos))
	}
	si := sd.SignerInfos[0]
	if ts.TSA == nil {
		return nil, nil, errors.New("gopdf: timestamp token carries no TSA certificate")
	}

	// 1. Verify TSTInfo encapsulated content digest and TSA CMS signature.
	var tstOctets []byte
	if rest, err := asn1.Unmarshal(sd.EncapContentInfo.EContent.Bytes, &tstOctets); err != nil || len(rest) != 0 {
		return nil, nil, fmt.Errorf("gopdf: malformed TSTInfo octet string: %v", err)
	}
	hashAlg, newHash, err := cmsDigestHash(si.DigestAlgorithm.Algorithm)
	if err != nil {
		return nil, nil, err
	}
	th := newHash()
	th.Write(tstOctets)
	tstDigest := th.Sum(nil)

	var signedMsg, signedDigest []byte
	if len(si.SignedAttrs.FullBytes) > 0 {
		signedForm := append([]byte(nil), si.SignedAttrs.FullBytes...)
		if signedForm[0] != 0xA0 {
			return nil, nil, errors.New("gopdf: malformed timestamp signed attributes")
		}
		signedForm[0] = 0x31
		seqForm := append([]byte(nil), si.SignedAttrs.FullBytes...)
		seqForm[0] = 0x30
		var attrs []attribute
		if rest, err := asn1.Unmarshal(seqForm, &attrs); err != nil || len(rest) != 0 {
			return nil, nil, fmt.Errorf("gopdf: malformed timestamp signed attributes: %v", err)
		}
		var gotDigest []byte
		digestCount := 0
		contentTypeCount := 0
		for _, a := range attrs {
			switch {
			case a.Type.Equal(oidMessageDigest):
				digestCount++
				if rest, err := asn1.Unmarshal(a.Values.Bytes, &gotDigest); err != nil || len(rest) != 0 {
					return nil, nil, errors.New("gopdf: malformed or multi-valued timestamp messageDigest attribute")
				}
			case a.Type.Equal(oidContentType):
				contentTypeCount++
				var ct asn1.ObjectIdentifier
				if rest, err := asn1.Unmarshal(a.Values.Bytes, &ct); err != nil || len(rest) != 0 {
					return nil, nil, errors.New("gopdf: malformed or multi-valued timestamp contentType attribute")
				}
				if !ct.Equal(oidTSTInfo) {
					return nil, nil, errors.New("gopdf: timestamp contentType attribute does not match id-ct-TSTInfo")
				}
			case a.Type.Equal(oidSigningCertV2):
				if err := verifySigningCertificateV2Attr(a.Values.Bytes, ts.TSA); err != nil {
					return nil, nil, err
				}
			case a.Type.Equal(oidSigningCertV1):
				if err := verifySigningCertificateV1Attr(a.Values.Bytes, ts.TSA); err != nil {
					return nil, nil, err
				}
			}
		}
		if digestCount != 1 {
			return nil, nil, errors.New("gopdf: timestamp signed attributes must contain exactly one messageDigest")
		}
		if contentTypeCount != 1 {
			return nil, nil, errors.New("gopdf: timestamp signed attributes must contain exactly one contentType")
		}
		if !bytes.Equal(gotDigest, tstDigest) {
			return nil, nil, errors.New("gopdf: timestamp token TSTInfo digest mismatch")
		}
		signedMsg = signedForm
		sh := newHash()
		sh.Write(signedForm)
		signedDigest = sh.Sum(nil)
	} else {
		signedMsg = tstOctets
		signedDigest = tstDigest
	}
	if err := verifyCMSSignatureWithSPKI(ts.TSA.PublicKey, ts.TSA.RawSubjectPublicKeyInfo, si.SignatureAlgorithm, hashAlg, signedDigest, signedMsg, si.Signature); err != nil {
		return nil, nil, fmt.Errorf("gopdf: timestamp signature invalid: %w", err)
	}

	// 2. Verify MessageImprint binds the outer signature bytes (or document ByteRange).
	// Resolve the exact hash constructor from the TSTInfo OID so SHA-1, SHA-2,
	// SHA-3, and SHAKE256 are all hashed with their true algorithm.
	var impHash hash.Hash
	if len(ts.imprintAlgOID) > 0 {
		_, impNewHash, err := cmsDigestHash(ts.imprintAlgOID)
		if err != nil {
			return nil, nil, err
		}
		impHash = impNewHash()
	} else if ts.DigestAlgorithm != 0 {
		impHash = newHashForCrypto(ts.DigestAlgorithm)
	} else {
		return nil, nil, errors.New("gopdf: timestamp MessageImprint has unsupported digest algorithm")
	}
	if s.subFilter == "ETSI.RFC3161" {
		if s.r == nil {
			return nil, nil, errors.New("gopdf: signature not bound to document")
		}
		if err := s.validateByteRange(); err != nil {
			return nil, nil, err
		}
		if err := s.r.writeByteRangeTo(impHash, s.ByteRange); err != nil {
			return nil, nil, err
		}
	} else {
		outer, err := parseCMSSignedData(s.blob)
		if err != nil || len(outer.SignerInfos) == 0 {
			return nil, nil, errors.New("gopdf: cannot extract outer signature bytes for timestamp imprint")
		}
		impHash.Write(outer.SignerInfos[0].Signature)
	}
	if !bytes.Equal(impHash.Sum(nil), ts.MessageImprint) {
		return nil, nil, errors.New("gopdf: timestamp MessageImprint does not match signature")
	}
	return ts.TSA, ts.Certificates, nil
}
