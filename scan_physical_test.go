package gopdf

import (
	"image"
	"image/color"
	"math"
	"testing"
)

// physTestDrawDisc draws a filled circle centered at (cx, cy) with radius r.
func physTestDrawDisc(img *image.NRGBA, cx, cy, r int, c color.NRGBA) {
	b := img.Bounds()
	r2 := r * r
	for y := max(b.Min.Y, cy-r); y <= min(b.Max.Y-1, cy+r); y++ {
		dy := y - cy
		for x := max(b.Min.X, cx-r); x <= min(b.Max.X-1, cx+r); x++ {
			dx := x - cx
			if dx*dx+dy*dy <= r2 {
				img.SetNRGBA(x, y, c)
			}
		}
	}
}

// physTestDrawRing draws an annular ring centered at (cx, cy) with inner/outer radii.
func physTestDrawRing(img *image.NRGBA, cx, cy, rInner, rOuter int, c color.NRGBA) {
	b := img.Bounds()
	ri2 := rInner * rInner
	ro2 := rOuter * rOuter
	for y := max(b.Min.Y, cy-rOuter); y <= min(b.Max.Y-1, cy+rOuter); y++ {
		dy := y - cy
		for x := max(b.Min.X, cx-rOuter); x <= min(b.Max.X-1, cx+rOuter); x++ {
			dx := x - cx
			d2 := dx*dx + dy*dy
			if d2 >= ri2 && d2 <= ro2 {
				img.SetNRGBA(x, y, c)
			}
		}
	}
}

// physTestForwardWarp warps a rectangular page onto a desk canvas at the given
// ordered quad [TL, TR, BR, BL] using exact inverse homography + bilinear resampling.
func physTestForwardWarp(t *testing.T, page *image.NRGBA, canvasW, canvasH int, desk color.NRGBA, quad [4][2]float64) *image.NRGBA {
	t.Helper()
	pw, ph := page.Bounds().Dx(), page.Bounds().Dy()
	pageCorners := [4][2]float64{
		{0, 0},
		{float64(pw - 1), 0},
		{float64(pw - 1), float64(ph - 1)},
		{0, float64(ph - 1)},
	}
	invH, ok := physComputeHomography(quad, pageCorners)
	if !ok {
		t.Fatalf("failed to compute forward warp homography")
	}

	out := image.NewNRGBA(image.Rect(0, 0, canvasW, canvasH))
	drawFilledRect(out, 0, 0, canvasW, canvasH, desk)

	for y := 0; y < canvasH; y++ {
		fy := float64(y)
		for x := 0; x < canvasW; x++ {
			fx := float64(x)
			denom := invH[6]*fx + invH[7]*fy + 1.0
			if math.Abs(denom) < 1e-9 {
				continue
			}
			sx := (invH[0]*fx + invH[1]*fy + invH[2]) / denom
			sy := (invH[3]*fx + invH[4]*fy + invH[5]) / denom
			if sx < 0 || sy < 0 || sx > float64(pw-1) || sy > float64(ph-1) {
				continue
			}
			x0 := int(sx)
			y0 := int(sy)
			x1 := min(x0+1, pw-1)
			y1 := min(y0+1, ph-1)
			wx := sx - float64(x0)
			wy := sy - float64(y0)
			w00 := (1 - wx) * (1 - wy)
			w10 := wx * (1 - wy)
			w01 := (1 - wx) * wy
			w11 := wx * wy
			o00 := y0*page.Stride + x0*4
			o10 := y0*page.Stride + x1*4
			o01 := y1*page.Stride + x0*4
			o11 := y1*page.Stride + x1*4
			do := y*out.Stride + x*4
			for ch := 0; ch < 3; ch++ {
				v := float64(page.Pix[o00+ch])*w00 +
					float64(page.Pix[o10+ch])*w10 +
					float64(page.Pix[o01+ch])*w01 +
					float64(page.Pix[o11+ch])*w11
				out.Pix[do+ch] = clampByte(v)
			}
			out.Pix[do+3] = 255
		}
	}
	return out
}

