package main

import (
	"image"
	"math"
	"strings"
	"unicode"
)

// BenchCaseResult captures quantitative quality, visual fidelity, compliance,
// and performance metrics for one benchmark document case.
type BenchCaseResult struct {
	Name             string  `json:"name"`
	Pages            int     `json:"pages"`
	InputBytes       int64   `json:"input_bytes"`
	OutputBytes      int64   `json:"output_bytes"`
	CompressionRatio float64 `json:"compression_ratio"`
	DurationMs       float64 `json:"duration_ms"`
	PagesPerSec      float64 `json:"pages_per_sec"`
	PeakHeapMB       float64 `json:"peak_heap_mb"`
	CER              float64 `json:"cer"`
	WER              float64 `json:"wer"`
	TableF1          float64 `json:"table_f1"`
	PSNR             float64 `json:"psnr"`
	SSIM             float64 `json:"ssim"`
	Verified         bool    `json:"verified"`
	PDFAVerified     bool    `json:"pdfa_verified"`
	PDFUAVerified    bool    `json:"pdfua_verified"`
	Error            string  `json:"error,omitempty"`

	// Internal flags tracking whether optional metrics were evaluated for this
	// case so summaries and tables distinguish N/A from a measured 0.0.
	hasTruth  bool
	hasTable  bool
	hasVisual bool
}

// BenchSummary aggregates results across all benchmark cases in a run.
type BenchSummary struct {
	Timestamp       string            `json:"timestamp"`
	OCRBackend      string            `json:"ocr_backend"`
	Mode            string            `json:"mode"`
	Cases           []BenchCaseResult `json:"cases"`
	MeanCER         float64           `json:"mean_cer"`
	MeanWER         float64           `json:"mean_wer"`
	MeanSSIM        float64           `json:"mean_ssim"`
	MeanPSNR        float64           `json:"mean_psnr"`
	MeanCompression float64           `json:"mean_compression"`
	TotalPages      int               `json:"total_pages"`
	PagesPerSec     float64           `json:"pages_per_sec"`
}

// ComputeCER returns the whitespace-normalized, rune-level Character Error Rate:
//
//	Levenshtein(refRunes, hypRunes) / len(refRunes)
//
// Returns 0.0 when both normalized strings are empty, and 1.0 when reference
// is empty while hypothesis is non-empty.
func ComputeCER(reference, hypothesis string) float64 {
	ref := []rune(normalizeWhitespace(reference))
	hyp := []rune(normalizeWhitespace(hypothesis))
	if len(ref) == 0 {
		if len(hyp) == 0 {
			return 0.0
		}
		return 1.0
	}
	dist := levenshteinRunes(ref, hyp)
	return float64(dist) / float64(len(ref))
}

// ComputeWER returns the Word Error Rate on case-insensitive,
// punctuation-trimmed word tokens:
//
//	Levenshtein(refWords, hypWords) / len(refWords)
//
// Returns 0.0 when both token sequences are empty, and 1.0 when reference has
// no words while hypothesis has at least one.
func ComputeWER(reference, hypothesis string) float64 {
	ref := tokenizeWords(reference)
	hyp := tokenizeWords(hypothesis)
	if len(ref) == 0 {
		if len(hyp) == 0 {
			return 0.0
		}
		return 1.0
	}
	dist := levenshteinStrings(ref, hyp)
	return float64(dist) / float64(len(ref))
}

