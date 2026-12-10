package gopdf

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// --- 1. scan_rich_layout.go: computeTableRowBounds panic guard ---

func TestAuditComputeTableRowBoundsOneRowBorderless(t *testing.T) {
	// A 1-row borderless table on a page that has unrelated horizontal rules
	// elsewhere yields len(hYs) == 0 == nRows-1, which previously panicked on hYs[0].
	sl := &structuralLines{
		hLines: []detectedRule{
			{x0: 10, y0: 20, x1: 500, y1: 20},   // header rule well above table
			{x0: 10, y0: 700, x1: 500, y1: 700}, // footer rule well below table
		},
	}
	colBounds := [][2]float64{{50, 180}, {180, 320}}
	bounds := computeTableRowBounds(1, 50, 200, 320, 230, colBounds, nil, sl, 1.0, 1.0)
	if len(bounds) != 1 {
		t.Fatalf("len(bounds) = %d, want 1", len(bounds))
	}
	if math.Abs(bounds[0][0]-200) > 0.1 || math.Abs(bounds[0][1]-230) > 0.1 {
		t.Errorf("bounds[0] = %v, want [200 230]", bounds[0])
	}

	// Verify 2-row table with 1 interior horizontal rule still partitions cleanly.
	sl2 := &structuralLines{
		hLines: []detectedRule{
			{x0: 50, y0: 215, x1: 320, y1: 215},
		},
	}
	bounds2 := computeTableRowBounds(2, 50, 200, 320, 240, colBounds, nil, sl2, 1.0, 1.0)
	if len(bounds2) != 2 {
		t.Fatalf("len(bounds2) = %d, want 2", len(bounds2))
	}
	if math.Abs(bounds2[0][1]-215) > 0.1 || math.Abs(bounds2[1][0]-215) > 0.1 {
		t.Errorf("bounds2 = %v, want split at 215", bounds2)
	}
}

// --- 2. cmap_predefined.go: UTF-16 surrogates, redaction alignment, begincidrange ---

func TestAuditDecodePredefinedUTF16SurrogatesAndSpans(t *testing.T) {
	t.Run("SurrogatePairKeeps2ByteSpanAlignment", func(t *testing.T) {
		// "A" (0041) + U+2000B (D840 DC0B) + "B" (0042)
		raw := []byte{0x00, 0x41, 0xD8, 0x40, 0xDC, 0x0B, 0x00, 0x42}
		got, spans := decodePredefinedUTF16(raw)
		want := "A\U0002000BB"
		if got != want {
			t.Fatalf("decoded = %q, want %q", got, want)
		}
		if len(spans) != len(raw)/2 {
			t.Fatalf("len(spans) = %d, want %d (one per 2-byte code unit)", len(spans), len(raw)/2)
		}
		sum := 0
		for _, n := range spans {
			if n <= 0 {
				t.Errorf("span entry %d should be > 0 so fragmentText does not inject U+FFFD: %v", n, spans)
			}
			sum += n
		}
		if sum != len(got) {
			t.Fatalf("sum(spans) = %d, want %d", sum, len(got))
		}

		// Verify codeSlice and fragmentText stay exact across every UTF-8 slice boundary.
		run := &TextRun{Text: got, codes: raw, codeStep: 2, codeText: spans}
		if frag := fragmentText(run); frag != want {
			t.Errorf("fragmentText = %q, want %q", frag, want)
		}
		// Keep only "A" -> [0:1] must not orphan high surrogate 0xD840.
		if c := run.codeSlice(0, 1); !bytes.Equal(c, []byte{0x00, 0x41}) {
			t.Errorf("codeSlice(0,1) = % X, want 00 41", c)
		}
		// Keep only U+2000B -> [1:5] must keep both surrogates together.
		if c := run.codeSlice(1, 5); !bytes.Equal(c, []byte{0xD8, 0x40, 0xDC, 0x0B}) {
			t.Errorf("codeSlice(1,5) = % X, want D8 40 DC 0B", c)
		}
		// Keep only "B" -> [5:6] must not orphan low surrogate 0xDC0B.
		if c := run.codeSlice(5, 6); !bytes.Equal(c, []byte{0x00, 0x42}) {
			t.Errorf("codeSlice(5,6) = % X, want 00 42", c)
		}
	})

	t.Run("UnpairedSurrogatesNeverSwallowFollowingChars", func(t *testing.T) {
		cases := []struct {
			name string
			raw  []byte
			want string
		}{
			{
				name: "HighSurrogateBeforeBMP",
				raw:  []byte{0xD8, 0x00, 0x00, 0x41},
				want: "\uFFFDA",
			},
			{
				name: "LowSurrogateBeforeBMP",
				raw:  []byte{0xDC, 0x00, 0x00, 0x42},
				want: "\uFFFDB",
			},
			{
				name: "HighSurrogateBeforeValidPair",
				raw:  []byte{0xD8, 0x00, 0xD8, 0x40, 0xDC, 0x0B},
				want: "\uFFFD\U0002000B",
			},
			{
				name: "TrailingHighSurrogate",
				raw:  []byte{0x00, 0x41, 0xD8, 0x00},
				want: "A\uFFFD",
			},
			{
				name: "TrailingLowSurrogate",
				raw:  []byte{0x00, 0x41, 0xDC, 0x00},
				want: "A\uFFFD",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, spans := decodePredefinedUTF16(tc.raw)
				if got != tc.want {
					t.Errorf("decoded = %q, want %q", got, tc.want)
				}
				if len(spans) != len(tc.raw)/2 {
					t.Errorf("len(spans) = %d, want %d", len(spans), len(tc.raw)/2)
				}
				sum := 0
				for _, n := range spans {
					sum += n
				}
				if sum != len(got) {
					t.Errorf("sum(spans) = %d, want %d", sum, len(got))
				}
			})
		}
	})
}

