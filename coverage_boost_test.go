package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"image"
	"image/color"
	"math/big"
	"strings"
	"testing"
	"time"
)

func TestCoveragePredictorsAndFunctions(t *testing.T) {
	r := &Reader{}
	// PNG predictors 0 (None), 1 (Sub), 2 (Up), 3 (Average), 4 (Paeth) + invalid 9.
	row0 := []byte{0, 10, 20, 30, 40}
	row1 := []byte{1, 5, 5, 5, 5}
	row2 := []byte{2, 1, 2, 3, 4}
	row3 := []byte{3, 2, 2, 2, 2}
	row4 := []byte{4, 1, 1, 1, 1}
	all := append(append(append(append(append([]byte(nil), row0...), row1...), row2...), row3...), row4...)
	out, err := applyPredictor(all, Dict{"Predictor": int64(15), "Colors": int64(1), "BitsPerComponent": int64(8), "Columns": int64(4)}, r)
	if err != nil || len(out) != 20 {
		t.Fatalf("PNG predictors: len=%d err=%v", len(out), err)
	}
	// Paeth branches: a wins, b wins, c wins
	for _, tc := range []struct{ a, b, c, want byte }{
		{10, 20, 20, 10}, // a wins
		{20, 10, 20, 10}, // b wins
		{10, 20, 15, 15}, // c wins
		{10, 10, 10, 10},
		{0, 255, 255, 0},
		{50, 40, 10, 50},
		{10, 50, 20, 50},
		{10, 20, 30, 10},
	} {
		if got := paeth(tc.a, tc.b, tc.c); got != tc.want {
			t.Errorf("paeth(%d, %d, %d) = %d, want %d", tc.a, tc.b, tc.c, got, tc.want)
		}
	}
	if _, err := applyPredictor([]byte{9, 1, 2, 3, 4}, Dict{"Predictor": int64(12), "Columns": int64(4)}, r); err == nil {
		t.Error("expected error on invalid PNG filter byte 9")
	}
	// TIFF predictor 2 (8-bit, 4-bit, and unsupported 12-bit)
	tiffData := []byte{10, 5, 5, 5}
	tiffOut, err := applyPredictor(tiffData, Dict{"Predictor": int64(2), "Colors": int64(1), "BitsPerComponent": int64(8), "Columns": int64(4)}, r)
	if err != nil || tiffOut[3] != 25 {
		t.Fatalf("TIFF predictor: %v err=%v", tiffOut, err)
	}
	if got4, err := applyPredictor([]byte{0x12}, Dict{"Predictor": int64(2), "BitsPerComponent": int64(4), "Columns": int64(2)}, r); err != nil || got4[0] != 0x13 {
		t.Errorf("4-bit TIFF predictor = %x err=%v, want 13", got4, err)
	}
	if _, err := applyPredictor([]byte{1, 2}, Dict{"Predictor": int64(2), "BitsPerComponent": int64(12), "Columns": int64(2)}, r); err == nil {
		t.Error("expected error on unsupported 12-bit TIFF predictor")
	}

	// Functions: array (sideBySide), evalN, evalScalarFunction, stitching, sampled 16-bit & 4-bit.
	exp1 := Dict{"FunctionType": int64(2), "Domain": Array{0.0, 1.0}, "C0": Array{0.0}, "C1": Array{1.0}, "N": 1.0}
	exp2 := Dict{"FunctionType": int64(2), "Domain": Array{0.0, 1.0}, "C0": Array{1.0}, "C1": Array{0.0}, "N": 1.0}
	sbs := loadFunction(r, Array{exp1, exp2})
	if sbs == nil {
		t.Fatal("loadFunction array returned nil")
	}
	if v := sbs.eval(0.25); len(v) != 2 || v[0] < 0.2 || v[1] < 0.7 {
		t.Errorf("sideBySide.eval = %v", v)
	}
	if v := evalFunction(sbs, []float64{0.25}); len(v) != 2 {
		t.Errorf("sideBySide.evalN = %v", v)
	}
	if evalScalarFunction(nil, 0.42) != 0.42 || evalScalarFunction(sbs, 0.25) < 0.2 {
		t.Error("evalScalarFunction failed")
	}
	if loadFunction(r, Array{}) != nil || loadFunction(r, Array{Dict{"FunctionType": int64(99)}}) != nil {
		t.Error("expected nil on invalid function array")
	}
	// Stitching function
	stitch := loadFunction(r, Dict{
		"FunctionType": int64(3),
		"Domain":       Array{0.0, 1.0},
		"Functions":    Array{exp1, exp2},
		"Bounds":       Array{0.5},
		"Encode":       Array{0.0, 1.0, 0.0, 1.0},
	})
	if stitch == nil || len(stitch.eval(0.25)) == 0 || len(stitch.eval(0.75)) == 0 {
		t.Error("stitching function failed")
	}
	// 16-bit sampled function (2 inputs -> 1 output)
	samp := loadFunction(r, &rawStream{
		dict: Dict{
			"FunctionType":  int64(0),
			"Domain":        Array{0.0, 1.0, 0.0, 1.0},
			"Range":         Array{0.0, 1.0},
			"Size":          Array{int64(2), int64(2)},
			"BitsPerSample": int64(16),
		},
		data: []byte{0, 0, 0x80, 0x00, 0x80, 0x00, 0xFF, 0xFF},
	})
	if samp == nil || len(evalFunction(samp, []float64{0.5, 0.5})) != 1 {
		t.Error("16-bit 2D sampled function failed")
	}
}

