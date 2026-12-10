package gopdf

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// TestReviewInteractiveFDFSharedValueStreamBudget: a single compressed /V
// stream referenced from many FDF fields was inflated once per field, so a
// small FDF could demand gigabytes. The decoded field-value streams of one
// FDF now share one budget and exceeding it is an error.
func TestReviewInteractiveFDFSharedValueStreamBudget(t *testing.T) {
	plain := bytes.Repeat([]byte("A"), 8<<20)
	comp, err := flateCompress(plain)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	b.WriteString("%FDF-1.2\n1 0 obj\n<< /FDF << /Fields [")
	for i := 0; i < 9; i++ {
		fmt.Fprintf(&b, "<< /T (f%d) /V 2 0 R >> ", i)
	}
	b.WriteString("] >> >>\nendobj\n")
	fmt.Fprintf(&b, "2 0 obj\n<< /Length %d /Filter /FlateDecode >>\nstream\n", len(comp))
	b.Write(comp)
	b.WriteString("\nendstream\nendobj\ntrailer\n<< /Root 1 0 R >>\n%%EOF\n")

	fd, err := ParseFDF(b.Bytes())
	if err == nil {
		total := 0
		for _, v := range fd.Fields {
			total += len(v)
		}
		t.Fatalf("ParseFDF decoded %d bytes of field values from a %d-byte FDF; want an error once the decoded-size budget is spent",
			total, b.Len())
	}

	// One such stream on its own is still read.
	var one bytes.Buffer
	one.WriteString("%FDF-1.2\n1 0 obj\n<< /FDF << /Fields [<< /T (f) /V 2 0 R >>] >> >>\nendobj\n")
	small, _ := flateCompress([]byte("hello"))
	fmt.Fprintf(&one, "2 0 obj\n<< /Length %d /Filter /FlateDecode >>\nstream\n", len(small))
	one.Write(small)
	one.WriteString("\nendstream\nendobj\ntrailer\n<< /Root 1 0 R >>\n%%EOF\n")
	fd, err = ParseFDF(one.Bytes())
	if err != nil || fd.Fields["f"] != "hello" {
		t.Fatalf("ParseFDF stream value = %v, %v; want hello", fd, err)
	}
}

// reviewDestTreePDF builds a one-page document whose /Dests name tree has n
// leaf nodes of one entry each under a single root.
func reviewDestTreePDF(n int) []byte {
	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R /Names << /Dests 4 0 R >> >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
	}
	var kids strings.Builder
	for i := 0; i < n; i++ {
		num := 5 + i
		fmt.Fprintf(&kids, "%d 0 R ", num)
		k := fmt.Sprintf("d%06d", i)
		objs[num] = fmt.Sprintf("<< /Names [(%s) [3 0 R /Fit]] /Limits [(%s) (%s)] >>", k, k, k)
	}
	objs[4] = "<< /Kids [" + kids.String() + "] >>"
	return buildRawPDFW22A(objs, 1)
}

// TestReviewInteractiveLargeNameTreeKeptWhole: the name-tree walker stopped
// after 4096 nodes, so NamedDestinations under-reported a large tree and
// SetNamedDestination rewrote it without the entries it had not read —
// destinations silently deleted from the document (pdfTeX writes leaves of
// six names, so ~25k destinations already exceed 4096 nodes).
func TestReviewInteractiveLargeNameTreeKeptWhole(t *testing.T) {
	const n = 4200
	r := NewReaderOrFail(t, reviewDestTreePDF(n))
	if got := len(r.NamedDestinations()); got != n {
		t.Fatalf("NamedDestinations = %d entries, want %d", got, n)
	}
	u := Update(r)
	if err := u.SetNamedDestination("zzz", 0, 10); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	r2 := NewReaderOrFail(t, out.Bytes())
	if got := len(r2.NamedDestinations()); got != n+1 {
		t.Fatalf("after SetNamedDestination the tree has %d entries, want %d (existing destinations dropped)", got, n+1)
	}
}

// TestReviewInteractiveTruncatedNameTreeNotRewritten: when a tree cannot be
// read completely (here: deeper than the walker's depth limit), rewriting it
// must fail instead of writing back only the part that was read.
func TestReviewInteractiveTruncatedNameTreeNotRewritten(t *testing.T) {
	const depth = 40
	objs := map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R /Names << /Dests 10 0 R /EmbeddedFiles 10 0 R >> >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>",
	}
	for i := 0; i < depth; i++ {
		kids := ""
		if i+1 < depth {
			kids = fmt.Sprintf(" /Kids [%d 0 R]", 10+i+1)
		}
		objs[10+i] = fmt.Sprintf("<< /Names [(d%03d) [3 0 R /Fit]]%s >>", i, kids)
	}
	raw := buildRawPDFW22A(objs, 1)

	u := Update(NewReaderOrFail(t, raw))
	if err := u.SetNamedDestination("zzz", 0, 10); err == nil {
		var out bytes.Buffer
		if _, err := u.WriteTo(&out); err != nil {
			t.Fatal(err)
		}
		got := len(NewReaderOrFail(t, out.Bytes()).NamedDestinations())
		t.Fatalf("SetNamedDestination on a %d-deep tree succeeded and left %d of %d destinations; want an error",
			depth, got, depth+1)
	}
	u = Update(NewReaderOrFail(t, raw))
	if err := u.Attach("x.txt", []byte("x")); err == nil {
		t.Fatal("Attach rewrote an embedded-files tree it could not read completely; want an error")
	}
}

