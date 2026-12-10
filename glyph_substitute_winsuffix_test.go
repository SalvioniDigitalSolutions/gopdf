package gopdf

import (
	"path/filepath"
	"testing"
)

// TestRankFontsWindowsStyleSuffixes: Windows names Arial's faces arial,
// arialbd, ariali and arialbi, and a request for bold Arial was given the
// regular face because only the word "bold" was read as bold.
func TestRankFontsWindowsStyleSuffixes(t *testing.T) {
	dir := filepath.Join("C:", "Windows", "Fonts")
	var index []string
	for _, n := range []string{"arial.ttf", "arialbd.ttf", "ariali.ttf", "arialbi.ttf",
		"arialn.ttf", "ariblk.ttf", "verdana.ttf", "verdanab.ttf", "verdanai.ttf", "verdanaz.ttf"} {
		index = append(index, filepath.Join(dir, n))
	}
	for _, tc := range []struct {
		req  FontRequest
		want string
	}{
		{FontRequest{BaseFont: "Arial"}, "arial.ttf"},
		{FontRequest{BaseFont: "Arial", Bold: true}, "arialbd.ttf"},
		{FontRequest{BaseFont: "Arial", Italic: true}, "ariali.ttf"},
		{FontRequest{BaseFont: "Arial", Bold: true, Italic: true}, "arialbi.ttf"},
		{FontRequest{BaseFont: "Verdana", Bold: true, Italic: true}, "verdanaz.ttf"},
		{FontRequest{BaseFont: "Verdana", Bold: true}, "verdanab.ttf"},
	} {
		got := rankFonts(index, tc.req)
		if len(got) == 0 || filepath.Base(got[0].path) != tc.want {
			first := ""
			if len(got) > 0 {
				first = filepath.Base(got[0].path)
			}
			t.Errorf("rankFonts(%+v) first = %q, want %q", tc.req, first, tc.want)
		}
	}
}
