package gopdf

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// Pure-Go ICC v2/v4 colour profile engine and ISO 32000-1 §8.6.5
// calibrated colour spaces (CalGray, CalRGB, Lab, ICCBased).
//
// Everything converts to sRGB (D65 white point, IEC 61966-2-1 gamma)
// using Bradford chromatic adaptation from the source white point (or
// the ICC D50 Profile Connection Space) to D65.

// Standard CIE XYZ white points (Y = 1).
var (
	whiteD50 = [3]float64{0.96420288, 1.0, 0.82490540}
	whiteD65 = [3]float64{0.95047, 1.0, 1.08883}
)

// Bradford cone-response matrix and its inverse.
var (
	bradfordM = [9]float64{
		0.8951000, 0.2664000, -0.1614000,
		-0.7502000, 1.7135000, 0.0367000,
		0.0389000, -0.0685000, 1.0296000,
	}
	bradfordInv = [9]float64{
		0.9869929, -0.1470543, 0.1599627,
		0.4323053, 0.5183603, 0.0492912,
		-0.0085287, 0.0400428, 0.9684867,
	}
	bradfordD50ToD65 = bradfordAdaptMatrix(whiteD50, whiteD65)
)

func mat3MulVec(m [9]float64, v [3]float64) [3]float64 {
	return [3]float64{
		m[0]*v[0] + m[1]*v[1] + m[2]*v[2],
		m[3]*v[0] + m[4]*v[1] + m[5]*v[2],
		m[6]*v[0] + m[7]*v[1] + m[8]*v[2],
	}
}

func mat3Mul(a, b [9]float64) [9]float64 {
	var out [9]float64
	for r := 0; r < 3; r++ {
		for c := 0; c < 3; c++ {
			out[r*3+c] = a[r*3+0]*b[0*3+c] + a[r*3+1]*b[1*3+c] + a[r*3+2]*b[2*3+c]
		}
	}
	return out
}

// bradfordAdaptMatrix builds the 3x3 chromatic adaptation transform from
// srcWhite to dstWhite.
func bradfordAdaptMatrix(srcWhite, dstWhite [3]float64) [9]float64 {
	srcCone := mat3MulVec(bradfordM, srcWhite)
	dstCone := mat3MulVec(bradfordM, dstWhite)
	scale := [9]float64{1, 0, 0, 0, 1, 0, 0, 0, 1}
	for i := 0; i < 3; i++ {
		if math.Abs(srcCone[i]) > 1e-12 {
			scale[i*3+i] = dstCone[i] / srcCone[i]
		}
	}
	return mat3Mul(bradfordInv, mat3Mul(scale, bradfordM))
}

// xyzD65ToSRGB converts D65 CIE XYZ (Y in 0..1) to sRGB [0..1].
func xyzD65ToSRGB(xyz [3]float64) [3]float64 {
	r := 3.2404542*xyz[0] - 1.5371385*xyz[1] - 0.4985314*xyz[2]
	g := -0.9692660*xyz[0] + 1.8760108*xyz[1] + 0.0415560*xyz[2]
	b := 0.0556434*xyz[0] - 0.2040259*xyz[1] + 1.0572252*xyz[2]
	return [3]float64{srgbEncode(r), srgbEncode(g), srgbEncode(b)}
}

func xyzD50ToSRGB(xyz [3]float64) [3]float64 {
	return xyzD65ToSRGB(mat3MulVec(bradfordD50ToD65, xyz))
}

func iccClamp01(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}

func isIdentityMat3(m [9]float64) bool {
	id := [9]float64{1, 0, 0, 0, 1, 0, 0, 0, 1}
	for i := 0; i < 9; i++ {
		if math.Abs(m[i]-id[i]) > 1e-7 {
			return false
		}
	}
	return true
}

func srgbEncode(u float64) float64 {
	if math.IsNaN(u) || u <= 0 {
		return 0
	}
	if u >= 1 {
		return 1
	}
	if u <= 0.0031308 {
		return 12.92 * u
	}
	return iccClamp01(1.055*math.Pow(u, 1.0/2.4) - 0.055)
}

// labToXYZ converts CIE L*a*b* with the given white point to CIE XYZ.
func labToXYZ(L, a, b float64, wp [3]float64) [3]float64 {
	fy := (L + 16.0) / 116.0
	fx := fy + a/500.0
	fz := fy - b/200.0
	fInv := func(t float64) float64 {
		if t >= 6.0/29.0 {
			return t * t * t
		}
		return (108.0 / 841.0) * (t - 4.0/29.0)
	}
	return [3]float64{wp[0] * fInv(fx), wp[1] * fInv(fy), wp[2] * fInv(fz)}
}

// --- PDF calibrated spaces (ISO 32000-1 §8.6.5) ---

type calGraySpace struct {
	white [3]float64
	gamma float64
	adapt [9]float64
}

func parseCalGray(r *Reader, d Dict) *calGraySpace {
	wp := whiteD65
	if arr := floatArray(r, d["WhitePoint"]); len(arr) >= 3 &&
		arr[0] > 0 && arr[1] > 0 && arr[2] > 0 &&
		!math.IsInf(arr[0], 0) && !math.IsInf(arr[1], 0) && !math.IsInf(arr[2], 0) {
		wp = [3]float64{arr[0], arr[1], arr[2]}
	}
	gamma := 1.0
	if g, ok := toFloat(r.resolve(d["Gamma"])); ok && g > 0 && !math.IsInf(g, 0) {
		gamma = g
	}
	return &calGraySpace{
		white: wp,
		gamma: gamma,
		adapt: bradfordAdaptMatrix(wp, whiteD65),
	}
}

