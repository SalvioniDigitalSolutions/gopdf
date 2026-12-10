package gopdf

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func makeSpoolTestImages(t *testing.T) (jpegBytes []byte, jpegDecoded image.Image, nrgba *image.NRGBA, gray *image.Gray, rgbaAlpha *image.RGBA) {
	t.Helper()

	// 1. Deterministic RGB pattern encoded as JPEG (DCTDecode).
	srcJPEG := image.NewNRGBA(image.Rect(0, 0, 32, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 32; x++ {
			srcJPEG.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 8) & 0xFF),
				G: uint8((y * 10) & 0xFF),
				B: uint8(((x + y) * 5) & 0xFF),
				A: 255,
			})
		}
	}
	var jbuf bytes.Buffer
	if err := jpeg.Encode(&jbuf, srcJPEG, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	jpegBytes = jbuf.Bytes()
	var err error
	jpegDecoded, err = jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}

	// 2. Opaque NRGBA (FlateDecode, DeviceRGB, no SMask).
	nrgba = image.NewNRGBA(image.Rect(0, 0, 20, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 20; x++ {
			nrgba.SetNRGBA(x, y, color.NRGBA{
				R: uint8(20 + x*10),
				G: uint8(40 + y*12),
				B: uint8(200 - x*5),
				A: 255,
			})
		}
	}

	// 3. Grayscale (FlateDecode, DeviceGray, no SMask).
	gray = image.NewGray(image.Rect(0, 0, 18, 14))
	for y := 0; y < 14; y++ {
		for x := 0; x < 18; x++ {
			gray.SetGray(x, y, color.Gray{Y: uint8((x*11 + y*13) % 256)})
		}
	}

	// 4. Semi-transparent RGBA (FlateDecode, DeviceRGB + DeviceGray SMask).
	rgbaAlpha = image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			a := uint8(255)
			if x < 8 && y < 8 {
				a = 0 // fully transparent quadrant
			} else if x >= 8 && y < 8 {
				a = 128 // translucent quadrant
			}
			// Premultiply for *image.RGBA.
			r := uint8((uint32(220) * uint32(a)) / 255)
			g := uint8((uint32(60) * uint32(a)) / 255)
			b := uint8((uint32(140) * uint32(a)) / 255)
			rgbaAlpha.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: a})
		}
	}

	return jpegBytes, jpegDecoded, nrgba, gray, rgbaAlpha
}

func assertImagesPixelIdentical(t *testing.T, label string, got, want image.Image) {
	t.Helper()
	gb, wb := got.Bounds(), want.Bounds()
	if gb.Dx() != wb.Dx() || gb.Dy() != wb.Dy() {
		t.Fatalf("%s: bounds %v != want %v", label, gb, wb)
	}
	for y := 0; y < wb.Dy(); y++ {
		for x := 0; x < wb.Dx(); x++ {
			gr, gg, gb2, ga := got.At(gb.Min.X+x, gb.Min.Y+y).RGBA()
			wr, wg, wb2, wa := want.At(wb.Min.X+x, wb.Min.Y+y).RGBA()
			if gr != wr || gg != wg || gb2 != wb2 || ga != wa {
				t.Fatalf("%s: pixel (%d,%d) got RGBA(%d,%d,%d,%d), want RGBA(%d,%d,%d,%d)",
					label, x, y, gr>>8, gg>>8, gb2>>8, ga>>8, wr>>8, wg>>8, wb2>>8, wa>>8)
			}
		}
	}
}

