package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"math"
	"math/big"
	"sort"
	"time"
)

// Pure-Go offline revocation checking (X.509 CRLs and RFC 6960 OCSP responses
// embedded in /DSS and /DSS /VRI) and post-signature /DocMDP & /FieldMDP
// compliance auditing (ISO 32000-1 §12.8.2, ISO 32000-2 §12.8.4.3).
//
// Zero network I/O: all validation material is read strictly from the local PDF.

// ErrCertificateRevoked is returned when a verified local CRL or OCSP response
// in /DSS marks a certificate in the signature's chain as revoked.
var ErrCertificateRevoked = errors.New("gopdf: certificate is revoked according to embedded /DSS revocation data")

// RevocationStatus summarizes the offline revocation state found in /DSS.
type RevocationStatus string

const (
	RevocationUnknown RevocationStatus = "unknown"
	RevocationGood    RevocationStatus = "good"
	RevocationRevoked RevocationStatus = "revoked"
)

var (
	oidOCSPBasic                = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 48, 1, 1}
	oidRevocationValues         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 2, 24}
	oidAdbeRevocationInfoArchiv = asn1.ObjectIdentifier{1, 2, 840, 113583, 1, 1, 8}
)

// RFC 6960 ASN.1 structures for offline OCSP response verification.
type ocspResponse struct {
	Status        asn1.Enumerated
	ResponseBytes ocspResponseBytes `asn1:"explicit,tag:0,optional"`
}

type ocspResponseBytes struct {
	ResponseType asn1.ObjectIdentifier
	Response     []byte
}

type ocspBasicResponse struct {
	TBSResponseData    asn1.RawValue
	SignatureAlgorithm pkix.AlgorithmIdentifier
	Signature          asn1.BitString
	Certs              []asn1.RawValue `asn1:"explicit,tag:0,optional"`
}

type ocspTBSResponseData struct {
	Version     int `asn1:"optional,explicit,default:0,tag:0"`
	ResponderID asn1.RawValue
	ProducedAt  time.Time `asn1:"generalized"`
	Responses   []ocspSingleResponse
	Extensions  []pkix.Extension `asn1:"optional,explicit,tag:1"`
}

type ocspSingleResponse struct {
	CertID           ocspCertID
	CertStatus       asn1.RawValue
	ThisUpdate       time.Time        `asn1:"generalized"`
	NextUpdate       time.Time        `asn1:"generalized,explicit,optional,tag:0"`
	SingleExtensions []pkix.Extension `asn1:"explicit,optional,tag:1"`
}

type ocspCertID struct {
	HashAlgorithm  pkix.AlgorithmIdentifier
	IssuerNameHash []byte
	IssuerKeyHash  []byte
	SerialNumber   *big.Int
}

type ocspRevokedInfo struct {
	RevocationTime   time.Time       `asn1:"generalized"`
	RevocationReason asn1.Enumerated `asn1:"explicit,optional,tag:0"`
}