func (c *calGraySpace) toRGB(a float64) [3]float64 {
	a = iccClamp01(a)
	ag := math.Pow(a, c.gamma)
	xyz := [3]float64{c.white[0] * ag, c.white[1] * ag, c.white[2] * ag}
	return xyzD65ToSRGB(mat3MulVec(c.adapt, xyz))
}

type calRGBSpace struct {
	white  [3]float64
	gamma  [3]float64
	matrix [9]float64 // row-major XYZ from linear RGB
	adapt  [9]float64
}

func parseCalRGB(r *Reader, d Dict) *calRGBSpace {
	wp := whiteD65
	if arr := floatArray(r, d["WhitePoint"]); len(arr) >= 3 &&
		arr[0] > 0 && arr[1] > 0 && arr[2] > 0 &&
		!math.IsInf(arr[0], 0) && !math.IsInf(arr[1], 0) && !math.IsInf(arr[2], 0) {
		wp = [3]float64{arr[0], arr[1], arr[2]}
	}
	gamma := [3]float64{1, 1, 1}
	if arr := floatArray(r, d["Gamma"]); len(arr) >= 3 {
		for i := 0; i < 3; i++ {
			if arr[i] > 0 && !math.IsInf(arr[i], 0) {
				gamma[i] = arr[i]
			}
		}
	}
	// PDF Matrix is [XA YA ZA XB YB ZB XC YC ZC] (columns of the 3x3 XYZ matrix).
	mat := [9]float64{1, 0, 0, 0, 1, 0, 0, 0, 1}
	if arr := floatArray(r, d["Matrix"]); len(arr) >= 9 {
		finite := true
		for i := 0; i < 9; i++ {
			if math.IsNaN(arr[i]) || math.IsInf(arr[i], 0) {
				finite = false
				break
			}
		}
		if finite {
			mat = [9]float64{
				arr[0], arr[3], arr[6],
				arr[1], arr[4], arr[7],
				arr[2], arr[5], arr[8],
			}
		}
	}
	return &calRGBSpace{
		white:  wp,
		gamma:  gamma,
		matrix: mat,
		adapt:  bradfordAdaptMatrix(wp, whiteD65),
	}
}

func (c *calRGBSpace) toRGB(r, g, b float64) [3]float64 {
	lin := [3]float64{
		math.Pow(iccClamp01(r), c.gamma[0]),
		math.Pow(iccClamp01(g), c.gamma[1]),
		math.Pow(iccClamp01(b), c.gamma[2]),
	}
	xyz := mat3MulVec(c.matrix, lin)
	return xyzD65ToSRGB(mat3MulVec(c.adapt, xyz))
}

type labSpace struct {
	white [3]float64
	rng   [4]float64 // aMin, aMax, bMin, bMax
	adapt [9]float64
}

func parseLabSpace(r *Reader, d Dict) *labSpace {
	wp := whiteD50
	if arr := floatArray(r, d["WhitePoint"]); len(arr) >= 3 &&
		arr[0] > 0 && arr[1] > 0 && arr[2] > 0 &&
		!math.IsInf(arr[0], 0) && !math.IsInf(arr[1], 0) && !math.IsInf(arr[2], 0) {
		wp = [3]float64{arr[0], arr[1], arr[2]}
	}
	rng := [4]float64{-100, 100, -100, 100}
	if arr := floatArray(r, d["Range"]); len(arr) >= 4 {
		finite := true
		for i := 0; i < 4; i++ {
			if math.IsNaN(arr[i]) || math.IsInf(arr[i], 0) {
				finite = false
				break
			}
		}
		if finite {
			rng = [4]float64{arr[0], arr[1], arr[2], arr[3]}
		}
	}
	return &labSpace{
		white: wp,
		rng:   rng,
		adapt: bradfordAdaptMatrix(wp, whiteD65),
	}
}

func (l *labSpace) toRGB(L, a, b float64) [3]float64 {
	if math.IsNaN(L) || L < 0 {
		L = 0
	} else if L > 100 {
		L = 100
	}
	aLo, aHi := l.rng[0], l.rng[1]
	if aLo > aHi {
		aLo, aHi = aHi, aLo
	}
	if math.IsNaN(a) {
		a = 0
	}
	if a < aLo {
		a = aLo
	} else if a > aHi {
		a = aHi
	}
	bLo, bHi := l.rng[2], l.rng[3]
	if bLo > bHi {
		bLo, bHi = bHi, bLo
	}
	if math.IsNaN(b) {
		b = 0
	}
	if b < bLo {
		b = bLo
	} else if b > bHi {
		b = bHi
	}
	xyz := labToXYZ(L, a, b, l.white)
	return xyzD65ToSRGB(mat3MulVec(l.adapt, xyz))
}

// --- Pure-Go ICC v2/v4 Profile Engine ---

var errInvalidICC = errors.New("gopdf: invalid ICC colour profile")

type iccCurveKind int

const (
	iccCurveIdentity iccCurveKind = iota
	iccCurveGamma
	iccCurveTable
	iccCurvePara
)

