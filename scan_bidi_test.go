package gopdf

import (
	"testing"
	"unicode"
)

func TestArabicShapeWordStandardAndLigatures(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []rune
	}{
		{
			name: "empty",
			in:   "",
			want: nil,
		},
		{
			name: "ascii_passthrough",
			in:   "Hello 123!",
			want: []rune("Hello 123!"),
		},
		{
			name: "marhaba_contextual_forms",
			// م (init) + ر (final, R-only) + ح (init) + ب (medial) + ا (final)
			in:   "مرحبا",
			want: []rune{0xFEE3, 0xFEAE, 0xFEA3, 0xFE92, 0xFE8E},
		},
		{
			name: "salam_final_lam_alef",
			// س (init) + لا (final ligature) + م (isolated)
			in:   "سلام",
			want: []rune{0xFEB3, 0xFEFC, 0xFEE1},
		},
		{
			name: "isolated_lam_alef_variants",
			// لا  لأ  لإ  لآ separated by spaces
			in:   "لا لأ لإ لآ",
			want: []rune{0xFEFB, ' ', 0xFEF7, ' ', 0xFEF9, ' ', 0xFEF5},
		},
		{
			name: "final_lam_alef_variants",
			// بلا  بلأ  بلإ  بلآ
			in: "بلا بلأ بلإ بلآ",
			want: []rune{
				0xFE91, 0xFEFC, ' ',
				0xFE91, 0xFEF8, ' ',
				0xFE91, 0xFEFA, ' ',
				0xFE91, 0xFEF6,
			},
		},
		{
			name: "al_islam_both_lam_alef_forms",
			// ا (iso) + لإ (iso, since ا doesn't join left) + س (init) + لا (final) + م (iso)
			in:   "الإسلام",
			want: []rune{0xFE8D, 0xFEF9, 0xFEB3, 0xFEFC, 0xFEE1},
		},
		{
			name: "hamza_non_joining_and_extensions",
			// ء (iso) + ب (init) + ئ (medial) + ؤ (final) + ة (iso) + ى (iso)
			in:   "ءبئؤةى",
			want: []rune{0xFE80, 0xFE91, 0xFE8C, 0xFE86, 0xFE93, 0xFEEF},
		},
		{
			name: "ila_alef_maksura_final",
			// إ (iso) + ل (init) + ى (final)
			in:   "إلى",
			want: []rune{0xFE87, 0xFEDF, 0xFEF0},
		},
		{
			name: "madrasa_teh_marbuta_final",
			// م (init) + د (final) + ر (iso) + س (init) + ة (final)
			in:   "مدرسة",
			want: []rune{0xFEE3, 0xFEAA, 0xFEAD, 0xFEB3, 0xFE94},
		},
		{
			name: "persian_extensions_pazhuhesh",
			// پ (init) + ژ (final) + و (iso) + ه (init) + ش (final)
			in:   "پژوهش",
			want: []rune{0xFB58, 0xFB8B, 0xFEED, 0xFEEB, 0xFEB6},
		},
		{
			name: "persian_gaf_tcheh_keheh_farsi_yeh",
			// گ (init) + چ (medial) + ک (medial) + ی (final)
			in:   "گچکی",
			want: []rune{0xFB94, 0xFB7D, 0xFB91, 0xFBFD},
		},
		{
			name: "persian_zwnj_breaks_joining",
			// می\u200cخواهم -> م(init) ی(final) خ(init) و(final) ا(iso) ه(init) م(final)
			in:   "می\u200cخواهم",
			want: []rune{0xFEE3, 0xFBFD, 0xFEA7, 0xFEEE, 0xFE8D, 0xFEEB, 0xFEE2},
		},
		{
			name: "tatweel_join_causing",
			// ب (init) + ـ (tatweel) + ب (final)
			in:   "بـب",
			want: []rune{0xFE91, 0x0640, 0xFE90},
		},
		{
			name: "transparent_combining_marks_harakat",
			// ب + Fatha(064E) + ا + ب + Damma(064F) + SuperscriptAlef(0670)
			// ب joins forward past Fatha to ا -> init; ا joins backward past Fatha to ب -> final
			in:   string([]rune{0x0628, 0x064E, 0x0627, 0x0628, 0x064F, 0x0670}),
			want: []rune{0xFE91, 0x064E, 0xFE8E, 0xFE8F, 0x064F, 0x0670},
		},
		{
			name: "lam_alef_with_intervening_fatha_and_shadda",
			// س + ل + Shadda(0651) + Fatha(064E) + ا + م
			in:   string([]rune{0x0633, 0x0644, 0x0651, 0x064E, 0x0627, 0x0645}),
			want: []rune{0xFEB3, 0xFEFC, 0x0651, 0x064E, 0xFEE1},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := []rune(shapeArabicWord(tc.in))
			if len(got) != len(tc.want) {
				t.Fatalf("shapeArabicWord(%q): len=%d (%U), want len=%d (%U)", tc.in, len(got), got, len(tc.want), tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("rune[%d] = %U, want %U (full got=%U want=%U)", i, got[i], tc.want[i], got, tc.want)
				}
			}
		})
	}
}