// CheckRevocation inspects X.509 CRLs and RFC 6960 OCSP responses stored
// locally in the document's /DSS (and /VRI), CMS SignedData.CRLs, CAdES
// id-aa-ets-revocationValues, and adbe-revocationInfoArchival attributes
// against the verified certificate chains. It never performs any network I/O.
func (s Signature) CheckRevocation(chains [][]*x509.Certificate, at time.Time) (RevocationStatus, error) {
	if s.r == nil || len(chains) == 0 {
		return RevocationUnknown, nil
	}
	var crls, ocsps [][]byte
	if dss := s.r.DSS(); dss != nil {
		crls = append(crls, dss.CRLs...)
		ocsps = append(ocsps, dss.OCSPs...)
		if vri, ok := dss.VRI[s.VRIKey()]; ok {
			crls = append(crls, vri.CRLs...)
			ocsps = append(ocsps, vri.OCSPs...)
		}
		if s.Timestamp != nil && len(s.Timestamp.Raw) > 0 {
			if tvk := vriKeyForBytes(s.Timestamp.Raw); tvk != "" && tvk != s.VRIKey() {
				if vri, ok := dss.VRI[tvk]; ok {
					crls = append(crls, vri.CRLs...)
					ocsps = append(ocsps, vri.OCSPs...)
				}
			}
		}
	}
	if len(s.blob) > 0 {
		cmsCRLs, cmsOCSPs := extractCMSRevocationData(s.blob)
		crls = append(crls, cmsCRLs...)
		ocsps = append(ocsps, cmsOCSPs...)
	}
	if s.Timestamp != nil && len(s.Timestamp.Raw) > 0 && !bytes.Equal(s.Timestamp.Raw, s.blob) {
		tsCRLs, tsOCSPs := extractCMSRevocationData(s.Timestamp.Raw)
		crls = append(crls, tsCRLs...)
		ocsps = append(ocsps, tsOCSPs...)
	}
	if len(crls) == 0 && len(ocsps) == 0 {
		return RevocationUnknown, nil
	}
	// Never trust unverified unsigned attributes (such as an unverified
	// timestamp token) or self-claimed /M dates as the revocation check time:
	// an attacker could forge a backdated unsigned timestamp before revocation.
	// Callers wishing to evaluate revocation at a trusted timestamp's GenTime
	// should verify the timestamp chain first and pass GenTime explicitly.
	if at.IsZero() {
		at = time.Now()
	}

	chain := chains[0]
	if len(chain) == 0 {
		return RevocationUnknown, nil
	}
	// Determine every certificate-issuer pair to evaluate: all non-root
	// certificates in the chain (or the single self-signed cert when len==1).
	// RevocationGood is returned only when EVERY evaluated certificate has fresh,
	// verified non-revocation proof; any revoked certificate anywhere in the
	// chain immediately returns RevocationRevoked.
	checkLimit := len(chain) - 1
	if len(chain) == 1 {
		checkLimit = 1
	}
	checked := 0
	allGood := true
	for idx := 0; idx < checkLimit; idx++ {
		cert := chain[idx]
		if cert == nil {
			continue
		}
		var issuer *x509.Certificate
		if idx+1 < len(chain) {
			issuer = chain[idx+1]
		} else if bytes.Equal(cert.RawIssuer, cert.RawSubject) {
			issuer = cert
		}
		if issuer == nil {
			continue
		}
		checked++
		certGood := false
		// 1. Check embedded CRLs (supporting both standard and ISO/TS 32002 / SHA-3 CAs).
		for _, rawCRL := range crls {
			rl, err := x509.ParseRevocationList(rawCRL)
			if err != nil {
				continue
			}
			if err := verifyCRLSignatureCompat(rl, issuer); err != nil {
				continue
			}
			for _, rev := range rl.RevokedCertificateEntries {
				if rev.SerialNumber != nil && cert.SerialNumber != nil &&
					rev.SerialNumber.Cmp(cert.SerialNumber) == 0 &&
					!rev.RevocationTime.After(at) {
					return RevocationRevoked, fmt.Errorf("%w: certificate %s revoked by CRL at %s",
						ErrCertificateRevoked, cert.Subject.CommonName, rev.RevocationTime.UTC().Format(time.RFC3339))
				}
			}
			// A CRL proves non-revocation at time at only when at falls within
			// its [ThisUpdate, NextUpdate] validity window (RFC 5280 §6.3.3).
			if !rl.ThisUpdate.IsZero() && !at.Before(rl.ThisUpdate) &&
				!rl.NextUpdate.IsZero() && !at.After(rl.NextUpdate) {
				certGood = true
			}
		}
		// 2. Check embedded RFC 6960 BasicOCSPResponses.
		for _, rawOCSP := range ocsps {
			st, revTime, ok := checkOCSPResponse(rawOCSP, cert, issuer, at)
			if !ok {
				continue
			}
			if st == RevocationRevoked && (revTime.IsZero() || !revTime.After(at)) {
				return RevocationRevoked, fmt.Errorf("%w: certificate %s revoked by OCSP",
					ErrCertificateRevoked, cert.Subject.CommonName)
			}
			if st == RevocationGood {
				certGood = true
			}
		}
		if !certGood {
			allGood = false
		}
	}
	if checked > 0 && allGood {
		return RevocationGood, nil
	}
	return RevocationUnknown, nil
}

// verifyCRLSignatureCompat verifies an X.509 CRL signature under issuer,
// enforcing issuer DN match and KeyUsageCRLSign while supporting both standard
// crypto/x509 keys and ISO/TS 32002 / SHA-3 CAs.
func verifyCRLSignatureCompat(rl *x509.RevocationList, issuer *x509.Certificate) error {
	if rl == nil || issuer == nil {
		return errors.New("gopdf: nil CRL or issuer")
	}
	if !bytes.Equal(rl.RawIssuer, issuer.RawSubject) {
		return errors.New("gopdf: CRL issuer does not match certificate issuer")
	}
	if issuer.KeyUsage != 0 && issuer.KeyUsage&x509.KeyUsageCRLSign == 0 {
		return x509.ConstraintViolationError{}
	}
	var rawCRL struct {
		TBS       asn1.RawValue
		SigAlg    pkix.AlgorithmIdentifier
		Signature asn1.BitString
	}
	if _, err := asn1.Unmarshal(rl.Raw, &rawCRL); err != nil {
		return err
	}
	if !isISO32002Cert(issuer) && !isSHA3OrEd448SigAlg(rawCRL.SigAlg) {
		err := rl.CheckSignatureFrom(issuer)
		if err == nil {
			return nil
		}
		if !errors.Is(err, x509.ErrUnsupportedAlgorithm) {
			return err
		}
	}
	return verifyOCSPSignatureWithSPKI(issuer.PublicKey, issuer.RawSubjectPublicKeyInfo,
		rawCRL.SigAlg, rl.RawTBSRevocationList, rl.Signature)
}

