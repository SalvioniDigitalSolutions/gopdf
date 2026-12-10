package gopdf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func checkLinearizedWithQPDF(t *testing.T, pdf []byte, password string) {
	t.Helper()
	if _, err := exec.LookPath("qpdf"); err != nil {
		return
	}
	path := filepath.Join(t.TempDir(), "lin.pdf")
	if err := os.WriteFile(path, pdf, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--check-linearization"}
	if password != "" {
		args = append([]string{"--password=" + password}, args...)
	}
	args = append(args, path)
	out, err := exec.Command("qpdf", args...).CombinedOutput()
	if err != nil {
		t.Errorf("qpdf %v failed: %v\n%s", args, err, out)
	}
}

// qpdfVersionAtLeast reports whether an installed qpdf binary is at least
// major.minor.patch.
func qpdfVersionAtLeast(major, minor, patch int) bool {
	out, err := exec.Command("qpdf", "--version").CombinedOutput()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		var maj, min, pat int
		if n, _ := fmt.Sscanf(strings.TrimSpace(line), "qpdf version %d.%d.%d", &maj, &min, &pat); n == 3 {
			if maj != major {
				return maj > major
			}
			if min != minor {
				return min > minor
			}
			return pat >= patch
		}
	}
	return false
}

// buildClassicPDF constructs a minimal valid classic-xref PDF from raw object
// bodies (map of objNum -> "gen|body", where prefix "G|" overrides gen 0) and
// trailer entries.
func buildClassicPDF(t *testing.T, objs map[int]string, gens map[int]int, trailerExtra string) []byte {
	t.Helper()
	maxNum := 0
	for n := range objs {
		if n > maxNum {
			maxNum = n
		}
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")
	offs := make(map[int]int, len(objs))
	for n := 1; n <= maxNum; n++ {
		body, ok := objs[n]
		if !ok {
			continue
		}
		offs[n] = buf.Len()
		gen := gens[n]
		fmt.Fprintf(&buf, "%d %d obj\n%s\nendobj\n", n, gen, body)
	}
	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", maxNum+1)
	for n := 1; n <= maxNum; n++ {
		if off, ok := offs[n]; ok {
			fmt.Fprintf(&buf, "%010d %05d n \n", off, gens[n])
		} else {
			buf.WriteString("0000000000 65535 f \n")
		}
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d %s >>\nstartxref\n%d\n%%%%EOF\n", maxNum+1, trailerExtra, xrefOff)
	return buf.Bytes()
}

// Findings [16, 96, 194]: ISO/TS 32004 MAC preservation in Linearize and Document.Linearize.
func TestW2_2B_LinearizeMAC(t *testing.T) {
	t.Run("DocumentLinearize_AES256_MACSHA256", func(t *testing.T) {
		doc := New()
		doc.Linearize = true
		doc.Encrypt("", "owner", AllowAll, AES256)
		doc.EnableEncryptionMAC(MACSHA256)
		p := doc.AddPage()
		p.SetFont(Helvetica, 14)
		p.Text(72, 72, "Linearized AES256 MAC")
		p2 := doc.AddPage()
		p2.SetFont(Helvetica, 14)
		p2.Text(72, 72, "Second page")

		raw := docBytes(t, doc)
		r, err := NewReaderPassword(raw, "")
		if err != nil {
			t.Fatalf("NewReaderPassword: %v", err)
		}
		if !r.IsLinearized() {
			t.Fatal("expected IsLinearized() == true")
		}
		if !r.HasMAC() || !r.MACRequired() {
			t.Fatalf("HasMAC=%v MACRequired=%v, want both true", r.HasMAC(), r.MACRequired())
		}
		if err := r.VerifyMAC(); err != nil {
			t.Fatalf("VerifyMAC failed: %v", err)
		}
		if txt, err := r.PageText(0); err != nil || !strings.Contains(txt, "Linearized AES256 MAC") {
			t.Fatalf("PageText(0) = %q, err=%v", txt, err)
		}
		checkLinearizedWithQPDF(t, raw, "")

		// Tampering a byte outside /MAC must be detected.
		tampered := append([]byte(nil), raw...)
		idx := bytes.Index(tampered, []byte("/Linearized"))
		if idx < 0 {
			t.Fatal("/Linearized not found")
		}
		tampered[idx-1] = '\t'
		rBad, err := NewReaderPassword(tampered, "")
		if err == nil {
			if err := rBad.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
				t.Errorf("tampered VerifyMAC = %v, want ErrMACTampered", err)
			}
		}
	})

	t.Run("DocumentLinearize_AES256GCM_MACSHA384", func(t *testing.T) {
		doc := New()
		doc.Linearize = true
		doc.Encrypt("userpw", "ownerpw", AllowPrint, AES256GCM)
		doc.EnableEncryptionMAC(MACSHA384)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(50, 50, "Linearized GCM SHA384")

		raw := docBytes(t, doc)
		r, err := NewReaderPassword(raw, "userpw")
		if err != nil {
			t.Fatalf("NewReaderPassword: %v", err)
		}
		if !r.IsLinearized() {
			t.Fatal("expected IsLinearized() == true")
		}
		if err := r.VerifyMAC(); err != nil {
			t.Fatalf("VerifyMAC failed: %v", err)
		}
		if alg := r.detectMACAlgorithm(); alg != MACSHA384 {
			t.Errorf("MAC algorithm = %v, want MACSHA384", alg)
		}
	})

	t.Run("DirectLinearize_PreservesMACSHA512", func(t *testing.T) {
		doc := New()
		doc.Encrypt("u", "o", AllowCopy, AES256)
		doc.EnableEncryptionMAC(MACSHA512)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(40, 40, "Direct Linearize SHA512")
		base := docBytes(t, doc)

		rBase, err := NewReaderPassword(base, "u")
		if err != nil {
			t.Fatalf("open base: %v", err)
		}
		var out bytes.Buffer
		if err := Linearize(rBase, &out); err != nil {
			t.Fatalf("Linearize: %v", err)
		}
		rLin, err := NewReaderPassword(out.Bytes(), "u")
		if err != nil {
			t.Fatalf("open linearized: %v", err)
		}
		if !rLin.IsLinearized() {
			t.Fatal("expected IsLinearized() == true")
		}
		if err := rLin.VerifyMAC(); err != nil {
			t.Fatalf("VerifyMAC: %v", err)
		}
		if alg := rLin.detectMACAlgorithm(); alg != MACSHA512 {
			t.Errorf("MAC algorithm = %v, want MACSHA512", alg)
		}
		checkLinearizedWithQPDF(t, out.Bytes(), "u")
	})

	t.Run("DocumentLinearize_PubKey_MAC", func(t *testing.T) {
		_, _, leafCert, leafKey := generateTestCertChain(t)
		doc := New()
		doc.Linearize = true
		doc.EncryptPublicKey([]Recipient{{Certificate: leafCert, Permissions: AllowAll}}, AES256)
		doc.EnableEncryptionMAC(MACSHA256)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(50, 50, "PubKey Linearized MAC")

		raw := docBytes(t, doc)
		r, err := NewReaderPublicKey(raw, leafCert, leafKey)
		if err != nil {
			t.Fatalf("NewReaderPublicKey: %v", err)
		}
		if !r.IsLinearized() {
			t.Fatal("expected IsLinearized() == true")
		}
		if err := r.VerifyMAC(); err != nil {
			t.Fatalf("VerifyMAC: %v", err)
		}
		if txt, err := r.PageText(0); err != nil || !strings.Contains(txt, "PubKey Linearized MAC") {
			t.Fatalf("PageText(0) = %q, err=%v", txt, err)
		}
	})

	t.Run("MACRequiredWithoutKDFSaltReturnsError", func(t *testing.T) {
		doc := New()
		doc.Encrypt("", "owner", AllowAll, AES256)
		doc.EnableEncryptionMAC(MACSHA256)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(50, 50, "Missing salt test")
		raw := docBytes(t, doc)
		r, err := NewReaderPassword(raw, "")
		if err != nil {
			t.Fatal(err)
		}
		// Simulate broken /Encrypt missing /KDFSalt while MACRequired() stays true via bit 13=0.
		delete(r.crypt.encDict, "KDFSalt")
		r.crypt.kdfSalt = nil
		var out bytes.Buffer
		if err := Linearize(r, &out); err == nil {
			t.Fatal("expected error when linearizing MAC-required PDF lacking valid /KDFSalt")
		}
	})
}

// Finding [97]: Linearize must inline indirect references inside /Encrypt (e.g. /CF, /O, /U).
func TestW2_2B_LinearizeEncryptIndirectCF(t *testing.T) {
	doc := New()
	doc.Compress = false
	doc.Encrypt("pass", "owner", AllowAll, AES256)
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(72, 72, "Indirect Encrypt CF Ok")
	base := docBytes(t, doc)

	rBase, err := NewReaderPassword(base, "pass")
	if err != nil {
		t.Fatalf("open base: %v", err)
	}
	// Rewrite the PDF so /Encrypt's /CF, /CF /StdCF, and /O are indirect objects.
	encRef := rBase.trailer["Encrypt"].(Ref)
	encDict := cloneDict(rBase.crypt.encDict)
	cfDict := cloneDict(encDict["CF"].(Dict))
	stdCFDict := cloneDict(cfDict["StdCF"].(Dict))

	nextNum := rBase.maxObjectNumber() + 1
	stdCFNum := nextNum
	cfNum := nextNum + 1
	oStrNum := nextNum + 2
	cfDict["StdCF"] = Ref{Num: stdCFNum}
	encDict["CF"] = Ref{Num: cfNum}
	oOrig := encDict["O"].(String)
	encDict["O"] = Ref{Num: oStrNum}

	// Build an incremental update replacing /Encrypt with indirect /CF and /O.
	var upd bytes.Buffer
	upd.Write(base)
	if base[len(base)-1] != '\n' {
		upd.WriteByte('\n')
	}
	lit := &writeCtx{refsAreLiteral: true, exactReals: true}
	offStdCF := upd.Len()
	fmt.Fprintf(&upd, "%d 0 obj\n", stdCFNum)
	writeValue(&upd, stdCFDict, lit)
	upd.WriteString("\nendobj\n")

	offCF := upd.Len()
	fmt.Fprintf(&upd, "%d 0 obj\n", cfNum)
	writeValue(&upd, cfDict, lit)
	upd.WriteString("\nendobj\n")

	offO := upd.Len()
	fmt.Fprintf(&upd, "%d 0 obj\n<%X>\nendobj\n", oStrNum, []byte(oOrig))

	offEnc := upd.Len()
	fmt.Fprintf(&upd, "%d 0 obj\n", encRef.Num)
	writeValue(&upd, encDict, lit)
	upd.WriteString("\nendobj\n")

	xrefOff := upd.Len()
	fmt.Fprintf(&upd, "xref\n%d 1\n%010d 00000 n \n%d 3\n%010d 00000 n \n%010d 00000 n \n%010d 00000 n \n",
		encRef.Num, offEnc, stdCFNum, offStdCF, offCF, offO)
	fmt.Fprintf(&upd, "trailer\n<< /Size %d /Root ", oStrNum+1)
	writeValue(&upd, rBase.trailer["Root"], lit)
	upd.WriteString(" /Encrypt ")
	writeValue(&upd, encRef, lit)
	upd.WriteString(" /ID ")
	writeValue(&upd, rBase.trailer["ID"], lit)
	fmt.Fprintf(&upd, " /Prev %d >>\nstartxref\n%d\n%%%%EOF\n", rBase.startXref, xrefOff)

	rInd, err := NewReaderPassword(upd.Bytes(), "pass")
	if err != nil {
		t.Fatalf("open indirect-/Encrypt PDF: %v", err)
	}
	var lin bytes.Buffer
	if err := Linearize(rInd, &lin); err != nil {
		t.Fatalf("Linearize indirect-/Encrypt: %v", err)
	}
	rLin, err := NewReaderPassword(lin.Bytes(), "pass")
	if err != nil {
		t.Fatalf("reopen linearized PDF: %v", err)
	}
	if !rLin.IsLinearized() {
		t.Fatal("expected IsLinearized() == true")
	}
	txt, err := rLin.PageText(0)
	if err != nil || !strings.Contains(txt, "Indirect Encrypt CF Ok") {
		t.Fatalf("PageText(0) = %q, err=%v", txt, err)
	}
	checkLinearizedWithQPDF(t, lin.Bytes(), "pass")
}

// Findings [98, 161]: Type 3 FontMatrix precision for unitsPerEm >= 2000 and /Name escaping.
func TestW2_2B_Type3FontMatrixAndName(t *testing.T) {
	doc := New()
	doc.Compress = false
	doc.SetPageSize(PageSize{W: 200, H: 100})
	t3 := doc.NewType3Font("My Icons (v2)", 2048)
	t3.AddMaskGlyph('A', 1024, func(g *Page) {
		g.Rect(0, 0, 1024, 2048, Fill)
	})
	t3b := doc.NewType3Font("UPM2000", 2000)
	t3b.AddMaskGlyph('B', 1000, func(g *Page) {
		g.Rect(0, 0, 1000, 2000, Fill)
	})
	// NaN unitsPerEm must fall back cleanly to 1000.
	t3NaN := doc.NewType3Font("NaNUPM", math.NaN())
	if t3NaN.unitsPerEm != 1000 {
		t.Fatalf("NaN unitsPerEm = %v, want 1000", t3NaN.unitsPerEm)
	}

	p := doc.AddPage()
	p.SetFillColor(Black)
	p.SetFont(t3.Font(), 32)
	p.Text(20, 60, "AA")
	p.SetFont(t3b.Font(), 24)
	p.Text(100, 60, "B")

	raw := docBytes(t, doc)
	if !bytes.Contains(raw, []byte("/Name /My#20Icons#20#28v2#29")) {
		t.Errorf("expected escaped Type 3 /Name in output, raw missing /My#20Icons#20#28v2#29")
	}
	if bytes.Contains(raw, []byte("/FontMatrix [0 0 0 0 0 0]")) {
		t.Fatal("Type 3 emitted singular /FontMatrix [0 0 0 0 0 0]")
	}
	if !bytes.Contains(raw, []byte("/FontMatrix [0.00048828125 0 0 0.00048828125 0 0]")) {
		t.Errorf("expected exact 1/2048 FontMatrix in output")
	}
	if !bytes.Contains(raw, []byte("/FontMatrix [0.0005 0 0 0.0005 0 0]")) {
		t.Errorf("expected exact 1/2000 FontMatrix (0.0005) in output")
	}

	r := NewReaderOrFail(t, raw)
	txt, err := r.PageText(0)
	if err != nil || !strings.Contains(txt, "AA") || !strings.Contains(txt, "B") {
		t.Fatalf("PageText(0) = %q, err=%v", txt, err)
	}
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	dark := 0
	for y := 25; y < 65; y++ {
		for x := 20; x < 60; x++ {
			rr, gg, bb, _ := img.At(x, y).RGBA()
			if rr>>8 < 100 && gg>>8 < 100 && bb>>8 < 100 {
				dark++
			}
		}
	}
	if dark < 100 {
		t.Errorf("expected visible Type 3 glyphs at 2048 UPM, got only %d dark pixels", dark)
	}
	checkWithQPDF(t, raw, "")
}

// Findings [99, 105]: Linearize preserves exact reals and inherited /CropBox.
func TestW2_2B_LinearizeExactRealsAndCropBox(t *testing.T) {
	cs := "q /Fm1 Do Q"
	fm := "0 0 100 100 re f"
	pdf := buildClassicPDF(t, map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 /MediaBox [0 0 400 500] /CropBox [10 20 300 400] >>",
		3: "<< /Type /Page /Parent 2 0 R /Resources << /XObject << /Fm1 5 0 R >> >> /Contents 4 0 R >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(cs), cs),
		5: fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 2048 2048] /Matrix [0.00048828125 0 0 0.00048828125 0 0] /Length %d >>\nstream\n%s\nendstream", len(fm), fm),
	}, nil, "/Root 1 0 R")

	r := NewReaderOrFail(t, pdf)
	var out bytes.Buffer
	if err := Linearize(r, &out); err != nil {
		t.Fatalf("Linearize: %v", err)
	}
	rLin := NewReaderOrFail(t, out.Bytes())
	if !rLin.IsLinearized() {
		t.Fatal("expected linearized")
	}
	// Check inherited /CropBox was pinned onto page 0.
	cbArr, ok := rLin.Resolve(rLin.pages[0].dict["CropBox"]).(Array)
	if !ok || len(cbArr) != 4 {
		t.Fatalf("page 0 CropBox missing after Linearize: %#v", rLin.pages[0].dict["CropBox"])
	}
	wantCB := [4]float64{10, 20, 300, 400}
	for i, w := range wantCB {
		if f, ok := toFloat(rLin.Resolve(cbArr[i])); !ok || math.Abs(f-w) > 1e-6 {
			t.Errorf("CropBox[%d] = %v, want %v", i, cbArr[i], w)
		}
	}
	// Check Form XObject /Matrix retained full precision (not rounded to 0).
	res := rLin.resolve(rLin.pages[0].resources).(Dict)
	xobjs := rLin.resolve(res["XObject"]).(Dict)
	fmStm := rLin.resolve(xobjs["Fm1"]).(*rawStream)
	mat := rLin.resolve(fmStm.dict["Matrix"]).(Array)
	sx, ok := toFloat(rLin.resolve(mat[0]))
	if !ok || math.Abs(sx-1.0/2048.0) > 1e-12 {
		t.Errorf("Matrix[0] = %v, want %v", mat[0], 1.0/2048.0)
	}
	checkLinearizedWithQPDF(t, out.Bytes(), "")
}