type iccCurve struct {
	kind   iccCurveKind
	gamma  float64
	table  []float64
	paraFn int
	p      [7]float64 // g, a, b, c, d, e, f
}

func (c *iccCurve) eval(x float64) float64 {
	x = iccClamp01(x)
	if c == nil {
		return x
	}
	switch c.kind {
	case iccCurveIdentity:
		return x
	case iccCurveGamma:
		return iccClamp01(math.Pow(x, c.gamma))
	case iccCurveTable:
		n := len(c.table)
		if n == 0 {
			return x
		}
		if n == 1 {
			return c.table[0]
		}
		pos := x * float64(n-1)
		if math.IsNaN(pos) || math.IsInf(pos, -1) || pos <= 0 {
			return c.table[0]
		}
		if math.IsInf(pos, 1) || pos >= float64(n-1) {
			return c.table[n-1]
		}
		lo := int(pos)
		if lo < 0 {
			lo = 0
		}
		if lo >= n-1 {
			return c.table[n-1]
		}
		frac := pos - float64(lo)
		return c.table[lo]*(1-frac) + c.table[lo+1]*frac
	case iccCurvePara:
		g, a, b, cc, d, e, f := c.p[0], c.p[1], c.p[2], c.p[3], c.p[4], c.p[5], c.p[6]
		switch c.paraFn {
		case 0:
			return iccClamp01(math.Pow(x, g))
		case 1:
			if a != 0 && x >= -b/a {
				return iccClamp01(math.Pow(math.Max(0, a*x+b), g))
			}
			return 0
		case 2:
			if a != 0 && x >= -b/a {
				return iccClamp01(math.Pow(math.Max(0, a*x+b), g) + cc)
			}
			return iccClamp01(cc)
		case 3:
			if x >= d {
				return iccClamp01(math.Pow(math.Max(0, a*x+b), g))
			}
			return iccClamp01(cc * x)
		case 4:
			if x >= d {
				return iccClamp01(math.Pow(math.Max(0, a*x+b), g) + e)
			}
			return iccClamp01(cc*x + f)
		}
	}
	return x
}

type iccLUT struct {
	inCh       int
	outCh      int
	isMAB      bool // true for v4 mAB, false for mft1/mft2
	is8Bit     bool // true for mft1
	hasMatrix  bool
	matrix     [9]float64
	offset     [3]float64
	aCurves    []*iccCurve // input curves (mft1/mft2) or A curves (mAB)
	mCurves    []*iccCurve // M curves (mAB only)
	bCurves    []*iccCurve // output curves (mft1/mft2) or B curves (mAB)
	grid       []int       // grid points per input channel
	clut8      []uint8     // compact 8-bit N-D CLUT samples (0..255)
	clut16     []uint16    // compact 16-bit N-D CLUT samples (0..65535)
	clut       []float64   // N-D CLUT samples already in [0, 1], for a table built in code; parsed tables use clut8/clut16
	clutStride []int       // stride per input dimension (in output-channel groups)
}

func (l *iccLUT) clutLen() int {
	switch {
	case len(l.clut8) > 0:
		return len(l.clut8)
	case len(l.clut16) > 0:
		return len(l.clut16)
	}
	return len(l.clut)
}

type iccColorProfile struct {
	versionMajor byte
	deviceSpace  string // "GRAY", "RGB ", "CMYK", "Lab "
	pcs          string // "XYZ ", "Lab "
	channels     int

	// Matrix/TRC representation (RGB or Gray)
	hasGrayTRC bool
	kTRC       *iccCurve

	hasRGBMatrix bool
	rgbMatrix    [9]float64 // D50 PCS XYZ columns [rXYZ, gXYZ, bXYZ]
	rTRC, gTRC   *iccCurve
	bTRC         *iccCurve

	hasMediaWhite bool
	mediaWhite    [3]float64 // wtpt tag (for AbsoluteColorimetric scaling)
	hasBlackPoint bool
	blackPoint    [3]float64 // bkpt tag or derived black point (for ISO 18619 BPC)

	// LUT representations by rendering intent (mft1, mft2, or mAB):
	// A2B0 = Perceptual, A2B1 = Relative/Absolute Colorimetric, A2B2 = Saturation.
	a2b0 *iccLUT
	a2b1 *iccLUT
	a2b2 *iccLUT
}

