package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"sort"
	"sync"
)

// OpenType Variable Fonts (fvar, avar, gvar) and Color Fonts (CPAL, COLR v0).
//
// Pure-Go implementation with zero external dependencies:
// - fvar: parses variation axes (tag, min, default, max)
// - avar: applies piecewise-linear axis normalization maps
// - gvar: decodes per-glyph tuple variation point deltas (including shared
//   tuples, intermediate regions, packed point runs, and 8/16-bit deltas)
//   and applies them to TrueType simple outlines and horizontal advance widths
// - CPAL + COLR v0: parses colour palettes and layered base glyph definitions
//   so RenderPage paints multi-colour glyphs directly from embedded fonts.

// VariationAxis describes one design axis from an OpenType fvar table.
type VariationAxis struct {
	Tag     string
	Min     float64
	Default float64
	Max     float64
}

// ColorGlyphLayer describes one layered glyph and its palette colour from an
// OpenType COLR v0 / CPAL table.
type ColorGlyphLayer struct {
	GlyphID       uint16
	R, G, B, A    uint8
	UseForeground bool
}

type avarPair struct {
	from, to float64
}

type otVarData struct {
	axes      []VariationAxis
	avar      [][]avarPair // per-axis segment maps
	varCoords []float64    // active normalized coords in [-1, 1] per axis

	// Immutable default (origin) metrics captured at parse time so chained
	// WithVariations calls always apply deltas relative to the font's defaults.
	hasBaseMetrics bool
	baseAdvances   []uint16
	baseAscent     int
	baseDescent    int
	baseCapHeight  int

	// Cached variation subtables parsed once per font rather than per glyph.
	hvarStore        *otItemVarStore
	hvarParsed       bool
	vvarStore        *otItemVarStore
	vvarParsed       bool
	mvarStore        *otItemVarStore
	mvarParsed       bool
	gvarShared       [][]float64
	gvarSharedParsed bool
}

// colorBitmapCache memoizes decoded sbix/CBDT colour bitmap glyphs with a
// memory budget so repeated glyph draws do not re-decode PNGs.
type colorBitmapCache struct {
	mu      sync.Mutex
	entries map[uint16]colorBitmapEntry
	pixels  int64
}

type colorBitmapEntry struct {
	img image.Image
	ok  bool
}

const (
	maxColorBitmapDim         = 2048
	maxColorBitmapPixels      = 4 * 1024 * 1024  // 4M pixels (~16 MB RGBA) per glyph
	maxColorBitmapCachePixels = 16 * 1024 * 1024 // 16M pixels (~64 MB RGBA) total cache per font
	maxColorBitmapCacheCount  = 256
	maxCBLCSubtables          = 65536
	maxItemVarStoreRegionIdxs = 65536
)

func newColorBitmapCache() *colorBitmapCache {
	return &colorBitmapCache{entries: make(map[uint16]colorBitmapEntry)}
}

type cblcSubRange struct {
	firstGID uint16
	lastGID  uint16
	subOff   int
}

type cblcStrike struct {
	ppem        int
	origIdx     int
	subs        []cblcSubRange
	overlapping bool
}

type otCBLCIndex struct {
	strikes []cblcStrike
}

type colrBaseRec struct {
	firstLayer uint16
	numLayers  uint16
}

type colrLayerRec struct {
	glyphID      uint16
	paletteIndex uint16 // 0xFFFF = foreground colour
}

type otColorData struct {
	palette []color.NRGBA
	bases   map[uint16]colrBaseRec
	layers  []colrLayerRec

	// COLR v1 tables (OpenType COLR version 1).
	v1Raw          []byte
	v1BaseListOff  int
	v1LayerListOff int
	v1Bases        map[uint16]int // gid -> absolute offset in v1Raw of Paint subtable
	v1Layers       []int          // absolute offsets in v1Raw of LayerList Paint subtables
}

// colrStop is one colour stop in a COLR v1 ColorLine.
type colrStop struct {
	pos float64
	rgb [3]float64
	a   float64
}

// colrPaintKind identifies the fill style of a COLR v1 paint command.
type colrPaintKind uint8

const (
	colrPaintSolid colrPaintKind = iota
	colrPaintLinearGrad
	colrPaintRadialGrad
)

// colrV1Command is one flattened painting operation produced by walking a
// COLR v1 paint graph: paint a transformed glyph outline with either a solid
// colour, a linear gradient, or a radial gradient.
type colrV1Command struct {
	glyphID   uint16
	glyphMat  matrix // transform from font units to glyph space
	paintMat  matrix // transform for gradient coordinates into glyph space
	kind      colrPaintKind
	useFG     bool
	rgb       [3]float64
	alpha     float64
	extend    uint8 // 0=pad, 1=repeat, 2=reflect
	stops     []colrStop
	x0, y0    float64
	x1, y1    float64
	x2, y2    float64
	r0, r1    float64
	blendMode blendMode
}

// VariationAxes returns the OpenType fvar variation axes declared by f, or nil
// for non-variable or non-embedded fonts.
func (f *Font) VariationAxes() []VariationAxis {
	if f == nil || f.ttf == nil || f.ttf.varData == nil || len(f.ttf.varData.axes) == 0 {
		return nil
	}
	out := make([]VariationAxis, len(f.ttf.varData.axes))
	copy(out, f.ttf.varData.axes)
	return out
}

// WithVariations returns a shallow copy of an embedded variable font instantiated
// at the requested design-space coordinates (e.g. map[string]float64{"wght": 700}).
// Unspecified axes remain at their fvar default value.
func (f *Font) WithVariations(coords map[string]float64) *Font {
	if f == nil || f.ttf == nil || f.ttf.varData == nil || len(f.ttf.varData.axes) == 0 {
		return f
	}
	norm := f.ttf.normalizeVarCoords(coords)
	ttfCopy := *f.ttf
	vdCopy := *f.ttf.varData
	if !vdCopy.hasBaseMetrics {
		vdCopy.hasBaseMetrics = true
		vdCopy.baseAscent = f.ttf.ascent
		vdCopy.baseDescent = f.ttf.descent
		vdCopy.baseCapHeight = f.ttf.capHeight
		if len(f.ttf.advances) > 0 {
			vdCopy.baseAdvances = append([]uint16(nil), f.ttf.advances...)
		}
	}
	vdCopy.varCoords = norm
	ttfCopy.varData = &vdCopy

	// Reset metrics to immutable defaults before applying deltas for norm.
	ttfCopy.ascent = vdCopy.baseAscent
	ttfCopy.descent = vdCopy.baseDescent
	ttfCopy.capHeight = vdCopy.baseCapHeight
	if len(vdCopy.baseAdvances) > 0 {
		adv := make([]uint16, len(vdCopy.baseAdvances))
		copy(adv, vdCopy.baseAdvances)
		if ttfCopy.hasActiveVariations() && (f.ttf.tables["HVAR"] != nil || f.ttf.tables["gvar"] != nil) {
			hasHVAR := f.ttf.tables["HVAR"] != nil
			var hvarVS *otItemVarStore
			var hvar []byte
			var advMapOff int
			if hasHVAR {
				hvar = f.ttf.tables["HVAR"]
				if len(hvar) >= 20 && be16(hvar, 0) == 1 {
					advMapOff = int(be32(hvar, 8))
					hvarVS = ttfCopy.getHVARStore()
				}
			} else {
				// Pre-populate cached gvar shared tuples once outside the glyph loop.
				_ = ttfCopy.getGvarSharedTuples()
			}
			for gid := 0; gid < len(adv); gid++ {
				var dw float64
				if hasHVAR {
					if hvarVS != nil {
						if outer, inner, ok := lookupDeltaSetIndexMap(hvar, advMapOff, uint16(gid)); ok {
							dw = hvarVS.evalDelta(outer, inner, vdCopy.varCoords)
						}
					}
				} else {
					dw = ttfCopy.gvarAdvanceDelta(uint16(gid))
				}
				if dw != 0 {
					nw := int(adv[gid]) + int(math.Round(dw))
					if nw < 0 {
						nw = 0
					}
					if nw > 65535 {
						nw = 65535
					}
					adv[gid] = uint16(nw)
				}
			}
		}
		ttfCopy.advances = adv
	}
	// Apply MVAR global font metric deltas (ascender, descender, cap height)
	// relative to immutable defaults.
	if ttfCopy.hasActiveVariations() && f.ttf.tables["MVAR"] != nil {
		if d := ttfCopy.mvarMetricDelta("hasc"); d != 0 {
			ttfCopy.ascent = vdCopy.baseAscent + int(math.Round(d))
		}
		if d := ttfCopy.mvarMetricDelta("hdsc"); d != 0 {
			ttfCopy.descent = vdCopy.baseDescent + int(math.Round(d))
		}
		if d := ttfCopy.mvarMetricDelta("cpht"); d != 0 {
			ttfCopy.capHeight = vdCopy.baseCapHeight + int(math.Round(d))
		}
	}
	cp := *f
	cp.ttf = &ttfCopy
	return &cp
}

