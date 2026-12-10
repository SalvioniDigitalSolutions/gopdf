package gopdf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

// w2eBuildRawPDF builds a minimal valid PDF 1.4 byte stream with exact xref
// offsets from a map of object numbers to raw object bodies.
func w2eBuildRawPDF(objs map[int]string, rootNum int) []byte {
	maxNum := 0
	for n := range objs {
		if n > maxNum {
			maxNum = n
		}
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, maxNum+1)
	for i := 1; i <= maxNum; i++ {
		body, ok := objs[i]
		if !ok {
			continue
		}
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i, body)
	}
	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", maxNum+1)
	for i := 1; i <= maxNum; i++ {
		if offsets[i] == 0 {
			buf.WriteString("0000000000 65535 f \n")
		} else {
			fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
		}
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R /ID [<0123456789ABCDEF> <0123456789ABCDEF>] >>\nstartxref\n%d\n%%%%EOF\n",
		maxNum+1, rootNum, xrefOff)
	return buf.Bytes()
}

// --- Finding [106]: BeginTag and BeginArtifact PDF name escaping ---

func TestAudit106_BeginTagAndBeginArtifactNameEscaping(t *testing.T) {
	doc := New()
	doc.Compress = false
	doc.EnableTagging("en-US")
	doc.SetRoleMap(map[string]string{
		"My Section":        "Sect",
		"Note(1)/A#B<C>[D]": "P",
	})
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)

	p.BeginArtifact("Running Header")
	p.Text(72, 36, "Page Header Artifact")
	p.EndArtifact()

	p.BeginArtifact("Footer(2)/#X")
	p.Text(72, 760, "Page Footer Artifact")
	p.EndArtifact()

	p.BeginTag("My Section", TagOptions{})
	p.BeginTag("Note(1)/A#B<C>[D]", TagOptions{})
	p.Text(72, 100, "Tagged body inside escaped custom roles.")
	p.EndTag()
	p.EndTag()

	raw := docBytes(t, doc)
	checkWithQPDF(t, raw, "")

	// Verify content stream uses PDF #XX name escaping rather than raw spaces/delimiters.
	if !bytes.Contains(raw, []byte("/My#20Section <</MCID 0>> BDC")) {
		t.Errorf("content stream missing escaped BeginTag role /My#20Section")
	}
	if !bytes.Contains(raw, []byte("/Note#281#29#2FA#23B#3CC#3E#5BD#5D <</MCID 1>> BDC")) {
		t.Errorf("content stream missing escaped BeginTag delimiter role")
	}
	if !bytes.Contains(raw, []byte("/Artifact <</Type /Running#20Header>> BDC")) {
		t.Errorf("content stream missing escaped BeginArtifact /Running#20Header")
	}
	if !bytes.Contains(raw, []byte("/Artifact <</Type /Footer#282#29#2F#23X>> BDC")) {
		t.Errorf("content stream missing escaped BeginArtifact delimiter kind")
	}

	r := NewReaderOrFail(t, raw)
	tree := r.Structure()
	if len(tree) != 1 || len(tree[0].Children) != 1 {
		t.Fatalf("unexpected structure tree: %+v", tree)
	}
	sect := tree[0].Children[0]
	if sect.Type != "My Section" || sect.Role != "Sect" {
		t.Errorf("sect = (Type=%q Role=%q), want (My Section, Sect)", sect.Type, sect.Role)
	}
	if len(sect.Children) != 1 || sect.Children[0].Type != "Note(1)/A#B<C>[D]" || sect.Children[0].Role != "P" {
		t.Errorf("child = %+v, want Note(1)/A#B<C>[D] -> P", sect.Children)
	}
	gotText := r.StructText()
	if !strings.Contains(gotText, "Tagged body inside escaped custom roles.") {
		t.Errorf("StructText() = %q, missing tagged body", gotText)
	}
	if strings.Contains(gotText, "Artifact") {
		t.Errorf("StructText() unexpectedly included artifact text: %q", gotText)
	}
}

// --- Findings [167] & [168]: CheckPDFA CID bounds panic & parsePDFCIDWidths signed overflow ---

func TestAudit167_168_PDFACIDBoundsAndOverflow(t *testing.T) {
	ttfBytes, err := os.ReadFile(testFontPath(t))
	if err != nil {
		t.Fatalf("read test font: %v", err)
	}

	// Build a valid minimal PDF containing a Type0/CIDFontType2 font with an
	// embedded TTF in /FontFile2, a /CIDToGIDMap stream, and caller-supplied /W.
	buildCIDFontPDF := func(wArray string, ctg []byte) []byte {
		objs := map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 9 0 R >>",
			4: "<< /Type /Font /Subtype /Type0 /BaseFont /TestFont /Encoding /Identity-H /DescendantFonts [5 0 R] >>",
			5: fmt.Sprintf("<< /Type /Font /Subtype /CIDFontType2 /BaseFont /TestFont /CIDSystemInfo << /Registry (Adobe) /Ordering (Identity) /Supplement 0 >> /FontDescriptor 6 0 R /CIDToGIDMap 8 0 R /W %s >>", wArray),
			6: "<< /Type /FontDescriptor /FontName /TestFont /Flags 4 /FontBBox [0 0 1000 1000] /ItalicAngle 0 /Ascent 800 /Descent -200 /CapHeight 700 /StemV 80 /FontFile2 7 0 R >>",
			7: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(ttfBytes), string(ttfBytes)),
			8: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(ctg), string(ctg)),
			9: "<< /Length 0 >>\nstream\n\nendstream",
		}
		return w2eBuildRawPDF(objs, 1)
	}

	ctg2 := make([]byte, 4)
	binary.BigEndian.PutUint16(ctg2[0:2], 0)
	binary.BigEndian.PutUint16(ctg2[2:4], 1)

	cases := []struct {
		name string
		w    string
		ctg  []byte
	}{
		// [167] Negative CID in list form.
		{name: "negative_cid_list", w: "[-1 [500]]", ctg: ctg2},
		// [167] Overflowing CID (math.MaxInt64/2 + 1) whose cid*2+1 wraps negative.
		{name: "overflow_cid_list", w: "[4611686018427387904 [500]]", ctg: ctg2},
		// [167] Odd-length 1-byte /CIDToGIDMap stream (cid=0 must not slice [0:2]).
		{name: "odd_1byte_ctg", w: "[0 [500]]", ctg: []byte{0x00}},
		// [167] Large out-of-range CID > 65535.
		{name: "cid_above_65535", w: "[100000 [500]]", ctg: ctg2},
		// [168] Signed int64 subtraction overflow: cEnd - cStart wraps negative (< 65536).
		{name: "signed_range_overflow", w: "[-5000000000000000000 5000000000000000000 500]", ctg: ctg2},
		// [168] Extreme MinInt64..MaxInt64 range.
		{name: "extreme_int64_range", w: "[-9223372036854775808 9223372036854775807 500]", ctg: ctg2},
		// [168] Negative start to valid end range.
		{name: "negative_to_positive_range", w: "[-10 10 500]", ctg: ctg2},
		// [168] Repeated full-range triples (must cap work cleanly).
		{name: "repeated_full_ranges", w: "[" + strings.Repeat("0 65535 500 ", 200) + "]", ctg: ctg2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := buildCIDFontPDF(tc.w, tc.ctg)
			r := NewReaderOrFail(t, raw)
			// Must return cleanly without panicking, hanging, or OOMing.
			_ = r.CheckPDFA(PDFA2b)
		})
	}

	// Verify valid entries AFTER an invalid/out-of-range entry are still parsed and checked.
	t.Run("valid_entry_after_invalid_still_checked", func(t *testing.T) {
		raw := buildCIDFontPDF("[-5 [500] -5000000000000000000 5000000000000000000 500 0 [9999]]", ctg2)
		r := NewReaderOrFail(t, raw)
		issues := r.CheckPDFA(PDFA2b)
		foundMismatch := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "font widths must match") {
				foundMismatch = true
			}
		}
		if !foundMismatch {
			t.Errorf("expected width mismatch for valid CID 0 after skipped invalid entries; issues=%+v", issues)
		}
	})

	// White-box amd64 NaN/Inf safety test on parsePDFCIDWidths & parseBoundedInt.
	t.Run("nan_inf_guards", func(t *testing.T) {
		r := &Reader{}
		arr := Array{
			math.NaN(), Array{500.0},
			math.Inf(1), math.Inf(-1), 500.0,
			int64(0), Array{math.NaN(), math.Inf(1), 600.0},
		}
		got := parsePDFCIDWidths(r, arr)
		if len(got) != 1 || got[2] != 600.0 {
			t.Errorf("parsePDFCIDWidths(NaN/Inf) = %+v, want map[2:600]", got)
		}
		if _, ok, isNum := parseBoundedInt(math.NaN(), 0, 65535); ok || !isNum {
			t.Errorf("parseBoundedInt(NaN) = (_, %v, %v), want (_, false, true)", ok, isNum)
		}
		if _, ok, isNum := parseBoundedInt(math.Inf(1), 0, 65535); ok || !isNum {
			t.Errorf("parseBoundedInt(+Inf) = (_, %v, %v), want (_, false, true)", ok, isNum)
		}
	})
}

