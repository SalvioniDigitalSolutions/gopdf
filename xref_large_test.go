package gopdf

import (
	"bytes"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// virtualFile is a file of size padTo+len(tail): head, then blank lines
// up to padTo, then tail. It stands in for a file past 10 GB without
// writing one.
type virtualFile struct {
	head  []byte
	padTo int64
	tail  []byte
}

func (v *virtualFile) size() int64 { return v.padTo + int64(len(v.tail)) }

func (v *virtualFile) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		pos := off + int64(n)
		switch {
		case pos >= v.size():
			return n, io.EOF
		case pos < int64(len(v.head)):
			n += copy(p[n:], v.head[pos:])
		case pos < v.padTo:
			k := int64(len(p) - n)
			if rest := v.padTo - pos; rest < k {
				k = rest
			}
			for i := int64(0); i < k; i++ {
				p[n+int(i)] = '\n'
			}
			n += int(k)
		default:
			n += copy(p[n:], v.tail[pos-v.padTo:])
		}
	}
	return n, nil
}

// farOffset lies past what a classic cross-reference entry can hold.
const farOffset = int64(classicXrefMaxOffset) + 12345

// TestXrefStreamAddressesObjectsPastTenDigits: a classic table's offsets
// are ten digits, so an object past 9.3 GiB was written with an eleven-
// digit entry that shifted every later entry. Such files now end in a
// cross-reference stream, which must read back.
func TestXrefStreamAddressesObjectsPastTenDigits(t *testing.T) {
	var head bytes.Buffer
	head.WriteString("%PDF-1.7\n")
	offsets := map[int]int64{}
	obj := func(w *bytes.Buffer, base int64, num int, body string) {
		offsets[num] = base + int64(w.Len())
		fmt.Fprintf(w, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	obj(&head, 0, 1, "<< /Type /Catalog /Pages 2 0 R >>")
	obj(&head, 0, 2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	obj(&head, 0, 3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] >>")

	var tail bytes.Buffer
	obj(&tail, farOffset, 4, "<< /Title (Far away) >>")
	ow := &offsetWriter{w: &tail, n: farOffset + int64(tail.Len())}
	err := writeXrefStream(ow, 5, []int{1, 2, 3, 4}, func(n int) int64 { return offsets[n] }, 6, func(ow *offsetWriter) {
		ow.str(" /Root 1 0 R /Info 4 0 R")
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(tail.Bytes(), []byte("/W [1 8 2]")) {
		t.Errorf("offsets past 4 GiB need an 8-byte field:\n%q", tail.Bytes())
	}
	v := &virtualFile{head: head.Bytes(), padTo: farOffset, tail: tail.Bytes()}
	r, err := NewReaderFrom(v, v.size())
	if err != nil {
		t.Fatal(err)
	}
	if r.NumPages() != 1 || r.Info().Title != "Far away" {
		t.Errorf("read back %d pages, title %q", r.NumPages(), r.Info().Title)
	}
}

// TestUpdatePastTenDigitsAppendsAStreamSection: an incremental update of
// a file with a classic table, whose new objects lie past ten digits of
// offset, is written as a cross-reference stream section whose /Prev is
// the classic table.
func TestUpdatePastTenDigitsAppendsAStreamSection(t *testing.T) {
	doc := New()
	doc.AddPage()
	src := docBytes(t, doc)
	if !bytes.Contains(src, []byte("\nxref\n")) {
		t.Fatal("the source should have a classic table")
	}
	u := Update(NewReaderOrFail(t, src))
	num := u.nextID
	u.nextID++

	var tail bytes.Buffer
	offsets := map[int]int64{num: farOffset}
	fmt.Fprintf(&tail, "%d 0 obj\n<< /Title (Updated far away) >>\nendobj\n", num)
	ow := &offsetWriter{w: &tail, n: farOffset + int64(tail.Len())}
	if err := u.writeXref(ow, []int{num}, offsets, num); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(tail.Bytes(), []byte("\nxref\n")) || !bytes.Contains(tail.Bytes(), []byte("/Type /XRef")) {
		t.Fatalf("update section is not a stream:\n%q", tail.Bytes())
	}
	v := &virtualFile{head: src, padTo: farOffset, tail: tail.Bytes()}
	r, err := NewReaderFrom(v, v.size())
	if err != nil {
		t.Fatal(err)
	}
	if r.NumPages() != 1 || r.Info().Title != "Updated far away" {
		t.Errorf("read back %d pages, title %q", r.NumPages(), r.Info().Title)
	}
}

// TestObjectStreamsStayReadable: every packed object went into one object
// stream, which gopdf's own reader refuses past 64 MiB decoded (and other
// readers decode whole to reach any object in it). Objects are now spread
// over streams of at most objStmMaxObjects objects and objStmMaxBytes.
func TestObjectStreamsStayReadable(t *testing.T) {
	if testing.Short() {
		t.Skip("writes an 80 MB document")
	}
	doc := New()
	doc.CompressObjects = true
	big := strings.Repeat("x", 1<<20)
	const bigNotes, smallNotes = 80, 24000
	for i := 0; i < bigNotes; i++ {
		doc.AddPage().AddSquareAnnotation(10, 10, 50, 50, fmt.Sprintf("%d %s", i, big), NoteOptions{})
	}
	p := doc.AddPage()
	for i := 0; i < smallNotes; i++ {
		p.AddSquareAnnotation(10, 10, 5, 5, fmt.Sprint(i), NoteOptions{})
	}
	out := docBytes(t, doc)

	r := NewReaderOrFail(t, out)
	var streams, packed int
	for num, e := range r.xref {
		if e.inObjStm {
			packed++
			continue
		}
		stm, ok := r.resolve(Ref{Num: num}).(*rawStream)
		if !ok || r.resolve(stm.dict["Type"]) != Name("ObjStm") {
			continue
		}
		streams++
		n, _ := toInt(r.resolve(stm.dict["N"]))
		data, err := r.decodeStream(stm.dict, stm.data)
		if err != nil {
			t.Fatalf("object stream %d: %v", num, err)
		}
		if n > objStmMaxObjects || (n > 1 && len(data) > objStmMaxBytes+1024) {
			t.Errorf("object stream %d holds %d objects in %d bytes", num, n, len(data))
		}
	}
	if streams < 3 || packed < bigNotes+smallNotes {
		t.Errorf("%d object streams for %d packed objects", streams, packed)
	}
	for _, pg := range []int{0, bigNotes - 1} {
		an, err := r.Annotations(pg)
		if err != nil || len(an) != 1 || !strings.HasPrefix(an[0].Contents, strconv.Itoa(pg)+" xxx") {
			t.Errorf("page %d annotations: %d, err %v", pg, len(an), err)
		}
	}
	an, err := r.Annotations(bigNotes)
	if err != nil || len(an) != smallNotes || an[smallNotes-1].Contents != strconv.Itoa(smallNotes-1) {
		t.Errorf("last page: %d annotations, err %v", len(an), err)
	}

	if _, err := exec.LookPath("pdfinfo"); err == nil {
		cmd := exec.Command("pdfinfo", "-")
		cmd.Stdin = bytes.NewReader(out)
		res, err := cmd.CombinedOutput()
		if err != nil || !regexp.MustCompile(`Pages:\s+81`).Match(res) || bytes.Contains(res, []byte("Error")) {
			t.Errorf("pdfinfo: %v\n%s", err, res)
		}
	}
}
