package gopdf

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"image"
	"image/color"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScrubReportPIICompleteAndDeepClone(t *testing.T) {
	pngStub := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	orig := &ScanConvertReport{
		TotalPages:             1,
		ScannedPages:           1,
		StructuredDataEmbedded: true,
		SignatureNames:         []string{"Sig1"},
		Warnings:               []string{"warn1"},
		Pages: []PageConvertReport{
			{
				Page: 0,
				Kind: PageScanned,
				Blocks: []ConvertedBlock{
					{
						Role: "P",
						Text: "Applicant SSN 123-45-6789 email alice.smith@example.org phone (415) 555-0199 card 4532-0151-1283-0366 SKU 1234-5678-1234-5678",
					},
					{
						Role: "P",
						Text: "Wire to DE89 3704 0044 0532 0130 00 from 203.0.113.42 ref CASE-2026-8841 for Project Nightingale.",
					},
				},
				TablesDetail: []ConvertedTable{
					{
						NumRows: 2,
						NumCols: 2,
						Rows: [][]string{
							{"Field", "Value"},
							{"SSN", "987-65-4321"},
						},
						Spans: []TableCellSpan{
							{Row: 1, Col: 1, RowSpan: 1, ColSpan: 1, Text: "Contact bob@corp.example or 198.51.100.7"},
						},
					},
				},
				KeyValues: []ConvertedKeyValue{
					{Key: "Email (alice.smith@example.org)", Value: "4532-0151-1283-0366"},
				},
				Footnotes: []ConvertedFootnote{
					{Marker: "1", Text: "Verified via +44 20 7946 0958 and CASE-2026-1001"},
				},
				Captions: []ConvertedCaption{
					{Kind: "figure", Label: "Fig 1 (CASE-2026-2222)", Text: "Owner email owner@example.net"},
				},
				Barcodes: []ConvertedBarcode{
					{Format: "QR", Value: "SSN=123-45-6789"},
				},
				Formulas: []ConvertedFormula{
					{Text: "id = 123-45-6789", LaTeX: `\text{user}=alice.smith@example.org`},
				},
				ToCEntries: []ConvertedToCEntry{
					{Title: "Account DE89 3704 0044 0532 0130 00 Summary", PageLabel: "1", TargetPage: 0},
				},
				LowConfidenceWords: []LowConfidenceWord{
					{Text: "123-45-6789", Confidence: 0.42},
				},
				FiguresDetail: []ConvertedFigure{
					{
						Page:    0,
						Index:   0,
						Caption: "Badge for alice.smith@example.org",
						AltText: "Scan showing 203.0.113.42 and Project Nightingale",
						PNG:     pngStub,
					},
				},
			},
		},
		CrossPageLinks: []CrossPageLink{
			{FromPage: 0, ToPage: 0, FromBlock: 0, ToBlock: 1, Kind: "paragraph"},
		},
		MergedTables: []MergedTable{
			{
				StartPage: 0,
				EndPage:   0,
				NumCols:   2,
				Rows: [][]string{
					{"Client", "Card"},
					{"Alice", "3782 822463 10005"},
					{"Part", "1234-5678-1234-5678"},
				},
			},
		},
	}

	opts := PIIRedactOptions{
		BuiltinTypes: []string{"all"},
		Patterns:     []string{`\bCASE-\d{4}-\d{4}\b`},
	}

	scrubbed, n := scrubScanConvertReportPII(orig, opts)
	if scrubbed == nil {
		t.Fatal("scrubScanConvertReportPII returned nil")
	}
	if n < 15 {
		t.Fatalf("scrubbed count = %d, want >= 15", n)
	}

	// Verify deep-clone isolation: original report must remain completely untouched.
	if !strings.Contains(orig.Pages[0].Blocks[0].Text, "123-45-6789") {
		t.Error("original report Blocks[0] was mutated in place")
	}
	if orig.Pages[0].TablesDetail[0].Rows[1][1] != "987-65-4321" {
		t.Error("original report TablesDetail.Rows was mutated in place")
	}
	scrubbed.Pages[0].FiguresDetail[0].PNG[0] = 0x00
	if orig.Pages[0].FiguresDetail[0].PNG[0] != 0x89 {
		t.Error("original report FiguresDetail.PNG slice aliased scrubbed clone")
	}

	// Marshal scrubbed report to JSON and assert ZERO PII survived anywhere while
	// non-Luhn SKU and safe text remained intact.
	rawJSON, err := json.Marshal(scrubbed)
	if err != nil {
		t.Fatalf("json.Marshal(scrubbed): %v", err)
	}
	js := string(rawJSON)
	mustBeGone := []string{
		"123-45-6789",
		"987-65-4321",
		"alice.smith@example.org",
		"bob@corp.example",
		"owner@example.net",
		"(415) 555-0199",
		"+44 20 7946 0958",
		"4532-0151-1283-0366",
		"3782 822463 10005",
		"DE89 3704 0044 0532 0130 00",
		"203.0.113.42",
		"198.51.100.7",
		"CASE-2026-8841",
		"CASE-2026-1001",
		"CASE-2026-2222",
	}
	for _, secret := range mustBeGone {
		if strings.Contains(js, secret) {
			t.Errorf("PII %q leaked into scrubbed report JSON:\n%s", secret, js)
		}
	}
	if !strings.Contains(js, "[REDACTED]") {
		t.Error("expected [REDACTED] placeholder in scrubbed report JSON")
	}
	if !strings.Contains(js, "1234-5678-1234-5678") {
		t.Errorf("non-Luhn SKU was unexpectedly scrubbed:\n%s", js)
	}

	// Verify explicit Literals + custom replacement label via companion helper.
	scrubbedLit, nLit := scrubScanConvertReportPIIWithExtras(orig, opts, []string{"Project Nightingale"}, "[MASKED]")
	if nLit <= n {
		t.Errorf("with literals count = %d, want > %d", nLit, n)
	}
	litJSON, _ := json.Marshal(scrubbedLit)
	if strings.Contains(string(litJSON), "Project Nightingale") {
		t.Error("literal 'Project Nightingale' leaked into scrubbed report")
	}
	if !strings.Contains(string(litJSON), "[MASKED]") {
		t.Error("custom replacement [MASKED] missing")
	}

	// Nil safety check.
	if nilRep, n0 := scrubScanConvertReportPII(nil, opts); nilRep != nil || n0 != 0 {
		t.Errorf("nil report = (%v, %d), want (nil, 0)", nilRep, n0)
	}
}

