package gopdf

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"testing"
)

// FuzzParseTTF throws arbitrary bytes at the TrueType parser and, when
// something parses, exercises measurement, subsetting and re-parsing.
// The parser must reject garbage with an error, never a panic.
func FuzzParseTTF(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	f.Add([]byte("ttcf\x00\x01\x00\x00\x00\x00\x00\x01\x00\x00\x00\x0c"))
	f.Add([]byte("OTTO\x00\x00\x00\x00\x00\x00\x00\x00"))
	// Seed with a clean synthetic minimal TrueType font so the mutator
	// reaches parsing, measurement, and subsetting deterministically on
	// every platform without embedding proprietary system fonts.
	if synth := buildFuzzMinimalTTF(); len(synth) > 0 {
		f.Add(synth)
	}
	if synthOTF := buildFuzzMinimalOTF(); len(synthOTF) > 0 {
		f.Add(synthOTF)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			return // keep per-exec cost bounded
		}
		ttf, err := parseTTF(data)
		if err != nil {
			return
		}
		font := &Font{name: "Fuzz", ttf: ttf}
		font.TextWidth("Hello, wörld! �", 12)
		used := map[uint16]bool{0: true}
		for _, r := range "ABC" {
			used[ttf.cmap[r]] = true
		}
		sub, err := ttf.subset(used)
		if err != nil {
			return
		}
		if _, err := parseTTF(sub); err != nil {
			t.Errorf("subset of valid font does not reparse: %v", err)
		}
	})
}

// FuzzReader throws arbitrary bytes at the PDF parser. Whatever parses is
// also pushed through text extraction, metadata, and a page import — none
// of which may panic or hang.
func FuzzReader(f *testing.F) {
	small := New()
	sp := small.AddPage()
	sp.SetFont(Helvetica, 10)
	sp.Text(50, 50, "seed (text) \\ with — specials")
	sp.LinkURL(10, 10, 40, 12, "https://example.com")
	small.Compress = false
	var buf bytes.Buffer
	if _, err := small.WriteTo(&buf); err == nil {
		f.Add(buf.Bytes())
	}
	f.Add(buildXrefStreamPDF())
	f.Add(formFixture())
	f.Add([]byte("%PDF-1.4\nstartxref\n0\n%%EOF"))

	// An encrypted document (empty user password) so the mutator reaches
	// the decryption paths.
	enc := New()
	enc.Encrypt("", "owner", AllowAll, AES128)
	ep := enc.AddPage()
	ep.SetFont(Helvetica, 10)
	ep.Text(50, 50, "encrypted seed")
	var encBuf bytes.Buffer
	if _, err := enc.WriteTo(&encBuf); err == nil {
		f.Add(encBuf.Bytes())
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			return
		}
		r, err := NewReader(data)
		if err != nil {
			return
		}
		r.Info()
		for i := 0; i < r.NumPages() && i < 8; i++ {
			r.PageSize(i)
			r.PageText(i)
		}
		// Form discovery walks an attacker-controlled field tree.
		fields := r.FormFields()
		values := make(map[string]string, len(fields))
		for i, fl := range fields {
			if i >= 4 {
				break
			}
			values[fl.Name] = "x"
		}
		filler := New()
		if _, err := filler.FillForm(r, values); err == nil {
			filler.WriteTo(io.Discard)
		}
		keeper := New()
		if _, err := keeper.FillFormInteractive(r, values); err == nil {
			keeper.WriteTo(io.Discard)
		}
		// An incremental update rewrites objects of the original file.
		u := Update(r)
		if page, err := u.Page(0); err == nil {
			page.ReplaceText("e", "a")
			page.ReplaceTextReflow("1", "2")
		}
		u.SetFormValues(values)
		u.SetPageRotation(0, 90)
		u.SetInfo(Info{Title: "fuzz"})
		r.Annotations(0)
		if imgs, err := r.PageImages(0); err == nil {
			for i, im := range imgs {
				if i >= 3 {
					break
				}
				im.Decode()
			}
		}
		u.RemoveAnnotations(0, func(a Annotation) bool { return a.Type == AnnotText })
		if r.NumPages() > 1 {
			u.MovePage(r.NumPages()-1, 0)
		}
		u.WriteTo(io.Discard)
		doc := New()
		if _, err := doc.ImportPage(r, 0); err == nil {
			doc.WriteTo(io.Discard)
		}
		// Editing walks the content stream token by token and rewrites
		// it; neither the scanner nor the splicer may panic.
		ed := New()
		if page, err := ed.EditPage(r, 0); err == nil {
			for _, run := range page.Runs() {
				_ = run.Text
			}
			for _, b := range page.Blocks() {
				_ = b.Text
			}
			page.SetFitMode(FitScale)
			page.ReplaceText("e", "a")
			page.SetMaxExtraLines(2)
			page.ReplaceTextReflow("1", "22")
			ed.WriteTo(io.Discard)
		}
	})
}

