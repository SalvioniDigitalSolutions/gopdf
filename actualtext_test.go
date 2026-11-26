package gopdf

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// A page as a program writes it that sets its text in a font which shapes
// what it draws: a number is set in groups of three behind a thin space,
// "tt" is one glyph. Each group stands in a span with its replacement
// text, and the font's /ToUnicode map gives a group's text to its first
// glyph and nothing to some of the others: the thin space reads "4" (the
// first group the file drew), the digits 1, 4 and 9 have no entry, the
// joined "tt" reads "tt." (it first stood before a full stop). The font
// is a TrueType subset that names no encoding.
//
// Codes: letters, the comma and the full stop at their ASCII numbers,
// the thin space at 0x01, the joined "tt" at 0x02, and the digits 0–9 at
// 0x21–0x2A — where the Windows table, which is all a reader has for a
// code such a font's map leaves out, has "!" to "*": the "4" at 0x25
// read "%".

const (
	shapedThin = 0x01
	shapedTT   = 0x02
)

func shapedDigit(d byte) byte { return 0x21 + d - '0' }

// shapedPlain writes text drawn glyph for glyph: a digit by its own
// glyph (those the map leaves out are never written this way by the
// fixture's lines).
func shapedPlain(s string) string {
	var b strings.Builder
	b.WriteString("<")
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			c = shapedDigit(c)
		}
		fmt.Fprintf(&b, "%02X", c)
	}
	b.WriteString("> Tj\n")
	return b.String()
}

// shapedSpan writes glyphs in a span that says text.
func shapedSpan(text string, codes ...byte) string {
	var b strings.Builder
	b.WriteString("/Span<</ActualText<FEFF")
	for _, r := range text {
		fmt.Fprintf(&b, "%04X", r)
	}
	b.WriteString(">>> BDC <")
	for _, c := range codes {
		fmt.Fprintf(&b, "%02X", c)
	}
	b.WriteString("> Tj EMC\n")
	return b.String()
}

// shapedGroup writes three digits behind a thin space, in one span.
func shapedGroup(digits string) string {
	codes := []byte{shapedThin}
	for i := 0; i < len(digits); i++ {
		codes = append(codes, shapedDigit(digits[i]))
	}
	return shapedSpan(digits, codes...)
}

// shapedOne writes one digit in a span of its own.
func shapedOne(d byte) string { return shapedSpan(string(d), shapedDigit(d)) }

func shapedDoc(lines ...string) []byte {
	var content strings.Builder
	content.WriteString("BT /F1 12 Tf 14 TL 40 760 Td\n")
	for _, l := range lines {
		content.WriteString(l)
		content.WriteString("T*\n")
	}
	content.WriteString("ET\n")
	var cmap strings.Builder
	cmap.WriteString("/CIDInit /ProcSet findresource begin 12 dict begin begincmap\n" +
		"1 begincodespacerange <00> <FF> endcodespacerange\n")
	fmt.Fprintf(&cmap, "9 beginbfchar\n<%02X> <0034>\n<%02X> <00740074002E>\n", shapedThin, shapedTT)
	for _, d := range "0235678" {
		fmt.Fprintf(&cmap, "<%02X> <%04X>\n", shapedDigit(byte(d)), d)
	}
	cmap.WriteString("endbfchar\n2 beginbfrange\n<20> <20> <0020>\n<2B> <7E> <002B>\nendbfrange\nendcmap end end\n")
	widths := strings.Repeat("500 ", 0x7F)
	return rawPDFOf(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		4: "<< /Type /Font /Subtype /TrueType /BaseFont /AAAAAA+Shaped /FirstChar 0 /LastChar 126 /Widths [" + widths + "] /ToUnicode 6 0 R >>",
		5: kstream("", content.String()),
		6: kstream("", cmap.String()),
	}, "")
}

// The tax number 07654320154 as such a font sets it: "07 654 320 154".
func shapedTaxNumber() string {
	return shapedPlain("07") + shapedGroup("654") + shapedGroup("320") + shapedGroup("154")
}

