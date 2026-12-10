package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestBitonalImageDetection(t *testing.T) {
	if isBitonalImage(nil) {
		t.Error("isBitonalImage(nil) = true, want false")
	}
	if isBitonalImage(image.NewNRGBA(image.Rect(0, 0, 0, 0))) {
		t.Error("isBitonalImage(empty) = true, want false")
	}

	// Pure black & white scan with slight scanner near-gray noise within spec
	// (max-min <= 8, lum <= 40 or lum >= 215).
	pure := image.NewNRGBA(image.Rect(0, 0, 100, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			if (x >= 10 && x < 40 && y >= 10 && y < 30) || y == 50 {
				// Near-black, near-gray: max-min = 6 <= 8, lum ~= 32 <= 40.
				pure.SetNRGBA(x, y, color.NRGBA{R: 30, G: 32, B: 36, A: 255})
			} else {
				// Near-white, near-gray: max-min = 6 <= 8, lum ~= 222 >= 215.
				pure.SetNRGBA(x, y, color.NRGBA{R: 225, G: 222, B: 219, A: 255})
			}
		}
	}
	if !isBitonalImage(pure) {
		t.Error("expected near-gray near-black/near-white scan to be bitonal")
	}

	// Exact 98.5% threshold boundary test on 1000 pixels (100x10).
	makeBoundary := func(nonBitonal int) *image.NRGBA {
		im := image.NewNRGBA(image.Rect(0, 0, 100, 10))
		for i := 0; i < 1000; i++ {
			x, y := i%100, i/100
			if i < nonBitonal {
				// Mid-gray (lum=128) fails lum<=40 || lum>=215.
				im.SetNRGBA(x, y, color.NRGBA{R: 128, G: 128, B: 128, A: 255})
			} else {
				im.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
			}
		}
		return im
	}
	if !isBitonalImage(makeBoundary(15)) {
		t.Error("985/1000 (98.5%) bitonal pixels returned false, want true")
	}
	if isBitonalImage(makeBoundary(16)) {
		t.Error("984/1000 (98.4%) bitonal pixels returned true, want false")
	}

	// Chromatic tint with max-min > 8 must NOT be classified as bitonal even if bright.
	tinted := image.NewNRGBA(image.Rect(0, 0, 50, 50))
	for y := 0; y < 50; y++ {
		for x := 0; x < 50; x++ {
			// max-min = 20 > 8.
			tinted.SetNRGBA(x, y, color.NRGBA{R: 255, G: 245, B: 235, A: 255})
		}
	}
	if isBitonalImage(tinted) {
		t.Error("chromatic image with max-min=20 classified as bitonal")
	}
}

// makeAsymmetricBitonalTestImage creates a 153x97 (odd dimensions, not multiples
// of 8) asymmetric black-on-white pattern: a solid black top-left block, a black
// horizontal rule, diagonal strokes, and a large white bottom-right quadrant so
// any polarity inversion or row alignment bug is immediately obvious.
func makeAsymmetricBitonalTestImage() (*image.NRGBA, *image.Gray) {
	const w, h = 153, 97
	nrgba := image.NewNRGBA(image.Rect(0, 0, w, h))
	wantGray := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			black := (x >= 8 && x < 64 && y >= 8 && y < 48) || // solid black top-left rect
				(y >= 62 && y < 66 && x >= 10 && x < 140) || // horizontal bar
				(x >= 90 && x < 140 && y >= 12 && y < 44 && (x+y)%5 < 2) // hatched top-right box
			if black {
				nrgba.SetNRGBA(x, y, color.NRGBA{R: 12, G: 14, B: 10, A: 255})
				wantGray.SetGray(x, y, color.Gray{Y: 0})
			} else {
				nrgba.SetNRGBA(x, y, color.NRGBA{R: 250, G: 252, B: 248, A: 255})
				wantGray.SetGray(x, y, color.Gray{Y: 255})
			}
		}
	}
	return nrgba, wantGray
}

