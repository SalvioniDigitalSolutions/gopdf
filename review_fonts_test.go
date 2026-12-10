package gopdf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
)

func reviewFontsPut16(b *bytes.Buffer, v uint16) {
	var x [2]byte
	binary.BigEndian.PutUint16(x[:], v)
	b.Write(x[:])
}

// reviewFontsLayoutTable builds a GSUB/GPOS table with one feature (tag)
// enabling lookup 0, which holds the given subtables at the given offsets
// (relative to the lookup table, as the format has them) followed by the
// subtable bytes.
func reviewFontsLayoutTable(tag string, lookupType uint16, subOffsets []uint16, subtables []byte) []byte {
	var t bytes.Buffer
	reviewFontsPut16(&t, 1)
	reviewFontsPut16(&t, 0)
	reviewFontsPut16(&t, 10) // ScriptList
	reviewFontsPut16(&t, 12) // FeatureList
	reviewFontsPut16(&t, 26) // LookupList
	reviewFontsPut16(&t, 0)  // ScriptList: no scripts
	reviewFontsPut16(&t, 1)  // FeatureList: one feature
	t.WriteString(tag)
	reviewFontsPut16(&t, 8) // feature table at 20
	reviewFontsPut16(&t, 0) // featureParams
	reviewFontsPut16(&t, 1) // one lookup
	reviewFontsPut16(&t, 0) // lookup 0
	reviewFontsPut16(&t, 1) // LookupList at 26: one lookup
	reviewFontsPut16(&t, 4) // lookup at 30
	reviewFontsPut16(&t, lookupType)
	reviewFontsPut16(&t, 0) // flags
	reviewFontsPut16(&t, uint16(len(subOffsets)))
	for _, o := range subOffsets {
		reviewFontsPut16(&t, o)
	}
	t.Write(subtables)
	return t.Bytes()
}

func reviewFontsAllocated(fn func()) uint64 {
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	fn()
	runtime.ReadMemStats(&m1)
	return m1.TotalAlloc - m0.TotalAlloc
}

// TestReviewFontsGSUBNestedContextFanoutBounded verifies that GSUB
// context rules calling lookups that call them back cannot multiply the
// work: one rule with 16 actions naming its own lookup ran 16^5 nested
// lookups (and with a few hundred actions, effectively for ever) on a
// single glyph, as nothing but the depth limit bounded the recursion.
func TestReviewFontsGSUBNestedContextFanoutBounded(t *testing.T) {
	const actions = 16
	var sub bytes.Buffer
	reviewFontsPut16(&sub, 3) // Context Format 3
	reviewFontsPut16(&sub, 1) // one input glyph
	reviewFontsPut16(&sub, actions)
	reviewFontsPut16(&sub, uint16(8+4*actions)) // its coverage
	for i := 0; i < actions; i++ {
		reviewFontsPut16(&sub, 0) // sequenceIndex
		reviewFontsPut16(&sub, 0) // lookup 0: this one
	}
	reviewFontsPut16(&sub, 1) // coverage Format 1
	reviewFontsPut16(&sub, 1)
	reviewFontsPut16(&sub, 1) // glyph 1
	gsub := reviewFontsLayoutTable("calt", 5, []uint16{8}, sub.Bytes())

	f := &ttfFont{numGlyphs: 10, tables: map[string][]byte{"GSUB": gsub}}
	f.parseGSUB(newOTParseBudget(f.numGlyphs))
	if f.layout == nil || len(f.layout.activeLookups) != 1 || len(f.layout.lookups[0].context) != 1 {
		t.Fatalf("test GSUB did not parse as one active context lookup")
	}
	var gids []uint16
	n := reviewFontsAllocated(func() {
		gids, _ = f.applyGSUB([]uint16{1}, []rune{'a'})
	})
	if len(gids) != 1 || gids[0] != 1 {
		t.Errorf("applyGSUB = %v, want [1]", gids)
	}
	if n > 4<<20 {
		t.Errorf("shaping one glyph allocated %d bytes, want < 4 MiB: nested lookups are not bounded", n)
	}
}

// TestReviewFontsGPOSLongTextKeepsPositioning verifies that GPOS
// positioning reaches the end of a long run in a real font. A fixed cap
// of 524,288 steps per run was spent by Liberation Sans' contextual
// lookups long before its pair adjustments ran, so a 30,000-glyph run
// lost every kerning pair.
func TestReviewFontsGPOSLongTextKeepsPositioning(t *testing.T) {
	data, err := os.ReadFile("/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf")
	if err != nil {
		t.Skip("Liberation Sans not installed")
	}
	f, err := parseTTF(data)
	if err != nil {
		t.Fatal(err)
	}
	short := f.applyGPOS([]uint16{f.cmap['A'], f.cmap['V']})
	if short[0].xAdv == 0 {
		t.Skip("this Liberation Sans has no GPOS pair adjustment for AV")
	}
	rs := []rune(strings.Repeat("AV ", 10000))
	gids := make([]uint16, len(rs))
	for i, r := range rs {
		gids[i] = f.cmap[r]
	}
	out := f.applyGPOS(gids)
	for _, i := range []int{0, len(gids) / 2, len(gids) - 3} {
		if out[i] != short[0] {
			t.Errorf("glyph %d of %d (A before V) positioned %+v, want %+v as in a two-glyph run",
				i, len(gids), out[i], short[0])
		}
	}
}

