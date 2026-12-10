package gopdf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
)

// JPEG 2000 (ISO/IEC 15444-1), which a PDF carries under JPXDecode.
//
// The format is three things stacked. Outermost is a file of boxes that
// says what the colours mean; inside it a codestream of marker segments
// that says how the picture was cut up — into tiles, each tile's
// components into resolutions by a wavelet transform, each resolution's
// sub-bands into small code-blocks; and innermost the code-blocks
// themselves, each one a run of bit-planes coded by the same arithmetic
// coder JBIG2 uses. Between the last two sits the packet: one layer's
// worth of one precinct of one resolution of one component, with a
// header saying which code-blocks have something in it and how much.
//
// This file reads the boxes and the markers and the packets. The
// bit-planes are decoded in jpx_t1.go and the wavelet is undone in
// jpx_dwt.go.

var errJPX = errors.New("gopdf: malformed JPEG 2000 stream")

// errJPXTooLarge is a well-formed picture with more samples than a
// decoded stream may hold. It is kept apart from errJPX so that a caller
// who can make do with fewer pixels — a renderer, the scan converter —
// can ask for the picture at a lower resolution instead of losing it.
var errJPXTooLarge = errors.New("gopdf: JPEG 2000 picture has more samples than a decoded image may hold")

// jpxUnsupported names a feature of the standard that is met and not
// decoded, so a caller is told what stood in the way.
func jpxUnsupported(what string) error {
	return fmt.Errorf("gopdf: JPEG 2000 stream uses %s, which is not decoded", what)
}

type jpxCMapEntry struct {
	comp int  // CMP: codestream component index
	mtyp byte // MTYP: 0=direct, 1=palette mapping
	pcol int  // PCOL: palette column (when mtyp == 1)
}

type jpxCDefEntry struct {
	ch   int // Cn: logical channel index
	typ  int // Typ: 0=colour, 1=opacity, 2=premultiplied opacity, 65535=unspecified
	asoc int // Asoc: 0=whole image, 1..65534=associated colour channel, 65535=unassociated
}

type jpxLabEP struct {
	rl, ol uint32
	ra, oa uint32
	rb, ob uint32
	il     uint32
}

// jpxImage is a decoded picture: one plane of samples per component, all
// brought to the picture's own size, and what the file said the
// components mean.
type jpxImage struct {
	width, height int
	depth         []int
	signed        []bool
	planes        [][]int32

	// From the boxes around the codestream, when there are any.
	enumCS    int       // 16 sRGB, 17 greyscale, 18 sYCC, 12 CMYK; 0 unsaid
	labEP     *jpxLabEP // optional ISO/IEC 15444-2 §M.11.7.4.2 CIELab EP parameters
	icc       []byte    // embedded ICC profile from colr box (meth 2, 3 or 4)
	alpha     int       // the logical channel that is opacity, or -1
	palette   [][]int64
	palDepth  []int
	palSigned []bool
	cmap      []jpxCMapEntry
	cdef      []jpxCDefEntry
	// palMapped is cmap seen by output channel: the palette column each
	// channel takes, or -1 where it takes a component directly.
	palMapped []int
}

type jpxComp struct {
	depth  int
	signed bool
	dx, dy int
}

// jpxCoding is how one component of one tile was coded.
type jpxCoding struct {
	levels     int
	cbw, cbh   int // code-block size, as exponents
	style      int
	reversible bool
	atkIndex   int   // ISO/IEC 15444-2 ATK kernel index (0 = standard 9/7 or 5/3)
	ppx, ppy   []int // precinct size per resolution, as exponents
}

// ISO/IEC 15444-2 (JPEG 2000 Part 2) codestream extension structures.
type jpxATKStep struct {
	even   bool
	alpha  float64
	eps    int // reversible bit-shift exponent
	beta   int // reversible rounding offset
	coeffs []float64
}

type jpxATK struct {
	index      int
	reversible bool
	gain       float64
	steps      []jpxATKStep
}

type jpxMCTArray struct {
	index   int
	kind    int // 1=decorrelation matrix, 2=offset array
	vals    []float64
	intVals []int32
}

type jpxMCCStage struct {
	kind       int // ISO/IEC 15444-2 Table A.25: 0=dependency, 1=decorrelation
	inputs     []int
	outputs    []int
	reversible bool
	decorIdx   int
	offsetIdx  int
}

type jpxMCC struct {
	index  int
	stages []jpxMCCStage
}

// jpxQuant is the quantization of one component of one tile.
type jpxQuant struct {
	style int // 0 none, 1 derived from the first, 2 given for each
	guard int
	exp   []int
	mant  []int
}

// jpxParams is what a tile inherits from the main header and may
// replace in its own.
type jpxParams struct {
	prog, layers, mct int
	sop, eph          bool
	cod               []jpxCoding
	qcd               []jpxQuant
	roi               []int // per component, how far a region of interest is shifted up
	poc               []jpxProgression
	// ISO/IEC 15444-2 Part 2 extension tables.
	dfs       map[int][]byte
	atk       map[int]*jpxATK
	mctArrays map[int]*jpxMCTArray
	mcc       map[int]*jpxMCC
	mco       []int
}

// jpxProgression is one stretch of a tile's packets: an order, and the
// resolutions, components and layers it runs over. A tile ordinarily
// has one that covers everything; a stream may give several, each
// taking up where the ones before left off.
type jpxProgression struct {
	prog         int
	res0, res1   int
	comp0, comp1 int
	layers       int
}

func (p jpxParams) clone() jpxParams {
	out := p
	out.cod = append([]jpxCoding(nil), p.cod...)
	out.qcd = append([]jpxQuant(nil), p.qcd...)
	out.roi = append([]int(nil), p.roi...)
	out.poc = append([]jpxProgression(nil), p.poc...)
	if len(p.mco) > 0 {
		out.mco = append([]int(nil), p.mco...)
	}
	if p.dfs != nil {
		out.dfs = maps.Clone(p.dfs)
	}
	if p.atk != nil {
		out.atk = maps.Clone(p.atk)
	}
	if p.mctArrays != nil {
		out.mctArrays = maps.Clone(p.mctArrays)
	}
	if p.mcc != nil {
		out.mcc = maps.Clone(p.mcc)
	}
	return out
}

