package gopdf

import (
	"bytes"
	"compress/flate"
	"compress/lzw"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/SalvioniDigitalSolutions/gopdf/internal/ccitt"
)

// ============================================================================
// Minimal Pure-Go Synthetic TIFF Builder for Exhaustive Decoder Testing
// ============================================================================

type synthTIFFTag struct {
	tag   uint16
	typ   uint16
	count uint32
	val   []byte
}

type synthTIFFPage struct {
	tags   []synthTIFFTag
	chunks [][]byte // strips or tiles
	isTile bool
}

func makeShortTag(bo binary.ByteOrder, tag uint16, vals ...uint16) synthTIFFTag {
	b := make([]byte, len(vals)*2)
	for i, v := range vals {
		bo.PutUint16(b[i*2:i*2+2], v)
	}
	return synthTIFFTag{tag: tag, typ: 3, count: uint32(len(vals)), val: b}
}

func makeLongTag(bo binary.ByteOrder, tag uint16, vals ...uint32) synthTIFFTag {
	b := make([]byte, len(vals)*4)
	for i, v := range vals {
		bo.PutUint32(b[i*4:i*4+4], v)
	}
	return synthTIFFTag{tag: tag, typ: 4, count: uint32(len(vals)), val: b}
}

func makeRationalTag(bo binary.ByteOrder, tag uint16, num, den uint32) synthTIFFTag {
	b := make([]byte, 8)
	bo.PutUint32(b[0:4], num)
	bo.PutUint32(b[4:8], den)
	return synthTIFFTag{tag: tag, typ: 5, count: 1, val: b}
}

func buildSynthTIFF(bo binary.ByteOrder, pages []synthTIFFPage) []byte {
	var buf bytes.Buffer
	if bo == binary.LittleEndian {
		buf.Write([]byte{'I', 'I', 0x2A, 0x00})
	} else {
		buf.Write([]byte{'M', 'M', 0x00, 0x2A})
	}
	// Reserve 4 bytes for first IFD offset.
	buf.Write([]byte{0, 0, 0, 0})

	nextIFDPtrPos := 4
	for _, pg := range pages {
		// Write all chunk payloads first and record their offsets and lengths.
		offsets := make([]uint32, len(pg.chunks))
		counts := make([]uint32, len(pg.chunks))
		for i, ch := range pg.chunks {
			offsets[i] = uint32(buf.Len())
			counts[i] = uint32(len(ch))
			buf.Write(ch)
			if buf.Len()%2 != 0 {
				buf.WriteByte(0)
			}
		}

		tags := append([]synthTIFFTag(nil), pg.tags...)
		if pg.isTile {
			tags = append(tags,
				makeLongTag(bo, tiffTagTileOffsets, offsets...),
				makeLongTag(bo, tiffTagTileByteCounts, counts...),
			)
		} else {
			tags = append(tags,
				makeLongTag(bo, tiffTagStripOffsets, offsets...),
				makeLongTag(bo, tiffTagStripByteCounts, counts...),
			)
		}
		sort.Slice(tags, func(i, j int) bool { return tags[i].tag < tags[j].tag })

		// Write any out-of-line (>4 byte) tag payloads before the IFD.
		outOffs := make([]uint32, len(tags))
		for i, tg := range tags {
			if len(tg.val) > 4 {
				outOffs[i] = uint32(buf.Len())
				buf.Write(tg.val)
				if buf.Len()%2 != 0 {
					buf.WriteByte(0)
				}
			}
		}

		// Patch previous pointer to this IFD offset.
		ifdOff := uint32(buf.Len())
		bBytes := buf.Bytes()
		bo.PutUint32(bBytes[nextIFDPtrPos:nextIFDPtrPos+4], ifdOff)

		// Write IFD entry count + entries.
		var tmp2 [2]byte
		var tmp4 [4]byte
		bo.PutUint16(tmp2[:], uint16(len(tags)))
		buf.Write(tmp2[:])

		for i, tg := range tags {
			bo.PutUint16(tmp2[:], tg.tag)
			buf.Write(tmp2[:])
			bo.PutUint16(tmp2[:], tg.typ)
			buf.Write(tmp2[:])
			bo.PutUint32(tmp4[:], tg.count)
			buf.Write(tmp4[:])
			if len(tg.val) <= 4 {
				var inline [4]byte
				copy(inline[:], tg.val)
				buf.Write(inline[:])
			} else {
				bo.PutUint32(tmp4[:], outOffs[i])
				buf.Write(tmp4[:])
			}
		}
		nextIFDPtrPos = buf.Len()
		buf.Write([]byte{0, 0, 0, 0})
	}
	return buf.Bytes()
}

// --- Test Encoders for PackBits, Deflate, LZW, Predictor=2, CCITT 1D ---

func encodePackBits(raw []byte, insertNoOp bool) []byte {
	var out bytes.Buffer
	for i := 0; i < len(raw); {
		if insertNoOp && i == len(raw)/2 {
			out.WriteByte(0x80) // -128 no-op
		}
		// Check for run of >= 3 identical bytes.
		run := 1
		for i+run < len(raw) && run < 128 && raw[i+run] == raw[i] {
			run++
		}
		if run >= 3 {
			out.WriteByte(byte(int8(1 - run)))
			out.WriteByte(raw[i])
			i += run
			continue
		}
		start := i
		for i < len(raw) && i-start < 128 {
			if i+2 < len(raw) && raw[i] == raw[i+1] && raw[i] == raw[i+2] {
				break
			}
			i++
		}
		litLen := i - start
		out.WriteByte(byte(litLen - 1))
		out.Write(raw[start:i])
	}
	return out.Bytes()
}

func encodeZlib(raw []byte) []byte {
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	return buf.Bytes()
}

func encodeRawFlate(raw []byte) []byte {
	var buf bytes.Buffer
	fw, _ := flate.NewWriter(&buf, flate.DefaultCompression)
	_, _ = fw.Write(raw)
	_ = fw.Close()
	return buf.Bytes()
}

// encodeTIFFLZWMSB writes standard TIFF 6.0 MSB-first 8-bit LZW with EarlyChange=1.
func encodeTIFFLZWMSB(raw []byte) []byte {
	var buf bytes.Buffer
	bitBuf := uint32(0)
	bitCnt := 0
	writeCode := func(code, width int) {
		bitBuf = (bitBuf << uint(width)) | uint32(code)
		bitCnt += width
		for bitCnt >= 8 {
			buf.WriteByte(byte(bitBuf >> uint(bitCnt-8)))
			bitCnt -= 8
		}
	}

	const clearCode = 256
	const eoiCode = 257
	dict := make(map[string]int, 4096)
	reset := func() {
		clear(dict)
		for i := 0; i < 256; i++ {
			dict[string([]byte{byte(i)})] = i
		}
	}
	reset()
	nextCode := 258
	width := 9
	writeCode(clearCode, width)

	var cur string
	for _, b := range raw {
		next := cur + string([]byte{b})
		if _, ok := dict[next]; ok {
			cur = next
			continue
		}
		writeCode(dict[cur], width)
		if nextCode < 4096 {
			dict[next] = nextCode
			nextCode++
			// TIFF 6.0 EarlyChange=1 increments width right before writing code 511/1023/2047.
			if nextCode == (1<<uint(width)) && width < 12 {
				width++
			}
		} else {
			writeCode(clearCode, width)
			reset()
			nextCode = 258
			width = 9
		}
		cur = string([]byte{b})
	}
	if cur != "" {
		writeCode(dict[cur], width)
	}
	writeCode(eoiCode, width)
	if bitCnt > 0 {
		buf.WriteByte(byte(bitBuf << uint(8-bitCnt)))
	}
	return buf.Bytes()
}

func encodeTIFFPredictor2(raw []byte, w, h, bps, spp int, bo binary.ByteOrder) []byte {
	out := append([]byte(nil), raw...)
	if bps == 8 {
		rowBytes := w * spp
		for y := 0; y < h; y++ {
			off := y * rowBytes
			for i := rowBytes - 1; i >= spp; i-- {
				out[off+i] -= out[off+i-spp]
			}
		}
		return out
	}
	// 16-bit
	rowSamples := w * spp
	rowBytes := rowSamples * 2
	for y := 0; y < h; y++ {
		off := y * rowBytes
		for s := rowSamples - 1; s >= spp; s-- {
			cur := bo.Uint16(out[off+s*2 : off+s*2+2])
			prev := bo.Uint16(out[off+(s-spp)*2 : off+(s-spp)*2+2])
			bo.PutUint16(out[off+s*2:off+s*2+2], cur-prev)
		}
	}
	return out
}

// Synthetic CCITT 1D Modified Huffman encoder (TIFF Compression=2) built
// directly from our verified tiffCCITTWhiteTree / tiffCCITTBlackTree.
func buildHuffmanEncodeMap(tree [][2]int16) map[int][2]uint32 {
	m := make(map[int][2]uint32)
	var walk func(node int16, code uint32, nbits uint32)
	walk = func(node int16, code uint32, nbits uint32) {
		if node < 0 {
			m[int(^node)] = [2]uint32{code, nbits}
			return
		}
		if node == 0 {
			return
		}
		walk(tree[node][0], code<<1, nbits+1)
		walk(tree[node][1], (code<<1)|1, nbits+1)
	}
	walk(1, 0, 0)
	return m
}

