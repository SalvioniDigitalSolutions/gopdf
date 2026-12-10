package gopdf

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"math"
	"path/filepath"
	"testing"
	"time"
)

// ============================================================================
// 1. PDF Functions & PostScript Calculator (function.go, function_calc.go)
// ============================================================================

func TestAuditFunctionCyclicStitchingAndDepth(t *testing.T) {
	// Direct self-referential stitching function via indirect Ref.
	r := &Reader{
		cache: map[int]any{
			10: Dict{
				"FunctionType": int64(3),
				"Domain":       Array{0.0, 1.0},
				"Functions":    Array{Ref{Num: 10, Gen: 0}},
				"Bounds":       Array{},
				"Encode":       Array{0.0, 1.0},
			},
			// Mutual 2-cycle: 11 -> 12 -> 11.
			11: Dict{
				"FunctionType": int64(3),
				"Domain":       Array{0.0, 1.0},
				"Functions":    Array{Ref{Num: 12, Gen: 0}},
				"Bounds":       Array{},
				"Encode":       Array{0.0, 1.0},
			},
			12: Dict{
				"FunctionType": int64(3),
				"Domain":       Array{0.0, 1.0},
				"Functions":    Array{Ref{Num: 11, Gen: 0}},
				"Bounds":       Array{},
				"Encode":       Array{0.0, 1.0},
			},
			// Valid shared leaf reused in a DAG (must succeed).
			20: Dict{
				"FunctionType": int64(2),
				"Domain":       Array{0.0, 1.0},
				"C0":           Array{0.0},
				"C1":           Array{1.0},
				"N":            1.0,
			},
		},
	}

	if fn := loadFunction(r, Ref{Num: 10, Gen: 0}); fn != nil {
		t.Fatal("expected nil for self-referential stitching function")
	}
	if fn := loadFunction(r, Ref{Num: 11, Gen: 0}); fn != nil {
		t.Fatal("expected nil for mutually cyclic stitching functions")
	}

	// Valid DAG: same indirect function referenced twice as siblings.
	dag := Array{Ref{Num: 20, Gen: 0}, Ref{Num: 20, Gen: 0}}
	fn := loadFunction(r, dag)
	if fn == nil {
		t.Fatal("expected non-nil for valid DAG reusing indirect function")
	}
	got := fn.eval(0.5)
	if len(got) != 2 || math.Abs(got[0]-0.5) > 1e-6 || math.Abs(got[1]-0.5) > 1e-6 {
		t.Fatalf("DAG eval(0.5) = %v, want [0.5 0.5]", got)
	}

	// Direct array nesting deeper than maxFunctionDepth (24).
	deep := any(Dict{
		"FunctionType": int64(2),
		"Domain":       Array{0.0, 1.0},
		"C0":           Array{0.0},
		"C1":           Array{1.0},
		"N":            1.0,
	})
	for i := 0; i < 30; i++ {
		deep = Array{deep}
	}
	if fn := loadFunction(r, deep); fn != nil {
		t.Fatal("expected nil for function nested deeper than maxFunctionDepth")
	}
}

func TestAuditFunctionNaNInfAndSampledOOM(t *testing.T) {
	// Exponential with NaN, Inf, and negative exponent at t=0.
	expNeg := &exponential{c0: []float64{0.2, 0.5}, c1: []float64{0.2, 1.0}, n: -1, d0: 0, d1: 1}
	for _, x := range []float64{0, math.NaN(), math.Inf(1), math.Inf(-1)} {
		out := expNeg.eval(x)
		for i, v := range out {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Fatalf("exponential.eval(%v)[%d] = %v, want finite", x, i, v)
			}
		}
	}

	// Sampled function evaluated on NaN / Inf and malformed NaN encode bounds.
	smp := &sampled{
		samples: []float64{0.0, 1.0},
		nOut:    1,
		sizes:   []int{2},
		domain:  []float64{0, 1},
		encode:  []float64{0, 1},
		decode:  []float64{0, 1},
		rng:     []float64{0, 1},
	}
	for _, x := range []float64{math.NaN(), math.Inf(-1), math.Inf(1)} {
		out := smp.evalN([]float64{x})
		if len(out) != 1 || math.IsNaN(out[0]) || math.IsInf(out[0], 0) {
			t.Fatalf("sampled.evalN(%v) = %v, want finite", x, out)
		}
	}
	smpBadEnc := &sampled{
		samples: []float64{0.0, 1.0},
		nOut:    1,
		sizes:   []int{2},
		domain:  []float64{0, 1},
		encode:  []float64{math.NaN(), math.NaN()},
		decode:  []float64{0, 1},
		rng:     []float64{0, 1},
	}
	if out := smpBadEnc.evalN([]float64{0.5}); len(out) != 1 || math.IsNaN(out[0]) {
		t.Fatalf("sampled with NaN encode returned %v", out)
	}

	r := &Reader{}
	// Overflowing Size product must return nil without panic or OOM.
	stmOverflow := &rawStream{
		dict: Dict{
			"FunctionType":  int64(0),
			"Domain":        Array{0.0, 1.0, 0.0, 1.0},
			"Range":         Array{0.0, 1.0},
			"Size":          Array{int64(1 << 20), int64(1 << 20)},
			"BitsPerSample": int64(8),
		},
		data: []byte{0},
	}
	if loadFunctionDict(r, stmOverflow.dict, stmOverflow) != nil {
		t.Fatal("expected nil for overflowing sampled Size product")
	}

	// Invalid BitsPerSample must be rejected.
	for _, badBPS := range []int64{0, -8, 3, 5, 7, 17, 64} {
		stm := &rawStream{
			dict: Dict{
				"FunctionType":  int64(0),
				"Domain":        Array{0.0, 1.0},
				"Range":         Array{0.0, 1.0},
				"Size":          Array{int64(2)},
				"BitsPerSample": badBPS,
			},
			data: make([]byte, 32),
		}
		if loadFunctionDict(r, stm.dict, stm) != nil {
			t.Fatalf("expected nil for invalid BitsPerSample %d", badBPS)
		}
	}

	// Truncated sampled stream declaring 10M samples from 1 byte must be rejected before allocation.
	stmTrunc := &rawStream{
		dict: Dict{
			"FunctionType":  int64(0),
			"Domain":        Array{0.0, 1.0, 0.0, 1.0},
			"Range":         Array{0.0, 1.0},
			"Size":          Array{int64(10000), int64(1000)},
			"BitsPerSample": int64(8),
		},
		data: []byte{0x7F},
	}
	if loadFunctionDict(r, stmTrunc.dict, stmTrunc) != nil {
		t.Fatal("expected nil for truncated 10M-sample stream")
	}
}

