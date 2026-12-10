package gopdf

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"os"

	_ "image/gif"  // register formats for AddImageReader
	_ "image/jpeg" //
	_ "image/png"  //

	"github.com/SalvioniDigitalSolutions/gopdf/internal/ccitt"
)

// Image is an image registered with a Document, ready to be placed on any
// of its pages with Page.DrawImage.
type Image struct {
	doc    *Document
	index  int
	width  int
	height int
}

// Width returns the intrinsic width of the image in pixels.
func (img *Image) Width() int { return img.width }

// Height returns the intrinsic height of the image in pixels.
func (img *Image) Height() int { return img.height }

// imageData is the document-internal representation of an embedded image.
type imageData struct {
	width           int
	height          int
	colorSpace      string // DeviceRGB, DeviceGray or DeviceCMYK
	bitsPerComp     int    // 0 or 8 for 8-bit samples; 1 for 1-bit CCITT Group 4 and JBIG2
	dct             bool   // data is raw JPEG (DCTDecode)
	ccitt           bool   // data is raw CCITT Group 4 (CCITTFaxDecode, /K -1)
	ccittBlackIs1   bool   // /BlackIs1 flag in /DecodeParms for CCITTFaxDecode
	jbig2           bool   // data is raw 1-bit JBIG2 (JBIG2Decode)
	jpx             bool   // data is a raw JP2 file (JPXDecode, 8 bpc)
	invert          bool   // Adobe CMYK JPEG: samples are stored inverted
	data            []byte // JPEG/CCITT/JBIG2/JP2 bytes, or raw samples row by row (nil when spooled)
	smask           []byte // optional 8-bit alpha samples (nil when spooled)
	hasSMask        bool   // true when an alpha soft mask exists (in memory or spooled)
	spoolOff        int64
	spoolLen        int64
	spoolCompressed bool // true when spooled bytes are already zlib-compressed (FlateDecode)
	smaskOff        int64
	smaskLen        int64
	smaskCompressed bool
	alternates      []imageAlternate
	opi             *OPIDict
}

// hasSoftMask reports whether this image carries an alpha soft mask, either
// still in memory or spooled to disk.
func (img *imageData) hasSoftMask() bool {
	return img.hasSMask || img.smask != nil || img.smaskLen > 0
}

// AddCCITTFaxImage registers a bi-level image compressed with CCITT Group 4
// (ISO 32000-1 §7.4.6, K=-1). pix has length width*height where 0 is white and
// any non-zero byte is black.
func (d *Document) AddCCITTFaxImage(pix []byte, width, height int) (*Image, error) {
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("gopdf: CCITT image dimensions must be positive (%dx%d)", width, height)
	}
	if width > 1<<16 || height > 1<<20 || width > math.MaxInt/height || int64(width)*int64(height) > 1<<28 {
		return nil, fmt.Errorf("gopdf: CCITT image dimensions out of range (%dx%d)", width, height)
	}
	n := width * height
	if len(pix) < n {
		return nil, fmt.Errorf("gopdf: CCITT image expects %d pixels, got %d", n, len(pix))
	}
	encoded := EncodeCCITTFaxG4(pix[:n], width, height)
	return d.addImageData(&imageData{
		width:       width,
		height:      height,
		colorSpace:  "DeviceGray",
		bitsPerComp: 1,
		ccitt:       true,
		data:        encoded,
	}), nil
}

// AddImageFile registers an image file (JPEG, PNG or GIF) with the
// document.
func (d *Document) AddImageFile(path string) (*Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, err := d.AddImageReader(f)
	if err != nil {
		return nil, fmt.Errorf("gopdf: %s: %w", path, err)
	}
	return img, nil
}

