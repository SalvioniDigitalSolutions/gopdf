package gopdf

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"math/bits"
)

// ============================================================================
// Pure-Go JPEG 2000 (.jp2 / .j2k) Direct Scan Input Decoder
// ============================================================================

// isJPXBytes reports whether data starts with either a bare JPEG 2000
// codestream (SOC 0xFF4F + SIZ 0xFF51) or a JP2 file-format signature box
// (ISO/IEC 15444-1 Annex I.5.1).
func isJPXBytes(data []byte) bool {
	if len(data) >= 4 && data[0] == 0xFF && data[1] == 0x4F && data[2] == 0xFF && data[3] == 0x51 {
		return true
	}
	if len(data) >= 12 &&
		data[0] == 0x00 && data[1] == 0x00 && data[2] == 0x00 && data[3] == 0x0C &&
		data[4] == 'j' && data[5] == 'P' && data[6] == ' ' && data[7] == ' ' &&
		data[8] == 0x0D && data[9] == 0x0A && data[10] == 0x87 && data[11] == 0x0A {
		return true
	}
	return false
}

// jpxScanMeta holds auxiliary JP2 container metadata extracted from jp2h boxes
// (DPI from res/resc/resd and premultiplied-alpha flag from cdef).
type jpxScanMeta struct {
	dpi         float64
	premulAlpha bool
}

// parseJP2ResolutionBox parses a 10-byte JP2 Capture Resolution (resc) or
// Default Display Resolution (resd) box body per ISO/IEC 15444-1 Annex I.5.3.7:
//
//	VRN (uint16), VRD (uint16), HRN (uint16), HRD (uint16), VRE (int8), HRE (int8)
//
// Resolution in pixels per meter is (N / D) * 10^E; DPI is ppm * 0.0254.
func parseJP2ResolutionBox(b []byte) float64 {
	if len(b) < 10 {
		return 0
	}
	vrn := binary.BigEndian.Uint16(b[0:2])
	vrd := binary.BigEndian.Uint16(b[2:4])
	hrn := binary.BigEndian.Uint16(b[4:6])
	hrd := binary.BigEndian.Uint16(b[6:8])
	vre := int(int8(b[8]))
	hre := int(int8(b[9]))

	axisDPI := func(num, den uint16, exp int) float64 {
		if num == 0 || den == 0 || exp < -30 || exp > 30 {
			return 0
		}
		v := (float64(num) / float64(den)) * math.Pow10(exp) * 0.0254
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return 0
		}
		return v
	}

	vDPI := axisDPI(vrn, vrd, vre)
	hDPI := axisDPI(hrn, hrd, hre)
	switch {
	case hDPI > 0 && vDPI > 0:
		return math.Round(((hDPI+vDPI)*0.5)*100) / 100
	case hDPI > 0:
		return math.Round(hDPI*100) / 100
	case vDPI > 0:
		return math.Round(vDPI*100) / 100
	default:
		return 0
	}
}

// extractJP2ScanMeta walks JP2 container boxes (when present) to read DPI from
// the jp2h/res superbox (preferring resc over resd) and inspect cdef for
// premultiplied opacity.
func extractJP2ScanMeta(data []byte) jpxScanMeta {
	var meta jpxScanMeta
	if len(data) < 12 || string(data[4:8]) != "jP  " {
		return meta
	}
	var rescDPI, resdDPI float64
	_ = jpxBoxes(data, func(kind string, body []byte) error {
		if kind != "jp2h" {
			return nil
		}
		_ = jpxBoxes(body, func(hkind string, b []byte) error {
			switch hkind {
			case "res ":
				_ = jpxBoxes(b, func(rkind string, rb []byte) error {
					switch rkind {
					case "resc":
						if rescDPI == 0 {
							rescDPI = parseJP2ResolutionBox(rb)
						}
					case "resd":
						if resdDPI == 0 {
							resdDPI = parseJP2ResolutionBox(rb)
						}
					}
					return nil
				})
			case "cdef":
				if len(b) >= 2 {
					n := int(binary.BigEndian.Uint16(b))
					for i := 0; i < n && 2+6*i+6 <= len(b); i++ {
						typ := binary.BigEndian.Uint16(b[2+6*i+2:])
						if typ == 2 {
							meta.premulAlpha = true
						}
					}
				}
			}
			return nil
		})
		return nil
	})
	if rescDPI > 0 {
		meta.dpi = rescDPI
	} else {
		meta.dpi = resdDPI
	}
	return meta
}

// decodeJPXScanImage decodes a JPEG 2000 (.jp2 or bare .j2k) image into a dense
// 0-origin *image.NRGBA and extracts its DPI from JP2 res/resc/resd boxes when
// available (0 if unset). It supports 1-component gray, 2-component gray+alpha,
// 3-component RGB/sYCC, 4-component RGBA (preserving alpha) and CMYK
// (enumCS==12 or unmarked 4-comp CMYK), palette (pclr/cmap), embedded ICC
// profiles, and signed or multi-bit-depth samples.
func decodeJPXScanImage(data []byte) (*image.NRGBA, float64, error) {
	if len(data) < 4 {
		return nil, 0, errors.New("jpx: data too short")
	}
	j, err := decodeJPX(data)
	if err != nil {
		return nil, 0, fmt.Errorf("jpx decode: %w", err)
	}
	w, h := j.width, j.height
	if w <= 0 || h <= 0 || len(j.planes) == 0 {
		return nil, 0, errors.New("jpx decode: empty image")
	}
	if uint64(w)*uint64(h) > maxExtraRasterPixels {
		return nil, 0, fmt.Errorf("jpx decode: image dimensions %dx%d exceed safety limit", w, h)
	}
	npix := w * h
	for c := range j.planes {
		if len(j.planes[c]) < npix || c >= len(j.depth) || c >= len(j.signed) {
			return nil, 0, errors.New("jpx decode: truncated component plane")
		}
	}

	meta := extractJP2ScanMeta(data)
	out := image.NewNRGBA(image.Rect(0, 0, w, h))

	at8 := func(c, i int) uint8 {
		v := int64(j.planes[c][i])
		depth := uint(j.depth[c])
		if depth == 0 {
			return 0
		}
		if j.signed[c] {
			v += int64(1) << (depth - 1)
		}
		top := (int64(1) << depth) - 1
		if v <= 0 {
			return 0
		}
		if v >= top {
			return 255
		}
		if top == 255 {
			return uint8(v)
		}
		return uint8((v*255 + top/2) / top)
	}

	palSample := func(col, idx int) uint8 {
		if col < 0 || col >= len(j.palette) || col >= len(j.palDepth) {
			return 0
		}
		entries := j.palette[col]
		if idx < 0 || idx >= len(entries) {
			return 0
		}
		depth := uint(j.palDepth[col])
		if depth == 0 || depth > 24 {
			return 0
		}
		top := (int64(1) << depth) - 1
		v := int64(entries[idx])
		if v <= 0 {
			return 0
		}
		if v >= top {
			return 255
		}
		if top == 255 {
			return uint8(v)
		}
		return uint8((v*255 + top/2) / top)
	}

	unpremultiply := func(pix []byte) {
		for o := 0; o < len(pix); o += 4 {
			a := int(pix[o+3])
			if a > 0 && a < 255 {
				for ch := 0; ch < 3; ch++ {
					v := (int(pix[o+ch])*255 + a/2) / a
					if v > 255 {
						v = 255
					}
					pix[o+ch] = uint8(v)
				}
			}
		}
	}

	// Palette-mapped JP2 image (pclr / cmap).
	if len(j.palette) > 0 && len(j.planes) >= 1 {
		rCol, gCol, bCol, aCol := 0, min(1, len(j.palette)-1), min(2, len(j.palette)-1), -1
		if len(j.palMapped) >= 3 {
			if j.palMapped[0] >= 0 && j.palMapped[0] < len(j.palette) {
				rCol = j.palMapped[0]
			}
			if j.palMapped[1] >= 0 && j.palMapped[1] < len(j.palette) {
				gCol = j.palMapped[1]
			}
			if j.palMapped[2] >= 0 && j.palMapped[2] < len(j.palette) {
				bCol = j.palMapped[2]
			}
		}
		if j.alpha >= 0 && j.alpha < len(j.palMapped) && j.palMapped[j.alpha] >= 0 && j.palMapped[j.alpha] < len(j.palette) {
			aCol = j.palMapped[j.alpha]
		} else if len(j.palette) >= 4 && j.alpha == 3 {
			aCol = 3
		}
		alphaPlane := -1
		if aCol < 0 && j.alpha > 0 && j.alpha < len(j.planes) {
			alphaPlane = j.alpha
		}
		for i := 0; i < npix; i++ {
			idx := int(j.planes[0][i])
			o := i * 4
			out.Pix[o] = palSample(rCol, idx)
			out.Pix[o+1] = palSample(gCol, idx)
			out.Pix[o+2] = palSample(bCol, idx)
			switch {
			case aCol >= 0:
				out.Pix[o+3] = palSample(aCol, idx)
			case alphaPlane >= 0:
				out.Pix[o+3] = at8(alphaPlane, i)
			default:
				out.Pix[o+3] = 255
			}
		}
		if meta.premulAlpha && (aCol >= 0 || alphaPlane >= 0) {
			unpremultiply(out.Pix)
		}
		return out, meta.dpi, nil
	}

	// Determine alpha channel (explicit cdef or implicit for sRGB+4 / sYCC+4 / Gray+2)
	// and ordered list of color channels.
	alphaChan := -1
	if j.alpha >= 0 && j.alpha < len(j.planes) {
		alphaChan = j.alpha
	} else {
		switch {
		case len(j.planes) == 4 && (j.enumCS == 16 || j.enumCS == 18):
			alphaChan = 3
		case len(j.planes) == 2 && j.enumCS == 17:
			alphaChan = 1
		}
	}
	colorChans := make([]int, 0, len(j.planes))
	for c := range j.planes {
		if c != alphaChan {
			colorChans = append(colorChans, c)
		}
	}
	if len(colorChans) == 0 {
		colorChans = append(colorChans, 0)
		alphaChan = -1
	}

	// Embedded ICC profile path.
	if len(j.icc) > 0 {
		if prof, iccErr := parseICCProfile(j.icc); iccErr == nil && prof.channels > 0 && prof.channels <= len(colorChans) {
			comp := make([]float64, prof.channels)
			for i := 0; i < npix; i++ {
				for c := 0; c < prof.channels; c++ {
					comp[c] = float64(at8(colorChans[c], i)) / 255.0
				}
				rgb := prof.toRGB(comp)
				a := uint8(255)
				if alphaChan >= 0 {
					a = at8(alphaChan, i)
				}
				o := i * 4
				out.Pix[o] = clampByte(rgb[0] * 255)
				out.Pix[o+1] = clampByte(rgb[1] * 255)
				out.Pix[o+2] = clampByte(rgb[2] * 255)
				out.Pix[o+3] = a
			}
			if meta.premulAlpha && alphaChan >= 0 {
				unpremultiply(out.Pix)
			}
			return out, meta.dpi, nil
		}
	}

	// Standard enumerated / component-count color conversion.
	switch {
	case len(colorChans) >= 4 && (j.enumCS == 12 || j.enumCS == 0):
		// CMYK (enumCS==12 or unmarked 4-component CMYK).
		c0, c1, c2, c3 := colorChans[0], colorChans[1], colorChans[2], colorChans[3]
		for i := 0; i < npix; i++ {
			k := 255 - int(at8(c3, i))
			a := uint8(255)
			if alphaChan >= 0 {
				a = at8(alphaChan, i)
			}
			o := i * 4
			out.Pix[o] = uint8((255 - int(at8(c0, i))) * k / 255)
			out.Pix[o+1] = uint8((255 - int(at8(c1, i))) * k / 255)
			out.Pix[o+2] = uint8((255 - int(at8(c2, i))) * k / 255)
			out.Pix[o+3] = a
		}
	case len(colorChans) >= 3 && j.enumCS == 18:
		// sYCC.
		c0, c1, c2 := colorChans[0], colorChans[1], colorChans[2]
		for i := 0; i < npix; i++ {
			y := float64(at8(c0, i))
			cb := float64(at8(c1, i)) - 128
			cr := float64(at8(c2, i)) - 128
			a := uint8(255)
			if alphaChan >= 0 {
				a = at8(alphaChan, i)
			}
			o := i * 4
			out.Pix[o] = clampByte(y + 1.402*cr)
			out.Pix[o+1] = clampByte(y - 0.344136*cb - 0.714136*cr)
			out.Pix[o+2] = clampByte(y + 1.772*cb)
			out.Pix[o+3] = a
		}
	case len(colorChans) >= 3:
		// RGB (+ optional alpha).
		c0, c1, c2 := colorChans[0], colorChans[1], colorChans[2]
		for i := 0; i < npix; i++ {
			a := uint8(255)
			if alphaChan >= 0 {
				a = at8(alphaChan, i)
			}
			o := i * 4
			out.Pix[o] = at8(c0, i)
			out.Pix[o+1] = at8(c1, i)
			out.Pix[o+2] = at8(c2, i)
			out.Pix[o+3] = a
		}
	default:
		// Grayscale (+ optional alpha).
		c0 := colorChans[0]
		for i := 0; i < npix; i++ {
			v := at8(c0, i)
			a := uint8(255)
			if alphaChan >= 0 {
				a = at8(alphaChan, i)
			}
			o := i * 4
			out.Pix[o] = v
			out.Pix[o+1] = v
			out.Pix[o+2] = v
			out.Pix[o+3] = a
		}
	}

	if meta.premulAlpha && alphaChan >= 0 {
		unpremultiply(out.Pix)
	}
	return out, meta.dpi, nil
}

// ============================================================================
// Pure-Go WebP Container Parser (RIFF/WEBP, VP8L, VP8, VP8X + ALPH)
// ============================================================================

// isWebPBytes reports whether data starts with a RIFF....WEBP header.
func isWebPBytes(data []byte) bool {
	return len(data) >= 12 &&
		data[0] == 'R' && data[1] == 'I' && data[2] == 'F' && data[3] == 'F' &&
		data[8] == 'W' && data[9] == 'E' && data[10] == 'B' && data[11] == 'P'
}

// webpContent is what a WebP file holds: a still image, or the ANMF
// frame chunks of an animation on a canvasW x canvasH canvas.
type webpContent struct {
	img              *image.NRGBA
	animation        [][]byte
	canvasW, canvasH int
}

// maxWebPFrames bounds the frames of an animation, as maxGIFFrames does
// a GIF's: each becomes a page.
const maxWebPFrames = maxGIFFrames

