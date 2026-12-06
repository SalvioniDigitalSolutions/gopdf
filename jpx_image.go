package gopdf

import (
	"fmt"
	"image"
	"image/color"
	"math"
)

// A decoded JPEG 2000 picture as a PDF image.
//
// The picture comes with its own account of what its components mean,
// and the image dictionary may come with another. Where the dictionary
// names a colour space, that is the one that counts and the file's own
// is passed over — which is the standard's rule, and the reason a
// producer can put the same file under two different spaces. Where it
// names none, the file is believed.

// fromJPX turns decoded components into the image's pixels.
func (im ImageRef) fromJPX(j *jpxImage) (image.Image, error) {
	w, h := j.width, j.height
	n := len(j.planes)
	// A component's samples at eight bits, whatever depth it was coded
	// at and whether or not it was signed.
	at8 := func(c, i int) uint8 {
		v := int64(j.planes[c][i])
		depth := uint(j.depth[c])
		if j.signed[c] {
			v += 1 << (depth - 1)
		}
		top := int64(1)<<depth - 1
		return uint8((v*255 + top/2) / top)
	}

	var out image.Image
	if im.stream != nil && im.stream.dict["ColorSpace"] != nil {
		space, comps, _, err := im.colorSpaceInfo()
		if err != nil {
			return nil, err
		}
		if comps > n {
			return nil, fmt.Errorf("gopdf: JPEG 2000 image has %d components "+
				"where its colour space wants %d", n, comps)
		}
		samples := make([]byte, w*h*comps)
		for c := 0; c < comps; c++ {
			for i := 0; i < w*h; i++ {
				if space == "Indexed" {
					// An index is a number, not a level: it is not scaled.
					samples[i*comps+c] = uint8(j.planes[c][i])
				} else {
					samples[i*comps+c] = at8(c, i)
				}
			}
		}
		as := im
		as.Width, as.Height, as.BitsPerComponent = w, h, 8
		out, err = as.fromSamples(samples)
		if err != nil {
			return nil, err
		}
	} else {
		out = j.own(at8)
	}

	// Opacity carried in the file itself counts only where the image
	// says to use it (ISO 32000-1 §8.9.6.4: 1 = straight alpha, 2 = pre-multiplied).
	if j.alpha >= 0 && j.alpha < n && im.stream != nil {
		if v, _ := toInt(im.r.resolve(im.stream.dict["SMaskInData"])); v > 0 {
			if rgba, ok := out.(*image.NRGBA); ok {
				for i := 0; i < w*h; i++ {
					a := at8(j.alpha, i)
					rgba.Pix[i*4+3] = a
					if v == 2 && a > 0 && a < 255 {
						// Un-premultiply colour channels from white matte.
						af := float64(a) / 255.0
						for c := 0; c < 3; c++ {
							cp := float64(rgba.Pix[i*4+c]) / 255.0
							orig := (cp - (1.0 - af)) / af
							rgba.Pix[i*4+c] = clampByte(orig * 255.0)
						}
					}
				}
			}
		}
	}
	return out, nil
}

