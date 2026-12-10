package gopdf

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"math/big"
	"regexp"
	"strings"
	"testing"
	"time"
)

// --- Item 1: sign.go ByteRange, CMS, RSA-PSS, KeyUsage ---

func TestAuditSignByteRangeValidationAndCoversWholeFile(t *testing.T) {
	// 6-element multi-gap ByteRange must be rejected.
	if err := validateByteRange([]byte("0123456789<ABCD>0123456789<EF01>end"), []int{0, 10, 16, 10, 32, 3}); err == nil {
		t.Error("validateByteRange accepted 6-element multi-gap ByteRange")
	}
	// Non-zero start offset must be rejected.
	if err := validateByteRange([]byte("0123456789<ABCD>end"), []int{2, 8, 16, 3}); err == nil {
		t.Error("validateByteRange accepted ByteRange with br[0] != 0")
	}
	// Overflowing bounds must be rejected without panic.
	if err := validateByteRange([]byte("0123456789<ABCD>end"), []int{0, 10, 16, math.MaxInt}); err == nil {
		t.Error("validateByteRange accepted overflowing length")
	}
	// Empty hex string <> must be rejected.
	if err := validateByteRange([]byte("0123456789<>end"), []int{0, 10, 12, 3}); err == nil {
		t.Error("validateByteRange accepted empty hex gap <>")
	}
	// The gap must be exactly the /Contents hex token: whitespace inside the
	// unsigned gap is refused (fail closed), and the blob is never taken
	// from sig["Contents"] instead.
	data := []byte("0123456789  <ABCD>  end")
	if err := validateByteRange(data, []int{0, 10, 20, 3}); err == nil {
		t.Error("validateByteRange accepted a whitespace-padded hex gap")
	}
	r := &Reader{data: data}
	if blob := r.signatureBlob(Dict{"Contents": String("WRONG")}, []int{0, 10, 20, 3}); blob != nil {
		t.Errorf("signatureBlob with padded gap = %x, want nil (must not fall back to Contents)", blob)
	}
	exact := []byte("0123456789<ABCD>end")
	if err := validateByteRange(exact, []int{0, 10, 16, 3}); err != nil {
		t.Errorf("validateByteRange rejected an exact hex gap: %v", err)
	}
	r = &Reader{data: exact}
	if blob := r.signatureBlob(Dict{"Contents": String("WRONG")}, []int{0, 10, 16, 3}); !bytes.Equal(blob, []byte{0xAB, 0xCD}) {
		t.Errorf("signatureBlob with exact gap = %x, want abcd", blob)
	}
	// Invalid ByteRange must NOT fall back to sig["Contents"].
	if blob := r.signatureBlob(Dict{"Contents": String("WRONG")}, []int{0, 10, 20, 999}); blob != nil {
		t.Errorf("signatureBlob fell back to /Contents on invalid ByteRange: %x", blob)
	}
}

func TestAuditSignRejectsNonIntegerByteRange(t *testing.T) {
	cert, key := testSigner(t, "ByteRange Int Check")
	_, signed := signedFixture(t, SignOptions{Certificate: cert, Key: key})

	// Replace the ByteRange array with one containing a non-integer element
	// alongside four integers; previously non-integers were silently skipped.
	idx := bytes.Index(signed, []byte("/ByteRange ["))
	if idx < 0 {
		t.Fatal("missing /ByteRange")
	}
	end := bytes.IndexByte(signed[idx:], ']')
	if end < 0 {
		t.Fatal("unterminated /ByteRange")
	}
	origBR := string(signed[idx : idx+end+1])
	// Inject a PDF Name inside the array while keeping exact byte length.
	fields := strings.Fields(strings.TrimSuffix(strings.TrimPrefix(origBR, "/ByteRange ["), "]"))
	if len(fields) != 4 {
		t.Fatalf("unexpected ByteRange fields: %v", fields)
	}
	injected := fmt.Sprintf("/ByteRange [/X %s %s %s %s]", fields[0], fields[1], fields[2], fields[3])
	for len(injected) < len(origBR) {
		injected = injected[:len(injected)-1] + " ]"
	}
	if len(injected) != len(origBR) {
		t.Fatalf("cannot fit injected ByteRange (%d vs %d)", len(injected), len(origBR))
	}
	tampered := append([]byte(nil), signed...)
	copy(tampered[idx:idx+end+1], injected)

	r, err := NewReader(tampered)
	if err != nil {
		t.Fatal(err)
	}
	sigs := r.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("got %d sigs, want 1", len(sigs))
	}
	if sigs[0].CoversWholeFile {
		t.Error("CoversWholeFile should be false when ByteRange has non-integer elements")
	}
	if err := sigs[0].Verify(); err == nil {
		t.Error("Verify() accepted ByteRange containing non-integer elements")
	}
}

func TestAuditSignRejectsUnsignedSigDictAndContentsMismatch(t *testing.T) {
	cert, key := testSigner(t, "SigDict Bound Check")
	_, signed := signedFixture(t, SignOptions{Certificate: cert, Key: key})

	r1, err := NewReader(signed)
	if err != nil {
		t.Fatal(err)
	}
	s1 := r1.Signatures()[0]
	if err := s1.Verify(); err != nil {
		t.Fatalf("baseline signature failed: %v", err)
	}

	// Attack 1: append an unsigned incremental update containing a new /Sig
	// dictionary pointing at the original signed ByteRange (its own object
	// offset lies outside the signed spans) and carrying different /Contents.
	u := Update(r1)
	fakeSig := u.AddObject(Dict{
		"Type":      Name("Sig"),
		"Filter":    Name("Adobe.PPKLite"),
		"SubFilter": Name("adbe.pkcs7.detached"),
		"ByteRange": Array{
			int64(s1.ByteRange[0]), int64(s1.ByteRange[1]),
			int64(s1.ByteRange[2]), int64(s1.ByteRange[3]),
		},
		"Contents": String(s1.blob),
	})
	fakeField := u.AddObject(Dict{
		"FT": Name("Sig"), "T": String("SmuggledSig"),
		"V": fakeSig, "Type": Name("Annot"), "Subtype": Name("Widget"),
		"Rect": Array{0.0, 0.0, 0.0, 0.0},
	})
	rootRef := r1.trailer["Root"].(Ref)
	root := cloneDict(r1.Catalog())
	acro := cloneDict(r1.resolve(root["AcroForm"]).(Dict))
	acro["Fields"] = Array{fakeField}
	root["AcroForm"] = acro
	if err := u.SetObject(rootRef, root); err != nil {
		t.Fatal(err)
	}
	var smuggledBuf bytes.Buffer
	if _, err := u.WriteTo(&smuggledBuf); err != nil {
		t.Fatal(err)
	}
	rSmuggled, err := NewReader(smuggledBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sigs := rSmuggled.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("got %d sigs, want 1", len(sigs))
	}
	if err := sigs[0].Verify(); err == nil {
		t.Error("Verify() accepted a signature dictionary placed in an unsigned incremental update")
	}

	// Attack 2: mismatched /Contents on an unencrypted signature dict.
	sBadContents := s1
	sBadContents.sigContents = []byte("different-contents-bytes")
	sBadContents.hasSigContents = true
	if err := sBadContents.Verify(); err == nil {
		t.Error("Verify() accepted signature where /Contents differs from ByteRange gap")
	}
}

