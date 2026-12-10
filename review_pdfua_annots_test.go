package gopdf

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// Annotations the scan converter writes (detected links, low-confidence
// review highlights) must be tagged for the output to be PDF/UA: ISO
// 14289-1 §7.18 and ISO 32000-1 §14.7.4.4 / §14.8.4.4.2.

// pdfuaAnnotConvert converts the shared low-confidence review scan, which
// has a URL line, with review highlights and the given PDF/UA part.
func pdfuaAnnotConvert(t *testing.T, ua2 bool) ([]byte, *ScanConvertReport) {
	t.Helper()
	in, ocr := reviewLowConfidenceScan(t)
	opts := ScanConvertOptions{
		OCR: ocr, DPI: 72, Workers: 1,
		HighlightLowConfidence: true, ReviewConfidence: 0.5,
		NoDeskew: true, NoAutoRotate: true, NoVerticalMargins: true,
	}
	if ua2 {
		opts.PDFUA2 = true
	} else {
		opts.PDFUA = true
	}
	out, rep, err := ConvertScannedBytes(in, opts)
	if err != nil {
		t.Fatalf("ConvertScannedBytes(ua2=%v): %v", ua2, err)
	}
	return out, rep
}

// pdfuaParentTree flattens the structure tree root's /ParentTree.
func pdfuaParentTree(t *testing.T, r *Reader) (map[int]any, int) {
	t.Helper()
	root, ok := r.resolve(r.Catalog()["StructTreeRoot"]).(Dict)
	if !ok {
		t.Fatal("no /StructTreeRoot")
	}
	out := map[int]any{}
	for _, e := range r.numberTree(root["ParentTree"], 0) {
		if _, dup := out[e.key]; dup {
			t.Errorf("/ParentTree has key %d twice", e.key)
		}
		out[e.key] = e.value
	}
	next, ok := toInt(r.resolve(root["ParentTreeNextKey"]))
	if !ok {
		t.Fatal("/StructTreeRoot has no /ParentTreeNextKey")
	}
	return out, next
}

func pdfuaRole(r *Reader, el Dict) string {
	s, _ := r.resolve(el["S"]).(Name)
	return string(s)
}

func pdfuaKids(r *Reader, el Dict) []any {
	if arr, ok := r.resolve(el["K"]).(Array); ok {
		return arr
	}
	return []any{el["K"]}
}

