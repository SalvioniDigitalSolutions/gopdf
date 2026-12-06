package gopdf

import (
	"bytes"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestExtensionsDictRoundTripAndUpdate(t *testing.T) {
	doc := New()
	doc.AddPage()
	if err := doc.AddExtension(DeveloperExtension{}); err == nil {
		t.Error("expected error for empty Prefix")
	}
	if err := doc.AddExtension(DeveloperExtension{Prefix: "ADBE", BaseVersion: "1.7", ExtensionLevel: 3}); err != nil {
		t.Fatalf("AddExtension ADBE: %v", err)
	}
	if err := doc.AddExtension(DeveloperExtension{Prefix: "ISO_", BaseVersion: "2.0", ExtensionLevel: 32001}); err != nil {
		t.Fatalf("AddExtension ISO_: %v", err)
	}
	// Replace existing ADBE entry.
	if err := doc.AddExtension(DeveloperExtension{Prefix: "ADBE", BaseVersion: "1.7", ExtensionLevel: 8}); err != nil {
		t.Fatalf("AddExtension replace: %v", err)
	}

	r := NewReaderOrFail(t, docBytes(t, doc))
	exts := r.Extensions()
	if len(exts) != 2 {
		t.Fatalf("Extensions len = %d, want 2: %+v", len(exts), exts)
	}
	if exts[0].Prefix != "ADBE" || exts[0].BaseVersion != "1.7" || exts[0].ExtensionLevel != 8 {
		t.Errorf("exts[0] = %+v", exts[0])
	}
	if exts[1].Prefix != "ISO_" || exts[1].BaseVersion != "2.0" || exts[1].ExtensionLevel != 32001 {
		t.Errorf("exts[1] = %+v", exts[1])
	}

	// Incremental update adds a third extension.
	u := Update(r)
	if err := u.AddExtension(DeveloperExtension{Prefix: "GPDF", ExtensionLevel: 1}); err != nil {
		t.Fatalf("Updater.AddExtension: %v", err)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatalf("Updater.WriteTo: %v", err)
	}
	exts2 := NewReaderOrFail(t, out.Bytes()).Extensions()
	if len(exts2) != 3 || exts2[1].Prefix != "GPDF" || exts2[1].BaseVersion != "1.7" || exts2[1].ExtensionLevel != 1 {
		t.Errorf("updated extensions = %+v", exts2)
	}
}

func TestOCMDPoliciesAndVisibilityExpressions(t *testing.T) {
	// Part 1: Mix of ON and OFF layers with /VE (/And, /Or, /Not, nested) and /P policies.
	doc := New()
	doc.SetPageSize(PageSize{W: 200, H: 100})
	lOn, err := doc.AddLayer("On", true)
	if err != nil {
		t.Fatal(err)
	}
	lOff, err := doc.AddLayer("Off", false)
	if err != nil {
		t.Fatal(err)
	}
	mAndVisible, err := doc.AddLayerVisibilityExpr(OCAnd(OCGExpr(lOn), OCNot(OCGExpr(lOff))))
	if err != nil {
		t.Fatal(err)
	}
	mAndHidden, err := doc.AddLayerVisibilityExpr(OCAnd(OCGExpr(lOn), OCGExpr(lOff)))
	if err != nil {
		t.Fatal(err)
	}
	mOrVisible, err := doc.AddLayerVisibilityExpr(OCOr(OCGExpr(lOff), OCGExpr(lOn)))
	if err != nil {
		t.Fatal(err)
	}
	mPolicyAllOff, err := doc.AddLayerMembership(PolicyAllOff, lOff)
	if err != nil {
		t.Fatal(err)
	}

	p := doc.AddPage()
	// Region 1 (x=0..40): visible red box via OCAnd(On, OCNot(Off))
	p.BeginLayerMembership(mAndVisible)
	p.SetFillColor(RGB(220, 20, 20))
	p.Rect(0, 0, 40, 100, Fill)
	p.EndLayer()
	// Region 2 (x=50..90): HIDDEN green box via OCAnd(On, Off)
	p.BeginLayerMembership(mAndHidden)
	p.SetFillColor(RGB(20, 200, 20))
	p.Rect(50, 0, 40, 100, Fill)
	p.EndLayer()
	// Region 3 (x=100..140): visible blue box via OCOr(Off, On)
	p.BeginLayerMembership(mOrVisible)
	p.SetFillColor(RGB(20, 40, 220))
	p.Rect(100, 0, 40, 100, Fill)
	p.EndLayer()
	// Region 4 (x=150..190): visible yellow box via PolicyAllOff(Off)
	p.BeginLayerMembership(mPolicyAllOff)
	p.SetFillColor(RGB(220, 200, 20))
	p.Rect(150, 0, 40, 100, Fill)
	p.EndLayer()

	r := NewReaderOrFail(t, docBytes(t, doc))
	img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	checkColor := func(x, y int, wantR, wantG, wantB uint8, label string) {
		t.Helper()
		rr, gg, bb, _ := img.At(x, y).RGBA()
		gotR, gotG, gotB := uint8(rr>>8), uint8(gg>>8), uint8(bb>>8)
		diff := func(a, b uint8) int {
			if a > b {
				return int(a - b)
			}
			return int(b - a)
		}
		if diff(gotR, wantR) > 10 || diff(gotG, wantG) > 10 || diff(gotB, wantB) > 10 {
			t.Errorf("%s at (%d,%d): got rgb(%d,%d,%d), want rgb(%d,%d,%d)",
				label, x, y, gotR, gotG, gotB, wantR, wantG, wantB)
		}
	}
	checkColor(20, 50, 220, 20, 20, "OCAnd(On, Not(Off)) visible")
	checkColor(70, 50, 255, 255, 255, "OCAnd(On, Off) hidden")
	checkColor(120, 50, 20, 40, 220, "OCOr(Off, On) visible")
	checkColor(170, 50, 220, 200, 20, "PolicyAllOff(Off) visible")

	// Part 2: When ALL layers are ON, OCNot(On) must STILL hide content!
	docAllOn := New()
	docAllOn.SetPageSize(PageSize{W: 100, H: 100})
	allOn, _ := docAllOn.AddLayer("AlwaysOn", true)
	mNotOn, _ := docAllOn.AddLayerVisibilityExpr(OCNot(OCGExpr(allOn)))
	p2 := docAllOn.AddPage()
	p2.BeginLayerMembership(mNotOn)
	p2.SetFillColor(RGB(0, 0, 0))
	p2.Rect(0, 0, 100, 100, Fill)
	p2.EndLayer()
	img2, err := NewReaderOrFail(t, docBytes(t, docAllOn)).RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatalf("RenderPage allOn: %v", err)
	}
	rr, gg, bb, _ := img2.At(50, 50).RGBA()
	if rr>>8 < 240 || gg>>8 < 240 || bb>>8 < 240 {
		t.Errorf("OCNot(On) when no layers are hidden painted rgb(%d,%d,%d), want white", rr>>8, gg>>8, bb>>8)
	}
}

