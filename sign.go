package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"fmt"
	"hash"
	"math/big"
	"sort"
	"time"
)

// Digital signatures. A signed PDF carries a detached CMS blob covering
// every byte of the file except the blob itself, so signing is inherently
// an incremental-update operation: the bytes already signed must not move.

// Signature describes a signature found in a document.
type Signature struct {
	// Field is the form field the signature occupies.
	Field string
	// Name, Reason, Location and ContactInfo are what the signer
	// declared, where they declared anything.
	Name, Reason, Location, ContactInfo string
	// When is the claimed signing time.
	When time.Time
	// Signer is the common name on the signing certificate.
	Signer string
	// Certificate is the signing certificate, when it could be read out
	// of the signature blob.
	Certificate *x509.Certificate
	// ByteRange is the span of the file the signature covers, as pairs of
	// offset and length.
	ByteRange []int
	// CoversWholeFile reports whether the byte range reaches the end of
	// the file. When it does not, the document was changed after signing.
	CoversWholeFile bool
	// Certified marks a signature that also restricts what later changes
	// are permitted.
	Certified bool
	// Permissions is a certifying signature's /DocMDP level: 1 forbids
	// any change, 2 allows form filling, 3 also allows annotations.
	Permissions int

	r                *Reader
	blob             []byte
	subFilter        string
	fromReader       bool
	byteRangeInvalid bool
	sigObjNum        int
	sigContents      []byte
	hasSigContents   bool
}

// HasSignatures reports whether the document carries any signature.
func (r *Reader) HasSignatures() bool {
	return len(r.Signatures()) > 0
}

// Signatures lists the document's signatures.
func (r *Reader) Signatures() []Signature {
	var out []Signature
	for _, w := range r.formWidgets() {
		if w.field.Type != FieldSignature {
			continue
		}
		sig, ok := r.resolve(w.fieldD["V"]).(Dict)
		if !ok {
			continue // an empty signature field, waiting to be signed
		}
		s := Signature{Field: w.field.Name, r: r, fromReader: true}
		if vRef, ok := w.fieldD["V"].(Ref); ok {
			s.sigObjNum = vRef.Num
		} else if fRef, ok := w.fieldNode.(Ref); ok {
			s.sigObjNum = fRef.Num
		}
		if r.crypt == nil {
			if c, ok := r.resolve(sig["Contents"]).(String); ok {
				s.sigContents = []byte(c)
				s.hasSigContents = true
			}
		}
		if sf, ok := r.resolve(sig["SubFilter"]).(Name); ok {
			s.subFilter = string(sf)
		}
		get := func(key Name) string {
			v, _ := r.resolve(sig[key]).(String)
			return decodeTextString(v)
		}
		s.Name, s.Reason = get("Name"), get("Reason")
		s.Location, s.ContactInfo = get("Location"), get("ContactInfo")
		if m, ok := r.resolve(sig["M"]).(String); ok {
			s.When = parsePDFDate(string(m))
		}
		if brVal, hasBR := sig["ByteRange"]; hasBR {
			if arr, ok := r.resolve(brVal).(Array); ok {
				for _, e := range arr {
					if v, ok := toInt(r.resolve(e)); ok {
						s.ByteRange = append(s.ByteRange, v)
					} else {
						s.byteRangeInvalid = true
					}
				}
			} else {
				s.byteRangeInvalid = true
			}
		}
		if !s.byteRangeInvalid && validateByteRange(r.data, s.ByteRange) == nil {
			if len(s.ByteRange) == 4 && s.ByteRange[0] == 0 &&
				s.ByteRange[2] >= 0 && s.ByteRange[3] >= 0 &&
				s.ByteRange[2] <= len(r.data) &&
				s.ByteRange[3] <= len(r.data)-s.ByteRange[2] &&
				s.ByteRange[2]+s.ByteRange[3] >= len(r.data)-2 {
				s.CoversWholeFile = true
			}
		}
		if !s.byteRangeInvalid {
			s.blob = r.signatureBlob(sig, s.ByteRange)
		}
		if cert := signerCertificate(s.blob); cert != nil {
			s.Certificate = cert
			s.Signer = cert.Subject.CommonName
		}
		// A certifying signature restricts later changes.
		if refs, ok := r.resolve(sig["Reference"]).(Array); ok {
			for _, e := range refs {
				ref, ok := r.resolve(e).(Dict)
				if !ok || r.resolve(ref["TransformMethod"]) != Name("DocMDP") {
					continue
				}
				s.Certified = true
				s.Permissions = 2
				if params, ok := r.resolve(ref["TransformParams"]).(Dict); ok {
					if p, ok := toInt(r.resolve(params["P"])); ok {
						s.Permissions = p
					}
				}
			}
		}
		out = append(out, s)
	}
	return out
}

// signatureBlob returns a signature's raw CMS bytes. It reads them out of
// the gap the byte range leaves in the file rather than out of the parsed
// string, because a signature's /Contents is exempt from the document's
// encryption: in a protected file the decrypted object is nonsense.
func (r *Reader) signatureBlob(sig Dict, byteRange []int) []byte {
	if len(byteRange) > 0 {
		blob, err := byteRangeGapBlob(r.data, byteRange)
		if err != nil {
			return nil
		}
		return blob
	}
	// Only when no ByteRange is present at all (not a verifiable signature)
	// fall back to /Contents on unencrypted documents for certificate display.
	if r.crypt == nil {
		if blob, ok := r.resolve(sig["Contents"]).(String); ok {
			return []byte(blob)
		}
	}
	return nil
}

