package gopdf

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// auditHangGuard is how long an input that once took exponential or
// quadratic time is given to finish. Each such input is sized so the old
// behaviour takes hours, and the guard is generous so that a slow, loaded
// or race-instrumented runner never trips it on the bounded behaviour:
// the assertion is "terminates", not "is fast".
const auditHangGuard = 2 * time.Minute

// auditFinishes runs fn and fails the test if it has not returned within
// auditHangGuard.
func auditFinishes(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(auditHangGuard):
		t.Fatalf("%s did not finish within %v", what, auditHangGuard)
	}
}

// auditPDF assembles a classic-xref PDF from numbered object bodies; object
// 1 is the catalog.
func auditPDF(objs map[int]string) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	n := 0
	for num := range objs {
		n = max(n, num)
	}
	offs := make([]int, n+1)
	for num := 1; num <= n; num++ {
		body, ok := objs[num]
		if !ok {
			continue
		}
		offs[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", n+1)
	for num := 1; num <= n; num++ {
		if _, ok := objs[num]; ok {
			fmt.Fprintf(&buf, "%010d 00000 n \n", offs[num])
		} else {
			buf.WriteString("0000000000 65535 f \n")
		}
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", n+1, xref)
	return buf.Bytes()
}

func auditStream(dict, data string) string {
	return fmt.Sprintf("<< %s /Length %d >>\nstream\n%s\nendstream", dict, len(data)+1, data)
}

// auditDarkIn counts the pixels of img inside r darker than mid grey.
func auditDarkIn(img image.Image, r image.Rectangle) int {
	n := 0
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA); c.R < 128 && c.G < 128 && c.B < 128 {
				n++
			}
		}
	}
	return n
}

// TestAuditPatternFillsComplete verifies that ordinary tiling patterns are
// drawn whole at any resolution, and that one pattern fill never leaves the
// next one on the page flat grey. The hatch's lines run three cells long so
// neighbouring cells join seamlessly, as producers commonly draw them; a fixed
// page-wide budget charged per stroke box ran out part-way up the page.
func TestAuditPatternFillsComplete(t *testing.T) {
	hatch := "0 0 0 RG 1 w -12 -12 m 24 24 l S"
	hatchPat := auditStream("/Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 12 12] /XStep 12 /YStep 12 /Resources << >>", hatch)
	redPat := auditStream("/Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 10 10] /XStep 10 /YStep 10 /Resources << >>", "1 0 0 rg 0 0 10 10 re f")

	page := func(w, h int, content string) []byte {
		return auditPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Resources << /Pattern << /H 5 0 R /R 6 0 R >> >> /Contents 4 0 R >>", w, h),
			4: auditStream("", content),
			5: hatchPat,
			6: redPat,
		})
	}
	// The hatch must cover the top of the page as densely as the bottom.
	evenly := func(t *testing.T, img image.Image) {
		t.Helper()
		b := img.Bounds()
		band := b.Dy() / 5
		top := auditDarkIn(img, image.Rect(0, 0, b.Dx(), band))
		bottom := auditDarkIn(img, image.Rect(0, b.Dy()-band, b.Dx(), b.Dy()))
		if bottom == 0 || float64(top) < 0.8*float64(bottom) {
			t.Fatalf("hatch dark pixels: top fifth %d, bottom fifth %d; want the top drawn as fully as the bottom", top, bottom)
		}
	}

	t.Run("letter at 72 dpi, then a second fill", func(t *testing.T) {
		r := NewReaderOrFail(t, page(612, 792, "/Pattern cs /H scn 0 0 612 792 re f\n/Pattern cs /R scn 100 100 50 50 re f"))
		img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatal(err)
		}
		// Leave the red square out of the band comparison: it sits low on
		// the page and is solid.
		evenly(t, img)
		// The second pattern fill is drawn in its own colour, not the grey
		// stand-in for "could not tile".
		if c := color.NRGBAModel.Convert(img.At(125, 792-125)).(color.NRGBA); c.R < 200 || c.G > 60 || c.B > 60 {
			t.Fatalf("second pattern fill painted %v, want red", c)
		}
	})
	t.Run("small page at 600 dpi", func(t *testing.T) {
		r := NewReaderOrFail(t, page(200, 200, "/Pattern cs /H scn 0 0 200 200 re f"))
		img, err := r.RenderPage(0, RenderOpts{DPI: 600, IncludeVector: true})
		if err != nil {
			t.Fatal(err)
		}
		evenly(t, img)
	})
}

