// Command scan2pdf-bench is a 100% local quantitative quality and regression
// benchmark harness for gopdf's scanned-PDF conversion pipeline.
//
// It benchmarks either a user-supplied PDF (with optional ground-truth text)
// or a built-in 5-case synthetic scanned benchmark suite (Clean Invoice,
// Two-Column Article, Ruled Financial Table, Bitonal Fax Scan, Dark-Mode
// Slide), measuring wall-clock throughput, heap allocation, compression ratio,
// CER/WER text accuracy, Table F1, visual round-trip PSNR/SSIM, and PDF/A &
// PDF/UA verification.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/SalvioniDigitalSolutions/gopdf"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/consensus"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/tesseract"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/vision"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/winocr"
)

// benchCaseSpec defines one benchmark input document plus optional ground truth.
type benchCaseSpec struct {
	Name           string
	PDFBytes       []byte
	GroundTruth    string
	ExpectedTables [][][]string
	ConfigureOpts  func(*gopdf.ScanConvertOptions)
}

// benchRunConfig configures a benchmark execution across one or more cases.
type benchRunConfig struct {
	OCR            gopdf.OCREngine
	OCRBackend     string
	Mode           gopdf.ConvertMode
	ModeName       string
	DPI            float64
	BackdropDPI    float64
	PDFA           gopdf.PDFAConformance
	PDFUA          bool
	PDFUA2         bool
	NoVisual       bool
	VerifyExternal bool
	AllowPdftoppm  bool
	PdftoppmBin    string
	configureOpts  func(*gopdf.ScanConvertOptions)
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runContext(ctx, args, stdout, stderr)
}

func runContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("scan2pdf-bench", flag.ContinueOnError)
	fs.SetOutput(stderr)

	inPath := fs.String("in", "", "optional path to a user PDF file to benchmark (default: built-in 5-case synthetic suite)")
	truthPath := fs.String("truth", "", "optional ground-truth .txt file for -in mode (enables CER/WER scoring)")
	ocrFlag := fs.String("ocr", "tesseract", "local OCR backend: tesseract | vision | winocr | consensus | auto")
	modeFlag := fs.String("mode", "editable", "conversion mode: editable | searchable | rebuild")
	dpi := fs.Float64("dpi", 200, "render/conversion DPI")
	backdropDPI := fs.Float64("backdrop-dpi", 0, "optional backdrop downsampling DPI (0 = native)")
	pdfaFlag := fs.String("pdfa", "", "optional archival PDF/A conformance: 1b | 2b | 2u | 2a | 3b | 3u | 3a | 4 | 4f | 4e")
	pdfuaFlag := fs.Bool("pdfua", false, "optional PDF/UA-1 accessibility conformance")
	pdfua2Flag := fs.Bool("pdfua2", false, "optional PDF/UA-2 (PDF 2.0) accessibility conformance")
	adversarialFlag := fs.Bool("adversarial", false, "run the 6-case adversarial stress suite (rotated, watermark, QR+PII, perspective, RTL, blank+EXIF)")
	verifyExtFlag := fs.Bool("verify-external", false, "also validate each converted PDF with local qpdf / verapdf when installed in PATH")
	jsonOut := fs.String("json", "", "optional path (or '-') to write JSON BenchSummary")
	noVisual := fs.Bool("no-visual", false, "skip pdftoppm visual round-trip SSIM/PSNR scoring")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "scan2pdf-bench — 100%% local quality & regression benchmark harness for gopdf\n\n")
		fmt.Fprintf(stderr, "Usage:\n  scan2pdf-bench [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if *dpi <= 0 {
		fmt.Fprintf(stderr, "error: -dpi must be > 0\n")
		return 2
	}
	if *truthPath != "" && *inPath == "" {
		fmt.Fprintf(stderr, "error: -truth requires -in\n")
		return 2
	}

	mode, modeName, err := parseMode(*modeFlag)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}

	pdfa, err := parsePDFA(*pdfaFlag)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}

	ocrEngine, resolvedBackend, err := buildBenchOCR(*ocrFlag, int(math.Round(*dpi)))
	if err != nil {
		fmt.Fprintf(stderr, "error: initializing OCR backend %q: %v\n", *ocrFlag, err)
		return 2
	}
	if closer, ok := ocrEngine.(io.Closer); ok {
		defer closer.Close()
	}

	pdftoppmBin, _ := exec.LookPath("pdftoppm")

	var cases []benchCaseSpec
	if *inPath != "" {
		raw, err := os.ReadFile(*inPath)
		if err != nil {
			fmt.Fprintf(stderr, "error: reading %s: %v\n", *inPath, err)
			return 1
		}
		var truth string
		if *truthPath != "" {
			tb, err := os.ReadFile(*truthPath)
			if err != nil {
				fmt.Fprintf(stderr, "error: reading ground truth %s: %v\n", *truthPath, err)
				return 1
			}
			truth = string(tb)
		}
		cases = []benchCaseSpec{
			{
				Name:        filepath.Base(*inPath),
				PDFBytes:    raw,
				GroundTruth: truth,
			},
		}
	} else if *adversarialFlag {
		advCases, aerr := buildAdversarialBenchCases(*dpi)
		if aerr != nil {
			fmt.Fprintf(stderr, "error: building adversarial benchmark suite: %v\n", aerr)
			return 1
		}
		for _, ac := range advCases {
			sp := ac.Spec
			sp.ConfigureOpts = ac.ConfigureOpts
			cases = append(cases, sp)
		}
	} else {
		cases, err = buildSyntheticBenchCases(ctx, *dpi, pdftoppmBin)
		if err != nil {
			fmt.Fprintf(stderr, "error: building synthetic benchmark suite: %v\n", err)
			return 1
		}
	}

	cfg := benchRunConfig{
		OCR:            ocrEngine,
		OCRBackend:     resolvedBackend,
		Mode:           mode,
		ModeName:       modeName,
		DPI:            *dpi,
		BackdropDPI:    *backdropDPI,
		PDFA:           pdfa,
		PDFUA:          *pdfuaFlag,
		PDFUA2:         *pdfua2Flag,
		NoVisual:       *noVisual,
		VerifyExternal: *verifyExtFlag,
		AllowPdftoppm:  pdftoppmBin != "",
		PdftoppmBin:    pdftoppmBin,
	}

	summary := runBenchCases(ctx, cases, cfg)

	tableOut := stdout
	if *jsonOut == "-" {
		tableOut = stderr
	}
	fmt.Fprintf(tableOut, "%s", formatBenchTable(summary, cfg))

	if *jsonOut != "" {
		rawJSON, err := json.MarshalIndent(summary, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "error: marshaling JSON summary: %v\n", err)
			return 1
		}
		rawJSON = append(rawJSON, '\n')
		if *jsonOut == "-" {
			_, _ = stdout.Write(rawJSON)
		} else if err := os.WriteFile(*jsonOut, rawJSON, 0o644); err != nil {
			fmt.Fprintf(stderr, "error: writing JSON summary %s: %v\n", *jsonOut, err)
			return 1
		}
	}

	for _, c := range summary.Cases {
		if c.Error != "" {
			return 1
		}
	}
	return 0
}

func parseMode(s string) (gopdf.ConvertMode, string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "editable", "edit":
		return gopdf.ConvertEditable, "editable", nil
	case "searchable", "search", "overlay":
		return gopdf.ConvertSearchable, "searchable", nil
	case "rebuild", "clean", "vector":
		return gopdf.ConvertRebuild, "rebuild", nil
	default:
		return 0, "", fmt.Errorf("unknown -mode %q (want editable, searchable, or rebuild)", s)
	}
}

