package gopdf

import (
	"fmt"
	"math"
)

func finiteFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// Measurement properties, viewports, geospatial coordinates, and PDF 2.0 3D
// measurement dictionaries (ISO 32000-1 §12.9, ISO 32000-2 §12.9).

// NumberFormat describes how a measured numeric value is scaled and formatted
// (ISO 32000-1 §12.9, Table 262).
type NumberFormat struct {
	// Unit is the display unit label (/U), e.g. "m", "ft", "in", "sq ft".
	Unit string
	// ConversionFactor (/C) converts from default user space or previous unit.
	ConversionFactor float64
	// FractionDisplay (/F): "D" (decimal), "F" (fraction), "R" (round), "T" (truncate).
	FractionDisplay string
	// Precision (/D): precision/denominator (default 100).
	Precision int
	// ThousandsSep (/RT) and DecimalSep (/RD) override separators.
	ThousandsSep string
	DecimalSep   string
	// Prefix (/PS) and Suffix (/SS) text around the formatted value.
	Prefix string
	Suffix string
	// LabelPos (/O): "S" (suffix, default) or "P" (prefix).
	LabelPos string
}

func (nf NumberFormat) toDict() Dict {
	c := nf.ConversionFactor
	if c == 0 || math.IsNaN(c) || math.IsInf(c, 0) {
		c = 1
	}
	d := Dict{
		"Type": Name("NumberFormat"),
		"U":    String(textStringBytes(nf.Unit)),
		"C":    c,
	}
	if nf.FractionDisplay != "" {
		d["F"] = Name(nf.FractionDisplay)
	}
	if nf.Precision > 0 {
		d["D"] = int64(nf.Precision)
	}
	if nf.ThousandsSep != "" {
		d["RT"] = String(textStringBytes(nf.ThousandsSep))
	}
	if nf.DecimalSep != "" {
		d["RD"] = String(textStringBytes(nf.DecimalSep))
	}
	if nf.Prefix != "" {
		d["PS"] = String(textStringBytes(nf.Prefix))
	}
	if nf.Suffix != "" {
		d["SS"] = String(textStringBytes(nf.Suffix))
	}
	if nf.LabelPos != "" {
		d["O"] = Name(nf.LabelPos)
	}
	return d
}

func parseNumberFormatArray(r *Reader, v any) []NumberFormat {
	arr, ok := r.resolve(v).(Array)
	if !ok {
		return nil
	}
	var out []NumberFormat
	for _, elem := range arr {
		d, ok := r.resolve(elem).(Dict)
		if !ok {
			continue
		}
		var nf NumberFormat
		if s, ok := r.resolve(d["U"]).(String); ok {
			nf.Unit = decodeTextString(s)
		}
		nf.ConversionFactor, _ = toFloat(r.resolve(d["C"]))
		if n, ok := r.resolve(d["F"]).(Name); ok {
			nf.FractionDisplay = string(n)
		}
		nf.Precision, _ = toInt(r.resolve(d["D"]))
		if s, ok := r.resolve(d["RT"]).(String); ok {
			nf.ThousandsSep = decodeTextString(s)
		}
		if s, ok := r.resolve(d["RD"]).(String); ok {
			nf.DecimalSep = decodeTextString(s)
		}
		if s, ok := r.resolve(d["PS"]).(String); ok {
			nf.Prefix = decodeTextString(s)
		}
		if s, ok := r.resolve(d["SS"]).(String); ok {
			nf.Suffix = decodeTextString(s)
		}
		if n, ok := r.resolve(d["O"]).(Name); ok {
			nf.LabelPos = string(n)
		}
		out = append(out, nf)
	}
	return out
}

// GeoCoordSystem describes a geographic or projected coordinate reference
// system (/GCS or /DCS in ISO 32000-2 §12.9, Table 265).
type GeoCoordSystem struct {
	// Type is "GEOGCS" (geographic) or "PROJCS" (projected).
	Type string
	// EPSG is the optional EPSG integer code.
	EPSG int
	// WKT is the OpenGIS Well-Known Text projection string (/WKT).
	WKT string
}

func (g GeoCoordSystem) toDict() Dict {
	tp := g.Type
	if tp == "" {
		tp = "GEOGCS"
	}
	d := Dict{"Type": Name(tp)}
	if g.EPSG != 0 {
		d["EPSG"] = int64(g.EPSG)
	}
	if g.WKT != "" {
		d["WKT"] = String(textStringBytes(g.WKT))
	}
	return d
}

func parseGeoCoordSystem(r *Reader, v any) *GeoCoordSystem {
	d, ok := r.resolve(v).(Dict)
	if !ok {
		return nil
	}
	g := &GeoCoordSystem{}
	if tp, ok := r.resolve(d["Type"]).(Name); ok {
		g.Type = string(tp)
	}
	g.EPSG, _ = toInt(r.resolve(d["EPSG"]))
	if wkt, ok := r.resolve(d["WKT"]).(String); ok {
		g.WKT = decodeTextString(wkt)
	}
	return g
}

