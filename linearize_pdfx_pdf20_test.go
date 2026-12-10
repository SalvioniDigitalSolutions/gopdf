package gopdf

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinearizeAgainstQPDF(t *testing.T) {
	// Build a 3-page PDF sharing Helvetica across all 3 pages plus outlines & info,
	// linearize it via Document.Linearize, and verify both with gopdf's Reader AND
	// qpdf --check-linearization!
	doc := New()
	doc.Linearize = true
	doc.SetInfo(Info{Title: "Linearized Multi-Page Document", Author: "gopdf"})
	p1 := doc.AddPage()
	p1.SetFont(Helvetica, 14)
	p1.Text(72, 72, "Page One Content")
	p2 := doc.AddPage()
	p2.SetFont(Helvetica, 14)
	p2.Text(72, 72, "Page Two Content")
	p3 := doc.AddPage()
	p3.SetFont(Helvetica, 14)
	p3.Text(72, 72, "Page Three Content")
	doc.AddOutline(nil, "Page 1", p1, 72)
	doc.AddOutline(nil, "Page 2", p2, 72)
	doc.AddOutline(nil, "Page 3", p3, 72)

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)
	if !r.IsLinearized() {
		t.Fatal("IsLinearized() = false, want true")
	}
	if r.NumPages() != 3 {
		t.Fatalf("NumPages = %d, want 3", r.NumPages())
	}
	for i, want := range []string{"Page One", "Page Two", "Page Three"} {
		txt, err := r.PageText(i)
		if err != nil {
			t.Fatalf("PageText(%d): %v", i, err)
		}
		if !strings.Contains(txt, want) {
			t.Errorf("page %d text = %q, want %q", i, txt, want)
		}
	}

	// Validate strictly with qpdf --check-linearization when installed.
	if qpdf, err := exec.LookPath("qpdf"); err == nil {
		tmp := t.TempDir()
		pdfPath := filepath.Join(tmp, "lin.pdf")
		if err := os.WriteFile(pdfPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(qpdf, "--check-linearization", pdfPath).CombinedOutput()
		if err != nil {
			t.Fatalf("qpdf --check-linearization failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "no linearization errors") {
			t.Errorf("qpdf --check-linearization output:\n%s", string(out))
		}
	}

	// Also verify Linearize(r, w) on an existing non-linearized single-page PDF.
	plain := New()
	pp := plain.AddPage()
	pp.SetFont(Courier, 12)
	pp.Text(50, 50, "Single Page Linearized")
	rPlain := NewReaderOrFail(t, docBytes(t, plain))
	if rPlain.IsLinearized() {
		t.Error("plain doc unexpectedly reported IsLinearized() = true")
	}
	var linBuf bytes.Buffer
	if err := Linearize(rPlain, &linBuf); err != nil {
		t.Fatalf("Linearize(single): %v", err)
	}
	rLin := NewReaderOrFail(t, linBuf.Bytes())
	if !rLin.IsLinearized() {
		t.Error("single-page linearized doc reported IsLinearized() = false")
	}
	if qpdf, err := exec.LookPath("qpdf"); err == nil {
		tmp := t.TempDir()
		pdfPath := filepath.Join(tmp, "single.pdf")
		if err := os.WriteFile(pdfPath, linBuf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(qpdf, "--check-linearization", pdfPath).CombinedOutput()
		if err != nil {
			t.Fatalf("qpdf --check-linearization (single page) failed: %v\n%s", err, string(out))
		}
	}
}

func TestPDFXAuthoringAndChecker(t *testing.T) {
	// 1. Clean PDF/X-1a document (CMYK + Type 3 font, no transparency).
	doc := New()
	doc.SetInfo(Info{Title: "Press Brochure"})
	doc.SetPDFX(PDFX1a, "CGATS TR 001")
	t3 := doc.NewType3Font("PressT3", 1000)
	t3.AddMaskGlyph('X', 600, func(g *Page) { g.Rect(100, 100, 400, 700, Fill) })
	p := doc.AddPage()
	p.SetFillCMYK(0, 1, 1, 0)
	p.Rect(72, 72, 100, 50, Fill)
	p.SetFont(t3.Font(), 18)
	p.Text(72, 160, "X")

	raw := docBytes(t, doc)
	r := NewReaderOrFail(t, raw)
	if issues := r.CheckPDFX(PDFX1a); len(issues) != 0 {
		t.Errorf("expected 0 PDF/X-1a issues, got %+v", issues)
	}
	if issues := r.CheckPDFX(PDFX4); len(issues) != 0 {
		t.Errorf("expected 0 PDF/X-4 issues, got %+v", issues)
	}

	// 2. PDF/X-1a refuses transparency at WriteTo time.
	badX1a := New()
	badX1a.SetPDFX(PDFX1a, "")
	bp := badX1a.AddPage()
	bp.SetAlpha(0.5, 1)
	bp.Rect(10, 10, 50, 50, Fill)
	if _, err := badX1a.WriteTo(&bytes.Buffer{}); err == nil {
		t.Error("expected PDF/X-1a WriteTo to reject transparency")
	}

	// 3. PDF/X-4 allows transparency and passes CheckPDFX(PDFX4), while CheckPDFX(PDFX1a) flags it.
	x4 := New()
	x4.SetInfo(Info{Title: "Modern Press"})
	x4.SetPDFX(PDFX4, "FOGRA39")
	xp := x4.AddPage()
	xp.SetAlpha(0.5, 1)
	xp.SetFillCMYK(1, 0, 0, 0)
	xp.Rect(20, 20, 80, 80, Fill)
	rx4 := NewReaderOrFail(t, docBytes(t, x4))
	if issues := rx4.CheckPDFX(PDFX4); len(issues) != 0 {
		t.Errorf("expected 0 PDF/X-4 issues, got %+v", issues)
	}
	if issues := rx4.CheckPDFX(PDFX1a); len(issues) == 0 {
		t.Error("expected PDF/X-1a checker to flag transparency on PDF/X-4 doc")
	}
}

func TestPDF20Features(t *testing.T) {
	doc := New()
	doc.Compress = false
	doc.SetPDF20()
	doc.SetInfo(Info{Title: "Café — PDF 2.0 Résumé 日本語", Author: "Renée"})
	doc.EnableTagging("fr-FR")
	doc.AddNamespace("http://iso.org/pdf2/ssn")

	// Catalog Associated File (/AF)
	doc.AttachAssociated("data.csv", []byte("a,b\n1,2\n"), "text/csv", AFData, "Source dataset")

	p1 := doc.AddPage()
	p1.SetFont(Helvetica, 12)
	p1.SetBlackPointCompensation("ON")
	p1.BeginTag("P", TagOptions{Namespace: "http://iso.org/pdf2/ssn", ActualText: "Chapter 1"})
	p1.Text(72, 72, "Chapter 1")
	p1.EndTag()

	// Page-level Associated File (/AF) and Page-level OutputIntent
	p1.AttachAssociated("note.txt", []byte("page 1 notes"), "text/plain", AFSupplement, "Page note")
	icc := buildSyntheticSRGBICC(false)
	p1.SetOutputIntent(OutputIntent{
		Subtype:                   "GTS_PDFX",
		OutputConditionIdentifier: "sRGB",
		OutputCondition:           "Page 1 sRGB",
		RegistryName:              "http://www.color.org",
		Info:                      "Page 1 Intent",
		ICCProfile:                icc,
		ICCComponents:             3,
	})

	p2 := doc.AddPage()
	p2.SetFont(Helvetica, 12)
	p2.Text(72, 72, "Chapter 2")

	// Document Parts (/DPartRoot)
	doc.SetDParts([]DPart{
		{StartPage: 0, EndPage: 0, Metadata: map[string]string{"Section": "Cover", "Recipient": "Alice"}},
		{StartPage: 1, EndPage: 1, Metadata: map[string]string{"Section": "Body", "Recipient": "Bob"}},
	})

	raw := docBytes(t, doc)
	if !bytes.HasPrefix(raw, []byte("%PDF-2.0")) {
		t.Fatalf("header = %q, want %%PDF-2.0", raw[:16])
	}
	// Verify UTF-8 BOM hex string was emitted for Title!
	if !bytes.Contains(raw, []byte("<EFBBBF")) {
		t.Error("expected PDF 2.0 UTF-8 BOM (<EFBBBF...) string in output")
	}

	r := NewReaderOrFail(t, raw)
	// UTF-8 BOM strings decode cleanly back to Unicode.
	info := r.Info()
	if info.Title != "Café — PDF 2.0 Résumé 日本語" || info.Author != "Renée" {
		t.Errorf("PDF 2.0 Info = %+v", info)
	}
	// Associated files on catalog and page 0.
	catAF := r.AssociatedFiles()
	if len(catAF) != 1 || catAF[0].Name != "data.csv" || catAF[0].Relationship != AFData {
		t.Fatalf("AssociatedFiles = %+v", catAF)
	}
	if d, err := catAF[0].Data(); err != nil || string(d) != "a,b\n1,2\n" {
		t.Errorf("catalog AF data = %q, err=%v", string(d), err)
	}
	pgAF, err := r.PageAssociatedFiles(0)
	if err != nil || len(pgAF) != 1 || pgAF[0].Name != "note.txt" || pgAF[0].Relationship != AFSupplement {
		t.Fatalf("PageAssociatedFiles(0) = %+v, err=%v", pgAF, err)
	}
	// Page-level OutputIntents.
	ois, err := r.PageOutputIntents(0)
	if err != nil || len(ois) != 1 || ois[0].OutputConditionIdentifier != "sRGB" || len(ois[0].ICCProfile) != len(icc) {
		t.Fatalf("PageOutputIntents(0) = %+v, err=%v", ois, err)
	}
	// Document Parts (/DPartRoot).
	dparts := r.DParts()
	if len(dparts) != 2 || dparts[0].StartPage != 0 || dparts[0].Metadata["Recipient"] != "Alice" ||
		dparts[1].StartPage != 1 || dparts[1].Metadata["Section"] != "Body" {
		t.Errorf("DParts = %+v", dparts)
	}
	// Structure Namespace (/NS).
	tree := r.Structure()
	if len(tree) != 1 || len(tree[0].Children) != 1 || tree[0].Children[0].Namespace != "http://iso.org/pdf2/ssn" {
		t.Errorf("Structure namespace mismatch: %+v", tree)
	}
}

func TestCrossPageParagraphFlowAndReflow(t *testing.T) {
	// 1. Document.FlowParagraphs flows long text across multiple short pages automatically.
	doc := New()
	doc.SetPageSize(PageSize{W: 300, H: 160})
	longText := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 25)
	pages := doc.FlowParagraphs(30, 40, 240, 30, 16, Helvetica, 11, longText)
	if len(pages) < 2 {
		t.Fatalf("expected FlowParagraphs to span >= 2 pages, got %d", len(pages))
	}
	rFlow := NewReaderOrFail(t, docBytes(t, doc))
	if rFlow.NumPages() != len(pages) {
		t.Fatalf("NumPages = %d, want %d", rFlow.NumPages(), len(pages))
	}
	var allText strings.Builder
	for i := 0; i < rFlow.NumPages(); i++ {
		txt, err := rFlow.PageText(i)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(txt) == "" {
			t.Errorf("flowed page %d is empty", i)
		}
		allText.WriteString(txt)
		allText.WriteByte(' ')
	}
	if strings.Count(allText.String(), "fox") < 20 {
		t.Errorf("expected all repeated prose across pages, got %d occurrences of 'fox'", strings.Count(allText.String(), "fox"))
	}

	// 2. Updater.ReplaceTextFlowAcrossPages replaces a short paragraph near the bottom
	// of a short page with a long paragraph and spills overflow onto a continuation page!
	srcDoc := New()
	sp := srcDoc.AddPageSize(PageSize{W: 300, H: 150})
	sp.SetFont(Helvetica, 11)
	sp.Text(30, 90, "Short intro line here.")
	sp.Text(30, 106, "REPLACE_ME_TOKEN end.")
	rSrc := NewReaderOrFail(t, docBytes(t, srcDoc))

	u := Update(rSrc)
	longReplacement := strings.Repeat("expanded continuation clause ", 18)
	added, err := u.ReplaceTextFlowAcrossPages(0, "REPLACE_ME_TOKEN", longReplacement, FlowAcrossPagesOptions{
		BottomMargin: 30,
		TopMargin:    40,
		Font:         Helvetica,
		FontSize:     11,
		LineHeight:   16,
	})
	if err != nil {
		t.Fatalf("ReplaceTextFlowAcrossPages: %v", err)
	}
	if added < 1 {
		t.Fatalf("expected >= 1 continuation page added, got %d", added)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	rOut := NewReaderOrFail(t, out.Bytes())
	if rOut.NumPages() != 1+added {
		t.Fatalf("NumPages = %d, want %d", rOut.NumPages(), 1+added)
	}
	p0Text, err := rOut.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	p1Text, err := rOut.PageText(1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p0Text, "Short intro") || !strings.Contains(p0Text, "expanded") {
		t.Errorf("page 0 text = %q", p0Text)
	}
	if !strings.Contains(p1Text, "continuation") {
		t.Errorf("continuation page 1 text = %q, want overflow prose", p1Text)
	}
}