// extractCMSRevocationData pulls embedded DER CRLs and OCSP responses from
// CMS SignedData.CRLs, CAdES id-aa-ets-revocationValues unsigned attributes,
// and Adobe adbe-revocationInfoArchival signed attributes.
func extractCMSRevocationData(blob []byte) (crls, ocsps [][]byte) {
	sd, err := parseCMSSignedData(blob)
	if err != nil {
		return nil, nil
	}
	if len(sd.CRLs.Bytes) > 0 {
		rest := sd.CRLs.Bytes
		for len(rest) > 0 {
			var elem asn1.RawValue
			next, err := asn1.Unmarshal(rest, &elem)
			if err != nil {
				break
			}
			rest = next
			if elem.Class == asn1.ClassUniversal && elem.Tag == asn1.TagSequence {
				crls = append(crls, elem.FullBytes)
			}
		}
	}
	if len(sd.SignerInfos) == 0 {
		return crls, ocsps
	}
	si := sd.SignerInfos[0]
	parseAttrSet := func(raw []byte) {
		if len(raw) < 2 {
			return
		}
		seq := append([]byte(nil), raw...)
		seq[0] = 0x30
		var attrs []attribute
		if _, err := asn1.Unmarshal(seq, &attrs); err != nil {
			return
		}
		for _, a := range attrs {
			if a.Type.Equal(oidRevocationValues) || a.Type.Equal(oidAdbeRevocationInfoArchiv) {
				var rv struct {
					CRLs  []asn1.RawValue `asn1:"explicit,optional,tag:0"`
					OCSPs []asn1.RawValue `asn1:"explicit,optional,tag:1"`
				}
				if _, err := asn1.Unmarshal(a.Values.Bytes, &rv); err == nil {
					for _, c := range rv.CRLs {
						if c.Class == asn1.ClassUniversal && c.Tag == asn1.TagSequence {
							crls = append(crls, c.FullBytes)
						}
					}
					for _, o := range rv.OCSPs {
						if o.Class == asn1.ClassUniversal && o.Tag == asn1.TagSequence {
							ocsps = append(ocsps, o.FullBytes)
						}
					}
				}
			}
		}
	}
	parseAttrSet(si.UnsignedAttrs.FullBytes)
	parseAttrSet(si.SignedAttrs.FullBytes)
	return crls, ocsps
}

func ocspResponderIDMatches(rid asn1.RawValue, c *x509.Certificate) bool {
	if c == nil || rid.Class != asn1.ClassContextSpecific {
		return false
	}
	switch rid.Tag {
	case 1: // byName [1] Name
		return bytes.Equal(rid.Bytes, c.RawSubject)
	case 2: // byKey [2] KeyHash (OCTET STRING of SHA-1 of SubjectPublicKey BIT STRING)
		var keyHash []byte
		if rest, err := asn1.Unmarshal(rid.Bytes, &keyHash); err != nil || len(rest) != 0 {
			return false
		}
		var spki struct {
			Alg pkix.AlgorithmIdentifier
			Key asn1.BitString
		}
		if _, err := asn1.Unmarshal(c.RawSubjectPublicKeyInfo, &spki); err != nil {
			return false
		}
		sum := sha1.Sum(spki.Key.Bytes)
		return bytes.Equal(sum[:], keyHash)
	default:
		return false
	}
}

func checkOCSPResponse(der []byte, cert, issuer *x509.Certificate, at time.Time) (RevocationStatus, time.Time, bool) {
	if cert == nil || issuer == nil {
		return RevocationUnknown, time.Time{}, false
	}
	var basic ocspBasicResponse
	var resp ocspResponse
	if _, err := asn1.Unmarshal(der, &resp); err == nil && resp.Status == 0 &&
		resp.ResponseBytes.ResponseType.Equal(oidOCSPBasic) && len(resp.ResponseBytes.Response) > 0 {
		if _, err := asn1.Unmarshal(resp.ResponseBytes.Response, &basic); err != nil {
			return RevocationUnknown, time.Time{}, false
		}
	} else {
		// CAdES id-aa-ets-revocationValues embeds bare BasicOCSPResponse directly.
		if _, err := asn1.Unmarshal(der, &basic); err != nil || len(basic.TBSResponseData.FullBytes) == 0 {
			return RevocationUnknown, time.Time{}, false
		}
	}

	var tbs ocspTBSResponseData
	if _, err := asn1.Unmarshal(basic.TBSResponseData.FullBytes, &tbs); err != nil {
		return RevocationUnknown, time.Time{}, false
	}
	if at.IsZero() {
		at = time.Now()
	}

	// Build candidate responders authorized to sign this OCSP response and
	// matching tbs.ResponderID (RFC 6960 §4.2.2.2): the issuer itself, or a
	// delegated OCSP responder certificate issued by issuer (including ISO/TS
	// 32002 / SHA-3 CAs) that is valid at both `at` and `tbs.ProducedAt`.
	var candidates []*x509.Certificate
	seenCand := make(map[string]bool)
	if ocspResponderIDMatches(tbs.ResponderID, issuer) {
		candidates = append(candidates, issuer)
		seenCand[string(issuer.Raw)] = true
	}
	for _, rawCert := range basic.Certs {
		rc, err := parseCertificateCompat(rawCert.FullBytes)
		if err != nil || seenCand[string(rc.Raw)] {
			continue
		}
		if !ocspResponderIDMatches(tbs.ResponderID, rc) {
			continue
		}
		if at.Before(rc.NotBefore) || at.After(rc.NotAfter) {
			continue
		}
		if !tbs.ProducedAt.IsZero() && (tbs.ProducedAt.Before(rc.NotBefore) || tbs.ProducedAt.After(rc.NotAfter)) {
			continue
		}
		if len(rc.UnhandledCriticalExtensions) > 0 {
			continue
		}
		if !certHasExtKeyUsage(rc, x509.ExtKeyUsageOCSPSigning) {
			continue
		}
		if err := checkLeafSigningKeyUsage(rc); err != nil {
			continue
		}
		if !bytes.Equal(rc.RawIssuer, issuer.RawSubject) {
			continue
		}
		if err := verifyCertSignatureCompat(rc, issuer); err != nil {
			continue
		}
		seenCand[string(rc.Raw)] = true
		candidates = append(candidates, rc)
	}
	verified := false
	for _, cand := range candidates {
		if err := verifyOCSPSignatureWithSPKI(cand.PublicKey, cand.RawSubjectPublicKeyInfo, basic.SignatureAlgorithm, basic.TBSResponseData.FullBytes, basic.Signature.Bytes); err == nil {
			verified = true
			break
		}
	}
	if !verified {
		return RevocationUnknown, time.Time{}, false
	}

	for _, sr := range tbs.Responses {
		if !ocspCertIDMatches(sr.CertID, cert, issuer) {
			continue
		}
		// CertStatus CHOICE: [0] IMPLICIT NULL (good), [1] IMPLICIT RevokedInfo, [2] IMPLICIT NULL (unknown)
		if sr.CertStatus.Class == asn1.ClassContextSpecific {
			switch sr.CertStatus.Tag {
			case 0:
				// RFC 6960 §4.2.2.1: a "good" response is only valid if at is
				// within [ThisUpdate, NextUpdate] (or within 24h of ThisUpdate
				// when NextUpdate is omitted).
				if sr.ThisUpdate.IsZero() || at.Before(sr.ThisUpdate) {
					continue
				}
				if !sr.NextUpdate.IsZero() {
					if at.After(sr.NextUpdate) {
						continue
					}
				} else if at.Sub(sr.ThisUpdate) > 24*time.Hour {
					continue
				}
				return RevocationGood, time.Time{}, true
			case 1:
				var ri ocspRevokedInfo
				seq := append([]byte(nil), sr.CertStatus.FullBytes...)
				seq[0] = 0x30
				_, _ = asn1.Unmarshal(seq, &ri)
				return RevocationRevoked, ri.RevocationTime, true
			case 2:
				return RevocationUnknown, time.Time{}, true
			}
		}
	}
	return RevocationUnknown, time.Time{}, false
}

