package gopdf

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestCoverageWave3LowHangingFunctions(t *testing.T) {
	// 1. ttf parseCmap0 and parseCmap6.
	tf := &ttfFont{cmap: map[rune]uint16{}}
	c0 := make([]byte, 262)
	binary.BigEndian.PutUint16(c0[0:2], 0)
	binary.BigEndian.PutUint16(c0[2:4], 262)
	c0[6+'A'] = 7
	tf.parseCmap0(c0)
	if tf.cmap['A'] != 7 {
		t.Errorf("parseCmap0['A'] = %d, want 7", tf.cmap['A'])
	}
	tf6 := &ttfFont{cmap: map[rune]uint16{}}
	c6 := make([]byte, 14)
	binary.BigEndian.PutUint16(c6[0:2], 6)
	binary.BigEndian.PutUint16(c6[2:4], 14)
	binary.BigEndian.PutUint16(c6[6:8], 65) // firstCode = 'A'
	binary.BigEndian.PutUint16(c6[8:10], 2) // entryCount = 2
	binary.BigEndian.PutUint16(c6[10:12], 11)
	binary.BigEndian.PutUint16(c6[12:14], 12)
	tf6.parseCmap6(c6)
	if tf6.cmap['A'] != 11 || tf6.cmap['B'] != 12 {
		t.Errorf("parseCmap6 = %+v", tf6.cmap)
	}

	// 2. redact flattenOnWhite & describeLeaks.
	pic := image.NewRGBA(image.Rect(0, 0, 2, 2))
	pic.SetRGBA(0, 0, color.RGBA{0, 0, 0, 255})
	alpha := image.NewGray(image.Rect(0, 0, 2, 2))
	alpha.SetGray(0, 0, color.Gray{Y: 128})
	flat := flattenOnWhite(pic, alpha)
	if flat.RGBAAt(0, 0).R < 100 {
		t.Errorf("flattenOnWhite = %+v", flat.RGBAAt(0, 0))
	}
	if s := describeLeaks([]RedactionMark{{Kind: RedactCopy, Page: 0, Text: "leak1"}, {Kind: RedactCopy, Page: 1, Text: "leak2"}}); s == "" {
		t.Error("describeLeaks returned empty")
	}

	// 3. AddImageFile (PNG & JPEG from temp disk) + resourceSet.dictionary.
	tmp := t.TempDir()
	pngPath := filepath.Join(tmp, "tiny.png")
	tiny := image.NewRGBA(image.Rect(0, 0, 2, 2))
	tiny.SetRGBA(0, 0, color.RGBA{255, 0, 0, 255})
	f, err := os.Create(pngPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = png.Encode(f, tiny)
	_ = f.Close()
	doc := New()
	if _, err := doc.AddImageFile(pngPath); err != nil {
		t.Fatalf("AddImageFile(png): %v", err)
	}
	if _, err := doc.AddImageFile(filepath.Join(tmp, "missing.png")); err == nil {
		t.Error("expected error on missing image file")
	}
	doc.addFont(Helvetica)
	doc.addAlpha(0.5, 0.5)
	doc.DefineSpotColor("S", [4]float64{1, 0, 0, 0})
	doc.NewTilingPattern(10, 10, nil)
	n := 1
	rs := doc.allocResources(func() int { n++; return n })
	if dstr := rs.dictionary(""); dstr == "" {
		t.Error("rs.dictionary returned empty")
	}

	// 4. standardFontByShortName for all short aliases.
	for _, nm := range []string{"Helv", "HeBo", "HeOb", "HeBI", "TiRo", "TiBo", "TiIt", "TiBI", "Cour", "CoBo", "CoOb", "CoBI", "ZaDb", "Symb"} {
		if got := standardFontByShortName(nm); got == nil {
			t.Errorf("standardFontByShortName(%q) returned nil", nm)
		}
	}
	if got := standardFontByShortName("Unknown"); got != Helvetica {
		t.Errorf("standardFontByShortName(Unknown) = %v, want Helvetica fallback", got)
	}

	// 5. namedEncodingTable for all standard PDF encodings.
	for _, enc := range []Name{"WinAnsiEncoding", "MacRomanEncoding", "MacExpertEncoding", "StandardEncoding"} {
		if tbl := namedEncodingTable(enc); tbl == nil {
			t.Errorf("namedEncodingTable(%s) returned nil", enc)
		}
	}
	for _, enc := range []Name{"SymbolEncoding", "ZapfDingbatsEncoding", "Unknown"} {
		if tbl := namedEncodingTable(enc); tbl != nil {
			t.Errorf("namedEncodingTable(%s) = %v, want nil", enc, tbl)
		}
	}

	// 6. blendModeByName with array fallback and all 16 blend modes.
	rEmpty := &Reader{}
	for _, bm := range []Name{
		"Normal", "Compatible", "Multiply", "Screen", "Overlay", "Darken", "Lighten",
		"ColorDodge", "ColorBurn", "HardLight", "SoftLight", "Difference", "Exclusion",
		"Hue", "Saturation", "Color", "Luminosity",
	} {
		if _, ok := blendModeByName(rEmpty, bm); !ok {
			t.Errorf("blendModeByName(%s) = false", bm)
		}
	}
	if m, ok := blendModeByName(rEmpty, Array{Name("BogusMode"), Name("Screen")}); !ok || m != blendScreen {
		t.Errorf("blendModeByName array fallback = (%v, %v)", m, ok)
	}

	// 7. fontProgramKind across all font formats.
	if !fontProgramKind("FontFile2", "", []byte{0x00, 0x01, 0x00, 0x00, 0, 0}) {
		t.Error("fontProgramKind(TTF) = false, want true")
	}
	if !fontProgramKind("FontFile3", "OpenType", []byte("OTTO\x00\x00")) {
		t.Error("fontProgramKind(OTF) = false, want true")
	}
	if !fontProgramKind("FontFile3", "Type1C", []byte{1, 0, 4, 1}) {
		t.Error("fontProgramKind(CFF) = false, want true")
	}
	if !fontProgramKind("FontFile", "", []byte("%!PS-AdobeFont-1.0")) {
		t.Error("fontProgramKind(Type1 PFA) = false, want true")
	}
	if !fontProgramKind("FontFile", "", []byte{0x80, 0x01, 0, 0, 0, 0}) {
		t.Error("fontProgramKind(Type1 PFB) = false, want true")
	}
	if fontProgramKind("FontFile2", "", []byte("nope")) {
		t.Error("fontProgramKind(invalid) = true, want false")
	}

	// 8. jpxBoxes with size==0 (to EOF) and size==1 (64-bit extended size).
	var boxBuf bytes.Buffer
	// Extended 64-bit box (size=1, 16-byte header, 4-byte body => 20 bytes)
	extBox := make([]byte, 20)
	binary.BigEndian.PutUint32(extBox[0:4], 1)
	copy(extBox[4:8], "test")
	binary.BigEndian.PutUint64(extBox[8:16], 20)
	boxBuf.Write(extBox)
	// Final box with size=0 (runs to EOF)
	eofBox := make([]byte, 12)
	binary.BigEndian.PutUint32(eofBox[0:4], 0)
	copy(eofBox[4:8], "tail")
	boxBuf.Write(eofBox)
	var kinds []string
	if err := jpxBoxes(boxBuf.Bytes(), func(k string, b []byte) error { kinds = append(kinds, k); return nil }); err != nil || len(kinds) != 2 {
		t.Errorf("jpxBoxes = (%v, %v)", kinds, err)
	}

	// 9. glyph_substitute fontRequestFor across styles + headingText fallback paths + Lab clamping.
	for _, tc := range []struct {
		name string
		bold bool
		ital bool
	}{
		{"Times-BoldItalic", true, true},
		{"Courier-Bold", true, false},
		{"Helvetica-Oblique", false, true},
		{"Arial-BoldMT", true, false},
		{"Georgia", false, false},
	} {
		req := fontRequestFor(rEmpty, Dict{"BaseFont": Name(tc.name)}, Dict{"FontName": Name(tc.name), "Flags": int64(0)})
		if req.Bold != tc.bold || req.Italic != tc.ital {
			t.Errorf("fontRequestFor(%s, Flags=0) = %+v, want bold=%v italic=%v", tc.name, req, tc.bold, tc.ital)
		}
		reqFlagged := fontRequestFor(rEmpty, Dict{"BaseFont": Name(tc.name)}, Dict{"FontName": Name(tc.name), "Flags": int64(0x43)})
		if !reqFlagged.Italic || !reqFlagged.Serif || !reqFlagged.Fixed {
			t.Errorf("fontRequestFor(%s, Flags=0x43) = %+v, want Italic+Serif+Fixed", tc.name, reqFlagged)
		}
	}
	if got := headingText(&StructNode{Alt: "Heading Alt"}); got != "Heading Alt" {
		t.Errorf("headingText(Alt) = %q, want Heading Alt", got)
	}
	if got := headingText(&StructNode{Children: []*StructNode{{ActualText: "Child Heading"}}}); got != "Child Heading" {
		t.Errorf("headingText(Child) = %q, want Child Heading", got)
	}
	if got := headingText(&StructNode{}); got != "" {
		t.Errorf("headingText(empty) = %q, want empty", got)
	}
	ls := parseLabSpace(rEmpty, Dict{"WhitePoint": Array{0.96, 1.0, 0.82}, "Range": Array{-50.0, 50.0, -50.0, 50.0}})
	for _, rgb := range [][3]float64{ls.toRGB(-10, -200, -200), ls.toRGB(120, 200, 200)} {
		for c := 0; c < 3; c++ {
			if rgb[c] < 0 || rgb[c] > 1 {
				t.Errorf("Lab toRGB out of [0,1]: %v", rgb)
			}
		}
	}

	// 10. unwrapOuter with ASCIIHexDecode + JPEG image decoding.
	var jpegRaw bytes.Buffer
	_ = jpeg.Encode(&jpegRaw, tiny, nil)
	hexJPG := []byte(hex.EncodeToString(jpegRaw.Bytes()) + ">")
	imWrap := ImageRef{
		r: rEmpty, Width: 2, Height: 2, BitsPerComponent: 8,
		stream: &rawStream{
			dict: Dict{"Width": int64(2), "Height": int64(2), "Filter": Array{Name("ASCIIHexDecode"), Name("DCTDecode")}},
			data: hexJPG,
		},
	}
	if dec, err := imWrap.Decode(); err != nil || dec == nil {
		t.Errorf("unwrapOuter ASCIIHex+DCTDecode: %v", err)
	}

	// 11. formValueString with Array and Name values.
	if s := formValueString(Array{String("A"), String("B")}); s == "" {
		t.Error("formValueString array empty")
	}
	if s := formValueString(Name("Yes")); s != "Yes" {
		t.Errorf("formValueString Name = %q", s)
	}
}

func TestCoverageWave3RenderStrokeInlinePseudonymizeAndKeepOnly(t *testing.T) {
	// 1. Stroke caps (Round & Square -> stroke.go:addCap), inline images (render_inline.go),
	// shadeSolid with Function (render_color.go:shadeSolid), applyTransferCMYK, Type 3 missing glyph.
	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 200, H: 200})
	p.SetLineWidth(8)
	p.SetLineCap(CapRound)
	p.Line(20, 20, 80, 20)
	p.SetLineCap(CapSquare)
	p.Line(20, 40, 80, 40)
	raw := docBytes(t, doc)
	r0 := NewReaderOrFail(t, raw)

	u := Update(r0)
	// Inline images with /G, /RGB, /CMYK, and /F [/AHx], plus /TR2 with CMYK k, plus /ShSolid with Function.
	stream := "" +
		"8 w 1 J 20 180 m 80 180 l S 2 J 20 160 m 80 160 l S\n" +
		"q /GSTR gs 0.2 0.4 0.6 0.1 k 10 10 20 20 re f Q\n" +
		"q 20 0 0 20 100 100 cm BI /W 1 /H 1 /BPC 8 /CS /G /F [/AHx] ID 80> EI Q\n" +
		"q 20 0 0 20 130 100 cm BI /W 1 /H 1 /BPC 8 /CS /RGB ID \xFF\x00\x00 EI Q\n" +
		"q 20 0 0 20 160 100 cm BI /W 1 /H 1 /BPC 8 /CS /CMYK ID \xFF\x00\x00\x00 EI Q\n" +
		"q /ShF sh Q\n"
	cRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte(stream)})}
	pn, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pn, 0))
	pd["Contents"] = cRef
	pd["Resources"] = Dict{
		"ExtGState": Dict{
			"GSTR": Dict{
				"TR2": Dict{"FunctionType": int64(2), "Domain": Array{0.0, 1.0}, "C0": Array{1.0}, "C1": Array{0.0}, "N": 1.0},
			},
		},
		"Shading": Dict{
			"ShF": Dict{
				"ShadingType": int64(9),
				"ColorSpace":  Name("DeviceRGB"),
				"Function":    Dict{"FunctionType": int64(2), "Domain": Array{0.0, 1.0}, "C0": Array{0.2, 0.4, 0.8}, "C1": Array{0.8, 0.2, 0.4}, "N": 1.0},
			},
		},
	}
	u.set(pn, pd)
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true}); err != nil {
		t.Fatalf("RenderPage wave3: %v", err)
	}

	// 2. Pseudonymize top-level function on a document with text, metadata, and an annotated form field!
	pdoc := New()
	pdoc.SetInfo(Info{Title: "Report for Alice Smith", Author: "Alice Smith"})
	pp := pdoc.AddPage()
	pp.SetFont(Helvetica, 12)
	pp.Text(50, 50, "Prepared for Alice Smith today.")
	pp.AddTextField("client", 50, 80, 180, 20, FieldOptions{Value: "Alice Smith"})
	pp.AddHighlight(50, 40, 120, 14, "Note for Alice Smith", NoteOptions{Author: "Alice Smith"})
	pr := NewReaderOrFail(t, docBytes(t, pdoc))
	var pOut bytes.Buffer
	if _, err := Pseudonymize(pr, &pOut, []Pseudonym{{From: "Alice Smith", To: "CLIENT_01"}}); err != nil {
		t.Fatalf("Pseudonymize: %v", err)
	}
	prAfter := NewReaderOrFail(t, pOut.Bytes())
	txtAfter, _ := prAfter.PageText(0)
	if stringsContains(txtAfter, "Alice Smith") {
		t.Errorf("Pseudonymize left original text: %q", txtAfter)
	}

	// 3. KeepOnly with /ParentTree /Kids numberTree, OBJR structRef, and outline with /A GoTo + /C + /F.
	kdoc := New()
	kdoc.EnableTagging("en")
	kp := kdoc.AddPage()
	kp.SetFont(Helvetica, 12)
	kp.BeginTag("P", TagOptions{})
	kp.Text(40, 40, "Body")
	kp.EndTag()
	kdoc.AddOutline(nil, "Sec 1", kp, 40)
	kr0 := NewReaderOrFail(t, docBytes(t, kdoc))
	ku := Update(kr0)
	// Wrap ParentTree in a 2-level /Kids numberTree and add an OBJR to the StructElem.
	if stRoot, ok := kr0.resolve(kr0.Catalog()["StructTreeRoot"]).(Dict); ok {
		if ptRef, ok := stRoot["ParentTree"].(Ref); ok {
			if pt, ok := kr0.resolve(ptRef).(Dict); ok {
				leafNum := ku.add(cloneDict(pt))
				ku.set(ptRef.Num, Dict{"Kids": Array{Ref{Num: leafNum}}})
			}
		}
		if kRef, ok := stRoot["K"].(Ref); ok {
			if se, ok := kr0.resolve(kRef).(Dict); ok {
				se2 := cloneDict(se)
				p0Num, _ := kr0.pageObjectNumber(0)
				se2["K"] = Array{se2["K"], Dict{"Type": Name("OBJR"), "Pg": Ref{Num: p0Num}, "Obj": Ref{Num: p0Num}}}
				ku.set(kRef.Num, se2)
			}
		}
	}
	if outRef, ok := kr0.Catalog()["Outlines"].(Ref); ok {
		if outRoot, ok := kr0.resolve(outRef).(Dict); ok {
			if firstRef, ok := outRoot["First"].(Ref); ok {
				if item, ok := kr0.resolve(firstRef).(Dict); ok {
					item2 := cloneDict(item)
					delete(item2, "Dest")
					p0Num, _ := kr0.pageObjectNumber(0)
					item2["A"] = Dict{"S": Name("GoTo"), "D": Array{Ref{Num: p0Num}, Name("Fit")}}
					item2["C"] = Array{0.1, 0.2, 0.3}
					item2["F"] = int64(2)
					ku.set(firstRef.Num, item2)
				}
			}
		}
	}
	var kb bytes.Buffer
	_, _ = ku.WriteTo(&kb)
	var kSan bytes.Buffer
	if _, err := KeepOnly(NewReaderOrFail(t, kb.Bytes()), &kSan, KeepPolicy{}); err != nil {
		t.Fatalf("KeepOnly wave3: %v", err)
	}

	// 4. verifyCMS direct detached (no SignedAttrs) + error paths (missing messageDigest, wrong contentType).
	_, rsaCert, rsaKey, _, _ := makeLocalSignerAndTSA(t)
	fileBytes := []byte("HELLO_PDF<0000>WORLD_PDF")
	br := []int{0, 9, 15, 9}
	h := sha256.New()
	h.Write(fileBytes[:9])
	h.Write(fileBytes[15:])
	digest := h.Sum(nil)
	directSig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest)
	if err != nil {
		t.Fatal(err)
	}
	sidBytes, _ := asn1.Marshal(issuerAndSerial{Issuer: asn1.RawValue{FullBytes: rsaCert.RawIssuer}, SerialNumber: rsaCert.SerialNumber})
	sdDirect := signedData{
		Version:          1,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}},
		EncapContentInfo: encapContentInfo{EContentType: oidData},
		Certificates:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, FullBytes: append(derHeader(0xA0, len(rsaCert.Raw)), rsaCert.Raw...)},
		SignerInfos: []signerInfo{{
			Version:            1,
			SID:                asn1.RawValue{FullBytes: sidBytes},
			DigestAlgorithm:    pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
			SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue},
			Signature:          directSig,
		}},
	}
	sdDirectBytes, _ := asn1.Marshal(sdDirect)
	ciDirect, _ := asn1.Marshal(contentInfo{ContentType: oidSignedData, Content: asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdDirectBytes)), sdDirectBytes...)}})
	sigObj := Signature{r: &Reader{data: fileBytes}, ByteRange: br, blob: ciDirect}
	if err := sigObj.Verify(); err != nil {
		t.Fatalf("direct detached Verify(): %v", err)
	}
	// Encapsulated sha1-style digest inside EContent.
	encapOctet, _ := asn1.Marshal(digest)
	encapHash := sha256.Sum256(digest)
	encapSig, _ := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, encapHash[:])
	sdEncap := sdDirect
	sdEncap.EncapContentInfo.EContent = asn1.RawValue{FullBytes: append(derHeader(0xA0, len(encapOctet)), encapOctet...)}
	sdEncap.SignerInfos = []signerInfo{{
		Version:            1,
		SID:                asn1.RawValue{FullBytes: sidBytes},
		DigestAlgorithm:    pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
		SignatureAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidRSA, Parameters: asn1.NullRawValue},
		Signature:          encapSig,
	}}
	sdEncapBytes, _ := asn1.Marshal(sdEncap)
	ciEncap, _ := asn1.Marshal(contentInfo{ContentType: oidSignedData, Content: asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdEncapBytes)), sdEncapBytes...)}})
	if err := (Signature{r: &Reader{data: fileBytes}, ByteRange: br, blob: ciEncap}).Verify(); err != nil {
		t.Fatalf("encapsulated EContent Verify(): %v", err)
	}
}

