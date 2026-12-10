package gopdf

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"fmt"
	"hash"
	"strings"
)

// ISO/TS 32004:2024 — Integrity protection in encrypted PDF 2.0 documents.
//
// Adds whole-file authenticated integrity protection via a CMS AuthenticatedData
// token (RFC 5652 §9) embedded in the trailer's /AuthCode dictionary, keyed via
// RFC 5869 HKDF from the document's file encryption key and the 32-byte
// /Encrypt /KDFSalt entry, with permission bit 13 set to 0 for downgrade
// protection and Catalog /Extensions /ISO_ ExtensionLevel 32004.

// MACAlgorithm selects the HMAC digest algorithm used for ISO/TS 32004:2024
// encrypted-document integrity protection.
type MACAlgorithm int

const (
	// MACNone disables ISO/TS 32004 MAC generation.
	MACNone MACAlgorithm = iota
	// MACSHA256 uses HMAC-SHA-256 with SHA-256 content digest.
	MACSHA256
	// MACSHA384 uses HMAC-SHA-384 with SHA-384 content digest.
	MACSHA384
	// MACSHA512 uses HMAC-SHA-512 with SHA-512 content digest.
	MACSHA512
)

// ErrMACTampered is returned by Reader.VerifyMAC when an ISO/TS 32004:2024 PDF
// MAC token fails verification, covers an incomplete range, or is missing when
// permission bit 13 mandates MAC integrity protection.
var ErrMACTampered = errors.New("gopdf: ISO/TS 32004 MAC integrity verification failed")

var (
	oidAuthData           = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 1, 2}
	oidPDFMacData         = asn1.ObjectIdentifier{1, 0, 32004, 1, 0} // ISO/TS 32004 AttachedToSig CMS unsigned attribute
	oidPDFSignatureDigest = asn1.ObjectIdentifier{1, 0, 32004, 1, 1} // ISO/TS 32004 signature value digest authenticated attribute
	oidHMACSHA256         = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 9}
	oidHMACSHA384         = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 10}
	oidHMACSHA512         = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 11}
)

const (
	macPlaceholderReserve = 512
	macByteRangeKey       = "/ByteRange "
	macTokenKey           = "/MAC "
)

// EnableEncryptionMAC enables ISO/TS 32004:2024 whole-file MAC integrity
// protection on an encrypted PDF 2.0 document (AES256, AES256GCM, or
// public-key V=5 encryption). Passing MACNone disables it.
func (d *Document) EnableEncryptionMAC(alg MACAlgorithm) {
	d.encryptMAC = alg
}

// HasMAC reports whether the document trailer carries an ISO/TS 32004:2024
// /AuthCode integrity dictionary.
func (r *Reader) HasMAC() bool {
	_, ok := r.resolve(r.trailer["AuthCode"]).(Dict)
	return ok
}

// MACRequired reports whether the document's /Encrypt dictionary mandates
// ISO/TS 32004:2024 MAC integrity protection (V>=5 with permission bit 13
// cleared to 0 in /P, in the bits authenticated by /Perms, or in authenticated
// public-key recipient permissions, or /KDFSalt present).
func (r *Reader) MACRequired() bool {
	enc, ok := r.resolve(r.trailer["Encrypt"]).(Dict)
	if !ok {
		return false
	}
	v, _ := toInt(r.resolve(enc["V"]))
	if v < 5 && (r.crypt == nil || r.crypt.r < 5) {
		return false
	}
	if _, ok := r.resolve(enc["KDFSalt"]).(String); ok {
		return true
	}
	if r.crypt != nil && r.crypt.hasRecipPerms && (r.crypt.recipPerms&(1<<12)) == 0 {
		return true
	}
	// The bits authenticated by /Perms win over an edited /P.
	if r.crypt != nil && r.crypt.hasPermsP && (r.crypt.permsP&(1<<12)) == 0 {
		return true
	}
	if pVal, ok := toInt(r.resolve(enc["P"])); ok {
		return (uint32(int32(pVal)) & (1 << 12)) == 0
	}
	return false
}

