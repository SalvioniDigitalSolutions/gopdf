// Package winocr provides a 100% local native Windows 10/11 OCR engine backed
// by Microsoft's WinRT Windows.Media.Ocr.OcrEngine API.
//
// It requires zero cgo and zero third-party Go dependencies: it compiles
// cleanly on all platforms (darwin, linux, windows) and, on Windows, invokes an
// embedded PowerShell WinRT script against a fast lossless temporary PNG file.
// All recognition executes strictly offline on the local machine.
package winocr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

const (
	defaultTimeout    = 2 * time.Minute
	waitDelayOnCancel = 250 * time.Millisecond
	maxStdoutBytes    = 64 << 20 // 64 MiB safety cap on PowerShell JSON stdout
	maxStderrBytes    = 1 << 20  // 1 MiB safety cap on PowerShell stderr
)

// ErrUnsupportedOS is returned by New on non-Windows operating systems when no
// custom Binary override is supplied.
var ErrUnsupportedOS = errors.New("winocr: Windows OCR is only supported on Windows")

// Options configures the Windows native OCR engine.
type Options struct {
	// Binary overrides the PowerShell executable to invoke.
	//
	// When empty on Windows, New locates Windows PowerShell 5.1
	// (%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe, falling
	// back to powershell.exe on PATH), which natively projects WinRT types.
	// PowerShell 7+ (pwsh) is intentionally not used because .NET removed
	// built-in WinRT type projection. On non-Windows systems, leaving Binary
	// empty returns ErrUnsupportedOS; setting a custom Binary allows
	// cross-platform testing of subprocess plumbing and cancellation against a
	// local mock executable.
	Binary string

	// Languages specifies preferred OCR languages as BCP-47 tags (e.g. "en-US",
	// "de-DE") or Tesseract/ISO-639 codes (e.g. "eng", "deu"), which are
	// automatically normalized to BCP-47. Empty or "auto" uses the Windows user
	// profile languages (TryCreateFromUserProfileLanguages).
	Languages []string

	// Timeout bounds a single recognition call. Zero defaults to two minutes.
	Timeout time.Duration
}

// Engine reads text locally using Windows 10/11 WinRT OCR via PowerShell.
// Engine is safe for concurrent use.
type Engine struct {
	opts Options
}

var (
	_ gopdf.OCREngine        = (*Engine)(nil)
	_ gopdf.LayoutOCREngine  = (*Engine)(nil)
	_ gopdf.ContextOCREngine = (*Engine)(nil)
)

// Available reports whether native Windows OCR can be invoked on this host.
// It returns true only on Windows when Windows PowerShell 5.1 (powershell.exe)
// is available.
func Available() bool {
	if runtime.GOOS != "windows" {
		return false
	}
	_, err := findPowerShell()
	return err == nil
}

func findPowerShell() (string, error) {
	// Require Windows PowerShell 5.1 (powershell.exe) because WinRT
	// ContentType=WindowsRuntime type projection is built into .NET Framework
	// and was removed in PowerShell 7+ (pwsh).
	if sysRoot := strings.TrimSpace(os.Getenv("SystemRoot")); sysRoot != "" {
		pinned := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		if info, err := os.Stat(pinned); err == nil && !info.IsDir() {
			return pinned, nil
		}
	}
	if path, err := exec.LookPath("powershell.exe"); err == nil {
		return path, nil
	}
	return "", errors.New("winocr: Windows PowerShell 5.1 (powershell.exe) was not found")
}

// New validates platform support and PowerShell availability and returns a
// ready Windows OCR Engine.
//
// On non-Windows platforms (runtime.GOOS != "windows"), New returns
// ErrUnsupportedOS unless a custom opts.Binary is provided.
func New(opts Options) (*Engine, error) {
	norm := normalizeOptions(opts)

	if norm.Binary == "" {
		if runtime.GOOS != "windows" {
			return nil, fmt.Errorf("%w (current OS: %s)", ErrUnsupportedOS, runtime.GOOS)
		}
		bin, err := findPowerShell()
		if err != nil {
			return nil, err
		}
		norm.Binary = bin
	} else {
		path, err := exec.LookPath(norm.Binary)
		if err != nil {
			return nil, fmt.Errorf("winocr: binary %q not found on PATH: %w", norm.Binary, err)
		}
		norm.Binary = path
	}

	return &Engine{opts: norm}, nil
}

