package gopdf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
)

// ImageRef describes an image drawn on a page.
type ImageRef struct {
	// Name is the image's resource name in the page or form that draws it.
	Name Name
	// Width and Height are the image's pixel dimensions.
	Width, Height int
	// BitsPerComponent is the precision of each colour component.
	BitsPerComponent int
	// ColorSpace names the image's colour space, as the file declares it.
	ColorSpace string
	// Page is the 0-based index of the page it appears on.
	Page int
	// X, Y, W and H give where the image is drawn, in points from the
	// top-left of the page. They are zero if the image is in the page's
	// resources but never painted.
	//
	// They bound the image. For anything but an upright placement the box
	// is larger than the picture — a rotated image fills its bounding box
	// no better than a tilted photograph fills the envelope it came in —
	// so use Matrix where the placement matters.
	X, Y, W, H float64
	// Filter is the codec the image is stored in — "DCTDecode" for a
	// JPEG, "JBIG2Decode" for a scan, "FlateDecode" for anything this
	// package wrote — or empty for an image stored raw. It is the last
	// filter in the chain, which is the one that decides what the bytes
	// are a picture of.
	Filter string
	// Matrix is the transform in force where the image was drawn, mapping
	// the unit square onto the page. It is the placement exactly:
	// rotation, skew and flip included, in PDF's bottom-up coordinates.
	// It is the zero matrix for an image the page never paints.
	Matrix [6]float64

	ref    Ref
	stream *rawStream
	r      *Reader
}

// ObjectNumber identifies the image XObject behind this reference, or 0
// when the image is not an indirect object. Two references with the same
// non-zero number share one underlying image — a picture drawn several
// times, or on several pages — so callers processing each image once can
// key on it.
func (im ImageRef) ObjectNumber() int { return im.ref.Num }

// PageImages lists the images a page draws, including those inside form
// XObjects it invokes.
func (r *Reader) PageImages(page int) ([]ImageRef, error) {
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	pi := r.pages[page]
	content, err := r.pageContent(pi.dict)
	if err != nil {
		return nil, err
	}
	sc := &imageScanner{r: r, page: page, box: pi.mediaBox, seen: map[Ref]bool{}}
	sc.scan(content, pi.resources, identityMatrix, 0)
	return sc.out, nil
}

// imageScanner walks content streams recording where images are painted.
type imageScanner struct {
	r    *Reader
	page int
	box  [4]float64
	out  []ImageRef
	seen map[Ref]bool
}

func (sc *imageScanner) scan(content []byte, resources any, base matrix, depth int) {
	if depth > maxFormDepth {
		return
	}
	res, _ := sc.r.resolve(resources).(Dict)
	xobjects, _ := sc.r.resolve(res["XObject"]).(Dict)

	ctm := base
	var stack []matrix
	var operands []contentToken

	for _, tok := range tokenizeContent(content) {
		op, isOp := tok.val.(opKeyword)
		if !isOp {
			if len(operands) < 8 {
				operands = append(operands, tok)
			}
			continue
		}
		num := func(i int) float64 {
			if i < len(operands) {
				if f, ok := toFloat(operands[i].val); ok {
					return f
				}
			}
			return 0
		}
		switch string(op) {
		case "q":
			if len(stack) < 64 {
				stack = append(stack, ctm)
			}
		case "Q":
			if n := len(stack); n > 0 {
				ctm = stack[n-1]
				stack = stack[:n-1]
			}
		case "cm":
			if len(operands) >= 6 {
				var m matrix
				for i := 0; i < 6; i++ {
					m[i] = num(i)
				}
				ctm = m.mul(ctm)
			}
		case "Do":
			if len(operands) >= 1 {
				if name, ok := operands[0].val.(Name); ok {
					sc.visit(name, xobjects[name], resources, ctm, depth)
				}
			}
		}
		operands = operands[:0]
	}
}

// visit records an image, or descends into a form XObject.
func (sc *imageScanner) visit(name Name, entry any, resources any, ctm matrix, depth int) {
	stm, ok := sc.r.resolve(entry).(*rawStream)
	if !ok {
		return
	}
	switch sc.r.resolve(stm.dict["Subtype"]) {
	case Name("Form"):
		ref, isRef := entry.(Ref)
		if isRef {
			if sc.seen[ref] {
				return
			}
			sc.seen[ref] = true
			defer delete(sc.seen, ref)
		}
		content, err := sc.r.decodeStream(stm.dict, stm.data)
		if err != nil {
			return
		}
		inner := ctm
		if mArr, ok := sc.r.resolve(stm.dict["Matrix"]).(Array); ok && len(mArr) == 6 {
			var m matrix
			for i, e := range mArr {
				f, _ := toFloat(sc.r.resolve(e))
				m[i] = f
			}
			inner = m.mul(ctm)
		}
		formRes := stm.dict["Resources"]
		if formRes == nil {
			formRes = resources
		}
		sc.scan(content, formRes, inner, depth+1)

	case Name("Image"):
		img := sc.r.describeImage(stm, entry)
		img.Name, img.Page = name, sc.page
		// An image is drawn into the unit square, so the transform is the
		// placement. All four corners are taken, not two: under a
		// rotation the diagonal alone describes a box the picture does
		// not fill.
		img.Matrix = ctm
		lo, hi := unitSquareBounds(ctm)
		img.X = lo[0] - sc.box[0]
		img.Y = sc.box[3] - hi[1]
		img.W = hi[0] - lo[0]
		img.H = hi[1] - lo[1]
		sc.out = append(sc.out, img)
	}
}

// describeImage reads what an image XObject says about its own
// samples: their size, how many bits each takes, the colour space,
// and whether the image is a stencil mask. Everything that decodes an
// image goes through here — the page scanner and the renderer alike —
// because a decoder that is handed only a width and a height falls
// back to eight bits a sample, and a one-bit scan read that way is
// noise.
func (r *Reader) describeImage(stm *rawStream, entry any) ImageRef {
	img := ImageRef{r: r, stream: stm}
	if ref, ok := entry.(Ref); ok {
		img.ref = ref
	}
	img.Width, _ = toInt(r.resolve(stm.dict["Width"]))
	img.Height, _ = toInt(r.resolve(stm.dict["Height"]))
	img.BitsPerComponent, _ = toInt(r.resolve(stm.dict["BitsPerComponent"]))
	img.ColorSpace = colorSpaceName(r, stm.dict["ColorSpace"])
	img.Filter = lastFilterName(r, stm.dict)
	if b, ok := r.resolve(stm.dict["ImageMask"]).(bool); ok && b {
		img.ColorSpace = "ImageMask"
		img.BitsPerComponent = 1
	}
	return img
}

// IsStencilMask reports whether the image is a stencil (/ImageMask):
// one bit a sample, no colour of its own. Decode returns such an
// image with its painted samples black and the rest white; what it is
// painted with on the page is the fill colour in force where it is
// drawn.
func (im ImageRef) IsStencilMask() bool { return im.ColorSpace == "ImageMask" }

// colorSpaceName describes a colour space for reporting.
func colorSpaceName(r *Reader, v any) string {
	switch t := r.resolve(v).(type) {
	case Name:
		return string(t)
	case Array:
		if len(t) > 0 {
			if n, ok := r.resolve(t[0]).(Name); ok {
				return string(n)
			}
		}
	}
	return ""
}

// --- decoding ---

// Decode returns the image's pixels.
//
// JPEG data is handed to the standard decoder; CCITT Group 3/4 fax,
// JBIG2 and JPEG 2000 data to the package's own; other images are
// decoded from their samples. Where the image has a soft mask, it is
// applied as the alpha channel. A coding within one of those formats
// that is not decoded is reported by name rather than guessed at.
func (im ImageRef) Decode() (image.Image, error) {
	return im.decode(0)
}

// decodeAtMost decodes the image like Decode, except that a JPEG 2000
// picture too large to decode whole is decoded at a lower resolution
// with no more than about maxPixels pixels, instead of failing. It is
// for callers that draw or analyse the picture at a size of their own —
// the renderer, the scan converter — and lose nothing a viewer would
// see by having fewer pixels than the file stores; the picture returned
// is then smaller than the image's declared Width and Height.
func (im ImageRef) decodeAtMost(maxPixels int64) (image.Image, error) {
	img, err := im.decode(0)
	if err != nil && errors.Is(err, errJPXTooLarge) && maxPixels > 0 {
		return im.decode(maxPixels)
	}
	return img, err
}

