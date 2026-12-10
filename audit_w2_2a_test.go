package gopdf

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"math"
	"runtime"
	"strings"
	"testing"
)

// helper to build a minimal valid single-page PDF from raw indirect object bodies.
func buildRawPDFW22A(objects map[int]string, root int) []byte {
	maxNum := 0
	for n := range objects {
		if n > maxNum {
			maxNum = n
		}
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offs := make([]int, maxNum+1)
	for n := 1; n <= maxNum; n++ {
		body, ok := objects[n]
		if !ok {
			continue
		}
		offs[n] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", n, body)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", maxNum+1)
	for n := 1; n <= maxNum; n++ {
		if _, ok := objects[n]; ok {
			fmt.Fprintf(&buf, "%010d 00000 n \n", offs[n])
		} else {
			buf.WriteString("0000000000 65535 f \n")
		}
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", maxNum+1, root, xref)
	return buf.Bytes()
}

func pxNRGBA(img image.Image, x, y int) color.NRGBA {
	return color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
}

// TestAuditW22A_InlineImageLengthOverflow covers finding [83]:
// Signed integer overflow in inline image /L (/Length) and uncompressed size
// calculation must never panic with a negative slice index in PageText,
// tokenizeContent, or RenderPage.
func TestAuditW22A_InlineImageLengthOverflow(t *testing.T) {
	cases := []struct {
		name   string
		stream string
	}{
		{
			name:   "MaxInt64_L_raw",
			stream: "BI /W 1 /H 1 /BPC 8 /CS /G /L 9223372036854775807 ID x EI BT (ok) Tj ET",
		},
		{
			name:   "MaxInt64_L_filtered",
			stream: "BI /F /AHx /L 9223372036854775807 ID 00> EI BT (ok) Tj ET",
		},
		{
			name:   "HugeDimensions_uncompressed_overflow",
			stream: "BI /W 3037000500 /H 3037000500 /BPC 8 /CS /RGB ID xxx EI",
		},
		{
			name:   "MaxInt64_W_BPC_overflow",
			stream: "BI /W 9223372036854775807 /H 1 /BPC 8 /CS /G ID x EI",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Direct tokenizeContent (no recover guard, used by edit/redaction).
			toks := tokenizeContent([]byte(tc.stream))
			if len(toks) == 0 {
				t.Fatalf("tokenizeContent returned no tokens")
			}

			// Direct inlineImageData with negative/OOB from as well.
			to, after := inlineImageData(noPage, []byte(tc.stream), 10, Dict{"Length": int64(math.MaxInt64)})
			if to < 0 || after < 0 || to > len(tc.stream) || after > len(tc.stream) {
				t.Fatalf("inlineImageData out-of-range (%d, %d) for len %d", to, after, len(tc.stream))
			}

			pdf := buildRawPDFW22A(map[int]string{
				1: "<< /Type /Catalog /Pages 2 0 R >>",
				2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
				3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 50 50] /Contents 4 0 R >>",
				4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(tc.stream), tc.stream),
			}, 1)

			r := NewReaderOrFail(t, pdf)
			// PageText does not wrap with recover(), so any panic fails loudly here.
			if _, err := r.PageText(0); err != nil {
				t.Fatalf("PageText failed: %v", err)
			}
			if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true}); err != nil {
				t.Fatalf("RenderPage failed: %v", err)
			}
		})
	}

	// Verify valid /L still preserves embedded "EI" bytes inside inline image data.
	payload := []byte("ab EI cd")
	stream := append([]byte(fmt.Sprintf("BI /W 8 /H 1 /BPC 8 /CS /G /L %d ID ", len(payload))), payload...)
	stream = append(stream, []byte(" EI")...)
	from := bytes.Index(stream, []byte("ID ")) + 3
	to, after := inlineImageData(noPage, stream, from, Dict{"Length": int64(len(payload))})
	if !bytes.Equal(stream[from:to], payload) || after != len(stream) {
		t.Fatalf("valid /L parsed payload=%q after=%d, want %q and %d", stream[from:to], after, payload, len(stream))
	}
}

// TestAuditW22A_AnnotUnboundedLoopsAndSortCrossings covers finding [84]:
// Synthesized Squiggly annotations with giant / 1e17 coordinates (where ux+3==ux),
// cloudy /BE borders on giant off-page rectangles, and raster sortCrossings
// on many crossings must terminate cleanly without hanging or panicking.
func TestAuditW22A_AnnotUnboundedLoopsAndSortCrossings(t *testing.T) {
	// 1. Squiggly with [1e17, 2e17] (literal infinite loop before fix) + huge width.
	pdf := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Annots [4 0 R 5 0 R 6 0 R 7 0 R] >>",
		// Off-page 1e17 squiggly (float64(1e17)+3.0 == 1e17).
		4: "<< /Type /Annot /Subtype /Squiggly /Rect [100000000000000000 10 200000000000000000 20] /C [1 0 0] >>",
		// Partially on-page giant squiggly (0..100000).
		5: "<< /Type /Annot /Subtype /Squiggly /Rect [0 10 100000 20] /C [1 0 0] >>",
		// Huge off-page cloudy border square ([-1e9, -1e9, 1e9, 1e9]).
		6: "<< /Type /Annot /Subtype /Square /Rect [-1000000000 -1000000000 1000000000 1000000000] /BE << /S /C /I 2 >> /C [0 0 1] >>",
		// Partially visible cloudy border square crossing the page.
		7: "<< /Type /Annot /Subtype /Square /Rect [10 40 100000000 80] /BE << /S /C /I 1 >> /C [0 0.6 0] >>",
	}, 1)

	r := NewReaderOrFail(t, pdf)
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeAnnotations: true})
	if err != nil {
		t.Fatalf("RenderPage annotations: %v", err)
	}
	// Confirm the visible portion of annot 5 (red squiggly at y=10..20 PDF -> y=80..90 device)
	// and annot 7 (green cloudy border at y=40..80 PDF -> y=20..60 device) actually drew pixels.
	sawRed, sawGreen := false, false
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			c := pxNRGBA(img, x, y)
			if c.R > 200 && c.G < 80 && c.B < 80 {
				sawRed = true
			}
			if c.G > 100 && c.R < 80 && c.B < 80 {
				sawGreen = true
			}
		}
	}
	if !sawRed || !sawGreen {
		t.Errorf("visible parts of clipped annotations missing: sawRed=%v sawGreen=%v", sawRed, sawGreen)
	}

	// 2. Direct sortCrossings correctness & stability on large reverse-sorted input (>32).
	const n = 2000
	xs := make([]crossing, n)
	for i := 0; i < n; i++ {
		// Reverse-sorted with duplicate x values to verify stability.
		xs[i] = crossing{x: float64((n - 1 - i) / 4), dir: i}
	}
	sortCrossings(xs)
	for i := 1; i < len(xs); i++ {
		if xs[i].x < xs[i-1].x {
			t.Fatalf("sortCrossings out of order at %d: %v < %v", i, xs[i].x, xs[i-1].x)
		}
		if xs[i].x == xs[i-1].x && xs[i].dir < xs[i-1].dir {
			t.Fatalf("sortCrossings broke tie stability at %d: dir %d < %d", i, xs[i].dir, xs[i-1].dir)
		}
	}

	// 3. NaN/Inf safety in fillBox and addSpanIn.
	var nanPath rasterPath
	nanPath.moveTo(point{math.NaN(), 0})
	nanPath.lineTo(point{math.Inf(1), 100})
	_ = fillBox(&nanPath, 100, 100)
	cov := make([]float64, 16)
	if addSpanIn(cov, 0, 16, math.NaN(), 10, 0.25) {
		t.Errorf("addSpanIn(NaN) returned true")
	}
}