func TestPDFUAConverterTagsLinksAndHighlights(t *testing.T) {
	for _, ua2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("ua2=%v", ua2), func(t *testing.T) {
			out, rep := pdfuaAnnotConvert(t, ua2)
			if ua2 && !rep.PDFUA2Verified || !ua2 && !rep.PDFUAVerified {
				t.Fatalf("converter did not verify PDF/UA output")
			}
			if rep.TotalLinks != 1 || rep.TotalLowConfidence == 0 {
				t.Fatalf("fixture: links=%d lowconf=%d, want 1 link and some low-confidence words",
					rep.TotalLinks, rep.TotalLowConfidence)
			}
			r := NewReaderOrFail(t, out)
			issues := r.CheckPDFUA()
			if ua2 {
				issues = r.CheckPDFUA2()
			}
			if len(issues) != 0 {
				t.Fatalf("PDF/UA check of converter output: %v", issues)
			}

			parents, nextKey := pdfuaParentTree(t, r)
			pageRef := Ref{Num: r.pageRefs[0]}
			pd := r.pages[0].dict
			if tabs, _ := r.resolve(pd["Tabs"]).(Name); tabs != "S" {
				t.Errorf("page /Tabs = %v, want /S", pd["Tabs"])
			}
			pageKey, ok := toInt(r.resolve(pd["StructParents"]))
			if !ok {
				t.Fatal("page has no /StructParents")
			}
			pageArr, ok := r.resolve(parents[pageKey]).(Array)
			if !ok {
				t.Fatalf("/ParentTree entry for the page is %T, want an array", r.resolve(parents[pageKey]))
			}
			content, err := r.pageContent(pd)
			if err != nil {
				t.Fatal(err)
			}

			nLinks, nHighlights := 0, 0
			seenKeys := map[int]bool{pageKey: true}
			for _, entry := range arrayOf(r, pd["Annots"]) {
				ref, ok := entry.(Ref)
				if !ok {
					t.Fatalf("annotation %v is not an indirect object", entry)
				}
				ad := r.resolve(ref).(Dict)
				sub, _ := r.resolve(ad["Subtype"]).(Name)
				contents, _ := r.resolve(ad["Contents"]).(String)
				if strings.TrimSpace(decodeTextString(contents)) == "" {
					t.Errorf("/%s annotation %d has no /Contents", sub, ref.Num)
				}
				key, ok := toInt(r.resolve(ad["StructParent"]))
				if !ok {
					t.Fatalf("/%s annotation %d has no /StructParent", sub, ref.Num)
				}
				if seenKeys[key] {
					t.Errorf("/StructParent %d of annotation %d collides with another key", key, ref.Num)
				}
				seenKeys[key] = true
				if key >= nextKey {
					t.Errorf("/StructParent %d >= /ParentTreeNextKey %d", key, nextKey)
				}
				elRef, ok := parents[key].(Ref)
				if !ok {
					t.Fatalf("/ParentTree entry %d is %T, want a reference to one element", key, parents[key])
				}
				el := r.resolve(elRef).(Dict)

				// The element holds an /OBJR to this annotation on this page.
				var objr Dict
				var mcids []int
				for _, k := range pdfuaKids(r, el) {
					switch kv := r.resolve(k).(type) {
					case Dict:
						if r.resolve(kv["Type"]) == Name("OBJR") {
							objr = kv
						}
					case int64, int:
						n, _ := toInt(kv)
						mcids = append(mcids, n)
					}
				}
				if objr == nil {
					t.Fatalf("element for /%s annotation %d has no /OBJR", sub, ref.Num)
				}
				if o, _ := objr["Obj"].(Ref); o.Num != ref.Num {
					t.Errorf("/OBJR /Obj = %v, want %d", objr["Obj"], ref.Num)
				}
				if pg, _ := objr["Pg"].(Ref); pg.Num != pageRef.Num {
					t.Errorf("/OBJR /Pg = %v, want page %d", objr["Pg"], pageRef.Num)
				}
				parent, _ := r.resolve(el["P"]).(Dict)

				switch sub {
				case "Link":
					nLinks++
					if pdfuaRole(r, el) != "Link" {
						t.Errorf("link annotation is in /%s, want /Link", pdfuaRole(r, el))
					}
					if pdfuaRole(r, parent) != "P" {
						t.Errorf("/Link element sits in /%s, want the /P holding its text", pdfuaRole(r, parent))
					}
					// The link's text is its own marked content, owned by the
					// /Link element in the page's parent-tree array.
					if len(mcids) != 1 {
						t.Fatalf("/Link element marked content = %v, want one MCID", mcids)
					}
					m := mcids[0]
					if m >= len(pageArr) {
						t.Fatalf("MCID %d is beyond the page's parent-tree array", m)
					}
					if owner, _ := pageArr[m].(Ref); owner.Num != elRef.Num {
						t.Errorf("parent tree maps MCID %d to %v, want the /Link element %d", m, pageArr[m], elRef.Num)
					}
					bdc := fmt.Sprintf("/Link << /MCID %d >> BDC", m)
					if !bytes.Contains(content, []byte(bdc)) {
						t.Errorf("content stream has no %q", bdc)
					}
					// The /P lists its own text, then the link, then the rest.
					pk := pdfuaKids(r, parent)
					if len(pk) < 3 {
						t.Errorf("/P kids = %v, want text, /Link, text", pk)
					}
					if got := decodeTextString(contents); got != "https://example.com/x" {
						t.Errorf("link /Contents = %q", got)
					}
				case "Highlight":
					nHighlights++
					if pdfuaRole(r, el) != "Annot" {
						t.Errorf("highlight is in /%s, want /Annot", pdfuaRole(r, el))
					}
					if len(mcids) != 0 {
						t.Errorf("/Annot element has marked content %v", mcids)
					}
					if pdfuaRole(r, parent) == "Document" {
						t.Errorf("highlight over a word sits at the top level, not next to its text")
					}
				default:
					t.Errorf("unexpected /%s annotation", sub)
				}
			}
			if nLinks != 1 || nHighlights == 0 {
				t.Fatalf("got %d links and %d highlights", nLinks, nHighlights)
			}
			// Every parent-tree key below /ParentTreeNextKey is accounted for.
			for k := range parents {
				if k >= nextKey {
					t.Errorf("/ParentTree key %d >= /ParentTreeNextKey %d", k, nextKey)
				}
			}
			if len(parents) != len(seenKeys) {
				t.Errorf("/ParentTree has %d keys, want %d (page + annotations)", len(parents), len(seenKeys))
			}
			// The text still reads in order.
			txt, err := r.PageText(0)
			if err != nil || !strings.Contains(txt, "Visit https://example.com/x now") {
				t.Errorf("page text = %q, %v", txt, err)
			}
		})
	}
}

