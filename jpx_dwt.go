package gopdf

// Putting a JPEG 2000 tile back together: the code-blocks into their
// sub-bands, the sub-bands through the wavelet into samples, the
// components out of the colour transform, and the tile into its place
// in the picture.

// decode decodes every tile and assembles the picture.
func (d *jpxDecoder) decode(img *jpxImage) (*jpxImage, error) {
	img.width, img.height = d.xsiz-d.xo, d.ysiz-d.yo
	// Each component is decoded on its own grid, which is coarser than
	// the picture's where the component is subsampled.
	type grid struct {
		x0, y0, w, h int
		data         []int32
	}
	grids := make([]grid, len(d.comps))
	for i, c := range d.comps {
		g := grid{x0: jpxCeilDiv(d.xo, c.dx), y0: jpxCeilDiv(d.yo, c.dy)}
		g.w, g.h = jpxCeilDiv(d.xsiz, c.dx)-g.x0, jpxCeilDiv(d.ysiz, c.dy)-g.y0
		if g.w <= 0 || g.h <= 0 {
			return nil, errJPX
		}
		g.data = make([]int32, g.w*g.h)
		grids[i] = g
		img.depth = append(img.depth, c.depth)
		img.signed = append(img.signed, c.signed)
	}

	var t1 jpxT1
	for _, t := range d.tiles {
		if err := d.layout(t); err != nil {
			return nil, err
		}
		if err := d.readPackets(t); err != nil {
			return nil, err
		}

		ints := make([][]int32, len(t.comps))
		floats := make([][]float32, len(t.comps))
		for ci, tc := range t.comps {
			// A component nothing was sent for is all zeros, and there
			// is no need to transform zeros to find that out — which
			// matters, since a stream of a few bytes may declare a
			// picture of many millions of samples.
			if !tc.hasData() {
				tc.res = nil
				continue
			}
			for _, res := range tc.res {
				for _, b := range res.bands {
					b.alloc()
				}
				for _, pr := range res.precincts {
					for bi := range pr.bands {
						pb := &pr.bands[bi]
						for k := range pb.blocks {
							jpxDecodeInto(&t1, pb.band, &pb.blocks[k], tc.cod.style, tc.roi)
						}
					}
				}
			}
			if tc.cod.reversible {
				ints[ci] = jpxInverse53(tc)
			} else {
				floats[ci] = jpxInverse97(tc)
			}
			tc.res = nil // the coefficients have served their purpose
		}
		// The colour transform mixes the first three components, so a
		// silent one among them needs its zeros after all.
		if t.params.mct != 0 && len(t.comps) >= 3 {
			some := false
			for ci := 0; ci < 3; ci++ {
				some = some || ints[ci] != nil || floats[ci] != nil
			}
			for ci := 0; some && ci < 3; ci++ {
				if ints[ci] == nil && floats[ci] == nil {
					tc := t.comps[ci]
					n := max((tc.x1-tc.x0)*(tc.y1-tc.y0), 0)
					if tc.cod.reversible {
						ints[ci] = make([]int32, n)
					} else {
						floats[ci] = make([]float32, n)
					}
				}
			}
		}
		jpxColourTransform(t, ints, floats)

		// Into the picture: rounded, shifted back up from around zero,
		// and held to the range the component's depth allows.
		for ci, tc := range t.comps {
			c, g := d.comps[ci], &grids[ci]
			lo, hi := int32(0), int32(1)<<uint(c.depth)-1
			shift := int32(1) << uint(c.depth-1)
			if c.signed {
				lo, hi, shift = -shift, shift-1, 0
			}
			w := tc.x1 - tc.x0
			for y := tc.y0; y < tc.y1; y++ {
				gy := y - g.y0
				if gy < 0 || gy >= g.h {
					continue
				}
				for x := tc.x0; x < tc.x1; x++ {
					gx := x - g.x0
					if gx < 0 || gx >= g.w {
						continue
					}
					i := (y-tc.y0)*w + x - tc.x0
					var v int32
					if ints[ci] != nil {
						v = ints[ci][i]
						v64 := int64(v) + int64(shift)
						if v64 < int64(lo) {
							v64 = int64(lo)
						} else if v64 > int64(hi) {
							v64 = int64(hi)
						}
						g.data[gy*g.w+gx] = int32(v64)
					} else if floats[ci] != nil {
						g.data[gy*g.w+gx] = jpxFloatToSample(floats[ci][i], lo, hi, shift)
					} else {
						v64 := int64(shift)
						if v64 < int64(lo) {
							v64 = int64(lo)
						} else if v64 > int64(hi) {
							v64 = int64(hi)
						}
						g.data[gy*g.w+gx] = int32(v64)
					}
				}
			}
		}
		t.comps, t.data = nil, nil // a tile's working memory is not kept
	}

	// Every component is brought to the picture's size, a subsampled one
	// by repeating its samples.
	for i, c := range d.comps {
		g := grids[i]
		if c.dx == 1 && c.dy == 1 && g.w == img.width && g.h == img.height {
			img.planes = append(img.planes, g.data)
			continue
		}
		plane := make([]int32, img.width*img.height)
		for y := 0; y < img.height; y++ {
			gy := max(0, min(g.h-1, (d.yo+y)/c.dy-g.y0))
			for x := 0; x < img.width; x++ {
				gx := max(0, min(g.w-1, (d.xo+x)/c.dx-g.x0))
				plane[y*img.width+x] = g.data[gy*g.w+gx]
			}
		}
		img.planes = append(img.planes, plane)
	}
	return img, nil
}

