package gopdf

import (
	"bytes"
	"fmt"
	"image"
	"regexp"
	"strings"
	"testing"
)

// --- Helpers for audit_w1_1c_test.go ---

func buildMinimalRawPDF(objs map[int]string, rootObj int) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")
	maxNum := 0
	for n := range objs {
		if n > maxNum {
			maxNum = n
		}
	}
	offsets := make(map[int]int, len(objs))
	for n := 1; n <= maxNum; n++ {
		body, ok := objs[n]
		if !ok {
			continue
		}
		offsets[n] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", n, body)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", maxNum+1)
	for n := 1; n <= maxNum; n++ {
		if off, ok := offsets[n]; ok {
			fmt.Fprintf(&buf, "%010d 00000 n \n", off)
		} else {
			buf.WriteString("0000000000 65535 f \n")
		}
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", maxNum+1, rootObj, xref)
	return buf.Bytes()
}

func pdfStreamObj(extraDict string, data []byte) string {
	var sb strings.Builder
	sb.WriteString("<< ")
	if extraDict != "" {
		sb.WriteString(extraDict)
		sb.WriteByte(' ')
	}
	fmt.Fprintf(&sb, "/Length %d >>\nstream\n", len(data))
	sb.Write(data)
	sb.WriteString("\nendstream")
	return sb.String()
}

func countNonWhitePixels(img image.Image) int {
	b := img.Bounds()
	n := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			if r < 0xF000 || g < 0xF000 || bl < 0xF000 {
				n++
			}
		}
	}
	return n
}

func decodeWidgetAPNormal(t *testing.T, r *Reader, fieldName string) string {
	t.Helper()
	for _, w := range r.formWidgets() {
		if w.field.Name != fieldName {
			continue
		}
		ap, ok := r.resolve(w.dict["AP"]).(Dict)
		if !ok {
			t.Fatalf("field %q missing /AP", fieldName)
		}
		stm, ok := r.resolve(ap["N"]).(*rawStream)
		if !ok {
			t.Fatalf("field %q /AP /N is not a stream", fieldName)
		}
		data, err := r.decodeStream(stm.dict, stm.data)
		if err != nil {
			t.Fatalf("decodeStream /AP /N for %q: %v", fieldName, err)
		}
		return string(data)
	}
	t.Fatalf("field %q not found", fieldName)
	return ""
}

// --- Finding [132]: Redaction leaks /RF related-file streams on inline FileAttachment annotations ---

func TestAudit132_RedactRelatedFilesRF(t *testing.T) {
	t.Run("InlineFileAttachmentWithRF", func(t *testing.T) {
		content := []byte("BT /F1 12 Tf 72 700 Td (Public SECRETWORD text) Tj ET")
		efPayload := []byte("harmless_ef_payload")
		rfPayload := []byte("LEAKED_INLINE_RF_SECRETWORD and standalone SECRETWORD")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R " +
				"/Resources << /Font << /F1 4 0 R >> >> " +
				"/Annots [ << /Type /Annot /Subtype /FileAttachment /Rect [10 10 30 30] " +
				"/FS << /Type /Filespec /F (doc.txt) /UF (doc.txt) " +
				"/EF << /F 6 0 R /UF 6 0 R >> " +
				"/RF << /F [(rel.txt) 7 0 R] /UF [(rel.txt) 7 0 R] >> >> >> ] >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: pdfStreamObj("", content),
			6: pdfStreamObj("/Type /EmbeddedFile", efPayload),
			7: pdfStreamObj("/Type /EmbeddedFile", rfPayload),
		}, 1)

		r := NewReaderOrFail(t, raw)
		rd := Redact(r)
		rd.Text("SECRETWORD")

		// Verify checkAttachments catches the /RF leak on the unredacted PDF.
		if err := rd.checkAttachments(raw); err == nil {
			t.Fatal("checkAttachments failed to detect secret in /RF stream")
		}

		var out bytes.Buffer
		if _, err := rd.WriteTo(&out); err != nil {
			t.Fatalf("Redact.WriteTo: %v", err)
		}
		res := out.Bytes()
		if bytes.Contains(res, efPayload) {
			t.Error("/EF payload survived redaction")
		}
		if bytes.Contains(res, []byte("LEAKED_INLINE_RF_SECRETWORD")) || bytes.Contains(res, []byte("SECRETWORD")) {
			t.Error("/RF payload survived redaction")
		}
		rOut := NewReaderOrFail(t, res)
		if got := rOut.Attachments(); len(got) != 0 {
			t.Errorf("redacted PDF still has %d attachments", len(got))
		}
		if annots, ok := rOut.resolve(rOut.pages[0].dict["Annots"]).(Array); ok && len(annots) != 0 {
			t.Errorf("inline FileAttachment annotation survived in /Annots: %d entries", len(annots))
		}
	})

	t.Run("DocumentAttachmentWithRF", func(t *testing.T) {
		doc := New()
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(72, 72, "Body with TOPSECRET word")
		if err := doc.AttachWithOptions("main.txt", []byte("clean main payload"), AttachmentOptions{
			RelatedFiles: []RelatedFileInput{{
				Name: "related.txt",
				Data: []byte("confidential TOPSECRET inside RF"),
			}},
		}); err != nil {
			t.Fatal(err)
		}
		raw := docBytes(t, doc)
		r := NewReaderOrFail(t, raw)
		rd := Redact(r)
		rd.Text("TOPSECRET")

		if err := rd.checkAttachments(raw); err == nil {
			t.Fatal("checkAttachments failed to detect secret in document /RF stream")
		}

		var out bytes.Buffer
		if _, err := rd.WriteTo(&out); err != nil {
			t.Fatalf("Redact.WriteTo: %v", err)
		}
		if bytes.Contains(out.Bytes(), []byte("TOPSECRET")) || bytes.Contains(out.Bytes(), []byte("clean main payload")) {
			t.Error("embedded /EF or /RF payload survived redaction")
		}
	})

	t.Run("FilespecWithOnlyRFNoEF", func(t *testing.T) {
		content := []byte("BT /F1 12 Tf 72 700 Td (Body RFONLYSECRET text) Tj ET")
		rfPayload := []byte("RFONLYSECRET inside rf-only filespec")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R " +
				"/Resources << /Font << /F1 4 0 R >> >> " +
				"/Annots [ << /Type /Annot /Subtype /FileAttachment /Rect [10 10 30 30] " +
				"/FS << /Type /Filespec /F (doc.txt) /RF << /F [(rel.txt) 6 0 R] >> >> >> ] >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: pdfStreamObj("", content),
			6: pdfStreamObj("/Type /EmbeddedFile", rfPayload),
		}, 1)
		r := NewReaderOrFail(t, raw)
		rd := Redact(r)
		rd.Text("RFONLYSECRET")
		if err := rd.checkAttachments(raw); err == nil {
			t.Fatal("checkAttachments missed RF-only filespec stream")
		}
		var out bytes.Buffer
		if _, err := rd.WriteTo(&out); err != nil {
			t.Fatalf("Redact.WriteTo: %v", err)
		}
		if bytes.Contains(out.Bytes(), []byte("RFONLYSECRET")) {
			t.Error("RF-only stream survived redaction")
		}
	})
}

// --- Finding [179]: Redaction on variable-length CID CMaps and UTF-16BE surrogate pairs ---

