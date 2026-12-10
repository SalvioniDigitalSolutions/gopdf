package gopdf

import (
	"context"
	"image"
	"math"
	"math/big"
	"math/bits"
	"sort"
	"strings"
)

// Pure-Go extended 2D and 1D barcode decoders:
//   1. QR Code Versions 7..14 (with BCH(18,6) version info, Annex E multi-alignment
//      homography grid sampling, multi-block RS GF(256) deinterleaving, and
//      version-aware payload decoding; also supports V1..V6 cleanly).
//   2. DataMatrix ECC200 (10x10..52x52 square symbols including multi-region
//      32x32+ alignment crosses, ISO/IEC 16022 Utah placement + 4 corner cases,
//      GF(256) poly 0x12D RS ECC with Forney b=1, ASCII/C40/Text/Base256/X12/EDIFACT).
//   3. PDF417 (ISO/IEC 15438 start/stop, exact 929x3 cluster codeword tables,
//      row indicator validation, GF(929) RS check/correction, Text/Numeric/Byte).
//   4. 1D EAN-8, ITF / Interleaved 2 of 5 (4..24 even digits + ITF-14 checksum),
//      and Codabar (A/B/C/D start/stop).

// ============================================================================
// Unified Extended Entrypoint & Shared Grayscale Helper
// ============================================================================