func encodeTIFFCCITT1D(pix []byte, w, h int, lsbFirst bool) []byte {
	wMap := buildHuffmanEncodeMap(tiffCCITTWhiteTree[:])
	bMap := buildHuffmanEncodeMap(tiffCCITTBlackTree[:])

	var out []byte
	var curByte byte
	bitCnt := 0
	writeBits := func(code, nbits uint32) {
		for i := int(nbits) - 1; i >= 0; i-- {
			curByte = (curByte << 1) | byte((code>>uint(i))&1)
			bitCnt++
			if bitCnt == 8 {
				if lsbFirst {
					out = append(out, bits.Reverse8(curByte))
				} else {
					out = append(out, curByte)
				}
				curByte = 0
				bitCnt = 0
			}
		}
	}
	flushByte := func() {
		if bitCnt > 0 {
			curByte <<= uint(8 - bitCnt)
			if lsbFirst {
				out = append(out, bits.Reverse8(curByte))
			} else {
				out = append(out, curByte)
			}
			curByte = 0
			bitCnt = 0
		}
	}
	emitRun := func(n int, black bool) {
		tbl := wMap
		if black {
			tbl = bMap
		}
		for n >= 64 {
			// Pick largest make-up multiple of 64 <= n (up to 2560).
			m := (n / 64) * 64
			if m > 2560 {
				m = 2560
			}
			c := tbl[m]
			writeBits(c[0], c[1])
			n -= m
		}
		c := tbl[n]
		writeBits(c[0], c[1])
	}

	// pix: 0 = white, 1 = black (one byte per pixel)
	for y := 0; y < h; y++ {
		x := 0
		black := false
		for x < w {
			want := byte(0)
			if black {
				want = 1
			}
			run := 0
			for x+run < w && pix[y*w+x+run] == want {
				run++
			}
			emitRun(run, black)
			x += run
			black = !black
		}
		flushByte()
	}
	return out
}

func assertImagesEqual(t *testing.T, got, want *image.NRGBA) {
	t.Helper()
	if got.Bounds() != want.Bounds() {
		t.Fatalf("bounds mismatch: got %v, want %v", got.Bounds(), want.Bounds())
	}
	w, h := got.Bounds().Dx(), got.Bounds().Dy()
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			gc := got.NRGBAAt(x, y)
			wc := want.NRGBAAt(x, y)
			if gc != wc {
				t.Fatalf("pixel mismatch at (%d,%d): got %+v, want %+v", x, y, gc, wc)
			}
		}
	}
}

func makeTestPatternRGB(w, h int) (*image.NRGBA, []byte) {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	raw := make([]byte, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r := uint8((x*7 + y*3) & 0xFF)
			g := uint8((x*5 + y*11 + 40) & 0xFF)
			b := uint8((x*13 + y*2 + 90) & 0xFF)
			img.SetNRGBA(x, y, color.NRGBA{r, g, b, 255})
			off := (y*w + x) * 3
			raw[off], raw[off+1], raw[off+2] = r, g, b
		}
	}
	return img, raw
}

// ============================================================================
// Tests: Every TIFF Compression Mode, Photometric, Bit Depth, Tiles, Predictor
// ============================================================================

func TestTIFFCompressionModes(t *testing.T) {
	w, h := 36, 24
	wantRGB, rawRGB := makeTestPatternRGB(w, h)

	rgbPage := func(bo binary.ByteOrder, comp uint16, payload []byte) []byte {
		return buildSynthTIFF(bo, []synthTIFFPage{{
			tags: []synthTIFFTag{
				makeLongTag(bo, tiffTagImageWidth, uint32(w)),
				makeLongTag(bo, tiffTagImageLength, uint32(h)),
				makeShortTag(bo, tiffTagBitsPerSample, 8, 8, 8),
				makeShortTag(bo, tiffTagCompression, comp),
				makeShortTag(bo, tiffTagPhotometric, tiffPhotoRGB),
				makeShortTag(bo, tiffTagSamplesPerPixel, 3),
				makeLongTag(bo, tiffTagRowsPerStrip, uint32(h)),
			},
			chunks: [][]byte{payload},
		}})
	}

	t.Run("Uncompressed_LittleEndian_And_BigEndian", func(t *testing.T) {
		for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
			data := rgbPage(bo, tiffCompNone, rawRGB)
			pages, _, err := decodeTIFFPages(data)
			if err != nil || len(pages) != 1 {
				t.Fatalf("decode failed: err=%v pages=%d", err, len(pages))
			}
			assertImagesEqual(t, pages[0], wantRGB)
		}
	})

	t.Run("PackBits_WithNoOp", func(t *testing.T) {
		data := rgbPage(binary.LittleEndian, tiffCompPackBits, encodePackBits(rawRGB, true))
		pages, _, err := decodeTIFFPages(data)
		if err != nil || len(pages) != 1 {
			t.Fatalf("PackBits decode failed: %v", err)
		}
		assertImagesEqual(t, pages[0], wantRGB)
	})

	t.Run("Deflate_8_And_32946", func(t *testing.T) {
		for _, tc := range []struct {
			comp uint16
			raw  []byte
		}{
			{tiffCompDeflate, encodeZlib(rawRGB)},
			{tiffCompDeflateOld, encodeRawFlate(rawRGB)},
		} {
			data := rgbPage(binary.LittleEndian, tc.comp, tc.raw)
			pages, _, err := decodeTIFFPages(data)
			if err != nil || len(pages) != 1 {
				t.Fatalf("Deflate %d decode failed: %v", tc.comp, err)
			}
			assertImagesEqual(t, pages[0], wantRGB)
		}
	})

	t.Run("LZW_MSB_8Bit_EarlyChange1_And_Stdlib", func(t *testing.T) {
		// Test standard TIFF 6.0 LZW (EarlyChange=1).
		data := rgbPage(binary.BigEndian, tiffCompLZW, encodeTIFFLZWMSB(rawRGB))
		pages, _, err := decodeTIFFPages(data)
		if err != nil || len(pages) != 1 {
			t.Fatalf("LZW (EarlyChange=1) decode failed: %v", err)
		}
		assertImagesEqual(t, pages[0], wantRGB)

		// Also verify Go stdlib compress/lzw.MSB stream decodes via fallback if needed.
		var stdBuf bytes.Buffer
		lw := lzw.NewWriter(&stdBuf, lzw.MSB, 8)
		_, _ = lw.Write(rawRGB)
		_ = lw.Close()
		dataStd := rgbPage(binary.LittleEndian, tiffCompLZW, stdBuf.Bytes())
		pagesStd, _, err := decodeTIFFPages(dataStd)
		if err != nil || len(pagesStd) != 1 {
			t.Fatalf("LZW (stdlib) decode failed: %v", err)
		}
		assertImagesEqual(t, pagesStd[0], wantRGB)
	})

	t.Run("CCITT_1D_ModifiedHuffman_MSB_And_LSB", func(t *testing.T) {
		bw, bh := 73, 19 // non-byte-multiple width!
		pix := make([]byte, bw*bh)
		want := image.NewNRGBA(image.Rect(0, 0, bw, bh))
		for y := 0; y < bh; y++ {
			for x := 0; x < bw; x++ {
				isBlack := (x+y*3)%7 < 2 || (x >= 10 && x < 25 && y%3 == 0)
				if isBlack {
					pix[y*bw+x] = 1
					want.SetNRGBA(x, y, color.NRGBA{0, 0, 0, 255})
				} else {
					want.SetNRGBA(x, y, color.NRGBA{255, 255, 255, 255})
				}
			}
		}
		for _, fillOrder := range []uint16{1, 2} {
			encoded := encodeTIFFCCITT1D(pix, bw, bh, fillOrder == 2)
			bo := binary.LittleEndian
			data := buildSynthTIFF(bo, []synthTIFFPage{{
				tags: []synthTIFFTag{
					makeLongTag(bo, tiffTagImageWidth, uint32(bw)),
					makeLongTag(bo, tiffTagImageLength, uint32(bh)),
					makeShortTag(bo, tiffTagBitsPerSample, 1),
					makeShortTag(bo, tiffTagCompression, tiffCompCCITT1D),
					makeShortTag(bo, tiffTagPhotometric, tiffPhotoWhiteIsZero),
					makeShortTag(bo, tiffTagFillOrder, fillOrder),
					makeLongTag(bo, tiffTagRowsPerStrip, uint32(bh)),
				},
				chunks: [][]byte{encoded},
			}})
			pages, _, err := decodeTIFFPages(data)
			if err != nil || len(pages) != 1 {
				t.Fatalf("CCITT 1D (fillOrder=%d) decode failed: %v", fillOrder, err)
			}
			assertImagesEqual(t, pages[0], want)
		}
	})

	t.Run("CCITT_Group3_And_Group4_Fixtures", func(t *testing.T) {
		ref := toNRGBA(gopherPNG(t))
		gw, gh := ref.Bounds().Dx(), ref.Bounds().Dy()
		bo := binary.LittleEndian

		for _, tc := range []struct {
			name    string
			fixture string
			comp    uint16
		}{
			{"Group3", "bw-gopher.ccitt_group3", tiffCompCCITTG3},
			{"Group4", "bw-gopher.ccitt_group4", tiffCompCCITTG4},
		} {
			fax, err := os.ReadFile(filepath.Join("testdata", "ccitt", tc.fixture))
			if err != nil {
				t.Fatal(err)
			}
			data := buildSynthTIFF(bo, []synthTIFFPage{{
				tags: []synthTIFFTag{
					makeLongTag(bo, tiffTagImageWidth, uint32(gw)),
					makeLongTag(bo, tiffTagImageLength, uint32(gh)),
					makeShortTag(bo, tiffTagBitsPerSample, 1),
					makeShortTag(bo, tiffTagCompression, tc.comp),
					makeShortTag(bo, tiffTagPhotometric, tiffPhotoWhiteIsZero),
					makeLongTag(bo, tiffTagRowsPerStrip, uint32(gh)),
				},
				chunks: [][]byte{fax},
			}})
			pages, _, err := decodeTIFFPages(data)
			if err != nil || len(pages) != 1 {
				t.Fatalf("CCITT %s decode failed: %v", tc.name, err)
			}
			assertImagesEqual(t, pages[0], ref)
		}

		// Also verify EncodeMMR -> TIFF CCITT Group 4 round-trip.
		mmrW, mmrH := 40, 16
		mmrPix := make([]byte, mmrW*mmrH)
		wantMMR := image.NewNRGBA(image.Rect(0, 0, mmrW, mmrH))
		for y := 0; y < mmrH; y++ {
			for x := 0; x < mmrW; x++ {
				if (x/4+y/2)%2 == 0 {
					mmrPix[y*mmrW+x] = 1
					wantMMR.SetNRGBA(x, y, color.NRGBA{0, 0, 0, 255})
				} else {
					wantMMR.SetNRGBA(x, y, color.NRGBA{255, 255, 255, 255})
				}
			}
		}
		g4Bytes := ccitt.EncodeMMR(mmrPix, mmrW, mmrH, true)
		dataG4 := buildSynthTIFF(bo, []synthTIFFPage{{
			tags: []synthTIFFTag{
				makeLongTag(bo, tiffTagImageWidth, uint32(mmrW)),
				makeLongTag(bo, tiffTagImageLength, uint32(mmrH)),
				makeShortTag(bo, tiffTagBitsPerSample, 1),
				makeShortTag(bo, tiffTagCompression, tiffCompCCITTG4),
				makeShortTag(bo, tiffTagPhotometric, tiffPhotoWhiteIsZero),
				makeLongTag(bo, tiffTagRowsPerStrip, uint32(mmrH)),
			},
			chunks: [][]byte{g4Bytes},
		}})
		pages, _, err := decodeTIFFPages(dataG4)
		if err != nil || len(pages) != 1 {
			t.Fatalf("CCITT G4 EncodeMMR round-trip failed: %v", err)
		}
		assertImagesEqual(t, pages[0], wantMMR)
	})
}

