package gopdf

import (
	"image"
	"testing"
)

// reviewJPXScan is a greyscale "scanned page": white, with dark strokes
// where text would be. It compresses to very few bytes for its size.
func reviewJPXScan(w, h int) *image.Gray {
	m := image.NewGray(image.Rect(0, 0, w, h))
	for i := range m.Pix {
		m.Pix[i] = 250
	}
	seed := uint32(1)
	next := func(n int) int {
		seed = seed*1664525 + 1013904223
		return int(seed>>8) % n
	}
	for i := 0; i < 600; i++ {
		x0, y0, l := next(w-200), next(h-20), 20+next(180)
		for y := y0; y < y0+12; y++ {
			for x := x0; x < x0+l; x++ {
				m.Pix[y*m.Stride+x] = 20
			}
		}
	}
	return m
}

// TestReviewJPXLargeCompressibleScanDecodes: the decoder-wide work budget
// was sized by codestream bytes alone, while code-block passes and the
// wavelet are charged per sample. A lossless 9 MP page scan the package's
// own encoder wrote (a few hundred KB) ran the budget out and was refused
// as malformed; OpenJPEG decodes such files without complaint.
func TestReviewJPXLargeCompressibleScanDecodes(t *testing.T) {
	const w, h = 3000, 3000
	src := reviewJPXScan(w, h)
	data, err := EncodeJPEG2000(src)
	if err != nil {
		t.Fatal(err)
	}
	img, err := decodeJPX(data)
	if err != nil {
		t.Fatalf("decodeJPX of a %d-byte lossless %dx%d scan: %v", len(data), w, h, err)
	}
	if img.width != w || img.height != h || len(img.planes) != 1 {
		t.Fatalf("decoded %dx%d in %d planes", img.width, img.height, len(img.planes))
	}
	for i, v := range img.planes[0] {
		if v != int32(src.Pix[i]) {
			t.Fatalf("sample %d is %d, want %d", i, v, src.Pix[i])
		}
	}
}
