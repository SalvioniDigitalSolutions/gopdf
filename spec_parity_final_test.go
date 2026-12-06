package gopdf

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCryptFilterEFFAndTIFFPredictors(t *testing.T) {
	// 1. Embedded-files-only encryption (/EFF /StdCF, /StmF /Identity, /StrF /Identity).
	for _, method := range []EncryptionMethod{AES128, AES256} {
		doc := New()
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(50, 50, "Public Cover Page")
		doc.SetXMP(true)
		if err := doc.Attach("secret.txt", []byte("Confidential Attachment Payload")); err != nil {
			t.Fatal(err)
		}
		doc.EncryptEmbeddedFilesOnly("ef-pass", "owner-pass", AllowPrint, method)
		raw := docBytes(t, doc)
		if !bytes.Contains(raw, []byte("/EFF /StdCF")) || !bytes.Contains(raw, []byte("/StmF /Identity")) {
			t.Fatalf("missing /EFF /StdCF or /StmF /Identity in encrypted PDF")
		}
		// Must require password to open because user password is set.
		if _, err := NewReader(raw); err == nil {
			t.Error("expected password error with empty password")
		}
		r, err := NewReaderPassword(raw, "ef-pass")
		if err != nil {
			t.Fatalf("NewReaderPassword (method=%v): %v", method, err)
		}
		txt, err := r.PageText(0)
		if err != nil || !strings.Contains(txt, "Public Cover Page") {
			t.Errorf("PageText = %q, err=%v", txt, err)
		}
		atts := r.Attachments()
		if len(atts) != 1 {
			t.Fatalf("Attachments len = %d, want 1", len(atts))
		}
		attData, err := atts[0].Data()
		if err != nil || string(attData) != "Confidential Attachment Payload" {
			t.Errorf("decrypted EFF attachment = %q, err=%v", attData, err)
		}
	}

	// 2. Per-stream /Filter /Crypt with /Name /Identity (unencrypted stream inside encrypted PDF)
	// and /Filter [/Crypt /FlateDecode] with /Name /StdCF.
	rPlain := onePageReader(t)
	flated, err := EncodeFlate([]byte("Identity stream data"))
	if err != nil {
		t.Fatal(err)
	}
	gotID, err := rPlain.decodeStream(Dict{
		"Filter":      Array{Name("Crypt"), Name("FlateDecode")},
		"DecodeParms": Array{Dict{"Name": Name("Identity")}, Dict{}},
	}, flated)
	if err != nil || string(gotID) != "Identity stream data" {
		t.Errorf("/Crypt Identity decodeStream = %q, err=%v", gotID, err)
	}
	if _, err := rPlain.decodeStream(Dict{
		"Filter":      Name("Crypt"),
		"DecodeParms": Dict{"Name": Name("StdCF")},
	}, []byte("abc")); err == nil {
		t.Error("expected error for non-Identity /Crypt on unencrypted reader")
	}

	// Build an encrypted doc and add an unencrypted /Filter /Crypt /Name /Identity stream via Updater.
	encDoc := New()
	encDoc.AddPage()
	encDoc.Encrypt("pw", "ow", AllowAll, AES256)
	encBytes := docBytes(t, encDoc)
	rEnc, err := NewReaderPassword(encBytes, "pw")
	if err != nil {
		t.Fatal(err)
	}
	mID, err := rEnc.streamCryptMethod(Dict{"Filter": Name("Crypt"), "DecodeParms": Dict{"Name": Name("Identity")}})
	if err != nil || mID != cryptNone {
		t.Errorf("streamCryptMethod(/Identity) = (%v, %v), want cryptNone", mID, err)
	}
	mStd, err := rEnc.streamCryptMethod(Dict{"Filter": Array{Name("Crypt"), Name("FlateDecode")}, "DecodeParms": Array{Dict{"Name": Name("StdCF")}, Dict{}}})
	if err != nil || mStd != cryptAESV3 {
		t.Errorf("streamCryptMethod(/StdCF) = (%v, %v), want cryptAESV3", mStd, err)
	}
	if _, err := rEnc.streamCryptMethod(Dict{"Filter": Name("Crypt"), "DecodeParms": Dict{"Name": Name("NoSuchFilter")}}); err == nil {
		t.Error("expected error for unknown crypt filter name")
	}

	// 3. TIFF Predictor 2 for 1-bpc, 2-bpc, 4-bpc, 8-bpc, and 16-bpc.
	// 16-bpc, 1 color, 3 columns: original samples [0x0100, 0x0250, 0x0240]
	// horizontal diffs: [0x0100, 0x0150, 0xFFF0 (mod 65536)]
	tiff16In := []byte{0x01, 0x00, 0x01, 0x50, 0xFF, 0xF0}
	tiff16Got, err := applyPredictor(tiff16In, Dict{"Predictor": int64(2), "Colors": int64(1), "BitsPerComponent": int64(16), "Columns": int64(3)}, rPlain)
	if err != nil || !bytes.Equal(tiff16Got, []byte{0x01, 0x00, 0x02, 0x50, 0x02, 0x40}) {
		t.Errorf("TIFF 16-bpc = %x, err=%v", tiff16Got, err)
	}
	// 4-bpc, 1 color, 4 columns: original nibbles [3, 7, 2, 10] -> diffs [3, 4, 11 (mod 16), 8]
	// packed: (3<<4)|4 = 0x34, (11<<4)|8 = 0xB8 -> decoded: 0x37, 0x2A
	tiff4Got, err := applyPredictor([]byte{0x34, 0xB8}, Dict{"Predictor": int64(2), "Colors": int64(1), "BitsPerComponent": int64(4), "Columns": int64(4)}, rPlain)
	if err != nil || !bytes.Equal(tiff4Got, []byte{0x37, 0x2A}) {
		t.Errorf("TIFF 4-bpc = %x, err=%v", tiff4Got, err)
	}
	// 2-bpc, 1 color, 4 columns: original [1, 2, 0, 3] -> diffs [1, 1, 2, 3] = 0b01_01_10_11 = 0x5B -> decoded 0b01_10_00_11 = 0x63
	tiff2Got, err := applyPredictor([]byte{0x5B}, Dict{"Predictor": int64(2), "Colors": int64(1), "BitsPerComponent": int64(2), "Columns": int64(4)}, rPlain)
	if err != nil || !bytes.Equal(tiff2Got, []byte{0x63}) {
		t.Errorf("TIFF 2-bpc = %x, err=%v", tiff2Got, err)
	}
	// 1-bpc, 1 color, 8 columns: original [1,1,0,0,1,0,1,1] -> diffs XOR [1,0,1,0,1,1,1,0] = 0xAE -> decoded 0xCB
	tiff1Got, err := applyPredictor([]byte{0xAE}, Dict{"Predictor": int64(2), "Colors": int64(1), "BitsPerComponent": int64(1), "Columns": int64(8)}, rPlain)
	if err != nil || !bytes.Equal(tiff1Got, []byte{0xCB}) {
		t.Errorf("TIFF 1-bpc = %x, err=%v", tiff1Got, err)
	}
	// Unsupported bpc (e.g. 12) returns error.
	if _, err := applyPredictor([]byte{0, 0}, Dict{"Predictor": int64(2), "BitsPerComponent": int64(12), "Columns": int64(1)}, rPlain); err == nil {
		t.Error("expected error for TIFF predictor 12-bpc")
	}
}