func parsePDFA(s string) (gopdf.PDFAConformance, error) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "":
		return "", nil
	case "1B", "PDFA-1B", "PDF/A-1B":
		return gopdf.PDFA1b, nil
	case "2B", "PDFA-2B", "PDF/A-2B":
		return gopdf.PDFA2b, nil
	case "2U", "PDFA-2U", "PDF/A-2U":
		return gopdf.PDFA2u, nil
	case "2A", "PDFA-2A", "PDF/A-2A":
		return gopdf.PDFA2a, nil
	case "3B", "PDFA-3B", "PDF/A-3B":
		return gopdf.PDFA3b, nil
	case "3U", "PDFA-3U", "PDF/A-3U":
		return gopdf.PDFA3u, nil
	case "3A", "PDFA-3A", "PDF/A-3A":
		return gopdf.PDFA3a, nil
	case "4", "PDFA-4", "PDF/A-4":
		return gopdf.PDFA4, nil
	case "4F", "PDFA-4F", "PDF/A-4F":
		return gopdf.PDFA4f, nil
	case "4E", "PDFA-4E", "PDF/A-4E":
		return gopdf.PDFA4e, nil
	default:
		return "", fmt.Errorf("unknown -pdfa %q (want 1b, 2b, 2u, 2a, 3b, 3u, 3a, 4, 4f, or 4e)", s)
	}
}

func buildBenchOCR(backend string, dpi int) (gopdf.OCREngine, string, error) {
	newTess := func() (*tesseract.Engine, error) {
		return tesseract.New(tesseract.Options{
			Languages:         []string{"eng"},
			PageSegMode:       3,
			DPI:               dpi,
			DetectOrientation: true,
		})
	}
	newVis := func() (*vision.Engine, error) {
		return vision.New(vision.Options{
			Languages: []string{"en-US"},
		})
	}
	newWin := func() (*winocr.Engine, error) {
		return winocr.New(winocr.Options{
			Languages: []string{"en-US"},
		})
	}

	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", "tesseract":
		eng, err := newTess()
		if err != nil {
			return nil, "", err
		}
		return eng, "tesseract", nil
	case "vision":
		eng, err := newVis()
		if err != nil {
			return nil, "", err
		}
		return eng, "vision", nil
	case "winocr":
		eng, err := newWin()
		if err != nil {
			return nil, "", err
		}
		return eng, "winocr", nil
	case "consensus":
		tEng, tErr := newTess()
		var (
			sec     gopdf.OCREngine
			secName string
			secErr  error
		)
		switch {
		case vision.Available():
			sec, secErr = newVis()
			secName = "vision"
		case winocr.Available():
			sec, secErr = newWin()
			secName = "winocr"
		default:
			secErr = errors.New("no secondary native OCR available on this platform")
		}
		if tErr == nil && secErr == nil && sec != nil {
			cEng, cErr := consensus.New(consensus.Options{
				Primary:            tEng,
				Secondary:          sec,
				Parallel:           true,
				PreferPrimaryOnTie: true,
			})
			if cErr != nil {
				return nil, "", cErr
			}
			return cEng, "consensus(tesseract+" + secName + ")", nil
		}
		if tErr == nil {
			return tEng, "consensus(tesseract)", nil
		}
		if secErr == nil && sec != nil {
			return sec, "consensus(" + secName + ")", nil
		}
		return nil, "", fmt.Errorf("consensus OCR requires at least one local OCR engine: tesseract=%v; secondary=%v", tErr, secErr)
	case "auto":
		tEng, tErr := newTess()
		if vision.Available() {
			if vEng, vErr := newVis(); vErr == nil {
				if tErr == nil {
					cEng, cErr := consensus.New(consensus.Options{
						Primary:            tEng,
						Secondary:          vEng,
						Parallel:           true,
						PreferPrimaryOnTie: true,
					})
					if cErr == nil {
						return cEng, "auto(tesseract+vision)", nil
					}
				}
				return vEng, "auto(vision)", nil
			}
		}
		if winocr.Available() {
			if wEng, wErr := newWin(); wErr == nil {
				if tErr == nil {
					cEng, cErr := consensus.New(consensus.Options{
						Primary:            tEng,
						Secondary:          wEng,
						Parallel:           true,
						PreferPrimaryOnTie: true,
					})
					if cErr == nil {
						return cEng, "auto(tesseract+winocr)", nil
					}
				}
				return wEng, "auto(winocr)", nil
			}
		}
		if tErr == nil {
			return tEng, "auto(tesseract)", nil
		}
		return nil, "", tErr
	default:
		return nil, "", fmt.Errorf("unknown -ocr backend %q (want tesseract, vision, winocr, consensus, or auto)", backend)
	}
}

// runBenchCases executes all benchmark cases sequentially, isolating wall-clock
// timing and heap measurements per case, and returns the aggregated summary.
func runBenchCases(ctx context.Context, cases []benchCaseSpec, cfg benchRunConfig) BenchSummary {
	if ctx == nil {
		ctx = context.Background()
	}
	summary := BenchSummary{
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
		OCRBackend: cfg.OCRBackend,
		Mode:       cfg.ModeName,
		Cases:      make([]BenchCaseResult, 0, len(cases)),
	}

	var (
		cerSum, werSum   float64
		cerCnt, werCnt   int
		ssimSum, psnrSum float64
		visCnt           int
		compSum          float64
		compCnt          int
		totalDurationSec float64
	)

	for _, spec := range cases {
		res := runSingleBenchCase(ctx, spec, cfg)
		summary.Cases = append(summary.Cases, res)
		if res.Error != "" {
			continue
		}
		summary.TotalPages += res.Pages
		totalDurationSec += res.DurationMs / 1000.0
		if res.InputBytes > 0 {
			compSum += res.CompressionRatio
			compCnt++
		}
		if res.hasTruth {
			cerSum += res.CER
			cerCnt++
			werSum += res.WER
			werCnt++
		}
		if res.hasVisual {
			ssimSum += res.SSIM
			psnrSum += res.PSNR
			visCnt++
		}
	}

	if cerCnt > 0 {
		summary.MeanCER = cerSum / float64(cerCnt)
	}
	if werCnt > 0 {
		summary.MeanWER = werSum / float64(werCnt)
	}
	if visCnt > 0 {
		summary.MeanSSIM = ssimSum / float64(visCnt)
		summary.MeanPSNR = psnrSum / float64(visCnt)
	}
	if compCnt > 0 {
		summary.MeanCompression = compSum / float64(compCnt)
	}
	if totalDurationSec > 0 && summary.TotalPages > 0 {
		summary.PagesPerSec = float64(summary.TotalPages) / totalDurationSec
	}
	return summary
}

