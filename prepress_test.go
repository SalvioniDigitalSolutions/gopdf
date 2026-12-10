package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"testing"
	"time"
)

func TestPieceInfoCatalogPageUpdateAndRedactionStripping(t *testing.T) {
	ts := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	doc := New()
	if err := doc.SetPieceInfo("", PieceData{}); err == nil {
		t.Error("expected error for empty PieceInfo appName")
	}
	if err := doc.SetPieceInfo("MyDTPApp", PieceData{
		LastModified: ts,
		Private:      Dict{"Version": int64(4), "Profile": String("Print")},
	}); err != nil {
		t.Fatalf("Document.SetPieceInfo: %v", err)
	}
	p := doc.AddPage()
	p.SetFont(Helvetica, 12)
	p.Text(40, 40, "Confidential Secret")
	if err := p.SetPieceInfo("MyDTPApp", PieceData{
		LastModified: ts,
		Private:      Dict{"Spread": int64(1)},
	}); err != nil {
		t.Fatalf("Page.SetPieceInfo: %v", err)
	}

	r := NewReaderOrFail(t, docBytes(t, doc))
	catPI := r.PieceInfo()
	if pd, ok := catPI["MyDTPApp"]; !ok || !pd.LastModified.Equal(ts) || pd.Private["Version"] != int64(4) {
		t.Fatalf("Catalog PieceInfo = %+v", catPI)
	}
	pgPI, err := r.PagePieceInfo(0)
	if err != nil {
		t.Fatalf("PagePieceInfo: %v", err)
	}
	if pd, ok := pgPI["MyDTPApp"]; !ok || pd.Private["Spread"] != int64(1) {
		t.Fatalf("Page PieceInfo = %+v", pgPI)
	}

	// Incremental update.
	u := Update(r)
	if err := u.SetPieceInfo("SecondApp", PieceData{LastModified: ts, Private: Dict{"Flag": true}}); err != nil {
		t.Fatalf("Updater.SetPieceInfo: %v", err)
	}
	if err := u.SetPagePieceInfo(0, "SecondApp", PieceData{LastModified: ts, Private: Dict{"PageTag": String("A")}}); err != nil {
		t.Fatalf("Updater.SetPagePieceInfo: %v", err)
	}
	var upd bytes.Buffer
	if _, err := u.WriteTo(&upd); err != nil {
		t.Fatal(err)
	}
	rUpd := NewReaderOrFail(t, upd.Bytes())
	if len(rUpd.PieceInfo()) != 2 {
		t.Errorf("updated Catalog PieceInfo = %+v", rUpd.PieceInfo())
	}
	if pg2, _ := rUpd.PagePieceInfo(0); len(pg2) != 2 {
		t.Errorf("updated Page PieceInfo = %+v", pg2)
	}

	// Redaction must strip /PieceInfo cleanly so private copies cannot leak.
	rd := Redact(rUpd)
	rd.Text("Secret")
	var redOut bytes.Buffer
	if _, err := rd.WriteTo(&redOut); err != nil {
		t.Fatalf("Redact.WriteTo: %v", err)
	}
	rRed := NewReaderOrFail(t, redOut.Bytes())
	if len(rRed.PieceInfo()) != 0 {
		t.Errorf("redacted Catalog PieceInfo not stripped: %+v", rRed.PieceInfo())
	}
	if pgRed, _ := rRed.PagePieceInfo(0); len(pgRed) != 0 {
		t.Errorf("redacted Page PieceInfo not stripped: %+v", pgRed)
	}
}

func TestWebCaptureSpiderInfoRoundTrip(t *testing.T) {
	ts := time.Date(2026, 8, 10, 9, 15, 0, 0, time.UTC)
	doc := New()
	doc.AddPage()
	doc.SetWebCapture(WebCaptureInfo{
		Version: 1.0,
		ContentSets: []WebCaptureContentSet{
			{
				Subtype:      "SPS",
				ID:           "abc123",
				Title:        "Example Capture",
				ContentType:  "text/html",
				CreationTime: ts,
				URLs:         []string{"https://example.invalid/doc"},
			},
			{
				Subtype:     "SIS",
				ID:          "img456",
				ContentType: "image/png",
			},
		},
	})

	r := NewReaderOrFail(t, docBytes(t, doc))
	wc := r.WebCapture()
	if wc == nil || wc.Version != 1.0 || len(wc.ContentSets) != 2 {
		t.Fatalf("WebCapture = %+v", wc)
	}
	cs0 := wc.ContentSets[0]
	if cs0.Subtype != "SPS" || cs0.ID != "abc123" || cs0.Title != "Example Capture" ||
		cs0.ContentType != "text/html" || !cs0.CreationTime.Equal(ts) ||
		len(cs0.URLs) != 1 || cs0.URLs[0] != "https://example.invalid/doc" {
		t.Errorf("ContentSets[0] = %+v", cs0)
	}
	if wc.ContentSets[1].Subtype != "SIS" || wc.ContentSets[1].ContentType != "image/png" {
		t.Errorf("ContentSets[1] = %+v", wc.ContentSets[1])
	}
}

