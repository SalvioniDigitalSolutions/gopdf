package gopdf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The JPEG 2000 decoder is tested on streams it did not write.
//
// A decoder checked against its own encoder agrees with itself, which
// is not the same as being right, and this package has no encoder for
// the format anyway. The pictures in testdata/jpx were written by
// OpenJPEG from a pattern this file can draw again, one for each thing
// the standard lets a stream do: both wavelets, tiles, precincts, the
// five packet orders, layers, every code-block style, a region of
// interest, subsampled components. A lossless one has to come back as
// the pattern exactly. A lossy one has to come back close to it, and —
// where OpenJPEG is installed to ask — within a level of what OpenJPEG
// makes of the same bytes.
//
// GOPDF_JPX_REGEN=1 writes the pictures again; it needs opj_compress.

// jpxPattern is the picture every test stream was made from: edges,
// slopes and texture, so that no sub-band is empty. It is whole-number
// arithmetic only, so that it is the same picture wherever it is drawn.
func jpxPattern(x, y, c, top int) int {
	v := x*3 + y*2 + c*37 + ((x/9+y/7+c)&1)*90 + (x*y)>>4
	if top > 255 {
		return (v * 257) & top
	}
	return v & top
}

type jpxSource struct {
	w, h, comps, top int
}

var jpxSources = map[string]jpxSource{
	"grey":   {61, 47, 1, 255},
	"colour": {53, 41, 3, 255},
	"blocks": {80, 60, 1, 255},
	"deep":   {40, 30, 1, 65535},
	"dot":    {1, 1, 1, 255},
}

type jpxVector struct {
	name, src string
	lossless  bool
	args      string
}

var jpxVectors = []jpxVector{
	{"ll_grey.j2k", "grey", true, "-n 5"},
	{"ll_colour.j2k", "colour", true, "-n 5"},
	{"ll_colour.jp2", "colour", true, "-n 5"},
	{"cut_short.j2k", "colour", false, "-n 5 -r 2"},
	{"lossy_grey.j2k", "grey", false, "-n 5 -r 2 -I"},
	{"lossy_colour.j2k", "colour", false, "-n 5 -r 3 -I"},
	{"tiles.j2k", "colour", true, "-n 4 -t 32,24"},
	{"tiles_lossy.j2k", "colour", false, "-n 4 -t 20,30 -r 1.5 -I"},
	{"precincts.j2k", "colour", true, "-n 5 -c [32,32],[16,16],[8,8]"},
	{"order_LRCP.j2k", "colour", true, "-n 4 -p LRCP -r 20,8,1 -c [32,32],[16,16] -t 40,40"},
	{"order_RLCP.j2k", "colour", true, "-n 4 -p RLCP -r 20,8,1 -c [32,32],[16,16] -t 40,40"},
	{"order_RPCL.j2k", "colour", true, "-n 4 -p RPCL -r 20,8,1 -c [32,32],[16,16] -t 40,40"},
	{"order_PCRL.j2k", "colour", true, "-n 4 -p PCRL -r 20,8,1 -c [32,32],[16,16] -t 40,40"},
	{"order_CPRL.j2k", "colour", true, "-n 4 -p CPRL -r 20,8,1 -c [32,32],[16,16] -t 40,40"},
	{"layers_lossy.j2k", "colour", false, "-n 5 -r 12,6,3 -I"},
	{"blocks_tall.j2k", "colour", true, "-n 5 -b 4,64"},
	{"style_bypass.j2k", "blocks", true, "-n 4 -b 16,16 -M 1"},
	{"style_reset.j2k", "blocks", true, "-n 4 -b 16,16 -M 2"},
	{"style_restart.j2k", "blocks", true, "-n 4 -b 16,16 -M 4"},
	{"style_causal.j2k", "blocks", true, "-n 4 -b 16,16 -M 8"},
	{"style_predictable.j2k", "blocks", true, "-n 4 -b 16,16 -M 16"},
	{"style_segmark.j2k", "blocks", true, "-n 4 -b 16,16 -M 32"},
	{"style_all.j2k", "blocks", true, "-n 4 -b 16,16 -M 63"},
	{"style_bypass_lossy.j2k", "blocks", false, "-n 4 -b 16,16 -M 1 -r 2 -I"},
	{"levels_none.j2k", "colour", true, "-n 1"},
	{"levels_six.j2k", "blocks", true, "-n 6"},
	{"offset.j2k", "colour", true, "-n 4 -d 5,7 -t 32,32 -T 3,2"},
	{"sop_eph.j2k", "colour", true, "-n 5 -SOP -EPH -r 20,5,1"},
	{"deep.j2k", "deep", true, "-n 4"},
	{"deep_lossy.j2k", "deep", false, "-n 4 -r 2 -I"},
	{"dot.j2k", "dot", true, "-n 1"},
	{"region.j2k", "colour", true, "-n 5 -ROI c=0,U=12"},
	{"stretches.j2k", "colour", true, "-n 5 -t 40,40 -r 30,10,1 " +
		"-POC T0=0,0,1,3,3,RLCP -POC T0=0,0,3,5,3,CPRL " +
		"-POC T1=0,0,2,5,1,LRCP -POC T1=0,1,3,5,3,RPCL -POC T1=0,0,3,5,3,PCRL"},
}