// AddImageReader registers an image read from r. JPEG data is embedded
// directly without re-encoding; PNG and GIF images are decoded and stored
// as raw samples, preserving any alpha channel as a PDF soft mask.
func (d *Document) AddImageReader(r io.Reader) (*Image, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("gopdf: decoding image: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 65536 || cfg.Height > 65536 || uint64(cfg.Width)*uint64(cfg.Height) > 1<<28 {
		return nil, fmt.Errorf("gopdf: image dimensions %dx%d exceed safety limits", cfg.Width, cfg.Height)
	}
	if format == "jpeg" {
		cs := "DeviceRGB"
		switch cfg.ColorModel {
		case color.GrayModel, color.Gray16Model:
			cs = "DeviceGray"
		case color.CMYKModel:
			cs = "DeviceCMYK"
		}
		return d.addImageData(&imageData{
			width:      cfg.Width,
			height:     cfg.Height,
			colorSpace: cs,
			dct:        true,
			// CMYK JPEGs written by Adobe tools store inverted samples.
			invert: cs == "DeviceCMYK" && jpegIsAdobe(raw),
			data:   raw,
		}), nil
	}
	m, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("gopdf: decoding image: %w", err)
	}
	return d.AddImage(m)
}

// AddImage registers a decoded image with the document. Grayscale images
// are stored as 8-bit gray samples, everything else as 8-bit RGB; if the
// image has any transparency, the alpha channel is preserved as a PDF soft
// mask. *image.Gray, *image.NRGBA and *image.RGBA use fast paths that read
// pixel data directly.
func (d *Document) AddImage(m image.Image) (*Image, error) {
	b := m.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("gopdf: image has empty bounds")
	}
	if w > 65536 || h > 65536 || uint64(w)*uint64(h) > 1<<28 {
		return nil, fmt.Errorf("gopdf: image dimensions %dx%d exceed safety limits", w, h)
	}

	if gray, ok := m.(*image.Gray); ok {
		data := make([]byte, 0, w*h)
		for y := 0; y < h; y++ {
			row := gray.Pix[y*gray.Stride:]
			data = append(data, row[:w]...)
		}
		return d.addImageData(&imageData{
			width: w, height: h, colorSpace: "DeviceGray", data: data,
		}), nil
	}

	rgb := make([]byte, 0, w*h*3)
	alpha := make([]byte, 0, w*h)
	opaque := true
	switch im := m.(type) {
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			row := im.Pix[y*im.Stride : y*im.Stride+w*4]
			for x := 0; x < len(row); x += 4 {
				rgb = append(rgb, row[x], row[x+1], row[x+2])
				a := row[x+3]
				alpha = append(alpha, a)
				if a != 255 {
					opaque = false
				}
			}
		}
	case *image.RGBA:
		for y := 0; y < h; y++ {
			row := im.Pix[y*im.Stride : y*im.Stride+w*4]
			for x := 0; x < len(row); x += 4 {
				r, g, bl, a := row[x], row[x+1], row[x+2], row[x+3]
				if a != 255 {
					opaque = false
					if a == 0 {
						r, g, bl = 0, 0, 0
					} else {
						// Un-premultiply so translucent pixels
						// keep their true color, clamping out-of-gamut samples.
						unpremul := func(v, a uint8) uint8 {
							u := (uint32(v)*255 + uint32(a)/2) / uint32(a)
							if u > 255 {
								return 255
							}
							return uint8(u)
						}
						r = unpremul(r, a)
						g = unpremul(g, a)
						bl = unpremul(bl, a)
					}
				}
				rgb = append(rgb, r, g, bl)
				alpha = append(alpha, a)
			}
		}
	default:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				c := color.NRGBAModel.Convert(m.At(x, y)).(color.NRGBA)
				rgb = append(rgb, c.R, c.G, c.B)
				alpha = append(alpha, c.A)
				if c.A != 255 {
					opaque = false
				}
			}
		}
	}
	data := &imageData{
		width:      w,
		height:     h,
		colorSpace: "DeviceRGB",
		data:       rgb,
	}
	if !opaque {
		data.smask = alpha
		data.hasSMask = true
	}
	return d.addImageData(data), nil
}

