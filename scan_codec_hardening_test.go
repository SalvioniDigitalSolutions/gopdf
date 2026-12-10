package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"testing"
)

// TestImageSoftMaskMatteUnpremultiply verifies ISO 32000-1 §11.6.5.3 /Matte
// un-premultiplication across RGB, Grayscale, and 4-channel CMYK soft-masked images.
func TestImageSoftMaskMatteUnpremultiply(t *testing.T) {
	baseDoc := New()
	baseDoc.AddPageSize(PageSize{W: 200, H: 200})
	r0 := NewReaderOrFail(t, docBytes(t, baseDoc))
	u := Update(r0)

	// 1. RGB image pre-blended against white matte [1 1 1].
	// Pixel 0: straight red (255,0,0) at alpha=128/255 -> stored ~(255,127,127).
	// Pixel 1: opaque green (0,200,0) at alpha=255 -> stored (0,200,0).
	// Pixel 2: fully transparent at alpha=0 -> stored (255,255,255), must not div-by-zero.
	rgbSMask := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(3), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceGray"),
			"Matte": Array{1.0, 1.0, 1.0},
		},
		data: []byte{128, 255, 0},
	})}
	rgbImg := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(3), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceRGB"),
			"SMask": rgbSMask,
		},
		data: []byte{
			255, 127, 127,
			0, 200, 0,
			255, 255, 255,
		},
	})}

	// 2. Grayscale image pre-blended against black matte [0].
	// Straight white (255) at alpha=128/255 -> stored 128 -> recovers 255!
	graySMask := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceGray"),
			"Matte": Array{0.0},
		},
		data: []byte{128, 255},
	})}
	grayImg := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceGray"),
			"SMask": graySMask,
		},
		data: []byte{128, 200},
	})}

	// 3. CMYK image pre-blended against white paper matte [0 0 0 0].
	// Straight pure Cyan (255,0,0,0) at alpha=128/255 -> stored (128,0,0,0)
	// -> un-premultiplied CMYK (255,0,0,0) -> straight RGB (0,255,255,128).
	cmykSMask := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(1), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceGray"),
			"Matte": Array{0.0, 0.0, 0.0, 0.0},
		},
		data: []byte{128},
	})}
	cmykImg := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(1), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceCMYK"),
			"SMask": cmykSMask,
		},
		data: []byte{128, 0, 0, 0},
	})}

	cRef := Ref{Num: u.add(&rawStream{
		dict: Dict{},
		data: []byte("q 50 0 0 50 0 0 cm /ImRGB Do /ImGray Do /ImCMYK Do Q\n"),
	})}
	pNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pNum, 0))
	pd["Contents"] = cRef
	pd["Resources"] = Dict{"XObject": Dict{"ImRGB": rgbImg, "ImGray": grayImg, "ImCMYK": cmykImg}}
	u.set(pNum, pd)

	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	imgs, err := r.PageImages(0)
	if err != nil || len(imgs) != 3 {
		t.Fatalf("PageImages: len=%d err=%v", len(imgs), err)
	}

	// Verify RGB /Matte [1 1 1]
	decRGB, err := imgs[0].Decode()
	if err != nil {
		t.Fatal(err)
	}
	p0 := color.NRGBAModel.Convert(decRGB.At(0, 0)).(color.NRGBA)
	if p0.R < 250 || p0.G > 4 || p0.B > 4 || p0.A != 128 {
		t.Errorf("RGB white-matte pixel 0 = %+v, want ~(255,0,0,128)", p0)
	}
	p1 := color.NRGBAModel.Convert(decRGB.At(1, 0)).(color.NRGBA)
	if p1.R != 0 || p1.G != 200 || p1.B != 0 || p1.A != 255 {
		t.Errorf("RGB white-matte opaque pixel 1 = %+v, want (0,200,0,255)", p1)
	}
	p2 := color.NRGBAModel.Convert(decRGB.At(2, 0)).(color.NRGBA)
	if p2.A != 0 {
		t.Errorf("RGB white-matte transparent pixel 2 alpha = %d, want 0", p2.A)
	}

	// Verify Grayscale /Matte [0]
	decGray, err := imgs[1].Decode()
	if err != nil {
		t.Fatal(err)
	}
	gp0 := color.NRGBAModel.Convert(decGray.At(0, 0)).(color.NRGBA)
	if gp0.R < 252 || gp0.G < 252 || gp0.B < 252 || gp0.A != 128 {
		t.Errorf("Gray black-matte pixel 0 = %+v, want ~(255,255,255,128)", gp0)
	}
	gp1 := color.NRGBAModel.Convert(decGray.At(1, 0)).(color.NRGBA)
	if gp1.R != 200 || gp1.A != 255 {
		t.Errorf("Gray black-matte opaque pixel 1 = %+v, want (200,200,200,255)", gp1)
	}

	// Verify CMYK /Matte [0 0 0 0]
	decCMYK, err := imgs[2].Decode()
	if err != nil {
		t.Fatal(err)
	}
	cp0 := color.NRGBAModel.Convert(decCMYK.At(0, 0)).(color.NRGBA)
	if cp0.R > 4 || cp0.G < 250 || cp0.B < 250 || cp0.A != 128 {
		t.Errorf("CMYK white-matte pixel 0 = %+v, want ~(0,255,255,128)", cp0)
	}
}

// TestImageCMYKColorKeyMask verifies 4-channel CMYK colour-key /Mask [c0 c1 m0 m1 y0 y1 k0 k1]
// operates accurately in CMYK space (distinguishing K-only black from rich CMY black).
func TestImageCMYKColorKeyMask(t *testing.T) {
	baseDoc := New()
	baseDoc.AddPageSize(PageSize{W: 100, H: 100})
	r0 := NewReaderOrFail(t, docBytes(t, baseDoc))
	u := Update(r0)

	// 3x1 DeviceCMYK image:
	// Pixel 0: K-only black (0,0,0,255)   -> matches /Mask [0 5 0 5 0 5 250 255] -> transparent!
	// Pixel 1: Rich CMY black (255,255,255,0) -> SAME RGB (0,0,0), DIFFERENT CMYK -> stays opaque!
	// Pixel 2: Pure Cyan (255,0,0,0) -> stays opaque cyan!
	imRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(3), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceCMYK"),
			"Mask": Array{int64(0), int64(5), int64(0), int64(5), int64(0), int64(5), int64(250), int64(255)},
		},
		data: []byte{
			0, 0, 0, 255,
			255, 255, 255, 0,
			255, 0, 0, 0,
		},
	})}
	cRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte("q 100 0 0 100 0 0 cm /Im0 Do Q\n")})}
	pNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pNum, 0))
	pd["Contents"] = cRef
	pd["Resources"] = Dict{"XObject": Dict{"Im0": imRef}}
	u.set(pNum, pd)

	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	imgs, err := r.PageImages(0)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("PageImages: len=%d err=%v", len(imgs), err)
	}
	dec, err := imgs[0].Decode()
	if err != nil {
		t.Fatal(err)
	}
	px0 := color.NRGBAModel.Convert(dec.At(0, 0)).(color.NRGBA)
	px1 := color.NRGBAModel.Convert(dec.At(1, 0)).(color.NRGBA)
	px2 := color.NRGBAModel.Convert(dec.At(2, 0)).(color.NRGBA)
	if px0.A != 0 {
		t.Errorf("K-only black pixel should be masked transparent, got %+v", px0)
	}
	if px1.A != 255 || px1.R != 0 || px1.G != 0 || px1.B != 0 {
		t.Errorf("rich CMY black pixel should stay opaque black, got %+v", px1)
	}
	if px2.A != 255 || px2.R != 0 || px2.G != 255 || px2.B != 255 {
		t.Errorf("cyan pixel = %+v, want (0,255,255,255)", px2)
	}
}