// VerifyMAC validates the ISO/TS 32004:2024 /AuthCode CMS AuthenticatedData
// MAC over the entire encrypted document. Returns nil when the MAC is valid,
// or an error wrapping ErrMACTampered if tampered or missing when required.
func (r *Reader) VerifyMAC() error {
	if r.crypt == nil {
		return errors.New("gopdf: document is not encrypted")
	}
	authCode, ok := r.resolve(r.trailer["AuthCode"]).(Dict)
	if !ok {
		if r.MACRequired() {
			return fmt.Errorf("%w: mandatory /AuthCode entry is missing", ErrMACTampered)
		}
		return errors.New("gopdf: document has no ISO/TS 32004 /AuthCode dictionary")
	}
	enc, ok := r.resolve(r.trailer["Encrypt"]).(Dict)
	if !ok {
		return fmt.Errorf("%w: missing /Encrypt dictionary", ErrMACTampered)
	}
	saltStr, ok := r.resolve(enc["KDFSalt"]).(String)
	if !ok || len(saltStr) < 16 {
		return fmt.Errorf("%w: missing or invalid /Encrypt /KDFSalt", ErrMACTampered)
	}
	salt := []byte(saltStr)

	// ISO/TS 32004:2024 §7.3.2: /MACLocation /AttachedToSig carries the CMS
	// AuthenticatedData token inside the latest full-file signature's unsigned
	// attributes (oidPDFMacData) covering the signature's own ByteRange.
	if loc, _ := r.resolve(authCode["MACLocation"]).(Name); loc == "AttachedToSig" {
		return r.verifyAttachedToSigMAC(salt)
	}

	arr, ok := r.resolve(authCode["ByteRange"]).(Array)
	if !ok || len(arr) != 4 {
		return fmt.Errorf("%w: invalid /AuthCode /ByteRange", ErrMACTampered)
	}
	br := make([]int, 4)
	for i, e := range arr {
		v, ok := toInt(r.resolve(e))
		if !ok {
			return fmt.Errorf("%w: non-integer /AuthCode /ByteRange", ErrMACTampered)
		}
		br[i] = v
	}
	if err := r.validateByteRangeOnReader(br); err != nil {
		return fmt.Errorf("%w: %v", ErrMACTampered, err)
	}
	// ISO/TS 32004 requires the MAC ByteRange to cover from byte 0 to EOF.
	if br[0] != 0 || int64(br[2]+br[3]) < r.fileSize()-2 {
		return fmt.Errorf("%w: /AuthCode /ByteRange does not cover the entire file", ErrMACTampered)
	}
	rawGap, err := r.readAtRange(int64(br[1]), int64(br[2]-br[1]))
	if err != nil || len(rawGap) < 2 || rawGap[0] != '<' || rawGap[len(rawGap)-1] != '>' {
		return fmt.Errorf("%w: malformed /AuthCode /MAC hex token", ErrMACTampered)
	}
	blob, ok := decodeHexString(rawGap[1 : len(rawGap)-1])
	if !ok || len(blob) == 0 {
		return fmt.Errorf("%w: invalid hex in /AuthCode /MAC", ErrMACTampered)
	}
	return r.verifyMACBlob(blob, br, salt)
}

