package gopdf

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"
)

func TestCoverageCalculatorAndCMapStreams(t *testing.T) {
	// 1. Exercise every PostScript Type 4 calculator operator in function_calc.go.
	r := &Reader{}
	progs := []string{
		"{ dup abs neg add 1.5 ceiling 1.5 floor 1.5 round 1.5 truncate cvi cvr add add add add pop 0.5 }",
		"{ 1 1 atan 45 cos 45 sin 2 3 exp 2.718 ln 10 log 4 sqrt add add add add add add pop 0.5 }",
		"{ 7 3 idiv 7 3 mod 1 2 bitshift 3 5 and 3 5 or 3 5 xor 0 not add add add add add add pop 0.5 }",
		"{ 1 1 eq 1 2 ne 2 1 gt 2 2 ge 1 2 lt 1 1 le and and and and and { 0.8 } { 0.2 } ifelse exch pop }",
		"{ 1 2 3 3 1 roll 1 index 2 copy pop pop pop pop pop pop 0.5 }",
		"{ true false and true false or true false xor not { 0.9 } if pop 0.5 }",
		"{ 0 0 div pop 0.5 }", // safe div-by-zero / error path
	}
	wantVals := []float64{0.5, 0.5, 0.5, 0.8, 0.5, 0.5, 0.0}
	for i, src := range progs {
		fn := loadFunction(r, &rawStream{
			dict: Dict{
				"FunctionType": int64(4),
				"Domain":       Array{0.0, 1.0},
				"Range":        Array{0.0, 1.0},
			},
			data: []byte(src),
		})
		if fn == nil {
			t.Fatalf("prog %d failed to parse", i)
		}
		got := fn.eval(0.5)
		gotN := evalFunction(fn, []float64{0.5})
		if len(got) != 1 || len(gotN) != 1 || math.Abs(got[0]-wantVals[i]) > 1e-6 || math.Abs(gotN[0]-wantVals[i]) > 1e-6 {
			t.Errorf("prog %d: eval(0.5)=%v evalFunction=%v, want %v", i, got, gotN, wantVals[i])
		}
	}

	// 2. loadEncodingCMap on *rawStream with WMode=1, UseCMap, begincodespacerange, begincidchar, begincidrange.
	cmapData := []byte(`/WMode 1 def
1 begincodespacerange <0000> <FFFF> endcodespacerange
2 begincidchar <0041> 10 <0042> 20 endcidchar
1 begincidrange <0050> <0055> 100 endcidrange
`)
	cm := loadEncodingCMap(r, &rawStream{
		dict: Dict{"WMode": int64(1), "UseCMap": Name("UniJIS-UTF16-V")},
		data: cmapData,
	})
	if cm == nil || !cm.vertical || cm.mapCID(0x0041) != 10 || cm.mapCID(0x0052) != 102 {
		t.Errorf("custom CMap stream = %+v", cm)
	}
	if cm2 := loadEncodingCMap(r, Name("CustomUnknown-V")); cm2 == nil || !cm2.vertical {
		t.Errorf("unknown -V CMap = %+v", cm2)
	}
	if loadEncodingCMap(r, nil) != nil {
		t.Error("expected nil for nil encoding")
	}
}

