package gopdf

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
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
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"math/big"
	"strings"
	"testing"
	"time"
)

func makeAuditRSACert(t *testing.T, cn string, ski []byte) (*x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1001),
		Subject:               pkix.Name{CommonName: cn},
		SubjectKeyId:          ski,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func makeAuditECDSACert(t *testing.T, curve elliptic.Curve, cn string, ski []byte) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2002),
		Subject:               pkix.Name{CommonName: cn},
		SubjectKeyId:          ski,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyAgreement | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// replaceSameLen replaces the first occurrence of old with repl padded with spaces
// to the exact same byte length so all PDF cross-reference offsets stay valid.
func replaceSameLen(t *testing.T, src, old, repl []byte) []byte {
	t.Helper()
	idx := bytes.Index(src, old)
	if idx < 0 {
		t.Fatalf("marker %q not found in PDF", string(old))
	}
	if len(repl) > len(old) {
		t.Fatalf("replacement %q (%d) longer than target %q (%d)", string(repl), len(repl), string(old), len(old))
	}
	out := append([]byte(nil), src...)
	copy(out[idx:], repl)
	for i := len(repl); i < len(old); i++ {
		out[idx+i] = ' '
	}
	return out
}

// extractPermsToken locates "/Perms <32 hex chars>" inside a serialized PDF.
func extractPermsToken(t *testing.T, pdf []byte) []byte {
	t.Helper()
	prefix := []byte("/Perms <")
	idx := bytes.Index(pdf, prefix)
	if idx < 0 {
		t.Fatal("missing /Perms hex string")
	}
	end := bytes.IndexByte(pdf[idx+len(prefix):], '>')
	if end < 0 {
		t.Fatal("unterminated /Perms hex string")
	}
	return pdf[idx : idx+len(prefix)+end+1]
}

// TestAuditW11BPermsStrippingAndValidation verifies Finding [12]:
// missing, truncated, overlong, or non-string /Perms must fail with ErrPermsTampered,
// verifyV5Perms validates bytes 4..7 == 0xFFFFFFFF and 32-byte key, and authenticateV5
// requires 32-byte unwrapped file keys.
func TestAuditW11BPermsStrippingAndValidation(t *testing.T) {
	for _, method := range []EncryptionMethod{AES256, AES256GCM} {
		t.Run(fmt.Sprintf("method_%d", method), func(t *testing.T) {
			doc := New()
			doc.AddPage().Text(72, 72, "Perms integrity secret")
			doc.Encrypt("user", "owner", AllowPrint, method)
			doc.EnableEncryptionMAC(MACSHA256)
			raw := docBytes(t, doc)

			// Baseline: valid open + MAC verification.
			r0, err := NewReaderPassword(raw, "user")
			if err != nil {
				t.Fatalf("baseline open: %v", err)
			}
			if !r0.PermissionsVerified() || !r0.MACRequired() {
				t.Fatalf("PermissionsVerified=%v MACRequired=%v, want true/true", r0.PermissionsVerified(), r0.MACRequired())
			}
			if err := r0.VerifyMAC(); err != nil {
				t.Fatalf("baseline VerifyMAC: %v", err)
			}

			permsTok := extractPermsToken(t, raw)

			// 1. Strip /Perms completely (and simulate MAC downgrade by renaming /KDFSalt & /AuthCode).
			stripped := replaceSameLen(t, raw, permsTok, []byte(""))
			stripped = bytes.ReplaceAll(stripped, []byte("/KDFSalt"), []byte("/KDFXalt"))
			stripped = bytes.ReplaceAll(stripped, []byte("/AuthCode"), []byte("/AuthXode"))
			if _, err := NewReaderPassword(stripped, "user"); !errors.Is(err, ErrPermsTampered) {
				t.Errorf("stripped /Perms err = %v, want ErrPermsTampered", err)
			}

			// 2. Empty /Perms <>
			emptyPerms := replaceSameLen(t, raw, permsTok, []byte("/Perms <>"))
			if _, err := NewReaderPassword(emptyPerms, "user"); !errors.Is(err, ErrPermsTampered) {
				t.Errorf("empty /Perms err = %v, want ErrPermsTampered", err)
			}

			// 3. Truncated 8-byte /Perms
			shortPerms := replaceSameLen(t, raw, permsTok, []byte("/Perms <0011223344556677>"))
			if _, err := NewReaderPassword(shortPerms, "user"); !errors.Is(err, ErrPermsTampered) {
				t.Errorf("truncated /Perms err = %v, want ErrPermsTampered", err)
			}

			// 4. Non-string /Perms
			nonStrPerms := replaceSameLen(t, raw, permsTok, []byte("/Perms 12345"))
			if _, err := NewReaderPassword(nonStrPerms, "user"); !errors.Is(err, ErrPermsTampered) {
				t.Errorf("non-string /Perms err = %v, want ErrPermsTampered", err)
			}

			// 5. Overlong 17-byte /Perms directly via Reader.newStdCrypt
			encCopy := cloneDict(r0.resolve(r0.trailer["Encrypt"]).(Dict))
			origPerms := encCopy["Perms"].(String)
			encCopy["Perms"] = String(append([]byte(origPerms), 0x00))
			if _, err := r0.newStdCrypt(encCopy, "user"); !errors.Is(err, ErrPermsTampered) {
				t.Errorf("17-byte /Perms err = %v, want ErrPermsTampered", err)
			}

			// 6. R=5 without /Perms must also fail with ErrPermsTampered.
			r5Enc := cloneDict(r0.resolve(r0.trailer["Encrypt"]).(Dict))
			r5Enc["R"] = int64(5)
			delete(r5Enc, "Perms")
			// Recompute R=5 /U and /UE with single SHA-256 so authenticateV5 succeeds and /Perms check triggers.
			uSalt := make([]byte, 16)
			uVal, uKey := uSalt[:8], uSalt[8:]
			u5 := append(append(hash2B([]byte("user"), uVal, nil, 5), uVal...), uKey...)
			ue5, err := aesNoPadEncrypt(hash2B([]byte("user"), uKey, nil, 5), make([]byte, 16), r0.crypt.key)
			if err != nil {
				t.Fatal(err)
			}
			r5Enc["U"] = String(u5)
			r5Enc["UE"] = String(ue5)
			if _, err := r0.newStdCrypt(r5Enc, "user"); !errors.Is(err, ErrPermsTampered) {
				t.Errorf("R=5 missing /Perms err = %v, want ErrPermsTampered", err)
			}

			// 7. Downgrading /R to 4 on a /V 5+ dictionary must be rejected.
			badRevEnc := cloneDict(r0.resolve(r0.trailer["Encrypt"]).(Dict))
			badRevEnc["R"] = int64(4)
			if _, err := r0.newStdCrypt(badRevEnc, "user"); err == nil {
				t.Error("V>=5 with R=4 unexpectedly succeeded")
			}
		})
	}

	// Direct unit checks on verifyV5Perms and authenticateV5.
	fileKey := bytes.Repeat([]byte{0x42}, 32)
	p := permissionBits(AllowAll)
	makePerms := func(b4, b5, b6, b7 byte) []byte {
		blk := make([]byte, 16)
		binary.LittleEndian.PutUint32(blk[0:4], uint32(p))
		copy(blk[4:], []byte{b4, b5, b6, b7, 'T', 'a', 'd', 'b', 1, 2, 3, 4})
		ci, _ := aes.NewCipher(fileKey)
		out := make([]byte, 16)
		ci.Encrypt(out, blk)
		return out
	}
	if err := verifyV5Perms(fileKey, makePerms(0xFF, 0xFF, 0xFF, 0xFF), p, true); err != nil {
		t.Fatalf("valid verifyV5Perms failed: %v", err)
	}
	if err := verifyV5Perms(fileKey, makePerms(0xFF, 0xFE, 0xFF, 0xFF), p, true); !errors.Is(err, ErrPermsTampered) {
		t.Errorf("verifyV5Perms with bad dec[4:8] = %v, want ErrPermsTampered", err)
	}
	if err := verifyV5Perms(fileKey[:16], makePerms(0xFF, 0xFF, 0xFF, 0xFF), p, true); !errors.Is(err, ErrPermsTampered) {
		t.Errorf("verifyV5Perms with 16-byte key = %v, want ErrPermsTampered", err)
	}

	// authenticateV5 must reject 16-byte /UE and /OE unwrapped keys.
	uVal, uKey := []byte("12345678"), []byte("87654321")
	u := append(append(hash2B([]byte("pw"), uVal, nil, 6), uVal...), uKey...)
	ue16, _ := aesNoPadEncrypt(hash2B([]byte("pw"), uKey, nil, 6), make([]byte, 16), make([]byte, 16))
	if _, err := authenticateV5([]byte("pw"), nil, u, nil, ue16, 6); err == nil {
		t.Error("authenticateV5 accepted 16-byte /UE key")
	}
	oVal, oKey := []byte("abcdefgh"), []byte("hgfedcba")
	o := append(append(hash2B([]byte("own"), oVal, u, 6), oVal...), oKey...)
	oe16, _ := aesNoPadEncrypt(hash2B([]byte("own"), oKey, u, 6), make([]byte, 16), make([]byte, 16))
	if _, err := authenticateV5([]byte("own"), o, u, oe16, nil, 6); err == nil {
		t.Error("authenticateV5 accepted 16-byte /OE key")
	}
}