func TestLosslessFilterEncodersAndCCITTFaxImage(t *testing.T) {
	// Test every lossless encoder on empty, repetitive, and multi-KB varied data
	// (forcing LZW 9->10->11->12 bit transitions and table clear-code resets).
	var varied bytes.Buffer
	for i := 0; i < 12000; i++ {
		varied.WriteByte(byte((i*31 + (i >> 3) ^ (i >> 7)) & 0xFF))
	}
	repetitive := bytes.Repeat([]byte("AAAABBBCCDEFGHIJ\x00\x00\x00\x00\x00"), 200)
	payloads := [][]byte{{}, []byte("Hello, PDF filters!"), repetitive, varied.Bytes()}

	rBase := onePageReader(t)
	for _, payload := range payloads {
		for _, chain := range [][]StreamFilter{
			{FilterFlate},
			{FilterLZW},
			{FilterASCII85},
			{FilterASCIIHex},
			{FilterRunLength},
			{FilterFlate, FilterASCII85},
			{FilterRunLength, FilterLZW, FilterASCIIHex},
		} {
			stm, err := NewFilteredStream(nil, payload, chain...)
			if err != nil {
				t.Fatalf("NewFilteredStream(%v): %v", chain, err)
			}
			got, err := rBase.decodeStream(stm.Dict, stm.Raw())
			if err != nil {
				t.Fatalf("decodeStream(%v, len=%d): %v", chain, len(payload), err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("round-trip mismatch for %v (len=%d vs %d)", chain, len(got), len(payload))
			}
		}
	}

	// Test CCITT Group 4 image writing and verify with both gopdf and Poppler.
	const w, h = 64, 64
	pix := make([]byte, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			// Black border + diagonal cross.
			if x < 4 || x >= w-4 || y < 4 || y >= h-4 || x == y || x+y == w-1 {
				pix[y*w+x] = 1
			}
		}
	}
	doc := New()
	doc.SetPageSize(PageSize{W: 64, H: 64})
	imgRef, err := doc.AddCCITTFaxImage(pix, w, h)
	if err != nil {
		t.Fatalf("AddCCITTFaxImage: %v", err)
	}
	p := doc.AddPage()
	p.DrawImage(imgRef, 0, 0, 64, 64)
	pdfBytes := docBytes(t, doc)
	if !bytes.Contains(pdfBytes, []byte("/Filter /CCITTFaxDecode")) {
		t.Fatal("expected /Filter /CCITTFaxDecode in output")
	}

	r := NewReaderOrFail(t, pdfBytes)
	ims, err := r.PageImages(0)
	if err != nil {
		t.Fatalf("PageImages: %v", err)
	}
	if len(ims) != 1 {
		t.Fatalf("PageImages = %d, want 1", len(ims))
	}
	dec, err := ims[0].Decode()
	if err != nil {
		t.Fatalf("CCITT image Decode: %v", err)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			rr, _, _, _ := dec.At(x, y).RGBA()
			isBlack := rr>>8 < 128
			wantBlack := pix[y*w+x] != 0
			if isBlack != wantBlack {
				t.Fatalf("CCITT decoded pixel (%d,%d): black=%v, want %v", x, y, isBlack, wantBlack)
			}
		}
	}

	// Cross-check with Poppler pdftoppm if available.
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		dir := t.TempDir()
		inPath := filepath.Join(dir, "ccitt.pdf")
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
		// Sample border (black) and interior (white).
		r0, _, _, _ := popImg.At(1, 1).RGBA()
		r1, _, _, _ := popImg.At(20, 10).RGBA()
		if r0>>8 >= 64 {
			t.Errorf("Poppler border pixel (1,1) gray=%d, want black", r0>>8)
		}
		if r1>>8 <= 192 {
			t.Errorf("Poppler interior pixel (20,10) gray=%d, want white", r1>>8)
		}
	}
}

