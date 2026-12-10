package gopdf

import (
	"bytes"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPageBoxesReadWriteAndUpdate(t *testing.T) {
	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 400, H: 600})
	p.SetCropBox(Box{LLX: 20, LLY: 30, URX: 380, URY: 570})
	p.SetBleedBox(Box{LLX: 25, LLY: 35, URX: 375, URY: 565})
	p.SetTrimBox(Box{LLX: 30, LLY: 40, URX: 370, URY: 560})
	p.SetArtBox(BoxFromTopLeft(600, 50, 60, 300, 480))
	p.SetUserUnit(2.0)

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)
	pb, err := r.PageBoxes(0)
	if err != nil {
		t.Fatal(err)
	}
	if pb.MediaBox != (Box{0, 0, 400, 600}) {
		t.Errorf("MediaBox = %+v", pb.MediaBox)
	}
	if pb.CropBox == nil || *pb.CropBox != (Box{20, 30, 380, 570}) {
		t.Errorf("CropBox = %+v", pb.CropBox)
	}
	if pb.BleedBox == nil || *pb.BleedBox != (Box{25, 35, 375, 565}) {
		t.Errorf("BleedBox = %+v", pb.BleedBox)
	}
	if pb.TrimBox == nil || *pb.TrimBox != (Box{30, 40, 370, 560}) {
		t.Errorf("TrimBox = %+v", pb.TrimBox)
	}
	if pb.ArtBox == nil || *pb.ArtBox != (Box{50, 60, 350, 540}) {
		t.Errorf("ArtBox = %+v", pb.ArtBox)
	}
	if pb.UserUnit != 2.0 {
		t.Errorf("UserUnit = %g, want 2.0", pb.UserUnit)
	}
	if uu, err := r.PageUserUnit(0); err != nil || uu != 2.0 {
		t.Errorf("PageUserUnit = (%g, %v)", uu, err)
	}
	if pb.EffectiveCropBox() != *pb.CropBox || pb.EffectiveBleedBox() != *pb.BleedBox ||
		pb.EffectiveTrimBox() != *pb.TrimBox || pb.EffectiveArtBox() != *pb.ArtBox {
		t.Error("Effective*Box did not return explicit boxes")
	}

	// Incremental update: change CropBox, clear BleedBox/TrimBox/ArtBox, reset UserUnit.
	u := Update(r)
	newCrop := Box{50, 50, 350, 550}
	if err := u.SetPageBoxes(0, PageBoxes{
		MediaBox: Box{0, 0, 400, 600},
		CropBox:  &newCrop,
		UserUnit: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageUserUnit(0, 1.5); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r2 := NewReaderOrFail(t, buf.Bytes())
	pb2, err := r2.PageBoxes(0)
	if err != nil {
		t.Fatal(err)
	}
	if pb2.CropBox == nil || *pb2.CropBox != newCrop {
		t.Errorf("updated CropBox = %+v", pb2.CropBox)
	}
	if pb2.BleedBox != nil || pb2.TrimBox != nil || pb2.ArtBox != nil {
		t.Errorf("cleared optional boxes survived: %+v", pb2)
	}
	if pb2.EffectiveTrimBox() != newCrop {
		t.Errorf("EffectiveTrimBox fallback = %+v, want %+v", pb2.EffectiveTrimBox(), newCrop)
	}
	if pb2.UserUnit != 1.5 {
		t.Errorf("updated UserUnit = %g, want 1.5", pb2.UserUnit)
	}
}

func TestRenderCropBoxAndUserUnitAgainstPoppler(t *testing.T) {
	// 200x200 page cropped to [50, 50, 150, 150] (100x100 user units) with UserUnit=2
	// -> visible physical size is 200x200 points = 200x200 pixels at 72 DPI.
	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 200, H: 200})
	p.SetCropBox(Box{LLX: 50, LLY: 50, URX: 150, URY: 150})
	p.SetUserUnit(2.0)
	// Paint a red square covering PDF [60..140, 60..140] -> centered inside CropBox.
	p.SetFillColor(RGB(220, 20, 20))
	p.Rect(60, 60, 80, 80, Fill)

	pdfData := docBytes(t, doc)
	r := NewReaderOrFail(t, pdfData)
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	if b.Dx() != 200 || b.Dy() != 200 {
		t.Fatalf("rendered bounds = %dx%d, want 200x200", b.Dx(), b.Dy())
	}
	// Center (100, 100) must be red; corner (5, 5) outside the inner square must be white.
	cr, cg, cb, _ := img.At(100, 100).RGBA()
	if cr>>8 < 200 || cg>>8 > 40 || cb>>8 > 40 {
		t.Errorf("center pixel = (%d,%d,%d), want red", cr>>8, cg>>8, cb>>8)
	}
	wr, wg, wb, _ := img.At(5, 5).RGBA()
	if wr>>8 < 245 || wg>>8 < 245 || wb>>8 < 245 {
		t.Errorf("corner pixel = (%d,%d,%d), want white", wr>>8, wg>>8, wb>>8)
	}

	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		pdfPath := filepath.Join(dir, "crop.pdf")
		if err := os.WriteFile(pdfPath, pdfData, 0o600); err != nil {
			t.Fatal(err)
		}
		outBase := filepath.Join(dir, "p")
		if out, err := exec.Command(pdftoppm, "-png", "-r", "72", pdfPath, outBase).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm failed: %v\n%s", err, out)
		}
		f, err := os.Open(outBase + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		pop, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		if pop.Bounds().Dx() != b.Dx() || pop.Bounds().Dy() != b.Dy() {
			t.Errorf("size disagrees with Poppler: gopdf=%v poppler=%v", b, pop.Bounds())
		}
	}
}
