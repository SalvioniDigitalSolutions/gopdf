package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"strings"
	"testing"
	"time"
)

// patchPDFHeaderVersion replaces the 8-byte "%PDF-X.Y" header in place without
// shifting any byte offsets in the cross-reference table.
func patchPDFHeaderVersion(t *testing.T, pdfBytes []byte, version string) []byte {
	t.Helper()
	out := append([]byte(nil), pdfBytes...)
	want := []byte("%PDF-" + version)
	if len(out) < len(want) || !bytes.HasPrefix(out, []byte("%PDF-")) {
		t.Fatalf("unexpected PDF header: %q", head(out, 16))
	}
	copy(out[:len(want)], want)
	return out
}

// applyExtendedXMPAndVersion builds a clean PDF from doc with the requested
// PDF header version and custom XMP extra elements (pdfaid / pdfuaid).
func applyExtendedXMPAndVersion(t *testing.T, doc *Document, version string, xmpExtra string) []byte {
	t.Helper()
	raw := docBytes(t, doc)
	raw = patchPDFHeaderVersion(t, raw, version)
	if xmpExtra == "" {
		return raw
	}
	r := NewReaderOrFail(t, raw)
	u := Update(r)
	info := doc.info
	if info.Producer == "" {
		info.Producer = "gopdf"
	}
	packet := xmpPacket(info, doc.CreationDate, xmpExtra)
	stm := u.AddObject(NewStream(Dict{"Type": Name("Metadata"), "Subtype": Name("XML")}, packet))
	if err := u.SetCatalogEntry("Metadata", stm); err != nil {
		t.Fatalf("SetCatalogEntry Metadata: %v", err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatalf("Updater.WriteTo: %v", err)
	}
	return buf.Bytes()
}

func TestPDFA4ExtendedPartConfRevAndXMP(t *testing.T) {
	tests := []struct {
		level  PDFAConformance
		part   string
		conf   string
		rev    string
		minVer string
	}{
		{"", "", "", "", ""},
		{PDFA1b, "1", "B", "", "1.4"},
		{PDFA2b, "2", "B", "", "1.4"},
		{PDFA2u, "2", "U", "", "1.4"},
		{PDFA3b, "3", "B", "", "1.7"},
		{PDFA3u, "3", "U", "", "1.7"},
		{PDFA4, "4", "", "2020", "2.0"},
		{PDFA4f, "4", "F", "2020", "2.0"},
		{PDFA4e, "4", "E", "2020", "2.0"},
		{PDFAConformance("pdf/a-4f"), "4", "F", "2020", "2.0"},
		{PDFAConformance("1b"), "1", "B", "", "1.4"},
	}

	for _, tc := range tests {
		p, c, r, v := pdfaExtendedPartConfRev(tc.level)
		if p != tc.part || c != tc.conf || r != tc.rev || v != tc.minVer {
			t.Errorf("pdfaExtendedPartConfRev(%q) = (%q,%q,%q,%q), want (%q,%q,%q,%q)",
				tc.level, p, c, r, v, tc.part, tc.conf, tc.rev, tc.minVer)
		}
	}

	// Verify XMP fragments are well-formed XML when embedded in an XMP packet.
	fixed := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	info := Info{Title: "Archival Spec Test", Author: "gopdf"}

	t.Run("PDFA1bXMP", func(t *testing.T) {
		frag := pdfaExtendedXMP(PDFA1b)
		pkt := xmpPacket(info, fixed, frag)
		verifyXMLWellFormed(t, pkt)
		s := string(pkt)
		if xmpElementOrAttr(s, "pdfaid:part") != "1" {
			t.Errorf("pdfaid:part = %q, want 1", xmpElementOrAttr(s, "pdfaid:part"))
		}
		if xmpElementOrAttr(s, "pdfaid:conformance") != "B" {
			t.Errorf("pdfaid:conformance = %q, want B", xmpElementOrAttr(s, "pdfaid:conformance"))
		}
		if strings.Contains(s, "pdfaid:rev") {
			t.Errorf("PDF/A-1b XMP should not emit pdfaid:rev:\n%s", s)
		}
	})

	t.Run("PDFA4PlainOmitsConformance", func(t *testing.T) {
		frag := pdfaExtendedXMP(PDFA4)
		pkt := xmpPacket(info, fixed, frag)
		verifyXMLWellFormed(t, pkt)
		s := string(pkt)
		if xmpElementOrAttr(s, "pdfaid:part") != "4" {
			t.Errorf("pdfaid:part = %q, want 4", xmpElementOrAttr(s, "pdfaid:part"))
		}
		if xmpElementOrAttr(s, "pdfaid:rev") != "2020" {
			t.Errorf("pdfaid:rev = %q, want 2020", xmpElementOrAttr(s, "pdfaid:rev"))
		}
		if strings.Contains(s, "pdfaid:conformance") {
			t.Errorf("plain PDF/A-4 XMP MUST omit pdfaid:conformance:\n%s", s)
		}
	})

	t.Run("PDFA4fAnd4eXMP", func(t *testing.T) {
		for _, tc := range []struct {
			level PDFAConformance
			conf  string
		}{
			{PDFA4f, "F"},
			{PDFA4e, "E"},
		} {
			frag := pdfaExtendedXMP(tc.level)
			pkt := xmpPacket(info, fixed, frag)
			verifyXMLWellFormed(t, pkt)
			s := string(pkt)
			if xmpElementOrAttr(s, "pdfaid:part") != "4" ||
				xmpElementOrAttr(s, "pdfaid:rev") != "2020" ||
				xmpElementOrAttr(s, "pdfaid:conformance") != tc.conf {
				t.Errorf("%s XMP mismatch: part=%q rev=%q conf=%q",
					tc.level,
					xmpElementOrAttr(s, "pdfaid:part"),
					xmpElementOrAttr(s, "pdfaid:rev"),
					xmpElementOrAttr(s, "pdfaid:conformance"))
			}
		}
	})
}

func TestPDFA1bConformanceAndViolations(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	buildValidPDFA1b := func() []byte {
		doc := New()
		doc.Compress = true
		doc.CompressObjects = false // PDF/A-1b forbids /ObjStm and /XRef streams
		doc.SetInfo(Info{Title: "ISO 19005-1 Archive", Author: "Archivist"})
		doc.SetPDFA(PDFA1b)
		p := doc.AddPageSize(A4)
		p.SetFont(font, 12)
		p.Text(72, 96, "PDF/A-1b compliant document without transparency.")
		return applyExtendedXMPAndVersion(t, doc, "1.4", pdfaExtendedXMP(PDFA1b))
	}

	t.Run("ValidPDFA1bPasses", func(t *testing.T) {
		pdfBytes := buildValidPDFA1b()
		r := NewReaderOrFail(t, pdfBytes)
		if issues := checkPDFAExtended(r, PDFA1b); len(issues) != 0 {
			t.Fatalf("expected 0 issues for valid PDF/A-1b, got: %v", issues)
		}
		runQPDFCheckIfAvailable(t, pdfBytes, "valid-pdfa1b.pdf")
	})

	t.Run("RejectsHigherPDFVersion", func(t *testing.T) {
		pdfBytes := patchPDFHeaderVersion(t, buildValidPDFA1b(), "1.7")
		issues := checkPDFAExtended(NewReaderOrFail(t, pdfBytes), PDFA1b)
		found := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "1.4") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected version 1.4 violation for %%PDF-1.7 under PDF/A-1b, got %v", issues)
		}
	})

	t.Run("RejectsObjStmAndXRefStream", func(t *testing.T) {
		// Serialize with PDFA2b + CompressObjects so the bytes actually contain
		// an ObjStm and XRef stream, then patch version/XMP to claim PDF/A-1b
		// and confirm CheckPDFA(PDFA1b) rejects both forbidden constructs.
		doc := New()
		doc.CompressObjects = true
		doc.SetInfo(Info{Title: "Packed Objects"})
		doc.SetPDFA(PDFA2b)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "Uses ObjStm")
		pdfBytes := applyExtendedXMPAndVersion(t, doc, "1.4", pdfaExtendedXMP(PDFA1b))
		issues := checkPDFAExtended(NewReaderOrFail(t, pdfBytes), PDFA1b)
		hasXRef, hasObjStm := false, false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "cross-reference stream") {
				hasXRef = true
			}
			if strings.Contains(iss.Rule, "object stream") {
				hasObjStm = true
			}
		}
		if !hasXRef || !hasObjStm {
			t.Fatalf("expected both XRef stream and ObjStm violations, got %v", issues)
		}

		// Conversely, authoring directly with SetPDFA(PDFA1b) must automatically
		// suppress ObjStm/XRef streams even when CompressObjects is true.
		doc1b := New()
		doc1b.CompressObjects = true
		doc1b.SetInfo(Info{Title: "Auto Suppresses ObjStm"})
		doc1b.SetPDFA(PDFA1b)
		p1b := doc1b.AddPage()
		p1b.SetFont(font, 12)
		p1b.Text(72, 72, "Compliant PDF/A-1b")
		var buf bytes.Buffer
		if _, err := doc1b.WriteTo(&buf); err != nil {
			t.Fatalf("WriteTo(PDFA1b): %v", err)
		}
		if iss := NewReaderOrFail(t, buf.Bytes()).CheckPDFA(PDFA1b); len(iss) > 0 {
			t.Fatalf("SetPDFA(PDFA1b) with CompressObjects=true should pass CheckPDFA(PDFA1b), got %v", iss)
		}
	})

	t.Run("RejectsOpacityTransparency", func(t *testing.T) {
		// Authoring directly with PDFA1b rejects transparency at WriteTo time.
		doc1b := New()
		doc1b.CompressObjects = false
		doc1b.SetInfo(Info{Title: "Transparent Doc"})
		doc1b.SetPDFA(PDFA1b)
		p1b := doc1b.AddPage()
		p1b.SetFont(font, 12)
		p1b.Push()
		p1b.SetAlpha(0.5, 1.0)
		p1b.Text(72, 72, "Semi-transparent text")
		p1b.Pop()
		var tmp bytes.Buffer
		if _, err := doc1b.WriteTo(&tmp); err == nil {
			t.Fatal("expected WriteTo(PDFA1b) to reject opacity < 1")
		}

		// Checking an existing file claiming PDFA1b with /ca < 1 also flags it.
		doc := New()
		doc.CompressObjects = false
		doc.SetInfo(Info{Title: "Transparent Doc"})
		doc.SetPDFA(PDFA2b)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Push()
		p.SetAlpha(0.5, 1.0)
		p.Text(72, 72, "Semi-transparent text")
		p.Pop()
		pdfBytes := applyExtendedXMPAndVersion(t, doc, "1.4", pdfaExtendedXMP(PDFA1b))
		issues := checkPDFAExtended(NewReaderOrFail(t, pdfBytes), PDFA1b)
		found := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "transparency") && strings.Contains(iss.Detail, "/ca") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected ExtGState /ca transparency violation, got %v", issues)
		}
	})

	t.Run("RejectsImageSMaskTransparency", func(t *testing.T) {
		alphaImg := image.NewNRGBA(image.Rect(0, 0, 16, 16))
		for y := 0; y < 16; y++ {
			for x := 0; x < 16; x++ {
				alphaImg.SetNRGBA(x, y, color.NRGBA{R: 20, G: 80, B: 180, A: 128})
			}
		}

		// Authoring directly with PDFA1b rejects soft-mask images at WriteTo time.
		doc1b := New()
		doc1b.CompressObjects = false
		doc1b.SetInfo(Info{Title: "SMask Doc"})
		doc1b.SetPDFA(PDFA1b)
		p1b := doc1b.AddPage()
		p1b.SetFont(font, 12)
		p1b.Text(72, 72, "Alpha image below")
		im1b, err := doc1b.AddImage(alphaImg)
		if err != nil {
			t.Fatal(err)
		}
		p1b.DrawImage(im1b, 72, 100, 64, 64)
		var tmp bytes.Buffer
		if _, err := doc1b.WriteTo(&tmp); err == nil {
			t.Fatal("expected WriteTo(PDFA1b) to reject image soft mask")
		}

		// Checking an existing file claiming PDFA1b with /SMask also flags it.
		doc := New()
		doc.CompressObjects = false
		doc.SetInfo(Info{Title: "SMask Doc"})
		doc.SetPDFA(PDFA2b)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "Alpha image below")
		im, err := doc.AddImage(alphaImg)
		if err != nil {
			t.Fatal(err)
		}
		p.DrawImage(im, 72, 100, 64, 64)
		pdfBytes := applyExtendedXMPAndVersion(t, doc, "1.4", pdfaExtendedXMP(PDFA1b))
		issues := checkPDFAExtended(NewReaderOrFail(t, pdfBytes), PDFA1b)
		found := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "transparency") && strings.Contains(iss.Detail, "/SMask") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected Image /SMask transparency violation, got %v", issues)
		}
	})
}