// parseICCProfile parses a raw ICC v2/v4 profile into an executable colour
// transform targeting sRGB.
func parseICCProfile(data []byte) (*iccColorProfile, error) {
	if len(data) < 132 {
		return nil, errInvalidICC
	}
	if string(data[36:40]) != "acsp" {
		return nil, errInvalidICC
	}
	p := &iccColorProfile{
		versionMajor: data[8],
		deviceSpace:  string(data[16:20]),
		pcs:          string(data[20:24]),
	}
	switch p.deviceSpace {
	case "GRAY":
		p.channels = 1
	case "RGB ", "Lab ", "XYZ ", "Luv ", "YCbr", "HSV ", "HLS ", "3CLR":
		p.channels = 3
	case "CMYK", "4CLR":
		p.channels = 4
	default:
		return nil, fmt.Errorf("gopdf: unsupported ICC colour space %q", p.deviceSpace)
	}
	if p.pcs != "XYZ " && p.pcs != "Lab " {
		return nil, fmt.Errorf("gopdf: unsupported ICC PCS %q", p.pcs)
	}

	tagCount := binary.BigEndian.Uint32(data[128:132])
	if tagCount > 1024 || uint64(132)+uint64(tagCount)*12 > uint64(len(data)) {
		return nil, errInvalidICC
	}
	type iccTagSlice struct {
		off  uint32
		size uint32
		raw  []byte
	}
	tags := make(map[string]iccTagSlice, tagCount)
	for i := uint32(0); i < tagCount; i++ {
		off := 132 + int(i)*12
		sig := string(data[off : off+4])
		tOff := binary.BigEndian.Uint32(data[off+4 : off+8])
		tSize := binary.BigEndian.Uint32(data[off+8 : off+12])
		if uint64(tOff)+uint64(tSize) > uint64(len(data)) || tSize < 4 {
			continue
		}
		if _, exists := tags[sig]; !exists {
			tags[sig] = iccTagSlice{off: tOff, size: tSize, raw: data[tOff : tOff+tSize]}
		}
	}

	curveCache := make(map[[2]uint32]*iccCurve)
	loadCurve := func(sig string) (*iccCurve, error) {
		ts, ok := tags[sig]
		if !ok {
			return nil, errInvalidICC
		}
		key := [2]uint32{ts.off, ts.size}
		if cached, ok := curveCache[key]; ok {
			return cached, nil
		}
		c, err := parseICCCurve(ts.raw)
		if err != nil {
			return nil, err
		}
		curveCache[key] = c
		return c, nil
	}

	// Gray Matrix/TRC
	if p.deviceSpace == "GRAY" {
		if c, err := loadCurve("kTRC"); err == nil {
			p.kTRC = c
			p.hasGrayTRC = true
		}
	}

	// RGB Matrix/TRC
	if p.deviceSpace == "RGB " {
		rXYZ, okR := parseICCXYZ(tags["rXYZ"].raw)
		gXYZ, okG := parseICCXYZ(tags["gXYZ"].raw)
		bXYZ, okB := parseICCXYZ(tags["bXYZ"].raw)
		rTRC, errR := loadCurve("rTRC")
		gTRC, errG := loadCurve("gTRC")
		bTRC, errB := loadCurve("bTRC")
		if okR && okG && okB && errR == nil && errG == nil && errB == nil {
			p.rgbMatrix = [9]float64{
				rXYZ[0], gXYZ[0], bXYZ[0],
				rXYZ[1], gXYZ[1], bXYZ[1],
				rXYZ[2], gXYZ[2], bXYZ[2],
			}
			p.rTRC, p.gTRC, p.bTRC = rTRC, gTRC, bTRC
			p.hasRGBMatrix = true
		}
	}

	// Media white point (wtpt) for AbsoluteColorimetric intent scaling.
	if wt, ok := parseICCXYZ(tags["wtpt"].raw); ok && wt[0] > 0 && wt[1] > 0 && wt[2] > 0 {
		p.mediaWhite = wt
		p.hasMediaWhite = true
	}
	// Media black point (bkpt) for ISO 18619 Black Point Compensation.
	if bk, ok := parseICCXYZ(tags["bkpt"].raw); ok && bk[0] >= 0 && bk[1] >= 0 && bk[2] >= 0 && bk[1] < 0.5 {
		p.blackPoint = bk
		p.hasBlackPoint = true
	}

	// A2B0 (Perceptual), A2B1 (Colorimetric), A2B2 (Saturation) LUTs (mft1, mft2, mAB).
	// Deduplicate shared tag offsets and enforce a cumulative CLUT sample budget.
	inputIsXYZ := p.deviceSpace == "XYZ "
	lutCache := make(map[[2]uint32]*iccLUT)
	totalCLUTSamples := 0
	loadLUT := func(tag string) *iccLUT {
		ts, ok := tags[tag]
		if !ok {
			return nil
		}
		key := [2]uint32{ts.off, ts.size}
		if cached, seen := lutCache[key]; seen {
			return cached
		}
		remaining := maxICCProfileCLUTSamples - totalCLUTSamples
		if remaining < 0 {
			remaining = 0
		}
		limit := maxICCCLUTSamples
		if remaining < limit {
			limit = remaining
		}
		lut, err := parseICCLUT(ts.raw, inputIsXYZ, limit)
		if err != nil || lut.inCh != p.channels || lut.outCh != 3 {
			lutCache[key] = nil
			return nil
		}
		totalCLUTSamples += lut.clutLen()
		lutCache[key] = lut
		return lut
	}
	p.a2b0 = loadLUT("A2B0")
	p.a2b1 = loadLUT("A2B1")
	p.a2b2 = loadLUT("A2B2")

	if !p.hasGrayTRC && !p.hasRGBMatrix && p.a2b0 == nil && p.a2b1 == nil && p.a2b2 == nil {
		return nil, fmt.Errorf("gopdf: ICC profile has no supported colour transform")
	}
	// ISO 18619 §4: compute the effective PCS black point by evaluating device
	// black through the profile's transform (falling back to bkpt tag if needed).
	var devBlack []float64
	if p.deviceSpace == "CMYK" {
		devBlack = []float64{1, 1, 1, 1}
	} else {
		devBlack = make([]float64, p.channels)
	}
	if xyz, ok := p.evalPCSXYZ(devBlack, "RelativeColorimetric"); ok && xyz[1] >= 0 && xyz[1] < 0.5 {
		p.blackPoint = xyz
		p.hasBlackPoint = true
	}
	return p, nil
}

