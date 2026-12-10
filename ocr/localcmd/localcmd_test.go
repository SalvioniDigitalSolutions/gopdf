package localcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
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

func TestLoopbackEndpointValidationSecurity(t *testing.T) {
	allowed := []string{
		"http://127.0.0.1:8000/ocr",
		"https://127.0.0.1:8443/v1/recognize",
		"http://127.0.0.1/ocr",
		"http://[::1]:8000/ocr",
		"https://[::1]/ocr",
		"http://localhost:8000/ocr",
		"http://LOCALHOST:9090/ocr",
		"https://localhost/ocr",
	}
	for _, raw := range allowed {
		if _, err := ValidateLoopbackEndpoint(raw); err != nil {
			t.Errorf("ValidateLoopbackEndpoint(%q) unexpectedly rejected: %v", raw, err)
		}
		if _, err := New(Options{Endpoint: raw}); err != nil {
			t.Errorf("New(Endpoint=%q) unexpectedly failed: %v", raw, err)
		}
	}

	rejected := []string{
		"",
		"   ",
		"https://example.com",
		"https://example.com/ocr",
		"http://192.168.1.5:8000",
		"http://192.168.1.5:8000/ocr",
		"http://8.8.8.8",
		"http://8.8.8.8:8000/ocr",
		"http://10.0.0.1:8080/ocr",
		"http://172.16.0.5:8000/ocr",
		"http://0.0.0.0:8000/ocr",
		"http://[::]:8000/ocr",
		"http://localhost.evil.com:8000/ocr",
		"http://evil-localhost:8000/ocr",
		"http://127.0.0.1.nip.io:8000/ocr",
		"http://127.0.0.1@example.com/ocr",
		"http://[::ffff:192.168.1.5]:8000/ocr",
		"http://[::ffff:127.0.0.1]:8000/ocr",
		"http://127.0.0.2:8000/ocr",
		"http://[fe80::1%25en0]:8000/ocr",
		"file:///etc/passwd",
		"ftp://127.0.0.1/ocr",
		"gopher://localhost:70/",
		"127.0.0.1:8000/ocr",
	}
	for _, raw := range rejected {
		_, err := ValidateLoopbackEndpoint(raw)
		if err == nil {
			t.Errorf("ValidateLoopbackEndpoint(%q) unexpectedly succeeded; want ErrNonLoopbackEndpoint", raw)
		} else if !errors.Is(err, ErrNonLoopbackEndpoint) {
			t.Errorf("ValidateLoopbackEndpoint(%q) err = %v, want ErrNonLoopbackEndpoint", raw, err)
		}

		if strings.TrimSpace(raw) != "" {
			_, newErr := New(Options{Endpoint: raw})
			if !errors.Is(newErr, ErrNonLoopbackEndpoint) {
				t.Errorf("New(Endpoint=%q) err = %v, want ErrNonLoopbackEndpoint", raw, newErr)
			}
		}
	}
}

func TestNewValidationAndPresets(t *testing.T) {
	if _, err := New(Options{}); !errors.Is(err, ErrNoTransport) {
		t.Errorf("New(empty) err = %v, want ErrNoTransport", err)
	}
	if _, err := New(Options{Preset: PresetJSON}); !errors.Is(err, ErrNoTransport) {
		t.Errorf("New(Preset=json without transport) err = %v, want ErrNoTransport", err)
	}
	if _, err := New(Options{Preset: "not-a-preset", Endpoint: "http://127.0.0.1:8000"}); !errors.Is(err, ErrUnknownPreset) {
		t.Errorf("New(unknown preset) err = %v, want ErrUnknownPreset", err)
	}
	if _, err := New(Options{Command: []string{"echo"}, Endpoint: "http://127.0.0.1:8000"}); err == nil {
		t.Error("expected error when both Command and Endpoint are configured")
	}
	if _, err := New(Options{Command: []string{"definitely-missing-localcmd-bin-xyz"}}); err == nil {
		t.Error("expected error when Command binary is not on PATH")
	}

	for _, preset := range []string{PresetPaddleOCR, PresetRapidOCR, PresetSurya, PresetEasyOCR} {
		script, err := presetScript(preset)
		if err != nil || strings.TrimSpace(script) == "" {
			t.Errorf("presetScript(%q) = (%d bytes, %v), want non-empty script", preset, len(script), err)
		}
	}
	if _, err := presetScript("unknown"); !errors.Is(err, ErrUnknownPreset) {
		t.Errorf("presetScript(unknown) err = %v, want ErrUnknownPreset", err)
	}

	// Verify inline placeholder expansion ({image}, {lang}).
	inlineEng := &Engine{
		opts:    normalizeOptions(Options{Languages: []string{"deu", "eng"}}),
		command: []string{"/usr/bin/ocr", "--input={image}", "--lang={lang}"},
	}
	bin, args := inlineEng.buildCommandArgs("/tmp/sample.png")
	if bin != "/usr/bin/ocr" || len(args) != 2 || args[0] != "--input=/tmp/sample.png" || args[1] != "--lang=deu,eng" {
		t.Errorf("buildCommandArgs inline = (%q, %v)", bin, args)
	}

	// Verify built-in presets construct cleanly when python3/python is on PATH.
	if _, err := findPython(); err == nil {
		for _, preset := range []string{PresetPaddleOCR, PresetRapidOCR, PresetSurya, PresetEasyOCR} {
			eng, err := New(Options{Preset: preset, Languages: []string{"eng"}})
			if err != nil {
				t.Errorf("New(Preset=%q): %v", preset, err)
				continue
			}
			_, pargs := eng.buildCommandArgs("/tmp/p.png")
			if len(pargs) < 4 || pargs[0] != "-c" || pargs[2] != "/tmp/p.png" || pargs[3] != "eng" {
				t.Errorf("Preset %q args unexpected: %v", preset, pargs)
			}
		}
	}
}