func runSingleBenchCase(ctx context.Context, spec benchCaseSpec, cfg benchRunConfig) BenchCaseResult {
	res := BenchCaseResult{
		Name:       spec.Name,
		InputBytes: int64(len(spec.PDFBytes)),
	}

	opts := gopdf.ScanConvertOptions{
		Mode:        cfg.Mode,
		OCR:         cfg.OCR,
		DPI:         cfg.DPI,
		BackdropDPI: cfg.BackdropDPI,
		PDFA:        cfg.PDFA,
		PDFUA:       cfg.PDFUA,
		PDFUA2:      cfg.PDFUA2,
	}
	if spec.ConfigureOpts != nil {
		spec.ConfigureOpts(&opts)
	}
	if cfg.configureOpts != nil {
		cfg.configureOpts(&opts)
	}

	// Capture baseline memory after GC and sample live HeapAlloc during
	// conversion to measure peak heap delta accurately.
	runtime.GC()
	var memBefore runtime.MemStats
	runtime.ReadMemStats(&memBefore)

	var (
		peakMu    sync.Mutex
		peakDelta uint64
		stopCh    = make(chan struct{})
		doneCh    = make(chan struct{})
	)
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		var ms runtime.MemStats
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > memBefore.HeapAlloc {
					d := ms.HeapAlloc - memBefore.HeapAlloc
					peakMu.Lock()
					if d > peakDelta {
						peakDelta = d
					}
					peakMu.Unlock()
				}
			}
		}
	}()

	start := time.Now()
	outBytes, rep, err := gopdf.ConvertScannedBytesContext(ctx, spec.PDFBytes, opts)
	elapsed := time.Since(start)

	close(stopCh)
	<-doneCh

	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)
	peakMu.Lock()
	if memAfter.HeapAlloc > memBefore.HeapAlloc {
		if d := memAfter.HeapAlloc - memBefore.HeapAlloc; d > peakDelta {
			peakDelta = d
		}
	}
	heapBytes := peakDelta
	peakMu.Unlock()
	if heapBytes == 0 && memAfter.TotalAlloc > memBefore.TotalAlloc {
		heapBytes = memAfter.TotalAlloc - memBefore.TotalAlloc
	}

	res.DurationMs = float64(elapsed.Microseconds()) / 1000.0
	res.PeakHeapMB = float64(heapBytes) / (1024.0 * 1024.0)

	if err != nil {
		res.Error = err.Error()
		if rep != nil {
			res.Pages = rep.TotalPages
			res.Verified = rep.Verified
			res.PDFAVerified = rep.PDFAVerified
			res.PDFUAVerified = rep.PDFUAVerified || rep.PDFUA2Verified
		}
		return res
	}

	res.OutputBytes = int64(len(outBytes))
	if res.InputBytes > 0 {
		res.CompressionRatio = float64(res.OutputBytes) / float64(res.InputBytes)
	}
	if rep != nil {
		res.Pages = rep.TotalPages
		res.Verified = rep.Verified
		res.PDFAVerified = rep.PDFAVerified
		res.PDFUAVerified = rep.PDFUAVerified || rep.PDFUA2Verified
	}
	if cfg.VerifyExternal && len(outBytes) > 0 {
		if tmpDir, terr := os.MkdirTemp("", "scan2pdf-bench-ext-*"); terr == nil {
			defer os.RemoveAll(tmpDir)
			tmpPDF := filepath.Join(tmpDir, "out.pdf")
			if werr := os.WriteFile(tmpPDF, outBytes, 0o644); werr == nil {
				qpdfOK, verapdfOK, detail := verifyExternalConformance(ctx, tmpPDF)
				if (!qpdfOK && strings.Contains(detail, "qpdf: FAIL")) ||
					(!verapdfOK && strings.Contains(detail, "verapdf: FAIL")) ||
					ctx.Err() != nil {
					res.Error = detail
				}
			}
		}
	}
	if elapsed.Seconds() > 0 && res.Pages > 0 {
		res.PagesPerSec = float64(res.Pages) / elapsed.Seconds()
	}

	// Read back converted PDF text for CER/WER evaluation.
	if strings.TrimSpace(spec.GroundTruth) != "" {
		extracted, extractErr := extractAllText(outBytes)
		if extractErr != nil {
			res.Error = fmt.Sprintf("read-back text extraction: %v", extractErr)
			return res
		}
		res.hasTruth = true
		res.CER = ComputeCER(spec.GroundTruth, extracted)
		res.WER = ComputeWER(spec.GroundTruth, extracted)
	}

	// Score extracted tables against ground-truth tables when present.
	if len(spec.ExpectedTables) > 0 && rep != nil {
		res.hasTable = true
		res.TableF1 = scoreExtractedTables(spec.ExpectedTables, rep)
	}

	// Perform visual round-trip PSNR/SSIM comparison via pdftoppm when enabled.
	if !cfg.NoVisual && cfg.AllowPdftoppm && cfg.PdftoppmBin != "" {
		renderDPI := cfg.DPI
		if renderDPI > 200 {
			renderDPI = 150
		} else if renderDPI < 72 {
			renderDPI = 72
		}
		psnr, ssim, visErr := computeVisualRoundTrip(ctx, cfg.PdftoppmBin, spec.PDFBytes, outBytes, renderDPI)
		if visErr == nil {
			res.hasVisual = true
			res.PSNR = psnr
			res.SSIM = ssim
		}
	}

	return res
}

func extractAllText(pdfBytes []byte) (string, error) {
	r, err := gopdf.NewReader(pdfBytes)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	for i := 0; i < r.NumPages(); i++ {
		if i > 0 {
			sb.WriteByte('\n')
		}
		txt, err := r.PageText(i)
		if err != nil {
			return "", fmt.Errorf("page %d: %w", i+1, err)
		}
		sb.WriteString(txt)
	}
	return sb.String(), nil
}

func scoreExtractedTables(expected [][][]string, rep *gopdf.ScanConvertReport) float64 {
	var detected [][][]string
	for _, p := range rep.Pages {
		for _, tbl := range p.TablesDetail {
			if len(tbl.Rows) > 0 {
				detected = append(detected, tbl.Rows)
			}
		}
	}
	for _, mt := range rep.MergedTables {
		if len(mt.Rows) > 0 {
			detected = append(detected, mt.Rows)
		}
	}
	if len(detected) == 0 {
		return 0.0
	}

	used := make([]bool, len(detected))
	var sumF1 float64
	for _, exp := range expected {
		bestIdx := -1
		bestF1 := -1.0
		for i, got := range detected {
			if used[i] {
				continue
			}
			_, _, f1 := ComputeTableF1(exp, got)
			if f1 > bestF1 {
				bestF1 = f1
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			used[bestIdx] = true
			sumF1 += bestF1
		}
	}
	return sumF1 / float64(len(expected))
}

func computeVisualRoundTrip(ctx context.Context, pdftoppmBin string, inPDF, outPDF []byte, dpi float64) (float64, float64, error) {
	tmpDir, err := os.MkdirTemp("", "scan2pdf-bench-vis-*")
	if err != nil {
		return 0, 0, err
	}
	defer os.RemoveAll(tmpDir)

	inFile := filepath.Join(tmpDir, "in.pdf")
	outFile := filepath.Join(tmpDir, "out.pdf")
	if err := os.WriteFile(inFile, inPDF, 0o600); err != nil {
		return 0, 0, err
	}
	if err := os.WriteFile(outFile, outPDF, 0o600); err != nil {
		return 0, 0, err
	}

	inDir := filepath.Join(tmpDir, "in_png")
	outDir := filepath.Join(tmpDir, "out_png")
	if err := os.MkdirAll(inDir, 0o700); err != nil {
		return 0, 0, err
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return 0, 0, err
	}

	inPages, err := renderPDFToPNGs(ctx, pdftoppmBin, inFile, filepath.Join(inDir, "p"), dpi)
	if err != nil {
		return 0, 0, err
	}
	outPages, err := renderPDFToPNGs(ctx, pdftoppmBin, outFile, filepath.Join(outDir, "p"), dpi)
	if err != nil {
		return 0, 0, err
	}

	n := len(inPages)
	if len(outPages) < n {
		n = len(outPages)
	}
	if n == 0 {
		return 0, 0, errors.New("pdftoppm produced no rendered pages")
	}

	var psnrSum, ssimSum float64
	for i := 0; i < n; i++ {
		imgA, err := decodePNGFile(inPages[i])
		if err != nil {
			return 0, 0, err
		}
		imgB, err := decodePNGFile(outPages[i])
		if err != nil {
			return 0, 0, err
		}
		p, s := ComputePSNRAndSSIM(imgA, imgB)
		psnrSum += p
		ssimSum += s
	}
	return psnrSum / float64(n), ssimSum / float64(n), nil
}

const (
	benchSubprocessTimeout = 2 * time.Minute
	benchWaitDelay         = 5 * time.Second
	benchMaxCmdOutputBytes = 2 << 20 // 2 MiB safety cap on helper stdout/stderr
)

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

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func renderPDFToPNGs(ctx context.Context, pdftoppmBin, pdfPath, prefix string, dpi float64) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absPDF, err := filepath.Abs(pdfPath)
	if err != nil {
		return nil, err
	}
	absPrefix, err := filepath.Abs(prefix)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithTimeout(ctx, benchSubprocessTimeout)
	defer cancel()

	dpiArg := strconv.Itoa(int(math.Round(dpi)))
	cmd := exec.CommandContext(runCtx, pdftoppmBin, "-png", "-r", dpiArg, "--", absPDF, absPrefix)
	cmd.WaitDelay = benchWaitDelay
	outBuf := newLimitedBuffer(benchMaxCmdOutputBytes)
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("pdftoppm timed out after %s: %w", benchSubprocessTimeout, runCtx.Err())
		}
		return nil, fmt.Errorf("pdftoppm: %w (%s)", err, strings.TrimSpace(outBuf.String()))
	}
	matches, err := filepath.Glob(prefix + "*.png")
	if err != nil {
		return nil, err
	}
	sort.Slice(matches, func(i, j int) bool {
		return extractPageSuffixNum(matches[i]) < extractPageSuffixNum(matches[j])
	})
	return matches, nil
}

