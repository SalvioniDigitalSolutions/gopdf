package gopdf

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// ===========================================================================
// 1. Renderer & Structure Tree Regression Tests
// ===========================================================================

func TestAuditRecursiveTilingPatternCycleAndNegativeStep(t *testing.T) {
	// 1. Self-referential tiling pattern must terminate immediately without stack overflow.
	t.Run("RecursiveCycleRejected", func(t *testing.T) {
		doc := New()
		p := doc.AddPageSize(PageSize{W: 100, H: 100})
		p.SetFont(Helvetica, 10)
		p.Text(10, 10, "base")
		r := NewReaderOrFail(t, docBytes(t, doc))
		u := Update(r)

		patContent := []byte("/Pattern cs /P1 scn 0 0 10 10 re f")
		patRef := u.AddObject(NewStream(Dict{
			"Type":        Name("Pattern"),
			"PatternType": int64(1),
			"PaintType":   int64(1),
			"TilingType":  int64(1),
			"BBox":        Array{0.0, 0.0, 10.0, 10.0},
			"XStep":       10.0,
			"YStep":       10.0,
		}, patContent))
		// Point pattern's own /Resources /Pattern /P1 back to itself.
		if err := u.SetObject(patRef, NewStream(Dict{
			"Type":        Name("Pattern"),
			"PatternType": int64(1),
			"PaintType":   int64(1),
			"TilingType":  int64(1),
			"BBox":        Array{0.0, 0.0, 10.0, 10.0},
			"XStep":       10.0,
			"YStep":       10.0,
			"Resources":   Dict{"Pattern": Dict{"P1": patRef}},
		}, patContent)); err != nil {
			t.Fatal(err)
		}

		pageStream := u.AddObject(NewStream(Dict{}, []byte("/Pattern cs /P1 scn 0 0 100 100 re f")))
		if err := u.SetPageEntry(0, "Contents", pageStream); err != nil {
			t.Fatal(err)
		}
		if err := u.SetPageEntry(0, "Resources", Dict{"Pattern": Dict{"P1": patRef}}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		img, err := NewReaderOrFail(t, buf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatalf("RenderPage on recursive tiling pattern failed: %v", err)
		}
		if img == nil {
			t.Fatal("expected non-nil image")
		}
	})

	// 2. Negative XStep/YStep (ISO 32000-1 Table 75) must render valid red tiles.
	t.Run("NegativeXStepYStepRenders", func(t *testing.T) {
		doc := New()
		doc.AddPageSize(PageSize{W: 60, H: 60})
		r := NewReaderOrFail(t, docBytes(t, doc))
		u := Update(r)

		patRef := u.AddObject(NewStream(Dict{
			"Type":        Name("Pattern"),
			"PatternType": int64(1),
			"PaintType":   int64(1),
			"TilingType":  int64(1),
			"BBox":        Array{0.0, 0.0, 20.0, 20.0},
			"XStep":       -20.0,
			"YStep":       -20.0,
		}, []byte("1 0 0 rg 0 0 20 20 re f")))

		pageStream := u.AddObject(NewStream(Dict{}, []byte("/Pattern cs /P1 scn 0 0 60 60 re f")))
		if err := u.SetPageEntry(0, "Contents", pageStream); err != nil {
			t.Fatal(err)
		}
		if err := u.SetPageEntry(0, "Resources", Dict{"Pattern": Dict{"P1": patRef}}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		img, err := NewReaderOrFail(t, buf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatalf("RenderPage with negative XStep/YStep failed: %v", err)
		}
		c := color.NRGBAModel.Convert(img.At(30, 30)).(color.NRGBA)
		if c.R < 240 || c.G > 15 || c.B > 15 {
			t.Errorf("negative-step tiled pixel at (30,30) = %+v, want red (~255,0,0)", c)
		}
	})

	// 3. Tiny XStep causing signed-int overflow in nx*ny must fall back safely.
	t.Run("OverflowStepCountFallsBackSafely", func(t *testing.T) {
		lo, hi := patternRange(identity(), 0, 0, 100, 100, 1e-18, 1e-18)
		if hi[0] >= lo[0] && (hi[0]-lo[0]+1) > 0 {
			t.Errorf("expected empty/rejected range for 1e-18 step, got lo=%v hi=%v", lo, hi)
		}
		loNaN, hiNaN := patternRange(identity(), 0, 0, 100, 100, math.NaN(), 10)
		if hiNaN[0] >= loNaN[0] {
			t.Errorf("expected empty/rejected range for NaN step, got lo=%v hi=%v", loNaN, hiNaN)
		}
	})
}

func TestAuditLatticeMeshVerticesPerRowOOM(t *testing.T) {
	// Direct latticeTriangles with absurd perRow must return nil without allocating 40 GB.
	mr := &meshReader{
		bits:    &sampleBits{data: []byte{0, 0, 0, 0}},
		coord:   8,
		comp:    8,
		decode:  []float64{0, 100, 0, 100, 0, 1, 0, 1, 0, 1},
		space:   &colorSpace{n: 3, family: "DeviceRGB"},
		nCompIn: 3,
	}
	if tris := mr.latticeTriangles(1_000_000_000); len(tris) != 0 {
		t.Fatalf("expected 0 triangles for absurd perRow, got %d", len(tris))
	}

	// End-to-end Type 5 shading with /VerticesPerRow 1000000000 must not OOM.
	doc := New()
	doc.AddPageSize(PageSize{W: 40, H: 40})
	r := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r)
	shRef := u.AddObject(NewStream(Dict{
		"ShadingType":       int64(5),
		"ColorSpace":        Name("DeviceRGB"),
		"BitsPerCoordinate": int64(8),
		"BitsPerComponent":  int64(8),
		"VerticesPerRow":    int64(1_000_000_000),
		"Decode":            Array{0.0, 40.0, 0.0, 40.0, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0},
	}, []byte{1, 2, 3, 4, 5}))
	stm := u.AddObject(NewStream(Dict{}, []byte("0 0 40 40 re W n /Sh1 sh")))
	if err := u.SetPageEntry(0, "Contents", stm); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageEntry(0, "Resources", Dict{"Shading": Dict{"Sh1": shRef}}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	if _, err := NewReaderOrFail(t, buf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
		t.Fatalf("RenderPage on huge VerticesPerRow shading failed: %v", err)
	}
}

func TestAuditApplyDashTinyPatternAndMaxCap(t *testing.T) {
	var p rasterPath
	p.moveTo(point{0, 0})
	p.lineTo(point{1000, 0})

	// Tiny dash [1e-20] must fall back to solid stroke immediately instead of hanging.
	got := applyDash(&p, strokeStyle{dash: []float64{1e-20}, dashPhase: 0})
	if len(got) != 1 || len(got[0].pts) != 2 {
		t.Fatalf("expected solid fallback for [1e-20] dash, got %d subpaths", len(got))
	}

	// Huge segment length / dash ratio (> 10000) must fall back to solid stroke.
	var huge rasterPath
	huge.moveTo(point{0, 0})
	huge.lineTo(point{1e7, 0})
	gotHuge := applyDash(&huge, strokeStyle{dash: []float64{1, 1}, dashPhase: 0})
	if len(gotHuge) != 1 {
		t.Fatalf("expected solid fallback for huge segLen/total, got %d subpaths", len(gotHuge))
	}

	// NaN / Inf dash or phase must fall back safely.
	for _, st := range []strokeStyle{
		{dash: []float64{math.NaN(), 2}},
		{dash: []float64{math.Inf(1), 2}},
		{dash: []float64{2, 2}, dashPhase: math.NaN()},
		{dash: []float64{2, 2}, dashPhase: math.Inf(1)},
	} {
		if res := applyDash(&p, st); len(res) != 1 {
			t.Errorf("expected solid fallback for non-finite dash %+v, got %d subpaths", st, len(res))
		}
	}
}

func TestAuditSquigglyAnnotNaNAndHugeQuad(t *testing.T) {
	doc := New()
	doc.AddPageSize(PageSize{W: 100, H: 100})
	r := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r)
	a1 := u.AddObject(Dict{
		"Type":       Name("Annot"),
		"Subtype":    Name("Squiggly"),
		"Rect":       Array{0.0, 0.0, 100.0, 20.0},
		"QuadPoints": Array{0.0, 20.0, 1e12, 20.0, 0.0, 0.0, 1e12, 0.0},
	})
	if err := u.SetPageEntry(0, "Annots", Array{a1}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	if _, err := NewReaderOrFail(t, buf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeAnnotations: true}); err != nil {
		t.Fatalf("RenderPage on huge Squiggly annotation failed: %v", err)
	}
}

func TestAuditStructureTreeCyclicArrayRef(t *testing.T) {
	doc := New()
	doc.AddPage()
	r := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r)

	// Create an indirect Array object referencing itself twice: [10 0 R 10 0 R].
	arrRef := u.AddObject(Array{})
	if err := u.SetObject(arrRef, Array{arrRef, arrRef}); err != nil {
		t.Fatal(err)
	}
	structRoot := u.AddObject(Dict{
		"Type": Name("StructTreeRoot"),
		"K":    arrRef,
	})
	if err := u.SetCatalogEntry("StructTreeRoot", structRoot); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r2 := NewReaderOrFail(t, buf.Bytes())
	// Must terminate immediately without hanging.
	nodes := r2.Structure()
	if len(nodes) != 0 {
		t.Errorf("expected 0 struct nodes from cyclic empty array, got %d", len(nodes))
	}
}

