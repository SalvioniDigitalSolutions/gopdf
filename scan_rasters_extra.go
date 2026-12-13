package gopdf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxExtraRasterPixels uint64 = 200_000_000

// ============================================================================
// Pure-Go BMP Decoder (BITMAPINFOHEADER / V4 / V5, 1/4/8/16/24/32-bit)
// ============================================================================

const (
	bmpCompressionRGB            = 0
	bmpCompressionBitfields      = 3
	bmpCompressionAlphaBitfields = 6
)

// decodeBMP decodes an uncompressed BMP image (BITMAPINFOHEADER, BITMAPV2/V3,
// BITMAPV4HEADER, BITMAPV5HEADER; 1/4/8/16/24/32-bit BI_RGB & BI_BITFIELDS;
// bottom-up and top-down scanlines) into a dense 0-origin *image.NRGBA and
// extracts its DPI from XPelsPerMeter/YPelsPerMeter (0 if unset).
func decodeBMP(data []byte) (*image.NRGBA, float64, error) {
	if len(data) < 54 {
		return nil, 0, errors.New("bmp: data too short")
	}
	if data[0] != 'B' || data[1] != 'M' {
		return nil, 0, errors.New("bmp: invalid signature (expected BM)")
	}

	pixelOffU := binary.LittleEndian.Uint32(data[10:14])
	dibSizeU := binary.LittleEndian.Uint32(data[14:18])
	if dibSizeU < 40 {
		return nil, 0, fmt.Errorf("bmp: unsupported DIB header size %d (expected >= 40)", dibSizeU)
	}
	if uint64(14)+uint64(dibSizeU) > uint64(len(data)) {
		return nil, 0, errors.New("bmp: truncated DIB header")
	}
	dibSize := int(dibSizeU)

	rawW := int32(binary.LittleEndian.Uint32(data[18:22]))
	rawH := int32(binary.LittleEndian.Uint32(data[22:26]))
	if rawW <= 0 || rawH == 0 || rawH == math.MinInt32 {
		return nil, 0, fmt.Errorf("bmp: invalid dimensions %dx%d", rawW, rawH)
	}
	width := int(rawW)
	topDown := rawH < 0
	height := int(rawH)
	if topDown {
		height = -height
	}
	if uint64(width)*uint64(height) > maxExtraRasterPixels {
		return nil, 0, fmt.Errorf("bmp: image dimensions %dx%d exceed safety limit", width, height)
	}

	planes := binary.LittleEndian.Uint16(data[26:28])
	if planes != 1 {
		return nil, 0, fmt.Errorf("bmp: invalid plane count %d", planes)
	}
	bpp := int(binary.LittleEndian.Uint16(data[28:30]))
	compression := binary.LittleEndian.Uint32(data[30:34])
	xPPM := int32(binary.LittleEndian.Uint32(data[38:42]))
	yPPM := int32(binary.LittleEndian.Uint32(data[42:46]))
	clrUsed := binary.LittleEndian.Uint32(data[46:50])

	switch bpp {
	case 1, 4, 8, 16, 24, 32:
	default:
		return nil, 0, fmt.Errorf("bmp: unsupported bits per pixel %d", bpp)
	}

	switch compression {
	case bmpCompressionRGB:
	case bmpCompressionBitfields, bmpCompressionAlphaBitfields:
		if bpp != 16 && bpp != 32 {
			return nil, 0, fmt.Errorf("bmp: bitfields compression unsupported for %d-bit BMP", bpp)
		}
	default:
		return nil, 0, fmt.Errorf("bmp: unsupported compression method %d", compression)
	}

	if uint64(pixelOffU) < uint64(14)+uint64(dibSizeU) || uint64(pixelOffU) > uint64(len(data)) {
		return nil, 0, fmt.Errorf("bmp: invalid pixel data offset %d", pixelOffU)
	}
	pixelOff := int(pixelOffU)

	// Extract DPI from pixels-per-meter metadata (1 inch = 0.0254 m).
	var dpi float64
	var xDPI, yDPI float64
	if xPPM > 0 {
		xDPI = float64(xPPM) * 0.0254
	}
	if yPPM > 0 {
		yDPI = float64(yPPM) * 0.0254
	}
	if xDPI > 0 && yDPI > 0 {
		dpi = math.Round(((xDPI+yDPI)*0.5)*100) / 100
	} else if xDPI > 0 {
		dpi = math.Round(xDPI*100) / 100
	} else if yDPI > 0 {
		dpi = math.Round(yDPI*100) / 100
	}

	// Read optional bitfield masks for 16/32-bit BI_BITFIELDS or V4/V5 headers.
	var rMask, gMask, bMask, aMask uint32
	useMasks := compression == bmpCompressionBitfields || compression == bmpCompressionAlphaBitfields
	if useMasks {
		// Masks sit at file offsets 54, 58, 62 (and optional alpha at 66) for both
		// BITMAPINFOHEADER + trailing masks and BITMAPV3/V4/V5 headers.
		if len(data) < 66 {
			return nil, 0, errors.New("bmp: truncated bitfield masks")
		}
		rMask = binary.LittleEndian.Uint32(data[54:58])
		gMask = binary.LittleEndian.Uint32(data[58:62])
		bMask = binary.LittleEndian.Uint32(data[62:66])
		if (dibSize >= 56 || compression == bmpCompressionAlphaBitfields) && len(data) >= 70 {
			aMask = binary.LittleEndian.Uint32(data[66:70])
		}
	} else if bpp == 16 {
		// Default 16-bit BI_RGB is X1R5G5B5.
		rMask = 0x7C00
		gMask = 0x03E0
		bMask = 0x001F
		aMask = 0
		useMasks = true
	}

	// Read color palette for indexed formats (1/4/8-bit).
	var palette []color.NRGBA
	if bpp <= 8 {
		palStart := 14 + dibSize
		maxAvail := (pixelOff - palStart) / 4
		numColors := maxAvail
		if clrUsed == 0 {
			defColors := 1 << uint(bpp)
			if defColors < numColors {
				numColors = defColors
			}
		} else if uint64(clrUsed) < uint64(numColors) {
			numColors = int(clrUsed)
		}
		if numColors > 0 {
			palette = make([]color.NRGBA, numColors)
			for i := 0; i < numColors; i++ {
				off := palStart + i*4
				palette[i] = color.NRGBA{
					R: data[off+2],
					G: data[off+1],
					B: data[off],
					A: 255,
				}
			}
		} else if bpp == 1 {
			palette = []color.NRGBA{{0, 0, 0, 255}, {255, 255, 255, 255}}
		}
	}

	// Each BMP scanline is padded to a 4-byte boundary.
	minRowBytesU := (uint64(width)*uint64(bpp) + 7) / 8
	rowBytesU := ((uint64(width)*uint64(bpp) + 31) / 32) * 4
	neededU := uint64(pixelOff) + uint64(height-1)*rowBytesU + minRowBytesU
	if neededU > uint64(len(data)) {
		return nil, 0, errors.New("bmp: truncated pixel data")
	}
	rowBytes := int(rowBytesU)

	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	anyNonZeroAlpha := false
	hasExplicitAlpha := bpp == 32 && (!useMasks || aMask != 0)

	for srcRow := 0; srcRow < height; srcRow++ {
		dstY := height - 1 - srcRow
		if topDown {
			dstY = srcRow
		}
		rowStart := pixelOff + srcRow*rowBytes
		dstOff := dstY * img.Stride

		switch bpp {
		case 1:
			for x := 0; x < width; x++ {
				idx := int((data[rowStart+x/8] >> uint(7-(x%8))) & 1)
				c := paletteLookup(palette, idx)
				o := dstOff + x*4
				img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = c.R, c.G, c.B, 255
			}
		case 4:
			for x := 0; x < width; x++ {
				b := data[rowStart+x/2]
				var idx int
				if x%2 == 0 {
					idx = int((b >> 4) & 0x0F)
				} else {
					idx = int(b & 0x0F)
				}
				c := paletteLookup(palette, idx)
				o := dstOff + x*4
				img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = c.R, c.G, c.B, 255
			}
		case 8:
			for x := 0; x < width; x++ {
				c := paletteLookup(palette, int(data[rowStart+x]))
				o := dstOff + x*4
				img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = c.R, c.G, c.B, 255
			}
		case 16:
			for x := 0; x < width; x++ {
				v := uint32(binary.LittleEndian.Uint16(data[rowStart+x*2 : rowStart+x*2+2]))
				r := extractBitfieldChannel(v, rMask)
				g := extractBitfieldChannel(v, gMask)
				b := extractBitfieldChannel(v, bMask)
				a := uint8(255)
				if aMask != 0 {
					a = extractBitfieldChannel(v, aMask)
				}
				o := dstOff + x*4
				img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = r, g, b, a
			}
		case 24:
			for x := 0; x < width; x++ {
				p := rowStart + x*3
				o := dstOff + x*4
				img.Pix[o] = data[p+2]
				img.Pix[o+1] = data[p+1]
				img.Pix[o+2] = data[p]
				img.Pix[o+3] = 255
			}
		case 32:
			for x := 0; x < width; x++ {
				p := rowStart + x*4
				o := dstOff + x*4
				if useMasks {
					v := binary.LittleEndian.Uint32(data[p : p+4])
					img.Pix[o] = extractBitfieldChannel(v, rMask)
					img.Pix[o+1] = extractBitfieldChannel(v, gMask)
					img.Pix[o+2] = extractBitfieldChannel(v, bMask)
					if aMask != 0 {
						a := extractBitfieldChannel(v, aMask)
						if a != 0 {
							anyNonZeroAlpha = true
						}
						img.Pix[o+3] = a
					} else {
						img.Pix[o+3] = 255
					}
				} else {
					a := data[p+3]
					if a != 0 {
						anyNonZeroAlpha = true
					}
					img.Pix[o] = data[p+2]
					img.Pix[o+1] = data[p+1]
					img.Pix[o+2] = data[p]
					img.Pix[o+3] = a
				}
			}
		}
	}

	// Many 32-bit BI_RGB/BGRX BMP writers leave the 4th channel zeroed across
	// every pixel; normalize all-zero alpha to opaque 255 so the image isn't invisible.
	if hasExplicitAlpha && !anyNonZeroAlpha {
		for i := 3; i < len(img.Pix); i += 4 {
			img.Pix[i] = 255
		}
	}

	return img, dpi, nil
}

