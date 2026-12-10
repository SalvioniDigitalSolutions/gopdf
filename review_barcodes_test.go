package gopdf

import (
	"context"
	"runtime"
	"testing"
)

// reviewQRStripesBin is a binary plane of vertical stripes whose every row is
// a 1:1:3:1:1 finder-like run sequence while every column is a single run
// spanning the full height.
func reviewQRStripesBin(n int) []uint8 {
	pat := []uint8{1, 0, 1, 1, 1, 0, 1, 0}
	bin := make([]uint8, n*n)
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			bin[y*n+x] = pat[x%8]
		}
	}
	return bin
}

// reviewQRFinderGridBin tiles 1-pixel-module finder patterns every 14 pixels.
func reviewQRFinderGridBin(n int) []uint8 {
	bin := make([]uint8, n*n)
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			ax, ay := x%14-7, y%14-7
			if ax < 0 {
				ax = -ax
			}
			if ay < 0 {
				ay = -ay
			}
			m := max(ax, ay)
			if (m <= 2 || m >= 5) && m < 7 {
				bin[y*n+x] = 1
			}
		}
	}
	return bin
}

// Vertical cross-check walks used to run to the end of a black column before
// comparing against maxCenter, making finder search O(w*h*h) on striped
// input (a 4000x4000 plane took ~54s).
func TestReviewBarcodesQRFinderCrossCheckWorkBounded(t *testing.T) {
	const n = 1024
	finders, work := findQRFindersWork(reviewQRStripesBin(n), n, n)
	if len(finders) != 0 {
		t.Fatalf("stripes produced %d finders, want 0", len(finders))
	}
	if limit := 4 * n * n; work > limit {
		t.Fatalf("findQRFinders on %dx%d stripes did %d steps, want <= %d", n, n, work, limit)
	}
}

// Merging a finder candidate used to scan every finder found so far, making
// finder search quadratic in the number of finder-like patterns (a 2000x2000
// tiled plane took ~10s, 4000x4000 several minutes).
func TestReviewBarcodesQRFinderMergeWorkBounded(t *testing.T) {
	const n = 1024
	finders, work := findQRFindersWork(reviewQRFinderGridBin(n), n, n)
	if want := (n / 14) * (n / 14); len(finders) < want {
		t.Fatalf("got %d finders, want >= %d", len(finders), want)
	}
	if limit := 4 * n * n; work > limit {
		t.Fatalf("findQRFinders on %dx%d finder grid did %d steps, want <= %d", n, n, work, limit)
	}
}

// ISO/IEC 18004 Table 9: version 1-L blocks (7 EC codewords) carry p=3
// misdecode protection codewords and correct at most 2 errors; 3 errors must
// be reported, not "corrected".
func TestReviewBarcodesQRMisdecodeProtection(t *testing.T) {
	grid, dim := buildSyntheticQRMatrix(1, 0, 2, "byte", "hello")
	if v, ok := decodeQRGrid(grid, 1); !ok || v != "hello" {
		t.Fatalf("clean V1-L decode = %q, %v", v, ok)
	}
	// Modules (20,20), (16,20) and (12,20) lie in the first three codewords.
	two := append([]uint8(nil), grid...)
	for _, r := range []int{20, 16} {
		two[r*dim+20] ^= 1
	}
	if v, ok := decodeQRGrid(two, 1); !ok || v != "hello" {
		t.Fatalf("V1-L with 2 codeword errors = %q, %v; want corrected", v, ok)
	}
	three := append([]uint8(nil), two...)
	three[12*dim+20] ^= 1
	if v, ok := decodeQRGrid(three, 1); ok {
		t.Fatalf("decodeQRGrid corrected 3 errors in a V1-L block (capacity 2): %q", v)
	}
	if v, ok := decodeQRGridExtended(three, 1); ok {
		t.Fatalf("decodeQRGridExtended corrected 3 errors in a V1-L block (capacity 2): %q", v)
	}
	if got := qrMaxCorrectableErrors(1, 1, 10); got != 4 {
		t.Fatalf("V1-M capacity = %d, want 4", got)
	}
	if got := qrMaxCorrectableErrors(2, 0, 10); got != 4 {
		t.Fatalf("V2-L capacity = %d, want 4", got)
	}
}

// ISO/IEC 16022 5.6: Structured Append (233) is followed by a symbol sequence
// indicator and two file identification codewords, which are not data.
func TestReviewBarcodesDataMatrixStructuredAppend(t *testing.T) {
	cw := []byte{233, 0x21, 5, 7, 'H' + 1, 'i' + 1, 129}
	if v, ok := decodeDataMatrixPayload(cw); !ok || v != "Hi" {
		t.Fatalf("decodeDataMatrixPayload(% X) = %q, %v; want \"Hi\"", cw, v, ok)
	}
	if v, ok := decodeDataMatrixPayload([]byte{233, 0x21}); ok {
		t.Fatalf("truncated structured append header decoded as %q", v)
	}
}

