package winocr

import (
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

func makeTestImage(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	return img
}

func TestNormalizeLanguage(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"eng", "en-US"},
		{"ENG", "en-US"},
		{"en", "en-US"},
		{"deu", "de-DE"},
		{"ger", "de-DE"},
		{"de", "de-DE"},
		{"fra", "fr-FR"},
		{"fre", "fr-FR"},
		{"spa", "es-ES"},
		{"ita", "it-IT"},
		{"por", "pt-BR"},
		{"nld", "nl-NL"},
		{"pol", "pl-PL"},
		{"rus", "ru-RU"},
		{"ukr", "uk-UA"},
		{"jpn", "ja-JP"},
		{"kor", "ko-KR"},
		{"chi_sim", "zh-Hans"},
		{"chi_tra", "zh-Hant"},
		{"zho", "zh-Hans"},
		{"ara", "ar-SA"},
		{"heb", "he-IL"},
		{"ell", "el-GR"},
		{"tha", "th-TH"},
		{"vie", "vi-VN"},
		{"auto", ""},
		{"AUTO", ""},
		{"", ""},
		{"   ", ""},
		{"en-GB", "en-GB"},
		{"en_gb", "en-GB"},
		{"DE-at", "de-AT"},
		{"zh_hans_cn", "zh-Hans-CN"},
		{"zh-hant-tw", "zh-Hant-TW"},
		{"es-419", "es-419"},
		{"pt_pt", "pt-PT"},
	}
	for _, tc := range tests {
		if got := NormalizeLanguage(tc.in); got != tc.want {
			t.Errorf("NormalizeLanguage(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	norm := normalizeOptions(Options{
		Languages: []string{"eng", "en-US", "auto", " deu ", "en_gb", ""},
	})
	wantLangs := []string{"en-US", "de-DE", "en-GB"}
	if !reflect.DeepEqual(norm.Languages, wantLangs) {
		t.Errorf("normalizeOptions Languages = %v, want %v", norm.Languages, wantLangs)
	}
	if norm.Timeout != defaultTimeout {
		t.Errorf("normalizeOptions default Timeout = %v, want %v", norm.Timeout, defaultTimeout)
	}

	// Verify buildArgs omits -Language when Languages is empty or "auto".
	autoEng := &Engine{opts: normalizeOptions(Options{Languages: []string{"auto"}})}
	autoArgs := strings.Join(autoEng.buildArgs("/tmp/winocr.ps1", "/tmp/page.png"), " ")
	if strings.Contains(autoArgs, "-Language") {
		t.Errorf("auto language args should omit -Language, got: %s", autoArgs)
	}
	langEng := &Engine{opts: norm}
	langArgs := strings.Join(langEng.buildArgs("/tmp/winocr.ps1", "/tmp/page.png"), " ")
	if !strings.Contains(langArgs, "-Language en-US,de-DE,en-GB") {
		t.Errorf("expected normalized -Language flag in args, got: %s", langArgs)
	}
}

func TestEmbeddedPowerShellScriptContents(t *testing.T) {
	required := []string{
		"Windows.Media.Ocr.OcrEngine",
		"TryCreateFromLanguage",
		"TryCreateFromUserProfileLanguages",
		"Windows.Graphics.Imaging.BitmapDecoder",
		"GetSoftwareBitmapAsync",
		"RecognizeAsync",
		"IAsyncOperation`1",
		"UTF8Encoding",
		"ConvertTo-Json",
	}
	for _, token := range required {
		if !strings.Contains(winOCRPowerShellScript, token) {
			t.Errorf("embedded PowerShell script missing required token %q", token)
		}
	}
}