// TestImageInvertedExplicitMaskAndSMask verifies inverted /Decode [1 0] on both
// explicit 1-bit /Mask streams and 8-bit /SMask streams (including /SMask without /ColorSpace).
func TestImageInvertedExplicitMaskAndSMask(t *testing.T) {
	baseDoc := New()
	baseDoc.AddPageSize(PageSize{W: 100, H: 100})
	r0 := NewReaderOrFail(t, docBytes(t, baseDoc))
	u := Update(r0)

	// 1. Explicit 1-bit /Mask with /Decode [1 0] on a 2x1 solid red image.
	// Byte 0x80 = bits [1, 0, ...]: with /Decode [1 0], bit 1 is OPAQUE and bit 0 is TRANSPARENT!
	invMask := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(1),
			"BitsPerComponent": int64(1), "ImageMask": true,
			"Decode": Array{1.0, 0.0},
		},
		data: []byte{0x80},
	})}
	imgExp := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceRGB"),
			"Mask": invMask,
		},
		data: []byte{220, 20, 20, 220, 20, 20},
	})}

	// 2. /SMask with /Decode [1 0] AND omitted /ColorSpace (tests resilience!).
	// Samples [0, 64, 255] -> after /Decode [1 0] become alpha [255, 191, 0]!
	invSMask := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(3), "Height": int64(1),
			"BitsPerComponent": int64(8),
			"Decode":           Array{1.0, 0.0},
		},
		data: []byte{0, 64, 255},
	})}
	imgSM := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(3), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceRGB"),
			"SMask": invSMask,
		},
		data: []byte{10, 40, 200, 10, 40, 200, 10, 40, 200},
	})}

	cRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte("q 50 0 0 50 0 0 cm /ImExp Do /ImSM Do Q\n")})}
	pNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pNum, 0))
	pd["Contents"] = cRef
	pd["Resources"] = Dict{"XObject": Dict{"ImExp": imgExp, "ImSM": imgSM}}
	u.set(pNum, pd)

	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	imgs, err := r.PageImages(0)
	if err != nil || len(imgs) != 2 {
		t.Fatalf("PageImages: len=%d err=%v", len(imgs), err)
	}

	// Verify inverted explicit /Mask
	decExp, err := imgs[0].Decode()
	if err != nil {
		t.Fatal(err)
	}
	e0 := color.NRGBAModel.Convert(decExp.At(0, 0)).(color.NRGBA)
	e1 := color.NRGBAModel.Convert(decExp.At(1, 0)).(color.NRGBA)
	if e0.A != 255 || e0.R != 220 {
		t.Errorf("inverted explicit /Mask bit=1 pixel = %+v, want opaque red", e0)
	}
	if e1.A != 0 {
		t.Errorf("inverted explicit /Mask bit=0 pixel = %+v, want transparent", e1)
	}

	// Verify inverted /SMask
	decSM, err := imgs[1].Decode()
	if err != nil {
		t.Fatal(err)
	}
	s0 := color.NRGBAModel.Convert(decSM.At(0, 0)).(color.NRGBA)
	s1 := color.NRGBAModel.Convert(decSM.At(1, 0)).(color.NRGBA)
	s2 := color.NRGBAModel.Convert(decSM.At(2, 0)).(color.NRGBA)
	if s0.A != 255 || s0.B != 200 {
		t.Errorf("inverted /SMask sample=0 -> %+v, want alpha 255", s0)
	}
	if absInt(int(s1.A)-191) > 1 {
		t.Errorf("inverted /SMask sample=64 -> alpha %d, want 191", s1.A)
	}
	if s2.A != 0 {
		t.Errorf("inverted /SMask sample=255 -> alpha %d, want 0", s2.A)
	}
}

// TestFaxInheritWidthHeightAndMalformedSafety verifies CCITTFaxDecode inherits
// /Width and /Height when /Columns and /Rows are omitted, and never panics on
// truncated/malformed streams or invalid BitsPerComponent values.
func TestFaxInheritWidthHeightAndMalformedSafety(t *testing.T) {
	// 1. CCITT Group 4 with /DecodeParms << /K -1 >> (no /Columns, no /Rows).
	const dict = "/Width 153 /Height 55 /BitsPerComponent 1 /ColorSpace /DeviceGray " +
		"/Filter /CCITTFaxDecode /DecodeParms << /K -1 >>"
	got := decodeFaxPDF(t, "bw-gopher.ccitt_group4", dict)
	diffImages(t, got, gopherPNG(t))

	// 2. Truncated / garbage CCITT stream must return an error, never panic.
	badFax := rawImagePage(t, []byte{0xFF, 0x00, 0xAB}, dict, "q 153 0 0 55 0 0 cm /Im0 Do Q")
	rBad := NewReaderOrFail(t, badFax)
	imgs, err := rBad.PageImages(0)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("PageImages bad fax: len=%d err=%v", len(imgs), err)
	}
	if _, err := imgs[0].Decode(); err == nil {
		t.Error("expected error decoding truncated/garbage CCITT stream")
	}

	// 3. Invalid BitsPerComponent and truncated 16-bit raw samples must not panic.
	badBPC := rawImagePage(t, []byte{0x12, 0x34},
		"/Width 4 /Height 4 /BitsPerComponent 99 /ColorSpace /DeviceRGB",
		"q 40 0 0 40 0 0 cm /Im0 Do Q")
	rBPC := NewReaderOrFail(t, badBPC)
	bpcImgs, _ := rBPC.PageImages(0)
	if len(bpcImgs) != 1 {
		t.Fatalf("expected 1 image, got %d", len(bpcImgs))
	}
	if _, err := bpcImgs[0].Decode(); err == nil {
		t.Error("expected error for BitsPerComponent 99")
	}

	trunc16 := rawImagePage(t, []byte{0x80, 0x00, 0xFF},
		"/Width 2 /Height 2 /BitsPerComponent 16 /ColorSpace /DeviceGray",
		"q 40 0 0 40 0 0 cm /Im0 Do Q")
	r16 := NewReaderOrFail(t, trunc16)
	imgs16, _ := r16.PageImages(0)
	if len(imgs16) != 1 {
		t.Fatalf("expected 1 image, got %d", len(imgs16))
	}
	if m, err := imgs16[0].Decode(); err != nil || m.Bounds().Dx() != 2 {
		t.Fatalf("truncated 16-bit decode failed: m=%v err=%v", m, err)
	}
}