func TestAudit179_RedactVariableLengthCIDAndUTF16Surrogates(t *testing.T) {
	t.Run("VariableLength90msRKSJ", func(t *testing.T) {
		content := []byte("BT /F1 12 Tf 72 700 Td (Keep Secret Tail) Tj ET")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 6 0 R " +
				"/Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type0 /BaseFont /Mincho /Encoding /90ms-RKSJ-H /DescendantFonts [5 0 R] >>",
			5: "<< /Type /Font /Subtype /CIDFontType2 /BaseFont /Mincho /CIDSystemInfo << /Registry (Adobe) /Ordering (Japan1) /Supplement 2 >> /DW 500 >>",
			6: pdfStreamObj("", content),
		}, 1)

		r := NewReaderOrFail(t, raw)
		rd := Redact(r)
		rd.Text("Secret")
		var out bytes.Buffer
		if _, err := rd.WriteTo(&out); err != nil {
			t.Fatalf("Redact.WriteTo: %v", err)
		}
		rOut := NewReaderOrFail(t, out.Bytes())
		got, err := rOut.PageText(0)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "Secret") {
			t.Errorf("Secret leaked in PageText: %q", got)
		}
		if !strings.Contains(got, "Keep") || !strings.Contains(got, "Tail") {
			t.Errorf("kept text corrupted: %q", got)
		}
		stmBytes, err := rOut.pageContent(rOut.pages[0].dict)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(stmBytes, []byte("Secret")) || bytes.Contains(stmBytes, []byte("536563726574")) {
			t.Errorf("Secret raw codes leaked in decompressed content stream: %s", stmBytes)
		}
	})

	t.Run("Mixed1And2ByteGBKEUC", func(t *testing.T) {
		// 1-byte ASCII 'A', 2-byte GBK <B0A1> ('中'), space, 1-byte "HIDE", space, 2-byte <B0A2> ('文'), 'Z'
		toUnicode := []byte("/CIDInit /ProcSet findresource begin 12 dict begin begincmap\n" +
			"1 begincodespacerange <00> <FF> endcodespacerange\n" +
			"2 beginbfchar\n<B0A1> <4E2D>\n<B0A2> <6587>\nendbfchar\n" +
			"endcmap end end")
		content := []byte("BT /F1 12 Tf 72 700 Td <41B0A1204849444520B0A25A> Tj ET")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 7 0 R " +
				"/Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type0 /BaseFont /SimSun /Encoding /GBK-EUC-H /DescendantFonts [5 0 R] /ToUnicode 6 0 R >>",
			5: "<< /Type /Font /Subtype /CIDFontType2 /BaseFont /SimSun /CIDSystemInfo << /Registry (Adobe) /Ordering (GB1) /Supplement 2 >> /DW 500 >>",
			6: pdfStreamObj("", toUnicode),
			7: pdfStreamObj("", content),
		}, 1)

		r := NewReaderOrFail(t, raw)
		rd := Redact(r)
		rd.Text("HIDE")
		var out bytes.Buffer
		if _, err := rd.WriteTo(&out); err != nil {
			t.Fatalf("Redact.WriteTo: %v", err)
		}
		rOut := NewReaderOrFail(t, out.Bytes())
		got, err := rOut.PageText(0)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "HIDE") {
			t.Errorf("HIDE leaked: %q", got)
		}
		if !strings.Contains(got, "A中") || !strings.Contains(got, "文Z") {
			t.Errorf("kept CJK+ASCII text corrupted: %q", got)
		}
	})

	t.Run("CustomCodeSpace1And3Byte", func(t *testing.T) {
		cmapStream := []byte("/CIDInit /ProcSet findresource begin 12 dict begin begincmap\n" +
			"2 begincodespacerange\n<01> <7F>\n<800000> <80FFFF>\nendcodespacerange\n" +
			"1 begincidchar\n<800001> 1\nendcidchar\n" +
			"endcmap end end")
		toUnicode := []byte("/CIDInit /ProcSet findresource begin 12 dict begin begincmap\n" +
			"1 beginbfchar\n<800001> <03A9>\nendbfchar\n" +
			"endcmap end end")
		// <800001> ('Ω'), ' ', 'S','E','C', ' ', <800001> ('Ω')
		content := []byte("BT /F1 12 Tf 72 700 Td <8000012053454320800001> Tj ET")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 8 0 R " +
				"/Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type0 /BaseFont /Custom /Encoding 6 0 R /DescendantFonts [5 0 R] /ToUnicode 7 0 R >>",
			5: "<< /Type /Font /Subtype /CIDFontType2 /BaseFont /Custom /CIDSystemInfo << /Registry (Adobe) /Ordering (Identity) /Supplement 0 >> /DW 500 >>",
			6: pdfStreamObj("", cmapStream),
			7: pdfStreamObj("", toUnicode),
			8: pdfStreamObj("", content),
		}, 1)

		r := NewReaderOrFail(t, raw)
		// Sanity: verify extraction before redaction.
		before, err := r.PageText(0)
		if err != nil || !strings.Contains(before, "Ω") {
			t.Fatalf("before = %q, err = %v", before, err)
		}
		rd := Redact(r)
		rd.Text("SEC")
		var out bytes.Buffer
		if _, err := rd.WriteTo(&out); err != nil {
			t.Fatalf("Redact.WriteTo: %v", err)
		}
		rOut := NewReaderOrFail(t, out.Bytes())
		got, err := rOut.PageText(0)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "SEC") {
			t.Errorf("SEC leaked: %q", got)
		}
		if strings.Count(got, "Ω") != 2 {
			t.Errorf("expected both 3-byte Ω glyphs preserved, got %q", got)
		}
	})

	t.Run("UTF16BESurrogatePairs", func(t *testing.T) {
		// U+1F600 (D83D DE00) + " Secret " + U+1F680 (D83D DE80) + " OK"
		hexStr := "D83DDE0000200053006500630072006500740020D83DDE800020004F004B"
		content := []byte("BT /F1 12 Tf 72 700 Td <" + hexStr + "> Tj ET")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 6 0 R " +
				"/Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type0 /BaseFont /UniFont /Encoding /UniJIS-UTF16-H /DescendantFonts [5 0 R] >>",
			5: "<< /Type /Font /Subtype /CIDFontType2 /BaseFont /UniFont /CIDSystemInfo << /Registry (Adobe) /Ordering (Japan1) /Supplement 2 >> /DW 500 >>",
			6: pdfStreamObj("", content),
		}, 1)

		r := NewReaderOrFail(t, raw)
		rd := Redact(r)
		rd.Text("Secret")
		var out bytes.Buffer
		if _, err := rd.WriteTo(&out); err != nil {
			t.Fatalf("Redact.WriteTo: %v", err)
		}
		rOut := NewReaderOrFail(t, out.Bytes())
		got, err := rOut.PageText(0)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "Secret") {
			t.Errorf("Secret leaked after UTF-16BE surrogate pair: %q", got)
		}
		if !strings.Contains(got, "😀") || !strings.Contains(got, "🚀") || !strings.Contains(got, "OK") {
			t.Errorf("surrogate pairs or kept text corrupted: %q", got)
		}
	})
}

// --- Finding [180]: Password fields render plaintext secrets in AddTextField and FillForm ---

