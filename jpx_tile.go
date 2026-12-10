package gopdf

import (
	"encoding/binary"
	"sort"
)

// A tile of a JPEG 2000 picture: how it is cut into resolutions,
// sub-bands, precincts and code-blocks, and the packets that say which
// code-block gets which bytes.

type jpxTilePart struct {
	data    []byte
	headers []byte
	packed  bool
	poc     []jpxProgression
}

type jpxTile struct {
	index  int
	params jpxParams
	data   []byte
	// headers holds the tile's packet headers where the stream keeps
	// them apart from the packets; packed says that it does.
	headers        []byte
	packed         bool
	parts          []jpxTilePart
	ownParams      bool // params is the tile's own copy, not the main header's
	hdr            *jpxBits
	x0, y0, x1, y1 int
	comps          []*jpxTileComp
}

type jpxTileComp struct {
	x0, y0, x1, y1 int
	roi            int
	cod            jpxCoding
	res            []*jpxRes
}

// jpxRes is one resolution of a tile-component: the sub-bands that take
// it from the resolution below, and the precincts its packets come in.
type jpxRes struct {
	x0, y0, x1, y1 int
	ppx, ppy       uint
	pw, ph         int
	bands          []*jpxBand
	precincts      []*jpxPrecinct
}

type jpxBand struct {
	orient         int // 0 LL, 1 HL, 2 LH, 3 HH
	x0, y0, x1, y1 int
	numbps         int
	step           float32
	reversible     bool
	ints           []int32   // a reversible band's coefficients
	floats         []float32 // an irreversible band's
}

type jpxPrecinct struct {
	// Where the precinct sits on the reference grid, which is what the
	// position-first progressions are ordered by.
	refX, refY int
	// done counts the layers already read, which is how a stretch of
	// packets knows where the stretches before it left off.
	done  int
	bands []jpxPrecinctBand
}

// jpxPrecinctBand is a precinct's share of one sub-band: its code-blocks
// and the two tag trees their first appearance is coded with.
type jpxPrecinctBand struct {
	band   *jpxBand
	cw, ch int
	blocks []jpxBlock
	incl   *jpxTagTree
	zero   *jpxTagTree
}

type jpxBlock struct {
	x0, y0, x1, y1 int // in the sub-band's own coordinates
	included       bool
	numbps         int
	lblock         int
	segs           []jpxSeg
}

// jpxSeg is one codeword segment: a run of coding passes whose bytes
// form one stream for the arithmetic or the raw decoder.
type jpxSeg struct {
	data   []byte
	passes int
	max    int
}

// alloc gives a sub-band the memory for its coefficients. It is not
// done when the tile is laid out: a tile's components are decoded one
// after another, and only the one in hand needs its coefficients.
func (b *jpxBand) alloc() {
	n := (b.x1 - b.x0) * (b.y1 - b.y0)
	if n < 0 {
		n = 0
	}
	if b.reversible {
		b.ints = make([]int32, n)
	} else {
		b.floats = make([]float32, n)
	}
}

// --- laying a tile out ---

// tileBudget is the byte cap for one tile's precincts, code-blocks and
// tag trees: what a tile of its size laid out in small precincts and
// code-blocks needs, never less than jpxMaxPartBytes nor more than
// jpxMaxTileBytes.
func (d *jpxDecoder) tileBudget(t *jpxTile) int {
	if d.tilesX <= 0 {
		return jpxMaxPartBytes
	}
	x0, y0, x1, y1 := d.tileRect(t.index)
	samples := 0
	for _, c := range d.comps {
		if c.dx <= 0 || c.dy <= 0 {
			continue
		}
		w := jpxCeilDiv(x1, c.dx) - jpxCeilDiv(x0, c.dx)
		h := jpxCeilDiv(y1, c.dy) - jpxCeilDiv(y0, c.dy)
		if w > 0 && h > 0 {
			samples += w * h
		}
	}
	b := jpxTileBytesPerSample * samples
	return min(max(b, jpxMaxPartBytes), jpxMaxTileBytes)
}