// TestImageSeparationAndDeviceNConversion verifies Separation and DeviceN images
// decode cleanly through their tint functions via readColorSpace.
func TestImageSeparationAndDeviceNConversion(t *testing.T) {
	baseDoc := New()
	baseDoc.AddPageSize(PageSize{W: 100, H: 100})
	r0 := NewReaderOrFail(t, docBytes(t, baseDoc))
	u := Update(r0)

	// 1. Separation [/Separation /SpotOrange /DeviceRGB <Type 2 exponential tint>]
	// Tint 0 -> white (1,1,1), Tint 1 -> orange (1, 0.5, 0).
	sepCS := Array{
		Name("Separation"), Name("SpotOrange"), Name("DeviceRGB"),
		Dict{
			"FunctionType": int64(2),
			"Domain":       Array{0.0, 1.0},
			"C0":           Array{1.0, 1.0, 1.0},
			"C1":           Array{1.0, 0.5, 0.0},
			"N":            1.0,
		},
	}
	sepImg := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": sepCS,
		},
		data: []byte{0, 255},
	})}

	// 2. DeviceN [/DeviceN [/Cyan /Magenta] /DeviceCMYK <Type 4 PS calculator>]
	// Appends Y=0, K=0 to (C, M).
	devNFn := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"FunctionType": int64(4),
			"Domain":       Array{0.0, 1.0, 0.0, 1.0},
			"Range":        Array{0.0, 1.0, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0},
		},
		data: []byte("{ 0 0 }"),
	})}
	devNCS := Array{
		Name("DeviceN"), Array{Name("Cyan"), Name("Magenta")}, Name("DeviceCMYK"), devNFn,
	}
	devNImg := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": devNCS,
		},
		data: []byte{255, 0, 0, 255}, // px0=Cyan, px1=Magenta
	})}

	// 3. Separation with no usable function -> subtractive fallback (0=white, 255=black).
	sepNoFn := Array{Name("Separation"), Name("Ink"), Name("DeviceGray")}
	sepFallbackImg := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(1),
			"BitsPerComponent": int64(8), "ColorSpace": sepNoFn,
		},
		data: []byte{0, 255},
	})}

	cRef := Ref{Num: u.add(&rawStream{dict: Dict{}, data: []byte("q 50 0 0 50 0 0 cm /ImSep Do /ImDevN Do /ImSepNF Do Q\n")})}
	pNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pNum, 0))
	pd["Contents"] = cRef
	pd["Resources"] = Dict{"XObject": Dict{"ImSep": sepImg, "ImDevN": devNImg, "ImSepNF": sepFallbackImg}}
	u.set(pNum, pd)

	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	imgs, err := r.PageImages(0)
	if err != nil || len(imgs) != 3 {
		t.Fatalf("PageImages: len=%d err=%v", len(imgs), err)
	}

	// Check Separation with tint function
	mSep, err := imgs[0].Decode()
	if err != nil {
		t.Fatal(err)
	}
	cWhite := color.NRGBAModel.Convert(mSep.At(0, 0)).(color.NRGBA)
	cOrange := color.NRGBAModel.Convert(mSep.At(1, 0)).(color.NRGBA)
	if cWhite.R != 255 || cWhite.G != 255 || cWhite.B != 255 {
		t.Errorf("Separation tint=0 = %+v, want white", cWhite)
	}
	if cOrange.R != 255 || absInt(int(cOrange.G)-128) > 1 || cOrange.B != 0 {
		t.Errorf("Separation tint=1 = %+v, want orange (255,128,0)", cOrange)
	}

	// Check DeviceN with tint function
	mDevN, err := imgs[1].Decode()
	if err != nil {
		t.Fatal(err)
	}
	cCyan := color.NRGBAModel.Convert(mDevN.At(0, 0)).(color.NRGBA)
	cMag := color.NRGBAModel.Convert(mDevN.At(1, 0)).(color.NRGBA)
	if cCyan.R != 0 || cCyan.G != 255 || cCyan.B != 255 {
		t.Errorf("DeviceN (1,0) = %+v, want cyan (0,255,255)", cCyan)
	}
	if cMag.R != 255 || cMag.G != 0 || cMag.B != 255 {
		t.Errorf("DeviceN (0,1) = %+v, want magenta (255,0,255)", cMag)
	}

	// Check Separation fallback without function
	mNF, err := imgs[2].Decode()
	if err != nil {
		t.Fatal(err)
	}
	nf0 := color.NRGBAModel.Convert(mNF.At(0, 0)).(color.NRGBA)
	nf1 := color.NRGBAModel.Convert(mNF.At(1, 0)).(color.NRGBA)
	if nf0.R != 255 || nf1.R != 0 {
		t.Errorf("Separation fallback = (%d, %d), want (255, 0)", nf0.R, nf1.R)
	}
}

