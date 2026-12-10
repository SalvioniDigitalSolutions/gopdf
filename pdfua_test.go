package gopdf

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/xml"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func verifyXMLWellFormed(t *testing.T, raw []byte) {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		if _, err := dec.Token(); err != nil {
			if err == io.EOF {
				return
			}
			t.Fatalf("XMP XML is malformed: %v\n%s", err, string(raw))
		}
	}
}

func buildAccessiblePDFUADoc(t *testing.T, font *Font, compressObjs, alsoPDFA bool) *Document {
	t.Helper()
	doc := New()
	doc.CompressObjects = compressObjs
	doc.SetInfo(Info{
		Title:  "Accessible Annual Report",
		Author: "Test Author",
	})
	doc.docLang = "en-US"
	doc.SetPDFUA1(true)
	if alsoPDFA {
		doc.SetPDFA(PDFA2u)
	}

	p0 := doc.AddPageSize(Letter)
	p0.op("/H1 << /MCID 0 >> BDC")
	p0.SetFont(font, 18)
	p0.Text(72, 72, "Accessible Annual Report")
	p0.op("EMC")

	p0.op("/Figure << /MCID 1 >> BDC")
	p0.SetFillColor(RGB(40, 120, 200))
	p0.Rect(72, 120, 200, 100, Fill)
	p0.op("EMC")

	p1 := doc.AddPageSize(Letter)
	p1.op("/P << /MCID 0 >> BDC")
	p1.SetFont(font, 11)
	p1.Text(72, 72, "Second page body paragraph.")
	p1.op("EMC")

	doc.structElems = append(doc.structElems,
		docStructElem{role: "H1", page: p0, mcid: 0, actualText: "Accessible Annual Report"},
		docStructElem{
			role:    "Figure",
			page:    p0,
			mcid:    1,
			altText: "Bar chart of quarterly results",
			bbox:    [4]float64{72, 572, 272, 672},
			hasBBox: true,
		},
		docStructElem{role: "P", page: p1, mcid: 0, actualText: "Second page body paragraph."},
	)
	return doc
}