func TestAuditFormXObjectCycleAndDAGBudget(t *testing.T) {
	// 1. Direct Form XObject cycle: F1 -> F1.
	t.Run("CycleRejected", func(t *testing.T) {
		doc := New()
		doc.AddPageSize(PageSize{W: 60, H: 60})
		r := NewReaderOrFail(t, docBytes(t, doc))
		u := Update(r)
		fRef := u.AddObject(NewStream(Dict{"Type": Name("XObject"), "Subtype": Name("Form"), "BBox": Array{0.0, 0.0, 60.0, 60.0}}, []byte("/F1 Do")))
		if err := u.SetObject(fRef, NewStream(Dict{
			"Type":      Name("XObject"),
			"Subtype":   Name("Form"),
			"BBox":      Array{0.0, 0.0, 60.0, 60.0},
			"Resources": Dict{"XObject": Dict{"F1": fRef}},
		}, []byte("/F1 Do"))); err != nil {
			t.Fatal(err)
		}
		stm := u.AddObject(NewStream(Dict{}, []byte("/F1 Do")))
		if err := u.SetPageEntry(0, "Contents", stm); err != nil {
			t.Fatal(err)
		}
		if err := u.SetPageEntry(0, "Resources", Dict{"XObject": Dict{"F1": fRef}}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		if _, err := NewReaderOrFail(t, buf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
			t.Fatalf("RenderPage on cyclic Form XObject failed: %v", err)
		}
	})

	// 2. Exponential DAG blowup: F0 calls F1 4 times, F1 calls F2 4 times ... F10 (4^10 = 1,048,576 paths).
	t.Run("ExponentialDAGBudgetStopsBlowup", func(t *testing.T) {
		doc := New()
		doc.AddPageSize(PageSize{W: 40, H: 40})
		r := NewReaderOrFail(t, docBytes(t, doc))
		u := Update(r)

		leaf := u.AddObject(NewStream(Dict{
			"Type": Name("XObject"), "Subtype": Name("Form"),
			"BBox": Array{0.0, 0.0, 40.0, 40.0},
		}, []byte("0 0 1 1 re f")))
		child := leaf
		for lvl := 9; lvl >= 0; lvl-- {
			name := Name(fmt.Sprintf("F%d", lvl+1))
			body := []byte(fmt.Sprintf("/%s Do /%s Do /%s Do /%s Do", name, name, name, name))
			child = u.AddObject(NewStream(Dict{
				"Type":      Name("XObject"),
				"Subtype":   Name("Form"),
				"BBox":      Array{0.0, 0.0, 40.0, 40.0},
				"Resources": Dict{"XObject": Dict{name: child}},
			}, body))
		}
		stm := u.AddObject(NewStream(Dict{}, []byte("/F0 Do")))
		if err := u.SetPageEntry(0, "Contents", stm); err != nil {
			t.Fatal(err)
		}
		if err := u.SetPageEntry(0, "Resources", Dict{"XObject": Dict{"F0": child}}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := NewReaderOrFail(t, buf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
			t.Fatalf("RenderPage on DAG Form XObject failed: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("DAG Form XObject render took %v, expected budget to cap fast", elapsed)
		}
	})
}

func TestAuditColorAndRasterNaNInfAndIndexedOverflow(t *testing.T) {
	// Indexed toRGB with NaN, Inf, negative, and huge overflow index must not
	// panic. An out-of-range index is adjusted to the nearest valid one
	// (ISO 32000-1 §8.6.6.3): NaN and anything below 0 read entry 0, anything
	// past the table reads its last entry.
	cs := &colorSpace{
		n:       1,
		family:  "Indexed",
		indexed: []byte{255, 0, 0, 0, 255, 0},
		base:    &colorSpace{n: 3, family: "DeviceRGB"},
	}
	prev := [3]float64{0.2, 0.3, 0.4}
	red, green := [3]float64{1, 0, 0}, [3]float64{0, 1, 0}
	for _, tc := range []struct {
		val  float64
		want [3]float64
	}{
		{math.NaN(), red}, {math.Inf(-1), red}, {-1, red},
		{math.Inf(1), green}, {2, green}, {float64(math.MaxInt64), green}, {1e30, green},
	} {
		if got := cs.toRGB([]float64{tc.val}, prev); got != tc.want {
			t.Errorf("indexed.toRGB(%v) = %v, want %v", tc.val, got, tc.want)
		}
	}
	if got := cs.toRGB([]float64{0}, prev); got != [3]float64{1, 0, 0} {
		t.Errorf("indexed.toRGB(0) = %v, want red", got)
	}

	// shadeRamp.at and radialParam with NaN/Inf must not panic.
	var ramp shadeRamp
	ramp[0] = [3]float64{0, 0, 0}
	ramp[255] = [3]float64{1, 1, 1}
	_ = ramp.at(math.NaN())
	_ = ramp.at(math.Inf(1))
	_ = ramp.at(math.Inf(-1))
	if _, ok := radialParam(math.NaN(), 1, 1, 0, 1, [2]bool{true, true}); ok {
		t.Error("expected radialParam(NaN) to return false")
	}
	if _, ok := radialParam(0, 0, math.NaN(), 0, 1, [2]bool{true, true}); ok {
		t.Error("expected radialParam(0,0,NaN) to return false")
	}

	// addSpan and fillPath with NaN/Inf/huge coords must not panic.
	cov := make([]float64, 16)
	for _, pair := range [][2]float64{
		{math.NaN(), 5},
		{2, math.NaN()},
		{math.Inf(-1), 5},
		{2, math.Inf(1)},
	} {
		if addSpan(cov, 16, pair[0], pair[1], 0.25) {
			t.Errorf("addSpan(%v, %v) unexpectedly returned true", pair[0], pair[1])
		}
	}
	var badPath rasterPath
	badPath.moveTo(point{math.NaN(), 0})
	badPath.lineTo(point{1e30, 1e30})
	badPath.lineTo(point{math.Inf(1), 5})
	badPath.close()
	fillPath(&badPath, 16, 16, false, func(y, x0, x1 int, c []float64) {})
}

func TestAuditDrawImageNoDoublePremultiply(t *testing.T) {
	// Draw a 50%-alpha white image over a solid black background.
	// Straight blend of white (255,255,255) at alpha=128/255 over black (0,0,0) = ~128.
	// Double-premultiplied bug produced ~64!
	doc := New()
	p := doc.AddPageSize(PageSize{W: 40, H: 40})
	p.SetFillColor(Black)
	p.Rect(0, 0, 40, 40, Fill)

	semiWhite := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			semiWhite.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 128})
		}
	}
	imgRef, err := doc.AddImage(semiWhite)
	if err != nil {
		t.Fatal(err)
	}
	p.DrawImage(imgRef, 0, 0, 40, 40)

	out, err := NewReaderOrFail(t, docBytes(t, doc)).RenderPage(0, RenderOpts{
		DPI:                 72,
		IncludeVector:       true,
		IncludeRasterImages: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := color.NRGBAModel.Convert(out.At(20, 20)).(color.NRGBA)
	if got.R < 118 || got.R > 138 || got.G < 118 || got.G > 138 || got.B < 118 || got.B > 138 {
		t.Errorf("50%% white over black pixel = %+v, want ~128 (not double-premultiplied ~64)", got)
	}
}

func TestAuditSoftMaskGroupBBoxClip(t *testing.T) {
	// Soft mask group paints a full 60x60 white rect, but its /BBox is [0 0 30 60] (left half).
	// When applied to a full-page red fill, left half must be red and right half must stay white!
	doc := New()
	doc.AddPageSize(PageSize{W: 60, H: 60})
	r := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r)

	maskForm := u.AddObject(NewStream(Dict{
		"Type":    Name("XObject"),
		"Subtype": Name("Form"),
		"BBox":    Array{0.0, 0.0, 30.0, 60.0},
		"Group":   Dict{"Type": Name("Group"), "S": Name("Transparency"), "CS": Name("DeviceRGB")},
	}, []byte("1 1 1 rg 0 0 60 60 re f")))
	gsRef := u.AddObject(Dict{
		"Type": Name("ExtGState"),
		"SMask": Dict{
			"Type": Name("Mask"),
			"S":    Name("Luminosity"),
			"G":    maskForm,
		},
	})
	stm := u.AddObject(NewStream(Dict{}, []byte("/GS1 gs 1 0 0 rg 0 0 60 60 re f")))
	if err := u.SetPageEntry(0, "Contents", stm); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageEntry(0, "Resources", Dict{"ExtGState": Dict{"GS1": gsRef}}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	img, err := NewReaderOrFail(t, buf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	left := color.NRGBAModel.Convert(img.At(15, 30)).(color.NRGBA)
	right := color.NRGBAModel.Convert(img.At(45, 30)).(color.NRGBA)
	if left.R < 240 || left.G > 15 || left.B > 15 {
		t.Errorf("inside mask BBox pixel (15,30) = %+v, want red", left)
	}
	if right.R < 240 || right.G < 240 || right.B < 240 {
		t.Errorf("outside mask BBox pixel (45,30) = %+v, want white (clipped by mask BBox)", right)
	}
}

func TestAuditStrokeTextScalesWithCTM(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	doc := New()
	p := doc.AddPageSize(PageSize{W: 120, H: 80})
	p.SetFont(font, 48)
	p.SetStrokeColor(Black)
	p.SetLineWidth(2)
	// Mode 1 = stroke text only.
	p.op("1 Tr")
	p.Text(20, 60, "I")
	pdfBytes := docBytes(t, doc)
	r := NewReaderOrFail(t, pdfBytes)

	img72, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeText: true})
	if err != nil {
		t.Fatal(err)
	}
	img144, err := r.RenderPage(0, RenderOpts{DPI: 144, IncludeText: true})
	if err != nil {
		t.Fatal(err)
	}
	countDark := func(im image.Image) int {
		b := im.Bounds()
		n := 0
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				c := color.NRGBAModel.Convert(im.At(x, y)).(color.NRGBA)
				if c.R < 128 {
					n++
				}
			}
		}
		return n
	}
	d72 := countDark(img72)
	d144 := countDark(img144)
	if d72 == 0 {
		t.Fatal("expected non-zero stroked glyph pixels at 72 DPI")
	}
	// At 2x DPI (2x linear CTM scale), scaled stroke area should be ~4x (definitely > 2.8x;
	// unscaled strokeText only scaled outline length, giving ~2x).
	ratio := float64(d144) / float64(d72)
	if ratio < 2.8 {
		t.Errorf("stroked text dark-pixel area ratio 144dpi/72dpi = %.2f (%d/%d), want >= 2.8 (CTM-scaled stroke width)", ratio, d144, d72)
	}
}

