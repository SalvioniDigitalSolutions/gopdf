package gopdf

import (
	"bytes"
	"crypto"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/asn1"
	"errors"
	"fmt"
	"hash"
	"strings"
)

// Writing a signature. A signature covers the whole file except its own
// blob, so the file has to be laid out first with fixed-width
// placeholders, then the byte range measured and the blob patched in
// without moving a single byte.

func sha256Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

const (
	// The placeholder text the signature dictionary is written with. Both
	// spans are fixed width, so patching them cannot shift any offset.
	sigByteRangeKey         = "/ByteRange "
	sigByteRangePlaceholder = "[0          0          0          0         ]"
	sigContentsKey          = "/Contents "
	byteRangeSlotWidth      = 10
	defaultSigReserve       = 8192
)

// Sign adds a digital signature to the document. The signature covers
// every byte of the resulting file except its own blob, and is written as
// an incremental update, so any signature already on the document keeps
// covering the bytes it signed.
//
// The signature is computed when the document is written, once the file's
// layout is known.
func (u *Updater) Sign(opts SignOptions) error {
	if u.docTimestamp != nil {
		return fmt.Errorf("gopdf: cannot combine Sign and AddDocumentTimestamp in the same incremental update")
	}
	if opts.Certificate == nil || opts.Key == nil {
		return fmt.Errorf("gopdf: signing needs a certificate and a private key")
	}
	if err := validateFieldMDP(opts.FieldMDP); err != nil {
		return err
	}
	// A field's fully qualified name is unique in the form: a second field
	// named like an existing one is read as that field. Only an unsigned
	// signature field of that name can take the signature (prepareSignature
	// signs into it).
	taken := make(map[string]bool)
	for _, w := range u.r.formWidgets() {
		if w.field.Type != FieldSignature || w.fieldD["V"] != nil {
			taken[w.field.Name] = true
		}
	}
	if opts.FieldName == "" {
		for i := 1; ; i++ {
			if name := fmt.Sprintf("Signature%d", i); !taken[name] {
				opts.FieldName = name
				break
			}
		}
	} else if taken[opts.FieldName] {
		return fmt.Errorf("gopdf: the document already has a field named %q", opts.FieldName)
	}
	if opts.ReservedBytes <= 0 {
		opts.ReservedBytes = defaultSigReserve
	}
	if opts.Hash != 0 && opts.Hash != crypto.SHA256 && opts.Hash != crypto.SHA384 && opts.Hash != crypto.SHA512 &&
		opts.Hash != crypto.SHA3_256 && opts.Hash != crypto.SHA3_384 && opts.Hash != crypto.SHA3_512 {
		return fmt.Errorf("gopdf: SignOptions.Hash must be SHA256, SHA384, SHA512, SHA3_256, SHA3_384, or SHA3_512")
	}
	if opts.CertifyPermissions < 0 || opts.CertifyPermissions > 3 {
		return fmt.Errorf("gopdf: CertifyPermissions must be 0, 1, 2, or 3")
	}
	existing := u.r.Signatures()
	if opts.CertifyPermissions > 0 && len(existing) > 0 {
		return fmt.Errorf("gopdf: a certifying signature must be the first signature on the document")
	}
	// A certifying signature may forbid the very change being made.
	for _, s := range existing {
		if s.Certified && s.Permissions == 1 {
			return fmt.Errorf("gopdf: %q certifies the document and forbids any change",
				s.Field)
		}
	}
	u.signing = &opts
	return nil
}