// Findings [100, 163, 199]: BeginGroup on EditPage/UpdatablePage, inside NewTilingPattern, and with BeginLayer.
func TestW2_2B_BeginGroupEditPagePatternAndLayers(t *testing.T) {
	t.Run("EditPage_BeginGroup_NestedAndHiddenLayer", func(t *testing.T) {
		src := New()
		src.SetPageSize(PageSize{W: 200, H: 200})
		sp := src.AddPage()
		sp.SetFont(Helvetica, 12)
		sp.Text(10, 20, "Original")
		rSrc := NewReaderOrFail(t, docBytes(t, src))

		doc := New()
		doc.Compress = false
		hidden, err := doc.AddLayer("HiddenLayer", false)
		if err != nil {
			t.Fatal(err)
		}
		visible, err := doc.AddLayer("VisibleLayer", true)
		if err != nil {
			t.Fatal(err)
		}
		ep, err := doc.EditPage(rSrc, 0)
		if err != nil {
			t.Fatalf("EditPage: %v", err)
		}
		if ep.Page.resPrefix == "" {
			t.Fatal("expected non-empty resPrefix on EditPage")
		}
		ep.BeginGroup(true, false)
		ep.SetFont(Helvetica, 14)
		ep.SetFillColor(RGB(200, 0, 0))
		ep.Text(20, 60, "GroupTextOK")
		// Hidden layer inside transparency group must be declared in /Resources /Properties and hidden.
		ep.BeginLayer(hidden)
		ep.SetFillColor(RGB(0, 0, 255))
		ep.Rect(20, 100, 50, 50, Fill)
		ep.EndLayer()
		// Visible layer inside nested group must render.
		ep.BeginGroup(true, false)
		ep.BeginLayer(visible)
		ep.SetFillColor(RGB(0, 180, 0))
		ep.Rect(100, 100, 50, 50, Fill)
		ep.EndLayer()
		ep.EndGroup()
		ep.EndGroup()

		raw := docBytes(t, doc)
		rOut := NewReaderOrFail(t, raw)
		txt, err := rOut.PageText(0)
		if err != nil || !strings.Contains(txt, "GroupTextOK") {
			t.Fatalf("PageText(0) = %q, err=%v", txt, err)
		}
		// Render: (45,125) is inside hidden blue rect (must remain white); (125,125) is inside visible green rect.
		img, err := rOut.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatalf("RenderPage: %v", err)
		}
		hr, hg, hb, _ := img.At(45, 125).RGBA()
		if hr>>8 < 240 || hg>>8 < 240 || hb>>8 < 240 {
			t.Errorf("hidden layer inside BeginGroup rendered visibly: rgb(%d,%d,%d)", hr>>8, hg>>8, hb>>8)
		}
		vr, vg, vb, _ := img.At(125, 125).RGBA()
		if vr>>8 > 40 || vg>>8 < 140 || vb>>8 > 40 {
			t.Errorf("visible nested group layer did not render green: rgb(%d,%d,%d)", vr>>8, vg>>8, vb>>8)
		}
	})

	t.Run("UpdatablePage_BeginGroup", func(t *testing.T) {
		src := New()
		src.SetPageSize(PageSize{W: 200, H: 150})
		sp := src.AddPage()
		sp.SetFont(Helvetica, 12)
		sp.Text(10, 20, "BaseText")
		rSrc := NewReaderOrFail(t, docBytes(t, src))

		u := Update(rSrc)
		up, err := u.Page(0)
		if err != nil {
			t.Fatal(err)
		}
		up.BeginGroup(true, false)
		up.SetFont(Helvetica, 12)
		up.SetAlpha(0.8, 0.8)
		up.Text(20, 80, "UpdatedGroupText")
		up.EndGroup()

		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatalf("Updater.WriteTo: %v", err)
		}
		rOut := NewReaderOrFail(t, out.Bytes())
		txt, err := rOut.PageText(0)
		if err != nil || !strings.Contains(txt, "UpdatedGroupText") {
			t.Fatalf("PageText(0) = %q, err=%v", txt, err)
		}
	})

	t.Run("NewTilingPattern_WithBeginGroup", func(t *testing.T) {
		doc := New()
		doc.Compress = false
		doc.SetPageSize(PageSize{W: 100, H: 100})
		pat := doc.NewTilingPattern(20, 20, func(cell *Page) {
			cell.BeginGroup(true, false)
			cell.SetFillColor(RGB(220, 0, 0))
			cell.Rect(0, 0, 20, 20, Fill)
			cell.EndGroup()
		})
		p := doc.AddPage()
		p.SetFillPattern(pat)
		p.Rect(0, 0, 100, 100, Fill)

		raw := docBytes(t, doc)
		rOut := NewReaderOrFail(t, raw)
		// Verify pattern declares /X1 in /Resources /XObject and XObject does not cyclically list /P1.
		res := rOut.resolve(rOut.pages[0].resources).(Dict)
		pats := rOut.resolve(res["Pattern"]).(Dict)
		patStm := rOut.resolve(pats["P1"]).(*rawStream)
		patRes := rOut.resolve(patStm.dict["Resources"]).(Dict)
		patXObjs, ok := rOut.resolve(patRes["XObject"]).(Dict)
		if !ok || patXObjs["X1"] == nil {
			t.Fatalf("TilingPattern /Resources /XObject missing /X1: %#v", patRes)
		}
		xoStm := rOut.resolve(patXObjs["X1"]).(*rawStream)
		xoRes := rOut.resolve(xoStm.dict["Resources"]).(Dict)
		if xoPats, ok := rOut.resolve(xoRes["Pattern"]).(Dict); ok && xoPats["P1"] != nil {
			t.Errorf("cyclic /Pattern /P1 reference inside Form XObject owned by pattern")
		}
		img, err := rOut.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
		if err != nil {
			t.Fatalf("RenderPage: %v", err)
		}
		rr, gg, bb, _ := img.At(50, 50).RGBA()
		if rr>>8 < 180 || gg>>8 > 40 || bb>>8 > 40 {
			t.Errorf("pattern with BeginGroup rendered rgb(%d,%d,%d), want red", rr>>8, gg>>8, bb>>8)
		}
	})
}