// isBitonalImage reports whether img is effectively a 1-bit black-and-white
// scan: at least 98.5% of pixels must be near-gray (max(R,G,B)-min(R,G,B)<=8)
// and either near-black (lum<=40) or near-white (lum>=215).
func isBitonalImage(img *image.NRGBA) bool {
	if img == nil {
		return false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return false
	}
	var bitonal int64
	total := int64(w) * int64(h)
	for y := 0; y < h; y++ {
		row := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := 0; x < len(row); x += 4 {
			r, g, bl := row[x], row[x+1], row[x+2]
			maxC, minC := r, r
			if g > maxC {
				maxC = g
			}
			if bl > maxC {
				maxC = bl
			}
			if g < minC {
				minC = g
			}
			if bl < minC {
				minC = bl
			}
			if int(maxC)-int(minC) <= 8 {
				lum := rgbLuminance(r, g, bl)
				if lum <= 40 || lum >= 215 {
					bitonal++
				}
			}
		}
	}
	return bitonal*1000 >= total*985
}

// AddImageBitonalCCITT thresholds img into a 1-bit bilevel bitmap and embeds
// it using lossless CCITT Group 4 (ITU-T T.6 MMR) compression. Pixels with
// luminance strictly below threshold are encoded as black; pixels at or above
// threshold are encoded as white. A zero threshold defaults to 128.
func (d *Document) AddImageBitonalCCITT(img image.Image, threshold uint8) (*Image, error) {
	if img == nil {
		return nil, fmt.Errorf("gopdf: nil image")
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("gopdf: image has empty bounds")
	}
	if w > 65536 || h > 65536 || uint64(w)*uint64(h) > 1<<28 {
		return nil, fmt.Errorf("gopdf: image dimensions %dx%d exceed safety limits", w, h)
	}
	if threshold == 0 {
		threshold = 128
	}

	// ccitt.EncodeMMR expects 1 byte per pixel with 1 for black and 0 for white,
	// writing ITU-T T.6 white runs for 0 and black runs for 1. In PDF DeviceGray
	// 1-bpc with /BlackIs1 false, white runs decode to 1 (white) and black runs
	// decode to 0 (black), matching the original polarity in every PDF viewer.
	pix := make([]byte, w*h)
	switch im := img.(type) {
	case *image.Gray:
		for y := 0; y < h; y++ {
			src := im.Pix[y*im.Stride : y*im.Stride+w]
			dst := pix[y*w : (y+1)*w]
			for x, v := range src {
				if v < threshold {
					dst[x] = 1
				}
			}
		}
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			src := im.Pix[y*im.Stride : y*im.Stride+w*4]
			dst := pix[y*w : (y+1)*w]
			for x := 0; x < w; x++ {
				o := x * 4
				r, g, bl, a := src[o], src[o+1], src[o+2], src[o+3]
				if a != 255 {
					ia := uint32(255 - a)
					r = uint8((uint32(r)*uint32(a) + 255*ia + 127) / 255)
					g = uint8((uint32(g)*uint32(a) + 255*ia + 127) / 255)
					bl = uint8((uint32(bl)*uint32(a) + 255*ia + 127) / 255)
				}
				if rgbLuminance(r, g, bl) < threshold {
					dst[x] = 1
				}
			}
		}
	case *image.RGBA:
		for y := 0; y < h; y++ {
			src := im.Pix[y*im.Stride : y*im.Stride+w*4]
			dst := pix[y*w : (y+1)*w]
			for x := 0; x < w; x++ {
				o := x * 4
				r, g, bl, a := src[o], src[o+1], src[o+2], src[o+3]
				if a != 255 {
					// Premultiplied RGBA composited over white backdrop.
					add := 255 - a
					if int(r)+int(add) > 255 {
						r = 255
					} else {
						r += add
					}
					if int(g)+int(add) > 255 {
						g = 255
					} else {
						g += add
					}
					if int(bl)+int(add) > 255 {
						bl = 255
					} else {
						bl += add
					}
				}
				if rgbLuminance(r, g, bl) < threshold {
					dst[x] = 1
				}
			}
		}
	default:
		for y := 0; y < h; y++ {
			dst := pix[y*w : (y+1)*w]
			for x := 0; x < w; x++ {
				c := color.NRGBAModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
				r, g, bl, a := c.R, c.G, c.B, c.A
				if a != 255 {
					ia := uint32(255 - a)
					r = uint8((uint32(r)*uint32(a) + 255*ia + 127) / 255)
					g = uint8((uint32(g)*uint32(a) + 255*ia + 127) / 255)
					bl = uint8((uint32(bl)*uint32(a) + 255*ia + 127) / 255)
				}
				if rgbLuminance(r, g, bl) < threshold {
					dst[x] = 1
				}
			}
		}
	}

	encoded := ccitt.EncodeMMR(pix, w, h, true)
	return d.addImageData(&imageData{
		width:         w,
		height:        h,
		colorSpace:    "DeviceGray",
		bitsPerComp:   1,
		ccitt:         true,
		ccittBlackIs1: false,
		data:          encoded,
	}), nil
}