func TestReattachScrubbedReportJSONPDFA3u(t *testing.T) {
	font, err := LoadFont(testFontPath(t))
	if err != nil {
		t.Fatal(err)
	}

	// Build a valid PDF/A-3u document with PII on the page AND an unscrubbed
	// report.json associated file attached.
	doc := New()
	doc.SetInfo(Info{Title: "Patient Intake", Author: "Clinic"})
	doc.SetPDFA(PDFA3u)
	doc.docLang = "en-US"
	p := doc.AddPageSize(Letter)
	p.SetFont(font, 12)
	p.Text(72, 96, "Patient SSN: 123-45-6789")
	p.Text(72, 120, "Email: patient@example.org")
	p.Text(72, 144, "Public Clinic ID: CLN-42")

	origReport := &ScanConvertReport{
		TotalPages:             1,
		ScannedPages:           1,
		PDFA:                   PDFA3u,
		StructuredDataEmbedded: true,
		Pages: []PageConvertReport{
			{
				Page: 0,
				Kind: PageScanned,
				Blocks: []ConvertedBlock{
					{Role: "P", Text: "Patient SSN: 123-45-6789"},
					{Role: "P", Text: "Email: patient@example.org"},
					{Role: "P", Text: "Public Clinic ID: CLN-42"},
				},
			},
		},
	}
	origJSON, err := json.MarshalIndent(origReport, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.AttachAssociatedFile("report.json", "Structured conversion report", "application/json", "Data", origJSON); err != nil {
		t.Fatal(err)
	}

	var srcBuf bytes.Buffer
	if _, err := doc.WriteTo(&srcBuf); err != nil {
		t.Fatalf("doc.WriteTo: %v", err)
	}
	srcPDF := srcBuf.Bytes()

	// Sanity: source passes CheckPDFA(PDFA3u) before redaction.
	rSrc := NewReaderOrFail(t, srcPDF)
	if issues := rSrc.CheckPDFA(PDFA3u); len(issues) != 0 {
		t.Fatalf("source CheckPDFA(PDFA3u) failed: %v", issues)
	}

	// Step 1: Redact PII (keeping XMP intact so PDF/A-3u remains valid).
	redactOpts := PIIRedactOptions{
		BuiltinTypes:  []string{"ssn", "email"},
		StripMetadata: false,
	}
	redactedPDF, marks, err := applyPIIRedactionToPDFBytes(srcPDF, redactOpts)
	if err != nil {
		t.Fatalf("applyPIIRedactionToPDFBytes: %v", err)
	}
	if marks < 2 {
		t.Fatalf("marks = %d, want >= 2", marks)
	}
	rMid := NewReaderOrFail(t, redactedPDF)
	if got := len(rMid.Attachments()); got != 0 {
		t.Fatalf("expected Redact to drop attachments, still has %d", got)
	}

	// Step 2: Scrub report and re-attach as valid PDF/A-3 Associated File.
	scrubbed, nScrub := scrubScanConvertReportPII(origReport, redactOpts)
	if nScrub < 2 {
		t.Fatalf("nScrub = %d, want >= 2", nScrub)
	}
	finalPDF, err := reattachScrubbedReportJSON(redactedPDF, scrubbed)
	if err != nil {
		t.Fatalf("reattachScrubbedReportJSON: %v", err)
	}

	// Verify PDF/A-3u compliance passes with 0 issues!
	rFinal := NewReaderOrFail(t, finalPDF)
	if issues := rFinal.CheckPDFA(PDFA3u); len(issues) != 0 {
		t.Fatalf("CheckPDFA(PDFA3u) after reattach failed (%d): %v", len(issues), issues)
	}

	// Verify attachment metadata & clean scrubbed payload.
	atts := rFinal.Attachments()
	if len(atts) != 1 {
		t.Fatalf("rFinal.Attachments() = %d, want 1", len(atts))
	}
	att := atts[0]
	if att.Name != "report.json" {
		t.Errorf("att.Name = %q, want report.json", att.Name)
	}
	if att.MIMEType != "application/json" {
		t.Errorf("att.MIMEType = %q, want application/json", att.MIMEType)
	}
	if att.AFRelationship != "Data" {
		t.Errorf("att.AFRelationship = %q, want Data", att.AFRelationship)
	}
	if att.Modified.IsZero() {
		t.Error("expected non-zero Modified date on reattached report.json")
	}
	data, err := att.Data()
	if err != nil {
		t.Fatalf("att.Data(): %v", err)
	}
	if strings.Contains(string(data), "123-45-6789") || strings.Contains(string(data), "patient@example.org") {
		t.Errorf("PII leaked into re-attached report.json:\n%s", string(data))
	}
	if !strings.Contains(string(data), "CLN-42") || !strings.Contains(string(data), "[REDACTED]") {
		t.Errorf("re-attached report.json missing expected content:\n%s", string(data))
	}
	var parsed ScanConvertReport
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("json.Unmarshal re-attached report.json: %v", err)
	}
	if !parsed.StructuredDataEmbedded {
		t.Error("expected StructuredDataEmbedded=true in re-attached report.json")
	}

	// Verify ZERO PII survives in page text OR raw PDF bytes.
	txt, err := rFinal.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(txt, "123-45-6789") || strings.Contains(txt, "patient@example.org") {
		t.Errorf("PII leaked in page text: %q", txt)
	}
	if bytes.Contains(finalPDF, []byte("123-45-6789")) || bytes.Contains(finalPDF, []byte("patient@example.org")) {
		t.Error("PII bytes survived in final PDF stream")
	}

	// Also verify direct replacement path when source PDF ALREADY carries an old report.json.
	replacedPDF, err := reattachScrubbedReportJSON(srcPDF, scrubbed)
	if err != nil {
		t.Fatalf("reattachScrubbedReportJSON(replace existing): %v", err)
	}
	rRep := NewReaderOrFail(t, replacedPDF)
	if issues := rRep.CheckPDFA(PDFA3u); len(issues) != 0 {
		t.Fatalf("CheckPDFA(PDFA3u) after replacing existing report.json failed: %v", issues)
	}
	repAtts := rRep.Attachments()
	if len(repAtts) != 1 {
		t.Fatalf("replaced Attachments() = %d, want 1", len(repAtts))
	}
	repData, err := repAtts[0].Data()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(repData), "123-45-6789") {
		t.Error("replaced report.json still contains old PII")
	}

	runQPDFCheckIfAvailable(t, finalPDF, "reattach-pdfa3u.pdf")
	runQPDFCheckIfAvailable(t, replacedPDF, "reattach-replace-pdfa3u.pdf")
}