func TestCoveragePatternFormExtractEditAndForms(t *testing.T) {
	// 1. Text inside a Tiling Pattern AND inside a Form XObject with /Matrix & /Resources:
	// exercises extract.go (runPattern, runForm), edit.go (scanPattern, scanForm),
	// and render_mask.go (fillWithPattern with Matrix & XStep=0).
	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 200, H: 200})
	p.SetFont(Helvetica, 12)
	p.Text(20, 40, "OuterPageText")
	raw := docBytes(t, doc)
	r0 := NewReaderOrFail(t, raw)

	u := Update(r0)
	patRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type":        Name("Pattern"),
			"PatternType": int64(1),
			"PaintType":   int64(1),
			"TilingType":  int64(1),
			"BBox":        Array{0.0, 0.0, 60.0, 30.0},
			"XStep":       60.0,
			"YStep":       30.0,
			"Matrix":      Array{1.0, 0.0, 0.0, 1.0, 5.0, 5.0},
			"Resources": Dict{
				"Font": Dict{"PF1": Dict{"Type": Name("Font"), "Subtype": Name("Type1"), "BaseFont": Name("Helvetica")}},
			},
		},
		data: []byte("BT /PF1 10 Tf 2 10 Td (PatWord) Tj ET\n"),
	})}
	formRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type":    Name("XObject"),
			"Subtype": Name("Form"),
			"BBox":    Array{0.0, 0.0, 100.0, 40.0},
			"Matrix":  Array{1.0, 0.0, 0.0, 1.0, 10.0, 80.0},
			"Resources": Dict{
				"Font": Dict{"XF1": Dict{"Type": Name("Font"), "Subtype": Name("Type1"), "BaseFont": Name("Helvetica")}},
			},
		},
		data: []byte("BT /XF1 11 Tf 4 12 Td (FormWord) Tj ET\n"),
	})}
	cRef := Ref{Num: u.add(&rawStream{
		dict: Dict{},
		data: []byte("q /Pattern cs /P1 scn 0 0 120 60 re f Q\nq /Fm1 Do Q\n"),
	})}
	pNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pNum, 0))
	pd["Contents"] = cRef
	pd["Resources"] = Dict{
		"Pattern": Dict{"P1": patRef},
		"XObject": Dict{"Fm1": formRef},
	}
	u.set(pNum, pd)
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(txt, "FormWord") || !strings.Contains(txt, "PatWord") {
		t.Errorf("PageText = %q, want FormWord and PatWord", txt)
	}
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true}); err != nil {
		t.Fatal(err)
	}
	ed := New()
	ep, err := ed.EditPage(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ep.Runs()) == 0 {
		t.Error("expected runs scanned from Form and Pattern")
	}

	// 2. Interactive forms: text, checkbox, radio button, choice field updated via Updater.SetFormValues
	// (exercises update.go:applyWidgetValue and forms.go:placeExistingAppearance).
	fdoc := New()
	fp := fdoc.AddPage()
	fp.AddTextField("name", 50, 50, 150, 20, FieldOptions{Value: "Alice"})
	fp.AddCheckbox("agree", 50, 90, 14, FieldOptions{Selected: false})
	fp.AddRadioButton("tier", "basic", 50, 120, 14, FieldOptions{Selected: true})
	fp.AddRadioButton("tier", "pro", 80, 120, 14, FieldOptions{Selected: false})
	fp.AddChoiceField("country", 50, 150, 120, 20, []string{"Italy", "France", "Spain"}, FieldOptions{Value: "Italy"})
	fr := NewReaderOrFail(t, docBytes(t, fdoc))
	fu := Update(fr)
	if err := fu.SetFormValues(map[string]string{
		"name":    "Bob",
		"agree":   "Yes",
		"tier":    "pro",
		"country": "France",
	}); err != nil {
		t.Fatalf("SetFormValues: %v", err)
	}
	var fout bytes.Buffer
	if _, err := fu.WriteTo(&fout); err != nil {
		t.Fatal(err)
	}
	fr2 := NewReaderOrFail(t, fout.Bytes())
	// Also toggle checkbox back Off and flatten via FillForm.
	fu2 := Update(fr2)
	_ = fu2.SetFormValues(map[string]string{"agree": "Off"})
	var fout2 bytes.Buffer
	_, _ = fu2.WriteTo(&fout2)
	flatDoc := New()
	if _, err := flatDoc.FillForm(fr2, map[string]string{"name": "Carol", "agree": "Yes", "tier": "pro", "country": "Spain"}); err != nil {
		t.Fatalf("FillForm: %v", err)
	}
	_ = docBytes(t, flatDoc)

	// 3. Attachments removal + Redact checkAttachments.
	adoc := New()
	ap := adoc.AddPage()
	ap.SetFont(Helvetica, 12)
	ap.Text(50, 50, "SECRET_TOKEN")
	if err := adoc.Attach("secret.txt", []byte("classified")); err != nil {
		t.Fatal(err)
	}
	ar := NewReaderOrFail(t, docBytes(t, adoc))
	au := Update(ar)
	if n, err := au.RemoveAttachments(func(a Attachment) bool { return a.Name == "secret.txt" }); err != nil || n != 1 {
		t.Fatalf("RemoveAttachments: (%d, %v)", n, err)
	}
	var aout bytes.Buffer
	_, _ = au.WriteTo(&aout)
	if len(NewReaderOrFail(t, aout.Bytes()).Attachments()) != 0 {
		t.Error("expected attachment removed")
	}
	// Redacting a doc with attachment drops the attachment and verifies cleanly.
	var redOut bytes.Buffer
	rd := Redact(ar)
	rd.Text("SECRET_TOKEN")
	if _, err := rd.WriteTo(&redOut); err != nil {
		t.Fatalf("Redact with attachment: %v", err)
	}
	if len(NewReaderOrFail(t, redOut.Bytes()).Attachments()) != 0 {
		t.Error("expected Redact to strip attachments")
	}
}