func TestDocumentMediaSpoolJPEGFlateSMaskAndEncrypted(t *testing.T) {
	jpegBytes, jpegDecoded, nrgba, gray, rgbaAlpha := makeSpoolTestImages(t)

	// Close on a non-spooled document is a safe no-op.
	if err := New().Close(); err != nil {
		t.Fatalf("Close on non-spooled Document failed: %v", err)
	}

	type testCase struct {
		name            string
		compress        bool
		compressObjects bool
		encrypt         bool
		encMethod       EncryptionMethod
	}
	cases := []testCase{
		{name: "StandardXRef_Compressed", compress: true, compressObjects: false},
		{name: "CompressedObjStm_Compressed", compress: true, compressObjects: true},
		{name: "StandardXRef_Uncompressed", compress: false, compressObjects: false},
		{name: "Encrypted_AES128", compress: true, compressObjects: false, encrypt: true, encMethod: AES128},
		{name: "Encrypted_AES256", compress: true, compressObjects: false, encrypt: true, encMethod: AES256},
	}

	buildDoc := func(t *testing.T, tc testCase, useSpool bool) (*Document, string) {
		t.Helper()
		doc := New()
		doc.Compress = tc.compress
		doc.CompressObjects = tc.compressObjects
		doc.CreationDate = doc.CreationDate.Truncate(0) // caller aligns timestamps when comparing

		if tc.encrypt {
			doc.Encrypt("userpw", "ownerpw", AllowAll, tc.encMethod)
		}

		var spoolPath string
		if useSpool {
			if err := doc.EnableMediaSpool(""); err != nil {
				t.Fatalf("EnableMediaSpool: %v", err)
			}
			// Calling EnableMediaSpool again must be a clean no-op keeping the same spool file.
			firstPath := doc.mediaSpool.path
			if err := doc.EnableMediaSpool(""); err != nil {
				t.Fatalf("second EnableMediaSpool: %v", err)
			}
			if doc.mediaSpool.path != firstPath {
				t.Fatalf("second EnableMediaSpool changed path from %q to %q", firstPath, doc.mediaSpool.path)
			}
			spoolPath = firstPath
		}

		imgJPEG, err := doc.AddImageReader(bytes.NewReader(jpegBytes))
		if err != nil {
			t.Fatalf("AddImageReader(jpeg): %v", err)
		}
		imgNRGBA, err := doc.AddImage(nrgba)
		if err != nil {
			t.Fatalf("AddImage(nrgba): %v", err)
		}
		imgGray, err := doc.AddImage(gray)
		if err != nil {
			t.Fatalf("AddImage(gray): %v", err)
		}
		imgRGBA, err := doc.AddImage(rgbaAlpha)
		if err != nil {
			t.Fatalf("AddImage(rgbaAlpha): %v", err)
		}

		// Place each image on its own page so PageImages and RenderPage can verify
		// every stream independently.
		p0 := doc.AddPageSize(PageSize{W: 100, H: 100})
		p0.DrawImage(imgJPEG, 10, 10, 64, 48)

		p1 := doc.AddPageSize(PageSize{W: 100, H: 100})
		p1.DrawImage(imgNRGBA, 10, 10, 40, 32)

		p2 := doc.AddPageSize(PageSize{W: 100, H: 100})
		p2.DrawImage(imgGray, 10, 10, 36, 28)

		p3 := doc.AddPageSize(PageSize{W: 100, H: 100})
		p3.SetFillColor(RGB(30, 180, 90))
		p3.Rect(0, 0, 100, 100, Fill)
		p3.DrawImage(imgRGBA, 10, 10, 48, 48)

		return doc, spoolPath
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, spoolPath := buildDoc(t, tc, true)
			defer doc.Close()

			// Verify every image payload and SMask has been evicted from RAM.
			if len(doc.images) != 4 {
				t.Fatalf("len(doc.images) = %d, want 4", len(doc.images))
			}
			for i, img := range doc.images {
				if img.data != nil {
					t.Errorf("image[%d].data not nil after spooling (len=%d)", i, len(img.data))
				}
				if img.smask != nil {
					t.Errorf("image[%d].smask not nil after spooling (len=%d)", i, len(img.smask))
				}
				if img.spoolLen <= 0 {
					t.Errorf("image[%d].spoolLen = %d, want > 0", i, img.spoolLen)
				}
			}
			if !doc.images[3].hasSMask || doc.images[3].smaskLen <= 0 {
				t.Fatalf("RGBA image missing spooled SMask metadata: hasSMask=%v smaskLen=%d",
					doc.images[3].hasSMask, doc.images[3].smaskLen)
			}
			if doc.images[0].spoolCompressed {
				t.Error("JPEG image must not be marked spoolCompressed")
			}
			if tc.compress {
				if !doc.images[1].spoolCompressed || !doc.images[2].spoolCompressed || !doc.images[3].spoolCompressed || !doc.images[3].smaskCompressed {
					t.Errorf("expected Flate-spooled images to have spoolCompressed/smaskCompressed=true")
				}
			} else {
				if doc.images[1].spoolCompressed || doc.images[3].smaskCompressed {
					t.Errorf("expected uncompressed-spooled images to have spoolCompressed/smaskCompressed=false")
				}
			}

			// Serialize first time.
			var buf1 bytes.Buffer
			if _, err := doc.WriteTo(&buf1); err != nil {
				t.Fatalf("first WriteTo: %v", err)
			}
			pdfBytes := buf1.Bytes()

			// Non-encrypted spooled output must be repeatable across multiple WriteTo
			// calls and byte-identical to an unspooled reference document.
			if !tc.encrypt {
				var buf2 bytes.Buffer
				if _, err := doc.WriteTo(&buf2); err != nil {
					t.Fatalf("second WriteTo: %v", err)
				}
				if !bytes.Equal(pdfBytes, buf2.Bytes()) {
					t.Fatal("second WriteTo on spooled document differed from first")
				}

				refDoc, _ := buildDoc(t, tc, false)
				refDoc.CreationDate = doc.CreationDate
				var refBuf bytes.Buffer
				if _, err := refDoc.WriteTo(&refBuf); err != nil {
					t.Fatalf("reference WriteTo: %v", err)
				}
				if !bytes.Equal(pdfBytes, refBuf.Bytes()) {
					t.Fatalf("spooled PDF (%d bytes) differs from unspooled reference (%d bytes)",
						len(pdfBytes), refBuf.Len())
				}
			}

			// Parse back with Reader and verify decoded images and rendered pages.
			var (
				r   *Reader
				err error
			)
			if tc.encrypt {
				r, err = NewReaderPassword(pdfBytes, "userpw")
			} else {
				r, err = NewReader(pdfBytes)
			}
			if err != nil {
				t.Fatalf("NewReader: %v", err)
			}
			if r.NumPages() != 4 {
				t.Fatalf("NumPages = %d, want 4", r.NumPages())
			}

			// Page 0: JPEG
			imgs0, err := r.PageImages(0)
			if err != nil || len(imgs0) != 1 {
				t.Fatalf("PageImages(0): len=%d err=%v", len(imgs0), err)
			}
			dec0, err := imgs0[0].Decode()
			if err != nil {
				t.Fatalf("Decode page 0 JPEG: %v", err)
			}
			assertImagesPixelIdentical(t, "page0-jpeg", dec0, jpegDecoded)

			// Page 1: Opaque NRGBA
			imgs1, err := r.PageImages(1)
			if err != nil || len(imgs1) != 1 {
				t.Fatalf("PageImages(1): len=%d err=%v", len(imgs1), err)
			}
			dec1, err := imgs1[0].Decode()
			if err != nil {
				t.Fatalf("Decode page 1 NRGBA: %v", err)
			}
			assertImagesPixelIdentical(t, "page1-nrgba", dec1, nrgba)

			// Page 2: Grayscale
			imgs2, err := r.PageImages(2)
			if err != nil || len(imgs2) != 1 {
				t.Fatalf("PageImages(2): len=%d err=%v", len(imgs2), err)
			}
			dec2, err := imgs2[0].Decode()
			if err != nil {
				t.Fatalf("Decode page 2 Gray: %v", err)
			}
			assertImagesPixelIdentical(t, "page2-gray", dec2, gray)

			// Page 3: Semi-transparent RGBA with SMask
			imgs3, err := r.PageImages(3)
			if err != nil || len(imgs3) != 1 {
				t.Fatalf("PageImages(3): len=%d err=%v", len(imgs3), err)
			}
			dec3, err := imgs3[0].Decode()
			if err != nil {
				t.Fatalf("Decode page 3 RGBA+SMask: %v", err)
			}
			// Compare decoded RGBA+SMask against an unspooled reference's decoded
			// image (ensuring exact alpha un-premultiplication and SMask round-trip).
			refDoc3, _ := buildDoc(t, testCase{compress: tc.compress}, false)
			var refBuf3 bytes.Buffer
			if _, err := refDoc3.WriteTo(&refBuf3); err != nil {
				t.Fatalf("refDoc3 WriteTo: %v", err)
			}
			refR, err := NewReader(refBuf3.Bytes())
			if err != nil {
				t.Fatalf("refR NewReader: %v", err)
			}
			refImgs3, err := refR.PageImages(3)
			if err != nil || len(refImgs3) != 1 {
				t.Fatalf("refR PageImages(3): len=%d err=%v", len(refImgs3), err)
			}
			refDec3, err := refImgs3[0].Decode()
			if err != nil {
				t.Fatalf("refDec3 Decode: %v", err)
			}
			assertImagesPixelIdentical(t, "page3-rgba-smask", dec3, refDec3)

			// Render all 4 pages and verify identical output to unspooled reference.
			for pIdx := 0; pIdx < 4; pIdx++ {
				gotRender, err := r.RenderPage(pIdx, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true})
				if err != nil {
					t.Fatalf("RenderPage(%d): %v", pIdx, err)
				}
				wantRender, err := refR.RenderPage(pIdx, RenderOpts{DPI: 72, IncludeVector: true, IncludeRasterImages: true})
				if err != nil {
					t.Fatalf("ref RenderPage(%d): %v", pIdx, err)
				}
				assertImagesPixelIdentical(t, "render-page", gotRender, wantRender)
			}

			// Validate structural compliance with qpdf --check when installed.
			if qpdfPath, err := exec.LookPath("qpdf"); err == nil {
				tmpFile := filepath.Join(t.TempDir(), "spooled.pdf")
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

			// Verify spool file exists on disk before Close, is removed by Close,
			// Close is idempotent, and WriteTo after Close returns an error.
			if _, err := os.Stat(spoolPath); err != nil {
				t.Fatalf("spool file %q missing before Close: %v", spoolPath, err)
			}
			if err := doc.Close(); err != nil {
				t.Fatalf("doc.Close: %v", err)
			}
			if _, err := os.Stat(spoolPath); !os.IsNotExist(err) {
				t.Fatalf("spool file %q still exists after Close: err=%v", spoolPath, err)
			}
			if err := doc.Close(); err != nil {
				t.Fatalf("second doc.Close failed: %v", err)
			}
			var afterClose bytes.Buffer
			if _, err := doc.WriteTo(&afterClose); err == nil {
				t.Fatal("WriteTo after Close with spooled images succeeded; want error")
			}
		})
	}
}