func extractPageSuffixNum(path string) int {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	idx := strings.LastIndexByte(base, '-')
	if idx < 0 || idx+1 >= len(base) {
		return 0
	}
	n, _ := strconv.Atoi(base[idx+1:])
	return n
}

func decodePNGFile(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return png.Decode(f)
}

// formatBenchTable renders a crisp aligned Markdown/ASCII summary table.
func formatBenchTable(summary BenchSummary, cfg benchRunConfig) string {
	var sb strings.Builder

	visualState := "off"
	if !cfg.NoVisual && cfg.AllowPdftoppm {
		visualState = "on"
	}
	extra := ""
	if cfg.PDFA != "" {
		extra += fmt.Sprintf(" | pdfa=%s", cfg.PDFA)
	}
	if cfg.PDFUA {
		extra += " | pdfua=1"
	}
	if cfg.PDFUA2 {
		extra += " | pdfua=2"
	}
	if cfg.BackdropDPI > 0 {
		extra += fmt.Sprintf(" | backdrop-dpi=%.0f", cfg.BackdropDPI)
	}
	fmt.Fprintf(&sb, "scan2pdf-bench | backend=%s | mode=%s | dpi=%.0f | visual=%s%s\n\n",
		summary.OCRBackend, summary.Mode, cfg.DPI, visualState, extra)

	headers := []string{
		"Case", "Pages", "Input KB", "Output KB", "Ratio",
		"Time ms", "Pg/s", "Heap MB", "CER", "WER",
		"Tab F1", "PSNR", "SSIM", "Status",
	}
	rightAlign := []bool{
		false, true, true, true, true,
		true, true, true, true, true,
		true, true, true, false,
	}

	var (
		rows        [][]string
		totalIn     int64
		totalOut    int64
		totalMs     float64
		passCount   int
		tabSum      float64
		tabCnt      int
		hasAnyTruth bool
		hasAnyVis   bool
	)

	for _, c := range summary.Cases {
		status := formatCaseStatus(c, cfg)
		if c.Error == "" {
			passCount++
			totalIn += c.InputBytes
			totalOut += c.OutputBytes
			totalMs += c.DurationMs
		}
		cerStr, werStr := "-", "-"
		if c.hasTruth && c.Error == "" {
			hasAnyTruth = true
			cerStr = fmt.Sprintf("%.3f", c.CER)
			werStr = fmt.Sprintf("%.3f", c.WER)
		}
		tabStr := "-"
		if c.hasTable && c.Error == "" {
			tabSum += c.TableF1
			tabCnt++
			tabStr = fmt.Sprintf("%.4f", c.TableF1)
		}
		psnrStr, ssimStr := "-", "-"
		if c.hasVisual && c.Error == "" {
			hasAnyVis = true
			psnrStr = fmt.Sprintf("%.2f", c.PSNR)
			ssimStr = fmt.Sprintf("%.4f", c.SSIM)
		}
		ratioStr := "-"
		if c.InputBytes > 0 && c.Error == "" {
			ratioStr = fmt.Sprintf("%.2fx", c.CompressionRatio)
		}

		rows = append(rows, []string{
			c.Name,
			strconv.Itoa(c.Pages),
			fmt.Sprintf("%.1f", float64(c.InputBytes)/1024.0),
			fmt.Sprintf("%.1f", float64(c.OutputBytes)/1024.0),
			ratioStr,
			fmt.Sprintf("%.1f", c.DurationMs),
			fmt.Sprintf("%.2f", c.PagesPerSec),
			fmt.Sprintf("%.2f", c.PeakHeapMB),
			cerStr,
			werStr,
			tabStr,
			psnrStr,
			ssimStr,
			status,
		})
	}

	sumCER, sumWER := "-", "-"
	if hasAnyTruth {
		sumCER = fmt.Sprintf("%.3f", summary.MeanCER)
		sumWER = fmt.Sprintf("%.3f", summary.MeanWER)
	}
	sumTab := "-"
	if tabCnt > 0 {
		sumTab = fmt.Sprintf("%.4f", tabSum/float64(tabCnt))
	}
	sumPSNR, sumSSIM := "-", "-"
	if hasAnyVis {
		sumPSNR = fmt.Sprintf("%.2f", summary.MeanPSNR)
		sumSSIM = fmt.Sprintf("%.4f", summary.MeanSSIM)
	}
	sumRatio := "-"
	if totalIn > 0 {
		sumRatio = fmt.Sprintf("%.2fx", summary.MeanCompression)
	}

	summaryRow := []string{
		fmt.Sprintf("SUMMARY (%d cases)", len(summary.Cases)),
		strconv.Itoa(summary.TotalPages),
		fmt.Sprintf("%.1f", float64(totalIn)/1024.0),
		fmt.Sprintf("%.1f", float64(totalOut)/1024.0),
		sumRatio,
		fmt.Sprintf("%.1f", totalMs),
		fmt.Sprintf("%.2f", summary.PagesPerSec),
		"-",
		sumCER,
		sumWER,
		sumTab,
		sumPSNR,
		sumSSIM,
		fmt.Sprintf("%d/%d PASS", passCount, len(summary.Cases)),
	}

	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = len(h)
	}
	for _, r := range rows {
		for i, cell := range r {
			if len(cell) > widths[i] {
				widths[i] = len(cell)
			}
		}
	}
	for i, cell := range summaryRow {
		if len(cell) > widths[i] {
			widths[i] = len(cell)
		}
	}

	writeRow := func(cols []string) {
		sb.WriteString("|")
		for i, cell := range cols {
			if rightAlign[i] {
				fmt.Fprintf(&sb, " %*s |", widths[i], cell)
			} else {
				fmt.Fprintf(&sb, " %-*s |", widths[i], cell)
			}
		}
		sb.WriteByte('\n')
	}
	writeSep := func() {
		sb.WriteString("|")
		for i, w := range widths {
			if rightAlign[i] {
				sb.WriteString(strings.Repeat("-", w+1))
				sb.WriteString(":|")
			} else {
				sb.WriteString(strings.Repeat("-", w+2))
				sb.WriteString("|")
			}
		}
		sb.WriteByte('\n')
	}

	writeRow(headers)
	writeSep()
	for _, r := range rows {
		writeRow(r)
	}
	writeSep()
	writeRow(summaryRow)

	for _, c := range summary.Cases {
		if c.Error != "" {
			fmt.Fprintf(&sb, "\nERROR [%s]: %s\n", c.Name, c.Error)
		}
	}
	return sb.String()
}

func formatCaseStatus(c BenchCaseResult, cfg benchRunConfig) string {
	if c.Error != "" {
		return "ERR"
	}
	if !c.Verified {
		return "UNVERIFIED"
	}
	var tags []string
	if cfg.PDFA != "" {
		if c.PDFAVerified {
			tags = append(tags, "A")
		} else {
			return "PDFA-FAIL"
		}
	}
	if cfg.PDFUA {
		if c.PDFUAVerified {
			tags = append(tags, "UA")
		} else {
			return "PDFUA-FAIL"
		}
	}
	if cfg.PDFUA2 {
		if c.PDFUAVerified {
			tags = append(tags, "UA2")
		} else {
			return "PDFUA2-FAIL"
		}
	}
	if len(tags) > 0 {
		return "OK (" + strings.Join(tags, ",") + ")"
	}
	return "OK"
}

// --- Built-in 5-case synthetic scanned benchmark suite ---

type syntheticCaseDef struct {
	name           string
	pageSize       gopdf.PageSize
	bitonal        bool
	groundTruth    string
	expectedTables [][][]string
	buildVector    func() *gopdf.Document
	buildBitmap    func(dpi float64) *image.NRGBA
}