// pdfuaRules collects the rule/message pairs CheckPDFUA reports.
func pdfuaRules(issues []PDFUAIssue) string {
	var b strings.Builder
	for _, iss := range issues {
		b.WriteString(iss.String())
		b.WriteString("\n")
	}
	return b.String()
}

// pdfuaFindAnnot returns the reference and dictionary of the first
// annotation of subtype sub on page 0.
func pdfuaFindAnnot(t *testing.T, r *Reader, sub Name) (Ref, Dict) {
	t.Helper()
	for _, entry := range arrayOf(r, r.pages[0].dict["Annots"]) {
		ref, ok := entry.(Ref)
		if !ok {
			continue
		}
		if ad, ok := r.resolve(ref).(Dict); ok && r.resolve(ad["Subtype"]) == sub {
			return ref, ad
		}
	}
	t.Fatalf("no /%s annotation", sub)
	return Ref{}, nil
}

// pdfuaUpdate applies edit to the converter output as an incremental update
// and returns CheckPDFUA's report on the result.
func pdfuaUpdate(t *testing.T, base []byte, edit func(u *Updater, r *Reader)) string {
	t.Helper()
	r := NewReaderOrFail(t, base)
	u := Update(r)
	edit(u, r)
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatalf("incremental update: %v", err)
	}
	return pdfuaRules(NewReaderOrFail(t, buf.Bytes()).CheckPDFUA())
}

