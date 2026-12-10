package gopdf

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"
)

// diamondNumberTree returns objects for a number tree whose every
// intermediate node lists the same child twice, so a walker that does not
// remember where it has been visits the single leaf 2^depth times. The
// root is object 10; the leaf maps key 0 to value.
func diamondNumberTree(depth int, value string) map[int]string {
	objs := map[int]string{}
	for i := 0; i < depth; i++ {
		objs[10+i] = fmt.Sprintf("<< /Kids [%d 0 R %d 0 R] >>", 11+i, 11+i)
	}
	objs[10+depth] = "<< /Nums [0 " + value + "] >>"
	return objs
}

func TestReviewStructure_PageLabelsDiamondNumberTree(t *testing.T) {
	objs := diamondNumberTree(20, "<< /S /D >>")
	objs[1] = "<< /Type /Catalog /Pages 2 0 R /PageLabels 10 0 R >>"
	objs[2] = "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"
	objs[3] = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>"
	r, err := NewReader(buildClassicPDF(t, objs, nil, "/Root 1 0 R"))
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	if got := len(r.PageLabels()); got != 1 {
		t.Fatalf("PageLabels returned %d ranges for a tree with one entry, want 1", got)
	}
}

func TestReviewStructure_ParentTreeAliasedNodesVisitedOnce(t *testing.T) {
	// Node 10 has /Kids [20 0 R 21 0 R]; both 20 and 21 are just "11 0 R",
	// so the leaf 11 is reached through two different references. Each
	// alias level doubles the work unless the walker deduplicates on the
	// object it finally reaches.
	const depth = 18
	objs := map[int]string{}
	node := func(i int) int { return 100 + 3*i }
	alias := func(i, k int) int { return 101 + 3*i + k }
	for i := 0; i < depth; i++ {
		objs[node(i)] = fmt.Sprintf("<< /Kids [%d 0 R %d 0 R] >>", alias(i+1, 0), alias(i+1, 1))
		objs[alias(i+1, 0)] = fmt.Sprintf("%d 0 R", node(i+1))
		objs[alias(i+1, 1)] = fmt.Sprintf("%d 0 R", node(i+1))
	}
	objs[node(depth)] = "<< /Nums [0 [5 0 R]] >>"
	objs[1] = fmt.Sprintf("<< /Type /Catalog /Pages 2 0 R /StructTreeRoot 4 0 R /PageLabels %d 0 R >>", node(0))
	objs[2] = "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"
	objs[3] = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /StructParents 0 >>"
	objs[4] = fmt.Sprintf("<< /Type /StructTreeRoot /K 5 0 R /ParentTree %d 0 R >>", node(0))
	objs[5] = "<< /Type /StructElem /S /P /P 4 0 R /Pg 3 0 R /K 0 >>"
	r, err := NewReader(buildClassicPDF(t, objs, nil, "/Root 1 0 R"))
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	if got := len(r.numberTree(r.resolve(r.Catalog()["PageLabels"]), 0)); got != 1 {
		t.Fatalf("numberTree returned %d entries for a tree with one entry, want 1", got)
	}
	if n := r.StructNodeForMCID(0, 0); n == nil || n.Role != "P" {
		t.Fatalf("StructNodeForMCID(0,0) = %+v, want the /P element", n)
	}
}

// TestReviewStructure_RepairTrailerSearchLinear checks that recovering the
// trailer of a damaged file does not re-parse the rest of the file from
// every "trailer" keyword: "trailer(" repeated n times made each attempt
// read a literal string running to the end of the file, O(n^2) work and
// allocation for a file of size O(n).
func TestReviewStructure_RepairTrailerSearchLinear(t *testing.T) {
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	b.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	b.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
	b.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>\nendobj\n")
	const n = 6000
	for i := 0; i < n; i++ {
		b.WriteString("trailer(")
	}
	data := b.Bytes()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	r, err := NewReader(data)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	if !r.Repaired() || r.NumPages() != 1 {
		t.Fatalf("Repaired=%v NumPages=%d, want repaired 1-page document", r.Repaired(), r.NumPages())
	}
	// The quadratic version allocates ~n^2*8 bytes (hundreds of MB here);
	// linear work stays within a small multiple of the 48 KB input.
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 16<<20 {
		t.Fatalf("repairing a %d-byte file allocated %d bytes", len(data), alloc)
	}
}

// TestReviewStructure_ObjStmIndexAbove65535 checks the cross-reference
// stream of a CompressObjects document records each packed object's true
// index within its object stream (ISO 32000-1 §7.5.8.3 Table 18, type 2
// field 3). With a fixed two-byte field the index of the 65537th packed
// object wrapped to 0, which readers that trust the index (as the
// specification says they may) resolve to the wrong object.
func TestReviewStructure_ObjStmIndexAbove65535(t *testing.T) {
	doc := New()
	doc.CompressObjects = true
	p := doc.AddPage()
	for i := 0; i < 66000; i++ {
		doc.AddOutline(nil, fmt.Sprintf("o%d", i), p, 0)
	}
	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	r, err := NewReader(buf.Bytes())
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	packed, wrong := 0, 0
	for num, e := range r.xref {
		if !e.inObjStm {
			continue
		}
		packed++
		stm, err := r.loadObjStm(e.stmNum)
		if err != nil {
			t.Fatalf("loadObjStm(%d): %v", e.stmNum, err)
		}
		if e.stmIdx < 0 || e.stmIdx >= len(stm.byIndexNum) || stm.byIndexNum[e.stmIdx] != num {
			wrong++
		}
	}
	if packed <= 65536 {
		t.Fatalf("only %d packed objects; test needs more than 65536", packed)
	}
	if wrong != 0 {
		t.Fatalf("%d of %d packed objects have a wrong object-stream index in the xref stream", wrong, packed)
	}
}
