package gopdf

import "fmt"

// Halftone describes a PDF halftone dictionary or stream (ISO 32000-1 §10.5).
type Halftone struct {
	// Type is the halftone type: 1 (spot function), 5 (multi-colorant),
	// 6 (threshold array), 10 (angled threshold array), or 16 (16-bit
	// threshold array).
	Type int
	// Name is the optional /HalftoneName entry.
	Name string
	// Frequency and Angle apply to Type 1 halftones (lines per inch, degrees).
	Frequency float64
	Angle     float64
	// SpotFunction names a predefined spot function for Type 1 (e.g.
	// "SimpleDot", "Round", "Ellipse", "Line"), or "Function" if a custom
	// PDF function object is supplied.
	SpotFunction string
	// AccurateScreens is /AccurateScreens for Type 1.
	AccurateScreens bool
	// Width, Height, Width2, Height2, XSquare, YSquare describe threshold
	// array dimensions for Types 6, 10, and 16.
	Width   int
	Height  int
	Width2  int
	Height2 int
	XSquare int
	YSquare int
	// Thresholds holds the decoded threshold bytes for Types 6, 10, and 16.
	Thresholds []byte
	// Colorants holds per-colorant halftones (including "Default") for Type 5.
	Colorants map[string]*Halftone
	// spotFunc holds a parsed custom PDF Function spot function for Type 1.
	spotFunc pdfFunction
}

// PageHalftones returns any halftone dictionaries declared in the ExtGState
// resources of the given 0-based page, keyed by ExtGState resource name.
func (r *Reader) PageHalftones(page int) (map[string]*Halftone, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	res, _ := r.resolve(r.pages[page].resources).(Dict)
	egs, _ := r.resolve(res["ExtGState"]).(Dict)
	out := make(map[string]*Halftone)
	for name, val := range egs {
		d, ok := r.resolve(val).(Dict)
		if !ok {
			continue
		}
		if ht, ok := d["HT"]; ok {
			if parsed := parseHalftone(r, ht, 0); parsed != nil {
				out[string(name)] = parsed
			}
		}
	}
	return out, nil
}

// PageHalftoneOrigins returns PDF 2.0 halftone origin coordinates (/HTO [x y],
// ISO 32000-2 §10.6.4) declared in ExtGState resources on the 0-based page,
// keyed by ExtGState resource name.
func (r *Reader) PageHalftoneOrigins(page int) (map[string][2]float64, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	res, _ := r.resolve(r.pages[page].resources).(Dict)
	egs, _ := r.resolve(res["ExtGState"]).(Dict)
	out := make(map[string][2]float64)
	for name, val := range egs {
		d, ok := r.resolve(val).(Dict)
		if !ok {
			continue
		}
		if hto := floatArray(r, d["HTO"]); len(hto) >= 2 {
			out[string(name)] = [2]float64{hto[0], hto[1]}
		}
	}
	return out, nil
}

func parseHalftone(r *Reader, v any, depth int) *Halftone {
	if depth > 4 || r == nil {
		return nil
	}
	var d Dict
	var stm *rawStream
	switch t := r.resolve(v).(type) {
	case Name:
		if t == "Default" {
			return nil
		}
		return nil
	case Dict:
		d = t
	case *rawStream:
		d = t.dict
		stm = t
	default:
		return nil
	}
	htType, ok := toInt(r.resolve(d["HalftoneType"]))
	if !ok {
		return nil
	}
	ht := &Halftone{Type: htType}
	switch n := r.resolve(d["HalftoneName"]).(type) {
	case String:
		ht.Name = decodeTextString([]byte(n))
	case Name:
		ht.Name = string(n)
	}
	switch htType {
	case 1:
		ht.Frequency, _ = toFloat(r.resolve(d["Frequency"]))
		ht.Angle, _ = toFloat(r.resolve(d["Angle"]))
		ht.AccurateScreens, _ = r.resolve(d["AccurateScreens"]).(bool)
		switch sf := r.resolve(d["SpotFunction"]).(type) {
		case Name:
			ht.SpotFunction = string(sf)
		case Dict, *rawStream:
			ht.SpotFunction = "Function"
			ht.spotFunc = loadFunction(r, sf)
		}
	case 5:
		ht.Colorants = make(map[string]*Halftone)
		for k, val := range d {
			if k == "Type" || k == "HalftoneType" || k == "HalftoneName" {
				continue
			}
			if sub := parseHalftone(r, val, depth+1); sub != nil {
				ht.Colorants[string(k)] = sub
			}
		}
	case 6:
		ht.Width, _ = toInt(r.resolve(d["Width"]))
		ht.Height, _ = toInt(r.resolve(d["Height"]))
		if stm != nil {
			ht.Thresholds, _ = r.decodeStream(stm.dict, stm.data)
		}
	case 10:
		ht.XSquare, _ = toInt(r.resolve(d["Xsquare"]))
		ht.YSquare, _ = toInt(r.resolve(d["Ysquare"]))
		if stm != nil {
			ht.Thresholds, _ = r.decodeStream(stm.dict, stm.data)
		}
	case 16:
		ht.Width, _ = toInt(r.resolve(d["Width"]))
		ht.Height, _ = toInt(r.resolve(d["Height"]))
		ht.Width2, _ = toInt(r.resolve(d["Width2"]))
		ht.Height2, _ = toInt(r.resolve(d["Height2"]))
		if stm != nil {
			ht.Thresholds, _ = r.decodeStream(stm.dict, stm.data)
		}
	default:
		return nil
	}
	return ht
}