// Regression: CheckPDFUA used to call a file with untagged annotations
// verified.
func TestCheckPDFUAReportsUntaggedAnnotations(t *testing.T) {
	base, _ := pdfuaAnnotConvert(t, false)
	if got := pdfuaRules(NewReaderOrFail(t, base).CheckPDFUA()); got != "" {
		t.Fatalf("baseline converter output is not clean:\n%s", got)
	}

	cases := []struct {
		name string
		edit func(u *Updater, r *Reader)
		want []string // substrings of the report; nil means a clean report
	}{
		{
			name: "link without StructParent",
			edit: func(u *Updater, r *Reader) {
				ref, ad := pdfuaFindAnnot(t, r, "Link")
				ad = cloneDict(ad)
				delete(ad, "StructParent")
				if err := u.SetObject(ref, ad); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"[Annot] /Link annotation", "no /StructParent"},
		},
		{
			name: "highlight without StructParent",
			edit: func(u *Updater, r *Reader) {
				ref, ad := pdfuaFindAnnot(t, r, "Highlight")
				ad = cloneDict(ad)
				delete(ad, "StructParent")
				if err := u.SetObject(ref, ad); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"[Annot] /Highlight annotation", "no /StructParent"},
		},
		{
			name: "highlight added after conversion",
			edit: func(u *Updater, r *Reader) {
				pg, err := u.Page(0)
				if err != nil {
					t.Fatal(err)
				}
				pg.AddHighlight(60, 60, 80, 20, "added later", NoteOptions{})
			},
			want: []string{"[Annot] /Highlight annotation", "no /StructParent"},
		},
		{
			name: "link added after conversion",
			edit: func(u *Updater, r *Reader) {
				pg, err := u.Page(0)
				if err != nil {
					t.Fatal(err)
				}
				pg.LinkURL(60, 300, 80, 20, "https://example.org/")
			},
			// Not tagged, and no alternate description either.
			want: []string{"[Annot] /Link annotation", "no /StructParent", "[Link] /Link annotation", "/Contents"},
		},
		{
			name: "StructParent pointing at another annotation's element",
			edit: func(u *Updater, r *Reader) {
				_, hl := pdfuaFindAnnot(t, r, "Highlight")
				ref, ad := pdfuaFindAnnot(t, r, "Link")
				ad = cloneDict(ad)
				ad["StructParent"] = hl["StructParent"]
				if err := u.SetObject(ref, ad); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"no /OBJR referring to it"},
		},
		{
			name: "link element retagged as Span",
			edit: func(u *Updater, r *Reader) {
				_, ad := pdfuaFindAnnot(t, r, "Link")
				parents, _ := pdfuaParentTree(t, r)
				key, _ := toInt(r.resolve(ad["StructParent"]))
				elRef, ok := parents[key].(Ref)
				if !ok {
					t.Fatalf("/ParentTree entry %d is %T", key, parents[key])
				}
				el := cloneDict(r.resolve(elRef).(Dict))
				el["S"] = Name("Span")
				if err := u.SetObject(elRef, el); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"[Link] /Link annotation", "/Span structure element, not /Link"},
		},
		{
			name: "link without Contents",
			edit: func(u *Updater, r *Reader) {
				ref, ad := pdfuaFindAnnot(t, r, "Link")
				ad = cloneDict(ad)
				delete(ad, "Contents")
				if err := u.SetObject(ref, ad); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"[Link] /Link annotation", "missing a /Contents"},
		},
		{
			name: "StructParent missing from the ParentTree",
			edit: func(u *Updater, r *Reader) {
				ref, ad := pdfuaFindAnnot(t, r, "Highlight")
				ad = cloneDict(ad)
				ad["StructParent"] = int64(9999)
				if err := u.SetObject(ref, ad); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"/StructParent 9999, which the /ParentTree does not map"},
		},
		{
			name: "page without Tabs",
			edit: func(u *Updater, r *Reader) {
				if err := u.SetPageEntry(0, "Tabs", nil); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"[Tabs]"},
		},
		{
			// §7.18.1 exempts popups, hidden annotations and annotations
			// outside the page.
			name: "untagged popup, hidden and off-page annotations",
			edit: func(u *Updater, r *Reader) {
				popup := u.AddObject(Dict{"Type": Name("Annot"), "Subtype": Name("Popup"),
					"Rect": Array{int64(10), int64(10), int64(100), int64(60)}})
				hidden := u.AddObject(Dict{"Type": Name("Annot"), "Subtype": Name("Square"),
					"F": int64(2), "Rect": Array{int64(10), int64(10), int64(100), int64(60)}})
				off := u.AddObject(Dict{"Type": Name("Annot"), "Subtype": Name("Square"),
					"Rect": Array{int64(-300), int64(-300), int64(-200), int64(-200)}})
				annots := append(Array{}, arrayOf(r, r.pages[0].dict["Annots"])...)
				annots = append(annots, popup, hidden, off)
				if err := u.SetPageEntry(0, "Annots", annots); err != nil {
					t.Fatal(err)
				}
			},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pdfuaUpdate(t, base, tc.edit)
			if tc.want == nil {
				if got != "" {
					t.Errorf("CheckPDFUA reported exempt annotations:\n%s", got)
				}
				return
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("CheckPDFUA report lacks %q:\n%s", w, got)
				}
			}
		})
	}
}

