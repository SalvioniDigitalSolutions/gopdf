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
	"math"
	"math/big"
	"reflect"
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
	// SubFilter is the PDF signature subfilter (e.g. "adbe.pkcs7.detached",
	// "ETSI.CAdES.detached", or "ETSI.RFC3161").
	SubFilter string
	// Timestamp holds parsed RFC 3161 timestamp metadata when an
	// id-aa-timeStampToken unsigned attribute (or ETSI.RFC3161 document
	// timestamp) is present.
	Timestamp *TimestampInfo

	r               *Reader
	blob            []byte
	subFilter       string
	contentsStart   int
	contentsEnd     int
	hasContentsSpan bool
	contentsErr     error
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
		s := Signature{Field: w.field.Name, r: r}
		if sf, ok := r.resolve(sig["SubFilter"]).(Name); ok {
			s.subFilter = string(sf)
			s.SubFilter = string(sf)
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
		if arr, ok := r.resolve(sig["ByteRange"]).(Array); ok {
			br := make([]int, 0, len(arr))
			valid := len(arr) > 0
			for _, e := range arr {
				v, ok := r.resolve(e).(int64)
				if !ok || v < math.MinInt || v > math.MaxInt {
					valid = false
					break
				}
				br = append(br, int(v))
			}
			if valid {
				s.ByteRange = br
			}
		}
		if len(s.ByteRange) == 4 && s.ByteRange[0] == 0 &&
			s.ByteRange[1] >= 0 && s.ByteRange[2] >= s.ByteRange[1] && s.ByteRange[3] >= 0 &&
			s.ByteRange[2] <= len(r.data) && s.ByteRange[3] <= len(r.data)-s.ByteRange[2] {
			end := s.ByteRange[2] + s.ByteRange[3]
			s.CoversWholeFile = end >= len(r.data)-2
		}
		if cStart, cEnd, cErr := r.locateSigContents(w.fieldNode, w.fieldD["V"]); cErr == nil {
			s.contentsStart = cStart
			s.contentsEnd = cEnd
			s.hasContentsSpan = true
			if blob, ok := decodeHexString(r.data[cStart+1 : cEnd-1]); ok {
				s.blob = blob
			}
		} else {
			s.contentsErr = cErr
		}
		if cert := signerCertificate(s.blob); cert != nil {
			s.Certificate = cert
			s.Signer = cert.Subject.CommonName
		}
		if ts := extractSignatureTimestamp(s.blob, s.subFilter); ts != nil {
			s.Timestamp = ts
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

// locateSigContents parses the raw PDF syntax of the signature dictionary in
// r.data and returns the exact byte span [start, end) of its direct /Contents
// hex string token (including '<' and '>'). Indirect /Contents references,
// duplicate /Contents entries, and non-hex tokens are rejected.
func (r *Reader) locateSigContents(fieldNode, sigVal any) (int, int, error) {
	if r == nil {
		return 0, 0, errors.New("gopdf: signature is not bound to a document")
	}
	if ref, ok := sigVal.(Ref); ok {
		for hops := 0; hops < 32; hops++ {
			entry, exists := r.xref[ref.Num]
			if !exists || entry.inObjStm || entry.offset < 0 || entry.offset >= int64(len(r.data)) {
				return 0, 0, errors.New("gopdf: signature dictionary is not a direct file object")
			}
			p := &parser{data: r.data, pos: int(entry.offset), r: r}
			objNum, err1 := p.expectInt()
			genNum, err2 := p.expectInt()
			err3 := p.expectKeyword("obj")
			if err1 != nil || err2 != nil || err3 != nil ||
				objNum != int64(ref.Num) || genNum != int64(ref.Gen) {
				return 0, 0, errors.New("gopdf: malformed signature dictionary indirect object")
			}
			p.skipWS()
			if p.pos+1 < len(p.data) && p.data[p.pos] == '<' && p.data[p.pos+1] == '<' {
				return findDirectHexContentsSpan(p)
			}
			v, err := p.next()
			if err != nil {
				return 0, 0, errors.New("gopdf: malformed signature dictionary object")
			}
			nextRef, isRef := v.(Ref)
			if !isRef {
				return 0, 0, errors.New("gopdf: signature value is not a dictionary")
			}
			ref = nextRef
		}
		return 0, 0, errors.New("gopdf: circular signature dictionary reference")
	}
	if _, ok := sigVal.(Dict); ok {
		if fieldRef, ok := fieldNode.(Ref); ok {
			entry, exists := r.xref[fieldRef.Num]
			if !exists || entry.inObjStm || entry.offset < 0 || entry.offset >= int64(len(r.data)) {
				return 0, 0, errors.New("gopdf: signature field is not a direct file object")
			}
			p := &parser{data: r.data, pos: int(entry.offset), r: r}
			objNum, err1 := p.expectInt()
			genNum, err2 := p.expectInt()
			err3 := p.expectKeyword("obj")
			if err1 != nil || err2 != nil || err3 != nil ||
				objNum != int64(fieldRef.Num) || genNum != int64(fieldRef.Gen) {
				return 0, 0, errors.New("gopdf: malformed signature field indirect object")
			}
			p.skipWS()
			if p.pos+1 >= len(p.data) || p.data[p.pos] != '<' || p.data[p.pos+1] != '<' {
				return 0, 0, errors.New("gopdf: signature field is not a dictionary")
			}
			vVal, vStart, _, count, err := findDictKeyTokenSpan(p, "V")
			if err != nil || count != 1 {
				return 0, 0, errors.New("gopdf: cannot locate inline /V dictionary in signature field")
			}
			if _, ok := vVal.(Dict); !ok {
				return 0, 0, errors.New("gopdf: inline /V is not a dictionary")
			}
			vp := &parser{data: r.data, pos: vStart, r: r}
			return findDirectHexContentsSpan(vp)
		}
	}
	return 0, 0, errors.New("gopdf: cannot locate signature dictionary /Contents byte span")
}

// findDictKeyTokenSpan scans a PDF dictionary starting at p.pos ("<<") and
// records the raw byte span [foundStart, foundEnd) and parsed value of target.
func findDictKeyTokenSpan(p *parser, target Name) (foundVal any, foundStart, foundEnd, count int, err error) {
	if p.pos+1 >= len(p.data) || p.data[p.pos] != '<' || p.data[p.pos+1] != '<' {
		return nil, 0, 0, 0, errSyntax
	}
	p.pos += 2
	p.depth++
	defer func() { p.depth-- }()
	for {
		p.skipWS()
		if p.pos+1 < len(p.data) && p.data[p.pos] == '>' && p.data[p.pos+1] == '>' {
			p.pos += 2
			return foundVal, foundStart, foundEnd, count, nil
		}
		if p.pos >= len(p.data) || p.data[p.pos] != '/' {
			return nil, 0, 0, 0, errSyntax
		}
		keyAny, err := p.name()
		if err != nil {
			return nil, 0, 0, 0, err
		}
		p.skipWS()
		vStart := p.pos
		val, err := p.next()
		if err != nil {
			return nil, 0, 0, 0, err
		}
		if _, isOp := val.(opKeyword); isOp {
			return nil, 0, 0, 0, errSyntax
		}
		vEnd := p.pos
		if keyAny.(Name) == target {
			count++
			foundVal = val
			foundStart = vStart
			foundEnd = vEnd
		}
	}
}

func findDirectHexContentsSpan(p *parser) (int, int, error) {
	val, start, end, count, err := findDictKeyTokenSpan(p, "Contents")
	if err != nil {
		return 0, 0, fmt.Errorf("gopdf: malformed signature dictionary: %w", err)
	}
	if count == 0 {
		return 0, 0, errors.New("gopdf: signature dictionary has no /Contents entry")
	}
	if count > 1 {
		return 0, 0, errors.New("gopdf: signature dictionary has duplicate /Contents entries")
	}
	if _, isRef := val.(Ref); isRef {
		return 0, 0, errors.New("gopdf: signature /Contents must be a direct hex string, not an indirect reference")
	}
	if _, isStr := val.(String); !isStr {
		return 0, 0, errors.New("gopdf: signature /Contents is not a string")
	}
	if start < 0 || end <= start+1 || end > len(p.data) ||
		p.data[start] != '<' || p.data[end-1] != '>' || p.data[start+1] == '<' {
		return 0, 0, errors.New("gopdf: signature /Contents must be a direct hex string")
	}
	return start, end, nil
}

// verifyByteRangeBinding verifies that s.ByteRange is valid, that the unsigned
// gap [br[1], br[2]) matches the exact direct /Contents hex string token of
// the signature dictionary, and decodes the raw CMS bytes directly from the gap.
func (s Signature) verifyByteRangeBinding() ([]byte, error) {
	if s.r == nil {
		return nil, errors.New("gopdf: signature is not bound to a document")
	}
	if err := validateByteRange(s.r.data, s.ByteRange); err != nil {
		return nil, err
	}
	if s.contentsErr != nil {
		return nil, s.contentsErr
	}
	if !s.hasContentsSpan {
		return nil, errors.New("gopdf: signature /Contents byte span is unavailable")
	}
	if s.ByteRange[1] != s.contentsStart || s.ByteRange[2] != s.contentsEnd {
		return nil, errors.New("gopdf: signature ByteRange gap does not match signature dictionary /Contents token")
	}
	blob, ok := decodeHexString(s.r.data[s.ByteRange[1]+1 : s.ByteRange[2]-1])
	if !ok || len(blob) == 0 {
		return nil, errors.New("gopdf: signature carries no valid CMS data in ByteRange /Contents gap")
	}
	return blob, nil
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
	if s.subFilter == "ETSI.RFC3161" {
		return s.VerifyTimestamp()
	}
	_, _, err := s.verifyCMS()
	return err
}

// VerifyWith verifies the signature cryptographically (as Verify does)
// and validates the signing certificate offline against opts.Roots.
// opts.Roots must be an explicit, non-nil *x509.CertPool (created with
// x509.NewCertPool); nil roots and OS-backed system pools are refused so
// verification never delegates to platform verifiers that may perform
// outbound AIA, OCSP, or CRL network fetches. Any additional certificates
// carried in the signature's CMS blob or in the document's /DSS and /DSS/VRI
// dictionaries are automatically offered as intermediates alongside
// opts.Intermediates, and embedded offline CRL/OCSP revocation data is
// checked against the verified chains. If opts.KeyUsages is nil, any extended
// key usage is accepted so document-signing certificates are not rejected
// under Go's default TLS server check.
func (s Signature) VerifyWith(opts x509.VerifyOptions) ([][]*x509.Certificate, error) {
	if s.subFilter == "ETSI.RFC3161" {
		return s.VerifyTimestampWith(opts)
	}
	if err := checkOfflineVerifyRoots(opts.Roots); err != nil {
		return nil, err
	}
	signer, allCerts, err := s.verifyCMS()
	if err != nil {
		return nil, err
	}
	if err := checkSigningKeyUsage(signer); err != nil {
		return nil, fmt.Errorf("gopdf: certificate verification failed: %w", err)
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
	s.addDSSIntermediates(opts.Intermediates, signer)
	if len(opts.KeyUsages) == 0 {
		opts.KeyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageAny}
	}
	chains, err := signer.Verify(opts)
	if err != nil {
		return nil, fmt.Errorf("gopdf: certificate verification failed: %w", err)
	}
	chains, err = s.checkChainsRevocation(chains, opts.CurrentTime, s.blob)
	if err != nil {
		return nil, err
	}
	return chains, nil
}

// checkSigningKeyUsage enforces RFC 5280 §4.2.1.3: when a certificate carries
// an explicit KeyUsage extension, it must permit digital signatures
// (KeyUsageDigitalSignature or KeyUsageContentCommitment).
func checkSigningKeyUsage(cert *x509.Certificate) error {
	if cert == nil {
		return errors.New("missing signing certificate")
	}
	if cert.KeyUsage != 0 && cert.KeyUsage&(x509.KeyUsageDigitalSignature|x509.KeyUsageContentCommitment) == 0 {
		return errors.New("certificate KeyUsage does not permit digital signatures")
	}
	return nil
}

func certHasExtKeyUsage(cert *x509.Certificate, target x509.ExtKeyUsage) bool {
	if cert == nil {
		return false
	}
	for _, eku := range cert.ExtKeyUsage {
		if eku == target {
			return true
		}
	}
	return false
}

// checkOfflineVerifyRoots ensures certificate verification stays strictly
// offline inside Go's pure-Go verifier. Leaving opts.Roots nil or passing
// an OS-backed x509.SystemCertPool on macOS/Windows causes crypto/x509 to
// call platform verifiers (SecTrustEvaluateWithError / CertGetCertificateChain)
// that may perform outbound AIA, OCSP, or CRL network fetches.
func checkOfflineVerifyRoots(roots *x509.CertPool) error {
	if roots == nil {
		return errors.New("gopdf: certificate verification requires an explicit non-nil Roots pool (system trust stores are disabled to guarantee offline verification)")
	}
	system, known := certPoolSystemFlag(roots)
	if !known {
		return errors.New("gopdf: cannot tell whether Roots is an OS-backed x509.SystemCertPool (crypto/x509 internals changed); refusing to verify so verification stays offline")
	}
	if system {
		return errors.New("gopdf: certificate verification does not accept an OS-backed x509.SystemCertPool because the OS verifier may make network requests; pass an explicit x509.NewCertPool instead")
	}
	return nil
}

// certPoolSystemField names crypto/x509.CertPool's unexported flag that marks
// a pool handed to the platform verifier.
var certPoolSystemField = "systemPool"

func isSystemCertPool(p *x509.CertPool) bool {
	system, _ := certPoolSystemFlag(p)
	return system
}

// certPoolSystemFlag reports whether p is an OS-backed pool, and whether that
// could be determined at all: when the flag cannot be found the answer is
// unknown and the caller must fail closed.
func certPoolSystemFlag(p *x509.CertPool) (system, known bool) {
	if p == nil {
		return false, true
	}
	v := reflect.ValueOf(p)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return false, false
	}
	f := v.Elem().FieldByName(certPoolSystemField)
	if !f.IsValid() || f.Kind() != reflect.Bool {
		return false, false
	}
	return f.Bool(), true
}

// verifyCMS validates ByteRange, parses CMS SignedData, verifies the
// digest and cryptographic signature, and returns the signer certificate
// together with all X.509 certificates embedded in the blob.
func (s Signature) verifyCMS() (*x509.Certificate, []*x509.Certificate, error) {
	blob, err := s.verifyByteRangeBinding()
	if err != nil {
		return nil, nil, err
	}

	sd, err := parseCMSSignedData(blob)
	if err != nil {
		return nil, nil, err
	}
	if len(sd.SignerInfos) != 1 {
		return nil, nil, fmt.Errorf("gopdf: CMS SignedData must have exactly one SignerInfo, got %d", len(sd.SignerInfos))
	}
	if !sd.EncapContentInfo.EContentType.Equal(oidData) {
		return nil, nil, fmt.Errorf("gopdf: unexpected CMS encapsulated content type %v", sd.EncapContentInfo.EContentType)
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

	// When EncapContentInfo carries embedded eContent (e.g. adbe.pkcs7.sha1,
	// where eContent holds the SHA-1 digest of the ByteRange per ISO 32000-1
	// §12.8.3.2), verify eContent matches the document digest and then compare
	// SignedAttributes' messageDigest against H(eContent) per RFC 5652 §5.4.
	expectedDigest := fileDigest
	var encap []byte
	hasEncap := len(sd.EncapContentInfo.EContent.Bytes) > 0
	if hasEncap {
		rest, err := asn1.Unmarshal(sd.EncapContentInfo.EContent.Bytes, &encap)
		if err != nil || len(rest) != 0 {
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
		if rest, err := asn1.Unmarshal(seqForm, &attrs); err != nil || len(rest) != 0 {
			return nil, nil, errors.New("gopdf: malformed CMS signed attributes")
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
					return nil, nil, errors.New("gopdf: malformed or multi-valued messageDigest attribute")
				}
			case a.Type.Equal(oidContentType):
				contentTypeCount++
				var ct asn1.ObjectIdentifier
				if rest, err := asn1.Unmarshal(a.Values.Bytes, &ct); err != nil || len(rest) != 0 {
					return nil, nil, errors.New("gopdf: malformed or multi-valued contentType attribute")
				}
				if !ct.Equal(sd.EncapContentInfo.EContentType) {
					return nil, nil, errors.New("gopdf: CMS contentType attribute does not match encapsulated content")
				}
			case a.Type.Equal(oidSigningCertV2):
				signingCertV2Count++
				var rawVal asn1.RawValue
				if rest, err := asn1.Unmarshal(a.Values.Bytes, &rawVal); err != nil || len(rest) != 0 {
					return nil, nil, errors.New("gopdf: malformed or multi-valued signingCertificateV2 attribute")
				}
				if err := verifySigningCertificateV2Attr(rawVal.FullBytes, signer); err != nil {
					return nil, nil, err
				}
			case a.Type.Equal(oidSigningCertV1):
				signingCertV1Count++
				var rawVal asn1.RawValue
				if rest, err := asn1.Unmarshal(a.Values.Bytes, &rawVal); err != nil || len(rest) != 0 {
					return nil, nil, errors.New("gopdf: malformed or multi-valued signingCertificate attribute")
				}
				if err := verifySigningCertificateV1Attr(rawVal.FullBytes, signer); err != nil {
					return nil, nil, err
				}
			}
		}
		if digestCount != 1 {
			return nil, nil, errors.New("gopdf: CMS signed attributes must contain exactly one messageDigest")
		}
		if contentTypeCount != 1 {
			return nil, nil, errors.New("gopdf: CMS signed attributes must contain exactly one contentType")
		}
		if signingCertV1Count > 1 || signingCertV2Count > 1 {
			return nil, nil, errors.New("gopdf: duplicate signingCertificate attribute in CMS signed attributes")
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

// ErrSigningCertMismatch is returned when an ESS id-aa-signingCertificate or
// id-aa-signingCertificateV2 signed attribute does not match the signer's
// X.509 certificate.
var ErrSigningCertMismatch = errors.New("gopdf: signing certificate does not match signingCertificate attribute")

func hashBytes(alg crypto.Hash, data []byte) []byte {
	h := alg.New()
	h.Write(data)
	return h.Sum(nil)
}

// verifySigningCertificateV2Attr validates an RFC 5035 / RFC 5816
// id-aa-signingCertificateV2 attribute against the signer certificate.
func verifySigningCertificateV2Attr(raw []byte, signer *x509.Certificate) error {
	var sc struct {
		Certs    []asn1.RawValue
		Policies asn1.RawValue `asn1:"optional"`
	}
	if rest, err := asn1.Unmarshal(raw, &sc); err != nil || len(rest) != 0 || len(sc.Certs) == 0 {
		return errors.New("gopdf: malformed signingCertificateV2 attribute")
	}
	if sc.Certs[0].Class != asn1.ClassUniversal || sc.Certs[0].Tag != asn1.TagSequence {
		return errors.New("gopdf: malformed ESSCertIDv2 entry")
	}
	rest := sc.Certs[0].Bytes
	var first asn1.RawValue
	rest, err := asn1.Unmarshal(rest, &first)
	if err != nil {
		return fmt.Errorf("gopdf: malformed ESSCertIDv2: %w", err)
	}
	hashAlg := crypto.SHA256
	var certHash []byte
	if first.Class == asn1.ClassUniversal && first.Tag == asn1.TagSequence {
		var alg pkix.AlgorithmIdentifier
		if r2, err := asn1.Unmarshal(first.FullBytes, &alg); err != nil || len(r2) != 0 {
			return errors.New("gopdf: malformed ESSCertIDv2 hashAlgorithm")
		}
		h, _, err := cmsDigestHash(alg.Algorithm)
		if err != nil {
			return err
		}
		hashAlg = h
		rest, err = asn1.Unmarshal(rest, &certHash)
		if err != nil {
			return fmt.Errorf("gopdf: malformed ESSCertIDv2 certHash: %w", err)
		}
	} else if first.Class == asn1.ClassUniversal && first.Tag == asn1.TagOctetString {
		certHash = first.Bytes
	} else {
		return errors.New("gopdf: malformed ESSCertIDv2 fields")
	}
	if len(rest) > 0 {
		if err := verifyESSIssuerSerial(rest, signer); err != nil {
			return err
		}
	}
	want := hashBytes(hashAlg, signer.Raw)
	if !bytes.Equal(want, certHash) {
		return ErrSigningCertMismatch
	}
	return nil
}

// verifySigningCertificateV1Attr validates an RFC 2634
// id-aa-signingCertificate attribute (SHA-1 digest of the signer certificate).
func verifySigningCertificateV1Attr(raw []byte, signer *x509.Certificate) error {
	var sc struct {
		Certs    []asn1.RawValue
		Policies asn1.RawValue `asn1:"optional"`
	}
	if rest, err := asn1.Unmarshal(raw, &sc); err != nil || len(rest) != 0 || len(sc.Certs) == 0 {
		return errors.New("gopdf: malformed signingCertificate attribute")
	}
	if sc.Certs[0].Class != asn1.ClassUniversal || sc.Certs[0].Tag != asn1.TagSequence {
		return errors.New("gopdf: malformed ESSCertID entry")
	}
	var certHash []byte
	rest, err := asn1.Unmarshal(sc.Certs[0].Bytes, &certHash)
	if err != nil {
		return fmt.Errorf("gopdf: malformed ESSCertID certHash: %w", err)
	}
	if len(rest) > 0 {
		if err := verifyESSIssuerSerial(rest, signer); err != nil {
			return err
		}
	}
	want := sha1.Sum(signer.Raw)
	if !bytes.Equal(want[:], certHash) {
		return ErrSigningCertMismatch
	}
	return nil
}

func verifyESSIssuerSerial(raw []byte, signer *x509.Certificate) error {
	var is struct {
		Issuer       asn1.RawValue
		SerialNumber *big.Int
	}
	if rest, err := asn1.Unmarshal(raw, &is); err != nil || len(rest) != 0 || is.SerialNumber == nil {
		return errors.New("gopdf: malformed ESS IssuerSerial")
	}
	if signer.SerialNumber == nil || is.SerialNumber.Cmp(signer.SerialNumber) != 0 {
		return ErrSigningCertMismatch
	}
	return nil
}

// validateByteRange checks that br has exactly two [offset, length] spans
// starting at offset 0 within data and leaving only the hex-encoded /Contents
// signature string in the single unsigned gap.
func validateByteRange(data []byte, br []int) error {
	if len(br) != 4 || br[0] != 0 {
		return errors.New("gopdf: signature ByteRange must have exactly two spans starting at offset 0")
	}
	if br[1] < 0 || br[2] < br[1] || br[3] < 0 ||
		br[2] > len(data) || br[3] > len(data)-br[2] {
		return errors.New("gopdf: signature ByteRange is out of bounds")
	}
	gap := data[br[1]:br[2]]
	if len(gap) < 2 || gap[0] != '<' || gap[len(gap)-1] != '>' {
		return errors.New("gopdf: unsigned gap in ByteRange is not the signature hex string")
	}
	if _, ok := decodeHexString(gap[1 : len(gap)-1]); !ok {
		return errors.New("gopdf: unsigned gap in ByteRange contains non-hexadecimal data")
	}
	return nil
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
	SaltLength       int                      `asn1:"optional,explicit,tag:2,default:20"`
	TrailerField     int                      `asn1:"optional,explicit,tag:3,default:1"`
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
		pssHash, saltLen, err := parseRSAPSSParams(sigAlg.Parameters)
		if err != nil {
			return err
		}
		if pssHash != digestHash {
			return errors.New("gopdf: RSA-PSS hash does not match digest algorithm")
		}
		if saltLen == 0 {
			if err := rsa.VerifyPSS(rsaPub, pssHash, digest, sig, &rsa.PSSOptions{
				SaltLength: rsa.PSSSaltLengthAuto,
				Hash:       pssHash,
			}); err != nil {
				return fmt.Errorf("gopdf: RSA-PSS signature verification failed: %w", err)
			}
			if err := verifyPSSZeroSalt(rsaPub, pssHash, sig); err != nil {
				return fmt.Errorf("gopdf: RSA-PSS signature verification failed: %w", err)
			}
			return nil
		}
		if err := rsa.VerifyPSS(rsaPub, pssHash, digest, sig, &rsa.PSSOptions{
			SaltLength: saltLen,
			Hash:       pssHash,
		}); err != nil {
			return fmt.Errorf("gopdf: RSA-PSS signature verification failed: %w", err)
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

func parseRSAPSSParams(raw asn1.RawValue) (crypto.Hash, int, error) {
	pssHash := crypto.SHA1
	mgfHash := crypto.SHA1
	saltLen := 20
	if len(raw.FullBytes) == 0 || bytes.Equal(raw.FullBytes, asn1.NullBytes) {
		return pssHash, saltLen, nil
	}
	var params rsassaPSSParams
	rest, err := asn1.Unmarshal(raw.FullBytes, &params)
	if err != nil || len(rest) != 0 {
		return 0, 0, errors.New("gopdf: malformed RSA-PSS parameters")
	}
	if params.TrailerField != 1 {
		return 0, 0, fmt.Errorf("gopdf: unsupported RSA-PSS trailerField %d", params.TrailerField)
	}
	if params.SaltLength < 0 {
		return 0, 0, fmt.Errorf("gopdf: invalid RSA-PSS saltLength %d", params.SaltLength)
	}
	saltLen = params.SaltLength
	if len(params.HashAlgorithm.Algorithm) > 0 {
		h, _, err := cmsDigestHash(params.HashAlgorithm.Algorithm)
		if err != nil {
			return 0, 0, err
		}
		pssHash = h
	}
	if len(params.MaskGenAlgorithm.Algorithm) > 0 {
		if !params.MaskGenAlgorithm.Algorithm.Equal(oidMGF1) {
			return 0, 0, fmt.Errorf("gopdf: unsupported RSA-PSS maskGenAlgorithm %v", params.MaskGenAlgorithm.Algorithm)
		}
		if len(params.MaskGenAlgorithm.Parameters.FullBytes) == 0 ||
			bytes.Equal(params.MaskGenAlgorithm.Parameters.FullBytes, asn1.NullBytes) {
			return 0, 0, errors.New("gopdf: missing RSA-PSS MGF1 hash algorithm parameter")
		}
		var mgfAlg pkix.AlgorithmIdentifier
		if r2, err := asn1.Unmarshal(params.MaskGenAlgorithm.Parameters.FullBytes, &mgfAlg); err != nil || len(r2) != 0 {
			return 0, 0, errors.New("gopdf: malformed RSA-PSS MGF1 parameter")
		}
		mh, _, err := cmsDigestHash(mgfAlg.Algorithm)
		if err != nil {
			return 0, 0, err
		}
		mgfHash = mh
	}
	if mgfHash != pssHash {
		return 0, 0, errors.New("gopdf: RSA-PSS MGF1 hash does not match PSS hash algorithm")
	}
	return pssHash, saltLen, nil
}

// verifyPSSZeroSalt confirms that an already-verified RSA-PSS signature has an
// exact salt length of zero (RFC 8017 §9.1.2), because Go's crypto/rsa treats
// PSSOptions.SaltLength == 0 as PSSSaltLengthAuto.
func verifyPSSZeroSalt(pub *rsa.PublicKey, h crypto.Hash, sig []byte) error {
	if pub == nil || pub.N == nil || pub.E <= 0 {
		return errors.New("invalid RSA public key")
	}
	if len(sig) != pub.Size() {
		return errors.New("invalid signature length")
	}
	s := new(big.Int).SetBytes(sig)
	if s.Cmp(pub.N) >= 0 {
		return errors.New("signature out of range")
	}
	emBits := pub.N.BitLen() - 1
	emLen := (emBits + 7) / 8
	hLen := h.Size()
	if emLen < hLen+2 {
		return errors.New("RSA key too small for PSS")
	}
	m := new(big.Int).Exp(s, big.NewInt(int64(pub.E)), pub.N)
	if m.BitLen() > emLen*8 {
		return errors.New("encoded message too long")
	}
	em := make([]byte, emLen)
	m.FillBytes(em)
	if em[emLen-1] != 0xbc {
		return errors.New("invalid PSS trailer")
	}
	dbLen := emLen - hLen - 1
	db := append([]byte(nil), em[:dbLen]...)
	seed := em[dbLen : emLen-1]
	mgf1XOR(db, h.New(), seed)
	db[0] &= 0xff >> uint(8*emLen-emBits)
	for i := 0; i < dbLen-1; i++ {
		if db[i] != 0 {
			return errors.New("salt length mismatch (expected 0)")
		}
	}
	if db[dbLen-1] != 0x01 {
		return errors.New("salt length mismatch (expected 0)")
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
	oidSigningCertV1   = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 2, 12}
	oidSigningCertV2   = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 2, 47}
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

type essCertIDv2 struct {
	CertHash []byte
}

type signingCertificateV2 struct {
	Certs []essCertIDv2
}

// buildSignedAttributes assembles the attributes a signature covers, and
// returns both the DER a signature is computed over (tagged as a SET) and
// the implicitly tagged form the signer info carries.
func buildSignedAttributes(digest []byte, when time.Time, cert *x509.Certificate, pades bool) (signedForm, carriedForm []byte, err error) {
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
	attrs := []attribute{
		{Type: oidContentType, Values: ctVal},
		{Type: oidMessageDigest, Values: mdVal},
	}
	if pades && cert != nil {
		// RFC 5035 / ETSI EN 319 142-1: PAdES-B requires id-aa-signingCertificateV2
		// (default SHA-256 hashAlgorithm omitted per DER) and omits signingTime.
		scVal, err := rawValue(signingCertificateV2{
			Certs: []essCertIDv2{{CertHash: sha256Sum(cert.Raw)}},
		})
		if err != nil {
			return nil, nil, err
		}
		attrs = append(attrs, attribute{Type: oidSigningCertV2, Values: scVal})
	} else {
		stVal, err := rawValue(when.UTC())
		if err != nil {
			return nil, nil, err
		}
		attrs = append(attrs, attribute{Type: oidSigningTime, Values: stVal})
	}

	var encoded [][]byte
	for _, a := range attrs {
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
	// CertifyPermissions, when 1, 2, or 3, writes a certifying (/DocMDP)
	// signature and records /Perms /DocMDP in the catalog:
	// 1 forbids any changes, 2 allows form filling and signing, 3 also
	// allows annotations. Zero creates an ordinary approval signature.
	CertifyPermissions int
	// PAdES sets /SubFilter to /ETSI.CAdES.detached instead of
	// /adbe.pkcs7.detached.
	PAdES bool
	// TimestampFunc, when non-nil, is called locally with the raw signature
	// bytes to obtain a DER-encoded RFC 3161 TimeStampToken, which is
	// embedded as an id-aa-timeStampToken unsigned attribute. gopdf never
	// performs any network I/O; use BuildTimestampToken or a local offline
	// provider to supply tokens.
	TimestampFunc func(signature []byte) ([]byte, error)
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
	signedForm, carriedForm, err := buildSignedAttributes(digest, when, opts.Certificate, opts.PAdES)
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

	si := signerInfo{
		Version:            1,
		SID:                asn1.RawValue{FullBytes: sidBytes},
		DigestAlgorithm:    digestAlg,
		SignedAttrs:        asn1.RawValue{FullBytes: carriedForm},
		SignatureAlgorithm: sigAlg,
		Signature:          signature,
	}
	if opts.TimestampFunc != nil {
		tsToken, err := opts.TimestampFunc(signature)
		if err != nil {
			return nil, fmt.Errorf("gopdf: timestamp callback failed: %w", err)
		}
		if len(tsToken) > 0 {
			uaBytes, err := encodeUnsignedTimestampAttr(tsToken)
			if err != nil {
				return nil, fmt.Errorf("gopdf: encode timestamp attribute: %w", err)
			}
			si.UnsignedAttrs = asn1.RawValue{FullBytes: uaBytes}
		}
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
		SignerInfos: []signerInfo{si},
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