func TestTIFFPhotometricBitDepthsAndSamples(t *testing.T) {
	bo := binary.LittleEndian

	t.Run("1Bit_4Bit_8Bit_16Bit_WhiteIsZero_And_BlackIsZero", func(t *testing.T) {
		// 1-bit WhiteIsZero (width 10, height 2)
		raw1 := []byte{0b10101010, 0b11000000, 0b01010101, 0b00000000}
		d1 := buildSynthTIFF(bo, []synthTIFFPage{{
			tags: []synthTIFFTag{
				makeLongTag(bo, tiffTagImageWidth, 10),
				makeLongTag(bo, tiffTagImageLength, 2),
				makeShortTag(bo, tiffTagBitsPerSample, 1),
				makeShortTag(bo, tiffTagPhotometric, tiffPhotoWhiteIsZero),
			},
			chunks: [][]byte{raw1},
		}})
		p1, _, err := decodeTIFFPages(d1)
		if err != nil || p1[0].NRGBAAt(0, 0).R != 0 || p1[0].NRGBAAt(1, 0).R != 255 {
			t.Fatalf("1-bit WhiteIsZero mismatch: err=%v p(0,0)=%v p(1,0)=%v", err, p1[0].NRGBAAt(0, 0), p1[0].NRGBAAt(1, 0))
		}

		// 4-bit BlackIsZero (width 4, height 1): nibbles 0, 5, 10, 15 -> 0, 85, 170, 255
		raw4 := []byte{0x05, 0xAF}
		d4 := buildSynthTIFF(bo, []synthTIFFPage{{
			tags: []synthTIFFTag{
				makeLongTag(bo, tiffTagImageWidth, 4),
				makeLongTag(bo, tiffTagImageLength, 1),
				makeShortTag(bo, tiffTagBitsPerSample, 4),
				makeShortTag(bo, tiffTagPhotometric, tiffPhotoBlackIsZero),
			},
			chunks: [][]byte{raw4},
		}})
		p4, _, err := decodeTIFFPages(d4)
		if err != nil {
			t.Fatal(err)
		}
		want4 := []uint8{0, 85, 170, 255}
		for x, wv := range want4 {
			if got := p4[0].NRGBAAt(x, 0).R; got != wv {
				t.Fatalf("4-bit x=%d: got %d, want %d", x, got, wv)
			}
		}

		// 16-bit Big-Endian BlackIsZero
		boBE := binary.BigEndian
		raw16 := make([]byte, 6)
		boBE.PutUint16(raw16[0:2], 0x1234)
		boBE.PutUint16(raw16[2:4], 0x80FF)
		boBE.PutUint16(raw16[4:6], 0xFF00)
		d16 := buildSynthTIFF(boBE, []synthTIFFPage{{
			tags: []synthTIFFTag{
				makeLongTag(boBE, tiffTagImageWidth, 3),
				makeLongTag(boBE, tiffTagImageLength, 1),
				makeShortTag(boBE, tiffTagBitsPerSample, 16),
				makeShortTag(boBE, tiffTagPhotometric, tiffPhotoBlackIsZero),
			},
			chunks: [][]byte{raw16},
		}})
		p16, _, err := decodeTIFFPages(d16)
		if err != nil {
			t.Fatal(err)
		}
		if p16[0].NRGBAAt(0, 0).R != 0x12 || p16[0].NRGBAAt(1, 0).R != 0x80 || p16[0].NRGBAAt(2, 0).R != 0xFF {
			t.Fatalf("16-bit BE mismatch: %v %v %v", p16[0].NRGBAAt(0, 0), p16[0].NRGBAAt(1, 0), p16[0].NRGBAAt(2, 0))
		}
	})

	t.Run("Palette_ColorMap_4Bit_And_RGBA_4Samples", func(t *testing.T) {
		// 16-entry palette (4-bit), entries 0..3 distinct RGB colors.
		cmap := make([]uint16, 16*3)
		cmap[0], cmap[16+0], cmap[32+0] = 0xFF00, 0x0000, 0x0000 // red
		cmap[1], cmap[16+1], cmap[32+1] = 0x0000, 0xCC00, 0x0000 // green
		cmap[2], cmap[16+2], cmap[32+2] = 0x0000, 0x0000, 0xAA00 // blue
		cmap[3], cmap[16+3], cmap[32+3] = 0xEE00, 0xDD00, 0x1100 // yellow
		rawPal := []byte{0x01, 0x23}
		dPal := buildSynthTIFF(bo, []synthTIFFPage{{
			tags: []synthTIFFTag{
				makeLongTag(bo, tiffTagImageWidth, 4),
				makeLongTag(bo, tiffTagImageLength, 1),
				makeShortTag(bo, tiffTagBitsPerSample, 4),
				makeShortTag(bo, tiffTagPhotometric, tiffPhotoPalette),
				makeShortTag(bo, tiffTagColorMap, cmap...),
			},
			chunks: [][]byte{rawPal},
		}})
		pp, _, err := decodeTIFFPages(dPal)
		if err != nil {
			t.Fatal(err)
		}
		if pp[0].NRGBAAt(0, 0) != (color.NRGBA{0xFF, 0, 0, 255}) ||
			pp[0].NRGBAAt(1, 0) != (color.NRGBA{0, 0xCC, 0, 255}) ||
			pp[0].NRGBAAt(2, 0) != (color.NRGBA{0, 0, 0xAA, 255}) ||
			pp[0].NRGBAAt(3, 0) != (color.NRGBA{0xEE, 0xDD, 0x11, 255}) {
			t.Fatalf("Palette mismatch: %v %v %v %v",
				pp[0].NRGBAAt(0, 0), pp[0].NRGBAAt(1, 0), pp[0].NRGBAAt(2, 0), pp[0].NRGBAAt(3, 0))
		}

		// RGBA (4 samples/pixel, unassociated alpha)
		rawRGBA := []byte{10, 20, 30, 128, 200, 150, 100, 255}
		dRGBA := buildSynthTIFF(bo, []synthTIFFPage{{
			tags: []synthTIFFTag{
				makeLongTag(bo, tiffTagImageWidth, 2),
				makeLongTag(bo, tiffTagImageLength, 1),
				makeShortTag(bo, tiffTagBitsPerSample, 8, 8, 8, 8),
				makeShortTag(bo, tiffTagSamplesPerPixel, 4),
				makeShortTag(bo, tiffTagPhotometric, tiffPhotoRGB),
				makeShortTag(bo, tiffTagExtraSamples, 2),
			},
			chunks: [][]byte{rawRGBA},
		}})
		pr, _, err := decodeTIFFPages(dRGBA)
		if err != nil {
			t.Fatal(err)
		}
		if pr[0].NRGBAAt(0, 0) != (color.NRGBA{10, 20, 30, 128}) ||
			pr[0].NRGBAAt(1, 0) != (color.NRGBA{200, 150, 100, 255}) {
			t.Fatalf("RGBA mismatch: %v %v", pr[0].NRGBAAt(0, 0), pr[0].NRGBAAt(1, 0))
		}
	})
}