func TestParseWinOCRJSONAndLayoutGrouping(t *testing.T) {
	// Deliberately provide lines and words out of reading order, with UTF-8 BOM
	// and non-zero TextAngle.
	const raw = "\xEF\xBB\xBF" + `{
		"angle": -1.25,
		"words": [
			{"text": "paragraph", "x": 180, "y": 260, "w": 90, "h": 18, "line": 4, "word": 2},
			{"text": "Second", "x": 60, "y": 260, "w": 75, "h": 18, "line": 4, "word": 1},
			{"text": "Report", "x": 190, "y": 40, "w": 110, "h": 34, "line": 1, "word": 2},
			{"text": "Annual", "x": 60, "y": 40, "w": 115, "h": 34, "line": 1, "word": 1},
			{"text": "SecondLine", "x": 60, "y": 164, "w": 100, "h": 18, "line": 3, "word": 1},
			{"text": "First", "x": 60, "y": 140, "w": 55, "h": 18, "line": 2, "word": 1},
			{"text": "line", "x": 125, "y": 140, "w": 45, "h": 18, "line": 2, "word": 2},
			{"text": "   ", "x": 10, "y": 10, "w": 10, "h": 10, "line": 2, "word": 3}
		]
	}`

	layout, err := parseWinOCRJSON([]byte(raw), 1000, 1400)
	if err != nil {
		t.Fatalf("parseWinOCRJSON: %v", err)
	}
	if layout.SkewDeg != -1.25 {
		t.Errorf("SkewDeg = %v, want -1.25", layout.SkewDeg)
	}
	wantTexts := []string{"Annual", "Report", "First", "line", "SecondLine", "Second", "paragraph"}
	if len(layout.Words) != len(wantTexts) {
		t.Fatalf("got %d words (%+v), want %d", len(layout.Words), layout.Words, len(wantTexts))
	}
	for i, want := range wantTexts {
		w := layout.Words[i]
		if w.Text != want {
			t.Errorf("word[%d].Text = %q, want %q", i, w.Text, want)
		}
		if w.Confidence != 1.0 {
			t.Errorf("word[%d] (%q) Confidence = %v, want default 1.0", i, w.Text, w.Confidence)
		}
		if w.Block <= 0 || w.Paragraph <= 0 || w.Line <= 0 || w.WordNum <= 0 {
			t.Errorf("word[%d] missing 1-based layout IDs: %+v", i, w)
		}
	}

	// Heading (Block 1) vs body paragraph 1 (Block 2, Lines 1 & 2) vs distant paragraph 2.
	if layout.Words[0].Block != 1 || layout.Words[1].Block != 1 || layout.Words[0].WordNum != 1 || layout.Words[1].WordNum != 2 {
		t.Errorf("heading hierarchy mismatch: %+v / %+v", layout.Words[0], layout.Words[1])
	}
	if layout.Words[2].Block == layout.Words[0].Block {
		t.Errorf("expected heading and body in distinct blocks: heading=%d body=%d", layout.Words[0].Block, layout.Words[2].Block)
	}
	if layout.Words[2].Block != layout.Words[4].Block || layout.Words[2].Paragraph != layout.Words[4].Paragraph || layout.Words[4].Line != layout.Words[2].Line+1 {
		t.Errorf("expected tight body lines in same block/paragraph: line1=%+v line2=%+v", layout.Words[2], layout.Words[4])
	}
	if layout.Words[5].Block == layout.Words[4].Block && layout.Words[5].Paragraph == layout.Words[4].Paragraph {
		t.Errorf("expected large vertical gap to start new block or paragraph: prev=%+v next=%+v", layout.Words[4], layout.Words[5])
	}

	// Unlabeled words (line=0) cluster into visual lines while splitting wide columns.
	const unlabeled = `{"words":[
		{"text":"RightCol","x":420,"y":100,"w":70,"h":20},
		{"text":"World","x":115,"y":100,"w":50,"h":20},
		{"text":"Hello","x":50,"y":100,"w":55,"h":20}
	]}`
	uLay, err := parseWinOCRJSON([]byte(unlabeled), 800, 600)
	if err != nil {
		t.Fatalf("parseWinOCRJSON(unlabeled): %v", err)
	}
	if len(uLay.Words) != 3 || uLay.Words[0].Text != "Hello" || uLay.Words[1].Text != "World" || uLay.Words[2].Text != "RightCol" {
		t.Fatalf("unexpected unlabeled words: %+v", uLay.Words)
	}
	if uLay.Words[0].Block != uLay.Words[1].Block || uLay.Words[0].Line != uLay.Words[1].Line {
		t.Errorf("expected Hello & World in same line: %+v / %+v", uLay.Words[0], uLay.Words[1])
	}
	if uLay.Words[2].Block == uLay.Words[0].Block {
		t.Errorf("expected RightCol in distinct block: %+v vs %+v", uLay.Words[0], uLay.Words[2])
	}
}

