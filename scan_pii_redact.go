package gopdf

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"math"
	"regexp"
	"strings"
)

// piiPageArea identifies a top-left PDF point rectangle on 0-based page where
// matched PII ink sits in an underlying scan image XObject (e.g. ConvertSearchable).
type piiPageArea struct {
	page       int
	x, y, w, h float64
}

// PIIRedactOptions configures one-pass permanent PII redaction applied to a
// converted (or existing) PDF document.
type PIIRedactOptions struct {
	// BuiltinTypes selects built-in high-precision PII detectors:
	// "ssn", "credit_card" (Luhn-validated), "email", "phone", "iban", "ip",
	// or "all".
	BuiltinTypes []string
	// Patterns specifies additional Go regular expressions to permanently redact.
	Patterns []string
	// FillColor overrides the redaction overlay bar color (default Black when nil).
	FillColor *Color
	// StripMetadata removes document Info dictionary and XMP metadata streams
	// from the redacted output PDF.
	StripMetadata bool
}

var (
	// High-precision built-in PII regular expressions.
	// Supports ASCII/Unicode dashes (-, ‐, ‑, –, —) and spaces/NBSP (\x{00a0}).
	piiSSNRe = regexp.MustCompile(`\b\d{3}(?:[-‐‑–—]\d{2}[-‐‑–—]|[ \x{00a0}]\d{2}[ \x{00a0}])\d{4}\b`)

	piiEmailRe = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)

	// Matches common North American & international phone formats (including
	// compact E.164, spaced national/international, parenthesized area codes,
	// Unicode dashes, and NBSP) while avoiding dates, SSNs, IPs, and 16-digit
	// part/card numbers.
	piiPhoneRe = regexp.MustCompile(
		`(?:\+\d{1,3}[-‐‑–—. \x{00a0}]?)?\(\d{2,5}\)[-‐‑–—. \x{00a0}]?\d{3,4}[-‐‑–—. \x{00a0}]?\d{3,4}\b` +
			`|\+\d{7,15}\b` +
			`|\+\d{1,3}[-‐‑–—. \x{00a0}](?:\d{1,5}[-‐‑–—. \x{00a0}]\d{5,8}|\d{1,4}(?:[-‐‑–—. \x{00a0}]\d{2,5}){2,4})\b` +
			`|\b1[-‐‑–—. \x{00a0}]\d{3}[-‐‑–—. \x{00a0}]\d{3}[-‐‑–—. \x{00a0}]\d{4}\b` +
			`|\b\d{3}[-‐‑–—. \x{00a0}]\d{3}[-‐‑–—. \x{00a0}]\d{4}\b`,
	)

	// Matches standard 15..34-character IBANs case-insensitively (unspaced or
	// ISO 13616 4-char grouped with spaces/NBSP/ASCII or Unicode dashes) without
	// swallowing following lowercase prose words.
	piiIBANRe = regexp.MustCompile(
		`\b[A-Z]{2}\d{2}(?:[A-Z0-9]{11,30}|(?:[ \x{00a0}-‐‑–—][A-Z0-9]{4}){3,7}(?:[ \x{00a0}-‐‑–—][A-Z0-9]{1,4})?|(?:[ \x{00a0}-‐‑–—][A-Z0-9]{4}){2}[ \x{00a0}-‐‑–—][A-Z0-9]{3,4})\b` +
			`|\b[A-Za-z]{2}\d{2}(?:[A-Za-z0-9]{11,30}|(?:[ \x{00a0}-‐‑–—][A-Za-z0-9]{4}){1,2}(?:[ \x{00a0}-‐‑–—]\d{4}){1,5}(?:[ \x{00a0}-‐‑–—]\d{1,4})?|(?:[ \x{00a0}-‐‑–—][A-Za-z0-9]{4}){2}[ \x{00a0}-‐‑–—]\d{3,4})\b`,
	)

	// Matches valid IPv4 addresses (0..255 per octet) and full/compressed RFC 4291
	// IPv6 addresses (including ::1, 2001:db8::, fe80::, and ::ffff:192.0.2.1).
	piiIPRe = regexp.MustCompile(
		`\b(?:[0-9A-Fa-f]{1,4}:){7}[0-9A-Fa-f]{1,4}\b` +
			`|\b(?:[0-9A-Fa-f]{1,4}:){6}(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b` +
			`|::(?:[0-9A-Fa-f]{1,4}:){0,5}(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b` +
			`|\b(?:[0-9A-Fa-f]{1,4}:){1,5}:(?:[0-9A-Fa-f]{1,4}:){0,4}(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b` +
			`|\b(?:[0-9A-Fa-f]{1,4}:){1,6}:[0-9A-Fa-f]{1,4}(?::[0-9A-Fa-f]{1,4}){0,5}\b` +
			`|::[0-9A-Fa-f]{1,4}(?::[0-9A-Fa-f]{1,4}){0,6}\b` +
			`|\b(?:[0-9A-Fa-f]{1,4}:){1,7}:` +
			`|\b(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b`,
	)

	// Candidate payment card patterns (13..19 digits: Visa, Mastercard, Amex,
	// Discover, Diners, UnionPay), always filtered through isValidLuhn.
	piiCreditCardCandidateRe = regexp.MustCompile(`\b(?:\d{4}(?:[-‐‑–— \x{00a0}]?\d{4}){2,3}(?:[-‐‑–— \x{00a0}]?\d{1,4})?|\d{4}[-‐‑–— \x{00a0}]?\d{6}[-‐‑–— \x{00a0}]?\d{4,5})\b`)
)

