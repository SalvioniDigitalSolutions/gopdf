package gopdf

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"image"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// ============================================================================
// 1. Complete PII Scrubbing Across ScanConvertReport & Scrubbed report.json
//    PDF/A-3 Associated File Re-Attachment
// ============================================================================

const defaultPIIScrubReplacement = "[REDACTED]"

// scrubScanConvertReportPII deep-clones rep and scrubs every matching PII span
// (built-in ssn, Luhn-validated credit_card, email, phone, iban, ip, plus any
// custom Patterns) across Blocks, TablesDetail (Rows + Spans), KeyValues,
// Footnotes, Captions, Barcodes, Formulas, ToCEntries, LowConfidenceWords,
// CrossPageLinks, MergedTables, and FiguresDetail (Caption + AltText),
// replacing matches with "[REDACTED]". It returns the scrubbed deep clone and
// the total number of scrubbed PII spans.
func scrubScanConvertReportPII(rep *ScanConvertReport, opts PIIRedactOptions) (*ScanConvertReport, int) {
	return scrubScanConvertReportPIIWithExtras(rep, opts, nil, defaultPIIScrubReplacement)
}

// scrubScanConvertReportPIIWithExtras behaves like scrubScanConvertReportPII
// while also scrubbing explicit literal strings and using replacement (which
// defaults to "[REDACTED]" when empty).
func scrubScanConvertReportPIIWithExtras(rep *ScanConvertReport, opts PIIRedactOptions, literals []string, replacement string) (*ScanConvertReport, int) {
	out, n, _ := scrubReportPIIContext(context.Background(), rep, opts, literals, replacement)
	return out, n
}

// scrubScanConvertReportPIIContext is scrubScanConvertReportPII stopping
// once ctx is cancelled.
func scrubScanConvertReportPIIContext(ctx context.Context, rep *ScanConvertReport, opts PIIRedactOptions) (*ScanConvertReport, int, error) {
	return scrubReportPIIContext(ctx, rep, opts, nil, defaultPIIScrubReplacement)
}

func scrubReportPIIContext(ctx context.Context, rep *ScanConvertReport, opts PIIRedactOptions, literals []string, replacement string) (*ScanConvertReport, int, error) {
	if rep == nil {
		return nil, 0, nil
	}
	if replacement == "" {
		replacement = defaultPIIScrubReplacement
	}

	cloned := deepCloneScanConvertReport(rep)
	cfg := resolvePIIScrubConfigTolerant(opts)

	cleanLits := make([]string, 0, len(literals))
	seenLit := make(map[string]bool, len(literals))
	for _, lit := range literals {
		if lit == "" || seenLit[lit] {
			continue
		}
		seenLit[lit] = true
		cleanLits = append(cleanLits, lit)
	}
	sort.SliceStable(cleanLits, func(i, j int) bool {
		return len(cleanLits[i]) > len(cleanLits[j])
	})

	if len(cfg.patterns) == 0 && !cfg.creditCard && len(cleanLits) == 0 {
		return cloned, 0, nil
	}

	totalScrubbed := 0
	mayMatch := piiWindowPrefilter(cfg, cleanLits)
	scrubField := func(dst *string) {
		if dst == nil || *dst == "" {
			return
		}
		out, n := scrubPIIString(*dst, cfg, cleanLits, replacement)
		if n > 0 {
			*dst = out
			totalScrubbed += n
		}
	}

	for pi := range cloned.Pages {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		pg := &cloned.Pages[pi]

		for bi := range pg.Blocks {
			scrubField(&pg.Blocks[bi].Text)
		}
		for ti := range pg.TablesDetail {
			tb := &pg.TablesDetail[ti]
			for ri := range tb.Rows {
				for ci := range tb.Rows[ri] {
					scrubField(&tb.Rows[ri][ci])
				}
			}
			for si := range tb.Spans {
				scrubField(&tb.Spans[si].Text)
			}
		}
		for ki := range pg.KeyValues {
			scrubField(&pg.KeyValues[ki].Key)
			scrubField(&pg.KeyValues[ki].Value)
		}
		for fi := range pg.Footnotes {
			scrubField(&pg.Footnotes[fi].Text)
		}
		for ci := range pg.Captions {
			scrubField(&pg.Captions[ci].Label)
			scrubField(&pg.Captions[ci].Text)
		}
		for bi := range pg.Barcodes {
			scrubField(&pg.Barcodes[bi].Value)
		}
		for fi := range pg.Formulas {
			scrubField(&pg.Formulas[fi].Text)
			scrubField(&pg.Formulas[fi].LaTeX)
		}
		for ti := range pg.ToCEntries {
			scrubField(&pg.ToCEntries[ti].Title)
		}
		for wi := range pg.LowConfidenceWords {
			scrubField(&pg.LowConfidenceWords[wi].Text)
		}
		// Scrub multi-word PII spans split across adjacent (or line-wrapped /
		// hyphenated) OCR words FIRST, searching longest spans downward (up to
		// maxPIIWordSpan words) so 6-7 word grouped IBANs are never truncated.
		usedWord := make([]bool, len(pg.Words))
		for start := 0; start < len(pg.Words); start++ {
			if start%64 == 63 {
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
			}
			if usedWord[start] || pg.Words[start].Text == replacement {
				continue
			}
			maxEnd := start + 1
			limit := start + maxPIIWordSpan
			if limit > len(pg.Words) {
				limit = len(pg.Words)
			}
			for maxEnd < limit {
				if usedWord[maxEnd] || pg.Words[maxEnd].Text == replacement {
					break
				}
				if !wordsCanJoinForPII(pg.Words[maxEnd-1], pg.Words[maxEnd]) {
					break
				}
				maxEnd++
			}
			matched := false
			findSpans := func(t string) [][2]int { return findPIISpansInString(t, cfg, cleanLits) }
			if piiWindowCannotMatch(pg.Words, start, maxEnd, mayMatch) {
				continue
			}
			for end := maxEnd; end >= start+2; end-- {
				joined, sp, ok := matchPIIWordWindow(pg.Words, start, end, findSpans)
				if ok {
					prefix := joined[:sp[0]]
					suffix := joined[sp[1]:]
					for k := start; k < end; k++ {
						usedWord[k] = true
						pg.Words[k].Text = replacement
					}
					if prefix != "" {
						pg.Words[start].Text = prefix + replacement
					}
					if suffix != "" {
						pg.Words[end-1].Text = replacement + suffix
					}
					totalScrubbed++
					start = end - 1
					matched = true
					break
				}
			}
			if !matched {
				scrubField(&pg.Words[start].Text)
			}
		}
		for di := range pg.DiagonalTexts {
			scrubField(&pg.DiagonalTexts[di].Text)
		}
		for fi := range pg.FiguresDetail {
			scrubField(&pg.FiguresDetail[fi].Caption)
			scrubField(&pg.FiguresDetail[fi].AltText)
		}
	}

	for mi := range cloned.MergedTables {
		mt := &cloned.MergedTables[mi]
		for ri := range mt.Rows {
			for ci := range mt.Rows[ri] {
				scrubField(&mt.Rows[ri][ci])
			}
		}
	}
	// CrossPageLinks carry Kind + numeric page/block indices (already deep-cloned);
	// scrub Kind defensively in case custom metadata was attached there.
	for ci := range cloned.CrossPageLinks {
		scrubField(&cloned.CrossPageLinks[ci].Kind)
	}

	return cloned, totalScrubbed, nil
}

func resolvePIIScrubConfigTolerant(opts PIIRedactOptions) piiResolvedConfig {
	if cfg, err := resolvePIIRedactOptions(opts); err == nil {
		return cfg
	}
	var cfg piiResolvedConfig
	enabled := make(map[string]bool)
	for _, raw := range opts.BuiltinTypes {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "all":
			enabled["ssn"] = true
			enabled["credit_card"] = true
			enabled["email"] = true
			enabled["phone"] = true
			enabled["iban"] = true
			enabled["ip"] = true
		case "ssn":
			enabled["ssn"] = true
		case "credit_card", "creditcard", "cc":
			enabled["credit_card"] = true
		case "email":
			enabled["email"] = true
		case "phone":
			enabled["phone"] = true
		case "iban":
			enabled["iban"] = true
		case "ip", "ipv4", "ipv6":
			enabled["ip"] = true
		}
	}
	if enabled["ssn"] {
		cfg.patterns = append(cfg.patterns, piiSSNRe)
	}
	if enabled["email"] {
		cfg.patterns = append(cfg.patterns, piiEmailRe)
	}
	if enabled["phone"] {
		cfg.patterns = append(cfg.patterns, piiPhoneRe)
	}
	if enabled["iban"] {
		cfg.patterns = append(cfg.patterns, piiIBANRe)
	}
	if enabled["ip"] {
		cfg.patterns = append(cfg.patterns, piiIPRe)
	}
	cfg.creditCard = enabled["credit_card"]
	for _, pat := range opts.Patterns {
		if pat == "" {
			continue
		}
		if re, err := regexp.Compile(pat); err == nil {
			cfg.patterns = append(cfg.patterns, re)
		}
	}
	return cfg
}

// findPIISpansInString returns sorted, non-overlapping merged byte spans
// [lo, hi) for every configured PII pattern, Luhn-validated credit card, and
// literal match in s, including matches a line break runs through
// ("555-321- 7788", "Zephy- rus"; see piiTextViews).
func findPIISpansInString(s string, cfg piiResolvedConfig, literals []string) [][2]int {
	return findSpansAcrossBreaks(s, func(t string) [][2]int {
		return findPIISpansRaw(t, cfg, literals)
	})
}