// MetricDelta returns the OpenType MVAR delta (in font units) for a 4-byte
// metric tag such as "hasc", "hdsc", "hlgp", "cpht", or "xhgt" at the font's
// active variation coordinates.
func (f *Font) MetricDelta(tag string) float64 {
	if f == nil || f.ttf == nil {
		return 0
	}
	return f.ttf.mvarMetricDelta(tag)
}

// VerticalAdvanceDelta returns the OpenType VVAR vertical advance height delta
// (in font units) for rune r at the font's active variation coordinates.
func (f *Font) VerticalAdvanceDelta(r rune) int {
	if f == nil || f.ttf == nil {
		return 0
	}
	gid, ok := f.ttf.cmap[r]
	if !ok {
		return 0
	}
	return int(math.Round(f.ttf.vvarAdvanceDelta(gid)))
}

// ColorLayers returns the OpenType COLR v0 + CPAL layers for rune r, or nil if
// the font has no colour glyph definition for r.
func (f *Font) ColorLayers(r rune) []ColorGlyphLayer {
	if f == nil || f.ttf == nil {
		return nil
	}
	gid, ok := f.ttf.cmap[r]
	if !ok {
		return nil
	}
	return f.ttf.colorGlyphLayers(gid)
}

// HasColorV1 reports whether rune r has an OpenType COLR v1 paint graph in f.
func (f *Font) HasColorV1(r rune) bool {
	if f == nil || f.ttf == nil {
		return false
	}
	gid, ok := f.ttf.cmap[r]
	if !ok {
		return false
	}
	return f.ttf.hasColrV1(gid)
}

// ColorBitmap returns the embedded PNG colour bitmap glyph for rune r from an
// OpenType sbix or CBDT/CBLC table, if present.
func (f *Font) ColorBitmap(r rune) (image.Image, bool) {
	if f == nil || f.ttf == nil {
		return nil, false
	}
	gid, ok := f.ttf.cmap[r]
	if !ok {
		return nil, false
	}
	return f.ttf.colorBitmap(gid)
}

func (f *ttfFont) hasActiveVariations() bool {
	if f == nil || f.varData == nil || len(f.varData.varCoords) == 0 {
		return false
	}
	for _, c := range f.varData.varCoords {
		if c != 0 {
			return true
		}
	}
	return false
}

func (f *ttfFont) parseVariationAndColorTables() {
	f.parseFvarAvar()
	f.parseCPALCOLR()
	if f.tables["CBLC"] != nil {
		f.cblcIndex = parseCBLCIndex(f.tables["CBLC"])
	}
	if f.tables["sbix"] != nil || (f.tables["CBLC"] != nil && f.tables["CBDT"] != nil) {
		f.bitmapCache = newColorBitmapCache()
	}
}

// --- fvar & avar ---

func (f *ttfFont) parseFvarAvar() {
	fvar := f.tables["fvar"]
	if len(fvar) < 16 {
		return
	}
	axesOff := int(be16(fvar, 4))
	axisCount := int(be16(fvar, 8))
	axisSize := int(be16(fvar, 10))
	if axisCount <= 0 || axisCount > 64 || axisSize < 20 || axesOff+axisCount*axisSize > len(fvar) {
		return
	}
	axes := make([]VariationAxis, axisCount)
	for i := 0; i < axisCount; i++ {
		rec := axesOff + i*axisSize
		axes[i] = VariationAxis{
			Tag:     string(fvar[rec : rec+4]),
			Min:     float64(int32(be32(fvar, rec+4))) / 65536.0,
			Default: float64(int32(be32(fvar, rec+8))) / 65536.0,
			Max:     float64(int32(be32(fvar, rec+12))) / 65536.0,
		}
	}
	vd := &otVarData{
		axes:           axes,
		hasBaseMetrics: true,
		baseAscent:     f.ascent,
		baseDescent:    f.descent,
		baseCapHeight:  f.capHeight,
	}
	if len(f.advances) > 0 {
		vd.baseAdvances = append([]uint16(nil), f.advances...)
	}

	// Optional avar table (axis variation segment maps).
	if avar := f.tables["avar"]; len(avar) >= 8 {
		aCount := int(be16(avar, 6))
		if aCount == axisCount {
			vd.avar = make([][]avarPair, axisCount)
			p := 8
			for i := 0; i < axisCount && p+2 <= len(avar); i++ {
				pairCount := int(be16(avar, p))
				p += 2
				if p+pairCount*4 > len(avar) {
					break
				}
				pairs := make([]avarPair, pairCount)
				for j := 0; j < pairCount; j++ {
					pairs[j] = avarPair{
						from: float64(int16(be16(avar, p+j*4))) / 16384.0,
						to:   float64(int16(be16(avar, p+j*4+2))) / 16384.0,
					}
				}
				vd.avar[i] = pairs
				p += pairCount * 4
			}
		}
	}
	f.varData = vd
	// Pre-parse variation stores and gvar shared tuples once per font.
	_ = f.getHVARStore()
	_ = f.getVVARStore()
	_ = f.getMVARStore()
	_ = f.getGvarSharedTuples()
}

func (f *ttfFont) normalizeVarCoords(coords map[string]float64) []float64 {
	vd := f.varData
	out := make([]float64, len(vd.axes))
	for i, ax := range vd.axes {
		val, ok := coords[ax.Tag]
		if !ok {
			val = ax.Default
		}
		if val < ax.Min {
			val = ax.Min
		}
		if val > ax.Max {
			val = ax.Max
		}
		var n float64
		if val < ax.Default && ax.Default > ax.Min {
			n = (val - ax.Default) / (ax.Default - ax.Min)
		} else if val > ax.Default && ax.Max > ax.Default {
			n = (val - ax.Default) / (ax.Max - ax.Default)
		}
		if i < len(vd.avar) && len(vd.avar[i]) >= 2 {
			n = applyAvarSegmentMap(n, vd.avar[i])
		}
		if n < -1 {
			n = -1
		} else if n > 1 {
			n = 1
		}
		out[i] = n
	}
	return out
}

func applyAvarSegmentMap(v float64, pairs []avarPair) float64 {
	if v <= pairs[0].from {
		return pairs[0].to
	}
	for i := 1; i < len(pairs); i++ {
		if v <= pairs[i].from {
			span := pairs[i].from - pairs[i-1].from
			if span <= 0 {
				return pairs[i].to
			}
			t := (v - pairs[i-1].from) / span
			return pairs[i-1].to + t*(pairs[i].to-pairs[i-1].to)
		}
	}
	return pairs[len(pairs)-1].to
}

// --- gvar (Glyph Variations) ---

func (f *ttfFont) getGvarSharedTuples() [][]float64 {
	if f == nil || f.varData == nil {
		return nil
	}
	if f.varData.gvarSharedParsed {
		return f.varData.gvarShared
	}
	f.varData.gvarSharedParsed = true
	gvar := f.tables["gvar"]
	if len(gvar) < 20 {
		return nil
	}
	axisCount := int(be16(gvar, 4))
	sharedCount := int(be16(gvar, 6))
	sharedOff := int(be32(gvar, 8))
	if axisCount <= 0 || sharedCount <= 0 || sharedOff+sharedCount*axisCount*2 > len(gvar) {
		return nil
	}
	sharedTuples := make([][]float64, sharedCount)
	for i := 0; i < sharedCount; i++ {
		tup := make([]float64, axisCount)
		for a := 0; a < axisCount; a++ {
			tup[a] = float64(int16(be16(gvar, sharedOff+(i*axisCount+a)*2))) / 16384.0
		}
		sharedTuples[i] = tup
	}
	f.varData.gvarShared = sharedTuples
	return sharedTuples
}

func (f *ttfFont) gvarGlyphData(gid uint16) (data []byte, axisCount int, sharedTuples [][]float64, ok bool) {
	gvar := f.tables["gvar"]
	if len(gvar) < 20 || f.varData == nil || len(f.varData.varCoords) == 0 {
		return nil, 0, nil, false
	}
	axisCount = int(be16(gvar, 4))
	glyphCount := int(be16(gvar, 12))
	flags := be16(gvar, 14)
	dataArrOff := int(be32(gvar, 16))
	if axisCount <= 0 || axisCount != len(f.varData.varCoords) || int(gid) >= glyphCount {
		return nil, 0, nil, false
	}
	var start, end int
	if flags&1 != 0 { // 32-bit offsets
		if 20+(int(gid)+2)*4 > len(gvar) {
			return nil, 0, nil, false
		}
		start = int(be32(gvar, 20+int(gid)*4))
		end = int(be32(gvar, 20+(int(gid)+1)*4))
	} else { // 16-bit offsets divided by 2
		if 20+(int(gid)+2)*2 > len(gvar) {
			return nil, 0, nil, false
		}
		start = int(be16(gvar, 20+int(gid)*2)) * 2
		end = int(be16(gvar, 20+(int(gid)+1)*2)) * 2
	}
	if end <= start || dataArrOff+end > len(gvar) {
		return nil, 0, nil, false
	}
	sharedTuples = f.getGvarSharedTuples()
	return gvar[dataArrOff+start : dataArrOff+end], axisCount, sharedTuples, true
}