// --- Finding [169]: Cycle & DAG protection on indirect /K arrays in structReader.readK ---

func TestAudit169_StructReadKIndirectArrayCycleAndDAG(t *testing.T) {
	t.Run("self_referencing_indirect_K_array", func(t *testing.T) {
		raw := w2eBuildRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /StructTreeRoot 4 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 6 0 R >>",
			4: "<< /Type /StructTreeRoot /K 5 0 R >>",
			5: "[5 0 R 5 0 R]",
			6: "<< /Length 0 >>\nstream\n\nendstream",
		}, 1)
		r := NewReaderOrFail(t, raw)
		if nodes := r.Structure(); len(nodes) != 0 {
			t.Errorf("Structure() on cyclic empty array = %d nodes, want 0", len(nodes))
		}
		_ = r.StructText()
		_ = r.StructOutline()
		_ = r.StructByID("nonexistent")
		_ = r.CheckPDFUA()
		_ = r.CheckPDFUALevel(PDFUA1)
	})

	t.Run("exponential_DAG_of_indirect_K_arrays", func(t *testing.T) {
		objs := map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /StructTreeRoot 4 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 5 0 R >>",
			4: "<< /Type /StructTreeRoot /K 10 0 R >>",
			5: "<< /Length 0 >>\nstream\n\nendstream",
		}
		// 40-deep binary DAG of indirect arrays: 2^40 paths without visited tracking!
		for i := 10; i < 50; i++ {
			objs[i] = fmt.Sprintf("[%d 0 R %d 0 R]", i+1, i+1)
		}
		// Direct StructElem dict at the leaf so dict-only cycle checks cannot stop it.
		objs[50] = "[<< /Type /StructElem /S /P /ActualText (leaf) >>]"

		r := NewReaderOrFail(t, w2eBuildRawPDF(objs, 1))
		nodes := r.Structure()
		if len(nodes) != 1 || nodes[0].ActualText != "leaf" {
			t.Errorf("DAG Structure() = %+v, want single leaf node", nodes)
		}
		if got := r.StructText(); got != "leaf" {
			t.Errorf("DAG StructText() = %q, want \"leaf\"", got)
		}
	})

	t.Run("cyclic_IDTree_does_not_hang", func(t *testing.T) {
		raw := w2eBuildRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /StructTreeRoot 4 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 6 0 R >>",
			4: "<< /Type /StructTreeRoot /IDTree 5 0 R /K 7 0 R >>",
			5: "<< /Kids [5 0 R 5 0 R] >>",
			6: "<< /Length 0 >>\nstream\n\nendstream",
			7: "<< /Type /StructElem /S /P /ID (ok) >>",
		}, 1)
		r := NewReaderOrFail(t, raw)
		if got := r.StructByID("missing"); got != nil {
			t.Errorf("StructByID(missing) = %+v, want nil", got)
		}
		if got := r.StructByID("ok"); got == nil || got.ID != "ok" {
			t.Errorf("StructByID(ok) fallback = %+v, want ok", got)
		}
	})
}

// --- Finding [170]: Cycle & DAG protection in Reader.DParts ---

func TestAudit170_DPartsCycleAndDAGProtection(t *testing.T) {
	t.Run("self_referencing_DPart_dict", func(t *testing.T) {
		raw := w2eBuildRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /DPartRoot 4 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
			4: "<< /Type /DPartRoot /DPartRootNode 5 0 R >>",
			5: "<< /Type /DPart /DParts [6 0 R] >>",
			6: "<< /Type /DPart /DPM << /Name (loop) >> /DParts [6 0 R 6 0 R 5 0 R] >>",
		}, 1)
		r := NewReaderOrFail(t, raw)
		dps := r.DParts()
		if len(dps) != 1 || dps[0].Metadata["Name"] != "loop" || len(dps[0].Children) != 0 {
			t.Errorf("DParts() = %+v, want 1 node with 0 children", dps)
		}
	})

	t.Run("exponential_DAG_of_DParts", func(t *testing.T) {
		objs := map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /DPartRoot 4 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
			4: "<< /Type /DPartRoot /DPartRootNode 5 0 R >>",
			5: "<< /Type /DPart /DParts [10 0 R] >>",
		}
		// 32-level binary DAG: 2^32 nodes without visited tracking!
		for i := 10; i < 42; i++ {
			objs[i] = fmt.Sprintf("<< /Type /DPart /DParts [%d 0 R %d 0 R] >>", i+1, i+1)
		}
		objs[42] = "<< /Type /DPart /Start 3 0 R /End 3 0 R /DPM << /Leaf (yes) >> >>"

		r := NewReaderOrFail(t, w2eBuildRawPDF(objs, 1))
		dps := r.DParts()
		// Count total returned nodes; must be linear (33), not exponential.
		var count func([]DPart) int
		count = func(list []DPart) int {
			n := 0
			for _, d := range list {
				n += 1 + count(d.Children)
			}
			return n
		}
		if got := count(dps); got != 33 {
			t.Errorf("DAG DParts total nodes = %d, want 33", got)
		}
	})

	t.Run("indirect_DParts_array_cycle", func(t *testing.T) {
		raw := w2eBuildRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /DPartRoot 4 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
			4: "<< /Type /DPartRoot /DPartRootNode 5 0 R >>",
			5: "<< /Type /DPart /DParts 6 0 R >>",
			6: "[<< /Type /DPart /DParts 6 0 R >> << /Type /DPart /DParts 6 0 R >>]",
		}, 1)
		r := NewReaderOrFail(t, raw)
		dps := r.DParts()
		if len(dps) != 2 || len(dps[0].Children) != 0 || len(dps[1].Children) != 0 {
			t.Errorf("indirect array cycle DParts() = %+v, want 2 leaf nodes", dps)
		}
	})
}

// --- Finding [171]: StructText linear concat, 8 MiB output cap, and Form XObject fallback cache ---