// decodeHexString decodes the body of a PDF hexadecimal string.
func decodeHexString(src []byte) ([]byte, bool) {
	out := make([]byte, 0, len(src)/2)
	var half byte
	var have bool
	for _, c := range src {
		if isWS(c) {
			continue
		}
		v, err := hexVal(c)
		if err != nil {
			return nil, false
		}
		if have {
			out = append(out, half<<4|v)
			have = false
		} else {
			half, have = v, true
		}
	}
	if have { // an odd digit count pads with a trailing zero
		out = append(out, half<<4)
	}
	return out, true
}

// parsePDFDate reads a PDF date string such as D:20260806120000+02'00',
// following ISO 32000-1 §7.9.4 (optional components down to YYYY, and an
// optional Z or ±HH'mm' timezone offset).
func parsePDFDate(s string) time.Time {
	if len(s) < 6 || s[:2] != "D:" {
		return time.Time{}
	}
	rest := s[2:]
	// Split leading ASCII digits (YYYY[MM[DD[HH[mm[SS]]]]]) from any timezone.
	n := 0
	for n < len(rest) && n < 14 && rest[n] >= '0' && rest[n] <= '9' {
		n++
	}
	digits, tz := rest[:n], rest[n:]
	if len(digits) < 4 || len(digits)%2 != 0 {
		return time.Time{}
	}
	part := func(i, def int) int {
		if i+2 > len(digits) {
			return def
		}
		return int(digits[i]-'0')*10 + int(digits[i+1]-'0')
	}
	year := part(0, 0)*100 + part(2, 0)
	month := part(4, 1)
	day := part(6, 1)
	hour := part(8, 0)
	min := part(10, 0)
	sec := part(12, 0)
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || min > 59 || sec > 59 {
		return time.Time{}
	}

	loc := time.UTC
	if len(tz) > 0 {
		switch tz[0] {
		case 'Z', 'z':
			loc = time.UTC
		case '+', '-':
			sign := 1
			if tz[0] == '-' {
				sign = -1
			}
			// Parse HH['mm[']] from tz[1:].
			var offDigits []byte
			for i := 1; i < len(tz); i++ {
				if tz[i] >= '0' && tz[i] <= '9' {
					offDigits = append(offDigits, tz[i])
				} else if tz[i] != '\'' {
					return time.Time{}
				}
			}
			if len(offDigits) != 2 && len(offDigits) != 4 {
				return time.Time{}
			}
			tzH := int(offDigits[0]-'0')*10 + int(offDigits[1]-'0')
			tzM := 0
			if len(offDigits) == 4 {
				tzM = int(offDigits[2]-'0')*10 + int(offDigits[3]-'0')
			}
			if tzH > 23 || tzM > 59 {
				return time.Time{}
			}
			loc = time.FixedZone("", sign*(tzH*3600+tzM*60))
		default:
			return time.Time{}
		}
	}
	return time.Date(year, time.Month(month), day, hour, min, sec, 0, loc)
}

// Verify checks the cryptographic integrity of the signature: the byte
// range is well-formed and skips only the signature blob, the digest of
// the covered bytes matches what was signed, and the signature verifies
// under the signing certificate embedded in the CMS blob.
//
// Verify checks integrity, not trust: it does not validate the signing
// certificate against a root store. Use VerifyWith to also verify the
// certificate chain. Note that a signature made before a later
// incremental update still verifies cryptographically; check
// CoversWholeFile to see whether anything was appended afterwards.
func (s Signature) Verify() error {
	_, _, err := s.verifyCMS()
	return err
}

// VerifyWith verifies the signature cryptographically (as Verify does)
// and validates the signing certificate against opts. Any additional
// certificates carried in the signature's CMS blob are automatically
// offered as intermediates alongside opts.Intermediates. If opts.KeyUsages
// is nil, any extended key usage is accepted so document-signing
// certificates are not rejected under Go's default TLS server check.
func (s Signature) VerifyWith(opts x509.VerifyOptions) ([][]*x509.Certificate, error) {
	signer, allCerts, err := s.verifyCMS()
	if err != nil {
		return nil, err
	}
	if signer.KeyUsage != 0 &&
		signer.KeyUsage&(x509.KeyUsageDigitalSignature|x509.KeyUsageContentCommitment) == 0 {
		return nil, errors.New("gopdf: signing certificate key usage does not permit digital signatures")
	}
	if opts.Intermediates == nil {
		opts.Intermediates = x509.NewCertPool()
	} else {
		opts.Intermediates = opts.Intermediates.Clone()
	}
	for _, c := range allCerts {
		if !bytes.Equal(c.Raw, signer.Raw) {
			opts.Intermediates.AddCert(c)
		}
	}
	if len(opts.KeyUsages) == 0 {
		opts.KeyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageAny}
	}
	chains, err := signer.Verify(opts)
	if err != nil {
		return nil, fmt.Errorf("gopdf: certificate verification failed: %w", err)
	}
	return chains, nil
}

