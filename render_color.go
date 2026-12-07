package gopdf

import "math"

// Colour, and the gradient that has to be asked for it.
//
// A page names its colours in whatever space it likes and the picture
// needs red, green and blue. The three device spaces convert directly.
// The rest — an ICC profile, a separation, an indexed palette — are
// converted by the number of components they carry, which is what their
// alternate space would have done for the common cases and is close
// enough for artwork that is nearly always already grey or RGB.

// colorSpace is how many components a colour has and how to convert them
// to sRGB.
type colorSpace struct {
	n      int
	family Name
	// indexed holds a palette, when the space is one.
	indexed  []byte
	hival    int
	hasHival bool
	// base is the palette's own space.
	base *colorSpace
	// separation converts a tint through a function into its alternate.
	tint pdfFunction
	alt  *colorSpace
	// Calibrated and ICC-profile colour spaces (ISO 32000-1 §8.6.5).
	icc     *iccColorProfile
	calGray *calGraySpace
	calRGB  *calRGBSpace
	lab     *labSpace
	// DeviceN / NChannel colorant metadata (ISO 32000-1 §8.6.6.5).
	names      []Name
	colorants  map[Name]*colorSpace
	isNChannel bool
}

// lookupSpace resolves a colour space named by cs or CS.
func (rn *renderer) lookupSpace(res Dict, operands []contentToken) *colorSpace {
	if len(operands) == 0 {
		return nil
	}
	name, ok := operands[0].val.(Name)
	if !ok {
		return nil
	}
	switch name {
	case "DeviceGray", "G":
		if def := rn.defaultSpace(res, "DefaultGray"); def != nil {
			return def
		}
		return &colorSpace{n: 1, family: "DeviceGray"}
	case "DeviceRGB", "RGB":
		if def := rn.defaultSpace(res, "DefaultRGB"); def != nil {
			return def
		}
		return &colorSpace{n: 3, family: "DeviceRGB"}
	case "DeviceCMYK", "CMYK":
		if def := rn.defaultSpace(res, "DefaultCMYK"); def != nil {
			return def
		}
		return &colorSpace{n: 4, family: "DeviceCMYK"}
	case "CalGray":
		return &colorSpace{n: 1, family: "CalGray"}
	case "CalRGB":
		return &colorSpace{n: 3, family: "CalRGB"}
	case "Lab":
		return &colorSpace{n: 3, family: "Lab"}
	case "Pattern":
		return &colorSpace{n: 1, family: "Pattern"}
	}
	spaces, ok := rn.r.resolve(res["ColorSpace"]).(Dict)
	if !ok {
		return nil
	}
	return rn.readSpace(spaces[name], 0)
}

// readSpace works out a colour space from its object.
func (rn *renderer) readSpace(v any, depth int) *colorSpace {
	return readColorSpace(rn.r, v, depth)
}

// imageSpace works out an image's colour space. Some producers name an
// image's space by a key of the resources' /ColorSpace dictionary rather
// than by a family name; such a name is looked up there.
func (rn *renderer) imageSpace(v any, res Dict) *colorSpace {
	if cs := rn.readSpace(v, 0); cs != nil {
		return cs
	}
	name, ok := rn.r.resolve(v).(Name)
	if !ok || res == nil {
		return nil
	}
	spaces, ok := rn.r.resolve(res["ColorSpace"]).(Dict)
	if !ok {
		return nil
	}
	return rn.readSpace(spaces[name], 0)
}