// jpxMultiTileStream builds a lossless codestream of tilesX x tilesY RGB
// tiles of 8x8 samples in `layers` quality layers: every tile carries the
// same picture, all of it in layer 0, followed by empty packets for the
// other layers, as an encoder writes a stream with more layers than data.
func jpxMultiTileStream(t *testing.T, tilesX, tilesY, layers int) ([]byte, [][]int32) {
	t.Helper()
	const tw, th, levels, comps = 8, 8, 2, 3
	planes := make([][]int32, comps)
	for c := range planes {
		planes[c] = make([]int32, tw*th)
		for y := 0; y < th; y++ {
			for x := 0; x < tw; x++ {
				planes[c][y*tw+x] = int32((x*37+y*23+c*71)%256) - 128
			}
		}
	}
	cs := encodeJP2CodestreamLossless(tw, th, planes, levels)
	sot := bytes.Index(cs, []byte{0xFF, 0x90})
	if sot < 0 {
		t.Fatal("encoded codestream has no SOT")
	}
	head := append([]byte(nil), cs[:sot]...)
	siz := bytes.Index(head, []byte{0xFF, 0x51})
	cod := bytes.Index(head, []byte{0xFF, 0x52})
	if siz < 0 || cod < 0 || head[cod+4] != 0 || head[cod+5] != 0 {
		t.Fatal("encoded codestream lacks SIZ/COD, or uses SOP/EPH or a non-LRCP order")
	}
	put32 := func(at, v int) {
		head[at], head[at+1], head[at+2], head[at+3] = byte(v>>24), byte(v>>16), byte(v>>8), byte(v)
	}
	put32(siz+6, tw*tilesX)  // Xsiz
	put32(siz+10, th*tilesY) // Ysiz
	put32(siz+22, tw)        // XTsiz
	put32(siz+26, th)        // YTsiz
	head[cod+6], head[cod+7] = byte(layers>>8), byte(layers)

	body := cs[sot+14 : len(cs)-2]                     // the one tile's packets, after SOT and SOD
	empty := make([]byte, (layers-1)*(levels+1)*comps) // one zero byte per empty packet
	var out bytes.Buffer
	out.Write(head)
	for i := 0; i < tilesX*tilesY; i++ {
		psot := 12 + 2 + len(body) + len(empty)
		out.Write([]byte{0xFF, 0x90, 0, 10, byte(i >> 8), byte(i), byte(psot >> 24), byte(psot >> 16), byte(psot >> 8), byte(psot), 0, 1, 0xFF, 0x93})
		out.Write(body)
		out.Write(empty)
	}
	out.Write([]byte{0xFF, 0xD9})
	return out.Bytes(), planes
}

// TestAuditJPXMultiTileMultiLayerDecodesExactly verifies that a stream of
// many tiles and many layers decodes sample for sample. A packet-step cap
// shared across tiles, never refunded and silent when spent, decoded the
// later tiles of such a stream as blank with no error.
func TestAuditJPXMultiTileMultiLayerDecodesExactly(t *testing.T) {
	const tilesX, tilesY, layers = 32, 32, 150
	cs, planes := jpxMultiTileStream(t, tilesX, tilesY, layers)
	img, err := decodeJPX(cs)
	if err != nil {
		t.Fatalf("decodeJPX: %v", err)
	}
	w, h := 8*tilesX, 8*tilesY
	if img.width != w || img.height != h || len(img.planes) != 3 {
		t.Fatalf("decoded %dx%d with %d planes, want %dx%d with 3", img.width, img.height, len(img.planes), w, h)
	}
	wrong := 0
	for c := 0; c < 3; c++ {
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				if got, want := img.planes[c][y*w+x], planes[c][(y%8)*8+x%8]+128; got != want {
					wrong++
				}
			}
		}
	}
	if wrong != 0 {
		t.Fatalf("%d of %d samples decoded wrong", wrong, 3*w*h)
	}
}

