package gopdf

import (
	"fmt"
	"image"
	"math"
	"strings"
	"unicode"
)

// PageKind classifies how a source PDF page stores its content.
type PageKind string

const (
	// PageDigital indicates a born-digital page with visible vector text.
	PageDigital PageKind = "digital"
	// PageScanned indicates a raster-scanned page (with or without an
	// invisible render-mode-3 OCR overlay).
	PageScanned PageKind = "scanned"
	// PageHybrid indicates a page combining visible digital text and a
	// large scanned image region.
	PageHybrid PageKind = "hybrid"
	// PageBlank indicates a page with no visible text or images.
	PageBlank PageKind = "blank"
	// PageVector indicates a page with vector paths/shadings/patterns and no
	// text operators (such as flattened/outlined fonts or a pure diagram).
	PageVector PageKind = "vector"
)

type pageClassInfo struct {
	kind             PageKind
	visibleChars     int
	invisibleChars   int
	images           []ImageRef
	dominantImage    *ImageRef
	dominantCoverage float64
	totalCoverage    float64
	hasVectorPaint   bool
	hasInlineImage   bool
	pageW, pageH     float64 // effective displayed page size in points
	boxes            PageBoxes
	rotate           int
}

// classifyPage inspects a page's text fragments, images, and drawing
// operators to determine whether it is digital, scanned, hybrid, vector, or blank.
func classifyPage(r *Reader, page int) pageClassInfo {
	info := pageClassInfo{kind: PageBlank}
	if page < 0 || page >= r.NumPages() {
		return info
	}
	pb, err := r.PageBoxes(page)
	if err == nil {
		info.boxes = pb
	}
	pi := r.pages[page]
	info.rotate = pi.rotate
	vis := pb.EffectiveCropBox()
	uu := pb.UserUnit
	if uu <= 0 {
		uu = 1
	}
	info.pageW = vis.Width() * uu
	info.pageH = vis.Height() * uu
	if info.pageW <= 0 || info.pageH <= 0 {
		if sz, err := r.PageSize(page); err == nil {
			info.pageW, info.pageH = sz.W, sz.H
		}
	}
	if pi.rotate == 90 || pi.rotate == 270 {
		info.pageW, info.pageH = info.pageH, info.pageW
	}

	// Count visible vs invisible (render mode 3 or 7, or near-zero font size) characters.
	if frags, err := r.PageTextFragments(page); err == nil {
		for _, f := range frags {
			n := countNonSpace(f.Text)
			if n == 0 {
				continue
			}
			if f.Invisible() || f.FontSize <= 0.1 {
				info.invisibleChars += n
			} else {
				info.visibleChars += n
			}
		}
	}

	// Inspect raster images drawn on the page (handles single-image, striped,
	// tiled, MRC multi-layer, and Form XObject-wrapped scans).
	// Note: ImageRef.W/H are in unscaled PDF user units (before /UserUnit), so
	// divide by the unscaled effective CropBox area.
	if imgs, err := r.PageImages(page); err == nil {
		info.images = imgs
		visArea := vis.Width() * vis.Height()
		if visArea <= 0 {
			visArea = info.pageW * info.pageH
		}
		if visArea > 0 {
			for i := range imgs {
				im := &imgs[i]
				cov := (im.W * im.H) / visArea
				if cov > 1 {
					cov = 1
				}
				info.totalCoverage += cov
				if cov > info.dominantCoverage {
					info.dominantCoverage = cov
					info.dominantImage = im
				}
			}
			if info.totalCoverage > 1 {
				info.totalCoverage = 1
			}
		}
	}

	// Inspect content stream and nested Form XObjects recursively (depth-limited
	// to 8) for vector paints, shadings, inline images (BI..ID..EI), and images.
	hasNestedImage := false
	if content, err := r.pageContent(pi.dict); err == nil {
		info.hasVectorPaint, info.hasInlineImage, hasNestedImage = scanContentFeatures(
			r, content, pi.resources, 0, map[Ref]bool{},
		)
	}

	hasAnyImage := len(info.images) > 0 || info.hasInlineImage || hasNestedImage
	imgCov := info.totalCoverage
	if (info.hasInlineImage || (hasNestedImage && len(info.images) == 0)) && imgCov < 0.5 {
		imgCov = 0.5
	}

	// Decide page kind.
	switch {
	case !hasAnyImage && info.visibleChars == 0 && !info.hasVectorPaint:
		info.kind = PageBlank
	case !hasAnyImage && !info.hasVectorPaint && info.visibleChars > 0:
		// Pure text page (even a brief cover/title page with < 20 chars).
		info.kind = PageDigital
	case !hasAnyImage && info.hasVectorPaint && info.visibleChars < 20:
		// Vector-outlined form/diagram with zero text or only tiny stray digital
		// text (e.g. a page number "1" or short label).
		info.kind = PageVector
	case info.visibleChars >= 20 && imgCov < 0.45:
		info.kind = PageDigital
	case info.visibleChars >= 120:
		// Substantial visible digital text (e.g. born-digital page with a
		// full-page background letterhead/watermark image).
		info.kind = PageDigital
	case info.visibleChars >= 20 && imgCov >= 0.45:
		// Striped, tiled, or full-page scan with a small digital header/Bates stamp.
		info.kind = PageHybrid
	case hasAnyImage:
		// Raster scan with zero visible text, invisible-only OCR layer, or tiny
		// stray digital text (e.g. page number "1") over a huge scan.
		info.kind = PageScanned
	default:
		info.kind = PageVector
	}
	return info
}

