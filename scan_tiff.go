package gopdf

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"math/bits"
	"os"

	"github.com/SalvioniDigitalSolutions/gopdf/internal/ccitt"
)

// Pure-Go single-page and multi-page TIFF / BigTIFF decoder (zero third-party
// deps, zero cgo) plus magic-sniffing image/file multi-page loader (TIFF,
// BigTIFF, PNG, JPEG with EXIF orientation).

const (
	tiffMaxPages    = 10000
	tiffMaxDim      = 65536
	tiffMaxPix      = 1 << 27 // ~134 megapixels cap per page (A3 at 600 DPI is 70)
	tiffMaxTotalPix = 1 << 29 // ~536 megapixels cumulative cap across all pages
)

// TIFF tag IDs (TIFF 6.0 specification).
const (
	tiffTagImageWidth       = 256
	tiffTagImageLength      = 257
	tiffTagBitsPerSample    = 258
	tiffTagCompression      = 259
	tiffTagPhotometric      = 262
	tiffTagFillOrder        = 266
	tiffTagStripOffsets     = 273
	tiffTagOrientation      = 274
	tiffTagSamplesPerPixel  = 277
	tiffTagRowsPerStrip     = 278
	tiffTagStripByteCounts  = 279
	tiffTagXResolution      = 282
	tiffTagYResolution      = 283
	tiffTagPlanarConfig     = 284
	tiffTagT4Options        = 292
	tiffTagYCbCrSubSampling = 530
	tiffTagT6Options        = 293
	tiffTagResolutionUnit   = 296
	tiffTagPredictor        = 317
	tiffTagColorMap         = 320
	tiffTagTileWidth        = 322
	tiffTagTileLength       = 323
	tiffTagTileOffsets      = 324
	tiffTagTileByteCounts   = 325
	tiffTagExtraSamples     = 338
	tiffTagJPEGTables       = 347
)

// TIFF compression schemes.
const (
	tiffCompNone       = 1
	tiffCompCCITT1D    = 2
	tiffCompCCITTG3    = 3
	tiffCompCCITTG4    = 4
	tiffCompLZW        = 5
	tiffCompJPEG       = 7
	tiffCompDeflate    = 8
	tiffCompDeflateOld = 32946
	tiffCompPackBits   = 32773
)

// TIFF photometric interpretations.
const (
	tiffPhotoWhiteIsZero = 0
	tiffPhotoBlackIsZero = 1
	tiffPhotoRGB         = 2
	tiffPhotoPalette     = 3
	tiffPhotoCMYK        = 5
	tiffPhotoYCbCr       = 6
)

type tiffIFDEntry struct {
	tag   uint16
	typ   uint16
	count uint64
	raw   []byte
}

func tiffTypeSize(typ uint16) int {
	switch typ {
	case 1, 2, 6, 7: // BYTE, ASCII, SBYTE, UNDEFINED
		return 1
	case 3, 8: // SHORT, SSHORT
		return 2
	case 4, 9, 11, 13: // LONG, SLONG, FLOAT, IFD
		return 4
	case 5, 10, 12, 16, 17, 18: // RATIONAL, SRATIONAL, DOUBLE, LONG8, SLONG8, IFD8
		return 8
	default:
		return 0
	}
}

func parseTIFFIFD(data []byte, bo binary.ByteOrder, off uint64) (map[uint16]tiffIFDEntry, uint64, error) {
	if off > uint64(len(data)) || uint64(len(data))-off < 2 {
		return nil, 0, errors.New("tiff: IFD offset out of bounds")
	}
	numEntries := uint64(bo.Uint16(data[off : off+2]))
	avail := uint64(len(data)) - off - 2
	if avail < 4 || numEntries > (avail-4)/12 {
		return nil, 0, errors.New("tiff: truncated IFD table")
	}
	endEntries := off + 2 + numEntries*12
	entries := make(map[uint16]tiffIFDEntry, int(numEntries))
	for i := uint64(0); i < numEntries; i++ {
		eo := off + 2 + i*12
		tag := bo.Uint16(data[eo : eo+2])
		typ := bo.Uint16(data[eo+2 : eo+4])
		cnt := uint64(bo.Uint32(data[eo+4 : eo+8]))
		elemSz := tiffTypeSize(typ)
		if elemSz == 0 {
			continue
		}
		if cnt > uint64(len(data))/uint64(elemSz) {
			return nil, 0, fmt.Errorf("tiff: tag %d count out of bounds", tag)
		}
		totalBytes := uint64(elemSz) * cnt
		var raw []byte
		if totalBytes <= 4 {
			raw = data[eo+8 : eo+8+totalBytes]
		} else {
			valOff := uint64(bo.Uint32(data[eo+8 : eo+12]))
			if valOff > uint64(len(data)) || totalBytes > uint64(len(data))-valOff {
				return nil, 0, fmt.Errorf("tiff: tag %d value out of bounds", tag)
			}
			raw = data[valOff : valOff+totalBytes]
		}
		entries[tag] = tiffIFDEntry{tag: tag, typ: typ, count: cnt, raw: raw}
	}
	nextIFD := uint64(bo.Uint32(data[endEntries : endEntries+4]))
	return entries, nextIFD, nil
}

func parseBigTIFFIFD(data []byte, bo binary.ByteOrder, off uint64) (map[uint16]tiffIFDEntry, uint64, error) {
	if off > uint64(len(data)) || uint64(len(data))-off < 8 {
		return nil, 0, errors.New("tiff: BigTIFF IFD offset out of bounds")
	}
	numEntries := bo.Uint64(data[off : off+8])
	avail := uint64(len(data)) - off - 8
	if avail < 8 || numEntries > (avail-8)/20 {
		return nil, 0, errors.New("tiff: truncated BigTIFF IFD table")
	}
	endEntries := off + 8 + numEntries*20
	entries := make(map[uint16]tiffIFDEntry, int(numEntries))
	for i := uint64(0); i < numEntries; i++ {
		eo := off + 8 + i*20
		tag := bo.Uint16(data[eo : eo+2])
		typ := bo.Uint16(data[eo+2 : eo+4])
		cnt := bo.Uint64(data[eo+4 : eo+12])
		elemSz := tiffTypeSize(typ)
		if elemSz == 0 {
			continue
		}
		if cnt > uint64(len(data))/uint64(elemSz) {
			return nil, 0, fmt.Errorf("tiff: BigTIFF tag %d count out of bounds", tag)
		}
		totalBytes := uint64(elemSz) * cnt
		var raw []byte
		if totalBytes <= 8 {
			raw = data[eo+12 : eo+12+totalBytes]
		} else {
			valOff := bo.Uint64(data[eo+12 : eo+20])
			if valOff > uint64(len(data)) || totalBytes > uint64(len(data))-valOff {
				return nil, 0, fmt.Errorf("tiff: BigTIFF tag %d value out of bounds", tag)
			}
			raw = data[valOff : valOff+totalBytes]
		}
		entries[tag] = tiffIFDEntry{tag: tag, typ: typ, count: cnt, raw: raw}
	}
	nextIFD := bo.Uint64(data[endEntries : endEntries+8])
	return entries, nextIFD, nil
}

func tiffGetUint64s(entries map[uint16]tiffIFDEntry, bo binary.ByteOrder, tag uint16) ([]uint64, bool) {
	e, ok := entries[tag]
	if !ok || e.count == 0 {
		return nil, false
	}
	elemSz := tiffTypeSize(e.typ)
	if elemSz <= 0 {
		return nil, false
	}
	n := len(e.raw) / elemSz
	if uint64(n) > e.count {
		n = int(e.count)
	}
	if n <= 0 {
		return nil, false
	}
	out := make([]uint64, 0, n)
	switch e.typ {
	case 1, 7: // BYTE, UNDEFINED
		for i := 0; i < n; i++ {
			out = append(out, uint64(e.raw[i]))
		}
	case 3: // SHORT
		for i := 0; i < n; i++ {
			out = append(out, uint64(bo.Uint16(e.raw[i*2:i*2+2])))
		}
	case 4, 13: // LONG, IFD
		for i := 0; i < n; i++ {
			out = append(out, uint64(bo.Uint32(e.raw[i*4:i*4+4])))
		}
	case 16, 18: // LONG8, IFD8 (BigTIFF)
		for i := 0; i < n; i++ {
			out = append(out, bo.Uint64(e.raw[i*8:i*8+8]))
		}
	default:
		return nil, false
	}
	return out, len(out) > 0
}

func tiffGetUints(entries map[uint16]tiffIFDEntry, bo binary.ByteOrder, tag uint16) ([]uint32, bool) {
	vals64, ok := tiffGetUint64s(entries, bo, tag)
	if !ok || len(vals64) == 0 {
		return nil, false
	}
	out := make([]uint32, len(vals64))
	for i, v := range vals64 {
		out[i] = uint32(v)
	}
	return out, true
}

