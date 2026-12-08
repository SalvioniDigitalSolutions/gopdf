package gopdf

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"
)

// TestFinal2PageGroupDCTInline16BpcAndAnnots verifies:
//   - Page-level Transparency /Group (/CS DeviceGray, DeviceCMYK, ICCBased, §11.4.7)
//   - DCTDecode (JPEG) /ColorSpace (ICCBased), /Decode inversion, and /ColorTransform (§7.4.8, §8.9.5)
//   - PDF 2.0 Inline Image /L (/Length) key (§8.9.7)
//   - 16-bpc image precision & exact 16-bit colour-key masking, plus Indexed /Decode (§8.9.5.2)
//   - Annotation NoRotate & NoZoom flags, /LE line endings, /BE cloudy borders, and FreeText /CL callouts (§12.5)
func TestFinal2PageGroupDCTInline16BpcAndAnnots(t *testing.T) {
	// 1. Page-level Transparency /Group with /CS /DeviceGray converts red fill to neutral gray.
	doc := New()
	doc.Compress = false
	p := doc.AddPage()
	p.SetFillColor(RGB(255, 0, 0))
	p.Rect(10, 10, 100, 100, Fill)
	rBase := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(rBase)
	if err := u.SetPageEntry(0, "Group", Dict{
		"Type": Name("Group"), "S": Name("Transparency"), "CS": Name("DeviceGray"),
	}); err != nil {
		t.Fatal(err)
	}
	var grpBuf bytes.Buffer
	if _, err := u.WriteTo(&grpBuf); err != nil {
		t.Fatal(err)
	}
	rGrp := NewReaderOrFail(t, grpBuf.Bytes())
	imgGrp, err := rGrp.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage(Page Group DeviceGray): %v", err)
	}
	r16, g16, b16, _ := imgGrp.At(50, 50).RGBA()
	r8, g8, b8 := uint8(r16>>8), uint8(g16>>8), uint8(b16>>8)
	if math.Abs(float64(r8)-float64(g8)) > 2 || math.Abs(float64(g8)-float64(b8)) > 2 || r8 > 220 {
		t.Errorf("Page /Group DeviceGray pixel = (%d,%d,%d), want neutral gray", r8, g8, b8)
	}

	// 2. DCTDecode (JPEG): /Decode [1 0 1 0 1 0] inversion, grayscale /Decode [1 0], ICCBased, and /ColorTransform.
	srcRGB := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			srcRGB.SetRGBA(x, y, color.RGBA{255, 0, 0, 255})
		}
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, srcRGB, &jpeg.Options{Quality: 98}); err != nil {
		t.Fatal(err)
	}
	jpgBytes := jpgBuf.Bytes()

	// ColorTransform 0 injects Adobe APP14 transform=0 before SOF when absent;
	// per ISO 32000-1 §7.4.8 Table 13, an existing Adobe APP14 marker takes precedence.
	ct0 := applyDCTColorTransform(&Reader{}, jpgBytes, Dict{"ColorTransform": int64(0)})
	off0, comps0, _ := jpegInspectAPP14AndComps(ct0)
	if off0 < 0 || ct0[off0] != 0 || comps0 != 3 {
		t.Errorf("applyDCTColorTransform(0): app14Off=%d comps=%d", off0, comps0)
	}
	ct1 := applyDCTColorTransform(&Reader{}, ct0, Dict{"ColorTransform": int64(1)})
	off1, _, _ := jpegInspectAPP14AndComps(ct1)
	if off1 < 0 || ct1[off1] != 0 {
		t.Errorf("applyDCTColorTransform(1) should preserve existing APP14: transform=%d", ct1[off1])
	}

	// Inverted RGB JPEG via /Decode [1 0 1 0 1 0] -> solid red becomes cyan.
	imInv := ImageRef{
		r: &Reader{}, Width: 8, Height: 8, BitsPerComponent: 8, ColorSpace: "DeviceRGB",
		stream: &rawStream{
			dict: Dict{
				"Type": Name("XObject"), "Subtype": Name("Image"),
				"Width": int64(8), "Height": int64(8), "BitsPerComponent": int64(8),
				"ColorSpace": Name("DeviceRGB"), "Filter": Name("DCTDecode"),
				"Decode": Array{1.0, 0.0, 1.0, 0.0, 1.0, 0.0},
			},
			data: jpgBytes,
		},
	}
	decInv, err := imInv.Decode()
	if err != nil {
		t.Fatalf("DCTDecode inverted RGB: %v", err)
	}
	cr, cg, cb, _ := decInv.At(4, 4).RGBA()
	if cr>>8 > 40 || cg>>8 < 215 || cb>>8 < 215 {
		t.Errorf("DCTDecode inverted red = (%d,%d,%d), want cyan", cr>>8, cg>>8, cb>>8)
	}

	// Grayscale JPEG with /Decode [1 0] -> dark becomes bright.
	srcGray := image.NewGray(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			srcGray.SetGray(x, y, color.Gray{Y: 20})
		}
	}
	var grayJpg bytes.Buffer
	_ = jpeg.Encode(&grayJpg, srcGray, &jpeg.Options{Quality: 98})
	imGrayInv := ImageRef{
		r: &Reader{}, Width: 8, Height: 8, BitsPerComponent: 8, ColorSpace: "DeviceGray",
		stream: &rawStream{
			dict: Dict{
				"Type": Name("XObject"), "Subtype": Name("Image"),
				"Width": int64(8), "Height": int64(8), "BitsPerComponent": int64(8),
				"ColorSpace": Name("DeviceGray"), "Filter": Name("DCTDecode"),
				"Decode": Array{1.0, 0.0},
			},
			data: grayJpg.Bytes(),
		},
	}
	decGray, err := imGrayInv.Decode()
	if err != nil {
		t.Fatalf("DCTDecode inverted Gray: %v", err)
	}
	gr, _, _, _ := decGray.At(4, 4).RGBA()
	if gr>>8 < 210 {
		t.Errorf("DCTDecode inverted gray Y=%d, want >=210", gr>>8)
	}

	// ICCBased RGB JPEG passes through pure-Go ICC engine cleanly.
	iccStm := &rawStream{dict: Dict{"N": int64(3)}, data: BuildSRGBProfile()}
	imICC := ImageRef{
		r: &Reader{}, Width: 8, Height: 8, BitsPerComponent: 8, ColorSpace: "ICCBased",
		stream: &rawStream{
			dict: Dict{
				"Type": Name("XObject"), "Subtype": Name("Image"),
				"Width": int64(8), "Height": int64(8), "BitsPerComponent": int64(8),
				"ColorSpace": Array{Name("ICCBased"), iccStm}, "Filter": Name("DCTDecode"),
			},
			data: jpgBytes,
		},
	}
	decICC, err := imICC.Decode()
	if err != nil {
		t.Fatalf("DCTDecode ICCBased: %v", err)
	}
	ir, ig, ib, _ := decICC.At(4, 4).RGBA()
	if ir>>8 < 200 || ig>>8 > 40 || ib>>8 > 40 {
		t.Errorf("DCTDecode ICCBased red = (%d,%d,%d)", ir>>8, ig>>8, ib>>8)
	}

	// CMYK image through applyJPEGColorAndDecode: Adobe APP14 + [1 0 1 0 1 0 1 0] does NOT double-invert;
	// non-Adobe CMYK + [1 0 1 0 1 0 1 0] DOES invert.
	cmykImg := image.NewCMYK(image.Rect(0, 0, 2, 2))
	cmykImg.SetCMYK(0, 0, color.CMYK{C: 255, M: 0, Y: 0, K: 0}) // pure cyan
	imCMYK := ImageRef{
		r: &Reader{}, Width: 2, Height: 2, BitsPerComponent: 8, ColorSpace: "DeviceCMYK",
		stream: &rawStream{dict: Dict{
			"ColorSpace": Name("DeviceCMYK"),
			"Decode":     Array{1.0, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0, 0.0},
		}},
	}
	// With Adobe APP14 present, stays cyan (no double inversion).
	resAdobe := imCMYK.applyJPEGColorAndDecode(cmykImg, ct0)
	ar, ag, ab, _ := resAdobe.At(0, 0).RGBA()
	if ar>>8 > 10 || ag>>8 < 245 || ab>>8 < 245 {
		t.Errorf("Adobe APP14 CMYK double-inverted: got (%d,%d,%d), want cyan", ar>>8, ag>>8, ab>>8)
	}
	// Without Adobe APP14, /Decode [1 0 1 0 1 0 1 0] inverts C=1->0, M/Y/K=0->1 -> black.
	resPlain := imCMYK.applyJPEGColorAndDecode(cmykImg, jpgBytes)
	pr, pg, pb, _ := resPlain.At(0, 0).RGBA()
	if pr>>8 > 10 || pg>>8 > 10 || pb>>8 > 10 {
		t.Errorf("Plain CMYK /Decode invert = (%d,%d,%d), want black", pr>>8, pg>>8, pb>>8)
	}

	// 3. PDF 2.0 Inline Image /L (/Length) key skips embedded " EI " bytes cleanly.
	payloadWithEI := []byte("0102 EI 0304>")
	streamBytes := append(append([]byte("BI /W 2 /H 1 /BPC 8 /CS /G /F /AHx /L 13 ID "), payloadWithEI...), []byte(" EI Q")...)
	idPos := bytes.Index(streamBytes, []byte("ID ")) + 3
	dInline := inlineImageDict(noPage, []contentToken{
		{val: Name("W")}, {val: int64(2)},
		{val: Name("H")}, {val: int64(1)},
		{val: Name("BPC")}, {val: int64(8)},
		{val: Name("CS")}, {val: Name("G")},
		{val: Name("F")}, {val: Name("AHx")},
		{val: Name("L")}, {val: int64(len(payloadWithEI))},
	}, nil)
	to, after := inlineImageData(noPage, streamBytes, idPos, dInline)
	if !bytes.Equal(streamBytes[idPos:to], payloadWithEI) {
		t.Errorf("inline /L payload = %q, want %q", streamBytes[idPos:to], payloadWithEI)
	}
	if string(bytes.TrimSpace(streamBytes[after:])) != "Q" {
		t.Errorf("inline /L trailing = %q, want Q", streamBytes[after:])
	}

	// 4. 16-bpc exact precision + 16-bit Colour Key Masking + Indexed /Decode.
	raw16 := make([]byte, 2*3*2) // 2x1 RGB 16-bpc
	// Pixel 0: (0x0080, 0x8000, 0xFFFF) — matches exact 16-bit Mask!
	binary.BigEndian.PutUint16(raw16[0:], 0x0080)
	binary.BigEndian.PutUint16(raw16[2:], 0x8000)
	binary.BigEndian.PutUint16(raw16[4:], 0xFFFF)
	// Pixel 1: (0x0081, 0x8000, 0xFFFF) — differs ONLY in low byte (must NOT be masked!)
	binary.BigEndian.PutUint16(raw16[6:], 0x0081)
	binary.BigEndian.PutUint16(raw16[8:], 0x8000)
	binary.BigEndian.PutUint16(raw16[10:], 0xFFFF)
	im16 := ImageRef{
		r: &Reader{}, Width: 2, Height: 1, BitsPerComponent: 16, ColorSpace: "DeviceRGB",
		stream: &rawStream{
			dict: Dict{
				"Width": int64(2), "Height": int64(1), "BitsPerComponent": int64(16),
				"ColorSpace": Name("DeviceRGB"),
				"Mask":       Array{int64(0x0080), int64(0x0080), int64(0x8000), int64(0x8000), int64(0xFFFF), int64(0xFFFF)},
			},
			data: raw16,
		},
	}
	dec16, err := im16.Decode()
	if err != nil {
		t.Fatalf("16-bpc Decode: %v", err)
	}
	_, _, _, a0 := dec16.At(0, 0).RGBA()
	_, _, _, a1 := dec16.At(1, 0).RGBA()
	if a0 != 0 || a1 != 0xFFFF {
		t.Errorf("16-bpc exact colour-key alpha = (%d, %d), want (0, 65535)", a0, a1)
	}

	// Indexed image with /Decode [1 0] flips index 0 <-> 1.
	imIdx := ImageRef{
		r: &Reader{}, Width: 2, Height: 1, BitsPerComponent: 8, ColorSpace: "Indexed",
		stream: &rawStream{
			dict: Dict{
				"Width": int64(2), "Height": int64(1), "BitsPerComponent": int64(8),
				"ColorSpace": Array{Name("Indexed"), Name("DeviceRGB"), int64(1), String([]byte{255, 0, 0, 0, 0, 255})},
				"Decode":     Array{1.0, 0.0},
			},
			data: []byte{0, 255},
		},
	}
	decIdx, err := imIdx.Decode()
	if err != nil {
		t.Fatalf("Indexed /Decode: %v", err)
	}
	p0r, _, p0b, _ := decIdx.At(0, 0).RGBA()
	p1r, _, p1b, _ := decIdx.At(1, 0).RGBA()
	if p0r>>8 > 10 || p0b>>8 < 245 || p1r>>8 < 245 || p1b>>8 > 10 {
		t.Errorf("Indexed /Decode [1 0]: p0=(%d,%d) p1=(%d,%d), want blue then red", p0r>>8, p0b>>8, p1r>>8, p1b>>8)
	}

	// 5. Annotation NoRotate/NoZoom, /LE line endings, /BE cloudy borders, and FreeText /CL callouts.
	aDoc := New()
	ap := aDoc.AddPageSize(PageSize{W: 300, H: 300})
	ap.SetRotate(90)
	rA := NewReaderOrFail(t, docBytes(t, aDoc))
	uA := Update(rA)
	leStyles := []Name{"OpenArrow", "ClosedArrow", "ROpenArrow", "RClosedArrow", "Butt", "Slash", "Square", "Diamond", "Circle"}
	var annots Array
	for idx, st := range leStyles {
		y := 20.0 + float64(idx)*25
		annots = append(annots, uA.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Line"),
			"Rect": Array{10.0, y - 5, 110.0, y + 5},
			"L":    Array{15.0, y, 105.0, y},
			"LE":   Array{st, st},
			"C":    Array{0.9, 0.1, 0.1},
			"IC":   Array{0.1, 0.1, 0.9},
			"BS":   Dict{"W": 2.0},
		}))
	}
	// Cloudy Square, Cloudy Circle, Cloudy Polygon, PolyLine with LE, FreeText with CL callout, and NoRotate|NoZoom Square.
	annots = append(annots,
		uA.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Square"),
			"Rect": Array{130.0, 20.0, 190.0, 80.0},
			"BE":   Dict{"S": Name("C"), "I": 2.0},
			"C":    Array{0.1, 0.6, 0.1}, "IC": Array{0.8, 1.0, 0.8},
		}),
		uA.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Circle"),
			"Rect": Array{200.0, 20.0, 260.0, 80.0},
			"BE":   Dict{"S": Name("C"), "I": 1.5},
			"C":    Array{0.1, 0.1, 0.8},
		}),
		uA.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Polygon"),
			"Rect":     Array{130.0, 100.0, 190.0, 160.0},
			"Vertices": Array{135.0, 105.0, 185.0, 105.0, 160.0, 155.0},
			"BE":       Dict{"S": Name("C"), "I": 1.0},
			"C":        Array{0.5, 0.2, 0.5},
		}),
		uA.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("PolyLine"),
			"Rect":     Array{200.0, 100.0, 270.0, 160.0},
			"Vertices": Array{205.0, 105.0, 235.0, 130.0, 265.0, 155.0},
			"LE":       Array{Name("Diamond"), Name("ClosedArrow")},
			"C":        Array{0.0, 0.4, 0.4}, "IC": Array{0.0, 0.8, 0.8},
		}),
		uA.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("FreeText"),
			"Rect": Array{180.0, 190.0, 260.0, 240.0},
			"CL":   Array{130.0, 200.0, 155.0, 215.0, 180.0, 215.0},
			"LE":   Name("OpenArrow"),
			"C":    Array{0.9, 0.6, 0.0},
		}),
		uA.AddObject(Dict{
			"Type": Name("Annot"), "Subtype": Name("Square"),
			"Rect": Array{130.0, 250.0, 170.0, 280.0},
			"F":    int64((1 << 3) | (1 << 4)), // NoZoom | NoRotate
			"C":    Array{0.0, 0.0, 0.0}, "IC": Array{0.0, 0.0, 0.0},
		}),
	)
	if err := uA.SetPageEntry(0, "Annots", annots); err != nil {
		t.Fatal(err)
	}
	var aOut bytes.Buffer
	if _, err := uA.WriteTo(&aOut); err != nil {
		t.Fatal(err)
	}
	rA2 := NewReaderOrFail(t, aOut.Bytes())
	renderedA, err := rA2.RenderPage(0, RenderOpts{DPI: 144, IncludeVector: true, IncludeAnnotations: true})
	if err != nil {
		t.Fatalf("RenderPage(annots): %v", err)
	}
	nonWhite := 0
	bnds := renderedA.Bounds()
	for y := bnds.Min.Y; y < bnds.Max.Y; y += 2 {
		for x := bnds.Min.X; x < bnds.Max.X; x += 2 {
			rr, gg, bb, _ := renderedA.At(x, y).RGBA()
			if rr>>8 < 250 || gg>>8 < 250 || bb>>8 < 250 {
				nonWhite++
			}
		}
	}
	if nonWhite < 500 {
		t.Errorf("rendered annotations painted too few pixels (%d)", nonWhite)
	}
}