// readColorSpace resolves a PDF colour space object into an executable
// conversion to sRGB.
func readColorSpace(r *Reader, v any, depth int) *colorSpace {
	if depth > 8 || r == nil {
		return nil
	}
	switch t := r.resolve(v).(type) {
	case Name:
		switch t {
		case "DeviceGray", "G":
			return &colorSpace{n: 1, family: "DeviceGray"}
		case "DeviceRGB", "RGB":
			return &colorSpace{n: 3, family: "DeviceRGB"}
		case "DeviceCMYK", "CMYK":
			return &colorSpace{n: 4, family: "DeviceCMYK"}
		case "CalGray":
			return &colorSpace{n: 1, family: "CalGray"}
		case "CalRGB":
			return &colorSpace{n: 3, family: "CalRGB"}
		case "Lab":
			return &colorSpace{n: 3, family: "Lab"}
		}
	case Array:
		if len(t) == 0 {
			return nil
		}
		family, _ := r.resolve(t[0]).(Name)
		switch family {
		case "ICCBased":
			if len(t) >= 2 {
				if stm, ok := r.resolve(t[1]).(*rawStream); ok {
					n, _ := toInt(r.resolve(stm.dict["N"]))
					if n != 1 && n != 3 && n != 4 {
						n = 3
					}
					cs := &colorSpace{n: n, family: "ICCBased"}
					if data, err := r.decodeStream(stm.dict, stm.data); err == nil {
						if prof, err := parseICCProfile(data); err == nil && prof.channels == n {
							cs.icc = prof
							return cs
						}
					}
					if alt := stm.dict["Alternate"]; alt != nil {
						if altCS := readColorSpace(r, alt, depth+1); altCS != nil {
							return altCS
						}
					}
					return cs
				}
			}
			return &colorSpace{n: 3, family: "ICCBased"}
		case "CalGray":
			cs := &colorSpace{n: 1, family: "CalGray"}
			if len(t) >= 2 {
				if d, ok := r.resolve(t[1]).(Dict); ok {
					cs.calGray = parseCalGray(r, d)
				}
			}
			return cs
		case "CalRGB":
			cs := &colorSpace{n: 3, family: "CalRGB"}
			if len(t) >= 2 {
				if d, ok := r.resolve(t[1]).(Dict); ok {
					cs.calRGB = parseCalRGB(r, d)
				}
			}
			return cs
		case "Lab":
			cs := &colorSpace{n: 3, family: "Lab"}
			if len(t) >= 2 {
				if d, ok := r.resolve(t[1]).(Dict); ok {
					cs.lab = parseLabSpace(r, d)
				}
			}
			return cs
		case "Indexed", "I":
			if len(t) < 4 {
				return nil
			}
			base := readColorSpace(r, t[1], depth+1)
			if base == nil {
				return nil
			}
			hival := 255
			if hv, ok := toInt(r.resolve(t[2])); ok {
				if hv < 0 {
					hv = 0
				} else if hv > 255 {
					hv = 255
				}
				hival = hv
			}
			var table []byte
			switch lookup := r.resolve(t[3]).(type) {
			case String:
				table = []byte(lookup)
			case *rawStream:
				if data, err := r.decodeStream(lookup.dict, lookup.data); err == nil {
					table = data
				}
			}
			return &colorSpace{n: 1, family: "Indexed", indexed: table, hival: hival, hasHival: true, base: base}
		case "Separation", "DeviceN":
			// The tint runs through a function into an alternate space.
			at := 2
			n := 1
			var compNames []Name
			if family == "Separation" && len(t) > 1 {
				if nm, ok := r.resolve(t[1]).(Name); ok {
					compNames = []Name{nm}
				}
			}
			if family == "DeviceN" {
				if names, ok := r.resolve(t[1]).(Array); ok {
					n = len(names)
					compNames = make([]Name, 0, len(names))
					for _, item := range names {
						if nm, ok := r.resolve(item).(Name); ok {
							compNames = append(compNames, nm)
						} else {
							compNames = append(compNames, "")
						}
					}
				}
			}
			if len(t) <= at {
				return &colorSpace{n: n, family: family, names: compNames}
			}
			cs := &colorSpace{n: n, family: family, names: compNames, alt: readColorSpace(r, t[at], depth+1)}
			if len(t) > at+1 {
				cs.tint = loadFunction(r, t[at+1])
			}
			// Optional 5th element: DeviceN attributes dictionary (ISO 32000-1 §8.6.6.5).
			if family == "DeviceN" && len(t) > at+2 {
				if attrs, ok := r.resolve(t[at+2]).(Dict); ok {
					if st, ok := r.resolve(attrs["Subtype"]).(Name); ok && st == "NChannel" {
						cs.isNChannel = true
					}
					if colDict, ok := r.resolve(attrs["Colorants"]).(Dict); ok && len(colDict) > 0 {
						cs.colorants = make(map[Name]*colorSpace, len(colDict))
						for k, v := range colDict {
							if sub := readColorSpace(r, v, depth+1); sub != nil {
								cs.colorants[k] = sub
							}
						}
					}
				}
			}
			return cs
		case "Pattern":
			cs := &colorSpace{n: 1, family: "Pattern"}
			if len(t) >= 2 {
				cs.base = readColorSpace(r, t[1], depth+1)
			}
			return cs
		}
	}
	return nil
}