// jpxFloatToSample rounds a 9/7 DWT floating-point sample, shifts it into the
// component's unsigned/signed range, and clamps NaN/out-of-range values before
// converting to int32 so extreme values never wrap.
func jpxFloatToSample(f float32, lo, hi, shift int32) int32 {
	fLo := float32(lo - shift)
	fHi := float32(hi - shift)
	var v int32
	switch {
	case f != f: // NaN
		v = 0
	case f <= fLo:
		v = lo - shift
	case f >= fHi:
		v = hi - shift
	case f >= 0:
		v = int32(f + 0.5)
	default:
		v = -int32(0.5 - f)
	}
	v64 := int64(v) + int64(shift)
	if v64 < int64(lo) {
		v64 = int64(lo)
	} else if v64 > int64(hi) {
		v64 = int64(hi)
	}
	return int32(v64)
}

// hasData reports whether any code-block of the component was sent
// anything.
func (tc *jpxTileComp) hasData() bool {
	for _, res := range tc.res {
		for _, pr := range res.precincts {
			for bi := range pr.bands {
				for k := range pr.bands[bi].blocks {
					if len(pr.bands[bi].blocks[k].segs) > 0 {
						return true
					}
				}
			}
		}
	}
	return false
}

// jpxDecodeInto decodes one code-block and writes its coefficients into
// its sub-band.
func jpxDecodeInto(t1 *jpxT1, b *jpxBand, blk *jpxBlock, style, roi int) {
	if !blk.included || len(blk.segs) == 0 || blk.numbps < 1 || roi < 0 || blk.numbps+roi > 30 {
		return
	}
	t1.decodeBlock(blk, b.orient, style, roi)
	bw := b.x1 - b.x0
	for y := 0; y < t1.h; y++ {
		src := (y+1)*t1.fw + 1
		dst := (blk.y0-b.y0+y)*bw + blk.x0 - b.x0
		for x := 0; x < t1.w; x++ {
			m := t1.mag[src+x]
			if m == 0 {
				continue
			}
			neg := t1.fl[src+x]&jpxNeg != 0
			if b.ints != nil {
				// The extra half-bit goes: a reversible transform has
				// whole numbers.
				v := m / 2
				if neg {
					v = -v
				}
				b.ints[dst+x] = v
			} else {
				v := float32(m) * 0.5 * b.step
				if neg {
					v = -v
				}
				b.floats[dst+x] = v
			}
		}
	}
}

// --- the wavelet ---

// jpxMirror reflects an index back into 0..n-1 about the ends, which is
// how the transform extends a line past them.
func jpxMirror(i, n int) int {
	if n == 1 {
		return 0
	}
	for i < 0 || i >= n {
		if i < 0 {
			i = -i
		}
		if i >= n {
			i = 2*(n-1) - i
		}
	}
	return i
}

// jpxInverse53 undoes the reversible transform of a tile-component and
// returns its samples.
func jpxInverse53(tc *jpxTileComp) []int32 {
	low := tc.res[0].bands[0].ints
	var line []int32
	for r := 1; r < len(tc.res); r++ {
		res, below := tc.res[r], tc.res[r-1]
		w, h := res.x1-res.x0, res.y1-res.y0
		out := make([]int32, max(w*h, 0))
		if w > 0 && h > 0 {
			jpxInterleave(res, below, func(i int, b *jpxBand, j int) {
				if b == nil {
					out[i] = low[j]
				} else {
					out[i] = b.ints[j]
				}
			})
			if n := max(w, h); cap(line) < n {
				line = make([]int32, n)
			}
			for y := 0; y < h; y++ {
				jpxSynth53(out[y*w:(y+1)*w], res.x0)
			}
			col := line[:h]
			for x := 0; x < w; x++ {
				for y := 0; y < h; y++ {
					col[y] = out[y*w+x]
				}
				jpxSynth53(col, res.y0)
				for y := 0; y < h; y++ {
					out[y*w+x] = col[y]
				}
			}
		}
		low = out
	}
	return low
}

