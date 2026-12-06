package gopdf

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// ============================================================================
// JPEG 2000 (.jp2 / .j2k) Direct Scan Input Tests
// ============================================================================

func testJPXReadVector(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "jpx", name))
	if err != nil {
		t.Fatalf("read testdata/jpx/%s: %v", name, err)
	}
	return data
}

func testJPXBox(kind string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	out := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
	out = append(out, kind...)
	return append(out, body...)
}

func testJPXWrapJP2(cs []byte, headerBoxes ...[]byte) []byte {
	return bytes.Join([][]byte{
		testJPXBox("jP  ", []byte{0x0D, 0x0A, 0x87, 0x0A}),
		testJPXBox("ftyp", []byte("jp2 \x00\x00\x00\x00jp2 ")),
		testJPXBox("jp2h", headerBoxes...),
		testJPXBox("jp2c", cs),
	}, nil)
}

func testJPXColrEnum(cs uint32) []byte {
	return testJPXBox("colr", []byte{1, 0, 0}, binary.BigEndian.AppendUint32(nil, cs))
}

func testJPXResEntry(kind string, vrn, vrd, hrn, hrd uint16, vre, hre int8) []byte {
	var body [10]byte
	binary.BigEndian.PutUint16(body[0:2], vrn)
	binary.BigEndian.PutUint16(body[2:4], vrd)
	binary.BigEndian.PutUint16(body[4:6], hrn)
	binary.BigEndian.PutUint16(body[6:8], hrd)
	body[8] = byte(vre)
	body[9] = byte(hre)
	return testJPXBox(kind, body[:])
}

func TestJPXScanDetectAndRealFiles(t *testing.T) {
	jp2 := testJPXReadVector(t, "ll_colour.jp2")
	j2k := testJPXReadVector(t, "ll_colour.j2k")

	if !isJPXBytes(jp2) {
		t.Fatal("isJPXBytes returned false for ll_colour.jp2")
	}
	if !isJPXBytes(j2k) {
		t.Fatal("isJPXBytes returned false for ll_colour.j2k")
	}
	for _, neg := range [][]byte{
		nil,
		{},
		{0xFF, 0x4F},
		[]byte("RIFF\x10\x00\x00\x00WEBP"),
		[]byte("\x89PNG\r\n\x1a\n"),
		[]byte("not a jpx file at all"),
	} {
		if isJPXBytes(neg) {
			t.Errorf("isJPXBytes falsely matched %q", neg)
		}
	}

	// Lossless 3-component RGB (.jp2 and bare .j2k) and multi-tile .j2k.
	for _, name := range []string{"ll_colour.jp2", "ll_colour.j2k", "tiles.j2k"} {
		t.Run(name, func(t *testing.T) {
			img, dpi, err := decodeJPXScanImage(testJPXReadVector(t, name))
			if err != nil {
				t.Fatalf("decodeJPXScanImage(%s): %v", name, err)
			}
			if dpi != 0 {
				t.Errorf("unexpected DPI %v for %s without res box", dpi, name)
			}
			b := img.Bounds()
			if b != image.Rect(0, 0, 53, 41) || img.Stride != 53*4 {
				t.Fatalf("unexpected bounds %v stride %d", b, img.Stride)
			}
			for y := 0; y < 41; y++ {
				for x := 0; x < 53; x++ {
					got := img.NRGBAAt(x, y)
					want := color.NRGBA{
						R: uint8(jpxPattern(x, y, 0, 255)),
						G: uint8(jpxPattern(x, y, 1, 255)),
						B: uint8(jpxPattern(x, y, 2, 255)),
						A: 255,
					}
					if got != want {
						t.Fatalf("%s pixel (%d,%d) = %v, want %v", name, x, y, got, want)
					}
				}
			}
		})
	}

	// Lossless 1-component grayscale.
	t.Run("ll_grey.j2k", func(t *testing.T) {
		img, _, err := decodeJPXScanImage(testJPXReadVector(t, "ll_grey.j2k"))
		if err != nil {
			t.Fatalf("decodeJPXScanImage(ll_grey.j2k): %v", err)
		}
		if img.Bounds() != image.Rect(0, 0, 61, 47) {
			t.Fatalf("unexpected bounds %v", img.Bounds())
		}
		for y := 0; y < 47; y++ {
			for x := 0; x < 61; x++ {
				v := uint8(jpxPattern(x, y, 0, 255))
				got := img.NRGBAAt(x, y)
				if got != (color.NRGBA{v, v, v, 255}) {
					t.Fatalf("pixel (%d,%d) = %v, want gray %d", x, y, got, v)
				}
			}
		}
	})

	// Lossy 3-component RGB.
	t.Run("lossy_colour.j2k", func(t *testing.T) {
		img, _, err := decodeJPXScanImage(testJPXReadVector(t, "lossy_colour.j2k"))
		if err != nil {
			t.Fatalf("decodeJPXScanImage(lossy_colour.j2k): %v", err)
		}
		if img.Bounds() != image.Rect(0, 0, 53, 41) {
			t.Fatalf("unexpected bounds %v", img.Bounds())
		}
		var sse float64
		for y := 0; y < 41; y++ {
			for x := 0; x < 53; x++ {
				c := img.NRGBAAt(x, y)
				if c.A != 255 {
					t.Fatalf("pixel (%d,%d) alpha = %d, want 255", x, y, c.A)
				}
				dr := float64(c.R) - float64(jpxPattern(x, y, 0, 255))
				dg := float64(c.G) - float64(jpxPattern(x, y, 1, 255))
				db := float64(c.B) - float64(jpxPattern(x, y, 2, 255))
				sse += dr*dr + dg*dg + db*db
			}
		}
		mse := sse / float64(53*41*3)
		psnr := 10 * math.Log10(255.0*255.0/mse)
		if psnr < 26 {
			t.Errorf("lossy_colour.j2k PSNR %.2f dB too low", psnr)
		}
	})

	// 4-component unmarked CMYK (four.j2k).
	t.Run("four.j2k", func(t *testing.T) {
		img, _, err := decodeJPXScanImage(testJPXReadVector(t, "four.j2k"))
		if err != nil {
			t.Fatalf("decodeJPXScanImage(four.j2k): %v", err)
		}
		if img.Bounds() != image.Rect(0, 0, 52, 40) {
			t.Fatalf("unexpected bounds %v", img.Bounds())
		}
		for _, pt := range [][2]int{{0, 0}, {13, 7}, {31, 22}, {51, 39}} {
			c := jpxPattern(pt[0], pt[1], 0, 255)
			m := jpxPattern(pt[0], pt[1], 1, 255)
			y := jpxPattern(pt[0], pt[1], 2, 255)
			k := 255 - jpxPattern(pt[0], pt[1], 3, 255)
			want := color.NRGBA{
				R: uint8((255 - c) * k / 255),
				G: uint8((255 - m) * k / 255),
				B: uint8((255 - y) * k / 255),
				A: 255,
			}
			got := img.NRGBAAt(pt[0], pt[1])
			if got != want {
				t.Fatalf("four.j2k pixel %v = %v, want %v", pt, got, want)
			}
		}
	})

	// Signed 8-bit samples (signed.j2k).
	t.Run("signed.j2k", func(t *testing.T) {
		img, _, err := decodeJPXScanImage(testJPXReadVector(t, "signed.j2k"))
		if err != nil {
			t.Fatalf("decodeJPXScanImage(signed.j2k): %v", err)
		}
		if img.Bounds() != image.Rect(0, 0, 52, 40) {
			t.Fatalf("unexpected bounds %v", img.Bounds())
		}
		for _, pt := range [][2]int{{0, 0}, {13, 7}, {31, 22}, {51, 39}} {
			signedVal := int(int8(jpxPattern(pt[0], pt[1], 0, 255)))
			wantV := uint8(signedVal + 128)
			got := img.NRGBAAt(pt[0], pt[1])
			if got != (color.NRGBA{wantV, wantV, wantV, 255}) {
				t.Fatalf("signed.j2k pixel %v = %v, want %d", pt, got, wantV)
			}
		}
	})

	// 16-bit deep samples (deep.j2k).
	t.Run("deep.j2k", func(t *testing.T) {
		img, _, err := decodeJPXScanImage(testJPXReadVector(t, "deep.j2k"))
		if err != nil {
			t.Fatalf("decodeJPXScanImage(deep.j2k): %v", err)
		}
		if img.Bounds() != image.Rect(0, 0, 40, 30) {
			t.Fatalf("unexpected bounds %v", img.Bounds())
		}
		for _, pt := range [][2]int{{0, 0}, {10, 5}, {25, 19}, {39, 29}} {
			raw16 := int64(jpxPattern(pt[0], pt[1], 0, 65535))
			wantV := uint8((raw16*255 + 65535/2) / 65535)
			got := img.NRGBAAt(pt[0], pt[1])
			if got != (color.NRGBA{wantV, wantV, wantV, 255}) {
				t.Fatalf("deep.j2k pixel %v = %v, want %d", pt, got, wantV)
			}
		}
	})
}

func TestJPXScanDPIExtraction(t *testing.T) {
	cs := testJPXReadVector(t, "ll_colour.j2k")

	// 300 DPI via resc: (30000 / 254) * 10^2 * 0.0254 = 300.00 exactly.
	t.Run("resc_300dpi", func(t *testing.T) {
		resBox := testJPXBox("res ", testJPXResEntry("resc", 30000, 254, 30000, 254, 2, 2))
		jp2 := testJPXWrapJP2(cs, testJPXColrEnum(16), resBox)
		img, dpi, err := decodeJPXScanImage(jp2)
		if err != nil {
			t.Fatalf("decodeJPXScanImage: %v", err)
		}
		if img.Bounds() != image.Rect(0, 0, 53, 41) {
			t.Fatalf("unexpected bounds %v", img.Bounds())
		}
		if math.Abs(dpi-300.0) > 0.01 {
			t.Errorf("got DPI %.4f, want 300.0", dpi)
		}
	})

	// Fallback to resd when resc is absent (150 DPI: 15000/254 * 10^2 * 0.0254 = 150).
	t.Run("resd_fallback_150dpi", func(t *testing.T) {
		resBox := testJPXBox("res ", testJPXResEntry("resd", 15000, 254, 15000, 254, 2, 2))
		jp2 := testJPXWrapJP2(cs, testJPXColrEnum(16), resBox)
		_, dpi, err := decodeJPXScanImage(jp2)
		if err != nil {
			t.Fatalf("decodeJPXScanImage: %v", err)
		}
		if math.Abs(dpi-150.0) > 0.01 {
			t.Errorf("got DPI %.4f, want 150.0", dpi)
		}
	})

	// resc takes precedence over resd when both are present.
	t.Run("resc_preferred_over_resd", func(t *testing.T) {
		resBox := testJPXBox("res ",
			testJPXResEntry("resd", 7200, 254, 7200, 254, 2, 2),
			testJPXResEntry("resc", 11811, 1, 11811, 1, 0, 0), // 11811 ppm ~= 300.00 DPI
		)
		jp2 := testJPXWrapJP2(cs, testJPXColrEnum(16), resBox)
		_, dpi, err := decodeJPXScanImage(jp2)
		if err != nil {
			t.Fatalf("decodeJPXScanImage: %v", err)
		}
		if math.Abs(dpi-300.0) > 0.02 {
			t.Errorf("got DPI %.4f, want ~300.0 (resc preferred over resd)", dpi)
		}
	})

	// Zero denominators must safely yield DPI 0 without panic or NaN.
	t.Run("zero_denominator_safe", func(t *testing.T) {
		resBox := testJPXBox("res ", testJPXResEntry("resc", 1000, 0, 1000, 0, 0, 0))
		jp2 := testJPXWrapJP2(cs, testJPXColrEnum(16), resBox)
		_, dpi, err := decodeJPXScanImage(jp2)
		if err != nil {
			t.Fatalf("decodeJPXScanImage: %v", err)
		}
		if dpi != 0 {
			t.Errorf("got DPI %v, want 0 for zero denominator", dpi)
		}
	})
}