func TestAuditSignCMSHardening(t *testing.T) {
	cert, key := testSigner(t, "CMS Hardening")
	_, signed := signedFixture(t, SignOptions{Certificate: cert, Key: key})
	r, err := NewReader(signed)
	if err != nil {
		t.Fatal(err)
	}
	baseSig := r.Signatures()[0]

	digestHash := sha256.New()
	digestHash.Write(signed[baseSig.ByteRange[0] : baseSig.ByteRange[0]+baseSig.ByteRange[1]])
	digestHash.Write(signed[baseSig.ByteRange[2] : baseSig.ByteRange[2]+baseSig.ByteRange[3]])
	fileDigest := digestHash.Sum(nil)

	buildCustomCMS := func(attrs []attribute, extraSignerInfo bool) []byte {
		var encoded [][]byte
		for _, a := range attrs {
			b, err := asn1.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			encoded = append(encoded, b)
		}
		signedForm := derSet(0x31, encoded)
		carriedForm := derSet(0xA0, encoded)
		sigBytes, err := key.Sign(rand.Reader, sha256Sum(signedForm), crypto.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		sidBytes, _ := asn1.Marshal(issuerAndSerial{
			Issuer:       asn1.RawValue{FullBytes: cert.RawIssuer},
			SerialNumber: cert.SerialNumber,
		})
		digestAlg := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		sigAlg := pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue}
		si := signerInfo{
			Version:            1,
			SID:                asn1.RawValue{FullBytes: sidBytes},
			DigestAlgorithm:    digestAlg,
			SignedAttrs:        asn1.RawValue{FullBytes: carriedForm},
			SignatureAlgorithm: sigAlg,
			Signature:          sigBytes,
		}
		sis := []signerInfo{si}
		if extraSignerInfo {
			sis = append(sis, si)
		}
		sd := signedData{
			Version:          1,
			DigestAlgorithms: []pkix.AlgorithmIdentifier{digestAlg},
			EncapContentInfo: encapContentInfo{EContentType: oidData},
			Certificates: asn1.RawValue{
				Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true,
				Bytes:     cert.Raw,
				FullBytes: append(derHeader(0xA0, len(cert.Raw)), cert.Raw...),
			},
			SignerInfos: sis,
		}
		sdBytes, err := asn1.Marshal(sd)
		if err != nil {
			t.Fatal(err)
		}
		out, err := asn1.Marshal(contentInfo{
			ContentType: oidSignedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	rawSet := func(vals ...any) asn1.RawValue {
		var body []byte
		for _, v := range vals {
			b, err := asn1.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			body = append(body, b...)
		}
		return asn1.RawValue{FullBytes: append(derHeader(0x31, len(body)), body...)}
	}

	patchAndVerify := func(cmsBlob []byte) error {
		patched := append([]byte(nil), signed...)
		open := baseSig.ByteRange[0] + baseSig.ByteRange[1]
		end := baseSig.ByteRange[2]
		reserved := end - open - 2
		if len(cmsBlob)*2 > reserved {
			t.Fatalf("custom CMS too large: %d > %d", len(cmsBlob)*2, reserved)
		}
		const hexDigits = "0123456789ABCDEF"
		slot := patched[open+1 : end-1]
		for i := range slot {
			slot[i] = '0'
		}
		for i, b := range cmsBlob {
			slot[i*2] = hexDigits[b>>4]
			slot[i*2+1] = hexDigits[b&0x0F]
		}
		r2, err := NewReader(patched)
		if err != nil {
			t.Fatal(err)
		}
		return r2.Signatures()[0].Verify()
	}

	// 1. Multiple SignerInfos must be rejected.
	twoSI := buildCustomCMS([]attribute{
		{Type: oidContentType, Values: rawSet(oidData)},
		{Type: oidMessageDigest, Values: rawSet(fileDigest)},
	}, true)
	if err := patchAndVerify(twoSI); err == nil {
		t.Error("Verify() accepted CMS with 2 SignerInfos")
	}

	// 2. SignedAttrs missing contentType must be rejected.
	noCT := buildCustomCMS([]attribute{
		{Type: oidMessageDigest, Values: rawSet(fileDigest)},
	}, false)
	if err := patchAndVerify(noCT); err == nil {
		t.Error("Verify() accepted SignedAttrs missing contentType attribute")
	}

	// 3. Multi-valued messageDigest attribute SET must be rejected.
	multiMD := buildCustomCMS([]attribute{
		{Type: oidContentType, Values: rawSet(oidData)},
		{Type: oidMessageDigest, Values: rawSet(fileDigest, fileDigest)},
	}, false)
	if err := patchAndVerify(multiMD); err == nil {
		t.Error("Verify() accepted multi-valued messageDigest attribute")
	}

	// 4. Multi-valued contentType attribute SET must be rejected.
	multiCT := buildCustomCMS([]attribute{
		{Type: oidContentType, Values: rawSet(oidData, oidData)},
		{Type: oidMessageDigest, Values: rawSet(fileDigest)},
	}, false)
	if err := patchAndVerify(multiCT); err == nil {
		t.Error("Verify() accepted multi-valued contentType attribute")
	}
}

func TestAuditSignRSAPSSValidation(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256Sum([]byte("test-pss-document"))

	makePSSParams := func(hashOID, mgfOID, mgfHashOID asn1.ObjectIdentifier, saltLen *int, trailer *int) asn1.RawValue {
		type rawParams struct {
			HashAlgorithm    pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:0"`
			MaskGenAlgorithm pkix.AlgorithmIdentifier `asn1:"optional,explicit,tag:1"`
			SaltLength       asn1.RawValue            `asn1:"optional,tag:2"`
			TrailerField     asn1.RawValue            `asn1:"optional,tag:3"`
		}
		var p rawParams
		if len(hashOID) > 0 {
			p.HashAlgorithm = pkix.AlgorithmIdentifier{Algorithm: hashOID, Parameters: asn1.NullRawValue}
		}
		if len(mgfOID) > 0 {
			mgfAlg := pkix.AlgorithmIdentifier{Algorithm: mgfOID}
			if len(mgfHashOID) > 0 {
				hb, _ := asn1.Marshal(pkix.AlgorithmIdentifier{Algorithm: mgfHashOID, Parameters: asn1.NullRawValue})
				mgfAlg.Parameters = asn1.RawValue{FullBytes: hb}
			}
			p.MaskGenAlgorithm = mgfAlg
		}
		if saltLen != nil {
			b, _ := asn1.Marshal(*saltLen)
			p.SaltLength = asn1.RawValue{FullBytes: append(derHeader(0xA2, len(b)), b...)}
		}
		if trailer != nil {
			b, _ := asn1.Marshal(*trailer)
			p.TrailerField = asn1.RawValue{FullBytes: append(derHeader(0xA3, len(b)), b...)}
		}
		raw, err := asn1.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return asn1.RawValue{FullBytes: raw}
	}

	// Sign with saltLen = 32 (SHA-256).
	sig32, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest, &rsa.PSSOptions{SaltLength: 32, Hash: crypto.SHA256})
	if err != nil {
		t.Fatal(err)
	}
	intPtr := func(v int) *int { return &v }

	// Valid PSS (SHA-256, MGF1-SHA256, saltLen=32, trailer=1).
	okAlg := pkix.AlgorithmIdentifier{
		Algorithm:  oidRSASSAPSS,
		Parameters: makePSSParams(oidSHA256, oidMGF1, oidSHA256, intPtr(32), intPtr(1)),
	}
	if err := verifyCMSSignature(&key.PublicKey, okAlg, crypto.SHA256, digest, nil, sig32); err != nil {
		t.Fatalf("valid RSA-PSS rejected: %v", err)
	}

	// Negative SaltLength must be rejected.
	negAlg := pkix.AlgorithmIdentifier{
		Algorithm:  oidRSASSAPSS,
		Parameters: makePSSParams(oidSHA256, oidMGF1, oidSHA256, intPtr(-1), intPtr(1)),
	}
	if err := verifyCMSSignature(&key.PublicKey, negAlg, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("RSA-PSS accepted negative SaltLength")
	}

	// Explicit SaltLength == 0 must REJECT a signature signed with 32-byte salt.
	zeroAlg := pkix.AlgorithmIdentifier{
		Algorithm:  oidRSASSAPSS,
		Parameters: makePSSParams(oidSHA256, oidMGF1, oidSHA256, intPtr(0), intPtr(1)),
	}
	if err := verifyCMSSignature(&key.PublicKey, zeroAlg, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("RSA-PSS with explicit SaltLength=0 accepted a 32-byte-salt signature")
	}

	// Explicit SaltLength == 0 must ACCEPT a valid 0-byte-salt PSS signature.
	sigZero := signPSSZeroSalt(t, key, crypto.SHA256, digest)
	if err := verifyCMSSignature(&key.PublicKey, zeroAlg, crypto.SHA256, digest, nil, sigZero); err != nil {
		t.Errorf("RSA-PSS with explicit SaltLength=0 rejected valid 0-salt signature: %v", err)
	}

	// Invalid TrailerField (2 != 1) must be rejected.
	badTrailer := pkix.AlgorithmIdentifier{
		Algorithm:  oidRSASSAPSS,
		Parameters: makePSSParams(oidSHA256, oidMGF1, oidSHA256, intPtr(32), intPtr(2)),
	}
	if err := verifyCMSSignature(&key.PublicKey, badTrailer, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("RSA-PSS accepted invalid TrailerField=2")
	}

	// Non-MGF1 MaskGenAlgorithm must be rejected.
	badMGF := pkix.AlgorithmIdentifier{
		Algorithm:  oidRSASSAPSS,
		Parameters: makePSSParams(oidSHA256, oidRSA, oidSHA256, intPtr(32), intPtr(1)),
	}
	if err := verifyCMSSignature(&key.PublicKey, badMGF, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("RSA-PSS accepted non-MGF1 MaskGenAlgorithm")
	}

	// MGF1 with mismatched hash (SHA-1 vs SHA-256) must be rejected.
	badMGFHash := pkix.AlgorithmIdentifier{
		Algorithm:  oidRSASSAPSS,
		Parameters: makePSSParams(oidSHA256, oidMGF1, oidSHA1, intPtr(32), intPtr(1)),
	}
	if err := verifyCMSSignature(&key.PublicKey, badMGFHash, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("RSA-PSS accepted mismatched MGF1 hash OID")
	}
}

// signPSSZeroSalt produces an RFC 8017 EMSA-PSS signature with an exact 0-byte salt.
func signPSSZeroSalt(t *testing.T, priv *rsa.PrivateKey, h crypto.Hash, digest []byte) []byte {
	t.Helper()
	emBits := priv.N.BitLen() - 1
	emLen := (emBits + 7) / 8
	hLen := h.Size()
	hasher := h.New()
	hasher.Write(make([]byte, 8))
	hasher.Write(digest)
	H := hasher.Sum(nil)
	dbLen := emLen - hLen - 1
	db := make([]byte, dbLen)
	db[dbLen-1] = 0x01
	mgf1XOR(db, h.New(), H)
	db[0] &= 0xFF >> uint(8*emLen-emBits)
	em := make([]byte, emLen)
	copy(em, db)
	copy(em[dbLen:], H)
	em[emLen-1] = 0xbc
	m := new(big.Int).SetBytes(em)
	s := new(big.Int).Exp(m, priv.D, priv.N)
	out := make([]byte, priv.Size())
	s.FillBytes(out)
	return out
}

func TestAuditSignVerifyWithKeyUsageEnforcement(t *testing.T) {
	makeSelfSigned := func(ku x509.KeyUsage) (*x509.Certificate, crypto.Signer) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(99),
			Subject:      pkix.Name{CommonName: "KU Test"},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     ku,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return c, key
	}

	// KeyEncipherment-only cert must be rejected by VerifyWith.
	encCert, encKey := makeSelfSigned(x509.KeyUsageKeyEncipherment)
	_, outEnc := signedFixture(t, SignOptions{Certificate: encCert, Key: encKey})
	rEnc, _ := NewReader(outEnc)
	poolEnc := x509.NewCertPool()
	poolEnc.AddCert(encCert)
	if _, err := rEnc.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: poolEnc}); err == nil {
		t.Error("VerifyWith accepted certificate with KeyUsageKeyEncipherment only")
	}

	// ContentCommitment (nonRepudiation) cert must be accepted.
	ccCert, ccKey := makeSelfSigned(x509.KeyUsageContentCommitment)
	_, outCC := signedFixture(t, SignOptions{Certificate: ccCert, Key: ccKey})
	rCC, _ := NewReader(outCC)
	poolCC := x509.NewCertPool()
	poolCC.AddCert(ccCert)
	if _, err := rCC.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: poolCC}); err != nil {
		t.Errorf("VerifyWith rejected KeyUsageContentCommitment certificate: %v", err)
	}
}