func TestPostConvertPseudonymizationRoundTrip(t *testing.T) {
	src := buildTestPIIDocument(t, []string{
		"Primary SSN: 123-45-6789 and repeat 123-45-6789",
		"Secondary SSN: 987-65-4321",
		"Email: jane.doe@example.org",
		"Card: 4532-0151-1283-0366 SKU: 1234-5678-1234-5678",
		"Case: CASE-2026-4455 handled by Ada Lovelace",
	}, Info{
		Title:  "Case for Ada Lovelace",
		Author: "jane.doe@example.org",
	})

	out, tokenMap, count, err := applyPIIPseudonymizationToPDFBytes(src, PIIPseudonymizeOptions{
		BuiltinTypes:  []string{"ssn", "email", "credit_card"},
		Patterns:      []string{`\bCASE-\d{4}-\d{4}\b`},
		Literals:      []string{"Ada Lovelace"},
		StripMetadata: false,
	})
	if err != nil {
		t.Fatalf("applyPIIPseudonymizationToPDFBytes: %v", err)
	}
	if count == 0 {
		t.Fatal("expected count > 0")
	}
	if len(tokenMap) != 6 {
		t.Fatalf("len(tokenMap) = %d, want 6; got %+v", len(tokenMap), tokenMap)
	}

	// Verify deterministic token assignments.
	if tokenMap["[SSN_1]"] != "123-45-6789" {
		t.Errorf("tokenMap[[SSN_1]] = %q, want 123-45-6789", tokenMap["[SSN_1]"])
	}
	if tokenMap["[SSN_2]"] != "987-65-4321" {
		t.Errorf("tokenMap[[SSN_2]] = %q, want 987-65-4321", tokenMap["[SSN_2]"])
	}
	if tokenMap["[EMAIL_1]"] != "jane.doe@example.org" {
		t.Errorf("tokenMap[[EMAIL_1]] = %q, want jane.doe@example.org", tokenMap["[EMAIL_1]"])
	}
	if tokenMap["[CREDIT_CARD_1]"] != "4532-0151-1283-0366" {
		t.Errorf("tokenMap[[CREDIT_CARD_1]] = %q, want 4532-0151-1283-0366", tokenMap["[CREDIT_CARD_1]"])
	}
	if tokenMap["[PATTERN_1]"] != "CASE-2026-4455" {
		t.Errorf("tokenMap[[PATTERN_1]] = %q, want CASE-2026-4455", tokenMap["[PATTERN_1]"])
	}
	if tokenMap["[LITERAL_1]"] != "Ada Lovelace" {
		t.Errorf("tokenMap[[LITERAL_1]] = %q, want Ada Lovelace", tokenMap["[LITERAL_1]"])
	}

	rOut := NewReaderOrFail(t, out)
	txt, err := rOut.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	for tok, origVal := range tokenMap {
		if strings.Contains(txt, origVal) {
			t.Errorf("original PII %q still readable after pseudonymization:\n%s", origVal, txt)
		}
		if !strings.Contains(txt, tok) {
			t.Errorf("token %q missing from pseudonymized text:\n%s", tok, txt)
		}
		if bytes.Contains(out, []byte(origVal)) {
			t.Errorf("original PII %q survived in raw pseudonymized PDF bytes", origVal)
		}
	}
	if !strings.Contains(txt, "1234-5678-1234-5678") {
		t.Errorf("non-Luhn SKU was unexpectedly modified:\n%s", txt)
	}
	// Repeated SSN must appear twice as the exact same token [SSN_1].
	if strings.Count(txt, "[SSN_1]") < 2 {
		t.Errorf("expected deterministic reuse of [SSN_1] twice, got text:\n%s", txt)
	}

	// Verify full round-trip reversal using the returned tokenMap!
	var revSubs []Pseudonym
	for tok, origVal := range tokenMap {
		revSubs = append(revSubs, Pseudonym{From: tok, To: origVal})
	}
	var revBuf bytes.Buffer
	if _, err := Pseudonymize(rOut, &revBuf, revSubs); err != nil {
		t.Fatalf("reverse Pseudonymize: %v", err)
	}
	rRev := NewReaderOrFail(t, revBuf.Bytes())
	revTxt, err := rRev.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, origVal := range tokenMap {
		if !strings.Contains(revTxt, origVal) {
			t.Errorf("reversed PDF missing restored value %q:\n%s", origVal, revTxt)
		}
	}

	// Verify LabelPrefix + StripMetadata.
	outPref, prefMap, _, err := applyPIIPseudonymizationToPDFBytes(src, PIIPseudonymizeOptions{
		BuiltinTypes:  []string{"ssn"},
		LabelPrefix:   "PII",
		StripMetadata: true,
	})
	if err != nil {
		t.Fatalf("prefixed pseudonymization: %v", err)
	}
	if prefMap["[PII_SSN_1]"] != "123-45-6789" {
		t.Errorf("prefMap = %+v, want [PII_SSN_1]", prefMap)
	}
	rPref := NewReaderOrFail(t, outPref)
	if info := rPref.Info(); info.Title != "" || info.Author != "" {
		t.Errorf("StripMetadata=true left Info=%+v", info)
	}

	// Verify error handling.
	if _, _, _, err := applyPIIPseudonymizationToPDFBytes(src, PIIPseudonymizeOptions{
		BuiltinTypes: []string{"unknown_kind"},
	}); err == nil {
		t.Error("expected error for unknown BuiltinType")
	}
	if _, _, _, err := applyPIIPseudonymizationToPDFBytes(src, PIIPseudonymizeOptions{
		Patterns: []string{"[bad"},
	}); err == nil {
		t.Error("expected error for invalid regex")
	}
}