// FuzzParseCFF throws arbitrary bytes at the CFF parser and, when
// something parses, walks the charstrings for outlines and widths.
//
// A CFF is a nest of indexes holding offsets into each other, and every
// one of those offsets comes from the file: an index whose count says a
// thousand entries in twenty bytes, a charstring whose subroutine calls
// itself, a private dictionary pointing past the end. None of that may
// be a panic, and none of it may run for ever.
func FuzzParseCFF(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 0, 4, 1})             // a bare, plausible header
	f.Add([]byte{1, 0, 4, 4, 0, 0, 0, 0}) // and one with an empty index
	if cff := buildFuzzMinimalCFF(); len(cff) > 0 {
		f.Add(cff)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		out, err := parseCFFOutlines(data)
		if err != nil || out == nil {
			return
		}
		n := out.numGlyphs()
		if n > 2000 {
			n = 2000
		}
		for gid := 0; gid < n; gid++ {
			out.outline(uint16(gid))
			out.gidForCID(uint16(gid))
		}
	})
}

// FuzzTokenizeContent throws arbitrary bytes at the content-stream
// lexer. Every editing path in this package starts by tokenizing a
// stream somebody else wrote, and the spans it reports are used to cut
// that stream up — so a span outside the input would splice from
// nowhere.
func FuzzTokenizeContent(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("BT /F1 12 Tf (hi) Tj ET"))
	f.Add([]byte("[ (a) -20 (b) ] TJ"))
	f.Add([]byte("<</A 1>> BDC q 1 0 0 1 0 0 cm Q EMC"))
	f.Add([]byte("(unterminated"))
	f.Add([]byte("<0102"))
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, tok := range tokenizeContent(data) {
			if tok.start < 0 || tok.end > len(data) || tok.start > tok.end {
				t.Fatalf("token span [%d,%d) is outside %d bytes",
					tok.start, tok.end, len(data))
			}
		}
	})
}

// FuzzToUnicodeCMap throws arbitrary bytes at the CMap parser, which
// decides what a character code means. It is reached from every
// document that carries a /ToUnicode, and it has found a
// denial-of-service before.
func FuzzToUnicodeCMap(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("1 beginbfchar <20> <0041> endbfchar"))
	f.Add([]byte("1 beginbfrange <20> <7e> <0041> endbfrange"))
	f.Add([]byte("2 begincidrange <0000> <ffff> 0 endcidrange"))
	f.Add([]byte("beginbfchar <20> [<0041> <0042>] endbfchar"))
	f.Fuzz(func(t *testing.T, data []byte) {
		for code, text := range parseToUnicodeCMap(data) {
			// A mapping to an enormous string from a two-byte code would
			// mean the parser had been talked into building one.
			if len(text) > 4096 {
				t.Fatalf("code %d maps to %d bytes", code, len(text))
			}
		}
	})
}

// FuzzFilters throws arbitrary bytes at the stream decoders. They are
// the first thing to touch a hostile file: the bytes arrive compressed
// and something has to expand them before anything else can look.
func FuzzFilters(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("~>"))
	f.Add([]byte("z~>"))
	f.Add([]byte{0x80, 0x01, 0x02})
	f.Add([]byte("!!!!!~>"))
	f.Fuzz(func(t *testing.T, data []byte) {
		ascii85Decode(data)
		runLengthDecode(data)
		// The predictors read their configuration from the document, so
		// a few plausible shapes are tried against the same bytes.
		for _, parm := range []Dict{
			{"Predictor": int64(12), "Columns": int64(4)},
			{"Predictor": int64(15), "Columns": int64(1), "Colors": int64(3)},
			{"Predictor": int64(2), "Columns": int64(8), "BitsPerComponent": int64(4)},
		} {
			applyPredictor(data, parm, nil)
		}
	})
}

