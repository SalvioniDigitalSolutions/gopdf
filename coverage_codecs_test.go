package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"math/big"
	"testing"
	"time"
)

// TestCFFOutlinesComprehensive covers cffReals/cffReal, custom CFF
// encodings (format 0, format 1, supplemental), predefined Expert and
// ExpertSubset charsets, Type 2 curve/flex/seac operators, and FDSelect
// format 0 and 3.
func TestCFFOutlinesComprehensive(t *testing.T) {
	// cffReals & cffReal: int16 (28), int32 (29), nibble real (30),
	// 1-byte (32..246), 2-byte pos (247..250), 2-byte neg (251..254).
	operands := []byte{
		28, 0x01, 0x00, // 256
		29, 0x00, 0x01, 0x00, 0x00, // 65536
		30, 0x0A, 0x00, 0x1F, // 0.001 (0 . 0 0 1 F)
		30, 0xE1, 0xA5, 0xC2, 0xFF, // -1.5E-2
		30, 0x2B, 0x3F, // 2E3 = 2000
		139,    // 0
		247, 0, // +108
		251, 0, // -108
	}
	got := cffReals(operands)
	want := []float64{256, 65536, 0.001, -0.015, 2000, 0, 108, -108}
	if len(got) != len(want) {
		t.Fatalf("cffReals len=%d (%v), want %d", len(got), got, len(want))
	}
	for i := range want {
		if d := got[i] - want[i]; d < -1e-9 || d > 1e-9 {
			t.Errorf("cffReals[%d] = %g, want %g", i, got[i], want[i])
		}
	}

	// Build synthetic bare CFF with:
	// - custom FontMatrix (nibbles 0.001)
	// - Type 2 charstrings covering rcurveline, rlinecurve, vvcurveto, hhcurveto,
	//   vhcurveto, hvcurveto, flex, hflex, hflex1, flex1, hintmask, endchar seac
	t2Num := func(v int) []byte {
		if v >= -107 && v <= 107 {
			return []byte{byte(v + 139)}
		}
		return []byte{28, byte(v >> 8), byte(v)}
	}
	t2Ops := func(items ...any) []byte {
		var out []byte
		for _, it := range items {
			switch v := it.(type) {
			case int:
				out = append(out, t2Num(v)...)
			case byte:
				out = append(out, v)
			case []byte:
				out = append(out, v...)
			}
		}
		return out
	}

	csNotdef := []byte{14}
	// Glyph 1 ('A'): hstem, hintmask, rmoveto, rcurveline, rlinecurve, vvcurveto, hhcurveto
	csA := t2Ops(
		0, 50, byte(1), // hstem (1 stem -> 1 hintmask byte)
		byte(19), byte(0x80), // hintmask
		10, 10, byte(21), // rmoveto
		20, 0, 20, 20, 0, 20, 10, 10, byte(24), // rcurveline
		10, 0, 20, 0, 20, 20, 0, 20, byte(25), // rlinecurve
		5, 10, 20, 20, 10, byte(26), // vvcurveto with leading dx1
		5, 10, 20, 20, 10, byte(27), // hhcurveto with leading dy1
		10, 20, 20, 10, 5, byte(30), // vhcurveto with extra
		10, 20, 20, 10, 5, byte(31), // hvcurveto with extra
		byte(14),
	)
	// Glyph 2 ('B'): flex, hflex, hflex1, flex1, hmoveto, vmoveto, hlineto, vlineto
	csB := t2Ops(
		10, byte(22), // hmoveto
		10, byte(4), // vmoveto
		50, 50, byte(6), // hlineto
		50, 50, byte(7), // vlineto
		10, 0, 10, 10, 10, 0, 10, 0, 10, -10, 10, 0, 50, byte(12), byte(35), // flex
		10, 10, 10, 10, 10, 10, 10, byte(12), byte(34), // hflex
		10, 5, 10, 5, 10, 10, 10, 5, 10, byte(12), byte(36), // hflex1
		10, 0, 10, 5, 10, 0, 10, 0, 10, -5, 10, byte(12), byte(37), // flex1
		byte(14),
	)
	// Glyph 3 ('acute'): small box
	csAcute := t2Ops(0, 0, byte(21), 40, byte(6), 20, byte(7), -40, byte(6), byte(14))
	// Glyph 4 ('Aacute'): deprecated Type 2 4-arg seac endchar: adx ady bchar(65='A') achar(194='acute')
	csAacute := t2Ops(50, 200, 65, 194, byte(14))

	buildSyntheticCFF := func(encFormat byte, charsetKind int) []byte {
		csIdx := buildCFFIndex([][]byte{csNotdef, csA, csB, csAcute, csAacute})
		strIdx := buildCFFIndex([][]byte{[]byte("CustomGlyph")})
		gsubrIdx := buildCFFIndex(nil)
		nameIdx := buildCFFIndex([][]byte{[]byte("SynthCFF")})

		// Charset data (custom format 0 listing SIDs for A=34, B=35, acute=125, Aacute=171).
		charsetBytes := []byte{0, 0, 34, 0, 35, 0, 125, 0, 171}
		var encBytes []byte
		switch encFormat {
		case 0: // format 0 + supplemental (0x80)
			encBytes = []byte{0x80, 2, 65, 66, 1, 193, 0, 171}
		case 1: // format 1 + supplemental (0x81)
			encBytes = []byte{0x81, 1, 65, 1, 1, 193, 0, 171}
		}

		// Two-pass layout to compute exact offsets in Top DICT.
		makeTop := func(csOff, charsetOff, encOff int) []byte {
			var td []byte
			// FontMatrix (12 7): 0.001 0 0 0.001 0 0
			td = append(td, 30, 0x0A, 0x00, 0x1F, 139, 139, 30, 0x0A, 0x00, 0x1F, 139, 139, 12, 7)
			td = append(td, cffLongInt(csOff)...)
			td = append(td, byte(cffOpCharStrings))
			td = append(td, cffLongInt(charsetOff)...)
			td = append(td, byte(cffOpCharset))
			td = append(td, cffLongInt(encOff)...)
			td = append(td, byte(cffOpEncoding))
			return td
		}
		hdr := []byte{1, 0, 4, 1}
		dummyTop := buildCFFIndex([][]byte{makeTop(0, 0, 0)})
		baseOff := len(hdr) + len(nameIdx) + len(dummyTop) + len(strIdx) + len(gsubrIdx)
		csOff := baseOff
		nextOff := csOff + len(csIdx)
		charsetOff := charsetKind
		if charsetKind > 2 {
			charsetOff = nextOff
			nextOff += len(charsetBytes)
		}
		encOff := int(encFormat)
		if len(encBytes) > 0 {
			encOff = nextOff
		}
		topIdx := buildCFFIndex([][]byte{makeTop(csOff, charsetOff, encOff)})

		var buf bytes.Buffer
		buf.Write(hdr)
		buf.Write(nameIdx)
		buf.Write(topIdx)
		buf.Write(strIdx)
		buf.Write(gsubrIdx)
		buf.Write(csIdx)
		if charsetKind > 2 {
			buf.Write(charsetBytes)
		}
		buf.Write(encBytes)
		return buf.Bytes()
	}

	// Custom charset + format 0 encoding + supplemental.
	cff0, err := parseCFFOutlines(buildSyntheticCFF(0, 99))
	if err != nil {
		t.Fatalf("format 0 CFF parse failed: %v", err)
	}
	if cff0.encoding[65] != 1 || cff0.encoding[66] != 2 || cff0.encoding[193] != 4 {
		t.Errorf("format 0 encoding = (%d,%d,%d), want (1,2,4)", cff0.encoding[65], cff0.encoding[66], cff0.encoding[193])
	}
	for gid := uint16(1); gid <= 4; gid++ {
		out := cff0.outline(gid)
		if out == nil || len(out.contours) == 0 {
			t.Errorf("gid %d produced empty outline", gid)
		}
	}

	// Custom charset + format 1 encoding + supplemental.
	cff1, err := parseCFFOutlines(buildSyntheticCFF(1, 99))
	if err != nil {
		t.Fatalf("format 1 CFF parse failed: %v", err)
	}
	if cff1.encoding[65] != 1 || cff1.encoding[66] != 2 || cff1.encoding[193] != 4 {
		t.Errorf("format 1 encoding = (%d,%d,%d), want (1,2,4)", cff1.encoding[65], cff1.encoding[66], cff1.encoding[193])
	}

	// Predefined charsets (0=ISOAdobe, 1=Expert, 2=ExpertSubset) + ExpertEncoding (1).
	for _, ck := range []int{0, 1, 2} {
		if _, err := parseCFFOutlines(buildSyntheticCFF(2, ck)); err != nil {
			t.Errorf("predefined charset %d failed: %v", ck, err)
		}
	}

	// FDSelect format 0 & format 3.
	fd0 := parseFDSelect([]byte{0, 0, 1, 2}, 0, 3)
	if len(fd0) != 3 || fd0[2] != 2 {
		t.Errorf("FDSelect format 0 = %v", fd0)
	}
	fd3 := parseFDSelect([]byte{3, 0, 1, 0, 0, 2, 0, 3}, 0, 3)
	if len(fd3) != 3 || fd3[0] != 2 || fd3[2] != 2 {
		t.Errorf("FDSelect format 3 = %v", fd3)
	}

	// charsetLength formats 0, 1, 2.
	if n, err := charsetLength([]byte{0, 0, 1, 0, 2}, 0, 3); err != nil || n != 5 {
		t.Errorf("charsetLength fmt0 = (%d, %v)", n, err)
	}
	if n, err := charsetLength([]byte{1, 0, 1, 1}, 0, 3); err != nil || n != 4 {
		t.Errorf("charsetLength fmt1 = (%d, %v)", n, err)
	}
	if n, err := charsetLength([]byte{2, 0, 1, 0, 1}, 0, 3); err != nil || n != 5 {
		t.Errorf("charsetLength fmt2 = (%d, %v)", n, err)
	}
}

