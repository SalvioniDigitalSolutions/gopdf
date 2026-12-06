package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"strings"
	"testing"
)

func TestToCDetectionDotLeadersAndTargetLinks(t *testing.T) {
	pages := []PageConvertReport{
		{
			Page: 1,
			Blocks: []ConvertedBlock{
				{Role: "H1", Text: "Table of Contents", X: 72, Y: 60, W: 200, H: 20},
				{Role: "P", Text: "Chapter 1: Introduction ........... 2", X: 72, Y: 110, W: 450, H: 14},
				{Role: "P", Text: "Chapter 2: Methods\t3", X: 72, Y: 132, W: 450, H: 14},
				{Role: "P", Text: "Chapter 3: Results    4", X: 72, Y: 154, W: 450, H: 14},
				// Split-column row (title on left, page number on right).
				{Role: "P", Text: "Chapter 4: Conclusion", X: 72, Y: 176, W: 200, H: 14},
				{Role: "P", Text: "5", X: 505, Y: 176, W: 16, H: 14},
			},
		},
		{Page: 2, Blocks: []ConvertedBlock{{Role: "H1", Text: "Chapter 1: Introduction", X: 72, Y: 72, W: 240, H: 18}}},
		{Page: 3, Blocks: []ConvertedBlock{{Role: "H1", Text: "Chapter 2: Methods", X: 72, Y: 72, W: 220, H: 18}}},
		{Page: 4, Blocks: []ConvertedBlock{{Role: "H1", Text: "Chapter 3: Results", X: 72, Y: 72, W: 220, H: 18}}},
		{Page: 5, Blocks: []ConvertedBlock{{Role: "H1", Text: "Chapter 4: Conclusion", X: 72, Y: 72, W: 220, H: 18}}},
	}

	tocMap := detectToCEntries(pages, nil)
	if len(tocMap) != 1 {
		t.Fatalf("detectToCEntries pages = %d, want 1", len(tocMap))
	}
	entries := tocMap[0]
	if len(entries) != 4 {
		t.Fatalf("got %d ToC entries, want 4: %+v", len(entries), entries)
	}

	wantTitles := []string{
		"Chapter 1: Introduction",
		"Chapter 2: Methods",
		"Chapter 3: Results",
		"Chapter 4: Conclusion",
	}
	wantLabels := []string{"2", "3", "4", "5"}
	wantTargets := []int{1, 2, 3, 4}
	for i, e := range entries {
		if e.Title != wantTitles[i] {
			t.Errorf("entry[%d].Title = %q, want %q", i, e.Title, wantTitles[i])
		}
		if e.PageLabel != wantLabels[i] {
			t.Errorf("entry[%d].PageLabel = %q, want %q", i, e.PageLabel, wantLabels[i])
		}
		if e.TargetPage != wantTargets[i] {
			t.Errorf("entry[%d].TargetPage = %d, want %d", i, e.TargetPage, wantTargets[i])
		}
		if e.W <= 0 || e.H <= 0 {
			t.Errorf("entry[%d] invalid rect: %+v", i, e)
		}
	}

	// Verify entries emit valid internal /Link annotations via Page.LinkPage.
	doc := New()
	outPages := make([]*Page, len(pages))
	for i := range pages {
		outPages[i] = doc.AddPageSize(Letter)
	}
	for pageIdx, pageEntries := range tocMap {
		p := outPages[pageIdx]
		for _, e := range pageEntries {
			p.LinkPage(e.X, e.Y, e.W, e.H, outPages[e.TargetPage], 0)
		}
	}

	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("doc.WriteTo: %v", err)
	}
	r, err := NewReader(buf.Bytes())
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatalf("Annotations(0): %v", err)
	}
	if len(annots) != 4 {
		t.Fatalf("got %d link annotations on ToC page, want 4", len(annots))
	}
	for i, a := range annots {
		if a.Type != AnnotLink {
			t.Errorf("annot[%d].Type = %q, want %q", i, a.Type, AnnotLink)
		}
	}
}

