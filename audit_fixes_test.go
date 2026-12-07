package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func auditPut16(b *bytes.Buffer, v uint16) {
	b.WriteByte(byte(v >> 8))
	b.WriteByte(byte(v))
}

func auditPut32(b *bytes.Buffer, v uint32) {
	b.WriteByte(byte(v >> 24))
	b.WriteByte(byte(v >> 16))
	b.WriteByte(byte(v >> 8))
	b.WriteByte(byte(v))
}

// TestAuditTimestampSHA1AndSHAKE256 verifies that RFC 3161 timestamps using
// SHA-1 or SHAKE256 message imprints hash the message with the matching digest
// algorithm rather than falling through to SHA-256 or SHA-512.
func TestAuditTimestampSHA1AndSHAKE256(t *testing.T) {
	rootCert, signerCert, signerKey, tsaCert, tsaKey := makeLocalSignerAndTSA(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)
	tsTime := time.Now().UTC().Truncate(time.Second)

	// 1. End-to-end signed PDF carrying a SHA-1 RFC 3161 timestamp token.
	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "SHA-1 Timestamped Document")
	rBase := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(rBase)
	if err := u.Sign(SignOptions{
		Certificate: signerCert,
		Key:         signerKey,
		TimestampFunc: func(sig []byte) ([]byte, error) {
			return BuildTimestampToken(LocalTimestampOptions{
				Certificate: tsaCert,
				Key:         tsaKey,
				Hash:        crypto.SHA1,
				GenTime:     tsTime,
			}, sig)
		},
	}); err != nil {
		t.Fatalf("Sign with SHA-1 timestamp: %v", err)
	}
	var signed bytes.Buffer
	if _, err := u.WriteTo(&signed); err != nil {
		t.Fatalf("WriteTo signed: %v", err)
	}
	rSigned := NewReaderOrFail(t, signed.Bytes())
	sigs := rSigned.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("expected 1 signature, got %d", len(sigs))
	}
	if err := sigs[0].Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if sigs[0].Timestamp == nil || sigs[0].Timestamp.DigestAlgorithm != crypto.SHA1 {
		t.Fatalf("expected SHA-1 TimestampInfo, got %+v", sigs[0].Timestamp)
	}
	if err := sigs[0].VerifyTimestamp(); err != nil {
		t.Fatalf("VerifyTimestamp(SHA1) failed: %v", err)
	}
	if _, err := sigs[0].VerifyTimestampWith(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("VerifyTimestampWith(SHA1) failed: %v", err)
	}

	// 2. End-to-end signed PDF carrying a SHAKE256 RFC 3161 timestamp token
	// (64-byte SHAKE256 digest imprint).
	u2 := Update(rBase)
	if err := u2.Sign(SignOptions{
		Certificate: signerCert,
		Key:         signerKey,
		TimestampFunc: func(sig []byte) ([]byte, error) {
			sh := newSHAKE256_64()
			sh.Write(sig)
			imprint := sh.Sum(nil)
			tstBytes, err := asn1.Marshal(tstInfoASN1{
				Version: 1,
				Policy:  asn1.ObjectIdentifier{1, 2, 3, 4, 1},
				MessageImprint: messageImprintASN1{
					HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHAKE256},
					HashedMessage: imprint,
				},
				SerialNumber: big.NewInt(42),
				GenTime:      tsTime,
			})
			if err != nil {
				return nil, err
			}
			return buildCMSSignedDataWithEContent(oidTSTInfo, tstBytes, crypto.SHA256, tsaCert, tsaKey)
		},
	}); err != nil {
		t.Fatalf("Sign with SHAKE256 timestamp: %v", err)
	}
	var signed2 bytes.Buffer
	if _, err := u2.WriteTo(&signed2); err != nil {
		t.Fatalf("WriteTo signed2: %v", err)
	}
	rSigned2 := NewReaderOrFail(t, signed2.Bytes())
	sigs2 := rSigned2.Signatures()
	if len(sigs2) != 1 || sigs2[0].Timestamp == nil {
		t.Fatalf("expected 1 SHAKE256-timestamped signature, got %+v", sigs2)
	}
	if !sigs2[0].Timestamp.imprintAlgOID.Equal(oidSHAKE256) {
		t.Fatalf("imprintAlgOID = %v, want %v", sigs2[0].Timestamp.imprintAlgOID, oidSHAKE256)
	}
	if err := sigs2[0].VerifyTimestamp(); err != nil {
		t.Fatalf("VerifyTimestamp(SHAKE256) failed: %v", err)
	}
	if _, err := sigs2[0].VerifyTimestampWith(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("VerifyTimestampWith(SHAKE256) failed: %v", err)
	}
	// Mutating the outer signature bytes must cause SHAKE256 imprint mismatch!
	badSig := sigs2[0]
	badTS := *sigs2[0].Timestamp
	badTS.MessageImprint = append([]byte(nil), badTS.MessageImprint...)
	badTS.Raw = append([]byte(nil), badTS.Raw...)
	// Re-build token over wrong message to test imprint mismatch specifically.
	shWrong := newSHAKE256_64()
	shWrong.Write([]byte("wrong signature bytes"))
	wrongTST, _ := asn1.Marshal(tstInfoASN1{
		Version: 1,
		Policy:  asn1.ObjectIdentifier{1, 2, 3, 4, 1},
		MessageImprint: messageImprintASN1{
			HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHAKE256},
			HashedMessage: shWrong.Sum(nil),
		},
		SerialNumber: big.NewInt(43),
		GenTime:      tsTime,
	})
	wrongTok, err := buildCMSSignedDataWithEContent(oidTSTInfo, wrongTST, crypto.SHA256, tsaCert, tsaKey)
	if err != nil {
		t.Fatal(err)
	}
	badTS.Raw = wrongTok
	badSig.Timestamp = &badTS
	if err := badSig.VerifyTimestamp(); err == nil {
		t.Fatal("VerifyTimestamp(SHAKE256) accepted mismatched message imprint")
	}
}

// buildCMSSignedDataWithEContent wraps an encapsulated content blob (such as
// TSTInfo) in a valid CMS SignedData signed by cert/key using hashAlg.
func buildCMSSignedDataWithEContent(contentType asn1.ObjectIdentifier, content []byte, hashAlg crypto.Hash, cert *x509.Certificate, key *ecdsa.PrivateKey) ([]byte, error) {
	digestOID, sumFn := hashOIDAndFunc(hashAlg)
	rawAttrVal := func(v any) (asn1.RawValue, error) {
		b, err := asn1.Marshal(v)
		if err != nil {
			return asn1.RawValue{}, err
		}
		return asn1.RawValue{FullBytes: append(derHeader(0x31, len(b)), b...)}, nil
	}
	ctVal, err := rawAttrVal(contentType)
	if err != nil {
		return nil, err
	}
	mdVal, err := rawAttrVal(sumFn(content))
	if err != nil {
		return nil, err
	}
	var encAttrs [][]byte
	for _, a := range []attribute{
		{Type: oidContentType, Values: ctVal},
		{Type: oidMessageDigest, Values: mdVal},
	} {
		b, err := asn1.Marshal(a)
		if err != nil {
			return nil, err
		}
		encAttrs = append(encAttrs, b)
	}
	signedForm := derSet(0x31, encAttrs)
	carriedForm := derSet(0xA0, encAttrs)
	sigBytes, err := ecdsa.SignASN1(rand.Reader, key, sumFn(signedForm))
	if err != nil {
		return nil, err
	}
	octet, err := asn1.Marshal(content)
	if err != nil {
		return nil, err
	}
	sidBytes, err := asn1.Marshal(issuerAndSerial{
		Issuer:       asn1.RawValue{FullBytes: cert.RawIssuer},
		SerialNumber: cert.SerialNumber,
	})
	if err != nil {
		return nil, err
	}
	digestAlg := pkix.AlgorithmIdentifier{Algorithm: digestOID, Parameters: asn1.NullRawValue}
	sd := signedData{
		Version:          3,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{digestAlg},
		EncapContentInfo: encapContentInfo{
			EContentType: contentType,
			EContent:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(octet)), octet...)},
		},
		Certificates: asn1.RawValue{
			FullBytes: append(derHeader(0xA0, len(cert.Raw)), cert.Raw...),
		},
		SignerInfos: []signerInfo{{
			Version:            1,
			SID:                asn1.RawValue{FullBytes: sidBytes},
			DigestAlgorithm:    digestAlg,
			SignedAttrs:        asn1.RawValue{FullBytes: carriedForm},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: ecdsaSigOID(hashAlg)},
			Signature:          sigBytes,
		}},
	}
	sdDER, err := asn1.Marshal(sd)
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdDER)), sdDER...)},
	})
}

