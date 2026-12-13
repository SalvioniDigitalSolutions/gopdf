package tesseract

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

func TestParseTSV(t *testing.T) {
	const tsv = "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n" +
		"5\t1\t1\t1\t1\t1\t100\t200\t60\t18\t96.5\tAda\n" +
		"5\t1\t1\t1\t1\t2\t170\t200\t95\t18\t93.25\tLovelace\n" +
		"4\t1\t1\t1\t1\t0\t0\t0\t0\t0\t-1\t\n" +
		"5\t1\t1\t1\t2\t1\t100\t240\t80\t18\tnotanumber\tAccount\n"
	got, err := parseTSV(strings.NewReader(tsv))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d words, want 3: %+v", len(got), got)
	}
	if got[0].Text != "Ada" || got[0].X != 100 || got[0].Y != 200 ||
		got[0].W != 60 || got[0].H != 18 {
		t.Errorf("first word = %+v", got[0])
	}
	if d := got[0].Confidence - 0.965; d < -1e-9 || d > 1e-9 {
		t.Errorf("confidence = %v, want 0.965", got[0].Confidence)
	}
	if got[1].Text != "Lovelace" {
		t.Errorf("second word = %+v", got[1])
	}
	// An unparseable confidence should not lose the word.
	if got[2].Text != "Account" || got[2].Confidence != 0 {
		t.Errorf("third word = %+v", got[2])
	}
}

func TestParseTSVEmpty(t *testing.T) {
	got, err := parseTSV(strings.NewReader(""))
	if err != nil || len(got) != 0 {
		t.Errorf("empty input gave %v, %v", got, err)
	}
	// A truncated row is skipped rather than failing the lot.
	got, err = parseTSV(bytes.NewReader([]byte("5\t1\t1\n")))
	if err != nil || len(got) != 0 {
		t.Errorf("short row gave %v, %v", got, err)
	}
}

func TestNewReportsMissingBinary(t *testing.T) {
	_, err := New(Options{Binary: "definitely-not-a-real-ocr-binary"})
	if err == nil {
		t.Fatal("a missing binary should be reported")
	}
	if !strings.Contains(err.Error(), "not on PATH") {
		t.Errorf("the error should say what is wrong: %v", err)
	}
}

func TestNewDefaults(t *testing.T) {
	if !Available() {
		t.Skip("tesseract is not installed")
	}
	e, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(e.opts.Languages) == 0 || e.opts.PageSegMode == 0 || e.opts.Timeout == 0 {
		t.Errorf("defaults were not filled in: %+v", e.opts)
	}
}

