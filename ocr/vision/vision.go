// Package vision provides a 100% local macOS OCR engine backed by Apple's
// native Vision framework (VNRecognizeTextRequest).
//
// It uses zero cgo and zero third-party Go dependencies: on first use on macOS,
// it compiles a tiny embedded Objective-C helper once via /usr/bin/clang,
// caches the compiled binary under a content-hashed filename, and invokes it on
// temporary PNG files. All recognition runs entirely on-device with no network
// calls.
package vision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

const (
	clangPath      = "/usr/bin/clang"
	defaultTimeout = 2 * time.Minute
	cacheSubdir    = "gopdf-vision"
	maxStdoutBytes = 64 << 20 // 64 MiB safety cap on helper JSON stdout
	maxStderrBytes = 1 << 20  // 1 MiB safety cap on helper/compiler stderr
)

// Options configures the Apple Vision OCR engine.
type Options struct {
	// Languages specifies preferred BCP-47 language tags (for example
	// {"en-US", "de-DE"} or {"zh-Hans", "en-US"}). When empty or containing
	// "auto", automatic language detection is enabled on macOS 13+.
	Languages []string
	// Fast selects VNRequestTextRecognitionLevel.fast instead of .accurate.
	Fast bool
	// DisableLanguageCorrection disables Vision's language-model correction
	// pass. Useful for serial numbers, codes, or tabular tokens.
	DisableLanguageCorrection bool
	// MinimumTextHeight sets VNRecognizeTextRequest.minimumTextHeight as a
	// fraction of image height in [0, 1]. Zero uses Vision's default.
	MinimumTextHeight float32
	// Timeout bounds a single recognition call. Zero defaults to two minutes.
	Timeout time.Duration
	// CacheDir overrides the directory where the compiled Objective-C helper
	// binary is cached. Empty uses os.UserCacheDir()/gopdf-vision, falling back
	// to a private ephemeral 0700 temp directory cleaned up by Engine.Close.
	CacheDir string
}

// Engine reads text from images locally using macOS Apple Vision.
type Engine struct {
	opts         Options
	helperPath   string
	closeMu      sync.Mutex
	ephemeralDir string
}

var (
	_ gopdf.OCREngine        = (*Engine)(nil)
	_ gopdf.LayoutOCREngine  = (*Engine)(nil)
	_ gopdf.ContextOCREngine = (*Engine)(nil)
)

var compileMu sync.Mutex

// Available reports whether Apple Vision OCR can be used on this host.
// It returns true only on macOS when /usr/bin/clang is present or a
// pre-cached helper binary for this build already exists on disk.
func Available() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	if isExecutableFile(clangPath) {
		return true
	}
	binName := helperBinaryName()
	for _, dir := range defaultCacheDirs() {
		if validateSecureBinary(filepath.Join(dir, binName)) == nil {
			return true
		}
	}
	return false
}

// New verifies macOS support and ensures the embedded Objective-C Vision helper
// is compiled and cached on disk.
func New(opts Options) (*Engine, error) {
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("vision: Apple Vision OCR is only supported on macOS (current OS: %s)", runtime.GOOS)
	}
	norm := normalizeOptions(opts)
	helperPath, ephemeralDir, err := ensureHelperBinary(norm.CacheDir)
	if err != nil {
		return nil, err
	}
	return &Engine{
		opts:         norm,
		helperPath:   helperPath,
		ephemeralDir: ephemeralDir,
	}, nil
}

// Close releases any ephemeral cache directory created when no persistent user
// cache directory was writable. It is safe to call multiple times.
func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.closeMu.Lock()
	dir := e.ephemeralDir
	e.ephemeralDir = ""
	e.closeMu.Unlock()
	if dir == "" {
		return nil
	}
	return os.RemoveAll(dir)
}

func normalizeOptions(opts Options) Options {
	out := opts
	if len(opts.Languages) > 0 {
		langs := make([]string, 0, len(opts.Languages))
		for _, l := range opts.Languages {
			l = strings.TrimSpace(l)
			if l != "" {
				langs = append(langs, l)
			}
		}
		out.Languages = langs
	}
	if out.MinimumTextHeight < 0 {
		out.MinimumTextHeight = 0
	} else if out.MinimumTextHeight > 1 {
		out.MinimumTextHeight = 1
	}
	if out.Timeout <= 0 {
		out.Timeout = defaultTimeout
	}
	return out
}

