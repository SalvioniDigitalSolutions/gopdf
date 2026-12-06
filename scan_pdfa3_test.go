package gopdf

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runQPDFCheckIfAvailable(t *testing.T, pdfBytes []byte, name string) {
	t.Helper()
	qpdfPath, err := exec.LookPath("qpdf")
	if err != nil {
		return
	}
	tmpFile := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(tmpFile, pdfBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(qpdfPath, "--check", tmpFile).CombinedOutput(); err != nil {
		t.Fatalf("qpdf --check failed (%v):\n%s", err, string(out))
	}
}

func TestPDFA3bAndPDFA3uWithAssociatedFiles(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	jsonBytes := []byte(`{"document":"invoice-2026","pages":1,"confidence":0.99}`)
	noteBytes := []byte("original scan verification notes\n")
	fixedTime := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	levels := []struct {
		name     string
		level    PDFAConformance
		wantConf string
	}{
		{"PDFA3b", PDFA3b, "B"},
		{"PDFA3u", PDFA3u, "U"},
	}

	for _, tc := range levels {
		for _, compressObjs := range []bool{false, true} {
			mode := "StandardXRef"
			if compressObjs {
				mode = "CompressedObjStm"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				doc := New()
				doc.Compress = false
				doc.CompressObjects = compressObjs
				doc.CreationDate = fixedTime
				doc.SetInfo(Info{
					Title:  "PDF/A-3 Archival Report",
					Author: "Archival Pipeline",
				})
				doc.SetPDFA(tc.level)
				doc.docLang = "en-US"

				p := doc.AddPageSize(Letter)
				p.SetFont(font, 13)
				p.Text(72, 96, "Archived scan with structured JSON report attached.")

				if err := doc.AttachAssociatedFile(
					"report.json",
					"Structured conversion report",
					"application/json",
					"Data",
					jsonBytes,
				); err != nil {
					t.Fatalf("AttachAssociatedFile report.json: %v", err)
				}
				if err := doc.AttachAssociatedFile(
					"notes.txt",
					"Source verification notes",
					"text/plain",
					"Supplement",
					noteBytes,
				); err != nil {
					t.Fatalf("AttachAssociatedFile notes.txt: %v", err)
				}

				var buf bytes.Buffer
				if _, err := doc.WriteTo(&buf); err != nil {
					t.Fatalf("WriteTo: %v", err)
				}
				pdfBytes := buf.Bytes()

				if !bytes.HasPrefix(pdfBytes, []byte("%PDF-1.7")) {
					t.Errorf("PDF/A-3 header = %q, want %%PDF-1.7", pdfBytes[:min(16, len(pdfBytes))])
				}
				// Verify standard PDF Name escaping of "/" -> "#2F" on /Subtype when not packed into ObjStm.
				if !compressObjs {
					if !bytes.Contains(pdfBytes, []byte("/Subtype /application#2Fjson")) {
						t.Errorf("expected raw PDF to contain /Subtype /application#2Fjson")
					}
					if !bytes.Contains(pdfBytes, []byte("/AFRelationship /Data")) {
						t.Errorf("expected raw PDF to contain /AFRelationship /Data")
					}
				}

				r := NewReaderOrFail(t, pdfBytes)
				if issues := r.CheckPDFA(tc.level); len(issues) != 0 {
					t.Fatalf("CheckPDFA(%s) reported %d issues: %v", tc.level, len(issues), issues)
				}

				// Verify XMP packet declares part=3 and conformance=B/U cleanly.
				x := r.XMP()
				if len(x.Raw) == 0 {
					t.Fatal("missing XMP metadata packet")
				}
				verifyXMLWellFormed(t, x.Raw)
				xStr := string(x.Raw)
				if got := xmpElementOrAttr(xStr, "pdfaid:part"); got != "3" {
					t.Errorf("pdfaid:part = %q, want 3", got)
				}
				if got := xmpElementOrAttr(xStr, "pdfaid:conformance"); got != tc.wantConf {
					t.Errorf("pdfaid:conformance = %q, want %q", got, tc.wantConf)
				}

				// Verify Catalog /AF array, /AFRelationship, /Subtype, and /Params (/Size, /ModDate).
				afArr, ok := r.resolve(r.Catalog()["AF"]).(Array)
				if !ok {
					t.Fatalf("Catalog missing /AF array: %#v", r.Catalog()["AF"])
				}
				if len(afArr) != 2 {
					t.Fatalf("len(Catalog /AF) = %d, want 2", len(afArr))
				}

				seenAF := make(map[string]Dict)
				for idx, entry := range afArr {
					spec, ok := r.resolve(entry).(Dict)
					if !ok {
						t.Fatalf("/AF[%d] is not a Dict: %#v", idx, entry)
					}
					nameStr, ok := r.resolve(spec["UF"]).(String)
					if !ok {
						t.Fatalf("/AF[%d] missing /UF", idx)
					}
					fname := decodeTextString(nameStr)
					seenAF[fname] = spec

					ef, ok := r.resolve(spec["EF"]).(Dict)
					if !ok {
						t.Fatalf("/AF[%d] (%s) missing /EF", idx, fname)
					}
					stm, ok := r.resolve(ef["F"]).(*rawStream)
					if !ok {
						t.Fatalf("/AF[%d] (%s) missing /EF /F stream", idx, fname)
					}
					params, ok := r.resolve(stm.dict["Params"]).(Dict)
					if !ok {
						t.Fatalf("/AF[%d] (%s) EmbeddedFile missing /Params", idx, fname)
					}
					if _, ok := toInt(r.resolve(params["Size"])); !ok {
						t.Errorf("/AF[%d] (%s) /Params missing /Size", idx, fname)
					}
					if modS, ok := r.resolve(params["ModDate"]).(String); !ok || !strings.HasPrefix(string(modS), "D:20260615103000") {
						t.Errorf("/AF[%d] (%s) /Params /ModDate = %#v, want D:20260615103000...", idx, fname, params["ModDate"])
					}
				}

				repSpec := seenAF["report.json"]
				if repSpec == nil {
					t.Fatal("report.json missing from Catalog /AF")
				}
				if rel := r.resolve(repSpec["AFRelationship"]); rel != Name("Data") {
					t.Errorf("report.json /AFRelationship = %#v, want /Data", rel)
				}
				repEF := r.resolve(repSpec["EF"]).(Dict)
				repStm := r.resolve(repEF["F"]).(*rawStream)
				if sub := r.resolve(repStm.dict["Subtype"]); sub != Name("application/json") {
					t.Errorf("report.json /Subtype = %#v, want application/json", sub)
				}

				// Verify readable via r.Attachments().
				atts := r.Attachments()
				if len(atts) != 2 {
					t.Fatalf("r.Attachments() returned %d items, want 2", len(atts))
				}
				byName := make(map[string]Attachment, len(atts))
				for _, a := range atts {
					byName[a.Name] = a
				}
				repAtt, ok := byName["report.json"]
				if !ok {
					t.Fatalf("report.json missing from r.Attachments(): %+v", atts)
				}
				if repAtt.Description != "Structured conversion report" {
					t.Errorf("report.json Description = %q", repAtt.Description)
				}
				if repAtt.MIMEType != "application/json" {
					t.Errorf("report.json MIMEType = %q, want application/json", repAtt.MIMEType)
				}
				if repAtt.AFRelationship != "Data" {
					t.Errorf("report.json AFRelationship = %q, want Data", repAtt.AFRelationship)
				}
				if repAtt.Size != len(jsonBytes) {
					t.Errorf("report.json Size = %d, want %d", repAtt.Size, len(jsonBytes))
				}
				if repAtt.Modified.IsZero() {
					t.Errorf("report.json Modified date should be populated from /Params /ModDate")
				}
				gotJSON, err := repAtt.Data()
				if err != nil {
					t.Fatalf("report.json Data(): %v", err)
				}
				if !bytes.Equal(gotJSON, jsonBytes) {
					t.Errorf("report.json Data() = %q, want %q", gotJSON, jsonBytes)
				}

				noteAtt := byName["notes.txt"]
				if noteAtt.MIMEType != "text/plain" || noteAtt.AFRelationship != "Supplement" {
					t.Errorf("notes.txt metadata = %+v", noteAtt)
				}
				gotNotes, err := noteAtt.Data()
				if err != nil || !bytes.Equal(gotNotes, noteBytes) {
					t.Errorf("notes.txt Data() = %q (%v), want %q", gotNotes, err, noteBytes)
				}

				if !compressObjs {
					verifyXref(t, pdfBytes)
				}
				runQPDFCheckIfAvailable(t, pdfBytes, "pdfa3-"+tc.name+"-"+mode+".pdf")
			})
		}
	}
}