// findPIISpansRaw is findPIISpansInString on s exactly as written.
func findPIISpansRaw(s string, cfg piiResolvedConfig, literals []string) [][2]int {
	if s == "" {
		return nil
	}
	var spans [][2]int
	if cfg.creditCard {
		for _, idx := range piiCreditCardCandidateRe.FindAllStringIndex(s, -1) {
			if idx[1] > idx[0] && isValidLuhn(s[idx[0]:idx[1]]) {
				spans = append(spans, [2]int{idx[0], idx[1]})
			}
		}
	}
	for _, re := range cfg.patterns {
		for _, idx := range re.FindAllStringIndex(s, -1) {
			if idx[1] > idx[0] {
				spans = append(spans, [2]int{idx[0], idx[1]})
			}
		}
	}
	for _, lit := range literals {
		for _, rg := range literalRanges(s, lit, matchWords) {
			if rg[1] > rg[0] {
				spans = append(spans, rg)
			}
		}
	}
	return mergePIISpans(spans)
}

func scrubPIIString(s string, cfg piiResolvedConfig, literals []string, replacement string) (string, int) {
	merged := findPIISpansInString(s, cfg, literals)
	if len(merged) == 0 {
		return s, 0
	}

	var b strings.Builder
	b.Grow(len(s) + len(merged)*len(replacement))
	pos := 0
	for _, sp := range merged {
		b.WriteString(s[pos:sp[0]])
		b.WriteString(replacement)
		pos = sp[1]
	}
	b.WriteString(s[pos:])
	return b.String(), len(merged)
}

func deepCloneScanConvertReport(rep *ScanConvertReport) *ScanConvertReport {
	if rep == nil {
		return nil
	}
	cp := *rep
	if rep.SignatureNames != nil {
		cp.SignatureNames = append([]string(nil), rep.SignatureNames...)
	}
	if rep.Warnings != nil {
		cp.Warnings = append([]string(nil), rep.Warnings...)
	}
	if rep.CrossPageLinks != nil {
		cp.CrossPageLinks = append([]CrossPageLink(nil), rep.CrossPageLinks...)
	}
	if rep.MergedTables != nil {
		cp.MergedTables = make([]MergedTable, len(rep.MergedTables))
		for i, mt := range rep.MergedTables {
			mtCopy := mt
			if mt.Rows != nil {
				mtCopy.Rows = make([][]string, len(mt.Rows))
				for r, row := range mt.Rows {
					if row != nil {
						mtCopy.Rows[r] = append([]string(nil), row...)
					}
				}
			}
			cp.MergedTables[i] = mtCopy
		}
	}
	if rep.Pages != nil {
		cp.Pages = make([]PageConvertReport, len(rep.Pages))
		for i, pg := range rep.Pages {
			pgCopy := pg
			if pg.Blocks != nil {
				pgCopy.Blocks = append([]ConvertedBlock(nil), pg.Blocks...)
			}
			if pg.TablesDetail != nil {
				pgCopy.TablesDetail = make([]ConvertedTable, len(pg.TablesDetail))
				for ti, tb := range pg.TablesDetail {
					tbCopy := tb
					if tb.ColBounds != nil {
						tbCopy.ColBounds = append([][2]float64(nil), tb.ColBounds...)
					}
					if tb.Rows != nil {
						tbCopy.Rows = make([][]string, len(tb.Rows))
						for r, row := range tb.Rows {
							if row != nil {
								tbCopy.Rows[r] = append([]string(nil), row...)
							}
						}
					}
					if tb.Spans != nil {
						tbCopy.Spans = append([]TableCellSpan(nil), tb.Spans...)
					}
					pgCopy.TablesDetail[ti] = tbCopy
				}
			}
			if pg.FormFieldsDetail != nil {
				pgCopy.FormFieldsDetail = append([]ConvertedFormField(nil), pg.FormFieldsDetail...)
			}
			if pg.KeyValues != nil {
				pgCopy.KeyValues = append([]ConvertedKeyValue(nil), pg.KeyValues...)
			}
			if pg.LowConfidenceWords != nil {
				pgCopy.LowConfidenceWords = append([]LowConfidenceWord(nil), pg.LowConfidenceWords...)
			}
			if pg.Barcodes != nil {
				pgCopy.Barcodes = append([]ConvertedBarcode(nil), pg.Barcodes...)
			}
			if pg.Formulas != nil {
				pgCopy.Formulas = append([]ConvertedFormula(nil), pg.Formulas...)
			}
			if pg.Footnotes != nil {
				pgCopy.Footnotes = append([]ConvertedFootnote(nil), pg.Footnotes...)
			}
			if pg.Captions != nil {
				pgCopy.Captions = append([]ConvertedCaption(nil), pg.Captions...)
			}
			if pg.FiguresDetail != nil {
				pgCopy.FiguresDetail = make([]ConvertedFigure, len(pg.FiguresDetail))
				for fi, fig := range pg.FiguresDetail {
					figCopy := fig
					if fig.PNG != nil {
						figCopy.PNG = append([]byte(nil), fig.PNG...)
					}
					pgCopy.FiguresDetail[fi] = figCopy
				}
			}
			if pg.ToCEntries != nil {
				pgCopy.ToCEntries = append([]ConvertedToCEntry(nil), pg.ToCEntries...)
			}
			if pg.Words != nil {
				pgCopy.Words = append([]ConvertedWord(nil), pg.Words...)
			}
			if pg.DiagonalTexts != nil {
				pgCopy.DiagonalTexts = append([]ConvertedDiagonalText(nil), pg.DiagonalTexts...)
			}
			if pg.Warnings != nil {
				pgCopy.Warnings = append([]string(nil), pg.Warnings...)
			}
			cp.Pages[i] = pgCopy
		}
	}
	return &cp
}

// reattachScrubbedReportJSON attaches scrubbedReport as "report.json" inside
// pdfBytes as a valid PDF/A-3 Associated File (/AF with /AFRelationship /Data
// and MIME application/json). When pdfBytes has no existing "report.json"
// attachment (such as right after Redact drops attachments), it appends a clean
// incremental update so PDF/A-3u verification passes; if an earlier
// "report.json" already existed, it performs a full object-graph rewrite so no
// unscrubbed bytes survive in prior revisions.
func reattachScrubbedReportJSON(pdfBytes []byte, scrubbedReport *ScanConvertReport) ([]byte, error) {
	if len(pdfBytes) == 0 {
		return nil, errors.New("gopdf: empty PDF input for report.json re-attachment")
	}
	if scrubbedReport == nil {
		return nil, errors.New("gopdf: nil scrubbed report for re-attachment")
	}

	repCopy := *scrubbedReport
	repCopy.StructuredDataEmbedded = true
	rawJSON, err := json.MarshalIndent(&repCopy, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("gopdf: marshaling scrubbed report.json: %w", err)
	}

	r, err := NewReader(pdfBytes)
	if err != nil {
		return nil, fmt.Errorf("gopdf: opening PDF for report.json re-attachment: %w", err)
	}

	const (
		attName = "report.json"
		attDesc = "Structured conversion report"
		attMIME = "application/json"
		attRel  = "Data"
	)

	modDateStr := String(strings.Trim(pdfDate(time.Now().UTC()), "()"))
	stmDict := Dict{
		"Type":    Name("EmbeddedFile"),
		"Subtype": Name(attMIME),
		"Params": Dict{
			"Size":    int64(len(rawJSON)),
			"ModDate": modDateStr,
		},
	}
	stmData := rawJSON
	if compressed, cerr := flateCompress(rawJSON); cerr == nil && len(compressed) < len(rawJSON) {
		stmDict["Filter"] = Name("FlateDecode")
		stmData = compressed
	}

	// If an older "report.json" is still present in r, rewrite from scratch so
	// its bytes are completely purged rather than left behind in a prior revision.
	hasExistingReport := false
	for _, a := range r.Attachments() {
		if a.Name == attName {
			hasExistingReport = true
			break
		}
	}

	if hasExistingReport {
		return rewriteWithScrubbedReportJSON(r, attName, attDesc, attRel, stmDict, stmData)
	}

	u := Update(r)
	stmRef := u.AddObject(NewStream(stmDict, stmData))
	spec := Dict{
		"Type":           Name("Filespec"),
		"F":              String(textStringBytes(attName)),
		"UF":             String(textStringBytes(attName)),
		"Desc":           String(textStringBytes(attDesc)),
		"AFRelationship": Name(attRel),
		"EF": Dict{
			"F":  stmRef,
			"UF": stmRef,
		},
	}
	specRef := u.AddObject(spec)

	entries, err := u.currentAttachmentNames()
	if err != nil {
		return nil, fmt.Errorf("gopdf: reading the attachment tree for report.json: %w", err)
	}
	entries = append(entries, nameTreeEntry{key: attName, value: specRef})
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].key < entries[j].key })
	flat := make(Array, 0, len(entries)*2)
	for _, e := range entries {
		flat = append(flat, String(textStringBytes(e.key)), e.value)
	}
	treeRef := u.AddObject(Dict{"Names": flat})
	if err := u.SetCatalogEntry("Names", u.namesWith("EmbeddedFiles", treeRef)); err != nil {
		return nil, fmt.Errorf("gopdf: updating catalog /Names for report.json: %w", err)
	}

	cat := r.Catalog()
	if pending, ok := u.changed[refNumOr(r.trailer["Root"])].(Dict); ok {
		cat = pending
	}
	var afArr Array
	if existingAF, ok := r.resolve(u.pendingValue(cat["AF"])).(Array); ok {
		afArr = append(afArr, existingAF...)
	}
	afArr = append(afArr, specRef)
	if err := u.SetCatalogEntry("AF", afArr); err != nil {
		return nil, fmt.Errorf("gopdf: updating catalog /AF for report.json: %w", err)
	}

	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		return nil, fmt.Errorf("gopdf: writing PDF with re-attached report.json: %w", err)
	}
	return buf.Bytes(), nil
}