// Recognize reads the words in an image. It satisfies gopdf.OCREngine.
func (e *Engine) Recognize(img image.Image) ([]gopdf.OCRWord, error) {
	layout, err := e.RecognizeLayout(img)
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
// hierarchy in an image while respecting ctx cancellation and deadlines.
func (e *Engine) RecognizeLayoutContext(ctx context.Context, img image.Image) (gopdf.OCRPageLayout, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("vision: %w", err)
	}
	if img == nil {
		return gopdf.OCRPageLayout{}, nil
	}
	b := img.Bounds()
	imgW, imgH := b.Dx(), b.Dy()
	if imgW <= 0 || imgH <= 0 {
		return gopdf.OCRPageLayout{}, nil
	}

	in, cleanup, err := writeTempPNG(img)
	if err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("vision: encoding temporary image: %w", err)
	}
	defer cleanup()

	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("vision: %w", err)
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if e.opts.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, e.opts.Timeout)
		defer cancel()
	}

	args := e.buildArgs(in)
	cmd := exec.CommandContext(runCtx, e.helperPath, args...)
	cmd.WaitDelay = 5 * time.Second
	stdout := newLimitedBuffer(maxStdoutBytes)
	stderr := newLimitedBuffer(maxStderrBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return gopdf.OCRPageLayout{}, fmt.Errorf("vision: %w", ctx.Err())
		}
		if runCtx.Err() != nil {
			return gopdf.OCRPageLayout{}, fmt.Errorf("vision: timed out after %s: %w", e.opts.Timeout, runCtx.Err())
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return gopdf.OCRPageLayout{}, fmt.Errorf("vision: %w: %s", err, msg)
		}
		return gopdf.OCRPageLayout{}, fmt.Errorf("vision: %w", err)
	}
	if stdout.Truncated() {
		return gopdf.OCRPageLayout{}, fmt.Errorf("vision: helper output exceeded %d bytes", maxStdoutBytes)
	}

	words, err := parseVisionJSON(stdout.Bytes(), imgW, imgH)
	if err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	return gopdf.OCRPageLayout{Words: words}, nil
}

func (e *Engine) buildArgs(imagePath string) []string {
	args := []string{imagePath}
	if e.opts.Fast {
		args = append(args, "--fast")
	}
	if e.opts.DisableLanguageCorrection {
		args = append(args, "--no-correction")
	}
	if e.opts.MinimumTextHeight > 0 {
		args = append(args, "--min-height", strconv.FormatFloat(float64(e.opts.MinimumTextHeight), 'f', 6, 32))
	}
	if len(e.opts.Languages) > 0 {
		args = append(args, "--langs", strings.Join(e.opts.Languages, ","))
	}
	return args
}

func writeTempPNG(img image.Image) (string, func(), error) {
	dir, err := os.MkdirTemp("", "gopdf-vision-")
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
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(f, img); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return in, cleanup, nil
}

type visionJSONOutput struct {
	Words []visionJSONWord `json:"words"`
}

type visionJSONWord struct {
	Text string  `json:"text"`
	X    int     `json:"x"`
	Y    int     `json:"y"`
	W    int     `json:"w"`
	H    int     `json:"h"`
	Conf float64 `json:"conf"`
	Line int     `json:"line"`
	Word int     `json:"word"`
}

type lineGroup struct {
	srcLine int
	words   []gopdf.OCRLayoutWord
	minX    int
	minY    int
	maxX    int
	maxY    int
	medH    int
}