// ===========================================================================
// 2. FontInfo & Extractor Regression Tests
// ===========================================================================

func TestAuditLoadCIDWidthsBudgetAndBounds(t *testing.T) {
	// Build a descendant CIDFont dict with 20 huge [0 65535 500] ranges + out-of-range CIDs.
	var wArr Array
	// Out-of-range negative and >65535 entries should be ignored/clamped.
	wArr = append(wArr, int64(-100), int64(-1), 333.0)
	wArr = append(wArr, int64(70000), int64(90000), 444.0)
	// Valid range
	wArr = append(wArr, int64(10), int64(12), 777.0)
	// Many full ranges that without a cumulative budget would iterate >1M times.
	for i := 0; i < 20; i++ {
		wArr = append(wArr, int64(0), int64(65535), 500.0)
	}

	fi := &fontInfo{
		cid:    true,
		widths: make(map[uint32]float64),
	}
	r := &Reader{}
	dict := Dict{
		"Subtype": Name("Type0"),
		"DescendantFonts": Array{
			Dict{
				"DW": 1000.0,
				"W":  wArr,
				"W2": Array{int64(-50), int64(-1), -1000.0, 500.0, 880.0, int64(70000), int64(80000), -1000.0, 500.0, 880.0},
			},
		},
	}
	fi.loadCIDWidths(r, dict)
	if _, hasNeg := fi.widths[uint32(0xffffffff)]; hasNeg {
		t.Error("negative CID leaked into fi.widths")
	}
	if _, hasHigh := fi.widths[70000]; hasHigh {
		t.Error("CID > 65535 leaked into fi.widths")
	}
	if len(fi.widths) > 65536 {
		t.Errorf("fi.widths len = %d, want <= 65536", len(fi.widths))
	}
	if len(fi.w2) != 0 {
		t.Errorf("expected out-of-range W2 entries to be rejected, got %d", len(fi.w2))
	}
}

func TestAuditVerticalMetricsNoDoubleCMapLookup(t *testing.T) {
	// Non-identity CMap: code 1 -> CID 2, code 2 -> CID 3.
	// Widths: CID 2 = 800, CID 3 = 200.
	// verticalMetrics(1) must look up CID 2's width (800 -> vx = 400), NOT double-map CID 2 -> CID 3 (200 -> vx = 100)!
	fi := &fontInfo{
		cid:      true,
		vertical: true,
		dw2:      [2]float64{880, -1000},
		defWidth: 1000,
		widths:   map[uint32]float64{2: 800, 3: 200},
		cmap: &cmapSpec{
			vertical: true,
			cidMap:   map[uint32]uint16{1: 2, 2: 3},
		},
	}
	w1y, vx, vy := fi.verticalMetrics(1)
	if w1y != -1000 || vy != 880 || vx != 400 {
		t.Errorf("verticalMetrics(1) = (w1y=%.1f, vx=%.1f, vy=%.1f), want (-1000, 400, 880)", w1y, vx, vy)
	}
}

