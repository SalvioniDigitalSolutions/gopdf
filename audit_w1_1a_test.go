package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// countingReaderAt wraps an io.ReaderAt (or sparse backing generator) and
// records total bytes read and the largest single read request.
type countingReaderAt struct {
	fn      func(p []byte, off int64) (int, error)
	maxRead atomic.Int64
	totRead atomic.Int64
	reads   atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.reads.Add(1)
	if int64(len(p)) > c.maxRead.Load() {
		c.maxRead.Store(int64(len(p)))
	}
	n, err := c.fn(p, off)
	c.totRead.Add(int64(n))
	return n, err
}

func w1MakeCert(t *testing.T, tmpl, parent *x509.Certificate, pub any, signer crypto.Signer) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// w1BuildSignedRawPDF builds a signed PDF and returns raw bytes.
func w1BuildSignedPDF(t *testing.T, opts SignOptions) []byte {
	t.Helper()
	doc := New()
	doc.Compress = false
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(60, 80, "Audit W1 1a test document.")
	r, err := NewReader(docBytes(t, doc))
	if err != nil {
		t.Fatal(err)
	}
	u := Update(r)
	if err := u.Sign(opts); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// w1BuildManualPDF constructs a minimal valid PDF with exact xref offsets.
func w1BuildManualPDF(objs map[int]string, rootObj int) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	maxNum := 0
	for n := range objs {
		if n > maxNum {
			maxNum = n
		}
	}
	offs := make(map[int]int, len(objs))
	for i := 1; i <= maxNum; i++ {
		body, ok := objs[i]
		if !ok {
			continue
		}
		offs[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i, body)
	}
	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", maxNum+1)
	for i := 1; i <= maxNum; i++ {
		if off, ok := offs[i]; ok {
			fmt.Fprintf(&buf, "%010d 00000 n \n", off)
		} else {
			buf.WriteString("0000000000 65535 f \n")
		}
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", maxNum+1, rootObj, xrefOff)
	return buf.Bytes()
}

// Finding [0]: ByteRange-to-/Contents decoupling, indirect /Contents, duplicate
// /Contents, whitespace around /Contents, and encrypted PDF compatibility.
func TestAuditW1_1a_Finding0_ByteRangeContentsBinding(t *testing.T) {
	rootCert, signerCert, signerKey, _, _ := makeLocalSignerAndTSA(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	// 1. Decoupled ByteRange pointing at " <313030>" inside page 0 content
	// stream while real CMS is placed in an indirect /Contents 6 0 R object.
	t.Run("IndirectContentsAndPageStreamGap", func(t *testing.T) {
		streamBody := "BT /F1 12 Tf 72 72 Td  <313030> Tj ET"
		brPlaceholder := "[0          0          0          0         ]"
		objs := map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /SigFlags 3 /Fields [5 0 R] >> >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Annots [5 0 R] >>",
			4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(streamBody), streamBody),
			5: "<< /Type /Annot /Subtype /Widget /FT /Sig /T (Sig1) /Rect [0 0 0 0] /V 7 0 R >>",
			7: fmt.Sprintf("<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange %s /Contents 6 0 R >>", brPlaceholder),
		}
		base := w1BuildManualPDF(objs, 1)
		// Locate " <313030>" inside page stream.
		gapIdx := bytes.Index(base, []byte(" <313030>"))
		if gapIdx < 0 {
			t.Fatal("missing gap target")
		}
		gapEnd := gapIdx + len(" <313030>")
		brIdx := bytes.Index(base, []byte(brPlaceholder))
		brText := fmt.Sprintf("[%-10d %-10d %-10d %-10d]", 0, gapIdx, gapEnd, len(base)-gapEnd)
		copy(base[brIdx:], brText)

		// Sign over the fake ByteRange [0..gapIdx, gapEnd..len(base)].
		h := sha256.New()
		h.Write(base[:gapIdx])
		h.Write(base[gapEnd:])
		blob, err := buildCMS(SignOptions{Certificate: signerCert, Key: signerKey}, h.Sum(nil))
		if err != nil {
			t.Fatal(err)
		}
		// Append indirect object 6 holding the real CMS blob.
		prevStartXref := bytes.LastIndex(base, []byte("startxref"))
		prevXrefOff := 0
		fmt.Sscanf(string(base[prevStartXref+len("startxref"):]), "%d", &prevXrefOff)
		var out bytes.Buffer
		out.Write(base)
		obj6Off := out.Len()
		fmt.Fprintf(&out, "6 0 obj\n<%s>\nendobj\n", strings.ToUpper(hex.EncodeToString(blob)))
		xref2 := out.Len()
		fmt.Fprintf(&out, "xref\n6 1\n%010d 00000 n \ntrailer\n<< /Size 8 /Root 1 0 R /Prev %d >>\nstartxref\n%d\n%%%%EOF\n",
			obj6Off, prevXrefOff, xref2)
		pdf := out.Bytes()

		// Mutate <313030> -> <393939> without signing key.
		tampered := bytes.Replace(pdf, []byte("<313030>"), []byte("<393939>"), 1)

		for name, r := range map[string]*Reader{
			"memory": NewReaderOrFail(t, tampered),
			"streaming": func() *Reader {
				rr, err := NewReaderFrom(bytes.NewReader(tampered), int64(len(tampered)))
				if err != nil {
					t.Fatal(err)
				}
				return rr
			}(),
		} {
			sigs := r.Signatures()
			if len(sigs) != 1 {
				t.Fatalf("%s: expected 1 sig, got %d", name, len(sigs))
			}
			if err := sigs[0].Verify(); err == nil {
				t.Errorf("%s: Verify() accepted decoupled ByteRange + indirect /Contents", name)
			}
			if _, err := sigs[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil {
				t.Errorf("%s: VerifyWith() accepted decoupled ByteRange + indirect /Contents", name)
			}
			if _, err := sigs[0].VerifyChain([]*x509.Certificate{rootCert}, nil, time.Now()); err == nil {
				t.Errorf("%s: VerifyChain() accepted decoupled ByteRange + indirect /Contents", name)
			}
			if _, err := sigs[0].VerifyIncrementalChanges(); err == nil {
				t.Errorf("%s: VerifyIncrementalChanges() accepted decoupled ByteRange + indirect /Contents", name)
			}
		}
	})

	// 2. Decoupled ByteRange pointing at "<313030>" (no spaces) in page stream
	// while direct /Contents <realCMS> sits in the signature dictionary.
	t.Run("DirectContentsSmuggling", func(t *testing.T) {
		streamBody := "BT /F1 12 Tf 72 72 Td <313030> Tj ET"
		brPlaceholder := "[0          0          0          0         ]"
		fakeContents := "<" + strings.Repeat("0", 8192) + ">"
		objs := map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /SigFlags 3 /Fields [5 0 R] >> >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Annots [5 0 R] >>",
			4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(streamBody), streamBody),
			5: "<< /Type /Annot /Subtype /Widget /FT /Sig /T (Sig1) /Rect [0 0 0 0] /V 6 0 R >>",
			6: fmt.Sprintf("<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange %s /Contents %s >>", brPlaceholder, fakeContents),
		}
		pdf := w1BuildManualPDF(objs, 1)
		gapIdx := bytes.Index(pdf, []byte("<313030>"))
		gapEnd := gapIdx + len("<313030>")
		brIdx := bytes.Index(pdf, []byte(brPlaceholder))
		brText := fmt.Sprintf("[%-10d %-10d %-10d %-10d]", 0, gapIdx, gapEnd, len(pdf)-gapEnd)
		copy(pdf[brIdx:], brText)

		// Put a real CMS signed over [0..gapIdx, gapEnd..len(pdf)] into /Contents.
		cOpen := bytes.Index(pdf, []byte("/Contents <")) + len("/Contents ")
		h := sha256.New()
		h.Write(pdf[:gapIdx])
		h.Write(pdf[gapEnd:])
		blob, err := buildCMS(SignOptions{Certificate: signerCert, Key: signerKey}, h.Sum(nil))
		if err != nil {
			t.Fatal(err)
		}
		// Even if /Contents itself was covered by ByteRange, re-sign is impossible
		// for attacker, so check that validateByteRange rejects gap != /Contents span directly.
		hexBlob := strings.ToUpper(hex.EncodeToString(blob))
		copy(pdf[cOpen+1:], hexBlob)

		r := NewReaderOrFail(t, pdf)
		if err := r.Signatures()[0].validateByteRange(); err == nil {
			t.Error("validateByteRange accepted ByteRange gap pointing outside /Contents token")
		}
		if err := r.Signatures()[0].Verify(); err == nil {
			t.Error("Verify accepted ByteRange gap pointing outside /Contents token")
		}
	})

	// 3. Space-prefixed gap rejected by validateByteRange & validateByteRangeOnReader.
	t.Run("NoTrimSpaceInValidateByteRange", func(t *testing.T) {
		raw := []byte("0123456789 <ABCD>end")
		if err := validateByteRange(raw, []int{0, 10, 17, 3}); err == nil {
			t.Error("validateByteRange accepted leading whitespace in ByteRange gap")
		}
		rs := &Reader{src: bytes.NewReader(raw), srcSize: int64(len(raw))}
		if err := rs.validateByteRangeOnReader([]int{0, 10, 17, 3}); err == nil {
			t.Error("validateByteRangeOnReader accepted leading whitespace in ByteRange gap")
		}
	})

	// 4. Duplicate /Contents keys in signature dict rejected.
	t.Run("DuplicateContentsRejected", func(t *testing.T) {
		pdf := w1BuildSignedPDF(t, SignOptions{Certificate: signerCert, Key: signerKey})
		// Build a minimal PDF whose sig dict has duplicate /Contents keys.
		objs := map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /SigFlags 3 /Fields [5 0 R] >> >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Annots [5 0 R] >>",
			4: "<< /Length 0 >>\nstream\n\nendstream",
			5: "<< /Type /Annot /Subtype /Widget /FT /Sig /T (Sig1) /Rect [0 0 0 0] /V 6 0 R >>",
			6: "<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange [0 10 20 30] /Contents <AABB> /Contents <CCDD> >>",
		}
		_ = pdf
		dupPDF := w1BuildManualPDF(objs, 1)
		r := NewReaderOrFail(t, dupPDF)
		sigs := r.Signatures()
		if len(sigs) != 1 {
			t.Fatalf("got %d sigs", len(sigs))
		}
		if sigs[0].hasContentsSpan {
			t.Error("duplicate /Contents keys should not produce valid contentsSpan")
		}
		if err := sigs[0].Verify(); err == nil {
			t.Error("Verify accepted duplicate /Contents keys")
		}
	})

	// 5. Valid encrypted PDF signature still verifies cleanly (both memory and streaming).
	t.Run("EncryptedValidSignatureStillVerifies", func(t *testing.T) {
		doc := New()
		doc.AddPage().Text(60, 70, "Encrypted signed doc")
		doc.Encrypt("userpass", "ownerpass", AllowAll, AES256)
		r0, err := NewReaderPassword(docBytes(t, doc), "userpass")
		if err != nil {
			t.Fatal(err)
		}
		u := Update(r0)
		if err := u.Sign(SignOptions{Certificate: signerCert, Key: signerKey}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatal(err)
		}
		rMem, err := NewReaderPassword(out.Bytes(), "userpass")
		if err != nil {
			t.Fatal(err)
		}
		if err := rMem.Signatures()[0].Verify(); err != nil {
			t.Fatalf("encrypted memory Verify(): %v", err)
		}
		if _, err := rMem.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil {
			t.Fatalf("encrypted memory VerifyWith(): %v", err)
		}
		rStm, err := NewReaderFromPassword(bytes.NewReader(out.Bytes()), int64(out.Len()), "userpass")
		if err != nil {
			t.Fatal(err)
		}
		if err := rStm.Signatures()[0].Verify(); err != nil {
			t.Fatalf("encrypted streaming Verify(): %v", err)
		}
	})
}

// Finding [1]: TSA EKU enforcement in VerifyTimestampWith & VerifyTimestampChain.
func TestAuditW1_1a_Finding1_TimestampEKUEnforcement(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "EKU Root CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	rootCert := w1MakeCert(t, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	signerKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	signerCert := w1MakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "Doc Signer"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection},
	}, rootCert, &signerKey.PublicKey, rootKey)

	makeLeaf := func(serial int64, cn string, ekus []x509.ExtKeyUsage) (*x509.Certificate, *ecdsa.PrivateKey) {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		c := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: cn},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: ekus,
		}, rootCert, &k.PublicKey, rootKey)
		return c, k
	}

	serverCert, serverKey := makeLeaf(10, "TLS Server", []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	anyEKUCert, anyEKUKey := makeLeaf(11, "AnyEKU Leaf", []x509.ExtKeyUsage{x509.ExtKeyUsageAny})
	noEKUCert, noEKUKey := makeLeaf(12, "NoEKU Leaf", nil)
	validTSACert, validTSAKey := makeLeaf(13, "Valid TSA", []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping})

	// Intermediate restricted to ServerAuth issuing a TSA cert.
	badInterKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	badInterCert := w1MakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(14), Subject: pkix.Name{CommonName: "ServerAuth-Only Inter"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, rootCert, &badInterKey.PublicKey, rootKey)
	underBadInterKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	underBadInterCert := w1MakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(15), Subject: pkix.Name{CommonName: "TSA Under Bad Inter"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
	}, badInterCert, &underBadInterKey.PublicKey, badInterKey)

	cases := []struct {
		name     string
		cert     *x509.Certificate
		key      crypto.Signer
		chain    []*x509.Certificate
		wantPass bool
	}{
		{"ServerAuthOnly", serverCert, serverKey, nil, false},
		{"DocSignerEmailProtection", signerCert, signerKey, nil, false},
		{"ExtKeyUsageAnyLeaf", anyEKUCert, anyEKUKey, nil, false},
		{"NoEKUStandardLeaf", noEKUCert, noEKUKey, nil, false},
		{"ServerAuthConstrainedInter", underBadInterCert, underBadInterKey, []*x509.Certificate{badInterCert}, false},
		{"ValidTSACert", validTSACert, validTSAKey, nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pdf := w1BuildSignedPDF(t, SignOptions{
				Certificate:   signerCert,
				Key:           signerKey,
				ReservedBytes: 16384,
				TimestampFunc: func(sig []byte) ([]byte, error) {
					return BuildTimestampToken(LocalTimestampOptions{
						Certificate: tc.cert, Key: tc.key, Chain: tc.chain, GenTime: now,
					}, sig)
				},
			})
			sig := NewReaderOrFail(t, pdf).Signatures()[0]
			_, errWith := sig.VerifyTimestampWith(x509.VerifyOptions{Roots: roots, CurrentTime: now})
			_, errChain := sig.VerifyTimestampChain([]*x509.Certificate{rootCert}, nil, now)
			if tc.wantPass {
				if errWith != nil {
					t.Errorf("VerifyTimestampWith failed on valid TSA: %v", errWith)
				}
				if errChain != nil {
					t.Errorf("VerifyTimestampChain failed on valid TSA: %v", errChain)
				}
			} else {
				if errWith == nil {
					t.Errorf("VerifyTimestampWith accepted %s as TSA", tc.name)
				}
				if errChain == nil {
					t.Errorf("VerifyTimestampChain accepted %s as TSA", tc.name)
				}
			}
		})
	}
}