// Findings [101, 102, 103]: Linearize threads/beads, outline indirect /A /Dest /SE,
// indirect stream /Length, and Outline Hint Table consistency.
func TestW2_2B_LinearizeThreadsOutlinesIndirectLengthAndHintTable(t *testing.T) {
	t.Run("ThreadsAndOutlineIndirectTargets", func(t *testing.T) {
		doc := New()
		p0 := doc.AddPage()
		p0.SetFont(Helvetica, 12)
		p0.Text(50, 50, "Article Page 1")
		p1 := doc.AddPage()
		p1.SetFont(Helvetica, 12)
		p1.Text(50, 50, "Article Page 2")
		doc.AddArticle(Article{
			Title:  "Lead Story",
			Author: "Reporter",
			Beads: []ArticleBead{
				{Page: 0, Rect: [4]float64{50, 50, 200, 100}},
				{Page: 1, Rect: [4]float64{50, 50, 200, 100}},
			},
		})
		base := docBytes(t, doc)
		rBase := NewReaderOrFail(t, base)

		// Also attach an outline with indirect /A and indirect /Dest.
		u := Update(rBase)
		actNum := u.add(Dict{"Type": Name("Action"), "S": Name("URI"), "URI": String("https://example.invalid/lin")})
		destNum := u.add(Array{Ref{Num: rBase.pageRefs[1]}, Name("Fit")})
		seNum := u.add(Dict{"Type": Name("StructElem"), "S": Name("H1")})
		item2Num := u.nextID
		u.nextID++
		item1Num := u.nextID
		u.nextID++
		outRootNum := u.nextID
		u.nextID++
		u.set(item1Num, Dict{
			"Title":  String("Indirect Action"),
			"Parent": Ref{Num: outRootNum},
			"Next":   Ref{Num: item2Num},
			"A":      Ref{Num: actNum},
			"SE":     Ref{Num: seNum},
		})
		u.set(item2Num, Dict{
			"Title":  String("Indirect Dest"),
			"Parent": Ref{Num: outRootNum},
			"Prev":   Ref{Num: item1Num},
			"Dest":   Ref{Num: destNum},
		})
		u.set(outRootNum, Dict{
			"Type":  Name("Outlines"),
			"First": Ref{Num: item1Num},
			"Last":  Ref{Num: item2Num},
			"Count": int64(2),
		})
		if err := u.SetCatalogEntry("Outlines", Ref{Num: outRootNum}); err != nil {
			t.Fatal(err)
		}
		var withOut bytes.Buffer
		if _, err := u.WriteTo(&withOut); err != nil {
			t.Fatal(err)
		}

		rWithOut := NewReaderOrFail(t, withOut.Bytes())
		var lin bytes.Buffer
		if err := Linearize(rWithOut, &lin); err != nil {
			t.Fatalf("Linearize: %v", err)
		}
		rLin := NewReaderOrFail(t, lin.Bytes())
		arts := rLin.Articles()
		if len(arts) != 1 || len(arts[0].Beads) != 2 {
			t.Fatalf("Articles after Linearize = %+v, want 1 article with 2 beads", arts)
		}
		if arts[0].Beads[0].Page != 0 || arts[0].Beads[1].Page != 1 {
			t.Errorf("bead pages = %d,%d, want 0,1", arts[0].Beads[0].Page, arts[0].Beads[1].Page)
		}
		outs := rLin.Outlines()
		if len(outs) != 2 {
			t.Fatalf("Outlines len = %d, want 2: %+v", len(outs), outs)
		}
		if outs[0].Action == nil || outs[0].Action.URI != "https://example.invalid/lin" {
			t.Errorf("outline[0] indirect /A dropped: %+v", outs[0])
		}
		if outs[1].Page != 1 {
			t.Errorf("outline[1] indirect /Dest dropped: page=%d, want 1", outs[1].Page)
		}
		// Verify indirect /SE was also preserved (not rewritten to null).
		outRootDict := rLin.resolve(rLin.Catalog()["Outlines"]).(Dict)
		firstItem := rLin.resolve(outRootDict["First"]).(Dict)
		seDict, ok := rLin.resolve(firstItem["SE"]).(Dict)
		if !ok || seDict["S"] != Name("H1") {
			t.Errorf("outline[0] indirect /SE dropped: %#v", firstItem["SE"])
		}
		checkLinearizedWithQPDF(t, lin.Bytes(), "")
	})

	t.Run("IndirectStreamLengthNotOrphaned", func(t *testing.T) {
		cs := "BT /F1 12 Tf 72 72 Td (IndirectLenOK) Tj ET"
		pdf := buildClassicPDF(t, map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 6 0 R >> >> /Contents 4 0 R >>",
			4: "<< /Length 5 0 R >>\nstream\n" + cs + "\nendstream",
			5: fmt.Sprintf("%d", len(cs)),
			6: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		}, nil, "/Root 1 0 R")

		r := NewReaderOrFail(t, pdf)
		var lin bytes.Buffer
		if err := Linearize(r, &lin); err != nil {
			t.Fatalf("Linearize: %v", err)
		}
		rLin := NewReaderOrFail(t, lin.Bytes())
		// No object in the linearized PDF should be a bare integer equal to len(cs).
		for num := range rLin.xref {
			if v, err := rLin.object(num); err == nil {
				if iv, ok := v.(int64); ok && iv == int64(len(cs)) {
					t.Errorf("orphan indirect /Length integer object %d survived in linearized PDF", num)
				}
			}
		}
		if txt, err := rLin.PageText(0); err != nil || !strings.Contains(txt, "IndirectLenOK") {
			t.Fatalf("PageText(0) = %q, err=%v", txt, err)
		}
		checkLinearizedWithQPDF(t, lin.Bytes(), "")
	})

	t.Run("SharedOutlineTitleAndCraftedOutlinesToPages", func(t *testing.T) {
		// Case A: indirect /Title shared with Page 0 (/PieceInfo or custom key).
		cs := "BT /F1 12 Tf 50 50 Td (Shared) Tj ET"
		pdfShared := buildClassicPDF(t, map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /Outlines 7 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R /CustomTitle 6 0 R >>",
			4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(cs), cs),
			5: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			6: "(SharedOutlineTitle)",
			7: "<< /Type /Outlines /First 8 0 R /Last 8 0 R /Count 1 >>",
			8: "<< /Title 6 0 R /Parent 7 0 R /Dest [3 0 R /Fit] >>",
		}, nil, "/Root 1 0 R")

		rShared := NewReaderOrFail(t, pdfShared)
		var linShared bytes.Buffer
		if err := Linearize(rShared, &linShared); err != nil {
			t.Fatalf("Linearize shared outline title: %v", err)
		}
		rLin := NewReaderOrFail(t, linShared.Bytes())
		// Check Primary Hint Stream's Outline Hint Table length is small positive (no uint32 wraparound!).
		for num := range rLin.xref {
			obj, err := rLin.object(num)
			if err != nil {
				continue
			}
			stm, ok := obj.(*rawStream)
			if !ok || stm.dict["S"] == nil || stm.dict["O"] == nil {
				continue
			}
			oOff, _ := toInt(stm.dict["O"])
			if oOff+16 > len(stm.data) {
				t.Fatalf("Outline Hint Table offset %d out of bounds (len=%d)", oOff, len(stm.data))
			}
			outCount := binary.BigEndian.Uint32(stm.data[oOff+8 : oOff+12])
			outLen := binary.BigEndian.Uint32(stm.data[oOff+12 : oOff+16])
			if outCount != 2 {
				t.Errorf("Outline Hint Table count = %d, want 2 (excluding shared Title in Part 6)", outCount)
			}
			if outLen == 0 || outLen > uint32(len(linShared.Bytes())) {
				t.Errorf("Outline Hint Table length = %d (fileLen=%d) — wraparound/invalid!", outLen, len(linShared.Bytes()))
			}
		}
		// qpdf < 12.4.2 had an upstream linearization-checker bug that misclassified
		// objects shared between Page 0 and /Outlines out of Part 6 into Part 9
		// (fixed in qpdf 12.4.2, whose own --linearize matches gopdf's Part 6 count).
		if qpdfVersionAtLeast(12, 4, 2) {
			checkLinearizedWithQPDF(t, linShared.Bytes(), "")
		} else if _, err := exec.LookPath("qpdf"); err == nil {
			dir := t.TempDir()
			inPath := filepath.Join(dir, "lin.pdf")
			outPath := filepath.Join(dir, "recheck.pdf")
			if err := os.WriteFile(inPath, linShared.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("qpdf", inPath, outPath).CombinedOutput(); err != nil {
				t.Errorf("qpdf parse check failed: %v\n%s", err, out)
			}
		}

		// Case B: crafted /Outlines pointing to /Pages must not corrupt /Pages or /E.
		pdfCraft := buildClassicPDF(t, map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /Outlines 6 0 R /PageMode /UseOutlines >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
			4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(cs), cs),
			5: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			6: "<< /Type /Outlines /First 7 0 R /Last 7 0 R /Count 1 >>",
			7: "<< /Title (Bad) /Parent 6 0 R /Extra 2 0 R >>",
		}, nil, "/Root 1 0 R")
		rCraft := NewReaderOrFail(t, pdfCraft)
		var linCraft bytes.Buffer
		if err := Linearize(rCraft, &linCraft); err != nil {
			t.Fatalf("Linearize crafted outline: %v", err)
		}
		rCraftLin := NewReaderOrFail(t, linCraft.Bytes())
		if rCraftLin.NumPages() != 1 {
			t.Fatalf("NumPages = %d, want 1", rCraftLin.NumPages())
		}
	})
}