func TestAuditExtractDoubleQuoteOperatorUpdatesSpacing(t *testing.T) {
	// Content stream uses `aw ac (str) "` to set huge wordSpacing (200) and charSpacing (50),
	// then draws subsequent Tj text where the spacing affects advance/word separation.
	doc := New()
	doc.AddPageSize(PageSize{W: 400, H: 200})
	r := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r)
	// First line sets Tw=0 Tc=100 via `"` operator; second Tj starts after `A` which now advances by width+100.
	// Placing `B` at x=120 (within 100pt advance of `A`) vs x=120 without Tc=100 tests that charSpacing was updated!
	// Even cleaner: `0 40 (Hi) "` followed by `0 0 Td` — compare pen position via `TJ` or two strings on same line:
	// With `20 0 (a b) "` followed immediately by `(c) Tj` at same line, `a b` advances by wordSpacing=20;
	// verify `"` sets wordSpacing and charSpacing by checking extracted text doesn't falsely insert/drop spaces.
	content := []byte("BT /F1 12 Tf 14 TL 50 150 Td 100 0 (Hello World) \" (Next) Tj ET")
	fontRef := u.AddObject(Dict{
		"Type": Name("Font"), "Subtype": Name("Type1"),
		"BaseFont": Name("Helvetica"), "Encoding": Name("WinAnsiEncoding"),
	})
	stm := u.AddObject(NewStream(Dict{}, content))
	if err := u.SetPageEntry(0, "Contents", stm); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageEntry(0, "Resources", Dict{"Font": Dict{"F1": fontRef}}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	got, err := NewReaderOrFail(t, buf.Bytes()).PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Hello WorldNext") {
		t.Errorf("PageText with `\"` operator = %q, want Hello WorldNext", got)
	}
}

func TestAuditToUnicodeBFRangeUint32MaxNoWrap(t *testing.T) {
	cmap := []byte("1 beginbfrange\n<FFFFFFFF> <FFFFFFFF> <0041>\nendbfrange\n")
	m := parseToUnicodeCMap(cmap)
	if m[0xFFFFFFFF] != "A" {
		t.Fatalf("parseToUnicodeCMap(0xFFFFFFFF) = %q, want \"A\"", m[0xFFFFFFFF])
	}
}

// ===========================================================================
// 3. Linearization Regression Tests (ISO 32000-1 Annex F)
// ===========================================================================

func TestAuditLinearizeAnnexFObjectNumberingAndDeepOutlines(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	doc := New()
	doc.SetInfo(Info{Title: "Annex F Deep Outlines Test"})
	var pages []*Page
	for i := 0; i < 3; i++ {
		p := doc.AddPageSize(A4)
		p.SetFont(font, 12)
		p.Text(72, 96, fmt.Sprintf("Page %d content", i+1))
		pages = append(pages, p)
	}
	// Add 80 sibling bookmarks (> old recursion limit of 64!).
	const numBookmarks = 80
	for i := 0; i < numBookmarks; i++ {
		doc.AddOutline(nil, fmt.Sprintf("Section %02d", i+1), pages[i%len(pages)], 72)
	}

	src := docBytes(t, doc)
	lin, err := LinearizePDF(src)
	if err != nil {
		t.Fatalf("LinearizePDF: %v", err)
	}
	assertLinearizedHeaderAndDict(t, lin, 3)

	// Verify Annex F object numbering & single-subsection xref tables:
	// - Page 2 must be object 1.
	// - Part 3 xref starts with "xref\n<M> <Size-M>\n".
	// - Part 11 main xref starts with "xref\n0 <M>\n" and /T points right before entry 0.
	r := NewReaderOrFail(t, lin)
	p2Num, ok := r.pageObjectNumber(1)
	if !ok || p2Num != 1 {
		t.Fatalf("Page 2 object number = %d (ok=%v), want 1 per ISO 32000-1 Annex F", p2Num, ok)
	}

	// Read LinDict object number M from first indirect object.
	p := &parser{data: head(lin, 1024), pos: bytes.Index(lin, []byte("%PDF-"))}
	for p.pos < len(p.data) && p.data[p.pos] != '\n' && p.data[p.pos] != '\r' {
		p.pos++
	}
	p.skipWS()
	mVal, err := p.expectInt()
	if err != nil || mVal <= 1 {
		t.Fatalf("expected M > 1 for multi-page PDF, got M=%d err=%v", mVal, err)
	}
	linDict := r.Object(Ref{Num: int(mVal)}).(Dict)
	sizeVal, _ := toInt(r.trailer["Size"])
	wantFirstXrefHdr := fmt.Sprintf("xref\n%d %d\n", mVal, sizeVal-int(mVal))
	if !bytes.Contains(lin, []byte(wantFirstXrefHdr)) {
		t.Errorf("first-page xref missing contiguous subsection %q", wantFirstXrefHdr)
	}
	wantMainXrefHdr := fmt.Sprintf("xref\n0 %d\n", mVal)
	if !bytes.Contains(lin, []byte(wantMainXrefHdr)) {
		t.Errorf("main xref missing contiguous subsection %q", wantMainXrefHdr)
	}

	// Verify /T-relative streaming lookup for object 1 (Page 2):
	// entry 0 is at /T+1 (20 bytes), entry 1 is at /T+1+20.
	tVal, _ := toInt(linDict["T"])
	entry1Off := tVal + 1 + 20
	if entry1Off+20 > len(lin) {
		t.Fatalf("entry1Off %d out of range", entry1Off)
	}
	entry1 := string(lin[entry1Off : entry1Off+20])
	if !strings.HasSuffix(entry1, " 00000 n \n") {
		t.Errorf("/T+1+20 entry for object 1 = %q, want valid in-use xref line", entry1)
	}

	// Verify ALL 80 bookmarks survived linearization with zero broken/null /Next links!
	outlinesDict, ok := r.resolve(r.Catalog()["Outlines"]).(Dict)
	if !ok {
		t.Fatal("Catalog missing /Outlines after linearization")
	}
	walked := 0
	seen := make(map[int]bool)
	cur := outlinesDict["First"]
	for cur != nil {
		ref, isRef := cur.(Ref)
		if !isRef {
			t.Fatalf("outline item %d is not a Ref: %#v", walked, cur)
		}
		if seen[ref.Num] {
			t.Fatalf("cycle detected in outline chain at item %d", walked)
		}
		seen[ref.Num] = true
		item, ok := r.resolve(ref).(Dict)
		if !ok {
			t.Fatalf("outline item %d not a Dict", walked)
		}
		walked++
		cur = item["Next"]
	}
	if walked != numBookmarks {
		t.Errorf("walked %d outline items after linearization, want all %d (no truncation at 64!)", walked, numBookmarks)
	}

	verifyLinearizedWithQPDF(t, lin, "annexf-80-bookmarks.pdf")
}