func TestToCFrontMatterOffsetInference(t *testing.T) {
	// Pages 0 (cover) and 1 (ToC) are front matter; printed page "1" starts at
	// physical page index 2 (+2 front-matter offset).
	pages := []PageConvertReport{
		{Page: 1, Blocks: []ConvertedBlock{{Role: "H1", Text: "Annual Technical Report", X: 72, Y: 200, W: 400, H: 28}}},
		{
			Page: 2,
			Blocks: []ConvertedBlock{
				{Role: "H1", Text: "Contents", X: 72, Y: 60, W: 150, H: 20},
				{Role: "P", Text: "1. Executive Summary . . . . . . 1", X: 72, Y: 110, W: 440, H: 14},
				{Role: "P", Text: "2. System Architecture . . . . . 3", X: 72, Y: 130, W: 440, H: 14},
				{Role: "P", Text: "3. Benchmark Evaluation . . . . . 4", X: 72, Y: 150, W: 440, H: 14},
			},
		},
		{Page: 3, Blocks: []ConvertedBlock{{Role: "H1", Text: "1. Executive Summary", X: 72, Y: 72, W: 260, H: 18}}},
		{Page: 4, Blocks: []ConvertedBlock{{Role: "P", Text: "Executive summary body continuation.", X: 72, Y: 72, W: 400, H: 14}}},
		{Page: 5, Blocks: []ConvertedBlock{{Role: "H1", Text: "System Architecture", X: 72, Y: 72, W: 240, H: 18}}},
		// Page 6 has a slight OCR typo in its heading so it relies on the inferred +2 offset.
		{Page: 6, Blocks: []ConvertedBlock{{Role: "H1", Text: "3. Benchmrk Eval", X: 72, Y: 72, W: 240, H: 18}}},
	}

	tocMap := detectToCEntries(pages, nil)
	entries := tocMap[1]
	if len(entries) != 3 {
		t.Fatalf("got %d entries on page 1, want 3: %+v", len(entries), entries)
	}
	wantTargets := []int{2, 4, 5}
	for i, e := range entries {
		if e.TargetPage != wantTargets[i] {
			t.Errorf("entry[%d] (%q -> %q): TargetPage = %d, want %d", i, e.Title, e.PageLabel, e.TargetPage, wantTargets[i])
		}
	}
}

func TestToCPageLabelsAndRomanPrefixed(t *testing.T) {
	pageLabels := []string{"cover", "i", "ii", "1", "2", "A-1", "A-2"}
	pages := make([]PageConvertReport, len(pageLabels))
	for i := range pages {
		pages[i].Page = i + 1
	}
	pages[1].Blocks = []ConvertedBlock{
		{Role: "H1", Text: "Table of Contents", X: 72, Y: 60, W: 200, H: 18},
		{
			Role: "P",
			Text: "Preface ............ ii\nOverview ........... 1\nImplementation ..... 2\nAppendix A ......... A-1\nAppendix B ......... A-2",
			X:    72, Y: 100, W: 440, H: 80,
		},
	}

	tocMap := detectToCEntries(pages, pageLabels)
	entries := tocMap[1]
	if len(entries) != 5 {
		t.Fatalf("got %d entries, want 5: %+v", len(entries), entries)
	}
	want := []struct {
		label  string
		target int
	}{
		{"ii", 2},
		{"1", 3},
		{"2", 4},
		{"A-1", 5},
		{"A-2", 6},
	}
	for i, w := range want {
		if entries[i].PageLabel != w.label || entries[i].TargetPage != w.target {
			t.Errorf("entry[%d] = (%q -> %d), want (%q -> %d)", i, entries[i].PageLabel, entries[i].TargetPage, w.label, w.target)
		}
	}
}