// TestAuditRevocationUnverifiedTimeAndStaleResponses verifies that:
//  1. CheckRevocation with zero `at` does NOT trust an unverified backdated
//     unsigned timestamp attribute to hide a revocation.
//  2. Stale CRLs (NextUpdate in the past) do NOT yield RevocationGood.
//  3. Stale OCSP responses (NextUpdate in the past or ThisUpdate > 24h ago
//     without NextUpdate) do NOT yield RevocationGood.
func TestAuditRevocationUnverifiedTimeAndStaleResponses(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Revocation Audit CA"},
		NotBefore:             now.Add(-48 * time.Hour),
		NotAfter:              now.Add(48 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(77),
		Subject:      pkix.Name{CommonName: "Revoked Signer"},
		NotBefore:    now.Add(-48 * time.Hour),
		NotAfter:     now.Add(48 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafCert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}

	// Forged/untrusted TSA key issuing a backdated timestamp 10 hours ago,
	// BEFORE the certificate was revoked 1 hour ago.
	rogueKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rogueTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(999),
		Subject:      pkix.Name{CommonName: "Untrusted Forged TSA"},
		NotBefore:    now.Add(-48 * time.Hour),
		NotAfter:     now.Add(48 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
	}
	rogueDER, err := x509.CreateCertificate(rand.Reader, rogueTmpl, rogueTmpl, &rogueKey.PublicKey, rogueKey)
	if err != nil {
		t.Fatal(err)
	}
	rogueCert, err := x509.ParseCertificate(rogueDER)
	if err != nil {
		t.Fatal(err)
	}

	doc := New()
	pg := doc.AddPage()
	pg.SetFont(Helvetica, 12)
	pg.Text(72, 72, "Revocation test")
	rBase := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(rBase)
	if err := u.Sign(SignOptions{
		Certificate: leafCert,
		Key:         leafKey,
		When:        now.Add(-12 * time.Hour),
		TimestampFunc: func(sig []byte) ([]byte, error) {
			return BuildTimestampToken(LocalTimestampOptions{
				Certificate: rogueCert,
				Key:         rogueKey,
				Hash:        crypto.SHA256,
				GenTime:     now.Add(-10 * time.Hour),
			}, sig)
		},
	}); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	var signed bytes.Buffer
	if _, err := u.WriteTo(&signed); err != nil {
		t.Fatal(err)
	}

	// Revoke leafCert 1 hour ago via a fresh CRL valid [now-2h, now+24h].
	revokedCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(1),
		ThisUpdate: now.Add(-2 * time.Hour),
		NextUpdate: now.Add(24 * time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{
			SerialNumber:   leafCert.SerialNumber,
			RevocationTime: now.Add(-1 * time.Hour),
		}},
	}, caCert, caKey)
	if err != nil {
		t.Fatal(err)
	}

	// Embed the CRL in DSS.
	rSigned := NewReaderOrFail(t, signed.Bytes())
	uDSS := Update(rSigned)
	if err := uDSS.AddDSS(DSSData{Certs: [][]byte{caCert.Raw}, CRLs: [][]byte{revokedCRL}}); err != nil {
		t.Fatalf("AddDSS: %v", err)
	}
	var withDSS bytes.Buffer
	if _, err := uDSS.WriteTo(&withDSS); err != nil {
		t.Fatal(err)
	}

	rCheck := NewReaderOrFail(t, withDSS.Bytes())
	sigs := rCheck.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("expected 1 sig, got %d", len(sigs))
	}
	chains := [][]*x509.Certificate{{leafCert, caCert}}
	// With zero `at`, CheckRevocation MUST evaluate at time.Now() (not the
	// unverified backdated unsigned timestamp 10h ago), so leafCert is REVOKED!
	revStatus, revErr := sigs[0].CheckRevocation(chains, time.Time{})
	if revStatus != RevocationRevoked || !errors.Is(revErr, ErrCertificateRevoked) {
		t.Errorf("CheckRevocation with unverified backdated timestamp = (%s, %v), want (revoked, ErrCertificateRevoked)", revStatus, revErr)
	}

	// 2. Stale CRL (NextUpdate 1 hour in the past) must NOT report RevocationGood.
	staleCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(2),
		ThisUpdate: now.Add(-48 * time.Hour),
		NextUpdate: now.Add(-1 * time.Hour),
	}, caCert, caKey)
	if err != nil {
		t.Fatal(err)
	}
	rSignedForStale := NewReaderOrFail(t, signed.Bytes())
	uStale := Update(rSignedForStale)
	if err := uStale.AddDSS(DSSData{Certs: [][]byte{caCert.Raw}, CRLs: [][]byte{staleCRL}}); err != nil {
		t.Fatalf("AddDSS stale: %v", err)
	}
	var withStale bytes.Buffer
	if _, err := uStale.WriteTo(&withStale); err != nil {
		t.Fatal(err)
	}
	rStale := NewReaderOrFail(t, withStale.Bytes())
	staleStatus, err := rStale.Signatures()[0].CheckRevocation(chains, now)
	if err != nil {
		t.Fatalf("CheckRevocation stale CRL: %v", err)
	}
	if staleStatus == RevocationGood {
		t.Errorf("stale CRL unexpectedly reported RevocationGood")
	}

	// 3. Stale OCSP responses (NextUpdate in past; and ThisUpdate > 24h without NextUpdate).
	makeOCSP := func(thisUp, nextUp time.Time) []byte {
		nameH := sha1.Sum(caCert.RawSubject)
		var spki struct {
			Alg pkix.AlgorithmIdentifier
			Key asn1.BitString
		}
		_, _ = asn1.Unmarshal(caCert.RawSubjectPublicKeyInfo, &spki)
		keyH := sha1.Sum(spki.Key.Bytes)
		tbsDER, err := asn1.Marshal(ocspTBSResponseData{
			ResponderID: asn1.RawValue{FullBytes: append(derHeader(0xA1, len(caCert.RawSubject)), caCert.RawSubject...)},
			ProducedAt:  thisUp,
			Responses: []ocspSingleResponse{{
				CertID: ocspCertID{
					HashAlgorithm:  pkix.AlgorithmIdentifier{Algorithm: oidSHA1, Parameters: asn1.NullRawValue},
					IssuerNameHash: nameH[:],
					IssuerKeyHash:  keyH[:],
					SerialNumber:   leafCert.SerialNumber,
				},
				CertStatus: asn1.RawValue{FullBytes: []byte{0x80, 0x00}},
				ThisUpdate: thisUp,
				NextUpdate: nextUp,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		sig, err := rsa.SignPKCS1v15(rand.Reader, caKey, crypto.SHA256, hashBytes(crypto.SHA256, tbsDER))
		if err != nil {
			t.Fatal(err)
		}
		basicDER, _ := asn1.Marshal(ocspBasicResponse{
			TBSResponseData:    asn1.RawValue{FullBytes: tbsDER},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256WithRSA, Parameters: asn1.NullRawValue},
			Signature:          asn1.BitString{Bytes: sig, BitLength: len(sig) * 8},
		})
		respDER, _ := asn1.Marshal(ocspResponse{
			Status:        0,
			ResponseBytes: ocspResponseBytes{ResponseType: oidOCSPBasic, Response: basicDER},
		})
		return respDER
	}
	staleOCSPNext := makeOCSP(now.Add(-4*time.Hour), now.Add(-1*time.Hour))
	if st, _, ok := checkOCSPResponse(staleOCSPNext, leafCert, caCert, now); ok && st == RevocationGood {
		t.Errorf("OCSP with expired NextUpdate reported RevocationGood")
	}
	staleOCSPNoNext := makeOCSP(now.Add(-48*time.Hour), time.Time{})
	if st, _, ok := checkOCSPResponse(staleOCSPNoNext, leafCert, caCert, now); ok && st == RevocationGood {
		t.Errorf("OCSP with 48h-old ThisUpdate and no NextUpdate reported RevocationGood")
	}
	freshOCSP := makeOCSP(now.Add(-10*time.Minute), now.Add(time.Hour))
	if st, _, ok := checkOCSPResponse(freshOCSP, leafCert, caCert, now); !ok || st != RevocationGood {
		t.Errorf("fresh OCSP check = (%s, %v), want (good, true)", st, ok)
	}
}

// TestAuditSASLprepLinearCanonicalOrdering verifies that SASLprep canonical
// ordering runs in linear time even on 120,000 combining marks and orders them
// strictly by Canonical Combining Class.
func TestAuditSASLprepLinearCanonicalOrdering(t *testing.T) {
	const n = 120000
	var sb strings.Builder
	sb.Grow(1 + n*2)
	sb.WriteByte('a')
	for i := 0; i < n/2; i++ {
		sb.WriteRune('\u0301') // CCC = 230 (above)
		sb.WriteRune('\u0327') // CCC = 202 (cedilla)
	}
	start := time.Now()
	got, err := saslprep(sb.String())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("saslprep: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("saslprep on %d combining marks took %v (expected linear time < 2s)", n, elapsed)
	}
	// Verify every CCC=202 mark (\u0327) precedes every CCC=230 mark (\u0301)
	// in the resulting combining sequence (after any NFC base composition).
	saw230 := false
	for _, r := range got {
		c := combiningClass(r)
		if c == 230 {
			saw230 = true
		} else if c == 202 && saw230 {
			t.Fatal("saslprep failed to canonically order CCC=202 before CCC=230")
		}
	}
}

// TestAuditDoSFontCoverageAndGSUBContext verifies:
//  1. Crafted GSUB with huge Format 2 ranges & ChainContext Format 3 completes
//     quickly within the entry budget without OOM.
//  2. GSUB ContextSubst triggering MultipleSubst does not loop forever.
//  3. GSUB ContextSubst advances past the full matched input sequence rather
//     than by 1 glyph.
func TestAuditDoSFontCoverageAndGSUBContext(t *testing.T) {
	// 1. Crafted ~6 KB GSUB with many Format 2 coverages spanning 0..65535.
	var cov bytes.Buffer
	auditPut16(&cov, 2)   // Format 2
	auditPut16(&cov, 100) // 100 ranges of 0..65535 -> 6.5M entries without budget!
	for i := 0; i < 100; i++ {
		auditPut16(&cov, 0)
		auditPut16(&cov, 65535)
		auditPut16(&cov, 0)
	}
	start := time.Now()
	budget := &otParseBudget{rem: maxOTLayoutEntries, maxGID: 1000}
	out := parseOTCoverage(cov.Bytes(), 0, budget)
	if len(out) > maxOTLayoutEntries {
		t.Errorf("parseOTCoverage exceeded budget: got %d > %d", len(out), maxOTLayoutEntries)
	}
	if time.Since(start) > time.Second {
		t.Errorf("parseOTCoverage took %v", time.Since(start))
	}
	// ChainContext Format 3 with 50 input coverages pointing to the same huge Coverage.
	var cc3 bytes.Buffer
	auditPut16(&cc3, 3)  // fmt 3
	auditPut16(&cc3, 0)  // backCount
	auditPut16(&cc3, 50) // inCount
	covOff := uint16(2 + 2 + 2 + 50*2 + 2 + 2)
	for i := 0; i < 50; i++ {
		auditPut16(&cc3, covOff)
	}
	auditPut16(&cc3, 0) // laCount
	auditPut16(&cc3, 0) // subCount
	cc3.Write(cov.Bytes())
	lk := &gsubLookup{typ: 6}
	b2 := &otParseBudget{rem: maxOTLayoutEntries, maxGID: 65535}
	parseGSUBChainContextSubtable(cc3.Bytes(), 0, lk, b2)
	if b2.rem < 0 {
		t.Errorf("budget went negative: %d", b2.rem)
	}

	// 2. ContextSubst + MultipleSubst [1] -> [1, 2] must terminate, not loop!
	tfLoop := &ttfFont{
		numGlyphs: 10,
		layout: &otLayout{
			lookups: []gsubLookup{
				{typ: 2, multiple: map[uint16][]uint16{1: {1, 2}}},
				{typ: 5, context: []gsubContextRule{{
					input:   [][]uint16{{1}},
					actions: []gsubSeqLookup{{seqIndex: 0, lookupIndex: 0}},
				}}},
			},
			activeLookups: []int{1},
		},
	}
	gotLoop, _ := tfLoop.applyGSUB([]uint16{1}, []rune{'a'})
	if len(gotLoop) != 2 || gotLoop[0] != 1 || gotLoop[1] != 2 {
		t.Errorf("Context+MultipleSubst got %v, want [1 2]", gotLoop)
	}

	// 3. ContextSubst matching [1, 1] -> substitute seqIdx=0 (1->9) must
	//    advance past the entire 2-glyph match, so [1, 1, 1] becomes [9, 1, 1]
	//    (NOT [9, 9, 1] from advancing by 1!).
	tfAdv := &ttfFont{
		numGlyphs: 20,
		layout: &otLayout{
			lookups: []gsubLookup{
				{typ: 1, single: map[uint16]uint16{1: 9}},
				{typ: 5, context: []gsubContextRule{{
					input:   [][]uint16{{1}, {1}},
					actions: []gsubSeqLookup{{seqIndex: 0, lookupIndex: 0}},
				}}},
			},
			activeLookups: []int{1},
		},
	}
	gotAdv, _ := tfAdv.applyGSUB([]uint16{1, 1, 1}, []rune{'a', 'b', 'c'})
	if len(gotAdv) != 3 || gotAdv[0] != 9 || gotAdv[1] != 1 || gotAdv[2] != 1 {
		t.Errorf("ContextSubst 2-glyph advance got %v, want [9 1 1]", gotAdv)
	}
}

// TestAuditDoSCOLRv1DAGAndCycle verifies that cyclic and exponential-DAG COLR v1
// paint graphs terminate promptly without hanging.
func TestAuditDoSCOLRv1DAGAndCycle(t *testing.T) {
	// Build a 32-level binary DAG of PaintComposite (format 32): each node
	// points BOTH source and backdrop to the next level (2^32 paths without
	// a visit budget!), terminating in a PaintGlyph (format 10) cycle.
	const levels = 32
	const nodeSize = 8 // fmt(1) + srcOff24(3) + mode(1) + dstOff24(3)
	var colr bytes.Buffer
	// Header v1 (34 bytes):
	// version=1(2), numBase=0(2), baseOff=0(4), layerOff=0(4), numLayer=0(2),
	// baseGlyphListOff=34(4), layerListOff=0(4), clipListOff=0(4), varIdxOff=0(4), varStoreOff=0(4)
	auditPut16(&colr, 1)
	auditPut16(&colr, 0)
	auditPut32(&colr, 0)
	auditPut32(&colr, 0)
	auditPut16(&colr, 0)
	auditPut32(&colr, 34) // BaseGlyphList at offset 34
	auditPut32(&colr, 0)
	auditPut32(&colr, 0)
	auditPut32(&colr, 0)
	auditPut32(&colr, 0)
	// BaseGlyphList at 34: numRecords=1(4), rec0: gid=1(2), paintOff=10(4) -> paint at 44
	auditPut32(&colr, 1)
	auditPut16(&colr, 1)
	auditPut32(&colr, 10)
	// 32 PaintComposite nodes at offsets 44 + i*8, each pointing both children to +8.
	for i := 0; i < levels; i++ {
		colr.WriteByte(32)          // PaintComposite
		colr.Write([]byte{0, 0, 8}) // sourcePaintOffset = +8
		colr.WriteByte(3)           // SRC_OVER
		colr.Write([]byte{0, 0, 8}) // backdropPaintOffset = +8
	}
	// Leaf PaintSolid (format 2): fmt(1), paletteIndex(2), alpha(2)
	colr.WriteByte(2)
	auditPut16(&colr, 0)
	auditPut16(&colr, 0x4000)

	// Minimal CPAL with 1 entry (red).
	var cpal bytes.Buffer
	auditPut16(&cpal, 0)
	auditPut16(&cpal, 1)
	auditPut16(&cpal, 1)
	auditPut16(&cpal, 1)
	auditPut32(&cpal, 14)
	auditPut16(&cpal, 0)
	cpal.Write([]byte{0, 0, 255, 255}) // BGRA red

	tf := &ttfFont{
		numGlyphs: 10,
		tables:    map[string][]byte{"COLR": colr.Bytes(), "CPAL": cpal.Bytes()},
	}
	start := time.Now()
	cmds := tf.evalColrV1(1, [3]float64{0, 0, 0}, 1)
	if time.Since(start) > time.Second {
		t.Errorf("evalColrV1 on 2^32 DAG took %v", time.Since(start))
	}
	_ = cmds
	start2 := time.Now()
	tf.addColorGlyphComponents(map[uint16]bool{1: true})
	if time.Since(start2) > time.Second {
		t.Errorf("addColorGlyphComponents on 2^32 DAG took %v", time.Since(start2))
	}
}

// TestAuditDoSSelfReferencingPatternFillAndStroke verifies that a self-referencing
// tiling pattern rendered via EITHER fill or stroke terminates safely without
// overflowing the Go stack.
func TestAuditDoSSelfReferencingPatternFillAndStroke(t *testing.T) {
	patStream := "/Pattern cs /P1 scn 0 0 10 10 re f /Pattern CS /P1 SCN 0 0 10 10 re S\n"
	pageStream := "/Pattern cs /P1 scn 0 0 40 40 re f /Pattern CS /P1 SCN 0 0 40 40 re S\n"

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offs := make(map[int]int)
	addObj := func(num int, body string) {
		offs[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	addObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	addObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	addObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 50 50] /Resources << /Pattern << /P1 5 0 R >> >> /Contents 4 0 R >>")
	addObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(pageStream), pageStream))
	addObj(5, fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 10 10] /XStep 10 /YStep 10 /Resources << /Pattern << /P1 5 0 R >> >> /Length %d >>\nstream\n%sendstream", len(patStream), patStream))
	xrefOff := buf.Len()
	buf.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefOff)

	r := NewReaderOrFail(t, buf.Bytes())
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
		t.Fatalf("RenderPage self-referencing pattern: %v", err)
	}
}

