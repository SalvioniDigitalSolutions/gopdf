package gopdf

import (
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// type3Doc builds a document using a Type 3 font: glyphs drawn as little
// content streams, widths measured in the font's own glyph space.
//
// unitsPerEm sets the font matrix, so a test can check that widths are
// scaled by it rather than assumed to be in 1/1000 em.
func type3Doc(t *testing.T, unitsPerEm float64, text string) []byte {
	t.Helper()
	doc := New()
	doc.Compress = false
	page := doc.AddPage()
	page.SetFont(Helvetica, 10) // ensures a resource dictionary exists

	// Each glyph is a filled square, one per letter used.
	glyph := fmt.Sprintf("%s 0 d0 0 0 %s %s re f\n",
		fl(unitsPerEm*0.6), fl(unitsPerEm*0.6), fl(unitsPerEm*0.6))
	var procs, diffs, widths strings.Builder
	diffs.WriteString("[ 65")
	seen := map[rune]bool{}
	codes := map[rune]byte{}
	next := byte(65)
	for _, r := range text {
		if r == ' ' || seen[r] {
			continue
		}
		seen[r] = true
		codes[r] = next
		next++
	}
	// Emit the glyph names in code order.
	names := make([]string, 0, len(codes))
	order := make([]rune, 0, len(codes))
	for r := range codes {
		order = append(order, r)
	}
	for i := 0; i < len(order); i++ {
		for j := i + 1; j < len(order); j++ {
			if codes[order[j]] < codes[order[i]] {
				order[i], order[j] = order[j], order[i]
			}
		}
	}
	for _, r := range order {
		name := fmt.Sprintf("g%c", r)
		names = append(names, name)
		diffs.WriteString(" /" + name)
		procs.WriteString(fmt.Sprintf("/%s << >>\n", name))
		widths.WriteString(fl(unitsPerEm*0.6) + " ")
	}
	diffs.WriteString(" ]")

	// Build the objects by hand: the writer has no Type 3 API.
	var content strings.Builder
	content.WriteString("BT /T3 20 Tf 1 0 0 1 60 700 Tm (")
	for _, r := range text {
		if r == ' ' {
			continue
		}
		content.WriteByte(codes[r])
	}
	content.WriteString(") Tj ET\n")
	page.prelude = []byte(content.String())

	src := docBytes(t, doc)
	return injectType3(t, src, unitsPerEm, names, widths.String(), diffs.String(), glyph)
}

// injectType3 rewrites a document to carry a Type 3 font named /T3.
func injectType3(t *testing.T, src []byte, unitsPerEm float64,
	names []string, widths, diffs, glyph string) []byte {
	t.Helper()
	r, err := NewReader(src)
	if err != nil {
		t.Fatal(err)
	}
	u := Update(r)

	// One shared procedure stream for every glyph keeps the fixture small.
	procNum := u.add(&rawStream{dict: Dict{}, data: []byte(glyph)})
	procs := Dict{}
	for _, n := range names {
		procs[Name(n)] = Ref{Num: procNum}
	}
	m := 1 / unitsPerEm
	fontNum := u.add(Dict{
		"Type":       Name("Font"),
		"Subtype":    Name("Type3"),
		"FontBBox":   Array{float64(0), float64(0), unitsPerEm, unitsPerEm},
		"FontMatrix": Array{m, float64(0), float64(0), m, float64(0), float64(0)},
		"CharProcs":  procs,
		"Encoding":   Dict{"Type": Name("Encoding"), "Differences": parseDiffs(t, diffs)},
		"FirstChar":  int64(65),
		"LastChar":   int64(65 + len(names) - 1),
		"Widths":     parseWidths(t, widths),
	})

	// Hang it off the page's resources.
	pi := r.pages[0]
	res, _ := r.resolve(pi.resources).(Dict)
	newRes := cloneDict(res)
	fonts, _ := r.resolve(newRes["Font"]).(Dict)
	newFonts := cloneDict(fonts)
	newFonts["T3"] = Ref{Num: fontNum}
	newRes["Font"] = newFonts

	pageDict := cloneDict(pi.dict)
	pageDict["Resources"] = newRes
	num, _ := r.pageObjectNumber(0)
	u.set(num, pageDict)

	return updateBytes(t, u)
}

func parseWidths(t *testing.T, s string) Array {
	t.Helper()
	var out Array
	for _, f := range strings.Fields(s) {
		var v float64
		fmt.Sscanf(f, "%g", &v)
		out = append(out, v)
	}
	return out
}

func parseDiffs(t *testing.T, s string) Array {
	t.Helper()
	var out Array
	for _, f := range strings.Fields(strings.Trim(s, "[] ")) {
		if strings.HasPrefix(f, "/") {
			out = append(out, Name(f[1:]))
			continue
		}
		var v int64
		fmt.Sscanf(f, "%d", &v)
		out = append(out, v)
	}
	return out
}

func updateBytes(t *testing.T, u *Updater) []byte {
	t.Helper()
	var b strings.Builder
	if _, err := u.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	return []byte(b.String())
}

// TestType3WidthsUseTheFontMatrix is the substance: a Type 3 font's
// widths are in its own glyph space, and must be scaled by the font
// matrix rather than assumed to be in 1/1000 em.
func TestType3WidthsUseTheFontMatrix(t *testing.T) {
	// Two fonts drawing the same glyphs, one with a 1000-unit em and one
	// with a 250-unit em. Both must measure the same on the page.
	// The em is chosen so its reciprocal survives the writer's three
	// decimal places, which is a limit of the fixture, not the reader.
	wide := type3Run(t, 1000)
	small := type3Run(t, 250)
	if wide <= 0 {
		t.Fatalf("no advance measured: %v", wide)
	}
	if d := wide - small; d < -0.01 || d > 0.01 {
		t.Errorf("a 1000-unit em measured %v and a 250-unit em %v; the font "+
			"matrix is not being applied", wide, small)
	}
	// 4 glyphs at 0.6 em, 20pt type.
	if want := 4 * 0.6 * 20.0; wide < want-0.5 || wide > want+0.5 {
		t.Errorf("advance = %v, want about %v", wide, want)
	}
}

// type3Run returns the measured advance of the text in a Type 3 fixture.
func type3Run(t *testing.T, unitsPerEm float64) float64 {
	t.Helper()
	data := type3Doc(t, unitsPerEm, "abcd")
	r, err := NewReader(data)
	if err != nil {
		t.Fatal(err)
	}
	doc := New()
	e, err := doc.EditPage(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range e.Runs() {
		if run.FontName == "T3" {
			return run.Width
		}
	}
	t.Fatalf("no run in the Type 3 font; runs are %+v", e.Runs())
	return 0
}

// TestType3GlyphCoverage checks that only codes with a procedure behind
// them are considered usable, so an edit cannot ask for a glyph the font
// does not draw.
func TestType3GlyphCoverage(t *testing.T) {
	data := type3Doc(t, 1000, "abc")
	r, err := NewReader(data)
	if err != nil {
		t.Fatal(err)
	}
	doc := New()
	e, err := doc.EditPage(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	var fi *fontInfo
	for _, run := range e.Runs() {
		if run.FontName == "T3" {
			fi = run.font
		}
	}
	if fi == nil {
		t.Fatal("no Type 3 run found")
	}
	if !fi.type3 {
		t.Error("the font was not recognised as Type 3")
	}
	if len(fi.procs) != 3 {
		t.Errorf("found %d glyph procedures, want 3", len(fi.procs))
	}
	for code := uint32(65); code < 68; code++ {
		if !fi.canUse(code) {
			t.Errorf("code %d has a procedure but is reported unusable", code)
		}
	}
	if fi.canUse(200) {
		t.Error("a code with no procedure should not be usable")
	}
}

func TestType3WidthScaleUnit(t *testing.T) {
	r := &Reader{}
	cases := []struct {
		matrix any
		want   float64
	}{
		{Array{0.001, 0.0, 0.0, 0.001, 0.0, 0.0}, 1},
		{Array{1.0 / 250, 0.0, 0.0, 1.0 / 250, 0.0, 0.0}, 1000.0 / 250},
		{Array{0.0, 0.0, 0.0, 0.0, 0.0, 0.0}, 1}, // degenerate
		{nil, 1},
		{Array{1.0, 2.0}, 1}, // wrong length
	}
	for _, c := range cases {
		got := type3WidthScale(r, Dict{"FontMatrix": c.matrix})
		if d := got - c.want; d < -1e-9 || d > 1e-9 {
			t.Errorf("type3WidthScale(%v) = %v, want %v", c.matrix, got, c.want)
		}
	}
}

// TestType3TextExtracts covers the gap that made Type 3 documents come
// out empty: their glyphs carry names like /ga that mean nothing to a
// name table, and taking those as "no character" blanked the code
// instead of leaving the base encoding in place.
func TestType3TextExtracts(t *testing.T) {
	data := type3Doc(t, 1000, "abcd")
	got := extractAll(t, data)
	// The fixture maps the four glyphs to codes 65..68, so the base
	// encoding reads them back as ABCD.
	if !strings.Contains(got, "ABCD") {
		t.Errorf("Type 3 text did not extract: %q", got)
	}
}

// TestUnknownGlyphNameKeepsBaseEncoding is the same rule stated directly:
// a /Differences entry naming something unrecognisable must not wipe the
// character out.
func TestUnknownGlyphNameKeepsBaseEncoding(t *testing.T) {
	r := &Reader{}
	enc := Dict{"Differences": Array{
		int64(65), Name("g17"), // unrecognisable: keep 'A'
		int64(67), Name("bullet"), // recognisable: becomes •
	}}
	table := simpleEncoding(r, enc, winAnsiRunes)
	if table[65] != 'A' {
		t.Errorf("an unknown glyph name blanked code 65: %q", table[65])
	}
	if table[66] != 'B' {
		t.Errorf("an untouched code changed: %q", table[66])
	}
	if table[67] != '•' {
		t.Errorf("a known glyph name was not applied: %q", table[67])
	}
}

// TestRenderType3Glyphs verifies Type 3 rendering: CharProcs execution,
// FontMatrix scaling, d0 coloured glyphs vs d1 uncoloured glyphs (whose
// internal colour operators are ignored in favour of the enclosing text
// colour), IncludeText gating, and pixel agreement with Poppler's pdftoppm.
func TestRenderType3Glyphs(t *testing.T) {
	// Basic Type 3 fixture: 4 filled squares at (60, 700) in PDF space, 20pt.
	data1000 := type3Doc(t, 1000, "abcd")
	r1000 := NewReaderOrFail(t, data1000)

	// Text only (IncludeVector: false) must still paint Type 3 glyphs.
	img, rep, err := r1000.RenderPageDetail(0, RenderOpts{DPI: 150, IncludeText: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Glyphs != 4 || rep.Missing != 0 {
		t.Errorf("report = %+v, want Glyphs=4 Missing=0", rep)
	}
	// Each glyph is 0.6*20 = 12pt wide/tall starting at PDF (60, 700), so top-left
	// page coords are x in [60, 108], y in [841.89-712, 841.89-700] ≈ [129.9, 141.9].
	pr, pg, pb, _ := at(t, img, 150, 66, 841.89-706)
	if pr > 20 || pg > 20 || pb > 20 {
		t.Errorf("first Type 3 glyph pixel = (%d,%d,%d), want black", pr, pg, pb)
	}
	pr, pg, pb, _ = at(t, img, 150, 102, 841.89-706)
	if pr > 20 || pg > 20 || pb > 20 {
		t.Errorf("fourth Type 3 glyph pixel = (%d,%d,%d), want black", pr, pg, pb)
	}

	// With IncludeText: false, Type 3 glyphs must not be drawn.
	noText, repNo, err := r1000.RenderPageDetail(0, RenderOpts{DPI: 150, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	if repNo.Glyphs != 0 {
		t.Errorf("IncludeText=false drew %d glyphs", repNo.Glyphs)
	}
	pr, pg, pb, _ = at(t, noText, 150, 66, 841.89-706)
	if pr < 250 || pg < 250 || pb < 250 {
		t.Errorf("IncludeText=false painted Type 3 glyph: (%d,%d,%d)", pr, pg, pb)
	}

	// Different FontMatrix (250-unit em) must land on the exact same pixels.
	r250 := NewReaderOrFail(t, type3Doc(t, 250, "abcd"))
	img250, rep250, err := r250.RenderPageDetail(0, RenderOpts{DPI: 150, IncludeText: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep250.Glyphs != 4 || rep250.Missing != 0 {
		t.Errorf("250-unit em report = %+v", rep250)
	}
	pr, pg, pb, _ = at(t, img250, 150, 102, 841.89-706)
	if pr > 20 || pg > 20 || pb > 20 {
		t.Errorf("250-unit em fourth glyph pixel = (%d,%d,%d), want black", pr, pg, pb)
	}

	// Build a Type 3 font with one d0 (coloured: paints red despite blue text
	// colour) and one d1 (uncoloured: tries to set green, which must be ignored
	// so it paints in the enclosing blue text colour).
	doc := New()
	doc.Compress = false
	p := doc.AddPage()
	p.SetFont(Helvetica, 10)
	p.prelude = []byte("0 0 1 rg BT /T3 40 Tf 1 0 0 1 100 600 Tm (AB) Tj ET\n")
	src := docBytes(t, doc)
	r := NewReaderOrFail(t, src)
	u := Update(r)
	procA := u.add(&rawStream{dict: Dict{}, data: []byte("1000 0 d0 1 0 0 rg 100 100 800 800 re f\n")})
	procB := u.add(&rawStream{dict: Dict{}, data: []byte("1000 0 0 0 1000 1000 d1 0 1 0 rg 100 100 800 800 re f\n")})
	fontNum := u.add(Dict{
		"Type":       Name("Font"),
		"Subtype":    Name("Type3"),
		"FontBBox":   Array{0.0, 0.0, 1000.0, 1000.0},
		"FontMatrix": Array{0.001, 0.0, 0.0, 0.001, 0.0, 0.0},
		"CharProcs":  Dict{"A": Ref{Num: procA}, "B": Ref{Num: procB}},
		"Encoding":   Name("WinAnsiEncoding"),
		"FirstChar":  int64(65),
		"LastChar":   int64(66),
		"Widths":     Array{1000.0, 1000.0},
	})
	pi := r.pages[0]
	res, _ := r.resolve(pi.resources).(Dict)
	newRes := cloneDict(res)
	fonts, _ := r.resolve(newRes["Font"]).(Dict)
	newFonts := cloneDict(fonts)
	newFonts["T3"] = Ref{Num: fontNum}
	newRes["Font"] = newFonts
	pageDict := cloneDict(pi.dict)
	pageDict["Resources"] = newRes
	num, _ := r.pageObjectNumber(0)
	u.set(num, pageDict)
	colorPDF := updateBytes(t, u)

	rc := NewReaderOrFail(t, colorPDF)
	cImg, cRep, err := rc.RenderPageDetail(0, RenderOpts{DPI: 150, IncludeText: true})
	if err != nil {
		t.Fatal(err)
	}
	if cRep.Glyphs != 2 || cRep.Missing != 0 {
		t.Fatalf("d0/d1 report = %+v, want 2 drawn, 0 missing", cRep)
	}
	// Glyph A (d0) is at PDF x=[104..136], y=[604..636] -> red.
	ar, ag, ab, _ := at(t, cImg, 150, 120, 841.89-620)
	if !near(ar, 255, 5) || !near(ag, 0, 5) || !near(ab, 0, 5) {
		t.Errorf("d0 glyph A = (%d,%d,%d), want red (255,0,0)", ar, ag, ab)
	}
	// Glyph B (d1) is at PDF x=[144..176], y=[604..636] -> blue (outer fill colour).
	br, bg, bb, _ := at(t, cImg, 150, 160, 841.89-620)
	if !near(br, 0, 5) || !near(bg, 0, 5) || !near(bb, 255, 5) {
		t.Errorf("d1 glyph B = (%d,%d,%d), want blue (0,0,255)", br, bg, bb)
	}

	// Cross-check against Poppler's pdftoppm when available.
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		pdfPath := filepath.Join(dir, "t3.pdf")
		if err := os.WriteFile(pdfPath, colorPDF, 0o600); err != nil {
			t.Fatal(err)
		}
		outBase := filepath.Join(dir, "page")
		if out, err := exec.Command(pdftoppm, "-png", "-r", "150", pdfPath, outBase).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm failed: %v\n%s", err, out)
		}
		f, err := os.Open(outBase + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		popImg, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		par, pag, pab, _ := at(t, popImg, 150, 120, 841.89-620)
		if !near(ar, par, 5) || !near(ag, pag, 5) || !near(ab, pab, 5) {
			t.Errorf("d0 glyph A disagrees with Poppler: got (%d,%d,%d) vs (%d,%d,%d)", ar, ag, ab, par, pag, pab)
		}
		// ISO 32000-1 §9.6.5 forbids colour operators inside a d1 glyph; gopdf
		// ignores the embedded "0 1 0 rg" and paints in the enclosing blue fill
		// colour (verified above). Poppler 24.02 paints nothing at all for such
		// a d1 glyph (white background), whereas newer Poppler versions paint
		// blue; only compare against Poppler when Poppler renders the glyph.
		pbr, pbg, pbb, _ := at(t, popImg, 150, 160, 841.89-620)
		if !near(pbr, 255, 5) || !near(pbg, 255, 5) || !near(pbb, 255, 5) {
			if !near(br, pbr, 5) || !near(bg, pbg, 5) || !near(bb, pbb, 5) {
				t.Errorf("d1 glyph B disagrees with Poppler: got (%d,%d,%d) vs (%d,%d,%d)", br, bg, bb, pbr, pbg, pbb)
			}
		}
	}
}
