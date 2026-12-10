package gopdf

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/bits"
	"sync"
	"testing"
)

// Regression tests and fuzz targets for the scan image input decoders
// (scan_tiff.go, scan_webp_jpx.go, scan_rasters_extra.go).

func reviewScancodecsGrayTIFF(t *testing.T, w, h int, comp uint16, fillOrder uint16, chunk []byte) []byte {
	t.Helper()
	bo := binary.LittleEndian
	return buildSynthTIFF(bo, []synthTIFFPage{{
		tags: []synthTIFFTag{
			makeLongTag(bo, tiffTagImageWidth, uint32(w)),
			makeLongTag(bo, tiffTagImageLength, uint32(h)),
			makeShortTag(bo, tiffTagBitsPerSample, 8),
			makeShortTag(bo, tiffTagCompression, comp),
			makeShortTag(bo, tiffTagPhotometric, tiffPhotoBlackIsZero),
			makeShortTag(bo, tiffTagFillOrder, fillOrder),
			makeLongTag(bo, tiffTagRowsPerStrip, uint32(h)),
		},
		chunks: [][]byte{chunk},
	}})
}

// FillOrder=2 (LSB-first) applies to the raw strip bytes of every codec except
// CCITT (libtiff bit-reverses them before LZW/Deflate/PackBits/none). The
// decoder only honoured it for uncompressed <8-bit data: PackBits and 8-bit
// uncompressed strips decoded to wrong pixels and LZW/Deflate strips failed.
func TestReviewScancodecsTIFFFillOrderLSBAllCodecs(t *testing.T) {
	const w, h = 23, 7
	raw := make([]byte, w*h)
	for i := range raw {
		raw[i] = byte(i*37 + i/w*11)
	}
	reverse := func(b []byte) []byte {
		out := make([]byte, len(b))
		for i, v := range b {
			out[i] = bits.Reverse8(v)
		}
		return out
	}
	cases := []struct {
		name string
		comp uint16
		enc  []byte
	}{
		{"None", tiffCompNone, raw},
		{"PackBits", tiffCompPackBits, encodePackBits(raw, false)},
		{"LZW", tiffCompLZW, encodeTIFFLZWMSB(raw)},
		{"Deflate", tiffCompDeflate, encodeZlib(raw)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := reviewScancodecsGrayTIFF(t, w, h, tc.comp, 2, reverse(tc.enc))
			pages, _, err := decodeTIFFPages(data)
			if err != nil {
				t.Fatalf("FillOrder=2 %s strip: %v", tc.name, err)
			}
			for i, v := range raw {
				if got := pages[0].Pix[i*4]; got != v {
					t.Fatalf("FillOrder=2 %s: pixel %d = %d, want %d", tc.name, i, got, v)
				}
			}
		})
	}
}

// A single strip may legitimately decode to up to 256 MiB (maxTIFFBlockBytes),
// but Deflate/LZW/PackBits strips were capped at the 64 MiB PDF stream limit,
// so large single-strip scans were rejected.
func TestReviewScancodecsTIFFLargeSingleStripNotCappedAt64MiB(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates ~70 MiB")
	}
	const w, h, spp = 4100, 4100, 4 // 67,240,000 bytes > 64 MiB
	expected := w * h * spp
	zeros := make([]byte, expected)
	for _, tc := range []struct {
		name string
		comp uint32
		enc  []byte
	}{
		{"Deflate", tiffCompDeflate, encodeZlib(zeros)},
		{"PackBits", tiffCompPackBits, encodePackBits(zeros, false)},
	} {
		out, err := decompressTIFFBlock(tc.enc, tc.comp, w, h, 8, spp, 1, 0)
		if err != nil {
			t.Fatalf("%s: %d-byte strip rejected: %v", tc.name, expected, err)
		}
		if len(out) != expected {
			t.Fatalf("%s: decoded %d bytes, want %d", tc.name, len(out), expected)
		}
	}
}

// Decoded block output must be bounded by the block's own size: strips/tiles
// can alias one small bomb many times, so decoding (or copying) far past the
// expected size per block multiplied the work by the chunk count.
func TestReviewScancodecsTIFFBlockOutputBoundedByBlockSize(t *testing.T) {
	const w, h = 16, 16
	expected := w * h
	big := make([]byte, 4<<20)
	for _, tc := range []struct {
		name string
		comp uint32
		enc  []byte
	}{
		{"Deflate", tiffCompDeflate, encodeZlib(big)},
		{"LZW", tiffCompLZW, encodeTIFFLZWMSB(big[:1<<20])},
		{"None", tiffCompNone, big[:1<<20]},
	} {
		out, err := decompressTIFFBlock(tc.enc, tc.comp, w, h, 8, 1, 1, 0)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(out) > expected {
			t.Fatalf("%s: %d-byte block produced %d bytes", tc.name, expected, len(out))
		}
	}
}

