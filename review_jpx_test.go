package gopdf

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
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

// reviewBits packs strings of '0' and '1' into bytes, MSB first, padding
// the last byte with zeros.
func reviewBits(parts ...string) []byte {
	var out []byte
	n := 0
	for _, p := range parts {
		for _, c := range p {
			if n%8 == 0 {
				out = append(out, 0)
			}
			if c == '1' {
				out[len(out)-1] |= 0x80 >> (n % 8)
			}
			n++
		}
	}
	return out
}

// reviewImagePDF is a one-page PDF drawing one image XObject with the
// given dictionary entries and stream data.
func reviewImagePDF(w, h int, dict string, data []byte) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	var offs []int
	obj := func(s string) {
		offs = append(offs, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", len(offs), s)
	}
	obj("<< /Type /Catalog /Pages 2 0 R >>")
	obj("<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	obj(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Resources << /XObject << /Im0 4 0 R >> >> /Contents 5 0 R >>", w, h))
	obj(fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width %d /Height %d %s /Length %d >>\nstream\n%s\nendstream", w, h, dict, len(data), data))
	content := fmt.Sprintf("q %d 0 0 %d 0 0 cm /Im0 Do Q", w, h)
	obj(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content))
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offs)+1, xref)
	return b.Bytes()
}

// TestReviewCCITTGroup3FillBitsAndNoEOL: Group 3 data as fax machines and
// TIFF files carry it, which pdftoppm decodes. The one-dimensional coding
// required exactly eleven zeros before every EOL, so fill bits (ITU-T T.4
// §4.1.3) failed it, and it required an EOL ahead of every row, so
// Modified Huffman rows aligned to bytes without EOLs (PDF EndOfLine
// false, the default) failed too. The two-dimensional coding with
// EncodedByteAlign aligned to a byte before looking for the EOL, cutting
// into an EOL that ended on the next byte boundary.
func TestReviewCCITTGroup3FillBitsAndNoEOL(t *testing.T) {
	const (
		eol = "000000000001"
		w4  = "1011" // 4 white
		b4  = "011"  // 4 black
		w8  = "10011"
		w1  = "000111" // 1 white
		b7  = "00011"  // 7 black
	)
	for _, c := range []struct {
		name  string
		parms string
		data  []byte
		rows  [2]string // '#' black, '.' white
	}{
		{
			// Fill bits put each EOL's end on a byte boundary.
			name:  "1D with fill bits",
			parms: "/K 0 /Columns 8 /Rows 2 /EndOfLine true",
			data:  reviewBits("0000", eol, w4, b4, "00000", eol, w8, "0000000", eol),
			rows:  [2]string{"....####", "........"},
		},
		{
			name:  "1D byte-aligned without EOLs",
			parms: "/K 0 /Columns 8 /Rows 2 /EncodedByteAlign true",
			data:  append(reviewBits(w4, b4), reviewBits(w8)...),
			rows:  [2]string{"....####", "........"},
		},
		{
			// Row 0 ends half-way through a byte and the EOL after it
			// ends on the boundary; row 1 is coded 2D (V0 V0).
			name:  "2D byte-aligned EOLs",
			parms: "/K 1 /Columns 8 /Rows 2 /EndOfLine true /EncodedByteAlign true",
			data:  reviewBits("0000", eol, "1", w1, b7, eol, "0", "1", "1"),
			rows:  [2]string{".#######", ".#######"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pdf := reviewImagePDF(8, 2, "/ColorSpace /DeviceGray /BitsPerComponent 1 /Filter /CCITTFaxDecode /DecodeParms << "+c.parms+" >>", c.data)
			r, err := NewReader(pdf)
			if err != nil {
				t.Fatal(err)
			}
			refs, err := r.PageImages(0)
			if err != nil || len(refs) != 1 {
				t.Fatalf("PageImages: %v (%d images)", err, len(refs))
			}
			m, err := refs[0].Decode()
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			for y, row := range c.rows {
				got := ""
				for x := 0; x < 8; x++ {
					if color.GrayModel.Convert(m.At(x, y)).(color.Gray).Y < 128 {
						got += "#"
					} else {
						got += "."
					}
				}
				if got != row {
					t.Errorf("row %d = %q, want %q", y, got, row)
				}
			}
		})
	}
}