// Findings [104, 136, 177]: writePageResources merges layers and mcAF into existing /Properties.
func TestW2_2B_WritePageResourcesPropertiesMerge(t *testing.T) {
	for _, indirectProps := range []bool{false, true} {
		name := "DirectProperties"
		if indirectProps {
			name = "IndirectProperties"
		}
		t.Run(name, func(t *testing.T) {
			cs := "BT /F1 12 Tf 40 40 Td (Src) Tj ET"
			objs := map[int]string{
				1: "<< /Type /Catalog /Pages 2 0 R >>",
				2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
				4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(cs), cs),
				5: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			}
			if indirectProps {
				objs[3] = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 5 0 R >> /Properties 6 0 R >> /Contents 4 0 R >>"
				objs[6] = "<< /MC0 << /Tag (ExistingProp) >> >>"
			} else {
				objs[3] = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 5 0 R >> /Properties << /MC0 << /Tag (ExistingProp) >> >> >> /Contents 4 0 R >>"
			}
			rSrc := NewReaderOrFail(t, buildClassicPDF(t, objs, nil, "/Root 1 0 R"))

			doc := New()
			layer, err := doc.AddLayer("EditLayer", true)
			if err != nil {
				t.Fatal(err)
			}
			ep, err := doc.EditPage(rSrc, 0)
			if err != nil {
				t.Fatalf("EditPage: %v", err)
			}
			ep.BeginLayer(layer)
			ep.BeginAssociatedFile(AssociatedFileSpec{
				Name:         "snippet.csv",
				Data:         []byte("k,v\n1,2\n"),
				MIMEType:     "text/csv",
				Relationship: AFData,
			})
			ep.SetFont(Helvetica, 12)
			ep.Text(40, 80, "Layered AF Text")
			ep.EndAssociatedFile()
			ep.EndLayer()

			rOut := NewReaderOrFail(t, docBytes(t, doc))
			res := rOut.Resolve(rOut.pages[0].resources).(Dict)
			props, ok := rOut.Resolve(res["Properties"]).(Dict)
			if !ok {
				t.Fatalf("page /Resources /Properties missing: %#v", res)
			}
			if props["MC0"] == nil {
				t.Errorf("existing /MC0 property dropped: %#v", props)
			}
			if props["GpOC0"] == nil {
				t.Errorf("new layer /GpOC0 missing from merged /Properties: %#v", props)
			}
			if props["GpAF1"] == nil {
				t.Errorf("new marked-content /GpAF1 missing from merged /Properties: %#v", props)
			}
			mcAF, err := rOut.MarkedContentAssociatedFiles(0)
			if err != nil || len(mcAF) != 1 || mcAF[0].Name != "snippet.csv" {
				t.Fatalf("MarkedContentAssociatedFiles = %+v, err=%v", mcAF, err)
			}
		})
	}
}

// Findings [107, 108, 109]: ObjStm offset overflow, stream /Length overflow, and ObjStm /N OOM cap.
func TestW2_2B_ReaderIntOverflowsAndObjStmOOM(t *testing.T) {
	t.Run("ObjStmOffsetIntOverflow_NoPanic", func(t *testing.T) {
		// Crafted /ObjStm with /First 26 and offset math.MaxInt64.
		hdr := "3 9223372036854775807     "
		body := "(ok)"
		stmPayload := hdr + body
		var buf bytes.Buffer
		buf.WriteString("%PDF-1.5\n")
		off1 := buf.Len()
		buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R /Bad 3 0 R >>\nendobj\n")
		off2 := buf.Len()
		buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [4 0 R] /Count 1 >>\nendobj\n")
		off4 := buf.Len()
		buf.WriteString("4 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] >>\nendobj\n")
		off5 := buf.Len()
		fmt.Fprintf(&buf, "5 0 obj\n<< /Type /ObjStm /N 1 /First %d /Length %d >>\nstream\n%s\nendstream\nendobj\n",
			len(hdr), len(stmPayload), stmPayload)

		// Build xref stream indexing obj 3 inside ObjStm 5 at idx 0.
		xrefOff := buf.Len()
		var xtab bytes.Buffer
		put := func(typ byte, f2, f3 int) {
			xtab.Write([]byte{typ, byte(f2 >> 24), byte(f2 >> 16), byte(f2 >> 8), byte(f2), byte(f3 >> 8), byte(f3)})
		}
		put(0, 0, 0xFFFF)
		put(1, off1, 0)
		put(1, off2, 0)
		put(2, 5, 0)
		put(1, off4, 0)
		put(1, off5, 0)
		put(1, xrefOff, 0)
		fmt.Fprintf(&buf, "6 0 obj\n<< /Type /XRef /Size 7 /W [1 4 2] /Root 1 0 R /Length %d >>\nstream\n", xtab.Len())
		buf.Write(xtab.Bytes())
		fmt.Fprintf(&buf, "\nendstream\nendobj\nstartxref\n%d\n%%%%EOF\n", xrefOff)

		r, err := NewReader(buf.Bytes())
		if err != nil {
			t.Fatalf("NewReader unexpected error: %v", err)
		}
		if v := r.Resolve(r.Catalog()["Bad"]); v != nil {
			t.Errorf("overflow offset resolved to %#v, want nil", v)
		}
	})

	t.Run("StreamLengthIntOverflow_NoPanic", func(t *testing.T) {
		pdf := buildClassicPDF(t, map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
			4: "<< /Length 9223372036854775807 >>\nstream\nBT /F1 12 Tf 10 10 Td (Recovered) Tj ET\nendstream",
			5: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		}, nil, "/Root 1 0 R")

		r := NewReaderOrFail(t, pdf)
		txt, err := r.PageText(0)
		if err != nil {
			t.Fatalf("PageText(0) err = %v", err)
		}
		if !strings.Contains(txt, "Recovered") {
			t.Errorf("PageText(0) = %q, want Recovered via endstream fallback", txt)
		}
		if followedByEndstream([]byte("endstream"), -1) {
			t.Error("followedByEndstream accepted negative pos")
		}
	})

	t.Run("ObjStmHugeNPreallocCapped", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString("%PDF-1.5\n")
		off1 := buf.Len()
		buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R /Bad 3 0 R >>\nendobj\n")
		off2 := buf.Len()
		buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [4 0 R] /Count 1 >>\nendobj\n")
		off4 := buf.Len()
		buf.WriteString("4 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] >>\nendobj\n")
		off5 := buf.Len()
		buf.WriteString("5 0 obj\n<< /Type /ObjStm /N 8388608 /First 0 /Length 0 >>\nstream\n\nendstream\nendobj\n")
		xrefOff := buf.Len()
		var xtab bytes.Buffer
		put := func(typ byte, f2, f3 int) {
			xtab.Write([]byte{typ, byte(f2 >> 24), byte(f2 >> 16), byte(f2 >> 8), byte(f2), byte(f3 >> 8), byte(f3)})
		}
		put(0, 0, 0xFFFF)
		put(1, off1, 0)
		put(1, off2, 0)
		put(2, 5, 0)
		put(1, off4, 0)
		put(1, off5, 0)
		put(1, xrefOff, 0)
		fmt.Fprintf(&buf, "6 0 obj\n<< /Type /XRef /Size 7 /W [1 4 2] /Root 1 0 R /Length %d >>\nstream\n", xtab.Len())
		buf.Write(xtab.Bytes())
		fmt.Fprintf(&buf, "\nendstream\nendobj\nstartxref\n%d\n%%%%EOF\n", xrefOff)

		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		r := NewReaderOrFail(t, buf.Bytes())
		_ = r.Resolve(r.Catalog()["Bad"])
		runtime.ReadMemStats(&after)
		// TotalAlloc increase must be tiny (< 10 MiB), not ~400 MiB!
		delta := after.TotalAlloc - before.TotalAlloc
		if delta > 10<<20 {
			t.Errorf("ObjStm with /First 0 /N 8388608 allocated %d bytes (OOM amplification)", delta)
		}
	})
}

// Finding [112]: Updater preserves encrypted Form XObjects carrying /Filter /Crypt.
func TestW2_2B_UpdaterCryptFilterFormXObject(t *testing.T) {
	// Build a base AES-256 encrypted PDF, then attach an unencrypted (/Filter /Crypt /Name /Identity) Form XObject.
	doc := New()
	doc.Compress = false
	doc.Encrypt("pw", "owner", AllowAll, AES256)
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(50, 50, "OuterPage")
	base := docBytes(t, doc)

	rBase, err := NewReaderPassword(base, "pw")
	if err != nil {
		t.Fatal(err)
	}
	// Inject a Form XObject with /Filter /Crypt /DecodeParms << /Name /Identity >> via Updater.
	uSetup := Update(rBase)
	formBody := []byte("BT /F1 12 Tf 50 120 Td (IdentityFormText) Tj ET")
	page0 := cloneDict(rBase.pages[0].dict)
	res0 := cloneDict(rBase.Resolve(page0["Resources"]).(Dict))
	fontDict := rBase.Resolve(res0["Font"]).(Dict)
	formNum := uSetup.add(&rawStream{
		dict: Dict{
			"Type":        Name("XObject"),
			"Subtype":     Name("Form"),
			"BBox":        Array{0.0, 0.0, 300.0, 300.0},
			"Resources":   Dict{"Font": fontDict},
			"Filter":      Name("Crypt"),
			"DecodeParms": Dict{"Name": Name("Identity")},
		},
		data: formBody,
	})
	xobjs := Dict{"FmCrypt": Ref{Num: formNum}}
	if oldX, ok := rBase.Resolve(res0["XObject"]).(Dict); ok {
		for k, v := range oldX {
			xobjs[k] = v
		}
	}
	res0["XObject"] = xobjs
	page0["Resources"] = res0
	extraStreamNum := uSetup.add(&rawStream{dict: Dict{}, data: []byte("\nq /FmCrypt Do Q\n")})
	page0["Contents"] = Array{page0["Contents"], Ref{Num: extraStreamNum}}
	p0Num, _ := rBase.pageObjectNumber(0)
	uSetup.set(p0Num, page0)

	var withForm bytes.Buffer
	if _, err := uSetup.WriteTo(&withForm); err != nil {
		t.Fatalf("setup WriteTo: %v", err)
	}
	// First check: even writing the /Filter /Crypt /Name /Identity form via Updater must keep it readable!
	rForm, err := NewReaderPassword(withForm.Bytes(), "pw")
	if err != nil {
		t.Fatalf("open withForm: %v", err)
	}
	if txt, err := rForm.PageText(0); err != nil || !strings.Contains(txt, "IdentityFormText") {
		t.Fatalf("before update PageText(0) = %q, err=%v", txt, err)
	}

	// No-op Page(0) without edits must leave file untouched (not eagerly adopting the form).
	uNoop := Update(rForm)
	if _, err := uNoop.Page(0); err != nil {
		t.Fatal(err)
	}
	var noopOut bytes.Buffer
	if _, err := uNoop.WriteTo(&noopOut); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(noopOut.Bytes(), withForm.Bytes()) {
		t.Errorf("calling u.Page(0) with no edits modified output (%d -> %d bytes)", len(withForm.Bytes()), noopOut.Len())
	}

	// Drawing on Page(0) without editing the form must keep the /Filter /Crypt form intact!
	uDraw := Update(rForm)
	up, err := uDraw.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	up.SetFont(Helvetica, 12)
	up.Text(50, 200, "OverlayStamp")
	var drawnOut bytes.Buffer
	if _, err := uDraw.WriteTo(&drawnOut); err != nil {
		t.Fatal(err)
	}
	rAfter, err := NewReaderPassword(drawnOut.Bytes(), "pw")
	if err != nil {
		t.Fatalf("reopen after draw: %v", err)
	}
	txt, err := rAfter.PageText(0)
	if err != nil || !strings.Contains(txt, "IdentityFormText") || !strings.Contains(txt, "OverlayStamp") {
		t.Fatalf("after draw PageText(0) = %q, err=%v", txt, err)
	}
}

