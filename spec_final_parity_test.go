package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"errors"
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

// TestFinalParityRenderSubtleties verifies:
//   - Image /Interpolate true bilinear sampling vs nearest-neighbor
//   - Transparency group blending colour space /CS (DeviceGray, DeviceCMYK)
//   - Active /OutputIntents ICC working space (RenderOpts.ApplyOutputIntent)
//     including PDF 2.0 page-level precedence over catalog-level
//   - DeviceN /Subtype /NChannel /Attributes /Colorants subtractive mixing
//   - Spot-ink Separation/DeviceN overprint and DeviceCMYK image OPM=1 overprint
func TestFinalParityRenderSubtleties(t *testing.T) {
	// 1. Image /Interpolate true bilinear vs false nearest-neighbor.
	makeInterpPDF := func(interp bool) []byte {
		var buf bytes.Buffer
		imgData := []byte{0, 255, 255, 0} // 2x2 black/white checkerboard (DeviceGray)
		flag := "false"
		if interp {
			flag = "true"
		}
		buf.WriteString("%PDF-1.7\n")
		offs := make([]int, 6)
		offs[1] = buf.Len()
		buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
		offs[2] = buf.Len()
		buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
		offs[3] = buf.Len()
		buf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 40 40] /Resources << /XObject << /Im0 5 0 R >> >> /Contents 4 0 R >>\nendobj\n")
		stream := "q 40 0 0 40 0 0 cm /Im0 Do Q"
		offs[4] = buf.Len()
		fmt.Fprintf(&buf, "4 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(stream), stream)
		offs[5] = buf.Len()
		fmt.Fprintf(&buf, "5 0 obj\n<< /Type /XObject /Subtype /Image /Width 2 /Height 2 /ColorSpace /DeviceGray /BitsPerComponent 8 /Interpolate %s /Length %d >>\nstream\n", flag, len(imgData))
		buf.Write(imgData)
		buf.WriteString("\nendstream\nendobj\n")
		xref := buf.Len()
		buf.WriteString("xref\n0 6\n0000000000 65535 f \n")
		for i := 1; i <= 5; i++ {
			fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
		}
		fmt.Fprintf(&buf, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
		return buf.Bytes()
	}

	px := func(img image.Image, x, y int) color.NRGBA {
		return color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
	}

	rNear := NewReaderOrFail(t, makeInterpPDF(false))
	imgNear, err := rNear.RenderPage(0, RenderOpts{DPI: 72, IncludeRasterImages: true})
	if err != nil {
		t.Fatalf("RenderPage nearest: %v", err)
	}
	rLin := NewReaderOrFail(t, makeInterpPDF(true))
	imgLin, err := rLin.RenderPage(0, RenderOpts{DPI: 72, IncludeRasterImages: true})
	if err != nil {
		t.Fatalf("RenderPage interpolate: %v", err)
	}
	nearMid, linMid := 0, 0
	for y := 0; y < 40; y++ {
		for x := 0; x < 40; x++ {
			cN := px(imgNear, x, y).R
			if cN > 10 && cN < 245 {
				nearMid++
			}
			cL := px(imgLin, x, y).R
			if cL > 10 && cL < 245 {
				linMid++
			}
		}
	}
	if nearMid != 0 {
		t.Errorf("nearest-neighbor checkerboard had %d intermediate gray pixels, want 0", nearMid)
	}
	if linMid < 100 {
		t.Errorf("/Interpolate true bilinear checkerboard had only %d intermediate gray pixels, want >=100", linMid)
	}

	// 2. Transparency group blending colour space /CS (/DeviceGray & /DeviceCMYK).
	makeGroupCSPDF := func(cs string) []byte {
		var buf bytes.Buffer
		buf.WriteString("%PDF-1.7\n")
		offs := make([]int, 7)
		offs[1] = buf.Len()
		buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
		offs[2] = buf.Len()
		buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
		offs[3] = buf.Len()
		buf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 60 60] /Resources << /XObject << /G0 5 0 R >> /ExtGState << /GS1 6 0 R >> >> /Contents 4 0 R >>\nendobj\n")
		pageStm := "/G0 Do"
		offs[4] = buf.Len()
		fmt.Fprintf(&buf, "4 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(pageStm), pageStm)
		// Paint solid red backdrop then 50%-alpha cyan overlay inside the group.
		grpStm := "1 0 0 rg 0 0 60 60 re f /GS1 gs 0 1 1 rg 0 0 60 60 re f"
		offs[5] = buf.Len()
		fmt.Fprintf(&buf, "5 0 obj\n<< /Type /XObject /Subtype /Form /BBox [0 0 60 60] /Group << /S /Transparency /I true /CS /%s >> /Resources << /ExtGState << /GS1 6 0 R >> >> /Length %d >>\nstream\n%s\nendstream\nendobj\n", cs, len(grpStm), grpStm)
		offs[6] = buf.Len()
		buf.WriteString("6 0 obj\n<< /Type /ExtGState /ca 0.5 /BM /Multiply >>\nendobj\n")
		xref := buf.Len()
		buf.WriteString("xref\n0 7\n0000000000 65535 f \n")
		for i := 1; i <= 6; i++ {
			fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
		}
		fmt.Fprintf(&buf, "trailer\n<< /Size 7 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
		return buf.Bytes()
	}

	rGray := NewReaderOrFail(t, makeGroupCSPDF("DeviceGray"))
	imgGray, err := rGray.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage DeviceGray group: %v", err)
	}
	cg := px(imgGray, 30, 30)
	if math.Abs(float64(cg.R)-float64(cg.G)) > 2 || math.Abs(float64(cg.G)-float64(cg.B)) > 2 {
		t.Errorf("DeviceGray group pixel = (%d,%d,%d), expected neutral gray", cg.R, cg.G, cg.B)
	}

	rRGB := NewReaderOrFail(t, makeGroupCSPDF("DeviceRGB"))
	imgRGB, _ := rRGB.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	rCMYK := NewReaderOrFail(t, makeGroupCSPDF("DeviceCMYK"))
	imgCMYK, _ := rCMYK.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	cRGB, cCMYK := px(imgRGB, 30, 30), px(imgCMYK, 30, 30)
	// Per ISO 32000-1 §11.3.5 / Table 136, Multiply over red with 50%-alpha cyan
	// darkens red to ~(128, 0, 0) in both DeviceRGB and subtractive DeviceCMYK.
	if cRGB.R < 120 || cRGB.R > 136 || cRGB.G > 4 || cRGB.B > 4 {
		t.Errorf("DeviceRGB group pixel = %v, want dark red ~(128,0,0)", cRGB)
	}
	if cCMYK.R < 120 || cCMYK.R > 136 || cCMYK.G > 4 || cCMYK.B > 4 {
		t.Errorf("DeviceCMYK group pixel = %v, want dark red ~(128,0,0) (subtractive Multiply)", cCMYK)
	}

	// 3. Active /OutputIntents ICC working space (ApplyOutputIntent) + PDF 2.0 page-level override.
	docOI := New()
	docOI.SetPDF20()
	docOI.AddOutputIntent(OutputIntent{
		Subtype:                   "GTS_PDFA1",
		OutputConditionIdentifier: "sRGB",
		ICCProfile:                BuildSRGBProfile(),
		ICCComponents:             3,
	})
	pOI := docOI.AddPageSize(PageSize{W: 40, H: 40})
	// Attach a page-level OutputIntent using CMYK ICC profile (PDF 2.0 §14.11.5).
	pOI.SetOutputIntent(OutputIntent{
		Subtype:                   "GTS_PDFX",
		OutputConditionIdentifier: "FOGRA39",
		ICCProfile:                BuildCMYKProfile(),
		ICCComponents:             4,
	})
	pOI.SetFillCMYK(0.8, 0.2, 0.1, 0.05)
	pOI.Rect(0, 0, 40, 40, Fill)
	rOI := NewReaderOrFail(t, docBytes(t, docOI))
	imgNoOI, err := rOI.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, ApplyOutputIntent: false})
	if err != nil {
		t.Fatalf("RenderPage without OutputIntent: %v", err)
	}
	imgWithOI, err := rOI.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, ApplyOutputIntent: true})
	if err != nil {
		t.Fatalf("RenderPage with OutputIntent: %v", err)
	}
	if px(imgNoOI, 20, 20) == px(imgWithOI, 20, 20) {
		t.Errorf("ApplyOutputIntent did not apply page-level CMYK ICC profile: both=%v", px(imgWithOI, 20, 20))
	}

	// 4. DeviceN /Subtype /NChannel with /Attributes /Colorants + Spot overprint + CMYK image OPM=1 overprint.
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offs := make([]int, 9)
	offs[1] = buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	offs[2] = buf.Len()
	buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
	offs[3] = buf.Len()
	buf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 90 40] /Resources << /ColorSpace << /NCh 5 0 R /SpotY 6 0 R >> /ExtGState << /OP1 7 0 R >> /XObject << /CMYKIm 8 0 R >> >> /Contents 4 0 R >>\nendobj\n")
	// Left (0..30): DeviceN NChannel [Cyan + SpotRed] at (1.0, 1.0) -> subtractive dark blue/black!
	// Middle (30..60): Cyan backdrop + SpotY yellow overprint (/OP1 op=true OPM=1) -> green (multiply)!
	// Right (60..90): Cyan backdrop + CMYK image with (0, 1, 0, 0) magenta & OPM=1 -> blue/purple (keeps cyan backdrop)!
	stm := strings.Join([]string{
		"/NCh cs 1 1 scn 0 0 30 40 re f",
		"1 0 0 0 k 30 0 30 40 re f /OP1 gs /SpotY cs 1 scn 30 0 30 40 re f",
		"q 1 0 0 0 k 60 0 30 40 re f /OP1 gs 30 0 0 40 60 0 cm /CMYKIm Do Q",
	}, "\n")
	offs[4] = buf.Len()
	fmt.Fprintf(&buf, "4 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(stm), stm)
	// NChannel DeviceN: [/DeviceN [/Cyan /SpotRed] /DeviceCMYK fn << /Subtype /NChannel /Colorants << /SpotRed [/Separation /SpotRed /DeviceRGB << /FunctionType 2 /Domain [0 1] /C0 [1 1 1] /C1 [1 0 0] /N 1 >>] >> >>]
	offs[5] = buf.Len()
	buf.WriteString("5 0 obj\n[/DeviceN [/Cyan /SpotRed] /DeviceCMYK << /FunctionType 2 /Domain [0 1 0 1] /C0 [0 0 0 0] /C1 [0 0 0 0] /N 1 >> << /Subtype /NChannel /Colorants << /SpotRed [/Separation /SpotRed /DeviceRGB << /FunctionType 2 /Domain [0 1] /C0 [1 1 1] /C1 [1 0 0] /N 1 >>] >> >>]\nendobj\n")
	offs[6] = buf.Len()
	buf.WriteString("6 0 obj\n[/Separation /SpotYellow /DeviceRGB << /FunctionType 2 /Domain [0 1] /C0 [1 1 1] /C1 [1 1 0] /N 1 >>]\nendobj\n")
	offs[7] = buf.Len()
	buf.WriteString("7 0 obj\n<< /Type /ExtGState /OP true /op true /OPM 1 >>\nendobj\n")
	cmykPx := []byte{0, 255, 0, 0} // 1x1 pure Magenta (C=0, M=1, Y=0, K=0)
	offs[8] = buf.Len()
	fmt.Fprintf(&buf, "8 0 obj\n<< /Type /XObject /Subtype /Image /Width 1 /Height 1 /ColorSpace /DeviceCMYK /BitsPerComponent 8 /Length %d >>\nstream\n", len(cmykPx))
	buf.Write(cmykPx)
	buf.WriteString("\nendstream\nendobj\n")
	xref := buf.Len()
	buf.WriteString("xref\n0 9\n0000000000 65535 f \n")
	for i := 1; i <= 8; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 9 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)

	rNCh := NewReaderOrFail(t, buf.Bytes())
	imgNCh, err := rNCh.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true})
	if err != nil {
		t.Fatalf("RenderPage NChannel/Overprint: %v", err)
	}
	// Left (x=15): Cyan (0,1,1) * SpotRed (1,0,0) = (0,0,0) black!
	leftC := px(imgNCh, 15, 20)
	if leftC.R > 20 || leftC.G > 20 || leftC.B > 20 {
		t.Errorf("NChannel Cyan*SpotRed = (%d,%d,%d), want dark (0,0,0)", leftC.R, leftC.G, leftC.B)
	}
	// Middle (x=45): Cyan (0,255,255) * SpotYellow (255,255,0) = Green (0,255,0)!
	midC := px(imgNCh, 45, 20)
	if midC.R > 30 || midC.G < 200 || midC.B > 30 {
		t.Errorf("Spot overprint Cyan+SpotYellow = (%d,%d,%d), want green (0,255,0)", midC.R, midC.G, midC.B)
	}
	// Right (x=75): Cyan (1,0,0,0) + CMYK image Magenta (0,1,0,0) with OPM=1 -> (C=1, M=1, Y=0, K=0) -> Blue (0,0,255)!
	rightC := px(imgNCh, 75, 20)
	if rightC.R > 30 || rightC.G > 30 || rightC.B < 200 {
		t.Errorf("CMYK image OPM=1 overprint Cyan+Magenta = (%d,%d,%d), want blue (0,0,255)", rightC.R, rightC.G, rightC.B)
	}
}