// parseWebP reads a WebP image (RIFF "WEBP" container with VP8L lossless,
// VP8 lossy intra keyframe, or VP8X extended container with optional ALPH
// chunk or animation frames).
func parseWebP(data []byte) (*webpContent, error) {
	still := func(img *image.NRGBA, err error) (*webpContent, error) {
		if err != nil {
			return nil, err
		}
		return &webpContent{img: img}, nil
	}
	if !isWebPBytes(data) {
		return nil, errors.New("webp: invalid RIFF/WEBP header")
	}
	riffSize := uint64(binary.LittleEndian.Uint32(data[4:8]))
	if riffSize < 4 || riffSize+8 > uint64(len(data)) {
		return nil, errors.New("webp: truncated RIFF container")
	}
	end := int(riffSize + 8)
	pos := 12
	if pos+8 > end {
		return nil, errors.New("webp: missing image chunk")
	}

	nextChunk := func() (fourCC string, payload []byte, ok bool, err error) {
		if pos == end {
			return "", nil, false, nil
		}
		if pos+8 > end {
			return "", nil, false, errors.New("webp: truncated chunk header")
		}
		fourCC = string(data[pos : pos+4])
		sz := uint64(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		if uint64(pos)+8+sz > uint64(end) {
			return "", nil, false, fmt.Errorf("webp: truncated %q chunk", fourCC)
		}
		payload = data[pos+8 : pos+8+int(sz)]
		pos += 8 + int(sz)
		if sz&1 != 0 && pos < end {
			pos++
		}
		return fourCC, payload, true, nil
	}

	firstCC, firstPayload, ok, err := nextChunk()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("webp: empty container")
	}

	switch firstCC {
	case "VP8L":
		return still(decodeVP8L(firstPayload))
	case "VP8 ":
		return still(decodeVP8(firstPayload))
	case "VP8X":
		if len(firstPayload) < 10 {
			return nil, errors.New("webp: truncated VP8X chunk")
		}
		canvasW := (int(firstPayload[4]) | int(firstPayload[5])<<8 | int(firstPayload[6])<<16) + 1
		canvasH := (int(firstPayload[7]) | int(firstPayload[8])<<8 | int(firstPayload[9])<<16) + 1
		if canvasW <= 0 || canvasH <= 0 || uint64(canvasW)*uint64(canvasH) > maxExtraRasterPixels {
			return nil, fmt.Errorf("webp: invalid VP8X canvas %dx%d", canvasW, canvasH)
		}

		var alphPayload, vp8lPayload, vp8Payload []byte
		var anmfPayloads [][]byte
		for {
			cc, p, hasMore, cerr := nextChunk()
			if cerr != nil {
				return nil, cerr
			}
			if !hasMore {
				break
			}
			switch cc {
			case "ALPH":
				if alphPayload == nil {
					alphPayload = p
				}
			case "VP8L":
				if vp8lPayload == nil {
					vp8lPayload = p
				}
			case "VP8 ":
				if vp8Payload == nil {
					vp8Payload = p
				}
			case "ANMF":
				if len(anmfPayloads) == maxWebPFrames {
					return nil, fmt.Errorf("webp: more than %d animation frames", maxWebPFrames)
				}
				anmfPayloads = append(anmfPayloads, p)
			}
		}

		if vp8lPayload != nil {
			return still(decodeVP8L(vp8lPayload))
		}
		if vp8Payload != nil {
			img, derr := decodeVP8(vp8Payload)
			if derr != nil {
				return nil, derr
			}
			if alphPayload != nil {
				if err := webpApplyALPH(img, alphPayload); err != nil {
					return nil, err
				}
			}
			return still(img, nil)
		}
		if len(anmfPayloads) > 0 {
			return &webpContent{animation: anmfPayloads, canvasW: canvasW, canvasH: canvasH}, nil
		}
		return nil, errors.New("webp: VP8X container missing VP8/VP8L chunk")
	default:
		return nil, fmt.Errorf("webp: unsupported chunk %q", firstCC)
	}
}

// decodeWebP decodes a WebP image into a dense 0-origin *image.NRGBA:
// an animation's first frame, as it shows on the canvas.
func decodeWebP(data []byte) (*image.NRGBA, error) {
	pages, err := decodeWebPPages(data)
	if err != nil {
		return nil, err
	}
	return pages[0], nil
}

// decodeWebPPages decodes a WebP image into its pages: one for a still
// image, one per frame for an animation. Only an animation's first frame
// was read, as a bare bitstream: a frame smaller than the canvas, or
// drawn at an offset, came out at its own size and position, and the
// other frames were lost. Each frame is now drawn on the canvas at its
// offset, alpha-blended or not as its flags say, and the canvas after it
// is a page; a frame that disposes to the background clears its area
// before the next one (to transparent, as libwebp's decoder does).
func decodeWebPPages(data []byte) ([]*image.NRGBA, error) {
	c, err := parseWebP(data)
	if err != nil {
		return nil, err
	}
	if c.img != nil {
		return []*image.NRGBA{c.img}, nil
	}
	w, h := c.canvasW, c.canvasH
	canvasPix := uint64(w) * uint64(h)
	if uint64(len(c.animation)) > maxExtraRasterPixels/canvasPix {
		return nil, fmt.Errorf("webp: %d frames of %dx%d exceed safety limit", len(c.animation), w, h)
	}
	u24 := func(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }
	canvas := image.NewNRGBA(image.Rect(0, 0, w, h))
	pages := make([]*image.NRGBA, 0, len(c.animation))
	for i, fr := range c.animation {
		if len(fr) < 16 {
			return nil, fmt.Errorf("webp: truncated ANMF frame %d", i+1)
		}
		x0, y0 := 2*u24(fr[0:]), 2*u24(fr[3:])
		fw, fh := u24(fr[6:])+1, u24(fr[9:])+1
		noBlend, dispose := fr[15]&2 != 0, fr[15]&1 != 0
		if x0+fw > w || y0+fh > h {
			return nil, fmt.Errorf("webp: frame %d (%dx%d at %d,%d) lies outside the %dx%d canvas", i+1, fw, fh, x0, y0, w, h)
		}
		img, err := decodeWebPFrame(fr[16:])
		if err != nil {
			return nil, fmt.Errorf("webp: frame %d: %w", i+1, err)
		}
		if b := img.Bounds(); b.Dx() != fw || b.Dy() != fh {
			return nil, fmt.Errorf("webp: frame %d is %dx%d, its header says %dx%d", i+1, b.Dx(), b.Dy(), fw, fh)
		}
		for y := 0; y < fh; y++ {
			src := img.Pix[y*img.Stride : y*img.Stride+fw*4]
			dst := canvas.Pix[(y0+y)*canvas.Stride+x0*4 : (y0+y)*canvas.Stride+(x0+fw)*4]
			if noBlend {
				copy(dst, src)
				continue
			}
			for x := 0; x < len(src); x += 4 {
				blendNRGBAOver(dst[x:x+4:x+4], src[x:x+4:x+4])
			}
		}
		page := image.NewNRGBA(canvas.Rect)
		copy(page.Pix, canvas.Pix)
		pages = append(pages, page)
		if dispose {
			for y := y0; y < y0+fh; y++ {
				clear(canvas.Pix[y*canvas.Stride+x0*4 : y*canvas.Stride+(x0+fw)*4])
			}
		}
	}
	return pages, nil
}

// decodeWebPFrame decodes the image of an ANMF frame: an optional ALPH
// chunk and a VP8 or VP8L bitstream, unknown chunks skipped.
func decodeWebPFrame(sub []byte) (*image.NRGBA, error) {
	var fAlph, fVP8L, fVP8 []byte
	for sp := 0; sp+8 <= len(sub); {
		fcc := string(sub[sp : sp+4])
		fsz := uint64(binary.LittleEndian.Uint32(sub[sp+4 : sp+8]))
		if uint64(sp)+8+fsz > uint64(len(sub)) {
			return nil, errors.New("truncated ANMF subchunk")
		}
		fp := sub[sp+8 : sp+8+int(fsz)]
		sp += 8 + int(fsz)
		if fsz&1 != 0 && sp < len(sub) {
			sp++
		}
		switch fcc {
		case "ALPH":
			fAlph = fp
		case "VP8L":
			fVP8L = fp
		case "VP8 ":
			fVP8 = fp
		}
	}
	if fVP8L != nil {
		return decodeVP8L(fVP8L)
	}
	if fVP8 == nil {
		return nil, errors.New("no VP8/VP8L bitstream")
	}
	img, err := decodeVP8(fVP8)
	if err != nil {
		return nil, err
	}
	if fAlph != nil {
		if err := webpApplyALPH(img, fAlph); err != nil {
			return nil, err
		}
	}
	return img, nil
}

// blendNRGBAOver draws the non-premultiplied pixel src over dst.
func blendNRGBAOver(dst, src []byte) {
	sa := uint32(src[3])
	switch sa {
	case 0:
		return
	case 255:
		copy(dst, src)
		return
	}
	da := uint32(dst[3]) * (255 - sa) / 255
	oa := sa + da
	for k := 0; k < 3; k++ {
		dst[k] = byte((uint32(src[k])*sa + uint32(dst[k])*da + oa/2) / oa)
	}
	dst[3] = byte(oa)
}

// webpApplyALPH decodes a WebP ALPH chunk (uncompressed or VP8L-compressed
// alpha stream + optional Horizontal/Vertical/Gradient unfiltering) and writes
// the resulting alpha channel into img.
func webpApplyALPH(img *image.NRGBA, alph []byte) error {
	if len(alph) < 1 {
		return errors.New("webp: empty ALPH chunk")
	}
	flags := alph[0]
	compression := flags & 0x03
	filter := (flags >> 2) & 0x03
	payload := alph[1:]

	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	npix := w * h
	var raw []byte

	switch compression {
	case 0: // Uncompressed raw alpha bytes
		if len(payload) < npix {
			return errors.New("webp: truncated raw ALPH plane")
		}
		raw = payload[:npix]
	case 1: // Lossless VP8L stream without 5-byte VP8L header; alpha sits in Green channel
		pixels, err := decodeVP8LStream(payload, w, h)
		if err != nil {
			return fmt.Errorf("webp: ALPH VP8L decode: %w", err)
		}
		raw = make([]byte, npix)
		for i, px := range pixels {
			raw[i] = byte((px >> 8) & 0xFF)
		}
	default:
		return fmt.Errorf("webp: unsupported ALPH compression method %d", compression)
	}

	out := make([]byte, npix)
	switch filter {
	case 0: // None
		copy(out, raw)
	case 1: // Horizontal
		for y := 0; y < h; y++ {
			row := y * w
			for x := 0; x < w; x++ {
				var pred byte
				if x > 0 {
					pred = out[row+x-1]
				} else if y > 0 {
					pred = out[row-w]
				}
				out[row+x] = raw[row+x] + pred
			}
		}
	case 2: // Vertical
		for y := 0; y < h; y++ {
			row := y * w
			for x := 0; x < w; x++ {
				var pred byte
				if y > 0 {
					pred = out[row-w+x]
				} else if x > 0 {
					pred = out[x-1]
				}
				out[row+x] = raw[row+x] + pred
			}
		}
	case 3: // Gradient
		for y := 0; y < h; y++ {
			row := y * w
			for x := 0; x < w; x++ {
				var pred int
				switch {
				case x == 0 && y == 0:
					pred = 0
				case y == 0:
					pred = int(out[x-1])
				case x == 0:
					pred = int(out[row-w])
				default:
					pred = int(out[row+x-1]) + int(out[row-w+x]) - int(out[row-w+x-1])
					if pred < 0 {
						pred = 0
					} else if pred > 255 {
						pred = 255
					}
				}
				out[row+x] = raw[row+x] + byte(pred)
			}
		}
	}

	for i := 0; i < npix; i++ {
		img.Pix[i*4+3] = out[i]
	}
	return nil
}

// ============================================================================
// Pure-Go VP8L Lossless Decoder (RFC 9649)
// ============================================================================

const (
	vp8lSignature      = 0x2F
	vp8lNumLiteral     = 256
	vp8lNumLengthCodes = 24
	vp8lNumDistCodes   = 40
	vp8lMaxCodeLen     = 15
	vp8lRootBits       = 8
	vp8lRootMask       = (1 << vp8lRootBits) - 1
	vp8lColorCacheHash = 0x1e35a7bd
)

const (
	vp8lTransformPredictor     = 0
	vp8lTransformColor         = 1
	vp8lTransformSubtractGreen = 2
	vp8lTransformColorIndexing = 3
)

var vp8lCodeLengthCodeOrder = [19]int{
	17, 18, 0, 1, 2, 3, 4, 5, 16, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15,
}

// vp8lDistanceMap is the RFC 9649 §4.2.2 120-entry 2D spatial distance table.
// Each pair {dx, dy} maps to scanline pixel distance dy*width + dx (clamped >= 1).
var vp8lDistanceMap = [120][2]int8{
	{0, 1}, {1, 0}, {1, 1}, {-1, 1}, {0, 2}, {2, 0}, {1, 2}, {-1, 2},
	{2, 1}, {-2, 1}, {2, 2}, {-2, 2}, {0, 3}, {3, 0}, {1, 3}, {-1, 3},
	{3, 1}, {-3, 1}, {2, 3}, {-2, 3}, {3, 2}, {-3, 2}, {0, 4}, {4, 0},
	{1, 4}, {-1, 4}, {4, 1}, {-4, 1}, {3, 3}, {-3, 3}, {2, 4}, {-2, 4},
	{4, 2}, {-4, 2}, {0, 5}, {3, 4}, {-3, 4}, {4, 3}, {-4, 3}, {5, 0},
	{1, 5}, {-1, 5}, {5, 1}, {-5, 1}, {2, 5}, {-2, 5}, {5, 2}, {-5, 2},
	{4, 4}, {-4, 4}, {3, 5}, {-3, 5}, {5, 3}, {-5, 3}, {0, 6}, {6, 0},
	{1, 6}, {-1, 6}, {6, 1}, {-6, 1}, {2, 6}, {-2, 6}, {6, 2}, {-6, 2},
	{4, 5}, {-4, 5}, {5, 4}, {-5, 4}, {3, 6}, {-3, 6}, {6, 3}, {-6, 3},
	{0, 7}, {7, 0}, {1, 7}, {-1, 7}, {5, 5}, {-5, 5}, {7, 1}, {-7, 1},
	{4, 6}, {-4, 6}, {6, 4}, {-6, 4}, {2, 7}, {-2, 7}, {7, 2}, {-7, 2},
	{3, 7}, {-3, 7}, {7, 3}, {-7, 3}, {5, 6}, {-5, 6}, {6, 5}, {-6, 5},
	{8, 0}, {4, 7}, {-4, 7}, {7, 4}, {-7, 4}, {8, 1}, {8, 2}, {6, 6},
	{-6, 6}, {8, 3}, {5, 7}, {-5, 7}, {7, 5}, {-7, 5}, {8, 4}, {6, 7},
	{-6, 7}, {7, 6}, {-7, 6}, {8, 5}, {7, 7}, {-7, 7}, {8, 6}, {8, 7},
}

type vp8lBitReader struct {
	data  []byte
	pos   int
	bits  uint64
	nbits int
}

func (r *vp8lBitReader) fill() {
	for r.nbits <= 56 && r.pos < len(r.data) {
		r.bits |= uint64(r.data[r.pos]) << uint(r.nbits)
		r.nbits += 8
		r.pos++
	}
}

func (r *vp8lBitReader) readBits(n int) (uint32, error) {
	if n == 0 {
		return 0, nil
	}
	if r.nbits < n {
		r.fill()
		if r.nbits < n {
			return 0, errors.New("vp8l: unexpected EOF")
		}
	}
	v := uint32(r.bits & ((uint64(1) << uint(n)) - 1))
	r.bits >>= uint(n)
	r.nbits -= n
	return v, nil
}

// vp8lHuffman implements a two-level canonical prefix code lookup table for
// LSB-first VP8L bitstreams (up to 15-bit codes).
type vp8lHuffman struct {
	isSingle  bool
	singleSym int
	root      [1 << vp8lRootBits]uint32
	sub       []uint32
}

