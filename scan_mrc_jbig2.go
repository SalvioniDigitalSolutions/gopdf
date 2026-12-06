package gopdf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"os"
	"runtime"

	"github.com/SalvioniDigitalSolutions/gopdf/internal/ccitt"
)

// Pure-Go JBIG2 generic-region MMR encoder (ITU-T T.88 / ISO 32000-1 §7.4.7)
// and 3-layer Mixed Raster Content (MRC, ISO 32000-1 §8.9.6.3) backdrop
// compositor.

// encodeJBIG2GenericMMR encodes a 1-byte-per-pixel binary mask (0 = white,
// non-zero = black; len >= w*h) into a spec-compliant embedded-PDF JBIG2 stream
// consisting of:
//   - Segment 0: Page Information (type 48, 19 bytes, default pixel = white)
//   - Segment 1: Immediate Lossless Generic Region (type 39, MMR-coded via T.6)
//   - Segment 2: End of Page (type 49)
//   - Segment 3: End of File (type 51)
//
// Every emitted stream decodes pixel-identically via decodeJBIG2(out, nil, w, h).
func encodeJBIG2GenericMMR(mask []byte, w, h int) ([]byte, error) {
	if w <= 0 || h <= 0 {
		return nil, errors.New("gopdf: JBIG2 encode requires positive width and height")
	}
	if w > 1<<16 || h > 1<<16 || int64(w)*int64(h) > 1<<28 {
		return nil, fmt.Errorf("gopdf: JBIG2 encode dimensions %dx%d out of range", w, h)
	}
	nPix := w * h
	if len(mask) < nPix {
		return nil, fmt.Errorf("gopdf: JBIG2 mask too short (%d bytes, need %d)", len(mask), nPix)
	}

	// Normalize to strict 0/1 pixels as required by ccitt.EncodeMMR.
	pix := make([]byte, nPix)
	for i := 0; i < nPix; i++ {
		if mask[i] != 0 {
			pix[i] = 1
		}
	}

	mmrData := ccitt.EncodeMMR(pix, w, h, true)

	var out bytes.Buffer
	out.Grow(64 + len(mmrData))

	// Segment 0: Page Information Segment (type 48, ITU-T T.88 §7.4.8).
	var pageInfo [19]byte
	binary.BigEndian.PutUint32(pageInfo[0:4], uint32(w))
	binary.BigEndian.PutUint32(pageInfo[4:8], uint32(h))
	// Bytes 8..15: X/Y resolution = 0 (unspecified).
	// Byte 16: flags = 0x01 (eventually lossless, default pixel = 0 white, OR).
	pageInfo[16] = 0x01
	// Bytes 17..18: striping info = 0 (not striped).
	writeJBIG2Segment(&out, 0, 48, 1, pageInfo[:])

	// Segment 1: Immediate Lossless Generic Region Segment (type 39, §7.4.6).
	regPayload := make([]byte, 18+len(mmrData))
	binary.BigEndian.PutUint32(regPayload[0:4], uint32(w))
	binary.BigEndian.PutUint32(regPayload[4:8], uint32(h))
	// Bytes 8..15: X=0, Y=0.
	// Byte 16: external combination operator = 0 (OR).
	regPayload[16] = 0x00
	// Byte 17: generic region flags: bit 0 = 1 (MMR coding).
	regPayload[17] = 0x01
	copy(regPayload[18:], mmrData)
	writeJBIG2Segment(&out, 1, 39, 1, regPayload)

	// Segment 2: End of Page Segment (type 49, §7.4.9).
	writeJBIG2Segment(&out, 2, 49, 1, nil)

	// Segment 3: End of File Segment (type 51, §7.4.11).
	writeJBIG2Segment(&out, 3, 51, 0, nil)

	return out.Bytes(), nil
}