// physTestHasColorNear verifies at least one pixel near (cx, cy) within radius r
// is close to target color (RGB Euclidean distance <= maxDist).
func physTestHasColorNear(img *image.NRGBA, cx, cy, r int, target color.NRGBA, maxDist int) bool {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	maxDistSq := maxDist * maxDist
	for y := max(0, cy-r); y <= min(h-1, cy+r); y++ {
		for x := max(0, cx-r); x <= min(w-1, cx+r); x++ {
			c := img.NRGBAAt(x, y)
			if colorDistSq(c.R, c.G, c.B, target.R, target.G, target.B) <= maxDistSq {
				return true
			}
		}
	}
	return false
}

// physTestCountColorInRect counts pixels inside [x0, x1) x [y0, y1) matching target within maxDist.
func physTestCountColorInRect(img *image.NRGBA, x0, y0, x1, y1 int, target color.NRGBA, maxDist int) int {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	x0 = max(0, x0)
	y0 = max(0, y0)
	x1 = min(w, x1)
	y1 = min(h, y1)
	maxDistSq := maxDist * maxDist
	count := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			c := img.NRGBAAt(x, y)
			if colorDistSq(c.R, c.G, c.B, target.R, target.G, target.B) <= maxDistSq {
				count++
			}
		}
	}
	return count
}