type jpxDecoder struct {
	xsiz, ysiz, xo, yo int
	xt, yt, xto, yto   int
	comps              []jpxComp
	main               jpxParams
	haveCOD, haveQCD   bool
	tilesX, tilesY     int
	tiles              map[int]*jpxTile
	budget             int // approximate bytes still allowed for precincts/blocks/tag-trees in the tile in hand
	// packetSteps is the decoder-wide work still allowed: resolutions,
	// sub-bands, precincts and code-blocks laid out, and progression
	// steps taken, across every tile. It is never refunded, and running
	// out is an error rather than a picture decoded part of the way.
	packetSteps int
	// sampleSteps is the further work allowed for decoding samples —
	// code-block passes, wavelet and component transforms — which grows
	// with the picture rather than with its bytes. That work draws on it
	// first and on packetSteps after; laying structure out never does.
	sampleSteps int
	workOut     bool // the work budget ran out; decoding fails with errJPXBudget
	// reducible lets parse accept a picture larger than jpxSampleLimit,
	// to be decoded at a lower resolution chosen after the headers are
	// read: the highest at which it has no more than pixelCap pixels (and
	// stays within jpxSampleLimit). reduce is the number of resolution
	// levels dropped.
	reducible bool
	pixelCap  int64
	reduce    int
	// ppm holds packet headers the main header carries on behalf of the
	// tile-parts, one length-prefixed run for each in the order they come.
	ppm     map[int][]byte
	ppmData []byte
	// onPacket, where set, is told where each packet's header and body
	// lay in its tile's bytes. Only tests set it.
	onPacket func(tile, head, body, end int)
}

// The limits a stream is held to. Everything it declares is a number
// somebody else chose, and each of these is something that would
// otherwise be allocated or looped over on its say-so.
//
// The cap on samples is the cap every other stream in a document is
// decoded under: a picture stored as plain samples could not be larger
// than this either.
const (
	jpxMaxDim       = 1 << 16
	jpxMaxSamples   = maxDecodedStream
	jpxMaxComps     = 32
	jpxMaxPOC       = 256       // progression changes one header may declare
	jpxMaxPartBytes = 128 << 20 // floor of the per-tile byte cap for precincts, code-blocks, and tag-trees
	// jpxMaxTileBytes is the ceiling the per-tile cap grows to for a tile
	// of many samples laid out in small precincts and code-blocks.
	jpxMaxTileBytes = 512 << 20
	// jpxTileBytesPerSample is what a tile of small precincts and
	// code-blocks legitimately needs per sample.
	jpxTileBytesPerSample = 32
	// jpxMaxPacketSteps is the floor of the decoder-wide work budget;
	// jpxWorkPerByte more is allowed for every byte of codestream, since
	// every packet a stream really holds costs at least a bit of it. One
	// unit is one progression step, or jpxWorkBytes bytes of structure
	// laid out.
	jpxMaxPacketSteps = 4_000_000
	jpxWorkPerByte    = 16
	// jpxWorkPerSample more is allowed for decoding samples, for every
	// sample the picture declares (and jpxMaxSamples caps): code-block passes,
	// wavelet and component transforms grow with the picture, not with
	// its bytes, and a well-compressed picture of many samples needs up
	// to about one unit a sample (a 7.2 MP lossless scan of 140 KB, 0.8;
	// 4x4 code-blocks, 0.9).
	jpxWorkPerSample = 2
	jpxWorkBytes     = 16
	jpxMaxATKSteps   = 16
	jpxMaxMCCStages  = 32
	jpxMaxMCOStages  = 16
)

// errJPXBudget is what a stream gets that asks for more structure or more
// work than its own size (or, for sample decoding, its declared samples)
// could justify. It is an error and not a picture decoded as far as the
// budget went, which would be a picture missing parts with nothing to say
// so. It wraps errJPX: such a stream is malformed as far as this decoder
// is concerned.
var errJPXBudget = fmt.Errorf("%w: it declares more tiles, resolutions or "+
	"packets than its size can account for", errJPX)

// jpxWorkBudget is the decoder-wide work budget for a codestream of n
// bytes; parse allows sample decoding jpxWorkPerSample more for each
// sample its SIZ declares.
func jpxWorkBudget(n int) int {
	return jpxMaxPacketSteps + jpxWorkPerByte*n
}

// spendSamples charges n units of sample-decoding work, from
// sampleSteps and then packetSteps, and reports whether there was
// enough.
func (d *jpxDecoder) spendSamples(n int64) bool {
	if n <= int64(d.sampleSteps) {
		d.sampleSteps -= int(n)
		return true
	}
	n -= int64(d.sampleSteps)
	d.sampleSteps = 0
	if n > int64(d.packetSteps) {
		d.workOut = true
		return false
	}
	return d.spend(int(n))
}

// spend charges n units of decoder-wide work and reports whether there
// was enough.
func (d *jpxDecoder) spend(n int) bool {
	if d.packetSteps -= n; d.packetSteps < 0 {
		d.workOut = true
		return false
	}
	return true
}

// decodeJPX decodes a JPEG 2000 picture, bare or wrapped in its file
// format.
func decodeJPX(data []byte) (*jpxImage, error) {
	return decodeJPXCapped(data, 0, false)
}

// decodeJPXReduced decodes a JPEG 2000 picture at the highest resolution
// at which it has no more than maxPixels pixels and its samples stay
// within the cap every decoded stream is held to, dropping as few of the
// wavelet's resolution levels as that takes. Each level dropped halves
// the width and the height. A picture that fits is decoded whole, exactly as
// decodeJPX would; one that would not fit even at the lowest resolution
// its levels allow reports errJPXTooLarge.
//
// The levels dropped are never decoded: their code-blocks are read past
// and their coefficients are never allocated, so the memory a picture
// costs is that of the picture returned, not the one stored.
func decodeJPXReduced(data []byte, maxPixels int64) (*jpxImage, error) {
	return decodeJPXCapped(data, maxPixels, true)
}

// jpxSampleLimit is the most samples a picture may decode to: the cap
// every decoded stream is held to. It is a variable only so that tests
// can exercise a picture over it without one of sixty-four megabytes.
var jpxSampleLimit int64 = jpxMaxSamples