func tiffGetUint(entries map[uint16]tiffIFDEntry, bo binary.ByteOrder, tag uint16, def uint32) uint32 {
	vals, ok := tiffGetUints(entries, bo, tag)
	if !ok || len(vals) == 0 {
		return def
	}
	return vals[0]
}

func tiffGetRational(entries map[uint16]tiffIFDEntry, bo binary.ByteOrder, tag uint16) (float64, bool) {
	e, ok := entries[tag]
	if !ok || e.count == 0 {
		return 0, false
	}
	switch e.typ {
	case 5: // RATIONAL (2x uint32)
		if len(e.raw) < 8 {
			return 0, false
		}
		num := bo.Uint32(e.raw[0:4])
		den := bo.Uint32(e.raw[4:8])
		if den == 0 {
			return 0, false
		}
		return float64(num) / float64(den), true
	case 10: // SRATIONAL
		if len(e.raw) < 8 {
			return 0, false
		}
		num := int32(bo.Uint32(e.raw[0:4]))
		den := int32(bo.Uint32(e.raw[4:8]))
		if den == 0 {
			return 0, false
		}
		return float64(num) / float64(den), true
	case 3: // SHORT
		if len(e.raw) < 2 {
			return 0, false
		}
		return float64(bo.Uint16(e.raw[0:2])), true
	case 4: // LONG
		if len(e.raw) < 4 {
			return 0, false
		}
		return float64(bo.Uint32(e.raw[0:4])), true
	}
	return 0, false
}

func tiffExtractDPI(entries map[uint16]tiffIFDEntry, bo binary.ByteOrder) float64 {
	unit := tiffGetUint(entries, bo, tiffTagResolutionUnit, 2) // default = 2 (inch)
	if unit == 1 {
		return 0 // explicit "no absolute unit"
	}
	scale := 1.0
	if unit == 3 {
		scale = 2.54 // centimeters -> inches
	}
	xRes, hasX := tiffGetRational(entries, bo, tiffTagXResolution)
	yRes, hasY := tiffGetRational(entries, bo, tiffTagYResolution)
	if !hasX && !hasY {
		return 0
	}
	if hasX && xRes > 0 && hasY && yRes > 0 {
		return ((xRes + yRes) * 0.5) * scale
	}
	if hasX && xRes > 0 {
		return xRes * scale
	}
	if hasY && yRes > 0 {
		return yRes * scale
	}
	return 0
}

// decodeTIFFPages decodes single-page and multi-page classic TIFF and BigTIFF
// documents in pure Go (little-endian II and big-endian MM, classic 42 and
// BigTIFF 43 with 8-byte offsets, IFD chains, strips and tiles, Photometric
// WhiteIsZero/BlackIsZero/RGB/Palette/CMYK/YCbCr, BitsPerSample 1/4/8/16,
// SamplesPerPixel 1/2/3/4, Horizontal Differencing Predictor=2, and Compression
// Uncompressed/CCITT 1D/CCITT G3/CCITT G4/LZW/JPEG/Deflate/PackBits), returning
// each page as a 0-origin *image.NRGBA along with its extracted DPI (0 if absent).
func decodeTIFFPages(data []byte) ([]*image.NRGBA, []float64, error) {
	return decodeTIFFPagesBounded(data, scanPageBound{})
}

// scanPageBound, when maxSide > 0, has each decoded page cut down to at most
// maxSide pixels a side as soon as it is decoded, its DPI lowered to match
// (a page without one gets defDPI first, so its physical size is kept).
// The converter does this to every page anyway; doing it per page while
// decoding holds one full-size page at a time instead of all of them: a
// 65 KB two-page TIFF decoded to 5 GB before.
type scanPageBound struct {
	maxSide int
	defDPI  float64
}

func (pb scanPageBound) apply(img *image.NRGBA, dpi float64) (*image.NRGBA, float64) {
	if pb.maxSide <= 0 || img == nil {
		return img, dpi
	}
	capped, scale := capScanDimensions(img, pb.maxSide)
	if scale >= 1 {
		return img, dpi
	}
	if !(dpi >= 36 && dpi <= 2400) {
		dpi = pb.defDPI
	}
	return capped, dpi * scale
}

func decodeTIFFPagesBounded(data []byte, pb scanPageBound) ([]*image.NRGBA, []float64, error) {
	if len(data) < 8 {
		return nil, nil, errors.New("tiff: input too short")
	}
	var (
		bo     binary.ByteOrder
		bigTIF bool
		ifdOff uint64
	)
	switch {
	case data[0] == 'I' && data[1] == 'I' && data[2] == 0x2A && data[3] == 0x00:
		bo = binary.LittleEndian
		ifdOff = uint64(bo.Uint32(data[4:8]))
	case data[0] == 'M' && data[1] == 'M' && data[2] == 0x00 && data[3] == 0x2A:
		bo = binary.BigEndian
		ifdOff = uint64(bo.Uint32(data[4:8]))
	case data[0] == 'I' && data[1] == 'I' && data[2] == 0x2B && data[3] == 0x00:
		bo = binary.LittleEndian
		bigTIF = true
	case data[0] == 'M' && data[1] == 'M' && data[2] == 0x00 && data[3] == 0x2B:
		bo = binary.BigEndian
		bigTIF = true
	default:
		return nil, nil, errors.New("tiff: invalid header magic")
	}

	if bigTIF {
		if len(data) < 16 {
			return nil, nil, errors.New("tiff: BigTIFF header too short")
		}
		offSize := bo.Uint16(data[4:6])
		reserved := bo.Uint16(data[6:8])
		if offSize != 8 || reserved != 0 {
			return nil, nil, fmt.Errorf("tiff: unsupported BigTIFF header (offsetSize=%d reserved=%d)", offSize, reserved)
		}
		ifdOff = bo.Uint64(data[8:16])
	}

	if ifdOff == 0 {
		return nil, nil, errors.New("tiff: empty IFD chain")
	}

	visited := make(map[uint64]bool)
	var pages []*image.NRGBA
	var dpis []float64
	var totalPix uint64

	for ifdOff != 0 {
		if visited[ifdOff] {
			return nil, nil, errors.New("tiff: cyclic IFD chain")
		}
		if len(pages) >= tiffMaxPages {
			return nil, nil, errors.New("tiff: page count exceeds safety limit")
		}
		visited[ifdOff] = true

		var (
			entries map[uint16]tiffIFDEntry
			nextIFD uint64
			err     error
		)
		if bigTIF {
			entries, nextIFD, err = parseBigTIFFIFD(data, bo, ifdOff)
		} else {
			entries, nextIFD, err = parseTIFFIFD(data, bo, ifdOff)
		}
		if err != nil {
			return nil, nil, err
		}
		var remPix uint64
		if totalPix < tiffMaxTotalPix {
			remPix = tiffMaxTotalPix - totalPix
		}
		pageCap := uint64(tiffMaxPix)
		if remPix < pageCap {
			pageCap = remPix
		}
		img, dpi, err := decodeTIFFIFDWithCap(data, bo, entries, pageCap)
		if err != nil {
			return nil, nil, fmt.Errorf("tiff page %d: %w", len(pages)+1, err)
		}
		img, dpi = pb.apply(img, dpi)
		totalPix += uint64(img.Bounds().Dx()) * uint64(img.Bounds().Dy())
		pages = append(pages, img)
		dpis = append(dpis, dpi)
		ifdOff = nextIFD
	}
	if len(pages) == 0 {
		return nil, nil, errors.New("tiff: no pages decoded")
	}
	return pages, dpis, nil
}

func decodeTIFFIFD(data []byte, bo binary.ByteOrder, entries map[uint16]tiffIFDEntry) (*image.NRGBA, float64, error) {
	return decodeTIFFIFDWithCap(data, bo, entries, tiffMaxPix)
}