func TestJPXScanColorSpacesAndAlpha(t *testing.T) {
	four := testJPXReadVector(t, "four.j2k")
	colour := testJPXReadVector(t, "ll_colour.j2k")
	grey := testJPXReadVector(t, "ll_grey.j2k")

	// Explicit CMYK (enumCS == 12).
	t.Run("explicit_cmyk", func(t *testing.T) {
		jp2 := testJPXWrapJP2(four, testJPXColrEnum(12))
		img, _, err := decodeJPXScanImage(jp2)
		if err != nil {
			t.Fatalf("decodeJPXScanImage CMYK: %v", err)
		}
		pt := [2]int{13, 7}
		c := jpxPattern(pt[0], pt[1], 0, 255)
		m := jpxPattern(pt[0], pt[1], 1, 255)
		y := jpxPattern(pt[0], pt[1], 2, 255)
		k := 255 - jpxPattern(pt[0], pt[1], 3, 255)
		want := color.NRGBA{
			R: uint8((255 - c) * k / 255),
			G: uint8((255 - m) * k / 255),
			B: uint8((255 - y) * k / 255),
			A: 255,
		}
		if got := img.NRGBAAt(pt[0], pt[1]); got != want {
			t.Fatalf("CMYK pixel %v = %v, want %v", pt, got, want)
		}
	})

	// Explicit RGBA with cdef straight opacity (typ=1) — alpha MUST be preserved.
	t.Run("rgba_with_cdef_alpha", func(t *testing.T) {
		cdef := testJPXBox("cdef", []byte{
			0, 4,
			0, 0, 0, 0, 0, 1,
			0, 1, 0, 0, 0, 2,
			0, 2, 0, 0, 0, 3,
			0, 3, 0, 1, 0, 0, // component 3 = straight opacity
		})
		jp2 := testJPXWrapJP2(four, testJPXColrEnum(16), cdef)
		img, _, err := decodeJPXScanImage(jp2)
		if err != nil {
			t.Fatalf("decodeJPXScanImage RGBA: %v", err)
		}
		for _, pt := range [][2]int{{0, 0}, {13, 7}, {31, 22}, {51, 39}} {
			want := color.NRGBA{
				R: uint8(jpxPattern(pt[0], pt[1], 0, 255)),
				G: uint8(jpxPattern(pt[0], pt[1], 1, 255)),
				B: uint8(jpxPattern(pt[0], pt[1], 2, 255)),
				A: uint8(jpxPattern(pt[0], pt[1], 3, 255)),
			}
			if got := img.NRGBAAt(pt[0], pt[1]); got != want {
				t.Fatalf("RGBA pixel %v = %v, want %v", pt, got, want)
			}
		}
	})

	// 4-component sRGB (enumCS == 16) without cdef still treats 4th component as alpha.
	t.Run("rgba_srgb_no_cdef", func(t *testing.T) {
		jp2 := testJPXWrapJP2(four, testJPXColrEnum(16))
		img, _, err := decodeJPXScanImage(jp2)
		if err != nil {
			t.Fatalf("decodeJPXScanImage sRGB+4: %v", err)
		}
		pt := [2]int{13, 7}
		wantA := uint8(jpxPattern(pt[0], pt[1], 3, 255))
		if got := img.NRGBAAt(pt[0], pt[1]); got.A != wantA {
			t.Fatalf("sRGB+4 alpha = %d, want %d", got.A, wantA)
		}
	})

	// sYCC (enumCS == 18).
	t.Run("sycc", func(t *testing.T) {
		jp2 := testJPXWrapJP2(colour, testJPXColrEnum(18))
		img, _, err := decodeJPXScanImage(jp2)
		if err != nil {
			t.Fatalf("decodeJPXScanImage sYCC: %v", err)
		}
		pt := [2]int{13, 7}
		yv := float64(jpxPattern(pt[0], pt[1], 0, 255))
		cb := float64(jpxPattern(pt[0], pt[1], 1, 255)) - 128
		cr := float64(jpxPattern(pt[0], pt[1], 2, 255)) - 128
		want := color.NRGBA{
			R: clampByte(yv + 1.402*cr),
			G: clampByte(yv - 0.344136*cb - 0.714136*cr),
			B: clampByte(yv + 1.772*cb),
			A: 255,
		}
		if got := img.NRGBAAt(pt[0], pt[1]); got != want {
			t.Fatalf("sYCC pixel %v = %v, want %v", pt, got, want)
		}
	})

	// Palette (pclr + cmap) including 4-column RGBA palette with cdef.
	t.Run("palette_rgba", func(t *testing.T) {
		var table []byte
		for i := 0; i < 256; i++ {
			table = append(table, byte(i), byte(255-i), byte((i*5)&255), byte((i*3+17)&255))
		}
		pclr := testJPXBox("pclr", []byte{1, 0, 4, 7, 7, 7, 7}, table)
		cmap := testJPXBox("cmap", []byte{
			0, 0, 1, 0,
			0, 0, 1, 1,
			0, 0, 1, 2,
			0, 0, 1, 3,
		})
		cdef := testJPXBox("cdef", []byte{
			0, 4,
			0, 0, 0, 0, 0, 1,
			0, 1, 0, 0, 0, 2,
			0, 2, 0, 0, 0, 3,
			0, 3, 0, 1, 0, 0,
		})
		jp2 := testJPXWrapJP2(grey, testJPXColrEnum(16), pclr, cmap, cdef)
		img, _, err := decodeJPXScanImage(jp2)
		if err != nil {
			t.Fatalf("decodeJPXScanImage palette RGBA: %v", err)
		}
		for _, pt := range [][2]int{{0, 0}, {13, 7}, {40, 30}} {
			idx := jpxPattern(pt[0], pt[1], 0, 255)
			want := color.NRGBA{
				R: byte(idx),
				G: byte(255 - idx),
				B: byte((idx * 5) & 255),
				A: byte((idx*3 + 17) & 255),
			}
			if got := img.NRGBAAt(pt[0], pt[1]); got != want {
				t.Fatalf("palette pixel %v = %v, want %v", pt, got, want)
			}
		}
	})
}

func TestJPXScanMalformed(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short", []byte{0xFF, 0x4F}},
		{"garbage", []byte("not a valid jpeg2000 stream")},
		{"jp2_no_codestream", testJPXBox("jP  ", []byte{0x0D, 0x0A, 0x87, 0x0A})},
		{"truncated_siz", []byte{0xFF, 0x4F, 0xFF, 0x51, 0x00, 0x2F, 0x00}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := decodeJPXScanImage(tc.data); err == nil {
				t.Errorf("expected error for malformed JPX %q", tc.name)
			}
		})
	}
}

// ============================================================================
// Self-Contained Pure-Go Synthetic WebP Encoders for Round-Trip Testing
// ============================================================================

func testWebPChunk(fourCC string, payload []byte) []byte {
	out := make([]byte, 0, 8+len(payload)+1)
	out = append(out, fourCC...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(payload)))
	out = append(out, payload...)
	if len(payload)&1 != 0 {
		out = append(out, 0)
	}
	return out
}

func testWebPContainer(chunks ...[]byte) []byte {
	body := bytes.Join(chunks, nil)
	out := make([]byte, 0, 12+len(body))
	out = append(out, "RIFF"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(4+len(body)))
	out = append(out, "WEBP"...)
	return append(out, body...)
}

func testWebPVP8XChunk(flags byte, w, h int) []byte {
	var p [10]byte
	p[0] = flags
	wm1 := uint32(w - 1)
	hm1 := uint32(h - 1)
	p[4], p[5], p[6] = byte(wm1), byte(wm1>>8), byte(wm1>>16)
	p[7], p[8], p[9] = byte(hm1), byte(hm1>>8), byte(hm1>>16)
	return testWebPChunk("VP8X", p[:])
}

// --- Synthetic VP8L Bitstream & Canonical Huffman Encoder ---

type testVP8LBitWriter struct {
	buf   []byte
	bits  uint64
	nbits int
}

func (w *testVP8LBitWriter) writeBits(v uint32, n int) {
	if n == 0 {
		return
	}
	w.bits |= (uint64(v) & ((uint64(1) << uint(n)) - 1)) << uint(w.nbits)
	w.nbits += n
	for w.nbits >= 8 {
		w.buf = append(w.buf, byte(w.bits))
		w.bits >>= 8
		w.nbits -= 8
	}
}

func (w *testVP8LBitWriter) finish() []byte {
	if w.nbits > 0 {
		w.buf = append(w.buf, byte(w.bits))
		w.bits = 0
		w.nbits = 0
	}
	return w.buf
}

type testVP8LHuffCode struct {
	isSingle  bool
	singleSym int
	codes     []uint16 // bit-reversed LSB codes
	lens      []int
}