// ComputeTableF1 computes cell-level precision, recall, and F1 comparing
// ground-truth table cells (expected) against extracted ConvertedTable.Rows
// (got).
//
// Cells are normalized by collapsing whitespace, trimming, and lowercasing;
// blank padding cells are ignored. Exact (row, col) positional matches are
// credited first, followed by multiset matches on remaining normalized cells so
// minor row/column offset shifts do not collapse recall to zero while duplicate
// cell values are still counted accurately.
func ComputeTableF1(expected, got [][]string) (precision, recall, f1 float64) {
	expNorm, expCount := normalizeTableGrid(expected)
	gotNorm, gotCount := normalizeTableGrid(got)

	if expCount == 0 && gotCount == 0 {
		return 1.0, 1.0, 1.0
	}
	if expCount == 0 || gotCount == 0 {
		return 0.0, 0.0, 0.0
	}

	expRem := make(map[string]int, expCount)
	gotRem := make(map[string]int, gotCount)
	matched := 0

	maxRows := len(expNorm)
	if len(gotNorm) > maxRows {
		maxRows = len(gotNorm)
	}
	for r := 0; r < maxRows; r++ {
		var eRow, gRow []string
		if r < len(expNorm) {
			eRow = expNorm[r]
		}
		if r < len(gotNorm) {
			gRow = gotNorm[r]
		}
		maxCols := len(eRow)
		if len(gRow) > maxCols {
			maxCols = len(gRow)
		}
		for c := 0; c < maxCols; c++ {
			var eVal, gVal string
			if c < len(eRow) {
				eVal = eRow[c]
			}
			if c < len(gRow) {
				gVal = gRow[c]
			}
			if eVal != "" && eVal == gVal {
				matched++
				continue
			}
			if eVal != "" {
				expRem[eVal]++
			}
			if gVal != "" {
				gotRem[gVal]++
			}
		}
	}

	for val, ec := range expRem {
		if gc := gotRem[val]; gc > 0 {
			if ec < gc {
				matched += ec
			} else {
				matched += gc
			}
		}
	}

	precision = float64(matched) / float64(gotCount)
	recall = float64(matched) / float64(expCount)
	if precision+recall > 0 {
		f1 = 2 * precision * recall / (precision + recall)
	}
	return precision, recall, f1
}

// ComputePSNRAndSSIM computes the Peak Signal-to-Noise Ratio (in dB, capped at
// 100.0 for identical images) and true windowed Structural Similarity Index
// (SSIM over 8x8 luminance windows with standard Wang et al. constants
// C1 = (0.01*255)^2 and C2 = (0.03*255)^2).
//
// If imgB has different dimensions from imgA (for example, off by a few pixels
// after PDF rasterization), imgB is smoothly resampled to imgA's dimensions via
// bilinear interpolation before scoring.
func ComputePSNRAndSSIM(imgA, imgB image.Image) (psnrDB float64, ssim float64) {
	if imgA == nil || imgB == nil {
		return 0, 0
	}
	bA := imgA.Bounds()
	bB := imgB.Bounds()
	w, h := bA.Dx(), bA.Dy()
	if w <= 0 || h <= 0 || bB.Dx() <= 0 || bB.Dy() <= 0 {
		return 0, 0
	}

	rgbaA := toNRGBA(imgA)
	rgbaB := toNRGBA(imgB)
	if rgbaB.Bounds().Dx() != w || rgbaB.Bounds().Dy() != h {
		rgbaB = resizeNRGBABilinear(rgbaB, w, h)
	}

	// Compute RGB MSE for PSNR and BT.601 luminance planes for windowed SSIM.
	lumaA := make([]float64, w*h)
	lumaB := make([]float64, w*h)
	var sse float64
	for y := 0; y < h; y++ {
		offA := y * rgbaA.Stride
		offB := y * rgbaB.Stride
		rowIdx := y * w
		for x := 0; x < w; x++ {
			pa := rgbaA.Pix[offA+x*4 : offA+x*4+3]
			pb := rgbaB.Pix[offB+x*4 : offB+x*4+3]

			dr := float64(pa[0]) - float64(pb[0])
			dg := float64(pa[1]) - float64(pb[1])
			db := float64(pa[2]) - float64(pb[2])
			sse += dr*dr + dg*dg + db*db

			lumaA[rowIdx+x] = 0.299*float64(pa[0]) + 0.587*float64(pa[1]) + 0.114*float64(pa[2])
			lumaB[rowIdx+x] = 0.299*float64(pb[0]) + 0.587*float64(pb[1]) + 0.114*float64(pb[2])
		}
	}

	mse := sse / float64(w*h*3)
	if mse <= 1e-12 {
		psnrDB = 100.0
	} else {
		psnrDB = 10.0 * math.Log10((255.0*255.0)/mse)
		if psnrDB > 100.0 {
			psnrDB = 100.0
		}
		if psnrDB < 0.0 {
			psnrDB = 0.0
		}
	}

	ssim = computeWindowedSSIM(lumaA, lumaB, w, h)
	return psnrDB, ssim
}