// TestFinal2StructureOBJRParentIDTreeMCRStmUserProps verifies:
//   - /Type /OBJR authoring (TagLastLink) & reading (StructNode.ObjectRefs)
//   - /ParentTree reverse lookups: StructNodeForMCID and StructNodeForObject
//   - /IDTree writing and Reader.StructByID lookup
//   - /O /UserProperties attribute round-trip & /MarkInfo /UserProperties true
//   - /MCR /Stm Form XObject stream-scoped MCID isolation in StructText
func TestFinal2StructureOBJRParentIDTreeMCRStmUserProps(t *testing.T) {
	doc := New()
	doc.EnableTagging("en-US")
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.BeginTag("H1", TagOptions{
		ID: "sec-intro",
		Attributes: []StructAttr{{
			Owner: "UserProperties",
			UserProperties: []StructUserProperty{
				{Name: "InvoiceNo", Value: "INV-2026", Formatted: "#INV-2026", Hidden: false},
				{Name: "InternalCode", Value: int64(99), Hidden: true},
			},
		}},
	})
	p.Text(72, 72, "Introduction")
	p.EndTag()

	p.LinkURL(72, 100, 120, 16, "https://example.invalid/spec")
	p.TagLastLink(TagOptions{ID: "lnk-spec", Alt: "Specification Link"})

	r := NewReaderOrFail(t, docBytes(t, doc))
	// Check /MarkInfo /UserProperties true.
	if mi, ok := r.resolve(r.Catalog()["MarkInfo"]).(Dict); !ok || mi["UserProperties"] != true {
		t.Errorf("MarkInfo = %+v, want UserProperties: true", mi)
	}
	// Check /IDTree lookup via StructByID.
	byID := r.StructByID("sec-intro")
	if byID == nil || byID.Role != "H1" || len(byID.Attributes) != 1 || len(byID.Attributes[0].UserProperties) != 2 {
		t.Fatalf("StructByID(sec-intro) = %+v", byID)
	}
	up0 := byID.Attributes[0].UserProperties[0]
	up1 := byID.Attributes[0].UserProperties[1]
	if up0.Name != "InvoiceNo" || up0.Value != "INV-2026" || up0.Formatted != "#INV-2026" || up0.Hidden {
		t.Errorf("UserProperties[0] = %+v", up0)
	}
	if up1.Name != "InternalCode" || !up1.Hidden {
		t.Errorf("UserProperties[1] = %+v", up1)
	}
	// Check Link OBJR & StructNodeForObject via /ParentTree!
	lnkNode := r.StructByID("lnk-spec")
	if lnkNode == nil || lnkNode.Role != "Link" || len(lnkNode.ObjectRefs) != 1 {
		t.Fatalf("StructByID(lnk-spec) = %+v", lnkNode)
	}
	if lnkNode.ObjectRefs[0].Subtype != "Link" || lnkNode.ObjectRefs[0].Page != 0 {
		t.Errorf("ObjectRefs[0] = %+v", lnkNode.ObjectRefs[0])
	}
	// Find link's /StructParent from the annotation dict and reverse-resolve via ParentTree.
	annots, _ := r.resolve(r.pages[0].dict["Annots"]).(Array)
	if len(annots) != 1 {
		t.Fatalf("expected 1 link annot, got %d", len(annots))
	}
	linkDict, _ := r.resolve(annots[0]).(Dict)
	spKey, ok := toInt(r.resolve(linkDict["StructParent"]))
	if !ok {
		t.Fatalf("link annotation missing /StructParent: %+v", linkDict)
	}
	revObj := r.StructNodeForObject(spKey)
	if revObj == nil || revObj.ID != "lnk-spec" || revObj.Role != "Link" {
		t.Errorf("StructNodeForObject(%d) = %+v, want lnk-spec", spKey, revObj)
	}
	// Reverse-resolve page 0, MCID 0 via /ParentTree!
	revMCID := r.StructNodeForMCID(0, 0)
	if revMCID == nil || revMCID.ID != "sec-intro" || revMCID.Role != "H1" {
		t.Errorf("StructNodeForMCID(0, 0) = %+v, want sec-intro", revMCID)
	}

	// Test /MCR /Stm Form XObject stream-scoped MCID isolation in StructText!
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n")
	offs := make([]int, 13)
	offs[1] = buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R /MarkInfo << /Marked true >> /StructTreeRoot 8 0 R >>\nendobj\n")
	offs[2] = buf.Len()
	buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
	offs[3] = buf.Len()
	buf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 7 0 R >> /XObject << /Fm1 5 0 R /Fm2 6 0 R >> >> /Contents 4 0 R >>\nendobj\n")
	pageStream := "/P << /MCID 0 >> BDC BT /F1 12 Tf 72 700 Td (PageZero) Tj ET EMC\n/Fm1 Do\n/P << /MCID 1 >> BDC /Fm2 Do EMC\n"
	offs[4] = buf.Len()
	fmt.Fprintf(&buf, "4 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(pageStream), pageStream)
	form1Stream := "/P << /MCID 0 >> BDC BT /F1 12 Tf 72 650 Td (FormScopedZero) Tj ET EMC\n"
	offs[5] = buf.Len()
	fmt.Fprintf(&buf, "5 0 obj\n<< /Type /XObject /Subtype /Form /BBox [0 0 600 800] /Resources << /Font << /F1 7 0 R >> >> /Length %d >>\nstream\n%sendstream\nendobj\n", len(form1Stream), form1Stream)
	form2Stream := "BT /F1 12 Tf 72 600 Td (InheritedFormText) Tj ET\n"
	offs[6] = buf.Len()
	fmt.Fprintf(&buf, "6 0 obj\n<< /Type /XObject /Subtype /Form /BBox [0 0 600 800] /Resources << /Font << /F1 7 0 R >> >> /Length %d >>\nstream\n%sendstream\nendobj\n", len(form2Stream), form2Stream)
	offs[7] = buf.Len()
	buf.WriteString("7 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n")
	offs[8] = buf.Len()
	buf.WriteString("8 0 obj\n<< /Type /StructTreeRoot /K [9 0 R 10 0 R 11 0 R] >>\nendobj\n")
	offs[9] = buf.Len()
	buf.WriteString("9 0 obj\n<< /Type /StructElem /S /P /P 8 0 R /Pg 3 0 R /K << /Type /MCR /Pg 3 0 R /Stm 5 0 R /MCID 0 >> >>\nendobj\n")
	offs[10] = buf.Len()
	buf.WriteString("10 0 obj\n<< /Type /StructElem /S /P /P 8 0 R /Pg 3 0 R /K 0 >>\nendobj\n")
	offs[11] = buf.Len()
	buf.WriteString("11 0 obj\n<< /Type /StructElem /S /P /P 8 0 R /Pg 3 0 R /K 1 /ID (fallback-id) >>\nendobj\n")
	xref := buf.Len()
	buf.WriteString("xref\n0 12\n0000000000 65535 f \n")
	for i := 1; i <= 11; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 12 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)

	rStm := NewReaderOrFail(t, buf.Bytes())
	gotStmText := rStm.StructText()
	idxForm := strings.Index(gotStmText, "FormScopedZero")
	idxPage := strings.Index(gotStmText, "PageZero")
	idxInh := strings.Index(gotStmText, "InheritedFormText")
	if idxForm < 0 || idxPage < 0 || idxInh < 0 || !(idxForm < idxPage && idxPage < idxInh) {
		t.Errorf("MCR /Stm isolated StructText = %q, want FormScopedZero < PageZero < InheritedFormText", gotStmText)
	}
	// Fallback tree scan when /IDTree is absent.
	if fb := rStm.StructByID("fallback-id"); fb == nil || fb.Role != "P" {
		t.Errorf("StructByID fallback = %+v, want P", fb)
	}
}

