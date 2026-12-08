package gopdf

import (
	"bytes"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf16"
)

// Graphics writing parity (ISO 32000-1 §8.6.6, §8.7.3, §9.6.5, §11.3–11.4):
// blend modes, transparency groups, tiling patterns, CMYK and spot/separation
// colours, and Type 3 font authoring.

// --- Blend Modes (§11.3.5) ---

// BlendMode names a PDF transparency blend mode for Page.SetBlendMode.
type BlendMode string

const (
	BlendNormal     BlendMode = "Normal"
	BlendMultiply   BlendMode = "Multiply"
	BlendScreen     BlendMode = "Screen"
	BlendOverlay    BlendMode = "Overlay"
	BlendDarken     BlendMode = "Darken"
	BlendLighten    BlendMode = "Lighten"
	BlendColorDodge BlendMode = "ColorDodge"
	BlendColorBurn  BlendMode = "ColorBurn"
	BlendHardLight  BlendMode = "HardLight"
	BlendSoftLight  BlendMode = "SoftLight"
	BlendDifference BlendMode = "Difference"
	BlendExclusion  BlendMode = "Exclusion"
	BlendHue        BlendMode = "Hue"
	BlendSaturation BlendMode = "Saturation"
	BlendColor      BlendMode = "Color"
	BlendLuminosity BlendMode = "Luminosity"
)

// SetBlendMode sets the transparency blend mode (/BM) in the graphics state.
// Use between Push and Pop to keep the effect scoped.
func (p *Page) SetBlendMode(mode BlendMode) {
	if mode == "" {
		mode = BlendNormal
	}
	p.state.blend = mode
	idx := p.doc.addExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
	})
	p.op("/%s gs", p.resName("GS", idx+1))
}

// SetBlackPointCompensation sets PDF 2.0 /UseBlackPtComp ("ON", "OFF", or
// "Default") in the graphics state (ISO 32000-2 §8.6.5.9).
func (p *Page) SetBlackPointCompensation(mode string) {
	p.state.blackPtComp = mode
	idx := p.doc.addExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
	})
	p.op("/%s gs", p.resName("GS", idx+1))
}

func (g gstate) fillAlphaVal() float64 {
	if g.hasAlpha {
		return g.fillAlpha
	}
	return 1
}

func (g gstate) strokeAlphaVal() float64 {
	if g.hasAlpha {
		return g.strokeAlpha
	}
	return 1
}

// --- Transparency Groups (§11.4) ---

type pendingGroup struct {
	buf       bytes.Buffer
	state     gstate
	stack     []gstate
	resPrefix string
	mcAFStart int
	isolated  bool
	knockout  bool
}

// BeginGroup begins capturing drawing commands into a PDF transparency group
// Form XObject (/Group << /S /Transparency /I isolated /K knockout >>).
// Call EndGroup to finalize and paint the group onto the page.
func (p *Page) BeginGroup(isolated, knockout bool) {
	p.groupStack = append(p.groupStack, pendingGroup{
		buf:       p.buf,
		state:     p.state,
		stack:     p.stack,
		resPrefix: p.resPrefix,
		mcAFStart: len(p.mcAFProps),
		isolated:  isolated,
		knockout:  knockout,
	})
	p.buf = bytes.Buffer{}
	p.state = newGstate()
	p.stack = nil
	// The transparency group Form XObject has its own isolated /Resources
	// namespace, so operators inside it use unprefixed names matching
	// subResourceDictObj.
	p.resPrefix = ""
}

// EndGroup closes the innermost BeginGroup, registers the Form XObject with
// its transparency group dictionary, and invokes it on the parent page.
func (p *Page) EndGroup() {
	n := len(p.groupStack)
	if n == 0 {
		return
	}
	saved := p.groupStack[n-1]
	p.groupStack = p.groupStack[:n-1]
	content := append([]byte(nil), p.buf.Bytes()...)
	p.buf = saved.buf
	p.state = saved.state
	p.stack = saved.stack
	p.resPrefix = saved.resPrefix

	var groupAF []mcAFProp
	if len(p.mcAFProps) > saved.mcAFStart {
		groupAF = append([]mcAFProp(nil), p.mcAFProps[saved.mcAFStart:]...)
	}

	xo := &formXObject{
		bbox: [4]float64{0, 0, p.w, p.h},
		group: Dict{
			"Type": Name("Group"),
			"S":    Name("Transparency"),
			"CS":   Name("DeviceRGB"),
			"I":    saved.isolated,
			"K":    saved.knockout,
		},
		content:         content,
		useDocResources: true,
		maxPattern:      len(p.doc.patterns),
		mcAFProps:       groupAF,
	}
	idx := len(p.doc.xobjects)
	p.doc.xobjects = append(p.doc.xobjects, xo)
	p.op("/%s Do", p.resName("X", idx+1))
}