func TestAudit171_StructTextOutputCapAndFormFallbackCache(t *testing.T) {
	t.Run("repeated_MCID_capped_at_maxExtractedText_and_UTF8_valid", func(t *testing.T) {
		// One page with a single MCID 0 containing ~4 KiB of text (including multi-byte UTF-8).
		chunk := strings.Repeat("Abcd", 1024) // 4096 bytes
		content := fmt.Sprintf("/P <</MCID 0>> BDC BT /F1 12 Tf 72 700 Td (%s) Tj ET EMC", chunk)
		// Repeat MCID 0 3000 times (> 12 MiB > maxExtractedText 8 MiB).
		var kBuf strings.Builder
		kBuf.WriteByte('[')
		for i := 0; i < 3000; i++ {
			if i > 0 {
				kBuf.WriteByte(' ')
			}
			kBuf.WriteByte('0')
		}
		kBuf.WriteByte(']')

		raw := w2eBuildRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /StructTreeRoot 6 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
			5: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
			6: "<< /Type /StructTreeRoot /K 7 0 R >>",
			7: fmt.Sprintf("<< /Type /StructElem /S /P /Pg 3 0 R /K %s >>", kBuf.String()),
		}, 1)

		r := NewReaderOrFail(t, raw)
		txt := r.StructText()
		if len(txt) == 0 {
			t.Fatal("StructText() returned empty string")
		}
		if len(txt) > maxExtractedText {
			t.Errorf("StructText() bypassed cap: len=%d > maxExtractedText=%d", len(txt), maxExtractedText)
		}
		if !utf8.ValidString(txt) {
			t.Error("StructText() truncated output is not valid UTF-8")
		}
	})

	t.Run("repeated_ActualText_capped_at_maxExtractedText", func(t *testing.T) {
		// Multi-byte UTF-8 ActualText repeated across many StructElems (> 8 MiB).
		unit := strings.Repeat("é", 2048) // 4096 UTF-8 bytes
		doc := New()
		doc.EnableTagging("fr")
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		for i := 0; i < 2200; i++ {
			doc.AddStructContainer("P", TagOptions{ActualText: unit})
		}
		r := NewReaderOrFail(t, docBytes(t, doc))
		txt := r.StructText()
		if len(txt) == 0 || len(txt) > maxExtractedText {
			t.Errorf("StructText() len = %d, want in (0, %d]", len(txt), maxExtractedText)
		}
		if !utf8.ValidString(txt) {
			t.Error("StructText() ActualText truncation broke UTF-8 boundary")
		}
	})

	t.Run("form_xobject_fallback_cached_across_many_MCRs", func(t *testing.T) {
		// Form XObject (obj 6) with MCID 0 text "FormTag", referenced by 1000 /MCR
		// entries that omit /Pg so StructText hits the Form XObject fallback path.
		formStream := "/P <</MCID 0>> BDC BT /F1 12 Tf 10 10 Td (FormTag) Tj ET EMC"
		var kBuf strings.Builder
		kBuf.WriteByte('[')
		for i := 0; i < 1000; i++ {
			if i > 0 {
				kBuf.WriteByte(' ')
			}
			kBuf.WriteString("<< /Type /MCR /Stm 6 0 R /MCID 0 >>")
		}
		kBuf.WriteByte(']')

		raw := w2eBuildRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /StructTreeRoot 7 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 5 0 R >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
			5: "<< /Length 0 >>\nstream\n\nendstream",
			6: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 100 100] /Resources << /Font << /F1 4 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(formStream), formStream),
			7: "<< /Type /StructTreeRoot /K 8 0 R >>",
			8: fmt.Sprintf("<< /Type /StructElem /S /P /K %s >>", kBuf.String()),
		}, 1)

		r := NewReaderOrFail(t, raw)
		txt := r.StructText()
		want := strings.TrimSpace(strings.Repeat("FormTag ", 1000))
		if txt != want {
			t.Errorf("StructText() form fallback len=%d, want len=%d", len(txt), len(want))
		}
	})

	t.Run("struct_outline_bounded", func(t *testing.T) {
		chunk := strings.Repeat("H", 4096)
		content := fmt.Sprintf("/H1 <</MCID 0>> BDC BT /F1 12 Tf 72 700 Td (%s) Tj ET EMC", chunk)
		var kBuf strings.Builder
		kBuf.WriteByte('[')
		for i := 0; i < 2500; i++ {
			if i > 0 {
				kBuf.WriteByte(' ')
			}
			kBuf.WriteByte('0')
		}
		kBuf.WriteByte(']')
		raw := w2eBuildRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /StructTreeRoot 6 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
			5: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
			6: "<< /Type /StructTreeRoot /K 7 0 R >>",
			7: fmt.Sprintf("<< /Type /StructElem /S /H1 /Pg 3 0 R /K %s >>", kBuf.String()),
		}, 1)
		r := NewReaderOrFail(t, raw)
		outline := r.StructOutline()
		if len(outline) != 1 || len(outline[0].Text) == 0 || len(outline[0].Text) > maxExtractedText {
			t.Errorf("StructOutline() heading text len = %d, want in (0, %d]", len(outline[0].Text), maxExtractedText)
		}
	})
}

// --- Finding [172]: Associated files and encrypted wrapper Filespec preparation ---

func TestAudit172_AssociatedFilesAndEncryptedWrapperPrep(t *testing.T) {
	inner := New()
	ip := inner.AddPage()
	ip.SetFont(Helvetica, 12)
	ip.Text(72, 72, "Confidential Payload")
	inner.Encrypt("pass123", "owner123", AllowPrint, AES256)
	innerBytes := docBytes(t, inner)

	// Non-ASCII payload filename to verify /Collection /D matches Filespec /F and /UF byte-for-byte.
	payloadName := "contrat-été.pdf"
	wrapper, err := NewEncryptedWrapper("Wrapper cover text", EncryptedPayloadInfo{
		FileName:    payloadName,
		Subtype:     "Adobe.PPKLite",
		Version:     "2.0",
		Description: "Encrypted contract",
		Data:        innerBytes,
	})
	if err != nil {
		t.Fatalf("NewEncryptedWrapper: %v", err)
	}

	// Calling SetEncryptedPayloadWrapper a second time must replace the earlier
	// payload entry rather than leaving a stale duplicate mismatched with /Collection /D.
	if err := wrapper.SetEncryptedPayloadWrapper(EncryptedPayloadInfo{
		FileName:    payloadName,
		Subtype:     "Adobe.PPKLite",
		Version:     "2.1",
		Description: "Updated encrypted contract",
		Data:        innerBytes,
	}); err != nil {
		t.Fatalf("second SetEncryptedPayloadWrapper: %v", err)
	}
	if len(wrapper.associatedFiles) != 1 {
		t.Fatalf("associatedFiles len = %d, want 1 after replacement", len(wrapper.associatedFiles))
	}

	// Verify buildAFSpecs produces indirect Filespec refs matching Collection /D byte-for-byte.
	probe := New()
	probe.AttachAssociated("plain.txt", []byte("hi"), "text/plain", "", "desc")
	if err := probe.SetEncryptedPayloadWrapper(EncryptedPayloadInfo{
		FileName: payloadName,
		Subtype:  "Adobe.PPKLite",
		Version:  "2.1",
		Data:     innerBytes,
	}); err != nil {
		t.Fatalf("probe SetEncryptedPayloadWrapper: %v", err)
	}
	refs := probe.buildAFSpecs(probe.associatedFiles)
	if len(refs) != 2 {
		t.Fatalf("buildAFSpecs len = %d, want 2", len(refs))
	}
	spec0, ok := probe.raw[refs[0]].(Dict)
	if !ok || spec0["AFRelationship"] != Name(AFUnspecified) {
		t.Errorf("first Filespec = %+v, want AFRelationship=/Unspecified", spec0)
	}
	spec1, ok := probe.raw[refs[1]].(Dict)
	if !ok {
		t.Fatalf("second Filespec is not Dict: %T", probe.raw[refs[1]])
	}
	colDict := probe.collection.toDict()
	if spec1["Type"] != Name("Filespec") || spec1["AFRelationship"] != Name(AFEncryptedPayload) {
		t.Errorf("encrypted Filespec metadata mismatch: %+v", spec1)
	}
	ufBytes, okUF := spec1["UF"].(String)
	fBytes, okF := spec1["F"].(String)
	dBytes, okD := colDict["D"].(String)
	if !okUF || !okF || !okD || !bytes.Equal(ufBytes, dBytes) || !bytes.Equal(fBytes, dBytes) {
		t.Errorf("Filespec /UF (%x) and /F (%x) must match /Collection /D (%x)", ufBytes, fBytes, dBytes)
	}

	// End-to-end round-trip check.
	r := NewReaderOrFail(t, docBytes(t, wrapper))
	col := r.Collection()
	if col == nil || col.View != "H" || col.InitialDoc != payloadName {
		t.Errorf("Collection = %+v, want View=H InitialDoc=%q", col, payloadName)
	}
	ep, err := r.EncryptedPayload()
	if err != nil || ep == nil || ep.FileName != payloadName || ep.Version != "2.1" {
		t.Fatalf("EncryptedPayload = (%+v, %v)", ep, err)
	}
	rInner, err := r.OpenEncryptedPayload("pass123")
	if err != nil {
		t.Fatalf("OpenEncryptedPayload: %v", err)
	}
	if txt, err := rInner.PageText(0); err != nil || !strings.Contains(txt, "Confidential Payload") {
		t.Errorf("decrypted payload text = %q, err=%v", txt, err)
	}
}

