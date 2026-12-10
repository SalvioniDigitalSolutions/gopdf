package gopdf

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// buildTestBMP constructs a valid BMP byte slice for testing 1/4/8/24/32-bit
// BI_RGB and BI_BITFIELDS (BITMAPINFOHEADER & BITMAPV4/V5), bottom-up or top-down.
func buildTestBMP(width, height int, topDown bool, bpp int, dibSize int, compression uint32, xPPM, yPPM int32, palette []color.NRGBA, masks [4]uint32, pixelFn func(x, y int) uint32) []byte {
	rowBytes := ((width*bpp + 31) / 32) * 4
	extraMasksBytes := 0
	if dibSize == 40 && compression == bmpCompressionBitfields {
		extraMasksBytes = 12
	} else if dibSize == 40 && compression == bmpCompressionAlphaBitfields {
		extraMasksBytes = 16
	}
	palBytes := len(palette) * 4
	pixelOff := 14 + dibSize + extraMasksBytes + palBytes
	totalSize := pixelOff + rowBytes*height

	buf := make([]byte, totalSize)
	// BITMAPFILEHEADER (14 bytes)
	buf[0], buf[1] = 'B', 'M'
	binary.LittleEndian.PutUint32(buf[2:6], uint32(totalSize))
	binary.LittleEndian.PutUint32(buf[10:14], uint32(pixelOff))

	// DIB header
	binary.LittleEndian.PutUint32(buf[14:18], uint32(dibSize))
	binary.LittleEndian.PutUint32(buf[18:22], uint32(int32(width)))
	hVal := int32(height)
	if topDown {
		hVal = -hVal
	}
	binary.LittleEndian.PutUint32(buf[22:26], uint32(hVal))
	binary.LittleEndian.PutUint16(buf[26:28], 1)
	binary.LittleEndian.PutUint16(buf[28:30], uint16(bpp))
	binary.LittleEndian.PutUint32(buf[30:34], compression)
	binary.LittleEndian.PutUint32(buf[34:38], uint32(rowBytes*height))
	binary.LittleEndian.PutUint32(buf[38:42], uint32(xPPM))
	binary.LittleEndian.PutUint32(buf[42:46], uint32(yPPM))
	binary.LittleEndian.PutUint32(buf[46:50], uint32(len(palette)))

	// Masks (embedded in V4/V5 or immediately trailing V1 when BI_BITFIELDS).
	if compression == bmpCompressionBitfields || compression == bmpCompressionAlphaBitfields || dibSize >= 108 {
		if dibSize >= 56 || extraMasksBytes >= 12 {
			binary.LittleEndian.PutUint32(buf[54:58], masks[0])
			binary.LittleEndian.PutUint32(buf[58:62], masks[1])
			binary.LittleEndian.PutUint32(buf[62:66], masks[2])
			if dibSize >= 56 || extraMasksBytes >= 16 {
				binary.LittleEndian.PutUint32(buf[66:70], masks[3])
			}
		}
	}

	// Color palette
	palStart := 14 + dibSize + extraMasksBytes
	for i, c := range palette {
		o := palStart + i*4
		buf[o] = c.B
		buf[o+1] = c.G
		buf[o+2] = c.R
		buf[o+3] = 0
	}

	// Pixel scanlines
	for y := 0; y < height; y++ {
		srcRow := height - 1 - y
		if topDown {
			srcRow = y
		}
		rowOff := pixelOff + srcRow*rowBytes
		for x := 0; x < width; x++ {
			v := pixelFn(x, y)
			switch bpp {
			case 1:
				if v&1 != 0 {
					buf[rowOff+x/8] |= 1 << uint(7-(x%8))
				}
			case 4:
				if x%2 == 0 {
					buf[rowOff+x/2] |= byte((v & 0x0F) << 4)
				} else {
					buf[rowOff+x/2] |= byte(v & 0x0F)
				}
			case 8:
				buf[rowOff+x] = byte(v)
			case 24:
				p := rowOff + x*3
				buf[p] = byte(v & 0xFF)          // B
				buf[p+1] = byte((v >> 8) & 0xFF) // G
				buf[p+2] = byte((v >> 16) & 0xFF)
			case 32:
				binary.LittleEndian.PutUint32(buf[rowOff+x*4:rowOff+x*4+4], v)
			}
		}
	}

	return buf
}

