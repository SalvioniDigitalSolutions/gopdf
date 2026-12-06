package gopdf

import (
	"bytes"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestShadingBackgroundAndBBoxAgainstPoppler(t *testing.T) {
	// 120x100 page: shading has /BBox [20 20 100 80], /Background [0 0 1] (blue),
	// axial gradient from red (x=40) to green (x=80) with /Extend [false false].
	// - Outside BBox (x=10, x=110): untouched white (255,255,255)
	// - Inside BBox but outside Coords (x=30, x=90): blue /Background (0,0,255)
	// - Inside Coords (x=45..75): red->green gradient!
	doc := New()
	doc.AddPageSize(PageSize{W: 120, H: 100})
	var base bytes.Buffer
	if _, err := doc.WriteTo(&base); err != nil {
		t.Fatal(err)
	}
	r0 := NewReaderOrFail(t, base.Bytes())
	u := Update(r0)

	shFunc := Dict{
		"FunctionType": int64(2),
		"Domain":       Array{0.0, 1.0},
		"C0":           Array{1.0, 0.0, 0.0},
		"C1":           Array{0.0, 1.0, 0.0},
		"N":            1.0,
	}
	shading := Dict{
		"ShadingType": int64(2),
		"ColorSpace":  Name("DeviceRGB"),
		"Coords":      Array{40.0, 50.0, 80.0, 50.0},
		"BBox":        Array{20.0, 20.0, 100.0, 80.0},
		"Background":  Array{0.0, 0.0, 1.0},
		"Function":    shFunc,
		"Extend":      Array{false, false},
	}
	contentRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte("/Pattern cs /Pat1 scn 0 0 120 100 re f\n")})}
	pageNum, _ := r0.pageObjectNumber(0)
	pageDict := cloneDict(u.pageDict(pageNum, 0))
	pageDict["Contents"] = contentRef
	pageDict["Resources"] = Dict{
		"Pattern": Dict{
			"Pat1": Dict{
				"Type":        Name("Pattern"),
				"PatternType": int64(2),
				"Shading":     shading,
			},
		},
	}
	u.set(pageNum, pageDict)

	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, out.Bytes())
	got, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	px := func(x, y int) (uint8, uint8, uint8) {
		rr, gg, bb, _ := got.At(x, y).RGBA()
		return uint8(rr >> 8), uint8(gg >> 8), uint8(bb >> 8)
	}
	// Outside BBox -> untouched white.
	rOut, gOut, bOut := px(10, 50)
	if rOut < 245 || gOut < 245 || bOut < 245 {
		t.Errorf("outside BBox pixel = (%d,%d,%d), want white (255,255,255)", rOut, gOut, bOut)
	}
	// Inside BBox but outside non-extended gradient -> Blue background.
	rBg, gBg, bBg := px(30, 50)
	if rBg > 10 || gBg > 10 || bBg < 245 {
		t.Errorf("inside BBox /Background pixel = (%d,%d,%d), want blue (0,0,255)", rBg, gBg, bBg)
	}
	// Inside Coords left edge (x=45, y=50) -> strongly red.
	rIn, _, bIn := px(45, 50)
	if rIn < 180 || bIn > 15 {
		t.Errorf("inside Coords left pixel = (%d,_,%d), want reddish", rIn, bIn)
	}
	// Inside Coords right edge (x=75, y=50) -> strongly green.
	_, gR, bR := px(75, 50)
	if gR < 180 || bR > 15 {
		t.Errorf("inside Coords right pixel = (_,%d,%d), want greenish", gR, bR)
	}

	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		tmp := t.TempDir()
		pdfPath := filepath.Join(tmp, "sh.pdf")
		if err := os.WriteFile(pdfPath, out.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		prefix := filepath.Join(tmp, "out")
		if cmdOut, err := exec.Command(pdftoppm, "-png", "-r", "72", "-singlefile", pdfPath, prefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm: %v (%s)", err, cmdOut)
		}
		f, err := os.Open(prefix + ".png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		ref, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, pt := range [][2]int{{10, 50}, {30, 50}, {45, 50}, {60, 50}, {75, 50}, {90, 50}, {110, 50}} {
			gr, gg, gb := px(pt[0], pt[1])
			rr, rg, rb, _ := ref.At(pt[0], pt[1]).RGBA()
			if math.Abs(float64(gr)-float64(rr>>8)) > 10 ||
				math.Abs(float64(gg)-float64(rg>>8)) > 10 ||
				math.Abs(float64(gb)-float64(rb>>8)) > 10 {
				t.Errorf("shading at %v mismatch vs Poppler: gopdf=(%d,%d,%d) poppler=(%d,%d,%d)",
					pt, gr, gg, gb, rr>>8, rg>>8, rb>>8)
			}
		}
	}
}