func TestAudit180_PasswordFieldMaskingAndCombMultiline(t *testing.T) {
	doc := New()
	p := doc.AddPage()
	if err := p.AddTextField("pw_plain", 50, 50, 180, 22, FieldOptions{
		Value:    "S3cr3tPass!",
		Password: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.AddTextField("pw_comb", 50, 90, 180, 22, FieldOptions{
		Value:    "S3cr3tPass!",
		Password: true,
		Comb:     true,
		MaxLen:   12,
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.AddTextField("multi", 50, 130, 180, 60, FieldOptions{
		Value:     "first\nsecond",
		Multiline: true,
	}); err != nil {
		t.Fatal(err)
	}

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)

	apPlain := decodeWidgetAPNormal(t, r, "pw_plain")
	if strings.Contains(apPlain, "S3cr3tPass!") {
		t.Errorf("pw_plain /AP /N leaked plaintext password: %s", apPlain)
	}
	if !strings.Contains(apPlain, "(***********) Tj") {
		t.Errorf("pw_plain /AP /N missing masked asterisks: %s", apPlain)
	}

	apComb := decodeWidgetAPNormal(t, r, "pw_comb")
	if strings.Contains(apComb, "S3cr3tPass!") {
		t.Errorf("pw_comb /AP /N leaked plaintext password: %s", apComb)
	}
	if got := strings.Count(apComb, "(*) Tj"); got != 11 {
		t.Errorf("pw_comb /AP /N emitted %d comb cells, want 11: %s", got, apComb)
	}

	apMulti := decodeWidgetAPNormal(t, r, "multi")
	if !strings.Contains(apMulti, "(first) Tj") || !strings.Contains(apMulti, "(second) Tj") {
		t.Errorf("multi /AP /N did not split lines cleanly: %s", apMulti)
	}

	// Flatten with Document.FillForm: password must be masked on page content too.
	flat := New()
	flat.Compress = false
	if _, err := flat.FillForm(r, map[string]string{
		"pw_plain": "TopSecret99",
	}); err != nil {
		t.Fatalf("FillForm: %v", err)
	}
	flatBytes := docBytes(t, flat)
	if bytes.Contains(flatBytes, []byte("TopSecret99")) {
		t.Error("flattened FillForm PDF leaked plaintext password in content stream")
	}
	rFlat := NewReaderOrFail(t, flatBytes)
	pageTxt, err := rFlat.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(pageTxt, "TopSecret99") {
		t.Errorf("flattened page text leaked password: %q", pageTxt)
	}
	if !strings.Contains(pageTxt, "***********") {
		t.Errorf("flattened page text missing masked asterisks: %q", pageTxt)
	}
}

// --- Finding [181]: extract.go marked-content stack O(N^2) and maxExtractedText cap bypass ---

func TestAudit181_ExtractMCStackAndMemoryCap(t *testing.T) {
	t.Run("DeepBMCAndBDCNoQuadraticHang", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("BT /F1 12 Tf 72 700 Td\n")
		for i := 0; i < 20000; i++ {
			sb.WriteString("/P BMC (a) Tj\n")
		}
		sb.WriteString("ET")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: pdfStreamObj("", []byte(sb.String())),
		}, 1)
		r := NewReaderOrFail(t, raw)
		txt, err := r.PageText(0)
		if err != nil {
			t.Fatal(err)
		}
		if len(txt) != 20000 {
			t.Errorf("len(PageText) = %d, want 20000", len(txt))
		}
		// Also test mcidMode EOF draining of 20k unclosed BDC frames.
		var sb2 strings.Builder
		for i := 0; i < 20000; i++ {
			sb2.WriteString("/Span << /MCID 1 >> BDC\n")
		}
		raw2 := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: pdfStreamObj("", []byte(sb2.String())),
		}, 1)
		r2 := NewReaderOrFail(t, raw2)
		_ = r2.pageMCIDText(0)
	})

	t.Run("ReversedCharsMemoryCap", func(t *testing.T) {
		chunk := "(" + strings.Repeat("A", 4096) + ") Tj\n"
		var sb strings.Builder
		sb.WriteString("/ReversedChars BMC BT /F1 12 Tf 72 700 Td\n")
		// 2600 * 4096 > 10 MiB > maxExtractedText (8 MiB).
		for i := 0; i < 2600; i++ {
			sb.WriteString(chunk)
		}
		sb.WriteString("ET EMC")
		comp := mustFlate([]byte(sb.String()))
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: pdfStreamObj("/Filter /FlateDecode", comp),
		}, 1)
		r := NewReaderOrFail(t, raw)
		txt, err := r.PageText(0)
		if err != nil {
			t.Fatal(err)
		}
		if len(txt) > maxExtractedText {
			t.Errorf("/ReversedChars bypassed cap: len=%d > %d", len(txt), maxExtractedText)
		}
		if len(txt) == 0 {
			t.Error("/ReversedChars produced empty text")
		}
	})

	t.Run("ActualTextAndMCIDCumulativeCap", func(t *testing.T) {
		chunk := "(" + strings.Repeat("B", 4096) + ") Tj\n"
		var sb strings.Builder
		sb.WriteString("BT /F1 12 Tf 72 700 Td\n")
		// 12 MCIDs each writing 1 MiB = 12 MiB > 8 MiB cumulative cap.
		for id := 0; id < 12; id++ {
			fmt.Fprintf(&sb, "/P << /MCID %d >> BDC\n", id)
			for k := 0; k < 256; k++ {
				sb.WriteString(chunk)
			}
			sb.WriteString("EMC\n")
		}
		sb.WriteString("ET")
		comp := mustFlate([]byte(sb.String()))
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: pdfStreamObj("/Filter /FlateDecode", comp),
		}, 1)
		r := NewReaderOrFail(t, raw)
		mcids := r.pageMCIDText(0)
		total := 0
		for _, v := range mcids {
			total += len(v)
		}
		if total > maxExtractedText {
			t.Errorf("cumulative MCID text bypassed cap: total=%d > %d", total, maxExtractedText)
		}
		if total == 0 {
			t.Error("expected non-empty MCID text up to cap")
		}
	})

	t.Run("ActualTextSpanGlyphsMemoryCap", func(t *testing.T) {
		chunk := "(" + strings.Repeat("C", 4096) + ") Tj\n"
		var sb strings.Builder
		sb.WriteString("/Span << /ActualText (short) >> BDC BT /F1 12 Tf 72 700 Td\n")
		// 2600 * 4096 > 10 MiB > maxExtractedText inside spanGlyphs.
		for i := 0; i < 2600; i++ {
			sb.WriteString(chunk)
		}
		sb.WriteString("ET EMC")
		comp := mustFlate([]byte(sb.String()))
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: pdfStreamObj("/Filter /FlateDecode", comp),
		}, 1)
		r := NewReaderOrFail(t, raw)
		txt, err := r.PageText(0)
		if err != nil {
			t.Fatal(err)
		}
		if len(txt) > maxExtractedText {
			t.Errorf("/ActualText bypassed cap: len=%d > %d", len(txt), maxExtractedText)
		}
	})
}

// --- Finding [182]: ParseFDF cyclic/DAG /Kids hang and ParseXFDF quadratic nested names ---

func TestAudit182_ParseFDFCycleAndParseXFDFDepthCap(t *testing.T) {
	t.Run("ParseFDFSelfCyclicKids", func(t *testing.T) {
		// Previously triggered 4^17 (~17 billion) recursive visits.
		fdf := "%FDF-1.2\n" +
			"1 0 obj << /FDF << /Fields [2 0 R] >> >> endobj\n" +
			"2 0 obj << /T (a) /Kids [2 0 R 2 0 R 2 0 R 2 0 R] >> endobj\n" +
			"trailer << /Root 1 0 R >>\n%%EOF\n"
		fd, err := ParseFDF([]byte(fdf))
		if err != nil {
			t.Fatalf("ParseFDF cyclic: %v", err)
		}
		if fd == nil {
			t.Fatal("nil FormData")
		}
	})

	t.Run("ParseFDFIndirectArrayCycleAndDAG", func(t *testing.T) {
		// Indirect /Kids array containing inline cyclic dicts.
		fdf := "%FDF-1.2\n" +
			"1 0 obj << /FDF << /Fields 2 0 R >> >> endobj\n" +
			"2 0 obj [ << /T (a) /Kids 2 0 R >> << /T (b) /Kids 2 0 R >> << /T (c) /Kids 2 0 R >> << /T (d) /Kids 2 0 R >> ] endobj\n" +
			"trailer << /Root 1 0 R >>\n%%EOF\n"
		if _, err := ParseFDF([]byte(fdf)); err != nil {
			t.Fatalf("ParseFDF indirect array cycle: %v", err)
		}

		// Acyclic DAG of depth 16, branching 4 (4^16 if unvisited).
		var dag strings.Builder
		dag.WriteString("%FDF-1.2\n1 0 obj << /FDF << /Fields [2 0 R] >> >> endobj\n")
		for i := 2; i <= 17; i++ {
			next := i + 1
			fmt.Fprintf(&dag, "%d 0 obj << /T (n%d) /Kids [%d 0 R %d 0 R %d 0 R %d 0 R] >> endobj\n",
				i, i, next, next, next, next)
		}
		dag.WriteString("18 0 obj << /T (leaf) /V (ok) >> endobj\ntrailer << /Root 1 0 R >>\n%%EOF\n")
		fd, err := ParseFDF([]byte(dag.String()))
		if err != nil {
			t.Fatalf("ParseFDF DAG: %v", err)
		}
		if len(fd.Fields) == 0 {
			t.Error("expected leaf field parsed from DAG")
		}
	})

	t.Run("ParseXFDFDeepNestingRejected", func(t *testing.T) {
		const depth = 3000
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0"?><xfdf xmlns="http://ns.adobe.com/xfdf/"><fields>`)
		for i := 0; i < depth; i++ {
			sb.WriteString(`<field name="segment_name_padding">`)
		}
		sb.WriteString(`<value>x</value>`)
		for i := 0; i < depth; i++ {
			sb.WriteString(`</field>`)
		}
		sb.WriteString(`</fields></xfdf>`)
		if _, err := ParseXFDF([]byte(sb.String())); err == nil {
			t.Fatal("expected ParseXFDF to reject 3000-deep nested fields")
		}
	})
}