func rewriteWithScrubbedReportJSON(r *Reader, attName, attDesc, attRel string, stmDict Dict, stmData []byte) ([]byte, error) {
	rootRef, ok := r.trailer["Root"].(Ref)
	if !ok {
		return nil, errors.New("gopdf: catalog is not an indirect object")
	}
	cat := r.Catalog().Clone()
	rw := newRewriter(r)

	nextNum := r.maxObjectNumber() + 1
	alloc := func() int {
		n := nextNum
		nextNum++
		return n
	}

	stmNum := alloc()
	rw.replace[stmNum] = &rawStream{dict: stmDict, data: stmData}

	specNum := alloc()
	rw.replace[specNum] = Dict{
		"Type":           Name("Filespec"),
		"F":              String(textStringBytes(attName)),
		"UF":             String(textStringBytes(attName)),
		"Desc":           String(textStringBytes(attDesc)),
		"AFRelationship": Name(attRel),
		"EF": Dict{
			"F":  Ref{Num: stmNum},
			"UF": Ref{Num: stmNum},
		},
	}

	// Rebuild EmbeddedFiles name tree without any prior report.json entry.
	var namesDict Dict
	var keptEntries []nameTreeEntry
	droppedSpecs := make(map[int]bool)
	if existingNames, ok := r.resolve(cat["Names"]).(Dict); ok {
		namesDict = existingNames.Clone()
		for _, e := range r.nameTree(existingNames["EmbeddedFiles"], 0) {
			name := e.key
			if a, ok := r.attachment(e.value, -1); ok && a.Name != "" {
				name = a.Name
			}
			if name == attName {
				dropFilespec(r, rw, e.value)
				if num := refNumOr(e.value); num != 0 {
					droppedSpecs[num] = true
				}
				continue
			}
			keptEntries = append(keptEntries, e)
		}
		if num := refNumOr(existingNames["EmbeddedFiles"]); num != 0 {
			rw.drop[num] = true
		}
	} else {
		namesDict = Dict{}
	}
	keptEntries = append(keptEntries, nameTreeEntry{key: attName, value: Ref{Num: specNum}})
	sort.SliceStable(keptEntries, func(i, j int) bool { return keptEntries[i].key < keptEntries[j].key })
	flat := make(Array, 0, len(keptEntries)*2)
	for _, e := range keptEntries {
		flat = append(flat, String(textStringBytes(e.key)), e.value)
	}
	treeNum := alloc()
	rw.replace[treeNum] = Dict{"Names": flat}
	namesDict["EmbeddedFiles"] = Ref{Num: treeNum}
	cat["Names"] = namesDict

	// Rebuild Catalog /AF without any prior report.json entry.
	var afArr Array
	if existingAF, ok := r.resolve(cat["AF"]).(Array); ok {
		for _, item := range existingAF {
			if num := refNumOr(item); num != 0 && droppedSpecs[num] {
				continue
			}
			if a, ok := r.attachment(item, -1); ok && a.Name == attName {
				dropFilespec(r, rw, item)
				continue
			}
			afArr = append(afArr, item)
		}
	}
	afArr = append(afArr, Ref{Num: specNum})
	cat["AF"] = afArr
	rw.replace[rootRef.Num] = cat

	var buf bytes.Buffer
	if _, err := rw.writeTo(&buf); err != nil {
		return nil, fmt.Errorf("gopdf: rewriting PDF with scrubbed report.json: %w", err)
	}
	return buf.Bytes(), nil
}

// ============================================================================
// 2. Post-Conversion Security Helpers (AES Encryption, PKCS#7/PAdES Signing,
//    Reversible Pseudonymization, Metadata Override, Disk-Spooled Redaction)
// ============================================================================

// ScanEncryptionOptions configures post-conversion PDF password encryption.
type ScanEncryptionOptions struct {
	UserPassword  string
	OwnerPassword string
	Permissions   Permissions
	Method        EncryptionMethod
}

// ScanSignOptions configures post-conversion PKCS#7 / CMS detached digital
// signing using either in-memory PEM bytes, PEM file paths, or pre-loaded
// Certificate and crypto.Signer values.
type ScanSignOptions struct {
	CertPEM     []byte
	KeyPEM      []byte
	CertPath    string
	KeyPath     string
	Certificate *x509.Certificate
	Signer      crypto.Signer
	Chain       []*x509.Certificate
	Name        string
	Reason      string
	Location    string
	Contact     string
}

// PIIPseudonymizeOptions configures reversible PII pseudonymization replacing
// detected PII spans with stable deterministic tokens (such as "[SSN_1]",
// "[EMAIL_1]") while returning a reversible token-to-original mapping table.
type PIIPseudonymizeOptions struct {
	BuiltinTypes  []string
	Patterns      []string
	Literals      []string
	StripMetadata bool
	LabelPrefix   string
}

// MetadataOverride carries optional document Info fields to overwrite on a
// converted PDF (empty fields leave the existing value unchanged).
type MetadataOverride struct {
	Title    string
	Author   string
	Subject  string
	Keywords string
}

// applyMetadataOverride merges any non-empty fields from meta onto info.
func applyMetadataOverride(info Info, meta MetadataOverride) Info {
	if meta.Title != "" {
		info.Title = meta.Title
	}
	if meta.Author != "" {
		info.Author = meta.Author
	}
	if meta.Subject != "" {
		info.Subject = meta.Subject
	}
	if meta.Keywords != "" {
		info.Keywords = meta.Keywords
	}
	return info
}

// applyMetadataOverrideToPDFBytes applies any non-empty MetadataOverride fields
// to the document Info dictionary of pdfBytes via a clean incremental update.
func applyMetadataOverrideToPDFBytes(pdfBytes []byte, meta MetadataOverride) ([]byte, error) {
	if len(pdfBytes) == 0 {
		return nil, errors.New("gopdf: empty PDF input for metadata override")
	}
	if meta.Title == "" && meta.Author == "" && meta.Subject == "" && meta.Keywords == "" {
		out := make([]byte, len(pdfBytes))
		copy(out, pdfBytes)
		return out, nil
	}
	r, err := NewReader(pdfBytes)
	if err != nil {
		return nil, fmt.Errorf("gopdf: opening PDF for metadata override: %w", err)
	}
	info := applyMetadataOverride(r.Info(), meta)
	u := Update(r)
	u.SetInfo(info)
	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		return nil, fmt.Errorf("gopdf: writing PDF with metadata override: %w", err)
	}
	return buf.Bytes(), nil
}

type piiNamedRule struct {
	category string
	re       *regexp.Regexp
}

type piiPseudoMatch struct {
	start    int
	end      int
	category string
	text     string
}

// applyPIIPseudonymizationToPDFBytes scans pdfBytes for every configured
// built-in PII type (filtering credit cards with Luhn validation), custom
// regex Patterns, and Literals, assigns stable deterministic tokens (for
// example "[SSN_1]", "[EMAIL_1]"), runs gopdf.Pseudonymize to rewrite the PDF
// cleanly without leaving original bytes behind, and returns (out, tokenMap,
// count, err) where tokenMap maps each emitted token back to its original text.
func applyPIIPseudonymizationToPDFBytes(pdfBytes []byte, opts PIIPseudonymizeOptions) (out []byte, tokenMap map[string]string, count int, err error) {
	return applyPIIPseudonymizationToPDFBytesContext(context.Background(), pdfBytes, opts)
}