// TestType1ExtraOperators covers sbw, rrcurveto, hvcurveto, vhcurveto,
// rlineto, hmoveto, vmoveto, div, OtherSubr 3 hint replacement, large/neg
// numbers, and lenIV = -1 unencrypted charstrings.
func TestType1ExtraOperators(t *testing.T) {
	cs := t1Ops(
		10, 20, 600, 0, byte(12), byte(7), // sbw
		500, 2, byte(12), byte(12), // div -> 250
		byte(22),      // hmoveto (250)
		-200, byte(4), // vmoveto (-200)
		100, 50, byte(5), // rlineto
		20, 0, 20, 20, 0, 20, byte(8), // rrcurveto
		20, 20, 20, 20, byte(30), // vhcurveto
		20, 20, 20, 20, byte(31), // hvcurveto
		1500, byte(6), // 4-byte 255 number + hlineto
		-500, byte(6), // 2-byte negative + hlineto
		500, byte(6), // 2-byte positive + hlineto
		0, 1, 3, byte(12), byte(16), byte(12), byte(17), byte(10), // OtherSubr 3 hint replacement -> pop -> callsubr 0
		byte(9),  // closepath
		byte(14), // endchar
	)
	subr0 := t1Ops(byte(11)) // return
	t1 := &type1Outlines{
		fontMatrix:  matrix{0.001, 0, 0, 0.001, 0, 0},
		subrs:       [][]byte{subr0},
		charstrings: [][]byte{cs},
		nameToGID:   map[string]uint16{"X": 0},
	}
	out := t1.outline(0)
	if out == nil || len(out.contours) == 0 {
		t.Fatal("Type 1 extra operators produced empty outline")
	}

	// lenIV = -1 (unencrypted charstrings) and StandardEncoding header.
	hdr, bin, trl, _, _ := buildSyntheticType1(-1, false)
	parsed, err := parseType1Outlines(append(append(append([]byte(nil), hdr...), bin...), trl...), len(hdr), len(bin))
	if err != nil {
		t.Fatalf("lenIV=-1 StandardEncoding failed: %v", err)
	}
	if parsed.encoding[65] != "A" {
		t.Errorf("StandardEncoding[65] = %q, want A", parsed.encoding[65])
	}
	if parsed.outline(parsed.nameToGID["A"]) == nil {
		t.Error("lenIV=-1 glyph A outline is nil")
	}
}