func TestPostConvertEncryptionAndMetadataOverride(t *testing.T) {
	doc := New()
	doc.SetInfo(Info{Title: "Original Title", Author: "Original Author", Subject: "Original Subject"})
	doc.docLang = "en-US"
	p1 := doc.AddPageSize(Letter)
	p1.op("/H1 << /MCID 0 >> BDC")
	p1.SetFont(Helvetica, 14)
	p1.Text(72, 80, "Confidential Chapter One")
	p1.op("EMC")
	doc.structElems = append(doc.structElems, docStructElem{
		role: "H1", page: p1, mcid: 0, actualText: "Confidential Chapter One",
	})
	if err := p1.AddTextField("notes", 72, 120, 200, 22, FieldOptions{Value: "Draft"}); err != nil {
		t.Fatal(err)
	}
	p2 := doc.AddPageSize(Letter)
	p2.SetFont(Helvetica, 12)
	p2.Text(72, 80, "Second Page Content")
	doc.AddOutline(nil, "Chapter One", p1, 72)
	doc.AddOutline(nil, "Chapter Two", p2, 72)
	if err := doc.AttachAssociatedFile("report.json", "Report", "application/json", "Data", []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	src := docBytes(t, doc)

	// Test MetadataOverride first.
	overwritten, err := applyMetadataOverrideToPDFBytes(src, MetadataOverride{
		Title:    "Overridden Title",
		Keywords: "secure, archival",
	})
	if err != nil {
		t.Fatalf("applyMetadataOverrideToPDFBytes: %v", err)
	}
	rMeta := NewReaderOrFail(t, overwritten)
	gotInfo := rMeta.Info()
	if gotInfo.Title != "Overridden Title" || gotInfo.Author != "Original Author" ||
		gotInfo.Subject != "Original Subject" || gotInfo.Keywords != "secure, archival" {
		t.Errorf("metadata override got Info=%+v", gotInfo)
	}

	for _, tc := range []struct {
		name   string
		method EncryptionMethod
	}{
		{"AES128", AES128},
		{"AES256", AES256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encBytes, err := applyOutputEncryptionToPDFBytes(overwritten, ScanEncryptionOptions{
				UserPassword:  "user-secret-123",
				OwnerPassword: "owner-master-456",
				Permissions:   AllowPrint | AllowAccessible,
				Method:        tc.method,
			})
			if err != nil {
				t.Fatalf("applyOutputEncryptionToPDFBytes(%s): %v", tc.name, err)
			}

			// Opening without password or with wrong password must fail with ErrPasswordRequired.
			if _, err := NewReader(encBytes); !errors.Is(err, ErrPasswordRequired) {
				t.Fatalf("expected ErrPasswordRequired without password, got %v", err)
			}
			if _, err := NewReaderPassword(encBytes, "wrong-password"); !errors.Is(err, ErrPasswordRequired) {
				t.Fatalf("expected ErrPasswordRequired with wrong password, got %v", err)
			}

			// Opening with either user or owner password succeeds and preserves everything!
			for _, pw := range []string{"user-secret-123", "owner-master-456"} {
				rEnc, err := NewReaderPassword(encBytes, pw)
				if err != nil {
					t.Fatalf("NewReaderPassword(%q): %v", pw, err)
				}
				if !rEnc.IsEncrypted() {
					t.Error("expected IsEncrypted() == true")
				}
				if rEnc.NumPages() != 2 {
					t.Fatalf("NumPages = %d, want 2", rEnc.NumPages())
				}
				txt0, err := rEnc.PageText(0)
				if err != nil || !strings.Contains(txt0, "Confidential Chapter One") {
					t.Errorf("page 0 text = %q (err=%v)", txt0, err)
				}
				txt1, err := rEnc.PageText(1)
				if err != nil || !strings.Contains(txt1, "Second Page Content") {
					t.Errorf("page 1 text = %q (err=%v)", txt1, err)
				}
				// Verify Bookmarks, Tags (/StructTreeRoot), AcroForm, Attachments, and Info survived!
				cat := rEnc.Catalog()
				if cat["Outlines"] == nil {
					t.Error("encryption dropped catalog /Outlines bookmarks")
				}
				if cat["StructTreeRoot"] == nil {
					t.Error("encryption dropped catalog /StructTreeRoot tags")
				}
				if fields := rEnc.FormFields(); len(fields) != 1 || fields[0].Name != "notes" {
					t.Errorf("encryption altered form fields: %+v", fields)
				}
				if atts := rEnc.Attachments(); len(atts) != 1 || atts[0].Name != "report.json" {
					t.Errorf("encryption altered attachments: %+v", atts)
				} else if attData, err := atts[0].Data(); err != nil || string(attData) != `{"ok":true}` {
					t.Errorf("encrypted attachment Data() = %q (%v)", string(attData), err)
				}
				if info := rEnc.Info(); info.Title != "Overridden Title" || info.Author != "Original Author" {
					t.Errorf("encrypted Info = %+v", info)
				}
			}
		})
	}
}

func makeSelfSignedTestCert(t *testing.T, cn string, keyKind string) (cert *x509.Certificate, signer any, certPEM, keyPEM []byte) {
	t.Helper()
	var pub any
	var keyDER []byte
	var keyBlockType string

	switch keyKind {
	case "rsa-pkcs1":
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		signer, pub = k, &k.PublicKey
		keyDER = x509.MarshalPKCS1PrivateKey(k)
		keyBlockType = "RSA PRIVATE KEY"
	case "ec-sec1":
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signer, pub = k, &k.PublicKey
		var err2 error
		keyDER, err2 = x509.MarshalECPrivateKey(k)
		if err2 != nil {
			t.Fatal(err2)
		}
		keyBlockType = "EC PRIVATE KEY"
	case "ec-pkcs8":
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signer, pub = k, &k.PublicKey
		var err2 error
		keyDER, err2 = x509.MarshalPKCS8PrivateKey(k)
		if err2 != nil {
			t.Fatal(err2)
		}
		keyBlockType = "PRIVATE KEY"
	case "ed25519-pkcs8":
		p, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signer, pub = k, p
		var err2 error
		keyDER, err2 = x509.MarshalPKCS8PrivateKey(k)
		if err2 != nil {
			t.Fatal(err2)
		}
		keyBlockType = "PRIVATE KEY"
	default:
		t.Fatalf("unknown keyKind %q", keyKind)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1001),
		Subject:      pkix.Name{CommonName: cn, Organization: []string{"gopdf tests"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: keyBlockType, Bytes: keyDER})
	return cert, signer, certPEM, keyPEM
}