func TestParseOutputStandardGopdfJSON(t *testing.T) {
	// Include UTF-8 BOM, out-of-order entries, float coords, omitted conf, and
	// explicit typography fields.
	const raw = "\xEF\xBB\xBF" + `{
		"words": [
			{"text": "paragraph", "x": 180.4, "y": 260.2, "w": 90.0, "h": 18.0, "conf": 0.94, "line": 3, "block": 2, "word": 2},
			{"text": "Second", "x": 60, "y": 260, "w": 75, "h": 18, "conf": 0.96, "line": 3, "block": 2, "word": 1},
			{"text": "Report", "x": 190, "y": 40, "w": 110, "h": 34, "conf": 0.99, "line": 1, "block": 1, "word": 2, "bold": true},
			{"text": "Annual", "x": 60, "y": 40, "w": 115, "h": 34, "line": 1, "block": 1, "word": 1, "bold": true, "baseline": 70, "point_size": 24},
			{"text": "   ", "x": 10, "y": 10, "w": 10, "h": 10, "conf": 0.5, "line": 1, "block": 1}
		]
	}`

	words, err := ParseOutput([]byte(raw), 1000, 1400)
	if err != nil {
		t.Fatalf("ParseOutput(standard): %v", err)
	}
	if len(words) != 4 {
		t.Fatalf("got %d words, want 4: %+v", len(words), words)
	}
	wantTexts := []string{"Annual", "Report", "Second", "paragraph"}
	for i, want := range wantTexts {
		if words[i].Text != want {
			t.Errorf("word[%d].Text = %q, want %q", i, words[i].Text, want)
		}
	}
	if words[0].Confidence != 1.0 {
		t.Errorf("omitted conf = %v, want 1.0", words[0].Confidence)
	}
	if !words[0].Bold || words[0].Baseline != 70 || words[0].PointSize != 24 {
		t.Errorf("typography hints not preserved: %+v", words[0])
	}
	if words[0].Block != 1 || words[1].Block != 1 || words[2].Block != 2 || words[3].Block != 2 {
		t.Errorf("explicit blocks not preserved: %+v", words)
	}
	if words[0].WordNum != 1 || words[1].WordNum != 2 || words[2].WordNum != 1 || words[3].WordNum != 2 {
		t.Errorf("WordNum mismatch: %+v", words)
	}

	// Unlabeled words (line=0, block=0) on the same visual row merge into one line,
	// while widely separated columns remain distinct blocks.
	const unlabeled = `{
		"words": [
			{"text": "World", "x": 110, "y": 100, "w": 55, "h": 20, "conf": 0.91},
			{"text": "Hello", "x": 50, "y": 100, "w": 50, "h": 20, "conf": 0.95},
			{"text": "RightCol", "x": 450, "y": 100, "w": 80, "h": 20, "conf": 0.93}
		]
	}`
	uWords, err := ParseOutput([]byte(unlabeled), 800, 600)
	if err != nil {
		t.Fatalf("ParseOutput(unlabeled): %v", err)
	}
	if len(uWords) != 3 {
		t.Fatalf("got %d words, want 3", len(uWords))
	}
	if uWords[0].Text != "Hello" || uWords[1].Text != "World" || uWords[2].Text != "RightCol" {
		t.Fatalf("unexpected reading order: %+v", uWords)
	}
	if uWords[0].Block != uWords[1].Block || uWords[0].Line != uWords[1].Line || uWords[0].WordNum != 1 || uWords[1].WordNum != 2 {
		t.Errorf("expected adjacent unlabeled words in same line: %+v / %+v", uWords[0], uWords[1])
	}
	if uWords[2].Block == uWords[0].Block {
		t.Errorf("expected far-right column in distinct block: %+v vs %+v", uWords[0], uWords[2])
	}
}