func TestAuditCalculatorInt32DemotionAndStackBounds(t *testing.T) {
	// abs(-2147483648) and neg(-2147483648) exceed MaxInt32 and must be demoted to calcReal,
	// so integer-only operators like copy / index / roll / idiv reject them cleanly.
	for _, prog := range []string{
		"{ pop -2147483648 abs copy }",
		"{ pop -2147483648 neg copy }",
		"{ pop -2147483648 abs index }",
		"{ pop 1 -2147483648 neg roll }",
		"{ pop -2147483648 -1 idiv }",
	} {
		steps, ok := compileCalculator([]byte(prog))
		if !ok {
			t.Fatalf("program %q failed to compile", prog)
		}
		m := &calcMachine{stack: []calcValue{{0, calcReal}}}
		if m.run(steps) {
			t.Errorf("program %q unexpectedly succeeded", prog)
		}
	}

	// Direct check that abs/neg of MinInt32 produce calcReal with exact magnitude 2147483648.
	for _, op := range []string{"abs", "neg"} {
		m := &calcMachine{stack: []calcValue{{float64(math.MinInt32), calcInt}}}
		if !m.apply(op) {
			t.Fatalf("%s on MinInt32 failed", op)
		}
		if len(m.stack) != 1 || m.stack[0].kind != calcReal || m.stack[0].v != float64(1<<31) {
			t.Fatalf("%s(MinInt32) = %+v, want {v:%v kind:calcReal}", op, m.stack, float64(1<<31))
		}
	}

	// Large int64 values on stack must fail copy/index/roll via int64 comparison without cast wrap.
	big := float64(int64(1) << 32)
	for _, op := range []string{"copy", "index"} {
		m := &calcMachine{stack: []calcValue{{1, calcInt}, {big, calcInt}}}
		if m.apply(op) {
			t.Errorf("%s with 1<<32 unexpectedly succeeded", op)
		}
	}
	mRoll := &calcMachine{stack: []calcValue{{1, calcInt}, {big, calcInt}, {1, calcInt}}}
	if mRoll.apply("roll") {
		t.Error("roll with n=1<<32 unexpectedly succeeded")
	}
}

// ============================================================================
// 2. clamp01 & ICC Engine (page.go, icc.go)
// ============================================================================

func TestAuditClamp01AndICCNaNAndOverflow(t *testing.T) {
	if v := clamp01(math.NaN()); v != 0 {
		t.Fatalf("clamp01(NaN) = %v, want 0", v)
	}
	if v := clamp01(math.Inf(-1)); v != 0 {
		t.Fatalf("clamp01(-Inf) = %v, want 0", v)
	}
	if v := clamp01(math.Inf(1)); v != 1 {
		t.Fatalf("clamp01(+Inf) = %v, want 1", v)
	}

	curve := &iccCurve{kind: iccCurveTable, table: []float64{0.1, 0.5, 0.9}}
	if v := curve.eval(math.NaN()); math.IsNaN(v) || v != 0.1 {
		t.Fatalf("iccCurve.eval(NaN) = %v, want 0.1", v)
	}

	lut := &iccLUT{
		inCh:       3,
		outCh:      3,
		grid:       []int{2, 2, 2},
		clut:       make([]float64, 2*2*2*3),
		clutStride: []int{4, 2, 1},
	}
	out := lut.interpCLUT([]float64{math.NaN(), math.Inf(-1), math.Inf(1)})
	for i, v := range out {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("interpCLUT(NaN/Inf)[%d] = %v", i, v)
		}
	}

	// mAB tag with near-MaxInt32 matOff and clutOff must not wrap or panic.
	mab := make([]byte, 64)
	copy(mab[0:4], "mAB ")
	mab[8] = 3                                         // inCh
	mab[9] = 3                                         // outCh
	binary.BigEndian.PutUint32(mab[16:20], 0x7FFFFFF0) // matOff
	if _, err := parseICCMAB(mab); err == nil {
		t.Fatal("expected error for overflowing mAB matOff")
	}
	binary.BigEndian.PutUint32(mab[16:20], 0)
	binary.BigEndian.PutUint32(mab[24:28], 0x7FFFFFF0) // clutOff
	if _, err := parseICCMAB(mab); err == nil {
		t.Fatal("expected error for overflowing mAB clutOff")
	}
	binary.BigEndian.PutUint32(mab[24:28], 0)
	binary.BigEndian.PutUint32(mab[28:32], 0xFFFFFFF0) // aOff
	if _, err := parseICCMAB(mab); err == nil {
		t.Fatal("expected error for overflowing mAB aOff")
	}
}

// ============================================================================
// 3. Fonts: Type 1, CFF, SystemFonts (glyph_type1.go, glyph_cff.go, cff.go, glyph_substitute.go)
// ============================================================================

func TestAuditType1OverflowAndMalformed(t *testing.T) {
	// PFB header with segment length 0xFFFFFFFF and 0x7FFFFFFF must clamp safely.
	for _, segLen := range []uint32{0xFFFFFFFF, 0x7FFFFFFF} {
		var pfb []byte
		pfb = append(pfb, 0x80, 1)
		pfb = binary.LittleEndian.AppendUint32(pfb, segLen)
		pfb = append(pfb, []byte("%!PS-AdobeFont-1.0\n")...)
		splitType1Segments(pfb, 0, 0)
	}

	// /Subrs and /CharStrings declaring huge nbytes must break cleanly without slice-bounds panic.
	for _, nstr := range []string{"2147483647", "9223372036854775807"} {
		plain := []byte("/Subrs 2 array\ndup 0 " + nstr + " RD x ND\n/CharStrings 1 dict dup begin\n/A " + nstr + " RD y ND\nend\n")
		out := &type1Outlines{nameToGID: make(map[string]uint16)}
		if err := parseType1Private(plain, out); err != nil {
			t.Fatalf("parseType1Private(%s) unexpected error: %v", nstr, err)
		}
	}
}