// --- Item 2: sign_write.go Placeholder Hijack & Catalog Clobbering ---

func TestAuditSignPlaceholderHijackSmallReserveAndCatalogPreservation(t *testing.T) {
	cert, key := testSigner(t, "Sign Write Audit")
	doc := New()
	doc.Compress = false
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 100, "Signed document with decoy placeholder.")
	baseBytes := docBytes(t, doc)

	// 1. Decoy /Contents <0000...> and /ByteRange [0 0 0 0] written in an earlier
	// object inside the same incremental update must NOT hijack signing, and
	// earlier catalog edits (Attach + SetCatalogEntry) must NOT be clobbered.
	r, err := NewReader(baseBytes)
	if err != nil {
		t.Fatal(err)
	}
	u := Update(r)
	decoy := "/ByteRange [0          0          0          0         ] /Contents <" + strings.Repeat("0", 64) + ">"
	if err := u.Attach("decoy.txt", []byte(decoy)); err != nil {
		t.Fatal(err)
	}
	if err := u.SetCatalogEntry("Lang", String("en-US")); err != nil {
		t.Fatal(err)
	}
	if err := u.Sign(SignOptions{
		Certificate: cert,
		Key:         key,
		Reason:      decoy,
	}); err != nil {
		t.Fatal(err)
	}
	var signedBuf bytes.Buffer
	if _, err := u.WriteTo(&signedBuf); err != nil {
		t.Fatalf("WriteTo failed: %v", err)
	}

	rOut, err := NewReader(signedBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sigs := rOut.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("got %d signatures, want 1", len(sigs))
	}
	if err := sigs[0].Verify(); err != nil {
		t.Fatalf("Verify() failed with decoy placeholders in update: %v", err)
	}
	if !sigs[0].CoversWholeFile {
		t.Error("signature should cover whole file")
	}
	// Earlier catalog edits must have survived prepareSignature().
	if lang, ok := rOut.resolve(rOut.Catalog()["Lang"]).(String); !ok || string(lang) != "en-US" {
		t.Errorf("catalog /Lang clobbered: got %v", rOut.Catalog()["Lang"])
	}
	atts := rOut.Attachments()
	if len(atts) != 1 || atts[0].Name != "decoy.txt" {
		t.Fatalf("attachment clobbered by Sign: %+v", atts)
	}
	attData, err := atts[0].Data()
	if err != nil || string(attData) != decoy {
		t.Errorf("decoy attachment corrupted by placeholder patching: %q (%v)", attData, err)
	}

	// 2. Small ReservedBytes (< 16) must measure cleanly and report ReservedBytes error.
	rSmall, _ := NewReader(baseBytes)
	uSmall := Update(rSmall)
	if err := uSmall.Sign(SignOptions{Certificate: cert, Key: key, ReservedBytes: 8}); err != nil {
		t.Fatal(err)
	}
	var smallBuf bytes.Buffer
	_, err = uSmall.WriteTo(&smallBuf)
	if err == nil || !strings.Contains(err.Error(), "ReservedBytes") {
		t.Errorf("small ReservedBytes=8 gave err=%v, want ReservedBytes guidance", err)
	}
}

// --- Item 3: serialize.go CreationDate Encryption, PDF/A Sync & PDF/A-4, Idempotency, Dynamic W ---

func TestAuditSerializeCreationDateEncrypted(t *testing.T) {
	for _, method := range []EncryptionMethod{AES128, AES256} {
		doc := New()
		doc.CreationDate = time.Date(2026, 7, 4, 15, 30, 0, 0, time.UTC)
		doc.SetInfo(Info{Title: "Encrypted Date Test"})
		doc.Encrypt("pw", "owner", AllowAll, method)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(72, 100, "Secret")
		out := docBytes(t, doc)

		if bytes.Contains(out, []byte("D:20260704")) {
			t.Errorf("method %d leaked plaintext /CreationDate into encrypted PDF", method)
		}
		r, err := NewReaderPassword(out, "pw")
		if err != nil {
			t.Fatalf("method %d reopen: %v", method, err)
		}
		infoDict, ok := r.resolve(r.trailer["Info"]).(Dict)
		if !ok {
			t.Fatal("missing decrypted /Info dict")
		}
		cd, ok := r.resolve(infoDict["CreationDate"]).(String)
		if !ok || !strings.HasPrefix(string(cd), "D:20260704153000") {
			t.Errorf("method %d decrypted /CreationDate = %q, want D:20260704153000...", method, cd)
		}
	}
}