// --- Finding [183]: formWidgets hangs on indirect /Fields or /Kids array with inline cyclic dicts ---

func TestAudit183_FormWidgetsCyclicIndirectArray(t *testing.T) {
	t.Run("CyclicIndirectFieldsArray", func(t *testing.T) {
		// Previously caused 4^33 calls because inline dicts had isRef==false and len(out)==0.
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields 4 0 R >> >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
			4: "[ << /T (a) /Kids 4 0 R >> << /T (b) /Kids 4 0 R >> << /T (c) /Kids 4 0 R >> << /T (d) /Kids 4 0 R >> ]",
		}, 1)
		r := NewReaderOrFail(t, raw)
		_ = r.FormFields()
	})

	t.Run("AcyclicIndirectKidsDAG", func(t *testing.T) {
		objs := map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields 4 0 R >> >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
		}
		for i := 4; i <= 25; i++ {
			next := i + 1
			objs[i] = fmt.Sprintf("[ << /T (a) /Kids %d 0 R >> << /T (b) /Kids %d 0 R >> << /T (c) /Kids %d 0 R >> << /T (d) /Kids %d 0 R >> ]",
				next, next, next, next)
		}
		objs[26] = "[ << /T (leaf) /FT /Tx /V (hi) /Rect [0 0 10 10] >> ]"
		r := NewReaderOrFail(t, buildMinimalRawPDF(objs, 1))
		fields := r.FormFields()
		if len(fields) == 0 {
			t.Error("expected leaf field discovered")
		}
	})
}

// --- Finding [184]: textExtractor.runForm Form XObject DAG budget ---

func TestAudit184_ExtractFormXObjectDAGBudget(t *testing.T) {
	// 10-level DAG with fanout 8 -> 8^10 (>1e9) invocations if unbudgeted.
	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R " +
			"/Resources << /Font << /F1 4 0 R >> /XObject << /Fm0 10 0 R >> >> >>",
		4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		5: pdfStreamObj("", []byte("/Fm0 Do")),
	}
	for lvl := 0; lvl < 10; lvl++ {
		objNum := 10 + lvl
		nextNum := objNum + 1
		body := []byte("/Next Do /Next Do /Next Do /Next Do /Next Do /Next Do /Next Do /Next Do")
		objs[objNum] = pdfStreamObj(
			fmt.Sprintf("/Type /XObject /Subtype /Form /BBox [0 0 100 100] /Resources << /XObject << /Next %d 0 R >> >>", nextNum),
			body,
		)
	}
	// Leaf Form XObject (obj 20) draws "x".
	objs[20] = pdfStreamObj(
		"/Type /XObject /Subtype /Form /BBox [0 0 100 100] /Resources << /Font << /F1 4 0 R >> >>",
		[]byte("BT /F1 12 Tf 0 0 Td (x) Tj ET"),
	)

	r := NewReaderOrFail(t, buildMinimalRawPDF(objs, 1))
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(txt) == 0 || len(txt) > maxFormCalls {
		t.Errorf("Form DAG extraction count = %d, want in (0, %d]", len(txt), maxFormCalls)
	}
}

// --- Finding [185]: ReplaceTextFlowAcrossPages single-line paragraph overprint ---

func TestAudit185_FlowAcrossPagesSingleLineNoOverprint(t *testing.T) {
	doc := New()
	p := doc.AddPageSize(PageSize{W: 300, H: 200})
	p.SetFont(Helvetica, 12)
	p.Text(30, 50, "Short single line paragraph here.")
	src := docBytes(t, doc)

	r := NewReaderOrFail(t, src)
	u := Update(r)
	longText := "This replacement text is much longer than the original single-line paragraph " +
		"so it must wrap onto multiple distinct lines on page zero with clean 16pt vertical spacing " +
		"and then overflow cleanly onto a continuation page without overprinting line zero."
	added, err := u.ReplaceTextFlowAcrossPages(0, "Short single line paragraph here.", longText, FlowAcrossPagesOptions{
		BottomMargin: 30,
		TopMargin:    40,
		LineHeight:   16,
	})
	if err != nil {
		t.Fatalf("ReplaceTextFlowAcrossPages: %v", err)
	}
	if added < 1 {
		t.Fatalf("expected >= 1 continuation page, got %d", added)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	rOut := NewReaderOrFail(t, out.Bytes())

	// Inspect page 0 runs: must have multiple distinct Y coordinates separated by ~16pt.
	uCheck := Update(rOut)
	p0, err := uCheck.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	runs := p0.Runs()
	if len(runs) < 3 {
		t.Fatalf("expected >= 3 lines on page 0, got %d", len(runs))
	}
	for i := 1; i < len(runs); i++ {
		dy := runs[i].Y - runs[i-1].Y
		if dy < 15.0 || dy > 17.0 {
			t.Errorf("page 0 line %d->%d dy = %.2f (Y: %.2f -> %.2f), want ~16.0 (overprint bug)",
				i-1, i, dy, runs[i-1].Y, runs[i].Y)
		}
	}

	// Also verify direct TextBlock.SetText on a single-line block with SetMaxExtraLines.
	doc2 := New()
	ep, err := doc2.EditPage(NewReaderOrFail(t, src), 0)
	if err != nil {
		t.Fatal(err)
	}
	ep.SetMaxExtraLines(5)
	blocks := ep.Blocks()
	if len(blocks) != 1 {
		t.Fatalf("expected 1 block, got %d", len(blocks))
	}
	if err := blocks[0].SetText("Word one two three four five six seven eight nine ten eleven twelve"); err != nil {
		t.Fatalf("SetText: %v", err)
	}
	r2 := NewReaderOrFail(t, docBytes(t, doc2))
	u2 := Update(r2)
	p2, err := u2.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(p2.Runs()) < 2 {
		t.Fatalf("expected >= 2 wrapped lines, got %d", len(p2.Runs()))
	}
	if dy := p2.Runs()[1].Y - p2.Runs()[0].Y; dy < 10 {
		t.Errorf("single-line TextBlock.SetText overprinted: dy = %.2f", dy)
	}
}

// --- Finding [186]: Custom embedded TrueType *Font in ReplaceTextFlowAcrossPages & forms_author.go ---

func TestAudit186_EmbeddedTTFInFlowAndFormsAuthor(t *testing.T) {
	ttfFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}

	t.Run("ReplaceTextFlowAcrossPagesTTF", func(t *testing.T) {
		doc := New()
		p := doc.AddPageSize(PageSize{W: 300, H: 150})
		p.SetFont(Helvetica, 12)
		p.Text(30, 90, "Initial line one of paragraph.")
		p.Text(30, 106, "Initial line two of paragraph.")
		r := NewReaderOrFail(t, docBytes(t, doc))

		u := Update(r)
		overflow := strings.Repeat("Overflow prose rendered with embedded TrueType font. ", 12)
		added, err := u.ReplaceTextFlowAcrossPages(0, "Initial line two of paragraph.", overflow, FlowAcrossPagesOptions{
			BottomMargin: 30,
			TopMargin:    40,
			LineHeight:   16,
			Font:         ttfFont,
		})
		if err != nil || added < 1 {
			t.Fatalf("ReplaceTextFlowAcrossPages(TTF) = %d, %v", added, err)
		}
		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatal(err)
		}
		rOut := NewReaderOrFail(t, out.Bytes())
		txt1, err := rOut.PageText(1)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(txt1, "Overflow") && !strings.Contains(txt1, "TrueType") && !strings.Contains(txt1, "embedded") {
			t.Errorf("continuation page 1 TTF text blank/corrupted: %q", txt1)
		}
		img, err := rOut.RenderPage(1, RenderOpts{DPI: 72, IncludeText: true})
		if err != nil {
			t.Fatalf("RenderPage(1): %v", err)
		}
		if px := countNonWhitePixels(img); px < 50 {
			t.Errorf("continuation page 1 TTF rendered blank (%d non-white px)", px)
		}
	})

	t.Run("FormsAuthorTTF", func(t *testing.T) {
		doc := New()
		p := doc.AddPageSize(PageSize{W: 400, H: 300})
		if err := p.AddTextField("tf", 20, 20, 200, 24, FieldOptions{
			Font:  ttfFont,
			Value: "Hello TTF",
		}); err != nil {
			t.Fatal(err)
		}
		if err := p.AddChoiceField("cf", 20, 60, 200, 24, []string{"ChoiceOne", "ChoiceTwo"}, FieldOptions{
			Font:  ttfFont,
			Value: "ChoiceOne",
		}); err != nil {
			t.Fatal(err)
		}
		if err := p.AddListBox("lb", 20, 100, 200, 60, []string{"ListAlpha", "ListBeta"}, FieldOptions{
			Font: ttfFont,
		}); err != nil {
			t.Fatal(err)
		}
		if err := p.AddPushButton("btn", 20, 180, 120, 28, "SubmitTTF", nil, FieldOptions{
			Font: ttfFont,
		}); err != nil {
			t.Fatal(err)
		}

		r := NewReaderOrFail(t, docBytes(t, doc))
		annotTxt := r.annotationText(0)
		for _, want := range []string{"Hello TTF", "ChoiceOne", "ListAlpha", "ListBeta", "SubmitTTF"} {
			if !strings.Contains(annotTxt, want) {
				t.Errorf("authored TTF widget appearance missing %q; got %q", want, annotTxt)
			}
		}
		img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeText: true, IncludeVector: true, IncludeAnnotations: true})
		if err != nil {
			t.Fatalf("RenderPage(forms TTF): %v", err)
		}
		if px := countNonWhitePixels(img); px < 200 {
			t.Errorf("authored TTF form rendered too few pixels: %d", px)
		}
	})
}