func TestAuditPredefinedUTF16RedactionAfterSurrogate(t *testing.T) {
	// Build a PDF with UniJIS-UTF16-H containing "A\U0002000BSECRET" and redact
	// "SECRET"; before the fix, the 4-byte surrogate pair produced only 1 span
	// entry, shifting codeSlice offsets for every following glyph.
	doc := New()
	doc.Compress = false
	doc.AddPage()
	r0 := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r0)
	cidFont := u.AddObject(Dict{
		"Type": Name("Font"), "Subtype": Name("CIDFontType0"), "BaseFont": Name("KozMinPro-Regular"),
		"CIDSystemInfo": Dict{"Registry": String("Adobe"), "Ordering": String("Japan1"), "Supplement": int64(6)},
		"DW":            int64(1000),
	})
	fUTF16 := u.AddObject(Dict{
		"Type": Name("Font"), "Subtype": Name("Type0"), "BaseFont": Name("KozMinPro-Regular"),
		"Encoding": Name("UniJIS-UTF16-H"), "DescendantFonts": Array{cidFont},
	})
	if err := u.SetPageEntry(0, "Resources", Dict{"Font": Dict{"FJ": fUTF16}}); err != nil {
		t.Fatal(err)
	}
	pg, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	// A (0041) + U+2000B (D840 DC0B) + SECRET (0053 0045 0043 0052 0045 0054) + Z (005A)
	pg.op("BT /FJ 12 Tf 72 700 Td <0041D840DC0B005300450043005200450054005A> Tj ET")
	var src bytes.Buffer
	if _, err := u.WriteTo(&src); err != nil {
		t.Fatal(err)
	}

	r := NewReaderOrFail(t, src.Bytes())
	rd := Redact(r)
	rd.MatchSubstrings(true)
	rd.Text("SECRET")
	var redacted bytes.Buffer
	if _, err := rd.WriteTo(&redacted); err != nil {
		t.Fatal(err)
	}
	r2 := NewReaderOrFail(t, redacted.Bytes())
	got, err := r2.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "SECRET") {
		t.Errorf("redacted text still contains SECRET: %q", got)
	}
	if !strings.Contains(got, "A\U0002000B") || !strings.Contains(got, "Z") {
		t.Errorf("redacted text corrupted surrounding glyphs: got %q, want A\\U0002000B and Z preserved", got)
	}
}