func ocspCertIDMatches(id ocspCertID, cert, issuer *x509.Certificate) bool {
	if id.SerialNumber == nil || cert.SerialNumber == nil || id.SerialNumber.Cmp(cert.SerialNumber) != 0 {
		return false
	}
	_, newHash, err := cmsDigestHash(id.HashAlgorithm.Algorithm)
	if err != nil {
		return false
	}
	hName := newHash()
	hName.Write(issuer.RawSubject)
	if !bytes.Equal(hName.Sum(nil), id.IssuerNameHash) {
		return false
	}
	// RFC 6960 §4.1.1: issuerKeyHash is the hash of the BIT STRING value of
	// SubjectPublicKeyInfo (excluding tag, length, and unused-bits byte).
	var spki struct {
		Alg pkix.AlgorithmIdentifier
		Key asn1.BitString
	}
	if _, err := asn1.Unmarshal(issuer.RawSubjectPublicKeyInfo, &spki); err != nil {
		return false
	}
	hKey := newHash()
	hKey.Write(spki.Key.Bytes)
	return bytes.Equal(hKey.Sum(nil), id.IssuerKeyHash)
}

func verifyOCSPSignature(pub any, alg pkix.AlgorithmIdentifier, tbs, sig []byte) error {
	return verifyOCSPSignatureWithSPKI(pub, nil, alg, tbs, sig)
}

func verifyOCSPSignatureWithSPKI(pub any, rawSPKI []byte, alg pkix.AlgorithmIdentifier, tbs, sig []byte) error {
	oid := alg.Algorithm
	switch {
	case oid.Equal(oidEd25519):
		edPub, ok := pub.(ed25519.PublicKey)
		if !ok || !ed25519.Verify(edPub, tbs, sig) {
			return errors.New("invalid Ed25519 OCSP signature")
		}
		return nil
	case oid.Equal(oidEd448):
		isoPub, ok := parseISO32002PublicKey(rawSPKI)
		if !ok || isoPub.Curve != CurveEd448 || !isoPub.Verify(tbs, sig) {
			return errors.New("invalid Ed448 OCSP signature")
		}
		return nil
	case oid.Equal(oidRSASSAPSS):
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("non-RSA OCSP responder key")
		}
		pssHash, saltLen, err := parseRSAPSSParams(alg)
		if err != nil {
			return err
		}
		d := hashBytes(pssHash, tbs)
		return verifyRSAPSS(rsaPub, pssHash, saltLen, d, sig)
	case oid.Equal(oidSHA1WithRSA), oid.Equal(oidSHA256WithRSA), oid.Equal(oidSHA384WithRSA), oid.Equal(oidSHA512WithRSA),
		oid.Equal(oidSHA3_256WithRSA), oid.Equal(oidSHA3_384WithRSA), oid.Equal(oidSHA3_512WithRSA):
		hAlg := sigAlgHash(oid)
		d := hashBytes(hAlg, tbs)
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("non-RSA OCSP responder key")
		}
		if isSHA3Hash(hAlg) {
			return verifyRSAPKCS1v15SHA3(rsaPub, hAlg, d, sig)
		}
		return rsa.VerifyPKCS1v15(rsaPub, hAlg, d, sig)
	case oid.Equal(oidECDSAWithSHA1), oid.Equal(oidECDSAWithSHA256), oid.Equal(oidECDSAWithSHA384), oid.Equal(oidECDSAWithSHA512),
		oid.Equal(oidECDSAWithSHA3_256), oid.Equal(oidECDSAWithSHA3_384), oid.Equal(oidECDSAWithSHA3_512):
		hAlg := sigAlgHash(oid)
		d := hashBytes(hAlg, tbs)
		if ecPub, ok := pub.(*ecdsa.PublicKey); ok {
			if !ecdsa.VerifyASN1(ecPub, d, sig) {
				return errors.New("invalid ECDSA OCSP signature")
			}
			return nil
		}
		if isoPub, ok := parseISO32002PublicKey(rawSPKI); ok && isoPub.Curve != CurveEd448 {
			if !isoPub.Verify(d, sig) {
				return errors.New("invalid ISO/TS 32002 ECDSA OCSP signature")
			}
			return nil
		}
		return errors.New("non-ECDSA OCSP responder key")
	}
	return fmt.Errorf("unsupported OCSP signature algorithm %v", oid)
}