// TestImagePostProcessJPEGVariants verifies postProcessJPEG across Grayscale,
// YCbCr, RGB, and CMYK JPEGs (with and without Adobe APP14 + /Decode + ICCBased).
func TestImagePostProcessJPEGVariants(t *testing.T) {
	doc := New()
	doc.AddPage()
	r := NewReaderOrFail(t, docBytes(t, doc))

	// Minimal valid Adobe APP14 JPEG header prefix (SOI + APP14 "Adobe" + SOS).
	adobeHeader := []byte{
		0xFF, 0xD8,
		0xFF, 0xEE, 0x00, 0x0E, 'A', 'd', 'o', 'b', 'e', 0x00, 0x64, 0x00, 0x00, 0x00, 0x00, 0x02,
		0xFF, 0xDA,
	}
	// Non-Adobe JPEG header (SOI + COM containing "Adobe" text, NOT APP14!).
	nonAdobeHeader := []byte{
		0xFF, 0xD8,
		0xFF, 0xFE, 0x00, 0x07, 'A', 'd', 'o', 'b', 'e',
		0xFF, 0xDA,
	}

	// 1. Adobe APP14 CMYK + /Decode [1 0 1 0 1 0 1 0] -> must NOT double-invert!
	cmykImg := image.NewCMYK(image.Rect(0, 0, 2, 1))
	cmykImg.SetCMYK(0, 0, color.CMYK{C: 255, M: 0, Y: 0, K: 0})   // Cyan
	cmykImg.SetCMYK(1, 0, color.CMYK{C: 0, M: 255, Y: 255, K: 0}) // Red
	imAdobe := ImageRef{
		r: r,
		stream: &rawStream{dict: Dict{
			"ColorSpace": Name("DeviceCMYK"),
			"Decode":     Array{1.0, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0, 0.0},
		}},
	}
	outAdobe := imAdobe.postProcessJPEG(cmykImg, adobeHeader)
	c0 := color.NRGBAModel.Convert(outAdobe.At(0, 0)).(color.NRGBA)
	if c0.R != 0 || c0.G != 255 || c0.B != 255 {
		t.Errorf("Adobe APP14 CMYK double-inverted: got %+v, want cyan (0,255,255)", c0)
	}

	// 2. Non-Adobe CMYK (even with "Adobe" in COM comment!) + /Decode [1 0 1 0 1 0 1 0]
	// -> MUST invert in CMYK space! Stored (0,255,255,255) -> inverted CMYK (255,0,0,0) -> Cyan!
	invCMYK := image.NewCMYK(image.Rect(0, 0, 1, 1))
	invCMYK.SetCMYK(0, 0, color.CMYK{C: 0, M: 255, Y: 255, K: 255})
	outNonAdobe := imAdobe.postProcessJPEG(invCMYK, nonAdobeHeader)
	c1 := color.NRGBAModel.Convert(outNonAdobe.At(0, 0)).(color.NRGBA)
	if c1.R != 0 || c1.G != 255 || c1.B != 255 {
		t.Errorf("non-Adobe CMYK /Decode [1 0...] = %+v, want cyan (0,255,255)", c1)
	}

	// 3. Grayscale JPEG with /Decode [1 0].
	gSrc := image.NewGray(image.Rect(0, 0, 2, 1))
	gSrc.SetGray(0, 0, color.Gray{Y: 20})
	gSrc.SetGray(1, 0, color.Gray{Y: 240})
	imGray := ImageRef{
		r:      r,
		stream: &rawStream{dict: Dict{"ColorSpace": Name("DeviceGray"), "Decode": Array{1.0, 0.0}}},
	}
	outGray := imGray.postProcessJPEG(gSrc, nonAdobeHeader)
	if y0 := color.GrayModel.Convert(outGray.At(0, 0)).(color.Gray).Y; y0 != 235 {
		t.Errorf("inverted Gray JPEG px0 = %d, want 235", y0)
	}

	// 4. YCbCr JPEG encoded by stdlib with /Decode [1 0 1 0 1 0].
	rgbSrc := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			rgbSrc.SetRGBA(x, y, color.RGBA{R: 255, G: 0, B: 0, A: 255})
		}
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, rgbSrc, &jpeg.Options{Quality: 98}); err != nil {
		t.Fatal(err)
	}
	ycbcrDec, err := jpeg.Decode(bytes.NewReader(jpgBuf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	imRGB := ImageRef{
		r: r,
		stream: &rawStream{dict: Dict{
			"ColorSpace": Name("DeviceRGB"),
			"Decode":     Array{1.0, 0.0, 1.0, 0.0, 1.0, 0.0},
		}},
	}
	outRGB := imRGB.postProcessJPEG(ycbcrDec, jpgBuf.Bytes())
	rc := color.NRGBAModel.Convert(outRGB.At(4, 4)).(color.NRGBA)
	// Inverted pure red (255,0,0) -> cyan ~(0,255,255)
	if rc.R > 20 || rc.G < 235 || rc.B < 235 {
		t.Errorf("inverted YCbCr JPEG red -> %+v, want cyan ~(0,255,255)", rc)
	}

	// 5. CalRGB / ICCBased transform on YCbCr JPEG + mismatched ICC safety (no panic).
	calRGB := Array{Name("CalRGB"), Dict{
		"WhitePoint": Array{0.9505, 1.0, 1.089},
		"Gamma":      Array{2.2, 2.2, 2.2},
		"Matrix":     Array{0.4124, 0.2126, 0.0193, 0.3576, 0.7152, 0.1192, 0.1805, 0.0722, 0.9505},
	}}
	imCal := ImageRef{
		r:      r,
		stream: &rawStream{dict: Dict{"ColorSpace": calRGB}},
	}
	outCal := imCal.postProcessJPEG(ycbcrDec, jpgBuf.Bytes())
	cc := color.NRGBAModel.Convert(outCal.At(4, 4)).(color.NRGBA)
	if cc.R < 220 || cc.G > 30 || cc.B > 30 {
		t.Errorf("CalRGB YCbCr JPEG = %+v, want red", cc)
	}

	// 6. Adobe APP14 CMYK + /Decode [1 0 1 0 1 0 1 0] + 4-channel ICCBased profile.
	// Build a minimal valid 4-channel mft1 CMYK -> Lab ICC profile using makeICCProfile.
	iccRaw := makeICCProfile(2, "CMYK", "Lab ", map[string][]byte{
		"A2B0": makeMFT1CMYKToLab(),
	})
	uICC := Update(r)
	iccRef := Ref{Num: uICC.add(&rawStream{
		dict: Dict{"N": int64(4)},
		data: iccRaw,
	})}
	var iccBuf bytes.Buffer
	if _, err := uICC.WriteTo(&iccBuf); err != nil {
		t.Fatal(err)
	}
	rICC := NewReaderOrFail(t, iccBuf.Bytes())
	imCMYKICC := ImageRef{
		r: rICC,
		stream: &rawStream{dict: Dict{
			"ColorSpace": Array{Name("ICCBased"), iccRef},
			"Decode":     Array{1.0, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0, 0.0},
		}},
	}
	whiteCMYK := image.NewCMYK(image.Rect(0, 0, 1, 1))
	whiteCMYK.SetCMYK(0, 0, color.CMYK{C: 0, M: 0, Y: 0, K: 0})
	outCMYKICC := imCMYKICC.postProcessJPEG(whiteCMYK, adobeHeader)
	wpx := color.NRGBAModel.Convert(outCMYKICC.At(0, 0)).(color.NRGBA)
	// White CMYK (0,0,0,0) with Adobe APP14 + /Decode [1 0...] must stay bright white, NOT inverted to black!
	if wpx.R < 220 || wpx.G < 220 || wpx.B < 220 {
		t.Errorf("Adobe APP14 CMYK + ICCBased white = %+v, want white", wpx)
	}
}

// makeMFT1CMYKToLab builds a tiny 2x2x2x2 8-bit mft1 CLUT mapping CMYK to Lab
// (0,0,0,0 -> L*=100 white; 1,1,1,1 -> L*=0 black).
func makeMFT1CMYKToLab() []byte {
	var b bytes.Buffer
	// 'mft1' header: type(4) + reserved(4) + in(1)=4 + out(1)=3 + grid(1)=2 + pad(1)
	b.WriteString("mft1")
	b.Write([]byte{0, 0, 0, 0, 4, 3, 2, 0})
	// 3x3 identity matrix in s15Fixed16 (9 * 4 = 36 bytes)
	for row := 0; row < 3; row++ {
		for col := 0; col < 3; col++ {
			if row == col {
				b.Write([]byte{0x00, 0x01, 0x00, 0x00})
			} else {
				b.Write([]byte{0, 0, 0, 0})
			}
		}
	}
	// 4 input tables (256 bytes each, identity)
	for ch := 0; ch < 4; ch++ {
		for i := 0; i < 256; i++ {
			b.WriteByte(byte(i))
		}
	}
	// 2^4 = 16 CLUT entries of 3 bytes (L, a=128, b=128)
	for c := 0; c < 2; c++ {
		for m := 0; m < 2; m++ {
			for y := 0; y < 2; y++ {
				for k := 0; k < 2; k++ {
					l := uint8(255)
					if c+m+y+k > 0 {
						l = uint8(max(0, 255-(c+m+y+k)*64))
					}
					b.Write([]byte{l, 128, 128})
				}
			}
		}
	}
	// 3 output tables (256 bytes each, identity)
	for ch := 0; ch < 3; ch++ {
		for i := 0; i < 256; i++ {
			b.WriteByte(byte(i))
		}
	}
	return b.Bytes()
}

// TestRenderAnnotationSynthesizedFallbacks verifies all synthesized visual
// fallback appearances (ISO 32000-1 §12.5.6) when annotations lack /AP /N,
// while verifying that an existing /AP /N stream still takes precedence.
func TestRenderAnnotationSynthesizedFallbacks(t *testing.T) {
	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 400, H: 400})
	// Paint a black vertical stripe inside the Highlight rect (20..120, PDF y=340..370)
	// to prove Highlight uses Multiply blend (black stays black, white turns yellow!).
	p.SetFillColor(Black)
	p.Rect(65, 30, 10, 30, Fill) // top-left y=30..60 -> PDF y=340..370
	src := docBytes(t, doc)

	r0 := NewReaderOrFail(t, src)
	u := Update(r0)

	var annotRefs Array
	addAnnot := func(d Dict) {
		d["Type"] = Name("Annot")
		annotRefs = append(annotRefs, u.AddObject(d))
	}

	// 1. Highlight (Acrobat Z-order QuadPoints, yellow, no /AP)
	addAnnot(Dict{
		"Subtype": Name("Highlight"),
		"Rect":    Array{20.0, 340.0, 120.0, 370.0},
		"QuadPoints": Array{
			20.0, 370.0, 120.0, 370.0,
			20.0, 340.0, 120.0, 340.0,
		},
		"C": Array{1.0, 1.0, 0.0},
	})
	// 2. Underline (ISO CCW QuadPoints, blue, no /AP)
	addAnnot(Dict{
		"Subtype": Name("Underline"),
		"Rect":    Array{140.0, 340.0, 240.0, 370.0},
		"QuadPoints": Array{
			140.0, 340.0, 240.0, 340.0,
			240.0, 370.0, 140.0, 370.0,
		},
		"C": Array{0.0, 0.0, 1.0},
	})
	// 3. StrikeOut (red line across vertical midpoint, no /AP)
	addAnnot(Dict{
		"Subtype": Name("StrikeOut"),
		"Rect":    Array{260.0, 340.0, 360.0, 370.0},
		"C":       Array{1.0, 0.0, 0.0},
	})
	// 4. Squiggly (green wave along bottom, no /AP)
	addAnnot(Dict{
		"Subtype": Name("Squiggly"),
		"Rect":    Array{20.0, 290.0, 120.0, 320.0},
		"C":       Array{0.0, 0.7, 0.0},
	})
	// 5. Square (red /C stroke + cyan /IC fill, no /AP)
	addAnnot(Dict{
		"Subtype": Name("Square"),
		"Rect":    Array{140.0, 270.0, 220.0, 320.0},
		"C":       Array{1.0, 0.0, 0.0},
		"IC":      Array{0.0, 1.0, 1.0},
		"BS":      Dict{"W": 3.0},
	})
	// 6. Circle (green /C stroke + yellow /IC fill, no /AP)
	addAnnot(Dict{
		"Subtype": Name("Circle"),
		"Rect":    Array{260.0, 270.0, 340.0, 320.0},
		"C":       Array{0.0, 0.6, 0.0},
		"IC":      Array{1.0, 1.0, 0.0},
		"BS":      Dict{"W": 3.0},
	})
	// 7. Line (/L endpoints + ClosedArrow, purple, no /AP)
	addAnnot(Dict{
		"Subtype": Name("Line"),
		"Rect":    Array{20.0, 210.0, 120.0, 240.0},
		"L":       Array{20.0, 225.0, 115.0, 225.0},
		"LE":      Array{Name("None"), Name("ClosedArrow")},
		"C":       Array{0.6, 0.0, 0.8},
		"IC":      Array{0.6, 0.0, 0.8},
		"BS":      Dict{"W": 3.0},
	})
	// 8. Polygon (filled orange triangle with dark border, no /AP)
	addAnnot(Dict{
		"Subtype":  Name("Polygon"),
		"Rect":     Array{140.0, 190.0, 220.0, 250.0},
		"Vertices": Array{140.0, 190.0, 220.0, 190.0, 180.0, 250.0},
		"C":        Array{0.1, 0.1, 0.1},
		"IC":       Array{1.0, 0.5, 0.0},
		"BS":       Dict{"W": 2.0},
	})
	// 9. PolyLine (open blue L-shape, no /AP)
	addAnnot(Dict{
		"Subtype":  Name("PolyLine"),
		"Rect":     Array{260.0, 190.0, 340.0, 250.0},
		"Vertices": Array{260.0, 240.0, 260.0, 200.0, 340.0, 200.0},
		"C":        Array{0.0, 0.2, 0.9},
		"BS":       Dict{"W": 3.0},
	})
	// 10. Ink (freehand dark magenta stroke, no /AP)
	addAnnot(Dict{
		"Subtype": Name("Ink"),
		"Rect":    Array{20.0, 120.0, 120.0, 170.0},
		"InkList": Array{Array{25.0, 145.0, 70.0, 145.0, 115.0, 145.0}},
		"C":       Array{0.8, 0.0, 0.5},
		"BS":      Dict{"W": 3.0},
	})
	// 11. Redact with solid black /IC (no /AP)
	addAnnot(Dict{
		"Subtype": Name("Redact"),
		"Rect":    Array{140.0, 120.0, 220.0, 160.0},
		"IC":      Array{0.0, 0.0, 0.0},
	})
	// 12. Redact with red /C outline only (no /IC, no /AP)
	addAnnot(Dict{
		"Subtype": Name("Redact"),
		"Rect":    Array{260.0, 120.0, 340.0, 160.0},
		"C":       Array{1.0, 0.0, 0.0},
		"BS":      Dict{"W": 3.0},
	})
	// 13. Stamp (bordered tinted box, no /AP)
	addAnnot(Dict{
		"Subtype": Name("Stamp"),
		"Rect":    Array{20.0, 40.0, 120.0, 90.0},
		"C":       Array{0.8, 0.1, 0.1},
	})
	// 14. FreeText (bordered tinted box, no /AP)
	addAnnot(Dict{
		"Subtype": Name("FreeText"),
		"Rect":    Array{140.0, 40.0, 240.0, 90.0},
		"C":       Array{0.1, 0.4, 0.9},
		"BS":      Dict{"W": 2.0},
	})
	// 15. Square WITH /AP /N (must use /AP green fill, NOT fallback red!)
	apStm := u.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Form"),
		"BBox": Array{0.0, 0.0, 10.0, 10.0},
	}, []byte("0 1 0 rg 0 0 10 10 re f\n")))
	addAnnot(Dict{
		"Subtype": Name("Square"),
		"Rect":    Array{260.0, 40.0, 340.0, 90.0},
		"C":       Array{1.0, 0.0, 0.0},
		"IC":      Array{1.0, 0.0, 0.0},
		"AP":      Dict{"N": apStm},
	})

	if err := u.SetPageEntry(0, "Annots", annotRefs); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}

	r := NewReaderOrFail(t, buf.Bytes())
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeAnnotations: true})
	if err != nil {
		t.Fatal(err)
	}
	// Helper reading pixel at PDF (x, y) on our 400x400 72-DPI page.
	px := func(pdfX, pdfY int) color.NRGBA {
		return color.NRGBAModel.Convert(img.At(pdfX, 400-pdfY)).(color.NRGBA)
	}
	hasColoredInBox := func(x0, y0, x1, y1 int, match func(color.NRGBA) bool) bool {
		for y := y0; y <= y1; y++ {
			for x := x0; x <= x1; x++ {
				if match(px(x, y)) {
					return true
				}
			}
		}
		return false
	}

	// 1. Highlight: white background -> yellow tint; black stripe underneath -> stays black!
	hlWhite := px(40, 355)
	if hlWhite.R < 245 || hlWhite.G < 245 || hlWhite.B > 180 {
		t.Errorf("Highlight over white = %+v, want translucent yellow", hlWhite)
	}
	hlDark := px(70, 355)
	if hlDark.R > 25 || hlDark.G > 25 || hlDark.B > 25 {
		t.Errorf("Highlight Multiply should keep dark ink underneath dark, got %+v", hlDark)
	}

	// 2. Underline: blue stroke near bottom of (140..240, 340..370)
	if !hasColoredInBox(160, 340, 220, 348, func(c color.NRGBA) bool { return c.B > 200 && c.R < 50 }) {
		t.Error("Underline fallback did not draw blue line near bottom of quad")
	}

	// 3. StrikeOut: red stroke across midline of (260..360, 340..370)
	if !hasColoredInBox(280, 350, 340, 360, func(c color.NRGBA) bool { return c.R > 200 && c.B < 50 }) {
		t.Error("StrikeOut fallback did not draw red line across midline")
	}

	// 4. Squiggly: green wave along bottom of (20..120, 290..320)
	if !hasColoredInBox(30, 290, 110, 300, func(c color.NRGBA) bool { return c.G > 120 && c.R < 80 }) {
		t.Error("Squiggly fallback did not draw green wave")
	}

	// 5. Square: cyan center + red border
	sqCenter := px(180, 295)
	if sqCenter.R > 20 || sqCenter.G < 235 || sqCenter.B < 235 {
		t.Errorf("Square interior = %+v, want cyan", sqCenter)
	}
	if !hasColoredInBox(140, 290, 144, 300, func(c color.NRGBA) bool { return c.R > 200 && c.G < 40 }) {
		t.Error("Square border not drawn in red")
	}

	// 6. Circle: yellow center, white corner outside ellipse, green rim
	circCenter := px(300, 295)
	if circCenter.R < 235 || circCenter.G < 235 || circCenter.B > 20 {
		t.Errorf("Circle interior = %+v, want yellow", circCenter)
	}
	circCorner := px(261, 319)
	if circCorner.R < 250 || circCorner.G < 250 || circCorner.B < 250 {
		t.Errorf("Circle outer corner = %+v, want untouched white", circCorner)
	}

	// 7. Line: purple along y=225
	if !hasColoredInBox(50, 222, 80, 228, func(c color.NRGBA) bool { return c.R > 100 && c.B > 150 && c.G < 40 }) {
		t.Error("Line fallback did not draw purple stroke")
	}

	// 8. Polygon: orange inside triangle (180, 210)
	polyMid := px(180, 210)
	if polyMid.R < 235 || polyMid.G < 100 || polyMid.G > 160 || polyMid.B > 20 {
		t.Errorf("Polygon interior = %+v, want orange", polyMid)
	}

	// 9. PolyLine: blue along bottom leg (300, 200) and empty interior (310, 230)
	if !hasColoredInBox(290, 197, 310, 203, func(c color.NRGBA) bool { return c.B > 180 && c.R < 40 }) {
		t.Error("PolyLine fallback did not draw blue stroke")
	}
	if plEmpty := px(310, 230); plEmpty.R < 250 || plEmpty.G < 250 || plEmpty.B < 250 {
		t.Errorf("PolyLine should not fill interior, got %+v", plEmpty)
	}

	// 10. Ink: magenta stroke along y=145
	if !hasColoredInBox(50, 142, 90, 148, func(c color.NRGBA) bool { return c.R > 160 && c.B > 90 && c.G < 40 }) {
		t.Error("Ink fallback did not draw magenta stroke")
	}

	// 11. Redact filled black
	if rdFill := px(180, 140); rdFill.R > 10 || rdFill.G > 10 || rdFill.B > 10 {
		t.Errorf("Redact /IC black center = %+v, want black", rdFill)
	}

	// 12. Redact stroked red only (white center, red edge)
	if rdMid := px(300, 140); rdMid.R < 250 || rdMid.G < 250 || rdMid.B < 250 {
		t.Errorf("Redact stroke-only center = %+v, want white", rdMid)
	}
	if !hasColoredInBox(258, 135, 263, 145, func(c color.NRGBA) bool { return c.R > 200 && c.G < 40 }) {
		t.Error("Redact /C stroke-only edge not drawn in red")
	}

	// 13. Stamp: reddish tint inside + red border
	stMid := px(70, 65)
	if stMid.R < 240 || stMid.G >= stMid.R-10 {
		t.Errorf("Stamp tinted interior = %+v, want light crimson tint", stMid)
	}
	if !hasColoredInBox(20, 60, 24, 70, func(c color.NRGBA) bool { return c.R > 170 && c.G < 60 }) {
		t.Error("Stamp border not drawn")
	}

	// 14. FreeText: bluish tint inside + blue border
	ftMid := px(190, 65)
	if ftMid.B < 240 || ftMid.R >= ftMid.B-10 {
		t.Errorf("FreeText tinted interior = %+v, want light blue tint", ftMid)
	}
	if !hasColoredInBox(140, 60, 144, 70, func(c color.NRGBA) bool { return c.B > 180 && c.R < 60 }) {
		t.Error("FreeText border not drawn")
	}

	// 15. Existing /AP /N must take precedence over fallback (green, NOT red!).
	apMid := px(300, 65)
	if apMid.G < 235 || apMid.R > 20 {
		t.Errorf("annotation with /AP /N = %+v, want /AP green (fallback must not override)", apMid)
	}
}

