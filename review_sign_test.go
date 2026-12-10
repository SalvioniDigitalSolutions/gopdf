package gopdf

import (
	"bytes"
	"crypto/x509"
	"strings"
	"testing"
)

// The OS-pool refusal reads crypto/x509.CertPool's unexported flag by
// reflection. Should the flag ever be renamed or retyped, the check must
// refuse to verify rather than wave every pool through (on macOS and
// Windows a system pool hands verification to the platform verifier,
// which may fetch AIA, OCSP and CRL data over the network).
func TestReviewSignSystemPoolCheckFailsClosed(t *testing.T) {
	if err := checkOfflineVerifyRoots(x509.NewCertPool()); err != nil {
		t.Fatalf("an explicit pool was refused: %v", err)
	}
	saved := certPoolSystemField
	defer func() { certPoolSystemField = saved }()
	for _, field := range []string{"noSuchField", "lazyCerts"} {
		certPoolSystemField = field
		if err := checkOfflineVerifyRoots(x509.NewCertPool()); err == nil {
			t.Errorf("with the flag looked up as %q the pool was accepted; want a refusal", field)
		}
	}

	cert, key := testSigner(t, "Pool Probe")
	_, signed := signedFixture(t, SignOptions{Certificate: cert, Key: key})
	r, err := NewReader(signed)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	certPoolSystemField = "noSuchField"
	if _, err := r.Signatures()[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Error("VerifyWith accepted a pool whose system flag could not be read")
	}
}

// Signing a signed document with the default field name created a second
// field named "Signature1": two fields with one fully qualified name are
// one field to a reader, holding two different values.
func TestReviewSignDefaultFieldNameIsUnique(t *testing.T) {
	cert1, key1 := testSigner(t, "First")
	_, once := signedFixture(t, SignOptions{Certificate: cert1, Key: key1})
	r, err := NewReader(once)
	if err != nil {
		t.Fatal(err)
	}
	cert2, key2 := testSigner(t, "Second")
	u := Update(r)
	if err := u.Sign(SignOptions{Certificate: cert2, Key: key2}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r2, err := NewReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sigs := r2.Signatures()
	if len(sigs) != 2 {
		t.Fatalf("found %d signatures, want 2", len(sigs))
	}
	if sigs[0].Field == sigs[1].Field {
		t.Fatalf("both signatures sit in a field named %q", sigs[0].Field)
	}
	for _, s := range sigs {
		if err := s.Verify(); err != nil {
			t.Errorf("%s: %v", s.Field, err)
		}
	}

	// A name that is already taken is refused rather than duplicated.
	u = Update(r)
	err = u.Sign(SignOptions{Certificate: cert2, Key: key2, FieldName: sigs[0].Field})
	if err == nil || !strings.Contains(err.Error(), "already has a field") {
		t.Errorf("signing into a taken field name: err = %v, want a refusal", err)
	}
}

// A certification with /P 2 permits filling in forms and signing. An empty
// signature field added afterwards is neither: it is a new form field, and
// with an appearance of its own it draws whatever it likes over the
// certified page. It was waved through as if it were a co-signature.
func TestReviewSignDocMDPUnsignedSignatureFieldOverlay(t *testing.T) {
	_, signerCert, signerKey, _, _ := makeLocalSignerAndTSA(t)
	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "Pay 100 EUR")
	write := func(u *Updater) []byte {
		t.Helper()
		var b bytes.Buffer
		if _, err := u.WriteTo(&b); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	u := Update(NewReaderOrFail(t, docBytes(t, doc)))
	if err := u.Sign(SignOptions{Certificate: signerCert, Key: signerKey, CertifyPermissions: 2, FieldName: "Certifier"}); err != nil {
		t.Fatal(err)
	}
	certified := write(u)

	r := NewReaderOrFail(t, certified)
	u = Update(r)
	ap := u.add(&rawStream{
		dict: Dict{"Type": Name("XObject"), "Subtype": Name("Form"), "BBox": Array{0.0, 0.0, 200.0, 50.0}},
		data: []byte("1 1 1 rg 0 0 200 50 re f 0 g BT /Helv 12 Tf 5 20 Td (Pay 100000 EUR) Tj ET"),
	})
	overlay := u.add(Dict{
		"FT": Name("Sig"), "T": String("Overlay"), "Type": Name("Annot"), "Subtype": Name("Widget"),
		"Rect": Array{60.0, 700.0, 260.0, 750.0}, "F": int64(4), "AP": Dict{"N": Ref{Num: ap}},
	})
	catNum, root, err := u.catalogForEdit()
	if err != nil {
		t.Fatal(err)
	}
	acro := cloneDict(u.resolveForEdit(root["AcroForm"]).(Dict))
	fields, _ := u.resolveForEdit(acro["Fields"]).(Array)
	acro["Fields"] = append(append(Array{}, fields...), Ref{Num: overlay})
	root["AcroForm"] = acro
	u.set(catNum, root)
	pageNum, _ := r.pageObjectNumber(0)
	page := cloneDict(u.pageDict(pageNum, 0))
	annots, _ := u.resolveForEdit(page["Annots"]).(Array)
	page["Annots"] = append(append(Array{}, annots...), Ref{Num: overlay})
	u.set(pageNum, page)
	tampered := write(u)

	var certifier Signature
	for _, s := range NewReaderOrFail(t, tampered).Signatures() {
		if s.Field == "Certifier" {
			certifier = s
		}
	}
	viols, err := certifier.VerifyIncrementalChanges()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range viols {
		found = found || v.Code == "DOCMDP_FIELD_ADDED"
	}
	if !found {
		t.Errorf("an empty, visible signature field added under /DocMDP /P 2 was not reported: %+v", viols)
	}

	// A real co-signature is still permitted.
	u = Update(NewReaderOrFail(t, certified))
	if err := u.Sign(SignOptions{Certificate: signerCert, Key: signerKey}); err != nil {
		t.Fatal(err)
	}
	for _, s := range NewReaderOrFail(t, write(u)).Signatures() {
		if s.Field != "Certifier" {
			continue
		}
		viols, err := s.VerifyIncrementalChanges()
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range viols {
			t.Errorf("co-signature reported as %s: %s", v.Code, v.Message)
		}
	}
}