func TestCoverageRenderOperatorsSpacesAndAnnotations(t *testing.T) {
	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 200, H: 200})
	// Exercise stroke pattern, stroke CMYK, stroke spot, black point compensation,
	// Type3 TextWidth, plain BeginArtifact, and nested BeginTag!
	pat := doc.NewTilingPattern(10, 10, func(cell *Page) {
		cell.SetFillColor(RGB(0, 120, 200))
		cell.Rect(0, 0, 5, 5, Fill)
	})
	spot := doc.DefineSpotColor("CyanSpot", [4]float64{1, 0, 0, 0})
	t3 := doc.NewType3Font("MetricT3", 1000)
	t3.AddMaskGlyph('M', 750, func(g *Page) { g.Rect(0, 0, 600, 800, Fill) })
	if w := t3.Font().TextWidth("M?", 10); w <= 0 {
		t.Errorf("Type3 TextWidth = %g", w)
	}
	p.SetStrokePattern(pat)
	p.SetStrokeCMYK(0, 1, 0, 0)
	p.SetStrokeSpot(spot, 0.7)
	p.SetBlackPointCompensation("OFF")
	p.BeginArtifact("")
	p.Rect(5, 5, 10, 10, Stroke)
	p.EndArtifact()
	p.BeginTag("Sect", TagOptions{})
	p.BeginTag("P", TagOptions{Lang: "en"})
	p.SetFont(t3.Font(), 12)
	p.Text(20, 40, "M")
	p.EndTag()
	p.EndTag()

	raw := docBytes(t, doc)
	r0 := NewReaderOrFail(t, raw)

	// Add a comprehensive content stream exercising path, stroke, text, colour,
	// shading fallback, and CMYK overprint stroke operators!
	u := Update(r0)
	csStream := "" +
		"2 w 1 J 1 j 4 M [4 2] 0 d\n" +
		"0.2 G 0.1 0.2 0.3 RG 0 1 0 0 K\n" +
		"/DeviceGray CS 0.4 SC /DeviceRGB CS 0.2 0.4 0.6 SCN /DeviceCMYK CS 0 0 1 0 SCN\n" +
		"/CalGray cs 0.5 sc /CalRGB cs 0.1 0.5 0.9 sc /Lab cs 50 0 0 sc /Pattern cs\n" +
		"/Idx cs 1 sc /SepNoFn cs 0.5 sc /DevN cs 0.5 0.5 sc /BadICC cs 0.5 0.5 0.5 sc\n" +
		"10 10 m 30 10 l 30 30 15 30 v 10 20 10 15 y h f*\n" +
		"40 10 20 20 re B 70 10 20 20 re B* 100 10 20 20 re b 130 10 20 20 re b*\n" +
		"160 10 20 20 re s q 10 50 50 50 re W* n Q\n" +
		"/GSOP gs 0 0 1 0 K 10 120 m 90 120 l S\n" +
		"/ShSolid sh\n" +
		"BT /F1 10 Tf 12 TL 0.5 Tc 1 Tw 110 Tz 2 Ts 0 Tr 10 150 Td (hi) Tj T* (line2) ' 1 0.5 (line3) \" ET\n"

	idxStreamRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte{255, 0, 0, 0, 255, 0}})}
	badICCRef := Ref{Num: u.add(&rawStream{dict: Dict{"N": int64(3), "Alternate": Name("DeviceRGB")}, data: []byte("corrupt")})}
	cRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte(csStream)})}
	pageNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pageNum, 0))
	pd["Contents"] = cRef
	pd["Resources"] = Dict{
		"Font": Dict{
			"F1": Dict{"Type": Name("Font"), "Subtype": Name("Type1"), "BaseFont": Name("Helvetica")},
		},
		"ColorSpace": Dict{
			"Idx":     Array{Name("I"), Name("RGB"), int64(1), idxStreamRef},
			"SepNoFn": Array{Name("Separation"), Name("Spot"), Name("DeviceGray")},
			"DevN":    Array{Name("DeviceN"), Array{Name("C"), Name("M")}, Name("DeviceRGB")},
			"BadICC":  Array{Name("ICCBased"), badICCRef},
		},
		"ExtGState": Dict{
			"GSOP": Dict{"OP": true, "OPM": int64(1), "TR": Name("Identity")},
		},
		"Shading": Dict{
			// Unsupported ShadingType 9 triggers shadeSolid fallback cleanly.
			"ShSolid": Dict{"ShadingType": int64(9), "ColorSpace": Name("DeviceRGB")},
		},
	}
	// Also test synthesized annotations with QuadPoints, BS, Border, and no IC.
	pd["Annots"] = Array{
		Dict{
			"Type": Name("Annot"), "Subtype": Name("Highlight"),
			"Rect":       Array{10.0, 10.0, 60.0, 24.0},
			"QuadPoints": Array{10.0, 24.0, 60.0, 24.0, 10.0, 10.0, 60.0, 10.0},
			"BS":         Dict{"W": 2.0},
		},
		Dict{
			"Type": Name("Annot"), "Subtype": Name("Circle"),
			"Rect":   Array{70.0, 10.0, 100.0, 40.0},
			"Border": Array{0.0, 0.0, 1.5},
		},
		Dict{
			"Type": Name("Annot"), "Subtype": Name("Polygon"),
			"Rect":     Array{110.0, 10.0, 150.0, 40.0},
			"Vertices": Array{110.0, 10.0, 150.0, 10.0, 130.0, 40.0},
		},
	}
	u.set(pageNum, pd)
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true, IncludeAnnotations: true}); err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
}

