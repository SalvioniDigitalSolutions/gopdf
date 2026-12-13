// Package tesseract reads the text in an image by running the tesseract
// command, for use with gopdf's redaction.
//
// It is a separate package so the library itself stays free of anything
// outside the standard library: nothing here is imported unless you ask
// for it, and what it needs is a binary on the machine rather than a Go
// dependency.
//
//	engine, err := tesseract.New(tesseract.Options{Languages: []string{"eng"}})
//	if err != nil {
//	    log.Fatal(err) // tesseract is not installed
//	}
//	rd := gopdf.Redact(r)
//	rd.SetOCR(engine)
//	rd.Text("Ada Lovelace")
//
// Install it with your package manager: `brew install tesseract`,
// `apt install tesseract-ocr`. Extra languages come as separate packages.
package tesseract

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

const (
	maxStdoutBytes = 64 << 20 // 64 MiB safety cap on tesseract stdout
	maxStderrBytes = 2 << 20  // 2 MiB safety cap on tesseract stderr
	maxTSVLineSize = 16 << 20 // 16 MiB max TSV line length
)

// Options configures the engine.
type Options struct {
	// Binary is the command to run. It defaults to "tesseract", found on
	// PATH.
	Binary string
	// Languages are the trained models to use, most likely first, for
	// example {"eng"} or {"deu", "fra"}. It defaults to {"eng"}.
	// Including "auto" enables automatic script detection and local model
	// selection: a Latin page is read with "script/Latin" when it is
	// installed (accents included), and a Han page, or one whose script
	// detection is unsure, is read with each candidate model, keeping the
	// most confident reading. Script models may also be named directly,
	// as "script/Latin".
	Languages []string
	// PageSegMode is tesseract's --psm. The default, 3, suits a page of
	// mixed text; 6 treats the image as one block, 11 as scattered text.
	PageSegMode int
	// DPI hints the image resolution (--dpi) to tesseract when > 0. A
	// resolution the caller gives for one image (gopdf.WithOCRImageDPI, as
	// the scan converter does for every page) takes precedence.
	DPI int
	// DetectOrientation enables OSD (--psm 0) detection during
	// RecognizeLayout when requested.
	DetectOrientation bool
	// AutoLanguage enables OSD script detection (--psm 0) before full
	// recognition and automatically selects matching installed local
	// traineddata models. Also activated whenever Languages contains "auto".
	AutoLanguage bool
	// Timeout bounds a single call. It defaults to two minutes.
	Timeout time.Duration
}

// Engine reads text by running tesseract.
type Engine struct {
	opts Options

	langsMu          sync.Mutex
	installedLangs   []string
	installedLangsOK bool
}

var (
	_ gopdf.OCREngine                   = (*Engine)(nil)
	_ gopdf.LayoutOCREngine             = (*Engine)(nil)
	_ gopdf.ContextOCREngine            = (*Engine)(nil)
	_ gopdf.OrientationOCREngine        = (*Engine)(nil)
	_ gopdf.ContextOrientationOCREngine = (*Engine)(nil)
	_ gopdf.ScriptOCREngine             = (*Engine)(nil)
	_ gopdf.ContextScriptOCREngine      = (*Engine)(nil)
	_ gopdf.OCRCropRecognizer           = (*Engine)(nil)
	_ gopdf.ScriptHintOCREngine         = (*Engine)(nil)
)

// New checks that tesseract can be run and returns an engine.
//
// The check happens here rather than at the first image, so a missing
// binary is reported while the caller is still deciding what to do
// instead — not half way through redacting a document.
func New(opts Options) (*Engine, error) {
	if opts.Binary == "" {
		opts.Binary = "tesseract"
	}
	if len(opts.Languages) == 0 {
		opts.Languages = []string{"eng"}
	} else {
		if err := validateLanguages(opts.Languages); err != nil {
			return nil, err
		}
		langs := make([]string, len(opts.Languages))
		copy(langs, opts.Languages)
		opts.Languages = langs
	}
	if opts.PageSegMode == 0 {
		opts.PageSegMode = 3
	}
	if opts.Timeout == 0 {
		opts.Timeout = 2 * time.Minute
	}
	path, err := exec.LookPath(opts.Binary)
	if err != nil {
		return nil, fmt.Errorf("tesseract: %q is not on PATH; install it with "+
			"your package manager (brew install tesseract, apt install "+
			"tesseract-ocr)", opts.Binary)
	}
	opts.Binary = path
	return &Engine{opts: opts}, nil
}

// Available reports whether tesseract can be run, for a caller that would
// rather degrade than fail.
func Available() bool {
	_, err := exec.LookPath("tesseract")
	return err == nil
}

// InstalledLanguages returns the traineddata language codes installed for this
// tesseract binary (via `<Binary> --list-langs`). Successful results are cached
// per Engine instance; transient errors are not cached so subsequent calls may
// retry.
func (e *Engine) InstalledLanguages() ([]string, error) {
	return e.installedLanguagesContext(context.Background())
}

