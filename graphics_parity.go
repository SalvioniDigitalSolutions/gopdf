package gopdf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
)

// RenderingIntent names a PDF colour rendering intent (ISO 32000-1 §8.6.5.8).
type RenderingIntent string

const (
	IntentAbsoluteColorimetric RenderingIntent = "AbsoluteColorimetric"
	IntentRelativeColorimetric RenderingIntent = "RelativeColorimetric"
	IntentSaturation           RenderingIntent = "Saturation"
	IntentPerceptual           RenderingIntent = "Perceptual"
)

// SetRenderingIntent sets the colour rendering intent via the ri operator
// (ISO 32000-1 §8.6.5.8).
func (p *Page) SetRenderingIntent(intent RenderingIntent) {
	if intent == "" {
		intent = IntentRelativeColorimetric
	}
	var nb strings.Builder
	writeName(&nb, Name(intent))
	p.op("%s ri", nb.String())
}

func (p *Page) emitExtGState(a alphaState) {
	if a.fill == 0 && a.stroke == 0 && !p.state.hasAlpha {
		a.fill, a.stroke = 1, 1
	}
	idx := p.doc.addExtGState(a)
	p.op("/%s gs", p.resName("GS", idx+1))
}

// SetOverprint sets fill/stroke overprint flags (/op, /OP) and overprint mode
// (/OPM: 0 or 1) via ExtGState (ISO 32000-1 §8.6.7, §11.7).
func (p *Page) SetOverprint(fill, stroke bool, mode int) {
	if mode != 0 {
		mode = 1
	}
	p.emitExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
		hasOP:       true,
		opFill:      fill,
		opStroke:    stroke,
		opMode:      mode,
	})
}

// SetFlatness sets the curve-flattening tolerance (0..100, default 1.0) via
// the i operator and ExtGState /FL (ISO 32000-1 §10.6.2).
func (p *Page) SetFlatness(tolerance float64) {
	if tolerance < 0 {
		tolerance = 0
	}
	if tolerance > 100 {
		tolerance = 100
	}
	p.op("%s i", fl(tolerance))
}

// SetSmoothness sets the shading smoothness tolerance (0..1) via ExtGState /SM
// (ISO 32000-1 §10.6.3).
func (p *Page) SetSmoothness(tolerance float64) {
	tolerance = clamp01(tolerance)
	p.emitExtGState(alphaState{
		fill:          p.state.fillAlphaVal(),
		stroke:        p.state.strokeAlphaVal(),
		blend:         p.state.blend,
		blackPtComp:   p.state.blackPtComp,
		hasSmoothness: true,
		smoothness:    tolerance,
	})
}

// SetStrokeAdjustment enables or disables automatic stroke adjustment (/SA)
// via ExtGState (ISO 32000-1 §10.6.5).
func (p *Page) SetStrokeAdjustment(on bool) {
	p.emitExtGState(alphaState{
		fill:         p.state.fillAlphaVal(),
		stroke:       p.state.strokeAlphaVal(),
		blend:        p.state.blend,
		blackPtComp:  p.state.blackPtComp,
		hasStrokeAdj: true,
		strokeAdj:    on,
	})
}

// SetTransferGamma sets a scalar exponential transfer function (/TR) in
// ExtGState (ISO 32000-1 §10.4). Passing gamma <= 0 sets /TR /Identity.
func (p *Page) SetTransferGamma(gamma float64) {
	if gamma < 0 {
		gamma = 0
	}
	p.emitExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
		hasTR:       true,
		trGamma:     gamma,
	})
}

// SetBlackGeneration sets a black-generation exponential function (/BG) in
// ExtGState (ISO 32000-1 §10.3.5). Passing gamma <= 0 sets /BG /Identity.
func (p *Page) SetBlackGeneration(gamma float64) {
	if gamma < 0 {
		gamma = 0
	}
	p.emitExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
		hasBG:       true,
		bgGamma:     gamma,
	})
}

// SetUndercolorRemoval sets an undercolor-removal exponential function (/UCR)
// in ExtGState (ISO 32000-1 §10.3.5). Passing gamma <= 0 sets /UCR /Identity.
func (p *Page) SetUndercolorRemoval(gamma float64) {
	if gamma < 0 {
		gamma = 0
	}
	p.emitExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
		hasUCR:      true,
		ucrGamma:    gamma,
	})
}