// pageHasOnlyInvisibleText reports whether a page contains invisible text
// (render mode 3 or 7, or near-zero font size) and no visible non-space text.
func pageHasOnlyInvisibleText(r *Reader, page int) bool {
	if r == nil || page < 0 || page >= r.NumPages() {
		return false
	}
	frags, err := r.PageTextFragments(page)
	if err != nil {
		return false
	}
	vis, invis := 0, 0
	for _, f := range frags {
		n := countNonSpace(f.Text)
		if n == 0 {
			continue
		}
		if f.Invisible() || f.FontSize <= 0.1 {
			invis += n
		} else {
			vis += n
		}
	}
	return invis > 0 && vis == 0
}

func countNonSpace(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

const maxClassifyFormDepth = 8

// scanContentFeatures walks a content stream and recursively descends into any
// invoked Form XObjects (up to depth 8, cycle-guarded) to detect vector paint
// operators, inline images, and image XObjects.
func scanContentFeatures(r *Reader, content []byte, resources any, depth int, seen map[Ref]bool) (hasVector, hasInline, hasImage bool) {
	if depth > maxClassifyFormDepth || len(content) == 0 {
		return false, false, false
	}
	res, _ := r.resolve(resources).(Dict)
	var xobjects Dict
	if res != nil {
		xobjects, _ = r.resolve(res["XObject"]).(Dict)
	}

	var operands []contentToken
	skipTo := 0
	for _, tok := range tokenizeContent(content) {
		if tok.start < skipTo {
			continue
		}
		op, ok := tok.val.(opKeyword)
		if !ok {
			if len(operands) < 64 {
				operands = append(operands, tok)
			}
			continue
		}
		switch string(op) {
		case "S", "s", "f", "F", "f*", "B", "B*", "b", "b*", "sh":
			hasVector = true
		case "BI":
			hasInline = true
		case "ID":
			hasInline = true
			if r != nil {
				dict := inlineImageDict(r, operands, res)
				from := tok.end
				if from < len(content) && isWS(content[from]) {
					from++
				}
				_, after := inlineImageData(r, content, from, dict)
				skipTo = after
			}
		case "Do":
			if r != nil && xobjects != nil && len(operands) >= 1 {
				if name, ok := operands[len(operands)-1].val.(Name); ok {
					entry := xobjects[name]
					if stm, ok := r.resolve(entry).(*rawStream); ok {
						switch r.resolve(stm.dict["Subtype"]) {
						case Name("Image"):
							hasImage = true
						case Name("Form"):
							if depth < maxClassifyFormDepth {
								ref, isRef := entry.(Ref)
								if isRef {
									if seen[ref] {
										operands = operands[:0]
										continue
									}
									seen[ref] = true
								}
								if fc, err := r.decodeStream(stm.dict, stm.data); err == nil {
									formRes := stm.dict["Resources"]
									if formRes == nil {
										formRes = resources
									}
									vp, inl, im := scanContentFeatures(r, fc, formRes, depth+1, seen)
									hasVector = hasVector || vp
									hasInline = hasInline || inl
									hasImage = hasImage || im
								}
								if isRef {
									delete(seen, ref)
								}
							}
						}
					}
				}
			}
		}
		operands = operands[:0]
		if hasVector && hasInline && hasImage {
			return hasVector, hasInline, hasImage
		}
	}
	return hasVector, hasInline, hasImage
}

func contentPaintFeatures(content []byte) (hasVector, hasInline bool) {
	vp, inl, _ := scanContentFeatures(nil, content, nil, 0, nil)
	return vp, inl
}

const defaultMaxScanSide = 4200

// capScanDimensions bounds an acquired scan raster so neither side exceeds
// maxSide pixels, using an exact-area box filter to prevent OOM on ultra-high-DPI
// or architectural scans while preserving crisp text edges. It returns the
// (possibly downscaled) image and the applied scale factor in (0, 1].
func capScanDimensions(img *image.NRGBA, maxSide int) (*image.NRGBA, float64) {
	if img == nil || maxSide <= 0 {
		return img, 1.0
	}
	b := img.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 || (sw <= maxSide && sh <= maxSide) {
		return img, 1.0
	}
	longSide := max(sw, sh)
	scale := float64(maxSide) / float64(longSide)
	dw := max(1, int(math.Round(float64(sw)*scale)))
	dh := max(1, int(math.Round(float64(sh)*scale)))
	if dw > maxSide {
		dw = maxSide
	}
	if dh > maxSide {
		dh = maxSide
	}
	actualScale := float64(max(dw, dh)) / float64(longSide)
	return downscaleAreaBox(img, dw, dh), actualScale
}

// downscaleAreaBox performs a two-pass separable exact-area box downscale from
// src onto a dw×dh *image.NRGBA canvas.
func downscaleAreaBox(src *image.NRGBA, dw, dh int) *image.NRGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw == dw && sh == dh {
		return cloneNRGBA(src)
	}

	// Pass 1: horizontal area average (sw×sh -> dw×sh in float32 RGBA).
	horiz := make([]float32, dw*sh*4)
	xRatio := float64(sw) / float64(dw)
	for dx := 0; dx < dw; dx++ {
		sx0 := float64(dx) * xRatio
		sx1 := float64(dx+1) * xRatio
		ix0 := int(math.Floor(sx0))
		ix1 := int(math.Ceil(sx1))
		if ix0 < 0 {
			ix0 = 0
		}
		if ix1 > sw {
			ix1 = sw
		}
		for sy := 0; sy < sh; sy++ {
			rowOff := (b.Min.Y+sy-src.Rect.Min.Y)*src.Stride + (b.Min.X-src.Rect.Min.X)*4
			var rSum, gSum, bSum, aSum, wSum float64
			for ix := ix0; ix < ix1; ix++ {
				lo := math.Max(sx0, float64(ix))
				hi := math.Min(sx1, float64(ix+1))
				w := hi - lo
				if w <= 0 {
					continue
				}
				o := rowOff + ix*4
				rSum += float64(src.Pix[o]) * w
				gSum += float64(src.Pix[o+1]) * w
				bSum += float64(src.Pix[o+2]) * w
				aSum += float64(src.Pix[o+3]) * w
				wSum += w
			}
			ho := (sy*dw + dx) * 4
			if wSum > 0 {
				inv := 1.0 / wSum
				horiz[ho] = float32(rSum * inv)
				horiz[ho+1] = float32(gSum * inv)
				horiz[ho+2] = float32(bSum * inv)
				horiz[ho+3] = float32(aSum * inv)
			}
		}
	}

	// Pass 2: vertical area average (dw×sh -> dw×dh).
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	yRatio := float64(sh) / float64(dh)
	for dy := 0; dy < dh; dy++ {
		sy0 := float64(dy) * yRatio
		sy1 := float64(dy+1) * yRatio
		iy0 := int(math.Floor(sy0))
		iy1 := int(math.Ceil(sy1))
		if iy0 < 0 {
			iy0 = 0
		}
		if iy1 > sh {
			iy1 = sh
		}
		dstRow := dy * dst.Stride
		for dx := 0; dx < dw; dx++ {
			var rSum, gSum, bSum, aSum, wSum float64
			for iy := iy0; iy < iy1; iy++ {
				lo := math.Max(sy0, float64(iy))
				hi := math.Min(sy1, float64(iy+1))
				w := hi - lo
				if w <= 0 {
					continue
				}
				ho := (iy*dw + dx) * 4
				rSum += float64(horiz[ho]) * w
				gSum += float64(horiz[ho+1]) * w
				bSum += float64(horiz[ho+2]) * w
				aSum += float64(horiz[ho+3]) * w
				wSum += w
			}
			do := dstRow + dx*4
			if wSum > 0 {
				inv := 1.0 / wSum
				dst.Pix[do] = clampByte(rSum * inv)
				dst.Pix[do+1] = clampByte(gSum * inv)
				dst.Pix[do+2] = clampByte(bSum * inv)
				dst.Pix[do+3] = clampByte(aSum * inv)
			} else {
				dst.Pix[do+3] = 255
			}
		}
	}
	return dst
}