// tileRect is the area of the picture's grid that tile index covers.
// It is worked out in 64 bits: a tile's far edge, before it is held to
// the picture's, need not fit in an int on every platform.
func (d *jpxDecoder) tileRect(index int) (x0, y0, x1, y1 int) {
	p, q := int64(index%d.tilesX), int64(index/d.tilesX)
	tx0, ty0 := int64(d.xto)+p*int64(d.xt), int64(d.yto)+q*int64(d.yt)
	tx1, ty1 := tx0+int64(d.xt), ty0+int64(d.yt)
	if tx0 < int64(d.xo) {
		tx0 = int64(d.xo)
	}
	if ty0 < int64(d.yo) {
		ty0 = int64(d.yo)
	}
	if tx1 > int64(d.xsiz) {
		tx1 = int64(d.xsiz)
	}
	if ty1 > int64(d.ysiz) {
		ty1 = int64(d.ysiz)
	}
	return int(tx0), int(ty0), int(tx1), int(ty1)
}

func (d *jpxDecoder) layout(t *jpxTile) error {
	t.x0, t.y0, t.x1, t.y1 = d.tileRect(t.index)

	for ci, c := range d.comps {
		cod, quant := t.params.cod[ci], t.params.qcd[ci]
		if cod.atkIndex > 0 && t.params.atk != nil && t.params.atk[cod.atkIndex] != nil {
			cod.reversible = t.params.atk[cod.atkIndex].reversible
		}
		tc := &jpxTileComp{
			x0: jpxCeilDiv(t.x0, c.dx), y0: jpxCeilDiv(t.y0, c.dy),
			x1: jpxCeilDiv(t.x1, c.dx), y1: jpxCeilDiv(t.y1, c.dy),
			cod: cod, roi: t.params.roi[ci],
		}
		for r := 0; r <= cod.levels; r++ {
			// A resolution and its sub-bands are structures like any
			// other: a stream of many tiles and components each of
			// many levels declares millions of them in a few bytes.
			const perRes, perBand = 160, 112
			if !d.spend((perRes + 3*perBand) / jpxWorkBytes) {
				return errJPXBudget
			}
			if d.budget -= perRes + 3*perBand; d.budget < 0 {
				return errJPXBudget
			}
			sh := uint(cod.levels - r)
			res := &jpxRes{
				x0: jpxCeilPow2(tc.x0, sh), y0: jpxCeilPow2(tc.y0, sh),
				x1: jpxCeilPow2(tc.x1, sh), y1: jpxCeilPow2(tc.y1, sh),
				ppx: uint(cod.ppx[r]), ppy: uint(cod.ppy[r]),
			}
			if res.x1 > res.x0 && res.y1 > res.y0 {
				res.pw = jpxCeilPow2(res.x1, res.ppx) - jpxFloorPow2(res.x0, res.ppx)
				res.ph = jpxCeilPow2(res.y1, res.ppy) - jpxFloorPow2(res.y0, res.ppy)
			}
			// The sub-bands: the one low-pass band at the bottom, and
			// above it the three that carry a level's detail.
			first, last := 0, 0
			if r > 0 {
				first, last = 1, 3
			}
			for o := first; o <= last; o++ {
				b := &jpxBand{orient: o}
				if r == 0 {
					b.x0, b.y0, b.x1, b.y1 = res.x0, res.y0, res.x1, res.y1
				} else {
					nb := uint(cod.levels - r + 1)
					xo, yo := (o&1)<<(nb-1), (o>>1)<<(nb-1)
					b.x0, b.y0 = jpxCeilPow2(tc.x0-xo, nb), jpxCeilPow2(tc.y0-yo, nb)
					b.x1, b.y1 = jpxCeilPow2(tc.x1-xo, nb), jpxCeilPow2(tc.y1-yo, nb)
				}
				if err := jpxQuantize(b, r, c.depth, cod, quant); err != nil {
					return err
				}
				b.reversible = cod.reversible
				res.bands = append(res.bands, b)
			}
			if err := d.layoutPrecincts(t, c, cod, r, res); err != nil {
				return err
			}
			tc.res = append(tc.res, res)
		}
		t.comps = append(t.comps, tc)
	}
	return nil
}

