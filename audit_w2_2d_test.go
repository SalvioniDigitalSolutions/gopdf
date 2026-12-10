package gopdf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"
)

func assertFiniteRGB(t *testing.T, label string, rgb [3]float64) {
	t.Helper()
	for i, v := range rgb {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
			t.Errorf("%s[%d] = %v, want finite value in [0, 1]", label, i, v)
		}
	}
}

// TestAuditW2_2d_Finding143_ICCNaNAndExponentialSafety verifies NaN/Inf and
// lower-bound safety in ICC curve/CLUT/sRGB/Lab evaluation and Type 2
// exponential functions (including end-to-end Separation -> ICCBased rendering
// and image decoding).
func TestAuditW2_2d_Finding143_ICCNaNAndExponentialSafety(t *testing.T) {
	nan := math.NaN()
	pinf := math.Inf(1)
	ninf := math.Inf(-1)

	// 1. srgbEncode guards NaN and Inf.
	if v := srgbEncode(nan); v != 0 {
		t.Errorf("srgbEncode(NaN) = %v, want 0", v)
	}
	if v := srgbEncode(ninf); v != 0 {
		t.Errorf("srgbEncode(-Inf) = %v, want 0", v)
	}
	if v := srgbEncode(pinf); v != 1 {
		t.Errorf("srgbEncode(+Inf) = %v, want 1", v)
	}

	// 2. CalGray, CalRGB, Lab spaces guard NaN/Inf.
	cg := parseCalGray(nil, Dict{})
	assertFiniteRGB(t, "calGray(NaN)", cg.toRGB(nan))
	assertFiniteRGB(t, "calGray(+Inf)", cg.toRGB(pinf))

	cr := parseCalRGB(nil, Dict{})
	assertFiniteRGB(t, "calRGB(NaN,+Inf,-Inf)", cr.toRGB(nan, pinf, ninf))

	lab := parseLabSpace(nil, Dict{})
	assertFiniteRGB(t, "lab(NaN,NaN,NaN)", lab.toRGB(nan, nan, nan))
	assertFiniteRGB(t, "lab(+Inf,-Inf,+Inf)", lab.toRGB(pinf, ninf, pinf))

	// 3. iccCurve.eval guards NaN/Inf and negative int(NaN) on amd64.
	curves := []*iccCurve{
		mustParseCurve(t, makeICCCurvIdentity()),
		mustParseCurve(t, makeICCCurvGamma(2.2)),
		mustParseCurve(t, makeICCCurvTable([]uint16{0, 32768, 65535})),
		mustParseCurve(t, makeICCParaCurve(0, 2.2)),
		mustParseCurve(t, makeICCParaCurve(1, 2.2, 1.0, 0.0)),
		mustParseCurve(t, makeICCParaCurve(2, 2.2, 1.0, 0.0, 0.05)),
		mustParseCurve(t, makeICCParaCurve(3, 2.4, 1/1.055, 0.055/1.055, 1/12.92, 0.04045)),
		mustParseCurve(t, makeICCParaCurve(4, 2.2, 1.0, 0.0, 0.5, 0.2, 0.01, 0.02)),
	}
	for i, c := range curves {
		for _, x := range []float64{nan, ninf, pinf, -100, 100} {
			y := c.eval(x)
			if math.IsNaN(y) || math.IsInf(y, 0) || y < 0 || y > 1 {
				t.Errorf("curve[%d].eval(%v) = %v, want finite in [0,1]", i, x, y)
			}
		}
	}

	// 4. Built-in sRGB (table curv) and CMYK (mft1 CLUT) profiles survive NaN/Inf without panic.
	srgbProf, err := parseICCProfile(BuildSRGBProfile())
	if err != nil {
		t.Fatalf("parseICCProfile(sRGB): %v", err)
	}
	assertFiniteRGB(t, "sRGB.toRGB(NaN)", srgbProf.toRGB([]float64{nan, nan, nan}))
	assertFiniteRGB(t, "sRGB.toRGB(Inf)", srgbProf.toRGB([]float64{ninf, pinf, nan}))

	cmykProf, err := parseICCProfile(BuildCMYKProfile())
	if err != nil {
		t.Fatalf("parseICCProfile(CMYK): %v", err)
	}
	assertFiniteRGB(t, "CMYK.toRGB(NaN)", cmykProf.toRGB([]float64{nan, nan, nan, nan}))
	assertFiniteRGB(t, "CMYK.toRGB(Inf)", cmykProf.toRGB([]float64{ninf, pinf, nan, 0.5}))
	// Direct interpCLUT call with NaN/Inf coordinates.
	if cmykProf.a2b0 == nil {
		t.Fatal("CMYK profile missing a2b0 LUT")
	}
	assertFiniteRGB(t, "CMYK.interpCLUT(NaN)", cmykProf.a2b0.interpCLUT([]float64{nan, ninf, pinf, nan}))

	// 5. Type 2 exponential function with N=-1, C0=C1=[0,0,0] at t=0 must not produce NaN.
	r0 := onePageReader(t)
	expFn := loadFunction(r0, Dict{
		"FunctionType": int64(2),
		"Domain":       Array{0.0, 1.0},
		"C0":           Array{0.0, 0.0, 0.0},
		"C1":           Array{0.0, 0.0, 0.0},
		"N":            -1.0,
	})
	if expFn == nil {
		t.Fatal("loadFunction(exponential) returned nil")
	}
	for _, x := range []float64{0, 0.5, 1, nan, ninf, pinf} {
		out := expFn.eval(x)
		if len(out) != 3 {
			t.Fatalf("exponential.eval(%v) len=%d, want 3", x, len(out))
		}
		for i, v := range out {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Errorf("exponential.eval(%v)[%d] = %v, want finite", x, i, v)
			}
		}
	}

	// 6. End-to-end crafted PDF: Separation -> ICCBased + Type 2 (/N -1, C0=C1=[0,0,0])
	// exercised via both ImageRef.Decode() and RenderPage().
	doc := New()
	doc.AddPageSize(PageSize{W: 40, H: 40})
	rBase := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(rBase)
	iccRef := Ref{Num: u.add(&rawStream{
		dict: Dict{"N": int64(3)},
		data: BuildSRGBProfile(),
	})}
	sepCS := Array{
		Name("Separation"),
		Name("BadSpot"),
		Array{Name("ICCBased"), iccRef},
		Dict{
			"FunctionType": int64(2),
			"Domain":       Array{0.0, 1.0},
			"C0":           Array{0.0, 0.0, 0.0},
			"C1":           Array{0.0, 0.0, 0.0},
			"N":            -1.0,
		},
	}
	imgRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type":             Name("XObject"),
			"Subtype":          Name("Image"),
			"Width":            int64(2),
			"Height":           int64(2),
			"BitsPerComponent": int64(8),
			"ColorSpace":       sepCS,
		},
		data: []byte{0, 0, 0, 0},
	})}
	contentRef := Ref{Num: u.add(&rawStream{
		dict: Dict{},
		data: []byte("/Sep cs 0 scn 0 0 40 40 re f q 20 0 0 20 0 0 cm /Im1 Do Q\n"),
	})}
	pNum, _ := rBase.pageObjectNumber(0)
	pDict := cloneDict(u.pageDict(pNum, 0))
	pDict["Contents"] = contentRef
	pDict["Resources"] = Dict{
		"ColorSpace": Dict{"Sep": sepCS},
		"XObject":    Dict{"Im1": imgRef},
	}
	u.set(pNum, pDict)
	var pdfBuf bytes.Buffer
	if _, err := u.WriteTo(&pdfBuf); err != nil {
		t.Fatal(err)
	}
	rCrafted := NewReaderOrFail(t, pdfBuf.Bytes())
	imgs, err := rCrafted.PageImages(0)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("PageImages: len=%d err=%v", len(imgs), err)
	}
	if _, err := imgs[0].Decode(); err != nil {
		t.Fatalf("ImageRef.Decode panicked or failed: %v", err)
	}
	if _, err := rCrafted.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true}); err != nil {
		t.Fatalf("RenderPage failed: %v", err)
	}
}

