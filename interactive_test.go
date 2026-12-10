package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"testing"
)

func TestExtendedAnnotationsAndAppearances(t *testing.T) {
	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 300, H: 400})

	p.AddSquiggly(10, 10, 80, 14, "typo", NoteOptions{Author: "Alice"})
	p.AddFreeText(10, 40, 120, 30, "Free note", NoteOptions{Author: "Bob"})
	p.AddLineAnnotation(10, 90, 110, 110, "arrow", NoteOptions{Color: RGB(0, 128, 0)})
	p.AddPolygonAnnotation([][2]float64{{10, 130}, {60, 130}, {35, 170}}, "triangle", NoteOptions{})
	p.AddPolyLineAnnotation([][2]float64{{80, 130}, {120, 150}, {150, 130}}, "zigzag", NoteOptions{})
	p.AddStamp(10, 190, 90, 30, "Approved", "signed off", NoteOptions{})
	p.AddCaret(120, 190, 12, 16, "insert here", NoteOptions{})
	p.AddInk([][][2]float64{{{10, 240}, {40, 260}, {80, 240}}}, "signature stroke", NoteOptions{})
	p.AddRedactAnnotation(10, 280, 100, 24, "REDACTED", NoteOptions{})
	p.AddWatermarkAnnotation(150, 280, 100, 40, "DRAFT", NoteOptions{})
	p.AddActionLink(10, 340, 80, 20, Action{Type: "Named", Named: "NextPage"})

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatalf("Annotations: %v", err)
	}
	if len(annots) != 11 {
		t.Fatalf("got %d annotations, want 11", len(annots))
	}

	seen := map[AnnotType]Annotation{}
	for _, a := range annots {
		seen[a.Type] = a
	}
	for _, want := range []AnnotType{
		AnnotSquiggly, AnnotFreeText, AnnotLine, AnnotPolygon, AnnotPolyLine,
		AnnotStamp, AnnotCaret, AnnotInk, AnnotRedact, AnnotWatermark, AnnotLink,
	} {
		if _, ok := seen[want]; !ok {
			t.Errorf("missing annotation type %s", want)
		}
	}
	if seen[AnnotStamp].StampName != "Approved" {
		t.Errorf("StampName = %q, want Approved", seen[AnnotStamp].StampName)
	}
	if seen[AnnotRedact].OverlayText != "REDACTED" {
		t.Errorf("OverlayText = %q, want REDACTED", seen[AnnotRedact].OverlayText)
	}
	if len(seen[AnnotPolygon].Vertices) != 3 {
		t.Errorf("Polygon vertices = %d, want 3", len(seen[AnnotPolygon].Vertices))
	}
	if len(seen[AnnotInk].InkList) != 1 || len(seen[AnnotInk].InkList[0]) != 3 {
		t.Errorf("InkList = %+v", seen[AnnotInk].InkList)
	}
	if seen[AnnotLink].Action == nil || seen[AnnotLink].Action.Type != "Named" || seen[AnnotLink].Action.Named != "NextPage" {
		t.Errorf("Link Action = %+v", seen[AnnotLink].Action)
	}

	// Render with IncludeAnnotations: true (using authored /AP streams).
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeAnnotations: true})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	if isAllWhite(img) {
		t.Fatal("rendered annotations page is completely white")
	}
}