// TestAuditW11BPubKeyMACDowngradeProtection verifies Finding [13]:
// public-key V=5/V=6 encryption with EnableEncryptionMAC clears bit 13 inside
// every recipient's encrypted 24-byte CMS payload, and stripping both /AuthCode
// and /KDFSalt (or downgrading /V) still leaves MACRequired()==true and causes
// VerifyMAC() to return ErrMACTampered.
func TestAuditW11BPubKeyMACDowngradeProtection(t *testing.T) {
	rsaCert, rsaKey := makeAuditRSACert(t, "RSA MAC Recip", []byte{1, 2, 3, 4})
	ecCert, ecKey := makeAuditECDSACert(t, elliptic.P256(), "EC MAC Recip", []byte{5, 6, 7, 8})

	cases := []struct {
		name   string
		cert   *x509.Certificate
		key    crypto.PrivateKey
		method EncryptionMethod
		oaep   bool
	}{
		{"RSA_PKCS1_AES256", rsaCert, rsaKey, AES256, false},
		{"RSA_OAEP_AES256", rsaCert, rsaKey, AES256, true},
		{"RSA_PKCS1_AES256GCM", rsaCert, rsaKey, AES256GCM, false},
		{"ECDH_P256_AES256", ecCert, ecKey, AES256, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			doc.AddPage().Text(72, 72, "PubKey MAC Downgrade Test")
			doc.EnableEncryptionMAC(MACSHA256)
			if tc.oaep {
				doc.EncryptPublicKeyOAEP([]Recipient{{Certificate: tc.cert, Permissions: AllowAll}}, tc.method)
			} else {
				doc.EncryptPublicKey([]Recipient{{Certificate: tc.cert, Permissions: AllowAll}}, tc.method)
			}
			raw := docBytes(t, doc)

			// Inspect decrypted CMS recipient payload[20:24] directly to verify bit 13 == 0.
			r0, err := NewReaderPublicKeyWithKey(raw, tc.cert, tc.key)
			if err != nil {
				t.Fatalf("open valid PubKey MAC PDF: %v", err)
			}
			if err := r0.VerifyMAC(); err != nil {
				t.Fatalf("valid PubKey VerifyMAC: %v", err)
			}
			if !r0.crypt.hasRecipPerms || (r0.crypt.recipPerms&(1<<12)) != 0 {
				t.Fatalf("recipPerms = 0x%08x (has=%v), want bit 13 cleared", r0.crypt.recipPerms, r0.crypt.hasRecipPerms)
			}

			// Downgrade attack: strip BOTH /AuthCode AND /KDFSalt (without private key).
			stripped := bytes.ReplaceAll(raw, []byte("/AuthCode"), []byte("/AuthXode"))
			stripped = bytes.ReplaceAll(stripped, []byte("/KDFSalt"), []byte("/KDFXalt"))
			rStrip, err := NewReaderPublicKeyWithKey(stripped, tc.cert, tc.key)
			if err != nil {
				t.Fatalf("open stripped PubKey PDF: %v", err)
			}
			if !rStrip.MACRequired() {
				t.Error("stripped /AuthCode+/KDFSalt PubKey PDF: MACRequired() = false, want true")
			}
			if err := rStrip.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
				t.Errorf("stripped /AuthCode+/KDFSalt VerifyMAC = %v, want ErrMACTampered", err)
			}

			// Even if attacker also downgrades /V 5 or /V 6 -> /V 4:
			vDowngraded := bytes.Replace(stripped, []byte("/V 5"), []byte("/V 4"), 1)
			vDowngraded = bytes.Replace(vDowngraded, []byte("/V 6"), []byte("/V 4"), 1)
			if rVD, err := NewReaderPublicKeyWithKey(vDowngraded, tc.cert, tc.key); err == nil {
				if !rVD.MACRequired() {
					t.Error("V-downgraded PubKey PDF: MACRequired() = false, want true")
				}
				if err := rVD.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
					t.Errorf("V-downgraded VerifyMAC = %v, want ErrMACTampered", err)
				}
			}
		})
	}

	// Control: without EnableEncryptionMAC, bit 13 stays 1 and MACRequired() == false.
	noMacDoc := New()
	noMacDoc.AddPage().Text(72, 72, "No MAC")
	noMacDoc.EncryptPublicKey([]Recipient{{Certificate: rsaCert, Permissions: AllowAll}}, AES256)
	rNoMac, err := NewReaderPublicKey(docBytes(t, noMacDoc), rsaCert, rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	if rNoMac.MACRequired() {
		t.Error("non-MAC PubKey PDF reported MACRequired() == true")
	}
	if (rNoMac.crypt.recipPerms & (1 << 12)) == 0 {
		t.Error("non-MAC PubKey PDF cleared bit 13")
	}

	// Truncated 20-byte CMS payload on V=5 must be rejected.
	env20, err := buildCMSEnvelopedData(rsaCert, bytes.Repeat([]byte{0xAB}, 20), true)
	if err != nil {
		t.Fatal(err)
	}
	fakeR := &Reader{pubCert: rsaCert, pubKeyDec: rsaKey}
	fakeEnc := Dict{
		"Filter": Name("Adobe.PubSec"),
		"V":      int64(5),
		"StmF":   Name("DefaultCryptFilter"),
		"StrF":   Name("DefaultCryptFilter"),
		"CF": Dict{
			"DefaultCryptFilter": Dict{
				"CFM":        Name("AESV3"),
				"Recipients": Array{String(env20)},
			},
		},
	}
	if _, err := fakeR.newPubKeyCrypt(fakeEnc); !errors.Is(err, ErrCertificateRequired) {
		t.Errorf("V=5 20-byte recipient payload err = %v, want ErrCertificateRequired", err)
	}
}

// TestAuditW11BR6LongPasswordSASLprep verifies Finding [14]:
// R=6/R=7 passwords longer than 127 raw UTF-8 bytes whose SASLprep/NFKC form
// shrinks must NOT be truncated before SASLprep on read.
func TestAuditW11BR6LongPasswordSASLprep(t *testing.T) {
	cases := []struct {
		name    string
		writePw string
		equivPw string
		ownerPw string
		ownerEq string
		encMeth EncryptionMethod
	}{
		{
			name:    "NFD_e_acute_AES256",
			writePw: strings.Repeat("e\u0301", 45), // 135 raw bytes -> 90 normalized
			equivPw: strings.Repeat("\u00e9", 45),
			ownerPw: strings.Repeat("\uFF21", 43), // 129 raw bytes -> 43 normalized
			ownerEq: strings.Repeat("A", 43),
			encMeth: AES256,
		},
		{
			name:    "Fullwidth_AES256GCM",
			writePw: strings.Repeat("\uFF21", 43), // 129 raw bytes -> 43 normalized
			equivPw: strings.Repeat("A", 43),
			ownerPw: strings.Repeat("a\u00AD", 65), // 195 raw bytes -> 65 normalized
			ownerEq: strings.Repeat("a", 65),
			encMeth: AES256GCM,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			doc.AddPage().Text(72, 72, "Long SASLprep password payload")
			doc.Encrypt(tc.writePw, tc.ownerPw, AllowAll, tc.encMeth)
			raw := docBytes(t, doc)

			for _, pw := range []string{tc.writePw, tc.equivPw, tc.ownerPw, tc.ownerEq} {
				r, err := NewReaderPassword(raw, pw)
				if err != nil {
					t.Fatalf("NewReaderPassword failed for len=%d: %v", len(pw), err)
				}
				txt, err := r.PageText(0)
				if err != nil || !strings.Contains(txt, "Long SASLprep password payload") {
					t.Errorf("PageText = %q (err=%v)", txt, err)
				}
				rs, err := NewReaderFromPassword(bytes.NewReader(raw), int64(len(raw)), pw)
				if err != nil {
					t.Fatalf("NewReaderFromPassword failed for len=%d: %v", len(pw), err)
				}
				if stxt, err := rs.PageText(0); err != nil || !strings.Contains(stxt, "Long SASLprep password payload") {
					t.Errorf("streaming PageText = %q (err=%v)", stxt, err)
				}
			}

			if _, err := NewReaderPassword(raw, tc.writePw+"x"); !errors.Is(err, ErrPasswordRequired) {
				t.Errorf("wrong long password err = %v, want ErrPasswordRequired", err)
			}
		})
	}
}