func (r *Reader) verifyAttachedToSigMAC(salt []byte) error {
	sigs := r.Signatures()
	var best *Signature
	var bestEnd int64
	for i := range sigs {
		br := sigs[i].ByteRange
		if len(br) != 4 || br[0] != 0 {
			continue
		}
		end := int64(br[2] + br[3])
		if end >= bestEnd {
			bestEnd = end
			best = &sigs[i]
		}
	}
	if best == nil || bestEnd < r.fileSize()-2 {
		return fmt.Errorf("%w: /MACLocation /AttachedToSig has no full-file signature", ErrMACTampered)
	}
	if err := r.validateByteRangeOnReader(best.ByteRange); err != nil {
		return fmt.Errorf("%w: %v", ErrMACTampered, err)
	}
	sd, err := parseCMSSignedData(best.blob)
	if err != nil || len(sd.SignerInfos) == 0 {
		return fmt.Errorf("%w: malformed CMS signature for AttachedToSig MAC", ErrMACTampered)
	}
	macBlob := findUnsignedPDFMacAttr(sd.SignerInfos[0].UnsignedAttrs)
	if len(macBlob) == 0 {
		return fmt.Errorf("%w: signature is missing ISO/TS 32004 PDF MAC attribute", ErrMACTampered)
	}
	if err := r.verifyMACBlobWithSig(macBlob, best.ByteRange, salt, sd.SignerInfos[0].Signature); err != nil {
		return err
	}
	if err := best.Verify(); err != nil {
		return fmt.Errorf("%w: attached signature integrity verification failed: %v", ErrMACTampered, err)
	}
	return nil
}

func (r *Reader) verifyMACBlob(blob []byte, br []int, salt []byte) error {
	return r.verifyMACBlobWithSig(blob, br, salt, nil)
}

func (r *Reader) verifyMACBlobWithSig(blob []byte, br []int, salt, sigValue []byte) error {
	var ci contentInfo
	if _, err := asn1.Unmarshal(blob, &ci); err != nil || !ci.ContentType.Equal(oidAuthData) {
		return fmt.Errorf("%w: malformed CMS AuthenticatedData ContentInfo", ErrMACTampered)
	}
	var ad cmsAuthenticatedData
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &ad); err != nil {
		return fmt.Errorf("%w: malformed CMS AuthenticatedData: %v", ErrMACTampered, err)
	}

	newDigest, macHashFn, err := macAlgHashes(ad.MacAlgorithm.Algorithm, ad.DigestAlgorithm.Algorithm)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMACTampered, err)
	}

	// Derive KEK via RFC 5869 HKDF(IKM=fileKey, salt=KDFSalt, info="PDFMAC")
	// and unwrap the symmetric MAC key from KEKRecipientInfo.
	kek := hkdfExpand(hkdfExtract(macHashFn, salt, r.crypt.key), macHashFn, []byte("PDFMAC"), 32)
	var macKey []byte
	for _, ri := range ad.RecipientInfos {
		if ri.Class == asn1.ClassContextSpecific && ri.Tag == 2 { // KEKRecipientInfo [2]
			var kekri cmsKEKRecipientInfo
			seqBytes := append([]byte(nil), ri.FullBytes...)
			seqBytes[0] = 0x30
			if _, err := asn1.Unmarshal(seqBytes, &kekri); err == nil {
				if unwrapped, err := aesKeyUnwrap(kek, kekri.EncryptedKey); err == nil {
					macKey = unwrapped
					break
				}
			}
		}
	}
	if len(macKey) == 0 {
		return fmt.Errorf("%w: unable to unwrap MAC key from KEKRecipientInfo", ErrMACTampered)
	}

	// Verify file digest matches AuthAttrs messageDigest.
	dh := newDigest()
	if err := r.writeByteRangeTo(dh, br); err != nil {
		return fmt.Errorf("%w: %v", ErrMACTampered, err)
	}
	fileDigest := dh.Sum(nil)

	if len(ad.AuthAttrs.FullBytes) == 0 || ad.AuthAttrs.FullBytes[0] != 0xA2 {
		return fmt.Errorf("%w: missing AuthenticatedData authAttrs", ErrMACTampered)
	}
	seqAttrs := append([]byte(nil), ad.AuthAttrs.FullBytes...)
	seqAttrs[0] = 0x30
	var attrs []attribute
	if _, err := asn1.Unmarshal(seqAttrs, &attrs); err != nil {
		return fmt.Errorf("%w: malformed authAttrs: %v", ErrMACTampered, err)
	}
	var (
		gotDigest    []byte
		gotSigDigest []byte
		hasSigDigest bool
	)
	for _, a := range attrs {
		switch {
		case a.Type.Equal(oidMessageDigest):
			var d []byte
			if _, err := asn1.Unmarshal(a.Values.Bytes, &d); err == nil {
				gotDigest = d
			}
		case a.Type.Equal(oidPDFSignatureDigest):
			var d []byte
			if _, err := asn1.Unmarshal(a.Values.Bytes, &d); err != nil {
				return fmt.Errorf("%w: malformed signatureDigest attribute", ErrMACTampered)
			}
			gotSigDigest = d
			hasSigDigest = true
		}
	}
	if !hmac.Equal(gotDigest, fileDigest) {
		return fmt.Errorf("%w: document digest mismatch", ErrMACTampered)
	}
	if hasSigDigest {
		if len(sigValue) == 0 {
			return fmt.Errorf("%w: signature digest present without signature value", ErrMACTampered)
		}
		sh := newDigest()
		sh.Write(sigValue)
		if !hmac.Equal(gotSigDigest, sh.Sum(nil)) {
			return fmt.Errorf("%w: signature digest mismatch", ErrMACTampered)
		}
	}

	// RFC 5652 §9.2: MAC is computed over DER SET OF (tag 0x31) of authAttrs.
	setAttrs := append([]byte(nil), ad.AuthAttrs.FullBytes...)
	setAttrs[0] = 0x31
	hm := hmac.New(macHashFn, macKey)
	hm.Write(setAttrs)
	if !hmac.Equal(hm.Sum(nil), ad.Mac) {
		return fmt.Errorf("%w: HMAC mismatch", ErrMACTampered)
	}
	return nil
}