// SetHalftoneOrigin sets the PDF 2.0 halftone origin (/HTO [x y]) in ExtGState
// (ISO 32000-2 §10.6.4, Table 57).
func (p *Page) SetHalftoneOrigin(x, y float64) {
	p.emitExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
		hasHTO:      true,
		htoX:        x,
		htoY:        y,
	})
}

// SetAlphaIsShape sets the /AIS (alpha source) ExtGState flag (ISO 32000-1
// §11.6.4.4). When true, ca/CA values are interpreted as shape rather than
// opacity during transparency compositing.
func (p *Page) SetAlphaIsShape(ais bool) {
	p.emitExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
		hasAIS:      true,
		ais:         ais,
	})
}

// SetTextKnockout sets the /TK (text knockout) ExtGState flag (ISO 32000-1
// §9.3.8, §11.7.4.4). When true (the PDF default), overlapping glyphs within a
// single text object knock out one another instead of compounding translucency.
func (p *Page) SetTextKnockout(tk bool) {
	p.emitExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
		hasTK:       true,
		tk:          tk,
	})
}

// SetHalftone writes a halftone dictionary or stream (Types 1, 5, 6, 10, 16)
// and activates it via ExtGState /HT (ISO 32000-1 §10.5).
func (p *Page) SetHalftone(ht Halftone) error {
	ref, err := p.doc.registerHalftone(ht, 0)
	if err != nil {
		return err
	}
	p.emitExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
		htRawRef:    int(ref) + 1,
	})
	return nil
}

func (d *Document) registerHalftone(ht Halftone, depth int) (rawRef, error) {
	if depth > 4 {
		return 0, errors.New("gopdf: halftone nesting too deep")
	}
	base := Dict{
		"Type":         Name("Halftone"),
		"HalftoneType": int64(ht.Type),
	}
	if ht.Name != "" {
		base["HalftoneName"] = String(textStringBytes(ht.Name))
	}
	var obj any
	switch ht.Type {
	case 1:
		base["Frequency"] = ht.Frequency
		base["Angle"] = ht.Angle
		sf := ht.SpotFunction
		if sf == "" {
			sf = "SimpleDot"
		}
		base["SpotFunction"] = Name(sf)
		if ht.AccurateScreens {
			base["AccurateScreens"] = true
		}
		obj = base
	case 5:
		if len(ht.Colorants) == 0 {
			return 0, errors.New("gopdf: Type 5 halftone requires at least one colorant")
		}
		for _, k := range sortedStringKeys(ht.Colorants) {
			sub := ht.Colorants[k]
			if sub == nil {
				continue
			}
			subRef, err := d.registerHalftone(*sub, depth+1)
			if err != nil {
				return 0, err
			}
			base[Name(k)] = subRef
		}
		obj = base
	case 6:
		if ht.Width <= 0 || ht.Height <= 0 {
			return 0, errors.New("gopdf: Type 6 halftone requires positive Width and Height")
		}
		base["Width"] = int64(ht.Width)
		base["Height"] = int64(ht.Height)
		obj = &rawStream{dict: base, data: append([]byte(nil), ht.Thresholds...)}
	case 10:
		if ht.XSquare <= 0 || ht.YSquare <= 0 {
			return 0, errors.New("gopdf: Type 10 halftone requires positive XSquare and YSquare")
		}
		base["Xsquare"] = int64(ht.XSquare)
		base["Ysquare"] = int64(ht.YSquare)
		obj = &rawStream{dict: base, data: append([]byte(nil), ht.Thresholds...)}
	case 16:
		if ht.Width <= 0 || ht.Height <= 0 {
			return 0, errors.New("gopdf: Type 16 halftone requires positive Width and Height")
		}
		base["Width"] = int64(ht.Width)
		base["Height"] = int64(ht.Height)
		if ht.Width2 > 0 && ht.Height2 > 0 {
			base["Width2"] = int64(ht.Width2)
			base["Height2"] = int64(ht.Height2)
		}
		obj = &rawStream{dict: base, data: append([]byte(nil), ht.Thresholds...)}
	default:
		return 0, fmt.Errorf("gopdf: unsupported halftone type %d", ht.Type)
	}
	ref := rawRef(len(d.raw))
	d.raw = append(d.raw, obj)
	return ref, nil
}

func sortedStringKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// --- ICCBased Color Spaces (§8.6.5.5) ---

// ICCColorSpace is an embedded ICCBased colour space created via
// Document.DefineICCColorSpace.
type ICCColorSpace struct {
	doc         *Document
	index       int
	nComponents int
	alternate   string
	profile     []byte
}

// DefineICCColorSpace embeds an ICC profile stream and defines an
// [/ICCBased ...] colour space resource (ISO 32000-1 §8.6.5.5). nComponents
// must be 1, 3, or 4. alternate defaults to DeviceGray/DeviceRGB/DeviceCMYK.
func (d *Document) DefineICCColorSpace(profile []byte, nComponents int, alternate string) (*ICCColorSpace, error) {
	if len(profile) == 0 {
		return nil, errors.New("gopdf: ICC profile data must not be empty")
	}
	switch nComponents {
	case 1:
		if alternate == "" {
			alternate = "DeviceGray"
		}
	case 3:
		if alternate == "" {
			alternate = "DeviceRGB"
		}
	case 4:
		if alternate == "" {
			alternate = "DeviceCMYK"
		}
	default:
		return nil, fmt.Errorf("gopdf: ICCBased /N must be 1, 3, or 4 (got %d)", nComponents)
	}
	cs := &ICCColorSpace{
		doc:         d,
		index:       len(d.iccSpaces),
		nComponents: nComponents,
		alternate:   alternate,
		profile:     append([]byte(nil), profile...),
	}
	d.iccSpaces = append(d.iccSpaces, cs)
	return cs, nil
}

// SetFillICC sets the non-stroking colour space to an ICCBased colour space
// and selects the given component values (0..1).
func (p *Page) SetFillICC(cs *ICCColorSpace, components ...float64) {
	if cs == nil || len(components) < cs.nComponents {
		return
	}
	p.state.fill = nil
	var vals []string
	for i := 0; i < cs.nComponents; i++ {
		vals = append(vals, fl(clamp01(components[i])))
	}
	p.op("/%s cs %s scn", p.resName("ICC", cs.index+1), strings.Join(vals, " "))
}

// SetStrokeICC sets the stroking colour space to an ICCBased colour space
// and selects the given component values (0..1).
func (p *Page) SetStrokeICC(cs *ICCColorSpace, components ...float64) {
	if cs == nil || len(components) < cs.nComponents {
		return
	}
	p.state.stroke = nil
	var vals []string
	for i := 0; i < cs.nComponents; i++ {
		vals = append(vals, fl(clamp01(components[i])))
	}
	p.op("/%s CS %s SCN", p.resName("ICC", cs.index+1), strings.Join(vals, " "))
}

// --- Alternate Images (§8.9.5) ---

// AlternateImage describes one entry in an image XObject's /Alternates array
// (ISO 32000-1 §8.9.5, Table 91).
type AlternateImage struct {
	DefaultForPrinting bool
	Image              ImageRef
}

// Alternates returns any alternate images attached to this image XObject
// (ISO 32000-1 §8.9.5).
func (im ImageRef) Alternates() []AlternateImage {
	if im.r == nil || im.stream == nil {
		return nil
	}
	arr, ok := im.r.resolve(im.stream.dict["Alternates"]).(Array)
	if !ok || len(arr) == 0 {
		return nil
	}
	var out []AlternateImage
	for _, entry := range arr {
		d, ok := im.r.resolve(entry).(Dict)
		if !ok {
			continue
		}
		imgRef, _ := d["Image"].(Ref)
		stm, ok := im.r.resolve(d["Image"]).(*rawStream)
		if !ok {
			continue
		}
		defPrint, _ := im.r.resolve(d["DefaultForPrinting"]).(bool)
		alt := ImageRef{
			Page:   im.Page,
			ref:    imgRef,
			stream: stm,
			r:      im.r,
		}
		alt.Width, _ = toInt(im.r.resolve(stm.dict["Width"]))
		alt.Height, _ = toInt(im.r.resolve(stm.dict["Height"]))
		alt.BitsPerComponent, _ = toInt(im.r.resolve(stm.dict["BitsPerComponent"]))
		if cs, ok := im.r.resolve(stm.dict["ColorSpace"]).(Name); ok {
			alt.ColorSpace = string(cs)
		}
		if f, _, err := im.r.filterChain(stm.dict); err == nil && len(f) > 0 {
			alt.Filter = string(f[len(f)-1])
		}
		out = append(out, AlternateImage{
			DefaultForPrinting: defPrint,
			Image:              alt,
		})
	}
	return out
}