// Finding [114]: pageContent strict generation matching and chained indirect /Contents.
func TestW2_2B_PageContentGenCheckAndChainedIndirect(t *testing.T) {
	t.Run("WrongGenContentsIgnored", func(t *testing.T) {
		cs := "BT /F1 12 Tf 40 40 Td (StaleGenSecret) Tj ET"
		pdf := buildClassicPDF(t, map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
			4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(cs), cs),
			5: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		}, map[int]int{4: 1}, "/Root 1 0 R")

		r := NewReaderOrFail(t, pdf)
		txt, err := r.PageText(0)
		if err != nil {
			t.Fatalf("PageText(0) err = %v", err)
		}
		if strings.Contains(txt, "StaleGenSecret") {
			t.Errorf("wrong-generation /Contents 4 0 R resolved gen-1 stream: %q", txt)
		}
	})

	t.Run("ChainedIndirectContents", func(t *testing.T) {
		cs := "BT /F1 12 Tf 40 40 Td (ChainedIndirectOK) Tj ET"
		pdf := buildClassicPDF(t, map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
			4: "6 0 R",
			5: "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			6: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(cs), cs),
		}, nil, "/Root 1 0 R")

		r := NewReaderOrFail(t, pdf)
		txt, err := r.PageText(0)
		if err != nil || !strings.Contains(txt, "ChainedIndirectOK") {
			t.Fatalf("chained indirect /Contents PageText(0) = %q, err=%v", txt, err)
		}
	})

	t.Run("ObjStmNonZeroGenRefResolvesNull", func(t *testing.T) {
		doc := New()
		doc.CompressObjects = true
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(50, 50, "Packed")
		r := NewReaderOrFail(t, docBytes(t, doc))
		catRef := r.trailer["Root"].(Ref)
		if !r.xref[catRef.Num].inObjStm {
			t.Fatal("expected catalog to be packed in /ObjStm")
		}
		if got := r.Resolve(Ref{Num: catRef.Num, Gen: 1}); got != nil {
			t.Errorf("non-zero gen ref to ObjStm object resolved to %#v, want nil", got)
		}
	})
}

// Finding [115]: Deterministic /ObjStm repair order and encrypted /ObjStm repair.
func TestW2_2B_RepairDeterministicObjStmAndEncryptedObjStm(t *testing.T) {
	t.Run("DeterministicNewerObjStmWins", func(t *testing.T) {
		csOld := "BT /F1 12 Tf 40 40 Td (OLD_VERSION) Tj ET"
		csNew := "BT /F1 12 Tf 40 40 Td (NEW_VERSION) Tj ET"

		// Two /ObjStm objects (obj 10 older, obj 11 newer) both defining Page obj 3.
		oldBody := "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 6 0 R >> >> /Contents 4 0 R >>"
		oldHdr := "3 0 "
		oldStm := oldHdr + oldBody

		newBody := "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Resources << /Font << /F1 6 0 R >> >> /Contents 5 0 R >>"
		newHdr := "3 0 "
		newStm := newHdr + newBody

		var buf bytes.Buffer
		buf.WriteString("%PDF-1.5\n")
		buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
		buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
		fmt.Fprintf(&buf, "4 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(csOld), csOld)
		fmt.Fprintf(&buf, "5 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(csNew), csNew)
		buf.WriteString("6 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n")
		fmt.Fprintf(&buf, "10 0 obj\n<< /Type /ObjStm /N 1 /First %d /Length %d >>\nstream\n%s\nendstream\nendobj\n",
			len(oldHdr), len(oldStm), oldStm)
		fmt.Fprintf(&buf, "11 0 obj\n<< /Type /ObjStm /N 1 /First %d /Length %d >>\nstream\n%s\nendstream\nendobj\n",
			len(newHdr), len(newStm), newStm)
		buf.WriteString("trailer\n<< /Root 1 0 R >>\nstartxref\n999999\n%%EOF\n")
		damaged := buf.Bytes()

		for i := 0; i < 20; i++ {
			r, err := NewReader(damaged)
			if err != nil {
				t.Fatalf("attempt %d: repair failed: %v", i, err)
			}
			if !r.Repaired() {
				t.Fatalf("attempt %d: expected Repaired() == true", i)
			}
			txt, err := r.PageText(0)
			if err != nil || !strings.Contains(txt, "NEW_VERSION") || strings.Contains(txt, "OLD_VERSION") {
				t.Fatalf("attempt %d: PageText(0) = %q, err=%v (want NEW_VERSION deterministically)", i, txt, err)
			}
		}
	})

	t.Run("EncryptedObjStmRepair", func(t *testing.T) {
		doc := New()
		doc.CompressObjects = true
		doc.Encrypt("secretpw", "ownerpw", AllowAll, AES256)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(50, 50, "EncryptedObjStmRepaired")
		raw := docBytes(t, doc)

		// Corrupt startxref so Reader enters repair(password) with encrypted /ObjStm.
		idx := bytes.LastIndex(raw, []byte("startxref"))
		if idx < 0 {
			t.Fatal("startxref not found")
		}
		damaged := append(append([]byte(nil), raw[:idx]...), []byte("startxref\n9999999\n%%EOF\n")...)

		// Wrong password must still fail with ErrPasswordRequired.
		if _, err := NewReaderPassword(damaged, "wrong"); !errors.Is(err, ErrPasswordRequired) {
			t.Errorf("wrong password on damaged encrypted ObjStm: err=%v, want ErrPasswordRequired", err)
		}

		r, err := NewReaderPassword(damaged, "secretpw")
		if err != nil {
			t.Fatalf("repair encrypted ObjStm failed: %v", err)
		}
		if !r.Repaired() {
			t.Error("expected Repaired() == true")
		}
		txt, err := r.PageText(0)
		if err != nil || !strings.Contains(txt, "EncryptedObjStmRepaired") {
			t.Fatalf("PageText(0) = %q, err=%v", txt, err)
		}
	})
}

// Finding [116]: /XRef stream dict is not decrypted and streamCryptMethod resolves indirect /Filter & /DecodeParms.
func TestW2_2B_DecryptXRefStreamAndIndirectFilterDecodeParms(t *testing.T) {
	t.Run("XRefStreamDictNotDecrypted_AES256GCM", func(t *testing.T) {
		doc := New()
		doc.CompressObjects = true
		doc.Encrypt("u", "o", AllowAll, AES256GCM)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(50, 50, "GCM XRef Test")
		raw := docBytes(t, doc)

		r, err := NewReaderPassword(raw, "u")
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		// Locate the /XRef stream object number via startXref offset.
		xrefNum := 0
		for num, e := range r.xref {
			if !e.inObjStm && e.offset == r.startXref {
				xrefNum = num
				break
			}
		}
		if xrefNum == 0 {
			t.Fatal("failed to locate /XRef stream object number")
		}
		obj, err := r.object(xrefNum)
		if err != nil {
			t.Fatalf("loading /XRef stream object %d failed (was dict decrypted?): %v", xrefNum, err)
		}
		stm, ok := obj.(*rawStream)
		if !ok || stm.dict["Type"] != Name("XRef") {
			t.Fatalf("object %d = %#v, want /XRef *rawStream", xrefNum, obj)
		}
		wantID := r.trailer["ID"].(Array)[0].(String)
		gotID := stm.dict["ID"].(Array)[0].(String)
		if !bytes.Equal(wantID, gotID) {
			t.Errorf("/XRef /ID corrupted by decryption: got %x, want %x", []byte(gotID), []byte(wantID))
		}
	})

	t.Run("IndirectFilterAndDecodeParmsInStreamCryptMethod", func(t *testing.T) {
		doc := New()
		doc.Compress = false
		doc.Encrypt("u", "o", AllowAll, AES256)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(50, 50, "IndirectCryptParmsOK")
		base := docBytes(t, doc)

		rBase, err := NewReaderPassword(base, "u")
		if err != nil {
			t.Fatal(err)
		}
		// Replace page 0's content stream with one using indirect /Filter and indirect /DecodeParms -> StdCF.
		u := Update(rBase)
		filterRef := Ref{Num: u.add(Name("Crypt"))}
		parmsRef := Ref{Num: u.add(Dict{"Name": Name("StdCF")})}
		stmRef := Ref{Num: u.add(&rawStream{
			dict: Dict{
				"Filter":      filterRef,
				"DecodeParms": parmsRef,
			},
			data: []byte("BT /F1 12 Tf 50 50 Td (IndirectStdCFDecrypted) Tj ET"),
		})}
		p0Num, _ := rBase.pageObjectNumber(0)
		pd := cloneDict(rBase.pages[0].dict)
		pd["Contents"] = stmRef
		u.set(p0Num, pd)

		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatalf("WriteTo: %v", err)
		}
		rOut, err := NewReaderPassword(out.Bytes(), "u")
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		txt, err := rOut.PageText(0)
		if err != nil || !strings.Contains(txt, "IndirectStdCFDecrypted") {
			t.Fatalf("PageText(0) = %q, err=%v", txt, err)
		}
	})
}

// Finding [117]: rebuildPageTree pins inherited /CropBox onto surviving pages.
func TestW2_2B_RebuildPageTreePreservesInheritedCropBox(t *testing.T) {
	pdf := buildClassicPDF(t, map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 /MediaBox [0 0 400 500] /CropBox [15 25 250 350] >>",
		3: "<< /Type /Page /Parent 2 0 R >>",
		4: "<< /Type /Page /Parent 2 0 R >>",
	}, nil, "/Root 1 0 R")

	r := NewReaderOrFail(t, pdf)
	u := Update(r)
	if err := u.SetPageOrder([]int{1, 0}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	rOut := NewReaderOrFail(t, out.Bytes())
	for i := 0; i < 2; i++ {
		cb, ok := rOut.Resolve(rOut.pages[i].dict["CropBox"]).(Array)
		if !ok || len(cb) != 4 {
			t.Fatalf("page %d CropBox lost after SetPageOrder: %#v", i, rOut.pages[i].dict["CropBox"])
		}
		want := [4]float64{15, 25, 250, 350}
		for j, w := range want {
			if f, ok := toFloat(rOut.Resolve(cb[j])); !ok || math.Abs(f-w) > 1e-6 {
				t.Errorf("page %d CropBox[%d] = %v, want %v", i, j, cb[j], w)
			}
		}
	}
}

// Findings [118, 193]: Rewrite with zeroRefGen must not resurrect stale wrong-generation Refs.
func TestW2_2B_RewriteZeroRefGenDoesNotResurrectStaleRefs(t *testing.T) {
	t.Run("StaleRefBecomesNullWhileLiveRefPreserved", func(t *testing.T) {
		pdf := buildClassicPDF(t, map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /Stale 5 0 R /Live 5 2 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
			5: "(SECRET_GEN2)",
		}, map[int]int{5: 2}, "/Root 1 0 R")

		r := NewReaderOrFail(t, pdf)
		if r.Resolve(r.Catalog()["Stale"]) != nil {
			t.Fatal("precondition: Stale 5 0 R should resolve to nil")
		}
		if s, ok := r.Resolve(r.Catalog()["Live"]).(String); !ok || string(s) != "SECRET_GEN2" {
			t.Fatalf("precondition: Live 5 2 R = %#v", r.Resolve(r.Catalog()["Live"]))
		}

		var out bytes.Buffer
		if _, err := Rewrite(r, &out); err != nil {
			t.Fatalf("Rewrite: %v", err)
		}
		rOut := NewReaderOrFail(t, out.Bytes())
		if got := rOut.Resolve(rOut.Catalog()["Stale"]); got != nil {
			t.Errorf("Rewrite resurrected stale ref /Stale to %#v, want nil", got)
		}
		if s, ok := rOut.Resolve(rOut.Catalog()["Live"]).(String); !ok || string(s) != "SECRET_GEN2" {
			t.Errorf("Rewrite lost live ref /Live: %#v", rOut.Resolve(rOut.Catalog()["Live"]))
		}
	})

	t.Run("OnlyStaleRefDropsTargetObjectCompletely", func(t *testing.T) {
		pdf := buildClassicPDF(t, map[int]string{
			1: "<< /Type /Catalog /Pages 2 0 R /Stale 5 0 R >>",
			2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
			5: "(SECRET_ONLY_STALE)",
		}, map[int]int{5: 2}, "/Root 1 0 R")

		r := NewReaderOrFail(t, pdf)
		var out bytes.Buffer
		if _, err := Rewrite(r, &out); err != nil {
			t.Fatalf("Rewrite: %v", err)
		}
		if bytes.Contains(out.Bytes(), []byte("SECRET_ONLY_STALE")) {
			t.Fatal("Rewrite copied unreachable wrong-generation object into output")
		}
		rOut := NewReaderOrFail(t, out.Bytes())
		if got := rOut.Resolve(rOut.Catalog()["Stale"]); got != nil {
			t.Errorf("/Stale resolved to %#v, want nil", got)
		}
	})
}