func TestPostConvertDigitalSignaturePEMAndSigner(t *testing.T) {
	src := buildTestPIIDocument(t, []string{"Signed Archival Record"}, Info{Title: "Signed Doc"})

	// 1. Direct Certificate + Signer (RSA).
	certRSA, signerRSA := testSigner(t, "Direct RSA Signer")
	signed1, err := applyDigitalSignatureToPDFBytes(src, ScanSignOptions{
		Certificate: certRSA,
		Signer:      signerRSA,
		Name:        "Direct RSA Signer",
		Reason:      "Archival Seal",
		Location:    "Zurich",
		Contact:     "seal@example.org",
	})
	if err != nil {
		t.Fatalf("direct RSA signing: %v", err)
	}
	r1 := NewReaderOrFail(t, signed1)
	sigs1 := r1.Signatures()
	if len(sigs1) != 1 {
		t.Fatalf("len(sigs1) = %d, want 1", len(sigs1))
	}
	if err := sigs1[0].Verify(); err != nil {
		t.Fatalf("sigs1[0].Verify(): %v", err)
	}
	if sigs1[0].Name != "Direct RSA Signer" || sigs1[0].Reason != "Archival Seal" ||
		sigs1[0].Location != "Zurich" || sigs1[0].ContactInfo != "seal@example.org" || !sigs1[0].CoversWholeFile {
		t.Errorf("unexpected sig metadata: %+v", sigs1[0])
	}

	// 2. PEM bytes & file paths across PKCS#1 RSA, SEC1 EC, PKCS#8 EC, and Ed25519 PKCS#8.
	for _, kind := range []string{"rsa-pkcs1", "ec-sec1", "ec-pkcs8", "ed25519-pkcs8"} {
		t.Run(kind, func(t *testing.T) {
			_, _, certPEM, keyPEM := makeSelfSignedTestCert(t, "Signer-"+kind, kind)
			// In-memory PEM.
			signedMem, err := applyDigitalSignatureToPDFBytes(src, ScanSignOptions{
				CertPEM: certPEM,
				KeyPEM:  keyPEM,
				Name:    "Signer-" + kind,
				Reason:  "Verified " + kind,
			})
			if err != nil {
				t.Fatalf("in-memory %s signing: %v", kind, err)
			}
			rMem := NewReaderOrFail(t, signedMem)
			sigs := rMem.Signatures()
			if len(sigs) != 1 || sigs[0].Signer != "Signer-"+kind || !sigs[0].CoversWholeFile {
				t.Fatalf("in-memory %s signatures = %+v", kind, sigs)
			}
			if err := sigs[0].Verify(); err != nil {
				t.Fatalf("in-memory %s Verify(): %v", kind, err)
			}

			// File-path PEM.
			tmpDir := t.TempDir()
			certPath := filepath.Join(tmpDir, "cert.pem")
			keyPath := filepath.Join(tmpDir, "key.pem")
			if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
				t.Fatal(err)
			}
			signedFile, err := applyDigitalSignatureToPDFBytes(src, ScanSignOptions{
				CertPath: certPath,
				KeyPath:  keyPath,
				Name:     "File-" + kind,
			})
			if err != nil {
				t.Fatalf("file-path %s signing: %v", kind, err)
			}
			rFile := NewReaderOrFail(t, signedFile)
			if fsigs := rFile.Signatures(); len(fsigs) != 1 || fsigs[0].Verify() != nil {
				t.Fatalf("file-path %s signatures invalid: %+v", kind, fsigs)
			}
		})
	}

	// 3. Multi-signature: signing an already-signed PDF creates Signature2 while Signature1 remains valid.
	_, _, ecCertPEM, ecKeyPEM := makeSelfSignedTestCert(t, "Second Countersigner", "ec-pkcs8")
	signed2, err := applyDigitalSignatureToPDFBytes(signed1, ScanSignOptions{
		CertPEM: ecCertPEM,
		KeyPEM:  ecKeyPEM,
		Name:    "Second Countersigner",
		Reason:  "Countersignature",
	})
	if err != nil {
		t.Fatalf("second signature failed: %v", err)
	}
	r2 := NewReaderOrFail(t, signed2)
	sigs2 := r2.Signatures()
	if len(sigs2) != 2 {
		t.Fatalf("expected 2 signatures after countersigning, got %d", len(sigs2))
	}
	for i, s := range sigs2 {
		if err := s.Verify(); err != nil {
			t.Errorf("signature %d (%s) Verify() failed: %v", i, s.Field, err)
		}
	}
}

func TestPostConvertStreamedPIIRedaction(t *testing.T) {
	spoolDir := t.TempDir()
	doc := New()
	if err := doc.EnableMediaSpool(spoolDir); err != nil {
		t.Fatalf("EnableMediaSpool: %v", err)
	}
	defer func() { _ = doc.Close() }()

	doc.SetInfo(Info{Title: "Secret Streamed Doc", Author: "Hidden"})
	p := doc.AddPageSize(Letter)
	p.SetFont(Helvetica, 12)
	p.Text(72, 90, "SSN: 123-45-6789")
	p.Text(72, 115, "Email: stream@example.org")
	p.Text(72, 140, "Card: 4532-0151-1283-0366 SKU: 1234-5678-1234-5678")
	p.Text(72, 165, "Ticket: TKT-998811")

	redSpoolDir := t.TempDir()
	outPath, nMarks, cleanup, err := applyPIIRedactionStreamed(doc, PIIRedactOptions{
		BuiltinTypes:  []string{"ssn", "email", "credit_card"},
		Patterns:      []string{`\bTKT-\d{6}\b`},
		StripMetadata: true,
	}, redSpoolDir)
	if err != nil {
		t.Fatalf("applyPIIRedactionStreamed: %v", err)
	}
	if cleanup == nil {
		t.Fatal("expected non-nil cleanup function")
	}
	if nMarks < 4 {
		t.Fatalf("nMarks = %d, want >= 4", nMarks)
	}

	// Ensure intermediate unredacted spool file was already removed.
	entries, err := os.ReadDir(redSpoolDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("expected exactly 1 output spool file in %s, found %d", redSpoolDir, len(entries))
	}

	r, err := Open(outPath)
	if err != nil {
		t.Fatalf("Open(outPath): %v", err)
	}
	txt, err := r.PageText(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"123-45-6789", "stream@example.org", "4532-0151-1283-0366", "TKT-998811"} {
		if strings.Contains(txt, secret) {
			t.Errorf("PII %q survived streamed redaction:\n%s", secret, txt)
		}
	}
	if !strings.Contains(txt, "1234-5678-1234-5678") {
		t.Errorf("non-Luhn SKU lost during streamed redaction:\n%s", txt)
	}
	if info := r.Info(); info.Title != "" || info.Author != "" {
		t.Errorf("expected stripped metadata, got %+v", info)
	}

	// Cleanup must remove outPath cleanly.
	cleanup()
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Errorf("expected cleanup() to delete %s, stat err=%v", outPath, err)
	}

	// No-op streamed path (zero rules, StripMetadata=false).
	outNoop, n0, cleanupNoop, err := applyPIIRedactionStreamed(doc, PIIRedactOptions{}, redSpoolDir)
	if err != nil || n0 != 0 {
		t.Fatalf("noop streamed redaction: n=%d err=%v", n0, err)
	}
	if _, err := Open(outNoop); err != nil {
		t.Fatalf("Open(outNoop): %v", err)
	}
	cleanupNoop()
	if _, err := os.Stat(outNoop); !os.IsNotExist(err) {
		t.Errorf("cleanupNoop did not delete %s", outNoop)
	}
}

