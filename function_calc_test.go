package gopdf

import (
	"math"
	"testing"
)

// calcFunction compiles a calculator program with as many inputs and
// outputs as asked for, each from -1000 to 1000.
func calcFunction(t *testing.T, prog string, nIn, nOut int) *calculator {
	t.Helper()
	steps, ok := compileCalculator([]byte(prog))
	if !ok {
		t.Fatalf("%q did not compile", prog)
	}
	f := &calculator{prog: steps}
	for i := 0; i < nIn; i++ {
		f.domain = append(f.domain, -1000, 1000)
	}
	for i := 0; i < nOut; i++ {
		f.rng = append(f.rng, -1000, 1000)
	}
	return f
}

// TestCalculatorOperators runs every operator the standard lists (ISO
// 32000-1, table 42) against the result PostScript gives.
func TestCalculatorOperators(t *testing.T) {
	cases := []struct {
		prog string
		in   []float64
		want []float64
	}{
		// Arithmetic.
		{"{ add }", []float64{3, 4}, []float64{7}},
		{"{ sub }", []float64{3, 4}, []float64{-1}},
		{"{ mul }", []float64{3, 4}, []float64{12}},
		{"{ div }", []float64{3, 4}, []float64{0.75}},
		{"{ pop 7 2 idiv }", []float64{0}, []float64{3}},
		{"{ pop -7 2 idiv }", []float64{0}, []float64{-3}},
		{"{ pop 5 3 mod }", []float64{0}, []float64{2}},
		{"{ pop -5 3 mod }", []float64{0}, []float64{-2}},
		{"{ neg }", []float64{4.5}, []float64{-4.5}},
		{"{ abs }", []float64{-4.5}, []float64{4.5}},
		{"{ sqrt }", []float64{16}, []float64{4}},
		{"{ exp }", []float64{9, 0.5}, []float64{3}},
		{"{ ln }", []float64{math.E}, []float64{1}},
		{"{ log }", []float64{100}, []float64{2}},
		// Angles are in degrees.
		{"{ sin }", []float64{30}, []float64{0.5}},
		{"{ cos }", []float64{60}, []float64{0.5}},
		{"{ atan }", []float64{1, 1}, []float64{45}},
		{"{ atan }", []float64{-1, 0}, []float64{270}},
		// Rounding: a half goes up, as PostScript has it.
		{"{ ceiling }", []float64{3.2}, []float64{4}},
		{"{ floor }", []float64{-4.8}, []float64{-5}},
		{"{ round }", []float64{6.5}, []float64{7}},
		{"{ round }", []float64{-6.5}, []float64{-6}},
		{"{ truncate }", []float64{-4.8}, []float64{-4}},
		{"{ cvi }", []float64{-47.8}, []float64{-47}},
		{"{ cvi cvr 2 div }", []float64{7.9}, []float64{3.5}},
		// Comparison and booleans, read through a conditional.
		{"{ eq { 1 } { 0 } ifelse }", []float64{2, 2}, []float64{1}},
		{"{ ne { 1 } { 0 } ifelse }", []float64{2, 2}, []float64{0}},
		{"{ gt { 1 } { 0 } ifelse }", []float64{3, 2}, []float64{1}},
		{"{ ge { 1 } { 0 } ifelse }", []float64{2, 2}, []float64{1}},
		{"{ lt { 1 } { 0 } ifelse }", []float64{3, 2}, []float64{0}},
		{"{ le { 1 } { 0 } ifelse }", []float64{3, 2}, []float64{0}},
		{"{ pop true false and { 1 } { 0 } ifelse }", []float64{0}, []float64{0}},
		{"{ pop true false or { 1 } { 0 } ifelse }", []float64{0}, []float64{1}},
		{"{ pop true true xor { 1 } { 0 } ifelse }", []float64{0}, []float64{0}},
		{"{ pop false not { 1 } { 0 } ifelse }", []float64{0}, []float64{1}},
		// The same four on the bits of integers.
		{"{ pop 12 10 and }", []float64{0}, []float64{8}},
		{"{ pop 12 10 or }", []float64{0}, []float64{14}},
		{"{ pop 12 10 xor }", []float64{0}, []float64{6}},
		{"{ pop 52 not }", []float64{0}, []float64{-53}},
		{"{ pop 7 3 bitshift }", []float64{0}, []float64{56}},
		{"{ pop 142 -3 bitshift }", []float64{0}, []float64{17}},
		{"{ pop 16#FF }", []float64{0}, []float64{255}},
		// A conditional with nothing to do when false.
		{"{ dup 0 lt { neg } if }", []float64{-3}, []float64{3}},
		{"{ dup 0 lt { neg } if }", []float64{3}, []float64{3}},
		// The stack.
		{"{ dup }", []float64{5}, []float64{5, 5}},
		{"{ exch }", []float64{1, 2}, []float64{2, 1}},
		{"{ pop }", []float64{1, 2}, []float64{1}},
		{"{ 2 copy }", []float64{1, 2}, []float64{1, 2, 1, 2}},
		{"{ 1 index }", []float64{1, 2}, []float64{1, 2, 1}},
		{"{ 3 1 roll }", []float64{1, 2, 3}, []float64{3, 1, 2}},
		{"{ 3 -1 roll }", []float64{1, 2, 3}, []float64{2, 3, 1}},
		{"{ 3 4 roll }", []float64{1, 2, 3}, []float64{3, 1, 2}},
		// Comments and line ends are passed over.
		{"{ % halve it\n 2 div\r}", []float64{3}, []float64{1.5}},
	}
	for _, c := range cases {
		f := calcFunction(t, c.prog, len(c.in), len(c.want))
		got := f.evalN(c.in)
		if len(got) != len(c.want) {
			t.Errorf("%s on %v = %v, want %v", c.prog, c.in, got, c.want)
			continue
		}
		for i := range got {
			if math.Abs(got[i]-c.want[i]) > 1e-9 {
				t.Errorf("%s on %v = %v, want %v", c.prog, c.in, got, c.want)
				break
			}
		}
	}
}