func TestAuditSerializePDFAInfoSyncAndPDFA4Rules(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

	// PDF/A-2b: /Info must emit /Producer ("gopdf" default) and /ModDate matching CreationDate.
	doc2 := New()
	doc2.CreationDate = ts
	doc2.SetInfo(Info{Title: "Sync Check"}) // empty Producer
	doc2.SetPDFA(PDFA2b)
	p2 := doc2.AddPage()
	p2.SetFont(font, 12)
	p2.Text(72, 100, "Archival")
	r2 := NewReaderOrFail(t, docBytes(t, doc2))
	info2, ok := r2.resolve(r2.trailer["Info"]).(Dict)
	if !ok {
		t.Fatal("PDF/A-2b missing /Info")
	}
	if prod, _ := r2.resolve(info2["Producer"]).(String); decodeTextString(prod) != "gopdf" {
		t.Errorf("PDF/A-2b /Info /Producer = %q, want gopdf", prod)
	}
	cd2, _ := r2.resolve(info2["CreationDate"]).(String)
	md2, _ := r2.resolve(info2["ModDate"]).(String)
	if string(cd2) == "" || string(cd2) != string(md2) {
		t.Errorf("PDF/A-2b /CreationDate=%q /ModDate=%q must match", cd2, md2)
	}

	// PDF/A-4 with non-zero CreationDate: /Info must contain ONLY /ModDate.
	doc4 := New()
	doc4.CreationDate = ts
	doc4.SetInfo(Info{Title: "PDFA4 Title", Author: "PDFA4 Author", Producer: "gopdf"})
	doc4.SetPDFA(PDFA4)
	p4 := doc4.AddPage()
	p4.SetFont(font, 12)
	p4.Text(72, 100, "Archival v4")
	r4 := NewReaderOrFail(t, docBytes(t, doc4))
	info4, ok := r4.resolve(r4.trailer["Info"]).(Dict)
	if !ok {
		t.Fatal("PDF/A-4 with CreationDate should emit /Info with /ModDate")
	}
	if len(info4) != 1 || info4["ModDate"] == nil {
		t.Errorf("PDF/A-4 /Info must contain ONLY /ModDate per ISO 19005-4 §6.1.3, got %+v", info4)
	}
	if r4.Info().Title != "PDFA4 Title" || r4.Info().Author != "PDFA4 Author" {
		t.Errorf("PDF/A-4 Reader.Info() XMP fallback mismatch: %+v", r4.Info())
	}

	// PDF/A-4 with zero CreationDate: /Info must be omitted completely.
	doc4Zero := New()
	doc4Zero.CreationDate = time.Time{}
	doc4Zero.SetInfo(Info{Title: "PDFA4 No Date"})
	doc4Zero.SetPDFA(PDFA4f)
	p4z := doc4Zero.AddPage()
	p4z.SetFont(font, 12)
	p4z.Text(72, 100, "Archival v4f")
	r4z := NewReaderOrFail(t, docBytes(t, doc4Zero))
	if r4z.trailer["Info"] != nil {
		t.Errorf("PDF/A-4 with zero CreationDate must omit /Info, got %v", r4z.trailer["Info"])
	}
}

func TestAuditSerializeWriteToIdempotent(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	doc := New()
	doc.CreationDate = time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	doc.SetInfo(Info{Title: "Idempotent"})
	doc.SetPDFA(PDFA3b)
	if err := doc.AttachAssociatedFile("data.json", "desc", "application/json", "Data", []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	p := doc.AddPage()
	p.SetFont(font, 12)
	p.Text(72, 100, "Write twice")

	idBefore := doc.documentID()
	var b1, b2 bytes.Buffer
	if _, err := doc.WriteTo(&b1); err != nil {
		t.Fatalf("first WriteTo: %v", err)
	}
	if _, err := doc.WriteTo(&b2); err != nil {
		t.Fatalf("second WriteTo: %v", err)
	}
	if !bytes.Equal(b1.Bytes(), b2.Bytes()) {
		t.Fatalf("WriteTo is not idempotent: first=%d bytes, second=%d bytes", b1.Len(), b2.Len())
	}
	if !bytes.Equal(idBefore, doc.documentID()) {
		t.Error("documentID changed after WriteTo")
	}
	r := NewReaderOrFail(t, b2.Bytes())
	if len(r.Attachments()) != 1 {
		t.Errorf("second WriteTo produced %d attachments, want 1", len(r.Attachments()))
	}
}

func TestAuditSerializePackedTailDynamicWidths(t *testing.T) {
	doc := New()
	doc.Compress = false
	var buf bytes.Buffer
	ow := &offsetWriter{w: &buf, n: (1 << 33) + 100}
	offsets := []int64{0, 10, (1 << 33) + 50, 0, 0}
	packed := map[int]int{1: 0}
	packedNums := []int{1}
	packedBodies := [][]byte{[]byte("<< /Type /Catalog >>")}
	if err := doc.writePackedTail(ow, offsets, packed, packedNums, packedBodies, 3, 4, 4, 1, 0, 0, make([]byte, 16), false); err != nil {
		t.Fatalf("writePackedTail: %v", err)
	}
	out := buf.Bytes()
	if !bytes.Contains(out, []byte("/W [1 8 2]")) {
		t.Errorf("expected /W [1 8 2] for >4GiB offsets, got:\n%s", out)
	}
	if bytes.Contains(out, []byte("/Info ")) {
		t.Error("expected /Info omitted when infoNum == 0")
	}
}

// --- Item 4: crypt.go, crypt_pubkey.go, reader.go ---

func TestAuditCryptAESCBCPaddingValidation(t *testing.T) {
	key := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	iv := bytes.Repeat([]byte{0x11}, aes.BlockSize)
	// Plaintext block ending in 0x04 with non-0x04 preceding bytes (invalid PKCS#7).
	rawBlock := []byte("0123456789AB\x01\x02\x03\x04")
	ct := make([]byte, aes.BlockSize+len(rawBlock))
	copy(ct[:aes.BlockSize], iv)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct[aes.BlockSize:], rawBlock)

	got, err := aesCBCDecrypt(key, ct)
	if err != nil {
		t.Fatalf("aesCBCDecrypt error: %v", err)
	}
	if !bytes.Equal(got, rawBlock) {
		t.Errorf("aesCBCDecrypt stripped invalid padding: got %x, want full %x", got, rawBlock)
	}

	// Valid PKCS#7 padding must still be stripped cleanly.
	validCT, err := aesCBCEncrypt(key, []byte("hello world"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := aesCBCDecrypt(key, validCT)
	if err != nil || string(plain) != "hello world" {
		t.Errorf("valid roundtrip = %q (%v), want hello world", plain, err)
	}
}

func TestAuditCryptEncryptMetadataFalseAndUnknownCFMAndKeyLen(t *testing.T) {
	// 1. Standard V4 R4 with EncryptMetadata=false: XMP metadata stream stays
	// plaintext while page content stream is encrypted.
	id := bytes.Repeat([]byte{0xAB}, 16)
	userPw := "secret"
	pBits := permissionBits(AllowAll)
	// Compute /O and /U using legacy algorithms with encryptMetadata=false.
	sum := md5.Sum(padPassword([]byte(userPw)))
	okey := sum[:]
	for i := 0; i < 50; i++ {
		s := md5.Sum(okey)
		okey = s[:]
	}
	o, _ := rc4Apply(okey[:16], padPassword([]byte(userPw)))
	tmp := make([]byte, 16)
	for i := 1; i <= 19; i++ {
		for j := 0; j < 16; j++ {
			tmp[j] = okey[j] ^ byte(i)
		}
		o, _ = rc4Apply(tmp, o)
	}
	fileKey := legacyFileKey([]byte(userPw), o, pBits, id, 4, 16, false)
	h := md5.New()
	h.Write(padBytes)
	h.Write(id)
	uVal, _ := rc4Apply(fileKey, h.Sum(nil))
	for i := 1; i <= 19; i++ {
		for j := 0; j < 16; j++ {
			tmp[j] = fileKey[j] ^ byte(i)
		}
		uVal, _ = rc4Apply(tmp, uVal)
	}
	uVal = append(uVal, make([]byte, 16)...)

	sc := &stdCrypt{key: fileKey, r: 4, stmF: cryptAESV2, strF: cryptAESV2, encryptMetadata: false}
	encPageContent, err := sc.encrypt(5, 0, []byte("BT /F1 12 Tf 72 700 Td (EncryptedBody) Tj ET"), cryptAESV2)
	if err != nil {
		t.Fatal(err)
	}
	xmpPlain := `<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?><x:xmpmeta><rdf:RDF><rdf:Description><dc:title><rdf:Alt><rdf:li xml:lang="x-default">PlaintextXMP</rdf:li></rdf:Alt></dc:title></rdf:Description></rdf:RDF></x:xmpmeta><?xpacket end="w"?>`

	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R /Metadata 6 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		5: kstream("", string(encPageContent)),
		6: kstream("/Type /Metadata /Subtype /XML", xmpPlain),
		7: fmt.Sprintf("<< /Filter /Standard /V 4 /R 4 /Length 128 /P %d /O <%X> /U <%X> /EncryptMetadata false /StmF /StdCF /StrF /StdCF /CF << /StdCF << /CFM /AESV2 /Length 16 >> >> >>", pBits, o, uVal),
	}
	raw := rawPDFOf(objs, fmt.Sprintf("/Encrypt 7 0 R /ID [<%X> <%X>]", id, id))

	r, err := NewReaderPassword(raw, userPw)
	if err != nil {
		t.Fatalf("open EncryptMetadata=false PDF: %v", err)
	}
	if txt, err := r.PageText(0); err != nil || !strings.Contains(txt, "EncryptedBody") {
		t.Errorf("page text = %q (%v)", txt, err)
	}
	if x := r.XMP(); x.Title != "PlaintextXMP" {
		t.Errorf("unencrypted XMP title = %q, want PlaintextXMP", x.Title)
	}

	// 2. Standard V4 with unknown /CFM must return an error.
	badCFM := bytes.Replace(raw, []byte("/CFM /AESV2"), []byte("/CFM /UnknownAlg"), 1)
	if _, err := NewReaderPassword(badCFM, userPw); err == nil {
		t.Error("newStdCrypt accepted unknown /CFM without error")
	}

	// 3. Standard V4 with StmF=/Identity and StrF=/StdCF must use max(stmLen, strLen) = 128.
	rMock := &Reader{
		trailer: Dict{"ID": Array{String(id)}},
	}
	encStrOnly := Dict{
		"Filter": Name("Standard"), "V": int64(4), "R": int64(4),
		"P": int64(pBits), "O": String(o), "U": String(uVal),
		"EncryptMetadata": false,
		"StmF":            Name("Identity"),
		"StrF":            Name("StdCF"),
		"CF":              Dict{"StdCF": Dict{"CFM": Name("AESV2"), "Length": int64(16)}},
	}
	cStrOnly, err := rMock.newStdCrypt(encStrOnly, userPw)
	if err != nil {
		t.Fatalf("newStdCrypt with StmF=/Identity, StrF=/StdCF failed: %v", err)
	}
	if len(cStrOnly.key) != 16 || cStrOnly.stmF != cryptNone || cStrOnly.strF != cryptAESV2 {
		t.Errorf("unexpected crypt config: keyLen=%d stmF=%v strF=%v", len(cStrOnly.key), cStrOnly.stmF, cStrOnly.strF)
	}
}

func TestAuditCryptPubKeyStrFUnknownCFMAndKeyLen(t *testing.T) {
	cert, signer := testSigner(t, "PubKey Audit")
	key := signer.(*rsa.PrivateKey)
	seed := bytes.Repeat([]byte{0x42}, 20)
	payload := make([]byte, 24)
	copy(payload[:20], seed)
	binary.BigEndian.PutUint32(payload[20:24], uint32(permissionBits(AllowAll)))
	env, err := buildCMSEnvelopedData(cert, payload, false)
	if err != nil {
		t.Fatal(err)
	}
	r := &Reader{pubCert: cert, pubKeyDec: key}

	// 1. Separate /StmF=/Identity and /StrF=/DefaultCryptFilter.
	encSep := Dict{
		"Filter": Name("Adobe.PubSec"), "V": int64(4),
		"StmF": Name("Identity"),
		"StrF": Name("DefaultCryptFilter"),
		"CF": Dict{
			"DefaultCryptFilter": Dict{
				"CFM": Name("AESV2"), "Length": int64(16),
				"EncryptMetadata": false,
				"Recipients":      Array{String(env)},
			},
		},
	}
	c, err := r.newPubKeyCrypt(encSep)
	if err != nil {
		t.Fatalf("newPubKeyCrypt separate StrF failed: %v", err)
	}
	if c.stmF != cryptNone || c.strF != cryptAESV2 || c.encryptMetadata {
		t.Errorf("unexpected pubkey config: stmF=%v strF=%v encMeta=%v", c.stmF, c.strF, c.encryptMetadata)
	}

	// 2. Unknown /CFM must return an error.
	encBadCFM := Dict{
		"Filter": Name("Adobe.PubSec"), "V": int64(4),
		"StmF": Name("DefaultCryptFilter"), "StrF": Name("DefaultCryptFilter"),
		"CF": Dict{
			"DefaultCryptFilter": Dict{
				"CFM":        Name("BogusCFM"),
				"Recipients": Array{String(env)},
			},
		},
	}
	if _, err := r.newPubKeyCrypt(encBadCFM); err == nil {
		t.Error("newPubKeyCrypt accepted unknown /CFM")
	}

	// 3. Invalid RC4 key length (1..39 bits) must be rejected for V2 and V4.
	for _, badBits := range []int64{1, 16, 24, 39} {
		encV2Bad := Dict{
			"Filter": Name("Adobe.PubSec"), "V": int64(2),
			"Length": badBits, "Recipients": Array{String(env)},
		}
		if _, err := r.newPubKeyCrypt(encV2Bad); err == nil {
			t.Errorf("newPubKeyCrypt V=2 accepted invalid key length %d", badBits)
		}
	}
	for _, badLen := range []int64{1, 4, 24, 39} {
		encV4Bad := Dict{
			"Filter": Name("Adobe.PubSec"), "V": int64(4),
			"StmF": Name("DefaultCryptFilter"), "StrF": Name("DefaultCryptFilter"),
			"CF": Dict{
				"DefaultCryptFilter": Dict{
					"CFM": Name("V2"), "Length": badLen,
					"Recipients": Array{String(env)},
				},
			},
		}
		if _, err := r.newPubKeyCrypt(encV4Bad); err == nil {
			t.Errorf("newPubKeyCrypt V=4 RC4 accepted invalid Length=%d", badLen)
		}
	}
	// Verify SHA-1 derivation still matches for valid V2 40-bit RC4.
	encV2OK := Dict{
		"Filter": Name("Adobe.PubSec"), "V": int64(2),
		"Length": int64(40), "Recipients": Array{String(env)},
	}
	c40, err := r.newPubKeyCrypt(encV2OK)
	if err != nil || len(c40.key) != 5 {
		t.Errorf("newPubKeyCrypt V=2 40-bit failed: c=%v err=%v", c40, err)
	}
	h := sha1.New()
	h.Write(seed)
	h.Write(env)
	if !bytes.Equal(c40.key, h.Sum(nil)[:5]) {
		t.Error("40-bit pubkey derived key mismatch")
	}
}

// --- Item 5: reader.go, filters.go, attachment.go, rewrite.go, update.go ---

func TestAuditParserLengthOverflowAndObjStmGuards(t *testing.T) {
	// 1. Stream /Length = math.MaxInt must not panic on start+length overflow.
	raw := rawPDFOf(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 5 0 R >>",
		5: fmt.Sprintf("<< /Length %d >>\nstream\nBT ET\nendstream", math.MaxInt),
	}, "")
	r, err := NewReader(raw)
	if err != nil {
		t.Fatalf("NewReader failed on overflowing /Length: %v", err)
	}
	if _, err := r.PageText(0); err != nil {
		t.Fatalf("PageText failed: %v", err)
	}

	// 2. ObjStm with huge /N and tiny /First must not OOM; negative offset rejected.
	rNeg := NewReaderOrFail(t, rawPDFOf(map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R >>",
		2:  "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
		10: kstream("/Type /ObjStm /N 8000000 /First 7", "11 -5  <<>>"),
	}, ""))
	if _, err := rNeg.loadObjStm(10); err == nil {
		t.Error("loadObjStm accepted negative object offset")
	}

	// 3. ObjStm with out-of-bounds positive offset must not panic.
	rOOB := NewReaderOrFail(t, rawPDFOf(map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R >>",
		2:  "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
		10: kstream("/Type /ObjStm /N 1 /First 13", "11 999999999 <<>>"),
	}, ""))
	if v, err := rOOB.objStmObject(10, 11); err != nil || v != nil {
		t.Errorf("objStmObject OOB = (%v, %v), want (nil, nil)", v, err)
	}
}

