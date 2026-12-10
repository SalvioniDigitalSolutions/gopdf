package localcmd

import (
	"image"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestWriteTempPNGAbsoluteUnderRelativeTMPDIR: with a relative TMPDIR the
// page image path was relative, so a child started in Options.WorkDir did
// not find it, and a TMPDIR starting with "-" made it read as an option.
func TestWriteTempPNGAbsoluteUnderRelativeTMPDIR(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TMPDIR is not consulted on Windows")
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(t.TempDir(), "-rel")
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(wd, base)
	if err != nil {
		t.Skip(err)
	}
	t.Setenv("TMPDIR", rel)
	path, cleanup, err := writeTempPNG(image.NewGray(image.Rect(0, 0, 4, 4)))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if !filepath.IsAbs(path) || strings.HasPrefix(path, "-") {
		t.Fatalf("temp image path %q is not absolute", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}