func TestDocumentMediaSpoolWithPDFA(t *testing.T) {
	jpegBytes, _, nrgba, _, _ := makeSpoolTestImages(t)

	doc := New()
	doc.SetPDFA(PDFA2b)
	if err := doc.EnableMediaSpool(t.TempDir()); err != nil {
		t.Fatalf("EnableMediaSpool: %v", err)
	}
	spoolPath := doc.mediaSpool.path
	defer doc.Close()

	imgJ, err := doc.AddImageReader(bytes.NewReader(jpegBytes))
	if err != nil {
		t.Fatal(err)
	}
	imgP, err := doc.AddImage(nrgba)
	if err != nil {
		t.Fatal(err)
	}
	p := doc.AddPage()
	p.DrawImage(imgJ, 50, 50, 200, 150)
	p.DrawImage(imgP, 50, 220, 200, 160)

	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo PDF/A spooled doc: %v", err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	if issues := r.CheckPDFA(PDFA2b); len(issues) != 0 {
		t.Fatalf("CheckPDFA(PDFA2b) reported issues: %v", issues)
	}
	if err := doc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(spoolPath); !os.IsNotExist(err) {
		t.Fatalf("spool file not cleaned up: %v", err)
	}
}

func TestStructTreeTableColSpanRowSpanAttributes(t *testing.T) {
	for _, compressObjs := range []bool{false, true} {
		name := "StandardXRef"
		if compressObjs {
			name = "CompressedObjStm"
		}
		t.Run(name, func(t *testing.T) {
			doc := New()
			doc.CompressObjects = compressObjs
			doc.docLang = "en"

			p := doc.AddPageSize(Letter)
			emitCell := func(role string, mcid int, x, y float64, text string) {
				p.op("/%s << /MCID %d >> BDC", role, mcid)
				p.SetFont(Helvetica, 10)
				p.Text(x, y, text)
				p.op("EMC")
			}

			// Row 0: TH (colSpan=2) "Summary" | TH (1x1) "Notes"
			// Row 1: TD (rowSpan=2) "Group A" | TD (1x1) "Q1" | TD (colSpan=2, rowSpan=2) "Merged"
			// Row 2: TD (1x1) "Q2"
			emitCell("TH", 0, 72, 100, "Summary")
			emitCell("TH", 1, 260, 100, "Notes")
			emitCell("TD", 2, 72, 120, "Group A")
			emitCell("TD", 3, 170, 120, "Q1")
			emitCell("TD", 4, 260, 120, "Merged")
			emitCell("TD", 5, 170, 140, "Q2")

			doc.structElems = append(doc.structElems, docStructElem{
				role: "Table",
				children: []docStructElem{
					{
						role: "TR",
						children: []docStructElem{
							{role: "TH", page: p, mcid: 0, actualText: "Summary", colSpan: 2},
							{role: "TH", page: p, mcid: 1, actualText: "Notes", colSpan: 1, rowSpan: 1},
						},
					},
					{
						role: "TR",
						children: []docStructElem{
							{role: "TD", page: p, mcid: 2, actualText: "Group A", rowSpan: 2},
							{role: "TD", page: p, mcid: 3, actualText: "Q1"},
							{role: "TD", page: p, mcid: 4, actualText: "Merged", colSpan: 2, rowSpan: 2},
						},
					},
					{
						role: "TR",
						children: []docStructElem{
							{role: "TD", page: p, mcid: 5, actualText: "Q2"},
						},
					},
				},
			})

			var buf bytes.Buffer
			if _, err := doc.WriteTo(&buf); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			pdfBytes := buf.Bytes()

			r := NewReaderOrFail(t, pdfBytes)
			if !r.Tagged() || !r.MarkedTagged() {
				t.Fatalf("expected Tagged && MarkedTagged PDF")
			}

			// Walk raw /StructTreeRoot -> /Document -> /Table -> /TR -> /TH|/TD
			// to verify exact ISO 32000-1 Table 349 /A attribute dictionaries.
			rootDict, ok := r.resolve(r.Catalog()["StructTreeRoot"]).(Dict)
			if !ok {
				t.Fatal("missing StructTreeRoot")
			}
			rootKids, ok := r.resolve(rootDict["K"]).(Array)
			if !ok || len(rootKids) != 1 {
				t.Fatalf("StructTreeRoot /K = %#v", rootDict["K"])
			}
			docDict, ok := r.resolve(rootKids[0]).(Dict)
			if !ok || docDict["S"] != Name("Document") {
				t.Fatalf("expected Document StructElem, got %#v", docDict)
			}
			docKids, ok := r.resolve(docDict["K"]).(Array)
			if !ok || len(docKids) != 1 {
				t.Fatalf("Document /K = %#v", docDict["K"])
			}
			tblDict, ok := r.resolve(docKids[0]).(Dict)
			if !ok || tblDict["S"] != Name("Table") {
				t.Fatalf("expected Table StructElem, got %#v", tblDict)
			}
			trRefs, ok := r.resolve(tblDict["K"]).(Array)
			if !ok || len(trRefs) != 3 {
				t.Fatalf("expected 3 TR rows, got %#v", tblDict["K"])
			}

			getCells := func(rowIdx int) []Dict {
				trDict, ok := r.resolve(trRefs[rowIdx]).(Dict)
				if !ok || trDict["S"] != Name("TR") {
					t.Fatalf("row %d not TR: %#v", rowIdx, trDict)
				}
				kArr, ok := r.resolve(trDict["K"]).(Array)
				if !ok {
					t.Fatalf("row %d /K not Array: %#v", rowIdx, trDict["K"])
				}
				out := make([]Dict, len(kArr))
				for i, ref := range kArr {
					cd, ok := r.resolve(ref).(Dict)
					if !ok {
						t.Fatalf("row %d cell %d not Dict: %#v", rowIdx, i, ref)
					}
					out[i] = cd
				}
				return out
			}

			row0 := getCells(0)
			if len(row0) != 2 {
				t.Fatalf("row0 len = %d, want 2", len(row0))
			}
			// Cell (0,0): TH with /ColSpan 2
			if row0[0]["S"] != Name("TH") {
				t.Errorf("row0[0] /S = %v, want /TH", row0[0]["S"])
			}
			attr00, ok := r.resolve(row0[0]["A"]).(Dict)
			if !ok {
				t.Fatalf("row0[0] missing /A dict: %#v", row0[0])
			}
			if attr00["O"] != Name("Table") || attr00["ColSpan"] != int64(2) || attr00["RowSpan"] != nil {
				t.Errorf("row0[0] /A = %#v, want /O /Table /ColSpan 2", attr00)
			}
			// Cell (0,1): TH with colSpan=1, rowSpan=1 -> must omit /A
			if row0[1]["A"] != nil {
				t.Errorf("row0[1] unexpected /A = %#v for 1x1 cell", row0[1]["A"])
			}

			row1 := getCells(1)
			if len(row1) != 3 {
				t.Fatalf("row1 len = %d, want 3", len(row1))
			}
			// Cell (1,0): TD with /RowSpan 2
			attr10, ok := r.resolve(row1[0]["A"]).(Dict)
			if !ok {
				t.Fatalf("row1[0] missing /A dict: %#v", row1[0])
			}
			if attr10["O"] != Name("Table") || attr10["RowSpan"] != int64(2) || attr10["ColSpan"] != nil {
				t.Errorf("row1[0] /A = %#v, want /O /Table /RowSpan 2", attr10)
			}
			// Cell (1,1): TD 1x1 -> must omit /A
			if row1[1]["A"] != nil {
				t.Errorf("row1[1] unexpected /A = %#v for 1x1 cell", row1[1]["A"])
			}
			// Cell (1,2): TD with /ColSpan 2 and /RowSpan 2
			attr12, ok := r.resolve(row1[2]["A"]).(Dict)
			if !ok {
				t.Fatalf("row1[2] missing /A dict: %#v", row1[2])
			}
			if attr12["O"] != Name("Table") || attr12["ColSpan"] != int64(2) || attr12["RowSpan"] != int64(2) {
				t.Errorf("row1[2] /A = %#v, want /O /Table /ColSpan 2 /RowSpan 2", attr12)
			}

			row2 := getCells(2)
			if len(row2) != 1 || row2[0]["A"] != nil {
				t.Errorf("row2 = %#v, want 1 cell without /A", row2)
			}

			// Validate with qpdf --check when installed.
			if qpdfPath, err := exec.LookPath("qpdf"); err == nil {
				tmpFile := filepath.Join(t.TempDir(), "table_spans.pdf")
				if err := os.WriteFile(tmpFile, pdfBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command(qpdfPath, "--check", tmpFile).CombinedOutput(); err != nil {
					t.Fatalf("qpdf --check failed (%v):\n%s", err, string(out))
				}
			}
		})
	}
}

type mockContextOCR struct {
	calledLayoutCtx bool
	calledScriptCtx bool
	calledOrientCtx bool
}

func (m *mockContextOCR) Recognize(img image.Image) ([]OCRWord, error) {
	return []OCRWord{{Text: "plain", Confidence: 1}}, nil
}

func (m *mockContextOCR) RecognizeLayoutContext(ctx context.Context, img image.Image) (OCRPageLayout, error) {
	m.calledLayoutCtx = true
	if err := ctx.Err(); err != nil {
		return OCRPageLayout{}, err
	}
	return OCRPageLayout{Words: []OCRLayoutWord{{OCRWord: OCRWord{Text: "ctx", Confidence: 1}}}}, nil
}

func (m *mockContextOCR) DetectScriptContext(ctx context.Context, img image.Image) (OCRScriptInfo, error) {
	m.calledScriptCtx = true
	if err := ctx.Err(); err != nil {
		return OCRScriptInfo{}, err
	}
	return OCRScriptInfo{Script: "Latin", ScriptConfidence: 10, RotationDeg: 90}, nil
}

func (m *mockContextOCR) RecognizeWithLanguagesContext(ctx context.Context, img image.Image, langs []string) (OCRPageLayout, error) {
	if err := ctx.Err(); err != nil {
		return OCRPageLayout{}, err
	}
	return OCRPageLayout{}, nil
}

func (m *mockContextOCR) DetectOrientationContext(ctx context.Context, img image.Image) (int, error) {
	m.calledOrientCtx = true
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return 270, nil
}

func TestOCRContextHelpers(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 10, 10))
	m := &mockContextOCR{}

	lay, err := recognizeLayoutContext(context.Background(), m, img)
	if err != nil || !m.calledLayoutCtx || len(lay.Words) != 1 || lay.Words[0].Text != "ctx" {
		t.Fatalf("recognizeLayoutContext = %+v, %v (called=%v)", lay, err, m.calledLayoutCtx)
	}
	info, ok, err := detectScriptContext(context.Background(), m, img)
	if err != nil || !ok || !m.calledScriptCtx || info.Script != "Latin" || info.RotationDeg != 90 {
		t.Fatalf("detectScriptContext = %+v, %v, %v", info, ok, err)
	}
	deg, ok, err := detectOrientationContext(context.Background(), m, img)
	if err != nil || !ok || !m.calledOrientCtx || deg != 270 {
		t.Fatalf("detectOrientationContext = %d, %v, %v", deg, ok, err)
	}

	// Pre-canceled context returns context.Canceled immediately.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := recognizeLayoutContext(cctx, m, img); !errors.Is(err, context.Canceled) {
		t.Errorf("recognizeLayoutContext(canceled) err = %v, want context.Canceled", err)
	}
	if _, _, err := detectScriptContext(cctx, m, img); !errors.Is(err, context.Canceled) {
		t.Errorf("detectScriptContext(canceled) err = %v, want context.Canceled", err)
	}
	if _, _, err := detectOrientationContext(cctx, m, img); !errors.Is(err, context.Canceled) {
		t.Errorf("detectOrientationContext(canceled) err = %v, want context.Canceled", err)
	}
}