// jpxQuantize works out how many bit-planes a sub-band's coefficients
// have and what one step of them is worth.
func jpxQuantize(b *jpxBand, r, depth int, cod jpxCoding, q jpxQuant) error {
	bandno := 0
	if r > 0 {
		bandno = 3*(r-1) + b.orient
	}
	exp, mant := 0, 0
	if q.style == 1 {
		// Derived: every band's exponent follows from the first one's.
		if len(q.exp) == 0 || len(q.mant) == 0 {
			return errJPX
		}
		exp, mant = q.exp[0], q.mant[0]
		if bandno > 0 {
			exp -= (bandno - 1) / 3
		}
		if exp < 0 {
			exp = 0
		}
	} else {
		if bandno >= len(q.exp) || (q.style != 0 && bandno >= len(q.mant)) {
			return errJPX
		}
		exp = q.exp[bandno]
		if bandno < len(q.mant) {
			mant = q.mant[bandno]
		}
	}
	b.numbps = exp + q.guard - 1
	b.step = 1
	if !cod.reversible {
		gain := 0
		switch b.orient {
		case 1, 2:
			gain = 1
		case 3:
			gain = 2
		}
		// step = 2^(R - exp) * (1 + mant/2^11), R the band's dynamic range.
		e := depth + gain - exp
		s := 1 + float64(mant)/2048
		for ; e > 0; e-- {
			s *= 2
		}
		for ; e < 0; e++ {
			s /= 2
		}
		b.step = float32(s)
	}
	return nil
}

// layoutPrecincts cuts a resolution into precincts and each precinct's
// share of each sub-band into code-blocks.
func (d *jpxDecoder) layoutPrecincts(t *jpxTile, c jpxComp, cod jpxCoding, r int, res *jpxRes) error {
	if res.pw <= 0 || res.ph <= 0 {
		return nil
	}
	perPrecinct := 64 + len(res.bands)*96
	if res.pw > d.budget/perPrecinct/res.ph {
		return errJPXBudget
	}
	n := res.pw * res.ph
	if d.budget -= n * perPrecinct; d.budget < 0 {
		return errJPXBudget
	}
	if !d.spend(n * perPrecinct / jpxWorkBytes) {
		return errJPXBudget
	}
	// A precinct is a square of the resolution; in a sub-band above the
	// lowest it is half that on a side, the band being half the size.
	gx, gy := res.ppx, res.ppy
	if r > 0 {
		gx, gy = gx-1, gy-1
	}
	cbx, cby := uint(min(cod.cbw, int(gx))), uint(min(cod.cbh, int(gy)))
	sh := uint(cod.levels - r)

	res.precincts = make([]*jpxPrecinct, n)
	px0, py0 := jpxFloorPow2(res.x0, res.ppx), jpxFloorPow2(res.y0, res.ppy)
	for i := range res.precincts {
		col, row := px0+i%res.pw, py0+i/res.pw
		pr := &jpxPrecinct{
			refX: max((col<<res.ppx)<<sh*c.dx, t.x0),
			refY: max((row<<res.ppy)<<sh*c.dy, t.y0),
		}
		for _, b := range res.bands {
			pb := jpxPrecinctBand{band: b}
			x0, y0 := max(col<<gx, b.x0), max(row<<gy, b.y0)
			x1, y1 := min((col+1)<<gx, b.x1), min((row+1)<<gy, b.y1)
			if x1 > x0 && y1 > y0 {
				bx0, by0 := jpxFloorPow2(x0, cbx), jpxFloorPow2(y0, cby)
				pb.cw = jpxCeilPow2(x1, cbx) - bx0
				pb.ch = jpxCeilPow2(y1, cby) - by0
				const perBlock = 112 // jpxBlock + tag-tree nodes
				if pb.cw <= 0 || pb.ch <= 0 {
					return errJPX
				}
				if d.budget < 128 || pb.cw > (d.budget-128)/perBlock/pb.ch {
					return errJPXBudget
				}
				nb := pb.cw * pb.ch
				if d.budget -= 128 + nb*perBlock; d.budget < 0 {
					return errJPXBudget
				}
				if !d.spend(nb * perBlock / jpxWorkBytes) {
					return errJPXBudget
				}
				pb.blocks = make([]jpxBlock, nb)
				for k := range pb.blocks {
					bx, by := bx0+k%pb.cw, by0+k/pb.cw
					pb.blocks[k] = jpxBlock{
						x0: max(bx<<cbx, x0), y0: max(by<<cby, y0),
						x1: min((bx+1)<<cbx, x1), y1: min((by+1)<<cby, y1),
					}
				}
				pb.incl = newJPXTagTree(pb.cw, pb.ch)
				pb.zero = newJPXTagTree(pb.cw, pb.ch)
			}
			pr.bands = append(pr.bands, pb)
		}
		res.precincts[i] = pr
	}
	return nil
}