// Cross-slot hooks [126, 129, 133, 143, 146, 151, 172] in serialize.go and page.go.
func TestW2_2B_SerializeAndPageCrossSlotHooks(t *testing.T) {
	t.Run("Hook126_NamedDestsEncodingSortDedup", func(t *testing.T) {
		doc := New()
		p0 := doc.AddPage()
		p1 := doc.AddPage()
		doc.AddNamedDestination("Résumé", p0, 10)
		doc.AddNamedDestination("chapter-1", p0, 20)
		doc.AddNamedDestination("Äpfel", p1, 30)
		// Duplicate key should deduplicate (later registration wins).
		doc.AddNamedDestination("Résumé", p1, 40)
		p0.AddActionLink(10, 10, 50, 20, Action{Type: "GoTo", DestName: "Résumé"})

		r := NewReaderOrFail(t, docBytes(t, doc))
		namesDict := r.Resolve(r.Catalog()["Names"]).(Dict)
		destsNode := r.Resolve(namesDict["Dests"]).(Dict)
		arr := r.Resolve(destsNode["Names"]).(Array)
		if len(arr) != 6 {
			t.Fatalf("/Names /Dests len = %d, want 6 (3 deduplicated entries)", len(arr))
		}
		// Keys must be strictly sorted by encoded bytes (bytes.Compare).
		var prev []byte
		for i := 0; i < len(arr); i += 2 {
			k := []byte(r.Resolve(arr[i]).(String))
			if prev != nil && bytes.Compare(prev, k) >= 0 {
				t.Errorf("/Names /Dests keys not strictly sorted by bytes: %x >= %x", prev, k)
			}
			prev = k
		}
		// GoTo /D bytes must match /Names /Dests key bytes exactly!
		annots := r.Resolve(r.pages[0].dict["Annots"]).(Array)
		linkDict := r.Resolve(annots[0]).(Dict)
		actDict := r.Resolve(linkDict["A"]).(Dict)
		gotoKey := []byte(r.Resolve(actDict["D"]).(String))
		matched := false
		for i := 0; i < len(arr); i += 2 {
			if bytes.Equal([]byte(r.Resolve(arr[i]).(String)), gotoKey) {
				matched = true
			}
		}
		if !matched {
			t.Errorf("GoTo /D bytes %x did not match any key in /Names /Dests", gotoKey)
		}
		dests := r.NamedDestinations()
		if d, ok := dests["Résumé"]; !ok || d.Page != 1 {
			t.Errorf("NamedDestinations[\"Résumé\"] = %+v, ok=%v (want page 1)", d, ok)
		}
		if d, ok := dests["Äpfel"]; !ok || d.Page != 1 {
			t.Errorf("NamedDestinations[\"Äpfel\"] = %+v, ok=%v", d, ok)
		}
	})

	t.Run("Hook129_OutlineCountVisibleAndClosed", func(t *testing.T) {
		doc := New()
		p := doc.AddPage()
		// Tree:
		// A (open):
		//   B (closed): B1, B2
		//   C (open): C1
		// D (closed):
		//   E (open): E1
		//   F (closed): F1
		a := doc.AddOutline(nil, "A", p, 10)
		b := doc.AddOutline(a, "B", p, 20).SetClosed(true)
		doc.AddOutline(b, "B1", p, 25)
		doc.AddOutline(b, "B2", p, 30)
		c := doc.AddOutline(a, "C", p, 40)
		doc.AddOutline(c, "C1", p, 45)
		d := doc.AddOutline(nil, "D", p, 50).SetClosed(true)
		e := doc.AddOutline(d, "E", p, 55)
		doc.AddOutline(e, "E1", p, 60)
		f := doc.AddOutline(d, "F", p, 65).SetClosed(true)
		doc.AddOutline(f, "F1", p, 70)

		r := NewReaderOrFail(t, docBytes(t, doc))
		root := r.Resolve(r.Catalog()["Outlines"]).(Dict)
		// Visible at root: A, B, C, C1 (4) + D (1) = 5.
		if cnt, _ := toInt(root["Count"]); cnt != 5 {
			t.Errorf("Outlines root /Count = %d, want 5", cnt)
		}
		counts := map[string]int{}
		var collect func(v any)
		collect = func(v any) {
			for v != nil {
				it, ok := r.Resolve(v).(Dict)
				if !ok {
					break
				}
				title := decodeTextString(r.Resolve(it["Title"]).(String))
				if cVal, ok := toInt(it["Count"]); ok {
					counts[title] = cVal
				}
				if it["First"] != nil {
					collect(it["First"])
				}
				v = it["Next"]
			}
		}
		collect(root["First"])
		want := map[string]int{
			"A": 3,  // B + C + C1
			"B": -2, // closed; opening reveals B1, B2
			"C": 1,  // C1
			"D": -3, // closed; opening reveals E, E1, F (NOT F1 because F is closed!)
			"E": 1,  // E1
			"F": -1, // closed; opening reveals F1
		}
		for k, w := range want {
			if counts[k] != w {
				t.Errorf("outline %q /Count = %d, want %d", k, counts[k], w)
			}
		}
	})

	t.Run("Hook133_ViewportExactReals", func(t *testing.T) {
		doc := New()
		p := doc.AddPage()
		const factor = 0.000352777778
		p.AddViewport(Viewport{
			Name: "CAD Plan",
			Rect: [4]float64{10, 10, 200, 200},
			Measure: &MeasureDict{
				ScaleRatio: "1 pt = 0.000352777778 m",
				X:          []NumberFormat{{Unit: "m", ConversionFactor: factor}},
				Distance:   []NumberFormat{{Unit: "m", ConversionFactor: factor}},
			},
		})
		r := NewReaderOrFail(t, docBytes(t, doc))
		vps, err := r.PageViewports(0)
		if err != nil || len(vps) != 1 || vps[0].Measure == nil || len(vps[0].Measure.X) != 1 {
			t.Fatalf("PageViewports = %+v, err=%v", vps, err)
		}
		got := vps[0].Measure.X[0].ConversionFactor
		if math.Abs(got-factor) > 1e-12 {
			t.Errorf("Measure X ConversionFactor = %.15g, want %.15g", got, factor)
		}
	})

	t.Run("Hook143_Clamp01AndFlNaNGuard", func(t *testing.T) {
		if got := clamp01(math.NaN()); got != 0 || math.IsNaN(got) {
			t.Errorf("clamp01(NaN) = %v, want 0", got)
		}
		if got := clamp01(math.Inf(-1)); got != 0 {
			t.Errorf("clamp01(-Inf) = %v, want 0", got)
		}
		if got := clamp01(math.Inf(1)); got != 1 {
			t.Errorf("clamp01(+Inf) = %v, want 1", got)
		}
		if got := fl(math.NaN()); got != "0" {
			t.Errorf("fl(NaN) = %q, want 0", got)
		}
		if got := fl(math.Inf(1)); got != "0" {
			t.Errorf("fl(+Inf) = %q, want 0", got)
		}
	})

	t.Run("Hook146_PendingAnnotAPResourcesAttached", func(t *testing.T) {
		src := New()
		src.SetPageSize(PageSize{W: 200, H: 150})
		sp := src.AddPage()
		sp.SetFont(Helvetica, 12)
		sp.Text(10, 20, "Source")
		rSrc := NewReaderOrFail(t, docBytes(t, src))

		doc := New()
		spot := doc.DefineSpotColor("RegSpot", [4]float64{0, 1, 0, 0})
		ep, err := doc.EditPage(rSrc, 0)
		if err != nil {
			t.Fatal(err)
		}
		ep.AddPrinterMark(10, 10, 80, 30, PrinterMarkOptions{
			MarkName: "ColorBar",
			Draw: func(sub *Page) {
				sub.SetFont(Helvetica, 10)
				sub.SetAlpha(0.9, 0.9)
				sub.SetFillSpot(spot, 1.0)
				sub.Text(2, 15, "MARK")
			},
		})
		rOut := NewReaderOrFail(t, docBytes(t, doc))
		annots := rOut.resolve(rOut.pages[0].dict["Annots"]).(Array)
		ad := rOut.resolve(annots[len(annots)-1]).(Dict)
		ap := rOut.resolve(ad["AP"]).(Dict)
		apStm := rOut.resolve(ap["N"]).(*rawStream)
		apRes, ok := rOut.resolve(apStm.dict["Resources"]).(Dict)
		if !ok {
			t.Fatalf("PrinterMark appearance stream missing /Resources: %#v", apStm.dict)
		}
		for _, cat := range []Name{"Font", "ExtGState", "ColorSpace"} {
			if _, has := apRes[cat]; !has {
				t.Errorf("PrinterMark /Resources missing /%s: %#v", cat, apRes)
			}
		}
	})

	t.Run("Hook151_SeparationInfoColorSpaceArray", func(t *testing.T) {
		doc := New()
		p := doc.AddPage()
		p.SetSeparationInfo(SeparationInfo{
			Pages:          []int{0},
			DeviceColorant: "Cyan",
			ColorSpace:     "DeviceCMYK",
		})
		r := NewReaderOrFail(t, docBytes(t, doc))
		siDict, ok := r.Resolve(r.pages[0].dict["SeparationInfo"]).(Dict)
		if !ok {
			t.Fatal("missing /SeparationInfo")
		}
		csArr, ok := r.Resolve(siDict["ColorSpace"]).(Array)
		if !ok || len(csArr) != 4 {
			t.Fatalf("/SeparationInfo /ColorSpace = %#v, want 4-element /Separation Array", siDict["ColorSpace"])
		}
		if csArr[0] != Name("Separation") || csArr[1] != Name("Cyan") || csArr[2] != Name("DeviceCMYK") {
			t.Errorf("unexpected /Separation array prefix: %#v", csArr[:3])
		}
		fnDict, ok := r.Resolve(csArr[3]).(Dict)
		if !ok {
			t.Fatalf("missing tint transform dict: %#v", csArr[3])
		}
		if ft, _ := toInt(fnDict["FunctionType"]); ft != 2 {
			t.Errorf("tint transform FunctionType = %d, want 2", ft)
		}
		checkWithQPDF(t, docBytes(t, doc), "")
	})

	t.Run("Hook172_CatalogAssociatedFilesInNamesEmbeddedFiles", func(t *testing.T) {
		doc := New()
		doc.SetPDF20()
		doc.AddPage()
		if err := doc.Attach("z_notes.txt", []byte("notes")); err != nil {
			t.Fatal(err)
		}
		doc.AttachAssociated("a_data.csv", []byte("x,y\n1,2\n"), "text/csv", AFData, "Dataset")

		r := NewReaderOrFail(t, docBytes(t, doc))
		// Verify /Catalog /AF[0] and /Names /EmbeddedFiles["a_data.csv"] share the EXACT same indirect Filespec ref!
		afArr := r.Resolve(r.Catalog()["AF"]).(Array)
		afRef, ok := afArr[0].(Ref)
		if !ok {
			t.Fatalf("catalog /AF[0] is not an indirect Ref: %#v", afArr[0])
		}
		namesDict := r.Resolve(r.Catalog()["Names"]).(Dict)
		efNode := r.Resolve(namesDict["EmbeddedFiles"]).(Dict)
		efArr := r.Resolve(efNode["Names"]).(Array)
		if len(efArr) != 4 {
			t.Fatalf("/Names /EmbeddedFiles len = %d, want 4", len(efArr))
		}
		if k0 := decodeTextString(r.Resolve(efArr[0]).(String)); k0 != "a_data.csv" {
			t.Errorf("first EmbeddedFiles key = %q, want a_data.csv (sorted)", k0)
		}
		if efRef, ok := efArr[1].(Ref); !ok || efRef.Num != afRef.Num {
			t.Errorf("EmbeddedFiles ref = %#v, want same indirect Filespec ref %#v as /Catalog /AF", efArr[1], afRef)
		}
		atts := r.Attachments()
		if len(atts) != 2 || atts[0].Name != "a_data.csv" || atts[1].Name != "z_notes.txt" {
			t.Errorf("Reader.Attachments() = %+v, want [a_data.csv, z_notes.txt]", atts)
		}
		checkWithQPDF(t, docBytes(t, doc), "")
	})
}