// writeJBIG2Segment appends one JBIG2 segment header (1-byte page association,
// 0 referred-to segments) followed by payload.
func writeJBIG2Segment(dst *bytes.Buffer, segNum uint32, kind byte, pageAssoc byte, payload []byte) {
	var hdr [11]byte
	binary.BigEndian.PutUint32(hdr[0:4], segNum)
	hdr[4] = kind & 0x3F // 1-byte page association (bit 6 = 0)
	hdr[5] = 0x00        // 0 referred-to segments (short form)
	hdr[6] = pageAssoc
	binary.BigEndian.PutUint32(hdr[7:11], uint32(len(payload)))
	dst.Write(hdr[:])
	if len(payload) > 0 {
		dst.Write(payload)
	}
}

// ensureAnonymousSpool attaches a self-cleaning media spool to doc when
// doc.mediaSpool is nil, allowing pre-encoded JBIG2 streams to serialize raw
// through Document.images without double Flate compression and without leaking
// temporary files on disk.
func ensureAnonymousSpool(doc *Document) (*mediaSpooler, error) {
	if doc.mediaSpool != nil && doc.mediaSpool.file != nil {
		return doc.mediaSpool, nil
	}
	f, err := os.CreateTemp("", "gopdf-jbig2-*")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	// Immediately unlink on Unix so the OS reclaims space automatically even if
	// doc.Close() is never called; keep path for cleanup on OSes that reject
	// removing an open file.
	if remErr := os.Remove(path); remErr == nil {
		path = ""
	}
	sp := &mediaSpooler{file: f, path: path}
	runtime.SetFinalizer(sp, func(m *mediaSpooler) {
		if m.file != nil {
			_ = m.file.Close()
			m.file = nil
		}
		if m.path != "" {
			_ = os.Remove(m.path)
			m.path = ""
		}
	})
	doc.mediaSpool = sp
	return sp, nil
}

// addJBIG2MaskImage encodes mask (1 byte per pixel: 0 = white, non-zero = black)
// using encodeJBIG2GenericMMR and embeds it into doc as a 1-bit
// /Filter /JBIG2Decode /ColorSpace /DeviceGray /BitsPerComponent 1 Image
// XObject. It integrates seamlessly with MediaSpool when enabled and returns an
// Image ready for Page.DrawImage.
func addJBIG2MaskImage(doc *Document, mask []byte, w, h int) (Image, error) {
	if doc == nil {
		return Image{}, errors.New("gopdf: nil document")
	}
	encoded, err := encodeJBIG2GenericMMR(mask, w, h)
	if err != nil {
		return Image{}, err
	}

	// Emits exact PDF dictionary keys:
	//   /ColorSpace /DeviceGray /Filter /JBIG2Decode /BitsPerComponent 1
	const csAndFilter = "DeviceGray /Filter /JBIG2Decode"

	imgData := &imageData{
		width:       w,
		height:      h,
		colorSpace:  csAndFilter,
		bitsPerComp: 1,
	}

	if doc.mediaSpool != nil && doc.mediaSpool.file != nil {
		off, n, err := doc.mediaSpool.write(encoded)
		if err != nil {
			return Image{}, fmt.Errorf("gopdf: spooling JBIG2 image: %w", err)
		}
		imgData.spoolOff = off
		imgData.spoolLen = n
		imgData.spoolCompressed = false
	} else if !doc.Compress {
		imgData.data = encoded
	} else {
		sp, err := ensureAnonymousSpool(doc)
		if err != nil {
			return Image{}, fmt.Errorf("gopdf: preparing JBIG2 stream: %w", err)
		}
		off, n, err := sp.write(encoded)
		if err != nil {
			return Image{}, fmt.Errorf("gopdf: spooling JBIG2 stream: %w", err)
		}
		imgData.spoolOff = off
		imgData.spoolLen = n
		imgData.spoolCompressed = false
	}

	doc.images = append(doc.images, imgData)
	return Image{
		index:  len(doc.images) - 1,
		width:  w,
		height: h,
	}, nil
}