func TestAuditLinearizeHintUint32OverflowError(t *testing.T) {
	// Exceeding uint32 in firstPageOffset or pageLens must return an explicit error.
	if _, _, _, err := buildLinearizationHintTables(
		int64(math.MaxUint32)+1,
		[][]int{{1}},
		[]int64{100},
		[]int64{0},
		[]int64{100},
		[][]int{{}},
		0, 0, 1,
		[]int64{100},
		nil,
	); err == nil {
		t.Error("expected error when firstPageOffset exceeds uint32")
	}
	if _, _, _, err := buildLinearizationHintTables(
		100,
		[][]int{{1}},
		[]int64{int64(math.MaxUint32) + 5},
		[]int64{0},
		[]int64{100},
		[][]int{{}},
		0, 0, 1,
		[]int64{100},
		nil,
	); err == nil {
		t.Error("expected error when pageLens exceeds uint32")
	}
}

// ===========================================================================
// 4. XMP, PDF/A, and PDF/UA Standards Regression Tests
// ===========================================================================

func TestAuditXMPEscapeAndPDFAExtensionSchema(t *testing.T) {
	// 1. escapeXML sanitizes control bytes, invalid UTF-8, and escapes apostrophe.
	escaped := escapeXML("O'Reilly \x00\x07\xff <A&B>")
	if !utf8.ValidString(escaped) {
		t.Errorf("escapeXML emitted invalid UTF-8: %x", escaped)
	}
	if escaped != "O&apos;Reilly  &lt;A&amp;B&gt;" {
		t.Errorf("escapeXML = %q, want %q", escaped, "O&apos;Reilly  &lt;A&amp;B&gt;")
	}

	// 2. Combined PDF/A-2u + PDF/UA-1 must emit pdfaExtension:schemas for pdfuaid.
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	doc := buildAccessiblePDFUADoc(t, font, false, true)
	r := NewReaderOrFail(t, docBytes(t, doc))
	xRaw := r.XMP().Raw
	verifyXMLWellFormed(t, xRaw)
	xStr := string(xRaw)
	for _, want := range []string{
		`pdfaExtension:schemas`,
		`xmlns:pdfaExtension="http://www.aiim.org/pdfa/ns/extension/"`,
		`xmlns:pdfaSchema="http://www.aiim.org/pdfa/ns/schema#"`,
		`xmlns:pdfaProperty="http://www.aiim.org/pdfa/ns/property#"`,
		`<pdfaSchema:namespaceURI>http://www.aiim.org/pdfua/ns/id/</pdfaSchema:namespaceURI>`,
		`<pdfaSchema:prefix>pdfuaid</pdfaSchema:prefix>`,
		`<pdfaProperty:name>part</pdfaProperty:name>`,
	} {
		if !strings.Contains(xStr, want) {
			t.Errorf("combined PDF/A-2u + PDF/UA-1 XMP missing %q:\n%s", want, xStr)
		}
	}

	// 3. PDF/A-4 + PDF/UA-2 does not need PDF/A-1/2/3 extension schema.
	pkt4 := xmpPacket(Info{Title: "PDF/A-4 + UA-2"}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), pdfaExtendedXMP(PDFA4)+pdfua2XMP())
	verifyXMLWellFormed(t, pkt4)
	if strings.Contains(string(pkt4), "pdfaExtension:schemas") {
		t.Error("PDF/A-4 + PDF/UA-2 should not emit PDF/A-1/2/3 extension schema")
	}
}

func TestAuditHasPDFUAXMPRequiresExactPart1(t *testing.T) {
	if !hasPDFUAXMP([]byte(`<rdf:Description><pdfuaid:part>1</pdfuaid:part></rdf:Description>`)) {
		t.Error("rejected valid pdfuaid:part=1 element")
	}
	if !hasPDFUAXMP([]byte(`<rdf:Description pdfuaid:part="1"/>`)) {
		t.Error("rejected valid pdfuaid:part=1 attribute")
	}
	for _, bad := range []string{
		`<rdf:Description><pdfuaid:part>2</pdfuaid:part></rdf:Description>`,
		`<rdf:Description pdfuaid:part="2"/>`,
		`<rdf:Description><pdfuaid:part>invalid</pdfuaid:part></rdf:Description>`,
		`<rdf:Description><pdfuaid:part></pdfuaid:part></rdf:Description>`,
	} {
		if hasPDFUAXMP([]byte(bad)) {
			t.Errorf("hasPDFUAXMP falsely accepted %s", bad)
		}
	}
}

func TestAuditPDFA1bAuthoringChecksAndImportedPageFonts(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	// 1. PDF/A-1b rejects attachments at WriteTo time.
	docAtt := New()
	docAtt.SetPDFA(PDFA1b)
	p := docAtt.AddPage()
	p.SetFont(font, 12)
	p.Text(72, 72, "With attachment")
	docAtt.Attach("note.txt", []byte("hello"))
	var buf bytes.Buffer
	if _, err := docAtt.WriteTo(&buf); err == nil {
		t.Error("expected WriteTo(PDFA1b) with attachment to fail")
	}

	// 2. Imported page with unembedded Helvetica rejected by pdfaCheck via p.ownResources.
	srcDoc := New()
	sp := srcDoc.AddPage()
	sp.SetFont(Helvetica, 12)
	sp.Text(72, 72, "Unembedded Helvetica")
	srcReader := NewReaderOrFail(t, docBytes(t, srcDoc))

	destDoc := New()
	destDoc.SetPDFA(PDFA2b)
	if _, err := destDoc.EditPage(srcReader, 0); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if _, err := destDoc.WriteTo(&buf); err == nil {
		t.Error("expected WriteTo(PDFA2b) with EditPage unembedded font to fail")
	}
}