func (h *vp8lHuffman) build(codeLengths []int, maxAllowed int) error {
	var blCount [vp8lMaxCodeLen + 1]int
	maxLen := 0
	nonZero := 0
	onlySym := 0
	onlyLen := 0

	for sym, cl := range codeLengths {
		if cl < 0 || cl > maxAllowed || cl > vp8lMaxCodeLen {
			return errors.New("vp8l: invalid huffman code length")
		}
		if cl > 0 {
			blCount[cl]++
			if cl > maxLen {
				maxLen = cl
			}
			nonZero++
			onlySym = sym
			onlyLen = cl
		}
	}
	if nonZero == 0 {
		return errors.New("vp8l: empty huffman code")
	}
	if nonZero == 1 {
		if onlyLen != 1 {
			return errors.New("vp8l: invalid single-symbol huffman code length")
		}
		h.isSingle = true
		h.singleSym = onlySym
		return nil
	}

	// Verify Kraft completeness for multi-symbol trees.
	kraft := 0
	for l := 1; l <= maxLen; l++ {
		kraft += blCount[l] << uint(maxLen-l)
	}
	if kraft != 1<<uint(maxLen) {
		return errors.New("vp8l: invalid or incomplete huffman tree")
	}

	var nextCode [vp8lMaxCodeLen + 1]uint16
	code := uint16(0)
	for l := 1; l <= maxLen; l++ {
		code = (code + uint16(blCount[l-1])) << 1
		nextCode[l] = code
	}

	// Assign bit-reversed canonical codes and determine secondary subtable sizes.
	type codeEntry struct {
		sym int
		cl  int
		rev uint16
	}
	entries := make([]codeEntry, 0, nonZero)
	var subMaxBits [1 << vp8lRootBits]int

	for sym, cl := range codeLengths {
		if cl == 0 {
			continue
		}
		c := nextCode[cl]
		nextCode[cl]++
		rev := bits.Reverse16(c) >> uint(16-cl)
		entries = append(entries, codeEntry{sym: sym, cl: cl, rev: rev})
		if cl > vp8lRootBits {
			prefix := rev & vp8lRootMask
			rem := cl - vp8lRootBits
			if rem > subMaxBits[prefix] {
				subMaxBits[prefix] = rem
			}
		}
	}

	// Allocate secondary tables for prefixes with codes > 8 bits.
	totalSub := 0
	var subOff [1 << vp8lRootBits]int
	for p, sb := range subMaxBits {
		if sb > 0 {
			subOff[p] = totalSub
			h.root[p] = (1 << 31) | (uint32(sb) << 24) | uint32(totalSub)
			totalSub += 1 << uint(sb)
		}
	}
	if totalSub > 0 {
		h.sub = make([]uint32, totalSub)
	}

	for _, e := range entries {
		if e.cl <= vp8lRootBits {
			val := (uint32(e.cl) << 16) | uint32(e.sym)
			step := 1 << uint(e.cl)
			for idx := int(e.rev); idx < len(h.root); idx += step {
				h.root[idx] = val
			}
		} else {
			prefix := e.rev & vp8lRootMask
			suffix := int(e.rev >> vp8lRootBits)
			rem := e.cl - vp8lRootBits
			sb := subMaxBits[prefix]
			base := subOff[prefix]
			val := (uint32(rem) << 16) | uint32(e.sym)
			step := 1 << uint(rem)
			limit := 1 << uint(sb)
			for idx := suffix; idx < limit; idx += step {
				h.sub[base+idx] = val
			}
		}
	}
	return nil
}

func (h *vp8lHuffman) decode(r *vp8lBitReader) (int, error) {
	if h.isSingle {
		return h.singleSym, nil
	}
	if r.nbits < vp8lMaxCodeLen {
		r.fill()
	}
	if r.nbits == 0 {
		return 0, errors.New("vp8l: unexpected EOF in huffman symbol")
	}
	e := h.root[r.bits&vp8lRootMask]
	if e&(1<<31) == 0 {
		bl := int(e >> 16)
		if bl == 0 || bl > r.nbits {
			return 0, errors.New("vp8l: invalid or truncated huffman code")
		}
		r.bits >>= uint(bl)
		r.nbits -= bl
		return int(e & 0xFFFF), nil
	}
	if r.nbits <= vp8lRootBits {
		return 0, errors.New("vp8l: truncated extended huffman code")
	}
	sb := int((e >> 24) & 0x7F)
	off := int(e & 0xFFFFFF)
	sidx := int((r.bits >> vp8lRootBits) & ((uint64(1) << uint(sb)) - 1))
	se := h.sub[off+sidx]
	rem := int(se >> 16)
	total := vp8lRootBits + rem
	if rem == 0 || total > r.nbits {
		return 0, errors.New("vp8l: invalid or truncated extended huffman code")
	}
	r.bits >>= uint(total)
	r.nbits -= total
	return int(se & 0xFFFF), nil
}

func vp8lReadPrefixCode(r *vp8lBitReader, alphabetSize int) (vp8lHuffman, error) {
	var h vp8lHuffman
	simple, err := r.readBits(1)
	if err != nil {
		return h, err
	}
	if simple == 1 {
		numSymsBit, err := r.readBits(1)
		if err != nil {
			return h, err
		}
		isFirst8, err := r.readBits(1)
		if err != nil {
			return h, err
		}
		var sym0 uint32
		if isFirst8 == 1 {
			sym0, err = r.readBits(8)
		} else {
			sym0, err = r.readBits(1)
		}
		if err != nil {
			return h, err
		}
		if int(sym0) >= alphabetSize {
			return h, errors.New("vp8l: simple huffman symbol out of range")
		}
		if numSymsBit == 0 {
			h.isSingle = true
			h.singleSym = int(sym0)
			return h, nil
		}
		sym1, err := r.readBits(8)
		if err != nil {
			return h, err
		}
		if int(sym1) >= alphabetSize {
			return h, errors.New("vp8l: second simple huffman symbol out of range")
		}
		// 2-symbol simple code: bit 0 -> sym0, bit 1 -> sym1.
		v0 := (uint32(1) << 16) | sym0
		v1 := (uint32(1) << 16) | sym1
		for i := 0; i < len(h.root); i += 2 {
			h.root[i] = v0
			h.root[i+1] = v1
		}
		return h, nil
	}

	// Normal prefix code: read code-length Huffman tree first.
	numCLBits, err := r.readBits(4)
	if err != nil {
		return h, err
	}
	numCL := int(numCLBits) + 4
	if numCL > len(vp8lCodeLengthCodeOrder) {
		return h, errors.New("vp8l: invalid code-length count")
	}
	var clCodeLens [19]int
	for i := 0; i < numCL; i++ {
		v, err := r.readBits(3)
		if err != nil {
			return h, err
		}
		clCodeLens[vp8lCodeLengthCodeOrder[i]] = int(v)
	}
	var clTree vp8lHuffman
	if err := clTree.build(clCodeLens[:], 7); err != nil {
		return h, err
	}

	maxSym := alphabetSize
	useMaxSym, err := r.readBits(1)
	if err != nil {
		return h, err
	}
	if useMaxSym == 1 {
		lenNBitsRaw, err := r.readBits(3)
		if err != nil {
			return h, err
		}
		lenNBits := 2 + 2*int(lenNBitsRaw)
		ms, err := r.readBits(lenNBits)
		if err != nil {
			return h, err
		}
		maxSym = 2 + int(ms)
		if maxSym > alphabetSize {
			return h, errors.New("vp8l: max_symbol exceeds alphabet size")
		}
	}

	codeLens := make([]int, alphabetSize)
	prevNonZero := 8
	sym := 0
	remaining := maxSym
	for sym < alphabetSize && remaining > 0 {
		code, err := clTree.decode(r)
		if err != nil {
			return h, err
		}
		remaining--
		switch {
		case code < 16:
			codeLens[sym] = code
			sym++
			if code != 0 {
				prevNonZero = code
			}
		case code == 16:
			extra, err := r.readBits(2)
			if err != nil {
				return h, err
			}
			rep := int(extra) + 3
			if sym+rep > alphabetSize {
				return h, errors.New("vp8l: code-length repeat 16 overflow")
			}
			for k := 0; k < rep; k++ {
				codeLens[sym] = prevNonZero
				sym++
			}
		case code == 17:
			extra, err := r.readBits(3)
			if err != nil {
				return h, err
			}
			rep := int(extra) + 3
			if sym+rep > alphabetSize {
				return h, errors.New("vp8l: code-length repeat 17 overflow")
			}
			sym += rep
		case code == 18:
			extra, err := r.readBits(7)
			if err != nil {
				return h, err
			}
			rep := int(extra) + 11
			if sym+rep > alphabetSize {
				return h, errors.New("vp8l: code-length repeat 18 overflow")
			}
			sym += rep
		default:
			return h, errors.New("vp8l: invalid code-length symbol")
		}
	}
	if err := h.build(codeLens, vp8lMaxCodeLen); err != nil {
		return h, err
	}
	return h, nil
}

type vp8lPrefixGroup struct {
	trees [5]vp8lHuffman // 0=green+len+cache, 1=red, 2=blue, 3=alpha, 4=distance
}

func vp8lSubSampleSize(size, bits int) int {
	return (size + (1 << uint(bits)) - 1) >> uint(bits)
}

func vp8lReadLZ77PrefixValue(r *vp8lBitReader, prefixCode int) (int, error) {
	if prefixCode < 4 {
		return prefixCode + 1, nil
	}
	extraBits := (prefixCode - 2) >> 1
	offset := (2 + (prefixCode & 1)) << uint(extraBits)
	extra, err := r.readBits(extraBits)
	if err != nil {
		return 0, err
	}
	return offset + int(extra) + 1, nil
}

func vp8lGroupIsZeroBit(g *vp8lPrefixGroup) bool {
	if !g.trees[0].isSingle {
		return false
	}
	sym := g.trees[0].singleSym
	if sym < vp8lNumLiteral {
		return g.trees[1].isSingle && g.trees[2].isSingle && g.trees[3].isSingle
	}
	if sym < vp8lNumLiteral+vp8lNumLengthCodes {
		return sym-vp8lNumLiteral < 4 && g.trees[4].isSingle && g.trees[4].singleSym < 4
	}
	return true
}

func vp8lDecodeImageData(r *vp8lBitReader, w, h int, isMain bool) ([]uint32, error) {
	if w <= 0 || h <= 0 || uint64(w)*uint64(h) > maxExtraRasterPixels {
		return nil, fmt.Errorf("vp8l: invalid sub-image dimensions %dx%d", w, h)
	}

	// Optional color cache.
	useCacheBit, err := r.readBits(1)
	if err != nil {
		return nil, err
	}
	var colorCache []uint32
	colorCacheBits := 0
	if useCacheBit == 1 {
		ccb, err := r.readBits(4)
		if err != nil {
			return nil, err
		}
		if ccb < 1 || ccb > 11 {
			return nil, fmt.Errorf("vp8l: invalid color cache bits %d", ccb)
		}
		colorCacheBits = int(ccb)
		colorCache = make([]uint32, 1<<uint(colorCacheBits))
	}

	// Optional meta-prefix entropy image (only on top-level image stream).
	var prefixImg []uint32
	prefixBits := 0
	prefixW := 0
	numGroups := 1
	if isMain {
		useMeta, err := r.readBits(1)
		if err != nil {
			return nil, err
		}
		if useMeta == 1 {
			pb, err := r.readBits(3)
			if err != nil {
				return nil, err
			}
			prefixBits = int(pb) + 2
			prefixW = vp8lSubSampleSize(w, prefixBits)
			prefixH := vp8lSubSampleSize(h, prefixBits)
			prefixImg, err = vp8lDecodeImageData(r, prefixW, prefixH, false)
			if err != nil {
				return nil, err
			}
			maxGrp := 0
			for _, px := range prefixImg {
				grp := int((px >> 8) & 0xFFFF)
				if grp > maxGrp {
					maxGrp = grp
				}
			}
			numGroups = maxGrp + 1
		}
	}

	const vp8lMaxPrefixGroups = 4096
	if numGroups > vp8lMaxPrefixGroups || numGroups > len(r.data)+1 {
		return nil, fmt.Errorf("vp8l: prefix group count %d exceeds safety limit", numGroups)
	}

	// Read prefix code groups.
	alphaSizes := [5]int{
		vp8lNumLiteral + vp8lNumLengthCodes + len(colorCache),
		vp8lNumLiteral,
		vp8lNumLiteral,
		vp8lNumLiteral,
		vp8lNumDistCodes,
	}
	groups := make([]vp8lPrefixGroup, numGroups)
	for g := 0; g < numGroups; g++ {
		for t := 0; t < 5; t++ {
			tree, err := vp8lReadPrefixCode(r, alphaSizes[t])
			if err != nil {
				return nil, err
			}
			groups[g].trees[t] = tree
		}
	}

	const vp8lMaxZeroBitPixels = 1 << 24
	npixU := uint64(w) * uint64(h)
	if npixU > vp8lMaxZeroBitPixels {
		if len(r.data) < 64 || npixU > uint64(len(r.data))*65536 {
			return nil, fmt.Errorf("vp8l: implausible expansion %dx%d from %d bytes", w, h, len(r.data))
		}
		allZeroBit := true
		for i := range groups {
			if !vp8lGroupIsZeroBit(&groups[i]) {
				allZeroBit = false
				break
			}
		}
		if allZeroBit {
			return nil, fmt.Errorf("vp8l: zero-bit decompression bomb %dx%d", w, h)
		}
	}

	npix := w * h
	pixels := make([]uint32, npix)
	cacheShift := uint(32 - colorCacheBits)
	hasCache := colorCacheBits > 0

	pos := 0
	zeroBitPixels := 0
	for pos < npix {
		prevPos, prevNBits, prevPix := r.pos, r.nbits, pos
		grpIdx := 0
		if prefixImg != nil {
			x := pos % w
			y := pos / w
			grpIdx = int((prefixImg[(y>>uint(prefixBits))*prefixW+(x>>uint(prefixBits))] >> 8) & 0xFFFF)
		}
		g := &groups[grpIdx]

		sym, err := g.trees[0].decode(r)
		if err != nil {
			return nil, err
		}
		switch {
		case sym < vp8lNumLiteral:
			red, err := g.trees[1].decode(r)
			if err != nil {
				return nil, err
			}
			blue, err := g.trees[2].decode(r)
			if err != nil {
				return nil, err
			}
			alpha, err := g.trees[3].decode(r)
			if err != nil {
				return nil, err
			}
			px := (uint32(alpha) << 24) | (uint32(red) << 16) | (uint32(sym) << 8) | uint32(blue)
			pixels[pos] = px
			if hasCache {
				colorCache[(px*vp8lColorCacheHash)>>cacheShift] = px
			}
			pos++

		case sym < vp8lNumLiteral+vp8lNumLengthCodes:
			length, err := vp8lReadLZ77PrefixValue(r, sym-vp8lNumLiteral)
			if err != nil {
				return nil, err
			}
			distPrefix, err := g.trees[4].decode(r)
			if err != nil {
				return nil, err
			}
			distCode, err := vp8lReadLZ77PrefixValue(r, distPrefix)
			if err != nil {
				return nil, err
			}
			var dist int
			if distCode > len(vp8lDistanceMap) {
				dist = distCode - len(vp8lDistanceMap)
			} else {
				dm := vp8lDistanceMap[distCode-1]
				dist = int(dm[0]) + int(dm[1])*w
				if dist < 1 {
					dist = 1
				}
			}
			if dist <= 0 || dist > pos || pos+length > npix {
				return nil, errors.New("vp8l: invalid LZ77 backward reference")
			}
			for i := 0; i < length; i++ {
				px := pixels[pos-dist]
				pixels[pos] = px
				if hasCache {
					colorCache[(px*vp8lColorCacheHash)>>cacheShift] = px
				}
				pos++
			}

		default:
			cidx := sym - (vp8lNumLiteral + vp8lNumLengthCodes)
			if !hasCache || cidx < 0 || cidx >= len(colorCache) {
				return nil, errors.New("vp8l: invalid color cache index")
			}
			pixels[pos] = colorCache[cidx]
			pos++
		}
		if r.pos == prevPos && r.nbits == prevNBits {
			zeroBitPixels += pos - prevPix
			if zeroBitPixels > vp8lMaxZeroBitPixels {
				return nil, errors.New("vp8l: zero-bit decompression limit exceeded")
			}
		}
	}
	return pixels, nil
}

type vp8lTransform struct {
	kind     int
	sizeBits int
	width    int
	height   int
	blockW   int
	data     []uint32
}

func vp8lAddPixels(a, b uint32) uint32 {
	al := ((a >> 24) + (b >> 24)) & 0xFF
	re := ((a >> 16) + (b >> 16)) & 0xFF
	gr := ((a >> 8) + (b >> 8)) & 0xFF
	bl := (a + b) & 0xFF
	return (al << 24) | (re << 16) | (gr << 8) | bl
}