func TestCCITTBitonalRoundTripAndPolarity(t *testing.T) {
	doc := New()
	if _, err := doc.AddImageBitonalCCITT(nil, 128); err == nil {
		t.Error("expected error for nil image")
	}
	if _, err := doc.AddImageBitonalCCITT(image.NewGray(image.Rect(0, 0, 0, 10)), 128); err == nil {
		t.Error("expected error for empty image")
	}

	srcNRGBA, wantGray := makeAsymmetricBitonalTestImage()

	// Also exercise *image.Gray, *image.RGBA (with transparent white compositing),
	// and generic image.Image (*image.Paletted) input paths.
	srcRGBA := image.NewRGBA(image.Rect(0, 0, 153, 97))
	srcPal := image.NewPaletted(image.Rect(0, 0, 153, 97), color.Palette{color.Black, color.White})
	for y := 0; y < 97; y++ {
		for x := 0; x < 153; x++ {
			if wantGray.GrayAt(x, y).Y == 0 {
				srcRGBA.SetRGBA(x, y, color.RGBA{R: 10, G: 10, B: 10, A: 255})
				srcPal.SetColorIndex(x, y, 0)
			} else {
				if x == 150 && y == 90 {
					// Fully transparent pixel must composite to white, not black.
					srcRGBA.SetRGBA(x, y, color.RGBA{R: 0, G: 0, B: 0, A: 0})
				} else {
					srcRGBA.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
				}
				srcPal.SetColorIndex(x, y, 1)
			}
		}
	}

	cases := []struct {
		name      string
		img       image.Image
		threshold uint8
	}{
		{name: "NRGBA_threshold128", img: srcNRGBA, threshold: 128},
		{name: "NRGBA_defaultThreshold0", img: srcNRGBA, threshold: 0},
		{name: "Gray_threshold128", img: wantGray, threshold: 128},
		{name: "RGBA_withAlpha", img: srcRGBA, threshold: 128},
		{name: "Paletted_generic", img: srcPal, threshold: 128},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := New()
			im, err := d.AddImageBitonalCCITT(tc.img, tc.threshold)
			if err != nil {
				t.Fatalf("AddImageBitonalCCITT: %v", err)
			}
			if im.Width() != 153 || im.Height() != 97 {
				t.Fatalf("dimensions = %dx%d, want 153x97", im.Width(), im.Height())
			}
			p := d.AddPageSize(PageSize{W: 153, H: 97})
			p.DrawImage(im, 0, 0, 153, 97)

			var buf bytes.Buffer
			if _, err := d.WriteTo(&buf); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			pdfBytes := buf.Bytes()

			// Verify exact PDF stream dictionary structure.
			r := NewReaderOrFail(t, pdfBytes)
			imgs, err := r.PageImages(0)
			if err != nil || len(imgs) != 1 {
				t.Fatalf("PageImages(0): len=%d err=%v", len(imgs), err)
			}
			stmDict := imgs[0].stream.dict
			if stmDict["ColorSpace"] != Name("DeviceGray") {
				t.Errorf("/ColorSpace = %v, want /DeviceGray", stmDict["ColorSpace"])
			}
			if bpc, ok := toInt(r.resolve(stmDict["BitsPerComponent"])); !ok || bpc != 1 {
				t.Errorf("/BitsPerComponent = %v, want 1", stmDict["BitsPerComponent"])
			}
			if stmDict["Filter"] != Name("CCITTFaxDecode") {
				t.Errorf("/Filter = %v, want /CCITTFaxDecode", stmDict["Filter"])
			}
			parms, ok := r.resolve(stmDict["DecodeParms"]).(Dict)
			if !ok {
				t.Fatalf("missing /DecodeParms dict: %#v", stmDict)
			}
			if k, ok := toInt(r.resolve(parms["K"])); !ok || k != -1 {
				t.Errorf("/DecodeParms /K = %v, want -1", parms["K"])
			}
			if cols, ok := toInt(r.resolve(parms["Columns"])); !ok || cols != 153 {
				t.Errorf("/DecodeParms /Columns = %v, want 153", parms["Columns"])
			}
			if rows, ok := toInt(r.resolve(parms["Rows"])); !ok || rows != 97 {
				t.Errorf("/DecodeParms /Rows = %v, want 97", parms["Rows"])
			}
			if b1, ok := r.resolve(parms["BlackIs1"]).(bool); !ok || b1 != false {
				t.Errorf("/DecodeParms /BlackIs1 = %v, want false", parms["BlackIs1"])
			}

			// Verify pixel-identical decode via gopdf's CCITT decoder.
			dec, err := imgs[0].Decode()
			if err != nil {
				t.Fatalf("Decode CCITT image: %v", err)
			}
			assertImagesPixelIdentical(t, tc.name+"-decode", dec, wantGray)

			// Verify gopdf's own renderer polarity (black top-left rect, white bottom-right).
			rendered, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true})
			if err != nil {
				t.Fatalf("RenderPage: %v", err)
			}
			checkPolarity := func(label string, m image.Image) {
				t.Helper()
				b := m.Bounds()
				// Sample center of black rect (36, 28) and center of white area (115, 82).
				bx := b.Min.X + 36*b.Dx()/153
				by := b.Min.Y + 28*b.Dy()/97
				wx := b.Min.X + 115*b.Dx()/153
				wy := b.Min.Y + 82*b.Dy()/97
				bc := color.GrayModel.Convert(m.At(bx, by)).(color.Gray)
				wc := color.GrayModel.Convert(m.At(wx, wy)).(color.Gray)
				if bc.Y > 30 {
					t.Errorf("%s: black rect pixel (%d,%d) gray=%d, want <= 30 (polarity inverted?)", label, bx, by, bc.Y)
				}
				if wc.Y < 225 {
					t.Errorf("%s: white backdrop pixel (%d,%d) gray=%d, want >= 225 (polarity inverted?)", label, wx, wy, wc.Y)
				}
			}
			checkPolarity("gopdf-RenderPage", rendered)

			// Verify with live qpdf --check and pdftoppm when installed (first case covers all identical streams,
			// but run on NRGBA_threshold128 to keep tests fast and thorough).
			if tc.name == "NRGBA_threshold128" {
				tmpDir := t.TempDir()
				pdfPath := filepath.Join(tmpDir, "bitonal.pdf")
				if err := os.WriteFile(pdfPath, pdfBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				if qpdfPath, err := exec.LookPath("qpdf"); err == nil {
					if out, err := exec.Command(qpdfPath, "--check", pdfPath).CombinedOutput(); err != nil {
						t.Fatalf("qpdf --check failed (%v):\n%s", err, string(out))
					}
				}
				if ppmPath, err := exec.LookPath("pdftoppm"); err == nil {
					outPrefix := filepath.Join(tmpDir, "render")
					if out, err := exec.Command(ppmPath, "-png", "-r", "72", pdfPath, outPrefix).CombinedOutput(); err != nil {
						t.Fatalf("pdftoppm failed (%v):\n%s", err, string(out))
					}
					pngPath := outPrefix + "-1.png"
					f, err := os.Open(pngPath)
					if err != nil {
						t.Fatalf("open pdftoppm output %s: %v", pngPath, err)
					}
					defer f.Close()
					ppmImg, err := png.Decode(f)
					if err != nil {
						t.Fatalf("decode pdftoppm PNG: %v", err)
					}
					checkPolarity("pdftoppm", ppmImg)
				}
			}
		})
	}
}