// TestRecognizeBlankImage checks the engine runs and returns nothing
// rather than failing on an image with no text.
func TestRecognizeBlankImage(t *testing.T) {
	if !Available() {
		t.Skip("tesseract is not installed")
	}
	e, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	m := image.NewRGBA(image.Rect(0, 0, 120, 60))
	for i := range m.Pix {
		m.Pix[i] = 0xFF
	}
	words, err := e.Recognize(m)
	if err != nil {
		t.Fatalf("a blank image should not fail: %v", err)
	}
	for _, w := range words {
		if strings.TrimSpace(w.Text) != "" {
			t.Errorf("read %q from a blank image", w.Text)
		}
	}
	// A nil or empty image is handled without running anything.
	if got, err := e.Recognize(nil); err != nil || got != nil {
		t.Errorf("nil image gave %v, %v", got, err)
	}
	empty := image.NewRGBA(image.Rect(0, 0, 0, 0))
	if got, err := e.Recognize(empty); err != nil || got != nil {
		t.Errorf("empty image gave %v, %v", got, err)
	}
	// Non-zero exit from tesseract (invalid language) reports an error.
	badLang, err := New(Options{Languages: []string{"nonexistent_lang_xyz_999"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badLang.Recognize(m); err == nil {
		t.Error("expected error for nonexistent tesseract language")
	}
	// Immediate timeout reports timeout error.
	fastTO, err := New(Options{Timeout: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fastTO.Recognize(m); err == nil {
		t.Error("expected timeout error for 1ns timeout")
	}
	_ = color.Black
}

func TestParseTSVLayoutAndOSD(t *testing.T) {
	const tsv = "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n" +
		"5\t1\t2\t3\t4\t1\t10\t20\t50\t16\t95.0\tInvoice\n" +
		"5\t1\t2\t3\t4\t2\t70\t20\t40\t16\t92.0\t#42\n"
	got, err := parseTSVLayout(strings.NewReader(tsv))
	if err != nil || len(got) != 2 {
		t.Fatalf("parseTSVLayout: len=%d err=%v", len(got), err)
	}
	if got[0].Block != 2 || got[0].Paragraph != 3 || got[0].Line != 4 || got[0].WordNum != 1 {
		t.Errorf("hierarchy = %+v", got[0])
	}
	if got[1].WordNum != 2 || got[1].Text != "#42" {
		t.Errorf("second word = %+v", got[1])
	}

	const osd90 = "Page number: 0\nOrientation in degrees: 270\nRotate: 90\nOrientation confidence: 8.42\nScript: Latin\n"
	if deg := parseOSD(osd90); deg != 90 {
		t.Errorf("parseOSD(90) = %d, want 90", deg)
	}
	const osdLow = "Rotate: 180\nOrientation confidence: 0.50\n"
	if deg := parseOSD(osdLow); deg != 0 {
		t.Errorf("parseOSD(low conf) = %d, want 0", deg)
	}
}

func TestParseOSDInfo(t *testing.T) {
	const osdCyrillic = "Page number: 0\n" +
		"Orientation in degrees: 270\n" +
		"Rotate: 90\n" +
		"Orientation confidence: 9.15\n" +
		"Script: Cyrillic\n" +
		"Script confidence: 14.75\n"

	info := parseOSDInfo(osdCyrillic)
	if info.RotationDeg != 90 {
		t.Errorf("RotationDeg = %d, want 90", info.RotationDeg)
	}
	if info.Script != "Cyrillic" {
		t.Errorf("Script = %q, want %q", info.Script, "Cyrillic")
	}
	if d := info.ScriptConfidence - 14.75; d < -1e-9 || d > 1e-9 {
		t.Errorf("ScriptConfidence = %v, want 14.75", info.ScriptConfidence)
	}
	if deg := parseOSD(osdCyrillic); deg != 90 {
		t.Errorf("parseOSD = %d, want 90", deg)
	}

	// Low orientation confidence suppresses rotation while preserving script info.
	const osdLowRot = "Rotate: 270\nOrientation confidence: 1.10\nScript: Greek\nScript confidence: 6.25\n"
	infoLow := parseOSDInfo(osdLowRot)
	if infoLow.RotationDeg != 0 {
		t.Errorf("low-conf RotationDeg = %d, want 0", infoLow.RotationDeg)
	}
	if infoLow.Script != "Greek" || infoLow.ScriptConfidence < 6.2 {
		t.Errorf("low-conf script = %+v, want Greek >= 6.25", infoLow)
	}

	// Empty output yields zero struct cleanly.
	if empty := parseOSDInfo(""); empty != (gopdf.OCRScriptInfo{}) {
		t.Errorf("empty parseOSDInfo = %+v, want zero", empty)
	}
}

func TestParseListLangs(t *testing.T) {
	const raw = "List of available languages in \"/opt/homebrew/share/tessdata/\" (6):\r\n" +
		"eng\r\n" +
		"rus\n" +
		"Warning: stray message\n" +
		"ell\n" +
		"osd\n" +
		"eng\n" +
		"\n" +
		"script/Cyrillic\n"

	got := parseListLangs(raw)
	want := []string{"eng", "rus", "ell", "osd", "script/Cyrillic"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseListLangs = %v, want %v", got, want)
	}
}

func TestSelectAutoLanguages(t *testing.T) {
	tests := []struct {
		name      string
		info      gopdf.OCRScriptInfo
		installed []string
		fallback  []string
		want      []string
	}{
		{
			name:      "cyrillic prefers rus+eng",
			info:      gopdf.OCRScriptInfo{Script: "Cyrillic", ScriptConfidence: 8.5},
			installed: []string{"eng", "ukr", "rus", "bul"},
			fallback:  []string{"auto"},
			want:      []string{"rus", "eng"},
		},
		{
			name:      "cyrillic falls back to ukr+eng when rus missing",
			info:      gopdf.OCRScriptInfo{Script: "Cyrillic", ScriptConfidence: 4.0},
			installed: []string{"eng", "ukr", "bul"},
			fallback:  []string{"auto"},
			want:      []string{"ukr", "eng"},
		},
		{
			name:      "cyrillic falls back to eng when no cyrillic model installed",
			info:      gopdf.OCRScriptInfo{Script: "Cyrillic", ScriptConfidence: 9.0},
			installed: []string{"eng", "deu", "osd"},
			fallback:  []string{"auto"},
			want:      []string{"eng"},
		},
		{
			name:      "cyrillic honors user fallback ukr when both rus and ukr installed",
			info:      gopdf.OCRScriptInfo{Script: "Cyrillic", ScriptConfidence: 5.0},
			installed: []string{"eng", "rus", "ukr"},
			fallback:  []string{"auto", "ukr"},
			want:      []string{"ukr", "eng"},
		},
		{
			name:      "arabic picks ara+eng",
			info:      gopdf.OCRScriptInfo{Script: "Arabic", ScriptConfidence: 3.2},
			installed: []string{"ara", "fas", "eng"},
			want:      []string{"ara", "eng"},
		},
		{
			name:      "arabic picks fas+eng when ara missing",
			info:      gopdf.OCRScriptInfo{Script: "Arabic", ScriptConfidence: 3.2},
			installed: []string{"fas", "eng"},
			want:      []string{"fas", "eng"},
		},
		{
			name:      "hebrew picks heb+eng",
			info:      gopdf.OCRScriptInfo{Script: "Hebrew", ScriptConfidence: 2.5},
			installed: []string{"heb", "eng"},
			want:      []string{"heb", "eng"},
		},
		{
			name:      "greek picks ell+eng",
			info:      gopdf.OCRScriptInfo{Script: "Greek", ScriptConfidence: 6.0},
			installed: []string{"ell", "eng"},
			want:      []string{"ell", "eng"},
		},
		{
			name:      "devanagari picks hin+eng",
			info:      gopdf.OCRScriptInfo{Script: "Devanagari", ScriptConfidence: 4.1},
			installed: []string{"hin", "mar", "san", "eng"},
			want:      []string{"hin", "eng"},
		},
		{
			name:      "japanese picks jpn+eng",
			info:      gopdf.OCRScriptInfo{Script: "Japanese", ScriptConfidence: 7.0},
			installed: []string{"jpn", "eng"},
			want:      []string{"jpn", "eng"},
		},
		{
			name:      "hangul picks kor+eng",
			info:      gopdf.OCRScriptInfo{Script: "Hangul", ScriptConfidence: 5.5},
			installed: []string{"kor", "eng"},
			want:      []string{"kor", "eng"},
		},
		{
			name:      "korean alias picks kor+eng",
			info:      gopdf.OCRScriptInfo{Script: "Korean", ScriptConfidence: 5.5},
			installed: []string{"kor", "eng"},
			want:      []string{"kor", "eng"},
		},
		{
			name:      "han picks chi_sim+eng",
			info:      gopdf.OCRScriptInfo{Script: "Han", ScriptConfidence: 5.0},
			installed: []string{"chi_sim", "chi_tra", "eng"},
			want:      []string{"chi_sim", "eng"},
		},
		{
			name:      "han falls back to chi_tra+eng",
			info:      gopdf.OCRScriptInfo{Script: "Han", ScriptConfidence: 5.0},
			installed: []string{"chi_tra", "eng"},
			want:      []string{"chi_tra", "eng"},
		},
		{
			name:      "thai picks tha+eng",
			info:      gopdf.OCRScriptInfo{Script: "Thai", ScriptConfidence: 3.0},
			installed: []string{"tha", "eng"},
			want:      []string{"tha", "eng"},
		},
		{
			name:      "latin defaults to eng when only auto passed",
			info:      gopdf.OCRScriptInfo{Script: "Latin", ScriptConfidence: 12.0},
			installed: []string{"eng", "deu", "fra"},
			fallback:  []string{"auto"},
			want:      []string{"eng"},
		},
		{
			name:      "latin preserves explicit fallback languages",
			info:      gopdf.OCRScriptInfo{Script: "Latin", ScriptConfidence: 12.0},
			installed: []string{"eng", "deu", "fra"},
			fallback:  []string{"auto", "deu", "fra"},
			want:      []string{"deu", "fra"},
		},
		{
			name:      "low confidence ignores non-latin script",
			info:      gopdf.OCRScriptInfo{Script: "Cyrillic", ScriptConfidence: 1.2},
			installed: []string{"eng", "rus"},
			fallback:  []string{"auto"},
			want:      []string{"eng"},
		},
		{
			name:      "latin without a language reads with the latin script model",
			info:      gopdf.OCRScriptInfo{Script: "Latin", ScriptConfidence: 12.0},
			installed: []string{"eng", "deu", "script/Latin"},
			fallback:  []string{"auto"},
			want:      []string{"script/Latin"},
		},
		{
			name:      "missing eng falls back to first usable text model skipping osd",
			info:      gopdf.OCRScriptInfo{Script: "", ScriptConfidence: 0},
			installed: []string{"osd", "equ", "script/Latin", "fra"},
			fallback:  []string{"auto"},
			want:      []string{"fra"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := selectAutoLanguages(tc.info, tc.installed, tc.fallback)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("selectAutoLanguages(%+v) = %v, want %v", tc.info, got, tc.want)
			}
		})
	}
}

func TestInstalledLanguagesAndConcurrency(t *testing.T) {
	if !Available() {
		t.Skip("tesseract is not installed")
	}
	e, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}

	const goroutines = 8
	var wg sync.WaitGroup
	results := make([][]string, goroutines)
	errs := make([]error, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			langs, err := e.InstalledLanguages()
			results[idx] = langs
			errs[idx] = err
			// Mutate returned slice to verify Engine's cache is isolated.
			if len(langs) > 0 {
				langs[0] = "MUTATED"
			}
		}(i)
	}
	wg.Wait()

	for i := 0; i < goroutines; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d InstalledLanguages error: %v", i, errs[i])
		}
		if len(results[i]) == 0 {
			t.Fatalf("goroutine %d got empty installed language list", i)
		}
	}

	langs, err := e.InstalledLanguages()
	if err != nil {
		t.Fatal(err)
	}
	if langs[0] == "MUTATED" {
		t.Fatal("mutating returned InstalledLanguages slice corrupted engine cache")
	}
	hasEng := false
	for _, l := range langs {
		if l == "eng" {
			hasEng = true
			break
		}
	}
	if !hasEng {
		t.Errorf("expected 'eng' in InstalledLanguages, got %v", langs)
	}
}

