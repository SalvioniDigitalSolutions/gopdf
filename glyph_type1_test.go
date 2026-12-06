package gopdf

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// t1Encrypt applies Adobe Type 1's eexec (55665) or charstring (4330)
// encryption, prepending ivLen salt bytes.
func t1Encrypt(plain []byte, key uint16, ivLen int) []byte {
	src := make([]byte, ivLen+len(plain))
	for i := 0; i < ivLen; i++ {
		src[i] = byte(0x55 + i*17)
	}
	copy(src[ivLen:], plain)
	out := make([]byte, len(src))
	r := key
	for i, p := range src {
		c := p ^ byte(r>>8)
		out[i] = c
		r = (uint16(c)+r)*52845 + 22719
	}
	return out
}

// t1Num encodes a Type 1 charstring integer.
func t1Num(v int) []byte {
	switch {
	case v >= -107 && v <= 107:
		return []byte{byte(v + 139)}
	case v >= 108 && v <= 1131:
		v -= 108
		return []byte{byte(247 + v/256), byte(v % 256)}
	case v >= -1131 && v <= -108:
		v = -v - 108
		return []byte{byte(251 + v/256), byte(v % 256)}
	default:
		var b [5]byte
		b[0] = 255
		binary.BigEndian.PutUint32(b[1:], uint32(int32(v)))
		return b[:]
	}
}

func t1Ops(parts ...any) []byte {
	var out []byte
	for _, p := range parts {
		switch v := p.(type) {
		case int:
			out = append(out, t1Num(v)...)
		case byte:
			out = append(out, v)
		case []byte:
			out = append(out, v...)
		}
	}
	return out
}

