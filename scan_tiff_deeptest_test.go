package gopdf

import (
	"os"
	"strings"
	"testing"
)

// TestScanTIFFG3TwoDimensional: a CCITT Group 3 TIFF with T4Options bit 0
// set codes rows relative to the row above (2-D). It was always read as
// 1-D and refused. g3_2d.tif and g3_2d_same_as_g4.tif hold the same
// picture, so the decodes must agree pixel for pixel.
func TestScanTIFFG3TwoDimensional(t *testing.T) {
	g3, err := os.ReadFile("testdata/tiff/g3_2d.tif")
	if err != nil {
		t.Fatal(err)
	}
	g4, err := os.ReadFile("testdata/tiff/g3_2d_same_as_g4.tif")
	if err != nil {
		t.Fatal(err)
	}
	a, _, err := decodeAnyScanImagePages(g3)
	if err != nil {
		t.Fatalf("G3 2-D TIFF: %v", err)
	}
	b, _, err := decodeAnyScanImagePages(g4)
	if err != nil {
		t.Fatalf("G4 TIFF: %v", err)
	}
	if a[0].Bounds() != b[0].Bounds() {
		t.Fatalf("bounds %v, want %v", a[0].Bounds(), b[0].Bounds())
	}
	r := a[0].Bounds()
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if a[0].NRGBAAt(x, y) != b[0].NRGBAAt(x, y) {
				t.Fatalf("pixel (%d,%d) = %v, want %v", x, y, a[0].NRGBAAt(x, y), b[0].NRGBAAt(x, y))
			}
		}
	}
}

// TestScanTIFFSubsampledYCbCrRefused: YCbCr with chroma subsampling
// (YCbCrSubSampling 2x1) decoded to noise with no error. It is refused
// now; full-resolution YCbCr (1x1) still decodes.
func TestScanTIFFSubsampledYCbCrRefused(t *testing.T) {
	sub, err := os.ReadFile("testdata/tiff/ycbcr_sub2x1.tif")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := decodeAnyScanImagePages(sub); err == nil || !strings.Contains(err.Error(), "subsampling") {
		t.Fatalf("subsampled YCbCr: err = %v, want the subsampling refusal", err)
	}
	full, err := os.ReadFile("testdata/tiff/ycbcr_sub1x1.tif")
	if err != nil {
		t.Fatal(err)
	}
	if imgs, _, err := decodeAnyScanImagePages(full); err != nil || len(imgs) != 1 {
		t.Fatalf("full-resolution YCbCr: %d images, err = %v", len(imgs), err)
	}
}