// FuzzJBIG2 throws arbitrary bytes at the JBIG2 decoder, which reads a
// segment header giving lengths and counts and then believes them.
func FuzzJBIG2(f *testing.F) {
	f.Add([]byte{}, []byte{})
	f.Add([]byte{0, 0, 0, 1, 0x30, 0, 1, 0}, []byte{})
	// A valid stream of every kind the decoder reads, so mutation starts
	// from inside each decoding path instead of having to find it.
	for _, c := range jbig2Cases() {
		f.Add(c.data, c.globals)
	}
	f.Fuzz(func(t *testing.T, data, globals []byte) {
		// The size is bounded so a fuzz case cannot ask for a gigabyte
		// of bitmap; what is under test is the parsing, not the limit.
		decodeJBIG2(data, globals, 64, 64)
	})
}

// FuzzCalculator feeds arbitrary text to the calculator-function
// compiler and runs whatever compiles. A program has no loops, so one
// that compiles must finish, with as many outputs as its range has.
func FuzzCalculator(f *testing.F) {
	f.Add([]byte("{ dup 0.5 mul exch 1 exch sub }"), 0.5, 0.25)
	f.Add([]byte("{ 2 copy gt { exch } if pop 16#FF and 3 -1 roll }"), 1.0, 0.0)
	f.Add([]byte("{ 360 mul sin 2 div 0.5 add dup 0 lt { neg } { 2 index atan } ifelse }"), 0.1, 0.9)
	f.Add([]byte("{ { { { } if } if } if }"), 0.0, 0.0)
	f.Add([]byte("{ 1000000 copy 99999 -7 roll 1e308 dup mul }"), 0.0, 1.0)
	f.Fuzz(func(t *testing.T, prog []byte, a, b float64) {
		steps, ok := compileCalculator(prog)
		if !ok {
			return
		}
		fn := &calculator{prog: steps, domain: []float64{0, 1, 0, 1}, rng: []float64{0, 1, -1, 1, 0, 255}}
		out := fn.evalN([]float64{a, b})
		if len(out) != 3 {
			t.Fatalf("%d outputs, want 3", len(out))
		}
		for i, v := range out {
			if v != v || v < fn.rng[2*i] || v > fn.rng[2*i+1] {
				t.Fatalf("output %d = %v, outside its range", i, v)
			}
		}
	})
}

// FuzzJPX throws arbitrary bytes at the JPEG 2000 decoder. Everything
// about a picture's shape — its size, its tiles, how many resolutions,
// how small the code-blocks and precincts are, how many layers — is a
// number in the stream, and the packets that follow say how many bytes
// each code-block is owed. None of it may be a panic, and none of it
// may be taken at its word for how much to allocate or how long to run.
func FuzzJPX(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0xFF, 0x4F, 0xFF, 0x51})
	for _, name := range []string{"ll_grey.j2k", "ll_colour.jp2", "tiles_lossy.j2k",
		"style_all.j2k", "stretches.j2k", "region.j2k", "sop_eph.j2k", "dot.j2k"} {
		if data, err := os.ReadFile("testdata/jpx/" + name); err == nil {
			f.Add(data)
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		// A stream may honestly declare a picture of tens of millions of
		// samples, and decoding one takes a second and a quarter of a
		// gigabyte. That is the decoder working as meant, tested on its
		// own; here it would only mean a few slow inputs a second
		// instead of thousands of quick ones.
		if w, h, ok := jpxSize(data); ok && w*h > 1<<14 {
			return
		}
		if i := bytes.Index(data, []byte{0xFF, 0x4F, 0xFF, 0x51}); i >= 0 && len(data) >= i+44 &&
			binary.BigEndian.Uint16(data[i+42:]) > 4 {
			return // nor one in dozens of components
		}
		img, err := decodeJPX(data)
		if err != nil {
			return
		}
		if img.width <= 0 || img.height <= 0 || len(img.planes) == 0 {
			t.Fatalf("a picture of %dx%d in %d components", img.width, img.height, len(img.planes))
		}
		for _, p := range img.planes {
			if len(p) != img.width*img.height {
				t.Fatalf("a plane of %d samples for %dx%d", len(p), img.width, img.height)
			}
		}
	})
}

