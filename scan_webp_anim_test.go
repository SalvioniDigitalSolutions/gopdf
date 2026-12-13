package gopdf

import (
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testSolidNRGBA(w, h int, c color.NRGBA) *image.NRGBA {
	im := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(im.Pix); i += 4 {
		im.Pix[i], im.Pix[i+1], im.Pix[i+2], im.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	return im
}

// testANMFChunk is an animation frame drawing img at (x, y), which must
// be even, with the ANMF flags (bit 1: do not blend; bit 0: dispose to
// the background).
func testANMFChunk(x, y int, img *image.NRGBA, flags byte) []byte {
	var bw testVP8LBitWriter
	bw.writeBits(0, 1) // no transforms
	testWriteVP8LLiteralImageData(&bw, testNRGBAToARGB(img), true, false)
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	vp8l := append(testVP8LHeader(w, h, true), bw.finish()...)
	u24 := func(b []byte, v int) []byte { return append(b, byte(v), byte(v>>8), byte(v>>16)) }
	p := u24(nil, x/2)
	p = u24(p, y/2)
	p = u24(p, w-1)
	p = u24(p, h-1)
	p = u24(p, 100) // duration
	p = append(p, flags)
	return testWebPChunk("ANMF", append(p, testWebPChunk("VP8L", vp8l)...))
}

func testAnimatedWebP(w, h int, frames ...[]byte) []byte {
	anim := testWebPChunk("ANIM", []byte{255, 255, 255, 255, 0, 0})
	return testWebPContainer(append([][]byte{testWebPVP8XChunk(0x12, w, h), anim}, frames...)...)
}

func testPixel(im *image.NRGBA, x, y int) color.NRGBA {
	o := im.PixOffset(x, y)
	return color.NRGBA{im.Pix[o], im.Pix[o+1], im.Pix[o+2], im.Pix[o+3]}
}

// TestAnimatedWebPFramesComposite: only an animation's first frame was
// read, as a bare bitstream, so a frame smaller than the canvas or drawn
// at an offset came out at its own size and the other frames were lost.
// Each frame is now drawn on the canvas at its offset, blended or not,
// disposed or not, and each canvas is a page.
func TestAnimatedWebPFramesComposite(t *testing.T) {
	white := color.NRGBA{255, 255, 255, 255}
	data := testAnimatedWebP(40, 30,
		testANMFChunk(0, 0, testSolidNRGBA(40, 30, white), 2),
		// Half-transparent red, blended and then disposed.
		testANMFChunk(10, 8, testSolidNRGBA(10, 6, color.NRGBA{255, 0, 0, 128}), 1),
		// Opaque green, not blended.
		testANMFChunk(0, 0, testSolidNRGBA(2, 2, color.NRGBA{0, 200, 0, 255}), 2),
	)
	pages, dpis, err := decodeAnyScanImagePagesOnce(data, scanPageBound{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 3 || len(dpis) != 3 {
		t.Fatalf("%d pages, %d dpis, want 3", len(pages), len(dpis))
	}
	for i, p := range pages {
		if p.Bounds() != image.Rect(0, 0, 40, 30) {
			t.Errorf("page %d bounds %v, want the 40x30 canvas", i+1, p.Bounds())
		}
	}
	for _, tc := range []struct {
		page, x, y int
		want       color.NRGBA
	}{
		{1, 12, 10, white},
		{2, 12, 10, color.NRGBA{255, 127, 127, 255}}, // red at alpha 128 over white
		{2, 10, 8, color.NRGBA{255, 127, 127, 255}},
		{2, 20, 8, white},          // just right of the frame
		{2, 9, 10, white},          // just left of it
		{3, 12, 10, color.NRGBA{}}, // disposed to transparent
		{3, 30, 20, white},
		{3, 1, 1, color.NRGBA{0, 200, 0, 255}},
	} {
		if got := testPixel(pages[tc.page-1], tc.x, tc.y); got != tc.want {
			t.Errorf("page %d (%d,%d) = %v, want %v", tc.page, tc.x, tc.y, got, tc.want)
		}
	}
	first, err := decodeWebP(data)
	if err != nil || first.Bounds() != image.Rect(0, 0, 40, 30) {
		t.Errorf("decodeWebP: %v, %v", first.Bounds(), err)
	}
}

func TestAnimatedWebPRejectsBadFrames(t *testing.T) {
	px := testSolidNRGBA(4, 4, color.NRGBA{1, 2, 3, 255})
	outside := testAnimatedWebP(10, 10, testANMFChunk(8, 8, px, 0))
	if _, err := decodeWebPPages(outside); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("frame outside the canvas: err = %v", err)
	}
	frame := testANMFChunk(0, 0, px, 0)
	wrongSize := append([]byte(nil), frame...)
	binary.LittleEndian.PutUint16(wrongSize[8+6:], 5) // header says 6 wide
	if _, err := decodeWebPPages(testAnimatedWebP(10, 10, wrongSize)); err == nil || !strings.Contains(err.Error(), "header says") {
		t.Errorf("frame of the wrong size: err = %v", err)
	}
	many := make([][]byte, maxWebPFrames+1)
	for i := range many {
		many[i] = frame
	}
	if _, err := decodeWebPPages(testAnimatedWebP(10, 10, many...)); err == nil {
		t.Errorf("%d frames accepted", len(many))
	}
}

// TestAnimatedWebPFromLibwebp decodes animations libwebp's img2webp
// writes, whose later frames are small patches at offsets, blended over
// the frame before, and checks every page against the frame it came from.
func TestAnimatedWebPFromLibwebp(t *testing.T) {
	bin, err := exec.LookPath("img2webp")
	if err != nil {
		t.Skip("img2webp not installed")
	}
	dir := t.TempDir()
	var frames []*image.NRGBA
	args := []string{"-loop", "0", "-lossless"}
	for n := 0; n < 4; n++ {
		im := testSolidNRGBA(120, 80, color.NRGBA{255, 255, 255, 255})
		for y := 10 + 5*n; y < 25+5*n; y++ {
			for x := 10 + 20*n; x < 25+20*n; x++ {
				o := im.PixOffset(x, y)
				im.Pix[o], im.Pix[o+1], im.Pix[o+2] = 200, 30, 30
			}
		}
		frames = append(frames, im)
		path := filepath.Join(dir, "f"+string(rune('0'+n))+".png")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := png.Encode(f, im); err != nil {
			t.Fatal(err)
		}
		f.Close()
		args = append(args, path)
	}
	out := filepath.Join(dir, "anim.webp")
	if res, err := exec.Command(bin, append(args, "-o", out)...).CombinedOutput(); err != nil {
		t.Fatalf("img2webp: %v\n%s", err, res)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	pages, err := decodeWebPPages(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != len(frames) {
		t.Fatalf("%d pages, want %d", len(pages), len(frames))
	}
	for i := range frames {
		testAssertImageEqual(t, pages[i], frames[i])
	}
}