// TestAuditW11BISOTS32003NormativeAndLegacyAESGCM verifies Finding [15]:
// writing AES256GCM emits normative /V 6 /R 7 /CFM /AESV4 (Standard) and
// /V 6 /CFM /AESV4 (PubKey), while reading accepts BOTH normative /V 6 /R 7 /AESV4
// and legacy /V 5 /R 6 /AESGCM, and rejects unknown /CFM names.
func TestAuditW11BISOTS32003NormativeAndLegacyAESGCM(t *testing.T) {
	// 1. Standard handler: write normative, read normative + legacy, reject unknown CFM.
	doc := New()
	doc.AddPage().Text(72, 72, "ISO/TS 32003 Normative GCM")
	doc.Encrypt("user", "owner", AllowAll, AES256GCM)
	raw := docBytes(t, doc)

	rNorm, err := NewReaderPassword(raw, "user")
	if err != nil {
		t.Fatalf("open normative AESV4: %v", err)
	}
	enc := rNorm.resolve(rNorm.trailer["Encrypt"]).(Dict)
	v, _ := toInt(enc["V"])
	rev, _ := toInt(enc["R"])
	cf := rNorm.resolve(enc["CF"]).(Dict)
	stdCF := rNorm.resolve(cf["StdCF"]).(Dict)
	cfm, _ := stdCF["CFM"].(Name)
	if v != 6 || rev != 7 || cfm != "AESV4" {
		t.Fatalf("Standard AES256GCM emitted V=%d R=%d CFM=/%s, want V=6 R=7 CFM=/AESV4", v, rev, cfm)
	}
	if txt, err := rNorm.PageText(0); err != nil || !strings.Contains(txt, "ISO/TS 32003 Normative GCM") {
		t.Fatalf("normative PageText = %q (err=%v)", txt, err)
	}

	// Legacy read compatibility: /V 5 /R 6 /CFM /AESGCM
	legacy := bytes.Replace(raw, []byte("/V 6"), []byte("/V 5"), 1)
	legacy = bytes.Replace(legacy, []byte("/R 7"), []byte("/R 6"), 1)
	legacy = bytes.Replace(legacy, []byte("/AESV4"), []byte("/AESGCM"), 1)
	// Adjust xref offsets? Replace same-length: "/AESV4 " -> "/AESGCM" if space follows.
	legacySameLen := replaceSameLen(t, raw, []byte("/V 6"), []byte("/V 5"))
	legacySameLen = replaceSameLen(t, legacySameLen, []byte("/R 7"), []byte("/R 6"))
	legacySameLen = replaceSameLen(t, legacySameLen, []byte("/AESV4 "), []byte("/AESGCM"))
	_ = legacy
	rLeg, err := NewReaderPassword(legacySameLen, "user")
	if err != nil {
		t.Fatalf("open legacy /V 5 /R 6 /AESGCM: %v", err)
	}
	if txt, err := rLeg.PageText(0); err != nil || !strings.Contains(txt, "ISO/TS 32003 Normative GCM") {
		t.Fatalf("legacy PageText = %q (err=%v)", txt, err)
	}

	// Unknown /CFM must return an error rather than falling back to cryptNone.
	badCFM := replaceSameLen(t, raw, []byte("/AESV4"), []byte("/AESV9"))
	if _, err := NewReaderPassword(badCFM, "user"); err == nil {
		t.Error("Standard unknown /CFM /AESV9 succeeded, want error")
	}

	// 2. Public-key handler: write normative /V 6 /CFM /AESV4, read legacy /V 5 /AESGCM, reject unknown CFM.
	rsaCert, rsaKey := makeAuditRSACert(t, "PubKey GCM", []byte{9, 9, 9})
	pkDoc := New()
	pkDoc.AddPage().Text(72, 72, "PubKey ISO/TS 32003 GCM")
	pkDoc.EncryptPublicKey([]Recipient{{Certificate: rsaCert, Permissions: AllowAll}}, AES256GCM)
	pkRaw := docBytes(t, pkDoc)

	rPK, err := NewReaderPublicKey(pkRaw, rsaCert, rsaKey)
	if err != nil {
		t.Fatalf("open normative PubKey AESV4: %v", err)
	}
	pkEnc := rPK.resolve(rPK.trailer["Encrypt"]).(Dict)
	pkV, _ := toInt(pkEnc["V"])
	pkCF := rPK.resolve(pkEnc["CF"]).(Dict)
	pkDCF := rPK.resolve(pkCF["DefaultCryptFilter"]).(Dict)
	pkCFM, _ := pkDCF["CFM"].(Name)
	if pkV != 6 || pkCFM != "AESV4" {
		t.Fatalf("PubKey AES256GCM emitted V=%d CFM=/%s, want V=6 CFM=/AESV4", pkV, pkCFM)
	}

	pkLegacy := replaceSameLen(t, pkRaw, []byte("/V 6"), []byte("/V 5"))
	pkLegacy = replaceSameLen(t, pkLegacy, []byte("/AESV4 "), []byte("/AESGCM"))
	rPKLeg, err := NewReaderPublicKey(pkLegacy, rsaCert, rsaKey)
	if err != nil {
		t.Fatalf("open legacy PubKey /V 5 /AESGCM: %v", err)
	}
	if txt, err := rPKLeg.PageText(0); err != nil || !strings.Contains(txt, "PubKey ISO/TS 32003 GCM") {
		t.Fatalf("legacy PubKey PageText = %q (err=%v)", txt, err)
	}

	pkBadCFM := replaceSameLen(t, pkRaw, []byte("/AESV4"), []byte("/AESV9"))
	if _, err := NewReaderPublicKey(pkBadCFM, rsaCert, rsaKey); err == nil {
		t.Error("PubKey unknown /CFM /AESV9 succeeded, want error")
	}
}

// TestAuditW11BPubKeyCryptFilterDefaultsAndStrF verifies Finding [17]:
// omitted /StmF and /StrF default to /Identity (not /DefaultCryptFilter),
// distinct /StmF and /StrF filters are honored independently, and /Recipients
// is found via StmF, StrF, EFF, or DefaultCryptFilter.
func TestAuditW11BPubKeyCryptFilterDefaultsAndStrF(t *testing.T) {
	rsaCert, rsaKey := makeAuditRSACert(t, "EFF Default Recip", []byte{4, 5, 6})

	// 1. Omitted /StmF and /StrF on /EFF-only public-key PDF must default to /Identity.
	for _, method := range []EncryptionMethod{AES128, AES256, AES256GCM} {
		t.Run(fmt.Sprintf("OmittedDefaults_%d", method), func(t *testing.T) {
			doc := New()
			doc.SetInfo(Info{Title: "Plain Cover Title", Author: "Plain Author"})
			doc.AddPage().Text(72, 72, "Unencrypted Cover Page")
			if err := doc.Attach("secret.txt", []byte("encrypted-attachment-body")); err != nil {
				t.Fatal(err)
			}
			doc.EncryptPublicKeyEmbeddedFilesOnly([]Recipient{{Certificate: rsaCert, Permissions: AllowAll}}, method)
			raw := docBytes(t, doc)

			// Strip explicit /StmF /Identity and /StrF /Identity so ISO 32000 Table 20 defaults apply.
			omitted := replaceSameLen(t, raw, []byte("/StmF /Identity"), []byte(""))
			omitted = replaceSameLen(t, omitted, []byte("/StrF /Identity"), []byte(""))

			r, err := NewReaderPublicKey(omitted, rsaCert, rsaKey)
			if err != nil {
				t.Fatalf("NewReaderPublicKey(omitted StmF/StrF): %v", err)
			}
			if r.crypt.stmF != cryptNone || r.crypt.strF != cryptNone || r.crypt.eff == cryptNone {
				t.Fatalf("filters: stmF=%d strF=%d eff=%d, want Identity/Identity/encrypted", r.crypt.stmF, r.crypt.strF, r.crypt.eff)
			}
			if got := r.Info().Title; got != "Plain Cover Title" {
				t.Errorf("Info.Title = %q, want %q", got, "Plain Cover Title")
			}
			if txt, err := r.PageText(0); err != nil || !strings.Contains(txt, "Unencrypted Cover Page") {
				t.Errorf("PageText = %q (err=%v)", txt, err)
			}
			attData, err := r.Attachments()[0].Data()
			if err != nil || string(attData) != "encrypted-attachment-body" {
				t.Errorf("attachment = %q (err=%v)", attData, err)
			}
		})
	}

	// 2. Distinct /StmF and /StrF filters + /StmF /Identity with /StrF /DefaultCryptFilter.
	env, err := buildCMSEnvelopedData(rsaCert, append(bytes.Repeat([]byte{0x11}, 20), 0xFF, 0xFF, 0xFF, 0xFC), true)
	if err != nil {
		t.Fatal(err)
	}
	fakeR := &Reader{pubCert: rsaCert, pubKeyDec: rsaKey}

	// 2a: /StmF /Identity, /StrF /DefaultCryptFilter (strings encrypted, streams plain).
	encStrOnly := Dict{
		"Filter": Name("Adobe.PubSec"),
		"V":      int64(5),
		"StmF":   Name("Identity"),
		"StrF":   Name("DefaultCryptFilter"),
		"CF": Dict{
			"DefaultCryptFilter": Dict{
				"CFM":        Name("AESV3"),
				"Recipients": Array{String(env)},
			},
		},
	}
	cStrOnly, err := fakeR.newPubKeyCrypt(encStrOnly)
	if err != nil {
		t.Fatalf("newPubKeyCrypt(StrF only): %v", err)
	}
	if cStrOnly.stmF != cryptNone || cStrOnly.strF != cryptAESV3 || cStrOnly.eff != cryptNone {
		t.Errorf("StrF-only filters: stmF=%d strF=%d eff=%d, want 0/%d/0", cStrOnly.stmF, cStrOnly.strF, cStrOnly.eff, cryptAESV3)
	}

	// 2b: Distinct non-Identity named filters: /StmF /StmCF (AESV3) and /StrF /StrCF (None).
	encDistinct := Dict{
		"Filter": Name("Adobe.PubSec"),
		"V":      int64(5),
		"StmF":   Name("StmCF"),
		"StrF":   Name("StrCF"),
		"CF": Dict{
			"StmCF": Dict{
				"CFM":        Name("AESV3"),
				"Recipients": Array{String(env)},
			},
			"StrCF": Dict{
				"CFM": Name("None"),
			},
		},
	}
	cDist, err := fakeR.newPubKeyCrypt(encDistinct)
	if err != nil {
		t.Fatalf("newPubKeyCrypt(distinct StmF/StrF): %v", err)
	}
	if cDist.stmF != cryptAESV3 || cDist.strF != cryptNone {
		t.Errorf("distinct filters: stmF=%d strF=%d, want %d/%d", cDist.stmF, cDist.strF, cryptAESV3, cryptNone)
	}
}