// imageNeedsCompositing reports whether an image carries transparency,
// masking, matte un-premultiplication, or stencil semantics that should be
// composited onto the page via the full renderer.
func imageNeedsCompositing(im ImageRef) bool {
	if im.IsStencilMask() {
		return true
	}
	if im.stream == nil || im.r == nil {
		return false
	}
	if _, has := im.stream.dict["Mask"]; has {
		return true
	}
	if _, has := im.stream.dict["Matte"]; has {
		return true
	}
	if _, ok := im.r.resolve(im.stream.dict["SMask"]).(*rawStream); ok {
		return true
	}
	return false
}

// isFullPageNativeScanRect reports whether im covers the entire uncropped,
// unshifted, standard-UserUnit page rectangle within <= 2pt on all 4 edges so
// lossless direct native pixel extraction matches page coordinates 1:1.
func isFullPageNativeScanRect(im ImageRef, info pageClassInfo) bool {
	vis := info.boxes.EffectiveCropBox()
	isCropped := info.boxes.CropBox != nil &&
		(math.Abs(info.boxes.CropBox.LLX-info.boxes.MediaBox.LLX) > 1 ||
			math.Abs(info.boxes.CropBox.LLY-info.boxes.MediaBox.LLY) > 1 ||
			math.Abs(info.boxes.CropBox.URX-info.boxes.MediaBox.URX) > 1 ||
			math.Abs(info.boxes.CropBox.URY-info.boxes.MediaBox.URY) > 1)
	isShiftedBox := math.Abs(vis.LLX) > 1 || math.Abs(vis.LLY) > 1
	hasCustomUserUnit := info.boxes.UserUnit > 0 && math.Abs(info.boxes.UserUnit-1.0) > 1e-3
	if isCropped || isShiftedBox || hasCustomUserUnit {
		return false
	}
	rot := ((info.rotate % 360) + 360) % 360
	unrotW, unrotH := info.pageW, info.pageH
	if rot == 90 || rot == 270 {
		unrotW, unrotH = info.pageH, info.pageW
	}
	if unrotW <= 0 || unrotH <= 0 {
		return false
	}
	const edgeTol = 2.0
	return math.Abs(im.X) <= edgeTol &&
		math.Abs(im.Y) <= edgeTol &&
		math.Abs(im.W-unrotW) <= edgeTol &&
		math.Abs(im.H-unrotH) <= edgeTol &&
		math.Abs((im.X+im.W)-unrotW) <= edgeTol &&
		math.Abs((im.Y+im.H)-unrotH) <= edgeTol
}