func TestAuditPDFACheckerGTSPDFA1LevelNormFormFontsActionsAndUA2Title(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	// 1. OutputIntent with /S /GTS_PDFX must fail CheckPDFA.
	t.Run("OutputIntentRequiresGTSPDFA1", func(t *testing.T) {
		doc := New()
		doc.SetPDFA(PDFA2b)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "Intent subtype test")
		r := NewReaderOrFail(t, docBytes(t, doc))
		u := Update(r)
		iccRef := u.AddObject(NewStream(Dict{"N": int64(3)}, buildSRGBICCProfile()))
		badIntent := u.AddObject(Dict{
			"Type":                      Name("OutputIntent"),
			"S":                         Name("GTS_PDFX"),
			"OutputConditionIdentifier": String("CGATS TR 001"),
			"DestOutputProfile":         iccRef,
		})
		if err := u.SetCatalogEntry("OutputIntents", Array{badIntent}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		issues := NewReaderOrFail(t, buf.Bytes()).CheckPDFA(PDFA2b)
		found := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "GTS_PDFA1") {
				found = true
			}
		}
		if !found {
			t.Errorf("expected GTS_PDFA1 OutputIntent violation, got %v", issues)
		}
	})

	// 2. Normalized level strings ("1b", "PDF/A-4") route to the right checker.
	t.Run("NormalizedLevelRouting", func(t *testing.T) {
		doc := New()
		doc.SetPDFA(PDFA2b)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "PDF 1.4/2b doc")
		raw := patchPDFHeaderVersion(t, docBytes(t, doc), "1.7")
		r := NewReaderOrFail(t, raw)
		// "1b" must route to PDF/A-1b checker and flag version 1.7.
		issues1b := r.CheckPDFA(PDFAConformance("1b"))
		foundVer14 := false
		for _, iss := range issues1b {
			if strings.Contains(iss.Rule, "1.4") {
				foundVer14 = true
			}
		}
		if !foundVer14 {
			t.Errorf("CheckPDFA(\"1b\") did not enforce PDF 1.4 limit: %v", issues1b)
		}
		// "PDF/A-4" must route to PDF/A-4 checker and require PDF 2.0.
		issues4 := r.CheckPDFA(PDFAConformance("PDF/A-4"))
		foundVer20 := false
		for _, iss := range issues4 {
			if strings.Contains(iss.Rule, "PDF 2.0") {
				foundVer20 = true
			}
		}
		if !foundVer20 {
			t.Errorf("CheckPDFA(\"PDF/A-4\") did not enforce PDF 2.0 limit: %v", issues4)
		}
	})

	// 3. Unembedded font hidden inside a Form XObject (plus cyclic Form XObject) must be caught by
	// CheckPDFA, CheckPDFUA, and CheckPDFUA2.
	t.Run("RecursiveFormXObjectFontScanning", func(t *testing.T) {
		doc := buildAccessiblePDFUADoc(t, font, false, true)
		r := NewReaderOrFail(t, docBytes(t, doc))
		u := Update(r)
		unembFont := u.AddObject(Dict{
			"Type": Name("Font"), "Subtype": Name("Type1"),
			"BaseFont": Name("Helvetica"),
		})
		formRef := u.AddObject(NewStream(Dict{
			"Type": Name("XObject"), "Subtype": Name("Form"),
			"BBox": Array{0.0, 0.0, 50.0, 50.0},
		}, []byte("")))
		// Form contains unembedded font AND a self-cycle to verify cycle guard.
		if err := u.SetObject(formRef, NewStream(Dict{
			"Type": Name("XObject"), "Subtype": Name("Form"),
			"BBox": Array{0.0, 0.0, 50.0, 50.0},
			"Resources": Dict{
				"Font":    Dict{"Fbad": unembFont},
				"XObject": Dict{"Self": formRef},
			},
		}, []byte(""))); err != nil {
			t.Fatal(err)
		}

		res, _ := r.InheritedPageValue(0, "Resources").(Dict)
		merged := res.Clone()
		if merged == nil {
			merged = Dict{}
		}
		merged["XObject"] = Dict{"Fm1": formRef}
		if err := u.SetPageEntry(0, "Resources", merged); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		rMod := NewReaderOrFail(t, buf.Bytes())

		foundPDFA := false
		for _, iss := range rMod.CheckPDFA(PDFA2u) {
			if strings.Contains(iss.Detail, "Fbad") {
				foundPDFA = true
			}
		}
		if !foundPDFA {
			t.Errorf("CheckPDFA missed unembedded font inside Form XObject: %v", rMod.CheckPDFA(PDFA2u))
		}

		foundUA := false
		for _, iss := range CheckPDFUA(rMod) {
			if iss.Rule == "Font" && strings.Contains(iss.Message, "Fbad") {
				foundUA = true
			}
		}
		if !foundUA {
			t.Errorf("CheckPDFUA missed unembedded font inside Form XObject: %v", CheckPDFUA(rMod))
		}

		foundUA2 := false
		for _, iss := range rMod.CheckPDFUA2() {
			if iss.Rule == "Font" && strings.Contains(iss.Message, "Fbad") {
				foundUA2 = true
			}
		}
		if !foundUA2 {
			t.Errorf("CheckPDFUA2 missed unembedded font inside Form XObject: %v", rMod.CheckPDFUA2())
		}
	})

	// 4. Disallowed /JavaScript, /Launch, /Sound, /Movie actions in Catalog /AA, Page /AA, Annot /A & /AA.
	t.Run("DisallowedActionsInAAAndAnnots", func(t *testing.T) {
		doc := New()
		doc.SetPDFA(PDFA2b)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "Actions check")
		r := NewReaderOrFail(t, docBytes(t, doc))
		u := Update(r)
		if err := u.SetCatalogEntry("AA", Dict{
			"WC": Dict{"S": Name("JavaScript"), "JS": String("app.alert(1)")},
		}); err != nil {
			t.Fatal(err)
		}
		if err := u.SetPageEntry(0, "AA", Dict{
			"O": Dict{"S": Name("Launch"), "F": String("calc.exe")},
		}); err != nil {
			t.Fatal(err)
		}
		ann1 := u.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Link"),
			"Rect": Array{0.0, 0.0, 20.0, 20.0},
			"A":    Dict{"S": Name("Sound")},
			"AA":   Dict{"E": Dict{"S": Name("Movie")}},
		})
		annURI := u.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Link"),
			"Rect": Array{30.0, 0.0, 50.0, 20.0},
			"A":    Dict{"S": Name("URI"), "URI": String("https://example.com")},
		})
		if err := u.SetPageEntry(0, "Annots", Array{ann1, annURI}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		issues := NewReaderOrFail(t, buf.Bytes()).CheckPDFA(PDFA2b)
		var details []string
		for _, iss := range issues {
			details = append(details, iss.Detail)
		}
		joined := strings.Join(details, "\n")
		for _, want := range []string{"/JavaScript", "/Launch", "/Sound", "/Movie"} {
			if !strings.Contains(joined, want) {
				t.Errorf("CheckPDFA missed disallowed action %s; got:\n%s", want, joined)
			}
		}
		if strings.Contains(joined, "/URI") {
			t.Errorf("CheckPDFA falsely flagged legal Link annotation /URI action:\n%s", joined)
		}
	})

	// 5. CheckPDFUA2 requires XMP dc:title (must reject /Info /Title alone).
	t.Run("PDFUA2RequiresXMPTitleNotInfoTitleAlone", func(t *testing.T) {
		doc := New()
		doc.SetInfo(Info{Title: "Legacy Info Title Only"})
		doc.docLang = "en-US"
		doc.SetPDFUA2(true)
		p := doc.AddPage()
		p.op("/P << /MCID 0 >> BDC")
		p.SetFont(font, 12)
		p.Text(72, 72, "Body text")
		p.op("EMC")
		doc.structElems = append(doc.structElems, docStructElem{role: "P", page: p, mcid: 0})

		raw := patchPDFHeaderVersion(t, docBytes(t, doc), "2.0")
		r := NewReaderOrFail(t, raw)
		u := Update(r)
		// Replace XMP packet with one that omits dc:title while keeping /Info /Title intact.
		noTitlePkt := xmpPacket(Info{Producer: "gopdf"}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), pdfua2XMP())
		stm := u.AddObject(NewStream(Dict{"Type": Name("Metadata"), "Subtype": Name("XML")}, noTitlePkt))
		if err := u.SetCatalogEntry("Metadata", stm); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		r2 := NewReaderOrFail(t, buf.Bytes())
		if r2.Info().Title != "Legacy Info Title Only" {
			t.Fatalf("expected legacy /Info /Title preserved, got %q", r2.Info().Title)
		}
		issues := CheckPDFUA2(r2)
		foundTitle := false
		for _, iss := range issues {
			if iss.Rule == "Title" {
				foundTitle = true
			}
		}
		if !foundTitle {
			t.Errorf("CheckPDFUA2 accepted legacy /Info /Title without XMP dc:title; issues=%v", issues)
		}
	})
}

// ===========================================================================
// 5. Exporters Regression Tests
// ===========================================================================