// TestAuditDoSJPXBudgetsAndPanics tests all 4 JPX DoS/panic fixes:
// 1. Huge precinct count rejected by weighted byte budget without OOM.
// 2. Huge POC progression stretch bounded cleanly without hanging.
// 3. Reversible ATK kernel when COD specifies irreversible doesn't panic.
// 4. Part-2 MCT with mismatched input/output component sample counts doesn't panic.
func TestAuditDoSJPXBudgetsAndPanics(t *testing.T) {
	// 1. Huge precinct grid via tiny precinct sizes (PPx=PPy=1) on a 1024x1024 tile.
	var hugePrec bytes.Buffer
	hugePrec.Write([]byte{0xFF, 0x4F}) // SOC
	// SIZ: Lsiz=41, Rsiz=0, Xsiz=1024, Ysiz=1024, XOsiz=0, YOsiz=0, XTsiz=1024, YTsiz=1024, XTOsiz=0, YTOsiz=0, Csiz=1, comp0=(7,1,1)
	hugePrec.Write([]byte{0xFF, 0x51})
	auditPut16(&hugePrec, 41)
	auditPut16(&hugePrec, 0)
	auditPut32(&hugePrec, 1024)
	auditPut32(&hugePrec, 1024)
	auditPut32(&hugePrec, 0)
	auditPut32(&hugePrec, 0)
	auditPut32(&hugePrec, 1024)
	auditPut32(&hugePrec, 1024)
	auditPut32(&hugePrec, 0)
	auditPut32(&hugePrec, 0)
	auditPut16(&hugePrec, 1)
	hugePrec.Write([]byte{7, 1, 1})
	// COD: Scod=1 (custom precincts), order=0, layers=1, mct=0, decomp=1, cbw=2, cbh=2, style=0, xform=1, prec0=0x11, prec1=0x11
	hugePrec.Write([]byte{0xFF, 0x52})
	auditPut16(&hugePrec, 14)
	hugePrec.Write([]byte{1, 0, 0, 1, 0, 1, 2, 2, 0, 1, 0x11, 0x11})
	// QCD: Sqcd=0x40 (no quant, 2 guard bits), 4 subbands
	hugePrec.Write([]byte{0xFF, 0x5C})
	auditPut16(&hugePrec, 7)
	hugePrec.Write([]byte{0x40, 0x40, 0x48, 0x48, 0x50})
	// SOT + SOD + EOC
	hugePrec.Write([]byte{0xFF, 0x90, 0, 10, 0, 0, 0, 0, 0, 14, 0, 1, 0xFF, 0x93, 0xFF, 0xD9})
	if _, err := decodeJPX(hugePrec.Bytes()); err == nil {
		t.Error("expected budget error on huge precinct grid codestream")
	}

	// 2. Unbounded POC stretch with many layers & components completes fast.
	var poc bytes.Buffer
	poc.Write([]byte{0xFF, 0x4F}) // SOC
	poc.Write([]byte{0xFF, 0x51}) // SIZ: 4x4, 1 comp
	auditPut16(&poc, 41)
	auditPut16(&poc, 0)
	auditPut32(&poc, 4)
	auditPut32(&poc, 4)
	auditPut32(&poc, 0)
	auditPut32(&poc, 0)
	auditPut32(&poc, 4)
	auditPut32(&poc, 4)
	auditPut32(&poc, 0)
	auditPut32(&poc, 0)
	auditPut16(&poc, 1)
	poc.Write([]byte{7, 1, 1})
	poc.Write([]byte{0xFF, 0x52}) // COD: 65535 layers!
	auditPut16(&poc, 12)
	poc.Write([]byte{0, 0, 0xFF, 0xFF, 0, 0, 2, 2, 0, 1})
	poc.Write([]byte{0xFF, 0x5C}) // QCD
	auditPut16(&poc, 4)
	poc.Write([]byte{0x40, 0x40})
	// POC with 20 entries stretching across 65535 layers
	poc.Write([]byte{0xFF, 0x5F})
	auditPut16(&poc, 2+20*7)
	for i := 0; i < 20; i++ {
		poc.Write([]byte{0, 0, 0xFF, 0xFF, 1, 1, 0})
	}
	poc.Write([]byte{0xFF, 0x90, 0, 10, 0, 0, 0, 0, 0, 14, 0, 1, 0xFF, 0x93, 0xFF, 0xD9})
	start := time.Now()
	_, _ = decodeJPX(poc.Bytes())
	if time.Since(start) > 2*time.Second {
		t.Errorf("JPX POC stretch took %v (expected bounded early termination)", time.Since(start))
	}

	// 3. Reversible ATK kernel when COD has reversible=false (xform=0 -> 9/7).
	// Previously left cod.reversible=false so tile allocated float buffers while
	// jpxInverseDWT ran integer reversible ATK -> index-out-of-range panic.
	var atkStream bytes.Buffer
	atkStream.Write([]byte{0xFF, 0x4F}) // SOC
	atkStream.Write([]byte{0xFF, 0x51}) // SIZ: 4x4, Rsiz=2 (Part 2)
	auditPut16(&atkStream, 41)
	auditPut16(&atkStream, 2)
	auditPut32(&atkStream, 4)
	auditPut32(&atkStream, 4)
	auditPut32(&atkStream, 0)
	auditPut32(&atkStream, 0)
	auditPut32(&atkStream, 4)
	auditPut32(&atkStream, 4)
	auditPut32(&atkStream, 0)
	auditPut32(&atkStream, 0)
	auditPut16(&atkStream, 1)
	atkStream.Write([]byte{7, 1, 1})
	// COD: decomp=1, xform=2 (selects ATK index 2, leaves cod.reversible=false!)
	atkStream.Write([]byte{0xFF, 0x52})
	auditPut16(&atkStream, 12)
	atkStream.Write([]byte{0, 0, 0, 1, 0, 1, 2, 2, 0, 2})
	// ATK marker (0xFF79): index=2, reversible=1 (bit 12), coeffType=0 (int8), 1 step
	atkStream.Write([]byte{0xFF, 0x79})
	auditPut16(&atkStream, 10)
	auditPut16(&atkStream, 2|(1<<12)) // index=2, reversible=true
	atkStream.Write([]byte{1, 1, 0, 0, 1, 1})
	// QCD
	atkStream.Write([]byte{0xFF, 0x5C})
	auditPut16(&atkStream, 7)
	atkStream.Write([]byte{0x40, 0x40, 0x48, 0x48, 0x50})
	atkStream.Write([]byte{0xFF, 0x90, 0, 10, 0, 0, 0, 0, 0, 14, 0, 1, 0xFF, 0x93, 0xFF, 0xD9})
	_, _ = decodeJPX(atkStream.Bytes()) // must not panic!

	// 4. Part-2 MCT with mismatched output component sample count (dx=1 vs dx=2).
	tc := &jpxTile{
		comps: []*jpxTileComp{
			{x0: 0, y0: 0, x1: 4, y1: 4},
			{x0: 0, y0: 0, x1: 2, y1: 2},
		},
		params: jpxParams{
			cod: []jpxCoding{{reversible: true}, {reversible: true}},
			mco: []int{1},
			mcc: map[int]*jpxMCC{
				1: {
					index: 1,
					stages: []jpxMCCStage{{
						inputs:   []int{0},
						outputs:  []int{1}, // 4 samples != input's 16 samples!
						decorIdx: 1,
					}},
				},
			},
			mctArrays: map[int]*jpxMCTArray{
				(1 << 8) | 1: {vals: []float64{1}},
			},
		},
	}
	jpxPart2MCTTransform(tc, [][]int32{make([]int32, 16), make([]int32, 4)}, make([][]float32, 2)) // must not panic!
}