func hashBytes(h crypto.Hash, data []byte) []byte {
	switch h {
	case crypto.SHA1:
		s := sha1.Sum(data)
		return s[:]
	case crypto.SHA384:
		s := sha512.Sum384(data)
		return s[:]
	case crypto.SHA512:
		s := sha512.Sum512(data)
		return s[:]
	case crypto.SHA3_256:
		return sumSHA3_256(data)
	case crypto.SHA3_384:
		return sumSHA3_384(data)
	case crypto.SHA3_512:
		return sumSHA3_512(data)
	default:
		s := sha256.Sum256(data)
		return s[:]
	}
}

// --- Post-Signature Incremental Update / MDP Compliance Audit ---

// MDPViolation describes a post-signature incremental update that violated
// /DocMDP, /FieldMDP, or page-content integrity (including shadow-attack edits).
type MDPViolation struct {
	Code    string
	Message string
	Page    int // 0-based page index, or -1 for document-level violations
}

// VerifyIncrementalChanges compares the signed revision covered by s against
// the final document state, reporting any unauthorized post-signature edits
// under /DocMDP (ISO 32000-1 §12.8.2.2) and /FieldMDP (§12.8.2.4).
func (s Signature) VerifyIncrementalChanges() ([]MDPViolation, error) {
	if s.r == nil {
		return nil, errors.New("gopdf: signature is not bound to a document")
	}
	if err := s.validateByteRange(); err != nil {
		return nil, err
	}
	if s.CoversWholeFile {
		return nil, nil
	}
	signedEnd := int64(s.ByteRange[2]) + int64(s.ByteRange[3])
	if signedEnd <= 0 || signedEnd > s.r.fileSize() {
		return nil, errors.New("gopdf: signature byte range out of bounds")
	}
	prev, err := openRevisionReader(s.r, signedEnd)
	if err != nil {
		return nil, fmt.Errorf("gopdf: parse signed revision: %w", err)
	}

	var out []MDPViolation
	// 1. Page count, page geometry, page content streams, and referenced
	// /Resources (Form XObjects, Images, Fonts, etc.) must never change.
	if prev.NumPages() != s.r.NumPages() {
		out = append(out, MDPViolation{
			Code:    "PAGE_COUNT_CHANGED",
			Message: fmt.Sprintf("page count changed after signing (%d -> %d)", prev.NumPages(), s.r.NumPages()),
			Page:    -1,
		})
	} else {
		for i := 0; i < prev.NumPages(); i++ {
			p0, p1 := prev.pages[i], s.r.pages[i]
			if p0.mediaBox != p1.mediaBox || !cropBoxEqual(p0.cropBox, p1.cropBox) ||
				p0.rotate != p1.rotate || p0.userUnit != p1.userUnit {
				out = append(out, MDPViolation{
					Code:    "PAGE_GEOMETRY_MODIFIED",
					Message: fmt.Sprintf("page %d geometry (/MediaBox, /CropBox, /Rotate, or /UserUnit) was modified after signing", i+1),
					Page:    i,
				})
			}
			c0, _ := prev.pageContent(p0.dict)
			c1, _ := s.r.pageContent(p1.dict)
			if !bytes.Equal(c0, c1) {
				out = append(out, MDPViolation{
					Code:    "PAGE_CONTENT_MODIFIED",
					Message: fmt.Sprintf("page %d content stream was modified after signing", i+1),
					Page:    i,
				})
			}
			if hashPDFValue(prev, p0.resources) != hashPDFValue(s.r, p1.resources) {
				out = append(out, MDPViolation{
					Code:    "PAGE_RESOURCES_MODIFIED",
					Message: fmt.Sprintf("page %d /Resources (XObjects, Fonts, or graphics resources) were modified after signing", i+1),
					Page:    i,
				})
			}
		}
	}

	// 2. Compare form fields (additions, modifications, AND deletions) against
	// /DocMDP and /FieldMDP rules.
	prevFields := make(map[string]FormField)
	for _, f := range prev.FormFields() {
		prevFields[f.Name] = f
	}
	currFields := make(map[string]FormField)
	for _, f := range s.r.FormFields() {
		currFields[f.Name] = f
	}
	// Signature fields that carry a signature: only these are co-signatures
	// or document timestamps. An empty signature field is a field like any
	// other, and with an appearance of its own it draws over the page.
	signedFields := make(map[string]bool)
	for _, w := range s.r.formWidgets() {
		if w.field.Type == FieldSignature {
			if _, ok := s.r.resolve(w.fieldD["V"]).(Dict); ok {
				signedFields[w.field.Name] = true
			}
		}
	}
	lockedFieldReported := make(map[string]bool)

	currNames := make([]string, 0, len(currFields))
	for name := range currFields {
		currNames = append(currNames, name)
	}
	sort.Strings(currNames)
	for _, name := range currNames {
		cf := currFields[name]
		pf, existed := prevFields[name]
		if !existed {
			// A new signature or DocTimeStamp field is allowed for co-signing/LTA
			// unless DocMDP P=1 forbids non-DocTimeStamp fields.
			if cf.Type == FieldSignature {
				if s.Certified && s.Permissions == 1 && !isDocTimestampField(s.r, name, true) {
					out = append(out, MDPViolation{
						Code:    "DOCMDP_P1_SIGNATURE_ADDED",
						Message: fmt.Sprintf("signature field %q added despite /DocMDP /P 1", name),
						Page:    -1,
					})
					continue
				}
				if signedFields[name] {
					continue
				}
			}
			if s.Certified && s.Permissions <= 2 {
				out = append(out, MDPViolation{
					Code:    "DOCMDP_FIELD_ADDED",
					Message: fmt.Sprintf("form field %q added after certifying signature (P=%d)", name, s.Permissions),
					Page:    -1,
				})
			}
			continue
		}
		if pf.Value == cf.Value {
			continue
		}
		if s.Certified && s.Permissions == 1 {
			out = append(out, MDPViolation{
				Code:    "DOCMDP_P1_FIELD_MODIFIED",
				Message: fmt.Sprintf("field %q modified (%q -> %q) despite /DocMDP /P 1", name, pf.Value, cf.Value),
				Page:    -1,
			})
		}
		if s.FieldMDP != nil && fieldMDPLocks(s.FieldMDP, name) {
			lockedFieldReported[name] = true
			out = append(out, MDPViolation{
				Code:    "FIELDMDP_LOCKED_FIELD_MODIFIED",
				Message: fmt.Sprintf("locked field %q modified (%q -> %q) violating /FieldMDP", name, pf.Value, cf.Value),
				Page:    -1,
			})
		}
	}

	prevNames := make([]string, 0, len(prevFields))
	for name := range prevFields {
		prevNames = append(prevNames, name)
	}
	sort.Strings(prevNames)
	for _, name := range prevNames {
		if _, exists := currFields[name]; exists {
			continue
		}
		if s.Certified {
			out = append(out, MDPViolation{
				Code:    "DOCMDP_FIELD_DELETED",
				Message: fmt.Sprintf("form field %q deleted after certifying signature (P=%d)", name, s.Permissions),
				Page:    -1,
			})
		}
		if s.FieldMDP != nil && fieldMDPLocks(s.FieldMDP, name) {
			out = append(out, MDPViolation{
				Code:    "FIELDMDP_LOCKED_FIELD_DELETED",
				Message: fmt.Sprintf("locked field %q deleted violating /FieldMDP", name),
				Page:    -1,
			})
		}
	}

	// 3. Compare both non-widget annotations (by deep content fingerprint, not
	// merely count) and widget annotations (catching orphan widget overlays,
	// unauthorized new/removed widgets, and modified widget appearances/rects).
	if prev.NumPages() == s.r.NumPages() {
		currWidgetsByRef := make(map[int]*widget)
		for _, w := range s.r.formWidgets() {
			if ref, ok := w.widgetNode.(Ref); ok {
				currWidgetsByRef[ref.Num] = w
			}
		}
		prevWidgetsByRef := make(map[int]*widget)
		for _, w := range prev.formWidgets() {
			if ref, ok := w.widgetNode.(Ref); ok {
				prevWidgetsByRef[ref.Num] = w
			}
		}

		for i := 0; i < prev.NumPages(); i++ {
			prevNonW, prevWRefs, prevWDirect := classifyPageAnnots(prev, prev.pages[i].dict)
			currNonW, currWRefs, currWDirect := classifyPageAnnots(s.r, s.r.pages[i].dict)

			if s.Certified && s.Permissions <= 2 {
				if !stringSlicesEqual(prevNonW, currNonW) {
					out = append(out, MDPViolation{
						Code:    "DOCMDP_ANNOTATIONS_CHANGED",
						Message: fmt.Sprintf("page %d non-widget annotations changed under /DocMDP /P %d", i+1, s.Permissions),
						Page:    i,
					})
				}
			}

			// Direct (non-indirect) widget dicts added to page /Annots are not
			// addressable AcroForm widgets and indicate an overlay attack.
			if !stringSlicesEqual(prevWDirect, currWDirect) {
				out = append(out, MDPViolation{
					Code:    "ORPHAN_WIDGET_ADDED",
					Message: fmt.Sprintf("page %d direct widget annotation modified or added outside /AcroForm", i+1),
					Page:    i,
				})
			}

			currWNums := make([]int, 0, len(currWRefs))
			for num := range currWRefs {
				currWNums = append(currWNums, num)
			}
			sort.Ints(currWNums)
			for _, num := range currWNums {
				currEntry := currWRefs[num]
				prevEntry, existed := prevWRefs[num]
				fw := currWidgetsByRef[num]
				if !existed {
					if fw == nil {
						out = append(out, MDPViolation{
							Code:    "ORPHAN_WIDGET_ADDED",
							Message: fmt.Sprintf("page %d orphan /Widget annotation (obj %d) added outside /AcroForm", i+1, num),
							Page:    i,
						})
						continue
					}
					if fw.field.Type == FieldSignature {
						if s.Certified && s.Permissions == 1 && !isDocTimestampField(s.r, fw.field.Name, true) {
							if _, already := prevFields[fw.field.Name]; already {
								out = append(out, MDPViolation{
									Code:    "DOCMDP_P1_WIDGET_ADDED",
									Message: fmt.Sprintf("page %d signature widget added for %q despite /DocMDP /P 1", i+1, fw.field.Name),
									Page:    i,
								})
							}
						}
						continue
					}
					if s.Certified && s.Permissions <= 2 {
						if _, already := prevFields[fw.field.Name]; already {
							out = append(out, MDPViolation{
								Code:    "DOCMDP_WIDGET_ADDED",
								Message: fmt.Sprintf("page %d widget added for field %q under /DocMDP /P %d", i+1, fw.field.Name, s.Permissions),
								Page:    i,
							})
						}
					}
					continue
				}
				// Existing widget: compare deep fingerprint and rectangle.
				if prevEntry.fp == currEntry.fp {
					continue
				}
				if s.Certified && s.Permissions == 1 {
					out = append(out, MDPViolation{
						Code:    "DOCMDP_P1_WIDGET_MODIFIED",
						Message: fmt.Sprintf("page %d widget annotation (obj %d) modified despite /DocMDP /P 1", i+1, num),
						Page:    i,
					})
					continue
				}
				if fw != nil && s.FieldMDP != nil && fieldMDPLocks(s.FieldMDP, fw.field.Name) {
					if !lockedFieldReported[fw.field.Name] {
						lockedFieldReported[fw.field.Name] = true
						out = append(out, MDPViolation{
							Code:    "FIELDMDP_LOCKED_FIELD_MODIFIED",
							Message: fmt.Sprintf("locked field %q widget modified violating /FieldMDP", fw.field.Name),
							Page:    i,
						})
					}
					continue
				}
				if s.Certified && s.Permissions == 2 && (fw == nil || fw.field.Type != FieldSignature) && prevEntry.rect != currEntry.rect {
					out = append(out, MDPViolation{
						Code:    "DOCMDP_WIDGET_MODIFIED",
						Message: fmt.Sprintf("page %d widget geometry changed under /DocMDP /P 2", i+1),
						Page:    i,
					})
				}
			}

			// Detect removed widgets.
			prevWNums := make([]int, 0, len(prevWRefs))
			for num := range prevWRefs {
				prevWNums = append(prevWNums, num)
			}
			sort.Ints(prevWNums)
			for _, num := range prevWNums {
				if _, exists := currWRefs[num]; exists {
					continue
				}
				pw := prevWidgetsByRef[num]
				locked := pw != nil && s.FieldMDP != nil && fieldMDPLocks(s.FieldMDP, pw.field.Name)
				if (s.Certified && s.Permissions <= 2) || locked {
					out = append(out, MDPViolation{
						Code:    "DOCMDP_WIDGET_REMOVED",
						Message: fmt.Sprintf("page %d widget annotation (obj %d) removed after signing", i+1, num),
						Page:    i,
					})
				}
			}
		}
	}
	return out, nil
}