func TestCoverageNavigationPDFXPDF20AndBoxes(t *testing.T) {
	// Box.Normalized on inverted coordinates + Effective*Box fallbacks + out-of-range errors.
	inv := Box{LLX: 200, LLY: 300, URX: 50, URY: 100}.Normalized()
	if inv != (Box{50, 100, 200, 300}) {
		t.Errorf("Normalized = %+v", inv)
	}
	pb := PageBoxes{MediaBox: Box{0, 0, 100, 200}}
	if pb.EffectiveBleedBox() != pb.MediaBox || pb.EffectiveArtBox() != pb.MediaBox {
		t.Error("EffectiveBleedBox/ArtBox fallback failed")
	}

	// Destination Fit variants, PDF 1.1 /Dests dict, OpenAction as dest array,
	// GoToE, multi-Next actions, multi-field Hide, JS stream, Collection multi-sort, nested DParts.
	doc := New()
	doc.Compress = false
	p1 := doc.AddPage()
	p2 := doc.AddPage()
	p1.SetUserUnit(0) // invalid ignored
	doc.AddNamedDestination("", p1, 0)
	doc.AddArticle(Article{}) // empty ignored
	doc.AddNamespace("")      // empty ignored
	doc.AttachAssociated("a.bin", []byte{1, 2}, "", "", "")
	p1.AttachAssociated("b.bin", []byte{3, 4}, "", "", "")
	left, top, right, bot, zoom := 10.0, 500.0, 200.0, 100.0, 1.5
	p1.AddActionLink(10, 10, 20, 20, Action{Type: "GoTo", Dest: &Destination{Page: 1, Fit: "FitH", Top: &top}})
	p1.AddActionLink(10, 35, 20, 20, Action{Type: "GoTo", Dest: &Destination{Page: 1, Fit: "FitV", Left: &left}})
	p1.AddActionLink(10, 60, 20, 20, Action{Type: "GoTo", Dest: &Destination{Page: 1, Fit: "FitR", Left: &left, Bottom: &bot, Right: &right, Top: &top}})
	p1.AddActionLink(10, 85, 20, 20, Action{Type: "GoToE", File: "emb.pdf", Dest: &Destination{Page: 0, Fit: "XYZ", Left: &left, Top: &top, Zoom: &zoom}})
	p1.AddActionLink(10, 110, 20, 20, Action{
		Type:   "Hide",
		Fields: []string{"f1", "f2"},
		Hide:   false,
		Next: []Action{
			{Type: "Named", Named: "FirstPage"},
			{Type: "Named", Named: "LastPage"},
		},
	})
	doc.SetCollection(Collection{
		View:     "D",
		SortKeys: []string{"Title", "Size"},
		SortAsc:  []bool{true, false},
	})
	doc.SetDParts([]DPart{
		{
			StartPage: -1, EndPage: -1,
			Metadata: map[string]string{"Group": "All"},
			Children: []DPart{
				{StartPage: 0, EndPage: 1, Metadata: map[string]string{"Leaf": "1-2"}},
			},
		},
	})
	_ = p2
	raw := docBytes(t, doc)
	r0 := NewReaderOrFail(t, raw)
	if _, err := r0.PageOutputIntents(99); err == nil {
		t.Error("expected out-of-range PageOutputIntents error")
	}
	if _, err := r0.PageAssociatedFiles(99); err == nil {
		t.Error("expected out-of-range PageAssociatedFiles error")
	}
	if _, err := r0.PageThumbnail(99); err == nil {
		t.Error("expected out-of-range PageThumbnail error")
	}
	if _, err := r0.PageTransition(99); err == nil {
		t.Error("expected out-of-range PageTransition error")
	}
	if _, err := r0.PageHalftones(99); err == nil {
		t.Error("expected out-of-range PageHalftones error")
	}
	if col := r0.Collection(); col == nil || len(col.SortKeys) != 2 || len(col.SortAsc) != 2 {
		t.Errorf("Collection multi-sort = %+v", col)
	}
	if dps := r0.DParts(); len(dps) != 1 || len(dps[0].Children) != 1 {
		t.Errorf("nested DParts = %+v", dps)
	}
	if annots, err := r0.Annotations(0); err != nil || len(annots) != 5 || len(annots[4].Action.Next) != 2 {
		t.Errorf("link actions = %+v, err=%v", annots, err)
	}

	// Incremental updates: clear ViewerPreferences / PageLayout / PageMode, PDF 1.1 /Dests, OpenAction dest array, JS stream.
	u := Update(r0)
	_ = u.SetViewerPreferences(ViewerPreferences{})
	_ = u.SetPageLayout("")
	_ = u.SetPageMode("")
	_ = u.SetPageTransition(0, PageTransition{Style: "Wipe"})
	if err := u.SetPageUserUnit(0, -1); err == nil {
		t.Error("expected error on negative UserUnit")
	}
	if err := u.SetNamedDestination("", 0, 0); err == nil {
		t.Error("expected error on empty dest name")
	}
	catNum, cat, err := u.catalogForEdit()
	if err != nil {
		t.Fatal(err)
	}
	p0Num, _ := r0.pageObjectNumber(0)
	cat["Dests"] = Dict{"legacy": Dict{"D": Array{Ref{Num: p0Num}, Name("Fit")}}}
	cat["OpenAction"] = Array{Ref{Num: p0Num}, Name("FitBH"), 400.0}
	u.set(catNum, cat)
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	r1 := NewReaderOrFail(t, out.Bytes())
	if ds := r1.NamedDestinations(); ds["legacy"].Fit != "Fit" || ds["legacy"].Page != 0 {
		t.Errorf("PDF 1.1 /Dests = %+v", ds)
	}
	if oaAct, oaDest := r1.OpenAction(); oaAct != nil || oaDest == nil || oaDest.Fit != "FitBH" {
		t.Errorf("OpenAction dest = (%+v, %+v)", oaAct, oaDest)
	}

	// PDF/X issue reporting + PDFXIssue.String().
	issues := r1.CheckPDFX(PDFX1a)
	if len(issues) == 0 {
		t.Fatal("expected PDF/X issues on non-PDF/X doc")
	}
	for _, iss := range issues {
		if iss.String() == "" {
			t.Error("empty PDFXIssue.String()")
		}
	}
}

