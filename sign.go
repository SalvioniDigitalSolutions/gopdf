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
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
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
	// FieldMDP holds the optional /FieldMDP field-locking transform (§12.8.2.4).
	FieldMDP *FieldMDP
	// UsageRights holds the optional /UR3 usage-rights transform (§12.8.2.3).
	UsageRights *UsageRights
	// IsDocumentTimestamp is true for PAdES-LTA standalone document timestamps
	// (/Type /DocTimeStamp or /SubFilter /ETSI.RFC3161).
	IsDocumentTimestamp bool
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
	certs           []*x509.Certificate // /Cert entries (used by adbe.x509.rsa_sha1)
	fromReader      bool                // populated by Reader.Signatures
	hasContentsSpan bool                // true iff /Contents is a direct hex string token in the sig dict
	contentsStart   int64               // exact file offset of '<' of /Contents
	contentsEnd     int64               // exact file offset immediately after '>' of /Contents
	// sigContents is the parsed /Contents string of an unencrypted
	// document's signature dictionary, cross-checked against the
	// ByteRange gap (hasSigContents records that it was read).
	sigContents    []byte
	hasSigContents bool
}

// HasSignatures reports whether the document carries any signature.
func (r *Reader) HasSignatures() bool {
	for _, w := range r.formWidgets() {
		if w.field.Type != FieldSignature {
			continue
		}
		if _, ok := r.resolve(w.fieldD["V"]).(Dict); ok {
			return true
		}
	}
	return false
}

// Signatures lists the document's signatures.
func (r *Reader) Signatures() []Signature {
	var out []Signature
	for _, w := range r.formWidgets() {
		if w.field.Type != FieldSignature {
			continue
		}
		sigVal := w.fieldD["V"]
		sig, ok := r.resolve(sigVal).(Dict)
		if !ok {
			continue // an empty signature field, waiting to be signed
		}
		s := Signature{Field: w.field.Name, r: r, fromReader: true}
		if r.crypt == nil {
			// /Contents is exempt from encryption, so the parsed string is
			// only the signature bytes when nothing is encrypted.
			if c, ok := r.resolve(sig["Contents"]).(String); ok {
				s.sigContents = []byte(c)
				s.hasSigContents = true
			}
		}
		if sf, ok := r.resolve(sig["SubFilter"]).(Name); ok {
			s.subFilter = string(sf)
			s.SubFilter = string(sf)
		}
		if s.subFilter == "ETSI.RFC3161" {
			s.IsDocumentTimestamp = true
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
			brValid := true
			br := make([]int, 0, len(arr))
			for _, e := range arr {
				iv, ok := r.resolve(e).(int64)
				if !ok || iv < math.MinInt || iv > math.MaxInt {
					brValid = false
					break
				}
				br = append(br, int(iv))
			}
			if brValid {
				s.ByteRange = br
			}
		}
		sz := r.fileSize()
		if len(s.ByteRange) == 4 && s.ByteRange[0] == 0 &&
			s.ByteRange[1] >= 0 && s.ByteRange[2] >= s.ByteRange[1] && s.ByteRange[3] >= 0 {
			b2, b3 := int64(s.ByteRange[2]), int64(s.ByteRange[3])
			if b2 <= sz && b3 <= sz-b2 && b2+b3 >= sz-2 {
				s.CoversWholeFile = true
			}
		}
		s.contentsStart, s.contentsEnd, s.hasContentsSpan = r.findSignatureContentsSpan(w, sigVal, sig)
		if s.hasContentsSpan {
			s.blob = r.signatureBlobSpan(s.contentsStart, s.contentsEnd)
		}
		s.certs = r.signatureCerts(sig)
		if cert := signerCertificate(s.blob); cert != nil {
			s.Certificate = cert
			s.Signer = cert.Subject.CommonName
		} else if len(s.certs) > 0 {
			s.Certificate = s.certs[0]
			s.Signer = s.certs[0].Subject.CommonName
		}
		if ts := extractSignatureTimestamp(s.blob, s.subFilter); ts != nil {
			s.Timestamp = ts
		}
		// A certifying signature or /FieldMDP transform restricts later changes.
		if refs, ok := r.resolve(sig["Reference"]).(Array); ok {
			for _, e := range refs {
				ref, ok := r.resolve(e).(Dict)
				if !ok {
					continue
				}
				switch r.resolve(ref["TransformMethod"]) {
				case Name("DocMDP"):
					s.Certified = true
					s.Permissions = 2
					if params, ok := r.resolve(ref["TransformParams"]).(Dict); ok {
						if p, ok := toInt(r.resolve(params["P"])); ok {
							s.Permissions = p
						}
					}
				case Name("FieldMDP"):
					if fm := parseFieldMDP(r, ref); fm != nil {
						s.FieldMDP = fm
					}
				case Name("UR3"), Name("UR"):
					if ur := parseUsageRights(r, ref); ur != nil {
						s.UsageRights = ur
					}
				}
			}
		}
		out = append(out, s)
	}
	return out
}

// UsageRights holds ISO 32000-1 §12.8.2.3 /UR3 signature usage rights
// transform parameters (/TransformMethod /UR3).
type UsageRights struct {
	Document  []string // /Document rights (e.g. "FullSave")
	Form      []string // /Form rights (e.g. "Add", "FillIn", "Import", "Export")
	Annots    []string // /Annots rights (e.g. "Create", "Delete", "Modify", "Copy")
	EF        []string // /EF embedded-file rights
	Signature []string // /Signature rights (e.g. "Modify")
	Msg       string   // /Msg message
	P         bool     // /P restrict other permissions
}

// HasUsageRights reports whether the document catalog's /Perms dictionary
// carries a /UR3 usage-rights signature (ISO 32000-1 §12.8.2.3).
func (r *Reader) HasUsageRights() bool {
	perms, ok := r.resolve(r.Catalog()["Perms"]).(Dict)
	if !ok {
		return false
	}
	_, ok = r.resolve(perms["UR3"]).(Dict)
	return ok
}

func parseUsageRights(r *Reader, ref Dict) *UsageRights {
	params, ok := r.resolve(ref["TransformParams"]).(Dict)
	if !ok {
		return nil
	}
	readNames := func(key Name) []string {
		arr, ok := r.resolve(params[key]).(Array)
		if !ok {
			return nil
		}
		var out []string
		for _, item := range arr {
			if nm, ok := r.resolve(item).(Name); ok {
				out = append(out, string(nm))
			}
		}
		return out
	}
	ur := &UsageRights{
		Document:  readNames("Document"),
		Form:      readNames("Form"),
		Annots:    readNames("Annots"),
		EF:        readNames("EF"),
		Signature: readNames("Signature"),
	}
	if msg, ok := r.resolve(params["Msg"]).(String); ok {
		ur.Msg = decodeTextString(msg)
	}
	if p, ok := r.resolve(params["P"]).(bool); ok {
		ur.P = p
	}
	return ur
}

// signatureBlob returns a signature's raw CMS bytes from the ByteRange gap
// only, enforcing maxSigGapBytes and never falling back to /Contents.
func (r *Reader) signatureBlob(sig Dict, byteRange []int) []byte {
	if r.validateByteRangeOnReader(byteRange) != nil {
		return nil
	}
	return r.signatureBlobSpan(int64(byteRange[1]), int64(byteRange[2]))
}