// --- Finding [173]: Updater AttachXObjectAssociatedFile / AttachAnnotationAssociatedFile stale reads ---

func TestAudit173_UpdaterAssociatedFilePreservesMultipleAndPriorEdits(t *testing.T) {
	t.Run("multiple_XObject_and_indirect_Annot_AFs_preserved", func(t *testing.T) {
		doc := New()
		doc.SetPDF20()
		p := doc.AddPage()
		img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
		imgID, err := doc.AddImage(img)
		if err != nil {
			t.Fatal(err)
		}
		p.DrawImage(imgID, 72, 72, 20, 20)
		p.AddNote(72, 120, "Note 1", NoteOptions{})

		r0 := NewReaderOrFail(t, docBytes(t, doc))
		imgs, err := r0.PageImages(0)
		if err != nil || len(imgs) == 0 {
			t.Fatalf("PageImages: %v", err)
		}
		imgName := string(imgs[0].Name)

		u := Update(r0)
		// Attach TWO associated files to the SAME XObject in one Updater.
		if err := u.AttachXObjectAssociatedFile(0, imgName, AssociatedFileSpec{
			Name: "xo1.txt", Data: []byte("first-xo"), MIMEType: "text/plain", Relationship: AFSource,
		}); err != nil {
			t.Fatalf("first AttachXObjectAssociatedFile: %v", err)
		}
		if err := u.AttachXObjectAssociatedFile(0, imgName, AssociatedFileSpec{
			Name: "xo2.txt", Data: []byte("second-xo"), MIMEType: "text/plain", Relationship: AFSupplement,
		}); err != nil {
			t.Fatalf("second AttachXObjectAssociatedFile: %v", err)
		}
		// Attach TWO associated files to the SAME indirect annotation in one Updater.
		if err := u.AttachAnnotationAssociatedFile(0, 0, AssociatedFileSpec{
			Name: "an1.txt", Data: []byte("first-an"), MIMEType: "text/plain", Relationship: AFData,
		}); err != nil {
			t.Fatalf("first AttachAnnotationAssociatedFile: %v", err)
		}
		if err := u.AttachAnnotationAssociatedFile(0, 0, AssociatedFileSpec{
			Name: "an2.txt", Data: []byte("second-an"), MIMEType: "text/plain", Relationship: AFAlternative,
		}); err != nil {
			t.Fatalf("second AttachAnnotationAssociatedFile: %v", err)
		}

		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatalf("u.WriteTo: %v", err)
		}
		checkWithQPDF(t, out.Bytes(), "")
		r1 := NewReaderOrFail(t, out.Bytes())

		xoAF, err := r1.XObjectAssociatedFiles(0, imgName)
		if err != nil || len(xoAF) != 2 || xoAF[0].Name != "xo1.txt" || xoAF[1].Name != "xo2.txt" {
			t.Fatalf("XObjectAssociatedFiles = %+v, err=%v; want [xo1.txt, xo2.txt]", xoAF, err)
		}
		annots, err := r1.Annotations(0)
		if err != nil || len(annots) != 1 || len(annots[0].AssociatedFiles) != 2 ||
			annots[0].AssociatedFiles[0].Name != "an1.txt" || annots[0].AssociatedFiles[1].Name != "an2.txt" {
			t.Fatalf("Annotation AssociatedFiles = %+v, err=%v; want [an1.txt, an2.txt]", annots, err)
		}
	})

	t.Run("direct_annots_same_and_distinct_preserved_and_no_orphan_on_error", func(t *testing.T) {
		raw := w2eBuildRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Annots [ " +
				"<< /Type /Annot /Subtype /Text /Rect [10 10 30 30] /Contents (Direct0) >> " +
				"<< /Type /Annot /Subtype /Text /Rect [40 10 60 30] /Contents (Direct1) >> " +
				"42 " + // non-dict invalid annotation entry
				"] >>",
		}, 1)
		r0 := NewReaderOrFail(t, raw)
		u := Update(r0)

		// Verify error on invalid annotation (index 2) allocates zero objects.
		nextBefore := u.nextID
		changedBefore := len(u.changed)
		if err := u.AttachAnnotationAssociatedFile(0, 2, AssociatedFileSpec{
			Name: "orphan.txt", Data: []byte("leak"),
		}); err == nil {
			t.Fatal("expected error attaching to non-dict annotation")
		}
		if u.nextID != nextBefore || len(u.changed) != changedBefore {
			t.Errorf("error path leaked objects: nextID %d->%d, changed %d->%d",
				nextBefore, u.nextID, changedBefore, len(u.changed))
		}

		// Attach twice to direct annot 0 AND once to direct annot 1 in the same Updater.
		if err := u.AttachAnnotationAssociatedFile(0, 0, AssociatedFileSpec{
			Name: "d0a.txt", Data: []byte("a"), Relationship: AFSource,
		}); err != nil {
			t.Fatalf("direct[0] first: %v", err)
		}
		if err := u.AttachAnnotationAssociatedFile(0, 0, AssociatedFileSpec{
			Name: "d0b.txt", Data: []byte("b"), Relationship: AFSupplement,
		}); err != nil {
			t.Fatalf("direct[0] second: %v", err)
		}
		if err := u.AttachAnnotationAssociatedFile(0, 1, AssociatedFileSpec{
			Name: "d1.txt", Data: []byte("c"), Relationship: AFData,
		}); err != nil {
			t.Fatalf("direct[1]: %v", err)
		}

		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatalf("u.WriteTo: %v", err)
		}
		r1 := NewReaderOrFail(t, out.Bytes())
		annots, err := r1.Annotations(0)
		if err != nil || len(annots) != 2 {
			t.Fatalf("Annotations = %+v, err=%v", annots, err)
		}
		if len(annots[0].AssociatedFiles) != 2 ||
			annots[0].AssociatedFiles[0].Name != "d0a.txt" ||
			annots[0].AssociatedFiles[1].Name != "d0b.txt" {
			t.Errorf("direct annot 0 AF = %+v, want [d0a.txt, d0b.txt]", annots[0].AssociatedFiles)
		}
		if len(annots[1].AssociatedFiles) != 1 || annots[1].AssociatedFiles[0].Name != "d1.txt" {
			t.Errorf("direct annot 1 AF = %+v, want [d1.txt]", annots[1].AssociatedFiles)
		}
	})

	t.Run("form_xobject_text_edit_and_AF_both_preserved", func(t *testing.T) {
		formStm := "BT /F1 12 Tf 10 10 Td (OldForm) Tj ET"
		pageStm := "/Fm1 Do"
		raw := w2eBuildRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << /XObject << /Fm1 5 0 R >> >> /Contents 6 0 R >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
			5: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 100 100] /Resources << /Font << /F1 4 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(formStm), formStm),
			6: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(pageStm), pageStm),
		}, 1)

		r0 := NewReaderOrFail(t, raw)
		u := Update(r0)
		up, err := u.Page(0)
		if err != nil {
			t.Fatalf("u.Page(0): %v", err)
		}
		if n, err := up.ReplaceText("OldForm", "NewForm"); err != nil || n != 1 {
			t.Fatalf("ReplaceText = (%d, %v)", n, err)
		}
		if err := u.AttachXObjectAssociatedFile(0, "Fm1", AssociatedFileSpec{
			Name: "form.json", Data: []byte(`{"ok":true}`), MIMEType: "application/json", Relationship: AFData,
		}); err != nil {
			t.Fatalf("AttachXObjectAssociatedFile: %v", err)
		}

		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatalf("u.WriteTo: %v", err)
		}
		r1 := NewReaderOrFail(t, out.Bytes())
		txt, err := r1.PageText(0)
		if err != nil || !strings.Contains(txt, "NewForm") {
			t.Errorf("PageText after Form edit + AF = %q, err=%v", txt, err)
		}
		af, err := r1.XObjectAssociatedFiles(0, "Fm1")
		if err != nil || len(af) != 1 || af[0].Name != "form.json" {
			t.Errorf("XObjectAssociatedFiles = %+v, err=%v", af, err)
		}
	})
}