func TestCCITTGroup3TwoDimensional(t *testing.T) {
	// Encode an 8x4 mixed 1D/2D Group 3 (K=4) image with EOL+tag bits and RTC:
	//   Row 0 (1D, tag=1): 2W (0111) + 4B (011) + 2W (0111) -> [W W B B B B W W]
	//   Row 1 (2D, tag=0): VL(1) (010) + VR(1) (011) + V(0) (1) -> [W B B B B B B W]
	//   Row 2 (2D, tag=0): V(0) (1) + V(0) (1) + V(0) (1) -> [W B B B B B B W]
	//   Row 3 (1D, tag=1): 8W (10011) -> [W W W W W W W W]
	var bits []byte
	putBits := func(s string) {
		for _, ch := range s {
			if ch == '0' {
				bits = append(bits, 0)
			} else if ch == '1' {
				bits = append(bits, 1)
			}
		}
	}
	const eol = "000000000001"
	putBits(eol + "1" + "0111" + "011" + "0111") // Row 0 (1D)
	putBits(eol + "0" + "010" + "011" + "1")     // Row 1 (2D)
	putBits(eol + "0" + "1" + "1" + "1")         // Row 2 (2D)
	putBits(eol + "1" + "10011")                 // Row 3 (1D)
	for i := 0; i < 6; i++ {
		putBits(eol + "1") // RTC
	}
	faxBytes := make([]byte, (len(bits)+7)/8)
	for i, b := range bits {
		if b != 0 {
			faxBytes[i/8] |= 1 << uint(7-(i%8))
		}
	}

	// Build a real PDF containing this K=4 CCITTFaxDecode Image XObject via Updater.
	base := New()
	base.SetPageSize(PageSize{W: 80, H: 40})
	base.AddPage()
	r0 := NewReaderOrFail(t, docBytes(t, base))
	u := Update(r0)
	imgRef := u.AddObject(NewStream(Dict{
		"Type":             Name("XObject"),
		"Subtype":          Name("Image"),
		"Width":            int64(8),
		"Height":           int64(4),
		"ColorSpace":       Name("DeviceGray"),
		"BitsPerComponent": int64(1),
		"Filter":           Name("CCITTFaxDecode"),
		"DecodeParms": Dict{
			"K":          int64(4),
			"Columns":    int64(8),
			"Rows":       int64(4),
			"EndOfLine":  true,
			"EndOfBlock": true,
		},
	}, faxBytes))
	contentRef := u.AddObject(NewStream(Dict{}, []byte("q 80 0 0 40 0 0 cm /Im1 Do Q\n")))
	pNum, _ := r0.pageObjectNumber(0)
	pDict := r0.pages[0].dict.Clone()
	pDict["Resources"] = Dict{"XObject": Dict{"Im1": imgRef}}
	pDict["Contents"] = contentRef
	u.SetObject(Ref{Num: pNum}, pDict)
	var pdfBuf bytes.Buffer
	if _, err := u.WriteTo(&pdfBuf); err != nil {
		t.Fatal(err)
	}

	r := NewReaderOrFail(t, pdfBuf.Bytes())
	ims, err := r.PageImages(0)
	if err != nil || len(ims) != 1 {
		t.Fatalf("PageImages = %d, err=%v", len(ims), err)
	}
	img, err := ims[0].Decode()
	if err != nil {
		t.Fatalf("Group 3 2D Decode: %v", err)
	}
	wantRows := []string{
		"..####..",
		".######.",
		".######.",
		"........",
	}
	for y := 0; y < 4; y++ {
		for x := 0; x < 8; x++ {
			rr, _, _, _ := img.At(x, y).RGBA()
			isBlack := rr>>8 < 128
			wantBlack := wantRows[y][x] == '#'
			if isBlack != wantBlack {
				t.Errorf("pixel (%d,%d): black=%v, want %v", x, y, isBlack, wantBlack)
			}
		}
	}

	// Cross-check with Poppler pdftoppm!
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		inPath := filepath.Join(dir, "g32d.pdf")
		outPrefix := filepath.Join(dir, "page")
		if err := os.WriteFile(inPath, pdfBuf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(pdftoppm, "-png", "-r", "72", inPath, outPrefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm G3 2D failed: %v\n%s", err, out)
		}
		f, err := os.Open(outPrefix + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		popImg, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		for y := 0; y < 4; y++ {
			for x := 0; x < 8; x++ {
				pr, _, _, _ := popImg.At(x*10+5, y*10+5).RGBA()
				popBlack := pr>>8 < 128
				wantBlack := wantRows[y][x] == '#'
				if popBlack != wantBlack {
					t.Errorf("Poppler G3 2D cell (%d,%d): black=%v, want %v", x, y, popBlack, wantBlack)
				}
			}
		}
	}
}

func TestICCRenderingIntentsAndPatternStrokes(t *testing.T) {
	// 1. Build an ICC profile carrying distinct A2B0 (Perceptual -> red),
	// A2B1 (Colorimetric -> green), A2B2 (Saturation -> blue), and a warm wtpt
	// to test rendering intent LUT selection and AbsoluteColorimetric scaling.
	makeConstMFT1 := func(x, y, z float64) []byte {
		// mft1: 3-in, 3-out, grid=2 (8 entries x 3 bytes), 256-entry identity tables.
		var buf bytes.Buffer
		buf.WriteString("mft1")
		buf.Write([]byte{0, 0, 0, 0})
		buf.Write([]byte{3, 3, 2, 0})
		// Identity 3x3 matrix (9 s15Fixed16 values).
		for r := 0; r < 3; r++ {
			for c := 0; c < 3; c++ {
				var tmp [4]byte
				if r == c {
					putS15Fixed16(tmp[:], 1.0)
				}
				buf.Write(tmp[:])
			}
		}
		// 3 x 256 input tables (identity).
		for ch := 0; ch < 3; ch++ {
			for i := 0; i < 256; i++ {
				buf.WriteByte(byte(i))
			}
		}
		// 2^3 = 8 CLUT entries mapped to constant PCS XYZ (encoded as v / (65535/32768) * 255).
		encXYZ := func(v float64) byte {
			f := v / (65535.0 / 32768.0) * 255.0
			if f < 0 {
				return 0
			}
			if f > 255 {
				return 255
			}
			return byte(f + 0.5)
		}
		for i := 0; i < 8; i++ {
			buf.Write([]byte{encXYZ(x), encXYZ(y), encXYZ(z)})
		}
		// 3 x 256 output tables (identity).
		for ch := 0; ch < 3; ch++ {
			for i := 0; i < 256; i++ {
				buf.WriteByte(byte(i))
			}
		}
		return buf.Bytes()
	}
	// D50 PCS XYZ for red, green, blue primaries:
	iccMultiIntent := makeICCProfile(2, "RGB ", "XYZ ", map[string][]byte{
		"wtpt": makeICCXYZTag(0.85, 0.85, 0.50),    // visibly warmer media white
		"A2B0": makeConstMFT1(0.436, 0.222, 0.014), // Perceptual -> red
		"A2B1": makeConstMFT1(0.385, 0.717, 0.097), // Colorimetric -> green
		"A2B2": makeConstMFT1(0.143, 0.061, 0.714), // Saturation -> blue
	})

	doc := New()
	doc.SetPageSize(PageSize{W: 200, H: 100})
	iccCS, err := doc.DefineICCColorSpace(iccMultiIntent, 3, "DeviceRGB")
	if err != nil {
		t.Fatalf("DefineICCColorSpace multi-intent: %v", err)
	}
	p := doc.AddPage()
	p.SetRenderingIntent(IntentPerceptual)
	p.SetFillICC(iccCS, 0.5, 0.5, 0.5)
	p.Rect(0, 0, 50, 100, Fill)

	p.SetRenderingIntent(IntentRelativeColorimetric)
	p.SetFillICC(iccCS, 0.5, 0.5, 0.5)
	p.Rect(50, 0, 50, 100, Fill)

	p.SetRenderingIntent(IntentSaturation)
	p.SetFillICC(iccCS, 0.5, 0.5, 0.5)
	p.Rect(100, 0, 50, 100, Fill)

	p.SetRenderingIntent(IntentAbsoluteColorimetric)
	p.SetFillICC(iccCS, 0.5, 0.5, 0.5)
	p.Rect(150, 0, 50, 100, Fill)

	img, err := NewReaderOrFail(t, docBytes(t, doc)).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage multi-intent: %v", err)
	}
	r0, g0, b0, _ := img.At(25, 50).RGBA()
	r1, g1, b1, _ := img.At(75, 50).RGBA()
	r2, g2, b2, _ := img.At(125, 50).RGBA()
	r3, g3, b3, _ := img.At(175, 50).RGBA()
	if r0>>8 < 180 || g0>>8 > 80 {
		t.Errorf("Perceptual (A2B0) = rgb(%d,%d,%d), want red", r0>>8, g0>>8, b0>>8)
	}
	if g1>>8 < 180 || r1>>8 > 80 {
		t.Errorf("RelativeColorimetric (A2B1) = rgb(%d,%d,%d), want green", r1>>8, g1>>8, b1>>8)
	}
	if b2>>8 < 180 || r2>>8 > 80 {
		t.Errorf("Saturation (A2B2) = rgb(%d,%d,%d), want blue", r2>>8, g2>>8, b2>>8)
	}
	// AbsoluteColorimetric scales A2B1 by warm wtpt (less blue & lower luminance than RelativeColorimetric).
	if g3 >= g1 {
		t.Errorf("AbsoluteColorimetric green=%d expected dimmer than RelativeColorimetric green=%d (rgb=%d,%d,%d)", g3>>8, g1>>8, r3>>8, g3>>8, b3>>8)
	}

	// 2. Pattern-stroked path (strokePattern rendering + Poppler verification).
	docPat := New()
	docPat.SetPageSize(PageSize{W: 100, H: 100})
	pat := docPat.NewTilingPattern(20, 20, func(cell *Page) {
		cell.SetFillColor(RGB(220, 30, 30))
		cell.Rect(0, 0, 10, 20, Fill)
		cell.SetFillColor(RGB(30, 60, 220))
		cell.Rect(10, 0, 10, 20, Fill)
	})
	pp := docPat.AddPage()
	pp.SetStrokePattern(pat)
	pp.SetLineWidth(20)
	pp.Line(0, 50, 100, 50)
	patBytes := docBytes(t, docPat)
	patImg, err := NewReaderOrFail(t, patBytes).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage pattern stroke: %v", err)
	}
	// At y=50: x=5 should be red, x=15 should be blue, y=10 (outside stroke) should be white!
	sr1, sg1, sb1, _ := patImg.At(5, 50).RGBA()
	sr2, sg2, sb2, _ := patImg.At(15, 50).RGBA()
	wr, wg, wb, _ := patImg.At(50, 10).RGBA()
	if sr1>>8 < 180 || sb1>>8 > 80 {
		t.Errorf("pattern stroke (5,50) = rgb(%d,%d,%d), want red", sr1>>8, sg1>>8, sb1>>8)
	}
	if sb2>>8 < 180 || sr2>>8 > 80 {
		t.Errorf("pattern stroke (15,50) = rgb(%d,%d,%d), want blue", sr2>>8, sg2>>8, sb2>>8)
	}
	if wr>>8 < 245 || wg>>8 < 245 || wb>>8 < 245 {
		t.Errorf("outside pattern stroke (50,10) = rgb(%d,%d,%d), want white", wr>>8, wg>>8, wb>>8)
	}
}

