package gopdf

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"testing"
)

// A row of a table is cells at places of their own, and often each in a
// box of its own (clip.go, flow_tabs.go, flow_clip.go). These are the
// rows a spreadsheet prints: a label, and two amounts a column's width
// further right.

// rowCell draws one cell's text at x on the row's baseline; with a
// width, inside a box of that width the page cuts it to.
func rowCell(x, boxWidth float64, text string) string {
	bt := fmt.Sprintf("BT /F1 10 Tf 1 0 0 1 %s 700 Tm (%s) Tj ET", fl(x), text)
	if boxWidth <= 0 {
		return bt + " "
	}
	return fmt.Sprintf("q %s 690 %s 14 re W n %s Q ", fl(x-5), fl(boxWidth), bt)
}

// budgetRow is the row, each cell in a box of its own where boxed.
func budgetRow(boxed bool) string {
	w := func(width float64) float64 {
		if boxed {
			return width
		}
		return 0
	}
	return rowCell(60, w(200), "Reisekosten und Spesen") + rowCell(400, w(60), "150.00") +
		rowCell(480, w(60), "339.20") + "\n"
}

// fitOnPage replaces old on a page of the given content, the token
// fitted to its value's width and alt the shorter stand-in, and gives
// the page that comes of it or the engine's refusal.
func fitOnPage(t *testing.T, content, old, alt string) ([]byte, error) {
	t.Helper()
	u := Update(NewReaderOrFail(t, rawPageDoc(t, content)))
	page, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := page.replaceTextFlowFit(old, fitTo, true, 0, alt); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), nil
}

// startOf is where the fragment that reads text begins across the page.
func startOf(t *testing.T, data []byte, text string) float64 {
	t.Helper()
	for _, f := range fragsOf(t, data) {
		if strings.TrimSpace(f.Text) == text {
			// The fragment may begin with the space before the word.
			lead := len(f.Text) - len(strings.TrimLeft(f.Text, " "))
			return f.X + Helvetica.TextWidth(f.Text[:lead], f.FontSize)
		}
	}
	t.Fatalf("no fragment reads %q: %+v", text, fragsOf(t, data))
	return 0
}

// inkBetween reports whether the rendered page shows anything between
// x0 and x1 in the band the row's letters stand in, in points from the
// page's top-left: what a reader sees, the page's clips applied.
func inkBetween(t *testing.T, data []byte, x0, x1 float64) bool {
	t.Helper()
	const dpi = 150.0
	img, err := NewReaderOrFail(t, data).RenderPage(0, RenderOpts{
		DPI: dpi, IncludeText: true, IncludeVector: true, SubstituteFont: SystemFonts(),
	})
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	px := func(pt float64) int { return int(pt * dpi / 72) }
	// The row's baseline stands 141.9 points down the page.
	for x := px(x0); x < px(x1) && x < b.Dx(); x++ {
		for y := px(133); y < px(144) && y < b.Dy(); y++ {
			if r, _, _, a := img.At(b.Min.X+x, b.Min.Y+y).RGBA(); a > 0x4000 && r < 0x8000 {
				return true
			}
		}
	}
	return false
}

// The cells of a row keep their places when a value in one of them
// becomes a token: written again as a sentence, with a space where each
// column's gap was, the amounts stood beside the label.
func TestFlowARowKeepsItsColumns(t *testing.T) {
	for _, boxed := range []bool{false, true} {
		for _, old := range []string{"Spesen", "150.00"} {
			out, err := fitOnPage(t, budgetRow(boxed), old, "")
			if err != nil {
				t.Fatalf("boxed %v, %q: %v", boxed, old, err)
			}
			if old != "150.00" {
				if x := startOf(t, out, "150.00"); math.Abs(x-400) > 0.1 {
					t.Errorf("boxed %v, %q replaced: the first amount begins at %.1f, not at 400", boxed, old, x)
				}
			} else if x := startOf(t, out, fitTo); math.Abs(x-400) > 0.1 {
				t.Errorf("boxed %v: the token for the first amount begins at %.1f, not at 400", boxed, x)
			}
			if x := startOf(t, out, "339.20"); math.Abs(x-480) > 0.1 {
				t.Errorf("boxed %v, %q replaced: the second amount begins at %.1f, not at 480", boxed, old, x)
			}
			if got := collapse(joinFrags(fragsOf(t, out))); strings.Contains(got, old) {
				t.Errorf("boxed %v: %q is still on the page: %q", boxed, old, got)
			}
		}
	}
}