// --- CMS AuthenticatedData (RFC 5652 §9) ASN.1 structures ---

type cmsKEKIdentifier struct {
	KeyIdentifier []byte
}

type cmsKEKRecipientInfo struct {
	Version                int
	KEKID                  cmsKEKIdentifier
	KeyEncryptionAlgorithm pkix.AlgorithmIdentifier
	EncryptedKey           []byte
}

type cmsAuthenticatedData struct {
	Version          int
	RecipientInfos   []asn1.RawValue `asn1:"set"`
	MacAlgorithm     pkix.AlgorithmIdentifier
	DigestAlgorithm  pkix.AlgorithmIdentifier `asn1:"optional,tag:1"`
	EncapContentInfo encapContentInfo
	AuthAttrs        asn1.RawValue `asn1:"optional,tag:2"`
	Mac              []byte
}

func macAlgParams(alg MACAlgorithm) (macOID, digOID asn1.ObjectIdentifier, hFn func() hash.Hash, keyLen int) {
	switch alg {
	case MACSHA384:
		return oidHMACSHA384, oidSHA384, sha512.New384, 48
	case MACSHA512:
		return oidHMACSHA512, oidSHA512, sha512.New, 64
	default:
		return oidHMACSHA256, oidSHA256, sha256.New, 32
	}
}

func macAlgHashes(macOID, digOID asn1.ObjectIdentifier) (func() hash.Hash, func() hash.Hash, error) {
	var macFn func() hash.Hash
	switch {
	case macOID.Equal(oidHMACSHA256):
		macFn = sha256.New
	case macOID.Equal(oidHMACSHA384):
		macFn = sha512.New384
	case macOID.Equal(oidHMACSHA512):
		macFn = sha512.New
	default:
		return nil, nil, fmt.Errorf("unsupported MAC algorithm %v", macOID)
	}
	if len(digOID) == 0 {
		return macFn, macFn, nil
	}
	_, digFn, err := cmsDigestHash(digOID)
	if err != nil {
		return nil, nil, err
	}
	return digFn, macFn, nil
}

// RFC 5869 HKDF-Extract & HKDF-Expand (pure Go stdlib).
func hkdfExtract(hFn func() hash.Hash, salt, ikm []byte) []byte {
	hm := hmac.New(hFn, salt)
	hm.Write(ikm)
	return hm.Sum(nil)
}