func decodeTIFFIFDWithCap(data []byte, bo binary.ByteOrder, entries map[uint16]tiffIFDEntry, pageCap uint64) (*image.NRGBA, float64, error) {
	rawImgW := tiffGetUint(entries, bo, tiffTagImageWidth, 0)
	rawImgH := tiffGetUint(entries, bo, tiffTagImageLength, 0)
	if rawImgW == 0 || rawImgH == 0 || rawImgW > tiffMaxDim || rawImgH > tiffMaxDim || uint64(rawImgW)*uint64(rawImgH) > pageCap {
		return nil, 0, fmt.Errorf("invalid image dimensions %dx%d", rawImgW, rawImgH)
	}
	imgW, imgH := int(rawImgW), int(rawImgH)

	comp := tiffGetUint(entries, bo, tiffTagCompression, tiffCompNone)
	defPhoto := uint32(tiffPhotoBlackIsZero)
	if comp == tiffCompCCITT1D || comp == tiffCompCCITTG3 || comp == tiffCompCCITTG4 {
		defPhoto = tiffPhotoWhiteIsZero
	}
	photo := tiffGetUint(entries, bo, tiffTagPhotometric, defPhoto)

	bpsVals, hasBPS := tiffGetUints(entries, bo, tiffTagBitsPerSample)
	spp := int(tiffGetUint(entries, bo, tiffTagSamplesPerPixel, 0))
	if spp == 0 {
		if hasBPS && len(bpsVals) > 0 {
			spp = len(bpsVals)
		} else if photo == tiffPhotoRGB || photo == tiffPhotoYCbCr {
			spp = 3
		} else if photo == tiffPhotoCMYK {
			spp = 4
		} else {
			spp = 1
		}
	}
	if spp < 1 || spp > 4 {
		return nil, 0, fmt.Errorf("unsupported SamplesPerPixel %d", spp)
	}

	bps := 1
	if comp == tiffCompJPEG {
		bps = 8
	}
	if hasBPS && len(bpsVals) > 0 {
		bps = int(bpsVals[0])
		for _, v := range bpsVals[1:] {
			if int(v) != bps {
				return nil, 0, fmt.Errorf("unsupported mixed BitsPerSample %v", bpsVals)
			}
		}
	}
	if bps != 1 && bps != 4 && bps != 8 && bps != 16 {
		return nil, 0, fmt.Errorf("unsupported BitsPerSample %d", bps)
	}

	fillOrder := tiffGetUint(entries, bo, tiffTagFillOrder, 1)
	planar := tiffGetUint(entries, bo, tiffTagPlanarConfig, 1)
	predictor := tiffGetUint(entries, bo, tiffTagPredictor, 1)
	t4Opts := tiffGetUint(entries, bo, tiffTagT4Options, 0)
	orientation := tiffGetUint(entries, bo, tiffTagOrientation, 1)
	extraSamples, _ := tiffGetUints(entries, bo, tiffTagExtraSamples)
	// Subsampled YCbCr stores its chroma at a fraction of the luma
	// resolution, in blocks this decoder does not unpack; read as full
	// resolution, the picture came out as noise with no error. JPEG
	// compression carries its own sampling and is decoded as JPEG.
	if photo == tiffPhotoYCbCr && comp != tiffCompJPEG {
		if sub, ok := tiffGetUints(entries, bo, tiffTagYCbCrSubSampling); ok && len(sub) >= 2 && (sub[0] != 1 || sub[1] != 1) {
			return nil, 0, fmt.Errorf("unsupported YCbCr chroma subsampling %dx%d", sub[0], sub[1])
		}
	}

	var jpegTables []byte
	if comp == tiffCompJPEG {
		if e, ok := entries[tiffTagJPEGTables]; ok {
			jpegTables = e.raw
		}
	}

	var colorMap []uint16
	if photo == tiffPhotoPalette {
		e, ok := entries[tiffTagColorMap]
		if !ok || e.typ != 3 {
			return nil, 0, errors.New("palette image missing ColorMap")
		}
		n := len(e.raw) / 2
		colorMap = make([]uint16, n)
		for i := 0; i < n; i++ {
			colorMap[i] = bo.Uint16(e.raw[i*2 : i*2+2])
		}
	}

	dpi := tiffExtractDPI(entries, bo)

	// Validate compression and predictor before allocating pixel buffers.
	switch comp {
	case tiffCompNone, tiffCompLZW, tiffCompJPEG, tiffCompDeflate, tiffCompDeflateOld, tiffCompPackBits:
	case tiffCompCCITT1D, tiffCompCCITTG3, tiffCompCCITTG4:
		if bps != 1 || spp != 1 {
			return nil, 0, fmt.Errorf("CCITT compression %d requires 1-bit 1-sample image, got bps=%d spp=%d", comp, bps, spp)
		}
	default:
		return nil, 0, fmt.Errorf("unsupported compression %d", comp)
	}
	if comp != tiffCompJPEG {
		if predictor != 1 && predictor != 2 {
			return nil, 0, fmt.Errorf("unsupported Predictor %d", predictor)
		}
		if predictor == 2 && bps != 8 && bps != 16 {
			return nil, 0, fmt.Errorf("TIFF horizontal predictor unsupported for %d bps", bps)
		}
	}

	// Determine tile-based vs strip-based layout (using uint64 for BigTIFF)
	// and validate tags, dimensions, and chunk bounds before allocating dst.
	rawTileW := tiffGetUint(entries, bo, tiffTagTileWidth, 0)
	rawTileH := tiffGetUint(entries, bo, tiffTagTileLength, 0)
	tileOffsets, hasTileOff := tiffGetUint64s(entries, bo, tiffTagTileOffsets)
	tileCounts, _ := tiffGetUint64s(entries, bo, tiffTagTileByteCounts)

	isTiled := hasTileOff && (rawTileW > 0 || rawTileH > 0)
	var (
		tileW, tileH                 int
		tilesAcross, tilesDown       int
		tilesPerPlane                int
		stripOffsets, stripCounts    []uint64
		rowsPerStrip, stripsPerPlane int
	)
	var totalRawBytes uint64
	if isTiled {
		if rawTileW == 0 || rawTileH == 0 || rawTileW > tiffMaxDim || rawTileH > tiffMaxDim ||
			uint64(rawTileW)*uint64(rawTileH) > tiffMaxPix {
			return nil, 0, fmt.Errorf("invalid tile dimensions %dx%d", rawTileW, rawTileH)
		}
		tileW, tileH = int(rawTileW), int(rawTileH)
		tilesAcross = (imgW + tileW - 1) / tileW
		tilesDown = (imgH + tileH - 1) / tileH
		tilesPerPlane64 := int64(tilesAcross) * int64(tilesDown)
		needTiles := tilesPerPlane64
		if planar == 2 && spp > 1 {
			needTiles = tilesPerPlane64 * int64(spp)
		}
		if int64(len(tileOffsets)) < needTiles {
			if planar == 2 && spp > 1 {
				return nil, 0, errors.New("insufficient planar tile offsets")
			}
			return nil, 0, errors.New("insufficient tile offsets")
		}
		tilesPerPlane = int(tilesPerPlane64)
		for i := 0; i < int(needTiles); i++ {
			chunk, err := sliceTIFFChunk(data, tileOffsets, tileCounts, i)
			if err != nil {
				return nil, 0, err
			}
			totalRawBytes += uint64(len(chunk))
		}
	} else {
		var hasStripOff bool
		stripOffsets, hasStripOff = tiffGetUint64s(entries, bo, tiffTagStripOffsets)
		if !hasStripOff || len(stripOffsets) == 0 {
			return nil, 0, errors.New("missing StripOffsets and TileOffsets")
		}
		stripCounts, _ = tiffGetUint64s(entries, bo, tiffTagStripByteCounts)
		rawRPS := tiffGetUint(entries, bo, tiffTagRowsPerStrip, uint32(imgH))
		if rawRPS == 0 || rawRPS > uint32(imgH) {
			rowsPerStrip = imgH
		} else {
			rowsPerStrip = int(rawRPS)
		}
		stripsPerPlane = (imgH + rowsPerStrip - 1) / rowsPerStrip
		needStrips := int64(stripsPerPlane)
		if planar == 2 && spp > 1 {
			needStrips = int64(stripsPerPlane) * int64(spp)
		}
		if int64(len(stripOffsets)) < needStrips {
			if planar == 2 && spp > 1 {
				return nil, 0, errors.New("insufficient planar strip offsets")
			}
			return nil, 0, errors.New("insufficient strip offsets")
		}
		for i := 0; i < int(needStrips); i++ {
			chunk, err := sliceTIFFChunk(data, stripOffsets, stripCounts, i)
			if err != nil {
				return nil, 0, err
			}
			totalRawBytes += uint64(len(chunk))
		}
	}
	if comp == tiffCompNone && uint64(imgW)*uint64(imgH) > 1<<20 {
		minExpected := ((uint64(imgW)*uint64(bps)*uint64(spp) + 7) / 8) * uint64(imgH)
		if totalRawBytes == 0 || totalRawBytes < minExpected/4 {
			return nil, 0, errors.New("truncated uncompressed TIFF image data")
		}
	}

	elemBytes := 1
	if bps > 8 {
		elemBytes = 2
	}

	dst := image.NewNRGBA(image.Rect(0, 0, imgW, imgH))
	// Initialize alpha to opaque so planar writes only need to fill channels.
	for i := 3; i < len(dst.Pix); i += 4 {
		dst.Pix[i] = 255
	}

	decChunk := func(raw []byte, cw, ch, chunkSPP int) ([]byte, error) {
		buf, err := decompressTIFFBlock(raw, comp, cw, ch, bps, chunkSPP, fillOrder, t4Opts)
		if err != nil {
			return nil, err
		}
		if predictor == 2 {
			if err := applyTIFFHorizontalPredictor(buf, cw, ch, bps, chunkSPP, bo); err != nil {
				return nil, err
			}
		} else if predictor != 1 {
			return nil, fmt.Errorf("unsupported Predictor %d", predictor)
		}
		return buf, nil
	}

	if isTiled {
		if planar == 2 && spp > 1 {
			// Decode all planes into per-plane buffers then combine.
			planes := make([][]byte, spp)
			rowBytes1 := (tileW*bps + 7) / 8
			for p := 0; p < spp; p++ {
				planes[p] = make([]byte, imgW*imgH*elemBytes)
				for ty := 0; ty < tilesDown; ty++ {
					for tx := 0; tx < tilesAcross; tx++ {
						ti := p*tilesPerPlane + ty*tilesAcross + tx
						raw, err := sliceTIFFChunk(data, tileOffsets, tileCounts, ti)
						if err != nil {
							return nil, 0, err
						}
						if comp == tiffCompJPEG {
							jimg, err := decodeTIFFJPEGChunk(jpegTables, raw, tileW, tileH)
							if err != nil {
								return nil, 0, err
							}
							copyJPEGPlaneTile(planes[p], imgW, imgH, tx*tileW, ty*tileH, tileW, tileH, jimg, elemBytes)
							continue
						}
						buf, err := decChunk(raw, tileW, tileH, 1)
						if err != nil {
							return nil, 0, err
						}
						copyPlaneTile(planes[p], imgW, imgH, tx*tileW, ty*tileH, buf, tileW, tileH, bps, rowBytes1, elemBytes, bo)
					}
				}
			}
			combinePlanesToNRGBA(dst, planes, imgW, imgH, bps, spp, elemBytes, photo, colorMap, extraSamples)
		} else {
			for ty := 0; ty < tilesDown; ty++ {
				for tx := 0; tx < tilesAcross; tx++ {
					ti := ty*tilesAcross + tx
					raw, err := sliceTIFFChunk(data, tileOffsets, tileCounts, ti)
					if err != nil {
						return nil, 0, err
					}
					if comp == tiffCompJPEG {
						jimg, err := decodeTIFFJPEGChunk(jpegTables, raw, tileW, tileH)
						if err != nil {
							return nil, 0, err
						}
						blitTIFFJPEGToNRGBA(dst, tx*tileW, ty*tileH, tileW, tileH, jimg, photo)
						continue
					}
					buf, err := decChunk(raw, tileW, tileH, spp)
					if err != nil {
						return nil, 0, err
					}
					unpackTIFFRectToNRGBA(dst, tx*tileW, ty*tileH, tileW, tileH, buf, bps, spp, photo, colorMap, extraSamples, bo)
				}
			}
		}
	} else {
		if planar == 2 && spp > 1 {
			planes := make([][]byte, spp)
			rowBytes1 := (imgW*bps + 7) / 8
			for p := 0; p < spp; p++ {
				planes[p] = make([]byte, imgW*imgH*elemBytes)
				for si := 0; si < stripsPerPlane; si++ {
					y0 := si * rowsPerStrip
					sh := min(rowsPerStrip, imgH-y0)
					idx := p*stripsPerPlane + si
					raw, err := sliceTIFFChunk(data, stripOffsets, stripCounts, idx)
					if err != nil {
						return nil, 0, err
					}
					if comp == tiffCompJPEG {
						jimg, err := decodeTIFFJPEGChunk(jpegTables, raw, imgW, rowsPerStrip)
						if err != nil {
							return nil, 0, err
						}
						copyJPEGPlaneTile(planes[p], imgW, imgH, 0, y0, imgW, sh, jimg, elemBytes)
						continue
					}
					buf, err := decChunk(raw, imgW, sh, 1)
					if err != nil {
						return nil, 0, err
					}
					copyPlaneTile(planes[p], imgW, imgH, 0, y0, buf, imgW, sh, bps, rowBytes1, elemBytes, bo)
				}
			}
			combinePlanesToNRGBA(dst, planes, imgW, imgH, bps, spp, elemBytes, photo, colorMap, extraSamples)
		} else {
			for si := 0; si < stripsPerPlane; si++ {
				y0 := si * rowsPerStrip
				sh := min(rowsPerStrip, imgH-y0)
				raw, err := sliceTIFFChunk(data, stripOffsets, stripCounts, si)
				if err != nil {
					return nil, 0, err
				}
				if comp == tiffCompJPEG {
					jimg, err := decodeTIFFJPEGChunk(jpegTables, raw, imgW, rowsPerStrip)
					if err != nil {
						return nil, 0, err
					}
					blitTIFFJPEGToNRGBA(dst, 0, y0, imgW, sh, jimg, photo)
					continue
				}
				buf, err := decChunk(raw, imgW, sh, spp)
				if err != nil {
					return nil, 0, err
				}
				unpackTIFFRectToNRGBA(dst, 0, y0, imgW, sh, buf, bps, spp, photo, colorMap, extraSamples, bo)
			}
		}
	}

	dst = applyTIFFOrientation(dst, orientation)
	return dst, dpi, nil
}