func TestCoverageTimestampsPubKeyAndDSS(t *testing.T) {
	// Exercise RSA, ECDSA, and Ed25519 local BuildTimestampToken + ETSI.RFC3161 + SKI + error cases.
	rootCert, rsaCert, rsaKey, ecCert, ecKey := makeLocalSignerAndTSA(t)
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(99),
		Subject:      pkix.Name{CommonName: "Local Ed25519 TSA"},
		SubjectKeyId: []byte{1, 2, 3, 4, 5, 6, 7, 8},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	edDER, err := x509.CreateCertificate(rand.Reader, edTmpl, edTmpl, edPub, edPriv)
	if err != nil {
		t.Fatal(err)
	}
	edCert, err := x509.ParseCertificate(edDER)
	if err != nil {
		t.Fatal(err)
	}

	msg := []byte("document-signature-payload")
	for _, tc := range []struct {
		name  string
		cert  *x509.Certificate
		key   crypto.Signer
		chain []*x509.Certificate
	}{
		{"RSA", rsaCert, rsaKey, []*x509.Certificate{rootCert}},
		{"ECDSA", ecCert, ecKey, nil},
		{"Ed25519", edCert, edPriv, nil},
	} {
		tok, err := BuildTimestampToken(LocalTimestampOptions{
			Certificate: tc.cert,
			Key:         tc.key,
			Chain:       tc.chain,
		}, msg)
		if err != nil {
			t.Fatalf("BuildTimestampToken(%s): %v", tc.name, err)
		}
		ts := extractSignatureTimestamp(tok, "ETSI.RFC3161")
		if ts == nil || ts.TSA == nil {
			t.Fatalf("extractSignatureTimestamp(%s) returned nil", tc.name)
		}
		// Verify ETSI.RFC3161 document timestamp against ByteRange covering msg.
		fakeData := append([]byte(nil), msg...)
		fakeData = append(fakeData, []byte("<0000>")...)
		sig := Signature{
			r:         &Reader{data: fakeData},
			subFilter: "ETSI.RFC3161",
			ByteRange: []int{0, len(msg), len(msg) + 6, 0},
			Timestamp: ts,
		}
		if err := sig.VerifyTimestamp(); err != nil {
			t.Fatalf("ETSI.RFC3161 VerifyTimestamp(%s): %v", tc.name, err)
		}
	}
	if _, err := BuildTimestampToken(LocalTimestampOptions{}, msg); err == nil {
		t.Error("expected error when TSA cert/key nil")
	}
	if err := (Signature{}).VerifyTimestamp(); err == nil {
		t.Error("expected error on signature without timestamp")
	}

	// findSignerCert with v3 SKI (context tag 0) and signerCertificate fallback.
	skiSID := asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, Bytes: edCert.SubjectKeyId}
	if c := findSignerCert([]*x509.Certificate{rsaCert, edCert}, skiSID); c != edCert {
		t.Error("findSignerCert SKI failed")
	}

	// DSS merge into existing DSS + empty DSS().
	doc := New()
	doc.AddPage()
	r0 := NewReaderOrFail(t, docBytes(t, doc))
	if r0.DSS() != nil {
		t.Error("expected nil DSS on fresh doc")
	}
	u1 := Update(r0)
	_ = u1.AddDSS(DSSData{Certs: [][]byte{rsaCert.Raw}, VRI: map[string]VRIEntry{"AAAA": {Certs: [][]byte{rsaCert.Raw}}}})
	var b1 bytes.Buffer
	_, _ = u1.WriteTo(&b1)
	r1 := NewReaderOrFail(t, b1.Bytes())
	u2 := Update(r1)
	_ = u2.AddDSS(DSSData{Certs: [][]byte{ecCert.Raw}, VRI: map[string]VRIEntry{"BBBB": {CRLs: [][]byte{[]byte("crl")}}}})
	var b2 bytes.Buffer
	_, _ = u2.WriteTo(&b2)
	r2 := NewReaderOrFail(t, b2.Bytes())
	if dss := r2.DSS(); dss == nil || len(dss.Certs) != 2 || len(dss.VRI) != 2 {
		t.Errorf("merged DSS = %+v", dss)
	}

	// Public-key encryption error cases & unencrypted open.
	badDoc1 := New()
	badDoc1.AddPage()
	badDoc1.EncryptPublicKey(nil, AES128)
	if _, err := badDoc1.WriteTo(&bytes.Buffer{}); err == nil {
		t.Error("expected error with 0 recipients")
	}
	badDoc2 := New()
	badDoc2.AddPage()
	badDoc2.EncryptPublicKey([]Recipient{{Certificate: edCert}}, AES128)
	if _, err := badDoc2.WriteTo(&bytes.Buffer{}); err == nil {
		t.Error("expected error with unsupported Ed25519 recipient")
	}
	// Unencrypted PDF opened via NewReaderPublicKey succeeds seamlessly.
	if _, err := NewReaderPublicKey(b1.Bytes(), rsaCert, rsaKey); err != nil {
		t.Errorf("NewReaderPublicKey on unencrypted doc: %v", err)
	}
}