// openRevisionReader opens the prefix [0, signedEnd) of r, reusing r's already
// authenticated encryption state so both password- and public-key-encrypted
// PDFs (in-memory or streaming) parse cleanly without re-prompting credentials.
func openRevisionReader(r *Reader, signedEnd int64) (*Reader, error) {
	if r.crypt == nil {
		if r.src != nil {
			return NewReaderFrom(r.src, signedEnd)
		}
		return NewReader(r.data[:signedEnd])
	}
	prev := &Reader{
		xref:      make(map[int]xrefEntry),
		trailer:   make(Dict),
		cache:     make(map[int]any),
		loading:   make(map[int]bool),
		objStms:   make(map[int]*objStm),
		pubCert:   r.pubCert,
		pubKeyDec: r.pubKeyDec,
	}
	if r.src != nil {
		prev.src = r.src
		prev.srcSize = signedEnd
	} else {
		prev.data = r.data[:signedEnd]
	}
	if !bytes.Contains(prev.headBytes(1024), []byte("%PDF-")) {
		return nil, errors.New("gopdf: not a PDF file")
	}
	if err := prev.parseXrefChain(); err != nil {
		return nil, err
	}
	if encRef, ok := prev.trailer["Encrypt"].(Ref); ok {
		prev.encryptNum = encRef.Num
	}
	prev.crypt = r.crypt
	if err := prev.loadPages(); err != nil {
		return nil, err
	}
	return prev, nil
}