// applyPIIPseudonymizationToPDFBytesContext is
// applyPIIPseudonymizationToPDFBytes stopping page by page once ctx is
// cancelled.
func applyPIIPseudonymizationToPDFBytesContext(ctx context.Context, pdfBytes []byte, opts PIIPseudonymizeOptions) (out []byte, tokenMap map[string]string, count int, err error) {
	if len(pdfBytes) == 0 {
		return nil, nil, 0, errors.New("gopdf: empty PDF input for PII pseudonymization")
	}

	rules, wantCreditCard, err := resolvePIIPseudonymizeRules(opts)
	if err != nil {
		return nil, nil, 0, err
	}

	r, err := NewReader(pdfBytes)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("gopdf: opening PDF for PII pseudonymization: %w", err)
	}
	r.withContext(ctx)

	tokenMap = make(map[string]string)
	if len(rules) == 0 && !wantCreditCard && len(opts.Literals) == 0 {
		if opts.StripMetadata {
			stripped, serr := stripPDFMetadataViaRewrite(r)
			return stripped, tokenMap, 0, serr
		}
		cp := make([]byte, len(pdfBytes))
		copy(cp, pdfBytes)
		return cp, tokenMap, 0, nil
	}

	cleanLits := make([]string, 0, len(opts.Literals))
	seenLit := make(map[string]bool, len(opts.Literals))
	for _, lit := range opts.Literals {
		if lit == "" || seenLit[lit] {
			continue
		}
		seenLit[lit] = true
		cleanLits = append(cleanLits, lit)
	}
	sort.SliceStable(cleanLits, func(i, j int) bool {
		return len(cleanLits[i]) > len(cleanLits[j])
	})

	prefix := strings.TrimRight(strings.TrimSpace(opts.LabelPrefix), "_")
	origToToken := make(map[string]string)
	catCounts := make(map[string]int)
	var subs []Pseudonym

	assignToken := func(category, val string) {
		if val == "" {
			return
		}
		if _, exists := origToToken[val]; exists {
			return
		}
		catCounts[category]++
		var tok string
		if prefix != "" {
			tok = fmt.Sprintf("[%s_%s_%d]", prefix, category, catCounts[category])
		} else {
			tok = fmt.Sprintf("[%s_%d]", category, catCounts[category])
		}
		origToToken[val] = tok
		tokenMap[tok] = val
		subs = append(subs, Pseudonym{
			From:     val,
			To:       tok,
			FitWidth: true,
			MinScale: 0.35,
		})
	}

	findIn := func(txt string) []piiPseudoMatch {
		var matches []piiPseudoMatch
		if wantCreditCard {
			for _, idx := range piiCreditCardCandidateRe.FindAllStringIndex(txt, -1) {
				if idx[1] > idx[0] && isValidLuhn(txt[idx[0]:idx[1]]) {
					matches = append(matches, piiPseudoMatch{
						start: idx[0], end: idx[1], category: "CREDIT_CARD", text: txt[idx[0]:idx[1]],
					})
				}
			}
		}
		for _, rule := range rules {
			for _, idx := range rule.re.FindAllStringIndex(txt, -1) {
				if idx[1] > idx[0] {
					matches = append(matches, piiPseudoMatch{
						start: idx[0], end: idx[1], category: rule.category, text: txt[idx[0]:idx[1]],
					})
				}
			}
		}
		for _, lit := range cleanLits {
			for _, rg := range literalRanges(txt, lit, matchWords) {
				if rg[1] > rg[0] {
					matches = append(matches, piiPseudoMatch{
						start: rg[0], end: rg[1], category: "LITERAL", text: txt[rg[0]:rg[1]],
					})
				}
			}
		}
		return matches
	}
	scanText := func(txt string) {
		if txt == "" {
			return
		}
		byPosition := func(ms []piiPseudoMatch) []piiPseudoMatch {
			sort.SliceStable(ms, func(i, j int) bool {
				if ms[i].start != ms[j].start {
					return ms[i].start < ms[j].start
				}
				return ms[i].end > ms[j].end
			})
			return ms
		}
		matches := byPosition(findIn(txt))
		// A value a line break runs through ("555-321-\n7788",
		// "Zephy-\nrus") is found in a joined reading of the text and
		// recorded as that reading has it; Pseudonymize finds it across the
		// break. Matches from the text as written come first, then the
		// hyphen-kept reading, then the hyphen-dropped one, and a later
		// match is taken only where no earlier one covers the same text.
		for _, v := range piiTextViews(txt) {
			for _, m := range byPosition(findIn(v.text)) {
				sp := v.viewSpan([2]int{m.start, m.end})
				m.start, m.end = sp[0], sp[1]
				matches = append(matches, m)
			}
		}
		if len(matches) == 0 {
			return
		}
		var taken [][2]int
		for _, m := range matches {
			overlaps := false
			for _, t := range taken {
				if m.start < t[1] && t[0] < m.end {
					overlaps = true
					break
				}
			}
			if overlaps {
				continue
			}
			taken = append(taken, [2]int{m.start, m.end})
			assignToken(m.category, m.text)
		}
	}

	for p := 0; p < r.NumPages(); p++ {
		if txt, perr := r.PageText(p); perr == nil {
			scanText(txt)
		}
		if annotTxt := r.annotationText(p); annotTxt != "" {
			scanText(annotTxt)
		}
	}
	info := r.Info()
	scanText(info.Title)
	scanText(info.Author)
	scanText(info.Subject)
	scanText(info.Keywords)

	if len(subs) == 0 {
		if opts.StripMetadata {
			stripped, serr := stripPDFMetadataViaRewrite(r)
			return stripped, tokenMap, 0, serr
		}
		cp := make([]byte, len(pdfBytes))
		copy(cp, pdfBytes)
		return cp, tokenMap, 0, nil
	}

	var buf bytes.Buffer
	res, err := Pseudonymize(r, &buf, subs)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("gopdf: pseudonymizing PII: %w", err)
	}
	out = buf.Bytes()
	count = res.Total()
	// Pseudonymize checks its result for the values as written, so a value
	// a line break runs through ("555-321-\n7788") passes the check
	// untouched and its line-crossing pass never runs. Look again the way
	// the values were found, and run that pass if one is still readable.
	if residual := residualPseudonyms(r, out, subs); len(residual) > 0 {
		if r2, rerr := r.derived(out); rerr == nil {
			if again, ok := pseudonymizeAcrossLines(r2, residual); ok {
				out = again.out
				count += again.count
			}
		}
		// A value neither pass could replace is redacted rather than left
		// readable: a leaked value is the worse failure.
		if left := residualPseudonyms(r, out, subs); len(left) > 0 {
			redacted, rerr := redactResidualPseudonyms(r, out, left)
			if rerr != nil {
				return nil, nil, 0, fmt.Errorf("gopdf: pseudonymizing PII: %d value(s) a line break runs through could not be replaced or redacted: %w", len(left), rerr)
			}
			out = redacted
		}
	}

	if opts.StripMetadata {
		r2, rerr := NewReader(out)
		if rerr != nil {
			return nil, nil, 0, fmt.Errorf("gopdf: reopening pseudonymized PDF for metadata strip: %w", rerr)
		}
		out, err = stripPDFMetadataViaRewrite(r2)
		if err != nil {
			return nil, nil, 0, err
		}
	}

	return out, tokenMap, count, nil
}

func resolvePIIPseudonymizeRules(opts PIIPseudonymizeOptions) ([]piiNamedRule, bool, error) {
	enabled := make(map[string]bool)
	for _, raw := range opts.BuiltinTypes {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "" {
			continue
		}
		switch k {
		case "all":
			enabled["ssn"] = true
			enabled["credit_card"] = true
			enabled["email"] = true
			enabled["phone"] = true
			enabled["iban"] = true
			enabled["ip"] = true
		case "ssn":
			enabled["ssn"] = true
		case "credit_card", "creditcard", "cc":
			enabled["credit_card"] = true
		case "email":
			enabled["email"] = true
		case "phone":
			enabled["phone"] = true
		case "iban":
			enabled["iban"] = true
		case "ip", "ipv4", "ipv6":
			enabled["ip"] = true
		default:
			return nil, false, fmt.Errorf("gopdf: unknown PII builtin type %q", k)
		}
	}

	var rules []piiNamedRule
	if enabled["ssn"] {
		rules = append(rules, piiNamedRule{category: "SSN", re: piiSSNRe})
	}
	if enabled["email"] {
		rules = append(rules, piiNamedRule{category: "EMAIL", re: piiEmailRe})
	}
	if enabled["phone"] {
		rules = append(rules, piiNamedRule{category: "PHONE", re: piiPhoneRe})
	}
	if enabled["iban"] {
		rules = append(rules, piiNamedRule{category: "IBAN", re: piiIBANRe})
	}
	if enabled["ip"] {
		rules = append(rules, piiNamedRule{category: "IP", re: piiIPRe})
	}
	for _, pat := range opts.Patterns {
		if pat == "" {
			continue
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, false, fmt.Errorf("gopdf: invalid PII pseudonymize pattern %q: %w", pat, err)
		}
		rules = append(rules, piiNamedRule{category: "PATTERN", re: re})
	}
	return rules, enabled["credit_card"], nil
}

func stripPDFMetadataViaRewrite(r *Reader) ([]byte, error) {
	rw := newRewriter(r)
	rw.stripInfo = true
	if rootRef, ok := r.trailer["Root"].(Ref); ok {
		cat := r.Catalog().Clone()
		if metaRef, ok := cat["Metadata"].(Ref); ok {
			rw.drop[metaRef.Num] = true
		}
		delete(cat, "Metadata")
		rw.replace[rootRef.Num] = cat
	}
	var buf bytes.Buffer
	if _, err := rw.writeTo(&buf); err != nil {
		return nil, fmt.Errorf("gopdf: stripping PDF metadata: %w", err)
	}
	return buf.Bytes(), nil
}