// MeasureDict represents a PDF measurement dictionary (ISO 32000-1 §12.9,
// ISO 32000-2 §12.9): rectilinear (/RL), geospatial (/GEO), or PDF 2.0 3D
// measurement (/3D).
type MeasureDict struct {
	// Subtype is "RL" (rectilinear, default), "GEO" (geospatial), or "3D".
	Subtype string

	// Rectilinear (/RL) fields (Table 261):
	ScaleRatio string         // /R, e.g. "1 in = 10 ft"
	X          []NumberFormat // /X
	Y          []NumberFormat // /Y
	Distance   []NumberFormat // /D
	Area       []NumberFormat // /A
	Angle      []NumberFormat // /T
	Slope      []NumberFormat // /S
	Origin     *[2]float64    // /O
	CYX        float64        // /CYX

	// Geospatial (/GEO) fields (ISO 32000-2 Table 264):
	Bounds []float64       // /Bounds (default [0 0 0 1 1 1 1 0])
	GCS    *GeoCoordSystem // /GCS
	DCS    *GeoCoordSystem // /DCS
	PDU    [3]string       // /PDU preferred display units [linear, area, angular]
	GPTS   []float64       // /GPTS geographic lat/lon pairs
	LPTS   []float64       // /LPTS neatline normalized x/y pairs

	// 3D measurement (/3D, ISO 32000-2 §13.6.5) fields:
	Units string  // /U
	Label string  // /UT
	Value float64 // /V
}

func (m MeasureDict) toDict() Dict {
	sub := m.Subtype
	if sub == "" {
		sub = "RL"
	}
	d := Dict{
		"Type":    Name("Measure"),
		"Subtype": Name(sub),
	}
	switch sub {
	case "GEO":
		if len(m.Bounds) > 0 {
			d["Bounds"] = floatSliceToArray(m.Bounds)
		}
		if m.GCS != nil {
			d["GCS"] = m.GCS.toDict()
		}
		if m.DCS != nil {
			d["DCS"] = m.DCS.toDict()
		}
		if m.PDU[0] != "" || m.PDU[1] != "" || m.PDU[2] != "" {
			d["PDU"] = Array{Name(m.PDU[0]), Name(m.PDU[1]), Name(m.PDU[2])}
		}
		if len(m.GPTS) > 0 {
			d["GPTS"] = floatSliceToArray(m.GPTS)
		}
		if len(m.LPTS) > 0 {
			d["LPTS"] = floatSliceToArray(m.LPTS)
		}
	case "3D":
		if m.Units != "" {
			d["U"] = String(textStringBytes(m.Units))
		}
		if m.Label != "" {
			d["UT"] = String(textStringBytes(m.Label))
		}
		if m.Value != 0 && !math.IsNaN(m.Value) && !math.IsInf(m.Value, 0) {
			d["V"] = m.Value
		}
	default: // RL
		if m.ScaleRatio != "" {
			d["R"] = String(textStringBytes(m.ScaleRatio))
		}
		putNF := func(key Name, nfs []NumberFormat) {
			if len(nfs) == 0 {
				return
			}
			arr := make(Array, len(nfs))
			for i, nf := range nfs {
				arr[i] = nf.toDict()
			}
			d[key] = arr
		}
		putNF("X", m.X)
		putNF("Y", m.Y)
		putNF("D", m.Distance)
		putNF("A", m.Area)
		putNF("T", m.Angle)
		putNF("S", m.Slope)
		if m.Origin != nil {
			d["O"] = Array{finiteFloat(m.Origin[0]), finiteFloat(m.Origin[1])}
		}
		if m.CYX != 0 && !math.IsNaN(m.CYX) && !math.IsInf(m.CYX, 0) {
			d["CYX"] = m.CYX
		}
	}
	return d
}

func floatSliceToArray(fs []float64) Array {
	arr := make(Array, len(fs))
	for i, f := range fs {
		arr[i] = finiteFloat(f)
	}
	return arr
}