// --- Finding [187]: ReplaceTextFlowAcrossPages non-zero MediaBox origin ---

func TestAudit187_FlowAcrossPagesNonZeroMediaBox(t *testing.T) {
	ttfFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	for _, tc := range []struct {
		name string
		mb   [4]float64
	}{
		{"PositiveOrigin", [4]float64{100, 200, 400, 350}},
		{"NegativeOrigin", [4]float64{-50, -80, 250, 70}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mb := tc.mb
			// Draw two lines at MediaBox-relative X=30, Y=90 and Y=106 -> PDF (mb[0]+30, mb[3]-90) and (mb[0]+30, mb[3]-106).
			content := fmt.Sprintf(
				"BT /F1 12 Tf %s %s Td (Line one of paragraph.) Tj ET\n"+
					"BT /F1 12 Tf %s %s Td (Line two of paragraph.) Tj ET\n",
				fl(mb[0]+30), fl(mb[3]-90),
				fl(mb[0]+30), fl(mb[3]-106),
			)
			raw := buildMinimalRawPDF(map[int]string{
				1: "<< /Type /Catalog /Pages 2 0 R >>",
				2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
				3: fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [%s %s %s %s] /Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>",
					fl(mb[0]), fl(mb[1]), fl(mb[2]), fl(mb[3])),
				4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
				5: pdfStreamObj("", []byte(content)),
			}, 1)

			r := NewReaderOrFail(t, raw)
			u := Update(r)
			added, err := u.ReplaceTextFlowAcrossPages(0, "Line two of paragraph.",
				"Overflow text that spills onto the continuation page and must stay inside the non-zero MediaBox.",
				FlowAcrossPagesOptions{BottomMargin: 30, TopMargin: 40, LineHeight: 16, Font: ttfFont})
			if err != nil || added < 1 {
				t.Fatalf("ReplaceTextFlowAcrossPages = %d, %v", added, err)
			}
			var out bytes.Buffer
			if _, err := u.WriteTo(&out); err != nil {
				t.Fatal(err)
			}
			rOut := NewReaderOrFail(t, out.Bytes())
			if gotMB := rOut.pages[1].mediaBox; gotMB != mb {
				t.Fatalf("continuation MediaBox = %v, want %v", gotMB, mb)
			}
			page1Content, err := rOut.pageContent(rOut.pages[1].dict)
			if err != nil {
				t.Fatal(err)
			}
			wantTd := fmt.Sprintf("%s %s Td", fl(mb[0]+30), fl(mb[3]-40))
			if !strings.Contains(string(page1Content), wantTd) {
				t.Errorf("continuation page content missing %q; got %s", wantTd, page1Content)
			}
			uCheck := Update(rOut)
			p1, err := uCheck.Page(1)
			if err != nil {
				t.Fatal(err)
			}
			if len(p1.Runs()) == 0 {
				t.Fatal("continuation page 1 has no runs")
			}
			run0 := p1.Runs()[0]
			if run0.X < 29 || run0.X > 31 || run0.Y < 39 || run0.Y > 41 {
				t.Errorf("continuation run0 at (%.2f, %.2f), want (~30, ~40) inside MediaBox", run0.X, run0.Y)
			}
			img, err := rOut.RenderPage(1, RenderOpts{DPI: 72, IncludeText: true})
			if err != nil {
				t.Fatalf("RenderPage(1): %v", err)
			}
			if px := countNonWhitePixels(img); px < 30 {
				t.Errorf("continuation page text clipped outside MediaBox (%d non-white px)", px)
			}
		})
	}
}

// --- Finding [188]: extract.go marked-content 1-byte CID /ActualText, wrapped /MCID, /Artifact, /ReversedChars ---