// verifyCMS validates ByteRange, parses CMS SignedData, verifies the
// digest and cryptographic signature, and returns the signer certificate
// together with all X.509 certificates embedded in the blob.
func (s Signature) verifyCMS() (*x509.Certificate, []*x509.Certificate, error) {
	if s.r == nil {
		return nil, nil, errors.New("gopdf: signature is not bound to a document")
	}
	if s.byteRangeInvalid {
		return nil, nil, errors.New("gopdf: signature has an invalid ByteRange")
	}
	gapBlob, err := byteRangeGapBlob(s.r.data, s.ByteRange)
	if err != nil {
		return nil, nil, err
	}
	blob := gapBlob
	if !s.fromReader && len(s.blob) > 0 {
		// Direct struct construction in whitebox tests supplies blob alongside
		// a synthetic ByteRange placeholder buffer.
		blob = s.blob
	}
	if len(blob) == 0 {
		return nil, nil, errors.New("gopdf: signature carries no CMS data")
	}
	if s.fromReader {
		if s.r.crypt == nil {
			if !s.hasSigContents || !bytes.Equal(gapBlob, s.sigContents) {
				return nil, nil, errors.New("gopdf: signature /Contents does not match ByteRange gap")
			}
		}
		entry, ok := s.r.xref[s.sigObjNum]
		if s.sigObjNum <= 0 || !ok || entry.inObjStm || entry.offset < 0 {
			return nil, nil, errors.New("gopdf: signature dictionary offset is invalid")
		}
		inSpan := func(off int64, start, length int) bool {
			return off >= int64(start) && off < int64(start)+int64(length)
		}
		if !inSpan(entry.offset, s.ByteRange[0], s.ByteRange[1]) &&
			!inSpan(entry.offset, s.ByteRange[2], s.ByteRange[3]) {
			return nil, nil, errors.New("gopdf: signature dictionary lies outside signed ByteRange")
		}
	}

	sd, err := parseCMSSignedData(blob)
	if err != nil {
		return nil, nil, err
	}
	if len(sd.SignerInfos) != 1 {
		return nil, nil, fmt.Errorf("gopdf: CMS SignedData must have exactly 1 SignerInfo, got %d", len(sd.SignerInfos))
	}
	si := sd.SignerInfos[0]

	certs := parseCMSCertificates(sd.Certificates.Bytes)
	if len(certs) == 0 {
		return nil, nil, errors.New("gopdf: CMS SignedData carries no X.509 certificates")
	}
	signer := findSignerCert(certs, si.SID)
	if signer == nil {
		return nil, nil, errors.New("gopdf: signing certificate not found in CMS SignedData")
	}

	hashAlg, newHash, err := cmsDigestHash(si.DigestAlgorithm.Algorithm)
	if err != nil {
		return nil, nil, err
	}
	h := newHash()
	for i := 0; i < len(s.ByteRange); i += 2 {
		off, length := s.ByteRange[i], s.ByteRange[i+1]
		h.Write(s.r.data[off : off+length])
	}
	fileDigest := h.Sum(nil)

	// When EncapContentInfo carries eContent (adbe.pkcs7.sha1, ISO 32000-1
	// §12.8.3.2), eContent is the SHA-1 digest of the byte range and the
	// signed messageDigest attribute is the digest of eContent itself
	// (RFC 5652 §5.4), not of the byte range.
	expectedDigest := fileDigest
	var encap []byte
	hasEncap := len(sd.EncapContentInfo.EContent.Bytes) > 0
	if hasEncap {
		if rest, err := asn1.Unmarshal(sd.EncapContentInfo.EContent.Bytes, &encap); err != nil || len(rest) != 0 {
			return nil, nil, errors.New("gopdf: malformed encapsulated content")
		}
		wantEncap := fileDigest
		if s.subFilter == "adbe.pkcs7.sha1" && hashAlg != crypto.SHA1 {
			sh1 := sha1.New()
			for i := 0; i < len(s.ByteRange); i += 2 {
				off, length := s.ByteRange[i], s.ByteRange[i+1]
				sh1.Write(s.r.data[off : off+length])
			}
			wantEncap = sh1.Sum(nil)
		}
		if !bytes.Equal(encap, wantEncap) {
			return nil, nil, errors.New("gopdf: encapsulated digest does not match document")
		}
		eh := newHash()
		eh.Write(encap)
		expectedDigest = eh.Sum(nil)
	}

	var signedMsg []byte    // raw message (for Ed25519)
	var signedDigest []byte // hashed message (for RSA / ECDSA)

	if len(si.SignedAttrs.FullBytes) > 0 {
		signedForm := append([]byte(nil), si.SignedAttrs.FullBytes...)
		if signedForm[0] != 0xA0 {
			return nil, nil, errors.New("gopdf: malformed CMS signed attributes tag")
		}
		signedForm[0] = 0x31 // RFC 5652 §5.4: verify over EXPLICIT SET OF tag

		seqForm := append([]byte(nil), si.SignedAttrs.FullBytes...)
		seqForm[0] = 0x30
		var attrs []attribute
		if rest, err := asn1.Unmarshal(seqForm, &attrs); err != nil {
			return nil, nil, fmt.Errorf("gopdf: malformed CMS signed attributes: %w", err)
		} else if len(rest) != 0 {
			return nil, nil, errors.New("gopdf: trailing bytes in CMS signed attributes")
		}
		var gotDigest []byte
		digestCount := 0
		contentTypeCount := 0
		for _, a := range attrs {
			switch {
			case a.Type.Equal(oidMessageDigest):
				digestCount++
				rest, err := asn1.Unmarshal(a.Values.Bytes, &gotDigest)
				if err != nil || len(rest) != 0 {
					return nil, nil, errors.New("gopdf: malformed or multi-valued messageDigest attribute")
				}
			case a.Type.Equal(oidContentType):
				contentTypeCount++
				var ct asn1.ObjectIdentifier
				rest, err := asn1.Unmarshal(a.Values.Bytes, &ct)
				if err != nil || len(rest) != 0 {
					return nil, nil, errors.New("gopdf: malformed or multi-valued contentType attribute")
				}
				if !ct.Equal(sd.EncapContentInfo.EContentType) {
					return nil, nil, errors.New("gopdf: CMS contentType attribute does not match encapsulated content")
				}
			}
		}
		if digestCount != 1 {
			return nil, nil, errors.New("gopdf: CMS signed attributes must contain messageDigest exactly once")
		}
		if contentTypeCount != 1 {
			return nil, nil, errors.New("gopdf: CMS signed attributes must contain contentType exactly once")
		}
		if !bytes.Equal(gotDigest, expectedDigest) {
			return nil, nil, errors.New("gopdf: document digest does not match signature")
		}
		signedMsg = signedForm
		sh := newHash()
		sh.Write(signedForm)
		signedDigest = sh.Sum(nil)
	} else {
		// No signed attributes: either adbe.pkcs7.sha1 (digest carried in
		// EncapContentInfo.EContent) or direct detached signing.
		if hasEncap {
			signedMsg = encap
			signedDigest = expectedDigest
		} else {
			signedDigest = fileDigest
			if si.SignatureAlgorithm.Algorithm.Equal(oidEd25519) {
				var raw bytes.Buffer
				for i := 0; i < len(s.ByteRange); i += 2 {
					off, length := s.ByteRange[i], s.ByteRange[i+1]
					raw.Write(s.r.data[off : off+length])
				}
				signedMsg = raw.Bytes()
			}
		}
	}

	if err := verifyCMSSignature(signer.PublicKey, si.SignatureAlgorithm, hashAlg, signedDigest, signedMsg, si.Signature); err != nil {
		return nil, nil, err
	}
	return signer, certs, nil
}

