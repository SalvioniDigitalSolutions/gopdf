package gopdf

import (
	"context"
	"image"
	"image/color"
	"math/big"
	"strings"
	"testing"
)

// ============================================================================
// Synthetic Pure-Go Encoders for Extended Barcode Round-Trip Tests
// ============================================================================

// --- Extended QR Code Encoder (Versions 1..14) ---

func buildSyntheticQRMatrixExt(ver, ecLevel, maskID int, mode string, payload string, withECI bool) ([]uint8, int) {
	dim := 17 + 4*ver
	spec, ok := qrECSpecForVersion(ver, ecLevel)
	if !ok {
		panic("invalid QR version/ecLevel")
	}
	totalDataCW := spec.g1Blocks*spec.g1Data + spec.g2Blocks*spec.g2Data

	var bw qrBitWriter
	if withECI {
		// ECI mode (0111) + UTF-8 assignment (26 = 0x1A).
		bw.write(7, 4)
		bw.write(26, 8)
	}
	switch mode {
	case "numeric":
		bw.write(1, 4)
		bw.write(len(payload), qrCharCountBits(ver, 1))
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
		bw.write(len(payload), qrCharCountBits(ver, 2))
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
	case "fnc1_byte":
		bw.write(5, 4) // FNC1 1st position
		bw.write(4, 4) // Byte mode
		bw.write(len(payload), qrCharCountBits(ver, 4))
		for i := 0; i < len(payload); i++ {
			bw.write(int(payload[i]), 8)
		}
	default: // byte
		bw.write(4, 4)
		bw.write(len(payload), qrCharCountBits(ver, 4))
		for i := 0; i < len(payload); i++ {
			bw.write(int(payload[i]), 8)
		}
	}

	remBits := totalDataCW*8 - len(bw.bits)
	if remBits < 0 {
		panic("payload exceeds QR capacity")
	}
	bw.write(0, min(4, remBits))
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

	// All Annex E alignment patterns (excluding the 3 finder corners).
	if coords := qrAlignmentCoords(ver); len(coords) > 0 {
		last := len(coords) - 1
		for i, ar := range coords {
			for j, ac := range coords {
				if (i == 0 && j == 0) || (i == 0 && j == last) || (i == last && j == 0) {
					continue
				}
				for dr := -2; dr <= 2; dr++ {
					for dc := -2; dc <= 2; dc++ {
						if dr == -2 || dr == 2 || dc == -2 || dc == 2 || (dr == 0 && dc == 0) {
							set(ar+dr, ac+dc, 1)
						} else {
							set(ar+dr, ac+dc, 0)
						}
					}
				}
			}
		}
	}

	// Dark module.
	set(dim-8, 8, 1)

	// Format info (both copies).
	ecBitsMap := [4]int{1, 0, 3, 2}
	fmtInfo := qrFormatTable[(ecBitsMap[ecLevel]<<3)|maskID]
	coords1 := [15][2]int{
		{8, 0}, {8, 1}, {8, 2}, {8, 3}, {8, 4}, {8, 5}, {8, 7}, {8, 8},
		{7, 8}, {5, 8}, {4, 8}, {3, 8}, {2, 8}, {1, 8}, {0, 8},
	}
	for i, rc := range coords1 {
		set(rc[0], rc[1], uint8((fmtInfo>>uint(14-i))&1))
	}
	for i := 0; i < 7; i++ {
		set(dim-1-i, 8, uint8((fmtInfo>>uint(14-i))&1))
	}
	for i := 0; i < 8; i++ {
		set(8, dim-8+i, uint8((fmtInfo>>uint(7-i))&1))
	}

	// Version info blocks (top-right 6x3 and bottom-left 3x6) for V >= 7.
	if ver >= 7 {
		vBits := qrVersionInfoTable[ver]
		for i := 0; i < 18; i++ {
			bit := uint8((vBits >> uint(i)) & 1)
			// Top-right 6x3: rows 0..5, cols dim-11..dim-9
			set(i/3, dim-11+(i%3), bit)
			// Bottom-left 3x6: cols 0..5, rows dim-11..dim-9
			set(dim-11+(i%3), i/3, bit)
		}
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
				if c < 0 || qrIsFunctionModuleExtended(ver, dim, r, c) {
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

// --- DataMatrix ECC200 Synthetic Encoder ---

func rsEncodeDataMatrixGF256(data []byte, ecLen int) []byte {
	// Generator polynomial prod_{i=1..ecLen} (x - alpha^i) over GF(256) poly 0x12D.
	gen := []uint8{1}
	for i := 1; i <= ecLen; i++ {
		next := make([]uint8, len(gen)+1)
		root := dmGFExp[i]
		for j := range gen {
			next[j] ^= gen[j]
			next[j+1] ^= dmGFMul(gen[j], root)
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
				rem[j] ^= dmGFMul(gen[j+1], factor)
			}
		}
	}
	return rem
}

func dmWriteUtahCodewords(codewords []byte, nrow, ncol int) []uint8 {
	mapping := make([]uint8, nrow*ncol)
	placed := make([]bool, nrow*ncol)

	setMod := func(r, c int, bit uint8) {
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
		mapping[idx] = bit & 1
		placed[idx] = true
	}

	writeUtah := func(r, c int, cw byte) {
		setMod(r-2, c-2, (cw>>7)&1)
		setMod(r-2, c-1, (cw>>6)&1)
		setMod(r-1, c-2, (cw>>5)&1)
		setMod(r-1, c-1, (cw>>4)&1)
		setMod(r-1, c, (cw>>3)&1)
		setMod(r, c-2, (cw>>2)&1)
		setMod(r, c-1, (cw>>1)&1)
		setMod(r, c, cw&1)
	}

	writeCorner1 := func(cw byte) {
		setMod(nrow-1, 0, (cw>>7)&1)
		setMod(nrow-1, 1, (cw>>6)&1)
		setMod(nrow-1, 2, (cw>>5)&1)
		setMod(0, ncol-2, (cw>>4)&1)
		setMod(0, ncol-1, (cw>>3)&1)
		setMod(1, ncol-1, (cw>>2)&1)
		setMod(2, ncol-1, (cw>>1)&1)
		setMod(3, ncol-1, cw&1)
	}

	writeCorner2 := func(cw byte) {
		setMod(nrow-3, 0, (cw>>7)&1)
		setMod(nrow-2, 0, (cw>>6)&1)
		setMod(nrow-1, 0, (cw>>5)&1)
		setMod(0, ncol-4, (cw>>4)&1)
		setMod(0, ncol-3, (cw>>3)&1)
		setMod(0, ncol-2, (cw>>2)&1)
		setMod(0, ncol-1, (cw>>1)&1)
		setMod(1, ncol-1, cw&1)
	}

	writeCorner3 := func(cw byte) {
		setMod(nrow-3, 0, (cw>>7)&1)
		setMod(nrow-2, 0, (cw>>6)&1)
		setMod(nrow-1, 0, (cw>>5)&1)
		setMod(0, ncol-2, (cw>>4)&1)
		setMod(0, ncol-1, (cw>>3)&1)
		setMod(1, ncol-1, (cw>>2)&1)
		setMod(2, ncol-1, (cw>>1)&1)
		setMod(3, ncol-1, cw&1)
	}

	writeCorner4 := func(cw byte) {
		setMod(nrow-1, 0, (cw>>7)&1)
		setMod(nrow-1, ncol-1, (cw>>6)&1)
		setMod(0, ncol-3, (cw>>5)&1)
		setMod(0, ncol-2, (cw>>4)&1)
		setMod(0, ncol-1, (cw>>3)&1)
		setMod(1, ncol-3, (cw>>2)&1)
		setMod(1, ncol-2, (cw>>1)&1)
		setMod(1, ncol-1, cw&1)
	}

	ci := 0
	nextCW := func() byte {
		if ci < len(codewords) {
			v := codewords[ci]
			ci++
			return v
		}
		return 0
	}

	row, col := 4, 0
	for {
		if row == nrow && col == 0 {
			writeCorner1(nextCW())
		} else if row == nrow-2 && col == 0 && ncol%4 != 0 {
			writeCorner2(nextCW())
		} else if row == nrow-2 && col == 0 && ncol%8 == 4 {
			writeCorner3(nextCW())
		} else if row == nrow+4 && col == 2 && ncol%8 == 0 {
			writeCorner4(nextCW())
		}
		for {
			if row < nrow && col >= 0 && !placed[row*ncol+col] {
				writeUtah(row, col, nextCW())
			}
			row -= 2
			col += 2
			if row < 0 || col >= ncol {
				break
			}
		}
		row += 1
		col += 3
		for {
			if row >= 0 && col < ncol && !placed[row*ncol+col] {
				writeUtah(row, col, nextCW())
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

	// Fixed 2x2 bottom-right corner pattern if untouched (e.g. 12x12, 16x16, 20x20, 24x24 symbols).
	if !placed[(nrow-1)*ncol+(ncol-1)] {
		mapping[(nrow-1)*ncol+(ncol-1)] = 1
		mapping[(nrow-2)*ncol+(ncol-2)] = 1
		mapping[(nrow-1)*ncol+(ncol-2)] = 0
		mapping[(nrow-2)*ncol+(ncol-1)] = 0
	}
	return mapping
}

func dmRandomize255(d byte, pos1Based int) byte {
	pseudo := ((149 * pos1Based) % 255) + 1
	return byte((int(d) + pseudo) % 256)
}

func dmPad253(pos1Based int) byte {
	pseudo := ((149 * pos1Based) % 253) + 1
	v := 129 + pseudo
	if v > 254 {
		v -= 254
	}
	return byte(v)
}

func encodeDataMatrixDataCW(mode string, payload string, capacity int) []byte {
	var cw []byte
	switch mode {
	case "ascii":
		for i := 0; i < len(payload); {
			if i+1 < len(payload) && payload[i] >= '0' && payload[i] <= '9' && payload[i+1] >= '0' && payload[i+1] <= '9' {
				v := int(payload[i]-'0')*10 + int(payload[i+1]-'0')
				cw = append(cw, byte(v+130))
				i += 2
			} else if payload[i] >= 128 {
				cw = append(cw, 235, payload[i]-128+1)
				i++
			} else {
				cw = append(cw, payload[i]+1)
				i++
			}
		}
	case "c40", "text":
		isText := mode == "text"
		if isText {
			cw = append(cw, 239)
		} else {
			cw = append(cw, 230)
		}
		var vals []int
		for i := 0; i < len(payload); i++ {
			ch := payload[i]
			switch {
			case ch == ' ':
				vals = append(vals, 3)
			case ch >= '0' && ch <= '9':
				vals = append(vals, 4+int(ch-'0'))
			case !isText && ch >= 'A' && ch <= 'Z':
				vals = append(vals, 14+int(ch-'A'))
			case isText && ch >= 'a' && ch <= 'z':
				vals = append(vals, 14+int(ch-'a'))
			case !isText && ch >= 'a' && ch <= 'z':
				vals = append(vals, 2, 1+int(ch-'a'))
			case isText && ch >= 'A' && ch <= 'Z':
				vals = append(vals, 2, 1+int(ch-'A'))
			default:
				idx := strings.IndexByte(dmShift2Chars, ch)
				if idx >= 0 {
					vals = append(vals, 1, idx)
				} else {
					panic("unsupported char in test C40/Text encoder")
				}
			}
		}
		for len(vals)%3 != 0 {
			vals = append(vals, 0) // harmless trailing shift1 in last triplet before unlatch
		}
		// Ensure we don't emit stray null if padded: use multiple-of-3 payloads in test or handle exact pairs.
		for i := 0; i < len(vals); i += 3 {
			full := vals[i]*1600 + vals[i+1]*40 + vals[i+2] + 1
			cw = append(cw, byte(full>>8), byte(full&0xFF))
		}
		if len(cw) < capacity {
			cw = append(cw, 254) // unlatch to ASCII
		}
	case "base256":
		cw = append(cw, 231)
		n := len(payload)
		if n <= 249 {
			cw = append(cw, dmRandomize255(byte(n), len(cw)+1))
		} else {
			cw = append(cw, dmRandomize255(byte(249+n/250), len(cw)+1))
			cw = append(cw, dmRandomize255(byte(n%250), len(cw)+1))
		}
		for i := 0; i < n; i++ {
			cw = append(cw, dmRandomize255(payload[i], len(cw)+1))
		}
	default:
		panic("unknown DM mode")
	}

	if len(cw) > capacity {
		panic("DataMatrix payload exceeds symbol capacity")
	}
	if len(cw) < capacity {
		cw = append(cw, 129) // first pad codeword is unrandomized 129
		for len(cw) < capacity {
			cw = append(cw, dmPad253(len(cw)+1))
		}
	}
	return cw
}

func buildSyntheticDataMatrix(symSize int, mode string, payload string) []uint8 {
	spec, ok := dmSpecBySize(symSize)
	if !ok {
		panic("unsupported DM symbol size")
	}
	dataCW := encodeDataMatrixDataCW(mode, payload, spec.dataCW)

	// Interleave and compute RS EC blocks.
	nBlocks := spec.blocks
	dataPerBlock := spec.dataCW / nBlocks
	ecPerBlock := spec.ecCW / nBlocks
	allCW := make([]byte, spec.dataCW+spec.ecCW)
	copy(allCW, dataCW)
	for bi := 0; bi < nBlocks; bi++ {
		blk := make([]byte, dataPerBlock)
		for i := 0; i < dataPerBlock; i++ {
			blk[i] = dataCW[i*nBlocks+bi]
		}
		ec := rsEncodeDataMatrixGF256(blk, ecPerBlock)
		for i := 0; i < ecPerBlock; i++ {
			allCW[spec.dataCW+i*nBlocks+bi] = ec[i]
		}
	}

	mapDim := spec.regCount * spec.regData
	mapping := dmWriteUtahCodewords(allCW, mapDim, mapDim)

	// Assemble full symbol matrix with outer L-border/timing + internal crosses.
	sym := make([]uint8, symSize*symSize)
	regStride := spec.regData + 2
	for rr := 0; rr < spec.regCount; rr++ {
		rTop := rr * regStride
		rBot := rTop + regStride - 1
		for rc := 0; rc < spec.regCount; rc++ {
			cLeft := rc * regStride
			cRight := cLeft + regStride - 1
			// Top alternating timing row.
			for c := 0; c < regStride; c++ {
				sym[rTop*symSize+cLeft+c] = uint8((c + 1) & 1)
			}
			// Bottom solid bar.
			for c := 0; c < regStride; c++ {
				sym[rBot*symSize+cLeft+c] = 1
			}
			// Left solid bar.
			for r := 0; r < regStride; r++ {
				sym[(rTop+r)*symSize+cLeft] = 1
			}
			// Right alternating timing col.
			for r := 0; r < regStride; r++ {
				sym[(rTop+r)*symSize+cRight] = uint8(r & 1)
			}
			// Copy region data bits.
			for dr := 0; dr < spec.regData; dr++ {
				for dc := 0; dc < spec.regData; dc++ {
					sym[(rTop+1+dr)*symSize+(cLeft+1+dc)] = mapping[(rr*spec.regData+dr)*mapDim+(rc*spec.regData+dc)]
				}
			}
		}
	}
	return sym
}

// --- PDF417 Synthetic Encoder ---

func rsEncodeGF929(data []int, ecCount int) []int {
	gen := make([]int, ecCount+1)
	gen[0] = 1
	p3 := 1
	for i := 1; i <= ecCount; i++ {
		p3 = (p3 * 3) % 929
		for j := i; j >= 1; j-- {
			gen[j] = gf929Sub(gen[j], gf929Mul(gen[j-1], p3))
		}
	}
	poly := make([]int, len(data)+ecCount)
	for i, d := range data {
		poly[i] = d % 929
	}
	for i := 0; i < len(data); i++ {
		coef := poly[i]
		if coef != 0 {
			for j := 0; j <= ecCount; j++ {
				poly[i+j] = gf929Sub(poly[i+j], gf929Mul(coef, gen[j]))
			}
		}
	}
	ec := make([]int, ecCount)
	for j := 0; j < ecCount; j++ {
		ec[j] = (929 - poly[len(data)+j]) % 929
	}
	return ec
}

func encodePDF417PayloadCW(mode string, payload string) []int {
	var cw []int
	switch mode {
	case "text":
		// Encode using ISO/IEC 15438 Text Compaction sub-modes (default start = ALPHA).
		const (
			sAlpha = iota
			sLower
			sMixed
			sPunct
		)
		sub := sAlpha
		var sc []int
		for i := 0; i < len(payload); i++ {
			ch := payload[i]
			switch {
			case ch >= 'A' && ch <= 'Z':
				if sub == sLower {
					sc = append(sc, 27) // AS
				} else if sub == sMixed {
					sc = append(sc, 28) // AL
					sub = sAlpha
				} else if sub == sPunct {
					sc = append(sc, 29) // AL
					sub = sAlpha
				}
				sc = append(sc, int(ch-'A'))
			case ch >= 'a' && ch <= 'z':
				if sub != sLower {
					if sub == sPunct {
						sc = append(sc, 29) // AL
					}
					sc = append(sc, 27) // LL
					sub = sLower
				}
				sc = append(sc, int(ch-'a'))
			case ch == ' ':
				if sub == sPunct {
					sc = append(sc, 29) // AL
					sub = sAlpha
				}
				sc = append(sc, 26)
			default:
				if idx := strings.IndexByte(pdf417MixedChars, ch); idx >= 0 {
					if sub != sMixed {
						if sub == sPunct {
							sc = append(sc, 29) // AL
						}
						sc = append(sc, 28) // ML
						sub = sMixed
					}
					sc = append(sc, idx)
				} else if idx := strings.IndexByte(pdf417PunctChars, ch); idx >= 0 {
					if sub != sPunct {
						sc = append(sc, 29) // PS (single char shift)
					}
					sc = append(sc, idx)
				} else {
					panic("unsupported char in test PDF417 text encoder")
				}
			}
		}
		if len(sc)%2 != 0 {
			sc = append(sc, 29) // padding PS
		}
		for i := 0; i < len(sc); i += 2 {
			cw = append(cw, sc[i]*30+sc[i+1])
		}

	case "numeric":
		cw = append(cw, 902)
		big900 := big.NewInt(900)
		for pos := 0; pos < len(payload); {
			end := min(len(payload), pos+44)
			chunk := "1" + payload[pos:end]
			v, _ := new(big.Int).SetString(chunk, 10)
			var rev []int
			rem := new(big.Int)
			for v.Sign() > 0 {
				v.QuoRem(v, big900, rem)
				rev = append(rev, int(rem.Int64()))
			}
			for i := len(rev) - 1; i >= 0; i-- {
				cw = append(cw, rev[i])
			}
			pos = end
		}

	case "byte":
		if len(payload)%6 == 0 {
			cw = append(cw, 924)
		} else {
			cw = append(cw, 901)
		}
		i := 0
		for i+6 <= len(payload) {
			var v uint64
			for k := 0; k < 6; k++ {
				v = (v << 8) | uint64(payload[i+k])
			}
			var tmp [5]int
			for k := 4; k >= 0; k-- {
				tmp[k] = int(v % 900)
				v /= 900
			}
			cw = append(cw, tmp[:]...)
			i += 6
		}
		for ; i < len(payload); i++ {
			cw = append(cw, int(payload[i]))
		}
	default:
		panic("unknown PDF417 mode")
	}
	return cw
}

func buildPDF417Matrix(mode, payload string, dataCols, ecLevel int) (allCW []int, rows int) {
	body := encodePDF417PayloadCW(mode, payload)
	ecCount := 1 << uint(ecLevel+1)
	rawData := 1 + len(body)
	rows = (rawData + ecCount + dataCols - 1) / dataCols
	if rows < 3 {
		rows = 3
	}
	dataCWCount := rows*dataCols - ecCount
	dataCW := make([]int, 0, dataCWCount)
	dataCW = append(dataCW, dataCWCount)
	dataCW = append(dataCW, body...)
	for len(dataCW) < dataCWCount {
		dataCW = append(dataCW, 900)
	}
	ec := rsEncodeGF929(dataCW, ecCount)
	allCW = append(dataCW, ec...)
	return allCW, rows
}

func renderPDF417OnCanvas(img *image.NRGBA, allCW []int, rows, dataCols, ecLevel, xStart, yStart, modW, rowH int) {
	drawPattern := func(x, y int, pat uint32, nBits int) int {
		for b := nBits - 1; b >= 0; b-- {
			if (pat>>uint(b))&1 != 0 {
				drawBlackBar(img, x, y, modW, rowH)
			}
			x += modW
		}
		return x
	}
	// Start pattern: 8-1-1-1-1-1-1-3 = 11111111010101000 = 0x1FEA8 (17 bits)
	// Stop pattern:  7-1-1-3-1-1-1-2-1 = 111111101000101001 = 0x3FA29 (18 bits)
	const startPat = uint32(0x1FEA8)
	const stopPat = uint32(0x3FA29)

	for r := 0; r < rows; r++ {
		y := yStart + r*rowH
		x := xStart
		cIdx := r % 3
		row3 := r / 3
		var leftInd, rightInd int
		switch cIdx {
		case 0:
			leftInd = 30*row3 + (rows-1)/3
			rightInd = 30*row3 + (dataCols - 1)
		case 1:
			leftInd = 30*row3 + ecLevel*3 + (rows-1)%3
			rightInd = 30*row3 + (rows-1)/3
		case 2:
			leftInd = 30*row3 + (dataCols - 1)
			rightInd = 30*row3 + ecLevel*3 + (rows-1)%3
		}
		x = drawPattern(x, y, startPat, 17)
		x = drawPattern(x, y, pdf417Patterns[cIdx][leftInd], 17)
		for c := 0; c < dataCols; c++ {
			x = drawPattern(x, y, pdf417Patterns[cIdx][allCW[r*dataCols+c]], 17)
		}
		x = drawPattern(x, y, pdf417Patterns[cIdx][rightInd], 17)
		drawPattern(x, y, stopPat, 18)
	}
}

// --- 1D Synthetic Renderers: EAN-8, ITF / ITF-14, Codabar ---

func renderEAN8OnCanvas(img *image.NRGBA, digits8 string, xStart, yStart, modW, barH int) {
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
	drawSeq([]uint8{1, 1, 1}, true) // Left guard
	for i := 0; i < 4; i++ {
		drawSeq(eanLPatterns[digits8[i]-'0'][:], false)
	}
	drawSeq([]uint8{1, 1, 1, 1, 1}, false) // Center guard
	for i := 4; i < 8; i++ {
		drawSeq(eanLPatterns[digits8[i]-'0'][:], true)
	}
	drawSeq([]uint8{1, 1, 1}, true) // Right guard
}

func renderITFOnCanvas(img *image.NRGBA, digits string, xStart, yStart, narrowW, wideW, barH int) {
	x := xStart
	drawElem := func(black bool, wide bool) {
		w := narrowW
		if wide {
			w = wideW
		}
		if black {
			drawBlackBar(img, x, yStart, w, barH)
		}
		x += w
	}
	// Start: B(N) S(N) B(N) S(N)
	drawElem(true, false)
	drawElem(false, false)
	drawElem(true, false)
	drawElem(false, false)
	// Digit pairs
	for i := 0; i+1 < len(digits); i += 2 {
		pb := itfDigitPatterns[digits[i]-'0']
		ps := itfDigitPatterns[digits[i+1]-'0']
		for bit := 4; bit >= 0; bit-- {
			drawElem(true, (pb>>uint(bit))&1 != 0)
			drawElem(false, (ps>>uint(bit))&1 != 0)
		}
	}
	// Stop: B(W) S(N) B(N)
	drawElem(true, true)
	drawElem(false, false)
	drawElem(true, false)
}

func renderCodabarOnCanvas(img *image.NRGBA, value string, xStart, yStart, narrowW, wideW, barH int) {
	byChar := make(map[byte]uint8, len(codabarTable))
	for _, e := range codabarTable {
		byChar[e.ch] = e.pattern
	}
	x := xStart
	for ci := 0; ci < len(value); ci++ {
		pat := byChar[value[ci]]
		for bit := 0; bit < 7; bit++ {
			w := narrowW
			if (pat>>uint(6-bit))&1 != 0 {
				w = wideW
			}
			if bit%2 == 0 {
				drawBlackBar(img, x, yStart, w, barH)
			}
			x += w
		}
		x += narrowW // inter-character narrow gap
	}
}

// ============================================================================
// Tests: QR Versions 7..14 (BCH Version Info, Annex E Alignment, Multi-Block RS)
// ============================================================================

func TestQRVersionInfoAndAlignmentCoords(t *testing.T) {
	// Verify ISO/IEC 18004 Annex D known BCH(18,6) version info constants.
	wantHex := map[int]uint32{
		7:  0x07C94,
		8:  0x085BC,
		9:  0x09A99,
		10: 0x0A4D3,
		11: 0x0BBF6,
		12: 0x0C762,
		13: 0x0D847,
		14: 0x0E60D,
	}
	for ver, want := range wantHex {
		if got := qrVersionInfoTable[ver]; got != want {
			t.Fatalf("version %d BCH(18,6) = 0x%05X, want 0x%05X", ver, got, want)
		}
	}

	// Verify Annex E alignment coordinates for V1..V14.
	if got := qrAlignmentCoords(1); len(got) != 0 {
		t.Fatalf("V1 alignment coords = %v, want empty", got)
	}
	wantCoords := map[int][]int{
		7:  {6, 22, 38},
		10: {6, 28, 50},
		13: {6, 34, 62},
		14: {6, 26, 46, 66},
	}
	for ver, want := range wantCoords {
		got := qrAlignmentCoords(ver)
		if len(got) != len(want) {
			t.Fatalf("V%d alignment coords = %v, want %v", ver, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("V%d alignment coords[%d] = %d, want %d", ver, i, got[i], want[i])
			}
		}
	}

	// Verify non-function module count matches ISO/IEC 18004 total codewords for V7..V14.
	for ver := 7; ver <= 14; ver++ {
		dim := 17 + 4*ver
		nonFunc := 0
		for r := 0; r < dim; r++ {
			for c := 0; c < dim; c++ {
				if !qrIsFunctionModuleExtended(ver, dim, r, c) {
					nonFunc++
				}
			}
		}
		for ec := 0; ec < 4; ec++ {
			spec, ok := qrECSpecForVersion(ver, ec)
			if !ok {
				t.Fatalf("missing RS spec for V%d EC %d", ver, ec)
			}
			totalCW := spec.g1Blocks*(spec.g1Data+spec.ecPerBlock) + spec.g2Blocks*(spec.g2Data+spec.ecPerBlock)
			if nonFunc/8 != totalCW {
				t.Fatalf("V%d EC %d: non-function bytes %d != totalCW %d (nonFunc bits=%d)",
					ver, ec, nonFunc/8, totalCW, nonFunc)
			}
		}
	}

	// Verify BCH(18,6) error tolerance up to 3 bit errors in version info blocks.
	grid, dim := buildSyntheticQRMatrixExt(10, 1, 2, "byte", "BCH-VERSION-TEST", false)
	if v, ok := decodeQRVersionInfo(grid, dim); !ok || v != 10 {
		t.Fatalf("clean V10 version info = (%d, %v), want (10, true)", v, ok)
	}
	// Corrupt 3 bits in top-right version block and 4 bits in bottom-left block.
	corrupted := append([]uint8(nil), grid...)
	for i := 0; i < 3; i++ {
		corrupted[(i/3)*dim+(dim-11+i%3)] ^= 1
	}
	for i := 0; i < 4; i++ {
		corrupted[(dim-11+i%3)*dim+(i/3)] ^= 1
	}
	if v, ok := decodeQRVersionInfo(corrupted, dim); !ok || v != 10 {
		t.Fatalf("3-bit corrupted V10 version info = (%d, %v), want (10, true)", v, ok)
	}
	// Flip a 4th bit in top-right too (both blocks now have 4 errors -> reject or check).
	corrupted[1*dim+(dim-11)] ^= 1
	if v, ok := decodeQRVersionInfo(corrupted, dim); ok && v == 10 {
		t.Fatalf("expected >3 bit errors in both blocks not to match cleanly as V10")
	}
}

func TestQRVersion7To14DecodeAndRoundTrip(t *testing.T) {
	bg := [3]uint8{255, 255, 255}

	// Long 260-byte payload to explicitly exercise V10+ 16-bit Byte char count (>255!).
	longPayload260 := strings.Repeat("GOPDF-QR-V10-LONG-BYTE-260!", 9) + "END-V10-16BIT-LEN"
	if len(longPayload260) != 260 {
		t.Fatalf("expected 260-byte payload, got %d", len(longPayload260))
	}

	gridCases := []struct {
		name    string
		ver     int
		ec      int
		mask    int
		mode    string
		payload string
		eci     bool
	}{
		{"V1_Compat", 1, 0, 0, "byte", "V1-COMPAT-OK", false},
		{"V6_Compat", 6, 1, 3, "byte", "V6-COMPAT-EXT-DECODER", false},
		{"V7_L_Byte", 7, 0, 1, "byte", "QR Version 7 Level L (45x45) with 6 alignment patterns & version info!", false},
		{"V7_M_Alnum", 7, 1, 4, "alnum", "HTTPS://GOPDF.EXAMPLE.ORG/V7/INVOICE-2026-0099", false},
		{"V7_Q_Numeric", 7, 2, 2, "numeric", "001234567890123456789012345678901234567890", false},
		{"V7_H_ECI", 7, 3, 5, "byte", "V7-H-ECI-UTF8-PAYLOAD", true},
		{"V8_M_Byte", 8, 1, 6, "byte", "QR Version 8 Level M mixed group1/group2 RS blocks!", false},
		{"V9_Q_Byte", 9, 2, 0, "byte", "QR Version 9 Level Q (53x53, 8 RS blocks)!", false},
		{"V10_L_Byte260_16bitCount", 10, 0, 3, "byte", longPayload260, false},
		{"V10_M_Alnum_11bitCount", 10, 1, 7, "alnum", "VERSION 10 ALPHANUMERIC 11-BIT CHAR COUNT TEST 2026", false},
		{"V10_Q_Numeric_12bitCount", 10, 2, 1, "numeric", "98765432109876543210987654321098765432101234567890", false},
		{"V10_H_FNC1", 10, 3, 4, "fnc1_byte", "010950110153000317261231", false},
		{"V11_H_Byte", 11, 3, 2, "byte", "QR Version 11 Level H (11 RS blocks)!", false},
		{"V12_Q_Byte", 12, 2, 5, "byte", "QR Version 12 Level Q (10 RS blocks)!", false},
		{"V13_M_Byte", 13, 1, 0, "byte", "QR Version 13 Level M (9 RS blocks)!", false},
		{"V14_L_Byte", 14, 0, 6, "byte", "QR Version 14 Level L (73x73, 13 alignment patterns, 3 remainder bits)!", false},
		{"V14_H_ECI_Byte", 14, 3, 3, "byte", "QR Version 14 Level H (16 RS blocks, max error correction)!", true},
	}

	for _, tc := range gridCases {
		t.Run("Grid_"+tc.name, func(t *testing.T) {
			grid, _ := buildSyntheticQRMatrixExt(tc.ver, tc.ec, tc.mask, tc.mode, tc.payload, tc.eci)
			got, ok := decodeQRGridExtended(grid, tc.ver)
			if !ok || got != tc.payload {
				t.Fatalf("decodeQRGridExtended(V%d %s) = (%q, %v), want %q", tc.ver, tc.name, got, ok, tc.payload)
			}
		})
	}

	// End-to-end grayscale image round-trip for V7, V10 (16-bit byte count > 255), V14, plus rotated V7 & RS errors!
	imageCases := []struct {
		name    string
		ver     int
		ec      int
		mask    int
		mode    string
		payload string
		modPx   int
		rotDeg  int
		corrupt int
	}{
		{"Img_V7_M_Byte", 7, 1, 2, "byte", "IMG-ROUNDTRIP-QR-V7-OK", 5, 0, 0},
		{"Img_V7_Rotated90", 7, 2, 5, "alnum", "ROT90-QR-V7-TEST", 5, 90, 0},
		{"Img_V10_L_260Bytes", 10, 0, 1, "byte", longPayload260, 4, 0, 0},
		{"Img_V10_Q_RS_Corrupted", 10, 2, 3, "byte", "QR-V10-RS-RECOVERED-PAYLOAD", 4, 0, 6},
		{"Img_V14_M_73x73", 14, 1, 4, "byte", "QR-V14-73X73-MULTI-ALIGNMENT-ROUNDTRIP-OK!", 4, 0, 0},
	}

	for _, tc := range imageCases {
		t.Run(tc.name, func(t *testing.T) {
			grid, dim := buildSyntheticQRMatrixExt(tc.ver, tc.ec, tc.mask, tc.mode, tc.payload, false)
			// Inject data-module errors if requested (RS must recover cleanly).
			if tc.corrupt > 0 {
				injected := 0
				for r := 12; r < dim-10 && injected < tc.corrupt; r += 4 {
					c := dim - 2 - (injected % 3)
					if !qrIsFunctionModuleExtended(tc.ver, dim, r, c) {
						grid[r*dim+c] ^= 1
						injected++
					}
				}
				if injected != tc.corrupt {
					t.Fatalf("injected %d errors, want %d", injected, tc.corrupt)
				}
			}
			margin := 32
			canvasSize := dim*tc.modPx + margin*2
			img := makePaperCanvas(canvasSize, canvasSize, bg)
			renderQRMatrixOnCanvas(img, grid, dim, margin, margin, tc.modPx)
			if tc.rotDeg != 0 {
				img = rotate90(img, tc.rotDeg)
			}

			got := detectExtendedBarcodesWithGrayContext(context.Background(), img, nil, float64(canvasSize), float64(canvasSize))
			found := false
			for _, bc := range got {
				if bc.Format == "QR" && bc.Value == tc.payload {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: expected QR %q, got %+v", tc.name, tc.payload, got)
			}
		})
	}
}

// ============================================================================
// Tests: Pure-Go DataMatrix ECC200 (12x12, 16x16, 24x24, 32x32+, RS, All Modes)
// ============================================================================

func TestDataMatrixECC200DecodeAndRoundTrip(t *testing.T) {
	// 1. Verify Utah placement bijectively round-trips across all square sizes 10x10..52x52.
	t.Run("UtahPlacementAllSquareSizes", func(t *testing.T) {
		for _, spec := range dmSquareSpecs {
			total := spec.dataCW + spec.ecCW
			in := make([]byte, total)
			for i := range in {
				in[i] = byte((i*37 + 13) & 0xFF)
			}
			mapDim := spec.regCount * spec.regData
			mapping := dmWriteUtahCodewords(in, mapDim, mapDim)
			got := dmReadUtahCodewords(mapping, mapDim, mapDim)
			if len(got) < total {
				t.Fatalf("size %dx%d: read %d codewords, want %d", spec.symSize, spec.symSize, len(got), total)
			}
			for i := 0; i < total; i++ {
				if got[i] != in[i] {
					t.Fatalf("size %dx%d: cw[%d] = 0x%02X, want 0x%02X", spec.symSize, spec.symSize, i, got[i], in[i])
				}
			}
		}
	})

	// 2. Direct GF(256) poly 0x12D RS error correction (b=1 Forney).
	t.Run("RSGF256Poly301Correction", func(t *testing.T) {
		data := []byte("DataMatrix-ECC200-RS-Test")
		ecLen := 18 // corrects up to 9 byte errors
		ec := rsEncodeDataMatrixGF256(data, ecLen)
		block := append(append([]byte(nil), data...), ec...)

		// Corrupt 7 distinct bytes across both data and EC portions.
		corruptIdx := []int{0, 4, 9, 15, 22, len(data) + 1, len(data) + 10}
		for k, idx := range corruptIdx {
			block[idx] ^= byte(0x55 + k*19)
		}
		if !rsCorrectDataMatrixGF256(block, ecLen) {
			t.Fatalf("rsCorrectDataMatrixGF256 failed to recover 7 errors with ecLen=%d", ecLen)
		}
		if string(block[:len(data)]) != string(data) {
			t.Fatalf("recovered %q, want %q", string(block[:len(data)]), string(data))
		}

		// Corrupt 10 bytes (> ecLen/2=9) -> must reject.
		bad := append(append([]byte(nil), data...), ec...)
		for i := 0; i < 10; i++ {
			bad[i*2] ^= 0xA5
		}
		if rsCorrectDataMatrixGF256(bad, ecLen) {
			t.Fatalf("expected 10 errors (ecLen=18) to fail RS correction")
		}
	})

	// 3. End-to-end rendered image round-trips across sizes 12x12, 16x16, 24x24, 32x32,
	//    encodation modes ASCII / C40 / Text / Base256, rotations, and RS error injection.
	bg := [3]uint8{255, 255, 255}
	cases := []struct {
		name    string
		size    int
		mode    string
		payload string
		modPx   int
		rotDeg  int
		corrupt int
	}{
		{"12x12_ASCII", 12, "ascii", "AB1234", 6, 0, 0},
		{"16x16_ASCII", 16, "ascii", "DM-16x16-99", 5, 0, 0},
		{"16x16_C40", 16, "c40", "HELLO WORLD 123", 5, 0, 0},
		{"16x16_Text", 16, "text", "hello world 456", 5, 0, 0},
		{"16x16_Base256", 16, "base256", "Bin\x00Data!9", 5, 0, 0},
		{"24x24_ASCII_RS", 24, "ascii", "ECC200-24x24-RS-RECOVER-2026!", 5, 0, 4},
		{"24x24_Base256_Rot90", 24, "base256", "DataMatrix Base256 Rotated 90!", 5, 90, 0},
		{"32x32_MultiRegion_ASCII", 32, "ascii", "32x32 Multi-Region DataMatrix with 2x2 alignment crosses!", 5, 0, 0},
		{"32x32_MultiRegion_C40_Rot180", 32, "c40", "MULTI-REGION C40 32X32 ROTATED 180 DEGREES TEST 2026", 4, 180, 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			grid := buildSyntheticDataMatrix(tc.size, tc.mode, tc.payload)
			if tc.corrupt > 0 {
				// Flip interior data modules away from borders and 32x32 crosses.
				flipped := 0
				for r := 2; r < tc.size-2 && flipped < tc.corrupt; r += 3 {
					c := 2 + (flipped*3)%(tc.size-4)
					// Skip 32x32 internal alignment cross rows/cols (15, 16).
					if tc.size == 32 && (r == 15 || r == 16 || c == 15 || c == 16) {
						continue
					}
					grid[r*tc.size+c] ^= 1
					flipped++
				}
				if flipped != tc.corrupt {
					t.Fatalf("injected %d errors, want %d", flipped, tc.corrupt)
				}
			}

			margin := 28
			canvasSize := tc.size*tc.modPx + margin*2
			img := makePaperCanvas(canvasSize, canvasSize, bg)
			renderQRMatrixOnCanvas(img, grid, tc.size, margin, margin, tc.modPx)
			if tc.rotDeg != 0 {
				img = rotate90(img, tc.rotDeg)
			}

			got := detectDataMatrixWithGrayContext(context.Background(), img, nil, float64(canvasSize), float64(canvasSize))
			if len(got) != 1 || got[0].Format != "DATA-MATRIX" || got[0].Value != tc.payload {
				t.Fatalf("%s: expected DATA-MATRIX %q, got %+v", tc.name, tc.payload, got)
			}
		})
	}
}

// ============================================================================
// Tests: Pure-Go PDF417 (ISO/IEC 15438 Table, GF(929) RS, Text/Numeric/Byte)
// ============================================================================

func TestPDF417TableAndRoundTrip(t *testing.T) {
	// 1. Verify all 3 x 929 = 2787 ISO/IEC 15438 codeword patterns satisfy invariants.
	t.Run("ISO15438TableInvariants", func(t *testing.T) {
		if pdf417Patterns[0][0] != 0x1d5c0 || pdf417Patterns[0][1] != 0x1eaf0 || pdf417Patterns[0][5] != 0x1f53e {
			t.Fatalf("Cluster 0 header mismatch: %05x %05x %05x",
				pdf417Patterns[0][0], pdf417Patterns[0][1], pdf417Patterns[0][5])
		}
		for ci := 0; ci < 3; ci++ {
			seen := make(map[uint32]int, 929)
			for cw := 0; cw < 929; cw++ {
				pat := pdf417Patterns[ci][cw]
				if pat>>16 != 1 || pat&1 != 0 {
					t.Fatalf("cluster %d cw %d pattern 0x%05x bad start/end bits", ci*3, cw, pat)
				}
				if prev, dup := seen[pat]; dup {
					t.Fatalf("cluster %d duplicate pattern 0x%05x at cw %d and %d", ci*3, pat, prev, cw)
				}
				seen[pat] = cw
				w := pdf417Widths[ci][cw]
				sum := 0
				for i := 0; i < 8; i++ {
					if w[i] < 1 || w[i] > 6 {
						t.Fatalf("cluster %d cw %d run %d out of range: %d", ci*3, cw, i, w[i])
					}
					sum += int(w[i])
				}
				if sum != 17 {
					t.Fatalf("cluster %d cw %d width sum %d != 17", ci*3, cw, sum)
				}
				k := (int(w[0]) - int(w[2]) + int(w[4]) - int(w[6])) % 9
				if k < 0 {
					k += 9
				}
				if k != ci*3 {
					t.Fatalf("cluster %d cw %d computed K=%d != %d", ci*3, cw, k, ci*3)
				}
			}
		}
	})

	// 2. Verify GF(929) Reed-Solomon correction directly.
	t.Run("RSGF929Correction", func(t *testing.T) {
		allCW, _ := buildPDF417Matrix("text", "GF929-RS-CORRECTION-CHECK", 4, 3) // ecCount=16 -> corrects up to 8 errors
		orig := append([]int(nil), allCW...)
		// Corrupt 4 codewords across data and EC regions.
		allCW[1] = (allCW[1] + 123) % 929
		allCW[5] = (allCW[5] + 456) % 929
		allCW[9] = (allCW[9] + 789) % 929
		allCW[len(allCW)-2] = (allCW[len(allCW)-2] + 321) % 929
		if !rsCorrectGF929(allCW, 16) {
			t.Fatalf("rsCorrectGF929 failed to correct 4 codeword errors")
		}
		for i := range orig {
			if allCW[i] != orig[i] {
				t.Fatalf("cw[%d] = %d, want %d after RS correction", i, allCW[i], orig[i])
			}
		}
	})

	// 3. End-to-end rendered image round-trips: Text, Numeric, Byte (mult6 & non-mult6), rotated 180, RS-corrupted.
	bg := [3]uint8{255, 255, 255}
	cases := []struct {
		name     string
		mode     string
		payload  string
		dataCols int
		ecLevel  int
		modW     int
		rowH     int
		rot180   bool
		corrupt  int
	}{
		{"TextCompaction_MixedCase", "text", "Hello GoPDF-2026! Invoice #42: $199.50 (Paid)", 4, 2, 2, 8, false, 0},
		{"NumericCompaction_LeadingZeros", "numeric", "00012345678901234567890123456789012", 3, 2, 2, 8, false, 0},
		{"ByteCompaction_Mult6", "byte", "PDF417_BYTE6_OK_12", 4, 2, 2, 8, false, 0},
		{"ByteCompaction_NonMult6", "byte", "Raw\x01Byte\x7fMode!", 3, 2, 2, 8, false, 0},
		{"TextCompaction_Rotated180", "text", "UPSIDE-DOWN PDF417 TEST", 3, 2, 2, 9, true, 0},
		{"TextCompaction_RSCorrupted", "text", "RS-PROTECTED-PDF417-ROW", 4, 3, 2, 8, false, 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allCW, rows := buildPDF417Matrix(tc.mode, tc.payload, tc.dataCols, tc.ecLevel)
			if tc.corrupt > 0 {
				for k := 0; k < tc.corrupt; k++ {
					allCW[1+k*3] = (allCW[1+k*3] + 77) % 929
				}
			}
			totalMods := 17 + 17 + tc.dataCols*17 + 17 + 18
			marginX, marginY := 30, 24
			w := totalMods*tc.modW + marginX*2
			h := rows*tc.rowH + marginY*2
			img := makePaperCanvas(w, h, bg)
			renderPDF417OnCanvas(img, allCW, rows, tc.dataCols, tc.ecLevel, marginX, marginY, tc.modW, tc.rowH)
			if tc.rot180 {
				img = rotate90(img, 180)
			}

			got := detectPDF417WithGrayContext(context.Background(), img, nil, float64(w), float64(h))
			if len(got) != 1 || got[0].Format != "PDF417" || got[0].Value != tc.payload {
				t.Fatalf("%s: expected PDF417 %q, got %+v", tc.name, tc.payload, got)
			}
		})
	}
}

// ============================================================================
// Tests: Extended 1D Barcodes (EAN-8, ITF / ITF-14, Codabar) & Unified Entry
// ============================================================================

func TestEAN8Decode(t *testing.T) {
	bg := [3]uint8{255, 255, 255}

	t.Run("ValidCodes", func(t *testing.T) {
		for _, code := range []string{"96385074", "55123457", "01234565"} {
			img := makePaperCanvas(360, 150, bg)
			renderEAN8OnCanvas(img, code, 45, 35, 3, 75)

			got := detectExtendedBarcodesWithGrayContext(context.Background(), img, nil, 360, 150)
			if len(got) != 1 || got[0].Format != "EAN-8" || got[0].Value != code {
				t.Fatalf("expected EAN-8 %q, got %+v", code, got)
			}
		}
	})

	t.Run("InvalidChecksumRejected", func(t *testing.T) {
		img := makePaperCanvas(360, 150, bg)
		renderEAN8OnCanvas(img, "96385075", 45, 35, 3, 75) // 4 -> 5 breaks Mod-10

		got := detectExtendedBarcodesWithGrayContext(context.Background(), img, nil, 360, 150)
		for _, bc := range got {
			if bc.Format == "EAN-8" {
				t.Fatalf("expected invalid EAN-8 checksum rejected, got %+v", bc)
			}
		}
	})

	t.Run("ReversedScan180", func(t *testing.T) {
		img := makePaperCanvas(360, 150, bg)
		renderEAN8OnCanvas(img, "96385074", 45, 35, 3, 75)
		flipped := rotate90(img, 180)

		got := detectExtendedBarcodesWithGrayContext(context.Background(), flipped, nil, 360, 150)
		if len(got) != 1 || got[0].Format != "EAN-8" || got[0].Value != "96385074" {
			t.Fatalf("expected 180-deg EAN-8 '96385074', got %+v", got)
		}
	})
}

func TestITFAndITF14Decode(t *testing.T) {
	bg := [3]uint8{255, 255, 255}

	t.Run("ValidITF14", func(t *testing.T) {
		for _, code := range []string{"00012345600012", "10012345678902"} {
			img := makePaperCanvas(520, 160, bg)
			renderITFOnCanvas(img, code, 45, 35, 2, 5, 75)

			got := detectExtendedBarcodesWithGrayContext(context.Background(), img, nil, 520, 160)
			if len(got) != 1 || got[0].Format != "ITF" || got[0].Value != code {
				t.Fatalf("expected ITF-14 %q, got %+v", code, got)
			}
		}
	})

	t.Run("InvalidITF14ChecksumRejected", func(t *testing.T) {
		img := makePaperCanvas(520, 160, bg)
		// Flip last check digit (2 -> 3) so GTIN-14 Mod-10 fails.
		renderITFOnCanvas(img, "00012345600013", 45, 35, 2, 5, 75)

		got := detectExtendedBarcodesWithGrayContext(context.Background(), img, nil, 520, 160)
		for _, bc := range got {
			if bc.Format == "ITF" {
				t.Fatalf("expected invalid ITF-14 checksum rejected, got %+v", bc)
			}
		}
	})

	t.Run("GeneralEvenLength6_8_10", func(t *testing.T) {
		for _, code := range []string{"123456", "20260419", "9876543210"} {
			img := makePaperCanvas(460, 160, bg)
			renderITFOnCanvas(img, code, 45, 35, 2, 6, 75)

			got := detectExtendedBarcodesWithGrayContext(context.Background(), img, nil, 460, 160)
			if len(got) != 1 || got[0].Format != "ITF" || got[0].Value != code {
				t.Fatalf("expected ITF %q, got %+v", code, got)
			}
		}
	})

	t.Run("ReversedScan180", func(t *testing.T) {
		img := makePaperCanvas(520, 160, bg)
		renderITFOnCanvas(img, "00012345600012", 45, 35, 2, 5, 75)
		flipped := rotate90(img, 180)

		got := detectExtendedBarcodesWithGrayContext(context.Background(), flipped, nil, 520, 160)
		if len(got) != 1 || got[0].Format != "ITF" || got[0].Value != "00012345600012" {
			t.Fatalf("expected 180-deg ITF '00012345600012', got %+v", got)
		}
	})
}

func TestCodabarDecode(t *testing.T) {
	bg := [3]uint8{255, 255, 255}

	cases := []string{
		"A12345B",
		"C09-87$6D",
		"B42:10/3.5+A",
		"D7654321C",
	}
	for _, code := range cases {
		t.Run(code, func(t *testing.T) {
			img := makePaperCanvas(600, 160, bg)
			renderCodabarOnCanvas(img, code, 40, 35, 2, 5, 75)

			got := detectExtendedBarcodesWithGrayContext(context.Background(), img, nil, 600, 160)
			if len(got) != 1 || got[0].Format != "CODABAR" || got[0].Value != code {
				t.Fatalf("expected CODABAR %q, got %+v", code, got)
			}
		})
	}

	t.Run("ReversedScan180", func(t *testing.T) {
		img := makePaperCanvas(520, 160, bg)
		renderCodabarOnCanvas(img, "A98-76/5B", 40, 35, 2, 5, 75)
		flipped := rotate90(img, 180)

		got := detectExtendedBarcodesWithGrayContext(context.Background(), flipped, nil, 520, 160)
		if len(got) != 1 || got[0].Format != "CODABAR" || got[0].Value != "A98-76/5B" {
			t.Fatalf("expected 180-deg CODABAR 'A98-76/5B', got %+v", got)
		}
	})

	t.Run("CompositeMultiFormatAndCanceledCtx", func(t *testing.T) {
		img := makePaperCanvas(700, 520, bg)
		// Top-left: DataMatrix 16x16
		dm := buildSyntheticDataMatrix(16, "ascii", "COMP-DM-1")
		renderQRMatrixOnCanvas(img, dm, 16, 40, 30, 5)
		// Top-right: EAN-8
		renderEAN8OnCanvas(img, "55123457", 300, 40, 3, 70)
		// Middle: PDF417
		cw, rows := buildPDF417Matrix("text", "COMP-PDF417", 3, 2)
		renderPDF417OnCanvas(img, cw, rows, 3, 2, 40, 165, 2, 8)
		// Bottom-left: Codabar
		renderCodabarOnCanvas(img, "C12.34+D", 40, 330, 2, 5, 70)
		// Bottom-right: ITF-14
		renderITFOnCanvas(img, "00012345600012", 310, 420, 2, 5, 65)
		// Decorative text line
		drawSyntheticTextLine(img, 30, 650, 495, 10, color.NRGBA{30, 30, 30, 255})

		got := detectExtendedBarcodesWithGrayContext(context.Background(), img, nil, 700, 520)
		want := map[string]string{
			"DATA-MATRIX": "COMP-DM-1",
			"EAN-8":       "55123457",
			"PDF417":      "COMP-PDF417",
			"CODABAR":     "C12.34+D",
			"ITF":         "00012345600012",
		}
		found := make(map[string]string)
		for _, bc := range got {
			found[bc.Format] = bc.Value
		}
		for f, v := range want {
			if found[f] != v {
				t.Fatalf("composite page missing %s=%q; got all: %+v", f, v, got)
			}
		}

		// Canceled context must return empty cleanly.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if res := detectExtendedBarcodesWithGrayContext(ctx, img, nil, 700, 520); len(res) != 0 {
			t.Fatalf("expected empty on canceled ctx, got %+v", res)
		}
	})
}