func TestAuditFiltersApplyPredictorBounds(t *testing.T) {
	r := &Reader{}
	cases := []struct {
		name string
		parm Dict
	}{
		{"bad bpc 3", Dict{"Predictor": int64(12), "BitsPerComponent": int64(3), "Colors": int64(1), "Columns": int64(4)}},
		{"bad bpc 32", Dict{"Predictor": int64(12), "BitsPerComponent": int64(32), "Colors": int64(1), "Columns": int64(4)}},
		{"bad colors 0", Dict{"Predictor": int64(12), "BitsPerComponent": int64(8), "Colors": int64(0), "Columns": int64(4)}},
		{"bad colors 65", Dict{"Predictor": int64(12), "BitsPerComponent": int64(8), "Colors": int64(65), "Columns": int64(4)}},
		{"bad columns huge", Dict{"Predictor": int64(12), "BitsPerComponent": int64(8), "Colors": int64(1), "Columns": int64(maxDecodedStream + 1)}},
		{"rowLen overflow cap", Dict{"Predictor": int64(12), "BitsPerComponent": int64(16), "Colors": int64(64), "Columns": int64(maxDecodedStream)}},
	}
	for _, tc := range cases {
		if _, err := applyPredictor([]byte{0, 1, 2, 3, 4}, tc.parm, r); err == nil {
			t.Errorf("applyPredictor accepted invalid params (%s)", tc.name)
		}
	}
}