// TestAuditW2_2d_Finding144_HalftoneType5DAGAndBudget verifies ISO 32000-1
// Table 132 rejection of nested Type 5 halftones, Ref memoization of shared
// threshold streams, colorant capping, and threshold byte budgets.
func TestAuditW2_2d_Finding144_HalftoneType5DAGAndBudget(t *testing.T) {
	// 1. 4-level Type-5 DAG pointing to a 64 KiB Flate-compressed Type-6 stream.
	doc := New()
	doc.AddPage()
	r0 := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r0)

	raw64K := bytes.Repeat([]byte{128}, 256*256)
	comp64K, err := flateCompress(raw64K)
	if err != nil {
		t.Fatal(err)
	}
	leafRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"HalftoneType": int64(6),
			"Width":        int64(256),
			"Height":       int64(256),
			"Filter":       Name("FlateDecode"),
		},
		data: comp64K,
	})}

	// Build 4 levels of nested Type 5 halftones (6^4 = 1,296 paths).
	curRef := leafRef
	for lvl := 0; lvl < 4; lvl++ {
		d := Dict{"HalftoneType": int64(5)}
		for k := 0; k < 6; k++ {
			d[Name(fmt.Sprintf("C%d", k))] = curRef
		}
		d["Default"] = curRef
		curRef = Ref{Num: u.add(d)}
	}
	// Also test a legal depth-1 Type 5 with 200 colorant keys sharing leafRef.
	wide5 := Dict{"HalftoneType": int64(5), "Default": leafRef}
	for k := 0; k < 200; k++ {
		wide5[Name(fmt.Sprintf("Spot%03d", k))] = leafRef
	}
	wide5Ref := Ref{Num: u.add(wide5)}

	// Also test a self-referencing Type 5 cycle.
	cycNum := u.add(Dict{"HalftoneType": int64(5)})
	u.set(cycNum, Dict{"HalftoneType": int64(5), "Default": Ref{Num: cycNum}})

	pNum, _ := r0.pageObjectNumber(0)
	pDict := cloneDict(u.pageDict(pNum, 0))
	pDict["Resources"] = Dict{
		"ExtGState": Dict{
			"GSDAG":  Dict{"HT": curRef},
			"GSWide": Dict{"HT": wide5Ref},
			"GSCyc":  Dict{"HT": Ref{Num: cycNum}},
		},
	}
	u.set(pNum, pDict)
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, out.Bytes())
	hts, err := r.PageHalftones(0)
	if err != nil {
		t.Fatalf("PageHalftones: %v", err)
	}
	// Nested Type 5 entries must be rejected per ISO 32000-1 Table 132.
	if dagHT := hts["GSDAG"]; dagHT == nil {
		t.Fatal("expected top-level Type 5 GSDAG halftone")
	} else if len(dagHT.Colorants) != 0 {
		t.Errorf("nested Type 5 DAG retained %d nested colorants, want 0", len(dagHT.Colorants))
	}
	if cycHT := hts["GSCyc"]; cycHT != nil && len(cycHT.Colorants) != 0 {
		t.Errorf("self-referencing Type 5 cycle retained %d colorants, want 0", len(cycHT.Colorants))
	}
	// Legal depth-1 wide Type 5 must cap colorants and share one memoized *Halftone.
	wideHT := hts["GSWide"]
	if wideHT == nil || wideHT.Type != 5 {
		t.Fatalf("GSWide = %+v, want Type 5", wideHT)
	}
	if len(wideHT.Colorants) != maxHalftoneColorants {
		t.Errorf("GSWide colorant count = %d, want %d", len(wideHT.Colorants), maxHalftoneColorants)
	}
	defHT := wideHT.Colorants["Default"]
	if defHT == nil || defHT.Type != 6 || len(defHT.Thresholds) != 65536 {
		t.Fatalf("GSWide Default = %+v", defHT)
	}
	for k, sub := range wideHT.Colorants {
		if sub != defHT {
			t.Errorf("colorant %q did not reuse memoized *Halftone pointer", k)
			break
		}
	}

	// 2. Cumulative decoded threshold byte budget across distinct streams.
	doc2 := New()
	doc2.AddPage()
	r2Base := NewReaderOrFail(t, docBytes(t, doc2))
	u2 := Update(r2Base)
	raw1M := make([]byte, 1024*1024)
	comp1M, err := flateCompress(raw1M)
	if err != nil {
		t.Fatal(err)
	}
	budget5 := Dict{"HalftoneType": int64(5)}
	for i := 0; i < 8; i++ {
		ref := Ref{Num: u2.add(&rawStream{
			dict: Dict{
				"HalftoneType": int64(6),
				"Width":        int64(1024),
				"Height":       int64(1024),
				"Filter":       Name("FlateDecode"),
			},
			data: comp1M,
		})}
		budget5[Name(fmt.Sprintf("K%d", i))] = ref
	}
	p2Num, _ := r2Base.pageObjectNumber(0)
	p2Dict := cloneDict(u2.pageDict(p2Num, 0))
	p2Dict["Resources"] = Dict{"ExtGState": Dict{"GSB": Dict{"HT": budget5}}}
	u2.set(p2Num, p2Dict)
	var out2 bytes.Buffer
	if _, err := u2.WriteTo(&out2); err != nil {
		t.Fatal(err)
	}
	r2 := NewReaderOrFail(t, out2.Bytes())
	hts2, err := r2.PageHalftones(0)
	if err != nil {
		t.Fatal(err)
	}
	totalRetained := 0
	for _, sub := range hts2["GSB"].Colorants {
		totalRetained += len(sub.Thresholds)
	}
	if totalRetained > maxHalftoneThresholdBytes {
		t.Errorf("retained %d threshold bytes, exceeds budget %d", totalRetained, maxHalftoneThresholdBytes)
	}
	if totalRetained == 0 {
		t.Error("expected some threshold streams within budget to decode")
	}
}

// TestAuditW2_2d_Finding145_ICCCLUTDeduplicationAndCompactStorage verifies
// shared-tag *iccLUT deduplication, compact uint8/uint16 storage, and CLUT
// sample budgets.
func TestAuditW2_2d_Finding145_ICCCLUTDeduplicationAndCompactStorage(t *testing.T) {
	// 1. BuildCMYKProfile shares A2B0 across A2B1 and A2B2 -> single *iccLUT instance + compact uint8 storage.
	cmykProf, err := parseICCProfile(BuildCMYKProfile())
	if err != nil {
		t.Fatalf("parseICCProfile(BuildCMYKProfile): %v", err)
	}
	if cmykProf.a2b0 == nil || cmykProf.a2b0 != cmykProf.a2b1 || cmykProf.a2b0 != cmykProf.a2b2 {
		t.Fatalf("shared A2B tags not deduplicated: a2b0=%p a2b1=%p a2b2=%p", cmykProf.a2b0, cmykProf.a2b1, cmykProf.a2b2)
	}
	if len(cmykProf.a2b0.clut8) == 0 || len(cmykProf.a2b0.clut16) != 0 {
		t.Errorf("expected compact clut8 storage for mft1, got len(clut8)=%d len(clut16)=%d",
			len(cmykProf.a2b0.clut8), len(cmykProf.a2b0.clut16))
	}

	// 2. Oversized 4-channel mft1 CLUT (grid=34 -> 4,009,008 samples) is rejected cleanly.
	makeMFT1 := func(inCh, grid int) []byte {
		var buf bytes.Buffer
		buf.WriteString("mft1")
		buf.Write([]byte{0, 0, 0, 0, byte(inCh), 3, byte(grid), 0})
		var mat [36]byte
		writeS15Fixed16(mat[0:4], 1)
		writeS15Fixed16(mat[16:20], 1)
		writeS15Fixed16(mat[32:36], 1)
		buf.Write(mat[:])
		buf.Write(make([]byte, inCh*256))
		clutPts := 1
		for i := 0; i < inCh; i++ {
			clutPts *= grid
		}
		buf.Write(make([]byte, clutPts*3))
		buf.Write(make([]byte, 3*256))
		return buf.Bytes()
	}
	oversized := assembleICCProfile("prtr", "CMYK", "XYZ ", []iccTagEntry{
		{sig: "A2B0", data: makeMFT1(4, 34)},
		{sig: "A2B1", ref: "A2B0"},
		{sig: "A2B2", ref: "A2B0"},
	})
	if _, err := parseICCProfile(oversized); err == nil {
		t.Error("expected oversized 34^4*3 mft1 CLUT to be rejected")
	}

	// 3. Cumulative profile CLUT budget across 3 distinct 20^4*3 (480k each) LUTs:
	// A2B0 fits (480k <= 512 KiB), but A2B1 & A2B2 exceed the 768 KiB cumulative budget.
	lut20 := makeMFT1(4, 20)
	distinctBig := assembleICCProfile("prtr", "CMYK", "XYZ ", []iccTagEntry{
		{sig: "A2B0", data: lut20},
		{sig: "A2B1", data: append([]byte(nil), lut20...)},
		{sig: "A2B2", data: append([]byte(nil), lut20...)},
	})
	pBig, err := parseICCProfile(distinctBig)
	if err != nil {
		t.Fatalf("parseICCProfile(distinct 20^4): %v", err)
	}
	if pBig.a2b0 == nil {
		t.Fatal("expected A2B0 (480k samples) to load")
	}
	if pBig.a2b1 != nil || pBig.a2b2 != nil {
		t.Errorf("expected A2B1/A2B2 to be blocked by cumulative CLUT budget, got a2b1=%v a2b2=%v", pBig.a2b1 != nil, pBig.a2b2 != nil)
	}
}