func paletteLookup(pal []color.NRGBA, idx int) color.NRGBA {
	if idx >= 0 && idx < len(pal) {
		return pal[idx]
	}
	return color.NRGBA{0, 0, 0, 255}
}

func extractBitfieldChannel(v, mask uint32) uint8 {
	if mask == 0 {
		return 0
	}
	shift := bits.TrailingZeros32(mask)
	m := mask >> uint(shift)
	if m == 0 {
		return 0
	}
	val := (v & mask) >> uint(shift)
	if m == 255 {
		return uint8(val)
	}
	return uint8((uint64(val)*255 + uint64(m)/2) / uint64(m))
}

// ============================================================================
// Pure-Go GIF Decoder (Single & Multi-Frame Disposal Compositing)
// ============================================================================

const maxGIFFrames = 256

// prescanGIFBounds inspects the GIF logical screen and frame descriptors before
// gif.DecodeAll allocates frame buffers, rejecting frame-count and aggregate
// pixel bombs upfront.
func prescanGIFBounds(data []byte, canvasW, canvasH uint64) error {
	if len(data) < 13 {
		return errors.New("gif decode: truncated header")
	}
	pos := 13
	packed := data[10]
	if packed&0x80 != 0 {
		gctBytes := 3 << uint((packed&7)+1)
		if gctBytes > len(data)-pos {
			return errors.New("gif decode: truncated global color table")
		}
		pos += gctBytes
	}
	skipSubBlocks := func() bool {
		for pos < len(data) {
			sz := int(data[pos])
			pos++
			if sz == 0 {
				return true
			}
			if sz > len(data)-pos {
				return false
			}
			pos += sz
		}
		return false
	}
	var frames int
	var totalCanvasPix, totalFramePix uint64
	for pos < len(data) {
		b := data[pos]
		pos++
		switch b {
		case 0x3B: // Trailer
			return nil
		case 0x21: // Extension
			if pos >= len(data) {
				return nil
			}
			pos++ // extension label
			if !skipSubBlocks() {
				return nil
			}
		case 0x2C: // Image Descriptor
			if 9 > len(data)-pos {
				return nil
			}
			left := uint64(binary.LittleEndian.Uint16(data[pos : pos+2]))
			top := uint64(binary.LittleEndian.Uint16(data[pos+2 : pos+4]))
			fw := uint64(binary.LittleEndian.Uint16(data[pos+4 : pos+6]))
			fh := uint64(binary.LittleEndian.Uint16(data[pos+6 : pos+8]))
			lpacked := data[pos+8]
			pos += 9
			frames++
			if frames > maxGIFFrames {
				return fmt.Errorf("gif decode: frame count exceeds safety limit (%d)", maxGIFFrames)
			}
			cw, ch := canvasW, canvasH
			if cw == 0 || ch == 0 {
				cw, ch = left+fw, top+fh
			}
			framePix := fw * fh
			canvasPix := cw * ch
			if framePix > maxExtraRasterPixels || canvasPix > maxExtraRasterPixels ||
				totalFramePix > maxExtraRasterPixels-framePix ||
				totalCanvasPix > maxExtraRasterPixels-canvasPix {
				return fmt.Errorf("gif decode: aggregate pixel count exceeds safety limit")
			}
			totalFramePix += framePix
			totalCanvasPix += canvasPix
			if lpacked&0x80 != 0 {
				lctBytes := 3 << uint((lpacked&7)+1)
				if lctBytes > len(data)-pos {
					return nil
				}
				pos += lctBytes
			}
			if pos >= len(data) {
				return nil
			}
			pos++ // LZW minimum code size
			if !skipSubBlocks() {
				return nil
			}
		default:
			return nil
		}
	}
	return nil
}