// TestAuditW22A_OCMDDAGBudgetAndMemo covers finding [85]:
// Deep exponential DAGs in OCMD /VE and nested /OCGs (and self-cycles) must
// complete deterministically in bounded visits without hanging.
func TestAuditW22A_OCMDDAGBudgetAndMemo(t *testing.T) {
	// Build a 15-level DAG with branching factor 8 (8^15 ≈ 3.5e13 paths without memo/budget)
	// for BOTH /VE and nested /OCGs, with NO /OCProperties on the catalog.
	const levels = 15
	const branch = 8

	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 40 40] /Resources << /Properties << /VE0 10 0 R /OCMD0 30 0 R /CYC 50 0 R >> >> /Contents 4 0 R >>",
		4: "",
	}
	stm := "/OC /VE0 BDC 0 0 40 40 re f EMC /OC /OCMD0 BDC 0 0 40 40 re f EMC /OC /CYC BDC 0 0 40 40 re f EMC"
	objs[4] = fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stm), stm)

	// /VE DAG: 10 is OCMD -> /VE 11 0 R -> ... -> 25 (leaf OCG 26)
	objs[10] = "<< /Type /OCMD /VE 11 0 R >>"
	for lv := 0; lv < levels; lv++ {
		objNum := 11 + lv
		nextNum := objNum + 1
		var refs []string
		for k := 0; k < branch; k++ {
			refs = append(refs, fmt.Sprintf("%d 0 R", nextNum))
		}
		objs[objNum] = fmt.Sprintf("[/And %s]", strings.Join(refs, " "))
	}
	objs[11+levels] = "<< /Type /OCG /Name (Leaf) >>"

	// Nested /OCGs DAG: 30 -> 8x 31 -> ... -> 45 (leaf OCG)
	for lv := 0; lv < levels; lv++ {
		objNum := 30 + lv
		nextNum := objNum + 1
		var refs []string
		for k := 0; k < branch; k++ {
			refs = append(refs, fmt.Sprintf("%d 0 R", nextNum))
		}
		objs[objNum] = fmt.Sprintf("<< /Type /OCMD /P /AllOn /OCGs [%s] >>", strings.Join(refs, " "))
	}
	objs[30+levels] = "<< /Type /OCG /Name (Leaf2) >>"

	// Self-referencing /VE cycle.
	objs[50] = "<< /Type /OCMD /VE 51 0 R >>"
	objs[51] = "[/And 51 0 R 51 0 R]"

	r := NewReaderOrFail(t, buildRawPDFW22A(objs, 1))
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
		t.Fatalf("RenderPage on OCMD DAGs: %v", err)
	}

	// Verify deterministic bounded visit count directly via hiddenValue.
	rn := &renderer{r: r}
	st := ocEvalState{
		active:     make(map[int]bool),
		hiddenMemo: make(map[int]bool),
		veMemo:     make(map[int]bool),
	}
	hidden, complete := rn.hiddenValue(Ref{Num: 10}, 0, &st)
	if hidden || !complete {
		t.Errorf("all-ON /VE DAG returned hidden=%v complete=%v, want false, true", hidden, complete)
	}
	if st.visits > maxOCVisits {
		t.Errorf("/VE DAG visits=%d exceeded maxOCVisits=%d", st.visits, maxOCVisits)
	}
}