// decode is Decode, with a JPEG 2000 picture decoded at reduced
// resolution within jpxPixels pixels when that is above zero.
func (im ImageRef) decode(jpxPixels int64) (image.Image, error) {
	if im.stream == nil || im.r == nil {
		return nil, fmt.Errorf("gopdf: image reference is not bound to a document")
	}
	base, err := im.decodeBaseWith(jpxPixels)
	if err != nil {
		return nil, err
	}
	base = fitDeclared(base, im.Width, im.Height)
	// ISO 32000-1 §11.6.5.3: /SMask takes precedence over /Mask and may carry
	// a /Matte array specifying the pre-blended matte colour to remove.
	mask, matte, err := im.softMaskWithMatte()
	if err != nil {
		return base, err
	}
	if mask != nil {
		if len(matte) == 0 {
			return applySoftMask(base, mask), nil
		}
		// Samples still in CMYK (fromSamples and DCTDecode keep them so
		// when there is a matte to remove) are un-blended in CMYK, where
		// the matte was blended in; anything else through sRGB.
		if c, ok := base.(*image.CMYK); ok && len(matte) == 4 {
			if cs := readColorSpace(im.r, im.stream.dict["ColorSpace"], 0); cs == nil || !cs.isCalibrated() {
				return applySoftMaskCMYKMatte(c, mask, matte), nil
			}
		}
		return applySoftMaskWithMatte(base, mask, im.matteToRGB(matte), true), nil
	}
	// ISO 32000-1 §8.9.6.3 Explicit Masking (/Mask <stream>) and
	// §8.9.6.4 Colour Key Masking (/Mask [min0 max0 ...]).
	if im.stream.dict["Mask"] != nil {
		if emask := im.explicitMask(); emask != nil {
			return applySoftMask(base, emask), nil
		}
		// Raw sampled images (fromSamples), DCTDecode (applyJPEGColorAndDecode),
		// and JPXDecode (fromJPX) already apply colour-key masking once on raw
		// unmapped samples before /Decode and colour-space conversion.
		// 1-bit bi-level codecs (CCITTFaxDecode, JBIG2Decode) produce 0/255
		// Gray images whose raw sample values are 0 or 1.
		switch lastFilterName(im.r, im.stream.dict) {
		case "DCTDecode", "DCT", "JPXDecode":
		case "CCITTFaxDecode", "CCF", "JBIG2Decode":
			if bounds := im.colorKeyBounds(1); len(bounds) >= 2 {
				inverted := false
				if d := floatArray(im.r, im.stream.dict["Decode"]); len(d) >= 2 && d[0] == 1 && d[1] == 0 {
					inverted = true
				}
				base = applyColorKey1BitImage(base, bounds, inverted)
			}
		default:
			if _, alreadyNRGBA := base.(*image.NRGBA); !alreadyNRGBA {
				if bounds := im.colorKeyBounds(0); len(bounds) >= 2 {
					base = applyColorKeyImage(base, bounds)
				}
			}
		}
	}
	return base, nil
}

// decodeBase decodes the image's own samples, without its soft mask.
// A decoder that panics on a malformed stream reports an error instead.
func (im ImageRef) decodeBase() (img image.Image, err error) {
	return im.decodeBaseWith(0)
}

// decodeBaseWith is decodeBase; a JPEG 2000 picture is decoded at
// reduced resolution within jpxPixels pixels when that is above zero.
func (im ImageRef) decodeBaseWith(jpxPixels int64) (img image.Image, err error) {
	defer func() {
		if e := recover(); e != nil {
			img, err = nil, fmt.Errorf("gopdf: image decode failed: %v", e)
		}
	}()
	r := im.r
	filters, parms, err := r.filterChain(im.stream.dict)
	if err != nil {
		return nil, err
	}
	if n := len(filters); n > 0 && filters[n-1] == "JPXDecode" {
		data, err := im.unwrapOuter(filters)
		if err != nil {
			return nil, err
		}
		var j *jpxImage
		if jpxPixels > 0 {
			j, err = decodeJPXReduced(data, jpxPixels)
		} else {
			j, err = decodeJPX(data)
		}
		if err != nil {
			return nil, err
		}
		out, err := im.fromJPX(j)
		if err != nil {
			return nil, err
		}
		// With a /ColorSpace, fromSamples has applied /Decode already.
		if im.stream.dict["ColorSpace"] == nil {
			out = im.applyDecodeArray(out)
		}
		return out, nil
	}
	for _, f := range filters {
		if f == "JPXDecode" {
			// A JPEG 2000 file is a file, not a stage: something meant to
			// be applied after it has nothing to be applied to.
			return nil, fmt.Errorf("gopdf: JPXDecode is followed by another filter")
		}
	}
	// A JBIG2 scan is decoded by the generic-region decoder; a file that
	// uses a symbol dictionary reports that rather than guessing.
	if n := len(filters); n > 0 && filters[n-1] == "JBIG2Decode" {
		return im.decodeJBIG2Image(filters, parms)
	}
	// A fax stream is decoded by the vendored CCITT codec; anything
	// before it in the chain is unwrapped inside decodeFax.
	if n := len(filters); n > 0 && (filters[n-1] == "CCITTFaxDecode" || filters[n-1] == "CCF") {
		return im.decodeFaxSafe(filters, parms)
	}
	// A JPEG is decoded by the standard library; anything before it in
	// the chain is unwrapped first. Honor PDF /DecodeParms /ColorTransform
	// (§7.4.8), image /Decode arrays, and calibrated/ICC /ColorSpace (§8.9.5).
	if len(filters) > 0 && (filters[len(filters)-1] == "DCTDecode" || filters[len(filters)-1] == "DCT") {
		data, err := im.unwrapOuter(filters)
		if err != nil {
			return nil, err
		}
		var dctParm Dict
		if i := len(filters) - 1; i < len(parms) {
			dctParm, _ = r.resolve(parms[i]).(Dict)
		}
		adjData := applyDCTColorTransform(r, data, dctParm)
		// The frame's size is checked before the decoder allocates for it.
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(adjData))
		if err != nil {
			return nil, err
		}
		if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxImageDim || cfg.Height > maxImageDim ||
			int64(cfg.Width)*int64(cfg.Height) > 1<<28 {
			return nil, fmt.Errorf("gopdf: JPEG image dimensions %dx%d out of range", cfg.Width, cfg.Height)
		}
		decoded, err := jpeg.Decode(bytes.NewReader(adjData))
		if err != nil {
			return nil, err
		}
		return im.applyJPEGColorAndDecode(decoded, adjData), nil
	}

	samples, err := r.decodeStream(im.stream.dict, im.stream.data)
	if err != nil {
		return nil, err
	}
	return im.fromSamples(samples)
}

// decodeFaxSafe hardens CCITTFaxDecode by inheriting /Width and /Height when
// /Columns or /Rows are omitted from /DecodeParms, falling back to the PDF
// 1728-column default if the stream really used standard fax width, and
// converting any panic on malformed/truncated streams into a clean error.
func (im ImageRef) decodeFaxSafe(filters []Name, parms []any) (img image.Image, err error) {
	defer func() {
		if e := recover(); e != nil {
			img, err = nil, fmt.Errorf("gopdf: decode CCITT image: %v", e)
		}
	}()
	lastIdx := len(filters) - 1
	var origParm Dict
	if lastIdx < len(parms) {
		origParm, _ = im.r.resolve(parms[lastIdx]).(Dict)
	}
	hasCols := false
	if origParm != nil {
		if v, ok := toInt(im.r.resolve(origParm["Columns"])); ok && v > 0 {
			hasCols = true
		}
	}
	hasRows := false
	if origParm != nil {
		if v, ok := toInt(im.r.resolve(origParm["Rows"])); ok && v > 0 {
			hasRows = true
		}
	}

	needInherit := (!hasCols && im.Width > 0) || (!hasRows && im.Height > 0)
	if !needInherit {
		return im.decodeFax(filters, parms)
	}

	patchedParms := make([]any, max(len(parms), len(filters)))
	copy(patchedParms, parms)
	patched := Dict{}
	if origParm != nil {
		patched = cloneDict(origParm)
	}
	if !hasCols && im.Width > 0 {
		patched["Columns"] = int64(im.Width)
	}
	if !hasRows && im.Height > 0 {
		patched["Rows"] = int64(im.Height)
	}
	patchedParms[lastIdx] = patched

	img, err = im.decodeFax(filters, patchedParms)
	if err == nil {
		return img, nil
	}
	// If /Columns was omitted and /Width != 1728, the stream might still be
	// encoded at the ISO 32000-1 default 1728-column fax width; try that too.
	if !hasCols && im.Width > 0 && im.Width != 1728 {
		if fallback, ferr := im.decodeFax(filters, parms); ferr == nil {
			return fallback, nil
		}
	}
	return nil, err
}

// applyDecodeArray applies a non-identity /Decode array to a decoded image
// (used for codecs like JPXDecode when no PDF /ColorSpace triggered fromSamples).
func (im ImageRef) applyDecodeArray(src image.Image) image.Image {
	if src == nil || im.stream == nil || im.r == nil {
		return src
	}
	dec := floatArray(im.r, im.stream.dict["Decode"])
	if len(dec) < 2 || decodeArrayIsIdentity(dec) {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			if len(dec) >= 6 {
				c.R = clampByte(clamp01(dec[0]+float64(c.R)/255*(dec[1]-dec[0])) * 255)
				c.G = clampByte(clamp01(dec[2]+float64(c.G)/255*(dec[3]-dec[2])) * 255)
				c.B = clampByte(clamp01(dec[4]+float64(c.B)/255*(dec[5]-dec[4])) * 255)
			} else {
				lo, hi := dec[0], dec[1]
				c.R = clampByte(clamp01(lo+float64(c.R)/255*(hi-lo)) * 255)
				c.G = clampByte(clamp01(lo+float64(c.G)/255*(hi-lo)) * 255)
				c.B = clampByte(clamp01(lo+float64(c.B)/255*(hi-lo)) * 255)
			}
			out.SetNRGBA(x, y, c)
		}
	}
	return out
}