// jpegIsAdobe reports whether the JPEG stream carries an Adobe APP14
// marker, which indicates inverted CMYK sample values.
func jpegIsAdobe(raw []byte) bool {
	i := 2
	for i+4 <= len(raw) && raw[i] == 0xFF {
		marker := raw[i+1]
		if marker == 0xD8 || (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 {
			i += 2 // standalone marker, no length field
			continue
		}
		segLen := int(raw[i+2])<<8 | int(raw[i+3])
		if marker == 0xEE && segLen >= 7 && i+4+5 <= len(raw) &&
			string(raw[i+4:i+9]) == "Adobe" {
			return true
		}
		if marker == 0xDA { // start of scan: no more metadata segments
			return false
		}
		i += 2 + segLen
	}
	return false
}

func (d *Document) addImageData(data *imageData) *Image {
	if len(data.smask) > 0 {
		data.hasSMask = true
	}
	// CCITT and JBIG2 data is one bit a sample, whichever way the image
	// was registered.
	if (data.ccitt || data.jbig2) && data.bitsPerComp == 0 {
		data.bitsPerComp = 1
	}
	if d.mediaSpool != nil && d.mediaSpool.file != nil {
		if len(data.data) > 0 {
			// Pre-encoded data is spooled as it is, never compressed again.
			if data.dct || data.ccitt || data.jbig2 || data.jpx {
				if off, n, err := d.mediaSpool.write(data.data); err == nil {
					data.spoolOff = off
					data.spoolLen = n
					data.spoolCompressed = false
					data.data = nil
				}
			} else if d.Compress {
				if off, n, err := d.mediaSpool.writeFlate(data.data); err == nil {
					data.spoolOff = off
					data.spoolLen = n
					data.spoolCompressed = true
					data.data = nil
				}
			} else {
				if off, n, err := d.mediaSpool.write(data.data); err == nil {
					data.spoolOff = off
					data.spoolLen = n
					data.spoolCompressed = false
					data.data = nil
				}
			}
		}
		if len(data.smask) > 0 {
			if d.Compress {
				if off, n, err := d.mediaSpool.writeFlate(data.smask); err == nil {
					data.smaskOff = off
					data.smaskLen = n
					data.smaskCompressed = true
					data.smask = nil
				}
			} else {
				if off, n, err := d.mediaSpool.write(data.smask); err == nil {
					data.smaskOff = off
					data.smaskLen = n
					data.smaskCompressed = false
					data.smask = nil
				}
			}
		}
	}
	d.images = append(d.images, data)
	return &Image{
		doc:    d,
		index:  len(d.images) - 1,
		width:  data.width,
		height: data.height,
	}
}
