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

	// 1. BuildTimestampToken must refuse to mint weak SHA-1 timestamps, while
	// VerifyTimestamp must still verify legacy SHA-1 RFC 3161 timestamps!
	if _, err := BuildTimestampToken(LocalTimestampOptions{
		Certificate: tsaCert,
		Key:         tsaKey,
		Hash:        crypto.SHA1,
		GenTime:     tsTime,
	}, []byte("msg")); err == nil {
		t.Fatal("BuildTimestampToken unexpectedly allowed minting a SHA-1 timestamp")
	}

	// End-to-end signed PDF carrying a legacy SHA-1 RFC 3161 timestamp token.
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
			sum := sha1.Sum(sig)
			tstBytes, err := asn1.Marshal(tstInfoASN1{
				Version: 1,
				Policy:  asn1.ObjectIdentifier{1, 2, 3, 4, 1},
				MessageImprint: messageImprintASN1{
					HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA1, Parameters: asn1.NullRawValue},
					HashedMessage: sum[:],
				},
				SerialNumber: big.NewInt(41),
				GenTime:      tsTime,
			})
			if err != nil {
				return nil, err
			}
			return buildCMSSignedDataWithEContent(oidTSTInfo, tstBytes, crypto.SHA256, tsaCert, tsaKey)
		},
	}); err != nil {
		t.Fatalf("Sign with legacy SHA-1 timestamp: %v", err)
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
// ordering runs in linear time and orders combining marks strictly by
// Canonical Combining Class. 1.2 million alternating marks take the linear
// ordering a fraction of a second; the quadratic one took 4 s at a tenth of
// that, so hours here — far past the generous hang guard.
func TestAuditSASLprepLinearCanonicalOrdering(t *testing.T) {
	const n = 1_200_000
	var sb strings.Builder
	sb.Grow(1 + n*2)
	sb.WriteByte('a')
	for i := 0; i < n/2; i++ {
		sb.WriteRune('\u0301') // CCC = 230 (above)
		sb.WriteRune('\u0327') // CCC = 202 (cedilla)
	}
	var got string
	var err error
	auditFinishes(t, "saslprep on 1.2M combining marks", func() {
		got, err = saslprep(sb.String())
	})
	if err != nil {
		t.Fatalf("saslprep: %v", err)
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
	auditPut16(&cov, 100) // 100 ranges of 0..65535 -> 6.5M entries if expanded!
	for i := 0; i < 100; i++ {
		auditPut16(&cov, 0)
		auditPut16(&cov, 65535)
		auditPut16(&cov, 0)
	}
	parsedCov := parseOTCoverageTable(cov.Bytes(), 0)
	if parsedCov.format != 2 || parsedCov.count != 100 || !parsedCov.contains(12345) {
		t.Fatalf("parseOTCoverageTable unexpected result: %+v", parsedCov)
	}
	// Reading a coverage table is a view over its bytes: no allocation at
	// all, where expanding these ranges allocated 6.5 million entries.
	if allocs := testing.AllocsPerRun(20, func() { _ = parseOTCoverageTable(cov.Bytes(), 0) }); allocs != 0 {
		t.Errorf("parseOTCoverageTable allocated %v times per call, want 0", allocs)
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
	if len(lk.context) != 1 || len(lk.context[0].inCov) != 50 {
		t.Errorf("ChainContext Format 3 did not preserve unexpanded coverages: %+v", lk.context)
	}

	// 2. ContextSubst + MultipleSubst [1] -> [1, 1] must terminate, NOT loop!
	//    (Previously, advancing pos by 1 matched the newly-inserted 1 at pos+1 forever!)
	tfLoop := &ttfFont{
		numGlyphs: 10,
		layout: &otLayout{
			lookups: []gsubLookup{
				{typ: 2, multiple: map[uint16][]uint16{1: {1, 1}}},
				{typ: 5, context: []gsubContextRule{{
					input:   [][]uint16{{1}},
					actions: []gsubSeqLookup{{seqIndex: 0, lookupIndex: 0}},
				}}},
			},
			activeLookups: []int{1},
		},
	}
	gotLoop, _ := tfLoop.applyGSUB([]uint16{1}, []rune{'a'})
	if len(gotLoop) != 2 || gotLoop[0] != 1 || gotLoop[1] != 1 {
		t.Errorf("Context+MultipleSubst [1]->[1,1] got %v, want [1 1]", gotLoop)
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
	// Minimal CPAL with 1 entry (red).
	var cpal bytes.Buffer
	auditPut16(&cpal, 0)
	auditPut16(&cpal, 1)
	auditPut16(&cpal, 1)
	auditPut16(&cpal, 1)
	auditPut32(&cpal, 14)
	auditPut16(&cpal, 0)
	cpal.Write([]byte{0, 0, 255, 255}) // BGRA red

	// 1. Build a 20-level binary DAG of PaintComposite (format 32): each node
	// points BOTH source and backdrop to the next level (2^20 = 1M paths without
	// a visit budget!), terminating in PaintGlyph (format 10, gid=2) -> PaintSolid (format 2).
	const levels = 20
	var colr bytes.Buffer
	// Header v1 (34 bytes)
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
	// 20 PaintComposite nodes at offsets 44 + i*8, each pointing both children to +8.
	for i := 0; i < levels; i++ {
		colr.WriteByte(32)          // PaintComposite
		colr.Write([]byte{0, 0, 8}) // sourcePaintOffset = +8
		colr.WriteByte(3)           // SRC_OVER
		colr.Write([]byte{0, 0, 8}) // backdropPaintOffset = +8
	}
	// PaintGlyph (format 10): fmt(1) + paintOff24(3) + gid(2) -> PaintSolid at +6
	colr.WriteByte(10)
	colr.Write([]byte{0, 0, 6})
	auditPut16(&colr, 2)
	// Leaf PaintSolid (format 2): fmt(1), paletteIndex(2), alpha(2)
	colr.WriteByte(2)
	auditPut16(&colr, 0)
	auditPut16(&colr, 0x4000)

	tf := &ttfFont{
		numGlyphs: 10,
		tables:    map[string][]byte{"COLR": colr.Bytes(), "CPAL": cpal.Bytes()},
	}
	tf.parseCPALCOLR()
	if !tf.hasColrV1(1) {
		t.Fatal("expected hasColrV1(1) == true after parseCPALCOLR")
	}

	var cmds []colrV1Command
	auditFinishes(t, "evalColrV1 on a 2^20-path DAG", func() {
		cmds = tf.evalColrV1(1, [3]float64{0, 0, 0}, 1)
	})
	if len(cmds) == 0 || len(cmds) >= maxColrV1Visits {
		t.Fatalf("expected evalColrV1 DAG to emit 1..%d commands under visit budget, got %d", maxColrV1Visits-1, len(cmds))
	}

	glyphs := map[uint16]bool{1: true}
	auditFinishes(t, "addColorGlyphComponents on a 2^20-path DAG", func() {
		tf.addColorGlyphComponents(glyphs)
	})
	if !glyphs[2] {
		t.Fatalf("addColorGlyphComponents did not traverse COLR v1 DAG to leaf gid 2: %v", glyphs)
	}

	// 2. Real cycles:
	// - gid 1 -> PaintColrGlyph(gid=2) -> gid 2 -> PaintColrGlyph(gid=1) (walkColrV1 cycle)
	// - gid 3 -> PaintGlyph(gid=4) -> PaintTranslate(childOffset=0) (emitColrV1GlyphPaint self-cycle)
	var colrCyc bytes.Buffer
	auditPut16(&colrCyc, 1)
	auditPut16(&colrCyc, 0)
	auditPut32(&colrCyc, 0)
	auditPut32(&colrCyc, 0)
	auditPut16(&colrCyc, 0)
	auditPut32(&colrCyc, 34) // BaseGlyphList at offset 34
	auditPut32(&colrCyc, 0)
	auditPut32(&colrCyc, 0)
	auditPut32(&colrCyc, 0)
	auditPut32(&colrCyc, 0)
	// BaseGlyphList at 34: 3 records (4 + 3*6 = 22 bytes; paints start at rel 22 = abs 56)
	auditPut32(&colrCyc, 3)
	auditPut16(&colrCyc, 1)
	auditPut32(&colrCyc, 22) // gid 1 paint at 56 (3 bytes: PaintColrGlyph)
	auditPut16(&colrCyc, 2)
	auditPut32(&colrCyc, 25) // gid 2 paint at 59 (3 bytes: PaintColrGlyph)
	auditPut16(&colrCyc, 3)
	auditPut32(&colrCyc, 28) // gid 3 paint at 62 (6 bytes PaintGlyph + 8 bytes PaintTranslate)
	// At 56: PaintColrGlyph -> gid 2
	colrCyc.WriteByte(11)
	auditPut16(&colrCyc, 2)
	// At 59: PaintColrGlyph -> gid 1
	colrCyc.WriteByte(11)
	auditPut16(&colrCyc, 1)
	// At 62: PaintGlyph(gid=4, paintOff=+6 -> 68)
	colrCyc.WriteByte(10)
	colrCyc.Write([]byte{0, 0, 6})
	auditPut16(&colrCyc, 4)
	// At 68: PaintTranslate(childOff=0 -> self-cycle at 68, dx=10, dy=0)
	colrCyc.WriteByte(14)
	colrCyc.Write([]byte{0, 0, 0})
	auditPut16(&colrCyc, 10)
	auditPut16(&colrCyc, 0)

	tfCyc := &ttfFont{
		numGlyphs: 10,
		tables:    map[string][]byte{"COLR": colrCyc.Bytes(), "CPAL": cpal.Bytes()},
	}
	tfCyc.parseCPALCOLR()
	if !tfCyc.hasColrV1(1) || !tfCyc.hasColrV1(2) || !tfCyc.hasColrV1(3) {
		t.Fatal("expected hasColrV1 true for cyclic glyphs 1, 2, 3")
	}
	auditFinishes(t, "evalColrV1 PaintColrGlyph cycle", func() {
		if got := tfCyc.evalColrV1(1, [3]float64{0, 0, 0}, 1); len(got) != 0 {
			t.Errorf("PaintColrGlyph cycle returned %d commands, want 0", len(got))
		}
	})
	auditFinishes(t, "evalColrV1 PaintGlyph+PaintTranslate self-cycle", func() {
		if got := tfCyc.evalColrV1(3, [3]float64{0, 0, 0}, 1); len(got) != 0 {
			t.Errorf("PaintGlyph self-cycle returned %d commands, want 0", len(got))
		}
	})
	cycGlyphs := map[uint16]bool{1: true, 3: true}
	auditFinishes(t, "addColorGlyphComponents on COLR v1 cycles", func() {
		tfCyc.addColorGlyphComponents(cycGlyphs)
	})
	if !cycGlyphs[4] {
		t.Fatalf("addColorGlyphComponents missed gid 4 inside cyclic PaintGlyph: %v", cycGlyphs)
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

// TestAuditDoSJPXBudgetsAndPanics tests all JPX DoS/panic & budget fixes:
// 1. Huge precinct count rejected by weighted byte budget without OOM.
// 2. Empty-precinct multi-POC stretch (layers x res x comps) bounded cleanly.
// 3. Reversible ATK kernel when COD specifies irreversible runs jpxInverse53 cleanly.
// 4. Part-2 MCT with mismatched output component sample counts decodes cleanly end-to-end.
// 5. Ordinary 7.2 MP (-b 8,8) photo layout and 7,050-tile images succeed.
func TestAuditDoSJPXBudgetsAndPanics(t *testing.T) {
	// 1. Huge precinct grid via tiny precinct sizes (PPx=PPy=1) on a 4096x4096 tile.
	var hugePrec bytes.Buffer
	hugePrec.Write([]byte{0xFF, 0x4F}) // SOC
	hugePrec.Write([]byte{0xFF, 0x51})
	auditPut16(&hugePrec, 41)
	auditPut16(&hugePrec, 0)
	auditPut32(&hugePrec, 4096)
	auditPut32(&hugePrec, 4096)
	auditPut32(&hugePrec, 0)
	auditPut32(&hugePrec, 0)
	auditPut32(&hugePrec, 4096)
	auditPut32(&hugePrec, 4096)
	auditPut32(&hugePrec, 0)
	auditPut32(&hugePrec, 0)
	auditPut16(&hugePrec, 1)
	hugePrec.Write([]byte{7, 1, 1})
	hugePrec.Write([]byte{0xFF, 0x52})
	auditPut16(&hugePrec, 14)
	hugePrec.Write([]byte{1, 0, 0, 1, 0, 1, 2, 2, 0, 1, 0x11, 0x11})
	hugePrec.Write([]byte{0xFF, 0x5C})
	auditPut16(&hugePrec, 7)
	hugePrec.Write([]byte{0x40, 0x40, 0x48, 0x48, 0x50})
	hugePrec.Write([]byte{0xFF, 0x90, 0, 10, 0, 0, 0, 0, 0, 14, 0, 1, 0xFF, 0x93, 0xFF, 0xD9})
	if _, err := decodeJPX(hugePrec.Bytes()); err == nil {
		t.Error("expected budget error on huge precinct grid codestream")
	}

	// 2. Empty-precinct POC CPU DoS: 4x4 image with 1x1 tiles and dx=2,dy=2
	//    so image grid is valid (2x2), while tile 1 ([1,2) x [0,1)) has
	//    tc.x0 = ceil(1/2) = 1 == tc.x1 = ceil(2/2) = 1 -> len(res.precincts) == 0!
	//    With 1 byte of tile data (not EOF) and 50 POC stretches x 65535 layers x
	//    33 res x 16 comps = 1.7B iterations if outer loops don't decrement packetSteps!
	var poc bytes.Buffer
	poc.Write([]byte{0xFF, 0x4F}) // SOC
	poc.Write([]byte{0xFF, 0x51}) // SIZ: 16 comps, 4x4 image, 1x1 tiles
	const nCompsPOC = 16
	auditPut16(&poc, uint16(38+3*nCompsPOC))
	auditPut16(&poc, 0)
	auditPut32(&poc, 4) // xsiz
	auditPut32(&poc, 4) // ysiz
	auditPut32(&poc, 0) // xo
	auditPut32(&poc, 0) // yo
	auditPut32(&poc, 1) // xt
	auditPut32(&poc, 1) // yt
	auditPut32(&poc, 0) // xto
	auditPut32(&poc, 0) // yto
	auditPut16(&poc, nCompsPOC)
	for i := 0; i < nCompsPOC; i++ {
		poc.Write([]byte{7, 2, 2}) // subsampled 2x2: tile 1 [1,2)x[0,1) has empty precincts!
	}
	poc.Write([]byte{0xFF, 0x52}) // COD: 65535 layers, 32 decomp levels (33 res)
	auditPut16(&poc, 12)
	poc.Write([]byte{0, 0, 0xFF, 0xFF, 0, 32, 2, 2, 0, 1})
	poc.Write([]byte{0xFF, 0x5C}) // QCD: derived quant (style 1) -> valid for 32 levels
	auditPut16(&poc, 5)
	poc.Write([]byte{0x41, 0x40, 0x00})
	// POC: 50 stretches, each spinning 65535 layers x 33 res x 16 comps
	poc.Write([]byte{0xFF, 0x5F})
	auditPut16(&poc, 2+50*7)
	for i := 0; i < 50; i++ {
		poc.Write([]byte{0, 0, 0xFF, 0xFF, 33, nCompsPOC, 0})
	}
	// SOT for tile 1 (Isot = 1) with 1 non-empty data byte (0x00) so br.eof is false!
	poc.Write([]byte{0xFF, 0x90, 0, 10, 0, 1, 0, 0, 0, 15, 0, 1, 0xFF, 0x93, 0x00, 0xFF, 0xD9})
	dPOC := &jpxDecoder{tiles: map[int]*jpxTile{}, budget: jpxMaxPartBytes, packetSteps: jpxWorkBudget(poc.Len())}
	if err := dPOC.parse(poc.Bytes()); err != nil {
		t.Fatalf("empty-precinct POC stream unexpectedly failed parse: %v", err)
	}
	if _, err := dPOC.decode(&jpxImage{alpha: -1}); err != nil {
		t.Fatalf("empty-precinct POC stream unexpectedly failed decode: %v", err)
	}
	// 50 stretches x 33 resolutions x 16 components with no precinct in any:
	// walking them costs a few tens of thousands of steps. Spinning through
	// every one of the 65,535 layers of every stretch costs 1.7 billion, and
	// counting those steps instead would have exhausted the budget.
	if used := jpxWorkBudget(poc.Len()) - dPOC.packetSteps; used > 200_000 || dPOC.workOut {
		t.Errorf("empty-precinct POC stretches used %d work steps (workOut=%v), want < 200000", used, dPOC.workOut)
	}

	// 3. Reversible ATK kernel when COD specifies xform=2 (cod.reversible starts false)
	// WITH actual coded packet data so tc.hasData()==true and jpxInverse53 runs!
	// Previously, b.alloc() allocated b.floats while jpxInverse53 indexed b.ints -> panic!
	plane4 := make([]int32, 16)
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			plane4[y*4+x] = int32(40+x*30+y*20) - 128
		}
	}
	baseCS := encodeJP2CodestreamLossless(4, 4, [][]int32{plane4}, 1)
	// Patch baseCS: set COD xform byte to 2 (selects ATK index 2, so cod.reversible=false!)
	// and insert a reversible ATK marker (index=2, bit 12 = reversible) right after COD.
	codIdx := bytes.Index(baseCS, []byte{0xFF, 0x52})
	if codIdx < 0 {
		t.Fatal("missing COD marker in encoded JP2")
	}
	codLen := int(binary.BigEndian.Uint16(baseCS[codIdx+2:]))
	var atkCS bytes.Buffer
	atkCS.Write(baseCS[:codIdx+2+codLen])
	// Set Rsiz = 2 (Part 2) in SIZ and COD xform = 2 (last byte of COD).
	atkRaw := atkCS.Bytes()
	if sizIdx := bytes.Index(atkRaw, []byte{0xFF, 0x51}); sizIdx >= 0 {
		binary.BigEndian.PutUint16(atkRaw[sizIdx+4:], 2)
	}
	atkRaw[codIdx+2+codLen-1] = 2 // xform=2 -> atkIndex=2, cod.reversible=false before fix!
	// Insert reversible ATK (0xFF79): L=10, Satk=2|(1<<12), 1 lifting step
	atkCS.Write([]byte{0xFF, 0x79})
	auditPut16(&atkCS, 10)
	auditPut16(&atkCS, 2|(1<<12))
	atkCS.Write([]byte{1, 1, 0, 0, 1, 1})
	atkCS.Write(baseCS[codIdx+2+codLen:])
	atkImg, err := decodeJPX(atkCS.Bytes())
	if err != nil {
		t.Fatalf("decodeJPX with reversible ATK on xform=2 failed: %v", err)
	}
	if atkImg.width != 4 || atkImg.height != 4 || len(atkImg.planes) != 1 || len(atkImg.planes[0]) != 16 {
		t.Fatalf("ATK decoded dims = %dx%d planes=%d, want 4x4 1 plane", atkImg.width, atkImg.height, len(atkImg.planes))
	}
	nonDefault := 0
	for _, v := range atkImg.planes[0] {
		if v != 128 {
			nonDefault++
		}
	}
	if nonDefault == 0 {
		t.Error("ATK decoded image was completely silent (all 128); expected decoded non-zero coefficients via jpxInverse53")
	}

	// 4. Part-2 MCT with mismatched component sizes: input comp 1 (2x2 = 4 samples)
	//    with REAL coded packet data mapped to output comp 0 (4x4 = 16 samples) via decode()!
	//    Previously sized floats[0] to len(ints[1])=4 while comp 0 writeback indexed up to 15 -> panic!
	plane2 := []int32{40, -30, 70, -50}
	cs2 := encodeJP2CodestreamLossless(2, 2, [][]int32{plane2}, 0)
	sodIdx := bytes.Index(cs2, []byte{0xFF, 0x93})
	eocIdx := bytes.LastIndex(cs2, []byte{0xFF, 0xD9})
	if sodIdx < 0 || eocIdx <= sodIdx+2 {
		t.Fatal("missing SOD/EOC in encoded 2x2 JP2")
	}
	// LRCP packet 0 (comp 0) = empty packet 0x00; packet 1 (comp 1) = real 2x2 coded data!
	mctTileData := append([]byte{0x00}, cs2[sodIdx+2:eocIdx]...)
	decMCT := &jpxDecoder{
		xsiz: 4, ysiz: 4, xt: 4, yt: 4, tilesX: 1, tilesY: 1,
		comps: []jpxComp{
			{depth: 8, dx: 1, dy: 1}, // 4x4 = 16 samples
			{depth: 8, dx: 2, dy: 2}, // 2x2 = 4 samples
		},
		budget:      jpxMaxPartBytes,
		packetSteps: jpxMaxPacketSteps,
		tiles: map[int]*jpxTile{
			0: {
				index: 0,
				data:  mctTileData,
				params: jpxParams{
					layers: 1,
					cod: []jpxCoding{
						{levels: 0, cbw: 6, cbh: 6, reversible: true, ppx: []int{15}, ppy: []int{15}},
						{levels: 0, cbw: 6, cbh: 6, reversible: true, ppx: []int{15}, ppy: []int{15}},
					},
					qcd: []jpxQuant{
						{style: 0, guard: 2, exp: []int{8}, mant: []int{0}},
						{style: 0, guard: 2, exp: []int{8}, mant: []int{0}},
					},
					roi: []int{0, 0},
					mco: []int{1},
					mcc: map[int]*jpxMCC{
						1: {
							index: 1,
							stages: []jpxMCCStage{{
								inputs:   []int{1}, // 4 samples
								outputs:  []int{0}, // 16 samples!
								decorIdx: 1,
							}},
						},
					},
					mctArrays: map[int]*jpxMCTArray{
						(1 << 8) | 1: {vals: []float64{1}},
					},
				},
			},
		},
	}
	mctImg, err := decMCT.decode(&jpxImage{alpha: -1})
	if err != nil {
		t.Fatalf("Part-2 MCT mismatched-dimension decode failed: %v", err)
	}
	if len(mctImg.planes) < 2 || len(mctImg.planes[1]) != 16 || mctImg.planes[1][0] != 168 || mctImg.planes[1][2] != 98 {
		t.Fatalf("comp 1 did not decode real 2x2 samples into ints[1]: got planes=%v", mctImg.planes)
	}

	// 5. Ordinary 7.2 MP 3-component image with 8x8 code-blocks (-b 8,8) MUST fit
	//    the live working-set budget, and a 7,050-tile image MUST succeed because
	//    per-tile budget is refunded after each tile is freed!
	dec7MP := &jpxDecoder{
		xsiz: 3000, ysiz: 2400, xt: 3000, yt: 2400, tilesX: 1, tilesY: 1,
		comps: []jpxComp{
			{depth: 8, dx: 1, dy: 1},
			{depth: 8, dx: 1, dy: 1},
			{depth: 8, dx: 1, dy: 1},
		},
		budget:      jpxMaxPartBytes,
		packetSteps: jpxMaxPacketSteps,
	}
	tile7MP := &jpxTile{
		index: 0,
		params: jpxParams{
			layers: 1,
			cod: []jpxCoding{
				{levels: 2, cbw: 3, cbh: 3, reversible: true, ppx: []int{15, 15, 15}, ppy: []int{15, 15, 15}},
				{levels: 2, cbw: 3, cbh: 3, reversible: true, ppx: []int{15, 15, 15}, ppy: []int{15, 15, 15}},
				{levels: 2, cbw: 3, cbh: 3, reversible: true, ppx: []int{15, 15, 15}, ppy: []int{15, 15, 15}},
			},
			qcd: []jpxQuant{
				{style: 1, guard: 2, exp: []int{8}, mant: []int{0}},
				{style: 1, guard: 2, exp: []int{8}, mant: []int{0}},
				{style: 1, guard: 2, exp: []int{8}, mant: []int{0}},
			},
			roi: []int{0, 0, 0},
		},
	}
	if err := dec7MP.layout(tile7MP); err != nil {
		t.Fatalf("7.2 MP 8x8 code-block layout rejected by budget: %v", err)
	}
	tile7MP.comps = nil

	// 7,050 tiles (94x75 grid of 16x16 tiles = 1504x1200) must succeed with per-tile refund!
	const txCount, tyCount = 94, 75
	tilesMany := make(map[int]*jpxTile, txCount*tyCount)
	pMany := jpxParams{
		layers: 1,
		cod:    []jpxCoding{{levels: 1, cbw: 3, cbh: 3, reversible: true, ppx: []int{15, 15}, ppy: []int{15, 15}}},
		qcd:    []jpxQuant{{style: 1, guard: 2, exp: []int{8}, mant: []int{0}}},
		roi:    []int{0},
	}
	for i := 0; i < txCount*tyCount; i++ {
		tilesMany[i] = &jpxTile{index: i, params: pMany}
	}
	decMany := &jpxDecoder{
		xsiz: txCount * 16, ysiz: tyCount * 16, xt: 16, yt: 16,
		tilesX: txCount, tilesY: tyCount,
		comps:       []jpxComp{{depth: 8, dx: 1, dy: 1}},
		tiles:       tilesMany,
		budget:      jpxMaxPartBytes,
		packetSteps: jpxMaxPacketSteps,
	}
	if _, err := decMany.decode(&jpxImage{alpha: -1}); err != nil {
		t.Fatalf("7,050-tile decode failed (per-tile budget not refunded): %v", err)
	}
}

// TestAuditRenderNaNAndBoundsSafety verifies that NaN/Inf/overflow inputs in
// function shading, shadeRamp, Halftone Type 16, and Indexed color space never panic.
func TestAuditRenderNaNAndBoundsSafety(t *testing.T) {
	// 1. shadeRamp.at with NaN and ±Inf
	var ramp shadeRamp
	_ = ramp.at(math.NaN())
	_ = ramp.at(math.Inf(1))
	_ = ramp.at(math.Inf(-1))

	// 2. Function shading whose transform overflows: written in valid PDF
	//    syntax (whole numbers of 301 digits, no exponent), the page's cm and
	//    the shading's /Matrix each scale by 1e300, so the transform to the
	//    device holds Inf and its inverse NaN. Every pixel then maps to NaN
	//    domain coordinates, which the unchecked code turned into a negative
	//    grid index (int(NaN) on amd64). Nothing may be painted, and nothing
	//    may panic.
	big := "1" + strings.Repeat("0", 300)
	psProg := "{ pop pop 0 0 div 0 0 }"
	pageStm := fmt.Sprintf("q %s 0 0 %s 0 0 cm /Sh1 sh Q\n", big, big)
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
	addObj(5, fmt.Sprintf("<< /ShadingType 1 /ColorSpace /DeviceRGB /Domain [0 1 0 1] /Matrix [%s 0 0 %s 0 0] /Function 6 0 R >>", big, big))
	addObj(6, fmt.Sprintf("<< /FunctionType 4 /Domain [0 1 0 1] /Range [0 1 0 1 0 1] /Length %d >>\nstream\n%s\nendstream", len(psProg), psProg))
	xref := buf.Len()
	buf.WriteString("xref\n0 7\n0000000000 65535 f \n")
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 7 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	rSh := NewReaderOrFail(t, buf.Bytes())
	// Confirm the shading dict parsed, with its 1e300 matrix intact.
	shDict, ok := rSh.resolve(Ref{Num: 5}).(Dict)
	if !ok {
		t.Fatal("shading dict 5 failed to parse")
	}
	if m := floatArray(rSh, shDict["Matrix"]); len(m) != 6 || m[0] < 1e299 || math.IsInf(m[0], 0) {
		t.Fatalf("shading /Matrix = %v, want a finite 1e300 scale", m)
	}
	shImg, err := rSh.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage NaN function shading: %v", err)
	}
	for y := 0; y < shImg.Bounds().Dy(); y++ {
		for x := 0; x < shImg.Bounds().Dx(); x++ {
			if c := color.NRGBAModel.Convert(shImg.At(x, y)).(color.NRGBA); c.R != 255 || c.G != 255 || c.B != 255 {
				t.Fatalf("overflowing function shading painted %v at %d,%d; want the page left white", c, x, y)
			}
		}
	}
	// Directly test shadeFunction with NaN domain/CTM producing NaN u, v -> int(fx) index!
	rnSh := &renderer{r: rSh, dst: image.NewNRGBA(image.Rect(0, 0, 16, 16)), w: 16, h: 16}
	gsSh := newRenderState()
	gsSh.ctm = matrix{math.NaN(), 0, 0, math.NaN(), 0, 0}
	rnSh.shadeFunction(&gsSh, Dict{"Domain": Array{0.0, 1.0, 0.0, 1.0}}, &colorSpace{n: 3, family: "DeviceRGB"},
		loadFunction(rSh, Ref{Num: 6}))

	// 3. Halftone Type 16 whose sizes multiply past the int range. Each case
	//    panicked (slice index out of range) when the size check multiplied
	//    before comparing: the wrapped product passed the length check, and
	//    the element index computed from the unwrapped sizes did not fit.
	for _, c := range []struct {
		name string
		ht   Halftone
		x, y int
	}{
		// Width*Height = 2^64 wraps to 0, so the two rectangles "need" 2 bytes;
		// a pixel in the first rectangle then indexes element 20*2^32+10.
		{"first rectangle wraps to zero", Halftone{Type: 16, Width: 1 << 32, Height: 1 << 32, Width2: 1, Height2: 1}, 10, 20},
		// Width2*Height2 = 2^64 wraps to 0; a pixel in the second rectangle
		// indexes element 1+20*2^32+10.
		{"second rectangle wraps to zero", Halftone{Type: 16, Width: 1, Height: 1, Width2: 1 << 32, Height2: 1 << 32}, 11, 20},
		// Width2*Height2 = 2^63 wraps negative and the doubled total wraps to
		// 2; the element index doubles to a negative slice bound.
		{"second rectangle wraps negative", Halftone{Type: 16, Width: 1, Height: 1, Width2: 1 << 62, Height2: 2}, 11, 21},
	} {
		c.ht.Thresholds = []byte{0, 128, 0, 200}
		if v := evalHalftoneThreshold(&c.ht, c.x, c.y, 72, [2]float64{}); v < 0 || v > 1 {
			t.Errorf("%s: threshold %v outside [0,1]", c.name, v)
		}
		_ = screenHalftoneRGB([3]float64{0.5, 0.5, 0.5}, &c.ht, c.x, c.y, 72, [2]float64{})
	}

	// 4. Indexed color space overflow, explicit hival clamping, AND zero-value hival safety.
	idxCS := &colorSpace{
		n:        1,
		family:   "Indexed",
		base:     &colorSpace{n: 3, family: "DeviceRGB"},
		hival:    1,
		hasHival: true,
		indexed:  []byte{255, 0, 0, 0, 255, 0, 0, 0, 255}, // 3 entries, explicit hival=1 -> max is green!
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
	// Zero-value hasHival=false must NOT trap at hival=0!
	idxZero := &colorSpace{
		n:       1,
		family:  "Indexed",
		base:    &colorSpace{n: 3, family: "DeviceRGB"},
		indexed: []byte{255, 0, 0, 0, 255, 0, 0, 0, 255},
	}
	if rgb := idxZero.toRGB([]float64{2}, [3]float64{}); rgb != ([3]float64{0, 0, 1}) {
		t.Errorf("zero-value Indexed(2) = %v, want blue [0 0 1]", rgb)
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

	// Round-trip non-BMP emoji AND an unmapped 256th rune via PDF PageText() & Poppler!
	p := doc.AddPage()
	p.SetFont(t3.Font(), 18)
	p.Text(72, 72, "\U0001F600A\u0300") // \u0300 was dropped past 255 -> maps cleanly to /.notdef (code 0)
	t3PDF := docBytes(t, doc)
	r := NewReaderOrFail(t, t3PDF)
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatalf("PageText: %v", err)
	}
	if !strings.Contains(txt, "\U0001F600A") {
		t.Errorf("Type 3 non-BMP PageText = %q, want %q", txt, "\U0001F600A")
	}
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		tmp := t.TempDir()
		pdfPath := filepath.Join(tmp, "t3.pdf")
		_ = os.WriteFile(pdfPath, t3PDF, 0o600)
		out, err := exec.Command(pdftoppm, "-png", "-r", "72", pdfPath, filepath.Join(tmp, "p")).CombinedOutput()
		if err != nil || strings.Contains(string(out), "Error") {
			t.Errorf("pdftoppm reported error on Type 3 with /.notdef: err=%v out=%s", err, out)
		}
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
	p.AddStamp(220, 100, 24, 12, "CONFIDENTIAL", "Tiny stamp", NoteOptions{Color: RGB(200, 0, 0), Opacity: 1})

	rawPDF := docBytes(t, doc)
	r := NewReaderOrFail(t, rawPDF)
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
	// The tiny 24x12 CONFIDENTIAL stamp: the appearance clips to its box, so a
	// label too big for it would be cut off rather than spill out, and no
	// pixel scan outside the box can tell. What is checked instead is the
	// label itself: set in a size whose width fits inside the border.
	annots, ok := r.resolve(r.pages[0].dict["Annots"]).(Array)
	if !ok || len(annots) < 3 {
		t.Fatalf("expected >= 3 annotations, got %T len=%d", r.resolve(r.pages[0].dict["Annots"]), len(annots))
	}
	stampDict, ok := r.resolve(annots[2]).(Dict)
	if !ok {
		t.Fatalf("tiny stamp annot not a Dict")
	}
	ap, ok := r.resolve(stampDict["AP"]).(Dict)
	if !ok {
		t.Fatalf("tiny stamp missing /AP dict")
	}
	stm, ok := r.resolve(ap["N"]).(*rawStream)
	if !ok {
		t.Fatalf("tiny stamp missing /AP /N stream")
	}
	apData, err := r.decodeStream(stm.dict, stm.data)
	if err != nil {
		t.Fatalf("decode tiny stamp AP: %v", err)
	}
	apStr := string(apData)
	idx := strings.Index(apStr, "/HelvB ")
	if idx < 0 {
		t.Fatalf("tiny stamp AP missing /HelvB Tf: %q", apStr)
	}
	var fs, tx float64
	if _, err := fmt.Sscanf(apStr[idx:], "/HelvB %f Tf", &fs); err != nil || fs <= 0 {
		t.Fatalf("tiny stamp font size = %v (err=%v) in %q", fs, err, apStr)
	}
	if tdAt := strings.Index(apStr[idx:], "rg\n"); tdAt >= 0 {
		fmt.Sscanf(apStr[idx+tdAt+3:], "%f", &tx)
	}
	// The border is drawn 2pt in from each side with a 2pt line: the label
	// must start inside it and end inside it.
	if w := HelveticaBold.TextWidth("CONFIDENTIAL", fs); tx < 2 || tx+w > 24-2+1e-6 {
		t.Errorf("tiny stamp label spans x %.2f..%.2f at %.2fpt, want it inside 2..22 of its 24pt box", tx, tx+w, fs)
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

	// Check each quadrant CENTER has its exact colour (on the old double-scaled
	// buggy code, all 4 quadrant centers sampled clamped yellow (255,255,0)!).
	// Remember PDF/font v=1 is top (yMax) mapped to row 0 (small py), wait:
	// m={0.064, 0, 0, 0.064, 0, 12.8} maps v=0 (yMin=-200) -> py=0 and v=1 (yMax=800) -> py=64,
	// so 1-v=1 (bottom of PNG: blue/yellow) is at py=16 and 1-v=0 (top of PNG: red/green) is at py=48!
	checkPx := func(x, y int, name string, wantR, wantG, wantB bool) {
		c := rn.dst.NRGBAAt(x, y)
		gotR := c.R > 200
		gotG := c.G > 200
		gotB := c.B > 200
		if gotR != wantR || gotG != wantG || gotB != wantB {
			t.Errorf("quadrant %s at (%d,%d) = (%d,%d,%d), want R=%v G=%v B=%v",
				name, x, y, c.R, c.G, c.B, wantR, wantG, wantB)
		}
	}
	checkPx(16, 16, "bottom-left (blue)", false, false, true)
	checkPx(48, 16, "bottom-right (yellow)", true, true, false)
	checkPx(16, 48, "top-left (red)", true, false, false)
	checkPx(48, 48, "top-right (green)", false, true, false)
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

// TestAuditDoSNestedDistinctPatterns verifies that deeply nested distinct
// tiling patterns (P1 -> P2 -> P3) are bounded by the shared per-page work
// budget and finish quickly rather than multiplying work exponentially.
func TestAuditDoSNestedDistinctPatterns(t *testing.T) {
	pat1 := "/Pattern cs /P2 scn 0 0 60 60 re f\n"
	pat2 := "/Pattern cs /P3 scn 0 0 60 60 re f\n"
	pat3 := "1 0 0 rg 0 0 1 1 re f\n"
	pageStm := "/Pattern cs /P1 scn 0 0 60 60 re f\n"

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offs := make(map[int]int)
	addObj := func(num int, body string) {
		offs[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	addObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	addObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	addObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 60 60] /Resources << /Pattern << /P1 5 0 R >> >> /Contents 4 0 R >>")
	addObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(pageStm), pageStm))
	addObj(5, fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 1 1] /XStep 1 /YStep 1 /Resources << /Pattern << /P2 6 0 R >> >> /Length %d >>\nstream\n%sendstream", len(pat1), pat1))
	addObj(6, fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 1 1] /XStep 1 /YStep 1 /Resources << /Pattern << /P3 7 0 R >> >> /Length %d >>\nstream\n%sendstream", len(pat2), pat2))
	addObj(7, fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 1 1] /XStep 1 /YStep 1 /Resources << >> /Length %d >>\nstream\n%sendstream", len(pat3), pat3))
	xref := buf.Len()
	buf.WriteString("xref\n0 8\n0000000000 65535 f \n")
	for i := 1; i <= 7; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 8 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)

	r := NewReaderOrFail(t, buf.Bytes())
	auditFinishes(t, "nested distinct tiling patterns", func() {
		if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
			t.Errorf("RenderPage nested distinct patterns: %v", err)
		}
	})

	// A 600x800 page filled with three levels of distinct patterns whose
	// cells each cover the whole page and overlap ~3,600 times over: the
	// unbudgeted work is 3,600^3 page fills, and even one level took 10 s.
	bigPat1 := "/Pattern cs /P2 scn 0 0 600 800 re f\n"
	bigPat2 := "/Pattern cs /P3 scn 0 0 600 800 re f\n"
	bigPat3 := "0 0 1 rg 0 0 600 800 re f\n"
	bigPage := "/Pattern cs /P1 scn 0 0 600 800 re f\n"
	var bigBuf bytes.Buffer
	bigBuf.WriteString("%PDF-1.7\n")
	bigOffs := make(map[int]int)
	addBig := func(num int, body string) {
		bigOffs[num] = bigBuf.Len()
		fmt.Fprintf(&bigBuf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	addBig(1, "<< /Type /Catalog /Pages 2 0 R >>")
	addBig(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	addBig(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Pattern << /P1 5 0 R >> >> /Contents 4 0 R >>")
	addBig(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(bigPage), bigPage))
	addBig(5, fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 600 800] /XStep 10 /YStep 13 /Resources << /Pattern << /P2 6 0 R >> >> /Length %d >>\nstream\n%sendstream", len(bigPat1), bigPat1))
	addBig(6, fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 600 800] /XStep 10 /YStep 13 /Resources << /Pattern << /P3 7 0 R >> >> /Length %d >>\nstream\n%sendstream", len(bigPat2), bigPat2))
	addBig(7, fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 600 800] /XStep 10 /YStep 13 /Resources << >> /Length %d >>\nstream\n%sendstream", len(bigPat3), bigPat3))
	bigXref := bigBuf.Len()
	bigBuf.WriteString("xref\n0 8\n0000000000 65535 f \n")
	for i := 1; i <= 7; i++ {
		fmt.Fprintf(&bigBuf, "%010d 00000 n \n", bigOffs[i])
	}
	fmt.Fprintf(&bigBuf, "trailer\n<< /Size 8 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", bigXref)

	rBig := NewReaderOrFail(t, bigBuf.Bytes())
	auditFinishes(t, "three levels of overlapping full-page patterns", func() {
		if _, err := rBig.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
			t.Errorf("RenderPage huge overlapping nested patterns: %v", err)
		}
	})
}

// TestAuditUpdateNonZeroGen verifies that incremental updates (both classic
// xref and xref stream — including SetPageRotation and Sign) preserve non-zero
// generation numbers on replaced objects so pages never disappear.
func TestAuditUpdateNonZeroGen(t *testing.T) {
	_, signerCert, signerKey, _, _ := makeLocalSignerAndTSA(t)

	pageStm := "BT /F1 12 Tf 72 720 Td (GenPreserved) Tj ET\n"
	buildNonZeroGenPDF := func(useXrefStream bool) []byte {
		var buf bytes.Buffer
		buf.WriteString("%PDF-1.7\n")
		offs := make(map[int]int)
		gens := map[int]int{1: 2, 2: 1, 3: 3, 4: 4, 5: 1}
		addObj := func(num int, body string) {
			offs[num] = buf.Len()
			fmt.Fprintf(&buf, "%d %d obj\n%s\nendobj\n", num, gens[num], body)
		}
		addObj(1, "<< /Type /Catalog /Pages 2 1 R >>")
		addObj(2, "<< /Type /Pages /Kids [3 3 R] /Count 1 >>")
		addObj(3, "<< /Type /Page /Parent 2 1 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 1 R >> >> /Contents 4 4 R >>")
		addObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(pageStm), pageStm))
		addObj(5, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
		xrefOff := buf.Len()
		if !useXrefStream {
			buf.WriteString("xref\n0 6\n0000000000 65535 f \n")
			for i := 1; i <= 5; i++ {
				fmt.Fprintf(&buf, "%010d %05d n \n", offs[i], gens[i])
			}
			fmt.Fprintf(&buf, "trailer\n<< /Size 6 /Root 1 2 R >>\nstartxref\n%d\n%%%%EOF\n", xrefOff)
		} else {
			var xdata bytes.Buffer
			// obj 0 free
			xdata.Write([]byte{0, 0, 0, 0, 0, 0xFF, 0xFF})
			for i := 1; i <= 5; i++ {
				off := offs[i]
				g := gens[i]
				xdata.Write([]byte{1, byte(off >> 24), byte(off >> 16), byte(off >> 8), byte(off), byte(g >> 8), byte(g)})
			}
			// obj 6 = xref stream itself
			xdata.Write([]byte{1, byte(xrefOff >> 24), byte(xrefOff >> 16), byte(xrefOff >> 8), byte(xrefOff), 0, 0})
			fmt.Fprintf(&buf, "6 0 obj\n<< /Type /XRef /W [1 4 2] /Size 7 /Root 1 2 R /Length %d >>\nstream\n", xdata.Len())
			buf.Write(xdata.Bytes())
			fmt.Fprintf(&buf, "\nendstream\nendobj\nstartxref\n%d\n%%%%EOF\n", xrefOff)
		}
		return buf.Bytes()
	}

	for _, useStream := range []bool{false, true} {
		mode := "classic-xref"
		if useStream {
			mode = "xref-stream"
		}
		t.Run(mode, func(t *testing.T) {
			raw := buildNonZeroGenPDF(useStream)
			r := NewReaderOrFail(t, raw)

			// 1. Rotate page 0 incrementally — page 0 MUST NOT disappear!
			uRot := Update(r)
			if err := uRot.SetPageRotation(0, 90); err != nil {
				t.Fatalf("SetPageRotation: %v", err)
			}
			var rotBuf bytes.Buffer
			if _, err := uRot.WriteTo(&rotBuf); err != nil {
				t.Fatalf("WriteTo rotated: %v", err)
			}
			rRot := NewReaderOrFail(t, rotBuf.Bytes())
			if rRot.NumPages() != 1 {
				t.Fatalf("rotated NumPages = %d, want 1", rRot.NumPages())
			}
			txt, err := rRot.PageText(0)
			if err != nil || !strings.Contains(txt, "GenPreserved") {
				t.Fatalf("rotated PageText = %q (err=%v), want GenPreserved", txt, err)
			}
			if rot := rRot.pages[0].rotate; rot != 90 {
				t.Errorf("rotated page rotate = %d, want 90", rot)
			}

			// 2. Sign the gen != 0 PDF incrementally — catalog & page MUST stay valid and Verify() must pass!
			uSig := Update(r)
			if err := uSig.Sign(SignOptions{Certificate: signerCert, Key: signerKey}); err != nil {
				t.Fatalf("Sign: %v", err)
			}
			var sigBuf bytes.Buffer
			if _, err := uSig.WriteTo(&sigBuf); err != nil {
				t.Fatalf("WriteTo signed: %v", err)
			}
			rSig := NewReaderOrFail(t, sigBuf.Bytes())
			if rSig.NumPages() != 1 {
				t.Fatalf("signed NumPages = %d, want 1", rSig.NumPages())
			}
			txtSig, err := rSig.PageText(0)
			if err != nil || !strings.Contains(txtSig, "GenPreserved") {
				t.Fatalf("signed PageText = %q (err=%v), want GenPreserved", txtSig, err)
			}
			sigs := rSig.Signatures()
			if len(sigs) != 1 {
				t.Fatalf("signed Signatures = %d, want 1", len(sigs))
			}
			if err := sigs[0].Verify(); err != nil {
				t.Fatalf("signed gen!=0 Verify failed: %v", err)
			}
		})
	}
}

// TestAuditSubsettedFontCoverageAndDeterminism verifies:
//  1. Subsetted fonts whose Coverage Format 2 contains out-of-range GID ranges
//     (>= numGlyphs) preserve exact startCoverageIndex values for subsequent ranges
//     so kerning and ligatures are NOT shifted onto the wrong glyphs.
//  2. Parsing GPOS kerning (multiple lookups + Format 2 class pairs) is 100%
//     deterministic across repeated runs.
func TestAuditSubsettedFontCoverageAndDeterminism(t *testing.T) {
	// 1. Subsetted font with numGlyphs = 50:
	//    Coverage Format 2 has:
	//      Range 0: GID 100..102, startCoverageIndex = 0 (3 glyphs >= numGlyphs!)
	//      Range 1: GID 5..5,     startCoverageIndex = 3 (1 valid subsetted glyph!)
	//    PairPos Format 1 has 4 PairSets:
	//      PairSet[0..2] -> kern with GID 6 = -999 (bogus for GID 5!)
	//      PairSet[3]    -> kern with GID 6 = -75  (true kern for GID 5!)
	var cov bytes.Buffer
	auditPut16(&cov, 2) // Format 2
	auditPut16(&cov, 2) // rangeCount = 2
	auditPut16(&cov, 100)
	auditPut16(&cov, 102)
	auditPut16(&cov, 0) // startCoverageIndex = 0
	auditPut16(&cov, 5)
	auditPut16(&cov, 5)
	auditPut16(&cov, 3) // startCoverageIndex = 3

	// Build PairPos Format 1 subtable:
	// Header: fmt(2)=1, covOff(2), vf1(2)=4(XAdvance), vf2(2)=0, pairSetCount(2)=4, pairSetOff[0..3](8) -> 18 bytes
	// PairSet[0..2] share offset at 18+len(cov), PairSet[3] at 18+len(cov)+6.
	var psSub bytes.Buffer
	covOff := 18
	psBadOff := covOff + cov.Len()
	psGoodOff := psBadOff + 6
	auditPut16(&psSub, 1) // Format 1
	auditPut16(&psSub, uint16(covOff))
	auditPut16(&psSub, 0x0004) // vf1 = XAdvance
	auditPut16(&psSub, 0)      // vf2 = 0
	auditPut16(&psSub, 4)      // pairSetCount = 4
	auditPut16(&psSub, uint16(psBadOff))
	auditPut16(&psSub, uint16(psBadOff))
	auditPut16(&psSub, uint16(psBadOff))
	auditPut16(&psSub, uint16(psGoodOff))
	psSub.Write(cov.Bytes())
	// PairSet bad: 1 pair (gid 6 -> -999)
	badAdv := int16(-999)
	auditPut16(&psSub, 1)
	auditPut16(&psSub, 6)
	auditPut16(&psSub, uint16(badAdv))
	// PairSet good: 1 pair (gid 6 -> -75)
	goodAdv := int16(-75)
	auditPut16(&psSub, 1)
	auditPut16(&psSub, 6)
	auditPut16(&psSub, uint16(goodAdv))

	tfSub := &ttfFont{numGlyphs: 50}
	subKern, ok := parseGPOSPairKern(psSub.Bytes(), 0)
	if !ok {
		t.Fatal("parseGPOSPairKern rejected a valid PairPos Format 1 subtable")
	}
	tfSub.gposKern = []gposKernLookup{{subKern}}
	if got := tfSub.kerning(5, 6); got != -75 {
		t.Errorf("subsetted font GPOS Format 2 kern(5,6) = %d, want -75 (coverage index shifted!)", got)
	}

	// Same check for GSUB LigatureSubst Format 1 with the exact same subsetted Coverage Format 2!
	// Header: fmt(2)=1, covOff(2)=14, ligSetCount(2)=4, ligSetOff[0..3](8) -> 14 bytes
	var ligSub bytes.Buffer
	ligCovOff := 14
	lsBadOff := ligCovOff + cov.Len()
	lsGoodOff := lsBadOff + 10 // 2 + 2 + 6
	auditPut16(&ligSub, 1)
	auditPut16(&ligSub, uint16(ligCovOff))
	auditPut16(&ligSub, 4)
	auditPut16(&ligSub, uint16(lsBadOff))
	auditPut16(&ligSub, uint16(lsBadOff))
	auditPut16(&ligSub, uint16(lsBadOff))
	auditPut16(&ligSub, uint16(lsGoodOff))
	ligSub.Write(cov.Bytes())
	// Bad LigatureSet: ligCount=1, ligOff=4, ligGlyph=40, compCount=2, comp=6
	auditPut16(&ligSub, 1)
	auditPut16(&ligSub, 4)
	auditPut16(&ligSub, 40)
	auditPut16(&ligSub, 2)
	auditPut16(&ligSub, 6)
	// Good LigatureSet: ligCount=1, ligOff=4, ligGlyph=25, compCount=2, comp=6
	auditPut16(&ligSub, 1)
	auditPut16(&ligSub, 4)
	auditPut16(&ligSub, 25)
	auditPut16(&ligSub, 2)
	auditPut16(&ligSub, 6)
	lay := &otLayout{}
	parseGSUBLigatureSubtable(ligSub.Bytes(), 0, lay, newOTParseBudget(50))
	if len(lay.ligatures[5]) != 1 || lay.ligatures[5][0].ligGlyph != 25 {
		t.Errorf("subsetted font GSUB ligature for GID 5 = %+v, want ligGlyph=25", lay.ligatures[5])
	}

	// 2. Reproducibility: build a GPOS table with 8 overlapping 'kern' lookups
	//    where lookup 0..7 assign distinct values to the same pair (1, 2).
	//    Lookup 0 MUST always win in ascending index order across 30 runs!
	makePairSub := func(adv int16) []byte {
		var b bytes.Buffer
		auditPut16(&b, 1)      // fmt 1
		auditPut16(&b, 12)     // covOff
		auditPut16(&b, 0x0004) // vf1 = XAdvance
		auditPut16(&b, 0)      // vf2
		auditPut16(&b, 1)      // pairSetCount
		auditPut16(&b, 18)     // pairSetOff
		auditPut16(&b, 1)      // cov fmt 1
		auditPut16(&b, 1)      // count
		auditPut16(&b, 1)      // gid 1
		auditPut16(&b, 1)      // pairCount
		auditPut16(&b, 2)      // gid 2
		auditPut16(&b, uint16(adv))
		return b.Bytes()
	}
	const nLk = 8
	var fl bytes.Buffer
	auditPut16(&fl, 1) // featureCount = 1
	fl.WriteString("kern")
	auditPut16(&fl, 8) // featureOff = 8
	auditPut16(&fl, 0) // params
	auditPut16(&fl, nLk)
	for i := nLk - 1; i >= 0; i-- { // intentionally reverse order in feature record!
		auditPut16(&fl, uint16(i))
	}
	var ll bytes.Buffer
	auditPut16(&ll, nLk)
	lkBase := 2 + nLk*2
	var lkBodies bytes.Buffer
	for i := 0; i < nLk; i++ {
		auditPut16(&ll, uint16(lkBase+lkBodies.Len()))
		sub := makePairSub(int16(-10 * (i + 1)))
		auditPut16(&lkBodies, 2) // PairPos
		auditPut16(&lkBodies, 0) // flag
		auditPut16(&lkBodies, 1) // subCount
		auditPut16(&lkBodies, 8) // subOff
		lkBodies.Write(sub)
	}
	ll.Write(lkBodies.Bytes())
	var gpos bytes.Buffer
	auditPut16(&gpos, 1)
	auditPut16(&gpos, 0)
	auditPut16(&gpos, 10) // scriptListOff
	auditPut16(&gpos, 12) // featureListOff
	auditPut16(&gpos, uint16(12+fl.Len()))
	auditPut16(&gpos, 0) // scriptCount=0
	gpos.Write(fl.Bytes())
	gpos.Write(ll.Bytes())

	// Every lookup of the feature applies to the pair, in lookup-list order,
	// and their adjustments add up: -10 - 20 - ... - 80 = -360, the same on
	// every run however the feature record orders its lookup indices.
	for run := 0; run < 30; run++ {
		tf := &ttfFont{numGlyphs: 20, tables: map[string][]byte{"GPOS": gpos.Bytes()}}
		tf.parseGPOSKerning(newOTParseBudget(20))
		if len(tf.gposKern) != nLk {
			t.Fatalf("run %d: %d kern lookups, want %d", run, len(tf.gposKern), nLk)
		}
		for i, lk := range tf.gposKern {
			if v, ok := lk[0].adjust(1, 2); !ok || v != -10*(i+1) {
				t.Fatalf("run %d: lookup %d adjust(1,2) = %d,%v, want %d in ascending lookup order", run, i, v, ok, -10*(i+1))
			}
		}
		if got := tf.kerning(1, 2); got != -360 {
			t.Fatalf("run %d: GPOS kern(1,2) = %d, want -360", run, got)
		}
	}
}

// TestAuditSeparationNoneUncoloredPattern verifies that uncoloured tiling
// patterns over [/Pattern [/Separation /None ...]], /None shadings with
// /Background, and ImageMask stencils in /None paint NOTHING (never white).
func TestAuditSeparationNoneUncoloredPattern(t *testing.T) {
	patStm := "0 0 10 10 re f\n"
	// Green background, then:
	// 1. Fill & stroke an uncoloured PaintType 2 pattern with base /Separation /None
	// 2. Paint a /Shading with /ColorSpace /CSNone and /Background [1]
	// 3. Paint an ImageMask stencil while /CSNone is the active fill space
	pageStm := strings.Join([]string{
		"0 1 0 rg 0 0 100 100 re f",
		"/CSPat cs 1 /PUncol scn 5 5 40 40 re f",
		"/CSPat CS 1 /PUncol SCN 6 w 5 5 40 40 re S",
		"/ShNone sh",
		"/CSNone cs 1 scn q 40 0 0 40 50 50 cm /IM1 Do Q",
	}, "\n") + "\n"

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offs := make(map[int]int)
	addObj := func(num int, body string) {
		offs[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	addObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	addObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	addObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /ColorSpace << /CSNone [/Separation /None /DeviceRGB << /FunctionType 2 /Domain [0 1] /C0 [1 0 0] /C1 [0 0 0] /N 1 >>] /CSPat [/Pattern [/Separation /None /DeviceRGB << /FunctionType 2 /Domain [0 1] /C0 [1 0 0] /C1 [0 0 0] /N 1 >>]] >> /Pattern << /PUncol 5 0 R >> /Shading << /ShNone 6 0 R >> /XObject << /IM1 7 0 R >> >> /Contents 4 0 R >>")
	addObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(pageStm), pageStm))
	addObj(5, fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 2 /TilingType 1 /BBox [0 0 10 10] /XStep 10 /YStep 10 /Resources << >> /Length %d >>\nstream\n%sendstream", len(patStm), patStm))
	addObj(6, "<< /ShadingType 2 /ColorSpace [/Separation /None /DeviceRGB << /FunctionType 2 /Domain [0 1] /C0 [1 0 0] /C1 [0 0 0] /N 1 >>] /Coords [0 0 100 100] /Background [1] /Function << /FunctionType 2 /Domain [0 1] /C0 [0] /C1 [1] /N 1 >> >>")
	addObj(7, "<< /Type /XObject /Subtype /Image /Width 1 /Height 1 /BitsPerComponent 1 /ImageMask true /Length 1 >>\nstream\n\x00\nendstream")
	xref := buf.Len()
	buf.WriteString("xref\n0 8\n0000000000 65535 f \n")
	for i := 1; i <= 7; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 8 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)

	r := NewReaderOrFail(t, buf.Bytes())
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			if c.R != 0 || c.G != 255 || c.B != 0 {
				t.Fatalf("/None painted non-green pixel at (%d,%d): got (%d,%d,%d), want (0,255,0)", x, y, c.R, c.G, c.B)
			}
		}
	}
}

// TestAuditVerifyIncrementalChangesRejectsTamperedByteRange verifies that
// VerifyIncrementalChanges validates the ByteRange and returns an error on
// crafted 6-span ByteRanges instead of returning a false all-clear (nil, nil).
func TestAuditVerifyIncrementalChangesRejectsTamperedByteRange(t *testing.T) {
	_, signerCert, signerKey, _, _ := makeLocalSignerAndTSA(t)

	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "Original")
	rBase := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(rBase)
	if err := u.Sign(SignOptions{Certificate: signerCert, Key: signerKey, CertifyPermissions: 1}); err != nil {
		t.Fatal(err)
	}
	var signed bytes.Buffer
	_, _ = u.WriteTo(&signed)
	pdfBytes := signed.Bytes()

	// Patch /ByteRange to a 6-entry array with an unsigned gap.
	brKey := []byte("/ByteRange")
	idx := bytes.Index(pdfBytes, brKey)
	lbr := bytes.IndexByte(pdfBytes[idx:], '[')
	rbr := bytes.IndexByte(pdfBytes[idx+lbr:], ']')
	orig := pdfBytes[idx+lbr : idx+lbr+rbr+1]
	var a, b, c, d int
	fmt.Sscanf(string(orig), "[%d %d %d %d]", &a, &b, &c, &d)
	six := fmt.Sprintf("[%d %d %d %d %d %d]", a, b, c, 1, c+2, d-2)
	patched := append([]byte(nil), pdfBytes...)
	if len(six) <= len(orig) {
		copy(patched[idx+lbr:], six)
		for i := idx + lbr + len(six); i < idx+lbr+rbr+1; i++ {
			patched[i] = ' '
		}
	} else {
		var tmp bytes.Buffer
		tmp.Write(pdfBytes[:idx+lbr])
		tmp.WriteString(six)
		tmp.Write(pdfBytes[idx+lbr+rbr+1:])
		patched = tmp.Bytes()
	}

	rTampered := NewReaderOrFail(t, patched)
	sigs := rTampered.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("expected 1 sig, got %d", len(sigs))
	}
	if _, err := sigs[0].VerifyIncrementalChanges(); err == nil {
		t.Fatal("VerifyIncrementalChanges gave false all-clear on tampered 6-span ByteRange")
	}
}

// TestAuditRepairSixDigitGen verifies that repair.go recovers object headers
// with leading-zero six-digit generation numbers such as "1 000000 obj".
func TestAuditRepairSixDigitGen(t *testing.T) {
	stm := "BT /F1 12 Tf 72 720 Td (SixDigitGenRecovered) Tj ET\n"
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	buf.WriteString("1 000000 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	buf.WriteString("2 000000 obj\n<< /Type /Pages /Kids [3 2 R] /Count 1 >>\nendobj\n")
	buf.WriteString("3 000002 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>\nendobj\n")
	fmt.Fprintf(&buf, "4 000000 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stm), stm)
	buf.WriteString("5 000000 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n")
	buf.WriteString("trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n999999\n%%EOF\n")

	r := NewReaderOrFail(t, buf.Bytes())
	txt, err := r.PageText(0)
	if err != nil || !strings.Contains(txt, "SixDigitGenRecovered") {
		t.Fatalf("repaired 6-digit gen PageText = %q (err=%v), want SixDigitGenRecovered", txt, err)
	}
}