func sliceTIFFChunk(data []byte, offsets, counts []uint64, idx int) ([]byte, error) {
	if idx < 0 || idx >= len(offsets) {
		return nil, errors.New("chunk index out of range")
	}
	off := offsets[idx]
	if off > uint64(len(data)) {
		return nil, errors.New("chunk offset out of bounds")
	}
	var cnt uint64
	if idx < len(counts) {
		cnt = counts[idx]
	} else if len(offsets) == 1 {
		cnt = uint64(len(data)) - off
	} else {
		return nil, errors.New("missing chunk byte count")
	}
	if cnt > uint64(len(data))-off {
		return nil, errors.New("chunk extends beyond EOF")
	}
	return data[off : off+cnt], nil
}

// combineTIFFJPEGStream merges an optional TIFF JPEGTables (tag 347) abbreviated
// table-specification stream with a strip or tile JPEG payload per TIFF Tech
// Note #2, producing a single valid JPEG datastream for jpeg.Decode.
func combineTIFFJPEGStream(tables, payload []byte) []byte {
	if len(tables) == 0 {
		return payload
	}
	// Strip leading SOI from JPEGTables if present.
	tStart := 0
	if len(tables) >= 2 && tables[0] == 0xFF && tables[1] == 0xD8 {
		tStart = 2
	}
	// Walk markers in JPEGTables to stop right before its trailing EOI (FF D9).
	tEnd := len(tables)
	pos := tStart
	for pos+1 < len(tables) {
		if tables[pos] != 0xFF {
			break
		}
		markerStart := pos
		for pos < len(tables) && tables[pos] == 0xFF {
			pos++
		}
		if pos >= len(tables) {
			break
		}
		marker := tables[pos]
		pos++
		if marker == 0xD9 { // EOI
			tEnd = markerStart
			break
		}
		if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if pos+2 > len(tables) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(tables[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(tables) {
			break
		}
		pos += segLen
	}
	if tEnd == len(tables) && tEnd-tStart >= 2 && tables[tEnd-2] == 0xFF && tables[tEnd-1] == 0xD9 {
		tEnd -= 2
	}

	// Strip leading SOI from payload if present.
	pStart := 0
	if len(payload) >= 2 && payload[0] == 0xFF && payload[1] == 0xD8 {
		pStart = 2
	}

	out := make([]byte, 0, 2+(tEnd-tStart)+(len(payload)-pStart))
	out = append(out, 0xFF, 0xD8)
	out = append(out, tables[tStart:tEnd]...)
	out = append(out, payload[pStart:]...)
	return out
}

func decodeBoundedJPEG(data []byte) (image.Image, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > tiffMaxDim || cfg.Height > tiffMaxDim ||
		uint64(cfg.Width)*uint64(cfg.Height) > tiffMaxPix {
		return nil, fmt.Errorf("JPEG dimensions %dx%d exceed safety limit", cfg.Width, cfg.Height)
	}
	return jpeg.Decode(bytes.NewReader(data))
}

// decodeTIFFJPEGChunk decodes one JPEG strip or tile whose JPEG frame may be
// at most maxW x maxH pixels (the strip/tile size, plus MCU padding slack), so
// a tiny chunk cannot declare a huge frame that is decoded once per chunk.
func decodeTIFFJPEGChunk(jpegTables, raw []byte, maxW, maxH int) (image.Image, error) {
	decode := func(data []byte) (image.Image, error) {
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		if cfg.Width > (maxW+15)&^15 || cfg.Height > (maxH+15)&^15 {
			return nil, fmt.Errorf("JPEG frame %dx%d exceeds %dx%d strip/tile", cfg.Width, cfg.Height, maxW, maxH)
		}
		return decodeBoundedJPEG(data)
	}
	stream := combineTIFFJPEGStream(jpegTables, raw)
	img, err := decode(stream)
	if err != nil && len(jpegTables) > 0 {
		// Fallback in case the strip/tile is already a self-contained JPEG.
		if img2, err2 := decode(raw); err2 == nil {
			return img2, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("JPEG-in-TIFF decode: %w", err)
	}
	return img, nil
}

func blitTIFFJPEGToNRGBA(dst *image.NRGBA, x0, y0, cw, ch int, src image.Image, photo uint32) {
	if src == nil {
		return
	}
	_, isGray := src.(*image.Gray)
	srcN := toNRGBA(src)
	sb := srcN.Bounds()
	imgW, imgH := dst.Bounds().Dx(), dst.Bounds().Dy()
	copyW := min(cw, min(sb.Dx(), imgW-x0))
	copyH := min(ch, min(sb.Dy(), imgH-y0))
	if copyW <= 0 || copyH <= 0 {
		return
	}
	invertGray := isGray && photo == tiffPhotoWhiteIsZero
	for ly := 0; ly < copyH; ly++ {
		sRow := ly * srcN.Stride
		dRow := (y0+ly)*dst.Stride + x0*4
		if !invertGray {
			copy(dst.Pix[dRow:dRow+copyW*4], srcN.Pix[sRow:sRow+copyW*4])
			continue
		}
		for lx := 0; lx < copyW; lx++ {
			so := sRow + lx*4
			do := dRow + lx*4
			v := 255 - srcN.Pix[so]
			dst.Pix[do] = v
			dst.Pix[do+1] = v
			dst.Pix[do+2] = v
			dst.Pix[do+3] = 255
		}
	}
}

func copyJPEGPlaneTile(plane []byte, imgW, imgH, x0, y0, cw, ch int, src image.Image, elemBytes int) {
	if src == nil {
		return
	}
	srcN := toNRGBA(src)
	sb := srcN.Bounds()
	copyW := min(cw, min(sb.Dx(), imgW-x0))
	copyH := min(ch, min(sb.Dy(), imgH-y0))
	for ly := 0; ly < copyH; ly++ {
		dy := y0 + ly
		sRow := ly * srcN.Stride
		for lx := 0; lx < copyW; lx++ {
			dx := x0 + lx
			v := srcN.Pix[sRow+lx*4]
			if elemBytes == 1 {
				plane[dy*imgW+dx] = v
			} else {
				po := (dy*imgW + dx) * 2
				binary.LittleEndian.PutUint16(plane[po:po+2], uint16(v))
			}
		}
	}
}

func decompressTIFFBlock(raw []byte, comp uint32, w, h, bps, spp int, fillOrder, t4Opts uint32) ([]byte, error) {
	if w <= 0 || h <= 0 || w > tiffMaxDim || h > tiffMaxDim || uint64(w)*uint64(h) > tiffMaxPix {
		return nil, fmt.Errorf("invalid block dimensions %dx%d", w, h)
	}
	rowBytesU := (uint64(w)*uint64(bps)*uint64(spp) + 7) / 8
	expectedU := rowBytesU * uint64(h)
	const maxTIFFBlockBytes uint64 = 1 << 28
	if expectedU == 0 || expectedU > maxTIFFBlockBytes {
		return nil, fmt.Errorf("block size %d exceeds safety limit", expectedU)
	}
	expected := int(expectedU)

	// Like libtiff, bit-reverse the raw strip/tile bytes for FillOrder=2 before
	// handing them to every codec except CCITT (which handles bit order itself).
	if fillOrder == 2 && comp != tiffCompCCITT1D && comp != tiffCompCCITTG3 && comp != tiffCompCCITTG4 {
		n := len(raw)
		if comp == tiffCompNone && n > expected {
			n = expected
		}
		rev := make([]byte, n)
		for i := range rev {
			rev[i] = bits.Reverse8(raw[i])
		}
		raw = rev
	}

	switch comp {
	case tiffCompNone:
		// Only the first expected bytes can ever be used; never copy more (strip
		// and tile byte ranges may alias a large part of the file).
		out := make([]byte, min(len(raw), expected))
		copy(out, raw)
		return out, nil

	case tiffCompCCITT1D:
		if bps != 1 || spp != 1 {
			return nil, fmt.Errorf("CCITT 1D requires 1-bit 1-sample image, got bps=%d spp=%d", bps, spp)
		}
		return decodeTIFFCCITT1D(raw, w, h, fillOrder == 2)

	case tiffCompCCITTG3:
		if bps != 1 || spp != 1 {
			return nil, fmt.Errorf("CCITT G3 requires 1-bit 1-sample image, got bps=%d spp=%d", bps, spp)
		}
		order := ccitt.MSB
		if fillOrder == 2 {
			order = ccitt.LSB
		}
		align := (t4Opts & 0x4) != 0
		opts := &ccitt.Options{Align: align, Invert: true}
		// T4Options bit 0 marks 2-D coding (rows coded relative to the row
		// above); read as 1-D, every such file was refused.
		sub := ccitt.Group3
		if t4Opts&0x1 != 0 {
			sub = ccitt.Group32D
		}
		out, err := readCCITTStream(raw, order, sub, w, h, expected, opts)
		if err != nil {
			// Some TIFF G3 writers omit the leading EOL before row 0; retry
			// with a byte-aligned EOL prepended (0x00,0x01 MSB or 0x00,0x80 LSB).
			prefixed := make([]byte, len(raw)+2)
			if order == ccitt.MSB {
				prefixed[0], prefixed[1] = 0x00, 0x01
			} else {
				prefixed[0], prefixed[1] = 0x00, 0x80
			}
			copy(prefixed[2:], raw)
			if out2, err2 := readCCITTStream(prefixed, order, sub, w, h, expected, opts); err2 == nil {
				return out2, nil
			}
			return nil, fmt.Errorf("CCITT G3 decode: %w", err)
		}
		return out, nil

	case tiffCompCCITTG4:
		if bps != 1 || spp != 1 {
			return nil, fmt.Errorf("CCITT G4 requires 1-bit 1-sample image, got bps=%d spp=%d", bps, spp)
		}
		order := ccitt.MSB
		if fillOrder == 2 {
			order = ccitt.LSB
		}
		opts := &ccitt.Options{Invert: true}
		out, err := readCCITTStream(raw, order, ccitt.Group4, w, h, expected, opts)
		if err != nil {
			return nil, fmt.Errorf("CCITT G4 decode: %w", err)
		}
		return out, nil

	case tiffCompLZW:
		// TIFF 6.0 uses MSB-first 8-bit LZW with EarlyChange=1 (identical to PDF).
		// Decoding stops once the block's expected size is reached, so a small
		// LZW bomb cannot expand past what the block can hold.
		out, err := lzwDecodeLimit(raw, 1, expected, true)
		if err != nil {
			// Fallback to EarlyChange=0 for legacy TIFF 5.0 writers.
			if out0, err0 := lzwDecodeLimit(raw, 0, expected, true); err0 == nil {
				return out0, nil
			}
			return nil, fmt.Errorf("LZW decode: %w", err)
		}
		return out, nil

	case tiffCompDeflate, tiffCompDeflateOld:
		out, err := tiffInflate(raw, expected)
		if err != nil {
			return nil, fmt.Errorf("Deflate decode: %w", err)
		}
		return out, nil

	case tiffCompPackBits:
		return decodeTIFFPackBits(raw, expected)

	default:
		return nil, fmt.Errorf("unsupported compression %d", comp)
	}
}

// tiffInflate decodes a zlib (or raw deflate) TIFF block, reading at most
// limit decoded bytes (the block's expected size): bytes beyond it are never
// used, and stopping there bounds decompression-bomb work per block.
func tiffInflate(raw []byte, limit int) ([]byte, error) {
	read := func(r io.Reader) ([]byte, error) {
		var buf bytes.Buffer
		n, err := io.Copy(&buf, io.LimitReader(r, int64(limit)))
		if err != nil && n == 0 {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	if zr, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
		out, err := read(zr)
		if err == nil || len(out) > 0 {
			return out, nil
		}
	}
	// Some writers emit raw deflate without the zlib wrapper.
	return read(flate.NewReader(bytes.NewReader(raw)))
}

func readCCITTStream(raw []byte, order ccitt.Order, sf ccitt.SubFormat, w, h, expected int, opts *ccitt.Options) ([]byte, error) {
	if w <= 0 || h <= 0 || w > tiffMaxDim || h > tiffMaxDim || uint64(w)*uint64(h) > tiffMaxPix {
		return nil, fmt.Errorf("ccitt: invalid dimensions %dx%d", w, h)
	}
	expectedU := ((uint64(w) + 7) / 8) * uint64(h)
	if expected <= 0 || uint64(expected) != expectedU || expectedU > maxDecodedStream {
		return nil, fmt.Errorf("ccitt: output size %d exceeds safety limit", expected)
	}
	r := ccitt.NewReader(bytes.NewReader(raw), order, sf, w, h, opts)
	out := make([]byte, expected)
	n, err := io.ReadFull(r, out)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	if n < expected {
		return nil, fmt.Errorf("ccitt: short output %d < %d", n, expected)
	}
	return out, nil
}

// decodeTIFFPackBits implements TIFF 6.0 Section 9 PackBits RLE decoding
// (where header byte -128 / 0x80 is a no-op).
func decodeTIFFPackBits(raw []byte, expected int) ([]byte, error) {
	capHint := expected
	if capHint < 64 {
		capHint = 64
	}
	if capHint > maxDecodedStream {
		capHint = maxDecodedStream
	}
	out := make([]byte, 0, capHint)
	i := 0
	for i < len(raw) && len(out) < expected {
		hdr := int8(raw[i])
		i++
		switch {
		case hdr >= 0:
			n := int(hdr) + 1
			if i+n > len(raw) {
				n = len(raw) - i
			}
			out = append(out, raw[i:i+n]...)
			i += n
		case hdr == -128:
			// No-op per TIFF 6.0 PackBits specification.
		default:
			if i >= len(raw) {
				return out, nil
			}
			n := 1 - int(hdr)
			val := raw[i]
			i++
			for k := 0; k < n && len(out) < expected; k++ {
				out = append(out, val)
			}
		}
		if len(out) > expected+128 {
			return nil, errStreamTooLarge
		}
	}
	return out, nil
}

// applyTIFFHorizontalPredictor reverses TIFF Predictor=2 (horizontal
// differencing) in place for 8-bit and 16-bit samples.
func applyTIFFHorizontalPredictor(buf []byte, w, h, bps, spp int, bo binary.ByteOrder) error {
	switch bps {
	case 8:
		rowBytes := w * spp
		for y := 0; y < h; y++ {
			rowOff := y * rowBytes
			if rowOff+rowBytes > len(buf) {
				break
			}
			for i := spp; i < rowBytes; i++ {
				buf[rowOff+i] += buf[rowOff+i-spp]
			}
		}
		return nil
	case 16:
		rowSamples := w * spp
		rowBytes := rowSamples * 2
		for y := 0; y < h; y++ {
			rowOff := y * rowBytes
			if rowOff+rowBytes > len(buf) {
				break
			}
			for s := spp; s < rowSamples; s++ {
				prev := bo.Uint16(buf[rowOff+(s-spp)*2 : rowOff+(s-spp)*2+2])
				cur := bo.Uint16(buf[rowOff+s*2 : rowOff+s*2+2])
				bo.PutUint16(buf[rowOff+s*2:rowOff+s*2+2], cur+prev)
			}
		}
		return nil
	default:
		return fmt.Errorf("TIFF horizontal predictor unsupported for %d bps", bps)
	}
}

// --- Pure-Go CCITT 1D Modified Huffman RLE Decoder (TIFF Compression=2) ---

// ITU-T T.4 1D Huffman binary decode trees (matching internal/ccitt/table.go).
var tiffCCITTWhiteTree = [...][2]int16{
	0: {0, 0}, 1: {2, 3}, 2: {4, 5}, 3: {6, 7}, 4: {8, 9}, 5: {10, 11},
	6: {12, 13}, 7: {14, 15}, 8: {16, 17}, 9: {18, 19}, 10: {20, 21},
	11: {22, ^2}, 12: {^3, 23}, 13: {24, ^4}, 14: {^5, 25}, 15: {^6, ^7},
	16: {26, 27}, 17: {28, 29}, 18: {30, 31}, 19: {32, ^10}, 20: {^11, 33},
	21: {34, 35}, 22: {36, 37}, 23: {^128, ^8}, 24: {^9, 38}, 25: {39, ^64},
	26: {40, 41}, 27: {42, ^13}, 28: {43, 44}, 29: {45, ^1}, 30: {^12, 46},
	31: {47, 48}, 32: {49, 50}, 33: {51, 52}, 34: {53, 54}, 35: {55, ^192},
	36: {^1664, 56}, 37: {57, 58}, 38: {^16, ^17}, 39: {^14, ^15},
	40: {59, 60}, 41: {61, ^22}, 42: {^23, 62}, 43: {^20, 63}, 44: {64, 65},
	45: {^19, 66}, 46: {67, ^26}, 47: {68, 69}, 48: {70, ^21}, 49: {^28, 71},
	50: {72, 73}, 51: {^27, 74}, 52: {75, ^18}, 53: {^24, 76}, 54: {77, ^25},
	55: {78, 79}, 56: {80, 81}, 57: {82, 83}, 58: {84, ^256}, 59: {0, 85},
	60: {^29, ^30}, 61: {^45, ^46}, 62: {^47, ^48}, 63: {^33, ^34},
	64: {^35, ^36}, 65: {^37, ^38}, 66: {^31, ^32}, 67: {^53, ^54},
	68: {^39, ^40}, 69: {^41, ^42}, 70: {^43, ^44}, 71: {^61, ^62},
	72: {^63, ^0}, 73: {^320, ^384}, 74: {^59, ^60}, 75: {86, 87},
	76: {^49, ^50}, 77: {^51, ^52}, 78: {^55, ^56}, 79: {^57, ^58},
	80: {^448, ^512}, 81: {88, ^640}, 82: {^576, 89}, 83: {90, 91},
	84: {92, 93}, 85: {94, 95}, 86: {^1472, ^1536}, 87: {^1600, ^1728},
	88: {^704, ^768}, 89: {^832, ^896}, 90: {^960, ^1024},
	91: {^1088, ^1152}, 92: {^1216, ^1280}, 93: {^1344, ^1408},
	94: {96, 97}, 95: {98, 99}, 96: {^1792, 100}, 97: {101, 102},
	98: {^1856, ^1920}, 99: {103, 104}, 100: {^1984, ^2048},
	101: {^2112, ^2176}, 102: {^2240, ^2304}, 103: {^2368, ^2432},
	104: {^2496, ^2560},
}

var tiffCCITTBlackTree = [...][2]int16{
	0: {0, 0}, 1: {2, 3}, 2: {4, 5}, 3: {^3, ^2}, 4: {6, 7}, 5: {^1, ^4},
	6: {8, 9}, 7: {^6, ^5}, 8: {10, 11}, 9: {12, ^7}, 10: {13, 14},
	11: {15, 16}, 12: {^9, ^8}, 13: {17, 18}, 14: {19, 20}, 15: {^10, ^11},
	16: {21, ^12}, 17: {0, 22}, 18: {23, 24}, 19: {^13, 25}, 20: {26, ^14},
	21: {27, 28}, 22: {29, 30}, 23: {31, 32}, 24: {33, 34}, 25: {35, 36},
	26: {37, 38}, 27: {^15, 39}, 28: {40, 41}, 29: {42, 43}, 30: {44, 45},
	31: {^18, 46}, 32: {47, 48}, 33: {49, 50}, 34: {51, ^64}, 35: {52, 53},
	36: {54, ^16}, 37: {^17, 55}, 38: {56, 57}, 39: {58, 59}, 40: {60, 61},
	41: {62, ^0}, 42: {^1792, 63}, 43: {64, 65}, 44: {^1856, ^1920},
	45: {66, 67}, 46: {68, 69}, 47: {70, 71}, 48: {72, ^24}, 49: {^25, 73},
	50: {74, 75}, 51: {76, 77}, 52: {^23, 78}, 53: {79, 80}, 54: {81, 82},
	55: {83, 84}, 56: {85, 86}, 57: {87, ^22}, 58: {88, 89}, 59: {90, ^19},
	60: {^20, 91}, 61: {92, 93}, 62: {^21, 94}, 63: {^1984, ^2048},
	64: {^2112, ^2176}, 65: {^2240, ^2304}, 66: {^2368, ^2432},
	67: {^2496, ^2560}, 68: {^52, 95}, 69: {96, ^55}, 70: {^56, 97},
	71: {98, ^59}, 72: {^60, 99}, 73: {100, ^320}, 74: {^384, ^448},
	75: {101, ^53}, 76: {^54, 102}, 77: {103, 104}, 78: {^50, ^51},
	79: {^44, ^45}, 80: {^46, ^47}, 81: {^57, ^58}, 82: {^61, ^256},
	83: {^48, ^49}, 84: {^62, ^63}, 85: {^30, ^31}, 86: {^32, ^33},
	87: {^40, ^41}, 88: {^128, ^192}, 89: {^26, ^27}, 90: {^28, ^29},
	91: {^34, ^35}, 92: {^36, ^37}, 93: {^38, ^39}, 94: {^42, ^43},
	95: {^640, ^704}, 96: {^768, ^832}, 97: {^1280, ^1344},
	98: {^1408, ^1472}, 99: {^1536, ^1600}, 100: {^1664, ^1728},
	101: {^512, ^576}, 102: {^896, ^960}, 103: {^1024, ^1088},
	104: {^1152, ^1216},
}

// decodeTIFFCCITT1D decodes TIFF Compression=2 (Modified Huffman 1D RLE, no
// EOL codes, each scanline padded to a byte boundary) into MSB-first packed
// 1-bit scanlines where white=0 and black=1.
func decodeTIFFCCITT1D(raw []byte, w, h int, lsbFirst bool) ([]byte, error) {
	if w <= 0 || h <= 0 || w > tiffMaxDim || h > tiffMaxDim || uint64(w)*uint64(h) > tiffMaxPix {
		return nil, fmt.Errorf("CCITT 1D: invalid dimensions %dx%d", w, h)
	}
	rowBytesU := (uint64(w) + 7) / 8
	expectedU := rowBytesU * uint64(h)
	if expectedU == 0 || expectedU > maxDecodedStream {
		return nil, fmt.Errorf("CCITT 1D: output size %d exceeds safety limit", expectedU)
	}
	src := raw
	if lsbFirst {
		src = make([]byte, len(raw))
		for i, b := range raw {
			src[i] = bits.Reverse8(b)
		}
	}
	rowBytes := int(rowBytesU)
	out := make([]byte, int(expectedU))
	var bitPos int64
	totalBits := int64(len(src)) * 8

	readRun := func(black bool) (int, error) {
		tree := tiffCCITTWhiteTree[:]
		if black {
			tree = tiffCCITTBlackTree[:]
		}
		total := 0
		for {
			state := int16(1)
			for {
				if bitPos >= totalBits {
					return 0, errors.New("CCITT 1D: unexpected EOF")
				}
				b := (src[int(bitPos>>3)] >> uint(7-(bitPos&7))) & 1
				bitPos++
				state = tree[state][b]
				if state < 0 {
					n := int(^state)
					total += n
					if n < 64 {
						return total, nil
					}
					break
				}
				if state == 0 {
					return 0, errors.New("CCITT 1D: invalid Huffman code")
				}
			}
		}
	}

	for y := 0; y < h; y++ {
		// Each TIFF Compression=2 row starts on a byte boundary.
		if rem := bitPos & 7; rem != 0 {
			bitPos += 8 - rem
		}
		x := 0
		black := false
		rowOff := y * rowBytes
		for x < w {
			run, err := readRun(black)
			if err != nil {
				return nil, fmt.Errorf("CCITT 1D row %d: %w", y, err)
			}
			if x+run > w {
				return nil, fmt.Errorf("CCITT 1D row %d: run overflows width (%d+%d > %d)", y, x, run, w)
			}
			if black && run > 0 {
				for k := x; k < x+run; k++ {
					out[rowOff+k>>3] |= 0x80 >> uint(k&7)
				}
			}
			x += run
			black = !black
		}
	}
	return out, nil
}

// --- Sample Unpacking into *image.NRGBA ---

func unpackTIFFRectToNRGBA(dst *image.NRGBA, x0, y0, cw, ch int, buf []byte,
	bps, spp int, photo uint32, colorMap []uint16, extraSamples []uint32, bo binary.ByteOrder) {

	imgW, imgH := dst.Bounds().Dx(), dst.Bounds().Dy()
	rowBytes := (cw*bps*spp + 7) / 8
	premultAlpha := len(extraSamples) > 0 && extraSamples[0] == 1

	for ly := 0; ly < ch; ly++ {
		dy := y0 + ly
		if dy >= imgH {
			break
		}
		srcRowOff := ly * rowBytes
		if srcRowOff >= len(buf) {
			break
		}
		dstRowOff := dy * dst.Stride
		for lx := 0; lx < cw; lx++ {
			dx := x0 + lx
			if dx >= imgW {
				break
			}
			var s [4]uint16
			for c := 0; c < spp; c++ {
				s[c] = readTIFFSample(buf, srcRowOff, lx*spp+c, bps, bo)
			}
			r, g, b, a := tiffSamplesToNRGBA(s, bps, spp, photo, colorMap, premultAlpha)
			do := dstRowOff + dx*4
			dst.Pix[do] = r
			dst.Pix[do+1] = g
			dst.Pix[do+2] = b
			dst.Pix[do+3] = a
		}
	}
}

func copyPlaneTile(plane []byte, imgW, imgH, x0, y0 int, buf []byte, cw, ch, bps, rowBytes, elemBytes int, bo binary.ByteOrder) {
	for ly := 0; ly < ch; ly++ {
		dy := y0 + ly
		if dy >= imgH {
			break
		}
		srcRowOff := ly * rowBytes
		if srcRowOff >= len(buf) {
			break
		}
		for lx := 0; lx < cw; lx++ {
			dx := x0 + lx
			if dx >= imgW {
				break
			}
			v := readTIFFSample(buf, srcRowOff, lx, bps, bo)
			if elemBytes == 1 {
				plane[dy*imgW+dx] = byte(v)
			} else {
				po := (dy*imgW + dx) * 2
				binary.LittleEndian.PutUint16(plane[po:po+2], v)
			}
		}
	}
}

func combinePlanesToNRGBA(dst *image.NRGBA, planes [][]byte, imgW, imgH, bps, spp, elemBytes int,
	photo uint32, colorMap []uint16, extraSamples []uint32) {
	premultAlpha := len(extraSamples) > 0 && extraSamples[0] == 1
	for y := 0; y < imgH; y++ {
		dstRow := y * dst.Stride
		for x := 0; x < imgW; x++ {
			var s [4]uint16
			if elemBytes == 1 {
				po := y*imgW + x
				for c := 0; c < spp; c++ {
					s[c] = uint16(planes[c][po])
				}
			} else {
				po := (y*imgW + x) * 2
				for c := 0; c < spp; c++ {
					s[c] = binary.LittleEndian.Uint16(planes[c][po : po+2])
				}
			}
			r, g, b, a := tiffSamplesToNRGBA(s, bps, spp, photo, colorMap, premultAlpha)
			do := dstRow + x*4
			dst.Pix[do] = r
			dst.Pix[do+1] = g
			dst.Pix[do+2] = b
			dst.Pix[do+3] = a
		}
	}
}

func readTIFFSample(buf []byte, rowOff, sampleIdx, bps int, bo binary.ByteOrder) uint16 {
	switch bps {
	case 1:
		bi := rowOff + (sampleIdx >> 3)
		if bi >= len(buf) {
			return 0
		}
		return uint16((buf[bi] >> uint(7-(sampleIdx&7))) & 1)
	case 4:
		bi := rowOff + (sampleIdx >> 1)
		if bi >= len(buf) {
			return 0
		}
		if sampleIdx&1 == 0 {
			return uint16(buf[bi] >> 4)
		}
		return uint16(buf[bi] & 0x0F)
	case 8:
		bi := rowOff + sampleIdx
		if bi >= len(buf) {
			return 0
		}
		return uint16(buf[bi])
	case 16:
		bi := rowOff + sampleIdx*2
		if bi+1 >= len(buf) {
			return 0
		}
		return bo.Uint16(buf[bi : bi+2])
	}
	return 0
}

func scaleSampleToByte(v uint16, bps int) uint8 {
	switch bps {
	case 1:
		if v != 0 {
			return 255
		}
		return 0
	case 4:
		return uint8((v & 0x0F) * 17)
	case 8:
		return uint8(v)
	case 16:
		return uint8(v >> 8)
	}
	return uint8(v)
}

func tiffSamplesToNRGBA(s [4]uint16, bps, spp int, photo uint32, colorMap []uint16, premultAlpha bool) (r, g, b, a uint8) {
	a = 255
	switch photo {
	case tiffPhotoWhiteIsZero:
		v := 255 - scaleSampleToByte(s[0], bps)
		r, g, b = v, v, v
		if spp >= 2 {
			a = scaleSampleToByte(s[1], bps)
		}
	case tiffPhotoBlackIsZero:
		v := scaleSampleToByte(s[0], bps)
		r, g, b = v, v, v
		if spp >= 2 {
			a = scaleSampleToByte(s[1], bps)
		}
	case tiffPhotoRGB:
		r = scaleSampleToByte(s[0], bps)
		if spp >= 3 {
			g = scaleSampleToByte(s[1], bps)
			b = scaleSampleToByte(s[2], bps)
		} else {
			g, b = r, r
		}
		if spp >= 4 {
			a = scaleSampleToByte(s[3], bps)
		}
	case tiffPhotoPalette:
		idx := int(s[0])
		nColors := len(colorMap) / 3
		if nColors > 0 {
			if idx >= nColors {
				idx = nColors - 1
			}
			r = uint8(colorMap[idx] >> 8)
			g = uint8(colorMap[nColors+idx] >> 8)
			b = uint8(colorMap[2*nColors+idx] >> 8)
		}
		if spp >= 2 {
			a = scaleSampleToByte(s[1], bps)
		}
	case tiffPhotoCMYK:
		c := int(scaleSampleToByte(s[0], bps))
		m := int(scaleSampleToByte(s[1], bps))
		y := int(scaleSampleToByte(s[2], bps))
		k := int(scaleSampleToByte(s[3], bps))
		r = uint8(((255 - c) * (255 - k)) / 255)
		g = uint8(((255 - m) * (255 - k)) / 255)
		b = uint8(((255 - y) * (255 - k)) / 255)
	case tiffPhotoYCbCr:
		y := float64(scaleSampleToByte(s[0], bps))
		cb := float64(scaleSampleToByte(s[1], bps)) - 128.0
		cr := float64(scaleSampleToByte(s[2], bps)) - 128.0
		r = clampByte(y + 1.402*cr)
		g = clampByte(y - 0.344136*cb - 0.714136*cr)
		b = clampByte(y + 1.772*cb)
		if spp >= 4 {
			a = scaleSampleToByte(s[3], bps)
		}
	default:
		v := scaleSampleToByte(s[0], bps)
		r, g, b = v, v, v
	}

	if premultAlpha && a > 0 && a < 255 {
		unp := func(ch uint8) uint8 {
			v := (int(ch)*255 + int(a)/2) / int(a)
			if v > 255 {
				return 255
			}
			return uint8(v)
		}
		r, g, b = unp(r), unp(g), unp(b)
	}
	return r, g, b, a
}

func applyTIFFOrientation(src *image.NRGBA, orient uint32) *image.NRGBA {
	switch orient {
	case 2:
		return flipImage(src, true, false)
	case 3:
		return rotate90(src, 180)
	case 4:
		return flipImage(src, false, true)
	case 5:
		return flipImage(rotate90(src, 90), true, false)
	case 6:
		return rotate90(src, 90)
	case 7:
		return flipImage(rotate90(src, 270), true, false)
	case 8:
		return rotate90(src, 270)
	default:
		return src
	}
}

// ============================================================================
// Multi-Format Image Sniffer & File Loader (TIFF, PNG, JPEG)
// ============================================================================

// decodeImagePages sniffs magic bytes for multi-page TIFF / BigTIFF
// (little-endian II\x2a\x00 / II\x2b\x00 or big-endian MM\x00\x2a / MM\x00\x2b),
// PNG, or JPEG (applying EXIF Orientation 1..8 automatically) and decodes all
// pages into *image.NRGBA slices along with per-page DPIs (0 if metadata absent).
func decodeImagePages(data []byte) ([]*image.NRGBA, []float64, error) {
	return decodeImagePagesBounded(data, scanPageBound{})
}

// decodedBytesPerPixel is what the standard decoders allocate per pixel for
// an image of color model m.
func decodedBytesPerPixel(m color.Model) uint64 {
	switch m {
	case color.GrayModel, color.AlphaModel:
		return 1
	case color.Gray16Model, color.Alpha16Model:
		return 2
	case color.RGBA64Model, color.NRGBA64Model:
		return 8
	}
	if _, ok := m.(color.Palette); ok {
		return 1
	}
	return 4
}

// maxDecodedImageBytes bounds what one page may decode to before the
// converter reduces it: a 2 KB truncated 16-bit PNG made the decoder
// allocate 2 GiB.
const maxDecodedImageBytes = 1 << 29

func decodeImagePagesBounded(data []byte, pb scanPageBound) ([]*image.NRGBA, []float64, error) {
	if len(data) < 4 {
		return nil, nil, errors.New("image: input too short")
	}
	// Classic TIFF or BigTIFF little-endian / big-endian magic.
	if (data[0] == 'I' && data[1] == 'I' && (data[2] == 0x2A || data[2] == 0x2B) && data[3] == 0x00) ||
		(data[0] == 'M' && data[1] == 'M' && data[2] == 0x00 && (data[3] == 0x2A || data[3] == 0x2B)) {
		return decodeTIFFPagesBounded(data, pb)
	}
	// PNG magic: \x89PNG\r\n\x1a\n
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}) {
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, nil, fmt.Errorf("png decode: %w", err)
		}
		if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > tiffMaxDim || cfg.Height > tiffMaxDim ||
			uint64(cfg.Width)*uint64(cfg.Height) > tiffMaxPix ||
			uint64(cfg.Width)*uint64(cfg.Height)*decodedBytesPerPixel(cfg.ColorModel) > maxDecodedImageBytes {
			return nil, nil, fmt.Errorf("png decode: image dimensions %dx%d exceed safety limit", cfg.Width, cfg.Height)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, nil, fmt.Errorf("png decode: %w", err)
		}
		page, dpi := pb.apply(toNRGBA(img), extractPNGDPI(data))
		return []*image.NRGBA{page}, []float64{dpi}, nil
	}
	// JPEG magic: FF D8 FF
	if data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, nil, fmt.Errorf("jpeg decode: %w", err)
		}
		if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > tiffMaxDim || cfg.Height > tiffMaxDim ||
			uint64(cfg.Width)*uint64(cfg.Height) > tiffMaxPix {
			return nil, nil, fmt.Errorf("jpeg decode: image dimensions %dx%d exceed safety limit", cfg.Width, cfg.Height)
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, nil, fmt.Errorf("jpeg decode: %w", err)
		}
		dpi, orient := extractJPEGMetadata(data)
		nrgba, dpi := pb.apply(applyTIFFOrientation(toNRGBA(img), orient), dpi)
		return []*image.NRGBA{nrgba}, []float64{dpi}, nil
	}
	return nil, nil, errors.New("image: unsupported or unrecognized image format (expected TIFF, PNG, or JPEG)")
}

