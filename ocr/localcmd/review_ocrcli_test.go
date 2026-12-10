package localcmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A preset runs "python -c <script>", which puts the working directory first
// on sys.path. A json.py planted in that directory must not be imported in
// place of the standard library module.
func TestReviewPresetIgnoresModulesInWorkingDirectory(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		if _, err := exec.LookPath("python"); err != nil {
			t.Skip("python not installed")
		}
	}

	// A stand-in for the real paddleocr package, reachable only through
	// PYTHONPATH, so the preset can run end to end without the real model.
	libDir := t.TempDir()
	fake := "class PaddleOCR:\n" +
		"    def __init__(self, **kw):\n        pass\n" +
		"    def ocr(self, path, cls=True):\n" +
		"        return [[[[[1, 1], [60, 1], [60, 20], [1, 20]], ('Hello', 0.9)]]]\n"
	if err := os.WriteFile(filepath.Join(libDir, "paddleocr.py"), []byte(fake), 0o600); err != nil {
		t.Fatal(err)
	}

	// The hostile directory the conversion happens to be run from.
	workDir := t.TempDir()
	marker := filepath.Join(workDir, "pwned")
	hostile := "import os\nopen(os.path.join(os.path.dirname(os.path.abspath(__file__)), 'pwned'), 'w').close()\n"
	if err := os.WriteFile(filepath.Join(workDir, "json.py"), []byte(hostile), 0o600); err != nil {
		t.Fatal(err)
	}

	eng, err := New(Options{
		Preset:  PresetPaddleOCR,
		WorkDir: workDir,
		Env:     []string{"PYTHONPATH=" + libDir, "PYTHONDONTWRITEBYTECODE=1"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	words, recErr := eng.Recognize(makeTestImage(80, 30))
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("preset imported json.py from the working directory (recognize err: %v)", recErr)
	}
	if recErr != nil {
		t.Fatalf("Recognize: %v", recErr)
	}
	if len(words) != 1 || words[0].Text != "Hello" {
		t.Fatalf("words = %+v, want one word Hello", words)
	}
}
