package tesseract

import (
	"strings"
	"testing"
)

// A TSV line longer than the scanner's limit stops bufio.Scanner. The words
// after it were dropped and the words before it returned as if they were the
// whole page; the error must be reported instead.
func TestReviewParseTSVOverlongLineIsAnError(t *testing.T) {
	var b strings.Builder
	b.WriteString("level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n")
	b.WriteString("5\t1\t1\t1\t1\t1\t10\t10\t40\t12\t95\tbefore\n")
	b.WriteString("5\t1\t1\t1\t1\t2\t60\t10\t40\t12\t95\t")
	b.WriteString(strings.Repeat("x", maxTSVLineSize+1))
	b.WriteString("\n")
	b.WriteString("5\t1\t1\t1\t2\t1\t10\t40\t40\t12\t95\tafter\n")

	words, err := parseTSVLayout(strings.NewReader(b.String()))
	if err == nil {
		t.Fatalf("parseTSVLayout silently returned %d word(s) from truncated output", len(words))
	}
}