func TestVectorSoftMaskAndShadingPatternWrite(t *testing.T) {
	doc := New()
	doc.SetPageSize(PageSize{W: 200, H: 100})
	p := doc.AddPage()

	// Left half (0..100): red rect masked by Luminosity SoftMask (white inner box 20..80 -> visible; outside -> black -> hidden).
	p.Push()
	p.SetSoftMask(SoftMaskOptions{Subtype: "Luminosity", TransferGamma: 1.0}, func(m *Page) {
		m.SetFillColor(Black)
		m.Rect(0, 0, 100, 100, Fill)
		m.SetFillColor(White)
		m.Rect(20, 20, 60, 60, Fill)
	})
	p.SetFillColor(RGB(220, 20, 20))
	p.Rect(0, 0, 100, 100, Fill)
	p.ClearSoftMask()
	p.Pop()

	// Right half (100..200): PatternType 2 Linear Shading Pattern with /BBox [110, 10, 80, 80] and blue->yellow gradient.
	bbox := [4]float64{110, 10, 80, 80}
	bg := RGB(0, 200, 0)
	spLin, err := p.NewLinearShadingPattern(110, 50, 190, 50, ShadingPatternOptions{BBox: &bbox, Background: &bg},
		Stop(0, RGB(0, 0, 255)), Stop(1, RGB(255, 255, 0)))
	if err != nil {
		t.Fatalf("NewLinearShadingPattern: %v", err)
	}
	p.SetFillShadingPattern(spLin)
	p.Rect(100, 0, 100, 100, Fill)

	// Radial shading pattern stroke along bottom strip.
	spRad, err := p.NewRadialShadingPattern(150, 95, 0, 40, ShadingPatternOptions{},
		Stop(0, RGB(255, 0, 0)), Stop(1, RGB(0, 0, 255)))
	if err != nil {
		t.Fatalf("NewRadialShadingPattern: %v", err)
	}
	p.SetStrokeShadingPattern(spRad)
	p.SetLineWidth(6)
	p.Line(110, 95, 190, 95)

	pdfBytes := docBytes(t, doc)
	img, err := NewReaderOrFail(t, pdfBytes).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage SMask & ShadingPattern: %v", err)
	}
	// Inside soft mask (50,50) -> red; outside soft mask (5,5) -> white!
	ir, ig, ib, _ := img.At(50, 50).RGBA()
	or, og, ob, _ := img.At(5, 5).RGBA()
	if ir>>8 < 180 || ig>>8 > 60 || ib>>8 > 60 {
		t.Errorf("inside SMask (50,50) = rgb(%d,%d,%d), want red", ir>>8, ig>>8, ib>>8)
	}
	if or>>8 < 245 || og>>8 < 245 || ob>>8 < 245 {
		t.Errorf("outside SMask (5,5) = rgb(%d,%d,%d), want white", or>>8, og>>8, ob>>8)
	}
	// Inside ShadingPattern /BBox: left (115,50) blue-ish, right (185,50) yellow-ish; outside /BBox (102,50) white!
	srL, sgL, sbL, _ := img.At(115, 50).RGBA()
	srR, sgR, sbR, _ := img.At(185, 50).RGBA()
	srO, sgO, sbO, _ := img.At(102, 50).RGBA()
	if sbL>>8 < 180 || srL>>8 > 80 {
		t.Errorf("ShadingPattern left (115,50) = rgb(%d,%d,%d), want blue", srL>>8, sgL>>8, sbL>>8)
	}
	if srR>>8 < 180 || sgR>>8 < 180 || sbR>>8 > 80 {
		t.Errorf("ShadingPattern right (185,50) = rgb(%d,%d,%d), want yellow", srR>>8, sgR>>8, sbR>>8)
	}
	if srO>>8 < 245 || sgO>>8 < 245 || sbO>>8 < 245 {
		t.Errorf("outside ShadingPattern /BBox (102,50) = rgb(%d,%d,%d), want white", srO>>8, sgO>>8, sbO>>8)
	}

	// Cross-check against Poppler pdftoppm!
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		inPath := filepath.Join(dir, "smask_sp.pdf")
		outPrefix := filepath.Join(dir, "page")
		if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(pdftoppm, "-png", "-r", "72", inPath, outPrefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm failed: %v\n%s", err, out)
		}
		f, err := os.Open(outPrefix + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		popImg, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, pt := range [][2]int{{5, 5}, {50, 50}, {102, 50}, {115, 50}, {150, 50}, {185, 50}} {
			r1, g1, b1, _ := img.At(pt[0], pt[1]).RGBA()
			r2, g2, b2, _ := popImg.At(pt[0], pt[1]).RGBA()
			d := func(a, b uint32) int {
				x := int(a>>8) - int(b>>8)
				if x < 0 {
					return -x
				}
				return x
			}
			if d(r1, r2) > 15 || d(g1, g2) > 15 || d(b1, b2) > 15 {
				t.Errorf("point (%d,%d): gopdf=rgb(%d,%d,%d) vs poppler=rgb(%d,%d,%d)",
					pt[0], pt[1], r1>>8, g1>>8, b1>>8, r2>>8, g2>>8, b2>>8)
			}
		}
	}
}

