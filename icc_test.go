package gopdf

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Helper builders for synthetic ICC profiles.

func makeICCProfile(versionMajor byte, deviceSpace, pcs string, tags map[string][]byte) []byte {
	var order []string
	for k := range tags {
		order = append(order, k)
	}
	// Deterministic tag order.
	for i := 0; i < len(order); i++ {
		for j := i + 1; j < len(order); j++ {
			if order[j] < order[i] {
				order[i], order[j] = order[j], order[i]
			}
		}
	}
	headerAndTable := 128 + 4 + len(order)*12
	var body bytes.Buffer
	type entry struct {
		sig  string
		off  uint32
		size uint32
	}
	entries := make([]entry, len(order))
	for i, sig := range order {
		raw := tags[sig]
		off := uint32(headerAndTable + body.Len())
		entries[i] = entry{sig: sig, off: off, size: uint32(len(raw))}
		body.Write(raw)
		for body.Len()%4 != 0 {
			body.WriteByte(0)
		}
	}
	total := headerAndTable + body.Len()
	out := make([]byte, headerAndTable, total)
	binary.BigEndian.PutUint32(out[0:4], uint32(total))
	out[8] = versionMajor
	copy(out[16:20], deviceSpace)
	copy(out[20:24], pcs)
	copy(out[36:40], "acsp")
	binary.BigEndian.PutUint32(out[128:132], uint32(len(entries)))
	for i, e := range entries {
		pos := 132 + i*12
		copy(out[pos:pos+4], e.sig)
		binary.BigEndian.PutUint32(out[pos+4:pos+8], e.off)
		binary.BigEndian.PutUint32(out[pos+8:pos+12], e.size)
	}
	out = append(out, body.Bytes()...)
	return out
}

func makeICCXYZTag(x, y, z float64) []byte {
	b := make([]byte, 20)
	copy(b[0:4], "XYZ ")
	putS15Fixed16(b[8:12], x)
	putS15Fixed16(b[12:16], y)
	putS15Fixed16(b[16:20], z)
	return b
}

func putS15Fixed16(dst []byte, v float64) {
	binary.BigEndian.PutUint32(dst, uint32(int32(math.Round(v*65536.0))))
}

func makeICCCurvGamma(gamma float64) []byte {
	b := make([]byte, 14)
	copy(b[0:4], "curv")
	binary.BigEndian.PutUint32(b[8:12], 1)
	binary.BigEndian.PutUint16(b[12:14], uint16(math.Round(gamma*256.0)))
	return b
}

func makeICCCurvIdentity() []byte {
	b := make([]byte, 12)
	copy(b[0:4], "curv")
	return b
}

func makeICCCurvTable(vals []uint16) []byte {
	b := make([]byte, 12+len(vals)*2)
	copy(b[0:4], "curv")
	binary.BigEndian.PutUint32(b[8:12], uint32(len(vals)))
	for i, v := range vals {
		binary.BigEndian.PutUint16(b[12+i*2:14+i*2], v)
	}
	return b
}

func makeICCParaCurve(fn uint16, params ...float64) []byte {
	b := make([]byte, 12+len(params)*4)
	copy(b[0:4], "para")
	binary.BigEndian.PutUint16(b[8:10], fn)
	for i, v := range params {
		putS15Fixed16(b[12+i*4:16+i*4], v)
	}
	return b
}

// buildSyntheticSRGBICC builds an ICC v4 sRGB Matrix/TRC profile using standard
// D50-adapted sRGB primaries and parametric type-3 sRGB transfer curves.
func buildSyntheticSRGBICC(swapRB bool) []byte {
	// Standard D50-adapted sRGB primary XYZ columns.
	rXYZ := [3]float64{0.4360747, 0.2225045, 0.0139322}
	gXYZ := [3]float64{0.3850649, 0.7168786, 0.0971045}
	bXYZ := [3]float64{0.1430804, 0.0606169, 0.7141733}
	if swapRB {
		rXYZ, bXYZ = bXYZ, rXYZ
	}
	// sRGB EOTF parametric curve (type 3): g=2.4, a=1/1.055, b=0.055/1.055, c=1/12.92, d=0.04045.
	trc := makeICCParaCurve(3, 2.4, 1.0/1.055, 0.055/1.055, 1.0/12.92, 0.04045)
	return makeICCProfile(4, "RGB ", "XYZ ", map[string][]byte{
		"rXYZ": makeICCXYZTag(rXYZ[0], rXYZ[1], rXYZ[2]),
		"gXYZ": makeICCXYZTag(gXYZ[0], gXYZ[1], gXYZ[2]),
		"bXYZ": makeICCXYZTag(bXYZ[0], bXYZ[1], bXYZ[2]),
		"rTRC": trc,
		"gTRC": trc,
		"bTRC": trc,
	})
}

