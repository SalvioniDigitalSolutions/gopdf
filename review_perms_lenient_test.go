package gopdf

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// editEncryptP rewrites the /P value of the (uncompressed) /Encrypt
// dictionary in place, keeping the file length so the xref stays valid.
func editEncryptP(t *testing.T, raw []byte, newP func(old int32) int32) []byte {
	t.Helper()
	r, err := NewReaderPassword(raw, "user")
	if err != nil {
		t.Fatal(err)
	}
	enc := r.resolve(r.trailer["Encrypt"]).(Dict)
	pVal, ok := toInt(r.resolve(enc["P"]))
	if !ok {
		t.Fatal("no /P in /Encrypt")
	}
	old := []byte(fmt.Sprintf("/P %d", int32(pVal)))
	if n := bytes.Count(raw, old); n != 1 {
		t.Fatalf("found %q %d times, want once", old, n)
	}
	repl := []byte(fmt.Sprintf("/P %d", newP(int32(pVal))))
	return replaceSameLen(t, raw, old, repl)
}

// An AES-256 file whose /P was edited after encryption (so /Perms disagrees)
// opens, as it does in other readers, but is reported as unverified.
func TestReviewPermsMismatchOpensWithWarning(t *testing.T) {
	for _, method := range []EncryptionMethod{AES256, AES256GCM} {
		t.Run(fmt.Sprintf("method_%d", method), func(t *testing.T) {
			doc := New()
			doc.AddPage().Text(72, 72, "Perms mismatch body")
			doc.Encrypt("user", "owner", AllowPrint, method)
			raw := docBytes(t, doc)

			// Grant every permission in /P only.
			edited := editEncryptP(t, raw, func(int32) int32 { return -4 })
			r, err := NewReaderPassword(edited, "user")
			if err != nil {
				t.Fatalf("file with /P edited did not open: %v", err)
			}
			if r.PermissionsVerified() {
				t.Error("PermissionsVerified() = true for a /P that disagrees with /Perms")
			}
			if err := r.PermissionsMismatch(); !errors.Is(err, ErrPermsTampered) {
				t.Errorf("PermissionsMismatch() = %v, want an ErrPermsTampered warning", err)
			}
			txt, err := r.PageText(0)
			if err != nil || !strings.Contains(txt, "Perms mismatch body") {
				t.Errorf("PageText = %q, %v", txt, err)
			}

			// The untouched file reports no mismatch.
			r0, err := NewReaderPassword(raw, "user")
			if err != nil {
				t.Fatal(err)
			}
			if !r0.PermissionsVerified() || r0.PermissionsMismatch() != nil {
				t.Errorf("valid file: verified=%v mismatch=%v", r0.PermissionsVerified(), r0.PermissionsMismatch())
			}
		})
	}
}

// Setting the "no MAC required" bit in /P (and hiding the other MAC hints)
// must not switch off a MAC that /Perms says is required.
func TestReviewPermsMismatchKeepsMACRequired(t *testing.T) {
	doc := New()
	doc.AddPage().Text(72, 72, "MAC protected")
	doc.Encrypt("user", "owner", AllowPrint, AES256)
	doc.EnableEncryptionMAC(MACSHA256)
	raw := docBytes(t, doc)

	edited := editEncryptP(t, raw, func(p int32) int32 { return p | 1<<12 })
	edited = bytes.ReplaceAll(edited, []byte("/KDFSalt"), []byte("/KDFXalt"))
	edited = bytes.ReplaceAll(edited, []byte("/AuthCode"), []byte("/AuthXode"))

	r, err := NewReaderPassword(edited, "user")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if r.PermissionsVerified() || r.PermissionsMismatch() == nil {
		t.Errorf("verified=%v mismatch=%v, want false and a warning", r.PermissionsVerified(), r.PermissionsMismatch())
	}
	if !r.MACRequired() {
		t.Fatal("MACRequired() = false after /P was edited; /Perms still requires a MAC")
	}
	if err := r.VerifyMAC(); err == nil {
		t.Fatal("VerifyMAC accepted a file whose required MAC was stripped")
	}
}
