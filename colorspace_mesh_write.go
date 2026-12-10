package gopdf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
)

// Colour space writers (CalGray, CalRGB, Lab, Indexed, DeviceN; ISO 32000-1
// §8.6.5–8.6.6), Sampled Function (Type 0) writing (§7.10.2), and Mesh Shading
// Types 5 (Lattice), 6 (Coons Patch), and 7 (Tensor-Product Patch) writing
// (§8.7.4.5.6–8.7.4.5.8).

// CustomColorSpace is a calibrated, indexed, or DeviceN colour space registered
// on a Document and selected with Page.SetFillColorSpace / SetStrokeColorSpace.
type CustomColorSpace struct {
	doc         *Document
	index       int
	nComponents int
	def         any // PDF Array value (may contain rawRef)
}

func (d *Document) addCustomColorSpace(n int, def any) *CustomColorSpace {
	cs := &CustomColorSpace{
		doc:         d,
		index:       len(d.customCS),
		nComponents: n,
		def:         def,
	}
	d.customCS = append(d.customCS, cs)
	return cs
}

func isFiniteFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func meshClamp01(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}

// DefineCalGrayColorSpace defines a [/CalGray ...] calibrated grayscale space
// (ISO 32000-1 §8.6.5.2). whitePoint defaults to D65 if zero; gamma defaults to 1.
func (d *Document) DefineCalGrayColorSpace(whitePoint, blackPoint [3]float64, gamma float64) (*CustomColorSpace, error) {
	if !allFinite(whitePoint[:]) || !allFinite(blackPoint[:]) || !isFiniteFloat(gamma) {
		return nil, errors.New("gopdf: CalGray parameters must be finite")
	}
	if whitePoint[0] <= 0 || whitePoint[1] <= 0 || whitePoint[2] <= 0 {
		whitePoint = [3]float64{0.9505, 1.0, 1.0890}
	}
	if gamma <= 0 {
		gamma = 1.0
	}
	dict := Dict{
		"WhitePoint": Array{whitePoint[0], whitePoint[1], whitePoint[2]},
		"Gamma":      gamma,
	}
	if blackPoint != [3]float64{} {
		dict["BlackPoint"] = Array{blackPoint[0], blackPoint[1], blackPoint[2]}
	}
	return d.addCustomColorSpace(1, Array{Name("CalGray"), dict}), nil
}

// DefineCalRGBColorSpace defines a [/CalRGB ...] calibrated RGB space
// (ISO 32000-1 §8.6.5.3). Zero whitePoint/gamma/matrix default to sRGB/D65.
func (d *Document) DefineCalRGBColorSpace(whitePoint, blackPoint [3]float64, gamma [3]float64, matrix [9]float64) (*CustomColorSpace, error) {
	if !allFinite(whitePoint[:]) || !allFinite(blackPoint[:]) || !allFinite(gamma[:]) || !allFinite(matrix[:]) {
		return nil, errors.New("gopdf: CalRGB parameters must be finite")
	}
	if whitePoint[0] <= 0 || whitePoint[1] <= 0 || whitePoint[2] <= 0 {
		whitePoint = [3]float64{0.9505, 1.0, 1.0890}
	}
	if gamma[0] <= 0 || gamma[1] <= 0 || gamma[2] <= 0 {
		gamma = [3]float64{2.2, 2.2, 2.2}
	}
	if matrix == [9]float64{} {
		// D65 sRGB XYZ column matrix [XA YA ZA XB YB ZB XC YC ZC].
		matrix = [9]float64{
			0.4124, 0.2126, 0.0193,
			0.3576, 0.7152, 0.1192,
			0.1805, 0.0722, 0.9505,
		}
	}
	m := make(Array, 9)
	for i, v := range matrix {
		m[i] = v
	}
	dict := Dict{
		"WhitePoint": Array{whitePoint[0], whitePoint[1], whitePoint[2]},
		"Gamma":      Array{gamma[0], gamma[1], gamma[2]},
		"Matrix":     m,
	}
	if blackPoint != [3]float64{} {
		dict["BlackPoint"] = Array{blackPoint[0], blackPoint[1], blackPoint[2]}
	}
	return d.addCustomColorSpace(3, Array{Name("CalRGB"), dict}), nil
}