// TestAuditW22A_DeviceNColorantsDAGAndICCMemo covers findings [86] and [145]:
//  1. An 8-level DeviceN /Attributes /Colorants DAG (16^8 ≈ 4.29B without guard)
//     completes immediately and rejects nested DeviceN inside /Colorants.
//  2. Repeated references to the same ICC profile stream Ref share one cached
//     *iccColorProfile pointer on the renderer.
func TestAuditW22A_DeviceNColorantsDAGAndICCMemo(t *testing.T) {
	const levels = 8
	const fanout = 16

	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 40 40] /Resources << /ColorSpace << /DN 10 0 R /ICC1 [/ICCBased 30 0 R] /ICC2 [/ICCBased 30 0 R] >> >> /Contents 4 0 R >>",
		4: "",
	}
	stm := "/DN cs 1 scn 0 0 20 20 re f /ICC1 cs 1 0 0 scn 0 0 10 10 re f /ICC2 cs 0 1 0 scn 10 0 10 10 re f"
	objs[4] = fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stm), stm)

	// 8-level DeviceN DAG with fanout 16 in /Attributes /Colorants.
	for lv := 0; lv < levels; lv++ {
		objNum := 10 + lv
		nextNum := objNum + 1
		var entries []string
		for k := 0; k < fanout; k++ {
			entries = append(entries, fmt.Sprintf("/C%d %d 0 R", k, nextNum))
		}
		objs[objNum] = fmt.Sprintf(
			"[/DeviceN [/Spot] /DeviceGray << /FunctionType 2 /Domain [0 1] /C0 [1] /C1 [0] /N 1 >> << /Colorants << %s >> >>]",
			strings.Join(entries, " "),
		)
	}
	objs[10+levels] = "[/Separation /Spot /DeviceGray << /FunctionType 2 /Domain [0 1] /C0 [1] /C1 [0] /N 1 >>]"

	// Valid sRGB ICC stream at object 30.
	iccBytes := BuildSRGBProfile()
	objs[30] = fmt.Sprintf("<< /N 3 /Length %d >>\nstream\n%s\nendstream", len(iccBytes), string(iccBytes))

	r := NewReaderOrFail(t, buildRawPDFW22A(objs, 1))
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
		t.Fatalf("RenderPage DeviceN DAG + ICC: %v", err)
	}

	// Verify nested DeviceN entries inside /Colorants were rejected per ISO 32000-1 §8.6.6.5.
	dnCS := readColorSpace(r, Ref{Num: 10}, 0)
	if dnCS == nil {
		t.Fatal("readColorSpace(DeviceN) returned nil")
	}
	if len(dnCS.colorants) != 0 {
		t.Errorf("nested DeviceN inside /Colorants accepted %d entries, want 0 (Separation only)", len(dnCS.colorants))
	}

	// Verify [145]: renderer memoizes *iccColorProfile by stream Ref across distinct inline arrays.
	rn := &renderer{r: r}
	cs1 := rn.readSpace(Array{Name("ICCBased"), Ref{Num: 30}}, 0)
	cs2 := rn.readSpace(Array{Name("ICCBased"), Ref{Num: 30}}, 0)
	if cs1 == nil || cs2 == nil || cs1.icc == nil || cs2.icc == nil {
		t.Fatalf("expected valid parsed ICC spaces, got cs1=%v cs2=%v", cs1, cs2)
	}
	if cs1.icc != cs2.icc {
		t.Errorf("expected memoized *iccColorProfile pointer reuse (%p != %p)", cs1.icc, cs2.icc)
	}
}

// TestAuditW22A_Type3RecursionAndDAGBudget covers finding [87]:
// Self-recursive Type 3 glyphs and acyclic multi-level Type 3 DAG bombs must
// terminate rapidly without hanging, and CharProcs are cached on type3Font.
func TestAuditW22A_Type3RecursionAndDAGBudget(t *testing.T) {
	// 1. Direct self-recursion: /a invokes (aaaaaaaaaa) Tj on the same Type 3 font.
	selfCharProc := "500 0 d0 BT /F1 10 Tf (aaaaaaaaaa) Tj ET"
	pageStm := "BT /F1 12 Tf 10 20 Td (a) Tj ET"
	selfPDF := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(pageStm), pageStm),
		5: "<< /Type /Font /Subtype /Type3 /FontBBox [0 0 1000 1000] /FontMatrix [0.001 0 0 0.001 0 0] /CharProcs << /a 6 0 R >> /Encoding << /Type /Encoding /Differences [97 /a] >> /FirstChar 97 /LastChar 97 /Widths [500] /Resources << /Font << /F1 5 0 R >> >> >>",
		6: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(selfCharProc), selfCharProc),
	}, 1)

	rSelf := NewReaderOrFail(t, selfPDF)
	_, repSelf, err := rSelf.RenderPageDetail(0, RenderOpts{DPI: 72, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPageDetail self-recursive Type 3: %v", err)
	}
	if repSelf.Glyphs != 1 {
		t.Errorf("self-recursive Type 3 drew %d glyphs, want exactly 1 (cycle rejected immediately)", repSelf.Glyphs)
	}

	// 2. Acyclic 10-level Type 3 DAG (g0 -> 5x g1 -> 5x g2 -> ... -> 5x g9 = 5^9 = 1.95M without budget).
	const dagDepth = 10
	dagObjs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len("BT /F1 12 Tf (a) Tj ET"), "BT /F1 12 Tf (a) Tj ET"),
	}
	var cpEntries []string
	var diffEntries []string
	var widths []string
	for lv := 0; lv < dagDepth; lv++ {
		ch := byte('a' + lv)
		gName := string(ch)
		cpObj := 10 + lv
		cpEntries = append(cpEntries, fmt.Sprintf("/%s %d 0 R", gName, cpObj))
		diffEntries = append(diffEntries, "/"+gName)
		widths = append(widths, "500")
		var proc string
		if lv+1 < dagDepth {
			nextCh := string(byte('a' + lv + 1))
			proc = fmt.Sprintf("500 0 d0 BT /F1 10 Tf (%s) Tj ET", strings.Repeat(nextCh, 5))
		} else {
			proc = "500 0 d0 0 0 100 100 re f"
		}
		dagObjs[cpObj] = fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(proc), proc)
	}
	dagObjs[5] = fmt.Sprintf(
		"<< /Type /Font /Subtype /Type3 /FontBBox [0 0 1000 1000] /FontMatrix [0.001 0 0 0.001 0 0] /CharProcs << %s >> /Encoding << /Type /Encoding /Differences [97 %s] >> /FirstChar 97 /LastChar %d /Widths [%s] /Resources << /Font << /F1 5 0 R >> >> >>",
		strings.Join(cpEntries, " "), strings.Join(diffEntries, " "), 97+dagDepth-1, strings.Join(widths, " "),
	)

	rDAG := NewReaderOrFail(t, buildRawPDFW22A(dagObjs, 1))
	_, repDAG, err := rDAG.RenderPageDetail(0, RenderOpts{DPI: 72, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPageDetail Type 3 DAG: %v", err)
	}
	if repDAG.Glyphs > maxNestedSubRuns+64 {
		t.Errorf("Type 3 DAG drew %d glyphs, expected <= %d", repDAG.Glyphs, maxNestedSubRuns+64)
	}
}