// Findings [2], [155], [157]: X.509 constraint enforcement & O(k!) DFS DoS
// protection in verifyCertChainCompat / verifyCertSignatureCompat / VerifyChain.
func TestAuditW1_1a_Findings2_155_157_CertChainConstraintsAndDFS(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	// 1. Nil entries in roots/intermediates must not panic.
	t.Run("NilGuards", func(t *testing.T) {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "NilGuard"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature,
		}
		leaf := w1MakeCert(t, tmpl, tmpl, &k.PublicKey, k)
		if _, err := verifyCertChainCompat(leaf, []*x509.Certificate{nil}, []*x509.Certificate{nil}, now); err == nil {
			t.Error("verifyCertChainCompat accepted nil-only roots")
		}
	})

	// 2. X.509 constraints: MaxPathLenZero, missing KeyUsageCertSign, non-CA root,
	//    UnhandledCriticalExtensions, NameConstraints, SHA-1, TBS/outer sigAlg mismatch.
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Std Root"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	rootCert := w1MakeCert(t, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)

	t.Run("MaxPathLenZero", func(t *testing.T) {
		rk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		rt := &x509.Certificate{
			SerialNumber: big.NewInt(10), Subject: pkix.Name{CommonName: "PathLen0 Root"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true, MaxPathLen: 0, MaxPathLenZero: true,
			KeyUsage: x509.KeyUsageCertSign,
		}
		rc := w1MakeCert(t, rt, rt, &rk.PublicKey, rk)
		ik, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		ic := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(11), Subject: pkix.Name{CommonName: "Disallowed Inter"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		}, rc, &ik.PublicKey, rk)
		lk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		lc := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(12), Subject: pkix.Name{CommonName: "Leaf"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature,
		}, ic, &lk.PublicKey, ik)
		if _, err := verifyCertChainCompat(lc, []*x509.Certificate{rc}, []*x509.Certificate{ic}, now); err == nil {
			t.Error("verifyCertChainCompat bypassed MaxPathLenZero")
		}
	})

	t.Run("MissingKeyUsageCertSign", func(t *testing.T) {
		ik, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		ic := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(20), Subject: pkix.Name{CommonName: "NoCertSign Inter"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		}, rootCert, &ik.PublicKey, rootKey)
		lk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		lc := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(21), Subject: pkix.Name{CommonName: "Leaf"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature,
		}, ic, &lk.PublicKey, ik)
		if err := verifyCertSignatureCompat(lc, ic); err == nil {
			t.Error("verifyCertSignatureCompat bypassed missing KeyUsageCertSign")
		}
		if _, err := verifyCertChainCompat(lc, []*x509.Certificate{rootCert}, []*x509.Certificate{ic}, now); err == nil {
			t.Error("verifyCertChainCompat bypassed missing KeyUsageCertSign")
		}
	})

	t.Run("PinnedNonCARootCannotSignChild", func(t *testing.T) {
		nonCAKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		nonCATmpl := &x509.Certificate{
			SerialNumber: big.NewInt(30), Subject: pkix.Name{CommonName: "Pinned Non-CA Leaf"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			IsCA: false, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		}
		nonCACert := w1MakeCert(t, nonCATmpl, nonCATmpl, &nonCAKey.PublicKey, nonCAKey)
		forgedKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		forgedCert := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(31), Subject: pkix.Name{CommonName: "Forged Child"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature,
		}, nonCACert, &forgedKey.PublicKey, nonCAKey)
		if _, err := verifyCertChainCompat(forgedCert, []*x509.Certificate{nonCACert}, nil, now); err == nil {
			t.Error("verifyCertChainCompat allowed pinned non-CA root to sign a forged child")
		}
		// Self-pinned itself must still work.
		if _, err := verifyCertChainCompat(nonCACert, []*x509.Certificate{nonCACert}, nil, now); err != nil {
			t.Errorf("self-pinned cert failed: %v", err)
		}
	})

	t.Run("UnhandledCriticalExtension", func(t *testing.T) {
		lk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		lc := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(40), Subject: pkix.Name{CommonName: "CriticalExt Leaf"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature,
			ExtraExtensions: []pkix.Extension{{
				Id: asn1.ObjectIdentifier{1, 2, 3, 4, 555, 1}, Critical: true, Value: []byte{0x05, 0x00},
			}},
		}, rootCert, &lk.PublicKey, rootKey)
		if _, err := verifyCertChainCompat(lc, []*x509.Certificate{rootCert}, nil, now); err == nil {
			t.Error("verifyCertChainCompat bypassed unhandled critical extension")
		}
	})

	t.Run("NameConstraintsAndSHA1", func(t *testing.T) {
		ncKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		ncTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(50), Subject: pkix.Name{CommonName: "NC Root"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
			PermittedDNSDomainsCritical: true,
			PermittedDNSDomains:         []string{"good.example"},
		}
		ncRoot := w1MakeCert(t, ncTmpl, ncTmpl, &ncKey.PublicKey, ncKey)
		badKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		badLeaf := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(51), Subject: pkix.Name{CommonName: "Evil"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, DNSNames: []string{"evil.example"},
		}, ncRoot, &badKey.PublicKey, ncKey)
		if _, err := verifyCertChainCompat(badLeaf, []*x509.Certificate{ncRoot}, nil, now); err == nil {
			t.Error("verifyCertChainCompat bypassed NameConstraints (standard)")
		}
		// Force custom ISO/TS 32002 path by including an unrelated ISO/TS 32002 intermediate!
		isoKey, _ := GenerateISO32002Key(CurveSecp256k1)
		isoDummy, _ := BuildISO32002CACertificate("ISO Dummy", isoKey, 24*time.Hour)
		if _, err := verifyCertChainCompat(badLeaf, []*x509.Certificate{ncRoot}, []*x509.Certificate{isoDummy}, now); err == nil {
			t.Error("verifyCertChainCompat bypassed NameConstraints (compat DFS path)")
		}

		// SHA-1 signed leaf must be rejected on both paths.
		sha1Leaf := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(52), Subject: pkix.Name{CommonName: "SHA1 Leaf"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage:           x509.KeyUsageDigitalSignature,
			SignatureAlgorithm: x509.ECDSAWithSHA1,
		}, rootCert, &badKey.PublicKey, rootKey)
		if err := verifyCertSignatureCompat(sha1Leaf, rootCert); err == nil {
			t.Error("verifyCertSignatureCompat accepted SHA-1 certificate signature")
		}
		if _, err := verifyCertChainCompat(sha1Leaf, []*x509.Certificate{rootCert}, []*x509.Certificate{isoDummy}, now); err == nil {
			t.Error("verifyCertChainCompat accepted SHA-1 certificate signature")
		}
	})

	// 3. O(k!) DFS DoS regression: 20 mutually-valid CA certs sharing Subject DN
	// and public key (varying SerialNumber) embedded in CMS/DSS must complete
	// promptly without hang or OOM for both Ed25519 and ISO/TS 32002 secp256k1.
	t.Run("FactorialDFSDoSBounded", func(t *testing.T) {
		// Standard Ed25519 case (k=20).
		edPub, edPriv, _ := ed25519.GenerateKey(rand.Reader)
		var edInters []*x509.Certificate
		for i := 1; i <= 20; i++ {
			tmpl := &x509.Certificate{
				SerialNumber: big.NewInt(int64(100 + i)),
				Subject:      pkix.Name{CommonName: "Loop CA"},
				NotBefore:    now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
				IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
			}
			edInters = append(edInters, w1MakeCert(t, tmpl, tmpl, edPub, edPriv))
		}
		leafPub, _, _ := ed25519.GenerateKey(rand.Reader)
		edLeaf := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(999), Subject: pkix.Name{CommonName: "DoS Leaf"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature,
		}, edInters[0], leafPub, edPriv)
		otherRoot := rootCert
		if _, err := verifyCertChainCompat(edLeaf, []*x509.Certificate{otherRoot}, edInters, now); err == nil {
			t.Error("unexpected success against unrelated root")
		}
		// ISO/TS 32002 secp256k1 case (k=20) hitting custom DFS!
		secpCAKey, _ := GenerateISO32002Key(CurveSecp256k1)
		var secpInters []*x509.Certificate
		for i := 1; i <= 20; i++ {
			c, err := BuildISO32002CACertificate("ISO Loop CA", secpCAKey, 24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			secpInters = append(secpInters, c)
		}
		secpLeafKey, _ := GenerateISO32002Key(CurveSecp256k1)
		secpLeaf, err := BuildISO32002Certificate("ISO DoS Leaf", secpLeafKey, 24*time.Hour, secpInters[0], secpCAKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := verifyCertChainCompat(secpLeaf, []*x509.Certificate{otherRoot}, secpInters, now); err == nil {
			t.Error("unexpected success for ISO loop certs against unrelated root")
		}
		// And with a valid root, chains must be bounded (<= 8, not k!).
		chains, err := verifyCertChainCompat(secpLeaf, []*x509.Certificate{secpInters[0]}, secpInters[1:], now)
		if err != nil || len(chains) == 0 || len(chains) > 8 {
			t.Errorf("bounded valid chains = (len=%d, err=%v), want 1..8", len(chains), err)
		}
	})
}