func TestTIFFTiledAndPredictor(t *testing.T) {
	// Non-multiple dimensions (37x29) with 16x16 tiles, Deflate + Predictor=2!
	w, h := 37, 29
	tileW, tileH := 16, 16
	wantRGB, _ := makeTestPatternRGB(w, h)

	tilesAcross := (w + tileW - 1) / tileW
	tilesDown := (h + tileH - 1) / tileH
	tiles := make([][]byte, 0, tilesAcross*tilesDown)
	for ty := 0; ty < tilesDown; ty++ {
		for tx := 0; tx < tilesAcross; tx++ {
			buf := make([]byte, tileW*tileH*3)
			for ly := 0; ly < tileH; ly++ {
				for lx := 0; lx < tileW; lx++ {
					sx, sy := tx*tileW+lx, ty*tileH+ly
					if sx < w && sy < h {
						c := wantRGB.NRGBAAt(sx, sy)
						off := (ly*tileW + lx) * 3
						buf[off], buf[off+1], buf[off+2] = c.R, c.G, c.B
					}
				}
			}
			pred := encodeTIFFPredictor2(buf, tileW, tileH, 8, 3, binary.LittleEndian)
			tiles = append(tiles, encodeZlib(pred))
		}
	}

	bo := binary.LittleEndian
	data := buildSynthTIFF(bo, []synthTIFFPage{{
		isTile: true,
		tags: []synthTIFFTag{
			makeLongTag(bo, tiffTagImageWidth, uint32(w)),
			makeLongTag(bo, tiffTagImageLength, uint32(h)),
			makeShortTag(bo, tiffTagBitsPerSample, 8, 8, 8),
			makeShortTag(bo, tiffTagSamplesPerPixel, 3),
			makeShortTag(bo, tiffTagPhotometric, tiffPhotoRGB),
			makeShortTag(bo, tiffTagCompression, tiffCompDeflate),
			makeShortTag(bo, tiffTagPredictor, 2),
			makeLongTag(bo, tiffTagTileWidth, uint32(tileW)),
			makeLongTag(bo, tiffTagTileLength, uint32(tileH)),
		},
		chunks: tiles,
	}})

	pages, _, err := decodeTIFFPages(data)
	if err != nil || len(pages) != 1 {
		t.Fatalf("tiled+predictor TIFF decode failed: %v", err)
	}
	assertImagesEqual(t, pages[0], wantRGB)

	// Also verify 16-bit Big-Endian RGB strips with Predictor=2 + LZW.
	boBE := binary.BigEndian
	raw16 := make([]byte, w*h*3*2)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := wantRGB.NRGBAAt(x, y)
			off := (y*w + x) * 6
			boBE.PutUint16(raw16[off:off+2], uint16(c.R)<<8|uint16(c.R))
			boBE.PutUint16(raw16[off+2:off+4], uint16(c.G)<<8|uint16(c.G))
			boBE.PutUint16(raw16[off+4:off+6], uint16(c.B)<<8|uint16(c.B))
		}
	}
	pred16 := encodeTIFFPredictor2(raw16, w, h, 16, 3, boBE)
	data16 := buildSynthTIFF(boBE, []synthTIFFPage{{
		tags: []synthTIFFTag{
			makeLongTag(boBE, tiffTagImageWidth, uint32(w)),
			makeLongTag(boBE, tiffTagImageLength, uint32(h)),
			makeShortTag(boBE, tiffTagBitsPerSample, 16, 16, 16),
			makeShortTag(boBE, tiffTagSamplesPerPixel, 3),
			makeShortTag(boBE, tiffTagPhotometric, tiffPhotoRGB),
			makeShortTag(boBE, tiffTagCompression, tiffCompLZW),
			makeShortTag(boBE, tiffTagPredictor, 2),
			makeLongTag(boBE, tiffTagRowsPerStrip, uint32(h)),
		},
		chunks: [][]byte{encodeTIFFLZWMSB(pred16)},
	}})
	pages16, _, err := decodeTIFFPages(data16)
	if err != nil || len(pages16) != 1 {
		t.Fatalf("16-bit BE predictor+LZW decode failed: %v", err)
	}
	assertImagesEqual(t, pages16[0], wantRGB)
}

func TestTIFFMultiPageAndDPI(t *testing.T) {
	p1Img, p1Raw := makeTestPatternRGB(24, 18)

	// Page 2: 1-bit CCITT G4 @ 200 DPI (inch)
	p2W, p2H := 32, 12
	p2Pix := make([]byte, p2W*p2H)
	p2Want := image.NewNRGBA(image.Rect(0, 0, p2W, p2H))
	for y := 0; y < p2H; y++ {
		for x := 0; x < p2W; x++ {
			if (x+y)%3 == 0 {
				p2Pix[y*p2W+x] = 1
				p2Want.SetNRGBA(x, y, color.NRGBA{0, 0, 0, 255})
			} else {
				p2Want.SetNRGBA(x, y, color.NRGBA{255, 255, 255, 255})
			}
		}
	}
	p2G4 := ccitt.EncodeMMR(p2Pix, p2W, p2H, true)

	// Page 3: 8-bit grayscale PackBits @ 100 dots/cm -> 254 DPI
	p3W, p3H := 16, 10
	p3Raw := make([]byte, p3W*p3H)
	p3Want := image.NewNRGBA(image.Rect(0, 0, p3W, p3H))
	for y := 0; y < p3H; y++ {
		for x := 0; x < p3W; x++ {
			v := uint8((x*15 + y*7) & 0xFF)
			p3Raw[y*p3W+x] = v
			p3Want.SetNRGBA(x, y, color.NRGBA{v, v, v, 255})
		}
	}

	for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		multi := buildSynthTIFF(bo, []synthTIFFPage{
			{
				tags: []synthTIFFTag{
					makeLongTag(bo, tiffTagImageWidth, 24),
					makeLongTag(bo, tiffTagImageLength, 18),
					makeShortTag(bo, tiffTagBitsPerSample, 8, 8, 8),
					makeShortTag(bo, tiffTagSamplesPerPixel, 3),
					makeShortTag(bo, tiffTagPhotometric, tiffPhotoRGB),
					makeShortTag(bo, tiffTagCompression, tiffCompDeflate),
					makeLongTag(bo, tiffTagRowsPerStrip, 9), // 2 strips!
					makeRationalTag(bo, tiffTagXResolution, 300, 1),
					makeRationalTag(bo, tiffTagYResolution, 300, 1),
					makeShortTag(bo, tiffTagResolutionUnit, 2),
				},
				chunks: [][]byte{
					encodeZlib(p1Raw[:9*24*3]),
					encodeZlib(p1Raw[9*24*3:]),
				},
			},
			{
				tags: []synthTIFFTag{
					makeLongTag(bo, tiffTagImageWidth, uint32(p2W)),
					makeLongTag(bo, tiffTagImageLength, uint32(p2H)),
					makeShortTag(bo, tiffTagBitsPerSample, 1),
					makeShortTag(bo, tiffTagCompression, tiffCompCCITTG4),
					makeShortTag(bo, tiffTagPhotometric, tiffPhotoWhiteIsZero),
					makeRationalTag(bo, tiffTagXResolution, 200, 1),
					makeRationalTag(bo, tiffTagYResolution, 200, 1),
					makeShortTag(bo, tiffTagResolutionUnit, 2),
				},
				chunks: [][]byte{p2G4},
			},
			{
				tags: []synthTIFFTag{
					makeLongTag(bo, tiffTagImageWidth, uint32(p3W)),
					makeLongTag(bo, tiffTagImageLength, uint32(p3H)),
					makeShortTag(bo, tiffTagBitsPerSample, 8),
					makeShortTag(bo, tiffTagCompression, tiffCompPackBits),
					makeShortTag(bo, tiffTagPhotometric, tiffPhotoBlackIsZero),
					makeRationalTag(bo, tiffTagXResolution, 100, 1),
					makeRationalTag(bo, tiffTagYResolution, 100, 1),
					makeShortTag(bo, tiffTagResolutionUnit, 3), // centimeters -> 254 DPI
				},
				chunks: [][]byte{encodePackBits(p3Raw, false)},
			},
		})

		pages, dpis, err := decodeTIFFPages(multi)
		if err != nil {
			t.Fatalf("multi-page TIFF decode failed: %v", err)
		}
		if len(pages) != 3 || len(dpis) != 3 {
			t.Fatalf("expected 3 pages, got %d pages, %d dpis", len(pages), len(dpis))
		}
		assertImagesEqual(t, pages[0], p1Img)
		assertImagesEqual(t, pages[1], p2Want)
		assertImagesEqual(t, pages[2], p3Want)
		if math.Abs(dpis[0]-300) > 0.01 || math.Abs(dpis[1]-200) > 0.01 || math.Abs(dpis[2]-254) > 0.01 {
			t.Fatalf("unexpected DPIs: %v (want [300 200 254])", dpis)
		}
	}

	// Cyclic IFD safety check.
	cyclic := []byte{
		'I', 'I', 0x2A, 0x00,
		0x08, 0x00, 0x00, 0x00, // first IFD at offset 8
		0x00, 0x00, // 0 entries
		0x08, 0x00, 0x00, 0x00, // next IFD loops back to 8!
	}
	if _, _, err := decodeTIFFPages(cyclic); err == nil {
		t.Fatalf("expected error on cyclic/invalid IFD")
	}
}