func normalizeOptions(opts Options) Options {
	out := opts
	out.Binary = strings.TrimSpace(opts.Binary)
	if len(opts.Languages) > 0 {
		seen := make(map[string]bool, len(opts.Languages))
		langs := make([]string, 0, len(opts.Languages))
		for _, raw := range opts.Languages {
			tag := NormalizeLanguage(raw)
			if tag == "" || seen[tag] {
				continue
			}
			seen[tag] = true
			langs = append(langs, tag)
		}
		out.Languages = langs
	}
	if out.Timeout <= 0 {
		out.Timeout = defaultTimeout
	}
	return out
}

// NormalizeLanguage maps common Tesseract / ISO-639 language codes and loose
// locale strings into canonical BCP-47 tags accepted by Windows.Globalization.Language
// (for example, "eng" -> "en-US", "deu" -> "de-DE", "en_gb" -> "en-GB").
// Empty strings and "auto" return "".
func NormalizeLanguage(code string) string {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return ""
	}
	low := strings.ToLower(trimmed)
	if low == "auto" {
		return ""
	}
	if mapped, ok := languageAliasMap[low]; ok {
		return mapped
	}

	norm := strings.ReplaceAll(trimmed, "_", "-")
	if mapped, ok := languageAliasMap[strings.ToLower(norm)]; ok {
		return mapped
	}

	parts := strings.Split(norm, "-")
	clean := make([]string, 0, len(parts))
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		switch {
		case i == 0:
			clean = append(clean, strings.ToLower(part))
		case len(part) == 4 && isASCIIAlpha(part):
			// Script subtag (e.g. Hans, Hant, Latn, Cyrl).
			clean = append(clean, strings.ToUpper(part[:1])+strings.ToLower(part[1:]))
		case (len(part) == 2 && isASCIIAlpha(part)) || (len(part) == 3 && isASCIIDigits(part)):
			// Region subtag (e.g. US, DE, GB, 419).
			clean = append(clean, strings.ToUpper(part))
		default:
			clean = append(clean, strings.ToLower(part))
		}
	}
	return strings.Join(clean, "-")
}

func isASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return len(s) > 0
}

func isASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

var languageAliasMap = map[string]string{
	"eng":     "en-US",
	"en":      "en-US",
	"deu":     "de-DE",
	"ger":     "de-DE",
	"de":      "de-DE",
	"fra":     "fr-FR",
	"fre":     "fr-FR",
	"fr":      "fr-FR",
	"spa":     "es-ES",
	"es":      "es-ES",
	"ita":     "it-IT",
	"it":      "it-IT",
	"por":     "pt-BR",
	"pt":      "pt-BR",
	"nld":     "nl-NL",
	"dut":     "nl-NL",
	"nl":      "nl-NL",
	"pol":     "pl-PL",
	"pl":      "pl-PL",
	"rus":     "ru-RU",
	"ru":      "ru-RU",
	"ukr":     "uk-UA",
	"uk":      "uk-UA",
	"ces":     "cs-CZ",
	"cze":     "cs-CZ",
	"cs":      "cs-CZ",
	"swe":     "sv-SE",
	"sv":      "sv-SE",
	"nor":     "nb-NO",
	"nob":     "nb-NO",
	"nb":      "nb-NO",
	"no":      "nb-NO",
	"dan":     "da-DK",
	"da":      "da-DK",
	"fin":     "fi-FI",
	"fi":      "fi-FI",
	"tur":     "tr-TR",
	"tr":      "tr-TR",
	"ell":     "el-GR",
	"gre":     "el-GR",
	"el":      "el-GR",
	"ara":     "ar-SA",
	"ar":      "ar-SA",
	"heb":     "he-IL",
	"he":      "he-IL",
	"iw":      "he-IL",
	"hin":     "hi-IN",
	"hi":      "hi-IN",
	"jpn":     "ja-JP",
	"ja":      "ja-JP",
	"kor":     "ko-KR",
	"ko":      "ko-KR",
	"chi_sim": "zh-Hans",
	"chi-sim": "zh-Hans",
	"zho":     "zh-Hans",
	"chs":     "zh-Hans",
	"zh":      "zh-Hans",
	"zh-hans": "zh-Hans",
	"chi_tra": "zh-Hant",
	"chi-tra": "zh-Hant",
	"cht":     "zh-Hant",
	"zh-hant": "zh-Hant",
	"tha":     "th-TH",
	"th":      "th-TH",
	"vie":     "vi-VN",
	"vi":      "vi-VN",
	"ron":     "ro-RO",
	"rum":     "ro-RO",
	"ro":      "ro-RO",
	"hun":     "hu-HU",
	"hu":      "hu-HU",
	"bul":     "bg-BG",
	"bg":      "bg-BG",
	"hrv":     "hr-HR",
	"hr":      "hr-HR",
	"slk":     "sk-SK",
	"slo":     "sk-SK",
	"sk":      "sk-SK",
	"slv":     "sl-SI",
	"sl":      "sl-SI",
	"srp":     "sr-Latn-RS",
	"sr":      "sr-Latn-RS",
}