func TestCoverageImageExtractCMapLinearizeAndKeepOnly(t *testing.T) {
	// 1. fitDeclared across Gray, Gray16, CMYK, NRGBA, RGBA, YCbCr.
	for _, img := range []image.Image{
		image.NewGray(image.Rect(0, 0, 4, 4)),
		image.NewGray16(image.Rect(0, 0, 4, 4)),
		image.NewCMYK(image.Rect(0, 0, 4, 4)),
		image.NewNRGBA(image.Rect(0, 0, 4, 4)),
		image.NewRGBA(image.Rect(0, 0, 4, 4)),
		image.NewYCbCr(image.Rect(0, 0, 4, 4), image.YCbCrSubsampleRatio444),
	} {
		out := fitDeclared(img, 2, 2)
		if out.Bounds().Dx() != 2 || out.Bounds().Dy() != 2 {
			t.Errorf("fitDeclared(%T) = %v, want 2x2", img, out.Bounds())
		}
	}
	// expandPalette on DeviceGray, DeviceCMYK, DeviceRGB.
	if len(expandPalette("DeviceGray", []byte{10, 20})) != 6 {
		t.Error("expandPalette gray")
	}
	if len(expandPalette("DeviceCMYK", []byte{0, 255, 255, 0})) != 3 {
		t.Error("expandPalette cmyk")
	}
	if len(expandPalette("DeviceRGB", []byte{1, 2, 3})) != 3 {
		t.Error("expandPalette rgb")
	}

	// 2. Predefined CJK CMap loading across all major families.
	for _, name := range []string{
		"Identity-H", "Identity-V",
		"UniGB-UCS2-H", "UniGB-UTF16-V",
		"UniCNS-UCS2-H", "UniCNS-UTF16-V",
		"UniJIS-UCS2-H", "UniJIS-UTF16-V",
		"UniKS-UCS2-H", "UniKS-UTF16-V",
		"90ms-RKSJ-H", "GBK-EUC-H", "B5pc-H", "KSCms-UHC-H",
	} {
		cm := loadEncodingCMap(&Reader{}, Name(name))
		if cm == nil {
			t.Errorf("loadEncodingCMap(%q) returned nil", name)
		}
	}

	// 3. Linearize with Part 8 shared objects (shared between pages 1 & 2, NOT page 0)
	// and outlines with PageMode UseNone (outlines in Part 9) + error cases.
	doc := New()
	doc.SetPageMode("UseNone")
	p0 := doc.AddPage()
	p0.SetFont(Courier, 12)
	p0.Text(50, 50, "Cover")
	sharedImg := image.NewRGBA(image.Rect(0, 0, 2, 2))
	sharedImg.SetRGBA(0, 0, color.RGBA{255, 0, 0, 255})
	imObj, err := doc.AddImage(sharedImg)
	if err != nil {
		t.Fatal(err)
	}
	p1 := doc.AddPage()
	p1.SetFont(Helvetica, 12)
	p1.DrawImage(imObj, 10, 10, 20, 20)
	p1.Text(50, 50, "Body 1")
	p2 := doc.AddPage()
	p2.SetFont(Helvetica, 12)
	p2.DrawImage(imObj, 10, 10, 20, 20)
	p2.Text(50, 50, "Body 2")
	doc.AddOutline(nil, "Body", p1, 50)
	rLinSrc := NewReaderOrFail(t, docBytes(t, doc))
	var linOut bytes.Buffer
	if err := Linearize(rLinSrc, &linOut); err != nil {
		t.Fatalf("Linearize(Part8+Part9Outlines): %v", err)
	}
	if !NewReaderOrFail(t, linOut.Bytes()).IsLinearized() {
		t.Error("expected IsLinearized() true")
	}
	if err := Linearize(nil, &bytes.Buffer{}); err == nil {
		t.Error("expected error on nil reader")
	}

	// 4. KeepOnly on a tagged document with MCR, ParentTree, RoleMap, Attributes, NamedDests, and Spot/Calibrated spaces.
	kdoc := New()
	kdoc.EnableTagging("en")
	kdoc.SetRoleMap(map[string]string{"Lead": "P"})
	kp := kdoc.AddPage()
	kp.SetFont(Helvetica, 12)
	kdoc.AddNamedDestination("top", kp, 40)
	kdoc.AddOutline(nil, "Top", kp, 40)
	kp.BeginTag("Lead", TagOptions{Alt: "Intro", ActualText: "Intro"})
	kp.Text(40, 60, "Intro paragraph")
	kp.EndTag()
	kraw := docBytes(t, kdoc)
	kr0 := NewReaderOrFail(t, kraw)
	// Inject /A attribute dictionary onto a struct elem + MCR dict to exercise keepOnly structRef & attributes.
	ku := Update(kr0)
	if stRoot, ok := kr0.resolve(kr0.Catalog()["StructTreeRoot"]).(Dict); ok {
		if kRef, ok := stRoot["K"].(Ref); ok {
			if se, ok := kr0.resolve(kRef).(Dict); ok {
				se2 := cloneDict(se)
				se2["A"] = Dict{"O": Name("Layout"), "Placement": Name("Block")}
				p0Ref, _ := kr0.pageObjectNumber(0)
				if arr, ok := se2["K"].(Array); ok {
					se2["K"] = append(arr, Dict{"Type": Name("MCR"), "Pg": Ref{Num: p0Ref}, "MCID": int64(0)})
				} else if se2["K"] != nil {
					se2["K"] = Array{se2["K"], Dict{"Type": Name("MCR"), "Pg": Ref{Num: p0Ref}, "MCID": int64(0)}}
				}
				ku.set(kRef.Num, se2)
			}
		}
	}
	var kUpdated bytes.Buffer
	if _, err := ku.WriteTo(&kUpdated); err != nil {
		t.Fatal(err)
	}
	kr1 := NewReaderOrFail(t, kUpdated.Bytes())
	var sanBuf bytes.Buffer
	if _, err := KeepOnly(kr1, &sanBuf, KeepPolicy{}); err != nil {
		t.Fatalf("KeepOnly(tagged+outlines): %v", err)
	}
	if !NewReaderOrFail(t, sanBuf.Bytes()).Tagged() {
		t.Error("KeepOnly dropped structure tree")
	}

	// 5. Cross-page reflow edge cases (fits on same page + empty/missing errors + FlowParagraphs blank lines).
	fdoc := New()
	fdoc.SetPageSize(PageSize{W: 300, H: 140})
	fdoc.FlowParagraphs(20, 30, 260, 20, 14, nil, 0, "Line 1\n\nLine 2\n\n\n"+strings.Repeat("word ", 40))
	fr := NewReaderOrFail(t, docBytes(t, fdoc))
	fu := Update(fr)
	if _, err := fu.ReplaceTextFlowAcrossPages(0, "", "x", FlowAcrossPagesOptions{}); err == nil {
		t.Error("expected error on empty search")
	}
	if _, err := fu.ReplaceTextFlowAcrossPages(0, "NOT_HERE_XYZ", "x", FlowAcrossPagesOptions{}); err == nil {
		t.Error("expected error on missing search")
	}
	if n, err := fu.ReplaceTextFlowAcrossPages(0, "Line 1", "Line 2", FlowAcrossPagesOptions{}); err != nil || n != 0 {
		t.Errorf("same-page fit returned (%d, %v), want (0, nil)", n, err)
	}
}
