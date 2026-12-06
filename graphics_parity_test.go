package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestICCBasedColorSpaceWriteAndRender(t *testing.T) {
	// Build a minimal sRGB Matrix/TRC ICC profile (using existing test helper in icc_test.go).
	iccProfile := buildSyntheticSRGBICC(false)
	doc := New()
	doc.SetPageSize(PageSize{W: 100, H: 100})
	iccCS, err := doc.DefineICCColorSpace(iccProfile, 3, "")
	if err != nil {
		t.Fatalf("DefineICCColorSpace: %v", err)
	}
	if _, err := doc.DefineICCColorSpace(nil, 3, ""); err == nil {
		t.Error("expected error for empty ICC profile")
	}
	if _, err := doc.DefineICCColorSpace(iccProfile, 2, ""); err == nil {
		t.Error("expected error for invalid N=2")
	}
	p := doc.AddPage()
	p.SetFillICC(iccCS, 0.9, 0.1, 0.1)
	p.Rect(0, 0, 100, 100, Fill)
	p.SetStrokeICC(iccCS, 0.1, 0.1, 0.9)
	p.SetLineWidth(6)
	p.Rect(10, 10, 80, 80, Stroke)

	pdfBytes := docBytes(t, doc)
	if !bytes.Contains(pdfBytes, []byte("/ICCBased")) {
		t.Fatal("expected /ICCBased in PDF output")
	}
	img, err := NewReaderOrFail(t, pdfBytes).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage ICCBased: %v", err)
	}
	rr, gg, bb, _ := img.At(50, 50).RGBA()
	if rr>>8 < 180 || gg>>8 > 80 || bb>>8 > 80 {
		t.Errorf("ICCBased fill at (50,50) = rgb(%d,%d,%d), want red-dominant", rr>>8, gg>>8, bb>>8)
	}
	sr, sg, sb, _ := img.At(10, 50).RGBA()
	if sb>>8 < 150 || sr>>8 > 100 {
		t.Errorf("ICCBased stroke at (10,50) = rgb(%d,%d,%d), want blue-dominant (g=%d)", sr>>8, sg>>8, sb>>8, sg>>8)
	}
}

func TestPrintStateExtGStateWriteAndRender(t *testing.T) {
	doc := New()
	doc.SetPageSize(PageSize{W: 200, H: 100})
	p := doc.AddPage()

	// 1. Rendering intent, flatness, smoothness, stroke adjustment, halftone origin.
	p.SetRenderingIntent(IntentPerceptual)
	p.SetFlatness(0.5)
	p.SetSmoothness(0.02)
	p.SetStrokeAdjustment(true)
	p.SetHalftoneOrigin(12.5, 24.0)

	// 2. Overprint CMYK (OPM=1): paint pure cyan (C=1), then overprint pure yellow (Y=1) -> green!
	p.Push()
	p.SetFillCMYK(1, 0, 0, 0)
	p.Rect(0, 0, 60, 100, Fill)
	p.SetOverprint(true, true, 1)
	p.SetFillCMYK(0, 0, 1, 0)
	p.Rect(0, 0, 60, 100, Fill)
	p.Pop()

	// 3. Transfer gamma=2.0 on 50% gray (0.5 -> 0.5^2 = 0.25 ~ 64).
	p.Push()
	p.SetTransferGamma(2.0)
	p.SetFillColor(Gray(128))
	p.Rect(70, 0, 60, 100, Fill)
	p.Pop()

	// 4. BG/UCR + Identity resets.
	p.Push()
	p.SetBlackGeneration(1.5)
	p.SetUndercolorRemoval(1.0)
	p.SetFillCMYK(0.2, 0.2, 0.2, 0)
	p.Rect(140, 0, 50, 50, Fill)
	p.SetTransferGamma(0)
	p.SetBlackGeneration(0)
	p.SetUndercolorRemoval(0)
	p.Pop()

	// 5. Halftones (Type 1, Type 5, Type 6, Type 10, Type 16).
	if err := p.SetHalftone(Halftone{
		Type: 1, Name: "FineDot", Frequency: 150, Angle: 45, SpotFunction: "Round", AccurateScreens: true,
	}); err != nil {
		t.Fatalf("SetHalftone Type 1: %v", err)
	}
	if err := p.SetHalftone(Halftone{
		Type: 5, Name: "Multi",
		Colorants: map[string]*Halftone{
			"Cyan":    {Type: 1, Frequency: 120, Angle: 15, SpotFunction: "SimpleDot"},
			"Default": {Type: 6, Width: 2, Height: 2, Thresholds: []byte{64, 128, 192, 255}},
		},
	}); err != nil {
		t.Fatalf("SetHalftone Type 5: %v", err)
	}
	if err := p.SetHalftone(Halftone{
		Type: 10, XSquare: 2, YSquare: 1, Thresholds: []byte{10, 20, 30, 40, 50},
	}); err != nil {
		t.Fatalf("SetHalftone Type 10: %v", err)
	}
	if err := p.SetHalftone(Halftone{
		Type: 16, Width: 2, Height: 1, Width2: 1, Height2: 1, Thresholds: []byte{0, 10, 0, 20, 0, 30},
	}); err != nil {
		t.Fatalf("SetHalftone Type 16: %v", err)
	}

	r := NewReaderOrFail(t, docBytes(t, doc))
	hts, err := r.PageHalftones(0)
	if err != nil {
		t.Fatalf("PageHalftones: %v", err)
	}
	if len(hts) != 4 {
		t.Fatalf("PageHalftones count = %d, want 4", len(hts))
	}
	foundType := map[int]bool{}
	for _, ht := range hts {
		foundType[ht.Type] = true
		if ht.Type == 5 && (ht.Colorants["Cyan"] == nil || ht.Colorants["Default"] == nil) {
			t.Errorf("Type 5 colorants incomplete: %+v", ht.Colorants)
		}
	}
	for _, want := range []int{1, 5, 10, 16} {
		if !foundType[want] {
			t.Errorf("missing halftone Type %d in PageHalftones", want)
		}
	}

	htos, err := r.PageHalftoneOrigins(0)
	if err != nil {
		t.Fatalf("PageHalftoneOrigins: %v", err)
	}
	foundHTO := false
	for _, orig := range htos {
		if orig == [2]float64{12.5, 24.0} {
			foundHTO = true
		}
	}
	if !foundHTO {
		t.Errorf("PageHalftoneOrigins = %+v, want [12.5 24]", htos)
	}

	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	// Overprinted C=1 + Y=1 -> pure green (R=0, G=255, B=0).
	or, og, ob, _ := img.At(30, 50).RGBA()
	if or>>8 > 20 || og>>8 < 230 || ob>>8 > 20 {
		t.Errorf("overprint pixel (30,50) = rgb(%d,%d,%d), want green", or>>8, og>>8, ob>>8)
	}
	// Transfer gamma=2.0 on gray(128) -> ~64.
	tr, _, _, _ := img.At(100, 50).RGBA()
	if tr>>8 < 50 || tr>>8 > 80 {
		t.Errorf("transfer gamma=2.0 pixel (100,50) gray=%d, want ~64", tr>>8)
	}
}