func TestPDFUAAuthoringAndCompliance(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	for _, compressObjs := range []bool{false, true} {
		name := "StandardXRef"
		if compressObjs {
			name = "CompressedObjStm"
		}
		t.Run(name, func(t *testing.T) {
			doc := buildAccessiblePDFUADoc(t, font, compressObjs, false)
			var buf bytes.Buffer
			if _, err := doc.WriteTo(&buf); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			pdfBytes := buf.Bytes()

			r := NewReaderOrFail(t, pdfBytes)
			if issues := CheckPDFUA(r); len(issues) != 0 {
				t.Fatalf("CheckPDFUA reported issues on conforming document: %v", issues)
			}
			if issues := CheckPDFUA(r); len(issues) != 0 {
				t.Fatalf("CheckPDFUA(r) reported issues: %v", issues)
			}

			// Verify /ViewerPreferences << /DisplayDocTitle true >> on /Catalog.
			vp, ok := r.resolve(r.Catalog()["ViewerPreferences"]).(Dict)
			if !ok {
				t.Fatalf("catalog missing /ViewerPreferences: %#v", r.Catalog())
			}
			if v, ok := r.resolve(vp["DisplayDocTitle"]).(bool); !ok || !v {
				t.Errorf("/ViewerPreferences /DisplayDocTitle = %#v, want true", vp["DisplayDocTitle"])
			}

			// Verify /Tabs /S on every page.
			if r.NumPages() != 2 {
				t.Fatalf("NumPages = %d, want 2", r.NumPages())
			}
			for i := 0; i < r.NumPages(); i++ {
				if tabs := r.resolve(r.pages[i].dict["Tabs"]); tabs != Name("S") {
					t.Errorf("page %d /Tabs = %#v, want /S", i, tabs)
				}
			}

			// Verify XMP contains pdfuaid:part=1 with exact AIIM namespace and valid XML.
			x := r.XMP()
			if len(x.Raw) == 0 {
				t.Fatal("XMP metadata missing")
			}
			verifyXMLWellFormed(t, x.Raw)
			xStr := string(x.Raw)
			if !strings.Contains(xStr, `xmlns:pdfuaid="http://www.aiim.org/pdfua/ns/id/"`) {
				t.Errorf("XMP missing pdfuaid namespace:\n%s", xStr)
			}
			if !strings.Contains(xStr, "<pdfuaid:part") || !strings.Contains(xStr, ">1</pdfuaid:part>") {
				t.Errorf("XMP missing pdfuaid:part=1:\n%s", xStr)
			}
			// Must NOT claim PDF/A when SetPDFA was not enabled.
			if strings.Contains(xStr, "pdfaid") {
				t.Errorf("PDF/UA-only XMP unexpectedly contains pdfaid:\n%s", xStr)
			}
			if len(r.CheckPDFA(PDFA2b)) == 0 {
				t.Error("PDF/UA-only document unexpectedly passed CheckPDFA(PDFA2b)")
			}

			if qpdfPath, err := exec.LookPath("qpdf"); err == nil {
				tmpFile := filepath.Join(t.TempDir(), "pdfua.pdf")
				if err := os.WriteFile(tmpFile, pdfBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command(qpdfPath, "--check", tmpFile).CombinedOutput(); err != nil {
					t.Fatalf("qpdf --check failed (%v):\n%s", err, string(out))
				}
			}
		})
	}
}

func TestPDFUAWithPDFA2uCombined(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	doc := buildAccessiblePDFUADoc(t, font, false, true)
	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo combined PDF/A-2u + PDF/UA-1: %v", err)
	}
	pdfBytes := buf.Bytes()

	r := NewReaderOrFail(t, pdfBytes)
	if issues := r.CheckPDFA(PDFA2u); len(issues) != 0 {
		t.Errorf("CheckPDFA(PDFA2u) issues: %v", issues)
	}
	if issues := CheckPDFUA(r); len(issues) != 0 {
		t.Errorf("CheckPDFUA issues: %v", issues)
	}

	x := r.XMP()
	verifyXMLWellFormed(t, x.Raw)
	xStr := string(x.Raw)
	for _, want := range []string{
		`xmlns:pdfaid="http://www.aiim.org/pdfa/ns/id/"`,
		`>2</pdfaid:part>`,
		`>U</pdfaid:conformance>`,
		`xmlns:pdfuaid="http://www.aiim.org/pdfua/ns/id/"`,
		`>1</pdfuaid:part>`,
	} {
		if !strings.Contains(xStr, want) {
			t.Errorf("combined XMP missing %q:\n%s", want, xStr)
		}
	}

	// Disabling PDF/UA after enabling removes PDF/UA entries cleanly.
	docOff := New()
	docOff.SetInfo(Info{Title: "Disabled UA"})
	docOff.SetPDFUA1(true)
	docOff.SetPDFUA1(false)
	docOff.AddPage()
	rOff := NewReaderOrFail(t, docBytes(t, docOff))
	if rOff.Catalog()["ViewerPreferences"] != nil {
		t.Error("ViewerPreferences emitted after SetPDFUA1(false)")
	}
	if rOff.pages[0].dict["Tabs"] != nil {
		t.Error("/Tabs emitted after SetPDFUA1(false)")
	}
	if strings.Contains(string(rOff.XMP().Raw), "pdfuaid") {
		t.Error("pdfuaid emitted after SetPDFUA1(false)")
	}

	if qpdfPath, err := exec.LookPath("qpdf"); err == nil {
		tmpFile := filepath.Join(t.TempDir(), "pdfa_pdfua.pdf")
		if err := os.WriteFile(tmpFile, pdfBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(qpdfPath, "--check", tmpFile).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check failed (%v):\n%s", err, string(out))
		}
	}
}