// decodeImageFilePages reads a local TIFF, PNG, or JPEG file from disk and
// decodes its page(s) into *image.NRGBA slices and DPIs.
func decodeImageFilePages(path string) ([]*image.NRGBA, []float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	return decodeImagePages(data)
}

func extractPNGDPI(data []byte) float64 {
	pos := 8
	for pos <= len(data) && 12 <= len(data)-pos {
		rawLen := binary.BigEndian.Uint32(data[pos : pos+4])
		chunkType := string(data[pos+4 : pos+8])
		dataStart := pos + 8
		if uint64(rawLen)+4 > uint64(len(data)-dataStart) {
			break
		}
		length := int(rawLen)
		dataEnd := dataStart + length
		if chunkType == "pHYs" && length == 9 {
			ppux := binary.BigEndian.Uint32(data[dataStart : dataStart+4])
			ppuy := binary.BigEndian.Uint32(data[dataStart+4 : dataStart+8])
			unit := data[dataStart+8]
			if unit == 1 && (ppux > 0 || ppuy > 0) {
				// Pixels per meter -> DPI (1 inch = 0.0254 m).
				xDPI := float64(ppux) * 0.0254
				yDPI := float64(ppuy) * 0.0254
				if xDPI > 0 && yDPI > 0 {
					return math.Round(((xDPI+yDPI)*0.5)*100) / 100
				}
				if xDPI > 0 {
					return math.Round(xDPI*100) / 100
				}
				return math.Round(yDPI*100) / 100
			}
			return 0
		}
		if chunkType == "IDAT" || chunkType == "IEND" {
			break
		}
		pos = dataEnd + 4 // skip 4-byte CRC
	}
	return 0
}