func TestICCEngineMatrixTRCAndParametricCurves(t *testing.T) {
	// 1. Standard sRGB ICC profile round-trip.
	prof, err := parseICCProfile(buildSyntheticSRGBICC(false))
	if err != nil {
		t.Fatalf("parseICCProfile(sRGB): %v", err)
	}
	cases := [][3]float64{
		{0, 0, 0},
		{1, 1, 1},
		{1, 0, 0},
		{0, 1, 0},
		{0, 0, 1},
		{0.5, 0.5, 0.5},
		{0.25, 0.6, 0.85},
	}
	for _, c := range cases {
		got := prof.toRGB(c[:])
		for i := 0; i < 3; i++ {
			if math.Abs(got[i]-c[i]) > 0.015 {
				t.Errorf("sRGB round-trip %v -> %v (channel %d diff %.4f)", c, got, i, got[i]-c[i])
			}
		}
	}

	// 2. Swapped R/B profile proves ICC matrix is applied (pure red becomes blue).
	swapped, err := parseICCProfile(buildSyntheticSRGBICC(true))
	if err != nil {
		t.Fatalf("parseICCProfile(swapped): %v", err)
	}
	got := swapped.toRGB([]float64{1, 0, 0})
	if got[0] > 0.05 || got[1] > 0.05 || got[2] < 0.95 {
		t.Fatalf("swapped R/B profile on red gave %v, want ~(0,0,1)", got)
	}

	// 3. Gray kTRC profile (gamma 2.2) + table curve + identity curve.
	grayProf, err := parseICCProfile(makeICCProfile(2, "GRAY", "XYZ ", map[string][]byte{
		"kTRC": makeICCCurvGamma(2.2),
	}))
	if err != nil {
		t.Fatalf("parseICCProfile(GRAY): %v", err)
	}
	mid := grayProf.toRGB([]float64{0.5})
	if math.Abs(mid[0]-0.5) > 0.04 || math.Abs(mid[0]-mid[1]) > 1e-4 || math.Abs(mid[1]-mid[2]) > 1e-4 {
		t.Fatalf("GRAY gamma 2.2 at 0.5 gave %v", mid)
	}

	// 4. Parametric curve types 0, 1, 2, 3, 4 and curv table/identity.
	paraCases := []*iccCurve{
		mustParseCurve(t, makeICCCurvIdentity()),
		mustParseCurve(t, makeICCCurvTable([]uint16{0, 32768, 65535})),
		mustParseCurve(t, makeICCParaCurve(0, 2.0)),
		mustParseCurve(t, makeICCParaCurve(1, 2.0, 1.0, 0.0)),
		mustParseCurve(t, makeICCParaCurve(2, 2.0, 1.0, 0.0, 0.05)),
		mustParseCurve(t, makeICCParaCurve(3, 2.0, 1.0, 0.0, 0.5, 0.2)),
		mustParseCurve(t, makeICCParaCurve(4, 2.0, 1.0, 0.0, 0.5, 0.2, 0.01, 0.02)),
	}
	for idx, c := range paraCases {
		for _, x := range []float64{0, 0.1, 0.5, 1.0} {
			y := c.eval(x)
			if y < 0 || y > 1 || math.IsNaN(y) {
				t.Errorf("curve %d eval(%v) = %v out of range", idx, x, y)
			}
		}
	}
}

func mustParseCurve(t *testing.T, raw []byte) *iccCurve {
	t.Helper()
	c, err := parseICCCurve(raw)
	if err != nil {
		t.Fatalf("parseICCCurve: %v", err)
	}
	return c
}