func (e *Engine) installedLanguagesContext(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	e.langsMu.Lock()
	if e.installedLangsOK {
		cp := make([]string, len(e.installedLangs))
		copy(cp, e.installedLangs)
		e.langsMu.Unlock()
		return cp, nil
	}
	e.langsMu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runCtx, cancel := e.withTimeout(ctx)
	defer cancel()

	cmd := e.command(runCtx, "--list-langs")
	cmd.WaitDelay = 250 * time.Millisecond
	outBuf := newLimitedBuffer(maxStderrBytes)
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("tesseract: --list-langs timed out after %s: %w", e.opts.Timeout, runCtx.Err())
		}
		return nil, fmt.Errorf("tesseract: --list-langs: %w: %s", err,
			strings.TrimSpace(outBuf.String()))
	}
	langs := parseListLangs(outBuf.String())

	e.langsMu.Lock()
	if !e.installedLangsOK {
		e.installedLangs = langs
		e.installedLangsOK = true
	}
	cp := make([]string, len(e.installedLangs))
	copy(cp, e.installedLangs)
	e.langsMu.Unlock()
	return cp, nil
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	rem := b.limit - b.buf.Len()
	if rem <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	if len(p) > rem {
		_, _ = b.buf.Write(p[:rem])
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Bytes()
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *limitedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *limitedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

func validateLanguageToken(tok string) error {
	if tok == "" {
		return fmt.Errorf("tesseract: invalid empty language code")
	}
	// Script models live in tessdata/script/ and are named by their
	// directory: "script/Latin" reads every Latin-script language,
	// accents included.
	if rest, ok := strings.CutPrefix(tok, "script/"); ok {
		if rest == "" || strings.HasPrefix(rest, "script/") {
			return fmt.Errorf("tesseract: invalid language code %q", tok)
		}
		tok = rest
	}
	if tok[0] == '-' {
		return fmt.Errorf("tesseract: invalid language code %q: must not start with '-'", tok)
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '_' && c != '-' {
			return fmt.Errorf("tesseract: invalid language code %q: only ASCII letters, digits, '_' and '-' are allowed", tok)
		}
	}
	return nil
}

func validateLanguages(langs []string) error {
	for _, tok := range langs {
		if err := validateLanguageToken(tok); err != nil {
			return err
		}
	}
	return nil
}

func safeInputPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if strings.HasPrefix(p, "-") {
		return "." + string(filepath.Separator) + p
	}
	return p
}

func parseListLangs(s string) []string {
	var langs []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "List of available") || strings.ContainsAny(line, " \t:") {
			continue
		}
		if !seen[line] {
			seen[line] = true
			langs = append(langs, line)
		}
	}
	return langs
}

// writeTempPNG encodes img to a temporary PNG file and returns its path and
// cleanup function.
func writeTempPNG(img image.Image) (string, func(), error) {
	dir, err := os.MkdirTemp("", "gopdf-ocr-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	in := filepath.Join(dir, "page.png")
	f, err := os.Create(in)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	// Temporary OCR input PNGs are read once locally and deleted immediately;
	// skipping deflate matching makes encoding an order of magnitude faster
	// with identical lossless pixels.
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(f, img); err != nil {
		f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return safeInputPath(in), cleanup, nil
}

// command builds a tesseract invocation. Unless the caller's environment
// already sets OMP_THREAD_LIMIT, each process is held to one OpenMP thread:
// pages are recognised in parallel (ConvertOptions.Workers), and several
// tesseract processes each spinning up a thread per core oversubscribe the
// machine so badly that a page which takes seconds alone can run into the
// timeout. Tesseract's own documentation gives the same advice for running
// more than one instance at a time.
func (e *Engine) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, e.opts.Binary, args...)
	if _, set := os.LookupEnv("OMP_THREAD_LIMIT"); !set {
		cmd.Env = append(os.Environ(), "OMP_THREAD_LIMIT=1")
	}
	return cmd
}

func (e *Engine) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if e.opts.Timeout > 0 {
		return context.WithTimeout(ctx, e.opts.Timeout)
	}
	return ctx, func() {}
}