func TestColorSpaceWritersSampledFuncAndMeshes567(t *testing.T) {
	// 1. Sampled Function (Type 0) stream unit check (8-bit linear + 16-bit cubic).
	s8, err := NewSampledFunctionStream(SampledFunctionSpec{
		Domain:        []float64{0, 1},
		Range:         []float64{0, 1},
		Size:          []int{4},
		BitsPerSample: 8,
		Order:         1,
		Samples:       []float64{0, 0.25, 0.75, 1},
	})
	if err != nil {
		t.Fatalf("NewSampledFunctionStream 8-bit: %v", err)
	}
	if s8.Dict["FunctionType"] != int64(0) || s8.Dict["Order"] != int64(1) {
		t.Fatalf("unexpected Type 0 stream dict: %+v", s8.Dict)
	}
	s16, err := NewSampledFunctionStream(SampledFunctionSpec{
		Domain:        []float64{0, 1},
		Range:         []float64{0, 1, 0, 1},
		Size:          []int{4},
		BitsPerSample: 16,
		Order:         3,
		Samples:       []float64{0, 1, 0.3, 0.7, 0.7, 0.3, 1, 0},
	})
	if err != nil {
		t.Fatalf("NewSampledFunctionStream 16-bit: %v", err)
	}
	if s16.Dict["BitsPerSample"] != int64(16) || s16.Dict["Order"] != int64(3) {
		t.Fatalf("unexpected Type 0 16-bit dict: %+v", s16.Dict)
	}
	// Error validation checks.
	if _, err := NewSampledFunctionStream(SampledFunctionSpec{}); err == nil {
		t.Error("expected error for empty SampledFunctionSpec")
	}
	if _, err := NewSampledFunctionStream(SampledFunctionSpec{
		Domain: []float64{0, 1}, Range: []float64{0, 1}, Size: []int{2}, BitsPerSample: 12, Samples: []float64{0, 1},
	}); err == nil {
		t.Error("expected error for invalid BitsPerSample=12")
	}

	// 2. Colour spaces (CalGray, CalRGB, Lab, Indexed, DeviceN) + Sampled gradient + Meshes 5, 6, 7.
	doc := New()
	doc.SetPageSize(PageSize{W: 300, H: 200})

	calGray, err := doc.DefineCalGrayColorSpace([3]float64{0.9505, 1, 1.089}, [3]float64{}, 2.2)
	if err != nil {
		t.Fatalf("DefineCalGrayColorSpace: %v", err)
	}
	calRGB, err := doc.DefineCalRGBColorSpace([3]float64{}, [3]float64{}, [3]float64{2.2, 2.2, 2.2}, [9]float64{
		0.4124, 0.2126, 0.0193,
		0.3576, 0.7152, 0.1192,
		0.1805, 0.0722, 0.9505,
	})
	if err != nil {
		t.Fatalf("DefineCalRGBColorSpace: %v", err)
	}
	labCS, err := doc.DefineLabColorSpace([3]float64{}, [3]float64{}, [2]float64{-100, 100}, [2]float64{-100, 100})
	if err != nil {
		t.Fatalf("DefineLabColorSpace: %v", err)
	}
	idxCS, err := doc.DefineIndexedColorSpace([]Color{
		RGB(255, 0, 0),
		RGB(0, 200, 0),
		RGB(0, 0, 255),
	})
	if err != nil {
		t.Fatalf("DefineIndexedColorSpace: %v", err)
	}
	devNCS, err := doc.DefineDeviceNColorSpace(
		[]string{"SpotCyan", "SpotYellow"},
		[][4]float64{{1, 0, 0, 0}, {0, 0, 1, 0}},
		"", // auto-generated PostScript tint transform
	)
	if err != nil {
		t.Fatalf("DefineDeviceNColorSpace: %v", err)
	}

	// Error validation checks for custom colour spaces and meshes.
	if _, err := doc.DefineIndexedColorSpace(nil); err == nil {
		t.Error("expected error for empty Indexed palette")
	}
	if _, err := doc.DefineDeviceNColorSpace(nil, nil, ""); err == nil {
		t.Error("expected error for empty DeviceN colorants")
	}
	if _, err := doc.DefineDeviceNColorSpace([]string{"A"}, nil, ""); err == nil {
		t.Error("expected error for missing DeviceN fallbacks")
	}
	if _, err := doc.DefineDeviceNColorSpace([]string{""}, [][4]float64{{1, 0, 0, 0}}, ""); err == nil {
		t.Error("expected error for empty DeviceN colorant name")
	}
	if _, err := doc.DefineDeviceNColorSpace([]string{"Ink"}, [][4]float64{{0, 1, 0, 0}}, "0 exch 0 0"); err != nil {
		t.Errorf("DefineDeviceNColorSpace custom PS: %v", err)
	}

	p := doc.AddPage()
	if err := p.PaintSampledGradient(0, 0, 10, 0, 1, []Color{Black}); err == nil {
		t.Error("expected error for 1-color PaintSampledGradient")
	}
	if err := p.PaintLatticeMesh(1, nil); err == nil {
		t.Error("expected error for invalid PaintLatticeMesh")
	}
	if err := p.PaintCoonsPatchMesh(nil); err == nil {
		t.Error("expected error for empty PaintCoonsPatchMesh")
	}
	if err := p.PaintTensorPatchMesh(nil); err == nil {
		t.Error("expected error for empty PaintTensorPatchMesh")
	}
	// Top row (y=0..60): 5 colour space swatches of width 60 each.
	// [0..60] CalGray (0.5 -> mid-gray)
	p.SetFillColorSpace(calGray, 0.5)
	p.Rect(0, 0, 60, 60, Fill)
	// [60..120] CalRGB (1, 0, 0 -> bright red)
	p.SetFillColorSpace(calRGB, 1, 0, 0)
	p.Rect(60, 0, 60, 60, Fill)
	// [120..180] Lab (L=53, a=80, b=67 -> saturated red-orange)
	p.SetFillColorSpace(labCS, 53, 80, 67)
	p.Rect(120, 0, 60, 60, Fill)
	// [180..240] Indexed (index 2 -> blue) + stroke with index 0 (red)
	p.SetFillColorSpace(idxCS, 2)
	p.SetStrokeColorSpace(idxCS, 0)
	p.SetLineWidth(4)
	p.Rect(182, 2, 56, 56, FillStroke)
	// [240..300] DeviceN (SpotCyan=1, SpotYellow=1 -> CMYK(1,0,1,0) -> green!)
	p.SetFillColorSpace(devNCS, 1, 1)
	p.Rect(240, 0, 60, 60, Fill)

	// Middle band (y=60..120): Sampled Gradients (top half Order=1 linear, bottom half Order=3 cubic spline).
	p.Push()
	p.ClipRect(0, 60, 300, 30)
	if err := p.PaintSampledGradient(0, 75, 300, 75, 1, []Color{
		RGB(255, 0, 0), RGB(0, 220, 0), RGB(0, 0, 255), RGB(255, 255, 0),
	}); err != nil {
		t.Fatalf("PaintSampledGradient order=1: %v", err)
	}
	p.Pop()
	p.Push()
	p.ClipRect(0, 90, 300, 30)
	if err := p.PaintSampledGradient(0, 105, 300, 105, 3, []Color{
		RGB(255, 0, 0), RGB(0, 220, 0), RGB(0, 0, 255), RGB(255, 255, 0),
	}); err != nil {
		t.Fatalf("PaintSampledGradient order=3: %v", err)
	}
	p.Pop()

	// Bottom row (y=120..200): 3 mesh shadings side-by-side (width 100 each).
	// [0..100] Type 5 Lattice Mesh (2x2 grid: TL=red, TR=green, BL=blue, BR=yellow)
	if err := p.PaintLatticeMesh(2, []MeshVertex{
		{X: 0, Y: 120, Color: RGB(255, 0, 0)},
		{X: 100, Y: 120, Color: RGB(0, 255, 0)},
		{X: 0, Y: 200, Color: RGB(0, 0, 255)},
		{X: 100, Y: 200, Color: RGB(255, 255, 0)},
	}); err != nil {
		t.Fatalf("PaintLatticeMesh: %v", err)
	}

	// Helper to build a rectangular 12-point Coons boundary around [x0..x1] x [y0..y1].
	rectBoundary := func(x0, y0, x1, y1 float64) [12][2]float64 {
		lerp := func(a, b, t float64) float64 { return a + (b-a)*t }
		return [12][2]float64{
			{x0, y0}, {x0, lerp(y0, y1, 1.0/3)}, {x0, lerp(y0, y1, 2.0/3)}, {x0, y1},
			{lerp(x0, x1, 1.0/3), y1}, {lerp(x0, x1, 2.0/3), y1}, {x1, y1},
			{x1, lerp(y1, y0, 1.0/3)}, {x1, lerp(y1, y0, 2.0/3)}, {x1, y0},
			{lerp(x1, x0, 1.0/3), y0}, {lerp(x1, x0, 2.0/3), y0},
		}
	}

	// [100..200] Type 6 Coons Patch Mesh (TL=red, BL=blue, BR=yellow, TR=green).
	if err := p.PaintCoonsPatchMesh([]CoonsPatch{{
		Points: rectBoundary(100, 120, 200, 200),
		Colors: [4]Color{RGB(255, 0, 0), RGB(0, 0, 255), RGB(255, 255, 0), RGB(0, 255, 0)},
	}}); err != nil {
		t.Fatalf("PaintCoonsPatchMesh: %v", err)
	}

	// [200..300] Type 7 Tensor-Product Patch Mesh.
	b7 := rectBoundary(200, 120, 300, 200)
	var pts16 [16][2]float64
	copy(pts16[:12], b7[:])
	// 4 interior points: p11, p12, p22, p21.
	pts16[12] = [2]float64{233.33, 146.67}
	pts16[13] = [2]float64{233.33, 173.33}
	pts16[14] = [2]float64{266.67, 173.33}
	pts16[15] = [2]float64{266.67, 146.67}
	if err := p.PaintTensorPatchMesh([]TensorPatch{{
		Points: pts16,
		Colors: [4]Color{RGB(255, 0, 0), RGB(0, 0, 255), RGB(255, 255, 0), RGB(0, 255, 0)},
	}}); err != nil {
		t.Fatalf("PaintTensorPatchMesh: %v", err)
	}

	pdfBytes := docBytes(t, doc)
	img, err := NewReaderOrFail(t, pdfBytes).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage color spaces & meshes: %v", err)
	}

	checkRGB := func(label string, x, y int, cond func(r, g, b uint8) bool) {
		t.Helper()
		r, g, b, _ := img.At(x, y).RGBA()
		r8, g8, b8 := uint8(r>>8), uint8(g>>8), uint8(b>>8)
		if !cond(r8, g8, b8) {
			t.Errorf("%s at (%d,%d) = rgb(%d,%d,%d)", label, x, y, r8, g8, b8)
		}
	}
	// Swatches:
	checkRGB("CalGray(0.5)", 30, 30, func(r, g, b uint8) bool { return r > 40 && r < 220 && r == g && g == b })
	checkRGB("CalRGB(1,0,0)", 90, 30, func(r, g, b uint8) bool { return r > 200 && g < 60 && b < 60 })
	checkRGB("Lab(53,80,67)", 150, 30, func(r, g, b uint8) bool { return r > 180 && g < 100 && b < 80 })
	checkRGB("Indexed(2=blue)", 210, 30, func(r, g, b uint8) bool { return b > 200 && r < 40 && g < 40 })
	checkRGB("DeviceN(C+Y=green)", 270, 30, func(r, g, b uint8) bool { return g > 150 && r < 80 && b < 120 })
	// Sampled gradient endpoints:
	checkRGB("SampledGrad left (red)", 5, 90, func(r, g, b uint8) bool { return r > 200 && b < 50 })
	checkRGB("SampledGrad right (yellow)", 295, 90, func(r, g, b uint8) bool { return r > 200 && g > 200 && b < 50 })
	// Meshes: near top-left red corner & bottom-left blue corner of each mesh.
	checkRGB("Lattice TL (red)", 8, 128, func(r, g, b uint8) bool { return r > 180 && b < 80 })
	checkRGB("Lattice BL (blue)", 8, 192, func(r, g, b uint8) bool { return b > 180 && r < 80 })
	checkRGB("Coons TL (red)", 108, 128, func(r, g, b uint8) bool { return r > 180 && b < 80 })
	checkRGB("Coons BR (yellow)", 192, 192, func(r, g, b uint8) bool { return r > 180 && g > 180 && b < 80 })
	checkRGB("Tensor TL (red)", 208, 128, func(r, g, b uint8) bool { return r > 180 && b < 80 })
	checkRGB("Tensor TR (green)", 292, 128, func(r, g, b uint8) bool { return g > 180 && r < 80 && b < 80 })

	// Cross-check rendered PDF against Poppler pdftoppm!
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		inPath := filepath.Join(dir, "cs_mesh.pdf")
		outPrefix := filepath.Join(dir, "page")
		if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(pdftoppm, "-png", "-r", "72", inPath, outPrefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm failed: %v\n%s", err, out)
		}
		f, err := os.Open(outPrefix + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		popImg, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		absDiff := func(a, b uint32) int {
			d := int(a>>8) - int(b>>8)
			if d < 0 {
				return -d
			}
			return d
		}
		for _, pt := range []struct {
			name string
			x, y int
			tol  int
		}{
			{"CalGray", 30, 30, 25},
			{"CalRGB", 90, 30, 25},
			{"Lab", 150, 30, 45},
			{"Indexed", 210, 30, 10},
			{"SampledLinearL", 10, 75, 8},
			{"SampledLinearR", 290, 75, 8},
			{"SampledCubicL", 10, 105, 30}, // Poppler linearizes Order=3; gopdf evaluates true cubic spline
			{"SampledCubicR", 290, 105, 30},
			{"LatticeTL", 8, 128, 25},
			{"LatticeBR", 92, 192, 25},
			{"CoonsTL", 108, 128, 25},
			{"CoonsBR", 192, 192, 25},
			{"TensorTL", 208, 128, 25},
			{"TensorBR", 292, 192, 25},
		} {
			r1, g1, b1, _ := img.At(pt.x, pt.y).RGBA()
			r2, g2, b2, _ := popImg.At(pt.x, pt.y).RGBA()
			if absDiff(r1, r2) > pt.tol || absDiff(g1, g2) > pt.tol || absDiff(b1, b2) > pt.tol {
				t.Errorf("%s (%d,%d): gopdf=rgb(%d,%d,%d) vs poppler=rgb(%d,%d,%d)",
					pt.name, pt.x, pt.y, r1>>8, g1>>8, b1>>8, r2>>8, g2>>8, b2>>8)
			}
		}
		// DeviceN (CMYK 1,0,1,0): verify Poppler also renders vibrant green (SWOP CMYK->sRGB profile differs from naive 1-C).
		pr, pg, pb, _ := popImg.At(270, 30).RGBA()
		if pg>>8 < 140 || pr>>8 > 40 || pg>>8 <= pb>>8+50 {
			t.Errorf("Poppler DeviceN(C+Y) at (270,30) = rgb(%d,%d,%d), want green", pr>>8, pg>>8, pb>>8)
		}
	}
}