// validateByteRange checks that br is a standard two-span [0, len1, off2, len2]
// PDF ByteRange within data and leaves only its hex-encoded /Contents blob unsigned.
func validateByteRange(data []byte, br []int) error {
	_, err := byteRangeGapBlob(data, br)
	return err
}

// byteRangeGapBlob validates br against data and returns the decoded CMS bytes
// from the unsigned hex string gap between the two signed spans.
func byteRangeGapBlob(data []byte, br []int) ([]byte, error) {
	if len(br) != 4 {
		return nil, errors.New("gopdf: signature has an invalid ByteRange")
	}
	if br[0] != 0 {
		return nil, errors.New("gopdf: signature ByteRange must start at offset 0")
	}
	for i := 0; i < 4; i += 2 {
		off, length := br[i], br[i+1]
		if off < 0 || length < 0 || off > len(data) || length > len(data)-off {
			return nil, errors.New("gopdf: signature ByteRange is out of bounds")
		}
	}
	gapStart := br[0] + br[1]
	gapEnd := br[2]
	if gapEnd < gapStart {
		return nil, errors.New("gopdf: signature ByteRange spans overlap")
	}
	gap := bytes.TrimSpace(data[gapStart:gapEnd])
	if len(gap) < 2 || gap[0] != '<' || gap[len(gap)-1] != '>' {
		return nil, errors.New("gopdf: unsigned gap in ByteRange is not the signature hex string")
	}
	blob, ok := decodeHexString(gap[1 : len(gap)-1])
	if !ok || len(blob) == 0 {
		return nil, errors.New("gopdf: unsigned gap in ByteRange contains invalid or empty hexadecimal data")
	}
	return blob, nil
}

func parseCMSSignedData(blob []byte) (*signedData, error) {
	var ci contentInfo
	if _, err := asn1.Unmarshal(blob, &ci); err != nil {
		return nil, fmt.Errorf("gopdf: malformed CMS ContentInfo: %w", err)
	}
	if !ci.ContentType.Equal(oidSignedData) {
		return nil, fmt.Errorf("gopdf: unsupported CMS content type %v", ci.ContentType)
	}
	var sd signedData
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &sd); err != nil {
		return nil, fmt.Errorf("gopdf: malformed CMS SignedData: %w", err)
	}
	return &sd, nil
}