// parseVisionJSON decodes the JSON payload emitted by the Objective-C helper,
// clamps word coordinates to [0, imgW) x [0, imgH), and organizes words into
// reading-order Block / Paragraph / Line / WordNum hierarchy.
func parseVisionJSON(data []byte, imgW, imgH int) ([]gopdf.OCRLayoutWord, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var payload visionJSONOutput
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, fmt.Errorf("vision: invalid helper JSON output: %w", err)
	}
	if len(payload.Words) == 0 {
		return nil, nil
	}

	var order []int
	byLine := make(map[int][]gopdf.OCRLayoutWord)
	synthLine := 0

	for _, rw := range payload.Words {
		text := strings.TrimSpace(rw.Text)
		if text == "" {
			continue
		}
		x, y, w, h, ok := clampBox(rw.X, rw.Y, rw.W, rw.H, imgW, imgH)
		if !ok {
			continue
		}
		conf := clampConf(rw.Conf)
		lineID := rw.Line
		if lineID <= 0 {
			synthLine--
			lineID = synthLine
		}
		if _, exists := byLine[lineID]; !exists {
			order = append(order, lineID)
		}
		byLine[lineID] = append(byLine[lineID], gopdf.OCRLayoutWord{
			OCRWord: gopdf.OCRWord{
				Text:       text,
				X:          x,
				Y:          y,
				W:          w,
				H:          h,
				Confidence: conf,
			},
			Line:    lineID,
			WordNum: rw.Word,
		})
	}
	if len(order) == 0 {
		return nil, nil
	}

	groups := make([]lineGroup, 0, len(order))
	for _, lid := range order {
		ws := byLine[lid]
		sort.SliceStable(ws, func(i, j int) bool {
			if ws[i].X != ws[j].X {
				return ws[i].X < ws[j].X
			}
			return ws[i].WordNum < ws[j].WordNum
		})
		g := lineGroup{
			srcLine: lid,
			words:   ws,
			minX:    ws[0].X,
			minY:    ws[0].Y,
			maxX:    ws[0].X + ws[0].W,
			maxY:    ws[0].Y + ws[0].H,
		}
		heights := make([]int, len(ws))
		for i, w := range ws {
			if w.X < g.minX {
				g.minX = w.X
			}
			if w.Y < g.minY {
				g.minY = w.Y
			}
			if w.X+w.W > g.maxX {
				g.maxX = w.X + w.W
			}
			if w.Y+w.H > g.maxY {
				g.maxY = w.Y + w.H
			}
			heights[i] = w.H
		}
		sort.Ints(heights)
		g.medH = heights[len(heights)/2]
		if g.medH < 1 {
			g.medH = 1
		}
		groups = append(groups, g)
	}

	// Deterministic top-to-bottom, left-to-right reading order without fuzzy
	// comparator transitivity hazards: sort strictly by (minY, minX), cluster
	// vertically overlapping lines into visual rows, then sort each row by minX.
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].minY != groups[j].minY {
			return groups[i].minY < groups[j].minY
		}
		return groups[i].minX < groups[j].minX
	})

	var ordered []lineGroup
	for i := 0; i < len(groups); {
		row := []lineGroup{groups[i]}
		rowTop := groups[i].minY
		rowBot := groups[i].maxY
		rowH := groups[i].medH
		j := i + 1
		for j < len(groups) {
			cand := groups[j]
			if sameVisualRow(rowTop, rowBot, rowH, cand.minY, cand.maxY, cand.medH) {
				row = append(row, cand)
				if cand.minY < rowTop {
					rowTop = cand.minY
				}
				if cand.maxY > rowBot {
					rowBot = cand.maxY
				}
				if cand.medH > rowH {
					rowH = cand.medH
				}
				j++
			} else {
				break
			}
		}
		sort.SliceStable(row, func(a, b int) bool {
			if row[a].minX != row[b].minX {
				return row[a].minX < row[b].minX
			}
			return row[a].minY < row[b].minY
		})
		ordered = append(ordered, row...)
		i = j
	}

	// Assign 1-based Block, Paragraph, Line, and WordNum IDs so every distinct
	// Vision observation has a unique (Block, Paragraph, Line) key.
	out := make([]gopdf.OCRLayoutWord, 0, len(payload.Words))
	block := 1
	paragraph := 1
	lineInPar := 0
	for idx, g := range ordered {
		if idx == 0 {
			lineInPar = 1
		} else {
			prev := ordered[idx-1]
			minH := prev.medH
			maxH := g.medH
			if maxH < minH {
				minH, maxH = maxH, minH
			}
			if minH < 1 {
				minH = 1
			}
			vGap := g.minY - prev.maxY
			sideBySide := sameVisualRow(prev.minY, prev.maxY, prev.medH, g.minY, g.maxY, g.medH)
			heightJump := float64(maxH) > 1.5*float64(minH)
			noHorizOverlap := g.maxX <= prev.minX || prev.maxX <= g.minX
			indentShift := int(math.Abs(float64(g.minX-prev.minX))) > 2*minH

			switch {
			case sideBySide || noHorizOverlap || float64(vGap) > 1.8*float64(minH) || heightJump:
				block++
				paragraph = 1
				lineInPar = 1
			case float64(vGap) > 0.75*float64(minH) || (indentShift && float64(vGap) > 0.2*float64(minH)):
				paragraph++
				lineInPar = 1
			default:
				lineInPar++
			}
		}

		for wi, w := range g.words {
			w.Block = block
			w.Paragraph = paragraph
			w.Line = lineInPar
			w.WordNum = wi + 1
			out = append(out, w)
		}
	}
	return out, nil
}