// TestAuditW2_2d_Finding146_PrepressAppearanceResourcesAndPrefix verifies that
// AddPrinterMark and AddTrapNetwork preserve p.resPrefix and register resources
// on p.doc in Draw callbacks (across fresh Document, EditPage, and Updater).
func TestAuditW2_2d_Finding146_PrepressAppearanceResourcesAndPrefix(t *testing.T) {
	// Build a base PDF with existing /F1 resource so EditPage and Updater assign a non-empty resPrefix.
	baseDoc := New()
	baseDoc.Compress = false
	bp := baseDoc.AddPageSize(PageSize{W: 200, H: 200})
	bp.SetFont(Helvetica, 12)
	bp.Text(10, 20, "Base")
	baseBytes := docBytes(t, baseDoc)

	// 1. EditPage path: resPrefix is non-empty and must propagate into sub *Page.
	rBase := NewReaderOrFail(t, baseBytes)
	editDoc := New()
	editDoc.Compress = false
	ep, err := editDoc.EditPage(rBase, 0)
	if err != nil {
		t.Fatalf("EditPage: %v", err)
	}
	prefix := ep.resPrefix
	if prefix == "" {
		t.Fatal("expected non-empty resPrefix on EditPage")
	}
	spot := editDoc.DefineSpotColor("All", [4]float64{1, 1, 1, 1})
	calRGB, err := editDoc.DefineCalRGBColorSpace([3]float64{}, [3]float64{}, [3]float64{}, [9]float64{})
	if err != nil {
		t.Fatal(err)
	}
	ep.AddPrinterMark(0, 0, 50, 20, PrinterMarkOptions{
		MarkName: "ColorBar",
		Draw: func(sub *Page) {
			sub.SetFont(Courier, 8)
			sub.SetFillSpot(spot, 1.0)
			sub.SetAlpha(0.9, 1.0)
			sub.Text(2, 12, "REG")
			sub.SetFillColorSpace(calRGB, 1, 0, 0)
			sub.Rect(20, 2, 10, 10, Fill)
		},
	})
	ep.AddTrapNetwork(TrapNetwork{
		Draw: func(sub *Page) {
			sub.SetFont(Helvetica, 6)
			sub.SetFillSpot(spot, 0.5)
			sub.Text(5, 10, "TRAP")
		},
	})
	if len(ep.annots) != 2 {
		t.Fatalf("expected 2 prepress annots, got %d", len(ep.annots))
	}
	for i, a := range ep.annots {
		if a.apResources != nil {
			t.Errorf("annot[%d].apResources should stay nil for document resource attachment", i)
		}
		s := string(a.ap)
		if !strings.Contains(s, "/"+prefix+"F") {
			t.Errorf("annot[%d] AP stream missing prefixed font /%sF*: %q", i, prefix, s)
		}
		if !strings.Contains(s, "/"+prefix+"CS") {
			t.Errorf("annot[%d] AP stream missing prefixed spot /%sCS*: %q", i, prefix, s)
		}
	}
	if !strings.Contains(string(ep.annots[0].ap), "/"+prefix+"CCS") ||
		!strings.Contains(string(ep.annots[0].ap), "/"+prefix+"GS") {
		t.Errorf("PrinterMark AP stream missing prefixed CCS/GS: %q", string(ep.annots[0].ap))
	}
	if len(editDoc.fonts) < 2 || len(editDoc.spotColors) != 1 || len(editDoc.customCS) != 1 || len(editDoc.alphas) != 1 {
		t.Errorf("expected resources registered on editDoc, got fonts=%d spots=%d customCS=%d alphas=%d",
			len(editDoc.fonts), len(editDoc.spotColors), len(editDoc.customCS), len(editDoc.alphas))
	}

	// 2. Updater path: resPrefix must also propagate into sub *Page.
	u := Update(rBase)
	up, err := u.Page(0)
	if err != nil {
		t.Fatalf("Updater.Page: %v", err)
	}
	uPrefix := up.resPrefix
	if uPrefix == "" {
		t.Fatal("expected non-empty resPrefix on UpdatablePage")
	}
	up.AddPrinterMark(0, 0, 40, 20, PrinterMarkOptions{
		MarkName: "CutMarks",
		Draw: func(sub *Page) {
			sub.SetFont(Helvetica, 7)
			sub.Text(2, 10, "CUT")
		},
	})
	if len(up.annots) != 1 || !strings.Contains(string(up.annots[0].ap), "/"+uPrefix+"F") {
		t.Errorf("Updater PrinterMark AP missing prefixed font /%sF*: %q", uPrefix, string(up.annots[0].ap))
	}
}

// TestAuditW2_2d_Finding147_MeshAndSampledWriterValidation verifies integer
// overflow protection and non-finite coordinate rejection in mesh writers and
// NewSampledFunctionStream.
func TestAuditW2_2d_Finding147_MeshAndSampledWriterValidation(t *testing.T) {
	doc := New()
	p := doc.AddPage()

	// 1. PaintLatticeMesh integer overflow cases.
	for _, vpr := range []int{1 << 62, (1 << 62) + 1, math.MaxInt, -5, 0, 1} {
		if err := p.PaintLatticeMesh(vpr, nil); err == nil {
			t.Errorf("PaintLatticeMesh(%d, nil) succeeded, want error", vpr)
		}
	}
	if err := p.PaintLatticeMesh(1<<62, []MeshVertex{{0, 0, Black}, {1, 0, White}}); err == nil {
		t.Error("PaintLatticeMesh(1<<62, 2 verts) succeeded, want error")
	}

	// 2. Non-finite coordinates in Lattice, Coons, and Tensor patch meshes.
	badCoords := []float64{math.NaN(), math.Inf(1), math.Inf(-1)}
	for _, bad := range badCoords {
		verts := []MeshVertex{
			{bad, 0, Black}, {10, 0, Black},
			{0, 10, Black}, {10, 10, Black},
		}
		if err := p.PaintLatticeMesh(2, verts); err == nil {
			t.Errorf("PaintLatticeMesh with %v succeeded, want error", bad)
		}
		var cp CoonsPatch
		cp.Points[3] = [2]float64{10, bad}
		if err := p.PaintCoonsPatchMesh([]CoonsPatch{cp}); err == nil {
			t.Errorf("PaintCoonsPatchMesh with %v succeeded, want error", bad)
		}
		var tp TensorPatch
		tp.Points[15] = [2]float64{bad, 5}
		if err := p.PaintTensorPatchMesh([]TensorPatch{tp}); err == nil {
			t.Errorf("PaintTensorPatchMesh with %v succeeded, want error", bad)
		}
	}
	// Overflowing coordinate span (-1e308 to +1e308).
	if err := p.PaintLatticeMesh(2, []MeshVertex{
		{-1e308, 0, Black}, {1e308, 0, Black},
		{0, 10, Black}, {10, 10, Black},
	}); err == nil {
		t.Error("PaintLatticeMesh with overflowing span succeeded, want error")
	}

	// 3. NewSampledFunctionStream integer overflow and non-finite validation.
	for _, sz := range [][]int{{1 << 32, 1 << 32}, {1 << 31, 1 << 32}, {math.MaxInt, 2}} {
		if _, err := NewSampledFunctionStream(SampledFunctionSpec{
			Domain:  []float64{0, 1, 0, 1},
			Range:   []float64{0, 1},
			Size:    sz,
			Samples: nil,
		}); err == nil {
			t.Errorf("NewSampledFunctionStream(Size=%v) succeeded, want overflow error", sz)
		}
	}
	if _, err := NewSampledFunctionStream(SampledFunctionSpec{
		Domain:  []float64{0, 1},
		Range:   []float64{0, 1},
		Size:    []int{2},
		Samples: []float64{0, math.NaN()},
	}); err == nil {
		t.Error("NewSampledFunctionStream with NaN sample succeeded, want error")
	}
	if _, err := NewSampledFunctionStream(SampledFunctionSpec{
		Domain:  []float64{0, math.Inf(1)},
		Range:   []float64{0, 1},
		Size:    []int{2},
		Samples: []float64{0, 1},
	}); err == nil {
		t.Error("NewSampledFunctionStream with Inf Domain succeeded, want error")
	}
}

