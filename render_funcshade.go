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
	dom := [4]float64{0, 1, 0, 1}
	if v := floatArray(rn.r, d["Domain"]); len(v) == 4 &&
		!math.IsNaN(v[0]) && !math.IsInf(v[0], 0) &&
		!math.IsNaN(v[1]) && !math.IsInf(v[1], 0) &&
		!math.IsNaN(v[2]) && !math.IsInf(v[2], 0) &&
		!math.IsNaN(v[3]) && !math.IsInf(v[3], 0) &&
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
	// As many colours along a side as the side has pixels.
	x0, y0 := toDevice.apply(dom[0], dom[2])
	x1, y1 := toDevice.apply(dom[1], dom[2])
	x2, y2 := toDevice.apply(dom[0], dom[3])
	nx := funcShadeCount(math.Hypot(x1-x0, y1-y0))
	ny := funcShadeCount(math.Hypot(x2-x0, y2-y0))

	grid := make([][3]float64, nx*ny)
	in := make([]float64, 2)
	for j := 0; j < ny; j++ {
		in[1] = dom[2] + float64(j)/float64(ny-1)*(dom[3]-dom[2])
		for i := 0; i < nx; i++ {
			in[0] = dom[0] + float64(i)/float64(nx-1)*(dom[1]-dom[0])
			grid[j*nx+i] = space.toRGB(evalFunction(fn, in), [3]float64{0, 0, 0})
		}
	}

	for y := 0; y < rn.h; y++ {
		for x := 0; x < rn.w; x++ {
			alpha := gs.clip.at(x, y) * gs.fillAlpha
			if alpha <= 0 {
				continue
			}
			u, v := inv.apply(float64(x)+0.5, float64(y)+0.5)
			if math.IsNaN(u) || math.IsInf(u, 0) || math.IsNaN(v) || math.IsInf(v, 0) ||
				u < dom[0] || u > dom[1] || v < dom[2] || v > dom[3] {
				continue
			}
			fx := (u - dom[0]) / (dom[1] - dom[0]) * float64(nx-1)
			fy := (v - dom[2]) / (dom[3] - dom[2]) * float64(ny-1)
			if math.IsNaN(fx) || math.IsInf(fx, 0) || math.IsNaN(fy) || math.IsInf(fy, 0) {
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
			rn.blended(x, y, col[0], col[1], col[2], alpha, gs.mode)
		}
	}
	return true
}

func funcShadeCount(pixels float64) int {
	if math.IsNaN(pixels) || pixels <= 0 {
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