// --- Finding [174]: CheckPDFA permits /URI hyperlinks & level-aware SetOCGState/GoTo3DView ---

func TestAudit174_CheckPDFAPermitsURIAndLevelAwareActions(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	// Normal PDF/A document with clickable LinkURL must pass across all parts.
	for _, level := range []PDFAConformance{PDFA1b, PDFA2b, PDFA3b, PDFA4} {
		doc := New()
		doc.SetPDFA(level)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 100, "Visit Example")
		p.LinkURL(72, 90, 100, 16, "https://example.org/docs")
		r := NewReaderOrFail(t, docBytes(t, doc))
		if issues := r.CheckPDFA(level); len(issues) != 0 {
			t.Errorf("CheckPDFA(%s) falsely rejected valid /URI link: %+v", level, issues)
		}
	}

	// Level-aware action checks: SetOCGState forbidden in PDF/A-1/2/3 (ISO 19005-2/-3
	// §6.6.1 list it as not permitted), permitted in PDF/A-4;
	// GoTo3DView forbidden outside PDF/A-4e, permitted in PDF/A-4e.
	buildActionPDF := func(level PDFAConformance, action Dict) *Reader {
		doc := New()
		doc.SetPDFA(level)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 100, "Action test")
		r0 := NewReaderOrFail(t, docBytes(t, doc))
		u := Update(r0)
		annot := u.AddObject(Dict{
			"Type":    Name("Annot"),
			"Subtype": Name("Link"),
			"Rect":    Array{72.0, 680.0, 150.0, 700.0},
			"A":       action,
		})
		if err := u.SetPageEntry(0, "Annots", Array{annot}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		return NewReaderOrFail(t, buf.Bytes())
	}

	hasActionIssue := func(issues []PDFAIssue) bool {
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "forbidden annotation action") {
				return true
			}
		}
		return false
	}

	ocgAct := Dict{"S": Name("SetOCGState"), "State": Array{Name("ON")}}
	if !hasActionIssue(buildActionPDF(PDFA1b, ocgAct).CheckPDFA(PDFA1b)) {
		t.Error("expected CheckPDFA(PDFA1b) to forbid /SetOCGState")
	}
	if !hasActionIssue(buildActionPDF(PDFA2b, ocgAct).CheckPDFA(PDFA2b)) {
		t.Error("expected CheckPDFA(PDFA2b) to forbid /SetOCGState")
	}
	if issues := buildActionPDF(PDFA4, ocgAct).CheckPDFA(PDFA4); hasActionIssue(issues) {
		t.Errorf("expected CheckPDFA(PDFA4) to permit /SetOCGState, got %+v", issues)
	}

	view3DAct := Dict{"S": Name("GoTo3DView")}
	if !hasActionIssue(buildActionPDF(PDFA2b, view3DAct).CheckPDFA(PDFA2b)) {
		t.Error("expected CheckPDFA(PDFA2b) to forbid /GoTo3DView")
	}
	if !hasActionIssue(buildActionPDF(PDFA4, view3DAct).CheckPDFA(PDFA4)) {
		t.Error("expected CheckPDFA(PDFA4) to forbid /GoTo3DView")
	}
	if issues := buildActionPDF(PDFA4e, view3DAct).CheckPDFA(PDFA4e); hasActionIssue(issues) {
		t.Errorf("expected CheckPDFA(PDFA4e) to permit /GoTo3DView, got %+v", issues)
	}

	// Launch must remain forbidden across all levels.
	launchAct := Dict{"S": Name("Launch"), "F": String("cmd.exe")}
	if !hasActionIssue(buildActionPDF(PDFA4e, launchAct).CheckPDFA(PDFA4e)) {
		t.Error("expected CheckPDFA(PDFA4e) to forbid /Launch")
	}
}

// --- Finding [175]: CheckPDFA strict XMP pdfaid:part / conformance validation ---

