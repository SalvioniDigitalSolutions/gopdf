package gopdf

import (
	"image"
	"math"
	"sort"
)

// Pure-Go physical-scan and camera-capture hardening:
//   1. 4-point perspective dewarping (projective homography + page quad detection)
//   2. Flatbed/scanner artifact cleanup (black scan borders, binder punch holes,
//      and book-spine / edge gutter shadow normalization)
//   3. 2-up landscape book spread detection and splitting

// scanCleanupStats summarizes physical scanner artifacts cleaned from a page.
type scanCleanupStats struct {
	BordersCleaned    int
	PunchHolesRemoved int
	GutterShadowFixed bool
}

type physPt struct {
	x, y float64
}

type physLine struct {
	nx, ny, d float64 // Hesse normal form: nx*x + ny*y + d = 0, nx^2 + ny^2 = 1
}

// physSolveLinear8 solves an 8x8 linear system A*x = b via Gaussian elimination
// with partial pivoting. Returns (x, true) on success or (zero, false) if singular.
func physSolveLinear8(a [8][8]float64, b [8]float64) ([8]float64, bool) {
	var x [8]float64
	for col := 0; col < 8; col++ {
		pivotRow := col
		maxAbs := math.Abs(a[col][col])
		for row := col + 1; row < 8; row++ {
			if v := math.Abs(a[row][col]); v > maxAbs {
				maxAbs = v
				pivotRow = row
			}
		}
		if maxAbs < 1e-12 {
			return x, false
		}
		if pivotRow != col {
			a[col], a[pivotRow] = a[pivotRow], a[col]
			b[col], b[pivotRow] = b[pivotRow], b[col]
		}
		piv := a[col][col]
		for row := col + 1; row < 8; row++ {
			factor := a[row][col] / piv
			if factor == 0 {
				continue
			}
			a[row][col] = 0
			for k := col + 1; k < 8; k++ {
				a[row][k] -= factor * a[col][k]
			}
			b[row] -= factor * b[col]
		}
	}
	for row := 7; row >= 0; row-- {
		sum := b[row]
		for k := row + 1; k < 8; k++ {
			sum -= a[row][k] * x[k]
		}
		if math.Abs(a[row][row]) < 1e-12 {
			return x, false
		}
		x[row] = sum / a[row][row]
	}
	return x, true
}

// physComputeHomography solves the exact 3x3 projective homography H (with H[8]=1)
// mapping from[i] -> to[i] for i in 0..3.
func physComputeHomography(from, to [4][2]float64) ([9]float64, bool) {
	var a [8][8]float64
	var b [8]float64
	for i := 0; i < 4; i++ {
		u, v := from[i][0], from[i][1]
		x, y := to[i][0], to[i][1]
		r0 := 2 * i
		r1 := r0 + 1
		a[r0] = [8]float64{u, v, 1, 0, 0, 0, -x * u, -x * v}
		b[r0] = x
		a[r1] = [8]float64{0, 0, 0, u, v, 1, -y * u, -y * v}
		b[r1] = y
	}
	h8, ok := physSolveLinear8(a, b)
	if !ok {
		return [9]float64{}, false
	}
	return [9]float64{
		h8[0], h8[1], h8[2],
		h8[3], h8[4], h8[5],
		h8[6], h8[7], 1.0,
	}, true
}

// physEstimateQuadBackground estimates the dominant paper background inside quad
// (falling back to estimatePaperBackground(src) if few pixels fall inside src).
func physEstimateQuadBackground(src *image.NRGBA, quad [4][2]float64) [3]uint8 {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	if sw <= 0 || sh <= 0 {
		return [3]uint8{255, 255, 255}
	}
	var rs, gs, bs []uint8
	const grid = 16
	for iy := 1; iy < grid; iy++ {
		v := float64(iy) / float64(grid)
		for ix := 1; ix < grid; ix++ {
			u := float64(ix) / float64(grid)
			// Bilinear interior point of the quadrilateral.
			topX := quad[0][0]*(1-u) + quad[1][0]*u
			topY := quad[0][1]*(1-u) + quad[1][1]*u
			botX := quad[3][0]*(1-u) + quad[2][0]*u
			botY := quad[3][1]*(1-u) + quad[2][1]*u
			sx := int(math.Round(topX*(1-v) + botX*v))
			sy := int(math.Round(topY*(1-v) + botY*v))
			if sx < 0 || sy < 0 || sx >= sw || sy >= sh {
				continue
			}
			off := sy*src.Stride + sx*4
			rs = append(rs, src.Pix[off])
			gs = append(gs, src.Pix[off+1])
			bs = append(bs, src.Pix[off+2])
		}
	}
	if len(rs) < 16 {
		return estimatePaperBackground(src)
	}
	return [3]uint8{
		percentileU8(rs, 0.70),
		percentileU8(gs, 0.70),
		percentileU8(bs, 0.70),
	}
}

// applyPerspectiveHomography solves the exact 8x8 projective homography matrix H
// mapping destination (x, y) in [0..dstW-1]x[0..dstH-1] -> source (sx, sy) via
// Gaussian elimination with partial pivoting, and resamples src with bilinear
// interpolation. Out-of-bounds pixels are filled with the estimated paper background.
// quad is ordered [4][2]float64{topLeft, topRight, bottomRight, bottomLeft}.
func applyPerspectiveHomography(src *image.NRGBA, quad [4][2]float64, dstW, dstH int) *image.NRGBA {
	if dstW <= 0 || dstH <= 0 {
		return image.NewNRGBA(image.Rect(0, 0, 0, 0))
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	if src == nil || src.Bounds().Dx() <= 0 || src.Bounds().Dy() <= 0 {
		return dst
	}

	bg := physEstimateQuadBackground(src, quad)
	fillBg := func() *image.NRGBA {
		for y := 0; y < dstH; y++ {
			row := y * dst.Stride
			for x := 0; x < dstW; x++ {
				do := row + x*4
				dst.Pix[do] = bg[0]
				dst.Pix[do+1] = bg[1]
				dst.Pix[do+2] = bg[2]
				dst.Pix[do+3] = 255
			}
		}
		return dst
	}

	// Solve normalized [0,1]x[0,1] -> quad homography first for optimal matrix
	// conditioning, then fold exact destination pixel scaling into H so H maps
	// (x, y) in [0..dstW-1]x[0..dstH-1] directly to source (sx, sy).
	unitCorners := [4][2]float64{
		{0, 0},
		{1, 0},
		{1, 1},
		{0, 1},
	}
	h, ok := physComputeHomography(unitCorners, quad)
	if !ok {
		return fillBg()
	}

	invW := 0.0
	if dstW > 1 {
		invW = 1.0 / float64(dstW-1)
	}
	invH := 0.0
	if dstH > 1 {
		invH = 1.0 / float64(dstH-1)
	}
	h0, h1, h2 := h[0]*invW, h[1]*invH, h[2]
	h3, h4, h5 := h[3]*invW, h[4]*invH, h[5]
	h6, h7 := h[6]*invW, h[7]*invH

	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	maxSX := float64(sw - 1)
	maxSY := float64(sh - 1)
	const eps = 1e-6

	sPix := src.Pix
	sStride := src.Stride
	dPix := dst.Pix
	dStride := dst.Stride

	for y := 0; y < dstH; y++ {
		fy := float64(y)
		numXBase := h1*fy + h2
		numYBase := h4*fy + h5
		denBase := h7*fy + 1.0
		dRow := y * dStride
		for x := 0; x < dstW; x++ {
			fx := float64(x)
			denom := h6*fx + denBase
			do := dRow + x*4
			if math.Abs(denom) < 1e-9 {
				dPix[do] = bg[0]
				dPix[do+1] = bg[1]
				dPix[do+2] = bg[2]
				dPix[do+3] = 255
				continue
			}
			sx := (h0*fx + numXBase) / denom
			sy := (h3*fx + numYBase) / denom
			if sx < -eps || sy < -eps || sx > maxSX+eps || sy > maxSY+eps {
				dPix[do] = bg[0]
				dPix[do+1] = bg[1]
				dPix[do+2] = bg[2]
				dPix[do+3] = 255
				continue
			}
			if sx < 0 {
				sx = 0
			} else if sx > maxSX {
				sx = maxSX
			}
			if sy < 0 {
				sy = 0
			} else if sy > maxSY {
				sy = maxSY
			}

			x0 := int(sx)
			y0 := int(sy)
			x1 := min(x0+1, sw-1)
			y1 := min(y0+1, sh-1)
			wx := sx - float64(x0)
			wy := sy - float64(y0)
			w00 := (1 - wx) * (1 - wy)
			w10 := wx * (1 - wy)
			w01 := (1 - wx) * wy
			w11 := wx * wy

			o00 := y0*sStride + x0*4
			o10 := y0*sStride + x1*4
			o01 := y1*sStride + x0*4
			o11 := y1*sStride + x1*4

			for ch := 0; ch < 3; ch++ {
				v := float64(sPix[o00+ch])*w00 +
					float64(sPix[o10+ch])*w10 +
					float64(sPix[o01+ch])*w01 +
					float64(sPix[o11+ch])*w11
				dPix[do+ch] = clampByte(v)
			}
			dPix[do+3] = 255
		}
	}
	return dst
}

// physCross computes the 2D cross product (a-o) x (b-o).
// In image coordinates (+x right, +y down), > 0 is a visual clockwise turn.
func physCross(o, a, b physPt) float64 {
	return (a.x-o.x)*(b.y-o.y) - (a.y-o.y)*(b.x-o.x)
}

// physConvexHull returns the convex hull of pts in visual clockwise order
// (screen coordinates: +x right, +y down) via Andrew's monotone chain.
func physConvexHull(pts []physPt) []physPt {
	n := len(pts)
	if n < 3 {
		return pts
	}
	sorted := make([]physPt, n)
	copy(sorted, pts)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].x != sorted[j].x {
			return sorted[i].x < sorted[j].x
		}
		return sorted[i].y < sorted[j].y
	})
	// Deduplicate identical points.
	uniq := sorted[:0]
	for _, p := range sorted {
		if len(uniq) == 0 || uniq[len(uniq)-1].x != p.x || uniq[len(uniq)-1].y != p.y {
			uniq = append(uniq, p)
		}
	}
	if len(uniq) < 3 {
		return uniq
	}

	hull := make([]physPt, 0, len(uniq)*2)
	for _, p := range uniq {
		for len(hull) >= 2 && physCross(hull[len(hull)-2], hull[len(hull)-1], p) <= 0 {
			hull = hull[:len(hull)-1]
		}
		hull = append(hull, p)
	}
	lowerLen := len(hull) + 1
	for i := len(uniq) - 2; i >= 0; i-- {
		p := uniq[i]
		for len(hull) >= lowerLen && physCross(hull[len(hull)-2], hull[len(hull)-1], p) <= 0 {
			hull = hull[:len(hull)-1]
		}
		hull = append(hull, p)
	}
	if len(hull) > 1 {
		hull = hull[:len(hull)-1]
	}
	return hull
}

