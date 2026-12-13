package gopdf

// Putting a JPEG 2000 tile back together: the code-blocks into their
// sub-bands, the sub-bands through the wavelet into samples, the
// components out of the colour transform, and the tile into its place
// in the picture.

// decode decodes every tile and assembles the picture.
func (d *jpxDecoder) decode(img *jpxImage) (*jpxImage, error) {
	// At a reduced resolution every coordinate on the reference grid is
	// divided by two for each level dropped, rounding up, which is where
	// the standard puts the samples of a lower resolution.
	r := uint(d.reduce)
	xsiz, ysiz := jpxCeilPow2(d.xsiz, r), jpxCeilPow2(d.ysiz, r)
	xo, yo := jpxCeilPow2(d.xo, r), jpxCeilPow2(d.yo, r)
	img.width, img.height = xsiz-xo, ysiz-yo
	// Each component is decoded on its own grid, which is coarser than
	// the picture's where the component is subsampled.
	type grid struct {
		x0, y0, w, h int
		data         []int32
	}
	grids := make([]grid, len(d.comps))
	for i, c := range d.comps {
		g := grid{x0: jpxCeilPow2(jpxCeilDiv(d.xo, c.dx), r), y0: jpxCeilPow2(jpxCeilDiv(d.yo, c.dy), r)}
		g.w = jpxCeilPow2(jpxCeilDiv(d.xsiz, c.dx), r) - g.x0
		g.h = jpxCeilPow2(jpxCeilDiv(d.ysiz, c.dy), r) - g.y0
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
		// Each tile's structures are freed before the next is laid out,
		// so each is held to a cap of its own, in proportion to its size.
		d.budget = d.tileBudget(t)
		if err := d.layout(t); err != nil {
			return nil, err
		}
		d.readPackets(t)
		if d.workOut {
			// A picture decoded part of the way is not the picture.
			return nil, errJPXBudget
		}

		// The resolutions above the ones kept are read past and never
		// decoded, and each tile-component shrinks to the bounds of the
		// highest resolution it keeps.
		if d.reduce > 0 {
			for _, tc := range t.comps {
				keep := len(tc.res) - d.reduce
				if keep < 1 {
					return nil, errJPX // chooseReduce saw to this; never trust it blindly
				}
				tc.res = tc.res[:keep]
				top := tc.res[keep-1]
				tc.x0, tc.y0, tc.x1, tc.y1 = top.x0, top.y0, top.x1, top.y1
			}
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
							if err := d.decodeBlockInto(&t1, pb.band, &pb.blocks[k], tc.cod.style, tc.roi); err != nil {
								return nil, err
							}
						}
					}
				}
			}
			var err error
			if tc.cod.atkIndex > 0 && t.params.atk != nil && t.params.atk[tc.cod.atkIndex] != nil {
				atk := t.params.atk[tc.cod.atkIndex]
				if atk.reversible {
					ints[ci], err = d.inverse53(tc)
				} else {
					floats[ci], err = d.inverseATK(tc, atk)
				}
			} else if tc.cod.reversible {
				ints[ci], err = d.inverse53(tc)
			} else {
				floats[ci], err = d.inverse97(tc)
			}
			if err != nil {
				return nil, err
			}
			tc.res = nil // the coefficients have served their purpose
		}
		// The colour transform mixes the first three components, so a
		// silent one among them needs its zeros after all.
		if len(t.params.mco) == 0 && t.params.mct != 0 && len(t.comps) >= 3 {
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
		part2Transformed, err := jpxColourTransformEx(d, t, ints, floats)
		if err != nil {
			return nil, err
		}

		// Into the picture: rounded, shifted back up from around zero,
		// and held to the range the component's depth allows.
		for ci, tc := range t.comps {
			c, g := d.comps[ci], &grids[ci]
			lo, hi := int32(0), int32(1)<<uint(c.depth)-1
			shift := int32(1) << uint(c.depth-1)
			if c.signed {
				lo, hi, shift = -shift, shift-1, 0
			}
			// ISO/IEC 15444-2 §G.4.1: skip Part 1 DC level shift for
			// components transformed by Part 2 MCT (which supplies its own
			// offset array).
			if part2Transformed != nil && ci < len(part2Transformed) && part2Transformed[ci] {
				shift = 0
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
					switch {
					case ints[ci] != nil && i >= 0 && i < len(ints[ci]):
						v = jpxClampSample(int64(ints[ci][i])+int64(shift), lo, hi)
					case floats[ci] != nil && i >= 0 && i < len(floats[ci]):
						v = jpxFloatToSample(floats[ci][i], lo, hi, shift)
					default:
						v = jpxClampSample(int64(shift), lo, hi)
					}
					g.data[gy*g.w+gx] = v
				}
			}
		}
		t.comps, t.data, t.headers, t.parts = nil, nil, nil, nil // a tile's working memory is not kept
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
			gy := max(0, min(g.h-1, (yo+y)/c.dy-g.y0))
			for x := 0; x < img.width; x++ {
				gx := max(0, min(g.w-1, (xo+x)/c.dx-g.x0))
				plane[y*img.width+x] = g.data[gy*g.w+gx]
			}
		}
		img.planes = append(img.planes, plane)
	}
	return img, nil
}

