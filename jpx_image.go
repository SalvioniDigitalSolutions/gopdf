package gopdf

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"sort"
)

// A decoded JPEG 2000 picture as a PDF image.
//
// The picture comes with its own account of what its components mean,
// and the image dictionary may come with another. Where the dictionary
// names a colour space, that is the one that counts and the file's own
// is passed over — which is the standard's rule, and the reason a
// producer can put the same file under two different spaces. Where it
// names none, the file is believed.

type jpxChannel struct {
	comp   int  // index into j.planes
	palCol int  // index into j.palette, or -1 for direct component
	depth  int  // bit depth in [1, 38]
	signed bool // whether values are signed
}

// expandChannels builds the logical post-pclr/cmap channel table for j.
// When usePalette is false (e.g. PDF /Indexed overrides JP2 palette), direct
// codestream components are returned.
func (j *jpxImage) expandChannels(usePalette bool) []jpxChannel {
	var chans []jpxChannel
	if usePalette && len(j.cmap) > 0 {
		for _, m := range j.cmap {
			if m.comp < 0 || m.comp >= len(j.planes) {
				continue
			}
			if m.mtyp == 1 && len(j.palette) > 0 && m.pcol >= 0 && m.pcol < len(j.palette) {
				chans = append(chans, jpxChannel{
					comp:   m.comp,
					palCol: m.pcol,
					depth:  j.palDepth[m.pcol],
					signed: m.pcol < len(j.palSigned) && j.palSigned[m.pcol],
				})
			} else if m.mtyp == 0 {
				chans = append(chans, jpxChannel{
					comp:   m.comp,
					palCol: -1,
					depth:  j.depth[m.comp],
					signed: j.signed[m.comp],
				})
			}
		}
	} else if usePalette && len(j.palette) > 0 && len(j.planes) >= 1 {
		for col := range j.palette {
			chans = append(chans, jpxChannel{
				comp:   0,
				palCol: col,
				depth:  j.palDepth[col],
				signed: col < len(j.palSigned) && j.palSigned[col],
			})
		}
	}
	if len(chans) == 0 {
		chans = make([]jpxChannel, len(j.planes))
		for c := range j.planes {
			chans[c] = jpxChannel{
				comp:   c,
				palCol: -1,
				depth:  j.depth[c],
				signed: j.signed[c],
			}
		}
	}
	return chans
}

// resolveChannels applies JP2 cdef channel definitions (ISO/IEC 15444-1
// §I.5.3.6) to chans, returning ordered logical colour channel indices and the
// opacity channel index (or -1 if none).
func (j *jpxImage) resolveChannels(chans []jpxChannel) (colours []int, alpha int) {
	n := len(chans)
	alpha = -1
	if n == 0 {
		return nil, -1
	}
	if len(j.cdef) == 0 {
		colours = make([]int, n)
		for i := range colours {
			colours[i] = i
		}
		return colours, -1
	}
	nonColour := make([]bool, n)
	var assoc []jpxCDefEntry
	var unassoc []int
	for _, e := range j.cdef {
		if e.ch < 0 || e.ch >= n {
			continue
		}
		switch e.typ {
		case 0:
			if e.asoc >= 1 && e.asoc < 65535 {
				assoc = append(assoc, e)
			} else {
				unassoc = append(unassoc, e.ch)
			}
		case 1, 2:
			if alpha < 0 {
				alpha = e.ch
			}
			nonColour[e.ch] = true
		default:
			nonColour[e.ch] = true
		}
	}
	sort.Slice(assoc, func(a, b int) bool {
		if assoc[a].asoc != assoc[b].asoc {
			return assoc[a].asoc < assoc[b].asoc
		}
		return assoc[a].ch < assoc[b].ch
	})
	seen := make([]bool, n)
	addColour := func(ch int) {
		if !seen[ch] {
			seen[ch] = true
			colours = append(colours, ch)
		}
	}
	for _, e := range assoc {
		addColour(e.ch)
	}
	for _, ch := range unassoc {
		addColour(ch)
	}
	for ch := 0; ch < n; ch++ {
		if !nonColour[ch] {
			addColour(ch)
		}
	}
	if len(colours) == 0 {
		colours = []int{0}
	}
	return colours, alpha
}