// prepareSignature creates the signature dictionary and its field, and
// hangs the field off the document's form and first page.
func (u *Updater) prepareSignature() error {
	opts := u.signing
	subFilter := Name("adbe.pkcs7.detached")
	if opts.PAdES {
		subFilter = Name("ETSI.CAdES.detached")
	}
	sig := Dict{
		"Type":      Name("Sig"),
		"Filter":    Name("Adobe.PPKLite"),
		"SubFilter": subFilter,
		"M":         String(strings.Trim(pdfDate(opts.signingTime()), "()")),
	}
	// Check whether FieldName matches an existing unsigned signature field.
	var existingWidget *widget
	for _, w := range u.r.formWidgets() {
		if w.field.Type == FieldSignature && w.field.Name == opts.FieldName && w.fieldD["V"] == nil {
			existingWidget = w
			break
		}
	}

	// Honor the existing signature field's /Lock dictionary as /FieldMDP when
	// the caller did not override FieldMDP (ISO 32000-1 §12.7.4.5).
	fieldMDP := opts.FieldMDP
	if fieldMDP == nil && existingWidget != nil && existingWidget.field.Lock != nil {
		fieldMDP = existingWidget.field.Lock
	}

	var refs Array
	if opts.CertifyPermissions > 0 {
		refs = append(refs, Dict{
			"Type":            Name("SigRef"),
			"TransformMethod": Name("DocMDP"),
			"TransformParams": Dict{
				"Type": Name("TransformParams"),
				"P":    int64(opts.CertifyPermissions),
				"V":    Name("1.2"),
			},
		})
	}
	if fieldMDP != nil {
		refs = append(refs, fieldMDP.toSigRefDict())
	}
	if len(refs) > 0 {
		sig["Reference"] = refs
	}
	for key, value := range map[Name]string{
		"Name": opts.Name, "Reason": opts.Reason,
		"Location": opts.Location, "ContactInfo": opts.ContactInfo,
	} {
		if value != "" {
			sig[key] = String(textStringBytes(value))
		}
	}
	u.sigValueNum = u.add(sig)

	catNum, root, err := u.catalogForEdit()
	if err != nil {
		return err
	}
	acro, _ := u.resolveForEdit(root["AcroForm"]).(Dict)
	newAcro := cloneDict(acro)
	// SigFlags 3 tells a viewer the form holds signatures and must be
	// saved incrementally.
	newAcro["SigFlags"] = int64(3)

	// Sign into an existing unsigned signature field if one matches FieldName.
	if existingWidget != nil {
		if fRef, ok := existingWidget.fieldNode.(Ref); ok {
			u.sigFieldNum = fRef.Num
			fd := cloneDict(existingWidget.fieldD)
			fd["V"] = Ref{Num: u.sigValueNum}
			if opts.Appearance != nil {
				wRect := existingWidget.rect
				if opts.Appearance.Rect[2] > 0 && opts.Appearance.Rect[3] > 0 {
					pg := existingWidget.page
					if pg < 0 {
						pg = opts.Appearance.Page
					}
					if pg >= 0 && pg < u.r.NumPages() {
						mb := u.r.pages[pg].mediaBox
						r := opts.Appearance.Rect
						wRect = [4]float64{mb[0] + r[0], mb[3] - r[1] - r[3], mb[0] + r[0] + r[2], mb[3] - r[1]}
						fd["Rect"] = Array{wRect[0], wRect[1], wRect[2], wRect[3]}
					}
				}
				if wRect[2] > wRect[0] && wRect[3] > wRect[1] {
					apRef := u.addSignatureAppearance(wRect[2]-wRect[0], wRect[3]-wRect[1], *opts)
					fd["AP"] = Dict{"N": apRef}
					fd["F"] = int64(4)
				}
			}
			u.set(fRef.Num, fd)
			root["AcroForm"] = newAcro
			if opts.CertifyPermissions > 0 {
				perms, _ := u.resolveForEdit(root["Perms"]).(Dict)
				newPerms := cloneDict(perms)
				newPerms["DocMDP"] = Ref{Num: u.sigValueNum}
				root["Perms"] = newPerms
			}
			if isSHA3Hash(opts.effectiveHash()) {
				addISOExtension(u.r, root, 32001)
			}
			if isISO32002CertOrKey(*opts) {
				addISOExtension(u.r, root, 32002)
			}
			u.set(catNum, root)
			return nil
		}
	}

	// Create a new signature field + widget annotation (visible when Appearance is set).
	targetPage := 0
	widgetRect := Array{float64(0), float64(0), float64(0), float64(0)}
	widgetFlags := int64(132) // invisible + printed
	var apDict Dict
	if opts.Appearance != nil {
		if opts.Appearance.Page < 0 || opts.Appearance.Page >= u.r.NumPages() {
			return fmt.Errorf("gopdf: signature appearance page %d out of range", opts.Appearance.Page)
		}
		targetPage = opts.Appearance.Page
		r := opts.Appearance.Rect
		if r[2] > 0 && r[3] > 0 {
			mb := u.r.pages[targetPage].mediaBox
			llx, lly := mb[0]+r[0], mb[3]-r[1]-r[3]
			urx, ury := llx+r[2], mb[3]-r[1]
			widgetRect = Array{llx, lly, urx, ury}
			widgetFlags = 4 // printed, visible
			apDict = Dict{"N": u.addSignatureAppearance(r[2], r[3], *opts)}
		}
	}
	fieldDict := Dict{
		"FT": Name("Sig"), "T": String(textStringBytes(opts.FieldName)),
		"V":    Ref{Num: u.sigValueNum},
		"Type": Name("Annot"), "Subtype": Name("Widget"),
		"Rect": widgetRect,
		"F":    widgetFlags,
	}
	if apDict != nil {
		fieldDict["AP"] = apDict
	}
	u.sigFieldNum = u.add(fieldDict)

	fields, _ := u.resolveForEdit(newAcro["Fields"]).(Array)
	newAcro["Fields"] = append(append(Array{}, fields...), Ref{Num: u.sigFieldNum})

	root["AcroForm"] = newAcro
	if opts.CertifyPermissions > 0 {
		perms, _ := u.resolveForEdit(root["Perms"]).(Dict)
		newPerms := cloneDict(perms)
		newPerms["DocMDP"] = Ref{Num: u.sigValueNum}
		root["Perms"] = newPerms
	}
	if isSHA3Hash(opts.effectiveHash()) {
		addISOExtension(u.r, root, 32001)
	}
	if isISO32002CertOrKey(*opts) {
		addISOExtension(u.r, root, 32002)
	}
	u.set(catNum, root)

	pageNum, ok := u.r.pageObjectNumber(targetPage)
	if !ok {
		return fmt.Errorf("gopdf: page %d is not an indirect object", targetPage)
	}
	pageDict := cloneDict(u.pageDict(pageNum, targetPage))
	annots, _ := u.resolveForEdit(pageDict["Annots"]).(Array)
	pageDict["Annots"] = append(append(Array{}, annots...), Ref{Num: u.sigFieldNum})
	u.set(pageNum, pageDict)
	return nil
}