// decodeGIFPages decodes single-frame or multi-frame GIF images via stdlib
// image/gif.DecodeAll, properly compositing sub-frame rects and GIF89a disposal
// methods (DisposalNone, DisposalBackground, DisposalPrevious) onto full-canvas
// *image.NRGBA pages.
func decodeGIFPages(data []byte) ([]*image.NRGBA, []float64, error) {
	cfg, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("gif decode: %w", err)
	}
	if cfg.Width < 0 || cfg.Height < 0 || uint64(cfg.Width)*uint64(cfg.Height) > maxExtraRasterPixels {
		return nil, nil, fmt.Errorf("gif decode: canvas %dx%d exceeds safety limit", cfg.Width, cfg.Height)
	}
	if err := prescanGIFBounds(data, uint64(cfg.Width), uint64(cfg.Height)); err != nil {
		return nil, nil, err
	}

	g, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("gif decode: %w", err)
	}
	if len(g.Image) == 0 {
		return nil, nil, errors.New("gif decode: no frames found")
	}
	if len(g.Image) > maxGIFFrames {
		return nil, nil, fmt.Errorf("gif decode: frame count %d exceeds safety limit (%d)", len(g.Image), maxGIFFrames)
	}

	w, h := g.Config.Width, g.Config.Height
	if w <= 0 || h <= 0 {
		b := g.Image[0].Bounds()
		w, h = b.Max.X, b.Max.Y
	}
	if w <= 0 || h <= 0 {
		return nil, nil, errors.New("gif decode: invalid canvas dimensions")
	}
	canvasPix := uint64(w) * uint64(h)
	if canvasPix > maxExtraRasterPixels || uint64(len(g.Image)) > maxExtraRasterPixels/canvasPix {
		return nil, nil, fmt.Errorf("gif decode: %d frames of %dx%d exceed safety limit", len(g.Image), w, h)
	}

	canvas := image.NewNRGBA(image.Rect(0, 0, w, h))
	pages := make([]*image.NRGBA, 0, len(g.Image))
	dpis := make([]float64, 0, len(g.Image))

	var prevPix []byte
	for i, frame := range g.Image {
		disp := byte(gif.DisposalNone)
		if i < len(g.Disposal) {
			disp = g.Disposal[i]
		}
		if disp == gif.DisposalPrevious {
			if len(prevPix) != len(canvas.Pix) {
				prevPix = make([]byte, len(canvas.Pix))
			}
			copy(prevPix, canvas.Pix)
		}

		// Composite non-transparent pixels from frame onto the persistent canvas.
		fb := frame.Bounds().Intersect(canvas.Bounds())
		for y := fb.Min.Y; y < fb.Max.Y; y++ {
			for x := fb.Min.X; x < fb.Max.X; x++ {
				c := color.NRGBAModel.Convert(frame.At(x, y)).(color.NRGBA)
				if c.A == 0 {
					continue
				}
				o := y*canvas.Stride + x*4
				canvas.Pix[o] = c.R
				canvas.Pix[o+1] = c.G
				canvas.Pix[o+2] = c.B
				canvas.Pix[o+3] = c.A
			}
		}

		// Snapshot composited frame as an independent output page.
		snap := image.NewNRGBA(image.Rect(0, 0, w, h))
		copy(snap.Pix, canvas.Pix)
		pages = append(pages, snap)
		dpis = append(dpis, 0)

		// Apply GIF89a post-frame disposal for the subsequent frame.
		switch disp {
		case gif.DisposalBackground:
			for y := fb.Min.Y; y < fb.Max.Y; y++ {
				rowOff := y*canvas.Stride + fb.Min.X*4
				endOff := y*canvas.Stride + fb.Max.X*4
				clear(canvas.Pix[rowOff:endOff])
			}
		case gif.DisposalPrevious:
			copy(canvas.Pix, prevPix)
		}
	}

	return pages, dpis, nil
}

