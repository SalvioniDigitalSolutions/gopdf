package gopdf

import (
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
	"strings"
	"testing"
)

// uprightOnlyOCR reads words only when the page is the right way up: the
// marker block sits at the left of the page's middle band.
type uprightOnlyOCR struct{ calls int }

func (e *uprightOnlyOCR) Recognize(img image.Image) ([]OCRWord, error) {
	e.calls++
	b := img.Bounds()
	if r, _, _, _ := img.At(b.Min.X+b.Dx()/10, b.Min.Y+b.Dy()/2).RGBA(); r < 0x4000 {
		return []OCRWord{{Text: "Agreement", Confidence: 0.96}, {Text: "between", Confidence: 0.95}, {Text: "parties", Confidence: 0.97}}, nil
	}
	return []OCRWord{{Text: "ʇuǝɯ", Confidence: 0.31}}, nil
}

// sameEitherWayOCR reads the same words whatever the orientation.
type sameEitherWayOCR struct{}

func (sameEitherWayOCR) Recognize(image.Image) ([]OCRWord, error) {
	return []OCRWord{{Text: "words", Confidence: 0.9}, {Text: "either", Confidence: 0.9}}, nil
}

func markerPage(markerLeft bool) *image.NRGBA {
	img := makePaperCanvas(400, 560, [3]uint8{255, 255, 255})
	x0 := 20
	if !markerLeft {
		x0 = 340
	}
	for y := 260; y < 300; y++ {
		for x := x0; x < x0+40; x++ {
			img.SetNRGBA(x, y, color.NRGBA{0, 0, 0, 255})
		}
	}
	return img
}

// TestScanOrientationRotationConfirmedByReading: Tesseract's OSD answered
// 180 for upright pages; the page was turned upside down and read as
// garbage. A rotation now stands only if the page does not read clearly
// better as it is.
func TestScanOrientationRotationConfirmedByReading(t *testing.T) {
	ctx := context.Background()
	eng := &uprightOnlyOCR{}
	if confirmPageRotation(ctx, eng, markerPage(true), 180) {
		t.Error("upright page: a 180° rotation was accepted")
	}
	if !confirmPageRotation(ctx, eng, markerPage(false), 180) {
		t.Error("upside-down page: the 180° rotation was refused")
	}
	if !confirmPageRotation(ctx, sameEitherWayOCR{}, markerPage(true), 180) {
		t.Error("an engine that reads the same both ways must leave the detector's answer standing")
	}
}

// TestScanBarcodeOverTextDropped: a false Codabar over prose made the
// converter drop the 42 confidently read words under it.
func TestScanBarcodeOverTextDropped(t *testing.T) {
	var words []analyzedWord
	for line := 0; line < 3; line++ {
		for i := 0; i < 4; i++ {
			words = append(words, analyzedWord{
				raw:        OCRLayoutWord{OCRWord: OCRWord{Text: "contract", Confidence: 0.96}},
				text:       "contract",
				alnumCount: 8,
				inkX0:      100 + i*70, inkX1: 160 + i*70,
				inkY0: 200 + line*30, inkY1: 214 + line*30,
			})
		}
	}
	bcs := []ConvertedBarcode{
		{Format: "CODABAR", Value: "A9A", X: 90, Y: 190, W: 300, H: 100},
		{Format: "QR", Value: "x", X: 500, Y: 500, W: 60, H: 60},
	}
	kept := dropBarcodesOverText(bcs, words, 600, 800, 600, 800)
	if len(kept) != 1 || kept[0].Format != "QR" {
		t.Fatalf("kept %+v, want only the QR code", kept)
	}
	if got := filterWordsOverlappingBarcodes(words, 600, 800, 600, 800, kept); len(got) != len(words) {
		t.Fatalf("%d of %d words left", len(got), len(words))
	}
	// Short, low-confidence hallucinations inside a real code still go.
	junk := []analyzedWord{{raw: OCRLayoutWord{OCRWord: OCRWord{Text: "F", Confidence: 0.4}}, text: "F", alnumCount: 1,
		inkX0: 510, inkX1: 520, inkY0: 510, inkY1: 520}}
	if got := filterWordsOverlappingBarcodes(junk, 600, 800, 600, 800, kept); len(got) != 0 {
		t.Fatalf("hallucination inside the QR code kept")
	}
}

// TestScanWatermarkSparesThinFaintText: thin type (Courier) on a blurred
// 300 DPI scan has no dark core and reads as faint gray next to a crisp bold
// line; the stripper lifted whole letters of it ("budget" read "bu::et").
// The image is a crop of such a scan of generated filler text.
func TestScanWatermarkSparesThinFaintText(t *testing.T) {
	f, err := os.Open("testdata/scan/blurred_thin_type.png")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	src, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewNRGBA(src.Bounds())
	draw.Draw(img, img.Bounds(), src, src.Bounds().Min, draw.Src)
	if out, changed := stripWatermarksForOCR(img, [3]uint8{255, 255, 255}); changed {
		lifted := 0
		for i := 0; i < len(img.Pix); i += 4 {
			if img.Pix[i] != out.Pix[i] {
				lifted++
			}
		}
		t.Fatalf("blurred thin type treated as a watermark: %d pixels lifted", lifted)
	}
}