// applyOutputEncryptionToPDFBytes encrypts pdfBytes using AES-128 or AES-256
// via a full object-graph rewrite so bookmarks (/Outlines), Tagged PDF
// (/StructTreeRoot), interactive forms (/AcroForm), page labels, associated
// files (/AF), and metadata survive completely intact.
func applyOutputEncryptionToPDFBytes(pdfBytes []byte, enc ScanEncryptionOptions) ([]byte, error) {
	if len(pdfBytes) == 0 {
		return nil, errors.New("gopdf: empty PDF input for encryption")
	}
	r, err := NewReader(pdfBytes)
	if err != nil {
		return nil, fmt.Errorf("gopdf: opening PDF for encryption: %w", err)
	}
	rootRef, ok := r.trailer["Root"].(Ref)
	if !ok {
		return nil, errors.New("gopdf: catalog is not an indirect object")
	}

	// Preserve existing file ID when present, otherwise generate a fresh 16-byte ID.
	var docID []byte
	if idArr, ok := r.resolve(r.trailer["ID"]).(Array); ok && len(idArr) > 0 {
		if s, ok := r.resolve(idArr[0]).(String); ok && len(s) > 0 {
			docID = append([]byte(nil), []byte(s)...)
		}
	}
	if len(docID) == 0 {
		docID = make([]byte, 16)
		if _, err := rand.Read(docID); err != nil {
			return nil, fmt.Errorf("gopdf: generating document ID: %w", err)
		}
	}

	setup := &encryptSetup{
		user:   enc.UserPassword,
		owner:  enc.OwnerPassword,
		perms:  enc.Permissions,
		method: enc.Method,
	}
	crypt, err := setup.build(docID)
	if err != nil {
		return nil, fmt.Errorf("gopdf: building encryption handler: %w", err)
	}

	rw := newRewriter(r)
	roots := []any{rootRef}
	infoRef, hasInfo := r.trailer["Info"].(Ref)
	if hasInfo {
		roots = append(roots, infoRef)
	}
	live, err := rw.reachable(roots)
	if err != nil {
		return nil, fmt.Errorf("gopdf: collecting objects for encryption: %w", err)
	}
	nums := make([]int, 0, len(live))
	for num := range live {
		nums = append(nums, num)
	}
	sort.Ints(nums)

	encryptNum := maxInt(r.maxObjectNumber(), maxOf(nums)) + 1

	var buf bytes.Buffer
	ow := &offsetWriter{w: &buf, crypt: crypt}
	version := rw.version()
	if crypt.r >= 6 {
		version = "2.0"
	} else if version < "1.6" {
		version = "1.6"
	}
	ow.printf("%%PDF-%s\n", version)
	ow.Write([]byte{'%', 0xE2, 0xE3, 0xCF, 0xD3, '\n'})

	ctx := &writeCtx{
		refsAreLiteral: true,
		exactReals:     true,
		encrypt: func(b []byte) []byte {
			return ow.encryptBytes(b, ow.strMethod())
		},
	}

	offsets := make(map[int]int64, len(nums)+1)
	for _, num := range nums {
		obj, oerr := rw.object(num)
		if oerr != nil {
			obj = nil
		}
		offsets[num] = ow.n
		ow.obj = num
		ow.printf("%d 0 obj\n", num)
		switch v := obj.(type) {
		case *rawStream:
			data := ow.encryptBytes(v.data, ow.stmMethod())
			dict := cloneDict(v.dict)
			delete(dict, "Length")
			ow.str("<<")
			for _, k := range sortedKeys(dict) {
				ow.str(" ")
				writeName(ow, k)
				ow.str(" ")
				writeValue(ow, dict[k], ctx)
			}
			ow.printf(" /Length %d >>\nstream\n", len(data))
			ow.Write(data)
			ow.str("\nendstream\n")
		default:
			writeValue(ow, v, ctx)
			ow.str("\n")
		}
		ow.str("endobj\n")
	}

	// Write the /Encrypt dictionary itself unencrypted per ISO 32000-1 §7.6.1.
	offsets[encryptNum] = ow.n
	ow.obj = encryptNum
	savedCrypt := ow.crypt
	ow.crypt = nil
	ow.printf("%d 0 obj\n", encryptNum)
	writeValue(ow, crypt.encDict, &writeCtx{refsAreLiteral: true, exactReals: true})
	ow.str("\nendobj\n")
	ow.crypt = savedCrypt

	written := append(append([]int(nil), nums...), encryptNum)
	sort.Ints(written)

	xrefAt := ow.n
	rw.writeXref(ow, written, offsets)
	ow.printf("trailer\n<< /Size %d /Root %d 0 R", maxOf(written)+1, rootRef.Num)
	if hasInfo && live[infoRef.Num] {
		ow.printf(" /Info %d 0 R", infoRef.Num)
	}
	ow.printf(" /Encrypt %d 0 R", encryptNum)
	ow.printf(" /ID [<%X> <%X>]", docID, docID)
	ow.printf(" >>\nstartxref\n%d\n%%%%EOF\n", xrefAt)

	if ow.err != nil {
		return nil, fmt.Errorf("gopdf: writing encrypted PDF: %w", ow.err)
	}
	return buf.Bytes(), nil
}

// applyDigitalSignatureToPDFBytes loads signing credentials from sig (either
// directly supplied Certificate+Signer, in-memory CertPEM/KeyPEM, or PEM files
// at CertPath/KeyPath supporting PKCS#1, PKCS#8, and EC private keys), applies
// a detached CMS/PKCS#7 signature via Updater.Sign, and verifies that the
// resulting signature reads back cleanly via r.Signatures() and Signature.Verify.
func applyDigitalSignatureToPDFBytes(pdfBytes []byte, sig ScanSignOptions) ([]byte, error) {
	return applyDigitalSignatureToPDFBytesWithPassword(pdfBytes, sig, "")
}

func applyDigitalSignatureToPDFBytesWithPassword(pdfBytes []byte, sig ScanSignOptions, password string) ([]byte, error) {
	if len(pdfBytes) == 0 {
		return nil, errors.New("gopdf: empty PDF input for digital signing")
	}
	cert, chain, signer, err := resolveScanSignCredentials(sig)
	if err != nil {
		return nil, err
	}

	var r *Reader
	if password != "" {
		r, err = NewReaderPassword(pdfBytes, password)
	} else {
		r, err = NewReader(pdfBytes)
	}
	if err != nil {
		return nil, fmt.Errorf("gopdf: opening PDF for digital signing: %w", err)
	}

	existingSigs := r.Signatures()
	usedFields := make(map[string]bool, len(existingSigs))
	for _, s := range existingSigs {
		usedFields[s.Field] = true
	}
	fieldName := "Signature1"
	for idx := 1; usedFields[fieldName]; idx++ {
		fieldName = fmt.Sprintf("Signature%d", idx)
	}

	reserve := defaultSigReserve
	if len(chain) > 2 {
		reserve += len(chain) * 2048
	}

	u := Update(r)
	if err := u.Sign(SignOptions{
		Certificate:   cert,
		Key:           signer,
		Chain:         chain,
		Name:          sig.Name,
		Reason:        sig.Reason,
		Location:      sig.Location,
		ContactInfo:   sig.Contact,
		FieldName:     fieldName,
		ReservedBytes: reserve,
	}); err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	if _, err := u.WriteTo(&buf); err != nil {
		return nil, fmt.Errorf("gopdf: writing signed PDF: %w", err)
	}
	signed := buf.Bytes()

	// Verify read-back through Reader.Signatures() and cryptographic verification.
	var r2 *Reader
	if password != "" {
		r2, err = NewReaderPassword(signed, password)
	} else {
		r2, err = NewReader(signed)
	}
	if err != nil {
		return nil, fmt.Errorf("gopdf: signed PDF read-back failed: %w", err)
	}
	sigs := r2.Signatures()
	found := false
	for _, s := range sigs {
		if s.Field == fieldName {
			if err := s.Verify(); err != nil {
				return nil, fmt.Errorf("gopdf: signed PDF signature verification failed: %w", err)
			}
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("gopdf: signed PDF read-back missing signature field %q", fieldName)
	}
	return signed, nil
}

func resolveScanSignCredentials(sig ScanSignOptions) (*x509.Certificate, []*x509.Certificate, crypto.Signer, error) {
	cert := sig.Certificate
	chain := append([]*x509.Certificate(nil), sig.Chain...)
	signer := sig.Signer

	if cert == nil {
		certPEM := sig.CertPEM
		if len(certPEM) == 0 && sig.CertPath != "" {
			var err error
			certPEM, err = os.ReadFile(sig.CertPath)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("gopdf: reading signing certificate %s: %w", sig.CertPath, err)
			}
		}
		if len(certPEM) == 0 {
			return nil, nil, nil, errors.New("gopdf: digital signing requires Certificate, CertPEM, or CertPath")
		}
		var parsed []*x509.Certificate
		rest := certPEM
		for len(rest) > 0 {
			var blk *pem.Block
			blk, rest = pem.Decode(rest)
			if blk == nil {
				break
			}
			if blk.Type == "CERTIFICATE" || strings.HasSuffix(blk.Type, " CERTIFICATE") {
				c, err := x509.ParseCertificate(blk.Bytes)
				if err != nil {
					return nil, nil, nil, fmt.Errorf("gopdf: parsing certificate PEM: %w", err)
				}
				parsed = append(parsed, c)
			}
		}
		if len(parsed) == 0 {
			return nil, nil, nil, errors.New("gopdf: no CERTIFICATE PEM block found")
		}
		cert = parsed[0]
		if len(parsed) > 1 {
			chain = append(parsed[1:], chain...)
		}
	}

	if signer == nil {
		keyPEM := sig.KeyPEM
		if len(keyPEM) == 0 && sig.KeyPath != "" {
			var err error
			keyPEM, err = os.ReadFile(sig.KeyPath)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("gopdf: reading signing key %s: %w", sig.KeyPath, err)
			}
		}
		if len(keyPEM) == 0 {
			return nil, nil, nil, errors.New("gopdf: digital signing requires Signer, KeyPEM, or KeyPath")
		}
		var err error
		signer, err = parsePrivateKeyPEM(keyPEM)
		if err != nil {
			return nil, nil, nil, err
		}
	}

	return cert, chain, signer, nil
}

func parsePrivateKeyPEM(pemBytes []byte) (crypto.Signer, error) {
	rest := pemBytes
	var lastErr error
	for len(rest) > 0 {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if !strings.Contains(blk.Type, "PRIVATE KEY") {
			continue
		}
		if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
			if s, ok := k.(crypto.Signer); ok {
				return s, nil
			}
			return nil, fmt.Errorf("gopdf: PKCS#8 private key %T does not implement crypto.Signer", k)
		} else {
			lastErr = err
		}
		if k, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
			return k, nil
		} else {
			lastErr = err
		}
		if k, err := x509.ParseECPrivateKey(blk.Bytes); err == nil {
			return k, nil
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("gopdf: parsing private key PEM: %w", lastErr)
	}
	return nil, errors.New("gopdf: no PRIVATE KEY PEM block found")
}

