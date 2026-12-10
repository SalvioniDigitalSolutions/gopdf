package gopdf

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

// TestLinkBoxesFollowTheText: link boxes are placed where their text is
// drawn, after the words before them, in each word's own font.
func TestLinkBoxesFollowTheText(t *testing.T) {
	var ln convLine
	for _, w := range []struct {
		text string
		bold bool
	}{{"Write", false}, {"to", true}, {"me@example.com", false}, {"or", false}, {"see", true}, {"https://example.com/a(b)).", false}} {
		ln.words = append(ln.words, analyzedWord{text: w.text, style: fontStyleKey{bold: w.bold}})
	}
	fontFor := func(s fontStyleKey) *Font {
		if s.bold {
			return HelveticaBold
		}
		return Helvetica
	}
	const size = 10.0
	natural := 0.0
	widths := []float64{}
	for i, w := range ln.words {
		txt := w.text
		if i > 0 {
			txt = " " + txt
		}
		widths = append(widths, fontFor(w.style).TextWidth(txt, size))
		natural += widths[i]
	}
	ln.x0Pt, ln.x1Pt, ln.y0Pt, ln.y1Pt = 50, 50+natural, 100, 112
	links := detectLinksInConvertedLine(ln, fontFor, size)
	if len(links) != 2 {
		t.Fatalf("links = %+v, want 2", links)
	}
	x := 50.0
	for _, w := range widths[:2] {
		x += w
	}
	x += Helvetica.TextWidth(" ", size)
	if links[0].URL != "mailto:me@example.com" || math.Abs(links[0].X-x) > 0.01 || math.Abs(links[0].W-Helvetica.TextWidth("me@example.com", size)) > 0.01 {
		t.Errorf("e-mail link = %+v, want X %.2f", links[0], x)
	}
	x = 50
	for _, w := range widths[:5] {
		x += w
	}
	x += Helvetica.TextWidth(" ", size)
	if links[1].URL != "https://example.com/a(b)" || math.Abs(links[1].X-x) > 0.01 {
		t.Errorf("URL link = %+v, want X %.2f", links[1], x)
	}
}

// TestLinkDetectionIsLinearInTheLine: each candidate was checked against
// every earlier match and placed by walking every run from the start of
// the line, so a long line of addresses cost the square of their number;
// stripping a URL's closing parentheses recounted them for each one.
func TestLinkDetectionIsLinearInTheLine(t *testing.T) {
	line := func(n int) convLine {
		var ln convLine
		for i := 0; i < n; i++ {
			ln.words = append(ln.words, analyzedWord{text: fmt.Sprintf("u%d@ex.com", i)})
		}
		ln.x1Pt, ln.fontSizePt = 500, 10
		return ln
	}
	timeOf := func(n int) time.Duration {
		ln := line(n)
		best := time.Duration(math.MaxInt64)
		for r := 0; r < 3; r++ {
			t0 := time.Now()
			if got := len(detectLinksInConvertedLine(ln, nil, 10)); got != n {
				t.Fatalf("%d links of %d addresses", got, n)
			}
			if d := time.Since(t0); d < best {
				best = d
			}
		}
		return best
	}
	small, large := timeOf(5000), timeOf(20000)
	if ratio := float64(large) / float64(small); ratio > 9 {
		t.Errorf("4x the addresses took %.1fx the time (%v, %v): not linear", ratio, small, large)
	}

	s := "http://a.co/" + strings.Repeat("(", 100000) + strings.Repeat(")", 200000)
	t0 := time.Now()
	if got := trimTrailingLinkPunct(s); got != s[:len(s)-100000] {
		t.Errorf("trimmed to %d bytes, want %d", len(got), len(s)-100000)
	}
	if d := time.Since(t0); d > time.Second {
		t.Errorf("trimming 100000 closing parentheses took %v", d)
	}
}