func shapedLetter() []byte {
	return shapedDoc(
		shapedPlain("Alfa S.r.l., P.IVA ")+shapedTaxNumber()+shapedPlain(","),
		shapedPlain("sede in Via Torino ")+shapedOne('4')+shapedPlain("5, Milano."),
		shapedPlain("Per ricevuta, nel fa")+shapedSpan("tt.", shapedTT, '.'),
	)
}

// shownCodes returns the codes the page's content still shows, in order.
func shownCodes(t *testing.T, pdf []byte) []byte {
	t.Helper()
	var out []byte
	for _, tok := range tokenizeContent(pageContent(t, pdf)) {
		switch v := tok.val.(type) {
		case String:
			out = append(out, v...)
		case Array:
			for _, e := range v {
				if s, ok := e.(String); ok {
					out = append(out, s...)
				}
			}
		}
	}
	return out
}

func TestReplacementText_ThePageReadsAsItShows(t *testing.T) {
	r := NewReaderOrFail(t, shapedLetter())
	want := []string{
		"Alfa S.r.l., P.IVA 07654320154,",
		"sede in Via Torino 45, Milano.",
		"Per ricevuta, nel fatt.",
	}
	text, err := r.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range want {
		if !strings.Contains(text, line) {
			t.Errorf("the page text has no %q:\n%s", line, text)
		}
	}
	frags, err := r.PageTextFragments(0)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, f := range frags {
		if strings.ContainsRune(f.Text, '\uFFFD') {
			t.Errorf("a fragment shows a glyph as unread that its span speaks for: %q", f.Text)
		}
		if n := len([]rune(f.Text)); f.Advances != nil && len(f.Advances) != n+1 {
			t.Errorf("fragment %q: %d places for %d characters", f.Text, len(f.Advances), n)
		}
		b.WriteString(f.Text)
	}
	for _, v := range []string{"07654320154", "Torino 45", "fatt."} {
		if !strings.Contains(b.String(), v) {
			t.Errorf("the fragments do not spell %q: %q", v, b.String())
		}
	}
	// The glyphs alone spell something else, and the page says so.
	reading, err := r.PageReading(0)
	if err != nil {
		t.Fatal(err)
	}
	if reading.Unread != 0 || reading.Differing == 0 || !reading.ReadTwoWays() {
		t.Errorf("reading %+v: want no glyph unread (each stands in a span) and spans that differ", reading)
	}
}

func TestReplacementText_AValueGoesWithEveryGlyphOfIt(t *testing.T) {
	src := shapedLetter()
	const number = "07654320154"
	rd := Redact(NewReaderOrFail(t, src))
	rd.Text(number)
	out := redactTo(t, rd)
	got, _ := NewReaderOrFail(t, out).PageText(0)
	if strings.Contains(got, number) || strings.Contains(got, "154") || strings.Contains(got, "654") {
		t.Errorf("the number is still read: %q", got)
	}
	for _, kept := range []string{"Alfa S.r.l., P.IVA", "sede in Via Torino 45, Milano.", "fatt."} {
		if !strings.Contains(got, kept) {
			t.Errorf("more than the number went, %q is missing: %q", kept, got)
		}
	}
	// No glyph of the number is drawn any more: of the digits and thin
	// spaces the page drew, what is left is the "45" of the address.
	var digits []byte
	for _, c := range shownCodes(t, out) {
		if c == shapedThin || (c >= shapedDigit('0') && c <= shapedDigit('9')) {
			digits = append(digits, c)
		}
	}
	if want := []byte{shapedDigit('4'), shapedDigit('5')}; !bytes.Equal(digits, want) {
		t.Errorf("digit glyphs left on the page: % X, want % X (the street number)", digits, want)
	}
	// And no replacement text of a group of it stays in the copy; the
	// spans nothing was taken from keep theirs.
	content := string(pageContent(t, out))
	for _, group := range []string{"003600350034", "003300320030", "003100350034"} {
		if strings.Contains(strings.ToUpper(content), group) {
			t.Errorf("the copy still holds the replacement text of a group taken out (%s):\n%s", group, content)
		}
	}
	if n := strings.Count(content, "ActualText"); n != 2 {
		t.Errorf("%d spans with replacement text in the copy, want the 2 nothing was taken from:\n%s", n, content)
	}
}

