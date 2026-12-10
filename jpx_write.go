package gopdf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"math/bits"
)

// Pure-Go JPEG 2000 Part 1 (ISO/IEC 15444-1) lossless (5/3 reversible + RCT)
// and lossy (9/7 irreversible + ICT + scalar dead-zone quantization) encoder
// for PDF /Filter /JPXDecode (ISO 32000-1 §7.4.9).
//
// Produces a standard JP2 box container (jP, ftyp, jp2h [ihdr, colr, optional
// cdef], jp2c) wrapping a multi-level single-tile J2K codestream with 64x64
// Tier-1 MQ arithmetic coded code-blocks and Tier-2 tag-tree packet headers.

// JPEG2000Options configures JPEG 2000 encoding via EncodeJPEG2000WithOptions.
type JPEG2000Options struct {
	// Lossy selects the 9/7 irreversible wavelet with dead-zone scalar
	// quantization instead of the 5/3 lossless reversible wavelet.
	Lossy bool
	// Quality controls lossy compression quality in (0, 100] (default 80).
	// Higher values produce sharper output and larger streams.
	Quality float64
	// Levels sets the number of DWT decomposition levels (0..5). Negative or
	// zero auto-selects based on image dimensions (up to 3 for images >= 16x16).
	// Set DisableDWT to force 0 levels explicitly.
	Levels int
	// DisableDWT forces 0 wavelet decomposition levels.
	DisableDWT bool
	// ICCProfile optionally embeds an ICC colour profile in the JP2 colr box
	// (METH=2) instead of an enumerated colourspace.
	ICCProfile []byte
	// EmbedAlpha encodes the alpha channel as a 4th (or 2nd for grayscale)
	// component inside the JP2 codestream with a cdef opacity box, compatible
	// with PDF /SMaskInData 1.
	EmbedAlpha bool
}

// EncodeJPEG2000 encodes m losslessly as a JPEG 2000 Part 1 (.jp2) file using
// multi-level 5/3 reversible wavelet decomposition and RCT for RGB images.
// *image.Gray is encoded as 1-component 8-bit greyscale (EnumCS=17); all other
// image types are encoded as 3-component 8-bit sRGB (EnumCS=16).
func EncodeJPEG2000(m image.Image) ([]byte, error) {
	return EncodeJPEG2000WithOptions(m, JPEG2000Options{})
}

// EncodeJPEG2000Lossy encodes m as a lossy JPEG 2000 Part 1 (.jp2) file using
// multi-level 9/7 irreversible wavelet decomposition, ICT colour decorrelation,
// and dead-zone scalar quantization. quality is in (0, 100] (default 80).
func EncodeJPEG2000Lossy(m image.Image, quality float64) ([]byte, error) {
	return EncodeJPEG2000WithOptions(m, JPEG2000Options{Lossy: true, Quality: quality})
}

// EncodeJPEG2000WithOptions encodes m as a JP2 file according to opts.
func EncodeJPEG2000WithOptions(m image.Image, opts JPEG2000Options) ([]byte, error) {
	if m == nil {
		return nil, fmt.Errorf("gopdf: nil image")
	}
	b := m.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("gopdf: image has empty bounds")
	}
	if w > jpxMaxDim || h > jpxMaxDim {
		return nil, fmt.Errorf("gopdf: JPEG 2000 dimensions %dx%d exceed maximum %d", w, h, jpxMaxDim)
	}

	levels := opts.Levels
	if opts.DisableDWT {
		levels = 0
	} else if levels <= 0 {
		minDim := min(w, h)
		switch {
		case minDim >= 64:
			levels = 3
		case minDim >= 16:
			levels = 2
		case minDim >= 4:
			levels = 1
		default:
			levels = 0
		}
	}
	if levels > 5 {
		levels = 5
	}
	for levels > 0 && (w < (1<<uint(levels)) || h < (1<<uint(levels))) {
		levels--
	}

	var planes [][]int32
	enumCS := uint32(16) // sRGB
	alphaChan := -1
	if gray, ok := m.(*image.Gray); ok {
		enumCS = 17 // greyscale
		p := make([]int32, w*h)
		for y := 0; y < h; y++ {
			row := gray.Pix[y*gray.Stride : y*gray.Stride+w]
			off := y * w
			for x := 0; x < w; x++ {
				p[off+x] = int32(row[x]) - 128
			}
		}
		planes = [][]int32{p}
		if opts.EmbedAlpha {
			aPlane := make([]int32, w*h)
			for i := range aPlane {
				aPlane[i] = 127 // 255 - 128 (fully opaque)
			}
			planes = append(planes, aPlane)
			alphaChan = 1
		}
	} else {
		rPlane := make([]int32, w*h)
		gPlane := make([]int32, w*h)
		bPlane := make([]int32, w*h)
		var aPlane []int32
		if opts.EmbedAlpha {
			aPlane = make([]int32, w*h)
			alphaChan = 3
		}
		for y := 0; y < h; y++ {
			off := y * w
			for x := 0; x < w; x++ {
				c := color.NRGBAModel.Convert(m.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
				rPlane[off+x] = int32(c.R) - 128
				gPlane[off+x] = int32(c.G) - 128
				bPlane[off+x] = int32(c.B) - 128
				if aPlane != nil {
					aPlane[off+x] = int32(c.A) - 128
				}
			}
		}
		planes = [][]int32{rPlane, gPlane, bPlane}
		if aPlane != nil {
			planes = append(planes, aPlane)
		}
	}

	var cs []byte
	if opts.Lossy {
		q := opts.Quality
		if math.IsNaN(q) || q <= 0 {
			q = 80
		}
		if math.IsInf(q, 1) || q > 100 {
			q = 100
		}
		cs = encodeJP2CodestreamLossy(w, h, planes, levels, q)
	} else {
		cs = encodeJP2CodestreamLossless(w, h, planes, levels)
	}
	return wrapJP2BoxesEx(w, h, len(planes), enumCS, opts.ICCProfile, alphaChan, cs), nil
}