func TestToCRejectsProseFalsePositives(t *testing.T) {
	pages := []PageConvertReport{
		{
			Page: 1,
			Blocks: []ConvertedBlock{
				{Role: "H1", Text: "Chapter 1", X: 72, Y: 60, W: 140, H: 18},
				{Role: "P", Text: "Revenue grew strongly in 2024.", X: 72, Y: 100, W: 400, H: 14},
				{Role: "P", Text: "See section 2 for details on item 3", X: 72, Y: 120, W: 400, H: 14},
				// Only a single dot-leader line (below minimum 2 entries).
				{Role: "P", Text: "Single summary line ...... 2", X: 72, Y: 140, W: 400, H: 14},
			},
		},
		{Page: 2, Blocks: []ConvertedBlock{{Role: "H1", Text: "Section 2", X: 72, Y: 60, W: 140, H: 18}}},
		{Page: 3, Blocks: []ConvertedBlock{{Role: "P", Text: "More text here.", X: 72, Y: 60, W: 200, H: 14}}},
	}

	if got := detectToCEntries(pages, nil); len(got) != 0 {
		t.Fatalf("expected no ToC entries on prose page, got %+v", got)
	}
}

func TestFootnoteInternalLinkEmission(t *testing.T) {
	doc := New()
	p := doc.AddPageSize(Letter)

	blocks := []ConvertedBlock{
		{Role: "P", Text: "First statement with two citations¹².", X: 72, Y: 120, W: 400, H: 16},
		{Role: "P", Text: "Second statement with citation³.", X: 72, Y: 160, W: 360, H: 16},
		{Role: "P", Text: "1. First footnote text.", X: 72, Y: 680, W: 380, H: 12},
		{Role: "P", Text: "2. Second footnote text.", X: 72, Y: 700, W: 380, H: 12},
		{Role: "P", Text: "3. Third footnote text.", X: 72, Y: 720, W: 380, H: 12},
	}
	footnotes := []ConvertedFootnote{
		{Marker: "1", Text: "First footnote text.", BlockIndex: 2, RefBlockIndex: 0, X: 72, Y: 680, W: 380, H: 12},
		{Marker: "2", Text: "Second footnote text.", BlockIndex: 3, RefBlockIndex: 0, X: 72, Y: 700, W: 380, H: 12},
		{Marker: "3", Text: "Third footnote text.", BlockIndex: 4, RefBlockIndex: 1, X: 72, Y: 720, W: 380, H: 12},
		// Unlinked and out-of-range footnotes must be skipped cleanly.
		{Marker: "4", Text: "Orphan footnote.", BlockIndex: -1, RefBlockIndex: -1, X: 72, Y: 740, W: 200, H: 12},
		{Marker: "5", Text: "Bad ref.", BlockIndex: -1, RefBlockIndex: 99, X: 72, Y: 755, W: 200, H: 12},
	}

	added := emitFootnoteInternalLinks(p, blocks, footnotes)
	if added != 3 {
		t.Fatalf("emitFootnoteInternalLinks = %d, want 3", added)
	}

	// Verify non-overlapping horizontal split for the two footnotes citing block 0.
	if len(p.links) != 3 {
		t.Fatalf("len(p.links) = %d, want 3", len(p.links))
	}
	if math.Abs((p.links[0].x+p.links[0].w)-p.links[1].x) > 0.01 {
		t.Errorf("shared-block footnote links should partition block 0 cleanly: link0=%+v link1=%+v", p.links[0], p.links[1])
	}
	if p.links[0].target != p || math.Abs(p.links[0].targetY-680) > 0.01 {
		t.Errorf("link0 target = (%v, %v), want (p, 680)", p.links[0].target, p.links[0].targetY)
	}
	if p.links[2].target != p || math.Abs(p.links[2].targetY-720) > 0.01 {
		t.Errorf("link2 target = (%v, %v), want (p, 720)", p.links[2].target, p.links[2].targetY)
	}

	// Round-trip through PDF writer & reader to verify valid /Link annotations.
	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("doc.WriteTo: %v", err)
	}
	r, err := NewReader(buf.Bytes())
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatalf("Annotations(0): %v", err)
	}
	if len(annots) != 3 {
		t.Fatalf("read back %d annotations, want 3", len(annots))
	}
	for i, a := range annots {
		if a.Type != AnnotLink {
			t.Errorf("annot[%d].Type = %q, want %q", i, a.Type, AnnotLink)
		}
	}
	if emitFootnoteInternalLinks(nil, blocks, footnotes) != 0 {
		t.Error("expected 0 when page is nil")
	}
}