// TestAuditJPXWorkBudgetFailsLoudly verifies that a stream declaring far more
// structure than its bytes can justify is rejected with an error once the
// decoder-wide work budget is spent, rather than decoded part of the way.
// 2,000 one-sample tiles of 16 components at 32 decomposition levels lay out
// a million resolutions from 30 KB.
func TestAuditJPXWorkBudgetFailsLoudly(t *testing.T) {
	const nTiles, nComps = 2000, 16
	var cs bytes.Buffer
	cs.Write([]byte{0xFF, 0x4F})
	cs.Write([]byte{0xFF, 0x51})
	auditPut16(&cs, uint16(38+3*nComps))
	auditPut16(&cs, 0)
	auditPut32(&cs, nTiles) // Xsiz
	auditPut32(&cs, 1)      // Ysiz
	auditPut32(&cs, 0)
	auditPut32(&cs, 0)
	auditPut32(&cs, 1) // XTsiz
	auditPut32(&cs, 1) // YTsiz
	auditPut32(&cs, 0)
	auditPut32(&cs, 0)
	auditPut16(&cs, nComps)
	for i := 0; i < nComps; i++ {
		cs.Write([]byte{7, 1, 1})
	}
	cs.Write([]byte{0xFF, 0x52, 0, 12, 0, 0, 0, 1, 0, 32, 2, 2, 0, 1}) // COD: 1 layer, 32 levels
	cs.Write([]byte{0xFF, 0x5C, 0, 5, 0x41, 0x40, 0x00})               // QCD: derived
	for i := 0; i < nTiles; i++ {
		cs.Write([]byte{0xFF, 0x90, 0, 10, byte(i >> 8), byte(i), 0, 0, 0, 15, 0, 1, 0xFF, 0x93, 0x00})
	}
	cs.Write([]byte{0xFF, 0xD9})

	if _, err := decodeJPX(cs.Bytes()); err == nil {
		t.Fatal("decodeJPX accepted a stream whose layout exceeds the work budget")
	}
	d := &jpxDecoder{tiles: map[int]*jpxTile{}, budget: jpxMaxPartBytes, packetSteps: jpxWorkBudget(cs.Len())}
	if err := d.parse(cs.Bytes()); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := d.decode(&jpxImage{alpha: -1}); err == nil || !d.workOut {
		t.Fatalf("decode error = %v, workOut = %v; want the work budget to have run out", err, d.workOut)
	}
}

// TestAuditJPXTileBudgetScalesWithTile verifies the per-tile structure cap
// grows with the tile, so a large single tile in small precincts and
// code-blocks is not refused by a cap sized for ordinary tiles.
func TestAuditJPXTileBudgetScalesWithTile(t *testing.T) {
	small := &jpxDecoder{xsiz: 256, ysiz: 256, xt: 256, yt: 256, tilesX: 1, tilesY: 1,
		comps: []jpxComp{{depth: 8, dx: 1, dy: 1}}}
	if got := small.tileBudget(&jpxTile{index: 0}); got != jpxMaxPartBytes {
		t.Errorf("small tile budget = %d, want the %d floor", got, jpxMaxPartBytes)
	}
	big := &jpxDecoder{xsiz: 3000, ysiz: 2400, xt: 3000, yt: 2400, tilesX: 1, tilesY: 1,
		comps: []jpxComp{{depth: 8, dx: 1, dy: 1}, {depth: 8, dx: 1, dy: 1}, {depth: 8, dx: 1, dy: 1}}}
	want := min(jpxTileBytesPerSample*3000*2400*3, jpxMaxTileBytes)
	if got := big.tileBudget(&jpxTile{index: 0}); got != want || got <= jpxMaxPartBytes {
		t.Errorf("7.2 MP 3-component tile budget = %d, want %d (above the %d floor)", got, want, jpxMaxPartBytes)
	}
}