func cropBoxEqual(a, b *[4]float64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

type widgetAnnotSnapshot struct {
	fp   [32]byte
	rect [4]float64
}

func classifyPageAnnots(r *Reader, pageDict Dict) (nonWidgetFPs []string, widgetByRef map[int]widgetAnnotSnapshot, directWidgetFPs []string) {
	widgetByRef = make(map[int]widgetAnnotSnapshot)
	arr, _ := r.resolve(pageDict["Annots"]).(Array)
	for _, entry := range arr {
		d, ok := r.resolve(entry).(Dict)
		if !ok {
			continue
		}
		fp := hashPDFValue(r, entry)
		if sub, _ := r.resolve(d["Subtype"]).(Name); sub == "Widget" {
			if ref, isRef := entry.(Ref); isRef {
				widgetByRef[ref.Num] = widgetAnnotSnapshot{
					fp:   fp,
					rect: rectOf(r, d["Rect"]),
				}
			} else {
				directWidgetFPs = append(directWidgetFPs, string(fp[:]))
			}
			continue
		}
		nonWidgetFPs = append(nonWidgetFPs, string(fp[:]))
	}
	sort.Strings(nonWidgetFPs)
	sort.Strings(directWidgetFPs)
	return nonWidgetFPs, widgetByRef, directWidgetFPs
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// hashPDFValue computes a deterministic deep SHA-256 fingerprint of a PDF
// object graph (resolving indirect references and decoding stream payloads,
// with cycle protection) for comparing signed vs. updated revisions.
func hashPDFValue(r *Reader, v any) [32]byte {
	h := sha256.New()
	visited := make(map[int]int)
	nextCycleID := 1
	hashPDFValueRec(r, h, v, visited, &nextCycleID, 0)
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func hashPDFValueRec(r *Reader, h hash.Hash, v any, visited map[int]int, nextID *int, depth int) {
	if depth > 48 {
		h.Write([]byte("D"))
		return
	}
	if ref, ok := v.(Ref); ok {
		if cid, seen := visited[ref.Num]; seen {
			h.Write([]byte("C"))
			var b [4]byte
			binary.BigEndian.PutUint32(b[:], uint32(cid))
			h.Write(b[:])
			return
		}
		cid := *nextID
		*nextID++
		visited[ref.Num] = cid
		defer delete(visited, ref.Num)
		v = r.resolve(ref)
	}
	switch t := v.(type) {
	case nil:
		h.Write([]byte("N"))
	case bool:
		if t {
			h.Write([]byte("T"))
		} else {
			h.Write([]byte("F"))
		}
	case int64:
		h.Write([]byte("I"))
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(t))
		h.Write(b[:])
	case float64:
		h.Write([]byte("R"))
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], math.Float64bits(t))
		h.Write(b[:])
	case Name:
		h.Write([]byte("/"))
		writeLenPrefixed(h, []byte(t))
	case String:
		h.Write([]byte("("))
		writeLenPrefixed(h, []byte(t))
	case Array:
		h.Write([]byte("["))
		var lb [4]byte
		binary.BigEndian.PutUint32(lb[:], uint32(len(t)))
		h.Write(lb[:])
		for _, elem := range t {
			hashPDFValueRec(r, h, elem, visited, nextID, depth+1)
		}
		h.Write([]byte("]"))
	case Dict:
		h.Write([]byte("{"))
		isAnnot := t["Type"] == Name("Annot") || (t["Subtype"] != nil && t["Rect"] != nil)
		keys := make([]string, 0, len(t))
		for k := range t {
			// Skip back-pointer /P (parent page) on annotation dicts to avoid
			// hashing the entire page dictionary when fingerprinting annotations.
			if isAnnot && k == "P" {
				continue
			}
			keys = append(keys, string(k))
		}
		sort.Strings(keys)
		var lb [4]byte
		binary.BigEndian.PutUint32(lb[:], uint32(len(keys)))
		h.Write(lb[:])
		for _, k := range keys {
			writeLenPrefixed(h, []byte(k))
			hashPDFValueRec(r, h, t[Name(k)], visited, nextID, depth+1)
		}
		h.Write([]byte("}"))
	case *rawStream:
		h.Write([]byte("S"))
		keys := make([]string, 0, len(t.dict))
		for k := range t.dict {
			if k == "Length" || k == "Filter" || k == "DecodeParms" {
				continue
			}
			keys = append(keys, string(k))
		}
		sort.Strings(keys)
		var lb [4]byte
		binary.BigEndian.PutUint32(lb[:], uint32(len(keys)))
		h.Write(lb[:])
		for _, k := range keys {
			writeLenPrefixed(h, []byte(k))
			hashPDFValueRec(r, h, t.dict[Name(k)], visited, nextID, depth+1)
		}
		data, err := r.decodeStream(t.dict, t.data)
		if err != nil {
			data = t.data
		}
		writeLenPrefixed(h, data)
	default:
		h.Write([]byte("?"))
	}
}