// signatureBlobSpan reads and hex-decodes a direct /Contents hex string token
// spanning [open, end) in the file, enforcing maxSigGapBytes so crafted
// streaming PDFs cannot trigger unbounded allocations.
func (r *Reader) signatureBlobSpan(open, end int64) []byte {
	gapLen := end - open
	if open < 0 || gapLen < 2 || gapLen > maxSigGapBytes || end > r.fileSize() {
		return nil
	}
	rawGap, err := r.readAtRange(open, gapLen)
	if err != nil || len(rawGap) < 2 || rawGap[0] != '<' || rawGap[len(rawGap)-1] != '>' {
		return nil
	}
	blob, ok := decodeHexString(rawGap[1 : len(rawGap)-1])
	if !ok {
		return nil
	}
	return blob
}

type dictScanStatus int

const (
	dictScanInvalid dictScanStatus = iota
	dictScanNeedMore
	dictScanOK
)

// findSignatureContentsSpan locates the exact file byte span [start, end)
// (inclusive of '<' and '>') of the signature dictionary's direct /Contents
// hexadecimal string token. Indirect /Contents references, signature dicts
// inside compressed object streams, duplicate /Contents keys, non-hex values,
// and spans exceeding maxSigGapBytes are rejected.
func (r *Reader) findSignatureContentsSpan(w *widget, sigVal any, sig Dict) (int64, int64, bool) {
	if _, isIndirect := sig["Contents"].(Ref); isIndirect {
		return 0, 0, false
	}
	var (
		targetRef Ref
		keyPath   []Name
	)
	if sigRef, ok := sigVal.(Ref); ok {
		targetRef = sigRef
		keyPath = []Name{"Contents"}
	} else if _, ok := sigVal.(Dict); ok {
		fieldRef, ok := w.fieldNode.(Ref)
		if !ok {
			return 0, 0, false
		}
		targetRef = fieldRef
		keyPath = []Name{"V", "Contents"}
	} else {
		return 0, 0, false
	}
	entry, exists := r.xref[targetRef.Num]
	if !exists || entry.inObjStm || entry.offset < 0 || entry.gen != targetRef.Gen {
		return 0, 0, false
	}
	objOff := entry.offset
	sz := r.fileSize()
	if objOff >= sz {
		return 0, 0, false
	}
	const maxSigObjWindow = maxSigGapBytes + (64 << 10)
	scanOnce := func(buf []byte) (int, int, dictScanStatus) {
		p := &parser{data: buf, pos: 0, r: r}
		objNum, err := p.expectInt()
		if err != nil {
			if errors.Is(err, io.EOF) || nearWindowEnd(buf, p.pos) {
				return 0, 0, dictScanNeedMore
			}
			return 0, 0, dictScanInvalid
		}
		genNum, err := p.expectInt()
		if err != nil {
			if errors.Is(err, io.EOF) || nearWindowEnd(buf, p.pos) {
				return 0, 0, dictScanNeedMore
			}
			return 0, 0, dictScanInvalid
		}
		if int(objNum) != targetRef.Num || int(genNum) != targetRef.Gen {
			return 0, 0, dictScanInvalid
		}
		if err := p.expectKeyword("obj"); err != nil {
			if errors.Is(err, io.EOF) || nearWindowEnd(buf, p.pos) {
				return 0, 0, dictScanNeedMore
			}
			return 0, 0, dictScanInvalid
		}
		return scanDictHexKeySpan(p, keyPath)
	}
	if r.src == nil {
		s, e, st := scanOnce(r.data[objOff:])
		if st != dictScanOK || int64(e-s) > maxSigGapBytes {
			return 0, 0, false
		}
		return objOff + int64(s), objOff + int64(e), true
	}
	for win := int64(4096); ; win *= 2 {
		if win > maxSigObjWindow {
			win = maxSigObjWindow
		}
		if objOff+win > sz {
			win = sz - objOff
		}
		buf, err := r.readAtRange(objOff, win)
		if err != nil {
			return 0, 0, false
		}
		s, e, st := scanOnce(buf)
		switch st {
		case dictScanOK:
			if int64(e-s) > maxSigGapBytes {
				return 0, 0, false
			}
			return objOff + int64(s), objOff + int64(e), true
		case dictScanNeedMore:
			if objOff+win >= sz || win >= maxSigObjWindow {
				return 0, 0, false
			}
			continue
		default:
			return 0, 0, false
		}
	}
}

func scanDictHexKeySpan(p *parser, path []Name) (int, int, dictScanStatus) {
	if len(path) == 0 {
		return 0, 0, dictScanInvalid
	}
	p.skipWS()
	if p.pos+2 > len(p.data) {
		return 0, 0, dictScanNeedMore
	}
	if p.data[p.pos] != '<' || p.data[p.pos+1] != '<' {
		return 0, 0, dictScanInvalid
	}
	p.pos += 2
	foundCount := 0
	foundStart, foundEnd := 0, 0
	for {
		p.skipWS()
		if p.pos >= len(p.data) {
			return 0, 0, dictScanNeedMore
		}
		if p.data[p.pos] == '>' {
			if p.pos+1 >= len(p.data) {
				return 0, 0, dictScanNeedMore
			}
			if p.data[p.pos+1] == '>' {
				p.pos += 2
				break
			}
			return 0, 0, dictScanInvalid
		}
		if p.data[p.pos] != '/' {
			if nearWindowEnd(p.data, p.pos) {
				return 0, 0, dictScanNeedMore
			}
			return 0, 0, dictScanInvalid
		}
		keyVal, err := p.name()
		if err != nil {
			if nearWindowEnd(p.data, p.pos) {
				return 0, 0, dictScanNeedMore
			}
			return 0, 0, dictScanInvalid
		}
		key := keyVal.(Name)
		p.skipWS()
		if p.pos >= len(p.data) {
			return 0, 0, dictScanNeedMore
		}
		if key == path[0] {
			foundCount++
			if foundCount > 1 {
				return 0, 0, dictScanInvalid
			}
			if len(path) > 1 {
				s, e, st := scanDictHexKeySpan(p, path[1:])
				if st != dictScanOK {
					return 0, 0, st
				}
				foundStart, foundEnd = s, e
			} else {
				if p.data[p.pos] != '<' {
					return 0, 0, dictScanInvalid
				}
				if p.pos+1 >= len(p.data) {
					return 0, 0, dictScanNeedMore
				}
				if p.data[p.pos+1] == '<' {
					return 0, 0, dictScanInvalid
				}
				valStart := p.pos
				if _, err := p.hexString(); err != nil {
					if p.pos >= len(p.data) {
						return 0, 0, dictScanNeedMore
					}
					return 0, 0, dictScanInvalid
				}
				foundStart, foundEnd = valStart, p.pos
			}
			continue
		}
		if _, err := p.next(); err != nil {
			if errors.Is(err, io.EOF) || nearWindowEnd(p.data, p.pos) {
				return 0, 0, dictScanNeedMore
			}
			return 0, 0, dictScanInvalid
		}
	}
	if foundCount != 1 {
		return 0, 0, dictScanInvalid
	}
	return foundStart, foundEnd, dictScanOK
}