type countingFunc struct {
	calls int
}

func (f *countingFunc) eval(t float64) []float64 {
	f.calls++
	return []float64{t, 0, 1 - t}
}

func (f *countingFunc) evalN(in []float64) []float64 {
	f.calls++
	u, v := 0.0, 0.0
	if len(in) > 0 {
		u = in[0]
	}
	if len(in) > 1 {
		v = in[1]
	}
	return []float64{clamp01(u), clamp01(v), 0.5}
}

// TestAuditW22A_FuncShadeClipAndPatternBudget covers finding [88]:
// ShadingType 1 must clip its sampling domain to gs.clip and charge
// patternBudget for function evaluations.
func TestAuditW22A_FuncShadeClipAndPatternBudget(t *testing.T) {
	// 1. 1x1-pixel clip on a 1000x1000 domain must evaluate fn at most ONCE (not 262,144x!).
	dst := image.NewNRGBA(image.Rect(0, 0, 1000, 1000))
	budget := 1000
	rn := &renderer{
		r:             &Reader{},
		dst:           dst,
		w:             1000,
		h:             1000,
		patternDepth:  1,
		patternBudget: &budget,
	}
	gs := newRenderState()
	gs.ctm = matrix{1, 0, 0, 1, 0, 0}
	gs.clip = &clipMask{w: 1000, h: 1000, box: image.Rect(500, 500, 501, 501), one: true}
	d := Dict{
		"ShadingType": int64(1),
		"Domain":      Array{0.0, 1.0, 0.0, 1.0},
		"Matrix":      Array{1000.0, 0.0, 0.0, 1000.0, 0.0, 0.0},
	}
	cf := &countingFunc{}
	ok := rn.shadeFunction(&gs, d, &colorSpace{n: 3, family: "DeviceRGB"}, cf)
	if !ok {
		t.Fatal("shadeFunction returned false")
	}
	if cf.calls != 1 {
		t.Errorf("1x1 clipped shadeFunction made %d function calls, want 1", cf.calls)
	}
	if budget != 999 {
		t.Errorf("1x1 clipped shadeFunction left budget=%d, want 999", budget)
	}

	// 2. Large unclipped Type 1 shading inside a pattern cell must abort before
	// allocating/evaluating the 512x512 grid when patternBudget is insufficient.
	smallBudget := 500
	rn2 := &renderer{
		r:             &Reader{},
		dst:           dst,
		w:             1000,
		h:             1000,
		patternDepth:  1,
		patternBudget: &smallBudget,
	}
	gs2 := newRenderState()
	gs2.ctm = matrix{1, 0, 0, 1, 0, 0}
	cf2 := &countingFunc{}
	ok2 := rn2.shadeFunction(&gs2, d, &colorSpace{n: 3, family: "DeviceRGB"}, cf2)
	if !ok2 {
		t.Fatal("budget-exhausted shadeFunction returned false (would trigger shadeSolid fallback)")
	}
	if cf2.calls != 0 {
		t.Errorf("budget-exhausted shadeFunction made %d calls, want 0", cf2.calls)
	}
	if smallBudget != 0 {
		t.Errorf("budget-exhausted shadeFunction left budget=%d, want 0", smallBudget)
	}

	// 3. End-to-end 1x1-clipped tiling pattern invoking a Type 1 shading backed
	// by a Type 4 PostScript calculator function across many cells must stay fast
	// and bounded.
	psProg := "{ 2 copy add 2 div 3 1 roll pop }"
	patStm := "/Sh1 sh"
	pageStm := "q 0 0 1 1 re W n /Pattern cs /P1 scn 0 0 1 1 re f Q"
	pdf := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /Pattern << /P1 5 0 R >> >> /Contents 4 0 R >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(pageStm), pageStm),
		5: fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 1 1] /XStep 0.05 /YStep 0.05 /Resources << /Shading << /Sh1 6 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(patStm), patStm),
		6: "<< /ShadingType 1 /ColorSpace /DeviceRGB /Domain [0 1 0 1] /Matrix [1000 0 0 1000 0 0] /Function 7 0 R >>",
		7: fmt.Sprintf("<< /FunctionType 4 /Domain [0 1 0 1] /Range [0 1 0 1 0 1] /Length %d >>\nstream\n%s\nendstream", len(psProg), psProg),
	}, 1)
	if _, err := NewReaderOrFail(t, pdf).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
		t.Fatalf("RenderPage 1x1 clipped Type 1 PS shading pattern: %v", err)
	}
}