func hkdfExpand(prk []byte, hFn func() hash.Hash, info []byte, length int) []byte {
	var out, prev []byte
	for counter := byte(1); len(out) < length; counter++ {
		hm := hmac.New(hFn, prk)
		hm.Write(prev)
		hm.Write(info)
		hm.Write([]byte{counter})
		prev = hm.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length]
}

// buildPDFMACAuthData builds the RFC 5652 §9 CMS AuthenticatedData token for
// ISO/TS 32004:2024 over fileDigest.
func buildPDFMACAuthData(fileKey, salt, fileDigest []byte, alg MACAlgorithm) ([]byte, error) {
	return buildPDFMACAuthDataWithSigDigest(fileKey, salt, fileDigest, nil, alg)
}

// buildPDFMACAuthDataWithSigDigest builds an RFC 5652 §9 CMS AuthenticatedData
// token over fileDigest and, when non-empty, binds sigDigest (digest of
// SignerInfo.Signature) into the authenticated attributes for /AttachedToSig.
func buildPDFMACAuthDataWithSigDigest(fileKey, salt, fileDigest, sigDigest []byte, alg MACAlgorithm) ([]byte, error) {
	macOID, digOID, hFn, keyLen := macAlgParams(alg)
	macKey := make([]byte, keyLen)
	if _, err := rand.Read(macKey); err != nil {
		return nil, err
	}
	kek := hkdfExpand(hkdfExtract(hFn, salt, fileKey), hFn, []byte("PDFMAC"), 32)
	wrappedKey, err := aesKeyWrap(kek, macKey)
	if err != nil {
		return nil, err
	}

	kekriBytes, err := asn1.Marshal(cmsKEKRecipientInfo{
		Version:                4,
		KEKID:                  cmsKEKIdentifier{KeyIdentifier: []byte("PDFMAC")},
		KeyEncryptionAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidAES256Wrap},
		EncryptedKey:           wrappedKey,
	})
	if err != nil {
		return nil, err
	}
	kekriBytes[0] = 0xA2 // [2] IMPLICIT KEKRecipientInfo

	rawAttrVal := func(v any) (asn1.RawValue, error) {
		b, err := asn1.Marshal(v)
		if err != nil {
			return asn1.RawValue{}, err
		}
		return asn1.RawValue{FullBytes: append(derHeader(0x31, len(b)), b...)}, nil
	}
	ctVal, err := rawAttrVal(oidData)
	if err != nil {
		return nil, err
	}
	mdVal, err := rawAttrVal(fileDigest)
	if err != nil {
		return nil, err
	}
	attrList := []attribute{
		{Type: oidContentType, Values: ctVal},
		{Type: oidMessageDigest, Values: mdVal},
	}
	if len(sigDigest) > 0 {
		sdVal, err := rawAttrVal(sigDigest)
		if err != nil {
			return nil, err
		}
		attrList = append(attrList, attribute{Type: oidPDFSignatureDigest, Values: sdVal})
	}
	var encodedAttrs [][]byte
	for _, a := range attrList {
		b, err := asn1.Marshal(a)
		if err != nil {
			return nil, err
		}
		encodedAttrs = append(encodedAttrs, b)
	}
	setAttrs := derSet(0x31, encodedAttrs)
	impAttrs := derSet(0xA2, encodedAttrs)

	hm := hmac.New(hFn, macKey)
	hm.Write(setAttrs)
	macVal := hm.Sum(nil)

	ad := cmsAuthenticatedData{
		Version:          0,
		RecipientInfos:   []asn1.RawValue{{FullBytes: kekriBytes}},
		MacAlgorithm:     pkix.AlgorithmIdentifier{Algorithm: macOID, Parameters: asn1.NullRawValue},
		DigestAlgorithm:  pkix.AlgorithmIdentifier{Algorithm: digOID, Parameters: asn1.NullRawValue},
		EncapContentInfo: encapContentInfo{EContentType: oidData},
		AuthAttrs:        asn1.RawValue{FullBytes: impAttrs},
		Mac:              macVal,
	}
	adBytes, err := asn1.Marshal(ad)
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(contentInfo{
		ContentType: oidAuthData,
		Content: asn1.RawValue{
			FullBytes: append(derHeader(0xA0, len(adBytes)), adBytes...),
		},
	})
}

