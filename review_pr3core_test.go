package gopdf

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/sha1"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"fmt"
	"image"
	"strings"
	"testing"
)

// TestReviewPR3CoreAdbePKCS7SHA1WithSignedAttrs builds a standard
// adbe.pkcs7.sha1 signature (eContent = SHA-1 of the byte range, signed
// messageDigest = SHA-1 of eContent, per RFC 5652 §5.4) and checks Verify
// accepts it and rejects a tampered document.
func TestReviewPR3CoreAdbePKCS7SHA1WithSignedAttrs(t *testing.T) {
	cert, key := testSigner(t, "PKCS7 SHA1 Signer")
	_, signed := signedFixture(t, SignOptions{Certificate: cert, Key: key})

	buf := append([]byte(nil), signed...)
	oldSF := []byte("/adbe.pkcs7.detached")
	newSF := []byte("/adbe.pkcs7.sha1    ")
	sfIdx := bytes.Index(buf, oldSF)
	if sfIdx < 0 {
		t.Fatal("missing /adbe.pkcs7.detached")
	}
	copy(buf[sfIdx:sfIdx+len(oldSF)], newSF)

	brKey := bytes.Index(buf, []byte(sigByteRangeKey))
	contentsAt := bytes.Index(buf[brKey:], []byte(sigContentsKey+"<")) + brKey
	open := contentsAt + len(sigContentsKey)
	closeIdx := bytes.IndexByte(buf[open+1:], '>') + open + 1

	sh1 := sha1.New()
	sh1.Write(buf[:open])
	sh1.Write(buf[closeIdx+1:])
	fileSHA1 := sh1.Sum(nil)
	eContentOctet, err := asn1.Marshal(fileSHA1)
	if err != nil {
		t.Fatal(err)
	}
	eContentHash := sha1.Sum(fileSHA1)

	ctBytes, _ := asn1.Marshal(oidData)
	mdBytes, _ := asn1.Marshal(eContentHash[:])
	attr1, _ := asn1.Marshal(attribute{Type: oidContentType, Values: asn1.RawValue{FullBytes: derSet(0x31, [][]byte{ctBytes})}})
	attr2, _ := asn1.Marshal(attribute{Type: oidMessageDigest, Values: asn1.RawValue{FullBytes: derSet(0x31, [][]byte{mdBytes})}})
	attrs := [][]byte{attr1, attr2}
	if bytes.Compare(attrs[0], attrs[1]) > 0 {
		attrs[0], attrs[1] = attrs[1], attrs[0]
	}
	signedForm := derSet(0x31, attrs)
	attrDigest := sha1.Sum(signedForm)
	sigBytes, err := key.Sign(rand.Reader, attrDigest[:], crypto.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	sidBytes, err := asn1.Marshal(issuerAndSerial{
		Issuer:       asn1.RawValue{FullBytes: cert.RawIssuer},
		SerialNumber: cert.SerialNumber,
	})
	if err != nil {
		t.Fatal(err)
	}
	sha1Alg := pkix.AlgorithmIdentifier{Algorithm: oidSHA1, Parameters: asn1.NullRawValue}
	sd := signedData{
		Version:          1,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{sha1Alg},
		EncapContentInfo: encapContentInfo{
			EContentType: oidData,
			EContent:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: eContentOctet},
		},
		Certificates: asn1.RawValue{FullBytes: derSet(0xA0, [][]byte{cert.Raw})},
		SignerInfos: []signerInfo{{
			Version:            1,
			SID:                asn1.RawValue{FullBytes: sidBytes},
			DigestAlgorithm:    sha1Alg,
			SignedAttrs:        asn1.RawValue{FullBytes: derSet(0xA0, attrs)},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue},
			Signature:          sigBytes,
		}},
	}
	sdBytes, err := asn1.Marshal(sd)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := asn1.Marshal(contentInfo{
		ContentType: oidSignedData,
		Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBytes)), sdBytes...)},
	})
	if err != nil {
		t.Fatal(err)
	}
	hexBlob := strings.ToUpper(hex.EncodeToString(blob))
	reserved := closeIdx - open - 1
	copy(buf[open+1:closeIdx], hexBlob+strings.Repeat("0", reserved-len(hexBlob)))

	r, err := NewReader(buf)
	if err != nil {
		t.Fatal(err)
	}
	sigs := r.Signatures()
	if len(sigs) != 1 || sigs[0].subFilter != "adbe.pkcs7.sha1" {
		t.Fatalf("unexpected signatures: %+v", sigs)
	}
	if err := sigs[0].Verify(); err != nil {
		t.Fatalf("Verify() rejected a valid adbe.pkcs7.sha1 signature: %v", err)
	}

	tampered := append([]byte(nil), buf...)
	idx := bytes.Index(tampered, []byte("This document is signed."))
	tampered[idx] = 'Z'
	rt, err := NewReader(tampered)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Signatures()[0].Verify(); err == nil {
		t.Error("Verify() accepted a tampered adbe.pkcs7.sha1 document")
	}
}