// TestAuditW22A_TextKnockoutBudgetAndNoLeak covers finding [89]:
//  1. /TK true in a small clipped tiling pattern cell allocates only the clip box
//     (and zero for clip-only/empty text) instead of full-page canvases.
//  2. An unclosed BT inside a Form XObject never leaks knockoutBase to the caller.
//  3. An ET inside a Type 3 CharProc never clears an enclosing text object's knockoutBase.
func TestAuditW22A_TextKnockoutBudgetAndNoLeak(t *testing.T) {
	// 1. Unclosed BT inside a Form XObject must NOT leak knockoutBase.
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	doc := New()
	p := doc.AddPageSize(PageSize{W: 100, H: 100})
	// Paint blue backdrop on page.
	p.SetFillColor(RGB(0, 0, 255))
	p.Rect(0, 0, 100, 100, Fill)
	// Paint 50% red rect over blue via Form XObject that leaves BT unclosed with translucent text.
	p.SetFont(font, 24)
	gid := font.ttf.cmap['A']
	p.doc.glyphUsage(p.fontIdx)[gid] = 'A'
	fName := p.resName("F", p.fontIdx+1)
	formBody := fmt.Sprintf("/GS1 gs BT /%s 24 Tf 10 10 Td <%04X> Tj", fName, gid)
	rBase := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(rBase)
	gsRef := u.AddObject(Dict{"Type": Name("ExtGState"), "ca": 0.5, "TK": true})
	// Grab the page's font dictionary so the Form can draw the glyph.
	pageRes, _ := rBase.resolve(rBase.pages[0].resources).(Dict)
	formRef := u.AddObject(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Form"),
			"BBox":      Array{0.0, 0.0, 100.0, 100.0},
			"Resources": Dict{"Font": pageRes["Font"], "ExtGState": Dict{"GS1": gsRef}},
		},
		data: []byte(formBody),
	})
	// Page content:
	// - solid green background (0, 255, 0)
	// - invoke Form with unclosed translucent BT (would leak knockoutBase = green!)
	// - paint solid blue rect (0, 0, 255) over (50, 50)
	// - paint 50% red rect (255, 0, 0) over (50, 50)
	// Without leak: 50% red over blue -> purple (128, 0, 128), G == 0!
	// With leak: 50% red over leaked green knockoutBase -> brown (128, 128, 0), G == 128!
	pageStm := "0 1 0 rg 0 0 100 100 re f /FLeak Do 0 0 1 rg 40 40 50 50 re f /GS1 gs 1 0 0 rg 40 40 50 50 re f"
	contRef := u.AddObject(&rawStream{dict: Dict{}, data: []byte(pageStm)})
	if err := u.SetPageEntry(0, "Contents", contRef); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageEntry(0, "Resources", Dict{
		"XObject":   Dict{"FLeak": formRef},
		"ExtGState": Dict{"GS1": gsRef},
		"Font":      pageRes["Font"],
	}); err != nil {
		t.Fatal(err)
	}
	var leakBuf bytes.Buffer
	if _, err := u.WriteTo(&leakBuf); err != nil {
		t.Fatal(err)
	}
	imgLeak, err := NewReaderOrFail(t, leakBuf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPage unclosed BT leak test: %v", err)
	}
	c := pxNRGBA(imgLeak, 65, 35) // inside (40..90, 40..90) PDF -> (40..90, 10..60) device
	if c.G > 10 || c.R < 100 || c.B < 100 {
		t.Errorf("unclosed BT in Form XObject leaked knockoutBase onto page: got %+v, want purple (~128,0,128)", c)
	}

	// 2. ET inside a Type 3 glyph must NOT clear enclosing BT...ET knockoutBase.
	// Two overlapping 50%-alpha black Type 3 squares in one BT...ET where glyph 'a'
	// executes an inner "BT ET" before drawing its square.
	t3Proc := "0 0 d0 BT ET 0 0 1000 1000 re f"
	t3Page := "/GS1 gs 0 g BT /F3 50 Tf 20 20 Td (aa) Tj ET"
	t3PDF := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /Font << /F3 5 0 R >> /ExtGState << /GS1 7 0 R >> >> /Contents 4 0 R >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(t3Page), t3Page),
		5: "<< /Type /Font /Subtype /Type3 /FontBBox [0 0 1000 1000] /FontMatrix [0.001 0 0 0.001 0 0] /CharProcs << /a 6 0 R >> /Encoding << /Type /Encoding /Differences [97 /a] >> /FirstChar 97 /LastChar 97 /Widths [0] >>",
		6: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(t3Proc), t3Proc),
		7: "<< /Type /ExtGState /ca 0.5 /TK true >>",
	}, 1)
	imgT3, err := NewReaderOrFail(t, t3PDF).RenderPage(0, RenderOpts{DPI: 72, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPage Type3 inner ET: %v", err)
	}
	cT3 := pxNRGBA(imgT3, 45, 55) // inside overlapped 50x50 square
	// With intact /TK true knockout, overlapping 50% black stays ~128 (NOT ~64 compounded!).
	if cT3.R < 110 || cT3.R > 145 {
		t.Errorf("inner ET in Type 3 glyph cleared enclosing knockoutBase: pixel=%+v, want ~128 gray", cT3)
	}

	// 3. Clipped tiling pattern with 49 cells and translucent text on a 1000x1000 page
	// must NOT allocate 49 full-page canvases (~200 MB).
	patCell := "/GS1 gs 7 Tr BT () Tj ET"
	patPage := "q 0 0 10 10 re W n /Pattern cs /P1 scn 0 0 10 10 re f Q"
	patPDF := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 1000 1000] /Resources << /Pattern << /P1 5 0 R >> /ExtGState << /GS1 6 0 R >> >> /Contents 4 0 R >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(patPage), patPage),
		5: fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 2 2] /XStep 2 /YStep 2 /Resources << /ExtGState << /GS1 6 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(patCell), patCell),
		6: "<< /Type /ExtGState /ca 0.5 >>",
	}, 1)
	rPat := NewReaderOrFail(t, patPDF)
	var mBefore, mAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	if _, err := rPat.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: false}); err != nil {
		t.Fatalf("RenderPage clipped pattern /TK: %v", err)
	}
	runtime.ReadMemStats(&mAfter)
	// Full-page 1000x1000 canvas is 4 MB; 49 cells would allocate ~200 MB.
	// With clip-bounded & paintsText-guarded knockout, total alloc stays well under 32 MB.
	allocDelta := mAfter.TotalAlloc - mBefore.TotalAlloc
	if allocDelta > 32<<20 {
		t.Errorf("clipped tiling pattern allocated %d bytes (>32 MiB), expected bounded allocation", allocDelta)
	}

	// 4. Clipped 10x10px tiling pattern with 49 cells drawing real translucent Type 3
	// text (IncludeText=true, default /TK true) on a 1000x1000 page must allocate
	// only 10x10px knockout snapshots instead of 49 full-page 4 MB canvases (~200 MB).
	t3Cell := "/GS1 gs BT /F3 10 Tf (a) Tj ET"
	t3Glyph := "500 0 d0 0 0 500 500 re f"
	t3PatPDF := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 1000 1000] /Resources << /Pattern << /P1 5 0 R >> >> /Contents 4 0 R >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(patPage), patPage),
		5: fmt.Sprintf("<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 2 2] /XStep 2 /YStep 2 /Resources << /ExtGState << /GS1 6 0 R >> /Font << /F3 7 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(t3Cell), t3Cell),
		6: "<< /Type /ExtGState /ca 0.5 >>",
		7: "<< /Type /Font /Subtype /Type3 /FontBBox [0 0 1000 1000] /FontMatrix [0.001 0 0 0.001 0 0] /CharProcs << /a 8 0 R >> /Encoding << /Type /Encoding /Differences [97 /a] >> /FirstChar 97 /LastChar 97 /Widths [500] >>",
		8: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(t3Glyph), t3Glyph),
	}, 1)
	rT3Pat := NewReaderOrFail(t, t3PatPDF)
	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	if _, err := rT3Pat.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true}); err != nil {
		t.Fatalf("RenderPage clipped pattern /TK IncludeText=true: %v", err)
	}
	runtime.ReadMemStats(&mAfter)
	if delta := mAfter.TotalAlloc - mBefore.TotalAlloc; delta > 32<<20 {
		t.Errorf("clipped tiling pattern with IncludeText=true allocated %d bytes (>32 MiB), expected bounded allocation", delta)
	}
}

