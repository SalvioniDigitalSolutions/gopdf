package gopdf

import (
	"bytes"
	"fmt"
	"image"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// hybridDigitalBox describes the top-left page-point bounding box of a visible
// born-digital text fragment on a hybrid page so OCR words overlapping it can
// be excluded from re-recognition and inpainting.
type hybridDigitalBox struct {
	X0, Y0, X1, Y1 float64
	Text           string
}

// collectVisibleDigitalBoxes reads page's text fragments and returns top-left
// bounding boxes (in page points) of all visible born-digital text fragments
// (excluding invisible render mode 3 / clip-only mode 7, whitespace-only runs,
// and degenerate zero-size boxes).
func collectVisibleDigitalBoxes(r *Reader, page int) []hybridDigitalBox {
	if r == nil || page < 0 || page >= r.NumPages() {
		return nil
	}
	frags, err := r.PageTextFragments(page)
	if err != nil || len(frags) == 0 {
		return nil
	}

	var dx, dy float64
	uu := 1.0
	if pb, err := r.PageBoxes(page); err == nil {
		vis := pb.EffectiveCropBox()
		dx = pb.MediaBox.LLX - vis.LLX
		dy = vis.URY - pb.MediaBox.URY
		if pb.UserUnit > 0 {
			uu = pb.UserUnit
		}
	}

	const (
		ascenderRatio  = 0.85
		descenderRatio = 0.25
	)

	boxes := make([]hybridDigitalBox, 0, len(frags))
	for _, f := range frags {
		if f.Invisible() {
			continue
		}
		trimmed := strings.TrimSpace(f.Text)
		if trimmed == "" {
			continue
		}
		if f.W <= 0 || f.FontSize <= 0.1 {
			continue
		}
		x0 := (f.X + dx) * uu
		x1 := (f.X + f.W + dx) * uu
		y0 := (f.Y - f.FontSize*ascenderRatio + dy) * uu
		y1 := (f.Y + f.FontSize*descenderRatio + dy) * uu
		if x1 <= x0 || y1 <= y0 {
			continue
		}
		boxes = append(boxes, hybridDigitalBox{
			X0:   x0,
			Y0:   y0,
			X1:   x1,
			Y1:   y1,
			Text: trimmed,
		})
	}
	return boxes
}

// filterWordsOverlappingDigital removes any OCR-analyzed word whose page-point
// bounding box overlaps any existing visible digital text box by >= 30% of the
// OCR word's area (individually or combined across adjacent fragments) or whose
// center falls inside a digital box padded by 1.5 pt. This guarantees existing
// digital text on hybrid pages is neither duplicated by OCR nor inpainted out.
func filterWordsOverlappingDigital(words []analyzedWord, imgW, imgH int, pageW, pageH float64, boxes []hybridDigitalBox) []analyzedWord {
	if len(words) == 0 || len(boxes) == 0 || imgW <= 0 || imgH <= 0 || pageW <= 0 || pageH <= 0 {
		return words
	}
	scaleX := pageW / float64(imgW)
	scaleY := pageH / float64(imgH)

	const (
		overlapThreshold = 0.30
		centerPadPt      = 1.5
	)

	kept := make([]analyzedWord, 0, len(words))
	var hits []rect
	for _, aw := range words {
		wx0, wy0, wx1, wy1 := analyzedWordPageRect(aw, scaleX, scaleY)
		wArea := (wx1 - wx0) * (wy1 - wy0)
		if wArea <= 0 {
			kept = append(kept, aw)
			continue
		}
		cx := 0.5 * (wx0 + wx1)
		cy := 0.5 * (wy0 + wy1)

		hits = hits[:0]
		overlapped := false
		for _, b := range boxes {
			if cx >= b.X0-centerPadPt && cx <= b.X1+centerPadPt &&
				cy >= b.Y0-centerPadPt && cy <= b.Y1+centerPadPt {
				overlapped = true
				break
			}
			ix0 := math.Max(wx0, b.X0)
			iy0 := math.Max(wy0, b.Y0)
			ix1 := math.Min(wx1, b.X1)
			iy1 := math.Min(wy1, b.Y1)
			if ix1 > ix0 && iy1 > iy0 {
				inter := (ix1 - ix0) * (iy1 - iy0)
				if inter/wArea >= overlapThreshold {
					overlapped = true
					break
				}
				hits = append(hits, rect{x0: ix0, y0: iy0, x1: ix1, y1: iy1})
			}
		}
		if !overlapped && len(hits) >= 2 {
			if rectUnionArea(hits)/wArea >= overlapThreshold {
				overlapped = true
			}
		}
		if !overlapped {
			kept = append(kept, aw)
		}
	}
	return kept
}

func analyzedWordPageRect(aw analyzedWord, scaleX, scaleY float64) (x0, y0, x1, y1 float64) {
	if aw.inkX1 >= aw.inkX0 && aw.inkY1 >= aw.inkY0 && (aw.inkX1 > 0 || aw.inkY1 > 0) {
		return float64(aw.inkX0) * scaleX,
			float64(aw.inkY0) * scaleY,
			float64(aw.inkX1+1) * scaleX,
			float64(aw.inkY1+1) * scaleY
	}
	return float64(aw.raw.X) * scaleX,
		float64(aw.raw.Y) * scaleY,
		float64(aw.raw.X+aw.raw.W) * scaleX,
		float64(aw.raw.Y+aw.raw.H) * scaleY
}

// rectUnionArea computes the exact union area of axis-aligned rectangles using
// a sweep-line across unique X coordinates.
func rectUnionArea(rects []rect) float64 {
	if len(rects) == 0 {
		return 0
	}
	if len(rects) == 1 {
		return math.Max(0, rects[0].x1-rects[0].x0) * math.Max(0, rects[0].y1-rects[0].y0)
	}
	// Sweep along X over open/close events while a segment tree over the
	// compressed Y coordinates tracks the covered Y length, so the cost is
	// O(n log n) rather than re-merging every rectangle in every X slab
	// (O(n^2 log n)), which a page with thousands of tiny digital text
	// fragments under one OCR word could otherwise turn into a stall.
	type event struct {
		x      float64
		y0, y1 float64
		delta  int
	}
	events := make([]event, 0, len(rects)*2)
	ys := make([]float64, 0, len(rects)*2)
	for _, r := range rects {
		if !(r.x1 > r.x0) || !(r.y1 > r.y0) {
			continue
		}
		events = append(events, event{r.x0, r.y0, r.y1, 1}, event{r.x1, r.y0, r.y1, -1})
		ys = append(ys, r.y0, r.y1)
	}
	if len(events) == 0 {
		return 0
	}
	sort.Float64s(ys)
	uniq := ys[:1]
	for _, y := range ys[1:] {
		if y != uniq[len(uniq)-1] {
			uniq = append(uniq, y)
		}
	}
	ys = uniq
	nSeg := len(ys) - 1
	if nSeg <= 0 {
		return 0
	}
	cnt := make([]int, 4*nSeg)
	cov := make([]float64, 4*nSeg)
	var update func(node, lo, hi, a, b, delta int)
	update = func(node, lo, hi, a, b, delta int) {
		if b <= lo || hi <= a {
			return
		}
		if a <= lo && hi <= b {
			cnt[node] += delta
		} else {
			mid := (lo + hi) / 2
			update(2*node, lo, mid, a, b, delta)
			update(2*node+1, mid, hi, a, b, delta)
		}
		switch {
		case cnt[node] > 0:
			cov[node] = ys[hi] - ys[lo]
		case hi-lo == 1:
			cov[node] = 0
		default:
			cov[node] = cov[2*node] + cov[2*node+1]
		}
	}
	sort.Slice(events, func(i, j int) bool { return events[i].x < events[j].x })
	area := 0.0
	prevX := events[0].x
	for _, ev := range events {
		if dx := ev.x - prevX; dx > 0 {
			area += dx * cov[1]
		}
		prevX = ev.x
		a := sort.SearchFloat64s(ys, ev.y0)
		b := sort.SearchFloat64s(ys, ev.y1)
		update(1, 0, nSeg, a, b, ev.delta)
	}
	return area
}

// canPreserveHybridVectors reports whether a hybrid page's original digital
// coordinate space matches the converted [0, 0, pageW, pageH] page space 1:1
// so its original digital text, fonts, vector art, and annotations can be
// preserved bit-for-bit over the inpainted backdrop.
func canPreserveHybridVectors(info pageClassInfo, rotCorrected int, skewCorrected float64) bool {
	if info.kind != PageHybrid {
		return false
	}
	if rotCorrected != 0 {
		return false
	}
	if math.Abs(skewCorrected) >= 0.35 {
		return false
	}
	if ((info.rotate%360)+360)%360 != 0 {
		return false
	}
	if info.boxes.UserUnit > 1.001 || (info.boxes.UserUnit > 0 && info.boxes.UserUnit < 0.999) {
		return false
	}
	mb := info.boxes.MediaBox.Normalized()
	if math.Abs(mb.LLX) > 0.5 || math.Abs(mb.LLY) > 0.5 {
		return false
	}
	if info.boxes.CropBox != nil {
		cb := info.boxes.CropBox.Normalized()
		if math.Abs(cb.LLX) > 0.5 || math.Abs(cb.LLY) > 0.5 {
			return false
		}
		if mb.Width() > 0 && mb.Height() > 0 {
			if math.Abs(cb.URX-mb.URX) > 1.0 || math.Abs(cb.URY-mb.URY) > 1.0 {
				return false
			}
		}
	}
	return true
}

// emitHybridPreservedPage imports pageIdx via doc.EditPage, strips ONLY the
// top-level scanned raster image drawing operators (Image XObject Do and
// BI..ID..EI inline images) while leaving all original digital text, fonts,
// vector paths, shadings, and annotations completely untouched, and places the
// text-free inpainted backdrop behind them.
//
// If the scan is wrapped inside a Form XObject or any page geometry/content
// constraint prevents safe stripping, emitHybridPreservedPage leaves doc
// unmodified and returns (nil, false, nil) so the caller can fall back to the
// standard composite render path.
func emitHybridPreservedPage(
	doc *Document,
	r *Reader,
	pageIdx int,
	info pageClassInfo,
	inpaintedBackdrop *image.NRGBA,
	backdropJPEG []byte,
	backdropGray *image.Gray,
) (*Page, bool, error) {
	if doc == nil || r == nil || pageIdx < 0 || pageIdx >= r.NumPages() {
		return nil, false, nil
	}
	if len(backdropJPEG) == 0 && backdropGray == nil && inpaintedBackdrop == nil {
		return nil, false, nil
	}

	pi := r.pages[pageIdx]
	if ((pi.rotate%360)+360)%360 != 0 {
		return nil, false, nil
	}
	if pi.userUnit > 1.001 || (pi.userUnit > 0 && pi.userUnit < 0.999) {
		return nil, false, nil
	}
	mb := boxFromArr4(pi.mediaBox)
	if mb.Width() <= 0 || mb.Height() <= 0 || math.Abs(mb.LLX) > 0.5 || math.Abs(mb.LLY) > 0.5 {
		return nil, false, nil
	}
	if pi.cropBox != nil {
		cb := boxFromArr4(*pi.cropBox)
		if math.Abs(cb.LLX) > 0.5 || math.Abs(cb.LLY) > 0.5 ||
			math.Abs(cb.URX-mb.URX) > 1.0 || math.Abs(cb.URY-mb.URY) > 1.0 {
			return nil, false, nil
		}
	}

	// Pre-flight inspection on r BEFORE mutating doc so any fallback leaves
	// doc.pages and doc.editables completely clean.
	origContent, err := r.pageContent(pi.dict)
	if err != nil {
		return nil, false, nil
	}
	resDict, _ := r.resolve(pi.resources).(Dict)
	scanNames, hasInline, safe := inspectHybridContentForStripping(r, origContent, resDict)
	if !safe || (len(scanNames) == 0 && !hasInline) {
		return nil, false, nil
	}

	stripped, strippedCount := stripScannedImageDoOpsWithCount(origContent, resDict, r, scanNames)
	if strippedCount == 0 {
		return nil, false, nil
	}

	// Register the text-free inpainted backdrop image on doc before editing
	// so any image-encoding error returns cleanly without adding a partial page.
	var im *Image
	switch {
	case len(backdropJPEG) > 0:
		im, err = doc.AddImageReader(bytes.NewReader(backdropJPEG))
	case backdropGray != nil:
		im, err = doc.AddImage(backdropGray)
	default:
		im, err = doc.AddImage(inpaintedBackdrop)
	}
	if err != nil {
		return nil, false, err
	}

	return finishHybridPreservedPage(doc, r, pageIdx, info, stripped, scanNames, im)
}

// emitHybridPreservedPageWithImage behaves like emitHybridPreservedPage using
// a backdrop *Image that has already been registered on doc during sliding
// batch processing so raw pixel buffers need not stay resident across batches.
func emitHybridPreservedPageWithImage(
	doc *Document,
	r *Reader,
	pageIdx int,
	info pageClassInfo,
	im *Image,
) (*Page, bool, error) {
	if doc == nil || r == nil || im == nil || pageIdx < 0 || pageIdx >= r.NumPages() {
		return nil, false, nil
	}
	pi := r.pages[pageIdx]
	if ((pi.rotate%360)+360)%360 != 0 {
		return nil, false, nil
	}
	if pi.userUnit > 1.001 || (pi.userUnit > 0 && pi.userUnit < 0.999) {
		return nil, false, nil
	}
	mb := boxFromArr4(pi.mediaBox)
	if mb.Width() <= 0 || mb.Height() <= 0 || math.Abs(mb.LLX) > 0.5 || math.Abs(mb.LLY) > 0.5 {
		return nil, false, nil
	}
	if pi.cropBox != nil {
		cb := boxFromArr4(*pi.cropBox)
		if math.Abs(cb.LLX) > 0.5 || math.Abs(cb.LLY) > 0.5 ||
			math.Abs(cb.URX-mb.URX) > 1.0 || math.Abs(cb.URY-mb.URY) > 1.0 {
			return nil, false, nil
		}
	}
	origContent, err := r.pageContent(pi.dict)
	if err != nil {
		return nil, false, nil
	}
	resDict, _ := r.resolve(pi.resources).(Dict)
	scanNames, hasInline, safe := inspectHybridContentForStripping(r, origContent, resDict)
	if !safe || (len(scanNames) == 0 && !hasInline) {
		return nil, false, nil
	}
	stripped, strippedCount := stripScannedImageDoOpsWithCount(origContent, resDict, r, scanNames)
	if strippedCount == 0 {
		return nil, false, nil
	}
	return finishHybridPreservedPage(doc, r, pageIdx, info, stripped, scanNames, im)
}

func finishHybridPreservedPage(
	doc *Document,
	r *Reader,
	pageIdx int,
	info pageClassInfo,
	stripped []byte,
	scanNames map[Name]bool,
	im *Image,
) (*Page, bool, error) {
	prevPages := len(doc.pages)
	prevEditables := len(doc.editables)
	ep, err := doc.EditPage(r, pageIdx)
	if err != nil {
		return nil, false, err
	}
	rollback := func() {
		doc.pages = doc.pages[:prevPages]
		doc.editables = doc.editables[:prevEditables]
	}

	pageW, pageH := info.pageW, info.pageH
	if pageW <= 0 || pageH <= 0 {
		pageW, pageH = ep.Page.w, ep.Page.h
	}

	// Prepend the text-free inpainted backdrop at the very beginning of the
	// page content stream (behind all original digital text & vector art),
	// and isolate the stripped original stream in closedOff(...) so any
	// unclosed q or global CTM in the original page cannot affect OCR text
	// drawn afterward onto ep.Page.
	backdropDraw := fmt.Sprintf("q %s 0 0 %s 0 0 cm /%s Do Q\n",
		fl(pageW), fl(pageH), ep.Page.resName("I", im.index+1))
	if doc.docLang != "" {
		backdropDraw = "/Artifact BMC\n" + backdropDraw + "EMC\n"
	}

	isolated := closedOff(stripped)
	combined := make([]byte, 0, len(backdropDraw)+len(isolated))
	combined = append(combined, backdropDraw...)
	combined = append(combined, isolated...)

	// Update BOTH ep.targets[0].content and ep.Page.prelude so Document.WriteTo's
	// ep.flush() preserves the stripped+backdrop prelude verbatim.
	ep.targets[0].content = combined
	ep.targets[0].splices = nil
	ep.Page.prelude = combined

	// Avoid MCID collisions if the original hybrid page already carried Tagged
	// PDF marked-content IDs in its preserved stream.
	if maxMCID := maxContentMCID(stripped); maxMCID >= 0 && maxMCID < 100000 {
		ep.Page.nextMCID = maxMCID + 1
	}

	// Remove stripped raster image entries from the page's copied XObject
	// resource sub-dictionary so replaced scans are no longer referenced by
	// this page.
	if xobj, ok := ep.Page.ownResources["XObject"].(Dict); ok {
		for name := range scanNames {
			delete(xobj, name)
		}
	}

	// Carry over clickable URI link annotations and visual markup annotations
	// (EditPage itself copies content and resources but not /Annots).
	if err := copyHybridPageAnnots(doc, r, pageIdx, ep.Page); err != nil {
		rollback()
		return nil, false, err
	}

	applyPreservedPageBoxes(ep.Page, info.boxes, info.rotate)
	return ep.Page, true, nil
}

// inspectHybridContentForStripping performs a read-only safety check over a
// page's top-level content stream. It collects all top-level Image XObject
// names and flags inline images, while rejecting (safe=false) any page that
// draws a Form XObject containing (directly or nested) a raster image so we
// never accidentally delete digital text inside a Form XObject.
func inspectHybridContentForStripping(r *Reader, content []byte, res Dict) (scanNames map[Name]bool, hasInline bool, safe bool) {
	if len(content) == 0 {
		return nil, false, false
	}
	tokens, truncated := tokenizeContentLimited(content)
	if truncated {
		return nil, false, false
	}

	var xobjects Dict
	if res != nil {
		xobjects, _ = resolveIfReader(r, res["XObject"]).(Dict)
	}

	scanNames = make(map[Name]bool)
	var operands []contentToken
	skipTo := 0
	for _, tok := range tokens {
		if tok.start < skipTo {
			continue
		}
		op, isOp := tok.val.(opKeyword)
		if !isOp {
			if len(operands) < 128 {
				operands = append(operands, tok)
			}
			continue
		}
		switch string(op) {
		case "BI":
			hasInline = true
		case "ID":
			hasInline = true
			rr := r
			if rr == nil {
				rr = noPage
			}
			dict := inlineImageDict(rr, operands, res)
			from := tok.end
			if from < len(content) && isWS(content[from]) {
				from++
			}
			_, after := inlineImageData(rr, content, from, dict)
			skipTo = after
		case "Do":
			if len(operands) >= 1 && xobjects != nil {
				if name, ok := operands[len(operands)-1].val.(Name); ok {
					entry := xobjects[name]
					if stm, ok := resolveIfReader(r, entry).(*rawStream); ok {
						switch resolveIfReader(r, stm.dict["Subtype"]) {
						case Name("Image"):
							scanNames[name] = true
						case Name("Form"):
							hasRaster, ok := formContainsRasterImage(r, entry, res, 0, map[Ref]bool{})
							if !ok || hasRaster {
								return nil, false, false
							}
						}
					}
				}
			}
		}
		operands = operands[:0]
	}
	return scanNames, hasInline, true
}

// formContainsRasterImage recursively inspects a Form XObject (up to depth 8,
// cycle-guarded) and reports whether it invokes any Image XObject or inline
// image. ok is false if the form cannot be safely decoded or tokenized.
func formContainsRasterImage(r *Reader, entry any, parentRes any, depth int, seen map[Ref]bool) (hasRaster bool, ok bool) {
	if r == nil || depth > maxClassifyFormDepth {
		return false, false
	}
	if ref, isRef := entry.(Ref); isRef {
		if seen[ref] {
			return false, true
		}
		seen[ref] = true
		defer delete(seen, ref)
	}
	stm, isStream := r.resolve(entry).(*rawStream)
	if !isStream || r.resolve(stm.dict["Subtype"]) != Name("Form") {
		return false, true
	}
	fc, err := r.decodeStream(stm.dict, stm.data)
	if err != nil {
		return false, false
	}
	tokens, truncated := tokenizeContentLimited(fc)
	if truncated {
		return false, false
	}
	formRes := stm.dict["Resources"]
	if formRes == nil {
		formRes = parentRes
	}
	resDict, _ := r.resolve(formRes).(Dict)
	var xobjects Dict
	if resDict != nil {
		xobjects, _ = r.resolve(resDict["XObject"]).(Dict)
	}

	var operands []contentToken
	skipTo := 0
	for _, tok := range tokens {
		if tok.start < skipTo {
			continue
		}
		op, isOp := tok.val.(opKeyword)
		if !isOp {
			if len(operands) < 128 {
				operands = append(operands, tok)
			}
			continue
		}
		switch string(op) {
		case "BI", "ID":
			return true, true
		case "Do":
			if len(operands) >= 1 && xobjects != nil {
				if name, isName := operands[len(operands)-1].val.(Name); isName {
					child := xobjects[name]
					if cstm, isStm := r.resolve(child).(*rawStream); isStm {
						switch r.resolve(cstm.dict["Subtype"]) {
						case Name("Image"):
							return true, true
						case Name("Form"):
							childRaster, childOK := formContainsRasterImage(r, child, formRes, depth+1, seen)
							if !childOK {
								return false, false
							}
							if childRaster {
								return true, true
							}
						}
					}
				}
			}
		}
		operands = operands[:0]
	}
	return false, true
}

// stripScannedImageDoOps removes ONLY Do invocations targeting verified raster
// Image XObjects (matching scanNames when non-nil) and BI..ID..EI inline image
// operators from content. It NEVER removes Form XObject Do invocations, text
// operators (BT..ET), vector paths, or graphics state operators.
func stripScannedImageDoOps(content []byte, res Dict, r *Reader, scanNames map[Name]bool) []byte {
	out, _ := stripScannedImageDoOpsWithCount(content, res, r, scanNames)
	return out
}

func stripScannedImageDoOpsWithCount(content []byte, res Dict, r *Reader, scanNames map[Name]bool) ([]byte, int) {
	if len(content) == 0 {
		return content, 0
	}
	tokens, truncated := tokenizeContentLimited(content)
	if truncated {
		return content, 0
	}

	var xobjects Dict
	if res != nil {
		xobjects, _ = resolveIfReader(r, res["XObject"]).(Dict)
	}

	var (
		splices     []splice
		operands    []contentToken
		inInline    bool
		inlineStart int
		skipTo      int
	)

	for _, tok := range tokens {
		if tok.start < skipTo {
			continue
		}
		op, isOp := tok.val.(opKeyword)
		if !isOp {
			if len(operands) < 128 {
				operands = append(operands, tok)
			}
			continue
		}
		switch string(op) {
		case "BI":
			inInline = true
			inlineStart = tok.start
			operands = operands[:0]
			continue
		case "ID":
			if inInline {
				rr := r
				if rr == nil {
					rr = noPage
				}
				dict := inlineImageDict(rr, operands, res)
				from := tok.end
				if from < len(content) && isWS(content[from]) {
					from++
				}
				_, after := inlineImageData(rr, content, from, dict)
				splices = append(splices, splice{start: inlineStart, end: after})
				skipTo = after
				inInline = false
			}
		case "EI":
			if inInline {
				splices = append(splices, splice{start: inlineStart, end: tok.end})
				inInline = false
			}
		case "Do":
			if len(operands) >= 1 {
				nameTok := operands[len(operands)-1]
				if name, ok := nameTok.val.(Name); ok {
					if shouldStripImageDo(name, res, xobjects, r, scanNames) {
						splices = append(splices, splice{start: nameTok.start, end: tok.end})
					}
				}
			}
		}
		operands = operands[:0]
	}

	if len(splices) == 0 {
		return content, 0
	}
	out, err := applySplices(content, splices)
	if err != nil {
		return content, 0
	}
	return out, len(splices)
}

func shouldStripImageDo(name Name, res, xobjects Dict, r *Reader, scanNames map[Name]bool) bool {
	if res != nil {
		if xobjects == nil {
			return false
		}
		entry, exists := xobjects[name]
		if !exists {
			return false
		}
		stm, ok := resolveIfReader(r, entry).(*rawStream)
		if !ok {
			return false
		}
		if resolveIfReader(r, stm.dict["Subtype"]) != Name("Image") {
			return false
		}
		return scanNames == nil || scanNames[name]
	}
	return scanNames != nil && scanNames[name]
}

func resolveIfReader(r *Reader, v any) any {
	if r == nil {
		return v
	}
	return r.resolve(v)
}

// maxContentMCID returns the largest non-negative /MCID integer declared inside
// BDC property dictionaries in content, or -1 if none are present.
func maxContentMCID(content []byte) int {
	if len(content) == 0 || !bytes.Contains(content, []byte("MCID")) {
		return -1
	}
	tokens, truncated := tokenizeContentLimited(content)
	if truncated {
		return -1
	}
	maxID := -1
	var operands []contentToken
	for _, tok := range tokens {
		op, isOp := tok.val.(opKeyword)
		if !isOp {
			if len(operands) < 16 {
				operands = append(operands, tok)
			}
			continue
		}
		if op == "BDC" && len(operands) >= 2 {
			if props, ok := operands[len(operands)-1].val.(Dict); ok {
				if id, ok := toInt(props["MCID"]); ok && id > maxID {
					maxID = id
				}
			}
		}
		operands = operands[:0]
	}
	return maxID
}

// copyHybridPageAnnots copies clickable URI link annotations and visual markup
// annotations from r's pageIdx onto p as indirect objects, stripping page-bound
// back-references (/P, /Dest, /Popup, /StructParent, /Parent, /IRT) so source
// pages are never dragged into doc.raw.
func copyHybridPageAnnots(doc *Document, r *Reader, pageIdx int, p *Page) error {
	return copyPageMarkupAnnots(doc, r, pageIdx, p, 0, 0, 0)
}

// transformPDFPointCW maps a bottom-left PDF point (x, y) on a page of size
// (srcW, srcH) after rotating the page clockwise by rotDeg (0, 90, 180, 270).
func transformPDFPointCW(x, y float64, rotDeg int, srcW, srcH float64) (float64, float64) {
	switch ((rotDeg % 360) + 360) % 360 {
	case 90:
		// CW 90°: output size is (srcH, srcW).
		return y, srcW - x
	case 180:
		return srcW - x, srcH - y
	case 270:
		// CW 270° (CCW 90°): output size is (srcH, srcW).
		return srcH - y, x
	default:
		return x, y
	}
}

// isSafePreservedURIScheme allowlists only http:, https:, and mailto: URI
// schemes for preserved /Link annotations, blocking javascript:, file:, data:,
// launch:, or control-character payloads.
func isSafePreservedURIScheme(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u.Host != ""
	case "mailto":
		return u.Opaque != "" || u.Path != ""
	default:
		return false
	}
}