// TestReviewInteractiveImportedPasswordAndMultiSelect: values applied
// through Updater.SetFormValues (the path ImportFDF/ImportXFDF use) drew a
// password field's value in clear text in its appearance, and stored a
// multi-select list box's selections as one string with a line break
// instead of an array of strings.
func TestReviewInteractiveImportedPasswordAndMultiSelect(t *testing.T) {
	doc := New()
	p := doc.AddPage()
	if err := p.AddTextField("pw", 50, 80, 200, 20, FieldOptions{Password: true}); err != nil {
		t.Fatal(err)
	}
	if err := p.AddListBox("lb", 50, 110, 200, 60, []string{"A", "B", "C"}, FieldOptions{MultiSelect: true}); err != nil {
		t.Fatal(err)
	}
	raw := docBytes(t, doc)

	xfdf := `<?xml version="1.0" encoding="UTF-8"?>
<xfdf xmlns="http://ns.adobe.com/xfdf/"><fields>
<field name="pw"><value>hunter2</value></field>
<field name="lb"><value>A</value><value>C</value></field>
</fields></xfdf>`
	u := Update(NewReaderOrFail(t, raw))
	if err := u.ImportXFDF([]byte(xfdf)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := u.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, out.Bytes())
	sawPW, sawLB := false, false
	for _, w := range r.formWidgets() {
		switch w.field.Name {
		case "pw":
			sawPW = true
			ap, _ := r.resolve(w.dict["AP"]).(Dict)
			stm, ok := r.resolve(ap["N"]).(*rawStream)
			if !ok {
				t.Fatal("password field has no appearance stream")
			}
			data, err := r.decodeStream(stm.dict, stm.data)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte("hunter2")) {
				t.Errorf("password appearance shows the value in clear text: %q", data)
			}
			if !bytes.Contains(data, []byte("(*******)")) {
				t.Errorf("password appearance does not mask the value: %q", data)
			}
		case "lb":
			sawLB = true
			arr, ok := r.resolve(w.fieldD["V"]).(Array)
			if !ok || len(arr) != 2 {
				t.Errorf("multi-select /V = %#v, want an array of 2 strings", r.resolve(w.fieldD["V"]))
			}
			if w.field.Value != "A\nC" {
				t.Errorf("multi-select value = %q, want %q", w.field.Value, "A\nC")
			}
		}
	}
	if !sawPW || !sawLB {
		t.Fatal("fields not found after import")
	}
}

// TestReviewInteractiveRadioSecondSelectionClearsFirst: marking two buttons
// of a group Selected left the first one's /AS on while /V named the second,
// so two buttons of one radio group showed as selected.
func TestReviewInteractiveRadioSecondSelectionClearsFirst(t *testing.T) {
	doc := New()
	p := doc.AddPage()
	if err := p.AddRadioButton("rg", "One", 50, 50, 12, FieldOptions{Selected: true}); err != nil {
		t.Fatal(err)
	}
	if err := p.AddRadioButton("rg", "Two", 70, 50, 12, FieldOptions{Selected: true}); err != nil {
		t.Fatal(err)
	}
	r := NewReaderOrFail(t, docBytes(t, doc))
	on := 0
	for _, w := range r.formWidgets() {
		if as, _ := r.resolve(w.dict["AS"]).(Name); as != "" && as != "Off" {
			on++
			if as != "Two" {
				t.Errorf("button %q is on, want only Two", as)
			}
		}
	}
	if on != 1 {
		t.Fatalf("%d buttons of the radio group are on, want 1", on)
	}
}

// TestReviewInteractiveUnknownButtonStateRejected: filling a checkbox or
// radio group with a value that is none of its widgets' states (an export
// value "On" against a box whose state is "Yes", say) stored /V /On while
// every widget kept /AS /Off — the field reported "On" but showed
// unchecked. Such a value is now rejected like an unknown choice option.
func TestReviewInteractiveUnknownButtonStateRejected(t *testing.T) {
	doc := New()
	p := doc.AddPage()
	if err := p.AddCheckbox("cb", 50, 50, 12, FieldOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := p.AddRadioButton("rg", "One", 50, 80, 12, FieldOptions{}); err != nil {
		t.Fatal(err)
	}
	raw := docBytes(t, doc)
	for _, vals := range []map[string]string{{"cb": "On"}, {"rg": "Three"}} {
		u := Update(NewReaderOrFail(t, raw))
		if err := u.SetFormValues(vals); err == nil {
			var out bytes.Buffer
			if _, err := u.WriteTo(&out); err != nil {
				t.Fatal(err)
			}
			r := NewReaderOrFail(t, out.Bytes())
			for _, w := range r.formWidgets() {
				t.Logf("%s: V=%v AS=%v", w.field.Name, r.resolve(w.fieldD["V"]), r.resolve(w.dict["AS"]))
			}
			t.Errorf("SetFormValues(%v) accepted a state no widget has", vals)
		}
		if _, err := New().FillFormInteractive(NewReaderOrFail(t, raw), vals); err == nil {
			t.Errorf("FillFormInteractive(%v) accepted a state no widget has", vals)
		}
	}
	// Valid states and clearing still work.
	u := Update(NewReaderOrFail(t, raw))
	if err := u.SetFormValues(map[string]string{"cb": "Yes", "rg": "One"}); err != nil {
		t.Fatal(err)
	}
	if err := u.SetFormValues(map[string]string{"cb": "Off", "rg": ""}); err != nil {
		t.Fatal(err)
	}
}
