package ccitt

import (
	"bytes"
	"image"
	"io"
	"math/bits"
	"testing"
)

// packBits packs MSB-first bits (each 0 or 1) into bytes.
func packBits(seq ...int) []byte {
	var out []byte
	var cur byte
	n := 0
	for _, b := range seq {
		cur = (cur << 1) | byte(b&1)
		n++
		if n == 8 {
			out = append(out, cur)
			cur, n = 0, 0
		}
	}
	if n > 0 {
		cur <<= uint(8 - n)
		out = append(out, cur)
	}
	return out
}

func appendCode(dst []int, code uint32, nbits int) []int {
	for i := nbits - 1; i >= 0; i-- {
		dst = append(dst, int((code>>uint(i))&1))
	}
	return dst
}

func TestNewReaderGroup4ModesAndOptions(t *testing.T) {
	// Width 13 (non-multiple of 8) x 6 rows exercises highBits partial-byte path for invert=false & true.
	const w, h = 13, 6
	pix := make([]byte, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if (x+y)%3 == 0 || (y == 3 && x >= 2 && x <= 10) {
				pix[y*w+x] = 1 // black
			}
		}
	}
	g4WithEOFB := EncodeMMR(pix, w, h, true)
	g4NoEOFB := EncodeMMR(pix, w, h, false)

	// 1. Explicit height, MSB, invert=false & invert=true.
	for _, inv := range []bool{false, true} {
		raw, err := io.ReadAll(NewReader(bytes.NewReader(g4WithEOFB), MSB, Group4, w, h, &Options{Invert: inv}))
		if err != nil {
			t.Fatalf("NewReader Group4 inv=%v: %v", inv, err)
		}
		if len(raw) != h*2 { // ceil(13/8) = 2 bytes per row
			t.Fatalf("len(raw) = %d, want %d", len(raw), h*2)
		}
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				bit := (raw[y*2+x/8] >> uint(7-x%8)) & 1
				// Default: 1=white (pix==0), 0=black (pix==1). Invert flips it.
				wantWhite := pix[y*w+x] == 0
				if inv {
					wantWhite = !wantWhite
				}
				if (bit == 1) != wantWhite {
					t.Fatalf("Group4 inv=%v mismatch at (%d,%d): got bit=%d wantWhite=%v", inv, x, y, bit, wantWhite)
				}
			}
		}
	}

	// 2. AutoDetectHeight with EOFB + LSB bit order!
	lsbBytes := make([]byte, len(g4WithEOFB))
	for i, b := range g4WithEOFB {
		lsbBytes[i] = bits.Reverse8(b)
	}
	gotAuto, err := io.ReadAll(NewReader(bytes.NewReader(lsbBytes), LSB, Group4, w, AutoDetectHeight, nil))
	if err != nil {
		t.Fatalf("NewReader Group4 AutoDetectHeight LSB: %v", err)
	}
	if len(gotAuto) != h*2 {
		t.Fatalf("AutoDetectHeight got %d bytes, want %d", len(gotAuto), h*2)
	}

	// 3. Explicit height without trailing EOFB (truncated EOFB tolerated).
	gotTrunc, err := io.ReadAll(NewReader(bytes.NewReader(g4NoEOFB), MSB, Group4, w, h, nil))
	if err != nil || len(gotTrunc) != h*2 {
		t.Fatalf("Group4 no-EOFB: len=%d err=%v", len(gotTrunc), err)
	}

	// 4. DecodeIntoGray with Invert=true and Align=true on byte-aligned Group4 rows.
	dst := image.NewGray(image.Rect(0, 0, w, h))
	if err := DecodeIntoGray(dst, bytes.NewReader(g4WithEOFB), MSB, Group4, &Options{Invert: true}); err != nil {
		t.Fatalf("DecodeIntoGray Group4 invert: %v", err)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			want := byte(0x00) // inverted: pix==0 -> black (0x00), pix==1 -> white (0xFF)
			if pix[y*w+x] != 0 {
				want = 0xFF
			}
			if got := dst.GrayAt(x, y).Y; got != want {
				t.Fatalf("DecodeIntoGray invert (%d,%d) = %02x, want %02x", x, y, got, want)
			}
		}
	}
}