func (p *iccColorProfile) evalPCSXYZ(v []float64, intent Name) ([3]float64, bool) {
	if lut := p.selectLUT(intent); lut != nil && len(v) >= p.channels {
		out := lut.eval(v[:p.channels])
		if p.pcs == "XYZ " {
			const scale = 65535.0 / 32768.0
			return [3]float64{out[0] * scale, out[1] * scale, out[2] * scale}, true
		}
		var L, a, b float64
		if lut.isMAB || lut.is8Bit {
			L = out[0] * 100.0
			a = out[1]*255.0 - 128.0
			b = out[2]*255.0 - 128.0
		} else {
			L = out[0] * (65535.0 / 65280.0) * 100.0
			a = out[1]*(65535.0/256.0) - 128.0
			b = out[2]*(65535.0/256.0) - 128.0
		}
		return labToXYZ(L, a, b, whiteD50), true
	}
	if p.hasGrayTRC && len(v) >= 1 {
		y := p.kTRC.eval(v[0])
		return [3]float64{whiteD50[0] * y, whiteD50[1] * y, whiteD50[2] * y}, true
	}
	if p.hasRGBMatrix && len(v) >= 3 {
		lin := [3]float64{p.rTRC.eval(v[0]), p.gTRC.eval(v[1]), p.bTRC.eval(v[2])}
		return mat3MulVec(p.rgbMatrix, lin), true
	}
	return [3]float64{}, false
}

func (p *iccColorProfile) selectLUT(intent Name) *iccLUT {
	switch intent {
	case "Perceptual":
		if p.a2b0 != nil {
			return p.a2b0
		}
		if p.a2b1 != nil {
			return p.a2b1
		}
		return p.a2b2
	case "Saturation":
		if p.a2b2 != nil {
			return p.a2b2
		}
		if p.a2b0 != nil {
			return p.a2b0
		}
		return p.a2b1
	default: // RelativeColorimetric, AbsoluteColorimetric, or unset
		if p.a2b1 != nil {
			return p.a2b1
		}
		if p.a2b0 != nil {
			return p.a2b0
		}
		return p.a2b2
	}
}

// toRGB converts device-space components (in [0, 1]) to sRGB [0, 1] using the
// default RelativeColorimetric rendering intent.
func (p *iccColorProfile) toRGB(v []float64) [3]float64 {
	return p.toRGBWithIntent(v, "RelativeColorimetric")
}

// toRGBWithIntent converts device-space components (in [0, 1]) to sRGB [0, 1],
// selecting A2B0/A2B1/A2B2 by rendering intent and applying media white-point
// scaling for AbsoluteColorimetric (ICC.1 Annex D.3).
func (p *iccColorProfile) toRGBWithIntent(v []float64, intent Name) [3]float64 {
	return p.toRGBWithOptions(v, intent, "")
}

// toRGBWithOptions converts device-space components to sRGB [0, 1] applying
// rendering intent selection, AbsoluteColorimetric media-white scaling, and
// ISO 18619 Black Point Compensation when bpc == "ON" (ISO 32000-2 §8.6.5.9).
func (p *iccColorProfile) toRGBWithOptions(v []float64, intent, bpc Name) [3]float64 {
	xyz, ok := p.evalPCSXYZ(v, intent)
	if !ok {
		rgb := componentsToRGB(v, [3]float64{})
		return [3]float64{iccClamp01(rgb[0]), iccClamp01(rgb[1]), iccClamp01(rgb[2])}
	}
	if intent == "AbsoluteColorimetric" && p.hasMediaWhite {
		xyz[0] *= p.mediaWhite[0] / whiteD50[0]
		xyz[1] *= p.mediaWhite[1] / whiteD50[1]
		xyz[2] *= p.mediaWhite[2] / whiteD50[2]
	} else if bpc == "ON" && p.hasBlackPoint && p.blackPoint[1] > 1e-6 && p.blackPoint[1] < 0.5 {
		// ISO 18619 linear XYZ scaling mapping source black point to PCS 0 while
		// holding D50 white point fixed (target sRGB black point is [0, 0, 0]).
		for j := 0; j < 3; j++ {
			denom := whiteD50[j] - p.blackPoint[j]
			if denom > 1e-6 {
				v := (xyz[j] - p.blackPoint[j]) * (whiteD50[j] / denom)
				if v < 0 {
					v = 0
				}
				xyz[j] = v
			}
		}
	}
	return xyzD50ToSRGB(xyz)
}

func s15Fixed16(b []byte) float64 {
	return float64(int32(binary.BigEndian.Uint32(b))) / 65536.0
}

func parseICCXYZ(b []byte) ([3]float64, bool) {
	if len(b) < 20 || string(b[0:4]) != "XYZ " {
		return [3]float64{}, false
	}
	return [3]float64{
		s15Fixed16(b[8:12]),
		s15Fixed16(b[12:16]),
		s15Fixed16(b[16:20]),
	}, true
}

