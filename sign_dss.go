package gopdf

import (
	"bytes"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
)

// Document Security Store (/DSS) for PAdES-LTV (ISO 32000-2 §12.8.4.3).
//
// All validation material (certificates, CRLs, OCSP responses) is stored and
// read purely locally as PDF stream objects inside the document's /DSS
// catalog dictionary; gopdf never fetches revocation data over a network.

// VRIEntry holds validation-related information associated with one specific
// signature inside /DSS /VRI, keyed by the uppercase SHA-1 hex digest of the
// signature's /Contents bytes.
type VRIEntry struct {
	Certs     [][]byte
	CRLs      [][]byte
	OCSPs     [][]byte
	Timestamp time.Time
}

// DSSData represents a document's /DSS (Document Security Store) dictionary.
type DSSData struct {
	Certs [][]byte
	CRLs  [][]byte
	OCSPs [][]byte
	VRI   map[string]VRIEntry
}

// VRIKey returns the uppercase 40-character SHA-1 hex key identifying this
// signature inside /DSS /VRI (ISO 32000-2 §12.8.4.3).
func (s Signature) VRIKey() string {
	if len(s.blob) == 0 {
		return ""
	}
	sum := sha1.Sum(s.blob)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// DSS reads the document's /DSS (Document Security Store) dictionary from the
// catalog, returning nil if absent.
func (r *Reader) DSS() *DSSData {
	cat := r.Catalog()
	if cat == nil {
		return nil
	}
	d, ok := r.resolve(cat["DSS"]).(Dict)
	if !ok {
		return nil
	}
	readStreams := func(v any) [][]byte {
		arr, ok := r.resolve(v).(Array)
		if !ok {
			return nil
		}
		var out [][]byte
		for _, item := range arr {
			if stm, ok := r.resolve(item).(*rawStream); ok {
				if data, err := r.decodeStream(stm.dict, stm.data); err == nil {
					out = append(out, data)
				}
			}
		}
		return out
	}
	out := &DSSData{
		Certs: readStreams(d["Certs"]),
		CRLs:  readStreams(d["CRLs"]),
		OCSPs: readStreams(d["OCSPs"]),
	}
	if vriDict, ok := r.resolve(d["VRI"]).(Dict); ok {
		out.VRI = make(map[string]VRIEntry, len(vriDict))
		for k, val := range vriDict {
			vd, ok := r.resolve(val).(Dict)
			if !ok {
				continue
			}
			ent := VRIEntry{
				Certs: readStreams(vd["Cert"]),
				CRLs:  readStreams(vd["CRL"]),
				OCSPs: readStreams(vd["OCSP"]),
			}
			if tu, ok := r.resolve(vd["TU"]).(String); ok {
				ent.Timestamp = parsePDFDate(string(tu))
			}
			out.VRI[string(k)] = ent
		}
	}
	return out
}

// AddDSS writes or merges local validation data (certificates, CRLs, OCSP
// responses, and per-signature /VRI entries) into the catalog's /DSS
// dictionary as an incremental update, leaving existing signatures intact.
func (u *Updater) AddDSS(data DSSData) error {
	catNum, cat, err := u.catalogForEdit()
	if err != nil {
		return err
	}
	var dss Dict
	if existing, ok := u.resolveForEdit(cat["DSS"]).(Dict); ok {
		dss = cloneDict(existing)
	} else {
		dss = Dict{"Type": Name("DSS")}
	}
	addStreamRefs := func(existing any, blobs [][]byte) Array {
		var refs Array
		if arr, ok := u.resolveForEdit(existing).(Array); ok {
			refs = append(refs, arr...)
		}
		for _, b := range blobs {
			if len(b) == 0 {
				continue
			}
			num := u.add(&rawStream{dict: Dict{}, data: append([]byte(nil), b...)})
			refs = append(refs, Ref{Num: num})
		}
		return refs
	}
	if len(data.Certs) > 0 {
		dss["Certs"] = addStreamRefs(dss["Certs"], data.Certs)
	}
	if len(data.CRLs) > 0 {
		dss["CRLs"] = addStreamRefs(dss["CRLs"], data.CRLs)
	}
	if len(data.OCSPs) > 0 {
		dss["OCSPs"] = addStreamRefs(dss["OCSPs"], data.OCSPs)
	}
	if len(data.VRI) > 0 {
		var vri Dict
		if existing, ok := u.resolveForEdit(dss["VRI"]).(Dict); ok {
			vri = cloneDict(existing)
		} else {
			vri = Dict{}
		}
		keys := make([]string, 0, len(data.VRI))
		for k := range data.VRI {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, key := range keys {
			ent := data.VRI[key]
			vriName := Name(strings.ToUpper(key))
			var vd Dict
			if existingVD, ok := u.resolveForEdit(vri[vriName]).(Dict); ok {
				vd = cloneDict(existingVD)
			} else {
				vd = Dict{}
			}
			if len(ent.Certs) > 0 {
				vd["Cert"] = addStreamRefs(vd["Cert"], ent.Certs)
			}
			if len(ent.CRLs) > 0 {
				vd["CRL"] = addStreamRefs(vd["CRL"], ent.CRLs)
			}
			if len(ent.OCSPs) > 0 {
				vd["OCSP"] = addStreamRefs(vd["OCSP"], ent.OCSPs)
			}
			if !ent.Timestamp.IsZero() {
				vd["TU"] = String(strings.Trim(pdfDate(ent.Timestamp), "()"))
			}
			if ref, ok := vri[vriName].(Ref); ok {
				if _, pending := u.changed[ref.Num]; pending {
					u.set(ref.Num, vd)
					continue
				}
			}
			vri[vriName] = Ref{Num: u.add(vd)}
		}
		dss["VRI"] = vri
	}

	if ref, ok := cat["DSS"].(Ref); ok {
		if _, pending := u.changed[ref.Num]; pending {
			u.set(ref.Num, dss)
			u.set(catNum, cat)
			return nil
		}
	}
	dssNum := u.add(dss)
	cat["DSS"] = Ref{Num: dssNum}
	u.set(catNum, cat)
	return nil
}

// addDSSIntermediates adds X.509 certificates stored locally in the document's
// /DSS and /DSS /VRI[s.VRIKey()] dictionaries to pool, skipping leaf itself.
func (s Signature) addDSSIntermediates(pool *x509.CertPool, leaf *x509.Certificate) {
	if s.r == nil || pool == nil {
		return
	}
	dss := s.r.DSS()
	if dss == nil {
		return
	}
	addCerts := func(raws [][]byte) {
		for _, raw := range raws {
			c, err := x509.ParseCertificate(raw)
			if err != nil {
				continue
			}
			if leaf != nil && bytes.Equal(c.Raw, leaf.Raw) {
				continue
			}
			pool.AddCert(c)
		}
	}
	addCerts(dss.Certs)
	if vri, ok := dss.VRI[s.VRIKey()]; ok {
		addCerts(vri.Certs)
	}
}

var (
	oidOCSPBasicResponse        = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 48, 1, 1}
	oidCMSRevocationValues      = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 2, 24}
	oidAdbeRevocationInfoArchiv = asn1.ObjectIdentifier{1, 2, 840, 113583, 1, 1, 8}
)