// TestAuditW22A_MeshVerticesPerRowBounds covers finding [90]:
// Type 5 lattice mesh shadings with huge /VerticesPerRow (1<<60, 250M, or
// larger than the stream's bit count) must reject cleanly without panic or OOM.
func TestAuditW22A_MeshVerticesPerRowBounds(t *testing.T) {
	for _, vpr := range []int64{1 << 60, 250_000_000, 1_000_000, 100} {
		pdf := buildRawPDFW22A(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 50 50] /Resources << /Shading << /S1 5 0 R >> >> /Contents 4 0 R >>",
			4: "<< /Length 6 >>\nstream\n/S1 sh\nendstream",
			5: fmt.Sprintf("<< /ShadingType 5 /ColorSpace /DeviceRGB /BitsPerCoordinate 8 /BitsPerComponent 8 /VerticesPerRow %d /Decode [0 50 0 50 0 1 0 1 0 1] /Length 0 >>\nstream\n\nendstream", vpr),
		}, 1)
		r := NewReaderOrFail(t, pdf)
		if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
			t.Fatalf("RenderPage Type 5 VerticesPerRow=%d returned error (possible panic recovered): %v", vpr, err)
		}
	}
}

// TestAuditW22A_AddCircleAndStrokeWidthOverflow covers finding [91]:
// Huge annotation /BS /W, /Border widths, vector stroke widths, and direct
// addCircle(r=5e19 / +Inf / NaN) must never overflow int or panic makeslice.
func TestAuditW22A_AddCircleAndStrokeWidthOverflow(t *testing.T) {
	// Direct addCircle stress cases.
	for _, r := range []float64{5e19, 1e300, math.Inf(1), math.Inf(-1), math.NaN(), -10, 0} {
		var p rasterPath
		addCircle(&p, point{10, 10}, r)
	}

	// Synthesized Line annotation with /BS << /W 1e20 >> and vector stroke with 1e20 w.
	pageStm := "100000000000000000000 w 1 J 1 j 10 10 m 40 40 l S"
	pdf := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 50 50] /Contents 4 0 R /Annots [5 0 R] >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(pageStm), pageStm),
		5: "<< /Type /Annot /Subtype /Line /Rect [0 0 50 50] /L [10 10 40 40] /BS << /W 100000000000000000000 >> /C [1 0 0] >>",
	}, 1)
	r := NewReaderOrFail(t, pdf)
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeAnnotations: true}); err != nil {
		t.Fatalf("RenderPage huge stroke/border width: %v", err)
	}
}

// TestAuditW22A_DeviceCMYKBlendPolarity covers finding [92]:
// DeviceCMYK transparency groups must not double-complement additive RGB
// values (which inverted Darken<->Lighten, Multiply<->Screen, etc.).
func TestAuditW22A_DeviceCMYKBlendPolarity(t *testing.T) {
	renderCMYKBlend := func(bm string, ca float64, backRGB, srcRGB string) color.NRGBA {
		grpStm := fmt.Sprintf("%s rg 0 0 40 40 re f /GS1 gs %s rg 0 0 40 40 re f", backRGB, srcRGB)
		pdf := buildRawPDFW22A(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 40 40] /Resources << /XObject << /G0 5 0 R >> >> /Contents 4 0 R >>",
			4: "<< /Length 6 >>\nstream\n/G0 Do\nendstream",
			5: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 40 40] /Group << /S /Transparency /I true /CS /DeviceCMYK >> /Resources << /ExtGState << /GS1 6 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(grpStm), grpStm),
			6: fmt.Sprintf("<< /Type /ExtGState /ca %g /BM /%s >>", ca, bm),
		}, 1)
		img, err := NewReaderOrFail(t, pdf).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatalf("RenderPage DeviceCMYK %s: %v", bm, err)
		}
		return pxNRGBA(img, 20, 20)
	}

	// Darken(White, Black) must be Black (0,0,0), NOT White (255,255,255).
	if c := renderCMYKBlend("Darken", 1.0, "1 1 1", "0 0 0"); c.R > 2 || c.G > 2 || c.B > 2 {
		t.Errorf("DeviceCMYK Darken(White, Black) = %+v, want (0,0,0)", c)
	}
	// Lighten(White, Black) must be White (255,255,255), NOT Black (0,0,0).
	if c := renderCMYKBlend("Lighten", 1.0, "1 1 1", "0 0 0"); c.R < 253 || c.G < 253 || c.B < 253 {
		t.Errorf("DeviceCMYK Lighten(White, Black) = %+v, want (255,255,255)", c)
	}
	// Multiply(Red, Cyan) at alpha=1 must be Black (0,0,0), NOT White (255,255,255).
	if c := renderCMYKBlend("Multiply", 1.0, "1 0 0", "0 1 1"); c.R > 2 || c.G > 2 || c.B > 2 {
		t.Errorf("DeviceCMYK Multiply(Red, Cyan) = %+v, want (0,0,0)", c)
	}
	// Multiply(Red, 50% Cyan) must be dark red (128,0,0).
	if c := renderCMYKBlend("Multiply", 0.5, "1 0 0", "0 1 1"); c.R < 120 || c.R > 135 || c.G > 2 || c.B > 2 {
		t.Errorf("DeviceCMYK Multiply(Red, 50%% Cyan) = %+v, want ~(128,0,0)", c)
	}
	// Screen(Red, Cyan) at alpha=1 must be White (255,255,255), NOT Black (0,0,0).
	if c := renderCMYKBlend("Screen", 1.0, "1 0 0", "0 1 1"); c.R < 253 || c.G < 253 || c.B < 253 {
		t.Errorf("DeviceCMYK Screen(Red, Cyan) = %+v, want (255,255,255)", c)
	}
}