// AddJPEG2000Image registers m compressed losslessly with JPEG 2000
// (ISO 32000-1 §7.4.9, /Filter /JPXDecode). If m contains non-opaque pixels,
// the alpha channel is preserved as a PDF /SMask.
func (d *Document) AddJPEG2000Image(m image.Image) (*Image, error) {
	return d.addJPEG2000ImageWithOpts(m, JPEG2000Options{})
}

// AddJPEG2000ImageLossy registers m compressed with lossy 9/7 JPEG 2000
// (ISO 32000-1 §7.4.9, /Filter /JPXDecode). quality is in (0, 100] (default 80).
func (d *Document) AddJPEG2000ImageLossy(m image.Image, quality float64) (*Image, error) {
	return d.addJPEG2000ImageWithOpts(m, JPEG2000Options{Lossy: true, Quality: quality})
}

func (d *Document) addJPEG2000ImageWithOpts(m image.Image, opts JPEG2000Options) (*Image, error) {
	jp2, err := EncodeJPEG2000WithOptions(m, opts)
	if err != nil {
		return nil, err
	}
	b := m.Bounds()
	w, h := b.Dx(), b.Dy()
	cs := "DeviceRGB"
	var smask []byte
	if _, ok := m.(*image.Gray); ok {
		cs = "DeviceGray"
	} else {
		alpha := make([]byte, w*h)
		opaque := true
		for y := 0; y < h; y++ {
			off := y * w
			for x := 0; x < w; x++ {
				a := color.NRGBAModel.Convert(m.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA).A
				alpha[off+x] = a
				if a != 255 {
					opaque = false
				}
			}
		}
		if !opaque {
			smask = alpha
		}
	}
	return d.addImageData(&imageData{
		width:      w,
		height:     h,
		colorSpace: cs,
		jpx:        true,
		data:       jp2,
		smask:      smask,
	}), nil
}

// --- JP2 File Box Wrapping (ISO/IEC 15444-1 Annex I) ---

func wrapJP2BoxesEx(w, h, nc int, enumCS uint32, icc []byte, alphaChan int, codestream []byte) []byte {
	var out bytes.Buffer
	// 1. Signature box "jP  ".
	out.Write([]byte{0x00, 0x00, 0x00, 0x0C, 'j', 'P', ' ', ' ', 0x0D, 0x0A, 0x87, 0x0A})
	// 2. File Type box "ftyp" (brand="jp2 ", minVer=0, compat=["jp2 "]).
	writeJP2Box(&out, "ftyp", []byte{'j', 'p', '2', ' ', 0, 0, 0, 0, 'j', 'p', '2', ' '})
	// 3. JP2 Header superbox "jp2h" containing "ihdr", "colr", and optional "cdef".
	var jp2h bytes.Buffer
	var ihdr [14]byte
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(h))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(w))
	binary.BigEndian.PutUint16(ihdr[8:10], uint16(nc))
	ihdr[10] = 7 // 8-bit unsigned (depth - 1)
	ihdr[11] = 7 // compression type = 7 (JP2)
	ihdr[12] = 0 // colourspace known
	ihdr[13] = 0 // no intellectual property box
	writeJP2Box(&jp2h, "ihdr", ihdr[:])

	if len(icc) > 0 {
		colr := make([]byte, 3+len(icc))
		colr[0] = 2 // METH = 2 (Restricted ICC profile)
		colr[1] = 0
		colr[2] = 0
		copy(colr[3:], icc)
		writeJP2Box(&jp2h, "colr", colr)
	} else {
		var colr [7]byte
		colr[0] = 1 // METH = 1 (Enumerated Colourspace)
		colr[1] = 0 // PREC
		colr[2] = 0 // APPROX
		binary.BigEndian.PutUint32(colr[3:7], enumCS)
		writeJP2Box(&jp2h, "colr", colr[:])
	}

	if alphaChan >= 0 && alphaChan < nc {
		var cdef bytes.Buffer
		writeU16(&cdef, uint16(nc))
		colourIdx := uint16(1)
		for i := 0; i < nc; i++ {
			writeU16(&cdef, uint16(i))
			if i == alphaChan {
				writeU16(&cdef, 1) // opacity
				writeU16(&cdef, 0) // whole image
			} else {
				writeU16(&cdef, 0) // colour
				writeU16(&cdef, colourIdx)
				colourIdx++
			}
		}
		writeJP2Box(&jp2h, "cdef", cdef.Bytes())
	}

	writeJP2Box(&out, "jp2h", jp2h.Bytes())

	// 4. Contiguous Codestream box "jp2c".
	writeJP2Box(&out, "jp2c", codestream)
	return out.Bytes()
}