func injectPNGpHYs(pngBytes []byte, ppux, ppuy uint32, unit byte) []byte {
	// Insert pHYs chunk immediately after IHDR (8-byte sig + 25-byte IHDR = 33).
	var chunk bytes.Buffer
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], 9)
	chunk.Write(lenBuf[:])
	body := make([]byte, 13)
	copy(body[0:4], "pHYs")
	binary.BigEndian.PutUint32(body[4:8], ppux)
	binary.BigEndian.PutUint32(body[8:12], ppuy)
	body[12] = unit
	chunk.Write(body)
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc32.ChecksumIEEE(body))
	chunk.Write(crcBuf[:])

	out := make([]byte, 0, len(pngBytes)+chunk.Len())
	out = append(out, pngBytes[:33]...)
	out = append(out, chunk.Bytes()...)
	out = append(out, pngBytes[33:]...)
	return out
}

func injectJPEGJFIFDPI(jpgBytes []byte, dpi uint16) []byte {
	// Insert JFIF APP0 segment right after SOI (FF D8).
	app0 := []byte{
		0xFF, 0xE0,
		0x00, 0x10, // length = 16
		'J', 'F', 'I', 'F', 0x00,
		0x01, 0x01, // version 1.1
		0x01, // units = DPI
		byte(dpi >> 8), byte(dpi),
		byte(dpi >> 8), byte(dpi),
		0x00, 0x00, // no thumbnail
	}
	out := make([]byte, 0, len(jpgBytes)+len(app0))
	out = append(out, jpgBytes[:2]...)
	out = append(out, app0...)
	out = append(out, jpgBytes[2:]...)
	return out
}

func TestDecodeImagePagesAndFiles(t *testing.T) {
	dir := t.TempDir()
	wantRGB, rawRGB := makeTestPatternRGB(28, 20)

	t.Run("MultiPageTIFFFile", func(t *testing.T) {
		bo := binary.LittleEndian
		data := buildSynthTIFF(bo, []synthTIFFPage{
			{
				tags: []synthTIFFTag{
					makeLongTag(bo, tiffTagImageWidth, 28),
					makeLongTag(bo, tiffTagImageLength, 20),
					makeShortTag(bo, tiffTagBitsPerSample, 8, 8, 8),
					makeShortTag(bo, tiffTagSamplesPerPixel, 3),
					makeShortTag(bo, tiffTagPhotometric, tiffPhotoRGB),
					makeShortTag(bo, tiffTagCompression, tiffCompDeflate),
					makeRationalTag(bo, tiffTagXResolution, 300, 1),
					makeRationalTag(bo, tiffTagYResolution, 300, 1),
				},
				chunks: [][]byte{encodeZlib(rawRGB)},
			},
			{
				tags: []synthTIFFTag{
					makeLongTag(bo, tiffTagImageWidth, 28),
					makeLongTag(bo, tiffTagImageLength, 20),
					makeShortTag(bo, tiffTagBitsPerSample, 8, 8, 8),
					makeShortTag(bo, tiffTagSamplesPerPixel, 3),
					makeShortTag(bo, tiffTagPhotometric, tiffPhotoRGB),
					makeShortTag(bo, tiffTagCompression, tiffCompNone),
					makeRationalTag(bo, tiffTagXResolution, 150, 1),
					makeRationalTag(bo, tiffTagYResolution, 150, 1),
				},
				chunks: [][]byte{rawRGB},
			},
		})
		path := filepath.Join(dir, "multi.tif")
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		pages, dpis, err := decodeImageFilePages(path)
		if err != nil || len(pages) != 2 {
			t.Fatalf("decodeImageFilePages TIFF failed: err=%v pages=%d", err, len(pages))
		}
		assertImagesEqual(t, pages[0], wantRGB)
		assertImagesEqual(t, pages[1], wantRGB)
		if math.Abs(dpis[0]-300) > 0.01 || math.Abs(dpis[1]-150) > 0.01 {
			t.Fatalf("unexpected TIFF DPIs: %v", dpis)
		}
	})

	t.Run("PNGFileWithDPI", func(t *testing.T) {
		var buf bytes.Buffer
		if err := png.Encode(&buf, wantRGB); err != nil {
			t.Fatal(err)
		}
		// 300 DPI = 11811 pixels/meter
		pngWithDPI := injectPNGpHYs(buf.Bytes(), 11811, 11811, 1)
		path := filepath.Join(dir, "scan.png")
		if err := os.WriteFile(path, pngWithDPI, 0o644); err != nil {
			t.Fatal(err)
		}
		pages, dpis, err := decodeImageFilePages(path)
		if err != nil || len(pages) != 1 {
			t.Fatalf("decodeImageFilePages PNG failed: err=%v", err)
		}
		assertImagesEqual(t, pages[0], wantRGB)
		if math.Abs(dpis[0]-300) > 0.1 {
			t.Fatalf("expected PNG DPI ~300, got %.2f", dpis[0])
		}
	})

	t.Run("JPEGFileWithDPI", func(t *testing.T) {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, wantRGB, &jpeg.Options{Quality: 95}); err != nil {
			t.Fatal(err)
		}
		jpgWithDPI := injectJPEGJFIFDPI(buf.Bytes(), 150)
		path := filepath.Join(dir, "scan.jpg")
		if err := os.WriteFile(path, jpgWithDPI, 0o644); err != nil {
			t.Fatal(err)
		}
		pages, dpis, err := decodeImageFilePages(path)
		if err != nil || len(pages) != 1 {
			t.Fatalf("decodeImageFilePages JPEG failed: err=%v", err)
		}
		if pages[0].Bounds().Dx() != 28 || pages[0].Bounds().Dy() != 20 {
			t.Fatalf("unexpected JPEG dimensions: %v", pages[0].Bounds())
		}
		if math.Abs(dpis[0]-150) > 0.01 {
			t.Fatalf("expected JPEG DPI 150, got %.2f", dpis[0])
		}
	})

	t.Run("UnknownMagicRejected", func(t *testing.T) {
		if _, _, err := decodeImagePages([]byte("NOT_AN_IMAGE_FORMAT")); err == nil {
			t.Fatalf("expected error for unknown image magic")
		}
	})
}

// ============================================================================
// Tests: JPEG EXIF Orientation (1..8), JPEG-in-TIFF (Comp=7), and BigTIFF
// ============================================================================

// inverseTIFFOrientation transforms an upright image into the stored pixel
// layout corresponding to EXIF/TIFF Orientation 1..8, such that
// applyTIFFOrientation(inverseTIFFOrientation(upright, o), o) == upright.
func inverseTIFFOrientation(upright *image.NRGBA, orient uint32) *image.NRGBA {
	switch orient {
	case 2:
		return flipImage(upright, true, false)
	case 3:
		return rotate90(upright, 180)
	case 4:
		return flipImage(upright, false, true)
	case 5:
		// Forward is flipX(rot90); inverse is rot270(flipX).
		return rotate90(flipImage(upright, true, false), 270)
	case 6:
		// Forward is rot90 CW; inverse is rot270 CW.
		return rotate90(upright, 270)
	case 7:
		// Forward is flipX(rot270); inverse is rot90(flipX).
		return rotate90(flipImage(upright, true, false), 90)
	case 8:
		// Forward is rot270 CW; inverse is rot90 CW.
		return rotate90(upright, 90)
	default:
		return cloneNRGBA(upright)
	}
}

