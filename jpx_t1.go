package gopdf

// The bit-planes of a JPEG 2000 code-block.
//
// A code-block's coefficients are sent a bit-plane at a time from the
// top, and each plane in three passes: first the coefficients that are
// not yet significant but have a significant neighbour (they are the
// likeliest to become so), then one more bit of every coefficient that
// already is, then everything left. Each bit is coded by the arithmetic
// coder under a context chosen from the neighbours, so that the coder's
// guess is a good one.

const (
	jpxSig     = 1 << iota // the coefficient is significant
	jpxNeg                 // and negative
	jpxRefined             // and has had a refinement bit already
	jpxVisited             // it was dealt with earlier in this plane
)

// The contexts: nine for whether a coefficient becomes significant,
// five for its sign, three for a refinement bit, one for a run of four
// that stay insignificant and one with no model at all.
const (
	jpxCtxSign = 9
	jpxCtxMag  = 14
	jpxCtxRun  = 17
	jpxCtxUni  = 18
)

// jpxZC maps a coefficient's significant neighbours — how many beside
// it, above and below it, and diagonal to it — to its context, for each
// kind of sub-band. The packing is two bits, two bits, three bits.
var jpxZC = func() (t [4][128]uint8) {
	for n := 0; n < 128; n++ {
		h, v, d := n&3, n>>2&3, n>>4&7
		if h > 2 {
			h = 2
		}
		if v > 2 {
			v = 2
		}
		straight := func(h, v, d int) uint8 {
			switch {
			case h == 2:
				return 8
			case h == 1 && v >= 1:
				return 7
			case h == 1 && d >= 1:
				return 6
			case h == 1:
				return 5
			case v == 2:
				return 4
			case v == 1:
				return 3
			case d >= 2:
				return 2
			case d == 1:
				return 1
			}
			return 0
		}
		diagonal := func(hv, d int) uint8 {
			switch {
			case d >= 3:
				return 8
			case d == 2 && hv >= 1:
				return 7
			case d == 2:
				return 6
			case d == 1 && hv >= 2:
				return 5
			case d == 1 && hv == 1:
				return 4
			case d == 1:
				return 3
			case hv >= 2:
				return 2
			case hv == 1:
				return 1
			}
			return 0
		}
		t[0][n] = straight(h, v, d) // LL
		t[1][n] = straight(v, h, d) // HL: the roles of beside and above swap
		t[2][n] = straight(h, v, d) // LH
		t[3][n] = diagonal(h+v, d)  // HH
	}
	return t
}()

// jpxSignCtx gives the context for a sign and whether the decoded bit
// is turned over, from the signs beside the coefficient and above and
// below it, each summed and clamped to -1, 0 or 1.
var jpxSignCtx = [3][3][2]uint8{
	{{13, 1}, {12, 1}, {11, 1}}, // the neighbours beside it are negative
	{{10, 1}, {9, 0}, {10, 0}},  // or cancel, or are not there
	{{11, 0}, {12, 0}, {13, 0}}, // or positive
}

type jpxT1 struct {
	w, h, fw int
	fl, nb   []uint8
	mag      []int64
	cx       [19]mqContext
	mq       *mqDecoder
	raw      jpxRawBits
	orient   int
	causal   bool
}

func (t *jpxT1) resetContexts() {
	t.cx = [19]mqContext{}
	t.cx[0].index = 4
	t.cx[jpxCtxRun].index = 3
	t.cx[jpxCtxUni].index = 46
}

// jpxRawBits reads the passes that bypass the arithmetic coder: plain
// bits, with the bit after a byte of all ones skipped.
type jpxRawBits struct {
	data []byte
	pos  int
	cur  byte
	left int
}

func (r *jpxRawBits) bit() int {
	if r.left == 0 {
		next := byte(0xFF)
		if r.pos < len(r.data) {
			next = r.data[r.pos]
		}
		switch {
		case r.cur == 0xFF && next > 0x8F:
			r.cur, r.left = 0xFF, 8 // past the end: ones, as the coder is defined
		case r.cur == 0xFF:
			r.cur, r.left = next, 7
			r.pos++
		default:
			r.cur, r.left = next, 8
			r.pos++
		}
	}
	r.left--
	return int(r.cur>>uint(r.left)) & 1
}

// decodeBlock decodes a code-block's passes into the magnitudes and
// signs of its coefficients. The magnitudes carry one extra bit below
// the last plane decoded, set to the middle of what was not sent.
func (t *jpxT1) decodeBlock(blk *jpxBlock, orient, style, roi int) {
	t.w, t.h = blk.x1-blk.x0, blk.y1-blk.y0
	t.fw = t.w + 2
	n := t.fw * (t.h + 2)
	if cap(t.fl) < n {
		t.fl, t.nb, t.mag = make([]uint8, n), make([]uint8, n), make([]int64, n)
	}
	t.fl, t.nb, t.mag = t.fl[:n], t.nb[:n], t.mag[:n]
	clear(t.fl)
	clear(t.nb)
	clear(t.mag)
	t.orient, t.causal = orient, style&0x08 != 0
	t.resetContexts()

	// A region of interest adds its shift to the planes there are.
	plane, kind := blk.numbps+roi, 2 // the first pass of a block is a cleanup pass
	for si := range blk.segs {
		seg := &blk.segs[si]
		// Below the fourth plane a bypassing block sends its first two
		// passes of each plane raw (ISO/IEC 15444-1 Table D.9).
		raw := style&0x01 != 0 && plane <= blk.numbps+roi-4 && kind < 2
		if raw {
			t.raw = jpxRawBits{data: seg.data}
		} else {
			t.mq = newMQDecoder(seg.data)
		}
		for i := 0; i < seg.passes && plane >= 1; i++ {
			switch kind {
			case 0:
				t.significance(uint(plane), raw)
			case 1:
				t.refinement(uint(plane), raw)
			default:
				t.cleanup(uint(plane))
				if style&0x20 != 0 {
					// A segmentation symbol, there to catch errors.
					for k := 0; k < 4; k++ {
						t.mq.decode(&t.cx[jpxCtxUni])
					}
				}
			}
			if style&0x02 != 0 && !raw {
				t.resetContexts()
			}
			if kind++; kind == 3 {
				kind = 0
				plane--
			}
		}
	}
	if roi > 0 {
		// What was shifted up comes back down. Anything that reaches
		// past the shift was in the region; the rest never moved. The
		// magnitudes here carry one bit below the binary point.
		thresh := int64(2) << uint(roi)
		for i, m := range t.mag {
			if m >= thresh {
				t.mag[i] = m >> uint(roi)
			}
		}
	}
}

