package gopdf

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// ============================================================================
// Pure-Go Synthetic 1D Barcode & 2D QR Code Generators for End-to-End Testing
// ============================================================================

func drawBlackBar(img *image.NRGBA, x0, y0, w, h int) {
	blk := color.NRGBA{0, 0, 0, 255}
	for y := y0; y < y0+h; y++ {
		if y < 0 || y >= img.Bounds().Dy() {
			continue
		}
		for x := x0; x < x0+w; x++ {
			if x < 0 || x >= img.Bounds().Dx() {
				continue
			}
			img.SetNRGBA(x, y, blk)
		}
	}
}

func renderCode39OnCanvas(img *image.NRGBA, value string, xStart, yStart, narrowW, wideW, barH int) {
	full := "*" + value + "*"
	byChar := make(map[byte]uint16, len(code39Table))
	for _, e := range code39Table {
		byChar[e.ch] = e.pattern
	}
	x := xStart
	for ci := 0; ci < len(full); ci++ {
		pat := byChar[full[ci]]
		for bit := 0; bit < 9; bit++ {
			isWide := (pat>>uint(8-bit))&1 != 0
			w := narrowW
			if isWide {
				w = wideW
			}
			if bit%2 == 0 {
				drawBlackBar(img, x, yStart, w, barH)
			}
			x += w
		}
		x += narrowW // inter-character narrow space
	}
}

func renderCode128SymbolsOnCanvas(img *image.NRGBA, startCode int, dataCodes []int, xStart, yStart, modW, barH int) {
	sum := startCode
	for i, c := range dataCodes {
		sum += (i + 1) * c
	}
	check := sum % 103
	all := append([]int{startCode}, dataCodes...)
	all = append(all, check)

	x := xStart
	for _, sym := range all {
		pat := code128Patterns[sym]
		for i, w := range pat {
			pw := int(w) * modW
			if i%2 == 0 {
				drawBlackBar(img, x, yStart, pw, barH)
			}
			x += pw
		}
	}
	for i, w := range code128StopPattern {
		pw := int(w) * modW
		if i%2 == 0 {
			drawBlackBar(img, x, yStart, pw, barH)
		}
		x += pw
	}
}

func encodeCode128SetB(s string) (int, []int) {
	codes := make([]int, len(s))
	for i := 0; i < len(s); i++ {
		codes[i] = int(s[i]) - 32
	}
	return 104, codes
}

func encodeCode128SetA(s string) (int, []int) {
	codes := make([]int, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 32 {
			codes[i] = int(c) - 32
		} else {
			codes[i] = int(c) + 64
		}
	}
	return 103, codes
}

func encodeCode128SetC(digits string) (int, []int) {
	codes := make([]int, len(digits)/2)
	for i := 0; i+1 < len(digits); i += 2 {
		codes[i/2] = int(digits[i]-'0')*10 + int(digits[i+1]-'0')
	}
	return 105, codes
}

func renderEAN13OnCanvas(img *image.NRGBA, digits13 string, xStart, yStart, modW, barH int) {
	parityForFirst := [10]uint8{
		0b000000, 0b001011, 0b001101, 0b001110, 0b010011,
		0b011001, 0b011100, 0b010101, 0b010110, 0b011010,
	}
	d := make([]int, 13)
	for i := 0; i < 13; i++ {
		d[i] = int(digits13[i] - '0')
	}
	x := xStart
	drawSeq := func(runs []uint8, startBlack bool) {
		black := startBlack
		for _, r := range runs {
			pw := int(r) * modW
			if black {
				drawBlackBar(img, x, yStart, pw, barH)
			}
			x += pw
			black = !black
		}
	}
	// Left guard: B S B
	drawSeq([]uint8{1, 1, 1}, true)
	// 6 left digits (S B S B)
	par := parityForFirst[d[0]]
	for i := 0; i < 6; i++ {
		isG := (par>>uint(5-i))&1 != 0
		if isG {
			drawSeq(eanGPatterns[d[i+1]][:], false)
		} else {
			drawSeq(eanLPatterns[d[i+1]][:], false)
		}
	}
	// Center guard: S B S B S
	drawSeq([]uint8{1, 1, 1, 1, 1}, false)
	// 6 right digits (B S B S, same widths as L)
	for i := 0; i < 6; i++ {
		drawSeq(eanLPatterns[d[7+i]][:], true)
	}
	// Right guard: B S B
	drawSeq([]uint8{1, 1, 1}, true)
}