// TestSignatureVerifyExtraVariants covers RSA-PSS, v3 SubjectKeyIdentifier
// SID, adbe.pkcs7.sha1 encapsulated digest, SHA-1/SHA-384/SHA-512 digests,
// and DocMDP certifying signature metadata.
func TestSignatureVerifyExtraVariants(t *testing.T) {
	// 1. RSA-PSS with SHA-256 + v3 SubjectKeyIdentifier SID.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ski := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "PSS SKI Signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		SubjectKeyId: ski,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &rsaKey.PublicKey, rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)

	// Build raw data with a hex gap.
	fileBytes := []byte("PREFIX_CONTENT<0000>SUFFIX_CONTENT")
	br := []int{0, 14, 20, 14}
	h256 := sha256.New()
	h256.Write(fileBytes[:14])
	h256.Write(fileBytes[20:])
	fileDigest := h256.Sum(nil)

	signedForm, carriedForm, err := buildSignedAttributes(fileDigest, time.Now(), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	attrSum := sha256.Sum256(signedForm)
	pssSig, err := rsa.SignPSS(rand.Reader, rsaKey, crypto.SHA256, attrSum[:], &rsa.PSSOptions{
		SaltLength: 32,
		Hash:       crypto.SHA256,
	})
	if err != nil {
		t.Fatal(err)
	}
	pssParamsBytes, err := asn1.Marshal(rsassaPSSParams{
		HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
		SaltLength:    32,
	})
	if err != nil {
		t.Fatal(err)
	}
	sd := signedData{
		Version: 3,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{
			{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
		},
		EncapContentInfo: encapContentInfo{EContentType: oidData},
		Certificates: asn1.RawValue{
			FullBytes: append(derHeader(0xA0, len(cert.Raw)), cert.Raw...),
		},
		SignerInfos: []signerInfo{{
			Version:         3,
			SID:             asn1.RawValue{FullBytes: append(derHeader(0x80, len(ski)), ski...)},
			DigestAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
			SignedAttrs:     asn1.RawValue{FullBytes: carriedForm},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{
				Algorithm:  oidRSASSAPSS,
				Parameters: asn1.RawValue{FullBytes: pssParamsBytes},
			},
			Signature: pssSig,
		}},
	}
	sdBytes, err := asn1.Marshal(sd)
	if err != nil {
		t.Fatal(err)
	}
	cmsBlob, err := asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
	})
	if err != nil {
		t.Fatal(err)
	}

	s := Signature{r: &Reader{data: fileBytes}, blob: cmsBlob, ByteRange: br}
	if err := s.Verify(); err != nil {
		t.Fatalf("RSA-PSS + v3 SKI Verify() failed: %v", err)
	}
	if c := signerCertificate(cmsBlob); c == nil || c.Subject.CommonName != "PSS SKI Signer" {
		t.Errorf("signerCertificate(v3 SKI) = %v", c)
	}

	// 2. adbe.pkcs7.sha1 (no SignedAttrs, SHA-1 digest in EncapContentInfo.EContent).
	ecKey, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	ecTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(99),
		Subject:      pkix.Name{CommonName: "SHA1 Encap Signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	ecDer, _ := x509.CreateCertificate(rand.Reader, ecTmpl, ecTmpl, &ecKey.PublicKey, ecKey)
	ecCert, _ := x509.ParseCertificate(ecDer)

	h1 := sha1.New()
	h1.Write(fileBytes[:14])
	h1.Write(fileBytes[20:])
	sha1Digest := h1.Sum(nil)
	encapHash := sha1.Sum(sha1Digest)
	ecSig, err := ecdsa.SignASN1(rand.Reader, ecKey, encapHash[:])
	if err != nil {
		t.Fatal(err)
	}
	octets, _ := asn1.Marshal(sha1Digest)
	sidBytes, _ := asn1.Marshal(issuerAndSerial{
		Issuer:       asn1.RawValue{FullBytes: ecCert.RawIssuer},
		SerialNumber: ecCert.SerialNumber,
	})
	sd1 := signedData{
		Version:          1,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{{Algorithm: oidSHA1, Parameters: asn1.NullRawValue}},
		EncapContentInfo: encapContentInfo{
			EContentType: oidData,
			EContent:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: octets},
		},
		Certificates: asn1.RawValue{FullBytes: append(derHeader(0xA0, len(ecCert.Raw)), ecCert.Raw...)},
		SignerInfos: []signerInfo{{
			Version:            1,
			SID:                asn1.RawValue{FullBytes: sidBytes},
			DigestAlgorithm:    pkix.AlgorithmIdentifier{Algorithm: oidSHA1, Parameters: asn1.NullRawValue},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA1},
			Signature:          ecSig,
		}},
	}
	sd1Bytes, _ := asn1.Marshal(sd1)
	blob1, _ := asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sd1Bytes)), sd1Bytes...)},
	})
	s1 := Signature{r: &Reader{data: fileBytes}, blob: blob1, ByteRange: br, subFilter: "adbe.pkcs7.sha1"}
	if err := s1.Verify(); err != nil {
		t.Fatalf("adbe.pkcs7.sha1 Verify() failed: %v", err)
	}

	// 3. Direct SHA-384 and SHA-512 helper checks + error cases.
	for _, oid := range []asn1.ObjectIdentifier{oidSHA1, oidSHA256, oidSHA384, oidSHA512} {
		if _, _, err := cmsDigestHash(oid); err != nil {
			t.Errorf("cmsDigestHash(%v) failed: %v", oid, err)
		}
	}
	if _, _, err := cmsDigestHash(asn1.ObjectIdentifier{1, 2, 3}); err == nil {
		t.Error("cmsDigestHash accepted unknown OID")
	}
	if sigAlgHash(oidSHA384WithRSA) != crypto.SHA384 || sigAlgHash(oidSHA512WithRSA) != crypto.SHA512 ||
		sigAlgHash(oidECDSAWithSHA384) != crypto.SHA384 || sigAlgHash(oidECDSAWithSHA512) != crypto.SHA512 {
		t.Error("sigAlgHash mismatch for SHA384/SHA512")
	}
	// Mismatched hash algorithm between DigestAlgorithm and SignatureAlgorithm.
	sum384 := sha512.Sum384([]byte("x"))
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidSHA256WithRSA}, crypto.SHA384, sum384[:], nil, nil); err == nil {
		t.Error("verifyCMSSignature accepted mismatched RSA hash")
	}
	if err := verifyCMSSignature(&ecKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidRSA}, crypto.SHA256, fileDigest, nil, nil); err == nil {
		t.Error("verifyCMSSignature accepted EC key with RSA OID")
	}
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256}, crypto.SHA256, fileDigest, nil, nil); err == nil {
		t.Error("verifyCMSSignature accepted RSA key with ECDSA OID")
	}
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidEd25519}, crypto.SHA512, nil, nil, nil); err == nil {
		t.Error("verifyCMSSignature accepted RSA key with Ed25519 OID")
	}
	if err := (Signature{}).Verify(); err == nil {
		t.Error("unbound Signature.Verify() succeeded")
	}
}