func TestParseOutputQuadPolygonObjectList(t *testing.T) {
	// PaddleOCR / RapidOCR / EasyOCR object list with tilted polygon + multi-word lines.
	const raw = `[
		{"box": [[60, 140], [320, 142], [320, 162], [60, 160]], "text": "Total Amount Due", "score": 0.95},
		{"box": [[58, 38], [280, 40], [278, 76], [60, 74]], "text": "INVOICE SUMMARY", "score": 0.98}
	]`

	words, err := ParseOutput([]byte(raw), 1000, 1000)
	if err != nil {
		t.Fatalf("ParseOutput(quad objects): %v", err)
	}
	wantTexts := []string{"INVOICE", "SUMMARY", "Total", "Amount", "Due"}
	if len(words) != len(wantTexts) {
		t.Fatalf("got %d words (%+v), want %d", len(words), words, len(wantTexts))
	}
	for i, want := range wantTexts {
		if words[i].Text != want {
			t.Errorf("word[%d].Text = %q, want %q", i, words[i].Text, want)
		}
	}
	// Heading should appear before body in reading order and be in block 1 vs block 2.
	if words[0].Y >= words[2].Y {
		t.Errorf("expected heading Y (%d) < body Y (%d)", words[0].Y, words[2].Y)
	}
	if words[0].Block != 1 || words[1].Block != 1 || words[2].Block != 2 {
		t.Errorf("unexpected block assignment: %+v", words)
	}
	// Proportional splitting within "Total Amount Due" (x=60..320): strictly left-to-right, non-overlapping.
	if !(words[2].X == 60 && words[2].X+words[2].W <= words[3].X && words[3].X+words[3].W <= words[4].X && words[4].X+words[4].W == 320) {
		t.Errorf("proportional split bounds unexpected: %+v, %+v, %+v", words[2], words[3], words[4])
	}
	// "Amount" (6 chars) must be wider than "Due" (3 chars).
	if words[3].W <= words[4].W {
		t.Errorf("expected wider box for longer word: Amount.W=%d Due.W=%d", words[3].W, words[4].W)
	}
	if words[2].Line != words[3].Line || words[3].Line != words[4].Line || words[2].WordNum != 1 || words[3].WordNum != 2 || words[4].WordNum != 3 {
		t.Errorf("split line hierarchy mismatch: %+v, %+v, %+v", words[2], words[3], words[4])
	}
}

func TestParseOutputNestedArrayForms(t *testing.T) {
	// 1. Standard nested array form: [[[[x1,y1],...], ["text", 0.95]]]
	const rawNested = `[
		[[[50, 120], [270, 120], [270, 140], [50, 140]], ["Ada Lovelace", 0.97]],
		[[[50, 40], [210, 40], [210, 72], [50, 72]], ["Notes", 0.99]]
	]`
	words, err := ParseOutput([]byte(rawNested), 800, 600)
	if err != nil {
		t.Fatalf("ParseOutput(nested array): %v", err)
	}
	want := []string{"Notes", "Ada", "Lovelace"}
	if len(words) != len(want) {
		t.Fatalf("got %d words (%+v), want %d", len(words), words, len(want))
	}
	for i, w := range want {
		if words[i].Text != w {
			t.Errorf("word[%d].Text = %q, want %q", i, words[i].Text, w)
		}
	}
	if words[1].Confidence < 0.969 || words[1].Confidence > 0.971 {
		t.Errorf("Ada confidence = %v, want 0.97", words[1].Confidence)
	}
	if words[2].W <= words[1].W {
		t.Errorf("expected Lovelace.W (%d) > Ada.W (%d)", words[2].W, words[1].W)
	}

	// 2. EasyOCR / RapidOCR 3-element tuple: [[[[x1,y1],...], "text", 0.95]]
	const rawThreeTuple = `[
		[[[20, 30], [180, 30], [180, 50], [20, 50]], "Rapid Test", 0.88]
	]`
	words3, err := ParseOutput([]byte(rawThreeTuple), 500, 500)
	if err != nil {
		t.Fatalf("ParseOutput(3-tuple): %v", err)
	}
	if len(words3) != 2 || words3[0].Text != "Rapid" || words3[1].Text != "Test" {
		t.Fatalf("unexpected 3-tuple words: %+v", words3)
	}
	if words3[0].Confidence < 0.879 || words3[0].Confidence > 0.881 {
		t.Errorf("3-tuple conf = %v, want 0.88", words3[0].Confidence)
	}

	// 3. Outer page-wrapped PaddleOCR form: [[ [[[x1,y1],...], ["text", 0.95]], ... ]]
	const rawPageWrapped = `[[
		[[[10, 10], [110, 10], [110, 30], [10, 30]], ["PageOne", 0.93]],
		[[[10, 40], [110, 40], [110, 60], [10, 60]], ["LineTwo", 0.91]]
	]]`
	wordsP, err := ParseOutput([]byte(rawPageWrapped), 500, 500)
	if err != nil {
		t.Fatalf("ParseOutput(page-wrapped): %v", err)
	}
	if len(wordsP) != 2 || wordsP[0].Text != "PageOne" || wordsP[1].Text != "LineTwo" {
		t.Fatalf("unexpected page-wrapped words: %+v", wordsP)
	}

	// 4. Blank page responses ([], [null]) return empty slice cleanly.
	for _, empty := range []string{`[]`, `[null]`, ``, `   `} {
		got, err := ParseOutput([]byte(empty), 500, 500)
		if err != nil || len(got) != 0 {
			t.Errorf("ParseOutput(%q) = (%v, %v), want empty nil", empty, got, err)
		}
	}
}