func TestParseWinOCRJSONClampingAndEdgeCases(t *testing.T) {
	const raw = `{
		"words": [
			{"text": "NegOrigin", "x": -20, "y": -10, "w": 50, "h": 30, "conf": 1.5, "line": 1, "word": 1},
			{"text": "PastEdge", "x": 195, "y": 95, "w": 40, "h": 25, "conf": -0.5, "line": 2, "word": 1},
			{"text": "ZeroSize", "x": 100, "y": 50, "w": 0, "h": -5, "line": 3, "word": 1},
			{"text": "BeyondImg", "x": 250, "y": 150, "w": 10, "h": 10, "line": 4, "word": 1}
		]
	}`
	const imgW, imgH = 200, 100
	lay, err := parseWinOCRJSON([]byte(raw), imgW, imgH)
	if err != nil {
		t.Fatalf("parseWinOCRJSON(clamping): %v", err)
	}
	if len(lay.Words) != 4 {
		t.Fatalf("got %d words, want 4", len(lay.Words))
	}
	byText := make(map[string]gopdf.OCRLayoutWord, len(lay.Words))
	for _, w := range lay.Words {
		byText[w.Text] = w
		if w.X < 0 || w.Y < 0 || w.W < 1 || w.H < 1 || w.X+w.W > imgW || w.Y+w.H > imgH {
			t.Errorf("word %q out of image bounds (%dx%d): %+v", w.Text, imgW, imgH, w)
		}
		if w.Confidence < 0 || w.Confidence > 1 {
			t.Errorf("word %q confidence out of [0,1]: %v", w.Text, w.Confidence)
		}
	}
	if w := byText["NegOrigin"]; w.X != 0 || w.Y != 0 || w.W != 30 || w.H != 20 || w.Confidence != 1 {
		t.Errorf("NegOrigin clamped unexpectedly: %+v", w)
	}
	if w := byText["PastEdge"]; w.X != 195 || w.Y != 95 || w.W != 5 || w.H != 5 || w.Confidence != 0 {
		t.Errorf("PastEdge clamped unexpectedly: %+v", w)
	}
	if w := byText["ZeroSize"]; w.W != 1 || w.H != 1 || w.Confidence != 1 {
		t.Errorf("ZeroSize clamped unexpectedly: %+v", w)
	}
	if w := byText["BeyondImg"]; w.X != imgW-1 || w.Y != imgH-1 || w.W != 1 || w.H != 1 {
		t.Errorf("BeyondImg clamped unexpectedly: %+v", w)
	}

	for _, empty := range []string{"", "   ", `{"words":[]}`, `{"words":null}`} {
		res, err := parseWinOCRJSON([]byte(empty), 100, 100)
		if err != nil || len(res.Words) != 0 {
			t.Errorf("parseWinOCRJSON(%q) = (%+v, %v), want empty nil", empty, res, err)
		}
	}
	if _, err := parseWinOCRJSON([]byte(`{broken`), 100, 100); err == nil {
		t.Error("expected error on malformed JSON")
	}
}

func TestErrUnsupportedOSOnNonWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("non-Windows ErrUnsupportedOS check")
	}
	if Available() {
		t.Errorf("Available() = true on %s, want false", runtime.GOOS)
	}
	_, err := New(Options{})
	if !errors.Is(err, ErrUnsupportedOS) {
		t.Fatalf("New(Options{}) on %s err = %v, want ErrUnsupportedOS", runtime.GOOS, err)
	}
	// Custom missing binary should report binary-not-found, not ErrUnsupportedOS.
	_, err = New(Options{Binary: "definitely-not-a-winocr-binary-xyz"})
	if err == nil {
		t.Fatal("expected error for missing custom Binary")
	}
	if errors.Is(err, ErrUnsupportedOS) {
		t.Errorf("missing custom Binary returned ErrUnsupportedOS: %v", err)
	}
}