// TestReviewFontsGPOSKernAliasedSubtablesOnce verifies that a 'kern'
// lookup listing one PairPos subtable many times keeps it once. Each
// copy was consulted for every pair measured, so a few kilobytes of
// offsets made every TextWidth call thousands of times slower.
func TestReviewFontsGPOSKernAliasedSubtablesOnce(t *testing.T) {
	const copies = 2000
	subAt := uint16(6 + 2*copies)
	offs := make([]uint16, copies)
	for i := range offs {
		offs[i] = subAt
	}
	var sub bytes.Buffer
	reviewFontsPut16(&sub, 1)      // PairPos Format 1
	reviewFontsPut16(&sub, 18)     // coverage
	reviewFontsPut16(&sub, 0x0004) // valueFormat1 = XAdvance
	reviewFontsPut16(&sub, 0)      // valueFormat2
	reviewFontsPut16(&sub, 1)      // one pair set
	reviewFontsPut16(&sub, 12)     // at 12
	reviewFontsPut16(&sub, 1)      // one pair
	reviewFontsPut16(&sub, 2)      // second glyph 2
	minus50 := int16(-50)
	reviewFontsPut16(&sub, uint16(minus50))
	reviewFontsPut16(&sub, 1) // coverage Format 1 at 18
	reviewFontsPut16(&sub, 1)
	reviewFontsPut16(&sub, 1) // glyph 1
	gpos := reviewFontsLayoutTable("kern", 2, offs, sub.Bytes())

	f := &ttfFont{numGlyphs: 10, tables: map[string][]byte{"GPOS": gpos}}
	f.parseGPOSKerning(newOTParseBudget(f.numGlyphs))
	if got := f.kerning(1, 2); got != -50 {
		t.Errorf("kerning(1, 2) = %d, want -50", got)
	}
	if got := f.kerning(1, 3); got != 0 {
		t.Errorf("kerning(1, 3) = %d, want 0", got)
	}
	if len(f.gposKern) != 1 || len(f.gposKern[0]) != 1 {
		n := 0
		for _, lk := range f.gposKern {
			n += len(lk)
		}
		t.Errorf("kern lookups hold %d subtables, want the 1 the table has", n)
	}
}

// TestReviewFontsBidiOtherRTLScripts verifies that Syriac, Thaana and
// NKo text is right-to-left. They were classified as left-to-right
// letters, so a Syriac word in a Latin line was drawn backwards.
func TestReviewFontsBidiOtherRTLScripts(t *testing.T) {
	for _, c := range []struct{ name, word, reversed string }{
		{"Syriac", "ܐܒܓ", "ܓܒܐ"},
		{"Thaana", "ދވމ", "މވދ"},
		{"NKo", "ߊߋߌ", "ߌߋߊ"},
		{"Samaritan", "ࠀࠁࠂ", "ࠂࠁࠀ"},
	} {
		if got, want := reorderBiDi("ab "+c.word, DirLTR), "ab "+c.reversed; got != want {
			t.Errorf("%s: reorderBiDi = %q, want %q", c.name, got, want)
		}
		if got := reorderBiDi(c.word, DirAuto); got != c.reversed {
			t.Errorf("%s alone: reorderBiDi = %q, want %q", c.name, got, c.reversed)
		}
	}
}

// TestReviewFontsToUnicodeLongBfrangeBounded verifies that a bfrange
// whose destination is a long string cannot build a huge map: every one
// of the 65,536 codes of <0000> <FFFF> got its own copy of a 1,000-byte
// destination, about 100 MB from one line of a ToUnicode stream.
func TestReviewFontsToUnicodeLongBfrangeBounded(t *testing.T) {
	dst := strings.Repeat("4E00", 500)
	cmap := []byte(fmt.Sprintf("1 beginbfrange <0000> <FFFF> <%s> endbfrange", dst))
	var m map[uint32]string
	n := reviewFontsAllocated(func() { m = parseToUnicodeCMap(cmap) })
	total := 0
	for _, s := range m {
		total += len(s)
	}
	if total > 8<<20 || n > 32<<20 {
		t.Errorf("a %d-byte ToUnicode CMap built %d bytes of text (allocated %d), want < 8 MiB",
			len(cmap), total, n)
	}
	if got := m[0]; !strings.HasPrefix(got, "一一") {
		t.Errorf("code 0 maps to %q..., want the destination string", got[:min(len(got), 6)])
	}
	// An ordinary single-character bfrange is read in full.
	m = parseToUnicodeCMap([]byte("1 beginbfrange <0000> <FFFF> <0041> endbfrange"))
	if len(m) != 65536 {
		t.Errorf("single-character bfrange gave %d codes, want 65536", len(m))
	}
}