// TestAuditW11BAttachedToSigMACAndAlgPreservation verifies Finding [18]:
//   - macSaltAndAlg preserves MACSHA384 and MACSHA512 across standalone incremental
//     updates, AttachedToSig signing, and post-signature incremental updates.
//   - verifyAttachedToSigMAC rejects tampering of SignerInfo.Signature, SignedAttrs,
//     or signer cert inside /Contents.
//   - buildPDFMACAuthDataWithSigDigest binds H(SignerInfo.Signature) into AuthAttrs
//     and defeats full CMS SignedData replacement with a forged self-signed cert.
func TestAuditW11BAttachedToSigMACAndAlgPreservation(t *testing.T) {
	sigCert, sigKey := makeAuditRSACert(t, "MAC Signer", []byte{7, 7, 7})
	forgerCert, forgerKey := makeAuditRSACert(t, "MAC Forger", []byte{8, 8, 8})

	// 1. Preserve MACSHA384 and MACSHA512 across incremental updates & AttachedToSig signing.
	for _, tc := range []struct {
		name    string
		alg     MACAlgorithm
		wantOID asn1.ObjectIdentifier
	}{
		{"MACSHA384", MACSHA384, oidHMACSHA384},
		{"MACSHA512", MACSHA512, oidHMACSHA512},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			doc.AddPage().Text(72, 72, "MAC Alg Preservation")
			doc.Encrypt("user", "owner", AllowAll, AES256)
			doc.EnableEncryptionMAC(tc.alg)
			base := docBytes(t, doc)

			r0, err := NewReaderPassword(base, "user")
			if err != nil {
				t.Fatal(err)
			}
			if _, gotAlg, ok := r0.macSaltAndAlg(); !ok || gotAlg != tc.alg {
				t.Fatalf("base macSaltAndAlg = (%v, %v), want (%v, true)", gotAlg, ok, tc.alg)
			}

			// 1a. Non-signature incremental update preserves algorithm.
			u1 := Update(r0)
			u1.SetInfo(Info{Title: "Updated " + tc.name})
			var incBuf bytes.Buffer
			if _, err := u1.WriteTo(&incBuf); err != nil {
				t.Fatalf("u1.WriteTo: %v", err)
			}
			r1, err := NewReaderPassword(incBuf.Bytes(), "user")
			if err != nil {
				t.Fatal(err)
			}
			if err := r1.VerifyMAC(); err != nil {
				t.Fatalf("r1.VerifyMAC: %v", err)
			}
			if _, gotAlg, ok := r1.macSaltAndAlg(); !ok || gotAlg != tc.alg {
				t.Fatalf("after incremental update, MAC alg = %v, want %v", gotAlg, tc.alg)
			}

			// 1b. Signing (/AttachedToSig) preserves algorithm.
			u2 := Update(r1)
			if err := u2.Sign(SignOptions{Certificate: sigCert, Key: sigKey, FieldName: "Sig1"}); err != nil {
				t.Fatal(err)
			}
			var sigBuf bytes.Buffer
			if _, err := u2.WriteTo(&sigBuf); err != nil {
				t.Fatalf("u2.WriteTo: %v", err)
			}
			r2, err := NewReaderPassword(sigBuf.Bytes(), "user")
			if err != nil {
				t.Fatal(err)
			}
			if err := r2.VerifyMAC(); err != nil {
				t.Fatalf("r2.VerifyMAC: %v", err)
			}
			if _, gotAlg, ok := r2.macSaltAndAlg(); !ok || gotAlg != tc.alg {
				t.Fatalf("after AttachedToSig Sign, MAC alg = %v, want %v", gotAlg, tc.alg)
			}
			// Verify the actual OID inside the AttachedToSig CMS AuthenticatedData.
			sd, err := parseCMSSignedData(r2.Signatures()[0].blob)
			if err != nil {
				t.Fatal(err)
			}
			macBlob := findUnsignedPDFMacAttr(sd.SignerInfos[0].UnsignedAttrs)
			var ci contentInfo
			if _, err := asn1.Unmarshal(macBlob, &ci); err != nil {
				t.Fatal(err)
			}
			var ad cmsAuthenticatedData
			if _, err := asn1.Unmarshal(ci.Content.Bytes, &ad); err != nil {
				t.Fatal(err)
			}
			if !ad.MacAlgorithm.Algorithm.Equal(tc.wantOID) {
				t.Errorf("AttachedToSig MacAlgorithm OID = %v, want %v", ad.MacAlgorithm.Algorithm, tc.wantOID)
			}

			// 1c. Subsequent standalone incremental update after AttachedToSig preserves algorithm.
			u3 := Update(r2)
			u3.SetInfo(Info{Title: "Post-Sig " + tc.name})
			var postBuf bytes.Buffer
			if _, err := u3.WriteTo(&postBuf); err != nil {
				t.Fatalf("u3.WriteTo: %v", err)
			}
			r3, err := NewReaderPassword(postBuf.Bytes(), "user")
			if err != nil {
				t.Fatal(err)
			}
			if err := r3.VerifyMAC(); err != nil {
				t.Fatalf("r3.VerifyMAC: %v", err)
			}
			if _, gotAlg, ok := r3.macSaltAndAlg(); !ok || gotAlg != tc.alg {
				t.Fatalf("after post-sig incremental update, MAC alg = %v, want %v", gotAlg, tc.alg)
			}
		})
	}

	// 2. Tampering SignerInfo.Signature or signer cert inside /Contents must fail VerifyMAC().
	doc := New()
	doc.AddPage().Text(72, 72, "AttachedToSig Contents Tamper")
	doc.Encrypt("user", "owner", AllowAll, AES256)
	doc.EnableEncryptionMAC(MACSHA256)
	rBase, err := NewReaderPassword(docBytes(t, doc), "user")
	if err != nil {
		t.Fatal(err)
	}
	u := Update(rBase)
	if err := u.Sign(SignOptions{Certificate: sigCert, Key: sigKey, FieldName: "SigCheck"}); err != nil {
		t.Fatal(err)
	}
	var signedBuf bytes.Buffer
	if _, err := u.WriteTo(&signedBuf); err != nil {
		t.Fatal(err)
	}
	signedBytes := signedBuf.Bytes()
	rSigned, err := NewReaderPassword(signedBytes, "user")
	if err != nil {
		t.Fatal(err)
	}
	sig := rSigned.Signatures()[0]
	sd, err := parseCMSSignedData(sig.blob)
	if err != nil {
		t.Fatal(err)
	}

	// 2a. Flip 1 hex digit inside SignerInfo.Signature inside /Contents (oidPDFMacData untouched).
	sigValHex := []byte(strings.ToUpper(hex.EncodeToString(sd.SignerInfos[0].Signature[:16])))
	tamperedSigVal := append([]byte(nil), signedBytes...)
	gap := tamperedSigVal[sig.ByteRange[1]:sig.ByteRange[2]]
	pos := bytes.Index(gap, sigValHex)
	if pos < 0 {
		t.Fatal("could not locate SignerInfo.Signature hex inside /Contents")
	}
	if gap[pos] == '0' {
		gap[pos] = '1'
	} else {
		gap[pos] = '0'
	}
	rTamSig, err := NewReaderPassword(tamperedSigVal, "user")
	if err != nil {
		t.Fatalf("open sig-tampered PDF: %v", err)
	}
	if err := rTamSig.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
		t.Errorf("VerifyMAC after SignerInfo.Signature tamper = %v, want ErrMACTampered", err)
	}

	// 2b. Flip 1 hex digit inside embedded certificate inside /Contents (oidPDFMacData untouched).
	certHex := []byte(strings.ToUpper(hex.EncodeToString(sigCert.Raw[:16])))
	tamperedCert := append([]byte(nil), signedBytes...)
	gapC := tamperedCert[sig.ByteRange[1]:sig.ByteRange[2]]
	posC := bytes.Index(gapC, certHex)
	if posC < 0 {
		t.Fatal("could not locate signer certificate hex inside /Contents")
	}
	if gapC[posC+8] == '0' {
		gapC[posC+8] = '1'
	} else {
		gapC[posC+8] = '0'
	}
	rTamCert, err := NewReaderPassword(tamperedCert, "user")
	if err != nil {
		t.Fatalf("open cert-tampered PDF: %v", err)
	}
	if err := rTamCert.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
		t.Errorf("VerifyMAC after cert tamper = %v, want ErrMACTampered", err)
	}

	// 3. signatureDigest binding via buildPDFMACAuthDataWithSigDigest:
	//    valid token passes; replacing CMS SignedData with a forged valid signature
	//    carrying the copied oidPDFMacData fails with ErrMACTampered ("signature digest mismatch").
	salt, alg, ok := rSigned.macSaltAndAlg()
	if !ok {
		t.Fatal("missing MAC salt")
	}
	_, _, mhFn, _ := macAlgParams(alg)
	br := sig.ByteRange
	fileDigH := mhFn()
	fileDigH.Write(signedBytes[br[0] : br[0]+br[1]])
	fileDigH.Write(signedBytes[br[2] : br[2]+br[3]])
	fileDig := fileDigH.Sum(nil)

	sigDigH := mhFn()
	sigDigH.Write(sd.SignerInfos[0].Signature)
	boundMacBlob, err := buildPDFMACAuthDataWithSigDigest(rSigned.crypt.key, salt, fileDig, sigDigH.Sum(nil), alg)
	if err != nil {
		t.Fatalf("buildPDFMACAuthDataWithSigDigest: %v", err)
	}
	// Replace the PDF's /Contents with a CMS SignedData carrying boundMacBlob.
	// Re-encode original SignedData with boundMacBlob in UnsignedAttrs.
	boundAttr, err := encodeUnsignedPDFMacAttr(boundMacBlob)
	if err != nil {
		t.Fatal(err)
	}
	sdBound := *sd
	sdBound.SignerInfos = append([]signerInfo(nil), sd.SignerInfos...)
	sdBound.SignerInfos[0].UnsignedAttrs = asn1.RawValue{FullBytes: derSet(0xA1, [][]byte{boundAttr})}
	sdBoundDER, err := asn1.Marshal(sdBound)
	if err != nil {
		t.Fatal(err)
	}
	cmsBound, err := asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBoundDER)), sdBoundDER...)},
	})
	if err != nil {
		t.Fatal(err)
	}
	patchContents := func(base []byte, blob []byte) []byte {
		out := append([]byte(nil), base...)
		slot := out[br[1]+1 : br[2]-1]
		if len(blob)*2 > len(slot) {
			t.Fatalf("CMS blob %d exceeds slot %d", len(blob)*2, len(slot))
		}
		for i := range slot {
			slot[i] = '0'
		}
		copy(slot, strings.ToUpper(hex.EncodeToString(blob)))
		return out
	}
	boundPDF := patchContents(signedBytes, cmsBound)
	rBound, err := NewReaderPassword(boundPDF, "user")
	if err != nil {
		t.Fatalf("open bound AttachedToSig PDF: %v", err)
	}
	if err := rBound.VerifyMAC(); err != nil {
		t.Fatalf("VerifyMAC on genuine signatureDigest-bound PDF failed: %v", err)
	}

	// Now forge a brand-new valid CMS signature with forgerKey/forgerCert over the exact
	// same ByteRange digest and attach the copied boundMacBlob!
	forgedCMS, err := buildCMSWithMAC(SignOptions{Certificate: forgerCert, Key: forgerKey}, fileDig, boundMacBlob)
	if err != nil {
		t.Fatalf("build forged CMS: %v", err)
	}
	forgedPDF := patchContents(signedBytes, forgedCMS)
	rForged, err := NewReaderPassword(forgedPDF, "user")
	if err != nil {
		t.Fatalf("open forged CMS PDF: %v", err)
	}
	if err := rForged.Signatures()[0].Verify(); err != nil {
		t.Fatalf("sanity check: forged self-signed CMS should verify cleanly: %v", err)
	}
	if err := rForged.VerifyMAC(); !errors.Is(err, ErrMACTampered) || !strings.Contains(err.Error(), "signature digest mismatch") {
		t.Errorf("VerifyMAC on substituted CMS with copied signatureDigest MAC = %v, want ErrMACTampered (signature digest mismatch)", err)
	}
}