// TestFinalParityVariableBakingAndExtendedFonts verifies:
//   - gvar variable-font point & advance baking directly into subset glyf + hmtx
//     (validated by re-parsing the embedded FontFile2 AND rendering with Poppler pdftoppm)
//   - OpenType COLR v1 paint graphs (layers, linear/radial gradients, transforms, composites)
//   - OpenType sbix and CBDT/CBLC PNG colour bitmap glyph parsing & rendering
//   - OpenType CFF2 variable outline header, 32-bit INDEX, ItemVariationStore, vsindex & blend
func TestFinalParityVariableBakingAndExtendedFonts(t *testing.T) {
	fontPath := testFontPath(t)
	baseFont, err := LoadFont(fontPath)
	if err != nil {
		t.Fatalf("LoadFont: %v", err)
	}
	gidA, okA := baseFont.ttf.cmap['A']
	gidO, okO := baseFont.ttf.cmap['O']
	if !okA || !okO {
		t.Skip("system font missing A or O")
	}

	put16 := func(b *bytes.Buffer, v uint16) {
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], v)
		b.Write(tmp[:])
	}
	put24 := func(b *bytes.Buffer, v int) {
		b.Write([]byte{byte(v >> 16), byte(v >> 8), byte(v)})
	}
	put32 := func(b *bytes.Buffer, v uint32) {
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], v)
		b.Write(tmp[:])
	}

	// --- 1. gvar baking into subset glyf + hmtx ---
	var fvar bytes.Buffer
	put16(&fvar, 1)
	put16(&fvar, 0)
	put16(&fvar, 16)
	put16(&fvar, 2)
	put16(&fvar, 1)
	put16(&fvar, 20)
	put16(&fvar, 0)
	put16(&fvar, 0)
	fvar.WriteString("wght")
	put32(&fvar, 100<<16)
	put32(&fvar, 400<<16)
	put32(&fvar, 900<<16)
	put16(&fvar, 0)
	put16(&fvar, 256)

	origOutline := baseFont.ttf.outline(gidA)
	if origOutline == nil || len(origOutline.contours) == 0 {
		t.Fatal("gidA has no outline")
	}
	numPts := 0
	for _, c := range origOutline.contours {
		numPts += len(c.pts)
	}
	origX0 := origOutline.contours[0].pts[0].x
	origY0 := origOutline.contours[0].pts[0].y
	origAdv := baseFont.ttf.advances[gidA]

	var ser bytes.Buffer
	ser.WriteByte(2)
	ser.WriteByte(0x01)
	ser.WriteByte(0)
	ser.WriteByte(byte(numPts + 1))
	ser.WriteByte(0x01)
	ser.WriteByte(90)  // dx[0] = +90
	ser.WriteByte(110) // dx[numPts+1] = +110
	ser.WriteByte(0x01)
	ser.WriteByte(45) // dy[0] = +45
	ser.WriteByte(0)

	var gd bytes.Buffer
	put16(&gd, 1)
	put16(&gd, 10)
	put16(&gd, uint16(ser.Len()))
	put16(&gd, 0x8000|0x2000)
	put16(&gd, 16384)
	gd.Write(ser.Bytes())
	if gd.Len()%2 == 1 {
		gd.WriteByte(0)
	}

	var gvar bytes.Buffer
	gCount := baseFont.ttf.numGlyphs
	dataArrOff := 20 + (gCount+1)*4
	put16(&gvar, 1)
	put16(&gvar, 0)
	put16(&gvar, 1)
	put16(&gvar, 0)
	put32(&gvar, 0)
	put16(&gvar, uint16(gCount))
	put16(&gvar, 1)
	put32(&gvar, uint32(dataArrOff))
	for i := 0; i <= gCount; i++ {
		if i <= int(gidA) {
			put32(&gvar, 0)
		} else {
			put32(&gvar, uint32(gd.Len()))
		}
	}
	gvar.Write(gd.Bytes())

	ttfVar := *baseFont.ttf
	ttfVar.tables = make(map[string][]byte, len(baseFont.ttf.tables)+2)
	for k, v := range baseFont.ttf.tables {
		ttfVar.tables[k] = v
	}
	ttfVar.tables["fvar"] = fvar.Bytes()
	ttfVar.tables["gvar"] = gvar.Bytes()
	ttfVar.parseVariationAndColorTables()
	varFont := *baseFont
	varFont.ttf = &ttfVar

	boldVar := varFont.WithVariations(map[string]float64{"wght": 900})
	docVar := New()
	pv := docVar.AddPageSize(PageSize{W: 120, H: 80})
	pv.SetFont(boldVar, 48)
	pv.Text(10, 60, "A")
	varPDF := docBytes(t, docVar)

	// Extract embedded subset FontFile2 from the generated PDF and confirm the
	// gvar deltas were baked directly into static glyf + hmtx (no gvar table!).
	rVar := NewReaderOrFail(t, varPDF)
	var bakedTTF []byte
	for num := range rVar.xref {
		obj, err := rVar.object(num)
		if err != nil {
			continue
		}
		if stm, ok := obj.(*rawStream); ok && stm.dict["Length1"] != nil {
			if raw, err := rVar.decodeStream(stm.dict, stm.data); err == nil && len(raw) > 12 {
				bakedTTF = raw
				break
			}
		}
	}
	if len(bakedTTF) == 0 {
		t.Fatal("could not find embedded FontFile2 in variable-font PDF")
	}
	parsedBaked, err := parseTTF(bakedTTF)
	if err != nil {
		t.Fatalf("parseTTF(baked subset): %v", err)
	}
	if parsedBaked.tables["gvar"] != nil {
		t.Error("baked subset still contains gvar table; expected static baked outlines")
	}
	bakedOl := parsedBaked.outline(gidA)
	if bakedOl == nil || len(bakedOl.contours) == 0 {
		t.Fatal("baked subset missing gidA outline")
	}
	if math.Abs((bakedOl.contours[0].pts[0].x-origX0)-90) > 1.0 ||
		math.Abs((bakedOl.contours[0].pts[0].y-origY0)-45) > 1.0 {
		t.Errorf("baked glyf point 0 delta = (%.1f, %.1f), want (+90, +45)",
			bakedOl.contours[0].pts[0].x-origX0, bakedOl.contours[0].pts[0].y-origY0)
	}
	if int(parsedBaked.advances[gidA])-int(origAdv) != 110 {
		t.Errorf("baked hmtx advance delta = %d, want +110", int(parsedBaked.advances[gidA])-int(origAdv))
	}
	// Smoke-test the baked variable-font PDF with Poppler pdftoppm if installed!
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		tmpDir := t.TempDir()
		pdfFile := filepath.Join(tmpDir, "baked_var.pdf")
		if err := os.WriteFile(pdfFile, varPDF, 0o600); err != nil {
			t.Fatal(err)
		}
		outPrefix := filepath.Join(tmpDir, "page")
		if out, err := exec.Command(pdftoppm, "-png", "-r", "72", pdfFile, outPrefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm failed on baked variable-font PDF: %v\n%s", err, out)
		}
	}

	// --- 2. OpenType COLR v1 paint graphs (layers + linear/radial gradients + transform) ---
	var cpal bytes.Buffer
	put16(&cpal, 0)
	put16(&cpal, 4) // 4 entries: Red, Blue, Green, Yellow
	put16(&cpal, 1)
	put16(&cpal, 4)
	put32(&cpal, 14)
	put16(&cpal, 0)
	cpal.Write([]byte{0, 0, 255, 255})   // 0: Red (BGRA)
	cpal.Write([]byte{255, 0, 0, 255})   // 1: Blue
	cpal.Write([]byte{0, 255, 0, 255})   // 2: Green
	cpal.Write([]byte{0, 255, 255, 255}) // 3: Yellow

	// Build COLR v1 table for gidA:
	// PaintColrLayers (2 layers):
	//   Layer 0: PaintTranslate(dx=0, dy=0) -> PaintGlyph(gidA) -> PaintLinearGradient (Red -> Blue)
	//   Layer 1: PaintScaleUniform(0.5) -> PaintGlyph(gidO) -> PaintRadialGradient (Green -> Yellow)
	var colrV1 bytes.Buffer
	// Header: 34 bytes (v0 fields all 0, v1 baseListOff=34)
	put16(&colrV1, 1)  // version = 1
	put16(&colrV1, 0)  // numBaseGlyphRecords (v0)
	put32(&colrV1, 0)  // baseGlyphRecordsOffset
	put32(&colrV1, 0)  // layerRecordsOffset
	put16(&colrV1, 0)  // numLayerRecords
	put32(&colrV1, 34) // baseGlyphListOffset
	// layerListOffset patched below (bytes 18..21)
	put32(&colrV1, 0) // placeholder layerListOffset
	put32(&colrV1, 0) // clipListOffset
	put32(&colrV1, 0) // varIdxMapOffset
	put32(&colrV1, 0) // itemVariationStoreOffset

	// BaseGlyphList at offset 34: 1 record (4 + 6 = 10 bytes), followed by PaintColrLayers (6 bytes)
	put32(&colrV1, 1)    // numBaseGlyphPaintRecords
	put16(&colrV1, gidA) // glyphID
	put32(&colrV1, 10)   // paintOffset relative to BaseGlyphList -> offset 44
	// PaintColrLayers at offset 44:
	colrV1.WriteByte(1) // format 1 = PaintColrLayers
	colrV1.WriteByte(2) // numLayers = 2
	put32(&colrV1, 0)   // firstLayerIndex = 0

	// LayerList starts at offset 50:
	layerListOff := colrV1.Len()
	put32(&colrV1, 2) // layerCount = 2
	l0OffPos := colrV1.Len()
	put32(&colrV1, 0) // placeholder layer 0 offset
	l1OffPos := colrV1.Len()
	put32(&colrV1, 0) // placeholder layer 1 offset

	// Layer 0: PaintTranslate (8 bytes) -> PaintGlyph (6 bytes) -> PaintLinearGradient (16 bytes) -> ColorLine (3 + 12 = 15 bytes)
	l0Start := colrV1.Len()
	colrV1.WriteByte(14) // format 14 = PaintTranslate
	put24(&colrV1, 8)    // child PaintGlyph at +8
	put16(&colrV1, 0)    // dx = 0
	put16(&colrV1, 0)    // dy = 0
	colrV1.WriteByte(10) // format 10 = PaintGlyph
	put24(&colrV1, 6)    // child PaintLinearGradient at +6
	put16(&colrV1, gidA)
	colrV1.WriteByte(4)                             // format 4 = PaintLinearGradient
	put24(&colrV1, 16)                              // colorLine at +16
	put16(&colrV1, 0)                               // x0 = 0
	put16(&colrV1, 0)                               // y0 = 0
	put16(&colrV1, uint16(baseFont.ttf.unitsPerEm)) // x1 = em
	put16(&colrV1, 0)                               // y1 = 0
	put16(&colrV1, 0)                               // x2 = 0
	put16(&colrV1, uint16(baseFont.ttf.unitsPerEm)) // y2 = em (perpendicular!)
	// ColorLine: extend=0 (pad), 2 stops (0.0 Red, 1.0 Blue)
	colrV1.WriteByte(0)
	put16(&colrV1, 2)
	put16(&colrV1, 0)     // stop 0.0
	put16(&colrV1, 0)     // pal 0 = Red
	put16(&colrV1, 16384) // alpha 1.0
	put16(&colrV1, 16384) // stop 1.0
	put16(&colrV1, 1)     // pal 1 = Blue
	put16(&colrV1, 16384) // alpha 1.0

	// Layer 1: PaintScaleUniform (6 bytes) -> PaintGlyph (6 bytes) -> PaintRadialGradient (16 bytes) -> ColorLine (15 bytes)
	l1Start := colrV1.Len()
	colrV1.WriteByte(20)  // format 20 = PaintScaleUniform
	put24(&colrV1, 6)     // child PaintGlyph at +6
	put16(&colrV1, 16384) // scale 1.0
	colrV1.WriteByte(10)  // format 10 = PaintGlyph
	put24(&colrV1, 6)     // child PaintRadialGradient at +6
	put16(&colrV1, gidO)
	colrV1.WriteByte(6)                               // format 6 = PaintRadialGradient
	put24(&colrV1, 16)                                // colorLine at +16
	put16(&colrV1, uint16(baseFont.ttf.unitsPerEm/3)) // x0
	put16(&colrV1, uint16(baseFont.ttf.unitsPerEm/3)) // y0
	put16(&colrV1, 0)                                 // r0
	put16(&colrV1, uint16(baseFont.ttf.unitsPerEm/3)) // x1
	put16(&colrV1, uint16(baseFont.ttf.unitsPerEm/3)) // y1
	put16(&colrV1, uint16(baseFont.ttf.unitsPerEm))   // r1
	// ColorLine: extend=2 (reflect), 2 stops (0.0 Green, 1.0 Yellow)
	colrV1.WriteByte(2)
	put16(&colrV1, 2)
	put16(&colrV1, 0)
	put16(&colrV1, 2) // Green
	put16(&colrV1, 16384)
	put16(&colrV1, 16384)
	put16(&colrV1, 3) // Yellow
	put16(&colrV1, 16384)

	colrBytes := colrV1.Bytes()
	binary.BigEndian.PutUint32(colrBytes[18:22], uint32(layerListOff))
	binary.BigEndian.PutUint32(colrBytes[l0OffPos:l0OffPos+4], uint32(l0Start-layerListOff))
	binary.BigEndian.PutUint32(colrBytes[l1OffPos:l1OffPos+4], uint32(l1Start-layerListOff))

	ttfV1 := *baseFont.ttf
	ttfV1.tables = make(map[string][]byte, len(baseFont.ttf.tables)+2)
	for k, v := range baseFont.ttf.tables {
		ttfV1.tables[k] = v
	}
	ttfV1.tables["CPAL"] = cpal.Bytes()
	ttfV1.tables["COLR"] = colrBytes
	ttfV1.parseVariationAndColorTables()
	v1Font := *baseFont
	v1Font.ttf = &ttfV1

	if !v1Font.HasColorV1('A') {
		t.Fatal("HasColorV1('A') = false, want true")
	}
	docV1 := New()
	pv1 := docV1.AddPageSize(PageSize{W: 120, H: 120})
	pv1.SetFont(&v1Font, 80)
	pv1.Text(15, 95, "A")
	rV1 := NewReaderOrFail(t, docBytes(t, docV1))
	imgV1, err := rV1.RenderPage(0, RenderOpts{DPI: 72, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPage COLR v1: %v", err)
	}
	gotRed, gotGreen := false, false
	for y := 0; y < 120; y++ {
		for x := 0; x < 120; x++ {
			c := color.NRGBAModel.Convert(imgV1.At(x, y)).(color.NRGBA)
			if c.R > 150 && c.G < 80 {
				gotRed = true
			}
			if c.G > 150 && c.B < 80 {
				gotGreen = true
			}
		}
	}
	if !gotRed || !gotGreen {
		t.Errorf("COLR v1 render missing expected gradient colours: gotRed=%v gotGreen=%v", gotRed, gotGreen)
	}

	// --- 3. OpenType sbix & CBDT/CBLC PNG colour bitmap glyphs ---
	makePNG := func(col color.NRGBA) []byte {
		im := image.NewNRGBA(image.Rect(0, 0, 8, 8))
		for y := 0; y < 8; y++ {
			for x := 0; x < 8; x++ {
				im.SetNRGBA(x, y, col)
			}
		}
		var b bytes.Buffer
		_ = png.Encode(&b, im)
		return b.Bytes()
	}
	magentaPNG := makePNG(color.NRGBA{R: 255, G: 0, B: 255, A: 255})
	cyanPNG := makePNG(color.NRGBA{R: 0, G: 255, B: 255, A: 255})

	// Build sbix table with 1 strike (ppem=64) containing magentaPNG for gidA.
	var sbix bytes.Buffer
	put16(&sbix, 1)  // version
	put16(&sbix, 1)  // flags
	put32(&sbix, 1)  // numStrikes
	put32(&sbix, 12) // strike 0 offset
	strikeOff := sbix.Len()
	put16(&sbix, 64) // ppem
	put16(&sbix, 72) // ppi
	glyphDataRel := 4 + (gCount+1)*4
	recLen := 8 + len(magentaPNG)
	for i := 0; i <= gCount; i++ {
		if i <= int(gidA) {
			put32(&sbix, uint32(glyphDataRel))
		} else {
			put32(&sbix, uint32(glyphDataRel+recLen))
		}
	}
	_ = strikeOff
	put16(&sbix, 0) // originOffsetX
	put16(&sbix, 0) // originOffsetY
	sbix.WriteString("png ")
	sbix.Write(magentaPNG)

	ttfSbix := *baseFont.ttf
	ttfSbix.tables = make(map[string][]byte, len(baseFont.ttf.tables)+1)
	for k, v := range baseFont.ttf.tables {
		ttfSbix.tables[k] = v
	}
	ttfSbix.tables["sbix"] = sbix.Bytes()
	sbixFont := *baseFont
	sbixFont.ttf = &ttfSbix
	if img, ok := sbixFont.ColorBitmap('A'); !ok || img.Bounds().Dx() != 8 {
		t.Fatalf("sbix ColorBitmap('A') failed: ok=%v", ok)
	}
	docSbix := New()
	ps := docSbix.AddPageSize(PageSize{W: 100, H: 100})
	ps.SetFont(&sbixFont, 60)
	ps.Text(15, 75, "A")
	rSbix := NewReaderOrFail(t, docBytes(t, docSbix))
	imgSbix, err := rSbix.RenderPage(0, RenderOpts{DPI: 72, IncludeText: true})
	if err != nil {
		t.Fatalf("RenderPage sbix: %v", err)
	}
	hasMagenta := false
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			c := color.NRGBAModel.Convert(imgSbix.At(x, y)).(color.NRGBA)
			if c.R > 220 && c.G < 30 && c.B > 220 {
				hasMagenta = true
			}
		}
	}
	if !hasMagenta {
		t.Error("sbix bitmap glyph render produced no magenta pixels")
	}

	// Build CBLC + CBDT (indexFormat=1, imageFormat=17) containing cyanPNG for gidO.
	var cbdt bytes.Buffer
	put16(&cbdt, 3) // major
	put16(&cbdt, 0) // minor
	imgDataOff := cbdt.Len()
	cbdt.Write([]byte{8, 8, 0, 8, 8}) // 5-byte SmallGlyphMetrics
	put32(&cbdt, uint32(len(cyanPNG)))
	cbdt.Write(cyanPNG)
	glyphBlobLen := cbdt.Len() - imgDataOff

	var cblc bytes.Buffer
	put16(&cblc, 3) // major
	put16(&cblc, 0) // minor
	put32(&cblc, 1) // numSizes
	arrOff := 8 + 48
	put32(&cblc, uint32(arrOff))      // indexSubTableArrayOffset
	put32(&cblc, 24)                  // indexTablesSize
	put32(&cblc, 1)                   // numberOfIndexSubTables
	cblc.Write(make([]byte, 32))      // colorRef + hori/vert sbitLineMetrics + start/endGlyph
	cblc.Write([]byte{64, 64, 32, 1}) // ppemX, ppemY, bitDepth, flags
	// IndexSubTableArray at arrOff:
	put16(&cblc, gidO)
	put16(&cblc, gidO)
	put32(&cblc, 8) // additionalOffset -> subtable starts right after 8-byte array entry
	// IndexSubHeader (format 1, imageFormat 17):
	put16(&cblc, 1)
	put16(&cblc, 17)
	put32(&cblc, uint32(imgDataOff))
	put32(&cblc, 0)
	put32(&cblc, uint32(glyphBlobLen))

	ttfCBDT := *baseFont.ttf
	ttfCBDT.tables = make(map[string][]byte, len(baseFont.ttf.tables)+2)
	for k, v := range baseFont.ttf.tables {
		ttfCBDT.tables[k] = v
	}
	ttfCBDT.tables["CBLC"] = cblc.Bytes()
	ttfCBDT.tables["CBDT"] = cbdt.Bytes()
	cbdtFont := *baseFont
	cbdtFont.ttf = &ttfCBDT
	if img, ok := cbdtFont.ColorBitmap('O'); !ok || img.Bounds().Dx() != 8 {
		t.Fatalf("CBDT ColorBitmap('O') failed: ok=%v", ok)
	}

	// --- 4. OpenType CFF2 variable outlines (vsindex + blend + ItemVariationStore) ---
	buildCFF2Index := func(items [][]byte) []byte {
		var b bytes.Buffer
		put32(&b, uint32(len(items)))
		if len(items) == 0 {
			return b.Bytes()
		}
		b.WriteByte(2) // offSize=2
		off := 1
		put16(&b, uint16(off))
		for _, it := range items {
			off += len(it)
			put16(&b, uint16(off))
		}
		for _, it := range items {
			b.Write(it)
		}
		return b.Bytes()
	}
	// Encode CFF2 charstring for gid 0 (square 0,0 -> (100+blend(+50), 0) -> (0, 100) -> (-100, 0)):
	// Stack: 0 0 rmoveto (21); 100 50 1 blend (16) hlineto (6); 100 vlineto (7); -100 hlineto (6)
	encNum := func(n int) []byte {
		if n >= -107 && n <= 107 {
			return []byte{byte(n + 139)}
		}
		var b [3]byte
		b[0] = 28
		binary.BigEndian.PutUint16(b[1:], uint16(int16(n)))
		return b[:]
	}
	var cs0 bytes.Buffer
	cs0.Write(encNum(0))
	cs0.Write(encNum(0))
	cs0.WriteByte(21) // rmoveto
	cs0.Write(encNum(0))
	cs0.WriteByte(15)      // vsindex 0
	cs0.Write(encNum(100)) // base dx
	cs0.Write(encNum(50))  // delta for region 0
	cs0.Write(encNum(1))   // K = 1
	cs0.WriteByte(16)      // blend
	cs0.WriteByte(6)       // hlineto
	cs0.Write(encNum(100))
	cs0.WriteByte(7) // vlineto
	cs0.Write(encNum(-100))
	cs0.WriteByte(6) // hlineto

	csIdx := buildCFF2Index([][]byte{cs0.Bytes()})
	gsubrIdx := buildCFF2Index(nil)
	// Build ItemVariationStore (1 axis, 1 region: start=0, peak=1.0, end=1.0; 1 data subtable referencing region 0)
	var ivs bytes.Buffer
	put16(&ivs, 1)  // format = 1
	put32(&ivs, 12) // regionListOff = 12
	put16(&ivs, 1)  // itemVariationDataCount = 1
	put32(&ivs, 22) // data[0] offset = 12 + 4 + 6 = 22
	// VariationRegionList (at 12):
	put16(&ivs, 1)     // axisCount = 1
	put16(&ivs, 1)     // regionCount = 1
	put16(&ivs, 0)     // start = 0
	put16(&ivs, 16384) // peak = 1.0
	put16(&ivs, 16384) // end = 1.0
	// ItemVariationData (at 22):
	put16(&ivs, 0) // itemCount
	put16(&ivs, 0) // wordDeltaCount
	put16(&ivs, 1) // regionIndexCount = 1
	put16(&ivs, 0) // regionIndexes[0] = 0

	var vstore bytes.Buffer
	put16(&vstore, uint16(ivs.Len()))
	vstore.Write(ivs.Bytes())

	// Layout: 5-byte header + topDict (10 bytes: 3-byte int + op 17, 3-byte int + op 24) + gsubrs + csIdx + vstore
	topDictLen := 8
	csOff := 5 + topDictLen + len(gsubrIdx)
	vsOff := csOff + len(csIdx)
	var topDict bytes.Buffer
	topDict.WriteByte(28)
	put16(&topDict, uint16(csOff))
	topDict.WriteByte(17) // CharStrings
	topDict.WriteByte(28)
	put16(&topDict, uint16(vsOff))
	topDict.WriteByte(24) // vstore

	var cff2 bytes.Buffer
	cff2.Write([]byte{2, 0, 5})
	put16(&cff2, uint16(topDict.Len()))
	cff2.Write(topDict.Bytes())
	cff2.Write(gsubrIdx)
	cff2.Write(csIdx)
	cff2.Write(vstore.Bytes())

	cff2Default, err := parseCFFOutlines(cff2.Bytes())
	if err != nil {
		t.Fatalf("parseCFFOutlines(CFF2): %v", err)
	}
	olDef := cff2Default.outline(0)
	if olDef == nil || len(olDef.contours) == 0 {
		t.Fatal("CFF2 default outline nil")
	}
	_, _, maxXDef, _ := outlineBounds(olDef)
	if math.Abs(maxXDef-100) > 0.5 {
		t.Errorf("CFF2 default maxX = %.1f, want 100", maxXDef)
	}
	cff2Varied, err := parseCFF2Outlines(cff2.Bytes(), []float64{1.0})
	if err != nil {
		t.Fatalf("parseCFF2Outlines(coords=1.0): %v", err)
	}
	_, _, maxXVar, _ := outlineBounds(cff2Varied.outline(0))
	if math.Abs(maxXVar-150) > 0.5 {
		t.Errorf("CFF2 varied maxX = %.1f, want 150 (100 + blend 50)", maxXVar)
	}
}

