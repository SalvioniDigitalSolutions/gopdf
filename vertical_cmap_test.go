package gopdf

import (
	"bytes"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerticalWritingAuthorExtractAndRender(t *testing.T) {
	f, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	vf := f.Vertical()
	if !vf.vertical || f.vertical {
		t.Fatal("Vertical() did not return an independent vertical font")
	}

	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 200, H: 300})
	p.SetFont(vf, 36)
	p.SetFillColor(Black)
	p.Text(100, 60, "III")

	pdfData := docBytes(t, doc)
	if !bytes.Contains(pdfData, []byte("/Encoding /Identity-V")) ||
		!bytes.Contains(pdfData, []byte("/DW2 [880 -1000]")) {
		t.Fatal("vertical font did not emit Identity-V and DW2")
	}

	r := NewReaderOrFail(t, pdfData)
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(txt, "III") {
		t.Errorf("extracted vertical text = %q, want III", txt)
	}

	img, rep, err := r.RenderPageDetail(0, RenderOpts{DPI: 150, IncludeText: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Glyphs != 3 || rep.Missing != 0 {
		t.Fatalf("vertical render report = %+v, want 3 drawn, 0 missing", rep)
	}

	// Verify ink spans vertically (dy > dx) — three stacked glyphs at 36pt
	// occupy ~100pt tall and only ~15pt wide.
	b := img.Bounds()
	minX, maxX, minY, maxY := b.Max.X, b.Min.X, b.Max.Y, b.Min.Y
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			cr, cg, cb, _ := img.At(x, y).RGBA()
			if cr>>8 < 200 || cg>>8 < 200 || cb>>8 < 200 {
				if x < minX {
					minX = x
				}
				if x > maxX {
					maxX = x
				}
				if y < minY {
					minY = y
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	inkW, inkH := maxX-minX, maxY-minY
	if inkH <= inkW*2 {
		t.Errorf("vertical text bounding box %dx%d is not vertically stacked", inkW, inkH)
	}

	// Cross-check vertical stacking bounding box against Poppler's pdftoppm.
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		pdfPath := filepath.Join(dir, "vert.pdf")
		if err := os.WriteFile(pdfPath, pdfData, 0o600); err != nil {
			t.Fatal(err)
		}
		outBase := filepath.Join(dir, "p")
		if out, err := exec.Command(pdftoppm, "-png", "-r", "150", pdfPath, outBase).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm failed: %v\n%s", err, out)
		}
		pf, err := os.Open(outBase + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer pf.Close()
		pop, err := png.Decode(pf)
		if err != nil {
			t.Fatal(err)
		}
		pMinY, pMaxY := pop.Bounds().Max.Y, pop.Bounds().Min.Y
		for y := pop.Bounds().Min.Y; y < pop.Bounds().Max.Y; y++ {
			for x := pop.Bounds().Min.X; x < pop.Bounds().Max.X; x++ {
				cr, _, _, _ := pop.At(x, y).RGBA()
				if cr>>8 < 200 {
					if y < pMinY {
						pMinY = y
					}
					if y > pMaxY {
						pMaxY = y
					}
				}
			}
		}
		popH := pMaxY - pMinY
		if diff := inkH - popH; diff < -20 || diff > 20 {
			t.Errorf("vertical ink height disagrees with Poppler: gopdf=%d poppler=%d", inkH, popH)
		}
	}
}

func TestVerticalMetricsDW2AndW2(t *testing.T) {
	r := &Reader{}
	desc := Dict{
		"DW":  1000.0,
		"DW2": Array{900.0, -1100.0},
		"W":   Array{int64(10), Array{600.0}},
		"W2": Array{
			int64(10), Array{-800.0, 300.0, 850.0},
			int64(20), int64(25), -1200.0, 500.0, 920.0,
		},
	}
	fontDict := Dict{
		"Type":            Name("Font"),
		"Subtype":         Name("Type0"),
		"Encoding":        Name("Identity-V"),
		"DescendantFonts": Array{desc},
	}
	fi := newFontInfo(r, "F1", fontDict, &fontDecoder{cid: true})
	if !fi.vertical {
		t.Fatal("Identity-V not marked vertical")
	}
	if w1y, vx, vy := fi.verticalMetrics(10); w1y != -800 || vx != 300 || vy != 850 {
		t.Errorf("CID 10 W2 = (%g,%g,%g), want (-800,300,850)", w1y, vx, vy)
	}
	if w1y, vx, vy := fi.verticalMetrics(23); w1y != -1200 || vx != 500 || vy != 920 {
		t.Errorf("CID 23 W2 range = (%g,%g,%g), want (-1200,500,920)", w1y, vx, vy)
	}
	if w1y, vx, vy := fi.verticalMetrics(99); w1y != -1100 || vx != 500 || vy != 900 {
		t.Errorf("CID 99 DW2 default = (%g,%g,%g), want (-1100,500,900)", w1y, vx, vy)
	}
}

func TestPredefinedCJKCMapsAndCustomCMapStream(t *testing.T) {
	// Predefined UTF-16BE CJK CMap (UniJIS-UTF16-H) decodes Unicode text
	// directly without /ToUnicode, including surrogate pairs.
	doc := New()
	doc.Compress = false
	doc.AddPage()
	r0 := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r0)
	cidFont := u.AddObject(Dict{
		"Type": Name("Font"), "Subtype": Name("CIDFontType0"), "BaseFont": Name("KozMinPro-Regular"),
		"CIDSystemInfo": Dict{"Registry": String("Adobe"), "Ordering": String("Japan1"), "Supplement": int64(6)},
		"DW":            int64(1000),
	})
	fUTF16 := u.AddObject(Dict{
		"Type": Name("Font"), "Subtype": Name("Type0"), "BaseFont": Name("KozMinPro-Regular"),
		"Encoding": Name("UniJIS-UTF16-H"), "DescendantFonts": Array{cidFont},
	})
	if err := u.SetPageEntry(0, "Resources", Dict{"Font": Dict{"FJ": fUTF16}}); err != nil {
		t.Fatal(err)
	}
	pg, _ := u.Page(0)
	// UTF-16BE for "日本語" (U+65E5 U+672C U+8A9E) + surrogate pair U+2000B (D840 DC0B).
	pg.op("BT /FJ 12 Tf 72 700 Td <65E5672C8A9ED840DC0B> Tj ET")
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	got, err := r.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	want := "日本語\U0002000B"
	if !strings.Contains(got, want) {
		t.Errorf("UniJIS-UTF16-H text = %q, want %q", got, want)
	}

	// Variable-length Shift-JIS CMap (90ms-RKSJ-H): 1-byte ASCII + 2-byte CJK + 1-byte half-width katakana.
	sjis, ok := lookupPredefinedCMap("90ms-RKSJ-V")
	if !ok || !sjis.vertical || !sjis.varLen || !sjis.sjis {
		t.Fatalf("90ms-RKSJ-V spec = %+v", sjis)
	}
	rawSJIS := []byte{'A', 0x82, 0xA0, 0xB1, 'Z'}
	var codes []uint32
	for i := 0; i < len(rawSJIS); {
		c, n := sjis.nextCode(rawSJIS, i)
		codes = append(codes, c)
		i += n
	}
	wantCodes := []uint32{'A', 0x82A0, 0xB1, 'Z'}
	if len(codes) != len(wantCodes) {
		t.Fatalf("SJIS codes = %x, want %x", codes, wantCodes)
	}
	for i := range wantCodes {
		if codes[i] != wantCodes[i] {
			t.Errorf("SJIS code[%d] = %x, want %x", i, codes[i], wantCodes[i])
		}
	}

	// Custom encoding CMap stream with /WMode 1, begincodespacerange, begincidchar, begincidrange.
	cmapBytes := []byte(`
/CIDInit /ProcSet findresource begin
12 dict begin
begincmap
/WMode 1 def
2 begincodespacerange
<00> <7F>
<8000> <FFFF>
endcodespacerange
1 begincidchar
<41> 100
endcidchar
1 begincidrange
<8100> <8102> 200
endcidrange
endcmap`)
	custom := &cmapSpec{}
	parseEncodingCMapStream(cmapBytes, custom)
	if !custom.vertical {
		t.Error("custom CMap WMode 1 not detected")
	}
	if custom.mapCID(0x41) != 100 || custom.mapCID(0x8102) != 202 {
		t.Errorf("custom CMap cidMap: 0x41->%d, 0x8102->%d", custom.mapCID(0x41), custom.mapCID(0x8102))
	}
	c1, n1 := custom.nextCode([]byte{0x41, 0x81, 0x02}, 0)
	c2, n2 := custom.nextCode([]byte{0x41, 0x81, 0x02}, n1)
	if c1 != 0x41 || n1 != 1 || c2 != 0x8102 || n2 != 2 {
		t.Errorf("custom codespacerange split: (%x,%d), (%x,%d)", c1, n1, c2, n2)
	}
}