func makeBlankPaperCanvas(w, h int, bg color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	drawFilledRect(img, 0, 0, w, h, bg)
	return img
}

func drawSolidDisk(img *image.NRGBA, cx, cy, r int, c color.NRGBA) {
	b := img.Bounds()
	r2 := r * r
	for y := max(b.Min.Y, cy-r); y <= min(b.Max.Y-1, cy+r); y++ {
		dy := y - cy
		for x := max(b.Min.X, cx-r); x <= min(b.Max.X-1, cx+r); x++ {
			dx := x - cx
			if dx*dx+dy*dy <= r2 {
				img.SetNRGBA(x, y, c)
			}
		}
	}
}

func TestVisuallyBlankScanDetection(t *testing.T) {
	paper := color.NRGBA{250, 249, 246, 255}
	bg := [3]uint8{paper.R, paper.G, paper.B}

	// 1. Clean blank white sheet.
	clean := makeBlankPaperCanvas(600, 800, paper)
	if blank, ratio := isVisuallyBlankScan(clean, nil, bg); !blank || ratio != 0 {
		t.Errorf("clean blank sheet = (%v, %.6f), want (true, 0)", blank, ratio)
	}

	// 2. Realistic duplex ADF blank back page with:
	//    - faint scanner border shadows along all 4 edges (3..6% strips)
	//    - 3-hole binder punch marks in left margin + 2-hole marks in right margin
	//    - 120 scattered 1x1..3x3 scanner dust speckles across interior
	adfBlank := makeBlankPaperCanvas(600, 800, paper)
	// Faint edge shadows along top/bottom/left/right.
	for d := 0; d < 32; d++ {
		shade := uint8(155 + d*3)
		if shade > 246 {
			shade = 246
		}
		sc := color.NRGBA{shade, shade, shade, 255}
		for x := 0; x < 600; x++ {
			adfBlank.SetNRGBA(x, d, sc)
			adfBlank.SetNRGBA(x, 799-d, sc)
		}
		for y := 0; y < 800; y++ {
			adfBlank.SetNRGBA(d, y, sc)
			adfBlank.SetNRGBA(599-d, y, sc)
		}
	}
	// Solid black 3-hole punch marks along left 8% edge.
	punchCol := color.NRGBA{32, 32, 32, 255}
	drawSolidDisk(adfBlank, 42, 160, 12, punchCol)
	drawSolidDisk(adfBlank, 42, 400, 12, punchCol)
	drawSolidDisk(adfBlank, 42, 640, 12, punchCol)
	// 120 isolated 1x1..3x3 dust speckles spread deterministically across interior.
	for i := 0; i < 120; i++ {
		sx := 90 + (i*137)%420
		sy := 80 + (i*251)%640
		sz := 1 + i%3
		drawFilledRect(adfBlank, sx, sy, sx+sz, sy+sz, color.NRGBA{40, 40, 40, 255})
	}
	if blank, ratio := isVisuallyBlankScan(adfBlank, nil, bg); !blank {
		t.Errorf("duplex ADF blank page with dust/punches/border shadows wrongly flagged non-blank (inkRatio=%.6f)", ratio)
	}

	// 3. Page with >= 1 valid OCR word must NEVER be flagged blank even on pure paper.
	words := []analyzedWord{{text: "CONFIDENTIAL"}}
	if blank, _ := isVisuallyBlankScan(clean, words, bg); blank {
		t.Error("page with valid OCR word must never be flagged blank")
	}

	// 4. Brief title page (no OCR words passed) must NEVER be flagged blank.
	titlePage := makeBlankPaperCanvas(600, 800, paper)
	darkInk := color.NRGBA{20, 20, 20, 255}
	for i := 0; i < 6; i++ {
		gx := 200 + i*22
		drawFilledRect(titlePage, gx, 350, gx+12, 374, darkInk)
		drawFilledRect(titlePage, gx+3, 354, gx+9, 370, paper)
	}
	if blank, ratio := isVisuallyBlankScan(titlePage, nil, bg); blank {
		t.Errorf("brief title page falsely flagged blank (inkRatio=%.6f)", ratio)
	}

	// 5. Page containing ONLY a thin handwritten signature stroke (no OCR words).
	sigPage := makeBlankPaperCanvas(600, 800, paper)
	penInk := color.NRGBA{18, 36, 110, 255}
	for tStep := 0; tStep < 180; tStep++ {
		x := 190 + tStep
		y := 520 + int(math.Round(18*math.Sin(float64(tStep)*0.09)))
		drawFilledRect(sigPage, x, y, x+3, y+3, penInk)
	}
	if blank, ratio := isVisuallyBlankScan(sigPage, nil, bg); blank {
		t.Errorf("handwritten signature page falsely flagged blank (inkRatio=%.6f)", ratio)
	}

	// 6. Page containing ONLY a small colored logo/drawing.
	logoPage := makeBlankPaperCanvas(600, 800, paper)
	drawFilledRect(logoPage, 260, 260, 320, 310, color.NRGBA{195, 35, 45, 255})
	if blank, ratio := isVisuallyBlankScan(logoPage, nil, bg); blank {
		t.Errorf("drawing/logo page falsely flagged blank (inkRatio=%.6f)", ratio)
	}
}

