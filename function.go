package gopdf

import "math"

// Evaluating a PDF function.
//
// A shading does not carry colours; it carries a function from a position
// along the gradient to a colour, and the colour has to be asked for. All
// four kinds the standard has are here: a sampled table, an exponential
// ramp between two colours, a stitching of several others end to end,
// and a small PostScript program (function_calc.go).

// pdfFunction maps one input to a colour's components.
type pdfFunction interface {
	eval(t float64) []float64
}

// pdfFunctionN is a function of several inputs: the inks of a DeviceN
// colour, or the two coordinates of a function-based shading. A sampled
// table and a calculator can be one; a ramp and a stitching cannot.
type pdfFunctionN interface {
	evalN(in []float64) []float64
}

// evalFunction gives a function all of its inputs where it takes several
// and the first where it takes one.
func evalFunction(fn pdfFunction, in []float64) []float64 {
	if n, ok := fn.(pdfFunctionN); ok {
		return n.evalN(in)
	}
	if len(in) == 0 {
		return nil
	}
	return fn.eval(in[0])
}

// evalScalarFunction evaluates a 1-in 1-out PDF function (such as a transfer
// function) and returns the first output component, falling back to x.
func evalScalarFunction(fn pdfFunction, x float64) float64 {
	if fn == nil {
		return x
	}
	if out := fn.eval(x); len(out) > 0 {
		return out[0]
	}
	return x
}

// maxFunctionDepth caps nested function definitions (arrays and stitching
// sub-functions) so cyclic or deeply nested objects cannot overflow the stack.
const maxFunctionDepth = 24

// loadFunction reads whatever function an object describes, or an array
// of them, one per output component.
func loadFunction(r *Reader, v any) pdfFunction {
	return loadFunctionDepth(r, v, 0, nil)
}

func loadFunctionDepth(r *Reader, v any, depth int, visited map[int]bool) pdfFunction {
	if depth >= maxFunctionDepth {
		return nil
	}
	var seenRefs []int
	cur := v
	for i := 0; i < 32; i++ {
		ref, ok := cur.(Ref)
		if !ok {
			break
		}
		if r == nil {
			return nil
		}
		if ref.Num != 0 {
			if visited[ref.Num] {
				for _, num := range seenRefs {
					delete(visited, num)
				}
				return nil
			}
			if visited == nil {
				visited = make(map[int]bool)
			}
			visited[ref.Num] = true
			seenRefs = append(seenRefs, ref.Num)
		}
		obj, err := r.object(ref.Num)
		if err != nil {
			for _, num := range seenRefs {
				delete(visited, num)
			}
			return nil
		}
		cur = obj
	}
	defer func() {
		for _, num := range seenRefs {
			delete(visited, num)
		}
	}()
	if _, stillRef := cur.(Ref); stillRef {
		return nil
	}
	switch t := cur.(type) {
	case Array:
		// An array of functions, each giving one component.
		var parts []pdfFunction
		for _, e := range t {
			f := loadFunctionDepth(r, e, depth+1, visited)
			if f == nil {
				return nil
			}
			parts = append(parts, f)
		}
		if len(parts) == 0 {
			return nil
		}
		return &sideBySide{parts: parts}
	case Dict:
		return loadFunctionDictDepth(r, t, nil, depth, visited)
	case *rawStream:
		return loadFunctionDictDepth(r, t.dict, t, depth, visited)
	}
	return nil
}

func loadFunctionDict(r *Reader, d Dict, stm *rawStream) pdfFunction {
	return loadFunctionDictDepth(r, d, stm, 0, nil)
}

func loadFunctionDictDepth(r *Reader, d Dict, stm *rawStream, depth int, visited map[int]bool) pdfFunction {
	if depth >= maxFunctionDepth {
		return nil
	}
	kind, _ := toInt(r.resolve(d["FunctionType"]))
	domain := floatArray(r, d["Domain"])
	switch kind {
	case 0:
		return loadSampled(r, d, stm, domain)
	case 2:
		return loadExponential(r, d, domain)
	case 3:
		return loadStitching(r, d, domain, depth, visited)
	case 4:
		return loadCalculator(r, d, stm, domain)
	}
	return nil
}

// sideBySide runs several one-output functions and joins their results.
type sideBySide struct{ parts []pdfFunction }

func (f *sideBySide) eval(t float64) []float64 {
	out := make([]float64, 0, len(f.parts))
	for _, p := range f.parts {
		out = append(out, p.eval(t)...)
	}
	return out
}

func (f *sideBySide) evalN(in []float64) []float64 {
	out := make([]float64, 0, len(f.parts))
	for _, p := range f.parts {
		out = append(out, evalFunction(p, in)...)
	}
	return out
}

// exponential ramps from C0 to C1, usually linearly.
type exponential struct {
	c0, c1 []float64
	n      float64
	d0, d1 float64
}