// initial is the colour a space starts at, which is black everywhere.
func (c *colorSpace) initial() [3]float64 {
	return [3]float64{0, 0, 0}
}

// isNone reports whether this colour space is /Separation /None (or a /DeviceN
// space whose colorants are all /None), which produces no visible output per
// ISO 32000-1 §8.6.6.4-5.
func (c *colorSpace) isNone() bool {
	if c == nil {
		return false
	}
	if c.family == "Indexed" && c.base != nil {
		return c.base.isNone()
	}
	if (c.family != "Separation" && c.family != "DeviceN") || len(c.names) == 0 {
		return false
	}
	for _, nm := range c.names {
		if nm != "None" {
			return false
		}
	}
	return true
}

// isCalibrated reports whether this space performs a calibrated, ICC, or
// tint conversion beyond plain device component mapping.
func (c *colorSpace) isCalibrated() bool {
	if c == nil {
		return false
	}
	if c.icc != nil || c.calGray != nil || c.calRGB != nil || c.lab != nil || c.tint != nil || c.isNChannel || len(c.colorants) > 0 {
		return true
	}
	if c.base != nil && c.base.isCalibrated() {
		return true
	}
	return false
}

// toRGB converts components in this space. Unknown shapes fall back to
// the previous colour rather than to an arbitrary one, since a wrong
// colour is more visible than an unchanged one.
func (c *colorSpace) toRGB(v []float64, prev [3]float64) [3]float64 {
	return c.toRGBWithIntent(v, prev, "RelativeColorimetric")
}

// toRGBWithIntent converts components in this space using the specified PDF
// rendering intent for ICCBased transforms.
func (c *colorSpace) toRGBWithIntent(v []float64, prev [3]float64, intent Name) [3]float64 {
	return c.toRGBWithOptions(v, prev, intent, "")
}