func parseICCCurve(b []byte) (*iccCurve, error) {
	if len(b) < 12 {
		return nil, errInvalidICC
	}
	sig := string(b[0:4])
	switch sig {
	case "curv":
		count := binary.BigEndian.Uint32(b[8:12])
		if count == 0 {
			return &iccCurve{kind: iccCurveIdentity}, nil
		}
		if count == 1 {
			if len(b) < 14 {
				return nil, errInvalidICC
			}
			g := float64(binary.BigEndian.Uint16(b[12:14])) / 256.0
			return &iccCurve{kind: iccCurveGamma, gamma: g}, nil
		}
		if count > 65536 || uint64(12)+uint64(count)*2 > uint64(len(b)) {
			return nil, errInvalidICC
		}
		tbl := make([]float64, count)
		for i := uint32(0); i < count; i++ {
			tbl[i] = float64(binary.BigEndian.Uint16(b[12+i*2:14+i*2])) / 65535.0
		}
		return &iccCurve{kind: iccCurveTable, table: tbl}, nil

	case "para":
		fn := int(binary.BigEndian.Uint16(b[8:10]))
		want := [...]int{1, 3, 4, 5, 7}
		if fn < 0 || fn >= len(want) {
			return nil, errInvalidICC
		}
		nParams := want[fn]
		if len(b) < 12+nParams*4 {
			return nil, errInvalidICC
		}
		c := &iccCurve{kind: iccCurvePara, paraFn: fn}
		for i := 0; i < nParams; i++ {
			c.p[i] = s15Fixed16(b[12+i*4 : 16+i*4])
		}
		return c, nil
	}
	return nil, errInvalidICC
}

// maxICCCLUTSamples caps samples in any single LUT tag (standard 17^4*3 CMYK
// CLUTs have 250,563 samples; 33^3*3 RGB CLUTs have 107,811).
// maxICCProfileCLUTSamples caps cumulative samples across distinct LUT tags in
// a single ICC profile.
const (
	maxICCCLUTSamples        = 512 << 10
	maxICCProfileCLUTSamples = 768 << 10
)

func parseICCLUT(b []byte, inputIsXYZ bool, maxSamples int) (*iccLUT, error) {
	if len(b) < 12 {
		return nil, errInvalidICC
	}
	switch string(b[0:4]) {
	case "mft1":
		return parseICCMFT(b, true, inputIsXYZ, maxSamples)
	case "mft2":
		return parseICCMFT(b, false, inputIsXYZ, maxSamples)
	case "mAB ":
		return parseICCMABLimit(b, maxSamples)
	}
	return nil, errInvalidICC
}

func parseICCMFT(b []byte, is8 bool, inputIsXYZ bool, maxSamples int) (*iccLUT, error) {
	minHdr := 48
	if !is8 {
		minHdr = 52
	}
	if len(b) < minHdr {
		return nil, errInvalidICC
	}
	inCh := int(b[8])
	outCh := int(b[9])
	gridPts := int(b[10])
	if inCh < 1 || inCh > 4 || outCh != 3 || gridPts < 2 || gridPts > 65 {
		return nil, errInvalidICC
	}

	lut := &iccLUT{
		inCh:   inCh,
		outCh:  outCh,
		is8Bit: is8,
		grid:   make([]int, inCh),
	}
	for i := 0; i < 9; i++ {
		lut.matrix[i] = s15Fixed16(b[12+i*4 : 16+i*4])
	}
	// Per ICC.1:2001-04 §6.5.7-6.5.8, the 3x3 matrix applies only when the
	// input colour space is XYZ.
	if inputIsXYZ && inCh == 3 && !isIdentityMat3(lut.matrix) {
		lut.hasMatrix = true
	}
	for i := 0; i < inCh; i++ {
		lut.grid[i] = gridPts
	}

	inEnt, outEnt := 256, 256
	pos := 48
	if !is8 {
		inEnt = int(binary.BigEndian.Uint16(b[48:50]))
		outEnt = int(binary.BigEndian.Uint16(b[50:52]))
		pos = 52
	}
	if inEnt < 2 || outEnt < 2 || inEnt > 4096 || outEnt > 4096 {
		return nil, errInvalidICC
	}

	clutPts := 1
	for i := 0; i < inCh; i++ {
		clutPts *= gridPts
	}
	clutSamples := clutPts * outCh
	if clutSamples > maxSamples || clutSamples > maxICCCLUTSamples {
		return nil, errInvalidICC
	}

	sampleBytes := 2
	div := 65535.0
	if is8 {
		sampleBytes = 1
		div = 255.0
	}
	need := int64(pos) + int64(inCh*inEnt+clutSamples+outCh*outEnt)*int64(sampleBytes)
	if need > int64(len(b)) {
		return nil, errInvalidICC
	}

	readVal := func() float64 {
		if is8 {
			v := float64(b[pos]) / div
			pos++
			return v
		}
		v := float64(binary.BigEndian.Uint16(b[pos:pos+2])) / div
		pos += 2
		return v
	}

	lut.aCurves = make([]*iccCurve, inCh)
	for c := 0; c < inCh; c++ {
		tbl := make([]float64, inEnt)
		for i := 0; i < inEnt; i++ {
			tbl[i] = readVal()
		}
		lut.aCurves[c] = &iccCurve{kind: iccCurveTable, table: tbl}
	}

	if is8 {
		lut.clut8 = make([]uint8, clutSamples)
		copy(lut.clut8, b[pos:pos+clutSamples])
		pos += clutSamples
	} else {
		lut.clut16 = make([]uint16, clutSamples)
		for i := 0; i < clutSamples; i++ {
			lut.clut16[i] = binary.BigEndian.Uint16(b[pos : pos+2])
			pos += 2
		}
	}

	lut.bCurves = make([]*iccCurve, outCh)
	for c := 0; c < outCh; c++ {
		tbl := make([]float64, outEnt)
		for i := 0; i < outEnt; i++ {
			tbl[i] = readVal()
		}
		lut.bCurves[c] = &iccCurve{kind: iccCurveTable, table: tbl}
	}

	lut.computeStrides()
	return lut, nil
}