func physPolyArea(pts []physPt) float64 {
	n := len(pts)
	if n < 3 {
		return 0
	}
	var sum float64
	for i := 0; i < n; i++ {
		j := (i + 1) % n
		sum += pts[i].x*pts[j].y - pts[j].x*pts[i].y
	}
	return 0.5 * math.Abs(sum)
}

func physDist(a, b physPt) float64 {
	return math.Hypot(a.x-b.x, a.y-b.y)
}

// physFitLineRobust fits an orthogonal total-least-squares line in Hesse normal
// form with two rounds of MAD-trimmed outlier rejection.
func physFitLineRobust(pts []physPt) (physLine, bool) {
	if len(pts) < 4 {
		return physLine{}, false
	}
	fitOnce := func(subset []physPt) (physLine, bool) {
		n := len(subset)
		if n < 2 {
			return physLine{}, false
		}
		var mx, my float64
		for _, p := range subset {
			mx += p.x
			my += p.y
		}
		invN := 1.0 / float64(n)
		mx *= invN
		my *= invN

		var sxx, syy, sxy float64
		for _, p := range subset {
			dx := p.x - mx
			dy := p.y - my
			sxx += dx * dx
			syy += dy * dy
			sxy += dx * dy
		}
		if sxx+syy < 1e-6 {
			return physLine{}, false
		}
		theta := 0.5 * math.Atan2(2*sxy, sxx-syy)
		nx := -math.Sin(theta)
		ny := math.Cos(theta)
		d := -(nx*mx + ny*my)
		return physLine{nx: nx, ny: ny, d: d}, true
	}

	cur := pts
	line, ok := fitOnce(cur)
	if !ok {
		return physLine{}, false
	}
	dists := make([]float64, len(pts))
	for iter := 0; iter < 2; iter++ {
		for i, p := range pts {
			dists[i] = math.Abs(line.nx*p.x + line.ny*p.y + line.d)
		}
		sortedD := make([]float64, len(dists))
		copy(sortedD, dists)
		sort.Float64s(sortedD)
		med := sortedD[len(sortedD)/2]
		cut := math.Max(1.5, 2.5*med)
		inliers := make([]physPt, 0, len(pts))
		for i, p := range pts {
			if dists[i] <= cut {
				inliers = append(inliers, p)
			}
		}
		if len(inliers) < 4 {
			break
		}
		if next, ok2 := fitOnce(inliers); ok2 {
			line = next
		}
	}
	return line, true
}

func physIntersectLines(l1, l2 physLine) (physPt, bool) {
	det := l1.nx*l2.ny - l1.ny*l2.nx
	if math.Abs(det) < 1e-6 {
		return physPt{}, false
	}
	x := (l1.ny*l2.d - l2.ny*l1.d) / det
	y := (l2.nx*l1.d - l1.nx*l2.d) / det
	return physPt{x: x, y: y}, true
}

// physRefineQuadFromBoundary refines initial corners [TL, TR, BR, BL] by fitting
// robust straight lines to component boundary pixels along the interior span of
// each edge and intersecting adjacent lines.
func physRefineQuadFromBoundary(boundary []physPt, corners [4]physPt, gw, gh int) [4]physPt {
	cur := corners
	maxShift := 0.14 * float64(max(gw, gh))

	for pass := 0; pass < 2; pass++ {
		bandScale := 0.04
		minBand := 10.0
		if pass == 1 {
			bandScale = 0.015
			minBand = 4.0
		}

		// Precompute segment geometry for the 4 edges: 0=Top, 1=Right, 2=Bottom, 3=Left.
		var edgePts [4][]physPt
		var segLen [4]float64
		var ux, uy [4]float64
		for e := 0; e < 4; e++ {
			a := cur[e]
			b := cur[(e+1)%4]
			l := physDist(a, b)
			if l < 8 {
				return cur
			}
			segLen[e] = l
			ux[e] = (b.x - a.x) / l
			uy[e] = (b.y - a.y) / l
		}

		// Assign each boundary pixel to its closest edge when within the middle
		// [0.10..0.90] span and within the perpendicular search band.
		for _, p := range boundary {
			bestE := -1
			bestDist := math.Inf(1)
			for e := 0; e < 4; e++ {
				a := cur[e]
				dx := p.x - a.x
				dy := p.y - a.y
				proj := dx*ux[e] + dy*uy[e]
				t := proj / segLen[e]
				if t < 0.10 || t > 0.90 {
					continue
				}
				perp := math.Abs(dx*uy[e] - dy*ux[e])
				band := math.Max(minBand, bandScale*segLen[e])
				if perp <= band && perp < bestDist {
					bestDist = perp
					bestE = e
				}
			}
			if bestE >= 0 {
				edgePts[bestE] = append(edgePts[bestE], p)
			}
		}

		var lines [4]physLine
		var lineOK [4]bool
		for e := 0; e < 4; e++ {
			lines[e], lineOK[e] = physFitLineRobust(edgePts[e])
		}

		// Corner i is the intersection of edge (i+3)%4 and edge i:
		// TL = Left(3) ∩ Top(0), TR = Top(0) ∩ Right(1),
		// BR = Right(1) ∩ Bottom(2), BL = Bottom(2) ∩ Left(3).
		next := cur
		for i := 0; i < 4; i++ {
			ePrev := (i + 3) % 4
			if !lineOK[ePrev] || !lineOK[i] {
				continue
			}
			pt, ok := physIntersectLines(lines[ePrev], lines[i])
			if !ok {
				continue
			}
			if pt.x < -0.10*float64(gw) || pt.x > 1.10*float64(gw) ||
				pt.y < -0.10*float64(gh) || pt.y > 1.10*float64(gh) {
				continue
			}
			if physDist(pt, corners[i]) > maxShift {
				continue
			}
			next[i] = pt
		}
		cur = next
	}
	return cur
}