// toRGBWithOptions converts components using rendering intent and PDF 2.0
// Black Point Compensation (/UseBlackPtComp).
func (c *colorSpace) toRGBWithOptions(v []float64, prev [3]float64, intent, bpc Name) [3]float64 {
	if len(v) == 0 {
		return prev
	}
	if c == nil {
		return componentsToRGB(v, prev)
	}
	if c.indexed != nil && c.base != nil {
		n := c.base.components()
		if n <= 0 || len(c.indexed) < n {
			return prev
		}
		maxIdx := len(c.indexed)/n - 1
		if c.hasHival && c.hival >= 0 && c.hival < maxIdx {
			maxIdx = c.hival
		}
		raw := v[len(v)-1]
		var i int
		switch {
		case math.IsNaN(raw) || raw <= 0:
			i = 0
		case raw >= float64(maxIdx):
			i = maxIdx
		default:
			i = int(raw)
		}
		comps := make([]float64, n)
		for k := 0; k < n; k++ {
			t := float64(c.indexed[i*n+k]) / 255
			if c.base.lab != nil {
				switch k {
				case 0:
					comps[0] = t * 100
				case 1:
					comps[1] = c.base.lab.rng[0] + t*(c.base.lab.rng[1]-c.base.lab.rng[0])
				case 2:
					comps[2] = c.base.lab.rng[2] + t*(c.base.lab.rng[3]-c.base.lab.rng[2])
				}
			} else {
				comps[k] = t
			}
		}
		return c.base.toRGBWithOptions(comps, prev, intent, bpc)
	}
	if c.icc != nil && len(v) >= c.icc.channels {
		return c.icc.toRGBWithOptions(v, intent, bpc)
	}
	if c.calGray != nil && len(v) >= 1 {
		return c.calGray.toRGB(v[0])
	}
	if c.calRGB != nil && len(v) >= 3 {
		return c.calRGB.toRGB(v[0], v[1], v[2])
	}
	if c.lab != nil && len(v) >= 3 {
		return c.lab.toRGB(v[0], v[1], v[2])
	}
	if c.family == "DeviceN" && len(c.names) > 0 && len(v) >= len(c.names) &&
		len(c.colorants) > 0 && (c.isNChannel || c.tint == nil) {
		if rgb, ok := c.evalNChannel(v, intent, bpc); ok {
			return rgb
		}
	}
	if c.isNone() {
		return [3]float64{1, 1, 1}
	}
	if c.tint != nil && c.alt != nil {
		return c.alt.toRGBWithOptions(evalFunction(c.tint, v), prev, intent, bpc)
	}
	if c.tint == nil && c.alt != nil && len(v) == 1 {
		// A separation with no usable function: the tint is how dark it is.
		return grayRGB(1 - clamp01(v[0]))
	}
	return componentsToRGB(v, prev)
}

// evalNChannel evaluates a DeviceN /Subtype /NChannel colour by combining
// process inks and /Attributes /Colorants spot spaces subtractively
// (ISO 32000-1 §8.6.6.5). Returns ok=false if any active colorant is unknown
// so the caller can fall back to the tint transform and alternate space.
func (c *colorSpace) evalNChannel(v []float64, intent, bpc Name) ([3]float64, bool) {
	out := [3]float64{1, 1, 1}
	matched := false
	for i, nm := range c.names {
		t := clamp01(v[i])
		if nm == "None" {
			continue
		}
		var cr [3]float64
		if sub, ok := c.colorants[nm]; ok && sub != nil {
			cr = sub.toRGBWithOptions([]float64{t}, [3]float64{1, 1, 1}, intent, bpc)
			matched = true
		} else {
			switch nm {
			case "Cyan":
				cr = [3]float64{1 - t, 1, 1}
				matched = true
			case "Magenta":
				cr = [3]float64{1, 1 - t, 1}
				matched = true
			case "Yellow":
				cr = [3]float64{1, 1, 1 - t}
				matched = true
			case "Black":
				cr = [3]float64{1 - t, 1 - t, 1 - t}
				matched = true
			default:
				return [3]float64{}, false
			}
		}
		out[0] *= clamp01(cr[0])
		out[1] *= clamp01(cr[1])
		out[2] *= clamp01(cr[2])
	}
	return out, matched
}

func (c *colorSpace) components() int {
	if c == nil {
		return 3
	}
	if c.indexed != nil {
		return 1
	}
	if c.n <= 0 {
		return 3
	}
	return c.n
}

// componentsToRGB reads a colour by how many numbers it has, which is how
// the device spaces differ and is the best guess for anything else.
func componentsToRGB(v []float64, prev [3]float64) [3]float64 {
	switch len(v) {
	case 1:
		return grayRGB(v[0])
	case 3:
		return [3]float64{clamp01(v[0]), clamp01(v[1]), clamp01(v[2])}
	case 4:
		return cmykRGB(v[0], v[1], v[2], v[3])
	}
	return prev
}

func grayRGB(g float64) [3]float64 {
	g = clamp01(g)
	return [3]float64{g, g, g}
}