// parseCMSCertificates extracts every X.509 certificate from a CMS
// CertificateSet, skipping any non-X.509 CertificateChoices entries.
func parseCMSCertificates(raw []byte) []*x509.Certificate {
	var out []*x509.Certificate
	rest := raw
	for len(rest) > 0 {
		var elem asn1.RawValue
		next, err := asn1.Unmarshal(rest, &elem)
		if err != nil {
			break
		}
		rest = next
		if elem.Class == asn1.ClassUniversal && elem.Tag == asn1.TagSequence {
			if c, err := x509.ParseCertificate(elem.FullBytes); err == nil {
				out = append(out, c)
			}
		}
	}
	return out
}

// findSignerCert locates the certificate named by a CMS SignerIdentifier
// (either v1 IssuerAndSerialNumber or v3 SubjectKeyIdentifier).
func findSignerCert(certs []*x509.Certificate, sid asn1.RawValue) *x509.Certificate {
	if sid.Class == asn1.ClassUniversal && sid.Tag == asn1.TagSequence {
		var ias issuerAndSerial
		if _, err := asn1.Unmarshal(sid.FullBytes, &ias); err == nil && ias.SerialNumber != nil {
			for _, c := range certs {
				if c.SerialNumber != nil && c.SerialNumber.Cmp(ias.SerialNumber) == 0 &&
					bytes.Equal(c.RawIssuer, ias.Issuer.FullBytes) {
					return c
				}
			}
			// Fall back to matching parsed RDNSequence in case of minor
			// DER string-type differences.
			var rdn pkix.RDNSequence
			if _, err := asn1.Unmarshal(ias.Issuer.FullBytes, &rdn); err == nil {
				var want pkix.Name
				want.FillFromRDNSequence(&rdn)
				wantStr := want.String()
				for _, c := range certs {
					if c.SerialNumber != nil && c.SerialNumber.Cmp(ias.SerialNumber) == 0 &&
						c.Issuer.String() == wantStr {
						return c
					}
				}
			}
		}
	} else if sid.Class == asn1.ClassContextSpecific && sid.Tag == 0 {
		for _, c := range certs {
			if len(sid.Bytes) > 0 && bytes.Equal(c.SubjectKeyId, sid.Bytes) {
				return c
			}
		}
	}
	return nil
}

func cmsDigestHash(oid asn1.ObjectIdentifier) (crypto.Hash, func() hash.Hash, error) {
	switch {
	case oid.Equal(oidSHA1):
		return crypto.SHA1, sha1.New, nil
	case oid.Equal(oidSHA256):
		return crypto.SHA256, sha256.New, nil
	case oid.Equal(oidSHA384):
		return crypto.SHA384, sha512.New384, nil
	case oid.Equal(oidSHA512):
		return crypto.SHA512, sha512.New, nil
	default:
		return 0, nil, fmt.Errorf("gopdf: unsupported signature digest algorithm %v", oid)
	}
}

type rsassaPSSParams struct {
	HashAlgorithm    pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:0"`
	MaskGenAlgorithm pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:1"`
	SaltLength       int                      `asn1:"optional,explicit,tag:2"`
	TrailerField     int                      `asn1:"optional,explicit,tag:3"`
}

// rawRSASSAPSSParams preserves presence of optional tagged fields during
// verification so explicit SaltLength=0, negative SaltLength, and invalid
// TrailerField values are distinguishable from omitted ASN.1 defaults.
type rawRSASSAPSSParams struct {
	HashAlgorithm    pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:0"`
	MaskGenAlgorithm pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:1"`
	SaltLength       asn1.RawValue            `asn1:"optional,tag:2"`
	TrailerField     asn1.RawValue            `asn1:"optional,tag:3"`
}