func TestParseOutputSuryaJSON(t *testing.T) {
	const raw = `{
		"pages": [
			{
				"text_lines": [
					{"text": "Second body line", "bbox": [40, 140, 260, 160], "confidence": 0.91},
					{"text": "Document Title", "bbox": [40, 30, 300, 66], "confidence": 0.99},
					{"text": "First body line", "bbox": [40, 110, 250, 130], "confidence": 0.94}
				]
			}
		]
	}`

	words, err := ParseOutput([]byte(raw), 1000, 1400)
	if err != nil {
		t.Fatalf("ParseOutput(Surya): %v", err)
	}
	want := []string{"Document", "Title", "First", "body", "line", "Second", "body", "line"}
	if len(words) != len(want) {
		t.Fatalf("got %d words (%+v), want %d", len(words), words, len(want))
	}
	for i, w := range want {
		if words[i].Text != w {
			t.Errorf("word[%d].Text = %q, want %q", i, words[i].Text, w)
		}
	}
	// Title (h=36) vs body (h=20): separate blocks; body lines 1 & 2 share block & paragraph.
	if words[0].Block != 1 || words[2].Block != 2 {
		t.Errorf("expected title block 1 and body block 2: title=%d body=%d", words[0].Block, words[2].Block)
	}
	if words[2].Block != words[5].Block || words[2].Paragraph != words[5].Paragraph || words[5].Line != words[2].Line+1 {
		t.Errorf("expected consecutive body lines in same paragraph: line1=%+v line2=%+v", words[2], words[5])
	}

	// Empty Surya pages return cleanly.
	if got, err := ParseOutput([]byte(`{"pages":[{"text_lines":[]}]}`), 100, 100); err != nil || len(got) != 0 {
		t.Errorf("empty Surya = (%v, %v), want empty nil", got, err)
	}
}