// Recognize reads the words in an image.
func (e *Engine) Recognize(img image.Image) ([]gopdf.OCRWord, error) {
	layout, err := e.RecognizeLayoutContext(context.Background(), img)
	if err != nil {
		return nil, err
	}
	if len(layout.Words) == 0 {
		return nil, nil
	}
	out := make([]gopdf.OCRWord, len(layout.Words))
	for i, w := range layout.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

// RecognizeLayout reads the words and structural block/paragraph/line
// hierarchy in an image. It satisfies gopdf.LayoutOCREngine.
func (e *Engine) RecognizeLayout(img image.Image) (gopdf.OCRPageLayout, error) {
	return e.RecognizeLayoutContext(context.Background(), img)
}

// RecognizeLayoutContext reads the words and structural block/paragraph/line
// hierarchy in an image, honoring caller context cancellation and deadlines.
// It satisfies gopdf.ContextOCREngine.
func (e *Engine) RecognizeLayoutContext(ctx context.Context, img image.Image) (gopdf.OCRPageLayout, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	if img == nil {
		return gopdf.OCRPageLayout{}, nil
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return gopdf.OCRPageLayout{}, nil
	}
	return e.recognizeLayoutImage(ctx, img, "")
}

// recognizeLayoutImage reads img with the configured languages; with
// "auto" and a script, with the models for that script.
func (e *Engine) recognizeLayoutImage(ctx context.Context, img image.Image, script string) (gopdf.OCRPageLayout, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	if img == nil {
		return gopdf.OCRPageLayout{}, nil
	}
	if b := img.Bounds(); b.Dx() <= 0 || b.Dy() <= 0 {
		return gopdf.OCRPageLayout{}, nil
	}
	in, cleanup, err := writeTempPNG(img)
	if err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	defer cleanup()

	if script != "" && e.isAutoLanguage() {
		in = safeInputPath(in)
		cands, info, err := e.scriptLanguages(ctx, script)
		if err != nil {
			return gopdf.OCRPageLayout{}, err
		}
		if len(cands) > 1 {
			return e.recognizeBestOf(ctx, in, cands, info)
		}
		res, err := e.runLayout(ctx, in, cands[0])
		if err != nil {
			return gopdf.OCRPageLayout{}, err
		}
		return e.withOrientation(ctx, in, res, info, true)
	}
	return e.recognizeFile(ctx, in, e.opts.Languages, e.isAutoLanguage())
}

// RecognizeWithLanguages reads the words and structural layout in an image
// using explicit Tesseract language codes (e.g. {"rus", "eng"}). Passing an
// empty slice uses the engine's configured Languages; passing "auto" triggers
// automatic script detection and local model selection. It satisfies
// gopdf.ScriptOCREngine.
func (e *Engine) RecognizeWithLanguages(img image.Image, langs []string) (gopdf.OCRPageLayout, error) {
	return e.RecognizeWithLanguagesContext(context.Background(), img, langs)
}

// RecognizeWithLanguagesContext reads the words and structural layout in an
// image using explicit Tesseract language codes while honoring ctx. It
// satisfies gopdf.ContextScriptOCREngine.
func (e *Engine) RecognizeWithLanguagesContext(ctx context.Context, img image.Image, langs []string) (gopdf.OCRPageLayout, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	if img == nil {
		return gopdf.OCRPageLayout{}, nil
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return gopdf.OCRPageLayout{}, nil
	}

	in, cleanup, err := writeTempPNG(img)
	if err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	defer cleanup()

	if len(langs) == 0 {
		return e.recognizeFile(ctx, in, e.opts.Languages, e.isAutoLanguage())
	}
	if err := validateLanguages(langs); err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	return e.recognizeFile(ctx, in, langs, hasAutoLanguage(langs))
}

// WithScript returns the engine reading images written in script (an OSD
// script name such as "Arabic" or "Han"). With Languages "auto" its models
// are chosen for that script as for a page OSD reported it on, without
// running OSD: OSD gives up on a crop ("Too few characters"), and crops
// of non-Latin pages were read with "eng". With languages named, or no
// script, it is e. It satisfies gopdf.ScriptHintOCREngine.
func (e *Engine) WithScript(script string) gopdf.OCREngine {
	script = strings.TrimSpace(script)
	if script == "" || !e.isAutoLanguage() {
		return e
	}
	return &scriptEngine{e: e, script: script}
}

// scriptEngine is an Engine reading images in a known script.
type scriptEngine struct {
	e      *Engine
	script string
}

var (
	_ gopdf.OCREngine         = (*scriptEngine)(nil)
	_ gopdf.LayoutOCREngine   = (*scriptEngine)(nil)
	_ gopdf.ContextOCREngine  = (*scriptEngine)(nil)
	_ gopdf.OCRCropRecognizer = (*scriptEngine)(nil)
)

func (s *scriptEngine) Recognize(img image.Image) ([]gopdf.OCRWord, error) {
	lay, err := s.RecognizeLayoutContext(context.Background(), img)
	if err != nil {
		return nil, err
	}
	out := make([]gopdf.OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

func (s *scriptEngine) RecognizeLayout(img image.Image) (gopdf.OCRPageLayout, error) {
	return s.RecognizeLayoutContext(context.Background(), img)
}

func (s *scriptEngine) RecognizeLayoutContext(ctx context.Context, img image.Image) (gopdf.OCRPageLayout, error) {
	return s.e.recognizeLayoutImage(ctx, img, s.script)
}

func (s *scriptEngine) RecognizeCropContext(ctx context.Context, img image.Image, psm int) ([]gopdf.OCRWord, error) {
	return s.e.recognizeCrop(ctx, img, psm, s.script)
}

// scriptLanguages returns the language sets to read a page in script with,
// as autoLanguageCandidates chooses them for an OSD report of script.
func (e *Engine) scriptLanguages(ctx context.Context, script string) ([][]string, gopdf.OCRScriptInfo, error) {
	info := gopdf.OCRScriptInfo{Script: script, ScriptConfidence: 100}
	installed, err := e.installedLanguagesContext(ctx)
	if err != nil && ctx.Err() != nil {
		return nil, info, ctx.Err()
	}
	return autoLanguageCandidates(info, installed, e.opts.Languages), info, nil
}

func (e *Engine) recognizeFile(ctx context.Context, in string, langs []string, auto bool) (gopdf.OCRPageLayout, error) {
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	if len(langs) > 0 {
		if err := validateLanguages(langs); err != nil {
			return gopdf.OCRPageLayout{}, err
		}
	}
	in = safeInputPath(in)
	var (
		osdInfo  gopdf.OCRScriptInfo
		osdRan   bool
		effLangs []string
	)
	if auto {
		// Reuse the exact same temp PNG file — zero double PNG encoding.
		info, err := e.detectScriptFile(ctx, in)
		if err != nil && ctx.Err() != nil {
			return gopdf.OCRPageLayout{}, ctx.Err()
		}
		osdInfo = info
		osdRan = true
		if err := ctx.Err(); err != nil {
			return gopdf.OCRPageLayout{}, err
		}
		installed, err := e.installedLanguagesContext(ctx)
		if err != nil && ctx.Err() != nil {
			return gopdf.OCRPageLayout{}, ctx.Err()
		}
		cands := autoLanguageCandidates(info, installed, langs)
		if len(cands) > 1 {
			return e.recognizeBestOf(ctx, in, cands, info)
		}
		effLangs = cands[0]
	} else {
		for _, l := range langs {
			l = strings.TrimSpace(l)
			if l != "" && !isAutoToken(l) {
				effLangs = append(effLangs, l)
			}
		}
		if len(effLangs) == 0 {
			effLangs = []string{"eng"}
		}
	}
	res, err := e.runLayout(ctx, in, effLangs)
	if err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	return e.withOrientation(ctx, in, res, osdInfo, osdRan)
}

// recognizeBestOf reads the page with each candidate language set and keeps
// the reading tesseract is most confident in.
func (e *Engine) recognizeBestOf(ctx context.Context, in string, cands [][]string, osdInfo gopdf.OCRScriptInfo) (gopdf.OCRPageLayout, error) {
	var (
		best      gopdf.OCRPageLayout
		bestScore = -1.0
		lastErr   error
	)
	for _, langs := range cands {
		res, err := e.runLayout(ctx, in, langs)
		if err != nil {
			if ctx.Err() != nil {
				return gopdf.OCRPageLayout{}, ctx.Err()
			}
			lastErr = err
			continue
		}
		if s := layoutReadScore(res.Words); s > bestScore {
			best, bestScore = res, s
		}
	}
	if bestScore < 0 {
		return gopdf.OCRPageLayout{}, lastErr
	}
	return e.withOrientation(ctx, in, best, osdInfo, true)
}

// layoutReadScore is the mean word confidence weighted by each word's
// letters and digits. The model that matches the page's language reads it
// with high confidence (Chinese read as Chinese 0.85-0.93, as Japanese
// 0.36-0.57; Japanese read as Japanese 0.92-0.93, as Chinese 0.11-0.34), and a model of the
// wrong script turns characters into a few low-confidence fragments.
func layoutReadScore(words []gopdf.OCRLayoutWord) float64 {
	var sum, n float64
	for _, w := range words {
		k := 0
		for _, r := range w.Text {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				k++
			}
		}
		sum += w.Confidence * float64(k)
		n += float64(k)
	}
	if n == 0 {
		return 0
	}
	return sum / n
}

// runLayout runs tesseract once with effLangs and parses its word layout.
func (e *Engine) runLayout(ctx context.Context, in string, effLangs []string) (gopdf.OCRPageLayout, error) {
	if err := validateLanguages(effLangs); err != nil {
		return gopdf.OCRPageLayout{}, err
	}

	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	runCtx, cancel := e.withTimeout(ctx)
	defer cancel()

	// "-" sends the TSV to standard output, carrying block/par/line/word hierarchy.
	args := []string{in, "-",
		"-l", strings.Join(effLangs, "+"),
		"--psm", strconv.Itoa(e.opts.PageSegMode),
	}
	args = append(args, e.dpiArgs(ctx)...)
	args = append(args, "tsv")
	cmd := e.command(runCtx, args...)
	cmd.WaitDelay = 250 * time.Millisecond
	out := newLimitedBuffer(maxStdoutBytes)
	errBuf := newLimitedBuffer(maxStderrBytes)
	cmd.Stdout = out
	cmd.Stderr = errBuf
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return gopdf.OCRPageLayout{}, ctx.Err()
		}
		if runCtx.Err() != nil {
			return gopdf.OCRPageLayout{}, fmt.Errorf("tesseract: timed out after %s: %w", e.opts.Timeout, runCtx.Err())
		}
		return gopdf.OCRPageLayout{}, fmt.Errorf("tesseract: %w: %s", err,
			strings.TrimSpace(errBuf.String()))
	}
	if out.Truncated() {
		return gopdf.OCRPageLayout{}, fmt.Errorf("tesseract: stdout exceeded %d bytes", maxStdoutBytes)
	}
	words, err := parseTSVLayout(bytes.NewReader(out.Bytes()))
	if err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	return gopdf.OCRPageLayout{
		Words: words,
		DPI:   float64(e.imageDPI(ctx)),
	}, nil
}

