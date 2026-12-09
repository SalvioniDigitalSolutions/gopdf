package gopdf

import "testing"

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