func verifyCMSSignature(pub any, sigAlg pkix.AlgorithmIdentifier, digestHash crypto.Hash, digest, msg, sig []byte) error {
	oid := sigAlg.Algorithm
	switch {
	case oid.Equal(oidRSA),
		oid.Equal(oidSHA1WithRSA), oid.Equal(oidSHA256WithRSA),
		oid.Equal(oidSHA384WithRSA), oid.Equal(oidSHA512WithRSA):
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("gopdf: signature algorithm is RSA but certificate key is not RSA")
		}
		if expected := sigAlgHash(oid); expected != 0 && expected != digestHash {
			return errors.New("gopdf: signature algorithm hash does not match digest algorithm")
		}
		if err := rsa.VerifyPKCS1v15(rsaPub, digestHash, digest, sig); err != nil {
			return fmt.Errorf("gopdf: RSA signature verification failed: %w", err)
		}
		return nil

	case oid.Equal(oidRSASSAPSS):
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("gopdf: signature algorithm is RSA-PSS but certificate key is not RSA")
		}
		pssHash := crypto.SHA1
		saltLen := 20
		if len(sigAlg.Parameters.FullBytes) > 0 && !bytes.Equal(sigAlg.Parameters.FullBytes, asn1.NullBytes) {
			var params rawRSASSAPSSParams
			if rest, err := asn1.Unmarshal(sigAlg.Parameters.FullBytes, &params); err != nil {
				return fmt.Errorf("gopdf: malformed RSA-PSS parameters: %w", err)
			} else if len(rest) != 0 {
				return errors.New("gopdf: trailing bytes in RSA-PSS parameters")
			}
			if len(params.HashAlgorithm.Algorithm) > 0 {
				h, _, err := cmsDigestHash(params.HashAlgorithm.Algorithm)
				if err != nil {
					return err
				}
				pssHash = h
			}
			if len(params.MaskGenAlgorithm.Algorithm) > 0 {
				if !params.MaskGenAlgorithm.Algorithm.Equal(oidMGF1) {
					return fmt.Errorf("gopdf: unsupported RSA-PSS mask generation algorithm %v", params.MaskGenAlgorithm.Algorithm)
				}
				if len(params.MaskGenAlgorithm.Parameters.FullBytes) == 0 {
					return errors.New("gopdf: missing RSA-PSS MGF1 hash parameters")
				}
				var mgfHashAlg pkix.AlgorithmIdentifier
				if rest, err := asn1.Unmarshal(params.MaskGenAlgorithm.Parameters.FullBytes, &mgfHashAlg); err != nil || len(rest) != 0 {
					return errors.New("gopdf: malformed RSA-PSS MGF1 parameters")
				}
				mgfHash, _, err := cmsDigestHash(mgfHashAlg.Algorithm)
				if err != nil {
					return err
				}
				if mgfHash != pssHash {
					return errors.New("gopdf: RSA-PSS MGF1 hash does not match hash algorithm")
				}
			}
			if len(params.SaltLength.FullBytes) > 0 {
				if !params.SaltLength.IsCompound {
					return errors.New("gopdf: malformed RSA-PSS saltLength parameter")
				}
				var sl int
				if rest, err := asn1.Unmarshal(params.SaltLength.Bytes, &sl); err != nil || len(rest) != 0 {
					return errors.New("gopdf: malformed RSA-PSS saltLength parameter")
				}
				if sl < 0 {
					return errors.New("gopdf: negative RSA-PSS saltLength parameter")
				}
				saltLen = sl
			}
			if len(params.TrailerField.FullBytes) > 0 {
				if !params.TrailerField.IsCompound {
					return errors.New("gopdf: malformed RSA-PSS trailerField parameter")
				}
				var tf int
				if rest, err := asn1.Unmarshal(params.TrailerField.Bytes, &tf); err != nil || len(rest) != 0 {
					return errors.New("gopdf: malformed RSA-PSS trailerField parameter")
				}
				if tf != 1 {
					return fmt.Errorf("gopdf: unsupported RSA-PSS trailerField %d", tf)
				}
			}
		}
		if pssHash != digestHash {
			return errors.New("gopdf: RSA-PSS hash does not match digest algorithm")
		}
		if err := rsa.VerifyPSS(rsaPub, pssHash, digest, sig, &rsa.PSSOptions{
			SaltLength: saltLen,
			Hash:       pssHash,
		}); err != nil {
			return fmt.Errorf("gopdf: RSA-PSS signature verification failed: %w", err)
		}
		if saltLen == 0 {
			if err := verifyPSSZeroSalt(rsaPub, pssHash, sig); err != nil {
				return err
			}
		}
		return nil

	case oid.Equal(oidECDSA),
		oid.Equal(oidECDSAWithSHA1), oid.Equal(oidECDSAWithSHA256),
		oid.Equal(oidECDSAWithSHA384), oid.Equal(oidECDSAWithSHA512):
		ecPub, ok := pub.(*ecdsa.PublicKey)
		if !ok {
			return errors.New("gopdf: signature algorithm is ECDSA but certificate key is not ECDSA")
		}
		if expected := sigAlgHash(oid); expected != 0 && expected != digestHash {
			return errors.New("gopdf: ECDSA signature algorithm hash does not match digest algorithm")
		}
		if !ecdsa.VerifyASN1(ecPub, digest, sig) {
			return errors.New("gopdf: ECDSA signature verification failed")
		}
		return nil

	case oid.Equal(oidEd25519):
		edPub, ok := pub.(ed25519.PublicKey)
		if !ok {
			return errors.New("gopdf: signature algorithm is Ed25519 but certificate key is not Ed25519")
		}
		if !ed25519.Verify(edPub, msg, sig) {
			return errors.New("gopdf: Ed25519 signature verification failed")
		}
		return nil

	default:
		return fmt.Errorf("gopdf: unsupported signature algorithm %v", oid)
	}
}

// verifyPSSZeroSalt verifies that an already-valid RSA-PSS signature was
// produced with an exact salt length of 0 bytes (Go's rsa.VerifyPSS treats
// SaltLength == 0 as PSSSaltLengthAuto).
func verifyPSSZeroSalt(pub *rsa.PublicKey, h crypto.Hash, sig []byte) error {
	k := pub.Size()
	if len(sig) != k {
		return errors.New("gopdf: RSA-PSS signature verification failed")
	}
	emBits := pub.N.BitLen() - 1
	emLen := (emBits + 7) / 8
	hLen := h.Size()
	if emLen < hLen+2 {
		return errors.New("gopdf: RSA-PSS signature verification failed")
	}
	s := new(big.Int).SetBytes(sig)
	if s.Cmp(pub.N) >= 0 {
		return errors.New("gopdf: RSA-PSS signature verification failed")
	}
	m := new(big.Int).Exp(s, big.NewInt(int64(pub.E)), pub.N)
	buf := make([]byte, k)
	m.FillBytes(buf)
	em := buf[k-emLen:]
	if em[emLen-1] != 0xbc {
		return errors.New("gopdf: RSA-PSS signature verification failed")
	}
	dbLen := emLen - hLen - 1
	db := make([]byte, dbLen)
	copy(db, em[:dbLen])
	seed := em[dbLen : emLen-1]
	mgf1XOR(db, h.New(), seed)
	db[0] &= 0xFF >> uint(8*emLen-emBits)
	for i := 0; i < dbLen-1; i++ {
		if db[i] != 0 {
			return errors.New("gopdf: RSA-PSS salt length mismatch (expected 0)")
		}
	}
	if db[dbLen-1] != 0x01 {
		return errors.New("gopdf: RSA-PSS salt length mismatch (expected 0)")
	}
	return nil
}