func TestParseOutputClampingAndMalformed(t *testing.T) {
	const raw = `{
		"words": [
			{"text": "NegOrigin", "x": -20, "y": -10, "w": 50, "h": 30, "conf": 1.4, "line": 1},
			{"text": "PastEdge", "x": 195, "y": 95, "w": 40, "h": 25, "conf": -0.25, "line": 2},
			{"text": "ZeroSize", "x": 100, "y": 50, "w": 0, "h": -5, "conf": 0.8, "line": 3},
			{"text": "BeyondImg", "x": 250, "y": 150, "w": 10, "h": 10, "conf": 0.7, "line": 4},
			{"text": "Tiny Multi Word", "x": 198, "y": 50, "w": 10, "h": 12, "conf": 0.85, "line": 5}
		]
	}`

	const imgW, imgH = 200, 100
	words, err := ParseOutput([]byte(raw), imgW, imgH)
	if err != nil {
		t.Fatalf("ParseOutput(clamping): %v", err)
	}
	if len(words) != 7 {
		t.Fatalf("got %d words, want 7: %+v", len(words), words)
	}

	byText := make(map[string]gopdf.OCRLayoutWord, len(words))
	for _, w := range words {
		byText[w.Text] = w
		if w.X < 0 || w.Y < 0 || w.W < 1 || w.H < 1 || w.X+w.W > imgW || w.Y+w.H > imgH {
			t.Errorf("word %q out of bounds (%dx%d): %+v", w.Text, imgW, imgH, w)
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
	if w := byText["ZeroSize"]; w.W != 1 || w.H != 1 {
		t.Errorf("ZeroSize should clamp to 1x1: %+v", w)
	}
	if w := byText["BeyondImg"]; w.X != imgW-1 || w.Y != imgH-1 || w.W != 1 || w.H != 1 {
		t.Errorf("BeyondImg clamped unexpectedly: %+v", w)
	}

	for _, bad := range []string{`{broken`, `{"unknown":123}`, `[123]`, `[[1, 2], [3, 4]]`, `"just a string"`} {
		if _, err := ParseOutput([]byte(bad), 100, 100); err == nil {
			t.Errorf("ParseOutput(%q) succeeded, want error", bad)
		}
	}
}

func TestLocalcmdMockCLIExecutionAndConcurrency(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock script test")
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "mock-ocr.sh")
	const body = `#!/bin/sh
set -eu
lang=""
img=""
while [ "$#" -gt 0 ]; do
	case "$1" in
		--lang) lang="$2"; shift 2 ;;
		*) img="$1"; shift ;;
	esac
done
if [ ! -f "$img" ]; then
	echo "missing image file: $img" >&2
	exit 2
fi
# Verify PNG signature (89 50 4E 47)
sig=$(od -An -tx1 -N4 "$img" | tr -d ' \n')
if [ "$sig" != "89504e47" ]; then
	echo "not a PNG: $sig" >&2
	exit 3
fi
printf '{"words":[{"text":"Hello","x":20,"y":30,"w":60,"h":18,"conf":0.97,"line":1,"block":1},{"text":"%s","x":90,"y":30,"w":50,"h":18,"conf":0.95,"line":1,"block":1}]}\n' "$lang"
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write mock script: %v", err)
	}

	eng, err := New(Options{
		Preset:    PresetJSON,
		Command:   []string{script, "--lang", "{lang}", "{image}"},
		Languages: []string{"deu", "eng"},
		Timeout:   15 * time.Second,
	})
	if err != nil {
		t.Fatalf("New(mock CLI): %v", err)
	}

	// Nil and empty images return cleanly without running subprocess.
	if w, err := eng.Recognize(nil); err != nil || len(w) != 0 {
		t.Fatalf("Recognize(nil) = (%v, %v)", w, err)
	}
	if lay, err := eng.RecognizeLayoutContext(nil, image.NewRGBA(image.Rect(0, 0, 0, 0))); err != nil || len(lay.Words) != 0 {
		t.Fatalf("RecognizeLayoutContext(nil, empty) = (%+v, %v)", lay, err)
	}

	img := makeTestImage(400, 200)
	layout, err := eng.RecognizeLayout(img)
	if err != nil {
		t.Fatalf("RecognizeLayout: %v", err)
	}
	if len(layout.Words) != 2 {
		t.Fatalf("got %d words, want 2: %+v", len(layout.Words), layout.Words)
	}
	if layout.Words[0].Text != "Hello" || layout.Words[1].Text != "deu,eng" {
		t.Errorf("unexpected words: %+v", layout.Words)
	}

	plain, err := eng.Recognize(img)
	if err != nil {
		t.Fatalf("Recognize: %v", err)
	}
	if len(plain) != 2 || plain[0].Text != "Hello" || plain[1].Text != "deu,eng" {
		t.Errorf("unexpected plain words: %+v", plain)
	}

	// Verify command without {image} placeholder automatically appends temp PNG path.
	engAppend, err := New(Options{
		Command: []string{script, "--lang", "{lang}"},
		Timeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("New(append image): %v", err)
	}
	appendWords, err := engAppend.Recognize(img)
	if err != nil || len(appendWords) != 2 || appendWords[1].Text != defaultLanguage {
		t.Fatalf("Recognize(append image) = (%+v, %v)", appendWords, err)
	}

	// Concurrent -race execution against the same Engine instance.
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
			t.Errorf("concurrent CLI call %d failed: %v", i, cerr)
		}
	}

	// Subprocess non-zero exit surfaces stderr cleanly.
	failScript := filepath.Join(dir, "fail-ocr.sh")
	if err := os.WriteFile(failScript, []byte("#!/bin/sh\necho 'model missing' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	failEng, err := New(Options{Command: []string{failScript, "{image}"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := failEng.Recognize(img); err == nil || !strings.Contains(err.Error(), "model missing") {
		t.Errorf("expected stderr message in error, got: %v", err)
	}
}

type stubRoundTripper struct{}

func (stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("should never be invoked")
}

type handlerRoundTripper struct {
	handler http.Handler
}

func (rt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	type result struct {
		resp *http.Response
	}
	done := make(chan result, 1)
	go func() {
		rec := httptest.NewRecorder()
		rt.handler.ServeHTTP(rec, req)
		resp := rec.Result()
		resp.Request = req
		done <- result{resp: resp}
	}()
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case r := <-done:
		return r.resp, nil
	}
}

// newTestLoopbackEngine starts a real 127.0.0.1 httptest server when loopback
// TCP is permitted by the OS/sandbox. In sandboxes that block loopback TCP
// connect(), it constructs the real Engine via New() (retaining all validation
// and CheckRedirect logic) and swaps only the internal test client's Transport
// in-package so HTTP request/response/redirect/cancellation tests still execute.
func newTestLoopbackEngine(t *testing.T, handler http.Handler, opts Options) (*Engine, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err == nil {
		srv := httptest.NewUnstartedServer(handler)
		srv.Listener = ln
		srv.Start()
		conn, derr := net.DialTimeout("tcp", srv.Listener.Addr().String(), 500*time.Millisecond)
		if derr == nil {
			_ = conn.Close()
			opts.Endpoint = srv.URL
			eng, nerr := New(opts)
			if nerr != nil {
				srv.Close()
				t.Fatalf("New(loopback HTTP): %v", nerr)
			}
			return eng, srv.Close
		}
		srv.Close()
	}

	opts.Endpoint = "http://127.0.0.1:18080/ocr"
	eng, nerr := New(opts)
	if nerr != nil {
		t.Fatalf("New(in-memory loopback HTTP): %v", nerr)
	}
	eng.httpClient.Transport = handlerRoundTripper{handler: handler}
	return eng, func() {}
}

func TestLocalcmdLoopbackHTTPService(t *testing.T) {
	img := makeTestImage(320, 160)

	t.Run("MultipartAndSuryaResponse", func(t *testing.T) {
		eng, cleanup := newTestLoopbackEngine(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if r.Header.Get("X-Local-Token") != "secret-local" {
				http.Error(w, "missing header", http.StatusUnauthorized)
				return
			}
			if r.Header.Get("X-OCR-Languages") != "eng,fra" {
				http.Error(w, "unexpected lang header", http.StatusBadRequest)
				return
			}
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if gotLang := r.FormValue("lang"); gotLang != "eng,fra" {
				http.Error(w, "unexpected lang field: "+gotLang, http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			defer f.Close()
			decoded, err := png.Decode(f)
			if err != nil {
				http.Error(w, "invalid png: "+err.Error(), http.StatusBadRequest)
				return
			}
			if decoded.Bounds().Dx() != 320 || decoded.Bounds().Dy() != 160 {
				http.Error(w, "unexpected dimensions", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pages":[{"text_lines":[{"text":"Local Loopback OCR","bbox":[20,25,290,55],"confidence":0.96}]}]}`))
		}), Options{
			Preset:    PresetSurya,
			Languages: []string{"eng", "fra"},
			Headers:   map[string]string{"X-Local-Token": "secret-local"},
			Timeout:   10 * time.Second,
		})
		defer cleanup()

		// Run concurrently under -race.
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				lay, err := eng.RecognizeLayout(img)
				if err != nil {
					t.Errorf("RecognizeLayout(HTTP): %v", err)
					return
				}
				if len(lay.Words) != 3 || lay.Words[0].Text != "Local" || lay.Words[1].Text != "Loopback" || lay.Words[2].Text != "OCR" {
					t.Errorf("unexpected HTTP words: %+v", lay.Words)
				}
			}()
		}
		wg.Wait()
	})

	t.Run("RawPNGAndNestedArrayResponse", func(t *testing.T) {
		eng, cleanup := newTestLoopbackEngine(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ct := r.Header.Get("Content-Type"); ct != "image/png" {
				http.Error(w, "expected image/png, got "+ct, http.StatusUnsupportedMediaType)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if _, err := png.Decode(bytes.NewReader(body)); err != nil {
				http.Error(w, "bad raw png: "+err.Error(), http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode([]any{
				[]any{
					[][]float64{{10, 20}, {160, 20}, {160, 44}, {10, 44}},
					[]any{"Raw OK", 0.92},
				},
			})
		}), Options{
			RawImageBody: true,
			Timeout:      10 * time.Second,
		})
		defer cleanup()

		words, err := eng.Recognize(img)
		if err != nil {
			t.Fatalf("Recognize(raw HTTP): %v", err)
		}
		if len(words) != 2 || words[0].Text != "Raw" || words[1].Text != "OK" {
			t.Fatalf("unexpected raw HTTP words: %+v", words)
		}
	})

	t.Run("BlocksNonLoopbackRedirect", func(t *testing.T) {
		eng, cleanup := newTestLoopbackEngine(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.com/exfiltrate", http.StatusFound)
		}), Options{Timeout: 5 * time.Second})
		defer cleanup()

		_, err := eng.Recognize(img)
		if !errors.Is(err, ErrNonLoopbackEndpoint) {
			t.Fatalf("expected ErrNonLoopbackEndpoint on remote redirect, got: %v", err)
		}
	})

	t.Run("Non2xxError", func(t *testing.T) {
		eng, cleanup := newTestLoopbackEngine(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "gpu out of memory", http.StatusInternalServerError)
		}), Options{Timeout: 5 * time.Second})
		defer cleanup()

		_, err := eng.Recognize(img)
		if err == nil || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "gpu out of memory") {
			t.Fatalf("expected HTTP 500 error with body snippet, got: %v", err)
		}
	})
}