func loadExponential(r *Reader, d Dict, domain []float64) pdfFunction {
	f := &exponential{
		c0: floatArray(r, d["C0"]),
		c1: floatArray(r, d["C1"]),
		n:  1,
	}
	if v, ok := toFloat(r.resolve(d["N"])); ok && v != 0 {
		f.n = v
	}
	if len(f.c0) == 0 {
		f.c0 = []float64{0}
	}
	if len(f.c1) == 0 {
		f.c1 = []float64{1}
	}
	f.d0, f.d1 = domainOr(domain)
	return f
}

func (f *exponential) eval(t float64) []float64 {
	t = normalize(t, f.d0, f.d1)
	x := t
	if f.n != 1 {
		x = math.Pow(t, f.n)
	}
	if math.IsNaN(x) || math.IsInf(x, 0) {
		x = 0
	}
	n := len(f.c0)
	if len(f.c1) < n {
		n = len(f.c1)
	}
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		v := f.c0[i] + x*(f.c1[i]-f.c0[i])
		if math.IsNaN(v) || math.IsInf(v, 0) {
			v = 0
		}
		out[i] = v
	}
	return out
}

// stitching lays several functions end to end over the domain.
type stitching struct {
	funcs    []pdfFunction
	bounds   []float64
	encode   []float64
	d0, d1   float64
	fallback []float64
}

func loadStitching(r *Reader, d Dict, domain []float64, depth int, visited map[int]bool) pdfFunction {
	if depth >= maxFunctionDepth {
		return nil
	}
	arr, ok := r.resolve(d["Functions"]).(Array)
	if !ok || len(arr) == 0 {
		return nil
	}
	f := &stitching{
		bounds: floatArray(r, d["Bounds"]),
		encode: floatArray(r, d["Encode"]),
	}
	for _, e := range arr {
		sub := loadFunctionDepth(r, e, depth+1, visited)
		if sub == nil {
			return nil
		}
		f.funcs = append(f.funcs, sub)
	}
	f.d0, f.d1 = domainOr(domain)
	return f
}

func (f *stitching) eval(t float64) []float64 {
	lo, hi := f.d0, f.d1
	if math.IsNaN(t) || t < lo {
		t = lo
	}
	if t > hi {
		t = hi
	}
	i := 0
	for i < len(f.bounds) && t >= f.bounds[i] {
		i++
	}
	if i >= len(f.funcs) {
		i = len(f.funcs) - 1
	}
	// The piece's own slice of the domain, mapped onto its encoding.
	sublo := lo
	if i > 0 {
		sublo = f.bounds[i-1]
	}
	subhi := hi
	if i < len(f.bounds) {
		subhi = f.bounds[i]
	}
	e0, e1 := 0.0, 1.0
	if len(f.encode) >= 2*i+2 {
		e0, e1 = f.encode[2*i], f.encode[2*i+1]
	}
	x := e0
	if subhi != sublo {
		x = e0 + (t-sublo)/(subhi-sublo)*(e1-e0)
	}
	return f.funcs[i].eval(x)
}

// sampled reads colours out of a table. The table has one dimension for
// each input — one for a ramp, four for a recipe that turns four inks
// into three colours — and a value between its entries is interpolated
// along every dimension at once.
type sampled struct {
	samples []float64 // already scaled to 0..1, the first input varying fastest
	nOut    int
	sizes   []int
	domain  []float64 // a pair for each input
	encode  []float64 // a pair for each input: where the domain lands in the table
	decode  []float64 // a pair for each output
	rng     []float64 // a pair for each output
}

// sampledMaxInputs bounds the inputs of a table: interpolating takes two
// entries to the power of their number.
const sampledMaxInputs = 8

func loadSampled(r *Reader, d Dict, stm *rawStream, domain []float64) pdfFunction {
	if stm == nil {
		return nil
	}
	data, err := r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return nil
	}
	sizes := floatArray(r, d["Size"])
	bps, _ := toInt(r.resolve(d["BitsPerSample"]))
	rng := floatArray(r, d["Range"])
	if len(sizes) < 1 || len(sizes) > sampledMaxInputs || len(rng) < 2 {
		return nil
	}
	switch bps {
	case 1, 2, 4, 8, 12, 16, 24, 32:
	default:
		return nil
	}
	nOut := len(rng) / 2
	const maxSampledTotal int64 = 1 << 24
	if int64(nOut) > maxSampledTotal {
		return nil
	}
	f := &sampled{nOut: nOut, rng: rng[:2*nOut]}
	total := int64(nOut)
	for _, s := range sizes {
		if math.IsNaN(s) || math.IsInf(s, 0) || s < 1 || s > 1<<20 {
			return nil
		}
		n := int(s)
		if n <= 0 || n > 1<<20 {
			return nil
		}
		f.sizes = append(f.sizes, n)
		if total > maxSampledTotal/int64(n) {
			return nil
		}
		total *= int64(n)
	}
	if uint64(len(data))*8 < uint64(total)*uint64(bps) {
		return nil
	}
	m := len(f.sizes)
	for i := 0; i < m; i++ {
		lo, hi := 0.0, 1.0
		if len(domain) >= 2*i+2 && domain[2*i] != domain[2*i+1] {
			lo, hi = domain[2*i], domain[2*i+1]
		}
		f.domain = append(f.domain, lo, hi)
	}
	if enc := floatArray(r, d["Encode"]); len(enc) >= 2*m {
		f.encode = enc[:2*m]
	} else {
		for _, n := range f.sizes {
			f.encode = append(f.encode, 0, float64(n-1))
		}
	}
	if dec := floatArray(r, d["Decode"]); len(dec) >= 2*nOut {
		f.decode = dec[:2*nOut]
	} else {
		f.decode = f.rng
	}
	max := float64(uint64(1)<<uint(bps) - 1)
	br := &sampleBits{data: data}
	totalInt := int(total)
	f.samples = make([]float64, 0, totalInt)
	for i := 0; i < totalInt; i++ {
		v, ok := br.read(bps)
		if !ok {
			return nil
		}
		f.samples = append(f.samples, float64(v)/max)
	}
	return f
}