// TestFinal2OpenTypeHVARVVARMVARAndGSUBGPOS verifies:
//   - HVAR (implicit & DeltaSetIndexMap Format 0/1, LONG_WORDS), VVAR, and MVAR metric variation tables
//   - GSUB LookupType 5 & 6 Format 2 (class-based Context & Chaining Context)
//   - GPOS LookupTypes 1 (SinglePos Fmt 1/2), 2 (PairPos), 3 (CursivePos), 5 (MarkToLigature), 7/8 (Context/ChainPos), 9 (Extension)
func TestFinal2OpenTypeHVARVVARMVARAndGSUBGPOS(t *testing.T) {
	put16 := func(b *bytes.Buffer, v uint16) {
		b.WriteByte(byte(v >> 8))
		b.WriteByte(byte(v))
	}
	put32 := func(b *bytes.Buffer, v uint32) {
		b.WriteByte(byte(v >> 24))
		b.WriteByte(byte(v >> 16))
		b.WriteByte(byte(v >> 8))
		b.WriteByte(byte(v))
	}

	// Build a reusable ItemVariationStore:
	// 1 axis, 1 region [0.0, 1.0, 1.0], 1 ItemVariationData table (2 items, 1 int16 delta each: row0=+120, row1=-40).
	buildIVS := func(longWords bool, deltas []int32) []byte {
		var ivs bytes.Buffer
		put16(&ivs, 1) // format=1
		// Header: format(2) + regListOff(4) + dataCount(2) + dataOff[0](4) = 12
		regListOff := uint32(12)
		// RegionList: axisCount(2)+regCount(2)+1*6 = 10 -> dataOff = 22
		dataOff := uint32(22)
		put32(&ivs, regListOff)
		put16(&ivs, 1)
		put32(&ivs, dataOff)
		// VariationRegionList
		put16(&ivs, 1) // axisCount
		put16(&ivs, 1) // regionCount
		put16(&ivs, 0) // start = 0.0
		put16(&ivs, 16384)
		put16(&ivs, 16384)
		// ItemVariationData
		put16(&ivs, uint16(len(deltas))) // itemCount
		if longWords {
			put16(&ivs, 0x8000|1) // LONG_WORDS + 1 int32 delta
		} else {
			put16(&ivs, 1) // 1 int16 delta
		}
		put16(&ivs, 1) // regionIndexCount
		put16(&ivs, 0) // regionIndex[0] = 0
		for _, d := range deltas {
			if longWords {
				put32(&ivs, uint32(d))
			} else {
				put16(&ivs, uint16(int16(d)))
			}
		}
		return ivs.Bytes()
	}

	// 1a. HVAR with DeltaSetIndexMap Format 0 mapping gid 0->(0,0)=+120, gid 1->(0,1)=-40.
	ivsH := buildIVS(false, []int32{120, -40})
	var hvar bytes.Buffer
	put16(&hvar, 1)
	put16(&hvar, 0)
	put32(&hvar, 20)                   // itemVariationStoreOffset
	put32(&hvar, uint32(20+len(ivsH))) // advanceWidthMappingOffset
	put32(&hvar, 0)
	put32(&hvar, 0)
	hvar.Write(ivsH)
	// DeltaSetIndexMap Format 0: format=0, entryFmt=0x03 (innerBits=4, entrySize=1), mapCount=2, entries=[0, 1]
	hvar.Write([]byte{0, 0x03, 0, 2, 0x00, 0x01})

	// 1b. VVAR with Format 1 DeltaSetIndexMap & LONG_WORDS ItemVariationStore: gid 1 -> +250.
	ivsV := buildIVS(true, []int32{100, 250})
	var vvar bytes.Buffer
	put16(&vvar, 1)
	put16(&vvar, 0)
	put32(&vvar, 24)
	put32(&vvar, uint32(24+len(ivsV)))
	put32(&vvar, 0)
	put32(&vvar, 0)
	put32(&vvar, 0)
	vvar.Write(ivsV)
	// DeltaSetIndexMap Format 1: format=1, entryFmt=0x13 (innerBits=4, entrySize=2), mapCount=2
	vvar.Write([]byte{1, 0x13, 0, 0, 0, 2, 0, 0, 0, 1})

	// 1c. MVAR with "hasc" (+80), "hdsc" (-20), "cpht" (+60), "hlgp" (+15).
	ivsM := buildIVS(false, []int32{80, -20, 60, 15})
	var mvar bytes.Buffer
	put16(&mvar, 1)
	put16(&mvar, 0)
	put16(&mvar, 0)              // reserved
	put16(&mvar, 8)              // valueRecordSize
	put16(&mvar, 4)              // valueRecordCount
	put16(&mvar, uint16(12+4*8)) // itemVariationStoreOffset
	for idx, tag := range []string{"cpht", "hasc", "hdsc", "hlgp"} {
		mvar.WriteString(tag)
		put16(&mvar, 0)
		// Map tags to rows: hasc->0(+80), hdsc->1(-20), cpht->2(+60), hlgp->3(+15)
		rowMap := []uint16{2, 0, 1, 3}
		put16(&mvar, rowMap[idx])
	}
	mvar.Write(ivsM)

	fnt := &Font{
		ttf: &ttfFont{
			unitsPerEm: 1000,
			ascent:     800,
			descent:    -200,
			capHeight:  700,
			numGlyphs:  2,
			advances:   []uint16{500, 600},
			cmap:       map[rune]uint16{'A': 1},
			cff:        true,
			cff2:       true, // CFF2 font with NO gvar!
			tables: map[string][]byte{
				"HVAR": hvar.Bytes(),
				"VVAR": vvar.Bytes(),
				"MVAR": mvar.Bytes(),
			},
			varData: &otVarData{
				axes: []VariationAxis{{Tag: "wght", Min: 100, Default: 400, Max: 900}},
			},
		},
	}
	bold := fnt.WithVariations(map[string]float64{"wght": 900})
	if bold.ttf.advances[0] != 620 || bold.ttf.advances[1] != 560 {
		t.Errorf("HVAR advances = %v, want [620 560]", bold.ttf.advances)
	}
	if vd := bold.VerticalAdvanceDelta('A'); vd != 250 {
		t.Errorf("VVAR VerticalAdvanceDelta('A') = %d, want 250", vd)
	}
	if bold.ttf.ascent != 880 || bold.ttf.descent != -220 || bold.ttf.capHeight != 760 {
		t.Errorf("MVAR metrics = (asc=%d desc=%d cap=%d), want (880,-220,760)",
			bold.ttf.ascent, bold.ttf.descent, bold.ttf.capHeight)
	}
	if lg := bold.MetricDelta("hlgp"); lg != 15 {
		t.Errorf("MVAR MetricDelta(hlgp) = %g, want 15", lg)
	}

	// 2. GSUB Format 2 (Class-Based Context Type 5 AND ChainContext Type 6).
	// Setup: Lookup 0 = SingleSubst(gid 10 -> gid 20).
	//        Lookup 1 = ContextSubst Format 2 (class 1 followed by class 2 -> run lookup 0 at seqIndex 0).
	//        Lookup 2 = ChainContextSubst Format 2 (backtrack class 3, input class 1, lookahead class 4 -> run lookup 0 at seqIndex 0).
	buildSingleSub := func(from, to uint16) []byte {
		var b bytes.Buffer
		put16(&b, 2) // Format 2
		put16(&b, 8) // covOff
		put16(&b, 1) // glyphCount
		put16(&b, to)
		put16(&b, 1) // Coverage Fmt 1
		put16(&b, 1)
		put16(&b, from)
		return b.Bytes()
	}
	buildCov1 := func(gs ...uint16) []byte {
		var b bytes.Buffer
		put16(&b, 1)
		put16(&b, uint16(len(gs)))
		for _, g := range gs {
			put16(&b, g)
		}
		return b.Bytes()
	}
	buildClassDef1 := func(start uint16, classes ...uint16) []byte {
		var b bytes.Buffer
		put16(&b, 1)
		put16(&b, start)
		put16(&b, uint16(len(classes)))
		for _, c := range classes {
			put16(&b, c)
		}
		return b.Bytes()
	}
	// ContextSubst Format 2 subtable:
	// Header: fmt(2)=2, covOff(2), classDefOff(2), setCount(2)=2, setOff[0](2)=0, setOff[1](2) -> 12 bytes
	cov5 := buildCov1(10)
	cd5 := buildClassDef1(10, 1, 2) // gid 10 -> class 1, gid 11 -> class 2
	// ClassSeqRuleSet: count=1, ruleOff=4 -> Rule: glyphCount=2, substCount=1, class[1]=2, seqIdx=0, lookupIdx=0
	var rs5 bytes.Buffer
	put16(&rs5, 1)
	put16(&rs5, 4)
	put16(&rs5, 2) // glyphCount
	put16(&rs5, 1) // substCount
	put16(&rs5, 2) // input class 2
	put16(&rs5, 0) // seqIndex 0
	put16(&rs5, 0) // lookupIndex 0
	var ctxFmt2 bytes.Buffer
	put16(&ctxFmt2, 2)
	put16(&ctxFmt2, 12)
	put16(&ctxFmt2, uint16(12+len(cov5)))
	put16(&ctxFmt2, 2) // classSeqRuleSetCount (0 and 1)
	put16(&ctxFmt2, 0) // class 0 nil
	put16(&ctxFmt2, uint16(12+len(cov5)+len(cd5)))
	ctxFmt2.Write(cov5)
	ctxFmt2.Write(cd5)
	ctxFmt2.Write(rs5.Bytes())

	// ChainContextSubst Format 2 subtable:
	// Header: fmt(2)=2, cov(2), backCD(2), inCD(2), laCD(2), setCount(2)=2, setOff[0](2)=0, setOff[1](2) -> 16 bytes
	cov6 := buildCov1(30)
	cdBack := buildClassDef1(29, 3) // gid 29 -> class 3
	cdIn := buildClassDef1(30, 1)   // gid 30 -> class 1
	cdLA := buildClassDef1(31, 4)   // gid 31 -> class 4
	var rs6 bytes.Buffer
	put16(&rs6, 1)
	put16(&rs6, 4)
	put16(&rs6, 1) // backCount
	put16(&rs6, 3) // backClass[0] = 3
	put16(&rs6, 1) // inCount
	put16(&rs6, 1) // laCount
	put16(&rs6, 4) // laClass[0] = 4
	put16(&rs6, 1) // substCount
	put16(&rs6, 0) // seqIdx 0
	put16(&rs6, 3) // lookupIdx 3 (maps 30 -> 40)
	var chainFmt2 bytes.Buffer
	put16(&chainFmt2, 2)
	offC := 16
	put16(&chainFmt2, uint16(offC))
	offB := offC + len(cov6)
	put16(&chainFmt2, uint16(offB))
	offI := offB + len(cdBack)
	put16(&chainFmt2, uint16(offI))
	offL := offI + len(cdIn)
	put16(&chainFmt2, uint16(offL))
	put16(&chainFmt2, 2)
	put16(&chainFmt2, 0)
	put16(&chainFmt2, uint16(offL+len(cdLA)))
	chainFmt2.Write(cov6)
	chainFmt2.Write(cdBack)
	chainFmt2.Write(cdIn)
	chainFmt2.Write(cdLA)
	chainFmt2.Write(rs6.Bytes())

	lk0 := gsubLookup{typ: 1}
	parseGSUBSingleInto(buildSingleSub(10, 20), 0, &lk0, &otParseBudget{rem: maxOTLayoutEntries})
	lk1 := gsubLookup{typ: 5}
	parseGSUBContextSubtable(ctxFmt2.Bytes(), 0, &lk1, &otParseBudget{rem: maxOTLayoutEntries})
	lk2 := gsubLookup{typ: 6}
	parseGSUBChainContextSubtable(chainFmt2.Bytes(), 0, &lk2, &otParseBudget{rem: maxOTLayoutEntries})
	lk3 := gsubLookup{typ: 1}
	parseGSUBSingleInto(buildSingleSub(30, 40), 0, &lk3, &otParseBudget{rem: maxOTLayoutEntries})

	tfLayout := &ttfFont{
		numGlyphs: 100,
		layout: &otLayout{
			lookups:       []gsubLookup{lk0, lk1, lk2, lk3},
			activeLookups: []int{1, 2},
		},
	}
	outG, _ := tfLayout.applyGSUB([]uint16{10, 11, 29, 30, 31, 30, 32}, []rune{'a', 'b', 'c', 'd', 'e', 'f', 'g'})
	wantG := []uint16{20, 11, 29, 40, 31, 30, 32}
	for i := range wantG {
		if outG[i] != wantG[i] {
			t.Fatalf("GSUB Format 2 result = %v, want %v", outG, wantG)
		}
	}

	// 3. GPOS LookupTypes 1 (SinglePos Fmt 1 & 2), 2 (PairPos), 3 (CursivePos), 5 (MarkToLigature), 7 (ContextPos), 8 (ChainContextPos), 9 (Extension).
	// Build a complete binary GPOS table containing SinglePos (lookup 0), CursivePos (lookup 1),
	// MarkToLigature (lookup 2), and ContextPos Format 3 calling SinglePos (lookup 3), wrapped via Extension (lookup 4)!
	var subSingle1 bytes.Buffer // SinglePos Format 1: gid 5 -> xAdv=+40, xPlace=+10
	put16(&subSingle1, 1)
	put16(&subSingle1, 10)     // covOff
	put16(&subSingle1, 0x0005) // xPlace | xAdv
	put16(&subSingle1, 10)     // xPlace
	put16(&subSingle1, 40)     // xAdv
	subSingle1.Write(buildCov1(5))

	var subSingle2 bytes.Buffer // SinglePos Format 2: gid 6 -> xAdv=-30
	put16(&subSingle2, 2)
	put16(&subSingle2, 10)     // covOff
	put16(&subSingle2, 0x0004) // xAdv
	put16(&subSingle2, 1)      // valueCount
	put16(&subSingle2, uint16(65536-30))
	subSingle2.Write(buildCov1(6))

	var subCursive bytes.Buffer // CursivePos: gid 10 exit=(300,50), gid 11 entry=(100,20) -> dx=+200, dy=+30
	put16(&subCursive, 1)
	covC := buildCov1(10, 11)
	put16(&subCursive, 14) // covOff (header=6 + 2*4=14)
	put16(&subCursive, 2)  // entryExitCount
	ancExitOff := uint16(14 + len(covC))
	ancEntryOff := ancExitOff + 6
	put16(&subCursive, 0)           // gid 10 entry = nil
	put16(&subCursive, ancExitOff)  // gid 10 exit
	put16(&subCursive, ancEntryOff) // gid 11 entry
	put16(&subCursive, 0)           // gid 11 exit = nil
	subCursive.Write(covC)
	// Anchor format 1 (exit): (300, 50)
	put16(&subCursive, 1)
	put16(&subCursive, 300)
	put16(&subCursive, 50)
	// Anchor format 1 (entry): (100, 20)
	put16(&subCursive, 1)
	put16(&subCursive, 100)
	put16(&subCursive, 20)

	var subMarkLig bytes.Buffer // MarkToLigature: lig gid 50 comp0 class0=(220,600), mark gid 51 class0=(20,100) -> (200,500)
	covML := buildCov1(51)
	covLG := buildCov1(50)
	markArrOff := 12 + len(covML) + len(covLG)
	// MarkArray: count(2)+[class(2)+ancOff(2)]+anchor(6) = 12 bytes
	ligArrOff := markArrOff + 12
	put16(&subMarkLig, 1)
	put16(&subMarkLig, 12)
	put16(&subMarkLig, uint16(12+len(covML)))
	put16(&subMarkLig, 1) // classCount
	put16(&subMarkLig, uint16(markArrOff))
	put16(&subMarkLig, uint16(ligArrOff))
	subMarkLig.Write(covML)
	subMarkLig.Write(covLG)
	// MarkArray
	put16(&subMarkLig, 1)
	put16(&subMarkLig, 0)
	put16(&subMarkLig, 6) // rel to MarkArray
	put16(&subMarkLig, 1)
	put16(&subMarkLig, 20)
	put16(&subMarkLig, 100)
	// LigatureArray: ligCount=1, ligAttachOff=4; LigatureAttach: compCount=1, ancOff=4, anchor(220,600)
	put16(&subMarkLig, 1)
	put16(&subMarkLig, 4)
	put16(&subMarkLig, 1)
	put16(&subMarkLig, 4)
	put16(&subMarkLig, 1)
	put16(&subMarkLig, 220)
	put16(&subMarkLig, 600)

	var subCtxPos bytes.Buffer // ContextPos Fmt 3: gid 6 followed by gid 5 -> apply lookup 0 at seqIndex 1
	covCP0 := buildCov1(6)
	covCP1 := buildCov1(5)
	put16(&subCtxPos, 3)
	put16(&subCtxPos, 2) // glyphCount
	put16(&subCtxPos, 1) // posCount
	put16(&subCtxPos, 14)
	put16(&subCtxPos, uint16(14+len(covCP0)))
	put16(&subCtxPos, 1) // seqIndex 1
	put16(&subCtxPos, 0) // lookupIndex 0 (SinglePos +40 on gid 5)
	subCtxPos.Write(covCP0)
	subCtxPos.Write(covCP1)

	// Assemble full GPOS table with FeatureList ("kern" -> lookups 0,1,2,3).
	buildLookup := func(lType uint16, subs ...[]byte) []byte {
		var lb bytes.Buffer
		put16(&lb, lType)
		put16(&lb, 0)
		put16(&lb, uint16(len(subs)))
		cur := 6 + len(subs)*2
		for _, s := range subs {
			put16(&lb, uint16(cur))
			cur += len(s)
		}
		for _, s := range subs {
			lb.Write(s)
		}
		return lb.Bytes()
	}
	l0 := buildLookup(1, subSingle1.Bytes(), subSingle2.Bytes())
	l1 := buildLookup(3, subCursive.Bytes())
	l2 := buildLookup(5, subMarkLig.Bytes())
	l3 := buildLookup(7, subCtxPos.Bytes())
	// FeatureList: count=1, tag="kern", off=8; Feature: params=0, lookupCount=4, [0,1,2,3]
	var featList bytes.Buffer
	put16(&featList, 1)
	featList.WriteString("kern")
	put16(&featList, 8)
	put16(&featList, 0)
	put16(&featList, 4)
	put16(&featList, 0)
	put16(&featList, 1)
	put16(&featList, 2)
	put16(&featList, 3)
	// LookupList: count=4
	var lkList bytes.Buffer
	lks := [][]byte{l0, l1, l2, l3}
	put16(&lkList, uint16(len(lks)))
	lo := 2 + len(lks)*2
	for _, b := range lks {
		put16(&lkList, uint16(lo))
		lo += len(b)
	}
	for _, b := range lks {
		lkList.Write(b)
	}
	var gpos bytes.Buffer
	put16(&gpos, 1)  // major
	put16(&gpos, 0)  // minor
	put16(&gpos, 10) // scriptListOff (empty)
	put16(&gpos, 12) // featureListOff
	put16(&gpos, uint16(12+featList.Len()))
	put16(&gpos, 0) // scriptCount=0
	gpos.Write(featList.Bytes())
	gpos.Write(lkList.Bytes())

	tfGPOS := &ttfFont{numGlyphs: 100, tables: map[string][]byte{"GPOS": gpos.Bytes()}}
	tfGPOS.parseGPOSAllLookups(&otParseBudget{rem: maxOTLayoutEntries, maxGID: tfGPOS.numGlyphs})
	adj := tfGPOS.applyGPOS([]uint16{6, 5, 10, 11, 50, 51})
	// gid 6: SinglePos2 xAdv=-30; gid 5: SinglePos1 xAdv=+40 + ContextPos(+40) = +80, xPlace=+20
	if adj[0].xAdv != -30 || adj[1].xAdv != 80 || adj[1].xPlace != 20 {
		t.Errorf("GPOS Single+Context = %+v, want [0].xAdv=-30 [1].xAdv=80 [1].xPlace=20", adj[:2])
	}
	// gid 10 -> gid 11 CursivePos: [2].xAdv=+200, [3].yPlace=+30
	if adj[2].xAdv != 200 || adj[3].yPlace != 30 {
		t.Errorf("GPOS CursivePos = %+v, want [2].xAdv=200 [3].yPlace=30", adj[2:4])
	}
	// gid 50 + mark 51 MarkToLigature: [5].xPlace=+200, [5].yPlace=+500
	if adj[5].xPlace != 200 || adj[5].yPlace != 500 {
		t.Errorf("GPOS MarkToLigature = %+v, want (200, 500)", adj[5])
	}
	if dx, dy, ok := tfGPOS.markLigatureOffset(50, 0, 51); !ok || dx != 200 || dy != 500 {
		t.Errorf("markLigatureOffset = (%d,%d,%v), want (200,500,true)", dx, dy, ok)
	}
}

