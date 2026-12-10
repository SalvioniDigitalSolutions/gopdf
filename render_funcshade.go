package gopdf

import "math"

// A function-based shading (ISO 32000-1, 8.7.4.5.2): the colour of every
// point is a function of where the point is. The function is defined
// over a rectangle of its own, the domain, and a matrix lays that
// rectangle onto the page; outside it nothing is painted.

// funcShadeMax bounds the colours asked of the function along each side
// of the domain. Up to that many pixels the shading is drawn a function
// call to the pixel; a larger one is interpolated between them.
const funcShadeMax = 512

// shadeFunction paints a function-based shading, and reports whether it
// could.
func (rn *renderer) shadeFunction(gs *renderState, d Dict, space *colorSpace, fn pdfFunction) bool {
	lim := rn.paintLimit(gs.clip)
	if lim.Empty() {
		return true
	}
	dom := [4]float64{0, 1, 0, 1}
	if v := floatArray(rn.r, d["Domain"]); len(v) == 4 &&
		!math.IsNaN(v[0]) && !math.IsNaN(v[1]) && !math.IsNaN(v[2]) && !math.IsNaN(v[3]) &&
		!math.IsInf(v[0], 0) && !math.IsInf(v[1], 0) && !math.IsInf(v[2], 0) && !math.IsInf(v[3], 0) &&
		v[0] < v[1] && v[2] < v[3] {
		copy(dom[:], v)
	}
	m := matrix{1, 0, 0, 1, 0, 0}
	if v := floatArray(rn.r, d["Matrix"]); len(v) == 6 {
		copy(m[:], v)
	}
	toDevice := m.mul(gs.ctm)
	inv, ok := invert(toDevice)
	if !ok {
		return false
	}

	// Intersect the shading domain with the visible clip rectangle mapped back
	// into domain space so small clips never trigger full-domain sampling.
	corners := [4][2]float64{
		{float64(lim.Min.X), float64(lim.Min.Y)},
		{float64(lim.Max.X), float64(lim.Min.Y)},
		{float64(lim.Max.X), float64(lim.Max.Y)},
		{float64(lim.Min.X), float64(lim.Max.Y)},
	}
	uMin, vMin := math.Inf(1), math.Inf(1)
	uMax, vMax := math.Inf(-1), math.Inf(-1)
	for _, c := range corners {
		u, v := inv.apply(c[0], c[1])
		if !isFinite(u) || !isFinite(v) {
			return false
		}
		if u < uMin {
			uMin = u
		}
		if u > uMax {
			uMax = u
		}
		if v < vMin {
			vMin = v
		}
		if v > vMax {
			vMax = v
		}
	}
	visU0 := math.Max(dom[0], uMin)
	visU1 := math.Min(dom[1], uMax)
	visV0 := math.Max(dom[2], vMin)
	visV1 := math.Min(dom[3], vMax)
	if visU0 > visU1 || visV0 > visV1 || !isFinite(visU0) || !isFinite(visU1) || !isFinite(visV0) || !isFinite(visV1) {
		return true
	}

	x0, y0 := toDevice.apply(visU0, visV0)
	x1, y1 := toDevice.apply(visU1, visV0)
	x2, y2 := toDevice.apply(visU0, visV1)
	nx := funcShadeCount(math.Hypot(x1-x0, y1-y0))
	ny := funcShadeCount(math.Hypot(x2-x0, y2-y0))
	weight := funcEvalWeight(fn)
	limPixels := lim.Dx() * lim.Dy()

	// When the visible clip has no more pixels than the grid (or the clipped
	// domain collapses along an axis), evaluate directly per pixel and charge
	// patternBudget per evaluation.
	if visU0 == visU1 || visV0 == visV1 || limPixels <= nx*ny {
		in := make([]float64, 2)
		for y := lim.Min.Y; y < lim.Max.Y; y++ {
			for x := lim.Min.X; x < lim.Max.X; x++ {
				f, q := rn.shapeOpacity(1, gs.fillAlpha, gs.clip, gs.softMask, gs.alphaIsShape, x, y)
				if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
					continue
				}
				u, v := inv.apply(float64(x)+0.5, float64(y)+0.5)
				if !(u >= dom[0] && u <= dom[1] && v >= dom[2] && v <= dom[3]) {
					continue
				}
				if !rn.chargePattern(weight) {
					return true
				}
				in[0], in[1] = u, v
				rgb := space.toRGB(evalFunction(fn, in), [3]float64{0, 0, 0})
				rn.blended(x, y,
					uint8(clamp01(rgb[0])*255+0.5),
					uint8(clamp01(rgb[1])*255+0.5),
					uint8(clamp01(rgb[2])*255+0.5),
					f, q, gs.mode)
			}
		}
		return true
	}

	// Charge patternBudget for the entire grid before allocating or evaluating.
	if !rn.chargePattern(nx * ny * weight) {
		return true
	}

	grid := make([][3]float64, nx*ny)
	in := make([]float64, 2)
	for j := 0; j < ny; j++ {
		in[1] = visV0 + float64(j)/float64(ny-1)*(visV1-visV0)
		for i := 0; i < nx; i++ {
			in[0] = visU0 + float64(i)/float64(nx-1)*(visU1-visU0)
			grid[j*nx+i] = space.toRGB(evalFunction(fn, in), [3]float64{0, 0, 0})
		}
	}

	uSpan := visU1 - visU0
	vSpan := visV1 - visV0
	for y := lim.Min.Y; y < lim.Max.Y; y++ {
		for x := lim.Min.X; x < lim.Max.X; x++ {
			f, q := rn.shapeOpacity(1, gs.fillAlpha, gs.clip, gs.softMask, gs.alphaIsShape, x, y)
			if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
				continue
			}
			u, v := inv.apply(float64(x)+0.5, float64(y)+0.5)
			if !(u >= dom[0] && u <= dom[1] && v >= dom[2] && v <= dom[3]) {
				continue
			}
			fx := (u - visU0) / uSpan * float64(nx-1)
			fy := (v - visV0) / vSpan * float64(ny-1)
			if math.IsNaN(fx) || math.IsNaN(fy) || math.IsInf(fx, 0) || math.IsInf(fy, 0) {
				continue
			}
			i, j := int(fx), int(fy)
			if i < 0 {
				i = 0
			} else if i > nx-2 {
				i = nx - 2
			}
			if j < 0 {
				j = 0
			} else if j > ny-2 {
				j = ny - 2
			}
			tx, ty := fx-float64(i), fy-float64(j)
			a, b := grid[j*nx+i], grid[j*nx+i+1]
			c, e := grid[(j+1)*nx+i], grid[(j+1)*nx+i+1]
			var col [3]uint8
			for k := 0; k < 3; k++ {
				top := a[k] + tx*(b[k]-a[k])
				bottom := c[k] + tx*(e[k]-c[k])
				col[k] = uint8(clamp01(top+ty*(bottom-top))*255 + 0.5)
			}
			rn.blended(x, y, col[0], col[1], col[2], f, q, gs.mode)
		}
	}
	return true
}

