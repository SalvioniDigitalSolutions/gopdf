package gopdf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math/bits"
)

// Pure-Go lossless JPEG 2000 Part 1 (ISO/IEC 15444-1) encoder for PDF
// /Filter /JPXDecode (ISO 32000-1 §7.4.9).
//
// Produces a standard JP2 box container (jP, ftyp, jp2h [ihdr + colr], jp2c)
// wrapping a single-tile, 0-level reversible (5/3 lossless) J2K codestream
// with 64x64 Tier-1 MQ arithmetic coded code-blocks and Tier-2 tag-tree packet
// headers. Every pixel round-trips bit-for-bit identically through gopdf,
// OpenJPEG, and Poppler.

// EncodeJPEG2000 encodes m losslessly as a JPEG 2000 Part 1 (.jp2) file.
// *image.Gray is encoded as 1-component 8-bit greyscale (EnumCS=17); all other
// image types are encoded as 3-component 8-bit sRGB (EnumCS=16).
func EncodeJPEG2000(m image.Image) ([]byte, error) {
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

	var planes [][]int32
	enumCS := uint32(16) // sRGB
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
	} else {
		rPlane := make([]int32, w*h)
		gPlane := make([]int32, w*h)
		bPlane := make([]int32, w*h)
		for y := 0; y < h; y++ {
			off := y * w
			for x := 0; x < w; x++ {
				c := color.NRGBAModel.Convert(m.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
				rPlane[off+x] = int32(c.R) - 128
				gPlane[off+x] = int32(c.G) - 128
				bPlane[off+x] = int32(c.B) - 128
			}
		}
		planes = [][]int32{rPlane, gPlane, bPlane}
	}

	cs := encodeJP2Codestream(w, h, planes)
	return wrapJP2Boxes(w, h, len(planes), enumCS, cs), nil
}