// DefineLabColorSpace defines a [/Lab ...] CIE 1976 L*a*b* colour space
// (ISO 32000-1 §8.6.5.4). Zero whitePoint defaults to D65; zero ranges default
// to [-100, 100].
func (d *Document) DefineLabColorSpace(whitePoint, blackPoint [3]float64, aRange, bRange [2]float64) (*CustomColorSpace, error) {
	if !allFinite(whitePoint[:]) || !allFinite(blackPoint[:]) || !allFinite(aRange[:]) || !allFinite(bRange[:]) {
		return nil, errors.New("gopdf: Lab parameters must be finite")
	}
	if whitePoint[0] <= 0 || whitePoint[1] <= 0 || whitePoint[2] <= 0 {
		whitePoint = [3]float64{0.9505, 1.0, 1.0890}
	}
	if aRange[0] == 0 && aRange[1] == 0 {
		aRange = [2]float64{-100, 100}
	}
	if bRange[0] == 0 && bRange[1] == 0 {
		bRange = [2]float64{-100, 100}
	}
	dict := Dict{
		"WhitePoint": Array{whitePoint[0], whitePoint[1], whitePoint[2]},
		"Range":      Array{aRange[0], aRange[1], bRange[0], bRange[1]},
	}
	if blackPoint != [3]float64{} {
		dict["BlackPoint"] = Array{blackPoint[0], blackPoint[1], blackPoint[2]}
	}
	return d.addCustomColorSpace(3, Array{Name("Lab"), dict}), nil
}

// DefineIndexedColorSpace defines an [/Indexed /DeviceRGB hival lookup]
// palette colour space with 1..256 colours (ISO 32000-1 §8.6.6.3).
func (d *Document) DefineIndexedColorSpace(palette []Color) (*CustomColorSpace, error) {
	if len(palette) == 0 || len(palette) > 256 {
		return nil, fmt.Errorf("gopdf: Indexed palette must have 1..256 entries (got %d)", len(palette))
	}
	table := make([]byte, len(palette)*3)
	for i, c := range palette {
		table[i*3] = c.R
		table[i*3+1] = c.G
		table[i*3+2] = c.B
	}
	return d.addCustomColorSpace(1, Array{
		Name("Indexed"),
		Name("DeviceRGB"),
		int64(len(palette) - 1),
		String(table),
	}), nil
}

// DefineDeviceNColorSpace defines a [/DeviceN ...] multi-colorant spot colour
// space with DeviceCMYK alternate, a Type 4 PostScript tint transform, and
// /Attributes /Colorants entries (ISO 32000-1 §8.6.6.5).
//
// If psTintTransform is empty, a linear subtractive CMYK combining program is
// generated automatically from cmykFallbacks (one [4]float64 per colorant).
func (d *Document) DefineDeviceNColorSpace(colorants []string, cmykFallbacks [][4]float64, psTintTransform string) (*CustomColorSpace, error) {
	n := len(colorants)
	if n == 0 {
		return nil, errors.New("gopdf: DeviceN requires at least one colorant")
	}
	if len(cmykFallbacks) < n {
		return nil, fmt.Errorf("gopdf: DeviceN requires %d CMYK fallbacks (got %d)", n, len(cmykFallbacks))
	}
	names := make(Array, n)
	dom := make(Array, 0, n*2)
	attrColorants := Dict{}
	for i, name := range colorants {
		if name == "" {
			return nil, errors.New("gopdf: DeviceN colorant name must not be empty")
		}
		names[i] = Name(name)
		dom = append(dom, 0.0, 1.0)
		fb := cmykFallbacks[i]
		if !allFinite(fb[:]) {
			return nil, errors.New("gopdf: DeviceN CMYK fallbacks must be finite")
		}
		// Add individual Separation definition in /Attributes /Colorants (Table 71).
		attrColorants[Name(name)] = Array{
			Name("Separation"),
			Name(name),
			Name("DeviceCMYK"),
			Dict{
				"FunctionType": int64(2),
				"Domain":       Array{0.0, 1.0},
				"C0":           Array{0.0, 0.0, 0.0, 0.0},
				"C1":           Array{meshClamp01(fb[0]), meshClamp01(fb[1]), meshClamp01(fb[2]), meshClamp01(fb[3])},
				"N":            1.0,
			},
		}
	}

	prog := strings.TrimSpace(psTintTransform)
	if prog == "" {
		// Build a valid Type 4 PostScript calculator program combining N inks
		// into 4 CMYK channels: for each channel c=0..3, sum_i(ink_i * fb[i][c]),
		// clamped to [0, 1].
		// Stack on entry: [t_0, t_1, ..., t_{n-1}] (t_{n-1} is top, index 0).
		var sb strings.Builder
		sb.WriteString("{ ")
		for ch := 0; ch < 4; ch++ {
			for i := 0; i < n; i++ {
				// Index of t_i from current top:
				// ch channels have already been pushed above the original n inputs,
				// plus i>0 puts an accumulator on top.
				idx := (n - 1 - i) + ch
				if i > 0 {
					idx++
				}
				fmt.Fprintf(&sb, "%d index %s mul ", idx, fl(meshClamp01(cmykFallbacks[i][ch])))
				if i > 0 {
					sb.WriteString("add ")
				}
			}
			// Clamp channel to 1.0: dup 1 gt { pop 1 } if
			sb.WriteString("dup 1 gt { pop 1 } if ")
		}
		// Roll the 4 outputs under the n inputs and pop the n inputs.
		fmt.Fprintf(&sb, "%d 4 roll ", n+4)
		for i := 0; i < n; i++ {
			sb.WriteString("pop ")
		}
		sb.WriteString("}")
		prog = sb.String()
	} else if !strings.HasPrefix(prog, "{") {
		prog = "{ " + prog + " }"
	}

	fnRef := rawRef(len(d.raw))
	d.raw = append(d.raw, &rawStream{
		dict: Dict{
			"FunctionType": int64(4),
			"Domain":       dom,
			"Range":        Array{0.0, 1.0, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0},
		},
		data: []byte(prog),
	})
	attrs := Dict{
		"Subtype":   Name("DeviceN"),
		"Colorants": attrColorants,
	}
	return d.addCustomColorSpace(n, Array{
		Name("DeviceN"),
		names,
		Name("DeviceCMYK"),
		fnRef,
		attrs,
	}), nil
}