// buildSyntheticType1 builds a valid Adobe Type 1 font program with a
// square 'A', a subroutine-drawn 'B', a Flex-curved 'C', an 'acute' bar,
// and a seac composite 'Aacute'. Returns (header, eexecBin, trailer) plus
// assembled PFA and PFB forms.
func buildSyntheticType1(lenIV int, customEncoding bool) (header, eexecBin, trailer, pfa, pfb []byte) {
	// Subr 0: draw a 600x600 filled square starting from current point.
	subrSquare := t1Ops(
		600, byte(6), // hlineto
		600, byte(7), // vlineto
		-600, byte(6), // hlineto
		byte(9),  // closepath
		byte(11), // return
	)
	// Subrs 0..3 follow standard Adobe OtherSubr wrappers when using Flex,
	// so put our drawing subr at index 4.
	subrs := [][]byte{
		// Subr 0: end Flex
		t1Ops(3, 0, byte(12), byte(16), byte(12), byte(17), byte(12), byte(17), byte(12), byte(33), byte(11)),
		// Subr 1: begin Flex
		t1Ops(0, 1, byte(12), byte(16), byte(11)),
		// Subr 2: Flex point
		t1Ops(0, 2, byte(12), byte(16), byte(11)),
		// Subr 3: return
		t1Ops(byte(11)),
		// Subr 4: draw square
		subrSquare,
	}

	// Glyph A: solid square [100..700] x [0..600].
	csA := t1Ops(
		100, 800, byte(13), // hsbw
		0, 0, byte(21), // rmoveto (starts at (100, 0))
		600, byte(6), // hlineto
		600, byte(7), // vlineto
		-600, byte(6), // hlineto
		byte(9),  // closepath
		byte(14), // endchar
	)
	// Glyph B: calls Subr 4 to draw the same square at [100..700] x [100..700].
	csB := t1Ops(
		100, 800, byte(13),
		0, 100, byte(21),
		4, byte(10), // callsubr 4
		byte(14),
	)
	// Glyph C: curved/Flex top edge + straight box body covering [100..700] x [0..600].
	csC := t1Ops(
		100, 800, byte(13),
		0, 0, byte(21),
		600, byte(6), // (700, 0)
		600, byte(7), // (700, 600)
		// Flex from (700, 600) to (100, 600) with gentle arch up to y=650
		1, byte(10), // callsubr 1 (begin flex)
		-300, 50, byte(21), 2, byte(10), // ref point (400, 650)
		100, 0, byte(21), 2, byte(10), // P1 (500, 650)
		-100, 0, byte(21), 2, byte(10), // P2 (400, 650)
		0, 0, byte(21), 2, byte(10), // P3 (400, 650)
		-100, 0, byte(21), 2, byte(10), // P4 (300, 650)
		-100, -50, byte(21), 2, byte(10), // P5 (200, 600)
		-100, 0, byte(21), 2, byte(10), // P6 (100, 600)
		50, 100, 600, 0, byte(10), // callsubr 0 (end flex)
		-600, byte(7), // vlineto back to (100, 0)
		byte(9),
		byte(14),
	)
	// Glyph acute: small bar [50..350] x [0..120] with sbx=50.
	csAcute := t1Ops(
		50, 400, byte(13),
		0, 0, byte(21),
		300, byte(6),
		120, byte(7),
		-300, byte(6),
		byte(9),
		byte(14),
	)
	// Glyph Aacute: seac combining StandardEncoding 65 ('A') + 194 ('acute')
	// placed at adx=200, ady=680 (asb=50 matching acute's sbx).
	csAacute := t1Ops(
		100, 800, byte(13),
		50, 200, 680, 65, 194, byte(12), byte(6), // seac
	)
	csNotdef := t1Ops(0, 500, byte(13), byte(14))
	csSpace := t1Ops(0, 300, byte(13), byte(14))

	// Clear-text header.
	var hdr bytes.Buffer
	hdr.WriteString("%!PS-AdobeFont-1.0: SynthT1 001.000\n")
	hdr.WriteString("11 dict begin\n")
	hdr.WriteString("/FontName /SynthT1 def\n")
	hdr.WriteString("/FontType 1 def\n")
	hdr.WriteString("/FontMatrix [0.001 0 0 0.001 0 0] readonly def\n")
	hdr.WriteString("/FontBBox {0 0 800 850} readonly def\n")
	if customEncoding {
		hdr.WriteString("/Encoding 256 array\n0 1 255 {1 index exch /.notdef put} for\n")
		hdr.WriteString("dup 65 /A put\ndup 66 /B put\ndup 67 /C put\ndup 193 /Aacute put\nreadonly def\n")
	} else {
		hdr.WriteString("/Encoding StandardEncoding def\n")
	}
	hdr.WriteString("currentdict end\ncurrentfile eexec\n")
	header = hdr.Bytes()

	// Private dictionary plaintext.
	var priv bytes.Buffer
	priv.WriteString("dup /Private 8 dict dup begin\n")
	priv.WriteString("/RD {string currentfile exch readstring pop} executeonly def\n")
	priv.WriteString("/ND {noaccess def} executeonly def\n")
	priv.WriteString("/NP {noaccess put} executeonly def\n")
	fmt.Fprintf(&priv, "/lenIV %d def\n", lenIV)
	fmt.Fprintf(&priv, "/Subrs %d array\n", len(subrs))
	for i, s := range subrs {
		enc := s
		if lenIV >= 0 {
			enc = t1Encrypt(s, 4330, lenIV)
		}
		fmt.Fprintf(&priv, "dup %d %d RD ", i, len(enc))
		priv.Write(enc)
		priv.WriteString(" NP\n")
	}
	priv.WriteString("ND\n")
	glyphs := []struct {
		name string
		cs   []byte
	}{
		{".notdef", csNotdef},
		{"space", csSpace},
		{"A", csA},
		{"B", csB},
		{"C", csC},
		{"acute", csAcute},
		{"Aacute", csAacute},
	}
	fmt.Fprintf(&priv, "2 index /CharStrings %d dict dup begin\n", len(glyphs))
	for _, g := range glyphs {
		enc := g.cs
		if lenIV >= 0 {
			enc = t1Encrypt(g.cs, 4330, lenIV)
		}
		fmt.Fprintf(&priv, "/%s %d RD ", g.name, len(enc))
		priv.Write(enc)
		priv.WriteString(" ND\n")
	}
	priv.WriteString("end\nend\nreadonly put\nnoaccess put\ndup /FontName get exch definefont pop\nmark currentfile closefile\n")

	eexecBin = t1Encrypt(priv.Bytes(), 55665, 4)
	trailer = []byte(bytes.Repeat([]byte("0000000000000000000000000000000000000000000000000000000000000000\n"), 8))
	trailer = append(trailer, []byte("cleartomark\n")...)

	// Assemble PFA (ASCII hex eexec).
	var pfaBuf bytes.Buffer
	pfaBuf.Write(header)
	pfaBuf.WriteString(hex.EncodeToString(eexecBin))
	pfaBuf.WriteByte('\n')
	pfaBuf.Write(trailer)
	pfa = pfaBuf.Bytes()

	// Assemble PFB (0x80 chunks).
	var pfbBuf bytes.Buffer
	writePFBChunk := func(typ byte, payload []byte) {
		pfbBuf.Write([]byte{0x80, typ})
		var l [4]byte
		binary.LittleEndian.PutUint32(l[:], uint32(len(payload)))
		pfbBuf.Write(l[:])
		pfbBuf.Write(payload)
	}
	writePFBChunk(1, header)
	writePFBChunk(2, eexecBin)
	writePFBChunk(1, trailer)
	pfbBuf.Write([]byte{0x80, 3})
	pfb = pfbBuf.Bytes()
	return
}