// testBuildVP8LCodeLens computes length-limited canonical Huffman lengths (<= maxBits)
// from symbol frequencies via a simple Huffman tree + Kraft redistribution if needed.
func testBuildVP8LCodeLens(freqs []int, maxBits int) []int {
	n := len(freqs)
	lens := make([]int, n)
	type node struct {
		freq  int
		sym   int
		left  *node
		right *node
	}
	var nodes []*node
	for s, f := range freqs {
		if f > 0 {
			nodes = append(nodes, &node{freq: f, sym: s})
		}
	}
	if len(nodes) == 0 {
		lens[0] = 1
		return lens
	}
	if len(nodes) == 1 {
		lens[nodes[0].sym] = 1
		return lens
	}
	for len(nodes) > 1 {
		sort.Slice(nodes, func(i, j int) bool {
			if nodes[i].freq != nodes[j].freq {
				return nodes[i].freq < nodes[j].freq
			}
			return nodes[i].sym < nodes[j].sym
		})
		a, b := nodes[0], nodes[1]
		nodes = append(nodes[2:], &node{freq: a.freq + b.freq, sym: min(a.sym, b.sym), left: a, right: b})
	}
	var walk func(nd *node, d int)
	walk = func(nd *node, d int) {
		if nd.left == nil && nd.right == nil {
			lens[nd.sym] = d
			return
		}
		walk(nd.left, d+1)
		walk(nd.right, d+1)
	}
	walk(nodes[0], 0)

	// Clamp lengths > maxBits and rebalance Kraft sum to exact 1<<maxBits if needed.
	over := false
	for i, l := range lens {
		if l > maxBits {
			lens[i] = maxBits
			over = true
		}
	}
	if over {
		target := 1 << uint(maxBits)
		kraft := func() int {
			s := 0
			for _, l := range lens {
				if l > 0 {
					s += 1 << uint(maxBits-l)
				}
			}
			return s
		}
		for kraft() > target {
			// Lengthen the deepest symbol with len < maxBits.
			best := -1
			for i, l := range lens {
				if l > 0 && l < maxBits && (best == -1 || l > lens[best]) {
					best = i
				}
			}
			lens[best]++
		}
		for kraft() < target {
			rem := target - kraft()
			best := -1
			for i, l := range lens {
				if l > 1 && (1<<uint(maxBits-l)) <= rem && (best == -1 || l < lens[best]) {
					best = i
				}
			}
			lens[best]--
		}
	}
	return lens
}

func testCanonicalCodes(lens []int) ([]uint16, int) {
	var blCount [16]int
	maxLen := 0
	for _, l := range lens {
		if l > 0 {
			blCount[l]++
			if l > maxLen {
				maxLen = l
			}
		}
	}
	var nextCode [16]uint16
	code := uint16(0)
	for l := 1; l <= maxLen; l++ {
		code = (code + uint16(blCount[l-1])) << 1
		nextCode[l] = code
	}
	revCodes := make([]uint16, len(lens))
	for s, l := range lens {
		if l > 0 {
			c := nextCode[l]
			nextCode[l]++
			revCodes[s] = bits.Reverse16(c) >> uint(16-l)
		}
	}
	return revCodes, maxLen
}

// testWriteVP8LPrefixCode writes a prefix code (simple when <=2 symbols <256,
// or full normal code with code-length Huffman + RLE 16/17/18) and returns its
// encoding table.
func testWriteVP8LPrefixCode(w *testVP8LBitWriter, freqs []int, forceNormal bool) testVP8LHuffCode {
	var active []int
	for s, f := range freqs {
		if f > 0 {
			active = append(active, s)
		}
	}
	if len(active) == 0 {
		active = []int{0}
	}
	// Use simple code when eligible and not forced normal.
	if !forceNormal && len(active) <= 2 && active[0] < 256 && (len(active) == 1 || active[1] < 256) {
		w.writeBits(1, 1) // simple_code = 1
		if len(active) == 1 {
			w.writeBits(0, 1) // 1 symbol
			if active[0] <= 1 {
				w.writeBits(0, 1)
				w.writeBits(uint32(active[0]), 1)
			} else {
				w.writeBits(1, 1)
				w.writeBits(uint32(active[0]), 8)
			}
			return testVP8LHuffCode{isSingle: true, singleSym: active[0]}
		}
		w.writeBits(1, 1) // 2 symbols
		if active[0] <= 1 {
			w.writeBits(0, 1)
			w.writeBits(uint32(active[0]), 1)
		} else {
			w.writeBits(1, 1)
			w.writeBits(uint32(active[0]), 8)
		}
		w.writeBits(uint32(active[1]), 8)
		codes := make([]uint16, len(freqs))
		lens := make([]int, len(freqs))
		codes[active[0]], lens[active[0]] = 0, 1
		codes[active[1]], lens[active[1]] = 1, 1
		return testVP8LHuffCode{codes: codes, lens: lens}
	}

	// Normal prefix code.
	lens := testBuildVP8LCodeLens(freqs, 15)
	if len(active) == 1 {
		// Normal single-symbol code (length 1 -> consumes 0 bits).
		w.writeBits(0, 1) // normal
		// Code-length symbols needed: 0, 1, 17, 18 -> encode RLE tokens for lens.
	} else {
		w.writeBits(0, 1) // normal
	}

	// Trim trailing zeros to exercise max_symbol or encode full RLE with 16/17/18.
	type rleTok struct {
		sym   int
		extra uint32
		nbits int
	}
	var toks []rleTok
	for i := 0; i < len(lens); {
		if lens[i] == 0 {
			j := i
			for j < len(lens) && lens[j] == 0 {
				j++
			}
			run := j - i
			for run > 0 {
				switch {
				case run >= 11:
					n := min(run, 138)
					toks = append(toks, rleTok{18, uint32(n - 11), 7})
					run -= n
				case run >= 3:
					n := min(run, 10)
					toks = append(toks, rleTok{17, uint32(n - 3), 3})
					run -= n
				default:
					toks = append(toks, rleTok{0, 0, 0})
					run--
				}
			}
			i = j
		} else {
			val := lens[i]
			toks = append(toks, rleTok{val, 0, 0})
			i++
			j := i
			for j < len(lens) && lens[j] == val {
				j++
			}
			run := j - i
			for run >= 3 {
				n := min(run, 6)
				toks = append(toks, rleTok{16, uint32(n - 3), 2})
				run -= n
			}
			for run > 0 {
				toks = append(toks, rleTok{val, 0, 0})
				run--
			}
			i = j
		}
	}

	clFreqs := make([]int, 19)
	for _, tk := range toks {
		clFreqs[tk.sym]++
	}
	clLens := testBuildVP8LCodeLens(clFreqs, 7)
	clCodes, _ := testCanonicalCodes(clLens)
	clActive := 0
	for _, f := range clFreqs {
		if f > 0 {
			clActive++
		}
	}

	// Write num_code_lengths = 19 (15 + 4) so all 19 order slots are emitted.
	w.writeBits(15, 4)
	for i := 0; i < 19; i++ {
		w.writeBits(uint32(clLens[vp8lCodeLengthCodeOrder[i]]), 3)
	}
	w.writeBits(0, 1) // use_max_symbol = 0
	for _, tk := range toks {
		if clActive > 1 {
			w.writeBits(uint32(clCodes[tk.sym]), clLens[tk.sym])
		}
		if tk.nbits > 0 {
			w.writeBits(tk.extra, tk.nbits)
		}
	}

	if len(active) == 1 {
		return testVP8LHuffCode{isSingle: true, singleSym: active[0]}
	}
	codes, _ := testCanonicalCodes(lens)
	return testVP8LHuffCode{codes: codes, lens: lens}
}

func (c *testVP8LHuffCode) writeSym(w *testVP8LBitWriter, sym int) {
	if c.isSingle {
		return
	}
	w.writeBits(uint32(c.codes[sym]), c.lens[sym])
}

func testWriteVP8LLiteralImageData(w *testVP8LBitWriter, pixels []uint32, isMain, forceNormal bool) {
	w.writeBits(0, 1) // use_color_cache = 0
	if isMain {
		w.writeBits(0, 1) // use_meta_prefix = 0
	}
	var fg, fr, fb, fa [256]int
	fGreenFull := make([]int, 256+24)
	for _, px := range pixels {
		g := (px >> 8) & 0xFF
		r := (px >> 16) & 0xFF
		b := px & 0xFF
		a := (px >> 24) & 0xFF
		fg[g]++
		fGreenFull[g]++
		fr[r]++
		fb[b]++
		fa[a]++
	}
	_ = fg
	fDist := make([]int, 40)
	fDist[0] = 1

	tG := testWriteVP8LPrefixCode(w, fGreenFull, forceNormal)
	tR := testWriteVP8LPrefixCode(w, fr[:], forceNormal)
	tB := testWriteVP8LPrefixCode(w, fb[:], forceNormal)
	tA := testWriteVP8LPrefixCode(w, fa[:], forceNormal)
	_ = testWriteVP8LPrefixCode(w, fDist, false)

	for _, px := range pixels {
		tG.writeSym(w, int((px>>8)&0xFF))
		tR.writeSym(w, int((px>>16)&0xFF))
		tB.writeSym(w, int(px&0xFF))
		tA.writeSym(w, int((px>>24)&0xFF))
	}
}

func testVP8LHeader(width, height int, alphaUsed bool) []byte {
	hdr := uint32(width-1) | (uint32(height-1) << 14)
	if alphaUsed {
		hdr |= 1 << 28
	}
	out := make([]byte, 5)
	out[0] = vp8lSignature
	binary.LittleEndian.PutUint32(out[1:5], hdr)
	return out
}

func testNRGBAToARGB(img *image.NRGBA) []uint32 {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	out := make([]uint32, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := img.NRGBAAt(x, y)
			out[y*w+x] = (uint32(c.A) << 24) | (uint32(c.R) << 16) | (uint32(c.G) << 8) | uint32(c.B)
		}
	}
	return out
}

func testAssertImageEqual(t *testing.T, got, want *image.NRGBA) {
	t.Helper()
	if got.Bounds() != want.Bounds() {
		t.Fatalf("bounds mismatch: got %v, want %v", got.Bounds(), want.Bounds())
	}
	for y := 0; y < want.Bounds().Dy(); y++ {
		for x := 0; x < want.Bounds().Dx(); x++ {
			gc := got.NRGBAAt(x, y)
			wc := want.NRGBAAt(x, y)
			if gc != wc {
				t.Fatalf("pixel (%d,%d) = %v, want %v", x, y, gc, wc)
			}
		}
	}
}

func testMakeRichImage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*17 + y*7 + 31) & 0xFF),
				G: uint8((x*5 + y*23 + (x^y)*3) & 0xFF),
				B: uint8((x*11 + y*13 + 97) & 0xFF),
				A: uint8(200 + ((x + y*3) % 56)),
			})
		}
	}
	return img
}

func testSubPixels(a, b uint32) uint32 {
	al := ((a >> 24) - (b >> 24)) & 0xFF
	re := ((a >> 16) - (b >> 16)) & 0xFF
	gr := ((a >> 8) - (b >> 8)) & 0xFF
	bl := (a - b) & 0xFF
	return (al << 24) | (re << 16) | (gr << 8) | bl
}