func TestCoverageKeepOnlyHelpersAndPictures(t *testing.T) {
	// 1. rebuildCMap with bfchar (Name & String), bfrange (String & Array), cidchar, cidrange, notdefchar, notdefrange, usecmap, WMode.
	cmapSrc := []byte(`
/CIDInit /ProcSet findresource begin
12 dict begin begincmap
/WMode 1 def
/Identity-H usecmap
1 begincodespacerange <00> <FF> endcodespacerange
2 beginbfchar <41> <0041> <42> /B endbfchar
2 beginbfrange <43> <44> <0043> <45> <46> [<0045> <0046>] endbfrange
1 begincidchar <01> 10 endcidchar
1 begincidrange <02> <04> 20 endcidrange
1 beginnotdefchar <00> 0 endnotdefchar
1 beginnotdefrange <F0> <F2> 0 endnotdefrange
endcmap
`)
	rebuilt := rebuildCMap(cmapSrc, true, String("Adobe"), String("UCS"), int64(0))
	if len(rebuilt) == 0 {
		t.Fatal("rebuildCMap(toUnicode=true) returned empty")
	}
	rebuiltCID := rebuildCMap(cmapSrc, false, String("Adobe"), String("Identity"), int64(0))
	if len(rebuiltCID) == 0 {
		t.Fatal("rebuildCMap(toUnicode=false) returned empty")
	}
	if rebuildCMap([]byte(""), true, String("Adobe"), String("UCS"), int64(0)) != nil {
		t.Error("expected nil on empty CMap")
	}

	// 2. jpegWithoutNotes (APP1 EXIF, COM comment, APP13 IPTC, SOS scan data, EOI).
	var jpg bytes.Buffer
	jpg.Write([]byte{0xFF, 0xD8})                                 // SOI
	jpg.Write([]byte{0xFF, 0xE1, 0x00, 0x06, 'E', 'X', 'I', 'F'}) // APP1 -> stripped
	jpg.Write([]byte{0xFF, 0xFE, 0x00, 0x05, 'c', 'm', 't'})      // COM -> stripped
	jpg.Write([]byte{0xFF, 0xE0, 0x00, 0x04, 'J', 'F'})           // APP0 -> kept
	jpg.Write([]byte{0xFF, 0xDA, 0x00, 0x04, 0x01, 0x02})         // SOS header
	jpg.Write([]byte{0x11, 0x22, 0xFF, 0xD9})                     // scan + EOI
	cleanJpg, ok := jpegWithoutNotes(jpg.Bytes())
	if !ok || bytes.Contains(cleanJpg, []byte("EXIF")) || bytes.Contains(cleanJpg, []byte("cmt")) {
		t.Errorf("jpegWithoutNotes failed: ok=%v len=%d", ok, len(cleanJpg))
	}

	// 3. jpxWithoutNotes (signature box, ftyp, xml stripped, uuid stripped, jp2c kept).
	makeBox := func(kind string, body []byte) []byte {
		b := make([]byte, 8+len(body))
		binary.BigEndian.PutUint32(b[0:4], uint32(len(b)))
		copy(b[4:8], kind)
		copy(b[8:], body)
		return b
	}
	var jpx bytes.Buffer
	jpx.Write(makeBox("jP  ", []byte{0x0D, 0x0A, 0x87, 0x0A}))
	jpx.Write(makeBox("ftyp", []byte("jp2 \x00\x00\x00\x00jp2 ")))
	jpx.Write(makeBox("xml ", []byte("<secret/>")))
	jpx.Write(makeBox("uuid", make([]byte, 20)))
	jpx.Write(makeBox("jp2c", []byte{0xFF, 0x4F, 0xFF, 0xD9}))
	cleanJPX, ok := jpxWithoutNotes(jpx.Bytes())
	if !ok || bytes.Contains(cleanJPX, []byte("secret")) {
		t.Errorf("jpxWithoutNotes failed: ok=%v len=%d", ok, len(cleanJPX))
	}

	// 4. KeepOnly structure attributes array, inline properties (BDC dict), outlines with Action/Next, colorSpaceArray.
	doc := New()
	doc.Compress = false
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(40, 40, "Hello")
	doc.EnableTagging("en")
	p.BeginTag("P", TagOptions{ActualText: "Hello"})
	p.Text(40, 60, "Hello")
	p.EndTag()
	raw := docBytes(t, doc)
	r0 := NewReaderOrFail(t, raw)
	u := Update(r0)
	// Add /A as an Array containing Dicts and revision numbers + nested Array inside Dict.
	if stRoot, ok := r0.resolve(r0.Catalog()["StructTreeRoot"]).(Dict); ok {
		if kRef, ok := stRoot["K"].(Ref); ok {
			if se, ok := r0.resolve(kRef).(Dict); ok {
				se2 := cloneDict(se)
				se2["A"] = Array{
					Dict{"O": Name("Layout"), "BBox": Array{0.0, 0.0, 100.0, 20.0}, "Hidden": false},
					int64(1),
				}
				u.set(kRef.Num, se2)
			}
		}
	}
	// Add inline BDC properties dict + rich color spaces (CalGray, CalRGB, Lab, Separation, DeviceN, Indexed) in page resources.
	pNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pNum, 0))
	pd["Contents"] = Ref{Num: u.add(&rawStream{
		dict: Dict{},
		data: []byte("/Span <</MCID 0 /Lang (en) /ActualText (ok)>> BDC 0 g 0 0 10 10 re f EMC\n"),
	})}
	pd["Resources"] = Dict{
		"ColorSpace": Dict{
			"CG":  Array{Name("CalGray"), Dict{"WhitePoint": Array{0.95, 1.0, 1.08}, "Gamma": 2.2}},
			"CR":  Array{Name("CalRGB"), Dict{"WhitePoint": Array{0.95, 1.0, 1.08}, "Gamma": Array{2.2, 2.2, 2.2}, "Matrix": Array{1.0, 0.0, 0.0, 0.0, 1.0, 0.0, 0.0, 0.0, 1.0}}},
			"LB":  Array{Name("Lab"), Dict{"WhitePoint": Array{0.96, 1.0, 0.82}, "Range": Array{-100.0, 100.0, -100.0, 100.0}}},
			"IDX": Array{Name("Indexed"), Name("DeviceRGB"), int64(1), String("\xFF\x00\x00\x00\xFF\x00")},
			"SEP": Array{Name("Separation"), Name("Spot"), Name("DeviceCMYK"), Dict{"FunctionType": int64(2), "Domain": Array{0.0, 1.0}, "C0": Array{0.0, 0.0, 0.0, 0.0}, "C1": Array{0.0, 1.0, 0.0, 0.0}, "N": 1.0}},
		},
	}
	u.set(pNum, pd)
	var ubuf bytes.Buffer
	_, _ = u.WriteTo(&ubuf)
	r1 := NewReaderOrFail(t, ubuf.Bytes())
	var kout bytes.Buffer
	if _, err := KeepOnly(r1, &kout, KeepPolicy{Text: func(s string) string { return s }}); err != nil {
		t.Fatalf("KeepOnly(attrs+cs+inlineProps): %v", err)
	}
}