func ensureExtGrayscale(img *image.NRGBA, gray []uint8) ([]uint8, int, int, bool) {
	if img == nil {
		return nil, 0, 0, false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 10 || h < 10 {
		return nil, 0, 0, false
	}
	if len(gray) == w*h {
		return gray, w, h, true
	}
	out := make([]uint8, w*h)
	minXOff := (b.Min.X - img.Rect.Min.X) * 4
	for y := 0; y < h; y++ {
		sRow := (b.Min.Y+y-img.Rect.Min.Y)*img.Stride + minXOff
		row := img.Pix[sRow : sRow+w*4]
		gRow := out[y*w : y*w+w]
		for x, o := 0, 0; x < w; x, o = x+1, o+4 {
			r, g, bl := row[o], row[o+1], row[o+2]
			if r == g && g == bl {
				gRow[x] = r
			} else {
				gRow[x] = uint8((299*int(r) + 587*int(g) + 114*int(bl) + 500) / 1000)
			}
		}
	}
	return out, w, h, true
}

func resolveExtPageScale(w, h int, pageW, pageH float64) (float64, float64) {
	if pageW <= 0 {
		pageW = float64(w)
	}
	if pageH <= 0 {
		pageH = float64(h)
	}
	return pageW / float64(w), pageH / float64(h)
}

// detectExtendedBarcodesWithGrayContext runs all 4 pure-Go extended barcode
// groups (QR V7..14, DataMatrix ECC200, PDF417, and 1D EAN-8/ITF/Codabar) and
// returns deduplicated results.
func detectExtendedBarcodesWithGrayContext(ctx context.Context, img *image.NRGBA, gray []uint8, pageW, pageH float64) []ConvertedBarcode {
	if img == nil || ctx.Err() != nil {
		return nil
	}
	gray, w, h, ok := ensureExtGrayscale(img, gray)
	if !ok {
		return nil
	}
	scaleX, scaleY := resolveExtPageScale(w, h, pageW, pageH)

	var out []ConvertedBarcode

	// 1. Extended QR Codes (Versions 7..14 with multi-alignment grid sampling).
	if ctx.Err() == nil && w >= 45 && h >= 45 {
		out = append(out, detectQRCodesExtended(ctx, gray, w, h, scaleX, scaleY)...)
	}

	// 2. DataMatrix ECC200.
	if ctx.Err() == nil {
		out = append(out, detectDataMatrixWithGrayContext(ctx, img, gray, pageW, pageH)...)
	}

	// 3. PDF417.
	if ctx.Err() == nil {
		out = append(out, detectPDF417WithGrayContext(ctx, img, gray, pageW, pageH)...)
	}

	// 4. Extended 1D barcodes (EAN-8, ITF / ITF-14, Codabar).
	if ctx.Err() == nil {
		out = append(out, detect1DBarcodesExtended(ctx, gray, w, h, scaleX, scaleY)...)
	}

	return dedupeBarcodes(out)
}

// ============================================================================
// 1. Extended Pure-Go QR Code Decoder (Versions 7..14, plus V1..V6 support)
// ============================================================================

// ISO/IEC 18004 Annex E alignment pattern center coordinates for Versions 1..20.
var qrAlignmentCoordTable = [21][]int{
	nil,             // V0 unused
	nil,             // V1 (21x21)
	{6, 18},         // V2 (25x25)
	{6, 22},         // V3 (29x29)
	{6, 26},         // V4 (33x33)
	{6, 30},         // V5 (37x37)
	{6, 34},         // V6 (41x41)
	{6, 22, 38},     // V7 (45x45)
	{6, 24, 42},     // V8 (49x49)
	{6, 26, 46},     // V9 (53x53)
	{6, 28, 50},     // V10 (57x57)
	{6, 30, 54},     // V11 (61x61)
	{6, 32, 58},     // V12 (65x65)
	{6, 34, 62},     // V13 (69x69)
	{6, 26, 46, 66}, // V14 (73x73)
	{6, 26, 48, 70}, // V15 (77x77)
	{6, 26, 50, 74}, // V16 (81x81)
	{6, 30, 54, 78}, // V17 (85x85)
	{6, 30, 56, 82}, // V18 (89x89)
	{6, 30, 58, 86}, // V19 (93x93)
	{6, 34, 62, 90}, // V20 (97x97)
}

// qrAlignmentCoords returns the ISO/IEC 18004 Annex E alignment pattern
// coordinates for the given QR version (V1..V40).
func qrAlignmentCoords(ver int) []int {
	if ver <= 1 || ver > 40 {
		return nil
	}
	if ver < len(qrAlignmentCoordTable) {
		src := qrAlignmentCoordTable[ver]
		cp := make([]int, len(src))
		copy(cp, src)
		return cp
	}
	// General ISO/IEC 18004 Annex E formula for V21..V40.
	numAlign := ver/7 + 2
	last := 4*ver + 10
	step := (last - 6 + numAlign - 2) / (numAlign - 1)
	if ver == 32 {
		step = 26
	} else if step%2 != 0 {
		step++
	}
	coords := make([]int, numAlign)
	coords[0] = 6
	for i := numAlign - 1; i >= 1; i-- {
		coords[i] = last - (numAlign-1-i)*step
	}
	return coords
}

// Precomputed BCH(18,6) QR version information codewords (generator 0x1F25) for
// Versions 7..40 per ISO/IEC 18004 Annex D.
var qrVersionInfoTable = func() [41]uint32 {
	var tab [41]uint32
	for ver := 7; ver <= 40; ver++ {
		d := uint32(ver) << 12
		rem := d
		for bit := 17; bit >= 12; bit-- {
			if (rem>>uint(bit))&1 != 0 {
				rem ^= 0x1F25 << uint(bit-12)
			}
		}
		tab[ver] = d | rem
	}
	return tab
}()

// decodeQRVersionInfo reads both the 6x3 top-right and 3x6 bottom-left version
// information blocks from a QR grid (dim >= 45) and decodes the version via
// BCH(18,6) (generator 0x1F25), allowing up to 3 bit errors per block.
func decodeQRVersionInfo(grid []uint8, dim int) (int, bool) {
	if dim < 45 || len(grid) < dim*dim {
		return 0, false
	}
	// Top-right 6x3 block: rows 0..5, cols (dim-11)..(dim-9), bit 0 at (0, dim-11).
	var vTR uint32
	for i := 0; i < 18; i++ {
		r := i / 3
		c := dim - 11 + (i % 3)
		if grid[r*dim+c] != 0 {
			vTR |= 1 << uint(i)
		}
	}
	// Bottom-left 3x6 block: rows (dim-11)..(dim-9), cols 0..5, bit 0 at (dim-11, 0).
	var vBL uint32
	for i := 0; i < 18; i++ {
		c := i / 3
		r := dim - 11 + (i % 3)
		if grid[r*dim+c] != 0 {
			vBL |= 1 << uint(i)
		}
	}

	dimVer := (dim - 17) / 4
	bestVer := 0
	bestDist := 4 // allow at most 3 bit errors
	for ver := 7; ver <= 40; ver++ {
		code := qrVersionInfoTable[ver]
		d1 := bits.OnesCount32(vTR ^ code)
		d2 := bits.OnesCount32(vBL ^ code)
		d := d1
		if d2 < d {
			d = d2
		}
		if d < bestDist || (d == bestDist && ver == dimVer && bestVer != 0) {
			bestDist = d
			bestVer = ver
		}
	}
	if bestVer == 0 {
		return 0, false
	}
	return bestVer, true
}

// qrIsFunctionModuleExtended reports whether module (r, c) in a QR grid of
// version ver (V1..V40) belongs to a finder, separator, format strip, timing
// pattern, alignment pattern, or (for V >= 7) either version info block.
func qrIsFunctionModuleExtended(ver, dim, r, c int) bool {
	// Top-left finder + separator + format strip.
	if r < 9 && c < 9 {
		return true
	}
	// Top-right finder + separator + format row.
	if r < 9 && c >= dim-8 {
		return true
	}
	// Bottom-left finder + separator + dark module + format col.
	if r >= dim-8 && c < 9 {
		return true
	}
	// Timing patterns.
	if r == 6 || c == 6 {
		return true
	}
	// Version info blocks (6x3 top-right and 3x6 bottom-left) for V >= 7.
	if ver >= 7 {
		if r < 6 && c >= dim-11 && c <= dim-9 {
			return true
		}
		if c < 6 && r >= dim-11 && r <= dim-9 {
			return true
		}
	}
	// Alignment patterns (5x5 centered at each non-finder-overlapping pair).
	if ver >= 2 {
		var coords []int
		if ver < len(qrAlignmentCoordTable) {
			coords = qrAlignmentCoordTable[ver]
		} else {
			coords = qrAlignmentCoords(ver)
		}
		last := len(coords) - 1
		for i, ar := range coords {
			if r < ar-2 || r > ar+2 {
				continue
			}
			for j, ac := range coords {
				if (i == 0 && j == 0) || (i == 0 && j == last) || (i == last && j == 0) {
					continue
				}
				if c >= ac-2 && c <= ac+2 {
					return true
				}
			}
		}
	}
	return false
}

// Exact ISO/IEC 18004 Table 9 Reed-Solomon block geometries for Versions 7..14
// across EC levels [0=L, 1=M, 2=Q, 3=H].
var qrECSpecsV7To14 = [15][4]qrECSpec{
	// 0..6 filled by helper from qrECSpecs
	7: {
		// Version 7 (196 total codewords)
		{ecPerBlock: 20, g1Blocks: 2, g1Data: 78},
		{ecPerBlock: 18, g1Blocks: 4, g1Data: 31},
		{ecPerBlock: 18, g1Blocks: 2, g1Data: 14, g2Blocks: 4, g2Data: 15},
		{ecPerBlock: 26, g1Blocks: 4, g1Data: 13, g2Blocks: 1, g2Data: 14},
	},
	8: {
		// Version 8 (242 total codewords)
		{ecPerBlock: 24, g1Blocks: 2, g1Data: 97},
		{ecPerBlock: 22, g1Blocks: 2, g1Data: 38, g2Blocks: 2, g2Data: 39},
		{ecPerBlock: 22, g1Blocks: 4, g1Data: 18, g2Blocks: 2, g2Data: 19},
		{ecPerBlock: 26, g1Blocks: 4, g1Data: 14, g2Blocks: 2, g2Data: 15},
	},
	9: {
		// Version 9 (292 total codewords)
		{ecPerBlock: 30, g1Blocks: 2, g1Data: 116},
		{ecPerBlock: 22, g1Blocks: 3, g1Data: 36, g2Blocks: 2, g2Data: 37},
		{ecPerBlock: 20, g1Blocks: 4, g1Data: 16, g2Blocks: 4, g2Data: 17},
		{ecPerBlock: 24, g1Blocks: 4, g1Data: 12, g2Blocks: 4, g2Data: 13},
	},
	10: {
		// Version 10 (346 total codewords)
		{ecPerBlock: 18, g1Blocks: 2, g1Data: 68, g2Blocks: 2, g2Data: 69},
		{ecPerBlock: 26, g1Blocks: 4, g1Data: 43, g2Blocks: 1, g2Data: 44},
		{ecPerBlock: 24, g1Blocks: 6, g1Data: 19, g2Blocks: 2, g2Data: 20},
		{ecPerBlock: 28, g1Blocks: 6, g1Data: 15, g2Blocks: 2, g2Data: 16},
	},
	11: {
		// Version 11 (404 total codewords)
		{ecPerBlock: 20, g1Blocks: 4, g1Data: 81},
		{ecPerBlock: 30, g1Blocks: 1, g1Data: 50, g2Blocks: 4, g2Data: 51},
		{ecPerBlock: 28, g1Blocks: 4, g1Data: 22, g2Blocks: 4, g2Data: 23},
		{ecPerBlock: 24, g1Blocks: 3, g1Data: 12, g2Blocks: 8, g2Data: 13},
	},
	12: {
		// Version 12 (466 total codewords)
		{ecPerBlock: 24, g1Blocks: 2, g1Data: 92, g2Blocks: 2, g2Data: 93},
		{ecPerBlock: 22, g1Blocks: 6, g1Data: 36, g2Blocks: 2, g2Data: 37},
		{ecPerBlock: 26, g1Blocks: 4, g1Data: 20, g2Blocks: 6, g2Data: 21},
		{ecPerBlock: 28, g1Blocks: 7, g1Data: 14, g2Blocks: 4, g2Data: 15},
	},
	13: {
		// Version 13 (532 total codewords)
		{ecPerBlock: 26, g1Blocks: 4, g1Data: 107},
		{ecPerBlock: 22, g1Blocks: 8, g1Data: 37, g2Blocks: 1, g2Data: 38},
		{ecPerBlock: 24, g1Blocks: 8, g1Data: 20, g2Blocks: 4, g2Data: 21},
		{ecPerBlock: 22, g1Blocks: 12, g1Data: 11, g2Blocks: 4, g2Data: 12},
	},
	14: {
		// Version 14 (581 total codewords)
		{ecPerBlock: 30, g1Blocks: 3, g1Data: 115, g2Blocks: 1, g2Data: 116},
		{ecPerBlock: 24, g1Blocks: 4, g1Data: 40, g2Blocks: 5, g2Data: 41},
		{ecPerBlock: 20, g1Blocks: 11, g1Data: 16, g2Blocks: 5, g2Data: 17},
		{ecPerBlock: 24, g1Blocks: 11, g1Data: 12, g2Blocks: 5, g2Data: 13},
	},
}

func qrECSpecForVersion(ver, ecLevel int) (qrECSpec, bool) {
	if ecLevel < 0 || ecLevel > 3 || ver < 1 || ver > 14 {
		return qrECSpec{}, false
	}
	if ver <= 6 {
		return qrECSpecs[ver][ecLevel], true
	}
	return qrECSpecsV7To14[ver][ecLevel], true
}

func qrCharCountBits(ver, mode int) int {
	switch mode {
	case 1: // Numeric
		if ver <= 9 {
			return 10
		}
		if ver <= 26 {
			return 12
		}
		return 14
	case 2: // Alphanumeric
		if ver <= 9 {
			return 9
		}
		if ver <= 26 {
			return 11
		}
		return 13
	case 4: // Byte
		if ver <= 9 {
			return 8
		}
		return 16
	default:
		return 0
	}
}

// decodeQRDataPayloadVersioned decodes a QR data codeword stream with
// version-aware character count indicator widths (V1..V9 vs V10..V26 vs V27+).
func decodeQRDataPayloadVersioned(data []byte, ver int) (string, bool) {
	bs := &qrBitStream{data: data}
	var out strings.Builder
	decodedAny := false

	for bs.remaining() >= 4 {
		mode, ok := bs.readBits(4)
		if !ok || mode == 0 {
			break // Terminator
		}
		switch mode {
		case 1: // Numeric
			count, ok := bs.readBits(qrCharCountBits(ver, 1))
			if !ok {
				return "", false
			}
			for count >= 3 {
				v, ok := bs.readBits(10)
				if !ok || v >= 1000 {
					return "", false
				}
				out.WriteByte(byte('0' + v/100))
				out.WriteByte(byte('0' + (v/10)%10))
				out.WriteByte(byte('0' + v%10))
				count -= 3
			}
			if count == 2 {
				v, ok := bs.readBits(7)
				if !ok || v >= 100 {
					return "", false
				}
				out.WriteByte(byte('0' + v/10))
				out.WriteByte(byte('0' + v%10))
			} else if count == 1 {
				v, ok := bs.readBits(4)
				if !ok || v >= 10 {
					return "", false
				}
				out.WriteByte(byte('0' + v))
			}
			decodedAny = true

		case 2: // Alphanumeric
			count, ok := bs.readBits(qrCharCountBits(ver, 2))
			if !ok {
				return "", false
			}
			for count >= 2 {
				v, ok := bs.readBits(11)
				if !ok || v >= 45*45 {
					return "", false
				}
				out.WriteByte(qrAlnumAlphabet[v/45])
				out.WriteByte(qrAlnumAlphabet[v%45])
				count -= 2
			}
			if count == 1 {
				v, ok := bs.readBits(6)
				if !ok || v >= 45 {
					return "", false
				}
				out.WriteByte(qrAlnumAlphabet[v])
			}
			decodedAny = true

		case 3: // Structured Append (16-bit header)
			if _, ok := bs.readBits(16); !ok {
				return "", false
			}

		case 4: // Byte
			count, ok := bs.readBits(qrCharCountBits(ver, 4))
			if !ok {
				return "", false
			}
			for i := 0; i < count; i++ {
				v, ok := bs.readBits(8)
				if !ok {
					return "", false
				}
				out.WriteByte(byte(v))
			}
			decodedAny = true

		case 5: // FNC1 first position (no extra payload bits)

		case 7: // ECI assignment
			first, ok := bs.readBits(8)
			if !ok {
				return "", false
			}
			if first&0x80 != 0 {
				if first&0x40 == 0 {
					if _, ok := bs.readBits(8); !ok {
						return "", false
					}
				} else if first&0x20 == 0 {
					if _, ok := bs.readBits(16); !ok {
						return "", false
					}
				} else {
					return "", false
				}
			}

		case 9: // FNC1 second position (8-bit application indicator per ISO/IEC 18004)
			if _, ok := bs.readBits(8); !ok {
				return "", false
			}

		default:
			return "", false
		}
	}
	if !decodedAny || out.Len() == 0 {
		return "", false
	}
	return out.String(), true
}

// decodeQRGridExtended decodes a sampled QR module grid for Versions 1..14
// (including V7..V14 multi-block RS deinterleaving, alignment & version-info
// function-module exclusion, and version-aware payload decoding).
func decodeQRGridExtended(grid []uint8, ver int) (string, bool) {
	if ver == 0 && len(grid) > 0 {
		dim := int(math.Round(math.Sqrt(float64(len(grid)))))
		if dim*dim == len(grid) && dim >= 21 && (dim-17)%4 == 0 {
			ver = (dim - 17) / 4
		}
	}
	if ver < 1 || ver > 14 {
		return "", false
	}
	dim := 17 + 4*ver
	if len(grid) != dim*dim {
		return "", false
	}
	ecLevel, maskID, ok := decodeQRFormatInfo(grid, dim)
	if !ok {
		return "", false
	}
	spec, ok := qrECSpecForVersion(ver, ecLevel)
	if !ok {
		return "", false
	}

	totalCW := spec.g1Blocks*(spec.g1Data+spec.ecPerBlock) + spec.g2Blocks*(spec.g2Data+spec.ecPerBlock)
	rawCW := make([]byte, 0, totalCW)
	var curByte byte
	bitCount := 0
	upward := true
	for col := dim - 1; col >= 0; col -= 2 {
		if col == 6 {
			col = 5 // skip vertical timing column
		}
		for step := 0; step < dim; step++ {
			r := step
			if upward {
				r = dim - 1 - step
			}
			for dc := 0; dc < 2; dc++ {
				c := col - dc
				if c < 0 || qrIsFunctionModuleExtended(ver, dim, r, c) {
					continue
				}
				bit := (grid[r*dim+c] & 1) ^ qrMaskBit(maskID, r, c)
				curByte = (curByte << 1) | bit
				bitCount++
				if bitCount == 8 {
					rawCW = append(rawCW, curByte)
					curByte = 0
					bitCount = 0
					if len(rawCW) == totalCW {
						goto extracted
					}
				}
			}
		}
		upward = !upward
	}
extracted:
	if len(rawCW) < totalCW {
		return "", false
	}

	// De-interleave raw codewords into group-1 and group-2 RS blocks.
	nBlocks := spec.g1Blocks + spec.g2Blocks
	blocks := make([][]byte, nBlocks)
	dataLens := make([]int, nBlocks)
	for bi := 0; bi < spec.g1Blocks; bi++ {
		dataLens[bi] = spec.g1Data
		blocks[bi] = make([]byte, spec.g1Data+spec.ecPerBlock)
	}
	for bi := 0; bi < spec.g2Blocks; bi++ {
		idx := spec.g1Blocks + bi
		dataLens[idx] = spec.g2Data
		blocks[idx] = make([]byte, spec.g2Data+spec.ecPerBlock)
	}
	maxData := spec.g1Data
	if spec.g2Data > maxData {
		maxData = spec.g2Data
	}
	pos := 0
	for di := 0; di < maxData; di++ {
		for bi := 0; bi < nBlocks; bi++ {
			if di < dataLens[bi] {
				blocks[bi][di] = rawCW[pos]
				pos++
			}
		}
	}
	for ei := 0; ei < spec.ecPerBlock; ei++ {
		for bi := 0; bi < nBlocks; bi++ {
			blocks[bi][dataLens[bi]+ei] = rawCW[pos]
			pos++
		}
	}

	dataBytes := make([]byte, 0, totalCW)
	for bi := 0; bi < nBlocks; bi++ {
		if !rsCorrectGF256Limit(blocks[bi], spec.ecPerBlock, qrMaxCorrectableErrors(ver, ecLevel, spec.ecPerBlock)) {
			return "", false
		}
		dataBytes = append(dataBytes, blocks[bi][:dataLens[bi]]...)
	}

	return decodeQRDataPayloadVersioned(dataBytes, ver)
}

// --- Multi-Alignment Finder Grid Sampling for QR V7..V14 ---

func detectQRCodesExtended(ctx context.Context, gray []uint8, w, h int, scaleX, scaleY float64) []ConvertedBarcode {
	if w < 45 || h < 45 || ctx.Err() != nil {
		return nil
	}
	if w >= 900 && h >= 900 {
		cw, ch := w/2, h/2
		coarseBin := binarizeForQRCoarse2x(gray, w, h, cw, ch)
		if coarseBin == nil || ctx.Err() != nil {
			return nil
		}
		coarseFinders := findQRFinders(coarseBin, cw, ch)
		if len(coarseFinders) >= 3 {
			refined := make([]qrFinder, 0, len(coarseFinders))
			for _, f := range coarseFinders {
				scaled := qrFinder{
					x:     f.x*2.0 - 0.5,
					y:     f.y*2.0 - 0.5,
					mod:   f.mod * 2.0,
					count: f.count,
				}
				if rf, ok := refineQRFinderFullRes(gray, w, h, scaled); ok {
					refined = append(refined, rf)
				} else {
					refined = append(refined, scaled)
				}
			}
			if out := decodeQRExtFromFinders(ctx, gray, w, h, refined, scaleX, scaleY); len(out) > 0 {
				return out
			}
		}
		// Only fall back to full-res if at least one candidate finder appeared
		// at 2x coarse scale (avoids full-res binarization on blank/text pages).
		if len(coarseFinders) == 0 || ctx.Err() != nil {
			return nil
		}
	}
	bin := binarizeForQR(gray, w, h)
	if bin == nil || ctx.Err() != nil {
		return nil
	}
	finders := findQRFinders(bin, w, h)
	if len(finders) < 3 {
		return nil
	}
	return decodeQRExtFromFinders(ctx, gray, w, h, finders, scaleX, scaleY)
}

func decodeQRExtFromFinders(ctx context.Context, gray []uint8, w, h int, finders []qrFinder, scaleX, scaleY float64) []ConvertedBarcode {
	sort.Slice(finders, func(i, j int) bool {
		return finders[i].count > finders[j].count
	})
	if len(finders) > 24 {
		finders = finders[:24]
	}

	var out []ConvertedBarcode
	used := make([]bool, len(finders))

	for i := 0; i < len(finders); i++ {
		if used[i] || ctx.Err() != nil {
			continue
		}
		for j := i + 1; j < len(finders); j++ {
			if used[j] {
				continue
			}
			for k := j + 1; k < len(finders); k++ {
				if used[k] || ctx.Err() != nil {
					continue
				}
				tl, tr, bl, ok := orientQRTriple(finders[i], finders[j], finders[k])
				if !ok {
					continue
				}
				val, dim, decOK := sampleAndDecodeQRExtended(gray, w, h, tl, tr, bl)
				if !decOK {
					continue
				}
				used[i], used[j], used[k] = true, true, true
				minX, minY, maxX, maxY := qrOuterBBox(tl, tr, bl, dim, w, h)
				out = append(out, ConvertedBarcode{
					Format:     "QR",
					Value:      val,
					X:          minX * scaleX,
					Y:          minY * scaleY,
					W:          math.Max(0, maxX-minX) * scaleX,
					H:          math.Max(0, maxY-minY) * scaleY,
					Confidence: 0.98,
				})
				goto nextExtI
			}
		}
	nextExtI:
	}
	return out
}

type qrAnchor struct {
	mx, my float64 // module center coordinates (c+0.5, r+0.5)
	ix, iy float64 // detected image pixel coordinates
}

func sampleAndDecodeQRExtended(gray []uint8, w, h int, tl, tr, bl qrFinder) (string, int, bool) {
	avgMod := (tl.mod + tr.mod + bl.mod) / 3.0
	leg1 := math.Hypot(tr.x-tl.x, tr.y-tl.y)
	leg2 := math.Hypot(bl.x-tl.x, bl.y-tl.y)
	estDim := int(math.Round(((leg1+leg2)*0.5)/avgMod)) + 7
	estVer := (estDim - 17 + 2) / 4
	if estVer < 6 || estVer > 16 {
		return "", 0, false
	}

	// Compute luminance threshold from the 3 finder neighborhoods.
	minLum, maxLum := uint8(255), uint8(0)
	sampleFinderLum := func(f qrFinder) {
		r := int(math.Ceil(f.mod * 3.5))
		x0, x1 := max(0, int(f.x)-r), min(w-1, int(f.x)+r)
		y0, y1 := max(0, int(f.y)-r), min(h-1, int(f.y)+r)
		for y := y0; y <= y1; y++ {
			row := y * w
			for x := x0; x <= x1; x++ {
				v := gray[row+x]
				if v < minLum {
					minLum = v
				}
				if v > maxLum {
					maxLum = v
				}
			}
		}
	}
	sampleFinderLum(tl)
	sampleFinderLum(tr)
	sampleFinderLum(bl)
	if int(maxLum)-int(minLum) < 30 {
		return "", 0, false
	}
	thresh := float64(int(minLum)+int(maxLum)) * 0.5

	// Candidate versions in V7..V14 centered on estVer.
	tried := make(map[int]bool, 8)
	queue := make([]int, 0, 8)
	enqueue := func(v int) {
		if v >= 7 && v <= 14 && !tried[v] {
			tried[v] = true
			queue = append(queue, v)
		}
	}
	enqueue(estVer)
	enqueue(estVer - 1)
	enqueue(estVer + 1)
	enqueue(estVer - 2)
	enqueue(estVer + 2)

	for qi := 0; qi < len(queue); qi++ {
		ver := queue[qi]
		dim := 17 + 4*ver

		// 1. Multi-alignment guided perspective + local anchor grid sampling.
		gridAligned := sampleQRGridMultiAlignment(gray, w, h, tl, tr, bl, ver, dim, avgMod, thresh)
		if vInfo, ok := decodeQRVersionInfo(gridAligned, dim); ok && vInfo >= 7 && vInfo <= 14 && !tried[vInfo] {
			tried[vInfo] = true
			queue = append(queue, vInfo)
		}
		if val, ok := decodeQRGridExtended(gridAligned, ver); ok {
			return val, dim, true
		}

		// 2. Fallback to direct affine sampling (exact on undistorted scans).
		gridAffine := sampleQRGrid(gray, w, h, tl, tr, bl, dim, avgMod, thresh)
		if vInfo, ok := decodeQRVersionInfo(gridAffine, dim); ok && vInfo >= 7 && vInfo <= 14 && !tried[vInfo] {
			tried[vInfo] = true
			queue = append(queue, vInfo)
		}
		if val, ok := decodeQRGridExtended(gridAffine, ver); ok {
			return val, dim, true
		}
	}
	return "", 0, false
}

// findQRAlignmentCenter searches locally around (predX, predY) for the 5x5
// QR alignment pattern (1:1:1:1:1 black-white-black-white-black in both axes).
func findQRAlignmentCenter(gray []uint8, w, h int, predX, predY, mod, thresh float64) (float64, float64, bool) {
	rad := int(math.Ceil(mod * 3.5))
	if rad < 5 {
		rad = 5
	}
	if rad > 48 {
		rad = 48
	}
	cx0 := int(math.Round(predX))
	cy0 := int(math.Round(predY))
	x0, x1 := max(0, cx0-rad), min(w-1, cx0+rad)
	y0, y1 := max(0, cy0-rad), min(h-1, cy0+rad)
	if x1-x0 < 5 || y1-y0 < 5 {
		return 0, 0, false
	}

	// Local luminance threshold if local patch has sufficient contrast.
	mn, mx := uint8(255), uint8(0)
	for y := y0; y <= y1; y++ {
		row := y * w
		for x := x0; x <= x1; x++ {
			v := gray[row+x]
			if v < mn {
				mn = v
			}
			if v > mx {
				mx = v
			}
		}
	}
	localT := thresh
	if int(mx)-int(mn) >= 35 {
		localT = float64(int(mn)+int(mx)) * 0.5
	}

	checkAlign3 := func(c [3]int) bool {
		// White(1) - Black(1) - White(1) inside the 5x5 alignment ring.
		tol := math.Max(0.8, mod*0.65)
		return math.Abs(float64(c[0])-mod) <= tol &&
			math.Abs(float64(c[1])-mod) <= tol &&
			math.Abs(float64(c[2])-mod) <= tol
	}

	bestX, bestY := 0.0, 0.0
	bestDist := 1e18
	found := false

	maxRun := max(4, int(math.Ceil(mod*2.2)))

	for y := y0; y <= y1; y++ {
		row := gray[y*w:]
		var st [3]int // W - B - W
		state := 0    // 0: waiting/counting W0, 1: counting B1, 2: counting W2
		for x := x0; x <= x1; x++ {
			isBlack := float64(row[x]) < localT
			switch state {
			case 0:
				if !isBlack {
					st[0]++
				} else if st[0] > 0 {
					state = 1
					st[1] = 1
				}
			case 1:
				if isBlack {
					st[1]++
				} else {
					state = 2
					st[2] = 1
				}
			case 2:
				if !isBlack {
					st[2]++
				} else {
					// Completed W-B-W bordered by B on right; verify outer B on left too.
					if checkAlign3(st) {
						centerX := float64(x-st[2]) - float64(st[1])*0.5
						px := int(math.Floor(centerX))
						// Verify left outer black run exists.
						leftBStart := x - st[2] - st[1] - st[0] - 1
						if leftBStart >= 0 && float64(row[leftBStart]) < localT && px >= 0 && px < w {
							// Cross-check vertical B-W-B-W-B centered at (px, y).
							if cy, ok := crossCheckQRAlignV(gray, w, h, px, y, mod, maxRun, localT); ok {
								d := math.Hypot(centerX-predX, cy-predY)
								if d < bestDist && d <= mod*2.8 {
									bestDist = d
									bestX = centerX
									bestY = cy
									found = true
								}
							}
						}
					}
					st[0] = st[2]
					st[1] = 1
					st[2] = 0
					state = 1
				}
			}
		}
	}
	return bestX, bestY, found
}

func crossCheckQRAlignV(gray []uint8, w, h, px, startY int, mod float64, maxRun int, thresh float64) (float64, bool) {
	if float64(gray[startY*w+px]) >= thresh {
		return 0, false
	}
	var c [5]int // B0 W1 B2 W3 B4
	y := startY
	for y >= 0 && float64(gray[y*w+px]) < thresh && c[2] <= maxRun {
		c[2]++
		y--
	}
	if y < 0 || c[2] > maxRun {
		return 0, false
	}
	for y >= 0 && float64(gray[y*w+px]) >= thresh && c[1] <= maxRun {
		c[1]++
		y--
	}
	if y < 0 || c[1] == 0 || c[1] > maxRun {
		return 0, false
	}
	for y >= 0 && float64(gray[y*w+px]) < thresh && c[0] <= maxRun {
		c[0]++
		y--
	}
	if c[0] == 0 || c[0] > maxRun {
		return 0, false
	}

	y = startY + 1
	for y < h && float64(gray[y*w+px]) < thresh && c[2] <= maxRun {
		c[2]++
		y++
	}
	if y >= h || c[2] > maxRun {
		return 0, false
	}
	for y < h && float64(gray[y*w+px]) >= thresh && c[3] <= maxRun {
		c[3]++
		y++
	}
	if y >= h || c[3] == 0 || c[3] > maxRun {
		return 0, false
	}
	for y < h && float64(gray[y*w+px]) < thresh && c[4] <= maxRun {
		c[4]++
		y++
	}
	if c[4] == 0 || c[4] > maxRun {
		return 0, false
	}

	tol := math.Max(0.85, mod*0.7)
	for i := 0; i < 5; i++ {
		if math.Abs(float64(c[i])-mod) > tol {
			return 0, false
		}
	}
	cy := float64(y-c[4]-c[3]) - float64(c[2])*0.5
	return cy, true
}

// solveHomography4 computes a 3x3 projective homography H mapping 4 source
// points (sx, sy) to 4 destination points (dx, dy).
func solveHomography4(src, dst [4][2]float64) ([9]float64, bool) {
	var a [8][9]float64
	for i := 0; i < 4; i++ {
		sx, sy := src[i][0], src[i][1]
		dx, dy := dst[i][0], dst[i][1]
		r1 := 2 * i
		a[r1] = [9]float64{sx, sy, 1, 0, 0, 0, -dx * sx, -dx * sy, dx}
		r2 := r1 + 1
		a[r2] = [9]float64{0, 0, 0, sx, sy, 1, -dy * sx, -dy * sy, dy}
	}
	// Gaussian elimination with partial pivoting.
	for col := 0; col < 8; col++ {
		piv := col
		best := math.Abs(a[col][col])
		for r := col + 1; r < 8; r++ {
			if v := math.Abs(a[r][col]); v > best {
				best = v
				piv = r
			}
		}
		if best < 1e-10 {
			return [9]float64{}, false
		}
		if piv != col {
			a[col], a[piv] = a[piv], a[col]
		}
		div := a[col][col]
		for c := col; c < 9; c++ {
			a[col][c] /= div
		}
		for r := 0; r < 8; r++ {
			if r == col {
				continue
			}
			f := a[r][col]
			if f == 0 {
				continue
			}
			for c := col; c < 9; c++ {
				a[r][c] -= f * a[col][c]
			}
		}
	}
	return [9]float64{
		a[0][8], a[1][8], a[2][8],
		a[3][8], a[4][8], a[5][8],
		a[6][8], a[7][8], 1.0,
	}, true
}

func applyHomography(h [9]float64, x, y float64) (float64, float64) {
	denom := h[6]*x + h[7]*y + h[8]
	if math.Abs(denom) < 1e-12 {
		return 0, 0
	}
	return (h[0]*x + h[1]*y + h[2]) / denom, (h[3]*x + h[4]*y + h[5]) / denom
}

// sampleQRGridMultiAlignment locates alignment patterns across a V7..V14 QR
// symbol, solves a projective homography anchored by the 3 finders + bottom-right
// alignment pattern, and applies inverse-distance weighted local residual
// correction from all detected interior alignment patterns.
func sampleQRGridMultiAlignment(gray []uint8, w, h int, tl, tr, bl qrFinder, ver, dim int, avgMod, thresh float64) []uint8 {
	span := float64(dim - 7)
	vxR, vyR := tr.x-tl.x, tr.y-tl.y
	vxD, vyD := bl.x-tl.x, bl.y-tl.y

	affineMap := func(mx, my float64) (float64, float64) {
		u := (mx - 3.5) / span
		v := (my - 3.5) / span
		return tl.x + u*vxR + v*vxD, tl.y + u*vyR + v*vyD
	}

	coords := qrAlignmentCoords(ver)
	last := len(coords) - 1
	var aligned []qrAnchor
	var brFound bool
	var brX, brY float64

	for i, ar := range coords {
		for j, ac := range coords {
			if (i == 0 && j == 0) || (i == 0 && j == last) || (i == last && j == 0) {
				continue
			}
			mx, my := float64(ac)+0.5, float64(ar)+0.5
			px, py := affineMap(mx, my)
			ax, ay, ok := findQRAlignmentCenter(gray, w, h, px, py, avgMod, thresh)
			if !ok {
				continue
			}
			aligned = append(aligned, qrAnchor{mx: mx, my: my, ix: ax, iy: ay})
			if i == last && j == last {
				brFound = true
				brX, brY = ax, ay
			}
		}
	}

	// Base transform: projective homography if bottom-right alignment was found,
	// otherwise affine transform from the 3 finders.
	useH := false
	var H [9]float64
	if brFound {
		src := [4][2]float64{
			{3.5, 3.5},
			{float64(dim) - 3.5, 3.5},
			{3.5, float64(dim) - 3.5},
			{float64(dim) - 6.5, float64(dim) - 6.5},
		}
		dst := [4][2]float64{
			{tl.x, tl.y},
			{tr.x, tr.y},
			{bl.x, bl.y},
			{brX, brY},
		}
		if hMat, ok := solveHomography4(src, dst); ok {
			H = hMat
			useH = true
		}
	}

	baseMap := func(mx, my float64) (float64, float64) {
		if useH {
			return applyHomography(H, mx, my)
		}
		return affineMap(mx, my)
	}

	// Build anchor residuals for smooth local correction (3 finders have 0 residual).
	type residualAnchor struct {
		mx, my, dx, dy float64
	}
	resAnchors := make([]residualAnchor, 0, 3+len(aligned))
	resAnchors = append(resAnchors,
		residualAnchor{mx: 3.5, my: 3.5},
		residualAnchor{mx: float64(dim) - 3.5, my: 3.5},
		residualAnchor{mx: 3.5, my: float64(dim) - 3.5},
	)
	maxResid := math.Max(1.5, avgMod*1.35)
	for _, a := range aligned {
		bx, by := baseMap(a.mx, a.my)
		dx, dy := a.ix-bx, a.iy-by
		if math.Hypot(dx, dy) <= maxResid {
			resAnchors = append(resAnchors, residualAnchor{mx: a.mx, my: a.my, dx: dx, dy: dy})
		}
	}
	useResidual := len(resAnchors) > 4

	grid := make([]uint8, dim*dim)
	sample3x3 := avgMod >= 2.8

	for r := 0; r < dim; r++ {
		my := float64(r) + 0.5
		for c := 0; c < dim; c++ {
			mx := float64(c) + 0.5
			fx, fy := baseMap(mx, my)
			if useResidual {
				var sumW, sumDX, sumDY float64
				for _, a := range resAnchors {
					d2 := (mx-a.mx)*(mx-a.mx) + (my-a.my)*(my-a.my)
					wt := 1.0 / (d2 + 16.0)
					sumW += wt
					sumDX += wt * a.dx
					sumDY += wt * a.dy
				}
				if sumW > 0 {
					fx += sumDX / sumW
					fy += sumDY / sumW
				}
			}
			px := int(math.Round(fx))
			py := int(math.Round(fy))
			if px < 0 || py < 0 || px >= w || py >= h {
				continue
			}
			var lum float64
			if sample3x3 && px > 0 && px < w-1 && py > 0 && py < h-1 {
				lum = (float64(gray[py*w+px])*4 +
					float64(gray[py*w+px-1]) + float64(gray[py*w+px+1]) +
					float64(gray[(py-1)*w+px]) + float64(gray[(py+1)*w+px])) / 8.0
			} else {
				lum = float64(gray[py*w+px])
			}
			if lum < thresh {
				grid[r*dim+c] = 1
			}
		}
	}
	return grid
}

// ============================================================================
// 2. Pure-Go DataMatrix ECC200 Detector & Decoder (ISO/IEC 16022)
// ============================================================================

type dmSpec struct {
	symSize  int // outer square size (10..52)
	regCount int // regions per side (1 for 10..26, 2 for 32..52)
	regData  int // data modules per region side
	dataCW   int // total data codewords
	ecCW     int // total error correction codewords
	blocks   int // interleaved RS blocks
}

// Exact ISO/IEC 16022 Table 7 geometry for square DataMatrix ECC200 symbols.
var dmSquareSpecs = []dmSpec{
	{symSize: 10, regCount: 1, regData: 8, dataCW: 3, ecCW: 5, blocks: 1},
	{symSize: 12, regCount: 1, regData: 10, dataCW: 5, ecCW: 7, blocks: 1},
	{symSize: 14, regCount: 1, regData: 12, dataCW: 8, ecCW: 10, blocks: 1},
	{symSize: 16, regCount: 1, regData: 14, dataCW: 12, ecCW: 12, blocks: 1},
	{symSize: 18, regCount: 1, regData: 16, dataCW: 18, ecCW: 14, blocks: 1},
	{symSize: 20, regCount: 1, regData: 18, dataCW: 22, ecCW: 18, blocks: 1},
	{symSize: 22, regCount: 1, regData: 20, dataCW: 30, ecCW: 20, blocks: 1},
	{symSize: 24, regCount: 1, regData: 22, dataCW: 36, ecCW: 24, blocks: 1},
	{symSize: 26, regCount: 1, regData: 24, dataCW: 44, ecCW: 28, blocks: 1},
	{symSize: 32, regCount: 2, regData: 14, dataCW: 62, ecCW: 36, blocks: 1},
	{symSize: 36, regCount: 2, regData: 16, dataCW: 86, ecCW: 42, blocks: 1},
	{symSize: 40, regCount: 2, regData: 18, dataCW: 114, ecCW: 48, blocks: 1},
	{symSize: 44, regCount: 2, regData: 20, dataCW: 144, ecCW: 56, blocks: 1},
	{symSize: 48, regCount: 2, regData: 22, dataCW: 174, ecCW: 68, blocks: 1},
	{symSize: 52, regCount: 2, regData: 24, dataCW: 204, ecCW: 84, blocks: 2},
}

func dmSpecBySize(symSize int) (dmSpec, bool) {
	for _, s := range dmSquareSpecs {
		if s.symSize == symSize {
			return s, true
		}
	}
	return dmSpec{}, false
}

// --- GF(256) Reed-Solomon for DataMatrix ECC200 (primitive polynomial 0x12D = 301) ---

var (
	dmGFExp [512]uint8
	dmGFLog [256]uint8
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		dmGFExp[i] = uint8(x)
		dmGFLog[x] = uint8(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x12D // x^8 + x^5 + x^3 + x^2 + 1 (301)
		}
	}
	for i := 255; i < 512; i++ {
		dmGFExp[i] = dmGFExp[i-255]
	}
}

func dmGFMul(a, b uint8) uint8 {
	if a == 0 || b == 0 {
		return 0
	}
	return dmGFExp[int(dmGFLog[a])+int(dmGFLog[b])]
}

func dmGFInv(a uint8) uint8 {
	if a == 0 {
		return 0
	}
	return dmGFExp[255-int(dmGFLog[a])]
}

func dmGFPolyEval(poly []uint8, x uint8) uint8 {
	y := uint8(0)
	for _, c := range poly {
		y = dmGFMul(y, x) ^ c
	}
	return y
}

