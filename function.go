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

const (
	maxFunctionDepth  = 16
	maxFunctionNodes  = 512
	maxFunctionVisits = 1024
	maxFunctionArray  = 64
)

type funcLoadState struct {
	active map[Ref]bool
	memo   map[Ref]pdfFunction
	nodes  int
	visits int
}

func newFuncLoadState() *funcLoadState {
	return &funcLoadState{
		active: make(map[Ref]bool),
		memo:   make(map[Ref]pdfFunction),
	}
}

// loadFunction reads whatever function an object describes, or an array
// of them, one per output component.
func loadFunction(r *Reader, v any) pdfFunction {
	return loadFunctionWithState(r, v, 0, false, newFuncLoadState())
}

func loadFunctionWithState(r *Reader, v any, depth int, inArray bool, st *funcLoadState) pdfFunction {
	if r == nil || depth > maxFunctionDepth || st.visits >= maxFunctionVisits {
		return nil
	}
	st.visits++
	ref, isRef := v.(Ref)
	if isRef {
		if st.active[ref] {
			return nil
		}
		if cached, ok := st.memo[ref]; ok {
			if inArray {
				if _, isArr := cached.(*sideBySide); isArr {
					return nil
				}
			}
			return cached
		}
		st.active[ref] = true
		defer delete(st.active, ref)
	}
	if st.nodes >= maxFunctionNodes {
		return nil
	}
	st.nodes++

	var res pdfFunction
	switch t := r.resolve(v).(type) {
	case Array:
		if inArray {
			return nil
		}
		if len(t) == 0 || len(t) > maxFunctionArray {
			if isRef {
				st.memo[ref] = nil
			}
			return nil
		}
		// An array of functions, each giving one component.
		parts := make([]pdfFunction, 0, len(t))
		for _, e := range t {
			f := loadFunctionWithState(r, e, depth+1, true, st)
			if f == nil {
				if isRef {
					st.memo[ref] = nil
				}
				return nil
			}
			parts = append(parts, f)
		}
		res = &sideBySide{parts: parts}
	case Dict:
		res = loadFunctionDictWithState(r, t, nil, depth, st)
	case *rawStream:
		res = loadFunctionDictWithState(r, t.dict, t, depth, st)
	}
	if isRef {
		st.memo[ref] = res
	}
	return res
}

func loadFunctionDict(r *Reader, d Dict, stm *rawStream) pdfFunction {
	return loadFunctionDictWithState(r, d, stm, 0, newFuncLoadState())
}

func loadFunctionDictWithState(r *Reader, d Dict, stm *rawStream, depth int, st *funcLoadState) pdfFunction {
	kind, _ := toInt(r.resolve(d["FunctionType"]))
	domain := floatArray(r, d["Domain"])
	switch kind {
	case 0:
		return loadSampled(r, d, stm, domain)
	case 2:
		return loadExponential(r, d, domain)
	case 3:
		return loadStitchingWithState(r, d, domain, depth, st)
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
	if v, ok := toFloat(r.resolve(d["N"])); ok && v != 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
		f.n = v
	}
	if len(f.c0) == 0 {
		f.c0 = []float64{0}
	}
	if len(f.c1) == 0 {
		f.c1 = []float64{1}
	}
	for i, v := range f.c0 {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			f.c0[i] = 0
		}
	}
	for i, v := range f.c1 {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			f.c1[i] = 0
		}
	}
	f.d0, f.d1 = domainOr(domain)
	return f
}

