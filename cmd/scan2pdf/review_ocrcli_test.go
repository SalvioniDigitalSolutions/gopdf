package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

// A backend whose constructor fails must come back as a nil interface. A
// typed nil pointer inside a non-nil OCREngine slipped past the CLI's
// "ocrEngine == nil" check and the conversion then dereferenced it, crashing
// the whole process instead of reporting that OCR is unavailable.
func TestReviewBuildOCREngineFailureIsNilInterface(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-tesseract")
	cases := []struct {
		backend string
		cmd     string
	}{
		{backend: "tesseract"},
		{backend: "localcmd", cmd: missing + " {image}"},
	}
	for _, tc := range cases {
		eng, err := buildOCREngine(tc.backend, missing, "", tc.cmd, "", []string{"eng"}, 3, 300, false, false)
		if err == nil {
			t.Errorf("%s: expected an error for a missing binary", tc.backend)
			continue
		}
		if eng != nil {
			t.Errorf("%s: failed constructor returned non-nil OCREngine %T", tc.backend, eng)
		}
	}
}

// With an unavailable OCR backend, converting a scan must fail with an exit
// code rather than panic.
func TestReviewMissingOCRBackendDoesNotCrash(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "scan.png")
	writeReviewPNG(t, inPath)
	missing := filepath.Join(dir, "no-such-tesseract")
	code := run([]string{"-quiet", "-tesseract", missing, "-in", inPath, "-out", filepath.Join(dir, "out.pdf")})
	if code == 0 {
		t.Fatalf("conversion without any OCR engine exited 0")
	}
}

// "scan2pdf in.pdf in.pdf" must not replace the original with the converted
// output.
func TestReviewRefusesToOverwriteInput(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "doc.pdf")
	doc := gopdf.New()
	p := doc.AddPage()
	p.SetFont(gopdf.Helvetica, 12)
	p.Text(72, 100, "original content")
	if err := doc.Save(inPath); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(inPath)
	if err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"-quiet", "-in", inPath, "-out", inPath}); code == 0 {
		t.Errorf("converting a file onto itself exited 0")
	}
	after, err := os.ReadFile(inPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("input file was overwritten (%d -> %d bytes)", len(before), len(after))
	}
}

func writeReviewPNG(t *testing.T, path string) {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 400, 200))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	for y := 80; y < 110; y++ {
		for x := 40; x < 360; x += 3 {
			img.SetGray(x, y, color.Gray{Y: 0})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

// Moving a processed input into -done-dir/-error-dir must not replace an
// earlier input of the same name that is already archived there.
func TestReviewMoveProcessedInputKeepsEarlierArchivedFile(t *testing.T) {
	dir := t.TempDir()
	done := filepath.Join(dir, "done")
	if err := os.MkdirAll(done, 0o755); err != nil {
		t.Fatal(err)
	}
	first := []byte("first scan")
	if err := os.WriteFile(filepath.Join(done, "scan.pdf"), first, 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "scan.pdf")
	second := []byte("second scan")
	if err := os.WriteFile(src, second, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := moveProcessedInput(src, done); err != nil {
		t.Fatalf("moveProcessedInput: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(done, "scan.pdf")); !bytes.Equal(got, first) {
		t.Fatalf("earlier archived scan.pdf was replaced: %q", got)
	}
	entries, err := os.ReadDir(done)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if got, _ := os.ReadFile(filepath.Join(done, e.Name())); bytes.Equal(got, second) {
			found = true
		}
	}
	if !found {
		t.Fatalf("second input is not in the done directory")
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source still present after move: %v", err)
	}
}
