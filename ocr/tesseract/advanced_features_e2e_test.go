package tesseract_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SalvioniDigitalSolutions/gopdf"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/tesseract"
)

// TestAdvancedFeaturesRealTesseractE2E exercises the newly integrated advanced
// converter capabilities end-to-end with real local Tesseract, pdftoppm,
// pdftotext, and qpdf --check:
//  1. Auto-language script detection (AutoLanguage: true) on Cyrillic + Latin.
//  2. Sideways 90° vertical margin label OCR, inpainting & rotated PDF text.
//  3. Auto-clickable URL & email link annotations.
//  4. Nested Tagged PDF (/Table -> /TR -> /TH|/TD, /L -> /LI) + Auto-Bookmarks.
//  5. True Hybrid Vector Preservation (digital Bates + link + vector rule stay live).
//  6. Multi-page running header/footer /Artifact tagging + cross-page Markdown/CSV.
func TestAdvancedFeaturesRealTesseractE2E(t *testing.T) {
	env := setupCorpusEnv(t)

	// 1. Auto-language detection on Cyrillic (if local 'rus' traineddata is installed) + Latin.
	t.Run("AutoLanguageCyrillicAndLatin", func(t *testing.T) {
		autoEng, err := tesseract.New(tesseract.Options{
			Languages:         []string{"auto"},
			AutoLanguage:      true,
			DetectOrientation: true,
			DPI:               180,
		})
		if err != nil {
			t.Fatalf("tesseract.New(auto): %v", err)
		}
		installed, err := autoEng.InstalledLanguages()
		if err != nil {
			t.Fatalf("InstalledLanguages: %v", err)
		}
		hasRus := false
		for _, l := range installed {
			if l == "rus" {
				hasRus = true
				break
			}
		}

		// Always verify auto-language on Latin scan.
		latinOrig := gopdf.New()
		lp := latinOrig.AddPageSize(gopdf.A4)
		lp.SetFont(gopdf.HelveticaBold, 18)
		lp.Text(56, 72, "AUTOMATIC LANGUAGE DETECTION")
		lp.SetFont(gopdf.Helvetica, 13)
		lp.Text(56, 118, "Local Tesseract OSD inspects writing script before full recognition.")
		lp.Text(56, 146, "Zero external services are called during language auto selection.")
		latinScan := wrapScanImage(t, env.rasterizePDF(t, mustSaveDocBytes(t, latinOrig), 180), gopdf.A4)

		latinOut, latinRep, err := gopdf.ConvertScannedBytes(latinScan, gopdf.ScanConvertOptions{
			OCR:     autoEng,
			DPI:     180,
			Workers: 1,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(auto Latin): %v", err)
		}
		vr := env.verifyOutput(t, latinOut, latinRep, 0)
		assertContainsAll(t, "AutoLang Latin", vr.pageTexts[0], []string{"AUTOMATIC LANGUAGE", "Local Tesseract"})
		t.Logf("AutoLanguage Latin: DetectedScript=%q words=%d", latinRep.Pages[0].DetectedScript, latinRep.TotalWords)

		// Also verify Cyrillic auto-routing if a local Cyrillic TTF and 'rus' model exist!
		if hasRus {
			cyrFont := findLocalFontForRune(t, 'Д')
			if cyrFont != nil {
				cyrOrig := gopdf.New()
				cp := cyrOrig.AddPageSize(gopdf.A4)
				cp.SetFont(cyrFont, 18)
				cp.Text(56, 80, "ДОКУМЕНТ АВТОМАТИЧЕСКОГО РАСПОЗНАВАНИЯ")
				cp.SetFont(cyrFont, 14)
				cp.Text(56, 130, "Локальная система определяет кириллицу без указания языка.")
				cp.Text(56, 162, "Все страницы обрабатываются полностью на компьютере пользователя.")
				cp.Text(56, 194, "Проверка точности текста завершена успешно и без ошибок.")
				cyrScan := wrapScanImage(t, env.rasterizePDF(t, mustSaveDocBytes(t, cyrOrig), 180), gopdf.A4)

				cyrOut, cyrRep, err := gopdf.ConvertScannedBytes(cyrScan, gopdf.ScanConvertOptions{
					OCR:     autoEng,
					DPI:     180,
					Workers: 1,
				})
				if err != nil {
					t.Fatalf("ConvertScannedBytes(auto Cyrillic): %v", err)
				}
				cvr := env.verifyOutput(t, cyrOut, cyrRep, 0)
				t.Logf("AutoLanguage Cyrillic: DetectedScript=%q text=%q", cyrRep.Pages[0].DetectedScript, cvr.pageTexts[0])
				if !strings.Contains(cvr.pageTexts[0], "ДОКУМЕНТ") && !strings.Contains(cvr.pageTexts[0], "система") {
					t.Errorf("auto-language Cyrillic output missing Cyrillic text: %q", cvr.pageTexts[0])
				}
			}
		}
	})

	// 2. Sideways 90° left-margin label + Auto-Links + Nested Table/List + Auto-Bookmarks + Hybrid Vectors!
	t.Run("SidewaysMarginLinksNestedTagsBookmarksAndHybrid", func(t *testing.T) {
		orig := gopdf.New()
		p := orig.AddPageSize(gopdf.A4)
		// Body H1 + H2 + clickable URL/email + bulleted list + 3-col table.
		p.SetFont(gopdf.HelveticaBold, 20)
		p.Text(90, 74, "UNIVERSAL CONVERTER REPORT")
		p.SetFont(gopdf.HelveticaBold, 15)
		p.Text(90, 114, "Links and Structured Data")
		p.SetFont(gopdf.Helvetica, 12)
		p.Text(90, 148, "Docs at https://gopdf.dev/docs or contact team@gopdf.dev today.")
		p.Text(90, 182, "- Nested Tagged PDF tables and lists")
		p.Text(90, 204, "- Clickable URI links and auto bookmarks")

		cols := []float64{90, 250, 400}
		p.SetFont(gopdf.HelveticaBold, 11.5)
		for i, h := range []string{"Feature", "Status", "Score"} {
			p.Text(cols[i], 254, h)
		}
		p.SetFont(gopdf.Helvetica, 11.5)
		for rIdx, row := range [][3]string{
			{"Streaming", "Active", "100"},
			{"HybridVec", "Active", "100"},
			{"AutoLinks", "Active", "100"},
		} {
			y := 282.0 + float64(rIdx)*26.0
			for cIdx, cell := range row {
				p.Text(cols[cIdx], y, cell)
			}
		}

		// Draw sideways 90° CCW vertical margin label along left margin using rotated graphics state.
		p.Push()
		p.RotateAt(90, 34, 560)
		p.SetFont(gopdf.HelveticaBold, 13)
		p.SetFillColor(gopdf.RGB(30, 30, 30))
		p.Text(34, 560, "FORM REV 2026 DO NOT DETACH")
		p.Pop()

		scanImg := env.rasterizePDF(t, mustSaveDocBytes(t, orig), 180)

		// Wrap scan inside a HYBRID PDF with born-digital Bates header + green vector bar + clickable URI link!
		hybDoc := gopdf.New()
		hp := hybDoc.AddPageSize(gopdf.A4)
		im, err := hybDoc.AddImage(scanImg)
		if err != nil {
			t.Fatal(err)
		}
		hp.DrawImage(im, 0, 0, hp.Width(), hp.Height())
		hp.SetStrokeColor(gopdf.RGB(0, 140, 60))
		hp.SetLineWidth(1.5)
		hp.Line(90, 42, 540, 42)
		hp.SetFont(gopdf.HelveticaBold, 10.5)
		hp.SetFillColor(gopdf.RGB(180, 20, 20))
		hp.Text(90, 32, "BATES-HYBRID-2026-8842 ORIGINAL VECTOR STAMP")
		hp.LinkURL(90, 22, 260, 14, "https://archive.gopdf.dev/bates/8842")

		outBytes, rep, err := gopdf.ConvertScannedBytes(mustSaveDocBytes(t, hybDoc), gopdf.ScanConvertOptions{
			OCR:              env.eng,
			DPI:              180,
			Workers:          1,
			GenerateOutlines: true,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes: %v", err)
		}
		vr := env.verifyOutput(t, outBytes, rep, 0)

		if !rep.Pages[0].HybridPreserved {
			t.Errorf("expected HybridPreserved == true, got false: %+v", rep.Pages[0])
		}
		// The email link can only be found if tesseract read the address;
		// whether it does depends on the runner's tesseract build and the
		// rasteriser's Helvetica substitute, so that part is required only
		// when the address is in the recognised text. The URL is always
		// required.
		emailRead := strings.Contains(vr.pageTexts[0], "team@gopdf.dev")
		wantLinks := 1
		if emailRead {
			wantLinks = 2
		} else {
			t.Logf("tesseract did not read the email address; page text:\n%s", vr.pageTexts[0])
		}
		if rep.TotalLinks < wantLinks {
			t.Errorf("expected >= %d auto-detected links, got %d", wantLinks, rep.TotalLinks)
		}
		if rep.TotalVerticalMargins < 1 {
			t.Errorf("expected >= 1 detected sideways vertical margin label, got %d", rep.TotalVerticalMargins)
		}

		// Verify extracted text contains body, preserved Bates (exactly once!), AND sideways margin label!
		assertContainsAll(t, "PageText", vr.pageTexts[0], []string{
			"BATES-HYBRID-2026-8842",
			"UNIVERSAL CONVERTER REPORT",
			"gopdf.dev/docs",
			"FORM REV 2026",
		})
		if cnt := strings.Count(vr.pageTexts[0], "BATES-HYBRID-2026-8842"); cnt != 1 {
			t.Errorf("digital Bates stamp duplicated: count=%d", cnt)
		}

		// Verify BOTH preserved original Bates link AND newly auto-detected URL/email links exist!
		annots, err := vr.reader.Annotations(0)
		if err != nil {
			t.Fatal(err)
		}
		urls := make(map[string]bool)
		for _, a := range annots {
			if a.URL != "" {
				urls[a.URL] = true
			}
		}
		for _, want := range []string{
			"https://archive.gopdf.dev/bates/8842",
			"https://gopdf.dev/docs",
			"mailto:team@gopdf.dev",
		} {
			if want == "mailto:team@gopdf.dev" && !emailRead {
				continue
			}
			if !urls[want] {
				t.Errorf("missing expected clickable link %q; found=%v", want, urls)
			}
		}

		// Verify auto-generated /Outlines exist!
		if cat := vr.reader.Catalog(); cat == nil || cat["Outlines"] == nil {
			t.Errorf("expected /Outlines in catalog from GenerateOutlines")
		}

		// Verify Markdown & CSV export directly from report!
		md := rep.Markdown()
		if !strings.Contains(md, "| Streaming |") || !strings.Contains(md, "UNIVERSAL CONVERTER REPORT") {
			t.Errorf("Markdown export missing expected table/heading:\n%s", md)
		}
		csvDir := filepath.Join(t.TempDir(), "csv")
		paths, err := rep.WriteCSVTables(csvDir)
		if err != nil || len(paths) < 1 {
			t.Errorf("WriteCSVTables failed: paths=%v err=%v", paths, err)
		}
	})

	// 3. Multi-page running header/footer /Artifact + sliding batch + cross-page continuity + qpdf check.
	t.Run("MultiPageRunningHFAndSlidingBatch", func(t *testing.T) {
		orig := gopdf.New()
		for i := 1; i <= 4; i++ {
			p := orig.AddPageSize(gopdf.A4)
			// Repeating header & footer
			p.SetFont(gopdf.Helvetica, 10)
			p.Text(56, 38, "CONFIDENTIAL TECHNICAL SPECIFICATION 2026")
			p.Text(250, 804, fmt.Sprintf("Page %d of 4", i))

			// Unique body content
			p.SetFont(gopdf.HelveticaBold, 16)
			p.Text(56, 120, fmt.Sprintf("SECTION %d OVERVIEW", i))
			p.SetFont(gopdf.Helvetica, 12)
			p.Text(56, 160, fmt.Sprintf("Unique technical body paragraph for chapter %d verified cleanly.", i))
		}

		// Rasterize all 4 pages with pdftoppm
		dir := t.TempDir()
		origPath := filepath.Join(dir, "orig4.pdf")
		if err := os.WriteFile(origPath, mustSaveDocBytes(t, orig), 0o644); err != nil {
			t.Fatal(err)
		}
		prefix := filepath.Join(dir, "p")
		if out, err := exec.Command(env.pdftoppm, "-png", "-r", "150", origPath, prefix).CombinedOutput(); err != nil {
			t.Fatalf("pdftoppm: %v (%s)", err, out)
		}
		scanDoc := gopdf.New()
		for i := 1; i <= 4; i++ {
			rawPNG, err := os.ReadFile(fmt.Sprintf("%s-%d.png", prefix, i))
			if err != nil {
				t.Fatal(err)
			}
			im, err := scanDoc.AddImageReader(bytes.NewReader(rawPNG))
			if err != nil {
				t.Fatal(err)
			}
			sp := scanDoc.AddPageSize(gopdf.A4)
			sp.DrawImage(im, 0, 0, sp.Width(), sp.Height())
		}

		outBytes, rep, err := gopdf.ConvertScannedBytes(mustSaveDocBytes(t, scanDoc), gopdf.ScanConvertOptions{
			OCR:              env.eng,
			DPI:              150,
			Workers:          2,
			BatchSize:        2,
			GenerateOutlines: true,
		})
		if err != nil {
			t.Fatalf("ConvertScannedBytes(4-page batch): %v", err)
		}
		env.verifyOutput(t, outBytes, rep, 0, 1, 2, 3)

		totalHF := 0
		for _, pg := range rep.Pages {
			totalHF += pg.RunningHeadersFooters
		}
		if totalHF < 4 {
			t.Errorf("expected running headers/footers detected across 4 pages, got totalHF=%d", totalHF)
		}
		md := rep.Markdown()
		if strings.Contains(md, "CONFIDENTIAL TECHNICAL SPECIFICATION") {
			t.Errorf("Markdown should omit repeating running header:\n%s", md)
		}
		if !strings.Contains(md, "SECTION 1 OVERVIEW") || !strings.Contains(md, "SECTION 4 OVERVIEW") {
			t.Errorf("Markdown missing section headings:\n%s", md)
		}
	})
}

func findLocalFontForRune(t *testing.T, r rune) *gopdf.Font {
	t.Helper()
	resolver := gopdf.SystemFonts()
	for _, name := range []string{"Arial", "Helvetica", "DejaVuSans", "LiberationSans", "TimesNewRoman"} {
		if data := resolver(gopdf.FontRequest{BaseFont: name}); len(data) > 0 {
			if f, err := gopdf.ParseFont(data); err == nil && f.TextWidth(string(r), 12) > 0 {
				return f
			}
		}
	}
	return nil
}