// applyPIIRedactionStreamed saves doc directly to a temporary spool file on
// disk, opens it with Open(tmpPath) + Redact, and writes the permanently
// redacted PDF directly to a disk file so StreamMedia + RedactPII avoids
// holding duplicate full-PDF byte slices in heap RAM. Callers must invoke the
// returned cleanup function once finished reading outPath.
func applyPIIRedactionStreamed(doc *Document, opts PIIRedactOptions, tempDir string) (outPath string, nMarks int, cleanup func(), err error) {
	return applyPIIRedactionStreamedWithAreas(context.Background(), doc, opts, nil, tempDir)
}

func applyPIIRedactionStreamedWithAreas(ctx context.Context, doc *Document, opts PIIRedactOptions, extraAreas []piiPageArea, tempDir string) (outPath string, nMarks int, cleanup func(), err error) {
	if doc == nil {
		return "", 0, nil, errors.New("gopdf: nil Document for streamed PII redaction")
	}
	cfg, err := resolvePIIRedactOptions(opts)
	if err != nil {
		return "", 0, nil, err
	}
	if tempDir != "" {
		if err := os.MkdirAll(tempDir, 0o755); err != nil {
			return "", 0, nil, fmt.Errorf("gopdf: creating redaction spool dir: %w", err)
		}
	}

	inFile, err := os.CreateTemp(tempDir, "gopdf-redact-in-*.pdf")
	if err != nil {
		return "", 0, nil, fmt.Errorf("gopdf: creating redaction spool file: %w", err)
	}
	inPath := inFile.Name()
	if err := inFile.Close(); err != nil {
		_ = os.Remove(inPath)
		return "", 0, nil, err
	}

	if err := doc.saveContext(ctx, inPath); err != nil {
		_ = os.Remove(inPath)
		if ctx.Err() != nil {
			return "", 0, nil, ctx.Err()
		}
		return "", 0, nil, fmt.Errorf("gopdf: saving document to redaction spool: %w", err)
	}

	if len(cfg.patterns) == 0 && !cfg.creditCard && !opts.StripMetadata && len(extraAreas) == 0 {
		return inPath, 0, func() { _ = os.Remove(inPath) }, nil
	}

	r, err := Open(inPath)
	if err != nil {
		_ = os.Remove(inPath)
		return "", 0, nil, fmt.Errorf("gopdf: opening spooled PDF for redaction: %w", err)
	}
	r.withContext(ctx)

	rd := Redact(r)
	rd.StripMetadata(opts.StripMetadata)
	if opts.FillColor != nil {
		rd.SetFill(*opts.FillColor)
	}
	for _, a := range extraAreas {
		if a.page >= 0 && a.page < r.NumPages() && a.w > 0 && a.h > 0 {
			rd.Area(a.page, a.x, a.y, a.w, a.h)
		}
	}
	for _, re := range cfg.patterns {
		rd.Pattern(re)
	}
	if cfg.creditCard {
		validatedCards := make(map[string]bool)
		for p := 0; p < r.NumPages(); p++ {
			txt, perr := r.PageText(p)
			if perr != nil {
				continue
			}
			for _, card := range extractLuhnCreditCards(txt) {
				if !validatedCards[card] {
					validatedCards[card] = true
					rd.Text(card)
				}
			}
		}
		rd.Match(func(run *TextRun) bool {
			if run == nil || run.Text == "" {
				return false
			}
			for _, card := range extractLuhnCreditCards(run.Text) {
				if !validatedCards[card] {
					return true
				}
			}
			return false
		})
	}

	marks, err := rd.Marks()
	if err != nil {
		_ = os.Remove(inPath)
		return "", 0, nil, fmt.Errorf("gopdf: planning streamed PII redaction: %w", err)
	}
	if len(marks) == 0 && !opts.StripMetadata && !pdfHasAttachmentsOrLeakRoutes(r) {
		return inPath, 0, func() { _ = os.Remove(inPath) }, nil
	}

	outFile, err := os.CreateTemp(tempDir, "gopdf-redact-out-*.pdf")
	if err != nil {
		_ = os.Remove(inPath)
		return "", 0, nil, fmt.Errorf("gopdf: creating redacted output spool file: %w", err)
	}
	outPath = outFile.Name()
	if err := outFile.Close(); err != nil {
		_ = os.Remove(inPath)
		_ = os.Remove(outPath)
		return "", 0, nil, err
	}

	if err := rd.Save(outPath); err != nil {
		_ = os.Remove(inPath)
		_ = os.Remove(outPath)
		return "", 0, nil, fmt.Errorf("gopdf: writing streamed redacted PDF: %w", err)
	}
	// Remove the unredacted input spool file immediately once the redacted copy
	// is safely flushed to disk.
	_ = os.Remove(inPath)

	return outPath, len(marks), func() { _ = os.Remove(outPath) }, nil
}

// ============================================================================
// 3. Pixel-Content Blank Page Detection & Perceptual Duplicate Detection
// ============================================================================

// isVisuallyBlankScan determines whether a scanned page image is a visually
// blank sheet (such as an empty duplex ADF back page containing scanner dust
// speckles, 2/3-hole binder punch marks along the edges, or faint scanner
// border shadows) while never falsely flagging brief title pages, pages with
// at least 1 valid OCR word, or pages with real drawings or signatures.
func isVisuallyBlankScan(img *image.NRGBA, words []analyzedWord, bg [3]uint8) (blank bool, inkRatio float64) {
	hasValidWord := false
	for _, w := range words {
		txt := strings.TrimSpace(w.text)
		if txt == "" {
			continue
		}
		if w.alnumCount > 0 {
			hasValidWord = true
			break
		}
		for _, r := range txt {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				hasValidWord = true
				break
			}
		}
		if hasValidWord {
			break
		}
	}

	if img == nil {
		return !hasValidWord, 0
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return !hasValidWord, 0
	}

	// Exclude the extreme 4% outer scanner edge strip where flatbed frames and
	// paper-edge shadows occur.
	edgeX := int(math.Floor(float64(w) * 0.04))
	edgeY := int(math.Floor(float64(h) * 0.04))
	if w < 32 {
		edgeX = 0
	}
	if h < 32 {
		edgeY = 0
	}
	roiX0, roiY0 := edgeX, edgeY
	roiX1, roiY1 := w-edgeX-1, h-edgeY-1
	if roiX1 < roiX0 || roiY1 < roiY0 {
		roiX0, roiY0, roiX1, roiY1 = 0, 0, w-1, h-1
	}
	rw := roiX1 - roiX0 + 1
	rh := roiY1 - roiY0 + 1
	totalROI := rw * rh
	if totalROI <= 0 {
		return !hasValidWord, 0
	}

	const (
		inkDistSq    = 42 * 42
		shadowDistSq = 68 * 68
	)
	bgR, bgG, bgB := bg[0], bg[1], bg[2]
	pix := img.Pix
	stride := img.Stride

	// Margin boundaries for edge-shadow and binder-punch filtering.
	shadowBandX := max(edgeX+2, int(math.Ceil(float64(w)*0.085)))
	shadowBandY := max(edgeY+2, int(math.Ceil(float64(h)*0.085)))
	punchLeftX := int(math.Ceil(float64(w) * 0.13))
	punchRightX := int(math.Floor(float64(w) * 0.87))
	punchTopY := int(math.Ceil(float64(h) * 0.11))
	punchBotY := int(math.Floor(float64(h) * 0.89))
	maxPunchDimX := max(72, int(math.Ceil(float64(w)*0.10)))
	maxPunchDimY := max(72, int(math.Ceil(float64(h)*0.10)))

	// Build binary ink map over the interior ROI.
	inkMap := make([]bool, totalROI)
	rawInkCount := 0
	for sy := 0; sy < rh; sy++ {
		gy := roiY0 + sy
		rowOff := (b.Min.Y+gy-img.Rect.Min.Y)*stride + (b.Min.X-img.Rect.Min.X)*4
		inShadowY := gy < shadowBandY || gy >= h-shadowBandY
		for sx := 0; sx < rw; sx++ {
			gx := roiX0 + sx
			o := rowOff + gx*4
			r, g, bl := pix[o], pix[o+1], pix[o+2]
			d2 := colorDistSq(r, g, bl, bgR, bgG, bgB)
			if d2 < inkDistSq {
				continue
			}
			// Require higher contrast inside the outer 4..8.5% border shadow zone
			// when the pixel is neutral gray so faint flatbed edge gradients never
			// trigger false non-blank ink.
			if inShadowY || gx < shadowBandX || gx >= w-shadowBandX {
				chroma := max(int(r), max(int(g), int(bl))) - min(int(r), min(int(g), int(bl)))
				if chroma < 24 && d2 < shadowDistSq {
					continue
				}
			}
			inkMap[sy*rw+sx] = true
			rawInkCount++
		}
	}

	if rawInkCount == 0 {
		return !hasValidWord, 0
	}

	// Connected-component filtering on ink pixels to cleanly ignore:
	//  - isolated dust speckles (tiny 1..4px dots)
	//  - neutral circular 2/3-hole binder punch marks in outer margin strips
	//  - neutral flatbed edge-shadow strips touching the ROI boundary
	visited := make([]bool, totalROI)
	queue := make([]int, 0, 256)

	coherentInk := 0
	coherentComps := 0
	maxCompSpan := 0
	hasLargeSignatureOrDrawing := false

	minSigSpan := 24
	minSigPix := 35
	if minDim := min(w, h); minDim < 320 {
		minSigSpan = max(8, minDim/14)
		minSigPix = max(14, minSigSpan+4)
	}

	for idx := 0; idx < totalROI; idx++ {
		if !inkMap[idx] || visited[idx] {
			continue
		}
		visited[idx] = true
		queue = append(queue[:0], idx)
		minSX, maxSX := idx%rw, idx%rw
		minSY, maxSY := idx/rw, idx/rw
		chromaSum := 0

		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			cx, cy := cur%rw, cur/rw
			if cx < minSX {
				minSX = cx
			}
			if cx > maxSX {
				maxSX = cx
			}
			if cy < minSY {
				minSY = cy
			}
			if cy > maxSY {
				maxSY = cy
			}
			gx, gy := roiX0+cx, roiY0+cy
			o := (b.Min.Y+gy-img.Rect.Min.Y)*stride + (b.Min.X+gx-img.Rect.Min.X)*4
			r, g, bl := int(pix[o]), int(pix[o+1]), int(pix[o+2])
			chromaSum += max(r, max(g, bl)) - min(r, min(g, bl))

			for dy := -1; dy <= 1; dy++ {
				ny := cy + dy
				if ny < 0 || ny >= rh {
					continue
				}
				for dx := -1; dx <= 1; dx++ {
					if dx == 0 && dy == 0 {
						continue
					}
					nx := cx + dx
					if nx < 0 || nx >= rw {
						continue
					}
					ni := ny*rw + nx
					if inkMap[ni] && !visited[ni] {
						visited[ni] = true
						queue = append(queue, ni)
					}
				}
			}
		}

		pixCount := len(queue)
		bw := maxSX - minSX + 1
		bh := maxSY - minSY + 1
		gMinX, gMaxX := roiX0+minSX, roiX0+maxSX
		gMinY, gMaxY := roiY0+minSY, roiY0+maxSY
		avgChroma := float64(chromaSum) / float64(max(1, pixCount))

		// 1. Dust speckle rejection: isolated tiny dots.
		if pixCount <= 12 && bw <= 4 && bh <= 4 {
			continue
		}

		// 2. Neutral edge-shadow strip touching ROI border and staying inside outer 8.5%.
		if avgChroma < 28 {
			touchLeft := minSX <= 1 && gMaxX < shadowBandX
			touchRight := maxSX >= rw-2 && gMinX >= w-shadowBandX
			touchTop := minSY <= 1 && gMaxY < shadowBandY
			touchBot := maxSY >= rh-2 && gMinY >= h-shadowBandY
			if touchLeft || touchRight || touchTop || touchBot {
				continue
			}
		}

		// 3. 2/3-hole binder punch mark rejection in outer left/right/top/bottom strips.
		inPunchMargin := gMaxX < punchLeftX || gMinX >= punchRightX || gMaxY < punchTopY || gMinY >= punchBotY
		if inPunchMargin && avgChroma < 32 && bw >= 8 && bh >= 8 && bw <= maxPunchDimX && bh <= maxPunchDimY {
			aspect := float64(bw) / float64(bh)
			fillFrac := float64(pixCount) / float64(bw*bh)
			if aspect >= 0.55 && aspect <= 1.85 && fillFrac >= 0.35 {
				continue
			}
		}

		coherentInk += pixCount
		coherentComps++
		span := max(bw, bh)
		if span > maxCompSpan {
			maxCompSpan = span
		}
		if span >= minSigSpan && pixCount >= minSigPix {
			hasLargeSignatureOrDrawing = true
		}
	}

	inkRatio = float64(coherentInk) / float64(totalROI)
	if hasValidWord {
		return false, inkRatio
	}
	if hasLargeSignatureOrDrawing {
		return false, inkRatio
	}
	if coherentComps >= 4 && coherentInk >= 64 {
		return false, inkRatio
	}
	if inkRatio >= 0.0015 {
		return false, inkRatio
	}
	return true, inkRatio
}