// ============================================================================
// Pure-Go Netpbm / PNM Decoder (P1/P4 PBM, P2/P5 PGM, P3/P6 PPM)
// ============================================================================

type pnmReader struct {
	data []byte
	pos  int
}

func isPNMWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\v' || b == '\f'
}

func (pr *pnmReader) skipSpaceAndComments() {
	for pr.pos < len(pr.data) {
		b := pr.data[pr.pos]
		if isPNMWhitespace(b) {
			pr.pos++
			continue
		}
		if b == '#' {
			for pr.pos < len(pr.data) && pr.data[pr.pos] != '\n' {
				pr.pos++
			}
			continue
		}
		break
	}
}

func (pr *pnmReader) nextToken() (string, error) {
	pr.skipSpaceAndComments()
	if pr.pos >= len(pr.data) {
		return "", errors.New("pnm: unexpected EOF")
	}
	start := pr.pos
	for pr.pos < len(pr.data) && !isPNMWhitespace(pr.data[pr.pos]) && pr.data[pr.pos] != '#' {
		pr.pos++
	}
	return string(pr.data[start:pr.pos]), nil
}

func (pr *pnmReader) nextInt() (int, error) {
	tok, err := pr.nextToken()
	if err != nil {
		return 0, err
	}
	v, err := strconv.Atoi(tok)
	if err != nil {
		return 0, fmt.Errorf("pnm: invalid integer %q: %w", tok, err)
	}
	return v, nil
}