// validateByteRange verifies that s.ByteRange is syntactically valid on s.r
// and, for signatures parsed from a PDF Reader, that its unsigned gap matches
// the exact direct /Contents hex string token of the signature dictionary.
func (s Signature) validateByteRange() error {
	if s.r == nil {
		return errors.New("gopdf: signature is not bound to a document")
	}
	if err := s.r.validateByteRangeOnReader(s.ByteRange); err != nil {
		return err
	}
	if s.fromReader {
		if !s.hasContentsSpan {
			return errors.New("gopdf: signature /Contents must be a direct hex string in the signature dictionary")
		}
		if int64(s.ByteRange[1]) != s.contentsStart || int64(s.ByteRange[2]) != s.contentsEnd {
			return errors.New("gopdf: signature ByteRange gap does not match signature dictionary /Contents token")
		}
		if s.r.crypt == nil && (!s.hasSigContents || !bytes.Equal(s.blob, s.sigContents)) {
			return errors.New("gopdf: signature /Contents does not match ByteRange gap")
		}
	}
	return nil
}

// signatureCerts parses the /Cert entry (single DER string or array of DER
// strings) used by legacy /SubFilter /adbe.x509.rsa_sha1 signatures (§12.8.3.2).
func (r *Reader) signatureCerts(sig Dict) []*x509.Certificate {
	raw := r.resolve(sig["Cert"])
	if raw == nil {
		return nil
	}
	var out []*x509.Certificate
	parseOne := func(v any) {
		if s, ok := r.resolve(v).(String); ok && len(s) > 0 {
			if c, err := parseCertificateCompat([]byte(s)); err == nil {
				out = append(out, c)
			}
		}
	}
	switch t := raw.(type) {
	case String:
		parseOne(t)
	case Array:
		for _, item := range t {
			parseOne(item)
		}
	}
	return out
}