// buildSyntheticBenchCases builds the built-in 5-case scanned benchmark suite:
// Clean Invoice, Two-Column Article, Ruled Financial Table, Bitonal Fax Scan,
// and Dark-Mode Slide. When pdftoppmBin is non-empty, each vector source PDF is
// rasterized locally via pdftoppm at dpi; otherwise each case is drawn directly
// into a pure-Go bitmap using the embedded pixel renderer.
func buildSyntheticBenchCases(ctx context.Context, dpi float64, pdftoppmBin string) ([]benchCaseSpec, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defs := syntheticCaseDefinitions()
	var tmpDir string
	if pdftoppmBin != "" {
		var err error
		tmpDir, err = os.MkdirTemp("", "scan2pdf-bench-synth-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmpDir)
	}

	out := make([]benchCaseSpec, 0, len(defs))
	for i, def := range defs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var img *image.NRGBA
		if pdftoppmBin != "" {
			vecDoc := def.buildVector()
			vecPath := filepath.Join(tmpDir, fmt.Sprintf("vec_%d.pdf", i))
			if err := vecDoc.Save(vecPath); err != nil {
				return nil, fmt.Errorf("%s: save vector PDF: %w", def.name, err)
			}
			pngPrefix := filepath.Join(tmpDir, fmt.Sprintf("ras_%d", i))
			absVec, err := filepath.Abs(vecPath)
			if err != nil {
				return nil, fmt.Errorf("%s: abs vector PDF: %w", def.name, err)
			}
			absPrefix, err := filepath.Abs(pngPrefix)
			if err != nil {
				return nil, fmt.Errorf("%s: abs raster prefix: %w", def.name, err)
			}
			runCtx, cancel := context.WithTimeout(ctx, benchSubprocessTimeout)
			dpiArg := strconv.Itoa(int(math.Round(dpi)))
			cmd := exec.CommandContext(runCtx, pdftoppmBin, "-png", "-r", dpiArg, "-singlefile", "--", absVec, absPrefix)
			cmd.WaitDelay = benchWaitDelay
			outBuf := newLimitedBuffer(benchMaxCmdOutputBytes)
			cmd.Stdout = outBuf
			cmd.Stderr = outBuf
			runErr := cmd.Run()
			cancel()
			if runErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if runCtx.Err() != nil {
					return nil, fmt.Errorf("%s: pdftoppm timed out after %s: %w", def.name, benchSubprocessTimeout, runCtx.Err())
				}
				return nil, fmt.Errorf("%s: pdftoppm: %w (%s)", def.name, runErr, strings.TrimSpace(outBuf.String()))
			}
			decoded, err := decodePNGFile(pngPrefix + ".png")
			if err != nil {
				return nil, fmt.Errorf("%s: decode raster PNG: %w", def.name, err)
			}
			img = toNRGBA(decoded)
			if def.bitonal {
				img = thresholdBitonal(img, 180)
			}
		} else {
			img = def.buildBitmap(dpi)
		}

		pdfBytes, err := wrapImageInScannedPDF(img, def.pageSize)
		if err != nil {
			return nil, fmt.Errorf("%s: wrap scanned PDF: %w", def.name, err)
		}
		out = append(out, benchCaseSpec{
			Name:           def.name,
			PDFBytes:       pdfBytes,
			GroundTruth:    def.groundTruth,
			ExpectedTables: def.expectedTables,
		})
	}
	return out, nil
}

func wrapImageInScannedPDF(img *image.NRGBA, ps gopdf.PageSize) ([]byte, error) {
	doc := gopdf.New()
	p := doc.AddPageSize(ps)
	im, err := doc.AddImage(img)
	if err != nil {
		return nil, err
	}
	p.DrawImage(im, 0, 0, ps.W, ps.H)
	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func thresholdBitonal(src *image.NRGBA, cutoff uint8) *image.NRGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		sOff := y * src.Stride
		dOff := y * dst.Stride
		for x := 0; x < w; x++ {
			r := src.Pix[sOff+x*4+0]
			g := src.Pix[sOff+x*4+1]
			bl := src.Pix[sOff+x*4+2]
			lum := uint8((299*uint32(r) + 587*uint32(g) + 114*uint32(bl)) / 1000)
			v := uint8(255)
			if lum < cutoff {
				v = 0
			}
			dst.Pix[dOff+x*4+0] = v
			dst.Pix[dOff+x*4+1] = v
			dst.Pix[dOff+x*4+2] = v
			dst.Pix[dOff+x*4+3] = 255
		}
	}
	return dst
}