func decodeJPXCapped(data []byte, maxPixels int64, reducible bool) (*jpxImage, error) {
	img := &jpxImage{alpha: -1}
	cs, err := jpxCodestream(data, img)
	if err != nil {
		return nil, err
	}
	d := &jpxDecoder{
		tiles:       map[int]*jpxTile{},
		budget:      jpxMaxPartBytes,
		packetSteps: jpxWorkBudget(len(cs)),
		pixelCap:    maxPixels,
		reducible:   reducible,
	}
	if err := d.parse(cs); err != nil {
		return nil, err
	}
	if reducible {
		if err := d.chooseReduce(); err != nil {
			return nil, err
		}
	}
	return d.decode(img)
}

// chooseReduce picks the fewest resolution levels to drop for the
// picture to fit within the cap. No more can be dropped than the
// shallowest tile-component has: below its lowest resolution there is
// nothing left of it.
func (d *jpxDecoder) chooseReduce() error {
	most := d.main.minLevels()
	for _, t := range d.tiles {
		most = min(most, t.params.minLevels())
	}
	limit := jpxSampleLimit / int64(len(d.comps))
	if d.pixelCap > 0 && d.pixelCap < limit {
		limit = d.pixelCap
	}
	for r := 0; r <= most; r++ {
		w := int64(jpxCeilPow2(d.xsiz, uint(r)) - jpxCeilPow2(d.xo, uint(r)))
		h := int64(jpxCeilPow2(d.ysiz, uint(r)) - jpxCeilPow2(d.yo, uint(r)))
		if w > 0 && h > 0 && w*h <= limit {
			d.reduce = r
			return nil
		}
	}
	return errJPXTooLarge
}

// minLevels is the fewest decomposition levels any component is coded
// with.
func (p *jpxParams) minLevels() int {
	m := 32
	for _, c := range p.cod {
		m = min(m, c.levels)
	}
	return m
}

// --- the file of boxes ---