func TestPDFA3CombinedWithPDFUA(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}
	doc := New()
	doc.SetInfo(Info{Title: "Accessible PDF/A-3u Report", Author: "Tester"})
	doc.SetPDFA(PDFA3u)
	doc.SetPDFUA(true)
	doc.docLang = "en-US"

	p := doc.AddPageSize(Letter)
	p.op("/H1 << /MCID 0 >> BDC")
	p.SetFont(font, 16)
	p.Text(72, 72, "Accessible Archive")
	p.op("EMC")
	doc.structElems = append(doc.structElems, docStructElem{
		role: "H1", page: p, mcid: 0, actualText: "Accessible Archive",
	})
	if err := doc.AttachAssociatedFile("report.json", "Structured conversion report", "application/json", "Data", []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}

	pdfBytes := docBytes(t, doc)
	r := NewReaderOrFail(t, pdfBytes)
	if issues := r.CheckPDFA(PDFA3u); len(issues) != 0 {
		t.Errorf("CheckPDFA(PDFA3u) issues: %v", issues)
	}
	if issues := r.CheckPDFUA(); len(issues) != 0 {
		t.Errorf("CheckPDFUA() issues: %v", issues)
	}
	verifyXMLWellFormed(t, r.XMP().Raw)
	runQPDFCheckIfAvailable(t, pdfBytes, "pdfa3u-pdfua.pdf")
}