// rsCorrectDataMatrixGF256 verifies syndromes and corrects up to ecLen/2 byte
// errors in place for a DataMatrix ECC200 RS block over GF(256) poly 0x12D with
// generator roots alpha^1 .. alpha^ecLen (Forney b=1: e_j = Omega(X^-1) / C'(X^-1)).
func rsCorrectDataMatrixGF256(msg []byte, ecLen int) bool {
	if ecLen <= 0 || len(msg) <= ecLen {
		return false
	}
	synd := make([]uint8, ecLen)
	hasErr := false
	for i := 0; i < ecLen; i++ {
		// Generator roots start at b=1: alpha^(i+1).
		s := dmGFPolyEval(msg, dmGFExp[i+1])
		synd[i] = s
		if s != 0 {
			hasErr = true
		}
	}
	if !hasErr {
		return true
	}

	// Berlekamp-Massey algorithm for error locator C(x).
	c := make([]uint8, ecLen+1)
	b := make([]uint8, ecLen+1)
	c[0] = 1
	b[0] = 1
	L := 0
	m := 1
	bb := uint8(1)
	for n := 0; n < ecLen; n++ {
		d := synd[n]
		for i := 1; i <= L; i++ {
			d ^= dmGFMul(c[i], synd[n-i])
		}
		if d == 0 {
			m++
			continue
		}
		t := append([]uint8(nil), c...)
		coef := dmGFMul(d, dmGFInv(bb))
		for i := m; i <= ecLen; i++ {
			c[i] ^= dmGFMul(coef, b[i-m])
		}
		if 2*L <= n {
			L = n + 1 - L
			b = t
			bb = d
			m = 1
		} else {
			m++
		}
	}
	if L == 0 || L > ecLen/2 {
		return false
	}

	// Chien search: locate positions where C(alpha^(-p)) == 0.
	N := len(msg)
	errPos := make([]int, 0, L)
	errXInv := make([]uint8, 0, L)
	for pos := 0; pos < N; pos++ {
		p := N - 1 - pos
		xInv := dmGFExp[(255-p%255)%255]
		val := c[0]
		xp := xInv
		for k := 1; k <= L; k++ {
			val ^= dmGFMul(c[k], xp)
			xp = dmGFMul(xp, xInv)
		}
		if val == 0 {
			errPos = append(errPos, pos)
			errXInv = append(errXInv, xInv)
		}
	}
	if len(errPos) != L {
		return false
	}

	// Error evaluator Omega(x) = S(x) * C(x) mod x^ecLen.
	omega := make([]uint8, L)
	for i := 0; i < L; i++ {
		var acc uint8
		for j := 0; j <= i; j++ {
			acc ^= dmGFMul(c[j], synd[i-j])
		}
		omega[i] = acc
	}

	// Forney formula for b=1 (generator roots alpha^1..alpha^ecLen) in char 2:
	// e_j = Omega(X_j^-1) / C'(X_j^-1).
	for idx, pos := range errPos {
		xInv := errXInv[idx]
		num := uint8(0)
		xp := uint8(1)
		for k := 0; k < L; k++ {
			num ^= dmGFMul(omega[k], xp)
			xp = dmGFMul(xp, xInv)
		}
		den := uint8(0)
		xInv2 := dmGFMul(xInv, xInv)
		xp = uint8(1)
		for k := 1; k <= L; k += 2 {
			den ^= dmGFMul(c[k], xp)
			xp = dmGFMul(xp, xInv2)
		}
		if den == 0 {
			return false
		}
		mag := dmGFMul(num, dmGFInv(den))
		msg[pos] ^= mag
	}

	// Re-verify all syndromes are zero after correction.
	for i := 0; i < ecLen; i++ {
		if dmGFPolyEval(msg, dmGFExp[i+1]) != 0 {
			return false
		}
	}
	return true
}

// dmExtractMappingMatrix removes outer finder/timing borders and internal
// multi-region alignment crosses to produce the (regCount*regData)^2 data bit matrix.
func dmExtractMappingMatrix(symGrid []uint8, spec dmSpec) []uint8 {
	mapDim := spec.regCount * spec.regData
	mapping := make([]uint8, mapDim*mapDim)
	regStride := spec.regData + 2
	for rr := 0; rr < spec.regCount; rr++ {
		for rc := 0; rc < spec.regCount; rc++ {
			for dr := 0; dr < spec.regData; dr++ {
				symR := rr*regStride + 1 + dr
				mapR := rr*spec.regData + dr
				for dc := 0; dc < spec.regData; dc++ {
					symC := rc*regStride + 1 + dc
					mapC := rc*spec.regData + dc
					mapping[mapR*mapDim+mapC] = symGrid[symR*spec.symSize+symC] & 1
				}
			}
		}
	}
	return mapping
}

// dmReadUtahCodewords extracts raw codewords from an nrow x ncol DataMatrix
// mapping matrix using the exact ISO/IEC 16022 Annex F Utah placement algorithm
// including all 4 special corner cases.
func dmReadUtahCodewords(mapping []uint8, nrow, ncol int) []byte {
	visited := make([]bool, nrow*ncol)
	out := make([]byte, 0, (nrow*ncol)/8)

	readMod := func(r, c int) uint8 {
		if r < 0 {
			r += nrow
			c += 4 - ((nrow + 4) % 8)
		}
		if c < 0 {
			c += ncol
			r += 4 - ((ncol + 4) % 8)
		}
		if r >= nrow {
			r -= nrow
		}
		if c >= ncol {
			c -= ncol
		}
		idx := r*ncol + c
		visited[idx] = true
		return mapping[idx] & 1
	}

	readUtah := func(r, c int) byte {
		var b byte
		b = (b << 1) | readMod(r-2, c-2)
		b = (b << 1) | readMod(r-2, c-1)
		b = (b << 1) | readMod(r-1, c-2)
		b = (b << 1) | readMod(r-1, c-1)
		b = (b << 1) | readMod(r-1, c)
		b = (b << 1) | readMod(r, c-2)
		b = (b << 1) | readMod(r, c-1)
		b = (b << 1) | readMod(r, c)
		return b
	}

	readCorner1 := func() byte {
		var b byte
		b = (b << 1) | readMod(nrow-1, 0)
		b = (b << 1) | readMod(nrow-1, 1)
		b = (b << 1) | readMod(nrow-1, 2)
		b = (b << 1) | readMod(0, ncol-2)
		b = (b << 1) | readMod(0, ncol-1)
		b = (b << 1) | readMod(1, ncol-1)
		b = (b << 1) | readMod(2, ncol-1)
		b = (b << 1) | readMod(3, ncol-1)
		return b
	}

	readCorner2 := func() byte {
		var b byte
		b = (b << 1) | readMod(nrow-3, 0)
		b = (b << 1) | readMod(nrow-2, 0)
		b = (b << 1) | readMod(nrow-1, 0)
		b = (b << 1) | readMod(0, ncol-4)
		b = (b << 1) | readMod(0, ncol-3)
		b = (b << 1) | readMod(0, ncol-2)
		b = (b << 1) | readMod(0, ncol-1)
		b = (b << 1) | readMod(1, ncol-1)
		return b
	}

	readCorner3 := func() byte {
		var b byte
		b = (b << 1) | readMod(nrow-3, 0)
		b = (b << 1) | readMod(nrow-2, 0)
		b = (b << 1) | readMod(nrow-1, 0)
		b = (b << 1) | readMod(0, ncol-2)
		b = (b << 1) | readMod(0, ncol-1)
		b = (b << 1) | readMod(1, ncol-1)
		b = (b << 1) | readMod(2, ncol-1)
		b = (b << 1) | readMod(3, ncol-1)
		return b
	}

	readCorner4 := func() byte {
		var b byte
		b = (b << 1) | readMod(nrow-1, 0)
		b = (b << 1) | readMod(nrow-1, ncol-1)
		b = (b << 1) | readMod(0, ncol-3)
		b = (b << 1) | readMod(0, ncol-2)
		b = (b << 1) | readMod(0, ncol-1)
		b = (b << 1) | readMod(1, ncol-3)
		b = (b << 1) | readMod(1, ncol-2)
		b = (b << 1) | readMod(1, ncol-1)
		return b
	}

	row, col := 4, 0
	for {
		if row == nrow && col == 0 {
			out = append(out, readCorner1())
		} else if row == nrow-2 && col == 0 && ncol%4 != 0 {
			out = append(out, readCorner2())
		} else if row == nrow-2 && col == 0 && ncol%8 == 4 {
			out = append(out, readCorner3())
		} else if row == nrow+4 && col == 2 && ncol%8 == 0 {
			out = append(out, readCorner4())
		}

		// Sweep upward diagonally.
		for {
			if row < nrow && col >= 0 && !visited[row*ncol+col] {
				out = append(out, readUtah(row, col))
			}
			row -= 2
			col += 2
			if row < 0 || col >= ncol {
				break
			}
		}
		row += 1
		col += 3

		// Sweep downward diagonally.
		for {
			if row >= 0 && col < ncol && !visited[row*ncol+col] {
				out = append(out, readUtah(row, col))
			}
			row += 2
			col -= 2
			if row >= nrow || col < 0 {
				break
			}
		}
		row += 3
		col += 1

		if row >= nrow && col >= ncol {
			break
		}
	}
	return out
}

func dmUnrandomize255(cw byte, pos1Based int) byte {
	pseudo := ((149 * pos1Based) % 255) + 1
	v := int(cw) - pseudo
	if v < 0 {
		v += 256
	}
	return byte(v)
}

const dmShift2Chars = "!\"#$%&'()*+,-./:;<=>?@[\\]^_"

// decodeDataMatrixPayload decodes an error-corrected DataMatrix ECC200 data
// codeword sequence supporting ASCII, C40, Text, Base256 (with 255-state
// unrandomization), ANSI X12, and EDIFACT encodation modes.
func decodeDataMatrixPayload(data []byte) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	const (
		modeASCII = iota
		modeC40
		modeText
		modeBase256
		modeX12
		modeEDIFACT
	)

	var out strings.Builder
	var trailer string
	mode := modeASCII
	pos := 0

	decodeC40OrText := func(isText bool) bool {
		shift := 0
		upperShift := false
		for pos < len(data) {
			c1 := data[pos]
			if c1 == 254 {
				pos++
				mode = modeASCII
				return true
			}
			if pos+1 >= len(data) {
				// Single trailing byte at end of symbol -> fall back to ASCII.
				mode = modeASCII
				return true
			}
			c2 := data[pos+1]
			pos += 2
			full := (int(c1)<<8 + int(c2)) - 1
			if full < 0 {
				return false
			}
			vals := [3]int{full / 1600, (full % 1600) / 40, full % 40}
			for _, v := range vals {
				switch shift {
				case 0:
					switch {
					case v < 3:
						shift = v + 1
					case v == 3:
						ch := byte(' ')
						if upperShift {
							ch += 128
							upperShift = false
						}
						out.WriteByte(ch)
					case v <= 13:
						ch := byte('0' + (v - 4))
						if upperShift {
							ch += 128
							upperShift = false
						}
						out.WriteByte(ch)
					case v <= 39:
						var ch byte
						if isText {
							ch = byte('a' + (v - 14))
						} else {
							ch = byte('A' + (v - 14))
						}
						if upperShift {
							ch += 128
							upperShift = false
						}
						out.WriteByte(ch)
					default:
						return false
					}
				case 1:
					if v > 31 {
						return false
					}
					ch := byte(v)
					if upperShift {
						ch += 128
						upperShift = false
					}
					out.WriteByte(ch)
					shift = 0
				case 2:
					if v < len(dmShift2Chars) {
						ch := dmShift2Chars[v]
						if upperShift {
							ch += 128
							upperShift = false
						}
						out.WriteByte(ch)
					} else if v == 27 {
						// FNC1
					} else if v == 30 {
						upperShift = true
					} else {
						return false
					}
					shift = 0
				case 3:
					if v > 31 {
						return false
					}
					var ch byte
					switch {
					case v == 0:
						ch = '`'
					case v <= 26:
						if isText {
							ch = byte('A' + (v - 1))
						} else {
							ch = byte('a' + (v - 1))
						}
					default:
						ch = byte('{' + (v - 27))
					}
					if upperShift {
						ch += 128
						upperShift = false
					}
					out.WriteByte(ch)
					shift = 0
				}
			}
		}
		return true
	}

	for pos < len(data) {
		switch mode {
		case modeASCII:
			cw := data[pos]
			pos++
			switch {
			case cw == 0:
				return "", false
			case cw <= 128:
				out.WriteByte(cw - 1)
			case cw == 129:
				// Pad codeword terminates payload.
				goto done
			case cw <= 229:
				v := int(cw) - 130
				out.WriteByte(byte('0' + v/10))
				out.WriteByte(byte('0' + v%10))
			case cw == 230:
				mode = modeC40
			case cw == 231:
				mode = modeBase256
			case cw == 232:
				// FNC1
			case cw == 233:
				// Structured append (ISO/IEC 16022 5.6): the symbol sequence
				// indicator and 2 file identification codewords follow and
				// are not data.
				if pos+3 > len(data) {
					return "", false
				}
				pos += 3
			case cw == 234:
				// Reader programming
			case cw == 235:
				// Upper shift: add 128 to next ASCII codeword.
				if pos >= len(data) || data[pos] == 0 || data[pos] > 128 {
					return "", false
				}
				out.WriteByte(data[pos] - 1 + 128)
				pos++
			case cw == 236:
				out.WriteString("[)>\x1e05\x1d")
				trailer = "\x1e\x04"
			case cw == 237:
				out.WriteString("[)>\x1e06\x1d")
				trailer = "\x1e\x04"
			case cw == 238:
				mode = modeX12
			case cw == 239:
				mode = modeText
			case cw == 240:
				mode = modeEDIFACT
			case cw == 241:
				// ECI: skip 1-3 bytes depending on value.
				if pos < len(data) {
					e := data[pos]
					pos++
					if e >= 128 && pos < len(data) {
						pos++
					}
					if e >= 192 && pos < len(data) {
						pos++
					}
				}
			default:
				return "", false
			}

		case modeC40:
			if !decodeC40OrText(false) {
				return "", false
			}

		case modeText:
			if !decodeC40OrText(true) {
				return "", false
			}

		case modeBase256:
			if pos >= len(data) {
				return "", false
			}
			// pos is 0-based index of length byte -> 1-based position is pos+1.
			d1 := int(dmUnrandomize255(data[pos], pos+1))
			pos++
			var count int
			switch {
			case d1 == 0:
				count = len(data) - pos
			case d1 <= 249:
				count = d1
			default:
				if pos >= len(data) {
					return "", false
				}
				d2 := int(dmUnrandomize255(data[pos], pos+1))
				pos++
				count = 250*(d1-249) + d2
			}
			if count < 0 || pos+count > len(data) {
				return "", false
			}
			for i := 0; i < count; i++ {
				out.WriteByte(dmUnrandomize255(data[pos], pos+1))
				pos++
			}
			mode = modeASCII

		case modeX12:
			for pos < len(data) {
				c1 := data[pos]
				if c1 == 254 {
					pos++
					mode = modeASCII
					break
				}
				if pos+1 >= len(data) {
					mode = modeASCII
					break
				}
				c2 := data[pos+1]
				pos += 2
				full := (int(c1)<<8 + int(c2)) - 1
				if full < 0 {
					return "", false
				}
				vals := [3]int{full / 1600, (full % 1600) / 40, full % 40}
				for _, v := range vals {
					switch {
					case v == 0:
						out.WriteByte('\r')
					case v == 1:
						out.WriteByte('*')
					case v == 2:
						out.WriteByte('>')
					case v == 3:
						out.WriteByte(' ')
					case v <= 13:
						out.WriteByte(byte('0' + (v - 4)))
					case v <= 39:
						out.WriteByte(byte('A' + (v - 14)))
					default:
						return "", false
					}
				}
			}

		case modeEDIFACT:
			for pos < len(data) {
				rem := len(data) - pos
				if rem <= 2 {
					// ISO/IEC 16022 §5.2.8.2: with one or two codewords
					// left, the encoder returns to ASCII without an
					// unlatch, so what remains is read as ASCII (as
					// ZXing reads it).
					mode = modeASCII
					break
				}
				nBytes := min(3, rem)
				var bits24 uint32
				for i := 0; i < nBytes; i++ {
					bits24 = (bits24 << 8) | uint32(data[pos+i])
				}
				bits24 <<= uint(8 * (3 - nBytes))
				nChars := min(4, (nBytes*8)/6)
				consumed := nBytes
				unlatched := false
				for k := 0; k < nChars; k++ {
					c := byte((bits24 >> uint(18-6*k)) & 0x3F)
					if c == 31 {
						consumed = ((k+1)*6 + 7) / 8
						unlatched = true
						mode = modeASCII
						break
					}
					if c < 32 {
						c |= 0x40
					}
					out.WriteByte(c)
				}
				pos += consumed
				if unlatched {
					break
				}
			}
		}
	}

done:
	if trailer != "" {
		out.WriteString(trailer)
	}
	if out.Len() == 0 {
		return "", false
	}
	return out.String(), true
}

// dmBorderScore computes the fraction [0..1] of finder, timing, and internal
// alignment cross modules matching canonical upright DataMatrix orientation
// (solid bottom+left, alternating top+right).
func dmBorderScore(grid []uint8, spec dmSpec) float64 {
	n := spec.symSize
	regStride := spec.regData + 2
	matches := 0
	total := 0
	for rr := 0; rr < spec.regCount; rr++ {
		rTop := rr * regStride
		rBot := rTop + regStride - 1
		for rc := 0; rc < spec.regCount; rc++ {
			cLeft := rc * regStride
			cRight := cLeft + regStride - 1
			// Top alternating row (dark at even offset, light at odd offset).
			for c := 0; c < regStride; c++ {
				want := uint8((c + 1) & 1)
				if (grid[rTop*n+cLeft+c] & 1) == want {
					matches++
				}
				total++
			}
			// Bottom solid dark row.
			for c := 0; c < regStride; c++ {
				if (grid[rBot*n+cLeft+c] & 1) == 1 {
					matches++
				}
				total++
			}
			// Left solid dark col (interior rows).
			for r := 1; r < regStride-1; r++ {
				if (grid[(rTop+r)*n+cLeft] & 1) == 1 {
					matches++
				}
				total++
			}
			// Right alternating col (dark at odd row offset, light at even row offset).
			for r := 1; r < regStride-1; r++ {
				want := uint8(r & 1)
				if (grid[(rTop+r)*n+cRight] & 1) == want {
					matches++
				}
				total++
			}
		}
	}
	if total == 0 {
		return 0
	}
	return float64(matches) / float64(total)
}

func rotateSquareGrid90CW(grid []uint8, n int) []uint8 {
	out := make([]uint8, n*n)
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			out[c*n+(n-1-r)] = grid[r*n+c]
		}
	}
	return out
}

// decodeDataMatrixGrid verifies border orientation (trying 0/90/180/270 deg),
// strips borders & internal crosses, performs Utah placement extraction,
// deinterleaves RS blocks, runs GF(256) 0x12D RS ECC, and decodes the payload.
func decodeDataMatrixGrid(symGrid []uint8, symSize int) (string, bool) {
	spec, ok := dmSpecBySize(symSize)
	if !ok || len(symGrid) != symSize*symSize {
		return "", false
	}

	// Score all 4 rotations by canonical L-border + timing + internal crosses.
	type rotCand struct {
		grid  []uint8
		score float64
	}
	rots := make([]rotCand, 4)
	cur := symGrid
	for r := 0; r < 4; r++ {
		rots[r] = rotCand{grid: cur, score: dmBorderScore(cur, spec)}
		if r < 3 {
			cur = rotateSquareGrid90CW(cur, symSize)
		}
	}
	sort.Slice(rots, func(i, j int) bool {
		return rots[i].score > rots[j].score
	})

	for _, rc := range rots {
		if rc.score < 0.80 {
			break
		}
		if val, decOK := decodeDataMatrixCanonicalGrid(rc.grid, spec); decOK {
			return val, true
		}
	}
	return "", false
}

func decodeDataMatrixCanonicalGrid(grid []uint8, spec dmSpec) (string, bool) {
	mapDim := spec.regCount * spec.regData
	mapping := dmExtractMappingMatrix(grid, spec)
	rawCW := dmReadUtahCodewords(mapping, mapDim, mapDim)
	totalCW := spec.dataCW + spec.ecCW
	if len(rawCW) < totalCW {
		return "", false
	}
	rawCW = rawCW[:totalCW]

	// De-interleave RS blocks (1 block for 10x10..48x48, 2 blocks for 52x52).
	nBlocks := spec.blocks
	dataPerBlock := spec.dataCW / nBlocks
	ecPerBlock := spec.ecCW / nBlocks
	correctedData := make([]byte, spec.dataCW)
	for bi := 0; bi < nBlocks; bi++ {
		block := make([]byte, dataPerBlock+ecPerBlock)
		for i := 0; i < dataPerBlock; i++ {
			block[i] = rawCW[i*nBlocks+bi]
		}
		for i := 0; i < ecPerBlock; i++ {
			block[dataPerBlock+i] = rawCW[spec.dataCW+i*nBlocks+bi]
		}
		if !rsCorrectDataMatrixGF256(block, ecPerBlock) {
			return "", false
		}
		for i := 0; i < dataPerBlock; i++ {
			correctedData[i*nBlocks+bi] = block[i]
		}
	}
	return decodeDataMatrixPayload(correctedData)
}

// --- Image-Level DataMatrix ECC200 Detection ---

type ccBBox struct {
	x0, y0, x1, y1 int // half-open [x0, x1) x [y0, y1)
	area           int
}