// TestAuditRenderNaNAndBoundsSafety verifies that NaN/Inf/overflow inputs in
// function shading, shadeRamp, Halftone Type 16, and Indexed color space never panic.
func TestAuditRenderNaNAndBoundsSafety(t *testing.T) {
	// 1. shadeRamp.at with NaN and ±Inf
	var ramp shadeRamp
	_ = ramp.at(math.NaN())
	_ = ramp.at(math.Inf(1))
	_ = ramp.at(math.Inf(-1))

	// 2. Function shading with NaN-producing PS function ("0 0 div" -> NaN)
	psProg := "{ pop pop 0 0 div 0 0 }"
	pageStm := "/Sh1 sh\n"
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offs := make(map[int]int)
	addObj := func(num int, body string) {
		offs[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	addObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	addObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	addObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 20 20] /Resources << /Shading << /Sh1 5 0 R >> >> /Contents 4 0 R >>")
	addObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(pageStm), pageStm))
	addObj(5, "<< /ShadingType 1 /ColorSpace /DeviceRGB /Domain [0 1 0 1] /Matrix [1e200 0 0 1e200 0 0] /Function 6 0 R >>")
	addObj(6, fmt.Sprintf("<< /FunctionType 4 /Domain [0 1 0 1] /Range [0 1 0 1 0 1] /Length %d >>\nstream\n%s\nendstream", len(psProg), psProg))
	xref := buf.Len()
	buf.WriteString("xref\n0 7\n0000000000 65535 f \n")
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 7 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	rSh := NewReaderOrFail(t, buf.Bytes())
	if _, err := rSh.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
		t.Fatalf("RenderPage NaN function shading: %v", err)
	}

	// 3. Halftone Type 16 with Width * Height integer overflow.
	ht := &Halftone{
		Type:       16,
		Width:      1 << 31,
		Height:     1 << 31,
		Thresholds: []byte{0, 128, 0, 200},
	}
	_ = screenHalftoneRGB([3]float64{0.5, 0.5, 0.5}, ht, 10, 20, 72, [2]float64{}) // must not panic!
	ht2 := &Halftone{
		Type:       16,
		Width:      1,
		Height:     1,
		Width2:     1 << 31,
		Height2:    1 << 31,
		Thresholds: []byte{0, 128, 0, 200},
	}
	_ = screenHalftoneRGB([3]float64{0.5, 0.5, 0.5}, ht2, 10, 20, 72, [2]float64{}) // must not panic!

	// 4. Indexed color space overflow & hival clamping.
	idxCS := &colorSpace{
		n:       1,
		family:  "Indexed",
		base:    &colorSpace{n: 3, family: "DeviceRGB"},
		hival:   1,
		indexed: []byte{255, 0, 0, 0, 255, 0, 0, 0, 255}, // 3 entries, but hival=1 -> max valid index is 1 (green)!
	}
	for _, v := range []float64{math.NaN(), math.Inf(-1), -1e30, -5} {
		rgb := idxCS.toRGB([]float64{v}, [3]float64{})
		if rgb != ([3]float64{1, 0, 0}) {
			t.Errorf("Indexed(%v) = %v, want red [1 0 0]", v, rgb)
		}
	}
	for _, v := range []float64{2, 5, 1e30, math.Inf(1)} {
		rgb := idxCS.toRGB([]float64{v}, [3]float64{})
		if rgb != ([3]float64{0, 1, 0}) {
			t.Errorf("Indexed(%v) = %v, want hival-clamped green [0 1 0]", v, rgb)
		}
	}
}