// FuzzParseType1 throws arbitrary bytes at the Type 1 font program parser
// and, when something parses, executes its charstrings. Neither the
// PostScript header/Private scanner nor the charstring interpreter may
// panic or run indefinitely.
func FuzzParseType1(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("%!PS-AdobeFont-1.0\ncurrentfile eexec\n"))
	hdr, bin, trl, pfa, pfb := buildSyntheticType1(4, true)
	f.Add(append(append(append([]byte(nil), hdr...), bin...), trl...))
	f.Add(pfa)
	f.Add(pfb)
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			return
		}
		t1, err := parseType1Outlines(data, 0, 0)
		if err != nil || t1 == nil {
			return
		}
		n := t1.numGlyphs()
		if n > 2000 {
			n = 2000
		}
		for gid := 0; gid < n; gid++ {
			t1.outline(uint16(gid))
		}
	})
}

// FuzzParseICC throws arbitrary bytes at the ICC v2/v4 profile parser and
// evaluates a handful of sample device colours when a profile parses.
func FuzzParseICC(f *testing.F) {
	f.Add([]byte{})
	f.Add(buildSyntheticSRGBICC(false))
	f.Add(makeICCProfile(2, "GRAY", "XYZ ", map[string][]byte{"kTRC": makeICCCurvGamma(2.2)}))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 2<<20 {
			return
		}
		p, err := parseICCProfile(data)
		if err != nil || p == nil {
			return
		}
		sample := []float64{0, 0.25, 0.5, 0.75, 1.0}
		for _, v := range [][]float64{
			{0, 0, 0, 0},
			{1, 1, 1, 1},
			{0.2, 0.5, 0.8, 0.1},
			sample[:p.channels],
		} {
			rgb := p.toRGB(v)
			for i := 0; i < 3; i++ {
				if rgb[i] < 0 || rgb[i] > 1 {
					t.Fatalf("ICC toRGB(%v) out of [0,1]: %v", v, rgb)
				}
			}
		}
	})
}