func TestAlternateImagesAndReferenceXObjects(t *testing.T) {
	makeSolid := func(w, h int, c color.RGBA) image.Image {
		m := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				m.SetRGBA(x, y, c)
			}
		}
		return m
	}
	doc := New()
	doc.SetPageSize(PageSize{W: 200, H: 200})
	lowRes, err := doc.AddImage(makeSolid(8, 8, color.RGBA{200, 100, 50, 255}))
	if err != nil {
		t.Fatal(err)
	}
	hiRes, err := doc.AddImage(makeSolid(32, 32, color.RGBA{50, 150, 220, 255}))
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.AddAlternateImage(lowRes, hiRes, true); err != nil {
		t.Fatalf("AddAlternateImage: %v", err)
	}

	p := doc.AddPage()
	p.DrawImage(lowRes, 10, 10, 60, 60)

	if err := p.AddReferenceXObject(ReferenceXObject{
		File:      "external-chart.pdf",
		PageIndex: 2,
		ID:        [2]string{"0123456789abcdef", "fedcba9876543210"},
	}, 80, 10, 100, 80, func(sub *Page) {
		sub.SetFillColor(RGB(230, 230, 250))
		sub.Rect(0, 0, 100, 80, Fill)
	}); err != nil {
		t.Fatalf("AddReferenceXObject (index): %v", err)
	}
	if err := p.AddReferenceXObject(ReferenceXObject{
		File:      "appendix.pdf",
		PageLabel: "A-1",
	}, 80, 100, 100, 80, nil); err != nil {
		t.Fatalf("AddReferenceXObject (label): %v", err)
	}

	r := NewReaderOrFail(t, docBytes(t, doc))
	ims, err := r.PageImages(0)
	if err != nil || len(ims) != 1 {
		t.Fatalf("PageImages = %d, err=%v", len(ims), err)
	}
	alts := ims[0].Alternates()
	if len(alts) != 1 || !alts[0].DefaultForPrinting || alts[0].Image.Width != 32 || alts[0].Image.Height != 32 {
		t.Fatalf("Alternates = %+v", alts)
	}
	altImg, err := alts[0].Image.Decode()
	if err != nil {
		t.Fatalf("alternate image Decode: %v", err)
	}
	ar, ag, ab, _ := altImg.At(16, 16).RGBA()
	if ar>>8 != 50 || ag>>8 != 150 || ab>>8 != 220 {
		t.Errorf("alternate pixel = rgb(%d,%d,%d), want (50,150,220)", ar>>8, ag>>8, ab>>8)
	}

	refs, err := r.ReferenceXObjects(0)
	if err != nil {
		t.Fatalf("ReferenceXObjects: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("ReferenceXObjects len = %d, want 2: %+v", len(refs), refs)
	}
	if refs[0].File != "external-chart.pdf" || refs[0].PageIndex != 2 || refs[0].ID[0] != "0123456789abcdef" {
		t.Errorf("refs[0] = %+v", refs[0])
	}
	if refs[1].File != "appendix.pdf" || refs[1].PageLabel != "A-1" || refs[1].PageIndex != -1 {
		t.Errorf("refs[1] = %+v", refs[1])
	}
}