// parseICCMAB parses an mAB tag under the per-tag CLUT sample cap alone.
func parseICCMAB(b []byte) (*iccLUT, error) {
	return parseICCMABLimit(b, maxICCCLUTSamples)
}

// parseICCMABLimit parses an mAB tag whose CLUT may hold at most
// maxSamples samples (the profile's remaining budget).
func parseICCMABLimit(b []byte, maxSamples int) (*iccLUT, error) {
	if len(b) < 32 {
		return nil, errInvalidICC
	}
	inCh := int(b[8])
	outCh := int(b[9])
	if inCh < 1 || inCh > 4 || outCh != 3 {
		return nil, errInvalidICC
	}
	bOffU := binary.BigEndian.Uint32(b[12:16])
	matOffU := binary.BigEndian.Uint32(b[16:20])
	mOffU := binary.BigEndian.Uint32(b[20:24])
	clutOffU := binary.BigEndian.Uint32(b[24:28])
	aOffU := binary.BigEndian.Uint32(b[28:32])

	lut := &iccLUT{
		inCh:  inCh,
		outCh: outCh,
		isMAB: true,
	}

	readCurves := func(offU uint32, count int) ([]*iccCurve, error) {
		if offU == 0 {
			return nil, nil
		}
		if offU < 32 || uint64(offU) >= uint64(len(b)) {
			return nil, errInvalidICC
		}
		curves := make([]*iccCurve, count)
		pos := int(offU)
		for i := 0; i < count; i++ {
			if pos < 0 || pos > len(b) || 12 > len(b)-pos {
				return nil, errInvalidICC
			}
			c, err := parseICCCurve(b[pos:])
			if err != nil {
				return nil, err
			}
			curves[i] = c
			step, err := iccCurveByteLen(b[pos:])
			if err != nil {
				return nil, err
			}
			// Curves in mAB are 4-byte aligned.
			aligned := (step + 3) &^ 3
			if aligned < 0 || aligned > len(b)-pos {
				if i+1 < count {
					return nil, errInvalidICC
				}
				pos = len(b)
			} else {
				pos += aligned
			}
		}
		return curves, nil
	}

	var err error
	if lut.aCurves, err = readCurves(aOffU, inCh); err != nil {
		return nil, err
	}
	if lut.mCurves, err = readCurves(mOffU, outCh); err != nil {
		return nil, err
	}
	if lut.bCurves, err = readCurves(bOffU, outCh); err != nil {
		return nil, err
	}

	if matOffU != 0 {
		if matOffU < 32 || uint64(matOffU) > uint64(len(b)) {
			return nil, errInvalidICC
		}
		matOff := int(matOffU)
		if 48 > len(b)-matOff {
			return nil, errInvalidICC
		}
		lut.hasMatrix = true
		for i := 0; i < 9; i++ {
			lut.matrix[i] = s15Fixed16(b[matOff+i*4 : matOff+i*4+4])
		}
		for i := 0; i < 3; i++ {
			lut.offset[i] = s15Fixed16(b[matOff+36+i*4 : matOff+40+i*4])
		}
	}

	if clutOffU != 0 {
		if clutOffU < 32 || uint64(clutOffU) > uint64(len(b)) {
			return nil, errInvalidICC
		}
		clutOff := int(clutOffU)
		if 20 > len(b)-clutOff {
			return nil, errInvalidICC
		}
		lut.grid = make([]int, inCh)
		clutPts := 1
		for i := 0; i < inCh; i++ {
			g := int(b[clutOff+i])
			if g < 2 || g > 65 {
				return nil, errInvalidICC
			}
			lut.grid[i] = g
			clutPts *= g
		}
		prec := b[clutOff+16]
		if prec != 1 && prec != 2 {
			return nil, errInvalidICC
		}
		clutSamples := clutPts * outCh
		if clutSamples > maxSamples || clutSamples > maxICCCLUTSamples {
			return nil, errInvalidICC
		}
		dataStart := clutOff + 20
		if clutSamples*int(prec) > len(b)-dataStart {
			return nil, errInvalidICC
		}
		if prec == 1 {
			lut.clut8 = make([]uint8, clutSamples)
			copy(lut.clut8, b[dataStart:dataStart+clutSamples])
		} else {
			lut.clut16 = make([]uint16, clutSamples)
			for i := 0; i < clutSamples; i++ {
				lut.clut16[i] = binary.BigEndian.Uint16(b[dataStart+i*2 : dataStart+i*2+2])
			}
		}
		lut.computeStrides()
	}

	return lut, nil
}

func iccCurveByteLen(b []byte) (int, error) {
	if len(b) < 12 {
		return 0, errInvalidICC
	}
	switch string(b[0:4]) {
	case "curv":
		count := binary.BigEndian.Uint32(b[8:12])
		if count > 65536 {
			return 0, errInvalidICC
		}
		return 12 + int(count)*2, nil
	case "para":
		fn := int(binary.BigEndian.Uint16(b[8:10]))
		want := [...]int{1, 3, 4, 5, 7}
		if fn < 0 || fn >= len(want) {
			return 0, errInvalidICC
		}
		return 12 + want[fn]*4, nil
	}
	return 0, errInvalidICC
}