func (f *exponential) eval(t float64) []float64 {
	t = normalize(t, f.d0, f.d1)
	x := t
	if f.n != 1 {
		x = math.Pow(t, f.n)
		if math.IsNaN(x) || math.IsInf(x, 0) {
			if math.IsInf(x, 1) {
				x = 1
			} else {
				x = 0
			}
		}
	}
	n := len(f.c0)
	if len(f.c1) < n {
		n = len(f.c1)
	}
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		diff := f.c1[i] - f.c0[i]
		var v float64
		if math.IsInf(diff, 0) {
			v = (1-x)*f.c0[i] + x*f.c1[i]
		} else {
			v = f.c0[i] + x*diff
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			v = f.c0[i]
			if math.IsNaN(v) || math.IsInf(v, 0) {
				v = 0
			}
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

func loadStitchingWithState(r *Reader, d Dict, domain []float64, depth int, st *funcLoadState) pdfFunction {
	arr, ok := r.resolve(d["Functions"]).(Array)
	if !ok || len(arr) == 0 || len(arr) > maxFunctionNodes {
		return nil
	}
	f := &stitching{
		bounds: floatArray(r, d["Bounds"]),
		encode: floatArray(r, d["Encode"]),
	}
	if !allFinite(f.bounds) || !allFinite(f.encode) {
		return nil
	}
	for _, e := range arr {
		sub := loadFunctionWithState(r, e, depth+1, true, st)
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
		u := normalize(t, sublo, subhi)
		span := e1 - e0
		if math.IsInf(span, 0) {
			x = (1-u)*e0 + u*e1
		} else {
			x = e0 + u*span
		}
		if math.IsNaN(x) || math.IsInf(x, 0) {
			x = e0
		}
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
	order   int       // 1 = multilinear (default), 3 = cubic spline (ISO 32000-1 Table 40)
	domain  []float64 // a pair for each input
	encode  []float64 // a pair for each input: where the domain lands in the table
	decode  []float64 // a pair for each output
	rng     []float64 // a pair for each output
}

// sampledMaxInputs bounds the inputs of a table: interpolating takes two
// entries to the power of their number.
// sampledMaxSamples caps total samples in one Type 0 function (8 MiB max).
const (
	sampledMaxInputs  = 8
	sampledMaxSamples = 1 << 20
)

func allFinite(vals []float64) bool {
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

func loadSampled(r *Reader, d Dict, stm *rawStream, domain []float64) pdfFunction {
	if stm == nil {
		return nil
	}
	sizes := floatArray(r, d["Size"])
	bps, _ := toInt(r.resolve(d["BitsPerSample"]))
	rng := floatArray(r, d["Range"])
	// ISO 32000-1 Table 40: valid BitsPerSample values are 1, 2, 4, 8, 12, 16, 24, 32.
	switch bps {
	case 1, 2, 4, 8, 12, 16, 24, 32:
	default:
		return nil
	}
	if len(sizes) < 1 || len(sizes) > sampledMaxInputs || len(rng) < 2 {
		return nil
	}
	nOut := len(rng) / 2
	if !allFinite(rng[:2*nOut]) {
		return nil
	}
	order := 1
	if ord, ok := toInt(r.resolve(d["Order"])); ok && ord == 3 {
		order = 3
	}
	f := &sampled{nOut: nOut, order: order, rng: rng[:2*nOut]}
	total := nOut
	if total <= 0 || total > sampledMaxSamples {
		return nil
	}
	for _, s := range sizes {
		if math.IsNaN(s) || math.IsInf(s, 0) || s < 1 || s > float64(sampledMaxSamples) {
			return nil
		}
		n := int(s)
		if n <= 0 || n > sampledMaxSamples/total {
			return nil
		}
		f.sizes = append(f.sizes, n)
		total *= n
	}
	m := len(f.sizes)
	for i := 0; i < m; i++ {
		lo, hi := 0.0, 1.0
		if len(domain) >= 2*i+2 &&
			!math.IsNaN(domain[2*i]) && !math.IsNaN(domain[2*i+1]) &&
			!math.IsInf(domain[2*i], 0) && !math.IsInf(domain[2*i+1], 0) &&
			domain[2*i] != domain[2*i+1] {
			lo, hi = domain[2*i], domain[2*i+1]
		}
		f.domain = append(f.domain, lo, hi)
	}
	if enc := floatArray(r, d["Encode"]); len(enc) >= 2*m && allFinite(enc[:2*m]) {
		f.encode = enc[:2*m]
	} else {
		for _, n := range f.sizes {
			f.encode = append(f.encode, 0, float64(n-1))
		}
	}
	if dec := floatArray(r, d["Decode"]); len(dec) >= 2*nOut && allFinite(dec[:2*nOut]) {
		f.decode = dec[:2*nOut]
	} else {
		f.decode = f.rng
	}
	data, err := r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return nil
	}
	needBits := uint64(total) * uint64(bps)
	if uint64(len(data)) < (needBits+7)/8 {
		return nil
	}
	max := float64(uint64(1)<<uint(bps) - 1)
	br := &sampleBits{data: data}
	f.samples = make([]float64, 0, total)
	for i := 0; i < total; i++ {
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
		e0, e1 := f.encode[2*i], f.encode[2*i+1]
		span := e1 - e0
		var pos float64
		if math.IsInf(span, 0) {
			pos = (1-t)*e0 + t*e1
		} else {
			pos = e0 + t*span
		}
		last := float64(f.sizes[i] - 1)
		if math.IsNaN(pos) || math.IsInf(pos, -1) || pos <= 0 {
			pos = 0
		} else if math.IsInf(pos, 1) || pos >= last {
			pos = last
		}
		if f.sizes[i] <= 1 {
			lower[i] = 0
			frac[i] = 0
		} else {
			lo := int(pos)
			if lo < 0 {
				lo = 0
			}
			if lo > f.sizes[i]-2 {
				lo = f.sizes[i] - 2
			}
			lower[i] = lo
			fr := pos - float64(lo)
			if math.IsNaN(fr) || fr < 0 {
				fr = 0
			} else if fr > 1 {
				fr = 1
			}
			frac[i] = fr
		}
	}
	// Compute per-dimension interpolation stencils (2 points for linear, up to
	// 4 points for cubic spline when Order == 3 and Size >= 4).
	type dimStencil struct {
		n   int
		idx [4]int
		wt  [4]float64
	}
	var stencils [sampledMaxInputs]dimStencil
	useCubic := f.order == 3 && m <= 4
	for i := 0; i < m; i++ {
		n := f.sizes[i]
		k := lower[i]
		t := frac[i]
		if n <= 1 {
			stencils[i] = dimStencil{n: 1, idx: [4]int{0}, wt: [4]float64{1}}
		} else if useCubic && n >= 4 {
			stencils[i].n, stencils[i].idx, stencils[i].wt = cubicStencil(k, n, t)
		} else {
			stencils[i] = dimStencil{
				n:   2,
				idx: [4]int{k, k + 1},
				wt:  [4]float64{1 - t, t},
			}
		}
	}
	var strides [sampledMaxInputs]int
	stride := 1
	for i := 0; i < m; i++ {
		strides[i] = stride
		stride *= f.sizes[i]
	}
	var accum func(dim, idx int, weight float64)
	accum = func(dim, idx int, weight float64) {
		if weight == 0 || math.IsNaN(weight) {
			return
		}
		if dim == m {
			base := idx * f.nOut
			if base < 0 || base+f.nOut > len(f.samples) {
				return
			}
			for c := 0; c < f.nOut; c++ {
				out[c] += weight * f.samples[base+c]
			}
			return
		}
		st := &stencils[dim]
		for j := 0; j < st.n; j++ {
			if st.wt[j] != 0 && !math.IsNaN(st.wt[j]) {
				accum(dim+1, idx+st.idx[j]*strides[dim], weight*st.wt[j])
			}
		}
	}
	accum(0, 0, 1.0)
	for c := 0; c < f.nOut; c++ {
		d0, d1 := f.decode[2*c], f.decode[2*c+1]
		dspan := d1 - d0
		var v float64
		if math.IsInf(dspan, 0) {
			v = (1-out[c])*d0 + out[c]*d1
		} else {
			v = d0 + out[c]*dspan
		}
		out[c] = clampRange(v, f.rng[2*c], f.rng[2*c+1])
	}
	return out
}

// cubicStencil returns the Catmull-Rom cubic Hermite interpolation stencil
// (indices and weights summing to 1) at position k+t inside [0, n-1] for n >= 4.
// At boundary intervals (k == 0 or k == n-2), one-sided quadratic endpoint
// tangents preserve exactness for linear and quadratic curves.
func cubicStencil(k, n int, t float64) (int, [4]int, [4]float64) {
	t2 := t * t
	t3 := t2 * t
	h00 := 2*t3 - 3*t2 + 1
	h10 := t3 - 2*t2 + t
	h01 := -2*t3 + 3*t2
	h11 := t3 - t2
	if k == 0 {
		return 3, [4]int{0, 1, 2}, [4]float64{
			h00 - 1.5*h10 - 0.5*h11,
			h01 + 2.0*h10,
			-0.5*h10 + 0.5*h11,
		}
	}
	if k >= n-2 {
		return 3, [4]int{n - 3, n - 2, n - 1}, [4]float64{
			-0.5*h10 + 0.5*h11,
			h00 - 2.0*h11,
			h01 + 0.5*h10 + 1.5*h11,
		}
	}
	return 4, [4]int{k - 1, k, k + 1, k + 2}, [4]float64{
		-0.5 * h10,
		h00 - 0.5*h11,
		h01 + 0.5*h10,
		0.5 * h11,
	}
}

// normalize maps a value in a domain onto 0..1, clamped.
func normalize(t, lo, hi float64) float64 {
	if math.IsNaN(t) || math.IsNaN(lo) || math.IsNaN(hi) || math.IsInf(lo, 0) || math.IsInf(hi, 0) || hi == lo {
		return 0
	}
	span := hi - lo
	var v float64
	if math.IsInf(span, 0) {
		halfLo, halfHi := lo*0.5, hi*0.5
		halfSpan := halfHi - halfLo
		if math.IsNaN(halfSpan) || math.IsInf(halfSpan, 0) || halfSpan == 0 {
			return 0
		}
		v = (t*0.5 - halfLo) / halfSpan
	} else {
		v = (t - lo) / span
	}
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func domainOr(domain []float64) (float64, float64) {
	if len(domain) >= 2 &&
		!math.IsNaN(domain[0]) && !math.IsNaN(domain[1]) &&
		!math.IsInf(domain[0], 0) && !math.IsInf(domain[1], 0) &&
		domain[1] != domain[0] {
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