// TestScanNestedFormXObjectClassification verifies recursive Form XObject
// inspection up to depth 8 (images, inline images, vector paths, cycles, depth cap).
func TestScanNestedFormXObjectClassification(t *testing.T) {
	baseDoc := New()
	for i := 0; i < 5; i++ {
		baseDoc.AddPageSize(PageSize{W: 200, H: 200})
	}
	r0 := NewReaderOrFail(t, docBytes(t, baseDoc))
	u := Update(r0)

	// Helper wrapping leaf content in `depth` nested Form XObjects.
	wrapInForms := func(leaf []byte, leafRes Dict, depth int) (Ref, Dict) {
		curRef := Ref{Num: u.add(&rawStream{
			dict: Dict{
				"Type": Name("XObject"), "Subtype": Name("Form"),
				"BBox":      Array{0.0, 0.0, 200.0, 200.0},
				"Resources": leafRes,
			},
			data: leaf,
		})}
		for d := 1; d < depth; d++ {
			nextRef := Ref{Num: u.add(&rawStream{
				dict: Dict{
					"Type": Name("XObject"), "Subtype": Name("Form"),
					"BBox":      Array{0.0, 0.0, 200.0, 200.0},
					"Resources": Dict{"XObject": Dict{"Sub": curRef}},
				},
				data: []byte("/Sub Do\n"),
			})}
			curRef = nextRef
		}
		return curRef, Dict{"XObject": Dict{"Root": curRef}}
	}

	setPage := func(idx int, content []byte, res Dict) {
		pNum, _ := r0.pageObjectNumber(idx)
		pd := cloneDict(u.pageDict(pNum, 0))
		pd["Contents"] = Ref{Num: u.add(&rawStream{dict: Dict{}, data: content})}
		pd["Resources"] = res
		u.set(pNum, pd)
	}

	// Page 0: 5-level nested Form wrapping an Image XObject -> PageScanned.
	imgRef := Ref{Num: u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": int64(2), "Height": int64(2),
			"BitsPerComponent": int64(8), "ColorSpace": Name("DeviceGray"),
		},
		data: []byte{200, 200, 200, 200},
	})}
	_, res0 := wrapInForms([]byte("q 200 0 0 200 0 0 cm /Im0 Do Q\n"), Dict{"XObject": Dict{"Im0": imgRef}}, 5)
	setPage(0, []byte("/Root Do\n"), res0)

	// Page 1: 5-level nested Form wrapping an inline image -> PageScanned (hasInlineImage).
	_, res1 := wrapInForms([]byte("q 200 0 0 200 0 0 cm BI /W 2 /H 2 /CS /G /BPC 8 ID \x80\x80\x80\x80 EI Q\n"), Dict{}, 5)
	setPage(1, []byte("/Root Do\n"), res1)

	// Page 2: 5-level nested Form wrapping vector strokes -> PageVector (hasVectorPaint).
	_, res2 := wrapInForms([]byte("0 0 100 100 re f\n"), Dict{}, 5)
	setPage(2, []byte("/Root Do\n"), res2)

	// Page 3: Cyclic Form XObject (FormA -> FormB -> FormA) -> must not hang/panic.
	formANum := u.add(&rawStream{dict: Dict{}, data: nil})
	formBNum := u.add(&rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Form"),
			"BBox":      Array{0.0, 0.0, 200.0, 200.0},
			"Resources": Dict{"XObject": Dict{"FA": Ref{Num: formANum}}},
		},
		data: []byte("/FA Do\n"),
	})
	u.set(formANum, &rawStream{
		dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Form"),
			"BBox":      Array{0.0, 0.0, 200.0, 200.0},
			"Resources": Dict{"XObject": Dict{"FB": Ref{Num: formBNum}}},
		},
		data: []byte("/FB Do\n"),
	})
	setPage(3, []byte("/FA Do\n"), Dict{"XObject": Dict{"FA": Ref{Num: formANum}}})

	// Page 4: 11-level nested Form (exceeds depth limit 8) -> stops cleanly without panic.
	_, res4 := wrapInForms([]byte("0 0 100 100 re f\n"), Dict{}, 11)
	setPage(4, []byte("/Root Do\n"), res4)

	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())

	c0 := classifyPage(r, 0)
	if c0.kind != PageScanned || len(c0.images) != 1 {
		t.Errorf("page 0 (5-deep image Form) = %s (imgs=%d), want scanned", c0.kind, len(c0.images))
	}
	c1 := classifyPage(r, 1)
	if c1.kind != PageScanned || !c1.hasInlineImage {
		t.Errorf("page 1 (5-deep inline image Form) = %s (inline=%v), want scanned", c1.kind, c1.hasInlineImage)
	}
	c2 := classifyPage(r, 2)
	if c2.kind != PageVector || !c2.hasVectorPaint {
		t.Errorf("page 2 (5-deep vector Form) = %s (vec=%v), want vector", c2.kind, c2.hasVectorPaint)
	}
	c3 := classifyPage(r, 3)
	if c3.kind != PageBlank {
		t.Errorf("page 3 (cyclic empty Form) = %s, want blank", c3.kind)
	}
	c4 := classifyPage(r, 4)
	if c4.hasVectorPaint {
		t.Errorf("page 4 (11-deep Form > max depth 8) unexpectedly exceeded depth limit")
	}
}