func mgf1XOR(out []byte, h hash.Hash, seed []byte) {
	var counter [4]byte
	var digest []byte
	done := 0
	for done < len(out) {
		h.Reset()
		h.Write(seed)
		h.Write(counter[:])
		digest = h.Sum(digest[:0])
		for i := 0; i < len(digest) && done < len(out); i++ {
			out[done] ^= digest[i]
			done++
		}
		for i := 3; i >= 0; i-- {
			counter[i]++
			if counter[i] != 0 {
				break
			}
		}
	}
}

func sigAlgHash(oid asn1.ObjectIdentifier) crypto.Hash {
	switch {
	case oid.Equal(oidSHA1WithRSA), oid.Equal(oidECDSAWithSHA1):
		return crypto.SHA1
	case oid.Equal(oidSHA256WithRSA), oid.Equal(oidECDSAWithSHA256):
		return crypto.SHA256
	case oid.Equal(oidSHA384WithRSA), oid.Equal(oidECDSAWithSHA384):
		return crypto.SHA384
	case oid.Equal(oidSHA512WithRSA), oid.Equal(oidECDSAWithSHA512):
		return crypto.SHA512
	default:
		return 0
	}
}

// signerCertificate pulls the signing certificate out of a CMS blob.
func signerCertificate(blob []byte) *x509.Certificate {
	// The blob sits in a fixed reserve and is padded with zeros to fill
	// it. Those are not trimmed: a DER object carries its own length, so
	// the parser stops at the end of the structure and hands back the
	// padding as the remainder. Trimming would be a guess, and a wrong
	// one whenever the signature's own last byte is zero — about one
	// signature in 256, which is exactly often enough to look like
	// something else.
	sd, err := parseCMSSignedData(blob)
	if err != nil {
		return nil
	}
	certs := parseCMSCertificates(sd.Certificates.Bytes)
	if len(certs) == 0 {
		return nil
	}
	if len(sd.SignerInfos) > 0 {
		if c := findSignerCert(certs, sd.SignerInfos[0].SID); c != nil {
			return c
		}
	}
	// Fall back to preferring a non-CA certificate if the SID did not match.
	for _, c := range certs {
		if !c.IsCA {
			return c
		}
	}
	return certs[0]
}

// --- CMS SignedData ---

var (
	oidSignedData      = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 2}
	oidData            = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidContentType     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 3}
	oidMessageDigest   = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 4}
	oidSigningTime     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 5}
	oidSHA1            = asn1.ObjectIdentifier{1, 3, 14, 3, 2, 26}
	oidSHA256          = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}
	oidSHA384          = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 2}
	oidSHA512          = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 3}
	oidRSA             = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 1}
	oidSHA1WithRSA     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 5}
	oidMGF1            = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 8}
	oidRSASSAPSS       = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 10}
	oidSHA256WithRSA   = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 11}
	oidSHA384WithRSA   = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 12}
	oidSHA512WithRSA   = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 13}
	oidECDSA           = asn1.ObjectIdentifier{1, 2, 840, 10045, 2, 1}
	oidECDSAWithSHA1   = asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 1}
	oidECDSAWithSHA256 = asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 3, 2}
	oidECDSAWithSHA384 = asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 3, 3}
	oidECDSAWithSHA512 = asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 3, 4}
	oidEd25519         = asn1.ObjectIdentifier{1, 3, 101, 112}
)

type contentInfo struct {
	ContentType asn1.ObjectIdentifier
	// The content is wrapped in an explicit [0] built by hand: a
	// RawValue holding FullBytes is emitted verbatim, so a struct tag
	// asking for the wrapper would be ignored on the way out.
	Content asn1.RawValue
}

type encapContentInfo struct {
	EContentType asn1.ObjectIdentifier
	EContent     asn1.RawValue `asn1:"optional,explicit,tag:0"`
}

type issuerAndSerial struct {
	Issuer       asn1.RawValue
	SerialNumber *big.Int
}

type attribute struct {
	Type   asn1.ObjectIdentifier
	Values asn1.RawValue `asn1:"set"`
}

type signerInfo struct {
	Version            int
	SID                asn1.RawValue
	DigestAlgorithm    pkix.AlgorithmIdentifier
	SignedAttrs        asn1.RawValue `asn1:"optional,tag:0"`
	SignatureAlgorithm pkix.AlgorithmIdentifier
	Signature          []byte
	UnsignedAttrs      asn1.RawValue `asn1:"optional,tag:1"`
}