// --- tag trees ---

// jpxTagTree codes a grid of numbers so that small ones, and ones like
// their neighbours, cost little: each node holds the least of the four
// beneath it, and a number is told by answering "is it more than this?"
// from the root down.
type jpxTagTree struct {
	levels []jpxTagLevel
}

type jpxTagLevel struct {
	w, h  int
	value []int32
	low   []int32
}

func newJPXTagTree(w, h int) *jpxTagTree {
	t := &jpxTagTree{}
	for {
		lv := jpxTagLevel{w: w, h: h, value: make([]int32, w*h), low: make([]int32, w*h)}
		for i := range lv.value {
			lv.value[i] = 1 << 30 // not yet known
		}
		t.levels = append(t.levels, lv)
		if w <= 1 && h <= 1 {
			return t
		}
		w, h = (w+1)/2, (h+1)/2
	}
}

// below reports whether the leaf's number is less than the threshold,
// reading as many bits as it takes to know.
func (t *jpxTagTree) below(br *jpxBits, x, y int, threshold int32) bool {
	low := int32(0)
	for l := len(t.levels) - 1; l >= 0; l-- {
		lv := &t.levels[l]
		i := (y>>uint(l))*lv.w + x>>uint(l)
		if low > lv.low[i] {
			lv.low[i] = low
		} else {
			low = lv.low[i]
		}
		for low < threshold && low < lv.value[i] {
			if br.bit() == 1 {
				lv.value[i] = low
			} else {
				low++
			}
			if br.eof {
				return false
			}
		}
		lv.low[i] = low
	}
	return t.levels[0].value[y*t.levels[0].w+x] < threshold
}

// --- packet headers ---

// jpxBits reads a packet header a bit at a time. A byte of all ones is
// followed by a byte with seven bits in it, so that no marker can turn
// up inside a header by accident.
type jpxBits struct {
	data []byte
	pos  int
	cur  byte
	left int
	eof  bool
}

func (b *jpxBits) bit() int {
	if b.left == 0 {
		if b.pos >= len(b.data) {
			b.eof = true
			return 0
		}
		prev := b.cur
		b.cur = b.data[b.pos]
		b.pos++
		b.left = 8
		if prev == 0xFF {
			b.left = 7
		}
	}
	b.left--
	return int(b.cur>>uint(b.left)) & 1
}