// dewarpPerspectivePage detects a photographed document page resting on a darker
// desk/mat background and applies exact 4-point perspective homography dewarping.
// Flat rectangular scans are returned untouched with applied == false.
func dewarpPerspectivePage(img *image.NRGBA) (warped *image.NRGBA, applied bool) {
	if img == nil {
		return img, false
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w < 64 || h < 64 {
		return img, false
	}

	// Downsample huge camera photos onto a fast ~640px working grid while keeping
	// images <= 1279px at exact 1:1 pixel resolution.
	step := max(1, max(w, h)/640)
	gw, gh := w/step, h/step
	if gw < 48 || gh < 48 {
		return img, false
	}

	lum := make([]uint8, gw*gh)
	pix := img.Pix
	stride := img.Stride
	for gy := 0; gy < gh; gy++ {
		sRow := (gy * step) * stride
		lRow := gy * gw
		for gx := 0; gx < gw; gx++ {
			o := sRow + (gx*step)*4
			lum[lRow+gx] = rgbLuminance(pix[o], pix[o+1], pix[o+2])
		}
	}

	// 1. Compare outer border luminance against bright interior luminance.
	bw := max(2, gw/60)
	bh := max(2, gh/60)
	var outerSum int64
	var outerVals []uint8
	for gy := 0; gy < gh; gy++ {
		lRow := gy * gw
		isTopBot := gy < bh || gy >= gh-bh
		for gx := 0; gx < gw; gx++ {
			if !isTopBot && gx >= bw && gx < gw-bw {
				continue
			}
			v := lum[lRow+gx]
			outerSum += int64(v)
			outerVals = append(outerVals, v)
		}
	}
	if len(outerVals) == 0 {
		return img, false
	}
	outerMean := float64(outerSum) / float64(len(outerVals))
	deskLum := float64(medianU8(outerVals))

	ix0, ix1 := gw/4, (3*gw)/4
	iy0, iy1 := gh/4, (3*gh)/4
	var innerSum int64
	innerVals := make([]uint8, 0, (ix1-ix0)*(iy1-iy0))
	for gy := iy0; gy < iy1; gy++ {
		lRow := gy * gw
		for gx := ix0; gx < ix1; gx++ {
			v := lum[lRow+gx]
			innerSum += int64(v)
			innerVals = append(innerVals, v)
		}
	}
	if len(innerVals) == 0 {
		return img, false
	}
	innerMean := float64(innerSum) / float64(len(innerVals))
	paperLum := float64(percentileU8(innerVals, 0.75))

	if innerMean <= outerMean+35.0 || paperLum < deskLum+35.0 || paperLum < 120.0 {
		return img, false
	}

	// 2. Threshold bright page pixels and locate the largest connected component.
	thresh := uint8(clampByte(deskLum + 0.45*(paperLum-deskLum)))
	totalPx := gw * gh
	bright := make([]bool, totalPx)
	brightCount := 0
	for i, v := range lum {
		if v >= thresh {
			bright[i] = true
			brightCount++
		}
	}
	// Quick area sanity check before BFS.
	if brightCount < totalPx/8 || float64(brightCount) > 0.94*float64(totalPx) {
		return img, false
	}

	compID := make([]int32, totalPx)
	queue := make([]int, 0, 1024)
	var bestID int32
	bestCount := 0
	var nextID int32 = 1

	for idx := 0; idx < totalPx; idx++ {
		if !bright[idx] || compID[idx] != 0 {
			continue
		}
		id := nextID
		nextID++
		compID[idx] = id
		queue = append(queue[:0], idx)
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			cx, cy := cur%gw, cur/gw
			if cx > 0 && bright[cur-1] && compID[cur-1] == 0 {
				compID[cur-1] = id
				queue = append(queue, cur-1)
			}
			if cx+1 < gw && bright[cur+1] && compID[cur+1] == 0 {
				compID[cur+1] = id
				queue = append(queue, cur+1)
			}
			if cy > 0 && bright[cur-gw] && compID[cur-gw] == 0 {
				compID[cur-gw] = id
				queue = append(queue, cur-gw)
			}
			if cy+1 < gh && bright[cur+gw] && compID[cur+gw] == 0 {
				compID[cur+gw] = id
				queue = append(queue, cur+gw)
			}
		}
		if len(queue) > bestCount {
			bestCount = len(queue)
			bestID = id
		}
	}
	if bestID == 0 || bestCount < totalPx/8 {
		return img, false
	}

	// Collect component boundary pixels for convex hull & edge line refinement.
	boundary := make([]physPt, 0, 2*(gw+gh))
	for gy := 0; gy < gh; gy++ {
		row := gy * gw
		for gx := 0; gx < gw; gx++ {
			idx := row + gx
			if compID[idx] != bestID {
				continue
			}
			if gx == 0 || gx == gw-1 || gy == 0 || gy == gh-1 ||
				compID[idx-1] != bestID || compID[idx+1] != bestID ||
				compID[idx-gw] != bestID || compID[idx+gw] != bestID {
				boundary = append(boundary, physPt{x: float64(gx), y: float64(gy)})
			}
		}
	}
	if len(boundary) < 16 {
		return img, false
	}

	hull := physConvexHull(boundary)
	if len(hull) < 4 {
		return img, false
	}
	hullArea := physPolyArea(hull)
	gridArea := float64(gw * gh)
	if hullArea < 0.25*gridArea || hullArea > 0.92*gridArea {
		return img, false
	}
	// Reject hollow/ring-like bright frames on a dark background.
	if float64(bestCount) < 0.40*hullArea {
		return img, false
	}

	// 3. Fit 4 ordered corner vertices [TL, TR, BR, BL] via extremal x+y, x-y,
	//    then refine along the 4 straight edges via robust line intersections.
	tl, tr, br, bl := hull[0], hull[0], hull[0], hull[0]
	minSum, maxSum := hull[0].x+hull[0].y, hull[0].x+hull[0].y
	minDiff, maxDiff := hull[0].x-hull[0].y, hull[0].x-hull[0].y
	for _, p := range hull[1:] {
		s := p.x + p.y
		d := p.x - p.y
		if s < minSum {
			minSum = s
			tl = p
		}
		if s > maxSum {
			maxSum = s
			br = p
		}
		if d > maxDiff {
			maxDiff = d
			tr = p
		}
		if d < minDiff {
			minDiff = d
			bl = p
		}
	}

	initCorners := [4]physPt{tl, tr, br, bl}
	refined := physRefineQuadFromBoundary(boundary, initCorners, gw, gh)

	// Scale corners back to full-resolution pixel coordinates.
	var quad [4][2]float64
	var qPts [4]physPt
	offset := 0.5 * float64(step-1)
	for i := 0; i < 4; i++ {
		fx := refined[i].x*float64(step) + offset
		fy := refined[i].y*float64(step) + offset
		if fx < 0 {
			fx = 0
		} else if fx > float64(w-1) {
			fx = float64(w - 1)
		}
		if fy < 0 {
			fy = 0
		} else if fy > float64(h-1) {
			fy = float64(h - 1)
		}
		quad[i] = [2]float64{fx, fy}
		qPts[i] = physPt{x: fx, y: fy}
	}

	// 4. Validate strict convexity, interior angles, and quad area >= 25%.
	for i := 0; i < 4; i++ {
		a := qPts[i]
		b := qPts[(i+1)%4]
		c := qPts[(i+2)%4]
		if physCross(a, b, c) <= 0 {
			return img, false
		}
		// Check interior angle at b between (a-b) and (c-b).
		v1x, v1y := a.x-b.x, a.y-b.y
		v2x, v2y := c.x-b.x, c.y-b.y
		l1 := math.Hypot(v1x, v1y)
		l2 := math.Hypot(v2x, v2y)
		if l1 < 16 || l2 < 16 {
			return img, false
		}
		cosAng := (v1x*v2x + v1y*v2y) / (l1 * l2)
		if cosAng < -1 {
			cosAng = -1
		} else if cosAng > 1 {
			cosAng = 1
		}
		angDeg := math.Acos(cosAng) * 180.0 / math.Pi
		if angDeg < 35.0 || angDeg > 145.0 {
			return img, false
		}
	}

	quadArea := physPolyArea(qPts[:])
	imgArea := float64(w * h)
	if quadArea < 0.25*imgArea || quadArea > 0.94*imgArea {
		return img, false
	}

	// 5. Safety guard: ONLY dewarp genuinely trapezoidal/angled quads.
	topLen := physDist(qPts[0], qPts[1])
	rightLen := physDist(qPts[1], qPts[2])
	botLen := physDist(qPts[3], qPts[2])
	leftLen := physDist(qPts[0], qPts[3])

	horizAsym := math.Abs(topLen-botLen) / float64(w)
	vertAsym := math.Abs(leftLen-rightLen) / float64(h)

	minX, maxX := qPts[0].x, qPts[0].x
	minY, maxY := qPts[0].y, qPts[0].y
	for i := 1; i < 4; i++ {
		if qPts[i].x < minX {
			minX = qPts[i].x
		}
		if qPts[i].x > maxX {
			maxX = qPts[i].x
		}
		if qPts[i].y < minY {
			minY = qPts[i].y
		}
		if qPts[i].y > maxY {
			maxY = qPts[i].y
		}
	}
	maxDX := max(
		max(math.Abs(qPts[0].x-minX), math.Abs(qPts[3].x-minX)),
		max(math.Abs(qPts[1].x-maxX), math.Abs(qPts[2].x-maxX)),
	) / float64(w)
	maxDY := max(
		max(math.Abs(qPts[0].y-minY), math.Abs(qPts[1].y-minY)),
		max(math.Abs(qPts[3].y-maxY), math.Abs(qPts[2].y-maxY)),
	) / float64(h)

	topTilt := math.Abs(math.Atan2(qPts[1].y-qPts[0].y, qPts[1].x-qPts[0].x)) * 180.0 / math.Pi
	botTilt := math.Abs(math.Atan2(qPts[2].y-qPts[3].y, qPts[2].x-qPts[3].x)) * 180.0 / math.Pi
	leftTilt := math.Abs(math.Atan2(qPts[3].x-qPts[0].x, qPts[3].y-qPts[0].y)) * 180.0 / math.Pi
	rightTilt := math.Abs(math.Atan2(qPts[2].x-qPts[1].x, qPts[2].y-qPts[1].y)) * 180.0 / math.Pi
	maxTilt := max(max(topTilt, botTilt), max(leftTilt, rightTilt))

	maxAngleDev := 0.0
	for i := 0; i < 4; i++ {
		a := qPts[(i+3)%4]
		b := qPts[i]
		c := qPts[(i+1)%4]
		v1x, v1y := a.x-b.x, a.y-b.y
		v2x, v2y := c.x-b.x, c.y-b.y
		cosAng := (v1x*v2x + v1y*v2y) / (math.Hypot(v1x, v1y) * math.Hypot(v2x, v2y))
		if cosAng < -1 {
			cosAng = -1
		} else if cosAng > 1 {
			cosAng = 1
		}
		dev := math.Abs(math.Acos(cosAng)*180.0/math.Pi - 90.0)
		if dev > maxAngleDev {
			maxAngleDev = dev
		}
	}

	hasPerspective := horizAsym >= 0.025 || vertAsym >= 0.025 ||
		maxDX >= 0.025 || maxDY >= 0.025 ||
		maxTilt >= 2.0 || maxAngleDev >= 2.0
	if !hasPerspective {
		return img, false
	}

	// 6. Compute output dimensions from average top/bottom width and left/right height.
	dstW := int(math.Round(0.5 * (topLen + botLen)))
	dstH := int(math.Round(0.5 * (leftLen + rightLen)))
	if dstW < 32 || dstH < 32 {
		return img, false
	}
	maxOut := max(w, h) * 2
	if dstW > maxOut {
		dstW = maxOut
	}
	if dstH > maxOut {
		dstH = maxOut
	}

	return applyPerspectiveHomography(img, quad, dstW, dstH), true
}