// TestScanPageClassificationInvisibleAndStrayText verifies pageHasOnlyInvisibleText
// and accurate classification of tiny stray text over scans or vector-outlined forms.
func TestScanPageClassificationInvisibleAndStrayText(t *testing.T) {
	scanImg := image.NewNRGBA(image.Rect(0, 0, 200, 200))
	drawFilledRect(scanImg, 0, 0, 200, 200, color.NRGBA{250, 250, 250, 255})

	doc := New()
	im, err := doc.AddImage(scanImg)
	if err != nil {
		t.Fatal(err)
	}

	// Page 0: Scan + render-mode-3 invisible OCR text.
	p0 := doc.AddPageSize(PageSize{W: 200, H: 200})
	p0.DrawImage(im, 0, 0, 200, 200)
	p0.SetFont(Helvetica, 12)
	p0.op("BT 3 Tr /F1 12 Tf 20 100 Td (INVISIBLE OCR LAYER) Tj ET")

	// Page 1: Scan + render-mode-7 clip-only invisible text.
	p1 := doc.AddPageSize(PageSize{W: 200, H: 200})
	p1.DrawImage(im, 0, 0, 200, 200)
	p1.SetFont(Helvetica, 12)
	p1.op("BT 7 Tr /F1 12 Tf 20 100 Td (CLIP ONLY TEXT) Tj ET")

	// Page 2: Huge scan + tiny stray digital page number "1".
	p2 := doc.AddPageSize(PageSize{W: 200, H: 200})
	p2.DrawImage(im, 0, 0, 200, 200)
	p2.SetFont(Helvetica, 9)
	p2.SetFillColor(Black)
	p2.Text(98, 190, "1")

	// Page 3: Vector-outlined form + tiny stray digital page number "1".
	p3 := doc.AddPageSize(PageSize{W: 200, H: 200})
	p3.SetFillColor(Black)
	p3.Rect(20, 40, 160, 12, Fill)
	p3.SetFont(Helvetica, 9)
	p3.Text(98, 190, "1")

	// Page 4: Short born-digital title page "Chapter 1" (no images, no vectors).
	p4 := doc.AddPageSize(PageSize{W: 200, H: 200})
	p4.SetFont(Helvetica, 16)
	p4.SetFillColor(Black)
	p4.Text(50, 100, "Chapter 1")

	r := NewReaderOrFail(t, docBytes(t, doc))

	if !pageHasOnlyInvisibleText(r, 0) {
		t.Error("page 0 (mode 3 text) should report pageHasOnlyInvisibleText == true")
	}
	if !pageHasOnlyInvisibleText(r, 1) {
		t.Error("page 1 (mode 7 text) should report pageHasOnlyInvisibleText == true")
	}
	if pageHasOnlyInvisibleText(r, 2) {
		t.Error("page 2 (visible page number '1') should report pageHasOnlyInvisibleText == false")
	}

	if got := classifyPage(r, 0).kind; got != PageScanned {
		t.Errorf("page 0 kind = %s, want scanned", got)
	}
	if got := classifyPage(r, 1).kind; got != PageScanned {
		t.Errorf("page 1 kind = %s, want scanned", got)
	}
	if got := classifyPage(r, 2).kind; got != PageScanned {
		t.Errorf("page 2 (scan + stray '1') kind = %s, want scanned", got)
	}
	if got := classifyPage(r, 3).kind; got != PageVector {
		t.Errorf("page 3 (vector form + stray '1') kind = %s, want vector", got)
	}
	if got := classifyPage(r, 4).kind; got != PageDigital {
		t.Errorf("page 4 (short digital title) kind = %s, want digital", got)
	}
}

