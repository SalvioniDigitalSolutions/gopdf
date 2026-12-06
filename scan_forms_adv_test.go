package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"os"
	"strings"
	"testing"
)

func drawBorderedBoxPx(img *image.NRGBA, x0, y0, x1, y1, thick int, c color.NRGBA) {
	drawFilledRect(img, x0, y0, x1+1, y0+thick, c)
	drawFilledRect(img, x0, y1-thick+1, x1+1, y1+1, c)
	drawFilledRect(img, x0, y0, x0+thick, y1+1, c)
	drawFilledRect(img, x1-thick+1, y0, x1+1, y1+1, c)
}

func drawDownwardTrianglePx(img *image.NRGBA, cx, topY, halfW, height int, c color.NRGBA) {
	for dy := 0; dy < height; dy++ {
		span := halfW * (height - 1 - dy) / max(1, height-1)
		for x := cx - span; x <= cx+span; x++ {
			img.SetNRGBA(x, topY+dy, c)
		}
	}
}

func drawDownwardChevronPx(img *image.NRGBA, cx, topY, halfW, height, stroke int, c color.NRGBA) {
	for dy := 0; dy < height; dy++ {
		off := halfW * (height - 1 - dy) / max(1, height-1)
		drawFilledRect(img, cx-off, topY+dy, cx-off+stroke, topY+dy+1, c)
		drawFilledRect(img, cx+off-stroke+1, topY+dy, cx+off+1, topY+dy+1, c)
	}
}

func makeSynthConvLine(text string, x0, y0, x1, y1 float64) convLine {
	return convLine{
		spans:      []convSpan{{text: text, x0Pt: x0, x1Pt: x1}},
		x0Pt:       x0,
		x1Pt:       x1,
		y0Pt:       y0,
		y1Pt:       y1,
		baselinePt: y1 - 2,
		fontSizePt: max(8, y1-y0),
	}
}