func TestAudit188_ExtractMarkedContentBugs(t *testing.T) {
	t.Run("OneByteCIDActualTextAndAbbrev", func(t *testing.T) {
		content := []byte("BT /F1 12 Tf 72 700 Td " +
			"/Span << /ActualText (OK) >> BDC (A) Tj EMC " +
			"/Span << /E (Expanded) >> BDC (B) Tj EMC ET")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 6 0 R /Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type0 /BaseFont /Mincho /Encoding /90ms-RKSJ-H /DescendantFonts [5 0 R] >>",
			5: "<< /Type /Font /Subtype /CIDFontType2 /BaseFont /Mincho /CIDSystemInfo << /Registry (Adobe) /Ordering (Japan1) /Supplement 2 >> /DW 500 >>",
			6: pdfStreamObj("", content),
		}, 1)
		r := NewReaderOrFail(t, raw)
		plain, err := r.PageText(0)
		if err != nil {
			t.Fatal(err)
		}
		if plain != "OKB" {
			t.Errorf("PageText = %q, want %q", plain, "OKB")
		}
		exp, err := r.PageTextWithOptions(0, ExtractOpts{ExpandAbbreviations: true})
		if err != nil {
			t.Fatal(err)
		}
		if exp != "OKExpanded" {
			t.Errorf("PageTextWithOptions(ExpandAbbreviations) = %q, want %q", exp, "OKExpanded")
		}
	})

	t.Run("ActualTextAndReversedCharsWrappingMCID", func(t *testing.T) {
		content := []byte("BT /F1 12 Tf 72 700 Td " +
			"/Span << /ActualText (WrappedActual) >> BDC /P << /MCID 1 >> BDC (xyz) Tj EMC EMC " +
			"0 -20 Td " +
			"/ReversedChars BMC /P << /MCID 2 >> BDC (olleh) Tj EMC EMC ET")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: pdfStreamObj("", content),
		}, 1)
		r := NewReaderOrFail(t, raw)
		mcids := r.pageMCIDText(0)
		if mcids[1] != "WrappedActual" {
			t.Errorf("MCID 1 = %q, want %q", mcids[1], "WrappedActual")
		}
		if mcids[2] != "hello" {
			t.Errorf("MCID 2 = %q, want %q", mcids[2], "hello")
		}
	})

	t.Run("NestedArtifactExcludedFromMCID", func(t *testing.T) {
		content := []byte("BT /F1 12 Tf 72 700 Td " +
			"/P << /MCID 3 >> BDC (Before) Tj /Artifact BMC (PageHeader) Tj EMC (After) Tj EMC ET")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: pdfStreamObj("", content),
		}, 1)
		r := NewReaderOrFail(t, raw)
		mcids := r.pageMCIDText(0)
		if strings.Contains(mcids[3], "PageHeader") {
			t.Errorf("nested /Artifact leaked into MCID 3: %q", mcids[3])
		}
		if !strings.Contains(mcids[3], "Before") || !strings.Contains(mcids[3], "After") {
			t.Errorf("MCID 3 missing body text: %q", mcids[3])
		}
		// PageText (non-MCID mode) still extracts the artifact text.
		pageTxt, err := r.PageText(0)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pageTxt, "PageHeader") {
			t.Errorf("PageText dropped visible /Artifact text: %q", pageTxt)
		}
	})

	t.Run("ReversedCharsSpacesAndNewlines", func(t *testing.T) {
		// Same line with a word gap, then a second line.
		content := []byte("BT /F1 12 Tf 72 700 Td " +
			"/ReversedChars BMC (dlrow) Tj 60 0 Td (olleh) Tj 0 -16 Td (owt) Tj EMC ET")
		raw := buildMinimalRawPDF(map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>",
			4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			5: pdfStreamObj("", content),
		}, 1)
		r := NewReaderOrFail(t, raw)
		got, err := r.PageText(0)
		if err != nil {
			t.Fatal(err)
		}
		if got != "hello world\ntwo" {
			t.Errorf("/ReversedChars PageText = %q, want %q", got, "hello world\ntwo")
		}
	})
}

// --- Finding [189]: Multi-select FDF/XFDF round-trips, ParseFDF streams, ParseXFDF literal "Off" ---

func TestAudit189_MultiSelectRoundTripFDFStreamsAndXFDFOff(t *testing.T) {
	t.Run("MultiSelectFDFAndXFDFRoundTrip", func(t *testing.T) {
		buildBlank := func() []byte {
			doc := New()
			p := doc.AddPage()
			if err := p.AddListBox("tags", 50, 50, 140, 70, []string{"Alpha", "Beta", "Gamma"}, FieldOptions{
				MultiSelect: true,
			}); err != nil {
				t.Fatal(err)
			}
			return docBytes(t, doc)
		}

		rBlank := NewReaderOrFail(t, buildBlank())
		filledDoc := New()
		if _, err := filledDoc.FillFormInteractive(rBlank, map[string]string{
			"tags": "Alpha\nGamma",
		}); err != nil {
			t.Fatalf("FillFormInteractive: %v", err)
		}
		rFilled := NewReaderOrFail(t, docBytes(t, filledDoc))
		fields := rFilled.FormFields()
		if len(fields) != 1 || fields[0].Value != "Alpha\nGamma" {
			t.Fatalf("FormFields after FillFormInteractive = %+v, want Value=\"Alpha\\nGamma\"", fields)
		}

		// FDF round-trip.
		var fdfBuf bytes.Buffer
		if err := rFilled.ExportFDF(&fdfBuf, "form.pdf"); err != nil {
			t.Fatalf("ExportFDF: %v", err)
		}
		if !strings.Contains(fdfBuf.String(), "[(Alpha) (Gamma)]") {
			t.Errorf("ExportFDF did not write array /V: %s", fdfBuf.String())
		}
		fdFDF, err := ParseFDF(fdfBuf.Bytes())
		if err != nil {
			t.Fatalf("ParseFDF: %v", err)
		}
		if fdFDF.Fields["tags"] != "Alpha\nGamma" {
			t.Errorf("ParseFDF tags = %q, want %q", fdFDF.Fields["tags"], "Alpha\nGamma")
		}
		uFDF := Update(NewReaderOrFail(t, buildBlank()))
		if err := uFDF.ImportFDF(fdfBuf.Bytes()); err != nil {
			t.Fatalf("ImportFDF multi-select failed: %v", err)
		}
		var outFDF bytes.Buffer
		if _, err := uFDF.WriteTo(&outFDF); err != nil {
			t.Fatal(err)
		}
		if got := NewReaderOrFail(t, outFDF.Bytes()).FormFields()[0].Value; got != "Alpha\nGamma" {
			t.Errorf("after ImportFDF tags = %q, want %q", got, "Alpha\nGamma")
		}

		// XFDF round-trip.
		var xfdfBuf bytes.Buffer
		if err := rFilled.ExportXFDF(&xfdfBuf, "form.pdf"); err != nil {
			t.Fatalf("ExportXFDF: %v", err)
		}
		if !strings.Contains(xfdfBuf.String(), "<value>Alpha</value>") || !strings.Contains(xfdfBuf.String(), "<value>Gamma</value>") {
			t.Errorf("ExportXFDF did not write repeated <value> elements: %s", xfdfBuf.String())
		}
		fdXFDF, err := ParseXFDF(xfdfBuf.Bytes())
		if err != nil {
			t.Fatalf("ParseXFDF: %v", err)
		}
		if fdXFDF.Fields["tags"] != "Alpha\nGamma" {
			t.Errorf("ParseXFDF tags = %q, want %q", fdXFDF.Fields["tags"], "Alpha\nGamma")
		}
		uXFDF := Update(NewReaderOrFail(t, buildBlank()))
		if err := uXFDF.ImportXFDF(xfdfBuf.Bytes()); err != nil {
			t.Fatalf("ImportXFDF multi-select failed: %v", err)
		}
		var outXFDF bytes.Buffer
		if _, err := uXFDF.WriteTo(&outXFDF); err != nil {
			t.Fatal(err)
		}
		if got := NewReaderOrFail(t, outXFDF.Bytes()).FormFields()[0].Value; got != "Alpha\nGamma" {
			t.Errorf("after ImportXFDF tags = %q, want %q", got, "Alpha\nGamma")
		}
	})

	t.Run("ParseFDFWithLeadingBinaryStreamAndStreamV", func(t *testing.T) {
		// Binary FlateDecode stream BEFORE /FDF catalog AND a FlateDecode /V text stream!
		junkBinary := mustFlate([]byte("<<<((()))binary stream payload before catalog>>>"))
		noteCompressed := mustFlate([]byte("Long form note stored in a compressed FDF stream"))
		var fdf bytes.Buffer
		fdf.WriteString("%FDF-1.2\n%\xe2\xe3\xcf\xd3\n")
		fmt.Fprintf(&fdf, "3 0 obj\n<< /Filter /FlateDecode /Length %d >>\nstream\n", len(junkBinary))
		fdf.Write(junkBinary)
		fdf.WriteString("\nendstream\nendobj\n")
		fmt.Fprintf(&fdf, "2 0 obj\n<< /Filter /FlateDecode /Length %d >>\nstream\n", len(noteCompressed))
		fdf.Write(noteCompressed)
		fdf.WriteString("\nendstream\nendobj\n")
		fdf.WriteString("1 0 obj\n<< /FDF << /Fields [ << /T (notes) /V 2 0 R >> << /T (tags) /V [(One) (Two)] >> ] >> >>\nendobj\n")
		fdf.WriteString("trailer\n<< /Root 1 0 R >>\n%%EOF\n")

		fd, err := ParseFDF(fdf.Bytes())
		if err != nil {
			t.Fatalf("ParseFDF with streams failed: %v", err)
		}
		if fd.Fields["notes"] != "Long form note stored in a compressed FDF stream" {
			t.Errorf("ParseFDF stream /V = %q", fd.Fields["notes"])
		}
		if fd.Fields["tags"] != "One\nTwo" {
			t.Errorf("ParseFDF array /V = %q", fd.Fields["tags"])
		}
	})

	t.Run("ParseXFDFPreservesLiteralOff", func(t *testing.T) {
		xfdf := `<?xml version="1.0" encoding="UTF-8"?>
<xfdf xmlns="http://ns.adobe.com/xfdf/">
  <fields>
    <field name="power_text"><value>Off</value></field>
    <field name="mode_choice"><value>Off</value></field>
    <field name="agree_box"><value>Off</value></field>
  </fields>
</xfdf>`
		fd, err := ParseXFDF([]byte(xfdf))
		if err != nil {
			t.Fatalf("ParseXFDF: %v", err)
		}
		if fd.Fields["power_text"] != "Off" {
			t.Errorf("ParseXFDF wiped literal Off on text field: got %q", fd.Fields["power_text"])
		}
		if fd.Fields["mode_choice"] != "Off" {
			t.Errorf("ParseXFDF wiped literal Off on choice field: got %q", fd.Fields["mode_choice"])
		}

		// Applying via FillFormInteractive preserves "Off" on text/choice and unchecks checkbox.
		doc := New()
		p := doc.AddPage()
		_ = p.AddTextField("power_text", 20, 20, 100, 20, FieldOptions{Value: "On"})
		_ = p.AddChoiceField("mode_choice", 20, 50, 100, 20, []string{"On", "Off"}, FieldOptions{Value: "On"})
		_ = p.AddCheckbox("agree_box", 20, 80, 16, FieldOptions{Selected: true})
		r0 := NewReaderOrFail(t, docBytes(t, doc))

		outDoc := New()
		if _, err := outDoc.FillFormInteractive(r0, fd.Fields); err != nil {
			t.Fatalf("FillFormInteractive: %v", err)
		}
		byName := map[string]FormField{}
		for _, f := range NewReaderOrFail(t, docBytes(t, outDoc)).FormFields() {
			byName[f.Name] = f
		}
		if byName["power_text"].Value != "Off" {
			t.Errorf("power_text = %q, want Off", byName["power_text"].Value)
		}
		if byName["mode_choice"].Value != "Off" {
			t.Errorf("mode_choice = %q, want Off", byName["mode_choice"].Value)
		}
		if byName["agree_box"].Value != "" {
			t.Errorf("agree_box = %q, want empty (unselected)", byName["agree_box"].Value)
		}
	})
}

