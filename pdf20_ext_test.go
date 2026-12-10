package gopdf

import (
	"bytes"
	"strings"
	"testing"
)

func TestPDF20UnencryptedWrapperDocument(t *testing.T) {
	// Build a real AES-256 encrypted inner PDF payload.
	inner := New()
	ip := inner.AddPage()
	ip.SetFont(Helvetica, 14)
	ip.Text(72, 72, "Top Secret Payload Content")
	inner.Encrypt("secret-pass", "owner-pass", AllowPrint, AES256)
	innerBytes := docBytes(t, inner)

	wrapper, err := NewEncryptedWrapper(
		"This PDF 2.0 document contains an encrypted payload requiring a compatible reader.",
		EncryptedPayloadInfo{
			FileName:    "protected.pdf",
			Subtype:     "Adobe.PPKLite",
			Version:     "2.0",
			Description: "Encrypted contract payload",
			Data:        innerBytes,
		},
	)
	if err != nil {
		t.Fatalf("NewEncryptedWrapper: %v", err)
	}
	wrapBytes := docBytes(t, wrapper)
	if !bytes.HasPrefix(wrapBytes, []byte("%PDF-2.0")) {
		t.Fatalf("wrapper does not start with %%PDF-2.0")
	}

	r := NewReaderOrFail(t, wrapBytes)
	coverText, err := r.PageText(0)
	if err != nil || !strings.Contains(coverText, "encrypted payload") {
		t.Errorf("cover text = %q, err=%v", coverText, err)
	}
	col := r.Collection()
	if col == nil || col.View != "H" || col.InitialDoc != "protected.pdf" {
		t.Errorf("Collection = %+v, want View=H InitialDoc=protected.pdf", col)
	}
	ep, err := r.EncryptedPayload()
	if err != nil {
		t.Fatalf("EncryptedPayload: %v", err)
	}
	if ep == nil || ep.FileName != "protected.pdf" || ep.Subtype != "Adobe.PPKLite" ||
		ep.Version != "2.0" || ep.Description != "Encrypted contract payload" {
		t.Fatalf("EncryptedPayload = %+v", ep)
	}
	if !bytes.Equal(ep.Data, innerBytes) {
		t.Fatal("extracted encrypted payload bytes differ from original")
	}
	// Open and decrypt the extracted inner PDF locally.
	rInner, err := NewReaderPassword(ep.Data, "secret-pass")
	if err != nil {
		t.Fatalf("NewReaderWithPassword on extracted payload: %v", err)
	}
	innerTxt, err := rInner.PageText(0)
	if err != nil || !strings.Contains(innerTxt, "Top Secret Payload Content") {
		t.Errorf("inner text = %q, err=%v", innerTxt, err)
	}

	// Non-wrapper PDF returns (nil, nil).
	plain := New()
	plain.AddPage()
	if epNil, err := NewReaderOrFail(t, docBytes(t, plain)).EncryptedPayload(); err != nil || epNil != nil {
		t.Errorf("plain PDF EncryptedPayload = (%+v, %v), want (nil, nil)", epNil, err)
	}
}