func TestAuditCFFFDSelectDoSAndOverflow(t *testing.T) {
	// Non-monotonic Format 3 FDSelect (O(N^2) DoS vector) must be rejected immediately.
	const nRanges = 2000
	var bad []byte
	bad = append(bad, 3) // format 3
	bad = binary.BigEndian.AppendUint16(bad, nRanges)
	for i := 0; i < nRanges; i++ {
		bad = binary.BigEndian.AppendUint16(bad, 0) // first=0 repeatedly!
		bad = append(bad, 0)                        // fd=0
	}
	bad = binary.BigEndian.AppendUint16(bad, 1000) // sentinel
	if got := parseFDSelect(bad, 0, 1000); got != nil {
		t.Fatal("expected nil for overlapping/non-monotonic Format 3 FDSelect")
	}

	// Sentinel > nGlyphs must be rejected.
	var badSent []byte
	badSent = append(badSent, 3)
	badSent = binary.BigEndian.AppendUint16(badSent, 1)
	badSent = binary.BigEndian.AppendUint16(badSent, 0)
	badSent = append(badSent, 0)
	badSent = binary.BigEndian.AppendUint16(badSent, 50)
	if got := parseFDSelect(badSent, 0, 10); got != nil {
		t.Fatal("expected nil for Format 3 FDSelect sentinel > nGlyphs")
	}

	// Valid strictly monotonic Format 3 must succeed.
	var good []byte
	good = append(good, 3)
	good = binary.BigEndian.AppendUint16(good, 2)
	good = binary.BigEndian.AppendUint16(good, 0)
	good = append(good, 1)
	good = binary.BigEndian.AppendUint16(good, 3)
	good = append(good, 2)
	good = binary.BigEndian.AppendUint16(good, 5)
	got := parseFDSelect(good, 0, 5)
	want := []uint8{1, 1, 1, 2, 2}
	if len(got) != len(want) {
		t.Fatalf("valid Format 3 FDSelect len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("FDSelect[%d] = %d, want %d", i, got[i], want[i])
		}
	}

	// parseCFFIndex with huge 4-byte offset must return errCFF, not overflow.
	idxBuf := []byte{
		0, 1, // count = 1
		4,          // offSize = 4
		0, 0, 0, 1, // off[0] = 1
		0x7F, 0xFF, 0xFF, 0xFF, // off[1] = MaxInt32
		0, 0,
	}
	if _, err := parseCFFIndex(idxBuf, 0); err == nil {
		t.Fatal("expected error for overflowing CFF INDEX offset")
	}

	// readPrivate with huge size must fail safely.
	owner := []cffDictEntry{{op: 18, values: []int{math.MaxInt, 4}}}
	if subrs, _, _ := readPrivate(make([]byte, 32), owner); subrs != nil {
		t.Fatal("expected nil subrs for overflowing readPrivate size")
	}
}

func TestAuditCFFFlexGeometry(t *testing.T) {
	// Helper to encode a Type 2 integer into charstring bytes.
	encInt := func(v int) []byte {
		if v >= -107 && v <= 107 {
			return []byte{byte(v + 139)}
		}
		var b [3]byte
		b[0] = 28
		binary.BigEndian.PutUint16(b[1:], uint16(int16(v)))
		return b[:]
	}
	buildCS := func(nums []int, escOp byte) []byte {
		var cs []byte
		// Start with rmoveto (100, 200)
		cs = append(cs, encInt(100)...)
		cs = append(cs, encInt(200)...)
		cs = append(cs, 21) // rmoveto
		for _, n := range nums {
			cs = append(cs, encInt(n)...)
		}
		cs = append(cs, 12, escOp)
		cs = append(cs, 14) // endchar
		return cs
	}

	// hflex1: start at (100, 200), dy1=10, dy2=20, dy5=-15 -> final Y must return to y0=200.
	// dx1=10, dy1=10, dx2=20, dy2=20, dx3=30, dx4=30, dx5=20, dy5=-15, dx6=10
	csHFlex1 := buildCS([]int{10, 10, 20, 20, 30, 30, 20, -15, 10}, 0x24)
	r1 := &type2Run{font: &cffOutlines{}}
	r1.exec(csHFlex1, 0)
	if math.Abs(r1.x-220) > 1e-6 || math.Abs(r1.y-200) > 1e-6 {
		t.Fatalf("hflex1 endpoint = (%v, %v), want (220, 200)", r1.x, r1.y)
	}

	// flex1 horizontal (|dx|=100 > |dy|=10): d6=25 is dx6, final Y returns to y0=200.
	csFlex1H := buildCS([]int{20, 5, 20, 5, 20, 0, 20, 0, 20, 0, 25}, 0x25)
	r2 := &type2Run{font: &cffOutlines{}}
	r2.exec(csFlex1H, 0)
	if math.Abs(r2.x-225) > 1e-6 || math.Abs(r2.y-200) > 1e-6 {
		t.Fatalf("flex1 horizontal endpoint = (%v, %v), want (225, 200)", r2.x, r2.y)
	}

	// flex1 vertical (|dx|=10 <= |dy|=100): d6=25 is dy6, final X returns to x0=100.
	csFlex1V := buildCS([]int{5, 20, 5, 20, 0, 20, 0, 20, 0, 20, 25}, 0x25)
	r3 := &type2Run{font: &cffOutlines{}}
	r3.exec(csFlex1V, 0)
	if math.Abs(r3.x-100) > 1e-6 || math.Abs(r3.y-325) > 1e-6 {
		t.Fatalf("flex1 vertical endpoint = (%v, %v), want (100, 325)", r3.x, r3.y)
	}
}