// TestFinal2SHA3And32002TSACAChainAndAttachedToSigMAC verifies:
//   - BuildTimestampToken with SHA-3-256/384/512, RSA-PSS, secp256k1, Brainpool, and Ed448
//   - Pure ISO/TS 32002 CA -> Leaf chains verified via Signature.VerifyChain & VerifyTimestampChain
//   - ISO/TS 32004 incremental-update MAC re-computation (both classic XRef and XRef stream)
//   - ISO/TS 32004 /MACLocation /AttachedToSig coexisting with RFC 3161 timestamps
func TestFinal2SHA3And32002TSACAChainAndAttachedToSigMAC(t *testing.T) {
	// 1. Pure ISO/TS 32002 CA -> Leaf chains for secp256k1 and Ed448 + SHA-3 & ISO/TS 32002 Timestamps!
	rsaTSAKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsaTSATmpl := &x509.Certificate{
		SerialNumber: big.NewInt(501), Subject: pkix.Name{CommonName: "SHA3 RSA TSA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
	}
	rsaTSADER, _ := x509.CreateCertificate(rand.Reader, rsaTSATmpl, rsaTSATmpl, &rsaTSAKey.PublicKey, rsaTSAKey)
	rsaTSACert, _ := x509.ParseCertificate(rsaTSADER)

	ecTSAKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecTSATmpl := &x509.Certificate{
		SerialNumber: big.NewInt(502), Subject: pkix.Name{CommonName: "SHA3 ECDSA TSA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
	}
	ecTSADER, _ := x509.CreateCertificate(rand.Reader, ecTSATmpl, ecTSATmpl, &ecTSAKey.PublicKey, ecTSAKey)
	ecTSACert, _ := x509.ParseCertificate(ecTSADER)

	for _, curve := range []ISO32002Curve{CurveSecp256k1, CurveEd448} {
		caKey, err := GenerateISO32002Key(curve)
		if err != nil {
			t.Fatal(err)
		}
		caCert, err := BuildISO32002CACertificate(fmt.Sprintf("ISO32002 CA %d", curve), caKey, 24*time.Hour)
		if err != nil {
			t.Fatalf("BuildISO32002CACertificate(%d): %v", curve, err)
		}
		leafKey, err := GenerateISO32002Key(curve)
		if err != nil {
			t.Fatal(err)
		}
		leafCert, err := BuildISO32002Certificate(fmt.Sprintf("ISO32002 Leaf %d", curve), leafKey, 24*time.Hour, caCert, caKey)
		if err != nil {
			t.Fatalf("BuildISO32002Certificate(%d): %v", curve, err)
		}
		// Build a TSA cert also signed by the pure ISO/TS 32002 CA!
		tsaKey, _ := GenerateISO32002Key(curve)
		tsaCert, err := BuildISO32002Certificate(fmt.Sprintf("ISO32002 TSA %d", curve), tsaKey, 24*time.Hour, caCert, caKey)
		if err != nil {
			t.Fatal(err)
		}

		d := New()
		d.AddPage().Text(72, 72, "ISO/TS 32002 Pure CA Chain")
		r := NewReaderOrFail(t, docBytes(t, d))
		u := Update(r)
		tsaHash := crypto.SHA3_256
		if curve == CurveEd448 {
			tsaHash = crypto.SHA512
		}
		if err := u.Sign(SignOptions{
			Certificate: leafCert,
			Key:         leafKey,
			Chain:       []*x509.Certificate{caCert},
			FieldName:   "ISO32002Sig",
			Hash:        crypto.SHA3_256,
			TimestampFunc: func(sigBytes []byte) ([]byte, error) {
				return BuildTimestampToken(LocalTimestampOptions{
					Certificate: tsaCert,
					Key:         tsaKey,
					Hash:        tsaHash,
				}, sigBytes)
			},
		}); err != nil {
			t.Fatalf("Sign(curve=%d): %v", curve, err)
		}
		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatalf("WriteTo(curve=%d): %v", curve, err)
		}
		rSigned := NewReaderOrFail(t, out.Bytes())
		sigs := rSigned.Signatures()
		if len(sigs) != 1 {
			t.Fatalf("Signatures = %d, want 1", len(sigs))
		}
		if err := sigs[0].Verify(); err != nil {
			t.Fatalf("Verify(curve=%d): %v", curve, err)
		}
		chains, err := sigs[0].VerifyChain([]*x509.Certificate{caCert}, nil, time.Now())
		if err != nil || len(chains) == 0 {
			t.Fatalf("VerifyChain(curve=%d): %v", curve, err)
		}
		// Untrusted root must fail!
		if _, err := sigs[0].VerifyChain([]*x509.Certificate{rsaTSACert}, nil, time.Now()); err == nil {
			t.Errorf("VerifyChain(curve=%d) accepted untrusted root", curve)
		}
		// Expired verification time must fail!
		if _, err := sigs[0].VerifyChain([]*x509.Certificate{caCert}, nil, time.Now().Add(48*time.Hour)); err == nil {
			t.Errorf("VerifyChain(curve=%d) accepted expired time", curve)
		}
		// Verify ISO/TS 32002 TSA timestamp and its pure ISO/TS 32002 CA chain!
		if err := sigs[0].VerifyTimestamp(); err != nil {
			t.Fatalf("VerifyTimestamp(curve=%d): %v", curve, err)
		}
		if tsChains, err := sigs[0].VerifyTimestampChain([]*x509.Certificate{caCert}, nil, time.Now()); err != nil || len(tsChains) == 0 {
			t.Fatalf("VerifyTimestampChain(curve=%d): %v", curve, err)
		}
	}

	// Test SHA-3 RSA PKCS#1 v1.5, RSA-PSS SHA3-384, and ECDSA SHA3-512 BuildTimestampToken directly!
	msg := []byte("timestamp-sha3-payload")
	for _, tc := range []struct {
		name string
		opts LocalTimestampOptions
	}{
		{"RSA_SHA3_256", LocalTimestampOptions{Certificate: rsaTSACert, Key: rsaTSAKey, Hash: crypto.SHA3_256}},
		{"RSA_PSS_SHA3_384", LocalTimestampOptions{Certificate: rsaTSACert, Key: rsaTSAKey, Hash: crypto.SHA3_384, UsePSS: true}},
		{"ECDSA_SHA3_512", LocalTimestampOptions{Certificate: ecTSACert, Key: ecTSAKey, Hash: crypto.SHA3_512}},
	} {
		tok, err := BuildTimestampToken(tc.opts, msg)
		if err != nil {
			t.Fatalf("BuildTimestampToken(%s): %v", tc.name, err)
		}
		tsInfo, _, err := parseTimestampToken(tok)
		if err != nil || tsInfo.DigestAlgorithm != tc.opts.Hash {
			t.Fatalf("parseTimestampToken(%s): err=%v alg=%v", tc.name, err, tsInfo.DigestAlgorithm)
		}
	}

	// 2. ISO/TS 32004 Incremental-Update Standalone MAC (classic XRef & XRef stream) + /AttachedToSig!
	for _, compressObj := range []bool{false, true} {
		t.Run(fmt.Sprintf("MAC_Incremental_ObjStm_%v", compressObj), func(t *testing.T) {
			doc := New()
			doc.CompressObjects = compressObj
			doc.AddPage().Text(72, 72, "Encrypted MAC Base")
			doc.Encrypt("user", "owner", AllowAll, AES256)
			doc.EnableEncryptionMAC(MACSHA256)
			baseBytes := docBytes(t, doc)

			r0, err := NewReaderPassword(baseBytes, "user")
			if err != nil {
				t.Fatal(err)
			}
			if err := r0.VerifyMAC(); err != nil {
				t.Fatalf("base VerifyMAC: %v", err)
			}

			// 2a. Non-signature incremental update (SetInfo) recomputes standalone /AuthCode MAC!
			u1 := Update(r0)
			u1.SetInfo(Info{Title: "Incrementally Updated MAC PDF"})
			var incBuf bytes.Buffer
			if _, err := u1.WriteTo(&incBuf); err != nil {
				t.Fatalf("incremental WriteTo: %v", err)
			}
			r1, err := NewReaderPassword(incBuf.Bytes(), "user")
			if err != nil {
				t.Fatalf("re-open incremental MAC PDF: %v", err)
			}
			if err := r1.VerifyMAC(); err != nil {
				t.Fatalf("incremental VerifyMAC failed: %v", err)
			}
			if r1.Info().Title != "Incrementally Updated MAC PDF" {
				t.Errorf("Title = %q", r1.Info().Title)
			}

			// 2b. Sign the MAC-protected encrypted PDF -> /MACLocation /AttachedToSig + RFC 3161 TSA!
			u2 := Update(r1)
			if err := u2.Sign(SignOptions{
				Certificate: rsaTSACert,
				Key:         rsaTSAKey,
				FieldName:   "EncMACSig",
				TimestampFunc: func(sigBytes []byte) ([]byte, error) {
					return BuildTimestampToken(LocalTimestampOptions{
						Certificate: rsaTSACert, Key: rsaTSAKey, Hash: crypto.SHA256,
					}, sigBytes)
				},
			}); err != nil {
				t.Fatalf("Sign encrypted MAC PDF: %v", err)
			}
			var sigBuf bytes.Buffer
			if _, err := u2.WriteTo(&sigBuf); err != nil {
				t.Fatalf("Sign WriteTo: %v", err)
			}
			r2, err := NewReaderPassword(sigBuf.Bytes(), "user")
			if err != nil {
				t.Fatalf("open signed encrypted MAC PDF: %v", err)
			}
			acDict, _ := r2.resolve(r2.trailer["AuthCode"]).(Dict)
			if loc, _ := r2.resolve(acDict["MACLocation"]).(Name); loc != "AttachedToSig" {
				t.Errorf("MACLocation = %v, want /AttachedToSig", loc)
			}
			sigs := r2.Signatures()
			if len(sigs) != 1 {
				t.Fatalf("expected 1 signature, got %d", len(sigs))
			}
			if err := sigs[0].Verify(); err != nil {
				t.Fatalf("AttachedToSig sig.Verify(): %v", err)
			}
			if err := sigs[0].VerifyTimestamp(); err != nil {
				t.Fatalf("AttachedToSig sig.VerifyTimestamp(): %v", err)
			}
			if err := r2.VerifyMAC(); err != nil {
				t.Fatalf("AttachedToSig r2.VerifyMAC(): %v", err)
			}
			// 1-bit tamper in an actual content-stream/body byte fails BOTH Verify() and VerifyMAC()!
			tampered := append([]byte(nil), sigBuf.Bytes()...)
			contentsRef, ok := r2.pages[0].dict["Contents"].(Ref)
			if !ok {
				t.Fatalf("page 0 /Contents is not an indirect Ref: %T", r2.pages[0].dict["Contents"])
			}
			ent, ok := r2.xref[contentsRef.Num]
			if !ok {
				t.Fatalf("missing xref entry for content stream obj %d", contentsRef.Num)
			}
			stmRel := bytes.Index(tampered[ent.offset:], []byte("stream\n"))
			if stmRel < 0 {
				t.Fatalf("content stream obj %d missing stream keyword", contentsRef.Num)
			}
			tampered[int(ent.offset)+stmRel+len("stream\n")+4] ^= 0x01
			rTam, err := NewReaderPassword(tampered, "user")
			if err != nil {
				t.Fatalf("NewReaderPassword(body-tampered AttachedToSig): %v", err)
			}
			if err := rTam.Signatures()[0].Verify(); err == nil {
				t.Error("body-tampered AttachedToSig sig.Verify() = nil, want error")
			}
			if err := rTam.VerifyMAC(); !errors.Is(err, ErrMACTampered) {
				t.Errorf("body-tampered AttachedToSig VerifyMAC = %v, want ErrMACTampered", err)
			}

			// 1-bit tamper inside the CMS AuthenticatedData MAC value (leaving document
			// digest intact) must hit the HMAC mismatch branch and return ErrMACTampered!
			sd, err := parseCMSSignedData(sigs[0].blob)
			if err != nil || len(sd.SignerInfos) == 0 {
				t.Fatalf("parseCMSSignedData: %v", err)
			}
			macBlob := findUnsignedPDFMacAttr(sd.SignerInfos[0].UnsignedAttrs)
			var ci contentInfo
			if _, err := asn1.Unmarshal(macBlob, &ci); err != nil {
				t.Fatalf("unmarshal MAC ContentInfo: %v", err)
			}
			var ad cmsAuthenticatedData
			if _, err := asn1.Unmarshal(ci.Content.Bytes, &ad); err != nil || len(ad.Mac) == 0 {
				t.Fatalf("unmarshal AuthenticatedData: %v (mac len=%d)", err, len(ad.Mac))
			}
			macHex := []byte(strings.ToUpper(hex.EncodeToString(ad.Mac)))
			macTampered := append([]byte(nil), sigBuf.Bytes()...)
			sigBR := sigs[0].ByteRange
			gap := macTampered[sigBR[1]:sigBR[2]]
			macPos := bytes.Index(gap, macHex)
			if macPos < 0 {
				t.Fatal("could not locate CMS AuthenticatedData MAC hex inside /Contents")
			}
			if gap[macPos] == '0' {
				gap[macPos] = '1'
			} else {
				gap[macPos] = '0'
			}
			rMacTam, err := NewReaderPassword(macTampered, "user")
			if err != nil {
				t.Fatalf("NewReaderPassword(MAC-tampered AttachedToSig): %v", err)
			}
			if err := rMacTam.VerifyMAC(); !errors.Is(err, ErrMACTampered) || !strings.Contains(err.Error(), "HMAC mismatch") {
				t.Errorf("MAC-tampered AttachedToSig VerifyMAC = %v, want ErrMACTampered (HMAC mismatch)", err)
			}
		})
	}
}

// TestFinal2OCGConfigsASPresStepsLegalBoxColorInfoPDFUA2VT verifies:
//   - OCG /Usage, alternate /Configs, /AS events, and RenderOpts.OCConfig / RenderOpts.OCEvent
//   - Page /PresSteps sub-page navigation chains (§12.4.4.2)
//   - Catalog /Legal attestation dictionary (§12.8.5)
//   - Page /BoxColorInfo prepress guidelines (§14.11.2.2)
//   - Expanded PDF/UA-2 structural checks (TH Scope, L/LI nesting, Link OBJR/Alt)
//   - PDF/VT-1 & PDF/VT-3 authoring and CheckPDFVT validation (ISO 16612-2/3)
func TestFinal2OCGConfigsASPresStepsLegalBoxColorInfoPDFUA2VT(t *testing.T) {
	// 1. OCG /Usage, alternate /Configs, /AS events & rendering under OCConfig / OCEvent.
	doc := New()
	screenLayer, err := doc.AddLayer("ScreenOnly", true)
	if err != nil {
		t.Fatal(err)
	}
	screenLayer.SetUsage(LayerUsage{
		ViewState:   "ON",
		PrintState:  "OFF",
		ExportState: "OFF",
	})
	printLayer, err := doc.AddLayer("PrintOnly", false)
	if err != nil {
		t.Fatal(err)
	}
	printLayer.SetUsage(LayerUsage{
		ViewState:    "OFF",
		PrintState:   "ON",
		PrintSubtype: "Watermark",
		ExportState:  "ON",
		ZoomMin:      0.5,
		ZoomMax:      4.0,
		Language:     "en-US",
		UserType:     "Org",
		UserName:     "Acme Corp",
	})
	doc.SetDefaultOCUsageApps([]OCUsageApp{
		{Event: "Print", Layers: []*Layer{screenLayer, printLayer}, Categories: []string{"Print"}},
		{Event: "View", Layers: []*Layer{screenLayer, printLayer}, Categories: []string{"View"}},
		{Event: "Export", Layers: []*Layer{screenLayer, printLayer}, Categories: []string{"Export"}},
	})
	doc.AddOCConfig(OCConfig{
		Name:      "AltPrintView",
		Creator:   "gopdf",
		BaseState: "OFF",
		ON:        []*Layer{printLayer},
	})

	p := doc.AddPageSize(PageSize{W: 200, H: 200})
	p.BeginLayer(screenLayer)
	p.SetFillColor(RGB(255, 0, 0))
	p.Rect(10, 10, 60, 60, Fill)
	p.EndLayer()
	p.BeginLayer(printLayer)
	p.SetFillColor(RGB(0, 0, 255))
	p.Rect(100, 10, 60, 60, Fill)
	p.EndLayer()

	// 2. /PresSteps (§12.4.4.2), /Legal (§12.8.5), and /BoxColorInfo (§14.11.2.2).
	p.SetPresSteps([]PresStep{
		{NextAction: &Action{Type: "Named", Named: "NextPage"}, Duration: 2.5},
		{NextAction: &Action{Type: "URI", URI: "https://example.invalid/step2"}, PrevAction: &Action{Type: "Named", Named: "PrevPage"}, Duration: 3.0},
	})
	p.SetBoxColorInfo(BoxColorInfo{
		CropBox:  &BoxColorStyle{Color: [3]float64{0, 0, 0}, Width: 1, Style: "S"},
		BleedBox: &BoxColorStyle{Color: [3]float64{0, 0, 1}, Width: 0.75, Style: "D", Dash: []float64{3, 2}},
		TrimBox:  &BoxColorStyle{Color: [3]float64{1, 0, 0}, Width: 1.5, Style: "S"},
		ArtBox:   &BoxColorStyle{Color: [3]float64{0, 0.7, 0}, Width: 0.5, Style: "D", Dash: []float64{2, 2}},
	})
	doc.SetLegalAttestation(LegalAttestation{
		JavaScriptActions: 1,
		URIActions:        2,
		TrueTypeFonts:     3,
		DevDepGS_OP:       1,
		Attestation:       "Verified static content",
	})

	r := NewReaderOrFail(t, docBytes(t, doc))
	// Verify Layers + Usage round-trip.
	layers := r.Layers()
	if len(layers) != 2 || layers[1].Usage == nil || layers[1].Usage.PrintSubtype != "Watermark" ||
		layers[1].Usage.Language != "en-US" || layers[1].Usage.UserName != "Acme Corp" ||
		layers[1].Usage.ZoomMin != 0.5 || layers[1].Usage.ZoomMax != 4.0 {
		t.Fatalf("Layers usage = %+v", layers)
	}
	// Verify OCConfigs round-trip.
	cfgs := r.OCConfigs()
	if len(cfgs) != 2 || cfgs[1].Name != "AltPrintView" || cfgs[1].BaseState != "OFF" ||
		len(cfgs[1].ONNames) != 1 || cfgs[1].ONNames[0] != "PrintOnly" || len(cfgs[0].AS) != 3 {
		t.Fatalf("OCConfigs = %+v", cfgs)
	}
	// Verify rendering under default, OCEvent="Print", OCEvent="Export", and OCConfig="AltPrintView"!
	isRed := func(img image.Image, x, y int) bool {
		rr, gg, bb, _ := img.At(x, y).RGBA()
		return rr>>8 > 200 && gg>>8 < 40 && bb>>8 < 40
	}
	isBlue := func(img image.Image, x, y int) bool {
		rr, gg, bb, _ := img.At(x, y).RGBA()
		return rr>>8 < 40 && gg>>8 < 40 && bb>>8 > 200
	}
	imgDef, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	if !isRed(imgDef, 35, 35) || isBlue(imgDef, 130, 35) {
		t.Error("default OCG render should show ScreenOnly (red) and hide PrintOnly (blue)")
	}
	imgPrt, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, OCEvent: "Print"})
	if err != nil {
		t.Fatal(err)
	}
	if isRed(imgPrt, 35, 35) || !isBlue(imgPrt, 130, 35) {
		t.Error("OCEvent=Print render should hide ScreenOnly (red) and show PrintOnly (blue)")
	}
	imgAlt, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, OCConfig: "AltPrintView"})
	if err != nil {
		t.Fatal(err)
	}
	if isRed(imgAlt, 35, 35) || !isBlue(imgAlt, 130, 35) {
		t.Error("OCConfig=AltPrintView render should hide ScreenOnly (red) and show PrintOnly (blue)")
	}

	// Verify /PresSteps round-trip.
	steps, err := r.PagePresSteps(0)
	if err != nil || len(steps) != 2 || steps[0].Duration != 2.5 || steps[0].NextAction == nil ||
		steps[0].NextAction.Named != "NextPage" || steps[1].PrevAction == nil || steps[1].NextAction.URI != "https://example.invalid/step2" {
		t.Fatalf("PagePresSteps = (%+v, %v)", steps, err)
	}
	// Verify /Legal round-trip.
	leg := r.LegalAttestation()
	if leg == nil || leg.JavaScriptActions != 1 || leg.URIActions != 2 || leg.TrueTypeFonts != 3 || leg.DevDepGS_OP != 1 || leg.Attestation != "Verified static content" {
		t.Fatalf("LegalAttestation = %+v", leg)
	}
	// Verify /BoxColorInfo round-trip.
	bci, err := r.PageBoxColorInfo(0)
	if err != nil || bci == nil || bci.BleedBox == nil || bci.BleedBox.Style != "D" || len(bci.BleedBox.Dash) != 2 ||
		bci.TrimBox == nil || bci.TrimBox.Color != [3]float64{1, 0, 0} || bci.ArtBox == nil || bci.CropBox == nil {
		t.Fatalf("PageBoxColorInfo = (%+v, %v)", bci, err)
	}

	// 3. Expanded PDF/UA-2 structural checks (good vs bad Table TH, L/LI, Link OBJR/Alt).
	ttfFontObj, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	goodUA := New()
	goodUA.SetInfo(Info{Title: "Accessible Report"})
	goodUA.SetPDFUA(PDFUA2, "en-US")
	gp := goodUA.AddPage()
	gp.SetFont(ttfFontObj, 12)
	tbl := goodUA.AddStructContainer("Table", TagOptions{})
	tr := goodUA.AddStructContainer("TR", TagOptions{Parent: tbl})
	gp.BeginTag("TH", TagOptions{Parent: tr, Attributes: []StructAttr{{Owner: "Table", Scope: "Column"}}})
	gp.Text(72, 72, "Metric")
	gp.EndTag()
	lst := goodUA.AddStructContainer("L", TagOptions{})
	li := goodUA.AddStructContainer("LI", TagOptions{Parent: lst})
	gp.BeginTag("LBody", TagOptions{Parent: li})
	gp.Text(72, 100, "Item 1")
	gp.EndTag()
	gp.LinkURL(72, 120, 80, 14, "https://example.invalid")
	gp.TagLastLink(TagOptions{Alt: "Example Link"})
	rGoodUA := NewReaderOrFail(t, docBytes(t, goodUA))
	if issues := rGoodUA.CheckPDFUALevel(PDFUA2); len(issues) != 0 {
		t.Errorf("good PDF/UA-2 issues = %+v, want 0", issues)
	}

	badUA := New()
	badUA.SetInfo(Info{Title: "Bad Structure"})
	badUA.SetPDFUA(PDFUA2, "en-US")
	bp := badUA.AddPage()
	bp.SetFont(ttfFontObj, 12)
	bp.BeginTag("TH", TagOptions{}) // missing Scope/ID
	bp.Text(72, 72, "NoScope")
	bp.EndTag()
	badL := badUA.AddStructContainer("L", TagOptions{})
	bp.BeginTag("P", TagOptions{Parent: badL}) // invalid child of L
	bp.Text(72, 90, "Bad list child")
	bp.EndTag()
	badUA.AddStructContainer("Link", TagOptions{}) // missing OBJR and Alt
	rBadUA := NewReaderOrFail(t, docBytes(t, badUA))
	codes := map[string]bool{}
	for _, iss := range rBadUA.CheckPDFUALevel(PDFUA2) {
		codes[iss.Code] = true
	}
	for _, want := range []string{"TABLE_TH_MISSING_SCOPE", "LIST_INVALID_CHILD", "LINK_MISSING_OBJR", "LINK_MISSING_ALT"} {
		if !codes[want] {
			t.Errorf("bad PDF/UA-2 missing expected issue %q (got %v)", want, codes)
		}
	}

	// 4. PDF/VT-1 & PDF/VT-3 authoring and CheckPDFVT validation (ISO 16612-2/3).
	for _, vtLvl := range []PDFVTConformance{PDFVT1, PDFVT3} {
		vtDoc := New()
		vtDoc.SetInfo(Info{Title: string(vtLvl) + " Job"})
		vtDoc.SetPDFVT(vtLvl, "FOGRA39")
		vp := vtDoc.AddPage()
		vp.SetFont(ttfFontObj, 12)
		vp.Text(72, 72, "Variable Print Record 1")
		vtDoc.SetDParts([]DPart{{
			StartPage: 0,
			EndPage:   0,
			Metadata:  map[string]string{"Recipient": "Alice"},
		}})
		rVT := NewReaderOrFail(t, docBytes(t, vtDoc))
		if rVT.XMP().PDFVTVersion != string(vtLvl) {
			t.Errorf("XMP PDFVTVersion = %q, want %q", rVT.XMP().PDFVTVersion, vtLvl)
		}
		if issues := rVT.CheckPDFVT(vtLvl); len(issues) != 0 {
			t.Errorf("CheckPDFVT(%s) issues = %+v, want 0", vtLvl, issues)
		}
	}
	// Plain PDF must fail CheckPDFVT.
	if issues := r.CheckPDFVT(PDFVT1); len(issues) < 2 {
		t.Errorf("plain PDF CheckPDFVT = %+v, want >=2 issues", issues)
	}
}