// gvarDeltas computes accumulated (dx, dy) deltas for numPts glyph points plus
// the 4 phantom points (numPts+4 total) without contour IUP.
func (f *ttfFont) gvarDeltas(gid uint16, numPts int) ([]float64, []float64, bool) {
	return f.gvarDeltasWithIUP(gid, numPts, nil, nil, nil)
}

// gvarDeltasWithIUP computes accumulated (dx, dy) deltas for numPts glyph
// points plus the 4 phantom points (numPts+4 total). When origX, origY, and
// contourEnds are provided, sparse-point tuples run OpenType IUP
// (Interpolation of Untouched Points) per contour independently on X and Y.
func (f *ttfFont) gvarDeltasWithIUP(gid uint16, numPts int, origX, origY []float64, contourEnds []int) ([]float64, []float64, bool) {
	gd, axisCount, sharedTuples, ok := f.gvarGlyphData(gid)
	if !ok || len(gd) < 4 {
		return nil, nil, false
	}
	totalPts := numPts + 4
	tupleCountFlags := be16(gd, 0)
	tupleCount := int(tupleCountFlags & 0x0FFF)
	hasSharedPts := tupleCountFlags&0x8000 != 0
	serOff := int(be16(gd, 2))
	if tupleCount == 0 || serOff > len(gd) {
		return nil, nil, false
	}
	serPos := serOff
	var sharedPts []int
	if hasSharedPts {
		pts, nextPos, ok := readGvarPackedPoints(gd, serPos, totalPts)
		if !ok {
			return nil, nil, false
		}
		sharedPts = pts
		serPos = nextPos
	}

	dx := make([]float64, totalPts)
	dy := make([]float64, totalPts)
	hdrPos := 4
	coords := f.varData.varCoords
	anyApplied := false
	doIUP := len(origX) >= numPts && len(origY) >= numPts && len(contourEnds) > 0
	var tx, ty []float64
	var touched []bool

	for t := 0; t < tupleCount; t++ {
		if hdrPos+4 > len(gd) {
			break
		}
		dataSize := int(be16(gd, hdrPos))
		tupIdx := be16(gd, hdrPos+2)
		hdrPos += 4

		var peak []float64
		if tupIdx&0x8000 != 0 { // EMBEDDED_PEAK_TUPLE
			if hdrPos+axisCount*2 > len(gd) {
				break
			}
			peak = make([]float64, axisCount)
			for a := 0; a < axisCount; a++ {
				peak[a] = float64(int16(be16(gd, hdrPos+a*2))) / 16384.0
			}
			hdrPos += axisCount * 2
		} else {
			si := int(tupIdx & 0x0FFF)
			if si < len(sharedTuples) {
				peak = sharedTuples[si]
			}
		}
		var interStart, interEnd []float64
		if tupIdx&0x4000 != 0 { // INTERMEDIATE_REGION
			if hdrPos+axisCount*4 > len(gd) {
				break
			}
			interStart = make([]float64, axisCount)
			interEnd = make([]float64, axisCount)
			for a := 0; a < axisCount; a++ {
				interStart[a] = float64(int16(be16(gd, hdrPos+a*2))) / 16384.0
				interEnd[a] = float64(int16(be16(gd, hdrPos+(axisCount+a)*2))) / 16384.0
			}
			hdrPos += axisCount * 4
		}
		if serPos+dataSize > len(gd) {
			break
		}
		tupData := gd[serPos : serPos+dataSize]
		serPos += dataSize

		scalar := gvarTupleScalar(coords, peak, interStart, interEnd)
		if scalar == 0 {
			continue
		}
		pos := 0
		pts := sharedPts
		if tupIdx&0x2000 != 0 { // PRIVATE_POINT_NUMBERS
			p, np, ok := readGvarPackedPoints(tupData, pos, totalPts)
			if !ok {
				continue
			}
			pts = p
			pos = np
		}
		nDeltas := totalPts
		if pts != nil {
			nDeltas = len(pts)
		}
		xD, pos, okX := readGvarPackedDeltas(tupData, pos, nDeltas)
		if !okX {
			continue
		}
		yD, _, okY := readGvarPackedDeltas(tupData, pos, nDeltas)
		if !okY {
			continue
		}
		anyApplied = true
		if pts == nil {
			for i := 0; i < totalPts && i < len(xD); i++ {
				dx[i] += float64(xD[i]) * scalar
				dy[i] += float64(yD[i]) * scalar
			}
		} else if doIUP {
			if tx == nil {
				tx = make([]float64, totalPts)
				ty = make([]float64, totalPts)
				touched = make([]bool, totalPts)
			} else {
				clear(tx)
				clear(ty)
				clear(touched)
			}
			for i, ptIdx := range pts {
				if ptIdx >= 0 && ptIdx < totalPts && i < len(xD) {
					tx[ptIdx] = float64(xD[i])
					ty[ptIdx] = float64(yD[i])
					touched[ptIdx] = true
				}
			}
			start := 0
			for _, end := range contourEnds {
				if end < start || end >= numPts {
					break
				}
				gvarIUPContourAxis(origX, tx, touched, start, end)
				gvarIUPContourAxis(origY, ty, touched, start, end)
				start = end + 1
			}
			for i := 0; i < totalPts; i++ {
				dx[i] += tx[i] * scalar
				dy[i] += ty[i] * scalar
			}
		} else {
			for i, ptIdx := range pts {
				if ptIdx >= 0 && ptIdx < totalPts && i < len(xD) {
					dx[ptIdx] += float64(xD[i]) * scalar
					dy[ptIdx] += float64(yD[i]) * scalar
				}
			}
		}
	}
	return dx, dy, anyApplied
}

// gvarIUPContourAxis performs OpenType gvar Interpolation of Untouched Points
// (ISO/IEC 14496-22) along a single coordinate axis for contour [start..end].
func gvarIUPContourAxis(coords, deltas []float64, touched []bool, start, end int) {
	var tIdxs []int
	for i := start; i <= end; i++ {
		if touched[i] {
			tIdxs = append(tIdxs, i)
		}
	}
	switch len(tIdxs) {
	case 0:
		return
	case 1:
		d := deltas[tIdxs[0]]
		for i := start; i <= end; i++ {
			if !touched[i] {
				deltas[i] = d
			}
		}
		return
	}
	n := len(tIdxs)
	nextIdx := func(i int) int {
		if i == end {
			return start
		}
		return i + 1
	}
	for t := 0; t < n; t++ {
		p1 := tIdxs[t]
		p2 := tIdxs[(t+1)%n]
		c1, d1 := coords[p1], deltas[p1]
		c2, d2 := coords[p2], deltas[p2]
		if c1 > c2 {
			c1, c2 = c2, c1
			d1, d2 = d2, d1
		}
		for k := nextIdx(p1); k != p2; k = nextIdx(k) {
			if c1 == c2 {
				if d1 == d2 {
					deltas[k] = d1
				} else {
					deltas[k] = 0
				}
				continue
			}
			ck := coords[k]
			switch {
			case ck <= c1:
				deltas[k] = d1
			case ck >= c2:
				deltas[k] = d2
			default:
				deltas[k] = d1 + (d2-d1)*(ck-c1)/(c2-c1)
			}
		}
	}
}

func (f *ttfFont) gvarAdvanceDelta(gid uint16) float64 {
	data := f.glyphData(gid)
	numPts := 0
	if len(data) >= 10 {
		nCont := int16(be16(data, 0))
		if nCont > 0 && 10+int(nCont)*2 <= len(data) {
			numPts = int(be16(data, 10+(int(nCont)-1)*2)) + 1
		} else if nCont < 0 {
			numPts = countCompositeComponents(data)
		}
	}
	dx, _, ok := f.gvarDeltas(gid, numPts)
	if !ok || numPts+1 >= len(dx) {
		return 0
	}
	// TrueType phantom points: [numPts]=left sidebearing, [numPts+1]=right sidebearing (advance).
	return dx[numPts+1] - dx[numPts]
}

func gvarTupleScalar(coords, peak, start, end []float64) float64 {
	if len(peak) != len(coords) {
		return 0
	}
	scalar := 1.0
	for i, c := range coords {
		p := peak[i]
		if p == 0 {
			continue
		}
		if c == 0 {
			return 0
		}
		if len(start) == len(coords) && len(end) == len(coords) {
			if c < start[i] || c > end[i] {
				return 0
			}
			if c < p && p > start[i] {
				scalar *= (c - start[i]) / (p - start[i])
			} else if c > p && end[i] > p {
				scalar *= (end[i] - c) / (end[i] - p)
			}
		} else {
			if (p > 0 && (c < 0 || c > p)) || (p < 0 && (c > 0 || c < p)) {
				return 0
			}
			scalar *= c / p
		}
	}
	return scalar
}