func TestArabicShapingTableCoverage(t *testing.T) {
	// Every standard Arabic letter U+0621..U+063A and U+0641..U+064A must
	// shape into Presentation Forms-B (U+063B..U+063F have no Unicode
	// Presentation Forms; U+0640 is join-causing Tatweel).
	for r := rune(0x0621); r <= 0x064A; r++ {
		if r >= 0x063B && r <= 0x0640 {
			continue
		}
		got := []rune(shapeArabicWord(string(r)))
		if len(got) != 1 || got[0] < 0xFE70 || got[0] > 0xFEFF {
			t.Errorf("isolated %U shaped to %U, expected Forms-B U+FE70..U+FEFF", r, got)
		}
	}
	// Every required Persian/Urdu extension must have an entry.
	for _, r := range []rune{'پ', 'چ', 'ژ', 'گ', 'ک', 'ی', 'ة', 'ى', 'ئ', 'ؤ', 'إ', 'أ', 'آ'} {
		got := []rune(shapeArabicWord(string(r)))
		if len(got) != 1 || got[0] == r {
			t.Errorf("extension %c (%U) did not shape to a presentation form: %U", r, r, got)
		}
	}
}

func TestArabicShapingRunes(t *testing.T) {
	runes := arabicShapingRunes()
	if len(runes) < 120 {
		t.Fatalf("arabicShapingRunes() returned only %d runes, expected >=120", len(runes))
	}
	seen := make(map[rune]bool, len(runes))
	for i, r := range runes {
		if r == 0 {
			t.Fatalf("arabicShapingRunes()[%d] is zero", i)
		}
		if seen[r] {
			t.Fatalf("duplicate rune %U in arabicShapingRunes()", r)
		}
		seen[r] = true
		if i > 0 && runes[i-1] >= r {
			t.Fatalf("arabicShapingRunes() not strictly sorted at index %d: %U >= %U", i, runes[i-1], r)
		}
	}
	// Verify all 8 Lam-Alef ligatures and representative Persian/Arabic forms are included.
	for _, want := range []rune{
		0xFE80, 0xFE8D, 0xFE91, 0xFEF4,
		0xFEF5, 0xFEF6, 0xFEF7, 0xFEF8, 0xFEF9, 0xFEFA, 0xFEFB, 0xFEFC,
		0xFB56, 0xFB7A, 0xFB8A, 0xFB8E, 0xFB92, 0xFBFC,
	} {
		if !seen[want] {
			t.Errorf("arabicShapingRunes() missing expected presentation form %U", want)
		}
	}
	// Mutating the returned slice must not corrupt subsequent calls.
	runes[0] = 'X'
	again := arabicShapingRunes()
	if again[0] == 'X' {
		t.Fatal("arabicShapingRunes() returned shared backing array")
	}
}