// TestToUnicodeArabicPresentationForms: shaped Arabic is drawn with
// presentation-form glyphs, and their ToUnicode named the forms
// (U+FE8D...), so the converted text could not be searched or copied.
// They now read as the letters they shape; a lam-alef ligature reads as
// its letters in visual order, as the run it sits in.
func TestToUnicodeArabicPresentationForms(t *testing.T) {
	cmap := string(buildToUnicode(map[uint16]rune{3: 0xFE8D, 4: 0xFEDF, 5: 0xFEFB, 6: 'A'}, []uint16{3, 4, 5, 6}))
	for _, want := range []string{"<0003> <0627>", "<0004> <0644>", "<0005> <06270644>", "<0006> <0041>"} {
		if !strings.Contains(cmap, want) {
			t.Errorf("ToUnicode lacks %q:\n%s", want, cmap)
		}
	}
}

// TestScanConformanceWithoutText: a scan with no text (blank, or a photo)
// left the document untagged, and PDF/UA-1, PDF/UA-2 and PDF/A-2a output
// always failed its own verification ("/MarkInfo must declare /Marked
// true", "a PDF/A-2A document must be tagged").
func TestScanConformanceWithoutText(t *testing.T) {
	d := New()
	ref, err := d.AddImage(makePaperCanvas(300, 380, [3]uint8{250, 250, 250}))
	if err != nil {
		t.Fatal(err)
	}
	d.AddPageSize(PageSize{W: 216, H: 274}).DrawImage(ref, 0, 0, 216, 274)
	src := docBytes(t, d)
	for _, mode := range []ConvertMode{ConvertEditable, ConvertSearchable} {
		for name, set := range map[string]func(*ScanConvertOptions){
			"PDF/UA-1": func(o *ScanConvertOptions) { o.PDFUA = true },
			"PDF/UA-2": func(o *ScanConvertOptions) { o.PDFUA2 = true },
			"PDF/A-2a": func(o *ScanConvertOptions) { o.PDFA = PDFA2a },
		} {
			o := ScanConvertOptions{OCR: &stubOCR{}, Mode: mode, Workers: 1}
			set(&o)
			if _, _, err := ConvertScannedBytes(src, o); err != nil {
				t.Errorf("mode %d, %s: %v", mode, name, err)
			}
		}
	}
}

// TestPageResourcesWrittenOnce: every page listed every image of the
// document in its own resource dictionary, so a scan of n pages wrote n²
// XObject entries; at 3000 pages the output was 33 MB of 1-pixel pages and
// could not be read back. The dictionary is now one object all pages share.
func TestPageResourcesWrittenOnce(t *testing.T) {
	d := New()
	const n = 300
	for i := 0; i < n; i++ {
		ref, err := d.AddImage(makePaperCanvas(2, 2, [3]uint8{uint8(i), 0, 0}))
		if err != nil {
			t.Fatal(err)
		}
		d.AddPageSize(PageSize{W: 72, H: 72}).DrawImage(ref, 0, 0, 72, 72)
	}
	out := docBytes(t, d) // uncompressed, so repetition is not hidden
	if len(out) > n*1500 {
		t.Errorf("%d pages wrote %d bytes: resources are not shared", n, len(out))
	}
	r, err := NewReader(out)
	if err != nil {
		t.Fatal(err)
	}
	if r.NumPages() != n {
		t.Fatalf("%d pages read back, want %d", r.NumPages(), n)
	}
	for _, pg := range []int{0, n / 2, n - 1} {
		imgs, err := r.PageImages(pg)
		if err != nil || len(imgs) != 1 {
			t.Errorf("page %d: %d images, err %v", pg, len(imgs), err)
		}
	}
}

type panickingOCR struct{}

func (panickingOCR) Recognize(image.Image) ([]OCRWord, error) { panic("engine bug") }

// TestScanEnginePanicReturnedAsError: a panic in the OCR engine ran in a
// converter goroutine the caller could not recover, and ended the process.
func TestScanEnginePanicReturnedAsError(t *testing.T) {
	d := New()
	ref, err := d.AddImage(makePaperCanvas(200, 260, [3]uint8{255, 255, 255}))
	if err != nil {
		t.Fatal(err)
	}
	d.AddPageSize(PageSize{W: 144, H: 187}).DrawImage(ref, 0, 0, 144, 187)
	_, _, err = ConvertScannedBytes(docBytes(t, d), ScanConvertOptions{OCR: panickingOCR{}, Workers: 2})
	if err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("err = %v, want the engine's panic as an error", err)
	}
}