// --- Tiling Patterns (§8.7.3) ---

// TilingPattern is a repeating vector cell created via Document.NewTilingPattern
// or Document.NewUncoloredTilingPattern.
type TilingPattern struct {
	doc       *Document
	index     int
	w, h      float64
	content   []byte
	uncolored bool       // PaintType 2 (ISO 32000-1 §8.7.3.3)
	csIdx     int        // index into d.customCS for [/Pattern /DeviceRGB]
	maxXObj   int        // XObjects created before/during draw (enables groups inside patterns)
	mcAFProps []mcAFProp // marked-content /AF properties created inside draw
	mcAFRefs  []rawRef   // resolved rawRefs built during serialization
}

// NewTilingPattern defines a colored repeating tiling pattern of size (w, h)
// points (PaintType 1). The draw callback receives a scratch Page sized (w, h)
// in standard top-left coordinates.
func (d *Document) NewTilingPattern(w, h float64, draw func(*Page)) *TilingPattern {
	return d.newTilingPattern(w, h, false, draw)
}

// NewUncoloredTilingPattern defines an uncolored (PaintType 2, ISO 32000-1
// §8.7.3.3) repeating tiling pattern whose geometry inherits the colour supplied
// to Page.SetFillUncoloredPattern or Page.SetStrokeUncoloredPattern.
// Inside draw, emit geometry without colour operators (e.g. Rect, Circle, Line).
func (d *Document) NewUncoloredTilingPattern(w, h float64, draw func(*Page)) *TilingPattern {
	return d.newTilingPattern(w, h, true, draw)
}

func (d *Document) newTilingPattern(w, h float64, uncolored bool, draw func(*Page)) *TilingPattern {
	if w <= 0 {
		w = 10
	}
	if h <= 0 {
		h = 10
	}
	cell := &Page{doc: d, w: w, h: h, state: newGstate()}
	if draw != nil {
		draw(cell)
	}
	pat := &TilingPattern{
		doc:       d,
		index:     len(d.patterns),
		w:         w,
		h:         h,
		content:   append([]byte(nil), cell.buf.Bytes()...),
		uncolored: uncolored,
		csIdx:     -1,
		maxXObj:   len(d.xobjects),
		mcAFProps: append([]mcAFProp(nil), cell.mcAFProps...),
	}
	if uncolored {
		cs := d.addCustomColorSpace(3, Array{Name("Pattern"), Name("DeviceRGB")})
		pat.csIdx = cs.index
	}
	d.patterns = append(d.patterns, pat)
	return pat
}

// SetFillPattern sets the fill colour space to /Pattern using a colored pat.
func (p *Page) SetFillPattern(pat *TilingPattern) {
	if pat == nil {
		return
	}
	p.state.fill = nil
	p.op("/Pattern cs /%s scn", p.resName("P", pat.index+1))
}

// SetStrokePattern sets the stroke colour space to /Pattern using a colored pat.
func (p *Page) SetStrokePattern(pat *TilingPattern) {
	if pat == nil {
		return
	}
	p.state.stroke = nil
	p.op("/Pattern CS /%s SCN", p.resName("P", pat.index+1))
}

// SetFillUncoloredPattern selects an uncolored (/PaintType 2) tiling pattern
// painted in colour c.
func (p *Page) SetFillUncoloredPattern(pat *TilingPattern, c Color) {
	if pat == nil || !pat.uncolored || pat.csIdx < 0 {
		return
	}
	p.state.fill = nil
	p.op("/%s cs %s /%s scn", p.resName("CCS", pat.csIdx+1), c.components(), p.resName("P", pat.index+1))
}