func sameVisualRow(topA, botA, hA, topB, botB, hB int) bool {
	overlap := min(botA, botB) - max(topA, topB)
	refH := min(hA, hB)
	if refH < 1 {
		refH = 1
	}
	if overlap > 0 && float64(overlap) >= 0.45*float64(refH) {
		return true
	}
	midA := float64(topA+botA) / 2.0
	midB := float64(topB+botB) / 2.0
	return math.Abs(midA-midB) <= 0.4*float64(refH)
}

func clampBox(x, y, w, h, imgW, imgH int) (int, int, int, int, bool) {
	if w <= 0 {
		w = 1
	}
	if h <= 0 {
		h = 1
	}
	if imgW <= 0 || imgH <= 0 {
		if x < 0 {
			w += x
			x = 0
		}
		if y < 0 {
			h += y
			y = 0
		}
		if w < 1 {
			w = 1
		}
		if h < 1 {
			h = 1
		}
		return x, y, w, h, true
	}
	x0 := x
	y0 := y
	x1 := x + w
	y1 := y + h
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > imgW {
		x1 = imgW
	}
	if y1 > imgH {
		y1 = imgH
	}
	if x0 >= imgW {
		x0 = imgW - 1
	}
	if y0 >= imgH {
		y0 = imgH - 1
	}
	cw := x1 - x0
	ch := y1 - y0
	if cw < 1 {
		cw = 1
		if x0+cw > imgW {
			x0 = max(0, imgW-1)
		}
	}
	if ch < 1 {
		ch = 1
		if y0+ch > imgH {
			y0 = max(0, imgH-1)
		}
	}
	return x0, y0, cw, ch, true
}

func clampConf(c float64) float64 {
	if math.IsNaN(c) || math.IsInf(c, 0) {
		return 0
	}
	if c < 0 {
		return 0
	}
	if c > 1 {
		return 1
	}
	return c
}

func helperBinaryName() string {
	sum := sha256.Sum256([]byte(visionObjCSource))
	return fmt.Sprintf("gopdf-vision-%s-%s", runtime.GOARCH, hex.EncodeToString(sum[:8]))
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

func (b *limitedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

func defaultCacheDirs() []string {
	userCache, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(userCache) == "" {
		return nil
	}
	return []string{filepath.Join(userCache, cacheSubdir)}
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false
	}
	return info.Mode()&0o111 != 0
}

func validateSecureDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("vision: refusing symlink cache directory %q", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("vision: cache path %q is not a directory", dir)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("vision: cache directory %q is group/world-writable (mode %#o)", dir, info.Mode().Perm())
	}
	if err := verifyFileOwner(info); err != nil {
		return err
	}
	return nil
}

func validateSecureBinary(binPath string) error {
	if err := validateSecureDir(filepath.Dir(binPath)); err != nil {
		return err
	}
	info, err := os.Lstat(binPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("vision: refusing symlink helper binary %q", binPath)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("vision: helper binary %q is not a non-empty regular file", binPath)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("vision: helper binary %q is not executable", binPath)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("vision: helper binary %q is group/world-writable (mode %#o)", binPath, info.Mode().Perm())
	}
	if err := verifyFileOwner(info); err != nil {
		return err
	}
	return nil
}