func TestBMPDecodeAllDepthsTopDownBitfieldsAndDPI(t *testing.T) {
	// 1. 24-bit bottom-up BITMAPINFOHEADER with 300 DPI (11811 px/m).
	bmp24 := buildTestBMP(3, 2, false, 24, 40, bmpCompressionRGB, 11811, 11811, nil, [4]uint32{}, func(x, y int) uint32 {
		if x == 0 && y == 0 {
			return 0xFF0000 // R=255, G=0, B=0
		}
		if x == 2 && y == 1 {
			return 0x0080FF // R=0, G=128, B=255
		}
		return 0x102030
	})
	img, dpi, err := decodeBMP(bmp24)
	if err != nil {
		t.Fatalf("decodeBMP(24-bit): %v", err)
	}
	if math.Abs(dpi-300.0) > 0.05 {
		t.Errorf("24-bit BMP dpi = %.2f, want 300.0", dpi)
	}
	if got := img.NRGBAAt(0, 0); got != (color.NRGBA{255, 0, 0, 255}) {
		t.Errorf("24-bit (0,0) = %+v, want red", got)
	}
	if got := img.NRGBAAt(2, 1); got != (color.NRGBA{0, 128, 255, 255}) {
		t.Errorf("24-bit (2,1) = %+v, want (0,128,255,255)", got)
	}

	// 2. 1-bit top-down indexed BMP.
	pal1 := []color.NRGBA{{0, 0, 0, 255}, {255, 255, 255, 255}}
	bmp1 := buildTestBMP(5, 2, true, 1, 40, bmpCompressionRGB, 7874, 7874, pal1, [4]uint32{}, func(x, y int) uint32 {
		return uint32((x + y) % 2)
	})
	img1, dpi1, err := decodeBMP(bmp1)
	if err != nil {
		t.Fatalf("decodeBMP(1-bit): %v", err)
	}
	if math.Abs(dpi1-200.0) > 0.05 {
		t.Errorf("1-bit BMP dpi = %.2f, want 200.0", dpi1)
	}
	if got := img1.NRGBAAt(0, 0); got != (color.NRGBA{0, 0, 0, 255}) {
		t.Errorf("1-bit (0,0) = %+v, want black", got)
	}
	if got := img1.NRGBAAt(1, 0); got != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("1-bit (1,0) = %+v, want white", got)
	}

	// 3. 4-bit indexed bottom-up BMP.
	pal4 := []color.NRGBA{
		{10, 20, 30, 255},
		{200, 100, 50, 255},
		{0, 255, 0, 255},
		{0, 0, 255, 255},
	}
	bmp4 := buildTestBMP(4, 2, false, 4, 40, bmpCompressionRGB, 0, 0, pal4, [4]uint32{}, func(x, y int) uint32 {
		return uint32((x + y) % 4)
	})
	img4, _, err := decodeBMP(bmp4)
	if err != nil {
		t.Fatalf("decodeBMP(4-bit): %v", err)
	}
	if got := img4.NRGBAAt(1, 0); got != pal4[1] {
		t.Errorf("4-bit (1,0) = %+v, want %+v", got, pal4[1])
	}
	if got := img4.NRGBAAt(2, 1); got != pal4[3] {
		t.Errorf("4-bit (2,1) = %+v, want %+v", got, pal4[3])
	}

	// 4. 8-bit indexed top-down BMP.
	pal8 := make([]color.NRGBA, 256)
	for i := range pal8 {
		pal8[i] = color.NRGBA{uint8(i), uint8(255 - i), uint8(i / 2), 255}
	}
	bmp8 := buildTestBMP(3, 2, true, 8, 40, bmpCompressionRGB, 0, 0, pal8, [4]uint32{}, func(x, y int) uint32 {
		return uint32(x*50 + y*100)
	})
	img8, _, err := decodeBMP(bmp8)
	if err != nil {
		t.Fatalf("decodeBMP(8-bit): %v", err)
	}
	if got := img8.NRGBAAt(2, 1); got != pal8[200] {
		t.Errorf("8-bit (2,1) = %+v, want %+v", got, pal8[200])
	}

	// 5. 32-bit BITMAPV5HEADER with custom RGBA BI_BITFIELDS masks.
	masks := [4]uint32{0x000000FF, 0x0000FF00, 0x00FF0000, 0xFF000000} // R, G, B, A
	bmp32V5 := buildTestBMP(2, 2, true, 32, 124, bmpCompressionBitfields, 11811, 11811, nil, masks, func(x, y int) uint32 {
		if x == 0 && y == 0 {
			return 0x80332211 // R=0x11, G=0x22, B=0x33, A=0x80
		}
		return 0xFFCCDDEE // R=0xEE, G=0xDD, B=0xCC, A=0xFF
	})
	img32, dpi32, err := decodeBMP(bmp32V5)
	if err != nil {
		t.Fatalf("decodeBMP(32-bit V5 BI_BITFIELDS): %v", err)
	}
	if math.Abs(dpi32-300.0) > 0.05 {
		t.Errorf("32-bit V5 dpi = %.2f, want 300.0", dpi32)
	}
	if got := img32.NRGBAAt(0, 0); got != (color.NRGBA{0x11, 0x22, 0x33, 0x80}) {
		t.Errorf("32-bit V5 (0,0) = %+v, want (0x11,0x22,0x33,0x80)", got)
	}
	if got := img32.NRGBAAt(1, 1); got != (color.NRGBA{0xEE, 0xDD, 0xCC, 0xFF}) {
		t.Errorf("32-bit V5 (1,1) = %+v, want (0xEE,0xDD,0xCC,0xFF)", got)
	}

	// 6. 32-bit BI_RGB with zeroed alpha byte (BGRX) should normalize to opaque 255.
	bmp32BGRX := buildTestBMP(2, 1, false, 32, 108, bmpCompressionRGB, 0, 0, nil, [4]uint32{}, func(x, y int) uint32 {
		return 0x00112233 // A=0, R=0x11, G=0x22, B=0x33
	})
	imgBGRX, _, err := decodeBMP(bmp32BGRX)
	if err != nil {
		t.Fatalf("decodeBMP(32-bit BGRX): %v", err)
	}
	if got := imgBGRX.NRGBAAt(0, 0); got != (color.NRGBA{0x11, 0x22, 0x33, 255}) {
		t.Errorf("32-bit BGRX (0,0) = %+v, want opaque (0x11,0x22,0x33,255)", got)
	}
}