type imageAlternate struct {
	imgIndex           int
	defaultForPrinting bool
}

// AddAlternateImage attaches alt as an alternate image (/Alternates, ISO
// 32000-1 §8.9.5) of base (for example, a high-resolution print image paired
// with a screen preview).
func (d *Document) AddAlternateImage(base, alt *Image, defaultForPrinting bool) error {
	if base == nil || alt == nil {
		return errors.New("gopdf: alternate image requires both base and alternate images")
	}
	if base.doc != d || alt.doc != d || base.index < 0 || base.index >= len(d.images) || alt.index < 0 || alt.index >= len(d.images) {
		return errors.New("gopdf: image does not belong to this document")
	}
	if base.index == alt.index {
		return errors.New("gopdf: an image cannot be an alternate of itself")
	}
	d.images[base.index].alternates = append(d.images[base.index].alternates, imageAlternate{
		imgIndex:           alt.index,
		defaultForPrinting: defaultForPrinting,
	})
	return nil
}

// --- Reference XObjects (§8.10.4) ---

// ReferenceXObject describes an external target PDF page referenced by a Form
// XObject's /Ref dictionary (ISO 32000-1 §8.10.4, Table 96).
type ReferenceXObject struct {
	// Name is the XObject resource name on the page (populated when reading).
	Name string
	// File is the referenced external file specification (/F).
	File string
	// PageIndex is the 0-based target page number when /Page is an integer,
	// or -1 when /Page is a page label string.
	PageIndex int
	// PageLabel is the target page label when /Page is a string.
	PageLabel string
	// ID holds the optional two-element file identifier (/ID) of the target file.
	ID [2]string
}

// ReferenceXObjects lists all Reference XObjects (§8.10.4) declared in the
// resources of the 0-based page.
func (r *Reader) ReferenceXObjects(page int) ([]ReferenceXObject, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	res, _ := r.resolve(r.pages[page].resources).(Dict)
	xobjs, _ := r.resolve(res["XObject"]).(Dict)
	if len(xobjs) == 0 {
		return nil, nil
	}
	var out []ReferenceXObject
	for _, k := range sortedKeys(xobjs) {
		stm, ok := r.resolve(xobjs[k]).(*rawStream)
		if !ok || r.resolve(stm.dict["Subtype"]) != Name("Form") {
			continue
		}
		refDict, ok := r.resolve(stm.dict["Ref"]).(Dict)
		if !ok {
			continue
		}
		rx := ReferenceXObject{Name: string(k), PageIndex: -1}
		switch fv := r.resolve(refDict["F"]).(type) {
		case String:
			rx.File = decodeTextString(fv)
		case Dict:
			if uf, ok := r.resolve(fv["UF"]).(String); ok {
				rx.File = decodeTextString(uf)
			} else if fs, ok := r.resolve(fv["F"]).(String); ok {
				rx.File = decodeTextString(fs)
			}
		}
		switch pv := r.resolve(refDict["Page"]).(type) {
		case int64:
			rx.PageIndex = int(pv)
		case String:
			rx.PageLabel = decodeTextString(pv)
		}
		if idArr, ok := r.resolve(refDict["ID"]).(Array); ok && len(idArr) >= 2 {
			if s0, ok := r.resolve(idArr[0]).(String); ok {
				rx.ID[0] = string(s0)
			}
			if s1, ok := r.resolve(idArr[1]).(String); ok {
				rx.ID[1] = string(s1)
			}
		}
		out = append(out, rx)
	}
	return out, nil
}

