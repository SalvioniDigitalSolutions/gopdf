package gopdf

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublicKeyEncryptionRoundTrip(t *testing.T) {
	aliceCert, aliceSigner := testSigner(t, "Alice")
	bobCert, bobSigner := testSigner(t, "Bob")
	eveCert, eveSigner := testSigner(t, "Eve")
	aliceKey := aliceSigner.(*rsa.PrivateKey)
	bobKey := bobSigner.(*rsa.PrivateKey)
	eveKey := eveSigner.(*rsa.PrivateKey)

	for _, tc := range []struct {
		name   string
		method EncryptionMethod
	}{
		{"AES128", AES128},
		{"AES256", AES256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := New()
			doc.SetInfo(Info{Title: "Top Secret Plan"})
			p := doc.AddPage()
			p.SetFont(Helvetica, 12)
			p.Text(72, 72, "Public-key encrypted secret payload")
			doc.EncryptPublicKey([]Recipient{
				{Certificate: aliceCert, Permissions: AllowAll},
				{Certificate: bobCert, Permissions: AllowPrint},
			}, tc.method)

			pdfData := docBytes(t, doc)
			if bytes.Contains(pdfData, []byte("Public-key encrypted secret payload")) {
				t.Fatal("plaintext leaked into encrypted PDF bytes")
			}

			// Opening without a certificate/key must fail with ErrCertificateRequired.
			if _, err := NewReader(pdfData); !errors.Is(err, ErrCertificateRequired) {
				t.Fatalf("NewReader without key = %v, want ErrCertificateRequired", err)
			}

			// Alice opens with cert + key.
			rAlice, err := NewReaderPublicKey(pdfData, aliceCert, aliceKey)
			if err != nil {
				t.Fatalf("Alice could not open: %v", err)
			}
			txt, err := rAlice.PageText(0)
			if err != nil || !strings.Contains(txt, "Public-key encrypted secret payload") {
				t.Errorf("Alice extracted %q (err=%v)", txt, err)
			}
			if rAlice.Info().Title != "Top Secret Plan" {
				t.Errorf("Alice title = %q", rAlice.Info().Title)
			}

			// Bob opens with nil cert (matching by key alone) and from disk via OpenPublicKey.
			tmpPath := filepath.Join(t.TempDir(), "pubsec.pdf")
			if err := os.WriteFile(tmpPath, pdfData, 0o600); err != nil {
				t.Fatal(err)
			}
			rBob, err := OpenPublicKey(tmpPath, nil, bobKey)
			if err != nil {
				t.Fatalf("Bob could not open: %v", err)
			}
			if got, _ := rBob.PageText(0); !strings.Contains(got, "Public-key encrypted secret payload") {
				t.Errorf("Bob extracted %q", got)
			}

			// Eve must be rejected.
			if _, err := NewReaderPublicKey(pdfData, eveCert, eveKey); !errors.Is(err, ErrCertificateRequired) {
				t.Errorf("Eve open = %v, want ErrCertificateRequired", err)
			}
		})
	}
}

func TestCMSEnvelopedDataOpenSSLInteroperability(t *testing.T) {
	opensslBin, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl not installed")
	}
	cert, signer := testSigner(t, "OpenSSL Recipient")
	key := signer.(*rsa.PrivateKey)

	payload := []byte("01234567890123456789\xFF\xFF\xFF\xFC") // 24-byte PDF seed+perms
	envDER, err := buildCMSEnvelopedData(cert, payload, true)
	if err != nil {
		t.Fatal(err)
	}

	// Verify our own decryptor first.
	got, err := decryptCMSEnvelopedData(envDER, cert, key)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("self decrypt = (%x, %v), want %x", got, err, payload)
	}

	// Verify OpenSSL decrypts our DER EnvelopedData identically.
	dir := t.TempDir()
	envPath := filepath.Join(dir, "env.der")
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	outPath := filepath.Join(dir, "plain.bin")
	if err := os.WriteFile(envPath, envDER, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(opensslBin, "cms", "-decrypt", "-inform", "DER",
		"-in", envPath, "-recip", certPath, "-inkey", keyPath, "-out", outPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("openssl cms -decrypt failed: %v\n%s", err, out)
	}
	plain, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain, payload) {
		t.Errorf("openssl decrypted %x, want %x", plain, payload)
	}
}

func TestPublicKeyValidationAndPadding(t *testing.T) {
	if _, err := buildPubKeyCrypt(nil, AES128); err == nil {
		t.Error("buildPubKeyCrypt(nil) succeeded")
	}
	if _, err := pkcs7Unpad([]byte{1, 2, 3}, 16); err == nil {
		t.Error("pkcs7Unpad accepted misaligned block")
	}
	if _, err := pkcs7Unpad(make([]byte, 16), 16); err == nil {
		t.Error("pkcs7Unpad accepted 0 pad byte")
	}
	// Verify crypto.Decrypter interface check with a random key.
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	var _ crypto.Decrypter = k
}