func readGvarPackedPoints(data []byte, pos, maxPts int) ([]int, int, bool) {
	if pos >= len(data) {
		return nil, pos, false
	}
	count := int(data[pos])
	pos++
	if count == 0 {
		return nil, pos, true // nil means all points
	}
	if count&0x80 != 0 {
		if pos >= len(data) {
			return nil, pos, false
		}
		count = ((count & 0x7F) << 8) | int(data[pos])
		pos++
	}
	if count > maxPts+16 {
		return nil, pos, false
	}
	pts := make([]int, 0, count)
	cur := 0
	for len(pts) < count && pos < len(data) {
		ctrl := data[pos]
		pos++
		runLen := int(ctrl&0x7F) + 1
		is16 := ctrl&0x80 != 0
		for i := 0; i < runLen && len(pts) < count; i++ {
			if is16 {
				if pos+2 > len(data) {
					return nil, pos, false
				}
				cur += int(be16(data, pos))
				pos += 2
			} else {
				if pos >= len(data) {
					return nil, pos, false
				}
				cur += int(data[pos])
				pos++
			}
			pts = append(pts, cur)
		}
	}
	return pts, pos, len(pts) == count
}

func readGvarPackedDeltas(data []byte, pos, count int) ([]int16, int, bool) {
	out := make([]int16, 0, count)
	for len(out) < count && pos < len(data) {
		ctrl := data[pos]
		pos++
		runLen := int(ctrl&0x3F) + 1
		switch {
		case ctrl&0x80 != 0: // DELTAS_ARE_ZERO
			for i := 0; i < runLen && len(out) < count; i++ {
				out = append(out, 0)
			}
		case ctrl&0x40 != 0: // DELTAS_ARE_WORDS (int16)
			for i := 0; i < runLen && len(out) < count; i++ {
				if pos+2 > len(data) {
					return nil, pos, false
				}
				out = append(out, int16(be16(data, pos)))
				pos += 2
			}
		default: // int8
			for i := 0; i < runLen && len(out) < count; i++ {
				if pos >= len(data) {
					return nil, pos, false
				}
				out = append(out, int16(int8(data[pos])))
				pos++
			}
		}
	}
	return out, pos, len(out) == count
}

// --- CPAL & COLR v0 / v1 ---

func (f *ttfFont) parseCPALCOLR() {
	cpal := f.tables["CPAL"]
	colr := f.tables["COLR"]
	if len(cpal) < 14 || len(colr) < 14 {
		return
	}
	numPalEntries := int(be16(cpal, 2))
	numPalettes := int(be16(cpal, 4))
	numColors := int(be16(cpal, 6))
	colorArrOff := int(be32(cpal, 8))
	if numPalEntries <= 0 || numPalettes <= 0 || numColors <= 0 || colorArrOff+numColors*4 > len(cpal) {
		return
	}
	pal0Start := int(be16(cpal, 12))
	if pal0Start+numPalEntries > numColors {
		return
	}
	palette := make([]color.NRGBA, numPalEntries)
	for i := 0; i < numPalEntries; i++ {
		off := colorArrOff + (pal0Start+i)*4
		// CPAL stores BGRA bytes.
		palette[i] = color.NRGBA{
			R: cpal[off+2],
			G: cpal[off+1],
			B: cpal[off],
			A: cpal[off+3],
		}
	}

	cd := &otColorData{palette: palette}
	hasData := false

	// Parse COLR v0 records if present.
	numBase := int(be16(colr, 2))
	baseOff := int(be32(colr, 4))
	layerOff := int(be32(colr, 8))
	numLayers := int(be16(colr, 12))
	if numBase > 0 && numLayers > 0 && baseOff+numBase*6 <= len(colr) && layerOff+numLayers*4 <= len(colr) {
		bases := make(map[uint16]colrBaseRec, numBase)
		for i := 0; i < numBase; i++ {
			off := baseOff + i*6
			gid := be16(colr, off)
			bases[gid] = colrBaseRec{
				firstLayer: be16(colr, off+2),
				numLayers:  be16(colr, off+4),
			}
		}
		layers := make([]colrLayerRec, numLayers)
		for i := 0; i < numLayers; i++ {
			off := layerOff + i*4
			layers[i] = colrLayerRec{
				glyphID:      be16(colr, off),
				paletteIndex: be16(colr, off+2),
			}
		}
		cd.bases = bases
		cd.layers = layers
		hasData = true
	}

	// Parse COLR v1 BaseGlyphList and LayerList when version >= 1.
	version := be16(colr, 0)
	if version >= 1 && len(colr) >= 22 {
		baseListOff := int(be32(colr, 14))
		layerListOff := int(be32(colr, 18))
		if baseListOff > 0 && baseListOff+4 <= len(colr) {
			nV1 := int(be32(colr, baseListOff))
			if nV1 > 0 && nV1 < 65536 && baseListOff+4+nV1*6 <= len(colr) {
				v1Bases := make(map[uint16]int, nV1)
				for i := 0; i < nV1; i++ {
					rec := baseListOff + 4 + i*6
					gid := be16(colr, rec)
					pOff := baseListOff + int(be32(colr, rec+2))
					if pOff >= 0 && pOff < len(colr) {
						v1Bases[gid] = pOff
					}
				}
				cd.v1Raw = colr
				cd.v1BaseListOff = baseListOff
				cd.v1LayerListOff = layerListOff
				cd.v1Bases = v1Bases
				hasData = true
			}
		}
		if layerListOff > 0 && layerListOff+4 <= len(colr) {
			nL := int(be32(colr, layerListOff))
			if nL > 0 && nL < 65536 && layerListOff+4+nL*4 <= len(colr) {
				v1Layers := make([]int, nL)
				for i := 0; i < nL; i++ {
					v1Layers[i] = layerListOff + int(be32(colr, layerListOff+4+i*4))
				}
				cd.v1Layers = v1Layers
			}
		}
	}

	if hasData {
		f.colorData = cd
	}
}

func (f *ttfFont) colorGlyphLayers(gid uint16) []ColorGlyphLayer {
	if f == nil || f.colorData == nil {
		return nil
	}
	rec, ok := f.colorData.bases[gid]
	if !ok || rec.numLayers == 0 {
		return nil
	}
	first := int(rec.firstLayer)
	end := first + int(rec.numLayers)
	if end > len(f.colorData.layers) {
		return nil
	}
	out := make([]ColorGlyphLayer, 0, rec.numLayers)
	for _, lr := range f.colorData.layers[first:end] {
		if lr.paletteIndex == 0xFFFF {
			out = append(out, ColorGlyphLayer{GlyphID: lr.glyphID, UseForeground: true})
		} else if int(lr.paletteIndex) < len(f.colorData.palette) {
			c := f.colorData.palette[lr.paletteIndex]
			out = append(out, ColorGlyphLayer{GlyphID: lr.glyphID, R: c.R, G: c.G, B: c.B, A: c.A})
		}
	}
	return out
}

func (f *ttfFont) hasColrV1(gid uint16) bool {
	if f == nil || f.colorData == nil || len(f.colorData.v1Bases) == 0 {
		return false
	}
	_, ok := f.colorData.v1Bases[gid]
	return ok
}

func be24(b []byte, off int) int {
	return int(b[off])<<16 | int(b[off+1])<<8 | int(b[off+2])
}

func f2dot14(b []byte, off int) float64 {
	return float64(int16(be16(b, off))) / 16384.0
}

func fixed1616(b []byte, off int) float64 {
	return float64(int32(be32(b, off))) / 65536.0
}

// addColorGlyphComponents adds every glyph ID referenced by COLR v0/v1 colour
// definitions of glyphs in the set so TrueType subsetting preserves them.
func (f *ttfFont) addColorGlyphComponents(glyphs map[uint16]bool) {
	if f == nil || f.colorData == nil {
		return
	}
	snapshot := make([]uint16, 0, len(glyphs))
	for gid := range glyphs {
		snapshot = append(snapshot, gid)
	}
	visited := make(map[int]bool)
	for _, gid := range snapshot {
		for _, lr := range f.colorGlyphLayers(gid) {
			glyphs[lr.GlyphID] = true
		}
		if pOff, ok := f.colorData.v1Bases[gid]; ok {
			f.collectColrV1Glyphs(pOff, glyphs, visited, 0)
		}
	}
	f.addComponents(glyphs)
}

func (f *ttfFont) collectColrV1Glyphs(off int, glyphs map[uint16]bool, visited map[int]bool, depth int) {
	cd := f.colorData
	if cd == nil || off < 0 || off >= len(cd.v1Raw) || depth > 32 || visited[off] {
		return
	}
	visited[off] = true
	d := cd.v1Raw
	fmtByte := d[off]
	switch fmtByte {
	case 1: // PaintColrLayers
		if off+6 > len(d) {
			return
		}
		n := int(d[off+1])
		first := int(be32(d, off+2))
		for i := 0; i < n && first+i < len(cd.v1Layers); i++ {
			f.collectColrV1Glyphs(cd.v1Layers[first+i], glyphs, visited, depth+1)
		}
	case 10: // PaintGlyph
		if off+6 > len(d) {
			return
		}
		gid := be16(d, off+4)
		glyphs[gid] = true
		f.collectColrV1Glyphs(off+be24(d, off+1), glyphs, visited, depth+1)
	case 11: // PaintColrGlyph
		if off+3 > len(d) {
			return
		}
		gid := be16(d, off+1)
		if pOff, ok := cd.v1Bases[gid]; ok {
			f.collectColrV1Glyphs(pOff, glyphs, visited, depth+1)
		}
	case 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31:
		if off+4 <= len(d) {
			f.collectColrV1Glyphs(off+be24(d, off+1), glyphs, visited, depth+1)
		}
	case 32: // PaintComposite
		if off+8 <= len(d) {
			f.collectColrV1Glyphs(off+be24(d, off+5), glyphs, visited, depth+1)
			f.collectColrV1Glyphs(off+be24(d, off+1), glyphs, visited, depth+1)
		}
	}
}