func ensureHelperBinary(explicitCacheDir string) (string, string, error) {
	compileMu.Lock()
	defer compileMu.Unlock()

	binName := helperBinaryName()
	explicit := strings.TrimSpace(explicitCacheDir)

	if explicit != "" {
		if _, err := os.Lstat(explicit); err == nil {
			if verr := validateSecureDir(explicit); verr != nil {
				return "", "", verr
			}
			binPath := filepath.Join(explicit, binName)
			if _, berr := os.Lstat(binPath); berr == nil {
				if verr := validateSecureBinary(binPath); verr != nil {
					return "", "", verr
				}
				return binPath, "", nil
			}
		}
	} else {
		// Fast path: reuse an already cached, validated helper binary.
		for _, dir := range defaultCacheDirs() {
			binPath := filepath.Join(dir, binName)
			if validateSecureBinary(binPath) == nil {
				return binPath, "", nil
			}
		}
	}

	if !isExecutableFile(clangPath) {
		return "", "", fmt.Errorf("vision: %s not found; install Xcode Command Line Tools (xcode-select --install)", clangPath)
	}

	var (
		cacheDir     string
		ephemeralDir string
		dirErr       error
	)

	if explicit != "" {
		if err := os.MkdirAll(explicit, 0o700); err != nil {
			return "", "", fmt.Errorf("vision: preparing cache directory: %w", err)
		}
		if err := validateSecureDir(explicit); err != nil {
			return "", "", err
		}
		probe, err := os.CreateTemp(explicit, ".gopdf-vision-probe-*")
		if err != nil {
			return "", "", fmt.Errorf("vision: preparing cache directory: %w", err)
		}
		probePath := probe.Name()
		_ = probe.Close()
		_ = os.Remove(probePath)
		cacheDir = explicit
	} else {
		for _, dir := range defaultCacheDirs() {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				dirErr = err
				continue
			}
			if err := validateSecureDir(dir); err != nil {
				dirErr = err
				continue
			}
			binPath := filepath.Join(dir, binName)
			if _, berr := os.Lstat(binPath); berr == nil {
				if verr := validateSecureBinary(binPath); verr == nil {
					return binPath, "", nil
				} else {
					dirErr = verr
					continue
				}
			}
			probe, err := os.CreateTemp(dir, ".gopdf-vision-probe-*")
			if err != nil {
				dirErr = err
				continue
			}
			probePath := probe.Name()
			_ = probe.Close()
			_ = os.Remove(probePath)
			cacheDir = dir
			break
		}
		if cacheDir == "" {
			tmpDir, err := os.MkdirTemp("", "gopdf-vision-*")
			if err != nil {
				if dirErr != nil {
					return "", "", fmt.Errorf("vision: preparing cache directory (%v) and ephemeral fallback: %w", dirErr, err)
				}
				return "", "", fmt.Errorf("vision: creating ephemeral cache directory: %w", err)
			}
			if err := os.Chmod(tmpDir, 0o700); err != nil {
				_ = os.RemoveAll(tmpDir)
				return "", "", fmt.Errorf("vision: securing ephemeral cache directory: %w", err)
			}
			if err := validateSecureDir(tmpDir); err != nil {
				_ = os.RemoveAll(tmpDir)
				return "", "", err
			}
			cacheDir = tmpDir
			ephemeralDir = tmpDir
		}
	}

	cleanupEphemeralOnErr := func() {
		if ephemeralDir != "" {
			_ = os.RemoveAll(ephemeralDir)
		}
	}

	binPath := filepath.Join(cacheDir, binName)
	if _, err := os.Lstat(binPath); err == nil {
		if verr := validateSecureBinary(binPath); verr != nil {
			cleanupEphemeralOnErr()
			return "", "", verr
		}
		return binPath, ephemeralDir, nil
	}

	buildDir, err := os.MkdirTemp("", "gopdf-vision-build-")
	if err != nil {
		cleanupEphemeralOnErr()
		return "", "", fmt.Errorf("vision: creating temp build dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(buildDir) }()

	srcPath := filepath.Join(buildDir, "vision_ocr.m")
	if err := os.WriteFile(srcPath, []byte(visionObjCSource), 0o600); err != nil {
		cleanupEphemeralOnErr()
		return "", "", fmt.Errorf("vision: writing Vision helper source: %w", err)
	}

	// Create temporary output file inside cacheDir so os.Rename is atomic on
	// the same filesystem.
	tmpOut, err := os.CreateTemp(cacheDir, ".gopdf-vision-bin-*")
	if err != nil {
		cleanupEphemeralOnErr()
		return "", "", fmt.Errorf("vision: creating temp binary path: %w", err)
	}
	tmpBinPath := tmpOut.Name()
	_ = tmpOut.Close()
	defer func() { _ = os.Remove(tmpBinPath) }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, clangPath,
		"-fobjc-arc",
		"-O2",
		"-framework", "Foundation",
		"-framework", "Vision",
		"-framework", "CoreGraphics",
		"-framework", "ImageIO",
		srcPath,
		"-o", tmpBinPath,
	)
	cmd.WaitDelay = 5 * time.Second
	clangOut := newLimitedBuffer(maxStderrBytes)
	cmd.Stdout = clangOut
	cmd.Stderr = clangOut
	if err := cmd.Run(); err != nil {
		cleanupEphemeralOnErr()
		if ctx.Err() != nil {
			return "", "", fmt.Errorf("vision: clang compilation timed out: %w", ctx.Err())
		}
		return "", "", fmt.Errorf("vision: compiling Apple Vision helper failed: %w: %s",
			err, strings.TrimSpace(clangOut.String()))
	}

	if err := os.Chmod(tmpBinPath, 0o700); err != nil {
		cleanupEphemeralOnErr()
		return "", "", fmt.Errorf("vision: chmod helper binary: %w", err)
	}
	if err := os.Rename(tmpBinPath, binPath); err != nil {
		// Another process may have raced and installed the exact same binary.
		if validateSecureBinary(binPath) == nil {
			return binPath, ephemeralDir, nil
		}
		cleanupEphemeralOnErr()
		return "", "", fmt.Errorf("vision: installing helper binary: %w", err)
	}
	if err := validateSecureBinary(binPath); err != nil {
		cleanupEphemeralOnErr()
		return "", "", fmt.Errorf("vision: compiled helper binary failed security verification: %w", err)
	}
	return binPath, ephemeralDir, nil
}