// acquireScannedPageImage extracts the sharpest possible upright NRGBA raster
// of a scanned (or hybrid) page, along with its effective DPI.
//
// When a page consists of a single full-page axis-aligned or 90°/270°-rotated
// scan image with no vector overlays, annotations, cropping, shifted boxes,
// custom UserUnit, or transparency masks, its native pixels are decoded
// directly without resampling. Otherwise (or if native decode fails/panics) the
// page is composited cleanly via RenderPage with IncludeText=includeVisibleText
// (automatically stripping stale invisible OCR overlays). Oversized rasters are
// cleanly downscaled via capScanDimensions so conversion never OOMs.
func acquireScannedPageImage(r *Reader, page int, info pageClassInfo, targetDPI float64, includeVisibleText bool) (*image.NRGBA, float64, error) {
	if targetDPI <= 0 {
		targetDPI = 300
	}
	if info.pageW <= 0 || info.pageH <= 0 {
		return nil, 0, fmt.Errorf("gopdf: page %d has invalid dimensions %gx%g", page, info.pageW, info.pageH)
	}

	// Check if single-image lossless native path applies.
	hasAnnots := false
	if annots, err := r.Annotations(page); err == nil && len(annots) > 0 {
		hasAnnots = true
	}

	if len(info.images) == 1 && info.dominantImage != nil &&
		info.dominantCoverage >= 0.90 &&
		!info.hasVectorPaint && !info.hasInlineImage && !hasAnnots &&
		!includeVisibleText &&
		isFullPageNativeScanRect(*info.dominantImage, info) &&
		!imageNeedsCompositing(*info.dominantImage) {
		if oriented, ok := tryNativeScanDecode(*info.dominantImage, info.rotate); ok {
			oriented, _ = capScanDimensions(oriented, defaultMaxScanSide)
			b := oriented.Bounds()
			if b.Dx() > 0 && b.Dy() > 0 {
				effDPI := float64(b.Dx()) / (info.pageW / 72.0)
				return oriented, effDPI, nil
			}
		}
	}

	// Cap render DPI before rasterizing so huge blueprints or high /UserUnit
	// pages never exceed memory limits or RenderPage's hard dimension ceiling.
	renderDPI := targetDPI
	longPt := math.Max(info.pageW, info.pageH)
	if longPt*renderDPI/72.0 > float64(defaultMaxScanSide) {
		renderDPI = float64(defaultMaxScanSide) * 72.0 / longPt
		if renderDPI < 36 {
			renderDPI = 36
		}
	}

	// General composite render path: handles multi-strip scans, vector
	// frames/borders/stamps, shifted/cropped boxes, /UserUnit != 1, /Rotate,
	// masked/matted images, annotations, skewed image matrices, and hybrid
	// pages uniformly.
	opts := RenderOpts{
		DPI:                 renderDPI,
		IncludeVector:       true,
		IncludeRasterImages: true,
		IncludeAnnotations:  true,
		IncludeText:         includeVisibleText,
	}
	if includeVisibleText {
		opts.SubstituteFont = SystemFonts()
	}
	nrgba, err := renderPageForScan(r, page, info.rotate, opts)
	if err != nil {
		return nil, 0, fmt.Errorf("gopdf: rendering scanned page %d: %w", page+1, err)
	}
	capped, capScale := capScanDimensions(nrgba, defaultMaxScanSide)
	effDPI := renderDPI * capScale
	if capScale == 1.0 && renderDPI == targetDPI {
		effDPI = targetDPI
	}
	return capped, effDPI, nil
}