func reviewCode128WithCheck(codes ...int) []int {
	sum := codes[0]
	for i, c := range codes[1:] {
		sum += (i + 1) * c
	}
	return append(codes, sum%103)
}

// ISO/IEC 15417: FNC4 maps the following character(s) into ISO/IEC 8859-1
// 128..255; it used to be ignored, silently dropping the high bit.
func TestReviewBarcodesCode128FNC4(t *testing.T) {
	cases := []struct {
		codes []int
		want  string
	}{
		// Start B, FNC4, 'A' -> 0xC1
		{reviewCode128WithCheck(104, 100, 'A'-32, 'b'-32), "\xC1b"},
		// Start B, FNC4 FNC4 (latch), 'A' 'B', FNC4 FNC4 (unlatch), 'C'
		{reviewCode128WithCheck(104, 100, 100, 'A'-32, 'B'-32, 100, 100, 'C'-32), "\xC1\xC2C"},
		// Start A, FNC4 (101), 'A' -> 0xC1
		{reviewCode128WithCheck(103, 101, 'A'-32), "\xC1"},
		// In extended mode a single FNC4 reverts one character to 0..127.
		{reviewCode128WithCheck(104, 100, 100, 100, 'A'-32, 'B'-32), "A\xC2"},
	}
	for _, tc := range cases {
		got, ok := decodeCode128Symbols(tc.codes)
		if !ok || got != tc.want {
			t.Errorf("decodeCode128Symbols(%v) = %q, %v; want %q", tc.codes, got, ok, tc.want)
		}
	}
}

// zbarimg reports Interleaved 2 of 5 as "I2/5"; the pure-Go decoder as
// "ITF". The same symbol used to be reported twice.
func TestReviewBarcodesDedupeITFAcrossZBar(t *testing.T) {
	raw := []byte(`<barcodes><source><index num="0"><symbol type="I2/5" quality="1"><polygon points="+0,0 +10,0 +10,10 +0,10"/><data><![CDATA[12345670]]></data></symbol></index></source></barcodes>`)
	zb := parseZBarXMLOutput(raw, 100, 100, 1, 1)
	if len(zb) != 1 {
		t.Fatalf("parsed %d zbar symbols, want 1", len(zb))
	}
	in := append([]ConvertedBarcode{{Format: "ITF", Value: "12345670", Confidence: 0.88}}, zb...)
	if out := dedupeBarcodes(in); len(out) != 1 {
		t.Fatalf("dedupeBarcodes kept %d entries for one ITF symbol: %+v", len(out), out)
	}
}

// findBlackComponentBBoxes (DataMatrix candidate search) used to allocate
// ~40 bytes per pixel on noisy scans (int-sized runs grown by append plus a
// root->box map): 1.5 GB for a 6000x6000 noise page, several GB at the
// 200 MP raster limit.
func TestReviewBarcodesComponentBBoxesAllocBounded(t *testing.T) {
	const n = 1024
	bin := make([]uint8, n*n)
	seed := uint32(12345)
	for i := range bin {
		seed = seed*1664525 + 1013904223
		bin[i] = uint8(seed >> 31)
	}
	var boxes []ccBBox
	allocs := reviewTotalAlloc(func() { boxes = findBlackComponentBBoxes(bin, n, n) })
	if len(boxes) == 0 {
		t.Fatal("no components found")
	}
	area := 0
	for _, b := range boxes {
		area += b.area
	}
	black := 0
	for _, v := range bin {
		black += int(v)
	}
	if area != black {
		t.Fatalf("component areas sum to %d, want %d black pixels", area, black)
	}
	if limit := uint64(12 * n * n); allocs > limit {
		t.Fatalf("findBlackComponentBBoxes allocated %d bytes for %dx%d, want <= %d", allocs, n, n, limit)
	}
}

func reviewTotalAlloc(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// QR byte mode defaults to ISO/IEC 8859-1; the raw byte used to be returned
// as invalid UTF-8, which the JSON/Office exports turn into U+FFFD.
func TestReviewBarcodesQRLatin1ByteModeIsUTF8(t *testing.T) {
	grid, dim := buildSyntheticQRMatrix(2, 1, 3, "byte", "caf\xe9 cr\xe8me")
	modPx, margin := 5, 30
	size := dim*modPx + margin*2
	img := makePaperCanvas(size, size, [3]uint8{255, 255, 255})
	renderQRMatrixOnCanvas(img, grid, dim, margin, margin, modPx)
	got := detectBarcodesContext(context.Background(), img, float64(size), float64(size))
	if len(got) != 1 || got[0].Value != "café crème" {
		t.Fatalf("got %+v, want one QR with value %q", got, "café crème")
	}
	// Valid UTF-8 payloads are kept as is.
	if v := barcodeValueUTF8("Grüße"); v != "Grüße" {
		t.Fatalf("barcodeValueUTF8 changed valid UTF-8: %q", v)
	}
}
