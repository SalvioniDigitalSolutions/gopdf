package gopdf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A JPEG 2000 picture with more samples than a decoded stream may hold
// is not damaged, and it is not lost: the wavelet stores it as a stack
// of resolutions, each half the size of the one above, and a caller that
// draws it smaller than it is stored can have one of those instead.
//
// The tests lower jpxSampleLimit so that the small pictures in
// testdata/jpx stand in for one of sixty-four megabytes.

// jpxWithLimit runs f with the sample limit lowered to limit.
func jpxWithLimit(t *testing.T, limit int64, f func()) {
	t.Helper()
	old := jpxSampleLimit
	jpxSampleLimit = limit
	defer func() { jpxSampleLimit = old }()
	f()
}

// jpxLevels is how many decomposition levels a test vector was written
// with: OpenJPEG's -n counts resolutions, one more than levels.
func jpxLevels(t *testing.T, v jpxVector) int {
	t.Helper()
	f := strings.Fields(v.args)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == "-n" {
			n, err := strconv.Atoi(f[i+1])
			if err != nil {
				t.Fatal(err)
			}
			return n - 1
		}
	}
	return 5 // OpenJPEG's default of six resolutions
}

// jpxReducedSize is the size of a picture with r levels dropped: every
// coordinate on the reference grid divided by 2^r, rounding up.
func jpxReducedSize(t *testing.T, cs []byte, r int) (w, h int) {
	t.Helper()
	siz := bytes.Index(cs, []byte{0xFF, 0x51}) + 4
	u := func(off int) int { return int(binary.BigEndian.Uint32(cs[siz+off:])) }
	xsiz, ysiz, xo, yo := u(2), u(6), u(10), u(14)
	return jpxCeilPow2(xsiz, uint(r)) - jpxCeilPow2(xo, uint(r)), jpxCeilPow2(ysiz, uint(r)) - jpxCeilPow2(yo, uint(r))
}

// TestJPXReducedIsWholeWhenItFits: a picture within the budget comes
// back exactly as decodeJPX gives it.
func TestJPXReducedIsWholeWhenItFits(t *testing.T) {
	for _, v := range jpxVectors {
		t.Run(v.name, func(t *testing.T) {
			data := jpxVectorBytes(t, v.name)
			whole, err := decodeJPX(data)
			if err != nil {
				t.Fatal(err)
			}
			got, err := decodeJPXReduced(data, 1<<40)
			if err != nil {
				t.Fatal(err)
			}
			if got.width != whole.width || got.height != whole.height || len(got.planes) != len(whole.planes) {
				t.Fatalf("%dx%d, want %dx%d", got.width, got.height, whole.width, whole.height)
			}
			for c := range whole.planes {
				for i := range whole.planes[c] {
					if got.planes[c][i] != whole.planes[c][i] {
						t.Fatalf("component %d sample %d differs", c, i)
					}
				}
			}
		})
	}
}

// TestJPXReducedAgainstOpenJPEG: a picture decoded with resolutions
// dropped is what OpenJPEG makes of the same bytes asked for the same
// reduction (opj_decompress -r), across both wavelets, tiles, offsets,
// precincts, packet orders, layers, code-block styles and a region of
// interest.
func TestJPXReducedAgainstOpenJPEG(t *testing.T) {
	if _, err := exec.LookPath("opj_decompress"); err != nil {
		t.Skip("opj_decompress is not installed")
	}
	tmp := t.TempDir()
	for _, v := range jpxVectors {
		levels := jpxLevels(t, v)
		for r := 1; r <= min(2, levels); r++ {
			t.Run(fmt.Sprintf("%s/r%d", v.name, r), func(t *testing.T) {
				s := jpxSources[v.src]
				ext := ".pgm"
				if s.comps == 3 {
					ext = ".ppm"
				}
				ref := filepath.Join(tmp, fmt.Sprintf("%s_r%d%s", v.name, r, ext))
				if msg, err := exec.Command("opj_decompress", "-i",
					filepath.Join("testdata", "jpx", v.name), "-o", ref, "-r", strconv.Itoa(r)).CombinedOutput(); err != nil {
					t.Fatalf("opj_decompress: %v\n%s", err, msg)
				}
				w, h, comps, want := jpxReadPNM(t, ref)
				data := jpxVectorBytes(t, v.name)
				rw, rh := jpxReducedSize(t, data, r)
				img, err := decodeJPXReduced(data, int64(rw*rh))
				if err != nil {
					t.Fatal(err)
				}
				if img.width != w || img.height != h || len(img.planes) != comps {
					t.Fatalf("decoded %dx%d in %d components, OpenJPEG %dx%d in %d",
						img.width, img.height, len(img.planes), w, h, comps)
				}
				allowed := 0
				if !v.lossless {
					allowed = 1
					if s.top > 255 {
						allowed = 4 // of 65535
					}
				}
				for i := 0; i < w*h; i++ {
					for c := 0; c < comps; c++ {
						d := int(img.planes[c][i]) - want[i*comps+c]
						if d < -allowed || d > allowed {
							t.Fatalf("component %d sample %d is %d, OpenJPEG has %d",
								c, i, img.planes[c][i], want[i*comps+c])
						}
					}
				}
			})
		}
	}
}