// SetFillColorSpace selects a CustomColorSpace (CalGray, CalRGB, Lab, Indexed,
// or DeviceN) for non-stroking operations and sets its component values.
func (p *Page) SetFillColorSpace(cs *CustomColorSpace, components ...float64) {
	if cs == nil || p == nil || p.doc == nil || cs.doc != p.doc ||
		cs.index < 0 || cs.index >= len(p.doc.customCS) || p.doc.customCS[cs.index] != cs ||
		len(components) < cs.nComponents {
		return
	}
	vals := make([]string, cs.nComponents)
	for i := 0; i < cs.nComponents; i++ {
		if !isFiniteFloat(components[i]) {
			return
		}
		vals[i] = fl(components[i])
	}
	p.state.fill = nil
	p.op("/%s cs %s scn", p.resName("CCS", cs.index+1), strings.Join(vals, " "))
}

// SetStrokeColorSpace selects a CustomColorSpace (CalGray, CalRGB, Lab,
// Indexed, or DeviceN) for stroking operations and sets its component values.
func (p *Page) SetStrokeColorSpace(cs *CustomColorSpace, components ...float64) {
	if cs == nil || p == nil || p.doc == nil || cs.doc != p.doc ||
		cs.index < 0 || cs.index >= len(p.doc.customCS) || p.doc.customCS[cs.index] != cs ||
		len(components) < cs.nComponents {
		return
	}
	vals := make([]string, cs.nComponents)
	for i := 0; i < cs.nComponents; i++ {
		if !isFiniteFloat(components[i]) {
			return
		}
		vals[i] = fl(components[i])
	}
	p.state.stroke = nil
	p.op("/%s CS %s SCN", p.resName("CCS", cs.index+1), strings.Join(vals, " "))
}

// --- Sampled Function (Type 0) Writing (§7.10.2) ---

// SampledFunctionSpec describes a PDF Type 0 sampled function stream.
type SampledFunctionSpec struct {
	Domain        []float64 // 2*m values
	Range         []float64 // 2*n values
	Size          []int     // m sample counts
	BitsPerSample int       // 8 (default) or 16
	Order         int       // 1 (linear, default) or 3 (cubic spline)
	Samples       []float64 // product(Size)*n values in [0, 1]
}