// Finding [162]: Page.SetHalftone on UpdatablePage writes valid /HT ref and halftone objects.
func TestW2_2B_SetHalftoneOnUpdatablePage(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		name := "Plain"
		if encrypted {
			name = "AES256"
		}
		t.Run(name, func(t *testing.T) {
			doc := New()
			if encrypted {
				doc.Encrypt("u", "o", AllowAll, AES256)
			}
			p := doc.AddPage()
			p.SetFont(Helvetica, 12)
			p.Text(50, 50, "Base")
			base := docBytes(t, doc)

			var rBase *Reader
			var err error
			if encrypted {
				rBase, err = NewReaderPassword(base, "u")
			} else {
				rBase, err = NewReader(base)
			}
			if err != nil {
				t.Fatal(err)
			}

			u := Update(rBase)
			up, err := u.Page(0)
			if err != nil {
				t.Fatal(err)
			}
			if err := up.SetHalftone(Halftone{
				Type:         1,
				Name:         "MainDot",
				Frequency:    60,
				Angle:        45,
				SpotFunction: "Round",
			}); err != nil {
				t.Fatal(err)
			}
			if err := up.SetHalftone(Halftone{
				Type: 5,
				Name: "Composite",
				Colorants: map[string]*Halftone{
					"Default": {Type: 1, Frequency: 75, Angle: 15, SpotFunction: "SimpleDot"},
					"Cyan":    {Type: 6, Width: 2, Height: 2, Thresholds: []byte{10, 120, 200, 250}},
				},
			}); err != nil {
				t.Fatal(err)
			}
			up.SetFillColor(Gray(128))
			up.Rect(50, 100, 40, 40, Fill)

			var out bytes.Buffer
			if _, err := u.WriteTo(&out); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			if bytes.Contains(out.Bytes(), []byte("/HT 0 0 R")) {
				t.Fatal("dangling /HT 0 0 R written on UpdatablePage")
			}
			var rOut *Reader
			if encrypted {
				rOut, err = NewReaderPassword(out.Bytes(), "u")
			} else {
				rOut, err = NewReader(out.Bytes())
			}
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			hts, err := rOut.PageHalftones(0)
			if err != nil {
				t.Fatalf("PageHalftones: %v", err)
			}
			if len(hts) < 2 {
				t.Fatalf("PageHalftones len = %d, want >= 2: %+v", len(hts), hts)
			}
			foundT1, foundT5 := false, false
			for _, ht := range hts {
				if ht.Type == 1 && ht.Frequency == 60 {
					foundT1 = true
				}
				if ht.Type == 5 && ht.Colorants["Cyan"] != nil && ht.Colorants["Cyan"].Type == 6 {
					foundT5 = true
				}
			}
			if !foundT1 || !foundT5 {
				t.Errorf("missing expected halftones on UpdatablePage: T1=%v T5=%v (%+v)", foundT1, foundT5, hts)
			}
		})
	}
}

// Findings [164, 198]: Page.SetBlendMode(BlendNormal) emits /BM /Normal and resets prior blend mode.
func TestW2_2B_SetBlendModeNormalReset(t *testing.T) {
	doc := New()
	doc.Compress = false
	doc.SetPageSize(PageSize{W: 120, H: 120})
	p := doc.AddPage()
	// Draw a dark blue backdrop across the page.
	p.SetFillColor(RGB(0, 0, 180))
	p.Rect(0, 0, 120, 120, Fill)
	// Switch to Multiply and paint pure red on the left -> Multiply(red, blue) = black!
	p.SetBlendMode(BlendMultiply)
	p.SetFillColor(RGB(255, 0, 0))
	p.Rect(10, 10, 40, 100, Fill)
	// Reset to Normal and paint pure red on the right -> Normal(red, blue) = red!
	p.SetBlendMode(BlendNormal)
	p.Rect(70, 10, 40, 100, Fill)

	raw := docBytes(t, doc)
	if !bytes.Contains(raw, []byte("/BM /Multiply")) {
		t.Error("missing /BM /Multiply")
	}
	if !bytes.Contains(raw, []byte("/BM /Normal")) {
		t.Error("SetBlendMode(BlendNormal) failed to emit /BM /Normal")
	}

	r := NewReaderOrFail(t, raw)
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	// Left pixel (30,60): Multiply(255,0,0 ; 0,0,180) = near black.
	lr, lg, lb, _ := img.At(30, 60).RGBA()
	if lr>>8 > 30 || lg>>8 > 30 || lb>>8 > 30 {
		t.Errorf("Multiply region (30,60) = rgb(%d,%d,%d), want near black", lr>>8, lg>>8, lb>>8)
	}
	// Right pixel (90,60): reset to Normal -> pure red!
	rr, rg, rb, _ := img.At(90, 60).RGBA()
	if rr>>8 < 220 || rg>>8 > 30 || rb>>8 > 30 {
		t.Errorf("Normal-reset region (90,60) = rgb(%d,%d,%d), want red (blend mode stayed stuck!)", rr>>8, rg>>8, rb>>8)
	}
}