// Recognize reads the words in img. It satisfies gopdf.OCREngine.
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

// RecognizeLayout reads the words and structural layout hierarchy in img.
// It satisfies gopdf.LayoutOCREngine.
func (e *Engine) RecognizeLayout(img image.Image) (gopdf.OCRPageLayout, error) {
	return e.RecognizeLayoutContext(context.Background(), img)
}

// RecognizeLayoutContext reads the words and structural layout hierarchy in img
// while honoring caller cancellation and deadlines. It satisfies
// gopdf.ContextOCREngine.
func (e *Engine) RecognizeLayoutContext(ctx context.Context, img image.Image) (gopdf.OCRPageLayout, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("winocr: %w", err)
	}
	if img == nil {
		return gopdf.OCRPageLayout{}, nil
	}
	b := img.Bounds()
	imgW, imgH := b.Dx(), b.Dy()
	if imgW <= 0 || imgH <= 0 {
		return gopdf.OCRPageLayout{}, nil
	}

	imgPath, scriptPath, cleanup, err := writeTempInputs(img)
	if err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("winocr: preparing temporary inputs: %w", err)
	}
	defer cleanup()

	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("winocr: %w", err)
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if e.opts.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, e.opts.Timeout)
		defer cancel()
	}

	args := e.buildArgs(scriptPath, imgPath)
	cmd := exec.CommandContext(runCtx, e.opts.Binary, args...)
	cmd.WaitDelay = waitDelayOnCancel
	stdout := newLimitedBuffer(maxStdoutBytes)
	stderr := newLimitedBuffer(maxStderrBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return gopdf.OCRPageLayout{}, fmt.Errorf("winocr: %w", ctx.Err())
		}
		if runCtx.Err() != nil {
			return gopdf.OCRPageLayout{}, fmt.Errorf("winocr: timed out after %s: %w", e.opts.Timeout, runCtx.Err())
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return gopdf.OCRPageLayout{}, fmt.Errorf("winocr: %w: %s", err, msg)
		}
		return gopdf.OCRPageLayout{}, fmt.Errorf("winocr: %w", err)
	}
	if stdout.Truncated() {
		return gopdf.OCRPageLayout{}, fmt.Errorf("winocr: PowerShell stdout exceeded %d bytes", maxStdoutBytes)
	}

	return parseWinOCRJSON(stdout.Bytes(), imgW, imgH)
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

func (e *Engine) buildArgs(scriptPath, imagePath string) []string {
	args := []string{
		"-NoProfile",
		"-NonInteractive",
		"-ExecutionPolicy", "Bypass",
		"-File", scriptPath,
		"-ImagePath", imagePath,
	}
	if len(e.opts.Languages) > 0 {
		args = append(args, "-Language", strings.Join(e.opts.Languages, ","))
	}
	return args
}