func TestAuditParseEncodingCMapStreamCIDRangeUint32Max(t *testing.T) {
	// <FFFFFFFF> <FFFFFFFF> previously wrapped uint32 to 0 and exhausted the
	// 131072-entry budget writing bogus CIDs starting at 0x00000000.
	cmapBytes := []byte(`
begincmap
3 begincidrange
<FFFFFFFF> <FFFFFFFF> 42
<FFFFFFFE> <FFFFFFFF> 10
<00> <0001> 5
<> <> 7
<0102030405> <0102030406> 9
endcidrange
endcmap`)
	spec := &cmapSpec{}
	parseEncodingCMapStream(cmapBytes, spec)
	if len(spec.cidMap) != 2 {
		t.Fatalf("len(cidMap) = %d, want 2 (no uint32 wraparound, invalid lengths skipped)", len(spec.cidMap))
	}
	if got := spec.mapCID(0xFFFFFFFE); got != 10 {
		t.Errorf("mapCID(0xFFFFFFFE) = %d, want 10", got)
	}
	if got := spec.mapCID(0xFFFFFFFF); got != 11 {
		t.Errorf("mapCID(0xFFFFFFFF) = %d, want 11", got)
	}
	if _, exists := spec.cidMap[0]; exists {
		t.Error("uint32 wraparound wrote bogus entry at key 0")
	}
}

// --- 3. forms_author.go: TTF Identity-H, multiline, PDF/UA, /DA, radios, validation ---

func TestAuditFormsAuthorTTFIdentityHAndMultiline(t *testing.T) {
	ttfFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	doc := New()
	doc.Compress = false
	page := doc.AddPage()

	singleVal := "Qz94"
	multiVal := "LineOne\nLineTwo"

	if err := page.AddTextField("single", 50, 50, 200, 24, FieldOptions{
		Font: ttfFont, FontSize: 12, Value: singleVal,
	}); err != nil {
		t.Fatal(err)
	}
	if err := page.AddTextField("multi", 50, 100, 200, 60, FieldOptions{
		Font: ttfFont, FontSize: 12, Value: multiVal, Multiline: true,
	}); err != nil {
		t.Fatal(err)
	}

	data := docBytes(t, doc)

	// Verify embedded TTF text field emitted hex GIDs, not WinAnsi literal strings.
	var wantSingleHex strings.Builder
	for _, r := range singleVal {
		fmt.Fprintf(&wantSingleHex, "%04X", ttfFont.ttf.cmap[r])
	}
	if !bytes.Contains(data, []byte("<"+wantSingleHex.String()+"> Tj")) {
		t.Errorf("single TTF text field missing Identity-H hex GID string <%s> Tj", wantSingleHex.String())
	}
	if bytes.Contains(data, []byte("("+singleVal+") Tj")) {
		t.Error("single TTF text field emitted WinAnsi literal string for Identity-H font")
	}

	// Verify multiline field split on '\n' into two separate Tj operations.
	for _, part := range []string{"LineOne", "LineTwo"} {
		var hx strings.Builder
		for _, r := range part {
			fmt.Fprintf(&hx, "%04X", ttfFont.ttf.cmap[r])
		}
		if !bytes.Contains(data, []byte("<"+hx.String()+"> Tj")) {
			t.Errorf("multiline TTF field missing line %q hex GIDs <%s> Tj", part, hx.String())
		}
	}

	// Verify every rune from both fields was recorded in glyphUsage (present in subset ToUnicode).
	r := NewReaderOrFail(t, data)
	annots, _ := r.resolve(r.pages[0].dict["Annots"]).(Array)
	if len(annots) != 2 {
		t.Fatalf("annots = %d, want 2", len(annots))
	}
	w0, _ := r.resolve(annots[0]).(Dict)
	ap0, _ := r.resolve(w0["AP"]).(Dict)
	n0, _ := r.resolve(ap0["N"]).(*rawStream)
	res0, _ := r.resolve(n0.dict["Resources"]).(Dict)
	fonts0, _ := r.resolve(res0["Font"]).(Dict)
	fds := newFontDecoders(r, res0)
	var dec *fontDecoder
	for fn := range fonts0 {
		dec = fds.get(fn)
		if dec != nil {
			break
		}
	}
	if dec == nil {
		t.Fatal("failed to resolve embedded TTF font decoder from widget appearance resources")
	}
	rawBytes, err := hex.DecodeString(wantSingleHex.String())
	if err != nil {
		t.Fatal(err)
	}
	if decoded := dec.decode(String(rawBytes)); decoded != singleVal {
		t.Errorf("decoded TTF appearance text = %q, want %q (glyphUsage missing?)", decoded, singleVal)
	}

	// Standard-14 multiline field should also split on '\n' with Td, never embedding raw 0x0A inside Tj.
	doc2 := New()
	doc2.Compress = false
	p2 := doc2.AddPage()
	if err := p2.AddTextField("notes", 50, 50, 200, 60, FieldOptions{
		FontSize: 10, Value: "Alpha\nBeta\nGamma", Multiline: true,
	}); err != nil {
		t.Fatal(err)
	}
	d2 := docBytes(t, doc2)
	rNotes := NewReaderOrFail(t, d2)
	if fields := rNotes.FormFields(); len(fields) != 1 || fields[0].Value != "Alpha\nBeta\nGamma" {
		t.Errorf("multiline field round-trip /V = %+v", fields)
	}
	annots2, _ := rNotes.resolve(rNotes.pages[0].dict["Annots"]).(Array)
	if len(annots2) != 1 {
		t.Fatalf("notes annots = %d, want 1", len(annots2))
	}
	wn, _ := rNotes.resolve(annots2[0]).(Dict)
	apn, _ := rNotes.resolve(wn["AP"]).(Dict)
	stmN, _ := rNotes.resolve(apn["N"]).(*rawStream)
	apBytes, err := rNotes.decodeStream(stmN.dict, stmN.data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"(Alpha) Tj", "(Beta) Tj", "(Gamma) Tj"} {
		if !bytes.Contains(apBytes, []byte(want)) {
			t.Errorf("standard-14 multiline appearance missing %s:\n%s", want, string(apBytes))
		}
	}
	if bytes.Contains(apBytes, []byte("(Alpha\\nBeta")) || bytes.Contains(apBytes, []byte("(Alpha\nBeta")) {
		t.Errorf("multiline appearance emitted newline inside a single Tj:\n%s", string(apBytes))
	}
}