// consumeSingleBinaryDelimiter advances past the single whitespace byte (or
// comment ending at newline) that terminates a binary P4/P5/P6 header without
// consuming binary raster bytes that happen to equal whitespace or '#'.
func (pr *pnmReader) consumeSingleBinaryDelimiter(expectedPayloadBytes int) error {
	if pr.pos >= len(pr.data) {
		return errors.New("pnm: unexpected EOF before binary raster")
	}
	if pr.data[pr.pos] == '#' {
		for pr.pos < len(pr.data) && pr.data[pr.pos] != '\n' {
			pr.pos++
		}
		if pr.pos < len(pr.data) && pr.data[pr.pos] == '\n' {
			pr.pos++
		}
		return nil
	}
	if !isPNMWhitespace(pr.data[pr.pos]) {
		return fmt.Errorf("pnm: expected whitespace after header, got 0x%02x", pr.data[pr.pos])
	}
	// Handle CRLF header endings gracefully without eating a leading 0x0A pixel byte.
	if pr.data[pr.pos] == '\r' && pr.pos+1 < len(pr.data) && pr.data[pr.pos+1] == '\n' &&
		len(pr.data)-(pr.pos+2) >= expectedPayloadBytes {
		pr.pos += 2
		return nil
	}
	pr.pos++
	return nil
}

func scalePNMSample(v, maxVal int) uint8 {
	if v < 0 {
		v = 0
	}
	if v > maxVal {
		v = maxVal
	}
	if maxVal == 255 {
		return uint8(v)
	}
	return uint8((v*255 + maxVal/2) / maxVal)
}