// cleanScannerArtifacts removes common physical flatbed/sheet-fed scanner
// artifacts from a cloned copy of img (never mutating img in-place):
//   - Solid black flatbed outer scan borders touching the 0..7% outer strips
//   - Isolated 2-hole / 3-hole binder punch marks in the left/right 10% margins
//   - Smooth gradual book-spine / edge gutter shadow gradients
//
// Dark-mode slides (rgbLuminance(bg) < 120) are returned completely untouched.
func cleanScannerArtifacts(img *image.NRGBA, bg [3]uint8) (cleaned *image.NRGBA, stats scanCleanupStats) {
	if img == nil {
		return image.NewNRGBA(image.Rect(0, 0, 0, 0)), stats
	}
	dst := cloneNRGBA(img)
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	if w < 32 || h < 32 {
		return dst, stats
	}
	bgLum := int(rgbLuminance(bg[0], bg[1], bg[2]))
	if bgLum < 120 {
		return dst, stats
	}

	stats.BordersCleaned = physCleanFlatbedBorders(dst, bg, bgLum)
	stats.GutterShadowFixed = physFixGutterShadows(dst, bg, bgLum)
	stats.PunchHolesRemoved = physRemovePunchHoles(dst, bg, bgLum)
	return dst, stats
}

// physCleanFlatbedBorders detects solid dark scan borders (>70% dark pixels,
// lum < 80) strictly touching the outer 0..7% strip along top, bottom, left,
// or right edges, and replaces only contiguous dark edge pixels with bg.
func physCleanFlatbedBorders(img *image.NRGBA, bg [3]uint8, bgLum int) int {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	pix := img.Pix
	stride := img.Stride

	// Snapshot luminance before modifying any side so detection on all 4 edges
	// is symmetric and unaffected by earlier border cleanup.
	origLum := make([]uint8, w*h)
	for y := 0; y < h; y++ {
		sRow := y * stride
		lRow := y * w
		for x := 0; x < w; x++ {
			o := sRow + x*4
			origLum[lRow+x] = rgbLuminance(pix[o], pix[o+1], pix[o+2])
		}
	}

	isBorderDark := func(lum uint8) bool {
		return int(lum) < 80 && bgLum-int(lum) >= 50
	}
	isContiguousDark := func(lum uint8) bool {
		return int(lum) < 110 && bgLum-int(lum) >= 45
	}

	rowDarkFrac := func(y int) float64 {
		row := y * w
		dark := 0
		for x := 0; x < w; x++ {
			if isBorderDark(origLum[row+x]) {
				dark++
			}
		}
		return float64(dark) / float64(w)
	}
	colDarkFrac := func(x int) float64 {
		dark := 0
		for y := 0; y < h; y++ {
			if isBorderDark(origLum[y*w+x]) {
				dark++
			}
		}
		return float64(dark) / float64(h)
	}

	maxBandY := max(2, int(math.Ceil(float64(h)*0.07)))
	maxBandX := max(2, int(math.Ceil(float64(w)*0.07)))

	// Detect contiguous dark band thickness touching each outer edge. If a solid
	// dark band continues past the 7% cap, treat it as a full-bleed dark graphic
	// or cover rather than a flatbed border.
	detectEdge := func(limit, totalDim int, frac func(int) float64, fromEnd bool) int {
		idxAt := func(d int) int {
			if fromEnd {
				return totalDim - 1 - d
			}
			return d
		}
		if frac(idxAt(0)) <= 0.70 {
			return 0
		}
		depth := 0
		for d := 0; d < limit && d < totalDim; d++ {
			if frac(idxAt(d)) > 0.70 {
				depth = d + 1
			} else {
				break
			}
		}
		// Ensure dark band ends cleanly near/within 7% (allow up to 2px AA slack).
		if depth == limit {
			stillDark := true
			for extra := 0; extra < 3 && limit+extra < totalDim; extra++ {
				if frac(idxAt(limit+extra)) <= 0.70 {
					stillDark = false
					break
				}
			}
			if stillDark {
				return 0
			}
		}
		return depth
	}

	topDepth := detectEdge(maxBandY, h, rowDarkFrac, false)
	botDepth := detectEdge(maxBandY, h, rowDarkFrac, true)
	leftDepth := detectEdge(maxBandX, w, colDarkFrac, false)
	rightDepth := detectEdge(maxBandX, w, colDarkFrac, true)

	setBg := func(x, y int) {
		o := y*stride + x*4
		pix[o] = bg[0]
		pix[o+1] = bg[1]
		pix[o+2] = bg[2]
		pix[o+3] = 255
	}

	cleaned := 0
	// Clean Top border.
	if topDepth > 0 {
		maxWalk := min(h, topDepth+2)
		replaced := 0
		for x := 0; x < w; x++ {
			if !isContiguousDark(origLum[x]) {
				continue
			}
			y := 0
			for y < maxWalk && isContiguousDark(origLum[y*w+x]) {
				setBg(x, y)
				replaced++
				y++
			}
			// Clean 1px anti-aliased fringe only if immediately followed by clean paper.
			if y < maxWalk && y+1 < h && int(origLum[y*w+x]) < bgLum-20 && int(origLum[(y+1)*w+x]) >= bgLum-25 {
				setBg(x, y)
			}
		}
		if replaced > 0 {
			cleaned++
		}
	}

	// Clean Bottom border.
	if botDepth > 0 {
		maxWalk := min(h, botDepth+2)
		replaced := 0
		for x := 0; x < w; x++ {
			if !isContiguousDark(origLum[(h-1)*w+x]) {
				continue
			}
			d := 0
			for d < maxWalk && isContiguousDark(origLum[(h-1-d)*w+x]) {
				setBg(x, h-1-d)
				replaced++
				d++
			}
			y := h - 1 - d
			if d < maxWalk && y > 0 && int(origLum[y*w+x]) < bgLum-20 && int(origLum[(y-1)*w+x]) >= bgLum-25 {
				setBg(x, y)
			}
		}
		if replaced > 0 {
			cleaned++
		}
	}

	// Clean Left border.
	if leftDepth > 0 {
		maxWalk := min(w, leftDepth+2)
		replaced := 0
		for y := 0; y < h; y++ {
			row := y * w
			if !isContiguousDark(origLum[row]) {
				continue
			}
			x := 0
			for x < maxWalk && isContiguousDark(origLum[row+x]) {
				setBg(x, y)
				replaced++
				x++
			}
			if x < maxWalk && x+1 < w && int(origLum[row+x]) < bgLum-20 && int(origLum[row+x+1]) >= bgLum-25 {
				setBg(x, y)
			}
		}
		if replaced > 0 {
			cleaned++
		}
	}

	// Clean Right border.
	if rightDepth > 0 {
		maxWalk := min(w, rightDepth+2)
		replaced := 0
		for y := 0; y < h; y++ {
			row := y * w
			if !isContiguousDark(origLum[row+w-1]) {
				continue
			}
			d := 0
			for d < maxWalk && isContiguousDark(origLum[row+w-1-d]) {
				setBg(w-1-d, y)
				replaced++
				d++
			}
			x := w - 1 - d
			if d < maxWalk && x > 0 && int(origLum[row+x]) < bgLum-20 && int(origLum[row+x-1]) >= bgLum-25 {
				setBg(x, y)
			}
		}
		if replaced > 0 {
			cleaned++
		}
	}

	return cleaned
}

