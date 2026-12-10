package gopdf

import (
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTaggedPDFAndPDFUAAuthoringAndChecker(t *testing.T) {
	// 1. Author a clean PDF/UA-compliant tagged document using a custom Type 3
	// font (no unembedded standard-14 fonts!) with headings, paragraph, rolemap,
	// figure Alt text, and footer artifact.
	doc := New()
	doc.Compress = false
	doc.SetInfo(Info{Title: "Accessible Quarterly Report", Author: "gopdf"})
	doc.EnableTagging("en-US")
	doc.SetRoleMap(map[string]string{"Subtitle": "H2"})

	t3 := doc.NewType3Font("BodyT3", 1000)
	for _, r := range "HelloWorld123 " {
		t3.AddMaskGlyph(r, 600, func(g *Page) {
			g.Rect(100, 100, 400, 700, Fill)
		})
	}

	p := doc.AddPageSize(PageSize{W: 400, H: 500})
	p.SetFont(t3.Font(), 14)

	sect := doc.AddStructContainer("Sect", TagOptions{Title: "Overview"})
	p.BeginTag("H1", TagOptions{Parent: sect, Title: "Annual Summary"})
	p.Text(40, 60, "Hello")
	p.EndTag()

	p.BeginTag("Subtitle", TagOptions{Parent: sect, ActualText: "Q4 Highlights"})
	p.Text(40, 90, "World")
	p.EndTag()

	p.BeginTag("P", TagOptions{Parent: sect, ActualText: "Revenue grew steadily."})
	p.Text(40, 120, "123")
	p.EndTag()

	p.BeginTag("Figure", TagOptions{Parent: sect, Alt: "Bar chart of quarterly revenue"})
	p.SetFillColor(RGB(40, 100, 200))
	p.Rect(40, 150, 120, 60, Fill)
	p.EndTag()

	p.BeginArtifact("Footer")
	p.Text(40, 460, "1")
	p.EndArtifact()

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)

	if !r.Tagged() || !r.MarkedTagged() {
		t.Fatalf("Tagged=%v MarkedTagged=%v, want true/true", r.Tagged(), r.MarkedTagged())
	}
	outline := r.StructOutline()
	if len(outline) != 2 || outline[0].Level != 1 || outline[0].Text != "Annual Summary" ||
		outline[1].Level != 2 || outline[1].Text != "Q4 Highlights" {
		t.Errorf("StructOutline = %+v", outline)
	}
	stxt := r.StructText()
	if !strings.Contains(stxt, "Q4 Highlights") || !strings.Contains(stxt, "Revenue grew steadily.") || !strings.Contains(stxt, "Bar chart") {
		t.Errorf("StructText = %q", stxt)
	}
	if issues := r.CheckPDFUA(); len(issues) != 0 {
		t.Errorf("expected 0 PDF/UA issues on compliant doc, got %+v", issues)
	}

	// 2. Author a non-compliant document (missing alt, skipped heading H1->H3, unembedded font, no title/lang).
	bad := New()
	bad.EnableTagging("")
	bad.SetViewerPreferences(ViewerPreferences{DisplayDocTitle: false})
	bp := bad.AddPage()
	bp.SetFont(Helvetica, 12)
	bp.BeginTag("H1", TagOptions{Title: "One"})
	bp.Text(40, 40, "One")
	bp.EndTag()
	bp.BeginTag("H3", TagOptions{Title: "Three"})
	bp.Text(40, 60, "Three")
	bp.EndTag()
	bp.BeginTag("Figure", TagOptions{})
	bp.Rect(40, 80, 20, 20, Fill)
	bp.EndTag()
	rBad := NewReaderOrFail(t, docBytes(t, bad))
	issues := rBad.CheckPDFUA()
	codes := map[string]bool{}
	for _, iss := range issues {
		codes[iss.Code] = true
	}
	for _, want := range []string{"MISSING_LANG", "MISSING_TITLE", "DISPLAY_DOC_TITLE", "FIGURE_MISSING_ALT", "HEADING_SKIP", "UNEMBEDDED_FONT"} {
		if !codes[want] {
			t.Errorf("CheckPDFUA missed expected code %s; got %+v", want, issues)
		}
	}
}