// TestAuditW2_2d_Finding148_CheckPDFXAndCheckPDFVT verifies conformance level
// matching, XMP parsing (no raw substring bypass), PDF/X-6 per-page
// OutputIntents, inverted BleedBox, array BM, Image SMask, Form XObject
// resources/groups, PDF/X-1a color spaces & RGB operators, and pdfxCheck rules.
func TestAuditW2_2d_Finding148_CheckPDFXAndCheckPDFVT(t *testing.T) {
	hasRule := func(issues []PDFXIssue, substr string) bool {
		for _, iss := range issues {
			if strings.Contains(iss.Rule, substr) || strings.Contains(iss.Detail, substr) {
				return true
			}
		}
		return false
	}

	// 1. Conformance level mismatch: clean PDF/X-4 doc (no transparency/RGB) MUST fail CheckPDFX(PDFX1a) and CheckPDFX(PDFX3).
	x4Doc := New()
	x4Doc.SetPDFX(PDFX4, "FOGRA39")
	p4 := x4Doc.AddPage()
	p4.SetFillCMYK(1, 0, 0, 0)
	p4.Rect(10, 10, 50, 50, Fill)
	rx4 := NewReaderOrFail(t, docBytes(t, x4Doc))
	if issues := rx4.CheckPDFX(PDFX4); len(issues) != 0 {
		t.Errorf("clean PDF/X-4 CheckPDFX(PDFX4) = %+v, want 0", issues)
	}
	if issues := rx4.CheckPDFX(PDFX1a); !hasRule(issues, "GTS_PDFXVersion mismatch") {
		t.Errorf("PDF/X-4 checked against PDFX1a = %+v, want GTS_PDFXVersion mismatch", issues)
	}
	if issues := rx4.CheckPDFX(PDFX3); !hasRule(issues, "GTS_PDFXVersion mismatch") {
		t.Errorf("PDF/X-4 checked against PDFX3 = %+v, want GTS_PDFXVersion mismatch", issues)
	}
	if issues := rx4.CheckPDFX(PDFX6); !hasRule(issues, "GTS_PDFXVersion mismatch") {
		t.Errorf("PDF/X-4 checked against PDFX6 = %+v, want GTS_PDFXVersion mismatch", issues)
	}

	// 2. Fake XMP substring: mentioning "GTS_PDFXVersion" in dc:title must NOT pass.
	fakeDoc := New()
	fakeDoc.SetInfo(Info{Title: "About GTS_PDFXVersion", Trapped: "False"})
	fakeDoc.SetXMP(true)
	fp := fakeDoc.AddPage()
	fp.SetTrimBox(Box{0, 0, fp.Width(), fp.Height()})
	rFake := NewReaderOrFail(t, docBytes(t, fakeDoc))
	if issues := rFake.CheckPDFX(PDFX4); !hasRule(issues, "missing GTS_PDFXVersion") {
		t.Errorf("fake XMP title CheckPDFX(PDFX4) = %+v, want missing GTS_PDFXVersion", issues)
	}

	// 3. PDF/X-6 multi-page OutputIntent: page 0 has OutputIntent, page 1 lacks it -> must fail!
	x6Base := New()
	x6Base.SetPDFX(PDFX6, "FOGRA51")
	x6Base.AddPage()
	x6Base.AddPage()
	rx6Base := NewReaderOrFail(t, docBytes(t, x6Base))
	// Strip catalog OutputIntents and attach GTS_PDFX OutputIntent ONLY to page 0.
	ux6 := Update(rx6Base)
	profRef := Ref{Num: ux6.add(&rawStream{dict: Dict{"N": int64(4)}, data: BuildCMYKProfile()})}
	pageOI := Array{Dict{
		"Type":                      Name("OutputIntent"),
		"S":                         Name("GTS_PDFX"),
		"OutputConditionIdentifier": String("FOGRA51"),
		"DestOutputProfile":         profRef,
	}}
	if err := ux6.SetCatalogEntry("OutputIntents", nil); err != nil {
		t.Fatal(err)
	}
	if err := ux6.SetPageEntry(0, "OutputIntents", pageOI); err != nil {
		t.Fatal(err)
	}
	var x6OnePageBuf bytes.Buffer
	if _, err := ux6.WriteTo(&x6OnePageBuf); err != nil {
		t.Fatal(err)
	}
	rx6One := NewReaderOrFail(t, x6OnePageBuf.Bytes())
	issuesOne := rx6One.CheckPDFX(PDFX6)
	foundPage1Missing := false
	for _, iss := range issuesOne {
		if iss.Page == 1 && strings.Contains(iss.Rule, "missing GTS_PDFX OutputIntent") {
			foundPage1Missing = true
		}
	}
	if !foundPage1Missing {
		t.Errorf("PDF/X-6 missing page-1 OutputIntent not caught: %+v", issuesOne)
	}
	// Adding OutputIntent to page 1 as well must clear the OutputIntent issue.
	ux6Both := Update(rx6One)
	if err := ux6Both.SetPageEntry(1, "OutputIntents", pageOI); err != nil {
		t.Fatal(err)
	}
	var x6BothBuf bytes.Buffer
	if _, err := ux6Both.WriteTo(&x6BothBuf); err != nil {
		t.Fatal(err)
	}
	if issuesBoth := NewReaderOrFail(t, x6BothBuf.Bytes()).CheckPDFX(PDFX6); len(issuesBoth) != 0 {
		t.Errorf("PDF/X-6 with OutputIntent on every page = %+v, want 0 issues", issuesBoth)
	}

	// 4. PDF/X-1a deep violations: inverted BleedBox, array BM, Image SMask,
	// Form transparency group & sub-resources, CalRGB/Lab/ICCBased/Indexed(RGB)
	// ColorSpace resources, and DeviceRGB rg operator.
	x1Doc := New()
	x1Doc.SetPDFX(PDFX1a, "CGATS TR 001")
	p1 := x1Doc.AddPageSize(PageSize{W: 200, H: 200})
	p1.SetFillCMYK(0, 0, 0, 1)
	p1.Rect(10, 10, 20, 20, Fill)
	rx1Base := NewReaderOrFail(t, docBytes(t, x1Doc))
	ux1 := Update(rx1Base)
	smaskRef := Ref{Num: ux1.add(&rawStream{
		dict: Dict{"Type": Name("XObject"), "Subtype": Name("Image"), "Width": int64(1), "Height": int64(1), "BitsPerComponent": int64(8), "ColorSpace": Name("DeviceGray")},
		data: []byte{128},
	})}
	imgWithSMask := Ref{Num: ux1.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(1), "Height": int64(1), "BitsPerComponent": int64(8),
			"ColorSpace": Name("DeviceCMYK"), "SMask": smaskRef,
		},
		data: []byte{0, 0, 0, 255},
	})}
	formBad := Ref{Num: ux1.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Form"),
			"BBox":  Array{0.0, 0.0, 50.0, 50.0},
			"Group": Dict{"S": Name("Transparency")},
			"Resources": Dict{
				"Font": Dict{"BadF": Dict{"Type": Name("Font"), "Subtype": Name("Type1"), "BaseFont": Name("Helvetica")}},
			},
		},
		data: []byte("1 0 0 rg 0 0 10 10 re f\n"),
	})}
	iccStreamRef := Ref{Num: ux1.add(&rawStream{dict: Dict{"N": int64(3)}, data: BuildSRGBProfile()})}
	p1Num, _ := rx1Base.pageObjectNumber(0)
	p1Dict := cloneDict(ux1.pageDict(p1Num, 0))
	// Inverted BleedBox corners extending outside [0 0 200 200].
	p1Dict["BleedBox"] = Array{250.0, 250.0, -10.0, -10.0}
	p1Dict["Resources"] = Dict{
		"ExtGState": Dict{
			"GSArrBM": Dict{"BM": Array{Name("Multiply"), Name("Normal")}},
		},
		"XObject": Dict{
			"ImSM":  imgWithSMask,
			"FrmTr": formBad,
		},
		"ColorSpace": Dict{
			"CSCal": Array{Name("CalRGB"), Dict{"WhitePoint": Array{0.9505, 1.0, 1.089}}},
			"CSICC": Array{Name("ICCBased"), iccStreamRef},
			"CSIdx": Array{Name("Indexed"), Name("DeviceRGB"), int64(0), String([]byte{255, 0, 0})},
		},
	}
	ux1.set(p1Num, p1Dict)
	var badX1Buf bytes.Buffer
	if _, err := ux1.WriteTo(&badX1Buf); err != nil {
		t.Fatal(err)
	}
	x1Issues := NewReaderOrFail(t, badX1Buf.Bytes()).CheckPDFX(PDFX1a)
	for _, want := range []string{
		"BleedBox exceeds MediaBox",
		"blend mode forbidden",
		"/SMask",
		"transparency /Group",
		"unembedded font",
		"RGB forbidden in PDF/X-1a",
		"CalRGB forbidden",
		"ICCBased forbidden",
		"Indexed(DeviceRGB)",
	} {
		if !hasRule(x1Issues, want) {
			t.Errorf("CheckPDFX(PDFX1a) missing expected issue %q; got %+v", want, x1Issues)
		}
	}

	// 5. pdfxCheck authoring rejections: Image SMask, TrimBox+ArtBox, missing DParts for PDF/VT.
	imgAlpha := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	imgAlpha.SetNRGBA(0, 0, color.NRGBA{255, 0, 0, 128})
	dSM := New()
	dSM.SetPDFX(PDFX1a, "CGATS TR 001")
	if _, err := dSM.AddImage(imgAlpha); err != nil {
		t.Fatal(err)
	}
	dSM.AddPage()
	if _, err := dSM.WriteTo(&bytes.Buffer{}); err == nil {
		t.Error("pdfxCheck should reject image /SMask in PDF/X-1a")
	}

	dBoxes := New()
	dBoxes.SetPDFX(PDFX4, "FOGRA39")
	pb := dBoxes.AddPage()
	pb.SetTrimBox(Box{0, 0, 100, 100})
	pb.SetArtBox(Box{0, 0, 100, 100})
	if _, err := dBoxes.WriteTo(&bytes.Buffer{}); err == nil {
		t.Error("pdfxCheck should reject page declaring both TrimBox and ArtBox")
	}

	dVTNoDParts := New()
	dVTNoDParts.SetPDFVT(PDFVT1, "FOGRA39")
	dVTNoDParts.AddPage()
	if _, err := dVTNoDParts.WriteTo(&bytes.Buffer{}); err == nil {
		t.Error("pdfxCheck should reject SetPDFVT without SetDParts")
	}

	// 6. CheckPDFVT level mismatch.
	dVT1 := New()
	dVT1.SetPDFVT(PDFVT1, "FOGRA39")
	dVT1.AddPage()
	dVT1.SetDParts([]DPart{{StartPage: 0, EndPage: 0, Metadata: map[string]string{"ID": "1"}}})
	rVT1 := NewReaderOrFail(t, docBytes(t, dVT1))
	if issues := rVT1.CheckPDFVT(PDFVT1); len(issues) != 0 {
		t.Errorf("valid PDF/VT-1 CheckPDFVT(PDFVT1) = %+v, want 0", issues)
	}
	if issues := rVT1.CheckPDFVT(PDFVT2); !hasRule(issues, "GTS_PDFVTVersion mismatch") {
		t.Errorf("PDF/VT-1 checked against PDFVT2 = %+v, want GTS_PDFVTVersion mismatch", issues)
	}
	if issues := rVT1.CheckPDFVT(PDFVT3); !hasRule(issues, "GTS_PDFVTVersion mismatch") {
		t.Errorf("PDF/VT-1 checked against PDFVT3 = %+v, want GTS_PDFVTVersion mismatch", issues)
	}
}