// copyPageMarkupAnnots copies clickable URI link annotations and visual markup
// annotations (sticky notes, highlights, underlines, stamps, ink, free text)
// from r's pageIdx onto p. Source EffectiveCropBox offset, UserUnit scaling,
// page /Rotate, and auto-rotation (rotDeg) are composed in order so /Rect and
// /QuadPoints land at exact coordinates in the straightened output page space.
// Dangerous annotation subtypes, /AA triggers, non-Link /A actions, and
// non-http/https/mailto URI schemes are stripped/skipped.
func copyPageMarkupAnnots(doc *Document, r *Reader, pageIdx int, p *Page, rotDeg int, srcW, srcH float64) error {
	if doc == nil || r == nil || p == nil || pageIdx < 0 || pageIdx >= len(r.pages) {
		return nil
	}
	arr, ok := r.resolve(r.pages[pageIdx].dict["Annots"]).(Array)
	if !ok || len(arr) == 0 {
		return nil
	}

	pi := r.pages[pageIdx]
	pageRot := ((pi.rotate % 360) + 360) % 360
	autoRot := ((rotDeg % 360) + 360) % 360

	var cropLLX, cropLLY float64
	uu := 1.0
	var unrotW, unrotH float64
	if pb, err := r.PageBoxes(pageIdx); err == nil {
		vis := pb.EffectiveCropBox()
		cropLLX, cropLLY = vis.LLX, vis.LLY
		if pb.UserUnit > 0 {
			uu = pb.UserUnit
		}
		unrotW = vis.Width() * uu
		unrotH = vis.Height() * uu
	}
	if unrotW <= 0 || unrotH <= 0 {
		if pageRot == 90 || pageRot == 270 {
			unrotW, unrotH = srcH, srcW
		} else {
			unrotW, unrotH = srcW, srcH
		}
	}
	dispW, dispH := unrotW, unrotH
	if pageRot == 90 || pageRot == 270 {
		dispW, dispH = unrotH, unrotW
	}

	hasShift := math.Abs(cropLLX) > 1e-3 || math.Abs(cropLLY) > 1e-3
	hasScale := math.Abs(uu-1.0) > 1e-3
	doTransform := hasShift || hasScale ||
		(pageRot != 0 && unrotW > 0 && unrotH > 0) ||
		(autoRot != 0 && dispW > 0 && dispH > 0)

	transformPt := func(x, y float64) (float64, float64) {
		x = (x - cropLLX) * uu
		y = (y - cropLLY) * uu
		if pageRot != 0 && unrotW > 0 && unrotH > 0 {
			x, y = transformPDFPointCW(x, y, pageRot, unrotW, unrotH)
		}
		if autoRot != 0 && dispW > 0 && dispH > 0 {
			x, y = transformPDFPointCW(x, y, autoRot, dispW, dispH)
		}
		return x, y
	}

	im := &importer{r: r, d: doc, memo: doc.importMemo(r)}
	for _, a := range arr {
		ad, ok := r.resolve(a).(Dict)
		if !ok {
			continue
		}
		sub, _ := r.resolve(ad["Subtype"]).(Name)
		var sanitizedURIAction Dict
		switch sub {
		case Name("Widget"), Name("Popup"),
			Name("Screen"), Name("RichMedia"), Name("FileAttachment"),
			Name("Sound"), Name("Movie"), Name("3D"):
			// Skip AcroForm widgets, popups, and active/embedded media subtypes.
			continue
		case Name("Link"):
			// Preserve only safe external http/https/mailto URI links; skip
			// internal /Dest, /GoTo, /JavaScript, /Launch, and unsafe schemes.
			action, ok := r.resolve(ad["A"]).(Dict)
			if !ok || r.resolve(action["S"]) != Name("URI") {
				continue
			}
			uriRaw, ok := r.resolve(action["URI"]).(String)
			if !ok {
				continue
			}
			uriStr := decodeTextString(uriRaw)
			if !isSafePreservedURIScheme(uriStr) {
				continue
			}
			sanitizedURIAction = Dict{
				"Type": Name("Action"),
				"S":    Name("URI"),
				"URI":  String(append([]byte(nil), uriRaw...)),
			}
			if isMap, ok := r.resolve(action["IsMap"]).(bool); ok {
				sanitizedURIAction["IsMap"] = isMap
			}
		}
		copied := make(Dict, len(ad))
		for k, v := range ad {
			switch k {
			case "P", "Dest", "StructParent", "Popup", "Parent", "IRT", "AA":
				continue
			case "A":
				if sub != Name("Link") {
					continue
				}
				copied["A"] = sanitizedURIAction
				continue
			}
			// Drop pre-rendered /AP appearance streams when transforming coordinates
			// so viewers regenerate aligned appearances from the transformed /Rect.
			if doTransform && k == "AP" {
				continue
			}
			cp, err := im.copy(v, 0)
			if err != nil {
				return err
			}
			copied[k] = cp
		}
		if doTransform {
			if rectArr, ok := copied["Rect"].(Array); ok && len(rectArr) == 4 {
				x0, ok0 := toFloat(rectArr[0])
				y0, ok1 := toFloat(rectArr[1])
				x1, ok2 := toFloat(rectArr[2])
				y1, ok3 := toFloat(rectArr[3])
				if ok0 && ok1 && ok2 && ok3 {
					nx0, ny0 := transformPt(x0, y0)
					nx1, ny1 := transformPt(x1, y1)
					if nx0 > nx1 {
						nx0, nx1 = nx1, nx0
					}
					if ny0 > ny1 {
						ny0, ny1 = ny1, ny0
					}
					copied["Rect"] = Array{nx0, ny0, nx1, ny1}
				}
			}
			if qpArr, ok := copied["QuadPoints"].(Array); ok && len(qpArr) >= 8 && len(qpArr)%2 == 0 {
				newQP := make(Array, len(qpArr))
				allOK := true
				for qi := 0; qi < len(qpArr); qi += 2 {
					px, okX := toFloat(qpArr[qi])
					py, okY := toFloat(qpArr[qi+1])
					if !okX || !okY {
						allOK = false
						break
					}
					nx, ny := transformPt(px, py)
					newQP[qi] = nx
					newQP[qi+1] = ny
				}
				if allOK {
					copied["QuadPoints"] = newQP
				}
			}
		}
		rr := rawRef(len(doc.raw))
		doc.raw = append(doc.raw, copied)
		p.rawAnnots = append(p.rawAnnots, rr)
	}
	return nil
}