func TestParseType1PFAAndPFB(t *testing.T) {
	for _, lenIV := range []int{4, 0} {
		hdr, bin, trl, pfa, pfb := buildSyntheticType1(lenIV, true)
		rawPDF := append(append(append([]byte(nil), hdr...), bin...), trl...)

		for _, tc := range []struct {
			name string
			data []byte
			l1   int
			l2   int
		}{
			{"PDF_Length1_Length2", rawPDF, len(hdr), len(bin)},
			{"PFA_ASCIIHex", pfa, 0, 0},
			{"PFB_Binary", pfb, 0, 0},
		} {
			t.Run(fmt.Sprintf("lenIV%d/%s", lenIV, tc.name), func(t *testing.T) {
				t1, err := parseType1Outlines(tc.data, tc.l1, tc.l2)
				if err != nil {
					t.Fatalf("parseType1Outlines failed: %v", err)
				}
				if t1.numGlyphs() != 7 {
					t.Fatalf("numGlyphs = %d, want 7", t1.numGlyphs())
				}
				if t1.encoding[65] != "A" || t1.encoding[193] != "Aacute" {
					t.Errorf("encoding = (%q, %q), want (A, Aacute)", t1.encoding[65], t1.encoding[193])
				}
				for _, gname := range []string{"A", "B", "C", "Aacute"} {
					gid, ok := t1.nameToGID[gname]
					if !ok {
						t.Fatalf("missing glyph %q", gname)
					}
					out := t1.outline(gid)
					if out == nil || len(out.contours) == 0 {
						t.Errorf("glyph %q produced empty outline", gname)
					}
					if gname == "Aacute" && len(out.contours) != 2 {
						t.Errorf("seac glyph Aacute has %d contours, want 2 (base + accent)", len(out.contours))
					}
				}
			})
		}
	}
}