func writeTempInputs(img image.Image) (imgPath, scriptPath string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "gopdf-winocr-")
	if err != nil {
		return "", "", nil, err
	}
	// A relative TMPDIR gives a relative path, which the child resolves
	// against its own working directory (Options.WorkDir) and which can
	// start with "-" and read as an option. Make it absolute.
	if abs, aerr := filepath.Abs(dir); aerr == nil {
		dir = abs
	}
	cleanup = func() { _ = os.RemoveAll(dir) }

	imgPath = filepath.Join(dir, "page.png")
	f, err := os.Create(imgPath)
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	// Lossless uncompressed PNG matches ocr/tesseract and ocr/vision for fast
	// local round-trip encoding before BitmapDecoder loads it.
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(f, img); err != nil {
		_ = f.Close()
		cleanup()
		return "", "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", "", nil, err
	}

	scriptPath = filepath.Join(dir, "winocr.ps1")
	if err := os.WriteFile(scriptPath, []byte(winOCRPowerShellScript), 0o600); err != nil {
		cleanup()
		return "", "", nil, err
	}
	return imgPath, scriptPath, cleanup, nil
}

type winOCRJSONOutput struct {
	Words []winOCRJSONWord `json:"words"`
	Angle float64          `json:"angle"`
}

type winOCRJSONWord struct {
	Text string   `json:"text"`
	X    float64  `json:"x"`
	Y    float64  `json:"y"`
	W    float64  `json:"w"`
	H    float64  `json:"h"`
	Conf *float64 `json:"conf"`
	Line int      `json:"line"`
	Word int      `json:"word"`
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

// parseWinOCRJSON decodes the JSON output emitted by the PowerShell WinRT
// script, clamps word boxes to [0, imgW) x [0, imgH), and assigns reading-order
// Block / Paragraph / Line / WordNum hierarchy.
func parseWinOCRJSON(data []byte, imgW, imgH int) (gopdf.OCRPageLayout, error) {
	trimmed := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 {
		return gopdf.OCRPageLayout{}, nil
	}

	var payload winOCRJSONOutput
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("winocr: invalid PowerShell JSON output: %w", err)
	}

	var skew float64
	if !math.IsNaN(payload.Angle) && !math.IsInf(payload.Angle, 0) {
		skew = payload.Angle
	}

	if len(payload.Words) == 0 {
		return gopdf.OCRPageLayout{SkewDeg: skew}, nil
	}

	var (
		order     []int
		byLine    = make(map[int][]gopdf.OCRLayoutWord)
		unlabeled []gopdf.OCRLayoutWord
	)

	for _, rw := range payload.Words {
		text := strings.TrimSpace(rw.Text)
		if text == "" {
			continue
		}
		x, y, w, h, ok := clampBox(
			int(math.Round(rw.X)),
			int(math.Round(rw.Y)),
			int(math.Round(rw.W)),
			int(math.Round(rw.H)),
			imgW, imgH,
		)
		if !ok {
			continue
		}
		conf := 1.0
		if rw.Conf != nil {
			conf = clampConf(*rw.Conf)
		}
		lw := gopdf.OCRLayoutWord{
			OCRWord: gopdf.OCRWord{
				Text:       text,
				X:          x,
				Y:          y,
				W:          w,
				H:          h,
				Confidence: conf,
			},
			Line:    rw.Line,
			WordNum: rw.Word,
		}
		if rw.Line <= 0 {
			unlabeled = append(unlabeled, lw)
			continue
		}
		if _, exists := byLine[rw.Line]; !exists {
			order = append(order, rw.Line)
		}
		byLine[rw.Line] = append(byLine[rw.Line], lw)
	}

	groups := make([]lineGroup, 0, len(order)+len(unlabeled))
	for _, lid := range order {
		groups = append(groups, makeLineGroup(lid, byLine[lid]))
	}
	if len(unlabeled) > 0 {
		groups = append(groups, clusterUnlabeledWords(unlabeled)...)
	}
	if len(groups) == 0 {
		return gopdf.OCRPageLayout{SkewDeg: skew}, nil
	}

	// Deterministic top-to-bottom, left-to-right reading order without fuzzy
	// comparator transitivity hazards.
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].minY != groups[j].minY {
			return groups[i].minY < groups[j].minY
		}
		return groups[i].minX < groups[j].minX
	})

	ordered := make([]lineGroup, 0, len(groups))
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

	return gopdf.OCRPageLayout{
		Words:   out,
		SkewDeg: skew,
	}, nil
}