// computePageDHash computes a 64-bit perceptual difference hash (dHash) over a
// 9x8 area-averaged luminance grid of img (trimming the extreme 2% outer edges
// for scanner border tolerance). Returns 0 for nil, empty, or visually flat /
// blank pages so blank pages are cleanly excluded from duplicate detection.
func computePageDHash(img *image.NRGBA) uint64 {
	if img == nil {
		return 0
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return 0
	}

	marginX, marginY := 0, 0
	if w >= 64 {
		marginX = int(float64(w) * 0.02)
	}
	if h >= 64 {
		marginY = int(float64(h) * 0.02)
	}
	x0, y0 := marginX, marginY
	cw, ch := w-2*marginX, h-2*marginY
	if cw < 9 || ch < 8 {
		x0, y0, cw, ch = 0, 0, w, h
	}

	// Compute 32 horizontal-gradient bits (9x4 grid) + 32 vertical-gradient bits
	// (8x5 grid) in a single pass over the ROI. Using both axes distinguishes
	// full-width horizontal layouts as well as columnar layouts, and applying a
	// noise deadband avoids random bit flips across uniform white paper margins
	// when rescanned pages have minor dust speckles.
	var (
		hSum [4][9]float64
		hCnt [4][9]int
		vSum [5][8]float64
		vCnt [5][8]int
	)

	pix := img.Pix
	stride := img.Stride
	minXOff := b.Min.X - img.Rect.Min.X
	minYOff := b.Min.Y - img.Rect.Min.Y

	for dy := 0; dy < ch; dy++ {
		y := y0 + dy
		hr := (dy * 4) / ch
		vr := (dy * 5) / ch
		rowOff := (minYOff + y) * stride
		for dx := 0; dx < cw; dx++ {
			x := x0 + dx
			o := rowOff + (minXOff+x)*4
			lum := 0.299*float64(pix[o]) + 0.587*float64(pix[o+1]) + 0.114*float64(pix[o+2])
			hc := (dx * 9) / cw
			vc := (dx * 8) / cw
			hSum[hr][hc] += lum
			hCnt[hr][hc]++
			vSum[vr][vc] += lum
			vCnt[vr][vc]++
		}
	}

	var hGrid [4][9]float64
	var vGrid [5][8]float64
	minVal := 255.0
	maxVal := 0.0

	for r := 0; r < 4; r++ {
		for c := 0; c < 9; c++ {
			avg := 255.0
			if hCnt[r][c] > 0 {
				avg = hSum[r][c] / float64(hCnt[r][c])
			}
			hGrid[r][c] = avg
			if avg < minVal {
				minVal = avg
			}
			if avg > maxVal {
				maxVal = avg
			}
		}
	}
	for r := 0; r < 5; r++ {
		for c := 0; c < 8; c++ {
			avg := 255.0
			if vCnt[r][c] > 0 {
				avg = vSum[r][c] / float64(vCnt[r][c])
			}
			vGrid[r][c] = avg
			if avg < minVal {
				minVal = avg
			}
			if avg > maxVal {
				maxVal = avg
			}
		}
	}

	// Visually uniform / blank page sentinel: return 0 so blank sheets never
	// collide with each other in detectDuplicatePages.
	dynRange := maxVal - minVal
	if dynRange < 2.5 {
		return 0
	}
	eps := math.Max(1.5, 0.025*dynRange)

	var hash uint64
	bit := uint(0)
	for r := 0; r < 4; r++ {
		for c := 0; c < 8; c++ {
			if hGrid[r][c] > hGrid[r][c+1]+eps {
				hash |= 1 << bit
			}
			bit++
		}
	}
	for r := 0; r < 4; r++ {
		for c := 0; c < 8; c++ {
			if vGrid[r][c] > vGrid[r+1][c]+eps {
				hash |= 1 << bit
			}
			bit++
		}
	}
	return hash
}

// hammingDist64 returns the bitwise Hamming distance between two 64-bit hashes.
func hammingDist64(a, b uint64) int {
	return bits.OnesCount64(a ^ b)
}

// detectDuplicatePages identifies near-identical accidentally double-scanned
// pages from their perceptual dHashes, returning map[dupPageIdx]originalPageIdx.
// Zero hashes (blank page sentinel) are skipped so blank sheets are never
// flagged as duplicates of each other.
func detectDuplicatePages(hashes []uint64, maxHamming int) map[int]int {
	if maxHamming < 0 {
		maxHamming = 0
	}
	dups := make(map[int]int)
	originals := make([]int, 0, len(hashes))
	for i, h := range hashes {
		if h == 0 {
			continue
		}
		bestOrig := -1
		bestDist := maxHamming + 1
		for _, orig := range originals {
			d := hammingDist64(h, hashes[orig])
			if d <= maxHamming && d < bestDist {
				bestDist = d
				bestOrig = orig
			}
		}
		if bestOrig >= 0 {
			dups[i] = bestOrig
		} else {
			originals = append(originals, i)
		}
	}
	return dups
}

// ============================================================================
// 4. Batch Document Splitting on Barcode/QR Separator Sheets or Blank Sheets
// ============================================================================

// SplitDocumentOptions configures batch splitting of a scanned multi-document
// PDF packet into individual PDFs using barcode/QR separator sheets and/or
// blank separator sheets.
type SplitDocumentOptions struct {
	SplitOnBarcode    bool
	BarcodePrefix     string
	SplitOnBlank      bool
	KeepSeparatorPage bool
	OutputPrefix      string
}