func TestPDF20CxFSpectralColors(t *testing.T) {
	// Build three spectral reflectance curves across 380..730nm (36 samples):
	// uniform white, crimson red (high reflectance >=600nm), and cobalt blue (high reflectance <=480nm).
	whiteSpec := make([]float64, 36)
	redSpec := make([]float64, 36)
	blueSpec := make([]float64, 36)
	for i := 0; i < 36; i++ {
		wl := 380 + i*10
		whiteSpec[i] = 1.0
		if wl >= 600 {
			redSpec[i] = 0.85
		} else {
			redSpec[i] = 0.04
		}
		if wl <= 490 {
			blueSpec[i] = 0.80
		} else {
			blueSpec[i] = 0.03
		}
	}

	// Verify spectral-to-sRGB integration produces physically accurate colours.
	scWhite := SpectralColor{Name: "PaperWhite", StartWavelength: 380, StepWavelength: 10, Reflectance: whiteSpec}
	scRed := SpectralColor{Name: "PANTONE 185 C", StartWavelength: 380, StepWavelength: 10, Reflectance: redSpec}
	scBlue := SpectralColor{Name: "ReflexBlue", StartWavelength: 380, StepWavelength: 10, Reflectance: blueSpec}

	cw := scWhite.ToSRGB()
	if cw.R < 245 || cw.G < 245 || cw.B < 245 {
		t.Errorf("PaperWhite ToSRGB = %+v, want near-white", cw)
	}
	cr := scRed.ToSRGB()
	if cr.R < 170 || cr.G > 80 || cr.B > 80 {
		t.Errorf("Red spectral ToSRGB = %+v, want red-dominant", cr)
	}
	cb := scBlue.ToSRGB()
	if cb.B < 170 || cb.R > 80 {
		t.Errorf("Blue spectral ToSRGB = %+v, want blue-dominant", cb)
	}
	if blk := (SpectralColor{}).ToSRGB(); blk != Black {
		t.Errorf("empty SpectralColor ToSRGB = %+v, want Black", blk)
	}

	cxfCat, err := BuildCxF([]SpectralColor{scRed})
	if err != nil {
		t.Fatalf("BuildCxF catalog: %v", err)
	}
	cxfPage, err := BuildCxF([]SpectralColor{scBlue})
	if err != nil {
		t.Fatalf("BuildCxF page: %v", err)
	}
	cxfAF, err := BuildCxF([]SpectralColor{scWhite})
	if err != nil {
		t.Fatalf("BuildCxF AF: %v", err)
	}

	doc := New()
	doc.SetPDF20()
	doc.AddOutputIntent(OutputIntent{
		Subtype:                   "GTS_PDFX",
		OutputConditionIdentifier: "FOGRA51",
		SpectralData:              cxfCat,
	})
	doc.AttachAssociated("paper.cxf", cxfAF, "application/cxf+xml", AFData, "Paper spectral profile")
	p := doc.AddPage()
	p.SetOutputIntent(OutputIntent{
		Subtype:                   "GTS_PDFX",
		OutputConditionIdentifier: "SpotPlate",
		SpectralData:              cxfPage,
	})

	r := NewReaderOrFail(t, docBytes(t, doc))
	catOIs := r.OutputIntents()
	if len(catOIs) != 1 || len(catOIs[0].SpectralData) == 0 {
		t.Fatalf("catalog OutputIntents = %+v", catOIs)
	}
	cols, err := r.SpectralColors()
	if err != nil {
		t.Fatalf("SpectralColors: %v", err)
	}
	if len(cols) != 3 {
		t.Fatalf("SpectralColors len = %d, want 3: %+v", len(cols), cols)
	}
	if cols[0].Name != "PANTONE 185 C" || len(cols[0].Reflectance) != 36 ||
		cols[1].Name != "ReflexBlue" || cols[2].Name != "PaperWhite" {
		t.Errorf("SpectralColors = %+v", cols)
	}
}