func TestDetectScriptAndAutoLanguageLocal(t *testing.T) {
	if !Available() {
		t.Skip("tesseract is not installed")
	}
	e, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}

	// Nil / empty image edge cases for ScriptOCREngine methods.
	if info, err := e.DetectScript(nil); err != nil || info != (gopdf.OCRScriptInfo{}) {
		t.Errorf("DetectScript(nil) = %+v, %v", info, err)
	}
	empty := image.NewRGBA(image.Rect(0, 0, 0, 0))
	if lay, err := e.RecognizeWithLanguages(empty, []string{"eng"}); err != nil || len(lay.Words) != 0 {
		t.Errorf("RecognizeWithLanguages(empty) = %+v, %v", lay, err)
	}

	langs, err := e.InstalledLanguages()
	if err != nil {
		t.Skipf("InstalledLanguages failed: %v", err)
	}
	has := func(code string) bool {
		for _, l := range langs {
			if l == code {
				return true
			}
		}
		return false
	}
	if !has("osd") {
		t.Skip("tesseract osd model is not installed")
	}

	// Pick Cyrillic ("rus") if installed, otherwise Greek ("ell").
	var (
		wantScript string
		langCode   string
		lines      []string
		wantSubstr string
	)
	switch {
	case has("rus"):
		wantScript = "Cyrillic"
		langCode = "rus"
		lines = []string{
			"ПРОТОКОЛ СОВЕЩАНИЯ КОМИССИИ ПО КАЧЕСТВУ",
			"Документ содержит официальные требования и стандарты",
			"проверки локального распознавания текста на странице.",
			"Система автоматически определяет кириллический шрифт",
			"и выбирает подходящую языковую модель без сети.",
			"Дата составления отчета: двенадцатое апреля года.",
		}
		wantSubstr = "Документ"
	case has("ell"):
		wantScript = "Greek"
		langCode = "ell"
		lines = []string{
			"ΑΝΑΦΟΡΑ ΠΟΙΟΤΗΤΑΣ ΚΑΙ ΕΛΕΓΧΟΥ ΕΓΓΡΑΦΩΝ",
			"Το παρόν έγγραφο περιέχει επίσημες προδιαγραφές",
			"για τοπική αναγνώριση κειμένου σε σαρωμένες σελίδες.",
			"Το σύστημα εντοπίζει αυτόματα το ελληνικό αλφάβητο",
			"και επιλέγει το κατάλληλο τοπικό μοντέλο γλώσσας.",
		}
		wantSubstr = "έγγραφο"
	default:
		t.Skip("neither rus nor ell traineddata is installed")
	}

	// Resolve a local system TrueType font that supports the test script.
	resolver := gopdf.SystemFonts()
	fontBytes := resolver(gopdf.FontRequest{BaseFont: "Arial"})
	if len(fontBytes) == 0 {
		fontBytes = resolver(gopdf.FontRequest{BaseFont: "DejaVuSans"})
	}
	if len(fontBytes) == 0 {
		t.Skip("no local Arial/DejaVuSans system font available for synthetic script image")
	}
	font, err := gopdf.ParseFont(fontBytes)
	if err != nil {
		t.Skipf("ParseFont failed: %v", err)
	}

	doc := gopdf.New()
	p := doc.AddPageSize(gopdf.A4)
	p.SetFillColor(gopdf.White)
	p.Rect(0, 0, gopdf.A4.W, gopdf.A4.H, gopdf.Fill)
	p.SetFillColor(gopdf.Black)
	p.SetFont(font, 16)
	for i, ln := range lines {
		p.Text(50, 90+float64(i)*34, ln)
	}
	var pdfBuf bytes.Buffer
	if _, err := doc.WriteTo(&pdfBuf); err != nil {
		t.Fatal(err)
	}
	r, err := gopdf.NewReader(pdfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	img, err := r.RenderPage(0, gopdf.RenderOpts{
		DPI:            200,
		IncludeText:    true,
		IncludeVector:  true,
		SubstituteFont: resolver,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify DetectScript identifies the non-Latin script cleanly.
	info, err := e.DetectScript(img)
	if err != nil {
		t.Fatalf("DetectScript: %v", err)
	}
	if !strings.EqualFold(info.Script, wantScript) {
		t.Fatalf("DetectScript.Script = %q (conf=%.2f), want %q", info.Script, info.ScriptConfidence, wantScript)
	}
	if info.ScriptConfidence < 1.5 {
		t.Errorf("DetectScript.ScriptConfidence = %.2f, want >= 1.5", info.ScriptConfidence)
	}

	// Verify -lang auto via Languages: []string{"auto"} recognizes native script text!
	autoEng, err := New(Options{Languages: []string{"auto"}, DPI: 200})
	if err != nil {
		t.Fatal(err)
	}
	layAuto, err := autoEng.RecognizeLayout(img)
	if err != nil {
		t.Fatalf("auto RecognizeLayout: %v", err)
	}
	var wordsAuto []string
	for _, w := range layAuto.Words {
		wordsAuto = append(wordsAuto, w.Text)
	}
	joinedAuto := strings.Join(wordsAuto, " ")
	if !strings.Contains(joinedAuto, wantSubstr) {
		t.Errorf("auto-language OCR text %q does not contain expected %q", joinedAuto, wantSubstr)
	}

	// Verify Options.AutoLanguage = true (with default Languages = {"eng"}) also
	// automatically routes to the detected script model.
	autoOptEng, err := New(Options{AutoLanguage: true, DetectOrientation: true, DPI: 200})
	if err != nil {
		t.Fatal(err)
	}
	layOpt, err := autoOptEng.RecognizeLayout(img)
	if err != nil {
		t.Fatalf("AutoLanguage=true RecognizeLayout: %v", err)
	}
	var wordsOpt []string
	for _, w := range layOpt.Words {
		wordsOpt = append(wordsOpt, w.Text)
	}
	if !strings.Contains(strings.Join(wordsOpt, " "), wantSubstr) {
		t.Errorf("AutoLanguage=true OCR text %q does not contain expected %q", strings.Join(wordsOpt, " "), wantSubstr)
	}

	// Verify explicit RecognizeWithLanguages works directly.
	layExplicit, err := e.RecognizeWithLanguages(img, []string{langCode, "eng"})
	if err != nil {
		t.Fatalf("RecognizeWithLanguages: %v", err)
	}
	var wordsExp []string
	for _, w := range layExplicit.Words {
		wordsExp = append(wordsExp, w.Text)
	}
	if !strings.Contains(strings.Join(wordsExp, " "), wantSubstr) {
		t.Errorf("RecognizeWithLanguages OCR text %q does not contain expected %q", strings.Join(wordsExp, " "), wantSubstr)
	}
}

func TestTesseractContextCancellation(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 80, 40))
	for i := range img.Pix {
		img.Pix[i] = 0xFF
	}

	// 1. Pre-canceled context must return context.Canceled immediately before
	// creating any temp PNG or spawning any binary (even with a non-existent binary).
	stub := &Engine{
		opts: Options{
			Binary:      "/nonexistent/should-never-be-invoked",
			Languages:   []string{"eng"},
			PageSegMode: 3,
			Timeout:     30 * time.Second,
		},
	}
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()

	start := time.Now()
	if _, err := stub.RecognizeLayoutContext(canceledCtx, img); !errors.Is(err, context.Canceled) {
		t.Fatalf("RecognizeLayoutContext(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := stub.RecognizeWithLanguagesContext(canceledCtx, img, []string{"eng"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("RecognizeWithLanguagesContext(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := stub.DetectScriptContext(canceledCtx, img); !errors.Is(err, context.Canceled) {
		t.Fatalf("DetectScriptContext(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := stub.DetectOrientationContext(canceledCtx, img); !errors.Is(err, context.Canceled) {
		t.Fatalf("DetectOrientationContext(canceled) err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("pre-canceled context checks took too long: %s", elapsed)
	}

	// Nil context on nil/empty image must safely fall back to context.Background().
	if lay, err := stub.RecognizeLayoutContext(nil, nil); err != nil || len(lay.Words) != 0 {
		t.Fatalf("RecognizeLayoutContext(nil, nil) = %+v, %v", lay, err)
	}

	// 2. In-flight cancellation using a deterministic slow helper script so the
	// test exercises real subprocess termination reliably on POSIX systems.
	if runtime.GOOS != "windows" {
		script := filepath.Join(t.TempDir(), "slow-tesseract.sh")
		const body = "#!/bin/sh\nexec sleep 30\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatalf("write fake binary: %v", err)
		}
		slowEng, err := New(Options{
			Binary:  script,
			Timeout: 30 * time.Second,
		})
		if err != nil {
			t.Fatalf("New(slow script): %v", err)
		}

		// Cancel explicitly from another goroutine while subprocess is running.
		t.Run("InFlightExplicitCancel", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				time.Sleep(100 * time.Millisecond)
				cancel()
			}()
			t0 := time.Now()
			_, err := slowEng.RecognizeLayoutContext(ctx, img)
			elapsed := time.Since(t0)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("in-flight RecognizeLayoutContext err = %v, want context.Canceled", err)
			}
			if elapsed > 3*time.Second {
				t.Fatalf("in-flight cancellation took too long: %s", elapsed)
			}
		})

		// Deadline expiration during DetectScriptContext and DetectOrientationContext.
		t.Run("InFlightDeadlineScriptAndOrientation", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
			defer cancel()
			t0 := time.Now()
			_, err := slowEng.DetectScriptContext(ctx, img)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("in-flight DetectScriptContext err = %v, want context.DeadlineExceeded", err)
			}
			if time.Since(t0) > 3*time.Second {
				t.Fatalf("DetectScriptContext deadline took too long: %s", time.Since(t0))
			}

			ctx2, cancel2 := context.WithTimeout(context.Background(), 120*time.Millisecond)
			defer cancel2()
			t1 := time.Now()
			_, err = slowEng.DetectOrientationContext(ctx2, img)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("in-flight DetectOrientationContext err = %v, want context.DeadlineExceeded", err)
			}
			if time.Since(t1) > 3*time.Second {
				t.Fatalf("DetectOrientationContext deadline took too long: %s", time.Since(t1))
			}
		})
	}

	// 3. When real tesseract is installed, verify normal context call succeeds
	// and pre-canceled call fails cleanly.
	if Available() {
		realEng, err := New(Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := realEng.RecognizeLayoutContext(context.Background(), img); err != nil {
			t.Fatalf("real RecognizeLayoutContext(blank): %v", err)
		}
		if _, err := realEng.RecognizeLayoutContext(canceledCtx, img); !errors.Is(err, context.Canceled) {
			t.Fatalf("real RecognizeLayoutContext(canceled) err = %v, want context.Canceled", err)
		}
	}
}