// TestScanOptionsNaNMeanUnset: NaN slipped past every bound in
// normalized() ("page 1 has no area").
func TestScanOptionsNaNMeanUnset(t *testing.T) {
	nan := math.NaN()
	o := ScanConvertOptions{DPI: nan, MinConfidence: nan, ReviewConfidence: nan, BackdropDPI: math.Inf(1)}.normalized()
	if o.DPI != 300 || o.MinConfidence != 0.25 || o.ReviewConfidence != 0.65 || o.BackdropDPI != 0 {
		t.Fatalf("normalized NaN options: %+v", o)
	}
}

type configuredOCR struct{ lang string }

func (configuredOCR) Recognize(image.Image) ([]OCRWord, error) { return nil, nil }
func (e configuredOCR) OCRConfigFingerprint() string           { return "lang=" + e.lang }

// TestScanCheckpointFingerprintCoversEngineConfig: a resumed conversion
// compared only the engine's Go type, and kept pages read in another
// language.
func TestScanCheckpointFingerprintCoversEngineConfig(t *testing.T) {
	r, err := NewReader(docBytes(t, func() *Document { d := New(); d.AddPage(); return d }()))
	if err != nil {
		t.Fatal(err)
	}
	a := computeScanCheckpointFingerprint(r, []int{0}, ScanConvertOptions{OCR: configuredOCR{"eng"}})
	b := computeScanCheckpointFingerprint(r, []int{0}, ScanConvertOptions{OCR: configuredOCR{"deu"}})
	if a == b {
		t.Fatal("engines configured differently share a checkpoint fingerprint")
	}
}

func TestDetectTextLanguage(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"Der Vorstand hat die Bilanz geprüft und sie ist nicht zu beanstanden, die Zahlen sind auf dem Stand des Jahres und werden mit dem Bericht vorgelegt.", "de"},
		{"Le conseil a approuvé les comptes et la direction est chargée de la mise en œuvre des mesures pour les clients dans le cadre du plan qui sont prévues.", "fr"},
		{"The board has approved the accounts and the management is responsible for the measures that are planned for this year, which will be reported.", "en"},
		{"El consejo aprobó las cuentas y la dirección es responsable de las medidas para los clientes, como se indica en el plan del año y con sus objetivos.", "es"},
		{"Совет директоров утвердил годовой отчёт компании.", "ru"},
		{"在过去的一年里，公司的销售额大幅增长。", "zh"},
		{"取締役会は、来年度の事業計画を承認しました。", "ja"},
		{"تمت الموافقة على التقرير السنوي للشركة", "ar"},
		{"Invoice 2041 Qty 3", ""}, // too little to tell
	} {
		if got := detectTextLanguage(tc.text); got != tc.want {
			t.Errorf("detectTextLanguage(%.30q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

// TestScanAutoLanguageSetsCatalogLang: with Language "auto" the catalog
// /Lang was always "en", whatever the document was written in.
func TestScanAutoLanguageSetsCatalogLang(t *testing.T) {
	var words []OCRLayoutWord
	x, y := 60, 80
	for i, w := range strings.Fields("Der Vorstand hat die Bilanz geprüft und sie ist nicht zu beanstanden die Zahlen sind auf dem Stand und werden mit dem Bericht vorgelegt") {
		ww := 14 * len([]rune(w))
		if x+ww > 840 {
			x, y = 60, y+40
		}
		words = append(words, OCRLayoutWord{OCRWord: OCRWord{Text: w, X: x, Y: y, W: ww, H: 24, Confidence: 0.96}, Block: 1, Paragraph: 1, Line: 1 + (y-80)/40, WordNum: i + 1})
		x += ww + 12
	}
	img := makeCleanWordCanvas(900, 1200, words)
	pdfBytes := wrapImagesInPDF(t, []*image.NRGBA{img}, A4)
	for _, tc := range []struct{ lang, want string }{{"auto", "de"}, {"", "de"}, {"fr", "fr"}} {
		out, rep, err := ConvertScannedBytesContext(context.Background(), pdfBytes, ScanConvertOptions{
			OCR: &e2eStaticOCR{refW: 900, refH: 1200, words: words}, Language: tc.lang,
			NoAutoRotate: true, NoDeskew: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		r, err := NewReader(out)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if s, ok := r.resolve(r.Catalog()["Lang"]).(String); ok {
			got = decodeTextString(s)
		}
		if rep.Language != tc.want || got != tc.want {
			t.Errorf("Language %q: report %q, catalog /Lang %q, want %q", tc.lang, rep.Language, got, tc.want)
		}
	}
}