// A value that ends inside a span takes the span: which glyph draws
// which of its characters is not known.
func TestReplacementText_ASpanGoesWhole(t *testing.T) {
	src := shapedLetter()
	rd := Redact(NewReaderOrFail(t, src))
	rd.MatchSubstrings(true)
	rd.Text("nel fat")
	out := redactTo(t, rd)
	for _, c := range shownCodes(t, out) {
		if c == shapedTT {
			t.Errorf("the joined glyph of a span a value reaches into is still drawn")
		}
	}
	if content := string(pageContent(t, out)); strings.Contains(strings.ToUpper(content), "00740074002E") {
		t.Errorf("the span's replacement text stays in the copy:\n%s", content)
	}
}

// Replacement text is whatever the file's writer put there. A name drawn
// under a span that says something else is on the page: it is found
// there and taken out, and a replacement in place, which writes the page
// again from its text, is refused.
func TestReplacementText_TheGlyphsAreReadToo(t *testing.T) {
	const name = "Ottavia Brambilla"
	doc := New()
	doc.SetInfo(Info{})
	pg := doc.AddPage()
	pg.SetFont(Helvetica, 11)
	pg.Text(56, 60, "Firmato da")
	pg.op("/Span << /ActualText (il sottoscritto) >> BDC")
	pg.Text(56, 80, name)
	pg.op("EMC")
	pg.Text(56, 100, "in data odierna.")
	src := docBytes(t, doc)

	r := NewReaderOrFail(t, src)
	if text, _ := r.PageText(0); !strings.Contains(text, "il sottoscritto") || strings.Contains(text, name) {
		t.Fatalf("fixture: the page text is the replacement text, got %q", text)
	}
	reading, _ := r.PageReading(0)
	if reading.Differing != 1 || len(reading.Spans) != 1 {
		t.Fatalf("fixture: reading %+v, want one span whose readings differ", reading)
	}
	// Both readings, and where the span is drawn: the line at 80 points
	// from the top, from the left margin on.
	if sp := reading.Spans[0]; sp.Text != "il sottoscritto" || sp.Glyphs != name ||
		sp.Box[0] < 55 || sp.Box[0] > 57 || sp.Box[2] <= sp.Box[0]+50 || sp.Box[1] > 80 || sp.Box[3] < 80 {
		t.Errorf("span reading %+v", sp)
	}
	rd := Redact(r)
	rd.Text(name)
	out := redactTo(t, rd)
	if codes := string(shownCodes(t, out)); strings.Contains(codes, "Ottavia") || strings.Contains(codes, "Brambilla") {
		t.Errorf("the name is still drawn: %q", codes)
	}
	if codes := string(shownCodes(t, out)); !strings.Contains(codes, "Firmato da") || !strings.Contains(codes, "in data odierna.") {
		t.Errorf("more than the span went: %q", codes)
	}
	var buf bytes.Buffer
	if _, err := Pseudonymize(r, &buf, []Pseudonym{{From: name, To: "[PERSON_1]", FitWidth: true}}); err == nil {
		if codes := string(shownCodes(t, buf.Bytes())); strings.Contains(codes, "Brambilla") {
			t.Fatalf("replaced in place with the name still drawn: %q", codes)
		}
	}
}

// Replacement text that says nothing a reader sees — empty, a space, a
// tab — over glyphs that draw: the glyphs are the text.
func TestReplacementText_ThatSaysNothingLeavesTheGlyphs(t *testing.T) {
	const name = "Ottavia Brambilla"
	for label, repl := range map[string]string{"empty": "()", "a space": "( )", "a tab": "<FEFF0009>", "a page-number marker": "<FEFF0018>"} {
		t.Run(label, func(t *testing.T) {
			doc := New()
			doc.SetInfo(Info{})
			pg := doc.AddPage()
			pg.SetFont(Helvetica, 11)
			pg.op("/Span << /ActualText %s >> BDC", repl)
			pg.Text(56, 80, name)
			pg.op("EMC")
			pg.Text(56, 100, "in data odierna.")
			src := docBytes(t, doc)
			r := NewReaderOrFail(t, src)
			if text, _ := r.PageText(0); !strings.Contains(text, name) {
				t.Fatalf("the name under the span is not read: %q", text)
			}
			if reading, _ := r.PageReading(0); reading.ReadTwoWays() {
				t.Errorf("reading %+v: a span that says nothing is no second reading", reading)
			}
			if got := barred(t, src, name); strings.Contains(got, "Brambilla") {
				t.Errorf("barred: the name is still read: %q", got)
			}
			if got := replaced(t, src, name); strings.Contains(got, "Brambilla") || !strings.Contains(got, "[X]") {
				t.Errorf("replaced: %q", got)
			}
		})
	}
}