// cmykRGB converts without a profile, which is what a viewer without one
// does too.
func cmykRGB(c, m, y, k float64) [3]float64 {
	c, m, y, k = clamp01(c), clamp01(m), clamp01(y), clamp01(k)
	return [3]float64{
		clamp01((1 - c) * (1 - k)),
		clamp01((1 - m) * (1 - k)),
		clamp01((1 - y) * (1 - k)),
	}
}

// shade paints a shading over the clip, which is what sh means.
func (rn *renderer) shade(res Dict, name Name, gs *renderState) {
	shadings, ok := rn.r.resolve(res["Shading"]).(Dict)
	if !ok {
		return
	}
	// ISO 32000-1 Table 78: /Background is ignored by the sh operator and
	// applies only when the shading is painted as a shading pattern.
	rn.shadeDict(shadings[name], gs, false)
}

// shadeDict paints whatever shading an object describes. useBackground is true
// for shading patterns (ISO 32000-1 Table 78) and false for the sh operator.
func (rn *renderer) shadeDict(v any, gs *renderState, useBackground bool) {
	var d Dict
	switch t := rn.r.resolve(v).(type) {
	case Dict:
		d = t
	case *rawStream:
		d = t.dict
	default:
		return
	}
	kind, _ := toInt(rn.r.resolve(d["ShadingType"]))
	space := rn.readSpace(d["ColorSpace"], 0)
	if space.isNone() {
		return
	}
	// Inside a pattern cell a shading paints the whole of the clip it is
	// given, once per cell.
	if lim := rn.paintLimit(gs.clip); lim.Empty() || !rn.chargePattern(2*lim.Dx()*lim.Dy()) {
		return
	}
	fn := loadFunction(rn.r, d["Function"])

	localGS := *gs
	// ISO 32000-1 §8.7.4.5.2: /BBox clips both /Background and the shading
	// itself in the shading's target coordinate space.
	if bb := floatArray(rn.r, d["BBox"]); len(bb) == 4 {
		var box rasterPath
		corners := [][2]float64{{bb[0], bb[1]}, {bb[2], bb[1]}, {bb[2], bb[3]}, {bb[0], bb[3]}}
		for i, c := range corners {
			x, y := localGS.ctm.apply(c[0], c[1])
			if i == 0 {
				box.moveTo(point{x, y})
			} else {
				box.lineTo(point{x, y})
			}
		}
		box.close()
		localGS.clip = rn.intersectClip(localGS.clip, &box, false)
	}
	// For shading patterns (not the sh operator), /Background fills the
	// clipped area before the shading paints over it.
	if useBackground {
		if bg := floatArray(rn.r, d["Background"]); len(bg) > 0 {
			rgb := localGS.applyTransferRGB(space.toRGB(bg, [3]float64{0, 0, 0}))
			cr := uint8(clamp01(rgb[0])*255 + 0.5)
			cg := uint8(clamp01(rgb[1])*255 + 0.5)
			cb := uint8(clamp01(rgb[2])*255 + 0.5)
			lim := rn.paintLimit(localGS.clip)
			for y := lim.Min.Y; y < lim.Max.Y; y++ {
				for x := lim.Min.X; x < lim.Max.X; x++ {
					a := localGS.clip.at(x, y) * localGS.fillAlpha
					if a > 0 {
						rn.blended(x, y, cr, cg, cb, a, localGS.mode)
					}
				}
			}
		}
	}

	if kind >= 4 && kind <= 7 {
		stm, _ := rn.r.resolve(v).(*rawStream)
		if rn.shadeMesh(&localGS, d, stm, kind, space, fn) {
			return
		}
		// A mesh that cannot be read is still better as one colour than
		// as a hole in the artwork.
		rn.shadeSolid(&localGS, space, fn)
		return
	}
	if kind == 1 && fn != nil && rn.shadeFunction(&localGS, d, space, fn) {
		return
	}
	if fn == nil || (kind != 2 && kind != 3) {
		rn.shadeSolid(&localGS, space, fn)
		return
	}
	coords := floatArray(rn.r, d["Coords"])
	want := 4
	if kind == 3 {
		want = 6
	}
	if len(coords) < want {
		rn.shadeSolid(&localGS, space, fn)
		return
	}
	ext := [2]bool{false, false}
	if e, ok := rn.r.resolve(d["Extend"]).(Array); ok && len(e) == 2 {
		ext[0], _ = rn.r.resolve(e[0]).(bool)
		ext[1], _ = rn.r.resolve(e[1]).(bool)
	}
	// The parameter runs from 0 to 1 along the gradient; /Domain says
	// which slice of the function that stands for.
	t0, t1 := 0.0, 1.0
	if dom := floatArray(rn.r, d["Domain"]); len(dom) == 2 && dom[0] != dom[1] {
		t0, t1 = dom[0], dom[1]
	}
	ramp := buildRamp(space, fn, t0, t1)
	if localGS.hasTransfer {
		for i := range ramp {
			ramp[i] = localGS.applyTransferRGB(ramp[i])
		}
	}
	if kind == 3 {
		rn.shadeRadial(&localGS, ramp, coords, ext)
		return
	}
	rn.shadeAxial(&localGS, ramp, coords, ext)
}