// A JPEG-in-TIFF tile must not declare a frame larger than the tile: otherwise
// every (possibly aliased) tile decodes a frame of up to 268 MP, so a tiny
// file costs work far beyond the page size.
func TestReviewScancodecsTIFFJPEGTileFrameBoundedByTile(t *testing.T) {
	mk := func(jw, jh int) []byte {
		src := image.NewGray(image.Rect(0, 0, jw, jh))
		for i := range src.Pix {
			src.Pix[i] = 200
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, src, &jpeg.Options{Quality: 90}); err != nil {
			t.Fatal(err)
		}
		bo := binary.LittleEndian
		return buildSynthTIFF(bo, []synthTIFFPage{{
			tags: []synthTIFFTag{
				makeLongTag(bo, tiffTagImageWidth, 16),
				makeLongTag(bo, tiffTagImageLength, 16),
				makeShortTag(bo, tiffTagBitsPerSample, 8),
				makeShortTag(bo, tiffTagSamplesPerPixel, 1),
				makeShortTag(bo, tiffTagCompression, tiffCompJPEG),
				makeShortTag(bo, tiffTagPhotometric, tiffPhotoBlackIsZero),
				makeLongTag(bo, tiffTagTileWidth, 16),
				makeLongTag(bo, tiffTagTileLength, 16),
			},
			chunks: [][]byte{buf.Bytes()},
			isTile: true,
		}})
	}
	pages, _, err := decodeTIFFPages(mk(16, 16))
	if err != nil {
		t.Fatalf("tile-sized JPEG tile rejected: %v", err)
	}
	if v := pages[0].Pix[0]; v < 195 || v > 205 {
		t.Fatalf("tile pixel = %d, want ~200", v)
	}
	if _, _, err := decodeTIFFPages(mk(1024, 1024)); err == nil {
		t.Fatal("1024x1024 JPEG frame inside a 16x16 tile was decoded instead of rejected")
	}
}

// CCITT Group 3 with T4Options bit 2 (fill bits so each EOL ends on a byte
// boundary, as written by ImageMagick/libtiff fax writers) failed with
// "missing End-of-Line" because extra zero fill bits before EOL were rejected.
func TestReviewScancodecsTIFFGroup3FillBits(t *testing.T) {
	const w, h = 40, 6
	pix := make([]byte, w*h)
	want := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBA{255, 255, 255, 255}
			if (x/5+y)%3 == 0 {
				pix[y*w+x] = 1
				c = color.NRGBA{0, 0, 0, 255}
			}
			want.SetNRGBA(x, y, c)
		}
	}
	var strip []byte
	for y := 0; y < h; y++ {
		// 4 fill bits + 12-bit EOL ending on a byte boundary, then the
		// byte-padded 1D row (its padding acts as the next EOL's fill).
		strip = append(strip, 0x00, 0x01)
		strip = append(strip, encodeTIFFCCITT1D(pix[y*w:(y+1)*w], w, 1, false)...)
	}
	bo := binary.LittleEndian
	data := buildSynthTIFF(bo, []synthTIFFPage{{
		tags: []synthTIFFTag{
			makeLongTag(bo, tiffTagImageWidth, w),
			makeLongTag(bo, tiffTagImageLength, h),
			makeShortTag(bo, tiffTagBitsPerSample, 1),
			makeShortTag(bo, tiffTagCompression, tiffCompCCITTG3),
			makeShortTag(bo, tiffTagPhotometric, tiffPhotoWhiteIsZero),
			makeLongTag(bo, tiffTagT4Options, 4),
			makeLongTag(bo, tiffTagRowsPerStrip, h),
		},
		chunks: [][]byte{strip},
	}})
	pages, _, err := decodeTIFFPages(data)
	if err != nil {
		t.Fatalf("G3 with byte-aligned EOL fill bits: %v", err)
	}
	assertImagesEqual(t, pages[0], want)
}

// JFIF X/Y densities were summed as uint16 and wrapped, e.g. 40000 dpi was
// reported as 7232 dpi (which then passes the 36..2400 plausibility window).
func TestReviewScancodecsJFIFDensityNoUint16Overflow(t *testing.T) {
	src := image.NewGray(image.Rect(0, 0, 8, 8))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, src, nil); err != nil {
		t.Fatal(err)
	}
	dpi, _ := extractJPEGMetadata(injectJPEGJFIFDPI(buf.Bytes(), 40000))
	if dpi != 40000 {
		t.Fatalf("JFIF 40000x40000 dpi decoded as %v", dpi)
	}
}

// --- Fuzz targets (seed corpus runs as part of the normal test suite) ---