// verifyX509RSASHA1 verifies a legacy ISO 32000-1 §12.8.3.2
// /SubFilter /adbe.x509.rsa_sha1 signature (DER OCTET STRING wrapping raw
// PKCS#1 v1.5 RSA signature + X.509 certificate(s) in /Cert).
func (s Signature) verifyX509RSASHA1() (*x509.Certificate, []*x509.Certificate, error) {
	if s.r == nil {
		return nil, nil, errors.New("gopdf: signature is not bound to a document")
	}
	if len(s.blob) == 0 {
		return nil, nil, errors.New("gopdf: adbe.x509.rsa_sha1 signature carries no /Contents data")
	}
	if len(s.certs) == 0 {
		return nil, nil, errors.New("gopdf: adbe.x509.rsa_sha1 signature carries no /Cert certificate")
	}
	if err := s.validateByteRange(); err != nil {
		return nil, nil, err
	}
	signer := s.certs[0]
	rsaPub, ok := signer.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, nil, errors.New("gopdf: adbe.x509.rsa_sha1 certificate does not hold an RSA public key")
	}

	// ISO 32000-1 §12.8.3.2: /Contents is a DER-encoded OCTET STRING
	// containing the PKCS#1 signature (possibly followed by zero padding from
	// the hex placeholder). Some producers omit the OCTET STRING wrapper.
	sigBytes := s.blob
	var unwrapped []byte
	if rest, err := asn1.Unmarshal(s.blob, &unwrapped); err == nil && len(unwrapped) > 0 {
		allZero := true
		for _, b := range rest {
			if b != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			sigBytes = unwrapped
		}
	}

	// Try SHA-1 first (the nominal algorithm), then SHA-256/384/512 per
	// ISO 32000-1 §12.8.3.2 / Adobe Acrobat practice.
	algs := []struct {
		h crypto.Hash
		n func() hash.Hash
	}{
		{crypto.SHA1, sha1.New},
		{crypto.SHA256, sha256.New},
		{crypto.SHA384, sha512.New384},
		{crypto.SHA512, sha512.New},
	}
	var lastErr error
	for _, alg := range algs {
		hh := alg.n()
		if err := s.r.writeByteRangeTo(hh, s.ByteRange); err != nil {
			return nil, nil, err
		}
		if err := rsa.VerifyPKCS1v15(rsaPub, alg.h, hh.Sum(nil), sigBytes); err == nil {
			return signer, s.certs, nil
		} else {
			lastErr = err
		}
	}
	return nil, nil, fmt.Errorf("gopdf: adbe.x509.rsa_sha1 signature verification failed: %w", lastErr)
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
	if s.subFilter == "adbe.x509.rsa_sha1" {
		_, _, err := s.verifyX509RSASHA1()
		return err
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
// carried in the signature's CMS blob are automatically offered as
// intermediates alongside opts.Intermediates. If opts.KeyUsages is nil,
// any extended key usage is accepted so document-signing certificates are
// not rejected under Go's default TLS server check.
func (s Signature) VerifyWith(opts x509.VerifyOptions) ([][]*x509.Certificate, error) {
	if s.subFilter == "ETSI.RFC3161" {
		return s.VerifyTimestampWith(opts)
	}
	if err := checkOfflineVerifyRoots(opts.Roots); err != nil {
		return nil, err
	}
	var signer *x509.Certificate
	var allCerts []*x509.Certificate
	var err error
	if s.subFilter == "adbe.x509.rsa_sha1" {
		signer, allCerts, err = s.verifyX509RSASHA1()
	} else {
		signer, allCerts, err = s.verifyCMS()
	}
	if err != nil {
		return nil, err
	}
	if err := checkLeafSigningKeyUsage(signer); err != nil {
		return nil, err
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
	// Also offer certificates stored locally in /DSS and /DSS /VRI as intermediates.
	if s.r != nil {
		if dss := s.r.DSS(); dss != nil {
			addDSSCerts := func(raws [][]byte) {
				for _, raw := range raws {
					if c, err := parseCertificateCompat(raw); err == nil && !bytes.Equal(c.Raw, signer.Raw) {
						opts.Intermediates.AddCert(c)
					}
				}
			}
			addDSSCerts(dss.Certs)
			if vri, ok := dss.VRI[s.VRIKey()]; ok {
				addDSSCerts(vri.Certs)
			}
		}
	}
	if len(opts.KeyUsages) == 0 {
		opts.KeyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageAny}
	}
	chains, err := signer.Verify(opts)
	if err != nil {
		return nil, fmt.Errorf("gopdf: certificate verification failed: %w", err)
	}
	if status, revErr := s.CheckRevocation(chains, opts.CurrentTime); status == RevocationRevoked {
		return nil, revErr
	}
	return chains, nil
}

// VerifyChain verifies the signature cryptographically, builds and validates
// the signer certificate chain strictly offline against roots and intermediates
// (supporting both standard RSA/ECDSA/Ed25519 and ISO/TS 32002 secp256k1,
// Brainpool, and Ed448 CAs), and checks offline revocation data.
func (s Signature) VerifyChain(roots, intermediates []*x509.Certificate, at time.Time) ([][]*x509.Certificate, error) {
	if s.subFilter == "ETSI.RFC3161" {
		return s.VerifyTimestampChain(roots, intermediates, at)
	}
	if len(roots) == 0 {
		return nil, errors.New("gopdf: VerifyChain requires at least one trusted root certificate")
	}
	var signer *x509.Certificate
	var allCerts []*x509.Certificate
	var err error
	if s.subFilter == "adbe.x509.rsa_sha1" {
		signer, allCerts, err = s.verifyX509RSASHA1()
	} else {
		signer, allCerts, err = s.verifyCMS()
	}
	if err != nil {
		return nil, err
	}
	if err := checkLeafSigningKeyUsage(signer); err != nil {
		return nil, err
	}
	combined := append([]*x509.Certificate(nil), intermediates...)
	for _, c := range allCerts {
		if !bytes.Equal(c.Raw, signer.Raw) {
			combined = append(combined, c)
		}
	}
	if s.r != nil {
		if dss := s.r.DSS(); dss != nil {
			addDSS := func(raws [][]byte) {
				for _, raw := range raws {
					if c, err := parseCertificateCompat(raw); err == nil && !bytes.Equal(c.Raw, signer.Raw) {
						combined = append(combined, c)
					}
				}
			}
			addDSS(dss.Certs)
			if vri, ok := dss.VRI[s.VRIKey()]; ok {
				addDSS(vri.Certs)
			}
		}
	}
	chains, err := verifyCertChainCompat(signer, roots, combined, at)
	if err != nil {
		return nil, err
	}
	if status, revErr := s.CheckRevocation(chains, at); status == RevocationRevoked {
		return nil, revErr
	}
	return chains, nil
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

// checkLeafSigningKeyUsage enforces RFC 5280 §4.2.1.3 on a signing or TSA leaf
// certificate: when the KeyUsage extension is present, it must assert
// digitalSignature or contentCommitment (nonRepudiation).
func checkLeafSigningKeyUsage(cert *x509.Certificate) error {
	if cert != nil && cert.KeyUsage != 0 &&
		cert.KeyUsage&(x509.KeyUsageDigitalSignature|x509.KeyUsageContentCommitment) == 0 {
		return errors.New("gopdf: certificate KeyUsage does not permit digital signatures")
	}
	return nil
}

// verifyCMS validates ByteRange, parses CMS SignedData, verifies the
// digest and cryptographic signature, and returns the signer certificate
// together with all X.509 certificates embedded in the blob.
func (s Signature) verifyCMS() (*x509.Certificate, []*x509.Certificate, error) {
	if s.r == nil {
		return nil, nil, errors.New("gopdf: signature is not bound to a document")
	}
	if len(s.blob) == 0 {
		return nil, nil, errors.New("gopdf: signature carries no CMS data")
	}
	if err := s.validateByteRange(); err != nil {
		return nil, nil, err
	}

	sd, err := parseCMSSignedData(s.blob)
	if err != nil {
		return nil, nil, err
	}
	if len(sd.SignerInfos) != 1 {
		return nil, nil, fmt.Errorf("gopdf: CMS SignedData must contain exactly one SignerInfo (got %d)", len(sd.SignerInfos))
	}
	if !sd.EncapContentInfo.EContentType.Equal(oidData) {
		return nil, nil, fmt.Errorf("gopdf: CMS SignedData eContentType must be id-data (got %v)", sd.EncapContentInfo.EContentType)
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
	if err := s.r.writeByteRangeTo(h, s.ByteRange); err != nil {
		return nil, nil, err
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
		if rest, err := asn1.Unmarshal(sd.EncapContentInfo.EContent.Bytes, &encap); err != nil || len(rest) != 0 {
			return nil, nil, fmt.Errorf("gopdf: malformed encapsulated content: %v", err)
		}
		wantEncap := fileDigest
		if s.subFilter == "adbe.pkcs7.sha1" && hashAlg != crypto.SHA1 {
			sh1 := sha1.New()
			if err := s.r.writeByteRangeTo(sh1, s.ByteRange); err != nil {
				return nil, nil, err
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

	var signedMsg []byte    // raw message (for Ed25519 / Ed448)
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
			return nil, nil, fmt.Errorf("gopdf: malformed CMS signed attributes: %v", err)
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
			case a.Type.Equal(oidSigningCertV2):
				if err := verifySigningCertificateV2Attr(a.Values.Bytes, signer); err != nil {
					return nil, nil, err
				}
			case a.Type.Equal(oidSigningCertV1):
				if err := verifySigningCertificateV1Attr(a.Values.Bytes, signer); err != nil {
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
			if si.SignatureAlgorithm.Algorithm.Equal(oidEd25519) || si.SignatureAlgorithm.Algorithm.Equal(oidEd448) {
				var raw bytes.Buffer
				if err := s.r.writeByteRangeTo(&raw, s.ByteRange); err != nil {
					return nil, nil, err
				}
				signedMsg = raw.Bytes()
			}
		}
	}

	if err := verifyCMSSignatureWithSPKI(signer.PublicKey, signer.RawSubjectPublicKeyInfo, si.SignatureAlgorithm, hashAlg, signedDigest, signedMsg, si.Signature); err != nil {
		return nil, nil, err
	}
	return signer, certs, nil
}

// ErrSigningCertMismatch is returned when a CMS signature carries an
// id-aa-signingCertificate or id-aa-signingCertificateV2 signed attribute whose
// certificate digest does not match the signer's leaf certificate.
var ErrSigningCertMismatch = errors.New("gopdf: signing certificate does not match signingCertificate attribute")

// verifySigningCertificateV2Attr validates a CAdES/PAdES RFC 5035
// id-aa-signingCertificateV2 attribute against the signer's leaf certificate.
func verifySigningCertificateV2Attr(raw []byte, signer *x509.Certificate) error {
	var sc struct {
		Certs []asn1.RawValue
	}
	if trailing, err := asn1.Unmarshal(raw, &sc); err != nil || len(trailing) != 0 || len(sc.Certs) == 0 {
		return errors.New("gopdf: malformed signingCertificateV2 attribute")
	}
	rest := sc.Certs[0].Bytes
	var first asn1.RawValue
	rest, err := asn1.Unmarshal(rest, &first)
	if err != nil {
		return fmt.Errorf("gopdf: malformed ESSCertIDv2: %w", err)
	}
	newHash := sha256.New
	var certHash []byte
	if first.Class == asn1.ClassUniversal && first.Tag == asn1.TagSequence {
		var alg pkix.AlgorithmIdentifier
		if trailing, err := asn1.Unmarshal(first.FullBytes, &alg); err != nil || len(trailing) != 0 {
			return fmt.Errorf("gopdf: malformed ESSCertIDv2 hashAlgorithm: %v", err)
		}
		_, nh, err := cmsDigestHash(alg.Algorithm)
		if err != nil {
			return err
		}
		newHash = nh
		if _, err := asn1.Unmarshal(rest, &certHash); err != nil {
			return fmt.Errorf("gopdf: malformed ESSCertIDv2 certHash: %w", err)
		}
	} else if first.Class == asn1.ClassUniversal && first.Tag == asn1.TagOctetString {
		certHash = first.Bytes
	} else {
		return errors.New("gopdf: malformed ESSCertIDv2 fields")
	}
	hh := newHash()
	hh.Write(signer.Raw)
	want := hh.Sum(nil)
	if !bytes.Equal(want, certHash) {
		return ErrSigningCertMismatch
	}
	return nil
}

// verifySigningCertificateV1Attr validates an RFC 2634 id-aa-signingCertificate
// attribute (SHA-1 digest of the signer certificate).
func verifySigningCertificateV1Attr(raw []byte, signer *x509.Certificate) error {
	var sc struct {
		Certs []struct {
			CertHash []byte
		}
	}
	if trailing, err := asn1.Unmarshal(raw, &sc); err != nil || len(trailing) != 0 || len(sc.Certs) == 0 {
		return errors.New("gopdf: malformed signingCertificate attribute")
	}
	want := sha1.Sum(signer.Raw)
	if !bytes.Equal(want[:], sc.Certs[0].CertHash) {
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
	sz := int64(len(data))
	b1, b2, b3 := int64(br[1]), int64(br[2]), int64(br[3])
	if b1 < 0 || b2 < b1 || b3 < 0 || b2 > sz || b3 > sz-b2 {
		return errors.New("gopdf: signature ByteRange is out of bounds")
	}
	gapLen := b2 - b1
	if gapLen < 2 || gapLen > maxSigGapBytes {
		return errors.New("gopdf: unsigned gap in ByteRange is not the signature hex string")
	}
	gap := data[b1:b2]
	if len(gap) < 2 || gap[0] != '<' || gap[len(gap)-1] != '>' {
		return errors.New("gopdf: unsigned gap in ByteRange is not the signature hex string")
	}
	blob, ok := decodeHexString(gap[1 : len(gap)-1])
	if !ok {
		return errors.New("gopdf: unsigned gap in ByteRange contains non-hexadecimal data")
	}
	if len(blob) == 0 {
		return errors.New("gopdf: unsigned gap in ByteRange is an empty signature")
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
			if c, err := parseCertificateCompat(elem.FullBytes); err == nil {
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
	case oid.Equal(oidSHA3_256):
		return crypto.SHA3_256, newSHA3_256, nil
	case oid.Equal(oidSHA3_384):
		return crypto.SHA3_384, newSHA3_384, nil
	case oid.Equal(oidSHA3_512):
		return crypto.SHA3_512, newSHA3_512, nil
	case oid.Equal(oidSHAKE256):
		return 0, newSHAKE256_64, nil
	default:
		return 0, nil, fmt.Errorf("gopdf: unsupported signature digest algorithm %v", oid)
	}
}

// rsassaPSSParams is used to encode RFC 4055 RSASSA-PSS-params. TrailerField
// omits default:1 here so callers that leave TrailerField at Go's zero value
// omit the optional field cleanly per DER, while rsassaPSSParamsDecode applies
// RFC 4055 defaults on unmarshal.
type rsassaPSSParams struct {
	HashAlgorithm    pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:0"`
	MaskGenAlgorithm pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:1"`
	SaltLength       int                      `asn1:"optional,explicit,tag:2,default:20"`
	TrailerField     int                      `asn1:"optional,explicit,tag:3"`
}

type rsassaPSSParamsDecode struct {
	HashAlgorithm    pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:0"`
	MaskGenAlgorithm pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:1"`
	SaltLength       int                      `asn1:"optional,explicit,tag:2,default:20"`
	TrailerField     int                      `asn1:"optional,explicit,tag:3,default:1"`
}

// parseRSAPSSParams parses and strictly validates RFC 4055 / RFC 8017
// RSASSA-PSS parameters: hashAlgorithm, maskGenAlgorithm (id-mgf1 matching
// hashAlgorithm when present), non-negative saltLength (distinguishing
// explicit 0 from omitted default 20), and trailerField == 1.
func parseRSAPSSParams(sigAlg pkix.AlgorithmIdentifier) (crypto.Hash, int, error) {
	pssHash := crypto.SHA1
	saltLen := 20
	if len(sigAlg.Parameters.FullBytes) == 0 || bytes.Equal(sigAlg.Parameters.FullBytes, asn1.NullBytes) {
		return pssHash, saltLen, nil
	}
	var params rsassaPSSParamsDecode
	rest, err := asn1.Unmarshal(sigAlg.Parameters.FullBytes, &params)
	if err != nil || len(rest) != 0 {
		return 0, 0, fmt.Errorf("gopdf: malformed RSA-PSS parameters: %v", err)
	}
	if len(params.HashAlgorithm.Algorithm) > 0 {
		h, _, err := cmsDigestHash(params.HashAlgorithm.Algorithm)
		if err != nil || h == 0 {
			return 0, 0, fmt.Errorf("gopdf: unsupported RSA-PSS hash algorithm %v", params.HashAlgorithm.Algorithm)
		}
		pssHash = h
	}
	if len(params.MaskGenAlgorithm.Algorithm) > 0 {
		if !params.MaskGenAlgorithm.Algorithm.Equal(oidMGF1) {
			return 0, 0, fmt.Errorf("gopdf: unsupported RSA-PSS maskGenAlgorithm %v", params.MaskGenAlgorithm.Algorithm)
		}
		// id-mgf1 always names its hash (RFC 4055 §2.2); a missing one is
		// malformed rather than an implicit SHA-1.
		if len(params.MaskGenAlgorithm.Parameters.FullBytes) == 0 || bytes.Equal(params.MaskGenAlgorithm.Parameters.FullBytes, asn1.NullBytes) {
			return 0, 0, errors.New("gopdf: missing RSA-PSS MGF1 hash parameters")
		}
		var mgfAlg pkix.AlgorithmIdentifier
		if mgfRest, err := asn1.Unmarshal(params.MaskGenAlgorithm.Parameters.FullBytes, &mgfAlg); err != nil || len(mgfRest) != 0 {
			return 0, 0, fmt.Errorf("gopdf: malformed RSA-PSS MGF1 parameters: %v", err)
		}
		mgfHash, _, err := cmsDigestHash(mgfAlg.Algorithm)
		if err != nil || mgfHash == 0 {
			return 0, 0, fmt.Errorf("gopdf: unsupported RSA-PSS MGF1 hash algorithm %v", mgfAlg.Algorithm)
		}
		if mgfHash != pssHash {
			return 0, 0, errors.New("gopdf: RSA-PSS MGF1 hash does not match hashAlgorithm")
		}
	}
	if params.SaltLength < 0 {
		return 0, 0, errors.New("gopdf: RSA-PSS saltLength must be non-negative")
	}
	if params.TrailerField != 1 {
		return 0, 0, fmt.Errorf("gopdf: unsupported RSA-PSS trailerField %d (must be 1)", params.TrailerField)
	}
	saltLen = params.SaltLength
	return pssHash, saltLen, nil
}

// verifyRSAPSS verifies an RSA-PSS signature using strictly validated
// RSASSA-PSS parameters. When saltLen == 0, it performs strict zero-byte salt
// EMSA-PSS verification (RFC 8017 §9.1.2) because crypto/rsa treats
// SaltLength == 0 as PSSSaltLengthAuto.
func verifyRSAPSS(rsaPub *rsa.PublicKey, pssHash crypto.Hash, saltLen int, digest, sig []byte) error {
	if saltLen == 0 {
		return verifyRSAPSSZeroSalt(rsaPub, pssHash, digest, sig)
	}
	return rsa.VerifyPSS(rsaPub, pssHash, digest, sig, &rsa.PSSOptions{
		SaltLength: saltLen,
		Hash:       pssHash,
	})
}

func verifyRSAPSSZeroSalt(pub *rsa.PublicKey, h crypto.Hash, digest, sig []byte) error {
	if pub == nil || pub.N == nil || pub.E < 2 || !h.Available() {
		return rsa.ErrVerification
	}
	k := pub.Size()
	if len(sig) != k {
		return rsa.ErrVerification
	}
	s := new(big.Int).SetBytes(sig)
	if s.Cmp(pub.N) >= 0 {
		return rsa.ErrVerification
	}
	emBits := pub.N.BitLen() - 1
	emLen := (emBits + 7) / 8
	hLen := h.Size()
	if len(digest) != hLen || emLen < hLen+2 {
		return rsa.ErrVerification
	}
	m := new(big.Int).Exp(s, big.NewInt(int64(pub.E)), pub.N)
	mb := m.Bytes()
	if len(mb) > emLen {
		return rsa.ErrVerification
	}
	em := make([]byte, emLen)
	copy(em[emLen-len(mb):], mb)
	if em[emLen-1] != 0xbc {
		return rsa.ErrVerification
	}
	dbLen := emLen - hLen - 1
	maskedDB := em[:dbLen]
	hVal := em[dbLen : emLen-1]
	topBits := uint(8*emLen - emBits)
	if topBits > 0 && maskedDB[0]&byte(0xff<<(8-topBits)) != 0 {
		return rsa.ErrVerification
	}
	db := make([]byte, dbLen)
	copy(db, maskedDB)
	hh := h.New()
	mgf1XOR(db, hh, hVal)
	if topBits > 0 {
		db[0] &= byte(0xff >> topBits)
	}
	// Strict 0-byte salt: DB must be 0x00*(dbLen-1) || 0x01.
	for i := 0; i < dbLen-1; i++ {
		if db[i] != 0 {
			return rsa.ErrVerification
		}
	}
	if db[dbLen-1] != 0x01 {
		return rsa.ErrVerification
	}
	hh.Reset()
	var zeros [8]byte
	hh.Write(zeros[:])
	hh.Write(digest)
	if subtle.ConstantTimeCompare(hVal, hh.Sum(nil)) != 1 {
		return rsa.ErrVerification
	}
	return nil
}

// mgf1XOR XORs out with the MGF1 mask (RFC 8017 §B.2.1) generated from seed
// using h.
func mgf1XOR(out []byte, h hash.Hash, seed []byte) {
	var counter [4]byte
	for done := 0; done < len(out); {
		h.Reset()
		h.Write(seed)
		h.Write(counter[:])
		mask := h.Sum(nil)
		for i := 0; i < len(mask) && done < len(out); i++ {
			out[done] ^= mask[i]
			done++
		}
		binary.BigEndian.PutUint32(counter[:], binary.BigEndian.Uint32(counter[:])+1)
	}
}

func verifyCMSSignature(pub any, sigAlg pkix.AlgorithmIdentifier, digestHash crypto.Hash, digest, msg, sig []byte) error {
	return verifyCMSSignatureWithSPKI(pub, nil, sigAlg, digestHash, digest, msg, sig)
}

func verifyCMSSignatureWithSPKI(pub any, rawSPKI []byte, sigAlg pkix.AlgorithmIdentifier, digestHash crypto.Hash, digest, msg, sig []byte) error {
	oid := sigAlg.Algorithm
	switch {
	case oid.Equal(oidRSA),
		oid.Equal(oidSHA1WithRSA), oid.Equal(oidSHA256WithRSA),
		oid.Equal(oidSHA384WithRSA), oid.Equal(oidSHA512WithRSA),
		oid.Equal(oidSHA3_256WithRSA), oid.Equal(oidSHA3_384WithRSA),
		oid.Equal(oidSHA3_512WithRSA):
		if digestHash == 0 {
			return errors.New("gopdf: digest algorithm is not permitted for RSA signature")
		}
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("gopdf: signature algorithm is RSA but certificate key is not RSA")
		}
		if expected := sigAlgHash(oid); expected != 0 && expected != digestHash {
			return errors.New("gopdf: signature algorithm hash does not match digest algorithm")
		}
		if isSHA3Hash(digestHash) {
			if err := verifyRSAPKCS1v15SHA3(rsaPub, digestHash, digest, sig); err != nil {
				return fmt.Errorf("gopdf: RSA SHA-3 signature verification failed: %w", err)
			}
			return nil
		}
		if err := rsa.VerifyPKCS1v15(rsaPub, digestHash, digest, sig); err != nil {
			return fmt.Errorf("gopdf: RSA signature verification failed: %w", err)
		}
		return nil

	case oid.Equal(oidRSASSAPSS):
		if digestHash == 0 {
			return errors.New("gopdf: digest algorithm is not permitted for RSA-PSS signature")
		}
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("gopdf: signature algorithm is RSA-PSS but certificate key is not RSA")
		}
		pssHash, saltLen, err := parseRSAPSSParams(sigAlg)
		if err != nil {
			return err
		}
		if pssHash != digestHash {
			return errors.New("gopdf: RSA-PSS hash does not match digest algorithm")
		}
		if err := verifyRSAPSS(rsaPub, pssHash, saltLen, digest, sig); err != nil {
			return fmt.Errorf("gopdf: RSA-PSS signature verification failed: %w", err)
		}
		return nil

	case oid.Equal(oidECDSA),
		oid.Equal(oidECDSAWithSHA1), oid.Equal(oidECDSAWithSHA256),
		oid.Equal(oidECDSAWithSHA384), oid.Equal(oidECDSAWithSHA512),
		oid.Equal(oidECDSAWithSHA3_256), oid.Equal(oidECDSAWithSHA3_384),
		oid.Equal(oidECDSAWithSHA3_512):
		if digestHash == 0 {
			return errors.New("gopdf: digest algorithm is not permitted for ECDSA signature")
		}
		if expected := sigAlgHash(oid); expected != 0 && expected != digestHash {
			return errors.New("gopdf: ECDSA signature algorithm hash does not match digest algorithm")
		}
		if ecPub, ok := pub.(*ecdsa.PublicKey); ok {
			if !ecdsa.VerifyASN1(ecPub, digest, sig) {
				return errors.New("gopdf: ECDSA signature verification failed")
			}
			return nil
		}
		if isoPub, ok := parseISO32002PublicKey(rawSPKI); ok && isoPub.Curve != CurveEd448 {
			if !isoPub.Verify(digest, sig) {
				return errors.New("gopdf: ISO/TS 32002 ECDSA signature verification failed")
			}
			return nil
		}
		return errors.New("gopdf: signature algorithm is ECDSA but certificate key is not ECDSA")

	case oid.Equal(oidEd25519):
		if digestHash != crypto.SHA512 {
			return errors.New("gopdf: Ed25519 CMS signature requires SHA-512 digest algorithm")
		}
		edPub, ok := pub.(ed25519.PublicKey)
		if !ok {
			return errors.New("gopdf: signature algorithm is Ed25519 but certificate key is not Ed25519")
		}
		if !ed25519.Verify(edPub, msg, sig) {
			return errors.New("gopdf: Ed25519 signature verification failed")
		}
		return nil

	case oid.Equal(oidEd448):
		if digestHash != 0 {
			return errors.New("gopdf: Ed448 CMS signature requires SHAKE256 digest algorithm")
		}
		isoPub, ok := parseISO32002PublicKey(rawSPKI)
		if !ok || isoPub.Curve != CurveEd448 {
			return errors.New("gopdf: signature algorithm is Ed448 but certificate key is not Ed448")
		}
		if !isoPub.Verify(msg, sig) {
			return errors.New("gopdf: Ed448 signature verification failed")
		}
		return nil

	default:
		return fmt.Errorf("gopdf: unsupported signature algorithm %v", oid)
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
	case oid.Equal(oidSHA3_256WithRSA), oid.Equal(oidECDSAWithSHA3_256):
		return crypto.SHA3_256
	case oid.Equal(oidSHA3_384WithRSA), oid.Equal(oidECDSAWithSHA3_384):
		return crypto.SHA3_384
	case oid.Equal(oidSHA3_512WithRSA), oid.Equal(oidECDSAWithSHA3_512):
		return crypto.SHA3_512
	default:
		return 0
	}
}

// buildSHA3DigestInfo builds the RFC 8017 / RFC 8702 DigestInfo ASN.1 DER
// structure for RSA PKCS#1 v1.5 signing/verification with SHA-3 (ISO/TS 32001).
func buildSHA3DigestInfo(h crypto.Hash, digest []byte, withNull bool) ([]byte, error) {
	oid, _ := hashOIDAndFunc(h)
	alg := pkix.AlgorithmIdentifier{Algorithm: oid}
	if withNull {
		alg.Parameters = asn1.NullRawValue
	}
	return asn1.Marshal(struct {
		Algorithm pkix.AlgorithmIdentifier
		Digest    []byte
	}{Algorithm: alg, Digest: digest})
}

func verifyRSAPKCS1v15SHA3(pub *rsa.PublicKey, h crypto.Hash, digest, sig []byte) error {
	// Accept both RFC 8702 absent-parameters and explicit-NULL AlgorithmIdentifier.
	diNoNull, err := buildSHA3DigestInfo(h, digest, false)
	if err != nil {
		return err
	}
	if err := rsa.VerifyPKCS1v15(pub, 0, diNoNull, sig); err == nil {
		return nil
	}
	diNull, err := buildSHA3DigestInfo(h, digest, true)
	if err != nil {
		return err
	}
	return rsa.VerifyPKCS1v15(pub, 0, diNull, sig)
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
	oidSignedData        = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 2}
	oidData              = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidContentType       = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 3}
	oidMessageDigest     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 4}
	oidSigningTime       = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 5}
	oidSigningCertV1     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 2, 12}
	oidSigningCertV2     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 2, 47}
	oidSHA1              = asn1.ObjectIdentifier{1, 3, 14, 3, 2, 26}
	oidSHA256            = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}
	oidSHA384            = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 2}
	oidSHA512            = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 3}
	oidSHA3_256          = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 8}
	oidSHA3_384          = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 9}
	oidSHA3_512          = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 10}
	oidRSA               = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 1}
	oidSHA1WithRSA       = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 5}
	oidMGF1              = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 8}
	oidRSASSAPSS         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 10}
	oidSHA256WithRSA     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 11}
	oidSHA384WithRSA     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 12}
	oidSHA512WithRSA     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 13}
	oidSHA3_256WithRSA   = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 13}
	oidSHA3_384WithRSA   = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 14}
	oidSHA3_512WithRSA   = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 15}
	oidECDSA             = asn1.ObjectIdentifier{1, 2, 840, 10045, 2, 1}
	oidECDSAWithSHA1     = asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 1}
	oidECDSAWithSHA256   = asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 3, 2}
	oidECDSAWithSHA384   = asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 3, 3}
	oidECDSAWithSHA512   = asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 3, 4}
	oidECDSAWithSHA3_256 = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 9}
	oidECDSAWithSHA3_384 = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 10}
	oidECDSAWithSHA3_512 = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 11}
	oidEd25519           = asn1.ObjectIdentifier{1, 3, 101, 112}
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
	// FieldMDP, when non-nil, writes a /FieldMDP field-locking transform
	// reference into the signature dictionary (§12.8.2.4, Table 255).
	FieldMDP *FieldMDP
	// PAdES sets /SubFilter to /ETSI.CAdES.detached instead of
	// /adbe.pkcs7.detached.
	PAdES bool
	// UsePSS signs RSA signatures using RSASSA-PSS (RFC 8017 / RFC 4056)
	// with MGF1 matching Hash and salt length equal to the hash length
	// instead of PKCS#1 v1.5.
	UsePSS bool
	// Hash selects the digest algorithm for RSA and ECDSA signatures
	// (crypto.SHA256, crypto.SHA384, or crypto.SHA512; zero defaults to SHA256).
	// Ed25519 always uses SHA-512 per RFC 8419 §3.
	Hash crypto.Hash
	// Appearance, when non-nil, renders a visible signature box on a page
	// (or inside an existing unsigned signature field matching FieldName).
	Appearance *SignatureAppearance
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

