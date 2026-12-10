package gopdf

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

// ============================================================================
// 5. Interactive Forms Polish (Multiline Textareas, Dropdown/Choice Fields,
//    Format Hints & PDF/UA Tooltips, Column-Aware Tab Order, AcroForm Emission)
// ============================================================================

// advancedFormFieldOptions returns any parsed dropdown/choice options stored
// directly on ff (or nil when none are known).
func advancedFormFieldOptions(ff detectedFormField) []string {
	if len(ff.options) > 0 {
		return append([]string(nil), ff.options...)
	}
	return nil
}

// advancedFormFieldFormatHint returns any inferred format hint (such as
// "date:MM/DD/YYYY", "date:YYYY-MM-DD", "currency", "number", "phone",
// "email", or "postal") stored directly on ff or inferred from ff.name.
func advancedFormFieldFormatHint(ff detectedFormField) string {
	if ff.formatHint != "" {
		return ff.formatHint
	}
	return inferFormFieldFormatHint(ff.name, "")
}

// detectAdvancedFormFields detects rich interactive form controls beyond basic
// single-line inputs and checkboxes:
//   - Multi-line textareas: tall empty bordered rectangular boxes
//     (height >= 44pt, width >= 120pt, interior > 92% paper) emitted with
//     kind "textarea".
//   - Dropdown/choice fields: bordered boxes carrying a right-edge downward
//     chevron/triangle glyph OR boxes/underlines adjacent to slash/pipe option
//     lists such as "(Yes / No / N/A)" or "[Low | Medium | High]", emitted with
//     kind "choice" and parsed options recorded for AcroForm emission.
//   - Format hints: infers FormatHint ("date:MM/DD/YYYY", "date:YYYY-MM-DD",
//     "currency", "number", "phone", "email", "postal") from nearby label and
//     placeholder text for both newly detected and existing fields to enrich
//     PDF/UA /TU tooltips.
func detectAdvancedFormFields(img *image.NRGBA, lines []convLine, sl *structuralLines, existing []detectedFormField, scaleX, scaleY, pageW, pageH float64) []detectedFormField {
	bg := [3]uint8{255, 255, 255}
	if img != nil && img.Bounds().Dx() > 0 && img.Bounds().Dy() > 0 {
		bg = estimatePaperBackground(img)
		if scaleX <= 0 && pageW > 0 {
			scaleX = pageW / float64(img.Bounds().Dx())
		}
		if scaleY <= 0 && pageH > 0 {
			scaleY = pageH / float64(img.Bounds().Dy())
		}
		if sl == nil {
			sl = detectStructuralLines(img, bg)
		}
	}
	if sl != nil && sl.w > 0 && sl.h > 0 {
		if scaleX <= 0 && pageW > 0 {
			scaleX = pageW / float64(sl.w)
		}
		if scaleY <= 0 && pageH > 0 {
			scaleY = pageH / float64(sl.h)
		}
	}
	if scaleX <= 0 {
		scaleX = 1
	}
	if scaleY <= 0 {
		scaleY = 1
	}

	usedNames := make(map[string]int, len(existing)+16)
	for _, f := range existing {
		if f.name != "" {
			usedNames[f.name]++
			if f.kind == "radio" {
				if idx := strings.IndexByte(f.name, ':'); idx > 0 {
					usedNames[f.name[:idx]]++
				}
			}
		}
	}
	superseded := make([]bool, len(existing))
	releaseUpgradedTextNames := func(x, y, w, h float64) {
		for i, f := range existing {
			if superseded[i] || f.kind != "text" {
				continue
			}
			if rectsSubstantiallyOverlap(x, y, w, h, f.x, f.y, f.w, f.h) {
				superseded[i] = true
				if f.name != "" && usedNames[f.name] > 0 {
					usedNames[f.name]--
				}
			}
		}
	}
	uniqueName := func(base, fallback string) string {
		s := sanitizeFieldName(base)
		if s == "" {
			s = fallback
		}
		cand := s
		for suffix := 2; usedNames[cand] > 0; suffix++ {
			cand = fmt.Sprintf("%s_%d", s, suffix)
		}
		usedNames[cand]++
		return cand
	}

	var out []detectedFormField
	overlapsExistingKind := func(x, y, w, h float64, allowUpgradeText bool) bool {
		for _, f := range existing {
			if rectsSubstantiallyOverlap(x, y, w, h, f.x, f.y, f.w, f.h) {
				if allowUpgradeText && f.kind == "text" {
					continue
				}
				return true
			}
		}
		for _, f := range out {
			if rectsSubstantiallyOverlap(x, y, w, h, f.x, f.y, f.w, f.h) {
				return true
			}
		}
		return false
	}

	// Precompute plain text and Y-ranges for every OCR line.
	type lineInfo struct {
		line       convLine
		text       string
		y0, y1     float64
		midY       float64
		parsedOpts []string
	}
	lInfos := make([]lineInfo, len(lines))
	for i, l := range lines {
		txt := linePlainText(l)
		y0, y1 := lineYRange(l)
		lInfos[i] = lineInfo{
			line:       l,
			text:       txt,
			y0:         y0,
			y1:         y1,
			midY:       0.5 * (y0 + y1),
			parsedOpts: parseChoiceOptionsFromText(txt),
		}
	}

	findNearbyLabelAndOptions := func(x0, y0, x1, y1 float64) (label string, placeholder string, options []string) {
		midY := 0.5 * (y0 + y1)
		bestLabelDist := math.Inf(1)
		bestOptDist := math.Inf(1)
		var placeholderParts []string

		for _, li := range lInfos {
			if li.text == "" {
				continue
			}
			// Text strictly inside the box is placeholder/hint text.
			cx := 0.5 * (li.line.x0Pt + li.line.x1Pt)
			if cx > x0+2 && cx < x1-2 && li.midY > y0+1 && li.midY < y1-1 {
				placeholderParts = append(placeholderParts, li.text)
				if len(li.parsedOpts) >= 2 && 0 < bestOptDist {
					bestOptDist = 0
					options = li.parsedOpts
				}
				continue
			}

			// 1. Immediately to the left on the same row.
			if math.Abs(li.midY-midY) <= math.Max(14.0, (y1-y0)*0.55) && li.line.x1Pt <= x0+10 && x0-li.line.x1Pt <= 120 {
				d := math.Max(0, x0-li.line.x1Pt)
				if d < bestLabelDist {
					bestLabelDist = d
					label = li.text
				}
				if len(li.parsedOpts) >= 2 && d < bestOptDist {
					bestOptDist = d
					options = li.parsedOpts
				}
			}

			// 2. Immediately above the box (aligned horizontally).
			if li.y1 <= y0+6 && y0-li.y1 <= 26 && li.line.x0Pt <= x1+10 && li.line.x1Pt >= x0-12 {
				d := math.Max(0, y0-li.y1) + 4 // slight preference for same-row left label when tied
				if d < bestLabelDist {
					bestLabelDist = d
					label = li.text
				}
				if len(li.parsedOpts) >= 2 && d < bestOptDist {
					bestOptDist = d
					options = li.parsedOpts
				}
			}

			// 3. Immediately to the right on the same row (common for "(Yes / No / N/A)" hints).
			if len(li.parsedOpts) >= 2 && math.Abs(li.midY-midY) <= math.Max(14.0, (y1-y0)*0.55) &&
				li.line.x0Pt >= x1-6 && li.line.x0Pt-x1 <= 48 {
				d := math.Max(0, li.line.x0Pt-x1) + 2
				if d < bestOptDist {
					bestOptDist = d
					options = li.parsedOpts
				}
			}

			// 4. Immediately below the box (within 18pt) for option hints.
			if len(li.parsedOpts) >= 2 && li.y0 >= y1-4 && li.y0-y1 <= 18 &&
				li.line.x0Pt <= x1+10 && li.line.x1Pt >= x0-12 {
				d := math.Max(0, li.y0-y1) + 8
				if d < bestOptDist {
					bestOptDist = d
					options = li.parsedOpts
				}
			}
		}
		placeholder = strings.Join(placeholderParts, " ")
		return label, placeholder, options
	}

	hasSubstantialInteriorText := func(x0, y0, x1, y1 float64) bool {
		words := 0
		chars := 0
		for _, li := range lInfos {
			cx := 0.5 * (li.line.x0Pt + li.line.x1Pt)
			if cx > x0+3 && cx < x1-3 && li.midY > y0+2 && li.midY < y1-2 {
				t := strings.TrimSpace(li.text)
				if t == "" {
					continue
				}
				// Ignore lone chevron/arrow glyphs read by OCR as "v" or "V".
				if len([]rune(t)) == 1 && (t == "v" || t == "V" || t == "▾" || t == "▼" || t == "⌄") {
					continue
				}
				words += len(strings.Fields(t))
				chars += len([]rune(t))
			}
		}
		return words >= 4 || chars >= 24
	}

	// Enrich format hints directly on existing text/textarea/choice fields so
	// downstream tooltip emission and checkpoint serialization preserve them.
	for i := range existing {
		ef := &existing[i]
		if ef.kind != "text" && ef.kind != "textarea" && ef.kind != "choice" {
			continue
		}
		lbl, ph, _ := findNearbyLabelAndOptions(ef.x, ef.y, ef.x+ef.w, ef.y+ef.h)
		hint := inferFormFieldFormatHint(lbl+" "+ef.name, ph)
		if hint != "" {
			ef.formatHint = hint
		}
	}

	// 1. Inspect closed rectangular boxes formed by structural H + V lines.
	if sl != nil && len(sl.hLines) >= 2 && len(sl.vLines) >= 2 {
		tolPx := max(6, min(12, int(math.Ceil(4.0/math.Min(scaleX, scaleY)))))

		type closedBox struct {
			x0Px, y0Px, x1Px, y1Px int
			x0, y0, x1, y1         float64
		}
		var boxes []closedBox

		for i := 0; i < len(sl.hLines); i++ {
			top := sl.hLines[i]
			for j := i + 1; j < len(sl.hLines); j++ {
				bot := sl.hLines[j]
				if bot.y0 <= top.y1 {
					continue
				}
				if absInt(top.x0-bot.x0) > tolPx || absInt(top.x1-bot.x1) > tolPx {
					continue
				}
				bx0Px := min(top.x0, bot.x0)
				bx1Px := max(top.x1, bot.x1)
				by0Px := top.y0
				by1Px := bot.y1
				hasL, hasR := false, false
				for _, vl := range sl.vLines {
					if vl.y0 <= top.y0+tolPx && vl.y1 >= bot.y1-tolPx {
						if absInt(vl.x0-bx0Px) <= tolPx {
							hasL = true
						}
						if absInt(vl.x1-bx1Px) <= tolPx {
							hasR = true
						}
					}
				}
				if !hasL || !hasR {
					continue
				}
				// Reject multi-cell tables or outer frames divided internally by
				// full-spanning interior horizontal or vertical rules.
				if boxHasInteriorDividingRule(sl, bx0Px, by0Px, bx1Px, by1Px, tolPx) {
					continue
				}
				boxes = append(boxes, closedBox{
					x0Px: bx0Px, y0Px: by0Px, x1Px: bx1Px, y1Px: by1Px,
					x0: float64(bx0Px) * scaleX,
					y0: float64(by0Px) * scaleY,
					x1: float64(bx1Px) * scaleX,
					y1: float64(by1Px) * scaleY,
				})
			}
		}

		// Sort smaller boxes first so inner boxes are evaluated before any enclosing
		// container box.
		sort.SliceStable(boxes, func(i, j int) bool {
			ai := (boxes[i].x1 - boxes[i].x0) * (boxes[i].y1 - boxes[i].y0)
			aj := (boxes[j].x1 - boxes[j].x0) * (boxes[j].y1 - boxes[j].y0)
			return ai < aj
		})

		for _, bx := range boxes {
			wPt := bx.x1 - bx.x0
			hPt := bx.y1 - bx.y0
			if pageW > 0 && wPt >= pageW*0.95 {
				continue
			}
			if pageH > 0 && hPt >= pageH*0.88 {
				continue
			}

			// 1a. Multi-line textarea: tall empty bordered box
			// (height >= 44pt, width >= 120pt, interior > 92% paper).
			if hPt >= 44.0 && wPt >= 120.0 {
				if overlapsExistingKind(bx.x0, bx.y0, wPt, hPt, false) {
					continue
				}
				if hasSubstantialInteriorText(bx.x0, bx.y0, bx.x1, bx.y1) {
					continue
				}
				paperFrac := 1.0
				if img != nil {
					paperFrac = measureBoxInteriorPaperFraction(img, bx.x0Px, bx.y0Px, bx.x1Px, bx.y1Px, bg)
				}
				if paperFrac <= 0.92 {
					continue
				}
				label, placeholder, _ := findNearbyLabelAndOptions(bx.x0, bx.y0, bx.x1, bx.y1)
				cleanLbl := stripOptionListSuffix(label)
				name := uniqueName(cleanLbl, "textarea")
				hint := inferFormFieldFormatHint(label, placeholder)
				ff := detectedFormField{
					name:       name,
					kind:       "textarea",
					x:          bx.x0 + 2,
					y:          bx.y0 + 2,
					w:          wPt - 4,
					h:          hPt - 4,
					formatHint: hint,
				}
				out = append(out, ff)
				continue
			}

			// 1b. Dropdown / choice box: single-line bordered box with a right-edge
			// downward chevron/triangle glyph OR an adjacent slash/pipe option list.
			if wPt >= 40.0 && hPt >= 12.0 && hPt <= 44.0 {
				hasChevron := img != nil && wPt >= 48.0 && boxHasRightEdgeChevron(img, bx.x0Px, bx.y0Px, bx.x1Px, bx.y1Px, scaleX, bg)
				label, placeholder, opts := findNearbyLabelAndOptions(bx.x0, bx.y0, bx.x1, bx.y1)
				if !hasChevron && len(opts) < 2 {
					continue
				}
				if overlapsExistingKind(bx.x0, bx.y0, wPt, hPt, true) {
					continue
				}
				if !hasChevron && hasSubstantialInteriorText(bx.x0, bx.y0, bx.x1, bx.y1) {
					continue
				}
				releaseUpgradedTextNames(bx.x0, bx.y0, wPt, hPt)
				cleanLbl := stripOptionListSuffix(label)
				name := uniqueName(cleanLbl, "choice")
				hint := inferFormFieldFormatHint(label, placeholder)
				ff := detectedFormField{
					name:       name,
					kind:       "choice",
					x:          bx.x0 + 2,
					y:          bx.y0 + 1,
					w:          wPt - 4,
					h:          hPt - 2,
					options:    append([]string(nil), opts...),
					formatHint: hint,
				}
				out = append(out, ff)
			}
		}
	}

	// 2. Horizontal fill-in underlines accompanied by an adjacent option list
	// such as "Status (Yes / No / N/A): _______________" or
	// "Priority: ____________ [Low | Medium | High]".
	if sl != nil {
		for _, hl := range sl.hLines {
			x0 := float64(hl.x0) * scaleX
			x1 := float64(hl.x1) * scaleX
			yLine := float64(hl.y0) * scaleY
			wPt := x1 - x0
			if wPt < 40 || (pageW > 0 && wPt > pageW*0.78) || yLine < 18 || (pageH > 0 && yLine > pageH-6) {
				continue
			}
			const fieldH = 16.0
			y0 := yLine - fieldH
			label, placeholder, opts := findNearbyLabelAndOptions(x0, y0, x1, yLine)
			if len(opts) < 2 {
				continue
			}
			if overlapsExistingKind(x0, y0, wPt, fieldH, true) || hasSubstantialInteriorText(x0, y0, x1, yLine-1) {
				continue
			}
			releaseUpgradedTextNames(x0, y0, wPt, fieldH)
			cleanLbl := stripOptionListSuffix(label)
			name := uniqueName(cleanLbl, "choice")
			hint := inferFormFieldFormatHint(label, placeholder)
			ff := detectedFormField{
				name:       name,
				kind:       "choice",
				x:          x0,
				y:          y0,
				w:          wPt,
				h:          fieldH,
				options:    append([]string(nil), opts...),
				formatHint: hint,
			}
			out = append(out, ff)
		}
	}

	// 3. Fallback for OCR'd textual underscore runs with an inline option list
	// (e.g. "Priority [Low | Medium | High]: ________").
	for _, li := range lInfos {
		if len(li.parsedOpts) < 2 {
			continue
		}
		idx := strings.Index(li.text, "____")
		if idx < 0 {
			continue
		}
		totalLen := float64(len(li.text))
		if totalLen < 1 {
			continue
		}
		frac := float64(idx) / totalLen
		lineW := li.line.x1Pt - li.line.x0Pt
		fx := li.line.x0Pt + frac*lineW
		fw := (1.0 - frac) * lineW
		fh := math.Max(14.0, li.y1-li.y0+2)
		fy := math.Max(0, li.y1-fh)
		if fw < 36 || overlapsExistingKind(fx, fy, fw, fh, true) {
			continue
		}
		releaseUpgradedTextNames(fx, fy, fw, fh)
		prefix := li.text[:idx]
		cleanLbl := stripOptionListSuffix(prefix)
		name := uniqueName(cleanLbl, "choice")
		hint := inferFormFieldFormatHint(prefix, "")
		ff := detectedFormField{
			name:       name,
			kind:       "choice",
			x:          fx,
			y:          fy,
			w:          fw,
			h:          fh,
			options:    append([]string(nil), li.parsedOpts...),
			formatHint: hint,
		}
		out = append(out, ff)
	}

	return out
}