// maxColrV1Visits caps total paint-graph node visits while evaluating one
// COLR v1 glyph so a crafted deep DAG cannot blow up exponentially (e.g. 255^32).
const maxColrV1Visits = 4096

// evalColrV1 walks a COLR v1 paint graph starting at gid and emits flattened
// solid/gradient draw commands in back-to-front painting order.
func (f *ttfFont) evalColrV1(gid uint16, fg [3]float64, fgAlpha float64) []colrV1Command {
	if !f.hasColrV1(gid) {
		return nil
	}
	var out []colrV1Command
	onStack := make(map[int]bool)
	budget := maxColrV1Visits
	f.walkColrV1(f.colorData.v1Bases[gid], identityMatrix, blendNormal, fg, fgAlpha, &out, onStack, &budget, 0)
	return out
}

func (f *ttfFont) colrPaletteColor(palIdx uint16, alpha float64, fg [3]float64, fgAlpha float64) ([3]float64, float64, bool) {
	if alpha < 0 {
		alpha = 0
	} else if alpha > 1 {
		alpha = 1
	}
	if palIdx == 0xFFFF {
		return fg, fgAlpha * alpha, true
	}
	if int(palIdx) < len(f.colorData.palette) {
		c := f.colorData.palette[palIdx]
		return [3]float64{float64(c.R) / 255, float64(c.G) / 255, float64(c.B) / 255}, (float64(c.A) / 255) * alpha, false
	}
	return [3]float64{0, 0, 0}, alpha, false
}

func (f *ttfFont) parseColrColorLine(off int, isVar bool, fg [3]float64, fgAlpha float64) (uint8, []colrStop) {
	d := f.colorData.v1Raw
	if off < 0 || off+3 > len(d) {
		return 0, nil
	}
	extend := d[off]
	nStops := int(be16(d, off+1))
	stride := 6
	if isVar {
		stride = 10 // VarColorStop appends uint32 varIndexBase
	}
	if nStops <= 0 || off+3+nStops*stride > len(d) {
		return extend, nil
	}
	stops := make([]colrStop, nStops)
	for i := 0; i < nStops; i++ {
		rec := off + 3 + i*stride
		pos := f2dot14(d, rec)
		palIdx := be16(d, rec+2)
		alpha := f2dot14(d, rec+4)
		rgb, a, _ := f.colrPaletteColor(palIdx, alpha, fg, fgAlpha)
		stops[i] = colrStop{pos: pos, rgb: rgb, a: a}
	}
	sort.SliceStable(stops, func(i, j int) bool { return stops[i].pos < stops[j].pos })
	return extend, stops
}

// parseColrV1Transform decodes COLR v1 affine transform paint nodes
// (formats 12..31: Transform, Translate, Scale*, Rotate*, Skew*), returning
// the child paint offset and local transformation matrix.
func parseColrV1Transform(d []byte, off int) (child int, m matrix, ok bool) {
	if off < 0 || off >= len(d) {
		return 0, matrix{}, false
	}
	switch d[off] {
	case 12, 13: // PaintTransform / PaintVarTransform
		if off+7 > len(d) {
			return 0, matrix{}, false
		}
		child = off + be24(d, off+1)
		tOff := off + be24(d, off+4)
		if tOff+24 > len(d) {
			return 0, matrix{}, false
		}
		m = matrix{
			fixed1616(d, tOff), fixed1616(d, tOff+4),
			fixed1616(d, tOff+8), fixed1616(d, tOff+12),
			fixed1616(d, tOff+16), fixed1616(d, tOff+20),
		}
		return child, m, true
	case 14, 15: // PaintTranslate / PaintVarTranslate
		if off+8 > len(d) {
			return 0, matrix{}, false
		}
		child = off + be24(d, off+1)
		dx := float64(int16(be16(d, off+4)))
		dy := float64(int16(be16(d, off+6)))
		return child, matrix{1, 0, 0, 1, dx, dy}, true
	case 16, 17: // PaintScale / PaintVarScale
		if off+8 > len(d) {
			return 0, matrix{}, false
		}
		child = off + be24(d, off+1)
		sx, sy := f2dot14(d, off+4), f2dot14(d, off+6)
		return child, matrix{sx, 0, 0, sy, 0, 0}, true
	case 18, 19: // PaintScaleAroundCenter / PaintVarScaleAroundCenter
		if off+12 > len(d) {
			return 0, matrix{}, false
		}
		child = off + be24(d, off+1)
		sx, sy := f2dot14(d, off+4), f2dot14(d, off+6)
		cx, cy := float64(int16(be16(d, off+8))), float64(int16(be16(d, off+10)))
		return child, matrix{sx, 0, 0, sy, cx - sx*cx, cy - sy*cy}, true
	case 20, 21: // PaintScaleUniform / PaintVarScaleUniform
		if off+6 > len(d) {
			return 0, matrix{}, false
		}
		child = off + be24(d, off+1)
		s := f2dot14(d, off+4)
		return child, matrix{s, 0, 0, s, 0, 0}, true
	case 22, 23: // PaintScaleUniformAroundCenter / PaintVarScaleUniformAroundCenter
		if off+10 > len(d) {
			return 0, matrix{}, false
		}
		child = off + be24(d, off+1)
		s := f2dot14(d, off+4)
		cx, cy := float64(int16(be16(d, off+6))), float64(int16(be16(d, off+8)))
		return child, matrix{s, 0, 0, s, cx - s*cx, cy - s*cy}, true
	case 24, 25: // PaintRotate / PaintVarRotate
		if off+6 > len(d) {
			return 0, matrix{}, false
		}
		child = off + be24(d, off+1)
		rad := f2dot14(d, off+4) * math.Pi
		c, s := math.Cos(rad), math.Sin(rad)
		return child, matrix{c, s, -s, c, 0, 0}, true
	case 26, 27: // PaintRotateAroundCenter / PaintVarRotateAroundCenter
		if off+10 > len(d) {
			return 0, matrix{}, false
		}
		child = off + be24(d, off+1)
		rad := f2dot14(d, off+4) * math.Pi
		cx, cy := float64(int16(be16(d, off+6))), float64(int16(be16(d, off+8)))
		c, s := math.Cos(rad), math.Sin(rad)
		m = matrix{1, 0, 0, 1, -cx, -cy}.mul(matrix{c, s, -s, c, 0, 0}).mul(matrix{1, 0, 0, 1, cx, cy})
		return child, m, true
	case 28, 29: // PaintSkew / PaintVarSkew
		if off+8 > len(d) {
			return 0, matrix{}, false
		}
		child = off + be24(d, off+1)
		tx := math.Tan(-f2dot14(d, off+4) * math.Pi)
		ty := math.Tan(f2dot14(d, off+6) * math.Pi)
		return child, matrix{1, ty, tx, 1, 0, 0}, true
	case 30, 31: // PaintSkewAroundCenter / PaintVarSkewAroundCenter
		if off+12 > len(d) {
			return 0, matrix{}, false
		}
		child = off + be24(d, off+1)
		tx := math.Tan(-f2dot14(d, off+4) * math.Pi)
		ty := math.Tan(f2dot14(d, off+6) * math.Pi)
		cx, cy := float64(int16(be16(d, off+8))), float64(int16(be16(d, off+10)))
		m = matrix{1, 0, 0, 1, -cx, -cy}.mul(matrix{1, ty, tx, 1, 0, 0}).mul(matrix{1, 0, 0, 1, cx, cy})
		return child, m, true
	default:
		return 0, matrix{}, false
	}
}

func colrCompositeToBlend(mode uint8) blendMode {
	switch mode {
	case 14: // COMPOSITE_SCREEN
		return blendScreen
	case 15: // COMPOSITE_OVERLAY
		return blendOverlay
	case 16: // COMPOSITE_DARKEN
		return blendDarken
	case 17: // COMPOSITE_LIGHTEN
		return blendLighten
	case 18: // COMPOSITE_COLOR_DODGE
		return blendColorDodge
	case 19: // COMPOSITE_COLOR_BURN
		return blendColorBurn
	case 20: // COMPOSITE_HARD_LIGHT
		return blendHardLight
	case 21: // COMPOSITE_SOFT_LIGHT
		return blendSoftLight
	case 22: // COMPOSITE_DIFFERENCE
		return blendDifference
	case 23: // COMPOSITE_EXCLUSION
		return blendExclusion
	case 24: // COMPOSITE_MULTIPLY
		return blendMultiply
	case 25: // COMPOSITE_HSL_HUE
		return blendHue
	case 26: // COMPOSITE_HSL_SATURATION
		return blendSaturation
	case 27: // COMPOSITE_HSL_COLOR
		return blendColor
	case 28: // COMPOSITE_HSL_LUMINOSITY
		return blendLuminosity
	default:
		return blendNormal
	}
}

