package gopdf

import (
	"bytes"
	"math"
	"strings"
	"testing"
)

func TestExtendedActionSubtypesRoundTrip(t *testing.T) {
	doc := New()
	p := doc.AddPage()
	actions := []Action{
		{Type: "Thread", ThreadTitle: "Lead Story", BeadIndex: 2, File: "issue.pdf"},
		{Type: "Sound", Volume: 0.75, Synchronous: true, Repeat: true, Mix: true},
		{Type: "Movie", MovieTitle: "Demo Clip", Operation: "Play"},
		{Type: "SetOCGState", OCGStates: []OCGStateChange{
			{State: "OFF", Layers: []string{"Draft", "Grid"}},
			{State: "Toggle", Layers: []string{"Notes"}},
		}, PreserveRB: true},
		{Type: "Rendition", RenditionOp: 0, RenditionName: "IntroVideo", JavaScript: "app.beep(0);"},
		{Type: "Trans", Transition: &PageTransition{Style: "Dissolve", Duration: 1.5}},
		{Type: "GoTo3DView", View3DName: "Isometric", TargetAnnot: "Engine3D"},
		{Type: "ImportData", File: "values.fdf"},
		{Type: "RichMediaExecute", Command: "playScene", CommandArgs: "scene1"},
	}
	for i, act := range actions {
		y := 20 + float64(i)*30
		p.AddActionLink(20, y, 120, 20, act)
	}

	r := NewReaderOrFail(t, docBytes(t, doc))
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatalf("Annotations: %v", err)
	}
	if len(annots) != len(actions) {
		t.Fatalf("got %d annotations, want %d", len(annots), len(actions))
	}
	for i, want := range actions {
		got := annots[i].Action
		if got == nil {
			t.Fatalf("annot[%d] (%s): nil Action", i, want.Type)
		}
		if got.Type != want.Type {
			t.Errorf("annot[%d] Type = %q, want %q", i, got.Type, want.Type)
		}
		switch want.Type {
		case "Thread":
			if got.ThreadTitle != "Lead Story" || got.BeadIndex != 2 || got.File != "issue.pdf" {
				t.Errorf("Thread = %+v", got)
			}
		case "Sound":
			if got.Volume != 0.75 || !got.Synchronous || !got.Repeat || !got.Mix {
				t.Errorf("Sound = %+v", got)
			}
		case "Movie":
			if got.MovieTitle != "Demo Clip" || got.Operation != "Play" {
				t.Errorf("Movie = %+v", got)
			}
		case "SetOCGState":
			if !got.PreserveRB || len(got.OCGStates) != 2 || len(got.OCGStates[0].Layers) != 2 || got.OCGStates[1].State != "Toggle" {
				t.Errorf("SetOCGState = %+v", got)
			}
		case "Rendition":
			if got.RenditionOp != 0 || got.RenditionName != "IntroVideo" || got.JavaScript != "app.beep(0);" {
				t.Errorf("Rendition = %+v", got)
			}
		case "Trans":
			if got.Transition == nil || got.Transition.Style != "Dissolve" || got.Transition.Duration != 1.5 {
				t.Errorf("Trans = %+v", got.Transition)
			}
		case "GoTo3DView":
			if got.View3DName != "Isometric" || got.TargetAnnot != "Engine3D" {
				t.Errorf("GoTo3DView = %+v", got)
			}
		case "ImportData":
			if got.File != "values.fdf" {
				t.Errorf("ImportData = %+v", got)
			}
		case "RichMediaExecute":
			if got.Command != "playScene" || got.CommandArgs != "scene1" {
				t.Errorf("RichMediaExecute = %+v", got)
			}
		}
	}
}