func TestAuditAttachmentCyclicTreeAFAndSameUpdaterRemove(t *testing.T) {
	// 1. Cyclic nameTree must terminate without hanging.
	cyclic := rawPDFOf(map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R /Names << /EmbeddedFiles 10 0 R >> >>",
		2:  "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
		10: "<< /Kids [11 0 R 11 0 R] >>",
		11: "<< /Kids [10 0 R 10 0 R] >>",
	}, "")
	rCyc := NewReaderOrFail(t, cyclic)
	if got := rCyc.Attachments(); len(got) != 0 {
		t.Errorf("cyclic nameTree returned %d attachments", len(got))
	}

	// 2. Catalog /AF and page /AF attachments (not in /Names /EmbeddedFiles)
	// must be returned by Attachments() and removed (including /AF and /EF streams)
	// by Updater.RemoveAttachments().
	afPDF := rawPDFOf(map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R /AF [10 0 R] >>",
		2:  "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /AF [12 0 R] >>",
		10: "<< /Type /Filespec /F (cat.txt) /UF (cat.txt) /AFRelationship /Data /EF << /F 11 0 R >> >>",
		11: kstream("/Type /EmbeddedFile", "catalog-af-secret"),
		12: "<< /Type /Filespec /F (page.txt) /UF (page.txt) /AFRelationship /Supplement /EF << /F 13 0 R >> >>",
		13: kstream("/Type /EmbeddedFile", "page-af-secret"),
	}, "")
	rAF := NewReaderOrFail(t, afPDF)
	atts := rAF.Attachments()
	if len(atts) != 2 {
		t.Fatalf("expected 2 /AF attachments, got %d: %+v", len(atts), atts)
	}
	uAF := Update(rAF)
	n, err := uAF.RemoveAttachments(nil)
	if err != nil || n != 2 {
		t.Fatalf("RemoveAttachments = (%d, %v), want (2, nil)", n, err)
	}
	var afOut bytes.Buffer
	if _, err := uAF.WriteTo(&afOut); err != nil {
		t.Fatal(err)
	}
	rAfter := NewReaderOrFail(t, afOut.Bytes())
	if len(rAfter.Attachments()) != 0 {
		t.Errorf("attachments survived RemoveAttachments: %+v", rAfter.Attachments())
	}
	if rAfter.Catalog()["AF"] != nil {
		t.Error("catalog /AF was not removed")
	}
	if rAfter.PageDict(0)["AF"] != nil {
		t.Error("page /AF was not removed")
	}
	// Underlying /EF stream objects 11 and 13 must now be empty.
	for _, stmNum := range []int{11, 13} {
		stm, ok := rAfter.resolve(Ref{Num: stmNum}).(*rawStream)
		if !ok || len(stm.data) != 0 {
			t.Errorf("stream %d was not cleared: %+v", stmNum, stm)
		}
	}

	// 3. Attach + RemoveAttachments in the SAME Updater on an attachment-free PDF.
	doc := New()
	doc.AddPage()
	rClean := NewReaderOrFail(t, docBytes(t, doc))
	uSame := Update(rClean)
	if err := uSame.Attach("ephemeral.txt", []byte("gone-before-write")); err != nil {
		t.Fatal(err)
	}
	nSame, err := uSame.RemoveAttachments(nil)
	if err != nil || nSame != 1 {
		t.Fatalf("same-Updater RemoveAttachments = (%d, %v), want (1, nil)", nSame, err)
	}
	var sameBuf bytes.Buffer
	if _, err := uSame.WriteTo(&sameBuf); err != nil {
		t.Fatal(err)
	}
	if got := NewReaderOrFail(t, sameBuf.Bytes()).Attachments(); len(got) != 0 {
		t.Errorf("same-Updater attachment survived removal: %+v", got)
	}
}