// What a page draws in a box of its own is written again in that box.
// The row was read as one line and written into its first cell's place:
// the amounts were in the file, and cut away on the page.
func TestFlowACellIsWrittenInItsOwnBox(t *testing.T) {
	src := rawPageDoc(t, budgetRow(true))
	if !inkBetween(t, src, 400, 431) || !inkBetween(t, src, 480, 511) {
		t.Fatal("the fixture does not show its amounts")
	}
	out, err := fitOnPage(t, budgetRow(true), "Spesen", "")
	if err != nil {
		t.Fatal(err)
	}
	if !inkBetween(t, out, 400, 431) || !inkBetween(t, out, 480, 511) {
		t.Error("an amount is no longer shown where its cell stands")
	}
	// The cells nothing was replaced in are drawn by the operators the
	// document drew them with.
	content := string(pageContent(t, out))
	for _, cell := range []string{"1 0 0 1 400 700 Tm (150.00) Tj", "1 0 0 1 480 700 Tm (339.20) Tj"} {
		if !strings.Contains(content, cell) {
			t.Errorf("the cell %q was written again: %s", cell, content)
		}
	}
}

// A cell's background is painted before its text and after the cell
// before it. Text written again in the place of an earlier cell lies
// under every background painted since: the cells of a shaded table
// were in the file, and under their own colour on the page.
func TestFlowACellPaintedAfterTheOneBeforeItKeepsItsText(t *testing.T) {
	shaded := func(x, w float64, colour, text string) string {
		return fmt.Sprintf("%s rg %s 690 %s 14 re f 0 g BT /F1 10 Tf 1 0 0 1 %s 700 Tm (%s) Tj ET ",
			colour, fl(x-5), fl(w), fl(x), text)
	}
	row := shaded(60, 200, "0.8 1 0.2", "Reisekosten und Spesen") + shaded(400, 60, "1 1 0", "150.00") +
		shaded(480, 60, "1 1 0", "339.20") + "\n"
	if src := rawPageDoc(t, row); !inkBetween(t, src, 400, 431) || !inkBetween(t, src, 480, 511) {
		t.Fatal("the fixture does not show its amounts")
	}
	out, err := fitOnPage(t, row, "Spesen", "")
	if err != nil {
		t.Fatal(err)
	}
	if !inkBetween(t, out, 400, 431) || !inkBetween(t, out, 480, 511) {
		t.Error("an amount lies under its cell's background")
	}
	content := string(pageContent(t, out))
	for _, cell := range []string{"1 0 0 1 400 700 Tm (150.00) Tj", "1 0 0 1 480 700 Tm (339.20) Tj"} {
		if !strings.Contains(content, cell) {
			t.Errorf("the cell %q was written again: %s", cell, content)
		}
	}
	// A rule under a word covers no letter: the line stays one line,
	// and one paragraph with the line under it.
	line := "BT /F1 10 Tf 1 0 0 1 60 700 Tm (The contract with ) Tj ET 142 698 28 0.5 re f " +
		"BT /F1 10 Tf 1 0 0 1 142 700 Tm (Marco) Tj ET BT /F1 10 Tf 1 0 0 1 170 700 Tm ( was signed in) Tj ET " +
		"BT /F1 10 Tf 1 0 0 1 60 688 Tm (the presence of both parties.) Tj ET\n"
	_, _, flows := editFlows(t, rawPageDoc(t, line))
	if len(flows) != 1 || flows[0].LineCount() != 2 {
		t.Errorf("a rule under a word: %d paragraph(s), want one of two lines", len(flows))
	}
}

// A token that reaches past the side of its cell's box has no room
// there: it would be cut where the box ends. The engine says so, as it
// says of a page with no room, and takes the caller's shorter stand-in
// where one is given.
func TestFlowATokenWithNoRoomInItsCellIsRefused(t *testing.T) {
	// "0.00" ends at 419.5; the box at 422. The token at the floor is
	// 27 points wide.
	cell := "q 395 690 27 14 re W n BT /F1 10 Tf 1 0 0 1 400 700 Tm (0.00) Tj ET Q\n"
	if _, err := fitOnPage(t, cell, "0.00", ""); err == nil || !strings.Contains(err.Error(), "no longer fits") {
		t.Fatalf("the token was written out of its box: %v", err)
	}
	out, err := fitOnPage(t, cell, "0.00", "***")
	if err != nil {
		t.Fatalf("the shorter stand-in was not taken: %v", err)
	}
	f := fragOf(t, out, "***")
	if math.Abs(f.X-400) > 0.1 || f.X+f.W > 423 {
		t.Errorf("the stand-in stands from %.1f to %.1f, the box ends at 422", f.X, f.X+f.W)
	}
	// With room in the box, the token is written.
	wide := "q 395 690 60 14 re W n BT /F1 10 Tf 1 0 0 1 400 700 Tm (0.00) Tj ET Q\n"
	if _, err := fitOnPage(t, wide, "0.00", ""); err != nil {
		t.Errorf("a token with room in its box was refused: %v", err)
	}
}