func (l *iccLUT) computeStrides() {
	l.clutStride = make([]int, l.inCh)
	stride := 1
	for i := l.inCh - 1; i >= 0; i-- {
		l.clutStride[i] = stride
		stride *= l.grid[i]
	}
}

// eval evaluates the LUT pipeline from device channels [0..1] to 3 PCS outputs [0..1].
func (l *iccLUT) eval(in []float64) [3]float64 {
	var cur [4]float64
	if !l.isMAB && l.hasMatrix && l.inCh == 3 {
		mv := mat3MulVec(l.matrix, [3]float64{
			iccClamp01(in[0]),
			iccClamp01(in[1]),
			iccClamp01(in[2]),
		})
		cur[0], cur[1], cur[2] = iccClamp01(mv[0]), iccClamp01(mv[1]), iccClamp01(mv[2])
	} else {
		for i := 0; i < l.inCh; i++ {
			cur[i] = iccClamp01(in[i])
		}
	}
	for i := 0; i < l.inCh; i++ {
		if i < len(l.aCurves) && l.aCurves[i] != nil {
			cur[i] = l.aCurves[i].eval(cur[i])
		}
	}

	var mid [3]float64
	if l.clutLen() > 0 {
		mid = l.interpCLUT(cur[:l.inCh])
	} else {
		for i := 0; i < 3 && i < l.inCh; i++ {
			mid[i] = cur[i]
		}
	}

	if l.isMAB {
		for i := 0; i < 3; i++ {
			if i < len(l.mCurves) && l.mCurves[i] != nil {
				mid[i] = l.mCurves[i].eval(mid[i])
			}
		}
		if l.hasMatrix {
			mv := mat3MulVec(l.matrix, mid)
			mid = [3]float64{
				iccClamp01(mv[0] + l.offset[0]),
				iccClamp01(mv[1] + l.offset[1]),
				iccClamp01(mv[2] + l.offset[2]),
			}
		}
	}

	var out [3]float64
	for i := 0; i < 3; i++ {
		v := mid[i]
		if i < len(l.bCurves) && l.bCurves[i] != nil {
			v = l.bCurves[i].eval(v)
		}
		out[i] = iccClamp01(v)
	}
	return out
}

// interpCLUT performs N-dimensional (1D..4D) multilinear interpolation over
// l.clut8, l.clut16 or l.clut, whichever holds the table.
func (l *iccLUT) interpCLUT(coords []float64) [3]float64 {
	var lo, hi [4]int
	var frac [4]float64
	for d := 0; d < l.inCh; d++ {
		maxIdx := l.grid[d] - 1
		if maxIdx <= 0 {
			lo[d], hi[d], frac[d] = 0, 0, 0
			continue
		}
		pos := iccClamp01(coords[d]) * float64(maxIdx)
		if math.IsNaN(pos) || math.IsInf(pos, -1) || pos <= 0 {
			lo[d], hi[d], frac[d] = 0, 0, 0
			continue
		}
		if math.IsInf(pos, 1) || pos >= float64(maxIdx) {
			lo[d], hi[d], frac[d] = maxIdx, maxIdx, 0
			continue
		}
		i0 := int(pos)
		if i0 < 0 {
			i0 = 0
		}
		if i0 >= maxIdx {
			lo[d], hi[d], frac[d] = maxIdx, maxIdx, 0
		} else {
			lo[d], hi[d], frac[d] = i0, i0+1, pos-float64(i0)
		}
	}

	switch {
	case len(l.clut8) > 0:
		return interpCLUTSamples(l, l.clut8, &lo, &hi, &frac, 1.0/255.0)
	case len(l.clut16) > 0:
		return interpCLUTSamples(l, l.clut16, &lo, &hi, &frac, 1.0/65535.0)
	}
	return interpCLUTSamples(l, l.clut, &lo, &hi, &frac, 1)
}

// interpCLUTSamples weights the 2^inCh corners of the grid cell found by
// interpCLUT, reading samples of whichever width the table holds and
// scaling the sum to [0, 1]. Corners outside the table are skipped.
func interpCLUTSamples[T uint8 | uint16 | float64](l *iccLUT, samples []T, lo, hi *[4]int, frac *[4]float64, scale float64) [3]float64 {
	var out [3]float64
	corners := 1 << uint(l.inCh)
	for mask := 0; mask < corners; mask++ {
		w := 1.0
		idx := 0
		for d := 0; d < l.inCh; d++ {
			if mask&(1<<uint(d)) != 0 {
				w *= frac[d]
				idx += hi[d] * l.clutStride[d]
			} else {
				w *= 1.0 - frac[d]
				idx += lo[d] * l.clutStride[d]
			}
		}
		if w == 0 || math.IsNaN(w) {
			continue
		}
		base := idx * l.outCh
		if base < 0 || base+2 >= len(samples) {
			continue
		}
		out[0] += w * float64(samples[base+0])
		out[1] += w * float64(samples[base+1])
		out[2] += w * float64(samples[base+2])
	}
	out[0] *= scale
	out[1] *= scale
	out[2] *= scale
	return out
}