func TestAdditionalActionsRoundTripAndUpdate(t *testing.T) {
	js := func(code string) *Action {
		return &Action{Type: "JavaScript", JavaScript: code}
	}

	doc := New()
	doc.SetCatalogActions(nil) // no-op clear
	doc.SetCatalogActions(&CatalogActions{
		WillClose: js("onWillClose()"),
		WillSave:  js("onWillSave()"),
		DidSave:   js("onDidSave()"),
		WillPrint: js("onWillPrint()"),
		DidPrint:  js("onDidPrint()"),
	})

	p := doc.AddPage()
	p.SetPageActions(nil) // no-op clear
	p.SetPageActions(&PageActions{
		Open:  &Action{Type: "Named", Named: "NextPage"},
		Close: js("onPageClose()"),
	})
	p.AddNote(20, 20, "Note with AA", NoteOptions{
		Author: "Tester",
		AdditionalActions: &AnnotActions{
			Enter:         js("enter()"),
			Exit:          js("exit()"),
			Down:          js("down()"),
			Up:            js("up()"),
			Focus:         js("focus()"),
			Blur:          js("blur()"),
			PageOpen:      js("po()"),
			PageClose:     js("pc()"),
			PageVisible:   js("pv()"),
			PageInvisible: js("pi()"),
		},
	})
	if err := p.AddTextField("amount", 40, 80, 120, 24, FieldOptions{
		Value: "100",
		AdditionalActions: &FieldActions{
			Keystroke: js("keystroke()"),
			Format:    js("format()"),
			Validate:  js("validate()"),
			Calculate: js("calculate()"),
		},
	}); err != nil {
		t.Fatalf("AddTextField: %v", err)
	}

	pdfBytes := docBytes(t, doc)
	r := NewReaderOrFail(t, pdfBytes)

	// 1. Verify Catalog /AA.
	catAA := r.CatalogActions()
	if catAA == nil || catAA.WillClose == nil || catAA.WillClose.JavaScript != "onWillClose()" ||
		catAA.WillSave == nil || catAA.WillSave.JavaScript != "onWillSave()" ||
		catAA.DidSave == nil || catAA.DidSave.JavaScript != "onDidSave()" ||
		catAA.WillPrint == nil || catAA.WillPrint.JavaScript != "onWillPrint()" ||
		catAA.DidPrint == nil || catAA.DidPrint.JavaScript != "onDidPrint()" {
		t.Fatalf("CatalogActions mismatch: %+v", catAA)
	}

	// 2. Verify Page /AA.
	pageAA, err := r.PageActions(0)
	if err != nil || pageAA == nil || pageAA.Open == nil || pageAA.Open.Named != "NextPage" ||
		pageAA.Close == nil || pageAA.Close.JavaScript != "onPageClose()" {
		t.Fatalf("PageActions(0) mismatch: err=%v, aa=%+v", err, pageAA)
	}
	if _, err := r.PageActions(99); err == nil {
		t.Error("expected error for out-of-range PageActions")
	}

	// 3. Verify Annotation /AA.
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatalf("Annotations: %v", err)
	}
	var foundNote bool
	for _, a := range annots {
		if a.Type == AnnotText {
			foundNote = true
			aa := a.AdditionalActions
			if aa == nil ||
				aa.Enter == nil || aa.Enter.JavaScript != "enter()" ||
				aa.Exit == nil || aa.Exit.JavaScript != "exit()" ||
				aa.Down == nil || aa.Down.JavaScript != "down()" ||
				aa.Up == nil || aa.Up.JavaScript != "up()" ||
				aa.Focus == nil || aa.Focus.JavaScript != "focus()" ||
				aa.Blur == nil || aa.Blur.JavaScript != "blur()" ||
				aa.PageOpen == nil || aa.PageOpen.JavaScript != "po()" ||
				aa.PageClose == nil || aa.PageClose.JavaScript != "pc()" ||
				aa.PageVisible == nil || aa.PageVisible.JavaScript != "pv()" ||
				aa.PageInvisible == nil || aa.PageInvisible.JavaScript != "pi()" {
				t.Fatalf("AnnotActions mismatch: %+v", aa)
			}
		}
	}
	if !foundNote {
		t.Fatal("expected Text annotation with AdditionalActions")
	}

	// 4. Verify FormField /AA.
	fields := r.FormFields()
	if len(fields) != 1 || fields[0].AdditionalActions == nil {
		t.Fatalf("FormFields /AA missing: %+v", fields)
	}
	faa := fields[0].AdditionalActions
	if faa.Keystroke == nil || faa.Keystroke.JavaScript != "keystroke()" ||
		faa.Format == nil || faa.Format.JavaScript != "format()" ||
		faa.Validate == nil || faa.Validate.JavaScript != "validate()" ||
		faa.Calculate == nil || faa.Calculate.JavaScript != "calculate()" {
		t.Fatalf("FieldActions mismatch: %+v", faa)
	}

	// 5. Incremental update: modify then clear Catalog & Page /AA.
	u := Update(r)
	if err := u.SetCatalogActions(&CatalogActions{DidSave: js("updatedSave()")}); err != nil {
		t.Fatalf("Updater.SetCatalogActions: %v", err)
	}
	if err := u.SetPageActions(0, &PageActions{Open: &Action{Type: "GoTo", Dest: &Destination{Page: 0, Fit: "Fit"}}}); err != nil {
		t.Fatalf("Updater.SetPageActions: %v", err)
	}
	if err := u.SetPageActions(5, nil); err == nil {
		t.Error("expected out-of-range error in Updater.SetPageActions")
	}
	var updBuf bytes.Buffer
	if _, err := u.WriteTo(&updBuf); err != nil {
		t.Fatalf("Updater.WriteTo: %v", err)
	}
	r2 := NewReaderOrFail(t, updBuf.Bytes())
	if aa := r2.CatalogActions(); aa == nil || aa.DidSave == nil || aa.DidSave.JavaScript != "updatedSave()" || aa.WillClose != nil {
		t.Fatalf("updated CatalogActions mismatch: %+v", aa)
	}
	if pa, err := r2.PageActions(0); err != nil || pa == nil || pa.Open == nil || pa.Open.Dest == nil || pa.Open.Dest.Page != 0 {
		t.Fatalf("updated PageActions mismatch: err=%v, pa=%+v", err, pa)
	}

	// Clear both via incremental update.
	u2 := Update(r2)
	if err := u2.SetCatalogActions(nil); err != nil {
		t.Fatal(err)
	}
	if err := u2.SetPageActions(0, nil); err != nil {
		t.Fatal(err)
	}
	var clrBuf bytes.Buffer
	if _, err := u2.WriteTo(&clrBuf); err != nil {
		t.Fatal(err)
	}
	r3 := NewReaderOrFail(t, clrBuf.Bytes())
	if aa := r3.CatalogActions(); aa != nil {
		t.Errorf("expected nil CatalogActions after clear, got %+v", aa)
	}
	if pa, err := r3.PageActions(0); err != nil || pa != nil {
		t.Errorf("expected nil PageActions after clear, got err=%v, pa=%+v", err, pa)
	}
}