func TestICCEngineMFT1MFT2AndMABLUTs(t *testing.T) {
	// 1. mft1 (8-bit LUT) CMYK -> Lab PCS (2^4 grid).
	var mft1 bytes.Buffer
	mft1.WriteString("mft1")
	mft1.Write([]byte{0, 0, 0, 0})
	mft1.Write([]byte{4, 3, 2, 0}) // inCh=4, outCh=3, grid=2
	// Identity 3x3 matrix (9 * s15Fixed16)
	mat := [9]float64{1, 0, 0, 0, 1, 0, 0, 0, 1}
	for _, v := range mat {
		var b [4]byte
		putS15Fixed16(b[:], v)
		mft1.Write(b[:])
	}
	// 4 input tables (256 bytes each, identity)
	for c := 0; c < 4; c++ {
		for i := 0; i < 256; i++ {
			mft1.WriteByte(byte(i))
		}
	}
	// CLUT: 2^4 = 16 grid points, 3 outputs each (L*, a*, b*).
	// Set (0,0,0,0) -> white (L=255, a=128, b=128) and (1,1,1,1) -> black (0, 128, 128).
	for idx := 0; idx < 16; idx++ {
		c := (idx >> 3) & 1
		m := (idx >> 2) & 1
		y := (idx >> 1) & 1
		k := idx & 1
		L := byte(255)
		if k == 1 || (c == 1 && m == 1 && y == 1) {
			L = 0
		} else if c == 1 || m == 1 || y == 1 {
			L = 140
		}
		mft1.Write([]byte{L, 128, 128})
	}
	// 3 output tables (256 bytes each, identity)
	for c := 0; c < 3; c++ {
		for i := 0; i < 256; i++ {
			mft1.WriteByte(byte(i))
		}
	}
	profMFT1, err := parseICCProfile(makeICCProfile(2, "CMYK", "Lab ", map[string][]byte{
		"A2B0": mft1.Bytes(),
	}))
	if err != nil {
		t.Fatalf("parseICCProfile(mft1): %v", err)
	}
	white := profMFT1.toRGB([]float64{0, 0, 0, 0})
	black := profMFT1.toRGB([]float64{1, 1, 1, 1})
	if white[0] < 0.95 || white[1] < 0.95 || white[2] < 0.95 {
		t.Errorf("mft1 CMYK white -> %v", white)
	}
	if black[0] > 0.05 || black[1] > 0.05 || black[2] > 0.05 {
		t.Errorf("mft1 CMYK black -> %v", black)
	}

	// 2. mft2 (16-bit LUT) RGB -> Lab PCS (2^3 grid, 2-entry in/out tables).
	var mft2 bytes.Buffer
	mft2.WriteString("mft2")
	mft2.Write([]byte{0, 0, 0, 0})
	mft2.Write([]byte{3, 3, 2, 0})
	for _, v := range mat {
		var b [4]byte
		putS15Fixed16(b[:], v)
		mft2.Write(b[:])
	}
	var u16 [2]byte
	binary.BigEndian.PutUint16(u16[:], 2)
	mft2.Write(u16[:]) // inEntries
	mft2.Write(u16[:]) // outEntries
	// 3 input tables of 2 entries: 0, 65535
	for c := 0; c < 3; c++ {
		mft2.Write([]byte{0, 0, 0xFF, 0xFF})
	}
	// 2^3 CLUT: map (1,1,1) -> v2 Lab white (0xFF00, 0x8000, 0x8000), others mid/black.
	for r := 0; r < 2; r++ {
		for g := 0; g < 2; g++ {
			for b := 0; b < 2; b++ {
				L := uint16(0)
				if r == 1 && g == 1 && b == 1 {
					L = 0xFF00
				} else if r == 1 || g == 1 || b == 1 {
					L = 0x8000
				}
				for _, val := range []uint16{L, 0x8000, 0x8000} {
					binary.BigEndian.PutUint16(u16[:], val)
					mft2.Write(u16[:])
				}
			}
		}
	}
	// 3 output tables of 2 entries: 0, 65535
	for c := 0; c < 3; c++ {
		mft2.Write([]byte{0, 0, 0xFF, 0xFF})
	}
	profMFT2, err := parseICCProfile(makeICCProfile(2, "RGB ", "Lab ", map[string][]byte{
		"A2B0": mft2.Bytes(),
	}))
	if err != nil {
		t.Fatalf("parseICCProfile(mft2): %v", err)
	}
	w2 := profMFT2.toRGB([]float64{1, 1, 1})
	if w2[0] < 0.95 || w2[1] < 0.95 || w2[2] < 0.95 {
		t.Errorf("mft2 Lab white -> %v", w2)
	}

	// 3. mAB (ICC v4 lutAToBType) RGB -> XYZ PCS with A curves, 16-bit CLUT, M curves, matrix, B curves.
	var mab bytes.Buffer
	mab.WriteString("mAB ")
	mab.Write([]byte{0, 0, 0, 0})
	mab.Write([]byte{3, 3, 0, 0}) // inCh=3, outCh=3
	// Offsets placeholder (bOff, matOff, mOff, clutOff, aOff) at bytes 12..32
	mab.Write(make([]byte, 20))
	pad4 := func() {
		for mab.Len()%4 != 0 {
			mab.WriteByte(0)
		}
	}
	bOff := uint32(mab.Len())
	for i := 0; i < 3; i++ {
		mab.Write(makeICCCurvIdentity())
		pad4()
	}
	matOff := uint32(mab.Len())
	for _, v := range mat {
		var b [4]byte
		putS15Fixed16(b[:], v)
		mab.Write(b[:])
	}
	for i := 0; i < 3; i++ {
		mab.Write([]byte{0, 0, 0, 0}) // zero offset
	}
	mOff := uint32(mab.Len())
	for i := 0; i < 3; i++ {
		mab.Write(makeICCCurvIdentity())
		pad4()
	}
	aOff := uint32(mab.Len())
	for i := 0; i < 3; i++ {
		mab.Write(makeICCCurvIdentity())
		pad4()
	}
	clutOff := uint32(mab.Len())
	gridHdr := make([]byte, 20)
	gridHdr[0], gridHdr[1], gridHdr[2] = 2, 2, 2
	gridHdr[16] = 2 // 16-bit precision
	mab.Write(gridHdr)
	// CLUT mapping (1,1,1) to D50 XYZ in u1Fixed15 (val * 32768).
	for r := 0; r < 2; r++ {
		for g := 0; g < 2; g++ {
			for b := 0; b < 2; b++ {
				var xyz [3]float64
				if r == 1 && g == 1 && b == 1 {
					xyz = whiteD50
				}
				for ch := 0; ch < 3; ch++ {
					binary.BigEndian.PutUint16(u16[:], uint16(math.Round(xyz[ch]*32768.0)))
					mab.Write(u16[:])
				}
			}
		}
	}
	rawMAB := mab.Bytes()
	binary.BigEndian.PutUint32(rawMAB[12:16], bOff)
	binary.BigEndian.PutUint32(rawMAB[16:20], matOff)
	binary.BigEndian.PutUint32(rawMAB[20:24], mOff)
	binary.BigEndian.PutUint32(rawMAB[24:28], clutOff)
	binary.BigEndian.PutUint32(rawMAB[28:32], aOff)

	profMAB, err := parseICCProfile(makeICCProfile(4, "RGB ", "XYZ ", map[string][]byte{
		"A2B0": rawMAB,
	}))
	if err != nil {
		t.Fatalf("parseICCProfile(mAB): %v", err)
	}
	w3 := profMAB.toRGB([]float64{1, 1, 1})
	if w3[0] < 0.95 || w3[1] < 0.95 || w3[2] < 0.95 {
		t.Errorf("mAB XYZ white -> %v", w3)
	}
}