// buildFuzzMinimalTTF builds a small, valid synthetic TrueType font mapping
// ASCII 'A'..'C' to simple rectangular glyphs so FuzzParseTTF reaches parsing
// and subsetting without embedding proprietary system fonts.
func buildFuzzMinimalTTF() []byte {
	// Format 4 cmap mapping U+0041..U+0043 ('A'..'C') -> GID 1..3.
	var cmap bytes.Buffer
	// cmap header: version=0, numTables=1
	binary.Write(&cmap, binary.BigEndian, uint16(0))
	binary.Write(&cmap, binary.BigEndian, uint16(1))
	// platformID=3 (Windows), encodingID=1 (Unicode BMP), offset=12
	binary.Write(&cmap, binary.BigEndian, uint16(3))
	binary.Write(&cmap, binary.BigEndian, uint16(1))
	binary.Write(&cmap, binary.BigEndian, uint32(12))
	// Format 4 subtable: segCount=2 (['A'..'C'] and sentinel 0xFFFF).
	binary.Write(&cmap, binary.BigEndian, uint16(4))  // format
	binary.Write(&cmap, binary.BigEndian, uint16(32)) // length
	binary.Write(&cmap, binary.BigEndian, uint16(0))  // language
	binary.Write(&cmap, binary.BigEndian, uint16(4))  // segCountX2
	binary.Write(&cmap, binary.BigEndian, uint16(4))  // searchRange
	binary.Write(&cmap, binary.BigEndian, uint16(1))  // entrySelector
	binary.Write(&cmap, binary.BigEndian, uint16(0))  // rangeShift
	binary.Write(&cmap, binary.BigEndian, uint16('C'))
	binary.Write(&cmap, binary.BigEndian, uint16(0xFFFF))
	binary.Write(&cmap, binary.BigEndian, uint16(0)) // reservedPad
	binary.Write(&cmap, binary.BigEndian, uint16('A'))
	binary.Write(&cmap, binary.BigEndian, uint16(0xFFFF))
	binary.Write(&cmap, binary.BigEndian, int16(1-'A'))
	binary.Write(&cmap, binary.BigEndian, int16(1))
	binary.Write(&cmap, binary.BigEndian, uint16(0))
	binary.Write(&cmap, binary.BigEndian, uint16(0))

	head := make([]byte, 54)
	binary.BigEndian.PutUint32(head[0:], 0x00010000)
	binary.BigEndian.PutUint16(head[18:], 1000)
	binary.BigEndian.PutUint16(head[50:], 0) // short loca
	maxp := make([]byte, 6)
	binary.BigEndian.PutUint32(maxp[0:], 0x00005000)
	binary.BigEndian.PutUint16(maxp[4:], 4)
	hhea := make([]byte, 36)
	binary.BigEndian.PutUint32(hhea[0:], 0x00010000)
	binary.BigEndian.PutUint16(hhea[4:], 800)
	binary.BigEndian.PutUint16(hhea[6:], uint16(65336)) // -200
	binary.BigEndian.PutUint16(hhea[34:], 4)
	hmtx := make([]byte, 16)
	for i := 0; i < 4; i++ {
		binary.BigEndian.PutUint16(hmtx[i*4:], 500)
	}
	// Minimal 1-contour 3-point triangle glyph (24 bytes, padded to 4-byte boundary).
	glyph := []byte{
		0, 1, // numberOfContours = 1
		0, 0, 0, 0, 1, 0, 1, 0, // xMin=0, yMin=0, xMax=256, yMax=256
		0, 2, // endPtsOfContours[0] = 2 (3 points)
		0, 0, // instructionLength = 0
		0x33, 0x33, 0x33, // flags: onCurve + xShort + yShort + xSamePos + ySamePos
		0, 100, 0, // dx: 0, +100, 0
		0, 0, 100, // dy: 0, 0, +100
		0, // pad to 24 bytes (even for short loca)
	}
	var glyf bytes.Buffer
	loca := make([]byte, 5*2)
	for i := 0; i < 4; i++ {
		binary.BigEndian.PutUint16(loca[i*2:], uint16(glyf.Len()/2))
		glyf.Write(glyph)
	}
	binary.BigEndian.PutUint16(loca[8:], uint16(glyf.Len()/2))
	return buildMinimalSFNT(0x00010000, map[string][]byte{
		"head": head,
		"maxp": maxp,
		"hhea": hhea,
		"hmtx": hmtx,
		"loca": loca,
		"glyf": glyf.Bytes(),
		"cmap": cmap.Bytes(),
	})
}

// buildFuzzMinimalCFF builds a valid minimal 2-glyph CFF1 program (.notdef + 'A').
func buildFuzzMinimalCFF() []byte {
	cffIndex := func(items [][]byte) []byte {
		var b bytes.Buffer
		binary.Write(&b, binary.BigEndian, uint16(len(items)))
		if len(items) == 0 {
			return b.Bytes()
		}
		b.WriteByte(1) // offSize = 1
		off := byte(1)
		b.WriteByte(off)
		for _, it := range items {
			off += byte(len(it))
			b.WriteByte(off)
		}
		for _, it := range items {
			b.Write(it)
		}
		return b.Bytes()
	}
	cffInt := func(v int) []byte {
		if v >= -107 && v <= 107 {
			return []byte{byte(v + 139)}
		}
		return []byte{28, byte(v >> 8), byte(v)}
	}
	header := []byte{1, 0, 4, 1}
	nameIdx := cffIndex([][]byte{[]byte("FuzzCFF")})
	stringIdx := cffIndex(nil)
	gsubrIdx := cffIndex(nil)
	// Two minimal Type 2 charstrings (endchar = 14).
	csIdx := cffIndex([][]byte{{14}, {14}})
	charset := []byte{0, 0, 34} // format 0: GID 1 -> SID 34 ('A')
	privDict := []byte{139, 20} // defaultWidthX = 0
	// Two-pass Top DICT with exact offsets for charset(15), CharStrings(17), Private(18).
	buildTop := func(csOff, chOff, pOff int) []byte {
		var td bytes.Buffer
		td.Write(cffInt(chOff))
		td.WriteByte(15)
		td.Write(cffInt(csOff))
		td.WriteByte(17)
		td.Write(cffInt(len(privDict)))
		td.Write(cffInt(pOff))
		td.WriteByte(18)
		return cffIndex([][]byte{td.Bytes()})
	}
	topIdx := buildTop(100, 100, 100)
	for pass := 0; pass < 3; pass++ {
		base := len(header) + len(nameIdx) + len(topIdx) + len(stringIdx) + len(gsubrIdx)
		chOff := base
		csOff := chOff + len(charset)
		pOff := csOff + len(csIdx)
		topIdx = buildTop(csOff, chOff, pOff)
	}
	var out bytes.Buffer
	out.Write(header)
	out.Write(nameIdx)
	out.Write(topIdx)
	out.Write(stringIdx)
	out.Write(gsubrIdx)
	out.Write(charset)
	out.Write(csIdx)
	out.Write(privDict)
	return out.Bytes()
}