// TestAuditW2_2d_Finding149_DefineCalRGBDefaults verifies that
// DefineCalRGBColorSpace emits sRGB/D65 /Gamma and /Matrix when zero values
// are passed.
func TestAuditW2_2d_Finding149_DefineCalRGBDefaults(t *testing.T) {
	doc := New()
	cs, err := doc.DefineCalRGBColorSpace([3]float64{}, [3]float64{}, [3]float64{}, [9]float64{})
	if err != nil {
		t.Fatalf("DefineCalRGBColorSpace: %v", err)
	}
	p := doc.AddPage()
	p.SetFillColorSpace(cs, 1, 0, 0)
	p.Rect(0, 0, 20, 20, Fill)

	r := NewReaderOrFail(t, docBytes(t, doc))
	res, _ := r.resolve(r.pages[0].resources).(Dict)
	csDict, _ := r.resolve(res["ColorSpace"]).(Dict)
	arr, ok := r.resolve(csDict["CCS1"]).(Array)
	if !ok || len(arr) < 2 || r.resolve(arr[0]) != Name("CalRGB") {
		t.Fatalf("expected CalRGB array, got %#v", arr)
	}
	d, ok := r.resolve(arr[1]).(Dict)
	if !ok {
		t.Fatalf("expected CalRGB dict, got %#v", arr[1])
	}
	gamma := floatArray(r, d["Gamma"])
	if len(gamma) != 3 || math.Abs(gamma[0]-2.2) > 1e-6 || math.Abs(gamma[1]-2.2) > 1e-6 || math.Abs(gamma[2]-2.2) > 1e-6 {
		t.Errorf("CalRGB /Gamma = %v, want [2.2 2.2 2.2]", gamma)
	}
	mat := floatArray(r, d["Matrix"])
	wantMat := []float64{0.4124, 0.2126, 0.0193, 0.3576, 0.7152, 0.1192, 0.1805, 0.0722, 0.9505}
	if len(mat) != 9 {
		t.Fatalf("CalRGB /Matrix = %v, want 9 floats", mat)
	}
	for i, w := range wantMat {
		if math.Abs(mat[i]-w) > 1e-3 {
			t.Errorf("CalRGB /Matrix[%d] = %v, want %v", i, mat[i], w)
		}
	}
	// Verify parsed CalRGB reproduces sRGB mid-gray and red accurately.
	cal := parseCalRGB(r, d)
	red := cal.toRGB(1, 0, 0)
	if red[0] < 0.95 || red[1] > 0.05 || red[2] > 0.05 {
		t.Errorf("default CalRGB red(1,0,0) -> %v, want ~(1,0,0)", red)
	}
	mid := cal.toRGB(0.5, 0.5, 0.5)
	if math.Abs(mid[0]-0.5) > 0.04 || math.Abs(mid[1]-0.5) > 0.04 || math.Abs(mid[2]-0.5) > 0.04 {
		t.Errorf("default CalRGB mid(0.5) -> %v, want ~(0.5,0.5,0.5)", mid)
	}
}

// TestAuditW2_2d_Finding150_WebCaptureISO32000 verifies ISO 32000-1 §14.10
// Web Capture dictionary layout in writer, incremental updater, and reader.
func TestAuditW2_2d_Finding150_WebCaptureISO32000(t *testing.T) {
	ts := time.Date(2026, 8, 10, 9, 15, 0, 0, time.UTC)

	// 1. Document.SetWebCapture must write Table 357 command dicts in /SpiderInfo /C
	// (NOT /SpiderContentSet), and /SI /AU (NOT URL strings in /O).
	doc := New()
	doc.AddPage()
	doc.SetWebCapture(WebCaptureInfo{
		Version: 1.0,
		ContentSets: []WebCaptureContentSet{{
			Subtype:      "SPS",
			ID:           "id-1",
			Title:        "Spec Page",
			ContentType:  "text/html",
			CreationTime: ts,
			URLs:         []string{"https://example.invalid/page1"},
		}},
	})
	rDoc := NewReaderOrFail(t, docBytes(t, doc))
	sp, ok := rDoc.resolve(rDoc.Catalog()["SpiderInfo"]).(Dict)
	if !ok {
		t.Fatal("missing /SpiderInfo")
	}
	cArr := arrayOf(rDoc, sp["C"])
	if len(cArr) != 1 {
		t.Fatalf("/SpiderInfo /C len = %d, want 1 command dict", len(cArr))
	}
	cmdDict, ok := rDoc.resolve(cArr[0]).(Dict)
	if !ok || rDoc.resolve(cmdDict["Type"]) == Name("SpiderContentSet") {
		t.Fatalf("/SpiderInfo /C[0] must be a Table 357 command dict, got %#v", cmdDict)
	}
	if uVal, ok := rDoc.resolve(cmdDict["URL"]).(String); !ok || string(uVal) != "https://example.invalid/page1" {
		t.Errorf("/SpiderInfo /C[0] /URL = %#v", cmdDict["URL"])
	}
	wcDoc := rDoc.WebCapture()
	if wcDoc == nil || len(wcDoc.Commands) != 1 || len(wcDoc.ContentSets) != 1 ||
		wcDoc.ContentSets[0].URLs[0] != "https://example.invalid/page1" {
		t.Errorf("Document WebCapture round-trip = %+v", wcDoc)
	}

	// 2. Updater.SetWebCapture writes pure ISO 32000-1 Catalog /Names /IDS & /URLS + /SpiderInfo.
	baseDoc := New()
	baseDoc.AddPage()
	rBase := NewReaderOrFail(t, docBytes(t, baseDoc))
	u := Update(rBase)
	if err := u.SetWebCapture(WebCaptureInfo{
		Version: 1.0,
		ContentSets: []WebCaptureContentSet{{
			Subtype:      "SPS",
			ID:           "upd-1",
			Title:        "Updated Capture",
			ContentType:  "text/html",
			CreationTime: ts,
			URLs:         []string{"https://example.invalid/updated"},
		}},
	}); err != nil {
		t.Fatalf("Updater.SetWebCapture: %v", err)
	}
	var updBuf bytes.Buffer
	if _, err := u.WriteTo(&updBuf); err != nil {
		t.Fatal(err)
	}
	rUpd := NewReaderOrFail(t, updBuf.Bytes())
	catNames, ok := rUpd.resolve(rUpd.Catalog()["Names"]).(Dict)
	if !ok || catNames["IDS"] == nil || catNames["URLS"] == nil {
		t.Fatalf("Catalog /Names missing IDS/URLS trees: %#v", catNames)
	}
	spUpd, _ := rUpd.resolve(rUpd.Catalog()["SpiderInfo"]).(Dict)
	if spUpd["IDS"] != nil || spUpd["URLS"] != nil {
		t.Errorf("Updater /SpiderInfo should not carry fallback IDS/URLS keys: %#v", spUpd)
	}
	wcUpd := rUpd.WebCapture()
	if wcUpd == nil || len(wcUpd.ContentSets) != 1 || wcUpd.ContentSets[0].ID != "upd-1" ||
		len(wcUpd.ContentSets[0].URLs) != 1 || wcUpd.ContentSets[0].URLs[0] != "https://example.invalid/updated" {
		t.Errorf("Updater WebCapture = %+v", wcUpd)
	}

	// 3. Hand-crafted conformant external PDF: /Names /IDS & /URLS, /O [pageRef],
	// Table 361 alias dict in /SI /AU, and Table 357 command dict in /SpiderInfo /C.
	rExtBase := NewReaderOrFail(t, docBytes(t, baseDoc))
	uExt := Update(rExtBase)
	pNum, _ := rExtBase.pageObjectNumber(0)
	cmdRef := Ref{Num: uExt.add(Dict{"URL": String("https://iso.invalid/start"), "L": int64(2)})}
	csRef := Ref{Num: uExt.add(Dict{
		"Type": Name("SpiderContentSet"),
		"S":    Name("SPS"),
		"ID":   String("deadbeef"),
		"T":    String("ISO Conformant"),
		"CT":   String("text/html"),
		"O":    Array{Ref{Num: pNum}}, // Page indirect reference per Table 356
		"SI": Dict{
			"AU": Dict{
				"U": String("https://iso.invalid/final"),
				"C": Array{String("https://iso.invalid/start")},
			},
			"C": cmdRef,
		},
	})}
	idsTreeRef := Ref{Num: uExt.add(Dict{"Names": Array{String("deadbeef"), csRef}})}
	urlsTreeRef := Ref{Num: uExt.add(Dict{"Names": Array{String("https://iso.invalid/final"), csRef}})}
	if err := uExt.SetCatalogEntry("SpiderInfo", Ref{Num: uExt.add(Dict{"V": 1.0, "C": Array{cmdRef}})}); err != nil {
		t.Fatal(err)
	}
	if err := uExt.SetCatalogEntry("Names", Dict{"IDS": idsTreeRef, "URLS": urlsTreeRef}); err != nil {
		t.Fatal(err)
	}
	var extBuf bytes.Buffer
	if _, err := uExt.WriteTo(&extBuf); err != nil {
		t.Fatal(err)
	}
	rExt := NewReaderOrFail(t, extBuf.Bytes())
	wcExt := rExt.WebCapture()
	if wcExt == nil || wcExt.Version != 1.0 {
		t.Fatalf("external WebCapture = %+v", wcExt)
	}
	if len(wcExt.Commands) != 1 || wcExt.Commands[0].URL != "https://iso.invalid/start" || wcExt.Commands[0].Levels != 2 {
		t.Errorf("external Commands = %+v", wcExt.Commands)
	}
	if len(wcExt.ContentSets) != 1 {
		t.Fatalf("external ContentSets len = %d, want 1 (deduplicated across IDS & URLS, no bogus command set): %+v",
			len(wcExt.ContentSets), wcExt.ContentSets)
	}
	cs := wcExt.ContentSets[0]
	if cs.Subtype != "SPS" || cs.ID != "deadbeef" || cs.Title != "ISO Conformant" ||
		len(cs.URLs) != 2 || cs.URLs[0] != "https://iso.invalid/final" || cs.URLs[1] != "https://iso.invalid/start" {
		t.Errorf("external ContentSet[0] = %+v", cs)
	}
}