func (f *ttfFont) walkColrV1(off int, curMat matrix, mode blendMode, fg [3]float64, fgAlpha float64, out *[]colrV1Command, onStack map[int]bool, budget *int, depth int) {
	cd := f.colorData
	if cd == nil || off < 0 || off >= len(cd.v1Raw) || depth > 32 || onStack[off] || *budget <= 0 {
		return
	}
	*budget--
	onStack[off] = true
	defer delete(onStack, off)
	d := cd.v1Raw
	fmtByte := d[off]
	switch fmtByte {
	case 1: // PaintColrLayers
		if off+6 > len(d) {
			return
		}
		n := int(d[off+1])
		first := int(be32(d, off+2))
		for i := 0; i < n && first+i < len(cd.v1Layers) && *budget > 0; i++ {
			f.walkColrV1(cd.v1Layers[first+i], curMat, mode, fg, fgAlpha, out, onStack, budget, depth+1)
		}
	case 10: // PaintGlyph
		if off+6 > len(d) {
			return
		}
		paintOff := off + be24(d, off+1)
		gid := be16(d, off+4)
		f.emitColrV1GlyphPaint(gid, curMat, paintOff, curMat, mode, fg, fgAlpha, out, onStack, budget, depth+1)
	case 11: // PaintColrGlyph
		if off+3 > len(d) {
			return
		}
		gid := be16(d, off+1)
		if pOff, ok := cd.v1Bases[gid]; ok {
			f.walkColrV1(pOff, curMat, mode, fg, fgAlpha, out, onStack, budget, depth+1)
		}
	case 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31:
		if child, m, ok := parseColrV1Transform(d, off); ok {
			f.walkColrV1(child, m.mul(curMat), mode, fg, fgAlpha, out, onStack, budget, depth+1)
		}
	case 32: // PaintComposite
		if off+8 > len(d) {
			return
		}
		srcOff := off + be24(d, off+1)
		compMode := d[off+4]
		bgOff := off + be24(d, off+5)
		f.walkColrV1(bgOff, curMat, mode, fg, fgAlpha, out, onStack, budget, depth+1)
		f.walkColrV1(srcOff, curMat, colrCompositeToBlend(compMode), fg, fgAlpha, out, onStack, budget, depth+1)
	}
}

func (f *ttfFont) emitColrV1GlyphPaint(gid uint16, glyphMat matrix, paintOff int, paintMat matrix, mode blendMode, fg [3]float64, fgAlpha float64, out *[]colrV1Command, onStack map[int]bool, budget *int, depth int) {
	cd := f.colorData
	if cd == nil || paintOff < 0 || paintOff >= len(cd.v1Raw) || depth > 32 || onStack[paintOff] || *budget <= 0 {
		return
	}
	*budget--
	onStack[paintOff] = true
	defer delete(onStack, paintOff)
	d := cd.v1Raw
	switch d[paintOff] {
	case 2, 3: // PaintSolid / PaintVarSolid
		if paintOff+5 > len(d) {
			return
		}
		palIdx := be16(d, paintOff+1)
		alpha := f2dot14(d, paintOff+3)
		rgb, a, useFG := f.colrPaletteColor(palIdx, alpha, fg, fgAlpha)
		*out = append(*out, colrV1Command{
			glyphID:   gid,
			glyphMat:  glyphMat,
			paintMat:  paintMat,
			kind:      colrPaintSolid,
			useFG:     useFG,
			rgb:       rgb,
			alpha:     a,
			blendMode: mode,
		})
	case 4, 5: // PaintLinearGradient / PaintVarLinearGradient
		if paintOff+16 > len(d) {
			return
		}
		clOff := paintOff + be24(d, paintOff+1)
		extend, stops := f.parseColrColorLine(clOff, d[paintOff] == 5, fg, fgAlpha)
		if len(stops) == 0 {
			return
		}
		*out = append(*out, colrV1Command{
			glyphID:   gid,
			glyphMat:  glyphMat,
			paintMat:  paintMat,
			kind:      colrPaintLinearGrad,
			extend:    extend,
			stops:     stops,
			x0:        float64(int16(be16(d, paintOff+4))),
			y0:        float64(int16(be16(d, paintOff+6))),
			x1:        float64(int16(be16(d, paintOff+8))),
			y1:        float64(int16(be16(d, paintOff+10))),
			x2:        float64(int16(be16(d, paintOff+12))),
			y2:        float64(int16(be16(d, paintOff+14))),
			blendMode: mode,
		})
	case 6, 7: // PaintRadialGradient / PaintVarRadialGradient
		if paintOff+16 > len(d) {
			return
		}
		clOff := paintOff + be24(d, paintOff+1)
		extend, stops := f.parseColrColorLine(clOff, d[paintOff] == 7, fg, fgAlpha)
		if len(stops) == 0 {
			return
		}
		*out = append(*out, colrV1Command{
			glyphID:   gid,
			glyphMat:  glyphMat,
			paintMat:  paintMat,
			kind:      colrPaintRadialGrad,
			extend:    extend,
			stops:     stops,
			x0:        float64(int16(be16(d, paintOff+4))),
			y0:        float64(int16(be16(d, paintOff+6))),
			r0:        float64(be16(d, paintOff+8)),
			x1:        float64(int16(be16(d, paintOff+10))),
			y1:        float64(int16(be16(d, paintOff+12))),
			r1:        float64(be16(d, paintOff+14)),
			blendMode: mode,
		})
	case 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31:
		// Transform / Translate / Scale / Rotate / Skew nested under PaintGlyph
		if child, m, ok := parseColrV1Transform(d, paintOff); ok {
			f.emitColrV1GlyphPaint(gid, glyphMat, child, m.mul(paintMat), mode, fg, fgAlpha, out, onStack, budget, depth+1)
		}
	}
}

// --- sbix and CBDT/CBLC bitmap colour glyphs ---

func decodeSafeColorPNG(pngData []byte) (image.Image, bool) {
	cfg, err := png.DecodeConfig(bytes.NewReader(pngData))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxColorBitmapDim || cfg.Height > maxColorBitmapDim ||
		int64(cfg.Width)*int64(cfg.Height) > maxColorBitmapPixels {
		return nil, false
	}
	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		return nil, false
	}
	return img, true
}

// colorBitmap extracts a decoded PNG colour bitmap glyph from sbix or
// CBDT/CBLC tables (selecting the highest-resolution strike available).
// Decoded bitmaps (and negative lookups) are cached per glyph ID with strict
// dimension and total-memory caps.
func (f *ttfFont) colorBitmap(gid uint16) (image.Image, bool) {
	if f == nil {
		return nil, false
	}
	if f.bitmapCache != nil {
		f.bitmapCache.mu.Lock()
		entry, found := f.bitmapCache.entries[gid]
		f.bitmapCache.mu.Unlock()
		if found {
			return entry.img, entry.ok
		}
	}
	var img image.Image
	var ok bool
	if pngData, has := f.sbixPNG(gid); has {
		img, ok = decodeSafeColorPNG(pngData)
	}
	if !ok {
		if pngData, has := f.cbdtPNG(gid); has {
			img, ok = decodeSafeColorPNG(pngData)
		}
	}
	if f.bitmapCache != nil {
		var px int64
		if ok && img != nil {
			b := img.Bounds()
			px = int64(b.Dx()) * int64(b.Dy())
		}
		f.bitmapCache.mu.Lock()
		if f.bitmapCache.entries == nil {
			f.bitmapCache.entries = make(map[uint16]colorBitmapEntry)
		}
		if len(f.bitmapCache.entries) < maxColorBitmapCacheCount &&
			f.bitmapCache.pixels+px <= maxColorBitmapCachePixels {
			f.bitmapCache.entries[gid] = colorBitmapEntry{img: img, ok: ok}
			f.bitmapCache.pixels += px
		}
		f.bitmapCache.mu.Unlock()
	}
	return img, ok
}

// sbixPNG extracts PNG bytes for gid from an OpenType sbix table.
func (f *ttfFont) sbixPNG(gid uint16) ([]byte, bool) {
	sbix := f.tables["sbix"]
	if len(sbix) < 8 || int(gid) >= f.numGlyphs {
		return nil, false
	}
	numStrikes := int(be32(sbix, 4))
	if numStrikes <= 0 || numStrikes > 256 || 8+numStrikes*4 > len(sbix) {
		return nil, false
	}
	var best []byte
	bestPPEM := -1
	for s := 0; s < numStrikes; s++ {
		sOff := int(be32(sbix, 8+s*4))
		if sOff+4+(f.numGlyphs+1)*4 > len(sbix) {
			continue
		}
		ppem := int(be16(sbix, sOff))
		gStart := int(be32(sbix, sOff+4+int(gid)*4))
		gEnd := int(be32(sbix, sOff+4+(int(gid)+1)*4))
		if gEnd <= gStart+8 || sOff+gEnd > len(sbix) {
			continue
		}
		rec := sbix[sOff+gStart : sOff+gEnd]
		if string(rec[4:8]) == "png " && ppem >= bestPPEM {
			bestPPEM = ppem
			best = rec[8:]
		}
	}
	return best, len(best) > 0
}