func TestAuditGenerationNumbersAndRewriterVersion(t *testing.T) {
	// Build a valid PDF where object 5 has generation 2 (5 2 obj / 5 2 R).
	var b bytes.Buffer
	b.WriteString("JUNK-PREFIX%PDF-1.6\n%\xe2\xe3\xcf\xd3\n")
	offs := map[int]int{}
	addObj := func(num, gen int, body string) {
		offs[num] = b.Len()
		fmt.Fprintf(&b, "%d %d obj\n%s\nendobj\n", num, gen, body)
	}
	addObj(1, 0, "<< /Type /Catalog /Pages 2 0 R >>")
	addObj(2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	addObj(3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 2 R >>")
	addObj(4, 0, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	addObj(5, 2, kstream("", "BT /F1 12 Tf 20 150 Td (Gen2) Tj ET"))
	xrefOff := b.Len()
	fmt.Fprintf(&b, "xref\n0 6\n0000000000 65535 f \n")
	fmt.Fprintf(&b, "%010d 00000 n \n", offs[1])
	fmt.Fprintf(&b, "%010d 00000 n \n", offs[2])
	fmt.Fprintf(&b, "%010d 00000 n \n", offs[3])
	fmt.Fprintf(&b, "%010d 00000 n \n", offs[4])
	fmt.Fprintf(&b, "%010d 00002 n \n", offs[5])
	fmt.Fprintf(&b, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefOff)

	r := NewReaderOrFail(t, b.Bytes())
	if r.xref[5].gen != 2 {
		t.Fatalf("r.xref[5].gen = %d, want 2", r.xref[5].gen)
	}

	// 1. Rewrite must detect version "1.6" past the leading prefix AND normalize 5 2 R -> 5 0 R.
	var rwBuf bytes.Buffer
	if _, err := Rewrite(r, &rwBuf); err != nil {
		t.Fatal(err)
	}
	rwBytes := rwBuf.Bytes()
	if !bytes.HasPrefix(rwBytes, []byte("%PDF-1.6\n")) {
		t.Errorf("Rewrite version header = %q, want %%PDF-1.6", rwBytes[:10])
	}
	if bytes.Contains(rwBytes, []byte("5 2 R")) {
		t.Error("Rewrite left non-zero generation reference 5 2 R pointing at 5 0 obj")
	}
	if !bytes.Contains(rwBytes, []byte("5 0 R")) {
		t.Error("Rewrite did not normalize 5 2 R to 5 0 R")
	}

	// 2. Updater updating object 5 must emit "5 2 obj" and "00002 n".
	u := Update(r)
	if err := u.SetObject(Ref{Num: 5, Gen: 2}, NewStream(Dict{}, []byte("BT /F1 12 Tf 20 150 Td (UpdatedGen2) Tj ET"))); err != nil {
		t.Fatal(err)
	}
	var upBuf bytes.Buffer
	if _, err := u.WriteTo(&upBuf); err != nil {
		t.Fatal(err)
	}
	appended := upBuf.Bytes()[len(b.Bytes()):]
	if !bytes.Contains(appended, []byte("5 2 obj")) || !bytes.Contains(appended, []byte(" 00002 n")) {
		t.Errorf("Updater did not preserve gen 2 on updated object 5:\n%s", appended)
	}

	// 3. rewriter.version() must reject bogus "1/0" and fall back to "1.7".
	rwBad := &rewriter{r: &Reader{data: []byte("%PDF-1/0\n")}}
	if got := rwBad.version(); got != "1.7" {
		t.Errorf("rewriter.version() on %%PDF-1/0 = %q, want 1.7", got)
	}
}

// --- Item 6: Redaction bypasses, Shared Form XObject, Form paths, Rotated/Y-flipped Images ---

func TestAuditRedactCyclicDropTreeNoHang(t *testing.T) {
	cyclic := rawPDFOf(map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R /Names << /EmbeddedFiles 10 0 R >> >>",
		2:  "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		4:  "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		5:  kstream("", "BT /F1 12 Tf 20 150 Td (Hello) Tj ET"),
		10: "<< /Kids [11 0 R 11 0 R] >>",
		11: "<< /Kids [10 0 R 10 0 R] >>",
	}, "")
	r := NewReaderOrFail(t, cyclic)
	rd := Redact(r)
	rd.Text("Hello")
	var out bytes.Buffer
	if _, err := rd.WriteTo(&out); err != nil {
		t.Fatalf("Redact on cyclic attachment tree failed: %v", err)
	}
}

func TestAuditRedactPatternAcrossAllChannelsAndCheckRemoved(t *testing.T) {
	const ssn = "123-45-6789"
	reSSN := regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)

	// Build a PDF planting the SSN across every single side channel and
	// using both hyphen-wrapped lines and TJ-kerned appearance stream.
	xfaXML := "<xfa:datasets><xfa:data><ssn>" + ssn + "</ssn></xfa:data></xfa:datasets>"
	pageContent := "BT /F1 12 Tf 50 700 Td (Case: 123-45-) Tj 0 -16 Td (6789 end) Tj ET\n" +
		"/Span << /ActualText (SSN " + ssn + ") /Alt (Alt " + ssn + ") >> BDC BT /F1 12 Tf 50 650 Td (masked) Tj ET EMC\n"
	// Appearance stream draws the SSN using TJ kerning so no single PDF string operand contains it!
	apStream := "BT /F1 12 Tf 2 5 Td [(123-) -15 (45-) -15 (6789)] TJ ET"

	raw := rawPDFOf(map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R /Outlines 10 0 R /StructTreeRoot 12 0 R /AcroForm 14 0 R >>",
		2:  "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R /Annots [16 0 R 17 0 R 18 0 R] >>",
		4:  "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		5:  kstream("", pageContent),
		10: "<< /Type /Outlines /First 11 0 R /Last 11 0 R /Count 1 >>",
		11: "<< /Title (Bookmark " + ssn + ") /Parent 10 0 R /Dest [3 0 R /Fit] >>",
		12: "<< /Type /StructTreeRoot /K [13 0 R] >>",
		13: "<< /Type /StructElem /S /P /P 12 0 R /Alt (Alt " + ssn + ") /ActualText (AT " + ssn + ") /E (Exp " + ssn + ") /T (Title " + ssn + ") >>",
		14: "<< /Fields [15 0 R] /XFA [(datasets) 20 0 R] >>",
		15: "<< /FT /Ch /T (Field " + ssn + ") /TU (Tip " + ssn + ") /DV (Def " + ssn + ") /V [(Val " + ssn + ") (Other)] /Opt [[(" + ssn + ") (Disp " + ssn + ")]] >>",
		16: "<< /Type /Annot /Subtype /Link /Rect [50 500 200 520] /A << /S /URI /URI (https://example.com/?id=" + ssn + ") >> >>",
		17: "<< /Type /Annot /Subtype /Text /Rect [50 450 70 470] /Contents (Note " + ssn + ") /RC (<p>" + ssn + "</p>) /T (Author " + ssn + ") /Subj (Subj " + ssn + ") >>",
		18: "<< /Type /Annot /Subtype /FreeText /Rect [50 400 250 430] /Contents (Clean) /AP << /N 19 0 R >> >>",
		19: kstream("/Type /XObject /Subtype /Form /BBox [0 0 200 30] /Resources << /Font << /F1 4 0 R >> >>", apStream),
		20: kstream("", xfaXML),
	}, "")

	// Also verify checkRemoved catches unredacted object-graph residue directly.
	rRaw := NewReaderOrFail(t, raw)
	rdCheck := Redact(rRaw)
	rdCheck.Pattern(reSSN)
	if err := rdCheck.checkRemoved(raw); err == nil {
		t.Fatal("checkRemoved failed to detect unredacted pattern")
	}

	// Run full pattern redaction (NO literal rules — pattern ONLY).
	rd := Redact(rRaw)
	rd.Pattern(reSSN)
	var out bytes.Buffer
	if _, err := rd.WriteTo(&out); err != nil {
		t.Fatalf("pattern redaction failed: %v", err)
	}
	if w := whereHeld(out.Bytes(), ssn); w != "" {
		t.Fatalf("SSN survived pattern redaction: %s", w)
	}

	// Verify checkRemoved catches a pattern that only appears in /Outlines (not page text).
	outlineOnly := rawPDFOf(map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R /Outlines 10 0 R >>",
		2:  "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		4:  "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		5:  kstream("", "BT /F1 12 Tf 20 150 Td (Nothing here) Tj ET"),
		10: "<< /Type /Outlines /First 11 0 R /Last 11 0 R /Count 1 >>",
		11: "<< /Title (Leaked " + ssn + ") /Parent 10 0 R >>",
	}, "")
	if err := rdCheck.checkRemoved(outlineOnly); err == nil {
		t.Error("checkRemoved failed to detect leaked pattern in /Outlines /Title")
	}

	// Verify space-wrapped pattern across two lines is redacted AND checked.
	reMultiWord := regexp.MustCompile(`SECRET\s+CODE\s+\d{4}`)
	wrappedPDF := rawPDFOf(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		5: kstream("", "BT /F1 12 Tf 20 150 Td (Prefix SECRET) Tj 0 -16 Td (CODE 9876 suffix) Tj ET"),
	}, "")
	rdWrap := Redact(NewReaderOrFail(t, wrappedPDF))
	rdWrap.Pattern(reMultiWord)
	var wrapOut bytes.Buffer
	if _, err := rdWrap.WriteTo(&wrapOut); err != nil {
		t.Fatalf("wrapped pattern redaction failed: %v", err)
	}
	rWrap := NewReaderOrFail(t, wrapOut.Bytes())
	txt, _ := rWrap.PageText(0)
	if strings.Contains(txt, "SECRET") || strings.Contains(txt, "9876") {
		t.Errorf("wrapped pattern survived: %q", txt)
	}
	if !strings.Contains(txt, "Prefix") || !strings.Contains(txt, "suffix") {
		t.Errorf("surrounding text lost: %q", txt)
	}

	// Verify CID/Type0 embedded font inside an annotation /AP stream (glyph IDs,
	// not ASCII bytes) is decoded via textExtractor and dropped by pattern redaction.
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	cidDoc := New()
	cidDoc.Compress = false
	cidPage := cidDoc.AddPage()
	cidPage.SetFont(font, 12)
	cidPage.Text(72, 100, "Clean page body 0123456789-")
	cidBase := docBytes(t, cidDoc)
	rCID := NewReaderOrFail(t, cidBase)
	resCID := rCID.resolve(rCID.PageDict(0)["Resources"]).(Dict)
	fontsCID := rCID.resolve(resCID["Font"]).(Dict)
	var fontRef Ref
	for _, v := range fontsCID {
		if ref, ok := v.(Ref); ok {
			fontRef = ref
			break
		}
	}
	if fontRef.Num == 0 {
		t.Fatal("missing embedded Type0 font reference")
	}
	// Encode the SSN as Type0/Identity-H 2-byte glyph IDs (no ASCII "123-45-6789" in stream bytes!).
	var gidHex strings.Builder
	for _, ch := range ssn {
		gid := font.ttf.cmap[ch]
		fmt.Fprintf(&gidHex, "%04X", gid)
	}
	apCID := fmt.Sprintf("BT /F1 12 Tf 2 5 Td <%s> Tj ET", gidHex.String())
	if strings.Contains(apCID, ssn) {
		t.Fatal("test premise: CID appearance stream should not contain ASCII SSN")
	}
	uCID := Update(rCID)
	apObj := uCID.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Form"),
		"BBox":      Array{0.0, 0.0, 200.0, 30.0},
		"Resources": Dict{"Font": Dict{"F1": fontRef}},
	}, []byte(apCID)))
	annotObj := uCID.AddObject(Dict{
		"Type": Name("Annot"), "Subtype": Name("FreeText"),
		"Rect":     Array{50.0, 400.0, 250.0, 430.0},
		"Contents": String("Clean"),
		"AP":       Dict{"N": apObj},
	})
	if err := uCID.SetPageEntry(0, "Annots", Array{annotObj}); err != nil {
		t.Fatal(err)
	}
	var cidWithAP bytes.Buffer
	if _, err := uCID.WriteTo(&cidWithAP); err != nil {
		t.Fatal(err)
	}
	rCIDWithAP := NewReaderOrFail(t, cidWithAP.Bytes())
	if !strings.Contains(rCIDWithAP.annotationText(0), ssn) {
		t.Fatalf("test premise: annotationText did not extract CID SSN: %q", rCIDWithAP.annotationText(0))
	}
	rdCID := Redact(rCIDWithAP)
	rdCID.Pattern(reSSN)
	var cidRedacted bytes.Buffer
	if _, err := rdCID.WriteTo(&cidRedacted); err != nil {
		t.Fatalf("CID /AP pattern redaction failed: %v", err)
	}
	rCIDFinal := NewReaderOrFail(t, cidRedacted.Bytes())
	if got := rCIDFinal.annotationText(0); strings.Contains(got, ssn) {
		t.Errorf("CID /AP SSN survived redaction: %q", got)
	}
}