// TestAuditRepairedAndLinearizedNonZeroGen verifies that:
//  1. A repaired PDF (corrupt xref) with gen != 0 objects opens cleanly,
//     extracts text, AND redaction hardening's allImageRefs finds gen != 0 images.
//  2. Linearize() preserves gen != 0 objects (page, content stream, font) instead
//     of writing null, AND passes qpdf --check-linearization.
func TestAuditRepairedAndLinearizedNonZeroGen(t *testing.T) {
	imgData := []byte{255, 0, 0, 0, 255, 0, 0, 0, 255, 255, 255, 0} // 2x2 RGB
	pageStm := "BT /F1 12 Tf 72 720 Td (NonZeroGenText) Tj ET\nq 20 0 0 20 72 600 cm /I1 Do Q\n"

	buildGenPDF := func(corruptXref bool) []byte {
		var buf bytes.Buffer
		buf.WriteString("%PDF-1.7\n")
		offs := make(map[int]int)
		gens := map[int]int{1: 0, 2: 0, 3: 2, 4: 3, 5: 1, 6: 4}
		addObj := func(num int, body string) {
			offs[num] = buf.Len()
			fmt.Fprintf(&buf, "%d %d obj\n%s\nendobj\n", num, gens[num], body)
		}
		addObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		addObj(2, "<< /Type /Pages /Kids [3 2 R] /Count 1 >>")
		addObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 1 R >> /XObject << /I1 6 4 R >> >> /Contents 4 3 R >>")
		addObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(pageStm), pageStm))
		addObj(5, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
		addObj(6, fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width 2 /Height 2 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length %d >>\nstream\n%s\nendstream", len(imgData), string(imgData)))
		if corruptXref {
			buf.WriteString("trailer\n<< /Size 7 /Root 1 0 R >>\nstartxref\n999999\n%%EOF\n")
		} else {
			xref := buf.Len()
			buf.WriteString("xref\n0 7\n0000000000 65535 f \n")
			for i := 1; i <= 6; i++ {
				fmt.Fprintf(&buf, "%010d %05d n \n", offs[i], gens[i])
			}
			fmt.Fprintf(&buf, "trailer\n<< /Size 7 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
		}
		return buf.Bytes()
	}

	// 1. Repaired PDF with gen != 0 objects
	rRep := NewReaderOrFail(t, buildGenPDF(true))
	txt, err := rRep.PageText(0)
	if err != nil || !strings.Contains(txt, "NonZeroGenText") {
		t.Fatalf("repaired gen!=0 PageText = %q (err=%v), want NonZeroGenText", txt, err)
	}
	imgs := allImageRefs(rRep)
	if len(imgs) != 1 || imgs[0].Width != 2 || imgs[0].Height != 2 {
		t.Fatalf("allImageRefs on repaired gen!=0 PDF = %+v, want 1 2x2 image", imgs)
	}

	// 2. Linearize() on valid gen != 0 PDF preserves all content & images
	rValid := NewReaderOrFail(t, buildGenPDF(false))
	var linBuf bytes.Buffer
	if err := Linearize(rValid, &linBuf); err != nil {
		t.Fatalf("Linearize(gen!=0): %v", err)
	}
	rLin := NewReaderOrFail(t, linBuf.Bytes())
	linTxt, err := rLin.PageText(0)
	if err != nil || !strings.Contains(linTxt, "NonZeroGenText") {
		t.Fatalf("linearized gen!=0 PageText = %q (err=%v), want NonZeroGenText", linTxt, err)
	}
	if imgsLin := allImageRefs(rLin); len(imgsLin) != 1 {
		t.Fatalf("linearized gen!=0 images = %d, want 1", len(imgsLin))
	}
	if qpdf, err := exec.LookPath("qpdf"); err == nil {
		p := filepath.Join(t.TempDir(), "lin_gen.pdf")
		_ = os.WriteFile(p, linBuf.Bytes(), 0o600)
		if out, err := exec.Command(qpdf, "--check-linearization", p).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check-linearization (gen!=0) failed: %v\n%s", err, out)
		}
	}
}

// TestAuditLinearizeWithAcroFormQPDF verifies that linearized PDFs containing
// direct or indirect AcroForms (single-page, multi-page, with Outlines) pass
// qpdf --check-linearization with zero warnings or errors.
func TestAuditLinearizeWithAcroFormQPDF(t *testing.T) {
	qpdf, err := exec.LookPath("qpdf")
	if err != nil {
		t.Skip("qpdf not installed")
	}
	check := func(name string, raw []byte) {
		t.Helper()
		r := NewReaderOrFail(t, raw)
		if !r.IsLinearized() {
			t.Fatalf("%s: IsLinearized() = false", name)
		}
		p := filepath.Join(t.TempDir(), name+".pdf")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(qpdf, "--check-linearization", p).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: qpdf --check-linearization failed: %v\n%s", name, err, out)
		}
		if !strings.Contains(string(out), "no linearization errors") {
			t.Errorf("%s: unexpected qpdf output:\n%s", name, out)
		}
	}

	// 1. 2-page doc with AcroForm widgets on both pages + Outlines + shared font.
	d := New()
	d.Linearize = true
	p1 := d.AddPage()
	p1.SetFont(Helvetica, 12)
	p1.Text(72, 72, "Form Page 1")
	_ = p1.AddTextField("f1", 72, 100, 200, 24, FieldOptions{Value: "One"})
	p2 := d.AddPage()
	p2.SetFont(Courier, 12)
	p2.Text(72, 72, "Form Page 2")
	_ = p2.AddTextField("f2", 72, 100, 200, 24, FieldOptions{Value: "Two"})
	p3 := d.AddPage()
	p3.SetFont(Courier, 12)
	p3.Text(72, 72, "Page 3")
	d.AddOutline(nil, "Page 1", p1, 72)
	d.AddOutline(nil, "Page 2", p2, 72)
	check("direct-acroform-outlines", docBytes(t, d))

	// 2. Indirect /AcroForm linearized via Linearize(r, w).
	d2 := New()
	pa := d2.AddPage()
	pa.SetFont(Helvetica, 12)
	pa.Text(72, 72, "P1")
	_ = pa.AddTextField("a", 72, 100, 150, 22, FieldOptions{Value: "A"})
	pb := d2.AddPage()
	pb.SetFont(Helvetica, 12)
	pb.Text(72, 72, "P2")
	_ = pb.AddTextField("b", 72, 100, 150, 22, FieldOptions{Value: "B"})
	r2 := NewReaderOrFail(t, docBytes(t, d2))
	u2 := Update(r2)
	catRef := r2.trailer["Root"].(Ref)
	cat := cloneDict(r2.resolve(catRef).(Dict))
	cat["AcroForm"] = u2.AddObject(cat["AcroForm"])
	_ = u2.SetObject(catRef, cat)
	var indBuf bytes.Buffer
	_, _ = u2.WriteTo(&indBuf)
	rInd := NewReaderOrFail(t, indBuf.Bytes())
	var linInd bytes.Buffer
	if err := Linearize(rInd, &linInd); err != nil {
		t.Fatalf("Linearize(indirect AcroForm): %v", err)
	}
	check("indirect-acroform", linInd.Bytes())
}

// TestAuditCompressObjectsSpecialImages verifies that DCT (JPEG), CCITT G4,
// JBIG2, and JPX images stay outside /ObjStm under CompressObjects=true (both
// unencrypted and AES-256 encrypted) and decode cleanly without double-encryption.
func TestAuditCompressObjectsSpecialImages(t *testing.T) {
	// Prepare minimal valid JPEG, CCITT G4, JBIG2, and JPX image payloads.
	var jpgBuf bytes.Buffer
	srcImg := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			srcImg.SetRGBA(x, y, color.RGBA{220, 40, 40, 255})
		}
	}
	if err := jpeg.Encode(&jpgBuf, srcImg, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	bilevel := make([]byte, 8*8)
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			if (x+y)%2 == 0 {
				bilevel[y*8+x] = 1
			}
		}
	}

	for _, encrypted := range []bool{false, true} {
		name := "unencrypted"
		if encrypted {
			name = "encrypted"
		}
		t.Run(name, func(t *testing.T) {
			doc := New()
			doc.CompressObjects = true
			if encrypted {
				doc.Encrypt("user", "owner", AllowAll, AES256)
			}
			imgJPG, err := doc.AddImageReader(bytes.NewReader(jpgBuf.Bytes()))
			if err != nil {
				t.Fatalf("AddImageReader(JPEG): %v", err)
			}
			imgFax, err := doc.AddCCITTFaxImage(bilevel, 8, 8)
			if err != nil {
				t.Fatalf("AddCCITTFaxImage: %v", err)
			}
			imgJB2, err := doc.AddJBIG2Image(bilevel, 8, 8)
			if err != nil {
				t.Fatalf("AddJBIG2Image: %v", err)
			}
			imgJPX, err := doc.AddJPEG2000Image(srcImg)
			if err != nil {
				t.Fatalf("AddJPEG2000Image: %v", err)
			}

			p := doc.AddPage()
			p.DrawImage(imgJPG, 20, 20, 40, 40)
			p.DrawImage(imgFax, 70, 20, 40, 40)
			p.DrawImage(imgJB2, 120, 20, 40, 40)
			p.DrawImage(imgJPX, 170, 20, 40, 40)

			raw := docBytes(t, doc)
			var r *Reader
			if encrypted {
				r, err = NewReaderPassword(raw, "user")
			} else {
				r, err = NewReader(raw)
			}
			if err != nil {
				t.Fatalf("NewReader(%s): %v", name, err)
			}
			imgs, err := r.PageImages(0)
			if err != nil {
				t.Fatalf("PageImages(%s): %v", name, err)
			}
			if len(imgs) != 4 {
				t.Fatalf("PageImages = %d, want 4", len(imgs))
			}
			// Verify NONE of the 4 image objects were packed into an /ObjStm AND all 4 decode cleanly!
			for i, im := range imgs {
				if e, ok := r.xref[im.ref.Num]; ok && e.inObjStm {
					t.Errorf("image %d (obj %d) was packed inside /ObjStm!", i, im.ref.Num)
				}
				decoded, err := im.Decode()
				if err != nil {
					t.Fatalf("Decode image %d under CompressObjects (%s): %v", i, name, err)
				}
				if decoded.Bounds().Dx() != 8 || decoded.Bounds().Dy() != 8 {
					t.Errorf("image %d bounds = %v, want 8x8", i, decoded.Bounds())
				}
				if i == 0 || i == 3 { // JPEG and JPX should both be red!
					c := color.NRGBAModel.Convert(decoded.At(4, 4)).(color.NRGBA)
					if c.R < 180 || c.G > 80 || c.B > 80 {
						t.Errorf("image %d pixel under CompressObjects (%s) = %v, want red", i, name, c)
					}
				}
			}
			// Cross-check the file structure (including /ObjStm & encryption) with qpdf --check.
			if qpdf, err := exec.LookPath("qpdf"); err == nil {
				p := filepath.Join(t.TempDir(), "comp_"+name+".pdf")
				_ = os.WriteFile(p, raw, 0o600)
				args := []string{"--check", p}
				if encrypted {
					args = []string{"--password=user", "--check", p}
				}
				if out, err := exec.Command(qpdf, args...).CombinedOutput(); err != nil {
					t.Errorf("qpdf --check (%s) failed: %v\n%s", name, err, out)
				}
			}
		})
	}
}