func TestPAdESLTADocTimeStampFieldMDPAndSeedValues(t *testing.T) {
	// Generate local self-signed ECDSA Signer cert + local ECDSA TSA cert.
	makeCert := func(cn string, eku x509.ExtKeyUsage) (*x509.Certificate, *ecdsa.PrivateKey) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: cn},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(24 * time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			ExtKeyUsage:           []x509.ExtKeyUsage{eku},
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert, key
	}
	signerCert, signerKey := makeCert("Local Signer", x509.ExtKeyUsageAny)
	tsaCert, tsaKey := makeCert("Local Offline TSA", x509.ExtKeyUsageTimeStamping)

	signerPool := x509.NewCertPool()
	signerPool.AddCert(signerCert)
	tsaPool := x509.NewCertPool()
	tsaPool.AddCert(tsaCert)

	// 1. Author document with a text field and an unsigned signature field carrying /SV Seed Values.
	doc := New()
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(50, 50, "Contract Agreement")
	if err := p.AddTextField("customer", 50, 80, 200, 24, FieldOptions{Value: "Acme Corp"}); err != nil {
		t.Fatal(err)
	}
	addRev := true
	seed := &SignatureSeedValue{
		Filter:           "Adobe.PPKLite",
		SubFilters:       []string{"ETSI.CAdES.detached", "adbe.pkcs7.detached"},
		DigestMethods:    []string{"SHA256", "SHA384"},
		Reasons:          []string{"I approve this contract", "Witnessed"},
		LegalAttestation: []string{"No hidden content"},
		AddRevInfo:       &addRev,
		MDP:              2,
		TimeStampURL:     "http://localhost.invalid/tsa",
		TimeStampFlags:   1,
		CertKeyUsage:     []string{"1XXXXXXXX"},
		Flags:            1 | 2 | 8 | 32 | 64,
	}
	if err := p.AddSignatureField("ApprovalSig", 50, 120, 180, 50, FieldOptions{Tooltip: "Sign here"}, seed); err != nil {
		t.Fatalf("AddSignatureField: %v", err)
	}
	if err := p.AddSignatureField("", 0, 0, 10, 10, FieldOptions{}, nil); err == nil {
		t.Error("expected error for empty signature field name")
	}
	if err := p.AddSignatureField("BadDim", 0, 0, -5, 10, FieldOptions{}, nil); err == nil {
		t.Error("expected error for negative signature field dimensions")
	}

	baseBytes := docBytes(t, doc)
	rBase := NewReaderOrFail(t, baseBytes)
	svMap := rBase.SignatureSeedValues()
	gotSV, ok := svMap["ApprovalSig"]
	if !ok {
		t.Fatalf("SignatureSeedValues missing ApprovalSig: %+v", svMap)
	}
	if gotSV.Filter != "Adobe.PPKLite" || len(gotSV.SubFilters) != 2 || gotSV.SubFilters[0] != "ETSI.CAdES.detached" ||
		len(gotSV.DigestMethods) != 2 || gotSV.DigestMethods[0] != "SHA256" ||
		len(gotSV.Reasons) != 2 || gotSV.Reasons[0] != "I approve this contract" ||
		len(gotSV.LegalAttestation) != 1 || gotSV.AddRevInfo == nil || !*gotSV.AddRevInfo ||
		gotSV.MDP != 2 || gotSV.TimeStampURL != "http://localhost.invalid/tsa" ||
		gotSV.TimeStampFlags != 1 || len(gotSV.CertKeyUsage) != 1 || gotSV.CertKeyUsage[0] != "1XXXXXXXX" ||
		gotSV.Flags != (1|2|8|32|64) {
		t.Fatalf("SignatureSeedValue round-trip mismatch: %+v", gotSV)
	}

	// 2. Revision 1: Sign with PAdES-T + /FieldMDP (Include ["customer"]).
	u1 := Update(rBase)
	// Validation checks on FieldMDP and AddDocumentTimestamp.
	if err := u1.Sign(SignOptions{
		Certificate: signerCert, Key: signerKey,
		FieldMDP: &FieldMDP{Action: "BadAction"},
	}); err == nil {
		t.Error("expected error for invalid FieldMDP action")
	}
	if err := u1.Sign(SignOptions{
		Certificate: signerCert, Key: signerKey,
		FieldMDP: &FieldMDP{Action: "Include"},
	}); err == nil {
		t.Error("expected error for FieldMDP Include with empty Fields")
	}
	if err := u1.Sign(SignOptions{
		Certificate: signerCert,
		Key:         signerKey,
		Name:        "Local Signer",
		Reason:      "I approve this contract",
		PAdES:       true,
		FieldMDP:    &FieldMDP{Action: "Include", Fields: []string{"customer"}},
		TimestampFunc: func(sigBytes []byte) ([]byte, error) {
			return BuildTimestampToken(LocalTimestampOptions{
				Certificate: tsaCert,
				Key:         tsaKey,
			}, sigBytes)
		},
	}); err != nil {
		t.Fatalf("Updater.Sign PAdES-T + FieldMDP: %v", err)
	}
	if err := u1.AddDocumentTimestamp(DocumentTimestampOptions{
		LocalTSA: &LocalTimestampOptions{Certificate: tsaCert, Key: tsaKey},
	}); err == nil {
		t.Error("expected error combining Sign and AddDocumentTimestamp in same Updater")
	}
	var rev1 bytes.Buffer
	if _, err := u1.WriteTo(&rev1); err != nil {
		t.Fatalf("rev1 WriteTo: %v", err)
	}

	// 3. Revision 2: Embed /DSS (PAdES-LT).
	r1 := NewReaderOrFail(t, rev1.Bytes())
	sigs1 := r1.Signatures()
	if len(sigs1) != 1 {
		t.Fatalf("rev1 signatures = %d, want 1", len(sigs1))
	}
	u2 := Update(r1)
	if err := u2.AddDSS(DSSData{
		Certs: [][]byte{signerCert.Raw, tsaCert.Raw},
		VRI: map[string]VRIEntry{
			sigs1[0].VRIKey(): {Certs: [][]byte{signerCert.Raw}, Timestamp: time.Now().UTC()},
		},
	}); err != nil {
		t.Fatalf("AddDSS: %v", err)
	}
	var rev2 bytes.Buffer
	if _, err := u2.WriteTo(&rev2); err != nil {
		t.Fatalf("rev2 WriteTo: %v", err)
	}

	// 4. Revision 3: Append standalone DocTimeStamp (PAdES-LTA)!
	r2 := NewReaderOrFail(t, rev2.Bytes())
	u3 := Update(r2)
	if err := u3.AddDocumentTimestamp(DocumentTimestampOptions{}); err == nil {
		t.Error("expected error for AddDocumentTimestamp without LocalTSA or TimestampFunc")
	}
	if err := u3.AddDocumentTimestamp(DocumentTimestampOptions{
		LocalTSA: &LocalTimestampOptions{
			Certificate: tsaCert,
			Key:         tsaKey,
		},
	}); err != nil {
		t.Fatalf("AddDocumentTimestamp: %v", err)
	}
	if err := u3.Sign(SignOptions{Certificate: signerCert, Key: signerKey}); err == nil {
		t.Error("expected error calling Sign after AddDocumentTimestamp")
	}
	var ltaBuf bytes.Buffer
	if _, err := u3.WriteTo(&ltaBuf); err != nil {
		t.Fatalf("rev3 (LTA) WriteTo: %v", err)
	}
	ltaBytes := ltaBuf.Bytes()

	// 5. Verify full PAdES-LTA document: original signature + FieldMDP + DSS + DocTimeStamp!
	rLTA := NewReaderOrFail(t, ltaBytes)
	if rLTA.DSS() == nil || len(rLTA.DSS().Certs) != 2 {
		t.Fatalf("expected 2 DSS certs in LTA doc, got %+v", rLTA.DSS())
	}
	sigs := rLTA.Signatures()
	if len(sigs) != 2 {
		t.Fatalf("LTA Signatures count = %d, want 2", len(sigs))
	}
	var mainSig, docTS *Signature
	for i := range sigs {
		if sigs[i].IsDocumentTimestamp {
			docTS = &sigs[i]
		} else {
			mainSig = &sigs[i]
		}
	}
	if mainSig == nil || docTS == nil {
		t.Fatalf("expected 1 main signature + 1 DocTimeStamp, got %+v", sigs)
	}
	if mainSig.SubFilter != "ETSI.CAdES.detached" || mainSig.CoversWholeFile {
		t.Errorf("mainSig unexpected metadata: SubFilter=%q CoversWholeFile=%v", mainSig.SubFilter, mainSig.CoversWholeFile)
	}
	if mainSig.FieldMDP == nil || mainSig.FieldMDP.Action != "Include" || len(mainSig.FieldMDP.Fields) != 1 || mainSig.FieldMDP.Fields[0] != "customer" {
		t.Errorf("mainSig FieldMDP mismatch: %+v", mainSig.FieldMDP)
	}
	if err := mainSig.Verify(); err != nil {
		t.Errorf("mainSig.Verify: %v", err)
	}
	if _, err := mainSig.VerifyWith(x509.VerifyOptions{Roots: signerPool}); err != nil {
		t.Errorf("mainSig.VerifyWith: %v", err)
	}
	if err := mainSig.VerifyTimestamp(); err != nil {
		t.Errorf("mainSig.VerifyTimestamp: %v", err)
	}
	if _, err := mainSig.VerifyTimestampWith(x509.VerifyOptions{Roots: tsaPool}); err != nil {
		t.Errorf("mainSig.VerifyTimestampWith: %v", err)
	}

	if docTS.SubFilter != "ETSI.RFC3161" || !docTS.CoversWholeFile || docTS.Field != "DocTimeStamp1" {
		t.Errorf("docTS unexpected metadata: Field=%q SubFilter=%q CoversWholeFile=%v", docTS.Field, docTS.SubFilter, docTS.CoversWholeFile)
	}
	if err := docTS.Verify(); err != nil {
		t.Errorf("docTS.Verify: %v", err)
	}
	if _, err := docTS.VerifyWith(x509.VerifyOptions{Roots: tsaPool}); err != nil {
		t.Errorf("docTS.VerifyWith: %v", err)
	}
	if err := docTS.VerifyTimestamp(); err != nil {
		t.Errorf("docTS.VerifyTimestamp: %v", err)
	}
	if _, err := docTS.VerifyTimestampWith(x509.VerifyOptions{Roots: tsaPool}); err != nil {
		t.Errorf("docTS.VerifyTimestampWith: %v", err)
	}

	// Also verify TimestampFunc callback path on a second DocTimeStamp (DocTimeStamp2).
	u4 := Update(rLTA)
	if err := u4.AddDocumentTimestamp(DocumentTimestampOptions{
		TimestampFunc: func(covered []byte) ([]byte, error) {
			return BuildTimestampToken(LocalTimestampOptions{Certificate: tsaCert, Key: tsaKey}, covered)
		},
	}); err != nil {
		t.Fatal(err)
	}
	var lta2 bytes.Buffer
	if _, err := u4.WriteTo(&lta2); err != nil {
		t.Fatal(err)
	}
	rLTA2 := NewReaderOrFail(t, lta2.Bytes())
	if sigs2 := rLTA2.Signatures(); len(sigs2) != 3 {
		t.Errorf("expected 3 signatures after 2nd DocTimeStamp, got %d", len(sigs2))
	} else {
		for _, s := range sigs2 {
			if err := s.Verify(); err != nil {
				t.Errorf("sig %q Verify after 2nd DocTimeStamp: %v", s.Field, err)
			}
		}
	}

	// Cross-check PAdES-LTA file with Poppler pdfsig -nocert & OpenSSL!
	if pdfsig, err := exec.LookPath("pdfsig"); err == nil {
		dir := t.TempDir()
		pPath := filepath.Join(dir, "pades_lta.pdf")
		if err := os.WriteFile(pPath, ltaBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		out, _ := exec.Command(pdfsig, "-nocert", pPath).CombinedOutput()
		sOut := string(out)
		if !strings.Contains(sOut, "ApprovalSig") || !strings.Contains(sOut, "Signature1") || !strings.Contains(sOut, "DocTimeStamp1") {
			t.Errorf("pdfsig did not detect ApprovalSig + Signature1 + DocTimeStamp1:\n%s", sOut)
		}
		if !strings.Contains(sOut, "ETSI.CAdES.detached") || !strings.Contains(sOut, "Signature is Valid.") {
			t.Errorf("pdfsig did not validate PAdES signature:\n%s", sOut)
		}
		if !strings.Contains(sOut, "Total document signed") {
			t.Errorf("pdfsig did not report DocTimeStamp1 covering total document:\n%s", sOut)
		}
	}
	if openssl, err := exec.LookPath("openssl"); err == nil && docTS.Timestamp != nil {
		dir := t.TempDir()
		tokPath := filepath.Join(dir, "docts.der")
		tsaPath := filepath.Join(dir, "tsa.der")
		tstOut := filepath.Join(dir, "tstinfo.der")
		if err := os.WriteFile(tokPath, docTS.Timestamp.Raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tsaPath, tsaCert.Raw, 0o600); err != nil {
			t.Fatal(err)
		}
		// Convert DER cert to PEM via openssl x509, then verify CMS token via openssl cms -verify -noverify.
		if out, err := exec.Command(openssl, "cms", "-verify", "-inform", "DER", "-in", tokPath, "-noverify", "-out", tstOut).CombinedOutput(); err != nil {
			t.Errorf("openssl cms -verify on DocTimeStamp token failed: %v\n%s", err, out)
		}
	}
}

func TestJBIG2ImageWriteAndPopplerVerify(t *testing.T) {
	w, h := 64, 48
	pix := make([]byte, w*h)
	// Build varied bi-level pattern: white rows (TPGDON), solid black rect, diagonal stripes, checkerboard.
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			switch {
			case y < 4 || y >= 44:
				pix[y*w+x] = 0 // pure white rows (exercises TPGDON)
			case x >= 8 && x < 24 && y >= 8 && y < 24:
				pix[y*w+x] = 1 // solid black square
			case x >= 32 && x < 56 && y >= 8 && y < 24:
				if (x+y)%2 == 0 {
					pix[y*w+x] = 1 // checkerboard
				}
			case y >= 28 && y < 40:
				if (x-y)&7 < 3 {
					pix[y*w+x] = 1 // diagonal stripes
				}
			}
		}
	}

	// Error validation checks.
	if _, err := EncodeJBIG2(pix, 0, h); err == nil {
		t.Error("expected error for zero width in EncodeJBIG2")
	}
	if _, err := EncodeJBIG2(pix[:10], w, h); err == nil {
		t.Error("expected error for short pixel slice in EncodeJBIG2")
	}

	// Direct round-trip for both Arithmetic (MQ) and MMR encodings.
	for _, tc := range []struct {
		name string
		fn   func([]byte, int, int) ([]byte, error)
	}{
		{"Arithmetic", EncodeJBIG2},
		{"MMR", EncodeJBIG2MMR},
	} {
		raw, err := tc.fn(pix, w, h)
		if err != nil {
			t.Fatalf("EncodeJBIG2(%s): %v", tc.name, err)
		}
		got, err := decodeJBIG2(raw, nil, w, h)
		if err != nil {
			t.Fatalf("decodeJBIG2(%s): %v", tc.name, err)
		}
		if !bytes.Equal(got, pix) {
			t.Fatalf("JBIG2(%s) decoded pixels differ from input", tc.name)
		}
	}

	// Full PDF embedding + ImageRef.Decode() + RenderPage + Poppler pdftoppm pixel verification.
	doc := New()
	doc.SetPageSize(PageSize{W: float64(w), H: float64(h)})
	jbImg, err := doc.AddJBIG2Image(pix, w, h)
	if err != nil {
		t.Fatalf("AddJBIG2Image: %v", err)
	}
	p := doc.AddPage()
	p.DrawImage(jbImg, 0, 0, float64(w), float64(h))
	pdfBytes := docBytes(t, doc)

	r := NewReaderOrFail(t, pdfBytes)
	imgs, err := r.PageImages(0)
	if err != nil || len(imgs) != 1 || imgs[0].Filter != "JBIG2Decode" {
		t.Fatalf("Images(0) = %+v, err=%v", imgs, err)
	}
	decImg, err := imgs[0].Decode()
	if err != nil {
		t.Fatalf("ImageRef.Decode JBIG2: %v", err)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			rr, _, _, _ := decImg.At(x, y).RGBA()
			wantBlack := pix[y*w+x] != 0
			gotBlack := rr>>8 < 128
			if gotBlack != wantBlack {
				t.Fatalf("JBIG2 ImageRef.Decode mismatch at (%d,%d): gotBlack=%v wantBlack=%v", x, y, gotBlack, wantBlack)
			}
		}
	}

	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		inPath := filepath.Join(dir, "jbig2_write.pdf")
		outPrefix := filepath.Join(dir, "page")
		if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(pdftoppm, "-png", "-r", "72", inPath, outPrefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm JBIG2 failed: %v\n%s", err, out)
		}
		f, err := os.Open(outPrefix + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		popImg, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		// Sample interior pixels of black square (16,16), white margin (32,2), and stripe pixels.
		for _, pt := range [][2]int{{16, 16}, {32, 2}, {10, 10}, {2, 20}, {40, 45}} {
			rr, _, _, _ := popImg.At(pt[0], pt[1]).RGBA()
			wantBlack := pix[pt[1]*w+pt[0]] != 0
			gotBlack := rr>>8 < 128
			if gotBlack != wantBlack {
				t.Errorf("Poppler JBIG2 polarity mismatch at (%d,%d): gotBlack=%v wantBlack=%v (r=%d)",
					pt[0], pt[1], gotBlack, wantBlack, rr>>8)
			}
		}
	}
}