func TestAuditRedactSharedFormXObjectAndFormPaths(t *testing.T) {
	// Shared Form XObject (obj 20) referenced by BOTH Page 0 and Page 1.
	// Contains both text and a vector rectangle.
	formStream := "10 10 80 20 re f\nBT /F1 12 Tf 10 50 Td (SharedFormText) Tj ET\n"
	raw := rawPDFOf(map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R >>",
		2:  "<< /Type /Pages /Kids [3 0 R 6 0 R] /Count 2 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 4 0 R >> /XObject << /Fm1 20 0 R >> >> /Contents 5 0 R >>",
		4:  "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		5:  kstream("", "q 1 0 0 1 50 100 cm /Fm1 Do Q"),
		6:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 4 0 R >> /XObject << /Fm1 20 0 R >> >> /Contents 7 0 R >>",
		7:  kstream("", "q 1 0 0 1 50 100 cm /Fm1 Do Q"),
		20: kstream("/Type /XObject /Subtype /Form /BBox [0 0 200 100] /Resources << /Font << /F1 4 0 R >> >>", formStream),
	}, "")

	// Redact ONLY Page 0 covering both the form's text (PDF y=150 -> top-left y=50)
	// and vector rect (PDF x=60..140, y=110..130 -> top-left x=60..140, y=70..90).
	r := NewReaderOrFail(t, raw)
	rd := Redact(r)
	rd.Area(0, 40, 20, 180, 90)
	var out bytes.Buffer
	if _, err := rd.WriteTo(&out); err != nil {
		t.Fatalf("Redact shared form failed: %v", err)
	}

	rOut := NewReaderOrFail(t, out.Bytes())
	txt0, _ := rOut.PageText(0)
	txt1, _ := rOut.PageText(1)
	if strings.Contains(txt0, "SharedFormText") {
		t.Errorf("Page 0 text was NOT redacted (wiped out by Page 1?): %q", txt0)
	}
	if !strings.Contains(txt1, "SharedFormText") {
		t.Errorf("Page 1 text was wrongly redacted by Page 0 Area: %q", txt1)
	}

	// Verify Page 0's Form XObject copy dropped the vector rectangle while Page 1's kept it.
	getFormData := func(page int) string {
		res := rOut.resolve(rOut.PageDict(page)["Resources"]).(Dict)
		xobjs := rOut.resolve(res["XObject"]).(Dict)
		stm := rOut.resolve(xobjs["Fm1"]).(*rawStream)
		dec, err := rOut.decodeStream(stm.dict, stm.data)
		if err != nil {
			t.Fatal(err)
		}
		return string(dec)
	}
	if strings.Contains(getFormData(0), "10 10 80 20 re") {
		t.Errorf("Page 0 Form XObject kept vector rectangle inside redacted Area: %q", getFormData(0))
	}
	if !strings.Contains(getFormData(1), "10 10 80 20 re") {
		t.Errorf("Page 1 Form XObject lost vector rectangle: %q", getFormData(1))
	}
}

func TestAuditRedactRotatedAndYFlippedImages(t *testing.T) {
	// Create a 20x20 image with distinct quadrant colors:
	// top-half (py 0..9) = RED, bottom-half (py 10..19) = BLUE.
	rgbPixels := make([]byte, 20*20*3)
	for py := 0; py < 20; py++ {
		for px := 0; px < 20; px++ {
			off := (py*20 + px) * 3
			if py < 10 {
				rgbPixels[off], rgbPixels[off+1], rgbPixels[off+2] = 255, 0, 0 // RED top
			} else {
				rgbPixels[off], rgbPixels[off+1], rgbPixels[off+2] = 0, 0, 255 // BLUE bottom
			}
		}
	}

	makeImgPDF := func(cm string) []byte {
		return rawPDFOf(map[int]string{
			1:  "<< /Type /Catalog /Pages 2 0 R >>",
			2:  "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /XObject << /Im1 10 0 R >> >> /Contents 5 0 R >>",
			5:  kstream("", fmt.Sprintf("q %s cm /Im1 Do Q", cm)),
			10: kstream("/Type /XObject /Subtype /Image /Width 20 /Height 20 /ColorSpace /DeviceRGB /BitsPerComponent 8", string(rgbPixels)),
		}, "")
	}

	// Subtest 1: Y-flipped image [100 0 0 -100 50 700] on [0 0 600 800].
	// Top half on page (y=100..150) displays the BOTTOM half of raw pixels (BLUE).
	rFlip := NewReaderOrFail(t, makeImgPDF("100 0 0 -100 50 700"))
	rdFlip := Redact(rFlip)
	rdFlip.SetFill(Color{R: 0, G: 255, B: 0}) // Green fill to identify scrubbed pixels
	rdFlip.Area(0, 50, 100, 100, 50)          // Top half on page
	var flipOut bytes.Buffer
	if _, err := rdFlip.WriteTo(&flipOut); err != nil {
		t.Fatal(err)
	}
	rFlipOut := NewReaderOrFail(t, flipOut.Bytes())
	imgsFlip, err := rFlipOut.PageImages(0)
	if err != nil || len(imgsFlip) != 1 {
		t.Fatalf("PageImages = (%d, %v)", len(imgsFlip), err)
	}
	decFlip, err := imgsFlip[0].Decode()
	if err != nil {
		t.Fatal(err)
	}
	// Raw top pixel (py=2, RED) must STAY RED; raw bottom pixel (py=17, was BLUE) must become GREEN!
	if c := color.RGBAModel.Convert(decFlip.At(10, 2)).(color.RGBA); c.R < 200 || c.G > 50 {
		t.Errorf("Y-flipped: raw top pixel (unredacted bottom on page) changed to %+v, want RED", c)
	}
	if c := color.RGBAModel.Convert(decFlip.At(10, 17)).(color.RGBA); c.G < 200 || c.B > 50 {
		t.Errorf("Y-flipped: raw bottom pixel (redacted top on page) is %+v, want GREEN", c)
	}

	// Subtest 2: 90-degree rotated image [0 100 -100 0 150 600] on [0 0 600 800].
	// (u,v)=(0,1) [raw top-left] maps to PDF (50, 600) -> page (50, 200).
	// (u,v)=(1,1) [raw top-right] maps to PDF (50, 700) -> page (50, 100).
	// So the LEFT half on the page (x=50..100, y=100..200) is the RAW TOP half (RED)!
	rRot := NewReaderOrFail(t, makeImgPDF("0 100 -100 0 150 600"))
	rdRot := Redact(rRot)
	rdRot.SetFill(Color{R: 0, G: 255, B: 0})
	rdRot.Area(0, 50, 100, 50, 100) // Left half on page
	var rotOut bytes.Buffer
	if _, err := rdRot.WriteTo(&rotOut); err != nil {
		t.Fatal(err)
	}
	imgsRot, err := NewReaderOrFail(t, rotOut.Bytes()).PageImages(0)
	if err != nil || len(imgsRot) != 1 {
		t.Fatalf("PageImages rot = (%d, %v)", len(imgsRot), err)
	}
	decRot, err := imgsRot[0].Decode()
	if err != nil {
		t.Fatal(err)
	}
	// Raw top (py=2) was on the LEFT of page -> must be GREEN!
	// Raw bottom (py=17) was on the RIGHT of page -> must STAY BLUE!
	if c := color.RGBAModel.Convert(decRot.At(10, 2)).(color.RGBA); c.G < 200 {
		t.Errorf("90-deg rotated: raw top pixel (redacted left half) is %+v, want GREEN", c)
	}
	if c := color.RGBAModel.Convert(decRot.At(10, 17)).(color.RGBA); c.B < 200 {
		t.Errorf("90-deg rotated: raw bottom pixel (unredacted right half) changed to %+v, want BLUE", c)
	}

	// Subtest 3: pageRectFor forward matrix round-trips with imageRegionFor.
	origImgs, _ := rRot.PageImages(0)
	img := origImgs[0]
	drawn := rect{img.X, img.Y, img.X + img.W, img.Y + img.H}
	wantArea := rect{50, 100, 100, 200}
	reg := imageRegionFor(wantArea, img, drawn)
	gotArea := pageRectFor(img, reg)
	if math.Abs(gotArea.x0-wantArea.x0) > 1e-6 || math.Abs(gotArea.y0-wantArea.y0) > 1e-6 ||
		math.Abs(gotArea.x1-wantArea.x1) > 1e-6 || math.Abs(gotArea.y1-wantArea.y1) > 1e-6 {
		t.Errorf("pageRectFor(imageRegionFor) = %+v, want %+v", gotArea, wantArea)
	}
}

// --- Item 7: keeponly branding cleanup ---

func TestAuditKeepOnlyCMapNames(t *testing.T) {
	cmap := []byte("/CIDInit /ProcSet findresource begin 12 dict begin begincmap\n" +
		"1 begincodespacerange <00> <FF> endcodespacerange\n" +
		"1 beginbfchar <41> <0041> endbfchar\nendcmap end end")
	ucs := rebuildCMap(cmap, true, String("Adobe"), String("UCS"), 0)
	if !bytes.Contains(ucs, []byte("/gopdf-UCS")) || bytes.Contains(bytes.ToLower(ucs), []byte("celatum")) {
		t.Errorf("unexpected ToUnicode CMapName:\n%s", ucs)
	}
	enc := rebuildCMap(cmap, false, String("Adobe"), String("Identity"), 0)
	if !bytes.Contains(enc, []byte("/gopdf-Encoding")) || bytes.Contains(bytes.ToLower(enc), []byte("celatum")) {
		t.Errorf("unexpected Encoding CMapName:\n%s", enc)
	}
}

// Keep unused import check satisfied in case image is used in future helpers.
var _ image.Image