func TestScanPhysicalPerspectiveHomographyAndDewarp(t *testing.T) {
	// 1. Build a crisp synthetic rectangular document page with dark text-like
	//    bars and 4 distinct colored corner markers.
	const pw, ph = 420, 560
	paper := color.NRGBA{248, 247, 242, 255}
	ink := color.NRGBA{22, 24, 28, 255}
	redTL := color.NRGBA{220, 32, 32, 255}
	greenTR := color.NRGBA{32, 185, 48, 255}
	blueBR := color.NRGBA{32, 60, 225, 255}
	orangeBL := color.NRGBA{235, 130, 24, 255}

	page := image.NewNRGBA(image.Rect(0, 0, pw, ph))
	drawFilledRect(page, 0, 0, pw, ph, paper)

	// Distinct colored corner markers inset cleanly inside the 4 page corners.
	drawFilledRect(page, 24, 24, 62, 62, redTL)
	drawFilledRect(page, pw-62, 24, pw-24, 62, greenTR)
	drawFilledRect(page, pw-62, ph-62, pw-24, ph-24, blueBR)
	drawFilledRect(page, 24, ph-62, 62, ph-24, orangeBL)

	// Text-like horizontal bars in the body.
	for row := 0; row < 8; row++ {
		y := 110 + row*44
		drawFakeGlyphStripes(page, 50, y, 320, 18, ink)
	}

	// Apply a strong trapezoidal keystone perspective warp onto a dark desk.
	const canvasW, canvasH = 640, 760
	desk := color.NRGBA{34, 36, 42, 255}
	quad := [4][2]float64{
		{150, 90},  // TL (narrower top edge)
		{485, 112}, // TR (tilted top)
		{560, 668}, // BR (wider bottom edge)
		{76, 646},  // BL
	}
	photo := physTestForwardWarp(t, page, canvasW, canvasH, desk, quad)
	photoSnap := cloneNRGBA(photo)

	// Verify direct applyPerspectiveHomography restores exact geometry & OOB fill.
	direct := applyPerspectiveHomography(photo, quad, pw, ph)
	if direct.Bounds().Dx() != pw || direct.Bounds().Dy() != ph {
		t.Fatalf("applyPerspectiveHomography dims = %dx%d, want %dx%d",
			direct.Bounds().Dx(), direct.Bounds().Dy(), pw, ph)
	}
	if !physTestHasColorNear(direct, 43, 43, 6, redTL, 35) {
		t.Errorf("direct homography missing red TL marker near (43,43), got %+v", direct.NRGBAAt(43, 43))
	}
	if !physTestHasColorNear(direct, pw-43, 43, 6, greenTR, 35) {
		t.Errorf("direct homography missing green TR marker near (%d,43), got %+v", pw-43, direct.NRGBAAt(pw-43, 43))
	}
	if !physTestHasColorNear(direct, pw-43, ph-43, 6, blueBR, 35) {
		t.Errorf("direct homography missing blue BR marker near (%d,%d), got %+v", pw-43, ph-43, direct.NRGBAAt(pw-43, ph-43))
	}
	if !physTestHasColorNear(direct, 43, ph-43, 6, orangeBL, 35) {
		t.Errorf("direct homography missing orange BL marker near (43,%d), got %+v", ph-43, direct.NRGBAAt(43, ph-43))
	}

	// Verify out-of-bounds homography pixels fill with paper background (not black/desk).
	oobQuad := [4][2]float64{
		{-40, -40},
		{500, 100},
		{550, 660},
		{76, 646},
	}
	oobImg := applyPerspectiveHomography(photo, oobQuad, 300, 400)
	oobPx := oobImg.NRGBAAt(0, 0)
	if rgbLuminance(oobPx.R, oobPx.G, oobPx.B) < 200 {
		t.Errorf("expected out-of-bounds pixel filled with estimated paper bg, got %+v", oobPx)
	}

	// 2. Verify automatic dewarpPerspectivePage detects the trapezoid and restores
	//    all 4 markers back into their expected relative corners.
	warped, applied := dewarpPerspectivePage(photo)
	if !applied {
		t.Fatalf("dewarpPerspectivePage returned applied=false on keystone camera capture")
	}
	// Ensure photo was never mutated in-place.
	for i := range photo.Pix {
		if photo.Pix[i] != photoSnap.Pix[i] {
			t.Fatalf("dewarpPerspectivePage mutated input at byte %d", i)
		}
	}

	ww, wh := warped.Bounds().Dx(), warped.Bounds().Dy()
	// Average top/bottom width ≈ (336 + 485)/2 = 410; left/right height ≈ (561 + 561)/2 = 561.
	if ww < 370 || ww > 450 || wh < 520 || wh > 600 {
		t.Fatalf("unexpected dewarped dims = %dx%d, want near 410x561", ww, wh)
	}

	// Expected relative marker centers: (43/420 ≈ 0.102, 43/560 ≈ 0.077).
	tlX := int(math.Round(float64(ww) * (43.0 / float64(pw))))
	tlY := int(math.Round(float64(wh) * (43.0 / float64(ph))))
	trX := ww - 1 - tlX
	brY := wh - 1 - tlY

	if !physTestHasColorNear(warped, tlX, tlY, 14, redTL, 45) {
		t.Errorf("dewarped page missing red TL marker near (%d,%d), got %+v", tlX, tlY, warped.NRGBAAt(tlX, tlY))
	}
	if !physTestHasColorNear(warped, trX, tlY, 14, greenTR, 45) {
		t.Errorf("dewarped page missing green TR marker near (%d,%d), got %+v", trX, tlY, warped.NRGBAAt(trX, tlY))
	}
	if !physTestHasColorNear(warped, trX, brY, 14, blueBR, 45) {
		t.Errorf("dewarped page missing blue BR marker near (%d,%d), got %+v", trX, brY, warped.NRGBAAt(trX, brY))
	}
	if !physTestHasColorNear(warped, tlX, brY, 14, orangeBL, 45) {
		t.Errorf("dewarped page missing orange BL marker near (%d,%d), got %+v", tlX, brY, warped.NRGBAAt(tlX, brY))
	}

	// Verify paper corners are bright (desk was cropped cleanly out) and body text survived.
	for _, pt := range [][2]int{{10, 10}, {ww - 11, 10}, {ww - 11, wh - 11}, {10, wh - 11}} {
		c := warped.NRGBAAt(pt[0], pt[1])
		if rgbLuminance(c.R, c.G, c.B) < 200 {
			t.Errorf("dewarped corner (%d,%d) still dark (desk leaked): %+v", pt[0], pt[1], c)
		}
	}
	darkBody := physTestCountColorInRect(warped, ww/6, wh/4, (5*ww)/6, (3*wh)/4, ink, 70)
	if darkBody < 500 {
		t.Errorf("dewarped page lost body text bars: only %d dark pixels found", darkBody)
	}

	// 3. Verify flat rectangular scans return (img, false) untouched.
	flat, flatApplied := dewarpPerspectivePage(page)
	if flatApplied || flat != page {
		t.Errorf("flat rectangular scan should return (img, false), got applied=%v samePtr=%v", flatApplied, flat == page)
	}

	// Also verify a straight, un-tilted rectangular page sitting centered on a dark
	// desk (zero perspective distortion) returns (img, false) untouched.
	flatOnDesk := image.NewNRGBA(image.Rect(0, 0, 600, 760))
	drawFilledRect(flatOnDesk, 0, 0, 600, 760, desk)
	drawFilledRect(flatOnDesk, 90, 90, 510, 670, paper)
	drawFakeGlyphStripes(flatOnDesk, 130, 200, 320, 20, ink)
	if got, gotApplied := dewarpPerspectivePage(flatOnDesk); gotApplied || got != flatOnDesk {
		t.Errorf("axis-aligned rectangular page on dark desk should NOT dewarp: got applied=%v", gotApplied)
	}

	// Verify nil/tiny inputs never panic and return applied=false.
	if got, ok := dewarpPerspectivePage(nil); ok || got != nil {
		t.Errorf("nil input: got (%v, %v), want (nil, false)", got, ok)
	}
	tiny := image.NewNRGBA(image.Rect(0, 0, 20, 20))
	if got, ok := dewarpPerspectivePage(tiny); ok || got != tiny {
		t.Errorf("tiny input: got applied=%v, want false", ok)
	}
}