func TestJPEG2000LosslessWriteAndOpenJPEGVerify(t *testing.T) {
	// Error validation.
	if _, err := EncodeJPEG2000(nil); err == nil {
		t.Error("expected error for nil image")
	}
	if _, err := EncodeJPEG2000(image.NewRGBA(image.Rect(0, 0, 0, 0))); err == nil {
		t.Error("expected error for empty bounds")
	}

	// 1. Multi-code-block RGB image (80x72 -> 2x2 grid of 64x64 code-blocks) with full 0..255 range
	//    plus a zero-shifted region (value 128) in bottom-right code-block!
	w, h := 80, 72
	rgbSrc := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if x >= 64 && y >= 64 {
				// All-zero after -128 DC shift -> exercises empty code-block tag-tree!
				rgbSrc.SetNRGBA(x, y, color.NRGBA{R: 128, G: 128, B: 128, A: 255})
				continue
			}
			r := uint8((x * 255) / (w - 1))
			g := uint8((y * 255) / (h - 1))
			b := uint8(((x ^ y) * 3) & 0xFF)
			if x == 0 && y == 0 {
				r, g, b = 0, 0, 0 // exact -128 extreme
			} else if x == 1 && y == 0 {
				r, g, b = 255, 255, 255 // exact +127 extreme
			}
			rgbSrc.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: 255})
		}
	}

	jp2RGB, err := EncodeJPEG2000(rgbSrc)
	if err != nil {
		t.Fatalf("EncodeJPEG2000 RGB: %v", err)
	}
	// Verify gopdf's own decodeJPX recovers EVERY pixel bit-for-bit identically!
	jpxDec, err := decodeJPX(jp2RGB)
	if err != nil {
		t.Fatalf("decodeJPX RGB: %v", err)
	}
	if jpxDec.width != w || jpxDec.height != h || len(jpxDec.planes) != 3 || jpxDec.enumCS != 16 {
		t.Fatalf("decodeJPX metadata = %dx%d comps=%d enumCS=%d", jpxDec.width, jpxDec.height, len(jpxDec.planes), jpxDec.enumCS)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			want := rgbSrc.NRGBAAt(x, y)
			idx := y*w + x
			gr, gg, gb := uint8(jpxDec.planes[0][idx]), uint8(jpxDec.planes[1][idx]), uint8(jpxDec.planes[2][idx])
			if gr != want.R || gg != want.G || gb != want.B {
				t.Fatalf("decodeJPX RGB mismatch at (%d,%d): got (%d,%d,%d), want (%d,%d,%d)",
					x, y, gr, gg, gb, want.R, want.G, want.B)
			}
		}
	}

	// Verify OpenJPEG opj_decompress recovers EVERY SINGLE PIXEL with ZERO error!
	if opj, err := exec.LookPath("opj_decompress"); err == nil {
		dir := t.TempDir()
		jp2Path := filepath.Join(dir, "test_rgb.jp2")
		pngPath := filepath.Join(dir, "out_rgb.png")
		if err := os.WriteFile(jp2Path, jp2RGB, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(opj, "-i", jp2Path, "-o", pngPath).CombinedOutput(); err != nil {
			t.Fatalf("opj_decompress RGB failed: %v\n%s", err, out)
		}
		f, err := os.Open(pngPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		opjImg, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				want := rgbSrc.NRGBAAt(x, y)
				r, g, b, _ := opjImg.At(x, y).RGBA()
				if uint8(r>>8) != want.R || uint8(g>>8) != want.G || uint8(b>>8) != want.B {
					t.Fatalf("opj_decompress RGB mismatch at (%d,%d): got (%d,%d,%d), want (%d,%d,%d)",
						x, y, r>>8, g>>8, b>>8, want.R, want.G, want.B)
				}
			}
		}
	}

	// 2. Grayscale + all-zero empty-packet image + semi-transparent RGBA with /SMask in PDF!
	graySrc := image.NewGray(image.Rect(0, 0, 32, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 32; x++ {
			graySrc.SetGray(x, y, color.Gray{Y: uint8((x*7 + y*11) & 0xFF)})
		}
	}
	jp2Gray, err := EncodeJPEG2000(graySrc)
	if err != nil {
		t.Fatalf("EncodeJPEG2000 Gray: %v", err)
	}
	jpxG, err := decodeJPX(jp2Gray)
	if err != nil || jpxG.enumCS != 17 || len(jpxG.planes) != 1 {
		t.Fatalf("decodeJPX Gray failed: err=%v, enumCS=%d, comps=%d", err, jpxG.enumCS, len(jpxG.planes))
	}
	for i, want := range graySrc.Pix {
		if uint8(jpxG.planes[0][i]) != want {
			t.Fatalf("decodeJPX Gray mismatch at idx %d: got %d want %d", i, jpxG.planes[0][i], want)
		}
	}

	// Empty packet test (all 128 -> all 0 after DC level shift).
	flatGray := image.NewGray(image.Rect(0, 0, 16, 16))
	for i := range flatGray.Pix {
		flatGray.Pix[i] = 128
	}
	jp2Flat, err := EncodeJPEG2000(flatGray)
	if err != nil {
		t.Fatalf("EncodeJPEG2000 flat: %v", err)
	}
	if jpxF, err := decodeJPX(jp2Flat); err != nil || jpxF.planes[0][0] != 128 {
		t.Fatalf("decodeJPX flat failed: err=%v", err)
	}

	// Embed RGB + Gray + alpha-masked JP2 in a real PDF and cross-check with ImageRef.Decode & Poppler!
	alphaSrc := image.NewNRGBA(image.Rect(0, 0, 20, 20))
	for y := 0; y < 20; y++ {
		for x := 0; x < 20; x++ {
			alphaSrc.SetNRGBA(x, y, color.NRGBA{R: 20, G: 200, B: 40, A: 128})
		}
	}
	doc := New()
	doc.SetPageSize(PageSize{W: 120, H: 80})
	imRGB, err := doc.AddJPEG2000Image(rgbSrc)
	if err != nil {
		t.Fatal(err)
	}
	imGray, err := doc.AddJPEG2000Image(graySrc)
	if err != nil {
		t.Fatal(err)
	}
	imAlpha, err := doc.AddJPEG2000Image(alphaSrc)
	if err != nil {
		t.Fatal(err)
	}
	p := doc.AddPage()
	p.DrawImage(imRGB, 0, 0, float64(w), float64(h))
	p.DrawImage(imGray, 82, 0, 32, 24)
	p.DrawImage(imAlpha, 82, 30, 20, 20)
	pdfBytes := docBytes(t, doc)

	r := NewReaderOrFail(t, pdfBytes)
	imgs, err := r.PageImages(0)
	if err != nil || len(imgs) != 3 {
		t.Fatalf("Images(0) = %d, err=%v", len(imgs), err)
	}
	for i, ir := range imgs {
		if ir.Filter != "JPXDecode" {
			t.Errorf("image %d filter = %q, want JPXDecode", i, ir.Filter)
		}
		if _, err := ir.Decode(); err != nil {
			t.Errorf("image %d Decode failed: %v", i, err)
		}
	}

	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		inPath := filepath.Join(dir, "jp2_write.pdf")
		outPrefix := filepath.Join(dir, "page")
		if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(pdftoppm, "-png", "-r", "72", inPath, outPrefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm JP2 failed: %v\n%s", err, out)
		}
		f, err := os.Open(outPrefix + "-1.png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		popImg, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, pt := range [][2]int{{10, 10}, {50, 50}, {70, 68}} {
			want := rgbSrc.NRGBAAt(pt[0], pt[1])
			pr, pg, pb, _ := popImg.At(pt[0], pt[1]).RGBA()
			diff := func(a, b uint8) int {
				d := int(a) - int(b)
				if d < 0 {
					return -d
				}
				return d
			}
			if diff(uint8(pr>>8), want.R) > 3 || diff(uint8(pg>>8), want.G) > 3 || diff(uint8(pb>>8), want.B) > 3 {
				t.Errorf("Poppler JP2 mismatch at (%d,%d): got (%d,%d,%d), want (%d,%d,%d)",
					pt[0], pt[1], pr>>8, pg>>8, pb>>8, want.R, want.G, want.B)
			}
		}
	}
}