// SplitDocumentPart represents one partitioned document produced by
// SplitScannedBytesContext or SplitScannedFileContext. StartPage and EndPage
// are 0-based inclusive page indices in the source document.
type SplitDocumentPart struct {
	Index          int                `json:"index"`
	Name           string             `json:"name"`
	SeparatorValue string             `json:"separator_value,omitempty"`
	StartPage      int                `json:"start_page"`
	EndPage        int                `json:"end_page"`
	PageCount      int                `json:"page_count"`
	PDFBytes       []byte             `json:"-"`
	Report         *ScanConvertReport `json:"report,omitempty"`
}

// SplitScannedBytesContext inspects pdfBytes for barcode/QR separator sheets
// and/or visually blank separator sheets according to splitOpts, partitions the
// source page ranges, converts each partition with ConvertScannedPDFContext,
// and returns the individual valid SplitDocumentPart outputs.
func SplitScannedBytesContext(ctx context.Context, pdfBytes []byte, convOpts ScanConvertOptions, splitOpts SplitDocumentOptions) ([]SplitDocumentPart, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(pdfBytes) == 0 {
		return nil, errors.New("gopdf: empty PDF input for batch splitting")
	}

	var (
		r   *Reader
		err error
	)
	if convOpts.Password != "" {
		r, err = NewReaderPassword(pdfBytes, convOpts.Password)
	} else {
		r, err = NewReader(pdfBytes)
	}
	if err != nil {
		return nil, fmt.Errorf("gopdf: opening source PDF for splitting: %w", err)
	}
	nPages := r.NumPages()
	if nPages == 0 {
		return nil, errors.New("gopdf: source PDF has no pages")
	}

	normOpts := convOpts.normalized()
	pageIndices, err := parsePageRanges(normOpts.PageRange, nPages)
	if err != nil {
		return nil, err
	}
	if len(pageIndices) == 0 {
		return nil, errors.New("gopdf: page range selected zero pages")
	}

	type rawPart struct {
		sepVal string
		pages  []int
	}
	var groups []rawPart
	var current *rawPart

	flushCurrent := func() {
		if current != nil && len(current.pages) > 0 {
			groups = append(groups, *current)
		}
		current = nil
	}

	for _, srcPage := range pageIndices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		isSep, sepVal := classifySplitSeparatorPage(ctx, r, srcPage, normOpts, splitOpts)
		if isSep {
			flushCurrent()
			current = &rawPart{sepVal: sepVal}
			if splitOpts.KeepSeparatorPage {
				current.pages = append(current.pages, srcPage)
			}
			continue
		}
		if current == nil {
			current = &rawPart{}
		}
		current.pages = append(current.pages, srcPage)
	}
	flushCurrent()

	if len(groups) == 0 {
		return nil, nil
	}

	outPrefix := sanitizeSplitFilenameComponent(splitOpts.OutputPrefix)
	usedNames := make(map[string]int, len(groups))
	parts := make([]SplitDocumentPart, 0, len(groups))

	for i, g := range groups {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		partOpts := convOpts
		partOpts.PageRange = formatPageIndexRange(g.pages)

		outBytes, rep, err := func() ([]byte, *ScanConvertReport, error) {
			doc, rep, chk, cerr := convertScannedPDFContextWithCheckpointer(ctx, r, partOpts)
			if cerr != nil {
				return nil, nil, fmt.Errorf("gopdf: converting split part %d (pages %s): %w", i+1, partOpts.PageRange, cerr)
			}
			defer func() { _ = doc.Close() }()

			out, finalRep, ferr := finalizeConvertedPDFBytes(ctx, doc, rep, partOpts)
			if ferr != nil {
				return nil, finalRep, fmt.Errorf("gopdf: finalizing split part %d: %w", i+1, ferr)
			}
			if chk != nil {
				chk.cleanup()
			}
			return out, finalRep, nil
		}()
		if err != nil {
			return nil, err
		}

		name := buildSafeSplitPartFilename(i, g.sepVal, outPrefix, usedNames)
		parts = append(parts, SplitDocumentPart{
			Index:          i,
			Name:           name,
			SeparatorValue: g.sepVal,
			StartPage:      g.pages[0],
			EndPage:        g.pages[len(g.pages)-1],
			PageCount:      len(g.pages),
			PDFBytes:       outBytes,
			Report:         rep,
		})
	}

	return parts, nil
}

// SplitScannedFileContext reads inPath, splits it with SplitScannedBytesContext,
// writes each resulting part PDF into outDir under its safe filename, and
// returns the generated SplitDocumentPart metadata and bytes.
func SplitScannedFileContext(ctx context.Context, inPath, outDir string, convOpts ScanConvertOptions, splitOpts SplitDocumentOptions) ([]SplitDocumentPart, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(inPath)
	if err != nil {
		return nil, fmt.Errorf("gopdf: reading %s: %w", inPath, err)
	}
	parts, err := SplitScannedBytesContext(ctx, raw, convOpts, splitOpts)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return parts, nil
	}
	if outDir == "" {
		outDir = filepath.Dir(inPath)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("gopdf: creating split output directory %s: %w", outDir, err)
	}
	for _, pt := range parts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dst := filepath.Join(outDir, filepath.Base(pt.Name))
		if err := os.WriteFile(dst, pt.PDFBytes, 0o644); err != nil {
			return nil, fmt.Errorf("gopdf: writing split part %s: %w", dst, err)
		}
	}
	return parts, nil
}

func classifySplitSeparatorPage(ctx context.Context, r *Reader, srcPage int, convOpts ScanConvertOptions, splitOpts SplitDocumentOptions) (isSep bool, sepVal string) {
	if !splitOpts.SplitOnBarcode && !splitOpts.SplitOnBlank {
		return false, ""
	}
	info := classifyPage(r, srcPage)

	// Fast path for structural blank pages (no images, no visible text, no vectors).
	if info.kind == PageBlank {
		if splitOpts.SplitOnBlank {
			return true, ""
		}
		return false, ""
	}

	// Acquire raster image for barcode detection and/or pixel-content blank check.
	needRaster := splitOpts.SplitOnBarcode || (splitOpts.SplitOnBlank && info.kind != PageDigital)
	if !needRaster {
		return false, ""
	}

	var img *image.NRGBA
	if info.kind == PageDigital {
		// Render digital pages only if barcode splitting is enabled (e.g. vector QR separator).
		if rendered, err := r.RenderPage(srcPage, RenderOpts{
			DPI:           150,
			IncludeText:   true,
			IncludeVector: true,
		}); err == nil && rendered != nil {
			img = toNRGBA(rendered)
		}
	} else {
		if acq, _, err := acquireScannedPageImage(r, srcPage, info, convOpts.DPI, info.visibleChars > 0); err == nil {
			img = acq
		}
	}
	if img == nil {
		return false, ""
	}

	if info.visibleChars == 0 {
		bg := estimatePaperBackground(img)
		if blank, _ := isVisuallyBlankScan(img, nil, bg); blank {
			if splitOpts.SplitOnBlank {
				return true, ""
			}
			// Visually blank sheets contain no barcodes either.
			return false, ""
		}
	}

	if splitOpts.SplitOnBarcode {
		barcodes := detectBarcodesContext(ctx, img, info.pageW, info.pageH)
		for _, bc := range barcodes {
			val := strings.TrimSpace(bc.Value)
			if val == "" {
				continue
			}
			if splitOpts.BarcodePrefix == "" || strings.HasPrefix(val, splitOpts.BarcodePrefix) {
				return true, val
			}
		}
	}

	return false, ""
}

func formatPageIndexRange(pages []int) string {
	if len(pages) == 0 {
		return ""
	}
	var parts []string
	i := 0
	for i < len(pages) {
		start := pages[i]
		end := start
		for i+1 < len(pages) && pages[i+1] == end+1 {
			i++
			end = pages[i]
		}
		if start == end {
			parts = append(parts, fmt.Sprintf("%d", start+1))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", start+1, end+1))
		}
		i++
	}
	return strings.Join(parts, ",")
}

func sanitizeSplitFilenameComponent(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	prevSep := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
			prevSep = false
		} else if !prevSep && b.Len() > 0 {
			b.WriteByte('_')
			prevSep = true
		}
		if b.Len() >= 64 {
			break
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "." || out == ".." {
		return ""
	}
	return out
}

func isWindowsReservedFilename(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	switch upper {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) {
		c := upper[3]
		return c >= '1' && c <= '9'
	}
	return false
}

func buildSafeSplitPartFilename(index int, sepVal, outPrefix string, used map[string]int) string {
	safeSep := sanitizeSplitFilenameComponent(sepVal)
	var base string
	switch {
	case safeSep != "" && outPrefix != "":
		base = outPrefix + "_" + safeSep
	case safeSep != "":
		base = safeSep
	case outPrefix != "":
		base = fmt.Sprintf("%s_%03d", outPrefix, index+1)
	default:
		base = fmt.Sprintf("part_%03d", index+1)
	}
	if isWindowsReservedFilename(base) {
		base = "part_" + base
	}
	key := strings.ToLower(base)
	used[key]++
	if used[key] > 1 {
		// The suffixed name may itself be another separator's value (barcodes
		// "INV", "INV", "INV 2"): keep counting until it is unclaimed, or the
		// later part's file silently replaces the earlier one on disk.
		for n := used[key]; ; n++ {
			cand := fmt.Sprintf("%s_%d", base, n)
			if used[strings.ToLower(cand)] == 0 {
				used[strings.ToLower(cand)] = 1
				base = cand
				break
			}
		}
	}
	return base + ".pdf"
}