// isValidLuhn checks whether s (ignoring spaces, NBSP, and ASCII/Unicode dashes)
// is a 13..19 digit payment card number passing the Luhn modulus-10 checksum
// (and not all zeros).
func isValidLuhn(s string) bool {
	var digits [20]byte
	n := 0
	allZero := true
	for _, r := range s {
		switch r {
		case ' ', '-', '\u00a0', '‐', '‑', '–', '—':
			continue
		}
		if r < '0' || r > '9' {
			return false
		}
		if n >= len(digits) {
			return false
		}
		d := byte(r - '0')
		if d != 0 {
			allZero = false
		}
		digits[n] = d
		n++
	}
	if n < 13 || n > 19 || allZero {
		return false
	}

	sum := 0
	double := false
	for i := n - 1; i >= 0; i-- {
		d := int(digits[i])
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

// extractLuhnCreditCards returns all Luhn-valid credit card substrings in s.
func extractLuhnCreditCards(s string) []string {
	raw := piiCreditCardCandidateRe.FindAllString(s, -1)
	if len(raw) == 0 {
		return nil
	}
	var out []string
	for _, cand := range raw {
		if isValidLuhn(cand) {
			out = append(out, cand)
		}
	}
	return out
}

type piiResolvedConfig struct {
	patterns   []*regexp.Regexp
	creditCard bool
}

func resolvePIIRedactOptions(opts PIIRedactOptions) (piiResolvedConfig, error) {
	var cfg piiResolvedConfig
	enabled := make(map[string]bool)

	addBuiltin := func(kind string) error {
		switch kind {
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
			return fmt.Errorf("gopdf: unknown PII builtin type %q", kind)
		}
		return nil
	}

	for _, raw := range opts.BuiltinTypes {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "" {
			continue
		}
		if err := addBuiltin(k); err != nil {
			return cfg, err
		}
	}

	// Deterministic order for built-in pattern registration.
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
		re, err := regexp.Compile(pat)
		if err != nil {
			return cfg, fmt.Errorf("gopdf: invalid PII redaction pattern %q: %w", pat, err)
		}
		cfg.patterns = append(cfg.patterns, re)
	}

	return cfg, nil
}

// applyPIIRedactionToPDFBytes opens pdfBytes, runs gopdf.Redact against every
// configured built-in PII detector (filtering credit card candidates via Luhn
// validation so non-Luhn 16-digit part numbers are never over-redacted) and any
// custom regular expression Patterns, writes the permanently redacted PDF
// bytes, and returns (outBytes, markCount, err).
func applyPIIRedactionToPDFBytes(pdfBytes []byte, opts PIIRedactOptions) ([]byte, int, error) {
	return applyPIIRedactionToPDFBytesWithAreas(pdfBytes, opts, nil)
}

// applyPIIRedactionToPDFBytesWithAreas behaves like applyPIIRedactionToPDFBytes
// while also passing explicit page areas (used in ConvertSearchable mode to
// forensically scrub raw scan image pixels underneath matched invisible PII
// words so extracting the embedded image XObject cannot recover redacted PII).
func applyPIIRedactionToPDFBytesWithAreas(pdfBytes []byte, opts PIIRedactOptions, extraAreas []piiPageArea) ([]byte, int, error) {
	return applyPIIRedactionToPDFBytesContext(context.Background(), pdfBytes, opts, extraAreas)
}

// applyPIIRedactionToPDFBytesContext is applyPIIRedactionToPDFBytesWithAreas
// stopping page by page once ctx is cancelled.
func applyPIIRedactionToPDFBytesContext(ctx context.Context, pdfBytes []byte, opts PIIRedactOptions, extraAreas []piiPageArea) ([]byte, int, error) {
	if len(pdfBytes) == 0 {
		return nil, 0, fmt.Errorf("gopdf: empty PDF input for PII redaction")
	}
	cfg, err := resolvePIIRedactOptions(opts)
	if err != nil {
		return nil, 0, err
	}

	r, err := NewReader(pdfBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("gopdf: opening PDF for PII redaction: %w", err)
	}
	r.withContext(ctx)

	if len(cfg.patterns) == 0 && !cfg.creditCard && !opts.StripMetadata && len(extraAreas) == 0 {
		out := make([]byte, len(pdfBytes))
		copy(out, pdfBytes)
		return out, 0, nil
	}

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
		// Find Luhn-valid credit card numbers across extracted page text so
		// exact spans (including cards split across kerning runs) are surgically
		// redacted without deleting non-PII text on the same line, while using
		// rd.Match(...) with Luhn filtering as an additional run-level guard.
		validatedCards := make(map[string]bool)
		for p := 0; p < r.NumPages(); p++ {
			txt, err := r.PageText(p)
			if err != nil {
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
		return nil, 0, fmt.Errorf("gopdf: planning PII redaction: %w", err)
	}
	if len(marks) == 0 && !opts.StripMetadata && !pdfHasAttachmentsOrLeakRoutes(r) {
		out := make([]byte, len(pdfBytes))
		copy(out, pdfBytes)
		return out, 0, nil
	}

	var buf bytes.Buffer
	if _, err := rd.WriteTo(&buf); err != nil {
		return nil, 0, fmt.Errorf("gopdf: writing PII-redacted PDF: %w", err)
	}
	return buf.Bytes(), len(marks), nil
}

// pdfHasAttachmentsOrLeakRoutes reports whether r carries embedded attachments,
// associated files (/AF), FileAttachment annotations, or page/image leak routes
// (/Thumb, /PieceInfo, /Alternates, /Metadata) that Redact must strip even when
// zero text/area marks matched on page content.
func pdfHasAttachmentsOrLeakRoutes(r *Reader) bool {
	if r == nil {
		return false
	}
	if len(r.Attachments()) > 0 {
		return true
	}
	if cat := r.Catalog(); cat != nil {
		if _, has := cat["AF"]; has {
			return true
		}
		if names, ok := r.resolve(cat["Names"]).(Dict); ok {
			if _, has := names["EmbeddedFiles"]; has {
				return true
			}
		}
	}
	for page := 0; page < len(r.pages); page++ {
		pd := r.pages[page].dict
		if _, has := pd["AF"]; has {
			return true
		}
		for _, k := range leakRoutesOnPage {
			if _, has := pd[k]; has {
				return true
			}
		}
		if annots, ok := r.resolve(pd["Annots"]).(Array); ok {
			for _, entry := range annots {
				if ad, ok := r.resolve(entry).(Dict); ok && r.resolve(ad["Subtype"]) == Name("FileAttachment") {
					return true
				}
			}
		}
	}
	rw := newRewriter(r)
	if live, err := rw.reachableFromTrailer(); err == nil {
		for num := range live {
			stm, ok := r.resolve(Ref{Num: num}).(*rawStream)
			if !ok || r.resolve(stm.dict["Subtype"]) != Name("Image") {
				continue
			}
			for _, k := range leakRoutesOnImage {
				if _, has := stm.dict[k]; has {
					return true
				}
			}
		}
	}
	return false
}

const maxPIIWordSpan = 12

func wordsCanJoinForPII(prev, cur ConvertedWord) bool {
	maxH := math.Max(prev.H, cur.H)
	if maxH <= 0 {
		return true
	}
	if math.Abs(cur.Y-prev.Y) <= maxH*1.25 {
		return true
	}
	// Allow line-wrapped continuations onto the next adjacent visual line
	// (normal leading gap <= 1.5x line height), without jumping paragraph breaks.
	if cur.Y > prev.Y && cur.Y-(prev.Y+prev.H) <= maxH*1.5 {
		return true
	}
	return false
}

func endsWithHyphenJoin(s string) bool {
	for _, suf := range []string{"-", "‐", "‑", "–", "—"} {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
}

func windowHasTrailingHyphen(words []ConvertedWord, start, end int) bool {
	for k := start; k < end-1; k++ {
		if endsWithHyphenJoin(words[k].Text) {
			return true
		}
	}
	return false
}

func joinConvertedWordsWindow(words []ConvertedWord, start, end int, joinHyphens bool) (string, [][2]int) {
	n := end - start
	ranges := make([][2]int, n)
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			if !joinHyphens || !endsWithHyphenJoin(words[start+i-1].Text) {
				b.WriteByte(' ')
			}
		}
		lo := b.Len()
		b.WriteString(words[start+i].Text)
		hi := b.Len()
		ranges[i] = [2]int{lo, hi}
	}
	return b.String(), ranges
}

func spanCoversFullWindow(spans [][2]int, ranges [][2]int) ([2]int, bool) {
	if len(spans) == 0 || len(ranges) == 0 {
		return [2]int{}, false
	}
	firstEnd := ranges[0][1]
	lastStart := ranges[len(ranges)-1][0]
	for _, sp := range spans {
		if sp[0] < firstEnd && sp[1] > lastStart {
			return sp, true
		}
	}
	return [2]int{}, false
}

// collectPIIRedactAreasFromReport locates top-left PDF point bounding boxes of
// every single-word and multi-word (up to 12 words, longest match first,
// including line-wrapped and hyphenated continuations) PII span inside
// report.Pages[*].Words so ConvertSearchable mode can scrub the exact raster
// pixels underneath.
func collectPIIRedactAreasFromReport(report *ScanConvertReport, opts PIIRedactOptions) []piiPageArea {
	if report == nil || len(report.Pages) == 0 {
		return nil
	}
	cfg := resolvePIIScrubConfigTolerant(opts)
	if len(cfg.patterns) == 0 && !cfg.creditCard {
		return nil
	}
	findSpans := func(s string) [][2]int {
		return findPIISpansInString(s, cfg, nil)
	}
	return collectMatchingWordAreas(report, findSpans, piiWindowPrefilter(cfg, nil))
}

// collectPIIPseudonymAreasFromReport locates top-left PDF point bounding boxes
// of every word / multi-word span matching any original PII string in tokMap.
func collectPIIPseudonymAreasFromReport(report *ScanConvertReport, tokMap map[string]string) []piiPageArea {
	if report == nil || len(report.Pages) == 0 || len(tokMap) == 0 {
		return nil
	}
	originals := make([]string, 0, len(tokMap))
	seen := make(map[string]bool, len(tokMap))
	for _, orig := range tokMap {
		if trimmed := strings.TrimSpace(orig); trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			originals = append(originals, trimmed)
		}
	}
	if len(originals) == 0 {
		return nil
	}
	// Longest original strings first so longer matches win over prefixes.
	for i := 0; i < len(originals); i++ {
		for j := i + 1; j < len(originals); j++ {
			if len(originals[j]) > len(originals[i]) {
				originals[i], originals[j] = originals[j], originals[i]
			}
		}
	}
	findLiterals := func(s string) [][2]int {
		var spans [][2]int
		for _, orig := range originals {
			pos := 0
			for pos < len(s) {
				idx := strings.Index(s[pos:], orig)
				if idx < 0 {
					break
				}
				lo := pos + idx
				hi := lo + len(orig)
				spans = append(spans, [2]int{lo, hi})
				pos = hi
			}
		}
		return spans
	}
	findSpans := func(s string) [][2]int { return findSpansAcrossBreaks(s, findLiterals) }
	// Plain substrings: a shorter window's match is in the longer window.
	may := func(s string) bool { return len(findSpans(s)) > 0 }
	return collectMatchingWordAreas(report, findSpans, may)
}