// acquireHybridRasterImage extracts ONLY the scanned raster pixels of a hybrid
// page (omitting born-digital text, vector art, and annotations so they stay
// untouched and non-duplicated when preserved live via emitHybridPreservedPage).
func acquireHybridRasterImage(r *Reader, page int, info pageClassInfo, targetDPI float64) (*image.NRGBA, float64, error) {
	if targetDPI <= 0 {
		targetDPI = 300
	}
	if info.pageW <= 0 || info.pageH <= 0 {
		return nil, 0, fmt.Errorf("gopdf: page %d has invalid dimensions %gx%g", page, info.pageW, info.pageH)
	}
	if len(info.images) == 1 && info.dominantImage != nil &&
		info.dominantCoverage >= 0.90 &&
		!info.hasInlineImage &&
		isFullPageNativeScanRect(*info.dominantImage, info) &&
		!imageNeedsCompositing(*info.dominantImage) {
		if oriented, ok := tryNativeScanDecode(*info.dominantImage, info.rotate); ok {
			oriented, _ = capScanDimensions(oriented, defaultMaxScanSide)
			b := oriented.Bounds()
			if b.Dx() > 0 && b.Dy() > 0 {
				effDPI := float64(b.Dx()) / (info.pageW / 72.0)
				return oriented, effDPI, nil
			}
		}
	}

	renderDPI := targetDPI
	longPt := math.Max(info.pageW, info.pageH)
	if longPt*renderDPI/72.0 > float64(defaultMaxScanSide) {
		renderDPI = float64(defaultMaxScanSide) * 72.0 / longPt
		if renderDPI < 36 {
			renderDPI = 36
		}
	}
	opts := RenderOpts{
		DPI:                 renderDPI,
		IncludeVector:       false,
		IncludeRasterImages: true,
		IncludeAnnotations:  false,
		IncludeText:         false,
	}
	nrgba, err := renderPageForScan(r, page, info.rotate, opts)
	if err != nil {
		return nil, 0, fmt.Errorf("gopdf: rendering hybrid raster on page %d: %w", page+1, err)
	}
	capped, capScale := capScanDimensions(nrgba, defaultMaxScanSide)
	effDPI := renderDPI * capScale
	if capScale == 1.0 && renderDPI == targetDPI {
		effDPI = targetDPI
	}
	return capped, effDPI, nil
}