// mrcBackdropLayers holds the 3-layer Mixed Raster Content (MRC) XObjects
// registered on a Document (or a single-layer fallback when MRC would not
// shrink the page) plus quantitative compression diagnostics.
type mrcBackdropLayers struct {
	bgImg        *Image
	fgRawRef     rawRef
	maskRawRef   rawRef
	fallbackImg  *Image
	usedFallback bool

	width, height int
	bgW, bgH      int
	fgW, fgH      int
	maskCodec     string // "JBIG2Decode" or "CCITTFaxDecode"
	maskBytes     int
	bgBytes       int
	fgBytes       int
	totalMRCBytes int
	baselineBytes int
	savingsRatio  float64 // totalMRCBytes / baselineBytes (< 1.0 indicates shrinkage)
	fgCoverage    float64
}

// encodeMRCBackdrop separates img into a 3-layer Mixed Raster Content (MRC)
// representation and registers the layers on doc:
//  1. Crisp full-DPI 1-bit foreground mask (JBIG2Decode when useJBIG2 is true,
//     otherwise CCITTFaxDecode Group 4 /K -1) attached as an explicit /Mask
//     ImageMask XObject.
//  2. Smooth inpainted low-DPI background layer (at bgDPI, JPEG or Flate,
//     picking whichever is smaller).
//  3. Dilated low-DPI foreground color layer (at fgDPI, JPEG or Flate, picking
//     whichever is smaller) composited over the background through /Mask.
//
// If the image has negligible foreground or MRC does not reduce byte size
// compared to single-layer encoding, encodeMRCBackdrop automatically falls back
// to a single crisp layer while still reporting exact telemetry and
// savingsRatio.
func encodeMRCBackdrop(doc *Document, img *image.NRGBA, bg [3]uint8, bgDPI, fgDPI, srcDPI float64, useJBIG2 bool) (*mrcBackdropLayers, error) {
	if doc == nil {
		return nil, errors.New("gopdf: nil document")
	}
	if img == nil {
		return nil, errors.New("gopdf: nil image")
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, errors.New("gopdf: empty image bounds")
	}
	if b.Min.X != 0 || b.Min.Y != 0 {
		img = toNRGBA(img)
	}

	if srcDPI <= 0 {
		srcDPI = 300
	}
	if bgDPI <= 0 {
		bgDPI = math.Min(srcDPI, 100)
	} else if bgDPI > srcDPI {
		bgDPI = srcDPI
	}
	if fgDPI <= 0 {
		fgDPI = math.Min(srcDPI, 100)
	} else if fgDPI > srcDPI {
		fgDPI = srcDPI
	}

	// Compute single-layer baseline size at full resolution for savings check.
	baseData, baseIsJPEG, err := mrcEncodeColorLayer(img, 88)
	if err != nil {
		return nil, err
	}
	baselineBytes := len(baseData)
	if baselineBytes < 1 {
		baselineBytes = 1
	}

	// 1. Separate crisp foreground ink/graphics from background.
	mask, fgCount := extractMRCForegroundMask(img, bg)
	fgCoverage := float64(fgCount) / float64(w*h)

	layers := &mrcBackdropLayers{
		width:         w,
		height:        h,
		baselineBytes: baselineBytes,
		fgCoverage:    fgCoverage,
	}

	makeFallback := func() (*mrcBackdropLayers, error) {
		var fb *Image
		if baseIsJPEG {
			fb, err = doc.AddImageReader(bytes.NewReader(baseData))
		} else {
			fb, err = doc.AddImage(img)
		}
		if err != nil {
			return nil, err
		}
		layers.usedFallback = true
		layers.fallbackImg = fb
		if layers.totalMRCBytes == 0 {
			layers.totalMRCBytes = baselineBytes
			layers.savingsRatio = 1.0
		}
		return layers, nil
	}

	// Uniform background or nearly full-frame photo: fall back cleanly.
	if fgCount == 0 || fgCoverage > 0.90 {
		return makeFallback()
	}

	// 2. Build smooth inpainted background layer and downsample to bgDPI.
	bgFull := inpaintMRCBackground(img, mask, bg)
	bgLayer := downsampleBackdropNRGBA(bgFull, srcDPI, bgDPI)
	bgData, bgIsJPEG, err := mrcEncodeColorLayer(bgLayer, 78)
	if err != nil {
		return nil, err
	}

	// 3. Build dilated foreground color layer and downsample to fgDPI.
	fgFull := dilateMRCForeground(img, mask)
	fgLayer := downsampleBackdropNRGBA(fgFull, srcDPI, fgDPI)
	fgData, fgIsJPEG, err := mrcEncodeColorLayer(fgLayer, 80)
	if err != nil {
		return nil, err
	}

	// 4. Encode crisp full-DPI 1-bit mask via JBIG2 or CCITT Group 4.
	var (
		maskEncoded []byte
		maskDict    Dict
		maskCodec   string
	)
	if useJBIG2 {
		maskEncoded, err = encodeJBIG2GenericMMR(mask, w, h)
		if err != nil {
			return nil, err
		}
		maskCodec = "JBIG2Decode"
		maskDict = Dict{
			"Type":             Name("XObject"),
			"Subtype":          Name("Image"),
			"ImageMask":        true,
			"Width":            int64(w),
			"Height":           int64(h),
			"BitsPerComponent": int64(1),
			"Filter":           Name("JBIG2Decode"),
		}
	} else {
		maskEncoded = ccitt.EncodeMMR(mask, w, h, true)
		maskCodec = "CCITTFaxDecode"
		maskDict = Dict{
			"Type":             Name("XObject"),
			"Subtype":          Name("Image"),
			"ImageMask":        true,
			"Width":            int64(w),
			"Height":           int64(h),
			"BitsPerComponent": int64(1),
			"Filter":           Name("CCITTFaxDecode"),
			"DecodeParms": Dict{
				"K":        int64(-1),
				"Columns":  int64(w),
				"Rows":     int64(h),
				"BlackIs1": false,
			},
		}
	}

	totalMRC := len(maskEncoded) + len(bgData) + len(fgData)
	layers.bgW, layers.bgH = bgLayer.Bounds().Dx(), bgLayer.Bounds().Dy()
	layers.fgW, layers.fgH = fgLayer.Bounds().Dx(), fgLayer.Bounds().Dy()
	layers.maskCodec = maskCodec
	layers.maskBytes = len(maskEncoded)
	layers.bgBytes = len(bgData)
	layers.fgBytes = len(fgData)
	layers.totalMRCBytes = totalMRC
	layers.savingsRatio = float64(totalMRC) / float64(baselineBytes)

	// Automatically fall back if 3-layer MRC does not shrink compared to single layer.
	if totalMRC >= baselineBytes {
		return makeFallback()
	}

	// Register Layer 1 (low-DPI background) via Document.AddImage* (supports MediaSpool).
	var bgRef *Image
	if bgIsJPEG {
		bgRef, err = doc.AddImageReader(bytes.NewReader(bgData))
	} else {
		bgRef, err = doc.AddImage(bgLayer)
	}
	if err != nil {
		return nil, err
	}

	// Register Layer 2 (1-bit explicit ImageMask XObject) in doc.raw.
	maskRef := rawRef(len(doc.raw))
	doc.raw = append(doc.raw, &rawStream{
		dict: maskDict,
		data: maskEncoded,
	})

	// Register Layer 3 (dilated low-DPI foreground color XObject referencing /Mask).
	fgFilter := Name("FlateDecode")
	if fgIsJPEG {
		fgFilter = Name("DCTDecode")
	}
	fgRef := rawRef(len(doc.raw))
	doc.raw = append(doc.raw, &rawStream{
		dict: Dict{
			"Type":             Name("XObject"),
			"Subtype":          Name("Image"),
			"Width":            int64(layers.fgW),
			"Height":           int64(layers.fgH),
			"ColorSpace":       Name("DeviceRGB"),
			"BitsPerComponent": int64(8),
			"Filter":           fgFilter,
			"Mask":             maskRef,
		},
		data: fgData,
	})

	layers.bgImg = bgRef
	layers.maskRawRef = maskRef
	layers.fgRawRef = fgRef
	return layers, nil
}