// A name broken at a line end, the hyphen in a span whose replacement
// text is a soft hyphen: found whole, both halves taken out, the hyphen
// with them.
func TestReplacementText_ASoftHyphenAtALineEnd(t *testing.T) {
	const size = 11.0
	doc := New()
	doc.SetInfo(Info{})
	pg := doc.AddPage()
	pg.SetFont(Helvetica, size)
	first := "Il contratto fu firmato dalla signora Bram"
	pg.Text(56, 80, first)
	pg.op("/Span << /ActualText <FEFF00AD> >> BDC")
	pg.Text(56+Helvetica.TextWidth(first, size), 80, "-")
	pg.op("EMC")
	pg.Text(56, 80+size*1.2, "billa in data odierna.")
	src := docBytes(t, doc)
	if text, _ := NewReaderOrFail(t, src).PageText(0); !strings.Contains(text, "Bram-") {
		t.Fatalf("fixture: the hyphen reads as its glyph, got %q", text)
	}
	for label, got := range map[string]string{"barred": barred(t, src, "Brambilla"), "replaced": replaced(t, src, "Brambilla")} {
		if strings.Contains(got, "Bram") || strings.Contains(got, "billa") {
			t.Errorf("%s: a half of the name is still read: %q", label, got)
		}
		// The line may have been laid out again.
		if flat := strings.Join(strings.Fields(got), " "); !strings.Contains(flat, "signora") || !strings.Contains(flat, "in data odierna.") {
			t.Errorf("%s: more than the name went: %q", label, got)
		}
	}
	rd := Redact(NewReaderOrFail(t, src))
	rd.Text("Brambilla")
	out := redactTo(t, rd)
	if content := string(pageContent(t, out)); strings.Contains(content, "ActualText") {
		t.Errorf("the span of the hyphen taken out kept its replacement text:\n%s", content)
	}
}

// A glyph a font's map leaves out, in a TrueType font that names no
// encoding and outside any span, reads as nothing — not as the
// character the Windows table has at its number — and the page says a
// glyph is unread.
func TestUnreadGlyph_IsNotReadAsItsCodeNumber(t *testing.T) {
	// "Via Torino 4 bis" with the 4 drawn bare, by the code the map
	// leaves out.
	src := shapedDoc(shapedPlain("Via Torino ") + fmt.Sprintf("<%02X> Tj\n", shapedDigit('4')) + shapedPlain(" bis"))
	r := NewReaderOrFail(t, src)
	reading, err := r.PageReading(0)
	if err != nil {
		t.Fatal(err)
	}
	// Drawn bare, between two spaces: unread, and in no word.
	if reading.Unread != 1 || reading.UnreadInWords != 0 || reading.ReadTwoWays() {
		t.Errorf("reading %+v, want one glyph unread, standing alone", reading)
	}
	// It is drawn after "Via Torino ", eleven glyphs half an em wide at
	// twelve points, on the first line.
	if len(reading.UnreadAt) != 1 {
		t.Fatalf("%d places of unread glyphs, want 1", len(reading.UnreadAt))
	}
	if at := reading.UnreadAt[0]; at[0] < 40+11*6-0.5 || at[0] > 40+11*6+0.5 || at[2] <= at[0] || at[1] > 842-760 || at[3] < 842-760 {
		t.Errorf("the unread glyph is placed at %v", at)
	}
	text, _ := r.PageText(0)
	if strings.Contains(text, "%") {
		t.Errorf("the unread glyph reads as the character at its code number: %q", text)
	}
	if !strings.Contains(text, "Via Torino") || !strings.Contains(text, "bis") {
		t.Errorf("the text beside the unread glyph is not read: %q", text)
	}
	// The same glyph inside a number: "Via Torino 245", the 4 by the
	// code the map leaves out. The number lacks a character, and the
	// page cannot be taken at its text.
	src = shapedDoc(fmt.Sprintf("<%s%02X%02X%02X> Tj\n", "56696120546F72696E6F20", shapedDigit('2'), shapedDigit('4'), shapedDigit('5')))
	r = NewReaderOrFail(t, src)
	if reading, _ := r.PageReading(0); reading.Unread != 1 || reading.UnreadInWords != 1 || !reading.ReadTwoWays() {
		t.Errorf("reading %+v, want one glyph unread inside a number", reading)
	}
	if text, _ := r.PageText(0); !strings.Contains(text, "Via Torino 25") {
		t.Errorf("page text %q: the number reads without the unread glyph, as it did", text)
	}
	// A mapped digit drawn bare reads as its map says and is no unread
	// glyph.
	src = shapedDoc(shapedPlain("Via Torino 5 bis"))
	r = NewReaderOrFail(t, src)
	if reading, _ := r.PageReading(0); reading.ReadTwoWays() {
		t.Errorf("reading %+v of a page whose glyphs all read", reading)
	}
	if text, _ := r.PageText(0); !strings.Contains(text, "Via Torino 5 bis") {
		t.Errorf("page text %q", text)
	}
}