func writeJP2Box(dst *bytes.Buffer, boxType string, body []byte) {
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(8+len(body)))
	copy(hdr[4:8], boxType)
	dst.Write(hdr[:])
	dst.Write(body)
}

// --- Forward 5/3 Reversible and 9/7 Irreversible DWT ---

type jpxEncSubband struct {
	orient int // 0 LL, 1 HL, 2 LH, 3 HH
	w, h   int
	ints   []int32
	floats []float32
}

// jpxForward53 runs levels of 2D forward 5/3 analysis (columns then rows — the
// exact inverse of jpxInverse53's rows-then-columns synthesis) and returns
// sub-bands ordered [LL_0, HL_1, LH_1, HH_1, ..., HL_L, LH_L, HH_L].
func jpxForward53(plane []int32, w, h, levels int) []jpxEncSubband {
	cur := append([]int32(nil), plane...)
	curW, curH := w, h
	details := make([][3]jpxEncSubband, levels)
	var col []int32

	for lv := levels - 1; lv >= 0; lv-- {
		if cap(col) < curH {
			col = make([]int32, curH)
		}
		cBuf := col[:curH]
		for x := 0; x < curW; x++ {
			for y := 0; y < curH; y++ {
				cBuf[y] = cur[y*curW+x]
			}
			jpxAnal53(cBuf)
			for y := 0; y < curH; y++ {
				cur[y*curW+x] = cBuf[y]
			}
		}
		for y := 0; y < curH; y++ {
			jpxAnal53(cur[y*curW : (y+1)*curW])
		}
		llW, llH := (curW+1)/2, (curH+1)/2
		hlW, hlH := curW/2, llH
		lhW, lhH := llW, curH/2
		hhW, hhH := curW/2, curH/2
		ll := make([]int32, llW*llH)
		hl := make([]int32, hlW*hlH)
		lh := make([]int32, lhW*lhH)
		hh := make([]int32, hhW*hhH)
		for y := 0; y < curH; y++ {
			row := cur[y*curW:]
			hy := y >> 1
			if y&1 == 0 {
				for x := 0; x < curW; x++ {
					if x&1 == 0 {
						ll[hy*llW+(x>>1)] = row[x]
					} else {
						hl[hy*hlW+(x>>1)] = row[x]
					}
				}
			} else {
				for x := 0; x < curW; x++ {
					if x&1 == 0 {
						lh[hy*lhW+(x>>1)] = row[x]
					} else {
						hh[hy*hhW+(x>>1)] = row[x]
					}
				}
			}
		}
		details[lv] = [3]jpxEncSubband{
			{orient: 1, w: hlW, h: hlH, ints: hl},
			{orient: 2, w: lhW, h: lhH, ints: lh},
			{orient: 3, w: hhW, h: hhH, ints: hh},
		}
		cur, curW, curH = ll, llW, llH
	}

	bands := make([]jpxEncSubband, 0, 1+3*levels)
	bands = append(bands, jpxEncSubband{orient: 0, w: curW, h: curH, ints: cur})
	for lv := 0; lv < levels; lv++ {
		bands = append(bands, details[lv][0], details[lv][1], details[lv][2])
	}
	return bands
}

func jpxAnal53(a []int32) {
	n := len(a)
	if n <= 1 {
		return
	}
	at := func(i int) int32 { return a[jpxMirror(i, n)] }
	for i := 1; i < n; i += 2 {
		a[i] -= (at(i-1) + at(i+1)) >> 1
	}
	for i := 0; i < n; i += 2 {
		a[i] += (at(i-1) + at(i+1) + 2) >> 2
	}
}

func jpxForward97(plane []float32, w, h, levels int) []jpxEncSubband {
	cur := append([]float32(nil), plane...)
	curW, curH := w, h
	details := make([][3]jpxEncSubband, levels)
	var col []float32

	for lv := levels - 1; lv >= 0; lv-- {
		if cap(col) < curH {
			col = make([]float32, curH)
		}
		cBuf := col[:curH]
		for x := 0; x < curW; x++ {
			for y := 0; y < curH; y++ {
				cBuf[y] = cur[y*curW+x]
			}
			jpxAnal97(cBuf)
			for y := 0; y < curH; y++ {
				cur[y*curW+x] = cBuf[y]
			}
		}
		for y := 0; y < curH; y++ {
			jpxAnal97(cur[y*curW : (y+1)*curW])
		}
		llW, llH := (curW+1)/2, (curH+1)/2
		hlW, hlH := curW/2, llH
		lhW, lhH := llW, curH/2
		hhW, hhH := curW/2, curH/2
		ll := make([]float32, llW*llH)
		hl := make([]float32, hlW*hlH)
		lh := make([]float32, lhW*lhH)
		hh := make([]float32, hhW*hhH)
		for y := 0; y < curH; y++ {
			row := cur[y*curW:]
			hy := y >> 1
			if y&1 == 0 {
				for x := 0; x < curW; x++ {
					if x&1 == 0 {
						ll[hy*llW+(x>>1)] = row[x]
					} else {
						hl[hy*hlW+(x>>1)] = row[x]
					}
				}
			} else {
				for x := 0; x < curW; x++ {
					if x&1 == 0 {
						lh[hy*lhW+(x>>1)] = row[x]
					} else {
						hh[hy*hhW+(x>>1)] = row[x]
					}
				}
			}
		}
		details[lv] = [3]jpxEncSubband{
			{orient: 1, w: hlW, h: hlH, floats: hl},
			{orient: 2, w: lhW, h: lhH, floats: lh},
			{orient: 3, w: hhW, h: hhH, floats: hh},
		}
		cur, curW, curH = ll, llW, llH
	}

	bands := make([]jpxEncSubband, 0, 1+3*levels)
	bands = append(bands, jpxEncSubband{orient: 0, w: curW, h: curH, floats: cur})
	for lv := 0; lv < levels; lv++ {
		bands = append(bands, details[lv][0], details[lv][1], details[lv][2])
	}
	return bands
}