func decodeArrayIsIdentity(dec []float64) bool {
	if len(dec) < 2 {
		return true
	}
	for i := 0; i+1 < len(dec); i += 2 {
		if math.Abs(dec[i]) > 1e-6 || math.Abs(dec[i+1]-1) > 1e-6 {
			return false
		}
	}
	return true
}

// unwrapOuter reverses every filter ahead of the last one, which the
// caller decodes itself (JPEG or fax data).
func (im ImageRef) unwrapOuter(filters []Name) ([]byte, error) {
	if len(filters) <= 1 {
		return im.stream.data, nil
	}
	shorter := cloneDict(im.stream.dict)
	shorter["Filter"] = Array{}
	for _, f := range filters[:len(filters)-1] {
		shorter["Filter"] = append(shorter["Filter"].(Array), f)
	}
	return im.r.decodeStream(shorter, im.stream.data)
}

// JPEG returns the image's own JPEG stream when it is stored as one
// (DCTDecode), unwrapping any outer compression, so callers that keep
// photographs in their original encoding can embed the bytes untouched.
// The bool reports whether such a stream exists; images stored any
// other way return false — decode those with Decode.
func (im ImageRef) JPEG() ([]byte, bool) {
	if im.stream == nil || im.r == nil {
		return nil, false
	}
	filters, _, err := im.r.filterChain(im.stream.dict)
	if err != nil || len(filters) == 0 {
		return nil, false
	}
	if last := filters[len(filters)-1]; last != "DCTDecode" && last != "DCT" {
		return nil, false
	}
	data, err := im.unwrapOuter(filters)
	if err != nil {
		return nil, false
	}
	// A JPEG that stores more than the image shows is not handed out
	// whole: the bytes would carry the hidden part with them.
	if cfg, err := jpeg.DecodeConfig(bytes.NewReader(data)); err != nil ||
		(im.Width > 0 && cfg.Width != im.Width) || (im.Height > 0 && cfg.Height != im.Height) {
		return nil, false
	}
	return data, true
}