func TestCCITTBitonalCompressionRatio(t *testing.T) {
	// 800x1000 simulated text-like black-on-white scanned page.
	const w, h = 800, 1000
	scan := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			ink := y >= 60 && y < 940 && (y%24 < 10) && x >= 60 && x < 740 && ((x/8+y/24)%3 != 0)
			if ink {
				scan.SetNRGBA(x, y, color.NRGBA{R: 15, G: 15, B: 15, A: 255})
			} else {
				scan.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
			}
		}
	}
	if !isBitonalImage(scan) {
		t.Fatal("simulated bitonal scan was not classified as bitonal")
	}

	dCCITT := New()
	imC, err := dCCITT.AddImageBitonalCCITT(scan, 128)
	if err != nil {
		t.Fatal(err)
	}
	dCCITT.AddPage().DrawImage(imC, 0, 0, A4.W, A4.H)
	var bufC bytes.Buffer
	if _, err := dCCITT.WriteTo(&bufC); err != nil {
		t.Fatal(err)
	}

	dFlate := New()
	imF, err := dFlate.AddImage(scan)
	if err != nil {
		t.Fatal(err)
	}
	dFlate.AddPage().DrawImage(imF, 0, 0, A4.W, A4.H)
	var bufF bytes.Buffer
	if _, err := dFlate.WriteTo(&bufF); err != nil {
		t.Fatal(err)
	}

	t.Logf("800x1000 bitonal scan PDF size: CCITT-G4=%d bytes vs 8-bit RGB Flate=%d bytes", bufC.Len(), bufF.Len())
	if bufC.Len() >= bufF.Len() {
		t.Errorf("expected CCITT Group 4 PDF (%d bytes) to be smaller than 8-bit RGB Flate (%d bytes)", bufC.Len(), bufF.Len())
	}
}

