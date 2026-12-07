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
	"errors"
	"fmt"
	"math/big"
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
	}
	if len(s.blob) > 0 {
		cmsCRLs, cmsOCSPs := extractCMSRevocationData(s.blob)
		crls = append(crls, cmsCRLs...)
		ocsps = append(ocsps, cmsOCSPs...)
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
	sawGood := false
	for idx := 0; idx < len(chain); idx++ {
		cert := chain[idx]
		var issuer *x509.Certificate
		if idx+1 < len(chain) {
			issuer = chain[idx+1]
		} else if bytes.Equal(cert.RawIssuer, cert.RawSubject) {
			issuer = cert
		}
		if issuer == nil {
			continue
		}
		// 1. Check embedded CRLs.
		for _, rawCRL := range crls {
			rl, err := x509.ParseRevocationList(rawCRL)
			if err != nil {
				continue
			}
			if err := rl.CheckSignatureFrom(issuer); err != nil {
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
				sawGood = true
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
				sawGood = true
			}
		}
	}
	if sawGood {
		return RevocationGood, nil
	}
	return RevocationUnknown, nil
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

func checkOCSPResponse(der []byte, cert, issuer *x509.Certificate, at time.Time) (RevocationStatus, time.Time, bool) {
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

	// Verify OCSP responder signature using issuer or an embedded authorized OCSP cert.
	responder := issuer
	for _, rawCert := range basic.Certs {
		if rc, err := parseCertificateCompat(rawCert.FullBytes); err == nil {
			if rc.CheckSignatureFrom(issuer) == nil {
				for _, eku := range rc.ExtKeyUsage {
					if eku == x509.ExtKeyUsageOCSPSigning {
						responder = rc
						break
					}
				}
			}
		}
	}
	if err := verifyOCSPSignatureWithSPKI(responder.PublicKey, responder.RawSubjectPublicKeyInfo, basic.SignatureAlgorithm, basic.TBSResponseData.FullBytes, basic.Signature.Bytes); err != nil {
		return RevocationUnknown, time.Time{}, false
	}

	var tbs ocspTBSResponseData
	if _, err := asn1.Unmarshal(basic.TBSResponseData.FullBytes, &tbs); err != nil {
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
		pssHash := crypto.SHA1
		saltLen := 20
		if len(alg.Parameters.FullBytes) > 0 && !bytes.Equal(alg.Parameters.FullBytes, asn1.NullBytes) {
			var params rsassaPSSParams
			if _, err := asn1.Unmarshal(alg.Parameters.FullBytes, &params); err != nil {
				return fmt.Errorf("malformed OCSP RSA-PSS parameters: %w", err)
			}
			if len(params.HashAlgorithm.Algorithm) > 0 {
				h, _, err := cmsDigestHash(params.HashAlgorithm.Algorithm)
				if err != nil {
					return err
				}
				pssHash = h
			}
			if params.SaltLength > 0 {
				saltLen = params.SaltLength
			}
		}
		d := hashBytes(pssHash, tbs)
		return rsa.VerifyPSS(rsaPub, pssHash, d, sig, &rsa.PSSOptions{SaltLength: saltLen, Hash: pssHash})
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
	if err := s.r.validateByteRangeOnReader(s.ByteRange); err != nil {
		return nil, err
	}
	if s.CoversWholeFile {
		return nil, nil
	}
	signedEnd := int64(s.ByteRange[2] + s.ByteRange[3])
	if signedEnd <= 0 || signedEnd > s.r.fileSize() {
		return nil, errors.New("gopdf: signature byte range out of bounds")
	}
	var (
		prev *Reader
		err  error
	)
	if s.r.src != nil {
		prev, err = NewReaderFrom(s.r.src, signedEnd)
	} else {
		prev, err = NewReader(s.r.data[:signedEnd])
	}
	if err != nil {
		return nil, fmt.Errorf("gopdf: parse signed revision: %w", err)
	}

	var out []MDPViolation
	// 1. Page count and page content streams must never change after signing.
	if prev.NumPages() != s.r.NumPages() {
		out = append(out, MDPViolation{
			Code:    "PAGE_COUNT_CHANGED",
			Message: fmt.Sprintf("page count changed after signing (%d -> %d)", prev.NumPages(), s.r.NumPages()),
			Page:    -1,
		})
	} else {
		for i := 0; i < prev.NumPages(); i++ {
			c0, _ := prev.pageContent(prev.pages[i].dict)
			c1, _ := s.r.pageContent(s.r.pages[i].dict)
			if !bytes.Equal(c0, c1) {
				out = append(out, MDPViolation{
					Code:    "PAGE_CONTENT_MODIFIED",
					Message: fmt.Sprintf("page %d content stream was modified after signing", i+1),
					Page:    i,
				})
			}
		}
	}

	// 2. Compare form field values against /DocMDP and /FieldMDP rules.
	prevFields := make(map[string]FormField)
	for _, f := range prev.FormFields() {
		prevFields[f.Name] = f
	}
	currFields := make(map[string]FormField)
	for _, f := range s.r.FormFields() {
		currFields[f.Name] = f
	}
	for name, cf := range currFields {
		pf, existed := prevFields[name]
		if !existed {
			// A new signature or DocTimeStamp field is allowed for co-signing/LTA unless DocMDP P=1 forbids new fields.
			if cf.Type == FieldSignature {
				if s.Certified && s.Permissions == 1 && !isDocTimestampField(s.r, name) {
					out = append(out, MDPViolation{
						Code:    "DOCMDP_P1_SIGNATURE_ADDED",
						Message: fmt.Sprintf("signature field %q added despite /DocMDP /P 1", name),
						Page:    -1,
					})
				}
				continue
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
			out = append(out, MDPViolation{
				Code:    "FIELDMDP_LOCKED_FIELD_MODIFIED",
				Message: fmt.Sprintf("locked field %q modified (%q -> %q) violating /FieldMDP", name, pf.Value, cf.Value),
				Page:    -1,
			})
		}
	}

	// 3. Under DocMDP P=1 or P=2, non-widget annotations must not be added/removed.
	// Widgets are form fields' faces: filling fields and signing (P=2) and
	// adding a document timestamp are judged by the field rules above, so a
	// co-signature's or an LTA timestamp's widget is not an annotation change.
	if s.Certified && s.Permissions <= 2 && prev.NumPages() == s.r.NumPages() {
		nonWidget := func(as []Annotation) int {
			n := 0
			for _, a := range as {
				if a.Type != AnnotWidget {
					n++
				}
			}
			return n
		}
		for i := 0; i < prev.NumPages(); i++ {
			a0, _ := prev.Annotations(i)
			a1, _ := s.r.Annotations(i)
			if n0, n1 := nonWidget(a0), nonWidget(a1); n0 != n1 {
				out = append(out, MDPViolation{
					Code:    "DOCMDP_ANNOTATIONS_CHANGED",
					Message: fmt.Sprintf("page %d non-widget annotations changed (%d -> %d) under /DocMDP /P %d", i+1, n0, n1, s.Permissions),
					Page:    i,
				})
			}
		}
	}
	return out, nil
}

func isDocTimestampField(r *Reader, name string) bool {
	for _, sig := range r.Signatures() {
		if sig.Field == name && sig.IsDocumentTimestamp {
			return true
		}
	}
	return false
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