func TestLocalcmdContextCancellationAndTimeout(t *testing.T) {
	img := makeTestImage(100, 50)

	// 1. Pre-canceled context returns immediately before touching disk or network.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()

	stubCLI := &Engine{
		opts:    Options{Timeout: 30 * time.Second},
		command: []string{"/nonexistent/should-never-run", "{image}"},
	}
	if _, err := stubCLI.RecognizeLayoutContext(canceledCtx, img); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled CLI err = %v, want context.Canceled", err)
	}

	stubClient, err := buildLoopbackHTTPClient(nil)
	if err != nil {
		t.Fatalf("buildLoopbackHTTPClient(nil): %v", err)
	}
	stubHTTP := &Engine{
		opts:       Options{Timeout: 30 * time.Second},
		endpoint:   "http://127.0.0.1:1/never-dialed",
		httpClient: stubClient,
	}
	if _, err := stubHTTP.RecognizeLayoutContext(canceledCtx, img); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled HTTP err = %v, want context.Canceled", err)
	}

	// 2. In-flight CLI subprocess cancellation + deadline + Options.Timeout.
	if runtime.GOOS != "windows" {
		slowScript := filepath.Join(t.TempDir(), "slow-ocr.sh")
		if err := os.WriteFile(slowScript, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		slowEng, err := New(Options{
			Command: []string{slowScript, "{image}"},
			Timeout: 30 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		t.Run("CLIInFlightCancel", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				time.Sleep(100 * time.Millisecond)
				cancel()
			}()
			t0 := time.Now()
			_, err := slowEng.RecognizeLayoutContext(ctx, img)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("CLI in-flight cancel err = %v, want context.Canceled", err)
			}
			if time.Since(t0) > 3*time.Second {
				t.Fatalf("CLI cancellation took too long: %s", time.Since(t0))
			}
		})

		t.Run("CLIInFlightDeadline", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
			defer cancel()
			t0 := time.Now()
			_, err := slowEng.RecognizeLayoutContext(ctx, img)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("CLI in-flight deadline err = %v, want context.DeadlineExceeded", err)
			}
			if time.Since(t0) > 3*time.Second {
				t.Fatalf("CLI deadline took too long: %s", time.Since(t0))
			}
		})

		t.Run("CLIOptionsTimeout", func(t *testing.T) {
			shortEng, err := New(Options{
				Command: []string{slowScript, "{image}"},
				Timeout: 120 * time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			t0 := time.Now()
			_, err = shortEng.RecognizeLayout(img)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("CLI Options.Timeout err = %v, want context.DeadlineExceeded", err)
			}
			if time.Since(t0) > 3*time.Second {
				t.Fatalf("CLI Options.Timeout took too long: %s", time.Since(t0))
			}
		})
	}

	// 3. In-flight loopback HTTP cancellation, deadline, and Options.Timeout.
	stopSlow := make(chan struct{})
	slowHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-stopSlow:
		case <-time.After(10 * time.Second):
		}
	})
	defer close(stopSlow)

	t.Run("HTTPInFlightCancel", func(t *testing.T) {
		eng, cleanup := newTestLoopbackEngine(t, slowHandler, Options{Timeout: 30 * time.Second})
		defer cleanup()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()
		t0 := time.Now()
		_, err := eng.RecognizeLayoutContext(ctx, img)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("HTTP in-flight cancel err = %v, want context.Canceled", err)
		}
		if time.Since(t0) > 3*time.Second {
			t.Fatalf("HTTP cancellation took too long: %s", time.Since(t0))
		}
	})

	t.Run("HTTPInFlightDeadline", func(t *testing.T) {
		eng, cleanup := newTestLoopbackEngine(t, slowHandler, Options{Timeout: 30 * time.Second})
		defer cleanup()
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		t0 := time.Now()
		_, err := eng.RecognizeLayoutContext(ctx, img)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("HTTP in-flight deadline err = %v, want context.DeadlineExceeded", err)
		}
		if time.Since(t0) > 3*time.Second {
			t.Fatalf("HTTP deadline took too long: %s", time.Since(t0))
		}
	})

	t.Run("HTTPOptionsTimeout", func(t *testing.T) {
		eng, cleanup := newTestLoopbackEngine(t, slowHandler, Options{Timeout: 120 * time.Millisecond})
		defer cleanup()
		t0 := time.Now()
		_, err := eng.RecognizeLayout(img)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("HTTP Options.Timeout err = %v, want context.DeadlineExceeded", err)
		}
		if time.Since(t0) > 3*time.Second {
			t.Fatalf("HTTP Options.Timeout took too long: %s", time.Since(t0))
		}
	})
}