func vp8lAvg2(a, b uint32) uint32 {
	return (((a ^ b) & 0xfefefefe) >> 1) + (a & b)
}

func vp8lClampChannel(v int) uint32 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint32(v)
}

func vp8lClampAddSubtractFull(a, b, c uint32) uint32 {
	ca := vp8lClampChannel(int((a>>24)&0xFF) + int((b>>24)&0xFF) - int((c>>24)&0xFF))
	cr := vp8lClampChannel(int((a>>16)&0xFF) + int((b>>16)&0xFF) - int((c>>16)&0xFF))
	cg := vp8lClampChannel(int((a>>8)&0xFF) + int((b>>8)&0xFF) - int((c>>8)&0xFF))
	cb := vp8lClampChannel(int(a&0xFF) + int(b&0xFF) - int(c&0xFF))
	return (ca << 24) | (cr << 16) | (cg << 8) | cb
}

func vp8lClampAddSubtractHalf(a, b uint32) uint32 {
	ch := func(x, y uint32) uint32 {
		return vp8lClampChannel(int(x) + (int(x)-int(y))/2)
	}
	ca := ch((a>>24)&0xFF, (b>>24)&0xFF)
	cr := ch((a>>16)&0xFF, (b>>16)&0xFF)
	cg := ch((a>>8)&0xFF, (b>>8)&0xFF)
	cb := ch(a&0xFF, b&0xFF)
	return (ca << 24) | (cr << 16) | (cg << 8) | cb
}

func vp8lAbsInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func vp8lSelect(l, t, tl uint32) uint32 {
	pL := vp8lAbsInt(int((t>>24)&0xFF)-int((tl>>24)&0xFF)) +
		vp8lAbsInt(int((t>>16)&0xFF)-int((tl>>16)&0xFF)) +
		vp8lAbsInt(int((t>>8)&0xFF)-int((tl>>8)&0xFF)) +
		vp8lAbsInt(int(t&0xFF)-int(tl&0xFF))
	pT := vp8lAbsInt(int((l>>24)&0xFF)-int((tl>>24)&0xFF)) +
		vp8lAbsInt(int((l>>16)&0xFF)-int((tl>>16)&0xFF)) +
		vp8lAbsInt(int((l>>8)&0xFF)-int((tl>>8)&0xFF)) +
		vp8lAbsInt(int(l&0xFF)-int(tl&0xFF))
	if pL < pT {
		return l
	}
	return t
}

func vp8lColorTransformDelta(t, c int8) int {
	return (int(t) * int(c)) >> 5
}

func vp8lApplyInverseTransform(tr vp8lTransform, pixels []uint32) ([]uint32, error) {
	switch tr.kind {
	case vp8lTransformSubtractGreen:
		for i, p := range pixels {
			g := (p >> 8) & 0xFF
			r := ((p >> 16) + g) & 0xFF
			b := (p + g) & 0xFF
			pixels[i] = (p & 0xFF00FF00) | (r << 16) | b
		}
		return pixels, nil

	case vp8lTransformColor:
		w, h := tr.width, tr.height
		sb := uint(tr.sizeBits)
		bw := tr.blockW
		for y := 0; y < h; y++ {
			bRow := (y >> sb) * bw
			row := y * w
			for x := 0; x < w; x++ {
				cte := tr.data[bRow+(x>>sb)]
				g2r := int8(cte & 0xFF)
				g2b := int8((cte >> 8) & 0xFF)
				r2b := int8((cte >> 16) & 0xFF)
				p := pixels[row+x]
				r := (p >> 16) & 0xFF
				g := (p >> 8) & 0xFF
				b := p & 0xFF
				r = (r + uint32(vp8lColorTransformDelta(g2r, int8(g)))) & 0xFF
				b = (b + uint32(vp8lColorTransformDelta(g2b, int8(g)))) & 0xFF
				b = (b + uint32(vp8lColorTransformDelta(r2b, int8(r)))) & 0xFF
				pixels[row+x] = (p & 0xFF00FF00) | (r << 16) | b
			}
		}
		return pixels, nil

	case vp8lTransformPredictor:
		w, h := tr.width, tr.height
		sb := uint(tr.sizeBits)
		bw := tr.blockW
		// Pixel (0, 0) predicted as 0xFF000000.
		pixels[0] = vp8lAddPixels(pixels[0], 0xFF000000)
		// Top row (y == 0, x > 0) predicted as L.
		for x := 1; x < w; x++ {
			pixels[x] = vp8lAddPixels(pixels[x], pixels[x-1])
		}
		for y := 1; y < h; y++ {
			row := y * w
			// Leftmost column (x == 0, y > 0) predicted as T.
			pixels[row] = vp8lAddPixels(pixels[row], pixels[row-w])
			bRow := (y >> sb) * bw
			for x := 1; x < w; x++ {
				mode := (tr.data[bRow+(x>>sb)] >> 8) & 0xFF
				idx := row + x
				l := pixels[idx-1]
				t := pixels[idx-w]
				tl := pixels[idx-w-1]
				// Per RFC 9649 §3.1, when x == w-1, TR is pixels[idx-w+1] == pixels[row] (leftmost pixel of current row).
				trPx := pixels[idx-w+1]
				var pred uint32
				switch mode {
				case 0:
					pred = 0xFF000000
				case 1:
					pred = l
				case 2:
					pred = t
				case 3:
					pred = trPx
				case 4:
					pred = tl
				case 5:
					pred = vp8lAvg2(vp8lAvg2(l, trPx), t)
				case 6:
					pred = vp8lAvg2(l, tl)
				case 7:
					pred = vp8lAvg2(l, t)
				case 8:
					pred = vp8lAvg2(tl, t)
				case 9:
					pred = vp8lAvg2(t, trPx)
				case 10:
					pred = vp8lAvg2(vp8lAvg2(l, tl), vp8lAvg2(t, trPx))
				case 11:
					pred = vp8lSelect(l, t, tl)
				case 12:
					pred = vp8lClampAddSubtractFull(l, t, tl)
				case 13:
					pred = vp8lClampAddSubtractHalf(vp8lAvg2(l, t), tl)
				default:
					return nil, fmt.Errorf("vp8l: invalid predictor mode %d", mode)
				}
				pixels[idx] = vp8lAddPixels(pixels[idx], pred)
			}
		}
		return pixels, nil

	case vp8lTransformColorIndexing:
		w, h := tr.width, tr.height
		widthBits := tr.sizeBits
		pal := tr.data
		if widthBits == 0 {
			for i, p := range pixels {
				idx := int((p >> 8) & 0xFF)
				if idx < len(pal) {
					pixels[i] = pal[idx]
				} else {
					pixels[i] = 0
				}
			}
			return pixels, nil
		}
		packedW := vp8lSubSampleSize(w, widthBits)
		bitsPerPix := 8 >> uint(widthBits)
		pixMask := uint32((1 << uint(bitsPerPix)) - 1)
		bundleMask := (1 << uint(widthBits)) - 1
		out := make([]uint32, w*h)
		for y := 0; y < h; y++ {
			srcRow := y * packedW
			dstRow := y * w
			for x := 0; x < w; x++ {
				g := (pixels[srcRow+(x>>uint(widthBits))] >> 8) & 0xFF
				shift := uint((x & bundleMask) * bitsPerPix)
				idx := int((g >> shift) & pixMask)
				if idx < len(pal) {
					out[dstRow+x] = pal[idx]
				}
			}
		}
		return out, nil

	default:
		return nil, fmt.Errorf("vp8l: unknown transform %d", tr.kind)
	}
}

// decodeVP8LStream decodes a VP8L image stream starting immediately after the
// 5-byte VP8L header (used by both decodeVP8L and ALPH lossless chunks).
func decodeVP8LStream(data []byte, width, height int) ([]uint32, error) {
	if width <= 0 || height <= 0 || uint64(width)*uint64(height) > maxExtraRasterPixels {
		return nil, fmt.Errorf("vp8l: invalid dimensions %dx%d", width, height)
	}
	if uint64(width)*uint64(height) > 1<<24 && (len(data) < 64 || uint64(width)*uint64(height) > uint64(len(data))*65536) {
		return nil, fmt.Errorf("vp8l: implausible expansion %dx%d from %d bytes", width, height, len(data))
	}
	br := &vp8lBitReader{data: data}
	var transforms []vp8lTransform
	var seen [4]bool
	curW, curH := width, height

	for {
		hasTr, err := br.readBits(1)
		if err != nil {
			return nil, err
		}
		if hasTr == 0 {
			break
		}
		kindBits, err := br.readBits(2)
		if err != nil {
			return nil, err
		}
		kind := int(kindBits)
		if seen[kind] {
			return nil, fmt.Errorf("vp8l: duplicate transform %d", kind)
		}
		seen[kind] = true

		switch kind {
		case vp8lTransformPredictor, vp8lTransformColor:
			sbBits, err := br.readBits(3)
			if err != nil {
				return nil, err
			}
			sb := int(sbBits) + 2
			bw := vp8lSubSampleSize(curW, sb)
			bh := vp8lSubSampleSize(curH, sb)
			sub, err := vp8lDecodeImageData(br, bw, bh, false)
			if err != nil {
				return nil, err
			}
			transforms = append(transforms, vp8lTransform{
				kind:     kind,
				sizeBits: sb,
				width:    curW,
				height:   curH,
				blockW:   bw,
				data:     sub,
			})

		case vp8lTransformSubtractGreen:
			transforms = append(transforms, vp8lTransform{
				kind:   kind,
				width:  curW,
				height: curH,
			})

		case vp8lTransformColorIndexing:
			tsBits, err := br.readBits(8)
			if err != nil {
				return nil, err
			}
			tableSize := int(tsBits) + 1
			pal, err := vp8lDecodeImageData(br, tableSize, 1, false)
			if err != nil {
				return nil, err
			}
			// Delta-decode palette entries modulo 256 per channel.
			for i := 1; i < len(pal); i++ {
				pal[i] = vp8lAddPixels(pal[i], pal[i-1])
			}
			widthBits := 0
			switch {
			case tableSize <= 2:
				widthBits = 3
			case tableSize <= 4:
				widthBits = 2
			case tableSize <= 16:
				widthBits = 1
			}
			origW := curW
			curW = vp8lSubSampleSize(curW, widthBits)
			transforms = append(transforms, vp8lTransform{
				kind:     kind,
				sizeBits: widthBits,
				width:    origW,
				height:   curH,
				data:     pal,
			})
		}
	}

	pixels, err := vp8lDecodeImageData(br, curW, curH, true)
	if err != nil {
		return nil, err
	}
	for i := len(transforms) - 1; i >= 0; i-- {
		pixels, err = vp8lApplyInverseTransform(transforms[i], pixels)
		if err != nil {
			return nil, err
		}
	}
	if len(pixels) != width*height {
		return nil, errors.New("vp8l: decoded pixel count mismatch")
	}
	return pixels, nil
}

// decodeVP8L decodes a complete VP8L chunk payload (including its 5-byte header)
// into a dense 0-origin *image.NRGBA.
func decodeVP8L(data []byte) (*image.NRGBA, error) {
	if len(data) < 5 {
		return nil, errors.New("vp8l: truncated header")
	}
	if data[0] != vp8lSignature {
		return nil, fmt.Errorf("vp8l: invalid signature 0x%02x", data[0])
	}
	hdr := binary.LittleEndian.Uint32(data[1:5])
	width := int(hdr&0x3FFF) + 1
	height := int((hdr>>14)&0x3FFF) + 1
	version := (hdr >> 29) & 0x07
	if version != 0 {
		return nil, fmt.Errorf("vp8l: unsupported version %d", version)
	}
	if uint64(width)*uint64(height) > maxExtraRasterPixels {
		return nil, fmt.Errorf("vp8l: image dimensions %dx%d exceed safety limit", width, height)
	}

	pixels, err := decodeVP8LStream(data[5:], width, height)
	if err != nil {
		return nil, err
	}

	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for i, px := range pixels {
		o := i * 4
		img.Pix[o] = uint8(px >> 16)
		img.Pix[o+1] = uint8(px >> 8)
		img.Pix[o+2] = uint8(px)
		img.Pix[o+3] = uint8(px >> 24)
	}
	return img, nil
}

// ============================================================================
// Pure-Go VP8 Lossy Keyframe Decoder (RFC 6386)
// ============================================================================

const (
	vp8DCPred = 0
	vp8VPred  = 1
	vp8HPred  = 2
	vp8TMPred = 3
	vp8BPred  = 4
)

const (
	vp8BDCPred = 0
	vp8BTMPred = 1
	vp8BVEPred = 2
	vp8BHEPred = 3
	vp8BLDPred = 4
	vp8BRDPred = 5
	vp8BVRPred = 6
	vp8BVLPred = 7
	vp8BHDPred = 8
	vp8BHUPred = 9
)

// Exact RFC 6386 §14.3 4x4 IDCT constants.
const (
	vp8IDCTC1 = 20091 // cos(pi/8)*sqrt(2) - 1, scaled by 65536
	vp8IDCTC2 = 35468 // sin(pi/8)*sqrt(2), scaled by 65536
)

// Exact RFC 6386 §14.1 quantization lookup tables.
var vp8DCQLookup = [128]int32{
	4, 5, 6, 7, 8, 9, 10, 10, 11, 12, 13, 14, 15, 16, 17, 17,
	18, 19, 20, 20, 21, 21, 22, 22, 23, 23, 24, 25, 25, 26, 27, 28,
	29, 30, 31, 32, 33, 34, 35, 36, 37, 37, 38, 39, 40, 41, 42, 43,
	44, 45, 46, 46, 47, 48, 49, 50, 51, 52, 53, 54, 55, 56, 57, 58,
	59, 60, 61, 62, 63, 64, 65, 66, 67, 68, 69, 70, 71, 72, 73, 74,
	75, 76, 76, 77, 78, 79, 80, 81, 82, 83, 84, 85, 86, 87, 88, 89,
	91, 93, 95, 96, 98, 100, 101, 102, 104, 106, 108, 110, 112, 114, 116, 118,
	122, 124, 126, 128, 130, 132, 134, 136, 138, 140, 143, 145, 148, 151, 154, 157,
}

var vp8ACQLookup = [128]int32{
	4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19,
	20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35,
	36, 37, 38, 39, 40, 41, 42, 43, 44, 45, 46, 47, 48, 49, 50, 51,
	52, 53, 54, 55, 56, 57, 58, 60, 62, 64, 66, 68, 70, 72, 74, 76,
	78, 80, 82, 84, 86, 88, 90, 92, 94, 96, 98, 100, 102, 104, 106, 108,
	110, 112, 114, 116, 119, 122, 125, 128, 131, 134, 137, 140, 143, 146, 149, 152,
	155, 158, 161, 164, 167, 170, 173, 177, 181, 185, 189, 193, 197, 201, 205, 209,
	213, 217, 221, 225, 229, 234, 239, 245, 249, 254, 259, 264, 269, 274, 279, 284,
}

var vp8Zigzag = [16]int{
	0, 1, 4, 8, 5, 2, 3, 6, 9, 12, 13, 10, 7, 11, 14, 15,
}

var vp8CoeffBands = [16]int{
	0, 1, 2, 3, 6, 4, 5, 6, 6, 6, 6, 6, 6, 6, 6, 7,
}

var vp8KFYModeTree = [8]int8{
	-vp8BPred, 2,
	4, 6,
	-vp8DCPred, -vp8VPred,
	-vp8HPred, -vp8TMPred,
}

var vp8KFYModeProbs = [4]uint8{145, 156, 163, 128}

var vp8KFUVModeTree = [6]int8{
	-vp8DCPred, 2,
	-vp8VPred, 4,
	-vp8HPred, -vp8TMPred,
}

var vp8KFUVModeProbs = [3]uint8{142, 114, 183}