// --- Finding [190]: FillFormInteractive Combo flag vs height heuristic and stale /I on clear ---

func TestAudit190_ComboBoxFlagAndStaleIndexClear(t *testing.T) {
	doc := New()
	p := doc.AddPage()
	// Tall Combo Box (height 80 >> size*2.2) — MUST render as Combo Box, NOT List Box!
	if err := p.AddChoiceField("tall_combo", 40, 40, 140, 80, []string{"One", "Two", "Three"}, FieldOptions{
		Value: "One",
	}); err != nil {
		t.Fatal(err)
	}
	// Short List Box (height 18 < size*2.2) — MUST render as List Box, NOT Combo Box!
	if err := p.AddListBox("short_list", 40, 140, 140, 18, []string{"Alpha", "Beta"}, FieldOptions{}); err != nil {
		t.Fatal(err)
	}
	r0 := NewReaderOrFail(t, docBytes(t, doc))

	// Fill tall_combo with "Two" and short_list with "Alpha".
	filled1 := New()
	if _, err := filled1.FillFormInteractive(r0, map[string]string{
		"tall_combo": "Two",
		"short_list": "Alpha",
	}); err != nil {
		t.Fatalf("FillFormInteractive #1: %v", err)
	}
	r1 := NewReaderOrFail(t, docBytes(t, filled1))

	apCombo := decodeWidgetAPNormal(t, r1, "tall_combo")
	if strings.Contains(apCombo, "0.78 0.87 0.98 rg") || strings.Contains(apCombo, "(One)") || strings.Contains(apCombo, "(Three)") {
		t.Errorf("tall Combo Box misclassified as List Box: %s", apCombo)
	}
	if !strings.Contains(apCombo, "(Two) Tj") {
		t.Errorf("tall Combo Box missing selected value Two: %s", apCombo)
	}

	apList := decodeWidgetAPNormal(t, r1, "short_list")
	if !strings.Contains(apList, "0.78 0.87 0.98 rg") {
		t.Errorf("short List Box did not render list selection bar: %s", apList)
	}

	// Verify /I was set on tall_combo in r1, then clear it to "" and verify stale /I is deleted.
	var foundI bool
	for _, w := range r1.formWidgets() {
		if w.field.Name == "tall_combo" && w.fieldD["I"] != nil {
			foundI = true
		}
	}
	if !foundI {
		t.Fatal("expected /I to be set after selecting Two")
	}

	cleared := New()
	if _, err := cleared.FillFormInteractive(r1, map[string]string{
		"tall_combo": "",
	}); err != nil {
		t.Fatalf("FillFormInteractive clear: %v", err)
	}
	r2 := NewReaderOrFail(t, docBytes(t, cleared))
	for _, w := range r2.formWidgets() {
		if w.field.Name == "tall_combo" {
			if w.field.Value != "" {
				t.Errorf("cleared tall_combo Value = %q, want empty", w.field.Value)
			}
			if w.fieldD["I"] != nil {
				t.Errorf("cleared tall_combo retained stale /I: %v", w.fieldD["I"])
			}
		}
	}
}

// --- Finding [204]: Redact and Pseudonymize leak PDF 2.0 /AF Associated Files, /StructTreeRoot /Alt, and /Outlines ---