// remapPageLabels preserves source PDF page label styles across PageRange
// selections and SplitSpreads expansions by resolving each output page's
// effective label scheme and coalescing consecutive runs.
func remapPageLabels(r *Reader, outSrcPages []int, outSpreadHalf []int) []PageLabelRange {
	if r == nil || len(outSrcPages) == 0 {
		return nil
	}
	srcLabels := r.PageLabels()
	if len(srcLabels) == 0 {
		return nil
	}
	// Fast path when all source pages are preserved 1:1 with no split spreads.
	if len(outSrcPages) == len(r.pages) {
		same := true
		for i, sp := range outSrcPages {
			if sp != i || (i < len(outSpreadHalf) && outSpreadHalf[i] != 0) {
				same = false
				break
			}
		}
		if same {
			return srcLabels
		}
	}

	resolveSrc := func(srcIdx int) (PageLabelStyle, string, int) {
		at := -1
		for i, rg := range srcLabels {
			if rg.From <= srcIdx {
				at = i
			} else {
				break
			}
		}
		if at < 0 {
			return LabelDecimal, "", srcIdx + 1
		}
		rg := srcLabels[at]
		start := rg.Start
		if start <= 0 {
			start = 1
		}
		return rg.Style, rg.Prefix, start + (srcIdx - rg.From)
	}

	var out []PageLabelRange
	for outIdx, srcIdx := range outSrcPages {
		half := 0
		if outIdx < len(outSpreadHalf) {
			half = outSpreadHalf[outIdx]
		}
		var style PageLabelStyle
		var prefix string
		var num int
		if half == 1 || half == 2 {
			lbl := r.PageLabel(srcIdx)
			suffix := "L"
			if half == 2 {
				suffix = "R"
			}
			style = LabelNone
			prefix = lbl + suffix
			num = 1
		} else {
			style, prefix, num = resolveSrc(srcIdx)
		}

		if len(out) > 0 {
			prev := &out[len(out)-1]
			expectedNum := prev.Start + (outIdx - prev.From)
			if prev.Style == style && prev.Prefix == prefix && (style == LabelNone || num == expectedNum) {
				continue
			}
		}
		out = append(out, PageLabelRange{
			From:   outIdx,
			Style:  style,
			Prefix: prefix,
			Start:  num,
		})
	}
	return out
}