// drawMRCBackdrop composites layers onto p covering (0, 0, pageW, pageH).
// When layers used single-layer fallback, it paints the fallback image cleanly.
// Otherwise it paints the low-DPI background layer first and composites the
// dilated low-DPI foreground color layer clipped through the crisp 1-bit /Mask
// XObject directly on top.
func drawMRCBackdrop(p *Page, layers *mrcBackdropLayers, pageW, pageH float64) {
	if p == nil || layers == nil || pageW <= 0 || pageH <= 0 {
		return
	}
	if layers.usedFallback {
		if layers.fallbackImg != nil {
			p.DrawImage(layers.fallbackImg, 0, 0, pageW, pageH)
		}
		return
	}

	// 1. Paint smooth low-DPI background layer.
	if layers.bgImg != nil {
		p.DrawImage(layers.bgImg, 0, 0, pageW, pageH)
	}

	// 2. Register masked foreground XObject in page resources and paint on top.
	if p.ownResources == nil {
		p.ownResources = Dict{}
	}
	xobjs, ok := p.ownResources["XObject"].(Dict)
	if !ok || xobjs == nil {
		xobjs = Dict{}
		p.ownResources["XObject"] = xobjs
	}
	fgName := fmt.Sprintf("%sMRCFg%d", p.resPrefix, int(layers.fgRawRef)+1)
	xobjs[Name(fgName)] = layers.fgRawRef

	p.op("q %s 0 0 %s 0 0 cm /%s Do Q", fl(pageW), fl(pageH), fgName)
}