// computeWindowedSSIM evaluates true sliding 8x8 luminance-window SSIM across
// the full image using a separable 2-pass box filter (horizontal 8-tap sum into
// a rolling 8-row ring buffer, then vertical 8-tap sum). This runs in O(w*h)
// time with O(w) auxiliary memory and avoids cumulative floating-point drift.
func computeWindowedSSIM(a, b []float64, w, h int) float64 {
	const (
		winSize = 8
		c1      = (0.01 * 255.0) * (0.01 * 255.0) // 6.5025
		c2      = (0.03 * 255.0) * (0.03 * 255.0) // 58.5225
	)

	winW := winSize
	if w < winW {
		winW = w
	}
	winH := winSize
	if h < winH {
		winH = h
	}
	outW := w - winW + 1
	outH := h - winH + 1
	if outW <= 0 || outH <= 0 {
		return 0
	}

	invN := 1.0 / float64(winW*winH)

	// Rolling ring buffer of horizontal window sums for the last winH rows.
	type horizRow struct {
		sA  []float64
		sB  []float64
		sA2 []float64
		sB2 []float64
		sAB []float64
	}
	ring := make([]horizRow, winH)
	for i := range ring {
		ring[i] = horizRow{
			sA:  make([]float64, outW),
			sB:  make([]float64, outW),
			sA2: make([]float64, outW),
			sB2: make([]float64, outW),
			sAB: make([]float64, outW),
		}
	}

	var ssimSum float64
	for y := 0; y < h; y++ {
		hr := &ring[y%winH]
		rowOff := y * w
		for x := 0; x < outW; x++ {
			var sA, sB, sA2, sB2, sAB float64
			base := rowOff + x
			for dx := 0; dx < winW; dx++ {
				va := a[base+dx]
				vb := b[base+dx]
				sA += va
				sB += vb
				sA2 += va * va
				sB2 += vb * vb
				sAB += va * vb
			}
			hr.sA[x] = sA
			hr.sB[x] = sB
			hr.sA2[x] = sA2
			hr.sB2[x] = sB2
			hr.sAB[x] = sAB
		}

		if y < winH-1 {
			continue
		}

		for x := 0; x < outW; x++ {
			var sA, sB, sA2, sB2, sAB float64
			for dy := 0; dy < winH; dy++ {
				r := &ring[dy]
				sA += r.sA[x]
				sB += r.sB[x]
				sA2 += r.sA2[x]
				sB2 += r.sB2[x]
				sAB += r.sAB[x]
			}

			muA := sA * invN
			muB := sB * invN
			varA := sA2*invN - muA*muA
			if varA < 0 {
				varA = 0
			}
			varB := sB2*invN - muB*muB
			if varB < 0 {
				varB = 0
			}
			covAB := sAB*invN - muA*muB
			// Enforce Cauchy-Schwarz |covAB| <= sqrt(varA*varB) so floating-point
			// rounding on uniform or identical windows stays exact in [-1, 1].
			maxCov := math.Sqrt(varA * varB)
			if covAB > maxCov {
				covAB = maxCov
			} else if covAB < -maxCov {
				covAB = -maxCov
			}

			num := (2*muA*muB + c1) * (2*covAB + c2)
			den := (muA*muA + muB*muB + c1) * (varA + varB + c2)
			if den > 0 {
				ssimSum += num / den
			}
		}
	}

	meanSSIM := ssimSum / float64(outW*outH)
	if meanSSIM > 1.0 {
		meanSSIM = 1.0
	} else if meanSSIM < -1.0 {
		meanSSIM = -1.0
	}
	return meanSSIM
}

func toNRGBA(src image.Image) *image.NRGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if nrgba, ok := src.(*image.NRGBA); ok && b.Min.X == 0 && b.Min.Y == 0 {
		return nrgba
	}
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		dstOff := y * dst.Stride
		for x := 0; x < w; x++ {
			r, g, bl, a := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			// Convert alpha-premultiplied 16-bit RGBA to non-premultiplied 8-bit NRGBA.
			if a == 0 {
				dst.Pix[dstOff+x*4+0] = 0
				dst.Pix[dstOff+x*4+1] = 0
				dst.Pix[dstOff+x*4+2] = 0
				dst.Pix[dstOff+x*4+3] = 0
			} else if a == 0xffff {
				dst.Pix[dstOff+x*4+0] = uint8(r >> 8)
				dst.Pix[dstOff+x*4+1] = uint8(g >> 8)
				dst.Pix[dstOff+x*4+2] = uint8(bl >> 8)
				dst.Pix[dstOff+x*4+3] = 255
			} else {
				dst.Pix[dstOff+x*4+0] = uint8((r * 0xffff / a) >> 8)
				dst.Pix[dstOff+x*4+1] = uint8((g * 0xffff / a) >> 8)
				dst.Pix[dstOff+x*4+2] = uint8((bl * 0xffff / a) >> 8)
				dst.Pix[dstOff+x*4+3] = uint8(a >> 8)
			}
		}
	}
	return dst
}