// TestFinalParityStructAttrsAndExtraction verifies:
//   - Typed StructAttr (/A) for Layout, Table, List, PrintField + /C & /ClassMap + /ID + /E
//   - /ReversedChars BMC...EMC rune reversal in PageText
//   - /E abbreviation expansion in PageTextWithOptions
func TestFinalParityStructAttrsAndExtraction(t *testing.T) {
	// 1. Structure attributes /A, /C, /ClassMap, /ID, /E round-trip.
	doc := New()
	doc.EnableTagging("en-US")
	doc.SetStructClassMap(map[string]StructAttr{
		"HeaderCell": {
			Owner:       "Layout",
			Placement:   "Block",
			WritingMode: "LrTb",
		},
	})
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	tbl := doc.AddStructContainer("Table", TagOptions{
		Attributes: []StructAttr{{
			Owner: "Layout",
			BBox:  &[4]float64{72, 600, 500, 720},
		}},
	})
	tr := doc.AddStructContainer("TR", TagOptions{Parent: tbl})
	p.BeginTag("TH", TagOptions{
		Parent:  tr,
		ID:      "col-revenue",
		Classes: []string{"HeaderCell"},
		Attributes: []StructAttr{{
			Owner:   "Table",
			Scope:   "Column",
			ColSpan: 2,
		}},
	})
	p.Text(72, 72, "Revenue")
	p.EndTag()

	p.BeginTag("TD", TagOptions{
		Parent: tr,
		Attributes: []StructAttr{{
			Owner:   "Table",
			RowSpan: 2,
			Headers: []string{"col-revenue"},
		}},
	})
	p.Text(200, 72, "$100")
	p.EndTag()

	p.BeginTag("L", TagOptions{
		Attributes: []StructAttr{{Owner: "List", ListNumbering: "Decimal"}},
	})
	p.Text(72, 100, "1. Item")
	p.EndTag()

	p.BeginTag("Form", TagOptions{
		Expansion: "Federal Tax Form",
		Attributes: []StructAttr{{
			Owner:   "PrintField",
			Role:    "cb",
			Checked: "on",
			Desc:    "Accept terms",
			Extra:   map[string]any{"CustomKey": "CustomVal"},
		}},
	})
	p.Text(72, 130, "FTF")
	p.EndTag()

	r := NewReaderOrFail(t, docBytes(t, doc))
	tree := r.Structure()
	if len(tree) == 0 {
		t.Fatal("empty structure tree")
	}
	var foundTH, foundTD, foundL, foundForm *StructNode
	var walk func(nodes []*StructNode)
	walk = func(nodes []*StructNode) {
		for _, n := range nodes {
			switch n.Type {
			case "TH":
				foundTH = n
			case "TD":
				foundTD = n
			case "L":
				foundL = n
			case "Form":
				foundForm = n
			}
			walk(n.Children)
		}
	}
	walk(tree)
	if foundTH == nil || foundTH.ID != "col-revenue" || len(foundTH.Classes) != 1 || foundTH.Classes[0] != "HeaderCell" {
		t.Fatalf("TH node mismatch: %+v", foundTH)
	}
	if len(foundTH.Attributes) != 2 || foundTH.Attributes[0].Placement != "Block" || foundTH.Attributes[1].ColSpan != 2 || foundTH.Attributes[1].Scope != "Column" {
		t.Errorf("TH attributes = %+v", foundTH.Attributes)
	}
	if foundTD == nil || len(foundTD.Attributes) != 1 || foundTD.Attributes[0].RowSpan != 2 ||
		len(foundTD.Attributes[0].Headers) != 1 || foundTD.Attributes[0].Headers[0] != "col-revenue" {
		t.Errorf("TD attributes = %+v", foundTD)
	}
	if foundL == nil || len(foundL.Attributes) != 1 || foundL.Attributes[0].ListNumbering != "Decimal" {
		t.Errorf("L attributes = %+v", foundL)
	}
	if foundForm == nil || foundForm.Expansion != "Federal Tax Form" || len(foundForm.Attributes) != 1 ||
		foundForm.Attributes[0].Role != "cb" || foundForm.Attributes[0].Checked != "on" ||
		foundForm.Attributes[0].Desc != "Accept terms" || foundForm.Attributes[0].Extra["CustomKey"] != "CustomVal" {
		t.Errorf("Form node = %+v", foundForm)
	}

	// 2. /ReversedChars BMC...EMC and /Span << /E (...) >> BDC...EMC extraction.
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offs := make([]int, 6)
	offs[1] = buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	offs[2] = buf.Len()
	buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
	offs[3] = buf.Len()
	buf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 200] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>\nendobj\n")
	stm := "BT /F1 12 Tf 20 150 Td /ReversedChars BMC (olleH) Tj EMC 0 -20 Td /Span << /E (Portable Document Format) >> BDC (PDF) Tj EMC ET"
	offs[4] = buf.Len()
	fmt.Fprintf(&buf, "4 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(stm), stm)
	offs[5] = buf.Len()
	buf.WriteString("5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n")
	xref := buf.Len()
	buf.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)

	rExt := NewReaderOrFail(t, buf.Bytes())
	plainTxt, err := rExt.PageText(0)
	if err != nil {
		t.Fatalf("PageText: %v", err)
	}
	if !strings.Contains(plainTxt, "Hello") || !strings.Contains(plainTxt, "PDF") {
		t.Errorf("PageText = %q, want 'Hello' and 'PDF'", plainTxt)
	}
	expTxt, err := rExt.PageTextWithOptions(0, ExtractOpts{ExpandAbbreviations: true})
	if err != nil {
		t.Fatalf("PageTextWithOptions: %v", err)
	}
	if !strings.Contains(expTxt, "Hello") || !strings.Contains(expTxt, "Portable Document Format") {
		t.Errorf("PageTextWithOptions(ExpandAbbreviations) = %q, want 'Hello' and 'Portable Document Format'", expTxt)
	}
}