// mergeAdvancedFormFields merges newly detected advanced fields (textareas and
// choice dropdowns) with existing fields, removing any existing "text" field
// that was upgraded in place to an overlapping "choice" field so duplicate
// stacked widgets are never emitted.
func mergeAdvancedFormFields(existing, adv []detectedFormField) []detectedFormField {
	if len(adv) == 0 {
		return existing
	}
	out := make([]detectedFormField, 0, len(existing)+len(adv))
	for _, ef := range existing {
		if ef.kind == "text" {
			upgraded := false
			for _, af := range adv {
				if af.kind == "choice" && rectsSubstantiallyOverlap(af.x, af.y, af.w, af.h, ef.x, ef.y, ef.w, ef.h) {
					upgraded = true
					break
				}
			}
			if upgraded {
				continue
			}
		}
		out = append(out, ef)
	}
	out = append(out, adv...)
	return out
}

func boxHasInteriorDividingRule(sl *structuralLines, x0, y0, x1, y1, tolPx int) bool {
	if sl == nil {
		return false
	}
	bw := x1 - x0
	bh := y1 - y0
	if bw <= 2*tolPx || bh <= 2*tolPx {
		return false
	}
	for _, hl := range sl.hLines {
		ym := (hl.y0 + hl.y1) / 2
		if ym <= y0+tolPx || ym >= y1-tolPx {
			continue
		}
		ov := min(hl.x1, x1) - max(hl.x0, x0)
		if ov*10 >= bw*6 {
			return true
		}
	}
	for _, vl := range sl.vLines {
		xm := (vl.x0 + vl.x1) / 2
		if xm <= x0+tolPx || xm >= x1-tolPx {
			continue
		}
		// Allow a narrow right-edge dropdown arrow button divider (within the
		// rightmost 25% of a single-line box) without treating it as a table!
		if xm >= x1-max(bh+tolPx, bw/4) && bh <= 140 {
			continue
		}
		ov := min(vl.y1, y1) - max(vl.y0, y0)
		if ov*10 >= bh*6 {
			return true
		}
	}
	return false
}