func (j *jpxImage) rawUnsigned(ch jpxChannel, i int) int64 {
	// Past 38 bits (more than any box or marker can declare) the shifts
	// below would overflow.
	if ch.depth <= 0 || ch.depth > 38 {
		return 0
	}
	var v int64
	if ch.palCol >= 0 {
		idx := int(j.planes[ch.comp][i])
		if idx < 0 || idx >= len(j.palette[ch.palCol]) {
			return 0
		}
		v = j.palette[ch.palCol][idx]
	} else {
		v = int64(j.planes[ch.comp][i])
	}
	if ch.signed {
		v += int64(1) << uint(ch.depth-1)
	}
	top := int64(1)<<uint(ch.depth) - 1
	if v < 0 {
		return 0
	}
	if v > top {
		return top
	}
	return v
}

func (j *jpxImage) chanAt8(ch jpxChannel, i int) uint8 {
	if ch.depth <= 0 || ch.depth > 38 {
		return 0
	}
	v := j.rawUnsigned(ch, i)
	top := int64(1)<<uint(ch.depth) - 1
	if top <= 0 {
		return 0
	}
	return uint8((v*255 + top/2) / top)
}

// fromJPX turns decoded components into the image's pixels.
func (im ImageRef) fromJPX(j *jpxImage) (image.Image, error) {
	w, h := j.width, j.height

	var out image.Image
	var chans []jpxChannel
	var colours []int
	alphaChan := -1
	nKeyComps := 0

	if im.stream != nil && im.stream.dict["ColorSpace"] != nil {
		space, comps, _, err := im.colorSpaceInfo()
		if err != nil {
			return nil, err
		}
		chans = j.expandChannels(space != "Indexed")
		colours, alphaChan = j.resolveChannels(chans)
		if comps > len(colours) {
			return nil, fmt.Errorf("gopdf: JPEG 2000 image has %d colour channels "+
				"where its colour space wants %d", len(colours), comps)
		}
		nKeyComps = comps
		as := im
		as.Width, as.Height = w, h
		var samples []byte
		var idxMaxVal float64
		if space == "Indexed" {
			ch := chans[colours[0]]
			if ch.depth > 0 && ch.depth <= 38 {
				idxMaxVal = float64((int64(1) << uint(ch.depth)) - 1)
			}
			if ch.depth <= 8 {
				as.BitsPerComponent = 8
				samples = make([]byte, w*h)
				for i := 0; i < w*h; i++ {
					samples[i] = uint8(j.rawUnsigned(ch, i))
				}
			} else {
				as.BitsPerComponent = 16
				samples = make([]byte, w*h*2)
				for i := 0; i < w*h; i++ {
					v := j.rawUnsigned(ch, i)
					if v > 65535 {
						v = 65535
					}
					samples[2*i] = byte(v >> 8)
					samples[2*i+1] = byte(v)
				}
			}
		} else {
			as.BitsPerComponent = 8
			samples = make([]byte, w*h*comps)
			for c := 0; c < comps; c++ {
				ch := chans[colours[c]]
				for i := 0; i < w*h; i++ {
					samples[i*comps+c] = j.chanAt8(ch, i)
				}
			}
		}
		out, err = as.fromSamplesWithOpts(samples, idxMaxVal, true)
		if err != nil {
			return nil, err
		}
	} else {
		chans = j.expandChannels(true)
		colours, alphaChan = j.resolveChannels(chans)
		nKeyComps = len(colours)
		out = j.ownChannels(chans, colours)
	}

	// Opacity carried in the file itself counts only where the image
	// says to use it (ISO 32000-1 §8.9.6.4: 1 = straight alpha, 2 = pre-multiplied).
	smaskInData := 0
	if im.stream != nil && im.r != nil {
		smaskInData, _ = toInt(im.r.resolve(im.stream.dict["SMaskInData"]))
	}
	if alphaChan >= 0 && alphaChan < len(chans) && smaskInData > 0 {
		if rgba, ok := out.(*image.NRGBA); ok {
			ach := chans[alphaChan]
			for i := 0; i < w*h; i++ {
				a := j.chanAt8(ach, i)
				rgba.Pix[i*4+3] = a
				if smaskInData == 2 && a > 0 && a < 255 {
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
	} else if im.stream != nil && im.r != nil && im.stream.dict["Mask"] != nil && nKeyComps > 0 {
		// ISO 32000-1 §8.9.6.4: colour-key masking applies to raw unmapped
		// channel samples before /Decode and colour-space conversion.
		if bounds := im.colorKeyBounds(nKeyComps); len(bounds) >= 2*nKeyComps {
			if rgba, ok := out.(*image.NRGBA); ok {
				for i := 0; i < w*h; i++ {
					masked := true
					for c := 0; c < nKeyComps; c++ {
						v := j.rawUnsigned(chans[colours[c]], i)
						if v < bounds[2*c] || v > bounds[2*c+1] {
							masked = false
							break
						}
					}
					if masked {
						rgba.Pix[i*4+3] = 0
					}
				}
			}
		}
	}
	return out, nil
}

// own reads the picture by what its own file says of it.
func (j *jpxImage) own(_ func(c, i int) uint8) image.Image {
	chans := j.expandChannels(true)
	colours, _ := j.resolveChannels(chans)
	return j.ownChannels(chans, colours)
}

// ownChannels renders the picture according to its JP2/JPX boxes after
// palette/cmap expansion and cdef channel resolution.
func (j *jpxImage) ownChannels(chans []jpxChannel, colours []int) image.Image {
	w, h := j.width, j.height
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	nc := len(colours)
	if nc == 0 {
		return out
	}
	at8 := func(c, i int) uint8 {
		return j.chanAt8(chans[colours[c]], i)
	}

	if len(j.icc) > 0 {
		if prof, err := parseICCProfile(j.icc); err == nil && prof.channels <= nc {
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
		case nc >= 4 && (j.enumCS == 12 || j.enumCS == 0):
			k := 255 - int(at8(3, i))
			px = color.NRGBA{
				uint8((255 - int(at8(0, i))) * k / 255),
				uint8((255 - int(at8(1, i))) * k / 255),
				uint8((255 - int(at8(2, i))) * k / 255), 255}
		case nc >= 3 && j.enumCS == 11:
			// CMY (ISO/IEC 15444-2 EnumCS 11).
			px = color.NRGBA{255 - at8(0, i), 255 - at8(1, i), 255 - at8(2, i), 255}
		case nc >= 3 && j.enumCS == 14:
			// CIELab (ISO/IEC 15444-2 §M.11.7.4.2 EnumCS 14).
			c0, c1, c2 := chans[colours[0]], chans[colours[1]], chans[colours[2]]
			max0 := float64((int64(1) << uint(c0.depth)) - 1)
			max1 := float64((int64(1) << uint(c1.depth)) - 1)
			max2 := float64((int64(1) << uint(c2.depth)) - 1)
			var L, a, b float64
			var rgb [3]float64
			if j.labEP != nil {
				L = (float64(j.rawUnsigned(c0, i)) - float64(j.labEP.ol)) * float64(j.labEP.rl) / max0
				a = (float64(j.rawUnsigned(c1, i)) - float64(j.labEP.oa)) * float64(j.labEP.ra) / max1
				b = (float64(j.rawUnsigned(c2, i)) - float64(j.labEP.ob)) * float64(j.labEP.rb) / max2
				if j.labEP.il == 0x00443635 { // D65
					rgb = xyzD65ToSRGB(labToXYZ(L, a, b, whiteD65))
				} else {
					rgb = xyzD50ToSRGB(labToXYZ(L, a, b, whiteD50))
				}
			} else {
				// ITU-T T.42 / ISO 15444-2 §M.11.7.4.2 defaults:
				// RL=100, OL=0, Ra=170, Oa=2^(d-1) (128 at 8-bit),
				// Rb=200, Ob=2^(d-2)+2^(d-3) (96 at 8-bit), D50.
				L = float64(j.rawUnsigned(c0, i)) * (100.0 / max0)
				oa := float64(int64(1) << uint(c1.depth-1))
				var ob float64
				if c2.depth >= 3 {
					ob = float64(int64(3) << uint(c2.depth-3))
				} else {
					ob = max2 * (96.0 / 255.0)
				}
				a = (float64(j.rawUnsigned(c1, i)) - oa) * (170.0 / max1)
				b = (float64(j.rawUnsigned(c2, i)) - ob) * (200.0 / max2)
				rgb = xyzD50ToSRGB(labToXYZ(L, a, b, whiteD50))
			}
			px = color.NRGBA{clampByte(rgb[0] * 255), clampByte(rgb[1] * 255), clampByte(rgb[2] * 255), 255}
		case nc >= 3 && j.enumCS == 18:
			// sYCC: luma and two colour differences about the middle.
			y, cb, cr := float64(at8(0, i)), float64(at8(1, i))-128, float64(at8(2, i))-128
			px = color.NRGBA{
				clampByte(y + 1.402*cr),
				clampByte(y - 0.344136*cb - 0.714136*cr),
				clampByte(y + 1.772*cb), 255}
		case nc >= 3 && j.enumCS == 21:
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
		case nc >= 3:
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
	case math.IsNaN(v) || v <= 0:
		return 0
	case v >= 255:
		return 255
	}
	return uint8(v + 0.5)
}