func (b *jpxBits) bits(n int) int {
	v := 0
	for ; n > 0; n-- {
		v = v<<1 | b.bit()
	}
	return v
}

// align ends a header: the rest of the byte is padding, and after a byte
// of all ones comes one more that is padding too.
func (b *jpxBits) align() {
	if b.cur == 0xFF && b.pos < len(b.data) {
		b.pos++
	}
	b.left, b.cur = 0, 0
}

// --- packets ---

// readPackets goes through a tile's packets in the order its
// progression gives them — or its progressions, where the stream
// divides the packets into stretches each with an order of its own.
//
// Every step is paid for from the decoder-wide work budget (spend), and
// the loops never walk layers no precinct can still read: a stretch of
// 65,535 layers over precincts that hold nothing costs its resolutions
// and components once, not once a layer.
func (d *jpxDecoder) readPackets(t *jpxTile) {
	maxRes := 0
	for _, tc := range t.comps {
		maxRes = max(maxRes, len(tc.res))
	}
	parts := t.parts
	if len(parts) == 0 {
		parts = []jpxTilePart{{
			data:    t.data,
			headers: t.headers,
			packed:  t.packed,
			poc:     t.params.poc,
		}}
	}
	for pi := range parts {
		part := &parts[pi]
		br := &jpxBits{data: part.data}
		t.hdr = br
		if part.packed {
			t.hdr = &jpxBits{data: part.headers}
		}
		stretches := part.poc
		if len(stretches) == 0 {
			stretches = []jpxProgression{{
				prog: t.params.prog, res1: maxRes, comp1: len(t.comps), layers: t.params.layers,
			}}
		}
		for _, s := range stretches {
			if !d.spend(1) || d.tileOutOfBytes(t, br) {
				if d.workOut {
					return
				}
				break
			}
			s.res1 = min(s.res1, maxRes)
			s.comp1 = min(s.comp1, len(t.comps))
			s.layers = min(s.layers, t.params.layers)
			if s.res0 < 0 || s.comp0 < 0 || s.res0 >= s.res1 || s.comp0 >= s.comp1 || s.layers <= 0 {
				continue
			}
			if !d.readStretch(t, br, s) {
				if d.workOut {
					return
				}
				break
			}
		}
	}
}

// tileOutOfBytes reports that neither the packet bodies nor the packet
// headers of a tile have a bit left to read.
func (d *jpxDecoder) tileOutOfBytes(t *jpxTile, br *jpxBits) bool {
	return (br.eof || (br.pos >= len(br.data) && br.left == 0)) &&
		(t.hdr.eof || (t.hdr.pos >= len(t.hdr.data) && t.hdr.left == 0))
}

// nextLayer returns the lowest layer from l on that some precinct of
// components [c0, c1) at resolutions [r0, r1) still reads within the
// stretch's layers, or -1 when none does. A precinct reads the packet of
// layer l only when l is the number of layers it has read so far, so the
// layers in between are no-ops and are skipped rather than walked.
func (d *jpxDecoder) nextLayer(t *jpxTile, s jpxProgression, r0, r1, l int) (int, bool) {
	next := -1
	for c := s.comp0; c < s.comp1; c++ {
		tc := t.comps[c]
		for r := r0; r < r1 && r < len(tc.res); r++ {
			pcs := tc.res[r].precincts
			if !d.spend(1 + len(pcs)) {
				return -1, false
			}
			for _, pr := range pcs {
				if pr.done >= l && pr.done < s.layers && (next < 0 || pr.done < next) {
					next = pr.done
				}
			}
		}
	}
	return next, true
}

