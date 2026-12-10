package gopdf

import (
	"math"
	"strconv"
	"sync"
	"sync/atomic"
)

// Evaluating a PostScript calculator function (ISO 32000-1, 7.10.5).
//
// The fourth kind of function is a program: numbers, some forty
// operators and two conditionals, between braces. It has no loops and no
// names, so a program runs once from its first token to its last and the
// work it can do is bounded by its length. A spot colour's tint is very
// often one of these — the recipe that turns an ink into process colours
// — and so is the colour of a shading that is neither a line nor a
// circle.
//
// The program is compiled once, since a shading asks for a colour many
// thousands of times.

// calcKind is what a value on the calculator's stack is. PostScript
// tells an integer from a real, and some operators take only one.
type calcKind uint8

const (
	calcInt calcKind = iota
	calcReal
	calcBool
)

type calcValue struct {
	v    float64 // a boolean is 1 or 0
	kind calcKind
}

// calcStep is one compiled step: a value to push, an operator, or a
// conditional with the procedures it chooses between.
type calcStep struct {
	op    string // "" pushes val
	val   calcValue
	then  []calcStep
	other []calcStep // ifelse only
}

// calcStackMax bounds the stack. The standard asks a reader for a
// hundred; "copy" with a large count is the only way past any bound.
const (
	calcStackMax        = 1024
	calcMaxProgramBytes = 64 << 10 // 64 KiB max calculator source text
	// calcMaxTokens bounds a program's length. A program is run for every
	// colour asked of it — every pixel of an image in a space it tints,
	// hundreds of thousands of points of a function shading — so its
	// length multiplies everything; and its text, being repetitive,
	// compresses to nothing, so a stream of a few bytes could hold a
	// program of millions of operators. The ones producers write run to
	// dozens.
	calcMaxTokens      = 4096     // max tokens per Type 4 program
	calcMaxSteps       = 4096     // max compiled steps per Type 4 program
	calcMaxWorkPerEval = 8192     // max interpreter work units per evalN call
	calcMaxTotalWork   = 64 << 20 // cumulative budget for work beyond calcFreeWorkPerEval
	// calcFreeWorkPerEval is how much work an evaluation may do without
	// spending the cumulative budget. A function is evaluated once per
	// pixel or sample, so an ordinary program run over a large image adds
	// up to far more than any fixed total; charging it would turn the end
	// of the image into the range's minimum. Only programs heavier than
	// this, which no producer writes, spend the budget, and the work of
	// the rest stays proportional to the pixels evaluated.
	calcFreeWorkPerEval = 1024
)

var calcMachinePool = sync.Pool{
	New: func() any {
		return &calcMachine{stack: make([]calcValue, 0, 64)}
	},
}

// calculator is a compiled program with its domain and range.
type calculator struct {
	prog      []calcStep
	domain    []float64
	rng       []float64
	totalWork atomic.Int64
}

func loadCalculator(r *Reader, d Dict, stm *rawStream, domain []float64) pdfFunction {
	if stm == nil {
		return nil
	}
	rng := floatArray(r, d["Range"])
	if len(domain) < 2 || len(rng) < 2 {
		return nil // both are required of this kind
	}
	nIn := len(domain) / 2
	nOut := len(rng) / 2
	if !allFinite(domain[:2*nIn]) || !allFinite(rng[:2*nOut]) {
		return nil
	}
	data, err := r.decodeStream(stm.dict, stm.data)
	if err != nil || len(data) > calcMaxProgramBytes {
		return nil
	}
	prog, ok := compileCalculator(data)
	if !ok {
		return nil
	}
	return &calculator{prog: prog, domain: domain[:2*nIn], rng: rng[:2*nOut]}
}