func buildPDF20AllSixAFLocationsDoc(t *testing.T, secret string) ([]byte, string) {
	t.Helper()
	doc := New()
	doc.SetPDF20()
	doc.EnableTagging("en-US")
	// 1. Catalog /AF
	doc.AttachAssociated("catalog.txt", []byte("catalog "+secret), "text/plain", AFData, "Catalog AF "+secret)

	p := doc.AddPage()
	// 2. Page /AF
	p.AttachAssociated("page.txt", []byte("page "+secret), "text/plain", AFSource, "Page AF")
	p.SetFont(Helvetica, 12)

	// 3. StructElem /AF + StructElem /Alt + /ActualText
	tag := p.BeginTag("P", TagOptions{
		Alt:        "Alt text with " + secret,
		ActualText: "Actual text with " + secret,
		AssociatedFiles: []AssociatedFileSpec{{
			Name:         "struct.json",
			Data:         []byte(`{"secret":"` + secret + `"}`),
			MIMEType:     "application/json",
			Relationship: AFData,
		}},
	})
	_ = tag
	// 4. MarkedContent /AF
	p.BeginAssociatedFile(AssociatedFileSpec{
		Name:         "mc.csv",
		Data:         []byte("col\n" + secret + "\n"),
		MIMEType:     "text/csv",
		Relationship: AFSupplement,
	})
	p.Text(72, 72, "Visible line containing "+secret+" here.")
	p.EndAssociatedFile()
	p.EndTag()

	// Outline carrying secret
	doc.AddOutline(nil, "Bookmark about "+secret, p, 72)

	// Image XObject and Annotation for /AF 5 & 6
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	imgID, err := doc.AddImage(img)
	if err != nil {
		t.Fatal(err)
	}
	p.DrawImage(imgID, 72, 120, 20, 20)
	p.AddNote(72, 160, "Clean note", NoteOptions{})

	r0 := NewReaderOrFail(t, docBytes(t, doc))
	imgs, err := r0.PageImages(0)
	if err != nil || len(imgs) == 0 {
		t.Fatalf("PageImages: %v", err)
	}
	imgName := string(imgs[0].Name)
	u := Update(r0)
	// 5. XObject /AF
	if err := u.AttachXObjectAssociatedFile(0, imgName, AssociatedFileSpec{
		Name:         "xobj.xml",
		Data:         []byte("<x>" + secret + "</x>"),
		MIMEType:     "application/xml",
		Relationship: AFAlternative,
	}); err != nil {
		t.Fatalf("AttachXObjectAssociatedFile: %v", err)
	}
	// 6. Annotation /AF
	if err := u.AttachAnnotationAssociatedFile(0, 0, AssociatedFileSpec{
		Name:         "annot.txt",
		Data:         []byte("annot " + secret),
		MIMEType:     "text/plain",
		Relationship: AFSupplement,
	}); err != nil {
		t.Fatalf("AttachAnnotationAssociatedFile: %v", err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), imgName
}

func TestAudit204_RedactAndPseudonymizePDF20AFAndStructOutlines(t *testing.T) {
	const secret = "CONFIDENTIAL_XYZ"
	src, imgName := buildPDF20AllSixAFLocationsDoc(t, secret)

	t.Run("CheckRemovedAndCheckAttachmentsDetectLeaks", func(t *testing.T) {
		r := NewReaderOrFail(t, src)
		rd := Redact(r)
		rd.Text(secret)
		if err := rd.checkAttachments(src); err == nil {
			t.Error("checkAttachments failed to detect secret inside PDF 2.0 /AF streams")
		}
		if err := rd.checkRemoved(src); err == nil {
			t.Error("checkRemoved failed to detect secret in unredacted PDF")
		}
		// Document with secret ONLY in /Outlines and /StructTreeRoot /Alt:
		docOnly := New()
		docOnly.EnableTagging("en")
		p := docOnly.AddPage()
		p.SetFont(Helvetica, 12)
		p.BeginTag("Figure", TagOptions{Alt: "Diagram of " + secret})
		p.Text(72, 72, "Harmless caption")
		p.EndTag()
		docOnly.AddOutline(nil, "Outline "+secret, p, 72)
		onlyBytes := docBytes(t, docOnly)
		rdOnly := Redact(NewReaderOrFail(t, onlyBytes))
		rdOnly.Text(secret)
		if err := rdOnly.checkRemoved(onlyBytes); err == nil {
			t.Error("checkRemoved missed secret in /StructTreeRoot /Alt and /Outlines")
		}
	})

	t.Run("RedactStripsAll6AFLocationsAndStructOutlines", func(t *testing.T) {
		r := NewReaderOrFail(t, src)
		rd := Redact(r)
		rd.Text(secret)
		var out bytes.Buffer
		if _, err := rd.WriteTo(&out); err != nil {
			t.Fatalf("Redact.WriteTo: %v", err)
		}
		res := out.Bytes()
		if bytes.Contains(res, []byte(secret)) {
			t.Error("secret survived in redacted PDF raw bytes")
		}
		rOut := NewReaderOrFail(t, res)
		if af := rOut.AssociatedFiles(); len(af) != 0 {
			t.Errorf("Catalog /AF survived: %+v", af)
		}
		if af, _ := rOut.PageAssociatedFiles(0); len(af) != 0 {
			t.Errorf("Page /AF survived: %+v", af)
		}
		if af, _ := rOut.MarkedContentAssociatedFiles(0); len(af) != 0 {
			t.Errorf("MarkedContent /AF survived: %+v", af)
		}
		if af, _ := rOut.XObjectAssociatedFiles(0, imgName); len(af) != 0 {
			t.Errorf("XObject /AF survived: %+v", af)
		}
		if annots, _ := rOut.Annotations(0); len(annots) > 0 && len(annots[0].AssociatedFiles) != 0 {
			t.Errorf("Annotation /AF survived: %+v", annots[0].AssociatedFiles)
		}
		for _, n := range rOut.Structure() {
			if len(n.AssociatedFiles) != 0 {
				t.Errorf("StructElem /AF survived on root: %+v", n.AssociatedFiles)
			}
			for _, ch := range n.Children {
				if len(ch.AssociatedFiles) != 0 {
					t.Errorf("StructElem /AF survived on child: %+v", ch.AssociatedFiles)
				}
			}
		}
		if st := rOut.StructText(); strings.Contains(st, secret) {
			t.Errorf("secret survived in StructText: %q", st)
		}
		if os := outlineStrings(rOut); strings.Contains(os, secret) {
			t.Errorf("secret survived in Outlines: %q", os)
		}
	})

	t.Run("RedactPatternScrubsStructAndOutlines", func(t *testing.T) {
		doc := New()
		doc.EnableTagging("en")
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.BeginTag("P", TagOptions{Alt: "Case ID-987654", ActualText: "Case ID-987654"})
		p.Text(72, 72, "Case ID-987654")
		p.EndTag()
		doc.AddOutline(nil, "Ref ID-987654", p, 72)

		r := NewReaderOrFail(t, docBytes(t, doc))
		rd := Redact(r)
		rd.Pattern(regexp.MustCompile(`ID-\d{6}`))
		var out bytes.Buffer
		if _, err := rd.WriteTo(&out); err != nil {
			t.Fatalf("Redact(Pattern).WriteTo: %v", err)
		}
		if bytes.Contains(out.Bytes(), []byte("ID-987654")) {
			t.Error("pattern match survived in redacted PDF")
		}
	})

	t.Run("PseudonymizeStripsAll6AFLocationsAndFindResidueDetectsAF", func(t *testing.T) {
		// Verify findResidue detects secret inside /AF on an unredacted PDF.
		docAF := New()
		docAF.SetPDF20()
		docAF.AttachAssociated("leak.txt", []byte("inside af "+secret), "text/plain", AFData, "")
		pAF := docAF.AddPage()
		pAF.SetFont(Helvetica, 12)
		pAF.Text(72, 72, "Clean page text")
		rAF := NewReaderOrFail(t, docBytes(t, docAF))
		where, err := findResidue(rAF, []Pseudonym{{From: secret, To: "[TOK]"}})
		if err != nil {
			t.Fatal(err)
		}
		if where == "" {
			t.Error("findResidue failed to detect secret in /AF associated file")
		}

		// Pseudonymize a full 6-location /AF PDF 2.0 document.
		r := NewReaderOrFail(t, src)
		var out bytes.Buffer
		if _, err := Pseudonymize(r, &out, []Pseudonym{{From: secret, To: "[TOKEN_1]", FitWidth: true}}); err != nil {
			t.Fatalf("Pseudonymize: %v", err)
		}
		res := out.Bytes()
		if bytes.Contains(res, []byte(secret)) {
			t.Error("secret survived in pseudonymized PDF raw bytes")
		}
		rOut := NewReaderOrFail(t, res)
		if len(rOut.AssociatedFiles()) != 0 {
			t.Error("Catalog /AF survived Pseudonymize")
		}
		if af, _ := rOut.PageAssociatedFiles(0); len(af) != 0 {
			t.Error("Page /AF survived Pseudonymize")
		}
		if af, _ := rOut.MarkedContentAssociatedFiles(0); len(af) != 0 {
			t.Error("MarkedContent /AF survived Pseudonymize")
		}
		if af, _ := rOut.XObjectAssociatedFiles(0, imgName); len(af) != 0 {
			t.Error("XObject /AF survived Pseudonymize")
		}
		if annots, _ := rOut.Annotations(0); len(annots) > 0 && len(annots[0].AssociatedFiles) != 0 {
			t.Error("Annotation /AF survived Pseudonymize")
		}
	})
}