func TestCoverageCryptoOAEP3DESAndVerifyPaths(t *testing.T) {
	// Test decryptCMSEnvelopedData with RSA-OAEP + AES-192-CBC + 3DES-CBC + SKI recipient ID!
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(77),
		Subject:      pkix.Name{CommonName: "OAEP Recipient"},
		SubjectKeyId: []byte{9, 8, 7, 6, 5, 4, 3, 2},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &rsaKey.PublicKey, rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	plaintext := []byte("01234567890123456789ABCD") // 24-byte pubkey envelope seed+perms

	// Helper building an EnvelopedData with OAEP + SKI + chosen content cipher (AES-192 or 3DES).
	buildCustomEnv := func(algOID asn1.ObjectIdentifier, keyLen int, is3DES bool) []byte {
		cek := make([]byte, keyLen)
		_, _ = rand.Read(cek)
		ivSize := aes.BlockSize
		if is3DES {
			ivSize = des.BlockSize
		}
		iv := make([]byte, ivSize)
		_, _ = rand.Read(iv)
		padLen := ivSize - (len(plaintext) % ivSize)
		padded := append(append([]byte(nil), plaintext...), bytes.Repeat([]byte{byte(padLen)}, padLen)...)
		var blk cipher.Block
		if is3DES {
			blk, err = des.NewTripleDESCipher(cek)
		} else {
			blk, err = aes.NewCipher(cek)
		}
		if err != nil {
			t.Fatal(err)
		}
		ct := make([]byte, len(padded))
		cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, padded)

		encKey, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, &rsaKey.PublicKey, cek, nil)
		if err != nil {
			t.Fatal(err)
		}
		oaepParams, _ := asn1.Marshal(rsaesOAEPParams{
			HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue},
		})
		ivRaw, _ := asn1.Marshal(iv)
		ktri := cmsKeyTransRecipientInfo{
			Version: 2,
			RID: asn1.RawValue{
				Class: asn1.ClassContextSpecific, Tag: 0,
				Bytes:     cert.SubjectKeyId,
				FullBytes: append(derHeader(0x80, len(cert.SubjectKeyId)), cert.SubjectKeyId...),
			},
			KeyEncryptionAlgorithm: pkix.AlgorithmIdentifier{
				Algorithm:  oidRSAESOAEP,
				Parameters: asn1.RawValue{FullBytes: oaepParams},
			},
			EncryptedKey: encKey,
		}
		ktriBytes, err := asn1.Marshal(ktri)
		if err != nil {
			t.Fatal(err)
		}
		env := cmsEnvelopedData{
			Version:        2,
			RecipientInfos: []asn1.RawValue{{FullBytes: ktriBytes}},
			EncryptedContentInfo: cmsEncryptedContentInfo{
				ContentType: oidData,
				ContentEncryptionAlgorithm: pkix.AlgorithmIdentifier{
					Algorithm:  algOID,
					Parameters: asn1.RawValue{FullBytes: ivRaw},
				},
				EncryptedContent: asn1.RawValue{FullBytes: append(derHeader(0x80, len(ct)), ct...)},
			},
		}
		envBytes, err := asn1.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		out, err := asn1.Marshal(contentInfo{
			ContentType: oidEnvelopedData,
			Content:     asn1.RawValue{FullBytes: append(derHeader(0xA0, len(envBytes)), envBytes...)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	env192 := buildCustomEnv(oidAES192CBC, 24, false)
	got192, err := decryptCMSEnvelopedData(env192, cert, rsaKey)
	if err != nil || !bytes.Equal(got192, plaintext) {
		t.Fatalf("OAEP+AES192+SKI decrypt failed: got=%x err=%v", got192, err)
	}
	env3DES := buildCustomEnv(oidDESEDE3CBC, 24, true)
	got3DES, err := decryptCMSEnvelopedData(env3DES, cert, rsaKey)
	if err != nil || !bytes.Equal(got3DES, plaintext) {
		t.Fatalf("OAEP+3DES+SKI decrypt failed: got=%x err=%v", got3DES, err)
	}
	// Also test decrypting with cert == nil (tries key against all recipients).
	gotNilCert, err := decryptCMSEnvelopedData(env192, nil, rsaKey)
	if err != nil || !bytes.Equal(gotNilCert, plaintext) {
		t.Fatalf("decrypt with nil cert failed: err=%v", err)
	}
}

func TestCoverageICCMAB8BitLabAndPDFXChecks(t *testing.T) {
	// ICC v4 mAB with 8-bit CLUT + Lab PCS + parametric curves!
	var mab bytes.Buffer
	mab.WriteString("mAB ")
	mab.Write([]byte{0, 0, 0, 0, 3, 3, 0, 0})
	mab.Write(make([]byte, 20))
	pad4 := func() {
		for mab.Len()%4 != 0 {
			mab.WriteByte(0)
		}
	}
	bOff := uint32(mab.Len())
	for i := 0; i < 3; i++ {
		mab.Write(makeICCParaCurve(0, 1.0))
		pad4()
	}
	clutOff := uint32(mab.Len())
	hdr := make([]byte, 20)
	hdr[0], hdr[1], hdr[2], hdr[16] = 2, 2, 2, 1 // 8-bit precision
	mab.Write(hdr)
	for i := 0; i < 8; i++ {
		L := byte(0)
		if i == 7 {
			L = 255
		}
		mab.Write([]byte{L, 128, 128})
	}
	rawMAB := mab.Bytes()
	binary.BigEndian.PutUint32(rawMAB[12:16], bOff)
	binary.BigEndian.PutUint32(rawMAB[24:28], clutOff)
	p, err := parseICCProfile(makeICCProfile(4, "RGB ", "Lab ", map[string][]byte{"A2B0": rawMAB}))
	if err != nil {
		t.Fatalf("parseICCProfile(mAB 8-bit Lab): %v", err)
	}
	w := p.toRGB([]float64{1, 1, 1})
	if w[0] < 0.9 || w[1] < 0.9 || w[2] < 0.9 {
		t.Errorf("mAB 8-bit Lab white = %v", w)
	}

	// CheckPDFX on encrypted doc + page transparency group + BM + SMask + CA<1 + unembedded font.
	enc := New()
	ep := enc.AddPage()
	ep.SetFont(Helvetica, 12)
	ep.Text(40, 40, "Hi")
	enc.Encrypt("u", "o", AllowAll, AES128)
	rEnc, err := NewReaderPassword(docBytes(t, enc), "u")
	if err != nil {
		t.Fatal(err)
	}
	if len(rEnc.CheckPDFX(PDFX1a)) < 3 {
		t.Error("expected multiple PDF/X-1a issues on encrypted doc")
	}
	// CheckPDFX on page with Group /Transparency, BM /Multiply, SMask, CA=0.5.
	tdoc := New()
	tp := tdoc.AddPage()
	tp.SetFont(Helvetica, 12)
	tp.SetAlpha(1, 0.5)
	tp.SetBlendMode(BlendMultiply)
	tp.BeginGroup(true, false)
	tp.Rect(10, 10, 20, 20, Fill)
	tp.EndGroup()
	rT := NewReaderOrFail(t, docBytes(t, tdoc))
	uT := Update(rT)
	pn, _ := rT.pageObjectNumber(0)
	pd := cloneDict(uT.pageDict(pn, 0))
	pd["Group"] = Dict{"Type": Name("Group"), "S": Name("Transparency")}
	if res, ok := rT.resolve(pd["Resources"]).(Dict); ok {
		res2 := cloneDict(res)
		egs, _ := rT.resolve(res2["ExtGState"]).(Dict)
		egs2 := cloneDict(egs)
		egs2["GS_SM"] = Dict{"SMask": Dict{"S": Name("Alpha")}}
		res2["ExtGState"] = egs2
		pd["Resources"] = res2
	}
	uT.set(pn, pd)
	var tb bytes.Buffer
	_, _ = uT.WriteTo(&tb)
	rT2 := NewReaderOrFail(t, tb.Bytes())
	if len(rT2.CheckPDFX(PDFX1a)) < 5 {
		t.Errorf("expected >=5 PDF/X-1a issues, got %+v", rT2.CheckPDFX(PDFX1a))
	}

	// image_extract colorSpaceInfo for DeviceN, Separation, CalGray, ICCBased (1 & 4), Indexed error.
	im := ImageRef{r: &Reader{}, stream: &rawStream{dict: Dict{}}}
	for _, tc := range []struct {
		cs      any
		wantErr bool
		wantN   int
	}{
		{Name("DeviceGray"), false, 1},
		{Name("DeviceCMYK"), false, 4},
		{Name("DeviceRGB"), false, 3},
		{Name("OtherCS"), false, 3},
		{Array{}, false, 3},
		{Array{Name("CalGray"), Dict{}}, false, 1},
		{Array{Name("Separation"), Name("Spot"), Name("DeviceGray")}, false, 1},
		{Array{Name("DeviceN"), Array{Name("C"), Name("M")}, Name("DeviceCMYK")}, false, 2},
		{Array{Name("ICCBased"), &rawStream{dict: Dict{"N": int64(1)}}}, false, 1},
		{Array{Name("ICCBased"), &rawStream{dict: Dict{"N": int64(4)}}}, false, 4},
		{Array{Name("Indexed"), Name("DeviceRGB")}, true, 0}, // malformed -> error
	} {
		im.stream.dict["ColorSpace"] = tc.cs
		_, comps, _, err := im.colorSpaceInfo()
		if (err != nil) != tc.wantErr {
			t.Errorf("colorSpaceInfo(%v) err=%v, wantErr=%v", tc.cs, err, tc.wantErr)
		}
		if !tc.wantErr && comps != tc.wantN {
			t.Errorf("colorSpaceInfo(%v) comps=%d, want %d", tc.cs, comps, tc.wantN)
		}
	}

	// fontinfo loadCIDWidths individual-array + range + DW.
	fi := &fontInfo{widths: map[uint32]float64{}}
	fi.loadCIDWidths(&Reader{}, Dict{
		"Encoding": Name("Identity-H"),
		"DescendantFonts": Array{Dict{
			"DW": int64(800),
			"W": Array{
				int64(10), Array{500.0, 600.0},
				int64(20), int64(25), 750.0,
			},
		}},
	})
	if fi.defWidth != 800 || fi.widths[10] != 500 || fi.widths[11] != 600 || fi.widths[22] != 750 {
		t.Errorf("loadCIDWidths = %+v", fi.widths)
	}
}

func TestCoverageTTFCompositeFaxAndCFFSubset(t *testing.T) {
	// 1. Synthetic TrueType simple + composite glyph outlines (glyph_ttf.go).
	var g1 bytes.Buffer
	binary.Write(&g1, binary.BigEndian, int16(1))
	binary.Write(&g1, binary.BigEndian, [4]int16{0, 0, 100, 100})
	binary.Write(&g1, binary.BigEndian, uint16(3))
	binary.Write(&g1, binary.BigEndian, uint16(0))
	g1.Write([]byte{0x00, 0x00, 0x01, 0x01})
	for _, dx := range []int16{10, 40, 40, -90} {
		binary.Write(&g1, binary.BigEndian, dx)
	}
	for _, dy := range []int16{10, 80, -80, -10} {
		binary.Write(&g1, binary.BigEndian, dy)
	}
	for g1.Len()%4 != 0 {
		g1.WriteByte(0)
	}

	var g2 bytes.Buffer
	binary.Write(&g2, binary.BigEndian, int16(-1)) // composite
	binary.Write(&g2, binary.BigEndian, [4]int16{0, 0, 200, 200})
	binary.Write(&g2, binary.BigEndian, uint16(0x0001|0x0002|0x0008|0x0020))
	binary.Write(&g2, binary.BigEndian, uint16(1))
	binary.Write(&g2, binary.BigEndian, int16(10))
	binary.Write(&g2, binary.BigEndian, int16(20))
	binary.Write(&g2, binary.BigEndian, int16(0x4000))
	binary.Write(&g2, binary.BigEndian, uint16(0x0002|0x0040|0x0020))
	binary.Write(&g2, binary.BigEndian, uint16(1))
	g2.Write([]byte{5, 5})
	binary.Write(&g2, binary.BigEndian, int16(0x4000))
	binary.Write(&g2, binary.BigEndian, int16(0x2000))
	binary.Write(&g2, binary.BigEndian, uint16(0x0002|0x0080))
	binary.Write(&g2, binary.BigEndian, uint16(1))
	g2.Write([]byte{0, 0})
	binary.Write(&g2, binary.BigEndian, [4]int16{0x4000, 0, 0, 0x4000})
	for g2.Len()%4 != 0 {
		g2.WriteByte(0)
	}

	glyf := append(append([]byte(nil), g1.Bytes()...), g2.Bytes()...)
	loca := []uint32{0, 0, uint32(g1.Len()), uint32(len(glyf))}
	tf := &ttfFont{
		unitsPerEm: 1000,
		numGlyphs:  3,
		glyf:       glyf,
		loca:       loca,
	}
	if o := tf.outline(1); o == nil || len(o.contours) == 0 {
		t.Error("simpleOutline(1) returned no contours")
	}
	if o := tf.outline(2); o == nil || len(o.contours) == 0 {
		t.Error("compositeOutline(2) returned no contours")
	}

	// 2. CCITT Fax Group 4 (K=-1), Group 3 1D (K=0), Group 3 2D error (K>0), BlackIs1, Decode [1 0].
	// Group 4 single white row (8 px): V(0) = 1, EOFB = 000000000001 000000000001.
	g4 := []byte{0x80, 0x00, 0x80, 0x08}
	imFax := ImageRef{
		r:      &Reader{},
		Width:  8,
		Height: 1,
		stream: &rawStream{dict: Dict{"Width": int64(8), "Height": int64(1), "Decode": Array{1.0, 0.0}}, data: g4},
	}
	if _, err := imFax.decodeFax([]Name{"CCITTFaxDecode"}, []any{Dict{"K": int64(-1), "Columns": int64(8), "Rows": int64(1), "BlackIs1": true, "EndOfBlock": true}}); err != nil {
		t.Errorf("decodeFax G4: %v", err)
	}
	// Group 3 1D (K=0) with leading EOL (000000000001) + white run 8 (10011) + EOL (000000000001)
	imFax3 := ImageRef{
		r:      &Reader{},
		Width:  8,
		Height: 1,
		stream: &rawStream{dict: Dict{"Width": int64(8), "Height": int64(1)}, data: []byte{0x00, 0x19, 0x80, 0x01}},
	}
	if _, err := imFax3.decodeFax([]Name{"CCITTFaxDecode"}, []any{Dict{"K": int64(0), "Columns": int64(8), "Rows": int64(1), "EndOfLine": true, "EndOfBlock": false}}); err != nil {
		t.Errorf("decodeFax G3 1D: %v", err)
	}
	// Group 3 2D (K=2): EOL (000000000001) + tag=1 (1D) + white 8 (10011) + EOL (000000000001) + tag=0 (2D) + V(0)=1
	// bits: 00000000 00011100 11000000 00000101 = 0x00 0x1C 0xC0 0x05
	imFax32D := ImageRef{
		r:      &Reader{},
		Width:  8,
		Height: 2,
		stream: &rawStream{dict: Dict{"Width": int64(8), "Height": int64(2)}, data: []byte{0x00, 0x1C, 0xC0, 0x05}},
	}
	if _, err := imFax32D.decodeFax([]Name{"CCITTFaxDecode"}, []any{Dict{"K": int64(2), "Columns": int64(8), "Rows": int64(2), "EndOfLine": true}}); err != nil {
		t.Errorf("decodeFax G3 2D: %v", err)
	}

	// 3. CFF subsetting & charstring walking on system OpenType CFF font.
	font, err := LoadFont(testOTFPath(t))
	if err != nil {
		t.Fatalf("LoadFont OTF: %v", err)
	}
	doc := New()
	p := doc.AddPage()
	p.SetFont(font, 14)
	p.Text(50, 50, "Hello World 0123456789")
	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)
	if _, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeText: true}); err != nil {
		t.Errorf("RenderPage OTF: %v", err)
	}
}