func measureBoxInteriorPaperFraction(img *image.NRGBA, x0, y0, x1, y1 int, bg [3]uint8) float64 {
	if img == nil {
		return 0
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	padX := max(3, min(8, (x1-x0)/16))
	padY := max(3, min(8, (y1-y0)/12))
	ix0 := max(0, x0+padX)
	iy0 := max(0, y0+padY)
	ix1 := min(w-1, x1-padX)
	iy1 := min(h-1, y1-padY)
	if ix1 <= ix0 || iy1 <= iy0 {
		return 0
	}

	const paperDistSq = 34 * 34
	paper, total := 0, 0
	pix := img.Pix
	stride := img.Stride
	minXOff := b.Min.X - img.Rect.Min.X
	minYOff := b.Min.Y - img.Rect.Min.Y

	for y := iy0; y <= iy1; y++ {
		rowOff := (minYOff + y) * stride
		for x := ix0; x <= ix1; x++ {
			o := rowOff + (minXOff+x)*4
			total++
			if colorDistSq(pix[o], pix[o+1], pix[o+2], bg[0], bg[1], bg[2]) < paperDistSq {
				paper++
			}
		}
	}
	if total == 0 {
		return 0
	}
	return float64(paper) / float64(total)
}

// boxHasRightEdgeChevron inspects the right-edge interior of a bordered form
// box to detect a downward-pointing chevron (⌄ / v) or filled triangle (▼ / ▾)
// dropdown indicator while ensuring the main left interior is clean.
func boxHasRightEdgeChevron(img *image.NRGBA, x0, y0, x1, y1 int, scaleX float64, bg [3]uint8) bool {
	if img == nil {
		return false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	bw := x1 - x0 + 1
	bh := y1 - y0 + 1
	if bw < 24 || bh < 10 {
		return false
	}

	// Inset past border strokes.
	borderPad := max(2, min(6, bh/6))
	ix0 := max(0, x0+borderPad)
	iy0 := max(0, y0+borderPad)
	ix1 := min(w-1, x1-borderPad)
	iy1 := min(h-1, y1-borderPad)
	ih := iy1 - iy0 + 1
	iw := ix1 - ix0 + 1
	if iw < 16 || ih < 6 {
		return false
	}

	// Right-edge dropdown indicator zone width (~height to 1.5*height, capped at 1/3 box width).
	zoneW := max(ih, int(math.Round(16.0/math.Max(scaleX, 1e-4))))
	if zoneW > iw/3 {
		zoneW = iw / 3
	}
	if zoneW < 8 {
		return false
	}
	zx0 := ix1 - zoneW + 1
	zx1 := ix1

	pix := img.Pix
	stride := img.Stride
	minXOff := b.Min.X - img.Rect.Min.X
	minYOff := b.Min.Y - img.Rect.Min.Y

	// Verify the main left interior is predominantly clean paper (> 78%), so
	// dense graphics or filled banners are not misread as dropdowns.
	mainPaper, mainTot := 0, 0
	for y := iy0; y <= iy1; y++ {
		rowOff := (minYOff + y) * stride
		for x := ix0; x < zx0; x++ {
			o := rowOff + (minXOff+x)*4
			mainTot++
			if colorDistSq(pix[o], pix[o+1], pix[o+2], bg[0], bg[1], bg[2]) < 36*36 {
				mainPaper++
			}
		}
	}
	if mainTot > 0 && float64(mainPaper)/float64(mainTot) < 0.78 {
		return false
	}

	// Sample local background inside the right-edge button zone (handles both
	// white and lightly shaded dropdown buttons).
	var zR, zG, zB []uint8
	for y := iy0; y <= iy1; y++ {
		rowOff := (minYOff + y) * stride
		for x := zx0; x <= zx1; x++ {
			o := rowOff + (minXOff+x)*4
			zR = append(zR, pix[o])
			zG = append(zG, pix[o+1])
			zB = append(zB, pix[o+2])
		}
	}
	zoneBg := [3]uint8{percentileU8(zR, 0.75), percentileU8(zG, 0.75), percentileU8(zB, 0.75)}
	isZoneInk := func(x, y int) bool {
		o := (minYOff+y)*stride + (minXOff+x)*4
		return colorDistSq(pix[o], pix[o+1], pix[o+2], zoneBg[0], zoneBg[1], zoneBg[2]) >= 36*36
	}

	// Skip past any vertical divider bar separating the text box from the arrow button.
	for x := zx0; x <= zx1-4; x++ {
		colHits := 0
		for y := iy0; y <= iy1; y++ {
			if isZoneInk(x, y) {
				colHits++
			}
		}
		if colHits*10 >= ih*7 {
			zx0 = x + 1
		} else if zx0 > ix1-zoneW+1 {
			break
		}
	}
	if zx1-zx0+1 < 5 {
		return false
	}

	// Locate ink bounding box strictly inside [zx0..zx1, iy0..iy1].
	cx0, cy0 := zx1+1, iy1+1
	cx1, cy1 := zx0-1, iy0-1
	inkCount := 0
	for y := iy0; y <= iy1; y++ {
		for x := zx0; x <= zx1; x++ {
			if isZoneInk(x, y) {
				inkCount++
				if x < cx0 {
					cx0 = x
				}
				if x > cx1 {
					cx1 = x
				}
				if y < cy0 {
					cy0 = y
				}
				if y > cy1 {
					cy1 = y
				}
			}
		}
	}
	if inkCount < 6 || cx1 < cx0 || cy1 < cy0 {
		return false
	}
	cw := cx1 - cx0 + 1
	ch := cy1 - cy0 + 1
	if cw < 4 || ch < 3 || ch > int(math.Ceil(0.85*float64(ih))) {
		return false
	}
	aspect := float64(cw) / float64(ch)
	if aspect < 0.65 || aspect > 3.5 {
		return false
	}

	// Check vertical centering inside the box.
	glyphMidY := 0.5 * float64(cy0+cy1)
	boxMidY := 0.5 * float64(iy0+iy1)
	if math.Abs(glyphMidY-boxMidY) > 0.35*float64(ih) {
		return false
	}

	// Measure per-row horizontal ink span from top (cy0) to bottom (cy1).
	rowSpan := make([]int, ch)
	rowMid := make([]float64, ch)
	for dy := 0; dy < ch; dy++ {
		y := cy0 + dy
		rMin, rMax := cx1+1, cx0-1
		for x := cx0; x <= cx1; x++ {
			if isZoneInk(x, y) {
				if x < rMin {
					rMin = x
				}
				if x > rMax {
					rMax = x
				}
			}
		}
		if rMax >= rMin {
			rowSpan[dy] = rMax - rMin + 1
			rowMid[dy] = 0.5 * float64(rMin+rMax)
		}
	}

	// Top third must be wide; bottom apex must taper sharply and sit centered.
	topEnd := max(1, ch/3)
	topSpan := 0
	topMid := 0.5 * float64(cx0+cx1)
	for dy := 0; dy < topEnd; dy++ {
		if rowSpan[dy] > topSpan {
			topSpan = rowSpan[dy]
			topMid = rowMid[dy]
		}
	}
	botSpan := rowSpan[ch-1]
	botMid := rowMid[ch-1]
	if ch >= 6 && rowSpan[ch-2] > 0 && rowSpan[ch-2] < botSpan {
		botSpan = rowSpan[ch-2]
		botMid = rowMid[ch-2]
	}

	if topSpan < max(4, int(math.Floor(0.75*float64(cw)))) {
		return false
	}
	if botSpan <= 0 || botSpan > max(2, int(math.Ceil(0.50*float64(topSpan)))) || botSpan > topSpan-2 {
		return false
	}
	if math.Abs(botMid-topMid) > math.Max(2.0, 0.28*float64(cw)) {
		return false
	}

	// Confirm predominantly downward-tapering profile (rejects squares, upward
	// arrows, and sideways arrows).
	nonInc := 0
	transitions := 0
	for dy := 0; dy+1 < ch; dy++ {
		if rowSpan[dy] == 0 || rowSpan[dy+1] == 0 {
			continue
		}
		transitions++
		if rowSpan[dy+1] <= rowSpan[dy]+1 {
			nonInc++
		}
	}
	if transitions == 0 || nonInc*10 < transitions*7 {
		return false
	}

	// Require ink near both top-left and top-right corners of the glyph bbox.
	hasTopL, hasTopR := false, false
	thirdW := max(1, cw/3)
	for dy := 0; dy < topEnd; dy++ {
		y := cy0 + dy
		for x := cx0; x < cx0+thirdW; x++ {
			if isZoneInk(x, y) {
				hasTopL = true
				break
			}
		}
		for x := cx1 - thirdW + 1; x <= cx1; x++ {
			if isZoneInk(x, y) {
				hasTopR = true
				break
			}
		}
	}
	return hasTopL && hasTopR
}

// parseChoiceOptionsFromText extracts dropdown/choice option lists from text
// carrying slash- or pipe-delimited lists such as "(Yes / No / N/A)",
// "[Low | Medium | High]", or "Status: Open | Closed | Pending", while
// rejecting date format placeholders (e.g. "MM/DD/YYYY") and URLs.
func parseChoiceOptionsFromText(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	low := strings.ToLower(s)
	if strings.Contains(low, "http://") || strings.Contains(low, "https://") {
		return nil
	}

	// 1. Prefer explicit parenthesized (...) or bracketed [...] option groups.
	type pair struct{ open, close byte }
	for _, pr := range []pair{{'(', ')'}, {'[', ']'}} {
		start := 0
		for start < len(s) {
			oi := strings.IndexByte(s[start:], pr.open)
			if oi < 0 {
				break
			}
			oi += start
			ci := strings.IndexByte(s[oi+1:], pr.close)
			if ci < 0 {
				break
			}
			ci += oi + 1
			inner := strings.TrimSpace(s[oi+1 : ci])
			if opts := splitValidChoiceOptions(inner); len(opts) >= 2 {
				return opts
			}
			start = ci + 1
		}
	}

	// 2. Fall back to unbracketed slash/pipe list after a colon (e.g.
	// "Priority: Low | Medium | High" or "Decision: Yes / No / N/A").
	cand := s
	if colon := strings.IndexByte(cand, ':'); colon >= 0 && colon+1 < len(cand) {
		cand = strings.TrimSpace(cand[colon+1:])
	}
	// Strip trailing underscore fill-in blanks before splitting.
	if under := strings.Index(cand, "___"); under >= 0 {
		cand = strings.TrimSpace(cand[:under])
	}
	if strings.Contains(cand, "|") || strings.Contains(cand, " / ") {
		if opts := splitValidChoiceOptions(cand); len(opts) >= 2 {
			return opts
		}
	}
	return nil
}

func splitValidChoiceOptions(inner string) []string {
	inner = strings.TrimSpace(inner)
	if inner == "" {
		return nil
	}
	var rawParts []string
	switch {
	case strings.Contains(inner, "|"):
		rawParts = strings.Split(inner, "|")
	case strings.Contains(inner, "/"):
		rawParts = splitSlashOptionsPreservingNA(inner)
	default:
		return nil
	}
	if len(rawParts) < 2 || len(rawParts) > 12 {
		return nil
	}

	var opts []string
	seen := make(map[string]bool, len(rawParts))
	dateTokenCount := 0
	for _, p := range rawParts {
		tok := strings.TrimSpace(p)
		tok = strings.Trim(tok, ",;:")
		if tok == "" || len([]rune(tok)) > 36 || len(strings.Fields(tok)) > 4 {
			return nil
		}
		if isDateFormatPlaceholderToken(tok) {
			dateTokenCount++
		}
		key := strings.ToLower(tok)
		if !seen[key] {
			seen[key] = true
			opts = append(opts, tok)
		}
	}
	if len(opts) < 2 || dateTokenCount >= 2 {
		return nil
	}
	return opts
}

// splitSlashOptionsPreservingNA splits slash-separated option lists such as
// "Yes / No / N/A" without splitting the single "N/A" option into "N" and "A".
func splitSlashOptionsPreservingNA(s string) []string {
	if strings.Contains(s, " / ") {
		return strings.Split(s, " / ")
	}
	const placeholder = "\x00NA\x00"
	repl := strings.NewReplacer(
		"N/A", placeholder,
		"n/a", "\x00na\x00",
	)
	restorer := strings.NewReplacer(
		placeholder, "N/A",
		"\x00na\x00", "n/a",
	)
	raw := strings.Split(repl.Replace(s), "/")
	out := make([]string, 0, len(raw))
	for _, part := range raw {
		out = append(out, restorer.Replace(part))
	}
	return out
}

func isDateFormatPlaceholderToken(tok string) bool {
	switch strings.ToUpper(strings.TrimSpace(tok)) {
	case "MM", "DD", "YY", "YYYY", "M", "D", "JJ", "AAAA":
		return true
	}
	return false
}

func stripOptionListSuffix(label string) string {
	s := strings.TrimSpace(label)
	if s == "" {
		return ""
	}
	for _, pr := range [][2]byte{{'(', ')'}, {'[', ']'}} {
		if oi := strings.IndexByte(s, pr[0]); oi >= 0 {
			if ci := strings.IndexByte(s[oi+1:], pr[1]); ci >= 0 {
				inner := s[oi+1 : oi+1+ci]
				if len(splitValidChoiceOptions(inner)) >= 2 {
					s = strings.TrimSpace(s[:oi] + " " + s[oi+2+ci:])
				}
			}
		}
	}
	if colon := strings.IndexByte(s, ':'); colon > 0 {
		rhs := strings.TrimSpace(s[colon+1:])
		if len(splitValidChoiceOptions(rhs)) >= 2 {
			s = strings.TrimSpace(s[:colon])
		}
	}
	return strings.TrimRight(strings.TrimSpace(s), ":_- ")
}

// inferFormFieldFormatHint infers a structured data format hint from nearby
// label and placeholder text:
//   - "date:YYYY-MM-DD"
//   - "date:MM/DD/YYYY"
//   - "currency"
//   - "number"
//   - "phone"
//   - "email"
//   - "postal"
//
// Returns "" when no clear format hint applies.
func inferFormFieldFormatHint(label, placeholder string) string {
	combined := strings.ToLower(strings.TrimSpace(label + " " + placeholder))
	if combined == "" {
		return ""
	}
	// Normalize underscores/hyphens to spaces in a copy for whole-word matching.
	norm := strings.NewReplacer("_", " ", ":", " ", "(", " ", ")", " ", "[", " ", "]", " ", ",", " ").Replace(combined)
	words := strings.Fields(norm)
	hasWord := func(targets ...string) bool {
		for _, w := range words {
			for _, t := range targets {
				if w == t {
					return true
				}
			}
		}
		return false
	}

	// 1. Explicit date patterns first.
	if strings.Contains(combined, "yyyy-mm-dd") || strings.Contains(combined, "yyyy/mm/dd") ||
		strings.Contains(combined, "iso date") || strings.Contains(combined, "aaaa-mm-jj") {
		return "date:YYYY-MM-DD"
	}
	if strings.Contains(combined, "mm/dd/yyyy") || strings.Contains(combined, "mm-dd-yyyy") ||
		strings.Contains(combined, "mm/dd/yy") || strings.Contains(combined, "dd/mm/yyyy") {
		return "date:MM/DD/YYYY"
	}

	// 2. Email (before generic text/number).
	if strings.Contains(combined, "e-mail") || strings.Contains(combined, "email") ||
		strings.Contains(combined, "@") || hasWord("mail") {
		return "email"
	}

	// 3. Phone (before "number", because "Phone Number" contains "number").
	if hasWord("phone", "tel", "telephone", "mobile", "cell", "fax", "cellphone") ||
		strings.Contains(combined, "(xxx)") || strings.Contains(combined, "###-###") {
		return "phone"
	}

	// 4. Postal / ZIP code.
	if hasWord("zip", "zipcode", "postal", "postcode", "plz") ||
		strings.Contains(norm, "zip code") || strings.Contains(norm, "post code") {
		return "postal"
	}

	// 5. Generic Date labels (e.g. "Date", "Date of Birth", "DOB", "Start Date").
	if hasWord("date", "dob", "birthdate", "birthday") ||
		strings.Contains(norm, "date of birth") || strings.Contains(norm, "birth date") ||
		strings.Contains(norm, "exp date") || strings.Contains(norm, "expiration") {
		return "date:MM/DD/YYYY"
	}

	// 6. Currency / monetary amounts.
	if strings.ContainsAny(combined, "$€£¥") ||
		hasWord("currency", "usd", "eur", "gbp", "amount", "price", "total", "subtotal",
			"salary", "income", "cost", "fee", "payment", "balance", "budget", "revenue", "tax") {
		return "currency"
	}

	// 7. Numeric fields.
	if hasWord("qty", "quantity", "count", "age", "units", "number", "num", "score",
		"percent", "percentage", "weight", "height", "year") || strings.Contains(combined, "%") {
		return "number"
	}

	return ""
}

// enrichFormFieldTooltip produces a PDF/UA-accessible /TU tooltip combining a
// human-readable field label with any inferred FormatHint.
func enrichFormFieldTooltip(name, kind, formatHint string) string {
	base := formatFormFieldTooltip(name, kind)
	kindNorm := strings.ToLower(strings.TrimSpace(kind))
	if base == "Text Field" {
		switch kindNorm {
		case "textarea":
			base = "Multiline Text Field"
		case "choice":
			base = "Choice Field"
		}
	}
	var suffix string
	switch formatHint {
	case "date:MM/DD/YYYY":
		suffix = "Format: MM/DD/YYYY"
	case "date:YYYY-MM-DD":
		suffix = "Format: YYYY-MM-DD"
	case "currency":
		suffix = "Format: Currency"
	case "number":
		suffix = "Format: Number"
	case "phone":
		suffix = "Format: Phone"
	case "email":
		suffix = "Format: Email"
	case "postal":
		suffix = "Format: Postal Code"
	}
	if suffix == "" {
		return base
	}
	if strings.Contains(strings.ToLower(base), strings.ToLower(suffix)) {
		return base
	}
	return fmt.Sprintf("%s (%s)", base, suffix)
}

// orderFormFieldsForTabNavigation returns a copy of fields sorted in
// column-aware visual top-to-bottom tab navigation order: full-width header
// fields first, then multi-column sections visited column-by-column top to
// bottom (with same-row fields left-to-right), then full-width footer fields.
func orderFormFieldsForTabNavigation(fields []detectedFormField, pageW float64) []detectedFormField {
	if len(fields) <= 1 {
		return append([]detectedFormField(nil), fields...)
	}
	cp := append([]detectedFormField(nil), fields...)
	if pageW <= 0 {
		for _, f := range cp {
			if right := f.x + f.w; right > pageW {
				pageW = right
			}
		}
	}
	return orderFormRegionXY(cp, pageW, 0)
}

func orderFormRegionXY(items []detectedFormField, pageW float64, depth int) []detectedFormField {
	if len(items) <= 1 || depth >= 8 {
		return sortFormFieldsRowMajor(items)
	}

	minGutter := math.Max(18.0, pageW*0.03)

	// 1. Try a direct vertical column split (X-cut) across all items.
	if splitX, ok := findFormColumnGutter(items, minGutter); ok {
		var left, right []detectedFormField
		for _, f := range items {
			if f.x+f.w <= splitX+1e-6 {
				left = append(left, f)
			} else {
				right = append(right, f)
			}
		}
		if len(left) > 0 && len(right) > 0 {
			out := make([]detectedFormField, 0, len(items))
			out = append(out, orderFormRegionXY(left, splitX, depth+1)...)
			out = append(out, orderFormRegionXY(right, pageW-splitX, depth+1)...)
			return out
		}
	}

	// 2. If full-width header/footer/divider fields span across a column gutter,
	// isolate them into horizontal bands (above / spanning / below) so the
	// multi-column band(s) between them still get ordered column-by-column!
	if splitX, ok := findSpanningFormColumnGutter(items, minGutter); ok {
		// Find vertical bounds of the first spanning field crossing splitX.
		var spanners []detectedFormField
		for _, f := range items {
			if f.x < splitX-1e-6 && f.x+f.w > splitX+1e-6 {
				spanners = append(spanners, f)
			}
		}
		if len(spanners) > 0 {
			sort.SliceStable(spanners, func(i, j int) bool { return spanners[i].y < spanners[j].y })
			sp := spanners[0]
			var above, mid, below []detectedFormField
			for _, f := range items {
				fMidY := f.y + f.h*0.5
				switch {
				case f.y+f.h <= sp.y+2:
					above = append(above, f)
				case f.y >= sp.y+sp.h-2:
					below = append(below, f)
				case fMidY < sp.y:
					above = append(above, f)
				case fMidY > sp.y+sp.h:
					below = append(below, f)
				default:
					mid = append(mid, f)
				}
			}
			// Only recurse if the partition strictly shrinks at least one piece.
			if len(above) < len(items) && len(mid) < len(items) && len(below) < len(items) {
				out := make([]detectedFormField, 0, len(items))
				if len(above) > 0 {
					out = append(out, orderFormRegionXY(above, pageW, depth+1)...)
				}
				if len(mid) > 0 {
					out = append(out, sortFormFieldsRowMajor(mid)...)
				}
				if len(below) > 0 {
					out = append(out, orderFormRegionXY(below, pageW, depth+1)...)
				}
				return out
			}
		}
	}

	return sortFormFieldsRowMajor(items)
}

func findFormColumnGutter(items []detectedFormField, minGutter float64) (float64, bool) {
	if len(items) < 4 {
		return 0, false
	}
	xs := make([]float64, 0, len(items))
	for _, f := range items {
		xs = append(xs, f.x+f.w)
	}
	sort.Float64s(xs)

	bestGutter := 0.0
	bestSplit := 0.0
	found := false

	for _, candRight := range xs {
		var left, right []detectedFormField
		crossed := false
		lMaxX := math.Inf(-1)
		rMinX := math.Inf(1)
		for _, f := range items {
			if f.x+f.w <= candRight+1e-6 {
				left = append(left, f)
				if f.x+f.w > lMaxX {
					lMaxX = f.x + f.w
				}
			} else if f.x >= candRight-1e-6 {
				right = append(right, f)
				if f.x < rMinX {
					rMinX = f.x
				}
			} else {
				crossed = true
				break
			}
		}
		if crossed || len(left) < 2 || len(right) < 2 {
			continue
		}
		gutter := rMinX - lMaxX
		if gutter < minGutter {
			continue
		}
		if countDistinctFormRows(left) < 2 || countDistinctFormRows(right) < 2 {
			continue
		}
		if !formRegionsVerticallyOverlap(left, right) {
			continue
		}
		if gutter > bestGutter {
			bestGutter = gutter
			bestSplit = 0.5 * (lMaxX + rMinX)
			found = true
		}
	}
	return bestSplit, found
}

func findSpanningFormColumnGutter(items []detectedFormField, minGutter float64) (float64, bool) {
	if len(items) < 5 {
		return 0, false
	}
	// Candidate split points are midpoints between right edges of narrower fields
	// and left edges of fields strictly to their right.
	var candidates []float64
	for _, f := range items {
		candidates = append(candidates, f.x+f.w+minGutter*0.5)
	}
	sort.Float64s(candidates)

	bestGutter := 0.0
	bestSplit := 0.0
	found := false

	for _, splitX := range candidates {
		var left, right []detectedFormField
		spanCount := 0
		lMaxX := math.Inf(-1)
		rMinX := math.Inf(1)
		for _, f := range items {
			if f.x+f.w <= splitX {
				left = append(left, f)
				if f.x+f.w > lMaxX {
					lMaxX = f.x + f.w
				}
			} else if f.x >= splitX {
				right = append(right, f)
				if f.x < rMinX {
					rMinX = f.x
				}
			} else {
				spanCount++
			}
		}
		if spanCount == 0 || len(left) < 2 || len(right) < 2 {
			continue
		}
		gutter := rMinX - lMaxX
		if gutter < minGutter {
			continue
		}
		if countDistinctFormRows(left) < 2 || countDistinctFormRows(right) < 2 {
			continue
		}
		if !formRegionsVerticallyOverlap(left, right) {
			continue
		}
		if gutter > bestGutter {
			bestGutter = gutter
			bestSplit = 0.5 * (lMaxX + rMinX)
			found = true
		}
	}
	return bestSplit, found
}

func countDistinctFormRows(items []detectedFormField) int {
	if len(items) == 0 {
		return 0
	}
	cp := append([]detectedFormField(nil), items...)
	sort.SliceStable(cp, func(i, j int) bool { return cp[i].y < cp[j].y })
	rows := 1
	curBot := cp[0].y + cp[0].h
	curY := cp[0].y
	for _, f := range cp[1:] {
		tol := math.Max(10.0, math.Min(curBot-curY, f.h)*0.5)
		if f.y-curY > tol && f.y >= curBot-2 {
			rows++
			curY = f.y
			curBot = f.y + f.h
		} else if f.y+f.h > curBot {
			curBot = f.y + f.h
		}
	}
	return rows
}

func formRegionsVerticallyOverlap(a, b []detectedFormField) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	aMin, aMax := a[0].y, a[0].y+a[0].h
	for _, f := range a[1:] {
		if f.y < aMin {
			aMin = f.y
		}
		if f.y+f.h > aMax {
			aMax = f.y + f.h
		}
	}
	bMin, bMax := b[0].y, b[0].y+b[0].h
	for _, f := range b[1:] {
		if f.y < bMin {
			bMin = f.y
		}
		if f.y+f.h > bMax {
			bMax = f.y + f.h
		}
	}
	return math.Min(aMax, bMax) > math.Max(aMin, bMin)
}

func sortFormFieldsRowMajor(items []detectedFormField) []detectedFormField {
	cp := append([]detectedFormField(nil), items...)
	if len(cp) <= 1 {
		return cp
	}
	// First sort by vertical midpoint so row clustering is deterministic.
	sort.SliceStable(cp, func(i, j int) bool {
		mi := cp[i].y + cp[i].h*0.5
		mj := cp[j].y + cp[j].h*0.5
		if math.Abs(mi-mj) > 1e-6 {
			return mi < mj
		}
		return cp[i].x < cp[j].x
	})

	type rowBand struct {
		refY   float64
		items  []detectedFormField
		minTop float64
		maxBot float64
	}
	var bands []rowBand
	for _, f := range cp {
		fMid := f.y + f.h*0.5
		placed := false
		for bi := range bands {
			b := &bands[bi]
			rowTol := math.Max(10.0, math.Min(b.maxBot-b.minTop, f.h)*0.55)
			if math.Abs(fMid-b.refY) <= rowTol || (f.y < b.maxBot-2 && f.y+f.h > b.minTop+2 && math.Abs(f.y-b.minTop) <= rowTol) {
				b.items = append(b.items, f)
				if f.y < b.minTop {
					b.minTop = f.y
				}
				if f.y+f.h > b.maxBot {
					b.maxBot = f.y + f.h
				}
				placed = true
				break
			}
		}
		if !placed {
			bands = append(bands, rowBand{
				refY:   fMid,
				items:  []detectedFormField{f},
				minTop: f.y,
				maxBot: f.y + f.h,
			})
		}
	}

	sort.SliceStable(bands, func(i, j int) bool { return bands[i].minTop < bands[j].minTop })
	out := make([]detectedFormField, 0, len(cp))
	for _, b := range bands {
		sort.SliceStable(b.items, func(i, j int) bool {
			if math.Abs(b.items[i].x-b.items[j].x) > 1e-6 {
				return b.items[i].x < b.items[j].x
			}
			return b.items[i].y < b.items[j].y
		})
		out = append(out, b.items...)
	}
	return out
}

// emitAdvancedFormField emits a single detectedFormField onto p using gopdf's
// AcroForm authoring API, setting the multiline AcroForm flag (/Ff bit 13,
// 1<<12) for "textarea" fields, combo-box /Opt options for "choice" fields,
// and PDF/UA-enriched /TU tooltips carrying any inferred FormatHint.
func emitAdvancedFormField(doc *Document, p *Page, ff detectedFormField, options []string, formatHint string, font *Font) error {
	if doc == nil || p == nil {
		return fmt.Errorf("gopdf: nil document or page for advanced form field %q", ff.name)
	}
	if ff.w <= 0 || ff.h <= 0 {
		return fmt.Errorf("gopdf: form field %q has empty dimensions", ff.name)
	}
	if font == nil {
		font = Helvetica
	}
	name := strings.TrimSpace(ff.name)
	if name == "" {
		name = "field"
	}
	tooltip := enrichFormFieldTooltip(name, ff.kind, formatHint)

	switch strings.ToLower(strings.TrimSpace(ff.kind)) {
	case "textarea":
		return p.AddTextField(name, ff.x, ff.y, ff.w, ff.h, FieldOptions{
			NoBorder:  true,
			Multiline: true,
			Font:      font,
			Tooltip:   tooltip,
		})
	case "choice":
		opts := options
		if len(opts) == 0 {
			opts = []string{"Select..."}
		}
		return p.AddChoiceField(name, ff.x, ff.y, ff.w, ff.h, opts, FieldOptions{
			NoBorder: true,
			Font:     font,
			Tooltip:  tooltip,
		})
	case "checkbox":
		sz := math.Min(ff.w, ff.h)
		if sz < 7 {
			sz = 10
		}
		return p.AddCheckbox(name, ff.x, ff.y, sz, FieldOptions{
			NoBorder: true,
			Selected: ff.selected,
			Tooltip:  tooltip,
		})
	case "radio":
		sz := math.Min(ff.w, ff.h)
		if sz < 7 {
			sz = 10
		}
		grp, optVal := name, "Option"
		if idx := strings.IndexByte(name, ':'); idx > 0 {
			grp = name[:idx]
			if idx+1 < len(name) {
				optVal = name[idx+1:]
			}
		}
		return p.AddRadioButton(grp, optVal, ff.x, ff.y, sz, FieldOptions{
			NoBorder: true,
			Selected: ff.selected,
			Tooltip:  tooltip,
		})
	default:
		return p.AddTextField(name, ff.x, ff.y, ff.w, ff.h, FieldOptions{
			NoBorder: true,
			Font:     font,
			Tooltip:  tooltip,
		})
	}
}

// emitMultilineAndChoiceFields emits every "textarea" (multiline /Ff bit 13)
// and "choice" (dropdown /Opt) field in fields onto p using gopdf's AcroForm
// API, resolving unique cross-page field names via pageIdx and reusing doc's
// registered font instance whenever font matches an already-registered font.
func emitMultilineAndChoiceFields(doc *Document, p *Page, fields []detectedFormField, pageIdx int, font Font) (emitted int) {
	if doc == nil || p == nil || len(fields) == 0 {
		return 0
	}
	fontPtr := resolveDocFontPtr(doc, font)

	for _, ff := range fields {
		kind := strings.ToLower(strings.TrimSpace(ff.kind))
		if kind != "textarea" && kind != "choice" {
			continue
		}
		opts := advancedFormFieldOptions(ff)
		hint := advancedFormFieldFormatHint(ff)

		uniqueFF := ff
		if uniqueFF.name == "" {
			if kind == "textarea" {
				uniqueFF.name = "textarea"
			} else {
				uniqueFF.name = "choice"
			}
		}
		uniqueFF.name = disambiguateAcroFieldName(doc, uniqueFF.name, pageIdx)

		if err := emitAdvancedFormField(doc, p, uniqueFF, opts, hint, fontPtr); err == nil {
			emitted++
		}
	}
	return emitted
}

func disambiguateAcroFieldName(doc *Document, base string, pageIdx int) string {
	base = strings.TrimSpace(base)
	if base == "" {
		base = "field"
	}
	if doc == nil || doc.findField(base) == nil {
		return base
	}
	cand := fmt.Sprintf("%s_p%d", base, pageIdx+1)
	for suffix := 2; doc.findField(cand) != nil; suffix++ {
		cand = fmt.Sprintf("%s_p%d_%d", base, pageIdx+1, suffix)
	}
	return cand
}

// emitOrderedPageFormFields emits ALL detected form field kinds (text,
// checkbox, signature, textarea, choice, and radio groups) in ONE unified pass
// strictly preserving visual/tab order, with document-wide cross-page name
// disambiguation (_p%d) across all kinds and returning updated
// ConvertedFormField entries reflecting the final emitted AcroForm names.
func emitOrderedPageFormFields(doc *Document, p *Page, orderedFields []detectedFormField, pageIdx int, font *Font) []ConvertedFormField {
	if doc == nil || p == nil || len(orderedFields) == 0 {
		return nil
	}
	if font == nil {
		font = Helvetica
	}
	fontPtr := resolveDocFontPtr(doc, *font)
	pageRadioGroups := make(map[string]string)
	pageRadioSelected := make(map[string]bool)
	emitted := make([]ConvertedFormField, 0, len(orderedFields))

	for _, ff := range orderedFields {
		kind := strings.ToLower(strings.TrimSpace(ff.kind))
		hint := advancedFormFieldFormatHint(ff)
		opts := advancedFormFieldOptions(ff)

		emittedFF := ff
		finalSelected := ff.selected
		var finalName string

		if kind == "radio" {
			grp, optVal := strings.TrimSpace(ff.name), "Option"
			if idx := strings.IndexByte(grp, ':'); idx > 0 {
				if idx+1 < len(grp) {
					optVal = strings.TrimSpace(grp[idx+1:])
				}
				grp = strings.TrimSpace(grp[:idx])
			}
			if grp == "" {
				grp = "radio_group"
			}
			if optVal == "" || strings.EqualFold(optVal, "off") {
				optVal = "option_off"
			}
			finalGrp, exists := pageRadioGroups[grp]
			if !exists {
				finalGrp = disambiguateAcroFieldName(doc, grp, pageIdx)
				pageRadioGroups[grp] = finalGrp
			}
			// Deduplicate option value within the same radio group if needed.
			if existing := doc.findField(finalGrp); existing != nil {
				baseOpt := optVal
				for suffix := 2; ; suffix++ {
					dup := false
					for _, w := range existing.widgets {
						if w.onState == optVal {
							dup = true
							break
						}
					}
					if !dup {
						break
					}
					optVal = fmt.Sprintf("%s_%d", baseOpt, suffix)
				}
			}
			// Guarantee at most one selected button per radio group.
			if finalSelected {
				if pageRadioSelected[finalGrp] {
					finalSelected = false
				} else {
					pageRadioSelected[finalGrp] = true
				}
			}
			finalName = finalGrp + ":" + optVal
			emittedFF.name = finalName
			emittedFF.selected = finalSelected
		} else {
			base := strings.TrimSpace(ff.name)
			if base == "" {
				switch kind {
				case "textarea":
					base = "textarea"
				case "choice":
					base = "choice"
				case "checkbox":
					base = "checkbox"
				case "signature":
					base = "signature"
				default:
					base = "field"
				}
			}
			finalName = disambiguateAcroFieldName(doc, base, pageIdx)
			emittedFF.name = finalName
		}

		if err := emitAdvancedFormField(doc, p, emittedFF, opts, hint, fontPtr); err == nil {
			emitted = append(emitted, ConvertedFormField{
				Name:     finalName,
				Kind:     ff.kind,
				X:        ff.x,
				Y:        ff.y,
				W:        ff.w,
				H:        ff.h,
				Selected: finalSelected,
			})
		}
	}
	return emitted
}

func resolveDocFontPtr(doc *Document, font Font) *Font {
	if font.name == "" && font.ttf == nil {
		return Helvetica
	}
	for _, existing := range doc.fonts {
		if existing != nil && existing.name == font.name && existing.ttf == font.ttf {
			return existing
		}
	}
	if font.ttf == nil && font.name == Helvetica.name {
		return Helvetica
	}
	cp := font
	return &cp
}

// ============================================================================
// 6. Image-Batch Checkpoint Helpers (Sharing scan_checkpoint.go Format)
// ============================================================================

// computeImageBatchDimsHash computes a fast deterministic SHA-256 hex digest
// summarizing image dimensions, per-page DPIs, and sparse interior/corner pixel
// samples for a batch of scanned images (multi-page TIFF or -merge-images
// folder) so different batches of identical dimensions never collide on the
// same checkpoint directory.
func computeImageBatchDimsHash(pages []*image.NRGBA, pageDPIs []float64) string {
	h := sha256.New()
	fmt.Fprintf(h, "imgdims-v1|n=%d|", len(pages))
	for i, im := range pages {
		dpi := 0.0
		if i < len(pageDPIs) {
			dpi = pageDPIs[i]
		}
		if im == nil {
			fmt.Fprintf(h, "%d:nil:%.2f|", i, dpi)
			continue
		}
		b := im.Bounds()
		w, hh := b.Dx(), b.Dy()
		fmt.Fprintf(h, "%d:%dx%d:%.2f:", i, w, hh, dpi)
		if w > 0 && hh > 0 {
			// Sample a deterministic 4x4 grid of pixels across the image so edits
			// or replaced pages invalidate stale checkpoints immediately.
			var sample [4 * 4 * 4]byte
			si := 0
			for gy := 0; gy < 4; gy++ {
				py := b.Min.Y + (gy*(hh-1))/3
				for gx := 0; gx < 4; gx++ {
					px := b.Min.X + (gx*(w-1))/3
					c := im.NRGBAAt(px, py)
					sample[si] = c.R
					sample[si+1] = c.G
					sample[si+2] = c.B
					sample[si+3] = c.A
					si += 4
				}
			}
			_, _ = h.Write(sample[:])
		}
		_, _ = h.Write([]byte{'|'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// computeImageBatchCheckpointKey computes a deterministic SHA-256 hex key for
// an image-batch conversion (multi-page TIFF or -merge-images folder) combining
// imgCount, dimsHash, and every conversion option affecting per-page output.
func computeImageBatchCheckpointKey(imgCount int, dimsHash string, opts ScanConvertOptions) string {
	norm := opts.normalized()
	h := sha256.New()
	fmt.Fprintf(h, "imgchk-v3|count=%d|dims=%s|pr=%s|mode=%d|dpi=%.2f|bdpi=%.2f|bq=%d|mc=%.4f|rc=%.4f|lang=%s|pdfa=%s|pdfua=%v|pdfua2=%v|esd=%v|efig=%v|dw=%v|dc=%v|cb=%v|ss=%v|df=%v|hlc=%v|mrc=%v|jb2=%v|nill=%v|sbl=%v|dsh=%v|reocr=%v|odi=%v|ddt=%v|nvcjk=%v|be=%v|ocr=%T|ocrcfg=%q|nd=%v|nar=%v|nef=%v|npd=%v|ndt=%v|nt=%v|ndl=%v|nvm=%v|nph=%v|nrhf=%v|nkv=%v|ntd=%v|nbd=%v|nsw=%v|nbc=%v|nbar=%v|nm=%v|nfn=%v|npa=%v|ntoc=%v|nfnl=%v|mcmd=%s",
		imgCount, dimsHash, norm.PageRange,
		norm.Mode, norm.DPI, norm.BackdropDPI, norm.BackgroundQuality,
		norm.MinConfidence, norm.ReviewConfidence, norm.Language,
		norm.PDFA, norm.PDFUA, norm.PDFUA2, norm.EmbedStructuredData, norm.ExtractFigures,
		norm.DewarpPerspective, norm.DewarpCurve,
		norm.CleanBorders, norm.SplitSpreads, norm.DetectForms,
		norm.HighlightLowConfidence, norm.MRC, norm.JBIG2,
		norm.NormalizeIllumination, norm.SuppressBleedThrough, norm.DescreenHalftone,
		norm.ReOCRWeakWords, norm.OCRDigitalImages, norm.DetectDiagonalText,
		norm.NoVerticalCJK, norm.BestEffort, norm.OCR, ocrConfigFingerprint(norm.OCR),
		norm.NoDeskew, norm.NoAutoRotate,
		norm.NoEmbedFonts, norm.NoPreserveDigital, norm.NoDetectTables,
		norm.NoTagPDF, norm.NoDetectLinks, norm.NoVerticalMargins,
		norm.NoPreserveHybridVectors, norm.NoRunningHeaderFooter,
		norm.NoExtractKeyValues, norm.NoTextDecorations, norm.NoBiDiShaping,
		norm.NoStripWatermarks, norm.NoBitonalCCITT, norm.NoDetectBarcodes,
		norm.NoDetectMath, norm.NoDetectFootnotes, norm.NoPreserveAnnotations,
		norm.NoToCLinks, norm.NoFootnoteLinks,
		norm.MathOCRCmd,
	)
	return hex.EncodeToString(h.Sum(nil))
}

// newImageBatchCheckpointer creates a scanCheckpointer backed by the exact
// atomic per-page .gob format in scan_checkpoint.go for image-batch conversions
// (such as ConvertScannedImagesContext on huge multi-page TIFFs or
// -merge-images folders). Returns (nil, nil) when baseDir is empty.
func newImageBatchCheckpointer(baseDir string, imgCount int, dimsHash string, opts ScanConvertOptions) (*scanCheckpointer, error) {
	if strings.TrimSpace(baseDir) == "" {
		return nil, nil
	}
	key := computeImageBatchCheckpointKey(imgCount, dimsHash, opts)
	dir := filepath.Join(baseDir, "gopdf-imgchk-"+key[:20])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("gopdf: creating image batch checkpoint dir %s: %w", dir, err)
	}
	return &scanCheckpointer{dir: dir}, nil
}

// newImageBatchCheckpointerFromPages derives dimsHash from pages and pageDPIs
// and opens the corresponding atomic image-batch scanCheckpointer.
func newImageBatchCheckpointerFromPages(baseDir string, pages []*image.NRGBA, pageDPIs []float64, opts ScanConvertOptions) (*scanCheckpointer, error) {
	if strings.TrimSpace(baseDir) == "" {
		return nil, nil
	}
	dimsHash := computeImageBatchDimsHash(pages, pageDPIs)
	return newImageBatchCheckpointer(baseDir, len(pages), dimsHash, opts)
}

// saveImageBatchCheckpointPage atomically persists one source image's converted
// page data (including both halves of a split spread) using scan_checkpoint.go.
func saveImageBatchCheckpointPage(chk *scanCheckpointer, imgIdx int, items []convertedPageData) error {
	if chk == nil {
		return nil
	}
	return chk.save(imgIdx, items)
}

// loadImageBatchCheckpointPage restores one previously completed source image's
// converted page data from chk when present and valid.
func loadImageBatchCheckpointPage(chk *scanCheckpointer, imgIdx int) ([]convertedPageData, bool) {
	if chk == nil {
		return nil, false
	}
	return chk.load(imgIdx)
}

// cleanupImageBatchCheckpoint removes the image-batch checkpoint directory once
// the entire batch finishes cleanly.
func cleanupImageBatchCheckpoint(chk *scanCheckpointer) {
	if chk == nil {
		return
	}
	chk.cleanup()
}

// Keep unicode import referenced cleanly for future identifier normalization.
var _ = unicode.IsLetter