func TestWebPDetect(t *testing.T) {
	if !isWebPBytes([]byte("RIFF\x20\x00\x00\x00WEBP")) {
		t.Error("isWebPBytes rejected valid header")
	}
	for _, bad := range [][]byte{
		nil,
		[]byte("RIFF\x20\x00\x00\x00WAVE"),
		[]byte("RIFX\x20\x00\x00\x00WEBP"),
		[]byte("RIFF\x04\x00\x00\x00WEB"),
		[]byte("\x89PNG\r\n\x1a\n"),
	} {
		if isWebPBytes(bad) {
			t.Errorf("isWebPBytes falsely matched %q", bad)
		}
	}
}

func TestWebPVP8LRawLiterals(t *testing.T) {
	// Test both simple-code friendly (2 colors) and rich normal-Huffman (including >8-bit codes).
	for _, tc := range []struct {
		name        string
		img         *image.NRGBA
		forceNormal bool
	}{
		{"rich_normal_huffman", testMakeRichImage(37, 29), true},
		{"two_color_simple", func() *image.NRGBA {
			im := image.NewNRGBA(image.Rect(0, 0, 19, 13))
			for y := 0; y < 13; y++ {
				for x := 0; x < 19; x++ {
					if (x+y)&1 == 0 {
						im.SetNRGBA(x, y, color.NRGBA{10, 20, 30, 255})
					} else {
						im.SetNRGBA(x, y, color.NRGBA{200, 150, 100, 128})
					}
				}
			}
			return im
		}(), false},
		{"single_color_simple", func() *image.NRGBA {
			im := image.NewNRGBA(image.Rect(0, 0, 7, 5))
			for y := 0; y < 5; y++ {
				for x := 0; x < 7; x++ {
					im.SetNRGBA(x, y, color.NRGBA{42, 99, 188, 211})
				}
			}
			return im
		}(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bw testVP8LBitWriter
			bw.writeBits(0, 1) // no transforms
			testWriteVP8LLiteralImageData(&bw, testNRGBAToARGB(tc.img), true, tc.forceNormal)
			vp8l := append(testVP8LHeader(tc.img.Bounds().Dx(), tc.img.Bounds().Dy(), true), bw.finish()...)
			webp := testWebPContainer(testWebPChunk("VP8L", vp8l))

			got, err := decodeWebP(webp)
			if err != nil {
				t.Fatalf("decodeWebP: %v", err)
			}
			testAssertImageEqual(t, got, tc.img)
		})
	}
}

func TestWebPVP8LSubtractGreen(t *testing.T) {
	want := testMakeRichImage(23, 19)
	argb := testNRGBAToARGB(want)
	// Forward SubtractGreen: r' = (r - g) & 0xFF, b' = (b - g) & 0xFF.
	tx := make([]uint32, len(argb))
	for i, p := range argb {
		g := (p >> 8) & 0xFF
		r := ((p >> 16) - g) & 0xFF
		b := (p - g) & 0xFF
		tx[i] = (p & 0xFF00FF00) | (r << 16) | b
	}

	var bw testVP8LBitWriter
	bw.writeBits(1, 1) // has transform
	bw.writeBits(vp8lTransformSubtractGreen, 2)
	bw.writeBits(0, 1) // end transforms
	testWriteVP8LLiteralImageData(&bw, tx, true, false)

	vp8l := append(testVP8LHeader(23, 19, true), bw.finish()...)
	got, err := decodeWebP(testWebPContainer(testWebPChunk("VP8L", vp8l)))
	if err != nil {
		t.Fatalf("decodeWebP SubtractGreen: %v", err)
	}
	testAssertImageEqual(t, got, want)
}

func TestWebPVP8LColorIndexing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		palSize   int
		widthBits int
		w, h      int
	}{
		{"pal2_1bit", 2, 3, 19, 9},
		{"pal4_2bit", 4, 2, 15, 7},
		{"pal16_4bit", 16, 1, 17, 11},
		{"pal32_8bit", 32, 0, 21, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pal := make([]uint32, tc.palSize)
			for i := range pal {
				a := uint32(180 + (i*7)%76)
				r := uint32((i*53 + 11) & 0xFF)
				g := uint32((i*97 + 29) & 0xFF)
				b := uint32((i*131 + 43) & 0xFF)
				pal[i] = (a << 24) | (r << 16) | (g << 8) | b
			}
			// Delta-encode palette.
			palDelta := make([]uint32, tc.palSize)
			palDelta[0] = pal[0]
			for i := 1; i < tc.palSize; i++ {
				palDelta[i] = testSubPixels(pal[i], pal[i-1])
			}

			want := image.NewNRGBA(image.Rect(0, 0, tc.w, tc.h))
			packedW := vp8lSubSampleSize(tc.w, tc.widthBits)
			packed := make([]uint32, packedW*tc.h)
			bitsPerPix := 8 >> uint(tc.widthBits)
			bundleMask := (1 << uint(tc.widthBits)) - 1

			for y := 0; y < tc.h; y++ {
				for x := 0; x < tc.w; x++ {
					idx := (x*3 + y*5 + (x ^ y)) % tc.palSize
					px := pal[idx]
					want.SetNRGBA(x, y, color.NRGBA{
						R: uint8(px >> 16), G: uint8(px >> 8), B: uint8(px), A: uint8(px >> 24),
					})
					shift := uint((x & bundleMask) * bitsPerPix)
					pIdx := y*packedW + (x >> uint(tc.widthBits))
					g := ((packed[pIdx] >> 8) & 0xFF) | (uint32(idx) << shift)
					packed[pIdx] = 0xFF000000 | (g << 8)
				}
			}

			var bw testVP8LBitWriter
			bw.writeBits(1, 1) // has transform
			bw.writeBits(vp8lTransformColorIndexing, 2)
			bw.writeBits(uint32(tc.palSize-1), 8)
			testWriteVP8LLiteralImageData(&bw, palDelta, false, false)
			bw.writeBits(0, 1) // end transforms
			testWriteVP8LLiteralImageData(&bw, packed, true, false)

			vp8l := append(testVP8LHeader(tc.w, tc.h, true), bw.finish()...)
			got, err := decodeWebP(testWebPContainer(testWebPChunk("VP8L", vp8l)))
			if err != nil {
				t.Fatalf("decodeWebP %s: %v", tc.name, err)
			}
			testAssertImageEqual(t, got, want)
		})
	}
}

func TestWebPVP8LPredictorModes(t *testing.T) {
	// Exercise ALL 14 predictor modes (0..13) in a 28x12 image with 4x4 blocks (7x3 = 21 blocks),
	// including the rightmost column (x == w-1) TR wraparound edge case.
	const w, h = 28, 12
	const sizeBits = 2 // 4x4 blocks
	bwBlocks := vp8lSubSampleSize(w, sizeBits)
	bhBlocks := vp8lSubSampleSize(h, sizeBits)

	want := testMakeRichImage(w, h)
	argb := testNRGBAToARGB(want)

	predData := make([]uint32, bwBlocks*bhBlocks)
	for i := range predData {
		mode := uint32(i % 14)
		predData[i] = 0xFF000000 | (mode << 8)
	}

	// Forward predictor residual encoding matching RFC 9649 §3.1 exactly.
	resid := make([]uint32, w*h)
	resid[0] = testSubPixels(argb[0], 0xFF000000)
	for x := 1; x < w; x++ {
		resid[x] = testSubPixels(argb[x], argb[x-1])
	}
	for y := 1; y < h; y++ {
		row := y * w
		resid[row] = testSubPixels(argb[row], argb[row-w])
		bRow := (y >> sizeBits) * bwBlocks
		for x := 1; x < w; x++ {
			mode := (predData[bRow+(x>>sizeBits)] >> 8) & 0xFF
			idx := row + x
			l, tp, tl, trPx := argb[idx-1], argb[idx-w], argb[idx-w-1], argb[idx-w+1]
			var pred uint32
			switch mode {
			case 0:
				pred = 0xFF000000
			case 1:
				pred = l
			case 2:
				pred = tp
			case 3:
				pred = trPx
			case 4:
				pred = tl
			case 5:
				pred = vp8lAvg2(vp8lAvg2(l, trPx), tp)
			case 6:
				pred = vp8lAvg2(l, tl)
			case 7:
				pred = vp8lAvg2(l, tp)
			case 8:
				pred = vp8lAvg2(tl, tp)
			case 9:
				pred = vp8lAvg2(tp, trPx)
			case 10:
				pred = vp8lAvg2(vp8lAvg2(l, tl), vp8lAvg2(tp, trPx))
			case 11:
				pred = vp8lSelect(l, tp, tl)
			case 12:
				pred = vp8lClampAddSubtractFull(l, tp, tl)
			case 13:
				pred = vp8lClampAddSubtractHalf(vp8lAvg2(l, tp), tl)
			}
			resid[idx] = testSubPixels(argb[idx], pred)
		}
	}

	var bw testVP8LBitWriter
	bw.writeBits(1, 1) // has transform
	bw.writeBits(vp8lTransformPredictor, 2)
	bw.writeBits(sizeBits-2, 3)
	testWriteVP8LLiteralImageData(&bw, predData, false, false)
	bw.writeBits(0, 1) // end transforms
	testWriteVP8LLiteralImageData(&bw, resid, true, false)

	vp8l := append(testVP8LHeader(w, h, true), bw.finish()...)
	got, err := decodeWebP(testWebPContainer(testWebPChunk("VP8L", vp8l)))
	if err != nil {
		t.Fatalf("decodeWebP PredictorModes: %v", err)
	}
	testAssertImageEqual(t, got, want)
}

