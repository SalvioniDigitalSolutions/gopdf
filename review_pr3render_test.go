package gopdf

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"os"
	"runtime"
	"strings"
	"testing"
)

// Regression tests for the review of PR #3's rendering, image and font
// changes. Each one fails on the code before its fix.

// reviewJPXStream builds a codestream of tiny tiles: a picture one sample
// high, tiled one sample to a tile, in many components of many wavelet
// levels, each subsampled so coarsely that most tiles hold nothing of
// it. Every tile-part is fourteen bytes; every tile still lays out every
// resolution and sub-band of every component.
func reviewJPXStream(tiles int, poc bool) []byte {
	var b []byte
	u16 := func(v int) { b = binary.BigEndian.AppendUint16(b, uint16(v)) }
	u32 := func(v int) { b = binary.BigEndian.AppendUint32(b, uint32(v)) }
	const comps = 32
	u16(0xFF4F)
	u16(0xFF51)
	u16(38 + 3*comps)
	u16(0)
	u32(65535) // width
	u32(1)     // height
	u32(0)
	u32(0)
	u32(1) // tile width
	u32(1) // tile height
	u32(0)
	u32(0)
	u16(comps)
	for i := 0; i < comps; i++ {
		b = append(b, 7, 255, 255)
	}
	u16(0xFF52) // COD: 32 levels
	u16(12)
	b = append(b, 0, 0)
	u16(1)
	b = append(b, 0, 32, 2, 2, 0, 1)
	u16(0xFF5C) // QCD: derived
	u16(5)
	b = append(b, 0x41)
	u16(20 << 11)
	if poc {
		// 256 stretches in resolution-position-component order over
		// every resolution and component.
		u16(0xFF5F)
		u16(2 + 7*256)
		for i := 0; i < 256; i++ {
			b = append(b, 0, 0)
			u16(1)
			b = append(b, 33, comps, 2)
		}
	}
	for i := 0; i < tiles; i++ {
		u16(0xFF90)
		u16(10)
		u16(i)
		u32(14)
		b = append(b, 0, 1)
		u16(0xFF93)
	}
	u16(0xFFD9)
	return b
}

// TestReviewPR3RenderJPXTileStructureBudget: a stream of 600 fourteen-byte
// tile-parts declaring 32 components of 32 wavelet levels made the
// decoder lay out 600 x 32 x 33 resolutions and four times as many
// sub-bands — half a megabyte of structure per tile, which over the
// 65535 tiles a 1.2 MB stream can name is tens of gigabytes and minutes.
// The resolutions and sub-bands are now paid for out of the budget the
// precincts and code-blocks come from, and the stream is refused.
func TestReviewPR3RenderJPXTileStructureBudget(t *testing.T) {
	_, err := decodeJPX(reviewJPXStream(600, false))
	if !errors.Is(err, errJPXBudget) {
		t.Fatalf("decodeJPX = %v, want the budget error", err)
	}
}

// TestReviewPR3RenderJPXEmptyStretchesAreCounted: in the position-first
// orders, the walk over components and resolutions to collect precincts
// cost no budget where a resolution had none, so a stretch over 32
// components and 33 empty resolutions was free — and 256 of them in
// every one of thousands of tiles was a CPU hang.
func TestReviewPR3RenderJPXEmptyStretchesAreCounted(t *testing.T) {
	tc := func() *jpxTileComp {
		c := &jpxTileComp{}
		for r := 0; r < 33; r++ {
			c.res = append(c.res, &jpxRes{})
		}
		return c
	}
	tile := &jpxTile{params: jpxParams{layers: 1}}
	for c := 0; c < 32; c++ {
		tile.comps = append(tile.comps, tc())
	}
	for _, prog := range []int{2, 3, 4} {
		d := &jpxDecoder{packetSteps: 500}
		ok := d.readStretch(tile, &jpxBits{}, jpxProgression{prog: prog, res1: 33, comp1: 32, layers: 1})
		if ok || !d.workOut {
			t.Errorf("order %d: %d (component, resolution) pairs walked under a limit of 500 "+
				"without running out (ok=%v, ops=%d)", prog, 32*33, ok, 500-d.packetSteps)
		}
	}
}