func TestFunctionAndTriangleMeshShadingWriteAndRender(t *testing.T) {
	doc := New()
	doc.SetPageSize(PageSize{W: 200, H: 100})
	p := doc.AddPage()

	// Left half (0..100): Type 1 Function-Based Shading (x -> R, y -> G, 0 -> B).
	p.Push()
	p.Rect(0, 0, 100, 100, ClipPath)
	if err := p.PaintFunctionShading(0, 0, 100, 100, "{ 0 }"); err != nil {
		t.Fatalf("PaintFunctionShading: %v", err)
	}
	p.Pop()

	// Right half (100..200): Type 4 Gouraud-Shaded Triangle Mesh covering 100..200 x 0..100.
	p.Push()
	p.Rect(100, 0, 100, 100, ClipPath)
	if err := p.PaintTriangleMesh([]MeshVertex{
		{X: 100, Y: 0, Color: RGB(255, 0, 0)},
		{X: 200, Y: 0, Color: RGB(0, 255, 0)},
		{X: 100, Y: 100, Color: RGB(0, 0, 255)},
		{X: 200, Y: 0, Color: RGB(0, 255, 0)},
		{X: 200, Y: 100, Color: RGB(255, 255, 0)},
		{X: 100, Y: 100, Color: RGB(0, 0, 255)},
	}); err != nil {
		t.Fatalf("PaintTriangleMesh: %v", err)
	}
	p.Pop()

	pdfBytes := docBytes(t, doc)
	img, err := NewReaderOrFail(t, pdfBytes).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage shadings: %v", err)
	}
	// Function shading near bottom-right of left box (x=90 -> R~0.9, y=90 -> G~0.9, B=0).
	fr, fg, fb, _ := img.At(90, 90).RGBA()
	if fr>>8 < 200 || fg>>8 < 200 || fb>>8 > 20 {
		t.Errorf("Type 1 shading at (90,90) = rgb(%d,%d,%d), want yellow-ish", fr>>8, fg>>8, fb>>8)
	}
	// Triangle mesh near top-left of right box (105, 5) should be red-dominant.
	mr, mg, mb, _ := img.At(105, 5).RGBA()
	if mr>>8 < 200 || mg>>8 > 60 || mb>>8 > 60 {
		t.Errorf("Type 4 mesh at (105,5) = rgb(%d,%d,%d), want red-dominant", mr>>8, mg>>8, mb>>8)
	}

	// Cross-check both Type 1 and Type 4 shadings against Poppler pdftoppm!
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		inPath := filepath.Join(dir, "shadings.pdf")
		outPrefix := filepath.Join(dir, "page")
		if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(pdftoppm, "-png", "-r", "72", inPath, outPrefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm failed: %v\n%s", err, out)
		}
		f, err := os.Open(outPrefix + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		popImg, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, pt := range [][2]int{{10, 10}, {90, 10}, {10, 90}, {90, 90}, {110, 10}, {190, 10}, {110, 90}, {190, 90}, {150, 50}} {
			r1, g1, b1, _ := img.At(pt[0], pt[1]).RGBA()
			r2, g2, b2, _ := popImg.At(pt[0], pt[1]).RGBA()
			d := func(a, b uint32) int {
				x := int(a>>8) - int(b>>8)
				if x < 0 {
					return -x
				}
				return x
			}
			if d(r1, r2) > 15 || d(g1, g2) > 15 || d(b1, b2) > 15 {
				t.Errorf("point (%d,%d): gopdf=rgb(%d,%d,%d) vs poppler=rgb(%d,%d,%d)",
					pt[0], pt[1], r1>>8, g1>>8, b1>>8, r2>>8, g2>>8, b2>>8)
			}
		}
	}
}