// Pure-Go QR Code synthetic encoder (Versions 1..6, EC levels 0=L,1=M,2=Q,3=H).
func rsEncodeGF256(data []byte, ecLen int) []byte {
	// Generator polynomial prod_{i=0..ecLen-1} (x - alpha^i), highest degree first.
	gen := []uint8{1}
	for i := 0; i < ecLen; i++ {
		next := make([]uint8, len(gen)+1)
		root := gfExp[i]
		for j := range gen {
			next[j] ^= gen[j]
			next[j+1] ^= gfMul(gen[j], root)
		}
		gen = next
	}
	rem := make([]byte, ecLen)
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[ecLen-1] = 0
		if factor != 0 {
			for j := 0; j < ecLen; j++ {
				rem[j] ^= gfMul(gen[j+1], factor)
			}
		}
	}
	return rem
}

type qrBitWriter struct {
	bits []uint8
}

func (w *qrBitWriter) write(val, n int) {
	for i := n - 1; i >= 0; i-- {
		w.bits = append(w.bits, uint8((val>>uint(i))&1))
	}
}

func buildSyntheticQRMatrix(ver, ecLevel, maskID int, mode string, payload string) ([]uint8, int) {
	dim := 17 + 4*ver
	spec := qrECSpecs[ver][ecLevel]
	totalDataCW := spec.g1Blocks*spec.g1Data + spec.g2Blocks*spec.g2Data

	var bw qrBitWriter
	switch mode {
	case "numeric":
		bw.write(1, 4)
		bw.write(len(payload), 10)
		i := 0
		for i+3 <= len(payload) {
			v := int(payload[i]-'0')*100 + int(payload[i+1]-'0')*10 + int(payload[i+2]-'0')
			bw.write(v, 10)
			i += 3
		}
		if len(payload)-i == 2 {
			v := int(payload[i]-'0')*10 + int(payload[i+1]-'0')
			bw.write(v, 7)
		} else if len(payload)-i == 1 {
			bw.write(int(payload[i]-'0'), 4)
		}
	case "alnum":
		bw.write(2, 4)
		bw.write(len(payload), 9)
		i := 0
		for i+2 <= len(payload) {
			a := strings.IndexByte(qrAlnumAlphabet, payload[i])
			b := strings.IndexByte(qrAlnumAlphabet, payload[i+1])
			bw.write(a*45+b, 11)
			i += 2
		}
		if i < len(payload) {
			a := strings.IndexByte(qrAlnumAlphabet, payload[i])
			bw.write(a, 6)
		}
	default: // byte
		bw.write(4, 4)
		bw.write(len(payload), 8)
		for i := 0; i < len(payload); i++ {
			bw.write(int(payload[i]), 8)
		}
	}
	// Terminator (up to 4 zero bits) + pad to byte boundary + 0xEC / 0x11 pad bytes.
	remBits := totalDataCW*8 - len(bw.bits)
	term := min(4, remBits)
	bw.write(0, term)
	for len(bw.bits)%8 != 0 {
		bw.write(0, 1)
	}
	dataCW := make([]byte, 0, totalDataCW)
	for i := 0; i < len(bw.bits); i += 8 {
		var b byte
		for k := 0; k < 8; k++ {
			b = (b << 1) | bw.bits[i+k]
		}
		dataCW = append(dataCW, b)
	}
	padBytes := [2]byte{0xEC, 0x11}
	for p := 0; len(dataCW) < totalDataCW; p++ {
		dataCW = append(dataCW, padBytes[p&1])
	}

	// Split into RS blocks, compute EC bytes, and interleave.
	nBlocks := spec.g1Blocks + spec.g2Blocks
	dataBlocks := make([][]byte, nBlocks)
	ecBlocks := make([][]byte, nBlocks)
	pos := 0
	for bi := 0; bi < spec.g1Blocks; bi++ {
		dataBlocks[bi] = dataCW[pos : pos+spec.g1Data]
		ecBlocks[bi] = rsEncodeGF256(dataBlocks[bi], spec.ecPerBlock)
		pos += spec.g1Data
	}
	for bi := 0; bi < spec.g2Blocks; bi++ {
		idx := spec.g1Blocks + bi
		dataBlocks[idx] = dataCW[pos : pos+spec.g2Data]
		ecBlocks[idx] = rsEncodeGF256(dataBlocks[idx], spec.ecPerBlock)
		pos += spec.g2Data
	}
	maxData := max(spec.g1Data, spec.g2Data)
	var interleaved []byte
	for di := 0; di < maxData; di++ {
		for bi := 0; bi < nBlocks; bi++ {
			if di < len(dataBlocks[bi]) {
				interleaved = append(interleaved, dataBlocks[bi][di])
			}
		}
	}
	for ei := 0; ei < spec.ecPerBlock; ei++ {
		for bi := 0; bi < nBlocks; bi++ {
			interleaved = append(interleaved, ecBlocks[bi][ei])
		}
	}

	// Build QR matrix.
	grid := make([]uint8, dim*dim)
	set := func(r, c int, v uint8) {
		if r >= 0 && r < dim && c >= 0 && c < dim {
			grid[r*dim+c] = v
		}
	}
	drawFinder := func(r0, c0 int) {
		for dr := -1; dr <= 7; dr++ {
			for dc := -1; dc <= 7; dc++ {
				if dr < 0 || dr > 6 || dc < 0 || dc > 6 {
					set(r0+dr, c0+dc, 0)
				} else if dr == 0 || dr == 6 || dc == 0 || dc == 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4) {
					set(r0+dr, c0+dc, 1)
				} else {
					set(r0+dr, c0+dc, 0)
				}
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(0, dim-7)
	drawFinder(dim-7, 0)

	// Timing patterns.
	for i := 8; i < dim-8; i++ {
		v := uint8((i + 1) & 1)
		set(6, i, v)
		set(i, 6, v)
	}
	// Alignment pattern for V2..V6.
	if ver >= 2 && ver <= 6 {
		ac := dim - 7
		for dr := -2; dr <= 2; dr++ {
			for dc := -2; dc <= 2; dc++ {
				if dr == -2 || dr == 2 || dc == -2 || dc == 2 || (dr == 0 && dc == 0) {
					set(ac+dr, ac+dc, 1)
				} else {
					set(ac+dr, ac+dc, 0)
				}
			}
		}
	}
	// Dark module.
	set(dim-8, 8, 1)

	// Write format info (both copies).
	ecBitsMap := [4]int{1, 0, 3, 2} // L=01, M=00, Q=11, H=10
	fmtInfo := qrFormatTable[(ecBitsMap[ecLevel]<<3)|maskID]
	coords1 := [15][2]int{
		{8, 0}, {8, 1}, {8, 2}, {8, 3}, {8, 4}, {8, 5}, {8, 7}, {8, 8},
		{7, 8}, {5, 8}, {4, 8}, {3, 8}, {2, 8}, {1, 8}, {0, 8},
	}
	for i, rc := range coords1 {
		bit := uint8((fmtInfo >> uint(14-i)) & 1)
		set(rc[0], rc[1], bit)
	}
	for i := 0; i < 7; i++ {
		bit := uint8((fmtInfo >> uint(14-i)) & 1)
		set(dim-1-i, 8, bit)
	}
	for i := 0; i < 8; i++ {
		bit := uint8((fmtInfo >> uint(7-i)) & 1)
		set(8, dim-8+i, bit)
	}

	// Place interleaved bits in zigzag order with mask applied.
	bitIdx := 0
	totalBits := len(interleaved) * 8
	upward := true
	for col := dim - 1; col >= 0; col -= 2 {
		if col == 6 {
			col = 5
		}
		for step := 0; step < dim; step++ {
			r := step
			if upward {
				r = dim - 1 - step
			}
			for dc := 0; dc < 2; dc++ {
				c := col - dc
				if c < 0 || qrIsFunctionModule(ver, dim, r, c) {
					continue
				}
				var bit uint8
				if bitIdx < totalBits {
					bit = (interleaved[bitIdx>>3] >> uint(7-(bitIdx&7))) & 1
					bitIdx++
				}
				set(r, c, bit^qrMaskBit(maskID, r, c))
			}
		}
		upward = !upward
	}
	return grid, dim
}

func renderQRMatrixOnCanvas(img *image.NRGBA, grid []uint8, dim, x0, y0, modSize int) {
	for r := 0; r < dim; r++ {
		for c := 0; c < dim; c++ {
			if grid[r*dim+c] == 1 {
				drawBlackBar(img, x0+c*modSize, y0+r*modSize, modSize, modSize)
			}
		}
	}
}

// ============================================================================
// Tests: 1D Barcodes (Code 39, Code 128, EAN-13 / UPC-A) & ZBar XML
// ============================================================================

func TestBarcodeCode128TableInvariants(t *testing.T) {
	seen := make(map[[6]uint8]int, len(code128Patterns))
	for i, pat := range code128Patterns {
		sum := int(pat[0]) + int(pat[1]) + int(pat[2]) + int(pat[3]) + int(pat[4]) + int(pat[5])
		if sum != 11 {
			t.Fatalf("code128 pattern %d has width sum %d, want 11", i, sum)
		}
		barSum := int(pat[0]) + int(pat[2]) + int(pat[4])
		if barSum%2 != 0 {
			t.Fatalf("code128 pattern %d has odd bar sum %d", i, barSum)
		}
		if prev, dup := seen[pat]; dup {
			t.Fatalf("code128 pattern %d duplicates pattern %d: %v", i, prev, pat)
		}
		seen[pat] = i
	}
}

func TestBarcodeCode39Decode(t *testing.T) {
	bg := [3]uint8{255, 255, 255}
	img := makePaperCanvas(520, 180, bg)
	renderCode39OnCanvas(img, "INV-2026A", 40, 50, 2, 5, 70)

	got := detectBarcodesContext(context.Background(), img, 520, 180)
	if len(got) != 1 {
		t.Fatalf("expected 1 CODE-39 barcode, got %d: %+v", len(got), got)
	}
	if got[0].Format != "CODE-39" || got[0].Value != "INV-2026A" {
		t.Fatalf("unexpected barcode: %+v", got[0])
	}
	if got[0].W <= 100 || got[0].H < 50 {
		t.Fatalf("unexpected barcode bbox: %+v", got[0])
	}

	// Also verify 180-degree flipped Code 39 decodes identically.
	flipped := rotate90(img, 180)
	gotFlip := detectBarcodesContext(context.Background(), flipped, 520, 180)
	if len(gotFlip) != 1 || gotFlip[0].Value != "INV-2026A" {
		t.Fatalf("expected 180-deg Code 39 to decode 'INV-2026A', got %+v", gotFlip)
	}
}

func TestBarcodeCode128Decode(t *testing.T) {
	bg := [3]uint8{255, 255, 255}

	t.Run("StartB", func(t *testing.T) {
		img := makePaperCanvas(520, 160, bg)
		start, codes := encodeCode128SetB("GoPDF-128!")
		renderCode128SymbolsOnCanvas(img, start, codes, 40, 40, 2, 70)

		got := detectBarcodesContext(context.Background(), img, 612, 792)
		if len(got) != 1 || got[0].Format != "CODE-128" || got[0].Value != "GoPDF-128!" {
			t.Fatalf("expected CODE-128 'GoPDF-128!', got %+v", got)
		}
	})

	t.Run("StartA", func(t *testing.T) {
		img := makePaperCanvas(480, 160, bg)
		start, codes := encodeCode128SetA("DOC-42")
		renderCode128SymbolsOnCanvas(img, start, codes, 40, 40, 3, 70)

		got := detectBarcodesContext(context.Background(), img, 480, 160)
		if len(got) != 1 || got[0].Format != "CODE-128" || got[0].Value != "DOC-42" {
			t.Fatalf("expected CODE-128 'DOC-42', got %+v", got)
		}
	})

	t.Run("StartC", func(t *testing.T) {
		img := makePaperCanvas(480, 160, bg)
		start, codes := encodeCode128SetC("202604198812")
		renderCode128SymbolsOnCanvas(img, start, codes, 50, 40, 3, 70)

		got := detectBarcodesContext(context.Background(), img, 480, 160)
		if len(got) != 1 || got[0].Format != "CODE-128" || got[0].Value != "202604198812" {
			t.Fatalf("expected CODE-128 '202604198812', got %+v", got)
		}
	})

	t.Run("MixedCodeBandC", func(t *testing.T) {
		img := makePaperCanvas(520, 160, bg)
		// Start B "AB", then Code C (99), then "12", "34"
		codes := []int{int('A') - 32, int('B') - 32, 99, 12, 34}
		renderCode128SymbolsOnCanvas(img, 104, codes, 50, 40, 3, 70)

		got := detectBarcodesContext(context.Background(), img, 520, 160)
		if len(got) != 1 || got[0].Format != "CODE-128" || got[0].Value != "AB1234" {
			t.Fatalf("expected CODE-128 'AB1234', got %+v", got)
		}
	})
}

func TestBarcodeEAN13AndUPCADecode(t *testing.T) {
	bg := [3]uint8{255, 255, 255}

	t.Run("EAN13", func(t *testing.T) {
		for _, code := range []string{"4006381333931", "9780201379624", "5901234123457"} {
			img := makePaperCanvas(420, 160, bg)
			renderEAN13OnCanvas(img, code, 45, 35, 3, 80)

			got := detectBarcodesContext(context.Background(), img, 420, 160)
			if len(got) != 1 || got[0].Format != "EAN-13" || got[0].Value != code {
				t.Fatalf("expected EAN-13 %q, got %+v", code, got)
			}
		}
	})

	t.Run("UPCA", func(t *testing.T) {
		img := makePaperCanvas(420, 160, bg)
		// UPC-A 036000291452 encoded as EAN-13 with leading 0 (LLLLLL parity).
		renderEAN13OnCanvas(img, "0036000291452", 45, 35, 3, 80)

		got := detectBarcodesContext(context.Background(), img, 420, 160)
		if len(got) != 1 || got[0].Format != "UPC-A" || got[0].Value != "036000291452" {
			t.Fatalf("expected UPC-A '036000291452', got %+v", got)
		}
	})

	t.Run("InvalidChecksumRejected", func(t *testing.T) {
		img := makePaperCanvas(420, 160, bg)
		// Flip last check digit (1 -> 2) so Mod-10 fails.
		renderEAN13OnCanvas(img, "4006381333932", 45, 35, 3, 80)

		got := detectBarcodesContext(context.Background(), img, 420, 160)
		for _, bc := range got {
			if bc.Format == "EAN-13" || bc.Format == "UPC-A" {
				t.Fatalf("expected invalid EAN-13 checksum to be rejected, got %+v", bc)
			}
		}
	})
}

func TestBarcodeZBarXMLAndDeduplication(t *testing.T) {
	xmlData := []byte(`<?xml version="1.0"?>
<barcodes xmlns='http://zbar.sourceforge.net/2008/barcode'>
  <source href='page.png'>
    <index num='0'>
      <symbol type='QR-Code' quality='1'><polygon points='10,20 110,20 110,120 10,120'/><data>https://example.org/doc</data></symbol>
      <symbol type='EAN-13' quality='1'><polygon points='200,50 380,50 380,120 200,120'/><data>4006381333931</data></symbol>
      <symbol type='PDF417' quality='1'><polygon points='50,200 300,200 300,260 50,260'/><data>EXTRA-2D</data></symbol>
    </index>
  </source>
</barcodes>`)
	parsed := parseZBarXMLOutput(xmlData, 400, 300, 1.5, 2.0)
	if len(parsed) != 3 {
		t.Fatalf("expected 3 parsed zbar symbols, got %d", len(parsed))
	}
	if parsed[0].Format != "QR" || parsed[0].Value != "https://example.org/doc" {
		t.Fatalf("unexpected QR parse: %+v", parsed[0])
	}
	if parsed[0].X != 15 || parsed[0].Y != 40 || parsed[0].W != 150 || parsed[0].H != 200 {
		t.Fatalf("unexpected scaled bbox: %+v", parsed[0])
	}

	merged := dedupeBarcodes(append([]ConvertedBarcode{
		{Format: "QR", Value: "https://example.org/doc", Confidence: 0.98},
		{Format: "EAN-13", Value: "4006381333931", Confidence: 0.97},
		{Format: "UPC-A", Value: "036000291452", Confidence: 0.97},
		{Format: "EAN-13", Value: "0036000291452", Confidence: 0.90},
	}, parsed...))
	if len(merged) != 4 {
		t.Fatalf("expected 4 unique barcodes after dedupe, got %d: %+v", len(merged), merged)
	}
}

// ============================================================================
// Tests: Pure-Go QR Code Detection, Decoding & Reed-Solomon Error Correction
// ============================================================================

func TestQRCodeDecodeVersionsModesAndECC(t *testing.T) {
	bg := [3]uint8{255, 255, 255}

	cases := []struct {
		name    string
		ver     int
		ec      int // 0=L, 1=M, 2=Q, 3=H
		mask    int
		mode    string
		payload string
	}{
		{"V1_Byte_L_Mask0", 1, 0, 0, "byte", "Hello, GoPDF!"},
		{"V1_Numeric_M_Mask3", 1, 1, 3, "numeric", "01234567890123456789"},
		{"V2_Alnum_Q_Mask5", 2, 2, 5, "alnum", "HTTPS://EXAMPLE.COM/INV-2026"},
		{"V3_Byte_H_Mask2", 3, 3, 2, "byte", "Multi-block QR V3 H!"},
		{"V4_Byte_M_Mask6", 4, 1, 6, "byte", "Version 4 QR code with 2 RS blocks and alignment pattern."},
		{"V5_Byte_Q_Mask4", 5, 2, 4, "byte", "Version 5 Q uses mixed group-1 and group-2 RS blocks!"},
		{"V6_Byte_M_Mask7", 6, 1, 7, "byte", "Version 6 (41x41) full pure-Go QR decode with 4 interleaved RS blocks!"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			grid, dim := buildSyntheticQRMatrix(tc.ver, tc.ec, tc.mask, tc.mode, tc.payload)
			modPx := 5
			margin := 30
			canvasSize := dim*modPx + margin*2
			img := makePaperCanvas(canvasSize, canvasSize, bg)
			renderQRMatrixOnCanvas(img, grid, dim, margin, margin, modPx)

			got := detectBarcodesContext(context.Background(), img, float64(canvasSize), float64(canvasSize))
			if len(got) != 1 || got[0].Format != "QR" || got[0].Value != tc.payload {
				t.Fatalf("expected QR %q, got %+v", tc.payload, got)
			}
		})
	}

	t.Run("ReedSolomonErrorCorrection", func(t *testing.T) {
		// Generate V2 Level Q (ecPerBlock=22 -> can correct up to 11 byte errors!),
		// intentionally corrupt 4 distinct data modules on the matrix, and verify exact decode.
		payload := "RS-CORRECTED-OK"
		grid, dim := buildSyntheticQRMatrix(2, 2, 1, "byte", payload)
		corrupted := 0
		for r := 10; r < dim-1 && corrupted < 4; r += 3 {
			c := dim - 2
			if !qrIsFunctionModule(2, dim, r, c) {
				grid[r*dim+c] ^= 1
				corrupted++
			}
		}
		if corrupted != 4 {
			t.Fatalf("failed to inject 4 module errors")
		}
		img := makePaperCanvas(260, 260, bg)
		renderQRMatrixOnCanvas(img, grid, dim, 35, 35, 6)

		got := detectBarcodesContext(context.Background(), img, 260, 260)
		if len(got) != 1 || got[0].Format != "QR" || got[0].Value != payload {
			t.Fatalf("expected RS-corrected QR %q, got %+v", payload, got)
		}
	})

	t.Run("Rotated90AndCompositePage", func(t *testing.T) {
		// Single page containing BOTH a 90-degree rotated QR code AND a Code 128 barcode + text!
		img := makePaperCanvas(640, 480, bg)
		drawSyntheticTextLine(img, 30, 580, 40, 14, color.NRGBA{20, 20, 20, 255})

		// Code 128 in upper-middle band.
		start, codes := encodeCode128SetB("SHIP-9001")
		renderCode128SymbolsOnCanvas(img, start, codes, 60, 95, 2, 65)

		// QR code rotated 90 degrees in lower-right area.
		grid, dim := buildSyntheticQRMatrix(1, 1, 2, "byte", "ROT90-QR")
		qrSmall := makePaperCanvas(dim*5+20, dim*5+20, bg)
		renderQRMatrixOnCanvas(qrSmall, grid, dim, 10, 10, 5)
		qrRot := rotate90(qrSmall, 90)
		for y := 0; y < qrRot.Bounds().Dy(); y++ {
			for x := 0; x < qrRot.Bounds().Dx(); x++ {
				img.SetNRGBA(380+x, 220+y, qrRot.NRGBAAt(x, y))
			}
		}

		got := detectBarcodesContext(context.Background(), img, 612, 792)
		found128, foundQR := false, false
		for _, bc := range got {
			if bc.Format == "CODE-128" && bc.Value == "SHIP-9001" {
				found128 = true
			}
			if bc.Format == "QR" && bc.Value == "ROT90-QR" {
				foundQR = true
			}
		}
		if !found128 || !foundQR {
			t.Fatalf("expected both CODE-128 and 90-deg QR on composite page, got %+v", got)
		}
	})

	t.Run("CanceledContextReturnsEmpty", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		img := makePaperCanvas(200, 200, bg)
		if got := detectBarcodesContext(ctx, img, 200, 200); len(got) != 0 {
			t.Fatalf("expected empty result on canceled ctx, got %+v", got)
		}
	})
}