func TestPDFA3CheckDetectsViolations(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("EmptyNameRejected", func(t *testing.T) {
		doc := New()
		if err := doc.AttachAssociatedFile("", "desc", "application/json", "Data", []byte("{}")); err == nil {
			t.Fatal("expected error for empty associated file name")
		}
	})

	t.Run("RefusesUnembeddedFontAndEncryption", func(t *testing.T) {
		doc := New()
		doc.SetPDFA(PDFA3u)
		p := doc.AddPage()
		p.SetFont(Helvetica, 12)
		p.Text(72, 72, "unembedded")
		var buf bytes.Buffer
		if _, err := doc.WriteTo(&buf); err == nil {
			t.Fatal("expected PDF/A-3u to reject unembedded font")
		}

		doc2 := New()
		doc2.SetPDFA(PDFA3b)
		doc2.Encrypt("", "owner", AllowPrint, AES256)
		p2 := doc2.AddPage()
		p2.SetFont(font, 12)
		p2.Text(72, 72, "encrypted")
		var buf2 bytes.Buffer
		if _, err := doc2.WriteTo(&buf2); err == nil {
			t.Fatal("expected PDF/A-3b to reject encryption")
		}
	})

	t.Run("PartAndConformanceMismatch", func(t *testing.T) {
		doc2u := New()
		doc2u.SetPDFA(PDFA2u)
		p := doc2u.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "PDF/A-2u")
		r2u := NewReaderOrFail(t, docBytes(t, doc2u))
		if issues := r2u.CheckPDFA(PDFA3u); len(issues) == 0 {
			t.Error("expected PDFA2u document to fail CheckPDFA(PDFA3u)")
		}

		doc3b := New()
		doc3b.SetPDFA(PDFA3b)
		p3 := doc3b.AddPage()
		p3.SetFont(font, 12)
		p3.Text(72, 72, "PDF/A-3b")
		r3b := NewReaderOrFail(t, docBytes(t, doc3b))
		if issues := r3b.CheckPDFA(PDFA3b); len(issues) != 0 {
			t.Errorf("expected PDFA3b doc to pass CheckPDFA(PDFA3b), got %v", issues)
		}
		if issues := r3b.CheckPDFA(PDFA3u); len(issues) == 0 {
			t.Error("expected PDFA3b doc to fail CheckPDFA(PDFA3u)")
		}
		if issues := r3b.CheckPDFA(PDFA2b); len(issues) == 0 {
			t.Error("expected PDFA3b doc to fail CheckPDFA(PDFA2b)")
		}
	})

	t.Run("MissingAFRelationshipAndSubtype", func(t *testing.T) {
		doc := New()
		doc.Compress = false
		doc.SetPDFA(PDFA3u)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "PDF/A-3u broken AF")
		base := NewReaderOrFail(t, docBytes(t, doc))

		u := Update(base)
		// EmbeddedFile WITHOUT /Subtype and Filespec WITHOUT /AFRelationship.
		badStream := u.AddObject(NewStream(Dict{
			"Type":   Name("EmbeddedFile"),
			"Params": Dict{"Size": int64(2)},
		}, []byte("{}")))
		badSpec := u.AddObject(Dict{
			"Type": Name("Filespec"),
			"F":    String("broken.json"),
			"UF":   String("broken.json"),
			"EF":   Dict{"F": badStream},
		})
		if err := u.SetCatalogEntry("AF", Array{badSpec}); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}

		issues := NewReaderOrFail(t, buf.Bytes()).CheckPDFA(PDFA3u)
		hasRelIssue := false
		hasSubtypeIssue := false
		for _, iss := range issues {
			if strings.Contains(iss.Rule, "AFRelationship") {
				hasRelIssue = true
			}
			if strings.Contains(iss.Rule, "Subtype") {
				hasSubtypeIssue = true
			}
		}
		if !hasRelIssue {
			t.Errorf("expected CheckPDFA(PDFA3u) to report missing /AFRelationship, got %v", issues)
		}
		if !hasSubtypeIssue {
			t.Errorf("expected CheckPDFA(PDFA3u) to report missing /Subtype, got %v", issues)
		}
	})

	t.Run("PDFA3uRequiresToUnicode", func(t *testing.T) {
		doc := New()
		doc.Compress = false
		doc.SetPDFA(PDFA3u)
		p := doc.AddPage()
		p.SetFont(font, 12)
		p.Text(72, 72, "Searchable")
		r := NewReaderOrFail(t, docBytes(t, doc))

		u := Update(r)
		badFont := u.AddObject(Dict{
			"Type": Name("Font"), "Subtype": Name("Type1"),
			"BaseFont": Name("ABCDEF+NoUnicode"),
			"Encoding": Dict{"Type": Name("Encoding"), "Differences": Array{int64(65), Name("A")}},
			"FontDescriptor": u.AddObject(Dict{
				"Type": Name("FontDescriptor"), "FontName": Name("ABCDEF+NoUnicode"),
				"FontFile3": u.AddObject(NewStream(Dict{}, []byte("x"))),
			}),
		})
		res, _ := r.InheritedPageValue(0, "Resources").(Dict)
		merged := res.Clone()
		fonts, _ := r.Resolve(merged["Font"]).(Dict)
		f2 := fonts.Clone()
		f2["Fbad"] = badFont
		merged["Font"] = f2
		if err := u.SetPageEntry(0, "Resources", merged); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := u.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		out := NewReaderOrFail(t, buf.Bytes())
		hasToUnicodeIssue := false
		for _, iss := range out.CheckPDFA(PDFA3u) {
			if strings.Contains(iss.Rule, "characters") {
				hasToUnicodeIssue = true
			}
		}
		if !hasToUnicodeIssue {
			t.Errorf("expected PDFA3u to report missing ToUnicode map")
		}
		for _, iss := range out.CheckPDFA(PDFA3b) {
			if strings.Contains(iss.Rule, "characters") {
				t.Errorf("PDFA3b should not require ToUnicode map: %v", iss)
			}
		}
	})
}