// TestAuditW11BSASLprepBiDiAndUnicode32 verifies Findings [19] and [20]:
//   - Exact RFC 3454 Table D.1 (RandALCat) and D.2 (LCat) BiDi validation
//   - Official RFC 4013 §3 Examples 1-7
//   - Complete Unicode 3.2.0 NFKC (Kana dakuten, Vietnamese, Pinyin, halfwidth Katakana,
//     circled digits, Roman numerals, math alphanumerics, Composition Exclusions)
//   - RFC 3454 C.2.2 musical control characters (U+1D173..U+1D17A) and C.1.2 check
func TestAuditW11BSASLprepBiDiAndUnicode32(t *testing.T) {
	// 1. Official RFC 4013 §3 Examples 1-7.
	rfcExamples := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"I\u00ADX", "IX", false},  // Example 1: SOFT HYPHEN mapped to nothing
		{"user", "user", false},    // Example 2: no transformation
		{"USER", "USER", false},    // Example 3: case preserved
		{"\u00AA", "a", false},     // Example 4: NFKC
		{"\u2168", "IX", false},    // Example 5: ROMAN NUMERAL NINE -> IX
		{"\u0007", "", true},       // Example 6: ASCII control prohibited
		{"\u0627\u0031", "", true}, // Example 7: RandAL must end with RandAL
	}
	for i, tc := range rfcExamples {
		got, err := saslprep(tc.in)
		if tc.wantErr {
			if !errors.Is(err, errSASLprepProhibited) {
				t.Errorf("RFC 4013 Example %d (%q): err = %v, want errSASLprepProhibited", i+1, tc.in, err)
			}
		} else if err != nil || got != tc.want {
			t.Errorf("RFC 4013 Example %d (%q): got (%q, %v), want (%q, nil)", i+1, tc.in, got, err, tc.want)
		}
	}

	// 2. Finding [19] BiDi validation: Arabic-Indic digits (AN), Extended Arabic-Indic
	//    digits (EN), and Hebrew/Arabic combining marks (NSM) are NOT RandALCat;
	//    Han/Hangul/Kana/Devanagari/Thai ARE LCat.
	bidiAllowed := []struct {
		in, want string
	}{
		{"pass\u0661\u0662\u0663", "pass\u0661\u0662\u0663"},
		{"pass\u06F1\u06F2", "pass\u06F1\u06F2"},
		{"pass\u05B0", "pass\u05B0"},
		{"cafe\u0301\u0661", "caf\u00e9\u0661"},
		{"\u0627\u0661\u0627", "\u0627\u0661\u0627"},
		{"\u05D0\u05B0\u05D1", "\u05D0\u05B0\u05D1"},
	}
	for _, tc := range bidiAllowed {
		got, err := saslprep(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("saslprep(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}

	bidiRejected := []string{
		"\u0627\u0661",       // Arabic Alef + AN digit at end (RFC 3454 §6.3)
		"\u0661\u0627",       // AN digit at start + Arabic Alef (RFC 3454 §6.3)
		"\u05D0\u4E2D\u05D0", // Hebrew + Han LCat (RFC 3454 §6.2)
		"\u05D0\uAC00\u05D0", // Hebrew + Hangul LCat
		"\u05D0\u304B\u05D0", // Hebrew + Hiragana LCat
		"\u05D0\u30AB\u05D0", // Hebrew + Katakana LCat
		"\u05D0\u0915\u05D0", // Hebrew + Devanagari LCat
		"\u05D0\u0E01\u05D0", // Hebrew + Thai LCat
	}
	for _, s := range bidiRejected {
		if got, err := saslprep(s); !errors.Is(err, errSASLprepProhibited) {
			t.Errorf("saslprep(%q) = (%q, %v), want errSASLprepProhibited", s, got, err)
		}
	}

	// 3. Finding [20] Unicode 3.2.0 NFKC across scripts & Composition Exclusions.
	nfkcCases := []struct {
		name     string
		in, want string
	}{
		{"KanaDakuten", "\u304B\u3099", "\u304C"},                         // か + ゙ -> が
		{"HalfwidthKatakana", "\uFF76\uFF9E\uFF71", "\u30AC\u30A2"},       // ｶﾞｱ -> ガア
		{"Vietnamese_e_hat_acute", "e\u0302\u0301", "\u1EBF"},             // ế
		{"Vietnamese_a_dot_hat", "a\u0323\u0302", "\u1EAD"},               // ậ (reordered + composed)
		{"Vietnamese_a_hat_dot", "a\u0302\u0323", "\u1EAD"},               // ậ (canonical equivalence)
		{"Pinyin_u_umlaut_macron", "u\u0308\u0304", "\u01D6"},             // ǖ
		{"Pinyin_u_umlaut_caron", "u\u0308\u030C", "\u01DA"},              // ǚ
		{"CircledDigits", "\u2460\u2473", "120"},                          // ①⑳ -> 120
		{"MathAlphanumeric", "\U0001D400\U0001D41A", "Aa"},                // 𝐀𝐚 -> Aa
		{"CompExcl_DevanagariQA", "\u0958", "\u0915\u093C"},               // Composition Exclusion: must stay decomposed!
		{"CompExcl_HebrewYodHiriq", "\uFB1D\u05D0", "\u05D9\u05B4\u05D0"}, // Composition Exclusion + valid RandAL end!
		{"OhmToOmega", "\u2126", "\u03A9"},                                // Singleton exclusion
		{"NonASCIISpaces", "a\u00A0b\u1680c\u3000d", "a b c d"},           // C.1.2 mapped to ASCII space
	}
	for _, tc := range nfkcCases {
		got, err := saslprep(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("NFKC %s (%x): got (%x, %v), want (%x, nil)", tc.name, tc.in, got, err, tc.want)
		}
	}

	// 4. Musical control characters U+1D173..U+1D17A (C.2.2) and post-NFKC C.1.2 check.
	for r := rune(0x1D173); r <= 0x1D17A; r++ {
		if _, err := saslprep("ok" + string(r)); !errors.Is(err, errSASLprepProhibited) {
			t.Errorf("musical control U+%04X: err = %v, want errSASLprepProhibited", r, err)
		}
	}
	for _, sp := range []rune{0x00A0, 0x1680, 0x2000, 0x200B, 0x202F, 0x205F, 0x3000} {
		if !isSASLProhibited(sp) {
			t.Errorf("isSASLProhibited(U+%04X) = false, want true (C.1.2)", sp)
		}
	}

	// 5. End-to-end PDF R=6 round-trip across NFD/NFC & Arabic-Indic digits.
	equivPairs := [][2]string{
		{"caf\u00e9\u0661", "cafe\u0301\u0661"},
		{"\u304C-pass", "\u304B\u3099-pass"},
		{"\u1EBF-viet", "e\u0302\u0301-viet"},
		{"\u2168-roman", "IX-roman"},
	}
	for _, pair := range equivPairs {
		doc := New()
		doc.AddPage().Text(72, 72, "SASLprep Interop")
		doc.Encrypt(pair[0], "owner", AllowAll, AES256)
		raw := docBytes(t, doc)
		r, err := NewReaderPassword(raw, pair[1])
		if err != nil {
			t.Errorf("PDF encrypted with %q failed to open with equivalent %q: %v", pair[0], pair[1], err)
			continue
		}
		if txt, err := r.PageText(0); err != nil || !strings.Contains(txt, "SASLprep Interop") {
			t.Errorf("PageText = %q (err=%v)", txt, err)
		}
	}
}

// buildCustomECDHEnvelope constructs an RFC 5652 §6.2.2 ECDH KeyAgreeRecipientInfo
// CMS EnvelopedData with configurable key-agreement OID, KDF hash, and rKeyId vs
// IssuerAndSerialNumber (with optional GeneralizedTime date inside rKeyId).
func buildCustomECDHEnvelope(t *testing.T, cert *x509.Certificate, pub *ecdsa.PublicKey, payload []byte, kdfOID asn1.ObjectIdentifier, newHash func() hash.Hash, useRKeyID, includeDate bool) []byte {
	t.Helper()
	curve, curveOID, err := ecdhCurveAndOID(pub.Curve)
	if err != nil {
		t.Fatal(err)
	}
	recipPub, err := pub.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	ephPriv, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sharedZ, err := ephPriv.ECDH(recipPub)
	if err != nil {
		t.Fatal(err)
	}
	cek := make([]byte, 32)
	iv := make([]byte, 16)
	ukm := make([]byte, 16)
	_, _ = rand.Read(cek)
	_, _ = rand.Read(iv)
	_, _ = rand.Read(ukm)

	kek, err := deriveECDHKEK(sharedZ, oidAES256Wrap, ukm, 32, newHash)
	if err != nil {
		t.Fatal(err)
	}
	wrappedKey, err := aesKeyWrap(kek, cek)
	if err != nil {
		t.Fatal(err)
	}
	curveParam, _ := asn1.Marshal(curveOID)
	ephPubBytes := ephPriv.PublicKey().Bytes()
	origPKBytes, err := asn1.Marshal(cmsOriginatorPublicKey{
		Algorithm: pkix.AlgorithmIdentifier{Algorithm: oidECPublicKey, Parameters: asn1.RawValue{FullBytes: curveParam}},
		PublicKey: asn1.BitString{Bytes: ephPubBytes, BitLength: len(ephPubBytes) * 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	origPKBytes[0] = 0xA1
	origWrapped := append(derHeader(0xA0, len(origPKBytes)), origPKBytes...)
	wrapAlgBytes, _ := asn1.Marshal(pkix.AlgorithmIdentifier{Algorithm: oidAES256Wrap})

	var ridBytes []byte
	if useRKeyID {
		var rkiDER []byte
		if includeDate {
			rkiDER, err = asn1.Marshal(struct {
				SKI  []byte
				Date time.Time `asn1:"generalized"`
			}{SKI: cert.SubjectKeyId, Date: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
		} else {
			rkiDER, err = asn1.Marshal(struct {
				SKI []byte
			}{SKI: cert.SubjectKeyId})
		}
		if err != nil {
			t.Fatal(err)
		}
		// Replace SEQUENCE tag 0x30 with [0] IMPLICIT constructed tag 0xA0.
		rkiDER[0] = 0xA0
		ridBytes = rkiDER
	} else {
		ridBytes, err = asn1.Marshal(issuerAndSerial{
			Issuer:       asn1.RawValue{FullBytes: cert.RawIssuer},
			SerialNumber: cert.SerialNumber,
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	kariDER, err := asn1.Marshal(cmsKeyAgreeRecipientInfo{
		Version:    3,
		Originator: asn1.RawValue{FullBytes: origWrapped},
		UKM:        ukm,
		KeyEncryptionAlgorithm: pkix.AlgorithmIdentifier{
			Algorithm:  kdfOID,
			Parameters: asn1.RawValue{FullBytes: wrapAlgBytes},
		},
		RecipientEncryptedKeys: []cmsRecipientEncryptedKey{{
			RID:          asn1.RawValue{FullBytes: ridBytes},
			EncryptedKey: wrappedKey,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	kariDER[0] = 0xA1

	blk, _ := aes.NewCipher(cek)
	padded := pkcs7Pad(payload, aes.BlockSize)
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, padded)
	ivDER, _ := asn1.Marshal(iv)

	edDER, err := asn1.Marshal(cmsEnvelopedData{
		Version:        2,
		RecipientInfos: []asn1.RawValue{{FullBytes: kariDER}},
		EncryptedContentInfo: cmsEncryptedContentInfo{
			ContentType: oidData,
			ContentEncryptionAlgorithm: pkix.AlgorithmIdentifier{
				Algorithm:  oidAES256CBC,
				Parameters: asn1.RawValue{FullBytes: ivDER},
			},
			EncryptedContent: asn1.RawValue{FullBytes: append(derHeader(0x80, len(ct)), ct...)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ciDER, err := asn1.Marshal(contentInfo{
		ContentType: oidEnvelopedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(edDER)), edDER...)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return ciDER
}

// TestAuditW11BECDHRecipientKeyIDAndCofactorDH verifies Finding [21]:
// RFC 5652 §6.2.2 rKeyId ([0] IMPLICIT RecipientKeyIdentifier SEQUENCE) matches
// when cert != nil (with and without optional date), rejects non-matching certs,
// and cofactor-DH OIDs decrypt cleanly on P-256, P-384, and P-521.
func TestAuditW11BECDHRecipientKeyIDAndCofactorDH(t *testing.T) {
	p256Cert, p256Key := makeAuditECDSACert(t, elliptic.P256(), "EC P256", []byte{0xAA, 0xBB, 0xCC, 0xDD})
	otherCert, _ := makeAuditECDSACert(t, elliptic.P256(), "EC Other", []byte{0x11, 0x22, 0x33, 0x44})
	p384Cert, p384Key := makeAuditECDSACert(t, elliptic.P384(), "EC P384", []byte{0x38, 0x40})
	p521Cert, p521Key := makeAuditECDSACert(t, elliptic.P521(), "EC P521", []byte{0x52, 0x10})

	payload := []byte("01234567890123456789\xFF\xFF\xFF\xFC")

	// 1. rKeyId (without and with optional GeneralizedTime date).
	for _, withDate := range []bool{false, true} {
		env := buildCustomECDHEnvelope(t, p256Cert, &p256Key.PublicKey, payload, oidECDHStdSHA256KDF, sha256.New, true, withDate)
		got, err := decryptCMSEnvelopedData(env, p256Cert, p256Key)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("rKeyId(withDate=%v) decrypt = (%x, %v), want %x", withDate, got, err, payload)
		}
		if _, err := decryptCMSEnvelopedData(env, otherCert, p256Key); !errors.Is(err, ErrCertificateRequired) {
			t.Errorf("rKeyId with mismatched cert = %v, want ErrCertificateRequired", err)
		}
	}

	// 2. All cofactor-DH OIDs across P-256, P-384, and P-521 (with rKeyId + cert != nil).
	cofactorCases := []struct {
		name    string
		cert    *x509.Certificate
		key     *ecdsa.PrivateKey
		oid     asn1.ObjectIdentifier
		newHash func() hash.Hash
	}{
		{"Cofactor_SHA1_P256", p256Cert, p256Key, oidECDHCofactorSHA1KDF, sha1.New},
		{"Cofactor_SHA224_P256", p256Cert, p256Key, oidECDHCofactorSHA224KDF, sha256.New224},
		{"Cofactor_SHA256_P256", p256Cert, p256Key, oidECDHCofactorSHA256KDF, sha256.New},
		{"Cofactor_SHA384_P384", p384Cert, p384Key, oidECDHCofactorSHA384KDF, sha512.New384},
		{"Cofactor_SHA512_P521", p521Cert, p521Key, oidECDHCofactorSHA512KDF, sha512.New},
	}
	for _, tc := range cofactorCases {
		t.Run(tc.name, func(t *testing.T) {
			env := buildCustomECDHEnvelope(t, tc.cert, &tc.key.PublicKey, payload, tc.oid, tc.newHash, true, false)
			got, err := decryptCMSEnvelopedData(env, tc.cert, tc.key)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("%s decrypt = (%x, %v), want %x", tc.name, got, err, payload)
			}
		})
	}
}

// buildCustomRSAOAEPEnvelope constructs a CMS EnvelopedData with custom RSAES-OAEP
// hash, optional MaskGenAlgorithm (omitted => RFC 3560 default MGF1-SHA1), and
// optional PSourceAlgorithm label.
func buildCustomRSAOAEPEnvelope(t *testing.T, cert *x509.Certificate, pub *rsa.PublicKey, payload []byte,
	oaepHash, mgfHash crypto.Hash, hashOID, mgfHashOID asn1.ObjectIdentifier, omitHash, omitMGF bool, label []byte, includeLabel bool) []byte {
	t.Helper()
	cek := make([]byte, 32)
	iv := make([]byte, 16)
	_, _ = rand.Read(cek)
	_, _ = rand.Read(iv)

	// Encrypt CEK using rsa.EncryptOAEP with separate Hash / MGF1 if needed,
	// or custom OAEP-EME when oaepHash != mgfHash (Go stdlib EncryptOAEP uses one hash,
	// while DecryptOAEP supports separate Hash and MGFHash!).
	encKey := encryptOAEPMixed(t, pub, cek, oaepHash, mgfHash, label)

	var fields []byte
	if !omitHash {
		hAlg, _ := asn1.Marshal(pkix.AlgorithmIdentifier{Algorithm: hashOID, Parameters: asn1.NullRawValue})
		fields = append(fields, derHeader(0xA0, len(hAlg))...)
		fields = append(fields, hAlg...)
	}
	if !omitMGF {
		mgfParam, _ := asn1.Marshal(pkix.AlgorithmIdentifier{Algorithm: mgfHashOID, Parameters: asn1.NullRawValue})
		mgfAlg, _ := asn1.Marshal(pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: mgfParam}})
		fields = append(fields, derHeader(0xA1, len(mgfAlg))...)
		fields = append(fields, mgfAlg...)
	}
	if includeLabel {
		lblDER, _ := asn1.Marshal(label)
		pSrcAlg, _ := asn1.Marshal(pkix.AlgorithmIdentifier{Algorithm: oidPSpecified, Parameters: asn1.RawValue{FullBytes: lblDER}})
		fields = append(fields, derHeader(0xA2, len(pSrcAlg))...)
		fields = append(fields, pSrcAlg...)
	}
	oaepParamsDER := append(derHeader(0x30, len(fields)), fields...)
	keyAlg := pkix.AlgorithmIdentifier{Algorithm: oidRSAESOAEP, Parameters: asn1.RawValue{FullBytes: oaepParamsDER}}

	sidBytes, _ := asn1.Marshal(issuerAndSerial{Issuer: asn1.RawValue{FullBytes: cert.RawIssuer}, SerialNumber: cert.SerialNumber})
	ktriDER, _ := asn1.Marshal(cmsKeyTransRecipientInfo{
		Version:                0,
		RID:                    asn1.RawValue{FullBytes: sidBytes},
		KeyEncryptionAlgorithm: keyAlg,
		EncryptedKey:           encKey,
	})

	blk, _ := aes.NewCipher(cek)
	padded := pkcs7Pad(payload, aes.BlockSize)
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, padded)
	ivDER, _ := asn1.Marshal(iv)

	edDER, _ := asn1.Marshal(cmsEnvelopedData{
		Version:        0,
		RecipientInfos: []asn1.RawValue{{FullBytes: ktriDER}},
		EncryptedContentInfo: cmsEncryptedContentInfo{
			ContentType: oidData,
			ContentEncryptionAlgorithm: pkix.AlgorithmIdentifier{
				Algorithm:  oidAES256CBC,
				Parameters: asn1.RawValue{FullBytes: ivDER},
			},
			EncryptedContent: asn1.RawValue{FullBytes: append(derHeader(0x80, len(ct)), ct...)},
		},
	})
	ciDER, _ := asn1.Marshal(contentInfo{
		ContentType: oidEnvelopedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(edDER)), edDER...)},
	})
	return ciDER
}

// encryptOAEPMixed implements RFC 8017 §7.1.1 RSAES-OAEP-ENCRYPT supporting
// distinct hash and MGF1 hash functions plus an arbitrary label.
func encryptOAEPMixed(t *testing.T, pub *rsa.PublicKey, msg []byte, oaepHash, mgfHash crypto.Hash, label []byte) []byte {
	t.Helper()
	k := pub.Size()
	h := oaepHash.New()
	h.Write(label)
	lHash := h.Sum(nil)
	hLen := len(lHash)
	psLen := k - len(msg) - 2*hLen - 2
	if psLen < 0 {
		t.Fatal("message too long for OAEP")
	}
	db := make([]byte, k-hLen-1)
	copy(db[:hLen], lHash)
	db[hLen+psLen] = 0x01
	copy(db[hLen+psLen+1:], msg)

	seed := make([]byte, hLen)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	mgf1XOR := func(out, in []byte) {
		var counter [4]byte
		mgf := mgfHash.New()
		done := 0
		for c := uint32(0); done < len(out); c++ {
			binary.BigEndian.PutUint32(counter[:], c)
			mgf.Reset()
			mgf.Write(in)
			mgf.Write(counter[:])
			sum := mgf.Sum(nil)
			for i := 0; i < len(sum) && done < len(out); i++ {
				out[done] ^= sum[i]
				done++
			}
		}
	}
	mgf1XOR(db, seed)
	mgf1XOR(seed, db)

	em := make([]byte, k)
	copy(em[1:1+hLen], seed)
	copy(em[1+hLen:], db)

	m := new(big.Int).SetBytes(em)
	c := new(big.Int).Exp(m, big.NewInt(int64(pub.E)), pub.N)
	out := make([]byte, k)
	c.FillBytes(out)
	return out
}

// TestAuditW11BRSAOAEPMixedMGF1AndLabel verifies Finding [22]:
// RSAES-OAEP CMS decryption honors MaskGenAlgorithm (defaulting to MGF1-SHA1
// when omitted per RFC 3560) and PSourceAlgorithm label.
func TestAuditW11BRSAOAEPMixedMGF1AndLabel(t *testing.T) {
	cert, key := makeAuditRSACert(t, "OAEP Mixed Recip", []byte{0xCA, 0xFE})
	payload := []byte("abcdefghijklmnopqrst\xFF\xFF\xFF\xFC")

	cases := []struct {
		name         string
		oaepHash     crypto.Hash
		mgfHash      crypto.Hash
		hashOID      asn1.ObjectIdentifier
		mgfHashOID   asn1.ObjectIdentifier
		omitHash     bool
		omitMGF      bool
		label        []byte
		includeLabel bool
	}{
		{"Default_SHA1_MGF1_SHA1", crypto.SHA1, crypto.SHA1, oidSHA1, oidSHA1, true, true, nil, false},
		{"SHA256_OmittedMGF_DefaultsSHA1", crypto.SHA256, crypto.SHA1, oidSHA256, oidSHA1, false, true, nil, false},
		{"SHA256_ExplicitMGF1_SHA1", crypto.SHA256, crypto.SHA1, oidSHA256, oidSHA1, false, false, nil, false},
		{"SHA384_MGF1_SHA256_WithLabel", crypto.SHA384, crypto.SHA256, oidSHA384, oidSHA256, false, false, []byte("pdf-oaep-label"), true},
		{"SHA512_MGF1_SHA512_WithLabel", crypto.SHA512, crypto.SHA512, oidSHA512, oidSHA512, false, false, []byte{0x01, 0x02, 0x03}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := buildCustomRSAOAEPEnvelope(t, cert, &key.PublicKey, payload,
				tc.oaepHash, tc.mgfHash, tc.hashOID, tc.mgfHashOID, tc.omitHash, tc.omitMGF, tc.label, tc.includeLabel)
			got, err := decryptCMSEnvelopedData(env, cert, key)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("%s decrypt = (%x, %v), want %x", tc.name, got, err, payload)
			}
		})
	}

	// Unsupported MGF OID and unsupported pSource OID must fail cleanly.
	badMGF, _ := asn1.Marshal(struct {
		MGF pkix.AlgorithmIdentifier `asn1:"explicit,tag:1"`
	}{MGF: pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 3, 4}}})
	if _, _, err := parseRSAOAEPParams(asn1.RawValue{FullBytes: badMGF}); err == nil {
		t.Error("parseRSAOAEPParams accepted unknown MGF OID")
	}
	badPSrc, _ := asn1.Marshal(struct {
		PSrc pkix.AlgorithmIdentifier `asn1:"explicit,tag:2"`
	}{PSrc: pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 3, 5}}})
	if _, _, err := parseRSAOAEPParams(asn1.RawValue{FullBytes: badPSrc}); err == nil {
		t.Error("parseRSAOAEPParams accepted unknown pSource OID")
	}
	// Explicit mismatched MGF1 must NOT fall back and must fail decryption.
	badMGFEnv := buildCustomRSAOAEPEnvelope(t, cert, &key.PublicKey, payload,
		crypto.SHA256, crypto.SHA256, oidSHA256, oidSHA1, false, false, nil, false)
	if _, err := decryptCMSEnvelopedData(badMGFEnv, cert, key); !errors.Is(err, ErrCertificateRequired) {
		t.Errorf("explicit mismatched MGF1 err = %v, want ErrCertificateRequired", err)
	}
}

// TestAuditW11BTypedNilPrivateKeyNoPanic verifies Finding [23]:
// passing typed-nil *rsa.PrivateKey, *ecdsa.PrivateKey, or *ecdh.PrivateKey
// returns ErrCertificateRequired instead of panicking.
func TestAuditW11BTypedNilPrivateKeyNoPanic(t *testing.T) {
	rsaCert, _ := makeAuditRSACert(t, "TypedNil RSA", []byte{1})
	ecCert, _ := makeAuditECDSACert(t, elliptic.P256(), "TypedNil EC", []byte{2})

	rsaDoc := New()
	rsaDoc.AddPage().Text(72, 72, "RSA secret")
	rsaDoc.EncryptPublicKey([]Recipient{{Certificate: rsaCert, Permissions: AllowAll}}, AES256)
	rsaPDF := docBytes(t, rsaDoc)

	ecDoc := New()
	ecDoc.AddPage().Text(72, 72, "EC secret")
	ecDoc.EncryptPublicKey([]Recipient{{Certificate: ecCert, Permissions: AllowAll}}, AES256)
	ecPDF := docBytes(t, ecDoc)

	var nilRSA *rsa.PrivateKey
	var nilECDSA *ecdsa.PrivateKey
	var nilECDH *ecdh.PrivateKey

	if _, err := NewReaderPublicKey(rsaPDF, rsaCert, nilRSA); !errors.Is(err, ErrCertificateRequired) {
		t.Errorf("NewReaderPublicKey(typed-nil *rsa.PrivateKey) = %v, want ErrCertificateRequired", err)
	}
	if _, err := NewReaderPublicKeyWithKey(rsaPDF, rsaCert, nilRSA); !errors.Is(err, ErrCertificateRequired) {
		t.Errorf("NewReaderPublicKeyWithKey(typed-nil *rsa.PrivateKey) = %v, want ErrCertificateRequired", err)
	}
	if _, err := NewReaderPublicKeyWithKey(ecPDF, ecCert, nilECDSA); !errors.Is(err, ErrCertificateRequired) {
		t.Errorf("NewReaderPublicKeyWithKey(typed-nil *ecdsa.PrivateKey) = %v, want ErrCertificateRequired", err)
	}
	if _, err := NewReaderPublicKeyWithKey(ecPDF, ecCert, nilECDH); !errors.Is(err, ErrCertificateRequired) {
		t.Errorf("NewReaderPublicKeyWithKey(typed-nil *ecdh.PrivateKey) = %v, want ErrCertificateRequired", err)
	}

	env, err := buildCMSEnvelopedData(rsaCert, bytes.Repeat([]byte{0x55}, 24), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decryptCMSEnvelopedData(env, rsaCert, nilRSA); !errors.Is(err, ErrCertificateRequired) {
		t.Errorf("decryptCMSEnvelopedData(typed-nil *rsa.PrivateKey) = %v, want ErrCertificateRequired", err)
	}
	if _, err := decryptCMSEnvelopedData(env, ecCert, nilECDSA); !errors.Is(err, ErrCertificateRequired) {
		t.Errorf("decryptCMSEnvelopedData(typed-nil *ecdsa.PrivateKey) = %v, want ErrCertificateRequired", err)
	}
}

// TestAuditW11BStandaloneMACTamperHitsHMACBranch verifies Finding [217]:
// flipping a nibble inside the standalone /AuthCode /MAC CMS AuthenticatedData
// MAC value (keeping document digest intact) hits the HMAC mismatch branch.
func TestAuditW11BStandaloneMACTamperHitsHMACBranch(t *testing.T) {
	doc := New()
	doc.AddPage().Text(72, 72, "Standalone HMAC Mismatch Branch")
	doc.Encrypt("user", "owner", AllowAll, AES256)
	doc.EnableEncryptionMAC(MACSHA256)
	raw := docBytes(t, doc)

	r, err := NewReaderPassword(raw, "user")
	if err != nil {
		t.Fatal(err)
	}
	ac := r.resolve(r.trailer["AuthCode"]).(Dict)
	brArr := r.resolve(ac["ByteRange"]).(Array)
	b1, _ := toInt(brArr[1])
	b2, _ := toInt(brArr[2])
	rawGap := raw[b1:b2]
	blob, ok := decodeHexString(rawGap[1 : len(rawGap)-1])
	if !ok {
		t.Fatal("failed to decode /AuthCode /MAC hex")
	}
	var ci contentInfo
	if _, err := asn1.Unmarshal(blob, &ci); err != nil {
		t.Fatal(err)
	}
	var ad cmsAuthenticatedData
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &ad); err != nil {
		t.Fatal(err)
	}
	macHex := []byte(strings.ToUpper(hex.EncodeToString(ad.Mac)))
	tampered := append([]byte(nil), raw...)
	gap := tampered[b1:b2]
	pos := bytes.Index(gap, macHex)
	if pos < 0 {
		t.Fatal("could not locate standalone ad.Mac hex")
	}
	if gap[pos] == '0' {
		gap[pos] = '1'
	} else {
		gap[pos] = '0'
	}
	rTam, err := NewReaderPassword(tampered, "user")
	if err != nil {
		t.Fatalf("NewReaderPassword(MAC-tampered standalone): %v", err)
	}
	if err := rTam.VerifyMAC(); !errors.Is(err, ErrMACTampered) || !strings.Contains(err.Error(), "HMAC mismatch") {
		t.Errorf("VerifyMAC(standalone HMAC tamper) = %v, want ErrMACTampered (HMAC mismatch)", err)
	}
}
