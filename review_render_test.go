package gopdf

import (
	"fmt"
	"image"
	"image/color"
	"strings"
	"testing"
)

// reviewPatternPage builds a one-page document whose page has the given
// size, content and pattern resources (name -> object body, numbered from 5).
func reviewPatternPage(w, h int, content string, extra map[int]string, patterns string) []byte {
	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Resources << /Pattern << %s >> >> /Contents 4 0 R >>", w, h, patterns),
		4: auditStream("", content),
	}
	for k, v := range extra {
		objs[k] = v
	}
	return auditPDF(objs)
}

func reviewRGBA(img image.Image, x, y int) color.NRGBA {
	return color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
}

// TestReviewRenderPatternDenseTileWhole fills a page with a hatch whose
// cell holds twelve strokes, each running three cells long. A work budget
// charged per stroke box ran out a quarter of the way up the page at 72 DPI
// and left the rest blank; at 600 DPI it drew less still. The pattern must
// be drawn as evenly at the top as at the bottom, at both resolutions, and
// the next pattern fill must be drawn in its own colour.
func TestReviewRenderPatternDenseTileWhole(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("0 0 0 RG 0.5 w\n")
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&sb, "%d -12 m %d 24 l S\n", i-12, i+24)
	}
	extra := map[int]string{
		5: auditStream("/Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 12 12] /XStep 12 /YStep 12 /Resources << >>", sb.String()),
		6: auditStream("/Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 10 10] /XStep 10 /YStep 10 /Resources << >>", "1 0 0 rg 0 0 10 10 re f"),
	}
	evenly := func(t *testing.T, img image.Image) {
		t.Helper()
		b := img.Bounds()
		band := b.Dy() / 5
		top := auditDarkIn(img, image.Rect(0, 0, b.Dx(), band))
		bottom := auditDarkIn(img, image.Rect(0, b.Dy()-band, b.Dx(), b.Dy()))
		if bottom == 0 || float64(top) < 0.8*float64(bottom) {
			t.Fatalf("hatch dark pixels: top fifth %d, bottom fifth %d; want the top drawn as fully as the bottom", top, bottom)
		}
	}
	t.Run("letter at 72 dpi then a second fill", func(t *testing.T) {
		r := NewReaderOrFail(t, reviewPatternPage(612, 792,
			"/Pattern cs /H scn 0 0 612 792 re f\n/Pattern cs /R scn 100 100 50 50 re f", extra, "/H 5 0 R /R 6 0 R"))
		img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatal(err)
		}
		evenly(t, img)
		if c := reviewRGBA(img, 125, 792-125); c.R < 200 || c.G > 60 || c.B > 60 {
			t.Fatalf("second pattern fill painted %v, want red", c)
		}
	})
	t.Run("small page at 600 dpi", func(t *testing.T) {
		r := NewReaderOrFail(t, reviewPatternPage(200, 200, "/Pattern cs /H scn 0 0 200 200 re f", extra, "/H 5 0 R"))
		img, err := r.RenderPage(0, RenderOpts{DPI: 600, IncludeVector: true})
		if err != nil {
			t.Fatal(err)
		}
		evenly(t, img)
	})
}

// TestReviewRenderPatternCellClippedToBBox verifies that each pattern cell
// is clipped to its /BBox (ISO 32000-1 §8.7.3.3), as pdftoppm draws it. A
// cell whose content paints a 10x10 square inside a 5x5 box, tiled every
// 10 units, is a grid of 5x5 squares with white between them; unclipped,
// the page was painted solid.
func TestReviewRenderPatternCellClippedToBBox(t *testing.T) {
	extra := map[int]string{
		5: auditStream("/Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 5 5] /XStep 10 /YStep 10 /Resources << >>", "0 0 0 rg 0 0 10 10 re f"),
	}
	r := NewReaderOrFail(t, reviewPatternPage(100, 100, "/Pattern cs /P scn 0 0 100 100 re f", extra, "/P 5 0 R"))
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	// User (2, 2) lies inside a cell's box; user (7, 7) between boxes.
	if c := reviewRGBA(img, 2, 100-3); c.R > 60 {
		t.Fatalf("inside the cell box painted %v, want black", c)
	}
	if c := reviewRGBA(img, 7, 100-8); c.R < 200 || c.G < 200 || c.B < 200 {
		t.Fatalf("outside the cell box painted %v, want white (cell clipped to its /BBox)", c)
	}
}