func TestAdvancedFormDetectTextareaAndChoice(t *testing.T) {
	// 150 DPI US Letter canvas: 1275 x 1650 px -> 612 x 792 pt (scale = 0.48 pt/px).
	const (
		imgW  = 1275
		imgH  = 1650
		pageW = 612.0
		pageH = 792.0
	)
	scaleX := pageW / float64(imgW)
	scaleY := pageH / float64(imgH)
	toPxX := func(pt float64) int { return int(pt / scaleX) }
	toPxY := func(pt float64) int { return int(pt / scaleY) }

	white := color.NRGBA{255, 255, 255, 255}
	dark := color.NRGBA{30, 30, 30, 255}
	img := makeBlankPaperCanvas(imgW, imgH, white)

	// 1. Tall empty multiline textarea: x=60..420 (w=360pt), y=120..210 (h=90pt), >98% white paper.
	drawBorderedBoxPx(img, toPxX(60), toPxY(120), toPxX(420), toPxY(210), 3, dark)

	// 2. Tall filled dark graphic box (must NOT be misclassified as empty textarea: interior < 92% paper).
	drawBorderedBoxPx(img, toPxX(60), toPxY(250), toPxX(280), toPxY(330), 3, dark)
	drawFilledRect(img, toPxX(80), toPxY(265), toPxX(260), toPxY(315), color.NRGBA{70, 90, 120, 255})

	// 3. Dropdown box with right-edge filled downward triangle ▼: x=160..340 (w=180pt), y=380..404 (h=24pt).
	d1x0, d1y0, d1x1, d1y1 := toPxX(160), toPxY(380), toPxX(340), toPxY(404)
	drawBorderedBoxPx(img, d1x0, d1y0, d1x1, d1y1, 3, dark)
	drawDownwardTrianglePx(img, d1x1-22, (d1y0+d1y1)/2-6, 10, 13, dark)

	// 4. Dropdown box with vertical button divider + stroked downward chevron v + adjacent option list:
	//    x=160..320 (w=160pt), y=440..464 (h=24pt).
	d2x0, d2y0, d2x1, d2y1 := toPxX(160), toPxY(440), toPxX(320), toPxY(464)
	drawBorderedBoxPx(img, d2x0, d2y0, d2x1, d2y1, 3, dark)
	drawFilledRect(img, d2x1-44, d2y0, d2x1-42, d2y1, dark) // dropdown button vertical divider
	drawDownwardChevronPx(img, d2x1-22, (d2y0+d2y1)/2-6, 9, 12, 3, dark)

	// 5. Underline choice field with adjacent bracketed pipe options:
	//    "Priority [Low | Medium | High]: ___________________" at y=520.
	drawFilledRect(img, toPxX(240), toPxY(520), toPxX(420), toPxY(520)+3, dark)

	lines := []convLine{
		makeSynthConvLine("Additional Comments:", 60, 100, 190, 114),
		makeSynthConvLine("Country:", 60, 384, 145, 398),
		makeSynthConvLine("Approval Status:", 60, 444, 150, 458),
		makeSynthConvLine("(Yes / No / N/A)", 330, 444, 430, 458),
		makeSynthConvLine("Priority [Low | Medium | High]:", 60, 504, 232, 518),
	}

	bg := estimatePaperBackground(img)
	sl := detectStructuralLines(img, bg)
	detected := detectAdvancedFormFields(img, lines, sl, nil, scaleX, scaleY, pageW, pageH)

	byName := make(map[string]detectedFormField, len(detected))
	for _, f := range detected {
		byName[f.name] = f
	}

	// Check multiline textarea detected and dark graphic box rejected.
	ta, ok := byName["additional_comments"]
	if !ok {
		t.Fatalf("missing detected textarea 'additional_comments'; got %+v", detected)
	}
	if ta.kind != "textarea" {
		t.Errorf("additional_comments.kind = %q, want textarea", ta.kind)
	}
	if ta.w < 340 || ta.h < 80 {
		t.Errorf("textarea bounds = (w=%.1f, h=%.1f), want ~(356, 86)", ta.w, ta.h)
	}
	for _, f := range detected {
		if f.y >= 245 && f.y <= 335 {
			t.Errorf("filled dark graphic box at y=250..330 was falsely detected as form field: %+v", f)
		}
	}

	// Check chevron-only dropdown box ("country").
	country, ok := byName["country"]
	if !ok {
		t.Fatalf("missing chevron dropdown 'country'; got %+v", detected)
	}
	if country.kind != "choice" {
		t.Errorf("country.kind = %q, want choice", country.kind)
	}

	// Check chevron + adjacent "(Yes / No / N/A)" dropdown ("approval_status").
	approval, ok := byName["approval_status"]
	if !ok {
		t.Fatalf("missing dropdown 'approval_status'; got %+v", detected)
	}
	if approval.kind != "choice" {
		t.Errorf("approval_status.kind = %q, want choice", approval.kind)
	}
	appOpts := advancedFormFieldOptions(approval)
	wantApp := []string{"Yes", "No", "N/A"}
	if len(appOpts) != len(wantApp) || appOpts[0] != "Yes" || appOpts[1] != "No" || appOpts[2] != "N/A" {
		t.Errorf("approval_status options = %+v, want %+v", appOpts, wantApp)
	}

	// Check underline + adjacent "[Low | Medium | High]" choice field ("priority").
	prio, ok := byName["priority"]
	if !ok {
		t.Fatalf("missing choice field 'priority'; got %+v", detected)
	}
	if prio.kind != "choice" {
		t.Errorf("priority.kind = %q, want choice", prio.kind)
	}
	prioOpts := advancedFormFieldOptions(prio)
	wantPrio := []string{"Low", "Medium", "High"}
	if len(prioOpts) != len(wantPrio) || prioOpts[0] != "Low" || prioOpts[1] != "Medium" || prioOpts[2] != "High" {
		t.Errorf("priority options = %+v, want %+v", prioOpts, wantPrio)
	}
}