// HoldsUnshownPixels reports whether the image's stored data holds
// more pixels than the image declares — pixels no viewer shows and
// anyone who extracts the stream gets. A scan stored in tiles is the
// usual case: the tile at the right edge of the page is stored as a
// whole tile and declared as the few columns that are left, and what
// fills the rest of it is whatever the scanning software had in its
// buffer, often the text of the tile before. Checked for JPEG, JPEG
// 2000 and fax data, the codings whose stream carries its own size.
func (im ImageRef) HoldsUnshownPixels() bool {
	if im.stream == nil || im.r == nil || im.Width <= 0 || im.Height <= 0 {
		return false
	}
	filters, parms, err := im.r.filterChain(im.stream.dict)
	if err != nil || len(filters) == 0 {
		return false
	}
	last := filters[len(filters)-1]
	switch last {
	case "DCTDecode", "DCT":
		data, err := im.unwrapOuter(filters)
		if err != nil {
			return false
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		return err == nil && (cfg.Width > im.Width || cfg.Height > im.Height)
	case "JPXDecode":
		data, err := im.unwrapOuter(filters)
		if err != nil {
			return false
		}
		w, h, ok := jpxSize(data)
		return ok && (w > im.Width || h > im.Height)
	case "CCITTFaxDecode", "CCF":
		var parm Dict
		if i := len(filters) - 1; i < len(parms) {
			parm, _ = im.r.resolve(parms[i]).(Dict)
		}
		cols := int64(1728)
		if v, ok := im.r.resolve(parm["Columns"]).(int64); ok && v > 0 {
			cols = v
		}
		rows, _ := im.r.resolve(parm["Rows"]).(int64)
		return cols > int64(im.Width) || rows > int64(im.Height)
	}
	return false
}

// FitDecoded cuts pixels decoded from this image's stream by another
// decoder to the image's declared size, as Decode does with its own:
// what lies outside is on no page and must not be read, drawn or
// re-encoded.
func (im ImageRef) FitDecoded(m image.Image) image.Image {
	if m == nil {
		return nil
	}
	return fitDeclared(m, im.Width, im.Height)
}

// jpxSize reads the image size from a JPEG 2000 codestream's SIZ
// marker segment (the one that follows the start-of-codestream marker),
// whether or not the codestream is wrapped in JP2 boxes.
func jpxSize(data []byte) (w, h int, ok bool) {
	i := bytes.Index(data, []byte{0xFF, 0x4F, 0xFF, 0x51})
	if i < 0 || len(data) < i+4+2+2+16 {
		return 0, 0, false
	}
	p := data[i+4+2+2:]
	xs, ys := binary.BigEndian.Uint32(p[0:]), binary.BigEndian.Uint32(p[4:])
	xo, yo := binary.BigEndian.Uint32(p[8:]), binary.BigEndian.Uint32(p[12:])
	if xs <= xo || ys <= yo || xs-xo > 1<<20 || ys-yo > 1<<20 {
		return 0, 0, false
	}
	return int(xs - xo), int(ys - yo), true
}

// fitDeclared returns m cut to the declared w×h when its data is
// larger. The part outside is on no page in any viewer, and nothing
// that reads, draws or re-encodes the image may see it: drawn into the
// image's box it was squeezed into view, read it was text from nowhere,
// re-encoded it went on hiding in the output. The result is a copy, so
// no buffer behind it still holds the rest.
func fitDeclared(m image.Image, w, h int) image.Image {
	b := m.Bounds()
	if w <= 0 || h <= 0 || (b.Dx() <= w && b.Dy() <= h) {
		return m
	}
	cw, ch := min(w, b.Dx()), min(h, b.Dy())
	rows := func(dstPix []byte, dstStride int, src []byte, srcStride, srcOff, bpp int) {
		for y := 0; y < ch; y++ {
			copy(dstPix[y*dstStride:y*dstStride+cw*bpp], src[srcOff+y*srcStride:])
		}
	}
	switch src := m.(type) {
	case *image.Gray:
		dst := image.NewGray(image.Rect(0, 0, cw, ch))
		rows(dst.Pix, dst.Stride, src.Pix, src.Stride, src.PixOffset(b.Min.X, b.Min.Y), 1)
		return dst
	case *image.Gray16:
		dst := image.NewGray16(image.Rect(0, 0, cw, ch))
		rows(dst.Pix, dst.Stride, src.Pix, src.Stride, src.PixOffset(b.Min.X, b.Min.Y), 2)
		return dst
	case *image.CMYK:
		dst := image.NewCMYK(image.Rect(0, 0, cw, ch))
		rows(dst.Pix, dst.Stride, src.Pix, src.Stride, src.PixOffset(b.Min.X, b.Min.Y), 4)
		return dst
	case *image.NRGBA:
		dst := image.NewNRGBA(image.Rect(0, 0, cw, ch))
		rows(dst.Pix, dst.Stride, src.Pix, src.Stride, src.PixOffset(b.Min.X, b.Min.Y), 4)
		return dst
	case *image.RGBA:
		dst := image.NewRGBA(image.Rect(0, 0, cw, ch))
		rows(dst.Pix, dst.Stride, src.Pix, src.Stride, src.PixOffset(b.Min.X, b.Min.Y), 4)
		return dst
	}
	dst := image.NewRGBA(image.Rect(0, 0, cw, ch))
	draw.Draw(dst, dst.Bounds(), m, b.Min, draw.Src)
	return dst
}

// cmykAsStored turns the CMYK picture Go's JPEG decoder made of a
// four-colour JPEG into the samples a PDF takes from it: as stored, then
// through the image's /Decode. Go undoes the inversion Adobe's tools write
// CMYK in (the APP14 marker), as a JPEG viewer does; a PDF does not — its
// DCTDecode hands on the samples as the JPEG holds them (libjpeg, Poppler)
// and an inverted picture says so in its /Decode. Taken as Go gave it, a
// report's Sandia National Laboratories logo, an Adobe YCCK JPEG every
// viewer shows black on white, was all black: no recogniser read a word
// of it, and the marked name in it was neither barred nor seen by any
// check of the copy.
func (im ImageRef) cmykAsStored(c *image.CMYK, data []byte) {
	invert := jpegIsAdobe(data)
	if d := floatArray(im.r, im.r.resolve(im.stream.dict["Decode"])); len(d) >= 2 && d[0] == 1 && d[1] == 0 {
		invert = !invert
	}
	if !invert {
		return
	}
	for i := range c.Pix {
		c.Pix[i] = 255 - c.Pix[i]
	}
}

const (
	maxImageDim    = 1 << 16
	maxImagePixels = maxDecodedStream // 64M pixels (256 MiB NRGBA)
)

// fromSamples builds an image from raw component values.
func (im ImageRef) fromSamples(samples []byte) (image.Image, error) {
	return im.fromSamplesWithOpts(samples, 0, false)
}

// fromSamplesWithOpts builds an image from raw component values. When
// indexedMaxVal > 0, it is used as the source sample range for /Indexed /Decode
// scaling (preserving non-8-bit JPX component precision). When skipColorKey is
// true, colour-key /Mask is omitted because the caller applies it on native
// unscaled samples.
func (im ImageRef) fromSamplesWithOpts(samples []byte, indexedMaxVal float64, skipColorKey bool) (image.Image, error) {
	w, h := im.Width, im.Height
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("gopdf: image has no dimensions")
	}
	if w > maxImageDim || h > maxImageDim || int64(w)*int64(h) > maxImagePixels {
		return nil, fmt.Errorf("gopdf: image dimensions %dx%d exceed maximum size", w, h)
	}
	bpc := im.BitsPerComponent
	if bpc == 0 {
		bpc = 8
	}
	switch bpc {
	case 1, 2, 4, 8, 16:
	default:
		return nil, fmt.Errorf("gopdf: unsupported BitsPerComponent %d", bpc)
	}
	r := im.r

	// An image mask is a one-bit stencil: samples /Decode maps to 0.5 or
	// less are painted ([0 1], the default, paints the zero bits).
	if im.ColorSpace == "ImageMask" {
		needed := ((int64(w) + 7) / 8) * int64(h)
		if int64(w)*int64(h) > 1<<18 && (len(samples) == 0 || int64(len(samples)) < needed/4) {
			return nil, fmt.Errorf("gopdf: image mask sample stream truncated (%d < %d bytes)", len(samples), needed)
		}
		d0, d1 := 0.0, 1.0
		if d := floatArray(r, im.stream.dict["Decode"]); len(d) >= 2 {
			d0, d1 = d[0], d[1]
		} else if len(d) == 1 && d[0] == 1 {
			d0, d1 = 1.0, 0.0
		}
		out := image.NewGray(image.Rect(0, 0, w, h))
		rd := newBitReader(samples, w, 1, 1)
		for y := 0; y < h; y++ {
			rd.startRow(y)
			for x := 0; x < w; x++ {
				if s := float64(rd.next()); d0+s*(d1-d0) <= 0.5 {
					out.SetGray(x, y, color.Gray{Y: 0})
				} else {
					out.SetGray(x, y, color.Gray{Y: 255})
				}
			}
		}
		return out, nil
	}

	space, comps, palette, err := im.colorSpaceInfo()
	if err != nil {
		return nil, err
	}
	if comps <= 0 {
		return nil, fmt.Errorf("gopdf: colour space %q has no components", space)
	}
	// A large image whose stream holds far less than its samples is
	// refused before its pixels are allocated: a few bytes cannot ask for
	// gigabytes of a picture that is nearly all missing.
	needed := ((int64(w)*int64(comps)*int64(bpc) + 7) / 8) * int64(h)
	if int64(w)*int64(h) > 1<<18 && (len(samples) == 0 || int64(len(samples)) < needed/4) {
		return nil, fmt.Errorf("gopdf: image sample stream truncated (%d < %d bytes)", len(samples), needed)
	}
	csObj := readColorSpace(r, im.stream.dict["ColorSpace"], 0)
	maxVal := float64((uint32(1) << uint(bpc)) - 1)
	idxMaxVal := maxVal
	if indexedMaxVal > 0 {
		idxMaxVal = indexedMaxVal
	}
	rd := newBitReader(samples, w, comps, bpc)
	px := make([]uint32, comps)

	// /Decode maps the sample range onto the colour range, a pair of
	// numbers for each component; [1 0] turns a component around.
	// For Indexed spaces, /Decode maps [0, 2^bpc-1] onto [Dmin, Dmax]
	// palette indices (ISO 32000-1 §8.9.5.2).
	dec := floatArray(r, im.stream.dict["Decode"])
	unit := func(c int) float64 { return float64(px[c]) / maxVal }
	if space != "Indexed" && len(dec) >= 2*comps {
		unit = func(c int) float64 {
			lo, hi := dec[2*c], dec[2*c+1]
			v := lo + float64(px[c])/maxVal*(hi-lo)
			if csObj != nil && csObj.lab != nil {
				return v
			}
			return clamp01(v)
		}
	} else if csObj != nil && csObj.lab != nil && comps >= 3 {
		rng := csObj.lab.rng
		unit = func(c int) float64 {
			t := float64(px[c]) / maxVal
			switch c {
			case 0:
				return t * 100
			case 1:
				return rng[0] + t*(rng[1]-rng[0])
			case 2:
				return rng[2] + t*(rng[3]-rng[2])
			}
			return t
		}
	}
	maxIdx := 255
	if csObj != nil && csObj.hasHival && csObj.hival >= 0 && csObj.hival <= 255 {
		maxIdx = csObj.hival
	}
	indexedIndex := func(raw uint32) int {
		if len(dec) >= 2 {
			v := dec[0] + float64(raw)/idxMaxVal*(dec[1]-dec[0])
			if math.IsNaN(v) || v <= 0 {
				return 0
			}
			if v >= float64(maxIdx) {
				return maxIdx
			}
			return int(math.Round(v))
		}
		if raw > uint32(maxIdx) {
			return maxIdx
		}
		return int(raw)
	}

	useCal := csObj != nil && csObj.isCalibrated()
	if useCal && space == "Indexed" && (csObj.indexed == nil || csObj.base == nil) {
		useCal = false
	}

	// A DeviceCMYK image whose soft mask has a /Matte keeps its CMYK
	// samples, so that the matte is taken out in the space it was
	// blended in (Decode). A colour key does not apply: /SMask overrides
	// /Mask.
	if !useCal && space == "DeviceCMYK" && comps >= 4 && im.stream.dict["SMaskInData"] == nil && im.hasSMaskMatte() {
		cmykOut := image.NewCMYK(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			rd.startRow(y)
			for x := 0; x < w; x++ {
				for c := 0; c < comps; c++ {
					px[c] = rd.next()
				}
				cmykOut.SetCMYK(x, y, color.CMYK{
					C: clampByte(unit(0) * 255),
					M: clampByte(unit(1) * 255),
					Y: clampByte(unit(2) * 255),
					K: clampByte(unit(3) * 255),
				})
			}
		}
		return cmykOut, nil
	}

	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	var compBuf []float64
	if useCal {
		compBuf = make([]float64, comps)
	}
	// ISO 32000-1 §8.9.6.4 Colour Key Masking on raw component sample values.
	var keyBounds []int64
	if !skipColorKey {
		keyBounds = im.colorKeyBounds(comps)
	}
	isKeyMasked := func() bool {
		if len(keyBounds) < 2*comps {
			return false
		}
		for c := 0; c < comps; c++ {
			v := int64(px[c])
			if v < keyBounds[2*c] || v > keyBounds[2*c+1] {
				return false
			}
		}
		return true
	}

	for y := 0; y < h; y++ {
		rd.startRow(y)
		row := out.Pix[y*out.Stride : y*out.Stride+4*w]
		for x := 0; x < w; x++ {
			for c := 0; c < comps; c++ {
				px[c] = rd.next()
			}
			alpha := uint8(255)
			if isKeyMasked() {
				alpha = 0
			}
			if useCal {
				if space == "Indexed" {
					compBuf[0] = float64(indexedIndex(px[0]))
				} else {
					for c := 0; c < comps; c++ {
						compBuf[c] = unit(c)
					}
				}
				rgb := csObj.toRGB(compBuf, [3]float64{})
				out.SetNRGBA(x, y, color.NRGBA{
					clampByte(rgb[0] * 255),
					clampByte(rgb[1] * 255),
					clampByte(rgb[2] * 255),
					alpha,
				})
				continue
			}
			var col color.NRGBA
			switch space {
			case "Indexed":
				idx := indexedIndex(px[0])
				if idx >= 0 && idx < len(palette)/3 {
					col = color.NRGBA{palette[idx*3], palette[idx*3+1], palette[idx*3+2], alpha}
				} else {
					col = color.NRGBA{0, 0, 0, alpha}
				}
			case "DeviceGray", "CalGray", "G":
				v := clampByte(unit(0) * 255)
				col = color.NRGBA{v, v, v, alpha}
			case "Separation":
				// Without a usable tint function, tint 0 = white paper, 1 = full ink.
				v := clampByte((1 - unit(0)) * 255)
				col = color.NRGBA{v, v, v, alpha}
			case "DeviceN":
				if comps == 4 {
					k := unit(3)
					col = color.NRGBA{
						clampByte((1 - unit(0)) * (1 - k) * 255),
						clampByte((1 - unit(1)) * (1 - k) * 255),
						clampByte((1 - unit(2)) * (1 - k) * 255),
						alpha,
					}
				} else {
					maxInk := 0.0
					for c := 0; c < comps; c++ {
						if u := unit(c); u > maxInk {
							maxInk = u
						}
					}
					v := clampByte((1 - maxInk) * 255)
					col = color.NRGBA{v, v, v, alpha}
				}
			case "DeviceCMYK", "CMYK":
				k := unit(3)
				col = color.NRGBA{
					clampByte((1 - unit(0)) * (1 - k) * 255),
					clampByte((1 - unit(1)) * (1 - k) * 255),
					clampByte((1 - unit(2)) * (1 - k) * 255),
					alpha,
				}
			default: // DeviceRGB and anything three-component
				if comps >= 3 {
					col = color.NRGBA{
						clampByte(unit(0) * 255),
						clampByte(unit(1) * 255),
						clampByte(unit(2) * 255),
						alpha,
					}
				} else {
					v := clampByte(unit(0) * 255)
					col = color.NRGBA{v, v, v, alpha}
				}
			}
			// out.SetNRGBA(x, y, col), without its bounds check per pixel.
			row[4*x], row[4*x+1], row[4*x+2], row[4*x+3] = col.R, col.G, col.B, col.A
		}
	}
	return out, nil
}

