package gopdf

import "testing"

// A character the font has no glyph for is drawn with glyph 0. Its width
// must be in /W, at the advance the text was measured with: left to the
// /DW of 1000 it drew a line of Chinese, set in a font without Chinese,
// a third wider than it was laid out, and its end ran off the page.
func TestMissingGlyphWidthIsWritten(t *testing.T) {
	f, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	if _, ok := f.ttf.cmap['董']; ok {
		t.Skip("test font has CJK glyphs")
	}
	doc := New()
	p := doc.AddPageSize(A4)
	p.SetFont(f, 20)
	// As the scan converter draws text: a character with no glyph is
	// glyph 0 under an /ActualText span, recorded in no usage map.
	idx := doc.addFont(f)
	p.op("BT /%s 20 Tf 50 700 Td %s ET", p.resName("F", idx+1), encodeCleanTj(doc, f, "ab董事"))
	r := NewReaderOrFail(t, docBytes(t, doc))
	res, _ := r.resolve(r.pages[0].resources).(Dict)
	fonts, _ := r.resolve(res["Font"]).(Dict)
	want := f.ttf.toEm(int(f.ttf.advances[0]))
	for name, v := range fonts {
		fd, _ := r.resolve(v).(Dict)
		desc, _ := r.resolve(fd["DescendantFonts"]).(Array)
		if len(desc) == 0 {
			continue
		}
		cid, _ := r.resolve(desc[0]).(Dict)
		w, _ := r.resolve(cid["W"]).(Array)
		if len(w) < 2 {
			t.Fatalf("font %s: /W = %v, want an entry for glyph 0", name, w)
		}
		first, _ := r.resolve(w[0]).(int64)
		widths, _ := r.resolve(w[1]).(Array)
		if first != 0 || len(widths) == 0 {
			t.Fatalf("font %s: /W starts %v %v, want glyph 0", name, w[0], w[1])
		}
		if got, _ := r.resolve(widths[0]).(int64); int(got) != want {
			t.Errorf("font %s: glyph 0 width %d, want %d", name, got, want)
		}
		return
	}
	t.Fatal("no embedded CID font on the page")
}