func syntheticCaseDefinitions() []syntheticCaseDef {
	slideSize := gopdf.PageSize{W: 720, H: 405}

	invoiceTruth := strings.Join([]string{
		"ACME CLOUD SYSTEMS",
		"INVOICE",
		"Invoice Number: INV-2026-0418",
		"Issue Date: April 18, 2026",
		"Due Date: May 18, 2026",
		"Bill To: Meridian Analytics Inc.",
		"Address: 420 Market Street, Suite 900, San Francisco, CA 94105",
		"Dedicated Compute Cluster (30 days) - $2,400.00",
		"Encrypted Archive Storage (12 TB) - $1,250.00",
		"Priority Local Support Plan - $1,200.00",
		"Subtotal: $4,850.00",
		"Sales Tax: $388.00",
		"Total Due: $5,238.00",
		"Payment terms: Net 30 days. Reference invoice number on wire transfer.",
	}, "\n")

	twoColLeft1 := "Modern document workflows require reliable local conversion of scanned archives into editable vector PDFs without uploading sensitive records to external cloud services."
	twoColLeft2 := "Edge-preserving inpainting removes original text ink cleanly while leaving corporate logos, stamps, shaded banners, and visual diagrams completely intact."
	twoColRight1 := "Quantitative quality harnesses verify character and word accuracy alongside structural visual similarity so layout regressions are detected before every release."
	twoColRight2 := "Archival PDF/A conformance and accessible PDF/UA structure trees ensure converted documents remain searchable and compliant for decades."
	twoColTruth := strings.Join([]string{
		"LOCAL DOCUMENT PROCESSING AT SCALE",
		"Deterministic layout analysis and pure Go PDF reconstruction",
		"Architecture Overview",
		twoColLeft1,
		twoColLeft2,
		"Quality Verification",
		twoColRight1,
		twoColRight2,
	}, "\n")

	finTable := [][]string{
		{"Region", "Q2 Revenue", "Q3 Revenue", "Growth"},
		{"North America", "$1,420,000", "$1,680,000", "+18.3%"},
		{"Western Europe", "$980,000", "$1,125,000", "+14.8%"},
		{"Asia Pacific", "$740,000", "$895,000", "+20.9%"},
		{"Consolidated", "$3,140,000", "$3,700,000", "+17.8%"},
	}
	var finTruthLines []string
	finTruthLines = append(finTruthLines,
		"QUARTERLY FINANCIAL PERFORMANCE",
		"Consolidated regional revenue figures in US dollars for fiscal year 2026.",
	)
	for _, row := range finTable {
		finTruthLines = append(finTruthLines, strings.Join(row, " "))
	}
	finTruthLines = append(finTruthLines,
		"All figures are unaudited and prepared under standard local reporting rules.",
	)
	finTruth := strings.Join(finTruthLines, "\n")

	faxBody1 := "The regional inventory audit will begin on Monday morning at 08:30 local time in Building Four. Please ensure all pallet manifests and receiving logs are staged prior to inspection."
	faxBody2 := "Signed verification sheets must be returned to the central operations desk before 17:00 on Friday for archival filing."
	faxTruth := strings.Join([]string{
		"FAX TRANSMISSION FROM: 555-0194 PAGE 1 OF 1",
		"MEMORANDUM",
		"TO: Operations Department",
		"FROM: Regional Logistics Center",
		"DATE: April 18, 2026",
		"SUBJECT: Quarterly Inventory Audit Schedule",
		faxBody1,
		faxBody2,
	}, "\n")

	slideTruth := strings.Join([]string{
		"LOCAL DOCUMENT INTELLIGENCE",
		"Zero-Cloud Editable PDF Conversion Architecture",
		"Preserves dark backgrounds, logos, and visual fidelity",
		"Reconstructs live selectable Unicode text and tables",
		"Verifies PDF/A archival and PDF/UA accessibility locally",
	}, "\n")

	return []syntheticCaseDef{
		{
			name:        "Clean Invoice",
			pageSize:    gopdf.A4,
			groundTruth: invoiceTruth,
			buildVector: func() *gopdf.Document {
				d := gopdf.New()
				p := d.AddPageSize(gopdf.A4)
				// Colored geometric logo mark + accent bar.
				p.SetFillColor(gopdf.RGB(24, 92, 168))
				p.Rect(48, 44, 34, 34, gopdf.Fill)
				p.SetFillColor(gopdf.RGB(56, 189, 248))
				p.Rect(62, 58, 20, 20, gopdf.Fill)

				p.SetFillColor(gopdf.RGB(20, 34, 62))
				p.SetFont(gopdf.HelveticaBold, 20)
				p.Text(96, 68, "ACME CLOUD SYSTEMS")

				p.SetStrokeColor(gopdf.RGB(24, 92, 168))
				p.SetLineWidth(2.0)
				p.Line(48, 94, 547, 94)

				p.SetFillColor(gopdf.Black)
				p.SetFont(gopdf.HelveticaBold, 18)
				p.Text(48, 128, "INVOICE")

				p.SetFont(gopdf.Helvetica, 11.5)
				p.Text(48, 158, "Invoice Number: INV-2026-0418")
				p.Text(48, 178, "Issue Date: April 18, 2026")
				p.Text(48, 198, "Due Date: May 18, 2026")

				p.Text(48, 236, "Bill To: Meridian Analytics Inc.")
				p.Text(48, 256, "Address: 420 Market Street, Suite 900, San Francisco, CA 94105")

				p.SetStrokeColor(gopdf.RGB(200, 208, 220))
				p.SetLineWidth(1.0)
				p.Line(48, 282, 547, 282)

				p.SetFont(gopdf.Helvetica, 12)
				p.Text(48, 314, "Dedicated Compute Cluster (30 days) - $2,400.00")
				p.Text(48, 342, "Encrypted Archive Storage (12 TB) - $1,250.00")
				p.Text(48, 370, "Priority Local Support Plan - $1,200.00")

				p.Line(48, 396, 547, 396)

				p.SetFont(gopdf.Helvetica, 12)
				p.Text(48, 428, "Subtotal: $4,850.00")
				p.Text(48, 452, "Sales Tax: $388.00")
				p.SetFont(gopdf.HelveticaBold, 13.5)
				p.Text(48, 480, "Total Due: $5,238.00")

				p.SetFont(gopdf.Helvetica, 11)
				p.Text(48, 540, "Payment terms: Net 30 days. Reference invoice number on wire transfer.")
				return d
			},
			buildBitmap: func(dpi float64) *image.NRGBA {
				c := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{255, 255, 255, 255})
				c.fillRectPt(48, 44, 34, 34, color.NRGBA{24, 92, 168, 255})
				c.fillRectPt(62, 58, 20, 20, color.NRGBA{56, 189, 248, 255})
				c.drawTextPt(96, 54, 18, "ACME CLOUD SYSTEMS", color.NRGBA{20, 34, 62, 255})
				c.fillRectPt(48, 94, 499, 2, color.NRGBA{24, 92, 168, 255})
				ink := color.NRGBA{15, 15, 15, 255}
				c.drawTextPt(48, 116, 16, "INVOICE", ink)
				c.drawTextPt(48, 150, 11, "Invoice Number: INV-2026-0418", ink)
				c.drawTextPt(48, 172, 11, "Issue Date: April 18, 2026", ink)
				c.drawTextPt(48, 194, 11, "Due Date: May 18, 2026", ink)
				c.drawTextPt(48, 232, 11, "Bill To: Meridian Analytics Inc.", ink)
				c.drawTextPt(48, 254, 11, "Address: 420 Market Street, Suite 900, San Francisco, CA 94105", ink)
				c.fillRectPt(48, 282, 499, 1, color.NRGBA{200, 208, 220, 255})
				c.drawTextPt(48, 306, 11, "Dedicated Compute Cluster (30 days) - $2,400.00", ink)
				c.drawTextPt(48, 334, 11, "Encrypted Archive Storage (12 TB) - $1,250.00", ink)
				c.drawTextPt(48, 362, 11, "Priority Local Support Plan - $1,200.00", ink)
				c.fillRectPt(48, 396, 499, 1, color.NRGBA{200, 208, 220, 255})
				c.drawTextPt(48, 420, 11, "Subtotal: $4,850.00", ink)
				c.drawTextPt(48, 444, 11, "Sales Tax: $388.00", ink)
				c.drawTextPt(48, 472, 13, "Total Due: $5,238.00", ink)
				c.drawTextPt(48, 532, 10.5, "Payment terms: Net 30 days. Reference invoice number on wire transfer.", ink)
				return c.img
			},
		},
		{
			name:        "Two-Column Article",
			pageSize:    gopdf.A4,
			groundTruth: twoColTruth,
			buildVector: func() *gopdf.Document {
				d := gopdf.New()
				p := d.AddPageSize(gopdf.A4)
				p.SetFillColor(gopdf.Black)
				p.SetFont(gopdf.HelveticaBold, 18)
				p.Text(48, 66, "LOCAL DOCUMENT PROCESSING AT SCALE")
				p.SetFont(gopdf.Helvetica, 11.5)
				p.SetFillColor(gopdf.RGB(75, 85, 99))
				p.Text(48, 90, "Deterministic layout analysis and pure Go PDF reconstruction")

				p.SetStrokeColor(gopdf.RGB(160, 170, 185))
				p.SetLineWidth(1.0)
				p.Line(48, 108, 547, 108)

				p.SetFillColor(gopdf.Black)
				// Left column (x=48..274).
				p.SetFont(gopdf.HelveticaBold, 13)
				p.Text(48, 140, "Architecture Overview")
				p.SetFont(gopdf.Helvetica, 11)
				yL := p.TextWrapped(48, 166, 224, 16, twoColLeft1)
				p.TextWrapped(48, yL+16, 224, 16, twoColLeft2)

				// Right column (x=322..547, 48pt clean gutter).
				p.SetFont(gopdf.HelveticaBold, 13)
				p.Text(322, 140, "Quality Verification")
				p.SetFont(gopdf.Helvetica, 11)
				yR := p.TextWrapped(322, 166, 224, 16, twoColRight1)
				p.TextWrapped(322, yR+16, 224, 16, twoColRight2)
				return d
			},
			buildBitmap: func(dpi float64) *image.NRGBA {
				c := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{255, 255, 255, 255})
				ink := color.NRGBA{15, 15, 15, 255}
				c.drawTextPt(48, 52, 16, "LOCAL DOCUMENT PROCESSING AT SCALE", ink)
				c.drawTextPt(48, 82, 11, "Deterministic layout analysis and pure Go PDF reconstruction", color.NRGBA{75, 85, 99, 255})
				c.fillRectPt(48, 108, 499, 1, color.NRGBA{160, 170, 185, 255})
				c.drawTextPt(48, 130, 12, "Architecture Overview", ink)
				yL := c.drawWrappedTextPt(48, 156, 224, 16, 10, twoColLeft1, ink)
				c.drawWrappedTextPt(48, yL+14, 224, 16, 10, twoColLeft2, ink)
				c.drawTextPt(322, 130, 12, "Quality Verification", ink)
				yR := c.drawWrappedTextPt(322, 156, 224, 16, 10, twoColRight1, ink)
				c.drawWrappedTextPt(322, yR+14, 224, 16, 10, twoColRight2, ink)
				return c.img
			},
		},
		{
			name:           "Ruled Financial Table",
			pageSize:       gopdf.A4,
			groundTruth:    finTruth,
			expectedTables: [][][]string{finTable},
			buildVector: func() *gopdf.Document {
				d := gopdf.New()
				p := d.AddPageSize(gopdf.A4)
				p.SetFillColor(gopdf.Black)
				p.SetFont(gopdf.HelveticaBold, 17)
				p.Text(48, 68, "QUARTERLY FINANCIAL PERFORMANCE")
				p.SetFont(gopdf.Helvetica, 11.5)
				p.Text(48, 98, "Consolidated regional revenue figures in US dollars for fiscal year 2026.")

				// Ruled 4-column x 5-row financial table.
				tblX := 48.0
				tblY := 142.0
				colW := []float64{170, 120, 120, 90}
				rowH := 36.0
				totalW := 0.0
				for _, w := range colW {
					totalW += w
				}
				totalH := rowH * float64(len(finTable))

				// Header shading.
				p.SetFillColor(gopdf.RGB(232, 238, 247))
				p.Rect(tblX, tblY, totalW, rowH, gopdf.Fill)

				// Crisp horizontal and vertical grid rules.
				p.SetStrokeColor(gopdf.RGB(60, 72, 88))
				p.SetLineWidth(1.0)
				for r := 0; r <= len(finTable); r++ {
					y := tblY + float64(r)*rowH
					p.Line(tblX, y, tblX+totalW, y)
				}
				xPos := tblX
				for cIdx := 0; cIdx <= len(colW); cIdx++ {
					p.Line(xPos, tblY, xPos, tblY+totalH)
					if cIdx < len(colW) {
						xPos += colW[cIdx]
					}
				}

				// Cell text with comfortable padding away from rules.
				p.SetFillColor(gopdf.Black)
				for r, row := range finTable {
					if r == 0 || r == len(finTable)-1 {
						p.SetFont(gopdf.HelveticaBold, 11.5)
					} else {
						p.SetFont(gopdf.Helvetica, 11.5)
					}
					cx := tblX
					baselineY := tblY + float64(r)*rowH + 22.5
					for cIdx, cell := range row {
						p.Text(cx+10, baselineY, cell)
						cx += colW[cIdx]
					}
				}

				p.SetFont(gopdf.Helvetica, 11)
				p.Text(48, tblY+totalH+42, "All figures are unaudited and prepared under standard local reporting rules.")
				return d
			},
			buildBitmap: func(dpi float64) *image.NRGBA {
				c := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{255, 255, 255, 255})
				ink := color.NRGBA{15, 15, 15, 255}
				rule := color.NRGBA{60, 72, 88, 255}
				c.drawTextPt(48, 56, 15, "QUARTERLY FINANCIAL PERFORMANCE", ink)
				c.drawTextPt(48, 90, 10.5, "Consolidated regional revenue figures in US dollars for fiscal year 2026.", ink)

				tblX := 48.0
				tblY := 142.0
				colW := []float64{170, 120, 120, 90}
				rowH := 36.0
				totalW := 500.0
				totalH := rowH * float64(len(finTable))

				c.fillRectPt(tblX, tblY, totalW, rowH, color.NRGBA{232, 238, 247, 255})
				for r := 0; r <= len(finTable); r++ {
					c.fillRectPt(tblX, tblY+float64(r)*rowH, totalW, 1.5, rule)
				}
				xPos := tblX
				for cIdx := 0; cIdx <= len(colW); cIdx++ {
					c.fillRectPt(xPos, tblY, 1.5, totalH, rule)
					if cIdx < len(colW) {
						xPos += colW[cIdx]
					}
				}
				for r, row := range finTable {
					cx := tblX
					for cIdx, cell := range row {
						c.drawTextPt(cx+10, tblY+float64(r)*rowH+12, 10.5, cell, ink)
						cx += colW[cIdx]
					}
				}
				c.drawTextPt(48, tblY+totalH+36, 10.5, "All figures are unaudited and prepared under standard local reporting rules.", ink)
				return c.img
			},
		},
		{
			name:        "Bitonal Fax Scan",
			pageSize:    gopdf.A4,
			bitonal:     true,
			groundTruth: faxTruth,
			buildVector: func() *gopdf.Document {
				d := gopdf.New()
				p := d.AddPageSize(gopdf.A4)
				p.SetFillColor(gopdf.Black)
				p.SetFont(gopdf.CourierBold, 11.5)
				p.Text(48, 56, "FAX TRANSMISSION  FROM: 555-0194  PAGE 1 OF 1")

				p.SetStrokeColor(gopdf.Black)
				p.SetLineWidth(1.5)
				p.Line(48, 74, 547, 74)

				p.SetFont(gopdf.HelveticaBold, 16)
				p.Text(48, 112, "MEMORANDUM")

				p.SetFont(gopdf.Helvetica, 12)
				p.Text(48, 148, "TO: Operations Department")
				p.Text(48, 170, "FROM: Regional Logistics Center")
				p.Text(48, 192, "DATE: April 18, 2026")
				p.Text(48, 214, "SUBJECT: Quarterly Inventory Audit Schedule")

				p.SetLineWidth(1.0)
				p.Line(48, 234, 547, 234)

				p.SetFont(gopdf.Helvetica, 12)
				y := p.TextWrapped(48, 268, 495, 18, faxBody1)
				p.TextWrapped(48, y+18, 495, 18, faxBody2)
				return d
			},
			buildBitmap: func(dpi float64) *image.NRGBA {
				c := newBitmapCanvas(gopdf.A4, dpi, color.NRGBA{255, 255, 255, 255})
				black := color.NRGBA{0, 0, 0, 255}
				c.drawTextPt(48, 46, 11, "FAX TRANSMISSION FROM: 555-0194 PAGE 1 OF 1", black)
				c.fillRectPt(48, 74, 499, 2, black)
				c.drawTextPt(48, 100, 15, "MEMORANDUM", black)
				c.drawTextPt(48, 140, 11.5, "TO: Operations Department", black)
				c.drawTextPt(48, 162, 11.5, "FROM: Regional Logistics Center", black)
				c.drawTextPt(48, 184, 11.5, "DATE: April 18, 2026", black)
				c.drawTextPt(48, 206, 11.5, "SUBJECT: Quarterly Inventory Audit Schedule", black)
				c.fillRectPt(48, 234, 499, 1.5, black)
				y := c.drawWrappedTextPt(48, 260, 495, 18, 11, faxBody1, black)
				c.drawWrappedTextPt(48, y+16, 495, 18, 11, faxBody2, black)
				return c.img
			},
		},
		{
			name:        "Dark-Mode Slide",
			pageSize:    slideSize,
			groundTruth: slideTruth,
			buildVector: func() *gopdf.Document {
				d := gopdf.New()
				p := d.AddPageSize(slideSize)
				// Deep charcoal/navy background.
				p.SetFillColor(gopdf.RGB(18, 24, 38))
				p.Rect(0, 0, slideSize.W, slideSize.H, gopdf.Fill)
				// Top cyan accent bar.
				p.SetFillColor(gopdf.RGB(56, 189, 248))
				p.Rect(0, 0, slideSize.W, 8, gopdf.Fill)
				// Subtle dark content card.
				p.SetFillColor(gopdf.RGB(28, 38, 56))
				p.Rect(44, 160, slideSize.W-88, 195, gopdf.Fill)

				p.SetFillColor(gopdf.White)
				p.SetFont(gopdf.HelveticaBold, 26)
				p.Text(48, 86, "LOCAL DOCUMENT INTELLIGENCE")

				p.SetFillColor(gopdf.RGB(186, 230, 253))
				p.SetFont(gopdf.Helvetica, 15)
				p.Text(48, 124, "Zero-Cloud Editable PDF Conversion Architecture")

				p.SetFillColor(gopdf.White)
				p.SetFont(gopdf.Helvetica, 14)
				p.Text(68, 208, "Preserves dark backgrounds, logos, and visual fidelity")
				p.Text(68, 258, "Reconstructs live selectable Unicode text and tables")
				p.Text(68, 308, "Verifies PDF/A archival and PDF/UA accessibility locally")
				return d
			},
			buildBitmap: func(dpi float64) *image.NRGBA {
				c := newBitmapCanvas(slideSize, dpi, color.NRGBA{18, 24, 38, 255})
				c.fillRectPt(0, 0, slideSize.W, 8, color.NRGBA{56, 189, 248, 255})
				c.fillRectPt(44, 160, slideSize.W-88, 195, color.NRGBA{28, 38, 56, 255})
				white := color.NRGBA{255, 255, 255, 255}
				c.drawTextPt(48, 64, 22, "LOCAL DOCUMENT INTELLIGENCE", white)
				c.drawTextPt(48, 112, 13.5, "Zero-Cloud Editable PDF Conversion Architecture", color.NRGBA{186, 230, 253, 255})
				c.drawTextPt(68, 196, 12.5, "Preserves dark backgrounds, logos, and visual fidelity", white)
				c.drawTextPt(68, 246, 12.5, "Reconstructs live selectable Unicode text and tables", white)
				c.drawTextPt(68, 296, 12.5, "Verifies PDF/A archival and PDF/UA accessibility locally", white)
				return c.img
			},
		},
	}
}