func TestAuditFormsAuthorPDFUAAndValidDAAndRadiosAndChoiceValidation(t *testing.T) {
	ttfFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	// 1. PDF/UA-1 and PDF/UA-2 forms must never pull in ZapfDingbats or unembedded Helvetica,
	// and must never emit malformed "0 Tf" without a font name operand.
	for _, mode := range []string{"PDFUA1", "PDFUA2"} {
		t.Run(mode, func(t *testing.T) {
			doc := New()
			doc.Compress = false
			doc.SetInfo(Info{Title: "Accessible Form"})
			doc.docLang = "en-US"
			if mode == "PDFUA1" {
				doc.SetPDFUA(true)
			} else {
				doc.SetPDFUA2(true)
			}
			p := doc.AddPage()
			p.op("/P << /MCID 0 >> BDC")
			p.SetFont(ttfFont, 12)
			p.Text(50, 50, "Form title")
			p.op("EMC")
			doc.structElems = append(doc.structElems, docStructElem{
				role: "P", page: p, mcid: 0, actualText: "Form title",
			})

			if err := p.AddTextField("fullname", 50, 80, 200, 22, FieldOptions{Value: "Ada"}); err != nil {
				t.Fatal(err)
			}
			if err := p.AddCheckbox("agree", 50, 120, 16, FieldOptions{Selected: true}); err != nil {
				t.Fatal(err)
			}
			if err := p.AddRadioButton("tier", "free", 50, 150, 14, FieldOptions{Selected: true}); err != nil {
				t.Fatal(err)
			}
			if err := p.AddRadioButton("tier", "pro", 120, 150, 14, FieldOptions{Selected: true}); err != nil {
				t.Fatal(err)
			}

			pdfBytes := docBytes(t, doc)
			if bytes.Contains(pdfBytes, []byte("ZapfDingbats")) {
				t.Errorf("%s form unexpectedly pulled in unembedded ZapfDingbats", mode)
			}
			if bytes.Contains(pdfBytes, []byte("/BaseFont /Helvetica")) {
				t.Errorf("%s form unexpectedly pulled in unembedded Helvetica", mode)
			}
			if bytes.Contains(pdfBytes, []byte("(0 Tf ")) {
				t.Errorf("%s form emitted malformed /DA starting with '0 Tf' (missing font operand)", mode)
			}

			r := NewReaderOrFail(t, pdfBytes)
			if mode == "PDFUA1" {
				if issues := r.CheckPDFUA(); len(issues) != 0 {
					t.Errorf("CheckPDFUA reported issues: %v", issues)
				}
			} else {
				if issues := r.CheckPDFUA2(); len(issues) != 0 {
					t.Errorf("CheckPDFUA2 reported issues: %v", issues)
				}
			}

			// Verify radio group has ONLY ONE widget with non-Off /AS ("pro") and
			// the earlier widget ("free") was reset to /AS /Off!
			annots, _ := r.resolve(r.pages[0].dict["Annots"]).(Array)
			selectedRadios := 0
			offRadios := 0
			for _, a := range annots {
				ad, _ := r.resolve(a).(Dict)
				parent, _ := r.resolve(ad["Parent"]).(Dict)
				if parent == nil {
					continue
				}
				if tStr, ok := r.resolve(parent["T"]).(String); ok && decodeTextString(tStr) == "tier" {
					as, _ := r.resolve(ad["AS"]).(Name)
					if as == "pro" {
						selectedRadios++
					} else if as == "Off" {
						offRadios++
					} else {
						t.Errorf("unexpected radio /AS = %q", as)
					}
				}
			}
			if selectedRadios != 1 || offRadios != 1 {
				t.Errorf("radio widget states: selected(pro)=%d off=%d, want 1 and 1", selectedRadios, offRadios)
			}
		})
	}

	// 2. AddChoiceField must reject empty name or non-positive dimensions.
	p := New().AddPage()
	if err := p.AddChoiceField("", 0, 0, 100, 20, []string{"a"}, FieldOptions{}); err == nil {
		t.Error("AddChoiceField accepted empty name")
	}
	if err := p.AddChoiceField("c", 0, 0, 0, 20, []string{"a"}, FieldOptions{}); err == nil {
		t.Error("AddChoiceField accepted zero width")
	}
	if err := p.AddChoiceField("c", 0, 0, 100, -5, []string{"a"}, FieldOptions{}); err == nil {
		t.Error("AddChoiceField accepted negative height")
	}
}