func TestDuplicatePageDetectionDHash(t *testing.T) {
	white := color.NRGBA{255, 255, 255, 255}
	dark := color.NRGBA{25, 25, 25, 255}

	// Page A: large dark header bar + left column text blocks.
	pageA := makeBlankPaperCanvas(360, 480, white)
	drawFilledRect(pageA, 30, 30, 330, 80, dark)
	for row := 0; row < 6; row++ {
		drawFilledRect(pageA, 30, 120+row*48, 175, 138+row*48, dark)
	}

	// Page A duplicate: slightly darker scan background + minor dust speckles + 1px shift.
	pageADup := makeBlankPaperCanvas(360, 480, color.NRGBA{246, 245, 242, 255})
	drawFilledRect(pageADup, 31, 31, 331, 81, color.NRGBA{34, 34, 34, 255})
	for row := 0; row < 6; row++ {
		drawFilledRect(pageADup, 31, 121+row*48, 176, 139+row*48, color.NRGBA{32, 32, 32, 255})
	}
	for i := 0; i < 25; i++ {
		pageADup.SetNRGBA(40+i*11, 200+(i*19)%200, dark)
	}

	// Page B: completely different layout (right sidebar + bottom table).
	pageB := makeBlankPaperCanvas(360, 480, white)
	drawFilledRect(pageB, 210, 40, 335, 260, dark)
	drawFilledRect(pageB, 30, 320, 330, 440, dark)

	// Two blank pages (must yield 0 hash and NEVER be flagged duplicates of each other).
	blank1 := makeBlankPaperCanvas(360, 480, white)
	blank2 := makeBlankPaperCanvas(360, 480, color.NRGBA{252, 252, 252, 255})

	hA := computePageDHash(pageA)
	hADup := computePageDHash(pageADup)
	hB := computePageDHash(pageB)
	hBlank1 := computePageDHash(blank1)
	hBlank2 := computePageDHash(blank2)

	if hA == 0 || hB == 0 {
		t.Fatalf("expected non-zero dHashes for real pages, got hA=%#x hB=%#x", hA, hB)
	}
	if hBlank1 != 0 || hBlank2 != 0 {
		t.Fatalf("expected 0 dHash sentinel for blank pages, got %#x %#x", hBlank1, hBlank2)
	}
	distAA := hammingDist64(hA, hADup)
	distAB := hammingDist64(hA, hB)
	if distAA > 6 {
		t.Errorf("near-identical double-scan Hamming distance = %d, want <= 6", distAA)
	}
	if distAB < 12 {
		t.Errorf("distinct pages Hamming distance = %d, want >= 12", distAB)
	}

	// Sequence: [0:A, 1:blank1, 2:A_dup, 3:B, 4:blank2, 5:B_exact, 6:A_exact]
	hashes := []uint64{hA, hBlank1, hADup, hB, hBlank2, hB, hA}
	dups := detectDuplicatePages(hashes, 6)

	if len(dups) != 3 {
		t.Fatalf("detectDuplicatePages = %+v, want 3 duplicates", dups)
	}
	if dups[2] != 0 {
		t.Errorf("dups[2] = %d, want 0", dups[2])
	}
	if dups[5] != 3 {
		t.Errorf("dups[5] = %d, want 3", dups[5])
	}
	if dups[6] != 0 {
		t.Errorf("dups[6] = %d, want 0", dups[6])
	}
	if _, flaggedBlank := dups[4]; flaggedBlank {
		t.Error("blank page 4 was falsely flagged as a duplicate")
	}
}

func buildSyntheticMultiDocScannedPacket(t *testing.T) []byte {
	t.Helper()
	white := color.NRGBA{255, 255, 255, 255}
	dark := color.NRGBA{20, 20, 20, 255}

	// Page 0: QR separator sheet "DOC-INV-01"
	sepQR := makeBlankPaperCanvas(600, 800, white)
	qrGrid, qrDim := buildSyntheticQRMatrix(2, 1, 0, "byte", "DOC-INV-01")
	renderQRMatrixOnCanvas(sepQR, qrGrid, qrDim, 180, 240, 8)

	// Page 1 & 2: Invoice body pages (draw solid word-like ink rectangles so
	// 1D barcode ROI scanning doesn't treat fake vertical stripes as barcode runs).
	makeBodyPage := func(seed int) *image.NRGBA {
		im := makeBlankPaperCanvas(600, 800, white)
		drawFilledRect(im, 60, 80+seed*10, 260, 102+seed*10, dark)
		drawFilledRect(im, 60, 150, 210, 172, dark)
		drawFilledRect(im, 230, 150, 380, 172, dark)
		drawFilledRect(im, 60, 200, 340, 218, dark)
		return im
	}
	invP1 := makeBodyPage(1)
	invP2 := makeBodyPage(2)

	// Page 3: Code 128 separator sheet "DOC-REC-02"
	sepBar := makeBlankPaperCanvas(600, 800, white)
	startCode, dataCodes := encodeCode128SetB("DOC-REC-02")
	renderCode128SymbolsOnCanvas(sepBar, startCode, dataCodes, 60, 300, 3, 120)

	// Page 4: Receipt body page
	recP1 := makeBodyPage(3)

	// Page 5: Visually blank duplex separator sheet (with dust speckles + left punch holes)
	blankSep := makeBlankPaperCanvas(600, 800, white)
	drawSolidDisk(blankSep, 36, 200, 12, color.NRGBA{30, 30, 30, 255})
	drawSolidDisk(blankSep, 36, 600, 12, color.NRGBA{30, 30, 30, 255})
	for i := 0; i < 40; i++ {
		drawFilledRect(blankSep, 100+(i*73)%400, 100+(i*97)%600, 102+(i*73)%400, 102+(i*97)%600, dark)
	}

	// Page 6: Appendix body page
	appP1 := makeBodyPage(4)

	doc := New()
	pages := []*image.NRGBA{sepQR, invP1, invP2, sepBar, recP1, blankSep, appP1}
	for _, im := range pages {
		pdfImg, err := doc.AddImage(im)
		if err != nil {
			t.Fatal(err)
		}
		p := doc.AddPageSize(PageSize{W: 300, H: 400})
		p.DrawImage(pdfImg, 0, 0, 300, 400)
	}
	return docBytes(t, doc)
}

