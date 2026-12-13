package gopdf

import (
	"strings"
	"testing"
)

// rtlTestFont loads the test font when it has Hebrew and Arabic letters.
func rtlTestFont(t *testing.T) *Font {
	t.Helper()
	f, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	for _, r := range "שלוםعربي" {
		if _, ok := f.ttf.cmap[r]; !ok {
			t.Skipf("test font has no %U", r)
		}
	}
	return f
}

func pageTextLines(t *testing.T, doc *Document) []string {
	t.Helper()
	r := NewReaderOrFail(t, docBytes(t, doc))
	got, err := r.PageText(0)
	if err != nil {
		t.Fatalf("PageText: %v", err)
	}
	return strings.Split(got, "\n")
}

// Right-to-left text drawn in screen order, as word processors, browsers,
// cairo and the scan converter draw it, extracts in reading order, as
// Poppler extracts it.
func TestPageTextRTLScreenOrder(t *testing.T) {
	f := rtlTestFont(t)
	has := func(r rune) bool { _, ok := f.ttf.cmap[r]; return ok }
	lines := []string{
		"ההנחה היא 15% עד 31/12",
		"abc שלום עולם def",
		"המכשיר iPhone 15 Pro חדש",
		"حققت الشركة خلال العام الماضي نموا",
		"Plain left-to-right text stays as it is.",
	}
	doc := New()
	p := doc.AddPageSize(A4)
	p.SetFont(f, 14)
	for i, s := range lines {
		vis, _ := shapeVisualRTLText(s, has)
		p.Text(50, 780-float64(i)*30, vis)
	}
	got := pageTextLines(t, doc)
	if len(got) != len(lines) {
		t.Fatalf("got %d lines %q, want %d", len(got), got, len(lines))
	}
	for i, want := range lines {
		if got[i] != want {
			t.Errorf("line %d: got %q, want %q", i, got[i], want)
		}
	}
}

// Words placed right to left, each in screen order, are put in reading
// order word by word; text DrawShapedText drew, whose /ActualText gives
// reading order, is left as it is.
func TestPageTextRTLWordsAndActualText(t *testing.T) {
	f := rtlTestFont(t)
	doc := New()
	p := doc.AddPageSize(A4)
	p.SetFont(f, 14)
	x := 300.0
	for _, w := range []string{"שלום", "עולם", "יפה"} {
		vis, _ := shapeVisualRTLText(w, nil)
		x -= f.TextWidth(vis, 14)
		p.Text(x, 780, vis)
		x -= f.TextWidth(" ", 14)
	}
	p.DrawShapedText(50, 740, "التقرير السنوي للشركة 2024", DirAuto)
	p.DrawShapedText(50, 710, "המכשיר iPhone 15 Pro חדש", DirAuto)
	got := pageTextLines(t, doc)
	want := []string{"שלום עולם יפה", "التقرير السنوي للشركة 2024", "המכשיר iPhone 15 Pro חדש"}
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestVisualToLogicalUnits(t *testing.T) {
	// A reading-order range keeps its order while the rest of the line
	// is turned around it.
	text := "םולש abc " + "עולם"
	ln := extractLine{text: text, logical: [][2]int{{len(text) - len("עולם"), len(text)}}}
	if got, want := ln.visualToLogical(0, len(text), false), "עולם abc שלום"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
