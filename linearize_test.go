package gopdf

import (
	"bytes"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func verifyLinearizedWithQPDF(t *testing.T, pdfBytes []byte, name string) {
	t.Helper()
	qpdfPath, err := exec.LookPath("qpdf")
	if err != nil {
		return
	}
	tmpFile := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(tmpFile, pdfBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	checkOut, err := exec.Command(qpdfPath, "--check", tmpFile).CombinedOutput()
	if err != nil {
		t.Fatalf("qpdf --check %s failed (%v):\n%s", name, err, string(checkOut))
	}
	if !strings.Contains(string(checkOut), "File is linearized") {
		t.Fatalf("qpdf --check %s did not report 'File is linearized':\n%s", name, string(checkOut))
	}
	linOut, err := exec.Command(qpdfPath, "--check-linearization", tmpFile).CombinedOutput()
	if err != nil {
		t.Fatalf("qpdf --check-linearization %s failed (%v):\n%s", name, err, string(linOut))
	}
}

func assertLinearizedHeaderAndDict(t *testing.T, out []byte, wantPages int) {
	t.Helper()
	if !IsLinearized(out) {
		t.Fatalf("IsLinearized(out) = false, want true")
	}
	prefix := head(out, 1024)
	idx := bytes.Index(prefix, []byte("/Linearized 1"))
	if idx < 0 {
		t.Fatalf("/Linearized 1 not found within first 1024 bytes:\n%s", string(prefix))
	}
	// Parse the first indirect object (Annex F Part 2 linearization dict, object M)
	// directly to verify exact /L == len(out), /N == wantPages, and Page 2 = obj 1.
	r := NewReaderOrFail(t, out)
	if r.Repaired() {
		t.Errorf("linearized PDF required xref repair on read-back")
	}
	if r.NumPages() != wantPages {
		t.Fatalf("NumPages = %d, want %d", r.NumPages(), wantPages)
	}
	p := &parser{data: prefix, pos: bytes.Index(prefix, []byte("%PDF-"))}
	for p.pos < len(p.data) && p.data[p.pos] != '\n' && p.data[p.pos] != '\r' {
		p.pos++
	}
	p.skipWS()
	linObjNum, err := p.expectInt()
	if err != nil || linObjNum <= 0 {
		t.Fatalf("could not read linearization object number: %v (%d)", err, linObjNum)
	}
	linObj, ok := r.Object(Ref{Num: int(linObjNum)}).(Dict)
	if !ok {
		t.Fatalf("linearization object %d is not a dictionary: %#v", linObjNum, r.Object(Ref{Num: int(linObjNum)}))
	}
	if wantPages >= 2 {
		if p2Num, ok := r.pageObjectNumber(1); !ok || p2Num != 1 {
			t.Errorf("ISO 32000-1 Annex F requires Page 2 to be object 1, got %d (ok=%v)", p2Num, ok)
		}
	}
	lVal, ok := toInt(linObj["L"])
	if !ok || lVal != len(out) {
		t.Fatalf("/L = %v, want exact len(out) = %d", linObj["L"], len(out))
	}
	nVal, ok := toInt(linObj["N"])
	if !ok || nVal != wantPages {
		t.Fatalf("/N = %v, want %d", linObj["N"], wantPages)
	}
	hArr, ok := linObj["H"].(Array)
	if !ok || len(hArr) < 2 {
		t.Fatalf("/H = %#v, want [offset length]", linObj["H"])
	}
	hOff, _ := toInt(hArr[0])
	hLen, _ := toInt(hArr[1])
	if hOff <= 0 || hLen <= 0 || hOff+hLen > len(out) {
		t.Fatalf("invalid /H [%d %d] for file len %d", hOff, hLen, len(out))
	}
	// Verify hint stream at /H offset carries /Type /Hint and /S entry.
	hintObj, _, err := r.parseIndirectAt(int64(hOff))
	if err != nil {
		t.Fatalf("parseIndirectAt hint offset %d: %v", hOff, err)
	}
	hintStm, ok := hintObj.(*rawStream)
	if !ok {
		t.Fatalf("hint object at %d is not a stream: %#v", hOff, hintObj)
	}
	if r.resolve(hintStm.dict["Type"]) != Name("Hint") {
		t.Errorf("hint stream /Type = %#v, want /Hint", hintStm.dict["Type"])
	}
	if sVal, ok := toInt(r.resolve(hintStm.dict["S"])); !ok || sVal < 36 {
		t.Errorf("hint stream /S = %#v, want >= 36", hintStm.dict["S"])
	}
}

func TestLinearizeSingleAndMultiPagePDF(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	makeSolidImg := func(w, h int, c color.NRGBA) *image.NRGBA {
		im := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				im.SetNRGBA(x, y, c)
			}
		}
		return im
	}

	t.Run("SinglePage", func(t *testing.T) {
		doc := New()
		doc.SetInfo(Info{Title: "Single Page Fast Web View", Author: "Tester"})
		p := doc.AddPageSize(A4)
		p.SetFont(font, 14)
		p.Text(72, 96, "Hello from linearized page one!")
		src := docBytes(t, doc)

		if IsLinearized(src) {
			t.Fatal("fresh gopdf output unexpectedly reported as linearized")
		}
		lin, err := LinearizePDF(src)
		if err != nil {
			t.Fatalf("LinearizePDF: %v", err)
		}
		assertLinearizedHeaderAndDict(t, lin, 1)

		r := NewReaderOrFail(t, lin)
		txt, err := r.PageText(0)
		if err != nil || !strings.Contains(txt, "linearized page one") {
			t.Fatalf("PageText(0) = %q (%v)", txt, err)
		}
		if r.Info().Title != "Single Page Fast Web View" {
			t.Errorf("Info.Title = %q, want preserved title", r.Info().Title)
		}
		verifyLinearizedWithQPDF(t, lin, "single-page-lin.pdf")
	})

	t.Run("MultiPageWithSharedResourcesOutlinesStructAndAttachments", func(t *testing.T) {
		for _, compressObjs := range []bool{false, true} {
			name := "ClassicSource"
			if compressObjs {
				name = "ObjStmSource"
			}
			t.Run(name, func(t *testing.T) {
				doc := New()
				doc.CompressObjects = compressObjs
				doc.SetInfo(Info{Title: "Quarterly Fast Web View", Author: "gopdf"})
				doc.SetPDFA(PDFA3u)
				doc.SetPDFUA1(true)
				doc.docLang = "en-US"

				sharedImg, err := doc.AddImage(makeSolidImg(24, 24, color.NRGBA{30, 100, 200, 255}))
				if err != nil {
					t.Fatal(err)
				}
				p23Img, err := doc.AddImage(makeSolidImg(20, 20, color.NRGBA{200, 60, 40, 255}))
				if err != nil {
					t.Fatal(err)
				}
				uniqueImg, err := doc.AddImage(makeSolidImg(16, 16, color.NRGBA{40, 160, 80, 255}))
				if err != nil {
					t.Fatal(err)
				}

				pageTexts := []string{
					"Page One Executive Summary",
					"Page Two Financial Breakdown",
					"Page Three Regional Metrics",
					"Page Four Appendix Notes",
				}
				pages := make([]*Page, len(pageTexts))
				for i, line := range pageTexts {
					p := doc.AddPageSize(Letter)
					pages[i] = p
					p.op("/P << /MCID 0 >> BDC")
					p.SetFont(font, 13)
					p.Text(72, 90, line)
					p.op("EMC")
					doc.structElems = append(doc.structElems, docStructElem{
						role: "P", page: p, mcid: 0, actualText: line,
					})
					doc.AddOutline(nil, line, p, 72)

					switch i {
					case 0:
						p.DrawImage(sharedImg, 72, 140, 48, 48)
					case 1:
						p.DrawImage(sharedImg, 72, 140, 48, 48)
						p.DrawImage(p23Img, 140, 140, 40, 40)
					case 2:
						p.DrawImage(p23Img, 72, 140, 40, 40)
					case 3:
						p.DrawImage(uniqueImg, 72, 140, 32, 32)
					}
				}
				if err := doc.AttachAssociatedFile("meta.json", "Summary", "application/json", "Data", []byte(`{"pages":4}`)); err != nil {
					t.Fatal(err)
				}

				src := docBytes(t, doc)
				lin, err := LinearizePDF(src)
				if err != nil {
					t.Fatalf("LinearizePDF(%s): %v", name, err)
				}
				assertLinearizedHeaderAndDict(t, lin, 4)

				r := NewReaderOrFail(t, lin)
				for i, want := range pageTexts {
					got, err := r.PageText(i)
					if err != nil {
						t.Fatalf("PageText(%d): %v", i, err)
					}
					if !strings.Contains(got, want) {
						t.Errorf("page %d text = %q, want substring %q", i+1, got, want)
					}
				}
				if outlines, ok := r.resolve(r.Catalog()["Outlines"]).(Dict); !ok {
					t.Errorf("Catalog missing /Outlines after linearization")
				} else if cnt, ok := toInt(r.resolve(outlines["Count"])); !ok || cnt != 4 {
					t.Errorf("Outlines /Count = %v, want 4", outlines["Count"])
				}
				if len(r.Attachments()) != 1 {
					t.Errorf("Attachments count = %d, want 1", len(r.Attachments()))
				}
				if !r.Tagged() || !r.MarkedTagged() {
					t.Errorf("Tagged/MarkedTagged lost after linearization")
				}
				verifyLinearizedWithQPDF(t, lin, "multi-page-"+name+".pdf")

				// Re-linearizing an already linearized PDF must also succeed cleanly.
				lin2, err := LinearizePDF(lin)
				if err != nil {
					t.Fatalf("re-linearize failed: %v", err)
				}
				assertLinearizedHeaderAndDict(t, lin2, 4)
				verifyLinearizedWithQPDF(t, lin2, "relinearized-"+name+".pdf")
			})
		}
	})
}