// collectMatchingWordAreas returns the areas of the words findSpans matches;
// may, when not nil, is a piiWindowPrefilter for findSpans.
func collectMatchingWordAreas(report *ScanConvertReport, findSpans func(string) [][2]int, may func(string) bool) []piiPageArea {
	const padPt = 1.5
	var out []piiPageArea
	for pIdx, pg := range report.Pages {
		words := pg.Words
		if len(words) == 0 {
			continue
		}
		used := make([]bool, len(words))
		for start := 0; start < len(words); start++ {
			if used[start] || words[start].W <= 0 || words[start].H <= 0 {
				continue
			}
			// Determine maximal contiguous/line-wrappable window from start (up to maxPIIWordSpan).
			maxEnd := start + 1
			limit := start + maxPIIWordSpan
			if limit > len(words) {
				limit = len(words)
			}
			for maxEnd < limit {
				if used[maxEnd] || words[maxEnd].W <= 0 || words[maxEnd].H <= 0 {
					break
				}
				if !wordsCanJoinForPII(words[maxEnd-1], words[maxEnd]) {
					break
				}
				maxEnd++
			}

			if piiWindowCannotMatch(words, start, maxEnd, may) {
				continue
			}
			// Search LONGEST matching span first (downward from maxEnd to start+1)
			// so multi-word spans like 6-7 word grouped IBANs are never truncated.
			matchedEnd := -1
			for end := maxEnd; end >= start+1; end-- {
				if _, _, ok := matchPIIWordWindow(words, start, end, findSpans); ok {
					matchedEnd = end
					break
				}
			}
			if matchedEnd < 0 {
				continue
			}

			// Emit one tight bounding box per visual line segment covered by
			// words[start:matchedEnd] so line-wrapped PII never blacks out
			// unrelated text on either line.
			segStart := start
			for k := start; k < matchedEnd; k++ {
				used[k] = true
				isLast := k == matchedEnd-1
				lineBreak := !isLast && math.Abs(words[k+1].Y-words[segStart].Y) > math.Max(words[segStart].H, words[k+1].H)*1.25
				if isLast || lineBreak {
					x0, y0 := words[segStart].X, words[segStart].Y
					x1, y1 := x0+words[segStart].W, y0+words[segStart].H
					for m := segStart + 1; m <= k; m++ {
						w := words[m]
						if w.X < x0 {
							x0 = w.X
						}
						if w.Y < y0 {
							y0 = w.Y
						}
						if w.X+w.W > x1 {
							x1 = w.X + w.W
						}
						if w.Y+w.H > y1 {
							y1 = w.Y + w.H
						}
					}
					px0 := math.Max(0, x0-padPt)
					py0 := math.Max(0, y0-padPt)
					out = append(out, piiPageArea{
						page: pIdx,
						x:    px0,
						y:    py0,
						w:    (x1 + padPt) - px0,
						h:    (y1 + padPt) - py0,
					})
					segStart = k + 1
				}
			}
			start = matchedEnd - 1
		}
	}
	return out
}