type dssOCSPResponse struct {
	Status        asn1.Enumerated
	ResponseBytes dssOCSPResponseBytes `asn1:"explicit,tag:0,optional"`
}

type dssOCSPResponseBytes struct {
	ResponseType asn1.ObjectIdentifier
	Response     []byte
}

type dssOCSPBasicResponse struct {
	TBSResponseData    asn1.RawValue
	SignatureAlgorithm pkix.AlgorithmIdentifier
	Signature          asn1.BitString
	Certs              []asn1.RawValue `asn1:"explicit,tag:0,optional"`
}

type dssOCSPTBSResponseData struct {
	Version     int `asn1:"optional,explicit,default:0,tag:0"`
	ResponderID asn1.RawValue
	ProducedAt  time.Time `asn1:"generalized"`
	Responses   []dssOCSPSingleResponse
	Extensions  []pkix.Extension `asn1:"optional,explicit,tag:1"`
}

type dssOCSPSingleResponse struct {
	CertID           dssOCSPCertID
	CertStatus       asn1.RawValue
	ThisUpdate       time.Time        `asn1:"generalized"`
	NextUpdate       time.Time        `asn1:"generalized,explicit,optional,tag:0"`
	SingleExtensions []pkix.Extension `asn1:"explicit,optional,tag:1"`
}