// AddReferenceXObject creates a Reference XObject Form (ISO 32000-1 §8.10.4)
// pointing at an external PDF page, optionally containing fallback proxy
// drawing commands, and places it at (x, y, w, h) on the page.
func (p *Page) AddReferenceXObject(ref ReferenceXObject, x, y, w, h float64, proxy func(*Page)) error {
	if ref.File == "" {
		return errors.New("gopdf: Reference XObject requires a non-empty File")
	}
	if w <= 0 || h <= 0 {
		return errors.New("gopdf: Reference XObject requires positive width and height")
	}
	refDict := Dict{
		"F": Dict{
			"Type": Name("Filespec"),
			"F":    String(textStringBytes(ref.File)),
			"UF":   String(textStringBytes(ref.File)),
		},
	}
	if ref.PageLabel != "" {
		refDict["Page"] = String(textStringBytes(ref.PageLabel))
	} else {
		idx := ref.PageIndex
		if idx < 0 {
			idx = 0
		}
		refDict["Page"] = int64(idx)
	}
	if ref.ID[0] != "" || ref.ID[1] != "" {
		refDict["ID"] = Array{String(ref.ID[0]), String(ref.ID[1])}
	}
	var content []byte
	var subAF []mcAFProp
	if proxy != nil {
		sub := &Page{doc: p.doc, w: w, h: h, state: newGstate()}
		proxy(sub)
		content = append([]byte(nil), sub.buf.Bytes()...)
		subAF = append([]mcAFProp(nil), sub.mcAFProps...)
	}
	xo := &formXObject{
		bbox:            [4]float64{0, 0, w, h},
		refDict:         refDict,
		content:         content,
		useDocResources: true,
		maxPattern:      len(p.doc.patterns),
		mcAFProps:       subAF,
	}
	idx := len(p.doc.xobjects)
	p.doc.xobjects = append(p.doc.xobjects, xo)
	p.op("q 1 0 0 1 %s %s cm /%s Do Q", fl(x), fl(p.flip(y+h)), p.resName("X", idx+1))
	return nil
}

// --- Function-Based (Type 1) & Triangle Mesh (Type 4) Shadings (§8.7.4) ---

// MeshVertex is one coloured vertex of a free-form Gouraud triangle mesh
// (ISO 32000-1 §8.7.4.5.5, ShadingType 4) in page top-left coordinates.
type MeshVertex struct {
	X, Y  float64
	Color Color
}

// PaintFunctionShading fills the current clipping region with a Type 1
// function-based shading evaluated over [0,1]x[0,1] mapped onto the rectangle
// (x, y, w, h). psCalculator is a PostScript Type 4 calculator program taking
// two numbers (x, y in [0,1]) and leaving three RGB values (r, g, b in [0,1]),
// e.g. "{ 2 copy add 2 div }".
func (p *Page) PaintFunctionShading(x, y, w, h float64, psCalculator string) error {
	if w <= 0 || h <= 0 {
		return errors.New("gopdf: function shading requires positive width and height")
	}
	prog := strings.TrimSpace(psCalculator)
	if prog == "" {
		return errors.New("gopdf: function shading requires a non-empty PostScript calculator program")
	}
	if !strings.HasPrefix(prog, "{") {
		prog = "{ " + prog + " }"
	}
	idx := p.doc.addShading(&shading{
		kind: 1,
		// Map domain (0..1, 0..1) to rectangle (x..x+w, top..bottom) in PDF space.
		matrix: [6]float64{w, 0, 0, -h, x, p.flip(y)},
		psProg: []byte(prog),
	})
	p.op("/%s sh", p.resName("Sh", idx+1))
	return nil
}