func TestWinOCRMockSubprocessAndContextCancellation(t *testing.T) {
	img := makeTestImage(400, 200)

	// 1. Pre-canceled context returns context.Canceled immediately before
	// creating temp inputs or spawning any process.
	stub := &Engine{
		opts: Options{
			Binary:    "/nonexistent/should-never-be-invoked",
			Languages: []string{"en-US"},
			Timeout:   30 * time.Second,
		},
	}
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()

	start := time.Now()
	if _, err := stub.RecognizeLayoutContext(canceledCtx, img); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled err = %v, want context.Canceled", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("pre-canceled check took too long: %s", time.Since(start))
	}

	// Nil context and nil/empty image safety.
	if lay, err := stub.RecognizeLayoutContext(nil, nil); err != nil || len(lay.Words) != 0 {
		t.Fatalf("RecognizeLayoutContext(nil, nil) = (%+v, %v)", lay, err)
	}
	if words, err := stub.Recognize(image.NewRGBA(image.Rect(0, 0, 0, 0))); err != nil || len(words) != 0 {
		t.Fatalf("Recognize(empty) = (%+v, %v)", words, err)
	}

	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock binary tests")
	}

	dir := t.TempDir()
	mockPS := filepath.Join(dir, "mock-powershell.sh")
	const mockBody = `#!/bin/sh
set -eu
script=""
img=""
lang=""
while [ "$#" -gt 0 ]; do
	case "$1" in
		-File) script="$2"; shift 2 ;;
		-ImagePath) img="$2"; shift 2 ;;
		-Language) lang="$2"; shift 2 ;;
		-ExecutionPolicy) shift 2 ;;
		*) shift ;;
	esac
done
if [ ! -f "$script" ]; then
	echo "missing ps1 script: $script" >&2
	exit 2
fi
if ! grep -q "Windows.Media.Ocr.OcrEngine" "$script"; then
	echo "script missing WinRT OcrEngine call" >&2
	exit 3
fi
if [ ! -f "$img" ]; then
	echo "missing png image: $img" >&2
	exit 4
fi
sig=$(od -An -tx1 -N4 "$img" | tr -d ' \n')
if [ "$sig" != "89504e47" ]; then
	echo "not a PNG: $sig" >&2
	exit 5
fi
printf '{"angle":0.75,"words":[{"text":"Straße","x":40,"y":30,"w":80,"h":20,"line":1,"word":1},{"text":"%s","x":130,"y":30,"w":110,"h":20,"line":1,"word":2}]}\n' "$lang"
`
	if err := os.WriteFile(mockPS, []byte(mockBody), 0o755); err != nil {
		t.Fatalf("write mock powershell: %v", err)
	}

	eng, err := New(Options{
		Binary:    mockPS,
		Languages: []string{"deu", "eng"},
		Timeout:   15 * time.Second,
	})
	if err != nil {
		t.Fatalf("New(mock Binary): %v", err)
	}

	layout, err := eng.RecognizeLayout(img)
	if err != nil {
		t.Fatalf("RecognizeLayout(mock): %v", err)
	}
	if layout.SkewDeg != 0.75 {
		t.Errorf("SkewDeg = %v, want 0.75", layout.SkewDeg)
	}
	if len(layout.Words) != 2 {
		t.Fatalf("got %d words, want 2: %+v", len(layout.Words), layout.Words)
	}
	if layout.Words[0].Text != "Straße" || layout.Words[1].Text != "de-DE,en-US" {
		t.Errorf("unexpected mock words: %+v", layout.Words)
	}
	if layout.Words[0].Block != 1 || layout.Words[0].Paragraph != 1 || layout.Words[0].Line != 1 || layout.Words[0].WordNum != 1 || layout.Words[1].WordNum != 2 {
		t.Errorf("unexpected layout hierarchy: %+v", layout.Words)
	}

	plain, err := eng.Recognize(img)
	if err != nil {
		t.Fatalf("Recognize(mock): %v", err)
	}
	if len(plain) != 2 || plain[0].Text != "Straße" || plain[1].Text != "de-DE,en-US" {
		t.Errorf("unexpected plain words: %+v", plain)
	}

	// Concurrent -race execution against the same Engine.
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, rerr := eng.RecognizeLayoutContext(context.Background(), img)
			if rerr != nil {
				errs[idx] = rerr
				return
			}
			if len(res.Words) != 2 {
				errs[idx] = errors.New("unexpected word count")
			}
		}(i)
	}
	wg.Wait()
	for i, cerr := range errs {
		if cerr != nil {
			t.Errorf("concurrent winocr call %d failed: %v", i, cerr)
		}
	}

	// Subprocess stderr error reporting.
	failPS := filepath.Join(dir, "fail-powershell.sh")
	if err := os.WriteFile(failPS, []byte("#!/bin/sh\necho 'no language pack installed' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	failEng, err := New(Options{Binary: failPS})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := failEng.Recognize(img); err == nil || !strings.Contains(err.Error(), "no language pack installed") {
		t.Errorf("expected stderr message in error, got: %v", err)
	}

	// In-flight context cancellation, deadline, and Options.Timeout.
	slowPS := filepath.Join(dir, "slow-powershell.sh")
	if err := os.WriteFile(slowPS, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	slowEng, err := New(Options{
		Binary:  slowPS,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("InFlightExplicitCancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()
		t0 := time.Now()
		_, err := slowEng.RecognizeLayoutContext(ctx, img)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight cancel err = %v, want context.Canceled", err)
		}
		if time.Since(t0) > 3*time.Second {
			t.Fatalf("in-flight cancellation took too long: %s", time.Since(t0))
		}
	})

	t.Run("InFlightDeadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		t0 := time.Now()
		_, err := slowEng.RecognizeLayoutContext(ctx, img)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("in-flight deadline err = %v, want context.DeadlineExceeded", err)
		}
		if time.Since(t0) > 3*time.Second {
			t.Fatalf("in-flight deadline took too long: %s", time.Since(t0))
		}
	})

	t.Run("OptionsTimeout", func(t *testing.T) {
		shortEng, err := New(Options{
			Binary:  slowPS,
			Timeout: 120 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Now()
		_, err = shortEng.RecognizeLayout(img)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Options.Timeout err = %v, want context.DeadlineExceeded", err)
		}
		if time.Since(t0) > 3*time.Second {
			t.Fatalf("Options.Timeout took too long: %s", time.Since(t0))
		}
	})
}