// --- 4. scan_barcodes_ext.go & scan_barcode_math.go ---

func encodeDMEDIFACT(chars []byte, unlatch bool) []byte {
	vals := make([]byte, 0, len(chars)+1)
	for _, ch := range chars {
		vals = append(vals, ch&0x3F)
	}
	if unlatch {
		vals = append(vals, 31)
	}
	var out []byte
	for i := 0; i < len(vals); i += 4 {
		n := min(4, len(vals)-i)
		var bits24 uint32
		for k := 0; k < n; k++ {
			bits24 |= uint32(vals[i+k]&0x3F) << uint(18-6*k)
		}
		nBytes := (n*6 + 7) / 8
		for b := 0; b < nBytes; b++ {
			out = append(out, byte((bits24>>uint(16-8*b))&0xFF))
		}
	}
	return out
}

func TestAuditDataMatrixEDIFACT3BytePackingAndUnlatch(t *testing.T) {
	cases := []struct {
		name      string
		edifact   string
		unlatch   bool
		asciiTail string
		want      string
	}{
		{"Full4Chars", "ABCD", false, "", "ABCD"},
		{"Full8Chars", "DATA2026", false, "", "DATA2026"},
		{"UnlatchAt0PlusASCII", "", true, "xyz", "xyz"},
		{"UnlatchAt1PlusASCII", "A", true, "xyz", "Axyz"},
		{"UnlatchAt2PlusASCII", "AB", true, "xyz", "ABxyz"},
		{"UnlatchAt3PlusASCII", "ABC", true, "xyz", "ABCxyz"},
		{"MultiGroupThenUnlatchAt1", "TEST1", true, "ok", "TEST1ok"},
		// ISO/IEC 16022 §5.2.8.2: one or two codewords left after an
		// EDIFACT group are ASCII, with no unlatch.
		{"ASCIITail1NoUnlatch", "ABCD", false, "Z", "ABCDZ"},
		{"ASCIITail2NoUnlatch", "ABCD", false, "XY", "ABCDXY"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cw := []uint8{240} // latch to EDIFACT
			cw = append(cw, encodeDMEDIFACT([]byte(tc.edifact), tc.unlatch)...)
			for i := 0; i < len(tc.asciiTail); i++ {
				cw = append(cw, tc.asciiTail[i]+1)
			}
			got, ok := decodeDataMatrixPayload(cw)
			if !ok || got != tc.want {
				t.Errorf("decodeDataMatrixPayload(% X) = (%q, %v), want (%q, true)", cw, got, ok, tc.want)
			}
		})
	}
}