// SetStrokeUncoloredPattern selects an uncolored (/PaintType 2) tiling pattern
// stroked in colour c.
func (p *Page) SetStrokeUncoloredPattern(pat *TilingPattern, c Color) {
	if pat == nil || !pat.uncolored || pat.csIdx < 0 {
		return
	}
	p.state.stroke = nil
	p.op("/%s CS %s /%s SCN", p.resName("CCS", pat.csIdx+1), c.components(), p.resName("P", pat.index+1))
}

// --- CMYK & Spot/Separation Colours (§8.6.4, §8.6.6.4) ---

// SetFillCMYK sets the fill colour in DeviceCMYK (components in 0..1).
func (p *Page) SetFillCMYK(c, m, y, k float64) {
	p.state.fill = nil
	p.op("%s %s %s %s k", fl(clamp01(c)), fl(clamp01(m)), fl(clamp01(y)), fl(clamp01(k)))
}

// SetStrokeCMYK sets the stroke colour in DeviceCMYK (components in 0..1).
func (p *Page) SetStrokeCMYK(c, m, y, k float64) {
	p.state.stroke = nil
	p.op("%s %s %s %s K", fl(clamp01(c)), fl(clamp01(m)), fl(clamp01(y)), fl(clamp01(k)))
}

// SpotColor is a named Separation colour space with a DeviceCMYK fallback,
// created via Document.DefineSpotColor.
type SpotColor struct {
	doc      *Document
	index    int
	name     string
	fallback [4]float64
}

// DefineSpotColor registers a /Separation colour space named name (for example
// "PANTONE 185 C") using fallbackCMYK as its alternate DeviceCMYK tint color.
func (d *Document) DefineSpotColor(name string, fallbackCMYK [4]float64) *SpotColor {
	if name == "" {
		name = "Spot"
	}
	sc := &SpotColor{
		doc:   d,
		index: len(d.spotColors),
		name:  name,
		fallback: [4]float64{
			clamp01(fallbackCMYK[0]), clamp01(fallbackCMYK[1]),
			clamp01(fallbackCMYK[2]), clamp01(fallbackCMYK[3]),
		},
	}
	d.spotColors = append(d.spotColors, sc)
	return sc
}

// SetFillSpot sets the fill colour to a tint (0..1) of the spot colour sc.
func (p *Page) SetFillSpot(sc *SpotColor, tint float64) {
	if sc == nil {
		return
	}
	p.state.fill = nil
	p.op("/%s cs %s scn", p.resName("CS", sc.index+1), fl(clamp01(tint)))
}

// SetStrokeSpot sets the stroke colour to a tint (0..1) of the spot colour sc.
func (p *Page) SetStrokeSpot(sc *SpotColor, tint float64) {
	if sc == nil {
		return
	}
	p.state.stroke = nil
	p.op("/%s CS %s SCN", p.resName("CS", sc.index+1), fl(clamp01(tint)))
}

// --- Type 3 Font Authoring (§9.6.5) ---

type type3Glyph struct {
	r       rune
	code    byte
	name    string
	width   float64
	colored bool // true => d0 (glyph owns color), false => d1 (inherits fill color)
	stream  []byte
}

// Type3Font builds a custom PDF Type 3 vector font whose glyphs are authored
// with normal Page drawing commands and usable with Page.SetFont / Page.Text.
type Type3Font struct {
	doc        *Document
	font       *Font
	unitsPerEm float64
	glyphs     map[rune]*type3Glyph
	order      []*type3Glyph
	nextCode   int
}

// NewType3Font creates a custom Type 3 font on the document. unitsPerEm sets
// the glyph coordinate square (commonly 1000). Call AddGlyph or AddMaskGlyph
// to define glyphs, then pass t3.Font() to Page.SetFont.
func (d *Document) NewType3Font(name string, unitsPerEm float64) *Type3Font {
	if name == "" {
		name = "CustomType3"
	}
	if math.IsNaN(unitsPerEm) || math.IsInf(unitsPerEm, 0) || unitsPerEm <= 0 {
		unitsPerEm = 1000
	}
	t3 := &Type3Font{
		doc:        d,
		unitsPerEm: unitsPerEm,
		glyphs:     make(map[rune]*type3Glyph),
		nextCode:   1,
	}
	t3.font = &Font{
		name:         name,
		defaultWidth: int16(unitsPerEm * 0.6),
		type3:        t3,
	}
	return t3
}