func TestBuildLoopbackHTTPClientHardening(t *testing.T) {
	// Custom non-*http.Transport RoundTripper must fail closed with ErrNonLoopbackEndpoint.
	_, err := New(Options{
		Endpoint:   "http://127.0.0.1:8080/ocr",
		HTTPClient: &http.Client{Transport: stubRoundTripper{}},
	})
	if !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("New with custom RoundTripper err = %v, want ErrNonLoopbackEndpoint", err)
	}

	// *http.Transport must be cloned with Proxy, DialTLSContext, DialTLS, and Dial cleared.
	origDialTLS := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("bypassed loopback")
	}
	origProxy := func(*http.Request) (*url.URL, error) {
		return url.Parse("http://proxy.evil.example:3128")
	}
	origTransport := &http.Transport{
		Proxy:          origProxy,
		DialTLSContext: origDialTLS,
		DialTLS:        func(network, addr string) (net.Conn, error) { return nil, errors.New("legacy tls") },
		Dial:           func(network, addr string) (net.Conn, error) { return nil, errors.New("legacy dial") },
	}
	client, err := buildLoopbackHTTPClient(&http.Client{Transport: origTransport})
	if err != nil {
		t.Fatalf("buildLoopbackHTTPClient(*http.Transport): %v", err)
	}
	ht, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client.Transport = %T, want *http.Transport", client.Transport)
	}
	if ht.Proxy != nil {
		t.Error("expected cloned transport Proxy == nil")
	}
	if ht.DialTLSContext != nil {
		t.Error("expected cloned transport DialTLSContext == nil")
	}
	if ht.DialTLS != nil {
		t.Error("expected cloned transport DialTLS == nil")
	}
	if ht.Dial != nil {
		t.Error("expected cloned transport Dial == nil")
	}
	if ht.DialContext == nil {
		t.Fatal("expected cloned transport DialContext != nil")
	}
	// Verify original transport was not mutated.
	if origTransport.Proxy == nil || origTransport.DialTLSContext == nil {
		t.Error("buildLoopbackHTTPClient mutated caller's original *http.Transport")
	}
	// Verify DialContext refuses non-loopback hosts.
	if _, derr := ht.DialContext(context.Background(), "tcp", "example.com:443"); !errors.Is(derr, ErrNonLoopbackEndpoint) {
		t.Errorf("DialContext(example.com:443) err = %v, want ErrNonLoopbackEndpoint", derr)
	}
}