func TestScanPhysicalCleanScannerArtifacts(t *testing.T) {
	// 1. Build a light-paper flatbed scan with:
	//    - Black outer scan borders on top (18px), bottom (16px), and left (14px)
	//    - 3 circular binder punch holes on the left margin (2 solid + 1 ring)
	//    - Gradual monotonic book-spine gutter shadow on the right 10% edge
	//    - Real dark text blocks in the body AND near the right shadow
	//    - A colored navy header banner separated from the top edge by a white margin
	const w, h = 760, 900
	paper := color.NRGBA{248, 246, 240, 255}
	blackBorder := color.NRGBA{14, 14, 16, 255}
	punchDark := color.NRGBA{28, 30, 32, 255}
	navyBanner := color.NRGBA{22, 52, 126, 255}
	ink := color.NRGBA{20, 20, 24, 255}

	src := image.NewNRGBA(image.Rect(0, 0, w, h))
	drawFilledRect(src, 0, 0, w, h, paper)

	// Gradual monotonic right-edge gutter shadow across the outer ~10% (x=680..759),
	// smoothly darkening from paper (~246) down to ~128 at x=759 (> 60 floor).
	for x := 680; x < w; x++ {
		frac := float64(x-680) / float64(w-1-680) // 0..1
		scale := 1.0 - 0.48*frac*frac             // smooth monotonic curve down to 0.52x
		r := clampByte(float64(paper.R) * scale)
		g := clampByte(float64(paper.G) * scale)
		b := clampByte(float64(paper.B) * scale)
		for y := 0; y < h; y++ {
			src.SetNRGBA(x, y, color.NRGBA{r, g, b, 255})
		}
	}

	// Black flatbed outer scan borders (touching outer 0..7% strips).
	drawFilledRect(src, 0, 0, w, 18, blackBorder)   // Top border
	drawFilledRect(src, 0, h-16, w, h, blackBorder) // Bottom border
	drawFilledRect(src, 0, 0, 14, h, blackBorder)   // Left border

	// 3 binder punch holes inside left 10% margin [0..76], well clear of the 14px border.
	physTestDrawDisc(src, 42, 190, 13, punchDark)
	physTestDrawDisc(src, 42, 450, 13, punchDark)
	physTestDrawRing(src, 42, 710, 6, 13, punchDark)

	// Colored header banner separated from top black border by a 52px white margin gap.
	drawFilledRect(src, 120, 70, 620, 130, navyBanner)

	// Body text blocks + a small dark ink bar inside the right-edge shadow.
	for row := 0; row < 10; row++ {
		y := 180 + row*60
		drawFakeGlyphStripes(src, 130, y, 470, 20, ink)
	}
	drawFakeGlyphStripes(src, 700, 320, 36, 18, ink)

	// Snapshot original to guarantee cleanScannerArtifacts never mutates src.
	snap := cloneNRGBA(src)
	bg := [3]uint8{paper.R, paper.G, paper.B}

	cleaned, stats := cleanScannerArtifacts(src, bg)

	for i := range src.Pix {
		if src.Pix[i] != snap.Pix[i] {
			t.Fatalf("cleanScannerArtifacts mutated src at byte %d", i)
		}
	}

	if stats.BordersCleaned < 2 {
		t.Fatalf("BordersCleaned = %d, want >= 2 (top, bottom, left)", stats.BordersCleaned)
	}
	if stats.BordersCleaned != 3 {
		t.Errorf("BordersCleaned = %d, want 3", stats.BordersCleaned)
	}
	if stats.PunchHolesRemoved != 3 {
		t.Fatalf("PunchHolesRemoved = %d, want 3", stats.PunchHolesRemoved)
	}
	if !stats.GutterShadowFixed {
		t.Fatalf("GutterShadowFixed = false, want true")
	}

	// Verify flatbed black borders were replaced cleanly with paper bg.
	for _, pt := range [][2]int{{380, 4}, {380, h - 4}, {4, 450}} {
		c := cleaned.NRGBAAt(pt[0], pt[1])
		if colorDistSq(c.R, c.G, c.B, bg[0], bg[1], bg[2]) > 25 {
			t.Errorf("border pixel (%d,%d) not cleaned to bg: got %+v, want %+v", pt[0], pt[1], c, paper)
		}
	}

	// Verify all 3 punch holes were removed completely.
	for _, cy := range []int{190, 450, 710} {
		for _, off := range [][2]int{{0, 0}, {8, 0}, {-8, 0}, {0, 8}} {
			c := cleaned.NRGBAAt(42+off[0], cy+off[1])
			if colorDistSq(c.R, c.G, c.B, bg[0], bg[1], bg[2]) > 25 {
				t.Errorf("punch hole pixel (%d,%d) not removed: got %+v, want %+v", 42+off[0], cy+off[1], c, paper)
			}
		}
	}

	// Verify right-edge gutter shadow was brightened back toward paper bg while
	// preserving dark ink contrast inside the shadow band.
	rightPaper := cleaned.NRGBAAt(752, 500)
	if rgbLuminance(rightPaper.R, rightPaper.G, rightPaper.B) < 220 {
		t.Errorf("right gutter shadow not normalized: got %+v, want lum >= 220", rightPaper)
	}
	rightInk := cleaned.NRGBAAt(702, 326)
	if rgbLuminance(rightInk.R, rightInk.G, rightInk.B) > 65 {
		t.Errorf("ink inside right gutter shadow washed out: got %+v, want lum <= 65", rightInk)
	}

	// Verify colored header banner away from edges is 100% untouched.
	for _, pt := range [][2]int{{150, 100}, {370, 100}, {590, 100}} {
		if got := cleaned.NRGBAAt(pt[0], pt[1]); got != navyBanner {
			t.Errorf("colored banner pixel (%d,%d) altered: got %+v, want %+v", pt[0], pt[1], got, navyBanner)
		}
	}

	// Verify body text blocks are intact.
	origInk := physTestCountColorInRect(src, 130, 180, 600, 800, ink, 25)
	cleanInk := physTestCountColorInRect(cleaned, 130, 180, 600, 800, ink, 25)
	if cleanInk != origInk {
		t.Errorf("body text ink count changed: got %d, want %d", cleanInk, origInk)
	}

	// 2. Verify a bullet/letter immediately adjacent to neighboring text in the
	//    left margin is NEVER mistaken for a binder punch hole.
	bulletPage := image.NewNRGBA(image.Rect(0, 0, 600, 500))
	drawFilledRect(bulletPage, 0, 0, 600, 500, paper)
	physTestDrawDisc(bulletPage, 32, 200, 7, ink)           // 15x15 bullet
	drawFakeGlyphStripes(bulletPage, 46, 192, 160, 18, ink) // text right next to bullet
	bulletCleaned, bulletStats := cleanScannerArtifacts(bulletPage, bg)
	if bulletStats.PunchHolesRemoved != 0 {
		t.Errorf("bullet next to text was falsely removed: PunchHolesRemoved=%d", bulletStats.PunchHolesRemoved)
	}
	if got := bulletCleaned.NRGBAAt(32, 200); got != ink {
		t.Errorf("bullet pixel was modified: got %+v, want %+v", got, ink)
	}

	// 3. Verify center book-spine gutter shadow and right-margin 2-hole punch marks.
	spinePage := image.NewNRGBA(image.Rect(0, 0, 700, 500))
	drawFilledRect(spinePage, 0, 0, 700, 500, paper)
	for x := 315; x <= 385; x++ {
		dist := math.Abs(float64(x-350)) / 35.0
		scale := 0.56 + 0.44*dist
		c := color.NRGBA{
			clampByte(float64(paper.R) * scale),
			clampByte(float64(paper.G) * scale),
			clampByte(float64(paper.B) * scale),
			255,
		}
		for y := 0; y < 500; y++ {
			spinePage.SetNRGBA(x, y, c)
		}
	}
	physTestDrawDisc(spinePage, 668, 150, 11, punchDark)
	physTestDrawDisc(spinePage, 668, 350, 11, punchDark)
	spineClean, spineStats := cleanScannerArtifacts(spinePage, bg)
	if !spineStats.GutterShadowFixed {
		t.Errorf("center gutter shadow was not detected/fixed")
	}
	if spineStats.PunchHolesRemoved != 2 {
		t.Errorf("right-margin 2-hole punches: got PunchHolesRemoved=%d, want 2", spineStats.PunchHolesRemoved)
	}
	if c := spineClean.NRGBAAt(350, 250); rgbLuminance(c.R, c.G, c.B) < 220 {
		t.Errorf("center gutter shadow core not normalized: got %+v", c)
	}

	// 4. Verify a thick (>7%) full-bleed dark header cover is NOT stripped as a border,
	//    and a sharp non-gradual gray bar is NOT treated as a gutter shadow.
	coverPage := image.NewNRGBA(image.Rect(0, 0, 600, 500))
	drawFilledRect(coverPage, 0, 0, 600, 500, paper)
	drawFilledRect(coverPage, 0, 0, 600, 80, color.NRGBA{18, 22, 28, 255}) // 16% tall dark cover
	drawFilledRect(coverPage, 560, 0, 600, 500, color.NRGBA{150, 150, 150, 255})
	_, coverStats := cleanScannerArtifacts(coverPage, bg)
	if coverStats.BordersCleaned != 0 {
		t.Errorf("thick 16%% dark cover was falsely cleaned as flatbed border: BordersCleaned=%d", coverStats.BordersCleaned)
	}
	if coverStats.GutterShadowFixed {
		t.Errorf("sharp solid gray vertical bar was falsely treated as gradual gutter shadow")
	}

	// 5. Verify dark-mode slide (rgbLuminance(bg) < 120) is left 100% untouched.
	darkBg := color.NRGBA{20, 24, 34, 255}
	darkSlide := image.NewNRGBA(image.Rect(0, 0, 640, 480))
	drawFilledRect(darkSlide, 0, 0, 640, 480, darkBg)
	drawFilledRect(darkSlide, 0, 0, 640, 16, color.NRGBA{5, 5, 8, 255})
	physTestDrawDisc(darkSlide, 30, 240, 12, color.NRGBA{4, 4, 6, 255})
	drawFakeGlyphStripes(darkSlide, 80, 120, 460, 24, color.NRGBA{242, 244, 248, 255})

	darkClean, darkStats := cleanScannerArtifacts(darkSlide, [3]uint8{darkBg.R, darkBg.G, darkBg.B})
	if darkStats.BordersCleaned != 0 || darkStats.PunchHolesRemoved != 0 || darkStats.GutterShadowFixed {
		t.Errorf("dark-mode slide modified: stats=%+v, want all zero", darkStats)
	}
	for i := range darkSlide.Pix {
		if darkClean.Pix[i] != darkSlide.Pix[i] {
			t.Fatalf("dark-mode slide pixel altered at byte %d", i)
		}
	}
}