func TestGIFDecodeMultiFrameDisposalCompositing(t *testing.T) {
	// Palette: 0 = transparent, 1 = red, 2 = green, 3 = blue, 4 = white.
	pal := color.Palette{
		color.NRGBA{0, 0, 0, 0},
		color.NRGBA{255, 0, 0, 255},
		color.NRGBA{0, 255, 0, 255},
		color.NRGBA{0, 0, 255, 255},
		color.NRGBA{255, 255, 255, 255},
	}

	// Frame 0: full 8x8 white canvas (DisposalNone).
	f0 := image.NewPaletted(image.Rect(0, 0, 8, 8), pal)
	for i := range f0.Pix {
		f0.Pix[i] = 4
	}

	// Frame 1: red 4x4 sub-rect at (0,0)..(4,4) with DisposalPrevious so it
	// reverts before Frame 2!
	f1 := image.NewPaletted(image.Rect(0, 0, 4, 4), pal)
	for i := range f1.Pix {
		f1.Pix[i] = 1
	}

	// Frame 2: green 4x4 sub-rect at (4,4)..(8,8) with DisposalBackground.
	f2 := image.NewPaletted(image.Rect(4, 4, 8, 8), pal)
	for i := range f2.Pix {
		f2.Pix[i] = 2
	}

	// Frame 3: blue 2x2 sub-rect at (0,0)..(2,2) after Frame 2's DisposalBackground
	// cleared (4,4)..(8,8).
	f3 := image.NewPaletted(image.Rect(0, 0, 2, 2), pal)
	for i := range f3.Pix {
		f3.Pix[i] = 3
	}

	anim := &gif.GIF{
		Image:    []*image.Paletted{f0, f1, f2, f3},
		Delay:    []int{10, 10, 10, 10},
		Disposal: []byte{gif.DisposalNone, gif.DisposalPrevious, gif.DisposalBackground, gif.DisposalNone},
		Config: image.Config{
			ColorModel: pal,
			Width:      8,
			Height:     8,
		},
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}

	pages, dpis, err := decodeGIFPages(buf.Bytes())
	if err != nil {
		t.Fatalf("decodeGIFPages: %v", err)
	}
	if len(pages) != 4 || len(dpis) != 4 {
		t.Fatalf("got %d pages / %d dpis, want 4", len(pages), len(dpis))
	}

	// Frame 0: white everywhere.
	if got := pages[0].NRGBAAt(1, 1); got != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("frame 0 (1,1) = %+v, want white", got)
	}
	// Frame 1: red at (1,1), still white at (6,6).
	if got := pages[1].NRGBAAt(1, 1); got != (color.NRGBA{255, 0, 0, 255}) {
		t.Errorf("frame 1 (1,1) = %+v, want red", got)
	}
	if got := pages[1].NRGBAAt(6, 6); got != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("frame 1 (6,6) = %+v, want white", got)
	}
	// Frame 2: DisposalPrevious reverted (1,1) back to white, and drew green at (6,6).
	if got := pages[2].NRGBAAt(1, 1); got != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("frame 2 (1,1) = %+v, want white (reverted)", got)
	}
	if got := pages[2].NRGBAAt(6, 6); got != (color.NRGBA{0, 255, 0, 255}) {
		t.Errorf("frame 2 (6,6) = %+v, want green", got)
	}
	// Frame 3: blue at (0,0), and DisposalBackground cleared (6,6) to transparent.
	if got := pages[3].NRGBAAt(0, 0); got != (color.NRGBA{0, 0, 255, 255}) {
		t.Errorf("frame 3 (0,0) = %+v, want blue", got)
	}
	if got := pages[3].NRGBAAt(6, 6); got.A != 0 {
		t.Errorf("frame 3 (6,6) = %+v, want transparent after DisposalBackground", got)
	}
}