// --- MRC layer separation, inpainting, dilation, and layer encoding ---

// extractMRCForegroundMask classifies pixels differing distinctly from bg as
// crisp foreground ink/graphics (1), and background pixels as 0.
func extractMRCForegroundMask(img *image.NRGBA, bg [3]uint8) (mask []byte, fgCount int) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	mask = make([]byte, w*h)
	const threshSq = 38 * 38
	br, bgc, bb := bg[0], bg[1], bg[2]
	for y := 0; y < h; y++ {
		sRow := y * img.Stride
		mRow := y * w
		for x := 0; x < w; x++ {
			o := sRow + x*4
			if colorDistSq(img.Pix[o], img.Pix[o+1], img.Pix[o+2], br, bgc, bb) >= threshSq {
				mask[mRow+x] = 1
				fgCount++
			}
		}
	}
	return mask, fgCount
}

// inpaintMRCBackground fills every mask==1 hole smoothly from surrounding
// mask==0 background pixels via separable horizontal + vertical linear
// interpolation so the low-DPI background layer has no high-frequency ringing.
func inpaintMRCBackground(src *image.NRGBA, mask []byte, bg [3]uint8) *image.NRGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dst := cloneNRGBA(src)

	// Pass 1: Horizontal scanline interpolation into temp RGB buffer + weight.
	hRGB := make([][3]float32, w*h)
	hDist := make([]int32, w*h)
	const infDist = int32(1 << 28)

	leftPos := make([]int, w)
	rightPos := make([]int, w)
	for y := 0; y < h; y++ {
		mRow := y * w
		sRow := y * src.Stride
		last := -1
		for x := 0; x < w; x++ {
			if mask[mRow+x] == 0 {
				last = x
			}
			leftPos[x] = last
		}
		last = -1
		for x := w - 1; x >= 0; x-- {
			if mask[mRow+x] == 0 {
				last = x
			}
			rightPos[x] = last
		}
		for x := 0; x < w; x++ {
			idx := mRow + x
			if mask[idx] == 0 {
				hDist[idx] = 0
				continue
			}
			lp, rp := leftPos[x], rightPos[x]
			switch {
			case lp >= 0 && rp >= 0:
				dl := x - lp
				dr := rp - x
				t := float32(dl) / float32(dl+dr)
				om := 1 - t
				ol := sRow + lp*4
				or := sRow + rp*4
				hRGB[idx] = [3]float32{
					float32(src.Pix[ol])*om + float32(src.Pix[or])*t,
					float32(src.Pix[ol+1])*om + float32(src.Pix[or+1])*t,
					float32(src.Pix[ol+2])*om + float32(src.Pix[or+2])*t,
				}
				if dl < dr {
					hDist[idx] = int32(dl)
				} else {
					hDist[idx] = int32(dr)
				}
			case lp >= 0:
				ol := sRow + lp*4
				hRGB[idx] = [3]float32{float32(src.Pix[ol]), float32(src.Pix[ol+1]), float32(src.Pix[ol+2])}
				hDist[idx] = int32(x - lp)
			case rp >= 0:
				or := sRow + rp*4
				hRGB[idx] = [3]float32{float32(src.Pix[or]), float32(src.Pix[or+1]), float32(src.Pix[or+2])}
				hDist[idx] = int32(rp - x)
			default:
				hDist[idx] = infDist
			}
		}
	}

	// Pass 2: Vertical scanline interpolation blended with horizontal estimate.
	upPos := make([]int, h)
	dnPos := make([]int, h)
	for x := 0; x < w; x++ {
		last := -1
		for y := 0; y < h; y++ {
			if mask[y*w+x] == 0 {
				last = y
			}
			upPos[y] = last
		}
		last = -1
		for y := h - 1; y >= 0; y-- {
			if mask[y*w+x] == 0 {
				last = y
			}
			dnPos[y] = last
		}
		for y := 0; y < h; y++ {
			idx := y*w + x
			if mask[idx] == 0 {
				continue
			}
			up, dn := upPos[y], dnPos[y]
			var vRGB [3]float32
			vD := infDist
			switch {
			case up >= 0 && dn >= 0:
				du := y - up
				dd := dn - y
				t := float32(du) / float32(du+dd)
				om := 1 - t
				ou := up*src.Stride + x*4
				od := dn*src.Stride + x*4
				vRGB = [3]float32{
					float32(src.Pix[ou])*om + float32(src.Pix[od])*t,
					float32(src.Pix[ou+1])*om + float32(src.Pix[od+1])*t,
					float32(src.Pix[ou+2])*om + float32(src.Pix[od+2])*t,
				}
				if du < dd {
					vD = int32(du)
				} else {
					vD = int32(dd)
				}
			case up >= 0:
				ou := up*src.Stride + x*4
				vRGB = [3]float32{float32(src.Pix[ou]), float32(src.Pix[ou+1]), float32(src.Pix[ou+2])}
				vD = int32(y - up)
			case dn >= 0:
				od := dn*src.Stride + x*4
				vRGB = [3]float32{float32(src.Pix[od]), float32(src.Pix[od+1]), float32(src.Pix[od+2])}
				vD = int32(dn - y)
			}

			do := y*dst.Stride + x*4
			hd := hDist[idx]
			switch {
			case hd < infDist && vD < infDist:
				wh := 1.0 / float32(hd+1)
				wv := 1.0 / float32(vD+1)
				inv := 1.0 / (wh + wv)
				dst.Pix[do] = clampByte(float64((hRGB[idx][0]*wh + vRGB[0]*wv) * inv))
				dst.Pix[do+1] = clampByte(float64((hRGB[idx][1]*wh + vRGB[1]*wv) * inv))
				dst.Pix[do+2] = clampByte(float64((hRGB[idx][2]*wh + vRGB[2]*wv) * inv))
			case hd < infDist:
				dst.Pix[do] = clampByte(float64(hRGB[idx][0]))
				dst.Pix[do+1] = clampByte(float64(hRGB[idx][1]))
				dst.Pix[do+2] = clampByte(float64(hRGB[idx][2]))
			case vD < infDist:
				dst.Pix[do] = clampByte(float64(vRGB[0]))
				dst.Pix[do+1] = clampByte(float64(vRGB[1]))
				dst.Pix[do+2] = clampByte(float64(vRGB[2]))
			default:
				dst.Pix[do] = bg[0]
				dst.Pix[do+1] = bg[1]
				dst.Pix[do+2] = bg[2]
			}
			dst.Pix[do+3] = 255
		}
	}
	return dst
}