func TestAuditSystemFontsDedupAndWindowsDirs(t *testing.T) {
	t.Setenv("WINDIR", "/custom/win")
	t.Setenv("LOCALAPPDATA", "/custom/local")
	dirs := systemFontDirs()
	wantWin := filepath.Join("/custom/win", "Fonts")
	wantLocal := filepath.Join("/custom/local", "Microsoft", "Windows", "Fonts")
	foundWin, foundLocal := false, false
	for _, d := range dirs {
		if d == wantWin {
			foundWin = true
		}
		if d == wantLocal {
			foundLocal = true
		}
	}
	if !foundWin || !foundLocal {
		t.Fatalf("systemFontDirs() = %v, want %q and %q", dirs, wantWin, wantLocal)
	}

	// Empty WINDIR falls back to C:\Windows\Fonts.
	t.Setenv("WINDIR", "")
	dirsDef := systemFontDirs()
	foundDef := false
	for _, d := range dirsDef {
		if d == `C:\Windows\Fonts` {
			foundDef = true
		}
	}
	if !foundDef {
		t.Fatalf("systemFontDirs() missing default Windows fonts dir: %v", dirsDef)
	}

	// Deduplication: two different requests mapping to the same fallback font share backing bytes.
	sub := SystemFonts()
	b1 := sub(FontRequest{BaseFont: "NonExistentAuditFamilyAlpha"})
	b2 := sub(FontRequest{BaseFont: "NonExistentAuditFamilyBeta"})
	if len(b1) > 0 && len(b2) > 0 && &b1[0] != &b2[0] {
		t.Fatal("SystemFonts() did not deduplicate identical font file bytes across requests")
	}
}

// ============================================================================
// 4. Image Extract & JBIG2 (image_extract.go, image_jbig2.go, image_jbig2_halftone.go)
// ============================================================================

func TestAuditSoftMaskDimensionCap(t *testing.T) {
	base := image.NewNRGBA(image.Rect(0, 0, 65536, 1))
	mask := image.NewGray(image.Rect(0, 0, 1, 65536))
	out := applySoftMaskWithMatte(base, mask, [3]float64{}, false)
	if out.Bounds().Dx() != 65536 || out.Bounds().Dy() != 1 {
		t.Fatalf("applySoftMaskWithMatte bounds = %v, want 65536x1", out.Bounds())
	}
}

func TestAuditDCTDecodeDimensionBomb(t *testing.T) {
	// Minimal JPEG stream with SOI + SOF0 declaring 30000 x 30000 (900M pixels > 1<<28).
	jpg := []byte{
		0xFF, 0xD8, // SOI
		0xFF, 0xC0, 0x00, 0x0B, // SOF0, len=11
		8,          // precision
		0x75, 0x30, // height = 30000
		0x75, 0x30, // width = 30000
		1,          // 1 component
		1, 0x11, 0, // comp 1
		0xFF, 0xD9, // EOI
	}
	im := ImageRef{
		r:      &Reader{},
		Width:  30000,
		Height: 30000,
		stream: &rawStream{
			dict: Dict{"Filter": Name("DCTDecode"), "Width": int64(30000), "Height": int64(30000)},
			data: jpg,
		},
	}
	if _, err := im.Decode(); err == nil {
		t.Fatal("expected error for 30000x30000 DCTDecode bomb")
	}
}

func TestAuditFromSamplesTruncatedAndDeviceNCap(t *testing.T) {
	// Huge 16384x16384 raw image with 0-byte sample stream must fail before allocating 1 GB.
	im := ImageRef{
		r:                &Reader{},
		Width:            16384,
		Height:           16384,
		BitsPerComponent: 8,
		ColorSpace:       "DeviceRGB",
		stream:           &rawStream{dict: Dict{"ColorSpace": Name("DeviceRGB")}},
	}
	if _, err := im.fromSamples(nil); err == nil {
		t.Fatal("expected error for 0-byte 16384x16384 RGB stream")
	}

	// ImageMask 16384x16384 with 0-byte stream.
	imMask := ImageRef{
		r:                &Reader{},
		Width:            16384,
		Height:           16384,
		BitsPerComponent: 1,
		ColorSpace:       "ImageMask",
		stream:           &rawStream{dict: Dict{"ImageMask": true}},
	}
	if _, err := imMask.fromSamples(nil); err == nil {
		t.Fatal("expected error for 0-byte 16384x16384 ImageMask stream")
	}

	// DeviceN with > 32 components must be rejected.
	names := make(Array, 40)
	for i := range names {
		names[i] = Name("Ink")
	}
	imDevN := ImageRef{
		r:      &Reader{},
		Width:  2,
		Height: 2,
		stream: &rawStream{dict: Dict{"ColorSpace": Array{Name("DeviceN"), names, Name("DeviceGray"), Dict{}}}},
	}
	if _, _, _, err := imDevN.colorSpaceInfo(); err == nil {
		t.Fatal("expected error for 40-component DeviceN color space")
	}
}