// TestAuditW22A_GroupBlendModeAndSoftMaskOnce covers finding [93]:
//  1. Caller's /BM must NOT leak into a transparency group's interior operations.
//  2. Caller's /SMask must be applied ONCE (not squared) when compositing a
//     transparency group (both isolated and non-isolated, and even if the group
//     sets /SMask /None internally).
func TestAuditW22A_GroupBlendModeAndSoftMaskOnce(t *testing.T) {
	// 1. Two overlapping white rects inside an isolated group drawn with /BM /Difference over white:
	// Interior uses blendNormal (overlap stays white), composite applies Difference(White, White) = Black (0,0,0).
	grpDiff := "1 1 1 rg 0 0 40 40 re f 1 1 1 rg 0 0 40 40 re f"
	pageDiff := "/GSDiff gs /G0 Do"
	pdfDiff := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 40 40] /Resources << /XObject << /G0 5 0 R >> /ExtGState << /GSDiff 6 0 R >> >> /Contents 4 0 R >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(pageDiff), pageDiff),
		5: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 40 40] /Group << /S /Transparency /I true /CS /DeviceRGB >> /Length %d >>\nstream\n%s\nendstream", len(grpDiff), grpDiff),
		6: "<< /Type /ExtGState /BM /Difference >>",
	}, 1)
	imgDiff, err := NewReaderOrFail(t, pdfDiff).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage group /BM /Difference: %v", err)
	}
	if c := pxNRGBA(imgDiff, 20, 20); c.R > 2 || c.G > 2 || c.B > 2 {
		t.Errorf("isolated group with /BM /Difference leaked blend mode inside group: got %+v, want (0,0,0)", c)
	}

	// 2. 50% luminosity soft mask over isolated AND non-isolated groups (including inner /SMask /None):
	// Black inside group must render at 50% opacity (~128,128,128), NOT 25% (~191,191,191).
	for _, iso := range []bool{true, false} {
		isoStr := "false"
		if iso {
			isoStr = "true"
		}
		maskStm := "0.5 g 0 0 40 40 re f"
		grpStm := "/GSNone gs 0 g 0 0 40 40 re f 0 0 40 40 re f"
		pageStm := "/GSMask gs /G0 Do"
		pdfMask := buildRawPDFW22A(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 40 40] /Resources << /XObject << /G0 5 0 R >> /ExtGState << /GSMask 6 0 R >> >> /Contents 4 0 R >>",
			4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(pageStm), pageStm),
			5: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 40 40] /Group << /S /Transparency /I %s /CS /DeviceRGB >> /Resources << /ExtGState << /GSNone 8 0 R >> >> /Length %d >>\nstream\n%s\nendstream", isoStr, len(grpStm), grpStm),
			6: "<< /Type /ExtGState /SMask << /Type /Mask /S /Luminosity /G 7 0 R >> >>",
			7: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 40 40] /Group << /S /Transparency /I true /CS /DeviceGray >> /Length %d >>\nstream\n%s\nendstream", len(maskStm), maskStm),
			8: "<< /Type /ExtGState /SMask /None >>",
		}, 1)
		imgMask, err := NewReaderOrFail(t, pdfMask).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatalf("RenderPage soft-masked group (iso=%v): %v", iso, err)
		}
		c := pxNRGBA(imgMask, 20, 20)
		if c.R < 120 || c.R > 136 || c.G < 120 || c.G > 136 || c.B < 120 || c.B > 136 {
			t.Errorf("soft-masked group (iso=%v) squared or dropped soft mask: got %+v, want ~(128,128,128)", iso, c)
		}
	}
}