// physRemovePunchHoles finds isolated 2-hole / 3-hole binder punch marks in the
// left [0..10%*w] and right [90%*w..w] margin strips and replaces them smoothly
// with bg.
func physRemovePunchHoles(img *image.NRGBA, bg [3]uint8, bgLum int) int {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	pix := img.Pix
	stride := img.Stride

	darkThresh := min(155, bgLum-45)
	if darkThresh < 40 {
		return 0
	}

	leftMargin := int(math.Ceil(float64(w) * 0.10))
	rightMargin := int(math.Floor(float64(w) * 0.90))
	if leftMargin < 12 || w-rightMargin < 12 {
		return 0
	}

	// Scan slightly beyond the 10% margin so components touching body text grow
	// to their true size and fail size/isolation filters instead of being clipped.
	leftZoneEnd := min(w, leftMargin+80)
	rightZoneStart := max(0, rightMargin-80)

	type stripSpec struct {
		x0, x1 int
		isLeft bool
	}
	strips := []stripSpec{
		{x0: 0, x1: leftZoneEnd, isLeft: true},
		{x0: rightZoneStart, x1: w, isLeft: false},
	}

	lumAt := func(x, y int) uint8 {
		o := y*stride + x*4
		return rgbLuminance(pix[o], pix[o+1], pix[o+2])
	}
	chromaAt := func(x, y int) int {
		o := y*stride + x*4
		r, g, b := int(pix[o]), int(pix[o+1]), int(pix[o+2])
		return max(r, max(g, b)) - min(r, min(g, b))
	}

	removed := 0
	for _, st := range strips {
		sw := st.x1 - st.x0
		if sw < 12 {
			continue
		}
		vis := make([]bool, sw*h)
		queue := make([]int, 0, 512)

		for sy := 0; sy < h; sy++ {
			for sx := 0; sx < sw; sx++ {
				gx := st.x0 + sx
				// Seed only inside the actual 10% outer margin strip.
				if st.isLeft && gx >= leftMargin {
					continue
				}
				if !st.isLeft && gx < rightMargin {
					continue
				}
				startIdx := sy*sw + sx
				if vis[startIdx] || int(lumAt(gx, sy)) >= darkThresh {
					continue
				}

				vis[startIdx] = true
				queue = append(queue[:0], startIdx)
				minX, maxX := gx, gx
				minY, maxY := sy, sy
				chromaSum := 0
				hitZoneBoundary := false

				for head := 0; head < len(queue); head++ {
					cur := queue[head]
					lx, ly := cur%sw, cur/sw
					px := st.x0 + lx
					if px < minX {
						minX = px
					}
					if px > maxX {
						maxX = px
					}
					if ly < minY {
						minY = ly
					}
					if ly > maxY {
						maxY = ly
					}
					chromaSum += chromaAt(px, ly)
					if (st.isLeft && lx == sw-1 && st.x1 < w) || (!st.isLeft && lx == 0 && st.x0 > 0) {
						hitZoneBoundary = true
					}
					// 8-connected neighbors keep ring punch marks intact.
					for dy := -1; dy <= 1; dy++ {
						ny := ly + dy
						if ny < 0 || ny >= h {
							continue
						}
						for dx := -1; dx <= 1; dx++ {
							if dx == 0 && dy == 0 {
								continue
							}
							nx := lx + dx
							if nx < 0 || nx >= sw {
								continue
							}
							ni := ny*sw + nx
							if !vis[ni] && int(lumAt(st.x0+nx, ny)) < darkThresh {
								vis[ni] = true
								queue = append(queue, ni)
							}
						}
					}
				}

				if hitZoneBoundary {
					continue
				}
				bw := maxX - minX + 1
				bh := maxY - minY + 1
				if bw < 12 || bw > 72 || bh < 12 || bh > 72 {
					continue
				}
				// Component must stay in the margin strip.
				cx := 0.5 * float64(minX+maxX)
				if st.isLeft {
					if cx > float64(w)*0.10 || maxX > int(math.Ceil(float64(w)*0.115)) {
						continue
					}
				} else {
					if cx < float64(w)*0.90 || minX < int(math.Floor(float64(w)*0.885)) {
						continue
					}
				}

				aspect := float64(bw) / float64(bh)
				if aspect < 0.65 || aspect > 1.55 {
					continue
				}
				fill := float64(len(queue)) / float64(bw*bh)
				if fill < 0.48 || fill > 1.0 {
					continue
				}
				// Reject brightly colored icons/stamps; binder punches are dark gray/black.
				if chromaSum > len(queue)*50 {
					continue
				}

				// Verify clean bright paper halo around the bounding box so bullets
				// or letters touching neighboring text are NEVER removed.
				pad := max(4, min(bw, bh)/3)
				hx0 := max(0, minX-pad)
				hy0 := max(0, minY-pad)
				hx1 := min(w-1, maxX+pad)
				hy1 := min(h-1, maxY+pad)
				haloTotal, haloBright := 0, 0
				paperMinLum := bgLum - 35
				for y := hy0; y <= hy1; y++ {
					for x := hx0; x <= hx1; x++ {
						if x >= minX-1 && x <= maxX+1 && y >= minY-1 && y <= maxY+1 {
							continue
						}
						haloTotal++
						if int(lumAt(x, y)) >= paperMinLum {
							haloBright++
						}
					}
				}
				if haloTotal < 20 || haloBright*100 < haloTotal*92 {
					continue
				}

				// Also verify a clean horizontal gap toward page body text.
				gapW := min(bw, max(8, w/40))
				var gx0, gx1 int
				if st.isLeft {
					gx0 = min(w-1, maxX+2)
					gx1 = min(w-1, maxX+2+gapW)
				} else {
					gx0 = max(0, minX-2-gapW)
					gx1 = max(0, minX-2)
				}
				gapTotal, gapBright := 0, 0
				for y := minY; y <= maxY; y++ {
					for x := gx0; x <= gx1; x++ {
						gapTotal++
						if int(lumAt(x, y)) >= paperMinLum {
							gapBright++
						}
					}
				}
				if gapTotal > 0 && gapBright*100 < gapTotal*95 {
					continue
				}

				// Replace the punch hole (including enclosed ring interior and
				// 1px anti-aliased fringe) smoothly with bg.
				// Mark component pixels in a local bbox grid.
				localW := bw + 4
				localH := bh + 4
				bx0 := minX - 2
				by0 := minY - 2
				inComp := make([]bool, localW*localH)
				for _, idx := range queue {
					lx, ly := idx%sw, idx/sw
					px := st.x0 + lx
					inComp[(ly-by0)*localW+(px-bx0)] = true
				}
				// Flood-fill outside the component inside the padded bbox to find
				// any enclosed hollow interior (for ring punch marks).
				outside := make([]bool, localW*localH)
				fQueue := make([]int, 0, localW*localH)
				enqueueOut := func(lx, ly int) {
					if lx < 0 || ly < 0 || lx >= localW || ly >= localH {
						return
					}
					k := ly*localW + lx
					if !outside[k] && !inComp[k] {
						outside[k] = true
						fQueue = append(fQueue, k)
					}
				}
				for lx := 0; lx < localW; lx++ {
					enqueueOut(lx, 0)
					enqueueOut(lx, localH-1)
				}
				for ly := 0; ly < localH; ly++ {
					enqueueOut(0, ly)
					enqueueOut(localW-1, ly)
				}
				for fh := 0; fh < len(fQueue); fh++ {
					cur := fQueue[fh]
					lx, ly := cur%localW, cur/localW
					enqueueOut(lx-1, ly)
					enqueueOut(lx+1, ly)
					enqueueOut(lx, ly-1)
					enqueueOut(lx, ly+1)
				}

				for ly := 0; ly < localH; ly++ {
					py := by0 + ly
					if py < 0 || py >= h {
						continue
					}
					for lx := 0; lx < localW; lx++ {
						px := bx0 + lx
						if px < 0 || px >= w {
							continue
						}
						k := ly*localW + lx
						if !outside[k] {
							// Inside solid component or enclosed ring interior.
							o := py*stride + px*4
							pix[o] = bg[0]
							pix[o+1] = bg[1]
							pix[o+2] = bg[2]
							pix[o+3] = 255
						} else {
							// Check 1px anti-aliased fringe adjacent to component.
							adj := false
							for dy := -1; dy <= 1 && !adj; dy++ {
								ny := ly + dy
								if ny < 0 || ny >= localH {
									continue
								}
								for dx := -1; dx <= 1; dx++ {
									nx := lx + dx
									if nx >= 0 && nx < localW && inComp[ny*localW+nx] {
										adj = true
										break
									}
								}
							}
							if adj && int(lumAt(px, py)) < bgLum-12 {
								o := py*stride + px*4
								pix[o] = bg[0]
								pix[o+1] = bg[1]
								pix[o+2] = bg[2]
								pix[o+3] = 255
							}
						}
					}
				}
				removed++
			}
		}
	}
	return removed
}