// TestAuditOpenTypeCoverageNoCopies verifies that context rules referring
// many times to one large Coverage table share it instead of each holding a
// copy: a 44 KB table of 2,000 offsets to one 20,000-glyph coverage once
// allocated 2,000 copies of it (80 MB), growing with the square of the size.
func TestAuditOpenTypeCoverageNoCopies(t *testing.T) {
	const nOffsets, nGlyphs = 2000, 20000
	var cov bytes.Buffer
	auditPut16(&cov, 1)
	auditPut16(&cov, nGlyphs)
	for i := 0; i < nGlyphs; i++ {
		auditPut16(&cov, uint16(2*i)) // even glyphs 0..39998
	}

	check := func(t *testing.T, name string, inCov []otCoverage) {
		t.Helper()
		if len(inCov) != nOffsets {
			t.Fatalf("%s: %d input coverages, want %d", name, len(inCov), nOffsets)
		}
		last := inCov[nOffsets-1]
		if !last.contains(39998) || last.contains(39997) || last.index(39998) != nGlyphs-1 || last.index(0) != 0 {
			t.Fatalf("%s: coverage lookups wrong: contains(39998)=%v contains(39997)=%v index(39998)=%d",
				name, last.contains(39998), last.contains(39997), last.index(39998))
		}
	}
	allocated := func(fn func()) uint64 {
		var m0, m1 runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m0)
		fn()
		runtime.ReadMemStats(&m1)
		return m1.TotalAlloc - m0.TotalAlloc
	}

	// ChainContext Format 3: no backtrack, 2,000 inputs, no lookahead.
	var chain bytes.Buffer
	auditPut16(&chain, 3)
	auditPut16(&chain, 0)
	auditPut16(&chain, nOffsets)
	covOff := 2 + 2 + 2 + nOffsets*2 + 2 + 2
	for i := 0; i < nOffsets; i++ {
		auditPut16(&chain, uint16(covOff))
	}
	auditPut16(&chain, 0)
	auditPut16(&chain, 0)
	chain.Write(cov.Bytes())
	lk := &gsubLookup{typ: 6}
	if n := allocated(func() {
		parseGSUBChainContextSubtable(chain.Bytes(), 0, lk, &otParseBudget{rem: maxOTLayoutEntries, maxGID: 65535})
	}); n > 4<<20 {
		t.Errorf("ChainContext Format 3 parse allocated %d bytes, want < 4 MiB", n)
	}
	if len(lk.context) != 1 {
		t.Fatalf("ChainContext Format 3 rules = %d, want 1", len(lk.context))
	}
	check(t, "ChainContext Format 3", lk.context[0].inCov)

	// Context Format 3: 2,000 glyph positions, no actions.
	var ctx bytes.Buffer
	auditPut16(&ctx, 3)
	auditPut16(&ctx, nOffsets)
	auditPut16(&ctx, 0)
	covOff = 6 + nOffsets*2
	for i := 0; i < nOffsets; i++ {
		auditPut16(&ctx, uint16(covOff))
	}
	ctx.Write(cov.Bytes())
	lk5 := &gsubLookup{typ: 5}
	if n := allocated(func() {
		parseGSUBContextSubtable(ctx.Bytes(), 0, lk5, &otParseBudget{rem: maxOTLayoutEntries, maxGID: 65535})
	}); n > 4<<20 {
		t.Errorf("Context Format 3 parse allocated %d bytes, want < 4 MiB", n)
	}
	if len(lk5.context) != 1 {
		t.Fatalf("Context Format 3 rules = %d, want 1", len(lk5.context))
	}
	check(t, "Context Format 3", lk5.context[0].inCov)
}