// compileCalculator reads a program's text. It reports false for
// anything that is not one.
func compileCalculator(data []byte) ([]calcStep, bool) {
	if len(data) > calcMaxProgramBytes {
		return nil, false
	}
	toks, ok := calculatorTokens(data)
	if !ok || len(toks) < 2 || toks[0] != "{" {
		return nil, false
	}
	stepCount := 0
	prog, next, ok := compileCalcBlock(toks, 1, 0, &stepCount)
	if !ok || next != len(toks) {
		return nil, false
	}
	return prog, true
}

// calculatorTokens splits a program into braces, numbers and operators.
func calculatorTokens(data []byte) ([]string, bool) {
	var toks []string
	i := 0
	for i < len(data) {
		c := data[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == 0:
			i++
			continue
		case c == '%':
			for i < len(data) && data[i] != '\n' && data[i] != '\r' {
				i++
			}
			continue
		case c == '{' || c == '}':
			if len(toks) >= calcMaxTokens {
				return nil, false
			}
			toks = append(toks, string(c))
			i++
			continue
		}
		j := i
		for j < len(data) && !isCalcDelimiter(data[j]) {
			j++
		}
		if len(toks) >= calcMaxTokens {
			return nil, false
		}
		toks = append(toks, string(data[i:j]))
		i = j
	}
	return toks, len(toks) > 0
}

func isCalcDelimiter(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', '\f', 0, '{', '}', '%':
		return true
	}
	return false
}

// compileCalcBlock compiles the tokens after an opening brace up to the
// brace that closes it, and returns the position after that brace.
func compileCalcBlock(toks []string, at, depth int, stepCount *int) ([]calcStep, int, bool) {
	if depth > 64 {
		return nil, 0, false
	}
	var out []calcStep
	addStep := func(s calcStep) bool {
		*stepCount++
		if *stepCount > calcMaxSteps {
			return false
		}
		out = append(out, s)
		return true
	}
	for at < len(toks) {
		tok := toks[at]
		switch {
		case tok == "}":
			return out, at + 1, true
		case tok == "{":
			// A procedure is only ever an operand of a conditional.
			first, next, ok := compileCalcBlock(toks, at+1, depth+1, stepCount)
			if !ok || next >= len(toks) {
				return nil, 0, false
			}
			if toks[next] == "if" {
				if !addStep(calcStep{op: "if", then: first}) {
					return nil, 0, false
				}
				at = next + 1
				continue
			}
			if toks[next] != "{" {
				return nil, 0, false
			}
			second, after, ok := compileCalcBlock(toks, next+1, depth+1, stepCount)
			if !ok || after >= len(toks) || toks[after] != "ifelse" {
				return nil, 0, false
			}
			if !addStep(calcStep{op: "ifelse", then: first, other: second}) {
				return nil, 0, false
			}
			at = after + 1
			continue
		case tok == "if" || tok == "ifelse":
			return nil, 0, false // a conditional without its procedures
		case tok == "true":
			if !addStep(calcStep{val: calcValue{1, calcBool}}) {
				return nil, 0, false
			}
		case tok == "false":
			if !addStep(calcStep{val: calcValue{0, calcBool}}) {
				return nil, 0, false
			}
		case calculatorOps[tok]:
			if !addStep(calcStep{op: tok}) {
				return nil, 0, false
			}
		default:
			v, ok := parseCalcNumber(tok)
			if !ok {
				return nil, 0, false
			}
			if !addStep(calcStep{val: v}) {
				return nil, 0, false
			}
		}
		at++
	}
	return nil, 0, false // the closing brace never came
}

// parseCalcNumber reads an integer, a real, or a number written in
// another base as PostScript writes it ("16#FF").
func parseCalcNumber(s string) (calcValue, bool) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n < math.MinInt32 || n > math.MaxInt32 {
			return calcValue{float64(n), calcReal}, true // too large for an integer
		}
		return calcValue{float64(n), calcInt}, true
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '#' {
			continue
		}
		base, err := strconv.Atoi(s[:i])
		if err != nil || base < 2 || base > 36 {
			return calcValue{}, false
		}
		n, err := strconv.ParseUint(s[i+1:], base, 32)
		if err != nil {
			return calcValue{}, false
		}
		return calcValue{float64(int32(uint32(n))), calcInt}, true
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9', c == '.', c == '-', c == '+', c == 'e', c == 'E':
		default:
			return calcValue{}, false // ParseFloat would take "inf" and hexadecimal
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return calcValue{}, false
	}
	return calcValue{f, calcReal}, true
}