func TestCCITTBitonalSpoolEncryptedAndPDFA(t *testing.T) {
	srcNRGBA, wantGray := makeAsymmetricBitonalTestImage()
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	type mode struct {
		name            string
		spool           bool
		compress        bool
		compressObjects bool
		encrypt         bool
		encMethod       EncryptionMethod
		pdfa            PDFAConformance
	}
	modes := []mode{
		{name: "InMem_Compressed", spool: false, compress: true},
		{name: "InMem_Uncompressed", spool: false, compress: false},
		{name: "Spooled_Compressed", spool: true, compress: true},
		{name: "Spooled_Uncompressed", spool: true, compress: false},
		{name: "InMem_ObjStm", spool: false, compress: true, compressObjects: true},
		{name: "Spooled_ObjStm", spool: true, compress: true, compressObjects: true},
		{name: "InMem_AES128", spool: false, compress: true, encrypt: true, encMethod: AES128},
		{name: "Spooled_AES128", spool: true, compress: true, encrypt: true, encMethod: AES128},
		{name: "InMem_AES256", spool: false, compress: true, encrypt: true, encMethod: AES256},
		{name: "Spooled_AES256", spool: true, compress: true, encrypt: true, encMethod: AES256},
		{name: "InMem_PDFA2b", spool: false, compress: true, pdfa: PDFA2b},
		{name: "Spooled_PDFA2b", spool: true, compress: true, pdfa: PDFA2b},
		{name: "Spooled_PDFA2u", spool: true, compress: true, pdfa: PDFA2u},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			doc.Compress = tc.compress
			doc.CompressObjects = tc.compressObjects
			if tc.encrypt {
				doc.Encrypt("userpw", "ownerpw", AllowAll, tc.encMethod)
			}
			if tc.pdfa != "" {
				doc.SetInfo(Info{Title: "Bitonal Archival Scan"})
				doc.SetPDFA(tc.pdfa)
			}
			var spoolPath string
			if tc.spool {
				if err := doc.EnableMediaSpool(t.TempDir()); err != nil {
					t.Fatalf("EnableMediaSpool: %v", err)
				}
				spoolPath = doc.mediaSpool.path
				defer doc.Close()
			}

			im, err := doc.AddImageBitonalCCITT(srcNRGBA, 128)
			if err != nil {
				t.Fatalf("AddImageBitonalCCITT: %v", err)
			}
			if tc.spool {
				if doc.images[0].data != nil {
					t.Error("CCITT image data not evicted from RAM after spooling")
				}
				if doc.images[0].spoolLen <= 0 {
					t.Errorf("CCITT spoolLen = %d, want > 0", doc.images[0].spoolLen)
				}
				if doc.images[0].spoolCompressed {
					t.Error("CCITT spooled stream must not be flagged spoolCompressed")
				}
			}

			p := doc.AddPageSize(PageSize{W: 153, H: 97})
			p.DrawImage(im, 0, 0, 153, 97)
			if tc.pdfa != "" {
				p.SetFont(font, 10)
				p.Text(10, 88, "Archival CCITT scan")
			}

			var buf bytes.Buffer
			if _, err := doc.WriteTo(&buf); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			pdfBytes := buf.Bytes()

			// Verify unencrypted spooled output is byte-identical to in-memory output.
			if tc.spool && !tc.encrypt {
				ref := New()
				ref.Compress = tc.compress
				ref.CompressObjects = tc.compressObjects
				ref.CreationDate = doc.CreationDate
				if tc.pdfa != "" {
					ref.SetInfo(Info{Title: "Bitonal Archival Scan"})
					ref.SetPDFA(tc.pdfa)
				}
				rim, err := ref.AddImageBitonalCCITT(srcNRGBA, 128)
				if err != nil {
					t.Fatal(err)
				}
				rp := ref.AddPageSize(PageSize{W: 153, H: 97})
				rp.DrawImage(rim, 0, 0, 153, 97)
				if tc.pdfa != "" {
					rp.SetFont(font, 10)
					rp.Text(10, 88, "Archival CCITT scan")
				}
				var refBuf bytes.Buffer
				if _, err := ref.WriteTo(&refBuf); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(pdfBytes, refBuf.Bytes()) {
					t.Fatalf("spooled CCITT PDF (%d bytes) != in-memory (%d bytes)", len(pdfBytes), refBuf.Len())
				}
			}

			var r *Reader
			if tc.encrypt {
				r, err = NewReaderPassword(pdfBytes, "userpw")
			} else {
				r, err = NewReader(pdfBytes)
			}
			if err != nil {
				t.Fatalf("NewReader: %v", err)
			}
			if tc.pdfa != "" {
				if issues := r.CheckPDFA(tc.pdfa); len(issues) != 0 {
					t.Errorf("CheckPDFA(%s) issues: %v", tc.pdfa, issues)
				}
			}

			imgs, err := r.PageImages(0)
			if err != nil || len(imgs) != 1 {
				t.Fatalf("PageImages(0): len=%d err=%v", len(imgs), err)
			}
			dec, err := imgs[0].Decode()
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			assertImagesPixelIdentical(t, tc.name, dec, wantGray)

			if qpdfPath, err := exec.LookPath("qpdf"); err == nil {
				tmpFile := filepath.Join(t.TempDir(), "ccitt.pdf")
				if err := os.WriteFile(tmpFile, pdfBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				args := []string{"--check"}
				if tc.encrypt {
					args = append(args, "--password=userpw")
				}
				args = append(args, tmpFile)
				if out, err := exec.Command(qpdfPath, args...).CombinedOutput(); err != nil {
					t.Fatalf("qpdf --check failed (%v):\n%s", err, string(out))
				}
			}

			if tc.spool {
				if err := doc.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				if _, err := os.Stat(spoolPath); !os.IsNotExist(err) {
					t.Fatalf("spool file %q not deleted after Close", spoolPath)
				}
				var after bytes.Buffer
				if _, err := doc.WriteTo(&after); err == nil {
					t.Error("WriteTo after Close on spooled CCITT doc succeeded; want error")
				}
			}
		})
	}
}