// injectJPEGExif inserts an APP1 "Exif\x00\x00" segment with an embedded classic
// TIFF IFD0 carrying Orientation (tag 0x0112) and optional X/YResolution DPI.
func injectJPEGExif(jpgBytes []byte, bo binary.ByteOrder, orient uint16, dpi uint32) []byte {
	var tiff bytes.Buffer
	if bo == binary.LittleEndian {
		tiff.Write([]byte{'I', 'I', 0x2A, 0x00})
	} else {
		tiff.Write([]byte{'M', 'M', 0x00, 0x2A})
	}
	var tmp4 [4]byte
	bo.PutUint32(tmp4[:], 8) // IFD0 starts immediately at offset 8
	tiff.Write(tmp4[:])

	tags := []synthTIFFTag{
		makeShortTag(bo, tiffTagOrientation, orient),
	}
	if dpi > 0 {
		tags = append(tags,
			makeRationalTag(bo, tiffTagXResolution, dpi, 1),
			makeRationalTag(bo, tiffTagYResolution, dpi, 1),
			makeShortTag(bo, tiffTagResolutionUnit, 2),
		)
	}
	sort.Slice(tags, func(i, j int) bool { return tags[i].tag < tags[j].tag })

	var tmp2 [2]byte
	bo.PutUint16(tmp2[:], uint16(len(tags)))
	tiff.Write(tmp2[:])

	// Out-of-line payloads go right after IFD + 4-byte nextIFD(0).
	dataCursor := uint32(8 + 2 + len(tags)*12 + 4)
	var outOfLine bytes.Buffer
	for _, tg := range tags {
		bo.PutUint16(tmp2[:], tg.tag)
		tiff.Write(tmp2[:])
		bo.PutUint16(tmp2[:], tg.typ)
		tiff.Write(tmp2[:])
		bo.PutUint32(tmp4[:], tg.count)
		tiff.Write(tmp4[:])
		if len(tg.val) <= 4 {
			var inline [4]byte
			copy(inline[:], tg.val)
			tiff.Write(inline[:])
		} else {
			bo.PutUint32(tmp4[:], dataCursor)
			tiff.Write(tmp4[:])
			outOfLine.Write(tg.val)
			dataCursor += uint32(len(tg.val))
		}
	}
	tiff.Write([]byte{0, 0, 0, 0}) // nextIFD = 0
	tiff.Write(outOfLine.Bytes())

	payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	segLen := uint16(len(payload) + 2)
	app1 := make([]byte, 0, 4+len(payload))
	app1 = append(app1, 0xFF, 0xE1, byte(segLen>>8), byte(segLen))
	app1 = append(app1, payload...)

	out := make([]byte, 0, len(jpgBytes)+len(app1))
	out = append(out, jpgBytes[:2]...)
	out = append(out, app1...)
	out = append(out, jpgBytes[2:]...)
	return out
}

func makeQuadrantTestImage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	tl := color.NRGBA{230, 30, 30, 255}  // red
	tr := color.NRGBA{30, 210, 40, 255}  // green
	bl := color.NRGBA{30, 60, 230, 255}  // blue
	br := color.NRGBA{240, 220, 30, 255} // yellow
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			switch {
			case x < w/2 && y < h/2:
				img.SetNRGBA(x, y, tl)
			case x >= w/2 && y < h/2:
				img.SetNRGBA(x, y, tr)
			case x < w/2 && y >= h/2:
				img.SetNRGBA(x, y, bl)
			default:
				img.SetNRGBA(x, y, br)
			}
		}
	}
	return img
}

func assertApproxColor(t *testing.T, img *image.NRGBA, x, y int, want color.NRGBA, tol int) {
	t.Helper()
	got := img.NRGBAAt(x, y)
	if absInt(int(got.R)-int(want.R)) > tol ||
		absInt(int(got.G)-int(want.G)) > tol ||
		absInt(int(got.B)-int(want.B)) > tol {
		t.Fatalf("pixel (%d,%d) = %+v, want ~%+v (tol %d)", x, y, got, want, tol)
	}
}

func TestJPEGEXIFOrientationAllEight(t *testing.T) {
	const w, h = 64, 40 // distinct aspect ratio catches missing 90/270 swaps!
	upright := makeQuadrantTestImage(w, h)

	for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		for orient := uint32(1); orient <= 8; orient++ {
			stored := inverseTIFFOrientation(upright, orient)
			var jpgBuf bytes.Buffer
			if err := jpeg.Encode(&jpgBuf, stored, &jpeg.Options{Quality: 98}); err != nil {
				t.Fatalf("orient %d jpeg.Encode: %v", orient, err)
			}
			// Inject BOTH APP1 Exif (orientation + DPI) and APP0 JFIF (different order test).
			jpgWithExif := injectJPEGExif(jpgBuf.Bytes(), bo, uint16(orient), 240)
			if orient%2 == 0 {
				// Also prepend APP0 JFIF DPI=300 so APP0 appears before APP1 Exif!
				jpgWithExif = injectJPEGJFIFDPI(jpgWithExif, 300)
			}

			gotDPI, gotOrient := extractJPEGMetadata(jpgWithExif)
			if gotOrient != orient {
				t.Fatalf("orient %d (%v): extractJPEGMetadata orient = %d", orient, bo, gotOrient)
			}
			wantDPI := 240.0
			if orient%2 == 0 {
				wantDPI = 300.0
			}
			if math.Abs(gotDPI-wantDPI) > 0.01 {
				t.Fatalf("orient %d (%v): extractJPEGMetadata dpi = %.2f, want %.2f", orient, bo, gotDPI, wantDPI)
			}
			if math.Abs(extractJPEGDPI(jpgWithExif)-wantDPI) > 0.01 {
				t.Fatalf("orient %d: extractJPEGDPI mismatch", orient)
			}

			pages, dpis, err := decodeImagePages(jpgWithExif)
			if err != nil || len(pages) != 1 {
				t.Fatalf("orient %d decodeImagePages failed: err=%v pages=%d", orient, err, len(pages))
			}
			got := pages[0]
			if got.Bounds().Dx() != w || got.Bounds().Dy() != h {
				t.Fatalf("orient %d (%v): got dims %dx%d, want upright %dx%d",
					orient, bo, got.Bounds().Dx(), got.Bounds().Dy(), w, h)
			}
			if math.Abs(dpis[0]-wantDPI) > 0.01 {
				t.Fatalf("orient %d: decodeImagePages dpi = %.2f, want %.2f", orient, dpis[0], wantDPI)
			}

			// Verify all four quadrant centers match the upright reference.
			assertApproxColor(t, got, w/4, h/4, color.NRGBA{230, 30, 30, 255}, 18)
			assertApproxColor(t, got, 3*w/4, h/4, color.NRGBA{30, 210, 40, 255}, 18)
			assertApproxColor(t, got, w/4, 3*h/4, color.NRGBA{30, 60, 230, 255}, 18)
			assertApproxColor(t, got, 3*w/4, 3*h/4, color.NRGBA{240, 220, 30, 255}, 18)
		}
	}
}

// splitJPEGTablesAndPayload splits a complete baseline JPEG into a TIFF
// Tech Note #2 JPEGTables stream (SOI + DQT/DHT + EOI) and an abbreviated
// strip/tile payload (SOI + SOF/SOS/entropy + EOI) without DQT/DHT.
func splitJPEGTablesAndPayload(t *testing.T, fullJPEG []byte) (tables, abbrev []byte) {
	t.Helper()
	if len(fullJPEG) < 4 || fullJPEG[0] != 0xFF || fullJPEG[1] != 0xD8 {
		t.Fatal("not a JPEG stream")
	}
	var tblBuf, payBuf bytes.Buffer
	tblBuf.Write([]byte{0xFF, 0xD8})
	payBuf.Write([]byte{0xFF, 0xD8})

	pos := 2
	for pos < len(fullJPEG) {
		if fullJPEG[pos] != 0xFF {
			t.Fatalf("expected 0xFF marker at %d", pos)
		}
		mStart := pos
		for pos < len(fullJPEG) && fullJPEG[pos] == 0xFF {
			pos++
		}
		if pos >= len(fullJPEG) {
			break
		}
		marker := fullJPEG[pos]
		pos++
		if marker == 0xDA { // SOS: remainder through EOI goes into payload
			payBuf.Write(fullJPEG[mStart:])
			break
		}
		if marker == 0xD9 {
			payBuf.Write(fullJPEG[mStart:pos])
			break
		}
		if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			payBuf.Write(fullJPEG[mStart:pos])
			continue
		}
		segLen := int(binary.BigEndian.Uint16(fullJPEG[pos : pos+2]))
		segEnd := pos + segLen
		segBytes := fullJPEG[mStart:segEnd]
		if marker == 0xDB || marker == 0xC4 { // DQT or DHT -> JPEGTables
			tblBuf.Write(segBytes)
		} else {
			payBuf.Write(segBytes)
		}
		pos = segEnd
	}
	tblBuf.Write([]byte{0xFF, 0xD9})
	return tblBuf.Bytes(), payBuf.Bytes()
}