func TestCalibratedAndICCBasedPDFRenderingAndImages(t *testing.T) {
	// Build a PDF with four swatches using CalGray, CalRGB, Lab, and ICCBased (swapped R/B),
	// plus an ICCBased 2x2 image XObject, and verify both our renderer, image extractor, and Poppler!
	swappedICC := buildSyntheticSRGBICC(true)

	doc := New()
	doc.AddPageSize(PageSize{W: 200, H: 100})
	var base bytes.Buffer
	if _, err := doc.WriteTo(&base); err != nil {
		t.Fatal(err)
	}
	r0, err := NewReader(base.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	u := Update(r0)
	iccRef := Ref{Num: u.add(&rawStream{dict: Dict{"N": int64(3), "Alternate": Name("DeviceRGB")}, data: swappedICC})}
	// Raw 2x2 red (255, 0, 0) image tagged with the R/B-swapped ICC profile -> must decode as blue!
	imgRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type":             Name("XObject"),
			"Subtype":          Name("Image"),
			"Width":            int64(2),
			"Height":           int64(2),
			"BitsPerComponent": int64(8),
			"ColorSpace":       Array{Name("ICCBased"), iccRef},
		},
		data: []byte{255, 0, 0, 255, 0, 0, 255, 0, 0, 255, 0, 0},
	})}

	// Raw 1x1 Lab image with neutral mid-gray L*=50 (128), a*=0 (128), b*=0 (128).
	labCS := Array{Name("Lab"), Dict{
		"WhitePoint": Array{0.9642, 1.0, 0.8249},
		"Range":      Array{-128.0, 127.0, -128.0, 127.0},
	}}
	labImgRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type":             Name("XObject"),
			"Subtype":          Name("Image"),
			"Width":            int64(1),
			"Height":           int64(1),
			"BitsPerComponent": int64(8),
			"ColorSpace":       labCS,
		},
		data: []byte{128, 128, 128},
	})}

	content := "" +
		// Swatch 1 (x=0..50): CalGray gamma=2.2 at 0.5
		"/CG cs 0.5 sc 0 0 50 100 re f\n" +
		// Swatch 2 (x=50..100): CalRGB with swapped R/B matrix, drawing (1, 0, 0) -> blue!
		"/CR cs 1 0 0 sc 50 0 50 100 re f\n" +
		// Swatch 3 (x=100..150): Lab green (L=60, a=-60, b=50)
		"/LB cs 60 -60 50 sc 100 0 50 100 re f\n" +
		// Swatch 4 (x=150..200): ICCBased R/B-swapped profile drawing (1, 0, 0) -> blue!
		"/IC cs 1 0 0 sc 150 0 50 100 re f\n" +
		// Also draw both images tiny in corner so PageImages finds them.
		"q 4 0 0 4 0 96 cm /Im1 Do Q\n" +
		"q 4 0 0 4 6 96 cm /Im2 Do Q\n"
	contentRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte(content)})}

	pageNum, _ := r0.pageObjectNumber(0)
	pageDict := cloneDict(u.pageDict(pageNum, 0))
	pageDict["Contents"] = contentRef
	pageDict["Resources"] = Dict{
		"ColorSpace": Dict{
			"CG": Array{Name("CalGray"), Dict{
				"WhitePoint": Array{0.95047, 1.0, 1.08883},
				"Gamma":      2.2,
			}},
			"CR": Array{Name("CalRGB"), Dict{
				"WhitePoint": Array{0.95047, 1.0, 1.08883},
				"Gamma":      Array{2.2, 2.2, 2.2},
				// Swap R and B primaries in D65 XYZ (PDF column-major).
				"Matrix": Array{
					0.1804375, 0.0721750, 0.9503041,
					0.3575761, 0.7151522, 0.1191920,
					0.4124564, 0.2126729, 0.0193339,
				},
			}},
			"LB": labCS,
			"IC": Array{Name("ICCBased"), iccRef},
		},
		"XObject": Dict{
			"Im1": imgRef,
			"Im2": labImgRef,
		},
	}
	u.set(pageNum, pageDict)

	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	r, err := NewReader(out.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	// Verify ImageRef.Decode() applies ICCBased and Lab colour spaces!
	imgs, err := r.PageImages(0)
	if err != nil || len(imgs) != 2 {
		t.Fatalf("PageImages: got %d, err=%v", len(imgs), err)
	}
	im1, err := imgs[0].Decode()
	if err != nil {
		t.Fatalf("Decode ICCBased image: %v", err)
	}
	r1, g1, b1, _ := im1.At(0, 0).RGBA()
	if r1>>8 > 15 || g1>>8 > 15 || b1>>8 < 240 {
		t.Fatalf("ICCBased R/B-swapped image pixel = (%d,%d,%d), want ~(0,0,255)", r1>>8, g1>>8, b1>>8)
	}
	im2, err := imgs[1].Decode()
	if err != nil {
		t.Fatalf("Decode Lab image: %v", err)
	}
	r2, g2, b2, _ := im2.At(0, 0).RGBA()
	// L*=50, a*=0, b*=0 should be neutral mid-gray (~119, 119, 119).
	if math.Abs(float64(r2>>8)-119) > 15 || math.Abs(float64(int(r2>>8)-int(g2>>8))) > 5 || math.Abs(float64(int(g2>>8)-int(b2>>8))) > 5 {
		t.Fatalf("Lab mid-gray image pixel = (%d,%d,%d), want neutral ~119", r2>>8, g2>>8, b2>>8)
	}

	// Verify RenderPage applies all four spaces.
	got, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	sample := func(x, y int) (uint8, uint8, uint8) {
		rr, gg, bb, _ := got.At(x, y).RGBA()
		return uint8(rr >> 8), uint8(gg >> 8), uint8(bb >> 8)
	}
	cgR, cgG, cgB := sample(25, 50)
	if math.Abs(float64(cgR)-128) > 15 || cgR != cgG || cgG != cgB {
		t.Errorf("CalGray swatch = (%d,%d,%d), want ~128 neutral", cgR, cgG, cgB)
	}
	crR, crG, crB := sample(75, 50)
	if crR > 20 || crG > 20 || crB < 235 {
		t.Errorf("CalRGB swapped swatch = (%d,%d,%d), want ~(0,0,255)", crR, crG, crB)
	}
	lbR, lbG, lbB := sample(125, 50)
	if lbG < lbR+40 || lbG < lbB+40 {
		t.Errorf("Lab green swatch = (%d,%d,%d), expected strongly green", lbR, lbG, lbB)
	}
	icR, icG, icB := sample(175, 50)
	if icR > 20 || icG > 20 || icB < 235 {
		t.Errorf("ICCBased swapped swatch = (%d,%d,%d), want ~(0,0,255)", icR, icG, icB)
	}

	// Cross-check against Poppler pdftoppm if installed.
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		tmp := t.TempDir()
		pdfPath := filepath.Join(tmp, "cal.pdf")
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
		for _, pt := range []struct {
			name string
			x, y int
		}{
			{"CalGray", 25, 50},
			{"CalRGB", 75, 50},
			{"Lab", 125, 50},
			{"ICCBased", 175, 50},
		} {
			gr, gg, gb := sample(pt.x, pt.y)
			rr, rg, rb, _ := ref.At(pt.x, pt.y).RGBA()
			dr := math.Abs(float64(gr) - float64(rr>>8))
			dg := math.Abs(float64(gg) - float64(rg>>8))
			db := math.Abs(float64(gb) - float64(rb>>8))
			if dr > 12 || dg > 12 || db > 12 {
				t.Errorf("%s swatch mismatch vs Poppler: gopdf=(%d,%d,%d) poppler=(%d,%d,%d)",
					pt.name, gr, gg, gb, rr>>8, rg>>8, rb>>8)
			}
		}
	}
}

