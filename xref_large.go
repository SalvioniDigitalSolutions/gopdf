package gopdf

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
)

// classicXrefMaxOffset is the largest byte offset an entry of a classic
// cross-reference table can hold: its field is ten decimal digits, so an
// object past 9.3 GiB was written with an eleven-digit field, which moves
// every later entry and breaks the table.
const classicXrefMaxOffset = 9_999_999_999

// writeXrefStream writes a cross-reference stream, object num, at the
// writer's position, listing each object of nums (and itself) as in use
// at generation 0 at offset(n), then the startxref that points to it. A
// file whose objects lie past what a classic table can address takes
// one in its place: every reader of PDF 1.5 or later reads it, whatever
// the version in the header. trailer writes the trailer's entries other
// than /Size; the stream is never encrypted.
func writeXrefStream(ow *offsetWriter, num int, nums []int, offset func(int) int64, size int, trailer func(*offsetWriter)) error {
	at := ow.n
	entries := append(append(make([]int, 0, len(nums)+1), nums...), num)
	sort.Ints(entries)
	off := func(n int) int64 {
		if n == num {
			return at
		}
		return offset(n)
	}
	w2 := 4
	for _, n := range entries {
		if off(n) > 0xFFFFFFFF {
			w2 = 8
			break
		}
	}
	var data bytes.Buffer
	var index strings.Builder
	for i := 0; i < len(entries); {
		j := i
		for j+1 < len(entries) && entries[j+1] == entries[j]+1 {
			j++
		}
		fmt.Fprintf(&index, "%d %d ", entries[i], j-i+1)
		for _, n := range entries[i : j+1] {
			data.WriteByte(1)
			v := uint64(off(n))
			for shift := (w2 - 1) * 8; shift >= 0; shift -= 8 {
				data.WriteByte(byte(v >> uint(shift)))
			}
			data.WriteString("\x00\x00")
		}
		i = j + 1
	}
	payload, filter := data.Bytes(), ""
	if z, err := flateCompress(payload); err == nil {
		payload, filter = z, "/Filter /FlateDecode "
	}
	ow.obj, ow.gen = num, 0
	ow.printf("%d 0 obj\n<< /Type /XRef /W [1 %d 2] /Index [%s] /Size %d", num, w2, strings.TrimSpace(index.String()), size)
	if trailer != nil {
		trailer(ow)
	}
	ow.printf(" %s/Length %d >>\nstream\n", filter, len(payload))
	ow.Write(payload)
	ow.str("\nendstream\nendobj\n")
	ow.printf("startxref\n%d\n%%%%EOF\n", at)
	return ow.err
}