// Finding [166]: NewLinearShadingPattern / NewRadialShadingPattern BBox on non-zero MediaBox + name escaping.
func TestW2_2B_ShadingPatternNonZeroMediaBoxAndNameEscaping(t *testing.T) {
	// Source PDF with MediaBox [100 200 300 400] (w=200, h=200, non-zero origin).
	srcPDF := buildClassicPDF(t, map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [100 200 300 400] >>",
	}, nil, "/Root 1 0 R")
	rSrc := NewReaderOrFail(t, srcPDF)

	doc := New()
	doc.Compress = false
	ep, err := doc.EditPage(rSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	bbox := [4]float64{10, 20, 100, 80} // top-left -> PDF [10, 100, 110, 180] in (0..200, 0..200)
	linSP, err := ep.NewLinearShadingPattern(10, 20, 110, 100, ShadingPatternOptions{BBox: &bbox},
		GradientStop{Offset: 0, Color: RGB(255, 0, 0)},
		GradientStop{Offset: 1, Color: RGB(0, 0, 255)},
	)
	if err != nil {
		t.Fatal(err)
	}
	radSP, err := ep.NewRadialShadingPattern(60, 60, 0, 40, ShadingPatternOptions{BBox: &bbox},
		GradientStop{Offset: 0, Color: White},
		GradientStop{Offset: 1, Color: Black},
	)
	if err != nil {
		t.Fatal(err)
	}
	ep.SetFillShadingPattern(linSP)
	ep.Rect(10, 20, 100, 80, Fill)
	ep.SetFillShadingPattern(radSP)
	ep.Rect(10, 20, 100, 80, Fill)

	// Also verify name escaping for SetRenderingIntent and DefineICCColorSpace /Alternate.
	ep.SetRenderingIntent(RenderingIntent("My Intent"))
	iccCS, err := doc.DefineICCColorSpace([]byte("dummy-icc-profile"), 3, "Device RGB")
	if err != nil {
		t.Fatal(err)
	}
	ep.SetFillICC(iccCS, 0.5, 0.5, 0.5)

	raw := docBytes(t, doc)
	if !bytes.Contains(raw, []byte("/My#20Intent ri")) {
		t.Error("SetRenderingIntent did not escape PDF name")
	}
	if !bytes.Contains(raw, []byte("/Alternate /Device#20RGB ")) {
		t.Error("DefineICCColorSpace /Alternate did not escape PDF name")
	}

	rOut := NewReaderOrFail(t, raw)
	res := rOut.Resolve(rOut.pages[0].resources).(Dict)
	pats := rOut.Resolve(res["Pattern"]).(Dict)
	for _, key := range []Name{"GpSP1", "GpSP2"} {
		pd := rOut.Resolve(pats[key]).(Dict)
		sh := rOut.Resolve(pd["Shading"]).(Dict)
		bb := rOut.Resolve(sh["BBox"]).(Array)
		want := [4]float64{10, 100, 110, 180}
		for i, w := range want {
			if f, ok := toFloat(rOut.Resolve(bb[i])); !ok || math.Abs(f-w) > 1e-3 {
				t.Errorf("%s /BBox[%d] = %v, want %v (must match Coords space, not shifted by MediaBox)", key, i, bb[i], w)
			}
		}
	}
}

// Finding [197]: RequirementHandler writes/reads ISO 32000 required key /S and decodes stream /Script.
func TestW2_2B_RequirementsKeySAndStreamScript(t *testing.T) {
	doc := New()
	doc.Compress = false
	doc.AddPage()
	if err := doc.AddRequirement(Requirement{
		Type:    "EnableJavaScripts",
		Version: "1.7",
		Handlers: []RequirementHandler{
			{Type: "JS", DisplayName: "JS Check", Script: "app.alert('hi');"},
			{Type: "NoOp", DisplayName: "Fallback"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	raw := docBytes(t, doc)
	if !bytes.Contains(raw, []byte("/Type /ReqHandler")) {
		t.Fatal("missing /ReqHandler")
	}
	if !bytes.Contains(raw, []byte("/S /JS")) || !bytes.Contains(raw, []byte("/S /NoOp")) {
		t.Errorf("RequirementHandler did not write /S key: %s", raw)
	}
	if bytes.Contains(raw, []byte("/T /JS")) {
		t.Error("RequirementHandler erroneously wrote /T instead of /S")
	}

	r := NewReaderOrFail(t, raw)
	reqs := r.Requirements()
	if len(reqs) != 1 || len(reqs[0].Handlers) != 2 {
		t.Fatalf("Requirements = %+v", reqs)
	}
	if reqs[0].Handlers[0].Type != "JS" || reqs[0].Handlers[0].Script != "app.alert('hi');" {
		t.Errorf("Handler[0] = %+v", reqs[0].Handlers[0])
	}
	if reqs[0].Handlers[1].Type != "NoOp" {
		t.Errorf("Handler[1] = %+v", reqs[0].Handlers[1])
	}

	// Verify spec-compliant PDF with stream-valued /Script and legacy /T fallback.
	scriptBody := "console.println('from-stream');"
	pdf := buildClassicPDF(t, map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R /Requirements [<< /Type /Requirement /S /EnableJavaScripts /RH [<< /Type /ReqHandler /S /JS /DisplayName (StreamJS) /Script 4 0 R >> << /Type /ReqHandler /T /NoOp /DisplayName (Legacy) >>] >>] >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(scriptBody), scriptBody),
	}, nil, "/Root 1 0 R")
	rSpec := NewReaderOrFail(t, pdf)
	sReqs := rSpec.Requirements()
	if len(sReqs) != 1 || len(sReqs[0].Handlers) != 2 {
		t.Fatalf("spec Requirements = %+v", sReqs)
	}
	if sReqs[0].Handlers[0].Type != "JS" || sReqs[0].Handlers[0].Script != scriptBody {
		t.Errorf("stream-script handler = %+v", sReqs[0].Handlers[0])
	}
	if sReqs[0].Handlers[1].Type != "NoOp" {
		t.Errorf("legacy /T fallback handler = %+v", sReqs[0].Handlers[1])
	}
}

// Finding [202]: Updater.AddExtension & Document.AddExtension preserve PDF 2.0 Array entries in /Extensions.
func TestW2_2B_ExtensionsPreservePDF20Arrays(t *testing.T) {
	// 1. Document with AES256GCM + MAC produces /ISO_ [ {32003} {32004} ].
	doc := New()
	doc.Encrypt("", "owner", AllowAll, AES256GCM)
	doc.EnableEncryptionMAC(MACSHA256)
	doc.AddPage()
	rBase, err := NewReaderPassword(docBytes(t, doc), "")
	if err != nil {
		t.Fatal(err)
	}
	if exts := rBase.Extensions(); len(exts) != 2 {
		t.Fatalf("base ISO_ extensions = %+v, want 32003 & 32004", exts)
	}

	// Adding ISO_ 32001 via Updater must append rather than clobber 32003 & 32004.
	u := Update(rBase)
	if err := u.AddExtension(DeveloperExtension{Prefix: "ISO_", BaseVersion: "2.0", ExtensionLevel: 32001}); err != nil {
		t.Fatal(err)
	}
	// Updating an existing level (32004) in place must not create duplicates.
	if err := u.AddExtension(DeveloperExtension{Prefix: "ISO_", BaseVersion: "2.0", ExtensionLevel: 32004}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	rOut, err := NewReaderPassword(out.Bytes(), "")
	if err != nil {
		t.Fatal(err)
	}
	exts := rOut.Extensions()
	if len(exts) != 3 || exts[0].ExtensionLevel != 32001 || exts[1].ExtensionLevel != 32003 || exts[2].ExtensionLevel != 32004 {
		t.Fatalf("after Updater.AddExtension: %+v, want [32001, 32003, 32004]", exts)
	}
	if err := rOut.VerifyMAC(); err != nil {
		t.Errorf("VerifyMAC after Updater.AddExtension: %v", err)
	}

	// 2. Document.AddExtension supports multiple ISO_ levels while still replacing single-level ADBE.
	doc2 := New()
	doc2.AddPage()
	_ = doc2.AddExtension(DeveloperExtension{Prefix: "ISO_", BaseVersion: "2.0", ExtensionLevel: 32001})
	_ = doc2.AddExtension(DeveloperExtension{Prefix: "ISO_", BaseVersion: "2.0", ExtensionLevel: 32002})
	_ = doc2.AddExtension(DeveloperExtension{Prefix: "ADBE", BaseVersion: "1.7", ExtensionLevel: 3})
	_ = doc2.AddExtension(DeveloperExtension{Prefix: "ADBE", BaseVersion: "1.7", ExtensionLevel: 8})
	r2 := NewReaderOrFail(t, docBytes(t, doc2))
	e2 := r2.Extensions()
	if len(e2) != 3 || e2[0].Prefix != "ADBE" || e2[0].ExtensionLevel != 8 ||
		e2[1].Prefix != "ISO_" || e2[1].ExtensionLevel != 32001 ||
		e2[2].Prefix != "ISO_" || e2[2].ExtensionLevel != 32002 {
		t.Fatalf("Document multi-level ISO_ extensions = %+v", e2)
	}

	// 3. Promoting a single ISO_ Dict entry to an Array via Updater.AddExtension.
	doc3 := New()
	doc3.AddPage()
	_ = doc3.AddExtension(DeveloperExtension{Prefix: "ISO_", BaseVersion: "2.0", ExtensionLevel: 32003})
	r3 := NewReaderOrFail(t, docBytes(t, doc3))
	u3 := Update(r3)
	if err := u3.AddExtension(DeveloperExtension{Prefix: "ISO_", BaseVersion: "2.0", ExtensionLevel: 32001}); err != nil {
		t.Fatal(err)
	}
	var out3 bytes.Buffer
	if _, err := u3.WriteTo(&out3); err != nil {
		t.Fatal(err)
	}
	e3 := NewReaderOrFail(t, out3.Bytes()).Extensions()
	if len(e3) != 2 || e3[0].ExtensionLevel != 32001 || e3[1].ExtensionLevel != 32003 {
		t.Fatalf("promoted ISO_ Dict->Array extensions = %+v", e3)
	}
}

// Sanity test to ensure BeginGroup with image on EditPage resolves image XObject cleanly.
func TestW2_2B_BeginGroupWithImageOnEditPage(t *testing.T) {
	src := New()
	src.SetPageSize(PageSize{W: 100, H: 100})
	sp := src.AddPage()
	sp.SetFont(Helvetica, 10)
	sp.Text(5, 10, "BG")
	rSrc := NewReaderOrFail(t, docBytes(t, src))

	doc := New()
	ep, err := doc.EditPage(rSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	im := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			im.SetNRGBA(x, y, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
		}
	}
	pdfImg, err := doc.AddImage(im)
	if err != nil {
		t.Fatal(err)
	}
	ep.BeginGroup(true, false)
	ep.DrawImage(pdfImg, 20, 20, 40, 40)
	ep.EndGroup()

	rOut := NewReaderOrFail(t, docBytes(t, doc))
	rendered, err := rOut.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true})
	if err != nil {
		t.Fatal(err)
	}
	rr, gg, bb, _ := rendered.At(40, 40).RGBA()
	if rr>>8 < 200 || gg>>8 > 40 || bb>>8 > 40 {
		t.Errorf("image inside BeginGroup on EditPage rendered rgb(%d,%d,%d), want red", rr>>8, gg>>8, bb>>8)
	}
}