// TestAuditFormFillAngleBracketsAndRV verifies that values starting with '<'
// (such as "<none>" or "<b>literal</b>") on non-RichText fields are preserved
// verbatim in /V, never emit /RV, and render literally.
func TestAuditFormFillAngleBracketsAndRV(t *testing.T) {
	doc := New()
	p := doc.AddPage()
	if err := p.AddTextField("plain", 50, 50, 200, 24, FieldOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := p.AddTextField("markup", 50, 90, 200, 24, FieldOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := p.AddTextField("rich", 50, 130, 200, 24, FieldOptions{
		RichText: `<p>Init</p>`,
	}); err != nil {
		t.Fatal(err)
	}
	rSrc := NewReaderOrFail(t, docBytes(t, doc))

	filled := New()
	if _, err := filled.FillFormInteractive(rSrc, map[string]string{
		"plain":  "<none>",
		"markup": "<b>not-rich</b>",
		"rich":   "<none>",
	}); err != nil {
		t.Fatalf("FillFormInteractive: %v", err)
	}
	rOut := NewReaderOrFail(t, docBytes(t, filled))
	byName := make(map[string]FormField)
	for _, f := range rOut.FormFields() {
		byName[f.Name] = f
	}
	if byName["plain"].Value != "<none>" {
		t.Errorf("plain.Value = %q, want %q", byName["plain"].Value, "<none>")
	}
	if byName["plain"].RichText != "" {
		t.Errorf("plain.RichText = %q, want empty (no /RV without RichText flag)", byName["plain"].RichText)
	}
	if byName["markup"].Value != "<b>not-rich</b>" {
		t.Errorf("markup.Value = %q, want %q", byName["markup"].Value, "<b>not-rich</b>")
	}
	if byName["markup"].RichText != "" {
		t.Errorf("markup.RichText = %q, want empty (no /RV without RichText flag)", byName["markup"].RichText)
	}
	if byName["rich"].Value != "<none>" {
		t.Errorf("rich.Value = %q, want %q", byName["rich"].Value, "<none>")
	}
}

// TestAuditType3Past255AndToUnicode verifies that:
//  1. Adding 300 distinct glyphs caps cleanly at 255 codes (1..255) with ZERO
//     collisions (no byte wraparound overwriting earlier codes).
//  2. Non-BMP runes (e.g. U+1F600) emit UTF-16BE surrogate pairs (<D83DDE00>)
//     in /ToUnicode and round-trip via PageText().
//  3. >100 glyphs split /ToUnicode into beginbfchar blocks of <= 100 entries.
func TestAuditType3Past255AndToUnicode(t *testing.T) {
	doc := New()
	t3 := doc.NewType3Font("ManyGlyphs", 1000)
	// First glyph: non-BMP emoji U+1F600
	t3.AddGlyph(0x1F600, 600, func(g *Page) { g.Rect(100, 100, 400, 400, Fill) })
	// Add 299 more distinct runes (total 300 attempts -> max 255 distinct codes).
	for i := 0; i < 299; i++ {
		r := rune(0x0041 + i)
		t3.AddGlyph(r, 500, func(g *Page) { g.Rect(50, 50, 200, 200, Fill) })
	}
	if len(t3.order) != 255 {
		t.Fatalf("len(t3.order) = %d, want 255", len(t3.order))
	}
	seenCodes := make(map[byte]rune)
	for _, g := range t3.order {
		if g.code == 0 {
			t.Errorf("glyph %U got invalid code 0", g.r)
		}
		if prev, dup := seenCodes[g.code]; dup {
			t.Fatalf("glyph code %d collided between %U and %U", g.code, prev, g.r)
		}
		seenCodes[g.code] = g.r
	}

	// Verify /ToUnicode surrogate pair & <=100 beginbfchar block limit.
	cmap := string(t3.buildType3ToUnicode())
	if !strings.Contains(cmap, "<01> <D83DDE00>") {
		t.Errorf("ToUnicode missing UTF-16BE surrogate pair <01> <D83DDE00>:\n%s", cmap[:min(400, len(cmap))])
	}
	if strings.Contains(cmap, "<1F600>") {
		t.Error("ToUnicode erroneously wrote UTF-32 <1F600>")
	}
	for _, line := range strings.Split(cmap, "\n") {
		if strings.HasSuffix(line, " beginbfchar") {
			var cnt int
			fmt.Sscanf(line, "%d beginbfchar", &cnt)
			if cnt > 100 {
				t.Errorf("beginbfchar block has %d entries (> 100 CMap limit)", cnt)
			}
		}
	}

	// Round-trip non-BMP emoji via PDF PageText().
	p := doc.AddPage()
	p.SetFont(t3.Font(), 18)
	p.Text(72, 72, "\U0001F600A")
	r := NewReaderOrFail(t, docBytes(t, doc))
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatalf("PageText: %v", err)
	}
	if !strings.Contains(txt, "\U0001F600A") {
		t.Errorf("Type 3 non-BMP PageText = %q, want %q", txt, "\U0001F600A")
	}
}

// TestAuditFreeTextAndStampAppearances verifies that AddFreeText and AddStamp
// emit text drawing operators and font /Resources in /AP /N and render visible
// text ink inside their rectangles.
func TestAuditFreeTextAndStampAppearances(t *testing.T) {
	doc := New()
	p := doc.AddPageSize(PageSize{W: 300, H: 200})
	p.AddFreeText(20, 20, 200, 50, "Hello FreeText", NoteOptions{Color: RGB(255, 255, 255)})
	p.AddStamp(20, 100, 180, 50, "Approved", "Stamp note", NoteOptions{Color: RGB(200, 0, 0), Opacity: 1})

	r := NewReaderOrFail(t, docBytes(t, doc))
	img, err := r.RenderPage(0, RenderOpts{
		DPI:                72,
		IncludeVector:      true,
		IncludeText:        true,
		IncludeAnnotations: true,
		SubstituteFont:     SystemFonts(),
	})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	// Check FreeText interior (excluding border 20..220 x 20..70 -> check 24..216 x 24..66) has dark text pixels!
	darkInFreeText := 0
	for y := 24; y < 66; y++ {
		for x := 24; x < 216; x++ {
			c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			if c.R < 100 && c.G < 100 && c.B < 100 {
				darkInFreeText++
			}
		}
	}
	if darkInFreeText == 0 {
		t.Error("AddFreeText rendered an empty box with zero dark text pixels inside")
	}
	// Check Stamp interior (excluding border 20..200 x 100..150 -> check 28..192 x 108..142) has red text pixels!
	redInStamp := 0
	for y := 108; y < 142; y++ {
		for x := 28; x < 192; x++ {
			c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			if c.R > 150 && c.G < 80 && c.B < 80 {
				redInStamp++
			}
		}
	}
	if redInStamp == 0 {
		t.Error("AddStamp rendered an empty box with zero red stamp label pixels inside")
	}
}

// TestAuditSeparationNonePaintsNothing verifies ISO 32000-1 §8.6.6.4: a
// /Separation /None colour space paints zero ink for both fill and stroke.
func TestAuditSeparationNonePaintsNothing(t *testing.T) {
	// Paint bright green background, then fill & stroke over it with /Separation /None.
	pageStm := "0 1 0 rg 0 0 100 100 re f\n/CSNone cs 1 scn 10 10 80 80 re f\n/CSNone CS 1 SCN 10 w 10 10 80 80 re S\n"
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offs := make(map[int]int)
	addObj := func(num int, body string) {
		offs[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	addObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	addObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	addObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /ColorSpace << /CSNone [/Separation /None /DeviceRGB << /FunctionType 2 /Domain [0 1] /C0 [1 0 0] /C1 [0 0 0] /N 1 >>] >> >> /Contents 4 0 R >>")
	addObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(pageStm), pageStm))
	xref := buf.Len()
	buf.WriteString("xref\n0 5\n0000000000 65535 f \n")
	for i := 1; i <= 4; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)

	r := NewReaderOrFail(t, buf.Bytes())
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	for _, pt := range [][2]int{{50, 50}, {10, 50}, {50, 10}} {
		c := color.NRGBAModel.Convert(img.At(pt[0], pt[1])).(color.NRGBA)
		if c.R != 0 || c.G != 255 || c.B != 0 {
			t.Errorf("/Separation /None painted over green background at %v: got (%d,%d,%d), want (0,255,0)", pt, c.R, c.G, c.B)
		}
	}
}