func TestAuditJBIG2GlobalsCycleAndOverflows(t *testing.T) {
	// Self-referential DecodeParms array must not overflow stack.
	r := &Reader{
		cache: map[int]any{
			10: Array{Ref{Num: 10, Gen: 0}},
		},
	}
	if g := jbig2Globals(r, Ref{Num: 10, Gen: 0}); g != nil {
		t.Fatalf("expected nil for cyclic jbig2Globals, got %d bytes", len(g))
	}

	// Deeply nested direct DecodeParms arrays (> maxJBIG2GlobalsDepth).
	deep := any(Dict{})
	for i := 0; i < 12; i++ {
		deep = Array{deep}
	}
	if g := jbig2Globals(r, deep); g != nil {
		t.Fatal("expected nil for deeply nested jbig2Globals")
	}

	// Empty JBIG2 stream claiming 16384x16384 must fail BEFORE allocating 268 MB bitmap.
	if _, err := decodeJBIG2(nil, nil, 16384, 16384); err == nil {
		t.Fatal("expected error for empty 16384x16384 JBIG2 stream")
	}

	// Long-form reference count claiming 500,000 refs on a 20-byte stream must fail before allocating refers slice.
	segLongRef := make([]byte, 20)
	binary.BigEndian.PutUint32(segLongRef[0:4], 1)          // segNum
	segLongRef[4] = 38                                      // immediate generic region
	binary.BigEndian.PutUint32(segLongRef[5:9], 0xE0080000) // count = 7 (long form) | 524288
	if _, err := parseJBIG2Segments(segLongRef); err == nil {
		t.Fatal("expected error for truncated long-form referred segments")
	}

	// Segment length = 0x7FFFFFFF must fail without 32-bit wrap.
	segBigLen := make([]byte, 16)
	binary.BigEndian.PutUint32(segBigLen[0:4], 1)
	segBigLen[4] = 38
	segBigLen[5] = 0 // 0 refs
	segBigLen[6] = 1 // page assoc
	binary.BigEndian.PutUint32(segBigLen[7:11], 0x7FFFFFFF)
	if _, err := parseJBIG2Segments(segBigLen); err == nil {
		t.Fatal("expected error for overflowing JBIG2 segment length")
	}

	// sideFits must enforce absolute ceiling 1<<26 even when page is 16384x16384 (1<<28).
	dec := &jbig2Decoder{page: &bitmap{w: 16384, h: 16384}}
	if dec.sideFits(32768, 32768) {
		t.Fatal("sideFits(32768, 32768) returned true; expected cap at 1<<26")
	}
	if !dec.sideFits(4096, 4096) {
		t.Fatal("sideFits(4096, 4096) unexpectedly returned false")
	}
}

// ============================================================================
// 5. TIFF, PNG, JPEG (scan_tiff.go)
// ============================================================================

// buildMinimalAuditTIFF builds a minimal classic little-endian TIFF with given IFD tag values.
func buildMinimalAuditTIFF(ifds []map[uint16]uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{'I', 'I', 42, 0})
	buf.Write(make([]byte, 4)) // first IFD offset patched below
	ifdOffsets := make([]uint32, len(ifds))
	for idx, tags := range ifds {
		ifdOffsets[idx] = uint32(buf.Len())
		// Collect sorted tags.
		var keys []uint16
		for k := range tags {
			keys = append(keys, k)
		}
		for i := 0; i < len(keys); i++ {
			for j := i + 1; j < len(keys); j++ {
				if keys[j] < keys[i] {
					keys[i], keys[j] = keys[j], keys[i]
				}
			}
		}
		var n [2]byte
		binary.LittleEndian.PutUint16(n[:], uint16(len(keys)))
		buf.Write(n[:])
		for _, k := range keys {
			var ent [12]byte
			binary.LittleEndian.PutUint16(ent[0:2], k)
			binary.LittleEndian.PutUint16(ent[2:4], 4) // LONG
			binary.LittleEndian.PutUint32(ent[4:8], 1) // count=1
			binary.LittleEndian.PutUint32(ent[8:12], tags[k])
			buf.Write(ent[:])
		}
		buf.Write(make([]byte, 4)) // next IFD offset patched below
	}
	out := buf.Bytes()
	binary.LittleEndian.PutUint32(out[4:8], ifdOffsets[0])
	for i := 0; i+1 < len(ifds); i++ {
		nextPos := int(ifdOffsets[i]) + 2 + len(ifds[i])*12
		binary.LittleEndian.PutUint32(out[nextPos:nextPos+4], ifdOffsets[i+1])
	}
	return out
}