// TestScanAcquireRotatedCTMShiftedCropBoxAndUserUnit verifies:
// 1. 90° and 270° rotated image CTMs in tryNativeScanDecode match RenderPage orientation.
// 2. Shifted CropBox + /Rotate 90 + /UserUnit 1.5 acquisition produces exact dimensions & pixels.
// 3. Corrupt image streams never panic during acquireScannedPageImage.
func TestScanAcquireRotatedCTMShiftedCropBoxAndUserUnit(t *testing.T) {
	// Distinct 4-quadrant test pattern (40x20):
	// TL=Red, TR=Green, BL=Blue, BR=Yellow.
	quadImg := image.NewNRGBA(image.Rect(0, 0, 40, 20))
	drawFilledRect(quadImg, 0, 0, 20, 10, color.NRGBA{240, 20, 20, 255})    // TL Red
	drawFilledRect(quadImg, 20, 0, 40, 10, color.NRGBA{20, 220, 20, 255})   // TR Green
	drawFilledRect(quadImg, 0, 10, 20, 20, color.NRGBA{20, 40, 240, 255})   // BL Blue
	drawFilledRect(quadImg, 20, 10, 40, 20, color.NRGBA{240, 220, 20, 255}) // BR Yellow

	// 1. Verify all 4 90°/270° rotated CTM matrices match RenderPage corner-for-corner!
	ctmCases := []struct {
		name string
		cm   string
	}{
		{"rot90_cw", "0 -40 20 0 0 40 cm"},
		{"rot270_cw", "0 40 -20 0 20 0 cm"},
		{"rot90_flipX", "0 -40 -20 0 20 40 cm"},
		{"rot270_flipX", "0 40 20 0 0 0 cm"},
	}
	for _, tc := range ctmCases {
		t.Run(tc.name, func(t *testing.T) {
			d := New()
			d.Compress = false
			p := d.AddPageSize(PageSize{W: 20, H: 40})
			im, err := d.AddImage(quadImg)
			if err != nil {
				t.Fatal(err)
			}
			// Register image on page then replace content with explicit rotated CTM.
			p.DrawImage(im, 0, 0, 1, 1)
			r0 := NewReaderOrFail(t, docBytes(t, d))
			origImgs, err := r0.PageImages(0)
			if err != nil || len(origImgs) != 1 {
				t.Fatalf("orig PageImages: len=%d err=%v", len(origImgs), err)
			}
			u := Update(r0)
			pNum, _ := r0.pageObjectNumber(0)
			pd := cloneDict(u.pageDict(pNum, 0))
			pd["Contents"] = Ref{Num: u.add(&rawStream{
				dict: Dict{},
				data: []byte("q " + tc.cm + " /" + string(origImgs[0].Name) + " Do Q\n"),
			})}
			u.set(pNum, pd)
			var buf bytes.Buffer
			if _, err := u.WriteTo(&buf); err != nil {
				t.Fatal(err)
			}
			r := NewReaderOrFail(t, buf.Bytes())
			imgs, err := r.PageImages(0)
			if err != nil || len(imgs) != 1 {
				t.Fatalf("PageImages: len=%d err=%v", len(imgs), err)
			}
			native, ok := tryNativeScanDecode(imgs[0], 0)
			if !ok {
				t.Fatal("tryNativeScanDecode returned false for 90°/270° CTM")
			}
			ref, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeRasterImages: true})
			if err != nil {
				t.Fatal(err)
			}
			if native.Bounds().Dx() != 20 || native.Bounds().Dy() != 40 {
				t.Fatalf("native dims = %v, want 20x40", native.Bounds())
			}
			// Compare center of each of the 4 quadrants between native decode and RenderPage!
			for _, pt := range [][2]int{{5, 10}, {15, 10}, {5, 30}, {15, 30}} {
				nc := native.NRGBAAt(pt[0], pt[1])
				rc := color.NRGBAModel.Convert(ref.At(pt[0], pt[1])).(color.NRGBA)
				if absInt(int(nc.R)-int(rc.R)) > 5 || absInt(int(nc.G)-int(rc.G)) > 5 || absInt(int(nc.B)-int(rc.B)) > 5 {
					t.Errorf("%s at %v: native=%+v, render=%+v", tc.name, pt, nc, rc)
				}
			}
		})
	}

	// 2. Shifted CropBox [50 60 250 360] + Rotate 90 + UserUnit 1.5 on MediaBox [0 0 400 500].
	// Visible unrotated area: 200x300 user units * 1.5 = 300x450 pt.
	// After Rotate 90: effective displayed page size is 450x300 pt!
	d2 := New()
	d2.Compress = false
	p2 := d2.AddPageSize(PageSize{W: 400, H: 500})
	// Paint bright magenta across entire MediaBox outside CropBox (must NOT appear after acquisition!).
	p2.SetFillColor(RGB(255, 0, 255))
	p2.Rect(0, 0, 400, 500, Fill)
	// Draw our 4-quadrant image inside CropBox [50..250, 60..360] (top-left y = 500-360=140, h=300).
	im2, err := d2.AddImage(quadImg)
	if err != nil {
		t.Fatal(err)
	}
	p2.DrawImage(im2, 50, 140, 200, 300)

	r2Base := NewReaderOrFail(t, docBytes(t, d2))
	u2 := Update(r2Base)
	pNum2, _ := r2Base.pageObjectNumber(0)
	pd2 := cloneDict(u2.pageDict(pNum2, 0))
	pd2["CropBox"] = Array{50.0, 60.0, 250.0, 360.0}
	pd2["Rotate"] = int64(90)
	pd2["UserUnit"] = 1.5
	u2.set(pNum2, pd2)
	var buf2 bytes.Buffer
	if _, err := u2.WriteTo(&buf2); err != nil {
		t.Fatal(err)
	}

	r2 := NewReaderOrFail(t, buf2.Bytes())
	info2 := classifyPage(r2, 0)
	if math.Abs(info2.pageW-450) > 0.5 || math.Abs(info2.pageH-300) > 0.5 {
		t.Fatalf("classifyPage dims = %gx%g, want 450x300", info2.pageW, info2.pageH)
	}
	if info2.dominantCoverage < 0.95 {
		t.Errorf("dominantCoverage with UserUnit 1.5 = %.3f, want ~1.0", info2.dominantCoverage)
	}
	acq, effDPI, err := acquireScannedPageImage(r2, 0, info2, 72, false)
	if err != nil {
		t.Fatalf("acquireScannedPageImage: %v", err)
	}
	if acq.Bounds().Dx() != 450 || acq.Bounds().Dy() != 300 {
		t.Fatalf("acquired dims = %v, want 450x300", acq.Bounds())
	}
	if math.Abs(effDPI-72) > 1 {
		t.Errorf("effDPI = %g, want 72", effDPI)
	}
	// After 90° CW rotation of [TL=Red, TR=Green, BL=Blue, BR=Yellow]:
	// Top-Left is Blue, Top-Right is Red, Bottom-Left is Yellow, Bottom-Right is Green!
	checkQuad := func(label string, x, y int, wantR, wantG, wantB uint8) {
		c := acq.NRGBAAt(x, y)
		if absInt(int(c.R)-int(wantR)) > 15 || absInt(int(c.G)-int(wantG)) > 15 || absInt(int(c.B)-int(wantB)) > 15 {
			t.Errorf("rotated+cropped+UserUnit %s at (%d,%d) = %+v, want ~(%d,%d,%d)", label, x, y, c, wantR, wantG, wantB)
		}
	}
	checkQuad("TL(Blue)", 110, 75, 20, 40, 240)
	checkQuad("TR(Red)", 340, 75, 240, 20, 20)
	checkQuad("BL(Yellow)", 110, 225, 240, 220, 20)
	checkQuad("BR(Green)", 340, 225, 20, 220, 20)

	// 3. A corrupt full-page image stream must not panic, and must not be
	// acquired as the blank sheet RenderPage is left with once the image
	// is skipped: converting that replaced the page with white paper and
	// reported success. It is reported instead, and the converter keeps
	// the original page (best effort) or stops.
	badPDF := rawImagePage(t, []byte{0xDE, 0xAD, 0xBE, 0xEF},
		"/Width 100 /Height 100 /BitsPerComponent 8 /ColorSpace /DeviceRGB /Filter /DCTDecode",
		"q 612 0 0 792 0 0 cm /Im0 Do Q")
	rBad := NewReaderOrFail(t, badPDF)
	infoBad := classifyPage(rBad, 0)
	blankImg, _, err := acquireScannedPageImage(rBad, 0, infoBad, 72, false)
	if err == nil {
		t.Fatalf("acquireScannedPageImage acquired %v from a page whose only image cannot be decoded", blankImg.Bounds())
	}
}