func extractJPEGDPI(data []byte) float64 {
	dpi, _ := extractJPEGMetadata(data)
	return dpi
}

// extractJPEGMetadata extracts both DPI (from APP0 JFIF or APP1 Exif) and
// EXIF Orientation (tag 0x0112, values 1..8, defaulting to 1) from a JPEG
// byte stream.
func extractJPEGMetadata(data []byte) (dpi float64, orient uint32) {
	orient = 1
	hasOrient := false
	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xFF {
			break
		}
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			break
		}
		marker := data[pos]
		pos++
		if marker == 0xD9 || marker == 0xDA { // EOI or SOS
			break
		}
		if marker >= 0xD0 && marker <= 0xD8 { // standalone markers
			continue
		}
		if pos+2 > len(data) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			break
		}
		seg := data[pos+2 : pos+segLen]
		pos += segLen

		// APP0 JFIF
		if marker == 0xE0 && dpi == 0 && len(seg) >= 12 && bytes.Equal(seg[:5], []byte("JFIF\x00")) {
			units := seg[7]
			xd := binary.BigEndian.Uint16(seg[8:10])
			yd := binary.BigEndian.Uint16(seg[10:12])
			if units == 1 && (xd > 0 || yd > 0) {
				if xd > 0 && yd > 0 {
					dpi = (float64(xd) + float64(yd)) * 0.5
				} else {
					dpi = float64(max(int(xd), int(yd)))
				}
			} else if units == 2 && (xd > 0 || yd > 0) {
				if xd > 0 && yd > 0 {
					dpi = (float64(xd) + float64(yd)) * 0.5 * 2.54
				} else {
					dpi = float64(max(int(xd), int(yd))) * 2.54
				}
			}
		}

		// APP1 Exif (embedded TIFF header)
		if marker == 0xE1 && len(seg) >= 14 && bytes.Equal(seg[:6], []byte("Exif\x00\x00")) {
			tiffPart := seg[6:]
			var bo binary.ByteOrder
			switch {
			case tiffPart[0] == 'I' && tiffPart[1] == 'I' && tiffPart[2] == 0x2A && tiffPart[3] == 0x00:
				bo = binary.LittleEndian
			case tiffPart[0] == 'M' && tiffPart[1] == 'M' && tiffPart[2] == 0x00 && tiffPart[3] == 0x2A:
				bo = binary.BigEndian
			}
			if bo != nil {
				ifdOff := uint64(bo.Uint32(tiffPart[4:8]))
				if entries, _, err := parseTIFFIFD(tiffPart, bo, ifdOff); err == nil {
					if dpi == 0 {
						if d := tiffExtractDPI(entries, bo); d > 0 {
							dpi = d
						}
					}
					if !hasOrient {
						if v := tiffGetUint(entries, bo, tiffTagOrientation, 0); v >= 1 && v <= 8 {
							orient = v
							hasOrient = true
						}
					}
				}
			}
		}
	}
	return dpi, orient
}