type dssOCSPCertID struct {
	HashAlgorithm  pkix.AlgorithmIdentifier
	IssuerNameHash []byte
	IssuerKeyHash  []byte
	SerialNumber   *big.Int
}

type dssOCSPRevokedInfo struct {
	RevocationTime   time.Time       `asn1:"generalized"`
	RevocationReason asn1.Enumerated `asn1:"explicit,optional,tag:0"`
}

// checkChainsRevocation inspects local offline X.509 CRLs and RFC 6960 OCSP
// responses embedded in /DSS, /DSS /VRI, and CMS attributes against verified
// chains. Chains containing a revoked certificate are filtered out; if every
// verified chain contains a revoked certificate, an error is returned.
func (s Signature) checkChainsRevocation(chains [][]*x509.Certificate, at time.Time, cmsBlob []byte) ([][]*x509.Certificate, error) {
	if len(chains) == 0 {
		return chains, nil
	}
	var crls, ocsps [][]byte
	if s.r != nil {
		if dss := s.r.DSS(); dss != nil {
			crls = append(crls, dss.CRLs...)
			ocsps = append(ocsps, dss.OCSPs...)
			if vri, ok := dss.VRI[s.VRIKey()]; ok {
				crls = append(crls, vri.CRLs...)
				ocsps = append(ocsps, vri.OCSPs...)
			}
		}
	}
	if len(cmsBlob) > 0 {
		cmsCRLs, cmsOCSPs := extractDSSCMSRevocationData(cmsBlob)
		crls = append(crls, cmsCRLs...)
		ocsps = append(ocsps, cmsOCSPs...)
	}
	if len(crls) == 0 && len(ocsps) == 0 {
		return chains, nil
	}
	// Never trust unverified unsigned attributes or self-claimed /M dates.
	if at.IsZero() {
		at = time.Now()
	}

	var validChains [][]*x509.Certificate
	var firstRevErr error
	for _, chain := range chains {
		if err := checkChainRevoked(chain, crls, ocsps, at); err != nil {
			if firstRevErr == nil {
				firstRevErr = err
			}
			continue
		}
		validChains = append(validChains, chain)
	}
	if len(validChains) == 0 {
		return nil, firstRevErr
	}
	return validChains, nil
}

func checkChainRevoked(chain []*x509.Certificate, crls, ocsps [][]byte, at time.Time) error {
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
		for _, rawCRL := range crls {
			rl, err := x509.ParseRevocationList(rawCRL)
			if err != nil {
				continue
			}
			if !bytes.Equal(rl.RawIssuer, issuer.RawSubject) {
				continue
			}
			if err := rl.CheckSignatureFrom(issuer); err != nil {
				continue
			}
			for _, rev := range rl.RevokedCertificateEntries {
				if rev.SerialNumber != nil && cert.SerialNumber != nil &&
					rev.SerialNumber.Cmp(cert.SerialNumber) == 0 &&
					!rev.RevocationTime.After(at) {
					return fmt.Errorf("gopdf: certificate %s is revoked by embedded CRL at %s",
						cert.Subject.CommonName, rev.RevocationTime.UTC().Format(time.RFC3339))
				}
			}
		}
		for _, rawOCSP := range ocsps {
			revoked, revTime := checkDSSOCSPRevoked(rawOCSP, cert, issuer, at)
			if revoked && (revTime.IsZero() || !revTime.After(at)) {
				return fmt.Errorf("gopdf: certificate %s is revoked by embedded OCSP response",
					cert.Subject.CommonName)
			}
		}
	}
	return nil
}