// The writer tags every kind of annotation a tagged document carries, not
// only detected links: an internal link laid over a paragraph (as the
// converter's footnote and contents links are), markup without /Contents,
// imported annotation dictionaries, held directly or as objects, and form
// widgets.
func TestPDFUAWriterTagsOtherAnnotations(t *testing.T) {
	doc := New()
	doc.SetInfo(Info{Title: "Annotations"})
	doc.docLang = "en"
	doc.SetPDFUA(true)
	p := doc.AddPageSize(Letter)
	p.op("/P << /MCID 0 >> BDC 0 0 1 rg 50 600 300 50 re f EMC")
	doc.structElems = append(doc.structElems, docStructElem{role: "P", page: p, mcid: 0})
	p.tagRects = map[int][4]float64{0: {50, 142, 350, 192}} // top-left origin
	p.nextMCID = 1

	p.LinkPage(60, 150, 100, 20, p, 400) // over the paragraph
	// A link the converter could not cut out of its line's glyphs: the
	// paragraph lists its /Link element, holding only the annotation,
	// after the text.
	p.LinkURL(500, 700, 40, 10, "https://example.com/rtl")
	p.tagKids = map[int][]structKid{0: {{mcid: 0, link: -1}, {mcid: -1, link: 1}}}
	p.AddSquareAnnotation(400, 500, 50, 50, "", NoteOptions{}) // no text below it
	p.rawAnnots = append(p.rawAnnots, Dict{
		"Type": Name("Annot"), "Subtype": Name("Text"),
		"Rect": Array{int64(300), int64(300), int64(320), int64(320)},
	})
	doc.raw = append(doc.raw, Dict{
		"Type": Name("Annot"), "Subtype": Name("Link"),
		"Rect": Array{int64(70), int64(610), int64(200), int64(630)},
		"A":    Dict{"S": Name("URI"), "URI": String("https://example.net/")},
	})
	p.rawAnnots = append(p.rawAnnots, rawRef(len(doc.raw)-1))
	if err := p.AddTextField("name", 60, 300, 150, 20, FieldOptions{}); err != nil {
		t.Fatal(err)
	}

	out := docBytes(t, doc)
	if again := docBytes(t, doc); !bytes.Equal(out, again) {
		t.Errorf("a second WriteTo wrote different bytes")
	}
	r := NewReaderOrFail(t, out)
	for _, iss := range r.CheckPDFUA() {
		switch iss.Rule {
		case "Annot", "Link", "Form", "Tabs":
			t.Errorf("CheckPDFUA: %v", iss)
		}
	}

	parents, nextKey := pdfuaParentTree(t, r)
	wantRole := map[Name]string{"Link": "Link", "Square": "Annot", "Text": "Annot", "Widget": "Form"}
	wantParent := map[Name]string{"Square": "Document", "Text": "Document", "Widget": "Document"}
	got := map[Name]int{}
	for _, entry := range arrayOf(r, r.pages[0].dict["Annots"]) {
		ref, ok := entry.(Ref)
		if !ok {
			t.Fatalf("annotation %v is not an indirect object", entry)
		}
		ad := r.resolve(ref).(Dict)
		sub, _ := r.resolve(ad["Subtype"]).(Name)
		got[sub]++
		key, ok := toInt(r.resolve(ad["StructParent"]))
		if !ok || key < len(r.pages) || key >= nextKey {
			t.Fatalf("/%s /StructParent = %v (pages %d, next key %d)", sub, ad["StructParent"], len(r.pages), nextKey)
		}
		el := r.resolve(parents[key]).(Dict)
		if !structElemRefersTo(r, el, ref.Num) {
			t.Errorf("/%s element has no /OBJR to it", sub)
		}
		if role := pdfuaRole(r, el); role != wantRole[sub] {
			t.Errorf("/%s annotation is in /%s, want /%s", sub, role, wantRole[sub])
		}
		parent := pdfuaRole(r, r.resolve(el["P"]).(Dict))
		want := wantParent[sub]
		if sub == "Link" {
			want = "P" // over the paragraph, or listed in it
		}
		if kids := pdfuaKids(r, el); len(kids) != 1 {
			t.Errorf("/%s element kids = %v, want only the /OBJR", sub, kids)
		}
		if parent != want {
			t.Errorf("/%s element sits in /%s, want /%s", sub, parent, want)
		}
		if sub != "Widget" {
			if c, _ := r.resolve(ad["Contents"]).(String); len(c) == 0 {
				t.Errorf("/%s annotation has no /Contents", sub)
			}
		}
	}
	if got["Link"] != 3 || got["Square"] != 1 || got["Text"] != 1 || got["Widget"] != 1 {
		t.Errorf("annotations written: %v", got)
	}
	if tabs, _ := r.resolve(r.pages[0].dict["Tabs"]).(Name); tabs != "S" {
		t.Errorf("page /Tabs = %v", r.pages[0].dict["Tabs"])
	}
}