// TestAuditGPOSClassKerningNotTruncated verifies that class-based kerning is
// looked up in place rather than expanded under a pair cap: 600 left glyphs
// against 600 right glyphs is 360,000 pairs, past the 262,144 at which the
// expansion stopped, which cost real fonts ordinary pairs.
func TestAuditGPOSClassKerningNotTruncated(t *testing.T) {
	var sub bytes.Buffer
	auditPut16(&sub, 2)      // PairPos Format 2
	auditPut16(&sub, 24)     // coverage
	auditPut16(&sub, 0x0004) // valueFormat1 = XAdvance
	auditPut16(&sub, 0)      // valueFormat2
	auditPut16(&sub, 34)     // classDef1
	auditPut16(&sub, 44)     // classDef2
	auditPut16(&sub, 2)      // class1Count
	auditPut16(&sub, 2)      // class2Count
	minus40 := int16(-40)
	for _, v := range []int16{0, 0, 0, minus40} { // (0,0) (0,1) (1,0) (1,1)
		auditPut16(&sub, uint16(v))
	}
	for _, rng := range [][3]uint16{
		{2, 1, 600},    // coverage Format 2: glyphs 1..600, from index 0
		{2, 1, 600},    // classDef1 Format 2: glyphs 1..600 are class 1
		{2, 601, 1200}, // classDef2 Format 2: glyphs 601..1200 are class 1
	} {
		auditPut16(&sub, rng[0])
		auditPut16(&sub, 1)
		auditPut16(&sub, rng[1])
		auditPut16(&sub, rng[2])
		if sub.Len() < 34 {
			auditPut16(&sub, 0) // coverage start index
		} else {
			auditPut16(&sub, 1) // class
		}
	}

	var gpos bytes.Buffer
	auditPut16(&gpos, 1)
	auditPut16(&gpos, 0)
	auditPut16(&gpos, 10) // ScriptList
	auditPut16(&gpos, 12) // FeatureList
	auditPut16(&gpos, 26) // LookupList
	auditPut16(&gpos, 0)  // ScriptList: no scripts
	auditPut16(&gpos, 1)  // FeatureList: one feature
	gpos.WriteString("kern")
	auditPut16(&gpos, 8) // feature table at 20
	auditPut16(&gpos, 0) // featureParams
	auditPut16(&gpos, 1) // one lookup
	auditPut16(&gpos, 0) // lookup 0
	auditPut16(&gpos, 1) // LookupList at 26: one lookup
	auditPut16(&gpos, 4) // at 30
	auditPut16(&gpos, 2) // PairPos
	auditPut16(&gpos, 0) // flags
	auditPut16(&gpos, 1) // one subtable
	auditPut16(&gpos, 8) // at 38
	gpos.Write(sub.Bytes())

	f := &ttfFont{numGlyphs: 1300, tables: map[string][]byte{"GPOS": gpos.Bytes()}}
	f.parseGPOSKerning(newOTParseBudget(f.numGlyphs))
	for _, c := range []struct {
		l, r uint16
		want int
	}{
		{1, 601, -40}, {600, 1200, -40}, {300, 900, -40}, // class 1 x class 1, first and last
		{600, 1, 0},   // right glyph in class 0
		{700, 601, 0}, // left glyph not covered
	} {
		if got := f.kerning(c.l, c.r); got != c.want {
			t.Errorf("kerning(%d, %d) = %d, want %d", c.l, c.r, got, c.want)
		}
	}
}

// TestAuditDocMDPCoSignAndTimestampNoFalseViolation verifies that a
// certification with /P 2 is not reported violated by what /P 2 permits: a
// later signature and a document timestamp, each of which adds a signature
// widget. Adding a note annotation is still reported.
func TestAuditDocMDPCoSignAndTimestampNoFalseViolation(t *testing.T) {
	_, signerCert, signerKey, tsaCert, tsaKey := makeLocalSignerAndTSA(t)
	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "Certified contract")
	write := func(u *Updater) []byte {
		t.Helper()
		var b bytes.Buffer
		if _, err := u.WriteTo(&b); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	u := Update(NewReaderOrFail(t, docBytes(t, doc)))
	if err := u.Sign(SignOptions{Certificate: signerCert, Key: signerKey, CertifyPermissions: 2, FieldName: "Certifier"}); err != nil {
		t.Fatal(err)
	}
	certified := write(u)
	u = Update(NewReaderOrFail(t, certified))
	if err := u.Sign(SignOptions{Certificate: signerCert, Key: signerKey, FieldName: "CoSigner"}); err != nil {
		t.Fatal(err)
	}
	coSigned := write(u)
	u = Update(NewReaderOrFail(t, coSigned))
	if err := u.AddDocumentTimestamp(DocumentTimestampOptions{LocalTSA: &LocalTimestampOptions{Certificate: tsaCert, Key: tsaKey}}); err != nil {
		t.Fatal(err)
	}
	stamped := write(u)

	certifier := func(t *testing.T, b []byte) Signature {
		t.Helper()
		for _, s := range NewReaderOrFail(t, b).Signatures() {
			if s.Field == "Certifier" {
				return s
			}
		}
		t.Fatal("certifying signature not found")
		return Signature{}
	}
	for name, b := range map[string][]byte{"co-signed": coSigned, "timestamped": stamped} {
		viols, err := certifier(t, b).VerifyIncrementalChanges()
		if err != nil {
			t.Fatalf("%s: VerifyIncrementalChanges: %v", name, err)
		}
		for _, v := range viols {
			t.Errorf("%s: false DocMDP violation %s: %s", name, v.Code, v.Message)
		}
	}

	// A note is a non-widget annotation, which /P 2 does not permit.
	u = Update(NewReaderOrFail(t, coSigned))
	up, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	up.AddNote(100, 100, "added after certification", NoteOptions{})
	annotated := write(u)
	viols, err := certifier(t, annotated).VerifyIncrementalChanges()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range viols {
		found = found || v.Code == "DOCMDP_ANNOTATIONS_CHANGED"
	}
	if !found {
		t.Errorf("note added under /DocMDP /P 2 not reported: %+v", viols)
	}
}