func TestAdvancedFormFormatHintsAndTooltips(t *testing.T) {
	cases := []struct {
		label       string
		placeholder string
		wantHint    string
		wantSubstr  string
	}{
		{"Date of Birth", "MM/DD/YYYY", "date:MM/DD/YYYY", "MM/DD/YYYY"},
		{"Effective Date", "YYYY-MM-DD", "date:YYYY-MM-DD", "YYYY-MM-DD"},
		{"Start Date:", "", "date:MM/DD/YYYY", "MM/DD/YYYY"},
		{"Total Amount ($):", "", "currency", "Currency"},
		{"Annual Salary (USD)", "", "currency", "Currency"},
		{"Quantity:", "", "number", "Number"},
		{"Phone Number:", "(xxx) xxx-xxxx", "phone", "Phone"},
		{"Email Address:", "name@domain.com", "email", "Email"},
		{"ZIP / Postal Code:", "", "postal", "Postal Code"},
		{"Applicant Full Name:", "", "", ""},
	}

	for _, tc := range cases {
		got := inferFormFieldFormatHint(tc.label, tc.placeholder)
		if got != tc.wantHint {
			t.Errorf("inferFormFieldFormatHint(%q, %q) = %q, want %q", tc.label, tc.placeholder, got, tc.wantHint)
		}
		tip := enrichFormFieldTooltip(sanitizeFieldName(tc.label), "text", got)
		if tc.wantSubstr != "" && !strings.Contains(tip, tc.wantSubstr) {
			t.Errorf("enrichFormFieldTooltip(%q, %q) = %q, missing %q", tc.label, got, tip, tc.wantSubstr)
		}
	}

	// Verify date placeholders are never misparsed as choice options.
	if opts := parseChoiceOptionsFromText("Birth Date (MM/DD/YYYY)"); len(opts) != 0 {
		t.Errorf("date placeholder falsely parsed as choice options: %+v", opts)
	}
	if opts := parseChoiceOptionsFromText("Visit https://example.com/a/b"); len(opts) != 0 {
		t.Errorf("URL falsely parsed as choice options: %+v", opts)
	}
	if opts := parseChoiceOptionsFromText("Answer (Yes / No / N/A)"); strings.Join(opts, ",") != "Yes,No,N/A" {
		t.Errorf("slash options = %+v", opts)
	}
	if opts := parseChoiceOptionsFromText("Severity [Low | Medium | High]"); strings.Join(opts, ",") != "Low,Medium,High" {
		t.Errorf("pipe options = %+v", opts)
	}
}

func TestAdvancedFormTabOrderColumnAware(t *testing.T) {
	// Mixed 2-column form:
	//   Full-width header at top
	//   Left column: L1, L2, L3 (x=50..250)
	//   Right column: R1, R2, R3 (x=330..540)
	//   Full-width comments textarea & signature at bottom
	// Scrambled input order to prove sorting recovers exact visual tab order.
	input := []detectedFormField{
		{name: "signature", kind: "signature", x: 50, y: 420, w: 490, h: 24},
		{name: "r2", kind: "text", x: 330, y: 170, w: 210, h: 20},
		{name: "l3", kind: "text", x: 50, y: 220, w: 200, h: 20},
		{name: "header_title", kind: "text", x: 50, y: 60, w: 490, h: 22},
		{name: "r1", kind: "text", x: 330, y: 120, w: 210, h: 20},
		{name: "comments", kind: "textarea", x: 50, y: 290, w: 490, h: 90},
		{name: "l1", kind: "text", x: 50, y: 120, w: 200, h: 20},
		{name: "r3", kind: "text", x: 330, y: 225, w: 210, h: 20},
		{name: "l2", kind: "text", x: 50, y: 170, w: 200, h: 20},
	}
	origFirst := input[0].name

	ordered := orderFormFieldsForTabNavigation(input, 612)
	if input[0].name != origFirst {
		t.Error("orderFormFieldsForTabNavigation mutated input slice")
	}

	want := []string{"header_title", "l1", "l2", "l3", "r1", "r2", "r3", "comments", "signature"}
	if len(ordered) != len(want) {
		t.Fatalf("len(ordered) = %d, want %d", len(ordered), len(want))
	}
	for i, w := range want {
		if ordered[i].name != w {
			got := make([]string, len(ordered))
			for j, f := range ordered {
				got[j] = f.name
			}
			t.Fatalf("tab order = %v, want %v", got, want)
		}
	}

	// Single-column form with one side-by-side City / State / Zip row.
	singleCol := []detectedFormField{
		{name: "zip", kind: "text", x: 380, y: 141, w: 120, h: 20},
		{name: "email", kind: "text", x: 50, y: 200, w: 450, h: 20},
		{name: "city", kind: "text", x: 50, y: 140, w: 200, h: 20},
		{name: "full_name", kind: "text", x: 50, y: 80, w: 450, h: 20},
		{name: "state", kind: "text", x: 270, y: 139, w: 90, h: 20},
	}
	ordSingle := orderFormFieldsForTabNavigation(singleCol, 612)
	wantSingle := []string{"full_name", "city", "state", "zip", "email"}
	for i, w := range wantSingle {
		if ordSingle[i].name != w {
			got := make([]string, len(ordSingle))
			for j, f := range ordSingle {
				got[j] = f.name
			}
			t.Fatalf("single-col tab order = %v, want %v", got, wantSingle)
		}
	}
}