// TestAuditColorBitmapEmojiQuadrants verifies that sbix/CBDT colour-bitmap
// glyphs sample across the full PNG image rather than double-scaling coordinates
// into a single flat corner colour.
func TestAuditColorBitmapEmojiQuadrants(t *testing.T) {
	// Create a 16x16 PNG with 4 distinct coloured quadrants:
	// top-left=red, top-right=green, bottom-left=blue, bottom-right=yellow.
	src := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			switch {
			case x < 8 && y < 8:
				src.SetNRGBA(x, y, color.NRGBA{255, 0, 0, 255})
			case x >= 8 && y < 8:
				src.SetNRGBA(x, y, color.NRGBA{0, 255, 0, 255})
			case x < 8 && y >= 8:
				src.SetNRGBA(x, y, color.NRGBA{0, 0, 255, 255})
			default:
				src.SetNRGBA(x, y, color.NRGBA{255, 255, 0, 255})
			}
		}
	}
	rn := &renderer{
		dst: image.NewNRGBA(image.Rect(0, 0, 64, 64)),
		w:   64,
		h:   64,
	}
	for i := 0; i < len(rn.dst.Pix); i += 4 {
		rn.dst.Pix[i], rn.dst.Pix[i+1], rn.dst.Pix[i+2], rn.dst.Pix[i+3] = 255, 255, 255, 255
	}
	tf := &ttfFont{unitsPerEm: 1000, advances: []uint16{1000, 1000}, ascent: 800, descent: -200}
	// Map font units [0..1000] x [-200..800] cleanly onto canvas [0..64] x [0..64].
	m := matrix{0.064, 0, 0, 0.064, 0, 12.8}
	gs := &renderState{fillAlpha: 1, mode: blendNormal}
	if !rn.paintColorBitmapGlyph(src, tf, 1, m, gs) {
		t.Fatal("paintColorBitmapGlyph returned false")
	}

	var sawRed, sawGreen, sawBlue, sawYellow bool
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			c := rn.dst.NRGBAAt(x, y)
			switch {
			case c.R > 200 && c.G < 50 && c.B < 50:
				sawRed = true
			case c.R < 50 && c.G > 200 && c.B < 50:
				sawGreen = true
			case c.R < 50 && c.G < 50 && c.B > 200:
				sawBlue = true
			case c.R > 200 && c.G > 200 && c.B < 50:
				sawYellow = true
			}
		}
	}
	if !sawRed || !sawGreen || !sawBlue || !sawYellow {
		t.Errorf("colour-bitmap glyph missing quadrant colours: red=%v green=%v blue=%v yellow=%v",
			sawRed, sawGreen, sawBlue, sawYellow)
	}
}

// TestAuditVerticalCIDCMapSingleLookup verifies that fontInfo.verticalMetrics
// maps character code -> CID through the CMap only once when falling back to
// horizontal width / 2 for vx.
func TestAuditVerticalCIDCMapSingleLookup(t *testing.T) {
	// CMap maps code 0x0001 -> CID 10, and code 0x000A (10) -> CID 20.
	// Widths: CID 10 = 600, CID 20 = 200.
	// With single mapping: verticalMetrics(1) -> CID 10 -> vx = 600/2 = 300.
	// With buggy double mapping: codeWidth(10) mapped 10 -> CID 20 -> vx = 200/2 = 100!
	fi := &fontInfo{
		cid:      true,
		defWidth: 1000,
		dw2:      [2]float64{880, -1000},
		widths:   map[uint32]float64{10: 600, 20: 200},
		cmap: &cmapSpec{
			cidMap: map[uint32]uint16{
				1:  10,
				10: 20,
			},
		},
	}
	w1y, vx, vy := fi.verticalMetrics(1)
	if w1y != -1000 || vx != 300 || vy != 880 {
		t.Errorf("verticalMetrics(1) = (%g, %g, %g), want (-1000, 300, 880)", w1y, vx, vy)
	}
}

// TestAuditActualTextInsideReversedChars verifies that /ActualText inside
// /ReversedChars is NOT reversed during text extraction.
func TestAuditActualTextInsideReversedChars(t *testing.T) {
	// 1. Standalone /ActualText inside /ReversedChars
	pageStm1 := "BT /F1 12 Tf 72 720 Td /ReversedChars BMC /Span << /ActualText (Hello) >> BDC (olleH) Tj EMC EMC ET\n"
	// 2. Mixed reversed glyphs + /ActualText inside /ReversedChars:
	//    Visual order inside /ReversedChars: (cba) + ActualText(DEF) + (ihg)
	//    Logical order after reversal: "ghi" + "DEF" + "abc" = "ghiDEFabc"!
	pageStm2 := "BT /F1 12 Tf 72 700 Td /ReversedChars BMC (cba) Tj /Span << /ActualText (DEF) >> BDC (xyz) Tj EMC (ihg) Tj EMC ET\n"

	build := func(stm string) *Reader {
		var buf bytes.Buffer
		buf.WriteString("%PDF-1.7\n")
		offs := make(map[int]int)
		addObj := func(num int, body string) {
			offs[num] = buf.Len()
			fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
		}
		addObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		addObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
		addObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>")
		addObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stm), stm))
		addObj(5, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
		xref := buf.Len()
		buf.WriteString("xref\n0 6\n0000000000 65535 f \n")
		for i := 1; i <= 5; i++ {
			fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
		}
		fmt.Fprintf(&buf, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
		return NewReaderOrFail(t, buf.Bytes())
	}

	got1, err := build(pageStm1).PageText(0)
	if err != nil || strings.TrimSpace(got1) != "Hello" {
		t.Errorf("standalone ActualText inside ReversedChars = %q (err=%v), want %q", got1, err, "Hello")
	}
	got2, err := build(pageStm2).PageText(0)
	if err != nil || strings.TrimSpace(got2) != "ghiDEFabc" {
		t.Errorf("mixed ActualText inside ReversedChars = %q (err=%v), want %q", got2, err, "ghiDEFabc")
	}
}

