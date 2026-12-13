package gopdf

import "testing"

// Screen orders from FriBidi (fribidi --vtol --levels, brackets mirrored at
// odd levels), the reference implementation of the Unicode bidirectional
// algorithm (UAX #9). Both reorderings, the scan converter's and the
// library's, must agree with it.
func TestBidiMatchesUAX9Reference(t *testing.T) {
	cases := []struct{ in, want string }{
		// Arabic-Indic digits are AN: they reorder as numbers even with no
		// strong right-to-left letter around them.
		{"رقم ١٢ - ٣٤ هنا", "انه ٣٤ - ١٢ مقر"},
		{"١٢ - ٣٤", "٣٤ - ١٢"},
		{"abc ١٢ - ٣٤ def", "abc ٣٤ - ١٢ def"},
		{"(١٢) - [٣٤]", "(١٢) - [٣٤]"},
		// W5 before W6: a percent sign or plus next to European digits
		// joins the number.
		{"الخصم 15% اليوم", "مويلا %15 مصخلا"},
		{"نسبة -5% هذا العام", "ماعلا اذه %5- ةبسن"},
		{"الهاتف +1-555-0100 للتواصل", "لصاوتلل 0100-555-1+ فتاهلا"},
		{"see סעיף 4(ב) below", "see (ב)4 ףיעס below"},
		// L1: a tab, and whitespace at the end of the line, are at the
		// paragraph's level.
		{"שלום\tעולם abc", "abc םלוע\tםולש"},
		{"abc  שלום  ", "abc  םולש  "},
		{"  مرحبا 12", "12 ابحرم  "},
	}
	for _, c := range cases {
		if got := reorderBiDi(c.in, DirAuto); got != c.want {
			t.Errorf("reorderBiDi(%q) = %q, want %q", c.in, got, c.want)
		}
		if got, _ := shapeVisualRTLText(c.in, func(rune) bool { return false }); got != c.want {
			t.Errorf("shapeVisualRTLText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
