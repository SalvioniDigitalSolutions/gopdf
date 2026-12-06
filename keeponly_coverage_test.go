package gopdf

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

// minimalICC returns a 132-byte syntactically valid ICC profile header
// carrying the "acsp" signature required by iccProfile.
func minimalICC() []byte {
	b := make([]byte, 132)
	binary.BigEndian.PutUint32(b[0:4], 132)
	copy(b[36:40], "acsp")
	return b
}

// minimalTTFForMaxp returns a tiny sfnt header with a maxp table declaring
// nGlyphs glyphs, for testing trueTypeGlyphs and cidToGIDMapFits.
func minimalTTFForMaxp(nGlyphs uint16) []byte {
	b := make([]byte, 12+16+6)
	// sfnt version 0x00010000, numTables=1
	copy(b[0:4], "\x00\x01\x00\x00")
	binary.BigEndian.PutUint16(b[4:6], 1)
	// table record: tag="maxp", offset=28, length=6
	copy(b[12:16], "maxp")
	binary.BigEndian.PutUint32(b[20:24], 28)
	binary.BigEndian.PutUint32(b[24:28], 6)
	// maxp version 1.0, numGlyphs
	binary.BigEndian.PutUint32(b[28:32], 0x00010000)
	binary.BigEndian.PutUint16(b[32:34], nGlyphs)
	return b
}