func TestPNMDecodeAllSixFormatsCommentsAndScaling(t *testing.T) {
	// P1: ASCII PBM (0=white, 1=black, with comments and packed digits).
	p1 := []byte("P1\n# ASCII bitmap comment\n3 2\n010 # row 0\n1 0 1\n")
	img1, err := decodePNM(p1)
	if err != nil {
		t.Fatalf("decodePNM(P1): %v", err)
	}
	if img1.NRGBAAt(0, 0) != (color.NRGBA{255, 255, 255, 255}) || img1.NRGBAAt(1, 0) != (color.NRGBA{0, 0, 0, 255}) {
		t.Errorf("P1 row 0 unexpected: (0,0)=%+v (1,0)=%+v", img1.NRGBAAt(0, 0), img1.NRGBAAt(1, 0))
	}
	if img1.NRGBAAt(0, 1) != (color.NRGBA{0, 0, 0, 255}) || img1.NRGBAAt(1, 1) != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("P1 row 1 unexpected: (0,1)=%+v (1,1)=%+v", img1.NRGBAAt(0, 1), img1.NRGBAAt(1, 1))
	}

	// P4: Binary PBM (3x2 -> 1 byte per row, MSB first; 1=black, 0=white).
	// Row 0: bits 1,0,1 -> 0b10100000 = 0xA0; Row 1: bits 0,1,0 -> 0x40.
	p4 := append([]byte("P4\n# Binary PBM\n3 2\n"), 0xA0, 0x40)
	img4, err := decodePNM(p4)
	if err != nil {
		t.Fatalf("decodePNM(P4): %v", err)
	}
	if img4.NRGBAAt(0, 0) != (color.NRGBA{0, 0, 0, 255}) || img4.NRGBAAt(1, 0) != (color.NRGBA{255, 255, 255, 255}) || img4.NRGBAAt(2, 0) != (color.NRGBA{0, 0, 0, 255}) {
		t.Errorf("P4 row 0 unexpected: %+v %+v %+v", img4.NRGBAAt(0, 0), img4.NRGBAAt(1, 0), img4.NRGBAAt(2, 0))
	}

	// P2: ASCII PGM with non-255 maxval=15.
	p2 := []byte("P2\n# 4-bit gray\n2 1\n15\n0 15\n")
	img2, err := decodePNM(p2)
	if err != nil {
		t.Fatalf("decodePNM(P2): %v", err)
	}
	if img2.NRGBAAt(0, 0) != (color.NRGBA{0, 0, 0, 255}) || img2.NRGBAAt(1, 0) != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("P2 pixels unexpected: %+v %+v", img2.NRGBAAt(0, 0), img2.NRGBAAt(1, 0))
	}

	// P5: Binary PGM with 16-bit big-endian maxval=65535 and binary pixel starting with 0x20 (space!).
	p5 := append([]byte("P5\n2 1\n65535\n"), 0x20, 0x00, 0xFF, 0xFF)
	img5, err := decodePNM(p5)
	if err != nil {
		t.Fatalf("decodePNM(P5 16-bit): %v", err)
	}
	// 0x2000 / 65535 * 255 ~= 32.
	if got := img5.NRGBAAt(0, 0).R; got < 31 || got > 33 {
		t.Errorf("P5 16-bit (0,0).R = %d, want ~32 (leading 0x20 byte must not be skipped!)", got)
	}
	if got := img5.NRGBAAt(1, 0); got != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("P5 16-bit (1,0) = %+v, want white", got)
	}

	// P3: ASCII PPM with maxval=10.
	p3 := []byte("P3\n# RGB ASCII\n2 1\n10\n10 0 5  0 10 0\n")
	img3, err := decodePNM(p3)
	if err != nil {
		t.Fatalf("decodePNM(P3): %v", err)
	}
	if got := img3.NRGBAAt(0, 0); got.R != 255 || got.G != 0 || got.B < 127 || got.B > 128 {
		t.Errorf("P3 (0,0) = %+v, want (255,0,~128,255)", got)
	}
	if got := img3.NRGBAAt(1, 0); got != (color.NRGBA{0, 255, 0, 255}) {
		t.Errorf("P3 (1,0) = %+v, want green", got)
	}

	// P6: Binary PPM (8-bit, maxval=255, leading pixel byte = '#' 0x23!).
	p6 := append([]byte("P6 # inline comment\n2 1\n255\n"), '#', 100, 200, 10, 20, 30)
	img6, err := decodePNM(p6)
	if err != nil {
		t.Fatalf("decodePNM(P6): %v", err)
	}
	if got := img6.NRGBAAt(0, 0); got != (color.NRGBA{'#', 100, 200, 255}) {
		t.Errorf("P6 (0,0) = %+v, want (35,100,200,255)", got)
	}
	if got := img6.NRGBAAt(1, 0); got != (color.NRGBA{10, 20, 30, 255}) {
		t.Errorf("P6 (1,0) = %+v, want (10,20,30,255)", got)
	}
}

