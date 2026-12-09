package gopdf

import (
	"bytes"
	"compress/zlib"
	"crypto/md5"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// reviewCryptPDF assembles a classic-xref PDF from object bodies. A body
// of the form "STREAM:<dict>|<data>" becomes a Flate-compressed stream,
// so nothing in it can be found by searching the file's raw bytes.
func reviewCryptPDF(t *testing.T, objs map[int]string, trailerExtra string) []byte {
	t.Helper()
	var nums []int
	for n := range objs {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	var out bytes.Buffer
	out.WriteString("%PDF-1.7\n")
	offs := map[int]int{}
	for _, n := range nums {
		offs[n] = out.Len()
		body := objs[n]
		if rest, ok := strings.CutPrefix(body, "RAWSTREAM:"); ok {
			dict, data, _ := strings.Cut(rest, "|")
			fmt.Fprintf(&out, "%d 0 obj\n<<%s /Length %d>>\nstream\n%s\nendstream\nendobj\n", n, dict, len(data), data)
			continue
		}
		if rest, ok := strings.CutPrefix(body, "STREAM:"); ok {
			dict, data, _ := strings.Cut(rest, "|")
			var z bytes.Buffer
			zw := zlib.NewWriter(&z)
			zw.Write([]byte(data))
			zw.Close()
			fmt.Fprintf(&out, "%d 0 obj\n<<%s /Filter /FlateDecode /Length %d>>\nstream\n", n, dict, z.Len())
			out.Write(z.Bytes())
			out.WriteString("\nendstream\nendobj\n")
			continue
		}
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", n, body)
	}
	size := nums[len(nums)-1] + 1
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", size)
	for n := 1; n < size; n++ {
		if off, ok := offs[n]; ok {
			fmt.Fprintf(&out, "%010d 00000 n \n", off)
		} else {
			out.WriteString("0000000000 65535 f \n")
		}
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R%s >>\nstartxref\n%d\n%%%%EOF\n", size, trailerExtra, xref)
	return out.Bytes()
}

// reviewCryptBase returns the objects of a one-page document that draws
// "Hello SECRETNAME world" with Helvetica. pageExtra goes into the page
// dictionary, resExtra into its resources, catExtra into the catalog.
func reviewCryptBase(content, catExtra, pageExtra, resExtra string) map[int]string {
	return map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R" + catExtra + " >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >>" +
			resExtra + " >> /Contents 5 0 R" + pageExtra + " >>",
		4: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		5: "STREAM:|BT /F1 12 Tf 72 700 Td (Hello SECRETNAME world) Tj ET\n" + content,
	}
}

// reviewCryptRedact redacts the literal SECRETNAME and returns the output.
func reviewCryptRedact(t *testing.T, data []byte, setup func(*Redactor)) []byte {
	t.Helper()
	r, err := NewReader(data)
	if err != nil {
		t.Fatal(err)
	}
	rd := Redact(r)
	rd.Text("SECRETNAME")
	if setup != nil {
		setup(rd)
	}
	var buf bytes.Buffer
	if _, err := rd.WriteTo(&buf); err != nil {
		t.Fatalf("redaction failed: %v", err)
	}
	return buf.Bytes()
}

// reviewCryptLeaks searches every object of out, with its streams
// decoded, for secret, and names the objects that still hold it.
func reviewCryptLeaks(t *testing.T, out []byte, secret string) []string {
	t.Helper()
	r, err := NewReader(out)
	if err != nil {
		t.Fatal(err)
	}
	var where []string
	if bytes.Contains(out, []byte(secret)) {
		where = append(where, "raw file bytes")
	}
	for num := 1; num <= r.maxObjectNumber(); num++ {
		obj, err := r.object(num)
		if err != nil || obj == nil {
			continue
		}
		if stm, ok := obj.(*rawStream); ok {
			data, err := r.decodeStream(stm.dict, stm.data)
			if err == nil && bytes.Contains(data, []byte(secret)) {
				where = append(where, fmt.Sprintf("stream %d: %q", num, data))
			}
			continue
		}
		var buf bytes.Buffer
		writeValue(&buf, obj, &writeCtx{})
		if bytes.Contains(buf.Bytes(), []byte(secret)) {
			where = append(where, fmt.Sprintf("object %d", num))
		}
	}
	return where
}

// A form XObject a page lists in its resources but never paints still
// ships, with its text, in the redacted file.
func TestReviewCryptRedactUnpaintedFormLeak(t *testing.T) {
	objs := reviewCryptBase("", "", "", " /XObject << /Fm2 6 0 R >>")
	objs[6] = "STREAM:/Type /XObject /Subtype /Form /BBox [0 0 300 50] /Resources << /Font << /F1 4 0 R >> >>|" +
		"BT /F1 12 Tf 10 10 Td (Unused form SECRETNAME) Tj ET"
	out := reviewCryptRedact(t, reviewCryptPDF(t, objs, ""), nil)
	if leaks := reviewCryptLeaks(t, out, "SECRETNAME"); len(leaks) > 0 {
		t.Fatalf("redacted text survives: %v", leaks)
	}
}

// The luminosity group of a soft mask is drawn — its text becomes the
// shape of what it masks — but no page scan descends into it.
func TestReviewCryptRedactSoftMaskGroupLeak(t *testing.T) {
	objs := reviewCryptBase("q /GS1 gs 0 0 1 rg 72 300 300 100 re f Q", "", "",
		" /ExtGState << /GS1 7 0 R >>")
	objs[7] = "<< /Type /ExtGState /SMask << /S /Luminosity /G 6 0 R >> >>"
	objs[6] = "STREAM:/Type /XObject /Subtype /Form /Group << /S /Transparency /CS /DeviceGray >> " +
		"/BBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >>|" +
		"1 g BT /F1 30 Tf 72 320 Td (mask SECRETNAME) Tj ET"
	out := reviewCryptRedact(t, reviewCryptPDF(t, objs, ""), nil)
	if leaks := reviewCryptLeaks(t, out, "SECRETNAME"); len(leaks) > 0 {
		t.Fatalf("redacted text survives: %v", leaks)
	}
}

// XMP may be compressed; a filtered packet was skipped by the scrub, so
// with StripMetadata(false) the catalog's packet kept the value, and the
// page-level packet kept it even with the default settings.
func TestReviewCryptRedactCompressedXMPLeak(t *testing.T) {
	objs := reviewCryptBase("", " /Metadata 6 0 R", " /Metadata 7 0 R", "")
	objs[6] = "STREAM:/Type /Metadata /Subtype /XML|<x:xmpmeta><dc:title>SECRETNAME</dc:title></x:xmpmeta>"
	objs[7] = "STREAM:/Type /Metadata /Subtype /XML|<x:xmpmeta>page SECRETNAME</x:xmpmeta>"
	data := reviewCryptPDF(t, objs, "")
	for _, keep := range []bool{false, true} {
		out := reviewCryptRedact(t, data, func(rd *Redactor) { rd.StripMetadata(!keep) })
		if leaks := reviewCryptLeaks(t, out, "SECRETNAME"); len(leaks) > 0 {
			t.Errorf("keepMetadata=%v: redacted text survives: %v", keep, leaks)
		}
	}
}

// A document-level script given as a stream (/JS stream) kept the value
// when metadata (and with it the scripts) was kept; a /JS string was
// already scrubbed.
func TestReviewCryptRedactJavaScriptStreamLeak(t *testing.T) {
	objs := reviewCryptBase("", " /Names << /JavaScript 6 0 R >>", "", "")
	objs[6] = "<< /Names [(js1) 7 0 R] >>"
	objs[7] = "<< /S /JavaScript /JS 8 0 R >>"
	objs[8] = "STREAM:|var who = 'SECRETNAME';"
	out := reviewCryptRedact(t, reviewCryptPDF(t, objs, ""), func(rd *Redactor) { rd.StripMetadata(false) })
	if leaks := reviewCryptLeaks(t, out, "SECRETNAME"); len(leaks) > 0 {
		t.Fatalf("redacted text survives: %v", leaks)
	}
}

// A comment in the page's content stream draws nothing, and was copied
// into the rewritten content with the value in it.
func TestReviewCryptRedactContentCommentLeak(t *testing.T) {
	objs := reviewCryptBase("% drafted for SECRETNAME\nBT /F1 12 Tf 72 600 Td (kept) Tj ET", "", "", "")
	out := reviewCryptRedact(t, reviewCryptPDF(t, objs, ""), nil)
	if leaks := reviewCryptLeaks(t, out, "SECRETNAME"); len(leaks) > 0 {
		t.Fatalf("redacted text survives: %v", leaks)
	}
	r, err := NewReader(out)
	if err != nil {
		t.Fatal(err)
	}
	if txt, _ := r.PageText(0); !strings.Contains(txt, "kept") {
		t.Fatalf("content after the comment was lost: %q", txt)
	}
}

// reviewCryptR4File builds an AES-128 (V=4 R=4) document whose user and
// owner passwords are the given byte strings, the way Acrobat and qpdf
// write one: Algorithms 2, 3 and 5 over the raw password bytes.
func reviewCryptR4File(t *testing.T, userPw, ownerPw []byte) []byte {
	t.Helper()
	id := []byte("0123456789abcdef")
	const n = 16
	p := int32(-4)
	sum := md5.Sum(padPassword(ownerPw))
	okey := sum[:]
	for i := 0; i < 50; i++ {
		s := md5.Sum(okey)
		okey = s[:]
	}
	okey = okey[:n]
	o, _ := rc4Apply(okey, padPassword(userPw))
	tmp := make([]byte, n)
	for i := 1; i <= 19; i++ {
		for j := range okey {
			tmp[j] = okey[j] ^ byte(i)
		}
		o, _ = rc4Apply(tmp, o)
	}
	key := legacyFileKey(userPw, o, p, id, 4, n, true)
	h := md5.New()
	h.Write(padBytes)
	h.Write(id)
	u, _ := rc4Apply(key, h.Sum(nil))
	for i := 1; i <= 19; i++ {
		for j := range key {
			tmp[j] = key[j] ^ byte(i)
		}
		u, _ = rc4Apply(tmp, u)
	}
	u = append(u, make([]byte, 16)...)
	c := &stdCrypt{key: key, r: 4}
	content, _ := c.encrypt(4, 0, []byte("BT /F1 12 Tf 72 700 Td (Opened) Tj ET"), cryptAESV2)
	hexs := func(b []byte) string { return fmt.Sprintf("<%x>", b) }
	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		5: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		6: "<< /Filter /Standard /V 4 /R 4 /Length 128 /P -4 /O " + hexs(o) + " /U " + hexs(u) +
			" /StmF /StdCF /StrF /StdCF /CF << /StdCF << /CFM /AESV2 /AuthEvent /DocOpen /Length 16 >> >> >>",
	}
	objs[4] = "RAWSTREAM:|" + string(content)
	return reviewCryptPDF(t, objs, " /Encrypt 6 0 R /ID ["+hexs(id)+" "+hexs(id)+"]")
}

// A revision 2-4 password is PDFDocEncoded (ISO 32000-1 §7.6.3.3); the
// reader only tried its UTF-8 bytes, so a file Acrobat or qpdf encrypted
// with "pässwörd" could not be opened with that password.
func TestReviewCryptLegacyPDFDocPassword(t *testing.T) {
	user := []byte("p\xe4ssw\xf6rd") // PDFDocEncoding of "pässwörd"
	owner := []byte("\xf6wner")      // "öwner"
	data := reviewCryptR4File(t, user, owner)
	for _, pw := range []string{"pässwörd", "öwner"} {
		r, err := NewReaderPassword(data, pw)
		if err != nil {
			t.Errorf("password %q: %v", pw, err)
			continue
		}
		if txt, _ := r.PageText(0); !strings.Contains(txt, "Opened") {
			t.Errorf("password %q: page text %q", pw, txt)
		}
	}
	if _, err := NewReaderPassword(data, "wrong"); err == nil {
		t.Error("a wrong password opened the file")
	}
}

// The AES-128 writer must store a non-ASCII password as PDFDocEncoding,
// as other readers look for it there.
func TestReviewCryptLegacyWriterPDFDocPassword(t *testing.T) {
	c, err := buildAES128("pässwörd", "öwner", -4, []byte("0123456789abcdef"), true)
	if err != nil {
		t.Fatal(err)
	}
	want := legacyFileKey([]byte("p\xe4ssw\xf6rd"), []byte(c.encDict["O"].(String)), -4,
		[]byte("0123456789abcdef"), 4, 16, true)
	if !bytes.Equal(c.key, want) {
		t.Fatalf("file key was not derived from the PDFDocEncoded password")
	}
}

// An XFA form's datasets packet holds every field value. scrubXFA only
// applies the literals, so a value removed by a pattern stayed in it.
func TestReviewCryptRedactXFAPatternLeak(t *testing.T) {
	objs := reviewCryptBase("BT /F1 12 Tf 72 650 Td (SSN 123-45-6789) Tj ET", " /AcroForm << /Fields [] /XFA [(datasets) 6 0 R] >>", "", "")
	objs[6] = "STREAM:|<xfa:datasets><ssn>123-45-6789</ssn></xfa:datasets>"
	r, err := NewReader(reviewCryptPDF(t, objs, ""))
	if err != nil {
		t.Fatal(err)
	}
	rd := Redact(r)
	rd.Pattern(regexp.MustCompile(`\d{3}-\d{2}-\d{4}`))
	var buf bytes.Buffer
	if _, err := rd.WriteTo(&buf); err != nil {
		t.Fatalf("redaction failed: %v", err)
	}
	if leaks := reviewCryptLeaks(t, buf.Bytes(), "123-45-6789"); len(leaks) > 0 {
		t.Fatalf("redacted value survives: %v", leaks)
	}
}

// A marked-content inline dictionary (/Alt, /ActualText) around no shown
// text: scrubContentStrings applies only the literals, so a value a
// Pattern removed stayed in the rewritten page content.
func TestReviewCryptRedactInlineAltPatternLeak(t *testing.T) {
	objs := reviewCryptBase("/P <</MCID 0 /Alt (id 123-45-6789)>> BDC EMC\nBT /F1 12 Tf 72 650 Td (SSN 123-45-6789) Tj ET", "", "", "")
	r, err := NewReader(reviewCryptPDF(t, objs, ""))
	if err != nil {
		t.Fatal(err)
	}
	rd := Redact(r)
	rd.Pattern(regexp.MustCompile(`\d{3}-\d{2}-\d{4}`))
	var buf bytes.Buffer
	if _, err := rd.WriteTo(&buf); err != nil {
		t.Fatalf("redaction failed: %v", err)
	}
	if leaks := reviewCryptLeaks(t, buf.Bytes(), "123-45-6789"); len(leaks) > 0 {
		t.Fatalf("redacted value survives: %v", leaks)
	}
}

// Pseudonymize promises the original is not recoverable, but a compressed
// XMP packet and a /JS stream kept it, and a form XObject no page draws
// kept it with the check passing: the check read metadata packets raw
// (compressed) and never looked inside forms or scripts.
func TestReviewCryptPseudonymizeStreamLeaks(t *testing.T) {
	cases := map[string]func(map[int]string){
		"compressed XMP": func(o map[int]string) {
			o[1] = "<< /Type /Catalog /Pages 2 0 R /Metadata 6 0 R >>"
			o[6] = "STREAM:/Type /Metadata /Subtype /XML|<x:xmpmeta><dc:title>Hello SECRETNAME world</dc:title></x:xmpmeta>"
		},
		"JS stream": func(o map[int]string) {
			o[1] = "<< /Type /Catalog /Pages 2 0 R /Names << /JavaScript << /Names [(a) 6 0 R] >> >> >>"
			o[6] = "<< /S /JavaScript /JS 7 0 R >>"
			o[7] = "STREAM:|var x = 'SECRETNAME';"
		},
		"unpainted form": func(o map[int]string) {
			o[3] = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> " +
				"/XObject << /Fm2 6 0 R >> >> /Contents 5 0 R >>"
			o[6] = "STREAM:/Type /XObject /Subtype /Form /BBox [0 0 300 50] /Resources << /Font << /F1 4 0 R >> >>|" +
				"BT /F1 12 Tf 10 10 Td (Unused SECRETNAME form) Tj ET"
		},
	}
	for name, setup := range cases {
		objs := reviewCryptBase("", "", "", "")
		setup(objs)
		r, err := NewReader(reviewCryptPDF(t, objs, ""))
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := Pseudonymize(r, &buf, []Pseudonym{{From: "SECRETNAME", To: "Person A"}}); err != nil {
			continue // withheld: nothing leaked
		}
		if leaks := reviewCryptLeaks(t, buf.Bytes(), "SECRETNAME"); len(leaks) > 0 {
			t.Errorf("%s: original survives and the output was not withheld: %v", name, leaks)
		}
	}
}