// Small capitals: capitals under replacement text in small letters. The
// page shows capitals and reads as capitals, and is no page read two
// ways.
func TestReplacementText_TheSameLettersInTheOtherCase(t *testing.T) {
	doc := New()
	doc.SetInfo(Info{})
	pg := doc.AddPage()
	pg.SetFont(Helvetica, 11)
	pg.Text(56, 80, "L")
	pg.op("/Span << /ActualText (ake) >> BDC")
	pg.Text(56+Helvetica.TextWidth("L", 11), 80, "AKE")
	pg.op("EMC")
	src := docBytes(t, doc)
	r := NewReaderOrFail(t, src)
	if text, _ := r.PageText(0); !strings.Contains(text, "LAKE") {
		t.Errorf("page text %q, want the capitals the page shows", text)
	}
	if reading, _ := r.PageReading(0); reading.ReadTwoWays() {
		t.Errorf("reading %+v: the same letters are one reading", reading)
	}
	if got := barred(t, src, "LAKE"); strings.Contains(got, "AKE") {
		t.Errorf("barred: %q", got)
	}
}

// A mark written another way: a writer draws a dash in a telephone
// number and puts "-" over it as replacement text, and puts "." or
// " . . " over the space of a leader. Letters and digits are the same in
// both — none, or as many characters of them: the page reads as it is
// drawn, as it always did, and is no page read two ways. (Read as the replacement text, the number was
// spelled otherwise here than on a page that draws the same dash without
// a span, and a replacement in place was refused.)
func TestReplacementText_AMarkWrittenAnotherWayReadsAsItIsDrawn(t *testing.T) {
	const number = "621–0390" // with the en dash the page draws
	doc := New()
	doc.SetInfo(Info{})
	pg := doc.AddPage()
	pg.SetFont(Helvetica, 11)
	x := 56.0
	pg.Text(x, 80, "tel. 621")
	x += Helvetica.TextWidth("tel. 621", 11)
	pg.op("/Span << /ActualText (-) >> BDC")
	pg.Text(x, 80, "–")
	pg.op("EMC")
	x += Helvetica.TextWidth("–", 11)
	pg.Text(x, 80, "0390")
	pg.Text(56, 100, "Indice")
	pg.op("/Span << /ActualText (.) >> BDC")
	pg.Text(56+Helvetica.TextWidth("Indice", 11), 100, " ")
	pg.op("EMC")
	pg.Text(56+Helvetica.TextWidth("Indice ", 11), 100, "12")
	// A place a line may break, noted as a soft hyphen after the digit
	// the span is put over.
	pg.Text(56, 140, "dal 1")
	pg.op("/Span << /ActualText <FEFF003500AD> >> BDC")
	pg.Text(56+Helvetica.TextWidth("dal 1", 11), 140, "5")
	pg.op("EMC")
	pg.Text(56+Helvetica.TextWidth("dal 15", 11), 140, "–17 agosto")
	// And a leader that says more marks than it draws.
	pg.Text(56, 120, "Sommario")
	pg.op("/Span << /ActualText ( . . ) >> BDC")
	pg.Text(56+Helvetica.TextWidth("Sommario", 11), 120, " ")
	pg.op("EMC")
	pg.Text(56+Helvetica.TextWidth("Sommario ", 11), 120, "14")
	src := docBytes(t, doc)
	r := NewReaderOrFail(t, src)
	text, _ := r.PageText(0)
	if !strings.Contains(text, number) {
		t.Errorf("page text %q, want the number with the dash the page draws", text)
	}
	if strings.Contains(text, "Indice.") || strings.Contains(text, " . ") {
		t.Errorf("page text %q: a leader reads as its replacement text", text)
	}
	if !strings.Contains(text, "Indice 12") || !strings.Contains(text, "Sommario 14") {
		t.Errorf("page text %q, want the leaders read as the spaces they are drawn as", text)
	}
	if !strings.Contains(text, "dal 15–17 agosto") {
		t.Errorf("page text %q, want the days read as they are drawn, without the soft hyphen", text)
	}
	if got := strings.Join(drawnStrings(t, src), ""); !strings.Contains(got, number) {
		t.Errorf("drawn strings %q, want the number with the dash the page draws", got)
	}
	if reading, _ := r.PageReading(0); reading.ReadTwoWays() || reading.Differing != 0 {
		t.Errorf("reading %+v: a mark written another way is one reading", reading)
	}
	if got := barred(t, src, number); strings.Contains(got, "0390") || strings.Contains(got, "621") {
		t.Errorf("barred: the number is still read: %q", got)
	}
	if got := replaced(t, src, number); strings.Contains(got, "0390") || !strings.Contains(got, "[X]") {
		t.Errorf("replaced: %q", got)
	}
}