// decodePNM decodes Netpbm ASCII and binary images: PBM (P1/P4), PGM (P2/P5),
// and PPM (P3/P6), supporting '#' comments and arbitrary maxval scaling (1..65535).
func decodePNM(data []byte) (*image.NRGBA, error) {
	if len(data) < 3 {
		return nil, errors.New("pnm: data too short")
	}
	pr := &pnmReader{data: data}
	magic, err := pr.nextToken()
	if err != nil {
		return nil, err
	}
	if len(magic) != 2 || magic[0] != 'P' || magic[1] < '1' || magic[1] > '6' {
		return nil, fmt.Errorf("pnm: unsupported magic %q", magic)
	}

	width, err := pr.nextInt()
	if err != nil {
		return nil, err
	}
	height, err := pr.nextInt()
	if err != nil {
		return nil, err
	}
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("pnm: invalid dimensions %dx%d", width, height)
	}
	if uint64(width)*uint64(height) > maxExtraRasterPixels {
		return nil, fmt.Errorf("pnm: image dimensions %dx%d exceed safety limit", width, height)
	}

	maxVal := 1
	if magic != "P1" && magic != "P4" {
		maxVal, err = pr.nextInt()
		if err != nil {
			return nil, err
		}
		if maxVal < 1 || maxVal > 65535 {
			return nil, fmt.Errorf("pnm: invalid maxval %d (expected 1..65535)", maxVal)
		}
	}

	npix := uint64(width) * uint64(height)
	var img *image.NRGBA

	switch magic {
	case "P1": // ASCII PBM (0 = white, 1 = black; digits may be packed without spaces)
		if uint64(len(pr.data)-pr.pos) < npix {
			return nil, errors.New("pnm: truncated P1 bitmap")
		}
		img = image.NewNRGBA(image.Rect(0, 0, width, height))
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				pr.skipSpaceAndComments()
				if pr.pos >= len(pr.data) {
					return nil, errors.New("pnm: truncated P1 bitmap")
				}
				b := pr.data[pr.pos]
				pr.pos++
				var lum uint8
				switch b {
				case '0':
					lum = 255
				case '1':
					lum = 0
				default:
					return nil, fmt.Errorf("pnm: invalid P1 pixel %q", b)
				}
				o := y*img.Stride + x*4
				img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = lum, lum, lum, 255
			}
		}

	case "P4": // Binary PBM (MSB-first packed bits, padded per row; 1 = black, 0 = white)
		rowBytes := (width + 7) / 8
		neededU := uint64(rowBytes) * uint64(height)
		if neededU > uint64(len(pr.data)-pr.pos) {
			return nil, errors.New("pnm: truncated P4 bitmap")
		}
		needed := int(neededU)
		if err := pr.consumeSingleBinaryDelimiter(needed); err != nil {
			return nil, err
		}
		if len(pr.data)-pr.pos < needed {
			return nil, errors.New("pnm: truncated P4 bitmap")
		}
		img = image.NewNRGBA(image.Rect(0, 0, width, height))
		for y := 0; y < height; y++ {
			rowOff := pr.pos + y*rowBytes
			for x := 0; x < width; x++ {
				bit := (pr.data[rowOff+x/8] >> uint(7-(x%8))) & 1
				lum := uint8(255)
				if bit != 0 {
					lum = 0
				}
				o := y*img.Stride + x*4
				img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = lum, lum, lum, 255
			}
		}

	case "P2": // ASCII PGM (0 = black, maxVal = white)
		if uint64(len(pr.data)-pr.pos) < 2*npix-1 {
			return nil, errors.New("pnm: truncated P2 graymap")
		}
		img = image.NewNRGBA(image.Rect(0, 0, width, height))
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				v, err := pr.nextInt()
				if err != nil {
					return nil, err
				}
				lum := scalePNMSample(v, maxVal)
				o := y*img.Stride + x*4
				img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = lum, lum, lum, 255
			}
		}

	case "P5": // Binary PGM (1 byte if maxVal < 256, else 2-byte big-endian)
		bps := 1
		if maxVal >= 256 {
			bps = 2
		}
		neededU := npix * uint64(bps)
		if neededU > uint64(len(pr.data)-pr.pos) {
			return nil, errors.New("pnm: truncated P5 graymap")
		}
		needed := int(neededU)
		if err := pr.consumeSingleBinaryDelimiter(needed); err != nil {
			return nil, err
		}
		if len(pr.data)-pr.pos < needed {
			return nil, errors.New("pnm: truncated P5 graymap")
		}
		img = image.NewNRGBA(image.Rect(0, 0, width, height))
		off := pr.pos
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				var v int
				if bps == 1 {
					v = int(pr.data[off])
					off++
				} else {
					v = int(binary.BigEndian.Uint16(pr.data[off : off+2]))
					off += 2
				}
				lum := scalePNMSample(v, maxVal)
				o := y*img.Stride + x*4
				img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = lum, lum, lum, 255
			}
		}

	case "P3": // ASCII PPM (R G B triples)
		if uint64(len(pr.data)-pr.pos) < 6*npix-1 {
			return nil, errors.New("pnm: truncated P3 pixmap")
		}
		img = image.NewNRGBA(image.Rect(0, 0, width, height))
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				rv, err := pr.nextInt()
				if err != nil {
					return nil, err
				}
				gv, err := pr.nextInt()
				if err != nil {
					return nil, err
				}
				bv, err := pr.nextInt()
				if err != nil {
					return nil, err
				}
				o := y*img.Stride + x*4
				img.Pix[o] = scalePNMSample(rv, maxVal)
				img.Pix[o+1] = scalePNMSample(gv, maxVal)
				img.Pix[o+2] = scalePNMSample(bv, maxVal)
				img.Pix[o+3] = 255
			}
		}

	case "P6": // Binary PPM (RGB, 1 or 2 bytes big-endian per channel)
		bps := 1
		if maxVal >= 256 {
			bps = 2
		}
		neededU := npix * 3 * uint64(bps)
		if neededU > uint64(len(pr.data)-pr.pos) {
			return nil, errors.New("pnm: truncated P6 pixmap")
		}
		needed := int(neededU)
		if err := pr.consumeSingleBinaryDelimiter(needed); err != nil {
			return nil, err
		}
		if len(pr.data)-pr.pos < needed {
			return nil, errors.New("pnm: truncated P6 pixmap")
		}
		img = image.NewNRGBA(image.Rect(0, 0, width, height))
		off := pr.pos
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				var rv, gv, bv int
				if bps == 1 {
					rv = int(pr.data[off])
					gv = int(pr.data[off+1])
					bv = int(pr.data[off+2])
					off += 3
				} else {
					rv = int(binary.BigEndian.Uint16(pr.data[off : off+2]))
					gv = int(binary.BigEndian.Uint16(pr.data[off+2 : off+4]))
					bv = int(binary.BigEndian.Uint16(pr.data[off+4 : off+6]))
					off += 6
				}
				o := y*img.Stride + x*4
				img.Pix[o] = scalePNMSample(rv, maxVal)
				img.Pix[o+1] = scalePNMSample(gv, maxVal)
				img.Pix[o+2] = scalePNMSample(bv, maxVal)
				img.Pix[o+3] = 255
			}
		}
	}

	return img, nil
}

