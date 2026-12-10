package gopdf

import (
	"encoding/binary"
	"math"
)

// Active halftone screening for RenderOpts.ApplyHalftones (ISO 32000-1 §10.5,
// ISO 32000-2 §10.6.4 /HTO halftone origin).
//
// Supports Halftone Types 1 (all 21 Table 128 predefined spot functions plus
// custom PDF Function spot functions), 5 (per-colorant dispatch), 6 (8-bit
// threshold array), 10 (angled dual-square threshold array), and 16 (16-bit
// single/dual threshold array).

func (rn *renderer) paintHalftone(path *rasterPath, evenOdd bool, rgb [3]float64, alpha float64, gs *renderState) {
	if alpha <= 0 && (rn.knockoutBase == nil || gs.alphaIsShape) {
		return
	}
	dpi := rn.opts.dpi()
	origin := gs.halftoneOrigin
	clip, mode := gs.clip, gs.mode
	ht := gs.halftone
	limit := rn.paintLimit(clip)
	if !rn.chargePaint(path, limit) {
		return
	}
	fillPathIn(path, rn.w, rn.h, limit, evenOdd, func(y, x0, x1 int, cov []float64) {
		for x := x0; x < x1; x++ {
			c := cov[x]
			if c <= 0 {
				continue
			}
			if c > 1 {
				c = 1
			}
			f, q := rn.shapeOpacity(c, alpha, clip, gs.softMask, gs.alphaIsShape, x, y)
			if f <= 0 || (rn.knockoutBase == nil && q <= 0) {
				continue
			}
			screened := screenHalftoneRGB(rgb, ht, x, y, dpi, origin)
			rn.blended(x, y, screened[0], screened[1], screened[2], f, q, mode)
		}
	})
}

// screenHalftoneRGB quantizes continuous-tone RGB [0,1] into 1-bit-per-channel
// screened output (0 or 255) using ht at device pixel (x, y).
func screenHalftoneRGB(rgb [3]float64, ht *Halftone, x, y int, dpi float64, origin [2]float64) [3]uint8 {
	if ht == nil {
		return [3]uint8{
			uint8(clamp01(rgb[0])*255 + 0.5),
			uint8(clamp01(rgb[1])*255 + 0.5),
			uint8(clamp01(rgb[2])*255 + 0.5),
		}
	}
	if ht.Type == 5 && len(ht.Colorants) > 0 {
		pick := func(names ...string) *Halftone {
			for _, n := range names {
				if sub := ht.Colorants[n]; sub != nil {
					return sub
				}
			}
			return ht.Colorants["Default"]
		}
		// Prefer RGB colorants if declared, otherwise screen CMY separations.
		rHT := pick("Red", "Cyan")
		gHT := pick("Green", "Magenta")
		bHT := pick("Blue", "Yellow")
		var out [3]uint8
		hts := [3]*Halftone{rHT, gHT, bHT}
		for c := 0; c < 3; c++ {
			th := evalHalftoneThreshold(hts[c], x, y, dpi, origin)
			if clamp01(rgb[c]) >= th {
				out[c] = 255
			}
		}
		return out
	}
	th := evalHalftoneThreshold(ht, x, y, dpi, origin)
	var out [3]uint8
	for c := 0; c < 3; c++ {
		if clamp01(rgb[c]) >= th {
			out[c] = 255
		}
	}
	return out
}