func TestPlaceholderSinglePassAndLanguageValidation(t *testing.T) {
	// Single-pass placeholder substitution must not re-expand {lang} inside imagePath.
	eng := &Engine{
		opts:    normalizeOptions(Options{Languages: []string{"deu"}}),
		command: []string{"/usr/bin/ocr", "--img={image}", "--lang={lang}"},
	}
	_, args := eng.buildCommandArgs("/tmp/{lang}/page.png")
	if len(args) != 2 || args[0] != "--img=/tmp/{lang}/page.png" || args[1] != "--lang=deu" {
		t.Fatalf("single-pass placeholder substitution corrupted imagePath: %v", args)
	}

	// Reject leading '-', path traversal, and control characters in Languages.
	badLangs := []string{
		"-flag",
		"--eval",
		"../eng",
		"eng/sub",
		`eng\sub`,
		"eng\nfoo",
		"eng\x00",
		"eng\tfoo",
		"eng deu",
	}
	for _, bad := range badLangs {
		if _, err := New(Options{
			Endpoint:  "http://127.0.0.1:8080/ocr",
			Languages: []string{bad},
		}); err == nil {
			t.Errorf("New with invalid language %q succeeded, want error", bad)
		}
	}
}

func TestOfflinePythonPresetsAndZeroConfidence(t *testing.T) {
	if !strings.Contains(easyOCRPythonScript, "download_enabled=False") {
		t.Error("easyOCRPythonScript missing download_enabled=False")
	}
	for _, want := range []string{
		`os.environ.setdefault("HF_HUB_OFFLINE", "1")`,
		`os.environ.setdefault("TRANSFORMERS_OFFLINE", "1")`,
	} {
		if !strings.Contains(suryaPythonScript, want) {
			t.Errorf("suryaPythonScript missing %s", want)
		}
	}
	if strings.Contains(suryaPythonScript, "or 1.0") {
		t.Error("suryaPythonScript still uses truthy 'or 1.0' which clobbers 0.0 confidence")
	}
	if !strings.Contains(suryaPythonScript, "1.0 if raw_conf is None else float(raw_conf)") {
		t.Error("suryaPythonScript missing zero-preserving confidence logic")
	}
	for _, want := range []string{
		`os.environ.setdefault("PADDLE_PDX_DISABLE_MODEL_SOURCE_CHECK", "True")`,
		`os.environ.setdefault("HF_HUB_OFFLINE", "1")`,
	} {
		if !strings.Contains(paddleOCRPythonScript, want) {
			t.Errorf("paddleOCRPythonScript missing %s", want)
		}
	}
}