func (o SignOptions) effectiveHash() crypto.Hash {
	if o.Certificate != nil && o.Certificate.PublicKeyAlgorithm == x509.Ed25519 {
		return crypto.SHA512
	}
	switch o.Hash {
	case crypto.SHA384, crypto.SHA512, crypto.SHA3_256, crypto.SHA3_384, crypto.SHA3_512:
		return o.Hash
	default:
		return crypto.SHA256
	}
}

func hashOIDAndFunc(h crypto.Hash) (asn1.ObjectIdentifier, func([]byte) []byte) {
	switch h {
	case crypto.SHA1:
		return oidSHA1, func(b []byte) []byte { s := sha1.Sum(b); return s[:] }
	case crypto.SHA384:
		return oidSHA384, func(b []byte) []byte { s := sha512.Sum384(b); return s[:] }
	case crypto.SHA512:
		return oidSHA512, func(b []byte) []byte { s := sha512.Sum512(b); return s[:] }
	case crypto.SHA3_256:
		return oidSHA3_256, sumSHA3_256
	case crypto.SHA3_384:
		return oidSHA3_384, sumSHA3_384
	case crypto.SHA3_512:
		return oidSHA3_512, sumSHA3_512
	default:
		return oidSHA256, sha256Sum
	}
}

func ecdsaSigOID(h crypto.Hash) asn1.ObjectIdentifier {
	switch h {
	case crypto.SHA1:
		return oidECDSAWithSHA1
	case crypto.SHA384:
		return oidECDSAWithSHA384
	case crypto.SHA512:
		return oidECDSAWithSHA512
	case crypto.SHA3_256:
		return oidECDSAWithSHA3_256
	case crypto.SHA3_384:
		return oidECDSAWithSHA3_384
	case crypto.SHA3_512:
		return oidECDSAWithSHA3_512
	default:
		return oidECDSAWithSHA256
	}
}