// findBlackComponentBBoxes extracts 8-connected black component bounding boxes
// from a binary plane using fast horizontal run-based union-find.
func findBlackComponentBBoxes(bin []uint8, w, h int) []ccBBox {
	// Runs are stored compactly (12 bytes each) and sized exactly by a
	// counting pass: on noisy scans there are about w*h/4 runs, and growing
	// a slice of int-sized runs used ~40 bytes of allocation per pixel.
	type hRun struct {
		y, x0, x1 int32
	}
	nRuns := 0
	for y := 0; y < h; y++ {
		row := bin[y*w : y*w+w]
		prev := uint8(0)
		for _, v := range row {
			if v != 0 && prev == 0 {
				nRuns++
			}
			prev = v
		}
	}
	if nRuns == 0 {
		return nil
	}
	runs := make([]hRun, 0, nRuns)
	rowStart := make([]int, h+1)
	for y := 0; y < h; y++ {
		rowStart[y] = len(runs)
		row := bin[y*w : y*w+w]
		x := 0
		for x < w {
			if row[x] == 0 {
				x++
				continue
			}
			sx := x
			for x < w && row[x] != 0 {
				x++
			}
			runs = append(runs, hRun{y: int32(y), x0: int32(sx), x1: int32(x)})
		}
	}
	rowStart[h] = len(runs)

	parent := make([]int32, len(runs))
	for i := range parent {
		parent[i] = int32(i)
	}
	find := func(a int32) int32 {
		for parent[a] != a {
			parent[a] = parent[parent[a]]
			a = parent[a]
		}
		return a
	}
	union := func(a, b int32) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
	}

	// Merge 8-connected runs across adjacent rows.
	for y := 1; y < h; y++ {
		p0, p1 := rowStart[y-1], rowStart[y]
		c0, c1 := rowStart[y], rowStart[y+1]
		if p0 == p1 || c0 == c1 {
			continue
		}
		pi := p0
		for ci := c0; ci < c1; ci++ {
			cx0, cx1 := runs[ci].x0, runs[ci].x1
			for pi < p1 && runs[pi].x1 < cx0 {
				pi++
			}
			for k := pi; k < p1 && runs[k].x0 <= cx1; k++ {
				// Overlap or diagonal touch (8-connected): [px0, px1) touches [cx0, cx1) iff px0 <= cx1 && cx0 <= px1.
				if runs[k].x1 >= cx0 {
					union(int32(ci), int32(k))
				}
			}
		}
	}

	// compIdx[root] is the index in boxes of that root's component (-1 if none
	// yet); a slice instead of a map keeps this at 4 bytes per run.
	compIdx := parent // reuse storage: overwrite only after all finds below
	roots := make([]int32, len(runs))
	for i := range runs {
		roots[i] = find(int32(i))
	}
	for i := range compIdx {
		compIdx[i] = -1
	}
	var boxes []ccBBox
	for i, r := range runs {
		root := roots[i]
		idx := compIdx[root]
		if idx < 0 {
			idx = int32(len(boxes))
			compIdx[root] = idx
			boxes = append(boxes, ccBBox{
				x0:   int(r.x0),
				y0:   int(r.y),
				x1:   int(r.x1),
				y1:   int(r.y) + 1,
				area: int(r.x1 - r.x0),
			})
		} else {
			b := &boxes[idx]
			if int(r.x0) < b.x0 {
				b.x0 = int(r.x0)
			}
			if int(r.x1) > b.x1 {
				b.x1 = int(r.x1)
			}
			if int(r.y) < b.y0 {
				b.y0 = int(r.y)
			}
			if int(r.y)+1 > b.y1 {
				b.y1 = int(r.y) + 1
			}
			b.area += int(r.x1 - r.x0)
		}
	}
	return boxes
}

// sampleDataMatrixGrid samples an n x n binary grid over half-open pixel bbox
// [x0, x1) x [y0, y1) using local bbox luminance thresholding.
func sampleDataMatrixGrid(gray []uint8, w, h, x0, y0, x1, y1, n int) ([]uint8, bool) {
	bw := x1 - x0
	bh := y1 - y0
	if bw < n || bh < n {
		return nil, false
	}
	// Compute local threshold including a small margin so white background is sampled.
	pad := max(2, bw/n)
	lx0, ly0 := max(0, x0-pad), max(0, y0-pad)
	lx1, ly1 := min(w, x1+pad), min(h, y1+pad)
	mn, mx := uint8(255), uint8(0)
	for y := ly0; y < ly1; y++ {
		row := gray[y*w:]
		for x := lx0; x < lx1; x++ {
			v := row[x]
			if v < mn {
				mn = v
			}
			if v > mx {
				mx = v
			}
		}
	}
	if int(mx)-int(mn) < 30 {
		return nil, false
	}
	thresh := float64(int(mn)+int(mx)) * 0.5

	modX := float64(bw) / float64(n)
	modY := float64(bh) / float64(n)
	grid := make([]uint8, n*n)

	if modX >= 3.0 && modY >= 3.0 {
		// Average the central 50% of each module to reject edge anti-aliasing.
		for r := 0; r < n; r++ {
			sy0 := max(0, int(math.Floor(float64(y0)+(float64(r)+0.25)*modY)))
			sy1 := min(h, int(math.Ceil(float64(y0)+(float64(r)+0.75)*modY)))
			if sy1 <= sy0 {
				sy1 = min(h, sy0+1)
			}
			for c := 0; c < n; c++ {
				sx0 := max(0, int(math.Floor(float64(x0)+(float64(c)+0.25)*modX)))
				sx1 := min(w, int(math.Ceil(float64(x0)+(float64(c)+0.75)*modX)))
				if sx1 <= sx0 {
					sx1 = min(w, sx0+1)
				}
				sum := 0
				cnt := 0
				for y := sy0; y < sy1; y++ {
					row := gray[y*w:]
					for x := sx0; x < sx1; x++ {
						sum += int(row[x])
						cnt++
					}
				}
				if cnt > 0 && float64(sum)/float64(cnt) < thresh {
					grid[r*n+c] = 1
				}
			}
		}
	} else {
		for r := 0; r < n; r++ {
			py := int(math.Floor(float64(y0) + (float64(r)+0.5)*modY))
			if py < 0 || py >= h {
				continue
			}
			row := gray[py*w:]
			for c := 0; c < n; c++ {
				px := int(math.Floor(float64(x0) + (float64(c)+0.5)*modX))
				if px >= 0 && px < w && float64(row[px]) < thresh {
					grid[r*n+c] = 1
				}
			}
		}
	}
	return grid, true
}

// checkDMBoxHasLBorder does a quick O(bw+bh) edge fill pre-filter verifying
// that the bbox has two adjacent predominantly solid edges and two opposite
// alternating edges (in any 90-degree orientation).
func checkDMBoxHasLBorder(bin []uint8, w, h int, b ccBBox) bool {
	bw, bh := b.x1-b.x0, b.y1-b.y0
	if bw < 16 || bh < 16 {
		return false
	}
	topFill, botFill, leftFill, rightFill := 0, 0, 0, 0
	for x := b.x0; x < b.x1; x++ {
		if bin[b.y0*w+x] != 0 {
			topFill++
		}
		if bin[(b.y1-1)*w+x] != 0 {
			botFill++
		}
	}
	for y := b.y0; y < b.y1; y++ {
		if bin[y*w+b.x0] != 0 {
			leftFill++
		}
		if bin[y*w+(b.x1-1)] != 0 {
			rightFill++
		}
	}
	fT := float64(topFill) / float64(bw)
	fB := float64(botFill) / float64(bw)
	fL := float64(leftFill) / float64(bh)
	fR := float64(rightFill) / float64(bh)

	isSolid := func(f float64) bool { return f >= 0.78 }
	isClock := func(f float64) bool { return f >= 0.25 && f <= 0.76 }

	// Four possible L-border orientations: (B+L), (T+L), (T+R), (B+R).
	return (isSolid(fB) && isSolid(fL) && isClock(fT) && isClock(fR)) ||
		(isSolid(fT) && isSolid(fL) && isClock(fB) && isClock(fR)) ||
		(isSolid(fT) && isSolid(fR) && isClock(fB) && isClock(fL)) ||
		(isSolid(fB) && isSolid(fR) && isClock(fT) && isClock(fL))
}

// detectDataMatrixWithGrayContext detects and decodes pure-Go DataMatrix ECC200
// square symbols (10x10..52x52, including multi-region 32x32+ with internal
// alignment crosses) from img/gray.
func detectDataMatrixWithGrayContext(ctx context.Context, img *image.NRGBA, gray []uint8, pageW, pageH float64) []ConvertedBarcode {
	if img == nil || ctx.Err() != nil {
		return nil
	}
	gray, w, h, ok := ensureExtGrayscale(img, gray)
	if !ok || w < 16 || h < 16 {
		return nil
	}
	scaleX, scaleY := resolveExtPageScale(w, h, pageW, pageH)

	bin := binarizeForQR(gray, w, h)
	if bin == nil || ctx.Err() != nil {
		return nil
	}

	boxes := findBlackComponentBBoxes(bin, w, h)
	if len(boxes) == 0 {
		return nil
	}

	var out []ConvertedBarcode
	for _, b := range boxes {
		if ctx.Err() != nil {
			return nil
		}
		bw := b.x1 - b.x0
		bh := b.y1 - b.y0
		if bw < 16 || bh < 16 {
			continue
		}
		aspect := float64(bw) / float64(bh)
		if aspect < 0.72 || aspect > 1.38 {
			continue
		}
		// DataMatrix ink density is roughly 35%..75% of bounding box area.
		density := float64(b.area) / float64(bw*bh)
		if density < 0.22 || density > 0.85 {
			continue
		}
		if !checkDMBoxHasLBorder(bin, w, h, b) {
			continue
		}

		// Rank candidate square DataMatrix sizes by best rotated border match.
		type sizeCand struct {
			spec  dmSpec
			grid  []uint8
			score float64
		}
		var cands []sizeCand
		minSide := min(bw, bh)
		for _, spec := range dmSquareSpecs {
			if float64(minSide)/float64(spec.symSize) < 1.4 {
				continue
			}
			grid, gok := sampleDataMatrixGrid(gray, w, h, b.x0, b.y0, b.x1, b.y1, spec.symSize)
			if !gok {
				continue
			}
			bestRotScore := 0.0
			cur := grid
			for rot := 0; rot < 4; rot++ {
				if s := dmBorderScore(cur, spec); s > bestRotScore {
					bestRotScore = s
				}
				if rot < 3 {
					cur = rotateSquareGrid90CW(cur, spec.symSize)
				}
			}
			if bestRotScore >= 0.85 {
				cands = append(cands, sizeCand{spec: spec, grid: grid, score: bestRotScore})
			}
		}
		sort.Slice(cands, func(i, j int) bool {
			if math.Abs(cands[i].score-cands[j].score) > 1e-6 {
				return cands[i].score > cands[j].score
			}
			// Prefer larger symbol size on exact tie (e.g. 24x24 vs 12x12 harmonic).
			return cands[i].spec.symSize > cands[j].spec.symSize
		})

		for _, cand := range cands {
			if val, decOK := decodeDataMatrixGrid(cand.grid, cand.spec.symSize); decOK {
				out = append(out, ConvertedBarcode{
					Format:     "DATA-MATRIX",
					Value:      val,
					X:          float64(b.x0) * scaleX,
					Y:          float64(b.y0) * scaleY,
					W:          float64(bw) * scaleX,
					H:          float64(bh) * scaleY,
					Confidence: 0.98,
				})
				break
			}
		}
	}

	return dedupeBarcodes(out)
}

// ============================================================================
// 3. Pure-Go PDF417 Detector & Decoder (ISO/IEC 15438)
// ============================================================================

var (
	pdf417PatternToCW [3]map[uint32]int
	pdf417Widths      [3][929][8]uint8
	pdf417TSeq        [3][929][6]uint8
)

func init() {
	for c := 0; c < 3; c++ {
		pdf417PatternToCW[c] = make(map[uint32]int, 929)
		for cw := 0; cw < 929; cw++ {
			pat := pdf417Patterns[c][cw]
			pdf417PatternToCW[c][pat] = cw
			// Unpack 17-bit mask (MSB=bit 16, LSB=bit 0) into 8 bar/space widths.
			var w [8]uint8
			ri := 0
			cur := uint32(1)
			var cnt uint8
			for bit := 16; bit >= 0; bit-- {
				b := (pat >> uint(bit)) & 1
				if b == cur {
					cnt++
				} else {
					w[ri] = cnt
					ri++
					cur = b
					cnt = 1
				}
			}
			w[ri] = cnt
			pdf417Widths[c][cw] = w
			for i := 0; i < 6; i++ {
				pdf417TSeq[c][cw][i] = w[i] + w[i+1]
			}
		}
	}
}

func pdf417PackRuns(w [8]int) uint32 {
	var pat uint32
	for i := 0; i < 8; i++ {
		bit := uint32(0)
		if i%2 == 0 {
			bit = 1
		}
		for k := 0; k < w[i]; k++ {
			pat = (pat << 1) | bit
		}
	}
	return pat
}

// matchPDF417Start checks runs[0..7] against the ISO/IEC 15438 start pattern
// 8-1-1-1-1-1-1-3 (17 modules, starts black, ends white).
func matchPDF417Start(runs []barcodeRun) (modW float64, ok bool) {
	if len(runs) < 8 || !runs[0].black {
		return 0, false
	}
	total := 0.0
	for i := 0; i < 8; i++ {
		total += runs[i].width
	}
	if total < 12.0 {
		return 0, false
	}
	m := total / 17.0
	want := [8]float64{8, 1, 1, 1, 1, 1, 1, 3}
	errSum := 0.0
	for i := 0; i < 8; i++ {
		n := runs[i].width / m
		e := math.Abs(n - want[i])
		tol := 0.65
		if want[i] >= 3 {
			tol = want[i] * 0.28
		}
		if e > tol {
			return 0, false
		}
		errSum += e
	}
	if errSum > 2.6 {
		return 0, false
	}
	return m, true
}

// matchPDF417Stop checks runs[0..8] against the ISO/IEC 15438 stop pattern
// 7-1-1-3-1-1-1-2-1 (18 modules, starts black, ends black).
func matchPDF417Stop(runs []barcodeRun, refMod float64) bool {
	if len(runs) < 9 || !runs[0].black {
		return false
	}
	total := 0.0
	for i := 0; i < 9; i++ {
		total += runs[i].width
	}
	m := total / 18.0
	if m < refMod*0.65 || m > refMod*1.55 {
		return false
	}
	want := [9]float64{7, 1, 1, 3, 1, 1, 1, 2, 1}
	errSum := 0.0
	for i := 0; i < 9; i++ {
		n := runs[i].width / m
		e := math.Abs(n - want[i])
		tol := 0.68
		if want[i] >= 3 {
			tol = want[i] * 0.30
		}
		if e > tol {
			return false
		}
		errSum += e
	}
	return errSum <= 2.9
}

// matchPDF417Codeword decodes 8 runs (4 bars + 4 spaces = 17 modules) into a
// codeword (0..928) and cluster index (0 -> K=0, 1 -> K=3, 2 -> K=6). If
// expectedCluster >= 0, decoding is constrained to that cluster.
func matchPDF417Codeword(runs []barcodeRun, refMod float64, expectedCluster int) (cw int, clusterIdx int, modW float64, ok bool) {
	if len(runs) < 8 || !runs[0].black {
		return -1, -1, 0, false
	}
	total := 0.0
	for i := 0; i < 8; i++ {
		total += runs[i].width
	}
	m := total / 17.0
	if m < refMod*0.62 || m > refMod*1.60 {
		return -1, -1, 0, false
	}

	var norm [8]float64
	var iw [8]int
	sumW := 0
	allValid := true
	for i := 0; i < 8; i++ {
		norm[i] = runs[i].width / m
		r := int(math.Round(norm[i]))
		if r < 1 || r > 6 {
			allValid = false
		}
		iw[i] = r
		sumW += r
	}

	// Fast O(1) exact integer width lookup.
	if allValid && sumW == 17 {
		k := (iw[0] - iw[2] + iw[4] - iw[6]) % 9
		if k < 0 {
			k += 9
		}
		if k == 0 || k == 3 || k == 6 {
			ci := k / 3
			if expectedCluster < 0 || expectedCluster == ci {
				pat := pdf417PackRuns(iw)
				if v, found := pdf417PatternToCW[ci][pat]; found {
					return v, ci, m, true
				}
			}
		}
	}

	// Fallback: edge-to-similar-edge t-sequence + element L1 nearest match.
	var nt [6]float64
	for i := 0; i < 6; i++ {
		nt[i] = norm[i] + norm[i+1]
	}

	cStart, cEnd := 0, 2
	if expectedCluster >= 0 && expectedCluster <= 2 {
		cStart, cEnd = expectedCluster, expectedCluster
	}

	bestCW := -1
	bestCI := -1
	bestCost := 1e9
	for ci := cStart; ci <= cEnd; ci++ {
		tTab := &pdf417TSeq[ci]
		wTab := &pdf417Widths[ci]
		for v := 0; v < 929; v++ {
			eT := 0.0
			maxET := 0.0
			for i := 0; i < 6; i++ {
				d := math.Abs(nt[i] - float64(tTab[v][i]))
				if d > maxET {
					maxET = d
				}
				eT += d
			}
			if maxET > 0.85 || eT > 2.4 {
				continue
			}
			eW := 0.0
			for i := 0; i < 8; i++ {
				eW += math.Abs(norm[i] - float64(wTab[v][i]))
			}
			cost := eT*0.7 + eW*0.35
			if cost < bestCost {
				bestCost = cost
				bestCW = v
				bestCI = ci
			}
		}
	}
	if bestCW < 0 || bestCost > 2.2 {
		return -1, -1, 0, false
	}
	return bestCW, bestCI, m, true
}

// --- GF(929) Reed-Solomon Error Correction for PDF417 ---

func gf929Mul(a, b int) int {
	return (a * b) % 929
}

func gf929Add(a, b int) int {
	s := a + b
	if s >= 929 {
		s -= 929
	}
	return s
}

func gf929Sub(a, b int) int {
	d := a - b
	if d < 0 {
		d += 929
	}
	return d
}

func gf929Pow(base, exp int) int {
	res := 1
	b := ((base % 929) + 929) % 929
	for exp > 0 {
		if exp&1 != 0 {
			res = (res * b) % 929
		}
		b = (b * b) % 929
		exp >>= 1
	}
	return res
}

func gf929Inv(a int) int {
	a = ((a % 929) + 929) % 929
	if a == 0 {
		return 0
	}
	return gf929Pow(a, 927) // Fermat's little theorem: a^(p-2) mod p for prime p=929
}

func gf929PolyEval(poly []int, x int) int {
	y := 0
	for _, c := range poly {
		y = (y*x + c) % 929
	}
	return y
}

// rsCorrectGF929 verifies GF(929) Reed-Solomon syndromes (generator roots
// 3^1 .. 3^ecCount) and corrects up to ecCount/2 codeword errors in place.
func rsCorrectGF929(cw []int, ecCount int) bool {
	if ecCount <= 0 || len(cw) <= ecCount {
		return false
	}
	synd := make([]int, ecCount)
	hasErr := false
	p3 := 1
	for i := 0; i < ecCount; i++ {
		p3 = (p3 * 3) % 929
		s := gf929PolyEval(cw, p3)
		synd[i] = s
		if s != 0 {
			hasErr = true
		}
	}
	if !hasErr {
		return true
	}

	// Berlekamp-Massey over GF(929) (characteristic 929 != 2).
	c := make([]int, ecCount+1)
	b := make([]int, ecCount+1)
	c[0] = 1
	b[0] = 1
	L := 0
	m := 1
	bb := 1
	for n := 0; n < ecCount; n++ {
		d := synd[n]
		for i := 1; i <= L; i++ {
			d = gf929Add(d, gf929Mul(c[i], synd[n-i]))
		}
		if d == 0 {
			m++
			continue
		}
		t := append([]int(nil), c...)
		coef := gf929Mul(d, gf929Inv(bb))
		for i := m; i <= ecCount; i++ {
			c[i] = gf929Sub(c[i], gf929Mul(coef, b[i-m]))
		}
		if 2*L <= n {
			L = n + 1 - L
			b = t
			bb = d
			m = 1
		} else {
			m++
		}
	}
	if L == 0 || L > ecCount/2 {
		return false
	}

	// Chien search: locate positions pos where C(3^(-p)) == 0, p = N-1-pos.
	N := len(cw)
	errPos := make([]int, 0, L)
	errXInv := make([]int, 0, L)
	for pos := 0; pos < N; pos++ {
		p := N - 1 - pos
		xInv := gf929Inv(gf929Pow(3, p))
		val := c[0]
		xp := xInv
		for k := 1; k <= L; k++ {
			val = gf929Add(val, gf929Mul(c[k], xp))
			xp = gf929Mul(xp, xInv)
		}
		if val == 0 {
			errPos = append(errPos, pos)
			errXInv = append(errXInv, xInv)
		}
	}
	if len(errPos) != L {
		return false
	}

	// Error evaluator Omega(x) = S(x) * C(x) mod x^ecCount.
	omega := make([]int, L)
	for i := 0; i < L; i++ {
		acc := 0
		for j := 0; j <= i; j++ {
			acc = gf929Add(acc, gf929Mul(c[j], synd[i-j]))
		}
		omega[i] = acc
	}

	// Forney formula over GF(929) for b=1:
	// e_j = -Omega(X_j^-1) / C'(X_j^-1), so cw[pos] = cw[pos] - e_j = cw[pos] + Omega/C'.
	for idx, pos := range errPos {
		xInv := errXInv[idx]
		num := 0
		xp := 1
		for k := 0; k < L; k++ {
			num = gf929Add(num, gf929Mul(omega[k], xp))
			xp = gf929Mul(xp, xInv)
		}
		den := 0
		xp = 1
		for k := 1; k <= L; k++ {
			den = gf929Add(den, gf929Mul(gf929Mul(k, c[k]), xp))
			xp = gf929Mul(xp, xInv)
		}
		if den == 0 {
			return false
		}
		negErr := gf929Mul(num, gf929Inv(den))
		cw[pos] = gf929Add(cw[pos], negErr)
	}

	// Re-verify all syndromes are zero after correction.
	p3 = 1
	for i := 0; i < ecCount; i++ {
		p3 = (p3 * 3) % 929
		if gf929PolyEval(cw, p3) != 0 {
			return false
		}
	}
	return true
}

// --- PDF417 High-Level Compaction Decoding (Text, Numeric, Byte) ---

const (
	pdf417MixedChars = "0123456789&\r\t,:#-.$/+%*=^"
	pdf417PunctChars = ";<>@[\\]_`~!\r\t,:\n-.$/\"|*()?{}'"
)