func jpxAnal97(a []float32) {
	n := len(a)
	if n <= 1 {
		return
	}
	at := func(i int) float32 { return a[jpxMirror(i, n)] }
	for _, step := range [4]struct {
		even bool
		c    float32
	}{{false, jpxAlpha}, {true, jpxBeta}, {false, jpxGamma}, {true, jpxDelta}} {
		start := 1
		if step.even {
			start = 0
		}
		for i := start; i < n; i += 2 {
			a[i] += step.c * (at(i-1) + at(i+1))
		}
	}
	for i := 0; i < n; i += 2 {
		a[i] *= 1 / jpxK
	}
	for i := 1; i < n; i += 2 {
		a[i] *= jpxK
	}
}

// --- J2K Codestream Writers (ISO/IEC 15444-1 Annex A) ---

func encodeJP2CodestreamLossless(w, h int, planes [][]int32, levels int) []byte {
	nc := len(planes)
	mct := 0
	work := make([][]int32, nc)
	for i := range planes {
		work[i] = append([]int32(nil), planes[i]...)
	}
	if nc >= 3 {
		mct = 1
		// Forward Reversible Colour Transform (RCT, ISO/IEC 15444-1 Annex G.2).
		r, g, b := work[0], work[1], work[2]
		for i := range r {
			rv, gv, bv := r[i], g[i], b[i]
			r[i] = (rv + 2*gv + bv) >> 2 // Y
			g[i] = bv - gv               // U (Cb)
			b[i] = rv - gv               // V (Cr)
		}
	}

	compBands := make([][]jpxEncSubband, nc)
	numBands := 1 + 3*levels
	maxMagPerBand := make([]uint32, numBands)
	for ci := 0; ci < nc; ci++ {
		compBands[ci] = jpxForward53(work[ci], w, h, levels)
		for bi, sb := range compBands[ci] {
			for _, v := range sb.ints {
				if v < 0 {
					v = -v
				}
				if u := uint32(v); u > maxMagPerBand[bi] {
					maxMagPerBand[bi] = u
				}
			}
		}
	}

	const (
		cbExp     = 6 // 64x64 code-blocks
		cbSize    = 1 << cbExp
		guardBits = 2
	)
	exps := make([]int, numBands)
	for bi := 0; bi < numBands; bi++ {
		gain := 0
		if bi > 0 {
			o := (bi-1)%3 + 1
			if o == 3 {
				gain = 2
			} else {
				gain = 1
			}
		}
		exp := 8 + gain + mct
		need := bits.Len32(maxMagPerBand[bi]) - (guardBits - 1)
		if need > exp {
			exp = need
		}
		if exp > 31 {
			exp = 31
		}
		exps[bi] = exp
	}

	var tileData bytes.Buffer
	// LRCP: layer=0, r=0..levels, c=0..nc-1, precinct=(py, px) in raster order.
	// With default COD Scod=0x00, precinct exponents are PPx=PPy=15 (32768).
	for r := 0; r <= levels; r++ {
		sh := uint(levels - r)
		resW := jpxCeilPow2(w, sh)
		resH := jpxCeilPow2(h, sh)
		pw := jpxCeilPow2(resW, 15)
		ph := jpxCeilPow2(resH, 15)
		gx, gy := uint(15), uint(15)
		if r > 0 {
			gx, gy = 14, 14
		}
		for ci := 0; ci < nc; ci++ {
			var resBands []jpxEncSubband
			var bandBps []int
			if r == 0 {
				resBands = compBands[ci][:1]
				bandBps = []int{exps[0] + guardBits - 1}
			} else {
				base := 1 + 3*(r-1)
				resBands = compBands[ci][base : base+3]
				bandBps = []int{
					exps[base] + guardBits - 1,
					exps[base+1] + guardBits - 1,
					exps[base+2] + guardBits - 1,
				}
			}
			for py := 0; py < ph; py++ {
				for px := 0; px < pw; px++ {
					writeJPXResPacket(&tileData, cbSize, resBands, bandBps, px, py, gx, gy)
				}
			}
		}
	}

	// Build QCD (reversible no-quantization).
	var qcd bytes.Buffer
	writeU16(&qcd, uint16(jpxQCD))
	writeU16(&qcd, uint16(3+numBands))
	qcd.WriteByte(guardBits << 5)
	for _, e := range exps {
		qcd.WriteByte(byte(e << 3))
	}

	return assembleJP2Codestream(w, h, nc, mct, levels, cbExp, 1, qcd.Bytes(), tileData.Bytes())
}