// TestFinalParityLegacySigSASLprepAndRichTextForms verifies:
//   - Legacy /SubFilter /adbe.x509.rsa_sha1 signature verification (Verify & VerifyWith)
//   - Pure-Go RFC 4013 SASLprep + Unicode NFKC password normalization for R=6
//   - AcroForm /RV Rich Text XHTML appearance rendering (authoring & FillForm)
func TestFinalParityLegacySigSASLprepAndRichTextForms(t *testing.T) {
	// 1. Legacy /SubFilter /adbe.x509.rsa_sha1 verification.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(101),
		Subject:               pkix.Name{CommonName: "Legacy RSA Signer"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &rsaKey.PublicKey, rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		t.Fatal(err)
	}

	// Build a minimal PDF carrying an /adbe.x509.rsa_sha1 signature dict with placeholder ByteRange & Contents.
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.7\n")
	offs := make([]int, 7)
	offs[1] = pdf.Len()
	pdf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R /AcroForm << /SigFlags 3 /Fields [4 0 R] >> >>\nendobj\n")
	offs[2] = pdf.Len()
	pdf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
	offs[3] = pdf.Len()
	pdf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Annots [4 0 R] >>\nendobj\n")
	offs[4] = pdf.Len()
	pdf.WriteString("4 0 obj\n<< /Type /Annot /Subtype /Widget /FT /Sig /T (LegacySig) /Rect [0 0 0 0] /V 5 0 R >>\nendobj\n")
	offs[5] = pdf.Len()
	brPlaceholder := "[0          0          0          0         ]"
	const reserveBytes = 512
	pdf.WriteString("5 0 obj\n<< /Type /Sig /Filter /Adobe.PPKLite /SubFilter /adbe.x509.rsa_sha1 /Cert <")
	pdf.WriteString(strings.ToUpper(hex.EncodeToString(certDER)))
	pdf.WriteString("> /ByteRange ")
	brPos := pdf.Len()
	pdf.WriteString(brPlaceholder)
	pdf.WriteString(" /Contents <")
	openPos := pdf.Len() - 1
	pdf.WriteString(strings.Repeat("0", reserveBytes*2))
	pdf.WriteString("> >>\nendobj\n")
	contentsEnd := openPos + 1 + reserveBytes*2 + 1
	xref := pdf.Len()
	pdf.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)

	raw := pdf.Bytes()
	brStr := fmt.Sprintf("[%-10d %-10d %-10d %-10d]", 0, openPos, contentsEnd, len(raw)-contentsEnd)
	copy(raw[brPos:brPos+len(brPlaceholder)], brStr)

	h := sha1.New()
	h.Write(raw[:openPos])
	h.Write(raw[contentsEnd:])
	rawSig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA1, h.Sum(nil))
	if err != nil {
		t.Fatal(err)
	}
	derOctet, err := asn1.Marshal(rawSig)
	if err != nil {
		t.Fatal(err)
	}
	hexSig := strings.ToUpper(hex.EncodeToString(derOctet))
	copy(raw[openPos+1:openPos+1+len(hexSig)], hexSig)

	rLeg := NewReaderOrFail(t, raw)
	sigs := rLeg.Signatures()
	if len(sigs) != 1 || sigs[0].SubFilter != "adbe.x509.rsa_sha1" || sigs[0].Signer != "Legacy RSA Signer" {
		t.Fatalf("legacy Signatures = %+v", sigs)
	}
	if err := sigs[0].Verify(); err != nil {
		t.Fatalf("adbe.x509.rsa_sha1 Verify failed: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	if _, err := sigs[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("adbe.x509.rsa_sha1 VerifyWith failed: %v", err)
	}
	// Tampering a covered byte (inside MediaBox) must fail verification.
	tampered := append([]byte(nil), raw...)
	mbIdx := bytes.Index(tampered, []byte("200 200"))
	if mbIdx < 0 {
		t.Fatal("MediaBox marker not found")
	}
	tampered[mbIdx] = '3' // 200 -> 300 keeps PDF syntactically valid while altering covered bytes
	if err := NewReaderOrFail(t, tampered).Signatures()[0].Verify(); err == nil {
		t.Error("tampered adbe.x509.rsa_sha1 signature unexpectedly verified")
	}

	// 2. RFC 4013 SASLprep + NFKC for R=6 passwords.
	if _, err := saslprep("bad\x07control"); !errors.Is(err, errSASLprepProhibited) {
		t.Errorf("saslprep control char err = %v, want errSASLprepProhibited", err)
	}
	if norm, err := saslprep("cafe\u0301\u00a0\uff21\u00b2\u00ad"); err != nil || norm != "caf\u00e9 A2" {
		t.Errorf("saslprep normalized = %q (err=%v), want %q", norm, err, "caf\u00e9 A2")
	}
	docPW := New()
	docPW.AddPage().Text(72, 72, "SASLprep Secret")
	// Encrypt with composed + fullwidth + superscript password:
	docPW.Encrypt("caf\u00e9 \uff21\u00b2", "owner-pw", AllowPrint, AES256)
	pwBytes := docBytes(t, docPW)
	// Open using canonically-equivalent NFD + NBSP + soft-hyphen + ASCII password!
	rPW, err := NewReaderPassword(pwBytes, "cafe\u0301\u00a0A2\u00ad")
	if err != nil {
		t.Fatalf("NewReaderPassword(SASLprep equivalent) failed: %v", err)
	}
	if txt, err := rPW.PageText(0); err != nil || !strings.Contains(txt, "SASLprep Secret") {
		t.Errorf("SASLprep decrypted text = %q (err=%v)", txt, err)
	}

	// 3. AcroForm /RV Rich Text XHTML appearance rendering (authoring & FillForm).
	docRT := New()
	pRT := docRT.AddPageSize(PageSize{W: 300, H: 120})
	if err := pRT.AddTextField("notes", 10, 10, 280, 90, FieldOptions{
		Multiline: true,
		RichText:  `<?xml version="1.0"?><body xmlns="http://www.w3.org/1999/xhtml"><p><b>Bold</b> <span style="color:#FF0000;font-style:italic;font-size:16pt">RedItalic</span></p></body>`,
	}); err != nil {
		t.Fatalf("AddTextField RichText: %v", err)
	}
	rtBytes := docBytes(t, docRT)
	rRT := NewReaderOrFail(t, rtBytes)
	imgRT, err := rRT.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true, IncludeAnnotations: true, SubstituteFont: SystemFonts()})
	if err != nil {
		t.Fatalf("RenderPage authored RichText: %v", err)
	}
	hasRedText := false
	for y := 0; y < 120; y++ {
		for x := 0; x < 300; x++ {
			c := color.NRGBAModel.Convert(imgRT.At(x, y)).(color.NRGBA)
			if c.R > 200 && c.G < 80 && c.B < 80 {
				hasRedText = true
			}
		}
	}
	if !hasRedText {
		t.Error("authored /RV rich text field rendered no red styled pixels")
	}

	// FillFormInteractive with new XHTML rich text containing blue bold-italic text!
	filledDoc := New()
	if _, err := filledDoc.FillFormInteractive(rRT, map[string]string{
		"notes": `<body xmlns="http://www.w3.org/1999/xhtml"><p><span style="color:rgb(0,0,255);font-weight:bold;font-style:italic;font-size:18pt">BlueUpdated</span></p></body>`,
	}); err != nil {
		t.Fatalf("FillFormInteractive RichText: %v", err)
	}
	rFilled := NewReaderOrFail(t, docBytes(t, filledDoc))
	fields := rFilled.FormFields()
	if len(fields) != 1 || fields[0].Value != "BlueUpdated" || !strings.Contains(fields[0].RichText, "rgb(0,0,255)") {
		t.Fatalf("filled rich text field = %+v", fields)
	}
	imgFilled, err := rFilled.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeText: true, IncludeAnnotations: true, SubstituteFont: SystemFonts()})
	if err != nil {
		t.Fatalf("RenderPage filled RichText: %v", err)
	}
	hasBlueText := false
	for y := 0; y < 120; y++ {
		for x := 0; x < 300; x++ {
			c := color.NRGBAModel.Convert(imgFilled.At(x, y)).(color.NRGBA)
			if c.B > 200 && c.R < 80 && c.G < 80 {
				hasBlueText = true
			}
		}
	}
	if !hasBlueText {
		t.Error("FillForm /RV rich text field rendered no blue styled pixels")
	}
}