// PaintTriangleMesh fills the current clipping region with a Type 4 free-form
// Gouraud-shaded triangle mesh (ISO 32000-1 §8.7.4.5.5). len(vertices) must be
// a positive multiple of 3 (each consecutive triple defines one triangle).
func (p *Page) PaintTriangleMesh(vertices []MeshVertex) error {
	if len(vertices) == 0 || len(vertices)%3 != 0 {
		return fmt.Errorf("gopdf: triangle mesh requires a positive multiple of 3 vertices (got %d)", len(vertices))
	}
	minX, maxX := math.Inf(1), math.Inf(-1)
	minY, maxY := math.Inf(1), math.Inf(-1)
	pdfVerts := make([]struct {
		x, y float64
		c    Color
	}, len(vertices))
	for i, v := range vertices {
		py := p.flip(v.Y)
		pdfVerts[i] = struct {
			x, y float64
			c    Color
		}{x: v.X, y: py, c: v.Color}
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
	if maxX == minX {
		maxX = minX + 1
	}
	if maxY == minY {
		maxY = minY + 1
	}
	var buf bytes.Buffer
	var tmp [2]byte
	for _, v := range pdfVerts {
		buf.WriteByte(0) // edge flag 0: standalone triangle vertex
		ux := uint16(math.Round(clamp01((v.x-minX)/(maxX-minX)) * 65535))
		uy := uint16(math.Round(clamp01((v.y-minY)/(maxY-minY)) * 65535))
		binary.BigEndian.PutUint16(tmp[:], ux)
		buf.Write(tmp[:])
		binary.BigEndian.PutUint16(tmp[:], uy)
		buf.Write(tmp[:])
		buf.WriteByte(v.c.R)
		buf.WriteByte(v.c.G)
		buf.WriteByte(v.c.B)
	}
	idx := p.doc.addShading(&shading{
		kind:       4,
		meshDecode: [4]float64{minX, maxX, minY, maxY},
		meshData:   buf.Bytes(),
	})
	p.op("/%s sh", p.resName("Sh", idx+1))
	return nil
}

// --- Vector / Group Soft Mask Writing (§11.6.5) ---

// SoftMaskOptions configures an ExtGState /SMask dictionary created via
// Page.SetSoftMask.
type SoftMaskOptions struct {
	// Subtype is "Luminosity" (default) or "Alpha".
	Subtype string
	// BackdropColor is the optional /BC backdrop RGB colour for Luminosity masks.
	BackdropColor *Color
	// TransferGamma optionally attaches a /TR gamma transfer function (>0) to the mask.
	TransferGamma float64
}

// SetSoftMask renders draw into a transparency-group Form XObject and
// activates it as an ExtGState /SMask (ISO 32000-1 §11.6.5). Use inside Push/Pop
// or call ClearSoftMask afterwards.
func (p *Page) SetSoftMask(opts SoftMaskOptions, draw func(*Page)) {
	sub := &Page{doc: p.doc, w: p.w, h: p.h, state: newGstate()}
	if draw != nil {
		draw(sub)
	}
	xo := &formXObject{
		bbox: [4]float64{0, 0, p.w, p.h},
		group: Dict{
			"Type": Name("Group"),
			"S":    Name("Transparency"),
			"CS":   Name("DeviceRGB"),
			"I":    true,
		},
		content:         append([]byte(nil), sub.buf.Bytes()...),
		useDocResources: true,
		maxPattern:      len(p.doc.patterns),
		mcAFProps:       append([]mcAFProp(nil), sub.mcAFProps...),
	}
	xoIdx := len(p.doc.xobjects)
	p.doc.xobjects = append(p.doc.xobjects, xo)

	mode := 1 // Luminosity
	if opts.Subtype == "Alpha" {
		mode = 2
	}
	a := alphaState{
		fill:         p.state.fillAlphaVal(),
		stroke:       p.state.strokeAlphaVal(),
		blend:        p.state.blend,
		blackPtComp:  p.state.blackPtComp,
		smaskMode:    mode,
		smaskXOIdx:   xoIdx,
		smaskTRGamma: opts.TransferGamma,
	}
	if opts.BackdropColor != nil {
		a.smaskHasBC = true
		a.smaskBC = *opts.BackdropColor
	}
	p.emitExtGState(a)
}

// ClearSoftMask sets /SMask /None in the graphics state (ISO 32000-1 §11.6.5).
func (p *Page) ClearSoftMask() {
	p.emitExtGState(alphaState{
		fill:        p.state.fillAlphaVal(),
		stroke:      p.state.strokeAlphaVal(),
		blend:       p.state.blend,
		blackPtComp: p.state.blackPtComp,
		smaskMode:   -1,
	})
}

// --- Shading Pattern (/PatternType 2, ISO 32000-1 §8.7.4.2) ---

// ShadingPatternOptions configures optional /BBox (top-left [x, y, w, h]) and
// /Background colour for a ShadingPattern.
type ShadingPatternOptions struct {
	BBox       *[4]float64
	Background *Color
}

// ShadingPattern is a PatternType 2 shading pattern usable with
// Page.SetFillShadingPattern and Page.SetStrokeShadingPattern.
type ShadingPattern struct {
	doc        *Document
	index      int
	shadingIdx int
}

// shadingBBoxRect converts a top-left [x, y, w, h] rectangle into the same
// page-drawing PDF coordinate space as shading /Coords (unshifted by MediaBox
// origin, matching Page.flip).
func (p *Page) shadingBBoxRect(box [4]float64) [4]float64 {
	x0, x1 := box[0], box[0]+box[2]
	if x0 > x1 {
		x0, x1 = x1, x0
	}
	y0, y1 := p.flip(box[1]+box[3]), p.flip(box[1])
	if y0 > y1 {
		y0, y1 = y1, y0
	}
	return [4]float64{x0, y0, x1, y1}
}

// NewLinearShadingPattern creates a PatternType 2 axial shading pattern with
// optional /BBox and /Background.
func (p *Page) NewLinearShadingPattern(x0, y0, x1, y1 float64, opts ShadingPatternOptions, stops ...GradientStop) (*ShadingPattern, error) {
	norm, err := normalizeStops(stops)
	if err != nil {
		return nil, err
	}
	s := &shading{
		coords: []float64{x0, p.flip(y0), x1, p.flip(y1)},
		stops:  norm,
	}
	if opts.BBox != nil {
		r := p.shadingBBoxRect(*opts.BBox)
		s.bbox = &r
	}
	if opts.Background != nil {
		bg := *opts.Background
		s.background = &bg
	}
	sIdx := p.doc.addShading(s)
	sp := &ShadingPattern{doc: p.doc, index: len(p.doc.shadingPatterns), shadingIdx: sIdx}
	p.doc.shadingPatterns = append(p.doc.shadingPatterns, sp)
	return sp, nil
}

// NewRadialShadingPattern creates a PatternType 2 radial shading pattern with
// optional /BBox and /Background.
func (p *Page) NewRadialShadingPattern(cx, cy, rInner, rOuter float64, opts ShadingPatternOptions, stops ...GradientStop) (*ShadingPattern, error) {
	norm, err := normalizeStops(stops)
	if err != nil {
		return nil, err
	}
	if rInner < 0 || rOuter <= 0 {
		return nil, errors.New("gopdf: radial shading pattern needs a positive outer radius")
	}
	y := p.flip(cy)
	s := &shading{
		radial: true,
		coords: []float64{cx, y, rInner, cx, y, rOuter},
		stops:  norm,
	}
	if opts.BBox != nil {
		r := p.shadingBBoxRect(*opts.BBox)
		s.bbox = &r
	}
	if opts.Background != nil {
		bg := *opts.Background
		s.background = &bg
	}
	sIdx := p.doc.addShading(s)
	sp := &ShadingPattern{doc: p.doc, index: len(p.doc.shadingPatterns), shadingIdx: sIdx}
	p.doc.shadingPatterns = append(p.doc.shadingPatterns, sp)
	return sp, nil
}

// SetFillShadingPattern selects a PatternType 2 shading pattern for filling.
func (p *Page) SetFillShadingPattern(sp *ShadingPattern) {
	if sp == nil {
		return
	}
	p.state.fill = nil
	p.op("/Pattern cs /%s scn", p.resName("SP", sp.index+1))
}

// SetStrokeShadingPattern selects a PatternType 2 shading pattern for stroking.
func (p *Page) SetStrokeShadingPattern(sp *ShadingPattern) {
	if sp == nil {
		return
	}
	p.state.stroke = nil
	p.op("/Pattern CS /%s SCN", p.resName("SP", sp.index+1))
}