// ============================================================================
// Unified Extended Raster Sniffer, File Loader, Extension Check & Natural Sort
// ============================================================================

// decodeAnyScanImagePages sniffs magic bytes for BMP, GIF (single/multi-frame),
// Netpbm (PBM/PGM/PPM), and delegates TIFF/PNG/JPEG to decodeImagePages.
func decodeAnyScanImagePages(data []byte) ([]*image.NRGBA, []float64, error) {
	return decodeAnyScanImagePagesBounded(data, scanPageBound{})
}

// decodeAnyScanImagePagesBounded is decodeAnyScanImagePages with each page
// reduced as pb says as soon as it is decoded.
func decodeAnyScanImagePagesBounded(data []byte, pb scanPageBound) ([]*image.NRGBA, []float64, error) {
	pages, dpis, err := decodeAnyScanImagePagesOnce(data, pb)
	if err != nil {
		return nil, nil, err
	}
	for i := range pages {
		if i < len(dpis) {
			pages[i], dpis[i] = pb.apply(pages[i], dpis[i])
		}
	}
	return pages, dpis, nil
}

func decodeAnyScanImagePagesOnce(data []byte, pb scanPageBound) ([]*image.NRGBA, []float64, error) {
	if len(data) < 3 {
		return nil, nil, errors.New("image: input too short")
	}
	// BMP magic: "BM"
	if data[0] == 'B' && data[1] == 'M' {
		img, dpi, err := decodeBMP(data)
		if err != nil {
			return nil, nil, err
		}
		return []*image.NRGBA{img}, []float64{dpi}, nil
	}
	// GIF magic: "GIF87a" or "GIF89a"
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return decodeGIFPages(data)
	}
	// Netpbm PNM magic: "P1".."P6" followed by whitespace or '#' comment.
	if data[0] == 'P' && data[1] >= '1' && data[1] <= '6' && (isPNMWhitespace(data[2]) || data[2] == '#') {
		img, err := decodePNM(data)
		if err != nil {
			return nil, nil, err
		}
		return []*image.NRGBA{img}, []float64{0}, nil
	}
	// WebP magic: "RIFF....WEBP"
	if isWebPBytes(data) {
		pages, err := decodeWebPPages(data)
		if err != nil {
			return nil, nil, err
		}
		return pages, make([]float64, len(pages)), nil
	}
	// JPEG 2000 (.jp2 / .j2k) magic
	if isJPXBytes(data) {
		img, dpi, err := decodeJPXScanImage(data)
		if err != nil {
			return nil, nil, err
		}
		return []*image.NRGBA{img}, []float64{dpi}, nil
	}
	// Delegate TIFF, PNG, and JPEG to decodeImagePages.
	return decodeImagePagesBounded(data, pb)
}