func TestAuditSanitizeXMLTextStripsInvalidUTF8(t *testing.T) {
	bad := "Hello \xff\xfe world \xc3\x28 \x00\x07 OK \uFFFD"
	clean := sanitizeXMLText(bad)
	if !utf8.ValidString(clean) {
		t.Fatalf("sanitizeXMLText output is not valid UTF-8: %x", clean)
	}
	if strings.ContainsRune(clean, '\x00') || strings.ContainsRune(clean, '\x07') {
		t.Errorf("sanitizeXMLText retained control bytes: %q", clean)
	}
	// Legitimate U+FFFD in valid UTF-8 must be preserved.
	if !strings.ContainsRune(clean, '\uFFFD') {
		t.Errorf("sanitizeXMLText stripped valid U+FFFD: %q", clean)
	}

	// Verify DOCX, XLSX, ALTO, hOCR, and EPUB all emit strictly valid UTF-8 and valid XML on invalid-UTF-8 input.
	rep := &ScanConvertReport{
		TotalPages: 1,
		Pages: []PageConvertReport{{
			Page: 0,
			Blocks: []ConvertedBlock{
				{Role: "H1", Text: "Title \xff\xfe", X: 72, Y: 60, W: 200, H: 18},
				{Role: "P", Text: "Body \x80\xc3 test", X: 72, Y: 100, W: 200, H: 14},
			},
			TablesDetail: []ConvertedTable{{
				NumRows: 2, NumCols: 2,
				Rows: [][]string{{"Col \xff", "Val"}, {"Row \xfe", "123"}},
			}},
		}},
	}
	if docx, err := rep.DOCX(); err != nil {
		t.Fatalf("DOCX: %v", err)
	} else {
		for name, content := range readZipEntries(t, docx) {
			if !utf8.ValidString(content) {
				t.Errorf("DOCX entry %s contains invalid UTF-8", name)
			}
		}
	}
	if xlsx, err := rep.XLSX(); err != nil {
		t.Fatalf("XLSX: %v", err)
	} else {
		for name, content := range readZipEntries(t, xlsx) {
			if !utf8.ValidString(content) {
				t.Errorf("XLSX entry %s contains invalid UTF-8", name)
			}
		}
	}
	if hocr := rep.HOCR(); !utf8.ValidString(hocr) {
		t.Error("HOCR contains invalid UTF-8")
	} else {
		assertValidXMLDocument(t, "HOCR invalid UTF-8", hocr)
	}
	if alto := rep.ALTO(); !utf8.ValidString(alto) {
		t.Error("ALTO contains invalid UTF-8")
	} else {
		assertValidXMLDocument(t, "ALTO invalid UTF-8", alto)
	}
	if epub, err := rep.EPUB(); err != nil {
		t.Fatalf("EPUB: %v", err)
	} else {
		zr, err := zip.NewReader(bytes.NewReader(epub), int64(len(epub)))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range zr.File {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(rc)
			_ = rc.Close()
			if strings.HasSuffix(f.Name, ".xhtml") || strings.HasSuffix(f.Name, ".opf") || strings.HasSuffix(f.Name, ".xml") {
				if !utf8.Valid(raw) {
					t.Errorf("EPUB entry %s contains invalid UTF-8", f.Name)
				}
				assertValidXMLDocument(t, f.Name, string(raw))
			}
		}
	}
}

func TestAuditCSVFormulaInjectionAndNumericPreservation(t *testing.T) {
	tb := ConvertedTable{
		Rows: [][]string{
			{"Formula", "SafeNum", "Payload"},
			{"=CMD|' /C calc'!A0", "-123.45", "=HYPERLINK(\"http://evil\",\"click\")"},
			{"+cmd|'/C calc'!A0", "+42.5", "@SUM(1+1)*cmd|'/C calc'!A0"},
			{"-cmd|'/C calc'!A0", "-0.5", "  =1+1"},
			{"\t=1+1", "\r=2+2", "-1+1"},
		},
	}
	out := tb.ToCSV()
	recs, err := csv.NewReader(strings.NewReader(out)).ReadAll()
	if err != nil {
		t.Fatalf("csv.ReadAll failed: %v\n%s", err, out)
	}

	// Strictly numeric signed cells must stay plain numbers.
	if recs[1][1] != "-123.45" || recs[2][1] != "+42.5" || recs[3][1] != "-0.5" {
		t.Errorf("strictly numeric cells altered: %q, %q, %q", recs[1][1], recs[2][1], recs[3][1])
	}
	// Every dangerous formula/control-prefixed cell must start with leading apostrophe.
	dangerous := [][2]int{
		{1, 0}, {1, 2},
		{2, 0}, {2, 2},
		{3, 0}, {3, 2},
		{4, 0}, {4, 1}, {4, 2},
	}
	for _, pos := range dangerous {
		got := recs[pos[0]][pos[1]]
		if !strings.HasPrefix(got, "'") {
			t.Errorf("cell[%d][%d] = %q was NOT neutralized with leading apostrophe", pos[0], pos[1], got)
		}
	}
}

func TestAuditXLSXOverlappingMergesAndNaN(t *testing.T) {
	rep := &ScanConvertReport{
		TotalPages: 1,
		Pages: []PageConvertReport{{
			Page: 0,
			KeyValues: []ConvertedKeyValue{
				{Key: "NaNScore", Value: "foo", Confidence: math.NaN()},
				{Key: "InfScore", Value: "bar", Confidence: math.Inf(1)},
			},
			TablesDetail: []ConvertedTable{{
				NumRows: 2, NumCols: 2,
				// (0,1) spans down to (1,1); (1,0) tries to span right into (1,1) -> collision!
				Spans: []TableCellSpan{
					{Row: 0, Col: 0, RowSpan: 1, ColSpan: 1, Text: "A", IsHeader: true},
					{Row: 0, Col: 1, RowSpan: 2, ColSpan: 1, Text: "B", IsHeader: true},
					{Row: 1, Col: 0, RowSpan: 1, ColSpan: 2, Text: "C"},
				},
			}},
		}},
	}
	xlsxBytes, err := rep.XLSX()
	if err != nil {
		t.Fatalf("XLSX(): %v", err)
	}
	entries := readZipEntries(t, xlsxBytes)

	// Summary sheet must NEVER contain NaN or Inf values.
	s1 := entries["xl/worksheets/sheet1.xml"]
	if strings.Contains(s1, "NaN") || strings.Contains(s1, "Inf") {
		t.Errorf("XLSX summary sheet emitted NaN/Inf:\n%s", s1)
	}

	// Table sheet must trim the colliding span so merges never overlap (only B1:B2, NOT A2:B2).
	type xlMerge struct {
		Ref string `xml:"ref,attr"`
	}
	type xlSheet struct {
		Merges []xlMerge `xml:"mergeCells>mergeCell"`
	}
	var sh2 xlSheet
	if err := xml.Unmarshal([]byte(entries["xl/worksheets/sheet2.xml"]), &sh2); err != nil {
		t.Fatal(err)
	}
	if len(sh2.Merges) != 1 || sh2.Merges[0].Ref != "B1:B2" {
		t.Errorf("overlapping merges not trimmed: got %+v, want [B1:B2]", sh2.Merges)
	}
}

