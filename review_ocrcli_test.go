package gopdf

import (
	"strings"
	"testing"
)

// Split part names come from barcode values printed on separator sheets. The
// "_N" suffix that disambiguates a repeated value can equal another sheet's
// value; the two parts then shared a filename and SplitScannedFileContext
// wrote the second over the first.
func TestReviewSplitPartFilenamesStayUnique(t *testing.T) {
	cases := [][]string{
		{"INV", "INV", "INV 2"},
		{"INV 2", "INV", "INV"},
		{"A", "a", "A_2", "a"},
		{"", "part_001"},
	}
	for _, seps := range cases {
		used := make(map[string]int)
		seen := make(map[string]string)
		for i, sep := range seps {
			name := buildSafeSplitPartFilename(i, sep, "", used)
			key := strings.ToLower(name)
			if prev, dup := seen[key]; dup {
				t.Errorf("separators %q: part %d (%q) and %s both named %q", seps, i, sep, prev, name)
			}
			seen[key] = "part for " + sep
		}
	}
}