// TestCalculatorRefusesWhatIsNoProgram covers text a compiler must not
// take for a program.
func TestCalculatorRefusesWhatIsNoProgram(t *testing.T) {
	for _, prog := range []string{
		"",
		"add",                     // no braces
		"{ add",                   // never closed
		"{ add } }",               // closed twice
		"{ add } 1",               // something after the end
		"{ 1 moveto }",            // not one of the operators
		"{ /name }",               // a name
		"{ (text) }",              // a string
		"{ true if }",             // a conditional without its procedure
		"{ { 1 } }",               // a procedure nothing chooses
		"{ true { 1 } { 2 } if }", // two procedures and the wrong conditional
		"{ inf }",
		"{ 0x10 }",
	} {
		if _, ok := compileCalculator([]byte(prog)); ok {
			t.Errorf("%q compiled", prog)
		}
	}
}

// TestCalculatorFailureIsTheBottomOfTheRange covers programs that
// compile and cannot run: the result is the least each output may be,
// not whatever was on the stack.
func TestCalculatorFailureIsTheBottomOfTheRange(t *testing.T) {
	for _, prog := range []string{
		"{ pop pop }",            // takes more than there is
		"{ 0 div }",              // divides by nothing
		"{ true add }",           // a boolean where a number belongs
		"{ 1.5 2 idiv }",         // a real where an integer belongs
		"{ 1 { 2 } if }",         // a number where a boolean belongs
		"{ pop }",                // leaves nothing
		"{ pop true }",           // leaves a boolean
		"{ -1 sqrt }",            //
		"{ 2000 copy }",          // more than the stack holds
		"{ 1 1 10 { copy } if }", // a conditional on a number
	} {
		steps, ok := compileCalculator([]byte(prog))
		if !ok {
			t.Errorf("%q did not compile", prog)
			continue
		}
		f := &calculator{prog: steps, domain: []float64{0, 1}, rng: []float64{0.25, 1}}
		if got := f.evalN([]float64{0.5}); len(got) != 1 || got[0] != 0.25 {
			t.Errorf("%s = %v, want the bottom of the range", prog, got)
		}
	}
}