func TestAuditMarkdownCodeSpanAndPipeEscaping(t *testing.T) {
	// 1. Dynamic CommonMark backtick fence for barcodes with backticks & newlines.
	rep := &ScanConvertReport{
		TotalPages: 1,
		Pages: []PageConvertReport{{
			Page: 0,
			Barcodes: []ConvertedBarcode{
				{Format: "QR", Value: "`evil``\n[link](https://bad)", X: 10, Y: 20, W: 50, H: 60},
			},
		}},
	}
	md := rep.Markdown()
	wantSpan := "``` `evil`` [link](https://bad) ```"
	if !strings.Contains(md, wantSpan) {
		t.Errorf("Markdown() barcode code span mismatch:\ngot:  %s\nwant: %s", md, wantSpan)
	}
	chunks := rep.RAGChunks(RAGChunkOptions{})
	if len(chunks) != 1 || !strings.Contains(chunks[0].Markdown, wantSpan) {
		t.Errorf("RAG barcode Markdown mismatch: %+v", chunks)
	}

	// 2. escapeMarkdownTableCell preserves A|B -> A\|B and properly escapes foo\|bar -> foo\\\|bar.
	cases := []struct {
		in, want string
	}{
		{`Top "A|B" tier`, `Top "A\|B" tier`},
		{`foo\|bar`, `foo\\\|bar`},
		{`foo\\|bar`, `foo\\\\\|bar`},
		{`foo\|`, `foo\\\|`},
		{`C:\Users\Alice`, `C:\Users\Alice`},
	}
	for _, tc := range cases {
		if got := escapeMarkdownTableCell(tc.in); got != tc.want {
			t.Errorf("escapeMarkdownTableCell(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestAuditEPUBFootnoteIDsValidNCName(t *testing.T) {
	ncNameRe := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]*$`)
	markers := []string{"1", "12", "*", "**", "†", "‡", "§", "[1]"}
	seen := make(map[string]string)
	for _, m := range markers {
		id := htmlFootnoteAnchorID(1, m)
		if !ncNameRe.MatchString(id) {
			t.Errorf("htmlFootnoteAnchorID(1, %q) = %q is NOT a valid XML NCName/xs:ID", m, id)
		}
		if prev, dup := seen[id]; dup {
			t.Errorf("footnote ID collision between %q and %q -> %q", prev, m, id)
		}
		seen[id] = m
	}

	// End-to-end EPUB check with symbolic footnotes (* and †).
	rep := &ScanConvertReport{
		TotalPages: 1,
		Pages: []PageConvertReport{{
			Page: 0,
			Blocks: []ConvertedBlock{
				{Role: "P", Text: "Revenue grew* after merger†.", X: 72, Y: 100, W: 300, H: 16},
			},
			Footnotes: []ConvertedFootnote{
				{Marker: "*", Text: "Unaudited estimate.", BlockIndex: -1},
				{Marker: "†", Text: "Closed in Q4.", BlockIndex: -1},
			},
		}},
	}
	epubBytes, err := rep.EPUB()
	if err != nil {
		t.Fatalf("EPUB(): %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(epubBytes), int64(len(epubBytes)))
	if err != nil {
		t.Fatal(err)
	}
	var p1 string
	for _, f := range zr.File {
		if f.Name == "OEBPS/page1.xhtml" {
			rc, _ := f.Open()
			raw, _ := io.ReadAll(rc)
			_ = rc.Close()
			p1 = string(raw)
		}
	}
	assertValidXMLDocument(t, "OEBPS/page1.xhtml", p1)
	for _, m := range []string{"*", "†"} {
		id := htmlFootnoteAnchorID(1, m)
		if !strings.Contains(p1, `href="#`+id+`"`) || !strings.Contains(p1, `id="`+id+`"`) {
			t.Errorf("EPUB page1.xhtml missing matching sanitized href/id %q:\n%s", id, p1)
		}
	}
}

func TestAuditRAGBBoxDOCXCaptionsPPrAndSpanGridCap(t *testing.T) {
	// 1. RAGChunk.BBox for barcode and formula uses [X, Y, W, H].
	rep := &ScanConvertReport{
		TotalPages: 1,
		Pages: []PageConvertReport{{
			Page: 0,
			Barcodes: []ConvertedBarcode{
				{Format: "CODE128", Value: "12345", X: 100, Y: 200, W: 80, H: 30},
			},
			Formulas: []ConvertedFormula{
				{Text: "x^2", LaTeX: "x^2", X: 50, Y: 300, W: 120, H: 24},
			},
		}},
	}
	chunks := rep.RAGChunks(RAGChunkOptions{})
	if len(chunks) != 2 {
		t.Fatalf("expected 2 RAG chunks, got %d", len(chunks))
	}
	if chunks[0].Role != "barcode" || chunks[0].BBox != [4]float64{100, 200, 80, 30} {
		t.Errorf("barcode chunk BBox = %v, want [100 200 80 30]", chunks[0].BBox)
	}
	if chunks[1].Role != "formula" || chunks[1].BBox != [4]float64{50, 300, 120, 24} {
		t.Errorf("formula chunk BBox = %v, want [50 300 120 24]", chunks[1].BBox)
	}

	// 2. DOCX linked figure caption is emitted once (not duplicated), and <w:spacing> precedes <w:jc>.
	figPNG := mustEncodeTestPNG(t, 32, 24, color.NRGBA{R: 40, G: 90, B: 180, A: 255})
	capRep := &ScanConvertReport{
		TotalPages: 1,
		Pages: []PageConvertReport{{
			Page: 0,
			Blocks: []ConvertedBlock{
				{Role: "P", Text: "Intro paragraph.", X: 72, Y: 60, W: 300, H: 14},
				{Role: "Caption", Text: "Figure 1: Unique quarterly chart", X: 72, Y: 250, W: 240, H: 12},
			},
			FiguresDetail: []ConvertedFigure{{
				Page: 0, Index: 0, X: 72, Y: 100, W: 200, H: 140,
				Caption: "Figure 1: Unique quarterly chart",
				PNG:     figPNG,
			}},
			Captions: []ConvertedCaption{{
				Kind: "figure", BlockIndex: 1, TargetIndex: 0,
				Text: "Figure 1: Unique quarterly chart",
			}},
		}},
	}
	docxBytes, err := capRep.DOCX()
	if err != nil {
		t.Fatalf("DOCX(): %v", err)
	}
	docXML := readZipEntries(t, docxBytes)["word/document.xml"]
	if cnt := strings.Count(docXML, "Unique quarterly chart"); cnt != 1 {
		// Note: descr attribute also gets Caption when AltText is empty, so check <w:t> text count!
		tCount := strings.Count(docXML, ">Figure 1: Unique quarterly chart</w:t>")
		if tCount != 1 {
			t.Errorf("DOCX duplicated figure caption in <w:t> (%d times, total occurrences %d):\n%s", tCount, cnt, docXML)
		}
	}
	// Check OOXML <w:pPr> child order: <w:spacing> before <w:jc> and <w:keepNext/> before <w:jc>.
	figXML := buildDOCXFigureParagraphXML(docxMediaItem{
		RelID: "rId4", FileName: "fig.png", WidthPt: 100, HeightPt: 80, Caption: "Cap",
	}, 1)
	if !strings.Contains(figXML, `<w:pPr><w:keepNext/><w:jc w:val="center"/></w:pPr>`) {
		t.Errorf("image <w:pPr> order wrong (want keepNext before jc):\n%s", figXML)
	}
	if !strings.Contains(figXML, `<w:pPr><w:spacing w:before="40" w:after="120"/><w:jc w:val="center"/></w:pPr>`) {
		t.Errorf("caption <w:pPr> order wrong (want spacing before jc):\n%s", figXML)
	}

	// 3. Oversized TableCellSpan grid (> 1_000_000 cells) capped cleanly in DOCX, XLSX, and HTML.
	hugeSpans := []TableCellSpan{
		{Row: 2000, Col: 2000, RowSpan: 1, ColSpan: 1, Text: "huge"},
	}
	if nr, nc, _, _ := planDOCXTableGrid(ConvertedTable{Spans: hugeSpans}); nr != 0 || nc != 0 {
		t.Errorf("planDOCXTableGrid did not reject 4M-cell span grid: (%d, %d)", nr, nc)
	}
	sst := newXLSXSharedStrings()
	if shXML := buildXLSXTableSheetXML(xlsxTableSpec{spans: hugeSpans}, sst); strings.Contains(shXML, "<row ") {
		t.Errorf("buildXLSXTableSheetXML did not reject 4M-cell span grid: %s", shXML)
	}
	if h := formatHTMLTableFromSpans(hugeSpans, nil); h != "" {
		t.Errorf("formatHTMLTableFromSpans did not reject 4M-cell span grid: %q", h)
	}
}