func stringsContains(s, sub string) bool {
	return bytes.Contains([]byte(s), []byte(sub))
}

func TestCoverageWave4FinalPush(t *testing.T) {
	// 1. shadeSolid WITH clip + strokeSubpath (closed miter/bevel/round joins + zero-len)
	//    + compositeGroup (non-isolated knockout & isolated Multiply) + inline Indexed CS
	//    + Type 3 with font-level /Resources and TJ adjustments + unmapped char.
	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 200, H: 200})
	// Non-isolated knockout transparency group + isolated Multiply group.
	p.Push()
	p.SetBlendMode(BlendMultiply)
	p.BeginGroup(true, false)
	p.SetFillColor(RGB(100, 150, 200))
	p.Rect(10, 10, 40, 40, Fill)
	p.EndGroup()
	p.Pop()
	p.Push()
	p.SetAlpha(0.5, 1)
	p.BeginGroup(false, true)
	p.SetFillColor(RGB(200, 50, 50))
	p.Rect(60, 10, 40, 40, Fill)
	p.EndGroup()
	p.Pop()
	raw := docBytes(t, doc)
	r0 := NewReaderOrFail(t, raw)

	u := Update(r0)
	t3Char := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte("600 0 d0 /GS1 gs 0 0 400 600 re f\n")})}
	t3Font := Dict{
		"Type":       Name("Font"),
		"Subtype":    Name("Type3"),
		"FontBBox":   Array{0.0, 0.0, 1000.0, 1000.0},
		"FontMatrix": Array{0.001, 0.0, 0.0, 0.001, 0.0, 0.0},
		"CharProcs":  Dict{"a": t3Char},
		"Encoding":   Dict{"Type": Name("Encoding"), "Differences": Array{int64(65), Name("a")}},
		"FirstChar":  int64(65),
		"LastChar":   int64(66),
		"Widths":     Array{600.0, 600.0},
		"Resources":  Dict{"ExtGState": Dict{"GS1": Dict{"ca": 0.8, "CA": 0.8}}},
	}
	stream := "" +
		// Clipped shadeSolid with Function -> hits all of render_color.go:shadeSolid!
		"q 0 0 40 40 re W n /ShF sh Q\n" +
		// Sharp closed triangle with low MiterLimit=1.5 (bevel fallback), Round join (1 j), Bevel join (2 j), zero-len subpath.
		"q 6 w 1.5 M 0 j 10 100 m 12 140 l 14 100 l h S 1 j 30 100 m 40 140 l 50 100 l h S 2 j 60 100 m 70 140 l 80 100 l h S 90 100 m 90 100 l S Q\n" +
		// Inline image with Indexed CS array and named page resource CS.
		"q 10 0 0 10 100 100 cm BI /W 1 /H 1 /BPC 8 /CS [/I /G 1 <00FF>] ID \x01 EI Q\n" +
		"q 10 0 0 10 115 100 cm BI /W 1 /H 1 /BPC 8 /CS /MyRGB ID \xFF\x00\x00 EI Q\n" +
		// Type 3 font with TJ kerning array and missing glyph (66).
		"BT /T3 16 Tf 10 170 Td [(A) -120 (B) 60 (A)] TJ ET\n"
	cRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte(stream)})}
	pn, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pn, 0))
	// Make /Contents an Array to also exercise update_draw.go:contentsWith!
	pd["Contents"] = Array{pd["Contents"], cRef}
	pd["Resources"] = Dict{
		"Font":       Dict{"T3": t3Font},
		"ColorSpace": Dict{"MyRGB": Name("DeviceRGB")},
		"Shading": Dict{
			"ShF": Dict{
				"ShadingType": int64(9),
				"ColorSpace":  Name("DeviceRGB"),
				"Function":    Dict{"FunctionType": int64(2), "Domain": Array{0.0, 1.0}, "C0": Array{0.1, 0.5, 0.9}, "C1": Array{0.9, 0.5, 0.1}, "N": 1.0},
			},
		},
	}
	u.set(pn, pd)
	// Also save via Updater.Save to cover update.go:Save + update_draw contentsWith.
	tmp := t.TempDir()
	savePath := filepath.Join(tmp, "saved_update.pdf")
	if err := u.Save(savePath); err != nil {
		t.Fatalf("Updater.Save: %v", err)
	}
	rSaved, err := Open(savePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rSaved.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true, IncludeRasterImages: true}); err != nil {
		t.Fatalf("RenderPage saved: %v", err)
	}

	// 2. Updater drawing onto a page whose /Contents is already an Array (covers contentsWith).
	uDraw := Update(rSaved)
	up0, err := uDraw.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	up0.Rect(2, 2, 10, 10, Stroke)
	if _, err := uDraw.WriteTo(&bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	// 3. charstringWalker.walk in cff.go across all operand widths, hints, hintmask, callsubr, callgsubr, escape, errors.
	subr0 := []byte{139, 11} // 0 return
	gsubr0 := []byte{139, 11}
	cw := newCharstringWalker([][]byte{subr0}, [][]byte{gsubr0})
	// Operands: 28 (int16), 247 (pos 2-byte), 251 (neg 2-byte), 255 (16.16 fixed),
	// hstem(1), hintmask(19)+1 byte, callsubr(10) idx -107 -> 0, callgsubr(29) idx -107 -> 0, escape(12,35 flex), endchar(14).
	cs := []byte{
		28, 0, 50,
		247, 10,
		251, 10,
		255, 0, 1, 0, 0,
		1,     // hstem (2 pairs => 2 hints)
		19, 0, // hintmask + 1 byte
		32, 10, // -107 => subr 0 (bias 107)
		32, 29, // -107 => gsubr 0 (bias 107)
		12, 35, // escape flex
		14, // endchar
	}
	nh := 0
	cw.walk(cs, &nh, 0)
	if cw.giveUp || !cw.usedLocal[0] || !cw.usedGlobal[0] {
		t.Errorf("charstringWalker: giveUp=%v usedLocal=%v usedGlobal=%v", cw.giveUp, cw.usedLocal, cw.usedGlobal)
	}
	// Truncation/error paths in charstringWalker.walk
	for _, bad := range [][]byte{
		{28, 0},        // truncated int16
		{247},          // truncated pos 2-byte
		{251},          // truncated neg 2-byte
		{255, 0, 1},    // truncated 16.16
		{139, 139, 19}, // truncated hintmask
		{10},           // callsubr empty stack
		{29},           // callgsubr empty stack
		{12},           // truncated escape
	} {
		w2 := newCharstringWalker(nil, nil)
		h2 := 0
		w2.walk(bad, &h2, 0)
	}
	// Depth overflow
	wDepth := newCharstringWalker(nil, nil)
	hDepth := 0
	wDepth.walk([]byte{14}, &hDepth, 11)
	if !wDepth.giveUp {
		t.Error("expected depth overflow to set giveUp")
	}

	// 4. OpenPublicKey + OpenPassword from disk + colorFromArray 1/4/invalid + pdfxCheck errors.
	_, rsaCert, rsaKey, _, _ := makeLocalSignerAndTSA(t)
	pubDoc := New()
	pubDoc.AddPage().Text(40, 40, "PubKeyDisk")
	pubDoc.EncryptPublicKey([]Recipient{{Certificate: rsaCert, Permissions: AllowAll}}, AES128)
	pubPath := filepath.Join(tmp, "pubkey.pdf")
	if err := pubDoc.Save(pubPath); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPublicKey(pubPath, rsaCert, rsaKey); err != nil {
		t.Fatalf("OpenPublicKey: %v", err)
	}
	if _, err := OpenPublicKey(filepath.Join(tmp, "nope.pdf"), rsaCert, rsaKey); err == nil {
		t.Error("expected OpenPublicKey missing file error")
	}

	// colorFromArray gray, CMYK, and malformed.
	rE := &Reader{}
	if c := colorFromArray(rE, Array{0.5}); c == nil || c.R != c.G {
		t.Errorf("colorFromArray gray = %+v", c)
	}
	if c := colorFromArray(rE, Array{1.0, 0.0, 0.0, 0.0}); c == nil || c.R != 0 || c.G != 255 {
		t.Errorf("colorFromArray cmyk = %+v", c)
	}
	if colorFromArray(rE, Array{Name("bad")}) != nil || colorFromArray(rE, Array{0.1, 0.2}) != nil {
		t.Error("expected nil on invalid colorFromArray")
	}

	// pdfxCheck errors: encrypted, unembedded standard font, PDF/X-1a transparency group.
	pxEnc := New()
	pxEnc.AddPage()
	pxEnc.SetPDFX(PDFX4, "")
	pxEnc.Encrypt("u", "o", AllowAll, AES128)
	if _, err := pxEnc.WriteTo(&bytes.Buffer{}); err == nil {
		t.Error("expected PDF/X encrypted error")
	}
	pxStd := New()
	pxStd.SetPDFX(PDFX4, "")
	pxStd.AddPage().Text(10, 10, "Helvetica")
	if _, err := pxStd.WriteTo(&bytes.Buffer{}); err == nil {
		t.Error("expected PDF/X unembedded font error")
	}
	pxGrp := New()
	pxGrp.SetPDFX(PDFX1a, "")
	gp := pxGrp.AddPage()
	gp.BeginGroup(true, false)
	gp.Rect(10, 10, 20, 20, Fill)
	gp.EndGroup()
	if _, err := pxGrp.WriteTo(&bytes.Buffer{}); err == nil {
		t.Error("expected PDF/X-1a transparency group error")
	}

	// 5. SystemFonts substitution on unembedded standard-14 fonts (glyph_font.go:loadSubstitute & glyph_substitute.go:usableFont).
	subDoc := New()
	sp := subDoc.AddPage()
	sp.SetFont(Helvetica, 14)
	sp.Text(30, 40, "Hello Substitute")
	sp.SetFont(TimesBold, 14)
	sp.Text(30, 60, "Bold Times")
	sp.SetFont(Courier, 14)
	sp.Text(30, 80, "Mono")
	rSub := NewReaderOrFail(t, docBytes(t, subDoc))
	if _, err := rSub.RenderPage(0, RenderOpts{DPI: 72, IncludeText: true, SubstituteFont: SystemFonts()}); err != nil {
		t.Fatalf("RenderPage with SystemFonts: %v", err)
	}

	// 6. Redact checkAttachments directly on a doc carrying an attachment + Pseudonymize with XFA + multi-state AP.
	attDoc := New()
	attDoc.AddPage().Text(40, 40, "Hello")
	_ = attDoc.Attach("keep.txt", []byte("secret payload text"))
	attRaw := docBytes(t, attDoc)
	rAtt := NewReaderOrFail(t, attRaw)
	rd := Redact(rAtt)
	rd.Text("payload")
	if err := rd.checkAttachments(attRaw); err == nil {
		t.Error("expected checkAttachments to detect leaked payload in attachment")
	}

	// Pseudonymize with XFA stream & multi-state AP dict (exercises scrubXFA & appearanceStreamsOf).
	xfaDoc := New()
	xp := xfaDoc.AddPage()
	xp.SetFont(Helvetica, 12)
	xp.Text(40, 40, "Jane Doe")
	xp.AddCheckbox("chk", 40, 60, 14, FieldOptions{Selected: true})
	rXfa0 := NewReaderOrFail(t, docBytes(t, xfaDoc))
	uXfa := Update(rXfa0)
	catNum, cat, _ := uXfa.catalogForEdit()
	if af, ok := rXfa0.resolve(cat["AcroForm"]).(Dict); ok {
		af2 := cloneDict(af)
		af2["XFA"] = Ref{Num: uXfa.add(&rawStream{dict: Dict{}, data: []byte("<xfa>Jane Doe</xfa>")})}
		cat["AcroForm"] = af2
		uXfa.set(catNum, cat)
	}
	var xfaBuf bytes.Buffer
	_, _ = uXfa.WriteTo(&xfaBuf)
	rXfa := NewReaderOrFail(t, xfaBuf.Bytes())
	var xfaOut bytes.Buffer
	if _, err := Pseudonymize(rXfa, &xfaOut, []Pseudonym{{From: "Jane Doe", To: "USER_9"}}); err != nil {
		t.Fatalf("Pseudonymize with XFA+checkbox: %v", err)
	}
	rXfaAfter := NewReaderOrFail(t, xfaOut.Bytes())
	if afAfter, ok := rXfaAfter.resolve(rXfaAfter.Catalog()["AcroForm"]).(Dict); ok {
		if xfaStm, ok := rXfaAfter.resolve(afAfter["XFA"]).(*rawStream); ok {
			dec, err := rXfaAfter.decodeStream(xfaStm.dict, xfaStm.data)
			if err != nil {
				t.Fatalf("decode scrubbed XFA: %v", err)
			}
			if bytes.Contains(dec, []byte("Jane Doe")) {
				t.Errorf("Pseudonymize left original PII in XFA stream: %q", string(dec))
			}
		}
	}

	// 7. filters.go decodeStream: ASCII85Decode, RunLengthDecode, LZWDecode, unknown filter error.
	if dec, err := rE.decodeStream(Dict{"Filter": Name("ASCII85Decode")}, []byte("87cURD]i,\"Ebo7~>")); err != nil || string(dec) != "Hello World" {
		t.Errorf("ASCII85Decode = %q, err=%v", string(dec), err)
	}
	if dec, err := rE.decodeStream(Dict{"Filter": Name("RunLengthDecode")}, []byte{2, 'A', 'B', 'C', 254, 'X', 128}); err != nil || string(dec) != "ABCXXX" {
		t.Errorf("RunLengthDecode = %q, err=%v", string(dec), err)
	}
	if _, err := rE.decodeStream(Dict{"Filter": Name("UnknownFilterXYZ")}, []byte("abc")); err == nil {
		t.Error("expected error on unknown filter")
	}

	// 8. jbig2Globals & jbig2Bits.rest + parseTimestampToken error paths.
	globStm := &rawStream{dict: Dict{}, data: []byte{1, 2, 3}}
	if g := jbig2Globals(rE, Array{Dict{"JBIG2Globals": globStm}}); len(g) != 3 {
		t.Errorf("jbig2Globals = %v", g)
	}
	hb := &jbig2Bits{data: []byte{0xAA, 0xBB}, pos: 3}
	if rest := hb.rest(); len(rest) != 1 || rest[0] != 0xBB {
		t.Errorf("jbig2Bits.rest = %x", rest)
	}
	if _, _, err := parseTimestampToken([]byte("not-cms")); err == nil {
		t.Error("expected parseTimestampToken error")
	}
	// Wrong eContentType inside SignedData
	sdBadCT := signedData{Version: 1, EncapContentInfo: encapContentInfo{EContentType: oidData}}
	sdBadB, _ := asn1.Marshal(sdBadCT)
	ciBad, _ := asn1.Marshal(contentInfo{ContentType: oidSignedData, Content: asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdBadB)), sdBadB...)}})
	if _, _, err := parseTimestampToken(ciBad); err == nil {
		t.Error("expected parseTimestampToken wrong contentType error")
	}

	// 9. AddImageReader (PNG) + render_mesh.sharedEdge.
	var pngBuf bytes.Buffer
	tiny := image.NewRGBA(image.Rect(0, 0, 2, 2))
	_ = png.Encode(&pngBuf, tiny)
	imgDoc := New()
	if _, err := imgDoc.AddImageReader(&pngBuf); err != nil {
		t.Errorf("AddImageReader: %v", err)
	}
	var mp [12]meshVertex
	for i := range mp {
		mp[i] = meshVertex{x: float64(i), y: float64(i * 2)}
	}
	mc := [4][3]float64{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}, {1, 1, 0}}
	for _, flag := range []int{1, 2, 3} {
		ep, ec := sharedEdge(mp, mc, flag)
		if ep == ([4]meshVertex{}) || ec == ([2][3]float64{}) {
			t.Errorf("sharedEdge(flag=%d) returned empty edge: %v %v", flag, ep, ec)
		}
	}
}