// TestRenderEmbeddedType1AgainstPoppler embeds a real Type 1 font program
// in /FontFile, renders it WITHOUT any SubstituteFont, and verifies both
// the pixel positions and agreement with Poppler's pdftoppm.
func TestRenderEmbeddedType1AgainstPoppler(t *testing.T) {
	hdr, bin, trl, _, _ := buildSyntheticType1(4, true)
	fontStream := append(append(append([]byte(nil), hdr...), bin...), trl...)

	doc := New()
	doc.Compress = false
	page := doc.AddPage()
	page.SetFont(Helvetica, 10)
	// Draw A, B, C, and Aacute (code 193 = 0301) at 50pt starting at PDF (100, 600).
	page.prelude = []byte("0 0 0 rg BT /T1 50 Tf 1 0 0 1 100 600 Tm (ABC\\301) Tj ET\n")
	src := docBytes(t, doc)

	r := NewReaderOrFail(t, src)
	u := Update(r)
	ffNum := u.add(&rawStream{
		dict: Dict{
			"Length1": int64(len(hdr)),
			"Length2": int64(len(bin)),
			"Length3": int64(len(trl)),
		},
		data: fontStream,
	})
	fdNum := u.add(Dict{
		"Type":        Name("FontDescriptor"),
		"FontName":    Name("SynthT1"),
		"Flags":       int64(32),
		"FontBBox":    Array{0.0, 0.0, 800.0, 850.0},
		"ItalicAngle": 0.0,
		"Ascent":      850.0,
		"Descent":     0.0,
		"CapHeight":   600.0,
		"StemV":       80.0,
		"FontFile":    Ref{Num: ffNum},
	})
	widths := make(Array, 193-65+1)
	for i := range widths {
		widths[i] = 800.0
	}
	fontNum := u.add(Dict{
		"Type":           Name("Font"),
		"Subtype":        Name("Type1"),
		"BaseFont":       Name("SynthT1"),
		"FirstChar":      int64(65),
		"LastChar":       int64(193),
		"Widths":         widths,
		"FontDescriptor": Ref{Num: fdNum},
		"Encoding":       Name("WinAnsiEncoding"),
	})

	pi := r.pages[0]
	res, _ := r.resolve(pi.resources).(Dict)
	newRes := cloneDict(res)
	fonts, _ := r.resolve(newRes["Font"]).(Dict)
	newFonts := cloneDict(fonts)
	newFonts["T1"] = Ref{Num: fontNum}
	newRes["Font"] = newFonts
	pageDict := cloneDict(pi.dict)
	pageDict["Resources"] = newRes
	pnum, _ := r.pageObjectNumber(0)
	u.set(pnum, pageDict)
	pdfData := updateBytes(t, u)

	rt := NewReaderOrFail(t, pdfData)
	// Render with NO SubstituteFont: shapes MUST come from the embedded Type 1 program.
	img, rep, err := rt.RenderPageDetail(0, RenderOpts{DPI: 150, IncludeText: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Glyphs != 4 || rep.Missing != 0 {
		t.Fatalf("report = %+v, want Glyphs=4 Missing=0", rep)
	}

	// Each glyph advances 0.8 * 50 = 40pt.
	// A: x in [105..135], y in [600..630]
	// B (subr): x in [145..175], y in [605..635]
	// C (flex): x in [185..215], y in [600..630]
	// Aacute (seac): base in [225..255]x[600..630], accent bar in [235..250]x[634..640]
	for _, pt := range []struct {
		label string
		x, y  float64
	}{
		{"A", 120, 615},
		{"B_subr", 160, 620},
		{"C_flex", 200, 615},
		{"Aacute_base", 240, 615},
		{"Aacute_accent", 242, 637},
	} {
		pr, pg, pb, _ := at(t, img, 150, pt.x, 841.89-pt.y)
		if pr > 20 || pg > 20 || pb > 20 {
			t.Errorf("%s at (%.0f, %.0f) = (%d,%d,%d), want black", pt.label, pt.x, pt.y, pr, pg, pb)
		}
	}

	// Differential verification against Poppler's pdftoppm.
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		pdfPath := filepath.Join(dir, "type1.pdf")
		if err := os.WriteFile(pdfPath, pdfData, 0o600); err != nil {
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
		for _, pt := range []struct {
			label string
			x, y  float64
		}{
			{"A", 120, 615},
			{"B_subr", 160, 620},
			{"C_flex", 200, 615},
			{"Aacute_base", 240, 615},
			{"Aacute_accent", 242, 637},
			{"gap_between_A_and_B", 140, 615},
		} {
			r1, g1, b1, _ := at(t, img, 150, pt.x, 841.89-pt.y)
			r2, g2, b2, _ := at(t, popImg, 150, pt.x, 841.89-pt.y)
			if !near(r1, r2, 10) || !near(g1, g2, 10) || !near(b1, b2, 10) {
				t.Errorf("%s disagrees with Poppler: gopdf=(%d,%d,%d) poppler=(%d,%d,%d)",
					pt.label, r1, g1, b1, r2, g2, b2)
			}
		}
	}
}

// TestRenderBareCFFSimpleFont verifies that a simple font carrying a bare
// CFF program (/FontFile3 /Subtype /Type1C) renders directly from its own
// charset and glyph names without any SubstituteFont.
func TestRenderBareCFFSimpleFont(t *testing.T) {
	otfData, err := os.ReadFile(testOTFPath(t))
	if err != nil {
		t.Fatal(err)
	}
	f, err := parseTTF(otfData)
	if err != nil || !f.cff {
		t.Skip("no CFF-based OpenType font available")
	}
	cffBytes := f.tables["CFF "]
	cff, err := parseCFFOutlines(cffBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(cff.nameToGID) == 0 {
		t.Skip("system OTF is CID-keyed rather than name-keyed")
	}
	if _, ok := cff.nameToGID["H"]; !ok {
		t.Skip("CFF font has no glyph named H")
	}

	doc := New()
	doc.Compress = false
	page := doc.AddPage()
	page.SetFont(Helvetica, 10)
	page.prelude = []byte("0 0 0 rg BT /C1 48 Tf 1 0 0 1 100 600 Tm (Hello) Tj ET\n")
	src := docBytes(t, doc)

	r := NewReaderOrFail(t, src)
	u := Update(r)
	ff3Num := u.add(&rawStream{
		dict: Dict{"Subtype": Name("Type1C")},
		data: cffBytes,
	})
	fdNum := u.add(Dict{
		"Type":      Name("FontDescriptor"),
		"FontName":  Name("BareCFF"),
		"Flags":     int64(32),
		"FontBBox":  Array{0.0, -200.0, 1000.0, 1000.0},
		"FontFile3": Ref{Num: ff3Num},
	})
	fontNum := u.add(Dict{
		"Type":           Name("Font"),
		"Subtype":        Name("Type1"),
		"BaseFont":       Name("BareCFF"),
		"FontDescriptor": Ref{Num: fdNum},
		"Encoding":       Name("WinAnsiEncoding"),
	})
	pi := r.pages[0]
	res, _ := r.resolve(pi.resources).(Dict)
	newRes := cloneDict(res)
	fonts, _ := r.resolve(newRes["Font"]).(Dict)
	newFonts := cloneDict(fonts)
	newFonts["C1"] = Ref{Num: fontNum}
	newRes["Font"] = newFonts
	pageDict := cloneDict(pi.dict)
	pageDict["Resources"] = newRes
	pnum, _ := r.pageObjectNumber(0)
	u.set(pnum, pageDict)
	pdfData := updateBytes(t, u)

	rc := NewReaderOrFail(t, pdfData)
	img, rep, err := rc.RenderPageDetail(0, RenderOpts{DPI: 150, IncludeText: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Glyphs != 5 || rep.Missing != 0 {
		t.Fatalf("bare CFF report = %+v, want Glyphs=5 Missing=0", rep)
	}
	// Verify actual ink was painted in the glyph band.
	ink := 0
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			cr, cg, cb, _ := img.At(x, y).RGBA()
			if cr>>8 < 200 || cg>>8 < 200 || cb>>8 < 200 {
				ink++
			}
		}
	}
	if ink < 500 {
		t.Errorf("bare CFF drew only %d dark pixels, expected full text", ink)
	}
}

func TestMacExpertEncodingExtraction(t *testing.T) {
	r := &Reader{}
	tbl := simpleEncoding(r, Name("MacExpertEncoding"), winAnsiRunes)
	if tbl[0x61] != 'A' || tbl[0x30] != '0' || tbl[0x56] != 'ﬀ' || tbl[0x48] != '½' {
		t.Errorf("MacExpertEncoding decoded: 0x61=%q 0x30=%q 0x56=%q 0x48=%q",
			tbl[0x61], tbl[0x30], tbl[0x56], tbl[0x48])
	}
}