// renderPageForScan renders a page for scan acquisition, honouring shifted
// /CropBox, /UserUnit, and /Rotate accurately.
func renderPageForScan(r *Reader, page, pageRotate int, opts RenderOpts) (out *image.NRGBA, err error) {
	rot := ((pageRotate % 360) + 360) % 360
	if rot == 0 {
		img, rep, rerr := r.RenderPageDetail(page, opts)
		if rerr != nil {
			return nil, rerr
		}
		if err := scanImagesMissing(page, rep.ImagesMissing); err != nil {
			return nil, err
		}
		return toNRGBA(img), nil
	}

	defer func() {
		if e := recover(); e != nil {
			out, err = nil, fmt.Errorf("gopdf: page %d could not be drawn: %v", page+1, e)
		}
	}()
	if page < 0 || page >= len(r.pages) {
		return nil, fmt.Errorf("gopdf: page %d out of range", page)
	}
	pi := r.pages[page]
	pb, err := r.PageBoxes(page)
	if err != nil {
		return nil, err
	}
	vis := pb.EffectiveCropBox()
	userUnit := pb.UserUnit
	if userUnit <= 0 {
		userUnit = 1
	}
	dpiScale := opts.dpi() / 72
	scale := dpiScale * userUnit
	w := int(math.Ceil(vis.Width() * userUnit * dpiScale))
	h := int(math.Ceil(vis.Height() * userUnit * dpiScale))
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("gopdf: page %d has no area", page+1)
	}
	const maxSide = 20000
	if w > maxSide || h > maxSide {
		return nil, fmt.Errorf("gopdf: page %d would be %dx%d pixels at %g DPI", page+1, w, h, opts.dpi())
	}

	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if !opts.Transparent {
		fillWhite(dst)
	}
	content, err := r.pageContent(pi.dict)
	if err != nil {
		return nil, err
	}
	base := matrix{scale, 0, 0, -scale, -vis.LLX * scale, vis.URY * scale}
	imgMissing := 0
	rn := &renderer{
		r: r, dst: dst, w: w, h: h, opts: opts, baseCTM: base,
		hidden:        hiddenLayers(r),
		imagesMissing: &imgMissing,
	}
	rn.run(content, pi.resources, base, newRenderState(), 0)
	if opts.IncludeAnnotations {
		rn.drawAnnotations(pi.dict, base, 0)
	}
	if err := scanImagesMissing(page, imgMissing); err != nil {
		return nil, err
	}
	return rotate90(dst, rot), nil
}