func TestLinearizeRejectsEncryptedAndInvalid(t *testing.T) {
	t.Run("RejectsEncryptedPDF", func(t *testing.T) {
		doc := New()
		doc.Encrypt("", "owner-secret", AllowPrint, AES128)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(72, 72, "Secret")
		encBytes := docBytes(t, doc)

		if _, err := LinearizePDF(encBytes); err == nil {
			t.Fatal("expected LinearizePDF to reject encrypted PDF")
		}
	})

	t.Run("RejectsPasswordProtectedPDF", func(t *testing.T) {
		doc := New()
		doc.Encrypt("user-pass", "owner-pass", AllowPrint, AES256)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(72, 72, "Locked")
		encBytes := docBytes(t, doc)

		if _, err := LinearizePDF(encBytes); err == nil {
			t.Fatal("expected LinearizePDF to reject password-protected PDF")
		}
	})

	t.Run("RejectsEmptyAndCorruptAndTrailingBytesInvalidateIsLinearized", func(t *testing.T) {
		if _, err := LinearizePDF(nil); err == nil {
			t.Error("expected error on nil input")
		}
		if _, err := LinearizePDF([]byte("not a pdf")); err == nil {
			t.Error("expected error on non-PDF input")
		}
		if IsLinearized(nil) || IsLinearized([]byte("%PDF-1.7\n")) {
			t.Error("IsLinearized returned true on non-linearized inputs")
		}

		doc := New()
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(72, 72, "Check length")
		lin, err := LinearizePDF(docBytes(t, doc))
		if err != nil {
			t.Fatal(err)
		}
		if !IsLinearized(lin) {
			t.Fatal("expected IsLinearized true")
		}
		// Appending bytes invalidates /L == len(pdfBytes) (ISO 32000-1 Annex F).
		modified := append(append([]byte(nil), lin...), '\n')
		if IsLinearized(modified) {
			t.Error("IsLinearized should return false when file length no longer matches /L")
		}
	})
}