// jpxInterleave puts a resolution's four sources where the transform
// expects them: the resolution below on the even rows and columns, the
// three detail bands on the odd ones. The callback is given the place
// in the output and where it comes from, a nil band meaning the
// resolution below.
func jpxInterleave(res, below *jpxRes, put func(i int, b *jpxBand, j int)) {
	w := res.x1 - res.x0
	lw := below.x1 - below.x0
	for y := res.y0; y < res.y1; y++ {
		for x := res.x0; x < res.x1; x++ {
			i := (y-res.y0)*w + x - res.x0
			o := x&1 | (y&1)<<1
			if o == 0 {
				put(i, nil, (y>>1-below.y0)*lw+x>>1-below.x0)
				continue
			}
			b := res.bands[o-1]
			put(i, b, (y>>1-b.y0)*(b.x1-b.x0)+x>>1-b.x0)
		}
	}
}

// jpxSynth53 undoes one line of the reversible transform in place. The
// line starts at position i0, and it is the parity of a position, not
// of an index, that says whether a sample is low-pass or high.
func jpxSynth53(a []int32, i0 int) {
	n := len(a)
	if n == 1 {
		if i0&1 == 1 {
			a[0] /= 2
		}
		return
	}
	first := i0 & 1 // the index of the first even position
	at := func(i int) int32 { return a[jpxMirror(i, n)] }
	for i := first; i < n; i += 2 {
		a[i] -= (at(i-1) + at(i+1) + 2) >> 2
	}
	for i := 1 - first; i < n; i += 2 {
		a[i] += (at(i-1) + at(i+1)) >> 1
	}
}

// The irreversible transform's lifting steps.
const (
	jpxAlpha = -1.586134342059924
	jpxBeta  = -0.052980118572961
	jpxGamma = 0.882911075530934
	jpxDelta = 0.443506852043971
	jpxK     = 1.230174104914001
)

// jpxInverse97 undoes the irreversible transform of a tile-component.
func jpxInverse97(tc *jpxTileComp) []float32 {
	low := tc.res[0].bands[0].floats
	var line []float32
	for r := 1; r < len(tc.res); r++ {
		res, below := tc.res[r], tc.res[r-1]
		w, h := res.x1-res.x0, res.y1-res.y0
		out := make([]float32, max(w*h, 0))
		if w > 0 && h > 0 {
			jpxInterleave(res, below, func(i int, b *jpxBand, j int) {
				if b == nil {
					out[i] = low[j]
				} else {
					out[i] = b.floats[j]
				}
			})
			if n := max(w, h); cap(line) < n {
				line = make([]float32, n)
			}
			for y := 0; y < h; y++ {
				jpxSynth97(out[y*w:(y+1)*w], res.x0)
			}
			col := line[:h]
			for x := 0; x < w; x++ {
				for y := 0; y < h; y++ {
					col[y] = out[y*w+x]
				}
				jpxSynth97(col, res.y0)
				for y := 0; y < h; y++ {
					out[y*w+x] = col[y]
				}
			}
		}
		low = out
	}
	return low
}

func jpxSynth97(a []float32, i0 int) {
	n := len(a)
	if n == 1 {
		if i0&1 == 1 {
			a[0] /= 2
		}
		return
	}
	first := i0 & 1
	at := func(i int) float32 { return a[jpxMirror(i, n)] }
	for i := first; i < n; i += 2 {
		a[i] *= jpxK
	}
	for i := 1 - first; i < n; i += 2 {
		a[i] *= 1 / jpxK
	}
	for _, step := range [4]struct {
		even bool
		c    float32
	}{{true, jpxDelta}, {false, jpxGamma}, {true, jpxBeta}, {false, jpxAlpha}} {
		start := first
		if !step.even {
			start = 1 - first
		}
		for i := start; i < n; i += 2 {
			a[i] -= step.c * (at(i-1) + at(i+1))
		}
	}
}

// --- the colour transform ---

// jpxColourTransform undoes the transform that decorrelates the first
// three components, where the tile used one.
func jpxColourTransform(t *jpxTile, ints [][]int32, floats [][]float32) {
	if t.params.mct == 0 || len(t.comps) < 3 {
		return
	}
	a, b, c := t.comps[0], t.comps[1], t.comps[2]
	same := func(p, q *jpxTileComp) bool {
		return p.x0 == q.x0 && p.y0 == q.y0 && p.x1 == q.x1 && p.y1 == q.y1
	}
	if !same(a, b) || !same(a, c) {
		return
	}
	switch {
	case ints[0] != nil && ints[1] != nil && ints[2] != nil:
		for i := range ints[0] {
			y, u, v := ints[0][i], ints[1][i], ints[2][i]
			g := y - (u+v)>>2
			ints[0][i], ints[1][i], ints[2][i] = v+g, g, u+g
		}
	case floats[0] != nil && floats[1] != nil && floats[2] != nil:
		for i := range floats[0] {
			y, u, v := floats[0][i], floats[1][i], floats[2][i]
			floats[0][i] = y + 1.402*v
			floats[1][i] = y - 0.34413*u - 0.71414*v
			floats[2][i] = y + 1.772*u
		}
	}
}