// --- Pure-Go bitmap canvas & compact 5x7 ASCII glyph renderer ---

type bitmapCanvas struct {
	img *image.NRGBA
	dpi float64
}

func newBitmapCanvas(ps gopdf.PageSize, dpi float64, bg color.NRGBA) *bitmapCanvas {
	w := int(math.Round(ps.W * dpi / 72.0))
	h := int(math.Round(ps.H * dpi / 72.0))
	if w < 16 {
		w = 16
	}
	if h < 16 {
		h = 16
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		off := y * img.Stride
		for x := 0; x < w; x++ {
			img.Pix[off+x*4+0] = bg.R
			img.Pix[off+x*4+1] = bg.G
			img.Pix[off+x*4+2] = bg.B
			img.Pix[off+x*4+3] = bg.A
		}
	}
	return &bitmapCanvas{img: img, dpi: dpi}
}

func (c *bitmapCanvas) ptToPx(v float64) int {
	return int(math.Round(v * c.dpi / 72.0))
}

func (c *bitmapCanvas) fillRectPt(x, y, w, h float64, col color.NRGBA) {
	x0 := c.ptToPx(x)
	y0 := c.ptToPx(y)
	x1 := c.ptToPx(x + w)
	y1 := c.ptToPx(y + h)
	if x1 <= x0 {
		x1 = x0 + 1
	}
	if y1 <= y0 {
		y1 = y0 + 1
	}
	b := c.img.Bounds()
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > b.Dx() {
		x1 = b.Dx()
	}
	if y1 > b.Dy() {
		y1 = b.Dy()
	}
	for py := y0; py < y1; py++ {
		off := py * c.img.Stride
		for px := x0; px < x1; px++ {
			c.img.Pix[off+px*4+0] = col.R
			c.img.Pix[off+px*4+1] = col.G
			c.img.Pix[off+px*4+2] = col.B
			c.img.Pix[off+px*4+3] = col.A
		}
	}
}