var vp8BModeTree = [18]int8{
	-vp8BDCPred, 2,
	-vp8BTMPred, 4,
	-vp8BVEPred, 6,
	8, 12,
	-vp8BHEPred, 10,
	-vp8BRDPred, -vp8BVRPred,
	-vp8BLDPred, 14,
	-vp8BVLPred, 16,
	-vp8BHDPred, -vp8BHUPred,
}

var vp8YModeToBMode = [4]uint8{
	vp8BDCPred, vp8BVEPred, vp8BHEPred, vp8BTMPred,
}

var vp8CatBases = [6]int{5, 7, 11, 19, 35, 67}

var vp8CatProbs = [6][]uint8{
	{159},
	{165, 145},
	{173, 148, 140},
	{176, 155, 140, 135},
	{180, 157, 141, 134, 130},
	{254, 254, 243, 230, 196, 177, 153, 140, 133, 130, 129},
}

// RFC 6386 §11.5 keyframe 4x4 subblock intra-mode probabilities [above][left][9].
var vp8KFBModeProbs = [10][10][9]uint8{
	{ // above = B_DC_PRED
		{231, 120, 48, 89, 115, 113, 120, 152, 112},
		{152, 179, 64, 126, 170, 118, 46, 70, 95},
		{175, 69, 143, 80, 85, 82, 72, 155, 103},
		{56, 58, 10, 171, 218, 189, 17, 13, 152},
		{144, 71, 10, 38, 171, 213, 144, 34, 26},
		{114, 26, 17, 163, 44, 195, 21, 10, 173},
		{121, 24, 80, 195, 26, 62, 44, 64, 85},
		{170, 46, 55, 19, 136, 160, 33, 206, 71},
		{63, 20, 8, 114, 114, 208, 12, 9, 226},
		{81, 40, 11, 96, 182, 84, 29, 16, 36},
	},
	{ // above = B_TM_PRED
		{134, 183, 89, 137, 98, 101, 106, 165, 148},
		{72, 187, 100, 130, 157, 111, 32, 75, 80},
		{66, 102, 167, 99, 74, 62, 40, 234, 128},
		{41, 53, 9, 178, 241, 141, 26, 8, 107},
		{104, 79, 12, 27, 217, 255, 87, 17, 7},
		{74, 43, 26, 146, 73, 166, 49, 23, 157},
		{65, 38, 105, 160, 51, 52, 31, 115, 128},
		{87, 68, 71, 44, 114, 51, 15, 186, 23},
		{47, 41, 14, 110, 182, 183, 21, 17, 194},
		{66, 45, 25, 102, 197, 189, 23, 18, 22},
	},
	{ // above = B_VE_PRED
		{88, 88, 147, 150, 42, 46, 45, 196, 205},
		{43, 97, 183, 117, 85, 38, 35, 179, 61},
		{39, 53, 200, 87, 26, 21, 43, 232, 171},
		{56, 34, 51, 104, 114, 102, 29, 93, 77},
		{107, 54, 32, 26, 51, 1, 81, 43, 31},
		{39, 28, 85, 171, 58, 165, 90, 98, 64},
		{34, 22, 116, 206, 23, 34, 43, 166, 73},
		{68, 25, 106, 22, 64, 171, 36, 225, 114},
		{34, 19, 21, 102, 132, 188, 16, 76, 124},
		{62, 18, 78, 95, 85, 57, 50, 48, 51},
	},
	{ // above = B_HE_PRED
		{193, 101, 35, 159, 215, 111, 89, 46, 111},
		{60, 148, 31, 172, 219, 228, 21, 18, 111},
		{112, 113, 77, 85, 179, 255, 38, 120, 114},
		{40, 42, 1, 196, 245, 209, 10, 25, 109},
		{100, 80, 8, 43, 154, 1, 51, 26, 71},
		{88, 43, 29, 140, 166, 213, 37, 43, 154},
		{61, 63, 30, 155, 67, 45, 68, 1, 209},
		{142, 78, 78, 16, 255, 128, 34, 197, 171},
		{41, 40, 5, 102, 211, 183, 4, 1, 221},
		{51, 50, 17, 168, 209, 192, 23, 25, 82},
	},
	{ // above = B_LD_PRED
		{125, 98, 42, 88, 104, 85, 117, 175, 82},
		{95, 84, 53, 89, 128, 100, 113, 101, 45},
		{75, 79, 123, 47, 51, 128, 81, 171, 1},
		{57, 17, 5, 71, 102, 57, 53, 41, 49},
		{115, 21, 2, 10, 102, 255, 166, 23, 6},
		{38, 33, 13, 121, 57, 73, 26, 1, 85},
		{41, 10, 67, 138, 77, 110, 90, 47, 114},
		{101, 29, 16, 10, 85, 128, 101, 196, 26},
		{57, 18, 10, 102, 102, 213, 34, 20, 43},
		{117, 20, 15, 36, 163, 128, 68, 1, 26},
	},
	{ // above = B_RD_PRED
		{138, 31, 36, 171, 27, 166, 38, 44, 229},
		{67, 87, 58, 169, 82, 115, 26, 59, 179},
		{63, 59, 90, 180, 59, 166, 93, 73, 154},
		{40, 40, 21, 116, 143, 209, 34, 39, 175},
		{57, 46, 22, 24, 128, 1, 54, 17, 37},
		{47, 15, 16, 183, 34, 223, 49, 45, 183},
		{46, 17, 33, 183, 6, 98, 15, 32, 183},
		{65, 32, 73, 115, 28, 128, 23, 128, 205},
		{40, 3, 9, 115, 51, 192, 18, 6, 223},
		{87, 37, 9, 115, 59, 77, 64, 21, 47},
	},
	{ // above = B_VR_PRED
		{104, 55, 44, 218, 9, 54, 53, 130, 226},
		{64, 90, 70, 205, 40, 41, 23, 26, 57},
		{54, 57, 112, 184, 5, 41, 38, 166, 213},
		{30, 34, 26, 133, 152, 116, 10, 32, 134},
		{75, 32, 12, 51, 192, 255, 160, 43, 51},
		{39, 19, 53, 221, 26, 114, 32, 73, 255},
		{31, 9, 65, 234, 2, 15, 1, 118, 73},
		{88, 31, 35, 67, 102, 85, 55, 186, 85},
		{56, 21, 23, 111, 59, 205, 45, 37, 192},
		{55, 38, 70, 124, 73, 102, 1, 34, 98},
	},
	{ // above = B_VL_PRED
		{102, 61, 71, 37, 34, 53, 31, 243, 192},
		{69, 60, 71, 38, 73, 119, 28, 222, 37},
		{68, 45, 128, 34, 1, 47, 11, 245, 171},
		{62, 17, 19, 70, 146, 85, 55, 62, 70},
		{75, 15, 9, 9, 64, 255, 184, 119, 16},
		{37, 43, 37, 154, 100, 163, 85, 160, 1},
		{63, 9, 92, 136, 28, 64, 32, 201, 85},
		{86, 6, 28, 5, 64, 255, 25, 248, 1},
		{56, 8, 17, 132, 137, 255, 55, 116, 128},
		{58, 15, 20, 82, 135, 57, 26, 121, 40},
	},
	{ // above = B_HD_PRED
		{164, 50, 31, 137, 154, 133, 25, 35, 218},
		{51, 103, 44, 131, 131, 123, 31, 6, 158},
		{86, 40, 64, 135, 148, 224, 45, 183, 128},
		{22, 26, 17, 131, 240, 154, 14, 1, 209},
		{83, 12, 13, 54, 192, 255, 68, 47, 28},
		{45, 16, 21, 91, 64, 222, 7, 1, 197},
		{56, 21, 39, 155, 60, 138, 23, 102, 213},
		{85, 26, 85, 85, 128, 128, 32, 146, 171},
		{18, 11, 7, 63, 144, 171, 4, 4, 246},
		{35, 27, 10, 146, 174, 171, 12, 26, 128},
	},
	{ // above = B_HU_PRED
		{190, 80, 35, 99, 180, 80, 126, 54, 45},
		{85, 126, 47, 87, 176, 51, 41, 20, 32},
		{101, 75, 128, 139, 118, 146, 116, 128, 85},
		{56, 41, 15, 176, 236, 85, 37, 9, 62},
		{146, 36, 19, 30, 171, 255, 97, 27, 20},
		{71, 30, 17, 119, 118, 255, 17, 18, 138},
		{101, 38, 60, 138, 55, 70, 43, 26, 142},
		{138, 45, 61, 62, 219, 1, 81, 188, 64},
		{32, 41, 20, 117, 151, 142, 20, 21, 163},
		{112, 19, 12, 61, 195, 128, 48, 4, 24},
	},
}