// TestScanCapScanDimensions verifies area-box downscaling caps oversized scans
// cleanly while leaving normal-sized scans untouched and preserving sharp strokes.
func TestScanCapScanDimensions(t *testing.T) {
	// 1. Nil and <= maxSide images are returned untouched with scale 1.0.
	if out, s := capScanDimensions(nil, 4200); out != nil || s != 1.0 {
		t.Errorf("capScanDimensions(nil) = (%v, %g), want (nil, 1)", out, s)
	}
	small := image.NewNRGBA(image.Rect(0, 0, 800, 600))
	if out, s := capScanDimensions(small, 4200); out != small || s != 1.0 {
		t.Errorf("small image should not be rescaled: same=%v scale=%g", out == small, s)
	}

	// 2. Oversized landscape scan 2400x1600 capped to maxSide=600 -> 600x400, scale=0.25.
	big := image.NewNRGBA(image.Rect(0, 0, 2400, 1600))
	drawFilledRect(big, 0, 0, 2400, 1600, color.NRGBA{255, 255, 255, 255})
	// 4px dark horizontal rule across the middle -> maps to 1px crisp dark line at y=200!
	drawFilledRect(big, 200, 800, 2200, 804, color.NRGBA{0, 0, 0, 255})
	// Solid blue corner block.
	drawFilledRect(big, 0, 0, 400, 400, color.NRGBA{20, 60, 200, 255})

	capped, scale := capScanDimensions(big, 600)
	if capped.Bounds().Dx() != 600 || capped.Bounds().Dy() != 400 {
		t.Fatalf("capped dims = %v, want 600x400", capped.Bounds())
	}
	if math.Abs(scale-0.25) > 1e-6 {
		t.Errorf("scale = %g, want 0.25", scale)
	}
	// Solid blue region stays exact.
	bc := capped.NRGBAAt(50, 50)
	if bc.R != 20 || bc.G != 60 || bc.B != 200 || bc.A != 255 {
		t.Errorf("solid blue pixel = %+v, want (20,60,200,255)", bc)
	}
	// 4px dark rule scaled by 0.25 stays completely dark (not dropped by aliasing!).
	rc := capped.NRGBAAt(300, 200)
	if rc.R > 5 || rc.G > 5 || rc.B > 5 {
		t.Errorf("4px dark stroke at y=200 after 4x area box downscale = %+v, want black", rc)
	}

	// 3. Oversized portrait scan 1000x2500 capped to maxSide=500 -> 200x500, scale=0.2.
	tall := image.NewNRGBA(image.Rect(0, 0, 1000, 2500))
	cappedTall, scaleTall := capScanDimensions(tall, 500)
	if cappedTall.Bounds().Dx() != 200 || cappedTall.Bounds().Dy() != 500 || math.Abs(scaleTall-0.2) > 1e-6 {
		t.Errorf("portrait cap = %v scale=%g, want 200x500 scale=0.2", cappedTall.Bounds(), scaleTall)
	}
}