// shadeRamp is a gradient's colours sampled once. A function call per
// pixel is the difference between quick and unusable.
type shadeRamp [256][3]float64

func buildRamp(space *colorSpace, fn pdfFunction, t0, t1 float64) *shadeRamp {
	var ramp shadeRamp
	for i := range ramp {
		s := float64(i) / float64(len(ramp)-1)
		ramp[i] = space.toRGB(fn.eval(t0+s*(t1-t0)), [3]float64{0, 0, 0})
	}
	return &ramp
}

func (r *shadeRamp) at(s float64) [3]float64 {
	if math.IsNaN(s) || s <= 0 {
		return r[0]
	}
	if s >= 1 {
		return r[len(r)-1]
	}
	idx := int(s*float64(len(r)-1) + 0.5)
	if idx < 0 {
		idx = 0
	} else if idx >= len(r) {
		idx = len(r) - 1
	}
	return r[idx]
}

// shadeRadial paints a gradient between two circles, which is how a page
// draws a sphere, a glow, or a button.
//
// Every point of the page lies on the circle of some parameter s, found
// by solving for where the interpolated circle passes through it. There
// can be two answers; the larger one wins, because the later circle is
// painted over the earlier. A point on no circle at all is left alone,
// which is what makes the shape of a radial gradient a shape rather than
// a rectangle.
func (rn *renderer) shadeRadial(gs *renderState, ramp *shadeRamp,
	coords []float64, ext [2]bool) {

	inv, ok := invert(gs.ctm)
	if !ok {
		return
	}
	x0, y0, r0 := coords[0], coords[1], coords[2]
	x1, y1, r1 := coords[3], coords[4], coords[5]
	dx, dy, dr := x1-x0, y1-y0, r1-r0
	a := dx*dx + dy*dy - dr*dr

	lim := rn.paintLimit(gs.clip)
	for y := lim.Min.Y; y < lim.Max.Y; y++ {
		for x := lim.Min.X; x < lim.Max.X; x++ {
			alpha := gs.clip.at(x, y) * gs.fillAlpha
			if alpha <= 0 {
				continue
			}
			ux, uy := inv.apply(float64(x)+0.5, float64(y)+0.5)
			px, py := ux-x0, uy-y0
			b := px*dx + py*dy + r0*dr
			c := px*px + py*py - r0*r0

			s, ok := radialParam(a, b, c, r0, dr, ext)
			if !ok {
				continue
			}
			col := ramp.at(s)
			rn.blended(x, y, uint8(clamp01(col[0])*255+0.5), uint8(clamp01(col[1])*255+0.5),
				uint8(clamp01(col[2])*255+0.5), alpha, gs.mode)
		}
	}
}