// buildFuzzMinimalOTF wraps buildFuzzMinimalCFF into a minimal valid 'OTTO' OTF.
func buildFuzzMinimalOTF() []byte {
	head := make([]byte, 54)
	binary.BigEndian.PutUint32(head[0:], 0x00010000)
	binary.BigEndian.PutUint16(head[18:], 1000)
	maxp := make([]byte, 6)
	binary.BigEndian.PutUint32(maxp[0:], 0x00005000)
	binary.BigEndian.PutUint16(maxp[4:], 2)
	hhea := make([]byte, 36)
	binary.BigEndian.PutUint32(hhea[0:], 0x00010000)
	binary.BigEndian.PutUint16(hhea[4:], 800)
	binary.BigEndian.PutUint16(hhea[6:], uint16(65336)) // -200
	binary.BigEndian.PutUint16(hhea[34:], 2)
	hmtx := make([]byte, 8)
	binary.BigEndian.PutUint16(hmtx[0:], 500)
	binary.BigEndian.PutUint16(hmtx[4:], 600)
	var cmap bytes.Buffer
	binary.Write(&cmap, binary.BigEndian, uint16(0))
	binary.Write(&cmap, binary.BigEndian, uint16(1))
	binary.Write(&cmap, binary.BigEndian, uint16(3))
	binary.Write(&cmap, binary.BigEndian, uint16(1))
	binary.Write(&cmap, binary.BigEndian, uint32(12))
	binary.Write(&cmap, binary.BigEndian, uint16(4))
	binary.Write(&cmap, binary.BigEndian, uint16(32))
	binary.Write(&cmap, binary.BigEndian, uint16(0))
	binary.Write(&cmap, binary.BigEndian, uint16(4))
	binary.Write(&cmap, binary.BigEndian, uint16(4))
	binary.Write(&cmap, binary.BigEndian, uint16(1))
	binary.Write(&cmap, binary.BigEndian, uint16(0))
	binary.Write(&cmap, binary.BigEndian, uint16('A'))
	binary.Write(&cmap, binary.BigEndian, uint16(0xFFFF))
	binary.Write(&cmap, binary.BigEndian, uint16(0))
	binary.Write(&cmap, binary.BigEndian, uint16('A'))
	binary.Write(&cmap, binary.BigEndian, uint16(0xFFFF))
	binary.Write(&cmap, binary.BigEndian, int16(1-'A'))
	binary.Write(&cmap, binary.BigEndian, int16(1))
	binary.Write(&cmap, binary.BigEndian, uint16(0))
	binary.Write(&cmap, binary.BigEndian, uint16(0))
	return buildMinimalSFNT(0x4F54544F, map[string][]byte{
		"head": head,
		"maxp": maxp,
		"hhea": hhea,
		"hmtx": hmtx,
		"cmap": cmap.Bytes(),
		"CFF ": buildFuzzMinimalCFF(),
	})
}
