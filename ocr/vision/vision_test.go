package vision

import (
	"bytes"
	"context"
	"errors"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

func TestParseVisionJSONAndHierarchy(t *testing.T) {
	// Deliberately provide observations in reverse vertical order and out-of-order
	// X coordinates within a line to verify deterministic reading-order sorting
	// and Block/Paragraph/Line/WordNum assignment.
	const raw = `{
		"words": [
			{"text": "paragraph", "x": 180, "y": 260, "w": 90, "h": 18, "conf": 0.94, "line": 3, "word": 2},
			{"text": "Second", "x": 60, "y": 260, "w": 75, "h": 18, "conf": 0.96, "line": 3, "word": 1},
			{"text": "Report", "x": 190, "y": 40, "w": 110, "h": 34, "conf": 0.99, "line": 1, "word": 2},
			{"text": "Annual", "x": 60, "y": 40, "w": 115, "h": 34, "conf": 0.98, "line": 1, "word": 1},
			{"text": "First", "x": 60, "y": 140, "w": 55, "h": 18, "conf": 0.95, "line": 2, "word": 1},
			{"text": "line", "x": 125, "y": 140, "w": 45, "h": 18, "conf": 0.92, "line": 2, "word": 2},
			{"text": "   ", "x": 10, "y": 10, "w": 10, "h": 10, "conf": 0.5, "line": 2, "word": 3}
		]
	}`

	words, err := parseVisionJSON([]byte(raw), 1000, 1400)
	if err != nil {
		t.Fatalf("parseVisionJSON: %v", err)
	}
	if len(words) != 6 {
		t.Fatalf("got %d words, want 6: %+v", len(words), words)
	}

	wantTexts := []string{"Annual", "Report", "First", "line", "Second", "paragraph"}
	for i, want := range wantTexts {
		if words[i].Text != want {
			t.Errorf("word[%d].Text = %q, want %q", i, words[i].Text, want)
		}
	}

	// Heading (line 1) must be in an earlier block than body lines, and heading Y < body Y.
	if words[0].Y >= words[2].Y || words[2].Y >= words[4].Y {
		t.Errorf("expected strictly increasing Y across lines: %d, %d, %d",
			words[0].Y, words[2].Y, words[4].Y)
	}
	if words[0].Block != words[1].Block || words[0].WordNum != 1 || words[1].WordNum != 2 {
		t.Errorf("heading hierarchy mismatch: %+v / %+v", words[0], words[1])
	}
	if words[2].Block == words[0].Block {
		t.Errorf("expected heading and body to be in distinct blocks: heading=%d body=%d",
			words[0].Block, words[2].Block)
	}
	if words[4].Block == words[2].Block && words[4].Paragraph == words[2].Paragraph {
		t.Errorf("expected large vertical gap between body paragraphs to split block or paragraph: %+v vs %+v",
			words[2], words[4])
	}
}

func TestParseVisionJSONClamping(t *testing.T) {
	const raw = `{
		"words": [
			{"text": "NegOrigin", "x": -20, "y": -10, "w": 50, "h": 30, "conf": 1.4, "line": 1, "word": 1},
			{"text": "PastEdge", "x": 195, "y": 95, "w": 40, "h": 25, "conf": -0.25, "line": 2, "word": 1},
			{"text": "ZeroSize", "x": 100, "y": 50, "w": 0, "h": -5, "conf": 0.8, "line": 3, "word": 1},
			{"text": "BeyondImg", "x": 250, "y": 150, "w": 10, "h": 10, "conf": 0.7, "line": 4, "word": 1}
		]
	}`

	const imgW, imgH = 200, 100
	words, err := parseVisionJSON([]byte(raw), imgW, imgH)
	if err != nil {
		t.Fatalf("parseVisionJSON: %v", err)
	}
	if len(words) != 4 {
		t.Fatalf("got %d words, want 4", len(words))
	}

	byText := make(map[string]gopdf.OCRLayoutWord, len(words))
	for _, w := range words {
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
	if w := byText["ZeroSize"]; w.W != 1 || w.H != 1 {
		t.Errorf("ZeroSize should clamp to min 1x1: %+v", w)
	}
	if w := byText["BeyondImg"]; w.X != imgW-1 || w.Y != imgH-1 || w.W != 1 || w.H != 1 {
		t.Errorf("BeyondImg clamped unexpectedly: %+v", w)
	}
}

func TestParseVisionJSONEmptyAndMalformed(t *testing.T) {
	if words, err := parseVisionJSON(nil, 100, 100); err != nil || len(words) != 0 {
		t.Errorf("empty bytes gave (%v, %v)", words, err)
	}
	if words, err := parseVisionJSON([]byte(`{"words":[]}`), 100, 100); err != nil || len(words) != 0 {
		t.Errorf("empty array gave (%v, %v)", words, err)
	}
	if _, err := parseVisionJSON([]byte(`{broken`), 100, 100); err == nil {
		t.Error("expected error on malformed JSON")
	}
}

func TestBuildArgsAndNormalizeOptions(t *testing.T) {
	e := &Engine{
		opts: normalizeOptions(Options{
			Languages:                 []string{" en-US ", "", "de-DE"},
			Fast:                      true,
			DisableLanguageCorrection: true,
			MinimumTextHeight:         0.025,
		}),
	}
	if e.opts.Timeout != defaultTimeout {
		t.Errorf("default timeout = %v, want %v", e.opts.Timeout, defaultTimeout)
	}
	args := e.buildArgs("/tmp/sample.png")
	joined := strings.Join(args, " ")
	for _, want := range []string{"/tmp/sample.png", "--fast", "--no-correction", "--min-height", "--langs en-US,de-DE"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q missing %q", joined, want)
		}
	}
}

func renderTestDocumentPDF(t *testing.T) ([]byte, image.Image) {
	t.Helper()
	doc := gopdf.New()
	p := doc.AddPageSize(gopdf.A4)

	p.SetFillColor(gopdf.Black)
	p.SetFont(gopdf.HelveticaBold, 22)
	p.Text(54, 72, "QUARTERLY FINANCIAL SUMMARY")

	p.SetFont(gopdf.Helvetica, 12)
	p.Text(54, 150, "Prepared for Ada Lovelace at the London Engineering Office.")
	p.Text(54, 172, "Reference number INV-2026-8841 covers local layout analysis.")

	p.SetFont(gopdf.Helvetica, 12)
	p.Text(54, 240, "All optical character recognition executes strictly on device.")

	var pdfBuf bytes.Buffer
	if _, err := doc.WriteTo(&pdfBuf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	r, err := gopdf.NewReader(pdfBuf.Bytes())
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	img, err := r.RenderPage(0, gopdf.RenderOpts{
		DPI:            150,
		IncludeText:    true,
		IncludeVector:  true,
		SubstituteFont: gopdf.SystemFonts(),
	})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	return pdfBuf.Bytes(), img
}

func TestVisionHelperCompilesZeroWarnings(t *testing.T) {
	if runtime.GOOS != "darwin" || !isExecutableFile(clangPath) {
		t.Skip("macOS clang not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "vision.m")
	bin := filepath.Join(dir, "vision-helper")
	if err := os.WriteFile(src, []byte(visionObjCSource), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(clangPath,
		"-fobjc-arc",
		"-O2",
		"-Wall",
		"-Wextra",
		"-framework", "Foundation",
		"-framework", "Vision",
		"-framework", "CoreGraphics",
		"-framework", "ImageIO",
		src,
		"-o", bin,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("clang failed: %v\n%s", err, out)
	}
	if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
		t.Errorf("expected zero clang warnings/output, got:\n%s", trimmed)
	}
}

func skipIfSandboxBlocksIOSurface(t *testing.T, err error) {
	t.Helper()
	if err != nil && (strings.Contains(err.Error(), "Failed to create CVPixelBuffer") ||
		strings.Contains(err.Error(), "IOSurface")) {
		t.Skipf("macOS Apple Vision requires IOSurface access blocked by current sandbox: %v", err)
	}
}

func TestVisionRealMacOSRecognition(t *testing.T) {
	if !Available() {
		t.Skip("Apple Vision OCR is not available on this host")
	}

	cacheDir := t.TempDir()

	// Exercise concurrent New() calls sharing a cold cache directory under -race.
	var wg sync.WaitGroup
	engines := make([]*Engine, 4)
	errs := make([]error, 4)
	for i := range engines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			engines[idx], errs[idx] = New(Options{
				Languages: []string{"en-US"},
				CacheDir:  cacheDir,
				Timeout:   30 * time.Second,
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent New[%d]: %v", i, err)
		}
	}
	eng := engines[0]

	// Nil and empty images return empty results cleanly.
	if words, err := eng.Recognize(nil); err != nil || len(words) != 0 {
		t.Fatalf("Recognize(nil) = (%v, %v)", words, err)
	}
	if lay, err := eng.RecognizeLayout(image.NewRGBA(image.Rect(0, 0, 0, 0))); err != nil || len(lay.Words) != 0 {
		t.Fatalf("RecognizeLayout(empty) = (%v, %v)", lay, err)
	}

	// Blank white image returns no spurious words.
	blank := image.NewRGBA(image.Rect(0, 0, 200, 100))
	for i := range blank.Pix {
		blank.Pix[i] = 0xFF
	}
	if lay, err := eng.RecognizeLayout(blank); err != nil {
		skipIfSandboxBlocksIOSurface(t, err)
		t.Fatalf("RecognizeLayout(blank): %v", err)
	} else if len(lay.Words) != 0 {
		t.Errorf("expected 0 words on blank image, got %+v", lay.Words)
	}

	_, pageImg := renderTestDocumentPDF(t)
	layout, err := eng.RecognizeLayout(pageImg)
	if err != nil {
		t.Fatalf("RecognizeLayout: %v", err)
	}
	if len(layout.Words) < 15 {
		t.Fatalf("expected >= 15 words, got %d: %+v", len(layout.Words), layout.Words)
	}

	b := pageImg.Bounds()
	var full strings.Builder
	headingY := -1
	bodyY := -1
	for _, w := range layout.Words {
		if w.X < 0 || w.Y < 0 || w.W < 1 || w.H < 1 || w.X+w.W > b.Dx() || w.Y+w.H > b.Dy() {
			t.Errorf("word %q out of image bounds %v: %+v", w.Text, b, w)
		}
		if w.Block <= 0 || w.Paragraph <= 0 || w.Line <= 0 || w.WordNum <= 0 {
			t.Errorf("word %q missing 1-based layout IDs: %+v", w.Text, w)
		}
		if full.Len() > 0 {
			full.WriteByte(' ')
		}
		full.WriteString(w.Text)
		if strings.EqualFold(w.Text, "QUARTERLY") && headingY < 0 {
			headingY = w.Y
		}
		if strings.EqualFold(w.Text, "Lovelace") && bodyY < 0 {
			bodyY = w.Y
		}
	}

	gotText := full.String()
	for _, want := range []string{"QUARTERLY", "FINANCIAL", "SUMMARY", "Ada", "Lovelace", "London", "INV-2026-8841", "optical", "device"} {
		if !strings.Contains(strings.ToLower(gotText), strings.ToLower(want)) {
			t.Errorf("recognized text missing %q; got:\n%s", want, gotText)
		}
	}
	if headingY < 0 || bodyY < 0 {
		t.Fatalf("failed to locate heading (%d) or body (%d) words", headingY, bodyY)
	}
	if headingY >= bodyY {
		t.Errorf("expected top-left coordinates with heading Y (%d) < body Y (%d)", headingY, bodyY)
	}

	// Verify Recognize() returns matching plain OCRWord list.
	plain, err := eng.Recognize(pageImg)
	if err != nil {
		t.Fatalf("Recognize: %v", err)
	}
	if len(plain) != len(layout.Words) {
		t.Errorf("Recognize len=%d != RecognizeLayout len=%d", len(plain), len(layout.Words))
	}

	// Verify context cancellation is respected immediately.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = eng.RecognizeLayoutContext(canceledCtx, pageImg)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

func TestVisionConvertScannedBytesEndToEnd(t *testing.T) {
	if !Available() {
		t.Skip("Apple Vision OCR is not available on this host")
	}

	_, scanImg := renderTestDocumentPDF(t)

	// Wrap rendered page as an image-only scanned PDF with zero extractable text.
	scanDoc := gopdf.New()
	sp := scanDoc.AddPageSize(gopdf.A4)
	imObj, err := scanDoc.AddImage(scanImg)
	if err != nil {
		t.Fatalf("AddImage: %v", err)
	}
	sp.DrawImage(imObj, 0, 0, sp.Width(), sp.Height())
	var scanBuf bytes.Buffer
	if _, err := scanDoc.WriteTo(&scanBuf); err != nil {
		t.Fatalf("WriteTo scan PDF: %v", err)
	}

	rBefore, err := gopdf.NewReader(scanBuf.Bytes())
	if err != nil {
		t.Fatalf("NewReader before: %v", err)
	}
	if beforeTxt, _ := rBefore.PageText(0); strings.TrimSpace(beforeTxt) != "" {
		t.Fatalf("expected 0 text before conversion, got %q", beforeTxt)
	}

	eng, err := New(Options{
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("vision.New: %v", err)
	}
	defer eng.Close()

	outBytes, report, err := gopdf.ConvertScannedBytes(scanBuf.Bytes(), gopdf.ScanConvertOptions{
		Mode: gopdf.ConvertEditable,
		OCR:  eng,
		DPI:  150,
	})
	if err != nil {
		skipIfSandboxBlocksIOSurface(t, err)
		t.Fatalf("ConvertScannedBytes: %v", err)
	}
	if !report.Verified {
		t.Errorf("expected report.Verified == true, got %+v", report)
	}
	if report.TotalWords < 15 {
		t.Errorf("expected >= 15 converted words, got %+v", report)
	}

	rAfter, err := gopdf.NewReader(outBytes)
	if err != nil {
		t.Fatalf("NewReader after: %v", err)
	}
	afterTxt, err := rAfter.PageText(0)
	if err != nil {
		t.Fatalf("PageText after: %v", err)
	}
	for _, want := range []string{"QUARTERLY", "FINANCIAL", "Ada", "Lovelace", "INV-2026-8841", "optical"} {
		if !strings.Contains(strings.ToLower(afterTxt), strings.ToLower(want)) {
			t.Errorf("converted PageText missing %q; full text:\n%s", want, afterTxt)
		}
	}
}

func TestDefaultCacheDirsExcludesTempDir(t *testing.T) {
	predictableTmp := filepath.Join(os.TempDir(), cacheSubdir)
	for _, dir := range defaultCacheDirs() {
		if filepath.Clean(dir) == filepath.Clean(predictableTmp) {
			t.Fatalf("defaultCacheDirs() returned predictable shared temp path %q", dir)
		}
	}

	// Even when HOME / XDG_CACHE_HOME cannot yield a user cache dir, never fall
	// back to predictable os.TempDir()/gopdf-vision.
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	for _, dir := range defaultCacheDirs() {
		if filepath.Clean(dir) == filepath.Clean(predictableTmp) {
			t.Fatalf("defaultCacheDirs() with empty HOME returned predictable temp path %q", dir)
		}
	}
}

func TestValidateSecureCacheAndBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission and symlink validation tests")
	}

	root := t.TempDir()

	// Valid 0o700 dir + 0o700 regular executable passes.
	goodDir := filepath.Join(root, "good")
	if err := os.Mkdir(goodDir, 0o700); err != nil {
		t.Fatal(err)
	}
	goodBin := filepath.Join(goodDir, helperBinaryName())
	if err := os.WriteFile(goodBin, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := validateSecureBinary(goodBin); err != nil {
		t.Fatalf("valid 0700 dir/bin rejected: %v", err)
	}

	// Symlinked directory must be rejected.
	linkDir := filepath.Join(root, "linkdir")
	if err := os.Symlink(goodDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := validateSecureDir(linkDir); err == nil {
		t.Error("expected symlinked cache dir to be rejected")
	}
	if err := validateSecureBinary(filepath.Join(linkDir, helperBinaryName())); err == nil {
		t.Error("expected binary inside symlinked cache dir to be rejected")
	}

	// Symlinked binary must be rejected.
	symBinDir := filepath.Join(root, "symbindir")
	if err := os.Mkdir(symBinDir, 0o700); err != nil {
		t.Fatal(err)
	}
	symBin := filepath.Join(symBinDir, helperBinaryName())
	if err := os.Symlink(goodBin, symBin); err != nil {
		t.Fatal(err)
	}
	if err := validateSecureBinary(symBin); err == nil {
		t.Error("expected symlinked helper binary to be rejected")
	}
	if _, _, err := ensureHelperBinary(symBinDir); err == nil {
		t.Error("ensureHelperBinary accepted symlinked helper binary in explicit cache dir")
	}

	// Group-writable or world-writable directory must be rejected.
	for _, perm := range []os.FileMode{0o770, 0o777} {
		badDir := filepath.Join(root, "baddir-"+perm.String())
		if err := os.Mkdir(badDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(badDir, perm); err != nil {
			t.Fatal(err)
		}
		if err := validateSecureDir(badDir); err == nil {
			t.Errorf("expected dir mode %#o to be rejected", perm)
		}
		if _, _, err := ensureHelperBinary(badDir); err == nil {
			t.Errorf("ensureHelperBinary accepted cache dir with mode %#o", perm)
		}
	}

	// Group-writable or world-writable binary must be rejected.
	for _, perm := range []os.FileMode{0o770, 0o777} {
		dir := filepath.Join(root, "badbin-"+perm.String())
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(dir, helperBinaryName())
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(bin, perm); err != nil {
			t.Fatal(err)
		}
		if err := validateSecureBinary(bin); err == nil {
			t.Errorf("expected binary mode %#o to be rejected", perm)
		}
		if _, _, err := ensureHelperBinary(dir); err == nil {
			t.Errorf("ensureHelperBinary accepted binary with mode %#o", perm)
		}
	}
}

func TestEphemeralCacheFallbackAndClose(t *testing.T) {
	if runtime.GOOS != "darwin" || !isExecutableFile(clangPath) {
		t.Skip("macOS clang required")
	}

	// Point HOME to a regular file so os.UserCacheDir()/gopdf-vision cannot be created.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", blocker)

	eng, err := New(Options{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("New with unwritable UserCacheDir failed: %v", err)
	}
	if eng.ephemeralDir == "" {
		t.Fatal("expected ephemeralDir to be populated when UserCacheDir is unwritable")
	}
	ephDir := eng.ephemeralDir
	dirInfo, err := os.Lstat(ephDir)
	if err != nil {
		t.Fatalf("Lstat ephemeralDir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("ephemeralDir mode = %#o, want 0700", dirInfo.Mode().Perm())
	}
	binInfo, err := os.Lstat(eng.helperPath)
	if err != nil {
		t.Fatalf("Lstat helperPath: %v", err)
	}
	if binInfo.Mode().Perm() != 0o700 {
		t.Errorf("helperPath mode = %#o, want 0700", binInfo.Mode().Perm())
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	if _, err := os.Stat(ephDir); !os.IsNotExist(err) {
		t.Errorf("expected ephemeralDir %q removed after Close(), got err=%v", ephDir, err)
	}
	// Second Close is a safe no-op.
	if err := eng.Close(); err != nil {
		t.Fatalf("second Close(): %v", err)
	}
}

func TestLimitedBufferCapsOutput(t *testing.T) {
	lb := newLimitedBuffer(8)
	n, err := lb.Write([]byte("12345"))
	if err != nil || n != 5 || lb.Truncated() {
		t.Fatalf("first write: n=%d err=%v trunc=%v", n, err, lb.Truncated())
	}
	n, err = lb.Write([]byte("67890abcdef"))
	if err != nil || n != 11 || !lb.Truncated() {
		t.Fatalf("second write: n=%d err=%v trunc=%v", n, err, lb.Truncated())
	}
	if lb.String() != "12345678" {
		t.Fatalf("buffer = %q, want %q", lb.String(), "12345678")
	}
}