func TestCalculatorClipsToDomainAndRange(t *testing.T) {
	steps, _ := compileCalculator([]byte("{ 2 mul }"))
	f := &calculator{prog: steps, domain: []float64{0, 1}, rng: []float64{0, 1.5}}
	if got := f.eval(0.5); got[0] != 1 {
		t.Errorf("0.5 doubled = %v", got)
	}
	if got := f.eval(5); got[0] != 1.5 {
		t.Errorf("an input past the domain, doubled = %v, want 1 doubled and cut to 1.5", got)
	}
	if got := f.eval(-5); got[0] != 0 {
		t.Errorf("an input below the domain = %v", got)
	}
}

// TestCalculatorStackGrowsOnlySoFar: doubling the stack again and again
// is the one way a program without loops can ask for more than its
// length, and it is stopped.
func TestCalculatorStackGrowsOnlySoFar(t *testing.T) {
	prog := "{ "
	for i := 0; i < 40; i++ {
		prog += "dup "
	}
	for i := 0; i < 30; i++ {
		prog += "1 index 1 index 1 index 1 index 1 index 1 index 1 index 1 index " +
			"1 index 1 index 1 index 1 index 1 index 1 index 1 index 1 index " +
			"1 index 1 index 1 index 1 index 1 index 1 index 1 index 1 index " +
			"1 index 1 index 1 index 1 index 1 index 1 index 1 index 1 index 1 index "
	}
	prog += "}"
	f := calcFunction(t, prog, 1, 1)
	f.rng = []float64{0.5, 1}
	if got := f.eval(0.75); got[0] != 0.5 {
		t.Errorf("a program that overran the stack gave %v, want the bottom of the range", got)
	}
}

// onePageReader opens a document of one empty page.
func onePageReader(t *testing.T) *Reader {
	t.Helper()
	doc := New()
	doc.AddPage()
	return NewReaderOrFail(t, docBytes(t, doc))
}

// calcStream is a calculator function as a document holds it.
func calcStream(prog string, domain, rng Array) *rawStream {
	return &rawStream{
		dict: Dict{"FunctionType": int64(4), "Domain": domain, "Range": rng},
		data: []byte(prog),
	}
}

func TestCalculatorLoadsFromAStream(t *testing.T) {
	r := onePageReader(t)
	stm := calcStream("{ dup 0.5 mul exch 1 exch sub }", Array{0.0, 1.0}, Array{0.0, 1.0, 0.0, 1.0})
	f := loadFunctionDict(r, stm.dict, stm)
	if f == nil {
		t.Fatal("a calculator function did not load")
	}
	if got := f.eval(0.5); len(got) != 2 || math.Abs(got[0]-0.25) > 1e-9 || math.Abs(got[1]-0.5) > 1e-9 {
		t.Errorf("at a half = %v, want [0.25 0.5]", got)
	}
	// Without a range there is no telling how many values it gives.
	bare := calcStream("{ }", Array{0.0, 1.0}, nil)
	delete(bare.dict, "Range")
	if loadFunctionDict(r, bare.dict, bare) != nil {
		t.Error("a calculator without a range loaded")
	}
	broken := calcStream("{ 1 moveto }", Array{0.0, 1.0}, Array{0.0, 1.0})
	if loadFunctionDict(r, broken.dict, broken) != nil {
		t.Error("text that is no program loaded")
	}
}