// AddJPEG2000Image registers m compressed losslessly with JPEG 2000
// (ISO 32000-1 §7.4.9, /Filter /JPXDecode). If m contains non-opaque pixels,
// the alpha channel is preserved as a PDF /SMask.
func (d *Document) AddJPEG2000Image(m image.Image) (*Image, error) {
	jp2, err := EncodeJPEG2000(m)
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

func wrapJP2Boxes(w, h, nc int, enumCS uint32, codestream []byte) []byte {
	var out bytes.Buffer
	// 1. Signature box "jP  ".
	out.Write([]byte{0x00, 0x00, 0x00, 0x0C, 'j', 'P', ' ', ' ', 0x0D, 0x0A, 0x87, 0x0A})
	// 2. File Type box "ftyp" (brand="jp2 ", minVer=0, compat=["jp2 "]).
	writeJP2Box(&out, "ftyp", []byte{'j', 'p', '2', ' ', 0, 0, 0, 0, 'j', 'p', '2', ' '})
	// 3. JP2 Header superbox "jp2h" containing "ihdr" and "colr".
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

	var colr [7]byte
	colr[0] = 1 // METH = 1 (Enumerated Colourspace)
	colr[1] = 0 // PREC
	colr[2] = 0 // APPROX
	binary.BigEndian.PutUint32(colr[3:7], enumCS)
	writeJP2Box(&jp2h, "colr", colr[:])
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

// --- J2K Codestream Writer (ISO/IEC 15444-1 Annex A) ---

func encodeJP2Codestream(w, h int, planes [][]int32) []byte {
	nc := len(planes)
	const (
		cbExp      = 6 // 64x64 code-blocks
		cbSize     = 1 << cbExp
		guardBits  = 2
		expBits    = 8
		bandNumBps = expBits + guardBits - 1 // 9 bit-planes available; max |v|=128 needs 8
	)

	var tileData bytes.Buffer
	// Progression order 0 (LRCP), 1 layer, 1 resolution (0 DWT levels), 1 precinct/comp.
	for ci := 0; ci < nc; ci++ {
		writeJPXPacket(&tileData, w, h, cbSize, bandNumBps, planes[ci])
	}

	var cs bytes.Buffer
	// SOC
	cs.Write([]byte{0xFF, 0x4F})

	// SIZ (Table A.9)
	sizLen := 38 + 3*nc
	var siz bytes.Buffer
	writeU16(&siz, uint16(jpxSIZ))
	writeU16(&siz, uint16(sizLen))
	writeU16(&siz, 0)         // Rsiz = 0 (Profile 0 / baseline)
	writeU32(&siz, uint32(w)) // Xsiz
	writeU32(&siz, uint32(h)) // Ysiz
	writeU32(&siz, 0)         // XOsiz
	writeU32(&siz, 0)         // YOsiz
	writeU32(&siz, uint32(w)) // XTsiz (single tile)
	writeU32(&siz, uint32(h)) // YTsiz
	writeU32(&siz, 0)         // XTOsiz
	writeU32(&siz, 0)         // YTOsiz
	writeU16(&siz, uint16(nc))
	for i := 0; i < nc; i++ {
		siz.Write([]byte{7, 1, 1}) // 8-bit unsigned, XRsiz=1, YRsiz=1
	}
	cs.Write(siz.Bytes())

	// COD (Table A.12): 0 decomposition levels, 64x64 code-blocks, 5/3 reversible, LRCP, 1 layer, no MCT.
	cs.Write([]byte{
		0xFF, 0x52, // COD
		0x00, 0x0C, // Lcod = 12
		0x00,       // Scod: default precincts (2^15), no SOP/EPH
		0x00,       // Progression order = 0 (LRCP)
		0x00, 0x01, // Number of layers = 1
		0x00,      // MCT = 0 (no multiple component transform)
		0x00,      // Number of decomposition levels = 0
		cbExp - 2, // Code-block width exponent offset (6-2 = 4 -> 64)
		cbExp - 2, // Code-block height exponent offset (6-2 = 4 -> 64)
		0x00,      // Code-block style = 0 (standard)
		0x01,      // Transformation = 1 (5/3 reversible)
	})

	// QCD (Table A.28): reversible no-quantization, 1 sub-band (LL0), guard=2, exp=8.
	cs.Write([]byte{
		0xFF, 0x5C, // QCD
		0x00, 0x04, // Lqcd = 4
		guardBits << 5, // Sqcd: style=0 (no quantization), guard=2
		expBits << 3,   // SPqcd[0]: exp=8
	})

	// SOT (Table A.5) + SOD + tile packet data.
	// Psot = SOT(12) + SOD(2) + len(tileData).
	psot := uint32(12 + 2 + tileData.Len())
	writeU16(&cs, uint16(jpxSOT))
	writeU16(&cs, 10)   // Lsot = 10
	writeU16(&cs, 0)    // Isot = tile 0
	writeU32(&cs, psot) // Psot
	cs.WriteByte(0)     // TPsot = 0
	cs.WriteByte(1)     // TNsot = 1
	writeU16(&cs, uint16(jpxSOD))
	cs.Write(tileData.Bytes())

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

func writeJPXPacket(dst *bytes.Buffer, w, h, cbSize, bandNumBps int, plane []int32) {
	cw := (w + cbSize - 1) / cbSize
	ch := (h + cbSize - 1) / cbSize
	cbs := make([]jpxEncodedCB, cw*ch)
	inclVals := make([]int32, cw*ch)
	zeroVals := make([]int32, cw*ch)
	anyIncluded := false

	for by := 0; by < ch; by++ {
		y0 := by * cbSize
		y1 := min(y0+cbSize, h)
		for bx := 0; bx < cw; bx++ {
			x0 := bx * cbSize
			x1 := min(x0+cbSize, w)
			idx := by*cw + bx
			cb := jpxEncodeCodeBlock(plane, w, x0, y0, x1-x0, y1-y0, bandNumBps)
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

	var bw jpxBitWriter
	bw.cap = 8
	if !anyIncluded {
		bw.bit(0)
		bw.align()
		dst.Write(bw.out)
		return
	}
	bw.bit(1)

	inclTree := newJPXTagTreeEnc(cw, ch, inclVals)
	zeroTree := newJPXTagTreeEnc(cw, ch, zeroVals)

	for by := 0; by < ch; by++ {
		for bx := 0; bx < cw; bx++ {
			cb := cbs[by*cw+bx]
			inclTree.encodeBelow(&bw, bx, by, 1)
			if !cb.included {
				continue
			}
			zeroTree.encodeBelow(&bw, bx, by, cb.zeroBps+1)
			jpxWritePassCount(&bw, cb.passes)
			// Length coding: Lblock starts at 3; emit '1' bits to increase Lblock
			// until lblock + floorLog2(passes) bits can encode len(cb.data).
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
	bw.align()
	dst.Write(bw.out)
	for _, cb := range cbs {
		if cb.included {
			dst.Write(cb.data)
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

func jpxEncodeCodeBlock(plane []int32, stride, x0, y0, bw, bh, bandNumBps int) jpxEncodedCB {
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
	zc := &jpxZC[0] // LL subband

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