func TestAuditPDF417ByteMode901AndByteShift913AndMaxSlots(t *testing.T) {
	t.Run("ByteMode901Length6kPlus5", func(t *testing.T) {
		for _, payload := range []string{"Hello", "Hello World", "0123456789abcdefg", "123456", "123456789012"} {
			allCW, _ := buildPDF417Matrix("byte", payload, 4, 1)
			ecCount := 1 << uint(1+1)
			got, ok := decodePDF417DataCodewords(allCW, ecCount)
			if !ok || got != payload {
				t.Errorf("payload %q (len=%d): got (%q, %v), want (%q, true)", payload, len(payload), got, ok, payload)
			}
		}
	})

	t.Run("ByteShift913PreservesTextSubMode", func(t *testing.T) {
		// Lower sub-mode: LL(27), 'a'(0), 'b'(1), ps-pad(29) -> 913 '@' -> 'c'(2), 'd'(3)
		// Both Lower sub-mode must survive 913 AND the trailing 29 pad must not shift 'c'.
		cw := []int{
			6, // dataLen = 6 (cw[1:6])
			27*30 + 0,
			1*30 + 29,
			913,
			int('@'),
			2*30 + 3,
		}
		got, ok := decodePDF417DataCodewords(cw, 0)
		if !ok || got != "ab@cd" {
			t.Errorf("Lower+913 = (%q, %v), want (\"ab@cd\", true)", got, ok)
		}

		// Mixed sub-mode: ML(28), '1'(1), '2'(2), ps-pad(29) -> 913 '!' -> '3'(3), '4'(4)
		cwMixed := []int{
			6,
			28*30 + 1,
			2*30 + 29,
			913,
			int('!'),
			3*30 + 4,
		}
		gotM, okM := decodePDF417DataCodewords(cwMixed, 0)
		if !okM || gotM != "12!34" {
			t.Errorf("Mixed+913 = (%q, %v), want (\"12!34\", true)", gotM, okM)
		}
	})

	t.Run("RejectsTotalSlotsOver928", func(t *testing.T) {
		// rowsDiv3=29, rowsMod3=2 -> numRows = 29*3 + 2 + 1 = 90.
		// dataCols = 15 -> totalSlots = 1350 > 928 (illegal in GF(929)).
		const dataCols = 15
		hints := []pdf417RowHit{
			{
				rowIdx:    0,
				rowsDiv3:  29,
				rowsMod3:  2,
				ecLevel:   1,
				dataCols:  dataCols,
				codewords: make([]int, dataCols),
			},
			{
				rowIdx:    1,
				rowsDiv3:  29,
				rowsMod3:  2,
				ecLevel:   1,
				dataCols:  dataCols,
				codewords: make([]int, dataCols),
			},
			{
				rowIdx:    2,
				rowsDiv3:  29,
				rowsMod3:  2,
				ecLevel:   1,
				dataCols:  dataCols,
				codewords: make([]int, dataCols),
			},
		}
		if val, ok := assembleAndDecodePDF417(hints, dataCols); ok {
			t.Errorf("assembleAndDecodePDF417 accepted totalSlots=1350 > 928: got %q", val)
		}
	})
}

func TestAuditQRV1FNC1SecondPositionConsumesAppIndicator(t *testing.T) {
	// Build a QR V1 bitstream:
	// Mode 9 (FNC1 second position: 1001) + 8-bit app indicator (0x41 = 'A')
	// + Mode 4 (Byte: 0100) + 8-bit count (5) + "HELLO" + Mode 0 (0000).
	var bits []uint8
	push := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, uint8((val>>uint(i))&1))
		}
	}
	push(9, 4)    // FNC1 second position
	push(0x41, 8) // mandatory 8-bit application indicator
	push(4, 4)    // Byte mode
	push(5, 8)    // count = 5
	for _, b := range []byte("HELLO") {
		push(int(b), 8)
	}
	push(0, 4) // terminator

	data := make([]uint8, (len(bits)+7)/8)
	for i, bit := range bits {
		if bit != 0 {
			data[i/8] |= 1 << uint(7-(i%8))
		}
	}

	got, ok := decodeQRDataPayload(data)
	if !ok || got != "HELLO" {
		t.Errorf("decodeQRDataPayload(FNC1-2nd + HELLO) = (%q, %v), want (\"HELLO\", true)", got, ok)
	}

	// Truncated mode 9 with fewer than 8 bits left must fail cleanly.
	if gotBad, okBad := decodeQRDataPayload([]uint8{0x90}); okBad {
		t.Errorf("truncated FNC1-2nd decoded unexpectedly: %q", gotBad)
	}
}

