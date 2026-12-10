package gopdf

import "testing"

// TestScanBidiW7AndPairedBrackets pins UAX #9 W7 in right-to-left lines
// (a number after Latin text stays with it) and N0 (bracket pairs). The
// expected strings are the visual order the UAX #9 reference gives.
func TestScanBidiW7AndPairedBrackets(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"W7-rtl-hebrew", "המכשיר iPhone 15 Pro חדש", "שדח iPhone 15 Pro רישכמה"},
		{"W7-rtl-code", "קוד ABC-123 תקין", "ןיקת ABC-123 דוק"},
		{"W7-rtl-filename", "ملف report_2024.pdf جاهز", "زهاج report_2024.pdf فلم"},
		{"N0-ltr", "abc שלום (123) def", "abc (123) םולש def"},
		{"N0-ltr-2", "see סעיף 4(ב) below", "see (ב)4 ףיעס below"},
	} {
		got, _ := shapeVisualRTLText(c.in, func(rune) bool { return false }) // no Arabic shaping
		if got != c.want {
			t.Errorf("%s: shapeVisualRTLText(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}
