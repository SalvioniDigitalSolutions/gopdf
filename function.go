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

// loadFunction reads whatever function an object describes, or an array
// of them, one per output component.
func loadFunction(r *Reader, v any) pdfFunction {
	switch t := r.resolve(v).(type) {
	case Array:
		// An array of functions, each giving one component.
		var parts []pdfFunction
		for _, e := range t {
			f := loadFunction(r, e)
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
		return loadFunctionDict(r, t, nil)
	case *rawStream:
		return loadFunctionDict(r, t.dict, t)
	}
	return nil
}

func loadFunctionDict(r *Reader, d Dict, stm *rawStream) pdfFunction {
	kind, _ := toInt(r.resolve(d["FunctionType"]))
	domain := floatArray(r, d["Domain"])
	switch kind {
	case 0:
		return loadSampled(r, d, stm, domain)
	case 2:
		return loadExponential(r, d, domain)
	case 3:
		return loadStitching(r, d, domain)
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
	n := len(f.c0)
	if len(f.c1) < n {
		n = len(f.c1)
	}
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		out[i] = f.c0[i] + x*(f.c1[i]-f.c0[i])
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

func loadStitching(r *Reader, d Dict, domain []float64) pdfFunction {
	arr, ok := r.resolve(d["Functions"]).(Array)
	if !ok || len(arr) == 0 {
		return nil
	}
	f := &stitching{
		bounds: floatArray(r, d["Bounds"]),
		encode: floatArray(r, d["Encode"]),
	}
	for _, e := range arr {
		sub := loadFunction(r, e)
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
	if t < lo {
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
	order   int       // 1 = multilinear (default), 3 = cubic spline (ISO 32000-1 Table 40)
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
	if len(sizes) < 1 || len(sizes) > sampledMaxInputs || bps <= 0 || len(rng) < 2 {
		return nil
	}
	nOut := len(rng) / 2
	order := 1
	if ord, ok := toInt(r.resolve(d["Order"])); ok && ord == 3 {
		order = 3
	}
	f := &sampled{nOut: nOut, order: order, rng: rng[:2*nOut]}
	total := nOut
	for _, s := range sizes {
		n := int(s)
		if n <= 0 || n > 1<<20 {
			return nil
		}
		f.sizes = append(f.sizes, n)
		total *= n
		if total > 1<<24 {
			return nil
		}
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
		pos := f.encode[2*i] + t*(f.encode[2*i+1]-f.encode[2*i])
		last := float64(f.sizes[i] - 1)
		if pos < 0 {
			pos = 0
		}
		if pos > last {
			pos = last
		}
		lower[i] = int(pos)
		if lower[i] >= f.sizes[i]-1 && f.sizes[i] > 1 {
			lower[i] = f.sizes[i] - 2
		}
		frac[i] = pos - float64(lower[i])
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
		if weight == 0 {
			return
		}
		if dim == m {
			base := idx * f.nOut
			for c := 0; c < f.nOut; c++ {
				out[c] += weight * f.samples[base+c]
			}
			return
		}
		st := &stencils[dim]
		for j := 0; j < st.n; j++ {
			if st.wt[j] != 0 {
				accum(dim+1, idx+st.idx[j]*strides[dim], weight*st.wt[j])
			}
		}
	}
	accum(0, 0, 1.0)
	for c := 0; c < f.nOut; c++ {
		v := f.decode[2*c] + out[c]*(f.decode[2*c+1]-f.decode[2*c])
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
	if hi == lo {
		return 0
	}
	v := (t - lo) / (hi - lo)
	if v < 0 {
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