func TestFindPowerShellPrefersPinnedAndRejectsPwsh(t *testing.T) {
	dir := t.TempDir()
	pathDir := filepath.Join(dir, "pathbin")
	if err := os.MkdirAll(pathDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Put only pwsh and pwsh.exe on PATH, with empty SystemRoot: must NOT match pwsh.
	for _, name := range []string{"pwsh", "pwsh.exe"} {
		if err := os.WriteFile(filepath.Join(pathDir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SystemRoot", filepath.Join(dir, "empty-sysroot"))
	t.Setenv("PATH", pathDir)
	if got, err := findPowerShell(); err == nil {
		t.Fatalf("findPowerShell() unexpectedly matched %q when only pwsh is on PATH", got)
	}

	// Add powershell.exe on PATH: fallback should find it.
	pathPS := filepath.Join(pathDir, "powershell.exe")
	if err := os.WriteFile(pathPS, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := findPowerShell()
	if err != nil {
		t.Fatalf("findPowerShell() with powershell.exe on PATH failed: %v", err)
	}
	if filepath.Clean(got) != filepath.Clean(pathPS) {
		t.Errorf("findPowerShell() = %q, want %q", got, pathPS)
	}

	// Create pinned %SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe:
	// must be preferred over PATH.
	sysRoot := filepath.Join(dir, "Windows")
	pinnedDir := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0")
	if err := os.MkdirAll(pinnedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pinnedPS := filepath.Join(pinnedDir, "powershell.exe")
	if err := os.WriteFile(pinnedPS, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SystemRoot", sysRoot)
	gotPinned, err := findPowerShell()
	if err != nil {
		t.Fatalf("findPowerShell() with pinned SystemRoot failed: %v", err)
	}
	if filepath.Clean(gotPinned) != filepath.Clean(pinnedPS) {
		t.Errorf("findPowerShell() = %q, want pinned %q", gotPinned, pinnedPS)
	}
}

func TestLimitedBufferCapsOutput(t *testing.T) {
	lb := newLimitedBuffer(6)
	if n, err := lb.Write([]byte("abcd")); err != nil || n != 4 || lb.Truncated() {
		t.Fatalf("first write: n=%d err=%v trunc=%v", n, err, lb.Truncated())
	}
	if n, err := lb.Write([]byte("efghij")); err != nil || n != 6 || !lb.Truncated() {
		t.Fatalf("second write: n=%d err=%v trunc=%v", n, err, lb.Truncated())
	}
	if lb.String() != "abcdef" {
		t.Fatalf("buffer = %q, want %q", lb.String(), "abcdef")
	}
}
