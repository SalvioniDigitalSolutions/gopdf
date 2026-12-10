package gopdf

import (
	"bytes"
	"strings"
	"testing"
)

func buildTestPIIDocument(t *testing.T, lines []string, info Info) []byte {
	t.Helper()
	doc := New()
	doc.SetInfo(info)
	p := doc.AddPageSize(Letter)
	p.SetFont(Helvetica, 11)
	y := 72.0
	for _, ln := range lines {
		p.Text(72, y, ln)
		y += 22
	}
	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		t.Fatalf("doc.WriteTo: %v", err)
	}
	return buf.Bytes()
}

func TestPIIRedactAllBuiltinsAndLuhnFiltering(t *testing.T) {
	pdfBytes := buildTestPIIDocument(t, []string{
		"Applicant: Jane Doe",
		"SSN: 123-45-6789",
		"Email: jane.doe+billing@example.org",
		"Phone: (415) 555-0199 and +44 20 7946 0958",
		"Card: 4532-0151-1283-0366 approved",
		"Part Number: 1234-5678-1234-5678 in stock",
		"IBAN: DE89 3704 0044 0532 0130 00",
		"Client IP: 203.0.113.42",
		"Release Version: 1.2.3 on 2026-04-12",
	}, Info{
		Title:  "Confidential Application",
		Author: "Secret Author",
	})

	fill := RGB(20, 20, 20)
	out, marks, err := applyPIIRedactionToPDFBytes(pdfBytes, PIIRedactOptions{
		BuiltinTypes:  []string{"all"},
		FillColor:     &fill,
		StripMetadata: true,
	})
	if err != nil {
		t.Fatalf("applyPIIRedactionToPDFBytes: %v", err)
	}
	if marks < 7 {
		t.Fatalf("markCount = %d, want >= 7", marks)
	}

	r, err := NewReader(out)
	if err != nil {
		t.Fatalf("NewReader(out): %v", err)
	}
	text, err := r.PageText(0)
	if err != nil {
		t.Fatalf("PageText(0): %v", err)
	}

	// All sensitive PII items must be permanently removed.
	mustRemove := []string{
		"123-45-6789",
		"jane.doe+billing@example.org",
		"(415) 555-0199",
		"+44 20 7946 0958",
		"4532-0151-1283-0366",
		"DE89 3704 0044 0532 0130 00",
		"203.0.113.42",
	}
	for _, secret := range mustRemove {
		if strings.Contains(text, secret) {
			t.Errorf("PII %q still present in redacted text:\n%s", secret, text)
		}
	}

	// Non-Luhn 16-digit part number, safe prose, dates, and version numbers must remain intact!
	mustKeep := []string{
		"Jane Doe",
		"1234-5678-1234-5678",
		"approved",
		"in stock",
		"1.2.3",
		"2026-04-12",
	}
	for _, safe := range mustKeep {
		if !strings.Contains(text, safe) {
			t.Errorf("non-PII %q was unexpectedly removed from text:\n%s", safe, text)
		}
	}

	// Metadata must be stripped when StripMetadata is true.
	info := r.Info()
	if info.Author != "" || info.Title != "" {
		t.Errorf("expected stripped metadata, got Info=%+v", info)
	}
}

func TestPIIRedactCreditCardLuhnAndMetadataKeep(t *testing.T) {
	// Verify Luhn unit helper directly as well as full PDF redaction.
	if !isValidLuhn("4532-0151-1283-0366") {
		t.Error("expected Visa test number to pass Luhn")
	}
	if !isValidLuhn("3782 822463 10005") {
		t.Error("expected Amex test number to pass Luhn")
	}
	if isValidLuhn("1234-5678-1234-5678") {
		t.Error("expected 1234-5678-1234-5678 to fail Luhn")
	}
	if isValidLuhn("0000-0000-0000-0000") {
		t.Error("expected all-zeros to fail Luhn")
	}

	pdfBytes := buildTestPIIDocument(t, []string{
		"Amex: 3782 822463 10005",
		"SKU: 4532-0151-1283-0365", // last digit off by 1 -> fails Luhn
	}, Info{
		Title: "Keep Me",
	})

	out, marks, err := applyPIIRedactionToPDFBytes(pdfBytes, PIIRedactOptions{
		BuiltinTypes:  []string{"credit_card"},
		StripMetadata: false,
	})
	if err != nil {
		t.Fatalf("applyPIIRedactionToPDFBytes: %v", err)
	}
	if marks == 0 {
		t.Fatal("expected at least 1 credit card redaction mark")
	}

	r, err := NewReader(out)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	text, err := r.PageText(0)
	if err != nil {
		t.Fatalf("PageText: %v", err)
	}
	if strings.Contains(text, "3782 822463 10005") {
		t.Errorf("valid Amex card still present:\n%s", text)
	}
	if !strings.Contains(text, "4532-0151-1283-0365") {
		t.Errorf("non-Luhn SKU was over-redacted:\n%s", text)
	}
	if r.Info().Title != "Keep Me" {
		t.Errorf("StripMetadata=false should preserve Info.Title, got %q", r.Info().Title)
	}
}

func TestPIIRedactCustomPatternsAndErrors(t *testing.T) {
	pdfBytes := buildTestPIIDocument(t, []string{
		"Case ID: CASE-2026-9981",
		"Public Ref: PUB-100",
	}, Info{})

	out, marks, err := applyPIIRedactionToPDFBytes(pdfBytes, PIIRedactOptions{
		Patterns: []string{`\bCASE-\d{4}-\d{4}\b`},
	})
	if err != nil {
		t.Fatalf("custom pattern redaction: %v", err)
	}
	if marks != 1 {
		t.Fatalf("marks = %d, want 1", marks)
	}

	r, err := NewReader(out)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	text, err := r.PageText(0)
	if err != nil {
		t.Fatalf("PageText: %v", err)
	}
	if strings.Contains(text, "CASE-2026-9981") {
		t.Errorf("custom pattern match survived:\n%s", text)
	}
	if !strings.Contains(text, "PUB-100") {
		t.Errorf("unrelated text lost:\n%s", text)
	}

	// Unknown builtin type must fail cleanly.
	if _, _, err := applyPIIRedactionToPDFBytes(pdfBytes, PIIRedactOptions{
		BuiltinTypes: []string{"passport_mars"},
	}); err == nil {
		t.Error("expected error for unknown BuiltinType")
	}

	// Invalid custom regex must fail cleanly.
	if _, _, err := applyPIIRedactionToPDFBytes(pdfBytes, PIIRedactOptions{
		Patterns: []string{"[unclosed"},
	}); err == nil {
		t.Error("expected error for invalid custom regex")
	}

	// No rules & no StripMetadata returns PDF cleanly with 0 marks.
	outSame, marks0, err := applyPIIRedactionToPDFBytes(pdfBytes, PIIRedactOptions{})
	if err != nil || marks0 != 0 || !bytes.Equal(outSame, pdfBytes) {
		t.Errorf("no-op redaction: marks=%d err=%v equal=%v", marks0, err, bytes.Equal(outSame, pdfBytes))
	}
}