// colorSpaceInfo resolves the image's colour space to a family, a
// component count and, for indexed images, an RGB palette.
func (im ImageRef) colorSpaceInfo() (string, int, []byte, error) {
	r := im.r
	cs := r.resolve(im.stream.dict["ColorSpace"])
	if cs == nil {
		switch im.ColorSpace {
		case "DeviceGray", "CalGray", "G":
			return "DeviceGray", 1, nil, nil
		case "DeviceCMYK", "CMYK":
			return "DeviceCMYK", 4, nil, nil
		}
	}
	switch t := cs.(type) {
	case Name:
		switch t {
		case "DeviceGray", "CalGray", "G":
			return "DeviceGray", 1, nil, nil
		case "DeviceCMYK", "CMYK":
			return "DeviceCMYK", 4, nil, nil
		case "DeviceRGB", "CalRGB", "RGB":
			return "DeviceRGB", 3, nil, nil
		}
		return "DeviceRGB", 3, nil, nil
	case Array:
		if len(t) == 0 {
			return "DeviceRGB", 3, nil, nil
		}
		family, _ := r.resolve(t[0]).(Name)
		switch family {
		case "Indexed", "I":
			if len(t) < 4 {
				return "", 0, nil, fmt.Errorf("gopdf: malformed indexed colour space")
			}
			base := colorSpaceName(r, t[1])
			lookup, err := im.paletteBytes(t[3])
			if err != nil {
				return "", 0, nil, err
			}
			return "Indexed", 1, expandPalette(base, lookup), nil
		case "ICCBased":
			n := 3
			if s, ok := r.resolve(t[len(t)-1]).(*rawStream); ok {
				if v, ok := toInt(r.resolve(s.dict["N"])); ok && v > 0 {
					n = v
				}
			}
			switch n {
			case 1:
				return "DeviceGray", 1, nil, nil
			case 4:
				return "DeviceCMYK", 4, nil, nil
			default:
				return "DeviceRGB", 3, nil, nil
			}
		case "DeviceN":
			if len(t) < 2 {
				return "", 0, nil, fmt.Errorf("gopdf: malformed DeviceN colour space")
			}
			names, ok := r.resolve(t[1]).(Array)
			if !ok || len(names) == 0 {
				return "", 0, nil, fmt.Errorf("gopdf: malformed DeviceN colour space")
			}
			if len(names) > 32 {
				return "", 0, nil, fmt.Errorf("gopdf: DeviceN colour space has too many components (%d)", len(names))
			}
			return "DeviceN", len(names), nil, nil
		case "Separation":
			return "Separation", 1, nil, nil
		case "CalGray":
			return "DeviceGray", 1, nil, nil
		}
		return "DeviceRGB", 3, nil, nil
	}
	return "DeviceRGB", 3, nil, nil
}

// paletteBytes reads an indexed colour space's lookup table, which may be
// a string or a stream.
func (im ImageRef) paletteBytes(v any) ([]byte, error) {
	switch t := im.r.resolve(v).(type) {
	case String:
		return []byte(t), nil
	case *rawStream:
		return im.r.decodeStream(t.dict, t.data)
	}
	return nil, fmt.Errorf("gopdf: indexed colour space has no lookup table")
}

// expandPalette converts a lookup table to RGB triples.
func expandPalette(base string, lookup []byte) []byte {
	switch base {
	case "DeviceGray", "CalGray", "G":
		out := make([]byte, 0, len(lookup)*3)
		for _, v := range lookup {
			out = append(out, v, v, v)
		}
		return out
	case "DeviceCMYK", "CMYK":
		out := make([]byte, 0, len(lookup)/4*3)
		for i := 0; i+3 < len(lookup); i += 4 {
			k := float64(lookup[i+3]) / 255
			out = append(out,
				uint8((1-float64(lookup[i])/255)*(1-k)*255),
				uint8((1-float64(lookup[i+1])/255)*(1-k)*255),
				uint8((1-float64(lookup[i+2])/255)*(1-k)*255))
		}
		return out
	default:
		return lookup
	}
}

// softMaskWithMatte decodes the image's /SMask (honouring its /Decode array,
// including inverted /Decode [1 0]) and returns any /Matte colour components
// declared on the soft-mask dictionary (ISO 32000-1 §11.6.5.3), in the
// parent image's colour space.
func (im ImageRef) softMaskWithMatte() (*image.Gray, []float64, error) {
	stm, ok := im.r.resolve(im.stream.dict["SMask"]).(*rawStream)
	if !ok {
		return nil, nil, nil
	}
	// ISO 32000-1 §11.6.5.3 Table 145: a soft-mask image's samples are pure
	// DeviceGray opacity values in [0, 1] mapped through its own /Decode array.
	maskDict := cloneDict(stm.dict)
	maskDict["ColorSpace"] = Name("DeviceGray")
	delete(maskDict, "ImageMask")
	maskStm := &rawStream{dict: maskDict, data: stm.data}

	sub := im.r.describeImage(maskStm, nil)
	sub.ColorSpace = "DeviceGray"
	m, err := sub.decodeBase()
	if err != nil || m == nil {
		return nil, nil, nil // a mask we cannot read simply leaves the image opaque
	}
	m = fitDeclared(m, sub.Width, sub.Height)
	matte := floatArray(im.r, stm.dict["Matte"])
	if len(matte) == 0 {
		matte = floatArray(im.r, im.stream.dict["Matte"])
	}
	return maskGray(m), matte, nil
}

// maskGray is a decoded soft mask as grey, pixel by pixel through
// GrayModel, at the origin.
func maskGray(m image.Image) *image.Gray {
	b := m.Bounds()
	out := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	switch src := m.(type) {
	case *image.Gray:
		// GrayModel hands a grey on as it is: the rows are copied.
		for y := 0; y < b.Dy(); y++ {
			i := src.PixOffset(b.Min.X, b.Min.Y+y)
			copy(out.Pix[y*out.Stride:y*out.Stride+b.Dx()], src.Pix[i:i+b.Dx()])
		}
		return out
	case *image.NRGBA:
		// The mask's own samples, read as grey (fromSamples): an opaque
		// grey pixel's value through GrayModel is worked out once for
		// each of the 256, any other pixel's as before.
		var grey [256]uint8
		for v := range grey {
			grey[v] = color.GrayModel.Convert(color.NRGBA{uint8(v), uint8(v), uint8(v), 255}).(color.Gray).Y
		}
		for y := 0; y < b.Dy(); y++ {
			i := src.PixOffset(b.Min.X, b.Min.Y+y)
			srow := src.Pix[i : i+4*b.Dx()]
			orow := out.Pix[y*out.Stride : y*out.Stride+b.Dx()]
			for x := range orow {
				p := srow[4*x : 4*x+4]
				if p[0] == p[1] && p[1] == p[2] && p[3] == 255 {
					orow[x] = grey[p[0]]
				} else {
					orow[x] = color.GrayModel.Convert(color.NRGBA{p[0], p[1], p[2], p[3]}).(color.Gray).Y
				}
			}
		}
		return out
	}
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			c := color.GrayModel.Convert(m.At(b.Min.X+x, b.Min.Y+y)).(color.Gray)
			out.SetGray(x, y, c)
		}
	}
	return out
}

// matteToRGB converts /Matte components (defined in the parent image's colour
// space per ISO 32000-1 §11.6.5.3) to sRGB [0,1]^3.
func (im ImageRef) matteToRGB(vals []float64) [3]float64 {
	if csObj := readColorSpace(im.r, im.stream.dict["ColorSpace"], 0); csObj != nil && csObj.isCalibrated() &&
		len(vals) >= csObj.components() {
		return csObj.toRGB(vals[:csObj.components()], [3]float64{})
	}
	switch len(vals) {
	case 1:
		v := clamp01(vals[0])
		return [3]float64{v, v, v}
	case 4:
		c, m, y, k := clamp01(vals[0]), clamp01(vals[1]), clamp01(vals[2]), clamp01(vals[3])
		return [3]float64{(1 - c) * (1 - k), (1 - m) * (1 - k), (1 - y) * (1 - k)}
	default:
		if len(vals) >= 3 {
			return [3]float64{clamp01(vals[0]), clamp01(vals[1]), clamp01(vals[2])}
		}
		return [3]float64{}
	}
}