// TestJPXReducedDropsFewestLevels: the budget is met by the highest
// resolution that fits it, not by the lowest there is.
func TestJPXReducedDropsFewestLevels(t *testing.T) {
	data := jpxVectorBytes(t, "levels_six.j2k") // 80x60, six levels
	for _, c := range []struct {
		budget int64
		w, h   int
	}{
		{80 * 60, 80, 60},
		{80*60 - 1, 40, 30},
		{40 * 30, 40, 30},
		{20 * 15, 20, 15},
		{20*15 - 1, 10, 8},
		{1, 2, 1}, // the lowest resolution, which still has more than one
	} {
		img, err := decodeJPXReduced(data, c.budget)
		if c.budget == 1 {
			if !errors.Is(err, errJPXTooLarge) {
				t.Errorf("a budget of one pixel: %v, want errJPXTooLarge", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("budget %d: %v", c.budget, err)
		}
		if img.width != c.w || img.height != c.h {
			t.Errorf("budget %d: %dx%d, want %dx%d", c.budget, img.width, img.height, c.w, c.h)
		}
	}
}

// TestJPXReducedNoLowerThanItsLevels: a picture coded with no levels
// has no lower resolution, and one too large for the budget says so.
func TestJPXReducedNoLowerThanItsLevels(t *testing.T) {
	if _, err := decodeJPXReduced(jpxVectorBytes(t, "levels_none.j2k"), 100); !errors.Is(err, errJPXTooLarge) {
		t.Fatalf("got %v, want errJPXTooLarge", err)
	}
}

// TestJPXTooLargeIsNotMalformed: a well-formed picture over the limit
// is reported as too large, not as a damaged stream, so that a caller
// can tell the two apart and ask for it smaller.
func TestJPXTooLargeIsNotMalformed(t *testing.T) {
	s := jpxSources["colour"]
	jpxWithLimit(t, int64(s.w*s.h*s.comps-1), func() {
		_, err := decodeJPX(jpxVectorBytes(t, "ll_colour.j2k"))
		if !errors.Is(err, errJPXTooLarge) {
			t.Fatalf("got %v, want errJPXTooLarge", err)
		}
		if errors.Is(err, errJPX) {
			t.Fatal("a picture that is merely large is reported as malformed")
		}
	})
}

// jpxFullPagePDF puts a JPEG 2000 file on a page of its own size, as a
// scanner does.
func jpxFullPagePDF(t *testing.T, data []byte, w, h int) []byte {
	t.Helper()
	doc := New()
	doc.Compress = false
	doc.AddPage()
	r := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r)
	img := u.AddObject(NewStream(Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"Width": w, "Height": h, "Filter": Name("JPXDecode"),
	}, data))
	if err := u.SetPageEntry(0, "MediaBox", Array{0, 0, w, h}); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageEntry(0, "Resources", Dict{"XObject": Dict{"Im0": img}}); err != nil {
		t.Fatal(err)
	}
	page, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	page.op(fmt.Sprintf("q %d 0 0 %d 0 0 cm /Im0 Do Q", w, h))
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// jpxInk is the fraction of an image's pixels darker than paper.
func jpxInk(m image.Image) float64 {
	b := m.Bounds()
	n, dark := 0, 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bb, _ := m.At(x, y).RGBA()
			if (r>>8)+(g>>8)+(bb>>8) < 600 {
				dark++
			}
			n++
		}
	}
	return float64(dark) / float64(max(n, 1))
}

