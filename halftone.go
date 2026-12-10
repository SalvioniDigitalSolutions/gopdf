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

const (
	maxHalftoneColorants      = 64
	maxHalftoneColorantKeys   = 256
	maxHalftoneThresholdBytes = 4 << 20 // 4 MiB cumulative decoded threshold budget
	maxHalftoneDim            = 16384
)

type halftoneParseState struct {
	memo        map[Ref]*Halftone
	stmMemo     map[*rawStream]*Halftone
	active      map[Ref]bool
	threshBytes int
	// thresholds, when set, is a cache of decoded threshold arrays that
	// outlives this parse (a renderer keeps one for the page), so a
	// threshold stream named by many graphics states is decoded once and
	// its bytes shared rather than each holding a copy of a stream that
	// may decode to megabytes.
	thresholds map[*rawStream][]byte
}

func newHalftoneParseState() *halftoneParseState {
	return &halftoneParseState{
		memo:    make(map[Ref]*Halftone),
		stmMemo: make(map[*rawStream]*Halftone),
		active:  make(map[Ref]bool),
	}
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
	st := newHalftoneParseState()
	for _, name := range sortedKeys(egs) {
		d, ok := r.resolve(egs[name]).(Dict)
		if !ok {
			continue
		}
		if ht, ok := d["HT"]; ok {
			if parsed := parseHalftoneWithState(r, ht, 0, st); parsed != nil {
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

// parseHalftone reads a halftone. thresholds, if given, is a cache of
// decoded threshold arrays shared with earlier and later calls (see
// halftoneParseState.thresholds); only the first is used.
func parseHalftone(r *Reader, v any, depth int, thresholds ...map[*rawStream][]byte) *Halftone {
	st := newHalftoneParseState()
	if len(thresholds) > 0 {
		st.thresholds = thresholds[0]
	}
	return parseHalftoneWithState(r, v, depth, st)
}

func parseHalftoneWithState(r *Reader, v any, depth int, st *halftoneParseState) *Halftone {
	// ISO 32000-1 §10.5.5.6 Table 132 forbids nesting Type 5 halftones inside
	// another Type 5 halftone, so valid halftone trees have depth <= 1.
	if depth > 1 || r == nil {
		return nil
	}
	ref, isRef := v.(Ref)
	if isRef {
		if st.active[ref] {
			return nil
		}
		if cached, ok := st.memo[ref]; ok {
			if cached != nil && cached.Type == 5 && depth > 0 {
				return nil
			}
			return cached
		}
		st.active[ref] = true
		defer delete(st.active, ref)
	}
	var d Dict
	var stm *rawStream
	switch t := r.resolve(v).(type) {
	case Name:
		if isRef {
			st.memo[ref] = nil
		}
		return nil
	case Dict:
		d = t
	case *rawStream:
		if cached, ok := st.stmMemo[t]; ok {
			if isRef {
				st.memo[ref] = cached
			}
			return cached
		}
		d = t.dict
		stm = t
	default:
		if isRef {
			st.memo[ref] = nil
		}
		return nil
	}
	htType, ok := toInt(r.resolve(d["HalftoneType"]))
	if !ok {
		if isRef {
			st.memo[ref] = nil
		}
		return nil
	}
	if htType == 5 && depth > 0 {
		// Reject nested Type 5 halftones without poisoning memo[ref] for depth 0.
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
		count := 0
		inspected := 0
		addColorant := func(k Name) {
			if k == "Type" || k == "HalftoneType" || k == "HalftoneName" {
				return
			}
			if count >= maxHalftoneColorants || inspected >= maxHalftoneColorantKeys {
				return
			}
			val, exists := d[k]
			if !exists {
				return
			}
			inspected++
			if sub := parseHalftoneWithState(r, val, depth+1, st); sub != nil {
				ht.Colorants[string(k)] = sub
				count++
			}
		}
		if _, hasDef := d["Default"]; hasDef {
			addColorant("Default")
		}
		for _, k := range sortedKeys(d) {
			if k == "Default" {
				continue
			}
			if count >= maxHalftoneColorants || inspected >= maxHalftoneColorantKeys {
				break
			}
			addColorant(k)
		}
	case 6:
		ht.Width, _ = toInt(r.resolve(d["Width"]))
		ht.Height, _ = toInt(r.resolve(d["Height"]))
		if stm != nil {
			expected := int64(-1)
			if ht.Width > 0 && ht.Height > 0 && ht.Width <= maxHalftoneDim && ht.Height <= maxHalftoneDim {
				expected = int64(ht.Width) * int64(ht.Height)
			}
			ht.Thresholds = decodeHalftoneThresholds(r, stm, expected, st)
		}
	case 10:
		ht.XSquare, _ = toInt(r.resolve(d["Xsquare"]))
		ht.YSquare, _ = toInt(r.resolve(d["Ysquare"]))
		if stm != nil {
			expected := int64(-1)
			if ht.XSquare > 0 && ht.YSquare > 0 && ht.XSquare <= maxHalftoneDim && ht.YSquare <= maxHalftoneDim {
				expected = int64(ht.XSquare)*int64(ht.XSquare) + int64(ht.YSquare)*int64(ht.YSquare)
			}
			ht.Thresholds = decodeHalftoneThresholds(r, stm, expected, st)
		}
	case 16:
		ht.Width, _ = toInt(r.resolve(d["Width"]))
		ht.Height, _ = toInt(r.resolve(d["Height"]))
		ht.Width2, _ = toInt(r.resolve(d["Width2"]))
		ht.Height2, _ = toInt(r.resolve(d["Height2"]))
		if stm != nil {
			expected := int64(-1)
			valid1 := ht.Width > 0 && ht.Height > 0 && ht.Width <= maxHalftoneDim && ht.Height <= maxHalftoneDim
			valid2 := (ht.Width2 == 0 && ht.Height2 == 0) ||
				(ht.Width2 > 0 && ht.Height2 > 0 && ht.Width2 <= maxHalftoneDim && ht.Height2 <= maxHalftoneDim)
			if valid1 && valid2 {
				expected = (int64(ht.Width)*int64(ht.Height) + int64(ht.Width2)*int64(ht.Height2)) * 2
			}
			ht.Thresholds = decodeHalftoneThresholds(r, stm, expected, st)
		}
	default:
		if isRef {
			st.memo[ref] = nil
		}
		return nil
	}
	if isRef {
		st.memo[ref] = ht
	}
	if stm != nil {
		st.stmMemo[stm] = ht
	}
	return ht
}

func decodeHalftoneThresholds(r *Reader, stm *rawStream, expectedBytes int64, st *halftoneParseState) []byte {
	if stm == nil || expectedBytes < 0 {
		return nil
	}
	if data, ok := st.thresholds[stm]; ok {
		return data
	}
	remaining := int64(maxHalftoneThresholdBytes - st.threshBytes)
	if remaining <= 0 || expectedBytes > remaining {
		return nil
	}
	data, err := r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return nil
	}
	st.threshBytes += len(data)
	if int64(len(data)) > remaining {
		// Remember a stream too big for any parse, so it is not inflated
		// again; one that only overran what this parse had left may fit
		// in another.
		if st.thresholds != nil && len(data) > maxHalftoneThresholdBytes {
			st.thresholds[stm] = nil
		}
		return nil
	}
	if st.thresholds != nil {
		st.thresholds[stm] = data
	}
	return data
}