// A link's text is cut out of a line only where the line's glyph runs spell
// the text the link detector measured.
func TestLineLinkSplitCuts(t *testing.T) {
	line := "Visit https://a.example/x or www.b.example"
	r1 := lineLinkRange{start: 6, end: 25, text: "https://a.example/x", fromSpans: true, link: 0}
	r2 := lineLinkRange{start: 29, end: 42, text: "www.b.example", fromSpans: true, link: 1}
	if line[r1.start:r1.end] != r1.text || line[r2.start:r2.end] != r2.text {
		t.Fatal("fixture offsets")
	}
	split := &lineLinkSplit{ranges: []lineLinkRange{r2, r1}}
	if cuts := split.cutsFor(true, line); len(cuts) != 2 || cuts[0].link != 0 || cuts[1].link != 1 {
		t.Errorf("cuts = %+v, want both links in line order", cuts)
	}
	if cuts := split.cutsFor(false, line); cuts != nil {
		t.Errorf("reordered glyph runs (RTL, scripts) must not be cut: %+v", cuts)
	}
	if cuts := split.cutsFor(true, "Visit  https://a.example/x or www.b.example"); cuts != nil {
		t.Errorf("text that differs from the measured line must not be cut: %+v", cuts)
	}
	words := &lineLinkSplit{ranges: []lineLinkRange{{start: 6, end: 25, text: r1.text, link: 0}}}
	if cuts := words.cutsFor(true, line); cuts != nil {
		t.Errorf("links measured from words must not be cut: %+v", cuts)
	}
}

// A mail link's description survives PII redaction, which scrubs the
// address out of every string in the file, as more than an empty string.
func TestDetectedLinkContents(t *testing.T) {
	for _, tc := range []struct {
		lk   detectedLink
		want string
	}{
		{detectedLink{URL: "https://example.com/x", text: "https://example.com/x"}, "https://example.com/x"},
		{detectedLink{URL: "https://www.example.org/demo", text: "www.example.org/demo"}, "www.example.org/demo"},
		{detectedLink{URL: "mailto:support@gopdf.dev", text: "support@gopdf.dev"}, "Email support@gopdf.dev"},
		{detectedLink{URL: "mailto:support@gopdf.dev", text: "mailto:support@gopdf.dev"}, "Email support@gopdf.dev"},
		{detectedLink{URL: "https://example.com/"}, "https://example.com/"},
	} {
		if got := detectedLinkContents(tc.lk); got != tc.want {
			t.Errorf("detectedLinkContents(%+v) = %q, want %q", tc.lk, got, tc.want)
		}
	}
}