func TestBiDiShapeVisualRTLText(t *testing.T) {
	t.Run("non_rtl_passthrough", func(t *testing.T) {
		for _, s := range []string{"", "Hello, World! (2026)", "12345", "Ελληνικά + Кириллица + 日本語", "٢٠٢٦"} {
			vis, isRTL := shapeVisualRTLText(s, nil)
			if isRTL {
				t.Errorf("shapeVisualRTLText(%q): isRTL=true, want false", s)
			}
			if vis != s {
				t.Errorf("shapeVisualRTLText(%q) = %q, want unchanged", s, vis)
			}
		}
	})

	t.Run("pure_hebrew_visual_reversal", func(t *testing.T) {
		in := "שלום עולם"
		vis, isRTL := shapeVisualRTLText(in, nil)
		if !isRTL {
			t.Fatal("expected isRTL=true for Hebrew")
		}
		want := "םלוע םולש"
		if vis != want {
			t.Errorf("got %q (%U), want %q (%U)", vis, []rune(vis), want, []rune(want))
		}
	})

	t.Run("hebrew_with_niqqud_clusters_preserved", func(t *testing.T) {
		// ש + Qamats(05B8) + ShinDot(05C1) + ל + ו + Holam(05B9) + ם
		in := string([]rune{0x05E9, 0x05B8, 0x05C1, 0x05DC, 0x05D5, 0x05B9, 0x05DD})
		vis, isRTL := shapeVisualRTLText(in, nil)
		if !isRTL {
			t.Fatal("expected isRTL=true")
		}
		// Visual order: [ם] [ו + 05B9] [ל] [ש + 05B8 + 05C1]
		want := []rune{0x05DD, 0x05D5, 0x05B9, 0x05DC, 0x05E9, 0x05B8, 0x05C1}
		if got := []rune(vis); string(got) != string(want) {
			t.Errorf("got %U, want %U", got, want)
		}
	})

	t.Run("arabic_sentence_with_harakat_clusters", func(t *testing.T) {
		// بَاب -> shaped: [FE91, 064E], [FE8E], [FE8F]
		// visual reversed: [FE8F], [FE8E], [FE91, 064E]
		in := string([]rune{0x0628, 0x064E, 0x0627, 0x0628})
		vis, isRTL := shapeVisualRTLText(in, nil)
		if !isRTL {
			t.Fatal("expected isRTL=true")
		}
		want := []rune{0xFE8F, 0xFE8E, 0xFE91, 0x064E}
		if got := []rune(vis); string(got) != string(want) {
			t.Errorf("got %U, want %U", got, want)
		}
	})

	t.Run("pure_arabic_two_words", func(t *testing.T) {
		// "مرحبا سلام"
		// مرحبا shaped: FE E3, FE AE, FE A3, FE 92, FE 8E -> reversed: FE 8E, FE 92, FE A3, FE AE, FE E3
		// سلام shaped: FE B3, FE FC, FE E1 -> reversed: FE E1, FE FC, FE B3
		vis, isRTL := shapeVisualRTLText("مرحبا سلام", nil)
		if !isRTL {
			t.Fatal("expected isRTL=true")
		}
		want := []rune{0xFEE1, 0xFEFC, 0xFEB3, ' ', 0xFE8E, 0xFE92, 0xFEA3, 0xFEAE, 0xFEE3}
		if got := []rune(vis); string(got) != string(want) {
			t.Errorf("got %U, want %U", got, want)
		}
	})

	t.Run("rtl_with_embedded_digits_dates_and_currency", func(t *testing.T) {
		// "السعر $12.50 ريال": after Arabic letters the number is an Arabic
		// number (UAX #9 W2), so "$" is neutral and takes the right-to-left
		// side: "12.50$", as FriBidi and every UAX #9 renderer lay it out.
		vis, isRTL := shapeVisualRTLText("السعر $12.50 ريال", nil)
		if !isRTL {
			t.Fatal("expected isRTL=true")
		}
		want := reverseRunesStr(shapeArabicWord("ريال")) + " 12.50$ " + reverseRunesStr(shapeArabicWord("السعر"))
		if vis != want {
			t.Errorf("got %q (%U), want %q (%U)", vis, []rune(vis), want, []rune(want))
		}

		// Date with hyphens: "تاريخ 2026-12-06"
		visDate, isRTLDate := shapeVisualRTLText("تاريخ 2026-12-06", nil)
		if !isRTLDate {
			t.Fatal("expected isRTL=true")
		}
		// The hyphens between Arabic numbers are neutral (W4 joins only
		// European numbers), so the parts are laid out right to left.
		wantDate := "06-12-2026 " + reverseRunesStr(shapeArabicWord("تاريخ"))
		if visDate != wantDate {
			t.Errorf("date got %q, want %q", visDate, wantDate)
		}

		// Arabic-Indic digits inside Arabic sentence stay LTR: "عام ٢٠٢٦"
		visAN, isRTLAN := shapeVisualRTLText("عام ٢٠٢٦", nil)
		if !isRTLAN {
			t.Fatal("expected isRTL=true")
		}
		wantAN := "٢٠٢٦ " + reverseRunesStr(shapeArabicWord("عام"))
		if visAN != wantAN {
			t.Errorf("arabic-indic got %q (%U), want %q (%U)", visAN, []rune(visAN), wantAN, []rune(wantAN))
		}
	})

	t.Run("rtl_with_embedded_latin_phrase", func(t *testing.T) {
		// "مرحبا Hello World هنا" -> "هنا"(rev) + " Hello World " + "مرحبا"(rev)
		vis, isRTL := shapeVisualRTLText("مرحبا Hello World هنا", nil)
		if !isRTL {
			t.Fatal("expected isRTL=true")
		}
		want := reverseRunesStr(shapeArabicWord("هنا")) + " Hello World " + reverseRunesStr(shapeArabicWord("مرحبا"))
		if vis != want {
			t.Errorf("got %q, want %q", vis, want)
		}
	})

	t.Run("ltr_paragraph_with_embedded_rtl", func(t *testing.T) {
		// First strong char is Latin 'H' -> base LTR; embedded Arabic is shaped & reversed in place.
		vis, isRTL := shapeVisualRTLText("Hello مرحبا World", nil)
		if !isRTL {
			t.Fatal("expected isRTL=true for mixed LTR+RTL")
		}
		want := "Hello " + reverseRunesStr(shapeArabicWord("مرحبا")) + " World"
		if vis != want {
			t.Errorf("got %q, want %q", vis, want)
		}
	})

	t.Run("paired_bracket_mirroring_in_rtl", func(t *testing.T) {
		// All 5 required paired brackets: () [] {} <> «»
		pairs := [][2]string{
			{"(", ")"},
			{"[", "]"},
			{"{", "}"},
			{"<", ">"},
			{"«", "»"},
		}
		for _, p := range pairs {
			in := "مرحبا " + p[0] + "عربي" + p[1]
			vis, isRTL := shapeVisualRTLText(in, nil)
			if !isRTL {
				t.Fatalf("expected isRTL=true for %q", in)
			}
			want := p[0] + reverseRunesStr(shapeArabicWord("عربي")) + p[1] + " " + reverseRunesStr(shapeArabicWord("مرحبا"))
			if vis != want {
				t.Errorf("pair %s%s: got %q (%U), want %q (%U)", p[0], p[1], vis, []rune(vis), want, []rune(want))
			}
		}

		// Paired brackets around embedded LTR/digits inside RTL stay properly oriented visually.
		vis2, _ := shapeVisualRTLText("مرحبا (PDF) [2026]", nil)
		want2 := "[2026] (PDF) " + reverseRunesStr(shapeArabicWord("مرحبا"))
		if vis2 != want2 {
			t.Errorf("mixed brackets: got %q, want %q", vis2, want2)
		}

		// Hebrew with parentheses.
		visHeb, _ := shapeVisualRTLText("שלום (עולם)", nil)
		wantHeb := "(םלוע) םולש"
		if visHeb != wantHeb {
			t.Errorf("hebrew brackets: got %q, want %q", visHeb, wantHeb)
		}
	})

	t.Run("fontHasRune_fallback_to_base_runes", func(t *testing.T) {
		// Font supports base Arabic U+0600..U+06FF only, NO Presentation Forms.
		baseOnly := func(r rune) bool {
			return r < 0xFB50
		}
		vis, isRTL := shapeVisualRTLText("سلام", baseOnly)
		if !isRTL {
			t.Fatal("expected isRTL=true")
		}
		// Must fall back to base runes (no Presentation Forms) while still reversing RTL visually!
		want := []rune{'م', 'ا', 'ل', 'س'}
		got := []rune(vis)
		if string(got) != string(want) {
			t.Errorf("base-only fallback got %U, want %U", got, want)
		}
		for _, r := range got {
			if r >= 0xFB50 {
				t.Errorf("fallback emitted unsupported presentation form %U", r)
			}
		}

		// Partial font: supports Forms-B individual letters, lacks final Lam-Alef U+FEFC.
		noLig := func(r rune) bool {
			return r != 0xFEFC
		}
		visNoLig, isRTLNoLig := shapeVisualRTLText("سلام", noLig)
		if !isRTLNoLig {
			t.Fatal("expected isRTL=true")
		}
		// Logical fallback: س(init=FEB3) + ل(medial=FEE0) + ا(final=FE8E) + م(iso=FEE1)
		// Reversed visual: FEE1, FE8E, FEE0, FEB3
		wantNoLig := []rune{0xFEE1, 0xFE8E, 0xFEE0, 0xFEB3}
		if got := []rune(visNoLig); string(got) != string(wantNoLig) {
			t.Errorf("partial-font fallback got %U, want %U", got, wantNoLig)
		}
		for _, r := range visNoLig {
			if !noLig(r) && !unicode.IsSpace(r) {
				t.Errorf("emitted forbidden rune %U", r)
			}
		}
	})
}

func reverseRunesStr(s string) string {
	r := []rune(s)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}
