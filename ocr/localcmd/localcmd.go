// Package localcmd provides a 100% local OCR engine adapter that bridges any
// locally installed neural or handwriting OCR tool (such as PaddleOCR,
// RapidOCR, Surya, EasyOCR, or a custom local script/service) into gopdf.
//
// It requires zero third-party Go dependencies and zero cgo, and operates
// strictly offline via either:
//
//  1. A local subprocess CLI (Options.Command with {image} and {lang}
//     placeholders, or a built-in Options.Preset such as "paddleocr",
//     "rapidocr", "surya", "easyocr", or "json"), or
//  2. A loopback-only local HTTP service (Options.Endpoint strictly restricted
//     to 127.0.0.1, ::1, or localhost, with proxies disabled and loopback-only
//     dialing and redirect validation).
package localcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

const (
	defaultTimeout    = 2 * time.Minute
	maxResponseBytes  = 64 << 20 // 64 MiB safety cap on HTTP/CLI JSON payloads
	maxStderrBytes    = 1 << 20  // 1 MiB safety cap on CLI stderr output
	maxRedirects      = 3
	defaultFormField  = "file"
	defaultLanguage   = "eng"
	waitDelayOnCancel = 250 * time.Millisecond
)

var (
	// ErrNonLoopbackEndpoint is returned when Options.Endpoint targets any host
	// other than the strict local loopback addresses 127.0.0.1, ::1, or
	// localhost, or uses a non-HTTP(S) scheme.
	ErrNonLoopbackEndpoint = errors.New("localcmd: endpoint must target a loopback host (127.0.0.1, ::1, or localhost)")

	// ErrNoTransport is returned when neither Command, a runnable Preset, nor
	// Endpoint is configured.
	ErrNoTransport = errors.New("localcmd: either Command, Preset, or Endpoint must be configured")

	// ErrUnknownPreset is returned when Options.Preset is not a supported name.
	ErrUnknownPreset = errors.New("localcmd: unknown preset")
)

// Supported Preset values.
const (
	PresetJSON      = "json"
	PresetPaddleOCR = "paddleocr"
	PresetRapidOCR  = "rapidocr"
	PresetSurya     = "surya"
	PresetEasyOCR   = "easyocr"
)

// Options configures a local CLI or loopback HTTP OCR engine.
type Options struct {
	// Command specifies a local subprocess invocation (executable + arguments).
	// Any argument containing "{image}" receives the temporary PNG file path,
	// and "{lang}" receives the configured language string (comma-joined when
	// multiple languages are set). If no argument contains "{image}", the temp
	// PNG path is appended as the final argument.
	//
	// Mutually exclusive with Endpoint.
	Command []string

	// Preset selects a built-in local OCR tool profile: "json", "paddleocr",
	// "rapidocr", "surya", or "easyocr".
	//
	// When Command and Endpoint are empty, "paddleocr", "rapidocr", "surya",
	// and "easyocr" resolve to local Python 3 bridge commands. The "json"
	// preset explicitly selects the standard gopdf JSON contract and requires
	// Command or Endpoint. All supported JSON schemas are auto-detected
	// regardless of Preset.
	Preset string

	// Endpoint targets a local loopback-only HTTP OCR service via POST.
	// Only http:// or https:// URLs targeting 127.0.0.1, ::1, or localhost are
	// accepted; any LAN, wildcard, or remote host is rejected with
	// ErrNonLoopbackEndpoint.
	//
	// Mutually exclusive with Command.
	Endpoint string

	// Languages specifies preferred OCR language codes (e.g. {"eng"}, {"deu"},
	// {"en", "fr"}). Defaults to {"eng"}.
	Languages []string

	// Timeout bounds a single recognition call. Zero defaults to two minutes.
	Timeout time.Duration

	// WorkDir optionally sets the working directory for CLI subprocesses.
	WorkDir string

	// Env optionally appends KEY=VALUE environment entries for CLI subprocesses.
	Env []string

	// FormField sets the multipart form file field name sent to Endpoint.
	// Defaults to "file". Ignored when RawImageBody is true.
	FormField string

	// RawImageBody sends the lossless PNG bytes directly as the HTTP POST body
	// with Content-Type: image/png instead of multipart/form-data.
	RawImageBody bool

	// Headers optionally attaches extra HTTP headers to loopback Endpoint
	// requests.
	Headers map[string]string

	// HTTPClient optionally overrides the HTTP client used for Endpoint
	// requests. Even when provided, loopback URL and redirect validation remain
	// strictly enforced.
	HTTPClient *http.Client
}

// Engine executes a local OCR subprocess or loopback HTTP service and parses
// its JSON output into gopdf layout words. Engine is safe for concurrent use.
type Engine struct {
	opts       Options
	command    []string // resolved command template (executable at index 0)
	endpoint   string   // validated loopback endpoint URL
	httpClient *http.Client
}

var (
	_ gopdf.OCREngine        = (*Engine)(nil)
	_ gopdf.LayoutOCREngine  = (*Engine)(nil)
	_ gopdf.ContextOCREngine = (*Engine)(nil)
)

// ValidateLoopbackEndpoint verifies that rawURL is a valid http:// or https://
// URL strictly targeting 127.0.0.1, ::1, or localhost.
func ValidateLoopbackEndpoint(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty endpoint", ErrNonLoopbackEndpoint)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL: %v", ErrNonLoopbackEndpoint, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrNonLoopbackEndpoint, u.Scheme)
	}
	if u.Opaque != "" || u.Host == "" {
		return nil, fmt.Errorf("%w: missing host", ErrNonLoopbackEndpoint)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: empty host", ErrNonLoopbackEndpoint)
	}
	if strings.Contains(host, "%") {
		return nil, fmt.Errorf("%w: zoned host %q is not permitted", ErrNonLoopbackEndpoint, host)
	}
	if !isStrictLoopbackHost(host) {
		return nil, fmt.Errorf("%w: host %q is not allowed", ErrNonLoopbackEndpoint, host)
	}
	return u, nil
}

func isStrictLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	if addr.Is4In6() {
		return false
	}
	return addr == netip.AddrFrom4([4]byte{127, 0, 0, 1}) || addr == netip.IPv6Loopback()
}

// New validates opts and constructs a local OCR Engine.
func New(opts Options) (*Engine, error) {
	if err := validateLanguages(opts.Languages); err != nil {
		return nil, err
	}
	norm := normalizeOptions(opts)

	switch norm.Preset {
	case "", PresetJSON, PresetPaddleOCR, PresetRapidOCR, PresetSurya, PresetEasyOCR:
	default:
		return nil, fmt.Errorf("%w: %q (valid: json, paddleocr, rapidocr, surya, easyocr)", ErrUnknownPreset, opts.Preset)
	}

	hasCmd := len(norm.Command) > 0
	hasEndpoint := norm.Endpoint != ""
	if hasCmd && hasEndpoint {
		return nil, errors.New("localcmd: Command and Endpoint are mutually exclusive")
	}

	if hasEndpoint {
		u, err := ValidateLoopbackEndpoint(norm.Endpoint)
		if err != nil {
			return nil, err
		}
		client, err := buildLoopbackHTTPClient(norm.HTTPClient)
		if err != nil {
			return nil, err
		}
		return &Engine{
			opts:       norm,
			endpoint:   u.String(),
			httpClient: client,
		}, nil
	}

	cmdTemplate := norm.Command
	if !hasCmd {
		if norm.Preset == "" {
			return nil, ErrNoTransport
		}
		if norm.Preset == PresetJSON {
			return nil, fmt.Errorf("%w: preset %q requires Command or Endpoint", ErrNoTransport, PresetJSON)
		}
		var err error
		cmdTemplate, err = presetCommand(norm.Preset)
		if err != nil {
			return nil, err
		}
	}

	if strings.TrimSpace(cmdTemplate[0]) == "" {
		return nil, errors.New("localcmd: empty command executable")
	}
	resolvedBin, err := exec.LookPath(cmdTemplate[0])
	if err != nil {
		return nil, fmt.Errorf("localcmd: executable %q not found on PATH: %w", cmdTemplate[0], err)
	}
	resolvedCmd := make([]string, len(cmdTemplate))
	copy(resolvedCmd, cmdTemplate)
	resolvedCmd[0] = resolvedBin

	return &Engine{
		opts:    norm,
		command: resolvedCmd,
	}, nil
}

func normalizeOptions(opts Options) Options {
	out := opts
	out.Preset = strings.ToLower(strings.TrimSpace(opts.Preset))
	out.Endpoint = strings.TrimSpace(opts.Endpoint)

	if len(opts.Command) > 0 {
		cmd := make([]string, len(opts.Command))
		copy(cmd, opts.Command)
		out.Command = cmd
	}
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
	if len(out.Languages) == 0 {
		out.Languages = []string{defaultLanguage}
	}
	if len(opts.Env) > 0 {
		env := make([]string, len(opts.Env))
		copy(env, opts.Env)
		out.Env = env
	}
	if len(opts.Headers) > 0 {
		hdrs := make(map[string]string, len(opts.Headers))
		for k, v := range opts.Headers {
			hdrs[k] = v
		}
		out.Headers = hdrs
	}
	if out.Timeout <= 0 {
		out.Timeout = defaultTimeout
	}
	if strings.TrimSpace(out.FormField) == "" {
		out.FormField = defaultFormField
	}
	return out
}