func TestInferBlockLangMultilingual(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		docLang string
		want    string
	}{
		{"arabic_in_en", "مرحبا بالعالم هذا نص عربي كامل", "en", "ar"},
		{"arabic_same_doclang", "مرحبا بالعالم", "ar", ""},
		{"arabic_regional_doclang", "مرحبا بالعالم", "ar-SA", ""},
		{"hebrew_in_en", "שלום עולם זהו טקסט בעברית", "en-US", "he"},
		{"hebrew_same_doclang", "שלום עולם", "he", ""},
		{"cyrillic_in_en", "Привет мир, это русский текст", "en", "ru"},
		{"cyrillic_in_ukrainian", "Привіт світ українською", "uk", ""},
		{"greek_in_en", "Καλημέρα κόσμε από την Ελλάδα", "en", "el"},
		{"devanagari_in_en", "नमस्ते दुनिया यह हिंदी पाठ है", "en", "hi"},
		{"hangul_in_en", "안녕하세요 한국어 문서입니다", "en", "ko"},
		{"japanese_kana_only", "こんにちは世界ではないひらがな", "en", "ja"},
		{"japanese_kanji_plus_kana", "東京都渋谷区にある会社です", "en", "ja"},
		{"japanese_in_zh_doc", "これは日本語の段落です", "zh-CN", "ja"},
		{"chinese_han_in_en", "中华人民共和国科学技术发展报告", "en", "zh"},
		{"chinese_han_in_ja_doc", "第一章 概要", "ja", ""},
		{"thai_in_en", "สวัสดีชาวโลก นี่คือข้อความภาษาไทย", "en", "th"},
		{"latin_in_en", "Standard English paragraph with 123 numbers.", "en", ""},
		{"latin_with_greek_symbol", "Calculate α + β for all samples.", "en", ""},
		{"numeric_only", "2026-04-12 $1,234.56 (100%)", "en", ""},
		{"punctuation_only", "..., --- !!! ???", "en", ""},
		{"empty", "", "en", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := inferBlockBCP47Lang(tc.text, tc.docLang)
			if got != tc.want {
				t.Errorf("inferBlockBCP47Lang(%q, %q) = %q, want %q", tc.text, tc.docLang, got, tc.want)
			}
		})
	}
}

func TestExtraFormTooltips(t *testing.T) {
	tests := []struct {
		name string
		kind string
		want string
	}{
		{"applicant_email_1", "text", "Applicant Email"},
		{"authorized_representative", "signature", "Signature: Authorized Representative"},
		{"authorized_signature_2", "signature", "Authorized Signature"},
		{"signature_1", "signature", "Signature"},
		{"entity_type:individual", "radio", "Entity Type: Individual"},
		{"applicant_ssn_1", "text", "Applicant SSN"},
		{"zip_code", "text", "ZIP Code"},
		{"firstName", "text", "First Name"},
		{"field_3", "text", "Field 3"},
		{"", "signature", "Signature"},
		{"", "checkbox", "Checkbox"},
		{"", "radio", "Radio Option"},
		{"", "text", "Text Field"},
	}
	for _, tc := range tests {
		got := formatFormFieldTooltip(tc.name, tc.kind)
		if got != tc.want {
			t.Errorf("formatFormFieldTooltip(%q, %q) = %q, want %q", tc.name, tc.kind, got, tc.want)
		}
	}
}

func drawTestCircle(img *image.NRGBA, cx, cy, r int, filledDot bool, solid bool) {
	ink := color.NRGBA{20, 20, 20, 255}
	for y := cy - r - 1; y <= cy+r+1; y++ {
		for x := cx - r - 1; x <= cx+r+1; x++ {
			dx := float64(x - cx)
			dy := float64(y - cy)
			dist := math.Hypot(dx, dy)
			if solid {
				if dist <= float64(r)+0.3 {
					img.SetNRGBA(x, y, ink)
				}
			} else {
				// Crisp circular ring of ~1.6px thickness.
				if math.Abs(dist-float64(r)) <= 1.1 {
					img.SetNRGBA(x, y, ink)
				}
				if filledDot && dist <= float64(r)*0.38 {
					img.SetNRGBA(x, y, ink)
				}
			}
		}
	}
}