// reviewPR3CoreDecodedObjects returns every object the file's cross-reference
// names, with stream data decoded, so a test can look for text anywhere in
// the file rather than only where a page draws it.
func reviewPR3CoreDecodedObjects(t *testing.T, file []byte) []byte {
	t.Helper()
	r, err := NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	var all bytes.Buffer
	for num := range r.xref {
		obj, err := r.object(num)
		if err != nil {
			continue
		}
		if stm, ok := obj.(*rawStream); ok {
			if data, err := r.decodeStream(stm.dict, stm.data); err == nil {
				all.Write(data)
			}
			writeValue(&all, stm.dict, &writeCtx{refsAreLiteral: true})
		} else {
			writeValue(&all, obj, &writeCtx{refsAreLiteral: true})
		}
		all.WriteByte('\n')
	}
	return all.Bytes()
}

// Two pages share one resource dictionary; only page 2 draws the form that
// shows the redacted word. Page 2 gets a redacted copy of the form, but the
// shared dictionary page 1 still names kept the original reachable, so the
// word was written to the output (and the verify pass did not notice).
func TestReviewPR3CoreRedactSharedResourcesFormLeak(t *testing.T) {
	objs := map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R >>",
		2:  "<< /Type /Pages /Kids [3 0 R 6 0 R] /Count 2 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources 10 0 R /Contents 5 0 R >>",
		6:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources 10 0 R /Contents 7 0 R >>",
		4:  "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		5:  kstream("", "BT /F1 12 Tf 20 150 Td (Hello world) Tj ET q 1 0 0 1 20 20 cm /Fa Do Q"),
		7:  kstream("", "BT /F1 12 Tf 20 150 Td (Second page) Tj ET q 1 0 0 1 20 20 cm /Fb Do Q"),
		10: "<< /Font << /F1 4 0 R >> /XObject << /Fa 11 0 R /Fb 12 0 R >> >>",
		11: kstream("/Type /XObject /Subtype /Form /BBox [0 0 100 100] /Resources << /Font << /F1 4 0 R >> >>", "BT /F1 12 Tf 10 10 Td (Plain words) Tj ET"),
		12: kstream("/Type /XObject /Subtype /Form /BBox [0 0 100 100] /Resources << /Font << /F1 4 0 R >> >>", "BT /F1 12 Tf 10 10 Td (Keep Zanzibar out) Tj ET"),
	}
	r := NewReaderOrFail(t, rawPDFOf(objs, ""))
	rd := Redact(r)
	rd.Text("Zanzibar")
	var out bytes.Buffer
	if _, err := rd.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if bytes.Contains(reviewPR3CoreDecodedObjects(t, out.Bytes()), []byte("Zanzibar")) {
		t.Fatal("redacted word survives in the original form object still reachable from the shared resources")
	}
	back := NewReaderOrFail(t, out.Bytes())
	for i := 0; i < back.NumPages(); i++ {
		txt, err := back.PageText(i)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(txt, "Zanzibar") {
			t.Fatalf("page %d still reads the word: %q", i, txt)
		}
	}
	if txt, _ := back.PageText(1); !strings.Contains(txt, "Keep") || !strings.Contains(txt, "out") {
		t.Fatalf("page 2 lost the form's other words: %q", txt)
	}
}

// A form XObject the page names but never draws carries the redacted word.
// No page scan reaches it and the page-text check does not read it, so the
// output went out with the word in it; the verify pass must withhold it.
func TestReviewPR3CoreRedactUndrawnFormIsCaught(t *testing.T) {
	raw := kfix{
		res:  "/XObject << /Fx 6 0 R >>",
		objs: map[int]string{6: kstream("/Type /XObject /Subtype /Form /BBox [0 0 100 100] /Resources << /Font << /F1 4 0 R >> >>", "BT /F1 12 Tf 10 10 Td (Zanzibar) Tj ET")},
	}.pdf()
	rd := Redact(NewReaderOrFail(t, raw))
	rd.Text("Zanzibar")
	var out bytes.Buffer
	_, err := rd.WriteTo(&out)
	if err == nil && bytes.Contains(reviewPR3CoreDecodedObjects(t, out.Bytes()), []byte("Zanzibar")) {
		t.Fatal("redaction wrote the word inside an undrawn form XObject and reported success")
	}
}