func TestMultipleMasterType1Blend(t *testing.T) {
	// Build a 2-master Type 1 MM font with /WeightVector [0.25 0.75]:
	// - Glyph 'A': uses OtherSubr 14 (1-value blend) for hsbw width, OtherSubr 15 (2-value blend)
	//   for box dimensions (master0: 200x100, delta1: +400,+400 -> blended: 500x400!), and
	//   OtherSubr 19 (storewv) + OtherSubr 16/17/18 coverage!
	// - Glyph 'B': 4-master test in second font using OtherSubr 18 (6-value blend for rrcurveto).
	makeMMFont := func(wv string, charStrings map[string][]byte) (header, eexecBin, trailer []byte) {
		var hdr bytes.Buffer
		hdr.WriteString("%!PS-AdobeFont-1.0: TestMM 001.000\n")
		hdr.WriteString("12 dict begin\n")
		hdr.WriteString("/FontName /TestMM def\n")
		hdr.WriteString("/FontType 1 def\n")
		hdr.WriteString("/FontMatrix [0.001 0 0 0.001 0 0] readonly def\n")
		fmt.Fprintf(&hdr, "/WeightVector %s def\n", wv)
		hdr.WriteString("/Encoding 256 array\n0 1 255 {1 index exch /.notdef put} for\n")
		hdr.WriteString("dup 65 /A put\ndup 66 /B put\nreadonly def\n")
		hdr.WriteString("currentdict end\ncurrentfile eexec\n")

		var priv bytes.Buffer
		priv.WriteString("dup /Private 8 dict dup begin\n")
		priv.WriteString("/lenIV 4 def\n")
		fmt.Fprintf(&priv, "2 index /CharStrings %d dict dup begin\n", len(charStrings)+1)
		// .notdef
		notdef := t1Encrypt(t1Ops(0, 500, byte(13), byte(14)), 4330, 4)
		fmt.Fprintf(&priv, "/.notdef %d RD ", len(notdef))
		priv.Write(notdef)
		priv.WriteString(" ND\n")
		for name, cs := range charStrings {
			enc := t1Encrypt(cs, 4330, 4)
			fmt.Fprintf(&priv, "/%s %d RD ", name, len(enc))
			priv.Write(enc)
			priv.WriteString(" ND\n")
		}
		priv.WriteString("end\nend\nreadonly put\nnoaccess put\ndup /FontName get exch definefont pop\nmark currentfile closefile\n")

		eexec := t1Encrypt(priv.Bytes(), 55665, 4)
		trl := []byte("\n" + strings.Repeat("0", 64) + "\ncleartomark\n")
		return hdr.Bytes(), eexec, trl
	}

	// Glyph 'A' with 2 masters (WeightVector [0.25 0.75]):
	// - storewv (OtherSubr 19): 0 1 19 callothersubr
	// - hsbw sbx=0, wx = blend1(400, +400) = 400 + 400*0.75 = 700
	// - box: w,h = blend2(200, 100, +400, +400) = (500, 400)
	//   Draw filled rectangle [0..500] x [0..400]!
	glyphA := t1Ops(
		0, 1, 19, byte(12), byte(16), // storewv at offset 0
		0,                                   // sbx = 0
		400, 400, 2, 14, byte(12), byte(16), // 1-value blend -> 700
		byte(12), byte(17), // pop -> wx
		byte(13),       // hsbw
		0, 0, byte(21), // rmoveto (0,0)
		200, 100, 400, 400, 4, 15, byte(12), byte(16), // 2-value blend -> (500, 400)
		byte(12), byte(17), // pop -> 500 (on stack)
		byte(6),            // hlineto (500, 0)
		byte(12), byte(17), // pop -> 400
		byte(7),                               // vlineto (500, 400)
		-200, -400, 2, 14, byte(12), byte(16), // blend1(-200, -400) -> -500
		byte(12), byte(17), // pop -> -500
		byte(6),  // hlineto (0, 400)
		byte(9),  // closepath
		byte(14), // endchar
	)

	// Glyph 'B' exercises OtherSubr 16 (3-val), 17 (4-val), and 18 (6-val rrcurveto blend).
	glyphB := t1Ops(
		0, 600, byte(13), // hsbw
		0, 0, byte(21), // rmoveto
		// 6-value blend for rrcurveto: base=(100,0, 100,100, 0,100), deltas=(+100,0, +100,+100, 0,+100)
		// With w1=0.75 -> (175, 0, 175, 175, 0, 175) -> end at (350, 350)!
		100, 0, 100, 100, 0, 100,
		100, 0, 100, 100, 0, 100,
		12, 18, byte(12), byte(16),
		byte(12), byte(17), byte(12), byte(17), byte(12), byte(17),
		byte(12), byte(17), byte(12), byte(17), byte(12), byte(17),
		byte(8),  // rrcurveto
		byte(9),  // closepath
		byte(14), // endchar
	)

	hdr, eexec, trl := makeMMFont("[0.25 0.75]", map[string][]byte{"A": glyphA, "B": glyphB})
	full := append(append(append([]byte(nil), hdr...), eexec...), trl...)

	t1, err := parseType1Outlines(full, len(hdr), len(eexec))
	if err != nil {
		t.Fatalf("parseType1Outlines MMType1: %v", err)
	}
	if len(t1.weightVector) != 2 || math.Abs(t1.weightVector[0]-0.25) > 1e-6 || math.Abs(t1.weightVector[1]-0.75) > 1e-6 {
		t.Fatalf("WeightVector = %v, want [0.25 0.75]", t1.weightVector)
	}

	// Verify Glyph 'A' blended contour spans [0..500] x [0..400].
	outA := t1.outline(t1.nameToGID["A"])
	if outA == nil || len(outA.contours) != 1 {
		t.Fatalf("expected 1 contour for MM glyph A, got %+v", outA)
	}
	var maxX, maxY float64
	for _, pt := range outA.contours[0].pts {
		if pt.x > maxX {
			maxX = pt.x
		}
		if pt.y > maxY {
			maxY = pt.y
		}
	}
	if math.Abs(maxX-500) > 0.5 || math.Abs(maxY-400) > 0.5 {
		t.Errorf("MM glyph A blended bbox = (%.1f, %.1f), want (500, 400)", maxX, maxY)
	}

	// Verify Glyph 'B' 6-value curve blend reaches (350, 350).
	outB := t1.outline(t1.nameToGID["B"])
	if outB == nil || len(outB.contours) != 1 {
		t.Fatalf("expected 1 contour for MM glyph B, got %+v", outB)
	}
	lastPt := outB.contours[0].pts[len(outB.contours[0].pts)-1]
	if math.Abs(lastPt.x-350) > 1 || math.Abs(lastPt.y-350) > 1 {
		t.Errorf("MM glyph B blended curve end = (%.1f, %.1f), want (350, 350)", lastPt.x, lastPt.y)
	}

	// Embed as a real PDF /Subtype /MMType1 font and verify RenderPage paints the blended box!
	baseDoc := New()
	baseDoc.SetPageSize(PageSize{W: 100, H: 100})
	baseDoc.AddPage()
	rBase := NewReaderOrFail(t, docBytes(t, baseDoc))
	u := Update(rBase)
	ffRef := u.AddObject(NewStream(Dict{
		"Length1": int64(len(hdr)),
		"Length2": int64(len(eexec)),
		"Length3": int64(len(trl)),
	}, full))
	fdRef := u.AddObject(Dict{
		"Type":        Name("FontDescriptor"),
		"FontName":    Name("TestMM"),
		"Flags":       int64(32),
		"FontBBox":    Array{int64(0), int64(0), int64(1000), int64(1000)},
		"ItalicAngle": int64(0),
		"Ascent":      int64(800),
		"Descent":     int64(-200),
		"CapHeight":   int64(700),
		"StemV":       int64(80),
		"FontFile":    ffRef,
	})
	fontRef := u.AddObject(Dict{
		"Type":           Name("Font"),
		"Subtype":        Name("MMType1"),
		"BaseFont":       Name("TestMM_250_750_"),
		"FirstChar":      int64(65),
		"LastChar":       int64(66),
		"Widths":         Array{int64(700), int64(600)},
		"FontDescriptor": fdRef,
	})
	if err := u.SetPageEntry(0, "Resources", Dict{"Font": Dict{"FMM": fontRef}}); err != nil {
		t.Fatal(err)
	}
	up, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	// Draw 'A' at font size 100 at PDF (10, 20): blended 500x400 glyph -> PDF x=[10..60], y=[20..60]
	// -> top-left image coords: x=[10..60], y=[40..80]!
	up.op("BT /FMM 100 Tf 10 20 Td (A) Tj ET")
	var mmBuf bytes.Buffer
	if _, err := u.WriteTo(&mmBuf); err != nil {
		t.Fatal(err)
	}
	img, err := NewReaderOrFail(t, mmBuf.Bytes()).RenderPage(0, RenderOpts{DPI: 72, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPage MMType1: %v", err)
	}
	// Inside blended 50x40 box (35, 60) -> black; past master0 (20px) at (45, 60) -> ALSO black (proving blend ran!);
	// past blended 50px width at (75, 60) -> white!
	rIn, _, _, _ := img.At(45, 60).RGBA()
	rOut, _, _, _ := img.At(75, 60).RGBA()
	if rIn>>8 > 30 {
		t.Errorf("MMType1 rendered pixel (45,60) = %d, want black (blended width 50px)", rIn>>8)
	}
	if rOut>>8 < 245 {
		t.Errorf("MMType1 rendered pixel (75,60) = %d, want white (outside blended width)", rOut>>8)
	}

	// Also verify a 4-master 2-axis blend (WeightVector [0.1 0.2 0.3 0.4]) using OtherSubr 15 (2-value blend):
	// Master 0 = (100, 50); deltas for x = (+100, +200, +300); deltas for y = (+50, +100, +200)
	// Expected: x = 100 + 100*0.2 + 200*0.3 + 300*0.4 = 100 + 20 + 60 + 120 = 300
	//           y =  50 +  50*0.2 + 100*0.3 + 200*0.4 =  50 + 10 + 30 +  80 = 170
	glyph4M := t1Ops(
		0, 500, byte(13),
		0, 0, byte(21),
		100, 50, 100, 200, 300, 50, 100, 200, 8, 15, byte(12), byte(16),
		byte(12), byte(17), byte(6), // hlineto 300
		byte(12), byte(17), byte(7), // vlineto 170
		-300, byte(6),
		byte(9), byte(14),
	)
	h4, e4, t4 := makeMMFont("[0.1 0.2 0.3 0.4]", map[string][]byte{"A": glyph4M})
	t1_4, err := parseType1Outlines(append(append(append([]byte(nil), h4...), e4...), t4...), len(h4), len(e4))
	if err != nil {
		t.Fatalf("parseType1Outlines 4-master: %v", err)
	}
	o4 := t1_4.outline(t1_4.nameToGID["A"])
	if o4 == nil || len(o4.contours) != 1 {
		t.Fatalf("expected 1 contour for 4-master glyph")
	}
	var mx4, my4 float64
	for _, pt := range o4.contours[0].pts {
		if pt.x > mx4 {
			mx4 = pt.x
		}
		if pt.y > my4 {
			my4 = pt.y
		}
	}
	if math.Abs(mx4-300) > 0.5 || math.Abs(my4-170) > 0.5 {
		t.Errorf("4-master MM glyph bbox = (%.1f, %.1f), want (300, 170)", mx4, my4)
	}
}