// TestRenderSeparationThroughCalculator: a spot colour whose recipe is a
// program, as most are. Before programs were run its tint was read as a
// grey.
func TestRenderSeparationThroughCalculator(t *testing.T) {
	doc := New()
	doc.Compress = false
	page := doc.AddPage()
	page.op("/Spot cs 1 scn 60 700 80 60 re f")
	page.op("/Spot cs 0.5 scn 200 700 80 60 re f")
	page.op("/Duo cs 1 0 scn 340 700 80 60 re f")
	page.op("/Duo cs 0 1 scn 340 600 80 60 re f")
	src := withResources(t, docBytes(t, doc), func(u *Updater) Dict {
		// An orange ink: no cyan, half the tint of magenta, all of yellow.
		spot := u.add(calcStream("{ 0 exch dup 0.5 mul exch 0 }",
			Array{0.0, 1.0}, Array{0.0, 1.0, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0}))
		// Two inks, the first drawn as red and the second as blue.
		duo := u.add(calcStream("{ 0 exch }",
			Array{0.0, 1.0, 0.0, 1.0}, Array{0.0, 1.0, 0.0, 1.0, 0.0, 1.0}))
		return Dict{"ColorSpace": Dict{
			"Spot": Array{Name("Separation"), Name("Orange"), Name("DeviceCMYK"), Ref{Num: spot}},
			"Duo": Array{Name("DeviceN"), Array{Name("First"), Name("Second")},
				Name("DeviceRGB"), Ref{Num: duo}},
		}}
	})
	r := NewReaderOrFail(t, src)
	img, err := r.RenderPage(0, RenderOpts{DPI: 100, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	y := 841.89 - 730
	if rr, g, b, _ := at(t, img, 100, 100, y); rr != 255 || !near(g, 128, 2) || b != 0 {
		t.Errorf("the ink at full tint = %d,%d,%d, want orange 255,128,0", rr, g, b)
	}
	if rr, g, b, _ := at(t, img, 100, 240, y); rr != 255 || !near(g, 191, 2) || !near(b, 128, 2) {
		t.Errorf("the ink at half tint = %d,%d,%d, want 255,191,128", rr, g, b)
	}
	if rr, g, b, _ := at(t, img, 100, 380, y); rr != 255 || g != 0 || b != 0 {
		t.Errorf("the first of two inks = %d,%d,%d, want red", rr, g, b)
	}
	if rr, g, b, _ := at(t, img, 100, 380, 841.89-630); rr != 0 || g != 0 || b != 255 {
		t.Errorf("the second of two inks = %d,%d,%d, want blue: every ink reaches the function, not only the first", rr, g, b)
	}
}

// TestRenderFunctionShading: the colour of each point is a function of
// where it is. Red grows to the right and green upwards across a square
// the matrix lays on the page; outside the square nothing is painted,
// though the clip is wider.
func TestRenderFunctionShading(t *testing.T) {
	doc := New()
	doc.Compress = false
	page := doc.AddPage()
	page.op("q 50 450 400 300 re W n /Fn sh Q")
	src := withResources(t, docBytes(t, doc), func(u *Updater) Dict {
		fn := u.add(calcStream("{ 0 }", Array{0.0, 1.0, 0.0, 1.0}, Array{0.0, 1.0, 0.0, 1.0, 0.0, 1.0}))
		return Dict{"Shading": Dict{"Fn": Dict{
			"ShadingType": int64(1),
			"ColorSpace":  Name("DeviceRGB"),
			"Matrix":      Array{200.0, 0.0, 0.0, 200.0, 100.0, 500.0},
			"Function":    Ref{Num: fn},
		}}}
	})
	r := NewReaderOrFail(t, src)
	img, err := r.RenderPage(0, RenderOpts{DPI: 100, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	// The square runs from (100,500) to (300,700) in the page's own
	// coordinates, which count upwards.
	point := func(x, y float64) (uint8, uint8, uint8) {
		rr, g, b, _ := at(t, img, 100, x, 841.89-y)
		return rr, g, b
	}
	if rr, g, b := point(110, 510); !near(rr, 13, 6) || !near(g, 13, 6) || b != 0 {
		t.Errorf("near the origin = %d,%d,%d, want nearly black", rr, g, b)
	}
	if rr, g, b := point(290, 510); !near(rr, 242, 6) || !near(g, 13, 6) || b != 0 {
		t.Errorf("to the right = %d,%d,%d, want red", rr, g, b)
	}
	if rr, g, b := point(110, 690); !near(rr, 13, 6) || !near(g, 242, 6) || b != 0 {
		t.Errorf("at the top = %d,%d,%d, want green", rr, g, b)
	}
	if rr, g, b := point(200, 600); !near(rr, 128, 6) || !near(g, 128, 6) || b != 0 {
		t.Errorf("the middle = %d,%d,%d, want half of each", rr, g, b)
	}
	if rr, g, b := point(75, 600); rr != 255 || g != 255 || b != 255 {
		t.Errorf("inside the clip and outside the domain = %d,%d,%d, want the page untouched", rr, g, b)
	}
}

// TestRenderFunctionShadingKeepsEdges: a function with a step in it is
// drawn with the step where the function has it, the shading being
// asked a colour to the pixel.
func TestRenderFunctionShadingKeepsEdges(t *testing.T) {
	doc := New()
	doc.Compress = false
	page := doc.AddPage()
	page.op("/Fn sh")
	src := withResources(t, docBytes(t, doc), func(u *Updater) Dict {
		fn := u.add(calcStream("{ pop 0.5 lt { 1 0 0 } { 0 0 1 } ifelse }",
			Array{0.0, 1.0, 0.0, 1.0}, Array{0.0, 1.0, 0.0, 1.0, 0.0, 1.0}))
		return Dict{"Shading": Dict{"Fn": Dict{
			"ShadingType": int64(1),
			"ColorSpace":  Name("DeviceRGB"),
			"Matrix":      Array{200.0, 0.0, 0.0, 100.0, 100.0, 500.0},
			"Function":    Ref{Num: fn},
		}}}
	})
	r := NewReaderOrFail(t, src)
	img, err := r.RenderPage(0, RenderOpts{DPI: 100, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	y := 841.89 - 550
	if rr, _, b, _ := at(t, img, 100, 195, y); rr < 250 || b > 5 {
		t.Errorf("just left of the step = %d,_,%d, want red", rr, b)
	}
	if rr, _, b, _ := at(t, img, 100, 205, y); rr > 5 || b < 250 {
		t.Errorf("just right of the step = %d,_,%d, want blue", rr, b)
	}
}

// TestSampledFunctionOfTwoInputs: a table with a dimension for each
// input, the first varying fastest, read between its entries along both.
func TestSampledFunctionOfTwoInputs(t *testing.T) {
	r := onePageReader(t)
	stm := &rawStream{
		dict: Dict{
			"FunctionType":  int64(0),
			"Domain":        Array{0.0, 1.0, 0.0, 1.0},
			"Range":         Array{0.0, 1.0},
			"Size":          Array{int64(2), int64(2)},
			"BitsPerSample": int64(8),
		},
		// (0,0)=0  (1,0)=255  (0,1)=0  (1,1)=0
		data: []byte{0, 255, 0, 0},
	}
	f := loadFunctionDict(r, stm.dict, stm)
	if f == nil {
		t.Fatal("a table of two inputs did not load")
	}
	for _, c := range []struct{ x, y, want float64 }{
		{0, 0, 0}, {1, 0, 1}, {0, 1, 0}, {1, 1, 0},
		{0.5, 0, 0.5}, {1, 0.5, 0.5}, {0.5, 0.5, 0.25},
	} {
		if got := evalFunction(f, []float64{c.x, c.y}); math.Abs(got[0]-c.want) > 1e-9 {
			t.Errorf("at (%v,%v) = %v, want %v", c.x, c.y, got, c.want)
		}
	}
}

// TestSampledFunctionEncodeAndDecode: Encode says which part of the
// table the domain covers, Decode what its entries stand for.
func TestSampledFunctionEncodeAndDecode(t *testing.T) {
	r := onePageReader(t)
	stm := &rawStream{
		dict: Dict{
			"FunctionType":  int64(0),
			"Domain":        Array{0.0, 1.0},
			"Range":         Array{0.0, 1.0},
			"Size":          Array{int64(3)},
			"BitsPerSample": int64(8),
			"Encode":        Array{2.0, 0.0}, // the table read backwards
			"Decode":        Array{1.0, 0.0}, // and its entries upside down
		},
		data: []byte{0, 51, 255},
	}
	f := loadFunctionDict(r, stm.dict, stm)
	if f == nil {
		t.Fatal("the table did not load")
	}
	if got := f.eval(0); math.Abs(got[0]) > 1e-9 {
		t.Errorf("the start reads the last entry, 255, upside down: %v, want 0", got)
	}
	if got := f.eval(1); math.Abs(got[0]-1) > 1e-9 {
		t.Errorf("the end reads the first entry, 0, upside down: %v, want 1", got)
	}
	if got := f.eval(0.5); math.Abs(got[0]-0.8) > 1e-9 {
		t.Errorf("the middle reads 51 upside down: %v, want 0.8", got)
	}
}

// TestSampledFunctionCubicOrder3 verifies ISO 32000-1 Table 40 Order=3 cubic
// spline interpolation across boundary and interior intervals in 1D and 2D,
// plus linear fallback when Size < 4.
func TestSampledFunctionCubicOrder3(t *testing.T) {
	r := onePageReader(t)

	// 1D quadratic y(x) = x^2 sampled at 5 points (0, 0.25, 0.5, 0.75, 1.0)
	// with 16-bit precision: cubic spline must recover interior AND boundary
	// midpoints accurately (whereas linear interpolation errs by 1/64 = 0.0156).
	var buf1D []byte
	for i := 0; i < 5; i++ {
		x := float64(i) / 4.0
		v := uint16(math.Round(x * x * 65535.0))
		buf1D = append(buf1D, byte(v>>8), byte(v))
	}
	stm1D := &rawStream{
		dict: Dict{
			"FunctionType":  int64(0),
			"Domain":        Array{0.0, 1.0},
			"Range":         Array{0.0, 1.0},
			"Size":          Array{int64(5)},
			"BitsPerSample": int64(16),
			"Order":         int64(3),
		},
		data: buf1D,
	}
	f1D := loadFunctionDict(r, stm1D.dict, stm1D)
	if f1D == nil {
		t.Fatal("1D Order=3 function did not load")
	}
	for _, x := range []float64{0.0, 0.125, 0.25, 0.375, 0.5, 0.625, 0.75, 0.875, 1.0} {
		got := f1D.eval(x)[0]
		want := x * x
		if math.Abs(got-want) > 1e-3 {
			t.Errorf("1D cubic f(%.3f) = %.6f, want %.6f", x, got, want)
		}
	}

	// 2D tensor-product cubic spline for z(x, y) = 0.5*(x^2 + y^2) on 4x4 grid.
	var buf2D []byte
	for j := 0; j < 4; j++ {
		y := float64(j) / 3.0
		for i := 0; i < 4; i++ {
			x := float64(i) / 3.0
			v := uint16(math.Round(0.5 * (x*x + y*y) * 65535.0))
			buf2D = append(buf2D, byte(v>>8), byte(v))
		}
	}
	stm2D := &rawStream{
		dict: Dict{
			"FunctionType":  int64(0),
			"Domain":        Array{0.0, 1.0, 0.0, 1.0},
			"Range":         Array{0.0, 1.0},
			"Size":          Array{int64(4), int64(4)},
			"BitsPerSample": int64(16),
			"Order":         int64(3),
		},
		data: buf2D,
	}
	f2D := loadFunctionDict(r, stm2D.dict, stm2D)
	if f2D == nil {
		t.Fatal("2D Order=3 function did not load")
	}
	got2D := evalFunction(f2D, []float64{0.5, 0.5})[0]
	want2D := 0.25
	if math.Abs(got2D-want2D) > 1e-3 {
		t.Errorf("2D cubic f(0.5, 0.5) = %.6f, want %.6f", got2D, want2D)
	}

	// Size < 4 with Order=3 gracefully falls back to linear interpolation.
	stmSmall := &rawStream{
		dict: Dict{
			"FunctionType":  int64(0),
			"Domain":        Array{0.0, 1.0},
			"Range":         Array{0.0, 1.0},
			"Size":          Array{int64(2)},
			"BitsPerSample": int64(8),
			"Order":         int64(3),
		},
		data: []byte{0, 255},
	}
	fSmall := loadFunctionDict(r, stmSmall.dict, stmSmall)
	if got := fSmall.eval(0.5)[0]; math.Abs(got-0.5) > 1e-3 {
		t.Errorf("Size=2 Order=3 fallback f(0.5) = %.6f, want 0.5", got)
	}
}