// parseCBLCIndex parses OpenType CBLC BitmapSize strikes once into a compact,
// deduplicated, sorted index so per-glyph CBDT lookup is O(log N) and immune
// to aliased IndexSubTableArray quadratic CPU DoS.
func parseCBLCIndex(cblc []byte) *otCBLCIndex {
	if len(cblc) < 8 {
		return nil
	}
	numSizes := int(be32(cblc, 4))
	if numSizes <= 0 || numSizes > 256 || 8+numSizes*48 > len(cblc) {
		return nil
	}
	// Deduplicate aliased (arrOff, numSub) strikes, keeping the highest ppem.
	type strikeKey struct {
		arrOff int
		numSub int
	}
	type rawStrike struct {
		arrOff  int
		numSub  int
		ppem    int
		origIdx int
	}
	dedup := make(map[strikeKey]rawStrike, numSizes)
	for s := 0; s < numSizes; s++ {
		szOff := 8 + s*48
		arrOff := int(be32(cblc, szOff))
		numSub := int(be32(cblc, szOff+8))
		ppem := int(cblc[szOff+44])
		if numSub <= 0 || arrOff < 0 || arrOff > len(cblc) || (len(cblc)-arrOff)/8 < numSub {
			continue
		}
		k := strikeKey{arrOff: arrOff, numSub: numSub}
		if prev, ok := dedup[k]; !ok || ppem >= prev.ppem {
			dedup[k] = rawStrike{arrOff: arrOff, numSub: numSub, ppem: ppem, origIdx: s}
		}
	}
	rawList := make([]rawStrike, 0, len(dedup))
	for _, st := range dedup {
		rawList = append(rawList, st)
	}
	// Process highest-resolution strikes first so the first match wins.
	sort.Slice(rawList, func(i, j int) bool {
		if rawList[i].ppem != rawList[j].ppem {
			return rawList[i].ppem > rawList[j].ppem
		}
		return rawList[i].origIdx > rawList[j].origIdx
	})

	budget := maxCBLCSubtables
	var strikes []cblcStrike
	for _, rs := range rawList {
		if budget <= 0 {
			break
		}
		var subs []cblcSubRange
		seenSub := make(map[cblcSubRange]bool)
		for i := 0; i < rs.numSub && budget > 0; i++ {
			budget--
			rec := rs.arrOff + i*8
			firstGID := be16(cblc, rec)
			lastGID := be16(cblc, rec+2)
			if lastGID < firstGID {
				continue
			}
			subOff := rs.arrOff + int(be32(cblc, rec+4))
			if subOff < 0 || subOff+8 > len(cblc) {
				continue
			}
			idxFmt := be16(cblc, subOff)
			imgFmt := be16(cblc, subOff+2)
			if (idxFmt != 1 && idxFmt != 2 && idxFmt != 3) || (imgFmt != 17 && imgFmt != 18 && imgFmt != 19) {
				continue
			}
			sr := cblcSubRange{firstGID: firstGID, lastGID: lastGID, subOff: subOff}
			if seenSub[sr] {
				continue
			}
			seenSub[sr] = true
			subs = append(subs, sr)
		}
		if len(subs) == 0 {
			continue
		}
		sort.SliceStable(subs, func(i, j int) bool {
			return subs[i].firstGID < subs[j].firstGID
		})
		overlapping := false
		for i := 1; i < len(subs); i++ {
			if subs[i].firstGID <= subs[i-1].lastGID {
				overlapping = true
				break
			}
		}
		strikes = append(strikes, cblcStrike{
			ppem:        rs.ppem,
			origIdx:     rs.origIdx,
			subs:        subs,
			overlapping: overlapping,
		})
	}
	return &otCBLCIndex{strikes: strikes}
}

func extractCBDTSubtablePNG(cblc, cbdt []byte, sr cblcSubRange, gid uint16) ([]byte, bool) {
	subOff := sr.subOff
	idxFmt := be16(cblc, subOff)
	imgFmt := be16(cblc, subOff+2)
	imgDataOff := int(be32(cblc, subOff+4))
	idx := int(gid - sr.firstGID)
	var start, end int
	switch idxFmt {
	case 1: // 32-bit offsets
		if subOff+8+(idx+2)*4 > len(cblc) {
			return nil, false
		}
		start = int(be32(cblc, subOff+8+idx*4))
		end = int(be32(cblc, subOff+8+(idx+1)*4))
	case 2: // constant size
		if subOff+20 > len(cblc) {
			return nil, false
		}
		imgSize := int(be32(cblc, subOff+8))
		start = idx * imgSize
		end = start + imgSize
	case 3: // 16-bit offsets
		if subOff+8+(idx+2)*2 > len(cblc) {
			return nil, false
		}
		start = int(be16(cblc, subOff+8+idx*2))
		end = int(be16(cblc, subOff+8+(idx+1)*2))
	default:
		return nil, false
	}
	if end <= start || imgDataOff < 0 || imgDataOff+end > len(cbdt) {
		return nil, false
	}
	blob := cbdt[imgDataOff+start : imgDataOff+end]
	var hdr int
	switch imgFmt {
	case 17: // SmallGlyphMetrics (5) + uint32 dataLen + PNG
		hdr = 5
	case 18: // BigGlyphMetrics (8) + uint32 dataLen + PNG
		hdr = 8
	case 19: // uint32 dataLen + PNG
		hdr = 0
	default:
		return nil, false
	}
	if hdr+4 > len(blob) {
		return nil, false
	}
	dataLen := int(be32(blob, hdr))
	if dataLen <= 0 || hdr+4+dataLen > len(blob) {
		return nil, false
	}
	return blob[hdr+4 : hdr+4+dataLen], true
}

// cbdtPNG extracts PNG bytes for gid from OpenType CBLC + CBDT tables
// (bitmap image formats 17, 18, 19; index subtable formats 1, 2, 3).
func (f *ttfFont) cbdtPNG(gid uint16) ([]byte, bool) {
	cblc := f.tables["CBLC"]
	cbdt := f.tables["CBDT"]
	if len(cblc) < 8 || len(cbdt) < 4 {
		return nil, false
	}
	idx := f.cblcIndex
	if idx == nil {
		idx = parseCBLCIndex(cblc)
		if idx == nil {
			return nil, false
		}
	}
	for _, st := range idx.strikes {
		if !st.overlapping {
			// Binary search for the last subrange with firstGID <= gid.
			pos := sort.Search(len(st.subs), func(i int) bool {
				return st.subs[i].firstGID > gid
			}) - 1
			if pos >= 0 && gid <= st.subs[pos].lastGID {
				if data, ok := extractCBDTSubtablePNG(cblc, cbdt, st.subs[pos], gid); ok {
					return data, true
				}
			}
			continue
		}
		for _, sr := range st.subs {
			if gid < sr.firstGID {
				break
			}
			if gid > sr.lastGID {
				continue
			}
			if data, ok := extractCBDTSubtablePNG(cblc, cbdt, sr, gid); ok {
				return data, true
			}
		}
	}
	return nil, false
}

// --- OpenType Variable Font Metric Tables (HVAR, VVAR, MVAR) ---

type otVarDataTable struct {
	regionIndexes []int
	rows          [][]int32 // optional pre-materialized rows (left nil by parseItemVarStore)
	itemCount     int
	shortCount    int
	longWords     bool
	rowBytes      int
	dataOff       int // byte offset into store.buf where delta rows start
}

type otItemVarStore struct {
	buf       []byte
	axisCount int
	regions   [][]cff2AxisRegion
	data      []otVarDataTable
}