// dilateMRCForeground propagates nearest mask==1 foreground colors across
// mask==0 regions in O(w*h) time via a 2-pass Chamfer distance transform so
// downsampling the foreground color layer never bleeds paper background into
// thin colored strokes.
func dilateMRCForeground(src *image.NRGBA, mask []byte) *image.NRGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	dist := make([]int32, w*h)
	const inf = int32(1 << 28)

	for y := 0; y < h; y++ {
		mRow := y * w
		sRow := y * src.Stride
		dRow := y * dst.Stride
		for x := 0; x < w; x++ {
			idx := mRow + x
			do := dRow + x*4
			if mask[idx] != 0 {
				so := sRow + x*4
				dst.Pix[do] = src.Pix[so]
				dst.Pix[do+1] = src.Pix[so+1]
				dst.Pix[do+2] = src.Pix[so+2]
				dst.Pix[do+3] = 255
				dist[idx] = 0
			} else {
				dst.Pix[do+3] = 255
				dist[idx] = inf
			}
		}
	}

	relax := func(x, y, nx, ny int, step int32) {
		nIdx := ny*w + nx
		cand := dist[nIdx] + step
		idx := y*w + x
		if cand < dist[idx] {
			dist[idx] = cand
			do := y*dst.Stride + x*4
			no := ny*dst.Stride + nx*4
			dst.Pix[do] = dst.Pix[no]
			dst.Pix[do+1] = dst.Pix[no+1]
			dst.Pix[do+2] = dst.Pix[no+2]
		}
	}

	// Forward pass (top-left -> bottom-right).
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if dist[y*w+x] == 0 {
				continue
			}
			if x > 0 {
				relax(x, y, x-1, y, 2)
			}
			if y > 0 {
				relax(x, y, x, y-1, 2)
				if x > 0 {
					relax(x, y, x-1, y-1, 3)
				}
				if x+1 < w {
					relax(x, y, x+1, y-1, 3)
				}
			}
		}
	}

	// Backward pass (bottom-right -> top-left).
	for y := h - 1; y >= 0; y-- {
		for x := w - 1; x >= 0; x-- {
			if dist[y*w+x] == 0 {
				continue
			}
			if x+1 < w {
				relax(x, y, x+1, y, 2)
			}
			if y+1 < h {
				relax(x, y, x, y+1, 2)
				if x+1 < w {
					relax(x, y, x+1, y+1, 3)
				}
				if x > 0 {
					relax(x, y, x-1, y+1, 3)
				}
			}
		}
	}
	return dst
}

// mrcEncodeColorLayer encodes img into either JPEG (at quality) or Flate RGB,
// returning whichever representation is smaller in bytes.
func mrcEncodeColorLayer(img *image.NRGBA, quality int) (encoded []byte, isJPEG bool, err error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	rawRGB := make([]byte, w*h*3)
	for y := 0; y < h; y++ {
		sRow := y * img.Stride
		dRow := y * w * 3
		for x := 0; x < w; x++ {
			so := sRow + x*4
			do := dRow + x*3
			rawRGB[do] = img.Pix[so]
			rawRGB[do+1] = img.Pix[so+1]
			rawRGB[do+2] = img.Pix[so+2]
		}
	}
	flateBytes, flateErr := flateCompress(rawRGB)

	var jpgBuf bytes.Buffer
	jpgErr := jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: quality})

	switch {
	case jpgErr == nil && flateErr == nil:
		if jpgBuf.Len() <= len(flateBytes) {
			return jpgBuf.Bytes(), true, nil
		}
		return flateBytes, false, nil
	case jpgErr == nil:
		return jpgBuf.Bytes(), true, nil
	case flateErr == nil:
		return flateBytes, false, nil
	default:
		return nil, false, jpgErr
	}
}