func TestOSDParsingAndDetectOrientationScript(t *testing.T) {
	// Pure-Go OSD stdout parsing tests across rotations, scripts, and edge cases.
	tests := []struct {
		name           string
		raw            string
		wantRot        int
		wantOrientConf float64
		wantScript     string
		wantScriptConf float64
		wantHasRot     bool
	}{
		{
			name: "standard_90_latin",
			raw: "Page number: 0\n" +
				"Orientation in degrees: 270\n" +
				"Rotate: 90\n" +
				"Orientation confidence: 12.34\n" +
				"Script: Latin\n" +
				"Script confidence: 4.56\n",
			wantRot:        90,
			wantOrientConf: 12.34,
			wantScript:     "Latin",
			wantScriptConf: 4.56,
			wantHasRot:     true,
		},
		{
			name: "crlf_270_japanese",
			raw: "Page number: 0\r\n" +
				"Orientation in degrees: 90\r\n" +
				"Rotate: 270\r\n" +
				"Orientation confidence: 8.75\r\n" +
				"Script: Japanese\r\n" +
				"Script confidence: 19.20\r\n",
			wantRot:        270,
			wantOrientConf: 8.75,
			wantScript:     "Japanese",
			wantScriptConf: 19.20,
			wantHasRot:     true,
		},
		{
			name:           "upright_0_han",
			raw:            "Rotate: 0\nOrientation confidence: 15.00\nScript: Han\nScript confidence: 22.10\n",
			wantRot:        0,
			wantOrientConf: 15.0,
			wantScript:     "Han",
			wantScriptConf: 22.10,
			wantHasRot:     true,
		},
		{
			name:           "invalid_non_90_angle_ignored",
			raw:            "Rotate: 45\nOrientation confidence: 5.0\nScript: Cyrillic\n",
			wantRot:        0,
			wantOrientConf: 5.0,
			wantScript:     "Cyrillic",
			wantHasRot:     false,
		},
		{
			name: "empty_output",
			raw:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rot, oConf, script, sConf, hasRot := parseOSDFull(tc.raw)
			if rot != tc.wantRot || hasRot != tc.wantHasRot {
				t.Errorf("rot=%d hasRot=%v, want %d %v", rot, hasRot, tc.wantRot, tc.wantHasRot)
			}
			if script != tc.wantScript {
				t.Errorf("script=%q, want %q", script, tc.wantScript)
			}
			if d := oConf - tc.wantOrientConf; d < -1e-9 || d > 1e-9 {
				t.Errorf("orientConf=%v, want %v", oConf, tc.wantOrientConf)
			}
			if d := sConf - tc.wantScriptConf; d < -1e-9 || d > 1e-9 {
				t.Errorf("scriptConf=%v, want %v", sConf, tc.wantScriptConf)
			}
		})
	}

	img := image.NewNRGBA(image.Rect(0, 0, 80, 40))
	for i := range img.Pix {
		img.Pix[i] = 0xFF
	}

	// Nil / empty / pre-canceled edge cases.
	stub := &Engine{opts: Options{Binary: "/nonexistent/tesseract", Languages: []string{"eng"}, Timeout: 5 * time.Second}}
	if rot, sc, conf, err := stub.DetectOrientationScript(context.Background(), nil); err != nil || rot != 0 || sc != "" || conf != 0 {
		t.Errorf("nil image gave (%d,%q,%v,%v)", rot, sc, conf, err)
	}
	if rot, sc, conf, err := stub.DetectOrientationScript(context.Background(), image.NewNRGBA(image.Rect(0, 0, 0, 0))); err != nil || rot != 0 || sc != "" || conf != 0 {
		t.Errorf("empty image gave (%d,%q,%v,%v)", rot, sc, conf, err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := stub.DetectOrientationScript(canceled, img); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled DetectOrientationScript err = %v, want context.Canceled", err)
	}

	if runtime.GOOS != "windows" {
		t.Run("MockOSDSuccess", func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "fake-osd-ok.sh")
			body := "#!/bin/sh\n" +
				"printf 'Page number: 0\\nOrientation in degrees: 90\\nRotate: 270\\nOrientation confidence: 11.42\\nScript: Latin\\nScript confidence: 7.50\\n'\n"
			if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			eng, err := New(Options{Binary: bin, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			rot, sc, conf, err := eng.DetectOrientationScript(context.Background(), img)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if rot != 270 || sc != "Latin" || conf < 11.41 || conf > 11.43 {
				t.Fatalf("got (%d, %q, %.2f), want (270, Latin, 11.42)", rot, sc, conf)
			}
		})

		t.Run("MockOSDMissingTraineddata", func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "fake-osd-missing.sh")
			body := "#!/bin/sh\n" +
				"echo 'Error opening data file /usr/share/tessdata/osd.traineddata' >&2\n" +
				"exit 1\n"
			if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			eng, err := New(Options{Binary: bin, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			_, _, _, err = eng.DetectOrientationScript(context.Background(), img)
			if err == nil {
				t.Fatal("expected graceful error when osd.traineddata is absent")
			}
			if !strings.Contains(err.Error(), "osd.traineddata") {
				t.Errorf("error should mention osd.traineddata, got: %v", err)
			}
		})

		t.Run("MockOSDTooFewCharacters", func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "fake-osd-sparse.sh")
			body := "#!/bin/sh\n" +
				"echo 'Warning: Invalid resolution 0 dpi. Using 70 instead.' >&2\n" +
				"echo 'Too few characters. Skipping this page' >&2\n" +
				"exit 1\n"
			if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			eng, err := New(Options{Binary: bin, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			rot, sc, conf, err := eng.DetectOrientationScript(context.Background(), img)
			if err != nil || rot != 0 || sc != "" || conf != 0 {
				t.Fatalf("too few chars gave (%d,%q,%v,%v), want (0,\"\",0,nil)", rot, sc, conf, err)
			}
		})
	}
}