// TestReviewPR3RenderJPXPacketBudgetIsAnError: running out of the packet
// budget ended the tile quietly and the picture was returned as if whole,
// with every packet past the limit missing. It is an error now.
func TestReviewPR3RenderJPXPacketBudgetIsAnError(t *testing.T) {
	data, err := os.ReadFile("testdata/jpx/tiles_lossy.j2k")
	if err != nil {
		t.Skip(err)
	}
	d := &jpxDecoder{tiles: map[int]*jpxTile{}, budget: jpxMaxPartBytes, packetSteps: 20}
	if err := d.parse(data); err != nil {
		t.Fatal(err)
	}
	if _, err := d.decode(&jpxImage{alpha: -1}); !errors.Is(err, errJPXBudget) {
		t.Fatalf("decode with the packet budget exhausted = %v, want the budget error", err)
	}
	// With the budget the stream's own size earns, it decodes.
	if _, err := decodeJPX(data); err != nil {
		t.Fatalf("decodeJPX: %v", err)
	}
}

// TestReviewPR3RenderNestedTilingPatternsAreBounded: each tiling-pattern
// fill was held to 4096 cells, but a cell that fills with another
// pattern multiplies the two, and nothing counted the total: two levels
// of 3721 cells ran the innermost cell 13.8 million times, and every
// level more multiplies that again. The page now has a budget of cells
// shared by every fill. The innermost cell shows one glyph in a font the
// page does not have, so the report's Missing count is how many times it
// ran.
func TestReviewPR3RenderNestedTilingPatternsAreBounded(t *testing.T) {
	doc := New()
	doc.Compress = false
	page := doc.AddPageSize(PageSize{W: 100, H: 100})
	page.op("/Pattern cs /P1 scn 0 0 60 60 re f")
	src := withResources(t, docBytes(t, doc), func(u *Updater) Dict {
		pattern := func(content string, res Dict) int {
			return u.add(&rawStream{
				dict: Dict{
					"Type": Name("Pattern"), "PatternType": int64(1),
					"PaintType": int64(1), "TilingType": int64(1),
					"BBox":  Array{0.0, 0.0, 1.0, 1.0},
					"XStep": 1.0, "YStep": 1.0,
					"Resources": res,
				},
				data: []byte(content),
			})
		}
		inner := pattern("BT /Absent 1 Tf (x) Tj ET\n", Dict{})
		outer := pattern("/Pattern cs /P2 scn 0 0 60 60 re f\n",
			Dict{"Pattern": Dict{"P2": Ref{Num: inner}}})
		return Dict{"Pattern": Dict{"P1": Ref{Num: outer}}}
	})
	r := NewReaderOrFail(t, src)
	_, rep, err := r.RenderPageDetail(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Missing == 0 {
		t.Fatal("the innermost pattern cell never ran; the test is not testing anything")
	}
	if rep.Missing > maxPatternCells {
		t.Fatalf("the innermost pattern cell ran %d times, past the page's %d cells",
			rep.Missing, maxPatternCells)
	}
}

// TestReviewPR3RenderHalftoneType5DoesNotNest: a type 5 halftone may not
// hold another type 5 (ISO 32000-1 §10.5.5.6). PageHalftones followed
// one into another four levels deep, so a type 5 that named itself k
// times was parsed k^5 times — a hundred names, ten billion parses — and
// every threshold stream it named was decoded and kept once per name.
func TestReviewPR3RenderHalftoneType5DoesNotNest(t *testing.T) {
	doc := New()
	doc.AddPageSize(PageSize{W: 100, H: 100})
	src := withResources(t, docBytes(t, doc), func(u *Updater) Dict {
		thresholds := u.add(&rawStream{
			dict: Dict{"HalftoneType": int64(6), "Width": int64(2), "Height": int64(2)},
			data: []byte{64, 192, 128, 255},
		})
		self := u.add(nil)
		u.set(self, Dict{
			"HalftoneType": int64(5),
			"Default":      Dict{"HalftoneType": int64(1), "Frequency": 60.0, "Angle": 45.0, "SpotFunction": Name("Round")},
			"Cyan":         Ref{Num: thresholds},
			"Magenta":      Ref{Num: thresholds},
			"Nested":       Ref{Num: self},
		})
		return Dict{"ExtGState": Dict{"G": Dict{"HT": Ref{Num: self}}}}
	})
	r := NewReaderOrFail(t, src)
	hts, err := r.PageHalftones(0)
	if err != nil {
		t.Fatal(err)
	}
	h := hts["G"]
	if h == nil || h.Type != 5 {
		t.Fatalf("halftone = %+v", h)
	}
	if n := h.Colorants["Nested"]; n != nil {
		t.Errorf("a type 5 halftone was taken as a colorant of a type 5 (%d colorants of its own)", len(n.Colorants))
	}
	c, m := h.Colorants["Cyan"], h.Colorants["Magenta"]
	if c == nil || m == nil || len(c.Thresholds) != 4 || len(m.Thresholds) != 4 {
		t.Fatalf("Cyan %+v, Magenta %+v", c, m)
	}
	if &c.Thresholds[0] != &m.Thresholds[0] {
		t.Errorf("one threshold stream named twice was decoded and kept twice")
	}
}

// TestReviewPR3RenderGraphicsStateLoadsOnce: every gs operator loaded the
// dictionary's transfer function and halftone afresh, decoding their
// streams each time, so a few bytes of "/G gs" repeated made the decoder
// inflate and expand the same stream over and over — here a megabyte of
// samples, eight megabytes once expanded, a hundred times.
func TestReviewPR3RenderGraphicsStateLoadsOnce(t *testing.T) {
	const n = 1 << 20
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(make([]byte, n))
	zw.Close()
	doc := New()
	doc.Compress = false
	page := doc.AddPageSize(PageSize{W: 50, H: 50})
	page.op(strings.Repeat("/G gs ", 100) + "0 0 0 rg 0 0 10 10 re f")
	src := withResources(t, docBytes(t, doc), func(u *Updater) Dict {
		tr := u.add(&rawStream{
			dict: Dict{"FunctionType": int64(0), "Domain": Array{0.0, 1.0}, "Range": Array{0.0, 1.0},
				"Size": Array{int64(n)}, "BitsPerSample": int64(8), "Filter": Name("FlateDecode")},
			data: append([]byte(nil), z.Bytes()...),
		})
		ht := u.add(&rawStream{
			dict: Dict{"HalftoneType": int64(6), "Width": int64(1024), "Height": int64(1024),
				"Filter": Name("FlateDecode")},
			data: append([]byte(nil), z.Bytes()...),
		})
		return Dict{"ExtGState": Dict{"G": Dict{"TR": Ref{Num: tr}, "HT": Ref{Num: ht}}}}
	})
	r := NewReaderOrFail(t, src)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	// Loaded once: a megabyte inflated twice and eight expanded. A
	// hundred times over is close to a gigabyte.
	if got := after.TotalAlloc - before.TotalAlloc; got > 200<<20 {
		t.Errorf("rendering allocated %d MB; the graphics state was loaded for every gs", got>>20)
	}
}

// TestReviewPR3RenderCalculatorLengthIsBounded: a calculator program had
// no bound on its length, and is run once for every colour asked of it —
// every pixel of an image it tints, up to 262144 points of a function
// shading. Its text compresses to almost nothing, so a few hundred bytes
// of stream held a program of a million operators, and a page with one
// shading on it ran for hours.
func TestReviewPR3RenderCalculatorLengthIsBounded(t *testing.T) {
	long := "{ " + strings.Repeat("1 pop ", 2100) + "}"
	if _, ok := compileCalculator([]byte(long)); ok {
		t.Errorf("a program of %d operators compiled", 2*2100)
	}
	// One of an honest length still does.
	short := "{ " + strings.Repeat("1 pop ", 500) + "}"
	if _, ok := compileCalculator([]byte(short)); !ok {
		t.Errorf("a program of %d operators did not compile", 2*500)
	}
}

// FuzzJBIG2Halftone starts from the halftone streams alone — a pattern
// dictionary and a halftone region drawing it, on square and tilted
// grids, arithmetic and MMR — so mutation spends its time on the grid
// sizes, the grid vector, the skip plane and the grey-code planes rather
// than having to find them. A decoded page is always the page asked for.
func FuzzJBIG2Halftone(f *testing.F) {
	for _, c := range jbig2Cases() {
		if strings.Contains(c.name, "halftone") {
			f.Add(c.data, c.globals)
		}
	}
	f.Fuzz(func(t *testing.T, data, globals []byte) {
		out, err := decodeJBIG2(data, globals, jbW, jbH)
		if err == nil && len(out) != jbW*jbH {
			t.Fatalf("a %dx%d page decoded to %d pixels", jbW, jbH, len(out))
		}
	})
}

// TestReviewPR3RenderSeparationNoneLeavesNoMark: a Separation whose
// colorant is /None "shall never produce any visible output" (ISO 32000-1
// §8.6.6.4), but its tint was run through the alternate space like any
// ink's and painted — here solid black. The /Black square beside it is
// the control. Poppler leaves the /None square white.
func TestReviewPR3RenderSeparationNoneLeavesNoMark(t *testing.T) {
	doc := New()
	doc.Compress = false
	page := doc.AddPageSize(PageSize{W: 100, H: 100})
	page.op("/None cs 1 scn 10 10 30 30 re f /None CS 1 SCN 4 w 10 60 m 40 60 l S " +
		"/Black cs 1 scn 60 10 30 30 re f")
	src := withResources(t, docBytes(t, doc), func(u *Updater) Dict {
		ink := func(name string) Array {
			return Array{Name("Separation"), Name(name), Name("DeviceGray"), Dict{
				"FunctionType": int64(2), "Domain": Array{0.0, 1.0},
				"C0": Array{1.0}, "C1": Array{0.0}, "N": 1.0}}
		}
		return Dict{"ColorSpace": Dict{"None": ink("None"), "Black": ink("Black")}}
	})
	r := NewReaderOrFail(t, src)
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	if v, _, _, _ := at(t, img, 72, 75, 75); v > 10 {
		t.Fatalf("the /Black control square is %d, not black", v)
	}
	if v, _, _, _ := at(t, img, 72, 25, 75); v != 255 {
		t.Errorf("a fill in a /None separation left a mark: %d", v)
	}
	if v, _, _, _ := at(t, img, 72, 25, 40); v != 255 {
		t.Errorf("a stroke in a /None separation left a mark: %d", v)
	}
}

// TestReviewPR3RenderLongDashedPathStaysDashed: past 100000 dash steps a
// whole path was drawn solid. A dotted grid is one path of many lines —
// here 150 lines of 2800 points dashed [4 4], 105000 steps — and came
// out as solid bars. The allowance now comes from the path's own
// segments, each counted at most the picture's diagonal long.
func TestReviewPR3RenderLongDashedPathStaysDashed(t *testing.T) {
	doc := New()
	doc.Compress = false
	page := doc.AddPageSize(PageSize{W: 3000, H: 700})
	var b strings.Builder
	b.WriteString("0 G 2 w [4 4] 0 d ")
	for i := 0; i < 150; i++ {
		y := 20 + 4*i
		b.WriteString(" ")
		b.WriteString(itoa(50) + " " + itoa(y) + " m " + itoa(2850) + " " + itoa(y) + " l")
	}
	b.WriteString(" S")
	page.op(b.String())
	r := NewReaderOrFail(t, docBytes(t, doc))
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	if v, _, _, _ := at(t, img, 72, 52, 700-20); v > 64 {
		t.Fatalf("a dash of the first line is %d, not ink", v)
	}
	if v, _, _, _ := at(t, img, 72, 56, 700-20); v < 192 {
		t.Errorf("a gap of the first line is %d: the path was drawn solid", v)
	}
}