// withOrientation adds the page rotation to res when the engine detects
// orientation, reusing the OSD answer the auto-language pass already has.
func (e *Engine) withOrientation(ctx context.Context, in string, res gopdf.OCRPageLayout, osdInfo gopdf.OCRScriptInfo, osdRan bool) (gopdf.OCRPageLayout, error) {
	if e.opts.DetectOrientation {
		if osdRan {
			res.RotationDeg = osdInfo.RotationDeg
		} else {
			rot, err := e.detectOrientationFile(ctx, in)
			if err != nil && ctx.Err() != nil {
				return gopdf.OCRPageLayout{}, ctx.Err()
			}
			if err == nil {
				res.RotationDeg = rot
			}
		}
	}
	return res, nil
}

// DetectOrientation runs Tesseract OSD (--psm 0) to detect coarse 90-degree
// page rotation (0, 90, 180, or 270 clockwise degrees needed to make the page
// upright). Sparse or blank pages return 0 with nil error.
func (e *Engine) DetectOrientation(img image.Image) (int, error) {
	return e.DetectOrientationContext(context.Background(), img)
}

// DetectOrientationContext runs Tesseract OSD (--psm 0) while honoring ctx.
// Sparse or blank pages return 0 with nil error. It satisfies
// gopdf.ContextOrientationOCREngine.
func (e *Engine) DetectOrientationContext(ctx context.Context, img image.Image) (int, error) {
	info, err := e.DetectScriptContext(ctx, img)
	if err != nil {
		return 0, err
	}
	return info.RotationDeg, nil
}