func TestAttachmentRelatedFilesAndCollectionItems(t *testing.T) {
	ts := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)
	doc := New()
	doc.AddPage()
	err := doc.AttachWithOptions("report.html", []byte("<h1>Hello</h1>"), AttachmentOptions{
		Description: "HTML report",
		MIMEType:    "text/html",
		RelatedFiles: []RelatedFileInput{
			{Name: "style.css", MIMEType: "text/css", Data: []byte("h1 { color: red; }")},
		},
		CollectionItem: map[string]any{
			"Category": "Quarterly",
			"Order":    int64(2),
			"Updated":  ts,
		},
	})
	if err != nil {
		t.Fatalf("AttachWithOptions: %v", err)
	}

	r := NewReaderOrFail(t, docBytes(t, doc))
	atts := r.Attachments()
	if len(atts) != 1 {
		t.Fatalf("Attachments len = %d, want 1", len(atts))
	}
	a := atts[0]
	if a.MIMEType != "text/html" {
		t.Errorf("MIMEType = %q, want text/html", a.MIMEType)
	}
	if len(a.RelatedFiles) != 1 || a.RelatedFiles[0].Name != "style.css" {
		t.Fatalf("RelatedFiles = %+v", a.RelatedFiles)
	}
	rfData, err := a.RelatedFiles[0].Data()
	if err != nil || string(rfData) != "h1 { color: red; }" {
		t.Errorf("RelatedFile Data = %q, err=%v", rfData, err)
	}
	if a.CollectionItem["Category"] != "Quarterly" || a.CollectionItem["Order"] != int64(2) {
		t.Errorf("CollectionItem = %+v", a.CollectionItem)
	}
	if gotT, ok := a.CollectionItem["Updated"].(time.Time); !ok || !gotT.Equal(ts) {
		t.Errorf("CollectionItem Updated = %v (%T), want %v", a.CollectionItem["Updated"], a.CollectionItem["Updated"], ts)
	}

	// Also verify incremental Updater.AttachWithOptions.
	u := Update(r)
	if err := u.AttachWithOptions("data.csv", []byte("a,b\n1,2\n"), AttachmentOptions{
		MIMEType:     "text/csv",
		RelatedFiles: []RelatedFileInput{{Name: "schema.json", Data: []byte(`{"v":1}`)}},
		CollectionItem: map[string]any{
			"Category": "Raw",
		},
	}); err != nil {
		t.Fatalf("Updater.AttachWithOptions: %v", err)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	atts2 := NewReaderOrFail(t, out.Bytes()).Attachments()
	if len(atts2) != 2 || len(atts2[0].RelatedFiles) != 1 || atts2[0].CollectionItem["Category"] != "Raw" {
		t.Errorf("updated attachments = %+v", atts2)
	}
}