func TestPDFUAStructElemAltAndBBoxSerialization(t *testing.T) {
	for _, compressObjs := range []bool{false, true} {
		name := "StandardXRef"
		if compressObjs {
			name = "CompressedObjStm"
		}
		t.Run(name, func(t *testing.T) {
			doc := New()
			doc.CompressObjects = compressObjs
			doc.docLang = "en"
			doc.SetPDFUA1(true)
			doc.SetInfo(Info{Title: "Struct Attrs Test"})

			p := doc.AddPageSize(Letter)
			p.SetFont(Helvetica, 10)
			for mcid := 0; mcid < 4; mcid++ {
				p.op("/P << /MCID %d >> BDC", mcid)
				p.Text(72, float64(100+mcid*20), "item")
				p.op("EMC")
			}

			doc.structElems = append(doc.structElems,
				// 0: plain element (no /Alt, no /A)
				docStructElem{role: "P", page: p, mcid: 0, actualText: "plain"},
				// 1: Figure with /Alt and Layout /BBox only
				docStructElem{
					role:    "Figure",
					page:    p,
					mcid:    1,
					altText: "Diagram showing architecture",
					bbox:    [4]float64{72, 400, 520.5, 700},
					hasBBox: true,
				},
				// 2: Table with 1 cell having Table span only and 1 cell having BOTH Table spans + Layout BBox + Alt
				docStructElem{
					role: "Table",
					children: []docStructElem{
						{
							role: "TR",
							children: []docStructElem{
								{
									role:       "TH",
									page:       p,
									mcid:       2,
									actualText: "Header",
									colSpan:    2,
								},
								{
									role:       "TD",
									page:       p,
									mcid:       3,
									actualText: "Merged",
									altText:    "Merged summary cell",
									colSpan:    2,
									rowSpan:    3,
									bbox:       [4]float64{100, 200, 300, 260},
									hasBBox:    true,
								},
							},
						},
					},
				},
			)

			var buf bytes.Buffer
			if _, err := doc.WriteTo(&buf); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			pdfBytes := buf.Bytes()
			r := NewReaderOrFail(t, pdfBytes)

			// Verify Reader.Structure() and StructText() pick up /Alt.
			structText := r.StructText()
			if !strings.Contains(structText, "Diagram showing architecture") {
				t.Errorf("StructText() missing Figure /Alt: %q", structText)
			}

			// Inspect raw /StructTreeRoot -> /Document -> kids.
			rootDict := r.resolve(r.Catalog()["StructTreeRoot"]).(Dict)
			docDict := r.resolve(r.resolve(rootDict["K"]).(Array)[0]).(Dict)
			topKids := r.resolve(docDict["K"]).(Array)
			if len(topKids) != 3 {
				t.Fatalf("expected 3 top-level struct kids, got %d", len(topKids))
			}

			// 0: plain P -> no /A, no /Alt
			plainDict := r.resolve(topKids[0]).(Dict)
			if plainDict["A"] != nil || plainDict["Alt"] != nil {
				t.Errorf("plain P unexpectedly has /A=%v /Alt=%v", plainDict["A"], plainDict["Alt"])
			}

			// 1: Figure -> /Alt + single /A << /O /Layout /BBox [...] >>
			figDict := r.resolve(topKids[1]).(Dict)
			if alt, ok := r.resolve(figDict["Alt"]).(String); !ok || decodeTextString(alt) != "Diagram showing architecture" {
				t.Errorf("Figure /Alt = %#v", figDict["Alt"])
			}
			figAttr, ok := r.resolve(figDict["A"]).(Dict)
			if !ok {
				t.Fatalf("Figure /A is not a Dict: %#v", figDict["A"])
			}
			if figAttr["O"] != Name("Layout") {
				t.Errorf("Figure /A /O = %#v, want /Layout", figAttr["O"])
			}
			figBBox := floatArray(r, figAttr["BBox"])
			if !reflect.DeepEqual(figBBox, []float64{72, 400, 520.5, 700}) {
				t.Errorf("Figure /BBox = %v, want [72 400 520.5 700]", figBBox)
			}

			// 2: Table -> TR -> [TH, TD]
			tblDict := r.resolve(topKids[2]).(Dict)
			trDict := r.resolve(r.resolve(tblDict["K"]).(Array)[0]).(Dict)
			cells := r.resolve(trDict["K"]).(Array)
			thDict := r.resolve(cells[0]).(Dict)
			tdDict := r.resolve(cells[1]).(Dict)

			// TH: single /A << /O /Table /ColSpan 2 >>
			thAttr, ok := r.resolve(thDict["A"]).(Dict)
			if !ok || thAttr["O"] != Name("Table") || thAttr["ColSpan"] != int64(2) {
				t.Errorf("TH /A = %#v, want single Table Dict with ColSpan=2", thDict["A"])
			}

			// TD: combined /A array [ << /O /Table /ColSpan 2 /RowSpan 3 >> << /O /Layout /BBox [100 200 300 260] >> ] + /Alt
			if alt, ok := r.resolve(tdDict["Alt"]).(String); !ok || decodeTextString(alt) != "Merged summary cell" {
				t.Errorf("TD /Alt = %#v", tdDict["Alt"])
			}
			tdAttrs, ok := r.resolve(tdDict["A"]).(Array)
			if !ok || len(tdAttrs) != 2 {
				t.Fatalf("TD /A = %#v, want 2-element Array", tdDict["A"])
			}
			tblPart, ok1 := r.resolve(tdAttrs[0]).(Dict)
			layPart, ok2 := r.resolve(tdAttrs[1]).(Dict)
			if !ok1 || !ok2 {
				t.Fatalf("TD /A elements not Dicts: %#v", tdAttrs)
			}
			if tblPart["O"] != Name("Table") || tblPart["ColSpan"] != int64(2) || tblPart["RowSpan"] != int64(3) {
				t.Errorf("TD /A[0] = %#v, want Table ColSpan=2 RowSpan=3", tblPart)
			}
			if layPart["O"] != Name("Layout") {
				t.Errorf("TD /A[1] /O = %#v, want /Layout", layPart["O"])
			}
			tdBBox := floatArray(r, layPart["BBox"])
			if !reflect.DeepEqual(tdBBox, []float64{100, 200, 300, 260}) {
				t.Errorf("TD /A[1] /BBox = %v, want [100 200 300 260]", tdBBox)
			}

			if qpdfPath, err := exec.LookPath("qpdf"); err == nil {
				tmpFile := filepath.Join(t.TempDir(), "struct_bbox.pdf")
				if err := os.WriteFile(tmpFile, pdfBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command(qpdfPath, "--check", tmpFile).CombinedOutput(); err != nil {
					t.Fatalf("qpdf --check failed (%v):\n%s", err, string(out))
				}
			}
		})
	}
}

func TestPDFUACheckDetectsAllViolations(t *testing.T) {
	// 1. Nil reader safety.
	if issues := CheckPDFUA(nil); len(issues) != 1 || issues[0].String() == "" {
		t.Fatalf("CheckPDFUA(nil) = %v, want 1 issue", issues)
	}

	// 2. Plain 2-page document failing every single PDF/UA-1 rule.
	doc := New()
	doc.SetInfo(Info{})
	p0 := doc.AddPage()
	p0.SetFont(Helvetica, 12)
	p0.Text(72, 100, "Page 1 unembedded font")
	p1 := doc.AddPage()
	p1.SetFont(TimesRoman, 12)
	p1.Text(72, 100, "Page 2 unembedded font")

	r := NewReaderOrFail(t, docBytes(t, doc))
	issues := CheckPDFUA(r)

	rules := make(map[string][]int)
	for _, iss := range issues {
		if iss.String() == "" {
			t.Errorf("empty String() for issue %+v", iss)
		}
		if iss.Page >= 0 && !strings.HasPrefix(iss.String(), "page ") {
			t.Errorf("page issue String() missing page prefix: %q", iss.String())
		}
		rules[iss.Rule] = append(rules[iss.Rule], iss.Page)
	}

	for _, wantDocRule := range []string{"MarkInfo", "StructTreeRoot", "Lang", "ViewerPreferences", "XMP", "Title"} {
		pages, ok := rules[wantDocRule]
		if !ok || len(pages) != 1 || pages[0] != -1 {
			t.Errorf("rule %q pages = %v, want [-1]", wantDocRule, pages)
		}
	}
	if !reflect.DeepEqual(rules["Tabs"], []int{0, 1}) {
		t.Errorf("Tabs issues pages = %v, want [0 1]", rules["Tabs"])
	}
	// gopdf shares the document font resource dictionary across pages, so both
	// unembedded standard fonts (Helvetica and Times-Roman) appear on pages 0 and 1.
	if !reflect.DeepEqual(rules["Font"], []int{0, 0, 1, 1}) {
		t.Errorf("Font issues pages = %v, want [0 0 1 1]", rules["Font"])
	}

	// 3. Attribute-form pdfuaid:part="1" in external XMP is accepted;
	// pdfaid-only XMP is rejected; /ViewerPreferences /DisplayDocTitle false is rejected.
	if !hasPDFUAXMP([]byte(`<rdf:Description pdfuaid:part="1"/>`)) {
		t.Error("hasPDFUAXMP rejected valid attribute form")
	}
	if hasPDFUAXMP([]byte(`<rdf:Description><pdfaid:part>2</pdfaid:part></rdf:Description>`)) {
		t.Error("hasPDFUAXMP falsely accepted pdfaid-only XMP")
	}

	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	baseDoc := buildAccessiblePDFUADoc(t, font, false, false)
	baseReader := NewReaderOrFail(t, docBytes(t, baseDoc))

	// Flip /DisplayDocTitle to false and page 1 /Tabs to /R via Updater.
	u := Update(baseReader)
	if err := u.SetCatalogEntry("ViewerPreferences", Dict{"DisplayDocTitle": false}); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageEntry(1, "Tabs", Name("R")); err != nil {
		t.Fatal(err)
	}
	var modBuf bytes.Buffer
	if _, err := u.WriteTo(&modBuf); err != nil {
		t.Fatal(err)
	}
	modIssues := CheckPDFUA(NewReaderOrFail(t, modBuf.Bytes()))
	if len(modIssues) != 2 {
		t.Fatalf("expected exactly 2 issues (ViewerPreferences + page 1 Tabs), got %d: %v", len(modIssues), modIssues)
	}
	if modIssues[0].Rule != "ViewerPreferences" || modIssues[0].Page != -1 {
		t.Errorf("issue[0] = %+v, want ViewerPreferences on page -1", modIssues[0])
	}
	if modIssues[1].Rule != "Tabs" || modIssues[1].Page != 1 {
		t.Errorf("issue[1] = %+v, want Tabs on page 1", modIssues[1])
	}
}

func makeTestSigningCert(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "PDFUA Test Signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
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

func TestInspectDigitalSignatures(t *testing.T) {
	// 1. Nil and unsigned document.
	if got := InspectDigitalSignatures(nil); len(got) != 0 {
		t.Fatalf("InspectDigitalSignatures(nil) = %v, want empty", got)
	}
	plainDoc := New()
	p := plainDoc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 100, "Unsigned document")
	plainBytes := docBytes(t, plainDoc)
	if got := InspectDigitalSignatures(NewReaderOrFail(t, plainBytes)); len(got) != 0 {
		t.Fatalf("unsigned doc returned %v, want empty", got)
	}

	// 2. Real cryptographically signed PDF (two incremental signatures).
	cert, key := makeTestSigningCert(t)
	u1 := Update(NewReaderOrFail(t, plainBytes))
	if err := u1.Sign(SignOptions{
		Certificate: cert,
		Key:         key,
		FieldName:   "ReviewSig",
		Name:        "Reviewer",
	}); err != nil {
		t.Fatal(err)
	}
	var signed1 bytes.Buffer
	if _, err := u1.WriteTo(&signed1); err != nil {
		t.Fatal(err)
	}
	u2 := Update(NewReaderOrFail(t, signed1.Bytes()))
	if err := u2.Sign(SignOptions{
		Certificate: cert,
		Key:         key,
		FieldName:   "ApprovalSig",
		Name:        "Approver",
	}); err != nil {
		t.Fatal(err)
	}
	var signed2 bytes.Buffer
	if _, err := u2.WriteTo(&signed2); err != nil {
		t.Fatal(err)
	}
	gotReal := InspectDigitalSignatures(NewReaderOrFail(t, signed2.Bytes()))
	wantReal := []string{"ApprovalSig", "ReviewSig"}
	if !reflect.DeepEqual(gotReal, wantReal) {
		t.Errorf("multi-signed PDF got %v, want %v", gotReal, wantReal)
	}

	// 3. Nested AcroForm /Fields -> /Kids (with unsigned placeholder ignored),
	// standalone page /Annots signature widget, and Catalog /Perms (/DocMDP + /UR3).
	rBase := NewReaderOrFail(t, plainBytes)
	u := Update(rBase)

	sigValNested := u.AddObject(Dict{
		"Type":      Name("Sig"),
		"Filter":    Name("Adobe.PPKLite"),
		"SubFilter": Name("adbe.pkcs7.detached"),
		"ByteRange": Array{int64(0), int64(10), int64(20), int64(30)},
		"Contents":  String("\x00"),
	})
	childSigned := u.AddObject(Dict{
		"T": String(textStringBytes("Legal")),
		"V": sigValNested,
	})
	// Unsigned placeholder field without /V must NOT be reported.
	childUnsigned := u.AddObject(Dict{
		"T": String(textStringBytes("PendingPlaceholder")),
	})
	// Parent group setting inherited /FT /Sig and /T (Approvals).
	parentGroup := u.AddObject(Dict{
		"FT":   Name("Sig"),
		"T":    String(textStringBytes("Approvals")),
		"Kids": Array{childSigned, childUnsigned},
	})
	// Direct certifying field whose /V is ALSO referenced by /Perms /DocMDP
	// (must deduplicate to "CertSig" rather than adding a phantom "DocMDP").
	sigValCert := u.AddObject(Dict{
		"Type":      Name("Sig"),
		"Filter":    Name("Adobe.PPKLite"),
		"ByteRange": Array{int64(0), int64(1), int64(2), int64(3)},
		"Contents":  String("\x00"),
	})
	certField := u.AddObject(Dict{
		"FT": Name("Sig"),
		"T":  String(textStringBytes("CertSig")),
		"V":  sigValCert,
	})

	// Standalone page /Annots signature widget NOT listed in AcroForm /Fields.
	sigValAnnot := u.AddObject(Dict{
		"Type":      Name("Sig"),
		"Filter":    Name("Adobe.PPKLite"),
		"SubFilter": Name("ETSI.CAdES.detached"),
		"Contents":  String("\x00"),
	})
	annotWidget := u.AddObject(Dict{
		"Type":    Name("Annot"),
		"Subtype": Name("Widget"),
		"FT":      Name("Sig"),
		"T":       String(textStringBytes("PageOnlySig")),
		"Rect":    Array{0.0, 0.0, 100.0, 30.0},
		"V":       sigValAnnot,
	})

	// Standalone /Perms /UR3 signature dict (not linked to any AcroForm field).
	sigValUR3 := u.AddObject(Dict{
		"Type":      Name("Sig"),
		"Filter":    Name("Adobe.PPKLite"),
		"SubFilter": Name("adbe.pkcs7.sha1"),
		"Contents":  String("\x00"),
	})

	if err := u.SetCatalogEntry("AcroForm", Dict{
		"Fields":   Array{parentGroup, certField},
		"SigFlags": int64(3),
	}); err != nil {
		t.Fatal(err)
	}
	if err := u.SetCatalogEntry("Perms", Dict{
		"DocMDP": sigValCert, // same indirect ref as CertSig -> deduplicated
		"UR3":    sigValUR3,  // standalone -> reported as "UR3"
	}); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageEntry(0, "Annots", Array{annotWidget, certField}); err != nil {
		t.Fatal(err)
	}

	var complexBuf bytes.Buffer
	if _, err := u.WriteTo(&complexBuf); err != nil {
		t.Fatal(err)
	}
	gotComplex := InspectDigitalSignatures(NewReaderOrFail(t, complexBuf.Bytes()))
	wantComplex := []string{"Approvals.Legal", "CertSig", "PageOnlySig", "UR3"}
	if !reflect.DeepEqual(gotComplex, wantComplex) {
		t.Errorf("complex PDF signatures got %v, want %v", gotComplex, wantComplex)
	}

	// 4. Standalone /Perms /DocMDP (with no AcroForm at all) is reported as "DocMDP".
	uDocMDP := Update(NewReaderOrFail(t, plainBytes))
	standaloneMDP := uDocMDP.AddObject(Dict{
		"Type":      Name("Sig"),
		"Filter":    Name("Adobe.PPKLite"),
		"ByteRange": Array{int64(0), int64(1), int64(2), int64(3)},
		"Contents":  String("\x00"),
	})
	if err := uDocMDP.SetCatalogEntry("Perms", Dict{"DocMDP": standaloneMDP}); err != nil {
		t.Fatal(err)
	}
	var mdpBuf bytes.Buffer
	if _, err := uDocMDP.WriteTo(&mdpBuf); err != nil {
		t.Fatal(err)
	}
	gotMDP := InspectDigitalSignatures(NewReaderOrFail(t, mdpBuf.Bytes()))
	if !reflect.DeepEqual(gotMDP, []string{"DocMDP"}) {
		t.Errorf("standalone DocMDP got %v, want [DocMDP]", gotMDP)
	}

	// 5. Cycle safety: cyclic /Kids must terminate cleanly without hanging.
	uCycle := Update(NewReaderOrFail(t, plainBytes))
	loopRef := uCycle.AddObject(Dict{"FT": Name("Sig"), "T": String("Loop")})
	uCycle.set(loopRef.Num, Dict{
		"FT":   Name("Sig"),
		"T":    String("Loop"),
		"Kids": Array{loopRef},
	})
	if err := uCycle.SetCatalogEntry("AcroForm", Dict{"Fields": Array{loopRef}}); err != nil {
		t.Fatal(err)
	}
	var cycleBuf bytes.Buffer
	if _, err := uCycle.WriteTo(&cycleBuf); err != nil {
		t.Fatal(err)
	}
	if got := InspectDigitalSignatures(NewReaderOrFail(t, cycleBuf.Bytes())); len(got) != 0 {
		t.Errorf("cyclic unsigned field returned %v, want empty", got)
	}
}