func extractDSSCMSRevocationData(blob []byte) (crls, ocsps [][]byte) {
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
			if a.Type.Equal(oidCMSRevocationValues) || a.Type.Equal(oidAdbeRevocationInfoArchiv) {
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

func checkDSSOCSPRevoked(der []byte, cert, issuer *x509.Certificate, at time.Time) (bool, time.Time) {
	var basic dssOCSPBasicResponse
	var resp dssOCSPResponse
	if _, err := asn1.Unmarshal(der, &resp); err == nil && resp.Status == 0 &&
		resp.ResponseBytes.ResponseType.Equal(oidOCSPBasicResponse) && len(resp.ResponseBytes.Response) > 0 {
		if _, err := asn1.Unmarshal(resp.ResponseBytes.Response, &basic); err != nil {
			return false, time.Time{}
		}
	} else {
		if _, err := asn1.Unmarshal(der, &basic); err != nil || len(basic.TBSResponseData.FullBytes) == 0 {
			return false, time.Time{}
		}
	}

	var tbs dssOCSPTBSResponseData
	if _, err := asn1.Unmarshal(basic.TBSResponseData.FullBytes, &tbs); err != nil {
		return false, time.Time{}
	}

	// Collect authorized OCSP signers: delegated responder certs signed by
	// issuer with id-kp-OCSPSigning EKU, plus issuer itself.
	var candidates []*x509.Certificate
	for _, rawCert := range basic.Certs {
		rc, err := x509.ParseCertificate(rawCert.FullBytes)
		if err != nil {
			continue
		}
		if !bytes.Equal(rc.RawIssuer, issuer.RawSubject) || rc.CheckSignatureFrom(issuer) != nil {
			continue
		}
		if !certHasExtKeyUsage(rc, x509.ExtKeyUsageOCSPSigning) || checkSigningKeyUsage(rc) != nil {
			continue
		}
		if !tbs.ProducedAt.IsZero() && (tbs.ProducedAt.Before(rc.NotBefore) || tbs.ProducedAt.After(rc.NotAfter)) {
			continue
		}
		candidates = append(candidates, rc)
	}
	candidates = append(candidates, issuer)

	verified := false
	for _, cand := range candidates {
		if verifyDSSOCSPSignature(cand.PublicKey, basic.SignatureAlgorithm, basic.TBSResponseData.FullBytes, basic.Signature.Bytes) == nil {
			verified = true
			break
		}
	}
	if !verified {
		return false, time.Time{}
	}

	for _, sr := range tbs.Responses {
		if !dssOCSPCertIDMatches(sr.CertID, cert, issuer) {
			continue
		}
		if sr.CertStatus.Class == asn1.ClassContextSpecific && sr.CertStatus.Tag == 1 {
			var ri dssOCSPRevokedInfo
			seq := append([]byte(nil), sr.CertStatus.FullBytes...)
			seq[0] = 0x30
			_, _ = asn1.Unmarshal(seq, &ri)
			return true, ri.RevocationTime
		}
	}
	return false, time.Time{}
}

func dssOCSPCertIDMatches(id dssOCSPCertID, cert, issuer *x509.Certificate) bool {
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

func verifyDSSOCSPSignature(pub any, alg pkix.AlgorithmIdentifier, tbs, sig []byte) error {
	oid := alg.Algorithm
	if oid.Equal(oidEd25519) {
		return verifyCMSSignature(pub, alg, 0, nil, tbs, sig)
	}
	if oid.Equal(oidRSASSAPSS) {
		pssHash, _, err := parseRSAPSSParams(alg.Parameters)
		if err != nil {
			return err
		}
		return verifyCMSSignature(pub, alg, pssHash, hashBytes(pssHash, tbs), tbs, sig)
	}
	h := sigAlgHash(oid)
	if h == 0 {
		return errors.New("gopdf: unsupported OCSP signature algorithm")
	}
	return verifyCMSSignature(pub, alg, h, hashBytes(h, tbs), tbs, sig)
}