func TestRecognizeCrop(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 120, 40))
	for i := range img.Pix {
		img.Pix[i] = 0xFF
	}

	// Nil/empty/canceled checks.
	stub := &Engine{opts: Options{Binary: "/nonexistent/tesseract", Languages: []string{"eng"}, Timeout: 5 * time.Second}}
	if words, err := stub.RecognizeCrop(context.Background(), nil, 8); err != nil || words != nil {
		t.Errorf("RecognizeCrop(nil) = %v, %v", words, err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := stub.RecognizeCropContext(canceled, img, 8); !errors.Is(err, context.Canceled) {
		t.Errorf("RecognizeCropContext(canceled) = %v, want context.Canceled", err)
	}

	if runtime.GOOS != "windows" {
		t.Run("MockVerifiesPSMAndLosslessPNG", func(t *testing.T) {
			argFile := filepath.Join(t.TempDir(), "args.txt")
			bin := filepath.Join(t.TempDir(), "fake-crop.sh")
			body := "#!/bin/sh\n" +
				"printf '%s\\n' \"$@\" > " + argFile + "\n" +
				"printf 'level\\tpage_num\\tblock_num\\tpar_num\\tline_num\\tword_num\\tleft\\ttop\\twidth\\theight\\tconf\\ttext\\n'\n" +
				"printf '5\\t1\\t1\\t1\\t1\\t1\\t12\\t8\\t64\\t20\\t94.5\\tInvoice\\n'\n"
			if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			eng, err := New(Options{Binary: bin, Languages: []string{"auto", "eng"}, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			words, err := eng.RecognizeCrop(context.Background(), img, 7)
			if err != nil {
				t.Fatalf("RecognizeCrop failed: %v", err)
			}
			if len(words) != 1 || words[0].Text != "Invoice" || words[0].Confidence < 0.94 {
				t.Fatalf("unexpected words: %+v", words)
			}
			argBytes, err := os.ReadFile(argFile)
			if err != nil {
				t.Fatal(err)
			}
			argsStr := string(argBytes)
			if !strings.Contains(argsStr, "--psm\n7\n") {
				t.Errorf("expected --psm 7 in args:\n%s", argsStr)
			}
			if !strings.Contains(argsStr, "-l\neng\n") {
				t.Errorf("expected -l eng (stripping auto) in args:\n%s", argsStr)
			}

			// Out-of-range PSM 0 should default to PSM 8.
			if _, err := eng.RecognizeCropContext(context.Background(), img, 0); err != nil {
				t.Fatalf("RecognizeCropContext(psm=0) failed: %v", err)
			}
			argBytes, _ = os.ReadFile(argFile)
			if !strings.Contains(string(argBytes), "--psm\n8\n") {
				t.Errorf("expected default --psm 8 in args:\n%s", string(argBytes))
			}
		})
	}

	// Live Tesseract integration test for both DetectOrientationScript and RecognizeCrop.
	t.Run("LiveTesseractOSDAndCrop", func(t *testing.T) {
		if !Available() {
			t.Skip("tesseract is not installed")
		}
		eng, err := New(Options{Languages: []string{"eng"}, DPI: 200})
		if err != nil {
			t.Fatal(err)
		}
		resolver := gopdf.SystemFonts()
		fontBytes := resolver(gopdf.FontRequest{BaseFont: "Helvetica"})
		if len(fontBytes) == 0 {
			fontBytes = resolver(gopdf.FontRequest{BaseFont: "Arial"})
		}
		if len(fontBytes) == 0 {
			t.Skip("no local Helvetica/Arial system font available")
		}
		font, err := gopdf.ParseFont(fontBytes)
		if err != nil {
			t.Skipf("ParseFont: %v", err)
		}

		// Render a single clean word crop and test RecognizeCrop(PSM 8).
		doc := gopdf.New()
		p := doc.AddPageSize(gopdf.PageSize{W: 160, H: 54})
		p.SetFillColor(gopdf.White)
		p.Rect(0, 0, 160, 54, gopdf.Fill)
		p.SetFillColor(gopdf.Black)
		p.SetFont(font, 22)
		p.Text(24, 34, "Invoice")
		var pdfBuf bytes.Buffer
		if _, err := doc.WriteTo(&pdfBuf); err != nil {
			t.Fatal(err)
		}
		r, err := gopdf.NewReader(pdfBuf.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		cropImg, err := r.RenderPage(0, gopdf.RenderOpts{DPI: 200, IncludeText: true, IncludeVector: true, SubstituteFont: resolver})
		if err != nil {
			t.Fatal(err)
		}
		words, err := eng.RecognizeCrop(context.Background(), cropImg, 8)
		if err != nil {
			t.Fatalf("live RecognizeCrop(PSM 8): %v", err)
		}
		if len(words) == 0 || !strings.Contains(strings.ToLower(words[0].Text), "invoice") {
			t.Fatalf("live RecognizeCrop(PSM 8) got %+v, want Invoice", words)
		}

		// Check live DetectOrientationScript if osd.traineddata is installed.
		langs, err := eng.InstalledLanguages()
		if err != nil {
			t.Skipf("InstalledLanguages: %v", err)
		}
		hasOSD := false
		for _, l := range langs {
			if l == "osd" {
				hasOSD = true
				break
			}
		}
		if !hasOSD {
			t.Skip("osd.traineddata not installed")
		}

		doc2 := gopdf.New()
		p2 := doc2.AddPageSize(gopdf.A4)
		p2.SetFillColor(gopdf.White)
		p2.Rect(0, 0, gopdf.A4.W, gopdf.A4.H, gopdf.Fill)
		p2.SetFillColor(gopdf.Black)
		p2.SetFont(font, 16)
		sampleLines := []string{
			"ANNUAL FINANCIAL STATEMENT AND AUDIT REPORT",
			"This document provides comprehensive operational metrics",
			"and verified balance sheet summaries for the fiscal year.",
			"All figures have been reconciled across regional divisions",
			"in accordance with standard accounting principles.",
			"Prepared locally without external network dependencies.",
		}
		for i, ln := range sampleLines {
			p2.Text(50, 90+float64(i)*34, ln)
		}
		var pdfBuf2 bytes.Buffer
		if _, err := doc2.WriteTo(&pdfBuf2); err != nil {
			t.Fatal(err)
		}
		r2, err := gopdf.NewReader(pdfBuf2.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		uprightImg, err := r2.RenderPage(0, gopdf.RenderOpts{DPI: 200, IncludeText: true, IncludeVector: true, SubstituteFont: resolver})
		if err != nil {
			t.Fatal(err)
		}
		// Rotate upright image 270 deg CW (90 deg CCW) so OSD must report rotateCW == 90!
		ub := uprightImg.Bounds()
		uw, uh := ub.Dx(), ub.Dy()
		rotImg := image.NewNRGBA(image.Rect(0, 0, uh, uw))
		for y := 0; y < uh; y++ {
			for x := 0; x < uw; x++ {
				rotImg.Set(y, uw-1-x, uprightImg.At(ub.Min.X+x, ub.Min.Y+y))
			}
		}
		rotCW, script, conf, err := eng.DetectOrientationScript(context.Background(), rotImg)
		if err != nil {
			t.Fatalf("live DetectOrientationScript: %v", err)
		}
		if rotCW != 90 {
			t.Errorf("live DetectOrientationScript rotCW = %d, want 90", rotCW)
		}
		if !strings.EqualFold(script, "Latin") {
			t.Errorf("live DetectOrientationScript script = %q, want Latin", script)
		}
		if conf <= 1.0 {
			t.Errorf("live DetectOrientationScript orientConf = %.2f, want > 1.0", conf)
		}
	})
}

func TestParseTSVQuotesAndWordLevelFiltering(t *testing.T) {
	// Words starting with quotes or containing unpaired quotes must NEVER swallow
	// subsequent TSV rows, and non-word rows (level != 5) must be skipped even
	// if column 12 is non-empty.
	const tsv = "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\r\n" +
		"4\t1\t1\t1\t1\t0\t0\t0\t500\t30\t-1\tLINE_SHOULD_SKIP\r\n" +
		"5\t1\t1\t1\t1\t1\t10\t20\t90\t18\t95.0\t\"Confidential\"\r\n" +
		"5\t1\t1\t1\t1\t2\t110\t20\t45\t18\t92.0\t\"Ada\r\n" +
		"5\t1\t1\t1\t1\t3\t165\t20\t12\t18\t88.0\t\"\r\n" +
		"5\t1\t1\t1\t2\t1\t10\t50\t75\t18\t97.5\tLovelace\r\n" +
		"5\t1\t1\t1\t2\t2\t95\t50\t60\t18\t91.0\tEnd\"\r\n"

	got, err := parseTSVLayout(strings.NewReader(tsv))
	if err != nil {
		t.Fatalf("parseTSVLayout: %v", err)
	}
	want := []string{`"Confidential"`, `"Ada`, `"`, `Lovelace`, `End"`}
	if len(got) != len(want) {
		t.Fatalf("got %d words (%+v), want %d", len(got), got, len(want))
	}
	for i, w := range want {
		if got[i].Text != w {
			t.Errorf("word[%d].Text = %q, want %q", i, got[i].Text, w)
		}
	}
	if got[3].Line != 2 || got[3].WordNum != 1 {
		t.Errorf("subsequent row hierarchy corrupted: %+v", got[3])
	}
}

func TestLanguageValidation(t *testing.T) {
	valid := []string{"eng", "deu", "chi_sim", "chi_tra", "en-US", "auto", "deu_frak", "lang2", "script/Latin", "script/HanS_vert"}
	for _, tok := range valid {
		if err := validateLanguageToken(tok); err != nil {
			t.Errorf("validateLanguageToken(%q) unexpectedly failed: %v", tok, err)
		}
	}

	invalid := []string{
		"",
		"-l",
		"--psm",
		"-c",
		"../eng",
		"..",
		"eng/foo",
		`eng\foo`,
		"eng deu",
		" eng",
		"eng\nfoo",
		"eng+deu",
		"eng;id",
		"script/",
		"script/../eng",
		"script/script/Latin",
		"script/-l",
	}
	for _, tok := range invalid {
		if err := validateLanguageToken(tok); err == nil {
			t.Errorf("validateLanguageToken(%q) unexpectedly succeeded", tok)
		}
	}

	if runtime.GOOS != "windows" {
		bin := filepath.Join(t.TempDir(), "fake-tess.sh")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"-c", "../evil", "eng deu", "a/b"} {
			if _, err := New(Options{Binary: bin, Languages: []string{bad}}); err == nil {
				t.Errorf("New with invalid language %q succeeded, want error", bad)
			}
		}

		eng, err := New(Options{Binary: bin, Languages: []string{"eng"}})
		if err != nil {
			t.Fatal(err)
		}
		img := image.NewRGBA(image.Rect(0, 0, 20, 20))
		if _, err := eng.RecognizeWithLanguagesContext(context.Background(), img, []string{"-c"}); err == nil {
			t.Error("RecognizeWithLanguagesContext accepted invalid '-c' language")
		}
	}
}

func TestSafeInputPath(t *testing.T) {
	got := safeInputPath("-leading-dash.png")
	if strings.HasPrefix(got, "-") {
		t.Errorf("safeInputPath returned leading-dash path: %q", got)
	}
	if !filepath.IsAbs(got) && !strings.HasPrefix(got, "."+string(filepath.Separator)) {
		t.Errorf("safeInputPath expected absolute or ./-prefixed path, got: %q", got)
	}
}

func TestInstalledLanguagesRetriesAfterTransientErrorAndRespectsContext(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock binary test")
	}

	dir := t.TempDir()
	stamp := filepath.Join(dir, "ran_once")
	script := filepath.Join(dir, "flaky-tess.sh")
	body := "#!/bin/sh\n" +
		"if [ ! -f \"" + stamp + "\" ]; then\n" +
		"  touch \"" + stamp + "\"\n" +
		"  echo 'transient error' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"printf 'List of available languages (2):\\neng\\ndeu\\n'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	eng, err := New(Options{Binary: script, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}

	// First call fails transiently; error must NOT be permanently cached.
	if _, err := eng.InstalledLanguages(); err == nil {
		t.Fatal("expected transient error on first InstalledLanguages call")
	}

	// Second call retries and succeeds.
	langs, err := eng.InstalledLanguages()
	if err != nil {
		t.Fatalf("second InstalledLanguages call failed: %v", err)
	}
	if !reflect.DeepEqual(langs, []string{"eng", "deu"}) {
		t.Fatalf("InstalledLanguages = %v, want [eng deu]", langs)
	}

	// Once cached, removing the binary still serves cached languages cleanly.
	_ = os.Remove(script)
	langs2, err := eng.InstalledLanguages()
	if err != nil || !reflect.DeepEqual(langs2, []string{"eng", "deu"}) {
		t.Fatalf("cached InstalledLanguages = (%v, %v), want ([eng deu], nil)", langs2, err)
	}

	// Context cancellation in installedLanguagesContext must be respected.
	slowScript := filepath.Join(dir, "slow-list-langs.sh")
	if err := os.WriteFile(slowScript, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	slowEng, err := New(Options{Binary: slowScript, Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	if _, err := slowEng.installedLanguagesContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("installedLanguagesContext err = %v, want context.DeadlineExceeded", err)
	}
	if time.Since(t0) > 3*time.Second {
		t.Fatalf("installedLanguagesContext cancellation took too long: %s", time.Since(t0))
	}
}

func TestAutoLanguageCandidates(t *testing.T) {
	inst := []string{"eng", "chi_sim", "chi_tra", "jpn", "rus", "script/Latin"}
	for _, tc := range []struct {
		name     string
		info     gopdf.OCRScriptInfo
		fallback []string
		want     [][]string
	}{
		{"han tries chinese and japanese", gopdf.OCRScriptInfo{Script: "Han", ScriptConfidence: 0.3}, []string{"auto"},
			[][]string{{"chi_sim", "eng"}, {"jpn", "eng"}, {"chi_tra", "eng"}}},
		{"confident han still tries japanese", gopdf.OCRScriptInfo{Script: "Han", ScriptConfidence: 6}, []string{"auto"},
			[][]string{{"chi_sim", "eng"}, {"jpn", "eng"}, {"chi_tra", "eng"}}},
		{"unsure cyrillic is compared with the default", gopdf.OCRScriptInfo{Script: "Cyrillic", ScriptConfidence: 1.2}, []string{"auto"},
			[][]string{{"rus", "eng"}, {"eng"}}},
		{"confident cyrillic", gopdf.OCRScriptInfo{Script: "Cyrillic", ScriptConfidence: 4}, []string{"auto"},
			[][]string{{"rus", "eng"}}},
		{"latin", gopdf.OCRScriptInfo{Script: "Latin", ScriptConfidence: 9}, []string{"auto"},
			[][]string{{"script/Latin"}}},
		{"explicit languages win", gopdf.OCRScriptInfo{Script: "Han", ScriptConfidence: 0.3}, []string{"auto", "jpn"},
			[][]string{{"jpn"}}},
	} {
		if got := autoLanguageCandidates(tc.info, inst, tc.fallback); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLayoutReadScoreWeightsByCharacters(t *testing.T) {
	right := []gopdf.OCRLayoutWord{{OCRWord: gopdf.OCRWord{Text: "取締役会は", Confidence: 0.93}}}
	wrong := []gopdf.OCRLayoutWord{
		{OCRWord: gopdf.OCRWord{Text: "|", Confidence: 0.99}},
		{OCRWord: gopdf.OCRWord{Text: "IRR", Confidence: 0.2}},
	}
	if layoutReadScore(right) <= layoutReadScore(wrong) {
		t.Errorf("score(right)=%v <= score(wrong)=%v", layoutReadScore(right), layoutReadScore(wrong))
	}
}

// TestWithScriptReadsCropsInThePageScript: OSD gives up on a crop ("Too
// few characters"), so with Languages "auto" crops of an Arabic page were
// read with "eng". The engine WithScript returns reads them with the
// script's models, without running OSD.
func TestWithScriptReadsCropsInThePageScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock binary test")
	}
	dir := t.TempDir()
	logf := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "tess.sh")
	body := "#!/bin/sh\n" +
		"echo \"$*\" >> \"" + logf + "\"\n" +
		"case \"$*\" in *--list-langs*) printf 'List of available languages (3):\\nara\\neng\\nosd\\n'; exit 0;; esac\n" +
		"printf 'level\\tpage_num\\tblock_num\\tpar_num\\tline_num\\tword_num\\tleft\\ttop\\twidth\\theight\\tconf\\ttext\\n'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 80, 40))
	for i := range img.Pix {
		img.Pix[i] = 0xFF
	}
	calls := func() string {
		b, _ := os.ReadFile(logf)
		_ = os.Remove(logf)
		return string(b)
	}

	auto, err := New(Options{Binary: script, Languages: []string{"auto"}, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	calls()
	view := auto.WithScript("Arabic")
	if view == gopdf.OCREngine(auto) {
		t.Fatal("WithScript on an auto engine returned the engine itself")
	}
	if _, err := view.(gopdf.ContextOCREngine).RecognizeLayoutContext(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	if c := calls(); !strings.Contains(c, "-l ara") || strings.Contains(c, "--psm 0") {
		t.Errorf("layout read of an Arabic crop ran:\n%s", c)
	}
	if _, err := view.(gopdf.OCRCropRecognizer).RecognizeCropContext(context.Background(), img, 13); err != nil {
		t.Fatal(err)
	}
	if c := calls(); !strings.Contains(c, "-l ara") || !strings.Contains(c, "--psm 13") {
		t.Errorf("raw-line read of an Arabic crop ran:\n%q", c)
	}

	named, err := New(Options{Binary: script, Languages: []string{"fra"}, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if named.WithScript("Arabic") != gopdf.OCREngine(named) || auto.WithScript("") != gopdf.OCREngine(auto) {
		t.Error("WithScript changed an engine with named languages, or took an empty script")
	}
}