func makeLineGroup(srcLine int, ws []gopdf.OCRLayoutWord) lineGroup {
	sort.SliceStable(ws, func(i, j int) bool {
		if ws[i].X != ws[j].X {
			return ws[i].X < ws[j].X
		}
		return ws[i].WordNum < ws[j].WordNum
	})
	g := lineGroup{
		srcLine: srcLine,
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
	return g
}

func clusterUnlabeledWords(words []gopdf.OCRLayoutWord) []lineGroup {
	sort.SliceStable(words, func(i, j int) bool {
		if words[i].Y != words[j].Y {
			return words[i].Y < words[j].Y
		}
		return words[i].X < words[j].X
	})

	var groups []lineGroup
	synth := 0
	for i := 0; i < len(words); {
		row := []gopdf.OCRLayoutWord{words[i]}
		rowTop := words[i].Y
		rowBot := words[i].Y + words[i].H
		rowH := max(1, words[i].H)
		j := i + 1
		for j < len(words) {
			cand := words[j]
			candH := max(1, cand.H)
			if sameVisualRow(rowTop, rowBot, rowH, cand.Y, cand.Y+cand.H, candH) {
				row = append(row, cand)
				if cand.Y < rowTop {
					rowTop = cand.Y
				}
				if cand.Y+cand.H > rowBot {
					rowBot = cand.Y + cand.H
				}
				if candH > rowH {
					rowH = candH
				}
				j++
			} else {
				break
			}
		}
		sort.SliceStable(row, func(a, b int) bool {
			if row[a].X != row[b].X {
				return row[a].X < row[b].X
			}
			return row[a].Y < row[b].Y
		})

		cur := []gopdf.OCRLayoutWord{row[0]}
		curMaxX := row[0].X + row[0].W
		curH := max(1, row[0].H)
		for k := 1; k < len(row); k++ {
			w := row[k]
			refH := min(curH, max(1, w.H))
			hGap := w.X - curMaxX
			heightJump := float64(max(curH, max(1, w.H))) > 1.5*float64(refH)
			if float64(hGap) > 2.5*float64(refH) || heightJump {
				synth--
				groups = append(groups, makeLineGroup(synth, cur))
				cur = []gopdf.OCRLayoutWord{w}
				curMaxX = w.X + w.W
				curH = max(1, w.H)
			} else {
				cur = append(cur, w)
				if w.X+w.W > curMaxX {
					curMaxX = w.X + w.W
				}
				if w.H > curH {
					curH = w.H
				}
			}
		}
		synth--
		groups = append(groups, makeLineGroup(synth, cur))
		i = j
	}
	return groups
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

// winOCRPowerShellScript runs Windows 10/11 WinRT Windows.Media.Ocr.OcrEngine
// completely locally and prints compact UTF-8 JSON to stdout.
const winOCRPowerShellScript = `param(
    [Parameter(Mandatory = $true)]
    [string]$ImagePath,
    [string]$Language = ""
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
$OutputEncoding = [System.Text.UTF8Encoding]::new($false)

try {
    Add-Type -AssemblyName System.Runtime.WindowsRuntime
    [void][Windows.Storage.StorageFile, Windows.Storage, ContentType = WindowsRuntime]
    [void][Windows.Storage.FileAccessMode, Windows.Storage, ContentType = WindowsRuntime]
    [void][Windows.Storage.Streams.IRandomAccessStream, Windows.Storage.Streams, ContentType = WindowsRuntime]
    [void][Windows.Graphics.Imaging.BitmapDecoder, Windows.Graphics.Imaging, ContentType = WindowsRuntime]
    [void][Windows.Graphics.Imaging.SoftwareBitmap, Windows.Graphics.Imaging, ContentType = WindowsRuntime]
    [void][Windows.Media.Ocr.OcrEngine, Windows.Media.Ocr, ContentType = WindowsRuntime]
    [void][Windows.Media.Ocr.OcrResult, Windows.Media.Ocr, ContentType = WindowsRuntime]
    [void][Windows.Globalization.Language, Windows.Globalization, ContentType = WindowsRuntime]

    $asTaskGeneric = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
        $_.Name -eq 'AsTask' -and
        $_.GetParameters().Count -eq 1 -and
        $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`1" + `'
    })[0]

    function Await-WinRT {
        param($WinRtTask, $ResultType)
        $asTask = $asTaskGeneric.MakeGenericMethod($ResultType)
        $netTask = $asTask.Invoke($null, @($WinRtTask))
        $netTask.Wait(-1) | Out-Null
        return $netTask.Result
    }

    $ocrEngine = $null
    if (-not [string]::IsNullOrWhiteSpace($Language)) {
        foreach ($part in ($Language -split ',')) {
            $tag = $part.Trim()
            if ([string]::IsNullOrWhiteSpace($tag) -or $tag -ieq 'auto') {
                continue
            }
            if ([Windows.Globalization.Language]::IsWellFormed($tag)) {
                $langObj = [Windows.Globalization.Language]::new($tag)
                if ([Windows.Media.Ocr.OcrEngine]::IsLanguageSupported($langObj)) {
                    $ocrEngine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromLanguage($langObj)
                    if ($null -ne $ocrEngine) {
                        break
                    }
                }
            }
        }
    }
    if ($null -eq $ocrEngine) {
        $ocrEngine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromUserProfileLanguages()
    }
    if ($null -eq $ocrEngine) {
        [Console]::Error.WriteLine("Windows OCR engine could not be initialized; install a Windows OCR language pack.")
        exit 1
    }

    $fullPath = [System.IO.Path]::GetFullPath($ImagePath)
    $storageFile = Await-WinRT ([Windows.Storage.StorageFile]::GetFileFromPathAsync($fullPath)) ([Windows.Storage.StorageFile])
    $stream = Await-WinRT ($storageFile.OpenAsync([Windows.Storage.FileAccessMode]::Read)) ([Windows.Storage.Streams.IRandomAccessStream])
    $bitmap = $null
    try {
        $decoder = Await-WinRT ([Windows.Graphics.Imaging.BitmapDecoder]::CreateAsync($stream)) ([Windows.Graphics.Imaging.BitmapDecoder])
        $bitmap = Await-WinRT ($decoder.GetSoftwareBitmapAsync()) ([Windows.Graphics.Imaging.SoftwareBitmap])
        $ocrResult = Await-WinRT ($ocrEngine.RecognizeAsync($bitmap)) ([Windows.Media.Ocr.OcrResult])
    } finally {
        if ($null -ne $bitmap) {
            $bitmap.Dispose()
        }
        $stream.Dispose()
    }

    $words = New-Object System.Collections.Generic.List[object]
    $lineIdx = 0
    foreach ($line in $ocrResult.Lines) {
        $lineIdx++
        $wordIdx = 0
        foreach ($w in $line.Words) {
            $wordIdx++
            $rect = $w.BoundingRect
            $words.Add([ordered]@{
                text = [string]$w.Text
                x    = [int][Math]::Round($rect.X)
                y    = [int][Math]::Round($rect.Y)
                w    = [int][Math]::Round($rect.Width)
                h    = [int][Math]::Round($rect.Height)
                line = $lineIdx
                word = $wordIdx
            })
        }
    }

    $angle = 0.0
    if ($null -ne $ocrResult.TextAngle) {
        $angle = [double]$ocrResult.TextAngle
    }

    $payload = [ordered]@{
        words = @($words)
        angle = $angle
    }
    [Console]::Out.Write(($payload | ConvertTo-Json -Compress -Depth 4))
} catch {
    [Console]::Error.WriteLine($_.Exception.Message)
    exit 1
}
`

// OCRConfigFingerprint describes the options that change what the engine
// reads, for resumable conversions (gopdf.OCRConfigFingerprinter).
func (e *Engine) OCRConfigFingerprint() string {
	return fmt.Sprintf("winocr|bin=%q|l=%q", e.opts.Binary, e.opts.Languages)
}