// decodePDF417DataCodewords decodes PDF417 data codewords (cw[0] is the symbol
// length descriptor; cw[1:dataLen] are the compacted data codewords) supporting
// Text, Numeric, and Byte compaction modes per ISO/IEC 15438 Section 5.4.
func decodePDF417DataCodewords(cw []int, ecCount int) (string, bool) {
	if len(cw) < 2 {
		return "", false
	}
	dataLen := cw[0]
	maxData := len(cw) - ecCount
	if dataLen < 1 || dataLen > maxData {
		return "", false
	}
	data := cw[1:dataLen]
	if len(data) == 0 {
		return "", false
	}

	const (
		compText = iota
		compByte
		compByteMult6
		compNumeric
	)
	const (
		subAlpha = iota
		subLower
		subMixed
		subPunct
	)

	var out strings.Builder
	mode := compText
	pos := 0

	decodeTextSub := func(codes []int, sub int) int {
		shift := -1 // -1 none, subAlpha, or subPunct
		for _, v := range codes {
			cur := sub
			if shift >= 0 {
				cur = shift
				shift = -1
			}
			switch cur {
			case subAlpha:
				switch {
				case v < 26:
					out.WriteByte(byte('A' + v))
				case v == 26:
					out.WriteByte(' ')
				case v == 27:
					sub = subLower
				case v == 28:
					sub = subMixed
				case v == 29:
					shift = subPunct
				}
			case subLower:
				switch {
				case v < 26:
					out.WriteByte(byte('a' + v))
				case v == 26:
					out.WriteByte(' ')
				case v == 27:
					shift = subAlpha
				case v == 28:
					sub = subMixed
				case v == 29:
					shift = subPunct
				}
			case subMixed:
				switch {
				case v < len(pdf417MixedChars):
					out.WriteByte(pdf417MixedChars[v])
				case v == 25:
					sub = subPunct
				case v == 26:
					out.WriteByte(' ')
				case v == 27:
					sub = subLower
				case v == 28:
					sub = subAlpha
				case v == 29:
					shift = subPunct
				}
			case subPunct:
				switch {
				case v < len(pdf417PunctChars):
					out.WriteByte(pdf417PunctChars[v])
				case v == 29:
					sub = subAlpha
				}
			}
		}
		return sub
	}

	decodeNumericChunk := func(chunk []int) bool {
		if len(chunk) == 0 {
			return true
		}
		big900 := big.NewInt(900)
		val := new(big.Int)
		tmp := new(big.Int)
		for _, c := range chunk {
			val.Mul(val, big900)
			tmp.SetInt64(int64(c))
			val.Add(val, tmp)
		}
		s := val.String()
		if len(s) < 2 || s[0] != '1' {
			return false
		}
		out.WriteString(s[1:])
		return true
	}

	for pos < len(data) {
		switch mode {
		case compText:
			sub := subAlpha
			var subCodes []int
			for pos < len(data) {
				c := data[pos]
				if c < 900 {
					subCodes = append(subCodes, c/30, c%30)
					pos++
				} else if c == 913 {
					// Byte shift: flush pending text while preserving the active
					// Text sub-mode, emit single byte, stay in Text.
					sub = decodeTextSub(subCodes, sub)
					subCodes = subCodes[:0]
					pos++
					if pos >= len(data) || data[pos] > 255 {
						return "", false
					}
					out.WriteByte(byte(data[pos]))
					pos++
				} else {
					break
				}
			}
			decodeTextSub(subCodes, sub)
			if pos < len(data) {
				c := data[pos]
				pos++
				switch c {
				case 900:
					mode = compText
				case 901:
					mode = compByte
				case 924:
					mode = compByteMult6
				case 902:
					mode = compNumeric
				case 925: // ECI user-defined (1 codeword)
					if pos < len(data) {
						pos++
					}
				case 926: // ECI general (2 codewords)
					if pos+1 < len(data) {
						pos += 2
					}
				case 927: // ECI standard (1 codeword)
					if pos < len(data) {
						pos++
					}
				case 928, 922, 923: // Macro PDF417 control/terminator
					goto done
				}
			}

		case compByte, compByteMult6:
			start := pos
			for pos < len(data) && data[pos] < 900 {
				pos++
			}
			seg := data[start:pos]
			limit := len(seg)
			if mode == compByte && limit >= 5 && limit%5 == 0 {
				// Latch 901 signals byte length is not a multiple of 6; when
				// len(seg) is a multiple of 5, the final 5 codewords encode
				// 5 literal bytes rather than a 6-byte base-900 block.
				limit -= 5
			}
			i := 0
			for i+5 <= limit {
				var v uint64
				for k := 0; k < 5; k++ {
					v = v*900 + uint64(seg[i+k])
				}
				var b6 [6]byte
				for k := 5; k >= 0; k-- {
					b6[k] = byte(v & 0xFF)
					v >>= 8
				}
				out.Write(b6[:])
				i += 5
			}
			for ; i < len(seg); i++ {
				if seg[i] > 255 {
					return "", false
				}
				out.WriteByte(byte(seg[i]))
			}
			if pos < len(data) {
				c := data[pos]
				pos++
				switch c {
				case 900:
					mode = compText
				case 901:
					mode = compByte
				case 924:
					mode = compByteMult6
				case 902:
					mode = compNumeric
				case 913:
					if pos >= len(data) || data[pos] > 255 {
						return "", false
					}
					out.WriteByte(byte(data[pos]))
					pos++
				case 925, 927:
					if pos < len(data) {
						pos++
					}
				case 926:
					if pos+1 < len(data) {
						pos += 2
					}
				case 928, 922, 923:
					goto done
				}
			}

		case compNumeric:
			var chunk []int
			for pos < len(data) && data[pos] < 900 {
				chunk = append(chunk, data[pos])
				pos++
				if len(chunk) == 15 {
					if !decodeNumericChunk(chunk) {
						return "", false
					}
					chunk = chunk[:0]
				}
			}
			if len(chunk) > 0 {
				if !decodeNumericChunk(chunk) {
					return "", false
				}
			}
			if pos < len(data) {
				c := data[pos]
				pos++
				switch c {
				case 900:
					mode = compText
				case 901:
					mode = compByte
				case 924:
					mode = compByteMult6
				case 902:
					mode = compNumeric
				case 913:
					if pos >= len(data) || data[pos] > 255 {
						return "", false
					}
					out.WriteByte(byte(data[pos]))
					pos++
				case 925, 927:
					if pos < len(data) {
						pos++
					}
				case 926:
					if pos+1 < len(data) {
						pos += 2
					}
				case 928, 922, 923:
					goto done
				}
			}
		}
	}

done:
	if out.Len() == 0 {
		return "", false
	}
	return out.String(), true
}

// --- Image-Level PDF417 Row Scanning & Assembly ---

type pdf417RowHit struct {
	y         int
	x0, x1    float64
	reversed  bool
	rowIdx    int
	cluster   int
	dataCols  int
	rowsDiv3  int // -1 if not carried by this row's cluster
	rowsMod3  int // -1 if not carried by this row's cluster
	ecLevel   int // -1 if not carried by this row's cluster
	codewords []int
}

func scanPDF417Line(runs []barcodeRun, y int, reversed bool) []pdf417RowHit {
	n := len(runs)
	// Minimum PDF417 row: start(8) + leftInd(8) + 1 data(8) + rightInd(8) + stop(9) = 41 runs.
	if n < 41 {
		return nil
	}
	var hits []pdf417RowHit
	for i := 0; i+41 <= n; i++ {
		if !runs[i].black {
			continue
		}
		modW, ok := matchPDF417Start(runs[i : i+8])
		if !ok {
			continue
		}
		// Require white quiet zone before start pattern (or start of scanline).
		if i > 0 && (runs[i-1].black || runs[i-1].width < modW*1.2) {
			continue
		}
		// Decode left row indicator (determines cluster for this row).
		leftCW, cIdx, mL, lok := matchPDF417Codeword(runs[i+8:i+16], modW, -1)
		if !lok {
			continue
		}
		refMod := (modW + mL) * 0.5

		// Read codewords in the same cluster until stop pattern is reached.
		var rowCW []int
		pos := i + 16
		foundStop := false
		endRun := pos
		for pos+9 <= n {
			// Check for stop pattern once we have at least 1 data codeword + right indicator.
			if len(rowCW) >= 2 && matchPDF417Stop(runs[pos:pos+9], refMod) {
				endRun = pos + 9
				if endRun >= n || (!runs[endRun].black && runs[endRun].width >= refMod*1.2) {
					foundStop = true
					break
				}
			}
			if pos+8 > n || len(rowCW) >= 31 { // max 30 data cols + 1 right indicator
				break
			}
			cw, _, mC, cok := matchPDF417Codeword(runs[pos:pos+8], refMod, cIdx)
			if !cok {
				break
			}
			refMod = (refMod*3 + mC) * 0.25
			rowCW = append(rowCW, cw)
			pos += 8
		}
		if !foundStop || len(rowCW) < 2 {
			continue
		}

		rightCW := rowCW[len(rowCW)-1]
		dataCW := rowCW[:len(rowCW)-1]
		dataCols := len(dataCW)
		if dataCols < 1 || dataCols > 30 {
			continue
		}

		// Validate Left & Right Row Indicators (ISO/IEC 15438 Section 5.2.3).
		row3L, valL := leftCW/30, leftCW%30
		row3R, valR := rightCW/30, rightCW%30
		if row3L != row3R {
			continue
		}
		rowIdx := row3L*3 + cIdx
		if rowIdx < 0 || rowIdx >= 90 {
			continue
		}
		rowsDiv3, rowsMod3, ecLevel := -1, -1, -1
		switch cIdx {
		case 0:
			rowsDiv3 = valL
			if valR+1 != dataCols {
				continue
			}
		case 1:
			ecLevel = valL / 3
			rowsMod3 = valL % 3
			rowsDiv3 = valR
			if ecLevel > 8 {
				continue
			}
		case 2:
			if valL+1 != dataCols {
				continue
			}
			ecLevel = valR / 3
			rowsMod3 = valR % 3
			if ecLevel > 8 {
				continue
			}
		}

		x0, x1 := runsSpanX(runs[i], runs[endRun-1], reversed)
		hits = append(hits, pdf417RowHit{
			y:         y,
			x0:        x0,
			x1:        x1,
			reversed:  reversed,
			rowIdx:    rowIdx,
			cluster:   cIdx,
			dataCols:  dataCols,
			rowsDiv3:  rowsDiv3,
			rowsMod3:  rowsMod3,
			ecLevel:   ecLevel,
			codewords: dataCW,
		})
		i = endRun - 1
	}
	return hits
}

// detectPDF417WithGrayContext locates and decodes standard ISO/IEC 15438 PDF417
// symbols (upright or 180-degree rotated) from img/gray.
func detectPDF417WithGrayContext(ctx context.Context, img *image.NRGBA, gray []uint8, pageW, pageH float64) []ConvertedBarcode {
	if img == nil || ctx.Err() != nil {
		return nil
	}
	gray, w, h, ok := ensureExtGrayscale(img, gray)
	if !ok || w < 80 || h < 6 {
		return nil
	}
	scaleX, scaleY := resolveExtPageScale(w, h, pageW, pageH)

	// Build candidate horizontal scanlines from 1D ROIs + full-page sweep.
	rois := find1DBarcodeROIs(gray, w, h)
	type seedJob struct{ y, x0, x1 int }
	var seeds []seedJob
	for _, r := range rois {
		rh := r.y1 - r.y0
		step := max(2, rh/24)
		for y := r.y0 + 1; y < r.y1; y += step {
			seeds = append(seeds, seedJob{y: y, x0: r.x0, x1: r.x1})
		}
	}
	sweepStep := max(3, h/140)
	for y := sweepStep / 2; y < h; y += sweepStep {
		seeds = append(seeds, seedJob{y: y, x0: 0, x1: w})
	}

	type visitedRect struct {
		x0, y0, x1, y1 float64
	}
	var visited []visitedRect
	isVisited := func(x0, x1 float64, y int) bool {
		for _, vr := range visited {
			if float64(y) >= vr.y0-2 && float64(y) <= vr.y1+2 && x0 < vr.x1 && x1 > vr.x0 {
				return true
			}
		}
		return false
	}

	var out []ConvertedBarcode

	for _, job := range seeds {
		if ctx.Err() != nil {
			return nil
		}
		row := gray[job.y*w : (job.y+1)*w]
		runs := extractScanlineRuns(row, job.x0, job.x1)
		if len(runs) < 41 {
			continue
		}
		var seedHits []pdf417RowHit
		seedHits = append(seedHits, scanPDF417Line(runs, job.y, false)...)
		seedHits = append(seedHits, scanPDF417Line(reverseRuns(runs), job.y, true)...)

		for _, sh := range seedHits {
			if isVisited(sh.x0, sh.x1, sh.y) {
				continue
			}
			// Found a PDF417 row! Vertically scan every pixel row up and down
			// across this symbol's X span to capture ALL rows cleanly.
			sx0 := max(0, int(math.Floor(sh.x0))-16)
			sx1 := min(w, int(math.Ceil(sh.x1))+16)

			allHits := []pdf417RowHit{sh}
			minX, maxX := sh.x0, sh.x1
			minY, maxY := sh.y, sh.y

			probeLine := func(py int) bool {
				pRow := gray[py*w : (py+1)*w]
				pRuns := extractScanlineRuns(pRow, sx0, sx1)
				if len(pRuns) < 41 {
					return false
				}
				var ph []pdf417RowHit
				if sh.reversed {
					ph = scanPDF417Line(reverseRuns(pRuns), py, true)
				} else {
					ph = scanPDF417Line(pRuns, py, false)
				}
				matched := false
				for _, hit := range ph {
					if hit.dataCols != sh.dataCols {
						continue
					}
					if hit.x1 < minX-16 || hit.x0 > maxX+16 {
						continue
					}
					allHits = append(allHits, hit)
					if hit.x0 < minX {
						minX = hit.x0
					}
					if hit.x1 > maxX {
						maxX = hit.x1
					}
					if py < minY {
						minY = py
					}
					if py > maxY {
						maxY = py
					}
					matched = true
				}
				return matched
			}

			// Scan upward until 12 consecutive non-matching pixel rows.
			miss := 0
			for py := sh.y - 1; py >= 0 && miss < 12; py-- {
				if probeLine(py) {
					miss = 0
				} else {
					miss++
				}
			}
			// Scan downward until 12 consecutive non-matching pixel rows.
			miss = 0
			for py := sh.y + 1; py < h && miss < 12; py++ {
				if probeLine(py) {
					miss = 0
				} else {
					miss++
				}
			}

			visited = append(visited, visitedRect{
				x0: minX, y0: float64(minY), x1: maxX, y1: float64(maxY),
			})

			if val, ok := assembleAndDecodePDF417(allHits, sh.dataCols); ok {
				out = append(out, ConvertedBarcode{
					Format:     "PDF417",
					Value:      val,
					X:          minX * scaleX,
					Y:          float64(minY) * scaleY,
					W:          math.Max(0, maxX-minX) * scaleX,
					H:          float64(max(1, maxY-minY+1)) * scaleY,
					Confidence: 0.98,
				})
			}
		}
	}
	return dedupeBarcodes(out)
}

func assembleAndDecodePDF417(hits []pdf417RowHit, dataCols int) (string, bool) {
	if len(hits) == 0 {
		return "", false
	}
	div3Votes := make(map[int]int)
	mod3Votes := make(map[int]int)
	ecVotes := make(map[int]int)
	// Majority vote per (rowIdx, col) codeword across all scanlines.
	rowColVotes := make(map[int][]map[int]int)

	for _, h := range hits {
		if h.rowsDiv3 >= 0 {
			div3Votes[h.rowsDiv3]++
		}
		if h.rowsMod3 >= 0 {
			mod3Votes[h.rowsMod3]++
		}
		if h.ecLevel >= 0 {
			ecVotes[h.ecLevel]++
		}
		cols := rowColVotes[h.rowIdx]
		if cols == nil {
			cols = make([]map[int]int, dataCols)
			for c := 0; c < dataCols; c++ {
				cols[c] = make(map[int]int)
			}
			rowColVotes[h.rowIdx] = cols
		}
		for c := 0; c < dataCols; c++ {
			cols[c][h.codewords[c]]++
		}
	}

	bestVote := func(m map[int]int) (int, bool) {
		bestK, bestC := -1, 0
		for k, cnt := range m {
			if cnt > bestC {
				bestC = cnt
				bestK = k
			}
		}
		return bestK, bestC > 0
	}

	rowsDiv3, ok1 := bestVote(div3Votes)
	rowsMod3, ok2 := bestVote(mod3Votes)
	ecLevel, ok3 := bestVote(ecVotes)
	if !ok1 || !ok2 || !ok3 {
		return "", false
	}
	numRows := rowsDiv3*3 + rowsMod3 + 1
	if numRows < 3 || numRows > 90 {
		return "", false
	}
	ecCount := 1 << uint(ecLevel+1)
	totalSlots := numRows * dataCols
	if totalSlots > 928 || ecCount >= totalSlots {
		return "", false
	}

	allCW := make([]int, totalSlots)
	missingRows := 0
	for r := 0; r < numRows; r++ {
		cols := rowColVotes[r]
		if cols == nil {
			missingRows++
			continue
		}
		for c := 0; c < dataCols; c++ {
			v, _ := bestVote(cols[c])
			if v < 0 {
				v = 0
			}
			allCW[r*dataCols+c] = v
		}
	}
	// If too many codewords are missing, RS cannot recover.
	if missingRows*dataCols > ecCount/2 {
		return "", false
	}

	if !rsCorrectGF929(allCW, ecCount) {
		return "", false
	}
	return decodePDF417DataCodewords(allCW, ecCount)
}

// ============================================================================
// 4. Extended Pure-Go 1D Barcodes: EAN-8, ITF / ITF-14, and Codabar
// ============================================================================