// DetectScript runs Tesseract OSD (--psm 0) to detect coarse 90-degree page
// rotation and the dominant writing script. Sparse or blank pages return the
// zero OCRScriptInfo with nil error. It satisfies gopdf.ScriptOCREngine.
func (e *Engine) DetectScript(img image.Image) (gopdf.OCRScriptInfo, error) {
	return e.DetectScriptContext(context.Background(), img)
}

// DetectScriptContext runs Tesseract OSD (--psm 0) while honoring ctx. Sparse
// or blank pages return the zero OCRScriptInfo with nil error. It satisfies
// gopdf.ContextScriptOCREngine.
func (e *Engine) DetectScriptContext(ctx context.Context, img image.Image) (gopdf.OCRScriptInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRScriptInfo{}, err
	}
	if img == nil {
		return gopdf.OCRScriptInfo{}, nil
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return gopdf.OCRScriptInfo{}, nil
	}
	in, cleanup, err := writeTempPNG(img)
	if err != nil {
		return gopdf.OCRScriptInfo{}, err
	}
	defer cleanup()
	return e.detectScriptFile(ctx, in)
}

func (e *Engine) detectOrientationFile(ctx context.Context, in string) (int, error) {
	info, err := e.detectScriptFile(ctx, in)
	return info.RotationDeg, err
}

func (e *Engine) detectScriptFile(ctx context.Context, in string) (gopdf.OCRScriptInfo, error) {
	if err := ctx.Err(); err != nil {
		return gopdf.OCRScriptInfo{}, err
	}
	runCtx, cancel := e.withTimeout(ctx)
	defer cancel()

	args := []string{safeInputPath(in), "-", "--psm", "0"}
	args = append(args, e.dpiArgs(ctx)...)
	cmd := e.command(runCtx, args...)
	cmd.WaitDelay = 250 * time.Millisecond
	out := newLimitedBuffer(maxStdoutBytes)
	errBuf := newLimitedBuffer(maxStderrBytes)
	cmd.Stdout = out
	cmd.Stderr = errBuf
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return gopdf.OCRScriptInfo{}, ctx.Err()
		}
		if runCtx.Err() != nil {
			return gopdf.OCRScriptInfo{}, fmt.Errorf("tesseract: OSD timed out after %s: %w", e.opts.Timeout, runCtx.Err())
		}
		// OSD returns non-zero on blank or very sparse pages ("Too few characters");
		// treat that gracefully as upright/unknown rather than failing conversion.
		return gopdf.OCRScriptInfo{}, nil
	}
	if out.Truncated() {
		return gopdf.OCRScriptInfo{}, fmt.Errorf("tesseract: OSD stdout exceeded %d bytes", maxStdoutBytes)
	}
	raw := out.String()
	if !strings.Contains(raw, "Rotate:") && !strings.Contains(raw, "Script:") && errBuf.Len() > 0 {
		raw = errBuf.String()
	}
	return parseOSDInfo(raw), nil
}

// DetectOrientationScript runs Tesseract OSD (--psm 0) on img and returns the
// clockwise rotation needed (0, 90, 180, or 270 degrees), dominant script name,
// and orientation confidence. Missing osd.traineddata or execution failures
// return a descriptive error; sparse/blank pages with too few characters return
// (0, "", 0, nil).
func (e *Engine) DetectOrientationScript(ctx context.Context, img image.Image) (rotateCW int, script string, conf float64, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, "", 0, err
	}
	if img == nil {
		return 0, "", 0, nil
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return 0, "", 0, nil
	}
	in, cleanup, err := writeTempPNG(img)
	if err != nil {
		return 0, "", 0, err
	}
	defer cleanup()

	runCtx, cancel := e.withTimeout(ctx)
	defer cancel()

	args := []string{safeInputPath(in), "-", "--psm", "0"}
	args = append(args, e.dpiArgs(ctx)...)
	cmd := e.command(runCtx, args...)
	cmd.WaitDelay = 250 * time.Millisecond
	out := newLimitedBuffer(maxStdoutBytes)
	errBuf := newLimitedBuffer(maxStderrBytes)
	cmd.Stdout = out
	cmd.Stderr = errBuf
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return 0, "", 0, ctx.Err()
		}
		if runCtx.Err() != nil {
			return 0, "", 0, fmt.Errorf("tesseract: OSD timed out after %s: %w", e.opts.Timeout, runCtx.Err())
		}
		errMsg := strings.TrimSpace(errBuf.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(out.String())
		}
		lower := strings.ToLower(errMsg)
		if strings.Contains(lower, "osd.traineddata") ||
			strings.Contains(lower, "error opening data file") ||
			strings.Contains(lower, "failed loading language 'osd'") ||
			strings.Contains(lower, "couldn't load any languages") {
			return 0, "", 0, fmt.Errorf("tesseract: osd.traineddata is not available: %s", errMsg)
		}
		if strings.Contains(lower, "too few characters") {
			return 0, "", 0, nil
		}
		return 0, "", 0, fmt.Errorf("tesseract: OSD failed: %w: %s", err, errMsg)
	}
	if out.Truncated() {
		return 0, "", 0, fmt.Errorf("tesseract: OSD stdout exceeded %d bytes", maxStdoutBytes)
	}
	raw := out.String()
	if !strings.Contains(raw, "Rotate:") && !strings.Contains(raw, "Script:") && errBuf.Len() > 0 {
		raw = errBuf.String()
	}
	rot, orientConf, sc, _, _ := parseOSDFull(raw)
	return rot, sc, orientConf, nil
}