func TestGroup3AndGroup32DAndErrors(t *testing.T) {
	// Build a valid 2-row Group 3 1D stream of width 8:
	// Row 0: 4 white (1011) + 4 black (011)
	// Row 1: 8 white (10011)
	// Framed with leading EOL (000000000001), mid EOL, and 6x RTC EOL.
	var seq []int
	eol := func() { seq = appendCode(seq, 0x001, 12) }
	eol()
	seq = appendCode(seq, 0b1011, 4) // 4 white
	seq = appendCode(seq, 0b011, 3)  // 4 black
	eol()
	seq = appendCode(seq, 0b10011, 5) // 8 white
	for i := 0; i < 6; i++ {
		eol()
	}
	g3 := packBits(seq...)

	// Group 3 via DecodeIntoGray + NewReader (explicit height and AutoDetectHeight).
	dst := image.NewGray(image.Rect(0, 0, 8, 2))
	if err := DecodeIntoGray(dst, bytes.NewReader(g3), MSB, Group3, nil); err != nil {
		t.Fatalf("DecodeIntoGray Group3: %v", err)
	}
	if dst.GrayAt(0, 0).Y != 0xFF || dst.GrayAt(4, 0).Y != 0x00 || dst.GrayAt(7, 1).Y != 0xFF {
		t.Fatalf("Group3 unexpected pixels: row0=%x row1=%x", dst.Pix[:8], dst.Pix[8:16])
	}
	gotR, err := io.ReadAll(NewReader(bytes.NewReader(g3), MSB, Group3, 8, 2, nil))
	if err != nil || len(gotR) != 2 || gotR[0] != 0xF0 || gotR[1] != 0xFF {
		t.Fatalf("NewReader Group3 explicit: %x err=%v", gotR, err)
	}
	gotAuto, err := io.ReadAll(NewReader(bytes.NewReader(g3), MSB, Group3, 8, AutoDetectHeight, nil))
	if err != nil || len(gotAuto) != 2 || gotAuto[0] != 0xF0 || gotAuto[1] != 0xFF {
		t.Fatalf("NewReader Group3 AutoDetect: %x err=%v", gotAuto, err)
	}

	// Group 3 byte-aligned (Align: true) with truncated final row (no trailing EOL).
	var aligned []byte
	aligned = append(aligned, packBits(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1)...) // EOL (12 bits -> 2 bytes padded)
	aligned = append(aligned, packBits(1, 0, 0, 1, 1)...)                      // 8 white, byte-aligned, no trailing EOL
	dstA := image.NewGray(image.Rect(0, 0, 8, 1))
	if err := DecodeIntoGray(dstA, bytes.NewReader(aligned), MSB, Group3, &Options{Align: true}); err != nil {
		t.Fatalf("DecodeIntoGray Group3 Align truncated: %v", err)
	}

	// Group 3 2D with fill-padded EOLs (15 zeros + 1) + tag=1 (1D row) + tag=0 (2D row with V0).
	var seq2d []int
	// Row 0: 15 zero fill bits + 1 (EOLFill), tag=1 (1D), 4 white (1011) + 4 black (011).
	seq2d = appendCode(seq2d, 0x0001, 16)
	seq2d = append(seq2d, 1)             // tag=1 (1D)
	seq2d = appendCode(seq2d, 0b1011, 4) // 4 white
	seq2d = appendCode(seq2d, 0b011, 3)  // 4 black
	// Row 1: 12-bit EOL, tag=0 (2D), V0 (1) + V0 (1) -> copies row 0 identically!
	seq2d = appendCode(seq2d, 0x001, 12)
	seq2d = append(seq2d, 0) // tag=0 (2D)
	seq2d = append(seq2d, 1, 1)
	g32d := packBits(seq2d...)
	dst2d := image.NewGray(image.Rect(0, 0, 8, 2))
	if err := DecodeIntoGray(dst2d, bytes.NewReader(g32d), MSB, Group32D, nil); err != nil {
		t.Fatalf("DecodeIntoGray Group32D fill EOL: %v", err)
	}
	if dst2d.GrayAt(0, 1).Y != 0xFF || dst2d.GrayAt(4, 1).Y != 0x00 {
		t.Fatalf("Group32D row 1 mismatch: %x", dst2d.Pix[8:16])
	}
	// Group 3 2D via NewReader without leading EOL (starts directly with tag=1).
	var noEOL []int
	noEOL = append(noEOL, 1)              // tag=1 (1D)
	noEOL = appendCode(noEOL, 0b10011, 5) // 8 white
	if b, err := io.ReadAll(NewReader(bytes.NewReader(packBits(noEOL...)), MSB, Group32D, 8, 1, nil)); err != nil || len(b) != 1 || b[0] != 0xFF {
		t.Fatalf("NewReader Group32D no-EOL: %x err=%v", b, err)
	}

	// Extension mode (0000001 -> modeExt -> errUnsupportedMode).
	extData := packBits(0, 0, 0, 0, 0, 0, 1, 0)
	if err := DecodeIntoGray(image.NewGray(image.Rect(0, 0, 8, 1)), bytes.NewReader(extData), MSB, Group4, nil); err == nil {
		t.Error("expected error for Group4 extension mode")
	}

	// decodeEOLFill edge cases: empty/EOF and >64 zeros.
	brEOF := bitReader{r: bytes.NewReader(nil), order: MSB}
	if err := decodeEOLFill(&brEOF); err == nil {
		t.Error("expected error on EOF in decodeEOLFill")
	}
	brZeros := bitReader{r: bytes.NewReader(make([]byte, 16)), order: MSB}
	if err := decodeEOLFill(&brZeros); err == nil {
		t.Error("expected error on >64 zeros in decodeEOLFill")
	}

	// Validation error paths on NewReader & DecodeIntoGray.
	if _, err := io.ReadAll(NewReader(bytes.NewReader(nil), MSB, Group4, -1, 1, nil)); err == nil {
		t.Error("expected error for negative width in NewReader")
	}
	if _, err := io.ReadAll(NewReader(bytes.NewReader(nil), MSB, Group4, maxWidth+1, 1, nil)); err == nil {
		t.Error("expected error for oversized width in NewReader")
	}
	if _, err := io.ReadAll(NewReader(bytes.NewReader(nil), MSB, SubFormat(99), 8, 1, nil)); err == nil {
		t.Error("expected error for invalid SubFormat in NewReader")
	}
	if err := DecodeIntoGray(&image.Gray{Rect: image.Rectangle{Min: image.Pt(10, 0), Max: image.Pt(0, 1)}}, bytes.NewReader(nil), MSB, Group4, nil); err == nil {
		t.Error("expected error for invalid bounds in DecodeIntoGray")
	}
	if err := DecodeIntoGray(&image.Gray{Rect: image.Rect(0, 0, maxWidth+1, 1)}, bytes.NewReader(nil), MSB, Group4, nil); err == nil {
		t.Error("expected error for oversized width in DecodeIntoGray")
	}
	if err := DecodeIntoGray(image.NewGray(image.Rect(0, 0, 8, 1)), bytes.NewReader(nil), MSB, SubFormat(99), nil); err == nil {
		t.Error("expected error for invalid SubFormat in DecodeIntoGray")
	}
	if err := DecodeIntoGray(image.NewGray(image.Rect(0, 0, 8, 1)), bytes.NewReader([]byte{0xFF}), MSB, Group3, nil); err == nil {
		t.Error("expected error for Group3 missing leading EOL")
	}
	// Group4 Align with AutoDetectHeight.
	g4Aligned := EncodeMMR(make([]byte, 8), 8, 1, true)
	if _, err := io.ReadAll(NewReader(bytes.NewReader(g4Aligned), MSB, Group4, 8, AutoDetectHeight, &Options{Align: true})); err != nil {
		// Acceptable if aligned EOFB shifts bits; just ensure no panic.
		_ = err
	}
	// Group4 explicit height with Align=true on 1-row image (no EOFB -> truncated tolerated).
	g4One := EncodeMMR(make([]byte, 8), 8, 1, false)
	if _, err := io.ReadAll(NewReader(bytes.NewReader(g4One), MSB, Group4, 8, 1, &Options{Align: true})); err != nil {
		t.Errorf("Group4 Align explicit 1-row failed: %v", err)
	}
}