const visionObjCSource = `#import <Foundation/Foundation.h>
#import <Vision/Vision.h>
#import <CoreGraphics/CoreGraphics.h>
#import <ImageIO/ImageIO.h>
#import <math.h>
#import <stdio.h>
#import <stdlib.h>

static void failMsg(NSString *msg) {
    fprintf(stderr, "%s\n", [msg UTF8String]);
    exit(1);
}

static NSString *mapLanguageCode(NSString *code) {
    NSString *low = [[code stringByTrimmingCharactersInSet:[NSCharacterSet whitespaceAndNewlineCharacterSet]] lowercaseString];
    if ([low isEqualToString:@"eng"]) return @"en-US";
    if ([low isEqualToString:@"deu"] || [low isEqualToString:@"ger"]) return @"de-DE";
    if ([low isEqualToString:@"fra"] || [low isEqualToString:@"fre"]) return @"fr-FR";
    if ([low isEqualToString:@"spa"]) return @"es-ES";
    if ([low isEqualToString:@"ita"]) return @"it-IT";
    if ([low isEqualToString:@"por"]) return @"pt-BR";
    if ([low isEqualToString:@"rus"]) return @"ru-RU";
    if ([low isEqualToString:@"ukr"]) return @"uk-UA";
    if ([low isEqualToString:@"jpn"]) return @"ja-JP";
    if ([low isEqualToString:@"kor"]) return @"ko-KR";
    if ([low isEqualToString:@"chi_sim"] || [low isEqualToString:@"zho"] || [low isEqualToString:@"chs"]) return @"zh-Hans";
    if ([low isEqualToString:@"chi_tra"] || [low isEqualToString:@"cht"]) return @"zh-Hant";
    if ([low isEqualToString:@"ara"]) return @"ar-SA";
    if ([low isEqualToString:@"tha"]) return @"th-TH";
    if ([low isEqualToString:@"vie"]) return @"vi-VN";
    return code;
}

static CGImageRef createResizedCGImage(CGImageRef src, size_t maxSide) {
    size_t w = CGImageGetWidth(src);
    size_t h = CGImageGetHeight(src);
    size_t longest = w > h ? w : h;
    if (longest <= maxSide || maxSide == 0) {
        return NULL;
    }
    double scale = (double)maxSide / (double)longest;
    size_t nw = (size_t)llround((double)w * scale);
    size_t nh = (size_t)llround((double)h * scale);
    if (nw < 1) nw = 1;
    if (nh < 1) nh = 1;
    CGColorSpaceRef cs = CGColorSpaceCreateDeviceRGB();
    if (!cs) return NULL;
    CGContextRef ctx = CGBitmapContextCreate(NULL, nw, nh, 8, 0, cs, (CGBitmapInfo)kCGImageAlphaPremultipliedLast);
    CGColorSpaceRelease(cs);
    if (!ctx) return NULL;
    CGContextSetInterpolationQuality(ctx, kCGInterpolationHigh);
    CGContextDrawImage(ctx, CGRectMake(0, 0, (CGFloat)nw, (CGFloat)nh), src);
    CGImageRef out = CGBitmapContextCreateImage(ctx);
    CGContextRelease(ctx);
    return out;
}

int main(int argc, const char *argv[]) {
    @autoreleasepool {
        NSString *imagePath = nil;
        BOOL fast = NO;
        BOOL noCorrection = NO;
        float minHeight = 0.0f;
        NSMutableArray<NSString *> *langs = [NSMutableArray array];

        for (int i = 1; i < argc; i++) {
            NSString *arg = [NSString stringWithUTF8String:argv[i]];
            if ([arg isEqualToString:@"--fast"]) {
                fast = YES;
            } else if ([arg isEqualToString:@"--no-correction"]) {
                noCorrection = YES;
            } else if ([arg isEqualToString:@"--min-height"]) {
                if (i + 1 >= argc) failMsg(@"invalid value for --min-height");
                i++;
                minHeight = strtof(argv[i], NULL);
            } else if ([arg isEqualToString:@"--langs"]) {
                if (i + 1 >= argc) failMsg(@"missing value for --langs");
                i++;
                NSString *csv = [NSString stringWithUTF8String:argv[i]];
                for (NSString *part in [csv componentsSeparatedByString:@","]) {
                    NSString *tok = [part stringByTrimmingCharactersInSet:[NSCharacterSet whitespaceAndNewlineCharacterSet]];
                    if (tok.length > 0) [langs addObject:tok];
                }
            } else if ([arg hasPrefix:@"--"]) {
                failMsg([NSString stringWithFormat:@"unknown flag: %@", arg]);
            } else if (imagePath == nil) {
                imagePath = arg;
            } else {
                failMsg([NSString stringWithFormat:@"unexpected argument: %@", arg]);
            }
        }

        if (imagePath == nil || imagePath.length == 0) {
            failMsg(@"usage: gopdf-vision <image_path> [--fast] [--no-correction] [--min-height <f>] [--langs <csv>]");
        }

        NSURL *url = [NSURL fileURLWithPath:imagePath];
        CGImageSourceRef src = CGImageSourceCreateWithURL((__bridge CFURLRef)url, NULL);
        if (!src) failMsg([NSString stringWithFormat:@"failed to load image: %@", imagePath]);
        CGImageRef cgImage = CGImageSourceCreateImageAtIndex(src, 0, NULL);
        if (!cgImage) {
            CFRelease(src);
            failMsg([NSString stringWithFormat:@"failed to decode image: %@", imagePath]);
        }

        CGImagePropertyOrientation orientation = kCGImagePropertyOrientationUp;
        CFDictionaryRef props = CGImageSourceCopyPropertiesAtIndex(src, 0, NULL);
        if (props) {
            CFNumberRef orientNum = CFDictionaryGetValue(props, kCGImagePropertyOrientation);
            if (orientNum) {
                uint32_t rawOrient = 0;
                if (CFNumberGetValue(orientNum, kCFNumberSInt32Type, &rawOrient) && rawOrient >= 1 && rawOrient <= 8) {
                    orientation = (CGImagePropertyOrientation)rawOrient;
                }
            }
            CFRelease(props);
        }
        CFRelease(src);

        double imgW = (double)CGImageGetWidth(cgImage);
        double imgH = (double)CGImageGetHeight(cgImage);
        if (orientation == kCGImagePropertyOrientationLeft ||
            orientation == kCGImagePropertyOrientationRight ||
            orientation == kCGImagePropertyOrientationLeftMirrored ||
            orientation == kCGImagePropertyOrientationRightMirrored) {
            double tmp = imgW;
            imgW = imgH;
            imgH = tmp;
        }

        VNRecognizeTextRequest *request = [[VNRecognizeTextRequest alloc] init];
        request.recognitionLevel = fast ? VNRequestTextRecognitionLevelFast : VNRequestTextRecognitionLevelAccurate;
        request.usesLanguageCorrection = !noCorrection;
        if (minHeight > 0.0f) {
            request.minimumTextHeight = minHeight;
        }

        BOOL autoDetect = (langs.count == 0);
        NSMutableArray<NSString *> *explicitLangs = [NSMutableArray array];
        for (NSString *lang in langs) {
            if ([lang caseInsensitiveCompare:@"auto"] == NSOrderedSame) {
                autoDetect = YES;
            } else {
                [explicitLangs addObject:mapLanguageCode(lang)];
            }
        }
        if (explicitLangs.count > 0) {
            request.recognitionLanguages = explicitLangs;
        }
        if (@available(macOS 13.0, *)) {
            request.automaticallyDetectsLanguage = autoDetect;
        }

        NSError *err = nil;
        VNImageRequestHandler *handler = [[VNImageRequestHandler alloc] initWithCGImage:cgImage orientation:orientation options:@{}];
        BOOL ok = [handler performRequests:@[request] error:&err];
        if (!ok) {
            // Fallback for sandboxed/headless environments where CVPixelBuffer allocation
            // rejects oversized surfaces: retry on a high-quality 1600px copy while keeping
            // normalized [0..1] box mapping anchored to original imgW x imgH.
            CGImageRef small = createResizedCGImage(cgImage, 1600);
            if (small) {
                NSError *retryErr = nil;
                VNImageRequestHandler *retryHandler = [[VNImageRequestHandler alloc] initWithCGImage:small orientation:orientation options:@{}];
                ok = [retryHandler performRequests:@[request] error:&retryErr];
                CGImageRelease(small);
                if (!ok) {
                    CGImageRelease(cgImage);
                    failMsg([NSString stringWithFormat:@"vision request failed: %@", retryErr ? retryErr.localizedDescription : @"unknown"]);
                }
            } else {
                CGImageRelease(cgImage);
                failMsg([NSString stringWithFormat:@"vision request failed: %@", err ? err.localizedDescription : @"unknown"]);
            }
        }
        CGImageRelease(cgImage);

        NSMutableArray<NSDictionary *> *words = [NSMutableArray array];
        NSCharacterSet *ws = [NSCharacterSet whitespaceAndNewlineCharacterSet];
        NSInteger lineNum = 0;

        for (VNRecognizedTextObservation *obs in request.results) {
            VNRecognizedText *cand = [[obs topCandidates:1] firstObject];
            if (!cand) continue;
            NSString *fullText = cand.string;
            NSUInteger len = fullText.length;
            if (len == 0) continue;

            NSMutableArray<NSValue *> *ranges = [NSMutableArray array];
            NSUInteger idx = 0;
            while (idx < len) {
                while (idx < len && [ws characterIsMember:[fullText characterAtIndex:idx]]) idx++;
                if (idx >= len) break;
                NSUInteger start = idx;
                while (idx < len && ![ws characterIsMember:[fullText characterAtIndex:idx]]) idx++;
                [ranges addObject:[NSValue valueWithRange:NSMakeRange(start, idx - start)]];
            }
            if (ranges.count == 0) continue;

            lineNum++;
            double conf = (double)cand.confidence;
            CGRect obsBox = obs.boundingBox;

            NSInteger wordIdx = 0;
            for (NSValue *rv in ranges) {
                wordIdx++;
                NSRange r = [rv rangeValue];
                NSString *token = [fullText substringWithRange:r];

                CGRect finalBox = CGRectZero;
                BOOL hasBox = NO;
                NSError *boxErr = nil;
                VNRectangleObservation *rectObs = [cand boundingBoxForRange:r error:&boxErr];
                if (rectObs && rectObs.boundingBox.size.width > 0 && rectObs.boundingBox.size.height > 0) {
                    finalBox = rectObs.boundingBox;
                    hasBox = YES;
                }
                if (!hasBox) {
                    double fracX = (double)r.location / (double)len;
                    double fracW = (double)r.length / (double)len;
                    double minW = 1.0 / (imgW > 1.0 ? imgW : 1.0);
                    double bw = obsBox.size.width * fracW;
                    if (bw < minW) bw = minW;
                    finalBox = CGRectMake(obsBox.origin.x + obsBox.size.width * fracX, obsBox.origin.y, bw, obsBox.size.height);
                }

                long px = llround(CGRectGetMinX(finalBox) * imgW);
                long py = llround((1.0 - CGRectGetMaxY(finalBox)) * imgH);
                long pw = llround(CGRectGetWidth(finalBox) * imgW);
                long ph = llround(CGRectGetHeight(finalBox) * imgH);
                if (pw < 1) pw = 1;
                if (ph < 1) ph = 1;

                [words addObject:@{
                    @"text": token,
                    @"x": @(px),
                    @"y": @(py),
                    @"w": @(pw),
                    @"h": @(ph),
                    @"conf": @(conf),
                    @"line": @(lineNum),
                    @"word": @(wordIdx),
                }];
            }
        }

        NSError *jsonErr = nil;
        NSData *jsonData = [NSJSONSerialization dataWithJSONObject:@{@"words": words} options:0 error:&jsonErr];
        if (!jsonData) {
            failMsg([NSString stringWithFormat:@"failed to encode JSON: %@", jsonErr ? jsonErr.localizedDescription : @"unknown"]);
        }
        fwrite(jsonData.bytes, 1, jsonData.length, stdout);
    }
    return 0;
}
`

// OCRConfigFingerprint describes the options that change what the engine
// reads, for resumable conversions (gopdf.OCRConfigFingerprinter).
func (e *Engine) OCRConfigFingerprint() string {
	return fmt.Sprintf("vision|l=%q|fast=%v|nocorr=%v|minh=%g",
		e.opts.Languages, e.opts.Fast, e.opts.DisableLanguageCorrection, e.opts.MinimumTextHeight)
}