// buildCustomCRL builds an X.509 v2 CRL signed by any crypto.Signer + sigAlg
// (including ISO/TS 32002 secp256k1/Ed448 and SHA-3 RSA/ECDSA).
func buildCustomCRL(t *testing.T, issuer *x509.Certificate, sigAlg pkix.AlgorithmIdentifier,
	signTBS func(tbs []byte) ([]byte, error), thisUp, nextUp time.Time, revokedSerials ...*big.Int) []byte {
	t.Helper()
	type revEntry struct {
		Serial         *big.Int
		RevocationDate time.Time
	}
	type tbsCertList struct {
		Version             int
		Signature           pkix.AlgorithmIdentifier
		Issuer              asn1.RawValue
		ThisUpdate          time.Time
		NextUpdate          time.Time  `asn1:"optional"`
		RevokedCertificates []revEntry `asn1:"optional"`
	}
	var entries []revEntry
	for _, s := range revokedSerials {
		entries = append(entries, revEntry{Serial: s, RevocationDate: thisUp.Add(time.Minute)})
	}
	tbs, err := asn1.Marshal(tbsCertList{
		Version:             1, // v2
		Signature:           sigAlg,
		Issuer:              asn1.RawValue{FullBytes: issuer.RawSubject},
		ThisUpdate:          thisUp,
		NextUpdate:          nextUp,
		RevokedCertificates: entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signTBS(tbs)
	if err != nil {
		t.Fatal(err)
	}
	der, err := asn1.Marshal(struct {
		TBS       asn1.RawValue
		SigAlg    pkix.AlgorithmIdentifier
		Signature asn1.BitString
	}{
		TBS:       asn1.RawValue{FullBytes: tbs},
		SigAlg:    sigAlg,
		Signature: asn1.BitString{Bytes: sig, BitLength: len(sig) * 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// buildDelegatedCertWithISOOrSHA3 builds an X.509 v3 delegated OCSP responder
// certificate signed by an ISO/TS 32002 or SHA-3 CA.
func buildDelegatedOCSPCert(t *testing.T, cn string, pubDER []byte, issuer *x509.Certificate,
	sigAlg pkix.AlgorithmIdentifier, signTBS func(tbs []byte) ([]byte, error), notBefore, notAfter time.Time) *x509.Certificate {
	t.Helper()
	kuVal, _ := asn1.Marshal(asn1.BitString{Bytes: []byte{0x80}, BitLength: 1}) // digitalSignature
	ekuVal, _ := asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 9}})
	subjBytes, _ := asn1.Marshal(pkix.Name{CommonName: cn}.ToRDNSequence())
	type validity struct{ NotBefore, NotAfter time.Time }
	tbs, err := asn1.Marshal(struct {
		Version      int `asn1:"explicit,tag:0"`
		SerialNumber *big.Int
		Signature    pkix.AlgorithmIdentifier
		Issuer       asn1.RawValue
		Validity     validity
		Subject      asn1.RawValue
		SPKI         asn1.RawValue
		Extensions   []pkix.Extension `asn1:"optional,explicit,tag:3"`
	}{
		Version:      2,
		SerialNumber: big.NewInt(777),
		Signature:    sigAlg,
		Issuer:       asn1.RawValue{FullBytes: issuer.RawSubject},
		Validity:     validity{NotBefore: notBefore, NotAfter: notAfter},
		Subject:      asn1.RawValue{FullBytes: subjBytes},
		SPKI:         asn1.RawValue{FullBytes: pubDER},
		Extensions: []pkix.Extension{
			{Id: asn1.ObjectIdentifier{2, 5, 29, 15}, Critical: true, Value: kuVal},
			{Id: asn1.ObjectIdentifier{2, 5, 29, 37}, Value: ekuVal},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signTBS(tbs)
	if err != nil {
		t.Fatal(err)
	}
	der, err := asn1.Marshal(struct {
		TBS       asn1.RawValue
		SigAlg    pkix.AlgorithmIdentifier
		Signature asn1.BitString
	}{
		TBS:       asn1.RawValue{FullBytes: tbs},
		SigAlg:    sigAlg,
		Signature: asn1.BitString{Bytes: sig, BitLength: len(sig) * 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := parseCertificateCompat(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func buildCustomOCSP(t *testing.T, cert, issuer, responder *x509.Certificate, byKey bool,
	respSigAlg pkix.AlgorithmIdentifier, signTBS func([]byte) ([]byte, error),
	embeddedCerts []*x509.Certificate, revoked bool, producedAt, thisUp, nextUp time.Time) []byte {
	t.Helper()
	nameH := sha256.Sum256(issuer.RawSubject)
	var spki struct {
		Alg pkix.AlgorithmIdentifier
		Key asn1.BitString
	}
	_, _ = asn1.Unmarshal(issuer.RawSubjectPublicKeyInfo, &spki)
	keyH := sha256.Sum256(spki.Key.Bytes)

	var rid asn1.RawValue
	if byKey {
		var rspki struct {
			Alg pkix.AlgorithmIdentifier
			Key asn1.BitString
		}
		_, _ = asn1.Unmarshal(responder.RawSubjectPublicKeyInfo, &rspki)
		rkH := sha1.Sum(rspki.Key.Bytes)
		oct, _ := asn1.Marshal(rkH[:])
		rid = asn1.RawValue{FullBytes: append(derHeader(0xA2, len(oct)), oct...)}
	} else {
		rid = asn1.RawValue{FullBytes: append(derHeader(0xA1, len(responder.RawSubject)), responder.RawSubject...)}
	}
	var statusRaw asn1.RawValue
	if revoked {
		revBytes, _ := asn1.Marshal(ocspRevokedInfo{RevocationTime: thisUp})
		revBytes[0] = 0xA1
		statusRaw = asn1.RawValue{FullBytes: revBytes}
	} else {
		statusRaw = asn1.RawValue{FullBytes: []byte{0x80, 0x00}}
	}
	tbs, err := asn1.Marshal(ocspTBSResponseData{
		ResponderID: rid,
		ProducedAt:  producedAt.UTC(),
		Responses: []ocspSingleResponse{{
			CertID: ocspCertID{
				HashAlgorithm:  pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
				IssuerNameHash: nameH[:],
				IssuerKeyHash:  keyH[:],
				SerialNumber:   cert.SerialNumber,
			},
			CertStatus: statusRaw,
			ThisUpdate: thisUp.UTC(),
			NextUpdate: nextUp.UTC(),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signTBS(tbs)
	if err != nil {
		t.Fatal(err)
	}
	var rawCerts []asn1.RawValue
	for _, c := range embeddedCerts {
		rawCerts = append(rawCerts, asn1.RawValue{FullBytes: c.Raw})
	}
	basicDER, err := asn1.Marshal(ocspBasicResponse{
		TBSResponseData:    asn1.RawValue{FullBytes: tbs},
		SignatureAlgorithm: respSigAlg,
		Signature:          asn1.BitString{Bytes: sig, BitLength: len(sig) * 8},
		Certs:              rawCerts,
	})
	if err != nil {
		t.Fatal(err)
	}
	respDER, err := asn1.Marshal(ocspResponse{
		Status:        0,
		ResponseBytes: ocspResponseBytes{ResponseType: oidOCSPBasic, Response: basicDER},
	})
	if err != nil {
		t.Fatal(err)
	}
	return respDER
}

// Finding [3]: CRLs and delegated OCSP responders signed by ISO/TS 32002 or SHA-3 CAs.
func TestAuditW1_1a_Finding3_ISO32002AndSHA3Revocation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	// 1. ISO/TS 32002 secp256k1 & Ed448 CA CRLs + delegated OCSP responders.
	for _, curve := range []ISO32002Curve{CurveSecp256k1, CurveEd448} {
		t.Run(fmt.Sprintf("ISO32002_Curve_%d", curve), func(t *testing.T) {
			caKey, _ := GenerateISO32002Key(curve)
			caCert, err := BuildISO32002CACertificate("ISO Rev CA", caKey, 24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			leafKey, _ := GenerateISO32002Key(curve)
			leafCert, err := BuildISO32002Certificate("ISO Rev Leaf", leafKey, 24*time.Hour, caCert, caKey)
			if err != nil {
				t.Fatal(err)
			}
			pdf := w1BuildSignedPDF(t, SignOptions{Certificate: leafCert, Key: leafKey})

			var caSigAlg pkix.AlgorithmIdentifier
			var caSign func([]byte) ([]byte, error)
			if curve == CurveEd448 {
				caSigAlg = pkix.AlgorithmIdentifier{Algorithm: oidEd448}
				caSign = func(tbs []byte) ([]byte, error) { return caKey.Sign(rand.Reader, tbs, crypto.Hash(0)) }
			} else {
				caSigAlg = pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256}
				caSign = func(tbs []byte) ([]byte, error) {
					h := sha256.Sum256(tbs)
					return caKey.Sign(rand.Reader, h[:], crypto.SHA256)
				}
			}

			// 1a. Revoking CRL in /DSS -> VerifyChain MUST reject with ErrCertificateRevoked!
			revCRL := buildCustomCRL(t, caCert, caSigAlg, caSign, now.Add(-time.Hour), now.Add(24*time.Hour), leafCert.SerialNumber)
			uRev := Update(NewReaderOrFail(t, pdf))
			if err := uRev.AddDSS(DSSData{CRLs: [][]byte{revCRL}}); err != nil {
				t.Fatal(err)
			}
			var revBuf bytes.Buffer
			if _, err := uRev.WriteTo(&revBuf); err != nil {
				t.Fatal(err)
			}
			rRev := NewReaderOrFail(t, revBuf.Bytes())
			if _, err := rRev.Signatures()[0].VerifyChain([]*x509.Certificate{caCert}, nil, now); !errors.Is(err, ErrCertificateRevoked) {
				t.Fatalf("VerifyChain with ISO/TS 32002 revoking CRL = %v, want ErrCertificateRevoked", err)
			}

			// 1b. Clean CRL -> CheckRevocation == RevocationGood!
			cleanCRL := buildCustomCRL(t, caCert, caSigAlg, caSign, now.Add(-time.Hour), now.Add(24*time.Hour))
			uClean := Update(NewReaderOrFail(t, pdf))
			_ = uClean.AddDSS(DSSData{CRLs: [][]byte{cleanCRL}})
			var cleanBuf bytes.Buffer
			_, _ = uClean.WriteTo(&cleanBuf)
			rClean := NewReaderOrFail(t, cleanBuf.Bytes())
			chains, err := rClean.Signatures()[0].VerifyChain([]*x509.Certificate{caCert}, nil, now)
			if err != nil {
				t.Fatalf("VerifyChain with clean ISO/TS 32002 CRL: %v", err)
			}
			if st, err := rClean.Signatures()[0].CheckRevocation(chains, now); err != nil || st != RevocationGood {
				t.Errorf("CheckRevocation clean ISO/TS 32002 CRL = (%v, %v), want (good, nil)", st, err)
			}

			// 1c. Delegated OCSP responder issued by ISO/TS 32002 CA -> Revoked!
			respKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			respSPKI, _ := x509.MarshalPKIXPublicKey(&respKey.PublicKey)
			respCert := buildDelegatedOCSPCert(t, "ISO Delegated OCSP", respSPKI, caCert, caSigAlg, caSign, now.Add(-time.Hour), now.Add(24*time.Hour))
			revOCSP := buildCustomOCSP(t, leafCert, caCert, respCert, false,
				pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
				func(tbs []byte) ([]byte, error) {
					h := sha256.Sum256(tbs)
					return ecdsa.SignASN1(rand.Reader, respKey, h[:])
				}, []*x509.Certificate{respCert}, true, now, now.Add(-time.Minute), now.Add(time.Hour))
			uORev := Update(NewReaderOrFail(t, pdf))
			_ = uORev.AddDSS(DSSData{OCSPs: [][]byte{revOCSP}})
			var oRevBuf bytes.Buffer
			_, _ = uORev.WriteTo(&oRevBuf)
			rORev := NewReaderOrFail(t, oRevBuf.Bytes())
			if _, err := rORev.Signatures()[0].VerifyChain([]*x509.Certificate{caCert}, nil, now); !errors.Is(err, ErrCertificateRevoked) {
				t.Fatalf("VerifyChain with ISO/TS 32002 delegated OCSP revoked = %v, want ErrCertificateRevoked", err)
			}
		})
	}

	// 2. SHA-3 CA CRL (RSA SHA3-256).
	t.Run("SHA3_RSA_CA_CRL", func(t *testing.T) {
		caKey, _ := rsa.GenerateKey(rand.Reader, 2048)
		caTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "SHA3 RSA CA"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}
		caCert := w1MakeCert(t, caTmpl, caTmpl, &caKey.PublicKey, caKey)
		leafKey, _ := rsa.GenerateKey(rand.Reader, 2048)
		leafCert := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "SHA3 Leaf"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature,
		}, caCert, &leafKey.PublicKey, caKey)
		pdf := w1BuildSignedPDF(t, SignOptions{Certificate: leafCert, Key: leafKey})
		sha3CRL := buildCustomCRL(t, caCert, pkix.AlgorithmIdentifier{Algorithm: oidSHA3_256WithRSA},
			func(tbs []byte) ([]byte, error) {
				di, err := buildSHA3DigestInfo(crypto.SHA3_256, sumSHA3_256(tbs), false)
				if err != nil {
					return nil, err
				}
				return caKey.Sign(rand.Reader, di, crypto.Hash(0))
			}, now.Add(-time.Hour), now.Add(24*time.Hour), leafCert.SerialNumber)
		u := Update(NewReaderOrFail(t, pdf))
		_ = u.AddDSS(DSSData{CRLs: [][]byte{sha3CRL}})
		var buf bytes.Buffer
		_, _ = u.WriteTo(&buf)
		r := NewReaderOrFail(t, buf.Bytes())
		if _, err := r.Signatures()[0].VerifyChain([]*x509.Certificate{caCert}, nil, now); !errors.Is(err, ErrCertificateRevoked) {
			t.Fatalf("VerifyChain with SHA-3 RSA revoking CRL = %v, want ErrCertificateRevoked", err)
		}
	})
}

// Finding [4]: Expired/future delegated OCSP cert, multi-cert basic.Certs
// ResponderID selection, and per-cert revocation proof on 3-cert chains.
func TestAuditW1_1a_Finding4_OCSPAndChainRevocationBugs(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Rev4 Root"},
		NotBefore: now.Add(-48 * time.Hour), NotAfter: now.Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	rootCert := w1MakeCert(t, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)

	interKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	interCert := w1MakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "Rev4 Inter"},
		NotBefore: now.Add(-48 * time.Hour), NotAfter: now.Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}, rootCert, &interKey.PublicKey, rootKey)

	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafCert := w1MakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "Rev4 Leaf"},
		NotBefore: now.Add(-48 * time.Hour), NotAfter: now.Add(48 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature,
	}, interCert, &leafKey.PublicKey, interKey)

	// 1. Expired & not-yet-valid delegated OCSP responder certs must be rejected.
	t.Run("ExpiredAndFutureDelegatedOCSP", func(t *testing.T) {
		expKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		expCert := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(20), Subject: pkix.Name{CommonName: "Expired OCSP"},
			NotBefore: now.Add(-72 * time.Hour), NotAfter: now.Add(-24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageOCSPSigning},
		}, interCert, &expKey.PublicKey, interKey)
		ocspExp := buildCustomOCSP(t, leafCert, interCert, expCert, false,
			pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
			func(tbs []byte) ([]byte, error) {
				h := sha256.Sum256(tbs)
				return ecdsa.SignASN1(rand.Reader, expKey, h[:])
			},
			[]*x509.Certificate{expCert}, false, now, now.Add(-time.Minute), now.Add(time.Hour))
		if st, _, ok := checkOCSPResponse(ocspExp, leafCert, interCert, now); ok || st == RevocationGood {
			t.Errorf("expired delegated OCSP responder accepted: (%s, %v)", st, ok)
		}

		futKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		futCert := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(21), Subject: pkix.Name{CommonName: "Future OCSP"},
			NotBefore: now.Add(24 * time.Hour), NotAfter: now.Add(72 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageOCSPSigning},
		}, interCert, &futKey.PublicKey, interKey)
		ocspFut := buildCustomOCSP(t, leafCert, interCert, futCert, false,
			pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
			func(tbs []byte) ([]byte, error) {
				h := sha256.Sum256(tbs)
				return ecdsa.SignASN1(rand.Reader, futKey, h[:])
			},
			[]*x509.Certificate{futCert}, false, now, now.Add(-time.Minute), now.Add(time.Hour))
		if st, _, ok := checkOCSPResponse(ocspFut, leafCert, interCert, now); ok || st == RevocationGood {
			t.Errorf("not-yet-valid delegated OCSP responder accepted: (%s, %v)", st, ok)
		}
	})

	// 2. Multi-cert basic.Certs must not drop valid Revoked OCSP response signed by issuer or first cert.
	t.Run("MultiCertBasicCertsPreservesRevoked", func(t *testing.T) {
		decoyKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		decoyCert := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(30), Subject: pkix.Name{CommonName: "Decoy OCSP"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageOCSPSigning},
		}, interCert, &decoyKey.PublicKey, interKey)

		// Issuer-signed Revoked OCSP response with decoyCert stuffed into basic.Certs.
		ocspRevByIssuer := buildCustomOCSP(t, leafCert, interCert, interCert, false,
			pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
			func(tbs []byte) ([]byte, error) {
				h := sha256.Sum256(tbs)
				return ecdsa.SignASN1(rand.Reader, interKey, h[:])
			},
			[]*x509.Certificate{decoyCert}, true, now, now.Add(-time.Minute), now.Add(time.Hour))
		if st, _, ok := checkOCSPResponse(ocspRevByIssuer, leafCert, interCert, now); !ok || st != RevocationRevoked {
			t.Errorf("issuer-signed revoked OCSP with extra cert = (%s, %v), want (revoked, true)", st, ok)
		}

		// Delegated resp1-signed Revoked OCSP (byKey ResponderID!) with decoyCert appended after resp1.
		resp1Key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		resp1Cert := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(31), Subject: pkix.Name{CommonName: "Real OCSP"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageOCSPSigning},
		}, interCert, &resp1Key.PublicKey, interKey)
		ocspRevByResp1 := buildCustomOCSP(t, leafCert, interCert, resp1Cert, true,
			pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
			func(tbs []byte) ([]byte, error) {
				h := sha256.Sum256(tbs)
				return ecdsa.SignASN1(rand.Reader, resp1Key, h[:])
			},
			[]*x509.Certificate{resp1Cert, decoyCert}, true, now, now.Add(-time.Minute), now.Add(time.Hour))
		if st, _, ok := checkOCSPResponse(ocspRevByResp1, leafCert, interCert, now); !ok || st != RevocationRevoked {
			t.Errorf("resp1-signed revoked OCSP (byKey) with decoy cert = (%s, %v), want (revoked, true)", st, ok)
		}
	})

	// 3. 3-cert chain [leaf, inter, root]: fresh root CRL covering only inter
	//    must NOT return RevocationGood when leaf has no revocation data.
	t.Run("ThreeCertChainRequiresAllNonRootProof", func(t *testing.T) {
		pdf := w1BuildSignedPDF(t, SignOptions{Certificate: leafCert, Key: leafKey, Chain: []*x509.Certificate{interCert}})
		rootCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
			Number: big.NewInt(1), ThisUpdate: now.Add(-time.Hour), NextUpdate: now.Add(24 * time.Hour),
		}, rootCert, rootKey)
		if err != nil {
			t.Fatal(err)
		}
		u := Update(NewReaderOrFail(t, pdf))
		_ = u.AddDSS(DSSData{CRLs: [][]byte{rootCRL}})
		var buf bytes.Buffer
		_, _ = u.WriteTo(&buf)
		r := NewReaderOrFail(t, buf.Bytes())
		chains := [][]*x509.Certificate{{leafCert, interCert, rootCert}}
		st, err := r.Signatures()[0].CheckRevocation(chains, now)
		if err != nil || st != RevocationUnknown {
			t.Errorf("3-cert chain with only root CRL = (%s, %v), want (unknown, nil)", st, err)
		}

		// Adding fresh inter CRL covering leaf -> now RevocationGood!
		interCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
			Number: big.NewInt(2), ThisUpdate: now.Add(-time.Hour), NextUpdate: now.Add(24 * time.Hour),
		}, interCert, interKey)
		if err != nil {
			t.Fatal(err)
		}
		u2 := Update(NewReaderOrFail(t, buf.Bytes()))
		_ = u2.AddDSS(DSSData{CRLs: [][]byte{interCRL}})
		var buf2 bytes.Buffer
		_, _ = u2.WriteTo(&buf2)
		r2 := NewReaderOrFail(t, buf2.Bytes())
		st2, err := r2.Signatures()[0].CheckRevocation(chains, now)
		if err != nil || st2 != RevocationGood {
			t.Errorf("3-cert chain with both CRLs = (%s, %v), want (good, nil)", st2, err)
		}

		// Revoking inter while leaf has zero revocation data -> RevocationRevoked!
		rootRevCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
			Number: big.NewInt(3), ThisUpdate: now.Add(-time.Hour), NextUpdate: now.Add(24 * time.Hour),
			RevokedCertificateEntries: []x509.RevocationListEntry{{
				SerialNumber: interCert.SerialNumber, RevocationTime: now.Add(-10 * time.Minute),
			}},
		}, rootCert, rootKey)
		if err != nil {
			t.Fatal(err)
		}
		u3 := Update(NewReaderOrFail(t, pdf))
		_ = u3.AddDSS(DSSData{CRLs: [][]byte{rootRevCRL}})
		var buf3 bytes.Buffer
		_, _ = u3.WriteTo(&buf3)
		r3 := NewReaderOrFail(t, buf3.Bytes())
		if st3, err := r3.Signatures()[0].CheckRevocation(chains, now); st3 != RevocationRevoked || !errors.Is(err, ErrCertificateRevoked) {
			t.Errorf("revoked inter with unchecked leaf = (%s, %v), want (revoked, ErrCertificateRevoked)", st3, err)
		}
	})
}