// TestKeepOnlyCovResources exercises colorSpaceArray, shading, pattern,
// extGState, decodeParms, filterNames, font (Type0/Type3/Differences/
// CIDToGIDMap/CMap/FontDescriptor), and inline images through KeepOnly.
func TestKeepOnlyCovResources(t *testing.T) {
	doc := New()
	doc.Compress = false
	doc.AddPage()
	r := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r)

	// Valid and invalid ICC streams.
	iccValid := u.AddObject(NewStream(Dict{"N": int64(3), "Range": Array{0.0, 1.0, 0.0, 1.0, 0.0, 1.0}}, minimalICC()))
	iccBadAlt := u.AddObject(NewStream(Dict{"N": int64(3), "Alternate": Name("DeviceRGB")}, []byte("not-icc")))
	iccBad1 := u.AddObject(NewStream(Dict{"N": int64(1)}, []byte("bad")))
	iccBad3 := u.AddObject(NewStream(Dict{"N": int64(3)}, []byte("bad")))
	iccBad4 := u.AddObject(NewStream(Dict{"N": int64(4)}, []byte("bad")))

	// Indexed lookup stream.
	idxLookup := u.AddObject(NewStream(Dict{}, []byte{0, 0, 0, 255, 255, 255}))

	// Functions: Type 0 sampled, Type 2 exponential, Type 3 stitching, Type 4 calculator.
	fn0 := u.AddObject(NewStream(Dict{
		"FunctionType": int64(0), "Domain": Array{0.0, 1.0}, "Range": Array{0.0, 1.0},
		"Size": Array{int64(2)}, "BitsPerSample": int64(8), "Order": int64(1),
	}, []byte{0, 255}))
	fn2 := Dict{
		"FunctionType": int64(2), "Domain": Array{0.0, 1.0},
		"C0": Array{0.0, 0.0, 0.0}, "C1": Array{1.0, 0.0, 0.0}, "N": 1.0,
	}
	fn3 := Dict{
		"FunctionType": int64(3), "Domain": Array{0.0, 1.0},
		"Functions": Array{fn2, fn2}, "Bounds": Array{0.5}, "Encode": Array{0.0, 1.0, 0.0, 1.0},
	}
	fn4 := u.AddObject(NewStream(Dict{
		"FunctionType": int64(4), "Domain": Array{0.0, 1.0, 0.0, 1.0}, "Range": Array{0.0, 1.0, 0.0, 1.0, 0.0, 1.0},
	}, []byte("{ 0.5 }")))

	// Shadings: Type 2 axial dict and Type 4 mesh stream.
	sh2 := u.AddObject(Dict{
		"ShadingType": int64(2), "ColorSpace": Name("DeviceRGB"),
		"Coords": Array{0.0, 0.0, 100.0, 0.0}, "Extend": Array{true, true},
		"Function": fn3, "AntiAlias": true, "BBox": Array{0.0, 0.0, 100.0, 100.0},
	})
	sh4 := u.AddObject(NewStream(Dict{
		"ShadingType": int64(4), "ColorSpace": Name("DeviceRGB"),
		"BitsPerCoordinate": int64(8), "BitsPerComponent": int64(8), "BitsPerFlag": int64(8),
		"Decode": Array{0.0, 100.0, 0.0, 100.0, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0},
	}, []byte{0, 0, 0, 0, 0, 0}))

	// Patterns: Type 1 tiling stream and Type 2 shading dict.
	pat1 := u.AddObject(NewStream(Dict{
		"Type": Name("Pattern"), "PatternType": int64(1), "PaintType": int64(1), "TilingType": int64(1),
		"BBox": Array{0.0, 0.0, 10.0, 10.0}, "XStep": 10.0, "YStep": 10.0,
		"Resources": Dict{},
	}, []byte("0 0 5 5 re f")))
	pat2 := u.AddObject(Dict{
		"Type": Name("Pattern"), "PatternType": int64(2), "Shading": sh2,
	})

	// Soft-mask Form XObject + ExtGState with SMask, BM array, TR, Font.
	smForm := u.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Form"),
		"BBox":  Array{0.0, 0.0, 50.0, 50.0},
		"Group": Dict{"Type": Name("Group"), "S": Name("Transparency"), "CS": Name("DeviceGray")},
	}, []byte("0.5 g 0 0 50 50 re f")))
	gsFont := u.AddObject(Dict{"Type": Name("Font"), "Subtype": Name("Type1"), "BaseFont": Name("Helvetica")})
	gs1 := u.AddObject(Dict{
		"Type": Name("ExtGState"), "LW": 2.0, "CA": 0.8, "ca": 0.7,
		"RI": Name("RelativeColorimetric"), "OP": true, "op": false, "OPM": int64(1),
		"BM": Array{Name("Multiply"), Name("Normal")}, "HT": Name("Default"),
		"TR": Name("Identity"), "TR2": fn0, "BG": Name("Default"), "UCR": Name("Identity"),
		"Font": Array{gsFont, 10.0},
		"SMask": Dict{
			"Type": Name("Mask"), "S": Name("Luminosity"), "G": smForm,
			"BC": Array{0.0}, "TR": Name("Identity"),
		},
	})
	gs2 := u.AddObject(Dict{"Type": Name("ExtGState"), "BM": Name("Screen"), "SMask": Name("None")})

	// Type 0 composite font with valid CIDToGIDMap, CIDSystemInfo, CMap encoding & ToUnicode.
	ttfProg := u.AddObject(NewStream(Dict{"Length1": int64(34)}, minimalTTFForMaxp(10)))
	cidMapGood := u.AddObject(NewStream(Dict{}, []byte{0, 0, 0, 1, 0, 2}))
	cidMapBad := u.AddObject(NewStream(Dict{}, []byte{0, 99})) // GID 99 >= 10 -> stripped
	encCMap := u.AddObject(NewStream(Dict{
		"Type": Name("CMap"), "CMapName": Name("CustomEnc"), "WMode": int64(0),
		"UseCMap":       Name("Identity-H"),
		"CIDSystemInfo": Dict{"Registry": String("Adobe"), "Ordering": String("Identity"), "Supplement": int64(0)},
	}, []byte("/CIDInit /ProcSet findresource begin 12 dict begin begincmap\n1 begincodespacerange <0000> <FFFF> endcodespacerange\n1 begincidchar <0041> 1 endcidchar\nendcmap")))
	tuCMap := u.AddObject(NewStream(Dict{}, []byte("1 begincodespacerange <0000> <FFFF> endcodespacerange\n1 beginbfchar <0041> <0041> endbfchar\n")))
	fdCID := u.AddObject(Dict{
		"Type": Name("FontDescriptor"), "FontName": Name("SubTTF"), "Flags": int64(4),
		"FontBBox": Array{0.0, 0.0, 1000.0, 1000.0}, "Lang": Name("en-US"),
		"CharSet": String("/A/B"), "Style": Dict{"Panose": String("0123456789ab")},
		"FontFile2": ttfProg,
	})
	descGood := u.AddObject(Dict{
		"Type": Name("Font"), "Subtype": Name("CIDFontType2"), "BaseFont": Name("SubTTF"),
		"CIDSystemInfo":  Dict{"Registry": String("Adobe"), "Ordering": String("Identity"), "Supplement": int64(0)},
		"FontDescriptor": fdCID, "CIDToGIDMap": cidMapGood, "DW": int64(500),
	})
	descBad := u.AddObject(Dict{
		"Type": Name("Font"), "Subtype": Name("CIDFontType2"), "BaseFont": Name("SubTTF"),
		"CIDSystemInfo":  Dict{"Registry": String("Adobe"), "Ordering": String("Identity"), "Supplement": int64(0)},
		"FontDescriptor": fdCID, "CIDToGIDMap": cidMapBad,
	})
	fType0 := u.AddObject(Dict{
		"Type": Name("Font"), "Subtype": Name("Type0"), "BaseFont": Name("SubTTF"),
		"Encoding": encCMap, "ToUnicode": tuCMap, "DescendantFonts": Array{descGood, descBad},
	})

	// Simple font with /Encoding dict + /Differences (secret name cleaned by policy).
	fDiff := u.AddObject(Dict{
		"Type": Name("Font"), "Subtype": Name("Type1"), "BaseFont": Name("Helvetica"),
		"Encoding": Dict{
			"Type": Name("Encoding"), "BaseEncoding": Name("WinAnsiEncoding"),
			"Differences": Array{int64(65), Name("SecretGlyph"), Name("B")},
		},
	})

	// Type 3 font with indirect CharProc.
	t3Proc := u.AddObject(NewStream(Dict{}, []byte("500 0 d0 0 0 100 100 re f")))
	fType3 := u.AddObject(Dict{
		"Type": Name("Font"), "Subtype": Name("Type3"),
		"FontBBox":   Array{0.0, 0.0, 500.0, 500.0},
		"FontMatrix": Array{0.001, 0.0, 0.0, 0.001, 0.0, 0.0},
		"CharProcs":  Dict{"SecretA": t3Proc},
		"Encoding":   Dict{"Differences": Array{int64(65), Name("SecretA")}},
	})

	// Image with Filter array + DecodeParms array (including JBIG2Globals) + Mask array.
	jbGlobals := u.AddObject(NewStream(Dict{}, []byte{0, 0, 0, 0}))
	flateData, _ := flateCompress([]byte{0xFF})
	imgMulti := u.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"Width": int64(1), "Height": int64(1), "BitsPerComponent": int64(8),
		"ColorSpace": Name("DeviceGray"),
		"Filter":     Array{Name("FlateDecode")},
		"DecodeParms": Array{Dict{
			"Predictor": int64(1), "Columns": int64(1), "Colors": int64(1),
			"BitsPerComponent": int64(8), "JBIG2Globals": jbGlobals,
		}},
		"Mask": Array{int64(0), int64(0)},
	}, flateData))

	// ColorSpace dictionary covering every family.
	csDict := Dict{
		"CSGray":   Array{Name("DeviceGray")},
		"CSPat":    Array{Name("Pattern"), Name("DeviceRGB")},
		"CSIdxS":   Array{Name("Indexed"), Name("DeviceRGB"), int64(1), String([]byte{0, 0, 0, 255, 255, 255})},
		"CSIdxStm": Array{Name("Indexed"), Name("DeviceRGB"), int64(1), idxLookup},
		"CSICC":    Array{Name("ICCBased"), iccValid},
		"CSICCAlt": Array{Name("ICCBased"), iccBadAlt},
		"CSICC1":   Array{Name("ICCBased"), iccBad1},
		"CSICC3":   Array{Name("ICCBased"), iccBad3},
		"CSICC4":   Array{Name("ICCBased"), iccBad4},
		"CSCalG":   Array{Name("CalGray"), Dict{"WhitePoint": Array{0.95, 1.0, 1.09}, "Gamma": 2.2}},
		"CSCalRGB": Array{Name("CalRGB"), Dict{"WhitePoint": Array{0.95, 1.0, 1.09}, "Gamma": Array{2.2, 2.2, 2.2}, "Matrix": Array{1.0, 0.0, 0.0, 0.0, 1.0, 0.0, 0.0, 0.0, 1.0}}},
		"CSLab":    Array{Name("Lab"), Dict{"WhitePoint": Array{0.95, 1.0, 1.09}, "Range": Array{-100.0, 100.0, -100.0, 100.0}}},
		"CSSep":    Array{Name("Separation"), Name("SpotRed"), Name("DeviceRGB"), fn2},
		"CSDeviceN": Array{Name("DeviceN"), Array{Name("InkA"), Name("InkB")}, Name("DeviceRGB"), fn4, Dict{
			"Subtype":   Name("NChannel"),
			"Colorants": Dict{"InkA": Array{Name("Separation"), Name("InkA"), Name("DeviceRGB"), fn2}},
			"Process":   Dict{"ColorSpace": Name("DeviceCMYK"), "Components": Array{Name("Cyan"), Name("Magenta")}},
		}},
	}

	pageRes := Dict{
		"ColorSpace": csDict,
		"Shading":    Dict{"Sh2": sh2, "Sh4": sh4},
		"Pattern":    Dict{"P1": pat1, "P2": pat2},
		"ExtGState":  Dict{"GS1": gs1, "GS2": gs2},
		"Font":       Dict{"F0": fType0, "FD": fDiff, "F3": fType3},
		"XObject":    Dict{"ImM": imgMulti},
	}
	if err := u.SetPageEntry(0, "Resources", pageRes); err != nil {
		t.Fatal(err)
	}
	p, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	// Reference every resource in the page content stream + an inline image.
	p.op(strings.Join([]string{
		"/GS1 gs /GS2 gs",
		"/CSGray cs 0 sc /CSPat cs /P1 scn /P2 scn",
		"/CSIdxS cs 0 sc /CSIdxStm cs 1 sc",
		"/CSICC cs 0 0 0 sc /CSICCAlt cs 0 0 0 sc",
		"/CSICC1 cs 0 sc /CSICC3 cs 0 0 0 sc /CSICC4 cs 0 0 0 0 sc",
		"/CSCalG cs 0 sc /CSCalRGB cs 0 0 0 sc /CSLab cs 50 0 0 sc",
		"/CSSep cs 1 scn /CSDeviceN cs 1 0 scn",
		"/Sh2 sh /Sh4 sh /ImM Do",
		"BT /F0 10 Tf <0041> Tj /FD 10 Tf (A) Tj /F3 10 Tf (A) Tj ET",
		"BI /W 1 /H 1 /BPC 8 /CS /RGB ID \xff\x00\x00 EI",
	}, "\n"))

	var rawBuf bytes.Buffer
	if _, err := u.WriteTo(&rawBuf); err != nil {
		t.Fatal(err)
	}

	src := NewReaderOrFail(t, rawBuf.Bytes())
	var out bytes.Buffer
	_, err = KeepOnly(src, &out, KeepPolicy{
		Text: func(s string) string { return strings.ReplaceAll(s, "Secret", "Clean") },
	})
	if err != nil {
		t.Fatalf("KeepOnly failed: %v", err)
	}
	clean := NewReaderOrFail(t, out.Bytes())
	if clean.NumPages() != 1 {
		t.Fatalf("NumPages = %d", clean.NumPages())
	}
	if bytes.Contains(out.Bytes(), []byte("Secret")) {
		t.Error("policy did not scrub Secret from Differences / CharProcs glyph names")
	}
}

