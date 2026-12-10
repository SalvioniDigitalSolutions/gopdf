package gopdf

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"os"
	"strings"
	"testing"
)

// onePageTextPDF returns a one-page PDF that shows text in font object
// 4, written as fontObj; fontFile, when not nil, is embedded as its
// /FontFile2.
func onePageTextPDF(fontObj string, fontFile []byte) []byte {
	content := "BT /F1 24 Tf 20 200 Td (Born digital text page) Tj ET"
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 300] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		fontObj,
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
	}
	if fontFile != nil {
		var z bytes.Buffer
		zw := zlib.NewWriter(&z)
		zw.Write(fontFile)
		zw.Close()
		objs = append(objs,
			"<< /Type /FontDescriptor /FontName /ArialMT /Flags 32 /FontBBox [-665 -325 2000 1006] /ItalicAngle 0 /Ascent 905 /Descent -212 /CapHeight 716 /StemV 80 /FontFile2 7 0 R >>",
			fmt.Sprintf("<< /Length %d /Length1 %d /Filter /FlateDecode >>\nstream\n%s\nendstream", z.Len(), len(fontFile), z.Bytes()))
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")
	offs := make([]int, len(objs))
	for i, o := range objs {
		offs[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	x := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, x)
	return b.Bytes()
}

const embeddedArialDict = "<< /Type /Font /Subtype /TrueType /BaseFont /ArialMT /FirstChar 32 /LastChar 32 /Widths [278] /Encoding /WinAnsiEncoding /FontDescriptor 6 0 R >>"

// TestPDFADamagedFontsAreRefused: a font object that is not a dictionary,
// and an embedded font program that is cut off or not a font at all,
// counted as embedded fonts: PDF/A output that carried them was reported
// verified, though no reader can draw its text (Poppler: "font resource
// is not a dictionary", "Embedded font file may be invalid").
func TestPDFADamagedFontsAreRefused(t *testing.T) {
	ttf, err := os.ReadFile(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	junk := make([]byte, 20000)
	for i := range junk {
		junk[i] = byte(i*37 + 11)
	}
	for _, tc := range []struct {
		name, src, issue, refusal string
	}{
		{"not a dictionary", string(onePageTextPDF("s </Type /Font /Subtype /Type1 /BaseFont /Helvetica >>", nil)),
			"/F1 is not a font dictionary", "imported font /F1 is not a font dictionary"},
		{"cut off", string(onePageTextPDF(embeddedArialDict, ttf[:3000])),
			"its /FontFile2 is cut off inside its", "is damaged: its /FontFile2 is cut off"},
		{"not a font", string(onePageTextPDF(embeddedArialDict, junk)),
			"does not start as a TrueType or OpenType program", "is damaged: its /FontFile2 does not start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewReaderOrFail(t, []byte(tc.src))
			found := false
			for _, is := range r.CheckPDFA(PDFA2b) {
				if strings.Contains(is.String(), tc.issue) {
					found = true
				}
			}
			if !found {
				t.Errorf("CheckPDFA = %v, want an issue containing %q", r.CheckPDFA(PDFA2b), tc.issue)
			}
			for _, verify := range []bool{true, false} {
				_, _, err := ConvertScannedBytes([]byte(tc.src), ScanConvertOptions{
					Mode: ConvertSearchable, PDFA: PDFA2b, NoVerify: !verify,
					OCR: &e2eStaticOCR{refW: 100, refH: 100},
				})
				if err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Errorf("verify=%v: PDF/A conversion err = %v, want %q", verify, err, tc.refusal)
				}
			}
		})
	}
}

// TestPDFASoundFontProgramsPass: the program check must not refuse fonts
// readers draw: the whole TrueType program, an OpenType/CFF program as
// gopdf embeds it, and a TrueType font whose font object is a reference
// to nothing (an absent entry).
func TestPDFASoundFontProgramsPass(t *testing.T) {
	ttf, err := os.ReadFile(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	if p := sfntProgramProblem(ttf); p != "" {
		t.Errorf("whole TrueType program: %s", p)
	}
	srcs := map[string][]byte{
		"embedded TrueType": onePageTextPDF(embeddedArialDict, ttf),
		"absent font":       onePageTextPDF("null", nil),
	}
	for _, path := range []string{testFontPath(t), "/System/Library/Fonts/Supplemental/STIXGeneral.otf"} {
		f, err := LoadFont(path)
		if err != nil {
			continue
		}
		doc := New()
		p := doc.AddPageSize(A4)
		p.SetFont(f, 18)
		p.Text(50, 700, "Sound embedded font")
		srcs["gopdf "+path] = docBytes(t, doc)
	}
	for name, src := range srcs {
		r := NewReaderOrFail(t, src)
		for _, is := range r.CheckPDFA(PDFA2b) {
			if s := is.String(); strings.Contains(s, "font programs must be valid") || strings.Contains(s, "not a font dictionary") {
				t.Errorf("%s: %s", name, s)
			}
		}
	}
}

func TestType1ProgramProblem(t *testing.T) {
	for _, tc := range []struct {
		data   string
		l1, l2 int
		ok     bool
	}{
		{"%!PS-AdobeFont-1.0: X\n...eexec....", 20, 5, true},
		{"\x80\x01....%!FontType1", 6, 0, true},
		{"garbage", 3, 0, false},
		{"%!PS-AdobeFont-1.0", 10, 50, false},
	} {
		if got := type1ProgramProblem([]byte(tc.data), tc.l1, tc.l2) == ""; got != tc.ok {
			t.Errorf("type1ProgramProblem(%q, %d, %d) ok = %v, want %v", tc.data, tc.l1, tc.l2, got, tc.ok)
		}
	}
}