// own reads the picture by what its own file says of it.
func (j *jpxImage) own(at8 func(c, i int) uint8) image.Image {
	w, h := j.width, j.height
	out := image.NewNRGBA(image.Rect(0, 0, w, h))

	// A palette turns one component of indices into several of colour.
	if len(j.palette) > 0 && len(j.planes) >= 1 {
		for i := 0; i < w*h; i++ {
			idx := int(j.planes[0][i])
			px := [3]uint8{}
			for c := 0; c < 3; c++ {
				col := min(c, len(j.palette)-1)
				if idx >= 0 && idx < len(j.palette[col]) {
					top := int64(1)<<uint(j.palDepth[col]) - 1
					px[c] = uint8((int64(j.palette[col][idx])*255 + top/2) / top)
				}
			}
			out.SetNRGBA(i%w, i/w, color.NRGBA{px[0], px[1], px[2], 255})
		}
		return out
	}

	colours := len(j.planes)
	if j.alpha >= 0 && j.alpha < len(j.planes) && colours > 1 {
		colours--
	}
	if len(j.icc) > 0 {
		if prof, err := parseICCProfile(j.icc); err == nil && prof.channels <= colours {
			comp := make([]float64, prof.channels)
			for i := 0; i < w*h; i++ {
				for c := 0; c < prof.channels; c++ {
					comp[c] = float64(at8(c, i)) / 255.0
				}
				rgb := prof.toRGB(comp)
				out.SetNRGBA(i%w, i/w, color.NRGBA{
					clampByte(rgb[0] * 255),
					clampByte(rgb[1] * 255),
					clampByte(rgb[2] * 255),
					255,
				})
			}
			return out
		}
	}
	for i := 0; i < w*h; i++ {
		var px color.NRGBA
		switch {
		case colours >= 4 && (j.enumCS == 12 || j.enumCS == 0):
			k := 255 - int(at8(3, i))
			px = color.NRGBA{
				uint8((255 - int(at8(0, i))) * k / 255),
				uint8((255 - int(at8(1, i))) * k / 255),
				uint8((255 - int(at8(2, i))) * k / 255), 255}
		case colours >= 3 && j.enumCS == 11:
			// CMY (ISO/IEC 15444-2 EnumCS 11).
			px = color.NRGBA{255 - at8(0, i), 255 - at8(1, i), 255 - at8(2, i), 255}
		case colours >= 3 && j.enumCS == 14:
			// CIELab (ISO/IEC 15444-2 EnumCS 14, default D50 scaling).
			L := float64(at8(0, i)) * (100.0 / 255.0)
			a := float64(at8(1, i)) - 128.0
			b := float64(at8(2, i)) - 128.0
			rgb := xyzD50ToSRGB(labToXYZ(L, a, b, whiteD50))
			px = color.NRGBA{clampByte(rgb[0] * 255), clampByte(rgb[1] * 255), clampByte(rgb[2] * 255), 255}
		case colours >= 3 && j.enumCS == 18:
			// sYCC: luma and two colour differences about the middle.
			y, cb, cr := float64(at8(0, i)), float64(at8(1, i))-128, float64(at8(2, i))-128
			px = color.NRGBA{
				clampByte(y + 1.402*cr),
				clampByte(y - 0.344136*cb - 0.714136*cr),
				clampByte(y + 1.772*cb), 255}
		case colours >= 3 && j.enumCS == 21:
			// ROMM-RGB / ProPhoto RGB (ISO/IEC 15444-2 EnumCS 21) -> D50 XYZ -> sRGB.
			r := mathPow18(float64(at8(0, i)) / 255.0)
			g := mathPow18(float64(at8(1, i)) / 255.0)
			b := mathPow18(float64(at8(2, i)) / 255.0)
			xyz := [3]float64{
				0.7976749*r + 0.1351917*g + 0.0313534*b,
				0.2880402*r + 0.7118741*g + 0.0000857*b,
				0.0000000*r + 0.0000000*g + 0.8252100*b,
			}
			rgb := xyzD50ToSRGB(xyz)
			px = color.NRGBA{clampByte(rgb[0] * 255), clampByte(rgb[1] * 255), clampByte(rgb[2] * 255), 255}
		case colours >= 3:
			px = color.NRGBA{at8(0, i), at8(1, i), at8(2, i), 255}
		default:
			v := at8(0, i)
			px = color.NRGBA{v, v, v, 255}
		}
		out.SetNRGBA(i%w, i/w, px)
	}
	return out
}

func mathPow18(v float64) float64 {
	if v <= 0 {
		return 0
	}
	if v < 1.0/512.0*16.0 {
		return v / 16.0
	}
	return math.Pow(v, 1.8)
}

func clampByte(v float64) uint8 {
	switch {
	case v <= 0:
		return 0
	case v >= 255:
		return 255
	}
	return uint8(v + 0.5)
}