func TestAuditTIFFTileBombPreValidationAndMultiPageBudget(t *testing.T) {
	// Uncapped TileWidth/TileLength bomb (65535 x 65535) on small 16x16 image.
	tileBomb := buildMinimalAuditTIFF([]map[uint16]uint32{{
		tiffTagImageWidth:     16,
		tiffTagImageLength:    16,
		tiffTagBitsPerSample:  1,
		tiffTagCompression:    tiffCompCCITTG4,
		tiffTagTileWidth:      65535,
		tiffTagTileLength:     65535,
		tiffTagTileOffsets:    0,
		tiffTagTileByteCounts: 4,
	}})
	if _, _, err := decodeTIFFPages(tileBomb); err == nil {
		t.Fatal("expected error for 65535x65535 TIFF tile bomb")
	}

	// Large 16384x16384 TIFF with out-of-bounds strip offset must fail BEFORE allocating 1 GB dst.
	oobStrip := buildMinimalAuditTIFF([]map[uint16]uint32{{
		tiffTagImageWidth:      16384,
		tiffTagImageLength:     16384,
		tiffTagBitsPerSample:   8,
		tiffTagCompression:     tiffCompNone,
		tiffTagStripOffsets:    999999,
		tiffTagStripByteCounts: 100,
	}})
	if _, _, err := decodeTIFFPages(oobStrip); err == nil {
		t.Fatal("expected error for out-of-bounds strip offset on 16384x16384 TIFF")
	}

	// Cumulative multi-page pixel budget: 4 pages of 16000x16000 (256M px each = 1.02B > tiffMaxTotalPix).
	// Even with valid compressed strips or PackBits, budget must abort before allocating excess pages.
	ifds := make([]map[uint16]uint32, 4)
	for i := range ifds {
		ifds[i] = map[uint16]uint32{
			tiffTagImageWidth:      16000,
			tiffTagImageLength:     16000,
			tiffTagBitsPerSample:   8,
			tiffTagCompression:     tiffCompNone,
			tiffTagStripOffsets:    0,
			tiffTagStripByteCounts: 4,
		}
	}
	multiBomb := buildMinimalAuditTIFF(ifds)
	if _, _, err := decodeTIFFPages(multiBomb); err == nil {
		t.Fatal("expected error for multi-page TIFF pixel bomb")
	}

	// PNG IHDR bomb (30000x30000) rejected via png.DecodeConfig.
	var pngBomb bytes.Buffer
	pngBomb.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'})
	pngBomb.Write([]byte{0, 0, 0, 13, 'I', 'H', 'D', 'R'})
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], 30000)
	binary.BigEndian.PutUint32(ihdr[4:8], 30000)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB
	pngBomb.Write(ihdr[:])
	pngBomb.Write([]byte{0, 0, 0, 0}) // dummy CRC (DecodeConfig reads header first or fails CRC)
	if _, _, err := decodeImagePages(pngBomb.Bytes()); err == nil {
		t.Fatal("expected error for 30000x30000 PNG bomb")
	}

	// JPEG SOF0 bomb (30000x30000) rejected via jpeg.DecodeConfig.
	jpgBomb := []byte{
		0xFF, 0xD8,
		0xFF, 0xC0, 0x00, 0x0B,
		8, 0x75, 0x30, 0x75, 0x30,
		1, 1, 0x11, 0,
		0xFF, 0xD9,
	}
	if _, _, err := decodeImagePages(jpgBomb); err == nil {
		t.Fatal("expected error for 30000x30000 JPEG bomb")
	}

	// JPEG-in-TIFF chunk with oversized 30000x30000 SOF0 rejected by decodeTIFFJPEGChunk.
	if _, err := decodeTIFFJPEGChunk(nil, jpgBomb, tiffMaxDim, tiffMaxDim); err == nil {
		t.Fatal("expected error for 30000x30000 JPEG-in-TIFF chunk")
	}

	// Cumulative budget directly checked by decodeTIFFIFDWithCap.
	smallPage := buildMinimalAuditTIFF([]map[uint16]uint32{{
		tiffTagImageWidth:      10,
		tiffTagImageLength:     10,
		tiffTagBitsPerSample:   8,
		tiffTagCompression:     tiffCompNone,
		tiffTagStripOffsets:    0,
		tiffTagStripByteCounts: 100,
	}})
	entries, _, err := parseTIFFIFD(smallPage, binary.LittleEndian, 8)
	if err != nil {
		t.Fatalf("parseTIFFIFD: %v", err)
	}
	if _, _, err := decodeTIFFIFDWithCap(smallPage, binary.LittleEndian, entries, 50); err == nil {
		t.Fatal("expected error when 10x10 page exceeds remaining pixel budget of 50")
	}

	// extractPNGDPI with overflowing chunk length 0x7FFFFFFF / 0xFFFFFFFF must not panic.
	for _, clen := range []uint32{0x7FFFFFFF, 0xFFFFFFFF} {
		var p []byte
		p = append(p, 0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n')
		p = binary.BigEndian.AppendUint32(p, clen)
		p = append(p, 'p', 'H', 'Y', 's', 0, 0, 0, 0)
		if dpi := extractPNGDPI(p); dpi != 0 {
			t.Fatalf("extractPNGDPI(0x%X) = %v, want 0", clen, dpi)
		}
	}

	// BT.601 YCbCr -> RGB in tiffSamplesToNRGBA.
	r, g, b, a := tiffSamplesToNRGBA([4]uint16{255, 128, 128, 0}, 8, 3, tiffPhotoYCbCr, nil, false)
	if r != 255 || g != 255 || b != 255 || a != 255 {
		t.Fatalf("YCbCr white = (%d,%d,%d,%d), want (255,255,255,255)", r, g, b, a)
	}
	r, g, b, _ = tiffSamplesToNRGBA([4]uint16{0, 128, 128, 0}, 8, 3, tiffPhotoYCbCr, nil, false)
	if r != 0 || g != 0 || b != 0 {
		t.Fatalf("YCbCr black = (%d,%d,%d), want (0,0,0)", r, g, b)
	}
	// Red in BT.601: Y=76, Cb=85, Cr=255 -> R~254, G~0, B~0.
	r, g, b, _ = tiffSamplesToNRGBA([4]uint16{76, 85, 255, 0}, 8, 3, tiffPhotoYCbCr, nil, false)
	if r < 245 || g > 10 || b > 10 {
		t.Fatalf("YCbCr red = (%d,%d,%d), want ~(254,0,0)", r, g, b)
	}
}

// ============================================================================
// 6. GIF, PNM, BMP (scan_rasters_extra.go)
// ============================================================================

func buildMinimalMultiFrameGIF(w, h, nFrames int) []byte {
	var buf bytes.Buffer
	buf.WriteString("GIF89a")
	var lsd [7]byte
	binary.LittleEndian.PutUint16(lsd[0:2], uint16(w))
	binary.LittleEndian.PutUint16(lsd[2:4], uint16(h))
	lsd[4] = 0x80 // GCT with 2 colors
	buf.Write(lsd[:])
	buf.Write([]byte{0, 0, 0, 255, 255, 255}) // 2 RGB colors
	for i := 0; i < nFrames; i++ {
		var desc [10]byte
		desc[0] = 0x2C
		binary.LittleEndian.PutUint16(desc[5:7], 1) // 1x1 sub-frame
		binary.LittleEndian.PutUint16(desc[7:9], 1)
		buf.Write(desc[:])
		buf.Write([]byte{2, 2, 0x4C, 0x01, 0}) // minimal LZW 1x1 pixel + block terminator
	}
	buf.WriteByte(0x3B) // trailer
	return buf.Bytes()
}

func TestAuditGIFPNMBMPBombs(t *testing.T) {
	// GIF frame count bomb (300 frames > maxGIFFrames=256).
	gifManyFrames := buildMinimalMultiFrameGIF(4, 4, 300)
	if _, _, err := decodeGIFPages(gifManyFrames); err == nil {
		t.Fatal("expected error for 300-frame GIF")
	}

	// GIF aggregate canvas-pixel bomb (50 frames * 4000x4000 = 800M > 200M).
	gifBigCanvas := buildMinimalMultiFrameGIF(4000, 4000, 50)
	if _, _, err := decodeGIFPages(gifBigCanvas); err == nil {
		t.Fatal("expected error for 50-frame 4000x4000 GIF aggregate pixel bomb")
	}

	// Truncated PNM bombs (all 6 magic variants declaring 10000x10000 from tiny payload).
	for _, pnm := range []string{
		"P1 10000 10000\n0101",
		"P2 10000 10000 255\n0 1 2",
		"P3 10000 10000 255\n0 0 0",
		"P4 10000 10000\n\x00\x00",
		"P5 10000 10000 255\n\x00\x00",
		"P6 10000 10000 255\n\x00\x00\x00",
	} {
		if _, err := decodePNM([]byte(pnm)); err == nil {
			t.Fatalf("expected error for truncated PNM bomb %q", pnm[:2])
		}
	}

	// BMP with dibSize = 0xFFFFFFF8 (would wrap 14+dibSize on 32-bit).
	bmp := make([]byte, 64)
	bmp[0], bmp[1] = 'B', 'M'
	binary.LittleEndian.PutUint32(bmp[10:14], 54)
	binary.LittleEndian.PutUint32(bmp[14:18], 0xFFFFFFF8)
	if _, _, err := decodeBMP(bmp); err == nil {
		t.Fatal("expected error for overflowing BMP dibSize")
	}
}