// become marks a coefficient significant, reads its sign, and tells its
// neighbours.
func (t *jpxT1) become(i, y int, raw bool, value int64) {
	fl, fw := t.fl, t.fw
	var neg int
	if raw {
		neg = t.raw.bit()
	} else {
		sign := func(j int) int {
			switch fl[j] & (jpxSig | jpxNeg) {
			case jpxSig:
				return 1
			case jpxSig | jpxNeg:
				return -1
			}
			return 0
		}
		hc := sign(i-1) + sign(i+1)
		vc := sign(i - fw)
		if !(t.causal && y&3 == 3) {
			vc += sign(i + fw)
		}
		hc, vc = max(-1, min(1, hc)), max(-1, min(1, vc))
		e := jpxSignCtx[hc+1][vc+1]
		neg = t.mq.decode(&t.cx[e[0]]) ^ int(e[1])
	}
	fl[i] |= jpxSig
	if neg != 0 {
		fl[i] |= jpxNeg
	}
	t.mag[i] = value

	nb := t.nb
	nb[i-1]++
	nb[i+1]++
	nb[i+fw] += 4
	nb[i+fw-1] += 16
	nb[i+fw+1] += 16
	// Where contexts are kept causal, the row above a stripe's first row
	// belongs to the stripe before and must not learn of this one.
	if !(t.causal && y&3 == 0) {
		nb[i-fw] += 4
		nb[i-fw-1] += 16
		nb[i-fw+1] += 16
	}
}

func (t *jpxT1) significance(plane uint, raw bool) {
	one := int64(1) << plane
	value := one | one>>1
	zc := &jpxZC[t.orient]
	for k := 0; k < t.h; k += 4 {
		for x := 0; x < t.w; x++ {
			for y := k; y < k+4 && y < t.h; y++ {
				i := (y+1)*t.fw + x + 1
				if t.fl[i]&jpxSig != 0 || t.nb[i] == 0 {
					continue
				}
				var bit int
				if raw {
					bit = t.raw.bit()
				} else {
					bit = t.mq.decode(&t.cx[zc[t.nb[i]&127]])
				}
				if bit != 0 {
					t.become(i, y, raw, value)
				}
				t.fl[i] |= jpxVisited
			}
		}
	}
}

func (t *jpxT1) refinement(plane uint, raw bool) {
	half := int64(1) << plane >> 1
	for k := 0; k < t.h; k += 4 {
		for x := 0; x < t.w; x++ {
			for y := k; y < k+4 && y < t.h; y++ {
				i := (y+1)*t.fw + x + 1
				if t.fl[i]&(jpxSig|jpxVisited) != jpxSig {
					continue
				}
				var bit int
				if raw {
					bit = t.raw.bit()
				} else {
					ctx := jpxCtxMag + 2
					if t.fl[i]&jpxRefined == 0 {
						ctx = jpxCtxMag
						if t.nb[i] != 0 {
							ctx++
						}
					}
					bit = t.mq.decode(&t.cx[ctx])
				}
				if bit != 0 {
					t.mag[i] += half
				} else {
					t.mag[i] -= half
				}
				t.fl[i] |= jpxRefined
			}
		}
	}
}

func (t *jpxT1) cleanup(plane uint) {
	one := int64(1) << plane
	value := one | one>>1
	zc := &jpxZC[t.orient]
	fw := t.fw
	for k := 0; k < t.h; k += 4 {
		for x := 0; x < t.w; x++ {
			y := k
			i0 := (k+1)*fw + x + 1
			if k+3 < t.h &&
				(t.fl[i0]|t.fl[i0+fw]|t.fl[i0+2*fw]|t.fl[i0+3*fw])&(jpxSig|jpxVisited) == 0 &&
				t.nb[i0]|t.nb[i0+fw]|t.nb[i0+2*fw]|t.nb[i0+3*fw] == 0 {
				// Four in a column with nothing near them: one bit says
				// whether any becomes significant, two more say which.
				if t.mq.decode(&t.cx[jpxCtxRun]) == 0 {
					continue
				}
				r := t.mq.decode(&t.cx[jpxCtxUni])<<1 | t.mq.decode(&t.cx[jpxCtxUni])
				y = k + r
				t.become((y+1)*fw+x+1, y, false, value)
				y++
			}
			for ; y < k+4 && y < t.h; y++ {
				i := (y+1)*fw + x + 1
				if t.fl[i]&(jpxSig|jpxVisited) == 0 {
					if t.mq.decode(&t.cx[zc[t.nb[i]&127]]) != 0 {
						t.become(i, y, false, value)
					}
				}
			}
			for y := k; y < k+4 && y < t.h; y++ {
				t.fl[(y+1)*fw+x+1] &^= jpxVisited
			}
		}
	}
}