func TestTIFFJPEGCompression7(t *testing.T) {
	bo := binary.LittleEndian

	t.Run("StripsWithSharedJPEGTables", func(t *testing.T) {
		const w, h = 48, 32
		const rps = 16
		want := makeQuadrantTestImage(w, h)

		// Encode 2 strips, splitting out shared JPEGTables (tag 347).
		var sharedTables []byte
		strips := make([][]byte, 2)
		for si := 0; si < 2; si++ {
			sub := want.SubImage(image.Rect(0, si*rps, w, (si+1)*rps))
			var jb bytes.Buffer
			if err := jpeg.Encode(&jb, sub, &jpeg.Options{Quality: 98}); err != nil {
				t.Fatal(err)
			}
			tbl, abbrev := splitJPEGTablesAndPayload(t, jb.Bytes())
			if si == 0 {
				sharedTables = tbl
			}
			// Confirm abbreviated strip alone cannot be decoded without JPEGTables!
			if _, err := jpeg.Decode(bytes.NewReader(abbrev)); err == nil {
				t.Fatalf("expected abbreviated strip %d to require JPEGTables", si)
			}
			strips[si] = abbrev
		}

		data := buildSynthTIFF(bo, []synthTIFFPage{{
			tags: []synthTIFFTag{
				makeLongTag(bo, tiffTagImageWidth, w),
				makeLongTag(bo, tiffTagImageLength, h),
				makeShortTag(bo, tiffTagBitsPerSample, 8, 8, 8),
				makeShortTag(bo, tiffTagCompression, tiffCompJPEG),
				makeShortTag(bo, tiffTagPhotometric, tiffPhotoYCbCr),
				makeShortTag(bo, tiffTagSamplesPerPixel, 3),
				makeLongTag(bo, tiffTagRowsPerStrip, rps),
				{tag: tiffTagJPEGTables, typ: 7, count: uint32(len(sharedTables)), val: sharedTables},
			},
			chunks: strips,
		}})

		pages, _, err := decodeTIFFPages(data)
		if err != nil || len(pages) != 1 {
			t.Fatalf("JPEG-in-TIFF strip decode failed: %v", err)
		}
		got := pages[0]
		if got.Bounds().Dx() != w || got.Bounds().Dy() != h {
			t.Fatalf("unexpected dims: %v", got.Bounds())
		}
		assertApproxColor(t, got, w/4, h/4, color.NRGBA{230, 30, 30, 255}, 18)
		assertApproxColor(t, got, 3*w/4, h/4, color.NRGBA{30, 210, 40, 255}, 18)
		assertApproxColor(t, got, w/4, 3*h/4, color.NRGBA{30, 60, 230, 255}, 18)
		assertApproxColor(t, got, 3*w/4, 3*h/4, color.NRGBA{240, 220, 30, 255}, 18)
	})

	t.Run("TiledJPEGInTIFFNonMultipleDims", func(t *testing.T) {
		const w, h = 38, 28
		const tw, th = 16, 16
		want := makeQuadrantTestImage(w, h)

		tilesAcross := (w + tw - 1) / tw
		tilesDown := (h + th - 1) / th
		var sharedTables []byte
		var tiles [][]byte
		for ty := 0; ty < tilesDown; ty++ {
			for tx := 0; tx < tilesAcross; tx++ {
				tile := image.NewNRGBA(image.Rect(0, 0, tw, th))
				for ly := 0; ly < th; ly++ {
					for lx := 0; lx < tw; lx++ {
						sx := min(w-1, tx*tw+lx)
						sy := min(h-1, ty*th+ly)
						tile.SetNRGBA(lx, ly, want.NRGBAAt(sx, sy))
					}
				}
				var jb bytes.Buffer
				if err := jpeg.Encode(&jb, tile, &jpeg.Options{Quality: 98}); err != nil {
					t.Fatal(err)
				}
				tbl, abbrev := splitJPEGTablesAndPayload(t, jb.Bytes())
				if len(sharedTables) == 0 {
					sharedTables = tbl
				}
				tiles = append(tiles, abbrev)
			}
		}

		data := buildSynthTIFF(binary.BigEndian, []synthTIFFPage{{
			isTile: true,
			tags: []synthTIFFTag{
				makeLongTag(binary.BigEndian, tiffTagImageWidth, w),
				makeLongTag(binary.BigEndian, tiffTagImageLength, h),
				makeShortTag(binary.BigEndian, tiffTagCompression, tiffCompJPEG),
				makeShortTag(binary.BigEndian, tiffTagPhotometric, tiffPhotoYCbCr),
				makeLongTag(binary.BigEndian, tiffTagTileWidth, tw),
				makeLongTag(binary.BigEndian, tiffTagTileLength, th),
				{tag: tiffTagJPEGTables, typ: 7, count: uint32(len(sharedTables)), val: sharedTables},
			},
			chunks: tiles,
		}})

		pages, _, err := decodeTIFFPages(data)
		if err != nil || len(pages) != 1 {
			t.Fatalf("JPEG-in-TIFF tiled decode failed: %v", err)
		}
		got := pages[0]
		if got.Bounds().Dx() != w || got.Bounds().Dy() != h {
			t.Fatalf("unexpected dims: %v", got.Bounds())
		}
		assertApproxColor(t, got, 6, 6, color.NRGBA{230, 30, 30, 255}, 18)
		assertApproxColor(t, got, w-6, 6, color.NRGBA{30, 210, 40, 255}, 18)
		assertApproxColor(t, got, 6, h-6, color.NRGBA{30, 60, 230, 255}, 18)
		assertApproxColor(t, got, w-6, h-6, color.NRGBA{240, 220, 30, 255}, 18)
	})

	t.Run("StandaloneGrayscaleJPEGStripNoTablesTag", func(t *testing.T) {
		const w, h = 32, 16
		gray := image.NewGray(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				if x < w/2 {
					gray.SetGray(x, y, color.Gray{Y: 30})
				} else {
					gray.SetGray(x, y, color.Gray{Y: 225})
				}
			}
		}
		var jb bytes.Buffer
		if err := jpeg.Encode(&jb, gray, &jpeg.Options{Quality: 98}); err != nil {
			t.Fatal(err)
		}
		data := buildSynthTIFF(bo, []synthTIFFPage{{
			tags: []synthTIFFTag{
				makeLongTag(bo, tiffTagImageWidth, w),
				makeLongTag(bo, tiffTagImageLength, h),
				makeShortTag(bo, tiffTagCompression, tiffCompJPEG),
				makeShortTag(bo, tiffTagPhotometric, tiffPhotoBlackIsZero),
				makeShortTag(bo, tiffTagSamplesPerPixel, 1),
			},
			chunks: [][]byte{jb.Bytes()},
		}})
		pages, _, err := decodeTIFFPages(data)
		if err != nil || len(pages) != 1 {
			t.Fatalf("standalone grayscale JPEG-in-TIFF failed: %v", err)
		}
		assertApproxColor(t, pages[0], 4, 8, color.NRGBA{30, 30, 30, 255}, 12)
		assertApproxColor(t, pages[0], w-5, 8, color.NRGBA{225, 225, 225, 255}, 12)
	})
}

// ============================================================================
// Synthetic BigTIFF Builder & Exhaustive Tests
// ============================================================================

type synthBigTIFFTag struct {
	tag   uint16
	typ   uint16
	count uint64
	val   []byte
}

type synthBigTIFFPage struct {
	tags   []synthBigTIFFTag
	chunks [][]byte
	isTile bool
}

func makeLong8Tag(bo binary.ByteOrder, tag uint16, vals ...uint64) synthBigTIFFTag {
	b := make([]byte, len(vals)*8)
	for i, v := range vals {
		bo.PutUint64(b[i*8:i*8+8], v)
	}
	return synthBigTIFFTag{tag: tag, typ: 16, count: uint64(len(vals)), val: b}
}

func toBigTag(t synthTIFFTag) synthBigTIFFTag {
	return synthBigTIFFTag{tag: t.tag, typ: t.typ, count: uint64(t.count), val: t.val}
}