func parseMeasureDict(r *Reader, v any) *MeasureDict {
	d, ok := r.resolve(v).(Dict)
	if !ok {
		return nil
	}
	m := &MeasureDict{Subtype: "RL"}
	if sub, ok := r.resolve(d["Subtype"]).(Name); ok {
		m.Subtype = string(sub)
	}
	switch m.Subtype {
	case "GEO":
		m.Bounds = floatArray(r, d["Bounds"])
		m.GCS = parseGeoCoordSystem(r, d["GCS"])
		m.DCS = parseGeoCoordSystem(r, d["DCS"])
		if pdu, ok := r.resolve(d["PDU"]).(Array); ok {
			for i := 0; i < 3 && i < len(pdu); i++ {
				if n, ok := r.resolve(pdu[i]).(Name); ok {
					m.PDU[i] = string(n)
				}
			}
		}
		m.GPTS = floatArray(r, d["GPTS"])
		m.LPTS = floatArray(r, d["LPTS"])
	case "3D":
		if u, ok := r.resolve(d["U"]).(String); ok {
			m.Units = decodeTextString(u)
		}
		if ut, ok := r.resolve(d["UT"]).(String); ok {
			m.Label = decodeTextString(ut)
		}
		m.Value, _ = toFloat(r.resolve(d["V"]))
	default:
		if s, ok := r.resolve(d["R"]).(String); ok {
			m.ScaleRatio = decodeTextString(s)
		}
		m.X = parseNumberFormatArray(r, d["X"])
		m.Y = parseNumberFormatArray(r, d["Y"])
		m.Distance = parseNumberFormatArray(r, d["D"])
		m.Area = parseNumberFormatArray(r, d["A"])
		m.Angle = parseNumberFormatArray(r, d["T"])
		m.Slope = parseNumberFormatArray(r, d["S"])
		if o := floatArray(r, d["O"]); len(o) >= 2 {
			orig := [2]float64{o[0], o[1]}
			m.Origin = &orig
		}
		m.CYX, _ = toFloat(r.resolve(d["CYX"]))
	}
	return m
}

// Viewport is a rectangular measurement region on a page (/VP array, ISO
// 32000-1 §12.9, Table 260). Rect uses page top-left coordinates [x, y, w, h].
type Viewport struct {
	Name    string
	Rect    [4]float64
	Measure *MeasureDict
}

// AddViewport adds a measurement viewport (/VP) to a page being built.
func (p *Page) AddViewport(vp Viewport) {
	p.viewports = append(p.viewports, vp)
}

func (p *Page) buildViewportsArray() Array {
	if len(p.viewports) == 0 {
		return nil
	}
	arr := make(Array, 0, len(p.viewports))
	for _, vp := range p.viewports {
		r := p.pdfRect(vp.Rect[0], vp.Rect[1], vp.Rect[2], vp.Rect[3])
		d := Dict{
			"Type": Name("Viewport"),
			"BBox": Array{r[0], r[1], r[2], r[3]},
		}
		if vp.Name != "" {
			d["Name"] = String(textStringBytes(vp.Name))
		}
		if vp.Measure != nil {
			d["Measure"] = vp.Measure.toDict()
		}
		arr = append(arr, d)
	}
	return arr
}

// PageViewports returns the measurement viewports (/VP) declared on the
// 0-based page.
func (r *Reader) PageViewports(page int) ([]Viewport, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	pi := r.pages[page]
	vpArr, ok := r.resolve(pi.dict["VP"]).(Array)
	if !ok || len(vpArr) == 0 {
		return nil, nil
	}
	pageH := pi.mediaBox[3] - pi.mediaBox[1]
	var out []Viewport
	for _, elem := range vpArr {
		d, ok := r.resolve(elem).(Dict)
		if !ok {
			continue
		}
		var vp Viewport
		if s, ok := r.resolve(d["Name"]).(String); ok {
			vp.Name = decodeTextString(s)
		}
		if bb := floatArray(r, d["BBox"]); len(bb) >= 4 {
			x0, y0, x1, y1 := bb[0], bb[1], bb[2], bb[3]
			if x0 > x1 {
				x0, x1 = x1, x0
			}
			if y0 > y1 {
				y0, y1 = y1, y0
			}
			vp.Rect = [4]float64{x0 - pi.mediaBox[0], pageH - (y1 - pi.mediaBox[1]), x1 - x0, y1 - y0}
		}
		if m, has := d["Measure"]; has {
			vp.Measure = parseMeasureDict(r, m)
		}
		out = append(out, vp)
	}
	return out, nil
}

// SetPageViewports sets the /VP measurement viewports array on a 0-based page
// incrementally.
func (u *Updater) SetPageViewports(page int, vps []Viewport) error {
	if page < 0 || page >= len(u.r.pages) {
		return fmt.Errorf("gopdf: page %d out of range", page)
	}
	num, ok := u.r.pageObjectNumber(page)
	if !ok {
		return fmt.Errorf("gopdf: page %d has no indirect object number", page)
	}
	pi := u.r.pages[page]
	pDict := cloneDict(u.pageDict(num, page))
	if len(vps) == 0 {
		delete(pDict, "VP")
	} else {
		pageH := pi.mediaBox[3] - pi.mediaBox[1]
		arr := make(Array, 0, len(vps))
		for _, vp := range vps {
			llx := pi.mediaBox[0] + vp.Rect[0]
			lly := pi.mediaBox[1] + pageH - (vp.Rect[1] + vp.Rect[3])
			urx := llx + vp.Rect[2]
			ury := lly + vp.Rect[3]
			d := Dict{
				"Type": Name("Viewport"),
				"BBox": Array{llx, lly, urx, ury},
			}
			if vp.Name != "" {
				d["Name"] = String(textStringBytes(vp.Name))
			}
			if vp.Measure != nil {
				d["Measure"] = vp.Measure.toDict()
			}
			arr = append(arr, d)
		}
		pDict["VP"] = arr
	}
	u.set(num, pDict)
	return nil
}