// scrubSearchablePDFImageAreas rewrites only the underlying scan image XObjects
// overlapping areas with fill (preserving page content streams and newly
// pseudonymized invisible text runs verbatim) so ConvertSearchable +
// PseudonymizePII leaves zero original PII pixels in embedded raster streams.
func scrubSearchablePDFImageAreas(pdfBytes []byte, areas []piiPageArea, fill Color) ([]byte, error) {
	if len(pdfBytes) == 0 || len(areas) == 0 {
		return pdfBytes, nil
	}
	r, err := NewReader(pdfBytes)
	if err != nil {
		return nil, fmt.Errorf("gopdf: opening PDF for image area scrub: %w", err)
	}
	byPage := make(map[int][]rect)
	for _, a := range areas {
		if a.page >= 0 && a.page < r.NumPages() && a.w > 0 && a.h > 0 {
			byPage[a.page] = append(byPage[a.page], rect{a.x, a.y, a.x + a.w, a.y + a.h})
		}
	}
	if len(byPage) == 0 {
		return pdfBytes, nil
	}

	byImage := make(map[Ref][]rect)
	for pIdx, pAreas := range byPage {
		imgs, ierr := r.PageImages(pIdx)
		if ierr != nil {
			continue
		}
		for _, img := range imgs {
			drawn, hits := areasOver(img, pAreas)
			for _, a := range hits {
				byImage[img.ref] = append(byImage[img.ref], imageRegion(a, drawn))
			}
		}
	}
	if len(byImage) == 0 {
		return pdfBytes, nil
	}

	rw := newRewriter(r)
	masks := make(map[int]*image.Gray)
	for ref, regions := range byImage {
		stm, ok := r.resolve(ref).(*rawStream)
		if !ok {
			continue
		}
		img := r.describeImage(stm, ref)
		m, derr := img.Decode()
		if derr != nil || img.Width <= 0 || img.Height <= 0 {
			rw.replace[ref.Num] = blankImage(stm, r)
			continue
		}
		if img.IsStencilMask() {
			rw.replace[ref.Num] = encodeStencilStream(m, regions)
			continue
		}
		if maskRef, isRef := stm.dict["SMask"].(Ref); isRef {
			if masked, ok := m.(*image.NRGBA); ok {
				if _, isStm := r.resolve(maskRef).(*rawStream); isStm {
					pic, alpha := scrubMasked(masked, regions, fill)
					if prev, shared := masks[maskRef.Num]; shared {
						if prev.Rect != alpha.Rect {
							rw.replace[ref.Num] = encodeRGBStream(flattenOnWhite(pic, alpha), stm, r)
							continue
						}
						for i, v := range prev.Pix {
							if v > alpha.Pix[i] {
								alpha.Pix[i] = v
							}
						}
					}
					masks[maskRef.Num] = alpha
					outStm := encodeRGBStream(pic, stm, r)
					outStm.dict["SMask"] = maskRef
					rw.replace[ref.Num] = outStm
					rw.replace[maskRef.Num] = encodeGrayStream(alpha)
					continue
				}
			}
		}
		scrubbed := scrubRegions(m, regions, fill)
		rw.replace[ref.Num] = encodeRGBStream(scrubbed, stm, r)
	}
	if err := stripLeakRoutesInGraph(rw); err != nil {
		return nil, fmt.Errorf("gopdf: stripping leak routes during image area scrub: %w", err)
	}

	var buf bytes.Buffer
	if _, err := rw.writeTo(&buf); err != nil {
		return nil, fmt.Errorf("gopdf: writing image-scrubbed PDF: %w", err)
	}
	return buf.Bytes(), nil
}