// readStretch reads the packets of one stretch, and reports false when
// the tile's bytes or the work budget ran out.
func (d *jpxDecoder) readStretch(t *jpxTile, br *jpxBits, s jpxProgression) bool {
	// A packet is read once: a precinct's layers come in order, and a
	// stretch takes only the ones no earlier stretch took.
	packet := func(l, r, c, p int) bool {
		if !d.spend(1) || d.tileOutOfBytes(t, br) {
			return false
		}
		tc := t.comps[c]
		if r >= len(tc.res) || p >= len(tc.res[r].precincts) {
			return true
		}
		pr := tc.res[r].precincts[p]
		if l != pr.done {
			return true
		}
		pr.done++
		return d.readPacket(t, br, tc, r, p, l)
	}
	// inner reads, for one layer and one resolution, every component's
	// precincts in turn.
	inner := func(l, r int) bool {
		for c := s.comp0; c < s.comp1; c++ {
			if !d.spend(1) {
				return false
			}
			if r >= len(t.comps[c].res) {
				continue
			}
			for p := range t.comps[c].res[r].precincts {
				if !packet(l, r, c, p) {
					return false
				}
			}
		}
		return true
	}

	switch s.prog {
	case 0: // layer, resolution, component, position
		l, ok := d.nextLayer(t, s, s.res0, s.res1, 0)
		for ok && l >= 0 {
			for r := s.res0; r < s.res1; r++ {
				if !inner(l, r) {
					return false
				}
			}
			l, ok = d.nextLayer(t, s, s.res0, s.res1, l+1)
		}
		if !ok {
			return false
		}
	case 1: // resolution, layer, component, position
		for r := s.res0; r < s.res1; r++ {
			l, ok := d.nextLayer(t, s, r, r+1, 0)
			for ok && l >= 0 {
				if !inner(l, r) {
					return false
				}
				l, ok = d.nextLayer(t, s, r, r+1, l+1)
			}
			if !ok {
				return false
			}
		}
	default:
		// The three orders that go by position: every precinct has a
		// place on the reference grid, and the order is a sort on that
		// place with resolution and component taking their turn in it.
		type slot struct{ r, c, p, x, y int }
		var slots []slot
		for c := s.comp0; c < s.comp1; c++ {
			for r := s.res0; r < s.res1 && r < len(t.comps[c].res); r++ {
				pcs := t.comps[c].res[r].precincts
				if !d.spend(1 + len(pcs)) {
					return false
				}
				for p, pr := range pcs {
					if pr.done < s.layers {
						slots = append(slots, slot{r, c, p, pr.refX, pr.refY})
					}
				}
			}
		}
		key := func(e slot) [5]int {
			switch s.prog {
			case 2: // resolution, position, component
				return [5]int{e.r, e.y, e.x, e.c, e.p}
			case 3: // position, component, resolution
				return [5]int{e.y, e.x, e.c, e.r, e.p}
			}
			return [5]int{e.c, e.y, e.x, e.r, e.p} // component, position, resolution
		}
		sort.SliceStable(slots, func(i, j int) bool {
			a, b := key(slots[i]), key(slots[j])
			for k := range a {
				if a[k] != b[k] {
					return a[k] < b[k]
				}
			}
			return false
		})
		for _, e := range slots {
			// The layers below the precinct's count were read by earlier
			// stretches; its packets resume where they left off.
			for l := t.comps[e.c].res[e.r].precincts[e.p].done; l < s.layers; l++ {
				if !packet(l, e.r, e.c, e.p) {
					return false
				}
			}
		}
	}
	return true
}

// jpxContribution is what a packet's header promises one code-block:
// so many bytes for one of its segments.
type jpxContribution struct {
	blk    *jpxBlock
	seg    int
	length int
}