// Finding [5]: VerifyIncrementalChanges catches deleted locked fields, modified
// page geometry/Resources, orphan widgets, modified/swapped annotations,
// spoofed /Type /DocTimeStamp, and works on encrypted PDFs.
func TestAuditW1_1a_Finding5_VerifyIncrementalChanges(t *testing.T) {
	_, signerCert, signerKey, tsaCert, tsaKey := makeLocalSignerAndTSA(t)

	makeCertifiedDoc := func(pLevel int, encrypt bool) []byte {
		doc := New()
		doc.Compress = false
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(50, 50, "Original Contract")
		_ = p.AddTextField("amount", 50, 90, 120, 20, FieldOptions{Value: "100"})
		_ = p.AddTextField("notes", 50, 130, 120, 20, FieldOptions{Value: "ok"})
		p.AddNote(250, 50, "Original Note", NoteOptions{Author: "Alice"})
		if encrypt {
			doc.Encrypt("user", "owner", AllowAll, AES256)
		}
		var r *Reader
		var err error
		if encrypt {
			r, err = NewReaderPassword(docBytes(t, doc), "user")
		} else {
			r, err = NewReader(docBytes(t, doc))
		}
		if err != nil {
			t.Fatal(err)
		}
		u := Update(r)
		if err := u.Sign(SignOptions{
			Certificate:        signerCert,
			Key:                signerKey,
			CertifyPermissions: pLevel,
			FieldMDP:           &FieldMDP{Action: "Include", Fields: []string{"amount"}},
		}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}

	hasCode := func(viols []MDPViolation, code string) bool {
		for _, v := range viols {
			if v.Code == code {
				return true
			}
		}
		return false
	}

	// 1. Encrypted PDF (password-protected, both memory & streaming) works cleanly!
	t.Run("EncryptedPDF", func(t *testing.T) {
		certEnc := makeCertifiedDoc(2, true)
		rEnc, err := NewReaderPassword(certEnc, "user")
		if err != nil {
			t.Fatal(err)
		}
		uClean := Update(rEnc)
		uClean.SetInfo(Info{Title: "Benign Metadata"})
		var cleanBuf bytes.Buffer
		if _, err := uClean.WriteTo(&cleanBuf); err != nil {
			t.Fatal(err)
		}
		rMem, err := NewReaderPassword(cleanBuf.Bytes(), "user")
		if err != nil {
			t.Fatal(err)
		}
		if viols, err := rMem.Signatures()[0].VerifyIncrementalChanges(); err != nil || len(viols) != 0 {
			t.Fatalf("encrypted memory clean update = (%+v, %v), want clean", viols, err)
		}
		rStm, err := NewReaderFromPassword(bytes.NewReader(cleanBuf.Bytes()), int64(cleanBuf.Len()), "user")
		if err != nil {
			t.Fatal(err)
		}
		if viols, err := rStm.Signatures()[0].VerifyIncrementalChanges(); err != nil || len(viols) != 0 {
			t.Fatalf("encrypted streaming clean update = (%+v, %v), want clean", viols, err)
		}
	})

	// 2. Deleted FieldMDP-locked field under P=2.
	t.Run("DeletedLockedField", func(t *testing.T) {
		base := makeCertifiedDoc(2, false)
		r := NewReaderOrFail(t, base)
		u := Update(r)
		catNum, cat, err := u.catalogForEdit()
		if err != nil {
			t.Fatal(err)
		}
		acro := cloneDict(u.resolveForEdit(cat["AcroForm"]).(Dict))
		fields := u.resolveForEdit(acro["Fields"]).(Array)
		var kept Array
		for _, f := range fields {
			if d, ok := r.resolve(f).(Dict); ok {
				if name, ok := r.resolve(d["T"]).(String); ok && decodeTextString(name) == "amount" {
					continue // delete locked field!
				}
			}
			kept = append(kept, f)
		}
		acro["Fields"] = kept
		cat["AcroForm"] = acro
		u.set(catNum, cat)
		var out bytes.Buffer
		_, _ = u.WriteTo(&out)
		viols, err := NewReaderOrFail(t, out.Bytes()).Signatures()[0].VerifyIncrementalChanges()
		if err != nil {
			t.Fatal(err)
		}
		if !hasCode(viols, "DOCMDP_FIELD_DELETED") || !hasCode(viols, "FIELDMDP_LOCKED_FIELD_DELETED") {
			t.Errorf("expected field deletion violations, got %+v", viols)
		}
	})

	// 3. Modified CropBox / Rotate & modified /Resources (Font/XObject).
	t.Run("PageGeometryAndResourcesModified", func(t *testing.T) {
		base := makeCertifiedDoc(2, false)
		r := NewReaderOrFail(t, base)
		u := Update(r)
		_ = u.SetPageEntry(0, "CropBox", Array{0.0, 0.0, 100.0, 100.0})
		_ = u.SetPageRotation(0, 90)
		var out bytes.Buffer
		_, _ = u.WriteTo(&out)
		viols, err := NewReaderOrFail(t, out.Bytes()).Signatures()[0].VerifyIncrementalChanges()
		if err != nil {
			t.Fatal(err)
		}
		if !hasCode(viols, "PAGE_GEOMETRY_MODIFIED") {
			t.Errorf("expected PAGE_GEOMETRY_MODIFIED, got %+v", viols)
		}

		// Modify page /Resources (swap font dict or add fake Form XObject).
		uRes := Update(NewReaderOrFail(t, base))
		resObj := uRes.AddObject(Dict{
			"Font": Dict{
				"F1": Dict{"Type": Name("Font"), "Subtype": Name("Type1"), "BaseFont": Name("Courier")},
			},
		})
		_ = uRes.SetPageEntry(0, "Resources", resObj)
		var outRes bytes.Buffer
		_, _ = uRes.WriteTo(&outRes)
		violsRes, err := NewReaderOrFail(t, outRes.Bytes()).Signatures()[0].VerifyIncrementalChanges()
		if err != nil {
			t.Fatal(err)
		}
		if !hasCode(violsRes, "PAGE_RESOURCES_MODIFIED") {
			t.Errorf("expected PAGE_RESOURCES_MODIFIED, got %+v", violsRes)
		}
	})

	// 4. Orphan full-page /Subtype /Widget overlay under P=1.
	t.Run("OrphanWidgetOverlay", func(t *testing.T) {
		base := makeCertifiedDoc(1, false)
		r := NewReaderOrFail(t, base)
		u := Update(r)
		apRef := Ref{Num: u.add(&rawStream{
			dict: Dict{"Type": Name("XObject"), "Subtype": Name("Form"), "BBox": Array{0.0, 0.0, 612.0, 792.0}},
			data: []byte("1 1 1 rg 0 0 612 792 re f"),
		})}
		orphanWidget := u.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Widget"),
			"Rect": Array{0.0, 0.0, 612.0, 792.0}, "AP": Dict{"N": apRef},
		})
		oldAnnots, _ := r.resolve(r.pages[0].dict["Annots"]).(Array)
		_ = u.SetPageEntry(0, "Annots", append(append(Array{}, oldAnnots...), orphanWidget))
		var out bytes.Buffer
		_, _ = u.WriteTo(&out)
		viols, err := NewReaderOrFail(t, out.Bytes()).Signatures()[0].VerifyIncrementalChanges()
		if err != nil {
			t.Fatal(err)
		}
		if !hasCode(viols, "ORPHAN_WIDGET_ADDED") {
			t.Errorf("expected ORPHAN_WIDGET_ADDED, got %+v", viols)
		}
	})

	// 5. Swapping/modifying non-widget annotation (same count = 1) under P=2.
	t.Run("ModifiedNonWidgetAnnotationSameCount", func(t *testing.T) {
		base := makeCertifiedDoc(2, false)
		r := NewReaderOrFail(t, base)
		u := Update(r)
		oldAnnots, _ := r.resolve(r.pages[0].dict["Annots"]).(Array)
		var newAnnots Array
		for _, a := range oldAnnots {
			d, ok := r.resolve(a).(Dict)
			if ok && r.resolve(d["Subtype"]) == Name("Text") {
				// Replace existing note 1-for-1 with mutated contents!
				mutated := cloneDict(d)
				mutated["Contents"] = String("TAMPERED NOTE")
				newAnnots = append(newAnnots, u.AddObject(mutated))
			} else {
				newAnnots = append(newAnnots, a)
			}
		}
		_ = u.SetPageEntry(0, "Annots", newAnnots)
		var out bytes.Buffer
		_, _ = u.WriteTo(&out)
		viols, err := NewReaderOrFail(t, out.Bytes()).Signatures()[0].VerifyIncrementalChanges()
		if err != nil {
			t.Fatal(err)
		}
		if !hasCode(viols, "DOCMDP_ANNOTATIONS_CHANGED") {
			t.Errorf("expected DOCMDP_ANNOTATIONS_CHANGED on swapped note, got %+v", viols)
		}
	})

	// 6. Spoofed /Type /DocTimeStamp with /SubFilter /adbe.pkcs7.detached under P=1.
	t.Run("SpoofedDocTimeStampTypeUnderP1", func(t *testing.T) {
		base := makeCertifiedDoc(1, false)
		r := NewReaderOrFail(t, base)
		u := Update(r)
		spoofVal := u.AddObject(Dict{
			"Type": Name("DocTimeStamp"), "Filter": Name("Adobe.PPKLite"),
			"SubFilter": Name("adbe.pkcs7.detached"),
			"ByteRange": Array{int64(0), int64(10), int64(20), int64(10)},
			"Contents":  String("deadbeef"),
		})
		spoofField := u.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Widget"),
			"FT": Name("Sig"), "T": String("SpoofTS"),
			"V": spoofVal, "Rect": Array{0.0, 0.0, 0.0, 0.0},
		})
		catNum, cat, _ := u.catalogForEdit()
		acro := cloneDict(u.resolveForEdit(cat["AcroForm"]).(Dict))
		flds, _ := u.resolveForEdit(acro["Fields"]).(Array)
		acro["Fields"] = append(append(Array{}, flds...), spoofField)
		cat["AcroForm"] = acro
		u.set(catNum, cat)
		var out bytes.Buffer
		_, _ = u.WriteTo(&out)
		rOut := NewReaderOrFail(t, out.Bytes())
		for _, sig := range rOut.Signatures() {
			if sig.Field == "SpoofTS" && sig.IsDocumentTimestamp {
				t.Error("spoofed /Type /DocTimeStamp with /SubFilter /adbe.pkcs7.detached marked IsDocumentTimestamp=true")
			}
		}
		viols, err := rOut.Signatures()[0].VerifyIncrementalChanges()
		if err != nil {
			t.Fatal(err)
		}
		if !hasCode(viols, "DOCMDP_P1_SIGNATURE_ADDED") {
			t.Errorf("expected DOCMDP_P1_SIGNATURE_ADDED on spoofed DocTimeStamp, got %+v", viols)
		}

		// Real invisible DocTimeStamp under P=1 MUST report 0 violations!
		uReal := Update(NewReaderOrFail(t, base))
		if err := uReal.AddDocumentTimestamp(DocumentTimestampOptions{
			LocalTSA: &LocalTimestampOptions{Certificate: tsaCert, Key: tsaKey},
		}); err != nil {
			t.Fatal(err)
		}
		var realBuf bytes.Buffer
		if _, err := uReal.WriteTo(&realBuf); err != nil {
			t.Fatal(err)
		}
		rReal := NewReaderOrFail(t, realBuf.Bytes())
		for _, sig := range rReal.Signatures() {
			if sig.Certified {
				if v, err := sig.VerifyIncrementalChanges(); err != nil || len(v) != 0 {
					t.Errorf("legitimate invisible DocTimeStamp under P=1 reported violations: (%+v, %v)", v, err)
				}
			}
		}
	})
}