func TestWebPVP8LColorTransform(t *testing.T) {
	// Combine SubtractGreen + ColorTransform (with positive & negative int8 multipliers).
	const w, h = 16, 12
	const sizeBits = 3 // 8x8 blocks -> 2x2 color-transform image
	bwBlocks := vp8lSubSampleSize(w, sizeBits)
	bhBlocks := vp8lSubSampleSize(h, sizeBits)

	want := testMakeRichImage(w, h)
	argb := testNRGBAToARGB(want)

	packCTE := func(r2b, g2b, g2r int8) uint32 {
		return 0xFF000000 | (uint32(uint8(r2b)) << 16) | (uint32(uint8(g2b)) << 8) | uint32(uint8(g2r))
	}
	ctData := []uint32{
		packCTE(19, -25, 41),
		packCTE(-47, 33, -18),
		packCTE(60, 12, -64),
		packCTE(-10, -55, 28),
	}
	if len(ctData) != bwBlocks*bhBlocks {
		t.Fatalf("ctData length mismatch")
	}

	// Forward pipeline: first ColorTransform, then SubtractGreen (decoder applies reverse: SubtractGreen then ColorTransform).
	step1 := make([]uint32, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			p := argb[y*w+x]
			cte := ctData[(y>>sizeBits)*bwBlocks+(x>>sizeBits)]
			g2r := int8(cte & 0xFF)
			g2b := int8((cte >> 8) & 0xFF)
			r2b := int8((cte >> 16) & 0xFF)
			r := (p >> 16) & 0xFF
			g := (p >> 8) & 0xFF
			b := p & 0xFF
			nr := (r - uint32(vp8lColorTransformDelta(g2r, int8(g)))) & 0xFF
			nb := (b - uint32(vp8lColorTransformDelta(g2b, int8(g))) - uint32(vp8lColorTransformDelta(r2b, int8(r)))) & 0xFF
			step1[y*w+x] = (p & 0xFF00FF00) | (nr << 16) | nb
		}
	}
	step2 := make([]uint32, w*h)
	for i, p := range step1 {
		g := (p >> 8) & 0xFF
		r := ((p >> 16) - g) & 0xFF
		b := (p - g) & 0xFF
		step2[i] = (p & 0xFF00FF00) | (r << 16) | b
	}

	var bw testVP8LBitWriter
	// Write ColorTransform first, SubtractGreen second.
	bw.writeBits(1, 1)
	bw.writeBits(vp8lTransformColor, 2)
	bw.writeBits(sizeBits-2, 3)
	testWriteVP8LLiteralImageData(&bw, ctData, false, false)
	bw.writeBits(1, 1)
	bw.writeBits(vp8lTransformSubtractGreen, 2)
	bw.writeBits(0, 1) // end transforms
	testWriteVP8LLiteralImageData(&bw, step2, true, false)

	vp8l := append(testVP8LHeader(w, h, true), bw.finish()...)
	got, err := decodeWebP(testWebPContainer(testWebPChunk("VP8L", vp8l)))
	if err != nil {
		t.Fatalf("decodeWebP ColorTransform: %v", err)
	}
	testAssertImageEqual(t, got, want)
}

func TestWebPVP8LLZ77AndColorCache(t *testing.T) {
	// Construct a 16x4 (64-pixel) image exercising:
	// - Meta-prefix entropy image with 2 prefix code groups (left half group 0, right half group 1)
	// - Color cache (colorCacheBits = 4 -> 16 entries, hash 0x1e35a7bd)
	// - LZ77 2D spatial distance codes (left (1,0) -> code 2, above (0,1) -> code 1, top-right (-1,1) -> code 4)
	// - Overlapping RLE copy (length 6 at distance 2)
	// - Extra-bit length (length 7 -> prefix 5 + extra 0) & raw linear distance > 120 (dist 10 -> code 130)
	const w, h = 16, 4
	const cacheBits = 4
	const cacheSize = 1 << cacheBits
	const cacheShift = 32 - cacheBits

	pxA := uint32(0xFF_E0_20_40)
	pxB := uint32(0xCC_10_A0_F0)
	pxC := uint32(0xFF_33_77_BB)

	hashOf := func(px uint32) int {
		return int((px * vp8lColorCacheHash) >> cacheShift)
	}
	// Ensure pxA and pxB hash to distinct cache slots.
	if hashOf(pxA) == hashOf(pxB) {
		t.Fatalf("test setup error: colliding hashes")
	}

	// Build expected 64 pixels step by step using a sequence of ops.
	type op struct {
		kind    int // 0=literal, 1=cache, 2=lz77
		px      uint32
		lenCode int
		lenExt  uint32
		lenBits int
		dstCode int
		dstExt  uint32
		dstBits int
	}
	var ops []op
	var wantARGB []uint32

	emitLit := func(px uint32) {
		ops = append(ops, op{kind: 0, px: px})
		wantARGB = append(wantARGB, px)
	}
	emitCache := func(px uint32) {
		ops = append(ops, op{kind: 1, px: px})
		wantARGB = append(wantARGB, px)
	}
	emitLZ := func(length, distCode int) {
		encodePrefix := func(val int) (int, uint32, int) {
			if val <= 4 {
				return val - 1, 0, 0
			}
			v := val - 1
			hb := bits.Len(uint(v)) - 1
			extraBits := hb - 1
			secondBit := (v >> uint(extraBits)) & 1
			prefix := 2 + 2*extraBits + secondBit
			offset := (2 + secondBit) << uint(extraBits)
			return prefix, uint32(v - offset), extraBits
		}
		lc, le, lb := encodePrefix(length)
		dc, de, db := encodePrefix(distCode)
		ops = append(ops, op{kind: 2, lenCode: lc, lenExt: le, lenBits: lb, dstCode: dc, dstExt: de, dstBits: db})
		var dist int
		if distCode > 120 {
			dist = distCode - 120
		} else {
			dm := vp8lDistanceMap[distCode-1]
			dist = int(dm[0]) + int(dm[1])*w
			if dist < 1 {
				dist = 1
			}
		}
		for i := 0; i < length; i++ {
			wantARGB = append(wantARGB, wantARGB[len(wantARGB)-dist])
		}
	}

	// Row 0 (16 pixels):
	emitLit(pxA)   // 0
	emitLit(pxB)   // 1
	emitLZ(6, 6)   // 2..7: 2D code 6 = (2,0) -> dist=2, overlapping RLE copy of [A,B,A,B,A,B]!
	emitCache(pxA) // 8 (now in group 1!)
	emitLit(pxC)   // 9
	emitCache(pxB) // 10
	emitLZ(5, 2)   // 11..15: 2D code 2 = (1,0) -> dist=1, length=5 (extra-bit length!)
	// Row 1 (16 pixels): copy directly from row above using 2D code 1 = (0,1) -> dist=w=16!
	emitLZ(8, 1) // 16..23 (group 0)
	emitLZ(8, 1) // 24..31 (group 1)
	// Row 2 (16 pixels): top-right 2D code 4 = (-1,1) -> dist=w-1=15, then raw linear dist=10 (code 130)!
	emitLZ(8, 4)   // 32..39 (group 0)
	emitLZ(8, 130) // 40..47 (group 1, raw linear distance 10!)
	// Row 3 (16 pixels): mix of cache + LZ77 across both groups.
	emitCache(pxC) // 48
	emitLZ(7, 2)   // 49..55 (group 0, length 7 -> prefix 5 + extra 0)
	emitLZ(8, 1)   // 56..63 (group 1)

	if len(wantARGB) != w*h {
		t.Fatalf("op count produced %d pixels, want %d", len(wantARGB), w*h)
	}

	// Build two prefix code groups: group 0 for x in 0..7, group 1 for x in 8..15 (prefixBits = 3 -> 8x8 blocks -> 2x1 entropy image).
	// Partition ops by which group each op starts in (every op stays inside its half-row in our schedule).
	var grpFreqs [2][5][]int
	for g := 0; g < 2; g++ {
		grpFreqs[g][0] = make([]int, 256+24+cacheSize)
		grpFreqs[g][1] = make([]int, 256)
		grpFreqs[g][2] = make([]int, 256)
		grpFreqs[g][3] = make([]int, 256)
		grpFreqs[g][4] = make([]int, 40)
	}

	pos := 0
	opGroup := make([]int, len(ops))
	for i, o := range ops {
		g := (pos % w) >> 3
		opGroup[i] = g
		switch o.kind {
		case 0:
			grpFreqs[g][0][(o.px>>8)&0xFF]++
			grpFreqs[g][1][(o.px>>16)&0xFF]++
			grpFreqs[g][2][o.px&0xFF]++
			grpFreqs[g][3][(o.px>>24)&0xFF]++
			pos++
		case 1:
			grpFreqs[g][0][256+24+hashOf(o.px)]++
			pos++
		case 2:
			grpFreqs[g][0][256+o.lenCode]++
			grpFreqs[g][4][o.dstCode]++
			// Advance pos by decoded length.
			l := o.lenCode + 1
			if o.lenCode >= 4 {
				eb := (o.lenCode - 2) >> 1
				l = ((2 + (o.lenCode & 1)) << uint(eb)) + int(o.lenExt) + 1
			}
			pos += l
		}
	}

	var bw testVP8LBitWriter
	bw.writeBits(0, 1)         // no transforms
	bw.writeBits(1, 1)         // use_color_cache = 1
	bw.writeBits(cacheBits, 4) // color_cache_bits = 4
	bw.writeBits(1, 1)         // use_meta_prefix = 1
	bw.writeBits(3-2, 3)       // prefix_bits = 3 (8x8 blocks -> 2x1 entropy image)
	// Entropy image: pixel 0 has group 0 (green=0), pixel 1 has group 1 (green=1).
	metaPix := []uint32{0xFF000000, 0xFF000100}
	testWriteVP8LLiteralImageData(&bw, metaPix, false, false)

	var grpTrees [2][5]testVP8LHuffCode
	for g := 0; g < 2; g++ {
		for tr := 0; tr < 5; tr++ {
			grpTrees[g][tr] = testWriteVP8LPrefixCode(&bw, grpFreqs[g][tr], false)
		}
	}

	for i, o := range ops {
		g := opGroup[i]
		switch o.kind {
		case 0:
			grpTrees[g][0].writeSym(&bw, int((o.px>>8)&0xFF))
			grpTrees[g][1].writeSym(&bw, int((o.px>>16)&0xFF))
			grpTrees[g][2].writeSym(&bw, int(o.px&0xFF))
			grpTrees[g][3].writeSym(&bw, int((o.px>>24)&0xFF))
		case 1:
			grpTrees[g][0].writeSym(&bw, 256+24+hashOf(o.px))
		case 2:
			grpTrees[g][0].writeSym(&bw, 256+o.lenCode)
			if o.lenBits > 0 {
				bw.writeBits(o.lenExt, o.lenBits)
			}
			grpTrees[g][4].writeSym(&bw, o.dstCode)
			if o.dstBits > 0 {
				bw.writeBits(o.dstExt, o.dstBits)
			}
		}
	}

	vp8l := append(testVP8LHeader(w, h, true), bw.finish()...)
	got, err := decodeWebP(testWebPContainer(testWebPChunk("VP8L", vp8l)))
	if err != nil {
		t.Fatalf("decodeWebP LZ77+ColorCache+MetaPrefix: %v", err)
	}
	want := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i, px := range wantARGB {
		want.SetNRGBA(i%w, i/w, color.NRGBA{
			R: uint8(px >> 16), G: uint8(px >> 8), B: uint8(px), A: uint8(px >> 24),
		})
	}
	testAssertImageEqual(t, got, want)
}