// readPacket reads one packet, header and body. It reports false when
// the tile's bytes have run out, which ends the tile: a stream cut short
// is decoded as far as it goes.
func (d *jpxDecoder) readPacket(t *jpxTile, body *jpxBits, tc *jpxTileComp, r, p, layer int) bool {
	// The header is read from where the stream keeps headers: ahead of
	// the packet's own bytes, or all together somewhere else.
	br := t.hdr
	if br.pos >= len(br.data) {
		return false
	}
	if t.params.sop && body.pos+6 <= len(body.data) &&
		binary.BigEndian.Uint16(body.data[body.pos:]) == jpxSOP {
		body.pos += 6
	}
	start := br.pos
	br.left, br.cur = 0, 0
	pr := tc.res[r].precincts[p]
	style := tc.cod.style

	var contrib []jpxContribution
	if br.bit() == 1 {
		for bi := range pr.bands {
			pb := &pr.bands[bi]
			for k := range pb.blocks {
				if !d.spend(1) {
					return false
				}
				blk := &pb.blocks[k]
				x, y := k%pb.cw, k/pb.cw
				var in bool
				if !blk.included {
					in = pb.incl.below(br, x, y, int32(layer+1))
				} else {
					in = br.bit() == 1
				}
				if br.eof {
					return false
				}
				if !in {
					continue
				}
				if !blk.included {
					// The first time a code-block appears, the header
					// says how many of its top bit-planes are all zero.
					zero := int32(1)
					for !pb.zero.below(br, x, y, zero) {
						if br.eof || zero > 64 {
							return false
						}
						zero++
					}
					blk.included = true
					blk.numbps = pb.band.numbps - int(zero-1)
					blk.lblock = 3
				}
				passes := jpxPassCount(br)
				for br.bit() == 1 {
					blk.lblock++
					if br.eof || blk.lblock > 32 {
						return false
					}
				}
				// The passes go into segments. Most code-blocks have one;
				// the styles that end the coder early have more.
				for passes > 0 {
					if !d.spend(1) {
						return false
					}
					if n := len(blk.segs); n == 0 || blk.segs[n-1].passes == blk.segs[n-1].max {
						blk.segs = append(blk.segs, jpxSeg{max: jpxSegLimit(style, blk.segs)})
					}
					si := len(blk.segs) - 1
					take := min(blk.segs[si].max-blk.segs[si].passes, passes)
					length := br.bits(blk.lblock + jpxFloorLog2(take))
					if br.eof {
						return false
					}
					blk.segs[si].passes += take
					contrib = append(contrib, jpxContribution{blk, si, length})
					passes -= take
				}
			}
		}
	}
	br.align()
	if t.params.eph && br.pos+2 <= len(br.data) &&
		binary.BigEndian.Uint16(br.data[br.pos:]) == jpxEPH {
		br.pos += 2
	}
	headEnd := br.pos
	for _, c := range contrib {
		end := body.pos + c.length
		if end > len(body.data) || end < body.pos {
			end = len(body.data)
		}
		seg := &c.blk.segs[c.seg]
		seg.data = append(seg.data, body.data[body.pos:end]...)
		body.pos = end
	}
	if d.onPacket != nil {
		d.onPacket(t.index, start, headEnd, body.pos)
	}
	return true
}

// jpxPassCount reads how many coding passes a code-block has in this
// packet: a code that is short for few and long for many.
func jpxPassCount(br *jpxBits) int {
	if br.bit() == 0 {
		return 1
	}
	if br.bit() == 0 {
		return 2
	}
	if n := br.bits(2); n != 3 {
		return 3 + n
	}
	if n := br.bits(5); n != 31 {
		return 6 + n
	}
	return 37 + br.bits(7)
}

// jpxSegLimit is how many passes the next segment of a code-block holds.
// Ordinarily all of them. Where every pass is terminated, one; where the
// lower bit-planes bypass the arithmetic coder, the first ten and then
// alternately the two raw passes and the one coded pass of each plane.
func jpxSegLimit(style int, segs []jpxSeg) int {
	switch {
	case style&0x04 != 0:
		return 1
	case style&0x01 != 0:
		if len(segs) == 0 {
			return 10
		}
		if prev := segs[len(segs)-1].max; prev == 1 || prev == 10 {
			return 2
		}
		return 1
	}
	return 1 << 30
}