// funcEvalWeight estimates the pattern-budget cost of one pdfFunction call,
// scaling up for Type 4 PostScript calculator programs.
func funcEvalWeight(fn pdfFunction) int {
	switch f := fn.(type) {
	case *calculator:
		n := countCalcSteps(f.prog, 1024)
		if n < 4 {
			return 4
		}
		return n
	case *sideBySide:
		total := 0
		for _, p := range f.parts {
			total += funcEvalWeight(p)
			if total >= 1024 {
				return 1024
			}
		}
		if total < 1 {
			return 1
		}
		return total
	default:
		return 1
	}
}

func countCalcSteps(steps []calcStep, capLimit int) int {
	n := 0
	for _, s := range steps {
		n++
		if n >= capLimit {
			return capLimit
		}
		if len(s.then) > 0 {
			n += countCalcSteps(s.then, capLimit-n)
			if n >= capLimit {
				return capLimit
			}
		}
		if len(s.other) > 0 {
			n += countCalcSteps(s.other, capLimit-n)
			if n >= capLimit {
				return capLimit
			}
		}
	}
	return n
}

func funcShadeCount(pixels float64) int {
	if math.IsNaN(pixels) || pixels <= 1 {
		return 2
	}
	if math.IsInf(pixels, 1) || pixels >= float64(funcShadeMax) {
		return funcShadeMax
	}
	n := int(math.Ceil(pixels)) + 1
	if n < 2 {
		return 2
	}
	if n > funcShadeMax {
		return funcShadeMax
	}
	return n
}