// explicitMask decodes an explicit 1-bit /Mask image stream (ISO 32000-1 §8.9.6.3)
// into an alpha map where painted samples (decoded dark, <128) yield 255 and
// masked-out samples yield 0.
func (im ImageRef) explicitMask() *image.Gray {
	stm, ok := im.r.resolve(im.stream.dict["Mask"]).(*rawStream)
	if !ok {
		return nil
	}
	sub := im.r.describeImage(stm, nil)
	sub.ColorSpace = "ImageMask"
	sub.BitsPerComponent = 1
	m, err := sub.decodeBase()
	if err != nil || m == nil {
		return nil
	}
	m = fitDeclared(m, sub.Width, sub.Height)
	b := m.Bounds()
	out := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			g := color.GrayModel.Convert(m.At(b.Min.X+x, b.Min.Y+y)).(color.Gray)
			if g.Y < 128 {
				out.SetGray(x, y, color.Gray{Y: 255})
			} else {
				out.SetGray(x, y, color.Gray{Y: 0})
			}
		}
	}
	return out
}

// colorKeyBounds parses a colour-key /Mask [min0 max0 ...] integer array
// (ISO 32000-1 §8.9.6.4). When comps > 0, requires at least 2*comps entries.
func (im ImageRef) colorKeyBounds(comps int) []int64 {
	arr, ok := im.r.resolve(im.stream.dict["Mask"]).(Array)
	if !ok || len(arr) < 2 || len(arr)%2 != 0 {
		return nil
	}
	if comps > 0 && len(arr) < 2*comps {
		return nil
	}
	out := make([]int64, len(arr))
	for i, e := range arr {
		v, ok := toInt(im.r.resolve(e))
		if !ok {
			return nil
		}
		out[i] = int64(v)
	}
	return out
}

// applyColorKeyImage masks pixels in a decoded image whose channel values fall
// inside all [min_i, max_i] ranges.
func applyColorKeyImage(base image.Image, bounds []int64) image.Image {
	b := base.Bounds()
	out := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	nPairs := len(bounds) / 2
	cmykImg, isCMYK := base.(*image.CMYK)
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			c := color.NRGBAModel.Convert(base.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			masked := false
			switch {
			case isCMYK && nPairs >= 4:
				p := cmykImg.CMYKAt(b.Min.X+x, b.Min.Y+y)
				masked = int64(p.C) >= bounds[0] && int64(p.C) <= bounds[1] &&
					int64(p.M) >= bounds[2] && int64(p.M) <= bounds[3] &&
					int64(p.Y) >= bounds[4] && int64(p.Y) <= bounds[5] &&
					int64(p.K) >= bounds[6] && int64(p.K) <= bounds[7]
			case nPairs == 1:
				g := int64(color.GrayModel.Convert(c).(color.Gray).Y)
				masked = g >= bounds[0] && g <= bounds[1]
			case nPairs >= 3:
				r, g, bl := int64(c.R), int64(c.G), int64(c.B)
				masked = r >= bounds[0] && r <= bounds[1] &&
					g >= bounds[2] && g <= bounds[3] &&
					bl >= bounds[4] && bl <= bounds[5]
			}
			if masked {
				c.A = 0
			}
			out.SetNRGBA(x, y, c)
		}
	}
	return out
}

// applyColorKey1BitImage applies ISO 32000-1 §8.9.6.4 colour-key masking to a
// 1-bit bi-level image (CCITTFaxDecode / JBIG2Decode) whose decoded pixels are
// 0 (black) or 255 (white), scaling each pixel back to its raw 0/1 sample
// before comparing against bounds.
func applyColorKey1BitImage(base image.Image, bounds []int64, inverted bool) image.Image {
	b := base.Bounds()
	out := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			g := color.GrayModel.Convert(base.At(b.Min.X+x, b.Min.Y+y)).(color.Gray).Y
			raw := int64(0)
			if g >= 128 {
				raw = 1
			}
			if inverted {
				raw = 1 - raw
			}
			a := uint8(255)
			if raw >= bounds[0] && raw <= bounds[1] {
				a = 0
			}
			out.SetNRGBA(x, y, color.NRGBA{g, g, g, a})
		}
	}
	return out
}

// applySoftMask combines an image with a separately sized alpha
// channel. The result has the finer of the two grids on each axis.
func applySoftMask(base image.Image, mask *image.Gray) image.Image {
	return applySoftMaskWithMatte(base, mask, [3]float64{}, false)
}

// applySoftMaskWithMatte applies an alpha soft mask and, when hasMatte is
// true, removes pre-blended /Matte colour per ISO 32000-1 §11.6.5.3:
// c = m + (c' - m) / alpha.
func applySoftMaskWithMatte(base image.Image, mask *image.Gray, matte [3]float64, hasMatte bool) image.Image {
	b := base.Bounds()
	mb := mask.Bounds()
	if mb.Dx() == 0 || mb.Dy() == 0 || b.Dx() == 0 || b.Dy() == 0 {
		return base
	}
	w, h := b.Dx(), b.Dy()
	if mb.Dx() > w {
		w = mb.Dx()
	}
	if mb.Dy() > h {
		h = mb.Dy()
	}
	if w > maxImageDim || h > maxImageDim || int64(w)*int64(h) > maxImagePixels {
		// Fall back to the base image's bounded dimensions to prevent
		// orthogonal dimension amplification (e.g. 10000x1 base + 1x10000 mask).
		w, h = b.Dx(), b.Dy()
		if w > maxImageDim || h > maxImageDim || int64(w)*int64(h) > maxImagePixels {
			return base
		}
	}
	unmatte := func(ch uint8, m, a float64) uint8 {
		v := m + (float64(ch)/255.0-m)/a
		return clampByte(v * 255.0)
	}
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	// NRGBAModel hands an NRGBA colour on as it is: from an NRGBA
	// picture (fromSamples) the pixel is read straight from its bytes.
	nb, _ := base.(*image.NRGBA)
	for y := 0; y < h; y++ {
		by := int(int64(y) * int64(b.Dy()) / int64(h))
		my := int(int64(y) * int64(mb.Dy()) / int64(h))
		row := out.Pix[y*out.Stride : y*out.Stride+4*w]
		for x := 0; x < w; x++ {
			bx := int(int64(x) * int64(b.Dx()) / int64(w))
			mx := int(int64(x) * int64(mb.Dx()) / int64(w))
			var c color.NRGBA
			if nb != nil {
				i := nb.PixOffset(b.Min.X+bx, b.Min.Y+by)
				c = color.NRGBA{nb.Pix[i], nb.Pix[i+1], nb.Pix[i+2], nb.Pix[i+3]}
			} else {
				c = color.NRGBAModel.Convert(base.At(b.Min.X+bx, b.Min.Y+by)).(color.NRGBA)
			}
			aByte := mask.GrayAt(mb.Min.X+mx, mb.Min.Y+my).Y
			if hasMatte {
				if aByte == 0 {
					c = color.NRGBA{0, 0, 0, 0}
				} else if aByte < 255 {
					a := float64(aByte) / 255.0
					c.R = unmatte(c.R, matte[0], a)
					c.G = unmatte(c.G, matte[1], a)
					c.B = unmatte(c.B, matte[2], a)
					c.A = aByte
				} else {
					c.A = 255
				}
			} else {
				c.A = aByte
			}
			row[4*x], row[4*x+1], row[4*x+2], row[4*x+3] = c.R, c.G, c.B, c.A
		}
	}
	return out
}

// bitReader walks packed component samples, where each row restarts on a
// byte boundary.
type bitReader struct {
	data     []byte
	rowBytes int64
	bpc      int
	pos      int64 // bit position within the current row
	rowStart int64
}

func newBitReader(data []byte, width, comps, bpc int) *bitReader {
	var rowBytes int64
	if width > 0 && comps > 0 && bpc > 0 {
		rowBits := int64(width) * int64(comps) * int64(bpc)
		if rowBits > 0 && rowBits/int64(bpc)/int64(comps) == int64(width) {
			rowBytes = (rowBits + 7) / 8
		}
	}
	return &bitReader{
		data:     data,
		rowBytes: rowBytes,
		bpc:      bpc,
	}
}

func (b *bitReader) startRow(y int) {
	b.rowStart = int64(y) * b.rowBytes
	b.pos = 0
}

func (b *bitReader) next() uint32 {
	if b.bpc == 8 {
		// A sample is a whole byte: the byte, read at once rather than
		// bit by bit as below; past the data, 0 (as below).
		i := b.rowStart + b.pos>>3
		if i < 0 || i >= int64(len(b.data)) {
			return 0
		}
		b.pos += 8
		return uint32(b.data[i])
	}
	var v uint32
	for i := 0; i < b.bpc; i++ {
		byteIdx := b.rowStart + (b.pos >> 3)
		if byteIdx < 0 || byteIdx >= int64(len(b.data)) {
			// Past the data the missing bits read as 0.
			return v << uint(b.bpc-i)
		}
		bit := (b.data[byteIdx] >> uint(7-(b.pos&7))) & 1
		v = v<<1 | uint32(bit)
		b.pos++
	}
	return v
}