func TestSoftMaskTransferFunctionAndBC(t *testing.T) {
	// Mask group draws a white rectangle on the left half (x=0..50) and leaves right half black.
	// Soft mask /TR inverts (1 - x): so left half gets mask 0 (hidden) and right half gets mask 1 (red painted)!
	doc := New()
	doc.AddPageSize(PageSize{W: 100, H: 100})
	var base bytes.Buffer
	if _, err := doc.WriteTo(&base); err != nil {
		t.Fatal(err)
	}
	r0 := NewReaderOrFail(t, base.Bytes())
	u := Update(r0)

	maskFormRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type":    Name("XObject"),
			"Subtype": Name("Form"),
			"BBox":    Array{0.0, 0.0, 100.0, 100.0},
			"Group":   Dict{"S": Name("Transparency"), "CS": Name("DeviceGray")},
		},
		data: []byte("1 g 0 0 50 100 re f\n"),
	})}
	invertTR := Dict{
		"FunctionType": int64(2),
		"Domain":       Array{0.0, 1.0},
		"C0":           Array{1.0},
		"C1":           Array{0.0},
		"N":            1.0,
	}
	gsDict := Dict{
		"Type": Name("ExtGState"),
		"SMask": Dict{
			"Type": Name("Mask"),
			"S":    Name("Luminosity"),
			"G":    maskFormRef,
			"BC":   Array{0.0},
			"TR":   invertTR,
		},
	}
	contentRef := Ref{Num: u.add(&rawStream{
		dict: Dict{},
		data: []byte("/GS1 gs 1 0 0 rg 0 0 100 100 re f\n"),
	})}
	pageNum, _ := r0.pageObjectNumber(0)
	pageDict := cloneDict(u.pageDict(pageNum, 0))
	pageDict["Contents"] = contentRef
	pageDict["Resources"] = Dict{"ExtGState": Dict{"GS1": gsDict}}
	u.set(pageNum, pageDict)

	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, out.Bytes())
	got, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	// Left half (x=25, y=50): mask was 1, inverted by /TR -> 0 -> stays white!
	lr, lg, lb, _ := got.At(25, 50).RGBA()
	if lr>>8 < 245 || lg>>8 < 245 || lb>>8 < 245 {
		t.Errorf("left half (masked out by inverted TR) = (%d,%d,%d), want white", lr>>8, lg>>8, lb>>8)
	}
	// Right half (x=75, y=50): mask was 0, inverted by /TR -> 1 -> solid red!
	rr, rg, rb, _ := got.At(75, 50).RGBA()
	if rr>>8 < 245 || rg>>8 > 10 || rb>>8 > 10 {
		t.Errorf("right half (revealed by inverted TR) = (%d,%d,%d), want red", rr>>8, rg>>8, rb>>8)
	}
}