// TestReviewRenderPatternManyCellsNotGrey verifies that a full-page
// pattern of small cells is tiled rather than replaced by flat grey: a
// fixed cap of 4096 cells turned a letter page of 10-point cells (about
// 5,000 of them) into a uniform 60% grey slab.
func TestReviewRenderPatternManyCellsNotGrey(t *testing.T) {
	extra := map[int]string{
		5: auditStream("/Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 10 10] /XStep 10 /YStep 10 /Resources << >>", "1 0 0 rg 0 0 5 5 re f"),
	}
	r := NewReaderOrFail(t, reviewPatternPage(612, 792, "/Pattern cs /P scn 0 0 612 792 re f", extra, "/P 5 0 R"))
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	// Device (2, 789) is user (2, 2), in the bottom-left cell's square;
	// device (7, 784) is user (7, 7), outside it.
	if c := reviewRGBA(img, 2, 789); c.R < 200 || c.G > 60 || c.B > 60 {
		t.Fatalf("pattern cell square painted %v, want red", c)
	}
	if c := reviewRGBA(img, 7, 784); c.R < 200 || c.G < 200 || c.B < 200 {
		t.Fatalf("between the squares painted %v, want white", c)
	}
	// Top-left cell: user (2, 782).
	if c := reviewRGBA(img, 2, 9); c.R < 200 || c.G > 60 || c.B > 60 {
		t.Fatalf("top-left pattern cell painted %v, want red", c)
	}
}

// TestReviewRenderPatternGroupCellsWholePage verifies that a pattern whose
// cell draws a half-transparent group is drawn over the whole page. Each
// group drew on (and was charged for) a page-sized surface, so the budget
// of a full-page fill ran out after a row of cells and the rest of the
// page was left blank.
func TestReviewRenderPatternGroupCellsWholePage(t *testing.T) {
	extra := map[int]string{
		5: auditStream("/Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 20 20] /XStep 20 /YStep 20 /Resources << /XObject << /G 7 0 R >> /ExtGState << /A << /ca 0.5 >> >> >>", "/A gs /G Do"),
		7: auditStream("/Type /XObject /Subtype /Form /BBox [0 0 10 10] /Group << /S /Transparency >> /Resources << >>", "0 0 1 rg 0 0 5 5 re f"),
	}
	r := NewReaderOrFail(t, reviewPatternPage(612, 792, "/Pattern cs /P scn 0 0 612 792 re f", extra, "/P 5 0 R"))
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []image.Point{{2, 789}, {2, 9}, {602, 9}} {
		c := reviewRGBA(img, p.X, p.Y)
		if c.R < 100 || c.R > 160 || c.B < 240 {
			t.Fatalf("pattern cell at %v painted %v, want half-transparent blue (128,128,255)", p, c)
		}
	}
}

// TestReviewCalculatorRepeatedEvaluationStable verifies that a Type 4
// function gives the same answer however many times it is evaluated. A
// cumulative work cap of 64M units, charged for every evaluation, turned
// an ordinary 200-step tint transform into its range minimum after about
// 330,000 calls: the lower part of a large Separation image, every sample
// the same, rendered black below correctly coloured rows.
func TestReviewCalculatorRepeatedEvaluationStable(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("{ ")
	for i := 0; i < 50; i++ {
		sb.WriteString("0.5 mul 2 mul ")
	}
	sb.WriteString("dup 0.5 mul }")
	steps, ok := compileCalculator([]byte(sb.String()))
	if !ok {
		t.Fatal("program did not compile")
	}
	f := &calculator{prog: steps, domain: []float64{0, 1}, rng: []float64{0, 1, 0, 1}}
	want := f.evalN([]float64{0.8})
	if len(want) != 2 || want[0] < 0.79 || want[1] < 0.39 {
		t.Fatalf("first evaluation %v, want [0.8 0.4]", want)
	}
	const calls = 400000 // 400,000 x ~200 units is past the old 64M cap
	for i := 0; i < calls; i++ {
		f.evalN([]float64{0.8})
	}
	if got := f.evalN([]float64{0.8}); got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("after %d evaluations got %v, want %v", calls, got, want)
	}
}