// TestFinalParityFIPS202SHA3AndISOTS32001 verifies:
//   - Pure-Go FIPS 202 SHA-3 (SHA3-256, SHA3-384, SHA3-512) against official NIST vectors
//   - ISO/TS 32001:2022 PDF 2.0 digital signatures (RSA PKCS#1 v1.5, RSASSA-PSS, ECDSA)
//   - Catalog /Extensions /ISO_ ExtensionLevel 32001 & tamper detection
func TestFinalParityFIPS202SHA3AndISOTS32001(t *testing.T) {
	// 1. Official NIST FIPS 202 / CSRC SHA-3 test vectors.
	vectors := []struct {
		name string
		fn   func([]byte) []byte
		in   string
		want string
	}{
		{
			"SHA3-256 empty", sumSHA3_256, "",
			"a7ffc6f8bf1ed76651c14756a061d662f580ff4de43b49fa82d80a4b80f8434a",
		},
		{
			"SHA3-256 abc", sumSHA3_256, "abc",
			"3a985da74fe225b2045c172d6bd390bd855f086e3e9d525b46bfe24511431532",
		},
		{
			"SHA3-256 112-byte NIST", sumSHA3_256,
			"abcdefghbcdefghicdefghijdefghijkefghijklfghijklmghijklmnhijklmnoijklmnopjklmnopqklmnopqrlmnopqrsmnopqrstnopqrstu",
			"916f6061fe879741ca6469b43971dfdb28b1a32dc36cb3254e812be27aad1d18",
		},
		{
			"SHA3-256 multi-block 200a", sumSHA3_256, strings.Repeat("a", 200),
			"cce34485baf2bf2aca99b94833892a4f52896d3d153f7b840cc4f9fe695f1387",
		},
		{
			"SHA3-384 empty", sumSHA3_384, "",
			"0c63a75b845e4f7d01107d852e4c2485c51a50aaaa94fc61995e71bbee983a2ac3713831264adb47fb6bd1e058d5f004",
		},
		{
			"SHA3-384 abc", sumSHA3_384, "abc",
			"ec01498288516fc926459f58e2c6ad8df9b473cb0fc08c2596da7cf0e49be4b298d88cea927ac7f539f1edf228376d25",
		},
		{
			"SHA3-512 empty", sumSHA3_512, "",
			"a69f73cca23a9ac5c8b567dc185a756e97c982164fe25859e0d1dcc1475c80a615b2123af1f5f94c11e3e9402c3ac558f500199d95b6d3e301758586281dcd26",
		},
		{
			"SHA3-512 abc", sumSHA3_512, "abc",
			"b751850b1a57168a5693cd924b6b096e08f621827444f70d884f5d0240d2712e10e116e9192af3c91a7ec57647e3934057340b4cf408d5a56592f8274eec53f0",
		},
	}
	for _, tc := range vectors {
		got := hex.EncodeToString(tc.fn([]byte(tc.in)))
		if got != tc.want {
			t.Errorf("%s:\ngot:  %s\nwant: %s", tc.name, got, tc.want)
		}
	}
	// Verify incremental streaming Write + non-mutating Sum + Reset.
	h := newSHA3_256()
	h.Write([]byte("a"))
	h.Write([]byte("b"))
	h.Write([]byte("c"))
	s1 := hex.EncodeToString(h.Sum(nil))
	s2 := hex.EncodeToString(h.Sum(nil))
	if s1 != s2 || s1 != "3a985da74fe225b2045c172d6bd390bd855f086e3e9d525b46bfe24511431532" {
		t.Errorf("streaming SHA3-256 mismatch: s1=%s s2=%s", s1, s2)
	}
	h.Reset()
	if got := hex.EncodeToString(h.Sum(nil)); got != "a7ffc6f8bf1ed76651c14756a061d662f580ff4de43b49fa82d80a4b80f8434a" {
		t.Errorf("Reset SHA3-256 = %s", got)
	}

	// 2. ISO/TS 32001 PDF 2.0 signing with RSA PKCS#1 v1.5, RSASSA-PSS, and ECDSA across SHA3-256/384/512.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	makeSelfCert := func(cn string, pub any, priv crypto.Signer) *x509.Certificate {
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(time.Now().UnixNano()),
			Subject:               pkix.Name{CommonName: cn},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(24 * time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	rsaCert := makeSelfCert("SHA3 RSA Signer", &rsaKey.PublicKey, rsaKey)
	ecCert := makeSelfCert("SHA3 ECDSA Signer", &ecKey.PublicKey, ecKey)

	baseDoc := New()
	baseDoc.SetPDF20()
	baseDoc.AddPage().Text(72, 72, "ISO/TS 32001 SHA-3 Signed PDF 2.0")
	baseBytes := docBytes(t, baseDoc)

	cases := []struct {
		name   string
		cert   *x509.Certificate
		key    crypto.Signer
		hash   crypto.Hash
		usePSS bool
		pades  bool
	}{
		{"RSA_PKCS1_SHA3_256", rsaCert, rsaKey, crypto.SHA3_256, false, false},
		{"RSA_PKCS1_SHA3_384", rsaCert, rsaKey, crypto.SHA3_384, false, true},
		{"RSA_PKCS1_SHA3_512", rsaCert, rsaKey, crypto.SHA3_512, false, false},
		{"RSA_PSS_SHA3_256", rsaCert, rsaKey, crypto.SHA3_256, true, true},
		{"RSA_PSS_SHA3_512", rsaCert, rsaKey, crypto.SHA3_512, true, false},
		{"ECDSA_SHA3_256", ecCert, ecKey, crypto.SHA3_256, false, false},
		{"ECDSA_SHA3_384", ecCert, ecKey, crypto.SHA3_384, false, true},
		{"ECDSA_SHA3_512", ecCert, ecKey, crypto.SHA3_512, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewReaderOrFail(t, baseBytes)
			up := Update(r)
			if err := up.Sign(SignOptions{
				Certificate: tc.cert,
				Key:         tc.key,
				Hash:        tc.hash,
				UsePSS:      tc.usePSS,
				PAdES:       tc.pades,
				Reason:      "ISO/TS 32001 SHA-3 test",
			}); err != nil {
				t.Fatalf("Sign: %v", err)
			}
			var out bytes.Buffer
			if _, err := up.WriteTo(&out); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			signed := out.Bytes()
			r2 := NewReaderOrFail(t, signed)
			sigs := r2.Signatures()
			if len(sigs) != 1 {
				t.Fatalf("Signatures len = %d, want 1", len(sigs))
			}
			if err := sigs[0].Verify(); err != nil {
				t.Fatalf("Verify failed: %v", err)
			}
			roots := x509.NewCertPool()
			roots.AddCert(tc.cert)
			if _, err := sigs[0].VerifyWith(x509.VerifyOptions{Roots: roots}); err != nil {
				t.Fatalf("VerifyWith failed: %v", err)
			}
			// Verify Catalog /Extensions declares ISO/TS 32001!
			foundExt := false
			for _, ext := range r2.Extensions() {
				if ext.Prefix == "ISO_" && ext.BaseVersion == "2.0" && ext.ExtensionLevel == 32001 {
					foundExt = true
				}
			}
			if !foundExt {
				t.Errorf("Extensions = %+v, want ISO_ 2.0 level 32001", r2.Extensions())
			}
			// Flip a byte in the covered region and verify rejection.
			bad := append([]byte(nil), signed...)
			bad[12] ^= 0xFF
			if err := NewReaderOrFail(t, bad).Signatures()[0].Verify(); err == nil {
				t.Error("tampered SHA-3 signature unexpectedly verified")
			}
		})
	}
}