// TestAuditW2_2d_Finding151_TrapNetAndSeparationInfo verifies ISO 32000-1
// Tables 365 & 366 conformance for TrapNet annotations and SeparationInfo.
func TestAuditW2_2d_Finding151_TrapNetAndSeparationInfo(t *testing.T) {
	ts := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)

	doc := New()
	p0 := doc.AddPage()
	// Mode A: LastModified only (no AnnotStates/Version).
	p0.AddTrapNetwork(TrapNetwork{
		LastModified: ts,
		FontFauxing:  []string{"Helvetica"},
	})
	// Mode B: AnnotStates (paired with Version; mutually exclusive with LastModified), Draw == nil.
	p0.AddTrapNetwork(TrapNetwork{
		LastModified: ts,
		AnnotStates:  []string{"On", "Off"},
		FontFauxing:  []string{"Courier"},
	})

	r := NewReaderOrFail(t, docBytes(t, doc))
	annots, _ := r.resolve(r.pages[0].dict["Annots"]).(Array)
	if len(annots) != 2 {
		t.Fatalf("expected 2 TrapNet annots, got %d", len(annots))
	}

	// Inspect raw TrapNet #0 (LastModified mode).
	d0, _ := r.resolve(annots[0]).(Dict)
	if d0["LastModified"] == nil {
		t.Error("TrapNet #0 missing /LastModified")
	}
	if d0["Version"] != nil || d0["AnnotStates"] != nil {
		t.Errorf("TrapNet #0 must not emit /Version or /AnnotStates alongside /LastModified: %#v", d0)
	}
	if ap0, ok := r.resolve(d0["AP"]).(Dict); !ok || r.resolve(ap0["N"]) == nil {
		t.Errorf("TrapNet #0 missing required /AP /N stream when Draw==nil: %#v", d0["AP"])
	}
	ff0 := arrayOf(r, d0["FontFauxing"])
	if len(ff0) != 1 {
		t.Fatalf("TrapNet #0 /FontFauxing len=%d, want 1", len(ff0))
	}
	if _, isRef := ff0[0].(Ref); !isRef {
		t.Errorf("TrapNet #0 /FontFauxing[0] should be an indirect Font ref, got %T", ff0[0])
	}
	if fDict, ok := r.resolve(ff0[0]).(Dict); !ok || r.resolve(fDict["Type"]) != Name("Font") || r.resolve(fDict["BaseFont"]) != Name("Helvetica") {
		t.Errorf("TrapNet #0 /FontFauxing[0] resolved to %#v, want Font dict with BaseFont=/Helvetica", fDict)
	}

	// Inspect raw TrapNet #1 (Version + AnnotStates mode).
	d1, _ := r.resolve(annots[1]).(Dict)
	if d1["LastModified"] != nil {
		t.Errorf("TrapNet #1 violated Table 366 mutual exclusion: emitted /LastModified alongside /AnnotStates: %#v", d1)
	}
	if d1["Version"] == nil || d1["AnnotStates"] == nil {
		t.Errorf("TrapNet #1 must emit both /Version and /AnnotStates: %#v", d1)
	}
	if ap1, ok := r.resolve(d1["AP"]).(Dict); !ok || r.resolve(ap1["N"]) == nil {
		t.Errorf("TrapNet #1 missing required /AP /N stream when Draw==nil: %#v", d1["AP"])
	}

	traps, err := r.PageTrapNetworks(0)
	if err != nil || len(traps) != 2 {
		t.Fatalf("PageTrapNetworks = %+v, err=%v", traps, err)
	}
	if !traps[0].LastModified.Equal(ts) || len(traps[0].FontFauxing) != 1 || traps[0].FontFauxing[0] != "Helvetica" {
		t.Errorf("traps[0] = %+v", traps[0])
	}
	if !traps[1].LastModified.Equal(ts) || len(traps[1].AnnotStates) != 2 || traps[1].FontFauxing[0] != "Courier" {
		t.Errorf("traps[1] = %+v", traps[1])
	}

	// PageSeparationInfo parsing of Array /ColorSpace (Separation and DeviceN) per Table 365.
	u := Update(r)
	pNum, _ := r.pageObjectNumber(0)
	if err := u.SetPageEntry(0, "SeparationInfo", Dict{
		"Pages":          Array{Ref{Num: pNum}},
		"DeviceColorant": Name("PANTONE 185 C"),
		"ColorSpace": Array{
			Name("Separation"),
			Name("PANTONE 185 C"),
			Name("DeviceCMYK"),
			Dict{"FunctionType": int64(2), "Domain": Array{0.0, 1.0}, "C0": Array{0.0, 0.0, 0.0, 0.0}, "C1": Array{0.0, 1.0, 0.8, 0.0}, "N": 1.0},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var sepBuf bytes.Buffer
	if _, err := u.WriteTo(&sepBuf); err != nil {
		t.Fatal(err)
	}
	rSep := NewReaderOrFail(t, sepBuf.Bytes())
	si, err := rSep.PageSeparationInfo(0)
	if err != nil || si == nil {
		t.Fatalf("PageSeparationInfo = %+v, err=%v", si, err)
	}
	if si.DeviceColorant != "PANTONE 185 C" || si.ColorSpace != "DeviceCMYK" || len(si.Pages) != 1 {
		t.Errorf("PageSeparationInfo(Array Separation) = %+v", si)
	}
}

// TestAuditW2_2d_Finding152_BuildCMYKProfileRequiredTags verifies all 11
// required ICC v2.1 'prtr' output profile tags per ICC.1:2001-04 Table 13.
func TestAuditW2_2d_Finding152_BuildCMYKProfileRequiredTags(t *testing.T) {
	raw := BuildCMYKProfile()
	if len(raw) < 132 || string(raw[12:16]) != "prtr" || string(raw[16:20]) != "CMYK" || string(raw[20:24]) != "XYZ " {
		t.Fatalf("invalid CMYK ICC header")
	}
	tagCount := binary.BigEndian.Uint32(raw[128:132])
	type loc struct{ off, size uint32 }
	tags := make(map[string]loc, tagCount)
	for i := uint32(0); i < tagCount; i++ {
		o := 132 + int(i)*12
		sig := string(raw[o : o+4])
		tOff := binary.BigEndian.Uint32(raw[o+4 : o+8])
		tSize := binary.BigEndian.Uint32(raw[o+8 : o+12])
		if uint64(tOff)+uint64(tSize) > uint64(len(raw)) {
			t.Fatalf("tag %q out of bounds: off=%d size=%d len=%d", sig, tOff, tSize, len(raw))
		}
		tags[sig] = loc{tOff, tSize}
	}
	required := []string{"desc", "cprt", "wtpt", "bkpt", "A2B0", "A2B1", "A2B2", "B2A0", "B2A1", "B2A2", "gamt"}
	for _, sig := range required {
		if _, ok := tags[sig]; !ok {
			t.Errorf("BuildCMYKProfile() missing required ICC v2 'prtr' tag %q", sig)
		}
	}
	if tags["A2B1"] != tags["A2B0"] || tags["A2B2"] != tags["A2B0"] {
		t.Errorf("expected A2B1/A2B2 to share A2B0 tag data: A2B0=%+v A2B1=%+v A2B2=%+v", tags["A2B0"], tags["A2B1"], tags["A2B2"])
	}
	if tags["B2A1"] != tags["B2A0"] || tags["B2A2"] != tags["B2A0"] {
		t.Errorf("expected B2A1/B2A2 to share B2A0 tag data: B2A0=%+v B2A1=%+v B2A2=%+v", tags["B2A0"], tags["B2A1"], tags["B2A2"])
	}
	gLoc := tags["gamt"]
	gRaw := raw[gLoc.off : gLoc.off+gLoc.size]
	if len(gRaw) < 48 || string(gRaw[0:4]) != "mft1" || gRaw[8] != 3 || gRaw[9] != 1 {
		t.Errorf("gamt tag invalid: sig=%q inCh=%d outCh=%d len=%d", string(gRaw[0:4]), gRaw[8], gRaw[9], len(gRaw))
	}
	grid := int(gRaw[10])
	wantLen := 48 + 3*256 + grid*grid*grid + 256
	if len(gRaw) != wantLen {
		t.Errorf("gamt tag length = %d, want %d", len(gRaw), wantLen)
	}
}

// TestAuditW2_2d_Finding153_MFTMatrixForXYZInput verifies that mft1/mft2 3x3
// matrices are applied before input tables for XYZ input profiles (and ignored
// for non-XYZ input profiles per ICC.1:2001-04 §6.5.7-6.5.8).
func TestAuditW2_2d_Finding153_MFTMatrixForXYZInput(t *testing.T) {
	// Build a 3-in 3-out mft1 LUT with an X<->Z swapping 3x3 matrix and identity
	// input tables, CLUT, and output tables.
	buildSwapMFT1 := func() []byte {
		var buf bytes.Buffer
		buf.WriteString("mft1")
		buf.Write([]byte{0, 0, 0, 0, 3, 3, 2, 0}) // inCh=3, outCh=3, grid=2
		swapMat := [9]float64{
			0, 0, 1,
			0, 1, 0,
			1, 0, 0,
		}
		for _, v := range swapMat {
			var b [4]byte
			putS15Fixed16(b[:], v)
			buf.Write(b[:])
		}
		for c := 0; c < 3; c++ {
			for i := 0; i < 256; i++ {
				buf.WriteByte(byte(i))
			}
		}
		// Identity 2^3 CLUT: (x, y, z) -> (x*255, y*255, z*255)
		for x := 0; x < 2; x++ {
			for y := 0; y < 2; y++ {
				for z := 0; z < 2; z++ {
					buf.Write([]byte{byte(x * 255), byte(y * 255), byte(z * 255)})
				}
			}
		}
		for c := 0; c < 3; c++ {
			for i := 0; i < 256; i++ {
				buf.WriteByte(byte(i))
			}
		}
		return buf.Bytes()
	}

	mft := buildSwapMFT1()
	xyzProf, err := parseICCProfile(makeICCProfile(2, "XYZ ", "XYZ ", map[string][]byte{"A2B0": mft}))
	if err != nil {
		t.Fatalf("parseICCProfile(XYZ mft1): %v", err)
	}
	if !xyzProf.a2b0.hasMatrix {
		t.Fatal("expected XYZ input mft1 LUT to enable hasMatrix")
	}
	outXYZ := xyzProf.a2b0.eval([]float64{1, 0, 0})
	if outXYZ[0] > 0.01 || outXYZ[1] > 0.01 || outXYZ[2] < 0.99 {
		t.Errorf("XYZ mft1 matrix swap eval([1,0,0]) = %v, want [0,0,1]", outXYZ)
	}

	// Non-XYZ deviceSpace ("RGB ") must ignore the mft1 matrix per ICC.1 §6.5.7.
	rgbProf, err := parseICCProfile(makeICCProfile(2, "RGB ", "XYZ ", map[string][]byte{"A2B0": mft}))
	if err != nil {
		t.Fatalf("parseICCProfile(RGB mft1): %v", err)
	}
	if rgbProf.a2b0.hasMatrix {
		t.Error("expected RGB input mft1 LUT to ignore matrix (hasMatrix=false)")
	}
	outRGB := rgbProf.a2b0.eval([]float64{1, 0, 0})
	if outRGB[0] < 0.99 || outRGB[1] > 0.01 || outRGB[2] > 0.01 {
		t.Errorf("RGB mft1 eval([1,0,0]) = %v, want [1,0,0]", outRGB)
	}
}

// TestAuditW2_2d_Finding154_CrossDocumentHandles verifies cross-document
// CustomColorSpace and Image handle validation.
func TestAuditW2_2d_Finding154_CrossDocumentHandles(t *testing.T) {
	doc1 := New()
	doc2 := New()

	// 1. Cross-document CustomColorSpace must NOT emit dangling /CCS operators.
	cs2, err := doc2.DefineCalRGBColorSpace([3]float64{}, [3]float64{}, [3]float64{}, [9]float64{})
	if err != nil {
		t.Fatal(err)
	}
	p1 := doc1.AddPage()
	p1.SetFillColorSpace(cs2, 0.5, 0.5, 0.5)
	p1.SetStrokeColorSpace(cs2, 0.5, 0.5, 0.5)
	if strings.Contains(p1.buf.String(), "/CCS") {
		t.Errorf("cross-document CustomColorSpace emitted dangling operator: %q", p1.buf.String())
	}

	// 2. Cross-document Image rejected in SetImageOPI when index/dimensions do not match.
	mSmall := image.NewRGBA(image.Rect(0, 0, 4, 4))
	mBig := image.NewRGBA(image.Rect(0, 0, 8, 8))
	_, err = doc1.AddImage(mSmall)
	if err != nil {
		t.Fatal(err)
	}
	img2, err := doc2.AddImage(mBig)
	if err != nil {
		t.Fatal(err)
	}
	if err := doc1.SetImageOPI(img2, OPIDict{File: "foreign.tif"}); err == nil {
		t.Error("SetImageOPI accepted foreign image with mismatched dimensions")
	}
	if doc1.images[0].opi != nil {
		t.Error("doc1 image OPI was corrupted by rejected foreign image")
	}
}

// TestAuditW2_2d_Finding156_FunctionRecursionAndDAG verifies cycle detection,
// recursion depth limits, nested Array rejection, and DAG visit budgets in
// loadFunction and loadStitching.
func TestAuditW2_2d_Finding156_FunctionRecursionAndDAG(t *testing.T) {
	doc := New()
	doc.AddPage()
	r0 := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r0)

	// 1. Self-referencing Type 3 stitching function.
	selfStitch := u.add(Dict{"FunctionType": int64(3)})
	u.set(selfStitch, Dict{
		"FunctionType": int64(3),
		"Domain":       Array{0.0, 1.0},
		"Functions":    Array{Ref{Num: selfStitch}},
		"Bounds":       Array{},
		"Encode":       Array{0.0, 1.0},
	})

	// 2. Mutual 2-cycle stitching function.
	cycA := u.add(Dict{"FunctionType": int64(3)})
	cycB := u.add(Dict{"FunctionType": int64(3)})
	u.set(cycA, Dict{
		"FunctionType": int64(3), "Domain": Array{0.0, 1.0},
		"Functions": Array{Ref{Num: cycB}}, "Bounds": Array{}, "Encode": Array{0.0, 1.0},
	})
	u.set(cycB, Dict{
		"FunctionType": int64(3), "Domain": Array{0.0, 1.0},
		"Functions": Array{Ref{Num: cycA}}, "Bounds": Array{}, "Encode": Array{0.0, 1.0},
	})

	// 3. Self-referencing function Array.
	selfArr := u.add(Array{})
	u.set(selfArr, Array{Ref{Num: selfArr}})

	// 4. 26-level binary stitching DAG (2^26 = 67M logical paths).
	leaf := Ref{Num: u.add(Dict{
		"FunctionType": int64(2),
		"Domain":       Array{0.0, 1.0},
		"C0":           Array{0.0},
		"C1":           Array{1.0},
		"N":            1.0,
	})}
	dagCur := leaf
	for i := 0; i < 26; i++ {
		dagCur = Ref{Num: u.add(Dict{
			"FunctionType": int64(3),
			"Domain":       Array{0.0, 1.0},
			"Functions":    Array{dagCur, dagCur},
			"Bounds":       Array{0.5},
			"Encode":       Array{0.0, 1.0, 0.0, 1.0},
		})}
	}

	// 5. Legal shallow stitching DAG sharing leaf twice.
	legalStitch := Ref{Num: u.add(Dict{
		"FunctionType": int64(3),
		"Domain":       Array{0.0, 1.0},
		"Functions":    Array{leaf, leaf},
		"Bounds":       Array{0.5},
		"Encode":       Array{0.0, 1.0, 0.0, 1.0},
	})}

	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, out.Bytes())

	if fn := loadFunction(r, Ref{Num: selfStitch}); fn != nil {
		t.Errorf("self-referencing stitching loaded: %v", fn)
	}
	if fn := loadFunction(r, Ref{Num: cycA}); fn != nil {
		t.Errorf("mutual-cycle stitching loaded: %v", fn)
	}
	if fn := loadFunction(r, Ref{Num: selfArr}); fn != nil {
		t.Errorf("self-referencing function array loaded: %v", fn)
	}
	if fn := loadFunction(r, Array{Array{leaf}}); fn != nil {
		t.Errorf("nested function array loaded: %v", fn)
	}
	if fn := loadFunction(r, dagCur); fn != nil {
		t.Errorf("26-level binary DAG exceeding depth limit loaded: %v", fn)
	}
	fnOK := loadFunction(r, legalStitch)
	if fnOK == nil {
		t.Fatal("legal shallow stitching DAG failed to load")
	}
	if got := fnOK.eval(0.25); len(got) != 1 || math.Abs(got[0]-0.5) > 1e-6 {
		t.Errorf("legalStitch.eval(0.25) = %v, want [0.5]", got)
	}
}