func TestAdvancedFormEmitMultilineAndChoiceAcroForm(t *testing.T) {
	ttfFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	doc := New()
	doc.SetInfo(Info{Title: "Interactive Intake Form"})
	doc.SetPDFA(PDFA2u)
	doc.docLang = "en-US"

	p0 := doc.AddPageSize(Letter)
	p0.SetFont(ttfFont, 12)
	p0.Text(60, 72, "Interactive Form Page 1")

	taField := detectedFormField{name: "comments", kind: "textarea", x: 60, y: 120, w: 360, h: 80}
	storeAdvancedFormFieldMeta(taField, advFormFieldMeta{formatHint: ""})

	chField := detectedFormField{name: "priority", kind: "choice", x: 60, y: 230, w: 180, h: 24}
	storeAdvancedFormFieldMeta(chField, advFormFieldMeta{
		options:    []string{"Low", "Medium", "High"},
		formatHint: "",
	})

	// Non-advanced text field should be skipped by emitMultilineAndChoiceFields,
	// while textarea and choice are emitted.
	plainText := detectedFormField{name: "birth_date", kind: "text", x: 60, y: 280, w: 160, h: 20}

	n0 := emitMultilineAndChoiceFields(doc, p0, []detectedFormField{taField, chField, plainText}, 0, *ttfFont)
	if n0 != 2 {
		t.Fatalf("page 0 emitted = %d, want 2", n0)
	}
	// Emit the plain text field with enriched date tooltip via emitAdvancedFormField directly.
	if err := emitAdvancedFormField(doc, p0, plainText, nil, "date:MM/DD/YYYY", ttfFont); err != nil {
		t.Fatalf("emitAdvancedFormField(birth_date): %v", err)
	}

	// Page 1 repeats field name "comments" to verify pageIdx disambiguation.
	p1 := doc.AddPageSize(Letter)
	p1.SetFont(ttfFont, 12)
	p1.Text(60, 72, "Interactive Form Page 2")
	n1 := emitMultilineAndChoiceFields(doc, p1, []detectedFormField{taField}, 1, *ttfFont)
	if n1 != 1 {
		t.Fatalf("page 1 emitted = %d, want 1", n1)
	}

	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("doc.WriteTo: %v", err)
	}
	pdfBytes := buf.Bytes()

	r := NewReaderOrFail(t, pdfBytes)
	if issues := r.CheckPDFA(PDFA2u); len(issues) != 0 {
		t.Errorf("CheckPDFA(PDFA2u) issues: %v", issues)
	}

	fields := r.FormFields()
	if len(fields) != 4 {
		t.Fatalf("FormFields() = %d, want 4: %+v", len(fields), fields)
	}
	fMap := make(map[string]FormField, len(fields))
	for _, f := range fields {
		fMap[f.Name] = f
	}
	if fMap["comments"].Type != FieldText {
		t.Errorf("comments.Type = %q, want text", fMap["comments"].Type)
	}
	if fMap["comments_p2"].Type != FieldText || fMap["comments_p2"].Page != 1 {
		t.Errorf("comments_p2 = %+v, want text on page 1", fMap["comments_p2"])
	}
	if fMap["priority"].Type != FieldChoice || strings.Join(fMap["priority"].Options, ",") != "Low,Medium,High" {
		t.Errorf("priority = %+v, want choice [Low Medium High]", fMap["priority"])
	}

	// Verify raw AcroForm dictionary flags (/Ff bit 13 = 1<<12 = 4096 for multiline)
	// and PDF/UA /TU tooltips!
	widgets := r.formWidgets()
	checkedMultiline := false
	checkedBirthTooltip := false
	for _, w := range widgets {
		if w.field.Name == "comments" {
			ff, ok := toInt(r.resolve(w.fieldD["Ff"]))
			if !ok || ff&(1<<12) == 0 {
				t.Errorf("comments /Ff = %d (ok=%v), want multiline bit 13 (1<<12) set", ff, ok)
			}
			checkedMultiline = true
		}
		if w.field.Name == "birth_date" {
			tu, _ := r.resolve(w.fieldD["TU"]).(String)
			tuStr := decodeTextString(tu)
			if !strings.Contains(tuStr, "MM/DD/YYYY") {
				t.Errorf("birth_date /TU = %q, want format hint MM/DD/YYYY", tuStr)
			}
			checkedBirthTooltip = true
		}
	}
	if !checkedMultiline {
		t.Error("did not inspect comments widget dictionary")
	}
	if !checkedBirthTooltip {
		t.Error("did not inspect birth_date widget dictionary")
	}

	runQPDFCheckIfAvailable(t, pdfBytes, "advanced-forms.pdf")
}