// Finding [6]: Signature.VerifyChain on ETSI.RFC3161 DocTimeStamps, plus /DSS
// intermediates and CheckRevocation in VerifyTimestampWith / VerifyTimestampChain.
func TestAuditW1_1a_Finding6_DocTSVerifyChainAndTSARevocation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "TSA Root CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	rootCert := w1MakeCert(t, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	interKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	interCert := w1MakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "TSA Inter CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}, rootCert, &interKey.PublicKey, rootKey)

	tsaKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tsaCert := w1MakeCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "Offline TSA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
	}, interCert, &tsaKey.PublicKey, interKey)

	// Build PDF with DocTimeStamp omitting interCert from the token itself,
	// supplying interCert ONLY via /DSS!
	doc := New()
	doc.AddPage().Text(72, 72, "DocTS test")
	u := Update(NewReaderOrFail(t, docBytes(t, doc)))
	if err := u.AddDSS(DSSData{Certs: [][]byte{interCert.Raw}}); err != nil {
		t.Fatal(err)
	}
	if err := u.AddDocumentTimestamp(DocumentTimestampOptions{
		LocalTSA: &LocalTimestampOptions{Certificate: tsaCert, Key: tsaKey, GenTime: now},
	}); err != nil {
		t.Fatal(err)
	}
	var lta bytes.Buffer
	if _, err := u.WriteTo(&lta); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, lta.Bytes())
	docTS := r.Signatures()[0]

	if _, err := docTS.VerifyWith(x509.VerifyOptions{Roots: roots, CurrentTime: now}); err != nil {
		t.Fatalf("docTS.VerifyWith with /DSS intermediate failed: %v", err)
	}
	if _, err := docTS.VerifyChain([]*x509.Certificate{rootCert}, nil, now); err != nil {
		t.Fatalf("docTS.VerifyChain failed: %v", err)
	}
	if _, err := docTS.VerifyTimestampWith(x509.VerifyOptions{Roots: roots, CurrentTime: now}); err != nil {
		t.Fatalf("docTS.VerifyTimestampWith with /DSS intermediate failed: %v", err)
	}
	if _, err := docTS.VerifyTimestampChain([]*x509.Certificate{rootCert}, nil, now); err != nil {
		t.Fatalf("docTS.VerifyTimestampChain with /DSS intermediate failed: %v", err)
	}

	// Now revoke tsaCert in /DSS CRL -> ALL FOUR verification APIs must reject!
	revCRL, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number: big.NewInt(1), ThisUpdate: now.Add(-time.Hour), NextUpdate: now.Add(24 * time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{
			SerialNumber: tsaCert.SerialNumber, RevocationTime: now.Add(-10 * time.Minute),
		}},
	}, interCert, interKey)
	if err != nil {
		t.Fatal(err)
	}
	uRev := Update(r)
	if err := uRev.AddDSS(DSSData{CRLs: [][]byte{revCRL}}); err != nil {
		t.Fatal(err)
	}
	var revBuf bytes.Buffer
	_, _ = uRev.WriteTo(&revBuf)
	docTSRev := NewReaderOrFail(t, revBuf.Bytes()).Signatures()[0]

	if _, err := docTSRev.VerifyWith(x509.VerifyOptions{Roots: roots, CurrentTime: now}); !errors.Is(err, ErrCertificateRevoked) {
		t.Errorf("docTS.VerifyWith on revoked TSA = %v, want ErrCertificateRevoked", err)
	}
	if _, err := docTSRev.VerifyChain([]*x509.Certificate{rootCert}, nil, now); !errors.Is(err, ErrCertificateRevoked) {
		t.Errorf("docTS.VerifyChain on revoked TSA = %v, want ErrCertificateRevoked", err)
	}
	if _, err := docTSRev.VerifyTimestampWith(x509.VerifyOptions{Roots: roots, CurrentTime: now}); !errors.Is(err, ErrCertificateRevoked) {
		t.Errorf("docTS.VerifyTimestampWith on revoked TSA = %v, want ErrCertificateRevoked", err)
	}
	if _, err := docTSRev.VerifyTimestampChain([]*x509.Certificate{rootCert}, nil, now); !errors.Is(err, ErrCertificateRevoked) {
		t.Errorf("docTS.VerifyTimestampChain on revoked TSA = %v, want ErrCertificateRevoked", err)
	}
}

// Finding [7]: cmsDigestHash no longer aliases oidSHAKE256 to crypto.SHA512.
func TestAuditW1_1a_Finding7_SHAKE256NoAlias(t *testing.T) {
	h, newFn, err := cmsDigestHash(oidSHAKE256)
	if err != nil {
		t.Fatalf("cmsDigestHash(oidSHAKE256): %v", err)
	}
	if h != 0 {
		t.Errorf("cmsDigestHash(oidSHAKE256) returned hash=%v, want 0 (must not alias SHA512)", h)
	}
	if newFn == nil {
		t.Fatal("cmsDigestHash(oidSHAKE256) returned nil hash constructor")
	}

	// ESSCertIDv2 with oidSHAKE256: true SHAKE256-64 must pass; SHA-512 must fail!
	cert, key := testSigner(t, "SHAKE256 ESS Signer")
	sh := newSHAKE256_64()
	sh.Write(cert.Raw)
	shakeDigest := sh.Sum(nil)
	sha512Digest := hashBytes(crypto.SHA512, cert.Raw)

	buildSCV2 := func(certHash []byte) []byte {
		ess, err := asn1.Marshal(struct {
			HashAlg  pkix.AlgorithmIdentifier
			CertHash []byte
		}{
			HashAlg:  pkix.AlgorithmIdentifier{Algorithm: oidSHAKE256},
			CertHash: certHash,
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := asn1.Marshal(struct{ Certs []asn1.RawValue }{
			Certs: []asn1.RawValue{{FullBytes: ess}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if err := verifySigningCertificateV2Attr(buildSCV2(shakeDigest), cert); err != nil {
		t.Errorf("verifySigningCertificateV2Attr rejected valid SHAKE256 digest: %v", err)
	}
	if err := verifySigningCertificateV2Attr(buildSCV2(sha512Digest), cert); !errors.Is(err, ErrSigningCertMismatch) {
		t.Errorf("verifySigningCertificateV2Attr accepted SHA-512 labeled as SHAKE256: %v", err)
	}

	// Algorithm confusion: DigestAlgorithm=oidSHAKE256 (digestHash=0) MUST be
	// rejected for RSA PKCS#1 v1.5, RSA-PSS, ECDSA, and Ed25519!
	rsaKey := key.(*rsa.PrivateKey)
	sig512, _ := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA512, sha512Digest)
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidSHA512WithRSA}, 0, sha512Digest, nil, sig512); err == nil {
		t.Error("verifyCMSSignature accepted digestHash=0 (SHAKE256) with oidSHA512WithRSA")
	}
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidRSA}, 0, sha512Digest, nil, sig512); err == nil {
		t.Error("verifyCMSSignature accepted digestHash=0 (SHAKE256) with oidRSA")
	}
	pssP, _ := asn1.Marshal(rsassaPSSParams{HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHAKE256}, SaltLength: 64})
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: pssP}}, 0, shakeDigest, nil, sig512); err == nil {
		t.Error("verifyCMSSignature accepted oidSHAKE256 with RSA-PSS")
	}
	if err := verifyOCSPSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: pssP}}, []byte("tbs"), sig512); err == nil {
		t.Error("verifyOCSPSignature accepted oidSHAKE256 with RSA-PSS")
	}
	_, ecKey := testECDSASigner(t, "EC")
	ecPriv := ecKey.(*ecdsa.PrivateKey)
	ecSig, _ := ecdsa.SignASN1(rand.Reader, ecPriv, sha512Digest)
	if err := verifyCMSSignature(&ecPriv.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA512}, 0, sha512Digest, nil, ecSig); err == nil {
		t.Error("verifyCMSSignature accepted digestHash=0 (SHAKE256) with ECDSA-SHA512")
	}
	edCert, edKey := testEd25519Signer(t, "Ed")
	edSig := ed25519.Sign(edKey.(ed25519.PrivateKey), []byte("msg"))
	if err := verifyCMSSignature(edCert.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidEd25519}, 0, shakeDigest, []byte("msg"), edSig); err == nil {
		t.Error("verifyCMSSignature accepted digestHash=0 (SHAKE256) with Ed25519")
	}
}

// Finding [8]: signatureBlob gap-size cap & lazy HasSignatures() on streaming Readers.
func TestAuditW1_1a_Finding8_StreamingSigBlobGapCap(t *testing.T) {
	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /SigFlags 3 /Fields [5 0 R] >> >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Annots [5 0 R] >>",
		4: "<< /Length 0 >>\nstream\n\nendstream",
		5: "<< /Type /Annot /Subtype /Widget /FT /Sig /T (BigGapSig) /Rect [0 0 0 0] /V 6 0 R >>",
		6: "<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange [0 0 67108864 0] /Contents <AABB> >>",
	}
	base := w1BuildManualPDF(objs, 1)
	// Place base at offset 0 and duplicate trailer/startxref at the tail of a 128 MiB sparse file.
	const totalSize = 128 << 20
	trailerIdx := bytes.LastIndex(base, []byte("startxref"))
	tailBytes := base[trailerIdx:]
	tailOff := int64(totalSize - len(tailBytes))

	ra := &countingReaderAt{
		fn: func(p []byte, off int64) (int, error) {
			if off >= totalSize {
				return 0, io.EOF
			}
			n := len(p)
			if off+int64(n) > totalSize {
				n = int(totalSize - off)
			}
			for i := 0; i < n; i++ {
				pos := off + int64(i)
				switch {
				case pos < int64(len(base)):
					p[i] = base[pos]
				case pos >= tailOff:
					p[i] = tailBytes[pos-tailOff]
				default:
					p[i] = ' '
				}
			}
			return n, nil
		},
	}
	r, err := NewReaderFrom(ra, totalSize)
	if err != nil {
		t.Fatalf("NewReaderFrom: %v", err)
	}
	ra.maxRead.Store(0)
	ra.totRead.Store(0)
	if !r.HasSignatures() {
		t.Fatal("HasSignatures() = false, want true")
	}
	if ra.maxRead.Load() > 64<<10 {
		t.Errorf("HasSignatures() performed huge read: maxRead=%d", ra.maxRead.Load())
	}
	ra.maxRead.Store(0)
	sigs := r.Signatures()
	if len(sigs) != 1 {
		t.Fatalf("Signatures() = %d, want 1", len(sigs))
	}
	if ra.maxRead.Load() > maxSigGapBytes+(64<<10) {
		t.Errorf("Signatures() exceeded gap cap: maxRead=%d", ra.maxRead.Load())
	}
	if err := sigs[0].Verify(); err == nil {
		t.Error("Verify() accepted 64 MiB ByteRange gap")
	}
}