// TestAuditW2_2d_Finding158_CalcProgramLimitsAndInPlaceRoll verifies Type 4
// calculator program size/token caps, zero-alloc in-place roll, stack pooling,
// and per-eval/cumulative work budgets.
func TestAuditW2_2d_Finding158_CalcProgramLimitsAndInPlaceRoll(t *testing.T) {
	// 1. Oversized program (> 64 KiB and > 4096 tokens) rejected at compile time.
	var big bytes.Buffer
	big.WriteString("{ ")
	for i := 0; i < 5000; i++ {
		big.WriteString("0 ")
	}
	big.WriteString("}")
	if _, ok := compileCalculator(big.Bytes()); ok {
		t.Error("expected 5000-token calculator program to be rejected")
	}
	hugeComment := append([]byte("{ "), bytes.Repeat([]byte(" "), calcMaxProgramBytes)...)
	hugeComment = append(hugeComment, []byte("0 }")...)
	if _, ok := compileCalculator(hugeComment); ok {
		t.Error("expected >64 KiB calculator program to be rejected")
	}

	// 2. In-place roll correctness across edge shifts and zero heap allocs.
	rollCases := []struct {
		prog string
		in   []float64
		want []float64
	}{
		{"{ 5 2 roll }", []float64{1, 2, 3, 4, 5}, []float64{4, 5, 1, 2, 3}},
		{"{ 5 -2 roll }", []float64{1, 2, 3, 4, 5}, []float64{3, 4, 5, 1, 2}},
		{"{ 5 0 roll }", []float64{1, 2, 3, 4, 5}, []float64{1, 2, 3, 4, 5}},
		{"{ 5 7 roll }", []float64{1, 2, 3, 4, 5}, []float64{4, 5, 1, 2, 3}},
		{"{ 5 -7 roll }", []float64{1, 2, 3, 4, 5}, []float64{3, 4, 5, 1, 2}},
		{"{ 0 3 roll }", []float64{1, 2}, []float64{1, 2}},
	}
	for _, tc := range rollCases {
		f := calcFunction(t, tc.prog, len(tc.in), len(tc.want))
		got := f.evalN(tc.in)
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Errorf("%s on %v = %v, want %v", tc.prog, tc.in, got, tc.want)
				break
			}
		}
	}
	// Verify apply("roll") allocates 0 bytes on a 500-element stack.
	m := &calcMachine{stack: make([]calcValue, 502)}
	for i := 0; i < 500; i++ {
		m.stack[i] = calcValue{float64(i), calcInt}
	}
	allocs := testing.AllocsPerRun(50, func() {
		m.work = 0
		m.stack = m.stack[:500]
		m.stack = append(m.stack, calcValue{500, calcInt}, calcValue{7, calcInt})
		if !m.apply("roll") {
			t.Fatal("roll failed")
		}
	})
	if allocs != 0 {
		t.Errorf("in-place roll allocated %.1f times/op, want 0", allocs)
	}

	// 3. Crafted roll DoS program (1000 zeros + 200x "1000 1 roll") hits per-eval
	// work budget cleanly and returns range-bottom fallback without huge allocs.
	var dos bytes.Buffer
	dos.WriteString("{ pop ")
	for i := 0; i < 1000; i++ {
		dos.WriteString("0 ")
	}
	for i := 0; i < 200; i++ {
		dos.WriteString("1000 1 roll ")
	}
	dos.WriteString("}")
	steps, ok := compileCalculator(dos.Bytes())
	if !ok {
		t.Fatal("expected ~1600-token test program to compile so runtime work budget is exercised")
	}
	fDoS := &calculator{prog: steps, domain: []float64{0, 1}, rng: []float64{0.25, 1.0}}
	got := fDoS.eval(0.5)
	if len(got) != 1 || got[0] != 0.25 {
		t.Errorf("roll DoS program returned %v, want fallback [0.25]", got)
	}
	// Cumulative work budget stops repeated heavy evaluations.
	fDoS.totalWork.Store(calcMaxTotalWork)
	if got2 := fDoS.eval(0.5); len(got2) != 1 || got2[0] != 0.25 {
		t.Errorf("exhausted totalWork returned %v, want fallback [0.25]", got2)
	}
}