// NewSampledFunctionStream builds a PDF Type 0 sampled function stream object
// (ISO 32000-1 §7.10.2, Table 40).
func NewSampledFunctionStream(spec SampledFunctionSpec) (*Stream, error) {
	m := len(spec.Size)
	if m == 0 || len(spec.Domain) < 2*m || len(spec.Range) < 2 || len(spec.Range)%2 != 0 {
		return nil, errors.New("gopdf: invalid SampledFunctionSpec dimensions")
	}
	if !allFinite(spec.Domain[:2*m]) || !allFinite(spec.Range) {
		return nil, errors.New("gopdf: SampledFunctionSpec Domain and Range must be finite")
	}
	nOut := len(spec.Range) / 2
	total := nOut
	sizeArr := make(Array, m)
	for i, s := range spec.Size {
		if s <= 0 {
			return nil, errors.New("gopdf: SampledFunctionSpec Size entries must be positive")
		}
		if s > math.MaxInt/total {
			return nil, errors.New("gopdf: SampledFunctionSpec Size product overflows")
		}
		total *= s
		sizeArr[i] = int64(s)
	}
	if len(spec.Samples) < total {
		return nil, fmt.Errorf("gopdf: SampledFunctionSpec expects %d samples, got %d", total, len(spec.Samples))
	}
	bps := spec.BitsPerSample
	if bps == 0 {
		bps = 8
	}
	if bps != 8 && bps != 16 {
		return nil, fmt.Errorf("gopdf: SampledFunctionSpec BitsPerSample must be 8 or 16 (got %d)", bps)
	}
	order := spec.Order
	if order != 3 {
		order = 1
	}
	for i := 0; i < total; i++ {
		if !isFiniteFloat(spec.Samples[i]) {
			return nil, fmt.Errorf("gopdf: SampledFunctionSpec sample %d is not finite", i)
		}
	}
	var raw bytes.Buffer
	if bps == 8 {
		for i := 0; i < total; i++ {
			raw.WriteByte(byte(math.Round(meshClamp01(spec.Samples[i]) * 255)))
		}
	} else {
		var tmp [2]byte
		for i := 0; i < total; i++ {
			binary.BigEndian.PutUint16(tmp[:], uint16(math.Round(meshClamp01(spec.Samples[i])*65535)))
			raw.Write(tmp[:])
		}
	}
	dict := Dict{
		"FunctionType":  int64(0),
		"Domain":        floatSliceToArray(spec.Domain[:2*m]),
		"Range":         floatSliceToArray(spec.Range),
		"Size":          sizeArr,
		"BitsPerSample": int64(bps),
		"Order":         int64(order),
	}
	return NewFilteredStream(dict, raw.Bytes(), FilterFlate)
}

// PaintSampledGradient fills the current clipping region with an axial
// gradient backed by a Type 0 sampled function (order 1 = linear, 3 = cubic
// spline, ISO 32000-1 §7.10.2).
func (p *Page) PaintSampledGradient(x0, y0, x1, y1 float64, order int, colors []Color) error {
	if len(colors) < 2 {
		return errors.New("gopdf: PaintSampledGradient requires at least 2 colour samples")
	}
	if !isFiniteFloat(x0) || !isFiniteFloat(y0) || !isFiniteFloat(x1) || !isFiniteFloat(y1) {
		return errors.New("gopdf: PaintSampledGradient coordinates must be finite")
	}
	if order != 3 {
		order = 1
	}
	buf := make([]byte, len(colors)*3)
	for i, c := range colors {
		buf[i*3] = c.R
		buf[i*3+1] = c.G
		buf[i*3+2] = c.B
	}
	idx := p.doc.addShading(&shading{
		kind:         10, // axial with Type 0 sampled function
		coords:       []float64{x0, p.flip(y0), x1, p.flip(y1)},
		sampleCount:  len(colors),
		sampleOrder:  order,
		sampleStream: buf,
	})
	p.op("/%s sh", p.resName("Sh", idx+1))
	return nil
}

// --- Mesh Shading Types 5 (Lattice), 6 (Coons Patch), 7 (Tensor Patch) ---