func TestSplitScannedBytesAndFileBatch(t *testing.T) {
	packet := buildSyntheticMultiDocScannedPacket(t)

	ocr := &mockLayoutOCR{
		fn: func(img image.Image) OCRPageLayout {
			b := img.Bounds()
			sx := float64(b.Dx()) / 600.0
			sy := float64(b.Dy()) / 800.0
			return OCRPageLayout{
				Words: []OCRLayoutWord{
					{
						OCRWord: OCRWord{
							Text:       "Document",
							X:          int(math.Round(60 * sx)),
							Y:          int(math.Round(150 * sy)),
							W:          int(math.Round(150 * sx)),
							H:          int(math.Round(22 * sy)),
							Confidence: 0.95,
						},
						Block: 1, Paragraph: 1, Line: 1,
					},
					{
						OCRWord: OCRWord{
							Text:       "Content",
							X:          int(math.Round(230 * sx)),
							Y:          int(math.Round(150 * sy)),
							W:          int(math.Round(150 * sx)),
							H:          int(math.Round(22 * sy)),
							Confidence: 0.95,
						},
						Block: 1, Paragraph: 1, Line: 1,
					},
				},
			}
		},
	}
	convOpts := ScanConvertOptions{
		OCR:               ocr,
		Mode:              ConvertSearchable,
		NoEmbedFonts:      true,
		NoDeskew:          true,
		NoAutoRotate:      true,
		NoDetectMath:      true,
		NoDetectBarcodes:  true,
		NoVerticalMargins: true,
		Workers:           2,
	}

	// 1. Split on barcode (prefix "DOC-") + blank sheets, dropping separators.
	parts, err := SplitScannedBytesContext(context.Background(), packet, convOpts, SplitDocumentOptions{
		SplitOnBarcode:    true,
		BarcodePrefix:     "DOC-",
		SplitOnBlank:      true,
		KeepSeparatorPage: false,
		OutputPrefix:      "batch",
	})
	if err != nil {
		t.Fatalf("SplitScannedBytesContext: %v", err)
	}
	if len(parts) != 3 {
		t.Fatalf("len(parts) = %d, want 3; parts=%+v", len(parts), parts)
	}

	// Part 0: pages 1..2, separator "DOC-INV-01"
	if parts[0].SeparatorValue != "DOC-INV-01" || parts[0].StartPage != 1 || parts[0].EndPage != 2 || parts[0].PageCount != 2 {
		t.Errorf("parts[0] = %+v, want sep=DOC-INV-01 pages 1..2 (count 2)", parts[0])
	}
	if parts[0].Name != "batch_DOC-INV-01.pdf" {
		t.Errorf("parts[0].Name = %q, want batch_DOC-INV-01.pdf", parts[0].Name)
	}

	// Part 1: page 4, separator "DOC-REC-02"
	if parts[1].SeparatorValue != "DOC-REC-02" || parts[1].StartPage != 4 || parts[1].EndPage != 4 || parts[1].PageCount != 1 {
		t.Errorf("parts[1] = %+v, want sep=DOC-REC-02 pages 4..4 (count 1)", parts[1])
	}
	if parts[1].Name != "batch_DOC-REC-02.pdf" {
		t.Errorf("parts[1].Name = %q, want batch_DOC-REC-02.pdf", parts[1].Name)
	}

	// Part 2: page 6, split by blank sheet (empty separator value)
	if parts[2].SeparatorValue != "" || parts[2].StartPage != 6 || parts[2].EndPage != 6 || parts[2].PageCount != 1 {
		t.Errorf("parts[2] = %+v, want sep='' pages 6..6 (count 1)", parts[2])
	}
	if parts[2].Name != "batch_003.pdf" {
		t.Errorf("parts[2].Name = %q, want batch_003.pdf", parts[2].Name)
	}

	for i, pt := range parts {
		r := NewReaderOrFail(t, pt.PDFBytes)
		if r.NumPages() != pt.PageCount {
			t.Errorf("part %d PDF pages = %d, want %d", i, r.NumPages(), pt.PageCount)
		}
		if pt.Report == nil || !pt.Report.Verified {
			t.Errorf("part %d expected verified ScanConvertReport", i)
		}
		txt, err := r.PageText(0)
		if err != nil || !strings.Contains(txt, "Document") {
			t.Errorf("part %d extracted text = %q (err=%v)", i, txt, err)
		}
	}

	// 2. KeepSeparatorPage = true keeps each separator page as the first page of its part.
	keptParts, err := SplitScannedBytesContext(context.Background(), packet, convOpts, SplitDocumentOptions{
		SplitOnBarcode:    true,
		BarcodePrefix:     "DOC-",
		SplitOnBlank:      false,
		KeepSeparatorPage: true,
	})
	if err != nil {
		t.Fatalf("KeepSeparatorPage split: %v", err)
	}
	if len(keptParts) != 2 {
		t.Fatalf("keptParts len = %d, want 2", len(keptParts))
	}
	if keptParts[0].StartPage != 0 || keptParts[0].EndPage != 2 || keptParts[0].PageCount != 3 {
		t.Errorf("keptParts[0] = %+v, want 0..2 (3 pages)", keptParts[0])
	}
	if keptParts[1].StartPage != 3 || keptParts[1].EndPage != 6 || keptParts[1].PageCount != 4 {
		t.Errorf("keptParts[1] = %+v, want 3..6 (4 pages)", keptParts[1])
	}
	if keptParts[0].Name != "DOC-INV-01.pdf" || keptParts[1].Name != "DOC-REC-02.pdf" {
		t.Errorf("keptParts names = %q, %q", keptParts[0].Name, keptParts[1].Name)
	}

	// 3. SplitScannedFileContext writes valid individual PDFs into outDir.
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "packet.pdf")
	outDir := filepath.Join(tmpDir, "split_out")
	if err := os.WriteFile(inPath, packet, 0o644); err != nil {
		t.Fatal(err)
	}
	fileParts, err := SplitScannedFileContext(context.Background(), inPath, outDir, convOpts, SplitDocumentOptions{
		SplitOnBarcode: true,
		BarcodePrefix:  "DOC-",
		SplitOnBlank:   true,
	})
	if err != nil {
		t.Fatalf("SplitScannedFileContext: %v", err)
	}
	if len(fileParts) != 3 {
		t.Fatalf("fileParts len = %d, want 3", len(fileParts))
	}
	for _, pt := range fileParts {
		diskPath := filepath.Join(outDir, pt.Name)
		rDisk, err := Open(diskPath)
		if err != nil {
			t.Fatalf("Open(%s): %v", diskPath, err)
		}
		if rDisk.NumPages() != pt.PageCount {
			t.Errorf("%s NumPages = %d, want %d", pt.Name, rDisk.NumPages(), pt.PageCount)
		}
	}

	// 4. Safe filename sanitization prevents path traversal and deduplicates collisions.
	used := make(map[string]int)
	n1 := buildSafeSplitPartFilename(0, "../../etc/passwd:01", "", used)
	n2 := buildSafeSplitPartFilename(1, "../../etc/passwd:01", "", used)
	if strings.Contains(n1, "/") || strings.Contains(n1, "\\") || strings.Contains(n1, "..") {
		t.Errorf("unsafe split filename: %q", n1)
	}
	if n1 == n2 {
		t.Errorf("duplicate separator values were not disambiguated: %q == %q", n1, n2)
	}
}
