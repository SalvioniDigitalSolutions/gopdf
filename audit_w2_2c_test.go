package gopdf

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"testing"
)

// buildRawPDF constructs a minimal valid classic-xref PDF from numbered object
// bodies (1-based) with optional custom object generations and root object num.
func buildRawPDF(rootNum int, objs []struct {
	num, gen int
	body     string
}) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")
	maxNum := 0
	for _, o := range objs {
		if o.num > maxNum {
			maxNum = o.num
		}
	}
	offsets := make(map[int]int, len(objs))
	gens := make(map[int]int, len(objs))
	for _, o := range objs {
		offsets[o.num] = buf.Len()
		gens[o.num] = o.gen
		fmt.Fprintf(&buf, "%d %d obj\n%s\nendobj\n", o.num, o.gen, o.body)
	}
	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", maxNum+1)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= maxNum; i++ {
		if off, ok := offsets[i]; ok {
			fmt.Fprintf(&buf, "%010d %05d n \n", off, gens[i])
		} else {
			buf.WriteString("0000000000 65535 f \n")
		}
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d %d R >>\nstartxref\n%d\n%%%%EOF\n",
		maxNum+1, rootNum, gens[rootNum], xrefOff)
	return buf.Bytes()
}

func countActionTree(a *Action) int {
	if a == nil {
		return 0
	}
	n := 1
	for i := range a.Next {
		n += countActionTree(&a.Next[i])
	}
	return n
}

func countRenditionTree(r Rendition) int {
	n := 1
	for _, sub := range r.SubRenditions {
		n += countRenditionTree(sub)
	}
	return n
}