func TestGraphicsWriteParityAgainstPoppler(t *testing.T) {
	// 200x200 page divided into 4 quadrants + Type 3 glyphs:
	// - Top-left (0..100, 0..100): Cyan rect + Yellow rect with BlendMultiply -> Green!
	// - Top-right (100..200, 0..100): Tiling pattern checkerboard (20x20 alternating red/blue).
	// - Bottom-left (0..100, 100..200): CMYK Cyan (0..50) + Spot Magenta 100% tint (50..100).
	// - Bottom-right (100..200, 100..200): Isolated knockout transparency group + custom Type 3 glyphs "AB"!
	doc := New()
	doc.Compress = false
	pat := doc.NewTilingPattern(20, 20, func(cell *Page) {
		cell.SetFillColor(RGB(220, 30, 30))
		cell.Rect(0, 0, 10, 10, Fill)
		cell.Rect(10, 10, 10, 10, Fill)
		cell.SetFillColor(RGB(30, 30, 220))
		cell.Rect(10, 0, 10, 10, Fill)
		cell.Rect(0, 10, 10, 10, Fill)
	})
	spot := doc.DefineSpotColor("BrandMagenta", [4]float64{0, 1, 0, 0})

	t3 := doc.NewType3Font("GeoT3", 1000)
	// 'A' is a colored (d0) green square; 'B' is a mask (d1) glyph inheriting red fill color!
	t3.AddGlyph('A', 1000, func(g *Page) {
		g.SetFillColor(RGB(0, 180, 0))
		g.Rect(100, 100, 800, 800, Fill)
	})
	t3.AddMaskGlyph('B', 1000, func(g *Page) {
		g.Rect(100, 100, 800, 800, Fill)
	})

	p := doc.AddPageSize(PageSize{W: 200, H: 200})

	// 1. BlendMultiply: Cyan (0,255,255) * Yellow (255,255,0) = Green (0,255,0).
	p.Push()
	p.SetFillColor(RGB(0, 255, 255))
	p.Rect(0, 0, 100, 100, Fill)
	p.SetBlendMode(BlendMultiply)
	p.SetFillColor(RGB(255, 255, 0))
	p.Rect(0, 0, 100, 100, Fill)
	p.Pop()

	// 2. Tiling pattern checkerboard in top-right (100..200, 0..100).
	p.Push()
	p.SetFillPattern(pat)
	p.Rect(100, 0, 100, 100, Fill)
	p.Pop()

	// 3. CMYK Cyan (0..50, 100..200) and Spot Magenta (50..100, 100..200).
	p.Push()
	p.SetFillCMYK(1, 0, 0, 0)
	p.Rect(0, 100, 50, 100, Fill)
	p.SetFillSpot(spot, 1.0)
	p.Rect(50, 100, 50, 100, Fill)
	p.Pop()

	// 4. Isolated knockout transparency group at 50% group opacity in bottom-right (100..200, 100..150).
	p.Push()
	p.SetAlpha(0.5, 1)
	p.BeginGroup(true, true)
	p.SetFillColor(RGB(0, 0, 255))
	p.Rect(100, 100, 100, 50, Fill)
	p.SetFillColor(RGB(255, 0, 0))
	p.Rect(120, 105, 60, 40, Fill)
	p.EndGroup()
	p.Pop()

	// 5. Authored Type 3 glyphs "AB" at (110, 190) size 36 with red fill color.
	p.Push()
	p.SetFillColor(RGB(220, 20, 20))
	p.SetFont(t3.Font(), 36)
	p.Text(110, 190, "AB")
	p.Pop()

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)

	// Text extraction must read "AB" from the authored Type 3 /ToUnicode CMap!
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatalf("PageText: %v", err)
	}
	if !strings.Contains(txt, "AB") {
		t.Errorf("PageText = %q, want to contain AB", txt)
	}

	got, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	px := func(x, y int) (uint8, uint8, uint8) {
		rr, gg, bb, _ := got.At(x, y).RGBA()
		return uint8(rr >> 8), uint8(gg >> 8), uint8(bb >> 8)
	}
	// BlendMultiply quadrant -> pure green (0,255,0).
	if r1, g1, b1 := px(50, 50); r1 > 10 || g1 < 245 || b1 > 10 {
		t.Errorf("BlendMultiply at (50,50) = (%d,%d,%d), want green", r1, g1, b1)
	}
	// Tiling pattern: (105, 5) vs (115, 5) must be opposite red/blue cells!
	pr1, _, pb1 := px(105, 5)
	pr2, _, pb2 := px(115, 5)
	if !((pr1 > 180 && pb2 > 180) || (pb1 > 180 && pr2 > 180)) {
		t.Errorf("tiling pattern cells not alternating red/blue: (105,5)=(%d,_,%d) (115,5)=(%d,_,%d)", pr1, pb1, pr2, pb2)
	}
	// CMYK Cyan at (25, 150) -> (0, 255, 255).
	if rC, gC, bC := px(25, 150); rC > 10 || gC < 245 || bC < 245 {
		t.Errorf("CMYK Cyan at (25,150) = (%d,%d,%d), want cyan", rC, gC, bC)
	}
	// Spot Magenta at (75, 150) -> (255, 0, 255).
	if rM, gM, bM := px(75, 150); rM < 245 || gM > 10 || bM < 245 {
		t.Errorf("Spot Magenta at (75,150) = (%d,%d,%d), want magenta", rM, gM, bM)
	}
	// Knockout group center (150, 125): 50% red over white (knocked out blue!) -> ~(255, 128, 128).
	if rK, gK, bK := px(150, 125); rK < 230 || math.Abs(float64(gK)-float64(bK)) > 15 {
		t.Errorf("knockout group at (150,125) = (%d,%d,%d), want pink ~(255,128,128) (blue knocked out)", rK, gK, bK)
	}
	// Type 3 glyph 'A' center (~128, 172): green (d0). Glyph 'B' center (~164, 172): red (d1)!
	if rA, gA, bA := px(128, 172); rA > 20 || gA < 160 || bA > 20 {
		t.Errorf("Type 3 d0 glyph 'A' at (128,172) = (%d,%d,%d), want green", rA, gA, bA)
	}
	if rB, gB, bB := px(164, 172); rB < 190 || gB > 30 || bB > 30 {
		t.Errorf("Type 3 d1 glyph 'B' at (164,172) = (%d,%d,%d), want red", rB, gB, bB)
	}

	// Cross-check against Poppler pdftoppm & pdftotext!
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		tmp := t.TempDir()
		pdfPath := filepath.Join(tmp, "parity.pdf")
		if err := os.WriteFile(pdfPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		prefix := filepath.Join(tmp, "out")
		if cmdOut, err := exec.Command(pdftoppm, "-png", "-r", "72", "-singlefile", pdfPath, prefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm: %v (%s)", err, cmdOut)
		}
		f, err := os.Open(prefix + ".png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		ref, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, pt := range []struct {
			name string
			x, y int
		}{
			{"BlendMultiply", 50, 50},
			{"PatternCell1", 105, 5},
			{"PatternCell2", 115, 5},
			{"KnockoutGroup", 150, 125},
			{"Type3GlyphA", 128, 172},
			{"Type3GlyphB", 164, 172},
		} {
			gr, gg, gb := px(pt.x, pt.y)
			rr, rg, rb, _ := ref.At(pt.x, pt.y).RGBA()
			if math.Abs(float64(gr)-float64(rr>>8)) > 20 ||
				math.Abs(float64(gg)-float64(rg>>8)) > 20 ||
				math.Abs(float64(gb)-float64(rb>>8)) > 20 {
				t.Errorf("%s at (%d,%d) mismatch vs Poppler: gopdf=(%d,%d,%d) poppler=(%d,%d,%d)",
					pt.name, pt.x, pt.y, gr, gg, gb, rr>>8, rg>>8, rb>>8)
			}
		}
		// CMYK/Spot colors use Poppler's built-in SWOP profile vs gopdf's naive DeviceCMYK;
		// verify Poppler independently renders process cyan and process magenta.
		cr, cg, cb, _ := ref.At(25, 150).RGBA()
		if cr>>8 > 25 || cg>>8 < 140 || cb>>8 < 200 {
			t.Errorf("Poppler CMYK Cyan = (%d,%d,%d), expected cyan", cr>>8, cg>>8, cb>>8)
		}
		mr, mg, mb, _ := ref.At(75, 150).RGBA()
		if mr>>8 < 200 || mg>>8 > 25 || mb>>8 < 110 {
			t.Errorf("Poppler Spot Magenta = (%d,%d,%d), expected magenta", mr>>8, mg>>8, mb>>8)
		}
	}
	if pdftotext, err := exec.LookPath("pdftotext"); err == nil {
		tmp := t.TempDir()
		pdfPath := filepath.Join(tmp, "parity.pdf")
		if err := os.WriteFile(pdfPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(pdftotext, pdfPath, "-").CombinedOutput()
		if err != nil {
			t.Fatalf("pdftotext: %v (%s)", err, out)
		}
		if !strings.Contains(string(out), "AB") {
			t.Errorf("pdftotext = %q, want AB", string(out))
		}
	}
}