// resizeNRGBABilinear smoothly resamples src to (dstW, dstH) using bilinear
// interpolation aligned at pixel centers.
func resizeNRGBABilinear(src *image.NRGBA, dstW, dstH int) *image.NRGBA {
	srcW := src.Bounds().Dx()
	srcH := src.Bounds().Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}

	scaleX := float64(srcW) / float64(dstW)
	scaleY := float64(srcH) / float64(dstH)

	for y := 0; y < dstH; y++ {
		sy := (float64(y)+0.5)*scaleY - 0.5
		if sy < 0 {
			sy = 0
		} else if sy > float64(srcH-1) {
			sy = float64(srcH - 1)
		}
		y0 := int(math.Floor(sy))
		y1 := y0 + 1
		if y1 >= srcH {
			y1 = srcH - 1
		}
		wy := sy - float64(y0)
		wy0 := 1.0 - wy

		row0 := y0 * src.Stride
		row1 := y1 * src.Stride
		dstRow := y * dst.Stride

		for x := 0; x < dstW; x++ {
			sx := (float64(x)+0.5)*scaleX - 0.5
			if sx < 0 {
				sx = 0
			} else if sx > float64(srcW-1) {
				sx = float64(srcW - 1)
			}
			x0 := int(math.Floor(sx))
			x1 := x0 + 1
			if x1 >= srcW {
				x1 = srcW - 1
			}
			wx := sx - float64(x0)
			wx0 := 1.0 - wx

			w00 := wx0 * wy0
			w10 := wx * wy0
			w01 := wx0 * wy
			w11 := wx * wy

			i00 := row0 + x0*4
			i10 := row0 + x1*4
			i01 := row1 + x0*4
			i11 := row1 + x1*4
			di := dstRow + x*4

			for c := 0; c < 4; c++ {
				val := w00*float64(src.Pix[i00+c]) +
					w10*float64(src.Pix[i10+c]) +
					w01*float64(src.Pix[i01+c]) +
					w11*float64(src.Pix[i11+c])
				if val < 0 {
					val = 0
				} else if val > 255 {
					val = 255
				}
				dst.Pix[di+c] = uint8(math.Round(val))
			}
		}
	}
	return dst
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func tokenizeWords(s string) []string {
	fields := strings.Fields(s)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		w := strings.TrimFunc(strings.ToLower(f), unicode.IsPunct)
		if w != "" {
			out = append(out, w)
		}
	}
	return out
}

func normalizeTableCell(s string) string {
	return strings.ToLower(normalizeWhitespace(s))
}

func normalizeTableGrid(rows [][]string) ([][]string, int) {
	if len(rows) == 0 {
		return nil, 0
	}
	out := make([][]string, len(rows))
	count := 0
	for r, row := range rows {
		normRow := make([]string, len(row))
		for c, cell := range row {
			v := normalizeTableCell(cell)
			normRow[c] = v
			if v != "" {
				count++
			}
		}
		out[r] = normRow
	}
	return out, count
}

func levenshteinRunes(a, b []rune) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	if len(a) < len(b) {
		a, b = b, a
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		ai := a[i-1]
		for j := 1; j <= len(b); j++ {
			cost := 1
			if ai == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			best := del
			if ins < best {
				best = ins
			}
			if sub < best {
				best = sub
			}
			curr[j] = best
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

func levenshteinStrings(a, b []string) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	if len(a) < len(b) {
		a, b = b, a
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		ai := a[i-1]
		for j := 1; j <= len(b); j++ {
			cost := 1
			if ai == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			best := del
			if ins < best {
				best = ins
			}
			if sub < best {
				best = sub
			}
			curr[j] = best
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}