func formatAuthCodePlaceholder() string {
	return fmt.Sprintf(" /AuthCode << /MACLocation /Standalone %s%s %s<%s> >>",
		macByteRangeKey, sigByteRangePlaceholder, macTokenKey, strings.Repeat("0", macPlaceholderReserve*2))
}

func formatAttachedToSigAuthCode() string {
	return " /AuthCode << /MACLocation /AttachedToSig >>"
}

func encodeUnsignedPDFMacAttr(macBlob []byte) ([]byte, error) {
	return asn1.Marshal(attribute{
		Type:   oidPDFMacData,
		Values: asn1.RawValue{FullBytes: append(derHeader(0x31, len(macBlob)), macBlob...)},
	})
}

func findUnsignedPDFMacAttr(ua asn1.RawValue) []byte {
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
		if a.Type.Equal(oidPDFMacData) && len(a.Values.Bytes) > 0 {
			return a.Values.Bytes
		}
	}
	return nil
}

// macSaltAndAlg extracts the /Encrypt /KDFSalt and active MACAlgorithm from
// an encrypted Reader for ISO/TS 32004 incremental updates and AttachedToSig.
func (r *Reader) macSaltAndAlg() ([]byte, MACAlgorithm, bool) {
	if r == nil || r.crypt == nil || !r.MACRequired() {
		return nil, MACNone, false
	}
	enc, ok := r.resolve(r.trailer["Encrypt"]).(Dict)
	if !ok {
		return nil, MACNone, false
	}
	saltStr, ok := r.resolve(enc["KDFSalt"]).(String)
	if !ok || len(saltStr) < 16 {
		return nil, MACNone, false
	}
	return []byte(saltStr), r.detectMACAlgorithm(), true
}

func (r *Reader) detectMACAlgorithm() MACAlgorithm {
	if authCode, ok := r.resolve(r.trailer["AuthCode"]).(Dict); ok {
		if loc, _ := r.resolve(authCode["MACLocation"]).(Name); loc == "AttachedToSig" {
			sigs := r.Signatures()
			var best *Signature
			var bestEnd int64
			for i := range sigs {
				br := sigs[i].ByteRange
				if len(br) != 4 || br[0] != 0 {
					continue
				}
				end := int64(br[2] + br[3])
				if end >= bestEnd {
					bestEnd = end
					best = &sigs[i]
				}
			}
			if best != nil {
				if sd, err := parseCMSSignedData(best.blob); err == nil && len(sd.SignerInfos) > 0 {
					if macBlob := findUnsignedPDFMacAttr(sd.SignerInfos[0].UnsignedAttrs); len(macBlob) > 0 {
						if alg, ok := macAlgorithmFromBlob(macBlob); ok {
							return alg
						}
					}
				}
			}
		} else {
			if arr, ok := r.resolve(authCode["ByteRange"]).(Array); ok && len(arr) == 4 {
				br := make([]int, 4)
				allInt := true
				for i, e := range arr {
					v, ok := toInt(r.resolve(e))
					if !ok {
						allInt = false
						break
					}
					br[i] = v
				}
				if allInt && r.validateByteRangeOnReader(br) == nil {
					if rawGap, err := r.readAtRange(int64(br[1]), int64(br[2]-br[1])); err == nil &&
						len(rawGap) >= 2 && rawGap[0] == '<' && rawGap[len(rawGap)-1] == '>' {
						if blob, ok := decodeHexString(rawGap[1 : len(rawGap)-1]); ok && len(blob) > 0 {
							if alg, ok := macAlgorithmFromBlob(blob); ok {
								return alg
							}
						}
					}
				}
			}
			if macStr, ok := r.resolve(authCode["MAC"]).(String); ok && len(macStr) > 0 {
				if alg, ok := macAlgorithmFromBlob([]byte(macStr)); ok {
					return alg
				}
			}
		}
	}
	if r.crypt != nil && r.crypt.macAlg != MACNone {
		return r.crypt.macAlg
	}
	return MACSHA256
}