func validateLanguageToken(raw string) error {
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return fmt.Errorf("localcmd: invalid language code %q: control characters are not allowed", raw)
		}
	}
	tok := strings.Trim(raw, " ")
	if tok == "" {
		return nil
	}
	if tok[0] == '-' {
		return fmt.Errorf("localcmd: invalid language code %q: must not start with '-'", tok)
	}
	if strings.Contains(tok, "..") || strings.ContainsAny(tok, `/\`) {
		return fmt.Errorf("localcmd: invalid language code %q: path characters are not allowed", tok)
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '_' && c != '-' {
			return fmt.Errorf("localcmd: invalid language code %q: only ASCII letters, digits, '_' and '-' are allowed", tok)
		}
	}
	return nil
}

func validateLanguages(langs []string) error {
	for _, l := range langs {
		if err := validateLanguageToken(l); err != nil {
			return err
		}
	}
	return nil
}

func buildLoopbackHTTPClient(base *http.Client) (*http.Client, error) {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	loopbackDialContext := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid address %q: %v", ErrNonLoopbackEndpoint, addr, err)
		}
		if !isStrictLoopbackHost(host) {
			return nil, fmt.Errorf("%w: refusing to dial %q", ErrNonLoopbackEndpoint, host)
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			return dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		var lastErr error
		dialed := false
		for _, ipAddr := range ips {
			if !ipAddr.IP.IsLoopback() {
				continue
			}
			dialed = true
			target := net.JoinHostPort(ipAddr.IP.String(), port)
			conn, derr := dialer.DialContext(ctx, network, target)
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		if !dialed {
			return nil, fmt.Errorf("%w: host %q did not resolve to a loopback IP", ErrNonLoopbackEndpoint, host)
		}
		return nil, lastErr
	}

	var transport http.RoundTripper
	if base != nil && base.Transport != nil {
		ht, ok := base.Transport.(*http.Transport)
		if !ok {
			return nil, fmt.Errorf("%w: custom non-*http.Transport RoundTripper is not permitted", ErrNonLoopbackEndpoint)
		}
		cloned := ht.Clone()
		cloned.Proxy = nil
		cloned.DialContext = loopbackDialContext
		cloned.DialTLSContext = nil
		cloned.DialTLS = nil
		cloned.Dial = nil
		transport = cloned
	} else {
		transport = &http.Transport{
			Proxy:                 nil, // Never allow HTTP_PROXY/HTTPS_PROXY to divert loopback traffic.
			DialContext:           loopbackDialContext,
			MaxIdleConns:          10,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("localcmd: stopped after %d redirects", maxRedirects)
			}
			if _, err := ValidateLoopbackEndpoint(req.URL.String()); err != nil {
				return fmt.Errorf("localcmd: blocked non-loopback redirect: %w", err)
			}
			if base != nil && base.CheckRedirect != nil {
				return base.CheckRedirect(req, via)
			}
			return nil
		},
	}
	if base != nil {
		client.Jar = base.Jar
		client.Timeout = base.Timeout
	}
	return client, nil
}

func findPython() (string, error) {
	for _, candidate := range []string{"python3", "python"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path, nil
		}
	}
	return "", errors.New("localcmd: python3/python not found on PATH for preset execution")
}

func presetCommand(preset string) ([]string, error) {
	py, err := findPython()
	if err != nil {
		return nil, err
	}
	script, err := presetScript(preset)
	if err != nil {
		return nil, err
	}
	return []string{py, "-c", presetSysPathGuard + script, "{image}", "{lang}"}, nil
}

// presetSysPathGuard runs before every preset bridge script. "python -c"
// puts the current working directory first on sys.path, so a json.py or
// paddleocr.py lying in the directory scan2pdf is run from (often a folder of
// downloaded documents) would be imported and executed in place of the real
// module. sys is built in and cannot itself be shadowed.
const presetSysPathGuard = `import sys
if sys.path and sys.path[0] in ("", "."):
    del sys.path[0]
`

func presetScript(preset string) (string, error) {
	switch preset {
	case PresetPaddleOCR:
		return paddleOCRPythonScript, nil
	case PresetRapidOCR:
		return rapidOCRPythonScript, nil
	case PresetSurya:
		return suryaPythonScript, nil
	case PresetEasyOCR:
		return easyOCRPythonScript, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrUnknownPreset, preset)
	}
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
		return gopdf.OCRPageLayout{}, fmt.Errorf("localcmd: %w", err)
	}
	if img == nil {
		return gopdf.OCRPageLayout{}, nil
	}
	b := img.Bounds()
	imgW, imgH := b.Dx(), b.Dy()
	if imgW <= 0 || imgH <= 0 {
		return gopdf.OCRPageLayout{}, nil
	}

	var (
		raw []byte
		err error
	)
	if e.endpoint != "" {
		raw, err = e.runHTTP(ctx, img)
	} else {
		raw, err = e.runCLI(ctx, img)
	}
	if err != nil {
		return gopdf.OCRPageLayout{}, err
	}

	words, err := ParseOutput(raw, imgW, imgH)
	if err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	return gopdf.OCRPageLayout{Words: words}, nil
}

func (e *Engine) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if e.opts.Timeout > 0 {
		return context.WithTimeout(ctx, e.opts.Timeout)
	}
	return ctx, func() {}
}

func (e *Engine) buildCommandArgs(imagePath string) (string, []string) {
	langArg := strings.Join(e.opts.Languages, ",")
	bin := e.command[0]
	args := make([]string, 0, len(e.command))
	hasImagePlaceholder := false
	replacer := strings.NewReplacer("{image}", imagePath, "{lang}", langArg)
	for _, tmpl := range e.command[1:] {
		if strings.Contains(tmpl, "{image}") {
			hasImagePlaceholder = true
		}
		args = append(args, replacer.Replace(tmpl))
	}
	if !hasImagePlaceholder {
		args = append(args, imagePath)
	}
	return bin, args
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

func (e *Engine) runCLI(ctx context.Context, img image.Image) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("localcmd: %w", err)
	}
	in, cleanup, err := writeTempPNG(img)
	if err != nil {
		return nil, fmt.Errorf("localcmd: encoding temporary PNG: %w", err)
	}
	defer cleanup()

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("localcmd: %w", err)
	}

	runCtx, cancel := e.withTimeout(ctx)
	defer cancel()

	bin, args := e.buildCommandArgs(in)
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.WaitDelay = waitDelayOnCancel
	if e.opts.WorkDir != "" {
		cmd.Dir = e.opts.WorkDir
	}
	if len(e.opts.Env) > 0 {
		cmd.Env = append(os.Environ(), e.opts.Env...)
	}
	stdout := newLimitedBuffer(maxResponseBytes)
	stderr := newLimitedBuffer(maxStderrBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("localcmd: %w", ctx.Err())
		}
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("localcmd: command timed out after %s: %w", e.opts.Timeout, runCtx.Err())
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("localcmd: %w: %s", err, msg)
		}
		return nil, fmt.Errorf("localcmd: %w", err)
	}
	if stdout.Truncated() {
		return nil, fmt.Errorf("localcmd: CLI output exceeded %d bytes", maxResponseBytes)
	}
	return stdout.Bytes(), nil
}

func (e *Engine) runHTTP(ctx context.Context, img image.Image) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("localcmd: %w", err)
	}
	if _, err := ValidateLoopbackEndpoint(e.endpoint); err != nil {
		return nil, err
	}

	var pngBuf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&pngBuf, img); err != nil {
		return nil, fmt.Errorf("localcmd: encoding PNG: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("localcmd: %w", err)
	}

	var (
		reqBody     bytes.Buffer
		contentType string
	)
	if e.opts.RawImageBody {
		reqBody = pngBuf
		contentType = "image/png"
	} else {
		mw := multipart.NewWriter(&reqBody)
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="page.png"`, escapeQuotes(e.opts.FormField)))
		h.Set("Content-Type", "image/png")
		fw, err := mw.CreatePart(h)
		if err != nil {
			return nil, fmt.Errorf("localcmd: building multipart request: %w", err)
		}
		if _, err := fw.Write(pngBuf.Bytes()); err != nil {
			return nil, fmt.Errorf("localcmd: writing multipart image: %w", err)
		}
		if len(e.opts.Languages) > 0 {
			if err := mw.WriteField("lang", strings.Join(e.opts.Languages, ",")); err != nil {
				return nil, fmt.Errorf("localcmd: writing multipart lang field: %w", err)
			}
		}
		if err := mw.Close(); err != nil {
			return nil, fmt.Errorf("localcmd: closing multipart writer: %w", err)
		}
		contentType = mw.FormDataContentType()
	}

	runCtx, cancel := e.withTimeout(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(runCtx, http.MethodPost, e.endpoint, &reqBody)
	if err != nil {
		return nil, fmt.Errorf("localcmd: creating HTTP request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	if len(e.opts.Languages) > 0 {
		req.Header.Set("X-OCR-Languages", strings.Join(e.opts.Languages, ","))
	}
	for k, v := range e.opts.Headers {
		req.Header.Set(k, v)
	}

	resp, err := e.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("localcmd: %w", ctx.Err())
		}
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("localcmd: HTTP request timed out after %s: %w", e.opts.Timeout, runCtx.Err())
		}
		return nil, fmt.Errorf("localcmd: HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("localcmd: %w", ctx.Err())
		}
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("localcmd: reading HTTP response timed out after %s: %w", e.opts.Timeout, runCtx.Err())
		}
		return nil, fmt.Errorf("localcmd: reading HTTP response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("localcmd: HTTP response exceeded %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 512 {
			snippet = snippet[:512] + "..."
		}
		if snippet != "" {
			return nil, fmt.Errorf("localcmd: HTTP %d from %s: %s", resp.StatusCode, e.endpoint, snippet)
		}
		return nil, fmt.Errorf("localcmd: HTTP %d from %s", resp.StatusCode, e.endpoint)
	}
	return body, nil
}