func TestAudit175_CheckPDFAStrictXMPIdentification(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	buildWithCustomXMP := func(baseLevel PDFAConformance, tagged bool, xmpBody string) *Reader {
		doc := New()
		doc.SetPDFA(baseLevel)
		if tagged {
			doc.EnableTagging("en")
		}
		p := doc.AddPage()
		p.SetFont(font, 12)
		if tagged {
			p.BeginTag("P", TagOptions{})
			p.Text(72, 100, "Tagged")
			p.EndTag()
		} else {
			p.Text(72, 100, "Body")
		}
		r0 := NewReaderOrFail(t, docBytes(t, doc))
		u := Update(r0)
		metaRef := u.AddObject(NewStream(Dict{
			"Type":    Name("Metadata"),
			"Subtype": Name("XML"),
		}, []byte(xmpBody)))
		if err := u.SetCatalogEntry("Metadata", metaRef); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		return NewReaderOrFail(t, buf.Bytes())
	}

	xmpWrap := func(inner string) string {
		return `<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>` +
			`<x:xmpmeta xmlns:x="adobe:ns:meta/">` +
			`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">` +
			`<rdf:Description rdf:about="" xmlns:pdfaid="http://www.aiim.org/pdfa/ns/id/">` +
			inner +
			`</rdf:Description></rdf:RDF></x:xmpmeta><?xpacket end="w"?>`
	}

	// 1. Bare xmlns:pdfaid declaration with NO pdfaid:part and NO pdfaid:conformance.
	rBareNS := buildWithCustomXMP(PDFA2a, true, xmpWrap(""))
	if issues := rBareNS.CheckPDFA(PDFA2a); len(issues) == 0 {
		t.Error("CheckPDFA(PDFA2a) passed XMP with only xmlns:pdfaid and no part/conformance")
	}
	if issues := rBareNS.CheckPDFA(PDFA2b); len(issues) == 0 {
		t.Error("CheckPDFA(PDFA2b) passed XMP with only xmlns:pdfaid and no part/conformance")
	}

	// 2. XML comment mentioning pdfaid with no elements.
	rComment := buildWithCustomXMP(PDFA2b, false, `<?xpacket begin=""?><!-- pdfaid --><?xpacket end="w"?>`)
	if issues := rComment.CheckPDFA(PDFA2b); len(issues) == 0 {
		t.Error("CheckPDFA(PDFA2b) passed XMP with only <!-- pdfaid --> comment")
	}

	// 3. pdfaid:part present, pdfaid:conformance missing (parts 1-3).
	rNoConf := buildWithCustomXMP(PDFA2b, false, xmpWrap("<pdfaid:part>2</pdfaid:part>"))
	if issues := rNoConf.CheckPDFA(PDFA2b); len(issues) == 0 {
		t.Error("CheckPDFA(PDFA2b) passed XMP missing pdfaid:conformance")
	}

	// 4. Invalid PDF/A-1 level U (ISO 19005-1 has only B and A).
	r1U := buildWithCustomXMP(PDFA1b, false, xmpWrap("<pdfaid:part>1</pdfaid:part><pdfaid:conformance>U</pdfaid:conformance>"))
	if issues := r1U.CheckPDFA(PDFA1b); len(issues) == 0 {
		t.Error("CheckPDFA(PDFA1b) passed invalid pdfaid:conformance=U for PDF/A-1")
	}

	// 5. Base PDF/A-4 with bogus conformance value.
	r4Bogus := buildWithCustomXMP(PDFA4, false, xmpWrap("<pdfaid:part>4</pdfaid:part><pdfaid:rev>2020</pdfaid:rev><pdfaid:conformance>bogus</pdfaid:conformance>"))
	if issues := r4Bogus.CheckPDFA(PDFA4); len(issues) == 0 {
		t.Error("CheckPDFA(PDFA4) passed bogus pdfaid:conformance=\"bogus\"")
	}

	// 6. Base PDF/A-4 must reject conformance="e" and conformance="f".
	r4e := buildWithCustomXMP(PDFA4e, false, xmpWrap("<pdfaid:part>4</pdfaid:part><pdfaid:rev>2020</pdfaid:rev><pdfaid:conformance>e</pdfaid:conformance>"))
	if issues := r4e.CheckPDFA(PDFA4); len(issues) == 0 {
		t.Error("CheckPDFA(PDFA4) passed pdfaid:conformance=\"e\"")
	}
	if issues := r4e.CheckPDFA(PDFA4e); len(issues) != 0 {
		t.Errorf("CheckPDFA(PDFA4e) rejected valid 4e XMP: %+v", issues)
	}
	r4f := buildWithCustomXMP(PDFA4f, false, xmpWrap("<pdfaid:part>4</pdfaid:part><pdfaid:rev>2020</pdfaid:rev><pdfaid:conformance>f</pdfaid:conformance>"))
	if issues := r4f.CheckPDFA(PDFA4); len(issues) == 0 {
		t.Error("CheckPDFA(PDFA4) passed pdfaid:conformance=\"f\"")
	}
	if issues := r4f.CheckPDFA(PDFA4f); len(issues) != 0 {
		t.Errorf("CheckPDFA(PDFA4f) rejected valid 4f XMP: %+v", issues)
	}
}

// --- Finding [176]: pdfaCheck & CheckPDFA enforcement for SMask, ObjStm/XRef, AF locations, unassociated attachments ---