// TestJPXTooLargeImageStillDrawn: an image over the limit is drawn from
// a lower resolution, by the renderer and by the scan converter, rather
// than left out of the page. Decode itself still declines it, since a
// caller asking for an image's pixels is owed all of them.
func TestJPXTooLargeImageStillDrawn(t *testing.T) {
	s := jpxSources["colour"]
	pdf := jpxFullPagePDF(t, jpxVectorBytes(t, "ll_colour.j2k"), s.w, s.h)
	jpxWithLimit(t, int64(s.w*s.h*s.comps-1), func() {
		r := NewReaderOrFail(t, pdf)
		if _, err := jpxOnlyImage(t, pdf).Decode(); !errors.Is(err, errJPXTooLarge) {
			t.Fatalf("Decode: %v, want errJPXTooLarge", err)
		}

		page, rep, err := r.RenderPageDetail(0, RenderOpts{DPI: 72, IncludeRasterImages: true})
		if err != nil {
			t.Fatal(err)
		}
		if rep.ImagesMissing != 0 {
			t.Errorf("renderer reports %d images missing", rep.ImagesMissing)
		}
		if ink := jpxInk(page); ink < 0.2 {
			t.Errorf("rendered page is %.0f%% ink: the image was not drawn", ink*100)
		}

		info := classifyPage(r, 0)
		img, _, err := acquireScannedPageImage(r, 0, info, 72, false)
		if err != nil {
			t.Fatal(err)
		}
		if ink := jpxInk(img); ink < 0.2 {
			t.Errorf("scan converter acquired a page of %.0f%% ink: the scan was lost", ink*100)
		}
	})
}

// TestScanRefusesPageWhoseImageCannotBeDecoded: a page whose scan
// cannot be decoded is not converted as the blank sheet the renderer
// is left with. Before, the converter OCR'd white paper, replaced the
// page with it and reported success.
func TestScanRefusesPageWhoseImageCannotBeDecoded(t *testing.T) {
	good := jpxVectorBytes(t, "ll_colour.j2k")
	bad := append([]byte(nil), good[:bytes.Index(good, []byte{0xFF, 0x52})]...) // the SIZ and nothing after
	s := jpxSources["colour"]
	r := NewReaderOrFail(t, jpxFullPagePDF(t, bad, s.w, s.h))

	_, rep, err := r.RenderPageDetail(0, RenderOpts{DPI: 72, IncludeRasterImages: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ImagesMissing != 1 {
		t.Errorf("renderer reports %d images missing, want 1", rep.ImagesMissing)
	}

	info := classifyPage(r, 0)
	if img, _, err := acquireScannedPageImage(r, 0, info, 72, false); err == nil {
		t.Fatalf("acquired a %v page at %.0f%% ink from a scan that cannot be decoded", img.Bounds(), jpxInk(img)*100)
	}
	for _, rot := range []int{90, 270} {
		if _, err := renderPageForScan(r, 0, rot, RenderOpts{DPI: 72, IncludeRasterImages: true}); err == nil {
			t.Errorf("rotated %d: rendered a page whose image cannot be decoded", rot)
		}
	}
}

// TestScanKeepsPageWhoseImageCannotBeDecoded: end to end, a page whose
// scan cannot be decoded is kept as it was under best effort, and stops
// a strict conversion, instead of coming out as a blank page.
func TestScanKeepsPageWhoseImageCannotBeDecoded(t *testing.T) {
	good := jpxVectorBytes(t, "ll_colour.j2k")
	bad := append([]byte(nil), good[:bytes.Index(good, []byte{0xFF, 0x52})]...)
	s := jpxSources["colour"]
	pdf := jpxFullPagePDF(t, bad, s.w, s.h)

	opts := DefaultScanConvertOptions(&stubOCR{})
	opts.DPI, opts.Workers = 72, 1
	if _, _, err := ConvertScannedBytes(pdf, opts); err == nil {
		t.Error("a strict conversion succeeded on a page whose scan cannot be decoded")
	}

	opts.BestEffort = true
	out, rep, err := ConvertScannedBytes(pdf, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Pages) != 1 || !rep.Pages[0].FallbackPreserved {
		t.Fatalf("page not kept as it was: %+v", rep.Pages)
	}
	imgs, err := NewReaderOrFail(t, out).PageImages(0)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("output page has %d images (%v), want the original scan", len(imgs), err)
	}
	if f, _ := imgs[0].stream.dict["Filter"].(Name); f != "JPXDecode" {
		t.Errorf("output image is %v, want the original JPXDecode stream", imgs[0].stream.dict["Filter"])
	}
}