func escapeQuotes(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `"`, `\"`)
}

func writeTempPNG(img image.Image) (string, func(), error) {
	dir, err := os.MkdirTemp("", "gopdf-localcmd-")
	if err != nil {
		return "", nil, err
	}
	// A relative TMPDIR gives a relative path, which the child resolves
	// against its own working directory (Options.WorkDir) and which can
	// start with "-" and read as an option. Make it absolute.
	if abs, aerr := filepath.Abs(dir); aerr == nil {
		dir = abs
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	in := filepath.Join(dir, "page.png")
	f, err := os.Create(in)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	// Temporary OCR input PNGs are read once locally and deleted immediately;
	// skipping deflate makes encoding much faster with identical lossless pixels.
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(f, img); err != nil {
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

// --- JSON Schema Parsing, Proportional Word Splitting, and Layout Grouping ---

type rawDetection struct {
	text      string
	x, y      int
	w, h      int
	conf      float64
	block     int
	paragraph int
	line      int
	wordNum   int
	baseline  int
	pointSize float64
	bold      bool
	italic    bool
	serif     bool
	monospace bool
	fromLine  bool // true when each source item represents a full line (e.g. PaddleOCR/Surya)
}

type standardJSONPayload struct {
	Words []standardJSONWord `json:"words"`
}

type standardJSONWord struct {
	Text       string   `json:"text"`
	X          float64  `json:"x"`
	Y          float64  `json:"y"`
	W          float64  `json:"w"`
	H          float64  `json:"h"`
	Conf       *float64 `json:"conf"`
	Confidence *float64 `json:"confidence"`
	Score      *float64 `json:"score"`
	Block      int      `json:"block"`
	Paragraph  int      `json:"paragraph"`
	Par        int      `json:"par"`
	Line       int      `json:"line"`
	Word       int      `json:"word"`
	Baseline   int      `json:"baseline"`
	PointSize  float64  `json:"point_size"`
	Bold       bool     `json:"bold"`
	Italic     bool     `json:"italic"`
	Serif      bool     `json:"serif"`
	Monospace  bool     `json:"monospace"`
}

type quadObjectItem struct {
	Box        [][]float64 `json:"box"`
	Polygon    [][]float64 `json:"polygon"`
	Points     [][]float64 `json:"points"`
	BBox       []float64   `json:"bbox"`
	Text       string      `json:"text"`
	Score      *float64    `json:"score"`
	Confidence *float64    `json:"confidence"`
	Conf       *float64    `json:"conf"`
}

type suryaPayload struct {
	Pages     []suryaPage     `json:"pages"`
	TextLines []suryaTextLine `json:"text_lines"`
}

type suryaPage struct {
	TextLines []suryaTextLine `json:"text_lines"`
}

type suryaTextLine struct {
	Text       string      `json:"text"`
	BBox       []float64   `json:"bbox"`
	Polygon    [][]float64 `json:"polygon"`
	Confidence *float64    `json:"confidence"`
	Score      *float64    `json:"score"`
}

// ParseOutput decodes OCR JSON output from any supported local schema (standard
// gopdf JSON, quad-polygon object list, nested array PaddleOCR/RapidOCR/EasyOCR
// format, or Surya JSON), clamps boxes to [0, imgW) x [0, imgH), splits
// multi-word line boxes proportionally into word boxes, and assigns reading-order
// Block / Paragraph / Line / WordNum hierarchy.
func ParseOutput(data []byte, imgW, imgH int) ([]gopdf.OCRLayoutWord, error) {
	trimmed := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 {
		return nil, nil
	}

	var rawVal any
	if err := json.Unmarshal(trimmed, &rawVal); err != nil {
		return nil, fmt.Errorf("localcmd: invalid JSON output: %w", err)
	}

	var (
		dets []rawDetection
		err  error
	)
	switch trimmed[0] {
	case '{':
		dets, err = parseObjectSchema(trimmed)
	case '[':
		dets, err = parseArraySchema(trimmed)
	default:
		return nil, fmt.Errorf("localcmd: unsupported JSON root token %q", string(trimmed[:1]))
	}
	if err != nil {
		return nil, err
	}
	if len(dets) == 0 {
		return nil, nil
	}
	return buildLayoutWords(dets, imgW, imgH), nil
}

func parseObjectSchema(data []byte) ([]rawDetection, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("localcmd: invalid JSON object: %w", err)
	}
	if _, hasWords := top["words"]; hasWords {
		var payload standardJSONPayload
		if err := json.Unmarshal(data, &payload); err != nil {
			return nil, fmt.Errorf("localcmd: invalid standard words JSON: %w", err)
		}
		out := make([]rawDetection, 0, len(payload.Words))
		for _, w := range payload.Words {
			text := strings.TrimSpace(w.Text)
			if text == "" {
				continue
			}
			par := w.Paragraph
			if par == 0 {
				par = w.Par
			}
			conf := pickConfidence(w.Conf, w.Confidence, w.Score)
			out = append(out, rawDetection{
				text:      text,
				x:         int(math.Round(w.X)),
				y:         int(math.Round(w.Y)),
				w:         int(math.Round(w.W)),
				h:         int(math.Round(w.H)),
				conf:      conf,
				block:     w.Block,
				paragraph: par,
				line:      w.Line,
				wordNum:   w.Word,
				baseline:  w.Baseline,
				pointSize: w.PointSize,
				bold:      w.Bold,
				italic:    w.Italic,
				serif:     w.Serif,
				monospace: w.Monospace,
			})
		}
		return out, nil
	}

	if _, hasPages := top["pages"]; hasPages {
		return parseSuryaJSON(data)
	}
	if _, hasLines := top["text_lines"]; hasLines {
		return parseSuryaJSON(data)
	}

	// Support wrapped quad-object lists such as {"results":[...]} or {"data":[...]}.
	for _, key := range []string{"results", "data", "lines", "items"} {
		if rawList, ok := top[key]; ok {
			trimmed := bytes.TrimSpace(rawList)
			if len(trimmed) > 0 && trimmed[0] == '[' {
				return parseArraySchema(trimmed)
			}
		}
	}

	return nil, errors.New("localcmd: unrecognized JSON object schema (expected \"words\", \"pages\", or \"text_lines\")")
}

func parseSuryaJSON(data []byte) ([]rawDetection, error) {
	var payload suryaPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("localcmd: invalid Surya JSON: %w", err)
	}
	var allLines []suryaTextLine
	if len(payload.Pages) > 0 {
		for _, p := range payload.Pages {
			allLines = append(allLines, p.TextLines...)
		}
	} else {
		allLines = payload.TextLines
	}
	out := make([]rawDetection, 0, len(allLines))
	for i, tl := range allLines {
		text := strings.TrimSpace(tl.Text)
		if text == "" {
			continue
		}
		x, y, w, h, ok := bboxOrQuadToRect(tl.BBox, tl.Polygon)
		if !ok {
			continue
		}
		out = append(out, rawDetection{
			text:     text,
			x:        x,
			y:        y,
			w:        w,
			h:        h,
			conf:     pickConfidence(tl.Confidence, tl.Score),
			line:     i + 1,
			fromLine: true,
		})
	}
	return out, nil
}

func parseArraySchema(data []byte) ([]rawDetection, error) {
	var elems []json.RawMessage
	if err := json.Unmarshal(data, &elems); err != nil {
		return nil, fmt.Errorf("localcmd: invalid JSON array: %w", err)
	}
	if len(elems) == 0 {
		return nil, nil
	}

	// Inspect first non-null element to choose between quad objects and nested arrays.
	var first byte
	for _, el := range elems {
		t := bytes.TrimSpace(el)
		if len(t) == 0 || bytes.Equal(t, []byte("null")) {
			continue
		}
		first = t[0]
		break
	}
	if first == 0 {
		// e.g. [null] returned by PaddleOCR on a blank page.
		return nil, nil
	}

	if first == '{' {
		var items []quadObjectItem
		if err := json.Unmarshal(data, &items); err != nil {
			return nil, fmt.Errorf("localcmd: invalid quad-object list JSON: %w", err)
		}
		out := make([]rawDetection, 0, len(items))
		for i, item := range items {
			text := strings.TrimSpace(item.Text)
			if text == "" {
				continue
			}
			poly := item.Box
			if len(poly) == 0 {
				poly = item.Polygon
			}
			if len(poly) == 0 {
				poly = item.Points
			}
			x, y, w, h, ok := bboxOrQuadToRect(item.BBox, poly)
			if !ok {
				continue
			}
			out = append(out, rawDetection{
				text:     text,
				x:        x,
				y:        y,
				w:        w,
				h:        h,
				conf:     pickConfidence(item.Score, item.Confidence, item.Conf),
				line:     i + 1,
				fromLine: true,
			})
		}
		return out, nil
	}

	if first == '[' {
		return parseNestedArrayDetections(elems)
	}

	return nil, fmt.Errorf("localcmd: unsupported JSON array element token %q", string(first))
}

// parseNestedArrayDetections handles PaddleOCR/RapidOCR/EasyOCR nested array forms:
//   - [[[[x1,y1],[x2,y2],[x3,y3],[x4,y4]], ["text", 0.95]], ...]
//   - [[[[x1,y1],[x2,y2],[x3,y3],[x4,y4]], "text", 0.95], ...]
//   - Outer page-wrapped form: [[ [[[x1,y1],...], ["text", 0.95]], ... ]]
func parseNestedArrayDetections(elems []json.RawMessage) ([]rawDetection, error) {
	var out []rawDetection
	lineSeq := 0
	var walk func(items []json.RawMessage, depth int) error
	walk = func(items []json.RawMessage, depth int) error {
		if depth > 4 {
			return errors.New("localcmd: nested array OCR JSON exceeded max nesting depth")
		}
		for _, rawEl := range items {
			t := bytes.TrimSpace(rawEl)
			if len(t) == 0 || bytes.Equal(t, []byte("null")) {
				continue
			}
			if t[0] != '[' {
				return errors.New("localcmd: malformed nested array OCR entry")
			}
			var tuple []json.RawMessage
			if err := json.Unmarshal(t, &tuple); err != nil {
				return fmt.Errorf("localcmd: invalid nested array tuple: %w", err)
			}
			if len(tuple) == 0 {
				continue
			}

			// Try interpreting tuple as a single detection:
			// [quad, [text, score]] or [quad, text, score] or [quad, text]
			if det, ok := tryParseNestedTuple(tuple); ok {
				lineSeq++
				det.line = lineSeq
				det.fromLine = true
				out = append(out, det)
				continue
			}

			// Otherwise treat tuple as a page wrapper list of detections (PaddleOCR outer list).
			if err := walk(tuple, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(elems, 0); err != nil {
		return nil, err
	}
	return out, nil
}

func tryParseNestedTuple(tuple []json.RawMessage) (rawDetection, bool) {
	if len(tuple) < 2 || len(tuple) > 3 {
		return rawDetection{}, false
	}
	var poly [][]float64
	if err := json.Unmarshal(tuple[0], &poly); err != nil || len(poly) < 2 {
		return rawDetection{}, false
	}
	x, y, w, h, ok := quadToRect(poly)
	if !ok {
		return rawDetection{}, false
	}

	var (
		text string
		conf = 1.0
	)
	second := bytes.TrimSpace(tuple[1])
	if len(second) == 0 {
		return rawDetection{}, false
	}
	switch second[0] {
	case '[':
		// ["text", 0.95] (or ["text"])
		var pair []json.RawMessage
		if err := json.Unmarshal(second, &pair); err != nil || len(pair) == 0 {
			return rawDetection{}, false
		}
		if err := json.Unmarshal(pair[0], &text); err != nil {
			return rawDetection{}, false
		}
		if len(pair) >= 2 {
			var sc float64
			if err := json.Unmarshal(pair[1], &sc); err == nil {
				conf = clampConf(sc)
			}
		}
	case '"':
		// [quad, "text", 0.95] or [quad, "text"]
		if err := json.Unmarshal(second, &text); err != nil {
			return rawDetection{}, false
		}
		if len(tuple) == 3 {
			var sc float64
			if err := json.Unmarshal(tuple[2], &sc); err == nil {
				conf = clampConf(sc)
			}
		}
	default:
		return rawDetection{}, false
	}

	text = strings.TrimSpace(text)
	if text == "" {
		return rawDetection{}, true
	}
	return rawDetection{
		text: text,
		x:    x,
		y:    y,
		w:    w,
		h:    h,
		conf: conf,
	}, true
}

func bboxOrQuadToRect(bbox []float64, poly [][]float64) (int, int, int, int, bool) {
	if len(bbox) >= 4 {
		x0, y0, x1, y1 := bbox[0], bbox[1], bbox[2], bbox[3]
		if x1 < x0 {
			x0, x1 = x1, x0
		}
		if y1 < y0 {
			y0, y1 = y1, y0
		}
		rx := int(math.Round(x0))
		ry := int(math.Round(y0))
		rw := int(math.Round(x1 - x0))
		rh := int(math.Round(y1 - y0))
		return rx, ry, rw, rh, true
	}
	return quadToRect(poly)
}

func quadToRect(poly [][]float64) (int, int, int, int, bool) {
	if len(poly) == 0 {
		return 0, 0, 0, 0, false
	}
	minX := math.Inf(1)
	minY := math.Inf(1)
	maxX := math.Inf(-1)
	maxY := math.Inf(-1)
	valid := 0
	for _, pt := range poly {
		if len(pt) < 2 {
			continue
		}
		px, py := pt[0], pt[1]
		if math.IsNaN(px) || math.IsInf(px, 0) || math.IsNaN(py) || math.IsInf(py, 0) {
			continue
		}
		if px < minX {
			minX = px
		}
		if py < minY {
			minY = py
		}
		if px > maxX {
			maxX = px
		}
		if py > maxY {
			maxY = py
		}
		valid++
	}
	if valid == 0 {
		return 0, 0, 0, 0, false
	}
	rx := int(math.Round(minX))
	ry := int(math.Round(minY))
	rw := int(math.Round(maxX - minX))
	rh := int(math.Round(maxY - minY))
	return rx, ry, rw, rh, true
}

func pickConfidence(vals ...*float64) float64 {
	for _, p := range vals {
		if p != nil {
			return clampConf(*p)
		}
	}
	return 1.0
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

// splitDetectionWords clamps a detection's bounding box to [0, imgW) x [0, imgH)
// and splits multi-word line text proportionally across the box width.
func splitDetectionWords(det rawDetection, imgW, imgH int) []gopdf.OCRLayoutWord {
	toks := strings.Fields(det.text)
	if len(toks) == 0 {
		return nil
	}
	bx, by, bw, bh, ok := clampBox(det.x, det.y, det.w, det.h, imgW, imgH)
	if !ok {
		return nil
	}
	if len(toks) == 1 {
		return []gopdf.OCRLayoutWord{{
			OCRWord: gopdf.OCRWord{
				Text:       toks[0],
				X:          bx,
				Y:          by,
				W:          bw,
				H:          bh,
				Confidence: det.conf,
			},
			Block:     det.block,
			Paragraph: det.paragraph,
			Line:      det.line,
			WordNum:   det.wordNum,
			Baseline:  det.baseline,
			PointSize: det.pointSize,
			Bold:      det.bold,
			Italic:    det.italic,
			Serif:     det.serif,
			Monospace: det.monospace,
		}}
	}

	totalUnits := len(toks) - 1 // single space unit between adjacent words
	runeCounts := make([]int, len(toks))
	for i, tok := range toks {
		rc := utf8.RuneCountInString(tok)
		if rc < 1 {
			rc = 1
		}
		runeCounts[i] = rc
		totalUnits += rc
	}

	out := make([]gopdf.OCRLayoutWord, 0, len(toks))
	cursor := 0
	boxRight := bx + bw
	prevEnd := bx
	for i, tok := range toks {
		rc := runeCounts[i]
		startFrac := float64(cursor) / float64(totalUnits)
		endFrac := float64(cursor+rc) / float64(totalUnits)

		wx0 := bx + int(math.Round(startFrac*float64(bw)))
		wx1 := bx + int(math.Round(endFrac*float64(bw)))
		if i == 0 {
			wx0 = bx
		}
		if i == len(toks)-1 {
			wx1 = boxRight
		}
		if i > 0 && wx0 < prevEnd && prevEnd < boxRight {
			wx0 = prevEnd
		}
		if wx0 >= boxRight {
			wx0 = boxRight - 1
		}
		if wx1 <= wx0 {
			wx1 = wx0 + 1
		}
		if wx1 > boxRight {
			wx1 = boxRight
			if wx0 >= wx1 {
				wx0 = max(bx, wx1-1)
			}
		}
		cx, cy, cw, ch, _ := clampBox(wx0, by, wx1-wx0, bh, imgW, imgH)
		prevEnd = cx + cw
		out = append(out, gopdf.OCRLayoutWord{
			OCRWord: gopdf.OCRWord{
				Text:       tok,
				X:          cx,
				Y:          cy,
				W:          cw,
				H:          ch,
				Confidence: det.conf,
			},
			Block:     det.block,
			Paragraph: det.paragraph,
			Line:      det.line,
			WordNum:   i + 1,
			Baseline:  det.baseline,
			PointSize: det.pointSize,
			Bold:      det.bold,
			Italic:    det.italic,
			Serif:     det.serif,
			Monospace: det.monospace,
		})
		cursor += rc + 1
	}
	return out
}

type lineKey struct {
	block     int
	paragraph int
	line      int
}

type lineGroup struct {
	explicitBlock int
	explicitPar   int
	words         []gopdf.OCRLayoutWord
	minX          int
	minY          int
	maxX          int
	maxY          int
	medH          int
}

func buildLayoutWords(dets []rawDetection, imgW, imgH int) []gopdf.OCRLayoutWord {
	var (
		keyOrder  []lineKey
		byKey     = make(map[lineKey][]gopdf.OCRLayoutWord)
		unlabeled []gopdf.OCRLayoutWord
		synthLine = 0
	)

	for _, det := range dets {
		words := splitDetectionWords(det, imgW, imgH)
		if len(words) == 0 {
			continue
		}
		if det.fromLine {
			synthLine--
			k := lineKey{block: det.block, paragraph: det.paragraph, line: synthLine}
			keyOrder = append(keyOrder, k)
			byKey[k] = append(byKey[k], words...)
			continue
		}
		if det.line > 0 || det.block > 0 {
			lineID := det.line
			if lineID <= 0 {
				synthLine--
				lineID = synthLine
			}
			k := lineKey{block: det.block, paragraph: det.paragraph, line: lineID}
			if _, exists := byKey[k]; !exists {
				keyOrder = append(keyOrder, k)
			}
			byKey[k] = append(byKey[k], words...)
			continue
		}
		if len(words) > 1 {
			// A multi-word standard JSON entry without an explicit line ID stays
			// grouped as one line.
			synthLine--
			k := lineKey{line: synthLine}
			keyOrder = append(keyOrder, k)
			byKey[k] = append(byKey[k], words...)
			continue
		}
		unlabeled = append(unlabeled, words...)
	}

	groups := make([]lineGroup, 0, len(keyOrder)+len(unlabeled))
	for _, k := range keyOrder {
		groups = append(groups, makeLineGroup(byKey[k], k.block, k.paragraph))
	}
	if len(unlabeled) > 0 {
		groups = append(groups, clusterUnlabeledWords(unlabeled)...)
	}
	if len(groups) == 0 {
		return nil
	}

	ordered := sortGroupsReadingOrder(groups)

	out := make([]gopdf.OCRLayoutWord, 0, len(dets))
	block := 1
	paragraph := 1
	lineInPar := 0
	for idx, g := range ordered {
		if idx == 0 {
			lineInPar = 1
		} else {
			prev := ordered[idx-1]
			switch {
			case prev.explicitBlock > 0 && g.explicitBlock > 0:
				switch {
				case g.explicitBlock != prev.explicitBlock:
					block++
					paragraph = 1
					lineInPar = 1
				case prev.explicitPar > 0 && g.explicitPar > 0 && g.explicitPar != prev.explicitPar:
					paragraph++
					lineInPar = 1
				default:
					lineInPar++
				}
			default:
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
		}

		for wi, w := range g.words {
			w.Block = block
			w.Paragraph = paragraph
			w.Line = lineInPar
			w.WordNum = wi + 1
			out = append(out, w)
		}
	}
	return out
}

func makeLineGroup(ws []gopdf.OCRLayoutWord, explicitBlock, explicitPar int) lineGroup {
	sort.SliceStable(ws, func(i, j int) bool {
		if ws[i].X != ws[j].X {
			return ws[i].X < ws[j].X
		}
		return ws[i].WordNum < ws[j].WordNum
	})
	g := lineGroup{
		explicitBlock: explicitBlock,
		explicitPar:   explicitPar,
		words:         ws,
		minX:          ws[0].X,
		minY:          ws[0].Y,
		maxX:          ws[0].X + ws[0].W,
		maxY:          ws[0].Y + ws[0].H,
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

// clusterUnlabeledWords groups single words lacking explicit line IDs into
// visual rows and merges horizontally adjacent words into line groups while
// keeping widely separated columns distinct.
func clusterUnlabeledWords(words []gopdf.OCRLayoutWord) []lineGroup {
	sort.SliceStable(words, func(i, j int) bool {
		if words[i].Y != words[j].Y {
			return words[i].Y < words[j].Y
		}
		return words[i].X < words[j].X
	})

	var groups []lineGroup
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
				groups = append(groups, makeLineGroup(cur, 0, 0))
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
		groups = append(groups, makeLineGroup(cur, 0, 0))
		i = j
	}
	return groups
}

func sortGroupsReadingOrder(groups []lineGroup) []lineGroup {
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
	return ordered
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

// --- Built-in Local Python OCR Bridge Scripts (100% offline/local) ---

const paddleOCRPythonScript = `import contextlib, io, json, os, sys
os.environ.setdefault("PADDLE_PDX_DISABLE_MODEL_SOURCE_CHECK", "True")
os.environ.setdefault("HF_HUB_OFFLINE", "1")
img_path = sys.argv[1]
raw_lang = (sys.argv[2] if len(sys.argv) > 2 else "en").split(",")[0].strip().lower()
lang_map = {
    "eng": "en", "en": "en", "en-us": "en", "en-gb": "en",
    "deu": "german", "ger": "german", "de": "german", "de-de": "german",
    "fra": "fr", "fre": "fr", "fr": "fr", "fr-fr": "fr",
    "spa": "es", "es": "es", "ita": "it", "it": "it",
    "por": "pt", "pt": "pt", "rus": "ru", "ru": "ru",
    "jpn": "japan", "ja": "japan", "kor": "korean", "ko": "korean",
    "chi_sim": "ch", "zho": "ch", "zh": "ch", "zh-hans": "ch",
    "chi_tra": "chinese_cht", "zh-hant": "chinese_cht",
    "ara": "ar", "ar": "ar",
}
lang = lang_map.get(raw_lang, raw_lang or "en")
buf = io.StringIO()
with contextlib.redirect_stdout(buf):
    from paddleocr import PaddleOCR
    ocr = PaddleOCR(use_angle_cls=True, lang=lang, show_log=False)
    res = ocr.ocr(img_path, cls=True)
out = []
pages = res if isinstance(res, list) else []
for page in pages:
    if not page:
        continue
    for item in page:
        if not item or len(item) < 2:
            continue
        box, info = item[0], item[1]
        if isinstance(info, (list, tuple)) and len(info) >= 1:
            txt = str(info[0])
            sc = float(info[1]) if len(info) >= 2 else 1.0
        else:
            txt, sc = str(info), 1.0
        out.append({"box": [[float(p[0]), float(p[1])] for p in box], "text": txt, "score": sc})
sys.stdout.write(json.dumps(out, ensure_ascii=False))
`

const rapidOCRPythonScript = `import contextlib, io, json, sys
img_path = sys.argv[1]
buf = io.StringIO()
with contextlib.redirect_stdout(buf):
    try:
        from rapidocr_onnxruntime import RapidOCR
    except ImportError:
        from rapidocr import RapidOCR
    engine = RapidOCR()
    res, _ = engine(img_path)
out = []
if res:
    for item in res:
        if not item or len(item) < 2:
            continue
        box = item[0]
        txt = str(item[1])
        sc = float(item[2]) if len(item) >= 3 else 1.0
        out.append({"box": [[float(p[0]), float(p[1])] for p in box], "text": txt, "score": sc})
sys.stdout.write(json.dumps(out, ensure_ascii=False))
`

const suryaPythonScript = `import contextlib, io, json, os, sys
os.environ.setdefault("HF_HUB_OFFLINE", "1")
os.environ.setdefault("TRANSFORMERS_OFFLINE", "1")
img_path = sys.argv[1]
raw_langs = [t.strip().lower() for t in (sys.argv[2] if len(sys.argv) > 2 else "en").split(",") if t.strip()]
lang_map = {
    "eng": "en", "deu": "de", "ger": "de", "fra": "fr", "fre": "fr",
    "spa": "es", "ita": "it", "por": "pt", "rus": "ru", "ukr": "uk",
    "jpn": "ja", "kor": "ko", "chi_sim": "zh", "chi_tra": "zh", "zho": "zh",
    "ara": "ar", "heb": "he", "hin": "hi", "tha": "th", "vie": "vi",
}
langs = [lang_map.get(l, l.split("-")[0]) for l in raw_langs] or ["en"]
buf = io.StringIO()
with contextlib.redirect_stdout(buf):
    from PIL import Image
    img = Image.open(img_path).convert("RGB")
    try:
        from surya.recognition import RecognitionPredictor
        from surya.detection import DetectionPredictor
        det = DetectionPredictor()
        rec = RecognitionPredictor()
        preds = rec([img], [langs], det)
    except ImportError:
        from surya.ocr import run_ocr
        from surya.model.detection.model import load_model as load_det_model, load_processor as load_det_proc
        from surya.model.recognition.model import load_model as load_rec_model
        from surya.model.recognition.processor import load_processor as load_rec_proc
        preds = run_ocr([img], [langs], load_det_model(), load_det_proc(), load_rec_model(), load_rec_proc())
pages = []
for p in preds:
    lines = []
    for tl in getattr(p, "text_lines", []):
        raw_conf = getattr(tl, "confidence", None)
        conf = 1.0 if raw_conf is None else float(raw_conf)
        lines.append({
            "text": str(getattr(tl, "text", "")),
            "bbox": [float(v) for v in getattr(tl, "bbox", [])],
            "confidence": conf,
        })
    pages.append({"text_lines": lines})
sys.stdout.write(json.dumps({"pages": pages}, ensure_ascii=False))
`

const easyOCRPythonScript = `import contextlib, io, json, sys
img_path = sys.argv[1]
raw_langs = [t.strip().lower() for t in (sys.argv[2] if len(sys.argv) > 2 else "en").split(",") if t.strip()]
lang_map = {
    "eng": "en", "deu": "de", "ger": "de", "fra": "fr", "fre": "fr",
    "spa": "es", "ita": "it", "por": "pt", "rus": "ru", "ukr": "uk",
    "jpn": "ja", "kor": "ko", "chi_sim": "ch_sim", "chi_tra": "ch_tra",
    "ara": "ar", "tha": "th", "vie": "vi",
}
langs = [lang_map.get(l, l.split("-")[0]) for l in raw_langs] or ["en"]
buf = io.StringIO()
with contextlib.redirect_stdout(buf):
    import easyocr
    reader = easyocr.Reader(langs, verbose=False, download_enabled=False)
    res = reader.readtext(img_path)
out = []
for item in res:
    if not item or len(item) < 2:
        continue
    box = item[0]
    txt = str(item[1])
    sc = float(item[2]) if len(item) >= 3 else 1.0
    out.append({"box": [[float(p[0]), float(p[1])] for p in box], "text": txt, "score": sc})
sys.stdout.write(json.dumps(out, ensure_ascii=False))
`

// OCRConfigFingerprint describes the command or endpoint and languages the
// engine reads with, for resumable conversions (gopdf.OCRConfigFingerprinter).
func (e *Engine) OCRConfigFingerprint() string {
	return fmt.Sprintf("localcmd|cmd=%q|preset=%q|endpoint=%q|l=%q", e.command, e.opts.Preset, e.endpoint, e.opts.Languages)
}