// evalHalftoneThreshold returns a threshold in [0, 1] at device pixel (x, y).
func evalHalftoneThreshold(ht *Halftone, x, y int, dpi float64, origin [2]float64) float64 {
	if ht == nil {
		return 0.5
	}
	ox := int(math.Round(origin[0]))
	oy := int(math.Round(origin[1]))
	px := x - ox
	py := y - oy

	switch ht.Type {
	case 1:
		freq := ht.Frequency
		if freq <= 0 {
			freq = 60
		}
		if dpi <= 0 {
			dpi = 150
		}
		// Cell period in pixels: dpi / frequency (in cycles per inch).
		scale := freq / dpi
		rad := ht.Angle * math.Pi / 180.0
		cosA, sinA := math.Cos(rad), math.Sin(rad)
		fx := (float64(px)*cosA + float64(py)*sinA) * scale
		fy := (-float64(px)*sinA + float64(py)*cosA) * scale
		// Map fractional cell position into [-1, 1] x [-1, 1].
		u := (fx-math.Floor(fx))*2.0 - 1.0
		v := (fy-math.Floor(fy))*2.0 - 1.0
		spot := evalSpotFunction(ht, u, v)
		// Spot functions return [-1, 1]; map to [0, 1] threshold.
		return clamp01((spot + 1.0) * 0.5)

	case 5:
		if def := ht.Colorants["Default"]; def != nil {
			return evalHalftoneThreshold(def, x, y, dpi, origin)
		}
		for _, sub := range ht.Colorants {
			if sub != nil {
				return evalHalftoneThreshold(sub, x, y, dpi, origin)
			}
		}
		return 0.5

	case 6:
		n := len(ht.Thresholds)
		if ht.Width <= 0 || ht.Height <= 0 || n == 0 || ht.Width > n || ht.Height > n/ht.Width {
			return 0.5
		}
		ix := posMod(px, ht.Width)
		iy := posMod(py, ht.Height)
		idx := iy*ht.Width + ix
		if idx < 0 || idx >= n {
			return 0.5
		}
		return (float64(ht.Thresholds[idx]) + 0.5) / 256.0

	case 10:
		// ISO 32000-1 §10.5.5.4: two adjacent squares Xsquare x Xsquare and Ysquare x Ysquare.
		xs, ys := ht.XSquare, ht.YSquare
		n := len(ht.Thresholds)
		if xs <= 0 || ys <= 0 || n == 0 || xs > n || xs > n/xs || ys > n || ys > n/ys || xs > math.MaxInt-ys {
			return 0.5
		}
		// Tile period for Type 10 dual square cell.
		period := xs + ys
		tx := posMod(px, period)
		ty := posMod(py, period)
		var idx int
		if tx < xs && ty < xs {
			idx = ty*xs + tx
		} else {
			idx = xs*xs + posMod(ty, ys)*ys + posMod(tx, ys)
		}
		if idx < 0 || idx >= n {
			idx = posMod(idx, n)
		}
		return (float64(ht.Thresholds[idx]) + 0.5) / 256.0

	case 16:
		// ISO 32000-1 §10.5.5.5: 16-bit big-endian threshold array (one or two rectangles).
		maxElems := len(ht.Thresholds) / 2
		if ht.Width <= 0 || ht.Height <= 0 || maxElems == 0 ||
			ht.Width > maxElems || ht.Height > maxElems/ht.Width {
			return 0.5
		}
		rect1Elems := ht.Width * ht.Height
		remElems := maxElems - rect1Elems
		if ht.Width2 > 0 && ht.Height2 > 0 && ht.Width <= math.MaxInt-ht.Width2 &&
			ht.Width2 <= remElems && ht.Height2 <= remElems/ht.Width2 {
			totalW := ht.Width + ht.Width2
			tx := posMod(px, totalW)
			var elem int
			if tx < ht.Width {
				elem = posMod(py, ht.Height)*ht.Width + tx
			} else {
				elem = rect1Elems + posMod(py, ht.Height2)*ht.Width2 + (tx - ht.Width)
			}
			if elem < 0 || elem >= maxElems {
				return 0.5
			}
			val := binary.BigEndian.Uint16(ht.Thresholds[elem*2 : elem*2+2])
			return (float64(val) + 0.5) / 65536.0
		}
		elem := posMod(py, ht.Height)*ht.Width + posMod(px, ht.Width)
		if elem < 0 || elem >= maxElems {
			return 0.5
		}
		val := binary.BigEndian.Uint16(ht.Thresholds[elem*2 : elem*2+2])
		return (float64(val) + 0.5) / 65536.0
	}
	return 0.5
}

func posMod(a, m int) int {
	r := a % m
	if r < 0 {
		r += m
	}
	return r
}

// evalSpotFunction evaluates all 21 ISO 32000-1 Table 128 predefined spot
// functions plus custom PDF Function spot functions on (x, y) in [-1, 1]^2.
func evalSpotFunction(ht *Halftone, x, y float64) float64 {
	if ht.spotFunc != nil {
		out := evalFunction(ht.spotFunc, []float64{x, y})
		if len(out) > 0 {
			return math.Max(-1, math.Min(1, out[0]))
		}
	}
	ax, ay := math.Abs(x), math.Abs(y)
	switch ht.SpotFunction {
	case "InvertedSimpleDot":
		return x*x + y*y - 1
	case "DoubleDot":
		return (math.Sin(x*2*math.Pi) + math.Sin(y*2*math.Pi)) / 2
	case "InvertedDoubleDot":
		return -(math.Sin(x*2*math.Pi) + math.Sin(y*2*math.Pi)) / 2
	case "CosineDot":
		return (math.Cos(x*math.Pi) + math.Cos(y*math.Pi)) / 2
	case "Double":
		return (math.Sin(x*math.Pi) + math.Sin(y*2*math.Pi)) / 2
	case "InvertedDouble":
		return -(math.Sin(x*math.Pi) + math.Sin(y*2*math.Pi)) / 2
	case "Line":
		return -ay
	case "LineX":
		return x
	case "LineY":
		return y
	case "Round":
		if ax+ay <= 1 {
			return 1 - (x*x + y*y)
		}
		return (ax-1)*(ax-1) + (ay-1)*(ay-1) - 1
	case "Ellipse":
		w := (3*ax + 4*ay) - 3
		if w < 0 {
			return 1 - (x*x+(ay/0.75)*(ay/0.75))/4
		}
		if w > 1 {
			return ((1-ax)*(1-ax)+((1-ay)/0.75)*((1-ay)/0.75))/4 - 1
		}
		return 0.5 - w
	case "EllipseA":
		return 1 - (x*x + 0.9*y*y)
	case "InvertedEllipseA":
		return x*x + 0.9*y*y - 1
	case "EllipseB":
		return 1 - math.Sqrt(x*x+0.625*y*y)
	case "EllipseC":
		return 1 - (0.9*x*x + y*y)
	case "InvertedEllipseC":
		return 0.9*x*x + y*y - 1
	case "Square":
		return -math.Max(ax, ay)
	case "Cross":
		return -math.Min(ax, ay)
	case "Rhomboid":
		return (0.9*ax + ay) / 2
	case "Diamond":
		if ax+ay <= 0.75 {
			return 1 - (x*x + y*y)
		}
		if ax+ay <= 1.23 {
			return 1 - (0.85*ax + ay)
		}
		return (ax-1)*(ax-1) + (ay-1)*(ay-1) - 1
	default: // SimpleDot
		return 1 - (x*x + y*y)
	}
}