// decodeAnyScanImageFilePages reads a local raster image file from disk and
// decodes all of its page(s)/frame(s) via decodeAnyScanImagePages.
func decodeAnyScanImageFilePages(path string) ([]*image.NRGBA, []float64, error) {
	return decodeAnyScanImageFilePagesBounded(path, scanPageBound{})
}

func decodeAnyScanImageFilePagesBounded(path string, pb scanPageBound) ([]*image.NRGBA, []float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	return decodeAnyScanImagePagesBounded(data, pb)
}

// isSupportedExtendedImagePath reports whether path has an image file extension
// supported by decodeAnyScanImageFilePages (TIFF, PNG, JPEG, BMP, GIF, Netpbm).
func isSupportedExtendedImagePath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".tif", ".tiff", ".png", ".jpg", ".jpeg", ".bmp", ".gif", ".pbm", ".pgm", ".ppm", ".pnm", ".webp", ".jp2", ".j2k", ".jpx":
		return true
	default:
		return false
	}
}

// naturalSortStrings sorts items in place using human/natural numeric ordering
// so "page1.png", "page2.png", "page10.png" sort numerically rather than
// lexicographically ("page1, page10, page2").
func naturalSortStrings(items []string) {
	sort.Slice(items, func(i, j int) bool {
		return naturalLess(items[i], items[j])
	})
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// naturalLess defines a strict total order comparing contiguous ASCII digit
// runs by numeric magnitude (without integer overflow) and non-digit runes
// case-insensitively, falling back to exact byte order for deterministic ties.
func naturalLess(a, b string) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		da := isASCIIDigit(a[ia])
		db := isASCIIDigit(b[ib])
		if da && db {
			ea := ia
			for ea < len(a) && isASCIIDigit(a[ea]) {
				ea++
			}
			eb := ib
			for eb < len(b) && isASCIIDigit(b[eb]) {
				eb++
			}
			na := strings.TrimLeft(a[ia:ea], "0")
			nb := strings.TrimLeft(b[ib:eb], "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			ia, ib = ea, eb
			continue
		}

		ra, sa := utf8.DecodeRuneInString(a[ia:])
		rb, sb := utf8.DecodeRuneInString(b[ib:])
		la := unicode.ToLower(ra)
		lb := unicode.ToLower(rb)
		if la != lb {
			return la < lb
		}
		ia += sa
		ib += sb
	}
	if ia != len(a) || ib != len(b) {
		return ia == len(a)
	}
	return a < b
}