// TestAuditW22A_KnockoutNoHaloAndNoAISLeak covers finding [94]:
//  1. An anti-aliased edge of opaque Red over opaque Blue inside a knockout group
//     on a White page must blend smoothly between Red and Blue with ZERO white halo.
//  2. /AIS true set inside a Form XObject must NOT leak out to the caller.
//  3. /AIS true must be respected for non-Normal blend modes inside a knockout group.
func TestAuditW22A_KnockoutNoHaloAndNoAISLeak(t *testing.T) {
	// 1. Diagonal red triangle over solid blue rect inside a knockout group over white page.
	// Every pixel inside the blue rect must have G == 0 (no white backdrop halo along diagonal edge!).
	grpStm := "0 0 1 rg 0 0 60 60 re f 1 0 0 rg 10 10 m 50 10 l 50 50 l f"
	pdfHalo := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 60 60] /Resources << /XObject << /G0 5 0 R >> >> /Contents 4 0 R >>",
		4: "<< /Length 6 >>\nstream\n/G0 Do\nendstream",
		5: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 60 60] /Group << /S /Transparency /I false /K true /CS /DeviceRGB >> /Length %d >>\nstream\n%s\nendstream", len(grpStm), grpStm),
	}, 1)
	imgHalo, err := NewReaderOrFail(t, pdfHalo).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage knockout diagonal edge: %v", err)
	}
	edgeCount := 0
	for y := 11; y < 49; y++ {
		for x := 11; x < 49; x++ {
			c := pxNRGBA(imgHalo, x, y)
			if c.G > 2 {
				t.Fatalf("knockout anti-aliased edge punched white halo at (%d,%d): %+v (want G==0)", x, y, c)
			}
			if c.R > 10 && c.R < 245 && c.B > 10 && c.B < 245 {
				edgeCount++
			}
		}
	}
	if edgeCount == 0 {
		t.Errorf("expected anti-aliased Red-to-Blue transition pixels along diagonal edge, found 0")
	}

	// 2. Form XObject setting /AIS true must NOT leak /AIS true back to the caller.
	// Caller inside knockout group paints Blue, calls Form that sets /AIS true, then paints 50% Red.
	// Without /AIS leak: /AIS is still false -> 50% Red knocks out Blue completely -> Pink (~255,128,128).
	// With /AIS leak: /AIS became true -> 50% Red blends over Blue -> Purple (~128,0,128).
	aisForm := "/GSAIS gs"
	koGroup := "0 0 1 rg 0 0 60 60 re f /FAIS Do /GS50 gs 1 0 0 rg 0 0 60 60 re f"
	pdfLeak := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 60 60] /Resources << /XObject << /G0 5 0 R >> >> /Contents 4 0 R >>",
		4: "<< /Length 6 >>\nstream\n/G0 Do\nendstream",
		5: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 60 60] /Group << /S /Transparency /I false /K true /CS /DeviceRGB >> /Resources << /XObject << /FAIS 6 0 R >> /ExtGState << /GS50 7 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(koGroup), koGroup),
		6: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 60 60] /Resources << /ExtGState << /GSAIS 8 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(aisForm), aisForm),
		7: "<< /Type /ExtGState /ca 0.5 >>",
		8: "<< /Type /ExtGState /AIS true >>",
	}, 1)
	imgLeak, err := NewReaderOrFail(t, pdfLeak).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage /AIS Form leak test: %v", err)
	}
	cLeak := pxNRGBA(imgLeak, 30, 30)
	if cLeak.R < 240 || cLeak.G < 110 || cLeak.G > 145 || cLeak.B < 110 || cLeak.B > 145 {
		t.Errorf("/AIS true leaked out of Form XObject: got %+v, want pink ~(255,128,128)", cLeak)
	}

	// 3. /AIS true vs false with non-Normal blend mode (Multiply) in a knockout group
	// over Yellow (1,1,0) backdrop: Blue first, then 50% Cyan Multiply.
	// - AIS false: f=1, q=0.5, Multiply(Yellow, Cyan)=Green -> 0.5*Green + 0.5*Yellow = (128,255,0).
	// - AIS true:  f=0.5, q=1, Multiply(Yellow, Cyan)=Green -> 0.5*Blue + 0.5*Green = (0,128,128).
	renderKOAISBM := func(ais bool) color.NRGBA {
		aisStr := "false"
		if ais {
			aisStr = "true"
		}
		pageStm := "1 1 0 rg 0 0 40 40 re f /G0 Do"
		grpStm := "0 0 1 rg 0 0 40 40 re f /GS1 gs 0 1 1 rg 0 0 40 40 re f"
		pdf := buildRawPDFW22A(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 40 40] /Resources << /XObject << /G0 5 0 R >> >> /Contents 4 0 R >>",
			4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(pageStm), pageStm),
			5: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 40 40] /Group << /S /Transparency /I false /K true /CS /DeviceRGB >> /Resources << /ExtGState << /GS1 6 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(grpStm), grpStm),
			6: fmt.Sprintf("<< /Type /ExtGState /ca 0.5 /AIS %s /BM /Multiply >>", aisStr),
		}, 1)
		img, err := NewReaderOrFail(t, pdf).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatalf("RenderPage knockout AIS=%v Multiply: %v", ais, err)
		}
		return pxNRGBA(img, 20, 20)
	}
	cBMFalse := renderKOAISBM(false)
	cBMTrue := renderKOAISBM(true)
	if cBMFalse.R < 115 || cBMFalse.G < 245 || cBMFalse.B > 10 {
		t.Errorf("knockout AIS=false Multiply = %+v, want ~(128,255,0)", cBMFalse)
	}
	if cBMTrue.R > 10 || cBMTrue.G < 115 || cBMTrue.G > 140 || cBMTrue.B < 115 || cBMTrue.B > 140 {
		t.Errorf("knockout AIS=true Multiply = %+v, want ~(0,128,128)", cBMTrue)
	}
}

// TestAuditW22A_SkipHalftoneParseWhenDisabled covers cross-slot hook [144]:
// applyExtGState must skip parseHalftone when !rn.opts.ApplyHalftones.
func TestAuditW22A_SkipHalftoneParseWhenDisabled(t *testing.T) {
	pdf := buildRawPDFW22A(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 40 40] /Resources << /ExtGState << /GS0 5 0 R >> >> /Contents 4 0 R >>",
		4: "<< /Length 28 >>\nstream\n/GS0 gs 0.5 g 0 0 40 40 re f\nendstream",
		5: "<< /Type /ExtGState /HT 6 0 R >>",
		6: "<< /Type /Halftone /HalftoneType 1 /Frequency 60 /Angle 45 /SpotFunction /Round >>",
	}, 1)
	r := NewReaderOrFail(t, pdf)
	res, _ := r.resolve(r.pages[0].resources).(Dict)

	// With ApplyHalftones=false, applyExtGState must leave gs.halftone nil.
	rnOff := &renderer{r: r, opts: RenderOpts{ApplyHalftones: false}}
	gsOff := newRenderState()
	rnOff.applyExtGState(&gsOff, res, "GS0")
	if gsOff.halftone != nil {
		t.Errorf("applyExtGState parsed halftone when ApplyHalftones=false: %+v", gsOff.halftone)
	}

	// With ApplyHalftones=true, applyExtGState parses the halftone normally.
	rnOn := &renderer{r: r, opts: RenderOpts{ApplyHalftones: true}}
	gsOn := newRenderState()
	rnOn.applyExtGState(&gsOn, res, "GS0")
	if gsOn.halftone == nil || gsOn.halftone.Type != 1 {
		t.Errorf("applyExtGState with ApplyHalftones=true failed to parse halftone: %+v", gsOn.halftone)
	}
}