func encodeJP2CodestreamLossy(w, h int, planes [][]int32, levels int, quality float64) []byte {
	nc := len(planes)
	mct := 0
	fPlanes := make([][]float32, nc)
	for ci := 0; ci < nc; ci++ {
		fp := make([]float32, len(planes[ci]))
		for i, v := range planes[ci] {
			fp[i] = float32(v)
		}
		fPlanes[ci] = fp
	}
	if nc >= 3 {
		mct = 1
		// Forward Irreversible Colour Transform (ICT, ISO/IEC 15444-1 Annex G.3).
		r, g, b := fPlanes[0], fPlanes[1], fPlanes[2]
		for i := range r {
			rv, gv, bv := r[i], g[i], b[i]
			r[i] = 0.299*rv + 0.587*gv + 0.114*bv
			g[i] = -0.16875*rv - 0.33126*gv + 0.5*bv
			b[i] = 0.5*rv - 0.41869*gv - 0.08131*bv
		}
	}

	compBands := make([][]jpxEncSubband, nc)
	for ci := 0; ci < nc; ci++ {
		compBands[ci] = jpxForward97(fPlanes[ci], w, h, levels)
	}

	// Base quantization step from quality in (0, 100]:
	// quality=100 -> ~0.25, quality=80 -> ~1.5, quality=50 -> ~6.0, quality=10 -> ~24.
	baseStep := 0.25 + math.Pow((100.0-quality)/100.0, 2.0)*28.0
	numBands := 1 + 3*levels
	exps := make([]int, numBands)
	mants := make([]int, numBands)
	steps := make([]float32, numBands)

	for bi := 0; bi < numBands; bi++ {
		orient := 0
		resIdx := 0
		if bi > 0 {
			orient = (bi-1)%3 + 1
			resIdx = (bi-1)/3 + 1
		}
		// Coarser quantization on higher-frequency detail sub-bands.
		mult := 1.0
		if orient == 1 || orient == 2 {
			mult = 1.25 * math.Pow(1.2, float64(resIdx-1))
		} else if orient == 3 {
			mult = 1.6 * math.Pow(1.25, float64(resIdx-1))
		}
		exp, mant, actual := jpxEncodeQuantStep(baseStep*mult, 8, orient)
		exps[bi], mants[bi], steps[bi] = exp, mant, float32(actual)
	}

	// Quantize all sub-bands and verify guardBits headroom.
	guardBits := 2
	for bi := 0; bi < numBands; bi++ {
		invStep := float32(1.0) / steps[bi]
		var maxMag uint32
		for ci := 0; ci < nc; ci++ {
			sb := &compBands[ci][bi]
			q := make([]int32, len(sb.floats))
			for i, fv := range sb.floats {
				iv := int32(fv * invStep)
				q[i] = iv
				if iv < 0 {
					iv = -iv
				}
				if u := uint32(iv); u > maxMag {
					maxMag = u
				}
			}
			sb.ints = q
		}
		needGuard := bits.Len32(maxMag) - exps[bi] + 1
		if needGuard > guardBits {
			guardBits = needGuard
		}
	}
	if guardBits > 7 {
		guardBits = 7
	}

	const (
		cbExp  = 6 // 64x64 code-blocks
		cbSize = 1 << cbExp
	)
	var tileData bytes.Buffer
	for r := 0; r <= levels; r++ {
		sh := uint(levels - r)
		resW := jpxCeilPow2(w, sh)
		resH := jpxCeilPow2(h, sh)
		pw := jpxCeilPow2(resW, 15)
		ph := jpxCeilPow2(resH, 15)
		gx, gy := uint(15), uint(15)
		if r > 0 {
			gx, gy = 14, 14
		}
		for ci := 0; ci < nc; ci++ {
			var resBands []jpxEncSubband
			var bandBps []int
			if r == 0 {
				resBands = compBands[ci][:1]
				bandBps = []int{exps[0] + guardBits - 1}
			} else {
				base := 1 + 3*(r-1)
				resBands = compBands[ci][base : base+3]
				bandBps = []int{
					exps[base] + guardBits - 1,
					exps[base+1] + guardBits - 1,
					exps[base+2] + guardBits - 1,
				}
			}
			for py := 0; py < ph; py++ {
				for px := 0; px < pw; px++ {
					writeJPXResPacket(&tileData, cbSize, resBands, bandBps, px, py, gx, gy)
				}
			}
		}
	}

	// Build QCD (expounded scalar quantization, style=2).
	var qcd bytes.Buffer
	writeU16(&qcd, uint16(jpxQCD))
	writeU16(&qcd, uint16(3+2*numBands))
	qcd.WriteByte(byte(guardBits<<5) | 2)
	for bi := 0; bi < numBands; bi++ {
		val := uint16(exps[bi]<<11) | uint16(mants[bi]&0x7FF)
		writeU16(&qcd, val)
	}

	return assembleJP2Codestream(w, h, nc, mct, levels, cbExp, 0, qcd.Bytes(), tileData.Bytes())
}