func jpxVectorBytes(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "jpx", name))
	if err != nil {
		t.Fatalf("%v (GOPDF_JPX_REGEN=1 writes the test pictures)", err)
	}
	return data
}

// jpxWritePNM draws a source picture as the PGM or PPM OpenJPEG reads.
func jpxWritePNM(t *testing.T, path string, s jpxSource) {
	t.Helper()
	var b bytes.Buffer
	magic := "P5"
	if s.comps == 3 {
		magic = "P6"
	}
	fmt.Fprintf(&b, "%s\n%d %d\n%d\n", magic, s.w, s.h, s.top)
	for y := 0; y < s.h; y++ {
		for x := 0; x < s.w; x++ {
			for c := 0; c < s.comps; c++ {
				v := jpxPattern(x, y, c, s.top)
				if s.top > 255 {
					b.WriteByte(byte(v >> 8))
				}
				b.WriteByte(byte(v))
			}
		}
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// jpxReadPNM reads what OpenJPEG decodes to.
func jpxReadPNM(t *testing.T, path string) (w, h, comps int, samples []int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pos := 0
	token := func() string {
		for {
			for pos < len(b) && b[pos] <= ' ' {
				pos++
			}
			if pos < len(b) && b[pos] == '#' {
				for pos < len(b) && b[pos] != '\n' {
					pos++
				}
				continue
			}
			break
		}
		start := pos
		for pos < len(b) && b[pos] > ' ' {
			pos++
		}
		return string(b[start:pos])
	}
	magic := token()
	var top int
	fmt.Sscan(token(), &w)
	fmt.Sscan(token(), &h)
	fmt.Sscan(token(), &top)
	pos++
	comps = 1
	if magic == "P6" {
		comps = 3
	}
	for i := 0; i < w*h*comps; i++ {
		if top > 255 {
			samples = append(samples, int(b[pos])<<8|int(b[pos+1]))
			pos += 2
		} else {
			samples = append(samples, int(b[pos]))
			pos++
		}
	}
	return
}

// TestJPXRegenerate writes the test pictures. It is not part of a
// normal run: the pictures are checked in so that the suite does not
// need the encoder that made them.
func TestJPXRegenerate(t *testing.T) {
	if os.Getenv("GOPDF_JPX_REGEN") == "" {
		t.Skip("set GOPDF_JPX_REGEN=1 to write the test pictures again")
	}
	tmp := t.TempDir()
	out := filepath.Join("testdata", "jpx")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, s := range jpxSources {
		ext := ".pgm"
		if s.comps == 3 {
			ext = ".ppm"
		}
		jpxWritePNM(t, filepath.Join(tmp, name+ext), s)
	}
	for _, v := range jpxVectors {
		ext := ".pgm"
		if jpxSources[v.src].comps == 3 {
			ext = ".ppm"
		}
		args := append([]string{"-i", filepath.Join(tmp, v.src+ext),
			"-o", filepath.Join(out, v.name)}, strings.Fields(v.args)...)
		if msg, err := exec.Command("opj_compress", args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", v.name, err, msg)
		}
	}
	// What a PGM or PPM cannot say, OpenJPEG makes from raw planes:
	// components sampled at different rates (the first at every
	// position, the other two at every second one each way), four
	// components, and samples with a sign.
	for _, v := range []struct {
		name, format string
		steps        []int
	}{
		{"subsampled.j2k", "3,8,u@1x1:2x2:2x2", []int{1, 2, 2}},
		{"four.j2k", "4,8,u", []int{1, 1, 1, 1}},
		{"signed.j2k", "1,8,s", []int{1}},
	} {
		var raw bytes.Buffer
		for c, step := range v.steps {
			for y := 0; y < (jpxSubH+step-1)/step; y++ {
				for x := 0; x < (jpxSubW+step-1)/step; x++ {
					raw.WriteByte(byte(jpxPattern(x, y, c, 255)))
				}
			}
		}
		rawPath := filepath.Join(tmp, v.name+".raw")
		if err := os.WriteFile(rawPath, raw.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		args := []string{"-i", rawPath, "-o", filepath.Join(out, v.name), "-n", "4",
			"-F", fmt.Sprintf("%d,%d,%s", jpxSubW, jpxSubH, v.format)}
		if msg, err := exec.Command("opj_compress", args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", v.name, err, msg)
		}
	}
}

const jpxSubW, jpxSubH = 52, 40

// TestJPXDecodesWhatOpenJPEGWrote is the decoder against the pattern.
func TestJPXDecodesWhatOpenJPEGWrote(t *testing.T) {
	for _, v := range jpxVectors {
		t.Run(v.name, func(t *testing.T) {
			s := jpxSources[v.src]
			img, err := decodeJPX(jpxVectorBytes(t, v.name))
			if err != nil {
				t.Fatal(err)
			}
			if img.width != s.w || img.height != s.h || len(img.planes) != s.comps {
				t.Fatalf("decoded %dx%d in %d components, want %dx%d in %d",
					img.width, img.height, len(img.planes), s.w, s.h, s.comps)
			}
			var sum float64
			wrong := 0
			for c := 0; c < s.comps; c++ {
				for y := 0; y < s.h; y++ {
					for x := 0; x < s.w; x++ {
						d := float64(int(img.planes[c][y*s.w+x]) - jpxPattern(x, y, c, s.top))
						if d != 0 {
							wrong++
						}
						sum += d * d
					}
				}
			}
			if v.lossless {
				if wrong != 0 {
					t.Errorf("%d samples differ from the picture it was made from", wrong)
				}
				return
			}
			// A lossy stream is judged by how far off it is overall. The
			// pattern is hard on a wavelet, so the floor is not high; a
			// decoder that is wrong is not a few decibels out but tens.
			mse := sum / float64(s.w*s.h*s.comps)
			psnr := 10 * math.Log10(float64(s.top)*float64(s.top)/mse)
			t.Logf("PSNR %.1f dB", psnr)
			if psnr < 26 {
				t.Errorf("PSNR %.1f dB against the picture it was made from", psnr)
			}
		})
	}
}

// TestJPXSubsampledComponents: a component stored at half the rate is
// brought up to the picture's size by repeating its samples.
func TestJPXSubsampledComponents(t *testing.T) {
	img, err := decodeJPX(jpxVectorBytes(t, "subsampled.j2k"))
	if err != nil {
		t.Fatal(err)
	}
	if img.width != jpxSubW || img.height != jpxSubH || len(img.planes) != 3 {
		t.Fatalf("decoded %dx%d in %d components", img.width, img.height, len(img.planes))
	}
	for c, step := range []int{1, 2, 2} {
		for y := 0; y < jpxSubH; y++ {
			for x := 0; x < jpxSubW; x++ {
				if got, want := int(img.planes[c][y*jpxSubW+x]), jpxPattern(x/step, y/step, c, 255); got != want {
					t.Fatalf("component %d at %d,%d is %d, want %d", c, x, y, got, want)
				}
			}
		}
	}
}

// TestJPXAgainstOpenJPEG puts every test stream through OpenJPEG's
// decoder and this one. Lossless streams must agree to the sample; lossy
// ones within what two sets of floating-point arithmetic differ by.
func TestJPXAgainstOpenJPEG(t *testing.T) {
	if _, err := exec.LookPath("opj_decompress"); err != nil {
		t.Skip("opj_decompress is not installed")
	}
	tmp := t.TempDir()
	for _, v := range jpxVectors {
		t.Run(v.name, func(t *testing.T) {
			s := jpxSources[v.src]
			ext := ".pgm"
			if s.comps == 3 {
				ext = ".ppm"
			}
			ref := filepath.Join(tmp, v.name+ext)
			if msg, err := exec.Command("opj_decompress", "-i",
				filepath.Join("testdata", "jpx", v.name), "-o", ref).CombinedOutput(); err != nil {
				t.Fatalf("opj_decompress: %v\n%s", err, msg)
			}
			w, h, comps, want := jpxReadPNM(t, ref)
			img, err := decodeJPX(jpxVectorBytes(t, v.name))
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

// --- packet headers kept apart from their packets ---

// jpxRepack rewrites a codestream so that its packet headers stand
// apart from the packets: in each tile-part's own header (PPT), or all
// in the main header (PPM). No encoder to hand writes streams that way,
// so the test makes them from ones that are not — which also means the
// result can be handed to OpenJPEG to confirm it is a stream at all.
func jpxRepack(t *testing.T, cs []byte, inMain bool) []byte {
	t.Helper()
	type span struct{ head, body, end int }
	spans := map[int][]span{}
	d := &jpxDecoder{tiles: map[int]*jpxTile{}, budget: jpxMaxPartBytes, packetSteps: jpxMaxPacketSteps}
	d.onPacket = func(tile, head, body, end int) {
		spans[tile] = append(spans[tile], span{head, body, end})
	}
	if err := d.parse(cs); err != nil {
		t.Fatal(err)
	}
	if _, err := d.decode(&jpxImage{alpha: -1}); err != nil {
		t.Fatal(err)
	}

	// Walk the tile-parts as they lie in the stream.
	first := bytes.Index(cs, []byte{0xFF, 0x90})
	var parts, packed bytes.Buffer
	for pos := first; pos+12 <= len(cs) && binary.BigEndian.Uint16(cs[pos:]) == jpxSOT; {
		tile := int(binary.BigEndian.Uint16(cs[pos+4:]))
		length := int(binary.BigEndian.Uint32(cs[pos+6:]))
		if cs[pos+10] != 0 {
			t.Fatal("the test stream has a tile in more than one part")
		}
		sod := pos + 12
		for binary.BigEndian.Uint16(cs[sod:]) != jpxSOD {
			sod += 2 + int(binary.BigEndian.Uint16(cs[sod+2:]))
		}
		data := cs[sod+2 : pos+length]
		var heads, bodies []byte
		at := 0
		for _, s := range spans[tile] {
			bodies = append(bodies, data[at:s.head]...) // a start-of-packet marker, if any
			heads = append(heads, data[s.head:s.body]...)
			bodies = append(bodies, data[s.body:s.end]...)
			at = s.end
		}
		header := append([]byte(nil), cs[pos+12:sod]...)
		if inMain {
			binary.Write(&packed, binary.BigEndian, uint32(len(heads)))
			packed.Write(heads)
		} else {
			header = append(header, 0xFF, 0x61)
			header = binary.BigEndian.AppendUint16(header, uint16(len(heads)+3))
			header = append(header, 0)
			header = append(header, heads...)
		}
		sot := append([]byte(nil), cs[pos:pos+12]...)
		binary.BigEndian.PutUint32(sot[6:], uint32(12+len(header)+2+len(bodies)))
		parts.Write(sot)
		parts.Write(header)
		parts.Write([]byte{0xFF, 0x93})
		parts.Write(bodies)
		pos += length
	}
	out := append([]byte(nil), cs[:first]...)
	if inMain {
		if packed.Len()+3 > 65535 {
			t.Fatal("the packed headers do not fit one segment")
		}
		out = append(out, 0xFF, 0x60)
		out = binary.BigEndian.AppendUint16(out, uint16(packed.Len()+3))
		out = append(out, 0)
		out = append(out, packed.Bytes()...)
	}
	out = append(out, parts.Bytes()...)
	return append(out, 0xFF, 0xD9)
}

// TestJPXPackedPacketHeaders: a stream that keeps its packet headers
// apart decodes to what it decoded to before they were moved.
func TestJPXPackedPacketHeaders(t *testing.T) {
	_, haveRef := exec.LookPath("opj_decompress")
	for _, name := range []string{"ll_colour.j2k", "tiles.j2k", "sop_eph.j2k",
		"layers_lossy.j2k", "order_PCRL.j2k", "style_all.j2k"} {
		plain, err := decodeJPX(jpxVectorBytes(t, name))
		if err != nil {
			t.Fatal(err)
		}
		for _, inMain := range []bool{false, true} {
			kind := "PPT"
			if inMain {
				kind = "PPM"
			}
			t.Run(name+"/"+kind, func(t *testing.T) {
				moved := jpxRepack(t, jpxVectorBytes(t, name), inMain)
				marker := []byte{0xFF, 0x61}
				if inMain {
					marker = []byte{0xFF, 0x60}
				}
				if !bytes.Contains(moved, marker) {
					t.Fatal("the rewritten stream has no packed headers in it")
				}
				got, err := decodeJPX(moved)
				if err != nil {
					t.Fatal(err)
				}
				for c := range plain.planes {
					for i := range plain.planes[c] {
						if got.planes[c][i] != plain.planes[c][i] {
							t.Fatalf("component %d sample %d changed when the headers moved", c, i)
						}
					}
				}
				// And the rewritten stream is one OpenJPEG reads the same
				// way, or the test proved only that two mistakes agree.
				if haveRef != nil {
					return
				}
				dir := t.TempDir()
				in := filepath.Join(dir, "moved.j2k")
				ref := filepath.Join(dir, "moved.ppm")
				if len(plain.planes) == 1 {
					ref = filepath.Join(dir, "moved.pgm")
				}
				if err := os.WriteFile(in, moved, 0o644); err != nil {
					t.Fatal(err)
				}
				if msg, err := exec.Command("opj_decompress", "-i", in, "-o", ref).CombinedOutput(); err != nil {
					t.Fatalf("OpenJPEG does not read the rewritten stream: %v\n%s", err, msg)
				}
				_, _, comps, want := jpxReadPNM(t, ref)
				for i := range got.planes[0] {
					for c := 0; c < comps; c++ {
						if d := int(got.planes[c][i]) - want[i*comps+c]; d < -1 || d > 1 {
							t.Fatalf("component %d sample %d is %d, OpenJPEG has %d",
								c, i, got.planes[c][i], want[i*comps+c])
						}
					}
				}
			})
		}
	}
}

// --- hostile and broken streams ---

// jpxSweepStep spaces out the places a sweep tries. Every byte of every
// stream is tens of thousands of decodes, which is a minute and a half;
// GOPDF_JPX_SOAK=1 asks for that, and an ordinary run takes a couple of
// hundred places in each stream, stepping by a number that shares no
// factor with the lengths of the segments it walks over.
func jpxSweepStep(n int) int {
	if os.Getenv("GOPDF_JPX_SOAK") != "" {
		return 1
	}
	return n/211 | 1
}

// TestJPXCutShort: a stream that stops early decodes as far as it goes,
// wherever it stops. Every prefix of several streams is tried; none may
// panic, and each either reports an error or returns a picture of the
// size the header promised.
func TestJPXCutShort(t *testing.T) {
	for _, name := range []string{"ll_grey.j2k", "tiles_lossy.j2k", "style_all.j2k",
		"sop_eph.j2k", "stretches.j2k", "ll_colour.jp2"} {
		data := jpxVectorBytes(t, name)
		for n := 0; n < len(data); n += jpxSweepStep(len(data)) {
			img, err := decodeJPX(data[:n])
			if err != nil {
				continue
			}
			if img.width <= 0 || img.height <= 0 || len(img.planes) == 0 ||
				len(img.planes[0]) != img.width*img.height {
				t.Fatalf("%s cut at %d: a picture that is not the size it says", name, n)
			}
		}
	}
}

// TestJPXDamaged: a byte changed anywhere must not panic or hang.
func TestJPXDamaged(t *testing.T) {
	for _, name := range []string{"ll_colour.j2k", "style_all.j2k", "precincts.j2k"} {
		data := jpxVectorBytes(t, name)
		for i := 0; i < len(data); i += jpxSweepStep(len(data)) {
			for _, v := range []byte{0x00, 0xFF, data[i] ^ 0x80} {
				damaged := append([]byte(nil), data...)
				damaged[i] = v
				decodeJPX(damaged)
			}
		}
	}
}

// TestJPXRefusesWhatItWouldHaveToTakeOnTrust: the sizes in a header are
// somebody else's numbers. Ones that would be allocated or looped over
// at face value are refused before they are.
func TestJPXRefusesWhatItWouldHaveToTakeOnTrust(t *testing.T) {
	good := jpxVectorBytes(t, "ll_grey.j2k")
	siz := bytes.Index(good, []byte{0xFF, 0x51}) + 4
	set := func(off int, v uint32) []byte {
		b := append([]byte(nil), good...)
		binary.BigEndian.PutUint32(b[siz+off:], v)
		return b
	}
	for name, data := range map[string][]byte{
		"a picture a million samples wide": set(2, 1<<20),
		"a picture a million samples high": set(6, 1<<20),
		"an origin past the picture":       set(10, 1<<30),
		"a tile of no width":               set(18, 0),
		"not a codestream":                 []byte("not a JPEG 2000 file at all"),
		"nothing":                          nil,
		"a start marker and nothing else":  {0xFF, 0x4F},
		"a file of boxes with no codestream": append([]byte{0, 0, 0, 12, 'j', 'P', ' ', ' ', 13, 10, 0x87, 10},
			0, 0, 0, 8, 'j', 'p', '2', 'h'),
	} {
		if _, err := decodeJPX(data); err == nil {
			t.Errorf("%s was decoded", name)
		}
	}
}

// TestJPXFewBytesManySamples: a stream of a hundred-odd bytes may
// declare a picture of tens of millions of samples and send nothing for
// it, which is a legitimate blank page and also the cheapest way to make
// a decoder work. It is decoded as the blank it is, without transforming
// zeros to find out that they are zeros.
func TestJPXFewBytesManySamples(t *testing.T) {
	good := jpxVectorBytes(t, "ll_grey.j2k")
	b := append([]byte(nil), good[:bytes.Index(good, []byte{0xFF, 0x90})]...)
	siz := bytes.Index(b, []byte{0xFF, 0x51}) + 4
	for _, off := range []int{2, 6, 18, 22} { // the picture and its one tile
		binary.BigEndian.PutUint32(b[siz+off:], 6000)
	}
	// One tile-part with no packets in it, and the end of the stream.
	b = append(b, 0xFF, 0x90, 0, 10, 0, 0, 0, 0, 0, 14, 0, 1, 0xFF, 0x93, 0xFF, 0xD9)

	start := time.Now()
	img, err := decodeJPX(b)
	if err != nil {
		t.Fatal(err)
	}
	if img.width != 6000 || img.height != 6000 {
		t.Fatalf("decoded %dx%d", img.width, img.height)
	}
	// Nothing sent is the middle of the range everywhere.
	for _, i := range []int{0, 6000*3000 + 17, 6000*6000 - 1} {
		if img.planes[0][i] != 128 {
			t.Fatalf("sample %d is %d, want the mid-grey of nothing sent", i, img.planes[0][i])
		}
	}
	// The clock only catches work that should not have been done at all:
	// transforming thirty-six million zeros takes many times this.
	if d := time.Since(start); d > 20*time.Second*raceSlowdown {
		t.Errorf("%d bytes took %v to decode", len(b), d)
	}
}

// --- in a document ---

// jpxInPDF puts a JPEG 2000 file on a page as an image.
func jpxInPDF(t *testing.T, data []byte, w, h int, extra Dict) []byte {
	t.Helper()
	doc := New()
	doc.Compress = false
	doc.AddPage()
	r := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r)
	dict := Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"Width": w, "Height": h, "Filter": Name("JPXDecode"),
	}
	for k, v := range extra {
		dict[k] = v
	}
	img := u.AddObject(NewStream(dict, data))
	res, _ := r.InheritedPageValue(0, "Resources").(Dict)
	merged := res.Clone()
	if merged == nil {
		merged = Dict{}
	}
	merged["XObject"] = Dict{"Im0": img}
	if err := u.SetPageEntry(0, "Resources", merged); err != nil {
		t.Fatal(err)
	}
	page, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	page.op("q 212 0 0 164 100 500 cm /Im0 Do Q")
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func jpxOnlyImage(t *testing.T, pdf []byte) ImageRef {
	t.Helper()
	imgs, err := NewReaderOrFail(t, pdf).PageImages(0)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("%d images (%v)", len(imgs), err)
	}
	return imgs[0]
}

// TestJPXImageInADocument: the image path a caller touches. With no
// colour space in the dictionary the file's own account is used; with
// one, the dictionary's is.
func TestJPXImageInADocument(t *testing.T) {
	s := jpxSources["colour"]
	for _, c := range []struct {
		name, file string
		extra      Dict
	}{
		{"the file's own colour", "ll_colour.jp2", nil},
		{"a bare codestream", "ll_colour.j2k", nil},
		{"the dictionary's colour", "ll_colour.jp2", Dict{"ColorSpace": Name("DeviceRGB")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, err := jpxOnlyImage(t, jpxInPDF(t, jpxVectorBytes(t, c.file), s.w, s.h, c.extra)).Decode()
			if err != nil {
				t.Fatal(err)
			}
			if m.Bounds().Dx() != s.w || m.Bounds().Dy() != s.h {
				t.Fatalf("decoded %v", m.Bounds())
			}
			for y := 0; y < s.h; y++ {
				for x := 0; x < s.w; x++ {
					r, g, b, _ := m.At(x, y).RGBA()
					want := [3]int{jpxPattern(x, y, 0, 255), jpxPattern(x, y, 1, 255), jpxPattern(x, y, 2, 255)}
					if got := [3]int{int(r >> 8), int(g >> 8), int(b >> 8)}; got != want {
						t.Fatalf("pixel %d,%d is %v, want %v", x, y, got, want)
					}
				}
			}
		})
	}
}

// TestJPXImageGreyAndDecode: a one-component file is grey, and a Decode
// array turns it over as it would any other image.
func TestJPXImageGreyAndDecode(t *testing.T) {
	s := jpxSources["grey"]
	data := jpxVectorBytes(t, "ll_grey.j2k")
	plain, err := jpxOnlyImage(t, jpxInPDF(t, data, s.w, s.h, nil)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	turned, err := jpxOnlyImage(t, jpxInPDF(t, data, s.w, s.h, Dict{
		"ColorSpace": Name("DeviceGray"), "Decode": Array{1.0, 0.0},
	})).Decode()
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range [][2]int{{0, 0}, {17, 9}, {60, 46}} {
		want := jpxPattern(at[0], at[1], 0, 255)
		if r, _, _, _ := plain.At(at[0], at[1]).RGBA(); int(r>>8) != want {
			t.Errorf("pixel %v is %d, want %d", at, r>>8, want)
		}
		// A level either way: the Decode array is applied in fractions.
		if r, _, _, _ := turned.At(at[0], at[1]).RGBA(); int(r>>8) < 254-want || int(r>>8) > 256-want {
			t.Errorf("turned pixel %v is %d, want %d", at, r>>8, 255-want)
		}
	}
}

// TestJPXImageDrawnOnThePage: the renderer draws it. The check is that
// the picture's own colours arrive in the place the page puts it.
func TestJPXImageDrawnOnThePage(t *testing.T) {
	s := jpxSources["colour"]
	pdf := jpxInPDF(t, jpxVectorBytes(t, "ll_colour.jp2"), s.w, s.h, nil)
	page, err := NewReaderOrFail(t, pdf).RenderPage(0, RenderOpts{
		DPI: 72, IncludeRasterImages: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The image is 212 by 164 points with its corner at 100,500, so one
	// of its samples is four points square. The middle of a sample is
	// well inside it at this scale.
	height := page.Bounds().Dy()
	for _, at := range [][2]int{{3, 3}, {26, 20}, {50, 38}} {
		px := 100 + at[0]*4 + 2
		py := height - 500 - 164 + at[1]*4 + 2
		r, g, b, _ := page.At(px, py).RGBA()
		want := [3]int{jpxPattern(at[0], at[1], 0, 255), jpxPattern(at[0], at[1], 1, 255), jpxPattern(at[0], at[1], 2, 255)}
		got := [3]int{int(r >> 8), int(g >> 8), int(b >> 8)}
		for c := range got {
			if d := got[c] - want[c]; d < -6 || d > 6 {
				t.Errorf("sample %v drawn as %v, want %v", at, got, want)
				break
			}
		}
	}
}

// TestJPXImageDeclaredSmaller: a file that holds more than the image
// dictionary declares is cut to what is declared, as every other kind
// of image is — the rest is on no page.
func TestJPXImageDeclaredSmaller(t *testing.T) {
	s := jpxSources["colour"]
	ref := jpxOnlyImage(t, jpxInPDF(t, jpxVectorBytes(t, "ll_colour.j2k"), s.w-10, s.h-8, nil))
	if !ref.HoldsUnshownPixels() {
		t.Error("the file's extra pixels were not noticed")
	}
	m, err := ref.Decode()
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Bounds().Size(); got != image.Pt(s.w-10, s.h-8) {
		t.Errorf("decoded %v, want the declared %dx%d", got, s.w-10, s.h-8)
	}
}

// TestJPXImageRedacted: an area over a JPEG 2000 picture takes that
// part of it out and leaves the rest. Before the format was decoded the
// only safe thing was to remove the whole picture.
func TestJPXImageRedacted(t *testing.T) {
	s := jpxSources["colour"]
	pdf := jpxInPDF(t, jpxVectorBytes(t, "ll_colour.jp2"), s.w, s.h, nil)
	rd := Redact(NewReaderOrFail(t, pdf))
	// The picture is drawn 212 by 164 points with its lower-left corner
	// at 100,500; this is its left half, measured from the top of an A4
	// page as areas are.
	rd.Area(0, 100, 842-500-164, 106, 164)
	var out bytes.Buffer
	if _, err := rd.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	// The original file is no longer in the document, in any form.
	if bytes.Contains(out.Bytes(), []byte("JPXDecode")) {
		t.Error("the scrubbed picture is still stored as the JPEG 2000 file")
	}
	ref := jpxOnlyImage(t, out.Bytes())
	m, err := ref.Decode()
	if err != nil {
		t.Fatal(err)
	}
	if m.Bounds().Dx() != s.w || m.Bounds().Dy() != s.h {
		t.Fatalf("the scrubbed picture is %v", m.Bounds())
	}
	rgb := func(x, y int) [3]int {
		r, g, b, _ := m.At(x, y).RGBA()
		return [3]int{int(r >> 8), int(g >> 8), int(b >> 8)}
	}
	// Well inside the area, nothing of the picture is left: every sample
	// there is one colour, and it is not the picture's.
	fill := rgb(5, 5)
	for _, at := range [][2]int{{2, 2}, {12, 30}, {22, 38}} {
		if got := rgb(at[0], at[1]); got != fill {
			t.Errorf("sample %v under the area is %v, not the fill %v", at, got, fill)
		}
	}
	// Well outside it, the picture is as it was.
	for _, at := range [][2]int{{30, 2}, {40, 20}, {52, 40}} {
		want := [3]int{jpxPattern(at[0], at[1], 0, 255), jpxPattern(at[0], at[1], 1, 255), jpxPattern(at[0], at[1], 2, 255)}
		if got := rgb(at[0], at[1]); got != want {
			t.Errorf("sample %v outside the area is %v, want %v", at, got, want)
		}
	}
}

// --- what the components mean ---

// jpxBox makes one box of a JPEG 2000 file.
func jpxBox(kind string, body ...[]byte) []byte {
	payload := bytes.Join(body, nil)
	out := binary.BigEndian.AppendUint32(nil, uint32(8+len(payload)))
	return append(append(out, kind...), payload...)
}

// jpxFile wraps a codestream in the file format, with whatever boxes
// the header is to carry. The test streams are mostly bare codestreams,
// and what a file says about colour is said in its boxes.
func jpxFile(cs []byte, header ...[]byte) []byte {
	return bytes.Join([][]byte{
		jpxBox("jP  ", []byte{0x0D, 0x0A, 0x87, 0x0A}),
		jpxBox("ftyp", []byte("jp2 \x00\x00\x00\x00jp2 ")),
		jpxBox("jp2h", header...),
		jpxBox("jp2c", cs),
	}, nil)
}

// jpxColr is a colour specification box naming a colour space by number.
func jpxColr(space uint32) []byte {
	return jpxBox("colr", []byte{1, 0, 0}, binary.BigEndian.AppendUint32(nil, space))
}

func jpxDecodeInPDF(t *testing.T, data []byte, w, h int, extra Dict) image.Image {
	t.Helper()
	m, err := jpxOnlyImage(t, jpxInPDF(t, data, w, h, extra)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func jpxRGBA(m image.Image, x, y int) [4]int {
	r, g, b, a := m.At(x, y).RGBA()
	if a == 0 {
		return [4]int{}
	}
	// Undo the premultiplication At applies, to compare colours as stored.
	return [4]int{int(r * 0xFF / a), int(g * 0xFF / a), int(b * 0xFF / a), int(a >> 8)}
}

var jpxProbe = [][2]int{{0, 0}, {13, 7}, {31, 22}, {51, 39}}

// TestJPXFourComponents: four components with nothing said, or with the
// file or the dictionary saying CMYK, are four inks.
func TestJPXFourComponents(t *testing.T) {
	cs := jpxVectorBytes(t, "four.j2k")
	for name, m := range map[string]image.Image{
		"nothing said":   jpxDecodeInPDF(t, cs, jpxSubW, jpxSubH, nil),
		"the file's":     jpxDecodeInPDF(t, jpxFile(cs, jpxColr(12)), jpxSubW, jpxSubH, nil),
		"the dictionary": jpxDecodeInPDF(t, cs, jpxSubW, jpxSubH, Dict{"ColorSpace": Name("DeviceCMYK")}),
	} {
		for _, at := range jpxProbe {
			var ink [4]int
			for c := range ink {
				ink[c] = jpxPattern(at[0], at[1], c, 255)
			}
			got := jpxRGBA(m, at[0], at[1])
			for c := 0; c < 3; c++ {
				want := (255 - ink[c]) * (255 - ink[3]) / 255
				if d := got[c] - want; d < -2 || d > 2 {
					t.Errorf("%s: pixel %v is %v, want about %d in channel %d", name, at, got, want, c)
				}
			}
		}
	}
}

// TestJPXOpacityInTheFile: a fourth component the file marks as opacity
// is used as such where the image says to, and not otherwise.
func TestJPXOpacityInTheFile(t *testing.T) {
	cdef := jpxBox("cdef", []byte{0, 4,
		0, 0, 0, 0, 0, 1, // component 0 is colour, for channel 1
		0, 1, 0, 0, 0, 2,
		0, 2, 0, 0, 0, 3,
		0, 3, 0, 1, 0, 0, // component 3 is opacity, for the whole picture
	})
	file := jpxFile(jpxVectorBytes(t, "four.j2k"), jpxColr(16), cdef)
	used := jpxDecodeInPDF(t, file, jpxSubW, jpxSubH, Dict{"SMaskInData": 1})
	unused := jpxDecodeInPDF(t, file, jpxSubW, jpxSubH, nil)
	for _, at := range jpxProbe {
		want := [4]int{jpxPattern(at[0], at[1], 0, 255), jpxPattern(at[0], at[1], 1, 255),
			jpxPattern(at[0], at[1], 2, 255), jpxPattern(at[0], at[1], 3, 255)}
		got := jpxRGBA(used, at[0], at[1])
		if got[3] != want[3] {
			t.Errorf("pixel %v has opacity %d, want %d", at, got[3], want[3])
		}
		for c := 0; c < 3 && want[3] > 8; c++ {
			if d := got[c] - want[c]; d < -3 || d > 3 {
				t.Errorf("pixel %v is %v, want %v", at, got, want)
				break
			}
		}
		if plain := jpxRGBA(unused, at[0], at[1]); plain != [4]int{want[0], want[1], want[2], 255} {
			t.Errorf("pixel %v without SMaskInData is %v, want %v opaque", at, plain, want[:3])
		}
	}
}

// TestJPXLumaAndColourDifferences: a file that says its components are
// luma and two colour differences is turned to red, green and blue.
func TestJPXLumaAndColourDifferences(t *testing.T) {
	s := jpxSources["colour"]
	m := jpxDecodeInPDF(t, jpxFile(jpxVectorBytes(t, "ll_colour.j2k"), jpxColr(18)), s.w, s.h, nil)
	for _, at := range jpxProbe {
		if at[0] >= s.w || at[1] >= s.h {
			continue
		}
		y := float64(jpxPattern(at[0], at[1], 0, 255))
		cb := float64(jpxPattern(at[0], at[1], 1, 255)) - 128
		cr := float64(jpxPattern(at[0], at[1], 2, 255)) - 128
		want := [3]float64{y + 1.402*cr, y - 0.344136*cb - 0.714136*cr, y + 1.772*cb}
		got := jpxRGBA(m, at[0], at[1])
		for c := range want {
			w := math.Max(0, math.Min(255, want[c]))
			if d := float64(got[c]) - w; d < -1.5 || d > 1.5 {
				t.Errorf("pixel %v channel %d is %d, want %.0f", at, c, got[c], w)
			}
		}
	}
}

// TestJPXPalette: one component of indices, with the colours they stand
// for in the file's own palette or in the dictionary's.
func TestJPXPalette(t *testing.T) {
	s := jpxSources["grey"]
	cs := jpxVectorBytes(t, "ll_grey.j2k")
	colour := func(i int) [3]int { return [3]int{i, 255 - i, (i * 7) & 255} }
	var table, flat []byte
	for i := 0; i < 256; i++ {
		c := colour(i)
		table = append(table, byte(c[0]), byte(c[1]), byte(c[2]))
	}
	flat = table
	pclr := jpxBox("pclr", []byte{1, 0, 3, 7, 7, 7}, table)
	cmap := jpxBox("cmap", []byte{0, 0, 1, 0, 0, 0, 1, 1, 0, 0, 1, 2})
	for name, m := range map[string]image.Image{
		"the file's palette": jpxDecodeInPDF(t, jpxFile(cs, jpxColr(16), pclr, cmap), s.w, s.h, nil),
		"the dictionary's": jpxDecodeInPDF(t, cs, s.w, s.h, Dict{
			"ColorSpace": Array{Name("Indexed"), Name("DeviceRGB"), 255, String(flat)},
		}),
	} {
		for _, at := range jpxProbe {
			if at[0] >= s.w || at[1] >= s.h {
				continue
			}
			want := colour(jpxPattern(at[0], at[1], 0, 255))
			if got := jpxRGBA(m, at[0], at[1]); [3]int{got[0], got[1], got[2]} != want {
				t.Errorf("%s: pixel %v is %v, want %v", name, at, got, want)
			}
		}
	}
}

// TestJPXSignedSamples: samples stored with a sign run from below zero,
// and come out on the same scale as any other.
func TestJPXSignedSamples(t *testing.T) {
	img, err := decodeJPX(jpxVectorBytes(t, "signed.j2k"))
	if err != nil {
		t.Fatal(err)
	}
	if !img.signed[0] {
		t.Fatal("the test stream's samples are not signed")
	}
	m := jpxDecodeInPDF(t, jpxVectorBytes(t, "signed.j2k"), jpxSubW, jpxSubH, nil)
	for _, at := range jpxProbe {
		// The byte the pattern gives, read as a signed number.
		stored := int(int8(jpxPattern(at[0], at[1], 0, 255)))
		if got := int(img.planes[0][at[1]*jpxSubW+at[0]]); got != stored {
			t.Errorf("sample %v is %d, want %d", at, got, stored)
		}
		if got := jpxRGBA(m, at[0], at[1])[0]; got != stored+128 {
			t.Errorf("pixel %v is %d, want %d", at, got, stored+128)
		}
	}
}

// TestJPXDictionaryWantsMore: a colour space of more components than the
// file has is an error, not a picture with channels made up.
func TestJPXDictionaryWantsMore(t *testing.T) {
	s := jpxSources["grey"]
	ref := jpxOnlyImage(t, jpxInPDF(t, jpxVectorBytes(t, "ll_grey.j2k"), s.w, s.h,
		Dict{"ColorSpace": Name("DeviceRGB")}))
	if _, err := ref.Decode(); err == nil {
		t.Error("a one-component file was decoded as three")
	}
}