// RFC 6386 §13.4 coefficient probability update probabilities [4][8][3][11].
var vp8CoeffUpdateProbs = [4][8][3][11]uint8{
	{ // plane 0: Y after Y2
		{
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{176, 246, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{223, 241, 252, 255, 255, 255, 255, 255, 255, 255, 255},
			{249, 253, 253, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 244, 252, 255, 255, 255, 255, 255, 255, 255, 255},
			{234, 254, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{253, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 246, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{239, 253, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{254, 255, 254, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 248, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{251, 255, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 253, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{251, 254, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{254, 255, 254, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 254, 253, 255, 254, 255, 255, 255, 255, 255, 255},
			{250, 255, 254, 255, 254, 255, 255, 255, 255, 255, 255},
			{254, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
	},
	{ // plane 1: Y2
		{
			{217, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{225, 252, 241, 253, 255, 255, 254, 255, 255, 255, 255},
			{234, 250, 241, 250, 253, 255, 253, 254, 255, 255, 255},
		},
		{
			{255, 254, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{223, 254, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{238, 253, 254, 254, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 248, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{249, 254, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 253, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{247, 254, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 253, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{252, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 254, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{253, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 254, 253, 255, 255, 255, 255, 255, 255, 255, 255},
			{250, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{254, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
	},
	{ // plane 2: UV
		{
			{186, 251, 250, 255, 255, 255, 255, 255, 255, 255, 255},
			{234, 251, 244, 254, 255, 255, 255, 255, 255, 255, 255},
			{251, 251, 243, 253, 254, 255, 254, 255, 255, 255, 255},
		},
		{
			{255, 253, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{236, 253, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{251, 253, 253, 254, 254, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 254, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{254, 254, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 254, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{254, 254, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{254, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{254, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
	},
	{ // plane 3: Y without Y2 (B_PRED)
		{
			{248, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{250, 254, 252, 254, 255, 255, 255, 255, 255, 255, 255},
			{248, 254, 249, 253, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 253, 253, 255, 255, 255, 255, 255, 255, 255, 255},
			{246, 253, 253, 255, 255, 255, 255, 255, 255, 255, 255},
			{252, 254, 251, 254, 254, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 254, 252, 255, 255, 255, 255, 255, 255, 255, 255},
			{248, 254, 253, 255, 255, 255, 255, 255, 255, 255, 255},
			{253, 255, 254, 254, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 251, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{245, 251, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{253, 253, 254, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 251, 253, 255, 255, 255, 255, 255, 255, 255, 255},
			{252, 253, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 254, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 252, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{249, 255, 254, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 254, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 255, 253, 255, 255, 255, 255, 255, 255, 255, 255},
			{250, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
		{
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{254, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
			{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255},
		},
	},
}

// RFC 6386 §13.5 default coefficient token probabilities [4][8][3][11].
var vp8DefaultCoeffProbs = [4][8][3][11]uint8{
	{ // plane 0: Y after Y2
		{
			{128, 128, 128, 128, 128, 128, 128, 128, 128, 128, 128},
			{128, 128, 128, 128, 128, 128, 128, 128, 128, 128, 128},
			{128, 128, 128, 128, 128, 128, 128, 128, 128, 128, 128},
		},
		{
			{253, 136, 254, 255, 228, 219, 128, 128, 128, 128, 128},
			{189, 129, 242, 255, 227, 213, 255, 219, 128, 128, 128},
			{106, 126, 227, 252, 214, 209, 255, 255, 128, 128, 128},
		},
		{
			{1, 98, 248, 255, 236, 226, 255, 255, 128, 128, 128},
			{181, 133, 238, 254, 221, 234, 255, 154, 128, 128, 128},
			{78, 134, 202, 247, 198, 180, 255, 219, 128, 128, 128},
		},
		{
			{1, 185, 249, 255, 243, 255, 128, 128, 128, 128, 128},
			{184, 150, 247, 255, 236, 224, 128, 128, 128, 128, 128},
			{77, 110, 216, 255, 236, 230, 128, 128, 128, 128, 128},
		},
		{
			{1, 101, 251, 255, 241, 255, 128, 128, 128, 128, 128},
			{170, 139, 241, 252, 236, 209, 255, 255, 128, 128, 128},
			{37, 116, 196, 243, 228, 255, 255, 255, 128, 128, 128},
		},
		{
			{1, 204, 254, 255, 245, 255, 128, 128, 128, 128, 128},
			{207, 160, 250, 255, 238, 128, 128, 128, 128, 128, 128},
			{102, 103, 231, 255, 211, 171, 128, 128, 128, 128, 128},
		},
		{
			{1, 152, 252, 255, 240, 255, 128, 128, 128, 128, 128},
			{177, 135, 243, 255, 234, 225, 128, 128, 128, 128, 128},
			{80, 129, 211, 255, 194, 224, 128, 128, 128, 128, 128},
		},
		{
			{1, 1, 255, 128, 128, 128, 128, 128, 128, 128, 128},
			{246, 1, 255, 128, 128, 128, 128, 128, 128, 128, 128},
			{255, 128, 128, 128, 128, 128, 128, 128, 128, 128, 128},
		},
	},
	{ // plane 1: Y2
		{
			{198, 35, 237, 223, 193, 187, 162, 160, 145, 155, 62},
			{131, 45, 198, 221, 172, 176, 220, 157, 252, 221, 1},
			{68, 47, 146, 208, 149, 167, 221, 162, 255, 223, 128},
		},
		{
			{1, 149, 241, 255, 221, 224, 255, 255, 128, 128, 128},
			{184, 141, 234, 253, 222, 220, 255, 199, 128, 128, 128},
			{81, 99, 181, 242, 176, 190, 249, 202, 255, 255, 128},
		},
		{
			{1, 129, 232, 253, 214, 197, 242, 196, 255, 255, 128},
			{99, 121, 210, 250, 201, 198, 255, 202, 128, 128, 128},
			{23, 91, 163, 242, 170, 187, 247, 210, 255, 255, 128},
		},
		{
			{1, 200, 246, 255, 234, 255, 128, 128, 128, 128, 128},
			{109, 178, 241, 255, 231, 245, 255, 255, 128, 128, 128},
			{44, 130, 201, 253, 205, 192, 255, 255, 128, 128, 128},
		},
		{
			{1, 132, 239, 251, 219, 209, 255, 165, 128, 128, 128},
			{94, 136, 225, 251, 218, 190, 255, 255, 128, 128, 128},
			{22, 100, 174, 245, 186, 161, 255, 199, 128, 128, 128},
		},
		{
			{1, 182, 249, 255, 232, 235, 128, 128, 128, 128, 128},
			{124, 143, 241, 255, 227, 234, 128, 128, 128, 128, 128},
			{35, 77, 181, 251, 193, 211, 255, 205, 128, 128, 128},
		},
		{
			{1, 157, 247, 255, 236, 231, 255, 255, 128, 128, 128},
			{121, 141, 235, 255, 225, 227, 255, 255, 128, 128, 128},
			{45, 99, 188, 251, 195, 217, 255, 224, 128, 128, 128},
		},
		{
			{1, 1, 251, 255, 213, 255, 128, 128, 128, 128, 128},
			{203, 1, 248, 255, 255, 128, 128, 128, 128, 128, 128},
			{137, 1, 177, 255, 224, 255, 128, 128, 128, 128, 128},
		},
	},
	{ // plane 2: UV
		{
			{253, 9, 248, 251, 207, 208, 255, 192, 128, 128, 128},
			{175, 13, 224, 243, 193, 185, 249, 198, 255, 255, 128},
			{73, 17, 171, 221, 161, 179, 236, 167, 255, 234, 128},
		},
		{
			{1, 95, 247, 253, 212, 183, 255, 255, 128, 128, 128},
			{239, 90, 244, 250, 211, 209, 255, 255, 128, 128, 128},
			{155, 77, 195, 248, 188, 195, 255, 255, 128, 128, 128},
		},
		{
			{1, 24, 239, 251, 218, 219, 255, 205, 128, 128, 128},
			{201, 51, 219, 255, 196, 186, 128, 128, 128, 128, 128},
			{69, 46, 190, 239, 201, 218, 255, 228, 128, 128, 128},
		},
		{
			{1, 191, 251, 255, 255, 128, 128, 128, 128, 128, 128},
			{223, 165, 249, 255, 213, 255, 128, 128, 128, 128, 128},
			{141, 124, 248, 255, 255, 128, 128, 128, 128, 128, 128},
		},
		{
			{1, 16, 248, 255, 255, 128, 128, 128, 128, 128, 128},
			{190, 36, 230, 255, 236, 255, 128, 128, 128, 128, 128},
			{149, 1, 255, 128, 128, 128, 128, 128, 128, 128, 128},
		},
		{
			{1, 226, 255, 128, 128, 128, 128, 128, 128, 128, 128},
			{247, 192, 255, 128, 128, 128, 128, 128, 128, 128, 128},
			{240, 128, 255, 128, 128, 128, 128, 128, 128, 128, 128},
		},
		{
			{1, 134, 252, 255, 255, 128, 128, 128, 128, 128, 128},
			{213, 62, 250, 255, 255, 128, 128, 128, 128, 128, 128},
			{55, 93, 255, 128, 128, 128, 128, 128, 128, 128, 128},
		},
		{
			{128, 128, 128, 128, 128, 128, 128, 128, 128, 128, 128},
			{128, 128, 128, 128, 128, 128, 128, 128, 128, 128, 128},
			{128, 128, 128, 128, 128, 128, 128, 128, 128, 128, 128},
		},
	},
	{ // plane 3: Y without Y2 (B_PRED)
		{
			{202, 24, 213, 235, 186, 191, 220, 160, 240, 175, 255},
			{126, 38, 182, 232, 169, 184, 228, 174, 255, 187, 128},
			{61, 46, 138, 219, 151, 178, 240, 170, 255, 216, 128},
		},
		{
			{1, 112, 230, 250, 199, 191, 247, 159, 255, 255, 128},
			{166, 109, 228, 252, 211, 215, 255, 174, 128, 128, 128},
			{39, 77, 162, 232, 172, 180, 245, 178, 255, 255, 128},
		},
		{
			{1, 52, 220, 246, 198, 199, 249, 220, 255, 255, 128},
			{124, 74, 191, 243, 183, 193, 250, 221, 255, 255, 128},
			{24, 71, 130, 219, 154, 170, 243, 182, 255, 255, 128},
		},
		{
			{1, 182, 225, 249, 219, 240, 255, 224, 128, 128, 128},
			{149, 150, 226, 252, 216, 205, 255, 171, 128, 128, 128},
			{28, 108, 170, 242, 183, 194, 254, 223, 255, 255, 128},
		},
		{
			{1, 81, 230, 252, 204, 203, 255, 192, 128, 128, 128},
			{123, 102, 209, 247, 188, 196, 255, 233, 128, 128, 128},
			{20, 95, 153, 243, 164, 173, 255, 203, 128, 128, 128},
		},
		{
			{1, 222, 248, 255, 216, 213, 128, 128, 128, 128, 128},
			{168, 175, 246, 252, 235, 205, 255, 255, 128, 128, 128},
			{47, 116, 215, 255, 211, 212, 255, 255, 128, 128, 128},
		},
		{
			{1, 121, 236, 253, 212, 214, 255, 255, 128, 128, 128},
			{141, 84, 213, 252, 201, 202, 255, 219, 128, 128, 128},
			{42, 80, 160, 240, 162, 185, 255, 205, 128, 128, 128},
		},
		{
			{1, 1, 255, 128, 128, 128, 128, 128, 128, 128, 128},
			{244, 1, 255, 128, 128, 128, 128, 128, 128, 128, 128},
			{238, 1, 255, 128, 128, 128, 128, 128, 128, 128, 128},
		},
	},
}

// vp8BoolDecoder implements the RFC 6386 §7.3 boolean arithmetic range decoder.
type vp8BoolDecoder struct {
	data    []byte
	pos     int
	val     uint32
	rng     uint32
	bits    int
	overrun int
	eof     bool
}

func newVP8BoolDecoder(data []byte) vp8BoolDecoder {
	d := vp8BoolDecoder{data: data, rng: 255}
	switch {
	case len(data) >= 2:
		d.val = uint32(data[0])<<8 | uint32(data[1])
		d.pos = 2
	case len(data) == 1:
		d.val = uint32(data[0]) << 8
		d.pos = 1
	default:
		d.eof = true
	}
	return d
}

func (d *vp8BoolDecoder) readBool(prob uint8) uint32 {
	split := 1 + (((d.rng - 1) * uint32(prob)) >> 8)
	bigSplit := split << 8
	var bit uint32
	if d.val >= bigSplit {
		bit = 1
		d.rng -= split
		d.val -= bigSplit
	} else {
		d.rng = split
	}
	for d.rng < 128 {
		d.val <<= 1
		d.rng <<= 1
		d.bits++
		if d.bits == 8 {
			d.bits = 0
			if d.pos < len(d.data) {
				d.val |= uint32(d.data[d.pos])
				d.pos++
			} else {
				d.overrun++
				if d.overrun > 2 {
					d.eof = true
				}
			}
		}
	}
	return bit
}

func (d *vp8BoolDecoder) readBit() uint32 {
	return d.readBool(128)
}

func (d *vp8BoolDecoder) readUint(n int) uint32 {
	var v uint32
	for i := 0; i < n; i++ {
		v = (v << 1) | d.readBool(128)
	}
	return v
}

func (d *vp8BoolDecoder) readInt(n int) int {
	v := int(d.readUint(n))
	if d.readBool(128) != 0 {
		v = -v
	}
	return v
}

func (d *vp8BoolDecoder) readTree(tree []int8, probs []uint8) int {
	i := int8(0)
	for {
		i = tree[int(i)+int(d.readBool(probs[i>>1]))]
		if i <= 0 {
			return int(-i)
		}
	}
}

type vp8QuantFactors struct {
	yDC, yAC, y2DC, y2AC, uvDC, uvAC int32
}

type vp8MBInfo struct {
	segID   uint8
	skip    bool
	yMode   uint8
	uvMode  uint8
	bModes  [16]uint8
	hasCoef bool
}

func vp8ClampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func vp8ClampByte(v int32) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func vp8Clamp128(v int) int {
	if v < -128 {
		return -128
	}
	if v > 127 {
		return 127
	}
	return v
}

// vp8DecodeBlockTokens decodes a 4x4 block's quantized coefficients per RFC 6386 §13.2.
func vp8DecodeBlockTokens(
	bd *vp8BoolDecoder,
	probs *[4][8][3][11]uint8,
	plane, firstCoeff, ctx int,
	dcScale, acScale int32,
	out *[16]int32,
) uint8 {
	*out = [16]int32{}
	var hasNZ uint8
	checkEOB := true

	for n := firstCoeff; n < 16; n++ {
		p := &probs[plane][vp8CoeffBands[n]][ctx]
		if checkEOB {
			if bd.readBool(p[0]) == 0 {
				break // EOB
			}
		}
		if bd.readBool(p[1]) == 0 {
			// ZERO token: next token cannot be EOB.
			ctx = 0
			checkEOB = false
			continue
		}
		checkEOB = true
		var val int
		if bd.readBool(p[2]) == 0 {
			val = 1
			ctx = 1
		} else {
			ctx = 2
			if bd.readBool(p[3]) == 0 {
				if bd.readBool(p[4]) == 0 {
					val = 2
				} else if bd.readBool(p[5]) == 0 {
					val = 3
				} else {
					val = 4
				}
			} else {
				var cat int
				if bd.readBool(p[6]) == 0 {
					if bd.readBool(p[7]) == 0 {
						cat = 0 // CAT1
					} else {
						cat = 1 // CAT2
					}
				} else if bd.readBool(p[8]) == 0 {
					if bd.readBool(p[9]) == 0 {
						cat = 2 // CAT3
					} else {
						cat = 3 // CAT4
					}
				} else {
					if bd.readBool(p[10]) == 0 {
						cat = 4 // CAT5
					} else {
						cat = 5 // CAT6
					}
				}
				extra := 0
				for _, cp := range vp8CatProbs[cat] {
					extra = (extra << 1) | int(bd.readBool(cp))
				}
				val = vp8CatBases[cat] + extra
			}
		}
		if bd.readBool(128) != 0 {
			val = -val
		}
		scale := acScale
		if n == 0 {
			scale = dcScale
		}
		out[vp8Zigzag[n]] = int32(val) * scale
		hasNZ = 1
	}
	return hasNZ
}

// vp8IWHT4x4 computes the 4x4 inverse Walsh-Hadamard transform (RFC 6386 §14.4).
func vp8IWHT4x4(in *[16]int32, out *[16]int32) {
	var tmp [16]int32
	for i := 0; i < 4; i++ {
		a := in[i+0] + in[i+12]
		b := in[i+4] + in[i+8]
		c := in[i+4] - in[i+8]
		d := in[i+0] - in[i+12]
		tmp[i+0] = a + b
		tmp[i+4] = c + d
		tmp[i+8] = a - b
		tmp[i+12] = d - c
	}
	for i := 0; i < 16; i += 4 {
		a := tmp[i+0] + tmp[i+3]
		b := tmp[i+1] + tmp[i+2]
		c := tmp[i+1] - tmp[i+2]
		d := tmp[i+0] - tmp[i+3]
		out[i+0] = (a + b + 3) >> 3
		out[i+1] = (c + d + 3) >> 3
		out[i+2] = (a - b + 3) >> 3
		out[i+3] = (d - c + 3) >> 3
	}
}

// vp8IDCT4x4Add computes the 4x4 integer inverse DCT (RFC 6386 §14.3) and adds
// the residual directly onto a 4x4 block in plane at (x0, y0) with stride.
func vp8IDCT4x4Add(in *[16]int32, plane []uint8, x0, y0, stride int) {
	var tmp [16]int32
	for i := 0; i < 4; i++ {
		a := in[i+0] + in[i+8]
		b := in[i+0] - in[i+8]
		t1 := (in[i+4] * vp8IDCTC2) >> 16
		t2 := in[i+12] + ((in[i+12] * vp8IDCTC1) >> 16)
		c := t1 - t2
		t1 = in[i+4] + ((in[i+4] * vp8IDCTC1) >> 16)
		t2 = (in[i+12] * vp8IDCTC2) >> 16
		d := t1 + t2
		tmp[i+0] = a + d
		tmp[i+4] = b + c
		tmp[i+8] = b - c
		tmp[i+12] = a - d
	}
	for r := 0; r < 4; r++ {
		i := r * 4
		a := tmp[i+0] + tmp[i+2]
		b := tmp[i+0] - tmp[i+2]
		t1 := (tmp[i+1] * vp8IDCTC2) >> 16
		t2 := tmp[i+3] + ((tmp[i+3] * vp8IDCTC1) >> 16)
		c := t1 - t2
		t1 = tmp[i+1] + ((tmp[i+1] * vp8IDCTC1) >> 16)
		t2 = (tmp[i+3] * vp8IDCTC2) >> 16
		d := t1 + t2
		row := (y0+r)*stride + x0
		plane[row+0] = vp8ClampByte(int32(plane[row+0]) + ((a + d + 4) >> 3))
		plane[row+1] = vp8ClampByte(int32(plane[row+1]) + ((b + c + 4) >> 3))
		plane[row+2] = vp8ClampByte(int32(plane[row+2]) + ((b - c + 4) >> 3))
		plane[row+3] = vp8ClampByte(int32(plane[row+3]) + ((a - d + 4) >> 3))
	}
}

// vp8PredictBlock predicts a 16x16 (Y) or 8x8 (UV) macroblock plane in-place.
func vp8PredictBlock(plane []uint8, mbX, mbY, size, stride int, mode uint8) {
	x0, y0 := mbX*size, mbY*size
	var above [16]uint8
	var left [16]uint8
	var topLeft uint8

	if mbY > 0 {
		copy(above[:size], plane[(y0-1)*stride+x0:(y0-1)*stride+x0+size])
	} else {
		for i := 0; i < size; i++ {
			above[i] = 127
		}
	}
	if mbX > 0 {
		for r := 0; r < size; r++ {
			left[r] = plane[(y0+r)*stride+x0-1]
		}
	} else {
		for r := 0; r < size; r++ {
			left[r] = 129
		}
	}
	switch {
	case mbY == 0:
		topLeft = 127
	case mbX == 0:
		topLeft = 129
	default:
		topLeft = plane[(y0-1)*stride+x0-1]
	}

	switch mode {
	case vp8DCPred:
		var dc uint8 = 128
		shift := uint(3)
		if size == 16 {
			shift = 4
		}
		switch {
		case mbX > 0 && mbY > 0:
			sum := 0
			for i := 0; i < size; i++ {
				sum += int(above[i]) + int(left[i])
			}
			dc = uint8((sum + size) >> (shift + 1))
		case mbY > 0:
			sum := 0
			for i := 0; i < size; i++ {
				sum += int(above[i])
			}
			dc = uint8((sum + size/2) >> shift)
		case mbX > 0:
			sum := 0
			for i := 0; i < size; i++ {
				sum += int(left[i])
			}
			dc = uint8((sum + size/2) >> shift)
		}
		for r := 0; r < size; r++ {
			row := (y0+r)*stride + x0
			for c := 0; c < size; c++ {
				plane[row+c] = dc
			}
		}

	case vp8VPred:
		for r := 0; r < size; r++ {
			copy(plane[(y0+r)*stride+x0:(y0+r)*stride+x0+size], above[:size])
		}

	case vp8HPred:
		for r := 0; r < size; r++ {
			row := (y0+r)*stride + x0
			lv := left[r]
			for c := 0; c < size; c++ {
				plane[row+c] = lv
			}
		}

	case vp8TMPred:
		tl := int32(topLeft)
		for r := 0; r < size; r++ {
			row := (y0+r)*stride + x0
			lv := int32(left[r]) - tl
			for c := 0; c < size; c++ {
				plane[row+c] = vp8ClampByte(lv + int32(above[c]))
			}
		}
	}
}

func vp8Avg2(a, b int) uint8    { return uint8((a + b + 1) >> 1) }
func vp8Avg3(a, b, c int) uint8 { return uint8((a + 2*b + c + 2) >> 2) }

// vp8Predict4x4 predicts a single 4x4 luma subblock using all 10 RFC 6386 §12.3
// intra prediction modes.
func vp8Predict4x4(plane []uint8, mbX, mbY, mbW, bx, by, stride int, mode uint8) {
	x0 := mbX*16 + bx*4
	y0 := mbY*16 + by*4

	var a [8]int
	var l [4]int
	var p int

	// Compute the 4 macroblock top-right extension pixels (RFC 6386 §12.3).
	var mbTopRight [4]int
	if mbY == 0 {
		mbTopRight = [4]int{127, 127, 127, 127}
	} else if mbX+1 < mbW {
		base := (mbY*16-1)*stride + (mbX+1)*16
		for i := 0; i < 4; i++ {
			mbTopRight[i] = int(plane[base+i])
		}
	} else {
		v := int(plane[(mbY*16-1)*stride+mbX*16+15])
		mbTopRight = [4]int{v, v, v, v}
	}

	// Above row A[0..7].
	if y0 == 0 {
		for i := 0; i < 8; i++ {
			a[i] = 127
		}
	} else {
		rowAbove := (y0-1)*stride + x0
		for i := 0; i < 4; i++ {
			a[i] = int(plane[rowAbove+i])
		}
		if bx < 3 {
			for i := 0; i < 4; i++ {
				a[4+i] = int(plane[rowAbove+4+i])
			}
		} else {
			for i := 0; i < 4; i++ {
				a[4+i] = mbTopRight[i]
			}
		}
	}

	// Left column L[0..3].
	if x0 == 0 {
		l = [4]int{129, 129, 129, 129}
	} else {
		for r := 0; r < 4; r++ {
			l[r] = int(plane[(y0+r)*stride+x0-1])
		}
	}

	// Top-left corner P.
	switch {
	case y0 == 0:
		p = 127
	case x0 == 0:
		p = 129
	default:
		p = int(plane[(y0-1)*stride+x0-1])
	}

	var dst [4][4]uint8
	switch mode {
	case vp8BDCPred:
		dc := uint8((a[0] + a[1] + a[2] + a[3] + l[0] + l[1] + l[2] + l[3] + 4) >> 3)
		for r := 0; r < 4; r++ {
			dst[r] = [4]uint8{dc, dc, dc, dc}
		}

	case vp8BTMPred:
		for r := 0; r < 4; r++ {
			for c := 0; c < 4; c++ {
				dst[r][c] = vp8ClampByte(int32(l[r] + a[c] - p))
			}
		}

	case vp8BVEPred:
		v0 := vp8Avg3(p, a[0], a[1])
		v1 := vp8Avg3(a[0], a[1], a[2])
		v2 := vp8Avg3(a[1], a[2], a[3])
		v3 := vp8Avg3(a[2], a[3], a[4])
		for r := 0; r < 4; r++ {
			dst[r] = [4]uint8{v0, v1, v2, v3}
		}

	case vp8BHEPred:
		h0 := vp8Avg3(p, l[0], l[1])
		h1 := vp8Avg3(l[0], l[1], l[2])
		h2 := vp8Avg3(l[1], l[2], l[3])
		h3 := vp8Avg3(l[2], l[3], l[3])
		dst[0] = [4]uint8{h0, h0, h0, h0}
		dst[1] = [4]uint8{h1, h1, h1, h1}
		dst[2] = [4]uint8{h2, h2, h2, h2}
		dst[3] = [4]uint8{h3, h3, h3, h3}

	case vp8BLDPred:
		d0 := vp8Avg3(a[0], a[1], a[2])
		d1 := vp8Avg3(a[1], a[2], a[3])
		d2 := vp8Avg3(a[2], a[3], a[4])
		d3 := vp8Avg3(a[3], a[4], a[5])
		d4 := vp8Avg3(a[4], a[5], a[6])
		d5 := vp8Avg3(a[5], a[6], a[7])
		d6 := vp8Avg3(a[6], a[7], a[7])
		dst[0] = [4]uint8{d0, d1, d2, d3}
		dst[1] = [4]uint8{d1, d2, d3, d4}
		dst[2] = [4]uint8{d2, d3, d4, d5}
		dst[3] = [4]uint8{d3, d4, d5, d6}

	case vp8BRDPred:
		d0 := vp8Avg3(l[3], l[2], l[1])
		d1 := vp8Avg3(l[2], l[1], l[0])
		d2 := vp8Avg3(l[1], l[0], p)
		d3 := vp8Avg3(l[0], p, a[0])
		d4 := vp8Avg3(p, a[0], a[1])
		d5 := vp8Avg3(a[0], a[1], a[2])
		d6 := vp8Avg3(a[1], a[2], a[3])
		dst[0] = [4]uint8{d3, d4, d5, d6}
		dst[1] = [4]uint8{d2, d3, d4, d5}
		dst[2] = [4]uint8{d1, d2, d3, d4}
		dst[3] = [4]uint8{d0, d1, d2, d3}

	case vp8BVRPred:
		v0 := vp8Avg2(p, a[0])
		v1 := vp8Avg2(a[0], a[1])
		v2 := vp8Avg2(a[1], a[2])
		v3 := vp8Avg2(a[2], a[3])
		w0 := vp8Avg3(l[0], p, a[0])
		w1 := vp8Avg3(p, a[0], a[1])
		w2 := vp8Avg3(a[0], a[1], a[2])
		w3 := vp8Avg3(a[1], a[2], a[3])
		dst[0] = [4]uint8{v0, v1, v2, v3}
		dst[1] = [4]uint8{w0, w1, w2, w3}
		dst[2] = [4]uint8{vp8Avg3(l[1], l[0], p), v0, v1, v2}
		dst[3] = [4]uint8{vp8Avg3(l[2], l[1], l[0]), w0, w1, w2}

	case vp8BVLPred:
		v0 := vp8Avg2(a[0], a[1])
		v1 := vp8Avg2(a[1], a[2])
		v2 := vp8Avg2(a[2], a[3])
		v3 := vp8Avg2(a[3], a[4])
		w0 := vp8Avg3(a[0], a[1], a[2])
		w1 := vp8Avg3(a[1], a[2], a[3])
		w2 := vp8Avg3(a[2], a[3], a[4])
		w3 := vp8Avg3(a[3], a[4], a[5])
		dst[0] = [4]uint8{v0, v1, v2, v3}
		dst[1] = [4]uint8{w0, w1, w2, w3}
		dst[2] = [4]uint8{v1, v2, v3, vp8Avg3(a[4], a[5], a[6])}
		dst[3] = [4]uint8{w1, w2, w3, vp8Avg3(a[5], a[6], a[7])}

	case vp8BHDPred:
		a0 := vp8Avg2(l[0], p)
		a1 := vp8Avg3(l[0], p, a[0])
		a2 := vp8Avg3(p, a[0], a[1])
		a3 := vp8Avg3(a[0], a[1], a[2])
		b0 := vp8Avg2(l[1], l[0])
		b1 := vp8Avg3(l[1], l[0], p)
		c0 := vp8Avg2(l[2], l[1])
		c1 := vp8Avg3(l[2], l[1], l[0])
		dst[0] = [4]uint8{a0, a1, a2, a3}
		dst[1] = [4]uint8{b0, b1, a0, a1}
		dst[2] = [4]uint8{c0, c1, b0, b1}
		dst[3] = [4]uint8{vp8Avg2(l[3], l[2]), vp8Avg3(l[3], l[2], l[1]), c0, c1}

	case vp8BHUPred:
		a0 := vp8Avg2(l[0], l[1])
		a1 := vp8Avg3(l[0], l[1], l[2])
		b0 := vp8Avg2(l[1], l[2])
		b1 := vp8Avg3(l[1], l[2], l[3])
		c0 := vp8Avg2(l[2], l[3])
		c1 := vp8Avg3(l[2], l[3], l[3])
		l3 := uint8(l[3])
		dst[0] = [4]uint8{a0, a1, b0, b1}
		dst[1] = [4]uint8{b0, b1, c0, c1}
		dst[2] = [4]uint8{c0, c1, l3, l3}
		dst[3] = [4]uint8{l3, l3, l3, l3}
	}

	for r := 0; r < 4; r++ {
		copy(plane[(y0+r)*stride+x0:(y0+r)*stride+x0+4], dst[r][:])
	}
}

// --- VP8 Loop Filter (RFC 6386 §15) ---

func vp8FilterSimpleEdge(plane []uint8, start, pixStep, lineStep, count, flim int) {
	off := start
	for i := 0; i < count; i++ {
		p1 := int(plane[off-2*pixStep])
		p0 := int(plane[off-pixStep])
		q0 := int(plane[off])
		q1 := int(plane[off+pixStep])
		if vp8lAbsInt(p0-q0)*2+vp8lAbsInt(p1-q1)/2 <= flim {
			w := vp8Clamp128(vp8Clamp128(p1-q1) + 3*(q0-p0))
			a1 := vp8Clamp128(w+4) >> 3
			a2 := vp8Clamp128(w+3) >> 3
			plane[off-pixStep] = vp8ClampByte(int32(p0 + a2))
			plane[off] = vp8ClampByte(int32(q0 - a1))
		}
		off += lineStep
	}
}

func vp8FilterNormalEdge(plane []uint8, start, pixStep, lineStep, count, blim, ilim, hevThresh int, isMBEdge bool) {
	off := start
	for i := 0; i < count; i++ {
		p3 := int(plane[off-4*pixStep])
		p2 := int(plane[off-3*pixStep])
		p1 := int(plane[off-2*pixStep])
		p0 := int(plane[off-pixStep])
		q0 := int(plane[off])
		q1 := int(plane[off+pixStep])
		q2 := int(plane[off+2*pixStep])
		q3 := int(plane[off+3*pixStep])

		if vp8lAbsInt(p0-q0)*2+vp8lAbsInt(p1-q1)/2 <= blim &&
			vp8lAbsInt(p3-p2) <= ilim && vp8lAbsInt(p2-p1) <= ilim && vp8lAbsInt(p1-p0) <= ilim &&
			vp8lAbsInt(q3-q2) <= ilim && vp8lAbsInt(q2-q1) <= ilim && vp8lAbsInt(q1-q0) <= ilim {
			hev := vp8lAbsInt(p1-p0) > hevThresh || vp8lAbsInt(q1-q0) > hevThresh
			if hev {
				w := vp8Clamp128(vp8Clamp128(p1-q1) + 3*(q0-p0))
				a1 := vp8Clamp128(w+4) >> 3
				a2 := vp8Clamp128(w+3) >> 3
				plane[off-pixStep] = vp8ClampByte(int32(p0 + a2))
				plane[off] = vp8ClampByte(int32(q0 - a1))
			} else if isMBEdge {
				w := vp8Clamp128(vp8Clamp128(p1-q1) + 3*(q0-p0))
				a := (27*w + 63) >> 7
				plane[off-pixStep] = vp8ClampByte(int32(p0 + a))
				plane[off] = vp8ClampByte(int32(q0 - a))
				a = (18*w + 63) >> 7
				plane[off-2*pixStep] = vp8ClampByte(int32(p1 + a))
				plane[off+pixStep] = vp8ClampByte(int32(q1 - a))
				a = (9*w + 63) >> 7
				plane[off-3*pixStep] = vp8ClampByte(int32(p2 + a))
				plane[off+2*pixStep] = vp8ClampByte(int32(q2 - a))
			} else {
				w := vp8Clamp128(3 * (q0 - p0))
				a1 := vp8Clamp128(w+4) >> 3
				a2 := vp8Clamp128(w+3) >> 3
				plane[off-pixStep] = vp8ClampByte(int32(p0 + a2))
				plane[off] = vp8ClampByte(int32(q0 - a1))
				a3 := (a1 + 1) >> 1
				plane[off-2*pixStep] = vp8ClampByte(int32(p1 + a3))
				plane[off+pixStep] = vp8ClampByte(int32(q1 - a3))
			}
		}
		off += lineStep
	}
}

// decodeVP8 decodes a VP8 intra keyframe chunk (RFC 6386) into a dense 0-origin
// *image.NRGBA.
func decodeVP8(data []byte) (*image.NRGBA, error) {
	if len(data) < 10 {
		return nil, errors.New("vp8: truncated frame header")
	}
	tag := uint32(data[0]) | uint32(data[1])<<8 | uint32(data[2])<<16
	if tag&1 != 0 {
		return nil, errors.New("vp8: interframe not supported for still image")
	}
	firstPartSize := int(tag >> 5)
	if data[3] != 0x9D || data[4] != 0x01 || data[5] != 0x2A {
		return nil, errors.New("vp8: invalid keyframe start code")
	}
	width := int(binary.LittleEndian.Uint16(data[6:8]) & 0x3FFF)
	height := int(binary.LittleEndian.Uint16(data[8:10]) & 0x3FFF)
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("vp8: invalid dimensions %dx%d", width, height)
	}
	if uint64(width)*uint64(height) > maxExtraRasterPixels {
		return nil, fmt.Errorf("vp8: image dimensions %dx%d exceed safety limit", width, height)
	}
	if firstPartSize <= 0 || 10+firstPartSize > len(data) {
		return nil, errors.New("vp8: truncated first partition")
	}

	bd := newVP8BoolDecoder(data[10 : 10+firstPartSize])

	// Keyframe color space & clamping bits (RFC 6386 §9.2).
	_ = bd.readBit() // color_space (0 = BT.601 YCbCr)
	_ = bd.readBit() // clamping_type

	// Segmentation header (RFC 6386 §9.3).
	segEnabled := bd.readBit() != 0
	segUpdateMap := false
	segAbs := false
	var segQuant [4]int
	var segFilter [4]int
	segProbs := [3]uint8{255, 255, 255}
	if segEnabled {
		segUpdateMap = bd.readBit() != 0
		segUpdateData := bd.readBit() != 0
		if segUpdateData {
			segAbs = bd.readBit() != 0
			for i := 0; i < 4; i++ {
				if bd.readBit() != 0 {
					segQuant[i] = bd.readInt(7)
				}
			}
			for i := 0; i < 4; i++ {
				if bd.readBit() != 0 {
					segFilter[i] = bd.readInt(6)
				}
			}
		}
		if segUpdateMap {
			for i := 0; i < 3; i++ {
				if bd.readBit() != 0 {
					segProbs[i] = uint8(bd.readUint(8))
				} else {
					segProbs[i] = 255
				}
			}
		}
	}

	// Loop filter header (RFC 6386 §9.4).
	filterSimple := bd.readBit() != 0
	filterLevel := int(bd.readUint(6))
	sharpness := int(bd.readUint(3))
	lfDeltaEnabled := bd.readBit() != 0
	var lfRefDeltas [4]int
	var lfModeDeltas [4]int
	if lfDeltaEnabled {
		if bd.readBit() != 0 {
			for i := 0; i < 4; i++ {
				if bd.readBit() != 0 {
					lfRefDeltas[i] = bd.readInt(6)
				}
			}
			for i := 0; i < 4; i++ {
				if bd.readBit() != 0 {
					lfModeDeltas[i] = bd.readInt(6)
				}
			}
		}
	}

	// Token partition layout (RFC 6386 §9.5).
	log2NumParts := bd.readUint(2)
	numParts := 1 << log2NumParts
	rem := data[10+firstPartSize:]
	if numParts == 1 && len(rem) == 0 {
		return nil, errors.New("vp8: missing token partition")
	}
	partDecs := make([]vp8BoolDecoder, numParts)
	if numParts == 1 {
		partDecs[0] = newVP8BoolDecoder(rem)
	} else {
		tableBytes := 3 * (numParts - 1)
		if len(rem) < tableBytes {
			return nil, errors.New("vp8: truncated token partition size table")
		}
		off := tableBytes
		for p := 0; p < numParts-1; p++ {
			sz := int(rem[p*3]) | int(rem[p*3+1])<<8 | int(rem[p*3+2])<<16
			if off+sz > len(rem) {
				return nil, errors.New("vp8: truncated token partition")
			}
			partDecs[p] = newVP8BoolDecoder(rem[off : off+sz])
			off += sz
		}
		if off > len(rem) {
			return nil, errors.New("vp8: truncated final token partition")
		}
		partDecs[numParts-1] = newVP8BoolDecoder(rem[off:])
	}

	// Quantization indices (RFC 6386 §9.6 & §14.1).
	yACQi := int(bd.readUint(7))
	readDeltaQ := func() int {
		if bd.readBit() != 0 {
			return bd.readInt(4)
		}
		return 0
	}
	yDCDelta := readDeltaQ()
	y2DCDelta := readDeltaQ()
	y2ACDelta := readDeltaQ()
	uvDCDelta := readDeltaQ()
	uvACDelta := readDeltaQ()

	var quant [4]vp8QuantFactors
	for s := 0; s < 4; s++ {
		qi := yACQi
		if segEnabled {
			if segAbs {
				qi = segQuant[s]
			} else {
				qi = yACQi + segQuant[s]
			}
		}
		q := vp8QuantFactors{
			yDC:  vp8DCQLookup[vp8ClampInt(qi+yDCDelta, 0, 127)],
			yAC:  vp8ACQLookup[vp8ClampInt(qi, 0, 127)],
			y2DC: vp8DCQLookup[vp8ClampInt(qi+y2DCDelta, 0, 127)] * 2,
			y2AC: (vp8ACQLookup[vp8ClampInt(qi+y2ACDelta, 0, 127)] * 155) / 100,
			uvDC: vp8DCQLookup[vp8ClampInt(qi+uvDCDelta, 0, 127)],
			uvAC: vp8ACQLookup[vp8ClampInt(qi+uvACDelta, 0, 127)],
		}
		if q.y2AC < 8 {
			q.y2AC = 8
		}
		if q.uvDC > 132 {
			q.uvDC = 132
		}
		quant[s] = q
	}

	// refresh_entropy_probs (RFC 6386 §9.7).
	_ = bd.readBit()

	// Token probability updates (RFC 6386 §9.9 / §13.4).
	coeffProbs := vp8DefaultCoeffProbs
	for i := 0; i < 4; i++ {
		for j := 0; j < 8; j++ {
			for k := 0; k < 3; k++ {
				for l := 0; l < 11; l++ {
					if bd.readBool(vp8CoeffUpdateProbs[i][j][k][l]) != 0 {
						coeffProbs[i][j][k][l] = uint8(bd.readUint(8))
					}
				}
			}
		}
	}

	// mb_no_skip_coeff (RFC 6386 §9.10).
	mbNoSkipCoeff := bd.readBit() != 0
	var probSkipFalse uint8
	if mbNoSkipCoeff {
		probSkipFalse = uint8(bd.readUint(8))
	}
	if bd.eof {
		return nil, errors.New("vp8: truncated header bitstream")
	}

	mbW := (width + 15) / 16
	mbH := (height + 15) / 16
	if uint64(mbW)*uint64(mbH) > maxExtraRasterPixels/256+4096 {
		return nil, errors.New("vp8: macroblock grid exceeds safety limit")
	}
	if uint64(mbW)*uint64(mbH) > uint64(firstPartSize+32)*16 {
		return nil, errors.New("vp8: first partition too small for macroblock grid")
	}

	// Decode macroblock prediction modes from Partition 0 (RFC 6386 §11).
	mbs := make([]vp8MBInfo, mbW*mbH)
	aboveBMode := make([]uint8, mbW*4)
	for mbY := 0; mbY < mbH; mbY++ {
		var leftBMode [4]uint8
		for mbX := 0; mbX < mbW; mbX++ {
			mb := &mbs[mbY*mbW+mbX]
			if segEnabled && segUpdateMap {
				b0 := bd.readBool(segProbs[0])
				mb.segID = uint8((b0 << 1) | bd.readBool(segProbs[1+b0]))
			}
			if mbNoSkipCoeff {
				mb.skip = bd.readBool(probSkipFalse) != 0
			}
			mb.yMode = uint8(bd.readTree(vp8KFYModeTree[:], vp8KFYModeProbs[:]))
			if mb.yMode == vp8BPred {
				for by := 0; by < 4; by++ {
					for bx := 0; bx < 4; bx++ {
						above := aboveBMode[mbX*4+bx]
						left := leftBMode[by]
						m := uint8(bd.readTree(vp8BModeTree[:], vp8KFBModeProbs[above][left][:]))
						mb.bModes[by*4+bx] = m
						aboveBMode[mbX*4+bx] = m
						leftBMode[by] = m
					}
				}
			} else {
				bm := vp8YModeToBMode[mb.yMode]
				for i := 0; i < 4; i++ {
					aboveBMode[mbX*4+i] = bm
					leftBMode[i] = bm
				}
			}
			mb.uvMode = uint8(bd.readTree(vp8KFUVModeTree[:], vp8KFUVModeProbs[:]))
			if bd.eof {
				return nil, errors.New("vp8: truncated macroblock prediction modes")
			}
		}
	}

	// Allocate Y, U, V reconstructed planes at macroblock-aligned dimensions.
	yStride := mbW * 16
	uvStride := mbW * 8
	yPlane := make([]uint8, yStride*mbH*16)
	uPlane := make([]uint8, uvStride*mbH*8)
	vPlane := make([]uint8, uvStride*mbH*8)

	// Non-zero coefficient contexts for residual decoding (RFC 6386 §13.3).
	aboveY2 := make([]uint8, mbW)
	aboveY := make([]uint8, mbW*4)
	aboveU := make([]uint8, mbW*2)
	aboveV := make([]uint8, mbW*2)

	var block [16]int32
	var y2Out [16]int32

	for mbY := 0; mbY < mbH; mbY++ {
		pbd := &partDecs[mbY&(numParts-1)]
		var leftY2 uint8
		var leftY [4]uint8
		var leftU [2]uint8
		var leftV [2]uint8

		for mbX := 0; mbX < mbW; mbX++ {
			mb := &mbs[mbY*mbW+mbX]
			q := &quant[mb.segID]

			if mb.yMode != vp8BPred {
				vp8PredictBlock(yPlane, mbX, mbY, 16, yStride, mb.yMode)
				vp8PredictBlock(uPlane, mbX, mbY, 8, uvStride, mb.uvMode)
				vp8PredictBlock(vPlane, mbX, mbY, 8, uvStride, mb.uvMode)

				if mb.skip {
					aboveY2[mbX] = 0
					leftY2 = 0
					for i := 0; i < 4; i++ {
						aboveY[mbX*4+i] = 0
						leftY[i] = 0
					}
					for i := 0; i < 2; i++ {
						aboveU[mbX*2+i] = 0
						leftU[i] = 0
						aboveV[mbX*2+i] = 0
						leftV[i] = 0
					}
					continue
				}

				// Y2 block (16x16 DC transform).
				nz := vp8DecodeBlockTokens(pbd, &coeffProbs, 1, 0, int(aboveY2[mbX]+leftY2), q.y2DC, q.y2AC, &block)
				aboveY2[mbX] = nz
				leftY2 = nz
				if nz != 0 {
					mb.hasCoef = true
					vp8IWHT4x4(&block, &y2Out)
				} else {
					y2Out = [16]int32{}
				}

				// 16 Y AC blocks.
				for by := 0; by < 4; by++ {
					for bx := 0; bx < 4; bx++ {
						ctx := int(aboveY[mbX*4+bx] + leftY[by])
						nz := vp8DecodeBlockTokens(pbd, &coeffProbs, 0, 1, ctx, q.yDC, q.yAC, &block)
						aboveY[mbX*4+bx] = nz
						leftY[by] = nz
						dc := y2Out[by*4+bx]
						block[0] = dc
						if nz != 0 || dc != 0 {
							mb.hasCoef = true
							vp8IDCT4x4Add(&block, yPlane, mbX*16+bx*4, mbY*16+by*4, yStride)
						}
					}
				}
			} else {
				// B_PRED: each 4x4 subblock is predicted immediately before decoding its residuals.
				vp8PredictBlock(uPlane, mbX, mbY, 8, uvStride, mb.uvMode)
				vp8PredictBlock(vPlane, mbX, mbY, 8, uvStride, mb.uvMode)

				if mb.skip {
					for by := 0; by < 4; by++ {
						for bx := 0; bx < 4; bx++ {
							vp8Predict4x4(yPlane, mbX, mbY, mbW, bx, by, yStride, mb.bModes[by*4+bx])
						}
					}
					// Note: B_PRED leaves Y2 non-zero context untouched (RFC 6386 §13.3).
					for i := 0; i < 4; i++ {
						aboveY[mbX*4+i] = 0
						leftY[i] = 0
					}
					for i := 0; i < 2; i++ {
						aboveU[mbX*2+i] = 0
						leftU[i] = 0
						aboveV[mbX*2+i] = 0
						leftV[i] = 0
					}
					continue
				}

				for by := 0; by < 4; by++ {
					for bx := 0; bx < 4; bx++ {
						vp8Predict4x4(yPlane, mbX, mbY, mbW, bx, by, yStride, mb.bModes[by*4+bx])
						ctx := int(aboveY[mbX*4+bx] + leftY[by])
						nz := vp8DecodeBlockTokens(pbd, &coeffProbs, 3, 0, ctx, q.yDC, q.yAC, &block)
						aboveY[mbX*4+bx] = nz
						leftY[by] = nz
						if nz != 0 {
							mb.hasCoef = true
							vp8IDCT4x4Add(&block, yPlane, mbX*16+bx*4, mbY*16+by*4, yStride)
						}
					}
				}
			}

			// 4 U blocks (2x2 of 4x4).
			for by := 0; by < 2; by++ {
				for bx := 0; bx < 2; bx++ {
					ctx := int(aboveU[mbX*2+bx] + leftU[by])
					nz := vp8DecodeBlockTokens(pbd, &coeffProbs, 2, 0, ctx, q.uvDC, q.uvAC, &block)
					aboveU[mbX*2+bx] = nz
					leftU[by] = nz
					if nz != 0 {
						mb.hasCoef = true
						vp8IDCT4x4Add(&block, uPlane, mbX*8+bx*4, mbY*8+by*4, uvStride)
					}
				}
			}

			// 4 V blocks (2x2 of 4x4).
			for by := 0; by < 2; by++ {
				for bx := 0; bx < 2; bx++ {
					ctx := int(aboveV[mbX*2+bx] + leftV[by])
					nz := vp8DecodeBlockTokens(pbd, &coeffProbs, 2, 0, ctx, q.uvDC, q.uvAC, &block)
					aboveV[mbX*2+bx] = nz
					leftV[by] = nz
					if nz != 0 {
						mb.hasCoef = true
						vp8IDCT4x4Add(&block, vPlane, mbX*8+bx*4, mbY*8+by*4, uvStride)
					}
				}
			}
			if pbd.eof {
				return nil, errors.New("vp8: truncated token partition bitstream")
			}
		}
	}

	// Apply in-loop deblocking filter when frame-level filterLevel > 0 (RFC 6386 §15).
	if filterLevel > 0 {
		for mbY := 0; mbY < mbH; mbY++ {
			for mbX := 0; mbX < mbW; mbX++ {
				mb := &mbs[mbY*mbW+mbX]
				lvl := filterLevel
				if segEnabled {
					if segAbs {
						lvl = segFilter[mb.segID]
					} else {
						lvl += segFilter[mb.segID]
					}
					lvl = vp8ClampInt(lvl, 0, 63)
				}
				if lfDeltaEnabled {
					lvl += lfRefDeltas[0]
					if mb.yMode == vp8BPred {
						lvl += lfModeDeltas[0]
					}
					lvl = vp8ClampInt(lvl, 0, 63)
				}
				if lvl == 0 {
					continue
				}

				ilim := lvl
				if sharpness > 0 {
					if sharpness > 4 {
						ilim >>= 2
					} else {
						ilim >>= 1
					}
					if ilim > 9-sharpness {
						ilim = 9 - sharpness
					}
				}
				if ilim < 1 {
					ilim = 1
				}
				mbLim := (lvl+2)*2 + ilim
				subLim := lvl*2 + ilim
				hevThresh := 0
				if lvl >= 40 {
					hevThresh = 2
				} else if lvl >= 15 {
					hevThresh = 1
				}
				filterSub := mb.hasCoef || mb.yMode == vp8BPred

				yx, yy := mbX*16, mbY*16
				ux, uy := mbX*8, mbY*8

				if filterSimple {
					if mbX > 0 {
						vp8FilterSimpleEdge(yPlane, yy*yStride+yx, 1, yStride, 16, mbLim)
					}
					if filterSub {
						vp8FilterSimpleEdge(yPlane, yy*yStride+yx+4, 1, yStride, 16, subLim)
						vp8FilterSimpleEdge(yPlane, yy*yStride+yx+8, 1, yStride, 16, subLim)
						vp8FilterSimpleEdge(yPlane, yy*yStride+yx+12, 1, yStride, 16, subLim)
					}
					if mbY > 0 {
						vp8FilterSimpleEdge(yPlane, yy*yStride+yx, yStride, 1, 16, mbLim)
					}
					if filterSub {
						vp8FilterSimpleEdge(yPlane, (yy+4)*yStride+yx, yStride, 1, 16, subLim)
						vp8FilterSimpleEdge(yPlane, (yy+8)*yStride+yx, yStride, 1, 16, subLim)
						vp8FilterSimpleEdge(yPlane, (yy+12)*yStride+yx, yStride, 1, 16, subLim)
					}
				} else {
					if mbX > 0 {
						vp8FilterNormalEdge(yPlane, yy*yStride+yx, 1, yStride, 16, mbLim, ilim, hevThresh, true)
						vp8FilterNormalEdge(uPlane, uy*uvStride+ux, 1, uvStride, 8, mbLim, ilim, hevThresh, true)
						vp8FilterNormalEdge(vPlane, uy*uvStride+ux, 1, uvStride, 8, mbLim, ilim, hevThresh, true)
					}
					if filterSub {
						vp8FilterNormalEdge(yPlane, yy*yStride+yx+4, 1, yStride, 16, subLim, ilim, hevThresh, false)
						vp8FilterNormalEdge(yPlane, yy*yStride+yx+8, 1, yStride, 16, subLim, ilim, hevThresh, false)
						vp8FilterNormalEdge(yPlane, yy*yStride+yx+12, 1, yStride, 16, subLim, ilim, hevThresh, false)
						vp8FilterNormalEdge(uPlane, uy*uvStride+ux+4, 1, uvStride, 8, subLim, ilim, hevThresh, false)
						vp8FilterNormalEdge(vPlane, uy*uvStride+ux+4, 1, uvStride, 8, subLim, ilim, hevThresh, false)
					}
					if mbY > 0 {
						vp8FilterNormalEdge(yPlane, yy*yStride+yx, yStride, 1, 16, mbLim, ilim, hevThresh, true)
						vp8FilterNormalEdge(uPlane, uy*uvStride+ux, uvStride, 1, 8, mbLim, ilim, hevThresh, true)
						vp8FilterNormalEdge(vPlane, uy*uvStride+ux, uvStride, 1, 8, mbLim, ilim, hevThresh, true)
					}
					if filterSub {
						vp8FilterNormalEdge(yPlane, (yy+4)*yStride+yx, yStride, 1, 16, subLim, ilim, hevThresh, false)
						vp8FilterNormalEdge(yPlane, (yy+8)*yStride+yx, yStride, 1, 16, subLim, ilim, hevThresh, false)
						vp8FilterNormalEdge(yPlane, (yy+12)*yStride+yx, yStride, 1, 16, subLim, ilim, hevThresh, false)
						vp8FilterNormalEdge(uPlane, (uy+4)*uvStride+ux, uvStride, 1, 8, subLim, ilim, hevThresh, false)
						vp8FilterNormalEdge(vPlane, (uy+4)*uvStride+ux, uvStride, 1, 8, subLim, ilim, hevThresh, false)
					}
				}
			}
		}
	}

	// Convert YUV420 (BT.601) to dense 0-origin *image.NRGBA.
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		yRow := y * yStride
		uvRow := (y >> 1) * uvStride
		dstRow := y * img.Stride
		for x := 0; x < width; x++ {
			yy := int32(yPlane[yRow+x]) - 16
			cb := int32(uPlane[uvRow+(x>>1)]) - 128
			cr := int32(vPlane[uvRow+(x>>1)]) - 128
			y1 := 19077 * yy
			r := (y1 + 26149*cr + 8192) >> 14
			g := (y1 - 6419*cb - 13320*cr + 8192) >> 14
			b := (y1 + 33050*cb + 8192) >> 14
			o := dstRow + x*4
			img.Pix[o] = vp8ClampByte(r)
			img.Pix[o+1] = vp8ClampByte(g)
			img.Pix[o+2] = vp8ClampByte(b)
			img.Pix[o+3] = 255
		}
	}
	return img, nil
}