func TestAudit176_PDFACheckAndReaderChecksCompleteness(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	// Helper RGBA image with real alpha transparency (produces img.smask != nil).
	alphaImg := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	alphaImg.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 128})
	alphaImg.SetNRGBA(1, 0, color.NRGBA{R: 0, G: 255, B: 0, A: 255})
	alphaImg.SetNRGBA(0, 1, color.NRGBA{R: 0, G: 0, B: 255, A: 64})
	alphaImg.SetNRGBA(1, 1, color.NRGBA{R: 255, G: 255, B: 255, A: 255})

	// Helper opaque image (no alpha -> img.smask == nil).
	opaqueImg := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			opaqueImg.SetRGBA(x, y, color.RGBA{R: 20, G: 40, B: 60, A: 255})
		}
	}

	mustRejectWrite := func(name string, build func() *Document) {
		t.Helper()
		var buf bytes.Buffer
		if _, err := build().WriteTo(&buf); err == nil {
			t.Errorf("%s: expected WriteTo to fail pdfaCheck, but succeeded", name)
		} else if buf.Len() != 0 {
			t.Errorf("%s: failed WriteTo still wrote %d bytes", name, buf.Len())
		}
	}

	// (1) PDF/A-1b rejects RGBA image with alpha /SMask, accepts opaque image.
	mustRejectWrite("1b_rgba_smask", func() *Document {
		d := New()
		d.SetPDFA(PDFA1b)
		p := d.AddPage()
		id, err := d.AddImage(alphaImg)
		if err != nil {
			t.Fatal(err)
		}
		p.DrawImage(id, 10, 10, 20, 20)
		return d
	})
	{
		d := New()
		d.SetPDFA(PDFA1b)
		p := d.AddPage()
		id, err := d.AddImage(opaqueImg)
		if err != nil {
			t.Fatal(err)
		}
		p.DrawImage(id, 10, 10, 20, 20)
		r := NewReaderOrFail(t, docBytes(t, d))
		if issues := r.CheckPDFA(PDFA1b); len(issues) != 0 {
			t.Errorf("PDF/A-1b opaque image unexpectedly failed CheckPDFA: %+v", issues)
		}
	}

	// (2) PDF/A-1b rejects CompressObjects = true (ObjStm + XRef stream + PDF 1.5).
	mustRejectWrite("1b_compress_objects", func() *Document {
		d := New()
		d.SetPDFA(PDFA1b)
		d.CompressObjects = true
		p := d.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "compressed")
		return d
	})
	// CheckPDFA(PDFA1b) flags an existing CompressObjects (ObjStm/XRef/1.5) PDF.
	{
		d := New()
		d.CompressObjects = true
		p := d.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "objstm")
		r := NewReaderOrFail(t, docBytes(t, d))
		issues := r.CheckPDFA(PDFA1b)
		var sawVer, sawXRef, sawObjStm bool
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "PDF 1.4") {
				sawVer = true
			}
			if strings.Contains(iss.Rule, "cross-reference streams") {
				sawXRef = true
			}
			if strings.Contains(iss.Rule, "object streams") {
				sawObjStm = true
			}
		}
		if !sawVer || !sawXRef || !sawObjStm {
			t.Errorf("CheckPDFA(PDFA1b) missed ObjStm/XRef/version: ver=%v xref=%v objstm=%v issues=%+v",
				sawVer, sawXRef, sawObjStm, issues)
		}
	}

	// (3) Page /AF, Marked-Content /AF, and StructElem /AF rejected by pdfaCheck for PDF/A-1 and base PDF/A-4.
	for _, level := range []PDFAConformance{PDFA1b, PDFA1a, PDFA4} {
		tagged := level == PDFA1a
		mustRejectWrite(fmt.Sprintf("%s_page_af", level), func() *Document {
			d := New()
			d.SetPDFA(level)
			if tagged {
				d.EnableTagging("en")
			}
			p := d.AddPage()
			p.AttachAssociated("p.txt", []byte("x"), "text/plain", AFData, "")
			return d
		})
		mustRejectWrite(fmt.Sprintf("%s_mc_af", level), func() *Document {
			d := New()
			d.SetPDFA(level)
			if tagged {
				d.EnableTagging("en")
			}
			p := d.AddPage()
			p.SetFont(font, 12)
			p.BeginAssociatedFile(AssociatedFileSpec{Name: "mc.txt", Data: []byte("x"), MIMEType: "text/plain", Relationship: AFData})
			p.Text(72, 72, "hi")
			p.EndAssociatedFile()
			return d
		})
		mustRejectWrite(fmt.Sprintf("%s_struct_af", level), func() *Document {
			d := New()
			d.SetPDFA(level)
			d.EnableTagging("en")
			p := d.AddPage()
			p.SetFont(font, 12)
			tag := p.BeginTag("P", TagOptions{})
			tag.AttachAssociated(AssociatedFileSpec{Name: "st.txt", Data: []byte("x"), MIMEType: "text/plain", Relationship: AFData})
			p.Text(72, 72, "hi")
			p.EndTag()
			return d
		})
	}

	// Mirror check in CheckPDFA: an existing PDF with page /AF, MC /AF, or struct /AF
	// must be flagged for embedded files under PDF/A-1 and base PDF/A-4.
	{
		buildExistingAF := func(kind string) *Reader {
			d := New()
			d.SetPDFA(PDFA4f) // valid with AF at write time
			d.EnableTagging("en")
			p := d.AddPage()
			p.SetFont(font, 12)
			switch kind {
			case "page":
				p.AttachAssociated("p.txt", []byte("x"), "text/plain", AFData, "")
				p.BeginTag("P", TagOptions{})
				p.Text(72, 72, "x")
				p.EndTag()
			case "mc":
				p.BeginTag("P", TagOptions{})
				p.BeginAssociatedFile(AssociatedFileSpec{Name: "mc.txt", Data: []byte("x"), MIMEType: "text/plain", Relationship: AFData})
				p.Text(72, 72, "x")
				p.EndAssociatedFile()
				p.EndTag()
			case "struct":
				tag := p.BeginTag("P", TagOptions{})
				tag.AttachAssociated(AssociatedFileSpec{Name: "st.txt", Data: []byte("x"), MIMEType: "text/plain", Relationship: AFData})
				p.Text(72, 72, "x")
				p.EndTag()
			}
			return NewReaderOrFail(t, docBytes(t, d))
		}
		for _, kind := range []string{"page", "mc", "struct"} {
			r := buildExistingAF(kind)
			for _, lvl := range []PDFAConformance{PDFA1b, PDFA4} {
				found := false
				for _, iss := range r.CheckPDFA(lvl) {
					if strings.Contains(iss.Rule, "forbids embedded files") {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("CheckPDFA(%s) failed to flag %s-level /AF", lvl, kind)
				}
			}
		}
	}

	// (4) Unassociated doc.Attach rejected for PDF/A-3 and PDF/A-4f; doc.AttachAssociated accepted.
	for _, level := range []PDFAConformance{PDFA3b, PDFA3u, PDFA3a, PDFA4f} {
		mustRejectWrite(fmt.Sprintf("%s_unassociated_attach", level), func() *Document {
			d := New()
			d.SetPDFA(level)
			if level == PDFA3a {
				d.EnableTagging("en")
			}
			if err := d.Attach("raw.txt", []byte("unassociated")); err != nil {
				t.Fatal(err)
			}
			p := d.AddPage()
			p.SetFont(font, 12)
			p.Text(72, 72, "body")
			return d
		})
		// Whereas AttachAssociated succeeds and passes CheckPDFA.
		d := New()
		d.SetPDFA(level)
		if level == PDFA3a {
			d.EnableTagging("en")
		}
		d.AttachAssociated("assoc.txt", []byte("associated"), "text/plain", AFData, "Data")
		p := d.AddPage()
		p.SetFont(font, 12)
		if level == PDFA3a {
			p.BeginTag("P", TagOptions{})
			p.Text(72, 72, "body")
			p.EndTag()
		} else {
			p.Text(72, 72, "body")
		}
		r := NewReaderOrFail(t, docBytes(t, d))
		if issues := r.CheckPDFA(level); len(issues) != 0 {
			t.Errorf("CheckPDFA(%s) with AttachAssociated failed: %+v", level, issues)
		}
	}
}

// --- Finding [177]: MarkedContentAssociatedFiles ISO 32000-2 §14.13.5 direct Filespec & BeginAssociatedFile prefix ---