func jpxEncodeQuantStep(step float64, depth, orient int) (exp, mant int, actual float64) {
	if step < 1e-4 {
		step = 1e-4
	}
	gain := 0
	if orient == 1 || orient == 2 {
		gain = 1
	} else if orient == 3 {
		gain = 2
	}
	e := int(math.Floor(math.Log2(step)))
	exp = depth + gain - e
	if exp < 0 {
		exp = 0
	}
	if exp > 31 {
		exp = 31
	}
	base := math.Exp2(float64(depth + gain - exp))
	mant = int(math.Round((step/base - 1.0) * 2048.0))
	if mant < 0 {
		mant = 0
	}
	if mant >= 2048 {
		if exp > 0 {
			exp--
			mant = 0
		} else {
			mant = 2047
		}
	}
	actual = math.Exp2(float64(depth+gain-exp)) * (1.0 + float64(mant)/2048.0)
	return exp, mant, actual
}

func assembleJP2Codestream(w, h, nc, mct, levels, cbExp, transform int, qcdBytes, tileData []byte) []byte {
	var cs bytes.Buffer
	// SOC
	cs.Write([]byte{0xFF, 0x4F})

	// SIZ (Table A.9)
	sizLen := 38 + 3*nc
	var siz bytes.Buffer
	writeU16(&siz, uint16(jpxSIZ))
	writeU16(&siz, uint16(sizLen))
	writeU16(&siz, 0)         // Rsiz = 0
	writeU32(&siz, uint32(w)) // Xsiz
	writeU32(&siz, uint32(h)) // Ysiz
	writeU32(&siz, 0)         // XOsiz
	writeU32(&siz, 0)         // YOsiz
	writeU32(&siz, uint32(w)) // XTsiz
	writeU32(&siz, uint32(h)) // YTsiz
	writeU32(&siz, 0)         // XTOsiz
	writeU32(&siz, 0)         // YTOsiz
	writeU16(&siz, uint16(nc))
	for i := 0; i < nc; i++ {
		siz.Write([]byte{7, 1, 1}) // 8-bit unsigned, XRsiz=1, YRsiz=1
	}
	cs.Write(siz.Bytes())

	// COD (Table A.12)
	cs.Write([]byte{
		0xFF, 0x52, // COD
		0x00, 0x0C, // Lcod = 12
		0x00,       // Scod: default precincts, no SOP/EPH
		0x00,       // Progression order = 0 (LRCP)
		0x00, 0x01, // Number of layers = 1
		byte(mct),       // MCT
		byte(levels),    // Number of decomposition levels
		byte(cbExp - 2), // Code-block width exponent offset
		byte(cbExp - 2), // Code-block height exponent offset
		0x00,            // Code-block style = 0
		byte(transform), // 1 = 5/3 reversible, 0 = 9/7 irreversible
	})

	// QCD
	cs.Write(qcdBytes)

	// SOT + SOD + tile packet data
	psot := uint32(12 + 2 + len(tileData))
	writeU16(&cs, uint16(jpxSOT))
	writeU16(&cs, 10)
	writeU16(&cs, 0)
	writeU32(&cs, psot)
	cs.WriteByte(0)
	cs.WriteByte(1)
	writeU16(&cs, uint16(jpxSOD))
	cs.Write(tileData)

	// EOC
	cs.Write([]byte{0xFF, 0xD9})
	return cs.Bytes()
}

func writeU16(b *bytes.Buffer, v uint16) {
	b.Write([]byte{byte(v >> 8), byte(v)})
}