func (c *bitmapCanvas) drawTextPt(x, y, fontSizePt float64, text string, col color.NRGBA) {
	pxH := fontSizePt * c.dpi / 72.0
	scale := int(math.Round(pxH / 7.0))
	if scale < 1 {
		scale = 1
	}
	curX := c.ptToPx(x)
	baseY := c.ptToPx(y)
	b := c.img.Bounds()
	maxW, maxH := b.Dx(), b.Dy()

	for _, r := range text {
		glyph := lookupGlyph5x7(r)
		for row := 0; row < 7; row++ {
			bits := glyph[row]
			for bit := 0; bit < 5; bit++ {
				if (bits & (1 << uint(4-bit))) == 0 {
					continue
				}
				for sy := 0; sy < scale; sy++ {
					py := baseY + row*scale + sy
					if py < 0 || py >= maxH {
						continue
					}
					off := py * c.img.Stride
					for sx := 0; sx < scale; sx++ {
						px := curX + bit*scale + sx
						if px < 0 || px >= maxW {
							continue
						}
						c.img.Pix[off+px*4+0] = col.R
						c.img.Pix[off+px*4+1] = col.G
						c.img.Pix[off+px*4+2] = col.B
						c.img.Pix[off+px*4+3] = col.A
					}
				}
			}
		}
		curX += 6 * scale
	}
}

func (c *bitmapCanvas) drawWrappedTextPt(x, y, maxWidthPt, lineHeightPt, fontSizePt float64, text string, col color.NRGBA) float64 {
	pxH := fontSizePt * c.dpi / 72.0
	scale := int(math.Round(pxH / 7.0))
	if scale < 1 {
		scale = 1
	}
	charPt := float64(6*scale) * 72.0 / c.dpi
	if charPt <= 0 {
		charPt = fontSizePt * 0.6
	}
	maxChars := int(maxWidthPt / charPt)
	if maxChars < 8 {
		maxChars = 8
	}

	words := strings.Fields(text)
	var line strings.Builder
	curY := y
	for _, w := range words {
		if line.Len() > 0 && line.Len()+1+len(w) > maxChars {
			c.drawTextPt(x, curY, fontSizePt, line.String(), col)
			curY += lineHeightPt
			line.Reset()
		}
		if line.Len() > 0 {
			line.WriteByte(' ')
		}
		line.WriteString(w)
	}
	if line.Len() > 0 {
		c.drawTextPt(x, curY, fontSizePt, line.String(), col)
		curY += lineHeightPt
	}
	return curY
}

// lookupGlyph5x7 returns a crisp 5x7 monochrome bitmap glyph for printable
// ASCII characters (lowercase maps cleanly to compact forms or uppercase).
func lookupGlyph5x7(r rune) [7]uint8 {
	if g, ok := font5x7[r]; ok {
		return g
	}
	if r >= 'a' && r <= 'z' {
		if g, ok := font5x7[r-'a'+'A']; ok {
			return g
		}
	}
	return font5x7[' ']
}

var font5x7 = map[rune][7]uint8{
	' ': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
	'!': {0x04, 0x04, 0x04, 0x04, 0x04, 0x00, 0x04},
	'#': {0x0A, 0x0A, 0x1F, 0x0A, 0x1F, 0x0A, 0x0A},
	'$': {0x04, 0x0F, 0x14, 0x0E, 0x05, 0x1E, 0x04},
	'%': {0x18, 0x19, 0x02, 0x04, 0x08, 0x13, 0x03},
	'(': {0x02, 0x04, 0x08, 0x08, 0x08, 0x04, 0x02},
	')': {0x08, 0x04, 0x02, 0x02, 0x02, 0x04, 0x08},
	'+': {0x00, 0x04, 0x04, 0x1F, 0x04, 0x04, 0x00},
	',': {0x00, 0x00, 0x00, 0x00, 0x00, 0x06, 0x04},
	'-': {0x00, 0x00, 0x00, 0x1F, 0x00, 0x00, 0x00},
	'.': {0x00, 0x00, 0x00, 0x00, 0x00, 0x06, 0x06},
	'/': {0x01, 0x01, 0x02, 0x04, 0x08, 0x10, 0x10},
	'0': {0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E},
	'1': {0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'2': {0x0E, 0x11, 0x01, 0x02, 0x04, 0x08, 0x1F},
	'3': {0x1F, 0x02, 0x04, 0x02, 0x01, 0x11, 0x0E},
	'4': {0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02},
	'5': {0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E},
	'6': {0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E},
	'7': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
	'8': {0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E},
	'9': {0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C},
	':': {0x00, 0x06, 0x06, 0x00, 0x06, 0x06, 0x00},
	'A': {0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'B': {0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E},
	'C': {0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E},
	'D': {0x1C, 0x12, 0x11, 0x11, 0x11, 0x12, 0x1C},
	'E': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F},
	'F': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10},
	'G': {0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0F},
	'H': {0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'I': {0x0E, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'J': {0x07, 0x02, 0x02, 0x02, 0x02, 0x12, 0x0C},
	'K': {0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11},
	'L': {0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
	'M': {0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11},
	'N': {0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11},
	'O': {0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'P': {0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10},
	'Q': {0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D},
	'R': {0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
	'S': {0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E},
	'T': {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	'U': {0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'V': {0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04},
	'W': {0x11, 0x11, 0x11, 0x15, 0x15, 0x1B, 0x11},
	'X': {0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11},
	'Y': {0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04},
	'Z': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F},
}