func TestWebPVP8LInVP8X(t *testing.T) {
	want := testMakeRichImage(15, 11)
	var bw testVP8LBitWriter
	bw.writeBits(0, 1)
	testWriteVP8LLiteralImageData(&bw, testNRGBAToARGB(want), true, false)
	vp8l := append(testVP8LHeader(15, 11, true), bw.finish()...)

	// Include odd-sized ICCP & EXIF metadata chunks before VP8L to verify RIFF padding & chunk skipping.
	webp := testWebPContainer(
		testWebPVP8XChunk(0x20|0x10|0x08, 15, 11),
		testWebPChunk("ICCP", []byte{1, 2, 3, 4, 5}), // odd size 5 -> padded to 6
		testWebPChunk("EXIF", []byte("Exif\x00\x00dummy")),
		testWebPChunk("VP8L", vp8l),
	)
	got, err := decodeWebP(webp)
	if err != nil {
		t.Fatalf("decodeWebP VP8X+VP8L: %v", err)
	}
	testAssertImageEqual(t, got, want)
}

// ============================================================================
// Self-Contained Pure-Go Synthetic VP8 Keyframe Encoder & Round-Trip Tests
// ============================================================================

// testVP8BoolEncoder implements the RFC 6386 §7.2 boolean arithmetic range encoder.
type testVP8BoolEncoder struct {
	out    []byte
	bottom uint32
	rng    uint32
	count  int
}

func newTestVP8BoolEncoder() *testVP8BoolEncoder {
	return &testVP8BoolEncoder{rng: 255, count: -24}
}

func (e *testVP8BoolEncoder) writeBool(bit uint32, prob uint8) {
	split := 1 + (((e.rng - 1) * uint32(prob)) >> 8)
	if bit != 0 {
		e.bottom += split
		e.rng -= split
	} else {
		e.rng = split
	}
	for e.rng < 128 {
		e.rng <<= 1
		if e.bottom&(1<<31) != 0 {
			for i := len(e.out) - 1; i >= 0; i-- {
				e.out[i]++
				if e.out[i] != 0 {
					break
				}
			}
		}
		e.bottom <<= 1
		e.count++
		if e.count == 0 {
			e.out = append(e.out, byte(e.bottom>>24))
			e.bottom &= (1 << 24) - 1
			e.count = -8
		}
	}
}

func (e *testVP8BoolEncoder) writeBit(bit uint32) {
	e.writeBool(bit, 128)
}

func (e *testVP8BoolEncoder) writeUint(v uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		e.writeBool((v>>uint(i))&1, 128)
	}
}

func (e *testVP8BoolEncoder) writeInt(v int, n int) {
	if v < 0 {
		e.writeUint(uint32(-v), n)
		e.writeBool(1, 128)
	} else {
		e.writeUint(uint32(v), n)
		e.writeBool(0, 128)
	}
}

func (e *testVP8BoolEncoder) writeTree(tree []int8, probs []uint8, sym int) {
	// DFS to find path from root (0) to leaf (-sym).
	type step struct {
		node int8
		bit  uint32
	}
	var path []step
	var dfs func(node int8) bool
	dfs = func(node int8) bool {
		for b := uint32(0); b < 2; b++ {
			next := tree[int(node)+int(b)]
			if next <= 0 {
				if int(-next) == sym {
					path = append(path, step{node, b})
					return true
				}
			} else if dfs(next) {
				path = append(path, step{node, b})
				return true
			}
		}
		return false
	}
	if !dfs(0) {
		panic("symbol not in tree")
	}
	for i := len(path) - 1; i >= 0; i-- {
		e.writeBool(path[i].bit, probs[path[i].node>>1])
	}
}

func (e *testVP8BoolEncoder) finish() []byte {
	for i := 0; i < 32; i++ {
		e.writeBool(0, 128)
	}
	return e.out
}

func TestWebPVP8BoolCodecRoundTrip(t *testing.T) {
	enc := newTestVP8BoolEncoder()
	type item struct {
		bit  uint32
		prob uint8
	}
	items := make([]item, 4000)
	state := uint32(0x12345678)
	for i := range items {
		state = state*1664525 + 1013904223
		prob := uint8(1 + (state>>16)%255)
		bit := (state >> 31) & 1
		items[i] = item{bit, prob}
		enc.writeBool(bit, prob)
	}
	enc.writeUint(0x5A, 7)
	enc.writeInt(-13, 4)
	enc.writeInt(9, 4)
	enc.writeTree(vp8KFYModeTree[:], vp8KFYModeProbs[:], vp8BPred)
	enc.writeTree(vp8BModeTree[:], vp8KFBModeProbs[3][7][:], vp8BHUPred)
	data := enc.finish()

	dec := newVP8BoolDecoder(data)
	for i, it := range items {
		if got := dec.readBool(it.prob); got != it.bit {
			t.Fatalf("bool %d (prob=%d): got %d, want %d", i, it.prob, got, it.bit)
		}
	}
	if got := dec.readUint(7); got != 0x5A {
		t.Fatalf("readUint(7) = 0x%x, want 0x5A", got)
	}
	if got := dec.readInt(4); got != -13 {
		t.Fatalf("readInt(4) = %d, want -13", got)
	}
	if got := dec.readInt(4); got != 9 {
		t.Fatalf("readInt(4) = %d, want 9", got)
	}
	if got := dec.readTree(vp8KFYModeTree[:], vp8KFYModeProbs[:]); got != vp8BPred {
		t.Fatalf("yMode tree = %d, want %d", got, vp8BPred)
	}
	if got := dec.readTree(vp8BModeTree[:], vp8KFBModeProbs[3][7][:]); got != vp8BHUPred {
		t.Fatalf("bMode tree = %d, want %d", got, vp8BHUPred)
	}
}

// testVP8EncodeBlockTokens encodes quantized coefficients (in raster 4x4 order)
// into a VP8 token partition bool encoder per RFC 6386 §13.2.
func testVP8EncodeBlockTokens(
	e *testVP8BoolEncoder,
	probs *[4][8][3][11]uint8,
	plane, firstCoeff, ctx int,
	qCoeffs [16]int,
) uint8 {
	lastNZ := -1
	for n := firstCoeff; n < 16; n++ {
		if qCoeffs[vp8Zigzag[n]] != 0 {
			lastNZ = n
		}
	}
	checkEOB := true
	if lastNZ < 0 {
		e.writeBool(0, probs[plane][vp8CoeffBands[firstCoeff]][ctx][0]) // EOB
		return 0
	}
	for n := firstCoeff; n <= lastNZ; n++ {
		p := &probs[plane][vp8CoeffBands[n]][ctx]
		v := qCoeffs[vp8Zigzag[n]]
		if checkEOB {
			e.writeBool(1, p[0]) // not EOB
		}
		if v == 0 {
			e.writeBool(0, p[1]) // ZERO
			ctx = 0
			checkEOB = false
			continue
		}
		e.writeBool(1, p[1]) // non-zero
		checkEOB = true
		sign := uint32(0)
		mag := v
		if mag < 0 {
			sign = 1
			mag = -mag
		}
		switch {
		case mag == 1:
			e.writeBool(0, p[2])
			ctx = 1
		case mag <= 4:
			e.writeBool(1, p[2])
			e.writeBool(0, p[3])
			switch mag {
			case 2:
				e.writeBool(0, p[4])
			case 3:
				e.writeBool(1, p[4])
				e.writeBool(0, p[5])
			case 4:
				e.writeBool(1, p[4])
				e.writeBool(1, p[5])
			}
			ctx = 2
		default:
			e.writeBool(1, p[2])
			e.writeBool(1, p[3])
			cat := 0
			for c := 5; c >= 0; c-- {
				if mag >= vp8CatBases[c] {
					cat = c
					break
				}
			}
			switch cat {
			case 0:
				e.writeBool(0, p[6])
				e.writeBool(0, p[7])
			case 1:
				e.writeBool(0, p[6])
				e.writeBool(1, p[7])
			case 2:
				e.writeBool(1, p[6])
				e.writeBool(0, p[8])
				e.writeBool(0, p[9])
			case 3:
				e.writeBool(1, p[6])
				e.writeBool(0, p[8])
				e.writeBool(1, p[9])
			case 4:
				e.writeBool(1, p[6])
				e.writeBool(1, p[8])
				e.writeBool(0, p[10])
			case 5:
				e.writeBool(1, p[6])
				e.writeBool(1, p[8])
				e.writeBool(1, p[10])
			}
			extra := mag - vp8CatBases[cat]
			cprobs := vp8CatProbs[cat]
			for bi := len(cprobs) - 1; bi >= 0; bi-- {
				e.writeBool(uint32((extra>>uint(bi))&1), cprobs[len(cprobs)-1-bi])
			}
			ctx = 2
		}
		e.writeBool(sign, 128)
	}
	if lastNZ < 15 {
		e.writeBool(0, probs[plane][vp8CoeffBands[lastNZ+1]][ctx][0]) // EOB
	}
	return 1
}

type testVP8MBSpec struct {
	segID  uint8
	skip   bool
	yMode  uint8
	uvMode uint8
	bModes [16]uint8
	y2Q    [16]int
	yQ     [16][16]int
	uQ     [4][16]int
	vQ     [4][16]int
}

type testVP8FrameSpec struct {
	width, height int
	segEnabled    bool
	segAbs        bool
	segQuant      [4]int
	segFilter     [4]int
	filterSimple  bool
	filterLevel   int
	sharpness     int
	log2NumParts  int
	yACQi         int
	mbNoSkip      bool
	updateProb    bool
	mbs           []testVP8MBSpec
}