// jpxClampSample holds a sample, worked out in 64 bits so that nothing
// wraps on the way, to the range [lo, hi].
func jpxClampSample(v int64, lo, hi int32) int32 {
	if v < int64(lo) {
		return lo
	}
	if v > int64(hi) {
		return hi
	}
	return int32(v)
}

// jpxFloatToSample rounds a sample of the irreversible wavelet, shifts it
// back up from around zero and holds it to [lo, hi]. NaN and values far
// out of range are settled before the conversion to an integer, which
// would otherwise wrap.
func jpxFloatToSample(f float32, lo, hi, shift int32) int32 {
	var v int64
	switch {
	case f != f: // NaN
		v = 0
	case f <= float32(int64(lo)-int64(shift)):
		v = int64(lo) - int64(shift)
	case f >= float32(int64(hi)-int64(shift)):
		v = int64(hi) - int64(shift)
	case f >= 0:
		v = int64(f + 0.5)
	default:
		v = -int64(0.5 - f)
	}
	return jpxClampSample(v+int64(shift), lo, hi)
}

// jpxDecodeInto decodes one code-block into its sub-band without
// metering it against any decoder's budget.
func jpxDecodeInto(t1 *jpxT1, b *jpxBand, blk *jpxBlock, style, roi int) {
	_ = (*jpxDecoder)(nil).decodeBlockInto(t1, b, blk, style, roi)
}

// blkHasData reports whether a code-block received at least one coded byte.
func blkHasData(blk *jpxBlock) bool {
	for i := range blk.segs {
		if len(blk.segs[i].data) > 0 {
			return true
		}
	}
	return false
}

// hasData reports whether any code-block of the component was sent
// actual coded bytes.
func (tc *jpxTileComp) hasData() bool {
	for _, res := range tc.res {
		for _, pr := range res.precincts {
			for bi := range pr.bands {
				for k := range pr.bands[bi].blocks {
					if blkHasData(&pr.bands[bi].blocks[k]) {
						return true
					}
				}
			}
		}
	}
	return false
}

// decodeBlockInto meters and decodes one code-block and writes its
// coefficients into its sub-band.
func (d *jpxDecoder) decodeBlockInto(t1 *jpxT1, b *jpxBand, blk *jpxBlock, style, roi int) error {
	// A band of no magnitude planes holds only zeros, in a region of
	// interest or not: what it was shifted up from is zero too.
	if !blk.included || !blkHasData(blk) || blk.numbps < 1 || roi < 0 {
		return nil
	}
	if blk.numbps+roi > 61 {
		return errJPX
	}
	bw, bh := blk.x1-blk.x0, blk.y1-blk.y0
	if bw <= 0 || bh <= 0 {
		return nil
	}
	if d != nil {
		maxPasses := 3*(blk.numbps+roi) - 2
		passes := 0
		for si := range blk.segs {
			passes += blk.segs[si].passes
			if passes >= maxPasses {
				passes = maxPasses
				break
			}
		}
		if passes > 0 {
			cost := (int64(bw) * int64(bh) * int64(passes)) / 8
			if cost < 1 {
				cost = 1
			}
			if !d.spendSamples(cost) {
				return errJPXBudget
			}
		}
	}
	t1.decodeBlock(blk, b.orient, style, roi)
	bandW := b.x1 - b.x0
	for y := 0; y < t1.h; y++ {
		src := (y+1)*t1.fw + 1
		dst := (blk.y0-b.y0+y)*bandW + blk.x0 - b.x0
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
				b.ints[dst+x] = int32(v)
			} else {
				v := float32(float64(m) * 0.5 * float64(b.step))
				if neg {
					v = -v
				}
				b.floats[dst+x] = v
			}
		}
	}
	return nil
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
	out, _ := (*jpxDecoder)(nil).inverse53(tc)
	return out
}