// jpegHasAdobeAPP14 reports whether data carries an Adobe APP14 marker segment
// and returns its byte offset of the transform byte (or -1 if absent), plus
// the component count parsed from SOF.
func jpegInspectAPP14AndComps(data []byte) (app14TransformOff int, comps int, sofOff int) {
	app14TransformOff = -1
	sofOff = -1
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return
	}
	i := 2
	for i+1 < len(data) {
		if data[i] != 0xFF {
			break
		}
		for i < len(data) && data[i] == 0xFF {
			i++
		}
		if i >= len(data) {
			break
		}
		marker := data[i]
		i++
		if marker == 0xD9 || marker == 0xDA { // EOI or SOS
			break
		}
		if marker >= 0xD0 && marker <= 0xD7 || marker == 0x01 {
			continue
		}
		if i+2 > len(data) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(data[i : i+2]))
		if segLen < 2 || i+segLen > len(data) {
			break
		}
		// APP14 "Adobe" segment: 2(len) + 5("Adobe") + 2(ver) + 2(flags0) + 2(flags1) + 1(transform) = 14
		if marker == 0xEE && segLen >= 14 && string(data[i+2:i+7]) == "Adobe" {
			app14TransformOff = i + 13
		}
		// SOF0..SOF3, SOF5..SOF7, SOF9..SOF11, SOF13..SOF15
		if (marker >= 0xC0 && marker <= 0xC3) || (marker >= 0xC5 && marker <= 0xC7) ||
			(marker >= 0xC9 && marker <= 0xCB) || (marker >= 0xCD && marker <= 0xCF) {
			sofOff = i - 2
			if segLen >= 8 {
				comps = int(data[i+7])
			}
			break
		}
		i += segLen
	}
	return
}

// jpegStripJFIFPrefix copies JPEG bytes [0:limit) while omitting any JFIF APP0
// segments so Go's stdlib image/jpeg respects an injected Adobe APP14 transform=0
// marker (image/jpeg ignores APP14 whenever a JFIF APP0 header is present).
func jpegStripJFIFPrefix(data []byte, limit int) []byte {
	if limit < 2 || limit > len(data) {
		return data[:limit]
	}
	out := make([]byte, 0, limit)
	out = append(out, data[0], data[1]) // SOI
	i := 2
	for i < limit {
		segStart := i
		if data[i] != 0xFF {
			out = append(out, data[i:limit]...)
			break
		}
		for i < limit && data[i] == 0xFF {
			i++
		}
		if i >= limit {
			out = append(out, data[segStart:limit]...)
			break
		}
		marker := data[i]
		i++
		if (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 || marker == 0xD8 || marker == 0xD9 {
			out = append(out, data[segStart:i]...)
			continue
		}
		if i+2 > limit {
			out = append(out, data[segStart:limit]...)
			break
		}
		segLen := int(binary.BigEndian.Uint16(data[i : i+2]))
		if segLen < 2 || i+segLen > limit {
			out = append(out, data[segStart:limit]...)
			break
		}
		segEnd := i + segLen
		if marker == 0xE0 && segLen >= 7 && string(data[i+2:i+7]) == "JFIF\x00" {
			i = segEnd
			continue
		}
		out = append(out, data[segStart:segEnd]...)
		i = segEnd
	}
	return out
}

// applyDCTColorTransform honors ISO 32000-1 §7.4.8 /DecodeParms /ColorTransform
// (0 = no YCbCr/YCCK transform, 1 = apply YCbCr/YCCK transform) by injecting an
// Adobe APP14 marker before Go's standard image/jpeg decoder when no Adobe APP14
// marker is already present. Per ISO 32000-1 §7.4.8 Table 13, an existing Adobe
// APP14 marker takes precedence over /ColorTransform.
func applyDCTColorTransform(r *Reader, data []byte, parm Dict) []byte {
	if parm == nil {
		return data
	}
	ct, ok := toInt(r.resolve(parm["ColorTransform"]))
	if !ok {
		return data
	}
	app14Off, comps, sofOff := jpegInspectAPP14AndComps(data)
	if comps != 3 && comps != 4 {
		return data
	}
	// ISO 32000-1 §7.4.8 Table 13: an existing Adobe APP14 marker overrides
	// /ColorTransform, so leave data untouched.
	if app14Off >= 0 {
		return data
	}
	if sofOff < 2 {
		return data
	}
	var wantTransform byte
	if ct == 0 {
		wantTransform = 0
	} else if comps == 3 {
		wantTransform = 1 // YCbCr
	} else {
		wantTransform = 2 // YCCK
	}
	app14 := []byte{
		0xFF, 0xEE, 0x00, 0x0E,
		'A', 'd', 'o', 'b', 'e',
		0x00, 0x64, 0x00, 0x00, 0x00, 0x00,
		wantTransform,
	}
	prefix := data[:sofOff]
	if wantTransform == 0 && comps == 3 {
		prefix = jpegStripJFIFPrefix(data, sofOff)
	}
	out := make([]byte, 0, len(prefix)+len(app14)+len(data)-sofOff)
	out = append(out, prefix...)
	out = append(out, app14...)
	out = append(out, data[sofOff:]...)
	return out
}

// postProcessJPEG is applyJPEGColorAndDecode under the name the scan
// converter's callers use.
func (im ImageRef) postProcessJPEG(img image.Image, jpegData []byte) image.Image {
	return im.applyJPEGColorAndDecode(img, jpegData)
}

// applyJPEGColorAndDecode applies colour-key masking on raw decoded JPEG
// samples (§8.9.6.4), then applies the PDF image dictionary's /Decode array
// (including ISO 32000-1 §8.9.5.2 Table 90 defaults for /Lab) and
// calibrated/ICC /ColorSpace (§8.9.5).
func (im ImageRef) applyJPEGColorAndDecode(img image.Image, jpegData []byte) image.Image {
	if im.r == nil || im.stream == nil {
		return img
	}
	csObj := readColorSpace(im.r, im.stream.dict["ColorSpace"], 0)
	dec := floatArray(im.r, im.stream.dict["Decode"])
	useCal := csObj != nil && csObj.isCalibrated()
	nonIdentityDec := !decodeArrayIsIdentity(dec)
	// Go's image/jpeg undoes Adobe's APP14 CMYK inversion automatically, whereas
	// PDF's DCTDecode delivers raw stored samples and relies on /Decode [1 0 ...].
	cmykImg, isCMYK := img.(*image.CMYK)
	grayImg, isGray := img.(*image.Gray)
	nComps := 3
	if isCMYK {
		nComps = 4
	} else if isGray {
		nComps = 1
	}
	keyBounds := im.colorKeyBounds(nComps)
	hasColorKey := len(keyBounds) >= 2*nComps
	hasExplicitDec := len(dec) >= 2*nComps
	adobeCMYK := isCMYK && jpegIsAdobe(jpegData)
	isFullInvert := len(dec) == 8 &&
		math.Abs(dec[0]-1) < 1e-6 && math.Abs(dec[1]) < 1e-6 &&
		math.Abs(dec[2]-1) < 1e-6 && math.Abs(dec[3]) < 1e-6 &&
		math.Abs(dec[4]-1) < 1e-6 && math.Abs(dec[5]) < 1e-6 &&
		math.Abs(dec[6]-1) < 1e-6 && math.Abs(dec[7]) < 1e-6
	if !useCal && !nonIdentityDec && !hasColorKey {
		if isCMYK {
			im.cmykAsStored(cmykImg, jpegData)
		}
		return img
	}
	if !useCal && adobeCMYK && isFullInvert && !hasColorKey {
		// Undoing Go's Adobe inversion and applying /Decode [1 0 1 0 1 0 1 0]
		// cancel out, leaving Go's decoded CMYK pixels directly usable.
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	applyDec := func(v float64, c int) float64 {
		if hasExplicitDec && (nonIdentityDec || (csObj != nil && csObj.lab != nil)) && 2*c+1 < len(dec) {
			lo, hi := dec[2*c], dec[2*c+1]
			res := lo + v*(hi-lo)
			if csObj != nil && csObj.lab != nil {
				return res
			}
			return clamp01(res)
		}
		if csObj != nil && csObj.lab != nil {
			// ISO 32000-1 §8.9.5.2 Table 90 default /Decode for /Lab:
			// [0 100 amin amax bmin bmax].
			rng := csObj.lab.rng
			switch c {
			case 0:
				return v * 100
			case 1:
				return rng[0] + v*(rng[1]-rng[0])
			case 2:
				return rng[2] + v*(rng[3]-rng[2])
			}
		}
		return v
	}
	if isCMYK {
		var comp [4]float64
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				p := cmykImg.CMYKAt(b.Min.X+x, b.Min.Y+y)
				rawC, rawM, rawY, rawK := int64(p.C), int64(p.M), int64(p.Y), int64(p.K)
				if adobeCMYK {
					rawC, rawM, rawY, rawK = 255-rawC, 255-rawM, 255-rawY, 255-rawK
				}
				alpha := uint8(255)
				if hasColorKey &&
					rawC >= keyBounds[0] && rawC <= keyBounds[1] &&
					rawM >= keyBounds[2] && rawM <= keyBounds[3] &&
					rawY >= keyBounds[4] && rawY <= keyBounds[5] &&
					rawK >= keyBounds[6] && rawK <= keyBounds[7] {
					alpha = 0
				}
				comp[0] = applyDec(float64(rawC)/255, 0)
				comp[1] = applyDec(float64(rawM)/255, 1)
				comp[2] = applyDec(float64(rawY)/255, 2)
				comp[3] = applyDec(float64(rawK)/255, 3)
				var rgb [3]float64
				if useCal && csObj.components() == 4 {
					rgb = csObj.toRGB(comp[:], [3]float64{})
				} else {
					rgb = [3]float64{
						(1 - comp[0]) * (1 - comp[3]),
						(1 - comp[1]) * (1 - comp[3]),
						(1 - comp[2]) * (1 - comp[3]),
					}
				}
				out.SetNRGBA(x, y, color.NRGBA{
					clampByte(rgb[0] * 255),
					clampByte(rgb[1] * 255),
					clampByte(rgb[2] * 255),
					alpha,
				})
			}
		}
		return out
	}
	if isGray {
		var comp [1]float64
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				rawG := int64(grayImg.GrayAt(b.Min.X+x, b.Min.Y+y).Y)
				alpha := uint8(255)
				if hasColorKey && rawG >= keyBounds[0] && rawG <= keyBounds[1] {
					alpha = 0
				}
				g := applyDec(float64(rawG)/255, 0)
				var rgb [3]float64
				if useCal && csObj.components() == 1 {
					comp[0] = g
					rgb = csObj.toRGB(comp[:], [3]float64{})
				} else {
					rgb = [3]float64{g, g, g}
				}
				out.SetNRGBA(x, y, color.NRGBA{
					clampByte(rgb[0] * 255),
					clampByte(rgb[1] * 255),
					clampByte(rgb[2] * 255),
					alpha,
				})
			}
		}
		return out
	}
	var comp [3]float64
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r16, g16, b16, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			rawR, rawG, rawB := int64(r16>>8), int64(g16>>8), int64(b16>>8)
			alpha := uint8(255)
			if hasColorKey &&
				rawR >= keyBounds[0] && rawR <= keyBounds[1] &&
				rawG >= keyBounds[2] && rawG <= keyBounds[3] &&
				rawB >= keyBounds[4] && rawB <= keyBounds[5] {
				alpha = 0
			}
			comp[0] = applyDec(float64(r16)/65535, 0)
			comp[1] = applyDec(float64(g16)/65535, 1)
			comp[2] = applyDec(float64(b16)/65535, 2)
			var rgb [3]float64
			if useCal && csObj.components() == 3 {
				rgb = csObj.toRGB(comp[:], [3]float64{})
			} else {
				rgb = comp
			}
			out.SetNRGBA(x, y, color.NRGBA{
				clampByte(rgb[0] * 255),
				clampByte(rgb[1] * 255),
				clampByte(rgb[2] * 255),
				alpha,
			})
		}
	}
	return out
}