func TestPDFA4And4fAnd4eConformance(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	buildPDFA4Doc := func(level PDFAConformance, attachJSON bool) []byte {
		doc := New()
		doc.SetInfo(Info{Title: "PDF/A-4 Archival Record", Author: "Archivist"})
		if attachJSON && level == PDFA4 {
			// The writer refuses an attachment in plain PDF/A-4, so write the
			// file as 4f and claim plain PDF/A-4 in the XMP below: the checker
			// must catch it.
			doc.SetPDFA(PDFA4f)
		} else {
			doc.SetPDFA(level)
		}
		p := doc.AddPageSize(A4)
		p.SetFont(font, 12)
		p.Text(72, 96, "PDF/A-4 ISO 19005-4:2020 compliant page.")
		if attachJSON {
			if err := doc.AttachAssociatedFile(
				"report.json",
				"Structured OCR report",
				"application/json",
				"Data",
				[]byte(`{"ok":true}`),
			); err != nil {
				t.Fatalf("AttachAssociatedFile: %v", err)
			}
		}
		return applyExtendedXMPAndVersion(t, doc, "2.0", pdfaExtendedXMP(level))
	}

	t.Run("ValidPDFA4PlainPasses", func(t *testing.T) {
		pdfBytes := buildPDFA4Doc(PDFA4, false)
		r := NewReaderOrFail(t, pdfBytes)
		if issues := checkPDFAExtended(r, PDFA4); len(issues) != 0 {
			t.Fatalf("expected 0 issues for valid PDFA4, got: %v", issues)
		}
		runQPDFCheckIfAvailable(t, pdfBytes, "valid-pdfa4.pdf")
	})

	t.Run("ValidPDFA4fWithArbitraryAFPasses", func(t *testing.T) {
		pdfBytes := buildPDFA4Doc(PDFA4f, true)
		r := NewReaderOrFail(t, pdfBytes)
		if issues := checkPDFAExtended(r, PDFA4f); len(issues) != 0 {
			t.Fatalf("expected 0 issues for valid PDFA4f with JSON /AF, got: %v", issues)
		}
		runQPDFCheckIfAvailable(t, pdfBytes, "valid-pdfa4f.pdf")
	})

	t.Run("PlainPDFA4RejectsArbitraryJSONAttachment", func(t *testing.T) {
		pdfBytes := buildPDFA4Doc(PDFA4, true)
		issues := checkPDFAExtended(NewReaderOrFail(t, pdfBytes), PDFA4)
		found := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "plain PDF/A-4 forbids arbitrary") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected plain PDFA4 to reject application/json attachment, got %v", issues)
		}
	})

	t.Run("PDFA4RejectsPDF17Header", func(t *testing.T) {
		pdfBytes := patchPDFHeaderVersion(t, buildPDFA4Doc(PDFA4, false), "1.7")
		issues := checkPDFAExtended(NewReaderOrFail(t, pdfBytes), PDFA4)
		found := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "PDF 2.0") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected PDF 2.0 version violation, got %v", issues)
		}
	})

	t.Run("PDFA4RejectsMissingRevAndUnexpectedConformance", func(t *testing.T) {
		doc := New()
		doc.SetInfo(Info{Title: "Bad Rev"})
		doc.SetPDFA(PDFA4)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "Missing rev")
		// Wrong XMP: part=4 with conformance=B and no rev=2020.
		badExtra := "   <pdfaid:part xmlns:pdfaid=\"http://www.aiim.org/pdfa/ns/id/\">4</pdfaid:part>\n" +
			"   <pdfaid:conformance xmlns:pdfaid=\"http://www.aiim.org/pdfa/ns/id/\">B</pdfaid:conformance>\n"
		pdfBytes := applyExtendedXMPAndVersion(t, doc, "2.0", badExtra)
		issues := checkPDFAExtended(NewReaderOrFail(t, pdfBytes), PDFA4)
		hasRev, hasUnexpectedConf := false, false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "pdfaid:rev=2020") {
				hasRev = true
			}
			if strings.Contains(iss.Rule, "must not declare pdfaid:conformance") {
				hasUnexpectedConf = true
			}
		}
		if !hasRev || !hasUnexpectedConf {
			t.Fatalf("expected missing rev and unexpected conformance issues, got %v", issues)
		}
	})

	t.Run("PDFA4eAllows3DAnnotationWhilePDFA4RejectsIt", func(t *testing.T) {
		base4e := buildPDFA4Doc(PDFA4e, true)
		r := NewReaderOrFail(t, base4e)
		u := Update(r)
		annot3D := u.AddObject(Dict{
			"Type":    Name("Annot"),
			"Subtype": Name("3D"),
			"Rect":    Array{72.0, 500.0, 300.0, 700.0},
			"F":       int64(4), // Print (ISO 19005-4 §6.3.2)
		})
		if err := u.SetPageEntry(0, "Annots", Array{annot3D}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		pdf4eWith3D := buf.Bytes()
		if issues := checkPDFAExtended(NewReaderOrFail(t, pdf4eWith3D), PDFA4e); len(issues) != 0 {
			t.Fatalf("PDFA4e should accept 3D annotation, got %v", issues)
		}

		// Same 3D annotation under PDFA4f should be rejected.
		base4f := buildPDFA4Doc(PDFA4f, true)
		r4f := NewReaderOrFail(t, base4f)
		u4f := Update(r4f)
		a3d := u4f.AddObject(Dict{
			"Type":    Name("Annot"),
			"Subtype": Name("3D"),
			"Rect":    Array{72.0, 500.0, 300.0, 700.0},
			"F":       int64(4), // Print (ISO 19005-4 §6.3.2)
		})
		if err := u4f.SetPageEntry(0, "Annots", Array{a3d}); err != nil {
			t.Fatal(err)
		}
		var buf4f bytes.Buffer
		if _, err := u4f.WriteTo(&buf4f); err != nil {
			t.Fatal(err)
		}
		issues := checkPDFAExtended(NewReaderOrFail(t, buf4f.Bytes()), PDFA4f)
		found3D := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "3D") {
				found3D = true
			}
		}
		if !found3D {
			t.Fatalf("expected PDFA4f to reject 3D annotation, got %v", issues)
		}
	})

	t.Run("PDFA4RequiresToUnicodeOnAllFonts", func(t *testing.T) {
		base := buildPDFA4Doc(PDFA4, false)
		r := NewReaderOrFail(t, base)
		u := Update(r)
		badFont := u.AddObject(Dict{
			"Type": Name("Font"), "Subtype": Name("Type1"),
			"BaseFont": Name("ABCDEF+NoUnicode"),
			"Encoding": Dict{"Type": Name("Encoding"), "Differences": Array{int64(65), Name("A")}},
			"FontDescriptor": u.AddObject(Dict{
				"Type": Name("FontDescriptor"), "FontName": Name("ABCDEF+NoUnicode"),
				"FontFile3": u.AddObject(NewStream(Dict{}, []byte("x"))),
			}),
		})
		res, _ := r.InheritedPageValue(0, "Resources").(Dict)
		merged := res.Clone()
		fonts, _ := r.Resolve(merged["Font"]).(Dict)
		f2 := fonts.Clone()
		if f2 == nil {
			f2 = Dict{}
		}
		f2["Fbad"] = badFont
		merged["Font"] = f2
		if err := u.SetPageEntry(0, "Resources", merged); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		issues := checkPDFAExtended(NewReaderOrFail(t, buf.Bytes()), PDFA4)
		found := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "map its glyphs") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected PDFA4 ToUnicode violation, got %v", issues)
		}
	})
}