// TestReviewRenderFineDashDrawsWholeLine verifies that a dash pattern too
// fine to cut the whole path within the dash cap still draws the whole
// line. A [0.0005] pattern on a 200-unit line needs 400,000 dashes; the
// cap of 100,000 cut the first half and silently dropped the rest, where
// pdftoppm draws the line end to end.
func TestReviewRenderFineDashDrawsWholeLine(t *testing.T) {
	r := NewReaderOrFail(t, auditPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 4 0 R >>",
		4: auditStream("", "[0.0005] 0 d 4 w 0 100 m 200 100 l S"),
	}))
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []int{10, 100, 150, 190} {
		if c := reviewRGBA(img, x, 100); c.R > 200 {
			t.Fatalf("line at x=%d painted %v, want it drawn", x, c)
		}
	}
}

// TestReviewRenderSoftMaskClippedToBBox verifies that a soft mask's form
// is clipped to its /BBox, as pdftoppm draws it: a luminosity mask whose
// 50x50 box holds a white fill drawn over the whole page lets the masked
// red through only inside the box. Unclipped, the mask was white across
// the page and the red covered all of it.
func TestReviewRenderSoftMaskClippedToBBox(t *testing.T) {
	r := NewReaderOrFail(t, auditPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /ExtGState << /M << /SMask << /S /Luminosity /G 5 0 R >> >> >> >> /Contents 4 0 R >>",
		4: auditStream("", "/M gs 1 0 0 rg 0 0 100 100 re f"),
		5: auditStream("/Type /XObject /Subtype /Form /BBox [0 0 50 50] /Group << /S /Transparency /CS /DeviceGray >>", "1 g 0 0 100 100 re f"),
	}))
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	if c := reviewRGBA(img, 25, 75); c.R < 200 || c.G > 60 {
		t.Fatalf("inside the mask box painted %v, want red", c)
	}
	for _, p := range []image.Point{{75, 75}, {25, 25}, {75, 25}} {
		if c := reviewRGBA(img, p.X, p.Y); c.G < 200 {
			t.Fatalf("outside the mask box at %v painted %v, want white", p, c)
		}
	}
}

// TestReviewRenderZeroLengthDashesAreDots verifies that a dash pattern
// whose dashes have no length draws a dot at each under round caps
// (ISO 32000-1 §8.4.3.6), as pdftoppm does. The dash cutter stopped at
// the first zero-length dash and drew nothing at all.
func TestReviewRenderZeroLengthDashesAreDots(t *testing.T) {
	page := func(content string) image.Image {
		t.Helper()
		r := NewReaderOrFail(t, auditPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Contents 4 0 R >>",
			4: auditStream("", content),
		}))
		img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	// Dots every 8 units from x=10: 10, 18, ..., 50, ..., 82.
	img := page("4 w [0 8] 0 d 1 J 10 50 m 90 50 l S")
	for _, x := range []int{10, 50, 82} {
		if c := reviewRGBA(img, x, 49); c.R > 100 {
			t.Fatalf("round-capped zero-length dash at x=%d painted %v, want a dark dot", x, c)
		}
	}
	if c := reviewRGBA(img, 54, 49); c.R < 200 {
		t.Fatalf("between dots at x=54 painted %v, want white", c)
	}
	// Butt caps: a dash of no length draws nothing.
	img = page("4 w [0 8] 0 d 0 J 10 50 m 90 50 l S")
	if n := auditDarkIn(img, img.Bounds()); n != 0 {
		t.Fatalf("butt-capped zero-length dashes painted %d dark pixels, want none", n)
	}
}