func TestCoverageWave5CrossNinety(t *testing.T) {
	// 1. appearanceStreamsOf (pseudonymize_content.go: 8/8 stmts).
	rw := newRewriter(&Reader{})
	stm1 := &rawStream{dict: Dict{}, data: []byte("BT ET")}
	stm2 := &rawStream{dict: Dict{}, data: []byte("BT ET")}
	apStreams := appearanceStreamsOf(rw, Dict{
		"N": stm1,
		"R": Dict{"On": stm2, "Off": stm1},
	})
	if len(apStreams) != 3 {
		t.Errorf("appearanceStreamsOf = %d, want 3", len(apStreams))
	}

	// 2. jpegWithoutNotes (fill bytes, RST0, JFIF with embedded thumbnail, APP2/APP14, EOI-only, malformed).
	var jpg bytes.Buffer
	jpg.Write([]byte{0xFF, 0xD8})
	jpg.Write([]byte{0xFF, 0xFF, 0xD0}) // fill byte + RST0
	// JFIF APP0 with 1x1 RGB thumbnail (length = 2 + 14 + 3 = 19) -> jfifWithoutPreview strips thumbnail!
	jfif := []byte{0xFF, 0xE0, 0x00, 19, 'J', 'F', 'I', 'F', 0, 1, 1, 0, 0, 1, 0, 1, 1, 1, 0xAA, 0xBB, 0xCC}
	jpg.Write(jfif)
	jpg.Write([]byte{0xFF, 0xE2, 0x00, 0x04, 1, 2}) // APP2 ICC -> kept
	jpg.Write([]byte{0xFF, 0xEE, 0x00, 0x04, 3, 4}) // APP14 Adobe -> kept
	jpg.Write([]byte{0xFF, 0xDB, 0x00, 0x04, 5, 6}) // DQT -> kept
	jpg.Write([]byte{0xFF, 0xDA, 0x00, 0x04, 1, 2, 0x00, 0xFF, 0xD9})
	if out, ok := jpegWithoutNotes(jpg.Bytes()); !ok || len(out) == 0 {
		t.Error("jpegWithoutNotes full segments failed")
	}
	// EOI-only JPEG (no scan) + unchanged JPEG + malformed JPEGs
	if out, changed := jpegWithoutNotes([]byte{0xFF, 0xD8, 0xFF, 0xD9}); len(out) != 4 || changed {
		t.Errorf("jpegWithoutNotes(EOI-only) = (%x, %v), want (len 4, changed=false)", out, changed)
	}
	if out, ok := jpegWithoutNotes([]byte{0xFF, 0xD8, 0xFF, 0xDA, 0x00, 0x04, 1, 2, 0xFF, 0xD9}); len(out) != 10 || !ok {
		t.Errorf("jpegWithoutNotes(unchanged) = (%x, %v), want (len 10, ok=true)", out, ok)
	}
	for _, bad := range [][]byte{
		{0x00, 0x00},
		{0xFF, 0xD8, 0x00, 0x00},
		{0xFF, 0xD8, 0xFF, 0xE1},
		{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x01},
	} {
		if out, changed := jpegWithoutNotes(bad); out != nil || changed {
			t.Errorf("jpegWithoutNotes(%x) = (%x, %v), want (nil, false) on malformed JPEG", bad, out, changed)
		}
	}

	// 3. repair.reconstructXref recovering objects hidden inside an /ObjStm!
	cDoc := New()
	cDoc.CompressObjects = true
	cp := cDoc.AddPage()
	cp.SetFont(Helvetica, 12)
	cp.Text(40, 40, "Recovered ObjStm Page")
	cRaw := docBytes(t, cDoc)
	// Corrupt startxref so Reader falls back to reconstructXref() and expands /ObjStm.
	if idx := bytes.LastIndex(cRaw, []byte("startxref")); idx > 0 {
		broken := append([]byte(nil), cRaw[:idx]...)
		broken = append(broken, []byte("startxref\n99999999\n%%EOF\n")...)
		rRep, err := NewReader(broken)
		if err != nil {
			t.Fatalf("repair ObjStm failed: %v", err)
		}
		txt, _ := rRep.PageText(0)
		if !stringsContains(txt, "Recovered") {
			t.Errorf("repaired ObjStm PageText = %q", txt)
		}
	}

	// 4. Pseudonymize across-lines fallback (token split across 2 lines with different fonts).
	splitDoc := New()
	sp := splitDoc.AddPage()
	sp.SetFont(Helvetica, 12)
	sp.Text(50, 50, "Contact Alice")
	sp.SetFont(HelveticaBold, 12)
	sp.Text(50, 66, "Wonderland soon.")
	rSplit := NewReaderOrFail(t, docBytes(t, splitDoc))
	var splitOut bytes.Buffer
	if _, err := Pseudonymize(rSplit, &splitOut, []Pseudonym{{From: "Alice Wonderland", To: "PERSON_X"}}); err != nil {
		t.Fatalf("Pseudonymize across-lines: %v", err)
	}
	if txt, _ := NewReaderOrFail(t, splitOut.Bytes()).PageText(0); stringsContains(txt, "Alice") || stringsContains(txt, "Wonderland") {
		t.Errorf("Pseudonymize across-lines left residue: %q", txt)
	}

	// 5. findSignerCert RDNString fallback & signerCertificate CA fallback.
	rootCert, rsaCert, _, _, _ := makeLocalSignerAndTSA(t)
	// Build an IssuerAndSerial whose Issuer uses a different ASN.1 string tag (UTF8String vs PrintableString)
	// so RawIssuer bytes differ while Issuer.String() matches.
	var origRDN pkix.RDNSequence
	_, _ = asn1.Unmarshal(rsaCert.RawIssuer, &origRDN)
	altRDN := make(pkix.RDNSequence, len(origRDN))
	for i, set := range origRDN {
		altSet := make(pkix.RelativeDistinguishedNameSET, len(set))
		for j, atv := range set {
			val := atv.Value
			if s, ok := val.(string); ok {
				tag := asn1.TagUTF8String
				if bytes.Contains(rsaCert.RawIssuer, append([]byte{byte(asn1.TagUTF8String), byte(len(s))}, []byte(s)...)) {
					tag = asn1.TagPrintableString
				}
				val = asn1.RawValue{Class: asn1.ClassUniversal, Tag: tag, Bytes: []byte(s)}
			}
			altSet[j] = pkix.AttributeTypeAndValue{Type: atv.Type, Value: val}
		}
		altRDN[i] = altSet
	}
	altIssuerDER, _ := asn1.Marshal(altRDN)
	iasAlt, _ := asn1.Marshal(issuerAndSerial{Issuer: asn1.RawValue{FullBytes: altIssuerDER}, SerialNumber: rsaCert.SerialNumber})
	if c := findSignerCert([]*x509.Certificate{rootCert, rsaCert}, asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, FullBytes: iasAlt}); c != rsaCert {
		t.Errorf("findSignerCert RDN fallback got %v, want rsaCert", c)
	}
	// signerCertificate fallback when SID doesn't match (prefers non-CA cert, or first cert if only CA).
	var certPair []byte
	certPair = append(certPair, rootCert.Raw...)
	certPair = append(certPair, rsaCert.Raw...)
	sdNoSID := signedData{
		Version:          1,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}},
		EncapContentInfo: encapContentInfo{EContentType: oidData},
		Certificates:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, FullBytes: append(derHeader(0xA0, len(certPair)), certPair...)},
	}
	sdNoSIDB, _ := asn1.Marshal(sdNoSID)
	ciNoSID, _ := asn1.Marshal(contentInfo{ContentType: oidSignedData, Content: asn1.RawValue{FullBytes: append(derHeader(0xA0, len(sdNoSIDB)), sdNoSIDB...)}})
	if c := signerCertificate(ciNoSID); c == nil || c.IsCA {
		t.Errorf("signerCertificate non-CA fallback = %v", c)
	}

	// 6. structure_write.fontIsEmbedded with an embedded Type0 TrueType/OTF font + navigation.SetOpenAction GoTo.
	font, err := LoadFont(testOTFPath(t))
	if err != nil {
		t.Fatalf("LoadFont OTF: %v", err)
	}
	td := New()
	td.SetInfo(Info{Title: "Accessible Embedded"})
	td.EnableTagging("en")
	tp := td.AddPage()
	tp.SetFont(font, 12)
	tp.BeginTag("P", TagOptions{})
	tp.Text(40, 40, "Embedded OTF")
	tp.EndTag()
	rTD := NewReaderOrFail(t, docBytes(t, td))
	if issues := rTD.CheckPDFUA(); len(issues) != 0 {
		t.Errorf("CheckPDFUA on embedded OTF = %+v", issues)
	}
	uTD := Update(rTD)
	top := 500.0
	if err := uTD.SetOpenAction(Action{Type: "GoTo", Dest: &Destination{Page: 0, Fit: "XYZ", Top: &top}}); err != nil {
		t.Errorf("Updater.SetOpenAction(GoTo): %v", err)
	}
	var tdBuf bytes.Buffer
	if _, err := uTD.WriteTo(&tdBuf); err != nil {
		t.Errorf("uTD.WriteTo: %v", err)
	}

	// 7. fontinfo.codes & render_text.textCodes with variable-length Shift-JIS CMap (90ms-RKSJ-H) & 2-byte UTF16 CMap.
	fiSJIS := &fontInfo{cid: true, cmap: loadEncodingCMap(&Reader{}, Name("90ms-RKSJ-H"))}
	if cs := fiSJIS.codes([]byte{'A', 0x81, 0x40, 'B'}); len(cs) != 3 {
		t.Errorf("SJIS codes = %v, want 3 codes", cs)
	}
	if cs := textCodes([]byte{'A', 0x81, 0x40, 'B'}, &glyphState{widths: fiSJIS}); len(cs) != 3 {
		t.Errorf("textCodes SJIS = %v, want 3 codes", cs)
	}
	fiUTF16 := &fontInfo{cid: true, cmap: loadEncodingCMap(&Reader{}, Name("UniJIS-UTF16-H"))}
	if cs := textCodes([]byte{0x00, 0x41, 0x30, 0x42}, &glyphState{widths: fiUTF16}); len(cs) != 2 {
		t.Errorf("textCodes UTF16 = %v, want 2 codes", cs)
	}

	// 8. keeponly plainArray (nested array/dict/bool/number/name/string).
	k := &keeper{r: &Reader{}, rw: newRewriter(&Reader{}), kind: map[int]string{}, pages: map[int]bool{}, nextNum: 100}
	if pa := k.plainArray(Array{int64(1), 2.5, true, Name("X"), String("hi"), Array{int64(3)}, Dict{"A": int64(4)}}); pa == nil {
		t.Error("plainArray returned nil")
	}
}