// RecognizeCrop performs targeted single-word (psm 8) or single-line (psm 7)
// 2nd-pass OCR on a cropped image using lossless png.NoCompression temp files.
func (e *Engine) RecognizeCrop(ctx context.Context, img image.Image, psm int) ([]gopdf.OCRWord, error) {
	return e.RecognizeCropContext(ctx, img, psm)
}

// RecognizeCropContext performs targeted crop OCR using the requested Tesseract
// page segmentation mode (defaulting to PSM 8 when psm is out of range) while
// honoring caller context cancellation and deadlines. It satisfies
// gopdf.OCRCropRecognizer.
func (e *Engine) RecognizeCropContext(ctx context.Context, img image.Image, psm int) ([]gopdf.OCRWord, error) {
	return e.recognizeCrop(ctx, img, psm, "")
}

// recognizeCrop reads a crop with the configured languages; with "auto"
// and a script, with the first language set chosen for that script, and
// otherwise with "eng".
func (e *Engine) recognizeCrop(ctx context.Context, img image.Image, psm int, script string) ([]gopdf.OCRWord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if img == nil {
		return nil, nil
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return nil, nil
	}
	if psm <= 0 || psm > 13 {
		psm = 8
	}

	in, cleanup, err := writeTempPNG(img)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	if len(e.opts.Languages) > 0 {
		if err := validateLanguages(e.opts.Languages); err != nil {
			return nil, err
		}
	}
	var effLangs []string
	for _, l := range e.opts.Languages {
		l = strings.TrimSpace(l)
		if l != "" && !isAutoToken(l) {
			effLangs = append(effLangs, l)
		}
	}
	if len(effLangs) == 0 && script != "" && e.isAutoLanguage() {
		cands, _, err := e.scriptLanguages(ctx, script)
		if err != nil {
			return nil, err
		}
		effLangs = cands[0]
	}
	if len(effLangs) == 0 {
		effLangs = []string{"eng"}
	}
	if err := validateLanguages(effLangs); err != nil {
		return nil, err
	}

	runCtx, cancel := e.withTimeout(ctx)
	defer cancel()

	args := []string{safeInputPath(in), "-",
		"-l", strings.Join(effLangs, "+"),
		"--psm", strconv.Itoa(psm),
	}
	args = append(args, e.dpiArgs(ctx)...)
	args = append(args, "tsv")
	cmd := e.command(runCtx, args...)
	cmd.WaitDelay = 250 * time.Millisecond
	out := newLimitedBuffer(maxStdoutBytes)
	errBuf := newLimitedBuffer(maxStderrBytes)
	cmd.Stdout = out
	cmd.Stderr = errBuf
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("tesseract: crop OCR timed out after %s: %w", e.opts.Timeout, runCtx.Err())
		}
		return nil, fmt.Errorf("tesseract: crop OCR: %w: %s", err,
			strings.TrimSpace(errBuf.String()))
	}
	if out.Truncated() {
		return nil, fmt.Errorf("tesseract: crop OCR stdout exceeded %d bytes", maxStdoutBytes)
	}
	return parseTSV(bytes.NewReader(out.Bytes()))
}

// parseOSDFull parses Rotate, Orientation confidence, Script, and Script
// confidence from tesseract --psm 0 OSD output.
func parseOSDFull(s string) (rotateCW int, orientConf float64, script string, scriptConf float64, hasRot bool) {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Rotate:"):
			if v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Rotate:"))); err == nil {
				norm := ((v % 360) + 360) % 360
				switch norm {
				case 0, 90, 180, 270:
					rotateCW = norm
					hasRot = true
				}
			}
		case strings.HasPrefix(line, "Orientation confidence:"):
			if v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "Orientation confidence:")), 64); err == nil {
				orientConf = v
			}
		case strings.HasPrefix(line, "Script:"):
			script = strings.TrimSpace(strings.TrimPrefix(line, "Script:"))
		case strings.HasPrefix(line, "Script confidence:"):
			if v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "Script confidence:")), 64); err == nil {
				scriptConf = v
			}
		}
	}
	return rotateCW, orientConf, script, scriptConf, hasRot
}