// testEncodeVP8Keyframe encodes a complete valid RFC 6386 VP8 keyframe chunk
// payload from spec.
func testEncodeVP8Keyframe(spec testVP8FrameSpec) []byte {
	mbW := (spec.width + 15) / 16
	mbH := (spec.height + 15) / 16
	numParts := 1 << uint(spec.log2NumParts)

	p0 := newTestVP8BoolEncoder()
	p0.writeBit(0) // colorSpace = 0
	p0.writeBit(0) // clampingType = 0

	// Segmentation
	if spec.segEnabled {
		p0.writeBit(1)
		p0.writeBit(1) // updateMap
		p0.writeBit(1) // updateData
		if spec.segAbs {
			p0.writeBit(1)
		} else {
			p0.writeBit(0)
		}
		for i := 0; i < 4; i++ {
			p0.writeBit(1)
			p0.writeInt(spec.segQuant[i], 7)
		}
		for i := 0; i < 4; i++ {
			p0.writeBit(1)
			p0.writeInt(spec.segFilter[i], 6)
		}
		for i := 0; i < 3; i++ {
			p0.writeBit(1)
			p0.writeUint(128, 8)
		}
	} else {
		p0.writeBit(0)
	}

	// Loop filter
	if spec.filterSimple {
		p0.writeBit(1)
	} else {
		p0.writeBit(0)
	}
	p0.writeUint(uint32(spec.filterLevel), 6)
	p0.writeUint(uint32(spec.sharpness), 3)
	p0.writeBit(0) // lfDeltaEnabled = 0

	// Token partitions
	p0.writeUint(uint32(spec.log2NumParts), 2)

	// Quantization
	p0.writeUint(uint32(spec.yACQi), 7)
	for i := 0; i < 5; i++ {
		p0.writeBit(0) // no delta Q
	}

	// refresh_entropy_probs
	p0.writeBit(0)

	// Token probability updates
	coeffProbs := vp8DefaultCoeffProbs
	for i := 0; i < 4; i++ {
		for j := 0; j < 8; j++ {
			for k := 0; k < 3; k++ {
				for l := 0; l < 11; l++ {
					if spec.updateProb && i == 1 && j == 0 && k == 0 && l == 0 {
						p0.writeBool(1, vp8CoeffUpdateProbs[i][j][k][l])
						p0.writeUint(200, 8)
						coeffProbs[i][j][k][l] = 200
					} else {
						p0.writeBool(0, vp8CoeffUpdateProbs[i][j][k][l])
					}
				}
			}
		}
	}

	// mb_no_skip_coeff
	if spec.mbNoSkip {
		p0.writeBit(1)
		p0.writeUint(128, 8)
	} else {
		p0.writeBit(0)
	}

	// Macroblock prediction modes
	aboveBMode := make([]uint8, mbW*4)
	for mbY := 0; mbY < mbH; mbY++ {
		var leftBMode [4]uint8
		for mbX := 0; mbX < mbW; mbX++ {
			mb := &spec.mbs[mbY*mbW+mbX]
			if spec.segEnabled {
				p0.writeBool(uint32(mb.segID>>1), 128)
				p0.writeBool(uint32(mb.segID&1), 128)
			}
			if spec.mbNoSkip {
				if mb.skip {
					p0.writeBool(1, 128)
				} else {
					p0.writeBool(0, 128)
				}
			}
			p0.writeTree(vp8KFYModeTree[:], vp8KFYModeProbs[:], int(mb.yMode))
			if mb.yMode == vp8BPred {
				for by := 0; by < 4; by++ {
					for bx := 0; bx < 4; bx++ {
						m := mb.bModes[by*4+bx]
						p0.writeTree(vp8BModeTree[:], vp8KFBModeProbs[aboveBMode[mbX*4+bx]][leftBMode[by]][:], int(m))
						aboveBMode[mbX*4+bx] = m
						leftBMode[by] = m
					}
				}
			} else {
				bm := vp8YModeToBMode[mb.yMode]
				for i := 0; i < 4; i++ {
					aboveBMode[mbX*4+i] = bm
					leftBMode[i] = bm
				}
			}
			p0.writeTree(vp8KFUVModeTree[:], vp8KFUVModeProbs[:], int(mb.uvMode))
		}
	}
	part0 := p0.finish()

	// Encode token partitions
	partEncs := make([]*testVP8BoolEncoder, numParts)
	for p := range partEncs {
		partEncs[p] = newTestVP8BoolEncoder()
	}
	aboveY2 := make([]uint8, mbW)
	aboveY := make([]uint8, mbW*4)
	aboveU := make([]uint8, mbW*2)
	aboveV := make([]uint8, mbW*2)

	for mbY := 0; mbY < mbH; mbY++ {
		pe := partEncs[mbY&(numParts-1)]
		var leftY2 uint8
		var leftY [4]uint8
		var leftU [2]uint8
		var leftV [2]uint8
		for mbX := 0; mbX < mbW; mbX++ {
			mb := &spec.mbs[mbY*mbW+mbX]
			if mb.skip {
				if mb.yMode != vp8BPred {
					aboveY2[mbX] = 0
					leftY2 = 0
				}
				for i := 0; i < 4; i++ {
					aboveY[mbX*4+i], leftY[i] = 0, 0
				}
				for i := 0; i < 2; i++ {
					aboveU[mbX*2+i], leftU[i] = 0, 0
					aboveV[mbX*2+i], leftV[i] = 0, 0
				}
				continue
			}
			if mb.yMode != vp8BPred {
				nz := testVP8EncodeBlockTokens(pe, &coeffProbs, 1, 0, int(aboveY2[mbX]+leftY2), mb.y2Q)
				aboveY2[mbX], leftY2 = nz, nz
				for by := 0; by < 4; by++ {
					for bx := 0; bx < 4; bx++ {
						nz := testVP8EncodeBlockTokens(pe, &coeffProbs, 0, 1, int(aboveY[mbX*4+bx]+leftY[by]), mb.yQ[by*4+bx])
						aboveY[mbX*4+bx], leftY[by] = nz, nz
					}
				}
			} else {
				for by := 0; by < 4; by++ {
					for bx := 0; bx < 4; bx++ {
						nz := testVP8EncodeBlockTokens(pe, &coeffProbs, 3, 0, int(aboveY[mbX*4+bx]+leftY[by]), mb.yQ[by*4+bx])
						aboveY[mbX*4+bx], leftY[by] = nz, nz
					}
				}
			}
			for by := 0; by < 2; by++ {
				for bx := 0; bx < 2; bx++ {
					nz := testVP8EncodeBlockTokens(pe, &coeffProbs, 2, 0, int(aboveU[mbX*2+bx]+leftU[by]), mb.uQ[by*2+bx])
					aboveU[mbX*2+bx], leftU[by] = nz, nz
				}
			}
			for by := 0; by < 2; by++ {
				for bx := 0; bx < 2; bx++ {
					nz := testVP8EncodeBlockTokens(pe, &coeffProbs, 2, 0, int(aboveV[mbX*2+bx]+leftV[by]), mb.vQ[by*2+bx])
					aboveV[mbX*2+bx], leftV[by] = nz, nz
				}
			}
		}
	}

	partBytes := make([][]byte, numParts)
	for p, pe := range partEncs {
		partBytes[p] = pe.finish()
	}

	// Assemble 10-byte uncompressed frame header + part0 + optional size table + token partitions.
	tag := uint32(len(part0))<<5 | (1 << 4) // keyframe=0, ver=0, show=1
	var out []byte
	out = append(out, byte(tag), byte(tag>>8), byte(tag>>16))
	out = append(out, 0x9D, 0x01, 0x2A)
	out = binary.LittleEndian.AppendUint16(out, uint16(spec.width))
	out = binary.LittleEndian.AppendUint16(out, uint16(spec.height))
	out = append(out, part0...)
	if numParts > 1 {
		for p := 0; p < numParts-1; p++ {
			sz := uint32(len(partBytes[p]))
			out = append(out, byte(sz), byte(sz>>8), byte(sz>>16))
		}
	}
	for _, pb := range partBytes {
		out = append(out, pb...)
	}
	return out
}

func testBT601YUVToRGB(y, u, v uint8) color.NRGBA {
	yy := int32(y) - 16
	cb := int32(u) - 128
	cr := int32(v) - 128
	y1 := 19077 * yy
	return color.NRGBA{
		R: vp8ClampByte((y1 + 26149*cr + 8192) >> 14),
		G: vp8ClampByte((y1 - 6419*cb - 13320*cr + 8192) >> 14),
		B: vp8ClampByte((y1 + 33050*cb + 8192) >> 14),
		A: 255,
	}
}