func writeLenPrefixed(h hash.Hash, b []byte) {
	var lb [4]byte
	binary.BigEndian.PutUint32(lb[:], uint32(len(b)))
	h.Write(lb[:])
	h.Write(b)
}

func isDocTimestampField(r *Reader, name string, requireInvisible bool) bool {
	var matched *Signature
	for _, sig := range r.Signatures() {
		if sig.Field == name {
			s := sig
			matched = &s
			break
		}
	}
	if matched == nil || matched.SubFilter != "ETSI.RFC3161" || !matched.IsDocumentTimestamp {
		return false
	}
	if matched.Timestamp == nil {
		return false
	}
	if err := matched.VerifyTimestamp(); err != nil {
		return false
	}
	if requireInvisible {
		for _, w := range r.formWidgets() {
			if w.field.Name != name {
				continue
			}
			if (w.rect[2]-w.rect[0]) > 0 && (w.rect[3]-w.rect[1]) > 0 {
				return false
			}
			if w.dict["AP"] != nil {
				return false
			}
		}
	}
	return true
}

func fieldMDPLocks(fm *FieldMDP, fieldName string) bool {
	if fm == nil {
		return false
	}
	inList := false
	for _, n := range fm.Fields {
		if n == fieldName {
			inList = true
			break
		}
	}
	switch fm.Action {
	case "All":
		return true
	case "Include":
		return inList
	case "Exclude":
		return !inList
	}
	return false
}