// Finding [9]: Updater.Sign & AddDocumentTimestamp preserve pending Catalog
// edits (including AddDSS), and consecutive AddDSS calls merge cleanly.
func TestAuditW1_1a_Finding9_CatalogAndDSSPreservation(t *testing.T) {
	rootCert, signerCert, signerKey, tsaCert, tsaKey := makeLocalSignerAndTSA(t)
	doc := New()
	doc.AddPage().Text(72, 72, "Catalog/DSS Preservation Test")
	base := docBytes(t, doc)

	// 1. AddDSS + AddDocumentTimestamp in the SAME Updater (both orders).
	t.Run("AddDSSAndDocTS_SameUpdater", func(t *testing.T) {
		u1 := Update(NewReaderOrFail(t, base))
		if err := u1.AddDSS(DSSData{Certs: [][]byte{signerCert.Raw}, CRLs: [][]byte{[]byte("crl1")}}); err != nil {
			t.Fatal(err)
		}
		if err := u1.AddDocumentTimestamp(DocumentTimestampOptions{
			LocalTSA: &LocalTimestampOptions{Certificate: tsaCert, Key: tsaKey},
		}); err != nil {
			t.Fatal(err)
		}
		var b1 bytes.Buffer
		if _, err := u1.WriteTo(&b1); err != nil {
			t.Fatal(err)
		}
		r1 := NewReaderOrFail(t, b1.Bytes())
		if dss := r1.DSS(); dss == nil || len(dss.Certs) != 1 || len(dss.CRLs) != 1 {
			t.Fatalf("AddDSS -> AddDocumentTimestamp lost DSS: %+v", dss)
		}
		if len(r1.Signatures()) != 1 || r1.Signatures()[0].Verify() != nil {
			t.Fatalf("DocTimeStamp failed after AddDSS -> AddDocumentTimestamp")
		}
	})

	// 2. AddDSS + Sign in the SAME Updater preserves /DSS.
	t.Run("AddDSSAndSign_SameUpdater", func(t *testing.T) {
		u := Update(NewReaderOrFail(t, base))
		if err := u.AddDSS(DSSData{Certs: [][]byte{rootCert.Raw}}); err != nil {
			t.Fatal(err)
		}
		if err := u.Sign(SignOptions{Certificate: signerCert, Key: signerKey}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		r := NewReaderOrFail(t, buf.Bytes())
		if dss := r.DSS(); dss == nil || len(dss.Certs) != 1 {
			t.Fatalf("AddDSS -> Sign lost DSS: %+v", dss)
		}
		if err := r.Signatures()[0].Verify(); err != nil {
			t.Fatalf("Sign after AddDSS failed Verify: %v", err)
		}
	})

	// 3. Consecutive AddDSS calls on the SAME Updater merge Certs, CRLs, OCSPs, and VRI!
	t.Run("ConsecutiveAddDSSMerges", func(t *testing.T) {
		u := Update(NewReaderOrFail(t, base))
		vKey := strings.Repeat("A", 40)
		if err := u.AddDSS(DSSData{
			Certs: [][]byte{signerCert.Raw},
			CRLs:  [][]byte{[]byte("crlA")},
			OCSPs: [][]byte{[]byte("ocspA")},
			VRI:   map[string]VRIEntry{vKey: {Certs: [][]byte{signerCert.Raw}, CRLs: [][]byte{[]byte("vriCrl1")}}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := u.AddDSS(DSSData{
			Certs: [][]byte{tsaCert.Raw},
			CRLs:  [][]byte{[]byte("crlB")},
			OCSPs: [][]byte{[]byte("ocspB")},
			VRI:   map[string]VRIEntry{vKey: {Certs: [][]byte{tsaCert.Raw}, OCSPs: [][]byte{[]byte("vriOcsp2")}}},
		}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		dss := NewReaderOrFail(t, buf.Bytes()).DSS()
		if dss == nil || len(dss.Certs) != 2 || len(dss.CRLs) != 2 || len(dss.OCSPs) != 2 {
			t.Fatalf("consecutive AddDSS dropped top-level entries: %+v", dss)
		}
		vri, ok := dss.VRI[vKey]
		if !ok || len(vri.Certs) != 2 || len(vri.CRLs) != 1 || len(vri.OCSPs) != 1 {
			t.Fatalf("consecutive AddDSS did not merge VRI entry: %+v", vri)
		}
	})
}

// Finding [10]: BuildTimestampToken emits mandatory RFC 3161/5816
// signingCertificateV2, and verifyTimestampCMS validates contentType,
// signingCertificateV1/V2, and single-valued messageDigest.
func TestAuditW1_1a_Finding10_TimestampESSAndAttrValidation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	rootCert, _, _, tsaCert, tsaKey := makeLocalSignerAndTSA(t)
	msg := []byte("timestamp-payload-for-ess-check")

	tok, err := BuildTimestampToken(LocalTimestampOptions{
		Certificate: tsaCert, Key: tsaKey, GenTime: now,
	}, msg)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := parseCMSSignedData(tok)
	if err != nil {
		t.Fatal(err)
	}
	seqForm := append([]byte(nil), sd.SignerInfos[0].SignedAttrs.FullBytes...)
	seqForm[0] = 0x30
	var attrs []attribute
	if _, err := asn1.Unmarshal(seqForm, &attrs); err != nil {
		t.Fatal(err)
	}
	foundSCV2 := false
	for _, a := range attrs {
		if a.Type.Equal(oidSigningCertV2) {
			foundSCV2 = true
			if err := verifySigningCertificateV2Attr(a.Values.Bytes, tsaCert); err != nil {
				t.Errorf("BuildTimestampToken signingCertificateV2 invalid: %v", err)
			}
		}
	}
	if !foundSCV2 {
		t.Fatal("BuildTimestampToken omitted mandatory id-aa-signingCertificateV2 attribute")
	}

	// Cross-check with OpenSSL if available using a critical id-kp-timeStamping TSA cert.
	if opensslBin, err := exec.LookPath("openssl"); err == nil {
		ekuDER, _ := asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 8}})
		critKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		rk, _ := rsa.GenerateKey(rand.Reader, 2048)
		rTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "OpenSSL TS Root"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		}
		rCert := w1MakeCert(t, rTmpl, rTmpl, &rk.PublicKey, rk)
		cCert := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "OpenSSL Critical TSA"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature,
			ExtraExtensions: []pkix.Extension{{
				Id: asn1.ObjectIdentifier{2, 5, 29, 37}, Critical: true, Value: ekuDER,
			}},
		}, rCert, &critKey.PublicKey, rk)
		critTok, err := BuildTimestampToken(LocalTimestampOptions{
			Certificate: cCert, Key: critKey, GenTime: now,
		}, msg)
		if err != nil {
			t.Fatal(err)
		}
		tmp := t.TempDir()
		caPath := filepath.Join(tmp, "ca.pem")
		dataPath := filepath.Join(tmp, "data.bin")
		tokPath := filepath.Join(tmp, "tok.der")
		caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rCert.Raw})
		if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dataPath, msg, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tokPath, critTok, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(opensslBin, "ts", "-verify", "-data", dataPath, "-in", tokPath, "-token_in", "-CAfile", caPath).CombinedOutput()
		if err != nil {
			t.Errorf("openssl ts -verify rejected BuildTimestampToken: %v\n%s", err, out)
		}
		_ = rootCert
	}

	// Negative tests for verifyTimestampCMS: wrong contentType, missing contentType,
	// duplicate messageDigest, mismatched signingCertificateV2, extra SignerInfo.
	buildBadTST := func(extraAttrs func(tstDigest []byte) []attribute, dupSignerInfo bool) Signature {
		sum := sha256.Sum256(msg)
		tstBytes, _ := asn1.Marshal(tstInfoASN1{
			Version: 1, Policy: oidDefaultTSAPol,
			MessageImprint: messageImprintASN1{
				HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
				HashedMessage: sum[:],
			},
			SerialNumber: big.NewInt(9), GenTime: now,
		})
		tstDigest := sha256.Sum256(tstBytes)
		var encAttrs [][]byte
		for _, a := range extraAttrs(tstDigest[:]) {
			b, _ := asn1.Marshal(a)
			encAttrs = append(encAttrs, b)
		}
		signedForm := derSet(0x31, encAttrs)
		carriedForm := derSet(0xA0, encAttrs)
		h := sha256.Sum256(signedForm)
		sigBytes, _ := ecdsa.SignASN1(rand.Reader, tsaKey, h[:])
		sidBytes, _ := asn1.Marshal(issuerAndSerial{
			Issuer: asn1.RawValue{FullBytes: tsaCert.RawIssuer}, SerialNumber: tsaCert.SerialNumber,
		})
		octet, _ := asn1.Marshal(tstBytes)
		digAlg := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		si := signerInfo{
			Version: 1, SID: asn1.RawValue{FullBytes: sidBytes},
			DigestAlgorithm: digAlg, SignedAttrs: asn1.RawValue{FullBytes: carriedForm},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
			Signature:          sigBytes,
		}
		sis := []signerInfo{si}
		if dupSignerInfo {
			sis = append(sis, si)
		}
		sdDER, _ := asn1.Marshal(signedData{
			Version: 3, DigestAlgorithms: []pkix.AlgorithmIdentifier{digAlg},
			EncapContentInfo: encapContentInfo{
				EContentType: oidTSTInfo,
				EContent:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(octet)), octet...)},
			},
			Certificates: asn1.RawValue{FullBytes: append(derHeader(0xA0, len(tsaCert.Raw)), tsaCert.Raw...)},
			SignerInfos:  sis,
		})
		ciDER, _ := asn1.Marshal(contentInfo{
			ContentType: oidSignedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdDER)), sdDER...)},
		})
		// Bind to outer dummy blob whose SignerInfos[0].Signature == msg.
		outerSD, _ := asn1.Marshal(signedData{
			Version:          1,
			EncapContentInfo: encapContentInfo{EContentType: oidData},
			SignerInfos:      []signerInfo{{Version: 1, Signature: msg}},
		})
		outerCI, _ := asn1.Marshal(contentInfo{
			ContentType: oidSignedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(outerSD)), outerSD...)},
		})
		tsInfo, _, _ := parseTimestampToken(ciDER)
		return Signature{blob: outerCI, Timestamp: tsInfo}
	}
	rawSet := func(v any) asn1.RawValue {
		b, _ := asn1.Marshal(v)
		return asn1.RawValue{FullBytes: append(derHeader(0x31, len(b)), b...)}
	}

	if err := buildBadTST(func(d []byte) []attribute {
		return []attribute{
			{Type: oidContentType, Values: rawSet(oidData)}, // wrong contentType!
			{Type: oidMessageDigest, Values: rawSet(d)},
		}
	}, false).VerifyTimestamp(); err == nil {
		t.Error("verifyTimestampCMS accepted wrong contentType (oidData)")
	}
	if err := buildBadTST(func(d []byte) []attribute {
		return []attribute{
			{Type: oidMessageDigest, Values: rawSet(d)}, // missing contentType!
		}
	}, false).VerifyTimestamp(); err == nil {
		t.Error("verifyTimestampCMS accepted missing contentType")
	}
	if err := buildBadTST(func(d []byte) []attribute {
		return []attribute{
			{Type: oidContentType, Values: rawSet(oidTSTInfo)},
			{Type: oidMessageDigest, Values: rawSet(d)},
			{Type: oidMessageDigest, Values: rawSet(d)}, // duplicate messageDigest!
		}
	}, false).VerifyTimestamp(); err == nil {
		t.Error("verifyTimestampCMS accepted duplicate messageDigest")
	}
	if err := buildBadTST(func(d []byte) []attribute {
		return []attribute{
			{Type: oidContentType, Values: rawSet(oidTSTInfo)},
			{Type: oidMessageDigest, Values: rawSet(d)},
			{Type: oidSigningCertV2, Values: rawSet(signingCertificateV2{Certs: []essCertIDv2{{CertHash: bytes.Repeat([]byte{0xAA}, 32)}}})},
		}
	}, false).VerifyTimestamp(); !errors.Is(err, ErrSigningCertMismatch) {
		t.Errorf("verifyTimestampCMS mismatched signingCertificateV2 = %v, want ErrSigningCertMismatch", err)
	}
	if err := buildBadTST(func(d []byte) []attribute {
		return []attribute{
			{Type: oidContentType, Values: rawSet(oidTSTInfo)},
			{Type: oidMessageDigest, Values: rawSet(d)},
		}
	}, true).VerifyTimestamp(); err == nil {
		t.Error("verifyTimestampCMS accepted multiple SignerInfos")
	}
}

// Finding [11]: Exact placeholder offsets prevent Catalog /Perms /UR3 corruption
// on both Sign and AddDocumentTimestamp.
func TestAuditW1_1a_Finding11_ExactPlaceholderOffsets(t *testing.T) {
	_, signerCert, signerKey, tsaCert, tsaKey := makeLocalSignerAndTSA(t)
	// Build a PDF whose Catalog (obj 1) contains an inline /Perms /UR3 dict
	// carrying BOTH "/ByteRange [" AND "/Contents <0000...>"!
	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R /Perms << /UR3 << /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange [0 10 20 10] /Contents <0000000000000000000000000000000000000000> >> >> >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R >>",
		4: "<< /Length 0 >>\nstream\n\nendstream",
	}
	base := w1BuildManualPDF(objs, 1)

	// 1. Updater.Sign must not corrupt object 1's /Perms /UR3!
	uSign := Update(NewReaderOrFail(t, base))
	if err := uSign.Sign(SignOptions{Certificate: signerCert, Key: signerKey}); err != nil {
		t.Fatal(err)
	}
	var signedBuf bytes.Buffer
	if _, err := uSign.WriteTo(&signedBuf); err != nil {
		t.Fatal(err)
	}
	rSigned, err := NewReader(signedBuf.Bytes())
	if err != nil {
		t.Fatalf("NewReader after Sign on /Perms /UR3 PDF failed: %v", err)
	}
	if !rSigned.HasUsageRights() {
		t.Error("Catalog /Perms /UR3 was clobbered by Sign")
	}
	if len(rSigned.Signatures()) != 1 || rSigned.Signatures()[0].Verify() != nil {
		t.Fatalf("Sign failed verification on /Perms /UR3 PDF: %v", rSigned.Signatures()[0].Verify())
	}

	// 2. Updater.AddDocumentTimestamp must also not corrupt object 1!
	uTS := Update(NewReaderOrFail(t, base))
	if err := uTS.AddDocumentTimestamp(DocumentTimestampOptions{
		LocalTSA: &LocalTimestampOptions{Certificate: tsaCert, Key: tsaKey},
	}); err != nil {
		t.Fatal(err)
	}
	var tsBuf bytes.Buffer
	if _, err := uTS.WriteTo(&tsBuf); err != nil {
		t.Fatal(err)
	}
	rTS, err := NewReader(tsBuf.Bytes())
	if err != nil {
		t.Fatalf("NewReader after AddDocumentTimestamp on /Perms /UR3 PDF failed: %v", err)
	}
	if !rTS.HasUsageRights() {
		t.Error("Catalog /Perms /UR3 was clobbered by AddDocumentTimestamp")
	}
	if len(rTS.Signatures()) != 1 || rTS.Signatures()[0].Verify() != nil {
		t.Fatalf("AddDocumentTimestamp failed verification on /Perms /UR3 PDF")
	}
}

// Findings [18] & [111]: Preserving MACSHA384/MACSHA512 on incremental updates
// and signing, AND AddDocumentTimestamp MAC support on ISO/TS 32004 encrypted PDFs.
func TestAuditW1_1a_Findings18_111_MACPreservationAndDocTimeStamp(t *testing.T) {
	rootCert, signerCert, signerKey, tsaCert, tsaKey := makeLocalSignerAndTSA(t)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	for _, macAlg := range []MACAlgorithm{MACSHA256, MACSHA384, MACSHA512} {
		for _, compressObj := range []bool{false, true} {
			name := fmt.Sprintf("MAC%d_ObjStm_%v", macAlg, compressObj)
			t.Run(name, func(t *testing.T) {
				doc := New()
				doc.CompressObjects = compressObj
				doc.AddPage().Text(72, 72, "ISO/TS 32004 MAC + LTA Test")
				doc.Encrypt("user", "owner", AllowAll, AES256)
				doc.EnableEncryptionMAC(macAlg)
				base := docBytes(t, doc)

				r0, err := NewReaderPassword(base, "user")
				if err != nil {
					t.Fatal(err)
				}
				if err := r0.VerifyMAC(); err != nil {
					t.Fatalf("base VerifyMAC: %v", err)
				}
				if _, gotAlg, ok := r0.effectiveMACSaltAndAlg(); !ok || gotAlg != macAlg {
					t.Fatalf("base effectiveMACSaltAndAlg = (%v, %v), want (%v, true)", gotAlg, ok, macAlg)
				}

				// 1. Standalone incremental update preserves macAlg.
				u1 := Update(r0)
				u1.SetInfo(Info{Title: "Step 1"})
				var b1 bytes.Buffer
				if _, err := u1.WriteTo(&b1); err != nil {
					t.Fatal(err)
				}
				r1, err := NewReaderPassword(b1.Bytes(), "user")
				if err != nil {
					t.Fatal(err)
				}
				if err := r1.VerifyMAC(); err != nil {
					t.Fatalf("step 1 VerifyMAC: %v", err)
				}
				if _, gotAlg, _ := r1.effectiveMACSaltAndAlg(); gotAlg != macAlg {
					t.Errorf("step 1 downgraded MAC algorithm to %v, want %v", gotAlg, macAlg)
				}

				// 2. Sign -> /MACLocation /AttachedToSig preserving macAlg.
				u2 := Update(r1)
				if err := u2.Sign(SignOptions{Certificate: signerCert, Key: signerKey, PAdES: true}); err != nil {
					t.Fatal(err)
				}
				var b2 bytes.Buffer
				if _, err := u2.WriteTo(&b2); err != nil {
					t.Fatal(err)
				}
				r2, err := NewReaderPassword(b2.Bytes(), "user")
				if err != nil {
					t.Fatal(err)
				}
				if err := r2.VerifyMAC(); err != nil {
					t.Fatalf("step 2 (Sign) VerifyMAC: %v", err)
				}
				if err := r2.Signatures()[0].Verify(); err != nil {
					t.Fatalf("step 2 Verify(): %v", err)
				}
				if _, gotAlg, _ := r2.effectiveMACSaltAndAlg(); gotAlg != macAlg {
					t.Errorf("step 2 (Sign) downgraded MAC algorithm to %v, want %v", gotAlg, macAlg)
				}

				// 3. AddDSS + AddDocumentTimestamp (full PAdES-LTA) -> VerifyMAC + docTS.Verify + docTS.VerifyWith ALL pass!
				u3 := Update(r2)
				if err := u3.AddDSS(DSSData{Certs: [][]byte{signerCert.Raw, tsaCert.Raw}}); err != nil {
					t.Fatal(err)
				}
				if err := u3.AddDocumentTimestamp(DocumentTimestampOptions{
					LocalTSA: &LocalTimestampOptions{Certificate: tsaCert, Key: tsaKey},
				}); err != nil {
					t.Fatal(err)
				}
				var b3 bytes.Buffer
				if _, err := u3.WriteTo(&b3); err != nil {
					t.Fatal(err)
				}
				r3, err := NewReaderPassword(b3.Bytes(), "user")
				if err != nil {
					t.Fatal(err)
				}
				if err := r3.VerifyMAC(); err != nil {
					t.Fatalf("step 3 (DocTimeStamp) VerifyMAC: %v", err)
				}
				if _, gotAlg, _ := r3.effectiveMACSaltAndAlg(); gotAlg != macAlg {
					t.Errorf("step 3 (DocTimeStamp) downgraded MAC algorithm to %v, want %v", gotAlg, macAlg)
				}
				sigs := r3.Signatures()
				if len(sigs) != 2 {
					t.Fatalf("step 3 signatures = %d, want 2", len(sigs))
				}
				for _, s := range sigs {
					if err := s.Verify(); err != nil {
						t.Errorf("sig %s Verify() failed: %v", s.Field, err)
					}
					if _, err := s.VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil {
						t.Errorf("sig %s VerifyWith() failed: %v", s.Field, err)
					}
				}
				// 1-bit tamper must fail VerifyMAC with ErrMACTampered.
				tampered := append([]byte(nil), b3.Bytes()...)
				tampered[25] ^= 0x01
				if rT, err := NewReaderPassword(tampered, "user"); err == nil {
					if err := rT.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
						t.Errorf("tampered DocTS MAC VerifyMAC = %v, want ErrMACTampered", err)
					}
				}
			})
		}
	}

	// Also verify AES256GCM + AddDocumentTimestamp via TimestampFunc callback.
	t.Run("AES256GCM_DocTS_TimestampFunc", func(t *testing.T) {
		doc := New()
		doc.AddPage().Text(72, 72, "GCM DocTS")
		doc.Encrypt("gcm", "owner", AllowAll, AES256GCM)
		doc.EnableEncryptionMAC(MACSHA384)
		r0, err := NewReaderPassword(docBytes(t, doc), "gcm")
		if err != nil {
			t.Fatal(err)
		}
		u := Update(r0)
		if err := u.AddDocumentTimestamp(DocumentTimestampOptions{
			TimestampFunc: func(covered []byte) ([]byte, error) {
				return BuildTimestampToken(LocalTimestampOptions{Certificate: tsaCert, Key: tsaKey}, covered)
			},
		}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatal(err)
		}
		r1, err := NewReaderPassword(out.Bytes(), "gcm")
		if err != nil {
			t.Fatal(err)
		}
		if err := r1.VerifyMAC(); err != nil {
			t.Fatalf("AES256GCM DocTS VerifyMAC: %v", err)
		}
		if err := r1.Signatures()[0].Verify(); err != nil {
			t.Fatalf("AES256GCM DocTS Verify: %v", err)
		}
	})

	// Public-Key AES256 + MACSHA512 + Sign + AddDocumentTimestamp + VerifyIncrementalChanges!
	t.Run("PublicKeyAES256_DocTS_And_VerifyIncrementalChanges", func(t *testing.T) {
		pkKey, _ := rsa.GenerateKey(rand.Reader, 2048)
		pkTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(88), Subject: pkix.Name{CommonName: "PK Recipient"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageKeyEncipherment,
		}
		pkCert := w1MakeCert(t, pkTmpl, pkTmpl, &pkKey.PublicKey, pkKey)
		doc := New()
		doc.AddPage().Text(72, 72, "Public Key Encrypted MAC PDF")
		doc.EncryptPublicKey([]Recipient{{Certificate: pkCert, Permissions: AllowAll}}, AES256)
		doc.EnableEncryptionMAC(MACSHA512)
		r0, err := NewReaderPublicKey(docBytes(t, doc), pkCert, pkKey)
		if err != nil {
			t.Fatal(err)
		}
		u1 := Update(r0)
		if err := u1.Sign(SignOptions{Certificate: signerCert, Key: signerKey, CertifyPermissions: 2}); err != nil {
			t.Fatal(err)
		}
		var b1 bytes.Buffer
		if _, err := u1.WriteTo(&b1); err != nil {
			t.Fatal(err)
		}
		r1, err := NewReaderPublicKey(b1.Bytes(), pkCert, pkKey)
		if err != nil {
			t.Fatal(err)
		}
		if err := r1.VerifyMAC(); err != nil {
			t.Fatalf("PK Sign VerifyMAC: %v", err)
		}
		u2 := Update(r1)
		if err := u2.AddDocumentTimestamp(DocumentTimestampOptions{
			LocalTSA: &LocalTimestampOptions{Certificate: tsaCert, Key: tsaKey},
		}); err != nil {
			t.Fatal(err)
		}
		var b2 bytes.Buffer
		if _, err := u2.WriteTo(&b2); err != nil {
			t.Fatal(err)
		}
		r2, err := NewReaderPublicKey(b2.Bytes(), pkCert, pkKey)
		if err != nil {
			t.Fatal(err)
		}
		if err := r2.VerifyMAC(); err != nil {
			t.Fatalf("PK DocTS VerifyMAC: %v", err)
		}
		if _, gotAlg, _ := r2.effectiveMACSaltAndAlg(); gotAlg != MACSHA512 {
			t.Errorf("PK DocTS MAC algorithm = %v, want MACSHA512", gotAlg)
		}
		for _, s := range r2.Signatures() {
			if err := s.Verify(); err != nil {
				t.Errorf("PK sig %s Verify: %v", s.Field, err)
			}
			if s.Certified {
				if viols, err := s.VerifyIncrementalChanges(); err != nil || len(viols) != 0 {
					t.Errorf("PK VerifyIncrementalChanges = (%+v, %v), want clean", viols, err)
				}
			}
		}
	})
}