// radialParam solves for the circle a point sits on, and reports whether
// any of the answers is one the shading actually paints.
func radialParam(a, b, c, r0, dr float64, ext [2]bool) (float64, bool) {
	usable := func(s float64) (float64, bool) {
		if r0+s*dr < 0 {
			return 0, false // a circle of negative radius is not drawn
		}
		switch {
		case s < 0:
			if !ext[0] {
				return 0, false
			}
			return 0, true
		case s > 1:
			if !ext[1] {
				return 0, false
			}
			return 1, true
		}
		return s, true
	}
	if math.Abs(a) < 1e-9 {
		// The two circles have the same radius difference as distance,
		// so the quadratic degenerates to a line.
		if math.Abs(b) < 1e-12 {
			return 0, false
		}
		return usable(c / (2 * b))
	}
	disc := b*b - a*c
	if disc < 0 {
		return 0, false // the point lies on no circle of the family
	}
	root := math.Sqrt(disc)
	// The larger parameter is the circle painted last, so it wins where
	// both are available.
	s1, s2 := (b+root)/a, (b-root)/a
	if s1 < s2 {
		s1, s2 = s2, s1
	}
	if s, ok := usable(s1); ok {
		return s, true
	}
	return usable(s2)
}

// shadeAxial paints a linear gradient across the clipped area.
func (rn *renderer) shadeAxial(gs *renderState, ramp *shadeRamp,
	coords []float64, ext [2]bool) {
	inv, ok := invert(gs.ctm)
	if !ok {
		return
	}
	x0, y0, x1, y1 := coords[0], coords[1], coords[2], coords[3]
	dx, dy := x1-x0, y1-y0
	den := dx*dx + dy*dy
	if den == 0 {
		return
	}
	lim := rn.paintLimit(gs.clip)
	for y := lim.Min.Y; y < lim.Max.Y; y++ {
		for x := lim.Min.X; x < lim.Max.X; x++ {
			a := gs.clip.at(x, y) * gs.fillAlpha
			if a <= 0 {
				continue
			}
			ux, uy := inv.apply(float64(x)+0.5, float64(y)+0.5)
			t := ((ux-x0)*dx + (uy-y0)*dy) / den
			if t < 0 {
				if !ext[0] {
					continue
				}
				t = 0
			}
			if t > 1 {
				if !ext[1] {
					continue
				}
				t = 1
			}
			c := ramp.at(t)
			rn.blended(x, y, uint8(clamp01(c[0])*255+0.5), uint8(clamp01(c[1])*255+0.5),
				uint8(clamp01(c[2])*255+0.5), a, gs.mode)
		}
	}
}

// shadeSolid paints the clipped area in one colour, for the shading kinds
// this does not draw. Something of about the right colour in about the
// right place carries a page better than a hole in it.
func (rn *renderer) shadeSolid(gs *renderState, space *colorSpace, fn pdfFunction) {
	if gs.clip == nil {
		return // an unbounded solid would cover the page
	}
	rgb := [3]float64{0.5, 0.5, 0.5}
	if fn != nil {
		rgb = space.toRGB(fn.eval(0.5), rgb)
	}
	r8 := uint8(clamp01(rgb[0])*255 + 0.5)
	g8 := uint8(clamp01(rgb[1])*255 + 0.5)
	b8 := uint8(clamp01(rgb[2])*255 + 0.5)
	lim := rn.paintLimit(gs.clip)
	for y := lim.Min.Y; y < lim.Max.Y; y++ {
		for x := lim.Min.X; x < lim.Max.X; x++ {
			if a := gs.clip.at(x, y) * gs.fillAlpha; a > 0 {
				rn.blended(x, y, r8, g8, b8, a, gs.mode)
			}
		}
	}
}

var _ = math.Abs