func TestImageBatchCheckpointKeyAndResume(t *testing.T) {
	white := color.NRGBA{255, 255, 255, 255}
	im0 := makeBlankPaperCanvas(200, 300, white)
	im1 := makeBlankPaperCanvas(200, 300, white)
	drawFilledRect(im1, 20, 20, 80, 60, color.NRGBA{40, 40, 40, 255})
	pages := []*image.NRGBA{im0, im1}
	dpis := []float64{300, 300}

	dimsHash1 := computeImageBatchDimsHash(pages, dpis)
	dimsHash2 := computeImageBatchDimsHash(pages, dpis)
	if dimsHash1 == "" || dimsHash1 != dimsHash2 {
		t.Fatalf("computeImageBatchDimsHash not deterministic: %q vs %q", dimsHash1, dimsHash2)
	}

	// Mutating a sampled pixel must change dimsHash.
	im1Alt := cloneNRGBA(im1)
	im1Alt.SetNRGBA(0, 0, color.NRGBA{10, 20, 30, 255})
	if dimsHashAlt := computeImageBatchDimsHash([]*image.NRGBA{im0, im1Alt}, dpis); dimsHashAlt == dimsHash1 {
		t.Error("expected dimsHash to change when image pixels change")
	}

	opts := ScanConvertOptions{Mode: ConvertEditable, DPI: 300, DetectForms: true, Language: "en"}
	k1 := computeImageBatchCheckpointKey(len(pages), dimsHash1, opts)
	k2 := computeImageBatchCheckpointKey(len(pages), dimsHash1, opts)
	if len(k1) != 64 || k1 != k2 {
		t.Fatalf("computeImageBatchCheckpointKey = %q vs %q", k1, k2)
	}

	// Changing count, dimsHash, or options must change the checkpoint key.
	if computeImageBatchCheckpointKey(len(pages)+1, dimsHash1, opts) == k1 {
		t.Error("checkpoint key did not change on imgCount change")
	}
	if computeImageBatchCheckpointKey(len(pages), dimsHash1+"x", opts) == k1 {
		t.Error("checkpoint key did not change on dimsHash change")
	}
	optsDiff := opts
	optsDiff.PDFA = PDFA3u
	if computeImageBatchCheckpointKey(len(pages), dimsHash1, optsDiff) == k1 {
		t.Error("checkpoint key did not change on PDFA option change")
	}

	// Nil / empty baseDir safety.
	if nilChk, err := newImageBatchCheckpointer("", 2, dimsHash1, opts); nilChk != nil || err != nil {
		t.Fatalf("empty baseDir = (%v, %v), want (nil, nil)", nilChk, err)
	}
	if err := saveImageBatchCheckpointPage(nil, 0, nil); err != nil {
		t.Errorf("save on nil checkpointer returned %v", err)
	}
	if got, ok := loadImageBatchCheckpointPage(nil, 0); got != nil || ok {
		t.Errorf("load on nil checkpointer returned (%v, %v)", got, ok)
	}
	cleanupImageBatchCheckpoint(nil)

	// Full save -> restart -> load -> cleanup round-trip (including 2-half split spread).
	baseDir := t.TempDir()
	chk1, err := newImageBatchCheckpointerFromPages(baseDir, pages, dpis, opts)
	if err != nil {
		t.Fatalf("newImageBatchCheckpointerFromPages: %v", err)
	}
	if chk1 == nil {
		t.Fatal("expected non-nil checkpointer")
	}

	item0 := convertedPageData{
		index:       0,
		info:        pageClassInfo{kind: PageScanned, pageW: 612, pageH: 792},
		pageW:       612,
		pageH:       792,
		bgColor:     [3]uint8{255, 255, 255},
		backdropImg: im0,
		layout: pageLayoutPlan{
			bodySizePt: 11,
			formFields: []detectedFormField{
				{name: "comments", kind: "textarea", x: 50, y: 100, w: 300, h: 70},
			},
		},
		report: PageConvertReport{
			Page:           0,
			Kind:           PageScanned,
			WordsConverted: 14,
			Blocks:         []ConvertedBlock{{Role: "P", Text: "Checkpoint resumed text"}},
		},
	}
	if err := saveImageBatchCheckpointPage(chk1, 0, []convertedPageData{item0}); err != nil {
		t.Fatalf("saveImageBatchCheckpointPage(0): %v", err)
	}

	// Save a 2-half spread for image 1.
	half1 := item0
	half1.index = 1
	half1.report.SpreadHalf = 1
	half2 := item0
	half2.index = 1
	half2.report.SpreadHalf = 2
	if err := saveImageBatchCheckpointPage(chk1, 1, []convertedPageData{half1, half2}); err != nil {
		t.Fatalf("saveImageBatchCheckpointPage(1): %v", err)
	}

	// Re-open checkpointer as a fresh process resuming the exact same image batch.
	chk2, err := newImageBatchCheckpointerFromPages(baseDir, pages, dpis, opts)
	if err != nil {
		t.Fatalf("resume checkpointer: %v", err)
	}
	if chk2.dir != chk1.dir {
		t.Fatalf("resumed dir %q != original dir %q", chk2.dir, chk1.dir)
	}

	restored0, ok := loadImageBatchCheckpointPage(chk2, 0)
	if !ok || len(restored0) != 1 {
		t.Fatalf("load page 0 = (len=%d, ok=%v), want (1, true)", len(restored0), ok)
	}
	if restored0[0].report.WordsConverted != 14 ||
		len(restored0[0].report.Blocks) != 1 ||
		restored0[0].report.Blocks[0].Text != "Checkpoint resumed text" {
		t.Errorf("restored0 report mismatch: %+v", restored0[0].report)
	}
	if restored0[0].backdropImg == nil || restored0[0].backdropImg.Bounds().Dx() != 200 {
		t.Errorf("restored0 backdropImg invalid: %v", restored0[0].backdropImg)
	}
	if len(restored0[0].layout.formFields) != 1 || restored0[0].layout.formFields[0].kind != "textarea" {
		t.Errorf("restored0 formFields = %+v", restored0[0].layout.formFields)
	}

	restored1, ok := loadImageBatchCheckpointPage(chk2, 1)
	if !ok || len(restored1) != 2 || restored1[0].report.SpreadHalf != 1 || restored1[1].report.SpreadHalf != 2 {
		t.Fatalf("restored1 spread halves = %+v (ok=%v)", restored1, ok)
	}
	if _, ok := loadImageBatchCheckpointPage(chk2, 99); ok {
		t.Error("expected missing page 99 to return ok=false")
	}

	// Cleanup must delete the checkpoint directory cleanly.
	chkDir := chk2.dir
	cleanupImageBatchCheckpoint(chk2)
	if _, err := os.Stat(chkDir); !os.IsNotExist(err) {
		t.Errorf("expected checkpoint dir %s to be deleted after cleanup, stat err=%v", chkDir, err)
	}
}