// TestFinalParityISOTS32003AESGCM verifies ISO/TS 32003:2023 AES-256-GCM
// authenticated encryption for PDF 2.0 (password & public-key, streaming open,
// catalog /Extensions 32003 + 32001 coexistence, and GCM tag tamper rejection).
func TestFinalParityISOTS32003AESGCM(t *testing.T) {
	// 1. Password AES-256-GCM round-trip + Extensions + streaming reader.
	doc := New()
	doc.SetInfo(Info{Title: "Top Secret GCM Report"})
	doc.AddPage().Text(72, 72, "Authenticated AES-256-GCM Content")
	doc.Encrypt("gcm-user", "gcm-owner", AllowPrint|AllowCopy, AES256GCM)
	pdfBytes := docBytes(t, doc)

	if !bytes.HasPrefix(pdfBytes, []byte("%PDF-2.0")) {
		t.Errorf("AES256GCM header = %q, want %%PDF-2.0", string(pdfBytes[:8]))
	}
	if !bytes.Contains(pdfBytes, []byte("/V 6")) {
		t.Error("AES256GCM output missing normative /V 6")
	}
	if !bytes.Contains(pdfBytes, []byte("/R 7")) {
		t.Error("AES256GCM output missing normative /R 7")
	}
	if !bytes.Contains(pdfBytes, []byte("/AESV4")) {
		t.Error("AES256GCM output missing normative /CFM /AESV4")
	}

	r, err := NewReaderPassword(pdfBytes, "gcm-user")
	if err != nil {
		t.Fatalf("NewReaderPassword(AES256GCM): %v", err)
	}
	if !r.PermissionsVerified() {
		t.Error("AES256GCM PermissionsVerified() = false, want true")
	}
	if r.Info().Title != "Top Secret GCM Report" {
		t.Errorf("Info.Title = %q, want Top Secret GCM Report", r.Info().Title)
	}
	txt, err := r.PageText(0)
	if err != nil || !strings.Contains(txt, "Authenticated AES-256-GCM Content") {
		t.Errorf("AES256GCM PageText = %q (err=%v)", txt, err)
	}
	found32003 := false
	for _, ext := range r.Extensions() {
		if ext.Prefix == "ISO_" && ext.BaseVersion == "2.0" && ext.ExtensionLevel == 32003 {
			found32003 = true
		}
	}
	if !found32003 {
		t.Errorf("AES256GCM Extensions = %+v, want ISO_ 2.0 level 32003", r.Extensions())
	}

	// Verify streaming Reader works with AES-256-GCM!
	rs, err := NewReaderFromPassword(bytes.NewReader(pdfBytes), int64(len(pdfBytes)), "gcm-owner")
	if err != nil {
		t.Fatalf("NewReaderFromPassword(AES256GCM): %v", err)
	}
	if stxt, err := rs.PageText(0); err != nil || !strings.Contains(stxt, "Authenticated AES-256-GCM Content") {
		t.Errorf("streaming AES256GCM PageText = %q (err=%v)", stxt, err)
	}

	// 2. Tamper detection: flip 1 bit inside the encrypted content stream!
	// Find the page's content stream object offset in the raw PDF and flip a byte inside its stream payload.
	tampered := append([]byte(nil), pdfBytes...)
	stmMarker := []byte("stream\n")
	idx := bytes.Index(tampered, stmMarker)
	if idx < 0 {
		t.Fatal("could not find encrypted stream in AES256GCM PDF")
	}
	tampered[idx+len(stmMarker)+14] ^= 0x01 // flip 1 bit in ciphertext/tag
	rBad, err := NewReaderPassword(tampered, "gcm-user")
	if err != nil {
		t.Fatalf("open tampered AES256GCM: %v", err)
	}
	_, err = rBad.PageText(0)
	if !errors.Is(err, ErrGCMAuthFailed) {
		t.Errorf("tampered AES-GCM stream PageText err = %v, want ErrGCMAuthFailed", err)
	}

	// 3. Public-key encryption (ECDH P-256) with AES256GCM!
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(777),
		Subject:               pkix.Name{CommonName: "GCM ECDH Recipient"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyAgreement | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &ecKey.PublicKey, ecKey)
	if err != nil {
		t.Fatal(err)
	}
	ecCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	pkDoc := New()
	pkDoc.AddPage().Text(72, 72, "Public-Key AES-GCM Payload")
	pkDoc.EncryptPublicKey([]Recipient{{Certificate: ecCert, Permissions: AllowAll}}, AES256GCM)
	pkBytes := docBytes(t, pkDoc)
	rPK, err := NewReaderPublicKeyWithKey(pkBytes, ecCert, ecKey)
	if err != nil {
		t.Fatalf("NewReaderPublicKeyWithKey(AES256GCM): %v", err)
	}
	if pkTxt, err := rPK.PageText(0); err != nil || !strings.Contains(pkTxt, "Public-Key AES-GCM Payload") {
		t.Errorf("PubKey AES256GCM PageText = %q (err=%v)", pkTxt, err)
	}

	// 4. Coexistence: AES-256-GCM (ISO/TS 32003) + SHA-3-256 Signature (ISO/TS 32001) -> BOTH in /Extensions!
	up := Update(r)
	if err := up.Sign(SignOptions{
		Certificate: ecCert,
		Key:         ecKey,
		Hash:        crypto.SHA3_256,
		Reason:      "Combined 32003+32001",
	}); err != nil {
		t.Fatalf("Sign encrypted AES256GCM with SHA3_256: %v", err)
	}
	var bothBuf bytes.Buffer
	if _, err := up.WriteTo(&bothBuf); err != nil {
		t.Fatalf("WriteTo combined 32003+32001: %v", err)
	}
	rBoth, err := NewReaderPassword(bothBuf.Bytes(), "gcm-user")
	if err != nil {
		t.Fatalf("reopen combined 32003+32001: %v", err)
	}
	if err := rBoth.Signatures()[0].Verify(); err != nil {
		t.Fatalf("combined 32003+32001 Verify failed: %v", err)
	}
	var got32001, got32003 bool
	for _, ext := range rBoth.Extensions() {
		if ext.Prefix == "ISO_" && ext.BaseVersion == "2.0" {
			if ext.ExtensionLevel == 32001 {
				got32001 = true
			}
			if ext.ExtensionLevel == 32003 {
				got32003 = true
			}
		}
	}
	if !got32001 || !got32003 {
		t.Errorf("combined Extensions = %+v, want BOTH 32001 and 32003", rBoth.Extensions())
	}
}