func (f *sampled) eval(t float64) []float64 { return f.evalN([]float64{t}) }

func (f *sampled) evalN(in []float64) []float64 {
	m := len(f.sizes)
	out := make([]float64, f.nOut)
	if len(in) < m {
		for c := range out {
			out[c] = clampRange(0, f.rng[2*c], f.rng[2*c+1])
		}
		return out
	}
	// Where each input falls in the table: the entry below it, and how
	// far towards the next.
	var lower [sampledMaxInputs]int
	var frac [sampledMaxInputs]float64
	for i := 0; i < m; i++ {
		t := normalize(in[i], f.domain[2*i], f.domain[2*i+1])
		pos := f.encode[2*i] + t*(f.encode[2*i+1]-f.encode[2*i])
		last := float64(f.sizes[i] - 1)
		if math.IsNaN(pos) || math.IsInf(pos, -1) || pos < 0 {
			pos = 0
		}
		if math.IsInf(pos, 1) || pos > last {
			pos = last
		}
		lo := int(pos)
		if lo < 0 {
			lo = 0
		}
		if lo >= f.sizes[i]-1 && f.sizes[i] > 1 {
			lo = f.sizes[i] - 2
		} else if lo > f.sizes[i]-1 {
			lo = f.sizes[i] - 1
		}
		lower[i] = lo
		frac[i] = pos - float64(lo)
		if math.IsNaN(frac[i]) || math.IsInf(frac[i], 0) {
			frac[i] = 0
		}
	}
	// The corners of the cell around the point, each weighted by how near
	// the point is to it.
	for corner := 0; corner < 1<<uint(m); corner++ {
		weight := 1.0
		index, stride := 0, 1
		for i := 0; i < m; i++ {
			at := lower[i]
			if corner>>uint(i)&1 == 1 {
				weight *= frac[i]
				if at < f.sizes[i]-1 {
					at++
				}
			} else {
				weight *= 1 - frac[i]
			}
			index += at * stride
			stride *= f.sizes[i]
		}
		if weight == 0 || math.IsNaN(weight) || math.IsInf(weight, 0) {
			continue
		}
		base := index * f.nOut
		if base < 0 || base+f.nOut > len(f.samples) {
			continue
		}
		for c := 0; c < f.nOut; c++ {
			out[c] += weight * f.samples[base+c]
		}
	}
	for c := 0; c < f.nOut; c++ {
		v := f.decode[2*c] + out[c]*(f.decode[2*c+1]-f.decode[2*c])
		out[c] = clampRange(v, f.rng[2*c], f.rng[2*c+1])
	}
	return out
}

// normalize maps a value in a domain onto 0..1, clamped.
func normalize(t, lo, hi float64) float64 {
	if math.IsNaN(t) || math.IsNaN(lo) || math.IsNaN(hi) || hi == lo {
		return 0
	}
	v := (t - lo) / (hi - lo)
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func domainOr(domain []float64) (float64, float64) {
	if len(domain) >= 2 && domain[1] != domain[0] {
		return domain[0], domain[1]
	}
	return 0, 1
}

// floatArray reads an array of numbers, resolving references.
func floatArray(r *Reader, v any) []float64 {
	arr, ok := r.resolve(v).(Array)
	if !ok {
		return nil
	}
	out := make([]float64, 0, len(arr))
	for _, e := range arr {
		f, ok := toFloat(r.resolve(e))
		if !ok {
			return nil
		}
		out = append(out, f)
	}
	return out
}

// sampleBits reads a run of fixed-width samples, which a sampled
// function packs end to end without regard for byte boundaries.
type sampleBits struct {
	data []byte
	pos  int // in bits
}

func (b *sampleBits) read(bits int) (uint64, bool) {
	if bits <= 0 || bits > 32 {
		return 0, false
	}
	var v uint64
	for i := 0; i < bits; i++ {
		idx := b.pos >> 3
		if idx >= len(b.data) {
			return 0, false
		}
		bit := (b.data[idx] >> uint(7-(b.pos&7))) & 1
		v = v<<1 | uint64(bit)
		b.pos++
	}
	return v, true
}
