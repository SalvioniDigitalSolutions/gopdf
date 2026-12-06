package gopdf

import (
	"bytes"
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
	piiSSNRe = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)

	piiEmailRe = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)

	// Matches common North American & international phone formats while avoiding
	// dates, SSNs, IPs, and 16-digit part/card numbers.
	piiPhoneRe = regexp.MustCompile(
		`(?:\+\d{1,3}[-.\s]?)?\(\d{2,4}\)[-.\s]?\d{3,4}[-.\s]?\d{3,4}\b` +
			`|\+\d{1,3}[-.\s]\d{1,4}(?:[-.\s]\d{2,4}){2,3}\b` +
			`|\b1[-.\s]\d{3}[-.\s]\d{3}[-.\s]\d{4}\b` +
			`|\b\d{3}[-.]\d{3}[-.]\d{4}\b`,
	)

	// Matches standard 15..34-character IBANs (contiguous or grouped by spaces/hyphens).
	piiIBANRe = regexp.MustCompile(`\b[A-Z]{2}\d{2}(?:[ -]?[A-Z0-9]{4}){2}[ -]?[A-Z0-9]{3,4}(?:[ -]?[A-Z0-9]{1,4}){0,5}\b`)

	// Matches valid IPv4 addresses (0..255 per octet) and full/compressed IPv6 addresses.
	piiIPRe = regexp.MustCompile(
		`\b(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b` +
			`|\b(?:[0-9A-Fa-f]{1,4}:){7}[0-9A-Fa-f]{1,4}\b` +
			`|\b(?:[0-9A-Fa-f]{1,4}:){1,6}:[0-9A-Fa-f]{1,4}(?::[0-9A-Fa-f]{1,4}){0,5}\b`,
	)

	// Candidate payment card patterns (13..19 digits: Visa, Mastercard, Amex,
	// Discover, Diners, UnionPay), always filtered through isValidLuhn.
	piiCreditCardCandidateRe = regexp.MustCompile(`\b(?:\d{4}(?:[ -]?\d{4}){2,3}(?:[ -]?\d{1,4})?|\d{4}[ -]?\d{6}[ -]?\d{4,5})\b`)
)

// isValidLuhn checks whether s (ignoring spaces and hyphens) is a 13..19 digit
// payment card number passing the Luhn modulus-10 checksum (and not all zeros).
func isValidLuhn(s string) bool {
	var digits [20]byte
	n := 0
	allZero := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '-' {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
		if n >= len(digits) {
			return false
		}
		d := c - '0'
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
		case "ip", "ipv4":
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
	if len(marks) == 0 && !opts.StripMetadata {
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

// collectPIIRedactAreasFromReport locates top-left PDF point bounding boxes of
// every single-word and multi-word (2..5 words) PII span inside report.Pages[*].Words
// so ConvertSearchable mode can scrub the exact raster pixels underneath.
func collectPIIRedactAreasFromReport(report *ScanConvertReport, opts PIIRedactOptions) []piiPageArea {
	if report == nil || len(report.Pages) == 0 {
		return nil
	}
	cfg := resolvePIIScrubConfigTolerant(opts)
	if len(cfg.patterns) == 0 && !cfg.creditCard {
		return nil
	}
	matchesText := func(s string) bool {
		if s == "" {
			return false
		}
		_, n := scrubPIIString(s, cfg, nil, "[REDACTED]")
		return n > 0
	}
	return collectMatchingWordAreas(report, matchesText)
}

// collectPIIPseudonymAreasFromReport locates top-left PDF point bounding boxes
// of every word / multi-word span matching any original PII string in tokMap.
func collectPIIPseudonymAreasFromReport(report *ScanConvertReport, tokMap map[string]string) []piiPageArea {
	if report == nil || len(report.Pages) == 0 || len(tokMap) == 0 {
		return nil
	}
	originals := make([]string, 0, len(tokMap))
	for _, orig := range tokMap {
		if trimmed := strings.TrimSpace(orig); trimmed != "" {
			originals = append(originals, trimmed)
		}
	}
	if len(originals) == 0 {
		return nil
	}
	matchesText := func(s string) bool {
		for _, orig := range originals {
			if strings.Contains(s, orig) {
				return true
			}
		}
		return false
	}
	return collectMatchingWordAreas(report, matchesText)
}

func collectMatchingWordAreas(report *ScanConvertReport, matches func(string) bool) []piiPageArea {
	const padPt = 1.5
	var out []piiPageArea
	for pIdx, pg := range report.Pages {
		words := pg.Words
		if len(words) == 0 {
			continue
		}
		used := make([]bool, len(words))
		for i, w := range words {
			if w.W <= 0 || w.H <= 0 || !matches(w.Text) {
				continue
			}
			used[i] = true
			x0 := math.Max(0, w.X-padPt)
			y0 := math.Max(0, w.Y-padPt)
			out = append(out, piiPageArea{
				page: pIdx,
				x:    x0,
				y:    y0,
				w:    (w.X + w.W + padPt) - x0,
				h:    (w.Y + w.H + padPt) - y0,
			})
		}
		for start := 0; start < len(words); start++ {
			if used[start] {
				continue
			}
			maxEnd := start + 5
			if maxEnd > len(words) {
				maxEnd = len(words)
			}
			for end := start + 2; end <= maxEnd; end++ {
				// Never span across already-matched single-word PII or unrelated lines.
				last := words[end-1]
				if used[end-1] || math.Abs(last.Y-words[start].Y) > math.Max(words[start].H, last.H)*1.25 {
					break
				}
				parts := make([]string, 0, end-start)
				for k := start; k < end; k++ {
					parts = append(parts, words[k].Text)
				}
				if !matches(strings.Join(parts, " ")) {
					continue
				}
				x0, y0 := words[start].X, words[start].Y
				x1, y1 := x0+words[start].W, y0+words[start].H
				for k := start; k < end; k++ {
					used[k] = true
					w := words[k]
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
				start = end - 1
				break
			}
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

	var buf bytes.Buffer
	if _, err := rw.writeTo(&buf); err != nil {
		return nil, fmt.Errorf("gopdf: writing image-scrubbed PDF: %w", err)
	}
	return buf.Bytes(), nil
}