func TestSynthesizedFallbackAnnotationAppearances(t *testing.T) {
	// Build a page with annotations that have NO /AP entry at all, and verify
	// that RenderPage(IncludeAnnotations: true) synthesizes visible pixels for
	// every subtype!
	doc := New()
	doc.AddPageSize(PageSize{W: 300, H: 300})
	raw := docBytes(t, doc)
	r0 := NewReaderOrFail(t, raw)
	u := Update(r0)

	noAPAnnots := Array{
		Dict{"Type": Name("Annot"), "Subtype": Name("Highlight"), "Rect": Array{10.0, 260.0, 70.0, 280.0}, "C": Array{1.0, 1.0, 0.0}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Underline"), "Rect": Array{80.0, 260.0, 140.0, 280.0}, "C": Array{1.0, 0.0, 0.0}},
		Dict{"Type": Name("Annot"), "Subtype": Name("StrikeOut"), "Rect": Array{150.0, 260.0, 210.0, 280.0}, "C": Array{1.0, 0.0, 0.0}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Squiggly"), "Rect": Array{220.0, 260.0, 280.0, 280.0}, "C": Array{0.0, 0.7, 0.0}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Square"), "Rect": Array{10.0, 210.0, 70.0, 240.0}, "C": Array{0.0, 0.0, 1.0}, "IC": Array{0.8, 0.8, 1.0}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Circle"), "Rect": Array{80.0, 210.0, 140.0, 240.0}, "C": Array{0.0, 0.5, 0.0}, "IC": Array{0.8, 1.0, 0.8}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Line"), "Rect": Array{150.0, 210.0, 210.0, 240.0}, "L": Array{155.0, 215.0, 205.0, 235.0}, "C": Array{0.8, 0.0, 0.0}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Polygon"), "Rect": Array{220.0, 210.0, 280.0, 240.0}, "Vertices": Array{225.0, 215.0, 275.0, 215.0, 250.0, 235.0}, "C": Array{0.5, 0.0, 0.5}, "IC": Array{0.9, 0.7, 0.9}},
		Dict{"Type": Name("Annot"), "Subtype": Name("PolyLine"), "Rect": Array{10.0, 160.0, 70.0, 190.0}, "Vertices": Array{15.0, 165.0, 40.0, 185.0, 65.0, 165.0}, "C": Array{0.0, 0.4, 0.8}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Ink"), "Rect": Array{80.0, 160.0, 140.0, 190.0}, "InkList": Array{Array{85.0, 165.0, 110.0, 185.0, 135.0, 165.0}}, "C": Array{0.0, 0.0, 0.6}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Text"), "Rect": Array{150.0, 160.0, 174.0, 184.0}, "C": Array{1.0, 0.85, 0.2}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Caret"), "Rect": Array{190.0, 160.0, 210.0, 180.0}, "C": Array{0.0, 0.4, 0.9}},
		Dict{"Type": Name("Annot"), "Subtype": Name("FreeText"), "Rect": Array{220.0, 160.0, 280.0, 190.0}, "C": Array{1.0, 0.95, 0.8}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Stamp"), "Rect": Array{10.0, 100.0, 90.0, 130.0}, "C": Array{0.8, 0.1, 0.1}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Redact"), "Rect": Array{110.0, 100.0, 190.0, 130.0}, "C": Array{0.9, 0.0, 0.0}, "IC": Array{0.0, 0.0, 0.0}},
		Dict{"Type": Name("Annot"), "Subtype": Name("Watermark"), "Rect": Array{210.0, 100.0, 280.0, 130.0}, "C": Array{0.5, 0.5, 0.5}},
	}
	pageNum, _ := r0.pageObjectNumber(0)
	pd := cloneDict(u.pageDict(pageNum, 0))
	pd["Annots"] = noAPAnnots
	u.set(pageNum, pd)

	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, out.Bytes())
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeAnnotations: true})
	if err != nil {
		t.Fatal(err)
	}
	// Check that non-white pixels were painted in each region.
	hasInkIn := func(x0, y0, x1, y1 int) bool {
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				rr, gg, bb, _ := img.At(x, y).RGBA()
				if rr>>8 < 250 || gg>>8 < 250 || bb>>8 < 250 {
					return true
				}
			}
		}
		return false
	}
	// PDF y=260..280 maps to image y=20..40; y=210..240 -> 60..90; y=160..190 -> 110..140; y=100..130 -> 170..200.
	regions := []struct {
		name           string
		x0, y0, x1, y1 int
	}{
		{"Highlight", 10, 20, 70, 40},
		{"Underline", 80, 20, 140, 40},
		{"StrikeOut", 150, 20, 210, 40},
		{"Squiggly", 220, 20, 280, 40},
		{"Square", 10, 60, 70, 90},
		{"Circle", 80, 60, 140, 90},
		{"Line", 150, 60, 210, 90},
		{"Polygon", 220, 60, 280, 90},
		{"PolyLine", 10, 110, 70, 140},
		{"Ink", 80, 110, 140, 140},
		{"Text", 150, 116, 174, 140},
		{"Caret", 190, 120, 210, 140},
		{"FreeText", 220, 110, 280, 140},
		{"Stamp", 10, 170, 90, 200},
		{"Redact", 110, 170, 190, 200},
		{"Watermark", 210, 170, 280, 200},
	}
	for _, rg := range regions {
		if !hasInkIn(rg.x0, rg.y0, rg.x1, rg.y1) {
			t.Errorf("synthesized %s annotation painted no pixels in (%d,%d)-(%d,%d)",
				rg.name, rg.x0, rg.y0, rg.x1, rg.y1)
		}
	}
}