func TestParityEdgeCasesAndValidation(t *testing.T) {
	doc := New()
	p := doc.AddPage()

	// Graphics parity clamps, defaults & validation.
	p.SetRenderingIntent("")
	p.SetFlatness(-5)
	p.SetFlatness(200)
	p.SetTransferGamma(-1)
	p.SetBlackGeneration(-1)
	p.SetUndercolorRemoval(-1)
	p.SetOverprint(true, false, 0)
	if err := p.SetHalftone(Halftone{Type: 99}); err == nil {
		t.Error("expected error for unsupported halftone type")
	}
	if err := p.SetHalftone(Halftone{Type: 5}); err == nil {
		t.Error("expected error for empty Type 5 halftone")
	}
	if err := p.SetHalftone(Halftone{Type: 6, Width: 0, Height: 2}); err == nil {
		t.Error("expected error for Type 6 halftone with 0 width")
	}
	if err := p.SetHalftone(Halftone{Type: 10, XSquare: 0, YSquare: 2}); err == nil {
		t.Error("expected error for Type 10 halftone with 0 XSquare")
	}
	if err := p.SetHalftone(Halftone{Type: 16, Width: 0, Height: 2}); err == nil {
		t.Error("expected error for Type 16 halftone with 0 width")
	}
	// ICCBased 1-comp and 4-comp defaults + nil guard.
	if _, err := doc.DefineICCColorSpace([]byte("icc-gray"), 1, ""); err != nil {
		t.Errorf("DefineICCColorSpace N=1: %v", err)
	}
	if _, err := doc.DefineICCColorSpace([]byte("icc-cmyk"), 4, ""); err != nil {
		t.Errorf("DefineICCColorSpace N=4: %v", err)
	}
	p.SetFillICC(nil, 0.5)
	p.SetStrokeICC(nil, 0.5)
	if err := doc.AddAlternateImage(nil, nil, false); err == nil {
		t.Error("expected error for nil alternate image")
	}
	ccImg, err := doc.AddCCITTFaxImage(make([]byte, 16), 4, 4)
	if err != nil {
		t.Fatalf("AddCCITTFaxImage: %v", err)
	}
	if err := doc.AddAlternateImage(ccImg, ccImg, false); err == nil {
		t.Error("expected error for self-alternate image")
	}
	if _, err := doc.AddCCITTFaxImage(nil, 0, 4); err == nil {
		t.Error("expected error for 0-width CCITT image")
	}
	if _, err := doc.AddCCITTFaxImage([]byte{0}, 4, 4); err == nil {
		t.Error("expected error for short CCITT pixel buffer")
	}
	if err := p.AddReferenceXObject(ReferenceXObject{}, 0, 0, 10, 10, nil); err == nil {
		t.Error("expected error for empty ReferenceXObject File")
	}
	if err := p.AddReferenceXObject(ReferenceXObject{File: "a.pdf"}, 0, 0, 0, 10, nil); err == nil {
		t.Error("expected error for non-positive ReferenceXObject size")
	}
	if err := p.PaintFunctionShading(0, 0, 0, 10, "{ 0 }"); err == nil {
		t.Error("expected error for 0-width function shading")
	}
	if err := p.PaintFunctionShading(0, 0, 10, 10, ""); err == nil {
		t.Error("expected error for empty function shading program")
	}
	if err := p.PaintTriangleMesh([]MeshVertex{{X: 0, Y: 0}}); err == nil {
		t.Error("expected error for non-multiple-of-3 triangle mesh")
	}

	// OCMD validation & LayerMembership reuse.
	if _, err := doc.AddLayerMembership(PolicyAllOn); err == nil {
		t.Error("expected error for empty AddLayerMembership")
	}
	if _, err := doc.AddLayerMembership(PolicyAllOn, nil); err == nil {
		t.Error("expected error for nil layer in AddLayerMembership")
	}
	if _, err := doc.AddLayerVisibilityExpr(VisibilityExpr{}); err == nil {
		t.Error("expected error for bare VisibilityExpr root")
	}
	if _, err := doc.AddLayerVisibilityExpr(OCAnd()); err == nil {
		t.Error("expected error for empty OCAnd")
	}
	if _, err := doc.AddLayerVisibilityExpr(OCNot(OCGExpr(nil))); err == nil {
		t.Error("expected error for nil layer inside OCNot")
	}
	p.BeginLayerMembership(nil)

	// Filter error.
	if _, err := NewFilteredStream(nil, []byte("x"), StreamFilter("UnknownFilter")); err == nil {
		t.Error("expected error for unsupported write filter")
	}

	// Multimedia & prepress validation errors.
	if err := doc.AddAlternatePresentation("", AlternatePresentation{}); err == nil {
		t.Error("expected error for empty AddAlternatePresentation key")
	}
	if err := p.AddSoundAnnotation(0, 0, 10, 10, SoundObject{}, NoteOptions{}); err == nil {
		t.Error("expected error for 0 sampling rate")
	}
	if err := p.AddMovieAnnotation(0, 0, 10, 10, MovieObject{}, NoteOptions{}); err == nil {
		t.Error("expected error for empty movie file")
	}
	if err := p.Add3DAnnotation(0, 0, 10, 10, Artwork3D{}, NoteOptions{}); err == nil {
		t.Error("expected error for empty 3D data")
	}
	if err := p.AddRichMediaAnnotation(0, 0, 10, 10, RichMedia{}, NoteOptions{}); err == nil {
		t.Error("expected error for empty RichMedia assets")
	}
	if err := p.AddRichMediaAnnotation(0, 0, 10, 10, RichMedia{Assets: []RichMediaAsset{{Name: ""}}}, NoteOptions{}); err == nil {
		t.Error("expected error for empty RichMedia asset name")
	}
	if err := doc.SetImageOPI(nil, OPIDict{File: "x.tif"}); err == nil {
		t.Error("expected error for nil image OPI")
	}
	if err := doc.SetImageOPI(ccImg, OPIDict{}); err == nil {
		t.Error("expected error for empty OPI File")
	}
	if err := p.SetPieceInfo("", PieceData{}); err == nil {
		t.Error("expected error for empty page PieceInfo appName")
	}

	// PDF 2.0 wrapper & CxF validation errors.
	if _, err := NewEncryptedWrapper("cover", EncryptedPayloadInfo{}); err == nil {
		t.Error("expected error for empty encrypted payload filename")
	}
	if _, err := NewEncryptedWrapper("cover", EncryptedPayloadInfo{FileName: "a.pdf"}); err == nil {
		t.Error("expected error for empty encrypted payload subtype")
	}
	if _, err := NewEncryptedWrapper("cover", EncryptedPayloadInfo{FileName: "a.pdf", Subtype: "X"}); err == nil {
		t.Error("expected error for empty encrypted payload data")
	}
	if _, err := BuildCxF(nil); err == nil {
		t.Error("expected error for empty BuildCxF")
	}
	if _, err := BuildCxF([]SpectralColor{{Name: ""}}); err == nil {
		t.Error("expected error for empty SpectralColor Name")
	}
	if _, err := BuildCxF([]SpectralColor{{Name: "Spot"}}); err == nil {
		t.Error("expected error for empty SpectralColor Reflectance")
	}
	if _, err := ParseCxF([]byte("<not-xml")); err == nil {
		t.Error("expected error for invalid CxF XML")
	}
	if _, err := ParseCxF([]byte(`<CxF><Resources><ObjectCollection><Object Name="X"><ColorValues><ReflectanceSpectrum>notnum</ReflectanceSpectrum></ColorValues></Object></ObjectCollection></Resources></CxF>`)); err == nil {
		t.Error("expected error for non-numeric CxF sample")
	}

	// NumberFormat full formatting options + writePDFString escapes.
	p.AddViewport(Viewport{
		Name: "Detailed",
		Rect: [4]float64{0, 0, 50, 50},
		Measure: &MeasureDict{
			Subtype: "RL",
			X: []NumberFormat{{
				Unit: "m", ConversionFactor: 0.01, FractionDisplay: "D",
				Precision: 100, ThousandsSep: ",", DecimalSep: ".", Prefix: "~", Suffix: " approx", LabelPos: "P",
			}},
		},
	})
	var escBuf bytes.Buffer
	writePDFString(&escBuf, "a(b)c\\d\re\nf")
	if !bytes.Contains(escBuf.Bytes(), []byte(`\(`)) || !bytes.Contains(escBuf.Bytes(), []byte(`\r`)) || !bytes.Contains(escBuf.Bytes(), []byte(`\n`)) {
		t.Errorf("writePDFString escapes = %q", escBuf.String())
	}

	// FDF/XFDF error paths + out-of-range Reader/Updater checks.
	if _, err := ParseFDF([]byte("not fdf")); err == nil {
		t.Error("expected error for non-FDF input")
	}
	if _, err := ParseFDF([]byte("%FDF-1.2\n1 0 obj << >> endobj\n%%EOF")); err == nil {
		t.Error("expected error for FDF missing /FDF dict")
	}
	if _, err := ParseXFDF([]byte("<bad")); err == nil {
		t.Error("expected error for invalid XFDF")
	}

	r := NewReaderOrFail(t, docBytes(t, doc))
	if _, err := r.PageViewports(99); err == nil {
		t.Error("expected out-of-range PageViewports")
	}
	if vps, err := r.PageViewports(0); err != nil || len(vps) != 1 || vps[0].Measure.X[0].ThousandsSep != "," || vps[0].Measure.X[0].Prefix != "~" {
		t.Errorf("detailed NumberFormat round-trip = %+v, err=%v", vps, err)
	}
	if _, err := r.PagePieceInfo(99); err == nil {
		t.Error("expected out-of-range PagePieceInfo")
	}
	if _, err := r.PagePrinterMarks(99); err == nil {
		t.Error("expected out-of-range PagePrinterMarks")
	}
	if _, err := r.PageSeparationInfo(99); err == nil {
		t.Error("expected out-of-range PageSeparationInfo")
	}
	if _, err := r.PageTrapNetworks(99); err == nil {
		t.Error("expected out-of-range PageTrapNetworks")
	}
	if _, err := r.PageSounds(99); err == nil {
		t.Error("expected out-of-range PageSounds")
	}
	if _, err := r.PageMovies(99); err == nil {
		t.Error("expected out-of-range PageMovies")
	}
	if _, err := r.Page3DAnnotations(99); err == nil {
		t.Error("expected out-of-range Page3DAnnotations")
	}
	if _, err := r.PageRichMediaAnnotations(99); err == nil {
		t.Error("expected out-of-range PageRichMediaAnnotations")
	}
	if _, err := r.PageHalftoneOrigins(99); err == nil {
		t.Error("expected out-of-range PageHalftoneOrigins")
	}
	if _, err := r.ReferenceXObjects(99); err == nil {
		t.Error("expected out-of-range ReferenceXObjects")
	}

	u := Update(r)
	if err := u.AddExtension(DeveloperExtension{}); err == nil {
		t.Error("expected error for empty Updater.AddExtension")
	}
	if err := u.AddRequirement(Requirement{}); err == nil {
		t.Error("expected error for empty Updater.AddRequirement")
	}
	if err := u.SetPieceInfo("", PieceData{}); err == nil {
		t.Error("expected error for empty Updater.SetPieceInfo")
	}
	if err := u.SetPagePieceInfo(99, "App", PieceData{}); err == nil {
		t.Error("expected out-of-range Updater.SetPagePieceInfo")
	}
	if err := u.SetPagePieceInfo(0, "", PieceData{}); err == nil {
		t.Error("expected empty appName Updater.SetPagePieceInfo")
	}
	if err := u.SetPageViewports(99, nil); err == nil {
		t.Error("expected out-of-range Updater.SetPageViewports")
	}
	if err := u.SetPageViewports(0, nil); err != nil {
		t.Errorf("SetPageViewports clear: %v", err)
	}
	if err := u.ImportFDF([]byte("invalid")); err == nil {
		t.Error("expected error for invalid ImportFDF")
	}
	if err := u.ImportXFDF([]byte("<invalid")); err == nil {
		t.Error("expected error for invalid ImportXFDF")
	}
}
