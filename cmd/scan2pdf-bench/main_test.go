package main

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

func TestRunSingleBenchCaseFailsOnVeraPDFFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock binary test")
	}

	binDir := t.TempDir()
	// qpdf passes cleanly, while verapdf reports validation failure!
	if err := os.WriteFile(filepath.Join(binDir, "qpdf"), []byte("#!/bin/sh\necho 'No syntax errors'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "verapdf"), []byte("#!/bin/sh\necho 'FAIL ISO 19005-2 clause 6.2'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	spec, words := buildSmokeCase(t, "VeraFailCheck", color.NRGBA{255, 255, 255, 255}, color.NRGBA{15, 15, 15, 255}, []string{
		"VERAPDF FAILURE TEST",
	}, nil)
	cfg := benchRunConfig{
		OCR:            &mockBenchOCR{layouts: [][]gopdf.OCRLayoutWord{words}},
		OCRBackend:     "mock",
		Mode:           gopdf.ConvertEditable,
		ModeName:       "editable",
		DPI:            200,
		NoVisual:       true,
		VerifyExternal: true,
		configureOpts: func(opts *gopdf.ScanConvertOptions) {
			opts.NoDeskew = true
			opts.NoAutoRotate = true
			opts.NoEmbedFonts = true
			opts.NoVerticalMargins = true
			opts.NoStripWatermarks = true
			opts.NoDetectBarcodes = true
			opts.NoDetectMath = true
			opts.NoDetectFootnotes = true
			opts.NoTextDecorations = true
			opts.NoBitonalCCITT = true
		},
	}

	res := runSingleBenchCase(context.Background(), spec, cfg)
	if res.Error == "" {
		t.Fatal("expected runSingleBenchCase to fail when verapdf fails, got empty res.Error")
	}
	if !strings.Contains(res.Error, "verapdf: FAIL") {
		t.Errorf("expected verapdf: FAIL detail in res.Error, got: %q", res.Error)
	}
}

func TestFormatBenchTableAndStatusPDFUA2(t *testing.T) {
	cfg := benchRunConfig{
		OCRBackend: "mock",
		ModeName:   "editable",
		DPI:        200,
		PDFA:       gopdf.PDFA4f,
		PDFUA2:     true,
		NoVisual:   true,
	}

	okCase := BenchCaseResult{
		Name:          "Archival UA2",
		Pages:         1,
		InputBytes:    2048,
		OutputBytes:   1024,
		Verified:      true,
		PDFAVerified:  true,
		PDFUAVerified: true,
	}
	if got := formatCaseStatus(okCase, cfg); got != "OK (A,UA2)" {
		t.Errorf("formatCaseStatus(ok UA2) = %q, want %q", got, "OK (A,UA2)")
	}

	failUA2 := okCase
	failUA2.PDFUAVerified = false
	if got := formatCaseStatus(failUA2, cfg); got != "PDFUA2-FAIL" {
		t.Errorf("formatCaseStatus(fail UA2) = %q, want %q", got, "PDFUA2-FAIL")
	}

	tbl := formatBenchTable(BenchSummary{
		OCRBackend: "mock",
		Mode:       "editable",
		Cases:      []BenchCaseResult{okCase},
	}, cfg)
	if !strings.Contains(tbl, "pdfua=2") {
		t.Errorf("formatBenchTable missing pdfua=2 header:\n%s", tbl)
	}
	if !strings.Contains(tbl, "OK (A,UA2)") {
		t.Errorf("formatBenchTable missing OK (A,UA2) status:\n%s", tbl)
	}
}

func TestEngineHelpAndBuildBenchOCRIncludesWinOCRAndConsensus(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-h"}, &stdout, &stderr); code != 0 {
		t.Fatalf("-h exited with %d, want 0", code)
	}
	help := stderr.String()
	for _, want := range []string{"winocr", "consensus"} {
		if !strings.Contains(help, want) {
			t.Errorf("help text missing %q:\n%s", want, help)
		}
	}

	_, _, err := buildBenchOCR("bogus-engine", 200)
	if err == nil {
		t.Fatal("expected error for unknown OCR backend")
	}
	for _, want := range []string{"winocr", "consensus"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("unknown backend error missing %q: %v", want, err)
		}
	}
}

func TestSyntheticAndRenderPDFContextCancellation(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := buildSyntheticBenchCases(canceledCtx, 72, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("buildSyntheticBenchCases(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := renderPDFToPNGs(canceledCtx, "pdftoppm", "/nonexistent.pdf", "/tmp/p", 72); !errors.Is(err, context.Canceled) {
		t.Errorf("renderPDFToPNGs(canceled) err = %v, want context.Canceled", err)
	}
}