func TestJP2EmbeddedICCProfile(t *testing.T) {
	// Verify jpxHeaderBox parses colr meth=2 ICC profile and jpxImage.own applies it.
	icc := buildSyntheticSRGBICC(true)
	img := &jpxImage{
		width:  1,
		height: 1,
		alpha:  -1,
		depth:  []int{8, 8, 8},
		signed: []bool{false, false, false},
		planes: [][]int32{{255}, {0}, {0}},
	}
	colr := append([]byte{2, 0, 0}, icc...)
	jpxHeaderBox("colr", colr, img)
	if len(img.icc) != len(icc) {
		t.Fatalf("colr meth=2 did not store ICC profile: got %d bytes", len(img.icc))
	}
	out := img.own(func(c, i int) uint8 { return uint8(img.planes[c][i]) })
	r, g, b, _ := out.At(0, 0).RGBA()
	if r>>8 > 15 || g>>8 > 15 || b>>8 < 240 {
		t.Fatalf("JP2 embedded R/B-swapped ICC pixel = (%d,%d,%d), want ~(0,0,255)", r>>8, g>>8, b>>8)
	}
}

func TestICCParseErrors(t *testing.T) {
	bad := [][]byte{
		nil,
		make([]byte, 100),
		make([]byte, 132),                      // wrong magic
		makeICCProfile(4, "XXXX", "XYZ ", nil), // unknown deviceSpace
		makeICCProfile(4, "RGB ", "XXXX", nil), // unknown PCS
		makeICCProfile(4, "RGB ", "XYZ ", map[string][]byte{}), // no transform tags
		makeICCProfile(4, "RGB ", "XYZ ", map[string][]byte{"A2B0": []byte("nope")}),
	}
	for i, b := range bad {
		if _, err := parseICCProfile(b); err == nil {
			t.Errorf("case %d: expected error for malformed ICC", i)
		}
	}
}