func TestWebPVP8KeyframeRoundTrip(t *testing.T) {
	// Case 1: 16x16 DC_PRED with known Y2 DC & UV DC coefficients (verifies exact IWHT + IDCT + BT.601 math!).
	t.Run("16x16_exact_dc_y2_uv", func(t *testing.T) {
		mb := testVP8MBSpec{
			yMode:  vp8DCPred,
			uvMode: vp8DCPred,
		}
		// At yACQi=0: y2DC = dc_qlookup[0]*2 = 8, uvDC = dc_qlookup[0] = 4.
		// Y2 coeff[0] = 16 -> dequant = 128 -> IWHT gives (128 + 3) >> 3 = 16 per 4x4 DC!
		// IDCT of DC=16 gives (16 + 4) >> 3 = 2 added to 128 -> Y = 130 everywhere!
		// Wait: let's pick larger Y2[0]=40 -> dequant=320 -> IWHT=40 -> IDCT=(40+4)>>3 = 5 -> Y=133!
		// And U DC coeff[0] = 60 -> dequant = 240 -> IDCT = (240+4)>>3 = 30 -> U = 158!
		// And V DC coeff[0] = -40 -> dequant = -160 -> IDCT = (-160+4)>>3 = -20 -> V = 108!
		mb.y2Q[0] = 40
		for i := 0; i < 4; i++ {
			mb.uQ[i][0] = 60
			mb.vQ[i][0] = -40
		}
		vp8 := testEncodeVP8Keyframe(testVP8FrameSpec{
			width: 16, height: 16,
			yACQi:      0,
			updateProb: true,
			mbs:        []testVP8MBSpec{mb},
		})
		got, err := decodeWebP(testWebPContainer(testWebPChunk("VP8 ", vp8)))
		if err != nil {
			t.Fatalf("decodeWebP 16x16 VP8: %v", err)
		}
		if got.Bounds() != image.Rect(0, 0, 16, 16) {
			t.Fatalf("bounds = %v, want 16x16", got.Bounds())
		}
		wantC := testBT601YUVToRGB(133, 158, 108)
		for y := 0; y < 16; y++ {
			for x := 0; x < 16; x++ {
				if gc := got.NRGBAAt(x, y); gc != wantC {
					t.Fatalf("pixel (%d,%d) = %v, want %v", x, y, gc, wantC)
				}
			}
		}
	})

	// Case 2: Non-multiple-of-16 (24x20 -> 2x2 macroblocks) exercising:
	// - MB(0,0): B_PRED using all 10 4x4 subblock modes (0..9) + non-zero DC & AC coeffs (CAT1..CAT6)
	// - MB(1,0): H_PRED + UV V_PRED + non-zero Y2 & Y AC coeffs
	// - MB(0,1): V_PRED + UV H_PRED + skipped (mb_no_skip_coeff)
	// - MB(1,1): TM_PRED + UV TM_PRED + non-zero Y2/Y/UV coeffs
	// - 2 token partitions (log2NumParts = 1), segmentation (segAbs = true), and both normal & simple loop filters!
	for _, tc := range []struct {
		name         string
		filterSimple bool
		filterLevel  int
	}{
		{"24x20_no_loopfilter", false, 0},
		{"24x20_normal_loopfilter", false, 24},
		{"24x20_simple_loopfilter", true, 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mb00 := testVP8MBSpec{
				segID:  0,
				yMode:  vp8BPred,
				uvMode: vp8DCPred,
				bModes: [16]uint8{
					vp8BDCPred, vp8BTMPred, vp8BVEPred, vp8BHEPred,
					vp8BLDPred, vp8BRDPred, vp8BVRPred, vp8BVLPred,
					vp8BHDPred, vp8BHUPred, vp8BDCPred, vp8BRDPred,
					vp8BVEPred, vp8BHEPred, vp8BLDPred, vp8BTMPred,
				},
			}
			// Inject DC + AC coefficients across small values, 2..4, and CAT1..CAT5 ranges.
			mb00.yQ[0][0] = 20
			mb00.yQ[0][1] = -8  // CAT2
			mb00.yQ[1][4] = 15  // CAT3
			mb00.yQ[5][5] = -25 // CAT4
			mb00.yQ[10][0] = 40 // CAT5
			mb00.uQ[0][0] = 12
			mb00.vQ[3][0] = -10

			mb10 := testVP8MBSpec{
				segID:  1,
				yMode:  vp8HPred,
				uvMode: vp8VPred,
			}
			mb10.y2Q[0] = -24
			mb10.y2Q[1] = 6
			mb10.yQ[0][1] = 4
			mb10.yQ[3][4] = -3
			mb10.uQ[1][1] = 5
			mb10.vQ[2][0] = 18

			mb01 := testVP8MBSpec{
				segID:  2,
				skip:   true,
				yMode:  vp8VPred,
				uvMode: vp8HPred,
			}

			mb11 := testVP8MBSpec{
				segID:  3,
				yMode:  vp8TMPred,
				uvMode: vp8TMPred,
			}
			mb11.y2Q[0] = 32
			mb11.yQ[2][2] = 7
			mb11.uQ[0][0] = -14
			mb11.vQ[1][0] = 22

			vp8 := testEncodeVP8Keyframe(testVP8FrameSpec{
				width: 24, height: 20,
				segEnabled:   true,
				segAbs:       true,
				segQuant:     [4]int{4, 10, 16, 8},
				segFilter:    [4]int{tc.filterLevel, tc.filterLevel, tc.filterLevel, tc.filterLevel},
				filterSimple: tc.filterSimple,
				filterLevel:  tc.filterLevel,
				sharpness:    2,
				log2NumParts: 1, // 2 token partitions
				yACQi:        4,
				mbNoSkip:     true,
				updateProb:   true,
				mbs:          []testVP8MBSpec{mb00, mb10, mb01, mb11},
			})

			img, err := decodeWebP(testWebPContainer(testWebPChunk("VP8 ", vp8)))
			if err != nil {
				t.Fatalf("decodeWebP %s: %v", tc.name, err)
			}
			if img.Bounds() != image.Rect(0, 0, 24, 20) || img.Stride != 24*4 {
				t.Fatalf("unexpected bounds %v stride %d", img.Bounds(), img.Stride)
			}
			// Verify non-uniform decoded image (distinct pixels, all opaque A=255).
			first := img.NRGBAAt(0, 0)
			diff := false
			for y := 0; y < 20; y++ {
				for x := 0; x < 24; x++ {
					c := img.NRGBAAt(x, y)
					if c.A != 255 {
						t.Fatalf("pixel (%d,%d) alpha = %d, want 255", x, y, c.A)
					}
					if c != first {
						diff = true
					}
				}
			}
			if !diff {
				t.Errorf("%s decoded to uniform flat image; expected varied macroblocks", tc.name)
			}
		})
	}
}

func TestWebPVP8XWithALPH(t *testing.T) {
	const w, h = 16, 12
	mb := testVP8MBSpec{yMode: vp8DCPred, uvMode: vp8DCPred}
	mb.y2Q[0] = 24
	vp8 := testEncodeVP8Keyframe(testVP8FrameSpec{
		width: w, height: h, yACQi: 0, mbs: []testVP8MBSpec{mb},
	})

	wantAlpha := make([]byte, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			wantAlpha[y*w+x] = byte((x*13 + y*19 + 40) & 0xFF)
		}
	}

	// Forward-filter alpha bytes for filter method 0..3.
	filterAlpha := func(src []byte, method byte) []byte {
		out := make([]byte, len(src))
		for y := 0; y < h; y++ {
			row := y * w
			for x := 0; x < w; x++ {
				var pred int
				switch method {
				case 0:
					pred = 0
				case 1: // Horizontal
					if x > 0 {
						pred = int(src[row+x-1])
					} else if y > 0 {
						pred = int(src[row-w])
					}
				case 2: // Vertical
					if y > 0 {
						pred = int(src[row-w+x])
					} else if x > 0 {
						pred = int(src[x-1])
					}
				case 3: // Gradient
					switch {
					case x == 0 && y == 0:
						pred = 0
					case y == 0:
						pred = int(src[x-1])
					case x == 0:
						pred = int(src[row-w])
					default:
						pred = int(src[row+x-1]) + int(src[row-w+x]) - int(src[row-w+x-1])
						if pred < 0 {
							pred = 0
						} else if pred > 255 {
							pred = 255
						}
					}
				}
				out[row+x] = src[row+x] - byte(pred)
			}
		}
		return out
	}

	// Test raw uncompressed ALPH with all 4 filter modes (None, Horizontal, Vertical, Gradient).
	for f := byte(0); f <= 3; f++ {
		name := []string{"raw_none", "raw_horiz", "raw_vert", "raw_grad"}[f]
		t.Run(name, func(t *testing.T) {
			alphPayload := append([]byte{f << 2}, filterAlpha(wantAlpha, f)...)
			webp := testWebPContainer(
				testWebPVP8XChunk(0x10, w, h),
				testWebPChunk("ALPH", alphPayload),
				testWebPChunk("VP8 ", vp8),
			)
			img, err := decodeWebP(webp)
			if err != nil {
				t.Fatalf("decodeWebP VP8X+ALPH %s: %v", name, err)
			}
			for y := 0; y < h; y++ {
				for x := 0; x < w; x++ {
					if gotA := img.NRGBAAt(x, y).A; gotA != wantAlpha[y*w+x] {
						t.Fatalf("%s alpha(%d,%d) = %d, want %d", name, x, y, gotA, wantAlpha[y*w+x])
					}
				}
			}
		})
	}

	// Test VP8L-compressed ALPH (compression=1, filter=3 Gradient; alpha stored in Green channel without 5-byte VP8L header).
	t.Run("vp8l_compressed_grad", func(t *testing.T) {
		filtered := filterAlpha(wantAlpha, 3)
		alphaARGB := make([]uint32, w*h)
		for i, a := range filtered {
			alphaARGB[i] = 0xFF000000 | (uint32(a) << 8)
		}
		var bw testVP8LBitWriter
		bw.writeBits(0, 1) // no transforms
		testWriteVP8LLiteralImageData(&bw, alphaARGB, true, false)

		flags := byte((3 << 2) | 1) // filter=3 (Gradient), compression=1 (VP8L)
		alphPayload := append([]byte{flags}, bw.finish()...)
		webp := testWebPContainer(
			testWebPVP8XChunk(0x10, w, h),
			testWebPChunk("ALPH", alphPayload),
			testWebPChunk("VP8 ", vp8),
		)
		img, err := decodeWebP(webp)
		if err != nil {
			t.Fatalf("decodeWebP VP8X+ALPH(VP8L): %v", err)
		}
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				if gotA := img.NRGBAAt(x, y).A; gotA != wantAlpha[y*w+x] {
					t.Fatalf("vp8l_alph alpha(%d,%d) = %d, want %d", x, y, gotA, wantAlpha[y*w+x])
				}
			}
		}
	})
}

func TestWebPMalformed(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short", []byte("RIFF")},
		{"wrong_magic", []byte("RIFF\x10\x00\x00\x00WAVEfmt ")},
		{"truncated_riff", []byte("RIFF\xFF\x00\x00\x00WEBP")},
		{"no_chunks", []byte("RIFF\x04\x00\x00\x00WEBP")},
		{"unknown_chunk", testWebPContainer(testWebPChunk("JUNK", []byte{1, 2, 3, 4}))},
		{"truncated_vp8x", testWebPContainer(testWebPChunk("VP8X", []byte{0, 0, 0}))},
		{"vp8x_no_image", testWebPContainer(testWebPVP8XChunk(0, 16, 16))},
		{"vp8x_oom_canvas", testWebPContainer(testWebPVP8XChunk(0, 100000, 100000))},
		{"vp8l_short", testWebPContainer(testWebPChunk("VP8L", []byte{0x2F, 0x00}))},
		{"vp8l_bad_sig", testWebPContainer(testWebPChunk("VP8L", []byte{0x30, 0, 0, 0, 0, 0}))},
		{"vp8l_bad_version", testWebPContainer(testWebPChunk("VP8L", []byte{0x2F, 0, 0, 0, 0x20, 0}))},
		{"vp8l_truncated_stream", testWebPContainer(testWebPChunk("VP8L", []byte{0x2F, 0x0F, 0x00, 0x00, 0x00}))},
		{"vp8l_dup_transform", testWebPContainer(testWebPChunk("VP8L", []byte{0x2F, 0x03, 0x00, 0x00, 0x00, 0x2D}))},
		{"vp8_short", testWebPContainer(testWebPChunk("VP8 ", []byte{0, 0, 0}))},
		{"vp8_interframe", testWebPContainer(testWebPChunk("VP8 ", []byte{1, 0, 0, 0x9D, 0x01, 0x2A, 16, 0, 16, 0}))},
		{"vp8_bad_startcode", testWebPContainer(testWebPChunk("VP8 ", []byte{0x20, 0, 0, 0x00, 0x01, 0x2A, 16, 0, 16, 0}))},
		{"vp8_zero_dims", testWebPContainer(testWebPChunk("VP8 ", []byte{0x20, 0, 0, 0x9D, 0x01, 0x2A, 0, 0, 0, 0}))},
		{"vp8_truncated_part0", testWebPContainer(testWebPChunk("VP8 ", []byte{0xE0, 0xFF, 0x00, 0x9D, 0x01, 0x2A, 16, 0, 16, 0, 0, 0}))},
		{"vp8x_truncated_alph", testWebPContainer(
			testWebPVP8XChunk(0x10, 16, 16),
			testWebPChunk("ALPH", []byte{0x00, 1, 2, 3}),
			testWebPChunk("VP8 ", testEncodeVP8Keyframe(testVP8FrameSpec{
				width: 16, height: 16, mbs: []testVP8MBSpec{{yMode: vp8DCPred, uvMode: vp8DCPred}},
			})),
		)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeWebP(tc.data); err == nil {
				t.Errorf("expected error for malformed WebP %q", tc.name)
			}
		})
	}
}