func TestAudit177_MarkedContentAFDirectFilespecAndWrappedDict(t *testing.T) {
	// Construct a PDF with ALL marked-content /Properties forms side by side:
	// - /MC0 -> direct /Type /Filespec dict (standard ISO 32000-2 §14.13.5)
	// - /MC1 -> /EF-bearing Filespec dict without explicit /Type /Filespec
	// - /MC2 -> << /AF [specRef] >> wrapped property dict
	// - /MC3 -> indirect Array of Filespecs [specRef]
	// - /OC0 -> OCG layer dict (must be ignored)
	ef1 := "iso-direct-data"
	ef2 := "ef-only-data"
	ef3 := "wrapped-af-data"
	ef4 := "array-af-data"

	raw := w2eBuildRawPDF(map[int]string{
		1:  "<< /Type /Catalog /Pages 2 0 R >>",
		2:  "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3:  "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << /Properties << /MC0 10 0 R /MC1 12 0 R /MC2 14 0 R /MC3 17 0 R /OC0 20 0 R >> >> /Contents 4 0 R >>",
		4:  "<< /Length 0 >>\nstream\n\nendstream",
		10: "<< /Type /Filespec /F (iso.csv) /UF (iso.csv) /EF << /F 11 0 R /UF 11 0 R >> /AFRelationship /Source >>",
		11: fmt.Sprintf("<< /Type /EmbeddedFile /Subtype /text#2Fcsv /Length %d >>\nstream\n%s\nendstream", len(ef1), ef1),
		12: "<< /F (efonly.txt) /UF (efonly.txt) /EF << /F 13 0 R >> /AFRelationship /Data >>",
		13: fmt.Sprintf("<< /Type /EmbeddedFile /Subtype /text#2Fplain /Length %d >>\nstream\n%s\nendstream", len(ef2), ef2),
		14: "<< /AF [15 0 R] >>",
		15: "<< /Type /Filespec /F (wrapped.json) /UF (wrapped.json) /EF << /F 16 0 R /UF 16 0 R >> /AFRelationship /Supplement >>",
		16: fmt.Sprintf("<< /Type /EmbeddedFile /Subtype /application#2Fjson /Length %d >>\nstream\n%s\nendstream", len(ef3), ef3),
		17: "[18 0 R]",
		18: "<< /Type /Filespec /F (arr.xml) /UF (arr.xml) /EF << /F 19 0 R /UF 19 0 R >> /AFRelationship /Alternative >>",
		19: fmt.Sprintf("<< /Type /EmbeddedFile /Subtype /application#2Fxml /Length %d >>\nstream\n%s\nendstream", len(ef4), ef4),
		20: "<< /Type /OCG /Name (Layer1) >>",
	}, 1)

	r := NewReaderOrFail(t, raw)
	afs, err := r.MarkedContentAssociatedFiles(0)
	if err != nil {
		t.Fatalf("MarkedContentAssociatedFiles: %v", err)
	}
	if len(afs) != 4 {
		t.Fatalf("MarkedContentAssociatedFiles returned %d files, want 4: %+v", len(afs), afs)
	}
	want := []struct {
		name string
		rel  AFRelationship
		data string
	}{
		{"iso.csv", AFSource, ef1},
		{"efonly.txt", AFData, ef2},
		{"wrapped.json", AFSupplement, ef3},
		{"arr.xml", AFAlternative, ef4},
	}
	for i, w := range want {
		if afs[i].Name != w.name || afs[i].Relationship != w.rel {
			t.Errorf("afs[%d] = (%q, %q), want (%q, %q)", i, afs[i].Name, afs[i].Relationship, w.name, w.rel)
		}
		gotData, err := afs[i].Data()
		if err != nil || string(gotData) != w.data {
			t.Errorf("afs[%d].Data() = (%q, %v), want %q", i, gotData, err, w.data)
		}
	}

	// Verify BeginAssociatedFile on an imported page uses p.resPrefix so it cannot
	// collide with existing /AF1 entries in p.ownResources["Properties"].
	srcDoc := New()
	sp := srcDoc.AddPage()
	sp.SetFont(Helvetica, 12)
	sp.Text(72, 72, "Source")
	srcR := NewReaderOrFail(t, docBytes(t, srcDoc))

	dstDoc := New()
	ep, err := dstDoc.EditPage(srcR, 0)
	if err != nil {
		t.Fatalf("EditPage: %v", err)
	}
	ep.BeginAssociatedFile(AssociatedFileSpec{
		Name: "edited.txt", Data: []byte("ok"), MIMEType: "text/plain", Relationship: AFData,
	})
	ep.EndAssociatedFile()
	if len(ep.mcAFProps) != 1 {
		t.Fatalf("mcAFProps len = %d, want 1", len(ep.mcAFProps))
	}
	wantRes := ep.resPrefix + "AF1"
	if ep.mcAFProps[0].resName != wantRes {
		t.Errorf("BeginAssociatedFile resName = %q, want %q", ep.mcAFProps[0].resName, wantRes)
	}
	if !bytes.Contains(ep.buf.Bytes(), []byte("/AF /"+wantRes+" BDC")) {
		t.Errorf("content stream %q missing prefixed /AF /%s BDC", ep.buf.String(), wantRes)
	}
}

// --- Finding [178]: Non-ASCII structure /ID, /IDTree, StructByID, and Table /Headers matching ---

func TestAudit178_NonASCIIStructIDAndHeadersMatching(t *testing.T) {
	headerID1 := "entête-1"
	headerID2 := "données-€"
	headerID3 := "表-ヘッダー-1"

	doc := New()
	doc.EnableTagging("fr")
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)

	tbl := doc.AddStructContainer("Table", TagOptions{})
	trHead := doc.AddStructContainer("TR", TagOptions{Parent: tbl})
	p.BeginTag("TH", TagOptions{
		Parent:     trHead,
		ID:         headerID1,
		Attributes: []StructAttr{{Owner: "Table", Scope: "Column"}},
	})
	p.Text(72, 72, "Colonne 1")
	p.EndTag()

	p.BeginTag("TH", TagOptions{
		Parent:     trHead,
		ID:         headerID2,
		Attributes: []StructAttr{{Owner: "Table", Scope: "Column"}},
	})
	p.Text(200, 72, "Colonne 2")
	p.EndTag()

	p.BeginTag("TH", TagOptions{
		Parent:     trHead,
		ID:         headerID3,
		Attributes: []StructAttr{{Owner: "Table", Scope: "Column"}},
	})
	p.Text(320, 72, "Colonne 3")
	p.EndTag()

	trBody := doc.AddStructContainer("TR", TagOptions{Parent: tbl})
	p.BeginTag("TD", TagOptions{
		Parent: trBody,
		ID:     "cellule-été",
		Attributes: []StructAttr{{
			Owner:   "Table",
			Headers: []string{headerID1, headerID2, headerID3},
		}},
	})
	p.Text(72, 100, "Valeur")
	p.EndTag()

	raw := docBytes(t, doc)
	checkWithQPDF(t, raw, "")
	r := NewReaderOrFail(t, raw)

	// 1. StructByID via /IDTree must find every non-ASCII ID verbatim.
	for _, wantID := range []string{headerID1, headerID2, headerID3, "cellule-été"} {
		node := r.StructByID(wantID)
		if node == nil {
			t.Fatalf("StructByID(%q) returned nil", wantID)
		}
		if node.ID != wantID {
			t.Errorf("StructByID(%q).ID = %q (corrupted encoding?)", wantID, node.ID)
		}
	}

	// 2. Table TD /Headers must match TH node.ID byte-for-byte and resolve back via StructByID.
	td := r.StructByID("cellule-été")
	if td == nil || len(td.Attributes) != 1 || len(td.Attributes[0].Headers) != 3 {
		t.Fatalf("TD node /Headers missing: %+v", td)
	}
	for i, wantID := range []string{headerID1, headerID2, headerID3} {
		hdr := td.Attributes[0].Headers[i]
		if hdr != wantID {
			t.Errorf("TD Headers[%d] = %q, want %q", i, hdr, wantID)
		}
		th := r.StructByID(hdr)
		if th == nil || th.ID != hdr || th.Role != "TH" {
			t.Errorf("StructByID(Headers[%d]=%q) = %+v, want matching TH", i, hdr, th)
		}
	}

	// 3. Verify tree walk node.ID matches too, AND StructByID fallback (without /IDTree) works.
	tree := r.Structure()
	foundIDs := map[string]bool{}
	var collect func([]*StructNode)
	collect = func(nodes []*StructNode) {
		for _, n := range nodes {
			if n.ID != "" {
				foundIDs[n.ID] = true
			}
			collect(n.Children)
		}
	}
	collect(tree)
	for _, wantID := range []string{headerID1, headerID2, headerID3, "cellule-été"} {
		if !foundIDs[wantID] {
			t.Errorf("Structure() walk missing raw UTF-8 ID %q; got keys %+v", wantID, foundIDs)
		}
	}

	// Remove /IDTree via Updater to exercise the tree-scan fallback path in StructByID.
	u := Update(r)
	stRef, ok := r.Catalog()["StructTreeRoot"].(Ref)
	if !ok {
		t.Fatal("StructTreeRoot is not an indirect Ref")
	}
	stDict := cloneDict(r.Resolve(stRef).(Dict))
	delete(stDict, "IDTree")
	u.set(stRef.Num, stDict)
	var noIDTreeBuf bytes.Buffer
	if _, err := u.WriteTo(&noIDTreeBuf); err != nil {
		t.Fatal(err)
	}
	rFallback := NewReaderOrFail(t, noIDTreeBuf.Bytes())
	if fb := rFallback.StructByID(headerID1); fb == nil || fb.ID != headerID1 {
		t.Errorf("fallback StructByID(%q) without /IDTree = %+v", headerID1, fb)
	}
}