// ============================================================================
// Tests: Math Formula Detection, Unicode-to-LaTeX & Local Math OCR Bridge
// ============================================================================

func TestMathFormulaDetection(t *testing.T) {
	bg := [3]uint8{255, 255, 255}
	img := makePaperCanvas(600, 800, bg)

	// Draw a stacked fraction in the image at PDF rect (100, 400, 160, 60) ->
	// pixels match 1:1 since pageW=600, pageH=800.
	// Numerator ink at y=408..422, fraction bar at y=429..431 (len=80), denominator ink at y=437..452.
	drawBlackBar(img, 145, 408, 12, 14) // numerator glyph 1
	drawBlackBar(img, 165, 408, 12, 14) // numerator glyph 2
	drawBlackBar(img, 185, 408, 12, 14) // numerator glyph 3
	drawBlackBar(img, 130, 429, 90, 3)  // horizontal fraction bar
	drawBlackBar(img, 155, 438, 12, 14) // denominator glyph 1
	drawBlackBar(img, 175, 438, 12, 14) // denominator glyph 2

	blocks := []ConvertedBlock{
		{
			Role: "P",
			Text: "This is an ordinary introductory paragraph explaining the experimental apparatus and measurement protocol.",
			X:    50, Y: 50, W: 500, H: 40, Align: "left", Lines: 2,
		},
		{
			Role: "P",
			Text: "Total = $120.50",
			X:    50, Y: 100, W: 140, H: 18, Align: "left", Lines: 1,
		},
		{
			Role: "P",
			Text: "∫₀^∞ e^(-x²) dx = √π / 2   (1)",
			X:    120, Y: 150, W: 360, H: 28, Align: "center", Lines: 1,
		},
		{
			Role: "P",
			Text: "f(x) = ∑ α_i x² + β (2.3)",
			X:    120, Y: 220, W: 360, H: 28, Align: "center", Lines: 1,
		},
		{
			Role: "P",
			Text: "∀ ε > 0, ∃ δ > 0 ⇒ |f(x) − L| < ε",
			X:    90, Y: 290, W: 400, H: 24, Align: "left", Lines: 1,
		},
		{
			Role: "P",
			Text: "a + b c", // garbled OCR text over the stacked fraction bar drawn in img!
			X:    100, Y: 400, W: 160, H: 60, Align: "center", Lines: 2,
		},
		{
			Role: "Artifact",
			Text: "∑ Page 1",
			X:    250, Y: 770, W: 100, H: 14, Align: "center", Lines: 1,
		},
	}

	got := detectMathFormulasContext(context.Background(), img, blocks, 600, 800, "")
	if len(got) != 4 {
		t.Fatalf("expected 4 math formulas (integral, f(x), epsilon-delta, stacked fraction), got %d: %+v", len(got), got)
	}

	// Verify integral Unicode -> LaTeX normalization + \tag{1}.
	if !got[0].Display || !strings.Contains(got[0].LaTeX, `\int`) ||
		!strings.Contains(got[0].LaTeX, `\infty`) ||
		!strings.Contains(got[0].LaTeX, `\sqrt{\pi}`) ||
		!strings.Contains(got[0].LaTeX, `\tag{1}`) {
		t.Fatalf("unexpected integral LaTeX: %+v", got[0])
	}

	// Verify algebraic f(x) + Greek + superscript + \tag{2.3}.
	if !got[1].Display || !strings.Contains(got[1].LaTeX, `\sum`) ||
		!strings.Contains(got[1].LaTeX, `\alpha`) ||
		!strings.Contains(got[1].LaTeX, `^{2}`) ||
		!strings.Contains(got[1].LaTeX, `\tag{2.3}`) {
		t.Fatalf("unexpected f(x) LaTeX: %+v", got[1])
	}

	// Verify quantifier logic formula.
	if !strings.Contains(got[2].LaTeX, `\forall`) || !strings.Contains(got[2].LaTeX, `\exists`) || !strings.Contains(got[2].LaTeX, `\Rightarrow`) {
		t.Fatalf("unexpected quantifier LaTeX: %+v", got[2])
	}

	// Verify stacked fraction-bar heuristic caught the 4th formula.
	if !got[3].Display || got[3].Text != "a + b c" {
		t.Fatalf("expected stacked fraction block detected, got %+v", got[3])
	}
}