// TestKeepOnlyCovUnits exercises edge helpers across keeponly_*.go:
// visibility expressions, inline image abbreviations, JPEG/JP2 metadata
// stripping, knownCMapName, glyphNameRune, and nil reader refusal.
func TestKeepOnlyCovUnits(t *testing.T) {
	if _, err := KeepOnly(nil, &bytes.Buffer{}, KeepPolicy{}); err == nil {
		t.Error("KeepOnly(nil) succeeded, want error")
	}
	if !knownCMapName("Identity-H") || !knownCMapName("UniJIS-UTF16-H") || knownCMapName("Bogus-CMap") {
		t.Error("knownCMapName gave wrong result")
	}
	if _, ok := glyphNameRune("A"); !ok {
		t.Error("glyphNameRune failed on A")
	}
	if _, ok := glyphNameRune("uni0041"); !ok {
		t.Error("glyphNameRune failed on uni0041")
	}
	if _, ok := glyphNameRune("noSuchGlyph999"); ok {
		t.Error("glyphNameRune succeeded on unknown glyph")
	}
	for _, s := range []Name{"DeviceGray", "DeviceRGB", "DeviceCMYK"} {
		if !deviceSpace(s) {
			t.Errorf("deviceSpace(%q) = false", s)
		}
	}
	if deviceSpace("Separation") {
		t.Error("deviceSpace(Separation) = true")
	}
	for _, s := range []Name{"G", "RGB", "CMYK", "I", "Indexed"} {
		if !inlineSpaceAbbrev(s) {
			t.Errorf("inlineSpaceAbbrev(%q) = false", s)
		}
	}
	if inlineSpaceAbbrev("Other") {
		t.Error("inlineSpaceAbbrev(Other) = true")
	}

	// JPEG metadata stripping: APP1 EXIF + COM comment + APP0 JFIF thumbnail.
	var jpg bytes.Buffer
	jpg.Write([]byte{0xFF, 0xD8}) // SOI
	// APP0 JFIF with 1x1 RGB thumbnail (length = 2 + 14 + 3 = 19)
	jpg.Write([]byte{0xFF, 0xE0, 0x00, 19})
	jpg.WriteString("JFIF\x00")
	jpg.Write([]byte{1, 1, 0, 0, 1, 0, 1, 1, 1, 0xAA, 0xBB, 0xCC})
	// APP1 EXIF
	jpg.Write([]byte{0xFF, 0xE1, 0x00, 8})
	jpg.WriteString("SECRET")
	// COM comment
	jpg.Write([]byte{0xFF, 0xFE, 0x00, 6})
	jpg.WriteString("NOTE")
	// SOS + EOI
	jpg.Write([]byte{0xFF, 0xDA, 0x00, 0x04, 0x00, 0x00, 0xFF, 0xD9})
	stripped, ok := jpegWithoutNotes(jpg.Bytes())
	if !ok || bytes.Contains(stripped, []byte("SECRET")) || bytes.Contains(stripped, []byte("NOTE")) {
		t.Error("jpegWithoutNotes kept EXIF or comment")
	}

	// JP2 box stripping: xml box + uuid box + jp2c codestream with COM marker (0xFF64).
	var jp2 bytes.Buffer
	writeBox := func(typ string, payload []byte) {
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(8+len(payload)))
		copy(hdr[4:8], typ)
		jp2.Write(hdr[:])
		jp2.Write(payload)
	}
	writeBox("jP  ", []byte{0x0D, 0x0A, 0x87, 0x0A})
	writeBox("xml ", []byte("<secret>metadata</secret>"))
	writeBox("uuid", make([]byte, 20))
	var cs bytes.Buffer
	cs.Write([]byte{0xFF, 0x4F})                // SOC
	cs.Write([]byte{0xFF, 0x64, 0x00, 8, 0, 1}) // CME comment (length 8 -> 6 payload bytes)
	cs.WriteString("HIDE")
	cs.Write([]byte{0xFF, 0x90, 0x00, 2, 0xFF, 0xD9}) // SOT + EOC
	writeBox("jp2c", cs.Bytes())
	cleanJP2, ok := jpxWithoutNotes(jp2.Bytes())
	if !ok || bytes.Contains(cleanJP2, []byte("secret")) || bytes.Contains(cleanJP2, []byte("HIDE")) {
		t.Error("jpxWithoutNotes kept xml box or codestream comment")
	}

	// OCMD visibility expressions (/VE with /Not, /And, /Or) and policies.
	rOC := &Reader{cache: map[int]any{
		10: Dict{"Type": Name("OCG")},
		20: Dict{"Type": Name("OCG")},
	}}
	oc := &ocVisibility{r: rOC, any: true, base: "ON", off: map[int]bool{10: true}, on: map[int]bool{20: true}}
	if !oc.expression(Array{Name("Not"), Ref{Num: 10}}, 0) {
		t.Error("Not(hidden) should be visible")
	}
	if oc.expression(Array{Name("And"), Ref{Num: 10}, Ref{Num: 20}}, 0) {
		t.Error("And(hidden, visible) should be hidden")
	}
	if !oc.expression(Array{Name("Or"), Ref{Num: 10}, Ref{Num: 20}}, 0) {
		t.Error("Or(hidden, visible) should be visible")
	}
	if !oc.visible(Dict{"Type": Name("OCMD"), "OCGs": Array{Ref{Num: 10}, Ref{Num: 20}}, "P": Name("AnyOn")}, 0) {
		t.Error("AnyOn failed")
	}
	if oc.visible(Dict{"Type": Name("OCMD"), "OCGs": Array{Ref{Num: 10}, Ref{Num: 20}}, "P": Name("AllOn")}, 0) {
		t.Error("AllOn failed")
	}
	if !oc.visible(Dict{"Type": Name("OCMD"), "OCGs": Array{Ref{Num: 10}, Ref{Num: 20}}, "P": Name("AnyOff")}, 0) {
		t.Error("AnyOff failed")
	}
	if oc.visible(Dict{"Type": Name("OCMD"), "OCGs": Array{Ref{Num: 10}, Ref{Num: 20}}, "P": Name("AllOff")}, 0) {
		t.Error("AllOff failed")
	}
	if !oc.visible(Dict{"Type": Name("OCMD"), "VE": Array{Name("Or"), Array{Name("Not"), Ref{Num: 10}}}}, 0) {
		t.Error("nested VE failed")
	}
	ocOff := &ocVisibility{r: rOC, any: true, base: "OFF", on: map[int]bool{20: true}}
	if ocOff.visible(Ref{Num: 10}, 0) || !ocOff.visible(Ref{Num: 20}, 0) {
		t.Error("base=OFF visibility failed")
	}
}