func TestOverprintTransferAndHalftones(t *testing.T) {
	// Test:
	// 1) Left half: CMYK Cyan backdrop + Yellow fill with /op true /OPM 1 -> Green!
	// 2) Right half: Transfer function /TR2 inverting RGB so (1,0,0) red becomes (0,1,1) cyan!
	// 3) Halftones of types 1, 5, 6, 10, 16 parsed cleanly via Reader.PageHalftones.
	doc := New()
	doc.AddPageSize(PageSize{W: 120, H: 100})
	var base bytes.Buffer
	if _, err := doc.WriteTo(&base); err != nil {
		t.Fatal(err)
	}
	r0 := NewReaderOrFail(t, base.Bytes())
	u := Update(r0)

	invFn := Dict{
		"FunctionType": int64(2),
		"Domain":       Array{0.0, 1.0},
		"C0":           Array{1.0},
		"C1":           Array{0.0},
		"N":            1.0,
	}
	ht1 := Dict{
		"Type":            Name("Halftone"),
		"HalftoneType":    int64(1),
		"HalftoneName":    String("Spot60"),
		"Frequency":       60.0,
		"Angle":           45.0,
		"SpotFunction":    Name("SimpleDot"),
		"AccurateScreens": true,
	}
	ht6Ref := Ref{Num: u.add(&rawStream{
		dict: Dict{"HalftoneType": int64(6), "Width": int64(2), "Height": int64(2)},
		data: []byte{64, 192, 128, 255},
	})}
	ht10Ref := Ref{Num: u.add(&rawStream{
		dict: Dict{"HalftoneType": int64(10), "Xsquare": int64(2), "Ysquare": int64(1)},
		data: []byte{10, 20, 30, 40, 50},
	})}
	ht16Ref := Ref{Num: u.add(&rawStream{
		dict: Dict{"HalftoneType": int64(16), "Width": int64(2), "Height": int64(2), "Width2": int64(1), "Height2": int64(1)},
		data: []byte{0, 1, 0, 2, 0, 3, 0, 4, 0, 5},
	})}
	ht5 := Dict{
		"HalftoneType": int64(5),
		"Default":      ht1,
		"Cyan":         ht6Ref,
		"Magenta":      ht10Ref,
		"Yellow":       ht16Ref,
	}

	content := "" +
		// Left (0..60): paint pure Cyan, then overprint pure Yellow with OPM=1 -> Green!
		"1 0 0 0 k 0 0 60 100 re f\n" +
		"q /GSOP gs 0 0 1 0 k 0 0 60 100 re f Q\n" +
		// Right (60..120): apply inverting /TR2 transfer function, paint red -> Cyan!
		"q /Perceptual ri /GSTR gs 1 0 0 rg 60 0 60 100 re f Q\n"
	contentRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte(content)})}

	pageNum, _ := r0.pageObjectNumber(0)
	pageDict := cloneDict(u.pageDict(pageNum, 0))
	pageDict["Contents"] = contentRef
	pageDict["Resources"] = Dict{
		"ExtGState": Dict{
			"GSOP": Dict{
				"OP":  true,
				"op":  true,
				"OPM": int64(1),
				"LC":  int64(1),
				"LJ":  int64(1),
				"ML":  4.0,
				"D":   Array{Array{2.0, 2.0}, 0.0},
				"RI":  Name("RelativeColorimetric"),
				"BG2": Name("Default"),
				"UCR": Name("Default"),
				"HT":  ht5,
			},
			"GSTR": Dict{
				"TR2":            Array{invFn, invFn, invFn, Name("Identity")},
				"UseBlackPtComp": Name("ON"),
			},
		},
	}
	u.set(pageNum, pageDict)

	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, out.Bytes())
	got, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	// Left (overprint Cyan + Yellow with OPM=1) -> Green (0, 255, 0)!
	r1, g1, b1, _ := got.At(30, 50).RGBA()
	if r1>>8 > 10 || g1>>8 < 245 || b1>>8 > 10 {
		t.Errorf("overprint Cyan+Yellow = (%d,%d,%d), want green (0,255,0)", r1>>8, g1>>8, b1>>8)
	}
	// Right (inverting TR2 on red 1,0,0) -> Cyan (0, 255, 255)!
	r2, g2, b2, _ := got.At(90, 50).RGBA()
	if r2>>8 > 10 || g2>>8 < 245 || b2>>8 < 245 {
		t.Errorf("inverted TR2 red = (%d,%d,%d), want cyan (0,255,255)", r2>>8, g2>>8, b2>>8)
	}

	// Verify PageHalftones reads Types 5, 1, 6, 10, 16 accurately.
	hts, err := r.PageHalftones(0)
	if err != nil {
		t.Fatalf("PageHalftones: %v", err)
	}
	h := hts["GSOP"]
	if h == nil || h.Type != 5 || len(h.Colorants) != 4 {
		t.Fatalf("unexpected halftone: %+v", h)
	}
	if def := h.Colorants["Default"]; def == nil || def.Type != 1 || def.Frequency != 60 || def.Angle != 45 || def.SpotFunction != "SimpleDot" || !def.AccurateScreens || def.Name != "Spot60" {
		t.Errorf("Type 1 Default halftone = %+v", def)
	}
	if c := h.Colorants["Cyan"]; c == nil || c.Type != 6 || c.Width != 2 || c.Height != 2 || len(c.Thresholds) != 4 {
		t.Errorf("Type 6 Cyan halftone = %+v", c)
	}
	if m := h.Colorants["Magenta"]; m == nil || m.Type != 10 || m.XSquare != 2 || m.YSquare != 1 || len(m.Thresholds) != 5 {
		t.Errorf("Type 10 Magenta halftone = %+v", m)
	}
	if y := h.Colorants["Yellow"]; y == nil || y.Type != 16 || y.Width2 != 1 || y.Height2 != 1 || len(y.Thresholds) != 10 {
		t.Errorf("Type 16 Yellow halftone = %+v", y)
	}
}