func reviewScancodecsSeeds(f *testing.F) [][]byte {
	img := image.NewNRGBA(image.Rect(0, 0, 9, 5))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 7)
	}
	var pngBuf, jpgBuf bytes.Buffer
	_ = png.Encode(&pngBuf, img)
	_ = jpeg.Encode(&jpgBuf, img, nil)
	raw := make([]byte, 9*5)
	bo := binary.LittleEndian
	tif := buildSynthTIFF(bo, []synthTIFFPage{{
		tags: []synthTIFFTag{
			makeLongTag(bo, tiffTagImageWidth, 9),
			makeLongTag(bo, tiffTagImageLength, 5),
			makeShortTag(bo, tiffTagBitsPerSample, 8),
			makeShortTag(bo, tiffTagCompression, tiffCompLZW),
			makeShortTag(bo, tiffTagPredictor, 2),
			makeLongTag(bo, tiffTagRowsPerStrip, 2),
		},
		chunks: [][]byte{encodeTIFFLZWMSB(raw[:18]), encodeTIFFLZWMSB(raw[:18]), encodeTIFFLZWMSB(raw[:9])},
	}})
	vp8l := []byte{'R', 'I', 'F', 'F', 0, 0, 0, 0, 'W', 'E', 'B', 'P', 'V', 'P', '8', 'L', 6, 0, 0, 0,
		0x2F, 0x00, 0x00, 0x00, 0x00, 0x00}
	binary.LittleEndian.PutUint32(vp8l[4:8], uint32(len(vp8l)-8))
	return [][]byte{
		pngBuf.Bytes(), jpgBuf.Bytes(), tif, vp8l,
		[]byte("P2\n2 2\n255\n0 1 2 3\n"),
		[]byte("P6\n1 1\n255\n\x01\x02\x03"),
		[]byte("GIF89a\x01\x00\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"),
	}
}

func FuzzReviewScancodecsDecodeAny(f *testing.F) {
	for _, s := range reviewScancodecsSeeds(f) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<16 {
			return
		}
		pages, _, err := decodeAnyScanImagePages(data)
		if err == nil && len(pages) == 0 {
			t.Fatal("no pages and no error")
		}
	})
}

func FuzzReviewScancodecsTIFF(f *testing.F) {
	for _, s := range reviewScancodecsSeeds(f) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<16 {
			return
		}
		_, _, _ = decodeTIFFPages(data)
	})
}

func FuzzReviewScancodecsWebP(f *testing.F) {
	for _, s := range reviewScancodecsSeeds(f) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<16 {
			return
		}
		_, _ = decodeWebP(data)
	})
}

func FuzzReviewScancodecsJPX(f *testing.F) {
	f.Add([]byte{0xFF, 0x4F, 0xFF, 0x51, 0, 0x29, 0, 0, 0, 0, 0, 8, 0, 0, 0, 8})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<16 {
			return
		}
		_, _, _ = decodeJPXScanImage(data)
	})
}

type reviewScancodecsSizeOCR struct {
	mu      sync.Mutex
	maxSide int
}

func (e *reviewScancodecsSizeOCR) Recognize(img image.Image) ([]OCRWord, error) {
	b := img.Bounds()
	e.mu.Lock()
	e.maxSide = max(e.maxSide, b.Dx(), b.Dy())
	e.mu.Unlock()
	return nil, nil
}

// Caller-supplied (or decoded image-file) pages were never capped with
// capScanDimensions, so a 6000 px wide input ran the whole per-page pipeline
// (and OCR) at full size, unlike PDF input which is capped at 4200 px.
func TestReviewScancodecsImageInputCappedLikePDFPath(t *testing.T) {
	const w, h = 6000, 300
	src := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := range src.Pix {
		src.Pix[i] = 255
	}
	for y := 100; y < 200; y++ {
		for x := 1000; x < 5000; x++ {
			o := y*src.Stride + x*4
			src.Pix[o], src.Pix[o+1], src.Pix[o+2] = 0, 0, 0
		}
	}
	ocr := &reviewScancodecsSizeOCR{}
	doc, rep, err := ConvertScannedImages([]*image.NRGBA{src}, []float64{300}, ScanConvertOptions{
		OCR: ocr, NoAutoRotate: true, NoDeskew: true, Workers: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer doc.Close()
	if ocr.maxSide == 0 || ocr.maxSide > defaultMaxScanSide {
		t.Fatalf("OCR saw a %d px side, want <= %d", ocr.maxSide, defaultMaxScanSide)
	}
	if len(rep.Pages) != 1 {
		t.Fatalf("got %d page reports", len(rep.Pages))
	}
	if d := rep.Pages[0].EffectiveDPI; d < 209 || d > 211 {
		t.Fatalf("EffectiveDPI = %v, want 300*4200/6000 = 210", d)
	}
	if pw := doc.pages[0].w; pw < 1439 || pw > 1441 {
		t.Fatalf("page width = %v pt, want 1440 (6000 px at 300 dpi)", pw)
	}
}