func macAlgorithmFromBlob(blob []byte) (MACAlgorithm, bool) {
	var ci contentInfo
	if _, err := asn1.Unmarshal(blob, &ci); err != nil || !ci.ContentType.Equal(oidAuthData) {
		return MACNone, false
	}
	var ad cmsAuthenticatedData
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &ad); err != nil {
		return MACNone, false
	}
	switch {
	case ad.MacAlgorithm.Algorithm.Equal(oidHMACSHA256):
		return MACSHA256, true
	case ad.MacAlgorithm.Algorithm.Equal(oidHMACSHA384):
		return MACSHA384, true
	case ad.MacAlgorithm.Algorithm.Equal(oidHMACSHA512):
		return MACSHA512, true
	default:
		return MACNone, false
	}
}

// patchPDFMAC locates the /AuthCode placeholder in file, fills in /ByteRange,
// computes the CMS AuthenticatedData token, and patches /MAC in place without
// shifting any byte offsets.
func patchPDFMAC(file, fileKey, salt []byte, alg MACAlgorithm) ([]byte, error) {
	acIdx := bytes.LastIndex(file, []byte("/AuthCode <<"))
	if acIdx < 0 {
		return nil, errors.New("gopdf: /AuthCode placeholder was not written")
	}
	region := file[acIdx:]
	reserved := macPlaceholderReserve * 2
	macMarker := []byte(macTokenKey + "<" + strings.Repeat("0", 32))
	mRel := bytes.Index(region, macMarker)
	if mRel < 0 {
		return nil, errors.New("gopdf: /AuthCode /MAC placeholder not found")
	}
	open := acIdx + mRel + len(macTokenKey)
	contentsEnd := open + 1 + reserved + 1
	if contentsEnd > len(file) || file[contentsEnd-1] != '>' {
		return nil, errors.New("gopdf: /AuthCode /MAC placeholder is malformed")
	}

	brRel := bytes.Index(region, []byte(macByteRangeKey+"["))
	if brRel < 0 {
		return nil, errors.New("gopdf: /AuthCode /ByteRange placeholder not found")
	}
	ranges := []int{0, open, contentsEnd, len(file) - contentsEnd}
	var text strings.Builder
	text.WriteByte('[')
	for i, v := range ranges {
		if i > 0 {
			text.WriteByte(' ')
		}
		fmt.Fprintf(&text, "%-*d", byteRangeSlotWidth, v)
	}
	text.WriteByte(']')
	if text.Len() != len(sigByteRangePlaceholder) {
		return nil, errors.New("gopdf: /AuthCode /ByteRange overflow")
	}
	copy(file[acIdx+brRel+len(macByteRangeKey):], text.String())

	_, _, hFn, _ := macAlgParams(alg)
	dh := hFn()
	dh.Write(file[:open])
	dh.Write(file[contentsEnd:])
	blob, err := buildPDFMACAuthData(fileKey, salt, dh.Sum(nil), alg)
	if err != nil {
		return nil, err
	}
	if len(blob)*2 > reserved {
		return nil, fmt.Errorf("gopdf: MAC token needs %d bytes (reserve %d)", len(blob), macPlaceholderReserve)
	}
	const digits = "0123456789ABCDEF"
	out := file[open+1 : open+1+reserved]
	for i := range out {
		out[i] = '0'
	}
	for i, b := range blob {
		out[i*2] = digits[b>>4]
		out[i*2+1] = digits[b&0x0F]
	}
	return file, nil
}

// unused crypto import guard for MACAlgorithm hash mapping.
var _ crypto.Hash = crypto.SHA256