func TestAuditCLIHardeningZBarAndMathOCR(t *testing.T) {
	t.Run("LimitedBufferCapsAtLimit", func(t *testing.T) {
		lb := limitedBuffer{limit: 16}
		n, err := lb.Write([]byte("0123456789"))
		if err != nil || n != 10 || lb.overflow {
			t.Fatalf("first write: n=%d err=%v overflow=%v", n, err, lb.overflow)
		}
		n, err = lb.Write([]byte("abcdefghijkl"))
		if err != nil || n != 12 || !lb.overflow {
			t.Fatalf("second write: n=%d err=%v overflow=%v", n, err, lb.overflow)
		}
		if lb.buf.Len() != 16 || lb.buf.String() != "0123456789abcdef" {
			t.Errorf("capped buffer = %q (len=%d)", lb.buf.String(), lb.buf.Len())
		}
	})

	if runtime.GOOS == "windows" {
		return
	}

	img := image.NewNRGBA(image.Rect(0, 0, 80, 40))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 255, 255, 255, 255
	}
	img.SetNRGBA(10, 10, color.NRGBA{0, 0, 0, 255})
	blk := ConvertedBlock{X: 0, Y: 0, W: 80, H: 40}

	t.Run("ZBarPassesDoubleDashAndCapsStdout", func(t *testing.T) {
		binDir := t.TempDir()
		argLog := filepath.Join(binDir, "args.txt")
		script := filepath.Join(binDir, "zbarimg")
		// Record arguments and return valid zbar XML.
		body := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
cat <<'EOF'
<barcodes><source><index><symbol type="CODE-128" quality="1"><polygon points="0,0 40,0 40,20 0,20"/><data>ZBAR-OK</data></symbol></index></source></barcodes>
EOF
`, argLog)
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		got := detectBarcodesZBar(context.Background(), img, 80, 40, 1.0, 1.0)
		if len(got) != 1 || got[0].Value != "ZBAR-OK" {
			t.Fatalf("detectBarcodesZBar = %+v, want ZBAR-OK", got)
		}
		rawArgs, err := os.ReadFile(argLog)
		if err != nil {
			t.Fatal(err)
		}
		argLines := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
		if len(argLines) < 4 || argLines[2] != "--" || !filepath.IsAbs(argLines[3]) {
			t.Errorf("zbarimg args = %q, want [--quiet --xml -- <abs-path>]", argLines)
		}

		// Now verify > 4 MiB stdout is capped and rejected cleanly.
		bigBody := "#!/bin/sh\ndd if=/dev/zero bs=1024 count=5120 2>/dev/null | tr '\\0' 'A'\n"
		if err := os.WriteFile(script, []byte(bigBody), 0o755); err != nil {
			t.Fatal(err)
		}
		if gotBig := detectBarcodesZBar(context.Background(), img, 80, 40, 1.0, 1.0); len(gotBig) != 0 {
			t.Errorf("detectBarcodesZBar should reject >4MiB stdout, got %+v", gotBig)
		}
	})

	t.Run("RunLocalMathOCRCapsStdoutAndRespectsTimeout", func(t *testing.T) {
		binDir := t.TempDir()
		okScript := filepath.Join(binDir, "math-ok.sh")
		if err := os.WriteFile(okScript, []byte("#!/bin/sh\necho 'E = mc^2'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if res, ok := runLocalMathOCR(context.Background(), img, blk, 80, 40, okScript+" {image}"); !ok || res != "E = mc^2" {
			t.Errorf("runLocalMathOCR ok = (%q, %v), want (\"E = mc^2\", true)", res, ok)
		}

		bigScript := filepath.Join(binDir, "math-big.sh")
		if err := os.WriteFile(bigScript, []byte("#!/bin/sh\ndd if=/dev/zero bs=1024 count=5120 2>/dev/null | tr '\\0' 'X'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if res, ok := runLocalMathOCR(context.Background(), img, blk, 80, 40, bigScript+" {image}"); ok {
			t.Errorf("runLocalMathOCR should reject >4MiB stdout, got len=%d", len(res))
		}

		slowScript := filepath.Join(binDir, "math-slow.sh")
		if err := os.WriteFile(slowScript, []byte("#!/bin/sh\nsleep 5\necho late\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, ok := runLocalMathOCR(ctx, img, blk, 80, 40, slowScript+" {image}"); ok {
			t.Error("expected timed-out math OCR command to fail")
		}
		if time.Since(start) > 3*time.Second {
			t.Errorf("timed-out math OCR took too long: %v", time.Since(start))
		}
	})
}

// --- 5. scan_vertical_cjk.go: multi-rune vertical token splitting ---

func TestAuditVerticalCJKMultiRuneTokenSplitsVertically(t *testing.T) {
	words := []analyzedWord{
		makeAnalyzedCJKWord("日本語縦書", 420, 40, 24, 130),
		makeAnalyzedCJKWord("自動認識", 350, 40, 24, 104),
	}
	cols := buildVerticalCJKColumns(words, 1.0, 1.0)
	if len(cols) != 2 {
		t.Fatalf("got %d columns, want 2", len(cols))
	}

	// Column 0 (rightmost, x=420): "日本語縦書" must be split into 5 vertical per-rune lines!
	wantRunes0 := []string{"日", "本", "語", "縦", "書"}
	if len(cols[0].lines) != len(wantRunes0) {
		t.Fatalf("col 0 has %d lines, want %d per-rune lines", len(cols[0].lines), len(wantRunes0))
	}
	for i, wantCh := range wantRunes0 {
		ln := cols[0].lines[i]
		if len(ln.spans) != 1 || ln.spans[0].text != wantCh {
			t.Errorf("col 0 line %d span text = %+v, want %q", i, ln.spans, wantCh)
		}
		if ln.x0Pt != 420 || ln.x1Pt != 444 {
			t.Errorf("col 0 line %d X range = [%.1f, %.1f], want [420, 444]", i, ln.x0Pt, ln.x1Pt)
		}
		wantY0 := 40.0 + float64(i)*26.0
		wantY1 := 40.0 + float64(i+1)*26.0
		if math.Abs(ln.y0Pt-wantY0) > 0.1 || math.Abs(ln.y1Pt-wantY1) > 0.1 {
			t.Errorf("col 0 line %d Y range = [%.1f, %.1f], want [%.1f, %.1f]", i, ln.y0Pt, ln.y1Pt, wantY0, wantY1)
		}
		if i > 0 && ln.baselinePt <= cols[0].lines[i-1].baselinePt {
			t.Errorf("col 0 baselines not strictly increasing: %.2f <= %.2f", ln.baselinePt, cols[0].lines[i-1].baselinePt)
		}
	}

	// Column 1 (left, x=350): "自動認識" -> 4 vertical per-rune lines.
	if len(cols[1].lines) != 4 {
		t.Fatalf("col 1 has %d lines, want 4", len(cols[1].lines))
	}

	// Programmatic block text must still reconstruct the exact column strings.
	blocks, _, _ := pageLayoutPlan{paragraphs: cols}.toProgrammatic()
	if len(blocks) != 2 || blocks[0].Text != "日本語縦書" || blocks[1].Text != "自動認識" {
		t.Errorf("programmatic blocks = %+v, want [日本語縦書 自動認識]", blocks)
	}

	// Non-tall horizontal multi-rune token (tate-chu-yoko like "24", hPt <= wPt*1.3) must NOT split.
	tcy := []analyzedWord{
		makeAnalyzedCJKWord("第", 420, 40, 24, 24),
		makeAnalyzedCJKWord("24", 420, 70, 24, 20),
		makeAnalyzedCJKWord("章", 420, 96, 24, 24),
	}
	tcyCols := buildVerticalCJKColumns(tcy, 1.0, 1.0)
	if len(tcyCols) != 1 || len(tcyCols[0].lines) != 3 {
		t.Fatalf("tate-chu-yoko column lines = %d, want 3 (24 stays intact)", len(tcyCols[0].lines))
	}
	if tcyCols[0].lines[1].spans[0].text != "24" {
		t.Errorf("tate-chu-yoko middle token = %q, want \"24\"", tcyCols[0].lines[1].spans[0].text)
	}
}