// ============================================================================
// 7. WebP & JPX (scan_webp_jpx.go, jpx*.go)
// ============================================================================

func TestAuditWebPAndJPXBombsAndFixes(t *testing.T) {
	// VP8L 0-bit single-symbol bomb claiming 16000x12000 (192M px) in 16 bytes.
	var vp8l bytes.Buffer
	vp8l.WriteByte(0x2F) // VP8L signature
	wBits := uint32(16000 - 1)
	hBits := uint32(12000 - 1)
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], wBits|(hBits<<14))
	vp8l.Write(hdr[:])
	// Remaining bits: no transform (0), no cache (0), no meta (0), 5 simple 1-symbol codes (1,0,0,0 each = 4 bits * 5 = 20 bits).
	vp8l.Write([]byte{0x08, 0x88, 0x88, 0x00, 0x00, 0x00, 0x00, 0x00})
	if _, err := decodeVP8L(vp8l.Bytes()); err == nil {
		t.Fatal("expected error for VP8L 0-bit decompression bomb")
	}

	// VP8L meta-prefix numGroups bomb (declares numGroups=65536 in ~6 bytes).
	var bitsBuf uint64
	var nBits uint
	putBits := func(v uint64, n uint) {
		bitsBuf |= (v & ((1 << n) - 1)) << nBits
		nBits += n
	}
	putBits(0, 1)    // useCache = 0
	putBits(1, 1)    // useMeta = 1
	putBits(0, 3)    // pb = 0 (prefixBits=2 -> 1x1 meta image for 4x4)
	putBits(0, 1)    // meta image: useCache = 0
	putBits(1, 1)    // meta tree 0 (green): simple=1
	putBits(0, 1)    // 1 symbol
	putBits(1, 1)    // 8-bit symbol
	putBits(0xFF, 8) // green = 0xFF
	putBits(1, 1)    // meta tree 1 (red): simple=1
	putBits(0, 1)    // 1 symbol
	putBits(1, 1)    // 8-bit symbol
	putBits(0xFF, 8) // red = 0xFF -> grp = 0xFFFF -> numGroups = 65536
	putBits(1, 1)    // meta tree 2 (blue): simple=1, 1 sym, 1-bit, sym=0
	putBits(0, 3)
	putBits(1, 1) // meta tree 3 (alpha)
	putBits(0, 3)
	putBits(1, 1) // meta tree 4 (dist)
	putBits(0, 3)
	var metaBytes [8]byte
	binary.LittleEndian.PutUint64(metaBytes[:], bitsBuf)
	if _, err := vp8lDecodeImageData(&vp8lBitReader{data: metaBytes[:]}, 4, 4, true); err == nil {
		t.Fatal("expected error for VP8L meta-prefix numGroups=65536 bomb")
	}

	// VP8 truncated bomb claiming 16000x12000 with tiny first partition.
	vp8 := make([]byte, 48)
	firstPart := uint32(20)
	tag := firstPart << 5
	vp8[0], vp8[1], vp8[2] = byte(tag), byte(tag>>8), byte(tag>>16)
	vp8[3], vp8[4], vp8[5] = 0x9D, 0x01, 0x2A
	binary.LittleEndian.PutUint16(vp8[6:8], 16000)
	binary.LittleEndian.PutUint16(vp8[8:10], 12000)
	if _, err := decodeVP8(vp8); err == nil {
		t.Fatal("expected error for truncated 16000x12000 VP8 frame")
	}

	// JPX pclr box with invalid depth > 24 (64 bits: byte = 63).
	pclrBody := []byte{
		0, 2, // 2 entries
		1,  // 1 column
		63, // depth = 64 (> 24!)
		0, 0, 0, 0, 0, 0, 0, 1,
		0, 0, 0, 0, 0, 0, 0, 2,
	}
	jImg := &jpxImage{alpha: -1}
	jpxHeaderBox("pclr", pclrBody, jImg)
	if len(jImg.palette) != 0 {
		t.Fatal("expected pclr box with 64-bit depth to be ignored")
	}

	// JPX boxes with overflowing size 0xFFFFFFF8 must return errJPX.
	badBox := make([]byte, 16)
	binary.BigEndian.PutUint32(badBox[0:4], 0xFFFFFFF8)
	copy(badBox[4:8], "jp2h")
	if err := jpxBoxes(badBox, func(string, []byte) error { return nil }); err == nil {
		t.Fatal("expected errJPX for overflowing box size")
	}

	// JPX readSIZ with xsiz = 0xFFFFFFFF must fail cleanly.
	siz := make([]byte, 39)
	binary.BigEndian.PutUint32(siz[2:6], 0xFFFFFFFF)
	binary.BigEndian.PutUint32(siz[6:10], 16)
	binary.BigEndian.PutUint32(siz[18:22], 16)
	binary.BigEndian.PutUint32(siz[22:26], 16)
	binary.BigEndian.PutUint16(siz[34:36], 1)
	siz[36], siz[37], siz[38] = 7, 1, 1
	d := &jpxDecoder{}
	if err := d.readSIZ(siz); err == nil {
		t.Fatal("expected errJPX for 0xFFFFFFFF xsiz in readSIZ")
	}

	// JPX COD layer count: ISO 15444-1 allows up to 65535 quality layers, so
	// 5000 parses; the work they cause is bounded by the packet budget
	// (readStretch below). POC count cap (> jpxMaxPOC) still applies.
	codBody := make([]byte, 10)
	binary.BigEndian.PutUint16(codBody[2:4], 5000)
	d2 := &jpxDecoder{comps: []jpxComp{{depth: 8, dx: 1, dy: 1}}}
	d2.main.cod = make([]jpxCoding, 1)
	if err := d2.readCOD(&d2.main, codBody); err != nil {
		t.Fatalf("layers=5000 refused: %v", err)
	}
	pocBody := make([]byte, 7*300) // 300 POC entries > jpxMaxPOC (256)
	if _, err := d2.readPOC(pocBody); err == nil {
		t.Fatal("expected errJPX for 300 POC entries")
	}

	// JPX readStretch empty POC loop must terminate promptly via the packet budget.
	d3 := &jpxDecoder{packetSteps: 500}
	tile := &jpxTile{
		params: jpxParams{layers: 1000},
		comps:  []*jpxTileComp{{res: []*jpxRes{{}}}},
	}
	start := time.Now()
	d3.readStretch(tile, &jpxBits{}, jpxProgression{prog: 0, res0: 0, res1: 1, comp0: 0, comp1: 1, layers: 1000})
	// Layers no precinct reads are skipped rather than walked, so the 1000
	// empty layers cost a constant amount of work, far below the budget.
	if spent := 500 - d3.packetSteps; spent > 16 {
		t.Fatalf("readStretch over 1000 empty layers spent %d packet steps, want a constant few", spent)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("readStretch took too long: %v", time.Since(start))
	}

	// JPX ROI shift:
	// 1) jpxDecodeInto rejects blk.numbps < 1 even if blk.numbps+roi >= 1.
	t1 := &jpxT1{}
	band := &jpxBand{x0: 0, y0: 0, x1: 4, y1: 4, reversible: true, ints: make([]int32, 16)}
	blkZeroBPS := &jpxBlock{x0: 0, y0: 0, x1: 4, y1: 4, included: true, numbps: 0, segs: []jpxSeg{{data: []byte{0xFF}, passes: 1}}}
	jpxDecodeInto(t1, band, blkZeroBPS, 0, 5)
	for i, v := range band.ints {
		if v != 0 {
			t.Fatalf("jpxDecodeInto decoded block with numbps=0 at [%d]=%d", i, v)
		}
	}

	// 2) ROI threshold int64(2)<<uint(roi) at roi=30 must not wrap negative in int32.
	blkROI := &jpxBlock{x0: 0, y0: 0, x1: 2, y1: 2, included: true, numbps: 1, segs: []jpxSeg{{data: []byte{0}, passes: 1}}}
	t1.decodeBlock(blkROI, 0, 0, 30)
	// Verify no panic and bypass check with ROI doesn't panic.
	blkBypass := &jpxBlock{
		x0: 0, y0: 0, x1: 2, y1: 2, included: true, numbps: 6,
		segs: []jpxSeg{
			{data: []byte{0x00, 0x00}, passes: 10, max: 10},
			{data: []byte{0xAA}, passes: 2, max: 2},
		},
	}
	t1.decodeBlock(blkBypass, 0, 0x01, 4)

	// JPX 9/7 float-to-int32 overflow clamp (NaN, +1e20, -1e20).
	// Exercise directly through d.decode on a 1-tile 3x1 irreversible image?
	// Even simpler: verify the clamping logic end-to-end by constructing a minimal jpxDecoder
	// with one irreversible tile-component whose float band produces extreme values.
	dClamp := &jpxDecoder{
		xsiz: 3, ysiz: 1, xt: 3, yt: 1,
		tilesX: 1, tilesY: 1,
		comps: []jpxComp{{depth: 8, signed: false, dx: 1, dy: 1}},
		tiles: map[int]*jpxTile{
			0: {
				index: 0,
				params: jpxParams{
					layers: 1,
					cod:    []jpxCoding{{levels: 0, cbw: 4, cbh: 4, reversible: false, ppx: []int{15}, ppy: []int{15}}},
					qcd:    []jpxQuant{{style: 1, guard: 1, exp: []int{8}, mant: []int{0}}},
					roi:    []int{0},
				},
			},
		},
		budget:      jpxMaxPartBytes,
		packetSteps: jpxMaxPacketSteps,
	}
	imgClamp, err := dClamp.decode(&jpxImage{alpha: -1})
	if err != nil {
		t.Fatalf("dClamp.decode failed: %v", err)
	}
	if imgClamp.width != 3 || imgClamp.height != 1 {
		t.Fatalf("imgClamp = %dx%d, want 3x1", imgClamp.width, imgClamp.height)
	}
	// JPX 9/7 float-to-int32 overflow clamp via production helper jpxFloatToSample.
	if got := jpxFloatToSample(1e20, 0, 255, 128); got != 255 {
		t.Fatalf("jpxFloatToSample(+1e20) = %d, want 255", got)
	}
	if got := jpxFloatToSample(-1e20, 0, 255, 128); got != 0 {
		t.Fatalf("jpxFloatToSample(-1e20) = %d, want 0", got)
	}
	if got := jpxFloatToSample(float32(math.NaN()), 0, 255, 128); got != 128 {
		t.Fatalf("jpxFloatToSample(NaN) = %d, want 128", got)
	}
	if got := jpxFloatToSample(float32(math.Inf(1)), -128, 127, 0); got != 127 {
		t.Fatalf("jpxFloatToSample(+Inf signed) = %d, want 127", got)
	}
	if got := jpxFloatToSample(float32(math.Inf(-1)), -128, 127, 0); got != -128 {
		t.Fatalf("jpxFloatToSample(-Inf signed) = %d, want -128", got)
	}

	// Verify ImageRef.own palette depth guard.
	jBadPal := &jpxImage{
		width: 1, height: 1,
		depth: []int{8}, signed: []bool{false},
		planes:   [][]int32{{0}},
		palette:  [][]int64{{128}, {128}, {128}},
		palDepth: []int{64, 64, 64},
	}
	outImg := jBadPal.own(func(c, i int) uint8 { return 0 })
	if outImg.At(0, 0) != (color.NRGBA{0, 0, 0, 255}) {
		t.Fatalf("own() with bad palDepth = %v, want {0,0,0,255}", outImg.At(0, 0))
	}
}
