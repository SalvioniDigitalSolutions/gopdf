package gopdf

import (
	"bytes"
	"context"
	"encoding/xml"
	"image"
	"image/png"
	"math"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Pure-Go 1D barcode (Code 39, Code 128, EAN-13/UPC-A), 2D QR Code (Versions
// 1..6 with Reed-Solomon GF(256) error correction), optional local zbarimg
// bridge, and mathematical formula detection + Unicode-to-LaTeX / local math
// OCR support.

// ConvertedBarcode represents a 1D or 2D barcode detected on a scanned page,
// with bounding coordinates in top-left PDF points matching ConvertedBlock.
type ConvertedBarcode struct {
	Format     string  `json:"format"`
	Value      string  `json:"value"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	Confidence float64 `json:"confidence,omitempty"`
}

// ConvertedFormula represents a display or inline mathematical formula
// detected on a scanned page, with bounding coordinates in top-left PDF points.
type ConvertedFormula struct {
	Text    string  `json:"text"`
	LaTeX   string  `json:"latex,omitempty"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	W       float64 `json:"w"`
	H       float64 `json:"h"`
	Display bool    `json:"display"`
}

// detectBarcodesContext detects and decodes 1D barcodes (Code 39, Code 128,
// EAN-13 / UPC-A) and 2D QR codes (Versions 1..6) using 100% pure Go, and
// optionally merges additional formats from a local `zbarimg` CLI if found on
// PATH. Results are deduplicated by canonical (Format, Value).
func detectBarcodesContext(ctx context.Context, img *image.NRGBA, pageW, pageH float64) []ConvertedBarcode {
	return detectBarcodesWithGrayContext(ctx, img, nil, pageW, pageH)
}

// detectBarcodesWithGrayContext detects and decodes 1D barcodes and 2D QR
// codes, reusing a precomputed w*h grayscale luminance slice when non-nil and
// matching img's dimensions to avoid redundant full-frame RGBA conversion.
func detectBarcodesWithGrayContext(ctx context.Context, img *image.NRGBA, gray []uint8, pageW, pageH float64) []ConvertedBarcode {
	if img == nil || ctx.Err() != nil {
		return nil
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 21 || h < 21 {
		return nil
	}
	if pageW <= 0 {
		pageW = float64(w)
	}
	if pageH <= 0 {
		pageH = float64(h)
	}
	scaleX := pageW / float64(w)
	scaleY := pageH / float64(h)

	if len(gray) != w*h {
		gray = make([]uint8, w*h)
		minXOff := (b.Min.X - img.Rect.Min.X) * 4
		for y := 0; y < h; y++ {
			sRow := (b.Min.Y+y-img.Rect.Min.Y)*img.Stride + minXOff
			row := img.Pix[sRow : sRow+w*4]
			gRow := gray[y*w : y*w+w]
			for x, o := 0, 0; x < w; x, o = x+1, o+4 {
				r, g, bl := row[o], row[o+1], row[o+2]
				if r == g && g == bl {
					gRow[x] = r
				} else {
					gRow[x] = uint8((299*int(r) + 587*int(g) + 114*int(bl) + 500) / 1000)
				}
			}
		}
	}

	var out []ConvertedBarcode

	// 1. Pure-Go 1D barcodes (Code 39, Code 128, EAN-13 / UPC-A).
	if ctx.Err() == nil {
		out = append(out, detect1DBarcodes(ctx, gray, w, h, scaleX, scaleY)...)
	}

	// 2. Pure-Go 2D QR Codes (Versions 1..6 with RS GF(256) ECC).
	if ctx.Err() == nil {
		out = append(out, detectQRCodes(ctx, gray, w, h, scaleX, scaleY)...)
	}

	// 2b. Extended pure-Go barcodes & 2D codes (QR V7..14, DataMatrix ECC200,
	// PDF417, EAN-8, ITF / ITF-14, Codabar).
	if ctx.Err() == nil {
		out = append(out, detectExtendedBarcodesWithGrayContext(ctx, img, gray, pageW, pageH)...)
	}

	// 3. Optional local zbarimg bridge (silently skipped if absent).
	if ctx.Err() == nil {
		if zbarRes := detectBarcodesZBar(ctx, img, w, h, scaleX, scaleY); len(zbarRes) > 0 {
			out = append(out, zbarRes...)
		}
	}

	return dedupeBarcodes(out)
}

func normalizeBarcodeFormat(f string) string {
	s := strings.ToUpper(strings.TrimSpace(f))
	s = strings.ReplaceAll(s, "_", "-")
	switch s {
	case "QR", "QR-CODE", "QRCODE":
		return "QR"
	case "CODE39", "CODE-39":
		return "CODE-39"
	case "CODE128", "CODE-128":
		return "CODE-128"
	case "I2/5", "I25", "ITF":
		return "ITF"
	case "EAN13", "EAN-13":
		return "EAN-13"
	case "UPCA", "UPC-A":
		return "UPC-A"
	default:
		return s
	}
}

// barcodeValueUTF8 returns v unchanged when it is valid UTF-8 and otherwise
// reads it as ISO/IEC 8859-1, the default character set of QR byte mode,
// Code 128 FNC4 and Data Matrix upper shift, so decoded 8-bit payloads are
// not turned into U+FFFD by the JSON/Office/Markdown exports.
func barcodeValueUTF8(v string) string {
	if utf8.ValidString(v) {
		return v
	}
	r := make([]rune, len(v))
	for i := 0; i < len(v); i++ {
		r[i] = rune(v[i])
	}
	return string(r)
}

func dedupeBarcodes(in []ConvertedBarcode) []ConvertedBarcode {
	if len(in) <= 1 {
		for i := range in {
			in[i].Format = normalizeBarcodeFormat(in[i].Format)
			in[i].Value = barcodeValueUTF8(in[i].Value)
		}
		return in
	}
	type key struct{ fmt, val string }
	seen := make(map[key]int, len(in))
	out := make([]ConvertedBarcode, 0, len(in))
	for _, bc := range in {
		bc.Format = normalizeBarcodeFormat(bc.Format)
		bc.Value = barcodeValueUTF8(bc.Value)
		if bc.Value == "" {
			continue
		}
		k := key{bc.Format, bc.Value}
		// Treat UPC-A "xxxxxxxxxxxx" and EAN-13 "0xxxxxxxxxxxx" as equivalent.
		altKey := k
		if bc.Format == "UPC-A" && len(bc.Value) == 12 {
			altKey = key{"EAN-13", "0" + bc.Value}
		} else if bc.Format == "EAN-13" && len(bc.Value) == 13 && bc.Value[0] == '0' {
			altKey = key{"UPC-A", bc.Value[1:]}
		}
		if idx, ok := seen[k]; ok {
			if bc.Confidence > out[idx].Confidence {
				out[idx] = bc
			}
			continue
		}
		if altKey != k {
			if idx, ok := seen[altKey]; ok {
				if bc.Confidence > out[idx].Confidence {
					out[idx] = bc
				}
				continue
			}
		}
		seen[k] = len(out)
		out = append(out, bc)
	}
	return out
}

// ============================================================================
// Pure-Go 1D Barcode Detection & Decoding (Code 39, Code 128, EAN-13 / UPC-A)
// ============================================================================

type barcodeRun struct {
	black bool
	start float64
	width float64
}

type barcodeROI struct {
	x0, y0, x1, y1 int
}

// find1DBarcodeROIs locates high-horizontal-gradient, low-vertical-gradient
// bands characteristic of 1D barcodes.
func find1DBarcodeROIs(gray []uint8, w, h int) []barcodeROI {
	cell := 4
	cellShift := uint(2)
	stepX, stepY := 1, 1
	if w >= 900 && h >= 900 {
		cell = 8
		cellShift = 3
		stepX = 2
		stepY = 2
		if h >= 1800 {
			stepY = 4
		}
	} else if w > 1800 || h > 1800 {
		cell = 8
		cellShift = 3
	}
	gw := (w + cell - 1) >> cellShift
	gh := (h + cell - 1) >> cellShift
	energy := make([]int32, gw*gh)
	anyEnergy := false

	rowTick := 0
	for y := 1; y < h-1; y += stepY {
		gy := y >> cellShift
		eRow := energy[gy*gw : (gy+1)*gw]
		up := gray[(y-1)*w : y*w]
		mid := gray[y*w : (y+1)*w]
		dn := gray[(y+1)*w : (y+2)*w]
		xStart := 1
		if stepX == 2 {
			// Alternate odd/even columns across sampled rows so even narrow
			// 1px-2px bars trigger horizontal gradient energy reliably.
			xStart = 1 + (rowTick & 1)
		}
		rowTick++
		for x := xStart; x < w-1; x += stepX {
			gx := int(mid[x+1]) - int(mid[x-1])
			if gx < 0 {
				gx = -gx
			}
			// Since gyVal >= 0, gx - gyVal > 24 requires gx > 24; skip flat
			// background pixels before touching adjacent rows.
			if gx <= 24 {
				continue
			}
			gyVal := int(dn[x]) - int(up[x])
			if gyVal < 0 {
				gyVal = -gyVal
			}
			diff := gx - gyVal
			if diff > 24 {
				eRow[x>>cellShift] += int32(diff)
				anyEnergy = true
			}
		}
	}
	if !anyEnergy {
		return nil
	}

	// Normalize cell score by effective sampled points per cell and smooth
	// horizontally so adjacent bars & spaces coalesce into a solid barcode ROI.
	samplesPerCell := float64(cell*cell) / float64(stepX*stepY)
	cellThresh := 12.0 * samplesPerCell
	active := make([]bool, gw*gh)
	anyActive := false
	for gy := 0; gy < gh; gy++ {
		row := gy * gw
		for gx := 0; gx < gw; gx++ {
			// Horizontal box average across [-2..+2] cells.
			var acc int32
			cnt := 0
			lo := gx - 2
			if lo < 0 {
				lo = 0
			}
			hi := gx + 2
			if hi >= gw {
				hi = gw - 1
			}
			for nx := lo; nx <= hi; nx++ {
				acc += energy[row+nx]
				cnt++
			}
			if cnt > 0 && float64(acc) >= cellThresh*float64(cnt) {
				active[row+gx] = true
				anyActive = true
			}
		}
	}
	if !anyActive {
		return nil
	}

	// Connected components of active cells (8-connected).
	vis := make([]bool, gw*gh)
	var rois []barcodeROI
	queue := make([]int, 0, 256)
	for i := 0; i < gw*gh; i++ {
		if !active[i] || vis[i] {
			continue
		}
		vis[i] = true
		queue = queue[:0]
		queue = append(queue, i)
		minGX, maxGX := i%gw, i%gw
		minGY, maxGY := i/gw, i/gw
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			cx, cy := cur%gw, cur/gw
			if cx < minGX {
				minGX = cx
			}
			if cx > maxGX {
				maxGX = cx
			}
			if cy < minGY {
				minGY = cy
			}
			if cy > maxGY {
				maxGY = cy
			}
			for dy := -1; dy <= 1; dy++ {
				ny := cy + dy
				if ny < 0 || ny >= gh {
					continue
				}
				for dx := -2; dx <= 2; dx++ {
					nx := cx + dx
					if nx < 0 || nx >= gw {
						continue
					}
					ni := ny*gw + nx
					if active[ni] && !vis[ni] {
						vis[ni] = true
						queue = append(queue, ni)
					}
				}
			}
		}
		x0 := max(0, (minGX-2)*cell)
		y0 := max(0, minGY*cell)
		x1 := min(w, (maxGX+3)*cell)
		y1 := min(h, (maxGY+1)*cell)
		if x1-x0 >= 40 && y1-y0 >= 8 {
			rois = append(rois, barcodeROI{x0: x0, y0: y0, x1: x1, y1: y1})
		}
	}
	return rois
}

// extractScanlineRuns converts a horizontal grayscale scanline slice into
// sub-pixel-accurate alternating black/white runs.
func extractScanlineRuns(row []uint8, x0, x1 int) []barcodeRun {
	n := x1 - x0
	if n < 20 {
		return nil
	}
	// Compute per-pixel adaptive threshold using 1D sliding min/max envelope
	// (window ~ 96px) so local illumination shading never breaks bar polarity.
	win := 48
	if n < 120 {
		win = n / 2
	}
	if win < 12 {
		win = 12
	}
	// Compute global min/max first for quick empty-line rejection.
	gMin, gMax := uint8(255), uint8(0)
	for x := x0; x < x1; x++ {
		v := row[x]
		if v < gMin {
			gMin = v
		}
		if v > gMax {
			gMax = v
		}
	}
	if int(gMax)-int(gMin) < 35 {
		return nil
	}
	globalT := float64(int(gMin)+int(gMax)) * 0.5

	// Coarse block min/max every 16px, linearly interpolated for O(n) speed.
	const blk = 16
	nb := (n + blk - 1) / blk
	bMin := make([]uint8, nb)
	bMax := make([]uint8, nb)
	for bi := 0; bi < nb; bi++ {
		s := x0 + bi*blk
		e := min(x1, s+blk)
		mn, mx := uint8(255), uint8(0)
		for x := s; x < e; x++ {
			v := row[x]
			if v < mn {
				mn = v
			}
			if v > mx {
				mx = v
			}
		}
		bMin[bi] = mn
		bMax[bi] = mx
	}
	// Precompute per-block threshold once per 16px block instead of per pixel.
	halfBlkWin := max(2, win/blk)
	bThresh := make([]float64, nb)
	for bi := 0; bi < nb; bi++ {
		lo := max(0, bi-halfBlkWin)
		hi := min(nb-1, bi+halfBlkWin)
		mn, mx := uint8(255), uint8(0)
		for k := lo; k <= hi; k++ {
			if bMin[k] < mn {
				mn = bMin[k]
			}
			if bMax[k] > mx {
				mx = bMax[k]
			}
		}
		if int(mx)-int(mn) < 35 {
			bThresh[bi] = globalT
		} else {
			bThresh[bi] = float64(int(mn)+int(mx)) * 0.5
		}
	}

	runs := make([]barcodeRun, 0, 128)
	t0 := bThresh[0]
	curBlack := float64(row[x0]) < t0
	curStart := float64(x0)

	for i := 1; i < n; i++ {
		t := bThresh[i>>4]
		v := float64(row[x0+i])
		blkNow := v < t
		if blkNow != curBlack {
			prevV := float64(row[x0+i-1])
			// Sub-pixel linear interpolation of threshold crossing.
			frac := 0.5
			if dv := v - prevV; math.Abs(dv) > 1e-6 {
				frac = (t - prevV) / dv
				if frac < 0 {
					frac = 0
				} else if frac > 1 {
					frac = 1
				}
			}
			edge := float64(x0+i-1) + frac
			if edge > curStart {
				runs = append(runs, barcodeRun{
					black: curBlack,
					start: curStart,
					width: edge - curStart,
				})
			}
			curStart = edge
			curBlack = blkNow
		}
	}
	end := float64(x1)
	if end > curStart {
		runs = append(runs, barcodeRun{
			black: curBlack,
			start: curStart,
			width: end - curStart,
		})
	}
	return runs
}

func reverseRuns(runs []barcodeRun) []barcodeRun {
	n := len(runs)
	rev := make([]barcodeRun, n)
	for i := 0; i < n; i++ {
		rev[i] = runs[n-1-i]
	}
	return rev
}

type decoded1DHit struct {
	format string
	value  string
	x0, x1 float64
	y      int
	score  float64
}

func detect1DBarcodes(ctx context.Context, gray []uint8, w, h int, scaleX, scaleY float64) []ConvertedBarcode {
	rois := find1DBarcodeROIs(gray, w, h)

	// Build candidate scanlines: multiple rows inside every detected high-
	// gradient ROI plus a coarse full-width safety sweep so slender barcodes
	// are never missed.
	type scanJob struct {
		y, x0, x1 int
		roi       *barcodeROI
	}
	var jobs []scanJob
	for ri := range rois {
		r := &rois[ri]
		rh := r.y1 - r.y0
		// Sample 7 horizontal lines across the ROI interior.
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
		// Shortest supported 1D barcode (Code 128 with 1 char) has 25 runs.
		if len(runs) < 25 {
			continue
		}
		tryScan := func(r []barcodeRun, reversed bool) {
			if hits := decodeCode128Runs(r, job.y, reversed); len(hits) > 0 {
				for _, hit := range hits {
					recordHit(hit, job.roi)
				}
			}
			if hits := decodeEAN13Runs(r, job.y, reversed); len(hits) > 0 {
				for _, hit := range hits {
					recordHit(hit, job.roi)
				}
			}
			if hits := decodeCode39Runs(r, job.y, reversed); len(hits) > 0 {
				for _, hit := range hits {
					recordHit(hit, job.roi)
				}
			}
		}
		tryScan(runs, false)
		tryScan(reverseRuns(runs), true)
	}

	if len(aggs) == 0 {
		return nil
	}

	// Refine vertical bounds of each confirmed barcode by probing up/down from
	// its center while the barcode's horizontal bar density persists.
	out := make([]ConvertedBarcode, 0, len(aggs))
	for _, a := range aggs {
		// Code 128 and EAN-13 have strong checksums; require >=2 hits for
		// Code 39 (or >=1 when ROI-confirmed and >=2 chars) to prevent false
		// positives on random vertical strokes.
		if a.format == "CODE-39" && a.hits < 2 && len(a.value) < 3 {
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
		// Expand vertical extent cleanly using edge consistency along [minX, maxX].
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

func refine1DVerticalBounds(gray []uint8, w, h, x0, x1, y0, y1 int) (int, int) {
	midY := (y0 + y1) / 2
	if midY < 0 {
		midY = 0
	} else if midY >= h {
		midY = h - 1
	}
	rowTrans := func(y int) int {
		r := gray[y*w:]
		mn, mx := uint8(255), uint8(0)
		for x := x0; x < x1; x++ {
			if r[x] < mn {
				mn = r[x]
			}
			if r[x] > mx {
				mx = r[x]
			}
		}
		if int(mx)-int(mn) < 35 {
			return 0
		}
		th := uint8((int(mn) + int(mx)) / 2)
		prev := r[x0] < th
		cnt := 0
		for x := x0 + 1; x < x1; x++ {
			cur := r[x] < th
			if cur != prev {
				cnt++
				prev = cur
			}
		}
		return cnt
	}
	baseT := rowTrans(midY)
	if baseT < 10 {
		return y0, y1
	}
	minT := (baseT * 60) / 100
	top := y0
	for y := midY - 1; y >= 0; y-- {
		if rowTrans(y) < minT {
			top = y + 1
			break
		}
		if y == 0 {
			top = 0
		}
	}
	bot := y1
	for y := midY + 1; y < h; y++ {
		if rowTrans(y) < minT {
			bot = y
			break
		}
		if y == h-1 {
			bot = h
		}
	}
	if bot <= top {
		return y0, y1
	}
	return top, bot
}

// --- Code 39 (ISO/IEC 16388) ---

type code39Entry struct {
	ch      byte
	pattern uint16 // 9-bit mask: bit 8 = bar0 .. bit 0 = bar4 (1=wide, 0=narrow)
}

var code39Table = [44]code39Entry{
	{'0', 0b000110100}, {'1', 0b100100001}, {'2', 0b001100001}, {'3', 0b101100000},
	{'4', 0b000110001}, {'5', 0b100110000}, {'6', 0b001110000}, {'7', 0b000100101},
	{'8', 0b100100100}, {'9', 0b001100100},
	{'A', 0b100001001}, {'B', 0b001001001}, {'C', 0b101001000}, {'D', 0b000011001},
	{'E', 0b100011000}, {'F', 0b001011000}, {'G', 0b000001101}, {'H', 0b100001100},
	{'I', 0b001001100}, {'J', 0b000011100},
	{'K', 0b100000011}, {'L', 0b001000011}, {'M', 0b101000010}, {'N', 0b000010011},
	{'O', 0b100010010}, {'P', 0b001010010}, {'Q', 0b000000111}, {'R', 0b100000110},
	{'S', 0b001000110}, {'T', 0b000010110},
	{'U', 0b110000001}, {'V', 0b011000001}, {'W', 0b111000000}, {'X', 0b010010001},
	{'Y', 0b110010000}, {'Z', 0b011010000}, {'-', 0b010000101}, {'.', 0b110000100},
	{' ', 0b011000100}, {'*', 0b010010100},
	{'$', 0b010101000}, {'/', 0b010100010}, {'+', 0b010001010}, {'%', 0b000101010},
}

var code39Lookup = func() map[uint16]byte {
	m := make(map[uint16]byte, len(code39Table))
	for _, e := range code39Table {
		m[e.pattern] = e.ch
	}
	return m
}()

func decodeCode39Char(runs []barcodeRun) (ch byte, narrowAvg, wideAvg float64, ok bool) {
	if len(runs) < 9 || !runs[0].black {
		return 0, 0, 0, false
	}
	var idx [9]int
	for i := 0; i < 9; i++ {
		idx[i] = i
	}
	// Sort indices by descending width (insertion sort over 9 items).
	for i := 1; i < 9; i++ {
		cur := idx[i]
		j := i - 1
		for j >= 0 && runs[idx[j]].width < runs[cur].width {
			idx[j+1] = idx[j]
			j--
		}
		idx[j+1] = cur
	}
	minWide := runs[idx[2]].width
	maxWide := runs[idx[0]].width
	maxNarrow := runs[idx[3]].width
	minNarrow := runs[idx[8]].width
	if minNarrow <= 0.3 || minWide < maxNarrow*1.45 {
		return 0, 0, 0, false
	}
	if maxWide > minWide*2.2 || maxNarrow > minNarrow*2.3 {
		return 0, 0, 0, false
	}
	var pat uint16
	for k := 0; k < 3; k++ {
		pat |= 1 << uint(8-idx[k])
	}
	c, found := code39Lookup[pat]
	if !found {
		return 0, 0, 0, false
	}
	wideAvg = (runs[idx[0]].width + runs[idx[1]].width + runs[idx[2]].width) / 3.0
	narrowSum := 0.0
	for k := 3; k < 9; k++ {
		narrowSum += runs[idx[k]].width
	}
	narrowAvg = narrowSum / 6.0
	return c, narrowAvg, wideAvg, true
}

func decodeCode39Runs(runs []barcodeRun, y int, reversed bool) []decoded1DHit {
	var hits []decoded1DHit
	n := len(runs)
	for i := 0; i+28 < n; i++ {
		if !runs[i].black {
			continue
		}
		// Start '*' (0b010010100) has wide elements at offsets 1, 4, 6 and
		// narrow bar at offset 0; reject non-candidates before sorting 9 runs.
		minWideReq := runs[i].width * 1.45
		if runs[i+1].width < minWideReq || runs[i+4].width < minWideReq || runs[i+6].width < minWideReq {
			continue
		}
		ch, nAvg, wAvg, ok := decodeCode39Char(runs[i : i+9])
		if !ok || ch != '*' {
			continue
		}
		// Require white quiet zone before start '*' (at least 2.5 narrow bars).
		if i > 0 && (runs[i-1].black || runs[i-1].width < nAvg*2.2) {
			continue
		}
		var buf strings.Builder
		pos := i + 9
		valid := false
		endRun := pos
		for pos+9 <= n {
			// Inter-character gap must be white and narrow-ish.
			gap := runs[pos]
			if gap.black || gap.width > wAvg*1.75 || gap.width < nAvg*0.3 {
				break
			}
			pos++
			if pos+9 > n {
				break
			}
			c, cn, cw, cok := decodeCode39Char(runs[pos : pos+9])
			if !cok {
				break
			}
			// Consistent module scale with start character.
			if cn < nAvg*0.45 || cn > nAvg*2.2 || cw < wAvg*0.45 || cw > wAvg*2.2 {
				break
			}
			nAvg = (nAvg*3 + cn) / 4
			wAvg = (wAvg*3 + cw) / 4
			if c == '*' {
				endRun = pos + 9
				// Require trailing quiet zone after stop '*'.
				if endRun >= n || (!runs[endRun].black && runs[endRun].width >= nAvg*2.2) {
					valid = buf.Len() >= 1
				}
				break
			}
			buf.WriteByte(c)
			pos += 9
		}
		if valid {
			x0, x1 := runsSpanX(runs[i], runs[endRun-1], reversed)
			hits = append(hits, decoded1DHit{
				format: "CODE-39",
				value:  buf.String(),
				x0:     x0,
				x1:     x1,
				y:      y,
				score:  0.88,
			})
			i = endRun - 1
		}
	}
	return hits
}

func runsSpanX(first, last barcodeRun, reversed bool) (float64, float64) {
	if !reversed {
		return first.start, last.start + last.width
	}
	return last.start, first.start + first.width
}

// --- Code 128 (ISO/IEC 15417) ---

var code128Patterns = [106][6]uint8{
	{2, 1, 2, 2, 2, 2}, {2, 2, 2, 1, 2, 2}, {2, 2, 2, 2, 2, 1}, {1, 2, 1, 2, 2, 3},
	{1, 2, 1, 3, 2, 2}, {1, 3, 1, 2, 2, 2}, {1, 2, 2, 2, 1, 3}, {1, 2, 2, 3, 1, 2},
	{1, 3, 2, 2, 1, 2}, {2, 2, 1, 2, 1, 3}, {2, 2, 1, 3, 1, 2}, {2, 3, 1, 2, 1, 2},
	{1, 1, 2, 2, 3, 2}, {1, 2, 2, 1, 3, 2}, {1, 2, 2, 2, 3, 1}, {1, 1, 3, 2, 2, 2},
	{1, 2, 3, 1, 2, 2}, {1, 2, 3, 2, 2, 1}, {2, 2, 3, 2, 1, 1}, {2, 2, 1, 1, 3, 2},
	{2, 2, 1, 2, 3, 1}, {2, 1, 3, 2, 1, 2}, {2, 2, 3, 1, 1, 2}, {3, 1, 2, 1, 3, 1},
	{3, 1, 1, 2, 2, 2}, {3, 2, 1, 1, 2, 2}, {3, 2, 1, 2, 2, 1}, {3, 1, 2, 2, 1, 2},
	{3, 2, 2, 1, 1, 2}, {3, 2, 2, 2, 1, 1}, {2, 1, 2, 1, 2, 3}, {2, 1, 2, 3, 2, 1},
	{2, 3, 2, 1, 2, 1}, {1, 1, 1, 3, 2, 3}, {1, 3, 1, 1, 2, 3}, {1, 3, 1, 3, 2, 1},
	{1, 1, 2, 3, 1, 3}, {1, 3, 2, 1, 1, 3}, {1, 3, 2, 3, 1, 1}, {2, 1, 1, 3, 1, 3},
	{2, 3, 1, 1, 1, 3}, {2, 3, 1, 3, 1, 1}, {1, 1, 2, 1, 3, 3}, {1, 1, 2, 3, 3, 1},
	{1, 3, 2, 1, 3, 1}, {1, 1, 3, 1, 2, 3}, {1, 1, 3, 3, 2, 1}, {1, 3, 3, 1, 2, 1},
	{3, 1, 3, 1, 2, 1}, {2, 1, 1, 3, 3, 1}, {2, 3, 1, 1, 3, 1}, {2, 1, 3, 1, 1, 3},
	{2, 1, 3, 3, 1, 1}, {2, 1, 3, 1, 3, 1}, {3, 1, 1, 1, 2, 3}, {3, 1, 1, 3, 2, 1},
	{3, 3, 1, 1, 2, 1}, {3, 1, 2, 1, 1, 3}, {3, 1, 2, 3, 1, 1}, {3, 3, 2, 1, 1, 1},
	{3, 1, 4, 1, 1, 1}, {2, 2, 1, 4, 1, 1}, {4, 3, 1, 1, 1, 1}, {1, 1, 1, 2, 2, 4},
	{1, 1, 1, 4, 2, 2}, {1, 2, 1, 1, 2, 4}, {1, 2, 1, 4, 2, 1}, {1, 4, 1, 1, 2, 2},
	{1, 4, 1, 2, 2, 1}, {1, 1, 2, 2, 1, 4}, {1, 1, 2, 4, 1, 2}, {1, 2, 2, 1, 1, 4},
	{1, 2, 2, 4, 1, 1}, {1, 4, 2, 1, 1, 2}, {1, 4, 2, 2, 1, 1}, {2, 4, 1, 2, 1, 1},
	{2, 2, 1, 1, 1, 4}, {4, 1, 3, 1, 1, 1}, {2, 4, 1, 1, 1, 2}, {1, 3, 4, 1, 1, 1},
	{1, 1, 1, 2, 4, 2}, {1, 2, 1, 1, 4, 2}, {1, 2, 1, 2, 4, 1}, {1, 1, 4, 2, 1, 2},
	{1, 2, 4, 1, 1, 2}, {1, 2, 4, 2, 1, 1}, {4, 1, 1, 2, 1, 2}, {4, 2, 1, 1, 1, 2},
	{4, 2, 1, 2, 1, 1}, {2, 1, 2, 1, 4, 1}, {2, 1, 4, 1, 2, 1}, {4, 1, 2, 1, 2, 1},
	{1, 1, 1, 1, 4, 3}, {1, 1, 1, 3, 4, 1}, {1, 3, 1, 1, 4, 1}, {1, 1, 4, 1, 1, 3},
	{1, 1, 4, 3, 1, 1}, {4, 1, 1, 1, 1, 3}, {4, 1, 1, 3, 1, 1}, {1, 1, 3, 1, 4, 1},
	{1, 1, 4, 1, 3, 1}, {3, 1, 1, 1, 4, 1}, {4, 1, 1, 1, 3, 1},
	{2, 1, 1, 4, 1, 2}, // 103: Start A
	{2, 1, 1, 2, 1, 4}, // 104: Start B
	{2, 1, 1, 2, 3, 2}, // 105: Start C
}

var code128StopPattern = [7]uint8{2, 3, 3, 1, 1, 1, 2}

func matchCode128Symbol(runs []barcodeRun) (sym int, modW float64, ok bool) {
	if len(runs) < 6 || !runs[0].black {
		return -1, 0, false
	}
	total := 0.0
	for i := 0; i < 6; i++ {
		total += runs[i].width
	}
	if total < 5.0 {
		return -1, 0, false
	}
	m := total / 11.0
	var norm [6]float64
	for i := 0; i < 6; i++ {
		norm[i] = runs[i].width / m
	}
	// Edge-to-similar-edge normalized measurements (immune to ink spread).
	t1 := norm[0] + norm[1]
	t2 := norm[1] + norm[2]
	t3 := norm[2] + norm[3]
	t4 := norm[3] + norm[4]

	bestIdx := -1
	bestCost := 1e9
	for idx, pat := range code128Patterns {
		p0, p1, p2, p3, p4, p5 := float64(pat[0]), float64(pat[1]), float64(pat[2]), float64(pat[3]), float64(pat[4]), float64(pat[5])
		// Check edge-to-similar-edge error + element L1 error.
		eT := math.Abs(t1-(p0+p1)) + math.Abs(t2-(p1+p2)) + math.Abs(t3-(p2+p3)) + math.Abs(t4-(p3+p4))
		if eT > 1.8 {
			continue
		}
		e0 := math.Abs(norm[0] - p0)
		e1 := math.Abs(norm[1] - p1)
		e2 := math.Abs(norm[2] - p2)
		e3 := math.Abs(norm[3] - p3)
		e4 := math.Abs(norm[4] - p4)
		e5 := math.Abs(norm[5] - p5)
		maxE := math.Max(math.Max(math.Max(e0, e1), math.Max(e2, e3)), math.Max(e4, e5))
		if maxE > 0.72 {
			continue
		}
		cost := eT*0.6 + (e0 + e1 + e2 + e3 + e4 + e5)
		if cost < bestCost {
			bestCost = cost
			bestIdx = idx
		}
	}
	if bestIdx < 0 || bestCost > 2.1 {
		return -1, 0, false
	}
	return bestIdx, m, true
}

func matchCode128Stop(runs []barcodeRun, refMod float64) bool {
	if len(runs) < 7 || !runs[0].black {
		return false
	}
	total := 0.0
	for i := 0; i < 7; i++ {
		total += runs[i].width
	}
	m := total / 13.0
	if m < refMod*0.65 || m > refMod*1.55 {
		return false
	}
	errSum := 0.0
	for i := 0; i < 7; i++ {
		e := math.Abs(runs[i].width/m - float64(code128StopPattern[i]))
		if e > 0.75 {
			return false
		}
		errSum += e
	}
	return errSum <= 2.4
}

func decodeCode128Symbols(codes []int) (string, bool) {
	if len(codes) < 3 {
		return "", false
	}
	start := codes[0]
	var set byte
	switch start {
	case 103:
		set = 'A'
	case 104:
		set = 'B'
	case 105:
		set = 'C'
	default:
		return "", false
	}
	// Verify Mod-103 checksum.
	checkSum := start
	dataCodes := codes[1 : len(codes)-1]
	expectedCheck := codes[len(codes)-1]
	for idx, c := range dataCodes {
		checkSum += (idx + 1) * c
	}
	if checkSum%103 != expectedCheck {
		return "", false
	}

	var buf strings.Builder
	shift := false
	// FNC4 (ISO/IEC 15417 4.3.4.2): a single FNC4 adds 128 to the next data
	// character; two consecutive FNC4s latch (or unlatch) extended mode.
	upperShift, upperMode := false, false
	writeExt := func(b byte) {
		if upperShift != upperMode {
			b += 128
		}
		upperShift = false
		buf.WriteByte(b)
	}
	fnc4 := func() {
		switch {
		case upperShift && !upperMode:
			upperMode, upperShift = true, false
		case upperShift && upperMode:
			upperMode, upperShift = false, false
		default:
			upperShift = true
		}
	}
	for _, c := range dataCodes {
		curSet := set
		if shift {
			if curSet == 'A' {
				curSet = 'B'
			} else if curSet == 'B' {
				curSet = 'A'
			}
			shift = false
		}
		switch curSet {
		case 'A':
			switch {
			case c <= 63:
				writeExt(byte(c + 32))
			case c <= 95:
				writeExt(byte(c - 64))
			case c == 98:
				shift = true
			case c == 99:
				set = 'C'
			case c == 100:
				set = 'B'
			case c == 101:
				fnc4()
			case c == 96 || c == 97 || c == 102:
				// FNC1..FNC3
			default:
				return "", false
			}
		case 'B':
			switch {
			case c <= 94:
				writeExt(byte(c + 32))
			case c == 95:
				writeExt(127)
			case c == 98:
				shift = true
			case c == 99:
				set = 'C'
			case c == 101:
				set = 'A'
			case c == 100:
				fnc4()
			case c == 96 || c == 97 || c == 102:
				// FNC1..FNC3
			default:
				return "", false
			}
		case 'C':
			switch {
			case c <= 99:
				buf.WriteByte(byte('0' + c/10))
				buf.WriteByte(byte('0' + c%10))
			case c == 100:
				set = 'B'
			case c == 101:
				set = 'A'
			case c == 102:
				// FNC1
			default:
				return "", false
			}
		}
	}
	if buf.Len() == 0 {
		return "", false
	}
	return buf.String(), true
}

func decodeCode128Runs(runs []barcodeRun, y int, reversed bool) []decoded1DHit {
	var hits []decoded1DHit
	n := len(runs)
	// Minimum Code 128 has Start(6) + 1 data(6) + Check(6) + Stop(7) = 25 runs.
	for i := 0; i+25 <= n; i++ {
		if !runs[i].black {
			continue
		}
		// Fast pre-filter: all Start A/B/C symbols (103..105) begin with widths
		// (2, 1, 1, ...) and require a >=3.5-module white leading quiet zone.
		total := runs[i].width + runs[i+1].width + runs[i+2].width +
			runs[i+3].width + runs[i+4].width + runs[i+5].width
		if total < 5.0 {
			continue
		}
		estMod := total / 11.0
		if i > 0 && (runs[i-1].black || runs[i-1].width < estMod*3.5) {
			continue
		}
		if math.Abs(runs[i].width/estMod-2.0) > 0.72 ||
			math.Abs(runs[i+1].width/estMod-1.0) > 0.72 ||
			math.Abs(runs[i+2].width/estMod-1.0) > 0.72 {
			continue
		}
		startSym, modW, ok := matchCode128Symbol(runs[i : i+6])
		if !ok || startSym < 103 || startSym > 105 {
			continue
		}
		codes := []int{startSym}
		pos := i + 6
		refMod := modW
		for pos+7 <= n {
			if len(codes) >= 3 && matchCode128Stop(runs[pos:pos+7], refMod) {
				endRun := pos + 7
				// Check trailing quiet zone (at least 4 modules white).
				if endRun >= n || (!runs[endRun].black && runs[endRun].width >= refMod*3.5) {
					if val, decOK := decodeCode128Symbols(codes); decOK {
						x0, x1 := runsSpanX(runs[i], runs[endRun-1], reversed)
						hits = append(hits, decoded1DHit{
							format: "CODE-128",
							value:  val,
							x0:     x0,
							x1:     x1,
							y:      y,
							score:  0.96,
						})
						i = endRun - 1
						break
					}
				}
			}
			if pos+6 > n {
				break
			}
			sym, m, sok := matchCode128Symbol(runs[pos : pos+6])
			if !sok || sym >= 103 || m < refMod*0.65 || m > refMod*1.55 {
				break
			}
			refMod = (refMod*3 + m) / 4
			codes = append(codes, sym)
			pos += 6
			if len(codes) > 128 {
				break
			}
		}
	}
	return hits
}

// --- EAN-13 / UPC-A (ISO/IEC 15420) ---

var eanLPatterns = [10][4]uint8{
	{3, 2, 1, 1}, {2, 2, 2, 1}, {2, 1, 2, 2}, {1, 4, 1, 1}, {1, 1, 3, 2},
	{1, 2, 3, 1}, {1, 1, 1, 4}, {1, 3, 1, 2}, {1, 2, 1, 3}, {3, 1, 1, 2},
}

var eanGPatterns = [10][4]uint8{
	{1, 1, 2, 3}, {1, 2, 2, 2}, {2, 2, 1, 2}, {1, 1, 4, 1}, {2, 3, 1, 1},
	{1, 3, 2, 1}, {4, 1, 1, 1}, {2, 1, 3, 1}, {3, 1, 2, 1}, {2, 1, 1, 3},
}

// First-digit parity lookup (bit 5 = digit 1 .. bit 0 = digit 6; 0=L, 1=G).
var eanFirstDigitByParity = map[uint8]int{
	0b000000: 0, 0b001011: 1, 0b001101: 2, 0b001110: 3, 0b010011: 4,
	0b011001: 5, 0b011100: 6, 0b010101: 7, 0b010110: 8, 0b011010: 9,
}

func matchEANDigit(runs []barcodeRun, allowG bool, refMod float64) (digit int, isG bool, ok bool) {
	total := runs[0].width + runs[1].width + runs[2].width + runs[3].width
	m := total / 7.0
	if m < refMod*0.65 || m > refMod*1.55 {
		return -1, false, false
	}
	var n [4]float64
	for i := 0; i < 4; i++ {
		n[i] = runs[i].width / m
	}
	t1 := n[0] + n[1]
	t2 := n[1] + n[2]

	bestDigit := -1
	bestG := false
	bestCost := 1e9

	check := func(pats [10][4]uint8, gFlag bool) {
		for d, p := range pats {
			p0, p1, p2, p3 := float64(p[0]), float64(p[1]), float64(p[2]), float64(p[3])
			eT := math.Abs(t1-(p0+p1)) + math.Abs(t2-(p1+p2))
			if eT > 1.2 {
				continue
			}
			e0, e1, e2, e3 := math.Abs(n[0]-p0), math.Abs(n[1]-p1), math.Abs(n[2]-p2), math.Abs(n[3]-p3)
			if math.Max(math.Max(e0, e1), math.Max(e2, e3)) > 0.72 {
				continue
			}
			cost := eT*0.6 + e0 + e1 + e2 + e3
			if cost < bestCost {
				bestCost = cost
				bestDigit = d
				bestG = gFlag
			}
		}
	}
	check(eanLPatterns, false)
	if allowG {
		check(eanGPatterns, true)
	}
	if bestDigit < 0 || bestCost > 1.65 {
		return -1, false, false
	}
	return bestDigit, bestG, true
}

func decodeEAN13Runs(runs []barcodeRun, y int, reversed bool) []decoded1DHit {
	var hits []decoded1DHit
	n := len(runs)
	// EAN-13 has exactly 59 runs: 3 (L guard) + 24 (6 digits) + 5 (C guard) + 24 (6 digits) + 3 (R guard).
	for i := 0; i+59 <= n; i++ {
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
		// Quiet zone before left guard (at least 4 modules white).
		if i > 0 && (runs[i-1].black || runs[i-1].width < m*4.0) {
			continue
		}

		// Estimate overall module width across full 95-module symbol for stability.
		totalW := 0.0
		for k := 0; k < 59; k++ {
			totalW += runs[i+k].width
		}
		symMod := totalW / 95.0
		if symMod < m*0.65 || symMod > m*1.55 {
			continue
		}

		// Center guard at offset 27..31: 1 1 1 1 1 (S B S B S).
		cgOK := true
		for k := 27; k < 32; k++ {
			if math.Abs(runs[i+k].width/symMod-1) > 0.70 {
				cgOK = false
				break
			}
		}
		if !cgOK {
			continue
		}

		// Right guard at offset 56..58: 1 1 1 (B S B).
		rgOK := true
		for k := 56; k < 59; k++ {
			if math.Abs(runs[i+k].width/symMod-1) > 0.70 {
				rgOK = false
				break
			}
		}
		if !rgOK {
			continue
		}
		// Quiet zone after right guard.
		if i+59 < n && (runs[i+59].black || runs[i+59].width < symMod*4.0) {
			continue
		}

		// Decode 6 left digits (L or G) and capture parity mask.
		var digits [13]int
		var parity uint8
		ok := true
		for d := 0; d < 6; d++ {
			off := i + 3 + d*4
			dig, isG, dok := matchEANDigit(runs[off:off+4], true, symMod)
			if !dok {
				ok = false
				break
			}
			digits[d+1] = dig
			parity <<= 1
			if isG {
				parity |= 1
			}
		}
		if !ok {
			continue
		}
		first, found := eanFirstDigitByParity[parity]
		if !found {
			continue
		}
		digits[0] = first

		// Decode 6 right digits (R = same run widths as L).
		for d := 0; d < 6; d++ {
			off := i + 32 + d*4
			dig, _, dok := matchEANDigit(runs[off:off+4], false, symMod)
			if !dok {
				ok = false
				break
			}
			digits[7+d] = dig
		}
		if !ok {
			continue
		}

		// Verify EAN-13 Mod-10 checksum.
		sum := 0
		for d := 0; d < 13; d++ {
			if d%2 == 0 {
				sum += digits[d]
			} else {
				sum += digits[d] * 3
			}
		}
		if sum%10 != 0 {
			continue
		}

		var b strings.Builder
		format := "EAN-13"
		startIdx := 0
		if digits[0] == 0 {
			format = "UPC-A"
			startIdx = 1
		}
		for d := startIdx; d < 13; d++ {
			b.WriteByte(byte('0' + digits[d]))
		}
		x0, x1 := runsSpanX(runs[i], runs[i+58], reversed)
		hits = append(hits, decoded1DHit{
			format: format,
			value:  b.String(),
			x0:     x0,
			x1:     x1,
			y:      y,
			score:  0.97,
		})
		i += 58
	}
	return hits
}

// ============================================================================
// Pure-Go 2D QR Code Detector & Decoder (Versions 1..6 + Reed-Solomon GF(256))
// ============================================================================

type qrFinder struct {
	x, y  float64
	mod   float64
	count int
}

// detectQRCodes detects 3 finder patterns (1:1:3:1:1 horizontal+vertical),
// samples the module grid (Versions 1..6, 21x21..41x41), reads format info,
// unmasks modules, applies Reed-Solomon GF(256) check/correction, and decodes
// Numeric / Alphanumeric / Byte payloads.
//
// On large pages (w >= 900 && h >= 900), a fast 2x downsampled coarse-to-fine
// pre-screen finds candidate finder patterns in ~1/4 the pixels and exits
// immediately when fewer than 3 finder candidates exist.
func detectQRCodes(ctx context.Context, gray []uint8, w, h int, scaleX, scaleY float64) []ConvertedBarcode {
	if w < 21 || h < 21 {
		return nil
	}
	if w >= 900 && h >= 900 {
		return detectQRCodesCoarseToFine(ctx, gray, w, h, scaleX, scaleY)
	}
	bin := binarizeForQR(gray, w, h)
	if bin == nil {
		return nil
	}
	finders := findQRFinders(bin, w, h)
	if len(finders) < 3 {
		return nil
	}
	return decodeQRFromFinders(ctx, gray, w, h, finders, scaleX, scaleY)
}

func detectQRCodesCoarseToFine(ctx context.Context, gray []uint8, w, h int, scaleX, scaleY float64) []ConvertedBarcode {
	cw, ch := w/2, h/2
	coarseBin := binarizeForQRCoarse2x(gray, w, h, cw, ch)
	if coarseBin == nil || ctx.Err() != nil {
		return nil
	}
	coarseFinders := findQRFinders(coarseBin, cw, ch)
	if len(coarseFinders) < 3 {
		return nil
	}

	// Scale coarse finder candidates back to full resolution (coarse pixel k
	// samples full-res pixel 2*k, so edge-coord f.x maps to 2*f.x - 0.5) and
	// refine each finder center/module size locally on full-res gray.
	refined := make([]qrFinder, 0, len(coarseFinders))
	verified := 0
	for _, f := range coarseFinders {
		scaled := qrFinder{
			x:     f.x*2.0 - 0.5,
			y:     f.y*2.0 - 0.5,
			mod:   f.mod * 2.0,
			count: f.count,
		}
		if rf, ok := refineQRFinderFullRes(gray, w, h, scaled); ok {
			refined = append(refined, rf)
			verified++
		} else {
			refined = append(refined, scaled)
		}
	}
	if out := decodeQRFromFinders(ctx, gray, w, h, refined, scaleX, scaleY); len(out) > 0 {
		return out
	}
	// If at least 3 candidates passed full-res local finder verification yet
	// didn't decode (e.g. tight cluster of finders), fall back to full-res scan.
	if verified < 3 || ctx.Err() != nil {
		return nil
	}
	bin := binarizeForQR(gray, w, h)
	if bin == nil {
		return nil
	}
	finders := findQRFinders(bin, w, h)
	if len(finders) < 3 {
		return nil
	}
	return decodeQRFromFinders(ctx, gray, w, h, finders, scaleX, scaleY)
}

// binarizeForQRCoarse2x fuses 2x stride-2 subsampling with local-block Otsu
// binarization so large pages avoid allocating an intermediate grayscale plane.
func binarizeForQRCoarse2x(gray []uint8, w, h, cw, ch int) []uint8 {
	const bs = 32
	bw := (cw + bs - 1) >> 5
	bh := (ch + bs - 1) >> 5
	bMin := make([]uint8, bw*bh)
	bMax := make([]uint8, bw*bh)
	for i := range bMin {
		bMin[i] = 255
	}
	var hist [256]int
	gMin, gMax := uint8(255), uint8(0)

	for dy := 0; dy < ch; dy++ {
		by := dy >> 5
		bRow := by * bw
		srcRow := gray[(dy*2)*w : (dy*2)*w+w]
		for bx := 0; bx < bw; bx++ {
			x0 := bx << 5
			x1 := x0 + bs
			if x1 > cw {
				x1 = cw
			}
			mn := bMin[bRow+bx]
			mx := bMax[bRow+bx]
			for dx := x0; dx < x1; dx++ {
				v := srcRow[dx*2]
				hist[v]++
				if v < mn {
					mn = v
				}
				if v > mx {
					mx = v
				}
			}
			bMin[bRow+bx] = mn
			bMax[bRow+bx] = mx
			if mn < gMin {
				gMin = mn
			}
			if mx > gMax {
				gMax = mx
			}
		}
	}
	if int(gMax)-int(gMin) < 30 {
		return nil
	}

	total := cw * ch
	sumAll := 0.0
	for i := 0; i < 256; i++ {
		sumAll += float64(i * hist[i])
	}
	sumB, wB := 0.0, 0
	maxVar := -1.0
	otsuT := uint8(128)
	for t := 0; t < 256; t++ {
		wB += hist[t]
		if wB == 0 {
			continue
		}
		wF := total - wB
		if wF == 0 {
			break
		}
		sumB += float64(t * hist[t])
		mB := sumB / float64(wB)
		mF := (sumAll - sumB) / float64(wF)
		between := float64(wB) * float64(wF) * (mB - mF) * (mB - mF)
		if between > maxVar {
			maxVar = between
			otsuT = uint8(t)
		}
	}

	bThresh := make([]uint8, bw*bh)
	for by := 0; by < bh; by++ {
		for bx := 0; bx < bw; bx++ {
			mn, mx := uint8(255), uint8(0)
			for oy := -1; oy <= 1; oy++ {
				ny := by + oy
				if ny < 0 || ny >= bh {
					continue
				}
				for ox := -1; ox <= 1; ox++ {
					nx := bx + ox
					if nx < 0 || nx >= bw {
						continue
					}
					if bMin[ny*bw+nx] < mn {
						mn = bMin[ny*bw+nx]
					}
					if bMax[ny*bw+nx] > mx {
						mx = bMax[ny*bw+nx]
					}
				}
			}
			if int(mx)-int(mn) >= 35 {
				bThresh[by*bw+bx] = uint8((int(mn) + int(mx)) / 2)
			} else {
				bThresh[by*bw+bx] = otsuT
			}
		}
	}

	bin := make([]uint8, cw*ch)
	for dy := 0; dy < ch; dy++ {
		srcRow := gray[(dy*2)*w : (dy*2)*w+w]
		bRow := bin[dy*cw : dy*cw+cw]
		tRow := bThresh[(dy>>5)*bw:]
		for bx := 0; bx < bw; bx++ {
			th := tRow[bx]
			x0 := bx << 5
			x1 := x0 + bs
			if x1 > cw {
				x1 = cw
			}
			for dx := x0; dx < x1; dx++ {
				if srcRow[dx*2] < th {
					bRow[dx] = 1
				}
			}
		}
	}
	return bin
}

func refineQRFinderFullRes(gray []uint8, w, h int, f qrFinder) (qrFinder, bool) {
	rad := int(math.Ceil(f.mod * 4.5))
	if rad < 10 {
		rad = 10
	}
	cx0 := int(math.Floor(f.x))
	cy0 := int(math.Floor(f.y))
	x0, x1 := max(0, cx0-rad), min(w-1, cx0+rad)
	y0, y1 := max(0, cy0-rad), min(h-1, cy0+rad)
	minLum, maxLum := uint8(255), uint8(0)
	for y := y0; y <= y1; y++ {
		row := gray[y*w:]
		for x := x0; x <= x1; x++ {
			v := row[x]
			if v < minLum {
				minLum = v
			}
			if v > maxLum {
				maxLum = v
			}
		}
	}
	if int(maxLum)-int(minLum) < 30 {
		return f, false
	}
	th := uint8((int(minLum) + int(maxLum)) / 2)

	// Locate a black pixel inside the finder's central 3x3 module block.
	sx, sy := cx0, cy0
	if sx < 0 || sx >= w || sy < 0 || sy >= h {
		return f, false
	}
	if gray[sy*w+sx] >= th {
		found := false
		for dy := -2; dy <= 2 && !found; dy++ {
			ny := cy0 + dy
			if ny < 0 || ny >= h {
				continue
			}
			for dx := -2; dx <= 2; dx++ {
				nx := cx0 + dx
				if nx >= 0 && nx < w && gray[ny*w+nx] < th {
					sx, sy = nx, ny
					found = true
					break
				}
			}
		}
		if !found {
			return f, false
		}
	}

	maxC := max(int(math.Ceil(f.mod*5.5)), 12)
	scanV := func(px, startY int, refMod float64) (float64, float64, bool) {
		if px < 0 || px >= w || startY < 0 || startY >= h || gray[startY*w+px] >= th {
			return 0, 0, false
		}
		var c [5]int
		y := startY
		for y >= 0 && gray[y*w+px] < th {
			c[2]++
			y--
		}
		if y < 0 || c[2] > maxC {
			return 0, 0, false
		}
		for y >= 0 && gray[y*w+px] >= th {
			c[1]++
			y--
		}
		if y < 0 || c[1] > maxC {
			return 0, 0, false
		}
		for y >= 0 && gray[y*w+px] < th {
			c[0]++
			y--
		}
		if c[0] == 0 || c[0] > maxC {
			return 0, 0, false
		}
		y = startY + 1
		for y < h && gray[y*w+px] < th {
			c[2]++
			y++
		}
		if y >= h || c[2] > maxC {
			return 0, 0, false
		}
		for y < h && gray[y*w+px] >= th {
			c[3]++
			y++
		}
		if y >= h || c[3] > maxC {
			return 0, 0, false
		}
		for y < h && gray[y*w+px] < th {
			c[4]++
			y++
		}
		if c[4] == 0 || c[4] > maxC {
			return 0, 0, false
		}
		mv, ok := checkFinderRatio(c)
		if !ok || math.Abs(mv-refMod) > refMod*0.45 {
			return 0, 0, false
		}
		cy := float64(y-c[4]-c[3]) - float64(c[2])/2.0
		return cy, mv, true
	}

	scanH := func(startX, py int, refMod float64) (float64, float64, bool) {
		if startX < 0 || startX >= w || py < 0 || py >= h || gray[py*w+startX] >= th {
			return 0, 0, false
		}
		row := gray[py*w:]
		var c [5]int
		x := startX
		for x >= 0 && row[x] < th {
			c[2]++
			x--
		}
		if x < 0 || c[2] > maxC {
			return 0, 0, false
		}
		for x >= 0 && row[x] >= th {
			c[1]++
			x--
		}
		if x < 0 || c[1] > maxC {
			return 0, 0, false
		}
		for x >= 0 && row[x] < th {
			c[0]++
			x--
		}
		if c[0] == 0 || c[0] > maxC {
			return 0, 0, false
		}
		x = startX + 1
		for x < w && row[x] < th {
			c[2]++
			x++
		}
		if x >= w || c[2] > maxC {
			return 0, 0, false
		}
		for x < w && row[x] >= th {
			c[3]++
			x++
		}
		if x >= w || c[3] > maxC {
			return 0, 0, false
		}
		for x < w && row[x] < th {
			c[4]++
			x++
		}
		if c[4] == 0 || c[4] > maxC {
			return 0, 0, false
		}
		mh, ok := checkFinderRatio(c)
		if !ok || math.Abs(mh-refMod) > refMod*0.45 {
			return 0, 0, false
		}
		cx := float64(x-c[4]-c[3]) - float64(c[2])/2.0
		return cx, mh, true
	}

	cy1, mv1, ok := scanV(sx, sy, f.mod)
	if !ok {
		return f, false
	}
	cx1, mh1, ok := scanH(sx, int(math.Floor(cy1)), mv1)
	if !ok {
		return f, false
	}
	cy2, mv2, ok := scanV(int(math.Floor(cx1)), int(math.Floor(cy1)), mh1)
	if !ok {
		return qrFinder{x: cx1, y: cy1, mod: (mv1 + mh1) * 0.5, count: f.count}, true
	}
	return qrFinder{x: cx1, y: cy2, mod: (mh1 + mv2) * 0.5, count: f.count}, true
}

func decodeQRFromFinders(ctx context.Context, gray []uint8, w, h int, finders []qrFinder, scaleX, scaleY float64) []ConvertedBarcode {
	// Sort candidate finders by confidence (observation count descending) and
	// cap to top 24 to keep triple search O(1) even on noisy pages.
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
				val, dim, decOK := sampleAndDecodeQR(gray, w, h, tl, tr, bl)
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
				goto nextI
			}
		}
	nextI:
	}
	return out
}

func binarizeForQR(gray []uint8, w, h int) []uint8 {
	// Single sequential pass computing global histogram, global contrast range,
	// and 32x32 block min/max (row-major for L1 cache locality).
	const bs = 32
	bw := (w + bs - 1) >> 5
	bh := (h + bs - 1) >> 5
	bMin := make([]uint8, bw*bh)
	bMax := make([]uint8, bw*bh)
	for i := range bMin {
		bMin[i] = 255
	}
	var hist [256]int
	gMin, gMax := uint8(255), uint8(0)

	for y := 0; y < h; y++ {
		by := y >> 5
		bRow := by * bw
		gRow := gray[y*w : y*w+w]
		for bx := 0; bx < bw; bx++ {
			x0 := bx << 5
			x1 := x0 + bs
			if x1 > w {
				x1 = w
			}
			mn := bMin[bRow+bx]
			mx := bMax[bRow+bx]
			for x := x0; x < x1; x++ {
				v := gRow[x]
				hist[v]++
				if v < mn {
					mn = v
				}
				if v > mx {
					mx = v
				}
			}
			bMin[bRow+bx] = mn
			bMax[bRow+bx] = mx
			if mn < gMin {
				gMin = mn
			}
			if mx > gMax {
				gMax = mx
			}
		}
	}
	// Uniform / blank low-contrast image cannot contain any QR code.
	if int(gMax)-int(gMin) < 30 {
		return nil
	}

	total := len(gray)
	sumAll := 0.0
	for i := 0; i < 256; i++ {
		sumAll += float64(i * hist[i])
	}
	sumB, wB := 0.0, 0
	maxVar := -1.0
	otsuT := uint8(128)
	for t := 0; t < 256; t++ {
		wB += hist[t]
		if wB == 0 {
			continue
		}
		wF := total - wB
		if wF == 0 {
			break
		}
		sumB += float64(t * hist[t])
		mB := sumB / float64(wB)
		mF := (sumAll - sumB) / float64(wF)
		between := float64(wB) * float64(wF) * (mB - mF) * (mB - mF)
		if between > maxVar {
			maxVar = between
			otsuT = uint8(t)
		}
	}

	// 3x3 block dilation for smooth illumination tracking.
	bThresh := make([]uint8, bw*bh)
	for by := 0; by < bh; by++ {
		for bx := 0; bx < bw; bx++ {
			mn, mx := uint8(255), uint8(0)
			for dy := -1; dy <= 1; dy++ {
				ny := by + dy
				if ny < 0 || ny >= bh {
					continue
				}
				for dx := -1; dx <= 1; dx++ {
					nx := bx + dx
					if nx < 0 || nx >= bw {
						continue
					}
					if bMin[ny*bw+nx] < mn {
						mn = bMin[ny*bw+nx]
					}
					if bMax[ny*bw+nx] > mx {
						mx = bMax[ny*bw+nx]
					}
				}
			}
			if int(mx)-int(mn) >= 35 {
				bThresh[by*bw+bx] = uint8((int(mn) + int(mx)) / 2)
			} else {
				bThresh[by*bw+bx] = otsuT
			}
		}
	}

	bin := make([]uint8, w*h)
	for y := 0; y < h; y++ {
		gRow := gray[y*w : y*w+w]
		bRow := bin[y*w : y*w+w]
		tRow := bThresh[(y>>5)*bw:]
		for bx := 0; bx < bw; bx++ {
			th := tRow[bx]
			x0 := bx << 5
			x1 := x0 + bs
			if x1 > w {
				x1 = w
			}
			for x := x0; x < x1; x++ {
				if gRow[x] < th {
					bRow[x] = 1 // black
				}
			}
		}
	}
	return bin
}

func checkFinderRatio(c [5]int) (float64, bool) {
	total := c[0] + c[1] + c[2] + c[3] + c[4]
	if total < 7 {
		return 0, false
	}
	m := float64(total) / 7.0
	tol := m * 0.55
	if tol < 0.75 {
		tol = 0.75
	}
	if math.Abs(float64(c[0])-m) > tol ||
		math.Abs(float64(c[1])-m) > tol ||
		math.Abs(float64(c[2])-3*m) > 3*tol ||
		math.Abs(float64(c[3])-m) > tol ||
		math.Abs(float64(c[4])-m) > tol {
		return 0, false
	}
	return m, true
}

func findQRFinders(bin []uint8, w, h int) []qrFinder {
	finders, _ := findQRFindersWork(bin, w, h)
	return finders
}

// findQRFindersWork is findQRFinders that also reports the number of pixel
// steps and candidate comparisons it performed, so tests can verify the work
// stays proportional to the image (cross-check walks are capped at maxCenter
// per run, and finder merging uses a spatial grid instead of a linear scan).
func findQRFindersWork(bin []uint8, w, h int) ([]qrFinder, int) {
	stepY := 1
	if h > 900 {
		stepY = 2
	}
	var finders []qrFinder
	work := 0

	crossCheckV := func(cx, startY, maxCenter int, origMod float64) (float64, float64, bool) {
		if cx < 0 || cx >= w || startY < 0 || startY >= h || bin[startY*w+cx] == 0 {
			return 0, 0, false
		}
		var c [5]int
		// Walk upward from center black run.
		y := startY
		for y >= 0 && bin[y*w+cx] == 1 && c[2] <= maxCenter {
			work++
			c[2]++
			y--
		}
		if y < 0 || c[2] > maxCenter {
			return 0, 0, false
		}
		for y >= 0 && bin[y*w+cx] == 0 && c[1] <= maxCenter {
			work++
			c[1]++
			y--
		}
		if y < 0 || c[1] > maxCenter {
			return 0, 0, false
		}
		for y >= 0 && bin[y*w+cx] == 1 && c[0] <= maxCenter {
			work++
			c[0]++
			y--
		}
		if c[0] == 0 || c[0] > maxCenter {
			return 0, 0, false
		}
		// Walk downward from center black run.
		y = startY + 1
		for y < h && bin[y*w+cx] == 1 && c[2] <= maxCenter {
			work++
			c[2]++
			y++
		}
		if y >= h || c[2] > maxCenter {
			return 0, 0, false
		}
		for y < h && bin[y*w+cx] == 0 && c[3] <= maxCenter {
			work++
			c[3]++
			y++
		}
		if y >= h || c[3] > maxCenter {
			return 0, 0, false
		}
		for y < h && bin[y*w+cx] == 1 && c[4] <= maxCenter {
			work++
			c[4]++
			y++
		}
		if c[4] == 0 || c[4] > maxCenter {
			return 0, 0, false
		}
		mv, ok := checkFinderRatio(c)
		if !ok || math.Abs(mv-origMod) > origMod*0.45 {
			return 0, 0, false
		}
		cy := float64(y-c[4]-c[3]) - float64(c[2])/2.0
		return cy, mv, true
	}

	crossCheckH := func(startX, cy, maxCenter int, origMod float64) (float64, float64, bool) {
		if startX < 0 || startX >= w || cy < 0 || cy >= h || bin[cy*w+startX] == 0 {
			return 0, 0, false
		}
		row := cy * w
		var c [5]int
		x := startX
		for x >= 0 && bin[row+x] == 1 && c[2] <= maxCenter {
			work++
			c[2]++
			x--
		}
		if x < 0 || c[2] > maxCenter {
			return 0, 0, false
		}
		for x >= 0 && bin[row+x] == 0 && c[1] <= maxCenter {
			work++
			c[1]++
			x--
		}
		if x < 0 || c[1] > maxCenter {
			return 0, 0, false
		}
		for x >= 0 && bin[row+x] == 1 && c[0] <= maxCenter {
			work++
			c[0]++
			x--
		}
		if c[0] == 0 || c[0] > maxCenter {
			return 0, 0, false
		}
		x = startX + 1
		for x < w && bin[row+x] == 1 && c[2] <= maxCenter {
			work++
			c[2]++
			x++
		}
		if x >= w || c[2] > maxCenter {
			return 0, 0, false
		}
		for x < w && bin[row+x] == 0 && c[3] <= maxCenter {
			work++
			c[3]++
			x++
		}
		if x >= w || c[3] > maxCenter {
			return 0, 0, false
		}
		for x < w && bin[row+x] == 1 && c[4] <= maxCenter {
			work++
			c[4]++
			x++
		}
		if c[4] == 0 || c[4] > maxCenter {
			return 0, 0, false
		}
		mh, ok := checkFinderRatio(c)
		if !ok || math.Abs(mh-origMod) > origMod*0.45 {
			return 0, 0, false
		}
		cx := float64(x-c[4]-c[3]) - float64(c[2])/2.0
		return cx, mh, true
	}

	// Spatial grid of finder indices so merging a candidate only inspects
	// nearby finders (a linear scan is quadratic on pages full of
	// finder-like patterns). The first matching finder in insertion order is
	// chosen, exactly as with a linear scan.
	const finderCell = 16.0
	type cellKey struct{ x, y int }
	cellOf := func(x, y float64) cellKey {
		return cellKey{int(math.Floor(x / finderCell)), int(math.Floor(y / finderCell))}
	}
	cells := make(map[cellKey][]int)
	addFinder := func(cx, cy, mod float64) {
		// A finder f can only match if |f.mod-mod| <= max(1, 0.45*f.mod),
		// i.e. f.mod <= max(mod+1, mod/0.55); that bounds its tolerance.
		maxFMod := math.Max(mod+1, mod/0.55)
		reach := math.Max(2.0, math.Max(maxFMod, mod)*1.5)
		lo, hi := cellOf(cx-reach, cy-reach), cellOf(cx+reach, cy+reach)
		best := -1
		for gy := lo.y; gy <= hi.y; gy++ {
			for gx := lo.x; gx <= hi.x; gx++ {
				for _, idx := range cells[cellKey{gx, gy}] {
					work++
					if best >= 0 && idx >= best {
						continue
					}
					f := &finders[idx]
					tol := math.Max(2.0, math.Max(f.mod, mod)*1.5)
					if math.Abs(f.x-cx) <= tol && math.Abs(f.y-cy) <= tol && math.Abs(f.mod-mod) <= math.Max(1.0, f.mod*0.45) {
						best = idx
					}
				}
			}
		}
		if best >= 0 {
			f := &finders[best]
			oldCell := cellOf(f.x, f.y)
			n := float64(f.count + 1)
			f.x = (f.x*float64(f.count) + cx) / n
			f.y = (f.y*float64(f.count) + cy) / n
			f.mod = (f.mod*float64(f.count) + mod) / n
			f.count++
			if newCell := cellOf(f.x, f.y); newCell != oldCell {
				lst := cells[oldCell]
				for i, v := range lst {
					if v == best {
						lst = append(lst[:i], lst[i+1:]...)
						break
					}
				}
				cells[oldCell] = lst
				cells[newCell] = append(cells[newCell], best)
			}
			return
		}
		cells[cellOf(cx, cy)] = append(cells[cellOf(cx, cy)], len(finders))
		finders = append(finders, qrFinder{x: cx, y: cy, mod: mod, count: 1})
	}

	for y := 0; y < h; y += stepY {
		row := y * w
		var state [5]int
		curState := 0
		handlePossible := func(endX int) {
			mod, ok := checkFinderRatio(state)
			if !ok {
				return
			}
			cx := float64(endX-state[4]-state[3]) - float64(state[2])/2.0
			maxC := max(state[2]*2, int(math.Ceil(mod*5)))
			cy, mv, vok := crossCheckV(int(math.Floor(cx)), y, maxC, mod)
			if !vok {
				return
			}
			cx2, mh, hok := crossCheckH(int(math.Floor(cx)), int(math.Floor(cy)), maxC, mv)
			if !hok {
				return
			}
			// Quick diagonal black/white sanity check (center black, ±2m white, ±3m black).
			avgMod := (mod + mv + mh) / 3.0
			checkPx := func(dx, dy float64, want uint8) bool {
				px := int(math.Floor(cx2 + dx*avgMod))
				py := int(math.Floor(cy + dy*avgMod))
				if px < 0 || py < 0 || px >= w || py >= h {
					return false
				}
				return bin[py*w+px] == want
			}
			if !checkPx(0, 0, 1) ||
				!checkPx(2, 2, 0) || !checkPx(-2, -2, 0) ||
				!checkPx(2, -2, 0) || !checkPx(-2, 2, 0) ||
				!checkPx(3, 3, 1) || !checkPx(-3, -3, 1) {
				return
			}
			addFinder(cx2, cy, avgMod)
		}

		for x := 0; x < w; x++ {
			if bin[row+x] == 1 {
				// Black pixel
				if curState&1 == 1 {
					curState++
				}
				state[curState]++
			} else {
				// White pixel
				if curState&1 == 0 {
					if curState == 4 {
						handlePossible(x)
						// Shift B-W-B-W-B left by 2 states -> keep last B-W-B.
						state[0] = state[2]
						state[1] = state[3]
						state[2] = state[4]
						state[3] = 1
						state[4] = 0
						curState = 3
					} else {
						curState++
						state[curState]++
					}
				} else {
					state[curState]++
				}
			}
		}
		if curState == 4 {
			handlePossible(w)
		}
	}
	return finders, work
}

func orientQRTriple(a, b, c qrFinder) (tl, tr, bl qrFinder, ok bool) {
	// Require consistent module sizes across the 3 finder patterns.
	minM := math.Min(a.mod, math.Min(b.mod, c.mod))
	maxM := math.Max(a.mod, math.Max(b.mod, c.mod))
	if minM < 1.0 || maxM > minM*1.45 {
		return tl, tr, bl, false
	}
	dist := func(p, q qrFinder) float64 {
		return math.Hypot(p.x-q.x, p.y-q.y)
	}
	dab, dbc, dca := dist(a, b), dist(b, c), dist(c, a)
	var p1, p2 qrFinder
	switch {
	case dab >= dbc && dab >= dca:
		tl, p1, p2 = c, a, b
	case dbc >= dab && dbc >= dca:
		tl, p1, p2 = a, b, c
	default:
		tl, p1, p2 = b, a, c
	}
	d1, d2 := dist(tl, p1), dist(tl, p2)
	if d1 < 10 || d2 < 10 {
		return tl, tr, bl, false
	}
	if math.Min(d1, d2)/math.Max(d1, d2) < 0.78 {
		return tl, tr, bl, false
	}
	v1x, v1y := p1.x-tl.x, p1.y-tl.y
	v2x, v2y := p2.x-tl.x, p2.y-tl.y
	cosAngle := (v1x*v2x + v1y*v2y) / (d1 * d2)
	if math.Abs(cosAngle) > 0.28 {
		return tl, tr, bl, false
	}
	// Cross product (TR - TL) x (BL - TL) > 0 in screen coords (X right, Y down).
	cross := v1x*v2y - v1y*v2x
	if cross > 0 {
		tr, bl = p1, p2
	} else {
		tr, bl = p2, p1
	}
	return tl, tr, bl, true
}

func qrOuterBBox(tl, tr, bl qrFinder, dim, w, h int) (minX, minY, maxX, maxY float64) {
	span := float64(dim - 7)
	u0, u1 := -3.5/span, (float64(dim)-3.5)/span
	vxR, vyR := tr.x-tl.x, tr.y-tl.y
	vxD, vyD := bl.x-tl.x, bl.y-tl.y
	corners := [4][2]float64{
		{tl.x + u0*vxR + u0*vxD, tl.y + u0*vyR + u0*vyD},
		{tl.x + u1*vxR + u0*vxD, tl.y + u1*vyR + u0*vyD},
		{tl.x + u1*vxR + u1*vxD, tl.y + u1*vyR + u1*vyD},
		{tl.x + u0*vxR + u1*vxD, tl.y + u0*vyR + u1*vyD},
	}
	minX, minY = corners[0][0], corners[0][1]
	maxX, maxY = minX, minY
	for _, pt := range corners[1:] {
		if pt[0] < minX {
			minX = pt[0]
		}
		if pt[0] > maxX {
			maxX = pt[0]
		}
		if pt[1] < minY {
			minY = pt[1]
		}
		if pt[1] > maxY {
			maxY = pt[1]
		}
	}
	minX = math.Max(0, minX)
	minY = math.Max(0, minY)
	maxX = math.Min(float64(w), maxX)
	maxY = math.Min(float64(h), maxY)
	return
}

func sampleAndDecodeQR(gray []uint8, w, h int, tl, tr, bl qrFinder) (string, int, bool) {
	avgMod := (tl.mod + tr.mod + bl.mod) / 3.0
	leg1 := math.Hypot(tr.x-tl.x, tr.y-tl.y)
	leg2 := math.Hypot(bl.x-tl.x, bl.y-tl.y)
	estDim := int(math.Round(((leg1+leg2)*0.5)/avgMod)) + 7
	estVer := (estDim - 17 + 2) / 4
	if estVer < 1 {
		estVer = 1
	} else if estVer > 6 {
		estVer = 6
	}

	// Compute local black/white luminance threshold directly from the 3 finder patterns.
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

	// Try estimated version first, then adjacent versions in 1..6.
	candVers := []int{estVer}
	if estVer > 1 {
		candVers = append(candVers, estVer-1)
	}
	if estVer < 6 {
		candVers = append(candVers, estVer+1)
	}

	for _, ver := range candVers {
		dim := 17 + 4*ver
		grid := sampleQRGrid(gray, w, h, tl, tr, bl, dim, avgMod, thresh)
		if val, ok := decodeQRGrid(grid, ver); ok {
			return val, dim, true
		}
	}
	return "", 0, false
}

func sampleQRGrid(gray []uint8, w, h int, tl, tr, bl qrFinder, dim int, avgMod, thresh float64) []uint8 {
	grid := make([]uint8, dim*dim)
	span := float64(dim - 7)
	vxR, vyR := tr.x-tl.x, tr.y-tl.y
	vxD, vyD := bl.x-tl.x, bl.y-tl.y
	sample3x3 := avgMod >= 2.8

	for r := 0; r < dim; r++ {
		v := (float64(r) + 0.5 - 3.5) / span
		for c := 0; c < dim; c++ {
			u := (float64(c) + 0.5 - 3.5) / span
			px := int(math.Round(tl.x + u*vxR + v*vxD))
			py := int(math.Round(tl.y + u*vyR + v*vyD))
			if px < 0 || py < 0 || px >= w || py >= h {
				continue
			}
			var lum float64
			if sample3x3 && px > 0 && px < w-1 && py > 0 && py < h-1 {
				// Center-weighted 3x3 average avoids single-pixel scan noise.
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

// Precomputed valid 15-bit QR format strings (5-bit info + 10-bit BCH, XOR 0x5412).
var qrFormatTable = func() [32]uint16 {
	var tab [32]uint16
	for info := uint16(0); info < 32; info++ {
		d := info << 10
		rem := d
		for bit := 14; bit >= 10; bit-- {
			if (rem>>uint(bit))&1 != 0 {
				rem ^= 0x537 << uint(bit-10)
			}
		}
		tab[info] = (d | rem) ^ 0x5412
	}
	return tab
}()

func decodeQRFormatInfo(grid []uint8, dim int) (ecLevel int, maskID int, ok bool) {
	// Primary copy around top-left finder (bits 14..0).
	var fmt1 uint16
	// Bits 14..9 at (8,0..5), bit 8 at (8,7), bit 7 at (8,8), bit 6 at (7,8), bits 5..0 at (5..0,8).
	coords1 := [15][2]int{
		{8, 0}, {8, 1}, {8, 2}, {8, 3}, {8, 4}, {8, 5}, {8, 7}, {8, 8},
		{7, 8}, {5, 8}, {4, 8}, {3, 8}, {2, 8}, {1, 8}, {0, 8},
	}
	for _, rc := range coords1 {
		fmt1 = (fmt1 << 1) | uint16(grid[rc[0]*dim+rc[1]])
	}
	// Secondary copy split between bottom-left (bits 14..8) and top-right (bits 7..0).
	var fmt2 uint16
	for r := dim - 1; r >= dim-7; r-- {
		fmt2 = (fmt2 << 1) | uint16(grid[r*dim+8])
	}
	for c := dim - 8; c < dim; c++ {
		fmt2 = (fmt2 << 1) | uint16(grid[8*dim+c])
	}

	bestInfo := -1
	bestDist := 4 // allow at most 3 bit errors per BCH(15,5)
	for info, code := range qrFormatTable {
		d1 := bits.OnesCount16(fmt1 ^ code)
		d2 := bits.OnesCount16(fmt2 ^ code)
		d := d1
		if d2 < d {
			d = d2
		}
		if d < bestDist {
			bestDist = d
			bestInfo = info
		}
	}
	if bestInfo < 0 {
		return 0, 0, false
	}
	// EC bits: 01=L(0), 00=M(1), 11=Q(2), 10=H(3)
	ecBits := (bestInfo >> 3) & 3
	switch ecBits {
	case 1:
		ecLevel = 0 // L
	case 0:
		ecLevel = 1 // M
	case 3:
		ecLevel = 2 // Q
	case 2:
		ecLevel = 3 // H
	}
	maskID = bestInfo & 7
	return ecLevel, maskID, true
}

func qrMaskBit(maskID, r, c int) uint8 {
	var cond bool
	switch maskID {
	case 0:
		cond = (r+c)%2 == 0
	case 1:
		cond = r%2 == 0
	case 2:
		cond = c%3 == 0
	case 3:
		cond = (r+c)%3 == 0
	case 4:
		cond = (r/2+c/3)%2 == 0
	case 5:
		cond = (r*c)%2+(r*c)%3 == 0
	case 6:
		cond = ((r*c)%2+(r*c)%3)%2 == 0
	case 7:
		cond = ((r+c)%2+(r*c)%3)%2 == 0
	}
	if cond {
		return 1
	}
	return 0
}

func qrIsFunctionModule(ver, dim, r, c int) bool {
	// Top-left finder + separator + format strip
	if r < 9 && c < 9 {
		return true
	}
	// Top-right finder + separator + format row
	if r < 9 && c >= dim-8 {
		return true
	}
	// Bottom-left finder + separator + dark module + format col
	if r >= dim-8 && c < 9 {
		return true
	}
	// Timing patterns
	if r == 6 || c == 6 {
		return true
	}
	// Single alignment pattern at (dim-7, dim-7) for Versions 2..6
	if ver >= 2 && ver <= 6 {
		ac := dim - 7
		if r >= ac-2 && r <= ac+2 && c >= ac-2 && c <= ac+2 {
			return true
		}
	}
	return false
}

// qrECSpec describes Reed-Solomon block geometry for a (version, ecLevel) pair.
type qrECSpec struct {
	ecPerBlock int
	g1Blocks   int
	g1Data     int
	g2Blocks   int
	g2Data     int
}

// Exact ISO/IEC 18004 RS block specs for Versions 1..6 x EC Levels [L, M, Q, H].
var qrECSpecs = [7][4]qrECSpec{
	{}, // version 0 unused
	// Version 1 (26 total codewords)
	{
		{ecPerBlock: 7, g1Blocks: 1, g1Data: 19},
		{ecPerBlock: 10, g1Blocks: 1, g1Data: 16},
		{ecPerBlock: 13, g1Blocks: 1, g1Data: 13},
		{ecPerBlock: 17, g1Blocks: 1, g1Data: 9},
	},
	// Version 2 (44 total codewords)
	{
		{ecPerBlock: 10, g1Blocks: 1, g1Data: 34},
		{ecPerBlock: 16, g1Blocks: 1, g1Data: 28},
		{ecPerBlock: 22, g1Blocks: 1, g1Data: 22},
		{ecPerBlock: 28, g1Blocks: 1, g1Data: 16},
	},
	// Version 3 (70 total codewords)
	{
		{ecPerBlock: 15, g1Blocks: 1, g1Data: 55},
		{ecPerBlock: 26, g1Blocks: 1, g1Data: 44},
		{ecPerBlock: 18, g1Blocks: 2, g1Data: 17},
		{ecPerBlock: 22, g1Blocks: 2, g1Data: 13},
	},
	// Version 4 (100 total codewords)
	{
		{ecPerBlock: 20, g1Blocks: 1, g1Data: 80},
		{ecPerBlock: 18, g1Blocks: 2, g1Data: 32},
		{ecPerBlock: 26, g1Blocks: 2, g1Data: 24},
		{ecPerBlock: 16, g1Blocks: 4, g1Data: 9},
	},
	// Version 5 (134 total codewords)
	{
		{ecPerBlock: 26, g1Blocks: 1, g1Data: 108},
		{ecPerBlock: 24, g1Blocks: 2, g1Data: 43},
		{ecPerBlock: 18, g1Blocks: 2, g1Data: 15, g2Blocks: 2, g2Data: 16},
		{ecPerBlock: 22, g1Blocks: 2, g1Data: 11, g2Blocks: 2, g2Data: 12},
	},
	// Version 6 (172 total codewords)
	{
		{ecPerBlock: 18, g1Blocks: 2, g1Data: 68},
		{ecPerBlock: 16, g1Blocks: 4, g1Data: 27},
		{ecPerBlock: 24, g1Blocks: 4, g1Data: 19},
		{ecPerBlock: 28, g1Blocks: 4, g1Data: 15},
	},
}

func decodeQRGrid(grid []uint8, ver int) (string, bool) {
	if ver < 1 || ver > 6 {
		return "", false
	}
	dim := 17 + 4*ver
	ecLevel, maskID, ok := decodeQRFormatInfo(grid, dim)
	if !ok {
		return "", false
	}

	// Read raw codewords in ISO/IEC 18004 vertical zigzag order, unmasking on the fly.
	spec := qrECSpecs[ver][ecLevel]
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
				if c < 0 || qrIsFunctionModule(ver, dim, r, c) {
					continue
				}
				bit := grid[r*dim+c] ^ qrMaskBit(maskID, r, c)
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

	// De-interleave codewords into RS blocks.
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

	// Reed-Solomon GF(256) verification and error correction per block.
	dataBytes := make([]byte, 0, totalCW)
	for bi := 0; bi < nBlocks; bi++ {
		if !rsCorrectGF256Limit(blocks[bi], spec.ecPerBlock, qrMaxCorrectableErrors(ver, ecLevel, spec.ecPerBlock)) {
			return "", false
		}
		dataBytes = append(dataBytes, blocks[bi][:dataLens[bi]]...)
	}

	return decodeQRDataPayload(dataBytes)
}

// --- GF(256) Reed-Solomon Decoder (QR primitive polynomial 0x11D) ---

var (
	gfExp [512]uint8
	gfLog [256]uint8
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = uint8(x)
		gfLog[x] = uint8(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11D
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
}

func gfMul(a, b uint8) uint8 {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

func gfInv(a uint8) uint8 {
	if a == 0 {
		return 0
	}
	return gfExp[255-int(gfLog[a])]
}

func gfPolyEval(poly []uint8, x uint8) uint8 {
	// poly[0] is lowest degree or highest? Here poly[0] = highest degree (Horner).
	y := uint8(0)
	for _, c := range poly {
		y = gfMul(y, x) ^ c
	}
	return y
}

// qrMaxCorrectableErrors returns the per-block error correction capacity of
// ISO/IEC 18004 Table 9. Versions 1, 2-L and 3-L reserve p misdecode
// protection codewords that must only detect (never correct) errors, so the
// capacity there is (ecPerBlock-p)/2 rather than ecPerBlock/2.
func qrMaxCorrectableErrors(ver, ecLevel, ecPerBlock int) int {
	p := 0
	switch {
	case ver == 1 && ecLevel == 0:
		p = 3
	case ver == 1 && ecLevel == 1:
		p = 2
	case ver == 1:
		p = 1
	case ver == 2 && ecLevel == 0:
		p = 2
	case ver == 3 && ecLevel == 0:
		p = 1
	}
	return (ecPerBlock - p) / 2
}

// rsCorrectGF256 verifies syndromes and corrects up to ecLen/2 byte errors in
// place for a QR Reed-Solomon block (generator roots alpha^0 .. alpha^(ecLen-1)).
func rsCorrectGF256(msg []byte, ecLen int) bool {
	return rsCorrectGF256Limit(msg, ecLen, ecLen/2)
}

// rsCorrectGF256Limit is rsCorrectGF256 with the number of correctable byte
// errors capped at maxErr (<= ecLen/2); more errors are reported as failure.
func rsCorrectGF256Limit(msg []byte, ecLen, maxErr int) bool {
	if ecLen <= 0 || len(msg) <= ecLen {
		return false
	}
	synd := make([]uint8, ecLen)
	hasErr := false
	for i := 0; i < ecLen; i++ {
		s := gfPolyEval(msg, gfExp[i])
		synd[i] = s
		if s != 0 {
			hasErr = true
		}
	}
	if !hasErr {
		return true
	}

	// Berlekamp-Massey algorithm to find error locator polynomial C(x)
	// (C[0] = 1, C[k] = coefficient of x^k).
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
			d ^= gfMul(c[i], synd[n-i])
		}
		if d == 0 {
			m++
			continue
		}
		t := append([]uint8(nil), c...)
		coef := gfMul(d, gfInv(bb))
		for i := m; i <= ecLen; i++ {
			c[i] ^= gfMul(coef, b[i-m])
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
	if L == 0 || L > ecLen/2 || L > maxErr {
		return false
	}

	// Chien search: find error positions j where C(alpha^(-j)) == 0.
	// In msg[0..N-1], byte at index pos has power p = N-1-pos, X = alpha^p,
	// so X^(-1) = alpha^(-p).
	N := len(msg)
	errPos := make([]int, 0, L)
	errXInv := make([]uint8, 0, L)
	for pos := 0; pos < N; pos++ {
		p := N - 1 - pos
		xInv := gfExp[(255-p%255)%255]
		// Evaluate C(xInv) = sum_{k=0..L} c[k] * xInv^k.
		val := c[0]
		xp := xInv
		for k := 1; k <= L; k++ {
			val ^= gfMul(c[k], xp)
			xp = gfMul(xp, xInv)
		}
		if val == 0 {
			errPos = append(errPos, pos)
			errXInv = append(errXInv, xInv)
		}
	}
	if len(errPos) != L {
		return false
	}

	// Error evaluator polynomial Omega(x) = S(x) * C(x) mod x^ecLen.
	omega := make([]uint8, L)
	for i := 0; i < L; i++ {
		var acc uint8
		for j := 0; j <= i; j++ {
			acc ^= gfMul(c[j], synd[i-j])
		}
		omega[i] = acc
	}

	// Formal derivative C'(x) in GF(2^8): odd terms survive (c[1] + c[3]*x^2 + ...).
	for idx, pos := range errPos {
		xInv := errXInv[idx]
		// Evaluate Omega(xInv)
		num := uint8(0)
		xp := uint8(1)
		for k := 0; k < L; k++ {
			num ^= gfMul(omega[k], xp)
			xp = gfMul(xp, xInv)
		}
		// Evaluate C'(xInv)
		den := uint8(0)
		xInv2 := gfMul(xInv, xInv)
		xp = uint8(1)
		for k := 1; k <= L; k += 2 {
			den ^= gfMul(c[k], xp)
			xp = gfMul(xp, xInv2)
		}
		if den == 0 {
			return false
		}
		// Since generator starts at b=0 (alpha^0), Forney gives e = X * Omega(X^-1) / C'(X^-1)
		// = Omega(X^-1) / (X^-1 * C'(X^-1)).
		mag := gfMul(num, gfInv(gfMul(xInv, den)))
		msg[pos] ^= mag
	}

	// Re-verify all syndromes are zero after correction.
	for i := 0; i < ecLen; i++ {
		if gfPolyEval(msg, gfExp[i]) != 0 {
			return false
		}
	}
	return true
}

const qrAlnumAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ $%*+-./:"

type qrBitStream struct {
	data   []byte
	bitPos int
}

func (bs *qrBitStream) remaining() int {
	return len(bs.data)*8 - bs.bitPos
}

func (bs *qrBitStream) readBits(n int) (int, bool) {
	if n < 0 || n > 24 || bs.remaining() < n {
		return 0, false
	}
	val := 0
	for i := 0; i < n; i++ {
		b := (bs.data[bs.bitPos>>3] >> uint(7-(bs.bitPos&7))) & 1
		val = (val << 1) | int(b)
		bs.bitPos++
	}
	return val, true
}

func decodeQRDataPayload(data []byte) (string, bool) {
	bs := &qrBitStream{data: data}
	var out strings.Builder
	decodedAny := false

	for bs.remaining() >= 4 {
		mode, ok := bs.readBits(4)
		if !ok || mode == 0 {
			break // Terminator
		}
		switch mode {
		case 1: // Numeric (V1..V6: 10-bit count)
			count, ok := bs.readBits(10)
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

		case 2: // Alphanumeric (V1..V6: 9-bit count)
			count, ok := bs.readBits(9)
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

		case 4: // Byte mode (V1..V6: 8-bit count)
			count, ok := bs.readBits(8)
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

		case 7: // ECI assignment (skip cleanly)
			first, ok := bs.readBits(8)
			if !ok {
				return "", false
			}
			if first&0x80 != 0 {
				if first&0x40 == 0 {
					if _, ok := bs.readBits(8); !ok {
						return "", false
					}
				} else {
					if _, ok := bs.readBits(16); !ok {
						return "", false
					}
				}
			}

		case 5: // FNC1 first position (no extra payload bits)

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

// ============================================================================
// Optional Local `zbarimg` CLI Bridge
// ============================================================================

type zbarXMLDoc struct {
	Sources []struct {
		Indexes []struct {
			Symbols []struct {
				Type    string `xml:"type,attr"`
				Quality int    `xml:"quality,attr"`
				Polygon struct {
					Points string `xml:"points,attr"`
				} `xml:"polygon"`
				Data string `xml:"data"`
			} `xml:"symbol"`
		} `xml:"index"`
	} `xml:"source"`
}

const maxCLIStdoutBytes = 4 << 20 // 4 MiB

type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit > 0 {
		rem := l.limit - l.buf.Len()
		if rem <= 0 {
			l.overflow = true
			return len(p), nil
		}
		if len(p) > rem {
			l.buf.Write(p[:rem])
			l.overflow = true
			return len(p), nil
		}
	}
	return l.buf.Write(p)
}

func detectBarcodesZBar(ctx context.Context, img *image.NRGBA, w, h int, scaleX, scaleY float64) []ConvertedBarcode {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}
	zbarPath, err := exec.LookPath("zbarimg")
	if err != nil {
		return nil
	}

	tmp, err := os.CreateTemp("", "gopdf-zbar-*.png")
	if err != nil {
		return nil
	}
	tmpPath := tmp.Name()
	if abs, absErr := filepath.Abs(tmpPath); absErr == nil {
		tmpPath = abs
	}
	defer os.Remove(tmpPath)

	enc := &png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(tmp, img); err != nil {
		_ = tmp.Close()
		return nil
	}
	if err := tmp.Close(); err != nil {
		return nil
	}

	runCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, zbarPath, "--quiet", "--xml", "--", tmpPath)
	cmd.WaitDelay = 2 * time.Second
	stdout := limitedBuffer{limit: maxCLIStdoutBytes}
	cmd.Stdout = &stdout
	err = cmd.Run()
	outBytes := stdout.buf.Bytes()
	// zbarimg exits with status 4 when no barcodes are found on the image.
	if stdout.overflow || (len(outBytes) == 0 && err != nil) {
		return nil
	}
	return parseZBarXMLOutput(outBytes, w, h, scaleX, scaleY)
}

func parseZBarXMLOutput(raw []byte, imgW, imgH int, scaleX, scaleY float64) []ConvertedBarcode {
	if len(raw) == 0 {
		return nil
	}
	var doc zbarXMLDoc
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	var out []ConvertedBarcode
	for _, src := range doc.Sources {
		for _, idx := range src.Indexes {
			for _, sym := range idx.Symbols {
				val := sym.Data
				if val == "" {
					continue
				}
				minX, minY, maxX, maxY := parseZBarPolygon(sym.Polygon.Points, imgW, imgH)
				out = append(out, ConvertedBarcode{
					Format:     normalizeBarcodeFormat(sym.Type),
					Value:      val,
					X:          minX * scaleX,
					Y:          minY * scaleY,
					W:          math.Max(0, maxX-minX) * scaleX,
					H:          math.Max(0, maxY-minY) * scaleY,
					Confidence: 0.95,
				})
			}
		}
	}
	return out
}

func parseZBarPolygon(pts string, imgW, imgH int) (minX, minY, maxX, maxY float64) {
	fields := strings.Fields(pts)
	first := true
	for _, f := range fields {
		parts := strings.SplitN(f, ",", 2)
		if len(parts) != 2 {
			continue
		}
		x, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
		y, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if err1 != nil || err2 != nil {
			continue
		}
		if first {
			minX, maxX, minY, maxY = x, x, y, y
			first = false
		} else {
			if x < minX {
				minX = x
			}
			if x > maxX {
				maxX = x
			}
			if y < minY {
				minY = y
			}
			if y > maxY {
				maxY = y
			}
		}
	}
	if first {
		return 0, 0, float64(imgW), float64(imgH)
	}
	minX = math.Max(0, minX)
	minY = math.Max(0, minY)
	maxX = math.Min(float64(imgW), maxX)
	maxY = math.Min(float64(imgH), maxY)
	return
}

// ============================================================================
// Mathematical Formula Detection, Unicode-to-LaTeX & Local Math OCR Bridge
// ============================================================================

var (
	reTrailingEqNum = regexp.MustCompile(`\s*(\([A-Za-z]?\d+(?:\.\d+)*\)|\[\d+(?:\.\d+)*\])\s*$`)
	reFuncEq        = regexp.MustCompile(`(?:^|[\s(])[A-Za-z][A-Za-z0-9_]*\s*\([A-Za-z0-9,\s]+\)\s*=`)
	reMathFuncName  = regexp.MustCompile(`\b(?:sin|cos|tan|cot|sec|csc|arcsin|arccos|arctan|sinh|cosh|tanh|log|ln|exp|lim|det|arg|max|min|sup|inf|gcd|mod)\b`)
	reSimpleAlgEq   = regexp.MustCompile(`(?:^|\s)[A-Za-z](?:_[A-Za-z0-9]+|\^[A-Za-z0-9{}\-+]+)?\s*=\s*[^=\n]+`)
	rePowerOrSub    = regexp.MustCompile(`[A-Za-z0-9)\]}][\^_](?:\{[^}]+\}|[A-Za-z0-9+\-]+)`)
)

// detectMathFormulasContext detects display and inline mathematical formulas
// from converted layout blocks using:
//  1. Unicode math operator and Greek letter density,
//  2. Algebraic equation patterns (`f(x) = ...`, powers/subscripts, trailing
//     equation numbers `(1)` / `(2.3)`), and
//  3. Stacked fraction-bar ink heuristics on img.
//
// Basic Unicode math is normalized into readable LaTeX by default. When
// mathOCRCmd != "", each detected formula's cropped image region is written to
// a lossless temp PNG and passed to the local command via exec.CommandContext
// to populate LaTeX.
func detectMathFormulasContext(ctx context.Context, img *image.NRGBA, blocks []ConvertedBlock, pageW, pageH float64, mathOCRCmd string) []ConvertedFormula {
	if len(blocks) == 0 || ctx.Err() != nil {
		return nil
	}
	var out []ConvertedFormula
	for _, blk := range blocks {
		if ctx.Err() != nil {
			break
		}
		if blk.Role == "Artifact" {
			continue
		}
		txt := strings.TrimSpace(blk.Text)
		if txt == "" {
			continue
		}

		isMath, isDisplay := classifyMathBlock(img, blk, txt, pageW, pageH)
		if !isMath {
			continue
		}

		latex := normalizeMathToLaTeX(txt)
		if strings.TrimSpace(mathOCRCmd) != "" && img != nil && pageW > 0 && pageH > 0 && blk.W > 0 && blk.H > 0 {
			if cmdLatex, ok := runLocalMathOCR(ctx, img, blk, pageW, pageH, mathOCRCmd); ok && cmdLatex != "" {
				latex = cmdLatex
			}
		}

		out = append(out, ConvertedFormula{
			Text:    txt,
			LaTeX:   latex,
			X:       blk.X,
			Y:       blk.Y,
			W:       blk.W,
			H:       blk.H,
			Display: isDisplay,
		})
	}
	return out
}

func classifyMathBlock(img *image.NRGBA, blk ConvertedBlock, txt string, pageW, pageH float64) (isMath bool, isDisplay bool) {
	strongOps, weakOps, greekCount, supSubCount, nonSpace, proseWords, totalWords, proseChars := analyzeMathTokensProse(txt)
	if nonSpace == 0 {
		return false, false
	}

	hasEq := strings.ContainsRune(txt, '=')
	hasEqNum := reTrailingEqNum.MatchString(txt)
	hasFuncEq := reFuncEq.MatchString(txt)
	hasMathFunc := reMathFuncName.MatchString(txt)
	hasPowSub := rePowerOrSub.MatchString(txt)
	hasAlgOp := strings.ContainsAny(txt, "+-*/^")
	hasSimpleAlg := hasEq && reSimpleAlgEq.MatchString(txt)

	// Guard against plain currency / date / key-value metadata lines like
	// "Total = $120.00" or "Date = 2024-01-01".
	looksLikeKVProse := proseWords >= 2 && strongOps == 0 && greekCount == 0 && !hasFuncEq && !hasPowSub && !hasMathFunc && !hasEqNum

	score := 0
	if strongOps >= 1 {
		score += 3 * min(strongOps, 3)
	}
	if weakOps >= 1 {
		score += min(weakOps, 3)
	}
	if greekCount >= 1 {
		score += 2 * min(greekCount, 3)
	}
	if supSubCount >= 1 {
		score += 2
	}
	if hasFuncEq {
		score += 4
	}
	if hasMathFunc && (hasEq || hasAlgOp || greekCount > 0 || strongOps > 0) {
		score += 3
	}
	if hasPowSub {
		score += 3
	}
	if hasSimpleAlg && (hasAlgOp || hasPowSub || supSubCount > 0 || greekCount > 0 || strongOps > 0 || hasMathFunc || hasEqNum) {
		score += 3
	}
	if hasEqNum && (hasEq || strongOps > 0 || weakOps > 0 || greekCount > 0 || hasAlgOp || hasPowSub) {
		score += 3
	}

	// Words with no operator, equals sign, power or subscript are text: a
	// heading ("公司年度报告") or a form label ("Sailing") whose strokes or
	// underline looked like a fraction bar was exported as a formula.
	if proseWords > 0 && proseChars*4 >= nonSpace*3 && strongOps == 0 && supSubCount == 0 &&
		!hasEq && !hasFuncEq && !hasPowSub && !hasEqNum {
		return false, false
	}

	// Stacked fraction-bar ink heuristic on the rendered page image.
	hasFracBar := false
	if img != nil && pageW > 0 && pageH > 0 && blk.W > 0 && blk.H > 0 && !blk.InTable && blk.Lines <= 4 && proseWords <= 6 {
		hasFracBar = detectStackedFractionBar(img, blk, pageW, pageH)
		if hasFracBar {
			score += 4
		}
	}

	if looksLikeKVProse && !hasFracBar {
		return false, false
	}

	// Long multi-sentence prose paragraph needs strong math evidence (not just
	// one stray Greek symbol or "±").
	if proseWords >= 10 {
		if strongOps+greekCount >= 3 || (hasFuncEq && (strongOps+greekCount+supSubCount >= 1 || hasPowSub)) {
			return true, false // inline formula within prose
		}
		return false, false
	}

	if score < 3 {
		return false, false
	}

	// Distinguish display equations vs inline math blocks.
	mathDensity := float64(strongOps+weakOps+greekCount+supSubCount) / float64(nonSpace)
	if blk.Align == "center" || hasEqNum || hasFracBar ||
		(proseWords <= 2 && (hasEq || strongOps >= 1 || hasPowSub || hasMathFunc)) ||
		(totalWords <= 8 && proseWords <= 3 && (mathDensity >= 0.08 || hasFuncEq)) {
		return true, true
	}
	return true, false
}

func analyzeMathTokens(txt string) (strongOps, weakOps, greekCount, supSubCount, nonSpace, proseWords, totalWords int) {
	strongOps, weakOps, greekCount, supSubCount, nonSpace, proseWords, totalWords, _ = analyzeMathTokensProse(txt)
	return
}

// analyzeMathTokensProse is analyzeMathTokens that also returns how many
// characters belong to prose words.
//
// A prose word is three or more letters of one script, or two or more
// CJK characters, and not a function name such as "sin". Greek letters
// count as math only outside prose words: a Greek sentence is prose, and
// its letters made Greek headings and paragraphs come out as formulas
// (Markdown "$$ Ε\tau ή\sigma \iota \alpha $$").
func analyzeMathTokensProse(txt string) (strongOps, weakOps, greekCount, supSubCount, nonSpace, proseWords, totalWords, proseChars int) {
	for _, r := range txt {
		if unicode.IsSpace(r) {
			continue
		}
		nonSpace++
		switch {
		case isStrongMathOp(r):
			strongOps++
		case isWeakMathOp(r):
			weakOps++
		case isUnicodeSupSub(r):
			supSubCount++
		}
	}

	fields := strings.Fields(txt)
	totalWords = len(fields)
	for _, f := range fields {
		clean := strings.Trim(f, ".,;:!?()[]{}\"'«»“”„·、。，：；！？（）")
		n, ok := proseWordLetters(clean)
		if ok && !reMathFuncName.MatchString(clean) {
			proseChars += n
			if c := cjkLetters(clean); c >= 2 {
				proseWords += (c + 1) / 2
			} else {
				proseWords++
			}
			continue
		}
		for _, r := range f {
			if isGreekMathLetter(r) {
				greekCount++
			}
		}
	}
	return
}

// proseWordLetters reports whether w is a prose word and how many letters
// it has: three or more letters of a single script, or two or more CJK
// characters.
func proseWordLetters(w string) (int, bool) {
	n := 0
	var script *unicode.RangeTable
	for _, r := range w {
		if !unicode.IsLetter(r) && !unicode.Is(unicode.Mn, r) {
			return 0, false
		}
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		n++
		s := letterScript(r)
		if s == nil {
			return 0, false
		}
		if script == nil {
			script = s
		} else if script != s && !(isCJKScript(script) && isCJKScript(s)) {
			return 0, false
		}
	}
	if script != nil && isCJKScript(script) {
		return n, n >= 2
	}
	return n, n >= 3
}

var proseScripts = []*unicode.RangeTable{
	unicode.Latin, unicode.Greek, unicode.Cyrillic, unicode.Arabic, unicode.Hebrew,
	unicode.Devanagari, unicode.Thai, unicode.Armenian, unicode.Georgian,
	unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul,
}

func letterScript(r rune) *unicode.RangeTable {
	for _, s := range proseScripts {
		if unicode.Is(s, r) {
			return s
		}
	}
	return nil
}

func isCJKScript(s *unicode.RangeTable) bool {
	return s == unicode.Han || s == unicode.Hiragana || s == unicode.Katakana || s == unicode.Hangul
}

func cjkLetters(w string) int {
	n := 0
	for _, r := range w {
		if s := letterScript(r); s != nil && isCJKScript(s) {
			n++
		}
	}
	return n
}

func isStrongMathOp(r rune) bool {
	switch r {
	case '∑', '∫', '∬', '∭', '∮', '√', '∛', '∜',
		'≠', '≤', '≥', '≪', '≫', '∞', '∂', '∇',
		'∈', '∉', '∀', '∃', '∄', '≈', '≅', '≡', '≢', '∝',
		'→', '←', '↔', '⇒', '⇔', '↦',
		'∧', '∨', '¬', '∪', '∩', '⊂', '⊃', '⊆', '⊇', '∅',
		'⊕', '⊗', '∏', '∐', '⌊', '⌋', '⌈', '⌉', '‖':
		return true
	}
	return false
}

func isWeakMathOp(r rune) bool {
	switch r {
	case '±', '∓', '×', '÷', '·', '⋅', '−', '′', '″':
		return true
	}
	return false
}

func isGreekMathLetter(r rune) bool {
	if r >= 'α' && r <= 'ω' {
		return true
	}
	switch r {
	case 'Γ', 'Δ', 'Θ', 'Λ', 'Ξ', 'Π', 'Σ', 'Φ', 'Ψ', 'Ω':
		return true
	}
	return false
}

func isUnicodeSupSub(r rune) bool {
	switch r {
	case '⁰', '¹', '²', '³', '⁴', '⁵', '⁶', '⁷', '⁸', '⁹',
		'⁺', '⁻', '⁼', '⁽', '⁾', 'ⁿ', 'ⁱ',
		'₀', '₁', '₂', '₃', '₄', '₅', '₆', '₇', '₈', '₉',
		'₊', '₋', '₌', '₍', '₎':
		return true
	}
	return false
}

// detectStackedFractionBar inspects the block's crop in img for a horizontal
// fraction bar sitting in the middle band with ink both directly above
// (numerator) and directly below (denominator) across the bar's horizontal span.
func detectStackedFractionBar(img *image.NRGBA, blk ConvertedBlock, pageW, pageH float64) bool {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 20 || h < 20 {
		return false
	}
	sx := float64(w) / pageW
	sy := float64(h) / pageH
	x0 := max(0, int(math.Floor(blk.X*sx))-2)
	y0 := max(0, int(math.Floor(blk.Y*sy))-2)
	x1 := min(w, int(math.Ceil((blk.X+blk.W)*sx))+2)
	y1 := min(h, int(math.Ceil((blk.Y+blk.H)*sy))+2)
	bw, bh := x1-x0, y1-y0
	if bw < 14 || bh < 16 {
		return false
	}

	// Build local dark-ink bitmap using adaptive midpoint threshold.
	mn, mx := uint8(255), uint8(0)
	minXOff := (b.Min.X - img.Rect.Min.X) * 4
	lum := make([]uint8, bw*bh)
	for y := 0; y < bh; y++ {
		sRow := (b.Min.Y+y0+y-img.Rect.Min.Y)*img.Stride + minXOff
		lRow := y * bw
		for x := 0; x < bw; x++ {
			o := sRow + (x0+x)*4
			v := rgbLuminance(img.Pix[o], img.Pix[o+1], img.Pix[o+2])
			lum[lRow+x] = v
			if v < mn {
				mn = v
			}
			if v > mx {
				mx = v
			}
		}
	}
	if int(mx)-int(mn) < 50 {
		return false
	}
	th := uint8((int(mn) + int(mx)) / 2)
	dark := make([]uint8, bw*bh)
	for i, v := range lum {
		if v < th {
			dark[i] = 1
		}
	}

	// Scan middle vertical band [22%..78%] for horizontal dark runs representing
	// a fraction bar (thickness 1..5px, horizontal span >= max(10, bw/8)).
	minBarLen := max(10, bw/8)
	yMid0 := (bh * 22) / 100
	yMid1 := (bh * 78) / 100

	for y := yMid0; y <= yMid1; y++ {
		row := y * bw
		x := 0
		for x < bw {
			if dark[row+x] == 0 {
				x++
				continue
			}
			runStart := x
			for x < bw && dark[row+x] == 1 {
				x++
			}
			runEnd := x
			runLen := runEnd - runStart
			if runLen < minBarLen {
				continue
			}
			// Measure vertical bar thickness at midpoint (must be thin rule 1..5px).
			barTop := y
			for barTop > 0 && rowFillFrac(dark, bw, barTop-1, runStart, runEnd) >= 0.70 {
				barTop--
			}
			barBot := y
			for barBot+1 < bh && rowFillFrac(dark, bw, barBot+1, runStart, runEnd) >= 0.70 {
				barBot++
			}
			barThick := barBot - barTop + 1
			if barThick > max(5, bh/10) {
				continue
			}

			// Verify a clean gap (or sparse separation) just above and below
			// the bar, AND genuine numerator ink above + denominator ink below
			// within [runStart, runEnd).
			if barTop < 4 || barBot >= bh-4 {
				continue
			}
			aboveGap := minRowFillInRange(dark, bw, max(0, barTop-3), barTop-1, runStart, runEnd)
			belowGap := minRowFillInRange(dark, bw, barBot+1, min(bh-1, barBot+3), runStart, runEnd)
			if aboveGap > 0.25 || belowGap > 0.25 {
				continue
			}
			numInk := countDarkInBox(dark, bw, runStart, 0, runEnd, barTop-1)
			denInk := countDarkInBox(dark, bw, runStart, barBot+1, runEnd, bh)
			minInk := max(6, runLen/2)
			if numInk >= minInk && denInk >= minInk {
				return true
			}
		}
	}
	return false
}

func rowFillFrac(dark []uint8, bw, y, x0, x1 int) float64 {
	if x1 <= x0 {
		return 0
	}
	row := y * bw
	cnt := 0
	for x := x0; x < x1; x++ {
		cnt += int(dark[row+x])
	}
	return float64(cnt) / float64(x1-x0)
}

func minRowFillInRange(dark []uint8, bw, y0, y1, x0, x1 int) float64 {
	best := 1.0
	for y := y0; y <= y1; y++ {
		f := rowFillFrac(dark, bw, y, x0, x1)
		if f < best {
			best = f
		}
	}
	return best
}

func countDarkInBox(dark []uint8, bw, x0, y0, x1, y1 int) int {
	cnt := 0
	for y := y0; y < y1; y++ {
		row := y * bw
		for x := x0; x < x1; x++ {
			cnt += int(dark[row+x])
		}
	}
	return cnt
}

var unicodeToLaTeXMap = map[rune]string{
	'∑': `\sum `, '∫': `\int `, '∬': `\iint `, '∭': `\iiint `, '∮': `\oint `,
	'∏': `\prod `, '√': `\sqrt`, '±': `\pm `, '∓': `\mp `,
	'×': `\times `, '÷': `\div `, '·': `\cdot `, '⋅': `\cdot `, '−': `-`,
	'≠': `\neq `, '≤': `\leq `, '≥': `\geq `, '≪': `\ll `, '≫': `\gg `,
	'∞': `\infty `, '∂': `\partial `, '∇': `\nabla `,
	'∈': `\in `, '∉': `\notin `, '∀': `\forall `, '∃': `\exists `, '∄': `\nexists `,
	'≈': `\approx `, '≅': `\cong `, '≡': `\equiv `, '≢': `\not\equiv `, '∝': `\propto `,
	'→': `\to `, '←': `\leftarrow `, '↔': `\leftrightarrow `,
	'⇒': `\Rightarrow `, '⇔': `\Leftrightarrow `, '↦': `\mapsto `,
	'∧': `\wedge `, '∨': `\vee `, '¬': `\neg `,
	'∪': `\cup `, '∩': `\cap `, '⊂': `\subset `, '⊃': `\supset `,
	'⊆': `\subseteq `, '⊇': `\supseteq `, '∅': `\emptyset `,
	'⊕': `\oplus `, '⊗': `\otimes `, '‖': `\|`,
	'⌊': `\lfloor `, '⌋': `\rfloor `, '⌈': `\lceil `, '⌉': `\rceil `,
	'α': `\alpha `, 'β': `\beta `, 'γ': `\gamma `, 'δ': `\delta `,
	'ε': `\epsilon `, 'ζ': `\zeta `, 'η': `\eta `, 'θ': `\theta `,
	'ι': `\iota `, 'κ': `\kappa `, 'λ': `\lambda `, 'μ': `\mu `,
	'ν': `\nu `, 'ξ': `\xi `, 'π': `\pi `, 'ρ': `\rho `,
	'σ': `\sigma `, 'τ': `\tau `, 'υ': `\upsilon `, 'φ': `\phi `,
	'χ': `\chi `, 'ψ': `\psi `, 'ω': `\omega `,
	'Γ': `\Gamma `, 'Δ': `\Delta `, 'Θ': `\Theta `, 'Λ': `\Lambda `,
	'Ξ': `\Xi `, 'Π': `\Pi `, 'Σ': `\Sigma `, 'Φ': `\Phi `,
	'Ψ': `\Psi `, 'Ω': `\Omega `,
}

var unicodeSupMap = map[rune]byte{
	'⁰': '0', '¹': '1', '²': '2', '³': '3', '⁴': '4',
	'⁵': '5', '⁶': '6', '⁷': '7', '⁸': '8', '⁹': '9',
	'⁺': '+', '⁻': '-', '⁼': '=', '⁽': '(', '⁾': ')', 'ⁿ': 'n', 'ⁱ': 'i',
}

var unicodeSubMap = map[rune]byte{
	'₀': '0', '₁': '1', '₂': '2', '₃': '3', '₄': '4',
	'₅': '5', '₆': '6', '₇': '7', '₈': '8', '₉': '9',
	'₊': '+', '₋': '-', '₌': '=', '₍': '(', '₎': ')',
}

// normalizeMathToLaTeX converts common Unicode math symbols, Greek letters,
// superscripts/subscripts, roots, and equation numbers into clean LaTeX.
func normalizeMathToLaTeX(text string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	// Preserve trailing equation number as \tag{...} when present.
	var eqTag string
	if m := reTrailingEqNum.FindStringSubmatchIndex(s); len(m) >= 4 {
		rawNum := strings.Trim(s[m[2]:m[3]], "()[]")
		if rawNum != "" && len(strings.TrimSpace(s[:m[0]])) > 0 {
			eqTag = rawNum
			s = strings.TrimSpace(s[:m[0]])
		}
	}

	runes := []rune(s)
	var b strings.Builder
	for i := 0; i < len(runes); {
		r := runes[i]
		// Group consecutive Unicode superscripts into ^{...}.
		if ch, ok := unicodeSupMap[r]; ok {
			b.WriteString("^{")
			b.WriteByte(ch)
			i++
			for i < len(runes) {
				if ch2, ok2 := unicodeSupMap[runes[i]]; ok2 {
					b.WriteByte(ch2)
					i++
				} else {
					break
				}
			}
			b.WriteByte('}')
			continue
		}
		// Group consecutive Unicode subscripts into _{...}.
		if ch, ok := unicodeSubMap[r]; ok {
			b.WriteString("_{")
			b.WriteByte(ch)
			i++
			for i < len(runes) {
				if ch2, ok2 := unicodeSubMap[runes[i]]; ok2 {
					b.WriteByte(ch2)
					i++
				} else {
					break
				}
			}
			b.WriteByte('}')
			continue
		}
		// Handle square root √(expr) or √x -> \sqrt{...}.
		if r == '√' {
			b.WriteString(`\sqrt{`)
			i++
			if i < len(runes) && runes[i] == '(' {
				depth := 1
				i++
				for i < len(runes) && depth > 0 {
					if runes[i] == '(' {
						depth++
					} else if runes[i] == ')' {
						depth--
						if depth == 0 {
							i++
							break
						}
					}
					if rep, ok := unicodeToLaTeXMap[runes[i]]; ok {
						b.WriteString(rep)
					} else {
						b.WriteRune(runes[i])
					}
					i++
				}
			} else {
				for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || runes[i] == '.') {
					if rep, ok := unicodeToLaTeXMap[runes[i]]; ok {
						b.WriteString(rep)
					} else {
						b.WriteRune(runes[i])
					}
					i++
				}
			}
			b.WriteByte('}')
			continue
		}
		if rep, ok := unicodeToLaTeXMap[r]; ok {
			b.WriteString(rep)
			i++
			continue
		}
		b.WriteRune(r)
		i++
	}

	out := strings.Join(strings.Fields(b.String()), " ")
	out = strings.ReplaceAll(out, " }", "}")
	out = strings.ReplaceAll(out, " _{", "_{")
	out = strings.ReplaceAll(out, " ^{", "^{")
	if eqTag != "" {
		out += ` \tag{` + eqTag + `}`
	}
	return out
}

func runLocalMathOCR(ctx context.Context, img *image.NRGBA, blk ConvertedBlock, pageW, pageH float64, mathOCRCmd string) (string, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return "", false
	}
	args := splitCommandLine(mathOCRCmd)
	if len(args) == 0 {
		return "", false
	}

	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	sx := float64(w) / pageW
	sy := float64(h) / pageH
	pad := 6
	x0 := max(0, int(math.Floor(blk.X*sx))-pad)
	y0 := max(0, int(math.Floor(blk.Y*sy))-pad)
	x1 := min(w, int(math.Ceil((blk.X+blk.W)*sx))+pad)
	y1 := min(h, int(math.Ceil((blk.Y+blk.H)*sy))+pad)
	if x1 <= x0 || y1 <= y0 {
		return "", false
	}

	crop := image.NewNRGBA(image.Rect(0, 0, x1-x0, y1-y0))
	minXOff := (b.Min.X - img.Rect.Min.X) * 4
	for y := 0; y < y1-y0; y++ {
		so := (b.Min.Y+y0+y-img.Rect.Min.Y)*img.Stride + minXOff + x0*4
		do := y * crop.Stride
		copy(crop.Pix[do:do+(x1-x0)*4], img.Pix[so:so+(x1-x0)*4])
	}

	tmp, err := os.CreateTemp("", "gopdf-math-*.png")
	if err != nil {
		return "", false
	}
	tmpPath := tmp.Name()
	if abs, absErr := filepath.Abs(tmpPath); absErr == nil {
		tmpPath = abs
	}
	defer os.Remove(tmpPath)

	enc := &png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(tmp, crop); err != nil {
		_ = tmp.Close()
		return "", false
	}
	if err := tmp.Close(); err != nil {
		return "", false
	}

	replaced := false
	cmdArgs := make([]string, len(args))
	for i, a := range args {
		if strings.Contains(a, "{image}") {
			cmdArgs[i] = strings.ReplaceAll(a, "{image}", tmpPath)
			replaced = true
		} else {
			cmdArgs[i] = a
		}
	}
	if !replaced {
		cmdArgs = append(cmdArgs, tmpPath)
	}

	runCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, cmdArgs[0], cmdArgs[1:]...)
	cmd.WaitDelay = 2 * time.Second
	stdout := limitedBuffer{limit: maxCLIStdoutBytes}
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil || stdout.overflow {
		return "", false
	}
	res := strings.TrimSpace(stdout.buf.String())
	if res == "" {
		return "", false
	}
	return res, true
}

func splitCommandLine(s string) []string {
	var args []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	hasToken := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' && !inDouble:
			inSingle = !inSingle
			hasToken = true
		case c == '"' && !inSingle:
			inDouble = !inDouble
			hasToken = true
		case (c == ' ' || c == '\t' || c == '\n') && !inSingle && !inDouble:
			if hasToken {
				args = append(args, cur.String())
				cur.Reset()
				hasToken = false
			}
		default:
			cur.WriteByte(c)
			hasToken = true
		}
	}
	if hasToken {
		args = append(args, cur.String())
	}
	return args
}