func TestStructTreePerElementLang(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	for _, compressObjs := range []bool{false, true} {
		mode := "StandardXRef"
		if compressObjs {
			mode = "CompressedObjStm"
		}
		t.Run(mode, func(t *testing.T) {
			doc := New()
			doc.CompressObjects = compressObjs
			doc.SetInfo(Info{Title: "Multilingual Tagged PDF"})
			doc.SetPDFA(PDFA3u)
			doc.SetPDFUA(true)
			doc.docLang = "en-US"

			p := doc.AddPageSize(Letter)
			emit := func(role string, mcid int, y float64, txt string) {
				p.op("/%s << /MCID %d >> BDC", role, mcid)
				p.SetFont(font, 12)
				p.Text(72, y, txt)
				p.op("EMC")
			}
			emit("H1", 0, 80, "Introduction")
			emit("P", 1, 110, "Default English paragraph.")
			emit("P", 2, 140, "Bonjour le monde.")
			emit("P", 3, 170, "Guten Tag Welt.")

			doc.structElems = append(doc.structElems,
				docStructElem{
					role:       "H1",
					page:       p,
					mcid:       0,
					actualText: "Introduction",
					// Empty lang: inherits document /Lang, must not emit /Lang on StructElem.
				},
				docStructElem{
					role:       "P",
					page:       p,
					mcid:       1,
					actualText: "Default English paragraph.",
				},
				docStructElem{
					role: "Sect",
					lang: "fr-FR",
					children: []docStructElem{
						{
							role:       "P",
							page:       p,
							mcid:       2,
							actualText: "Bonjour le monde.",
							// Inherits section fr-FR; empty lang omits /Lang.
						},
						{
							role:       "P",
							page:       p,
							mcid:       3,
							actualText: "Guten Tag Welt.",
							lang:       "de-DE",
						},
					},
				},
			)

			pdfBytes := docBytes(t, doc)
			r := NewReaderOrFail(t, pdfBytes)

			if issues := r.CheckPDFA(PDFA3u); len(issues) != 0 {
				t.Errorf("CheckPDFA(PDFA3u) issues: %v", issues)
			}
			if issues := r.CheckPDFUA(); len(issues) != 0 {
				t.Errorf("CheckPDFUA() issues: %v", issues)
			}

			// Verify Catalog /Lang is en-US.
			if s, ok := r.resolve(r.Catalog()["Lang"]).(String); !ok || decodeTextString(s) != "en-US" {
				t.Fatalf("Catalog /Lang = %#v, want en-US", r.Catalog()["Lang"])
			}

			// Walk /StructTreeRoot -> /Document -> children.
			rootDict := r.resolve(r.Catalog()["StructTreeRoot"]).(Dict)
			docDict := r.resolve(r.resolve(rootDict["K"]).(Array)[0]).(Dict)
			topKids := r.resolve(docDict["K"]).(Array)
			if len(topKids) != 3 {
				t.Fatalf("expected 3 top-level struct children, got %d", len(topKids))
			}

			// Child 0 (H1) and Child 1 (P): no /Lang.
			for i := 0; i < 2; i++ {
				el := r.resolve(topKids[i]).(Dict)
				if _, hasLang := el["Lang"]; hasLang {
					t.Errorf("topKids[%d] unexpectedly has /Lang: %#v", i, el["Lang"])
				}
			}

			// Child 2 (Sect): /Lang (fr-FR)
			sect := r.resolve(topKids[2]).(Dict)
			if sect["S"] != Name("Sect") {
				t.Fatalf("topKids[2] /S = %#v, want /Sect", sect["S"])
			}
			if s, ok := r.resolve(sect["Lang"]).(String); !ok || decodeTextString(s) != "fr-FR" {
				t.Errorf("Sect /Lang = %#v, want fr-FR", sect["Lang"])
			}

			sectKids := r.resolve(sect["K"]).(Array)
			if len(sectKids) != 2 {
				t.Fatalf("expected 2 Sect children, got %d", len(sectKids))
			}
			// Child 2.0 (P): empty lang -> no /Lang entry.
			pFR := r.resolve(sectKids[0]).(Dict)
			if _, hasLang := pFR["Lang"]; hasLang {
				t.Errorf("sectKids[0] unexpectedly has /Lang: %#v", pFR["Lang"])
			}
			// Child 2.1 (P): /Lang (de-DE).
			pDE := r.resolve(sectKids[1]).(Dict)
			if s, ok := r.resolve(pDE["Lang"]).(String); !ok || decodeTextString(s) != "de-DE" {
				t.Errorf("sectKids[1] /Lang = %#v, want de-DE", pDE["Lang"])
			}

			runQPDFCheckIfAvailable(t, pdfBytes, "struct-lang-"+mode+".pdf")
		})
	}
}