// parseOSDInfo extracts clockwise rotation, detected script name, and script
// confidence from tesseract --psm 0 OSD output.
func parseOSDInfo(s string) gopdf.OCRScriptInfo {
	rotate, orientConf, script, scriptConf, hasRot := parseOSDFull(s)
	info := gopdf.OCRScriptInfo{
		Script:           script,
		ScriptConfidence: scriptConf,
	}
	if hasRot && orientConf >= 2.0 {
		switch rotate {
		case 90, 180, 270:
			info.RotationDeg = rotate
		}
	}
	return info
}

// parseOSD extracts the clockwise rotation needed from tesseract --psm 0 output.
func parseOSD(s string) int {
	return parseOSDInfo(s).RotationDeg
}

// scriptPreferredLangs maps lowercased Tesseract OSD script names to ordered
// preferred traineddata language codes (excluding "eng", which is paired with
// the matched non-Latin model when installed).
var scriptPreferredLangs = map[string][]string{
	"cyrillic":   {"rus", "ukr", "bul"},
	"arabic":     {"ara", "fas"},
	"hebrew":     {"heb"},
	"greek":      {"ell"},
	"devanagari": {"hin", "mar", "san"},
	"japanese":   {"jpn"},
	"hangul":     {"kor"},
	"korean":     {"kor"},
	"han":        {"chi_sim", "chi_tra"},
	"hans":       {"chi_sim", "chi_tra"},
	"hant":       {"chi_tra", "chi_sim"},
	"chinese":    {"chi_sim", "chi_tra"},
	"thai":       {"tha"},
}

func isAutoToken(s string) bool {
	return strings.EqualFold(strings.TrimSpace(s), "auto")
}

func hasAutoLanguage(langs []string) bool {
	for _, l := range langs {
		if isAutoToken(l) {
			return true
		}
	}
	return false
}

func (e *Engine) isAutoLanguage() bool {
	return e.opts.AutoLanguage || hasAutoLanguage(e.opts.Languages)
}

func isUsableTextModel(code string) bool {
	if code == "" || isAutoToken(code) {
		return false
	}
	switch code {
	case "osd", "equ", "snum":
		return false
	}
	if strings.HasPrefix(code, "script/") {
		return false
	}
	return validateLanguageToken(code) == nil
}

// selectAutoLanguages maps a detected OCRScriptInfo to installed local
// Tesseract language models. Non-Latin scripts with ScriptConfidence >= 1.5
// select the first installed preferred script model paired with "eng"; Latin,
// low-confidence, unknown, or uninstalled scripts fall back cleanly to explicit
// fallback languages, "eng", or the first installed text model.
func selectAutoLanguages(info gopdf.OCRScriptInfo, installed, fallback []string) []string {
	installedSet := make(map[string]bool, len(installed))
	for _, l := range installed {
		l = strings.TrimSpace(l)
		if l != "" {
			installedSet[l] = true
		}
	}
	hasInstalledList := len(installedSet) > 0
	isAvail := func(code string) bool {
		if code == "" {
			return false
		}
		if !hasInstalledList {
			return true
		}
		return installedSet[code]
	}

	var cleanFallback []string
	seenFB := make(map[string]bool)
	for _, l := range fallback {
		l = strings.TrimSpace(l)
		if l == "" || isAutoToken(l) || seenFB[l] {
			continue
		}
		seenFB[l] = true
		cleanFallback = append(cleanFallback, l)
	}

	scriptKey := strings.ToLower(strings.TrimSpace(info.Script))
	if info.ScriptConfidence >= 1.5 && scriptKey != "" && scriptKey != "latin" {
		if prefs, ok := scriptPreferredLangs[scriptKey]; ok {
			var primary string
			for _, fb := range cleanFallback {
				for _, pref := range prefs {
					if fb == pref && isAvail(pref) {
						primary = pref
						break
					}
				}
				if primary != "" {
					break
				}
			}
			if primary == "" {
				for _, pref := range prefs {
					if isAvail(pref) {
						primary = pref
						break
					}
				}
			}
			if primary != "" {
				out := []string{primary}
				if primary != "eng" && isAvail("eng") {
					out = append(out, "eng")
				}
				return out
			}
		}
	}

	// A Latin page with no language given is read with the Latin script
	// model when it is installed: "eng" alone drops umlauts and accents
	// (German and French lost 3-6% of their characters), and the script
	// model reads English as well as "eng" does.
	if scriptKey == "latin" && len(cleanFallback) == 0 && hasInstalledList && isAvail(latinScriptModel) {
		return []string{latinScriptModel}
	}

	if len(cleanFallback) > 0 {
		var availFB []string
		for _, l := range cleanFallback {
			if isAvail(l) {
				availFB = append(availFB, l)
			}
		}
		if len(availFB) > 0 {
			return availFB
		}
	}

	if isAvail("eng") {
		return []string{"eng"}
	}
	for _, l := range installed {
		l = strings.TrimSpace(l)
		if isUsableTextModel(l) {
			return []string{l}
		}
	}
	return []string{"eng"}
}

// latinScriptModel is tesseract's model for every Latin-script language.
const latinScriptModel = "script/Latin"

// hanScriptModels are the models tried on a page OSD reports as Han, in
// order of preference on a tie. OSD reports Japanese text as Han too, with
// low confidence (0.3-0.8 on clean scans), so the script alone cannot tell
// the languages apart.
var hanScriptModels = []string{"chi_sim", "jpn", "chi_tra"}