func drawTestSquare(img *image.NRGBA, x0, y0, size int) {
	ink := color.NRGBA{20, 20, 20, 255}
	for x := x0; x <= x0+size; x++ {
		img.SetNRGBA(x, y0, ink)
		img.SetNRGBA(x, y0+1, ink)
		img.SetNRGBA(x, y0+size-1, ink)
		img.SetNRGBA(x, y0+size, ink)
	}
	for y := y0; y <= y0+size; y++ {
		img.SetNRGBA(x0, y, ink)
		img.SetNRGBA(x0+1, y, ink)
		img.SetNRGBA(x0+size-1, y, ink)
		img.SetNRGBA(x0+size, y, ink)
	}
}

func TestExtraFormRadioGroupsAndSignatures(t *testing.T) {
	const pageW, pageH = 612.0, 792.0
	// 2px per pt (144 DPI) image.
	const scale = 2
	img := image.NewNRGBA(image.Rect(0, 0, int(pageW)*scale, int(pageH)*scale))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 255, 255, 255, 255
	}

	// Draw two circular radio buttons at 144 DPI (12pt diameter = 24px, radius = 12px)
	// adjacent to "Individual" and "Corporation".
	// First: hollow ring ○ at x=180pt, y=200pt (center = 186pt, 206pt -> px 372, 412).
	drawTestCircle(img, 186*scale, 206*scale, 6*scale, false, false)
	// Second: selected dotted ring ◉ at x=310pt, y=200pt (center = 316pt, 206pt -> px 632, 412).
	drawTestCircle(img, 316*scale, 206*scale, 6*scale, true, false)

	// Draw two square checkboxes below to ensure circles vs squares are distinguished cleanly.
	drawTestSquare(img, 180*scale, 260*scale, 12*scale)
	drawTestSquare(img, 310*scale, 260*scale, 12*scale)

	// Structural lines:
	// 1. Horizontal signature underline at y=500pt (px y=1000), x=72..290pt (px 144..580)
	//    above "Authorized Signature".
	// 2. Closed signature box at x=340..540pt, y=460..505pt (px x=680..1080, y=920..1010)
	//    above "Signed By".
	sl := &structuralLines{
		w: int(pageW) * scale,
		h: int(pageH) * scale,
		hLines: []detectedRule{
			{x0: 72 * scale, y0: 500 * scale, x1: 290 * scale, y1: 500*scale + 2, horizontal: true},
			{x0: 340 * scale, y0: 460 * scale, x1: 540 * scale, y1: 460*scale + 2, horizontal: true},
			{x0: 340 * scale, y0: 505 * scale, x1: 540 * scale, y1: 505*scale + 2, horizontal: true},
		},
		vLines: []detectedRule{
			{x0: 340 * scale, y0: 460 * scale, x1: 340*scale + 2, y1: 505*scale + 2, horizontal: false},
			{x0: 540 * scale, y0: 460 * scale, x1: 540*scale + 2, y1: 505*scale + 2, horizontal: false},
		},
	}

	blocks := []ConvertedBlock{
		// Glyph-based radio group on one row.
		{Role: "P", Text: "Consent:", X: 72, Y: 120, W: 65, H: 14, FontSize: 11},
		{Role: "P", Text: "○ Yes   ● No", X: 150, Y: 120, W: 140, H: 14, FontSize: 11},

		// Image-contour radio group.
		{Role: "P", Text: "Entity Type:", X: 72, Y: 200, W: 90, H: 14, FontSize: 11},
		{Role: "P", Text: "Individual", X: 200, Y: 200, W: 70, H: 14, FontSize: 11},
		{Role: "P", Text: "Corporation", X: 330, Y: 200, W: 80, H: 14, FontSize: 11},

		// Square checkbox labels (must NOT become radio buttons).
		{Role: "P", Text: "Option A", X: 200, Y: 260, W: 60, H: 14, FontSize: 11},
		{Role: "P", Text: "Option B", X: 330, Y: 260, W: 60, H: 14, FontSize: 11},

		// Signature labels.
		{Role: "P", Text: "Authorized Signature", X: 72, Y: 506, W: 140, H: 12, FontSize: 10},
		{Role: "P", Text: "Signed By", X: 340, Y: 511, W: 80, H: 12, FontSize: 10},
	}

	extra := detectExtraFormFields(img, sl, blocks, nil, pageW, pageH)

	var radios, sigs []detectedFormField
	for _, f := range extra {
		switch f.kind {
		case "radio":
			radios = append(radios, f)
		case "signature":
			sigs = append(sigs, f)
		default:
			t.Errorf("unexpected extra field kind %q (%+v)", f.kind, f)
		}
	}

	if len(radios) != 4 {
		t.Fatalf("got %d radio buttons, want 4: %+v", len(radios), radios)
	}
	if len(sigs) != 2 {
		t.Fatalf("got %d signature fields, want 2: %+v", len(sigs), sigs)
	}

	// Verify "<group>:<option>" naming convention & selection states.
	radioByName := make(map[string]detectedFormField)
	for _, r := range radios {
		if !strings.Contains(r.name, ":") {
			t.Errorf("radio field %q missing group:option separator", r.name)
		}
		radioByName[r.name] = r
	}
	if f, ok := radioByName["consent:yes"]; !ok || f.selected {
		t.Errorf("consent:yes = (%+v, ok=%v), want unselected", f, ok)
	}
	if f, ok := radioByName["consent:no"]; !ok || !f.selected {
		t.Errorf("consent:no = (%+v, ok=%v), want selected", f, ok)
	}
	if f, ok := radioByName["entity_type:individual"]; !ok || f.selected {
		t.Errorf("entity_type:individual = (%+v, ok=%v), want unselected", f, ok)
	}
	if f, ok := radioByName["entity_type:corporation"]; !ok || !f.selected {
		t.Errorf("entity_type:corporation = (%+v, ok=%v), want selected", f, ok)
	}

	// Wire the detected extra fields into an actual PDF via AddRadioButton & AddTextField
	// (with Tooltip from formatFormFieldTooltip) and verify round-trip serialization.
	doc := New()
	p := doc.AddPageSize(Letter)
	for _, f := range extra {
		tooltip := formatFormFieldTooltip(f.name, f.kind)
		switch f.kind {
		case "radio":
			parts := strings.SplitN(f.name, ":", 2)
			if err := p.AddRadioButton(parts[0], parts[1], f.x, f.y, f.w, FieldOptions{
				Selected: f.selected,
				Tooltip:  tooltip,
			}); err != nil {
				t.Fatalf("AddRadioButton(%q, %q): %v", parts[0], parts[1], err)
			}
		case "signature":
			if err := p.AddTextField(f.name, f.x, f.y, f.w, f.h, FieldOptions{
				Tooltip: tooltip,
			}); err != nil {
				t.Fatalf("AddTextField(%q): %v", f.name, err)
			}
		}
	}

	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("doc.WriteTo: %v", err)
	}
	r, err := NewReader(buf.Bytes())
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	fields := r.FormFields()
	// 2 radio groups (consent, entity_type) + 2 signature fields = 4 AcroForm fields.
	if len(fields) != 4 {
		t.Fatalf("PDF FormFields() = %d, want 4: %+v", len(fields), fields)
	}
}

func TestExtraFormAvoidsOverlapWithExisting(t *testing.T) {
	sl := &structuralLines{
		w: 612,
		h: 792,
		hLines: []detectedRule{
			{x0: 150, y0: 500, x1: 350, y1: 502, horizontal: true},
		},
	}
	blocks := []ConvertedBlock{
		{Role: "P", Text: "Signature:", X: 72, Y: 486, W: 68, H: 14, FontSize: 11},
	}
	existing := []detectedFormField{
		{name: "signature", kind: "text", x: 150, y: 482, w: 200, h: 18},
	}

	extra := detectExtraFormFields(nil, sl, blocks, existing, 612, 792)
	if len(extra) != 0 {
		t.Fatalf("expected overlapping existing field to be skipped, got %+v", extra)
	}
}