// jpxCodestream finds the codestream, reading what the boxes around it
// say about colour on the way.
func jpxCodestream(data []byte, img *jpxImage) ([]byte, error) {
	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0x4F {
		return data, nil
	}
	if len(data) < 12 || string(data[4:8]) != "jP  " {
		// Neither shape. A stream with something ahead of its start
		// marker is still read from that marker on.
		if i := bytes.Index(data, []byte{0xFF, 0x4F, 0xFF, 0x51}); i >= 0 {
			return data[i:], nil
		}
		return nil, errJPX
	}
	var cs []byte
	err := jpxBoxes(data, func(kind string, body []byte) error {
		switch kind {
		case "jp2h", "jpch", "jplh":
			return jpxBoxes(body, func(kind string, b []byte) error {
				if kind == "cgrp" {
					return jpxBoxes(b, func(ckind string, cb []byte) error {
						jpxHeaderBox(ckind, cb, img)
						return nil
					})
				}
				jpxHeaderBox(kind, b, img)
				return nil
			})
		case "jp2c":
			if cs == nil {
				cs = body
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cs == nil {
		return nil, errJPX
	}
	return cs, nil
}

// jpxBoxes walks a sequence of boxes.
func jpxBoxes(data []byte, visit func(kind string, body []byte) error) error {
	for pos := 0; pos <= len(data) && 8 <= len(data)-pos; {
		rawSize := binary.BigEndian.Uint32(data[pos:])
		kind := string(data[pos+4 : pos+8])
		head := 8
		var size int
		switch rawSize {
		case 0:
			size = len(data) - pos // the last box runs to the end
		case 1:
			if 16 > len(data)-pos {
				return errJPX
			}
			long := binary.BigEndian.Uint64(data[pos+8:])
			if long < 16 || long > uint64(len(data)-pos) {
				return errJPX
			}
			size, head = int(long), 16
		default:
			if rawSize < 8 || uint64(rawSize) > uint64(len(data)-pos) {
				return errJPX
			}
			size = int(rawSize)
		}
		if size < head || size > len(data)-pos {
			return errJPX
		}
		if err := visit(kind, data[pos+head:pos+size]); err != nil {
			return err
		}
		pos += size
	}
	return nil
}

// jpxHeaderBox reads one box of the header: the colour space, a palette
// and how it is mapped, which channel is opacity.
func jpxHeaderBox(kind string, b []byte, img *jpxImage) {
	switch kind {
	case "colr":
		// First colour specification wins: meth 1 is enumerated CS,
		// meth 2/3/4 carry an embedded ICC profile (ISO/IEC 15444-1 §I.5.3.3
		// and ISO/IEC 15444-2 §M.11.7.2).
		if len(b) >= 7 && b[0] == 1 && img.enumCS == 0 && len(img.icc) == 0 {
			img.enumCS = int(binary.BigEndian.Uint32(b[3:]))
			// ISO/IEC 15444-2 §M.11.7.4.2: optional CIELab EP parameters (7 uint32 fields).
			if img.enumCS == 14 && len(b) >= 35 {
				ep := &jpxLabEP{
					rl: binary.BigEndian.Uint32(b[7:11]),
					ol: binary.BigEndian.Uint32(b[11:15]),
					ra: binary.BigEndian.Uint32(b[15:19]),
					oa: binary.BigEndian.Uint32(b[19:23]),
					rb: binary.BigEndian.Uint32(b[23:27]),
					ob: binary.BigEndian.Uint32(b[27:31]),
					il: binary.BigEndian.Uint32(b[31:35]),
				}
				if ep.rl > 0 && ep.ra > 0 && ep.rb > 0 {
					img.labEP = ep
				}
			}
		} else if len(b) > 3 && (b[0] == 2 || b[0] == 3 || b[0] == 4) && img.enumCS == 0 && len(img.icc) == 0 {
			img.icc = append([]byte(nil), b[3:]...)
		}
	case "pclr":
		if len(b) < 3 {
			return
		}
		entries, cols := int(binary.BigEndian.Uint16(b)), int(b[2])
		if entries == 0 || entries > 1024 || cols == 0 || len(b) < 3+cols {
			return
		}
		depths := make([]int, cols)
		signed := make([]bool, cols)
		for i := range depths {
			signed[i] = b[3+i]&0x80 != 0
			depths[i] = int(b[3+i]&0x7F) + 1
			// ISO/IEC 15444-1 §I.5.3.4: palette bit depth must be in [1, 38].
			if depths[i] < 1 || depths[i] > 38 {
				return
			}
		}
		pos := 3 + cols
		pal := make([][]int64, cols)
		for i := range pal {
			pal[i] = make([]int64, entries)
		}
		for e := 0; e < entries; e++ {
			for c := 0; c < cols; c++ {
				n := (depths[c] + 7) / 8
				if pos+n > len(b) {
					return
				}
				var uv uint64
				for k := 0; k < n; k++ {
					uv = uv<<8 | uint64(b[pos+k])
				}
				var v int64
				if signed[c] {
					shift := uint(64 - depths[c])
					v = int64(uv<<shift) >> shift
				} else {
					mask := (uint64(1) << uint(depths[c])) - 1
					v = int64(uv & mask)
				}
				pal[c][e] = v
				pos += n
			}
		}
		img.palette, img.palDepth, img.palSigned = pal, depths, signed
	case "cmap":
		img.cmap, img.palMapped = img.cmap[:0], img.palMapped[:0]
		for pos := 0; pos+4 <= len(b); pos += 4 {
			e := jpxCMapEntry{
				comp: int(binary.BigEndian.Uint16(b[pos:])),
				mtyp: b[pos+2],
				pcol: int(b[pos+3]),
			}
			img.cmap = append(img.cmap, e)
			col := -1
			if e.mtyp == 1 {
				col = e.pcol
			}
			img.palMapped = append(img.palMapped, col)
		}
	case "cdef":
		if len(b) < 2 {
			return
		}
		n := int(binary.BigEndian.Uint16(b))
		img.cdef = img.cdef[:0]
		img.alpha = -1
		for i := 0; i < n && 2+6*i+6 <= len(b); i++ {
			e := b[2+6*i:]
			ch := int(binary.BigEndian.Uint16(e))
			typ := int(binary.BigEndian.Uint16(e[2:]))
			asoc := int(binary.BigEndian.Uint16(e[4:]))
			img.cdef = append(img.cdef, jpxCDefEntry{ch: ch, typ: typ, asoc: asoc})
			if (typ == 1 || typ == 2) && img.alpha < 0 {
				img.alpha = ch
			}
		}
	}
}

// --- the codestream's markers ---

const (
	jpxSOC       = 0xFF4F
	jpxMarkerCAP = 0xFF50 // ISO/IEC 15444-2 / Part 15 extended capabilities
	jpxSIZ       = 0xFF51
	jpxCOD       = 0xFF52
	jpxCOC       = 0xFF53
	jpxQCD       = 0xFF5C
	jpxQCC       = 0xFF5D
	jpxRGN       = 0xFF5E
	jpxPOC       = 0xFF5F
	jpxPPM       = 0xFF60
	jpxPPT       = 0xFF61
	jpxMarkerDFS = 0xFF72 // ISO/IEC 15444-2 downsampling factor styles
	jpxMarkerMCT = 0xFF74 // ISO/IEC 15444-2 multiple component transformation array
	jpxMarkerMCC = 0xFF75 // ISO/IEC 15444-2 multiple component collection
	jpxMarkerMCO = 0xFF77 // ISO/IEC 15444-2 multiple component transform ordering
	jpxMarkerATK = 0xFF79 // ISO/IEC 15444-2 arbitrary transformation kernel
	jpxSOT       = 0xFF90
	jpxSOP       = 0xFF91
	jpxEPH       = 0xFF92
	jpxSOD       = 0xFF93
	jpxEOC       = 0xFFD9
)

// parse reads the main header and gathers each tile's parts.
func (d *jpxDecoder) parse(cs []byte) error {
	if len(cs) < 4 || binary.BigEndian.Uint16(cs) != jpxSOC {
		return errJPX
	}
	pos := 2
	// The main header: every segment up to the first tile-part.
	var segs []jpxSegment
	for {
		marker, body, next, err := jpxNextSegment(cs, pos)
		if err != nil {
			return err
		}
		if marker == jpxSOT {
			break
		}
		if marker == jpxSOD || marker == jpxEOC {
			return errJPX
		}
		segs = append(segs, jpxSegment{marker, body})
		pos = next
	}
	if len(segs) == 0 || segs[0].marker != jpxSIZ {
		return errJPX
	}
	if err := d.readSIZ(segs[0].body); err != nil {
		return err
	}
	// The work that decoding samples takes is allowed for in proportion
	// to the samples there are; readSIZ has held them to jpxSampleLimit.
	// Layout is not: what a stream lays out is still paid for by bytes.
	// A picture that may be decoded at reduced resolution is not held to
	// that limit, but only the resolutions kept are decoded, and those
	// are, so it is allowed no more than a picture at the limit.
	var samples int64
	for _, c := range d.comps {
		w := jpxCeilDiv(d.xsiz, c.dx) - jpxCeilDiv(d.xo, c.dx)
		h := jpxCeilDiv(d.ysiz, c.dy) - jpxCeilDiv(d.yo, c.dy)
		samples += int64(max(w, 0)) * int64(max(h, 0))
	}
	d.sampleSteps = jpxWorkPerSample * int(min64(samples, jpxSampleLimit))
	if _, err := d.applyHeaderPart(&d.main, segs[1:], true, true); err != nil {
		return err
	}
	if !d.haveCOD || !d.haveQCD {
		return errJPX
	}
	d.ppmData = jpxJoinPacked(d.ppm)

	// The tile-parts.
	for pos+12 <= len(cs) {
		if binary.BigEndian.Uint16(cs[pos:]) != jpxSOT {
			break // the end of the codestream, or something after it
		}
		if binary.BigEndian.Uint16(cs[pos+2:]) != 10 {
			return errJPX
		}
		index := int(binary.BigEndian.Uint16(cs[pos+4:]))
		rawLen := binary.BigEndian.Uint32(cs[pos+6:])
		var end int
		if rawLen == 0 {
			// The last tile-part may leave its length unsaid and run to
			// the end of the codestream.
			end = len(cs)
			if end >= 2 && binary.BigEndian.Uint16(cs[end-2:]) == jpxEOC {
				end -= 2
			}
		} else if uint64(rawLen) > uint64(len(cs)-pos) {
			// A part that claims more than there is: take what there is.
			end = len(cs)
		} else {
			end = pos + int(rawLen)
		}
		if index >= d.tilesX*d.tilesY || end < pos+14 {
			return errJPX
		}
		t := d.tiles[index]
		first := t == nil
		if first {
			// A tile shares the main header's tables until a tile-part
			// header of its own changes them: a copy for each of tens of
			// thousands of tiles would be gigabytes from a stream of a
			// megabyte.
			t = &jpxTile{index: index, params: d.main}
			d.tiles[index] = t
		}
		p := pos + 12
		var tsegs []jpxSegment
		for {
			marker, body, next, err := jpxNextSegment(cs[:end], p)
			if err != nil {
				return err
			}
			if marker == jpxSOD {
				p += 2
				break
			}
			if marker == jpxSOT || marker == jpxEOC {
				return errJPX
			}
			tsegs = append(tsegs, jpxSegment{marker, body})
			p = next
		}
		if len(tsegs) > 0 && !t.ownParams {
			t.params, t.ownParams = t.params.clone(), true
		}
		tpPOC, err := d.applyHeaderPart(&t.params, tsegs, false, first)
		if err != nil {
			return err
		}
		// Packet headers kept apart from their packets: in this
		// tile-part's own header, or in the main header on its behalf.
		ppt := map[int][]byte{}
		for _, s := range tsegs {
			if s.marker == jpxPPT && len(s.body) >= 1 {
				ppt[int(s.body[0])] = s.body[1:]
			}
		}
		var partHeaders []byte
		partPacked := false
		if len(ppt) > 0 {
			partPacked = true
			partHeaders = jpxJoinPacked(ppt)
			t.packed = true
			t.headers = append(t.headers, partHeaders...)
		} else if d.ppm != nil {
			if len(d.ppmData) < 4 {
				return errJPX
			}
			rawN := binary.BigEndian.Uint32(d.ppmData)
			if uint64(rawN) > uint64(len(d.ppmData)-4) {
				return errJPX
			}
			n := int(rawN)
			partPacked = true
			partHeaders = append([]byte(nil), d.ppmData[4:4+n]...)
			t.packed = true
			t.headers = append(t.headers, partHeaders...)
			d.ppmData = d.ppmData[4+n:]
		}
		partData := cs[p:end]
		t.data = append(t.data, partData...)
		if first {
			t.parts = append(t.parts, jpxTilePart{
				data:    append([]byte(nil), partData...),
				headers: partHeaders,
				packed:  partPacked,
				poc:     t.params.poc[:len(t.params.poc):len(t.params.poc)],
			})
		} else if len(tpPOC) > 0 {
			// ISO/IEC 15444-1 §A.6.6: a POC marker in a subsequent tile-part
			// starts a new progression scope at the first packet of this part.
			t.parts = append(t.parts, jpxTilePart{
				data:    append([]byte(nil), partData...),
				headers: partHeaders,
				packed:  partPacked,
				poc:     tpPOC,
			})
		} else {
			last := &t.parts[len(t.parts)-1]
			last.data = append(last.data, partData...)
			if partPacked {
				last.packed = true
				last.headers = append(last.headers, partHeaders...)
			}
		}
		pos = end
	}
	if len(d.tiles) == 0 {
		return errJPX
	}
	return nil
}

type jpxSegment struct {
	marker int
	body   []byte
}

// jpxJoinPacked puts numbered pieces of packed packet headers back in
// order and end to end.
func jpxJoinPacked(parts map[int][]byte) []byte {
	if len(parts) == 0 {
		return nil
	}
	var out []byte
	for i := 0; i < 256; i++ {
		out = append(out, parts[i]...)
	}
	return out
}

// jpxNextSegment reads the marker at pos and, where it has one, its
// segment. Start-of-data and the like carry none.
func jpxNextSegment(cs []byte, pos int) (marker int, body []byte, next int, err error) {
	if pos+2 > len(cs) {
		return 0, nil, 0, errJPX
	}
	marker = int(binary.BigEndian.Uint16(cs[pos:]))
	if marker < 0xFF00 {
		return 0, nil, 0, errJPX
	}
	switch {
	case marker == jpxSOD, marker == jpxEOC, marker == jpxSOC, marker == jpxEPH,
		marker >= 0xFF30 && marker <= 0xFF3F:
		return marker, nil, pos + 2, nil
	}
	if pos+4 > len(cs) {
		return 0, nil, 0, errJPX
	}
	n := int(binary.BigEndian.Uint16(cs[pos+2:]))
	if n < 2 || pos+2+n > len(cs) {
		return 0, nil, 0, errJPX
	}
	return marker, cs[pos+4 : pos+2+n], pos + 2 + n, nil
}

// readSIZ reads the picture's size, its tiling and its components.
func (d *jpxDecoder) readSIZ(b []byte) error {
	if len(b) < 36 {
		return errJPX
	}
	u := func(i int) int64 { return int64(binary.BigEndian.Uint32(b[i:])) }
	xsiz, ysiz, xo, yo := u(2), u(6), u(10), u(14)
	xt, yt, xto, yto := u(18), u(22), u(26), u(30)
	if xsiz > math.MaxInt32 || ysiz > math.MaxInt32 || xo > math.MaxInt32 || yo > math.MaxInt32 ||
		xt > math.MaxInt32 || yt > math.MaxInt32 || xto > math.MaxInt32 || yto > math.MaxInt32 {
		return errJPX
	}
	n := int(binary.BigEndian.Uint16(b[34:]))
	if n < 1 || n > jpxMaxComps || len(b) < 36+3*n {
		return errJPX
	}
	w, h := xsiz-xo, ysiz-yo
	if w <= 0 || h <= 0 || w > jpxMaxDim || h > jpxMaxDim {
		return errJPX
	}
	if !d.reducible && w*h > jpxSampleLimit/int64(n) {
		return errJPXTooLarge
	}
	if xt <= 0 || yt <= 0 || xto > xo || yto > yo ||
		xto+xt <= xo || yto+yt <= yo {
		return errJPX
	}
	for i := 0; i < n; i++ {
		c := jpxComp{
			depth:  int(b[36+3*i]&0x7F) + 1,
			signed: b[36+3*i]&0x80 != 0,
			dx:     int(b[37+3*i]),
			dy:     int(b[38+3*i]),
		}
		if c.depth > 24 || c.dx < 1 || c.dy < 1 {
			return errJPX
		}
		d.comps = append(d.comps, c)
	}
	tx := (xsiz - xto + xt - 1) / xt
	ty := (ysiz - yto + yt - 1) / yt
	if tx <= 0 || ty <= 0 || tx > 65535 || ty > 65535 || tx*ty > 65535 {
		return errJPX
	}
	d.xsiz, d.ysiz, d.xo, d.yo = int(xsiz), int(ysiz), int(xo), int(yo)
	d.xt, d.yt, d.xto, d.yto = int(xt), int(yt), int(xto), int(yto)
	d.tilesX, d.tilesY = int(tx), int(ty)
	d.main.cod = make([]jpxCoding, n)
	d.main.qcd = make([]jpxQuant, n)
	d.main.roi = make([]int, n)
	return nil
}

// applyHeader takes a header's segments into a set of parameters.
func (d *jpxDecoder) applyHeader(p *jpxParams, segs []jpxSegment, main bool) error {
	_, err := d.applyHeaderPart(p, segs, main, true)
	return err
}

// applyHeaderPart takes a header's segments into a set of parameters. The
// segment for all components is applied before the ones for single
// components, whichever came first, since that is what they mean.
// It returns any POC entries parsed directly from this header.
func (d *jpxDecoder) applyHeaderPart(p *jpxParams, segs []jpxSegment, main, first bool) ([]jpxProgression, error) {
	var poc []jpxProgression
	for _, s := range segs {
		switch s.marker {
		case jpxCOD:
			if err := d.readCOD(p, s.body); err != nil {
				return nil, err
			}
			if main {
				d.haveCOD = true
			}
		case jpxQCD:
			q, err := jpxReadQuant(s.body)
			if err != nil {
				return nil, err
			}
			for i := range p.qcd {
				p.qcd[i] = q
			}
			if main {
				d.haveQCD = true
			}
		case jpxPOC:
			more, err := d.readPOC(s.body)
			if err != nil {
				return nil, err
			}
			if len(poc)+len(more) > jpxMaxPOC {
				return nil, errJPX
			}
			poc = append(poc, more...)
		case jpxPPM:
			if !main || len(s.body) < 1 {
				return nil, errJPX
			}
			if d.ppm == nil {
				d.ppm = map[int][]byte{}
			}
			d.ppm[int(s.body[0])] = s.body[1:]
		case jpxRGN:
			// A region of interest is coded by shifting its coefficients
			// up past every other; the segment says by how many planes.
			c, rest, ok := d.compIndex(s.body)
			if !ok || len(rest) < 2 || rest[0] != 0 || rest[1] > 37 {
				return nil, errJPX
			}
			p.roi[c] = int(rest[1])
		case jpxMarkerCAP:
			// ISO/IEC 15444-2 extended capability flags (accepted cleanly).
		case jpxMarkerDFS:
			jpxReadDFS(p, s.body)
		case jpxMarkerATK:
			if err := jpxReadATK(p, s.body); err != nil {
				return nil, err
			}
		case jpxMarkerMCT:
			jpxReadMCT(p, s.body)
		case jpxMarkerMCC:
			if err := jpxReadMCC(p, s.body); err != nil {
				return nil, err
			}
		case jpxMarkerMCO:
			if err := jpxReadMCO(p, s.body); err != nil {
				return nil, err
			}
		}
	}
	if poc != nil {
		if main || first {
			p.poc = poc
		} else {
			p.poc = append(p.poc, poc...)
		}
	}
	for _, s := range segs {
		switch s.marker {
		case jpxCOC:
			c, rest, ok := d.compIndex(s.body)
			if !ok || len(rest) < 1 {
				return nil, errJPX
			}
			cod, err := jpxReadCoding(rest[1:], rest[0]&1 != 0)
			if err != nil {
				return nil, err
			}
			p.cod[c] = cod
		case jpxQCC:
			c, rest, ok := d.compIndex(s.body)
			if !ok {
				return nil, errJPX
			}
			q, err := jpxReadQuant(rest)
			if err != nil {
				return nil, err
			}
			p.qcd[c] = q
		}
	}
	return poc, nil
}

// compIndex reads the component a segment is for: one byte where there
// are few components, two where there are many.
func (d *jpxDecoder) compIndex(b []byte) (int, []byte, bool) {
	c, n := 0, 1
	if len(d.comps) > 256 {
		n = 2
	}
	if len(b) < n {
		return 0, nil, false
	}
	for i := 0; i < n; i++ {
		c = c<<8 | int(b[i])
	}
	if c >= len(d.comps) {
		return 0, nil, false
	}
	return c, b[n:], true
}

// readPOC reads the stretches a stream divides its packets into.
func (d *jpxDecoder) readPOC(b []byte) ([]jpxProgression, error) {
	wide := 1
	if len(d.comps) > 256 {
		wide = 2
	}
	size := 5 + 2*wide
	if len(b) == 0 || len(b)%size != 0 || len(b)/size > jpxMaxPOC {
		return nil, errJPX
	}
	comp := func(b []byte) int {
		if wide == 2 {
			return int(binary.BigEndian.Uint16(b))
		}
		return int(b[0])
	}
	var out []jpxProgression
	for ; len(b) >= size; b = b[size:] {
		e := jpxProgression{
			res0:   int(b[0]),
			comp0:  comp(b[1:]),
			layers: int(binary.BigEndian.Uint16(b[1+wide:])),
			res1:   int(b[3+wide]),
			comp1:  comp(b[4+wide:]),
			prog:   int(b[4+2*wide]),
		}
		if e.comp1 == 0 {
			e.comp1 = 256 // one byte cannot say 256, so nought does
		}
		if e.prog > 4 {
			return nil, errJPX
		}
		out = append(out, e)
	}
	return out, nil
}

func (d *jpxDecoder) readCOD(p *jpxParams, b []byte) error {
	if len(b) < 10 {
		return errJPX
	}
	scod := b[0]
	p.sop, p.eph = scod&2 != 0, scod&4 != 0
	p.prog = int(b[1])
	p.layers = int(binary.BigEndian.Uint16(b[2:]))
	p.mct = int(b[4])
	if p.prog > 4 || p.layers < 1 {
		return errJPX
	}
	cod, err := jpxReadCoding(b[5:], scod&1 != 0)
	if err != nil {
		return err
	}
	for i := range p.cod {
		p.cod[i] = cod
	}
	return nil
}

// jpxReadCoding reads the part a COD and a COC have in common.
func jpxReadCoding(b []byte, precincts bool) (jpxCoding, error) {
	var c jpxCoding
	if len(b) < 5 {
		return c, errJPX
	}
	c.levels = int(b[0])
	c.cbw, c.cbh = int(b[1]&0xF)+2, int(b[2]&0xF)+2
	c.style = int(b[3])
	c.reversible = b[4] == 1
	if b[4] >= 2 {
		c.atkIndex = int(b[4])
	}
	if c.levels > 32 || c.cbw > 10 || c.cbh > 10 || c.cbw+c.cbh > 12 {
		return c, errJPX
	}
	c.ppx = make([]int, c.levels+1)
	c.ppy = make([]int, c.levels+1)
	for r := range c.ppx {
		c.ppx[r], c.ppy[r] = 15, 15
		if precincts {
			if len(b) < 6+r {
				return c, errJPX
			}
			c.ppx[r], c.ppy[r] = int(b[5+r]&0xF), int(b[5+r]>>4)
			// Above the lowest resolution a precinct is halved to find
			// its part of each sub-band, so it cannot be one sample.
			if r > 0 && (c.ppx[r] == 0 || c.ppy[r] == 0) {
				return c, errJPX
			}
		}
	}
	return c, nil
}

func jpxReadQuant(b []byte) (jpxQuant, error) {
	var q jpxQuant
	if len(b) < 1 {
		return q, errJPX
	}
	q.style, q.guard = int(b[0]&0x1F), int(b[0]>>5)
	b = b[1:]
	switch q.style {
	case 0:
		for _, v := range b {
			q.exp = append(q.exp, int(v>>3))
			q.mant = append(q.mant, 0)
		}
	case 1, 2:
		for i := 0; i+2 <= len(b); i += 2 {
			v := int(binary.BigEndian.Uint16(b[i:]))
			q.exp = append(q.exp, v>>11)
			q.mant = append(q.mant, v&0x7FF)
		}
	default:
		return q, errJPX
	}
	if len(q.exp) == 0 {
		return q, errJPX
	}
	return q, nil
}

// --- arithmetic on the reference grid ---

func jpxCeilDiv(a, b int) int { return (a + b - 1) / b }

// jpxCeilPow2 and jpxFloorPow2 divide by a power of two, rounding up and
// down, for numerators of either sign.
func jpxCeilPow2(a int, n uint) int  { return (a + (1 << n) - 1) >> n }
func jpxFloorPow2(a int, n uint) int { return a >> n }

func jpxFloorLog2(n int) int {
	l := 0
	for n > 1 {
		n >>= 1
		l++
	}
	return l
}

// --- ISO/IEC 15444-2 (JPEG 2000 Part 2) Marker Segment Parsers ---

// jpxReadDFS parses a Part 2 DFS (Downsampling Factor Styles, 0xFF72) segment.
func jpxReadDFS(p *jpxParams, b []byte) {
	if len(b) < 3 {
		return
	}
	idx := int(binary.BigEndian.Uint16(b[0:2]))
	ids := int(b[2])
	if ids <= 0 || ids > 32 {
		return
	}
	// Each decomposition level uses 2 bits in packed bytes (4 levels per byte).
	need := (ids + 3) / 4
	if len(b) < 3+need {
		return
	}
	styles := make([]byte, ids)
	for i := 0; i < ids; i++ {
		styles[i] = (b[3+i/4] >> uint(6-2*(i%4))) & 0x03
	}
	if p.dfs == nil {
		p.dfs = make(map[int][]byte)
	}
	p.dfs[idx] = styles
}

// jpxReadATK parses a Part 2 ATK (Arbitrary Transformation Kernel, 0xFF79) segment.
func jpxReadATK(p *jpxParams, b []byte) error {
	if len(b) < 3 {
		return errJPX
	}
	satk := binary.BigEndian.Uint16(b[0:2])
	idx := int(satk & 0xFF)
	coeffType := int((satk >> 8) & 0x07) // 0=int8, 1=int16, 2=float32, 3=float64
	wt := (satk >> 12) & 1               // 0=irreversible, 1=reversible
	off := 2
	readVal := func() (float64, bool) {
		switch coeffType {
		case 0:
			if off+1 > len(b) {
				return 0, false
			}
			v := float64(int8(b[off]))
			off++
			return v, true
		case 1:
			if off+2 > len(b) {
				return 0, false
			}
			v := float64(int16(binary.BigEndian.Uint16(b[off:])))
			off += 2
			return v, true
		case 2:
			if off+4 > len(b) {
				return 0, false
			}
			v := float64(math.Float32frombits(binary.BigEndian.Uint32(b[off:])))
			off += 4
			return v, true
		case 3:
			if off+8 > len(b) {
				return 0, false
			}
			v := math.Float64frombits(binary.BigEndian.Uint64(b[off:]))
			off += 8
			return v, true
		}
		return 0, false
	}
	atk := &jpxATK{index: idx, reversible: wt == 1, gain: 1}
	if wt == 0 {
		g, ok := readVal()
		if !ok || g == 0 || math.IsNaN(g) || math.IsInf(g, 0) {
			return errJPX
		}
		atk.gain = g
	}
	if off >= len(b) {
		return errJPX
	}
	nSteps := int(b[off])
	off++
	if nSteps > jpxMaxATKSteps {
		return errJPX
	}
	even := (satk>>11)&1 == 0
	for s := 0; s < nSteps; s++ {
		st := jpxATKStep{even: even}
		even = !even
		if wt == 1 {
			if off+3 > len(b) {
				return errJPX
			}
			st.eps = int(b[off])
			st.beta = int(int16(binary.BigEndian.Uint16(b[off+1:])))
			off += 3
		}
		if off >= len(b) {
			return errJPX
		}
		lc := int(b[off])
		off++
		if lc <= 0 || lc > 16 {
			return errJPX
		}
		st.coeffs = make([]float64, lc)
		for k := 0; k < lc; k++ {
			v, ok := readVal()
			if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
				return errJPX
			}
			st.coeffs[k] = v
		}
		st.alpha = st.coeffs[0]
		atk.steps = append(atk.steps, st)
	}
	if p.atk == nil {
		p.atk = make(map[int]*jpxATK)
	}
	p.atk[idx] = atk
	return nil
}

// jpxReadMCT parses a Part 2 MCT (Multiple Component Transformation, 0xFF74)
// decorrelation matrix or offset array segment.
func jpxReadMCT(p *jpxParams, b []byte) {
	if len(b) < 6 {
		return
	}
	// Zmct (2 bytes), Imct (2 bytes): bits 0..7=index, 8..9=array type (1=decorr, 2=offset), 10..11=elem type
	imct := binary.BigEndian.Uint16(b[2:4])
	idx := int(imct & 0xFF)
	kind := int((imct >> 8) & 0x03)
	elemType := int((imct >> 10) & 0x03) // 0=int16, 1=int32, 2=float32, 3=float64
	// Skip Ymct (2 bytes).
	off := 6
	arr := &jpxMCTArray{index: idx, kind: kind}
	switch elemType {
	case 0:
		for ; off+2 <= len(b); off += 2 {
			v := int32(int16(binary.BigEndian.Uint16(b[off:])))
			arr.intVals = append(arr.intVals, v)
			arr.vals = append(arr.vals, float64(v))
		}
	case 1:
		for ; off+4 <= len(b); off += 4 {
			v := int32(binary.BigEndian.Uint32(b[off:]))
			arr.intVals = append(arr.intVals, v)
			arr.vals = append(arr.vals, float64(v))
		}
	case 2:
		for ; off+4 <= len(b); off += 4 {
			v := float64(math.Float32frombits(binary.BigEndian.Uint32(b[off:])))
			arr.vals = append(arr.vals, v)
		}
	case 3:
		for ; off+8 <= len(b); off += 8 {
			v := math.Float64frombits(binary.BigEndian.Uint64(b[off:]))
			arr.vals = append(arr.vals, v)
		}
	}
	if len(arr.vals) == 0 {
		return
	}
	if p.mctArrays == nil {
		p.mctArrays = make(map[int]*jpxMCTArray)
	}
	// Key uniquely by (kind<<8 | idx) so decorrelation matrix & offset array with same index don't collide.
	p.mctArrays[(kind<<8)|idx] = arr
}

// jpxReadMCC parses a Part 2 MCC (Multiple Component Collection, 0xFF75) segment.
func jpxReadMCC(p *jpxParams, b []byte) error {
	if len(b) < 7 {
		return errJPX
	}
	maxComps := jpxMaxComps
	if len(p.cod) > 0 && len(p.cod) < maxComps {
		maxComps = len(p.cod)
	}
	// Zmcc (2), Imcc (1), Ymcc (2), Qmcc (2)
	idx := int(b[2])
	nColls := int(binary.BigEndian.Uint16(b[5:7]))
	if nColls == 0 || nColls > jpxMaxMCCStages {
		return errJPX
	}
	off := 7
	mcc := &jpxMCC{index: idx}
	for c := 0; c < nColls; c++ {
		if off+1 > len(b) {
			return errJPX
		}
		// ISO/IEC 15444-2 Table A.25: Xmcc bits 0..1 encode collection type
		// (0=dependency array, 1=decorrelation array, 2=wavelet, 3=reserved).
		kind := int(b[off] & 0x03)
		off++
		switch kind {
		case 0, 1:
		case 2:
			return jpxUnsupported("Part 2 wavelet-based multiple component transform")
		default:
			return errJPX
		}
		if off+2 > len(b) {
			return errJPX
		}
		nm := binary.BigEndian.Uint16(b[off:])
		off += 2
		inWide := (nm & 0x8000) != 0
		nIn := int(nm & 0x7FFF)
		if nIn == 0 || nIn > maxComps {
			return errJPX
		}
		inStep := 1
		if inWide {
			inStep = 2
		}
		if off+nIn*inStep+2 > len(b) {
			return errJPX
		}
		ins := make([]int, nIn)
		var seenIn uint64
		for i := 0; i < nIn; i++ {
			var ci int
			if inWide {
				ci = int(binary.BigEndian.Uint16(b[off:]))
			} else {
				ci = int(b[off])
			}
			off += inStep
			if ci < 0 || ci >= maxComps || seenIn&(1<<uint(ci)) != 0 {
				return errJPX
			}
			seenIn |= 1 << uint(ci)
			ins[i] = ci
		}
		mm := binary.BigEndian.Uint16(b[off:])
		off += 2
		outWide := (mm & 0x8000) != 0
		nOut := int(mm & 0x7FFF)
		if nOut == 0 || nOut > maxComps {
			return errJPX
		}
		outStep := 1
		if outWide {
			outStep = 2
		}
		if off+nOut*outStep+3 > len(b) {
			return errJPX
		}
		outs := make([]int, nOut)
		var seenOut uint64
		for i := 0; i < nOut; i++ {
			var co int
			if outWide {
				co = int(binary.BigEndian.Uint16(b[off:]))
			} else {
				co = int(b[off])
			}
			off += outStep
			if co < 0 || co >= maxComps || seenOut&(1<<uint(co)) != 0 {
				return errJPX
			}
			seenOut |= 1 << uint(co)
			outs[i] = co
		}
		// ISO/IEC 15444-2 Table A.26: 24-bit big-endian Tmcc for array-based transforms:
		// bit 16 (b[off]&1) = reversibility, bits 8..15 (b[off+1]) = I_off,
		// bits 0..7 (b[off+2]) = I_mct.
		rev := (b[off] & 0x01) != 0
		offsetIdx := int(b[off+1])
		decorIdx := int(b[off+2])
		off += 3
		mcc.stages = append(mcc.stages, jpxMCCStage{
			kind:       kind,
			inputs:     ins,
			outputs:    outs,
			reversible: rev,
			decorIdx:   decorIdx,
			offsetIdx:  offsetIdx,
		})
	}
	if len(mcc.stages) > 0 {
		if p.mcc == nil {
			p.mcc = make(map[int]*jpxMCC)
		}
		p.mcc[idx] = mcc
	}
	return nil
}

// jpxReadMCO parses a Part 2 MCO (Multiple Component Transform Ordering, 0xFF77) segment.
func jpxReadMCO(p *jpxParams, b []byte) error {
	if len(b) < 1 {
		return errJPX
	}
	n := int(b[0])
	if n > jpxMaxMCOStages || len(b) < 1+n {
		return errJPX
	}
	p.mco = make([]int, n)
	for i := 0; i < n; i++ {
		p.mco[i] = int(b[1+i])
	}
	return nil
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