func TestPrepressPrinterMarksSeparationTrappingAndOPI(t *testing.T) {
	ts := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	doc := New()
	doc.SetPageSize(PageSize{W: 200, H: 200})
	doc.SetInfo(Info{Title: "Plate Proof", Trapped: "True"})

	m := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			m.SetRGBA(x, y, color.RGBA{120, 140, 160, 255})
		}
	}
	im1, err := doc.AddImage(m)
	if err != nil {
		t.Fatal(err)
	}
	im2, err := doc.AddImage(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.SetImageOPI(im1, OPIDict{
		Version:   "2.0",
		File:      "highres/cover.tif",
		MainImage: "cover.tif",
		Size:      [2]float64{2400, 3200},
		CropRect:  [4]float64{0, 0, 2400, 3200},
		Overprint: true,
		Inks:      "full_color",
	}); err != nil {
		t.Fatalf("SetImageOPI 2.0: %v", err)
	}
	if err := doc.SetImageOPI(im2, OPIDict{
		Version:    "1.3",
		File:       "highres/spot.eps",
		Size:       [2]float64{800, 600},
		Position:   [8]float64{0, 0, 0, 100, 100, 100, 100, 0},
		Resolution: [2]float64{300, 300},
	}); err != nil {
		t.Fatalf("SetImageOPI 1.3: %v", err)
	}

	p0 := doc.AddPage()
	p0.DrawImage(im1, 20, 20, 50, 50)
	p0.DrawImage(im2, 90, 20, 50, 50)
	p0.SetSeparationInfo(SeparationInfo{
		Pages:          []int{0, 1},
		DeviceColorant: "Cyan",
		ColorSpace:     "DeviceCMYK",
	})
	p0.AddPrinterMark(0, 0, 20, 20, PrinterMarkOptions{
		MarkName: "RegistrationTarget",
		Draw: func(sub *Page) {
			sub.SetFillColor(RGB(0, 0, 0))
			sub.Rect(0, 0, 20, 20, Fill)
		},
	})
	p0.AddTrapNetwork(TrapNetwork{
		LastModified: ts,
		AnnotStates:  []string{"On"},
		FontFauxing:  []string{"Courier"},
	})

	p1 := doc.AddPage()
	p1.SetSeparationInfo(SeparationInfo{
		Pages:          []int{0, 1},
		DeviceColorant: "Magenta",
		ColorSpace:     "DeviceCMYK",
	})

	r := NewReaderOrFail(t, docBytes(t, doc))
	if info := r.Info(); info.Trapped != "True" {
		t.Errorf("Info.Trapped = %q, want True", info.Trapped)
	}

	marks, err := r.PagePrinterMarks(0)
	if err != nil || len(marks) != 1 || marks[0].MarkName != "RegistrationTarget" {
		t.Fatalf("PagePrinterMarks = %+v, err=%v", marks, err)
	}
	// Rendering with IncludeAnnotations must paint the PrinterMark's black appearance stream!
	rendered, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeAnnotations: true})
	if err != nil {
		t.Fatalf("RenderPage PrinterMark: %v", err)
	}
	rr, gg, bb, _ := rendered.At(10, 10).RGBA()
	if rr>>8 > 20 || gg>>8 > 20 || bb>>8 > 20 {
		t.Errorf("PrinterMark appearance pixel (10,10) = rgb(%d,%d,%d), want black", rr>>8, gg>>8, bb>>8)
	}

	si0, err := r.PageSeparationInfo(0)
	if err != nil || si0 == nil || si0.DeviceColorant != "Cyan" || si0.ColorSpace != "DeviceCMYK" || len(si0.Pages) != 2 {
		t.Errorf("PageSeparationInfo(0) = %+v, err=%v", si0, err)
	}
	si1, err := r.PageSeparationInfo(1)
	if err != nil || si1 == nil || si1.DeviceColorant != "Magenta" {
		t.Errorf("PageSeparationInfo(1) = %+v, err=%v", si1, err)
	}

	traps, err := r.PageTrapNetworks(0)
	if err != nil || len(traps) != 1 || !traps[0].LastModified.Equal(ts) ||
		len(traps[0].AnnotStates) != 1 || traps[0].AnnotStates[0] != "On" ||
		len(traps[0].FontFauxing) != 1 || traps[0].FontFauxing[0] != "Courier" {
		t.Errorf("PageTrapNetworks = %+v, err=%v", traps, err)
	}

	ims, err := r.PageImages(0)
	if err != nil || len(ims) != 2 {
		t.Fatalf("PageImages = %d, err=%v", len(ims), err)
	}
	opi0 := ims[0].OPI()
	if opi0 == nil || opi0.Version != "2.0" || opi0.File != "highres/cover.tif" ||
		opi0.MainImage != "cover.tif" || !opi0.Overprint || opi0.Inks != "full_color" {
		t.Errorf("OPI 2.0 = %+v", opi0)
	}
	opi1 := ims[1].OPI()
	if opi1 == nil || opi1.Version != "1.3" || opi1.File != "highres/spot.eps" ||
		opi1.Resolution != [2]float64{300, 300} {
		t.Errorf("OPI 1.3 = %+v", opi1)
	}
}