func rsaSHA3SigOID(h crypto.Hash) asn1.ObjectIdentifier {
	switch h {
	case crypto.SHA3_256:
		return oidSHA3_256WithRSA
	case crypto.SHA3_384:
		return oidSHA3_384WithRSA
	case crypto.SHA3_512:
		return oidSHA3_512WithRSA
	default:
		return oidRSA
	}
}

// buildCMS produces the detached signature blob covering digest.
func buildCMS(opts SignOptions, digest []byte) ([]byte, error) {
	return buildCMSWithMAC(opts, digest, nil)
}

// buildCMSWithMAC produces the detached CMS SignedData signature blob covering
// digest, optionally embedding an ISO/TS 32004:2024 AttachedToSig PDF MAC
// AuthenticatedData token inside SignerInfo.UnsignedAttrs alongside any
// RFC 3161 timestamp token.
func buildCMSWithMAC(opts SignOptions, digest, pdfMacToken []byte) ([]byte, error) {
	if len(pdfMacToken) == 0 {
		return buildCMSWithMACFn(opts, digest, nil)
	}
	return buildCMSWithMACFn(opts, digest, func([]byte) ([]byte, error) {
		return pdfMacToken, nil
	})
}

// buildCMSWithMACFn produces the detached CMS SignedData signature blob covering
// digest and, when macFn is non-nil, invokes macFn with SignerInfo.Signature so
// the embedded AttachedToSig MAC can bind oidPDFSignatureDigest.
func buildCMSWithMACFn(opts SignOptions, digest []byte, macFn func(sigValue []byte) ([]byte, error)) ([]byte, error) {
	when := opts.When
	if when.IsZero() {
		when = time.Now()
	}
	signedForm, carriedForm, err := buildSignedAttributes(digest, when, opts.Certificate, opts.PAdES)
	if err != nil {
		return nil, err
	}

	hAlg := opts.effectiveHash()
	hOID, sumFn := hashOIDAndFunc(hAlg)

	var (
		signature []byte
		digestAlg pkix.AlgorithmIdentifier
		sigAlg    pkix.AlgorithmIdentifier
	)
	var isoCurve ISO32002Curve
	if k, ok := opts.Key.(*ISO32002Key); ok {
		isoCurve = k.Curve
	} else if pub, ok := parseISO32002PublicKey(opts.Certificate.RawSubjectPublicKeyInfo); ok {
		isoCurve = pub.Curve
	}
	switch {
	case isoCurve == CurveEd448:
		// RFC 8419 §3 / ISO/TS 32002: Ed448 in CMS uses SHAKE256 as digestAlgorithm
		// and signs the DER-encoded SignedAttributes directly without pre-hashing.
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHAKE256}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidEd448}
		signature, err = opts.Key.Sign(rand.Reader, signedForm, crypto.Hash(0))
	case opts.Certificate.PublicKeyAlgorithm == x509.ECDSA || isoCurve != 0:
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: hOID}
		if !isSHA3Hash(hAlg) {
			digestAlg.Parameters = asn1.NullRawValue
		}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: ecdsaSigOID(hAlg)}
		signature, err = opts.Key.Sign(rand.Reader, sumFn(signedForm), hAlg)
	case opts.Certificate.PublicKeyAlgorithm == x509.Ed25519:
		// RFC 8419 §3: Ed25519 in CMS uses SHA-512 as digestAlgorithm and
		// signs the DER-encoded SignedAttributes directly without pre-hashing.
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: oidSHA512}
		sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidEd25519}
		signature, err = opts.Key.Sign(rand.Reader, signedForm, crypto.Hash(0))
	default:
		digestAlg = pkix.AlgorithmIdentifier{Algorithm: hOID}
		if !isSHA3Hash(hAlg) {
			digestAlg.Parameters = asn1.NullRawValue
		}
		if opts.UsePSS {
			hashAlg := digestAlg
			mgfParam, mErr := asn1.Marshal(hashAlg)
			if mErr != nil {
				return nil, mErr
			}
			pssParams, mErr := asn1.Marshal(rsassaPSSParams{
				HashAlgorithm: hashAlg,
				MaskGenAlgorithm: pkix.AlgorithmIdentifier{
					Algorithm:  oidMGF1,
					Parameters: asn1.RawValue{FullBytes: mgfParam},
				},
				SaltLength: hAlg.Size(),
			})
			if mErr != nil {
				return nil, mErr
			}
			sigAlg = pkix.AlgorithmIdentifier{
				Algorithm:  oidRSASSAPSS,
				Parameters: asn1.RawValue{FullBytes: pssParams},
			}
			signature, err = opts.Key.Sign(rand.Reader, sumFn(signedForm), &rsa.PSSOptions{
				SaltLength: rsa.PSSSaltLengthEqualsHash,
				Hash:       hAlg,
			})
		} else if isSHA3Hash(hAlg) {
			// ISO/TS 32001 / RFC 8702: PKCS#1 v1.5 RSA with SHA-3 DigestInfo.
			sigAlg = pkix.AlgorithmIdentifier{Algorithm: rsaSHA3SigOID(hAlg)}
			di, mErr := buildSHA3DigestInfo(hAlg, sumFn(signedForm), false)
			if mErr != nil {
				return nil, mErr
			}
			signature, err = opts.Key.Sign(rand.Reader, di, crypto.Hash(0))
		} else {
			sigAlg = pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue}
			signature, err = opts.Key.Sign(rand.Reader, sumFn(signedForm), hAlg)
		}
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
	var unsignedAttrs [][]byte
	if opts.TimestampFunc != nil {
		tsToken, err := opts.TimestampFunc(signature)
		if err != nil {
			return nil, fmt.Errorf("gopdf: timestamp callback failed: %w", err)
		}
		if len(tsToken) > 0 {
			attrBytes, err := asn1.Marshal(attribute{
				Type:   oidTimestampToken,
				Values: asn1.RawValue{FullBytes: append(derHeader(0x31, len(tsToken)), tsToken...)},
			})
			if err != nil {
				return nil, fmt.Errorf("gopdf: encode timestamp attribute: %w", err)
			}
			unsignedAttrs = append(unsignedAttrs, attrBytes)
		}
	}
	if macFn != nil {
		pdfMacToken, err := macFn(signature)
		if err != nil {
			return nil, err
		}
		if len(pdfMacToken) > 0 {
			macAttr, err := encodeUnsignedPDFMacAttr(pdfMacToken)
			if err != nil {
				return nil, fmt.Errorf("gopdf: encode PDF MAC attribute: %w", err)
			}
			unsignedAttrs = append(unsignedAttrs, macAttr)
		}
	}
	if len(unsignedAttrs) > 0 {
		si.UnsignedAttrs = asn1.RawValue{FullBytes: derSet(0xA1, unsignedAttrs)}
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