func detect1DBarcodesExtended(ctx context.Context, gray []uint8, w, h int, scaleX, scaleY float64) []ConvertedBarcode {
	rois := find1DBarcodeROIs(gray, w, h)

	type scanJob struct {
		y, x0, x1 int
		roi       *barcodeROI
	}
	var jobs []scanJob
	for ri := range rois {
		r := &rois[ri]
		rh := r.y1 - r.y0
		for k := 1; k <= 7; k++ {
			y := r.y0 + (rh*k)/8
			if y >= 0 && y < h {
				jobs = append(jobs, scanJob{y: y, x0: r.x0, x1: r.x1, roi: r})
			}
		}
	}
	stepY := max(6, h/60)
	for y := stepY / 2; y < h; y += stepY {
		jobs = append(jobs, scanJob{y: y, x0: 0, x1: w})
	}

	type bcAgg struct {
		format     string
		value      string
		minX, maxX float64
		minY, maxY int
		hits       int
		bestScore  float64
		roi        *barcodeROI
	}
	type aggKey struct{ format, value string }
	aggs := make(map[aggKey]*bcAgg)

	recordHit := func(hit decoded1DHit, roi *barcodeROI) {
		k := aggKey{hit.format, hit.value}
		a := aggs[k]
		if a == nil {
			a = &bcAgg{
				format:    hit.format,
				value:     hit.value,
				minX:      hit.x0,
				maxX:      hit.x1,
				minY:      hit.y,
				maxY:      hit.y,
				bestScore: hit.score,
				roi:       roi,
			}
			aggs[k] = a
		}
		a.hits++
		if hit.x0 < a.minX {
			a.minX = hit.x0
		}
		if hit.x1 > a.maxX {
			a.maxX = hit.x1
		}
		if hit.y < a.minY {
			a.minY = hit.y
		}
		if hit.y > a.maxY {
			a.maxY = hit.y
		}
		if hit.score > a.bestScore {
			a.bestScore = hit.score
		}
		if a.roi == nil && roi != nil {
			a.roi = roi
		}
	}

	for _, job := range jobs {
		if ctx.Err() != nil {
			return nil
		}
		row := gray[job.y*w : (job.y+1)*w]
		runs := extractScanlineRuns(row, job.x0, job.x1)
		// Shortest supported extended 1D barcode (Codabar with 1 char) has 23 runs.
		if len(runs) < 23 {
			continue
		}
		tryScan := func(r []barcodeRun, reversed bool) {
			for _, hit := range decodeEAN8Runs(r, job.y, reversed) {
				recordHit(hit, job.roi)
			}
			for _, hit := range decodeITFRuns(r, job.y, reversed) {
				recordHit(hit, job.roi)
			}
			for _, hit := range decodeCodabarRuns(r, job.y, reversed) {
				recordHit(hit, job.roi)
			}
		}
		tryScan(runs, false)
		tryScan(reverseRuns(runs), true)
	}

	if len(aggs) == 0 {
		return nil
	}

	out := make([]ConvertedBarcode, 0, len(aggs))
	for _, a := range aggs {
		// Require >=2 scanline confirmations for formats without strong checksums.
		if a.format == "ITF" && len(a.value) != 14 && a.hits < 2 {
			continue
		}
		// Codabar has no checksum, and text strokes decode as short Codabar
		// ("A9A" over a paragraph of prose): one data character is never
		// enough, and fewer than three need more scanlines to agree.
		if a.format == "CODABAR" && (len(a.value) < 4 || (a.hits < 2 && len(a.value) < 5)) {
			continue
		}
		y0, y1 := a.minY, a.maxY+1
		if a.roi != nil {
			if a.roi.y0 < y0 {
				y0 = a.roi.y0
			}
			if a.roi.y1 > y1 {
				y1 = a.roi.y1
			}
		}
		px0 := max(0, int(math.Floor(a.minX)))
		px1 := min(w, int(math.Ceil(a.maxX)))
		if px1 > px0+10 {
			y0, y1 = refine1DVerticalBounds(gray, w, h, px0, px1, y0, y1)
		}
		conf := math.Min(0.99, 0.72+0.05*float64(min(a.hits, 5)))
		if a.bestScore > conf {
			conf = a.bestScore
		}
		out = append(out, ConvertedBarcode{
			Format:     a.format,
			Value:      a.value,
			X:          a.minX * scaleX,
			Y:          float64(y0) * scaleY,
			W:          math.Max(0, a.maxX-a.minX) * scaleX,
			H:          float64(max(1, y1-y0)) * scaleY,
			Confidence: math.Round(conf*100) / 100,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if math.Abs(out[i].Y-out[j].Y) > 4 {
			return out[i].Y < out[j].Y
		}
		return out[i].X < out[j].X
	})
	return out
}

// --- EAN-8 (ISO/IEC 15420) ---

func decodeEAN8Runs(runs []barcodeRun, y int, reversed bool) []decoded1DHit {
	var hits []decoded1DHit
	n := len(runs)
	// EAN-8 has exactly 43 runs (67 modules):
	// 3 (L guard) + 16 (4 L-digits) + 5 (C guard) + 16 (4 R-digits) + 3 (R guard).
	for i := 0; i+43 <= n; i++ {
		if !runs[i].black {
			continue
		}
		// Left guard: 1 1 1 (B S B).
		lg := runs[i].width + runs[i+1].width + runs[i+2].width
		m := lg / 3.0
		if m < 0.7 {
			continue
		}
		if math.Abs(runs[i].width/m-1) > 0.65 ||
			math.Abs(runs[i+1].width/m-1) > 0.65 ||
			math.Abs(runs[i+2].width/m-1) > 0.65 {
			continue
		}
		// Quiet zone before left guard (>= 3.5 modules white).
		if i > 0 && (runs[i-1].black || runs[i-1].width < m*3.5) {
			continue
		}

		// Estimate overall module width across full 67-module symbol.
		totalW := 0.0
		for k := 0; k < 43; k++ {
			totalW += runs[i+k].width
		}
		symMod := totalW / 67.0
		if symMod < m*0.65 || symMod > m*1.55 {
			continue
		}

		// Center guard at offset 19..23: 1 1 1 1 1 (S B S B S).
		cgOK := true
		for k := 19; k < 24; k++ {
			if math.Abs(runs[i+k].width/symMod-1) > 0.70 {
				cgOK = false
				break
			}
		}
		if !cgOK {
			continue
		}

		// Right guard at offset 40..42: 1 1 1 (B S B).
		rgOK := true
		for k := 40; k < 43; k++ {
			if math.Abs(runs[i+k].width/symMod-1) > 0.70 {
				rgOK = false
				break
			}
		}
		if !rgOK {
			continue
		}
		// Quiet zone after right guard.
		if i+43 < n && (runs[i+43].black || runs[i+43].width < symMod*3.5) {
			continue
		}

		var digits [8]int
		ok := true
		// 4 left digits (L-code only).
		for d := 0; d < 4; d++ {
			off := i + 3 + d*4
			dig, _, dok := matchEANDigit(runs[off:off+4], false, symMod)
			if !dok {
				ok = false
				break
			}
			digits[d] = dig
		}
		if !ok {
			continue
		}
		// 4 right digits (R-code = same run widths as L-code).
		for d := 0; d < 4; d++ {
			off := i + 24 + d*4
			dig, _, dok := matchEANDigit(runs[off:off+4], false, symMod)
			if !dok {
				ok = false
				break
			}
			digits[4+d] = dig
		}
		if !ok {
			continue
		}

		// Verify EAN-8 Mod-10 checksum (weights 3,1,3,1,3,1,3,1).
		sum := 0
		for d := 0; d < 8; d++ {
			if d%2 == 0 {
				sum += digits[d] * 3
			} else {
				sum += digits[d]
			}
		}
		if sum%10 != 0 {
			continue
		}

		var b strings.Builder
		for d := 0; d < 8; d++ {
			b.WriteByte(byte('0' + digits[d]))
		}
		x0, x1 := runsSpanX(runs[i], runs[i+42], reversed)
		hits = append(hits, decoded1DHit{
			format: "EAN-8",
			value:  b.String(),
			x0:     x0,
			x1:     x1,
			y:      y,
			score:  0.96,
		})
		i += 42
	}
	return hits
}

// --- ITF / Interleaved 2 of 5 (ISO/IEC 16390) & ITF-14 ---

// 5-bit patterns (bit 4 = element 0 .. bit 0 = element 4; 1=wide, 0=narrow).
var itfDigitPatterns = [10]uint8{
	0b00110, // 0: NNWWN
	0b10001, // 1: WNNNW
	0b01001, // 2: NWNNW
	0b11000, // 3: WWNNN
	0b00101, // 4: NNWNW
	0b10100, // 5: WNWNN
	0b01100, // 6: NWWNN
	0b00011, // 7: NNNWW
	0b10010, // 8: WNNWN
	0b01010, // 9: NWNWN
}

var itfPatternToDigit = func() [32]int8 {
	var m [32]int8
	for i := range m {
		m[i] = -1
	}
	for d, pat := range itfDigitPatterns {
		m[pat] = int8(d)
	}
	return m
}()

func decodeITF5Elements(w [5]float64) (digit int, narrowAvg, wideAvg float64, ok bool) {
	var idx [5]int
	for i := 0; i < 5; i++ {
		idx[i] = i
	}
	// Sort indices descending by width.
	for i := 1; i < 5; i++ {
		cur := idx[i]
		j := i - 1
		for j >= 0 && w[idx[j]] < w[cur] {
			idx[j+1] = idx[j]
			j--
		}
		idx[j+1] = cur
	}
	minWide := w[idx[1]]
	maxWide := w[idx[0]]
	maxNarrow := w[idx[2]]
	minNarrow := w[idx[4]]
	if minNarrow <= 0.3 || minWide < maxNarrow*1.50 {
		return -1, 0, 0, false
	}
	if maxWide > minWide*2.1 || maxNarrow > minNarrow*2.2 {
		return -1, 0, 0, false
	}
	pat := uint8((1 << uint(4-idx[0])) | (1 << uint(4-idx[1])))
	d := itfPatternToDigit[pat]
	if d < 0 {
		return -1, 0, 0, false
	}
	wideAvg = (w[idx[0]] + w[idx[1]]) * 0.5
	narrowAvg = (w[idx[2]] + w[idx[3]] + w[idx[4]]) / 3.0
	return int(d), narrowAvg, wideAvg, true
}

func validateITF14Checksum(s string) bool {
	if len(s) != 14 {
		return false
	}
	sum := 0
	for i := 0; i < 14; i++ {
		d := int(s[i] - '0')
		if d < 0 || d > 9 {
			return false
		}
		if i%2 == 0 {
			sum += d * 3
		} else {
			sum += d
		}
	}
	return sum%10 == 0
}

func decodeITFRuns(runs []barcodeRun, y int, reversed bool) []decoded1DHit {
	var hits []decoded1DHit
	n := len(runs)
	// Minimum 4-digit ITF has start(4) + 2*10 + stop(3) = 27 runs.
	for i := 0; i+27 <= n; i++ {
		if !runs[i].black {
			continue
		}
		// Start pattern: 4 narrow elements (B S B S).
		s0, s1, s2, s3 := runs[i].width, runs[i+1].width, runs[i+2].width, runs[i+3].width
		nAvg := (s0 + s1 + s2 + s3) * 0.25
		if nAvg < 0.7 {
			continue
		}
		if math.Abs(s0-nAvg) > nAvg*0.55 || math.Abs(s1-nAvg) > nAvg*0.55 ||
			math.Abs(s2-nAvg) > nAvg*0.55 || math.Abs(s3-nAvg) > nAvg*0.55 {
			continue
		}
		// Leading quiet zone (>= 4.5 narrow modules white; ISO/IEC 16390 prevents short-reads).
		if i > 0 && (runs[i-1].black || runs[i-1].width < nAvg*4.5) {
			continue
		}

		var buf strings.Builder
		pos := i + 4
		wAvg := 0.0
		refN := nAvg
		valid := false
		endRun := pos

		for pairs := 0; pairs <= 12; pairs++ {
			// Check for stop pattern B(W) S(N) B(N) once we have >= 4 digits (2 pairs).
			// Require trailing quiet zone strictly wider than an internal wide space
			// (>= max(5.0*refN, 2.2*wAvg)) so a following pair starting with B(W)S(N)B(N)S(W)
			// (e.g. "56") cannot trigger a premature short-read.
			if pairs >= 2 && pos+3 <= n && runs[pos].black {
				stB0 := runs[pos].width
				stS0 := runs[pos+1].width
				stB1 := runs[pos+2].width
				if wAvg > 0 &&
					stB0 >= wAvg*0.60 && stB0 <= wAvg*1.60 &&
					stS0 >= refN*0.45 && stS0 <= refN*1.75 &&
					stB1 >= refN*0.45 && stB1 <= refN*1.75 &&
					stB0 >= math.Max(stS0, stB1)*1.50 {
					endRun = pos + 3
					minQZ := math.Max(refN*5.0, wAvg*2.2)
					if endRun >= n || (!runs[endRun].black && runs[endRun].width >= minQZ) {
						valid = true
						break
					}
				}
			}
			if pairs == 12 || pos+10 > n {
				break
			}
			var bars, spaces [5]float64
			for k := 0; k < 5; k++ {
				bars[k] = runs[pos+k*2].width
				spaces[k] = runs[pos+k*2+1].width
			}
			dB, bn, bw, bok := decodeITF5Elements(bars)
			if !bok {
				break
			}
			dS, sn, sw, sok := decodeITF5Elements(spaces)
			if !sok {
				break
			}
			pairN := (bn + sn) * 0.5
			pairW := (bw + sw) * 0.5
			if pairN < refN*0.50 || pairN > refN*1.90 {
				break
			}
			if wAvg == 0 {
				if pairW < refN*1.60 || pairW > refN*4.2 {
					break
				}
				wAvg = pairW
			} else if pairW < wAvg*0.55 || pairW > wAvg*1.85 {
				break
			}
			refN = (refN*3 + pairN) * 0.25
			wAvg = (wAvg*3 + pairW) * 0.25
			buf.WriteByte(byte('0' + dB))
			buf.WriteByte(byte('0' + dS))
			pos += 10
		}

		if valid {
			val := buf.String()
			if len(val) < 4 || len(val) > 24 || len(val)%2 != 0 {
				continue
			}
			// Enforce GS1 ITF-14 check digit when 14 digits are decoded.
			score := 0.88
			if len(val) == 14 {
				if !validateITF14Checksum(val) {
					continue
				}
				score = 0.96
			}
			x0, x1 := runsSpanX(runs[i], runs[endRun-1], reversed)
			hits = append(hits, decoded1DHit{
				format: "ITF",
				value:  val,
				x0:     x0,
				x1:     x1,
				y:      y,
				score:  score,
			})
			i = endRun - 1
		}
	}
	return hits
}

// --- Codabar (ANSI/AIM BC3-1995 / EN 798) ---

type codabarEntry struct {
	ch      byte
	pattern uint8 // 7-bit mask: bit 6 = B0, bit 5 = S0 .. bit 0 = B3 (1=wide, 0=narrow)
}

var codabarTable = [20]codabarEntry{
	{'0', 0b0000011}, {'1', 0b0000110}, {'2', 0b0001001}, {'3', 0b1100000},
	{'4', 0b0010010}, {'5', 0b1000010}, {'6', 0b0100001}, {'7', 0b0100100},
	{'8', 0b0110000}, {'9', 0b1001000}, {'-', 0b0001100}, {'$', 0b0011000},
	{':', 0b1000101}, {'/', 0b1010001}, {'.', 0b1010100}, {'+', 0b0010101},
	{'A', 0b0011010}, {'B', 0b0101001}, {'C', 0b0001011}, {'D', 0b0001110},
}

var codabarLookup = func() [128]byte {
	var m [128]byte
	for _, e := range codabarTable {
		m[e.pattern] = e.ch
	}
	return m
}()

func isCodabarStartStop(ch byte) bool {
	return ch == 'A' || ch == 'B' || ch == 'C' || ch == 'D'
}

// decodeCodabarStart attempts to decode runs[0..6] as one of the 4 Codabar
// start/stop characters (A, B, C, D), each of which has 1 wide + 3 narrow bars
// and 2 wide + 1 narrow spaces, establishing separate bar and space thresholds.
func decodeCodabarStart(runs []barcodeRun) (ch byte, bNarrow, bWide, sNarrow, sWide float64, ok bool) {
	if len(runs) < 7 || !runs[0].black {
		return 0, 0, 0, 0, 0, false
	}
	// Find widest bar among B0, B1, B2, B3 (offsets 0, 2, 4, 6).
	maxBIdx := 0
	for k := 1; k < 4; k++ {
		if runs[k*2].width > runs[maxBIdx*2].width {
			maxBIdx = k
		}
	}
	bWide = runs[maxBIdx*2].width
	maxNarrowB, minNarrowB := 0.0, 1e9
	sumNarrowB := 0.0
	for k := 0; k < 4; k++ {
		if k == maxBIdx {
			continue
		}
		w := runs[k*2].width
		sumNarrowB += w
		if w > maxNarrowB {
			maxNarrowB = w
		}
		if w < minNarrowB {
			minNarrowB = w
		}
	}
	bNarrow = sumNarrowB / 3.0
	if minNarrowB <= 0.3 || bWide < maxNarrowB*1.45 || maxNarrowB > minNarrowB*2.2 {
		return 0, 0, 0, 0, 0, false
	}

	// Find narrowest space among S0, S1, S2 (offsets 1, 3, 5).
	minSIdx := 0
	for k := 1; k < 3; k++ {
		if runs[k*2+1].width < runs[minSIdx*2+1].width {
			minSIdx = k
		}
	}
	sNarrow = runs[minSIdx*2+1].width
	minWideS, maxWideS := 1e9, 0.0
	sumWideS := 0.0
	for k := 0; k < 3; k++ {
		if k == minSIdx {
			continue
		}
		w := runs[k*2+1].width
		sumWideS += w
		if w < minWideS {
			minWideS = w
		}
		if w > maxWideS {
			maxWideS = w
		}
	}
	sWide = sumWideS * 0.5
	if sNarrow <= 0.3 || minWideS < sNarrow*1.45 || maxWideS > minWideS*2.2 {
		return 0, 0, 0, 0, 0, false
	}
	// Cross-check bar/space scale consistency.
	if bNarrow > sNarrow*2.4 || sNarrow > bNarrow*2.4 {
		return 0, 0, 0, 0, 0, false
	}

	var pat uint8
	pat |= 1 << uint(6-maxBIdx*2)
	for k := 0; k < 3; k++ {
		if k != minSIdx {
			pat |= 1 << uint(6-(k*2+1))
		}
	}
	c := codabarLookup[pat]
	if !isCodabarStartStop(c) {
		return 0, 0, 0, 0, 0, false
	}
	return c, bNarrow, bWide, sNarrow, sWide, true
}

func decodeCodabarCharWithThresh(runs []barcodeRun, bThresh, sThresh, bNarrow, bWide, sNarrow, sWide float64) (byte, bool) {
	if len(runs) < 7 || !runs[0].black {
		return 0, false
	}
	var pat uint8
	for i := 0; i < 7; i++ {
		w := runs[i].width
		if i%2 == 0 {
			// Bar element
			if w >= bThresh {
				if w < bWide*0.55 || w > bWide*1.85 {
					return 0, false
				}
				pat |= 1 << uint(6-i)
			} else {
				if w < bNarrow*0.40 || w > bNarrow*1.90 {
					return 0, false
				}
			}
		} else {
			// Space element
			if w >= sThresh {
				if w < sWide*0.55 || w > sWide*1.85 {
					return 0, false
				}
				pat |= 1 << uint(6-i)
			} else {
				if w < sNarrow*0.40 || w > sNarrow*1.90 {
					return 0, false
				}
			}
		}
	}
	c := codabarLookup[pat]
	if c == 0 {
		return 0, false
	}
	return c, true
}

func decodeCodabarRuns(runs []barcodeRun, y int, reversed bool) []decoded1DHit {
	var hits []decoded1DHit
	n := len(runs)
	// Shortest Codabar (Start + 1 data + Stop) has 7 + 1 + 7 + 1 + 7 = 23 runs.
	for i := 0; i+23 <= n; i++ {
		if !runs[i].black {
			continue
		}
		startCh, bN, bW, sN, sW, ok := decodeCodabarStart(runs[i : i+7])
		if !ok {
			continue
		}
		nAvg := (bN + sN) * 0.5
		// Leading quiet zone (>= 2.2 narrow modules white).
		if i > 0 && (runs[i-1].black || runs[i-1].width < nAvg*2.2) {
			continue
		}
		bThresh := (bN + bW) * 0.5
		sThresh := (sN + sW) * 0.5

		var buf strings.Builder
		buf.WriteByte(startCh)
		pos := i + 7
		valid := false
		endRun := pos

		for pos+8 <= n {
			// Inter-character white gap.
			gap := runs[pos]
			if gap.black || gap.width < sN*0.30 || gap.width > sW*1.85 {
				break
			}
			pos++
			if pos+7 > n {
				break
			}
			ch, cok := decodeCodabarCharWithThresh(runs[pos:pos+7], bThresh, sThresh, bN, bW, sN, sW)
			if !cok {
				break
			}
			buf.WriteByte(ch)
			pos += 7
			if isCodabarStartStop(ch) {
				endRun = pos
				// Require trailing quiet zone and at least 1 data character between start & stop.
				if buf.Len() >= 3 && (endRun >= n || (!runs[endRun].black && runs[endRun].width >= nAvg*2.2)) {
					valid = true
				}
				break
			}
			if buf.Len() > 64 {
				break
			}
		}

		if valid {
			x0, x1 := runsSpanX(runs[i], runs[endRun-1], reversed)
			hits = append(hits, decoded1DHit{
				format: "CODABAR",
				value:  buf.String(),
				x0:     x0,
				x1:     x1,
				y:      y,
				score:  0.90,
			})
			i = endRun - 1
		}
	}
	return hits
}

// Exact ISO/IEC 15438 Table A.1 PDF417 17-module codeword patterns across
// clusters 0 (index 0), 3 (index 1), and 6 (index 2), all 929 codewords each.
var pdf417Patterns = [3][929]uint32{
	// Cluster 0
	{
		0x1d5c0, 0x1eaf0, 0x1f57c, 0x1d4e0, 0x1ea78, 0x1f53e, 0x1a8c0, 0x1d470, 0x1a860, 0x15040,
		0x1a830, 0x15020, 0x1adc0, 0x1d6f0, 0x1eb7c, 0x1ace0, 0x1d678, 0x1eb3e, 0x158c0, 0x1ac70,
		0x15860, 0x15dc0, 0x1aef0, 0x1d77c, 0x15ce0, 0x1ae78, 0x1d73e, 0x15c70, 0x1ae3c, 0x15ef0,
		0x1af7c, 0x15e78, 0x1af3e, 0x15f7c, 0x1f5fa, 0x1d2e0, 0x1e978, 0x1f4be, 0x1a4c0, 0x1d270,
		0x1e93c, 0x1a460, 0x1d238, 0x14840, 0x1a430, 0x1d21c, 0x14820, 0x1a418, 0x14810, 0x1a6e0,
		0x1d378, 0x1e9be, 0x14cc0, 0x1a670, 0x1d33c, 0x14c60, 0x1a638, 0x1d31e, 0x14c30, 0x1a61c,
		0x14ee0, 0x1a778, 0x1d3be, 0x14e70, 0x1a73c, 0x14e38, 0x1a71e, 0x14f78, 0x1a7be, 0x14f3c,
		0x14f1e, 0x1a2c0, 0x1d170, 0x1e8bc, 0x1a260, 0x1d138, 0x1e89e, 0x14440, 0x1a230, 0x1d11c,
		0x14420, 0x1a218, 0x14410, 0x14408, 0x146c0, 0x1a370, 0x1d1bc, 0x14660, 0x1a338, 0x1d19e,
		0x14630, 0x1a31c, 0x14618, 0x1460c, 0x14770, 0x1a3bc, 0x14738, 0x1a39e, 0x1471c, 0x147bc,
		0x1a160, 0x1d0b8, 0x1e85e, 0x14240, 0x1a130, 0x1d09c, 0x14220, 0x1a118, 0x1d08e, 0x14210,
		0x1a10c, 0x14208, 0x1a106, 0x14360, 0x1a1b8, 0x1d0de, 0x14330, 0x1a19c, 0x14318, 0x1a18e,
		0x1430c, 0x14306, 0x1a1de, 0x1438e, 0x14140, 0x1a0b0, 0x1d05c, 0x14120, 0x1a098, 0x1d04e,
		0x14110, 0x1a08c, 0x14108, 0x1a086, 0x14104, 0x141b0, 0x14198, 0x1418c, 0x140a0, 0x1d02e,
		0x1a04c, 0x1a046, 0x14082, 0x1cae0, 0x1e578, 0x1f2be, 0x194c0, 0x1ca70, 0x1e53c, 0x19460,
		0x1ca38, 0x1e51e, 0x12840, 0x19430, 0x12820, 0x196e0, 0x1cb78, 0x1e5be, 0x12cc0, 0x19670,
		0x1cb3c, 0x12c60, 0x19638, 0x12c30, 0x12c18, 0x12ee0, 0x19778, 0x1cbbe, 0x12e70, 0x1973c,
		0x12e38, 0x12e1c, 0x12f78, 0x197be, 0x12f3c, 0x12fbe, 0x1dac0, 0x1ed70, 0x1f6bc, 0x1da60,
		0x1ed38, 0x1f69e, 0x1b440, 0x1da30, 0x1ed1c, 0x1b420, 0x1da18, 0x1ed0e, 0x1b410, 0x1da0c,
		0x192c0, 0x1c970, 0x1e4bc, 0x1b6c0, 0x19260, 0x1c938, 0x1e49e, 0x1b660, 0x1db38, 0x1ed9e,
		0x16c40, 0x12420, 0x19218, 0x1c90e, 0x16c20, 0x1b618, 0x16c10, 0x126c0, 0x19370, 0x1c9bc,
		0x16ec0, 0x12660, 0x19338, 0x1c99e, 0x16e60, 0x1b738, 0x1db9e, 0x16e30, 0x12618, 0x16e18,
		0x12770, 0x193bc, 0x16f70, 0x12738, 0x1939e, 0x16f38, 0x1b79e, 0x16f1c, 0x127bc, 0x16fbc,
		0x1279e, 0x16f9e, 0x1d960, 0x1ecb8, 0x1f65e, 0x1b240, 0x1d930, 0x1ec9c, 0x1b220, 0x1d918,
		0x1ec8e, 0x1b210, 0x1d90c, 0x1b208, 0x1b204, 0x19160, 0x1c8b8, 0x1e45e, 0x1b360, 0x19130,
		0x1c89c, 0x16640, 0x12220, 0x1d99c, 0x1c88e, 0x16620, 0x12210, 0x1910c, 0x16610, 0x1b30c,
		0x19106, 0x12204, 0x12360, 0x191b8, 0x1c8de, 0x16760, 0x12330, 0x1919c, 0x16730, 0x1b39c,
		0x1918e, 0x16718, 0x1230c, 0x12306, 0x123b8, 0x191de, 0x167b8, 0x1239c, 0x1679c, 0x1238e,
		0x1678e, 0x167de, 0x1b140, 0x1d8b0, 0x1ec5c, 0x1b120, 0x1d898, 0x1ec4e, 0x1b110, 0x1d88c,
		0x1b108, 0x1d886, 0x1b104, 0x1b102, 0x12140, 0x190b0, 0x1c85c, 0x16340, 0x12120, 0x19098,
		0x1c84e, 0x16320, 0x1b198, 0x1d8ce, 0x16310, 0x12108, 0x19086, 0x16308, 0x1b186, 0x16304,
		0x121b0, 0x190dc, 0x163b0, 0x12198, 0x190ce, 0x16398, 0x1b1ce, 0x1638c, 0x12186, 0x16386,
		0x163dc, 0x163ce, 0x1b0a0, 0x1d858, 0x1ec2e, 0x1b090, 0x1d84c, 0x1b088, 0x1d846, 0x1b084,
		0x1b082, 0x120a0, 0x19058, 0x1c82e, 0x161a0, 0x12090, 0x1904c, 0x16190, 0x1b0cc, 0x19046,
		0x16188, 0x12084, 0x16184, 0x12082, 0x120d8, 0x161d8, 0x161cc, 0x161c6, 0x1d82c, 0x1d826,
		0x1b042, 0x1902c, 0x12048, 0x160c8, 0x160c4, 0x160c2, 0x18ac0, 0x1c570, 0x1e2bc, 0x18a60,
		0x1c538, 0x11440, 0x18a30, 0x1c51c, 0x11420, 0x18a18, 0x11410, 0x11408, 0x116c0, 0x18b70,
		0x1c5bc, 0x11660, 0x18b38, 0x1c59e, 0x11630, 0x18b1c, 0x11618, 0x1160c, 0x11770, 0x18bbc,
		0x11738, 0x18b9e, 0x1171c, 0x117bc, 0x1179e, 0x1cd60, 0x1e6b8, 0x1f35e, 0x19a40, 0x1cd30,
		0x1e69c, 0x19a20, 0x1cd18, 0x1e68e, 0x19a10, 0x1cd0c, 0x19a08, 0x1cd06, 0x18960, 0x1c4b8,
		0x1e25e, 0x19b60, 0x18930, 0x1c49c, 0x13640, 0x11220, 0x1cd9c, 0x1c48e, 0x13620, 0x19b18,
		0x1890c, 0x13610, 0x11208, 0x13608, 0x11360, 0x189b8, 0x1c4de, 0x13760, 0x11330, 0x1cdde,
		0x13730, 0x19b9c, 0x1898e, 0x13718, 0x1130c, 0x1370c, 0x113b8, 0x189de, 0x137b8, 0x1139c,
		0x1379c, 0x1138e, 0x113de, 0x137de, 0x1dd40, 0x1eeb0, 0x1f75c, 0x1dd20, 0x1ee98, 0x1f74e,
		0x1dd10, 0x1ee8c, 0x1dd08, 0x1ee86, 0x1dd04, 0x19940, 0x1ccb0, 0x1e65c, 0x1bb40, 0x19920,
		0x1eedc, 0x1e64e, 0x1bb20, 0x1dd98, 0x1eece, 0x1bb10, 0x19908, 0x1cc86, 0x1bb08, 0x1dd86,
		0x19902, 0x11140, 0x188b0, 0x1c45c, 0x13340, 0x11120, 0x18898, 0x1c44e, 0x17740, 0x13320,
		0x19998, 0x1ccce, 0x17720, 0x1bb98, 0x1ddce, 0x18886, 0x17710, 0x13308, 0x19986, 0x17708,
		0x11102, 0x111b0, 0x188dc, 0x133b0, 0x11198, 0x188ce, 0x177b0, 0x13398, 0x199ce, 0x17798,
		0x1bbce, 0x11186, 0x13386, 0x111dc, 0x133dc, 0x111ce, 0x177dc, 0x133ce, 0x1dca0, 0x1ee58,
		0x1f72e, 0x1dc90, 0x1ee4c, 0x1dc88, 0x1ee46, 0x1dc84, 0x1dc82, 0x198a0, 0x1cc58, 0x1e62e,
		0x1b9a0, 0x19890, 0x1ee6e, 0x1b990, 0x1dccc, 0x1cc46, 0x1b988, 0x19884, 0x1b984, 0x19882,
		0x1b982, 0x110a0, 0x18858, 0x1c42e, 0x131a0, 0x11090, 0x1884c, 0x173a0, 0x13190, 0x198cc,
		0x18846, 0x17390, 0x1b9cc, 0x11084, 0x17388, 0x13184, 0x11082, 0x13182, 0x110d8, 0x1886e,
		0x131d8, 0x110cc, 0x173d8, 0x131cc, 0x110c6, 0x173cc, 0x131c6, 0x110ee, 0x173ee, 0x1dc50,
		0x1ee2c, 0x1dc48, 0x1ee26, 0x1dc44, 0x1dc42, 0x19850, 0x1cc2c, 0x1b8d0, 0x19848, 0x1cc26,
		0x1b8c8, 0x1dc66, 0x1b8c4, 0x19842, 0x1b8c2, 0x11050, 0x1882c, 0x130d0, 0x11048, 0x18826,
		0x171d0, 0x130c8, 0x19866, 0x171c8, 0x1b8e6, 0x11042, 0x171c4, 0x130c2, 0x171c2, 0x130ec,
		0x171ec, 0x171e6, 0x1ee16, 0x1dc22, 0x1cc16, 0x19824, 0x19822, 0x11028, 0x13068, 0x170e8,
		0x11022, 0x13062, 0x18560, 0x10a40, 0x18530, 0x10a20, 0x18518, 0x1c28e, 0x10a10, 0x1850c,
		0x10a08, 0x18506, 0x10b60, 0x185b8, 0x1c2de, 0x10b30, 0x1859c, 0x10b18, 0x1858e, 0x10b0c,
		0x10b06, 0x10bb8, 0x185de, 0x10b9c, 0x10b8e, 0x10bde, 0x18d40, 0x1c6b0, 0x1e35c, 0x18d20,
		0x1c698, 0x18d10, 0x1c68c, 0x18d08, 0x1c686, 0x18d04, 0x10940, 0x184b0, 0x1c25c, 0x11b40,
		0x10920, 0x1c6dc, 0x1c24e, 0x11b20, 0x18d98, 0x1c6ce, 0x11b10, 0x10908, 0x18486, 0x11b08,
		0x18d86, 0x10902, 0x109b0, 0x184dc, 0x11bb0, 0x10998, 0x184ce, 0x11b98, 0x18dce, 0x11b8c,
		0x10986, 0x109dc, 0x11bdc, 0x109ce, 0x11bce, 0x1cea0, 0x1e758, 0x1f3ae, 0x1ce90, 0x1e74c,
		0x1ce88, 0x1e746, 0x1ce84, 0x1ce82, 0x18ca0, 0x1c658, 0x19da0, 0x18c90, 0x1c64c, 0x19d90,
		0x1cecc, 0x1c646, 0x19d88, 0x18c84, 0x19d84, 0x18c82, 0x19d82, 0x108a0, 0x18458, 0x119a0,
		0x10890, 0x1c66e, 0x13ba0, 0x11990, 0x18ccc, 0x18446, 0x13b90, 0x19dcc, 0x10884, 0x13b88,
		0x11984, 0x10882, 0x11982, 0x108d8, 0x1846e, 0x119d8, 0x108cc, 0x13bd8, 0x119cc, 0x108c6,
		0x13bcc, 0x119c6, 0x108ee, 0x119ee, 0x13bee, 0x1ef50, 0x1f7ac, 0x1ef48, 0x1f7a6, 0x1ef44,
		0x1ef42, 0x1ce50, 0x1e72c, 0x1ded0, 0x1ef6c, 0x1e726, 0x1dec8, 0x1ef66, 0x1dec4, 0x1ce42,
		0x1dec2, 0x18c50, 0x1c62c, 0x19cd0, 0x18c48, 0x1c626, 0x1bdd0, 0x19cc8, 0x1ce66, 0x1bdc8,
		0x1dee6, 0x18c42, 0x1bdc4, 0x19cc2, 0x1bdc2, 0x10850, 0x1842c, 0x118d0, 0x10848, 0x18426,
		0x139d0, 0x118c8, 0x18c66, 0x17bd0, 0x139c8, 0x19ce6, 0x10842, 0x17bc8, 0x1bde6, 0x118c2,
		0x17bc4, 0x1086c, 0x118ec, 0x10866, 0x139ec, 0x118e6, 0x17bec, 0x139e6, 0x17be6, 0x1ef28,
		0x1f796, 0x1ef24, 0x1ef22, 0x1ce28, 0x1e716, 0x1de68, 0x1ef36, 0x1de64, 0x1ce22, 0x1de62,
		0x18c28, 0x1c616, 0x19c68, 0x18c24, 0x1bce8, 0x19c64, 0x18c22, 0x1bce4, 0x19c62, 0x1bce2,
		0x10828, 0x18416, 0x11868, 0x18c36, 0x138e8, 0x11864, 0x10822, 0x179e8, 0x138e4, 0x11862,
		0x179e4, 0x138e2, 0x179e2, 0x11876, 0x179f6, 0x1ef12, 0x1de34, 0x1de32, 0x19c34, 0x1bc74,
		0x1bc72, 0x11834, 0x13874, 0x178f4, 0x178f2, 0x10540, 0x10520, 0x18298, 0x10510, 0x10508,
		0x10504, 0x105b0, 0x10598, 0x1058c, 0x10586, 0x105dc, 0x105ce, 0x186a0, 0x18690, 0x1c34c,
		0x18688, 0x1c346, 0x18684, 0x18682, 0x104a0, 0x18258, 0x10da0, 0x186d8, 0x1824c, 0x10d90,
		0x186cc, 0x10d88, 0x186c6, 0x10d84, 0x10482, 0x10d82, 0x104d8, 0x1826e, 0x10dd8, 0x186ee,
		0x10dcc, 0x104c6, 0x10dc6, 0x104ee, 0x10dee, 0x1c750, 0x1c748, 0x1c744, 0x1c742, 0x18650,
		0x18ed0, 0x1c76c, 0x1c326, 0x18ec8, 0x1c766, 0x18ec4, 0x18642, 0x18ec2, 0x10450, 0x10cd0,
		0x10448, 0x18226, 0x11dd0, 0x10cc8, 0x10444, 0x11dc8, 0x10cc4, 0x10442, 0x11dc4, 0x10cc2,
		0x1046c, 0x10cec, 0x10466, 0x11dec, 0x10ce6, 0x11de6, 0x1e7a8, 0x1e7a4, 0x1e7a2, 0x1c728,
		0x1cf68, 0x1e7b6, 0x1cf64, 0x1c722, 0x1cf62, 0x18628, 0x1c316, 0x18e68, 0x1c736, 0x19ee8,
		0x18e64, 0x18622, 0x19ee4, 0x18e62, 0x19ee2, 0x10428, 0x18216, 0x10c68, 0x18636, 0x11ce8,
		0x10c64, 0x10422, 0x13de8, 0x11ce4, 0x10c62, 0x13de4, 0x11ce2, 0x10436, 0x10c76, 0x11cf6,
		0x13df6, 0x1f7d4, 0x1f7d2, 0x1e794, 0x1efb4, 0x1e792, 0x1efb2, 0x1c714, 0x1cf34, 0x1c712,
		0x1df74, 0x1cf32, 0x1df72, 0x18614, 0x18e34, 0x18612, 0x19e74, 0x18e32, 0x1bef4,
	},
	// Cluster 3
	{
		0x1f560, 0x1fab8, 0x1ea40, 0x1f530, 0x1fa9c, 0x1ea20, 0x1f518, 0x1fa8e, 0x1ea10, 0x1f50c,
		0x1ea08, 0x1f506, 0x1ea04, 0x1eb60, 0x1f5b8, 0x1fade, 0x1d640, 0x1eb30, 0x1f59c, 0x1d620,
		0x1eb18, 0x1f58e, 0x1d610, 0x1eb0c, 0x1d608, 0x1eb06, 0x1d604, 0x1d760, 0x1ebb8, 0x1f5de,
		0x1ae40, 0x1d730, 0x1eb9c, 0x1ae20, 0x1d718, 0x1eb8e, 0x1ae10, 0x1d70c, 0x1ae08, 0x1d706,
		0x1ae04, 0x1af60, 0x1d7b8, 0x1ebde, 0x15e40, 0x1af30, 0x1d79c, 0x15e20, 0x1af18, 0x1d78e,
		0x15e10, 0x1af0c, 0x15e08, 0x1af06, 0x15f60, 0x1afb8, 0x1d7de, 0x15f30, 0x1af9c, 0x15f18,
		0x1af8e, 0x15f0c, 0x15fb8, 0x1afde, 0x15f9c, 0x15f8e, 0x1e940, 0x1f4b0, 0x1fa5c, 0x1e920,
		0x1f498, 0x1fa4e, 0x1e910, 0x1f48c, 0x1e908, 0x1f486, 0x1e904, 0x1e902, 0x1d340, 0x1e9b0,
		0x1f4dc, 0x1d320, 0x1e998, 0x1f4ce, 0x1d310, 0x1e98c, 0x1d308, 0x1e986, 0x1d304, 0x1d302,
		0x1a740, 0x1d3b0, 0x1e9dc, 0x1a720, 0x1d398, 0x1e9ce, 0x1a710, 0x1d38c, 0x1a708, 0x1d386,
		0x1a704, 0x1a702, 0x14f40, 0x1a7b0, 0x1d3dc, 0x14f20, 0x1a798, 0x1d3ce, 0x14f10, 0x1a78c,
		0x14f08, 0x1a786, 0x14f04, 0x14fb0, 0x1a7dc, 0x14f98, 0x1a7ce, 0x14f8c, 0x14f86, 0x14fdc,
		0x14fce, 0x1e8a0, 0x1f458, 0x1fa2e, 0x1e890, 0x1f44c, 0x1e888, 0x1f446, 0x1e884, 0x1e882,
		0x1d1a0, 0x1e8d8, 0x1f46e, 0x1d190, 0x1e8cc, 0x1d188, 0x1e8c6, 0x1d184, 0x1d182, 0x1a3a0,
		0x1d1d8, 0x1e8ee, 0x1a390, 0x1d1cc, 0x1a388, 0x1d1c6, 0x1a384, 0x1a382, 0x147a0, 0x1a3d8,
		0x1d1ee, 0x14790, 0x1a3cc, 0x14788, 0x1a3c6, 0x14784, 0x14782, 0x147d8, 0x1a3ee, 0x147cc,
		0x147c6, 0x147ee, 0x1e850, 0x1f42c, 0x1e848, 0x1f426, 0x1e844, 0x1e842, 0x1d0d0, 0x1e86c,
		0x1d0c8, 0x1e866, 0x1d0c4, 0x1d0c2, 0x1a1d0, 0x1d0ec, 0x1a1c8, 0x1d0e6, 0x1a1c4, 0x1a1c2,
		0x143d0, 0x1a1ec, 0x143c8, 0x1a1e6, 0x143c4, 0x143c2, 0x143ec, 0x143e6, 0x1e828, 0x1f416,
		0x1e824, 0x1e822, 0x1d068, 0x1e836, 0x1d064, 0x1d062, 0x1a0e8, 0x1d076, 0x1a0e4, 0x1a0e2,
		0x141e8, 0x1a0f6, 0x141e4, 0x141e2, 0x1e814, 0x1e812, 0x1d034, 0x1d032, 0x1a074, 0x1a072,
		0x1e540, 0x1f2b0, 0x1f95c, 0x1e520, 0x1f298, 0x1f94e, 0x1e510, 0x1f28c, 0x1e508, 0x1f286,
		0x1e504, 0x1e502, 0x1cb40, 0x1e5b0, 0x1f2dc, 0x1cb20, 0x1e598, 0x1f2ce, 0x1cb10, 0x1e58c,
		0x1cb08, 0x1e586, 0x1cb04, 0x1cb02, 0x19740, 0x1cbb0, 0x1e5dc, 0x19720, 0x1cb98, 0x1e5ce,
		0x19710, 0x1cb8c, 0x19708, 0x1cb86, 0x19704, 0x19702, 0x12f40, 0x197b0, 0x1cbdc, 0x12f20,
		0x19798, 0x1cbce, 0x12f10, 0x1978c, 0x12f08, 0x19786, 0x12f04, 0x12fb0, 0x197dc, 0x12f98,
		0x197ce, 0x12f8c, 0x12f86, 0x12fdc, 0x12fce, 0x1f6a0, 0x1fb58, 0x16bf0, 0x1f690, 0x1fb4c,
		0x169f8, 0x1f688, 0x1fb46, 0x168fc, 0x1f684, 0x1f682, 0x1e4a0, 0x1f258, 0x1f92e, 0x1eda0,
		0x1e490, 0x1fb6e, 0x1ed90, 0x1f6cc, 0x1f246, 0x1ed88, 0x1e484, 0x1ed84, 0x1e482, 0x1ed82,
		0x1c9a0, 0x1e4d8, 0x1f26e, 0x1dba0, 0x1c990, 0x1e4cc, 0x1db90, 0x1edcc, 0x1e4c6, 0x1db88,
		0x1c984, 0x1db84, 0x1c982, 0x1db82, 0x193a0, 0x1c9d8, 0x1e4ee, 0x1b7a0, 0x19390, 0x1c9cc,
		0x1b790, 0x1dbcc, 0x1c9c6, 0x1b788, 0x19384, 0x1b784, 0x19382, 0x1b782, 0x127a0, 0x193d8,
		0x1c9ee, 0x16fa0, 0x12790, 0x193cc, 0x16f90, 0x1b7cc, 0x193c6, 0x16f88, 0x12784, 0x16f84,
		0x12782, 0x127d8, 0x193ee, 0x16fd8, 0x127cc, 0x16fcc, 0x127c6, 0x16fc6, 0x127ee, 0x1f650,
		0x1fb2c, 0x165f8, 0x1f648, 0x1fb26, 0x164fc, 0x1f644, 0x1647e, 0x1f642, 0x1e450, 0x1f22c,
		0x1ecd0, 0x1e448, 0x1f226, 0x1ecc8, 0x1f666, 0x1ecc4, 0x1e442, 0x1ecc2, 0x1c8d0, 0x1e46c,
		0x1d9d0, 0x1c8c8, 0x1e466, 0x1d9c8, 0x1ece6, 0x1d9c4, 0x1c8c2, 0x1d9c2, 0x191d0, 0x1c8ec,
		0x1b3d0, 0x191c8, 0x1c8e6, 0x1b3c8, 0x1d9e6, 0x1b3c4, 0x191c2, 0x1b3c2, 0x123d0, 0x191ec,
		0x167d0, 0x123c8, 0x191e6, 0x167c8, 0x1b3e6, 0x167c4, 0x123c2, 0x167c2, 0x123ec, 0x167ec,
		0x123e6, 0x167e6, 0x1f628, 0x1fb16, 0x162fc, 0x1f624, 0x1627e, 0x1f622, 0x1e428, 0x1f216,
		0x1ec68, 0x1f636, 0x1ec64, 0x1e422, 0x1ec62, 0x1c868, 0x1e436, 0x1d8e8, 0x1c864, 0x1d8e4,
		0x1c862, 0x1d8e2, 0x190e8, 0x1c876, 0x1b1e8, 0x1d8f6, 0x1b1e4, 0x190e2, 0x1b1e2, 0x121e8,
		0x190f6, 0x163e8, 0x121e4, 0x163e4, 0x121e2, 0x163e2, 0x121f6, 0x163f6, 0x1f614, 0x1617e,
		0x1f612, 0x1e414, 0x1ec34, 0x1e412, 0x1ec32, 0x1c834, 0x1d874, 0x1c832, 0x1d872, 0x19074,
		0x1b0f4, 0x19072, 0x1b0f2, 0x120f4, 0x161f4, 0x120f2, 0x161f2, 0x1f60a, 0x1e40a, 0x1ec1a,
		0x1c81a, 0x1d83a, 0x1903a, 0x1b07a, 0x1e2a0, 0x1f158, 0x1f8ae, 0x1e290, 0x1f14c, 0x1e288,
		0x1f146, 0x1e284, 0x1e282, 0x1c5a0, 0x1e2d8, 0x1f16e, 0x1c590, 0x1e2cc, 0x1c588, 0x1e2c6,
		0x1c584, 0x1c582, 0x18ba0, 0x1c5d8, 0x1e2ee, 0x18b90, 0x1c5cc, 0x18b88, 0x1c5c6, 0x18b84,
		0x18b82, 0x117a0, 0x18bd8, 0x1c5ee, 0x11790, 0x18bcc, 0x11788, 0x18bc6, 0x11784, 0x11782,
		0x117d8, 0x18bee, 0x117cc, 0x117c6, 0x117ee, 0x1f350, 0x1f9ac, 0x135f8, 0x1f348, 0x1f9a6,
		0x134fc, 0x1f344, 0x1347e, 0x1f342, 0x1e250, 0x1f12c, 0x1e6d0, 0x1e248, 0x1f126, 0x1e6c8,
		0x1f366, 0x1e6c4, 0x1e242, 0x1e6c2, 0x1c4d0, 0x1e26c, 0x1cdd0, 0x1c4c8, 0x1e266, 0x1cdc8,
		0x1e6e6, 0x1cdc4, 0x1c4c2, 0x1cdc2, 0x189d0, 0x1c4ec, 0x19bd0, 0x189c8, 0x1c4e6, 0x19bc8,
		0x1cde6, 0x19bc4, 0x189c2, 0x19bc2, 0x113d0, 0x189ec, 0x137d0, 0x113c8, 0x189e6, 0x137c8,
		0x19be6, 0x137c4, 0x113c2, 0x137c2, 0x113ec, 0x137ec, 0x113e6, 0x137e6, 0x1fba8, 0x175f0,
		0x1bafc, 0x1fba4, 0x174f8, 0x1ba7e, 0x1fba2, 0x1747c, 0x1743e, 0x1f328, 0x1f996, 0x132fc,
		0x1f768, 0x1fbb6, 0x176fc, 0x1327e, 0x1f764, 0x1f322, 0x1767e, 0x1f762, 0x1e228, 0x1f116,
		0x1e668, 0x1e224, 0x1eee8, 0x1f776, 0x1e222, 0x1eee4, 0x1e662, 0x1eee2, 0x1c468, 0x1e236,
		0x1cce8, 0x1c464, 0x1dde8, 0x1cce4, 0x1c462, 0x1dde4, 0x1cce2, 0x1dde2, 0x188e8, 0x1c476,
		0x199e8, 0x188e4, 0x1bbe8, 0x199e4, 0x188e2, 0x1bbe4, 0x199e2, 0x1bbe2, 0x111e8, 0x188f6,
		0x133e8, 0x111e4, 0x177e8, 0x133e4, 0x111e2, 0x177e4, 0x133e2, 0x177e2, 0x111f6, 0x133f6,
		0x1fb94, 0x172f8, 0x1b97e, 0x1fb92, 0x1727c, 0x1723e, 0x1f314, 0x1317e, 0x1f734, 0x1f312,
		0x1737e, 0x1f732, 0x1e214, 0x1e634, 0x1e212, 0x1ee74, 0x1e632, 0x1ee72, 0x1c434, 0x1cc74,
		0x1c432, 0x1dcf4, 0x1cc72, 0x1dcf2, 0x18874, 0x198f4, 0x18872, 0x1b9f4, 0x198f2, 0x1b9f2,
		0x110f4, 0x131f4, 0x110f2, 0x173f4, 0x131f2, 0x173f2, 0x1fb8a, 0x1717c, 0x1713e, 0x1f30a,
		0x1f71a, 0x1e20a, 0x1e61a, 0x1ee3a, 0x1c41a, 0x1cc3a, 0x1dc7a, 0x1883a, 0x1987a, 0x1b8fa,
		0x1107a, 0x130fa, 0x171fa, 0x170be, 0x1e150, 0x1f0ac, 0x1e148, 0x1f0a6, 0x1e144, 0x1e142,
		0x1c2d0, 0x1e16c, 0x1c2c8, 0x1e166, 0x1c2c4, 0x1c2c2, 0x185d0, 0x1c2ec, 0x185c8, 0x1c2e6,
		0x185c4, 0x185c2, 0x10bd0, 0x185ec, 0x10bc8, 0x185e6, 0x10bc4, 0x10bc2, 0x10bec, 0x10be6,
		0x1f1a8, 0x1f8d6, 0x11afc, 0x1f1a4, 0x11a7e, 0x1f1a2, 0x1e128, 0x1f096, 0x1e368, 0x1e124,
		0x1e364, 0x1e122, 0x1e362, 0x1c268, 0x1e136, 0x1c6e8, 0x1c264, 0x1c6e4, 0x1c262, 0x1c6e2,
		0x184e8, 0x1c276, 0x18de8, 0x184e4, 0x18de4, 0x184e2, 0x18de2, 0x109e8, 0x184f6, 0x11be8,
		0x109e4, 0x11be4, 0x109e2, 0x11be2, 0x109f6, 0x11bf6, 0x1f9d4, 0x13af8, 0x19d7e, 0x1f9d2,
		0x13a7c, 0x13a3e, 0x1f194, 0x1197e, 0x1f3b4, 0x1f192, 0x13b7e, 0x1f3b2, 0x1e114, 0x1e334,
		0x1e112, 0x1e774, 0x1e332, 0x1e772, 0x1c234, 0x1c674, 0x1c232, 0x1cef4, 0x1c672, 0x1cef2,
		0x18474, 0x18cf4, 0x18472, 0x19df4, 0x18cf2, 0x19df2, 0x108f4, 0x119f4, 0x108f2, 0x13bf4,
		0x119f2, 0x13bf2, 0x17af0, 0x1bd7c, 0x17a78, 0x1bd3e, 0x17a3c, 0x17a1e, 0x1f9ca, 0x1397c,
		0x1fbda, 0x17b7c, 0x1393e, 0x17b3e, 0x1f18a, 0x1f39a, 0x1f7ba, 0x1e10a, 0x1e31a, 0x1e73a,
		0x1ef7a, 0x1c21a, 0x1c63a, 0x1ce7a, 0x1defa, 0x1843a, 0x18c7a, 0x19cfa, 0x1bdfa, 0x1087a,
		0x118fa, 0x139fa, 0x17978, 0x1bcbe, 0x1793c, 0x1791e, 0x138be, 0x179be, 0x178bc, 0x1789e,
		0x1785e, 0x1e0a8, 0x1e0a4, 0x1e0a2, 0x1c168, 0x1e0b6, 0x1c164, 0x1c162, 0x182e8, 0x1c176,
		0x182e4, 0x182e2, 0x105e8, 0x182f6, 0x105e4, 0x105e2, 0x105f6, 0x1f0d4, 0x10d7e, 0x1f0d2,
		0x1e094, 0x1e1b4, 0x1e092, 0x1e1b2, 0x1c134, 0x1c374, 0x1c132, 0x1c372, 0x18274, 0x186f4,
		0x18272, 0x186f2, 0x104f4, 0x10df4, 0x104f2, 0x10df2, 0x1f8ea, 0x11d7c, 0x11d3e, 0x1f0ca,
		0x1f1da, 0x1e08a, 0x1e19a, 0x1e3ba, 0x1c11a, 0x1c33a, 0x1c77a, 0x1823a, 0x1867a, 0x18efa,
		0x1047a, 0x10cfa, 0x11dfa, 0x13d78, 0x19ebe, 0x13d3c, 0x13d1e, 0x11cbe, 0x13dbe, 0x17d70,
		0x1bebc, 0x17d38, 0x1be9e, 0x17d1c, 0x17d0e, 0x13cbc, 0x17dbc, 0x13c9e, 0x17d9e, 0x17cb8,
		0x1be5e, 0x17c9c, 0x17c8e, 0x13c5e, 0x17cde, 0x17c5c, 0x17c4e, 0x17c2e, 0x1c0b4, 0x1c0b2,
		0x18174, 0x18172, 0x102f4, 0x102f2, 0x1e0da, 0x1c09a, 0x1c1ba, 0x1813a, 0x1837a, 0x1027a,
		0x106fa, 0x10ebe, 0x11ebc, 0x11e9e, 0x13eb8, 0x19f5e, 0x13e9c, 0x13e8e, 0x11e5e, 0x13ede,
		0x17eb0, 0x1bf5c, 0x17e98, 0x1bf4e, 0x17e8c, 0x17e86, 0x13e5c, 0x17edc, 0x13e4e, 0x17ece,
		0x17e58, 0x1bf2e, 0x17e4c, 0x17e46, 0x13e2e, 0x17e6e, 0x17e2c, 0x17e26, 0x10f5e, 0x11f5c,
		0x11f4e, 0x13f58, 0x19fae, 0x13f4c, 0x13f46, 0x11f2e, 0x13f6e, 0x13f2c, 0x13f26,
	},
	// Cluster 6
	{
		0x1abe0, 0x1d5f8, 0x153c0, 0x1a9f0, 0x1d4fc, 0x151e0, 0x1a8f8, 0x1d47e, 0x150f0, 0x1a87c,
		0x15078, 0x1fad0, 0x15be0, 0x1adf8, 0x1fac8, 0x159f0, 0x1acfc, 0x1fac4, 0x158f8, 0x1ac7e,
		0x1fac2, 0x1587c, 0x1f5d0, 0x1faec, 0x15df8, 0x1f5c8, 0x1fae6, 0x15cfc, 0x1f5c4, 0x15c7e,
		0x1f5c2, 0x1ebd0, 0x1f5ec, 0x1ebc8, 0x1f5e6, 0x1ebc4, 0x1ebc2, 0x1d7d0, 0x1ebec, 0x1d7c8,
		0x1ebe6, 0x1d7c4, 0x1d7c2, 0x1afd0, 0x1d7ec, 0x1afc8, 0x1d7e6, 0x1afc4, 0x14bc0, 0x1a5f0,
		0x1d2fc, 0x149e0, 0x1a4f8, 0x1d27e, 0x148f0, 0x1a47c, 0x14878, 0x1a43e, 0x1483c, 0x1fa68,
		0x14df0, 0x1a6fc, 0x1fa64, 0x14cf8, 0x1a67e, 0x1fa62, 0x14c7c, 0x14c3e, 0x1f4e8, 0x1fa76,
		0x14efc, 0x1f4e4, 0x14e7e, 0x1f4e2, 0x1e9e8, 0x1f4f6, 0x1e9e4, 0x1e9e2, 0x1d3e8, 0x1e9f6,
		0x1d3e4, 0x1d3e2, 0x1a7e8, 0x1d3f6, 0x1a7e4, 0x1a7e2, 0x145e0, 0x1a2f8, 0x1d17e, 0x144f0,
		0x1a27c, 0x14478, 0x1a23e, 0x1443c, 0x1441e, 0x1fa34, 0x146f8, 0x1a37e, 0x1fa32, 0x1467c,
		0x1463e, 0x1f474, 0x1477e, 0x1f472, 0x1e8f4, 0x1e8f2, 0x1d1f4, 0x1d1f2, 0x1a3f4, 0x1a3f2,
		0x142f0, 0x1a17c, 0x14278, 0x1a13e, 0x1423c, 0x1421e, 0x1fa1a, 0x1437c, 0x1433e, 0x1f43a,
		0x1e87a, 0x1d0fa, 0x14178, 0x1a0be, 0x1413c, 0x1411e, 0x141be, 0x140bc, 0x1409e, 0x12bc0,
		0x195f0, 0x1cafc, 0x129e0, 0x194f8, 0x1ca7e, 0x128f0, 0x1947c, 0x12878, 0x1943e, 0x1283c,
		0x1f968, 0x12df0, 0x196fc, 0x1f964, 0x12cf8, 0x1967e, 0x1f962, 0x12c7c, 0x12c3e, 0x1f2e8,
		0x1f976, 0x12efc, 0x1f2e4, 0x12e7e, 0x1f2e2, 0x1e5e8, 0x1f2f6, 0x1e5e4, 0x1e5e2, 0x1cbe8,
		0x1e5f6, 0x1cbe4, 0x1cbe2, 0x197e8, 0x1cbf6, 0x197e4, 0x197e2, 0x1b5e0, 0x1daf8, 0x1ed7e,
		0x169c0, 0x1b4f0, 0x1da7c, 0x168e0, 0x1b478, 0x1da3e, 0x16870, 0x1b43c, 0x16838, 0x1b41e,
		0x1681c, 0x125e0, 0x192f8, 0x1c97e, 0x16de0, 0x124f0, 0x1927c, 0x16cf0, 0x1b67c, 0x1923e,
		0x16c78, 0x1243c, 0x16c3c, 0x1241e, 0x16c1e, 0x1f934, 0x126f8, 0x1937e, 0x1fb74, 0x1f932,
		0x16ef8, 0x1267c, 0x1fb72, 0x16e7c, 0x1263e, 0x16e3e, 0x1f274, 0x1277e, 0x1f6f4, 0x1f272,
		0x16f7e, 0x1f6f2, 0x1e4f4, 0x1edf4, 0x1e4f2, 0x1edf2, 0x1c9f4, 0x1dbf4, 0x1c9f2, 0x1dbf2,
		0x193f4, 0x193f2, 0x165c0, 0x1b2f0, 0x1d97c, 0x164e0, 0x1b278, 0x1d93e, 0x16470, 0x1b23c,
		0x16438, 0x1b21e, 0x1641c, 0x1640e, 0x122f0, 0x1917c, 0x166f0, 0x12278, 0x1913e, 0x16678,
		0x1b33e, 0x1663c, 0x1221e, 0x1661e, 0x1f91a, 0x1237c, 0x1fb3a, 0x1677c, 0x1233e, 0x1673e,
		0x1f23a, 0x1f67a, 0x1e47a, 0x1ecfa, 0x1c8fa, 0x1d9fa, 0x191fa, 0x162e0, 0x1b178, 0x1d8be,
		0x16270, 0x1b13c, 0x16238, 0x1b11e, 0x1621c, 0x1620e, 0x12178, 0x190be, 0x16378, 0x1213c,
		0x1633c, 0x1211e, 0x1631e, 0x121be, 0x163be, 0x16170, 0x1b0bc, 0x16138, 0x1b09e, 0x1611c,
		0x1610e, 0x120bc, 0x161bc, 0x1209e, 0x1619e, 0x160b8, 0x1b05e, 0x1609c, 0x1608e, 0x1205e,
		0x160de, 0x1605c, 0x1604e, 0x115e0, 0x18af8, 0x1c57e, 0x114f0, 0x18a7c, 0x11478, 0x18a3e,
		0x1143c, 0x1141e, 0x1f8b4, 0x116f8, 0x18b7e, 0x1f8b2, 0x1167c, 0x1163e, 0x1f174, 0x1177e,
		0x1f172, 0x1e2f4, 0x1e2f2, 0x1c5f4, 0x1c5f2, 0x18bf4, 0x18bf2, 0x135c0, 0x19af0, 0x1cd7c,
		0x134e0, 0x19a78, 0x1cd3e, 0x13470, 0x19a3c, 0x13438, 0x19a1e, 0x1341c, 0x1340e, 0x112f0,
		0x1897c, 0x136f0, 0x11278, 0x1893e, 0x13678, 0x19b3e, 0x1363c, 0x1121e, 0x1361e, 0x1f89a,
		0x1137c, 0x1f9ba, 0x1377c, 0x1133e, 0x1373e, 0x1f13a, 0x1f37a, 0x1e27a, 0x1e6fa, 0x1c4fa,
		0x1cdfa, 0x189fa, 0x1bae0, 0x1dd78, 0x1eebe, 0x174c0, 0x1ba70, 0x1dd3c, 0x17460, 0x1ba38,
		0x1dd1e, 0x17430, 0x1ba1c, 0x17418, 0x1ba0e, 0x1740c, 0x132e0, 0x19978, 0x1ccbe, 0x176e0,
		0x13270, 0x1993c, 0x17670, 0x1bb3c, 0x1991e, 0x17638, 0x1321c, 0x1761c, 0x1320e, 0x1760e,
		0x11178, 0x188be, 0x13378, 0x1113c, 0x17778, 0x1333c, 0x1111e, 0x1773c, 0x1331e, 0x1771e,
		0x111be, 0x133be, 0x177be, 0x172c0, 0x1b970, 0x1dcbc, 0x17260, 0x1b938, 0x1dc9e, 0x17230,
		0x1b91c, 0x17218, 0x1b90e, 0x1720c, 0x17206, 0x13170, 0x198bc, 0x17370, 0x13138, 0x1989e,
		0x17338, 0x1b99e, 0x1731c, 0x1310e, 0x1730e, 0x110bc, 0x131bc, 0x1109e, 0x173bc, 0x1319e,
		0x1739e, 0x17160, 0x1b8b8, 0x1dc5e, 0x17130, 0x1b89c, 0x17118, 0x1b88e, 0x1710c, 0x17106,
		0x130b8, 0x1985e, 0x171b8, 0x1309c, 0x1719c, 0x1308e, 0x1718e, 0x1105e, 0x130de, 0x171de,
		0x170b0, 0x1b85c, 0x17098, 0x1b84e, 0x1708c, 0x17086, 0x1305c, 0x170dc, 0x1304e, 0x170ce,
		0x17058, 0x1b82e, 0x1704c, 0x17046, 0x1302e, 0x1706e, 0x1702c, 0x17026, 0x10af0, 0x1857c,
		0x10a78, 0x1853e, 0x10a3c, 0x10a1e, 0x10b7c, 0x10b3e, 0x1f0ba, 0x1e17a, 0x1c2fa, 0x185fa,
		0x11ae0, 0x18d78, 0x1c6be, 0x11a70, 0x18d3c, 0x11a38, 0x18d1e, 0x11a1c, 0x11a0e, 0x10978,
		0x184be, 0x11b78, 0x1093c, 0x11b3c, 0x1091e, 0x11b1e, 0x109be, 0x11bbe, 0x13ac0, 0x19d70,
		0x1cebc, 0x13a60, 0x19d38, 0x1ce9e, 0x13a30, 0x19d1c, 0x13a18, 0x19d0e, 0x13a0c, 0x13a06,
		0x11970, 0x18cbc, 0x13b70, 0x11938, 0x18c9e, 0x13b38, 0x1191c, 0x13b1c, 0x1190e, 0x13b0e,
		0x108bc, 0x119bc, 0x1089e, 0x13bbc, 0x1199e, 0x13b9e, 0x1bd60, 0x1deb8, 0x1ef5e, 0x17a40,
		0x1bd30, 0x1de9c, 0x17a20, 0x1bd18, 0x1de8e, 0x17a10, 0x1bd0c, 0x17a08, 0x1bd06, 0x17a04,
		0x13960, 0x19cb8, 0x1ce5e, 0x17b60, 0x13930, 0x19c9c, 0x17b30, 0x1bd9c, 0x19c8e, 0x17b18,
		0x1390c, 0x17b0c, 0x13906, 0x17b06, 0x118b8, 0x18c5e, 0x139b8, 0x1189c, 0x17bb8, 0x1399c,
		0x1188e, 0x17b9c, 0x1398e, 0x17b8e, 0x1085e, 0x118de, 0x139de, 0x17bde, 0x17940, 0x1bcb0,
		0x1de5c, 0x17920, 0x1bc98, 0x1de4e, 0x17910, 0x1bc8c, 0x17908, 0x1bc86, 0x17904, 0x17902,
		0x138b0, 0x19c5c, 0x179b0, 0x13898, 0x19c4e, 0x17998, 0x1bcce, 0x1798c, 0x13886, 0x17986,
		0x1185c, 0x138dc, 0x1184e, 0x179dc, 0x138ce, 0x179ce, 0x178a0, 0x1bc58, 0x1de2e, 0x17890,
		0x1bc4c, 0x17888, 0x1bc46, 0x17884, 0x17882, 0x13858, 0x19c2e, 0x178d8, 0x1384c, 0x178cc,
		0x13846, 0x178c6, 0x1182e, 0x1386e, 0x178ee, 0x17850, 0x1bc2c, 0x17848, 0x1bc26, 0x17844,
		0x17842, 0x1382c, 0x1786c, 0x13826, 0x17866, 0x17828, 0x1bc16, 0x17824, 0x17822, 0x13816,
		0x17836, 0x10578, 0x182be, 0x1053c, 0x1051e, 0x105be, 0x10d70, 0x186bc, 0x10d38, 0x1869e,
		0x10d1c, 0x10d0e, 0x104bc, 0x10dbc, 0x1049e, 0x10d9e, 0x11d60, 0x18eb8, 0x1c75e, 0x11d30,
		0x18e9c, 0x11d18, 0x18e8e, 0x11d0c, 0x11d06, 0x10cb8, 0x1865e, 0x11db8, 0x10c9c, 0x11d9c,
		0x10c8e, 0x11d8e, 0x1045e, 0x10cde, 0x11dde, 0x13d40, 0x19eb0, 0x1cf5c, 0x13d20, 0x19e98,
		0x1cf4e, 0x13d10, 0x19e8c, 0x13d08, 0x19e86, 0x13d04, 0x13d02, 0x11cb0, 0x18e5c, 0x13db0,
		0x11c98, 0x18e4e, 0x13d98, 0x19ece, 0x13d8c, 0x11c86, 0x13d86, 0x10c5c, 0x11cdc, 0x10c4e,
		0x13ddc, 0x11cce, 0x13dce, 0x1bea0, 0x1df58, 0x1efae, 0x1be90, 0x1df4c, 0x1be88, 0x1df46,
		0x1be84, 0x1be82, 0x13ca0, 0x19e58, 0x1cf2e, 0x17da0, 0x13c90, 0x19e4c, 0x17d90, 0x1becc,
		0x19e46, 0x17d88, 0x13c84, 0x17d84, 0x13c82, 0x17d82, 0x11c58, 0x18e2e, 0x13cd8, 0x11c4c,
		0x17dd8, 0x13ccc, 0x11c46, 0x17dcc, 0x13cc6, 0x17dc6, 0x10c2e, 0x11c6e, 0x13cee, 0x17dee,
		0x1be50, 0x1df2c, 0x1be48, 0x1df26, 0x1be44, 0x1be42, 0x13c50, 0x19e2c, 0x17cd0, 0x13c48,
		0x19e26, 0x17cc8, 0x1be66, 0x17cc4, 0x13c42, 0x17cc2, 0x11c2c, 0x13c6c, 0x11c26, 0x17cec,
		0x13c66, 0x17ce6, 0x1be28, 0x1df16, 0x1be24, 0x1be22, 0x13c28, 0x19e16, 0x17c68, 0x13c24,
		0x17c64, 0x13c22, 0x17c62, 0x11c16, 0x13c36, 0x17c76, 0x1be14, 0x1be12, 0x13c14, 0x17c34,
		0x13c12, 0x17c32, 0x102bc, 0x1029e, 0x106b8, 0x1835e, 0x1069c, 0x1068e, 0x1025e, 0x106de,
		0x10eb0, 0x1875c, 0x10e98, 0x1874e, 0x10e8c, 0x10e86, 0x1065c, 0x10edc, 0x1064e, 0x10ece,
		0x11ea0, 0x18f58, 0x1c7ae, 0x11e90, 0x18f4c, 0x11e88, 0x18f46, 0x11e84, 0x11e82, 0x10e58,
		0x1872e, 0x11ed8, 0x18f6e, 0x11ecc, 0x10e46, 0x11ec6, 0x1062e, 0x10e6e, 0x11eee, 0x19f50,
		0x1cfac, 0x19f48, 0x1cfa6, 0x19f44, 0x19f42, 0x11e50, 0x18f2c, 0x13ed0, 0x19f6c, 0x18f26,
		0x13ec8, 0x11e44, 0x13ec4, 0x11e42, 0x13ec2, 0x10e2c, 0x11e6c, 0x10e26, 0x13eec, 0x11e66,
		0x13ee6, 0x1dfa8, 0x1efd6, 0x1dfa4, 0x1dfa2, 0x19f28, 0x1cf96, 0x1bf68, 0x19f24, 0x1bf64,
		0x19f22, 0x1bf62, 0x11e28, 0x18f16, 0x13e68, 0x11e24, 0x17ee8, 0x13e64, 0x11e22, 0x17ee4,
		0x13e62, 0x17ee2, 0x10e16, 0x11e36, 0x13e76, 0x17ef6, 0x1df94, 0x1df92, 0x19f14, 0x1bf34,
		0x19f12, 0x1bf32, 0x11e14, 0x13e34, 0x11e12, 0x17e74, 0x13e32, 0x17e72, 0x1df8a, 0x19f0a,
		0x1bf1a, 0x11e0a, 0x13e1a, 0x17e3a, 0x1035c, 0x1034e, 0x10758, 0x183ae, 0x1074c, 0x10746,
		0x1032e, 0x1076e, 0x10f50, 0x187ac, 0x10f48, 0x187a6, 0x10f44, 0x10f42, 0x1072c, 0x10f6c,
		0x10726, 0x10f66, 0x18fa8, 0x1c7d6, 0x18fa4, 0x18fa2, 0x10f28, 0x18796, 0x11f68, 0x18fb6,
		0x11f64, 0x10f22, 0x11f62, 0x10716, 0x10f36, 0x11f76, 0x1cfd4, 0x1cfd2, 0x18f94, 0x19fb4,
		0x18f92, 0x19fb2, 0x10f14, 0x11f34, 0x10f12, 0x13f74, 0x11f32, 0x13f72, 0x1cfca, 0x18f8a,
		0x19f9a, 0x10f0a, 0x11f1a, 0x13f3a, 0x103ac, 0x103a6, 0x107a8, 0x183d6, 0x107a4, 0x107a2,
		0x10396, 0x107b6, 0x187d4, 0x187d2, 0x10794, 0x10fb4, 0x10792, 0x10fb2, 0x1c7ea,
	},
}