// writeSignatureValue emits the signature dictionary with placeholders in
// place of the byte range and the blob, recording their exact byte offsets on u
// so signBuffer patches only this signature dictionary without scanning.
func (u *Updater) writeSignatureValue(ow *offsetWriter, ctx *writeCtx, sig Dict) {
	ow.str("<<")
	for _, k := range sortedKeys(sig) {
		ow.str(" ")
		writeName(ow, k)
		ow.str(" ")
		writeValue(ow, sig[k], ctx)
	}
	reservedBytes := defaultSigReserve
	if u.signing != nil {
		reservedBytes = u.signing.ReservedBytes
	} else if u.docTimestamp != nil {
		reservedBytes = u.docTimestamp.ReservedBytes
	}
	ow.str(" ")
	ow.str(sigByteRangeKey)
	u.sigByteRangeOff = ow.n
	ow.str(sigByteRangePlaceholder)
	ow.str(" ")
	ow.str(sigContentsKey)
	u.sigContentsOff = ow.n
	ow.printf("<%s> >>\n", strings.Repeat("0", reservedBytes*2))
}

// signBuffer measures the span around the placeholder, computes the
// signature and patches both in. The file's length never changes, so
// every offset the cross-reference records stays valid.
func (u *Updater) signBuffer(file []byte, updateStart int) ([]byte, error) {
	reservedBytes := defaultSigReserve
	if u.signing != nil {
		reservedBytes = u.signing.ReservedBytes
	} else if u.docTimestamp != nil {
		reservedBytes = u.docTimestamp.ReservedBytes
	}
	reserved := reservedBytes * 2

	if u.sigContentsOff < int64(updateStart) || u.sigContentsOff >= int64(len(file)) {
		return nil, fmt.Errorf("gopdf: the signature placeholder was not written")
	}
	open := int(u.sigContentsOff)
	contentsEnd := open + 1 + reserved + 1
	if contentsEnd > len(file) || file[open] != '<' || file[contentsEnd-1] != '>' {
		return nil, fmt.Errorf("gopdf: the signature placeholder is malformed")
	}

	// The signature covers everything except the blob between the
	// brackets, brackets included.
	ranges := []int{0, open, contentsEnd, len(file) - contentsEnd}

	if u.sigByteRangeOff < int64(updateStart) || u.sigByteRangeOff+int64(len(sigByteRangePlaceholder)) > int64(len(file)) {
		return nil, fmt.Errorf("gopdf: the byte range placeholder was not written")
	}
	brOff := int(u.sigByteRangeOff)
	if !bytes.Equal(file[brOff:brOff+len(sigByteRangePlaceholder)], []byte(sigByteRangePlaceholder)) {
		return nil, fmt.Errorf("gopdf: the byte range placeholder is malformed")
	}
	var text strings.Builder
	text.WriteString("[")
	for i, v := range ranges {
		if i > 0 {
			text.WriteString(" ")
		}
		fmt.Fprintf(&text, "%-*d", byteRangeSlotWidth, v)
	}
	text.WriteString("]")
	if text.Len() != len(sigByteRangePlaceholder) {
		return nil, fmt.Errorf("gopdf: a byte range value is too large for its placeholder")
	}
	copy(file[brOff:], text.String())

	// Compute ISO/TS 32004:2024 AttachedToSig MAC when the document requires
	// encryption MAC protection, preserving MACSHA384/MACSHA512 from the source
	// document. The MAC covers the full ByteRange [0..open, contentsEnd..EOF]
	// matching crypt_mac.go's verifyAttachedToSigMAC and binds SignerInfo.Signature
	// via oidPDFSignatureDigest (1.0.32004.1.1).
	computeAttachedMAC := func(sigValue []byte) ([]byte, error) {
		salt, alg, needMAC := u.r.effectiveMACSaltAndAlg()
		if !needMAC {
			return nil, nil
		}
		_, _, mhFn, _ := macAlgParams(alg)
		mdh := mhFn()
		mdh.Write(file[:open])
		mdh.Write(file[contentsEnd:])
		var sigDigest []byte
		if len(sigValue) > 0 {
			sh := mhFn()
			sh.Write(sigValue)
			sigDigest = sh.Sum(nil)
		}
		return buildPDFMACAuthDataWithSigDigest(u.r.crypt.key, salt, mdh.Sum(nil), sigDigest, alg)
	}

	var (
		blob []byte
		err  error
	)
	if u.docTimestamp != nil {
		blob, err = buildDocTimestampBlob(*u.docTimestamp, file[:open], file[contentsEnd:])
		if err != nil {
			return nil, err
		}
		var sigVal []byte
		if sd, sErr := parseCMSSignedData(blob); sErr == nil && len(sd.SignerInfos) > 0 {
			sigVal = sd.SignerInfos[0].Signature
		}
		pdfMacToken, mErr := computeAttachedMAC(sigVal)
		if mErr != nil {
			return nil, mErr
		}
		if len(pdfMacToken) > 0 {
			blob, err = attachUnsignedPDFMacToCMS(blob, pdfMacToken)
		}
	} else {
		opts := u.signing
		var digest hash.Hash
		if isEd448Sign(*opts) {
			digest = newSHAKE256_64()
		} else {
			switch opts.effectiveHash() {
			case crypto.SHA384:
				digest = sha512.New384()
			case crypto.SHA512:
				digest = sha512.New()
			case crypto.SHA3_256:
				digest = newSHA3_256()
			case crypto.SHA3_384:
				digest = newSHA3_384()
			case crypto.SHA3_512:
				digest = newSHA3_512()
			default:
				digest = sha256.New()
			}
		}
		digest.Write(file[:open])
		digest.Write(file[contentsEnd:])
		blob, err = buildCMSWithMACFn(*opts, digest.Sum(nil), computeAttachedMAC)
	}
	if err != nil {
		return nil, err
	}
	if len(blob)*2 > reserved {
		return nil, fmt.Errorf("gopdf: the signature needs %d bytes but only %d were "+
			"reserved; raise ReservedBytes", len(blob), reservedBytes)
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

// effectiveMACSaltAndAlg returns the ISO/TS 32004 /KDFSalt and MACAlgorithm
// for incremental updates and signatures, inspecting the existing /AuthCode
// or AttachedToSig MAC token so MACSHA384 / MACSHA512 are preserved instead
// of being downgraded to MACSHA256.
func (r *Reader) effectiveMACSaltAndAlg() ([]byte, MACAlgorithm, bool) {
	salt, alg, ok := r.macSaltAndAlg()
	if !ok {
		return nil, MACNone, false
	}
	if alg == MACSHA384 || alg == MACSHA512 {
		return salt, alg, true
	}
	if detected := r.detectExistingMACAlgorithm(); detected != MACNone {
		return salt, detected, true
	}
	return salt, alg, true
}

func (r *Reader) detectExistingMACAlgorithm() MACAlgorithm {
	authCode, ok := r.resolve(r.trailer["AuthCode"]).(Dict)
	if !ok {
		return MACNone
	}
	var macBlob []byte
	if loc, _ := r.resolve(authCode["MACLocation"]).(Name); loc == "AttachedToSig" {
		sigs := r.Signatures()
		var best *Signature
		var bestEnd int64
		for i := range sigs {
			br := sigs[i].ByteRange
			if len(br) != 4 || br[0] != 0 {
				continue
			}
			end := int64(br[2]) + int64(br[3])
			if end >= bestEnd {
				bestEnd = end
				best = &sigs[i]
			}
		}
		if best != nil && len(best.blob) > 0 {
			if sd, err := parseCMSSignedData(best.blob); err == nil && len(sd.SignerInfos) > 0 {
				macBlob = findUnsignedPDFMacAttr(sd.SignerInfos[0].UnsignedAttrs)
			}
		}
	} else {
		if arr, ok := r.resolve(authCode["ByteRange"]).(Array); ok && len(arr) == 4 {
			b1, ok1 := toInt(r.resolve(arr[1]))
			b2, ok2 := toInt(r.resolve(arr[2]))
			if ok1 && ok2 {
				macBlob = r.signatureBlobSpan(int64(b1), int64(b2))
			}
		}
		if len(macBlob) == 0 {
			if s, ok := r.resolve(authCode["MAC"]).(String); ok {
				macBlob = []byte(s)
			}
		}
	}
	if len(macBlob) == 0 {
		return MACNone
	}
	var ci contentInfo
	if _, err := asn1.Unmarshal(macBlob, &ci); err != nil || !ci.ContentType.Equal(oidAuthData) {
		return MACNone
	}
	var ad cmsAuthenticatedData
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &ad); err != nil {
		return MACNone
	}
	switch {
	case ad.MacAlgorithm.Algorithm.Equal(oidHMACSHA512):
		return MACSHA512
	case ad.MacAlgorithm.Algorithm.Equal(oidHMACSHA384):
		return MACSHA384
	case ad.MacAlgorithm.Algorithm.Equal(oidHMACSHA256):
		return MACSHA256
	default:
		return MACNone
	}
}

// attachUnsignedPDFMacToCMS appends an ISO/TS 32004 oidPDFMacData unsigned
// attribute to the SignerInfo of an existing DER CMS SignedData token (such as
// an RFC 3161 Document Timestamp) without modifying any signed DER bytes.
func attachUnsignedPDFMacToCMS(cmsBlob, pdfMacToken []byte) ([]byte, error) {
	var ci contentInfo
	if _, err := asn1.Unmarshal(cmsBlob, &ci); err != nil {
		return nil, fmt.Errorf("gopdf: parse CMS for MAC attachment: %w", err)
	}
	if !ci.ContentType.Equal(oidSignedData) {
		return nil, errors.New("gopdf: expected CMS SignedData for MAC attachment")
	}
	var sd signedData
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &sd); err != nil {
		return nil, fmt.Errorf("gopdf: parse SignedData for MAC attachment: %w", err)
	}
	if len(sd.SignerInfos) == 0 {
		return nil, errors.New("gopdf: SignedData has no SignerInfo for MAC attachment")
	}
	// asn1.Unmarshal strips the explicit [0] wrapper from EncapContentInfo.EContent;
	// restore it so asn1.Marshal preserves the exact DER structure verbatim.
	if len(sd.EncapContentInfo.EContent.FullBytes) > 0 && sd.EncapContentInfo.EContent.FullBytes[0] != 0xA0 {
		inner := sd.EncapContentInfo.EContent.FullBytes
		sd.EncapContentInfo.EContent = asn1.RawValue{
			FullBytes: append(derHeader(0xA0, len(inner)), inner...),
		}
	}
	var existingAttrs [][]byte
	if len(sd.SignerInfos[0].UnsignedAttrs.FullBytes) > 0 {
		seqForm := append([]byte(nil), sd.SignerInfos[0].UnsignedAttrs.FullBytes...)
		seqForm[0] = 0x30
		var rawSeq []asn1.RawValue
		if _, err := asn1.Unmarshal(seqForm, &rawSeq); err != nil {
			return nil, fmt.Errorf("gopdf: parse existing unsigned attrs: %w", err)
		}
		for _, elem := range rawSeq {
			existingAttrs = append(existingAttrs, elem.FullBytes)
		}
	}
	macAttr, err := encodeUnsignedPDFMacAttr(pdfMacToken)
	if err != nil {
		return nil, fmt.Errorf("gopdf: encode PDF MAC attribute: %w", err)
	}
	existingAttrs = append(existingAttrs, macAttr)
	sd.SignerInfos[0].UnsignedAttrs = asn1.RawValue{FullBytes: derSet(0xA1, existingAttrs)}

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

// addISOExtension records an ISO/TS PDF 2.0 developer extension entry (e.g.
// 32001 for SHA-3 signatures, 32003 for AES-GCM encryption) in a catalog's
// /Extensions dictionary under /ISO_.
func addISOExtension(r *Reader, root Dict, level int64) {
	var exts Dict
	if r != nil {
		exts, _ = r.resolve(root["Extensions"]).(Dict)
	} else {
		exts, _ = root["Extensions"].(Dict)
	}
	newExts := cloneDict(exts)
	entry := Dict{
		"Type":           Name("DeveloperExtensions"),
		"BaseVersion":    Name("2.0"),
		"ExtensionLevel": level,
	}
	var existing any
	if r != nil {
		existing = r.resolve(newExts["ISO_"])
	} else {
		existing = newExts["ISO_"]
	}
	switch cur := existing.(type) {
	case Dict:
		if lvl, ok := toInt(cur["ExtensionLevel"]); ok && int64(lvl) == level {
			return
		}
		newExts["ISO_"] = Array{cur, entry}
	case Array:
		for _, item := range cur {
			d, _ := item.(Dict)
			if r != nil {
				d, _ = r.resolve(item).(Dict)
			}
			if d != nil {
				if lvl, ok := toInt(d["ExtensionLevel"]); ok && int64(lvl) == level {
					return
				}
			}
		}
		newExts["ISO_"] = append(append(Array{}, cur...), entry)
	default:
		newExts["ISO_"] = entry
	}
	root["Extensions"] = newExts
}