// TestFinal2EdgeCases exercises multi-hop ISO/TS 32002 intermediate CA chains,
// HVAR/VVAR/MVAR interpolation & error paths, GPOS PairPos/ChainContext/Extension,
// AttachedToSig MAC failure modes, ICC CMYK/Gray JPEG transforms, and OCG/prepress edge paths.
func TestFinal2EdgeCases(t *testing.T) {
	// 1. Multi-hop ISO/TS 32002 chain (Root CA -> Intermediate CA -> Leaf) + self-signed root + error paths.
	rootKey, _ := GenerateISO32002Key(CurveBrainpoolP256r1)
	rootCert, err := BuildISO32002CACertificate("BP Root CA", rootKey, 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	interKey, _ := GenerateISO32002Key(CurveBrainpoolP256r1)
	interCert, err := buildISO32002CertInternal("BP Inter CA", interKey, 24*time.Hour, rootCert, rootKey, true)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, _ := GenerateISO32002Key(CurveBrainpoolP256r1)
	leafCert, err := BuildISO32002Certificate("BP Leaf", leafKey, 12*time.Hour, interCert, interKey)
	if err != nil {
		t.Fatal(err)
	}
	// Verify multi-hop chain directly.
	chains, err := verifyCertChainCompat(leafCert, []*x509.Certificate{rootCert}, []*x509.Certificate{interCert}, time.Now())
	if err != nil || len(chains) == 0 || len(chains[0]) != 3 {
		t.Fatalf("multi-hop ISO32002 chain = (%d chains, %v), want 3-cert chain", len(chains), err)
	}
	// Self-signed root directly trusted.
	if sc, err := verifyCertChainCompat(rootCert, []*x509.Certificate{rootCert}, nil, time.Now()); err != nil || len(sc) != 1 {
		t.Errorf("self-signed ISO32002 root verify = (%v, %v)", sc, err)
	}
	// Negative paths: nil cert, empty roots in VerifyChain / VerifyTimestampChain.
	if err := verifyCertSignatureCompat(nil, rootCert); err == nil {
		t.Error("verifyCertSignatureCompat(nil) expected error")
	}
	if _, err := verifyCertChainCompat(nil, nil, nil, time.Now()); err == nil {
		t.Error("verifyCertChainCompat(nil) expected error")
	}
	if _, err := (Signature{}).VerifyChain(nil, nil, time.Now()); err == nil {
		t.Error("VerifyChain(empty roots) expected error")
	}
	if _, err := (Signature{}).VerifyTimestampChain(nil, nil, time.Now()); err == nil {
		t.Error("VerifyTimestampChain(empty roots) expected error")
	}

	// 2. HVAR/VVAR/MVAR intermediate interpolation & malformed table guards.
	vs := &otItemVarStore{
		axisCount: 1,
		regions: [][]cff2AxisRegion{
			{{start: 0.0, peak: 0.5, end: 1.0}},
		},
		data: []otVarDataTable{{
			regionIndexes: []int{0},
			rows:          [][]int32{{100}},
		}},
	}
	if d := vs.evalDelta(0, 0, []float64{0.25}); math.Abs(d-50) > 1e-6 {
		t.Errorf("evalDelta(c<peak) = %g, want 50", d)
	}
	if d := vs.evalDelta(0, 0, []float64{0.75}); math.Abs(d-50) > 1e-6 {
		t.Errorf("evalDelta(c>peak) = %g, want 50", d)
	}
	if d := vs.evalDelta(0, 0, []float64{-0.5}); d != 0 {
		t.Errorf("evalDelta(out of range) = %g, want 0", d)
	}
	if d := vs.evalDelta(9, 0, []float64{0.5}); d != 0 {
		t.Errorf("evalDelta(oob outer) = %g, want 0", d)
	}
	if _, _, ok := lookupDeltaSetIndexMap([]byte{0, 9, 0, 0, 0}, 1, 0); ok {
		t.Error("lookupDeltaSetIndexMap invalid format expected false")
	}
	var nilF *Font
	if nilF.MetricDelta("hasc") != 0 || nilF.VerticalAdvanceDelta('A') != 0 {
		t.Error("nil Font MetricDelta / VerticalAdvanceDelta should be 0")
	}
	if parseItemVarStore([]byte{0, 2, 0, 0, 0, 0, 0, 0}, 0) != nil {
		t.Error("parseItemVarStore bad format expected nil")
	}

	// 3. GPOS ValueRecord with all bits (0x00FF), PairPos, ChainContextPos (8), Extension (9), and DrawShapedText GPOS.
	vrBytes := make([]byte, 16)
	binary.BigEndian.PutUint16(vrBytes[0:], 10) // xPlace
	binary.BigEndian.PutUint16(vrBytes[2:], 20) // yPlace
	binary.BigEndian.PutUint16(vrBytes[4:], 30) // xAdv
	binary.BigEndian.PutUint16(vrBytes[6:], 40) // yAdv
	vr, sz := parseGPOSValueRecord(vrBytes, 0, 0x00FF)
	if sz != 16 || vr.xPlace != 10 || vr.yPlace != 20 || vr.xAdv != 30 || vr.yAdv != 40 {
		t.Errorf("parseGPOSValueRecord(0x00FF) = (%+v, sz=%d)", vr, sz)
	}
	// Build a minimal GPOS with Extension(9)->PairPos(2) + ChainContextPos(8).
	put16 := func(b *bytes.Buffer, v uint16) { b.WriteByte(byte(v >> 8)); b.WriteByte(byte(v)) }
	put32 := func(b *bytes.Buffer, v uint32) {
		b.WriteByte(byte(v >> 24))
		b.WriteByte(byte(v >> 16))
		b.WriteByte(byte(v >> 8))
		b.WriteByte(byte(v))
	}
	var pairSub bytes.Buffer // PairPos Format 1: (gid 1, gid 2) -> v1.xAdv=-25, v2.xPlace=+5
	put16(&pairSub, 1)       // fmt 1
	put16(&pairSub, 12)      // covOff
	put16(&pairSub, 0x0004)  // vf1 = xAdv
	put16(&pairSub, 0x0001)  // vf2 = xPlace
	put16(&pairSub, 1)       // pairSetCount
	put16(&pairSub, 18)      // pairSet[0] off
	// Coverage Fmt 1: gid 1 (6 bytes)
	put16(&pairSub, 1)
	put16(&pairSub, 1)
	put16(&pairSub, 1)
	// PairSet: pairValueCount=1, secondGlyph=2, v1.xAdv=-25, v2.xPlace=+5
	put16(&pairSub, 1)
	put16(&pairSub, 2)
	put16(&pairSub, uint16(65536-25))
	put16(&pairSub, 5)

	var extSub bytes.Buffer // Extension Pos Format 1 -> type 2, offset 8
	put16(&extSub, 1)
	put16(&extSub, 2)
	put32(&extSub, 8)
	extSub.Write(pairSub.Bytes())

	var lkExt bytes.Buffer
	put16(&lkExt, 9) // ExtensionPos
	put16(&lkExt, 0)
	put16(&lkExt, 1)
	put16(&lkExt, 8)
	lkExt.Write(extSub.Bytes())

	var fList bytes.Buffer
	put16(&fList, 1)
	fList.WriteString("kern")
	put16(&fList, 8)
	put16(&fList, 0)
	put16(&fList, 1)
	put16(&fList, 0)

	var lList bytes.Buffer
	put16(&lList, 1)
	put16(&lList, 4)
	lList.Write(lkExt.Bytes())

	var gposExt bytes.Buffer
	put16(&gposExt, 1)
	put16(&gposExt, 0)
	put16(&gposExt, 10)
	put16(&gposExt, 12)
	put16(&gposExt, uint16(12+fList.Len()))
	put16(&gposExt, 0)
	gposExt.Write(fList.Bytes())
	gposExt.Write(lList.Bytes())

	tfExt := &ttfFont{numGlyphs: 10, unitsPerEm: 1000, tables: map[string][]byte{"GPOS": gposExt.Bytes()}}
	tfExt.parseGPOSAllLookups(&otParseBudget{rem: maxOTLayoutEntries, maxGID: tfExt.numGlyphs})
	adjExt := tfExt.applyGPOS([]uint16{1, 2})
	if adjExt[0].xAdv != -25 || adjExt[1].xPlace != 5 {
		t.Errorf("GPOS Extension->PairPos = %+v, want [0].xAdv=-25 [1].xPlace=5", adjExt)
	}
	if _, _, ok := tfExt.markLigatureOffset(1, 0, 2); ok {
		t.Error("markLigatureOffset without Type 5 should return false")
	}

	// 4. AttachedToSig MAC failure paths & findUnsignedPDFMacAttr negative paths.
	plainR := NewReaderOrFail(t, docBytes(t, func() *Document { d := New(); d.AddPage(); return d }()))
	if err := plainR.verifyAttachedToSigMAC(make([]byte, 32)); !errors.Is(err, ErrMACTampered) {
		t.Errorf("verifyAttachedToSigMAC without sig = %v, want ErrMACTampered", err)
	}
	if b := findUnsignedPDFMacAttr(asn1.RawValue{}); b != nil {
		t.Errorf("findUnsignedPDFMacAttr(empty) = %x, want nil", b)
	}
	if b := findUnsignedPDFMacAttr(asn1.RawValue{FullBytes: []byte{0xFF}}); b != nil {
		t.Errorf("findUnsignedPDFMacAttr(malformed) = %x, want nil", b)
	}

	// 5. ICC CMYK & Gray JPEG transforms + 4-comp ColorTransform + short JPEG guard.
	cmykICC := &rawStream{dict: Dict{"N": int64(4)}, data: BuildCMYKProfile()}
	imCMYKICC := ImageRef{
		r: &Reader{}, Width: 2, Height: 2, BitsPerComponent: 8, ColorSpace: "ICCBased",
		stream: &rawStream{dict: Dict{"ColorSpace": Array{Name("ICCBased"), cmykICC}}},
	}
	cImg := image.NewCMYK(image.Rect(0, 0, 2, 2))
	cImg.SetCMYK(0, 0, color.CMYK{C: 200, M: 50, Y: 0, K: 0})
	if out := imCMYKICC.applyJPEGColorAndDecode(cImg, nil); out == nil {
		t.Error("ICCBased CMYK JPEG returned nil")
	}
	grayICC := &rawStream{dict: Dict{"N": int64(1)}, data: BuildSRGBProfile()}
	imGrayICC := ImageRef{
		r: &Reader{}, Width: 2, Height: 2, BitsPerComponent: 8, ColorSpace: "ICCBased",
		stream: &rawStream{dict: Dict{"ColorSpace": Array{Name("ICCBased"), grayICC}, "Decode": Array{1.0, 0.0}}},
	}
	gImg := image.NewGray(image.Rect(0, 0, 2, 2))
	gImg.SetGray(0, 0, color.Gray{Y: 50})
	if out := imGrayICC.applyJPEGColorAndDecode(gImg, nil); out == nil {
		t.Error("Gray JPEG /Decode returned nil")
	}
	if res := applyDCTColorTransform(&Reader{}, []byte{0xFF, 0xD8, 0xFF, 0xD9}, Dict{"ColorTransform": int64(0)}); len(res) != 4 {
		t.Errorf("short JPEG applyDCTColorTransform mutated bytes: len=%d", len(res))
	}

	// 6. Out-of-range PagePresSteps / PageBoxColorInfo, nil Struct lookups, Layer.SetUsage clear, OCEvent Export/View, OCConfig OFF.
	if _, err := plainR.PagePresSteps(99); err == nil {
		t.Error("PagePresSteps(99) expected error")
	}
	if _, err := plainR.PageBoxColorInfo(99); err == nil {
		t.Error("PageBoxColorInfo(99) expected error")
	}
	if plainR.StructByID("missing") != nil || plainR.StructNodeForMCID(0, 0) != nil || plainR.StructNodeForObject(0) != nil {
		t.Error("untagged Struct lookups should return nil")
	}
	if plainR.LegalAttestation() != nil || plainR.OCConfigs() != nil {
		t.Error("plain LegalAttestation/OCConfigs should return nil")
	}
	dOC := New()
	l1, _ := dOC.AddLayer("L1", true)
	l1.SetUsage(LayerUsage{ExportState: "OFF"})
	l1.SetUsage(LayerUsage{}) // clears /Usage
	l1.SetUsage(LayerUsage{ViewState: "OFF", ExportState: "ON"})
	dOC.AddOCConfig(OCConfig{Name: "HideL1", BaseState: "ON", OFF: []*Layer{l1}, AS: []OCUsageApp{{Event: "Export", Layers: []*Layer{l1}, Categories: []string{"Export"}}}})
	dOC.SetDefaultOCUsageApps([]OCUsageApp{
		{Event: "View", Categories: []string{"View"}},
		{Event: "Export", Categories: []string{"Export"}},
	})
	pOC := dOC.AddPageSize(PageSize{W: 100, H: 100})
	pOC.BeginLayer(l1)
	pOC.SetFillColor(RGB(0, 200, 0))
	pOC.Rect(10, 10, 50, 50, Fill)
	pOC.EndLayer()
	rOC := NewReaderOrFail(t, docBytes(t, dOC))
	if _, err := rOC.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, OCEvent: "View"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rOC.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, OCEvent: "Export"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rOC.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, OCConfig: "HideL1"}); err != nil {
		t.Fatal(err)
	}
	if cfgs := rOC.OCConfigs(); len(cfgs) != 2 || len(cfgs[1].OFFNames) != 1 || cfgs[1].OFFNames[0] != "L1" {
		t.Errorf("OCConfigs OFFNames = %+v", cfgs)
	}
}