// The signs of a formula: a font of symbols draws two and three in a row
// with no character for any of them, or one after a single letter. They
// are unread and stand in no word. A glyph that reads as nothing with a
// letter or a digit read on both sides of it, or with two in a row on
// one side, is a character a word lacks.
func TestUnreadGlyph_TheSignsOfAFormulaAreInNoWord(t *testing.T) {
	one, four, nine := shapedDigit('1'), shapedDigit('4'), shapedDigit('9')
	for _, c := range []struct {
		name, line      string
		unread, inWords int
	}{
		{"three signs in a row", shapedPlain("Sia ") + fmt.Sprintf("<%02X%02X%02X> Tj\n", one, four, nine) + shapedPlain(" dato"), 3, 0},
		{"a sign after one letter", shapedPlain("dove ") + fmt.Sprintf("<6A%02X> Tj\n", one) + shapedPlain(" vale"), 1, 0},
		{"a sign before one letter", shapedPlain("dove ") + fmt.Sprintf("<%02X6A> Tj\n", one) + shapedPlain(" vale"), 1, 0},
		{"a glyph after two letters", fmt.Sprintf("<6162%02X> Tj\n", four), 1, 1},
		{"a glyph before two digits", fmt.Sprintf("<%02X%02X%02X> Tj\n", nine, shapedDigit('2'), shapedDigit('5')), 1, 1},
		{"a glyph between two letters", fmt.Sprintf("<61%02X62> Tj\n", four), 1, 1},
		{"two glyphs between two digits", fmt.Sprintf("<%02X%02X%02X%02X> Tj\n", shapedDigit('7'), one, four, shapedDigit('3')), 2, 2},
	} {
		reading, err := NewReaderOrFail(t, shapedDoc(c.line)).PageReading(0)
		if err != nil {
			t.Fatal(err)
		}
		if reading.Unread != c.unread || reading.UnreadInWords != c.inWords || reading.ReadTwoWays() != (c.inWords > 0) {
			t.Errorf("%s: reading %+v, want %d unread, %d of them in a word", c.name, reading, c.unread, c.inWords)
		}
	}
}