// hasSMaskMatte reports whether the image's soft mask (or, failing that,
// the image itself) declares a /Matte.
func (im ImageRef) hasSMaskMatte() bool {
	if im.stream == nil || im.r == nil {
		return false
	}
	if stm, ok := im.r.resolve(im.stream.dict["SMask"]).(*rawStream); ok {
		if len(floatArray(im.r, stm.dict["Matte"])) > 0 {
			return true
		}
	}
	return len(floatArray(im.r, im.stream.dict["Matte"])) > 0
}

// applySoftMaskCMYKMatte is applySoftMaskWithMatte for samples still in
// DeviceCMYK with a four-component /Matte: the matte is taken out in CMYK,
// c = m + (c' - m) / alpha, before the colour is converted, since the
// conversion to RGB does not commute with the blend.
func applySoftMaskCMYKMatte(base *image.CMYK, mask *image.Gray, matte []float64) image.Image {
	b := base.Bounds()
	mb := mask.Bounds()
	if mb.Dx() == 0 || mb.Dy() == 0 || b.Dx() == 0 || b.Dy() == 0 {
		return base
	}
	w, h := max(b.Dx(), mb.Dx()), max(b.Dy(), mb.Dy())
	if w > maxImageDim || h > maxImageDim || int64(w)*int64(h) > maxImagePixels {
		w, h = b.Dx(), b.Dy()
		if w > maxImageDim || h > maxImageDim || int64(w)*int64(h) > maxImagePixels {
			return base
		}
	}
	mc, mm, my, mk := clamp01(matte[0]), clamp01(matte[1]), clamp01(matte[2]), clamp01(matte[3])
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		by := b.Min.Y + int(int64(y)*int64(b.Dy())/int64(h))
		myPos := mb.Min.Y + int(int64(y)*int64(mb.Dy())/int64(h))
		for x := 0; x < w; x++ {
			px := base.CMYKAt(b.Min.X+int(int64(x)*int64(b.Dx())/int64(w)), by)
			a8 := mask.GrayAt(mb.Min.X+int(int64(x)*int64(mb.Dx())/int64(w)), myPos).Y
			if a8 == 0 {
				continue // fully transparent: nothing of the colour is left to recover
			}
			cf, mf, yf, kf := float64(px.C)/255, float64(px.M)/255, float64(px.Y)/255, float64(px.K)/255
			if a8 < 255 {
				a := float64(a8) / 255
				cf = clamp01(mc + (cf-mc)/a)
				mf = clamp01(mm + (mf-mm)/a)
				yf = clamp01(my + (yf-my)/a)
				kf = clamp01(mk + (kf-mk)/a)
			}
			rgb := cmykRGB(cf, mf, yf, kf)
			out.SetNRGBA(x, y, color.NRGBA{
				clampByte(rgb[0] * 255),
				clampByte(rgb[1] * 255),
				clampByte(rgb[2] * 255),
				a8,
			})
		}
	}
	return out
}

// --- replacing ---

// ReplaceImage swaps an image's pixels for those of m, keeping the
// placement the page already has: the new image is scaled into exactly
// the same area, whatever its pixel dimensions.
//
// The image object is shared, so every page drawing it shows the
// replacement. Alpha in m is preserved as a soft mask.
func (u *Updater) ReplaceImage(img ImageRef, m image.Image) error {
	if img.ref.Num == 0 {
		return fmt.Errorf("gopdf: image %q is not an indirect object and cannot be replaced", img.Name)
	}
	data, err := encodeImageForPDF(m)
	if err != nil {
		return err
	}
	dict := Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"Width": int64(data.width), "Height": int64(data.height),
		"ColorSpace": Name(data.colorSpace), "BitsPerComponent": int64(8),
	}
	stream := &rawStream{dict: dict, data: data.data}
	if u.scratch().Compress {
		if compressed, err := flateCompress(data.data); err == nil {
			stream.data = compressed
			dict["Filter"] = Name("FlateDecode")
		}
	}
	if data.smask != nil {
		maskDict := Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(data.width), "Height": int64(data.height),
			"ColorSpace": Name("DeviceGray"), "BitsPerComponent": int64(8),
		}
		maskStream := &rawStream{dict: maskDict, data: data.smask}
		if u.scratch().Compress {
			if compressed, err := flateCompress(data.smask); err == nil {
				maskStream.data = compressed
				maskDict["Filter"] = Name("FlateDecode")
			}
		}
		dict["SMask"] = Ref{Num: u.add(maskStream)}
	}
	u.set(img.ref.Num, stream)
	return nil
}

// encodeImageForPDF converts a Go image to the samples a PDF image
// object holds, reusing the writer's own conversion.
func encodeImageForPDF(m image.Image) (*imageData, error) {
	scratch := New()
	if _, err := scratch.AddImage(m); err != nil {
		return nil, err
	}
	return scratch.images[0], nil
}

// unitSquareBounds returns the corners of the box a transform maps the
// unit square into.
func unitSquareBounds(m matrix) (lo, hi [2]float64) {
	first := true
	for _, c := range [][2]float64{{0, 0}, {1, 0}, {0, 1}, {1, 1}} {
		x, y := m.apply(c[0], c[1])
		if first {
			lo, hi, first = [2]float64{x, y}, [2]float64{x, y}, false
			continue
		}
		lo[0], hi[0] = minF(lo[0], x), maxF(hi[0], x)
		lo[1], hi[1] = minF(lo[1], y), maxF(hi[1], y)
	}
	return lo, hi
}

// Rotation returns the angle the image is drawn at, in degrees clockwise
// from upright as seen on the page, in the range [0, 360).
//
// It is the angle of the placement's horizontal axis. A sheared placement
// has no single angle; this reports the one its baseline runs at.
func (im ImageRef) Rotation() float64 {
	if im.Matrix == ([6]float64{}) {
		return 0
	}
	// PDF space runs upwards and the page coordinates here run down, so
	// the sign of the vertical component flips.
	deg := math.Atan2(-im.Matrix[1], im.Matrix[0]) * 180 / math.Pi
	if deg < 0 {
		deg += 360
	}
	if deg >= 360 {
		deg -= 360
	}
	return deg
}

// Upright reports whether the image is drawn square to the page, which is
// when its bounding box is the picture and not merely around it.
func (im ImageRef) Upright() bool {
	return im.Matrix[1] == 0 && im.Matrix[2] == 0
}

// lastFilterName is the codec at the end of a stream's filter chain,
// which is the one that says what the data is.
func lastFilterName(r *Reader, d Dict) string {
	switch t := r.resolve(d["Filter"]).(type) {
	case Name:
		return string(t)
	case Array:
		if len(t) > 0 {
			if n, ok := r.resolve(t[len(t)-1]).(Name); ok {
				return string(n)
			}
		}
	}
	return ""
}