func TestMathFormulaLocalOCRCmd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock test runs on unix")
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "mock-math-ocr.sh")
	markerPath := filepath.Join(dir, "captured.png")
	script := "#!/bin/sh\ncp \"$1\" \"" + markerPath + "\"\nprintf '\\\\frac{a + b}{c}\\n'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	img := makePaperCanvas(400, 300, [3]uint8{255, 255, 255})
	drawBlackBar(img, 100, 100, 120, 4)

	blocks := []ConvertedBlock{
		{Role: "P", Text: "f(x) = ∫ x² dx (1)", X: 80, Y: 80, W: 200, H: 40, Align: "center", Lines: 1},
	}

	got := detectMathFormulasContext(context.Background(), img, blocks, 400, 300, scriptPath+" {image}")
	if len(got) != 1 {
		t.Fatalf("expected 1 formula, got %d", len(got))
	}
	if got[0].LaTeX != `\frac{a + b}{c}` {
		t.Fatalf("expected mock mathOCRCmd LaTeX %q, got %q", `\frac{a + b}{c}`, got[0].LaTeX)
	}
	// Verify the cropped temp file passed to the script was a valid PNG.
	f, err := os.Open(markerPath)
	if err != nil {
		t.Fatalf("mock mathOCRCmd did not receive image: %v", err)
	}
	defer f.Close()
	cfg, err := png.DecodeConfig(f)
	if err != nil {
		t.Fatalf("cropped math image was not valid PNG: %v", err)
	}
	if cfg.Width < 200 || cfg.Height < 40 {
		t.Fatalf("unexpected crop dimensions: %dx%d", cfg.Width, cfg.Height)
	}
}