// Linearizing a document with an interactive form: widgets (and their
// appearance streams) are reachable from /AcroForm, which ISO 32000-1 Annex
// F and qpdf treat as document-open objects (Part 4). Counting them as page
// objects made the page offset and shared object hint tables disagree with
// the layout qpdf --check-linearization computes.
func TestReviewPR3CoreLinearizeAcroFormHints(t *testing.T) {
	doc := New()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = byte(i)
	}
	im, err := doc.AddImage(img)
	if err != nil {
		t.Fatal(err)
	}
	var pages []*Page
	for i := 0; i < 4; i++ {
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(50, 50, "Hello page")
		p.DrawImage(im, 100, 100, 50, 50)
		if i < 3 {
			if err := p.AddTextField("f"+string(rune('a'+i)), 50, 200, 100, 20, FieldOptions{Value: "v"}); err != nil {
				t.Fatal(err)
			}
		}
		if i == 1 {
			if err := p.AddCheckbox("cb", 50, 300, 12, FieldOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		pages = append(pages, p)
	}
	doc.AddOutline(nil, "o1", pages[2], 0)
	out, err := LinearizePDF(docBytes(t, doc))
	if err != nil {
		t.Fatal(err)
	}
	assertLinearizedHeaderAndDict(t, out, 4)
	r := NewReaderOrFail(t, out)
	if fields := r.FormFields(); len(fields) != 4 {
		t.Fatalf("linearized copy has %d form fields, want 4", len(fields))
	}
	verifyLinearizedWithQPDF(t, out, "acroform.pdf")
}

// An incremental update now keeps an existing object's generation number
// when it rewrites it ("3 1 obj"), but references the update builds itself
// (the reordered /Kids here) still said "3 0 R". A reader that honours
// generation numbers — Poppler, qpdf — resolves those to null and loses the
// pages. Every reference written by the update must carry the generation of
// the object it names.
func TestReviewPR3CoreUpdateKeepsReferenceGenerations(t *testing.T) {
	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 1 R 6 1 R] /Count 2 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		6: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 7 0 R >>",
		4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		5: kstream("", "BT /F1 12 Tf 20 150 Td (First) Tj ET"),
		7: kstream("", "BT /F1 12 Tf 20 150 Td (Second) Tj ET"),
	}
	raw := rawPDFOf(objs, "")
	// Give both pages generation 1, in their headers and the xref.
	for _, num := range []int{3, 6} {
		hdr := []byte(fmt.Sprintf("\n%d 0 obj", num))
		at := bytes.Index(raw, hdr)
		raw[at+len(hdr)-5] = '1'
		off := fmt.Sprintf("%010d 00000 n", at+1)
		raw = bytes.Replace(raw, []byte(off), []byte(fmt.Sprintf("%010d 00001 n", at+1)), 1)
	}
	r := NewReaderOrFail(t, raw)
	if r.xref[3].gen != 1 || r.xref[6].gen != 1 {
		t.Fatalf("fixture: page generations %d %d, want 1 1", r.xref[3].gen, r.xref[6].gen)
	}
	u := Update(r)
	if err := u.SetPageOrder([]int{1, 0}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	back := NewReaderOrFail(t, out.Bytes())
	var check func(v any, depth int)
	check = func(v any, depth int) {
		if depth > 32 {
			return
		}
		switch x := v.(type) {
		case Ref:
			if e, ok := back.xref[x.Num]; ok && !e.inObjStm && e.offset >= 0 && e.gen != x.Gen {
				t.Errorf("reference %d %d R names an object whose generation is %d", x.Num, x.Gen, e.gen)
			}
		case Dict:
			for _, k := range sortedKeys(x) {
				check(x[k], depth+1)
			}
		case Array:
			for _, e := range x {
				check(e, depth+1)
			}
		case *rawStream:
			check(x.dict, depth+1)
		}
	}
	check(back.trailer, 0)
	for num := range back.xref {
		if obj, err := back.object(num); err == nil {
			check(obj, 0)
		}
	}
	if txt, _ := back.PageText(0); !strings.Contains(txt, "Second") {
		t.Fatalf("page order not applied: %q", txt)
	}
}