// scanImagesMissing refuses a page render that left images out. On a
// scanned page an image that could not be decoded is usually the scan
// itself, and the render is then a blank sheet: converting that would
// replace the page with white paper and report success. Failing instead
// lets the converter keep the original page (best effort) or stop.
func scanImagesMissing(page, n int) error {
	if n == 0 {
		return nil
	}
	return fmt.Errorf("gopdf: page %d: %d image(s) could not be decoded, so the page cannot be converted without losing them", page+1, n)
}

// tryNativeScanDecode decodes a single full-page scan image directly and
// applies any axis-aligned or 90°/270°-rotated CTM flip/rotation and page
// /Rotate so the result matches viewer orientation without any resampling blur.
// Panics or decode errors are caught cleanly so callers fall back to RenderPage.
func tryNativeScanDecode(im ImageRef, pageRotate int) (out *image.NRGBA, ok bool) {
	defer func() {
		if recover() != nil {
			out, ok = nil, false
		}
	}()
	m := im.Matrix
	// Reject non-axis-aligned / skewed / zero image matrices.
	const eps = 1e-3
	axisAligned := (math.Abs(m[1]) < eps && math.Abs(m[2]) < eps && math.Abs(m[0]) > eps && math.Abs(m[3]) > eps)
	rot90Aligned := (math.Abs(m[0]) < eps && math.Abs(m[3]) < eps && math.Abs(m[1]) > eps && math.Abs(m[2]) > eps)
	if !axisAligned && !rot90Aligned {
		return nil, false
	}
	// A picture too large to decode whole is decoded at a lower
	// resolution: the converter scales every page down to
	// defaultMaxScanSide on its long side anyway.
	decoded, err := im.decodeAtMost(int64(defaultMaxScanSide) * int64(defaultMaxScanSide))
	if err != nil || decoded == nil {
		return nil, false
	}
	nrgba := toNRGBA(decoded)
	if nrgba.Bounds().Dx() <= 0 || nrgba.Bounds().Dy() <= 0 {
		return nil, false
	}
	if axisAligned {
		flipX := m[0] < 0
		flipY := m[3] < 0
		if flipX || flipY {
			nrgba = flipImage(nrgba, flipX, flipY)
		}
	} else {
		// 90°/270°-rotated CTM: in top-down display coordinates, +ix maps to
		// (0, -m[1]) and +iy maps to (-m[2], 0).
		switch {
		case m[1] < 0 && m[2] > 0:
			nrgba = rotate90(nrgba, 90)
		case m[1] > 0 && m[2] < 0:
			nrgba = rotate90(nrgba, 270)
		case m[1] < 0 && m[2] < 0:
			nrgba = flipImage(rotate90(nrgba, 90), true, false)
		default: // m[1] > 0 && m[2] > 0
			nrgba = flipImage(rotate90(nrgba, 270), true, false)
		}
	}
	rot := ((pageRotate % 360) + 360) % 360
	if rot != 0 {
		nrgba = rotate90(nrgba, rot)
	}
	return nrgba, true
}

// cleanOCRText trims control noise and normalizes whitespace in a single OCR
// word while preserving valid Unicode characters.
func cleanOCRText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\uFEFF' || r == '\u00AD' || (r < 0x20 && r != '\t') {
			continue
		}
		if r == '\t' || r == '\n' || r == '\r' || r == '\u00A0' {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