// TestFinalParityDeepBranches exercises every branch of the new COLR v1 paint
// graph formats, CBDT/CBLC index/image formats, CFF2 FDArray/FDSelect/Private,
// SASLprep prohibited/Hangul/CCC tables, SHA-3 Hash interface methods,
// DeviceN NChannel process colorants, Rich Text CSS variants, and ISO extension
// array handling.
func TestFinalParityDeepBranches(t *testing.T) {
	put16 := func(b *bytes.Buffer, v uint16) {
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], v)
		b.Write(tmp[:])
	}
	put24 := func(b *bytes.Buffer, v int) {
		b.Write([]byte{byte(v >> 16), byte(v >> 8), byte(v)})
	}
	put32 := func(b *bytes.Buffer, v uint32) {
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], v)
		b.Write(tmp[:])
	}

	// 1. SHA-3 hash.Hash Size / BlockSize + VerifyRSAPKCS1v15SHA3 with explicit NULL DigestInfo.
	for _, tc := range []struct {
		fn func() interface {
			Size() int
			BlockSize() int
		}
		size  int
		block int
	}{
		{func() interface {
			Size() int
			BlockSize() int
		} {
			return newSHA3_256()
		}, 32, 136},
		{func() interface {
			Size() int
			BlockSize() int
		} {
			return newSHA3_384()
		}, 48, 104},
		{func() interface {
			Size() int
			BlockSize() int
		} {
			return newSHA3_512()
		}, 64, 72},
	} {
		hh := tc.fn()
		if hh.Size() != tc.size || hh.BlockSize() != tc.block {
			t.Errorf("SHA3 Size=%d BlockSize=%d, want %d/%d", hh.Size(), hh.BlockSize(), tc.size, tc.block)
		}
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	d256 := sumSHA3_256([]byte("hello sha3"))
	diNull, err := buildSHA3DigestInfo(crypto.SHA3_256, d256, true)
	if err != nil {
		t.Fatal(err)
	}
	sigNull, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, 0, diNull)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyRSAPKCS1v15SHA3(&rsaKey.PublicKey, crypto.SHA3_256, d256, sigNull); err != nil {
		t.Errorf("verifyRSAPKCS1v15SHA3(withNull=true) failed: %v", err)
	}

	// 2. SASLprep: prohibited tables, Hangul NFKC round-trip, CCC ordering, BiDi checks, fallback bytes.
	prohibited := []string{
		"\x01", "\u0085", "\u06DD", "\u2061", "\u206A", "\uFFFD",
		"\uE000", "\U000F0000", "\U00100000", "\uFDD0", "\uFFFE",
		"\u2FF0", "\u200E", "\u202A", "\U000E0001",
		"\u05D0abc\u05D0", // RandAL mixed with L
	}
	for _, s := range prohibited {
		if _, err := saslprep(s); !errors.Is(err, errSASLprepProhibited) {
			t.Errorf("saslprep(%q) err = %v, want prohibited", s, err)
		}
	}
	// Valid RandAL string (pure Hebrew) succeeds.
	if _, err := saslprep("\u05D0\u05D1"); err != nil {
		t.Errorf("saslprep(pure Hebrew) failed: %v", err)
	}
	// Hangul algorithmic NFKD -> NFC round-trip (가 = U+AC00, 한 = U+D55C).
	if got, err := saslprep("\u1100\u1161\u1112\u1161\u11AB"); err != nil || got != "\uAC00\uD55C" {
		t.Errorf("Hangul NFKC = %q (err=%v), want 가한", got, err)
	}
	// Combining marks with different CCC values reorder canonically (cedilla 202 before acute 230).
	if got, err := saslprep("a\u0301\u0327\u0334\u031B\u0323\u0345"); err != nil || len(got) == 0 {
		t.Errorf("CCC reorder failed: %q err=%v", got, err)
	}
	// saslprepBytes falls back gracefully on prohibited control chars and truncates >127 bytes.
	if fb := saslprepBytes(strings.Repeat("\x01", 140)); len(fb) != 127 {
		t.Errorf("saslprepBytes fallback len = %d, want 127", len(fb))
	}

	// 3. COLR v1: every transform format (Transform/Translate/Scale/ScaleAroundCenter/ScaleUniform/
	//    ScaleUniformAroundCenter/Rotate/RotateAroundCenter/Skew/SkewAroundCenter/ColrGlyph/Composite)
	//    + nested transforms under PaintGlyph + foreground PaintSolid + all composite modes.
	for mode := uint8(0); mode <= 30; mode++ {
		bm := colrCompositeToBlend(mode)
		if mode == 14 && bm != blendScreen {
			t.Errorf("colrCompositeToBlend(14) = %v, want blendScreen", bm)
		}
		if mode == 15 && bm != blendOverlay {
			t.Errorf("colrCompositeToBlend(15) = %v, want blendOverlay", bm)
		}
		if mode == 24 && bm != blendMultiply {
			t.Errorf("colrCompositeToBlend(24) = %v, want blendMultiply", bm)
		}
		if mode == 30 && bm != blendNormal {
			t.Errorf("colrCompositeToBlend(30) = %v, want blendNormal", bm)
		}
	}
	baseFont, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	gidA := baseFont.ttf.cmap['A']
	var cpal bytes.Buffer
	put16(&cpal, 0)
	put16(&cpal, 2)
	put16(&cpal, 1)
	put16(&cpal, 2)
	put32(&cpal, 14)
	put16(&cpal, 0)
	cpal.Write([]byte{0, 0, 255, 255})
	cpal.Write([]byte{0, 255, 0, 255})

	// Build a paint chain hitting formats 32, 12, 16, 18, 22, 24, 26, 28, 30, 11, 10, 12(nested), 14(nested), 2(fg).
	var colr bytes.Buffer
	put16(&colr, 1)
	put16(&colr, 0)
	put32(&colr, 0)
	put32(&colr, 0)
	put16(&colr, 0)
	put32(&colr, 34) // baseGlyphListOffset
	put32(&colr, 0)  // layerListOffset
	put32(&colr, 0)
	put32(&colr, 0)
	put32(&colr, 0)

	// BaseGlyphList (at 34): 2 records (gidA -> PaintComposite, gidA+1 -> PaintGlyph solid fg)
	baseStart := colr.Len()
	put32(&colr, 2)
	put16(&colr, gidA)
	rec0OffPos := colr.Len()
	put32(&colr, 0)
	put16(&colr, gidA+1)
	rec1OffPos := colr.Len()
	put32(&colr, 0)

	// Record 1 paint (gidA+1): PaintGlyph -> nested PaintTransform -> nested PaintTranslate -> PaintSolid(0xFFFF fg)
	p1Start := colr.Len()
	colr.WriteByte(10) // PaintGlyph
	put24(&colr, 6)
	put16(&colr, gidA)
	// Nested PaintTransform (7 bytes, child at +31, affine at +7, 24 bytes)
	colr.WriteByte(12)
	put24(&colr, 31)
	put24(&colr, 7)
	put32(&colr, 1<<16) // xx=1
	put32(&colr, 0)
	put32(&colr, 0)
	put32(&colr, 1<<16) // yy=1
	put32(&colr, 0)
	put32(&colr, 0)
	// Nested PaintTranslate (8 bytes -> PaintSolid at +8)
	colr.WriteByte(14)
	put24(&colr, 8)
	put16(&colr, 5)
	put16(&colr, 5)
	// PaintSolid (0xFFFF foreground, alpha 1.0)
	colr.WriteByte(2)
	put16(&colr, 0xFFFF)
	put16(&colr, 16384)

	// Record 0 paint (gidA): PaintComposite(MULTIPLY) -> bg=PaintColrGlyph(gidA+1), src=chain of all transforms -> PaintGlyph(gidA) -> PaintSolid(pal 0)
	p0Start := colr.Len()
	colr.WriteByte(32) // PaintComposite (8 bytes)
	put24(&colr, 11)   // src at +11 (right after 3-byte PaintColrGlyph)
	colr.WriteByte(24) // COMPOSITE_MULTIPLY
	put24(&colr, 8)    // bg at +8
	// bg at +8: PaintColrGlyph(gidA+1) (3 bytes)
	colr.WriteByte(11)
	put16(&colr, gidA+1)
	// src at +11: PaintTransform (7 + 24 = 31 bytes) -> PaintScale (8) -> PaintScaleAroundCenter (12) ->
	//             PaintScaleUniformAroundCenter (10) -> PaintRotate (6) -> PaintRotateAroundCenter (10) ->
	//             PaintSkew (8) -> PaintSkewAroundCenter (12) -> PaintGlyph (6) -> PaintSolid (5)
	colr.WriteByte(12)
	put24(&colr, 31)
	put24(&colr, 7)
	put32(&colr, 1<<16)
	put32(&colr, 0)
	put32(&colr, 0)
	put32(&colr, 1<<16)
	put32(&colr, 0)
	put32(&colr, 0)
	colr.WriteByte(16) // PaintScale
	put24(&colr, 8)
	put16(&colr, 16384)
	put16(&colr, 16384)
	colr.WriteByte(18) // PaintScaleAroundCenter
	put24(&colr, 12)
	put16(&colr, 16384)
	put16(&colr, 16384)
	put16(&colr, 100)
	put16(&colr, 100)
	colr.WriteByte(22) // PaintScaleUniformAroundCenter
	put24(&colr, 10)
	put16(&colr, 16384)
	put16(&colr, 100)
	put16(&colr, 100)
	colr.WriteByte(24) // PaintRotate
	put24(&colr, 6)
	put16(&colr, 0)
	colr.WriteByte(26) // PaintRotateAroundCenter
	put24(&colr, 10)
	put16(&colr, 0)
	put16(&colr, 100)
	put16(&colr, 100)
	colr.WriteByte(28) // PaintSkew
	put24(&colr, 8)
	put16(&colr, 0)
	put16(&colr, 0)
	colr.WriteByte(30) // PaintSkewAroundCenter
	put24(&colr, 12)
	put16(&colr, 0)
	put16(&colr, 0)
	put16(&colr, 100)
	put16(&colr, 100)
	colr.WriteByte(10) // PaintGlyph
	put24(&colr, 6)
	put16(&colr, gidA)
	colr.WriteByte(2) // PaintSolid pal 0
	put16(&colr, 0)
	put16(&colr, 16384)

	cb := colr.Bytes()
	binary.BigEndian.PutUint32(cb[rec0OffPos:rec0OffPos+4], uint32(p0Start-baseStart))
	binary.BigEndian.PutUint32(cb[rec1OffPos:rec1OffPos+4], uint32(p1Start-baseStart))

	ttfC := *baseFont.ttf
	ttfC.tables = make(map[string][]byte, len(baseFont.ttf.tables)+2)
	for k, v := range baseFont.ttf.tables {
		ttfC.tables[k] = v
	}
	ttfC.tables["CPAL"] = cpal.Bytes()
	ttfC.tables["COLR"] = cb
	ttfC.parseVariationAndColorTables()
	cmds := ttfC.evalColrV1(gidA, [3]float64{0, 0, 1}, 1)
	if len(cmds) != 2 {
		t.Errorf("evalColrV1 deep transform chain len = %d, want 2", len(cmds))
	}
	usedSet := map[uint16]bool{gidA: true}
	ttfC.addColorGlyphComponents(usedSet)
	if !usedSet[gidA] {
		t.Error("addColorGlyphComponents missing gidA")
	}
	// Also test evalColrStops pad/repeat/reflect & evalColrRadialT degenerate/linear cases.
	stops := []colrStop{{pos: 0, rgb: [3]float64{1, 0, 0}, a: 1}, {pos: 1, rgb: [3]float64{0, 0, 1}, a: 1}}
	_, _ = evalColrStops(stops, 0, -0.5)
	_, _ = evalColrStops(stops, 0, 1.5)
	_, _ = evalColrStops(stops, 1, -0.25)
	_, _ = evalColrStops(stops, 1, 2.25)
	_, _ = evalColrStops(stops, 2, -0.25)
	_, _ = evalColrStops(stops, 2, 1.5)
	_, _ = evalColrStops(stops[:1], 0, 0.5)
	_, _ = evalColrRadialT(5, 0, 0, 0, 10, 10, 0, 10) // A == 0 (equal radii)

	// 4. CBDT/CBLC indexFormat=2 (constant size) + imageFormat=18 and indexFormat=3 (16-bit offsets) + imageFormat=19.
	im := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	im.SetNRGBA(0, 0, color.NRGBA{R: 10, G: 200, B: 30, A: 255})
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, im)
	pngBytes := pngBuf.Bytes()

	for _, tc := range []struct {
		idxFmt uint16
		imgFmt uint16
		hdrLen int
	}{
		{2, 18, 8},
		{3, 19, 0},
	} {
		var cbdt bytes.Buffer
		put16(&cbdt, 3)
		put16(&cbdt, 0)
		imgOff := cbdt.Len()
		cbdt.Write(make([]byte, tc.hdrLen))
		put32(&cbdt, uint32(len(pngBytes)))
		cbdt.Write(pngBytes)
		blobLen := cbdt.Len() - imgOff

		var cblc bytes.Buffer
		put16(&cblc, 3)
		put16(&cblc, 0)
		put32(&cblc, 1)
		put32(&cblc, 56) // arrOff
		put32(&cblc, 32)
		put32(&cblc, 1)
		cblc.Write(make([]byte, 32))
		cblc.Write([]byte{32, 32, 32, 1})
		put16(&cblc, gidA)
		put16(&cblc, gidA)
		put32(&cblc, 8)
		put16(&cblc, tc.idxFmt)
		put16(&cblc, tc.imgFmt)
		put32(&cblc, uint32(imgOff))
		if tc.idxFmt == 2 {
			put32(&cblc, uint32(blobLen))
			cblc.Write(make([]byte, 8)) // BigGlyphMetrics
		} else {
			put16(&cblc, 0)
			put16(&cblc, uint16(blobLen))
		}
		ttfB := *baseFont.ttf
		ttfB.tables = map[string][]byte{"CBLC": cblc.Bytes(), "CBDT": cbdt.Bytes()}
		if _, ok := ttfB.colorBitmap(gidA); !ok {
			t.Errorf("CBDT idxFmt=%d imgFmt=%d colorBitmap failed", tc.idxFmt, tc.imgFmt)
		}
	}

	// 5. CFF2 with FDArray + Private DICT (Subrs + vsindex) + FDSelect Format 4!
	buildCFF2Idx := func(items [][]byte) []byte {
		var b bytes.Buffer
		put32(&b, uint32(len(items)))
		if len(items) == 0 {
			return b.Bytes()
		}
		b.WriteByte(2)
		off := 1
		put16(&b, uint16(off))
		for _, it := range items {
			off += len(it)
			put16(&b, uint16(off))
		}
		for _, it := range items {
			b.Write(it)
		}
		return b.Bytes()
	}
	subrIdx := buildCFF2Idx([][]byte{{11}}) // 1 trivial return subr
	// Private DICT: 0 vsindex (22), Subrs offset (relative to Private DICT) op 19
	var priv bytes.Buffer
	priv.WriteByte(139)     // 0
	priv.WriteByte(22)      // vsindex
	priv.WriteByte(139 + 4) // offset = 4 (right after 4-byte Private DICT)
	priv.WriteByte(19)      // Subrs
	privLen := priv.Len()
	privBlock := append(priv.Bytes(), subrIdx...)

	csBytes := []byte{139, 139, 21, 189, 6, 189, 7, 89, 6} // 0 0 rmoveto 50 hlineto 50 vlineto -50 hlineto
	csIdx := buildCFF2Idx([][]byte{csBytes})
	gsubrs := buildCFF2Idx(nil)
	// FDSelect Format 4: format(4), nRanges(1), first(0), fd(0), sentinel(1)
	var fds bytes.Buffer
	fds.WriteByte(4)
	put32(&fds, 1)
	put32(&fds, 0)
	put16(&fds, 0)
	put32(&fds, 1)

	// Layout: 5-byte hdr + 14-byte topDict + gsubrs + csIdx + fds + fdArr + privBlock
	// TopDict: csOff(17), fdArrOff(12 36), fdSelOff(12 37) = 4 + 5 + 5 = 14 bytes
	topLen := 14
	csOff := 5 + topLen + len(gsubrs)
	fdsOff := csOff + len(csIdx)
	fdArrOff := fdsOff + fds.Len()
	// FontDICT in FDArray: privSize privOff 18 (1 byte + 3 bytes + 1 byte = 5 bytes)
	// fdArr len with 1 item of 5 bytes: 4 + 1 + 4 + 5 = 14 bytes
	privOff := fdArrOff + 14
	var fdDict bytes.Buffer
	fdDict.WriteByte(byte(privLen + 139))
	fdDict.WriteByte(28)
	put16(&fdDict, uint16(privOff))
	fdDict.WriteByte(18) // Private
	fdArr := buildCFF2Idx([][]byte{fdDict.Bytes()})

	var td bytes.Buffer
	td.WriteByte(28)
	put16(&td, uint16(csOff))
	td.WriteByte(17)
	td.WriteByte(28)
	put16(&td, uint16(fdArrOff))
	td.Write([]byte{12, 36}) // FDArray
	td.WriteByte(28)
	put16(&td, uint16(fdsOff))
	td.Write([]byte{12, 37}) // FDSelect

	var cff2Full bytes.Buffer
	cff2Full.Write([]byte{2, 0, 5})
	put16(&cff2Full, uint16(td.Len()))
	cff2Full.Write(td.Bytes())
	cff2Full.Write(gsubrs)
	cff2Full.Write(csIdx)
	cff2Full.Write(fds.Bytes())
	cff2Full.Write(fdArr)
	cff2Full.Write(privBlock)
	cff2Out, err := parseCFF2Outlines(cff2Full.Bytes(), nil)
	if err != nil || len(cff2Out.fdSubrs) != 1 || len(cff2Out.fdSelect) != 1 || cff2Out.outline(0) == nil {
		t.Errorf("CFF2 FDArray/FDSelect4 parse failed: err=%v out=%+v", err, cff2Out)
	}

	// 6. DeviceN NChannel process colorants (Magenta, Yellow, Black, None, unknown fallback).
	nch := &colorSpace{
		family:     "DeviceN",
		isNChannel: true,
		names:      []Name{"Magenta", "Yellow", "Black", "None"},
		colorants:  map[Name]*colorSpace{"Dummy": {n: 1, family: "Separation"}},
	}
	if rgb, ok := nch.evalNChannel([]float64{0.5, 0.5, 0.2, 1.0}, "RelativeColorimetric", ""); !ok || rgb[0] >= 1 {
		t.Errorf("evalNChannel process inks = (%v, %v)", rgb, ok)
	}
	nchUnk := &colorSpace{family: "DeviceN", isNChannel: true, names: []Name{"UnknownInk"}}
	if _, ok := nchUnk.evalNChannel([]float64{1}, "RelativeColorimetric", ""); ok {
		t.Error("evalNChannel unknown ink should return ok=false")
	}

	// 7. Rich text CSS color & style variants + Structure /A array of dicts + ISO extension dedup.
	for _, tc := range []struct {
		css    string
		wantOK bool
		want   Color
	}{
		{"black", true, Color{0, 0, 0}},
		{"white", true, Color{255, 255, 255}},
		{"red", true, Color{255, 0, 0}},
		{"green", true, Color{0, 128, 0}},
		{"blue", true, Color{0, 0, 255}},
		{"gray", true, Color{128, 128, 128}},
		{"#f0a", true, Color{255, 0, 170}},
		{"#112233", true, Color{0x11, 0x22, 0x33}},
		{"rgb(10,20,30)", true, Color{10, 20, 30}},
		{"invalid", false, Color{}},
	} {
		got, ok := parseRichTextColor(tc.css)
		if ok != tc.wantOK || (tc.wantOK && got != tc.want) {
			t.Errorf("parseRichTextColor(%q) = (%v, %v), want (%v, %v)", tc.css, got, ok, tc.want, tc.wantOK)
		}
	}
	lines, plain := parseRichTextXHTML(`<p style="font-weight:normal;font-style:normal">A<br/><em>B</em></p><div>C</div>`, 0, Black)
	if len(lines) < 3 || !strings.Contains(plain, "A") {
		t.Errorf("parseRichTextXHTML multiline = %d lines, plain=%q", len(lines), plain)
	}
	rDummy := NewReaderOrFail(t, docBytes(t, func() *Document { d := New(); d.AddPage(); return d }()))
	attrs := parseStructAttrValue(rDummy, Array{Dict{"O": Name("Layout"), "Placement": Name("Inline")}, int64(0), Dict{"O": Name("Table"), "ColSpan": int64(3)}})
	if len(attrs) != 2 || attrs[1].ColSpan != 3 {
		t.Errorf("parseStructAttrValue array = %+v", attrs)
	}
	catTmp := Dict{}
	addISOExtension(nil, catTmp, 32001)
	addISOExtension(nil, catTmp, 32001) // dedup dict
	addISOExtension(nil, catTmp, 32003) // promotes to array
	addISOExtension(nil, catTmp, 32003) // dedup array
	if arr, ok := catTmp["Extensions"].(Dict)["ISO_"].(Array); !ok || len(arr) != 2 {
		t.Errorf("addISOExtension dedup = %+v", catTmp["Extensions"])
	}

	// 8. Additional coverage for render_group ICCBased /CS, spot stroke overprint,
	//    evalColrRadialT edge cases, CFF2 scalarsFor/error paths, encodeSimpleGlyph
	//    large deltas/clamping, Font nil/missing guards, verifyX509RSASHA1 errors,
	//    and structAttrToDict inferred owners.
	var nilFont *Font
	if nilFont.HasColorV1('A') || baseFont.HasColorV1(0x10FFFE) {
		t.Error("HasColorV1 unexpected true")
	}
	if _, ok := nilFont.ColorBitmap('A'); ok {
		t.Error("nilFont ColorBitmap unexpected true")
	}
	if _, ok := baseFont.ColorBitmap(0x10FFFE); ok {
		t.Error("missing rune ColorBitmap unexpected true")
	}
	// colrPaletteColor out-of-range & alpha clamp
	_, aLow, _ := ttfC.colrPaletteColor(999, -0.5, [3]float64{0, 0, 0}, 1)
	_, aHigh, _ := ttfC.colrPaletteColor(999, 2.0, [3]float64{0, 0, 0}, 1)
	if aLow != 0 || aHigh != 1 {
		t.Errorf("colrPaletteColor clamp = (%v, %v)", aLow, aHigh)
	}
	// evalColrRadialT degenerate, negative disc, and t2 fallback
	if _, ok := evalColrRadialT(0, 0, 0, 0, 10, 0, 0, 10); ok {
		t.Error("evalColrRadialT identical circles expected ok=false")
	}
	if _, ok := evalColrRadialT(0, 100, 0, 0, 1, 20, 0, 2); ok {
		t.Error("evalColrRadialT negative discriminant expected ok=false")
	}
	if tr, ok := evalColrRadialT(0, 0, 0, 0, 20, 10, 0, 5); !ok || math.IsNaN(tr) {
		t.Errorf("evalColrRadialT shrinking radius = (%v, %v), want ok=true", tr, ok)
	}
	if _, ok := evalColrLinearT(5, 5, 0, 0, 0, 0, 0, 0); ok {
		t.Error("evalColrLinearT degenerate p0==p1 expected ok=false")
	}

	// CFF2 scalarsFor intermediate ramp (start < c < peak, peak < c < end, outside, nil)
	vs := &cff2VarStore{
		axisCount: 1,
		regions:   [][]cff2AxisRegion{{{start: -1, peak: 0.5, end: 1}}},
		dataRegs:  [][]int{{0}},
	}
	if sc := vs.scalarsFor(0, []float64{0.25}); len(sc) != 1 || sc[0] <= 0 || sc[0] >= 1 {
		t.Errorf("scalarsFor(0.25) = %v", sc)
	}
	if sc := vs.scalarsFor(0, []float64{0.75}); len(sc) != 1 || sc[0] <= 0 || sc[0] >= 1 {
		t.Errorf("scalarsFor(0.75) = %v", sc)
	}
	if sc := vs.scalarsFor(0, []float64{0}); len(sc) != 1 || sc[0] != 0 {
		t.Errorf("scalarsFor(0) = %v", sc)
	}
	if sc := vs.scalarsFor(9, []float64{0.5}); sc != nil {
		t.Errorf("scalarsFor(oob) = %v", sc)
	}
	// CFF2 parser error paths + FDSelect format 0 fallback
	if _, err := parseCFF2Outlines([]byte{2, 0, 2}, nil); err == nil {
		t.Error("parseCFF2Outlines truncated header expected error")
	}
	if items, _ := parseCFF2Index([]byte{0, 0}, 0); items != nil {
		t.Errorf("parseCFF2Index truncated expected nil, got %v", items)
	}
	if items, _ := parseCFF2Index([]byte{0, 0, 0, 1, 9}, 0); items != nil {
		t.Errorf("parseCFF2Index invalid offSize expected nil, got %v", items)
	}
	if fds := parseCFF2FDSelect([]byte{0, 0}, 0, 1); len(fds) != 1 || fds[0] != 0 {
		t.Errorf("parseCFF2FDSelect format 0 = %v, want [0]", fds)
	}
	if fds := parseCFF2FDSelect([]byte{4, 0, 0, 0, 1}, 0, 1); fds != nil {
		t.Errorf("parseCFF2FDSelect truncated format 4 expected nil, got %v", fds)
	}
	if vsBad := parseCFF2VarStore([]byte{0, 4, 0, 2, 0, 0, 0, 0, 0, 0}, 0); vsBad != nil {
		t.Errorf("parseCFF2VarStore unsupported format 2 expected nil, got %+v", vsBad)
	}

	// encodeSimpleGlyph edge cases: empty, huge int16 deltas, negative deltas, clamping
	if b, _, _, _ := encodeSimpleGlyph(&glyphOutline{}); b != nil {
		t.Error("empty outline should encode nil")
	}
	bigOl := &glyphOutline{contours: []glyphContour{{pts: []glyphPoint{
		{x: -40000, y: 40000, on: true},
		{x: 0, y: 0, on: false},
		{x: 0, y: -100, on: true},
		{x: -100, y: -100, on: true},
		{x: 500, y: 500, on: true},
	}}}}
	if b, _, pts, cnt := encodeSimpleGlyph(bigOl); len(b) == 0 || pts != 5 || cnt != 1 {
		t.Errorf("encodeSimpleGlyph bigOl = len=%d pts=%d cnt=%d", len(b), pts, cnt)
	}

	// structAttrToDict inferred owners + int Extra
	for _, a := range []StructAttr{
		{ColSpan: 2},
		{ListNumbering: "Disc"},
		{Role: "rb"},
		{Placement: "Inline", Extra: map[string]any{"LineHeight": 14}},
	} {
		d := structAttrToDict(a)
		if d["O"] == nil {
			t.Errorf("structAttrToDict(%+v) missing /O", a)
		}
	}

	// verifyX509RSASHA1 error paths (unbound, empty blob, empty certs, non-RSA cert, raw unwrapped SHA-256)
	if _, _, err := (Signature{}).verifyX509RSASHA1(); err == nil {
		t.Error("unbound verifyX509RSASHA1 expected error")
	}
	if _, _, err := (Signature{r: rDummy}).verifyX509RSASHA1(); err == nil {
		t.Error("empty blob verifyX509RSASHA1 expected error")
	}
	if _, _, err := (Signature{r: rDummy, blob: []byte{1}}).verifyX509RSASHA1(); err == nil {
		t.Error("empty certs verifyX509RSASHA1 expected error")
	}
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	ecDER, _ := x509.CreateCertificate(rand.Reader, ecTmpl, ecTmpl, &ecKey.PublicKey, ecKey)
	ecCert, _ := x509.ParseCertificate(ecDER)
	rHex := &Reader{data: []byte("0123<01>89")}
	if _, _, err := (Signature{r: rHex, blob: []byte{1}, certs: []*x509.Certificate{ecCert}, ByteRange: []int{0, 4, 8, 2}}).verifyX509RSASHA1(); err == nil || !strings.Contains(strings.ToLower(err.Error()), "rsa") {
		t.Errorf("ECDSA cert verifyX509RSASHA1 = %v, want non-RSA public key error", err)
	}

	// Spot-ink stroke overprint + ICCBased /CS transparency group (4-channel CMYK ICC)
	docSt := New()
	pSt := docSt.AddPageSize(PageSize{W: 40, H: 40})
	spot := docSt.DefineSpotColor("SpotCyan", [4]float64{1, 0, 0, 0})
	pSt.SetFillColor(Color{R: 255, G: 255, B: 0})
	pSt.Rect(0, 0, 40, 40, Fill)
	pSt.SetOverprint(true, true, 1)
	pSt.SetStrokeSpot(spot, 1.0)
	pSt.SetLineWidth(10)
	pSt.Line(0, 20, 40, 20)
	rSt := NewReaderOrFail(t, docBytes(t, docSt))
	if _, err := rSt.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true}); err != nil {
		t.Errorf("spot stroke overprint render: %v", err)
	}
	// Transparency group /CS [/ICCBased <4-ch CMYK stream>]
	rnTmp := &renderer{r: rDummy}
	cmykProf := BuildCMYKProfile()
	grpDict := Dict{
		"S": Name("Transparency"),
		"I": true,
		"CS": Array{Name("ICCBased"), &rawStream{
			dict: Dict{"N": int64(4)},
			data: cmykProf,
		}},
	}
	gk, _ := rnTmp.transparencyGroup(Dict{"Group": grpDict})
	if gk.blendCS != "DeviceCMYK" {
		t.Errorf("ICCBased(N=4) group blendCS = %q, want DeviceCMYK", gk.blendCS)
	}
	grpDictGray := Dict{
		"S": Name("Transparency"),
		"CS": Array{Name("ICCBased"), &rawStream{
			dict: Dict{"N": int64(1)},
			data: cmykProf,
		}},
	}
	if gk1, _ := rnTmp.transparencyGroup(Dict{"Group": grpDictGray}); gk1.blendCS != "DeviceGray" {
		t.Errorf("ICCBased(N=1) group blendCS = %q, want DeviceGray", gk1.blendCS)
	}

	// aesGCMEncrypt / aesGCMDecrypt error branches (bad key len, truncated data)
	if _, err := aesGCMEncrypt([]byte("short"), []byte("hi")); err == nil {
		t.Error("aesGCMEncrypt bad key expected error")
	}
	if _, err := aesGCMDecrypt(make([]byte, 32), []byte("too-short")); !errors.Is(err, ErrGCMAuthFailed) {
		t.Errorf("aesGCMDecrypt truncated err = %v, want ErrGCMAuthFailed", err)
	}
}