func TestScanPhysicalSplitBookSpread(t *testing.T) {
	paper := color.NRGBA{248, 247, 244, 255}
	ink := color.NRGBA{24, 24, 28, 255}
	leftMarker := color.NRGBA{210, 35, 35, 255}
	rightMarker := color.NRGBA{30, 75, 215, 255}

	// 1. Landscape 2-up book spread with crisp blank white center gutter.
	t.Run("BlankWhiteGutter", func(t *testing.T) {
		const w, h = 1000, 640
		spread := image.NewNRGBA(image.Rect(0, 0, w, h))
		drawFilledRect(spread, 0, 0, w, h, paper)

		// Left page content + distinct red block.
		drawFilledRect(spread, 100, 90, 240, 140, leftMarker)
		for row := 0; row < 10; row++ {
			drawFakeGlyphStripes(spread, 60, 175+row*38, 350, 16, ink)
		}
		// Right page content + distinct blue block.
		drawFilledRect(spread, 740, 90, 880, 140, rightMarker)
		for row := 0; row < 10; row++ {
			drawFakeGlyphStripes(spread, 590, 175+row*38, 350, 16, ink)
		}

		halves, halfW, halfH, split := detectAndSplitBookSpread(spread, 842.0, 595.0)
		if !split {
			t.Fatalf("expected split=true for 2-up blank-gutter spread")
		}
		if len(halves) != 2 {
			t.Fatalf("len(halves) = %d, want 2", len(halves))
		}
		if math.Abs(halfW-421.0) > 1e-6 || math.Abs(halfH-595.0) > 1e-6 {
			t.Errorf("returned (halfW, halfH) = (%.2f, %.2f), want (421.00, 595.00)", halfW, halfH)
		}
		lw, rw := halves[0].Bounds().Dx(), halves[1].Bounds().Dx()
		if absInt(lw-rw) > 50 || halves[0].Bounds().Dy() != h || halves[1].Bounds().Dy() != h {
			t.Errorf("unbalanced halves: left=%dx%d right=%dx%d", lw, halves[0].Bounds().Dy(), rw, halves[1].Bounds().Dy())
		}

		// Left content strictly in half 0, right content strictly in half 1.
		if physTestCountColorInRect(halves[0], 0, 0, lw, h, leftMarker, 20) < 4000 {
			t.Errorf("left marker missing from half 0")
		}
		if physTestCountColorInRect(halves[0], 0, 0, lw, h, rightMarker, 20) != 0 {
			t.Errorf("right marker leaked into half 0")
		}
		if physTestCountColorInRect(halves[1], 0, 0, rw, h, rightMarker, 20) < 4000 {
			t.Errorf("right marker missing from half 1")
		}
		if physTestCountColorInRect(halves[1], 0, 0, rw, h, leftMarker, 20) != 0 {
			t.Errorf("left marker leaked into half 1")
		}
	})

	// 2. Landscape 2-up book spread with dark vertical spine crease & shadow valley
	//    bordered on both sides by white inner margins.
	t.Run("DarkSpineCrease", func(t *testing.T) {
		const w, h = 1000, 640
		spread := image.NewNRGBA(image.Rect(0, 0, w, h))
		drawFilledRect(spread, 0, 0, w, h, paper)

		// Left page content (x in 55..395) + red marker.
		drawFilledRect(spread, 90, 95, 220, 145, leftMarker)
		for row := 0; row < 10; row++ {
			drawFakeGlyphStripes(spread, 55, 180+row*38, 335, 16, ink)
		}

		// Dark vertical spine crease + shadow valley at x in 482..518 (center 500),
		// cleanly bordered by white inner margins [395..481] and [519..605].
		for x := 482; x <= 518; x++ {
			dist := math.Abs(float64(x - 500))
			var lum float64
			if dist <= 2 {
				lum = 38.0
			} else {
				tFrac := (dist - 2.0) / 16.0
				lum = 95.0 + 150.0*tFrac
			}
			v := clampByte(lum)
			for y := 0; y < h; y++ {
				spread.SetNRGBA(x, y, color.NRGBA{v, v, v, 255})
			}
		}

		// Right page content (x in 610..945) + blue marker.
		drawFilledRect(spread, 760, 95, 890, 145, rightMarker)
		for row := 0; row < 10; row++ {
			drawFakeGlyphStripes(spread, 610, 180+row*38, 335, 16, ink)
		}

		halves, halfW, halfH, split := detectAndSplitBookSpread(spread, 842.0, 595.0)
		if !split {
			t.Fatalf("expected split=true for 2-up dark-spine spread")
		}
		if len(halves) != 2 {
			t.Fatalf("len(halves) = %d, want 2", len(halves))
		}
		if math.Abs(halfW-421.0) > 1e-6 || math.Abs(halfH-595.0) > 1e-6 {
			t.Errorf("returned (halfW, halfH) = (%.2f, %.2f), want (421.00, 595.00)", halfW, halfH)
		}
		lw, rw := halves[0].Bounds().Dx(), halves[1].Bounds().Dx()
		if absInt(lw-rw) > 40 {
			t.Errorf("unbalanced spine-split halves: lw=%d rw=%d", lw, rw)
		}

		// Verify thin dark spine crease was trimmed off both inner split edges.
		leftInnerEdge := halves[0].NRGBAAt(lw-1, h/2)
		rightInnerEdge := halves[1].NRGBAAt(0, h/2)
		if rgbLuminance(leftInnerEdge.R, leftInnerEdge.G, leftInnerEdge.B) < 200 {
			t.Errorf("dark spine strip not trimmed from left half right edge: got %+v", leftInnerEdge)
		}
		if rgbLuminance(rightInnerEdge.R, rightInnerEdge.G, rightInnerEdge.B) < 200 {
			t.Errorf("dark spine strip not trimmed from right half left edge: got %+v", rightInnerEdge)
		}

		// Verify left/right content stayed strictly separated.
		if physTestCountColorInRect(halves[0], 0, 0, lw, h, leftMarker, 20) < 4000 ||
			physTestCountColorInRect(halves[0], 0, 0, lw, h, rightMarker, 20) != 0 {
			t.Errorf("half 0 content separation failed")
		}
		if physTestCountColorInRect(halves[1], 0, 0, rw, h, rightMarker, 20) < 4000 ||
			physTestCountColorInRect(halves[1], 0, 0, rw, h, leftMarker, 20) != 0 {
			t.Errorf("half 1 content separation failed")
		}
	})

	// 3. Single-page landscape slide with wide centered banner + text crossing
	//    the middle MUST NOT be split.
	t.Run("SingleLandscapeSlideNotSplit", func(t *testing.T) {
		const w, h = 1000, 640
		slide := image.NewNRGBA(image.Rect(0, 0, w, h))
		drawFilledRect(slide, 0, 0, w, h, paper)

		// Wide centered title banner crossing the center.
		drawFilledRect(slide, 100, 55, 900, 125, color.NRGBA{28, 62, 132, 255})
		// Wide centered text lines crossing x in [0.46*w .. 0.54*w].
		for row := 0; row < 8; row++ {
			drawFakeGlyphStripes(slide, 130, 170+row*48, 740, 20, ink)
		}

		halves, halfW, halfH, split := detectAndSplitBookSpread(slide, 792.0, 612.0)
		if split || halves != nil {
			t.Fatalf("single-page landscape slide with centered text/banner was falsely split")
		}
		if halfW != 792.0 || halfH != 612.0 {
			t.Errorf("expected original dims (792, 612) on non-split, got (%.1f, %.1f)", halfW, halfH)
		}
	})

	// 4. Single-page landscape slide with a wide header banner across the center
	//    and two body columns below MUST NOT be split.
	t.Run("SingleSlideWideBannerTwoColumnsNotSplit", func(t *testing.T) {
		const w, h = 1000, 640
		slide := image.NewNRGBA(image.Rect(0, 0, w, h))
		drawFilledRect(slide, 0, 0, w, h, paper)

		drawFilledRect(slide, 80, 45, 920, 110, color.NRGBA{28, 62, 132, 255})
		for row := 0; row < 8; row++ {
			drawFakeGlyphStripes(slide, 80, 165+row*48, 350, 18, ink)
			drawFakeGlyphStripes(slide, 570, 165+row*48, 350, 18, ink)
		}

		if _, _, _, split := detectAndSplitBookSpread(slide, 792.0, 612.0); split {
			t.Fatalf("single-page landscape slide with wide spanning top banner was falsely split")
		}
	})

	// 5. Portrait page MUST NEVER be split even with a blank central gutter.
	t.Run("PortraitNotSplit", func(t *testing.T) {
		const w, h = 600, 820
		portrait := image.NewNRGBA(image.Rect(0, 0, w, h))
		drawFilledRect(portrait, 0, 0, w, h, paper)
		for row := 0; row < 10; row++ {
			drawFakeGlyphStripes(portrait, 40, 100+row*55, 200, 18, ink)
			drawFakeGlyphStripes(portrait, 360, 100+row*55, 200, 18, ink)
		}

		if _, _, _, split := detectAndSplitBookSpread(portrait, 595.0, 842.0); split {
			t.Fatalf("portrait page was falsely split")
		}
	})
}