// physFixGutterShadows detects smooth gradual darkening gradients in the left
// 10%, right 10%, or center 8% vertical bands (column background median drops
// by >= 22 luminance levels relative to bg while staying > 60) and gently
// normalizes column background luminance back toward bg while preserving ink contrast.
func physFixGutterShadows(img *image.NRGBA, bg [3]uint8, bgLum int) bool {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w < 64 || h < 64 {
		return false
	}
	pix := img.Pix
	stride := img.Stride
	bgLumF := float64(bgLum)

	y0 := max(0, int(float64(h)*0.05))
	y1 := min(h, int(float64(h)*0.95))
	if y1-y0 < 20 {
		y0, y1 = 0, h
	}
	yStep := max(1, (y1-y0)/180)
	yMid := (y0 + y1) / 2

	// Compute column median luminance across the full sampled height plus top/bottom
	// halves to verify vertical continuity of real gutter shadows.
	colMed := make([]float64, w)
	colMedTop := make([]float64, w)
	colMedBot := make([]float64, w)
	vals := make([]uint8, 0, 200)
	topVals := make([]uint8, 0, 100)
	botVals := make([]uint8, 0, 100)

	for x := 0; x < w; x++ {
		vals = vals[:0]
		topVals = topVals[:0]
		botVals = botVals[:0]
		for y := y0; y < y1; y += yStep {
			o := y*stride + x*4
			l := rgbLuminance(pix[o], pix[o+1], pix[o+2])
			vals = append(vals, l)
			if y < yMid {
				topVals = append(topVals, l)
			} else {
				botVals = append(botVals, l)
			}
		}
		colMed[x] = float64(medianU8(vals))
		colMedTop[x] = float64(medianU8(topVals))
		colMedBot[x] = float64(medianU8(botVals))
	}

	// 3-column light smoothing for gradient & monotonicity analysis.
	smooth := make([]float64, w)
	for x := 0; x < w; x++ {
		xm := max(0, x-1)
		xp := min(w-1, x+1)
		smooth[x] = 0.25*colMed[xm] + 0.50*colMed[x] + 0.25*colMed[xp]
	}

	// checkMonotonicRamp verifies that seq[0..n-1] (ordered from brighter inner
	// side toward darker shadow core) exhibits a gradual monotonic drop of >= 22
	// luminance levels while staying > 60.
	checkMonotonicRamp := func(seq []float64, darkCol int) bool {
		n := len(seq)
		if n < 6 {
			return false
		}
		// Inner reference should sit brighter than the shadow core and close enough
		// to page bg that the band genuinely darkens outward.
		innerRef := seq[0]
		for i := 1; i < min(4, n); i++ {
			if seq[i] > innerRef {
				innerRef = seq[i]
			}
		}

		minVal := seq[0]
		minIdx := 0
		for i := 1; i < n; i++ {
			if seq[i] < minVal {
				minVal = seq[i]
				minIdx = i
			}
		}
		drop := bgLumF - minVal
		if drop < 22.0 || minVal <= 60.0 {
			return false
		}
		if innerRef-minVal < 18.0 || bgLumF-innerRef > 0.65*drop {
			return false
		}
		// Darkest point must be in the outer/core half of the ramp, not at the inner start.
		if minIdx < max(3, n/3) {
			return false
		}
		// Verify vertical continuity across both top and bottom halves of the page.
		if bgLumF-colMedTop[darkCol] < 12.0 || bgLumF-colMedBot[darkCol] < 12.0 ||
			colMedTop[darkCol] <= 50.0 || colMedBot[darkCol] <= 50.0 {
			return false
		}

		// Measure monotonicity, gradualness, and shaded span along 0..minIdx.
		shadedCols := 0
		nonIncSteps := 0
		totalRise := 0.0
		maxDropStep := 0.0
		for i := 0; i <= minIdx; i++ {
			if bgLumF-seq[i] >= 6.0 {
				shadedCols++
			}
			if i > 0 {
				delta := seq[i] - seq[i-1] // negative when darkening
				if delta <= 3.0 {
					nonIncSteps++
				}
				if delta > 0 {
					totalRise += delta
				} else if -delta > maxDropStep {
					maxDropStep = -delta
				}
			}
		}
		if shadedCols < max(5, minIdx/4) {
			return false
		}
		if float64(nonIncSteps) < 0.85*float64(minIdx) {
			return false
		}
		if totalRise > 0.22*drop {
			return false
		}
		// Reject abrupt single-column step edges (solid vertical bars/boxes).
		if maxDropStep > math.Max(18.0, 0.35*drop) {
			return false
		}
		return true
	}

	normalizeRange := make([]bool, w)
	fixed := false

	// 1. Left 10% band: inner (leftW-1) -> outer (0).
	leftW := max(8, int(math.Round(float64(w)*0.10)))
	if leftW < w/2 {
		seq := make([]float64, leftW)
		for i := 0; i < leftW; i++ {
			seq[i] = smooth[leftW-1-i]
		}
		darkCol := 0
		for x := 1; x < leftW; x++ {
			if smooth[x] < smooth[darkCol] {
				darkCol = x
			}
		}
		if checkMonotonicRamp(seq, darkCol) {
			maxExtent := min(w/2, int(math.Round(float64(w)*0.14)))
			for x := 0; x < maxExtent; x++ {
				if bgLumF-smooth[x] >= 3.0 && smooth[x] > 60.0 {
					normalizeRange[x] = true
				} else if x >= leftW {
					break
				}
			}
			fixed = true
		}
	}

	// 2. Right 10% band: inner (w-rightW) -> outer (w-1).
	rightW := max(8, int(math.Round(float64(w)*0.10)))
	if rightW < w/2 {
		start := w - rightW
		seq := make([]float64, rightW)
		for i := 0; i < rightW; i++ {
			seq[i] = smooth[start+i]
		}
		darkCol := w - 1
		for x := start; x < w; x++ {
			if smooth[x] < smooth[darkCol] {
				darkCol = x
			}
		}
		if checkMonotonicRamp(seq, darkCol) {
			minExtent := max(w/2, w-int(math.Round(float64(w)*0.14)))
			for x := w - 1; x >= minExtent; x-- {
				if bgLumF-smooth[x] >= 3.0 && smooth[x] > 60.0 {
					normalizeRange[x] = true
				} else if x < start {
					break
				}
			}
			fixed = true
		}
	}

	// 3. Center 8% band: valley inside [0.46*w .. 0.54*w].
	c0 := int(math.Floor(float64(w) * 0.46))
	c1 := int(math.Ceil(float64(w) * 0.54))
	if c1-c0 >= 8 {
		xMin := c0
		for x := c0 + 1; x <= c1 && x < w; x++ {
			if smooth[x] < smooth[xMin] {
				xMin = x
			}
		}
		// Inspect ramps extending up to 8% of w on each side of the center valley.
		halfSpan := max(6, int(math.Round(float64(w)*0.08)))
		lStart := max(0, xMin-halfSpan)
		rEnd := min(w-1, xMin+halfSpan)
		if xMin-lStart >= 5 && rEnd-xMin >= 5 {
			leftSeq := make([]float64, xMin-lStart+1)
			for i := range leftSeq {
				leftSeq[i] = smooth[lStart+i]
			}
			rightSeq := make([]float64, rEnd-xMin+1)
			for i := range rightSeq {
				rightSeq[i] = smooth[rEnd-i]
			}
			if checkMonotonicRamp(leftSeq, xMin) && checkMonotonicRamp(rightSeq, xMin) {
				for x := xMin; x >= lStart; x-- {
					if bgLumF-smooth[x] >= 3.0 && smooth[x] > 60.0 {
						normalizeRange[x] = true
					} else if x < c0 {
						break
					}
				}
				for x := xMin + 1; x <= rEnd; x++ {
					if bgLumF-smooth[x] >= 3.0 && smooth[x] > 60.0 {
						normalizeRange[x] = true
					} else if x > c1 {
						break
					}
				}
				fixed = true
			}
		}
	}

	if !fixed {
		return false
	}

	// Gently normalize marked columns back toward bg while preserving dark ink contrast.
	for x := 0; x < w; x++ {
		if !normalizeRange[x] {
			continue
		}
		localLum := smooth[x]
		if localLum <= 60.0 || localLum >= bgLumF-2.0 {
			continue
		}
		gain := bgLumF / localLum
		if gain > 3.0 {
			gain = 3.0
		}
		inkCut := localLum * 0.65
		for y := 0; y < h; y++ {
			o := y*stride + x*4
			r, g, b := pix[o], pix[o+1], pix[o+2]
			pLum := 0.299*float64(r) + 0.587*float64(g) + 0.114*float64(b)
			effGain := gain
			if pLum < inkCut && inkCut > 20.0 {
				t := (pLum - 20.0) / (inkCut - 20.0)
				if t < 0 {
					t = 0
				} else if t > 1 {
					t = 1
				}
				effGain = 1.0 + (gain-1.0)*(0.30+0.70*t)
			}
			pix[o] = clampByte(float64(r) * effGain)
			pix[o+1] = clampByte(float64(g) * effGain)
			pix[o+2] = clampByte(float64(b) * effGain)
		}
	}
	return true
}