// PaintLatticeMesh fills the current clipping region with a Type 5
// lattice-form Gouraud-shaded triangle mesh (ISO 32000-1 §8.7.4.5.6).
// verticesPerRow must be >= 2 and len(vertices) must be a multiple of
// verticesPerRow with at least 2 rows.
func (p *Page) PaintLatticeMesh(verticesPerRow int, vertices []MeshVertex) error {
	if verticesPerRow < 2 || len(vertices) == 0 || len(vertices)/verticesPerRow < 2 || len(vertices)%verticesPerRow != 0 {
		return fmt.Errorf("gopdf: lattice mesh requires verticesPerRow>=2 and at least 2 full rows (got vpr=%d, n=%d)",
			verticesPerRow, len(vertices))
	}
	minX, maxX := math.Inf(1), math.Inf(-1)
	minY, maxY := math.Inf(1), math.Inf(-1)
	pdfPts := make([][2]float64, len(vertices))
	for i, v := range vertices {
		if !isFiniteFloat(v.X) || !isFiniteFloat(v.Y) {
			return fmt.Errorf("gopdf: lattice mesh vertex %d has non-finite coordinate (%v, %v)", i, v.X, v.Y)
		}
		py := p.flip(v.Y)
		if !isFiniteFloat(py) {
			return fmt.Errorf("gopdf: lattice mesh vertex %d has non-finite flipped coordinate (%v, %v)", i, v.X, v.Y)
		}
		pdfPts[i] = [2]float64{v.X, py}
		if v.X < minX {
			minX = v.X
		}
		if v.X > maxX {
			maxX = v.X
		}
		if py < minY {
			minY = py
		}
		if py > maxY {
			maxY = py
		}
	}
	if !isFiniteFloat(minX) || !isFiniteFloat(maxX) || !isFiniteFloat(minY) || !isFiniteFloat(maxY) ||
		!isFiniteFloat(maxX-minX) || !isFiniteFloat(maxY-minY) {
		return errors.New("gopdf: lattice mesh coordinate bounds overflow")
	}
	if maxX == minX {
		maxX = minX + 1
	}
	if maxY == minY {
		maxY = minY + 1
	}
	var buf bytes.Buffer
	var tmp [2]byte
	for i, v := range vertices {
		ux := uint16(math.Round(meshClamp01((pdfPts[i][0]-minX)/(maxX-minX)) * 65535))
		uy := uint16(math.Round(meshClamp01((pdfPts[i][1]-minY)/(maxY-minY)) * 65535))
		binary.BigEndian.PutUint16(tmp[:], ux)
		buf.Write(tmp[:])
		binary.BigEndian.PutUint16(tmp[:], uy)
		buf.Write(tmp[:])
		buf.WriteByte(v.Color.R)
		buf.WriteByte(v.Color.G)
		buf.WriteByte(v.Color.B)
	}
	idx := p.doc.addShading(&shading{
		kind:       5,
		meshVPR:    verticesPerRow,
		meshDecode: [4]float64{minX, maxX, minY, maxY},
		meshData:   buf.Bytes(),
	})
	p.op("/%s sh", p.resName("Sh", idx+1))
	return nil
}

// CoonsPatch defines one Type 6 Coons patch (ISO 32000-1 §8.7.4.5.7, Figure 76):
// 12 boundary cubic Bézier control points in page top-left coordinates and 4
// corner colours.
type CoonsPatch struct {
	Points [12][2]float64
	Colors [4]Color
}

// PaintCoonsPatchMesh fills the current clipping region with a Type 6 Coons
// patch mesh shading (ISO 32000-1 §8.7.4.5.7).
func (p *Page) PaintCoonsPatchMesh(patches []CoonsPatch) error {
	if len(patches) == 0 {
		return errors.New("gopdf: PaintCoonsPatchMesh requires at least one patch")
	}
	minX, maxX := math.Inf(1), math.Inf(-1)
	minY, maxY := math.Inf(1), math.Inf(-1)
	for pi, pt := range patches {
		for qi, xy := range pt.Points {
			if !isFiniteFloat(xy[0]) || !isFiniteFloat(xy[1]) {
				return fmt.Errorf("gopdf: Coons patch %d point %d has non-finite coordinate (%v, %v)", pi, qi, xy[0], xy[1])
			}
			py := p.flip(xy[1])
			if !isFiniteFloat(py) {
				return fmt.Errorf("gopdf: Coons patch %d point %d has non-finite flipped coordinate (%v, %v)", pi, qi, xy[0], xy[1])
			}
			if xy[0] < minX {
				minX = xy[0]
			}
			if xy[0] > maxX {
				maxX = xy[0]
			}
			if py < minY {
				minY = py
			}
			if py > maxY {
				maxY = py
			}
		}
	}
	if !isFiniteFloat(minX) || !isFiniteFloat(maxX) || !isFiniteFloat(minY) || !isFiniteFloat(maxY) ||
		!isFiniteFloat(maxX-minX) || !isFiniteFloat(maxY-minY) {
		return errors.New("gopdf: Coons patch coordinate bounds overflow")
	}
	if maxX == minX {
		maxX = minX + 1
	}
	if maxY == minY {
		maxY = minY + 1
	}
	var buf bytes.Buffer
	var tmp [2]byte
	for _, pt := range patches {
		buf.WriteByte(0) // flag 0: standalone patch (12 points + 4 colors)
		for _, xy := range pt.Points {
			ux := uint16(math.Round(meshClamp01((xy[0]-minX)/(maxX-minX)) * 65535))
			uy := uint16(math.Round(meshClamp01((p.flip(xy[1])-minY)/(maxY-minY)) * 65535))
			binary.BigEndian.PutUint16(tmp[:], ux)
			buf.Write(tmp[:])
			binary.BigEndian.PutUint16(tmp[:], uy)
			buf.Write(tmp[:])
		}
		for _, c := range pt.Colors {
			buf.WriteByte(c.R)
			buf.WriteByte(c.G)
			buf.WriteByte(c.B)
		}
	}
	idx := p.doc.addShading(&shading{
		kind:       6,
		meshDecode: [4]float64{minX, maxX, minY, maxY},
		meshData:   buf.Bytes(),
	})
	p.op("/%s sh", p.resName("Sh", idx+1))
	return nil
}