func TestExtendedImageDispatchFileLoaderAndPaths(t *testing.T) {
	// Verify extension checks.
	supported := []string{
		"a.tif", "a.TIFF", "a.png", "a.jpg", "a.JPEG",
		"a.bmp", "a.gif", "a.pbm", "a.pgm", "a.ppm", "a.pnm",
	}
	for _, p := range supported {
		if !isSupportedExtendedImagePath(p) {
			t.Errorf("isSupportedExtendedImagePath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"doc.pdf", "notes.txt", "archive.zip", "noext"} {
		if isSupportedExtendedImagePath(p) {
			t.Errorf("isSupportedExtendedImagePath(%q) = true, want false", p)
		}
	}

	// Verify decodeAnyScanImagePages delegates PNG cleanly AND handles BMP/PPM from disk.
	src := image.NewNRGBA(image.Rect(0, 0, 4, 3))
	src.SetNRGBA(1, 1, color.NRGBA{12, 34, 56, 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, src); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	pages, dpis, err := decodeAnyScanImagePages(pngBuf.Bytes())
	if err != nil || len(pages) != 1 || len(dpis) != 1 {
		t.Fatalf("decodeAnyScanImagePages(PNG): pages=%d dpis=%d err=%v", len(pages), len(dpis), err)
	}
	if got := pages[0].NRGBAAt(1, 1); got != (color.NRGBA{12, 34, 56, 255}) {
		t.Errorf("PNG pixel (1,1) = %+v, want (12,34,56,255)", got)
	}

	dir := t.TempDir()
	ppmPath := filepath.Join(dir, "scan_1.ppm")
	ppmBytes := append([]byte("P6\n2 1\n255\n"), 255, 0, 0, 0, 0, 255)
	if err := os.WriteFile(ppmPath, ppmBytes, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	fPages, fDPIs, err := decodeAnyScanImageFilePages(ppmPath)
	if err != nil || len(fPages) != 1 || len(fDPIs) != 1 {
		t.Fatalf("decodeAnyScanImageFilePages(PPM): pages=%d dpis=%d err=%v", len(fPages), len(fDPIs), err)
	}
	if got := fPages[0].NRGBAAt(0, 0); got != (color.NRGBA{255, 0, 0, 255}) {
		t.Errorf("PPM file (0,0) = %+v, want red", got)
	}

	bmpPath := filepath.Join(dir, "scan_2.bmp")
	bmpBytes := buildTestBMP(2, 2, false, 24, 40, bmpCompressionRGB, 11811, 11811, nil, [4]uint32{}, func(x, y int) uint32 {
		return 0x00FF00
	})
	if err := os.WriteFile(bmpPath, bmpBytes, 0o600); err != nil {
		t.Fatalf("WriteFile bmp: %v", err)
	}
	bPages, bDPIs, err := decodeAnyScanImageFilePages(bmpPath)
	if err != nil || len(bPages) != 1 || math.Abs(bDPIs[0]-300.0) > 0.05 {
		t.Fatalf("decodeAnyScanImageFilePages(BMP): pages=%d dpis=%v err=%v", len(bPages), bDPIs, err)
	}
}

func TestNaturalSortStrings(t *testing.T) {
	items := []string{
		"page10.png",
		"page2.png",
		"page1.png",
		"page100.png",
		"page20.png",
		"page02.png",
		"Page3.png",
		"doc_9_part_10.ppm",
		"doc_9_part_2.ppm",
		"doc_10_part_1.ppm",
		"scan_99999999999999999999999999.bmp",
		"scan_100000000000000000000000000.bmp",
	}
	naturalSortStrings(items)
	want := []string{
		"doc_9_part_2.ppm",
		"doc_9_part_10.ppm",
		"doc_10_part_1.ppm",
		"page1.png",
		"page02.png",
		"page2.png",
		"Page3.png",
		"page10.png",
		"page20.png",
		"page100.png",
		"scan_99999999999999999999999999.bmp",
		"scan_100000000000000000000000000.bmp",
	}
	if !reflect.DeepEqual(items, want) {
		t.Fatalf("naturalSortStrings:\ngot:  %v\nwant: %v", items, want)
	}
}