func (f *calculator) eval(t float64) []float64 { return f.evalN([]float64{t}) }

// evalN runs the program on its inputs. A program that fails — too few
// values on the stack, a boolean where a number belongs — gives the
// bottom of its range, which is what an ink that is not there looks
// like, rather than a colour made up of whatever was left on the stack.
func (f *calculator) evalN(in []float64) []float64 {
	nIn := len(f.domain) / 2
	nOut := len(f.rng) / 2
	out := make([]float64, nOut)
	for i := range out {
		out[i] = clampRange(0, f.rng[2*i], f.rng[2*i+1])
	}
	if len(in) < nIn || f.totalWork.Load() >= calcMaxTotalWork {
		return out
	}
	m := calcMachinePool.Get().(*calcMachine)
	m.stack = m.stack[:0]
	m.work = 0
	defer func() {
		if m.work > calcFreeWorkPerEval {
			f.totalWork.Add(int64(m.work - calcFreeWorkPerEval))
		}
		if cap(m.stack) > calcStackMax {
			m.stack = make([]calcValue, 0, 64)
		} else {
			m.stack = m.stack[:0]
		}
		calcMachinePool.Put(m)
	}()
	for i := 0; i < nIn; i++ {
		m.stack = append(m.stack, calcValue{clampRange(in[i], f.domain[2*i], f.domain[2*i+1]), calcReal})
	}
	if !m.run(f.prog) || len(m.stack) < nOut {
		return out
	}
	top := m.stack[len(m.stack)-nOut:]
	for _, v := range top {
		if v.kind == calcBool || math.IsNaN(v.v) || math.IsInf(v.v, 0) {
			return out
		}
	}
	for i, v := range top {
		out[i] = clampRange(v.v, f.rng[2*i], f.rng[2*i+1])
	}
	return out
}

func clampRange(v, lo, hi float64) float64 {
	if math.IsNaN(lo) || math.IsInf(lo, 0) {
		lo = 0
	}
	if math.IsNaN(hi) || math.IsInf(hi, 0) {
		hi = lo
	}
	if lo > hi {
		lo, hi = hi, lo
	}
	if math.IsNaN(v) || v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

type calcMachine struct {
	stack []calcValue
	work  int
}

func (m *calcMachine) charge(n int) bool {
	m.work += n
	return m.work <= calcMaxWorkPerEval
}

func (m *calcMachine) run(prog []calcStep) bool {
	for i := range prog {
		if !m.charge(1) {
			return false
		}
		s := &prog[i]
		switch s.op {
		case "":
			if len(m.stack) >= calcStackMax {
				return false
			}
			m.stack = append(m.stack, s.val)
		case "if", "ifelse":
			c, ok := m.pop()
			if !ok || c.kind != calcBool {
				return false
			}
			branch := s.then
			if c.v == 0 {
				branch = s.other // nil for "if"
			}
			if !m.run(branch) {
				return false
			}
		default:
			if !m.apply(s.op) {
				return false
			}
		}
	}
	return true
}

func (m *calcMachine) pop() (calcValue, bool) {
	if len(m.stack) == 0 {
		return calcValue{}, false
	}
	v := m.stack[len(m.stack)-1]
	m.stack = m.stack[:len(m.stack)-1]
	return v, true
}

// num pops a number.
func (m *calcMachine) num() (calcValue, bool) {
	v, ok := m.pop()
	return v, ok && v.kind != calcBool
}

// integer pops an integer.
func (m *calcMachine) integer() (int64, bool) {
	v, ok := m.pop()
	if !ok || v.kind != calcInt {
		return 0, false
	}
	return int64(v.v), true
}

func (m *calcMachine) push(v float64, kind calcKind) bool {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return false
	}
	m.stack = append(m.stack, calcValue{v, kind})
	return true
}