// physCropNRGBA copies the rectangle [x0, y0) -> [x1, y1) from src into a new
// 0-origin *image.NRGBA.
func physCropNRGBA(src *image.NRGBA, x0, y0, x1, y1 int) *image.NRGBA {
	w := x1 - x0
	h := y1 - y0
	if w <= 0 || h <= 0 {
		return image.NewNRGBA(image.Rect(0, 0, 0, 0))
	}
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	rowBytes := w * 4
	for y := 0; y < h; y++ {
		so := (y0+y)*src.Stride + x0*4
		do := y * dst.Stride
		copy(dst.Pix[do:do+rowBytes], src.Pix[so:so+rowBytes])
	}
	return dst
}

// detectAndSplitBookSpread detects a landscape 2-up book spread (two side-by-side
// pages separated by either a crisp blank white center gutter or a dark vertical
// spine crease bordered by white inner margins) and splits it cleanly into left
// and right page images. Single-page landscape slides/documents with continuous
// text or wide banners crossing the middle are never split.
func detectAndSplitBookSpread(img *image.NRGBA, pageW, pageH float64) (halves []*image.NRGBA, halfW, halfH float64, split bool) {
	if img == nil {
		return nil, pageW, pageH, false
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w <= int(float64(h)*1.15) || w < 200 || h < 150 {
		return nil, pageW, pageH, false
	}

	bg := estimatePaperBackground(img)
	bgLum := int(rgbLuminance(bg[0], bg[1], bg[2]))
	pix := img.Pix
	stride := img.Stride

	// Middle 80% for gutter & ink profile, middle 90% for wide-banner crossing checks.
	y10 := int(math.Round(float64(h) * 0.10))
	y90 := int(math.Round(float64(h) * 0.90))
	y05 := int(math.Round(float64(h) * 0.05))
	y95 := int(math.Round(float64(h) * 0.95))
	midRows := y90 - y10
	wideRows := y95 - y05
	if midRows < 20 || wideRows < 20 {
		return nil, pageW, pageH, false
	}

	const contentDistSq = 45 * 45

	isContent := func(x, y int) bool {
		o := y*stride + x*4
		return colorDistSq(pix[o], pix[o+1], pix[o+2], bg[0], bg[1], bg[2]) >= contentDistSq
	}

	// Precompute per-column statistics across the middle 80% of page height.
	colInkFrac := make([]float64, w)
	colMedLum := make([]uint8, w)
	colDarkFrac := make([]float64, w)
	colMedChroma := make([]uint8, w)

	ySampleStep := max(1, midRows/200)
	lumBuf := make([]uint8, 0, 220)
	chromaBuf := make([]uint8, 0, 220)

	for x := 0; x < w; x++ {
		inkRows := 0
		darkRows := 0
		lumBuf = lumBuf[:0]
		chromaBuf = chromaBuf[:0]
		for y := y10; y < y90; y++ {
			o := y*stride + x*4
			r, g, b := pix[o], pix[o+1], pix[o+2]
			if colorDistSq(r, g, b, bg[0], bg[1], bg[2]) >= contentDistSq {
				inkRows++
			}
			l := rgbLuminance(r, g, b)
			if bgLum-int(l) >= 18 {
				darkRows++
			}
			if (y-y10)%ySampleStep == 0 {
				lumBuf = append(lumBuf, l)
				ch := max(int(r), max(int(g), int(b))) - min(int(r), min(int(g), int(b)))
				chromaBuf = append(chromaBuf, uint8(ch))
			}
		}
		colInkFrac[x] = float64(inkRows) / float64(midRows)
		colDarkFrac[x] = float64(darkRows) / float64(midRows)
		colMedLum[x] = medianU8(lumBuf)
		colMedChroma[x] = medianU8(chromaBuf)
	}

	centerMin := int(math.Floor(float64(w) * 0.43))
	centerMax := int(math.Ceil(float64(w) * 0.57))
	if centerMin < 10 {
		centerMin = 10
	}
	if centerMax >= w-10 {
		centerMax = w - 11
	}

	isBlankCol := func(x int) bool {
		return colInkFrac[x] <= 0.015 && absInt(int(colMedLum[x])-bgLum) <= 20
	}

	// Count rows across middle 90% where content continuously crosses [xa..xb].
	countHorizontalCrossings := func(xa, xb int) int {
		if xa < 0 {
			xa = 0
		}
		if xb >= w {
			xb = w - 1
		}
		span := xb - xa + 1
		if span <= 0 {
			return 0
		}
		crossings := 0
		for y := y05; y < y95; y++ {
			hits := 0
			for x := xa; x <= xb; x++ {
				if isContent(x, y) {
					hits++
				}
			}
			// A continuous text line or banner crossing the column spans most of [xa..xb].
			if hits*10 >= span*6 {
				crossings++
			}
		}
		return crossings
	}

	// Helper verifying substantial & balanced content on both sides of [leftMarginEnd, rightMarginStart].
	hasBalancedHalves := func(leftContentMax, rightContentMin int) bool {
		lx0 := max(0, int(float64(w)*0.03))
		lx1 := leftContentMax
		rx0 := rightContentMin
		rx1 := min(w, int(float64(w)*0.97))
		if lx1-lx0 < w/6 || rx1-rx0 < w/6 {
			return false
		}

		measureHalf := func(x0, x1 int) (inkFrac float64, activeRows int) {
			cols := x1 - x0
			if cols <= 0 {
				return 0, 0
			}
			var fracSum float64
			for x := x0; x < x1; x++ {
				fracSum += colInkFrac[x]
			}
			inkFrac = fracSum / float64(cols)
			for y := y10; y < y90; y++ {
				rowInk := 0
				for x := x0; x < x1; x++ {
					if isContent(x, y) {
						rowInk++
						if rowInk >= 2 {
							activeRows++
							break
						}
					}
				}
			}
			return inkFrac, activeRows
		}

		lFrac, lRows := measureHalf(lx0, lx1)
		rFrac, rRows := measureHalf(rx0, rx1)
		minActive := max(8, h/20)
		if lFrac < 0.005 || rFrac < 0.005 || lRows < minActive || rRows < minActive {
			return false
		}
		ratio := math.Min(lFrac, rFrac) / math.Max(lFrac, rFrac)
		return ratio >= 0.12
	}

	maxCrossings := max(6, int(math.Round(float64(wideRows)*0.025)))
	splitX := -1
	isSpineSplit := false

	// Strategy A: Look first for a dark vertical spine crease / shadow valley in
	// [0.43*w .. 0.57*w] bordered on BOTH sides by clean white inner margins.
	// Checking spine crease first prevents splitting inside one flanking margin
	// when a dark book spine sits in the middle.
	if bgLum >= 120 {
		valleyX := -1
		minValleyLum := bgLum
		for x := centerMin; x <= centerMax; x++ {
			if int(colMedLum[x]) < minValleyLum && colDarkFrac[x] >= 0.55 && int(colMedChroma[x]) < 45 {
				minValleyLum = int(colMedLum[x])
				valleyX = x
			}
		}
		if valleyX >= 0 && bgLum-minValleyLum >= 18 {
			// Trace the dark spine band around valleyX (must be narrow: <= 8% of w).
			spineL := valleyX
			for spineL > 0 && (bgLum-int(colMedLum[spineL-1]) >= 14 || colDarkFrac[spineL-1] >= 0.45) {
				spineL--
				if valleyX-spineL > int(float64(w)*0.06) {
					break
				}
			}
			spineR := valleyX
			for spineR+1 < w && (bgLum-int(colMedLum[spineR+1]) >= 14 || colDarkFrac[spineR+1] >= 0.45) {
				spineR++
				if spineR-valleyX > int(float64(w)*0.06) {
					break
				}
			}
			spineW := spineR - spineL + 1
			if spineW <= max(12, int(math.Ceil(float64(w)*0.08))) {
				// Find clean white inner margins flanking both sides of the spine.
				marginNeed := max(3, int(math.Ceil(float64(w)*0.01)))
				searchPad := max(12, int(math.Round(float64(w)*0.08)))

				findMargin := func(start, dir int) (m0, m1 int, ok bool) {
					runStart := -1
					bestA, bestB := -1, -1
					for step := 1; step <= searchPad; step++ {
						x := start + dir*step
						if x < 0 || x >= w {
							break
						}
						if isBlankCol(x) {
							if runStart < 0 {
								runStart = x
							}
							a, b := min(runStart, x), max(runStart, x)
							if b-a > bestB-bestA {
								bestA, bestB = a, b
							}
						} else if runStart >= 0 {
							break
						}
					}
					if bestA >= 0 && bestB-bestA+1 >= marginNeed {
						return bestA, bestB, true
					}
					return 0, 0, false
				}

				lm0, lm1, okL := findMargin(spineL, -1)
				rm0, rm1, okR := findMargin(spineR, +1)
				if okL && okR {
					// Ensure no continuous wide banner/text crosses both inner margins.
					crossL := countHorizontalCrossings(lm0, lm1)
					crossR := countHorizontalCrossings(rm0, rm1)
					if crossL <= maxCrossings && crossR <= maxCrossings && hasBalancedHalves(lm0, rm1+1) {
						splitX = valleyX
						isSpineSplit = true
					}
				}
			}
		}
	}

	// Strategy B: Look for a crisp vertical blank white gutter (width >= 2% of w)
	// whose center falls in [0.43*w .. 0.57*w].
	if splitX < 0 {
		minGutterW := max(4, int(math.Ceil(float64(w)*0.02)))
		scanL := max(0, int(math.Floor(float64(w)*0.36)))
		scanR := min(w-1, int(math.Ceil(float64(w)*0.64)))

		bestScore := -1.0
		bestCenter := -1
		bestG0, bestG1 := -1, -1

		runStart := -1
		for x := scanL; x <= scanR+1; x++ {
			blank := x <= scanR && isBlankCol(x)
			if blank {
				if runStart < 0 {
					runStart = x
				}
			} else if runStart >= 0 {
				g0, g1 := runStart, x-1
				gw := g1 - g0 + 1
				cx := (g0 + g1) / 2
				if gw >= minGutterW && cx >= centerMin && cx <= centerMax {
					// Prefer wide gutters closest to exact horizontal center.
					distFromMid := math.Abs(float64(cx) - 0.5*float64(w))
					score := float64(gw) - 0.5*distFromMid
					if score > bestScore {
						bestScore = score
						bestCenter = cx
						bestG0, bestG1 = g0, g1
					}
				}
				runStart = -1
			}
		}

		if bestCenter >= 0 {
			// Verify minimal horizontal content crossings across both the gutter
			// center and the central [0.46*w .. 0.54*w] safety band.
			crossSpan := max(3, min((bestG1-bestG0)/2, w/80))
			crossCenter := countHorizontalCrossings(bestCenter-crossSpan, bestCenter+crossSpan)
			// Also verify no wide solid banner spans the center [0.46*w..0.54*w].
			midBandL := int(math.Floor(float64(w) * 0.46))
			midBandR := int(math.Ceil(float64(w) * 0.54))
			crossWide := countHorizontalCrossings(midBandL, midBandR)
			if crossCenter <= maxCrossings && crossWide <= maxCrossings && hasBalancedHalves(bestG0, bestG1+1) {
				splitX = bestCenter
			}
		}
	}

	if splitX < 0 {
		return nil, pageW, pageH, false
	}

	// Trim any thin dark spine strip at the split edge of each half.
	leftEnd := splitX
	rightStart := splitX
	if isSpineSplit {
		maxTrim := max(4, int(math.Round(float64(w)*0.04)))
		for trim := 0; trim < maxTrim && leftEnd > w/4; trim++ {
			x := leftEnd - 1
			if bgLum-int(colMedLum[x]) >= 20 && colDarkFrac[x] >= 0.45 && int(colMedChroma[x]) < 45 {
				leftEnd--
			} else {
				break
			}
		}
		for trim := 0; trim < maxTrim && w-rightStart > w/4; trim++ {
			x := rightStart
			if bgLum-int(colMedLum[x]) >= 20 && colDarkFrac[x] >= 0.45 && int(colMedChroma[x]) < 45 {
				rightStart++
			} else {
				break
			}
		}
	}

	if leftEnd < w/4 || w-rightStart < w/4 {
		return nil, pageW, pageH, false
	}

	left := physCropNRGBA(img, 0, 0, leftEnd, h)
	right := physCropNRGBA(img, rightStart, 0, w, h)
	return []*image.NRGBA{left, right}, pageW / 2.0, pageH, true
}