// Finding [113]: Streaming reader window-boundary bare Ref corruption and
// 3x full-file syntax-error read amplification.
func TestAuditW1_1a_Finding113_StreamingWindowBugs(t *testing.T) {
	// 1. Bare Ref split across 4 KB window boundary, plus >4 KB object header.
	t.Run("BareRefAndLongHeaderAcross4KB", func(t *testing.T) {
		longComment := "%" + strings.Repeat("x", 4095) + "\n"
		objs := map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 4 0 R >>",
			4: "<< /Length 0 >>\nstream\n\nendstream",
			5: "<< /Title 6 0 R /Author 8 0 R >>",
			6: "7 0 " + longComment + " R",
			7: "(TargetString)",
			8: "(LongHeaderTarget)",
		}
		// Build manually so object 9 has a >4 KB header comment between num and gen.
		raw := w1BuildManualPDF(objs, 1)
		// Patch trailer to add /Info 5 0 R.
		raw = bytes.Replace(raw, []byte("/Root 1 0 R >>"), []byte("/Root 1 0 R /Info 5 0 R >>"), 1)

		rMem := NewReaderOrFail(t, raw)
		rStm, err := NewReaderFrom(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatalf("NewReaderFrom: %v", err)
		}
		if rStm.Repaired() {
			t.Fatal("streaming reader unexpectedly entered repair mode")
		}
		memObj6 := rMem.Object(Ref{Num: 6})
		stmObj6 := rStm.Object(Ref{Num: 6})
		if stmObj6 != (Ref{Num: 7, Gen: 0}) {
			t.Fatalf("streaming Object(6) = %#v (mem=%#v), want Ref{Num:7, Gen:0}", stmObj6, memObj6)
		}
		if got := rStm.Info().Title; got != "TargetString" {
			t.Errorf("streaming Info().Title = %q, want %q", got, "TargetString")
		}

		// Also verify >4 KB object header (comment between object number and gen).
		var hBuf bytes.Buffer
		hBuf.WriteString("%PDF-1.7\n")
		hOff := int64(hBuf.Len())
		hBuf.WriteString("1 " + longComment + " 0 obj\n(HeaderOK)\nendobj\n")
		hb := hBuf.Bytes()
		rHdr := &Reader{src: bytes.NewReader(hb), srcSize: int64(len(hb))}
		v, gen, err := rHdr.parseIndirectStreamAt(hOff)
		if err != nil || gen != 0 || !bytes.Equal(v.(String), []byte("HeaderOK")) {
			t.Errorf("parseIndirectStreamAt(>4KB header) = (%#v, %d, %v), want (HeaderOK, 0, nil)", v, gen, err)
		}
	})

	// 2. Mid-buffer syntax error must NOT amplify into multi-MB reads.
	t.Run("MidBufferSyntaxErrorNoReadAmplification", func(t *testing.T) {
		const padSize = 4 << 20 // 4 MiB trailing padding
		badObj := []byte("6 0 obj\n] invalid syntax\nendobj\n")
		badXref := []byte("xref\n0 1\n0000000000 65535 X \ntrailer << /Size 1 >>\n")

		makePadded := func(prefix []byte) (*countingReaderAt, int64) {
			total := int64(len(prefix)) + padSize
			return &countingReaderAt{
				fn: func(p []byte, off int64) (int, error) {
					if off >= total {
						return 0, io.EOF
					}
					n := len(p)
					if off+int64(n) > total {
						n = int(total - off)
					}
					for i := 0; i < n; i++ {
						pos := off + int64(i)
						if pos < int64(len(prefix)) {
							p[i] = prefix[pos]
						} else {
							p[i] = ' '
						}
					}
					return n, nil
				},
			}, total
		}

		raObj, szObj := makePadded(badObj)
		rObj := &Reader{src: raObj, srcSize: szObj}
		if _, _, err := rObj.parseIndirectStreamAt(0); err == nil {
			t.Error("expected syntax error on bad indirect object")
		}
		if raObj.totRead.Load() > 8192 {
			t.Errorf("parseIndirectStreamAt amplified syntax error to %d bytes read (reads=%d)",
				raObj.totRead.Load(), raObj.reads.Load())
		}

		raXref, szXref := makePadded(badXref)
		rXref := &Reader{src: raXref, srcSize: szXref, xref: make(map[int]xrefEntry)}
		if _, err := rXref.parseClassicXrefStream(0); err == nil {
			t.Error("expected syntax error on bad classic xref")
		}
		if raXref.totRead.Load() > 128<<10 {
			t.Errorf("parseClassicXrefStream amplified syntax error to %d bytes read (reads=%d)",
				raXref.totRead.Load(), raXref.reads.Load())
		}
	})
}

// Finding [216]: Cryptographic verification failure coverage for all 7
// algorithms (flipping 1 bit inside SignerInfo.Signature while preserving valid
// DER and valid messageDigest) + non-hex ByteRange gap tests.
func TestAuditW1_1a_Finding216_CryptoSigFailuresAndNonHexGap(t *testing.T) {
	rsaCert, rsaKey := testSigner(t, "RSA Fail")
	ecCert, ecKey := testECDSASigner(t, "ECDSA Fail")
	edCert, edKey := testEd25519Signer(t, "Ed25519 Fail")

	secpKey, _ := GenerateISO32002Key(CurveSecp256k1)
	secpCert, _ := BuildISO32002Certificate("Secp256k1 Fail", secpKey, 24*time.Hour, nil, nil)
	bpKey, _ := GenerateISO32002Key(CurveBrainpoolP256r1)
	bpCert, _ := BuildISO32002Certificate("Brainpool Fail", bpKey, 24*time.Hour, nil, nil)
	ed448Key, _ := GenerateISO32002Key(CurveEd448)
	ed448Cert, _ := BuildISO32002Certificate("Ed448 Fail", ed448Key, 24*time.Hour, nil, nil)

	algs := []struct {
		name string
		opts SignOptions
	}{
		{"RSA_PKCS1v15", SignOptions{Certificate: rsaCert, Key: rsaKey, Hash: crypto.SHA256}},
		{"RSA_PSS", SignOptions{Certificate: rsaCert, Key: rsaKey, Hash: crypto.SHA256, UsePSS: true}},
		{"RSA_SHA3_256", SignOptions{Certificate: rsaCert, Key: rsaKey, Hash: crypto.SHA3_256}},
		{"ECDSA_P256", SignOptions{Certificate: ecCert, Key: ecKey, Hash: crypto.SHA256}},
		{"ISO32002_Secp256k1", SignOptions{Certificate: secpCert, Key: secpKey, Hash: crypto.SHA256}},
		{"ISO32002_BrainpoolP256r1", SignOptions{Certificate: bpCert, Key: bpKey, Hash: crypto.SHA256}},
		{"Ed25519", SignOptions{Certificate: edCert, Key: edKey}},
		{"Ed448", SignOptions{Certificate: ed448Cert, Key: ed448Key}},
	}

	for _, tc := range algs {
		t.Run(tc.name, func(t *testing.T) {
			pdf := w1BuildSignedPDF(t, tc.opts)
			r := NewReaderOrFail(t, pdf)
			sig := r.Signatures()[0]
			if err := sig.Verify(); err != nil {
				t.Fatalf("baseline %s Verify() failed: %v", tc.name, err)
			}

			// Flip 1 bit inside SignerInfo.Signature (preserving valid DER and valid messageDigest!).
			sd, err := parseCMSSignedData(sig.blob)
			if err != nil {
				t.Fatal(err)
			}
			sd.SignerInfos[0].Signature[len(sd.SignerInfos[0].Signature)-1] ^= 0x01
			sdBytes, err := asn1.Marshal(*sd)
			if err != nil {
				t.Fatal(err)
			}
			forgedBlob, err := asn1.Marshal(contentInfo{
				ContentType: oidSignedData,
				Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
			})
			if err != nil {
				t.Fatal(err)
			}
			// Patch forgedBlob back into /Contents <...> without touching any covered bytes.
			mut := append([]byte(nil), pdf...)
			open, closeIdx := sig.ByteRange[1], sig.ByteRange[2]-1
			reserved := closeIdx - open - 1
			hexForged := strings.ToUpper(hex.EncodeToString(forgedBlob))
			copy(mut[open+1:closeIdx], hexForged+strings.Repeat("0", reserved-len(hexForged)))

			rForged := NewReaderOrFail(t, mut)
			err = rForged.Signatures()[0].Verify()
			if err == nil {
				t.Fatalf("%s Verify() accepted forged SignerInfo.Signature", tc.name)
			}
			if !strings.Contains(err.Error(), "signature verification failed") {
				t.Errorf("%s expected cryptographic signature verification error, got: %v", tc.name, err)
			}
		})
	}

	// Non-hex characters INSIDE angle brackets for both byte-slice and streaming readers.
	raw := []byte("0123456789<ABZZ>end")
	if err := validateByteRange(raw, []int{0, 10, 16, 3}); err == nil || !strings.Contains(err.Error(), "non-hexadecimal") {
		t.Errorf("validateByteRange(<ABZZ>) = %v, want non-hexadecimal error", err)
	}
	rs := &Reader{src: bytes.NewReader(raw), srcSize: int64(len(raw))}
	if err := rs.validateByteRangeOnReader([]int{0, 10, 16, 3}); err == nil || !strings.Contains(err.Error(), "non-hexadecimal") {
		t.Errorf("validateByteRangeOnReader(<ABZZ>) = %v, want non-hexadecimal error", err)
	}
}