type signedData struct {
	Version          int
	DigestAlgorithms []pkix.AlgorithmIdentifier `asn1:"set"`
	EncapContentInfo encapContentInfo
	Certificates     asn1.RawValue `asn1:"optional,tag:0"`
	CRLs             asn1.RawValue `asn1:"optional,tag:1"`
	SignerInfos      []signerInfo  `asn1:"set"`
}

// derHeader writes an ASN.1 tag and definite length.
func derHeader(tag byte, length int) []byte {
	out := []byte{tag}
	switch {
	case length < 0x80:
		return append(out, byte(length))
	case length < 0x100:
		return append(out, 0x81, byte(length))
	case length < 0x10000:
		return append(out, 0x82, byte(length>>8), byte(length))
	default:
		return append(out, 0x83, byte(length>>16), byte(length>>8), byte(length))
	}
}

// derSet encodes the elements as a SET OF, sorted as DER requires.
func derSet(tag byte, elements [][]byte) []byte {
	sorted := append([][]byte(nil), elements...)
	sort.Slice(sorted, func(i, j int) bool {
		return string(sorted[i]) < string(sorted[j])
	})
	var body []byte
	for _, e := range sorted {
		body = append(body, e...)
	}
	return append(derHeader(tag, len(body)), body...)
}

// buildSignedAttributes assembles the attributes a signature covers, and
// returns both the DER a signature is computed over (tagged as a SET) and
// the implicitly tagged form the signer info carries.
func buildSignedAttributes(digest []byte, when time.Time) (signedForm, carriedForm []byte, err error) {
	rawValue := func(v any) (asn1.RawValue, error) {
		b, err := asn1.Marshal(v)
		if err != nil {
			return asn1.RawValue{}, err
		}
		return asn1.RawValue{FullBytes: append(derHeader(0x31, len(b)), b...)}, nil
	}
	ctVal, err := rawValue(oidData)
	if err != nil {
		return nil, nil, err
	}
	mdVal, err := rawValue(digest)
	if err != nil {
		return nil, nil, err
	}
	stVal, err := rawValue(when.UTC())
	if err != nil {
		return nil, nil, err
	}

	var encoded [][]byte
	for _, a := range []attribute{
		{Type: oidContentType, Values: ctVal},
		{Type: oidMessageDigest, Values: mdVal},
		{Type: oidSigningTime, Values: stVal},
	} {
		b, err := asn1.Marshal(a)
		if err != nil {
			return nil, nil, err
		}
		encoded = append(encoded, b)
	}
	// The signature covers the attributes tagged as a SET; the signer
	// info carries the identical content under an implicit [0].
	return derSet(0x31, encoded), derSet(0xA0, encoded), nil
}

// SignOptions describes a signature to apply.
type SignOptions struct {
	// Certificate is the signing certificate, and Key the private key
	// matching it. Both are required.
	Certificate *x509.Certificate
	Key         crypto.Signer
	// Chain holds any intermediate certificates to embed alongside.
	Chain []*x509.Certificate
	// Name, Reason, Location and ContactInfo are recorded in the
	// signature dictionary for a reader to display.
	Name, Reason, Location, ContactInfo string
	// When is the claimed signing time; the zero value means now.
	When time.Time
	// FieldName is the form field to create. It defaults to "Signature1".
	FieldName string
	// ReservedBytes is how much room to leave for the signature blob.
	// The default suits an ordinary certificate chain.
	ReservedBytes int
}

// signingTime is the claimed signing time, defaulting to now.
func (o SignOptions) signingTime() time.Time {
	if o.When.IsZero() {
		return time.Now()
	}
	return o.When
}

// buildCMS produces the detached signature blob covering digest.
func buildCMS(opts SignOptions, digest []byte) ([]byte, error) {
	when := opts.When
	if when.IsZero() {
		when = time.Now()
	}
	signedForm, carriedForm, err := buildSignedAttributes(digest, when)
	if err != nil {
		return nil, err
	}

	var (
		signature []byte
		digestAlg pkix.AlgorithmIdentifier
		sigAlg    pkix.AlgorithmIdentifier
	)
	switch opts.Certificate.PublicKeyAlgorithm {
	case x509.ECDSA:
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256}
		signature, err = opts.Key.Sign(rand.Reader, sha256Sum(signedForm), crypto.SHA256)
	case x509.Ed25519:
		// RFC 8419 §3: Ed25519 in CMS uses SHA-512 as digestAlgorithm and
		// signs the DER-encoded SignedAttributes directly without pre-hashing.
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHA512}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidEd25519}
		signature, err = opts.Key.Sign(rand.Reader, signedForm, crypto.Hash(0))
	default:
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue}
		signature, err = opts.Key.Sign(rand.Reader, sha256Sum(signedForm), crypto.SHA256)
	}
	if err != nil {
		return nil, fmt.Errorf("gopdf: signing failed: %w", err)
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
		Version:          1,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{digestAlg},
		EncapContentInfo: encapContentInfo{EContentType: oidData},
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
			Signature:          signature,
		}},
	}
	sdBytes, err := asn1.Marshal(sd)
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content: asn1.RawValue{
			FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...),
		},
	})
}