func TestFDFAndXFDFExportImportRoundTrip(t *testing.T) {
	// Author an interactive form PDF.
	buildForm := func(nameVal string, agreed bool, country string) []byte {
		doc := New()
		p := doc.AddPage()
		if err := p.AddTextField("applicant", 50, 50, 200, 20, FieldOptions{Value: nameVal}); err != nil {
			t.Fatal(err)
		}
		if err := p.AddCheckbox("agree", 50, 90, 16, FieldOptions{Selected: agreed}); err != nil {
			t.Fatal(err)
		}
		if err := p.AddChoiceField("country", 50, 130, 160, 20, []string{"Italy", "France", "Spain"}, FieldOptions{Value: country}); err != nil {
			t.Fatal(err)
		}
		return docBytes(t, doc)
	}

	filled := NewReaderOrFail(t, buildForm("Ada Lovelace", true, "Italy"))

	// Export FDF and verify parsing.
	var fdfBuf bytes.Buffer
	if err := filled.ExportFDF(&fdfBuf, "application.pdf"); err != nil {
		t.Fatalf("ExportFDF: %v", err)
	}
	if !strings.HasPrefix(fdfBuf.String(), "%FDF-1.2") {
		t.Fatalf("FDF missing header: %q", fdfBuf.String())
	}
	fdFDF, err := ParseFDF(fdfBuf.Bytes())
	if err != nil {
		t.Fatalf("ParseFDF: %v", err)
	}
	if fdFDF.File != "application.pdf" || fdFDF.Fields["applicant"] != "Ada Lovelace" || fdFDF.Fields["country"] != "Italy" || fdFDF.Fields["agree"] == "" {
		t.Errorf("ParseFDF = %+v", fdFDF)
	}

	// Import FDF into a blank copy of the form via Updater.
	blank1 := NewReaderOrFail(t, buildForm("", false, ""))
	u1 := Update(blank1)
	if err := u1.ImportFDF(fdfBuf.Bytes()); err != nil {
		t.Fatalf("ImportFDF: %v", err)
	}
	var out1 bytes.Buffer
	if _, err := u1.WriteTo(&out1); err != nil {
		t.Fatal(err)
	}
	got1 := map[string]string{}
	for _, f := range NewReaderOrFail(t, out1.Bytes()).FormFields() {
		got1[f.Name] = f.Value
	}
	if got1["applicant"] != "Ada Lovelace" || got1["country"] != "Italy" || got1["agree"] == "" {
		t.Errorf("after ImportFDF fields = %+v", got1)
	}

	// Export XFDF and verify parsing + Updater.ImportXFDF.
	var xfdfBuf bytes.Buffer
	if err := filled.ExportXFDF(&xfdfBuf, "application.pdf"); err != nil {
		t.Fatalf("ExportXFDF: %v", err)
	}
	fdXFDF, err := ParseXFDF(xfdfBuf.Bytes())
	if err != nil {
		t.Fatalf("ParseXFDF: %v", err)
	}
	if fdXFDF.File != "application.pdf" || fdXFDF.Fields["applicant"] != "Ada Lovelace" || fdXFDF.Fields["country"] != "Italy" {
		t.Errorf("ParseXFDF = %+v", fdXFDF)
	}

	blank2 := NewReaderOrFail(t, buildForm("", false, ""))
	u2 := Update(blank2)
	if err := u2.ImportXFDF(xfdfBuf.Bytes()); err != nil {
		t.Fatalf("ImportXFDF: %v", err)
	}
	var out2 bytes.Buffer
	if _, err := u2.WriteTo(&out2); err != nil {
		t.Fatal(err)
	}
	got2 := map[string]string{}
	for _, f := range NewReaderOrFail(t, out2.Bytes()).FormFields() {
		got2[f.Name] = f.Value
	}
	if got2["applicant"] != "Ada Lovelace" || got2["country"] != "Italy" || got2["agree"] == "" {
		t.Errorf("after ImportXFDF fields = %+v", got2)
	}

	// Verify nested hierarchical XFDF and FDF parsing.
	nestedXFDF := `<?xml version="1.0" encoding="UTF-8"?>
<xfdf xmlns="http://ns.adobe.com/xfdf/"><f href="nested.pdf"/><fields><field name="addr"><field name="city"><value>Milan</value></field></field></fields></xfdf>`
	nfd, err := ParseXFDF([]byte(nestedXFDF))
	if err != nil || nfd.Fields["addr.city"] != "Milan" {
		t.Errorf("nested ParseXFDF = %+v, err=%v", nfd, err)
	}
	nestedFDF := `%FDF-1.2
1 0 obj << /FDF << /F (nested.pdf) /Fields [ << /T (addr) /Kids [ << /T (city) /V (Rome) >> ] >> ] >> >> endobj
trailer << /Root 1 0 R >>
%%EOF`
	nfd2, err := ParseFDF([]byte(nestedFDF))
	if err != nil || nfd2.Fields["addr.city"] != "Rome" {
		t.Errorf("nested ParseFDF = %+v, err=%v", nfd2, err)
	}
}