// TestAuditCFF2VSIndexWithoutFDSelect verifies that a single-Font-DICT CFF2
// variable font without an FDSelect table respects the Private DICT's vsindex.
func TestAuditCFF2VSIndexWithoutFDSelect(t *testing.T) {
	// Helper to encode a CFF2 INDEX (32-bit count, 1-byte offSize).
	cff2Index := func(items ...[]byte) []byte {
		var b bytes.Buffer
		auditPut32(&b, uint32(len(items)))
		if len(items) == 0 {
			return b.Bytes()
		}
		b.WriteByte(1) // offSize = 1
		off := byte(1)
		b.WriteByte(off)
		for _, it := range items {
			off += byte(len(it))
			b.WriteByte(off)
		}
		for _, it := range items {
			b.Write(it)
		}
		return b.Bytes()
	}
	// Encode a small CFF integer (value in [-107..107] -> byte(v+139)).
	cffInt := func(v int) []byte {
		if v >= -107 && v <= 107 {
			return []byte{byte(v + 139)}
		}
		var b [3]byte
		b[0] = 28
		binary.BigEndian.PutUint16(b[1:], uint16(int16(v)))
		return b[:]
	}

	// Build a minimal CFF2 ItemVariationStore (prefixed with uint16 byte length):
	// - 1 region: axis 0 [0.0, 1.0, 1.0] (at coord +1.0, scalar = 1.0)
	// - 2 ItemVariationData subtables:
	//   - subtable 0: 1 item, region 0, delta = 0
	//   - subtable 1: 1 item, region 0, delta = 200
	var ivs bytes.Buffer
	auditPut16(&ivs, 1) // format=1
	// regionListOff = 16 (after header 2+4+2 + 2*4=8 = 16)
	auditPut32(&ivs, 16)
	auditPut16(&ivs, 2)  // dataCount = 2
	auditPut32(&ivs, 26) // data[0] at 26 (16 + 4 + 6 = 26)
	auditPut32(&ivs, 36) // data[1] at 36 (26 + 10 = 36)
	// VariationRegionList at 16 (10 bytes): axisCount=1, regionCount=1, region=[0, 0x4000, 0x4000]
	auditPut16(&ivs, 1)
	auditPut16(&ivs, 1)
	auditPut16(&ivs, 0)
	auditPut16(&ivs, 0x4000)
	auditPut16(&ivs, 0x4000)
	// ItemVariationData[0] at 26 (10 bytes): itemCount=1, wordDeltaCount=1, regIdxCount=1, regIdx=[0], delta=[0]
	auditPut16(&ivs, 1)
	auditPut16(&ivs, 1)
	auditPut16(&ivs, 1)
	auditPut16(&ivs, 0)
	auditPut16(&ivs, 0) // delta = 0
	// ItemVariationData[1] at 36 (10 bytes): delta = 200
	auditPut16(&ivs, 1)
	auditPut16(&ivs, 1)
	auditPut16(&ivs, 1)
	auditPut16(&ivs, 0)
	auditPut16(&ivs, 200) // delta = +200

	var vstoreSection bytes.Buffer
	auditPut16(&vstoreSection, uint16(ivs.Len()))
	vstoreSection.Write(ivs.Bytes())

	// CharString for gid 0:
	//   x0 = 100 + blend(vsindex) -> rmoveto(x0, 0), hlineto(100), vlineto(100), hlineto(-100)
	// blend syntax: base(100), delta(200 in subtable 1 / 0 in subtable 0 -> wait: CFF2 blend reads deltas from stack!):
	// Wait: in CFF2 Type 2 charstring, `blend` reads K deltas per operand from the stack and multiplies each by region scalar!
	// So to differentiate vsindex=0 vs vsindex=1, give subtable 0 region 0 (scalar=0 at coord=+1) and subtable 1 region 1 (scalar=1 at coord=+1)!
	ivs.Reset()
	auditPut16(&ivs, 1)
	auditPut32(&ivs, 16) // regionListOff = 16
	auditPut16(&ivs, 2)  // dataCount = 2
	// RegionList has 2 regions: 4 + 2*6 = 16 bytes -> ends at 32.
	auditPut32(&ivs, 32) // data[0] at 32 (uses region 0: [-1, -1, 0] -> scalar 0 at coord +1.0)
	auditPut32(&ivs, 40) // data[1] at 40 (uses region 1: [0, +1, +1] -> scalar 1 at coord +1.0)
	// VariationRegionList at 16 (16 bytes)
	auditPut16(&ivs, 1) // axisCount=1
	auditPut16(&ivs, 2) // regionCount=2
	// Region 0: [-1.0, -1.0, 0.0]
	auditPut16(&ivs, 0xC000)
	auditPut16(&ivs, 0xC000)
	auditPut16(&ivs, 0)
	// Region 1: [0.0, 1.0, 1.0]
	auditPut16(&ivs, 0)
	auditPut16(&ivs, 0x4000)
	auditPut16(&ivs, 0x4000)
	// Data[0] at 32 (8 bytes): itemCount=0, wordDeltaCount=0, regIdxCount=1, regIdx=[0]
	auditPut16(&ivs, 0)
	auditPut16(&ivs, 0)
	auditPut16(&ivs, 1)
	auditPut16(&ivs, 0)
	// Data[1] at 40 (8 bytes): itemCount=0, wordDeltaCount=0, regIdxCount=1, regIdx=[1]
	auditPut16(&ivs, 0)
	auditPut16(&ivs, 0)
	auditPut16(&ivs, 1)
	auditPut16(&ivs, 1)

	vstoreSection.Reset()
	auditPut16(&vstoreSection, uint16(ivs.Len()))
	vstoreSection.Write(ivs.Bytes())

	// CharString: 100 (base), 200 (delta for 1 region), 1 (numArgs), op 16 (blend),
	// 0 (dy), op 21 (rmoveto), 50, op 6 (hlineto), 50, op 7 (vlineto), -50, op 6 (hlineto).
	var cs bytes.Buffer
	cs.Write(cffInt(100))
	cs.Write(cffInt(200))
	cs.Write(cffInt(1))
	cs.WriteByte(16) // blend
	cs.Write(cffInt(0))
	cs.WriteByte(21) // rmoveto
	cs.Write(cffInt(50))
	cs.WriteByte(6) // hlineto
	cs.Write(cffInt(50))
	cs.WriteByte(7) // vlineto
	cs.Write(cffInt(-50))
	cs.WriteByte(6) // hlineto

	charStringsIdx := cff2Index(cs.Bytes())
	gsubrIdx := cff2Index() // empty Global Subr INDEX

	// Private DICT: vsindex = 1 (operator 22)!
	privDict := append(cffInt(1), 22)

	// Assemble CFF2 binary with exact offsets (header 5 bytes + topDict + gsubrs + charstrings + vstore + fdArray + privDict).
	// Compute offsets iteratively using fixed 3-byte int16 operands (28 hi lo) in Top DICT and Font DICT!
	int3 := func(v int) []byte {
		return []byte{28, byte(v >> 8), byte(v)}
	}
	// Top DICT: charstrings(17), vstore(24), FDArray(12 36) — NO FDSelect!
	topDictLen := (3 + 1) + (3 + 1) + (3 + 2) // 13 bytes
	hdrLen := 5
	gsubrOff := hdrLen + topDictLen
	csOff := gsubrOff + len(gsubrIdx)
	vstoreOff := csOff + len(charStringsIdx)
	fdArrayOff := vstoreOff + vstoreSection.Len()
	// Font DICT has Private (size, offset, op 18): 3 + 3 + 1 = 7 bytes.
	fdItemLen := 7
	fdIdxLen := 4 + 1 + 2 + fdItemLen // 14 bytes
	privOff := fdArrayOff + fdIdxLen

	var topDict bytes.Buffer
	topDict.Write(int3(csOff))
	topDict.WriteByte(17) // CharStrings
	topDict.Write(int3(vstoreOff))
	topDict.WriteByte(24) // vstore
	topDict.Write(int3(fdArrayOff))
	topDict.Write([]byte{12, 36}) // FDArray (NO FDSelect!)

	var fontDict bytes.Buffer
	fontDict.Write(int3(len(privDict)))
	fontDict.Write(int3(privOff))
	fontDict.WriteByte(18) // Private
	fdArrayIdx := cff2Index(fontDict.Bytes())

	var cff2 bytes.Buffer
	cff2.Write([]byte{2, 0, byte(hdrLen), byte(topDict.Len() >> 8), byte(topDict.Len())})
	cff2.Write(topDict.Bytes())
	cff2.Write(gsubrIdx)
	cff2.Write(charStringsIdx)
	cff2.Write(vstoreSection.Bytes())
	cff2.Write(fdArrayIdx)
	cff2.Write(privDict)

	outlines, err := parseCFF2Outlines(cff2.Bytes(), []float64{1.0})
	if err != nil {
		t.Fatalf("parseCFF2Outlines: %v", err)
	}
	if outlines.fdSelect != nil {
		t.Fatal("expected nil fdSelect")
	}
	g := outlines.outline(0)
	if g == nil || len(g.contours) == 0 || len(g.contours[0].pts) == 0 {
		t.Fatalf("outline(0) empty: %+v", g)
	}
	// With vsindex=1 respected (region 1 -> scalar=1.0), first point x = 100 + 200 = 300!
	// If vsindex were ignored (defaulting to 0 -> region 0 -> scalar=0.0), x would be 100!
	gotX := g.contours[0].pts[0].x
	if math.Abs(gotX-300) > 1e-6 {
		t.Errorf("CFF2 outline x without FDSelect = %g, want 300 (vsindex=1 delta +200)", gotX)
	}
}

// TestAuditStreamReaderRejectsSixSpanByteRange verifies that the streaming
// OpenReader path (reader_stream.go:validateByteRangeOnReader) also rejects
// crafted 6-entry ByteRange signature bypasses.
func TestAuditStreamReaderRejectsSixSpanByteRange(t *testing.T) {
	_, signerCert, signerKey, _, _ := makeLocalSignerAndTSA(t)

	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "Stream ByteRange test")
	rBase := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(rBase)
	if err := u.Sign(SignOptions{Certificate: signerCert, Key: signerKey}); err != nil {
		t.Fatal(err)
	}
	var signed bytes.Buffer
	_, _ = u.WriteTo(&signed)
	pdfBytes := signed.Bytes()

	// Locate /ByteRange [ ... ] and rewrite as a 6-entry ByteRange covering the
	// whole file with an unhashed gap in the middle.
	brKey := []byte("/ByteRange")
	idx := bytes.Index(pdfBytes, brKey)
	if idx < 0 {
		t.Fatal("missing /ByteRange")
	}
	lbr := bytes.IndexByte(pdfBytes[idx:], '[')
	rbr := bytes.IndexByte(pdfBytes[idx+lbr:], ']')
	orig := pdfBytes[idx+lbr : idx+lbr+rbr+1]
	// Parse original 4 numbers.
	var a, b, c, d int
	fmt.Sscanf(string(orig), "[%d %d %d %d]", &a, &b, &c, &d)
	// Replace with 6 entries (splitting the second range and leaving a 1-byte unsigned gap).
	six := fmt.Sprintf("[%d %d %d %d %d %d]", a, b, c, 1, c+2, d-2)
	if len(six) > len(orig) {
		// Append padding so six fits cleanly in a fresh handcrafted PDF.
		var crafted bytes.Buffer
		crafted.Write(pdfBytes[:idx+lbr])
		crafted.WriteString(six)
		crafted.Write(pdfBytes[idx+lbr+rbr+1:])
		// Reopen via streaming NewReaderFrom.
		rs, err := NewReaderFrom(bytes.NewReader(crafted.Bytes()), int64(crafted.Len()))
		if err != nil {
			// If xref offset shift caused repair/error, that's also fine; ensure Verify never passes.
			return
		}
		for _, sig := range rs.Signatures() {
			if err := sig.Verify(); err == nil {
				t.Fatal("streaming NewReaderFrom accepted 6-span ByteRange signature")
			}
			if sig.CoversWholeFile {
				t.Fatal("streaming NewReaderFrom set CoversWholeFile=true for 6-span ByteRange")
			}
		}
		return
	}
	patched := append([]byte(nil), pdfBytes...)
	copy(patched[idx+lbr:], six)
	for i := idx + lbr + len(six); i < idx+lbr+rbr+1; i++ {
		patched[i] = ' '
	}
	rs, err := NewReaderFrom(bytes.NewReader(patched), int64(len(patched)))
	if err != nil {
		t.Fatalf("NewReaderFrom: %v", err)
	}
	sigs := rs.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("expected 1 sig, got %d", len(sigs))
	}
	if err := sigs[0].Verify(); err == nil {
		t.Fatal("streaming NewReaderFrom accepted 6-span ByteRange signature")
	}
	if sigs[0].CoversWholeFile {
		t.Fatal("streaming NewReaderFrom set CoversWholeFile=true for 6-span ByteRange")
	}
}

// suppress unused hex import if needed
var _ = hex.EncodeToString