// Finding [233]: Reject signing/TSA leaf certs whose KeyUsage forbids signing.
func TestAuditW1_1a_Finding233_LeafKeyUsageEnforcement(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "KU Root"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	rootCert := w1MakeCert(t, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	makeKU := func(serial int64, ku x509.KeyUsage, eku []x509.ExtKeyUsage) (*x509.Certificate, *ecdsa.PrivateKey) {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		c := w1MakeCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: fmt.Sprintf("KU_%d", serial)},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: ku, ExtKeyUsage: eku,
		}, rootCert, &k.PublicKey, rootKey)
		return c, k
	}

	encOnlyCert, encOnlyKey := makeKU(10, x509.KeyUsageKeyEncipherment, nil)
	caOnlyCert, caOnlyKey := makeKU(11, x509.KeyUsageCertSign, nil)
	nonRepCert, nonRepKey := makeKU(12, x509.KeyUsageContentCommitment, nil)
	encOnlyTSA, encOnlyTSAKey := makeKU(13, x509.KeyUsageKeyEncipherment, []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping})

	for _, tc := range []struct {
		name     string
		cert     *x509.Certificate
		key      crypto.Signer
		wantPass bool
	}{
		{"KeyEnciphermentOnly", encOnlyCert, encOnlyKey, false},
		{"CertSignOnly", caOnlyCert, caOnlyKey, false},
		{"ContentCommitment", nonRepCert, nonRepKey, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pdf := w1BuildSignedPDF(t, SignOptions{Certificate: tc.cert, Key: tc.key})
			sig := NewReaderOrFail(t, pdf).Signatures()[0]
			_, errW := sig.VerifyWith(x509.VerifyOptions{Roots: roots, CurrentTime: now})
			_, errC := sig.VerifyChain([]*x509.Certificate{rootCert}, nil, now)
			if tc.wantPass {
				if errW != nil || errC != nil {
					t.Errorf("%s failed: VerifyWith=%v VerifyChain=%v", tc.name, errW, errC)
				}
			} else {
				if errW == nil {
					t.Errorf("VerifyWith accepted %s", tc.name)
				}
				if errC == nil {
					t.Errorf("VerifyChain accepted %s", tc.name)
				}
			}
		})
	}

	// Encryption-only TSA cert must also be rejected by VerifyTimestampWith/Chain.
	pdfTS := w1BuildSignedPDF(t, SignOptions{
		Certificate: nonRepCert, Key: nonRepKey,
		TimestampFunc: func(s []byte) ([]byte, error) {
			return BuildTimestampToken(LocalTimestampOptions{Certificate: encOnlyTSA, Key: encOnlyTSAKey, GenTime: now}, s)
		},
	})
	sigTS := NewReaderOrFail(t, pdfTS).Signatures()[0]
	if _, err := sigTS.VerifyTimestampWith(x509.VerifyOptions{Roots: roots, CurrentTime: now}); err == nil {
		t.Error("VerifyTimestampWith accepted encryption-only TSA cert")
	}
	if _, err := sigTS.VerifyTimestampChain([]*x509.Certificate{rootCert}, nil, now); err == nil {
		t.Error("VerifyTimestampChain accepted encryption-only TSA cert")
	}
}

// Finding [235]: verifyCMS enforces id-data eContentType, mandatory contentType
// signed attribute, single-valued attribute SETs, and len(SignerInfos) == 1.
func TestAuditW1_1a_Finding235_CMSStructuralChecks(t *testing.T) {
	cert, key := testECDSASigner(t, "CMS Struct")
	ecKey := key.(*ecdsa.PrivateKey)
	fileBytes := []byte("HELLO_CMS<0000>WORLD_CMS")
	br := []int{0, 9, 15, 9}
	h := sha256.New()
	h.Write(fileBytes[:9])
	h.Write(fileBytes[15:])
	fileDigest := h.Sum(nil)

	rawSet := func(vals ...any) asn1.RawValue {
		var body []byte
		for _, v := range vals {
			b, _ := asn1.Marshal(v)
			body = append(body, b...)
		}
		return asn1.RawValue{FullBytes: append(derHeader(0x31, len(body)), body...)}
	}
	build := func(ecType asn1.ObjectIdentifier, attrs []attribute, extraSI bool) Signature {
		var enc [][]byte
		for _, a := range attrs {
			b, _ := asn1.Marshal(a)
			enc = append(enc, b)
		}
		signedForm := derSet(0x31, enc)
		carriedForm := derSet(0xA0, enc)
		ah := sha256.Sum256(signedForm)
		sig, _ := ecdsa.SignASN1(rand.Reader, ecKey, ah[:])
		sid, _ := asn1.Marshal(issuerAndSerial{Issuer: asn1.RawValue{FullBytes: cert.RawIssuer}, SerialNumber: cert.SerialNumber})
		digAlg := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
		si := signerInfo{
			Version: 1, SID: asn1.RawValue{FullBytes: sid}, DigestAlgorithm: digAlg,
			SignedAttrs:        asn1.RawValue{FullBytes: carriedForm},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidECDSAWithSHA256},
			Signature:          sig,
		}
		sis := []signerInfo{si}
		if extraSI {
			sis = append(sis, si)
		}
		sdDER, _ := asn1.Marshal(signedData{
			Version: 1, DigestAlgorithms: []pkix.AlgorithmIdentifier{digAlg},
			EncapContentInfo: encapContentInfo{EContentType: ecType},
			Certificates:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(cert.Raw)), cert.Raw...)},
			SignerInfos:      sis,
		})
		ciDER, _ := asn1.Marshal(contentInfo{
			ContentType: oidSignedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdDER)), sdDER...)},
		})
		return Signature{r: &Reader{data: fileBytes}, ByteRange: br, blob: ciDER}
	}

	// Control: valid CMS passes.
	validAttrs := []attribute{
		{Type: oidContentType, Values: rawSet(oidData)},
		{Type: oidMessageDigest, Values: rawSet(fileDigest)},
	}
	if err := build(oidData, validAttrs, false).Verify(); err != nil {
		t.Fatalf("control CMS failed: %v", err)
	}
	// 1. Non-id-data EContentType.
	if err := build(asn1.ObjectIdentifier{1, 2, 3, 4}, []attribute{
		{Type: oidContentType, Values: rawSet(asn1.ObjectIdentifier{1, 2, 3, 4})},
		{Type: oidMessageDigest, Values: rawSet(fileDigest)},
	}, false).Verify(); err == nil {
		t.Error("verifyCMS accepted non-id-data EContentType")
	}
	// 2. Omitted contentType attribute.
	if err := build(oidData, []attribute{
		{Type: oidMessageDigest, Values: rawSet(fileDigest)},
	}, false).Verify(); err == nil {
		t.Error("verifyCMS accepted omitted contentType attribute")
	}
	// 3. Multi-valued messageDigest SET.
	if err := build(oidData, []attribute{
		{Type: oidContentType, Values: rawSet(oidData)},
		{Type: oidMessageDigest, Values: rawSet(fileDigest, []byte("extra"))},
	}, false).Verify(); err == nil {
		t.Error("verifyCMS accepted multi-valued messageDigest SET")
	}
	// 4. Multi-valued contentType SET.
	if err := build(oidData, []attribute{
		{Type: oidContentType, Values: rawSet(oidData, oidData)},
		{Type: oidMessageDigest, Values: rawSet(fileDigest)},
	}, false).Verify(); err == nil {
		t.Error("verifyCMS accepted multi-valued contentType SET")
	}
	// 5. Extra SignerInfo.
	if err := build(oidData, validAttrs, true).Verify(); err == nil {
		t.Error("verifyCMS accepted extra SignerInfo")
	}
}

// Finding [236]: Strict RSA-PSS parameter validation (MaskGenAlgorithm,
// TrailerField, negative SaltLength, and distinct SaltLength == 0 vs omitted 20).
func TestAuditW1_1a_Finding236_RSAPSSParams(t *testing.T) {
	_, key := testSigner(t, "PSS Params")
	rsaKey := key.(*rsa.PrivateKey)
	digest := sha256Sum([]byte("pss-test-message"))

	h256Alg := pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}
	h1Alg := pkix.AlgorithmIdentifier{Algorithm: oidSHA1, Parameters: asn1.NullRawValue}
	mgf256Param, _ := asn1.Marshal(h256Alg)
	mgf1Param, _ := asn1.Marshal(h1Alg)

	sig32, _ := rsa.SignPSS(rand.Reader, rsaKey, crypto.SHA256, digest, &rsa.PSSOptions{SaltLength: 32, Hash: crypto.SHA256})
	sig20, _ := rsa.SignPSS(rand.Reader, rsaKey, crypto.SHA256, digest, &rsa.PSSOptions{SaltLength: 20, Hash: crypto.SHA256})

	// Build a genuine 0-byte salt RSA-PSS signature using RFC 8017 §9.1.1.
	signZeroSalt := func(priv *rsa.PrivateKey, h crypto.Hash, mHash []byte) []byte {
		emBits := priv.N.BitLen() - 1
		emLen := (emBits + 7) / 8
		hLen := h.Size()
		dbLen := emLen - hLen - 1
		hh := h.New()
		var zeros [8]byte
		hh.Write(zeros[:])
		hh.Write(mHash)
		hVal := hh.Sum(nil)
		db := make([]byte, dbLen)
		db[dbLen-1] = 0x01 // PS || 0x01 || empty salt
		var counter [4]byte
		for out := 0; out < dbLen; {
			hh.Reset()
			hh.Write(hVal)
			hh.Write(counter[:])
			mask := hh.Sum(nil)
			for i := 0; i < len(mask) && out < dbLen; i++ {
				db[out] ^= mask[i]
				out++
			}
			binary.BigEndian.PutUint32(counter[:], binary.BigEndian.Uint32(counter[:])+1)
		}
		topBits := uint(8*emLen - emBits)
		if topBits > 0 {
			db[0] &= byte(0xff >> topBits)
		}
		em := make([]byte, emLen)
		copy(em, db)
		copy(em[dbLen:], hVal)
		em[emLen-1] = 0xbc
		m := new(big.Int).SetBytes(em)
		s := new(big.Int).Exp(m, priv.D, priv.N)
		sig := make([]byte, priv.Size())
		sb := s.Bytes()
		copy(sig[len(sig)-len(sb):], sb)
		return sig
	}
	sig0 := signZeroSalt(rsaKey, crypto.SHA256, digest)

	// 1. Bogus MGF OID -> rejected.
	badMGF, _ := asn1.Marshal(rsassaPSSParamsDecode{
		HashAlgorithm:    h256Alg,
		MaskGenAlgorithm: pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 3, 4}},
		SaltLength:       32, TrailerField: 1,
	})
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: badMGF}}, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("accepted bogus MaskGenAlgorithm OID")
	}

	// 2. Mismatched MGF1 hash (SHA-1 vs SHA-256) -> rejected.
	mismatchMGF, _ := asn1.Marshal(rsassaPSSParamsDecode{
		HashAlgorithm:    h256Alg,
		MaskGenAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: mgf1Param}},
		SaltLength:       32, TrailerField: 1,
	})
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: mismatchMGF}}, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("accepted mismatched MGF1 hash algorithm")
	}

	// 3. TrailerField != 1 (both 2 and explicit 0) -> rejected.
	badTrailer2, _ := asn1.Marshal(rsassaPSSParamsDecode{
		HashAlgorithm:    h256Alg,
		MaskGenAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: mgf256Param}},
		SaltLength:       32, TrailerField: 2,
	})
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: badTrailer2}}, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("accepted TrailerField == 2")
	}
	badTrailer0, _ := asn1.Marshal(rsassaPSSParamsDecode{
		HashAlgorithm:    h256Alg,
		MaskGenAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: mgf256Param}},
		SaltLength:       32, TrailerField: 0,
	})
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: badTrailer0}}, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("accepted explicit TrailerField == 0")
	}

	// 4. Negative SaltLength -> rejected.
	negSalt, _ := asn1.Marshal(rsassaPSSParamsDecode{
		HashAlgorithm:    h256Alg,
		MaskGenAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: mgf256Param}},
		SaltLength:       -1, TrailerField: 1,
	})
	if err := verifyCMSSignature(&rsaKey.PublicKey, pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: negSalt}}, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("accepted negative SaltLength")
	}

	// 5. Explicit SaltLength == 0 accepts 0-byte salt signature and rejects 20-byte salt signature!
	zeroSalt, _ := asn1.Marshal(rsassaPSSParamsDecode{
		HashAlgorithm:    h256Alg,
		MaskGenAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: mgf256Param}},
		SaltLength:       0, TrailerField: 1,
	})
	zeroAlg := pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: zeroSalt}}
	if err := verifyCMSSignature(&rsaKey.PublicKey, zeroAlg, crypto.SHA256, digest, nil, sig0); err != nil {
		t.Errorf("rejected valid explicit SaltLength==0 RSA-PSS signature: %v", err)
	}
	if err := verifyCMSSignature(&rsaKey.PublicKey, zeroAlg, crypto.SHA256, digest, nil, sig20); err == nil {
		t.Error("SaltLength==0 accepted 20-byte salt signature (must not act as PSSSaltLengthAuto or coerce to 20)")
	}

	// 6. Omitted SaltLength defaults to 20: accepts sig20 and rejects sig32.
	defSalt, _ := asn1.Marshal(rsassaPSSParamsDecode{
		HashAlgorithm:    h256Alg,
		MaskGenAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidMGF1, Parameters: asn1.RawValue{FullBytes: mgf256Param}},
		SaltLength:       20, TrailerField: 1,
	})
	defAlg := pkix.AlgorithmIdentifier{Algorithm: oidRSASSAPSS, Parameters: asn1.RawValue{FullBytes: defSalt}}
	if err := verifyCMSSignature(&rsaKey.PublicKey, defAlg, crypto.SHA256, digest, nil, sig20); err != nil {
		t.Errorf("default SaltLength=20 failed on 20-byte salt sig: %v", err)
	}
	if err := verifyCMSSignature(&rsaKey.PublicKey, defAlg, crypto.SHA256, digest, nil, sig32); err == nil {
		t.Error("default SaltLength=20 accepted 32-byte salt sig")
	}
}

// Finding [238]: CoversWholeFile bounds check and strict integer ByteRange elements.
func TestAuditW1_1a_Finding238_ByteRangeBoundsAndNonInt(t *testing.T) {
	// 1. Out-of-bounds ByteRange must report CoversWholeFile == false.
	objsOOB := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /SigFlags 3 /Fields [5 0 R] >> >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 4 0 R /Annots [5 0 R] >>",
		4: "<< /Length 0 >>\nstream\n\nendstream",
		5: "<< /Type /Annot /Subtype /Widget /FT /Sig /T (OOBSig) /Rect [0 0 0 0] /V 6 0 R >>",
		6: "<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange [0 10 50 99999999] /Contents <AABB> >>",
	}
	rOOB := NewReaderOrFail(t, w1BuildManualPDF(objsOOB, 1))
	if rOOB.Signatures()[0].CoversWholeFile {
		t.Error("CoversWholeFile = true for out-of-bounds ByteRange [0 10 50 99999999]")
	}

	// 2. Non-integer elements in /ByteRange (Name or float) must invalidate ByteRange.
	for _, brLiteral := range []string{
		"[0 10 20 30 /Evil]",
		"[0 10.5 20 30]",
		"[0 (10) 20 30]",
	} {
		objsBad := map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /SigFlags 3 /Fields [5 0 R] >> >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 4 0 R /Annots [5 0 R] >>",
			4: "<< /Length 0 >>\nstream\n\nendstream",
			5: "<< /Type /Annot /Subtype /Widget /FT /Sig /T (BadBR) /Rect [0 0 0 0] /V 6 0 R >>",
			6: fmt.Sprintf("<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.pkcs7.detached /ByteRange %s /Contents <AABB> >>", brLiteral),
		}
		rBad := NewReaderOrFail(t, w1BuildManualPDF(objsBad, 1))
		sig := rBad.Signatures()[0]
		if len(sig.ByteRange) != 0 {
			t.Errorf("ByteRange %s parsed as %v, want cleared empty slice", brLiteral, sig.ByteRange)
		}
		if sig.CoversWholeFile {
			t.Errorf("ByteRange %s set CoversWholeFile=true", brLiteral)
		}
		if err := sig.Verify(); err == nil {
			t.Errorf("ByteRange %s passed Verify()", brLiteral)
		}
	}
}