func (m *calcMachine) pushBool(b bool) bool {
	v := 0.0
	if b {
		v = 1
	}
	m.stack = append(m.stack, calcValue{v, calcBool})
	return true
}

// intResult keeps an integer an integer while it still fits in one.
func intResult(v float64, a, b calcValue) calcKind {
	if a.kind == calcInt && b.kind == calcInt && math.Abs(v) <= math.MaxInt32 {
		return calcInt
	}
	return calcReal
}

const degrees = math.Pi / 180

func (m *calcMachine) apply(op string) bool {
	switch op {
	// --- two numbers to one ---
	case "add", "sub", "mul", "div", "exp", "atan":
		b, ok1 := m.num()
		a, ok2 := m.num()
		if !ok1 || !ok2 {
			return false
		}
		switch op {
		case "add":
			return m.push(a.v+b.v, intResult(a.v+b.v, a, b))
		case "sub":
			return m.push(a.v-b.v, intResult(a.v-b.v, a, b))
		case "mul":
			return m.push(a.v*b.v, intResult(a.v*b.v, a, b))
		case "div":
			if b.v == 0 {
				return false
			}
			return m.push(a.v/b.v, calcReal)
		case "exp":
			return m.push(math.Pow(a.v, b.v), calcReal)
		default: // atan: the angle of num/den, in degrees from 0 to 360
			if a.v == 0 && b.v == 0 {
				return false
			}
			deg := math.Atan2(a.v, b.v) / degrees
			if deg < 0 {
				deg += 360
			}
			return m.push(deg, calcReal)
		}
	case "idiv", "mod", "bitshift":
		b, ok1 := m.integer()
		a, ok2 := m.integer()
		if !ok1 || !ok2 {
			return false
		}
		switch op {
		case "idiv":
			if b == 0 {
				return false
			}
			q := a / b
			if q < math.MinInt32 || q > math.MaxInt32 {
				return false
			}
			return m.push(float64(q), calcInt)
		case "mod":
			if b == 0 {
				return false
			}
			return m.push(float64(a%b), calcInt)
		default:
			x := int32(a)
			switch {
			case b >= 32 || b <= -32:
				x = 0
			case b >= 0:
				x = int32(uint32(x) << uint(b))
			default:
				x = int32(uint32(x) >> uint(-b))
			}
			return m.push(float64(x), calcInt)
		}

	// --- one number to one ---
	case "abs", "neg", "ceiling", "floor", "round", "truncate":
		a, ok := m.num()
		if !ok {
			return false
		}
		switch op {
		case "abs":
			v := math.Abs(a.v)
			kind := a.kind
			if kind == calcInt && (v < math.MinInt32 || v > math.MaxInt32) {
				kind = calcReal
			}
			return m.push(v, kind)
		case "neg":
			v := -a.v
			kind := a.kind
			if kind == calcInt && (v < math.MinInt32 || v > math.MaxInt32) {
				kind = calcReal
			}
			return m.push(v, kind)
		case "ceiling":
			return m.push(math.Ceil(a.v), a.kind)
		case "floor":
			return m.push(math.Floor(a.v), a.kind)
		case "round":
			return m.push(math.Floor(a.v+0.5), a.kind) // a half goes up
		default:
			return m.push(math.Trunc(a.v), a.kind)
		}
	case "sqrt", "sin", "cos", "ln", "log", "cvr", "cvi":
		a, ok := m.num()
		if !ok {
			return false
		}
		switch op {
		case "sqrt":
			if a.v < 0 {
				return false
			}
			return m.push(math.Sqrt(a.v), calcReal)
		case "sin":
			return m.push(math.Sin(a.v*degrees), calcReal)
		case "cos":
			return m.push(math.Cos(a.v*degrees), calcReal)
		case "ln":
			if a.v <= 0 {
				return false
			}
			return m.push(math.Log(a.v), calcReal)
		case "log":
			if a.v <= 0 {
				return false
			}
			return m.push(math.Log10(a.v), calcReal)
		case "cvr":
			return m.push(a.v, calcReal)
		default:
			t := math.Trunc(a.v)
			if math.Abs(t) > math.MaxInt32 {
				return false
			}
			return m.push(t, calcInt)
		}

	// --- comparison ---
	case "eq", "ne":
		b, ok1 := m.pop()
		a, ok2 := m.pop()
		if !ok1 || !ok2 {
			return false
		}
		same := a.v == b.v && (a.kind == calcBool) == (b.kind == calcBool)
		return m.pushBool(same == (op == "eq"))
	case "gt", "ge", "lt", "le":
		b, ok1 := m.num()
		a, ok2 := m.num()
		if !ok1 || !ok2 {
			return false
		}
		switch op {
		case "gt":
			return m.pushBool(a.v > b.v)
		case "ge":
			return m.pushBool(a.v >= b.v)
		case "lt":
			return m.pushBool(a.v < b.v)
		default:
			return m.pushBool(a.v <= b.v)
		}

	// --- booleans, or the bits of integers ---
	case "and", "or", "xor":
		b, ok1 := m.pop()
		a, ok2 := m.pop()
		if !ok1 || !ok2 || a.kind != b.kind || a.kind == calcReal {
			return false
		}
		x, y := int32(a.v), int32(b.v)
		var z int32
		switch op {
		case "and":
			z = x & y
		case "or":
			z = x | y
		default:
			z = x ^ y
		}
		return m.push(float64(z), a.kind)
	case "not":
		a, ok := m.pop()
		if !ok || a.kind == calcReal {
			return false
		}
		if a.kind == calcBool {
			return m.pushBool(a.v == 0)
		}
		return m.push(float64(^int32(a.v)), calcInt)

	// --- the stack ---
	case "pop":
		_, ok := m.pop()
		return ok
	case "dup":
		if len(m.stack) == 0 || len(m.stack) >= calcStackMax {
			return false
		}
		m.stack = append(m.stack, m.stack[len(m.stack)-1])
		return true
	case "exch":
		n := len(m.stack)
		if n < 2 {
			return false
		}
		m.stack[n-1], m.stack[n-2] = m.stack[n-2], m.stack[n-1]
		return true
	case "copy":
		n, ok := m.integer()
		if !ok || n < 0 || n > int64(len(m.stack)) || int64(len(m.stack))+n > calcStackMax {
			return false
		}
		ni := int(n)
		if !m.charge(ni) {
			return false
		}
		m.stack = append(m.stack, m.stack[len(m.stack)-ni:]...)
		return true
	case "index":
		n, ok := m.integer()
		if !ok || n < 0 || n >= int64(len(m.stack)) || len(m.stack) >= calcStackMax {
			return false
		}
		m.stack = append(m.stack, m.stack[len(m.stack)-1-int(n)])
		return true
	case "roll":
		j, ok1 := m.integer()
		n, ok2 := m.integer()
		if !ok1 || !ok2 || n < 0 || n > int64(len(m.stack)) {
			return false
		}
		if n == 0 {
			return true
		}
		if !m.charge(int(n)) {
			return false
		}
		// The top n values turn j places towards the top, rotated in-place
		// via three reversals with zero heap allocations.
		part := m.stack[len(m.stack)-int(n):]
		k := int(((j % n) + n) % n)
		if k == 0 {
			return true
		}
		reverseCalcValues(part)
		reverseCalcValues(part[:k])
		reverseCalcValues(part[k:])
		return true
	}
	return false
}

func reverseCalcValues(s []calcValue) {
	for l, r := 0, len(s)-1; l < r; l, r = l+1, r-1 {
		s[l], s[r] = s[r], s[l]
	}
}