// Font returns the *Font handle to pass to Page.SetFont.
func (t *Type3Font) Font() *Font { return t.font }

// AddGlyph defines a coloured (d0) glyph for rune r with advance width (in
// glyph units) drawn by draw on a scratch Page sized (unitsPerEm, unitsPerEm).
func (t *Type3Font) AddGlyph(r rune, width float64, draw func(*Page)) {
	t.addGlyph(r, width, true, draw)
}

// AddMaskGlyph defines an uncoloured (d1) glyph for rune r that inherits the
// active fill colour wherever it is painted.
func (t *Type3Font) AddMaskGlyph(r rune, width float64, draw func(*Page)) {
	t.addGlyph(r, width, false, draw)
}

func (t *Type3Font) addGlyph(r rune, width float64, colored bool, draw func(*Page)) {
	existing, isUpdate := t.glyphs[r]
	if !isUpdate && t.nextCode > 255 {
		return
	}
	scratch := &Page{doc: t.doc, w: t.unitsPerEm, h: t.unitsPerEm, state: newGstate()}
	if draw != nil {
		draw(scratch)
	}
	var proc bytes.Buffer
	if colored {
		fmt.Fprintf(&proc, "%s 0 d0\n", fl(width))
	} else {
		fmt.Fprintf(&proc, "%s 0 0 0 %s %s d1\n", fl(width), fl(t.unitsPerEm), fl(t.unitsPerEm))
	}
	proc.Write(scratch.buf.Bytes())

	if isUpdate {
		existing.width = width
		existing.colored = colored
		existing.stream = proc.Bytes()
		return
	}
	code := byte(t.nextCode)
	t.nextCode++
	g := &type3Glyph{
		r:       r,
		code:    code,
		name:    fmt.Sprintf("g%04X", r),
		width:   width,
		colored: colored,
		stream:  proc.Bytes(),
	}
	t.glyphs[r] = g
	t.order = append(t.order, g)
}

func (t *Type3Font) encode(s string) []byte {
	out := make([]byte, 0, len(s))
	for _, r := range s {
		if g, ok := t.glyphs[r]; ok {
			out = append(out, g.code)
		} else {
			out = append(out, 0)
		}
	}
	return out
}

func (t *Type3Font) textWidth(s string, size float64) float64 {
	total := 0.0
	for _, r := range s {
		// A rune with no glyph is written as code 0, the empty /.notdef
		// glyph, whose width in the font is 0: it advances nothing, and
		// the width measured here must agree with what a viewer lays out.
		if g, ok := t.glyphs[r]; ok {
			total += g.width
		}
	}
	return total * size / t.unitsPerEm
}

// buildType3ToUnicode builds a single-byte /ToUnicode CMap mapping each
// Type 3 glyph code back to its Unicode rune so text extraction works cleanly.
func (t *Type3Font) buildType3ToUnicode() []byte {
	var b strings.Builder
	b.WriteString("/CIDInit /ProcSet findresource begin\n")
	b.WriteString("12 dict begin begincmap\n")
	b.WriteString("/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def\n")
	b.WriteString("/CMapName /Type3-UCS def /CMapType 2 def\n")
	b.WriteString("1 begincodespacerange\n<00> <FF>\nendcodespacerange\n")
	sorted := append([]*type3Glyph(nil), t.order...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].code < sorted[j].code })
	for start := 0; start < len(sorted); start += 100 {
		end := start + 100
		if end > len(sorted) {
			end = len(sorted)
		}
		fmt.Fprintf(&b, "%d beginbfchar\n", end-start)
		for _, g := range sorted[start:end] {
			units := utf16.Encode([]rune{g.r})
			fmt.Fprintf(&b, "<%02X> <", g.code)
			for _, u := range units {
				fmt.Fprintf(&b, "%04X", u)
			}
			b.WriteString(">\n")
		}
		b.WriteString("endbfchar\n")
	}
	b.WriteString("endcmap CMapName currentdict /CMap defineresource pop end end\n")
	return []byte(b.String())
}