func parseItemVarStore(buf []byte, off int) *otItemVarStore {
	if off < 0 || off+8 > len(buf) || be16(buf, off) != 1 {
		return nil
	}
	regListOff := off + int(be32(buf, off+2))
	dataCount := int(be16(buf, off+6))
	if regListOff < 0 || regListOff+4 > len(buf) || off+8+dataCount*4 > len(buf) {
		return nil
	}
	axisCount := int(be16(buf, regListOff))
	regCount := int(be16(buf, regListOff+2))
	if axisCount <= 0 || axisCount > 64 || regCount < 0 || (len(buf)-regListOff-4)/(axisCount*6) < regCount {
		return nil
	}
	regions := make([][]cff2AxisRegion, regCount)
	rp := regListOff + 4
	for r := 0; r < regCount; r++ {
		axes := make([]cff2AxisRegion, axisCount)
		for a := 0; a < axisCount; a++ {
			axes[a] = cff2AxisRegion{
				start: f2dot14(buf, rp),
				peak:  f2dot14(buf, rp+2),
				end:   f2dot14(buf, rp+4),
			}
			rp += 6
		}
		regions[r] = axes
	}
	tables := make([]otVarDataTable, dataCount)
	seen := make(map[int]otVarDataTable)
	regIdxBudget := maxItemVarStoreRegionIdxs
	for i := 0; i < dataCount; i++ {
		rel := int(be32(buf, off+8+i*4))
		if rel == 0 {
			continue
		}
		dOff := off + rel
		if prev, ok := seen[dOff]; ok {
			tables[i] = prev
			continue
		}
		if dOff < 0 || dOff+6 > len(buf) {
			seen[dOff] = otVarDataTable{}
			continue
		}
		itemCount := int(be16(buf, dOff))
		wordDeltaCount := be16(buf, dOff+2)
		longWords := wordDeltaCount&0x8000 != 0
		shortCount := int(wordDeltaCount & 0x7FFF)
		regIdxCount := int(be16(buf, dOff+4))
		if itemCount == 0 || regIdxCount == 0 || shortCount > regIdxCount || dOff+6+regIdxCount*2 > len(buf) {
			seen[dOff] = otVarDataTable{}
			continue
		}
		if regIdxCount > regIdxBudget {
			seen[dOff] = otVarDataTable{}
			continue
		}
		p := dOff + 6 + regIdxCount*2
		var rowBytes int
		if longWords {
			rowBytes = shortCount*4 + (regIdxCount-shortCount)*2
		} else {
			rowBytes = shortCount*2 + (regIdxCount - shortCount)
		}
		if rowBytes <= 0 || (len(buf)-p)/rowBytes < itemCount {
			seen[dOff] = otVarDataTable{}
			continue
		}
		regIdxBudget -= regIdxCount
		regIdxs := make([]int, regIdxCount)
		for k := 0; k < regIdxCount; k++ {
			regIdxs[k] = int(be16(buf, dOff+6+k*2))
		}
		dt := otVarDataTable{
			regionIndexes: regIdxs,
			itemCount:     itemCount,
			shortCount:    shortCount,
			longWords:     longWords,
			rowBytes:      rowBytes,
			dataOff:       p,
		}
		seen[dOff] = dt
		tables[i] = dt
	}
	return &otItemVarStore{buf: buf, axisCount: axisCount, regions: regions, data: tables}
}

func (vs *otItemVarStore) evalDelta(outer, inner int, coords []float64) float64 {
	if vs == nil || outer < 0 || outer >= len(vs.data) {
		return 0
	}
	dt := &vs.data[outer]
	if len(dt.regionIndexes) == 0 {
		return 0
	}
	regionScalar := func(rIdx int) float64 {
		if rIdx < 0 || rIdx >= len(vs.regions) {
			return 0
		}
		scalar := 1.0
		for a, reg := range vs.regions[rIdx] {
			c := 0.0
			if a < len(coords) {
				c = coords[a]
			}
			if reg.peak == 0 || reg.start > reg.peak || reg.peak > reg.end || (reg.start < 0 && reg.end > 0) {
				continue
			}
			if c < reg.start || c > reg.end {
				return 0
			}
			if c == reg.peak {
				continue
			}
			if c < reg.peak {
				scalar *= (c - reg.start) / (reg.peak - reg.start)
			} else {
				scalar *= (reg.end - c) / (reg.end - reg.peak)
			}
		}
		return scalar
	}
	if len(dt.rows) > 0 {
		if inner < 0 || inner >= len(dt.rows) {
			return 0
		}
		row := dt.rows[inner]
		var total float64
		for k, rIdx := range dt.regionIndexes {
			if k >= len(row) || row[k] == 0 {
				continue
			}
			total += float64(row[k]) * regionScalar(rIdx)
		}
		return total
	}
	if inner < 0 || inner >= dt.itemCount {
		return 0
	}
	p := dt.dataOff + inner*dt.rowBytes
	if p < 0 || p+dt.rowBytes > len(vs.buf) {
		return 0
	}
	var total float64
	for k, rIdx := range dt.regionIndexes {
		var val int32
		if dt.longWords {
			if k < dt.shortCount {
				val = int32(be32(vs.buf, p))
				p += 4
			} else {
				val = int32(int16(be16(vs.buf, p)))
				p += 2
			}
		} else {
			if k < dt.shortCount {
				val = int32(int16(be16(vs.buf, p)))
				p += 2
			} else {
				val = int32(int8(vs.buf[p]))
				p++
			}
		}
		if val == 0 {
			continue
		}
		total += float64(val) * regionScalar(rIdx)
	}
	return total
}

func lookupDeltaSetIndexMap(buf []byte, off int, gid uint16) (outer, inner int, ok bool) {
	if off <= 0 || off+4 > len(buf) {
		return 0, int(gid), true
	}
	format := buf[off]
	entryFmt := buf[off+1]
	innerBits := uint((entryFmt & 0x0F) + 1)
	entrySize := int(((entryFmt & 0x30) >> 4) + 1)
	var mapCount int
	var dataOff int
	switch format {
	case 0:
		mapCount = int(be16(buf, off+2))
		dataOff = off + 4
	case 1:
		if off+6 > len(buf) {
			return 0, 0, false
		}
		mapCount = int(be32(buf, off+2))
		dataOff = off + 6
	default:
		return 0, 0, false
	}
	if mapCount <= 0 || dataOff+mapCount*entrySize > len(buf) {
		return 0, 0, false
	}
	idx := int(gid)
	if idx >= mapCount {
		idx = mapCount - 1
	}
	p := dataOff + idx*entrySize
	var raw uint32
	for i := 0; i < entrySize; i++ {
		raw = (raw << 8) | uint32(buf[p+i])
	}
	mask := uint32((1 << innerBits) - 1)
	return int(raw >> innerBits), int(raw & mask), true
}

func (f *ttfFont) getHVARStore() *otItemVarStore {
	if f == nil || f.varData == nil {
		return nil
	}
	if f.varData.hvarParsed {
		return f.varData.hvarStore
	}
	f.varData.hvarParsed = true
	hvar := f.tables["HVAR"]
	if len(hvar) < 20 || be16(hvar, 0) != 1 {
		return nil
	}
	f.varData.hvarStore = parseItemVarStore(hvar, int(be32(hvar, 4)))
	return f.varData.hvarStore
}

func (f *ttfFont) getVVARStore() *otItemVarStore {
	if f == nil || f.varData == nil {
		return nil
	}
	if f.varData.vvarParsed {
		return f.varData.vvarStore
	}
	f.varData.vvarParsed = true
	vvar := f.tables["VVAR"]
	if len(vvar) < 20 || be16(vvar, 0) != 1 {
		return nil
	}
	f.varData.vvarStore = parseItemVarStore(vvar, int(be32(vvar, 4)))
	return f.varData.vvarStore
}

func (f *ttfFont) getMVARStore() *otItemVarStore {
	if f == nil || f.varData == nil {
		return nil
	}
	if f.varData.mvarParsed {
		return f.varData.mvarStore
	}
	f.varData.mvarParsed = true
	mvar := f.tables["MVAR"]
	if len(mvar) < 12 || be16(mvar, 0) != 1 {
		return nil
	}
	f.varData.mvarStore = parseItemVarStore(mvar, int(be16(mvar, 10)))
	return f.varData.mvarStore
}

func (f *ttfFont) hvarAdvanceDelta(gid uint16) float64 {
	if !f.hasActiveVariations() {
		return 0
	}
	hvar := f.tables["HVAR"]
	if len(hvar) < 20 || be16(hvar, 0) != 1 {
		return 0
	}
	advMapOff := int(be32(hvar, 8))
	vs := f.getHVARStore()
	if vs == nil {
		return 0
	}
	outer, inner, ok := lookupDeltaSetIndexMap(hvar, advMapOff, gid)
	if !ok {
		return 0
	}
	return vs.evalDelta(outer, inner, f.varData.varCoords)
}

func (f *ttfFont) vvarAdvanceDelta(gid uint16) float64 {
	if !f.hasActiveVariations() {
		return 0
	}
	vvar := f.tables["VVAR"]
	if len(vvar) < 20 || be16(vvar, 0) != 1 {
		return 0
	}
	advMapOff := int(be32(vvar, 8))
	vs := f.getVVARStore()
	if vs == nil {
		return 0
	}
	outer, inner, ok := lookupDeltaSetIndexMap(vvar, advMapOff, gid)
	if !ok {
		return 0
	}
	return vs.evalDelta(outer, inner, f.varData.varCoords)
}

func (f *ttfFont) mvarMetricDelta(tag string) float64 {
	if !f.hasActiveVariations() || len(tag) != 4 {
		return 0
	}
	mvar := f.tables["MVAR"]
	if len(mvar) < 12 || be16(mvar, 0) != 1 {
		return 0
	}
	recSize := int(be16(mvar, 6))
	recCount := int(be16(mvar, 8))
	if recSize < 8 || 12+recCount*recSize > len(mvar) {
		return 0
	}
	vs := f.getMVARStore()
	if vs == nil {
		return 0
	}
	for i := 0; i < recCount; i++ {
		p := 12 + i*recSize
		if string(mvar[p:p+4]) == tag {
			outer := int(be16(mvar, p+4))
			inner := int(be16(mvar, p+6))
			return vs.evalDelta(outer, inner, f.varData.varCoords)
		}
	}
	return 0
}