// TestAuditUpdateOutOfRangeGenXrefRows verifies that an incremental update of
// a malformed source whose xref claims a generation above 65535 still writes
// every cross-reference row at its fixed 20 bytes.
func TestAuditUpdateOutOfRangeGenXrefRows(t *testing.T) {
	raw := auditPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 4 0 R >>",
		4: auditStream("", "0 0 1 rg 10 10 50 50 re f"),
	})
	r := NewReaderOrFail(t, raw)
	e := r.xref[3]
	e.gen = 1_000_000 // what a malformed xref row can claim
	r.xref[3] = e
	u := Update(r)
	if err := u.SetPageRotation(0, 90); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	tail := out.Bytes()[len(raw):]
	at := bytes.LastIndex(tail, []byte("\nxref\n"))
	if at < 0 {
		t.Fatalf("update has no classic xref section:\n%s", tail)
	}
	row := regexp.MustCompile(`^\d{10} \d{5} [nf] \n$`)
	sub := regexp.MustCompile(`^(\d+) (\d+)\n$`)
	lines := strings.SplitAfter(string(tail[at+len("\nxref\n"):]), "\n")
	rows := 0
	for i := 0; i < len(lines) && !strings.HasPrefix(lines[i], "trailer"); i++ {
		m := sub.FindStringSubmatch(lines[i])
		if m == nil {
			t.Fatalf("expected a subsection header, got %q", lines[i])
		}
		var n int
		fmt.Sscan(m[2], &n)
		for k := 0; k < n; k++ {
			i++
			if i >= len(lines) || !row.MatchString(lines[i]) {
				t.Fatalf("xref row %q is not a 20-byte entry", lines[min(i, len(lines)-1)])
			}
			rows++
		}
	}
	if rows == 0 {
		t.Fatal("update wrote no xref rows")
	}
	if rr := NewReaderOrFail(t, out.Bytes()); rr.NumPages() != 1 {
		t.Fatalf("updated NumPages = %d, want 1", rr.NumPages())
	}
}

// TestAuditType3WidthOfMissingRune verifies that a rune a Type 3 font has no
// glyph for measures 0 wide, as the empty /.notdef glyph it is written as
// is laid out by a viewer.
func TestAuditType3WidthOfMissingRune(t *testing.T) {
	doc := New()
	t3 := doc.NewType3Font("T3", 1000)
	t3.AddGlyph('A', 600, nil)
	if got := t3.Font().TextWidth("A\u00e9\u4e2d", 10); got != 6 {
		t.Errorf("TextWidth with two glyph-less runes = %v, want 6 (A alone)", got)
	}
}

// TestAuditImageNamedNoneSpacePaintsNothing verifies that an image whose
// /ColorSpace names a resource holding /Separation /None paints nothing.
func TestAuditImageNamedNoneSpacePaintsNothing(t *testing.T) {
	raw := auditPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 40 40] /Resources << /XObject << /Im 5 0 R >> /ColorSpace << /CSNone [/Separation /None /DeviceGray << /FunctionType 2 /Domain [0 1] /C0 [1] /C1 [0] /N 1 >>] >> >> /Contents 4 0 R >>",
		4: auditStream("", "0 1 0 rg 0 0 40 40 re f q 40 0 0 40 0 0 cm /Im Do Q"),
		5: "<< /Type /XObject /Subtype /Image /Width 2 /Height 2 /BitsPerComponent 8 /ColorSpace /CSNone /Length 4 >>\nstream\n\xff\xff\xff\xff\nendstream",
	})
	img, err := NewReaderOrFail(t, raw).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true})
	if err != nil {
		t.Fatal(err)
	}
	if c := color.NRGBAModel.Convert(img.At(20, 20)).(color.NRGBA); c.R != 0 || c.G != 255 || c.B != 0 {
		t.Fatalf("image in a /Separation /None space painted %v over the green page, want it left green", c)
	}
}