func buildSynthBigTIFF(bo binary.ByteOrder, pages []synthBigTIFFPage) []byte {
	var buf bytes.Buffer
	var tmp2 [2]byte
	var tmp8 [8]byte

	if bo == binary.LittleEndian {
		buf.Write([]byte{'I', 'I', 0x2B, 0x00})
	} else {
		buf.Write([]byte{'M', 'M', 0x00, 0x2B})
	}
	bo.PutUint16(tmp2[:], 8) // offset byte size = 8
	buf.Write(tmp2[:])
	bo.PutUint16(tmp2[:], 0) // reserved = 0
	buf.Write(tmp2[:])
	buf.Write(make([]byte, 8)) // first IFD offset placeholder at [8:16]

	nextIFDPtrPos := 8
	for _, pg := range pages {
		offsets := make([]uint64, len(pg.chunks))
		counts := make([]uint64, len(pg.chunks))
		for i, ch := range pg.chunks {
			offsets[i] = uint64(buf.Len())
			counts[i] = uint64(len(ch))
			buf.Write(ch)
			if buf.Len()%2 != 0 {
				buf.WriteByte(0)
			}
		}

		tags := append([]synthBigTIFFTag(nil), pg.tags...)
		if pg.isTile {
			tags = append(tags,
				makeLong8Tag(bo, tiffTagTileOffsets, offsets...),
				makeLong8Tag(bo, tiffTagTileByteCounts, counts...),
			)
		} else {
			tags = append(tags,
				makeLong8Tag(bo, tiffTagStripOffsets, offsets...),
				makeLong8Tag(bo, tiffTagStripByteCounts, counts...),
			)
		}
		sort.Slice(tags, func(i, j int) bool { return tags[i].tag < tags[j].tag })

		// Out-of-line payloads (> 8 bytes in BigTIFF).
		outOffs := make([]uint64, len(tags))
		for i, tg := range tags {
			if len(tg.val) > 8 {
				outOffs[i] = uint64(buf.Len())
				buf.Write(tg.val)
				if buf.Len()%2 != 0 {
					buf.WriteByte(0)
				}
			}
		}

		ifdOff := uint64(buf.Len())
		bBytes := buf.Bytes()
		bo.PutUint64(bBytes[nextIFDPtrPos:nextIFDPtrPos+8], ifdOff)

		bo.PutUint64(tmp8[:], uint64(len(tags)))
		buf.Write(tmp8[:])

		for i, tg := range tags {
			bo.PutUint16(tmp2[:], tg.tag)
			buf.Write(tmp2[:])
			bo.PutUint16(tmp2[:], tg.typ)
			buf.Write(tmp2[:])
			bo.PutUint64(tmp8[:], tg.count)
			buf.Write(tmp8[:])
			if len(tg.val) <= 8 {
				var inline [8]byte
				copy(inline[:], tg.val)
				buf.Write(inline[:])
			} else {
				bo.PutUint64(tmp8[:], outOffs[i])
				buf.Write(tmp8[:])
			}
		}
		nextIFDPtrPos = buf.Len()
		buf.Write(make([]byte, 8)) // nextIFD placeholder
	}
	return buf.Bytes()
}

func TestBigTIFFMultiPageStripsTilesAndErrors(t *testing.T) {
	// Page 1: Multi-strip Deflate RGB @ 300 DPI with LONG8 dimensions & offsets.
	p1Img, p1Raw := makeTestPatternRGB(24, 18)

	// Page 2: Tiled RGB with Predictor=2 + Deflate (non-multiple 22x19, 16x16 tiles).
	const tw, th = 16, 16
	const p2W, p2H = 22, 19
	p2Img, _ := makeTestPatternRGB(p2W, p2H)
	tilesAcross := (p2W + tw - 1) / tw
	tilesDown := (p2H + th - 1) / th
	var p2Tiles [][]byte
	for ty := 0; ty < tilesDown; ty++ {
		for tx := 0; tx < tilesAcross; tx++ {
			buf := make([]byte, tw*th*3)
			for ly := 0; ly < th; ly++ {
				for lx := 0; lx < tw; lx++ {
					sx, sy := tx*tw+lx, ty*th+ly
					if sx < p2W && sy < p2H {
						c := p2Img.NRGBAAt(sx, sy)
						o := (ly*tw + lx) * 3
						buf[o], buf[o+1], buf[o+2] = c.R, c.G, c.B
					}
				}
			}
			pred := encodeTIFFPredictor2(buf, tw, th, 8, 3, binary.LittleEndian)
			p2Tiles = append(p2Tiles, encodeZlib(pred))
		}
	}

	// Page 3: JPEG-in-TIFF inside BigTIFF!
	p3Img := makeQuadrantTestImage(32, 24)
	var p3JB bytes.Buffer
	if err := jpeg.Encode(&p3JB, p3Img, &jpeg.Options{Quality: 98}); err != nil {
		t.Fatal(err)
	}
	p3Tables, p3Abbrev := splitJPEGTablesAndPayload(t, p3JB.Bytes())

	for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		data := buildSynthBigTIFF(bo, []synthBigTIFFPage{
			{
				tags: []synthBigTIFFTag{
					makeLong8Tag(bo, tiffTagImageWidth, 24),
					makeLong8Tag(bo, tiffTagImageLength, 18),
					toBigTag(makeShortTag(bo, tiffTagBitsPerSample, 8, 8, 8)),
					toBigTag(makeShortTag(bo, tiffTagSamplesPerPixel, 3)),
					toBigTag(makeShortTag(bo, tiffTagPhotometric, tiffPhotoRGB)),
					toBigTag(makeShortTag(bo, tiffTagCompression, tiffCompDeflate)),
					makeLong8Tag(bo, tiffTagRowsPerStrip, 9),
					toBigTag(makeRationalTag(bo, tiffTagXResolution, 300, 1)),
					toBigTag(makeRationalTag(bo, tiffTagYResolution, 300, 1)),
					toBigTag(makeShortTag(bo, tiffTagResolutionUnit, 2)),
				},
				chunks: [][]byte{
					encodeZlib(p1Raw[:9*24*3]),
					encodeZlib(p1Raw[9*24*3:]),
				},
			},
			{
				isTile: true,
				tags: []synthBigTIFFTag{
					makeLong8Tag(bo, tiffTagImageWidth, p2W),
					makeLong8Tag(bo, tiffTagImageLength, p2H),
					toBigTag(makeShortTag(bo, tiffTagBitsPerSample, 8, 8, 8)),
					toBigTag(makeShortTag(bo, tiffTagSamplesPerPixel, 3)),
					toBigTag(makeShortTag(bo, tiffTagPhotometric, tiffPhotoRGB)),
					toBigTag(makeShortTag(bo, tiffTagCompression, tiffCompDeflate)),
					toBigTag(makeShortTag(bo, tiffTagPredictor, 2)),
					makeLong8Tag(bo, tiffTagTileWidth, tw),
					makeLong8Tag(bo, tiffTagTileLength, th),
					toBigTag(makeRationalTag(bo, tiffTagXResolution, 200, 1)),
					toBigTag(makeRationalTag(bo, tiffTagYResolution, 200, 1)),
				},
				chunks: p2Tiles,
			},
			{
				tags: []synthBigTIFFTag{
					makeLong8Tag(bo, tiffTagImageWidth, 32),
					makeLong8Tag(bo, tiffTagImageLength, 24),
					toBigTag(makeShortTag(bo, tiffTagCompression, tiffCompJPEG)),
					toBigTag(makeShortTag(bo, tiffTagPhotometric, tiffPhotoYCbCr)),
					{tag: tiffTagJPEGTables, typ: 7, count: uint64(len(p3Tables)), val: p3Tables},
				},
				chunks: [][]byte{p3Abbrev},
			},
		})

		// Decode via both decodeTIFFPages and magic-sniffing decodeImagePages.
		pages, dpis, err := decodeImagePages(data)
		if err != nil {
			t.Fatalf("BigTIFF (%v) decodeImagePages failed: %v", bo, err)
		}
		if len(pages) != 3 || len(dpis) != 3 {
			t.Fatalf("BigTIFF (%v): got %d pages, want 3", bo, len(pages))
		}
		assertImagesEqual(t, pages[0], p1Img)
		assertImagesEqual(t, pages[1], p2Img)
		assertApproxColor(t, pages[2], 8, 6, color.NRGBA{230, 30, 30, 255}, 18)
		assertApproxColor(t, pages[2], 24, 18, color.NRGBA{240, 220, 30, 255}, 18)
		if math.Abs(dpis[0]-300) > 0.01 || math.Abs(dpis[1]-200) > 0.01 {
			t.Fatalf("BigTIFF (%v) DPIs = %v, want [300 200 0]", bo, dpis)
		}
	}

	// Error cases: short header, bad offset size, cyclic BigTIFF IFD.
	if _, _, err := decodeTIFFPages([]byte{'I', 'I', 0x2B, 0x00, 8, 0, 0, 0}); err == nil {
		t.Fatal("expected error for truncated BigTIFF header")
	}
	badOffSize := []byte{'I', 'I', 0x2B, 0x00, 4, 0, 0, 0, 16, 0, 0, 0, 0, 0, 0, 0}
	if _, _, err := decodeTIFFPages(badOffSize); err == nil {
		t.Fatal("expected error for BigTIFF offsetSize != 8")
	}
	cyclicBig := make([]byte, 32)
	copy(cyclicBig[0:4], []byte{'I', 'I', 0x2B, 0x00})
	binary.LittleEndian.PutUint16(cyclicBig[4:6], 8)
	binary.LittleEndian.PutUint64(cyclicBig[8:16], 16)  // first IFD at 16
	binary.LittleEndian.PutUint64(cyclicBig[16:24], 0)  // 0 entries
	binary.LittleEndian.PutUint64(cyclicBig[24:32], 16) // loops back to 16
	if _, _, err := decodeTIFFPages(cyclicBig); err == nil {
		t.Fatal("expected error for cyclic/invalid BigTIFF IFD")
	}
}