func TestNavigationViewerPrefsActionsThumbnailsCollectionsArticlesTransitions(t *testing.T) {
	doc := New()
	doc.Compress = false
	p1 := doc.AddPageSize(PageSize{W: 400, H: 600})
	p2 := doc.AddPageSize(PageSize{W: 400, H: 600})

	// ViewerPreferences, PageLayout, PageMode
	pickTray := true
	doc.SetViewerPreferences(ViewerPreferences{
		HideToolbar:           true,
		DisplayDocTitle:       true,
		Direction:             "R2L",
		PrintScaling:          "None",
		Duplex:                "DuplexFlipLongEdge",
		PickTrayByPDFSize:     &pickTray,
		NumCopies:             2,
		NonFullScreenPageMode: "UseOutlines",
	})
	doc.SetPageLayout("TwoColumnLeft")
	doc.SetPageMode("UseThumbs")

	// Named Destinations
	doc.AddNamedDestination("chapter2", p2, 120)
	doc.AddNamedDestination("intro", p1, 40)

	// OpenAction with chained Next
	top := 500.0
	doc.SetOpenAction(Action{
		Type: "GoTo",
		Dest: &Destination{Page: 1, Fit: "XYZ", Top: &top},
		Next: []Action{
			{Type: "JavaScript", JavaScript: "app.alert('ready');"},
		},
	})

	// Various link actions (GoToR, Launch, ResetForm, SubmitForm, Hide)
	nw := true
	p1.AddActionLink(10, 10, 50, 20, Action{Type: "GoToR", File: "other.pdf", DestName: "sec1", NewWindow: &nw})
	p1.AddActionLink(10, 40, 50, 20, Action{Type: "Launch", File: "readme.txt"})
	p1.AddActionLink(10, 70, 50, 20, Action{Type: "ResetForm", Fields: []string{"name"}, Flags: 1})
	p1.AddActionLink(10, 100, 50, 20, Action{Type: "SubmitForm", URI: "https://example.invalid/submit", Fields: []string{"name"}, Flags: 4})
	p1.AddActionLink(10, 130, 50, 20, Action{Type: "Hide", Fields: []string{"secret"}, Hide: true})

	// Page Thumbnail on p1
	thumb := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			thumb.SetRGBA(x, y, color.RGBA{10, 120, 240, 255})
		}
	}
	p1.SetThumbnail(thumb)

	// Collection (Portfolio)
	doc.SetCollection(Collection{
		View:       "T",
		InitialDoc: "cover.pdf",
		SortKeys:   []string{"Title"},
		SortAsc:    []bool{true},
		Schema: map[string]CollectionField{
			"Title": {Subtype: "S", Name: "Document Title", Order: 1, Visible: true},
		},
	})

	// Article thread spanning p1 and p2
	doc.AddArticle(Article{
		Title:    "Main Story",
		Author:   "Reporter",
		Subject:  "News",
		Keywords: "lead",
		Beads: []ArticleBead{
			{Page: 0, Rect: [4]float64{20, 40, 160, 500}},
			{Page: 1, Rect: [4]float64{20, 40, 160, 300}},
		},
	})

	// Page Transition on p1
	p1.SetTransition(PageTransition{
		Style:        "Split",
		Duration:     1.5,
		Dimension:    "V",
		Motion:       "O",
		Direction:    90,
		Scale:        1.0,
		PageDuration: 5.0,
	})

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)

	// Verify ViewerPreferences, PageLayout, PageMode
	vp := r.ViewerPreferences()
	if !vp.HideToolbar || !vp.DisplayDocTitle || vp.Direction != "R2L" || vp.PrintScaling != "None" ||
		vp.Duplex != "DuplexFlipLongEdge" || vp.PickTrayByPDFSize == nil || !*vp.PickTrayByPDFSize || vp.NumCopies != 2 {
		t.Errorf("ViewerPreferences mismatch: %+v", vp)
	}
	if r.PageLayout() != "TwoColumnLeft" || r.PageMode() != "UseThumbs" {
		t.Errorf("PageLayout=%q PageMode=%q", r.PageLayout(), r.PageMode())
	}

	// Verify Named Destinations
	dests := r.NamedDestinations()
	if len(dests) != 2 || dests["chapter2"].Page != 1 || dests["intro"].Page != 0 {
		t.Errorf("NamedDestinations = %+v", dests)
	}
	if dests["chapter2"].Top == nil || *dests["chapter2"].Top != 480 {
		t.Errorf("chapter2 Top = %v, want 480", dests["chapter2"].Top)
	}

	// Verify OpenAction & Next chain
	act, _ := r.OpenAction()
	if act == nil || act.Type != "GoTo" || act.Dest == nil || act.Dest.Page != 1 || len(act.Next) != 1 || act.Next[0].Type != "JavaScript" {
		t.Errorf("OpenAction = %+v", act)
	}

	// Verify Link Actions on p1
	annots, err := r.Annotations(0)
	if err != nil || len(annots) != 5 {
		t.Fatalf("p1 Annotations = %d, err=%v", len(annots), err)
	}
	if annots[0].Action.Type != "GoToR" || annots[0].Action.File != "other.pdf" || annots[0].Action.DestName != "sec1" {
		t.Errorf("GoToR action = %+v", annots[0].Action)
	}
	if annots[1].Action.Type != "Launch" || annots[1].Action.File != "readme.txt" {
		t.Errorf("Launch action = %+v", annots[1].Action)
	}
	if annots[2].Action.Type != "ResetForm" || len(annots[2].Action.Fields) != 1 {
		t.Errorf("ResetForm action = %+v", annots[2].Action)
	}
	if annots[3].Action.Type != "SubmitForm" || annots[3].Action.URI != "https://example.invalid/submit" {
		t.Errorf("SubmitForm action = %+v", annots[3].Action)
	}
	if annots[4].Action.Type != "Hide" || !annots[4].Action.Hide || len(annots[4].Action.Fields) != 1 {
		t.Errorf("Hide action = %+v", annots[4].Action)
	}

	// Verify Thumbnail
	gotThumb, err := r.PageThumbnail(0)
	if err != nil || gotThumb == nil {
		t.Fatalf("PageThumbnail: %v, %v", gotThumb, err)
	}
	if gotThumb.Bounds().Dx() != 4 || gotThumb.Bounds().Dy() != 4 {
		t.Errorf("thumbnail size = %v, want 4x4", gotThumb.Bounds())
	}
	tr, tg, tb, _ := gotThumb.At(1, 1).RGBA()
	if tr>>8 != 10 || tg>>8 != 120 || tb>>8 != 240 {
		t.Errorf("thumbnail pixel = (%d,%d,%d), want (10,120,240)", tr>>8, tg>>8, tb>>8)
	}

	// Verify Collection
	col := r.Collection()
	if col == nil || col.View != "T" || col.InitialDoc != "cover.pdf" || len(col.Schema) != 1 || col.Schema["Title"].Name != "Document Title" {
		t.Errorf("Collection = %+v", col)
	}

	// Verify Articles
	arts := r.Articles()
	if len(arts) != 1 || arts[0].Title != "Main Story" || len(arts[0].Beads) != 2 || arts[0].Beads[1].Page != 1 {
		t.Errorf("Articles = %+v", arts)
	}

	// Verify Transition
	trans, err := r.PageTransition(0)
	if err != nil || trans == nil || trans.Style != "Split" || trans.Duration != 1.5 || trans.Dimension != "V" || trans.Motion != "O" || trans.PageDuration != 5.0 {
		t.Errorf("PageTransition = %+v, err=%v", trans, err)
	}

	// Incremental update tests for SetNamedDestination, SetViewerPreferences, SetPageLayout, SetPageMode, SetOpenAction, SetPageTransition.
	u := Update(r)
	if err := u.SetNamedDestination("appendix", 1, 250); err != nil {
		t.Fatal(err)
	}
	if err := u.SetViewerPreferences(ViewerPreferences{FitWindow: true, CenterWindow: true}); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageLayout("OneColumn"); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageMode("FullScreen"); err != nil {
		t.Fatal(err)
	}
	if err := u.SetOpenAction(Action{Type: "Named", Named: "LastPage"}); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageTransition(1, PageTransition{Style: "Fade", Duration: 0.5, PageDuration: 3}); err != nil {
		t.Fatal(err)
	}
	var updated bytes.Buffer
	if _, err := u.WriteTo(&updated); err != nil {
		t.Fatal(err)
	}
	r2 := NewReaderOrFail(t, updated.Bytes())
	if d2 := r2.NamedDestinations(); d2["appendix"].Page != 1 || d2["intro"].Page != 0 {
		t.Errorf("updated NamedDestinations = %+v", d2)
	}
	if vp2 := r2.ViewerPreferences(); !vp2.FitWindow || !vp2.CenterWindow {
		t.Errorf("updated ViewerPreferences = %+v", vp2)
	}
	if r2.PageLayout() != "OneColumn" || r2.PageMode() != "FullScreen" {
		t.Errorf("updated Layout/Mode = %q/%q", r2.PageLayout(), r2.PageMode())
	}
	if oa2, _ := r2.OpenAction(); oa2 == nil || oa2.Type != "Named" || oa2.Named != "LastPage" {
		t.Errorf("updated OpenAction = %+v", oa2)
	}
	if tr2, err := r2.PageTransition(1); err != nil || tr2 == nil || tr2.Style != "Fade" || tr2.PageDuration != 3 {
		t.Errorf("updated PageTransition = %+v, err=%v", tr2, err)
	}
}

func isAllWhite(img image.Image) bool {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			if r>>8 < 252 || g>>8 < 252 || bl>>8 < 252 {
				return false
			}
		}
	}
	return true
}