// Finding [119]: Cyclic and DAG /Next action chains must be bounded by visited
// tracking and total action-node budget.
func TestAudit119_ParseActionCycleAndDAGBudget(t *testing.T) {
	t.Run("self_cycle_single_dict", func(t *testing.T) {
		raw := buildRawPDF(1, []struct {
			num, gen int
			body     string
		}{
			{1, 0, "<< /Type /Catalog /Pages 2 0 R /OpenAction 4 0 R >>"},
			{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
			{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"},
			{4, 0, "<< /Type /Action /S /Named /N /NextPage /Next 4 0 R >>"},
		})
		r := NewReaderOrFail(t, raw)
		act, _ := r.OpenAction()
		if act == nil || act.Type != "Named" {
			t.Fatalf("OpenAction = %+v, want Named", act)
		}
		if len(act.Next) != 0 {
			t.Fatalf("self-cycle should break immediately, got Next len=%d", len(act.Next))
		}
	})

	t.Run("self_cycle_fanout_array", func(t *testing.T) {
		refs := strings.TrimSpace(strings.Repeat("4 0 R ", 16))
		raw := buildRawPDF(1, []struct {
			num, gen int
			body     string
		}{
			{1, 0, "<< /Type /Catalog /Pages 2 0 R /OpenAction 4 0 R >>"},
			{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
			{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"},
			{4, 0, "<< /Type /Action /S /URI /URI (https://example.invalid) /Next [" + refs + "] >>"},
		})
		r := NewReaderOrFail(t, raw)
		act, _ := r.OpenAction()
		if act == nil {
			t.Fatal("OpenAction returned nil")
		}
		if total := countActionTree(act); total != 1 {
			t.Fatalf("self-cycle array produced %d action nodes, want 1", total)
		}
	})

	t.Run("8_level_dag_fanout_budget", func(t *testing.T) {
		objs := []struct {
			num, gen int
			body     string
		}{
			{1, 0, "<< /Type /Catalog /Pages 2 0 R /OpenAction 4 0 R >>"},
			{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
			{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"},
		}
		for lvl := 0; lvl < 8; lvl++ {
			num := 4 + lvl
			nextNum := num + 1
			nextRefs := strings.TrimSpace(strings.Repeat(fmt.Sprintf("%d 0 R ", nextNum), 16))
			objs = append(objs, struct {
				num, gen int
				body     string
			}{num, 0, "<< /Type /Action /S /Named /N /NextPage /Next [" + nextRefs + "] >>"})
		}
		objs = append(objs, struct {
			num, gen int
			body     string
		}{12, 0, "<< /Type /Action /S /Named /N /LastPage >>"})

		r := NewReaderOrFail(t, buildRawPDF(1, objs))
		act, _ := r.OpenAction()
		if act == nil {
			t.Fatal("OpenAction returned nil")
		}
		if total := countActionTree(act); total > maxActionNodes {
			t.Fatalf("DAG expanded to %d action nodes, exceeds budget %d", total, maxActionNodes)
		}
	})
}

// Finding [120]: Cyclic and DAG /SR selector renditions must be bounded by
// visited-Ref tracking and total rendition budget.
func TestAudit120_ParseRenditionCycleAndDAGBudget(t *testing.T) {
	t.Run("self_cycle_selector", func(t *testing.T) {
		refs := strings.TrimSpace(strings.Repeat("5 0 R ", 25))
		raw := buildRawPDF(1, []struct {
			num, gen int
			body     string
		}{
			{1, 0, "<< /Type /Catalog /Pages 2 0 R /Names << /Renditions 4 0 R >> >>"},
			{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
			{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"},
			{4, 0, "<< /Names [(boom) 5 0 R] >>"},
			{5, 0, "<< /Type /Rendition /S /SR /N (Loop) /R [" + refs + "] >>"},
		})
		r := NewReaderOrFail(t, raw)
		rens := r.Renditions()
		ren, ok := rens["boom"]
		if !ok {
			t.Fatalf("missing boom rendition: %+v", rens)
		}
		if total := countRenditionTree(ren); total != 1 {
			t.Fatalf("cyclic SR expanded to %d nodes, want 1", total)
		}
	})

	t.Run("6_level_dag_with_leaf_stream", func(t *testing.T) {
		payload := bytes.Repeat([]byte("A"), 2048)
		comp, err := flateCompress(payload)
		if err != nil {
			t.Fatal(err)
		}
		objs := []struct {
			num, gen int
			body     string
		}{
			{1, 0, "<< /Type /Catalog /Pages 2 0 R /Names << /Renditions 4 0 R >> >>"},
			{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
			{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"},
			{4, 0, "<< /Names [(dag) 5 0 R] >>"},
		}
		for lvl := 0; lvl < 6; lvl++ {
			num := 5 + lvl
			nextNum := num + 1
			refs := strings.TrimSpace(strings.Repeat(fmt.Sprintf("%d 0 R ", nextNum), 25))
			objs = append(objs, struct {
				num, gen int
				body     string
			}{num, 0, "<< /Type /Rendition /S /SR /R [" + refs + "] >>"})
		}
		// Leaf MR at obj 11 -> Filespec 12 -> Flate EmbeddedFile 13
		objs = append(objs,
			struct {
				num, gen int
				body     string
			}{11, 0, "<< /Type /Rendition /S /MR /N (Leaf) /C << /Type /MediaClip /S /MCD /D 12 0 R >> >>"},
			struct {
				num, gen int
				body     string
			}{12, 0, "<< /Type /Filespec /F (clip.bin) /UF (clip.bin) /EF << /F 13 0 R /UF 13 0 R >> >>"},
			struct {
				num, gen int
				body     string
			}{13, 0, fmt.Sprintf("<< /Type /EmbeddedFile /Filter /FlateDecode /Length %d >>\nstream\n%s\nendstream", len(comp), string(comp))},
		)

		r := NewReaderOrFail(t, buildRawPDF(1, objs))
		rens := r.Renditions()
		ren, ok := rens["dag"]
		if !ok {
			t.Fatalf("missing dag rendition")
		}
		// With visited-Ref tracking, each level (5..11) is visited exactly once -> 7 nodes.
		if total := countRenditionTree(ren); total > 7 {
			t.Fatalf("DAG expanded to %d nodes, want <= 7", total)
		}
	})
}

// Findings [121] & [131]: Cyclic and binary-DAG /Kids in Reader.nameTree must
// visit each indirect node at most once and stay bounded.
func TestAudit121_131_NameTreeCycleAndDAGDoS(t *testing.T) {
	t.Run("self_cycle_double_kid", func(t *testing.T) {
		raw := buildRawPDF(1, []struct {
			num, gen int
			body     string
		}{
			{1, 0, "<< /Type /Catalog /Pages 2 0 R /Names << /Dests 4 0 R /EmbeddedFiles 4 0 R /Renditions 4 0 R /AlternatePresentations 4 0 R >> >>"},
			{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
			{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"},
			{4, 0, "<< /Kids [4 0 R 4 0 R] /Names [(k) [3 0 R /Fit]] >>"},
		})
		r := NewReaderOrFail(t, raw)
		dests := r.NamedDestinations()
		if len(dests) != 1 || dests["k"].Page != 0 {
			t.Fatalf("NamedDestinations = %+v, want single entry k -> page 0", dests)
		}
		_ = r.Attachments()
		_ = r.Renditions()
		_ = r.AlternatePresentations()
		_ = r.Outlines()
	})

	t.Run("32_level_binary_dag", func(t *testing.T) {
		objs := []struct {
			num, gen int
			body     string
		}{
			{1, 0, "<< /Type /Catalog /Pages 2 0 R /Names << /Dests 4 0 R >> >>"},
			{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
			{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"},
		}
		for lvl := 0; lvl < 32; lvl++ {
			num := 4 + lvl
			next := num + 1
			objs = append(objs, struct {
				num, gen int
				body     string
			}{num, 0, fmt.Sprintf("<< /Kids [%d 0 R %d 0 R] >>", next, next)})
		}
		objs = append(objs, struct {
			num, gen int
			body     string
		}{36, 0, "<< /Names [(leaf) [3 0 R /Fit]] >>"})

		r := NewReaderOrFail(t, buildRawPDF(1, objs))
		entries := r.nameTree(r.resolve(r.Catalog()["Names"]).(Dict)["Dests"], 0)
		if len(entries) != 1 || entries[0].key != "leaf" {
			t.Fatalf("32-level binary DAG returned %d entries (%+v), want 1 leaf entry", len(entries), entries)
		}
	})
}

// Findings [122], [137], [146]: Multimedia, Popup, Reply, ActionLink, LinkPage,
// and PrinterMark appearance stream resources on UpdatablePage.
func TestAudit122_137_146_UpdatablePageAnnotsPopupsRepliesLinksAndAPResources(t *testing.T) {
	base := New()
	base.Compress = false
	base.AddPageSize(PageSize{W: 300, H: 400})
	base.AddPageSize(PageSize{W: 300, H: 400})
	r0 := NewReaderOrFail(t, docBytes(t, base))

	u := Update(r0)
	u.SetCompress(false)
	p0, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	p1, err := u.Page(1)
	if err != nil {
		t.Fatal(err)
	}

	pcm := []byte{0x10, 0x20, 0x30, 0x40}
	if err := p0.AddSoundAnnotation(10, 10, 20, 20, SoundObject{
		SamplingRate: 8000, Channels: 1, BitsPerSample: 8, Encoding: "Raw",
		Description: "Beep", Data: pcm,
	}, NoteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := p0.Add3DAnnotation(40, 10, 80, 60, Artwork3D{
		Subtype: "U3D", Description: "Cube", Data: []byte("U3D_PAYLOAD"),
		Views: []View3D{{ExternalName: "Front", CameraOriginDist: 5}},
	}, NoteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := p0.AddRichMediaAnnotation(130, 10, 80, 60, RichMedia{
		Description:       "Demo",
		Assets:            []RichMediaAsset{{Name: "clip.mp4", Data: []byte("MP4DATA")}},
		Configurations:    []RichMediaConfig{{Name: "Main", Subtype: "Video", AssetName: "clip.mp4"}},
		ActivateCondition: "PV",
	}, NoteOptions{}); err != nil {
		t.Fatal(err)
	}
	p0.AddNote(10, 90, "Parent note", NoteOptions{
		Name: "note-root", Author: "Alice", WithPopup: true, Open: true,
	})
	if err := p0.AddReply("note-root", 10, 90, "Reply text", NoteOptions{
		Author: "Bob", State: "Accepted",
	}); err != nil {
		t.Fatal(err)
	}
	p0.AddActionLink(10, 130, 80, 20, Action{
		Type: "GoTo", Dest: &Destination{Page: 1, Fit: "Fit"},
	})
	p0.LinkPage(100, 130, 80, 20, p1.Page, 50)
	p0.AddPrinterMark(10, 170, 100, 30, PrinterMarkOptions{
		MarkName: "ColorBar",
		Draw: func(sub *Page) {
			sub.SetAlpha(0.8, 0.8)
			sub.SetFont(Helvetica, 10)
			sub.Text(4, 16, "MARK")
		},
	})

	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatalf("Updater.WriteTo: %v", err)
	}
	pdfBytes := out.Bytes()
	if bytes.Contains(pdfBytes, []byte(" 0 0 R")) {
		t.Fatalf("updated PDF contains illegal 0 0 R reference:\n%s", pdfBytes)
	}
	verifyXref(t, pdfBytes)

	r := NewReaderOrFail(t, pdfBytes)
	sounds, err := r.PageSounds(0)
	if err != nil || len(sounds) != 1 || !bytes.Equal(sounds[0].Sound.Data, pcm) {
		t.Fatalf("PageSounds = %+v, err=%v", sounds, err)
	}
	a3d, err := r.Page3DAnnotations(0)
	if err != nil || len(a3d) != 1 || string(a3d[0].Artwork.Data) != "U3D_PAYLOAD" {
		t.Fatalf("Page3DAnnotations = %+v, err=%v", a3d, err)
	}
	rms, err := r.PageRichMediaAnnotations(0)
	if err != nil || len(rms) != 1 || len(rms[0].RichMedia.Assets) != 1 || string(rms[0].RichMedia.Assets[0].Data) != "MP4DATA" {
		t.Fatalf("PageRichMediaAnnotations = %+v, err=%v", rms, err)
	}

	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatal(err)
	}
	var gotNote, gotReply, gotGoToLink, gotPrinterMark bool
	for _, a := range annots {
		switch {
		case a.Type == AnnotText && a.Name == "note-root":
			gotNote = true
			if !a.HasPopup || !a.PopupOpen {
				t.Errorf("note-root popup lost: HasPopup=%v PopupOpen=%v", a.HasPopup, a.PopupOpen)
			}
		case a.Type == AnnotText && a.ReplyTo == "note-root":
			gotReply = true
			if a.ReplyType != "R" {
				t.Errorf("reply ReplyType = %q, want R", a.ReplyType)
			}
		case a.Type == AnnotLink && a.Action != nil && a.Action.Type == "GoTo":
			gotGoToLink = true
			if a.Action.Dest == nil || a.Action.Dest.Page != 1 {
				t.Errorf("GoTo link dest = %+v, want page 1", a.Action.Dest)
			}
		case a.Type == AnnotPrinterMark:
			gotPrinterMark = true
		}
	}
	if !gotNote || !gotReply || !gotGoToLink || !gotPrinterMark {
		t.Fatalf("missing expected annotations: note=%v reply=%v goto=%v pm=%v", gotNote, gotReply, gotGoToLink, gotPrinterMark)
	}

	// Verify GoTo link /D[0] is an indirect page Ref (not int) and LinkPage /Dest exists,
	// and PrinterMark appearance Form XObject carries /Resources with /Font and /ExtGState ([146]).
	rawAnnots, _ := r.resolve(r.pages[0].dict["Annots"]).(Array)
	var checkedLinkGoTo, checkedLinkDest, checkedPMRes bool
	for _, entry := range rawAnnots {
		d, ok := r.resolve(entry).(Dict)
		if !ok {
			continue
		}
		if r.resolve(d["Subtype"]) == Name("Link") {
			if act, ok := r.resolve(d["A"]).(Dict); ok && r.resolve(act["S"]) == Name("GoTo") {
				arr, _ := r.resolve(act["D"]).(Array)
				if len(arr) < 2 {
					t.Fatalf("GoTo /D too short: %+v", arr)
				}
				if _, isRef := arr[0].(Ref); !isRef {
					t.Errorf("GoTo link /D[0] has type %T (%v), want Ref", arr[0], arr[0])
				}
				checkedLinkGoTo = true
			}
			if dest, ok := r.resolve(d["Dest"]).(Array); ok && len(dest) >= 2 {
				if _, isRef := dest[0].(Ref); !isRef {
					t.Errorf("LinkPage /Dest[0] has type %T, want Ref", dest[0])
				}
				checkedLinkDest = true
			}
		}
		if r.resolve(d["Subtype"]) == Name("PrinterMark") {
			ap, _ := r.resolve(d["AP"]).(Dict)
			stm, ok := r.resolve(ap["N"]).(*rawStream)
			if !ok {
				t.Fatalf("PrinterMark missing /AP /N stream")
			}
			res, ok := r.resolve(stm.dict["Resources"]).(Dict)
			if !ok {
				t.Fatalf("PrinterMark appearance stream missing /Resources")
			}
			if _, ok := r.resolve(res["Font"]).(Dict); !ok {
				t.Errorf("PrinterMark /Resources missing /Font: %+v", res)
			}
			if _, ok := r.resolve(res["ExtGState"]).(Dict); !ok {
				t.Errorf("PrinterMark /Resources missing /ExtGState: %+v", res)
			}
			checkedPMRes = true
		}
	}
	if !checkedLinkGoTo || !checkedLinkDest || !checkedPMRes {
		t.Fatalf("verification flags: goto=%v dest=%v pmRes=%v", checkedLinkGoTo, checkedLinkDest, checkedPMRes)
	}
}

// Finding [123]: Multiple Updater.SetNamedDestination calls must preserve all
// pre-existing and earlier-added named destinations.
func TestAudit123_UpdaterSetNamedDestinationPreservesAll(t *testing.T) {
	doc := New()
	p0 := doc.AddPage()
	p1 := doc.AddPage()
	doc.AddNamedDestination("orig1", p0, 10)
	doc.AddNamedDestination("orig2", p1, 20)
	r0 := NewReaderOrFail(t, docBytes(t, doc))

	u := Update(r0)
	if err := u.SetNamedDestination("first", 0, 30); err != nil {
		t.Fatal(err)
	}
	if err := u.SetNamedDestination("second", 1, 40); err != nil {
		t.Fatal(err)
	}
	if err := u.SetNamedDestination("orig2", 0, 50); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	dests := r.NamedDestinations()
	if len(dests) != 4 {
		t.Fatalf("got %d named destinations (%+v), want 4", len(dests), dests)
	}
	if dests["orig1"].Page != 0 || dests["orig2"].Page != 0 || dests["first"].Page != 0 || dests["second"].Page != 1 {
		t.Fatalf("unexpected destinations: %+v", dests)
	}
}

// Finding [124]: Updater.SetPageActions must not clobber earlier pending page edits.
func TestAudit124_UpdaterSetPageActionsPreservesPriorEdits(t *testing.T) {
	doc := New()
	doc.AddPageSize(PageSize{W: 400, H: 600})
	r0 := NewReaderOrFail(t, docBytes(t, doc))

	u := Update(r0)
	if err := u.SetPageRotation(0, 90); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageTransition(0, PageTransition{Style: "Fade", Duration: 2}); err != nil {
		t.Fatal(err)
	}
	crop := Box{10, 10, 390, 590}
	if err := u.SetPageBoxes(0, PageBoxes{CropBox: &crop, UserUnit: 2}); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageEntry(0, "CustomKey", Name("KeepMe")); err != nil {
		t.Fatal(err)
	}
	if err := u.SetPageActions(0, &PageActions{
		Open: &Action{Type: "Named", Named: "NextPage"},
	}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	if rot := r.pages[0].rotate; rot != 90 {
		t.Errorf("rotation clobbered: got %d, want 90", rot)
	}
	tr, err := r.PageTransition(0)
	if err != nil || tr == nil || tr.Style != "Fade" {
		t.Errorf("transition clobbered: %+v, err=%v", tr, err)
	}
	pb, err := r.PageBoxes(0)
	if err != nil || pb.CropBox == nil || *pb.CropBox != crop || pb.UserUnit != 2 {
		t.Errorf("page boxes clobbered: %+v, err=%v", pb, err)
	}
	if r.resolve(r.pages[0].dict["CustomKey"]) != Name("KeepMe") {
		t.Errorf("CustomKey clobbered: %v", r.pages[0].dict["CustomKey"])
	}
	pa, err := r.PageActions(0)
	if err != nil || pa == nil || pa.Open == nil || pa.Open.Named != "NextPage" {
		t.Errorf("PageActions = %+v, err=%v", pa, err)
	}
}

// Finding [125]: Updater.SetNamedDestination and SetOpenAction must use u.refFor
// for gen > 0 pages, and parseDestination / Articles must validate Ref.Gen.
func TestAudit125_GenerationNonZeroPageRefs(t *testing.T) {
	raw := buildRawPDF(1, []struct {
		num, gen int
		body     string
	}{
		{1, 0, "<< /Type /Catalog /Pages 2 0 R /Threads [5 0 R 6 0 R] >>"},
		{2, 0, "<< /Type /Pages /Kids [3 2 R] /Count 1 >>"},
		{3, 2, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 400] >>"},
		// Article 1 with valid gen=2 bead page ref; Article 2 with invalid gen=0 bead page ref.
		{5, 0, "<< /Type /Thread /F 7 0 R /I << /Title (Good) >> >>"},
		{6, 0, "<< /Type /Thread /F 8 0 R /I << /Title (BadGen) >> >>"},
		{7, 0, "<< /Type /Bead /T 5 0 R /P 3 2 R /R [10 10 100 100] >>"},
		{8, 0, "<< /Type /Bead /T 6 0 R /P 3 0 R /R [10 10 100 100] >>"},
	})
	r0 := NewReaderOrFail(t, raw)

	// Verify Articles validates Ref.Gen.
	arts := r0.Articles()
	if len(arts) != 2 {
		t.Fatalf("Articles len = %d, want 2", len(arts))
	}
	if arts[0].Beads[0].Page != 0 {
		t.Errorf("valid gen=2 bead Page = %d, want 0", arts[0].Beads[0].Page)
	}
	if arts[1].Beads[0].Page != -1 {
		t.Errorf("mismatched gen=0 bead Page = %d, want -1", arts[1].Beads[0].Page)
	}

	// Verify parseDestination validates Ref.Gen.
	if d, ok := r0.parseDestination(Array{Ref{Num: 3, Gen: 2}, Name("Fit")}); !ok || d.Page != 0 {
		t.Errorf("valid gen=2 dest = %+v (%v), want Page=0", d, ok)
	}
	if d, ok := r0.parseDestination(Array{Ref{Num: 3, Gen: 0}, Name("Fit")}); !ok || d.Page != -1 {
		t.Errorf("mismatched gen=0 dest = %+v (%v), want Page=-1", d, ok)
	}

	// Verify Updater emits 3 2 R for SetNamedDestination and SetOpenAction.
	u := Update(r0)
	if err := u.SetNamedDestination("p0", 0, 50); err != nil {
		t.Fatal(err)
	}
	if err := u.SetOpenAction(Action{Type: "GoTo", Dest: &Destination{Page: 0, Fit: "Fit"}}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	dests := r.NamedDestinations()
	if dests["p0"].Page != 0 {
		t.Fatalf("updated named dest on gen=2 page failed: %+v", dests)
	}
	act, _ := r.OpenAction()
	if act == nil || act.Dest == nil || act.Dest.Page != 0 {
		t.Fatalf("updated OpenAction on gen=2 page failed: %+v", act)
	}
	// Inspect raw catalog /OpenAction /D[0] directly.
	oa := r.resolve(r.Catalog()["OpenAction"]).(Dict)
	oaD := r.resolve(oa["D"]).(Array)
	if ref, ok := oaD[0].(Ref); !ok || ref != (Ref{Num: 3, Gen: 2}) {
		t.Errorf("OpenAction /D[0] = %#v, want Ref{Num:3, Gen:2}", oaD[0])
	}
}

// Finding [126]: Non-ASCII named destinations round-trip cleanly and match GoTo;
// all name trees sort keys in ISO 32000-1 §7.9.6 lexical byte order and deduplicate.
func TestAudit126_NonASCIINamedDestinationsAndByteOrderNameTrees(t *testing.T) {
	assertByteSortedUnique := func(t *testing.T, label string, r *Reader, treeVal any) {
		t.Helper()
		node, ok := r.resolve(treeVal).(Dict)
		if !ok {
			t.Fatalf("%s: name tree root is not a Dict", label)
		}
		arr, ok := r.resolve(node["Names"]).(Array)
		if !ok || len(arr)%2 != 0 {
			t.Fatalf("%s: /Names invalid: %+v", label, arr)
		}
		var prev []byte
		for i := 0; i < len(arr); i += 2 {
			s, ok := r.resolve(arr[i]).(String)
			if !ok {
				t.Fatalf("%s: key at %d is %T, want String", label, i, arr[i])
			}
			cur := []byte(s)
			if prev != nil && bytes.Compare(prev, cur) >= 0 {
				t.Errorf("%s: out-of-order or duplicate key at index %d: %X >= %X", label, i, prev, cur)
			}
			prev = cur
		}
	}

	// 1. Updater.SetNamedDestination with non-ASCII keys across multiple calls.
	base := New()
	base.AddPage()
	base.AddPage()
	r0 := NewReaderOrFail(t, docBytes(t, base))

	u := Update(r0)
	if err := u.SetNamedDestination("aé", 0, 10); err != nil {
		t.Fatal(err)
	}
	if err := u.SetNamedDestination("b", 1, 20); err != nil {
		t.Fatal(err)
	}
	if err := u.SetNamedDestination("café", 1, 30); err != nil {
		t.Fatal(err)
	}
	if err := u.SetOpenAction(Action{Type: "GoTo", DestName: "café"}); err != nil {
		t.Fatal(err)
	}
	var uBuf bytes.Buffer
	if _, err := u.WriteTo(&uBuf); err != nil {
		t.Fatal(err)
	}
	rU := NewReaderOrFail(t, uBuf.Bytes())
	dests := rU.NamedDestinations()
	if dests["café"].Page != 1 || dests["aé"].Page != 0 || dests["b"].Page != 1 {
		t.Fatalf("non-ASCII NamedDestinations = %+v", dests)
	}
	oa, _ := rU.OpenAction()
	if oa == nil || oa.DestName != "café" {
		t.Fatalf("OpenAction DestName = %+v, want café", oa)
	}
	if _, ok := dests[oa.DestName]; !ok {
		t.Fatalf("GoTo DestName %q did not match NamedDestinations keys %+v", oa.DestName, dests)
	}
	uNames := rU.resolve(rU.Catalog()["Names"]).(Dict)
	assertByteSortedUnique(t, "Updater /Dests", rU, uNames["Dests"])

	// 2. Multimedia name trees (Renditions, AlternatePresentations, RichMedia /Assets) + Attachments.
	doc := New()
	p := doc.AddPage()
	for _, k := range []string{"aé", "b", "café", "aé"} {
		_ = doc.AddRendition(k, Rendition{Type: "MR", Name: k})
		_ = doc.AddAlternatePresentation(k, AlternatePresentation{
			Subtype:   "image/jpeg",
			Resources: []string{"aé.jpg", "b.jpg", "aé.jpg"},
		})
		_ = doc.Attach(k+".txt", []byte("body-"+k))
	}
	if err := p.AddRichMediaAnnotation(10, 10, 50, 50, RichMedia{
		Assets: []RichMediaAsset{
			{Name: "aé.mp4", Data: []byte("1")},
			{Name: "b.mp4", Data: []byte("2")},
			{Name: "aé.mp4", Data: []byte("3")},
		},
	}, NoteOptions{}); err != nil {
		t.Fatal(err)
	}
	rM := NewReaderOrFail(t, docBytes(t, doc))
	mNames := rM.resolve(rM.Catalog()["Names"]).(Dict)
	assertByteSortedUnique(t, "Renditions", rM, mNames["Renditions"])
	assertByteSortedUnique(t, "AlternatePresentations", rM, mNames["AlternatePresentations"])
	assertByteSortedUnique(t, "EmbeddedFiles", rM, mNames["EmbeddedFiles"])

	// Check inner AlternatePresentation /Resources tree and RichMedia /Assets tree.
	apEntries := rM.nameTree(mNames["AlternatePresentations"], 0)
	if len(apEntries) != 3 {
		t.Fatalf("deduplicated AlternatePresentations len = %d, want 3", len(apEntries))
	}
	apDict := rM.resolve(apEntries[0].value).(Dict)
	assertByteSortedUnique(t, "AltPres /Resources", rM, apDict["Resources"])

	annotsArr := rM.resolve(rM.pages[0].dict["Annots"]).(Array)
	rmDict := rM.resolve(annotsArr[0]).(Dict)
	rmContent := rM.resolve(rmDict["RichMediaContent"]).(Dict)
	assertByteSortedUnique(t, "RichMedia /Assets", rM, rmContent["Assets"])
}

// Findings [127] & [139]: Screen annotation /A, annotation /AA, and form field
// /A and /AA must emit indirect page Refs for local GoTo actions.
func TestAudit127_139_GoToPageRefOnScreenAnnotAAAndForms(t *testing.T) {
	// 1. Direct serialization test via writeAnnotationWithPageRef and writeAcroFieldWithPageRef.
	doc := New()
	doc.Compress = false
	p0 := doc.AddPage()
	_ = doc.AddPage()

	gotoP1 := &Action{Type: "GoTo", Dest: &Destination{Page: 1, Fit: "Fit"}}
	p0.AddScreenAnnotation(10, 10, 80, 40, "Jump", gotoP1, NoteOptions{
		AdditionalActions: &AnnotActions{Down: gotoP1},
	})
	if err := p0.AddPushButton("btn", 10, 60, 80, 24, "Go", gotoP1, FieldOptions{
		AdditionalActions: &FieldActions{Validate: gotoP1},
	}); err != nil {
		t.Fatal(err)
	}

	pageRefFn := func(idx int) int {
		if idx == 1 {
			return 42
		}
		return 41
	}

	var annotBuf bytes.Buffer
	ow := &offsetWriter{w: &annotBuf}
	a := p0.annots[0]
	a.num = 10
	if err := writeAnnotationWithPageRef(ow, &writeCtx{}, a,
		func(n int) { ow.printf("%d 0 obj\n", n) },
		func() { ow.str("endobj\n") },
		false, pageRefFn); err != nil {
		t.Fatal(err)
	}
	annotStr := annotBuf.String()
	if !strings.Contains(annotStr, "/A <<") || !strings.Contains(annotStr, "/AA <<") {
		t.Fatalf("missing /A or /AA in annotation output:\n%s", annotStr)
	}
	if strings.Count(annotStr, "[42 0 R /Fit]") != 2 {
		t.Errorf("expected two [42 0 R /Fit] page Refs in Screen /A and /AA, got:\n%s", annotStr)
	}
	if strings.Contains(annotStr, "[1 /Fit]") {
		t.Errorf("illegal integer local GoTo destination [1 /Fit] emitted:\n%s", annotStr)
	}

	var fieldBuf bytes.Buffer
	owF := &offsetWriter{w: &fieldBuf}
	f := doc.acroFields[0]
	f.num = 20
	f.widgets[0].num = 20
	f.widgets[0].apNums[""] = 21
	if err := doc.writeAcroFieldWithPageRef(owF, &writeCtx{}, f,
		func(n int) { owF.printf("%d 0 obj\n", n) },
		func() { owF.str("endobj\n") },
		pageRefFn); err != nil {
		t.Fatal(err)
	}
	fieldStr := fieldBuf.String()
	if strings.Count(fieldStr, "[42 0 R /Fit]") != 2 {
		t.Errorf("expected two [42 0 R /Fit] page Refs in form /A and /AA, got:\n%s", fieldStr)
	}
	if strings.Contains(fieldStr, "[1 /Fit]") {
		t.Errorf("illegal integer local GoTo destination [1 /Fit] emitted in form:\n%s", fieldStr)
	}

	// 2. End-to-end UpdatablePage test for Screen /A and Note /AA.
	r0 := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r0)
	up0, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	up0.AddScreenAnnotation(10, 120, 80, 40, "UpdJump", gotoP1, NoteOptions{
		AdditionalActions: &AnnotActions{Enter: gotoP1},
	})
	var uBuf bytes.Buffer
	if _, err := u.WriteTo(&uBuf); err != nil {
		t.Fatal(err)
	}
	rU := NewReaderOrFail(t, uBuf.Bytes())
	p1Num, _ := rU.pageObjectNumber(1)
	rawAnnots := rU.resolve(rU.pages[0].dict["Annots"]).(Array)
	lastAnnot := rU.resolve(rawAnnots[len(rawAnnots)-1]).(Dict)
	aD := rU.resolve(rU.resolve(lastAnnot["A"]).(Dict)["D"]).(Array)
	aaED := rU.resolve(rU.resolve(rU.resolve(lastAnnot["AA"]).(Dict)["E"]).(Dict)["D"]).(Array)
	if ref, ok := aD[0].(Ref); !ok || ref.Num != p1Num {
		t.Errorf("UpdatablePage Screen /A /D[0] = %#v, want Ref{Num:%d}", aD[0], p1Num)
	}
	if ref, ok := aaED[0].(Ref); !ok || ref.Num != p1Num {
		t.Errorf("UpdatablePage Screen /AA /E /D[0] = %#v, want Ref{Num:%d}", aaED[0], p1Num)
	}
}

// Finding [128]: AlternatePresentation writes valid [key value] name tree +
// /StartResource, reads /Kids name trees, and does not double-unescape /Subtype.
func TestAudit128_AlternatePresentationNameTreeAndSubtype(t *testing.T) {
	doc := New()
	doc.AddPage()
	if err := doc.AddAlternatePresentation("deck", AlternatePresentation{
		Type:      "SlideShow",
		Subtype:   "image/x-custom#2Ftest",
		Resources: []string{"slide1.jpg"},
	}); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, docBytes(t, doc))
	names := r.resolve(r.Catalog()["Names"]).(Dict)
	apTree := r.nameTree(names["AlternatePresentations"], 0)
	apDict := r.resolve(apTree[0].value).(Dict)

	// Verify /Resources /Names has even length (2) and value is a Filespec dict,
	// and /StartResource is present.
	resNode := r.resolve(apDict["Resources"]).(Dict)
	resNames := r.resolve(resNode["Names"]).(Array)
	if len(resNames) != 2 {
		t.Fatalf("/Resources /Names len = %d, want 2 (key+value pair)", len(resNames))
	}
	if fs, ok := r.resolve(resNames[1]).(Dict); !ok || r.resolve(fs["Type"]) != Name("Filespec") {
		t.Errorf("/Resources value = %#v, want Filespec dict", r.resolve(resNames[1]))
	}
	if sr, ok := r.resolve(apDict["StartResource"]).(String); !ok || decodeTextString(sr) != "slide1.jpg" {
		t.Errorf("/StartResource = %#v, want slide1.jpg", apDict["StartResource"])
	}

	aps := r.AlternatePresentations()
	ap := aps["deck"]
	if ap.Subtype != "image/x-custom#2Ftest" {
		t.Errorf("Subtype double-unescaped: got %q, want %q", ap.Subtype, "image/x-custom#2Ftest")
	}
	if len(ap.Resources) != 1 || ap.Resources[0] != "slide1.jpg" {
		t.Errorf("Resources = %+v, want [slide1.jpg]", ap.Resources)
	}

	// Verify Reader.AlternatePresentations reads multi-level /Kids /Resources trees.
	raw := buildRawPDF(1, []struct {
		num, gen int
		body     string
	}{
		{1, 0, "<< /Type /Catalog /Pages 2 0 R /Names << /AlternatePresentations 4 0 R >> >>"},
		{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
		{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"},
		{4, 0, "<< /Names [(show) 5 0 R] >>"},
		{5, 0, "<< /Type /SlideShow /Subtype /image#2Fjpeg /Resources 6 0 R /StartResource (s1.jpg) >>"},
		{6, 0, "<< /Kids [7 0 R 8 0 R] >>"},
		{7, 0, "<< /Names [(s1.jpg) << /Type /Filespec /F (s1.jpg) >>] >>"},
		{8, 0, "<< /Names [(s2.jpg) << /Type /Filespec /F (s2.jpg) >>] >>"},
	})
	rKids := NewReaderOrFail(t, raw)
	apsKids := rKids.AlternatePresentations()
	if got := apsKids["show"].Resources; len(got) != 2 || got[0] != "s1.jpg" || got[1] != "s2.jpg" {
		t.Fatalf("Kids Resources = %+v, want [s1.jpg s2.jpg]", got)
	}
}

// Finding [130]: SetOCGState emits OCG dictionary Refs and respects ISO /PreserveRB
// default; Movie and Thread actions do not pollute Fields / DestName.
func TestAudit130_SetOCGStateAndActionCrossContamination(t *testing.T) {
	doc := New()
	doc.Compress = false
	l1, err := doc.AddLayer("Draft", true)
	if err != nil {
		t.Fatal(err)
	}
	l2, err := doc.AddLayer("Grid", true)
	if err != nil {
		t.Fatal(err)
	}
	_ = l1
	_ = l2
	p := doc.AddPage()
	p.AddActionLink(10, 10, 80, 20, Action{
		Type: "SetOCGState",
		OCGStates: []OCGStateChange{
			{State: "OFF", Layers: []string{"Draft", "Grid"}},
		},
		PreserveRB: false,
	})
	p.AddActionLink(10, 40, 80, 20, Action{
		Type: "Movie", MovieTitle: "Demo Clip", Operation: "Play",
	})
	p.AddActionLink(10, 70, 80, 20, Action{
		Type: "Thread", ThreadTitle: "Lead Story", BeadIndex: 1,
	})

	r := NewReaderOrFail(t, docBytes(t, doc))
	annots, err := r.Annotations(0)
	if err != nil {
		t.Fatal(err)
	}

	// Verify SetOCGState /State entries are indirect Refs to real OCG dicts, and PreserveRB=false round-trips.
	rawAnnots := r.resolve(r.pages[0].dict["Annots"]).(Array)
	ocgActDict := r.resolve(r.resolve(rawAnnots[0]).(Dict)["A"]).(Dict)
	stArr := r.resolve(ocgActDict["State"]).(Array)
	if len(stArr) != 3 || stArr[0] != Name("OFF") {
		t.Fatalf("unexpected /State array: %+v", stArr)
	}
	for _, idx := range []int{1, 2} {
		ref, ok := stArr[idx].(Ref)
		if !ok {
			t.Fatalf("/State[%d] = %#v (%T), want indirect Ref to OCG dict", idx, stArr[idx], stArr[idx])
		}
		ocg, ok := r.resolve(ref).(Dict)
		if !ok || r.resolve(ocg["Type"]) != Name("OCG") {
			t.Errorf("/State[%d] resolved to %+v, want OCG dict", idx, ocg)
		}
	}
	if prb, ok := r.resolve(ocgActDict["PreserveRB"]).(bool); !ok || prb {
		t.Errorf("raw /PreserveRB = %v (%v), want explicit false", prb, ok)
	}
	if annots[0].Action.PreserveRB {
		t.Errorf("parsed PreserveRB = true, want false")
	}
	if len(annots[0].Action.OCGStates) != 1 || len(annots[0].Action.OCGStates[0].Layers) != 2 {
		t.Errorf("parsed OCGStates = %+v", annots[0].Action.OCGStates)
	}

	// Verify Movie does not pollute Fields, and Thread does not pollute DestName.
	if len(annots[1].Action.Fields) != 0 || annots[1].Action.MovieTitle != "Demo Clip" {
		t.Errorf("Movie action cross-contaminated: %+v", annots[1].Action)
	}
	if annots[2].Action.DestName != "" || annots[2].Action.ThreadTitle != "Lead Story" {
		t.Errorf("Thread action cross-contaminated: %+v", annots[2].Action)
	}

	// Verify omitted /PreserveRB defaults to true per ISO 32000-1 Table 212.
	raw := buildRawPDF(1, []struct {
		num, gen int
		body     string
	}{
		{1, 0, "<< /Type /Catalog /Pages 2 0 R /OpenAction 4 0 R >>"},
		{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
		{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"},
		{4, 0, "<< /Type /Action /S /SetOCGState /State [/OFF 5 0 R] >>"},
		{5, 0, "<< /Type /OCG /Name (LayerA) >>"},
	})
	rDef := NewReaderOrFail(t, raw)
	actDef, _ := rDef.OpenAction()
	if actDef == nil || !actDef.PreserveRB {
		t.Errorf("omitted /PreserveRB should default to true, got %+v", actDef)
	}

	// Verify Updater.SetOpenAction resolves existing Reader layers to indirect OCG Refs.
	u := Update(r)
	if err := u.SetOpenAction(Action{
		Type:       "SetOCGState",
		OCGStates:  []OCGStateChange{{State: "Toggle", Layers: []string{"Draft"}}},
		PreserveRB: false,
	}); err != nil {
		t.Fatal(err)
	}
	var uBuf bytes.Buffer
	if _, err := u.WriteTo(&uBuf); err != nil {
		t.Fatal(err)
	}
	rU := NewReaderOrFail(t, uBuf.Bytes())
	uOA := rU.resolve(rU.Catalog()["OpenAction"]).(Dict)
	uSt := rU.resolve(uOA["State"]).(Array)
	if len(uSt) != 2 {
		t.Fatalf("Updater SetOCGState /State = %+v", uSt)
	}
	if _, isRef := uSt[1].(Ref); !isRef {
		t.Errorf("Updater SetOCGState /State[1] = %#v (%T), want indirect OCG Ref", uSt[1], uSt[1])
	}
	if actU, _ := rU.OpenAction(); actU == nil || actU.PreserveRB || len(actU.OCGStates) != 1 || actU.OCGStates[0].Layers[0] != "Draft" {
		t.Errorf("Updater SetOCGState round-trip = %+v", actU)
	}
}

// Finding [133]: MeasureDict floats retain full precision via Updater.SetPageViewports
// and annotation /Measure, and NaN/Inf are sanitized cleanly.
func TestAudit133_MeasureDictPrecisionAndFiniteValidation(t *testing.T) {
	doc := New()
	doc.AddPageSize(PageSize{W: 400, H: 400})
	r0 := NewReaderOrFail(t, docBytes(t, doc))

	mPerPt := 0.0254 / 72.0
	areaFactor := mPerPt * mPerPt
	orig := [2]float64{12.345678, 98.765432}
	gpts := []float64{46.519653, 6.632273, 46.519712, 6.632391}

	u := Update(r0)
	if err := u.SetPageViewports(0, []Viewport{
		{
			Name: "Metric",
			Rect: [4]float64{10, 10, 200, 200},
			Measure: &MeasureDict{
				Subtype: "RL",
				X:       []NumberFormat{{Unit: "m", ConversionFactor: mPerPt}},
				Area:    []NumberFormat{{Unit: "sq m", ConversionFactor: areaFactor}},
				Origin:  &orig,
				CYX:     1.000125,
			},
		},
		{
			Name: "Geo",
			Rect: [4]float64{10, 220, 200, 150},
			Measure: &MeasureDict{
				Subtype: "GEO",
				GPTS:    gpts,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	vps, err := r.PageViewports(0)
	if err != nil || len(vps) != 2 {
		t.Fatalf("PageViewports = %+v, err=%v", vps, err)
	}
	if math.Abs(vps[0].Measure.X[0].ConversionFactor-mPerPt) > 1e-12 {
		t.Errorf("X ConversionFactor = %g, want %g", vps[0].Measure.X[0].ConversionFactor, mPerPt)
	}
	if math.Abs(vps[0].Measure.Area[0].ConversionFactor-areaFactor) > 1e-14 {
		t.Errorf("Area ConversionFactor = %g, want %g", vps[0].Measure.Area[0].ConversionFactor, areaFactor)
	}
	if math.Abs(vps[1].Measure.GPTS[0]-46.519653) > 1e-9 || math.Abs(vps[1].Measure.GPTS[2]-46.519712) > 1e-9 {
		t.Errorf("GPTS precision lost: %+v", vps[1].Measure.GPTS)
	}

	// Verify annotation /Measure serialization via writeAnnotationWithPageRef keeps exactReals.
	pa := &pendingAnnot{
		num: 5,
		dict: Dict{
			"Type":    Name("Annot"),
			"Subtype": Name("Line"),
			"Measure": MeasureDict{Subtype: "RL", X: []NumberFormat{{Unit: "m", ConversionFactor: mPerPt}}}.toDict(),
		},
	}
	var aBuf bytes.Buffer
	ow := &offsetWriter{w: &aBuf}
	if err := writeAnnotationWithPageRef(ow, &writeCtx{}, pa,
		func(n int) { ow.printf("%d 0 obj\n", n) },
		func() { ow.str("endobj\n") },
		false, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(aBuf.String(), "/C 0 ") {
		t.Errorf("annotation /Measure truncated /C to 0:\n%s", aBuf.String())
	}

	// Verify non-finite values in MeasureDict do not produce NaN/Inf.
	bad := MeasureDict{
		Subtype: "RL",
		X:       []NumberFormat{{Unit: "m", ConversionFactor: math.NaN()}},
		CYX:     math.Inf(1),
		Origin:  &[2]float64{math.NaN(), math.Inf(-1)},
	}.toDict()
	var badBuf bytes.Buffer
	writeValue(&badBuf, bad, &writeCtx{exactReals: true})
	if strings.Contains(badBuf.String(), "NaN") || strings.Contains(badBuf.String(), "Inf") {
		t.Errorf("non-finite float leaked into MeasureDict output: %s", badBuf.String())
	}
}

// Finding [134]: Line, Polygon, PolyLine, and Ink annotations honour non-zero
// MediaBox origins so geometry and appearance streams align and render visibly.
func TestAudit134_AnnotNonZeroMediaBoxOrigin(t *testing.T) {
	// Build a page with MediaBox [100 200 500 700] (width 400, height 500).
	baseRaw := buildRawPDF(1, []struct {
		num, gen int
		body     string
	}{
		{1, 0, "<< /Type /Catalog /Pages 2 0 R >>"},
		{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
		{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [100 200 500 700] >>"},
	})

	checkPage := func(t *testing.T, label string, pdfData []byte) {
		t.Helper()
		r := NewReaderOrFail(t, pdfData)
		annots, err := r.Annotations(0)
		if err != nil || len(annots) != 4 {
			t.Fatalf("%s: Annotations = %d, err=%v", label, len(annots), err)
		}
		if math.Abs(annots[0].Line[0]-40) > 0.1 || math.Abs(annots[0].Line[1]-50) > 0.1 ||
			math.Abs(annots[0].Line[2]-240) > 0.1 || math.Abs(annots[0].Line[3]-50) > 0.1 {
			t.Errorf("%s: Line coords = %+v, want [40 50 240 50]", label, annots[0].Line)
		}
		if len(annots[1].Vertices) != 3 || math.Abs(annots[1].Vertices[0][0]-40) > 0.1 || math.Abs(annots[1].Vertices[0][1]-100) > 0.1 {
			t.Errorf("%s: Polygon vertices = %+v", label, annots[1].Vertices)
		}
		if len(annots[2].Vertices) != 3 || math.Abs(annots[2].Vertices[0][0]-40) > 0.1 || math.Abs(annots[2].Vertices[0][1]-180) > 0.1 {
			t.Errorf("%s: PolyLine vertices = %+v", label, annots[2].Vertices)
		}
		if len(annots[3].InkList) != 1 || len(annots[3].InkList[0]) != 2 || math.Abs(annots[3].InkList[0][0][0]-40) > 0.1 || math.Abs(annots[3].InkList[0][0][1]-260) > 0.1 {
			t.Errorf("%s: InkList = %+v", label, annots[3].InkList)
		}

		// Render and confirm non-white ink was painted (previously completely clipped blank).
		img, err := r.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true, IncludeAnnotations: true})
		if err != nil {
			t.Fatalf("%s: RenderPage: %v", label, err)
		}
		if frac := inkFraction(img); frac <= 0.001 {
			t.Errorf("%s: annotations rendered blank (ink=%.6f)", label, frac)
		}
	}

	// Path A: Document.EditPage
	rSrc := NewReaderOrFail(t, baseRaw)
	doc := New()
	doc.Compress = false
	ep, err := doc.EditPage(rSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	ep.AddLineAnnotation(40, 50, 240, 50, "line", NoteOptions{Color: RGB(200, 0, 0), BorderStyle: &BorderStyle{Width: 4}})
	ep.AddPolygonAnnotation([][2]float64{{40, 100}, {160, 100}, {100, 150}}, "poly", NoteOptions{Color: RGB(0, 150, 0), BorderStyle: &BorderStyle{Width: 4}})
	ep.AddPolyLineAnnotation([][2]float64{{40, 180}, {120, 220}, {220, 180}}, "pline", NoteOptions{Color: RGB(0, 0, 200), BorderStyle: &BorderStyle{Width: 4}})
	ep.AddInk([][][2]float64{{{40, 260}, {220, 290}}}, "ink", NoteOptions{Color: RGB(150, 0, 150), BorderStyle: &BorderStyle{Width: 4}})
	checkPage(t, "EditPage", docBytes(t, doc))

	// Path B: Updater.Page
	rSrc2 := NewReaderOrFail(t, baseRaw)
	u := Update(rSrc2)
	u.SetCompress(false)
	up, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	up.AddLineAnnotation(40, 50, 240, 50, "line", NoteOptions{Color: RGB(200, 0, 0), BorderStyle: &BorderStyle{Width: 4}})
	up.AddPolygonAnnotation([][2]float64{{40, 100}, {160, 100}, {100, 150}}, "poly", NoteOptions{Color: RGB(0, 150, 0), BorderStyle: &BorderStyle{Width: 4}})
	up.AddPolyLineAnnotation([][2]float64{{40, 180}, {120, 220}, {220, 180}}, "pline", NoteOptions{Color: RGB(0, 0, 200), BorderStyle: &BorderStyle{Width: 4}})
	up.AddInk([][][2]float64{{{40, 260}, {220, 290}}}, "ink", NoteOptions{Color: RGB(150, 0, 150), BorderStyle: &BorderStyle{Width: 4}})
	var uBuf bytes.Buffer
	if _, err := u.WriteTo(&uBuf); err != nil {
		t.Fatal(err)
	}
	checkPage(t, "Updater.Page", uBuf.Bytes())
}

// Finding [135]: Foreign/Reader layers must be rejected by Document layer APIs
// (no 0 0 R refs), and UpdatablePage.BeginLayer properly wires own Reader layers.
func TestAudit135_LayerDocumentOwnershipAndUpdatablePageLayer(t *testing.T) {
	// Build a source PDF with a visible layer and a hidden layer.
	srcDoc := New()
	srcDoc.Compress = false
	vis, _ := srcDoc.AddLayer("Visible", true)
	hid, _ := srcDoc.AddLayer("Hidden", false)
	sp := srcDoc.AddPageSize(PageSize{W: 200, H: 200})
	sp.SetFillColor(Black)
	sp.BeginLayer(vis)
	sp.Rect(10, 10, 30, 30, Fill)
	sp.EndLayer()
	sp.BeginLayer(hid)
	sp.Rect(10, 60, 30, 30, Fill)
	sp.EndLayer()
	srcBytes := docBytes(t, srcDoc)
	rSrc := NewReaderOrFail(t, srcBytes)
	rLayers := rSrc.Layers()
	if len(rLayers) != 2 {
		t.Fatalf("expected 2 reader layers, got %d", len(rLayers))
	}

	// 1. Foreign Document layer & Reader layer rejected by Document B APIs.
	docB := New()
	docB.Compress = false
	ownLayer, _ := docB.AddLayer("Own", true)
	if _, err := docB.AddLayerMembership(PolicyAllOn, vis); err == nil {
		t.Error("AddLayerMembership accepted foreign Document layer")
	}
	if _, err := docB.AddLayerMembership(PolicyAllOn, &rLayers[0]); err == nil {
		t.Error("AddLayerMembership accepted Reader layer")
	}
	if _, err := docB.AddLayerVisibilityExpr(OCNot(OCGExpr(vis))); err == nil {
		t.Error("AddLayerVisibilityExpr accepted foreign Document layer")
	}
	if _, err := docB.AddLayerVisibilityExpr(OCNot(OCGExpr(&rLayers[0]))); err == nil {
		t.Error("AddLayerVisibilityExpr accepted Reader layer")
	}
	foreignMem, err := srcDoc.AddLayerMembership(PolicyAllOn, vis)
	if err != nil {
		t.Fatal(err)
	}
	docB.AddOCConfig(OCConfig{Name: "Alt", ON: []*Layer{vis, &rLayers[0], ownLayer}, OFF: []*Layer{hid}})
	docB.SetDefaultOCUsageApps([]OCUsageApp{{Event: "Print", Categories: []string{"Print"}, Layers: []*Layer{vis}}})

	pb := docB.AddPageSize(PageSize{W: 200, H: 200})
	pb.BeginLayer(vis)
	pb.BeginLayer(&rLayers[0])
	pb.BeginLayerMembership(foreignMem)
	pb.EndLayer()
	outB := docBytes(t, docB)
	if bytes.Contains(outB, []byte(" 0 0 R")) {
		t.Fatalf("foreign layers emitted illegal 0 0 R reference:\n%s", outB)
	}
	if bytes.Contains(outB, []byte("/OC /OC0 BDC")) || bytes.Contains(outB, []byte("/OC /OCM0 BDC")) {
		t.Fatalf("foreign BeginLayer / BeginLayerMembership emitted BDC operator")
	}

	// 2. UpdatablePage.BeginLayer with hidden layer from the SAME Reader must keep content hidden.
	rBase := NewReaderOrFail(t, srcBytes)
	baseImg, err := rBase.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	baseInk := inkFraction(baseImg)

	u := Update(rBase)
	u.SetCompress(false)
	up, err := u.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	var hiddenReaderLayer *Layer
	for i := range rLayers {
		if rLayers[i].Name == "Hidden" {
			// Obtain layer directly from rBase so l.r == u.r.
			for _, rl := range rBase.Layers() {
				if rl.Name == "Hidden" {
					cp := rl
					hiddenReaderLayer = &cp
				}
			}
		}
	}
	if hiddenReaderLayer == nil {
		t.Fatal("could not find Hidden layer on rBase")
	}
	up.BeginLayer(hiddenReaderLayer)
	up.SetFillColor(Black)
	up.Rect(60, 10, 120, 120, Fill)
	up.EndLayer()
	var uBuf bytes.Buffer
	if _, err := u.WriteTo(&uBuf); err != nil {
		t.Fatal(err)
	}
	rUpdated := NewReaderOrFail(t, uBuf.Bytes())
	hidImg, err := rUpdated.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(inkFraction(hidImg)-baseInk) > 0.002 {
		t.Errorf("hidden layer drawn on UpdatablePage leaked visibly: got ink=%.4f, base=%.4f", inkFraction(hidImg), baseInk)
	}

	// Turning Hidden ON must now paint the big black rectangle drawn on UpdatablePage.
	u2 := Update(rUpdated)
	if err := u2.SetLayerVisible("Hidden", true); err != nil {
		t.Fatal(err)
	}
	var u2Buf bytes.Buffer
	if _, err := u2.WriteTo(&u2Buf); err != nil {
		t.Fatal(err)
	}
	rShown := NewReaderOrFail(t, u2Buf.Bytes())
	shownImg, err := rShown.RenderPage(0, RenderOpts{DPI: 72, IncludeVector: true})
	if err != nil {
		t.Fatal(err)
	}
	if inkFraction(shownImg) <= baseInk+0.2 {
		t.Errorf("toggling Hidden ON did not reveal UpdatablePage layer content: shown=%.4f base=%.4f", inkFraction(shownImg), baseInk)
	}

	// Foreign Reader layer (from rSrc != rBase) must be refused on UpdatablePage.
	uForeign := Update(rBase)
	upF, _ := uForeign.Page(0)
	upF.BeginLayer(&rLayers[1])
	if upF.Page.buf.Len() != 0 {
		t.Errorf("UpdatablePage.BeginLayer accepted layer from foreign Reader: %q", upF.Page.buf.String())
	}
}

// Finding [136]: BeginLayer and BeginLayerMembership on EditPage must prefix
// resource names with p.resPrefix so they cannot collide with source /OC0.
func TestAudit136_EditPageLayerResourcePrefix(t *testing.T) {
	srcDoc := New()
	srcDoc.Compress = false
	srcVis, _ := srcDoc.AddLayer("SourceVisible", true)
	sp := srcDoc.AddPageSize(PageSize{W: 200, H: 200})
	sp.BeginLayer(srcVis)
	sp.Rect(10, 10, 40, 40, Fill)
	sp.EndLayer()
	rSrc := NewReaderOrFail(t, docBytes(t, srcDoc))

	doc := New()
	doc.Compress = false
	newHid, _ := doc.AddLayer("NewHidden", false)
	mem, err := doc.AddLayerMembership(PolicyAllOn, newHid)
	if err != nil {
		t.Fatal(err)
	}
	ep, err := doc.EditPage(rSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if ep.resPrefix == "" {
		t.Fatal("expected non-empty resPrefix on EditPage")
	}
	ep.BeginLayer(newHid)
	ep.Rect(60, 60, 40, 40, Fill)
	ep.EndLayer()
	ep.BeginLayerMembership(mem)
	ep.Rect(110, 60, 40, 40, Fill)
	ep.EndLayer()

	stream := ep.buf.String()
	wantOC := fmt.Sprintf("/OC /%sOC0 BDC", ep.resPrefix)
	wantOCM := fmt.Sprintf("/OC /%sOCM0 BDC", ep.resPrefix)
	if !strings.Contains(stream, wantOC) {
		t.Errorf("EditPage BeginLayer stream missing %q:\n%s", wantOC, stream)
	}
	if !strings.Contains(stream, wantOCM) {
		t.Errorf("EditPage BeginLayerMembership stream missing %q:\n%s", wantOCM, stream)
	}
}

// Finding [138]: Multiple Updater.SetLayerVisible calls in the same Updater
// must accumulate rather than clobbering earlier toggles.
func TestAudit138_UpdaterSetLayerVisibleMultipleToggles(t *testing.T) {
	doc := New()
	lA, _ := doc.AddLayer("LayerA", true)
	lB, _ := doc.AddLayer("LayerB", true)
	lC, _ := doc.AddLayer("LayerC", false)
	p := doc.AddPage()
	p.BeginLayer(lA)
	p.Rect(10, 10, 20, 20, Fill)
	p.EndLayer()
	p.BeginLayer(lB)
	p.Rect(40, 10, 20, 20, Fill)
	p.EndLayer()
	p.BeginLayer(lC)
	p.Rect(70, 10, 20, 20, Fill)
	p.EndLayer()

	r0 := NewReaderOrFail(t, docBytes(t, doc))
	u := Update(r0)
	if err := u.SetLayerVisible("LayerA", false); err != nil {
		t.Fatal(err)
	}
	if err := u.SetLayerVisible("LayerB", false); err != nil {
		t.Fatal(err)
	}
	if err := u.SetLayerVisible("LayerC", true); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	states := make(map[string]bool)
	for _, l := range r.Layers() {
		states[l.Name] = l.On
	}
	if states["LayerA"] || states["LayerB"] || !states["LayerC"] {
		t.Fatalf("layer states after 3 toggles = %+v, want A=false B=false C=true", states)
	}

	// Also verify multiple toggles starting from /BaseState /OFF + /ON [A].
	rawBaseOff := buildRawPDF(1, []struct {
		num, gen int
		body     string
	}{
		{1, 0, "<< /Type /Catalog /Pages 2 0 R /OCProperties << /OCGs [4 0 R 5 0 R 6 0 R] /D << /BaseState /OFF /ON [4 0 R] /Order [4 0 R 5 0 R 6 0 R] >> >> >>"},
		{2, 0, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
		{3, 0, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"},
		{4, 0, "<< /Type /OCG /Name (A) >>"},
		{5, 0, "<< /Type /OCG /Name (B) >>"},
		{6, 0, "<< /Type /OCG /Name (C) >>"},
	})
	uOff := Update(NewReaderOrFail(t, rawBaseOff))
	if err := uOff.SetLayerVisible("B", true); err != nil {
		t.Fatal(err)
	}
	if err := uOff.SetLayerVisible("A", false); err != nil {
		t.Fatal(err)
	}
	var offBuf bytes.Buffer
	if _, err := uOff.WriteTo(&offBuf); err != nil {
		t.Fatal(err)
	}
	stOff := make(map[string]bool)
	for _, l := range NewReaderOrFail(t, offBuf.Bytes()).Layers() {
		stOff[l.Name] = l.On
	}
	if stOff["A"] || !stOff["B"] || stOff["C"] {
		t.Fatalf("BaseState/OFF multi-toggle states = %+v, want A=false B=true C=false", stOff)
	}
}

// Finding [140]: PolyLine honours LineEndings and BorderStyle, and Line/PolyLine
// BBox padding fits thick line-ending markers without clipping.
func TestAudit140_PolyLineEndingsBorderStyleAndLineBBox(t *testing.T) {
	doc := New()
	doc.Compress = false
	p := doc.AddPageSize(PageSize{W: 300, H: 240})
	p.AddLineAnnotation(30, 60, 250, 60, "ThickArrow", NoteOptions{
		Color:       RGB(200, 0, 0),
		BorderStyle: &BorderStyle{Width: 6, Style: "D", Dash: []float64{8, 4}},
		LineEndings: [2]string{"Diamond", "ClosedArrow"},
	})
	p.AddPolyLineAnnotation([][2]float64{{30, 150}, {130, 180}, {250, 150}}, "PolyArrows", NoteOptions{
		Color:       RGB(0, 0, 200),
		BorderStyle: &BorderStyle{Width: 4, Style: "D", Dash: []float64{6, 3}},
		LineEndings: [2]string{"Circle", "ClosedArrow"},
	})

	r := NewReaderOrFail(t, docBytes(t, doc))
	annots, err := r.Annotations(0)
	if err != nil || len(annots) != 2 {
		t.Fatalf("Annotations = %d, err=%v", len(annots), err)
	}
	// PolyLine /LE and /BS round-trip.
	if annots[1].LineEndings != [2]string{"Circle", "ClosedArrow"} {
		t.Errorf("PolyLine LineEndings = %+v, want [Circle ClosedArrow]", annots[1].LineEndings)
	}
	if annots[1].BorderStyle == nil || annots[1].BorderStyle.Width != 4 || annots[1].BorderStyle.Style != "D" {
		t.Errorf("PolyLine BorderStyle = %+v", annots[1].BorderStyle)
	}

	// Inspect raw appearance streams and /BBox height.
	rawAnnots := r.resolve(r.pages[0].dict["Annots"]).(Array)
	lineAP := r.resolve(r.resolve(r.resolve(rawAnnots[0]).(Dict)["AP"]).(Dict)["N"]).(*rawStream)
	lineBBox := floatArray(r, lineAP.dict["BBox"])
	// Horizontal line with lw=6 -> sz=24, arrowhead wings span +/-12 (+ stroke) -> height must exceed 24.
	if len(lineBBox) != 4 || lineBBox[3]-lineBBox[1] < 24 {
		t.Errorf("Line BBox too tight for lw=6 arrowhead: %+v", lineBBox)
	}
	polyAP := r.resolve(r.resolve(r.resolve(rawAnnots[1]).(Dict)["AP"]).(Dict)["N"]).(*rawStream)
	polyStream := string(polyAP.data)
	if !strings.Contains(polyStream, "4 w") || !strings.Contains(polyStream, "[6 3] 0 d") {
		t.Errorf("PolyLine appearance ignored BorderStyle:\n%s", polyStream)
	}
	if !strings.Contains(polyStream, "h B") {
		t.Errorf("PolyLine appearance did not draw Circle/ClosedArrow markers:\n%s", polyStream)
	}
}

// Finding [141]: Updater.SetPageBoxes clears inherited /CropBox on the target
// page without affecting siblings, and UserUnit setters reject NaN / +/-Inf.
func TestAudit141_InheritedCropBoxClearAndNonFiniteUserUnit(t *testing.T) {
	// 2-page PDF with /CropBox inherited from the /Pages parent node.
	raw := buildRawPDF(1, []struct {
		num, gen int
		body     string
	}{
		{1, 0, "<< /Type /Catalog /Pages 2 0 R >>"},
		{2, 0, "<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 /MediaBox [0 0 400 600] /CropBox [50 50 350 550] >>"},
		{3, 0, "<< /Type /Page /Parent 2 0 R >>"},
		{4, 0, "<< /Type /Page /Parent 2 0 R >>"},
	})
	r0 := NewReaderOrFail(t, raw)
	pb0, err := r0.PageBoxes(0)
	if err != nil || pb0.EffectiveCropBox() != (Box{50, 50, 350, 550}) {
		t.Fatalf("initial inherited CropBox = %+v, err=%v", pb0, err)
	}

	u := Update(r0)
	// Reject non-finite UserUnit and Box values.
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 0, -2} {
		if err := u.SetPageUserUnit(0, bad); err == nil {
			t.Errorf("SetPageUserUnit(%v) succeeded, want error", bad)
		}
	}
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if err := u.SetPageBoxes(0, PageBoxes{UserUnit: bad}); err == nil {
			t.Errorf("SetPageBoxes(UserUnit=%v) succeeded, want error", bad)
		}
	}
	if err := u.SetPageBoxes(0, PageBoxes{CropBox: &Box{0, 0, math.Inf(1), 100}}); err == nil {
		t.Error("SetPageBoxes with +Inf CropBox succeeded, want error")
	}

	// Clear inherited CropBox on page 0 only.
	if err := u.SetPageBoxes(0, PageBoxes{CropBox: nil}); err != nil {
		t.Fatalf("SetPageBoxes clear CropBox: %v", err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, buf.Bytes())
	after0, err := r.PageBoxes(0)
	if err != nil {
		t.Fatal(err)
	}
	if after0.EffectiveCropBox() != (Box{0, 0, 400, 600}) {
		t.Errorf("page 0 EffectiveCropBox = %+v, want full MediaBox [0 0 400 600]", after0.EffectiveCropBox())
	}
	after1, err := r.PageBoxes(1)
	if err != nil {
		t.Fatal(err)
	}
	if after1.EffectiveCropBox() != (Box{50, 50, 350, 550}) {
		t.Errorf("sibling page 1 inherited CropBox changed: %+v", after1.EffectiveCropBox())
	}

	// Page.SetUserUnit must reject NaN and +Inf so no invalid PDF syntax is written.
	doc := New()
	doc.Compress = false
	p := doc.AddPage()
	p.SetUserUnit(math.Inf(1))
	outInf := docBytes(t, doc)
	if bytes.Contains(outInf, []byte("+Inf")) || bytes.Contains(outInf, []byte("-Inf")) || bytes.Contains(outInf, []byte("/UserUnit")) {
		t.Errorf("SetUserUnit(+Inf) emitted invalid syntax:\n%s", outInf)
	}
	p.SetUserUnit(math.NaN())
	outNaN := docBytes(t, doc)
	if bytes.Contains(outNaN, []byte("NaN")) || bytes.Contains(outNaN, []byte("/UserUnit")) {
		t.Errorf("SetUserUnit(NaN) emitted invalid syntax:\n%s", outNaN)
	}
}

// Finding [142]: Document and Updater AttachWithOptions must emit /EF /UF
// alongside /EF /F so /EF matches Filespec /UF and /RF keys.
func TestAudit142_AttachmentFilespecEFMatchesUFAndRF(t *testing.T) {
	checkFilespec := func(t *testing.T, label string, r *Reader) {
		t.Helper()
		names := r.resolve(r.Catalog()["Names"]).(Dict)
		entries := r.nameTree(names["EmbeddedFiles"], 0)
		if len(entries) != 1 {
			t.Fatalf("%s: EmbeddedFiles count = %d, want 1", label, len(entries))
		}
		spec := r.resolve(entries[0].value).(Dict)
		ef, ok := r.resolve(spec["EF"]).(Dict)
		if !ok {
			t.Fatalf("%s: missing /EF dict", label)
		}
		if ef["F"] == nil || ef["UF"] == nil {
			t.Fatalf("%s: /EF missing /F or /UF: %+v", label, ef)
		}
		rf, ok := r.resolve(spec["RF"]).(Dict)
		if !ok {
			t.Fatalf("%s: missing /RF dict", label)
		}
		for k := range rf {
			if ef[k] == nil {
				t.Errorf("%s: /RF key /%s has no matching key in /EF (%+v)", label, k, ef)
			}
		}
	}

	opts := AttachmentOptions{
		Description: "Primary",
		MIMEType:    "text/plain",
		RelatedFiles: []RelatedFileInput{
			{Name: "sidecar.xml", MIMEType: "application/xml", Data: []byte("<x/>")},
		},
	}

	// Document.AttachWithOptions
	doc := New()
	doc.AddPage()
	if err := doc.AttachWithOptions("main.txt", []byte("hello"), opts); err != nil {
		t.Fatal(err)
	}
	checkFilespec(t, "Document", NewReaderOrFail(t, docBytes(t, doc)))

	// Updater.AttachWithOptions
	base := New()
	base.AddPage()
	u := Update(NewReaderOrFail(t, docBytes(t, base)))
	if err := u.AttachWithOptions("main.txt", []byte("hello"), opts); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	checkFilespec(t, "Updater", NewReaderOrFail(t, buf.Bytes()))
}