func TestPDFUA2XMPAndChecker(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	// Verify pdfua2XMP() produces well-formed XML with part=2 and rev=2024.
	pkt := xmpPacket(Info{Title: "Accessible PDF 2.0"}, time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC), pdfua2XMP())
	verifyXMLWellFormed(t, pkt)
	if got := xmpElementOrAttr(string(pkt), "pdfuaid:part"); got != "2" {
		t.Fatalf("pdfuaid:part = %q, want 2", got)
	}
	if got := xmpElementOrAttr(string(pkt), "pdfuaid:rev"); got != "2024" {
		t.Fatalf("pdfuaid:rev = %q, want 2024", got)
	}

	buildPDFUA2Doc := func(figureAlt, formulaAlt string) []byte {
		doc := New()
		doc.SetInfo(Info{Title: "ISO 14289-2 Accessible Report", Author: "Tester"})
		doc.docLang = "en-US"
		doc.SetPDFUA1(true)

		p := doc.AddPageSize(Letter)
		p.op("/H1 << /MCID 0 >> BDC")
		p.SetFont(font, 18)
		p.Text(72, 72, "Accessible PDF/UA-2 Heading")
		p.op("EMC")

		p.op("/Figure << /MCID 1 >> BDC")
		p.SetFillColor(RGB(32, 96, 180))
		p.Rect(72, 110, 160, 80, Fill)
		p.op("EMC")

		p.op("/Formula << /MCID 2 >> BDC")
		p.SetFont(font, 12)
		p.Text(72, 220, "E = mc^2")
		p.op("EMC")

		doc.structElems = append(doc.structElems,
			docStructElem{role: "H1", page: p, mcid: 0, actualText: "Accessible PDF/UA-2 Heading"},
			docStructElem{role: "Figure", page: p, mcid: 1, altText: figureAlt},
			docStructElem{role: "Formula", page: p, mcid: 2, altText: formulaAlt},
		)
		return applyExtendedXMPAndVersion(t, doc, "2.0", pdfua2XMP())
	}

	t.Run("ValidPDFUA2Passes", func(t *testing.T) {
		pdfBytes := buildPDFUA2Doc("Revenue bar chart", "Energy equals mass times speed of light squared")
		r := NewReaderOrFail(t, pdfBytes)
		if issues := CheckPDFUA2(r); len(issues) != 0 {
			t.Fatalf("expected 0 issues for valid PDF/UA-2, got: %v", issues)
		}
		if issues := r.CheckPDFUA2(); len(issues) != 0 {
			t.Fatalf("r.CheckPDFUA2() returned issues: %v", issues)
		}
		runQPDFCheckIfAvailable(t, pdfBytes, "valid-pdfua2.pdf")
	})

	t.Run("DualPDFA4AndPDFUA2PassesBoth", func(t *testing.T) {
		doc := New()
		doc.SetInfo(Info{Title: "Dual PDF/A-4 + PDF/UA-2", Author: "Tester"})
		doc.docLang = "en-US"
		doc.SetPDFA(PDFA4)
		doc.SetPDFUA1(true)
		p := doc.AddPageSize(A4)
		p.op("/P << /MCID 0 >> BDC")
		p.SetFont(font, 12)
		p.Text(72, 72, "Dual archival and accessible PDF 2.0.")
		p.op("EMC")
		doc.structElems = append(doc.structElems, docStructElem{role: "P", page: p, mcid: 0})

		pdfBytes := applyExtendedXMPAndVersion(t, doc, "2.0", pdfaExtendedXMP(PDFA4)+pdfua2XMP())
		r := NewReaderOrFail(t, pdfBytes)
		verifyXMLWellFormed(t, r.XMP().Raw)
		if issues := checkPDFAExtended(r, PDFA4); len(issues) != 0 {
			t.Errorf("checkPDFAExtended(PDFA4) issues: %v", issues)
		}
		if issues := CheckPDFUA2(r); len(issues) != 0 {
			t.Errorf("CheckPDFUA2 issues: %v", issues)
		}
	})

	t.Run("DetectsMissingAltOnFigureAndFormula", func(t *testing.T) {
		pdfBytes := buildPDFUA2Doc("", "")
		issues := CheckPDFUA2(NewReaderOrFail(t, pdfBytes))
		altIssues := 0
		for _, iss := range issues {
			if iss.Rule == "Alt" {
				altIssues++
			}
		}
		if altIssues != 2 {
			t.Fatalf("expected 2 Alt issues (Figure + Formula), got %d: %v", altIssues, issues)
		}
	})

	t.Run("DetectsPDF17AndPDFUA1XMPAndMissingCatalogEntries", func(t *testing.T) {
		doc := New()
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(72, 72, "Untagged PDF 1.4")
		issues := CheckPDFUA2(NewReaderOrFail(t, docBytes(t, doc)))
		wantRules := []string{"Version", "MarkInfo", "StructTreeRoot", "Lang", "ViewerPreferences", "XMP", "Title", "Tabs", "Font"}
		got := make(map[string]bool)
		for _, iss := range issues {
			got[iss.Rule] = true
		}
		for _, rule := range wantRules {
			if !got[rule] {
				t.Errorf("CheckPDFUA2 missed expected rule %q; got issues: %v", rule, issues)
			}
		}
	})

	t.Run("NilReaderHandledGracefully", func(t *testing.T) {
		if issues := CheckPDFUA2(nil); len(issues) == 0 {
			t.Fatal("expected issue for nil Reader")
		}
		if issues := checkPDFAExtended(nil, PDFA4); len(issues) == 0 {
			t.Fatal("expected issue for nil Reader")
		}
	})
}