func (d *jpxDecoder) inverse53(tc *jpxTileComp) ([]int32, error) {
	low := tc.res[0].bands[0].ints
	var line []int32
	for r := 1; r < len(tc.res); r++ {
		res, below := tc.res[r], tc.res[r-1]
		w, h := res.x1-res.x0, res.y1-res.y0
		if d != nil && w > 0 && h > 0 {
			cost := (int64(w) * int64(h)) / 8
			if cost < 1 {
				cost = 1
			}
			if !d.spendSamples(cost) {
				return nil, errJPXBudget
			}
		}
		out := make([]int32, max(w*h, 0))
		if w > 0 && h > 0 {
			jpxInterleave(res, below, func(i int, b *jpxBand, j int) {
				if b == nil {
					if j >= 0 && j < len(low) {
						out[i] = low[j]
					}
				} else if j >= 0 && j < len(b.ints) {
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
	return low, nil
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
	out, _ := (*jpxDecoder)(nil).inverse97(tc)
	return out
}

func (d *jpxDecoder) inverse97(tc *jpxTileComp) ([]float32, error) {
	low := tc.res[0].bands[0].floats
	var line []float32
	for r := 1; r < len(tc.res); r++ {
		res, below := tc.res[r], tc.res[r-1]
		w, h := res.x1-res.x0, res.y1-res.y0
		if d != nil && w > 0 && h > 0 {
			cost := (int64(w) * int64(h)) / 4
			if cost < 1 {
				cost = 1
			}
			if !d.spendSamples(cost) {
				return nil, errJPXBudget
			}
		}
		out := make([]float32, max(w*h, 0))
		if w > 0 && h > 0 {
			jpxInterleave(res, below, func(i int, b *jpxBand, j int) {
				if b == nil {
					if j >= 0 && j < len(low) {
						out[i] = low[j]
					}
				} else if j >= 0 && j < len(b.floats) {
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
	return low, nil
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

// jpxColourTransform undoes the transform that decorrelates the components:
// either ISO/IEC 15444-2 Part 2 MCO/MCC/MCT matrix transforms or Part 1 RCT/ICT.
func jpxColourTransform(t *jpxTile, ints [][]int32, floats [][]float32) {
	_, _ = jpxColourTransformEx(nil, t, ints, floats)
}

func jpxColourTransformEx(d *jpxDecoder, t *jpxTile, ints [][]int32, floats [][]float32) ([]bool, error) {
	if len(t.params.mco) > 0 && len(t.params.mcc) > 0 {
		return jpxPart2MCTTransform(d, t, ints, floats)
	}
	if t.params.mct == 0 || len(t.comps) < 3 {
		return nil, nil
	}
	a, b, c := t.comps[0], t.comps[1], t.comps[2]
	same := func(p, q *jpxTileComp) bool {
		return p.x0 == q.x0 && p.y0 == q.y0 && p.x1 == q.x1 && p.y1 == q.y1
	}
	if !same(a, b) || !same(a, c) {
		return nil, nil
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
	return nil, nil
}

// jpxPart2MCTTransform executes ISO/IEC 15444-2 Part 2 inverse multi-component
// decorrelation matrices and offset arrays in reverse MCO stage order, metering
// memory and sample work against d when d != nil.
func jpxPart2MCTTransform(d *jpxDecoder, t *jpxTile, ints [][]int32, floats [][]float32) ([]bool, error) {
	transformed := make([]bool, len(t.comps))
	for s := len(t.params.mco) - 1; s >= 0; s-- {
		mcc := t.params.mcc[t.params.mco[s]]
		if mcc == nil {
			continue
		}
		for _, st := range mcc.stages {
			nIn, nOut := len(st.inputs), len(st.outputs)
			if nIn == 0 || nOut == 0 || nIn > jpxMaxComps || nOut > jpxMaxComps {
				continue
			}
			var mat []float64
			if st.decorIdx > 0 && t.params.mctArrays != nil {
				var arr *jpxMCTArray
				if st.kind == 0 {
					arr = t.params.mctArrays[(0<<8)|st.decorIdx]
				}
				if arr == nil {
					arr = t.params.mctArrays[(1<<8)|st.decorIdx]
				}
				if arr != nil && len(arr.vals) >= nIn*nOut {
					mat = arr.vals
				}
			}
			var off []float64
			if st.offsetIdx > 0 && t.params.mctArrays != nil {
				if arr := t.params.mctArrays[(2<<8)|st.offsetIdx]; arr != nil && len(arr.vals) >= nOut {
					off = arr.vals
				}
			}
			if mat == nil && off == nil {
				continue
			}
			// Determine common sample length across all referenced input and
			// output components so no output buffer is sized smaller than its
			// destination tile-component.
			nSamp := -1
			valid := true
			checkComp := func(ci int) bool {
				if ci < 0 || ci >= len(t.comps) {
					return false
				}
				tc := t.comps[ci]
				l := (tc.x1 - tc.x0) * (tc.y1 - tc.y0)
				if nSamp < 0 {
					nSamp = l
				} else if l != nSamp {
					return false
				}
				return true
			}
			for _, ci := range st.inputs {
				if !checkComp(ci) {
					valid = false
					break
				}
			}
			for _, co := range st.outputs {
				if !valid || !checkComp(co) {
					valid = false
					break
				}
			}
			if !valid || nSamp <= 0 {
				continue
			}

			// Skip silent tiles when all inputs are nil and all offsets are zero.
			allSilent := true
			for _, ci := range st.inputs {
				if ints[ci] != nil || floats[ci] != nil {
					allSilent = false
					break
				}
			}
			allZeroOff := true
			if off != nil {
				for r := 0; r < nOut; r++ {
					if off[r] != 0 {
						allZeroOff = false
						break
					}
				}
			}
			if allSilent && allZeroOff {
				for _, co := range st.outputs {
					transformed[co] = true
				}
				continue
			}

			// Charge working buffers and sample operations against decoder budgets.
			if d != nil {
				var memBytes int64
				var ops int64
				if mat != nil {
					memBytes = int64(nIn)*int64(nSamp)*8 + int64(nOut)*int64(nSamp)*4
					ops = int64(nOut) * int64(nIn) * int64(nSamp)
				} else {
					memBytes = int64(nOut) * int64(nSamp) * 4
					ops = int64(nOut) * int64(nSamp)
				}
				if memBytes > int64(d.budget) {
					return nil, errJPXBudget
				}
				d.budget -= int(memBytes)
				work := (ops + 3) / 4
				if work < 1 {
					work = 1
				}
				if !d.spendSamples(work) {
					return nil, errJPXBudget
				}
			}

			if mat == nil {
				// Offset-only stage: avoid allocating float64 inVals buffers.
				outBufs := make([][]float32, nOut)
				for r := range st.outputs {
					outF := make([]float32, nSamp)
					bias := off[r]
					if r < nIn {
						ci := st.inputs[r]
						if floats[ci] != nil && len(floats[ci]) >= nSamp {
							for i := 0; i < nSamp; i++ {
								outF[i] = float32(bias + float64(floats[ci][i]))
							}
						} else if ints[ci] != nil && len(ints[ci]) >= nSamp {
							for i := 0; i < nSamp; i++ {
								outF[i] = float32(bias + float64(ints[ci][i]))
							}
						} else if bias != 0 {
							bf := float32(bias)
							for i := 0; i < nSamp; i++ {
								outF[i] = bf
							}
						}
					} else if bias != 0 {
						bf := float32(bias)
						for i := 0; i < nSamp; i++ {
							outF[i] = bf
						}
					}
					outBufs[r] = outF
				}
				for r, co := range st.outputs {
					floats[co] = outBufs[r]
					ints[co] = nil
					transformed[co] = true
				}
				continue
			}

			// Matrix decorrelation stage: gather inputs then compute outputs.
			inVals := make([][]float64, nIn)
			for k, ci := range st.inputs {
				buf := make([]float64, nSamp)
				if floats[ci] != nil && len(floats[ci]) >= nSamp {
					for i := 0; i < nSamp; i++ {
						buf[i] = float64(floats[ci][i])
					}
				} else if ints[ci] != nil && len(ints[ci]) >= nSamp {
					for i := 0; i < nSamp; i++ {
						buf[i] = float64(ints[ci][i])
					}
				}
				inVals[k] = buf
			}
			for r, co := range st.outputs {
				outF := make([]float32, nSamp)
				bias := 0.0
				if off != nil {
					bias = off[r]
				}
				for i := 0; i < nSamp; i++ {
					sum := bias
					for k := 0; k < nIn; k++ {
						sum += mat[r*nIn+k] * inVals[k][i]
					}
					outF[i] = float32(sum)
				}
				floats[co] = outF
				ints[co] = nil
				transformed[co] = true
			}
		}
	}
	return transformed, nil
}

// jpxInverseATK runs an ISO/IEC 15444-2 arbitrary irreversible lifting wavelet
// synthesis over tc using the steps declared by atk.
func jpxInverseATK(tc *jpxTileComp, atk *jpxATK) []float32 {
	out, _ := (*jpxDecoder)(nil).inverseATK(tc, atk)
	return out
}

func (d *jpxDecoder) inverseATK(tc *jpxTileComp, atk *jpxATK) ([]float32, error) {
	if len(atk.steps) == 0 {
		return d.inverse97(tc)
	}
	low := tc.res[0].bands[0].floats
	var line []float32
	for r := 1; r < len(tc.res); r++ {
		res, below := tc.res[r], tc.res[r-1]
		w, h := res.x1-res.x0, res.y1-res.y0
		if d != nil && w > 0 && h > 0 {
			cost := (int64(w) * int64(h) * int64(len(atk.steps))) / 4
			if cost < 1 {
				cost = 1
			}
			if !d.spendSamples(cost) {
				return nil, errJPXBudget
			}
		}
		out := make([]float32, max(w*h, 0))
		if w > 0 && h > 0 {
			jpxInterleave(res, below, func(i int, b *jpxBand, j int) {
				if b == nil {
					if j >= 0 && j < len(low) {
						out[i] = low[j]
					}
				} else if j >= 0 && j < len(b.floats) {
					out[i] = b.floats[j]
				}
			})
			if n := max(w, h); cap(line) < n {
				line = make([]float32, n)
			}
			for y := 0; y < h; y++ {
				jpxSynthATK(out[y*w:(y+1)*w], res.x0&1, atk)
			}
			col := line[:h]
			for x := 0; x < w; x++ {
				for y := 0; y < h; y++ {
					col[y] = out[y*w+x]
				}
				jpxSynthATK(col, res.y0&1, atk)
				for y := 0; y < h; y++ {
					out[y*w+x] = col[y]
				}
			}
		}
		low = out
	}
	return low, nil
}

func jpxSynthATK(a []float32, parity int, atk *jpxATK) {
	n := len(a)
	if n == 1 {
		if parity == 1 {
			a[0] *= 0.5
		}
		return
	}
	first := parity
	at := func(i int) float32 { return a[jpxMirror(i, n)] }
	k := float32(atk.gain)
	if k != 0 && k != 1 {
		for i := first; i < n; i += 2 {
			a[i] *= k
		}
		for i := 1 - first; i < n; i += 2 {
			a[i] /= k
		}
	}
	for s := len(atk.steps) - 1; s >= 0; s-- {
		st := atk.steps[s]
		start := first
		if !st.even {
			start = 1 - first
		}
		c := float32(st.alpha)
		for i := start; i < n; i += 2 {
			a[i] -= c * (at(i-1) + at(i+1))
		}
	}
}