// TensorPatch defines one Type 7 tensor-product patch (ISO 32000-1 §8.7.4.5.8,
// Figure 77): 16 control points (12 boundary + 4 interior) in page top-left
// coordinates and 4 corner colours.
type TensorPatch struct {
	Points [16][2]float64
	Colors [4]Color
}

// PaintTensorPatchMesh fills the current clipping region with a Type 7
// tensor-product patch mesh shading (ISO 32000-1 §8.7.4.5.8).
func (p *Page) PaintTensorPatchMesh(patches []TensorPatch) error {
	if len(patches) == 0 {
		return errors.New("gopdf: PaintTensorPatchMesh requires at least one patch")
	}
	minX, maxX := math.Inf(1), math.Inf(-1)
	minY, maxY := math.Inf(1), math.Inf(-1)
	for pi, pt := range patches {
		for qi, xy := range pt.Points {
			if !isFiniteFloat(xy[0]) || !isFiniteFloat(xy[1]) {
				return fmt.Errorf("gopdf: Tensor patch %d point %d has non-finite coordinate (%v, %v)", pi, qi, xy[0], xy[1])
			}
			py := p.flip(xy[1])
			if !isFiniteFloat(py) {
				return fmt.Errorf("gopdf: Tensor patch %d point %d has non-finite flipped coordinate (%v, %v)", pi, qi, xy[0], xy[1])
			}
			if xy[0] < minX {
				minX = xy[0]
			}
			if xy[0] > maxX {
				maxX = xy[0]
			}
			if py < minY {
				minY = py
			}
			if py > maxY {
				maxY = py
			}
		}
	}
	if !isFiniteFloat(minX) || !isFiniteFloat(maxX) || !isFiniteFloat(minY) || !isFiniteFloat(maxY) ||
		!isFiniteFloat(maxX-minX) || !isFiniteFloat(maxY-minY) {
		return errors.New("gopdf: Tensor patch coordinate bounds overflow")
	}
	if maxX == minX {
		maxX = minX + 1
	}
	if maxY == minY {
		maxY = minY + 1
	}
	var buf bytes.Buffer
	var tmp [2]byte
	for _, pt := range patches {
		buf.WriteByte(0) // flag 0: standalone patch (16 points + 4 colors)
		for _, xy := range pt.Points {
			ux := uint16(math.Round(meshClamp01((xy[0]-minX)/(maxX-minX)) * 65535))
			uy := uint16(math.Round(meshClamp01((p.flip(xy[1])-minY)/(maxY-minY)) * 65535))
			binary.BigEndian.PutUint16(tmp[:], ux)
			buf.Write(tmp[:])
			binary.BigEndian.PutUint16(tmp[:], uy)
			buf.Write(tmp[:])
		}
		for _, c := range pt.Colors {
			buf.WriteByte(c.R)
			buf.WriteByte(c.G)
			buf.WriteByte(c.B)
		}
	}
	idx := p.doc.addShading(&shading{
		kind:       7,
		meshDecode: [4]float64{minX, maxX, minY, maxY},
		meshData:   buf.Bytes(),
	})
	p.op("/%s sh", p.resName("Sh", idx+1))
	return nil
}