func TestMeasurementsViewportsRectilinearGeoAnd3D(t *testing.T) {
	doc := New()
	doc.SetPageSize(PageSize{W: 600, H: 400})
	p := doc.AddPage()

	orig := [2]float64{10, 20}
	p.AddViewport(Viewport{
		Name: "FloorPlan",
		Rect: [4]float64{20, 30, 250, 180},
		Measure: &MeasureDict{
			Subtype:    "RL",
			ScaleRatio: "1 in = 10 ft",
			X:          []NumberFormat{{Unit: "ft", ConversionFactor: 10.0 / 72.0, FractionDisplay: "D", Precision: 100}},
			Distance:   []NumberFormat{{Unit: "ft", ConversionFactor: 10.0 / 72.0, LabelPos: "S"}},
			Area:       []NumberFormat{{Unit: "sq ft", ConversionFactor: 1.0}},
			Origin:     &orig,
			CYX:        1.0,
		},
	})
	p.AddViewport(Viewport{
		Name: "GeoMap",
		Rect: [4]float64{300, 30, 260, 200},
		Measure: &MeasureDict{
			Subtype: "GEO",
			Bounds:  []float64{0, 0, 0, 1, 1, 1, 1, 0},
			GCS:     &GeoCoordSystem{Type: "GEOGCS", EPSG: 4326, WKT: `GEOGCS["WGS 84"]`},
			PDU:     [3]string{"KM", "SQKM", "DEG"},
			GPTS:    []float64{45.4, 9.1, 45.5, 9.1, 45.5, 9.2, 45.4, 9.2},
			LPTS:    []float64{0, 0, 0, 1, 1, 1, 1, 0},
		},
	})
	p.AddViewport(Viewport{
		Name: "CAD3D",
		Rect: [4]float64{20, 230, 200, 140},
		Measure: &MeasureDict{
			Subtype: "3D",
			Units:   "mm",
			Label:   "Part length",
			Value:   42.5,
		},
	})

	r := NewReaderOrFail(t, docBytes(t, doc))
	vps, err := r.PageViewports(0)
	if err != nil {
		t.Fatalf("PageViewports: %v", err)
	}
	if len(vps) != 3 {
		t.Fatalf("PageViewports len = %d, want 3", len(vps))
	}
	if vps[0].Name != "FloorPlan" || math.Abs(vps[0].Rect[0]-20) > 1e-3 || vps[0].Measure == nil ||
		vps[0].Measure.ScaleRatio != "1 in = 10 ft" || len(vps[0].Measure.X) != 1 || vps[0].Measure.Origin == nil {
		t.Errorf("vp[0] = %+v (measure=%+v)", vps[0], vps[0].Measure)
	}
	if vps[1].Name != "GeoMap" || vps[1].Measure == nil || vps[1].Measure.Subtype != "GEO" ||
		vps[1].Measure.GCS == nil || vps[1].Measure.GCS.EPSG != 4326 || vps[1].Measure.PDU[0] != "KM" || len(vps[1].Measure.GPTS) != 8 {
		t.Errorf("vp[1] = %+v (measure=%+v)", vps[1], vps[1].Measure)
	}
	if vps[2].Name != "CAD3D" || vps[2].Measure == nil || vps[2].Measure.Subtype != "3D" || vps[2].Measure.Units != "mm" || vps[2].Measure.Value != 42.5 {
		t.Errorf("vp[2] = %+v (measure=%+v)", vps[2], vps[2].Measure)
	}

	// Incremental update replacing viewports.
	u := Update(r)
	if err := u.SetPageViewports(0, []Viewport{{Name: "UpdatedPlan", Rect: [4]float64{0, 0, 100, 100}, Measure: &MeasureDict{Subtype: "RL", ScaleRatio: "1:50"}}}); err != nil {
		t.Fatalf("SetPageViewports: %v", err)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	vps2, err := NewReaderOrFail(t, out.Bytes()).PageViewports(0)
	if err != nil || len(vps2) != 1 || vps2[0].Name != "UpdatedPlan" || vps2[0].Measure.ScaleRatio != "1:50" {
		t.Errorf("updated viewports = %+v, err=%v", vps2, err)
	}
}

func TestDocumentRequirementsRoundTripAndUpdate(t *testing.T) {
	doc := New()
	doc.AddPage()
	if err := doc.AddRequirement(Requirement{}); err == nil {
		t.Error("expected error for empty Requirement.Type")
	}
	if err := doc.AddRequirement(Requirement{
		Type:    "OCInteract",
		Version: "1.7",
		Handlers: []RequirementHandler{
			{Type: "NoOp", DisplayName: "Layer interaction"},
		},
	}); err != nil {
		t.Fatalf("AddRequirement: %v", err)
	}
	r := NewReaderOrFail(t, docBytes(t, doc))
	reqs := r.Requirements()
	if len(reqs) != 1 || reqs[0].Type != "OCInteract" || reqs[0].Version != "1.7" || len(reqs[0].Handlers) != 1 || reqs[0].Handlers[0].DisplayName != "Layer interaction" {
		t.Fatalf("Requirements = %+v", reqs)
	}
	u := Update(r)
	if err := u.AddRequirement(Requirement{Type: "DigitalSignature"}); err != nil {
		t.Fatalf("Updater.AddRequirement: %v", err)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	reqs2 := NewReaderOrFail(t, out.Bytes()).Requirements()
	if len(reqs2) != 2 || reqs2[1].Type != "DigitalSignature" {
		t.Errorf("updated Requirements = %+v", reqs2)
	}
}