// parsePageRanges parses a 1-based page selection specification such as
// "1", "1-5", "1,3,5-8", "-3" (pages 1..3), or "10-" (pages 10..totalPages)
// into deduplicated, ascending 0-based page indices.
//
// An empty or whitespace-only spec selects all pages [0..totalPages-1].
func parsePageRanges(spec string, totalPages int) ([]int, error) {
	if totalPages < 0 {
		return nil, fmt.Errorf("gopdf: invalid total page count %d", totalPages)
	}
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		out := make([]int, totalPages)
		for i := 0; i < totalPages; i++ {
			out[i] = i
		}
		return out, nil
	}
	if totalPages == 0 {
		return nil, fmt.Errorf("gopdf: page range %q invalid for empty document", spec)
	}

	selected := make(map[int]struct{})
	for _, rawPart := range strings.Split(trimmed, ",") {
		part := strings.TrimSpace(rawPart)
		if part == "" {
			return nil, fmt.Errorf("gopdf: invalid page range %q: empty segment", spec)
		}
		if !strings.Contains(part, "-") {
			n, err := parseStrictPageNumber(part, totalPages)
			if err != nil {
				return nil, fmt.Errorf("gopdf: invalid page range %q: %w", spec, err)
			}
			selected[n-1] = struct{}{}
			continue
		}

		loStr, hiStr, _ := strings.Cut(part, "-")
		loStr = strings.TrimSpace(loStr)
		hiStr = strings.TrimSpace(hiStr)
		if strings.Contains(hiStr, "-") || (loStr == "" && hiStr == "") {
			return nil, fmt.Errorf("gopdf: invalid page range %q: malformed range %q", spec, part)
		}

		start := 1
		if loStr != "" {
			n, err := parseStrictPageNumber(loStr, totalPages)
			if err != nil {
				return nil, fmt.Errorf("gopdf: invalid page range %q: %w", spec, err)
			}
			start = n
		}
		end := totalPages
		if hiStr != "" {
			n, err := parseStrictPageNumber(hiStr, totalPages)
			if err != nil {
				return nil, fmt.Errorf("gopdf: invalid page range %q: %w", spec, err)
			}
			end = n
		}
		if start > end {
			return nil, fmt.Errorf("gopdf: invalid page range %q: reversed range %q (%d > %d)", spec, part, start, end)
		}
		for p := start; p <= end; p++ {
			selected[p-1] = struct{}{}
		}
	}

	out := make([]int, 0, len(selected))
	for idx := range selected {
		out = append(out, idx)
	}
	sort.Ints(out)
	return out, nil
}

func parseStrictPageNumber(s string, totalPages int) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty page number")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("invalid page number %q", s)
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid page number %q", s)
	}
	if n < 1 || n > totalPages {
		return 0, fmt.Errorf("page %d out of range (1..%d)", n, totalPages)
	}
	return n, nil
}

// safeRecoverError executes fn and converts any unexpected panic into a
// structured Go error so resilient/BestEffort page conversion never crashes a
// batch.
func safeRecoverError(what string, fn func() error) (err error) {
	if fn == nil {
		return nil
	}
	defer func() {
		if rec := recover(); rec != nil {
			prefix := "gopdf"
			if what != "" {
				prefix = "gopdf: " + what
			}
			if recErr, ok := rec.(error); ok {
				err = fmt.Errorf("%s: panic: %w", prefix, recErr)
			} else {
				err = fmt.Errorf("%s: panic: %v", prefix, rec)
			}
		}
	}()
	return fn()
}