// A stand-in that is matched and not read — set below the size a
// reader reads, as a pseudonym's is — is drawn into its value's place
// in a cell that has no room for it otherwise: the cell's line stays
// one line, as narrow as it must be, inside its box. The token a reader
// is meant to read is refused there, for the shorter one or a bar.
func TestFlowAMatchedStandInStaysInItsCell(t *testing.T) {
	// An amount set against the right-hand side of its box.
	cell := "q 290 690 71 14 re W n BT /F1 10 Tf 1 0 0 1 294 700 Tm (- 380'806.91) Tj ET Q\n"
	const marker = "[[PII_ADDRESS_001]]"
	replace := func(floor float64) ([]byte, error) {
		u := Update(NewReaderOrFail(t, rawPageDoc(t, cell)))
		page, err := u.Page(0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := page.replaceTextFlowFit("806", marker, true, floor, ""); err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes(), nil
	}
	if _, err := replace(0); err == nil || !strings.Contains(err.Error(), "no longer fits") {
		t.Errorf("a token meant to be read was written into the cell: %v", err)
	}
	out, err := replace(0.18)
	if err != nil {
		t.Fatalf("the stand-in was refused: %v", err)
	}
	if got := collapse(extractAll(t, out)); got != "- 380'"+marker+".91" {
		t.Errorf("the cell reads %q", got)
	}
	end := 0.0
	for _, f := range fragsOf(t, out) {
		if math.Abs(f.Y-141.89) > 0.5 {
			t.Errorf("%q stands on another line, at %.1f", f.Text, f.Y)
		}
		end = math.Max(end, f.X+f.W)
	}
	if end > 361+1 {
		t.Errorf("the line ends at %.1f, the box at 361", end)
	}
}

// The same through the call a program makes: the refusal names the
// lack of room, which is what its caller answers with a plain bar.
func TestPseudonymizeSaysACellHasNoRoom(t *testing.T) {
	cell := "q 395 690 27 14 re W n BT /F1 10 Tf 1 0 0 1 400 700 Tm (0.00) Tj ET Q\n" +
		"BT /F1 10 Tf 1 0 0 1 60 600 Tm (Text under the table.) Tj ET\n"
	var buf bytes.Buffer
	_, err := Pseudonymize(NewReaderOrFail(t, rawPageDoc(t, cell)), &buf,
		[]Pseudonym{{From: "0.00", To: fitTo, FitWidth: true}})
	if err == nil || !strings.Contains(err.Error(), "no longer fits") {
		t.Fatalf("got %v, want a refusal for lack of room", err)
	}
}

// A paragraph in a box does not grow out of it: the line it would take
// under the box's lower edge would be in the file and not on the page.
func TestFlowAParagraphDoesNotGrowOutOfItsBox(t *testing.T) {
	lines := "BT /F1 10 Tf 1 0 0 1 60 700 Tm (The contract with Marco was signed in) Tj ET " +
		"BT /F1 10 Tf 1 0 0 1 60 688 Tm (the presence of both parties on Monday.) Tj ET"
	long := "a person whose name is not given here"
	grow := func(content string) error {
		u := Update(NewReaderOrFail(t, rawPageDoc(t, content)))
		page, err := u.Page(0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = page.replaceTextFlowFit("Marco", long, false, 0, "")
		return err
	}
	// The box ends three points under the second line.
	if err := grow("q 55 685 300 30 re W n " + lines + " Q\n"); err == nil || !strings.Contains(err.Error(), "no longer fits") {
		t.Errorf("the paragraph grew out of its box: %v", err)
	}
	// With a line's room under it, and in no box at all, it grows.
	if err := grow("q 55 670 300 45 re W n " + lines + " Q\n"); err != nil {
		t.Errorf("a paragraph with room in its box was refused: %v", err)
	}
	if err := grow(lines + "\n"); err != nil {
		t.Errorf("a paragraph in no box was refused: %v", err)
	}
}

// The lines a page draws in one box are one paragraph, and a box that
// is the whole sheet is no box: producers begin every piece of text by
// clipping to the page.
func TestFlowBoxesThatDivideNothing(t *testing.T) {
	line := func(y int, text string) string {
		return fmt.Sprintf("BT /F1 10 Tf 1 0 0 1 60 %d Tm (%s) Tj ET ", y, text)
	}
	one, two := line(700, "The contract with Marco was signed in"), line(688, "the presence of both parties on Monday.")
	for name, content := range map[string]string{
		"one box":             "q 55 670 300 45 re W n " + one + two + "Q\n",
		"the same box twice":  "q 55 670 300 45 re W n " + one + "Q q 55 670 300 45 re W n " + two + "Q\n",
		"the sheet, per line": "q 0 0 595.28 841.89 re W n " + one + "Q q 0 0 595.28 841.89 re W n " + two + "Q\n",
	} {
		_, _, flows := editFlows(t, rawPageDoc(t, content))
		if len(flows) != 1 || flows[0].LineCount() != 2 {
			t.Errorf("%s: %d paragraph(s), want one of two lines", name, len(flows))
		}
	}
	// Two boxes, one under the other, are two paragraphs.
	_, _, flows := editFlows(t, rawPageDoc(t,
		"q 55 695 300 14 re W n "+one+"Q q 55 683 300 14 re W n "+two+"Q\n"))
	if len(flows) != 2 {
		t.Errorf("two boxes: %d paragraph(s), want two", len(flows))
	}
}

// A label and the value set in line after it, the gap between them
// made of spaces or of a move inside one operation: the word after the
// gap stays where it stood when the word before it becomes a token.
func TestFlowAWordAfterAWideGapKeepsItsPlace(t *testing.T) {
	spaces := "Name:" + strings.Repeat(" ", 14)
	for name, tc := range map[string]struct {
		content string
		at      float64
	}{
		"spaces": {
			"BT /F1 10 Tf 1 0 0 1 60 700 Tm (" + spaces + "Bianchi) Tj ET\n",
			60 + Helvetica.TextWidth(spaces, 10),
		},
		"a move": {
			"BT /F1 10 Tf 1 0 0 1 60 700 Tm [(Name:) -6000 (Bianchi)] TJ ET\n",
			60 + Helvetica.TextWidth("Name:", 10) + 60,
		},
	} {
		src := rawPageDoc(t, tc.content)
		out, err := fitOnPage(t, tc.content, "Name:", "")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if x := startOf(t, out, "Bianchi"); math.Abs(x-tc.at) > 0.1 {
			t.Errorf("%s: the value begins at %.1f, the document set it at %.1f", name, x, tc.at)
		}
		if got, want := collapse(extractAll(t, out)), fitTo+" Bianchi"; got != want {
			t.Errorf("%s: the line reads %q, want %q (it read %q)", name, got, want, collapse(extractAll(t, src)))
		}
		// And the value itself, replaced, begins where it began.
		out, err = fitOnPage(t, tc.content, "Bianchi", "")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if x := startOf(t, out, fitTo); math.Abs(x-tc.at) > 0.1 {
			t.Errorf("%s: the token begins at %.1f, its value began at %.1f", name, x, tc.at)
		}
	}
}

// A line with a wide gap reads as it always has, its spaces counted: a
// value is given as the page's text has it, and one that runs over the
// gap is found with every space of it and with no other number of them.
func TestFlowALineWithAWideGapReadsAsItDid(t *testing.T) {
	gap := strings.Repeat(" ", 14)
	content := "BT /F1 10 Tf 1 0 0 1 60 700 Tm (Herr Rossi " + gap + "Via Roma 1) Tj ET\n"
	_, _, flows := editFlows(t, rawPageDoc(t, content))
	if len(flows) != 1 || flows[0].Text() != "Herr Rossi "+gap+"Via Roma 1" {
		t.Fatalf("the line reads %q", flows[0].Text())
	}
	out, err := fitOnPage(t, content, "Rossi "+gap+"Via Roma", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := collapse(extractAll(t, out)); got != "Herr "+fitTo+" 1" {
		t.Errorf("the value with its spaces was not replaced: %q", got)
	}
	// A spelling with one space is not what the page has.
	u := Update(NewReaderOrFail(t, rawPageDoc(t, content)))
	page, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := page.replaceTextFlowFit("Rossi Via Roma", fitTo, true, 0, ""); n != 0 || err != nil {
		t.Errorf("a spelling with one space: replaced in %d paragraph(s), %v", n, err)
	}
}

// Where a token would reach into the next column, the caller's shorter
// stand-in is taken, and every column keeps its place. With no stand-in
// to take, the token is written and the column after it follows at a
// space — nothing is written over anything, and the columns that have
// room keep theirs.
func TestFlowAColumnGivesWayOnlyWhereItMust(t *testing.T) {
	// "Yo" ends at 72.2 and the amount begins at 85; the token for "Yo"
	// is 27 points wide at the smallest size it is set in.
	row := rowCell(60, 0, "Yo") + rowCell(85, 0, "150.00") + rowCell(480, 0, "339.20") + "\n"
	out, err := fitOnPage(t, row, "Yo", "**")
	if err != nil {
		t.Fatal(err)
	}
	if f := fragOf(t, out, "**"); math.Abs(f.X-60) > 0.1 || f.X+f.W > 85 {
		t.Errorf("the stand-in stands from %.1f to %.1f", f.X, f.X+f.W)
	}
	for text, at := range map[string]float64{"150.00": 85, "339.20": 480} {
		if x := startOf(t, out, text); math.Abs(x-at) > 0.1 {
			t.Errorf("with the stand-in, %q begins at %.1f, not at %.0f", text, x, at)
		}
	}
	out, err = fitOnPage(t, row, "Yo", "")
	if err != nil {
		t.Fatal(err)
	}
	tok := fragOf(t, out, fitTo)
	if x := startOf(t, out, "150.00"); x < tok.X+tok.W+1 {
		t.Errorf("the amount begins at %.1f, inside the token that ends at %.1f", x, tok.X+tok.W)
	}
	if x := startOf(t, out, "339.20"); math.Abs(x-480) > 0.1 {
		t.Errorf("the second amount begins at %.1f, not at 480", x)
	}
}

// Text set up the side of a page, two lines of it beside one another,
// in a box: it is measured along its own baseline, and a token no
// longer than the lines it replaces has room.
func TestFlowTextSetAtAnAngleInABoxIsReplaced(t *testing.T) {
	content := "q 500 100 80 700 re W n " +
		"BT /F1 10 Tf 0 1 -1 0 520 200 Tm (Gemeinde Musterdorf ) Tj ET " +
		"BT /F1 10 Tf 0 1 -1 0 537 200 Tm (Musterdorf Tourismus) Tj ET Q\n"
	out, err := fitOnPage(t, content, "Gemeinde Musterdorf Musterdorf Tourismus", "")
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	if got := collapse(extractAll(t, out)); got != fitTo {
		t.Errorf("the page reads %q", got)
	}
}

// The scanner notes the box each run is drawn in: set by a path made a
// clip, given back by Q, the narrower of two one inside the other.
func TestRunsKnowTheBoxTheyAreDrawnIn(t *testing.T) {
	bt := func(x int, text string) string {
		return fmt.Sprintf("BT /F1 10 Tf 1 0 0 1 %d 700 Tm (%s) Tj ET ", x, text)
	}
	content := bt(60, "none") +
		"q 100 690 50 14 re W n " + bt(105, "rect") + "Q " +
		"q 200 690 m 250 690 l 250 704 l 200 704 l h W* n " + bt(205, "path") +
		"q 220 680 100 40 re W n " + bt(225, "inner") + "Q " + bt(206, "again") + "Q " +
		bt(300, "after") + "\n"
	u := Update(NewReaderOrFail(t, rawPageDoc(t, content)))
	page, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]*clipBox{
		"none": nil, "after": nil,
		"rect":  {100, 841.89 - 704, 150, 841.89 - 690},
		"path":  {200, 841.89 - 704, 250, 841.89 - 690},
		"again": {200, 841.89 - 704, 250, 841.89 - 690},
		"inner": {220, 841.89 - 704, 250, 841.89 - 690},
	}
	seen := 0
	for _, run := range page.Runs() {
		w, ok := want[run.Text]
		if !ok {
			continue
		}
		seen++
		if (w == nil) != (run.clip == nil) || (w != nil && !run.clip.same(w)) {
			t.Errorf("%q: drawn in %+v, want %+v", run.Text, run.clip, w)
		}
		if !run.upright {
			t.Errorf("%q: not read as upright", run.Text)
		}
	}
	if seen != len(want) {
		t.Errorf("read %d of %d runs", seen, len(want))
	}
}