// TestAuditW2_2d_Finding159_SampledPreAllocAndBPS verifies BitsPerSample
// Table 40 validation and stream length checking BEFORE allocating f.samples.
func TestAuditW2_2d_Finding159_SampledPreAllocAndBPS(t *testing.T) {
	r := onePageReader(t)

	// 1. 0-byte stream declaring /Size [4096 4096] /BitsPerSample 1 must NOT allocate 128 MiB.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	stmHuge := &rawStream{
		dict: Dict{
			"FunctionType":  int64(0),
			"Domain":        Array{0.0, 1.0, 0.0, 1.0},
			"Range":         Array{0.0, 1.0},
			"Size":          Array{int64(4096), int64(4096)},
			"BitsPerSample": int64(1),
		},
		data: nil,
	}
	if fn := loadFunctionDict(r, stmHuge.dict, stmHuge); fn != nil {
		t.Fatal("0-byte /Size [4096 4096] sampled function should return nil")
	}
	// Truncated stream within sample cap (/Size [512 512] = 262,144 samples = 2 MiB) must also not pre-allocate.
	stmTrunc := &rawStream{
		dict: Dict{
			"FunctionType":  int64(0),
			"Domain":        Array{0.0, 1.0, 0.0, 1.0},
			"Range":         Array{0.0, 1.0},
			"Size":          Array{int64(512), int64(512)},
			"BitsPerSample": int64(8),
		},
		data: []byte{1, 2, 3},
	}
	if fn := loadFunctionDict(r, stmTrunc.dict, stmTrunc); fn != nil {
		t.Fatal("truncated /Size [512 512] sampled function should return nil")
	}
	runtime.ReadMemStats(&after)
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 512*1024 {
		t.Errorf("rejected sampled functions allocated %d bytes, want < 512 KiB", delta)
	}

	// 2. Invalid BitsPerSample values rejected.
	for _, bps := range []int64{-1, 0, 3, 5, 7, 15, 33, 64, 100} {
		stm := &rawStream{
			dict: Dict{
				"FunctionType":  int64(0),
				"Domain":        Array{0.0, 1.0},
				"Range":         Array{0.0, 1.0},
				"Size":          Array{int64(2)},
				"BitsPerSample": bps,
			},
			data: make([]byte, 32),
		}
		if fn := loadFunctionDict(r, stm.dict, stm); fn != nil {
			t.Errorf("invalid BitsPerSample=%d loaded", bps)
		}
	}

	// 3. All valid ISO 32000-1 Table 40 BitsPerSample values load and evaluate.
	for _, bps := range []int{1, 2, 4, 8, 12, 16, 24, 32} {
		nBytes := (2*bps + 7) / 8
		data := make([]byte, nBytes)
		// First sample = 0, second sample = all 1s.
		for bit := bps; bit < 2*bps; bit++ {
			data[bit/8] |= 1 << uint(7-(bit%8))
		}
		stm := &rawStream{
			dict: Dict{
				"FunctionType":  int64(0),
				"Domain":        Array{0.0, 1.0},
				"Range":         Array{0.0, 1.0},
				"Size":          Array{int64(2)},
				"BitsPerSample": int64(bps),
			},
			data: data,
		}
		fn := loadFunctionDict(r, stm.dict, stm)
		if fn == nil {
			t.Fatalf("valid BitsPerSample=%d failed to load", bps)
		}
		if g0, g1 := fn.eval(0)[0], fn.eval(1)[0]; math.Abs(g0) > 1e-6 || math.Abs(g1-1) > 1e-6 {
			t.Errorf("bps=%d eval(0)=%v eval(1)=%v, want 0, 1", bps, g0, g1)
		}
	}
}

// TestAuditW2_2d_Finding160_SampledEncodeDomainOverflow verifies that extreme
// Encode/Domain/Decode floats (e.g. [1e308 -1e308]) never panic on amd64 or
// leak NaN on arm64.
func TestAuditW2_2d_Finding160_SampledEncodeDomainOverflow(t *testing.T) {
	r := onePageReader(t)

	for _, order := range []int64{1, 3} {
		stm := &rawStream{
			dict: Dict{
				"FunctionType":  int64(0),
				"Domain":        Array{-1e308, 1e308},
				"Range":         Array{0.0, 1.0},
				"Size":          Array{int64(4)},
				"BitsPerSample": int64(8),
				"Order":         order,
				"Encode":        Array{1e308, -1e308},
				"Decode":        Array{1e308, -1e308},
			},
			data: []byte{0, 85, 170, 255},
		}
		fn := loadFunctionDict(r, stm.dict, stm)
		if fn == nil {
			t.Fatalf("order=%d sampled function failed to load", order)
		}
		for _, x := range []float64{-1e308, 0, 0.5, 1e308, math.NaN(), math.Inf(-1), math.Inf(1)} {
			out := fn.eval(x)
			if len(out) != 1 || math.IsNaN(out[0]) || math.IsInf(out[0], 0) || out[0] < 0 || out[0] > 1 {
				t.Errorf("order=%d eval(%v) = %v, want finite in [0,1]", order, x, out)
			}
		}
	}

	// Also verify raw PDF with 309-digit decimal literals for 1e308/-1e308 in /Encode.
	bigPos := "1" + strings.Repeat("0", 308)
	bigNeg := "-1" + strings.Repeat("0", 308)
	rawPDF := fmt.Sprintf("%%PDF-1.4\n"+
		"1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n"+
		"2 0 obj << /Type /Pages /Kids [3 0 R] /Count 1 >> endobj\n"+
		"3 0 obj << /Type /Page /Parent 2 0 R /MediaBox [0 0 10 10] >> endobj\n"+
		"4 0 obj << /FunctionType 0 /Domain [0 1] /Range [0 1] /Size [2] /BitsPerSample 8 /Encode [%s %s] /Length 2 >>\n"+
		"stream\n\x00\xff\nendstream\nendobj\n", bigPos, bigNeg)
	rRaw, err := NewReader([]byte(rawPDF))
	if err != nil {
		t.Fatalf("NewReader(rawPDF): %v", err)
	}
	fn := loadFunction(rRaw, Ref{Num: 4})
	if fn == nil {
		t.Fatal("loadFunction(rawPDF ref 4) returned nil")
	}
	for _, x := range []float64{0, 0.5, 1, math.NaN()} {
		out := fn.eval(x)
		if len(out) != 1 || math.IsNaN(out[0]) || math.IsInf(out[0], 0) || out[0] < 0 || out[0] > 1 {
			t.Errorf("rawPDF eval(%v) = %v, want finite in [0,1]", x, out)
		}
	}
}

// TestAuditW2_2d_Finding165_CalcPartialMutationOnFailure verifies that
// calculator.evalN returns pure range-bottom fallback values when any later
// output on the stack is boolean or NaN, without leaking earlier stack values.
func TestAuditW2_2d_Finding165_CalcPartialMutationOnFailure(t *testing.T) {
	// First output is 0.9 (valid number), second output is true (boolean).
	steps, ok := compileCalculator([]byte("{ pop 0.9 true }"))
	if !ok {
		t.Fatal("failed to compile")
	}
	f := &calculator{
		prog:   steps,
		domain: []float64{0, 1},
		rng:    []float64{0.2, 1.0, 0.3, 1.0},
	}
	got := f.eval(0.5)
	if len(got) != 2 || got[0] != 0.2 || got[1] != 0.3 {
		t.Errorf("eval with trailing bool = %v, want pure fallback [0.2 0.3]", got)
	}

	// Three outputs: first two valid numbers, third is false.
	steps3, ok := compileCalculator([]byte("{ pop 0.8 0.7 false }"))
	if !ok {
		t.Fatal("failed to compile")
	}
	f3 := &calculator{
		prog:   steps3,
		domain: []float64{0, 1},
		rng:    []float64{0.1, 1.0, 0.2, 1.0, 0.3, 1.0},
	}
	got3 := f3.eval(0.5)
	if len(got3) != 3 || got3[0] != 0.1 || got3[1] != 0.2 || got3[2] != 0.3 {
		t.Errorf("eval with 3rd output bool = %v, want pure fallback [0.1 0.2 0.3]", got3)
	}

	// Manually crafted NaN in compiled step value as 2nd output.
	fNaN := &calculator{
		prog: []calcStep{
			{op: "pop"},
			{val: calcValue{v: 0.95, kind: calcReal}},
			{val: calcValue{v: math.NaN(), kind: calcReal}},
		},
		domain: []float64{0, 1},
		rng:    []float64{0.15, 1.0, 0.25, 1.0},
	}
	gotNaN := fNaN.eval(0.5)
	if len(gotNaN) != 2 || gotNaN[0] != 0.15 || gotNaN[1] != 0.25 {
		t.Errorf("eval with trailing NaN = %v, want pure fallback [0.15 0.25]", gotNaN)
	}
}