// autoLanguageCandidates returns the language sets to read a page with when
// the language is "auto": one set when the detected script decides it, or
// several, to be compared by how confidently each reads the page, when it
// does not.
func autoLanguageCandidates(info gopdf.OCRScriptInfo, installed, fallback []string) [][]string {
	base := selectAutoLanguages(info, installed, fallback)
	installedSet := make(map[string]bool, len(installed))
	for _, l := range installed {
		installedSet[strings.TrimSpace(l)] = true
	}
	avail := func(code string) bool { return len(installedSet) == 0 || installedSet[code] }
	explicit := false
	for _, l := range fallback {
		if l = strings.TrimSpace(l); l != "" && !isAutoToken(l) {
			explicit = true
		}
	}
	withEng := func(m string) []string {
		if m != "eng" && avail("eng") {
			return []string{m, "eng"}
		}
		return []string{m}
	}
	script := strings.ToLower(strings.TrimSpace(info.Script))
	var cands [][]string
	add := func(set []string) {
		for _, c := range cands {
			if strings.Join(c, "+") == strings.Join(set, "+") {
				return
			}
		}
		cands = append(cands, set)
	}
	switch {
	case explicit:
		// The caller named the languages: they are used as given.
	case script == "han" || script == "hans" || script == "hant" || script == "chinese" || script == "japanese":
		for _, m := range hanScriptModels {
			if avail(m) {
				add(withEng(m))
			}
		}
	case script != "" && script != "latin" && info.ScriptConfidence < 1.5:
		// An unsure non-Latin script: read it both as that script and as
		// the default, and keep the better reading.
		for _, m := range scriptPreferredLangs[script] {
			if avail(m) {
				add(withEng(m))
				break
			}
		}
		if len(cands) > 0 {
			add(base)
		}
	}
	if len(cands) == 0 {
		return [][]string{base}
	}
	return cands
}

// parseTSV reads tesseract's tab-separated word list into plain OCRWord slices.
func parseTSV(r io.Reader) ([]gopdf.OCRWord, error) {
	layout, err := parseTSVLayout(r)
	if err != nil || len(layout) == 0 {
		return nil, err
	}
	out := make([]gopdf.OCRWord, len(layout))
	for i, w := range layout {
		out[i] = w.OCRWord
	}
	return out, nil
}

// parseTSVLayout reads tesseract's tab-separated word list including
// block/paragraph/line/word hierarchy.
//
// Columns: level, page_num, block_num, par_num, line_num, word_num,
// left, top, width, height, conf, text.
func parseTSVLayout(r io.Reader) ([]gopdf.OCRLayoutWord, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), maxTSVLineSize)

	var out []gopdf.OCRLayoutWord
	first := true
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		rec := strings.SplitN(line, "\t", 12)
		if first {
			first = false
			if len(rec) > 0 && rec[0] == "level" {
				continue // the header
			}
		}
		if len(rec) < 12 || rec[0] != "5" {
			continue
		}
		text := strings.TrimSpace(rec[11])
		if text == "" {
			continue
		}
		blockNum, _ := strconv.Atoi(rec[2])
		parNum, _ := strconv.Atoi(rec[3])
		lineNum, _ := strconv.Atoi(rec[4])
		wordNum, _ := strconv.Atoi(rec[5])
		left, e1 := strconv.Atoi(rec[6])
		top, e2 := strconv.Atoi(rec[7])
		width, e3 := strconv.Atoi(rec[8])
		height, e4 := strconv.Atoi(rec[9])
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
			continue
		}
		conf, err := strconv.ParseFloat(rec[10], 64)
		if err != nil || conf < 0 {
			conf = 0
		}
		out = append(out, gopdf.OCRLayoutWord{
			OCRWord: gopdf.OCRWord{
				Text: text, X: left, Y: top, W: width, H: height,
				Confidence: conf / 100,
			},
			Block:     blockNum,
			Paragraph: parNum,
			Line:      lineNum,
			WordNum:   wordNum,
		})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("tesseract: reading TSV output: %w", err)
	}
	return out, nil
}

// imageDPI returns the resolution to tell tesseract: the one the caller
// gave for this image (gopdf.WithOCRImageDPI), else Options.DPI, else 0
// (tesseract estimates it).
func (e *Engine) imageDPI(ctx context.Context) int {
	if dpi, ok := gopdf.OCRImageDPI(ctx); ok {
		return int(math.Round(dpi))
	}
	return e.opts.DPI
}

func (e *Engine) dpiArgs(ctx context.Context) []string {
	if dpi := e.imageDPI(ctx); dpi > 0 {
		return []string{"--dpi", strconv.Itoa(dpi)}
	}
	return nil
}

// OCRConfigFingerprint describes the options that change what the engine
// reads, for resumable conversions (gopdf.OCRConfigFingerprinter).
func (e *Engine) OCRConfigFingerprint() string {
	return fmt.Sprintf("tesseract|bin=%q|l=%q|psm=%d|dpi=%d|osd=%v|auto=%v",
		e.opts.Binary, e.opts.Languages, e.opts.PageSegMode, e.opts.DPI, e.opts.DetectOrientation, e.opts.AutoLanguage)
}