func writeU32(b *bytes.Buffer, v uint32) {
	b.Write([]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// --- Tier-2 Packet Header & Tag-Tree Writer ---

type jpxEncodedCB struct {
	included bool
	zeroBps  int32
	passes   int
	data     []byte
}

func writeJPXResPacket(dst *bytes.Buffer, cbSize int, bands []jpxEncSubband, bandBps []int, px, py int, gx, gy uint) {
	type bandBlocks struct {
		cw, ch   int
		cbs      []jpxEncodedCB
		inclVals []int32
		zeroVals []int32
	}
	bList := make([]bandBlocks, len(bands))
	anyIncluded := false

	for bi, sb := range bands {
		bxStart := px << gx
		byStart := py << gy
		bxEnd := min((px+1)<<gx, sb.w)
		byEnd := min((py+1)<<gy, sb.h)
		if bxEnd <= bxStart || byEnd <= byStart {
			continue
		}
		cw := (bxEnd - bxStart + cbSize - 1) / cbSize
		ch := (byEnd - byStart + cbSize - 1) / cbSize
		cbs := make([]jpxEncodedCB, cw*ch)
		inclVals := make([]int32, cw*ch)
		zeroVals := make([]int32, cw*ch)
		for by := 0; by < ch; by++ {
			y0 := byStart + by*cbSize
			y1 := min(y0+cbSize, byEnd)
			for bx := 0; bx < cw; bx++ {
				x0 := bxStart + bx*cbSize
				x1 := min(x0+cbSize, bxEnd)
				idx := by*cw + bx
				cb := jpxEncodeCodeBlock(sb.ints, sb.w, x0, y0, x1-x0, y1-y0, bandBps[bi], sb.orient)
				cbs[idx] = cb
				if cb.included {
					anyIncluded = true
					inclVals[idx] = 0
					zeroVals[idx] = cb.zeroBps
				} else {
					inclVals[idx] = 1
					zeroVals[idx] = 1 << 20
				}
			}
		}
		bList[bi] = bandBlocks{cw: cw, ch: ch, cbs: cbs, inclVals: inclVals, zeroVals: zeroVals}
	}

	var bw jpxBitWriter
	bw.cap = 8
	if !anyIncluded {
		bw.bit(0)
		bw.align()
		dst.Write(bw.out)
		return
	}
	bw.bit(1)

	for _, bb := range bList {
		if bb.cw == 0 || bb.ch == 0 {
			continue
		}
		inclTree := newJPXTagTreeEnc(bb.cw, bb.ch, bb.inclVals)
		zeroTree := newJPXTagTreeEnc(bb.cw, bb.ch, bb.zeroVals)
		for by := 0; by < bb.ch; by++ {
			for bx := 0; bx < bb.cw; bx++ {
				cb := bb.cbs[by*bb.cw+bx]
				inclTree.encodeBelow(&bw, bx, by, 1)
				if !cb.included {
					continue
				}
				zeroTree.encodeBelow(&bw, bx, by, cb.zeroBps+1)
				jpxWritePassCount(&bw, cb.passes)
				lblock := 3
				fl2 := jpxFloorLog2(cb.passes)
				for (1 << uint(lblock+fl2)) <= len(cb.data) {
					bw.bit(1)
					lblock++
				}
				bw.bit(0)
				bw.bits(len(cb.data), lblock+fl2)
			}
		}
	}
	bw.align()
	dst.Write(bw.out)
	for _, bb := range bList {
		for _, cb := range bb.cbs {
			if cb.included {
				dst.Write(cb.data)
			}
		}
	}
}

func jpxWritePassCount(bw *jpxBitWriter, n int) {
	switch {
	case n == 1:
		bw.bit(0)
	case n == 2:
		bw.bits(0b10, 2)
	case n <= 5:
		bw.bits(0b11, 2)
		bw.bits(n-3, 2)
	case n <= 36:
		bw.bits(0b1111, 4)
		bw.bits(n-6, 5)
	default:
		bw.bits(0b111111111, 9)
		bw.bits(n-37, 7)
	}
}

type jpxBitWriter struct {
	out  []byte
	cur  byte
	used int
	cap  int
}

func (w *jpxBitWriter) bit(b int) {
	w.cur = (w.cur << 1) | byte(b&1)
	w.used++
	if w.used == w.cap {
		w.out = append(w.out, w.cur)
		if w.cur == 0xFF {
			w.cap = 7
		} else {
			w.cap = 8
		}
		w.cur, w.used = 0, 0
	}
}

func (w *jpxBitWriter) bits(v, n int) {
	for i := n - 1; i >= 0; i-- {
		w.bit((v >> uint(i)) & 1)
	}
}

func (w *jpxBitWriter) align() {
	if w.used > 0 {
		w.cur <<= uint(w.cap - w.used)
		w.out = append(w.out, w.cur)
		if w.cur == 0xFF {
			w.out = append(w.out, 0)
		}
		w.cur, w.used, w.cap = 0, 0, 8
	} else if w.cap == 7 {
		w.out = append(w.out, 0)
		w.cap = 8
	}
}

type jpxTagEncLevel struct {
	w, h  int
	val   []int32
	low   []int32
	known []bool
}

type jpxTagTreeEnc struct {
	levels []jpxTagEncLevel
}

func newJPXTagTreeEnc(w, h int, vals []int32) *jpxTagTreeEnc {
	t := &jpxTagTreeEnc{}
	curW, curH := w, h
	curVals := append([]int32(nil), vals...)
	for {
		lv := jpxTagEncLevel{
			w:     curW,
			h:     curH,
			val:   curVals,
			low:   make([]int32, curW*curH),
			known: make([]bool, curW*curH),
		}
		t.levels = append(t.levels, lv)
		if curW <= 1 && curH <= 1 {
			return t
		}
		nw, nh := (curW+1)/2, (curH+1)/2
		nextVals := make([]int32, nw*nh)
		for py := 0; py < nh; py++ {
			for px := 0; px < nw; px++ {
				m := int32(1 << 30)
				for dy := 0; dy < 2; dy++ {
					cy := py*2 + dy
					if cy >= curH {
						continue
					}
					for dx := 0; dx < 2; dx++ {
						cx := px*2 + dx
						if cx >= curW {
							continue
						}
						if v := curVals[cy*curW+cx]; v < m {
							m = v
						}
					}
				}
				nextVals[py*nw+px] = m
			}
		}
		curW, curH, curVals = nw, nh, nextVals
	}
}

func (t *jpxTagTreeEnc) encodeBelow(bw *jpxBitWriter, x, y int, threshold int32) {
	low := int32(0)
	for l := len(t.levels) - 1; l >= 0; l-- {
		lv := &t.levels[l]
		i := (y>>uint(l))*lv.w + (x >> uint(l))
		if low > lv.low[i] {
			lv.low[i] = low
		} else {
			low = lv.low[i]
		}
		for low < threshold && !lv.known[i] {
			if low == lv.val[i] {
				bw.bit(1)
				lv.known[i] = true
			} else {
				bw.bit(0)
				low++
			}
		}
		lv.low[i] = low
	}
}

// --- Tier-1 Bit-Plane MQ Encoder (ISO/IEC 15444-1 Annex D) ---

func jpxEncodeCodeBlock(plane []int32, stride, x0, y0, bw, bh, bandNumBps, orient int) jpxEncodedCB {
	fw := bw + 2
	n := fw * (bh + 2)
	mag := make([]uint32, n)
	neg := make([]uint8, n)
	var maxMag uint32

	for y := 0; y < bh; y++ {
		srcRow := (y0+y)*stride + x0
		dstRow := (y+1)*fw + 1
		for x := 0; x < bw; x++ {
			v := plane[srcRow+x]
			if v < 0 {
				neg[dstRow+x] = 1
				v = -v
			}
			u := uint32(v)
			mag[dstRow+x] = u
			if u > maxMag {
				maxMag = u
			}
		}
	}
	if maxMag == 0 {
		return jpxEncodedCB{included: false}
	}

	activePlanes := bits.Len32(maxMag)
	zeroBps := int32(bandNumBps - activePlanes)
	if zeroBps < 0 {
		zeroBps = 0
	}

	fl := make([]uint8, n)
	nb := make([]uint8, n)
	var cx [19]mqContext
	cx[0].index = 4
	cx[jpxCtxRun].index = 3
	cx[jpxCtxUni].index = 46
	mq := newMQEncoder()
	zc := &jpxZC[orient&3]

	become := func(i int) {
		sign := func(j int) int {
			switch fl[j] & (jpxSig | jpxNeg) {
			case jpxSig:
				return 1
			case jpxSig | jpxNeg:
				return -1
			}
			return 0
		}
		hc := max(-1, min(1, sign(i-1)+sign(i+1)))
		vc := max(-1, min(1, sign(i-fw)+sign(i+fw)))
		e := jpxSignCtx[hc+1][vc+1]
		mq.encode(&cx[e[0]], int(neg[i])^int(e[1]))

		fl[i] |= jpxSig
		if neg[i] != 0 {
			fl[i] |= jpxNeg
		}
		nb[i-1]++
		nb[i+1]++
		nb[i+fw] += 4
		nb[i+fw-1] += 16
		nb[i+fw+1] += 16
		nb[i-fw] += 4
		nb[i-fw-1] += 16
		nb[i-fw+1] += 16
	}

	significance := func(bitPos uint) {
		mask := uint32(1) << bitPos
		for k := 0; k < bh; k += 4 {
			for x := 0; x < bw; x++ {
				for y := k; y < k+4 && y < bh; y++ {
					i := (y+1)*fw + x + 1
					if fl[i]&jpxSig != 0 || nb[i] == 0 {
						continue
					}
					b := 0
					if mag[i]&mask != 0 {
						b = 1
					}
					mq.encode(&cx[zc[nb[i]&127]], b)
					if b != 0 {
						become(i)
					}
					fl[i] |= jpxVisited
				}
			}
		}
	}

	refinement := func(bitPos uint) {
		mask := uint32(1) << bitPos
		for k := 0; k < bh; k += 4 {
			for x := 0; x < bw; x++ {
				for y := k; y < k+4 && y < bh; y++ {
					i := (y+1)*fw + x + 1
					if fl[i]&(jpxSig|jpxVisited) != jpxSig {
						continue
					}
					ctx := jpxCtxMag + 2
					if fl[i]&jpxRefined == 0 {
						ctx = jpxCtxMag
						if nb[i] != 0 {
							ctx++
						}
					}
					b := 0
					if mag[i]&mask != 0 {
						b = 1
					}
					mq.encode(&cx[ctx], b)
					fl[i] |= jpxRefined
				}
			}
		}
	}

	cleanup := func(bitPos uint) {
		mask := uint32(1) << bitPos
		for k := 0; k < bh; k += 4 {
			for x := 0; x < bw; x++ {
				y := k
				i0 := (k+1)*fw + x + 1
				if k+3 < bh &&
					(fl[i0]|fl[i0+fw]|fl[i0+2*fw]|fl[i0+3*fw])&(jpxSig|jpxVisited) == 0 &&
					nb[i0]|nb[i0+fw]|nb[i0+2*fw]|nb[i0+3*fw] == 0 {
					first := -1
					for r := 0; r < 4; r++ {
						if mag[i0+r*fw]&mask != 0 {
							first = r
							break
						}
					}
					if first < 0 {
						mq.encode(&cx[jpxCtxRun], 0)
						continue
					}
					mq.encode(&cx[jpxCtxRun], 1)
					mq.encode(&cx[jpxCtxUni], (first>>1)&1)
					mq.encode(&cx[jpxCtxUni], first&1)
					become(i0 + first*fw)
					y = k + first + 1
				}
				for ; y < k+4 && y < bh; y++ {
					i := (y+1)*fw + x + 1
					if fl[i]&(jpxSig|jpxVisited) == 0 {
						b := 0
						if mag[i]&mask != 0 {
							b = 1
						}
						mq.encode(&cx[zc[nb[i]&127]], b)
						if b != 0 {
							become(i)
						}
					}
				}
				for y := k; y < k+4 && y < bh; y++ {
					fl[(y+1)*fw+x+1] &^= jpxVisited
				}
			}
		}
	}

	passes := 0
	// First active bit-plane: Cleanup pass only.
	cleanup(uint(activePlanes - 1))
	passes++
	// Remaining bit-planes: Significance, Refinement, Cleanup.
	for p := activePlanes - 2; p >= 0; p-- {
		significance(uint(p))
		refinement(uint(p))
		cleanup(uint(p))
		passes += 3
	}

	return jpxEncodedCB{
		included: true,
		zeroBps:  zeroBps,
		passes:   passes,
		data:     mq.flushJPX(),
	}
}
