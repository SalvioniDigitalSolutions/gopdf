package gopdf

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// Extended PDF/A (ISO 19005-1 PDF/A-1b and ISO 19005-4 PDF/A-4 / 4f / 4e) and
// PDF/UA-2 (ISO 14289-2:2024) conformance constants, XMP identification
// generators, and compliance checkers.

const (
	// PDFA1b is ISO 19005-1 Level B conformance (based on PDF 1.4; forbids
	// transparency, object/cross-reference streams, embedded files, LZW, and
	// JPEG2000).
	PDFA1b PDFAConformance = "1B"

	// PDFA4 is ISO 19005-4:2020 base conformance (based on PDF 2.0; emits
	// pdfaid:part=4 and pdfaid:rev=2020 with NO pdfaid:conformance letter).
	PDFA4 PDFAConformance = "4"

	// PDFA4f is ISO 19005-4:2020 conformance allowing arbitrary embedded
	// associated files (/AF), identified by pdfaid:part=4,
	// pdfaid:conformance=F, and pdfaid:rev=2020.
	PDFA4f PDFAConformance = "4F"

	// PDFA4e is ISO 19005-4:2020 engineering conformance allowing 3D/RichMedia
	// annotations and arbitrary associated files (/AF), identified by
	// pdfaid:part=4, pdfaid:conformance=E, and pdfaid:rev=2020.
	PDFA4e PDFAConformance = "4E"
)

// pdfaExtendedPartConfRev resolves any PDFAConformance level (1B, 2B, 2U, 3B,
// 3U, 4, 4F, 4E) into its XMP pdfaid:part, pdfaid:conformance (empty for plain
// PDF/A-4), pdfaid:rev ("2020" for PDF/A-4*, empty for parts 1-3), and minimum
// required PDF header version ("1.4", "1.7", or "2.0").
func pdfaExtendedPartConfRev(level PDFAConformance) (part, conf, rev, minPDFVer string) {
	s := strings.ToUpper(strings.TrimSpace(string(level)))
	if s == "" {
		return "", "", "", ""
	}
	// Accept optional "PDF/A-" or "PDFA-" prefixes gracefully.
	s = strings.TrimPrefix(s, "PDF/A-")
	s = strings.TrimPrefix(s, "PDFA-")
	s = strings.TrimPrefix(s, "PDFA")

	switch s {
	case "1", "1B":
		return "1", "B", "", "1.4"
	case "1A":
		return "1", "A", "", "1.4"
	case "2", "2B":
		return "2", "B", "", "1.4"
	case "2U":
		return "2", "U", "", "1.4"
	case "2A":
		return "2", "A", "", "1.4"
	case "3", "3B":
		return "3", "B", "", "1.7"
	case "3U":
		return "3", "U", "", "1.7"
	case "3A":
		return "3", "A", "", "1.7"
	case "4":
		return "4", "", "2020", "2.0"
	case "4F":
		return "4", "F", "2020", "2.0"
	case "4E":
		return "4", "E", "2020", "2.0"
	default:
		p, c := pdfaPartConformance(level)
		if p == "4" {
			if c == "F" || c == "E" {
				return "4", c, "2020", "2.0"
			}
			return "4", "", "2020", "2.0"
		}
		if p == "3" {
			return p, c, "", "1.7"
		}
		if p != "" {
			return p, c, "", "1.4"
		}
		return "", "", "", ""
	}
}

// pdfaExtendedXMP returns the XMP pdfaid identification elements for level.
// For PDF/A-4* (ISO 19005-4:2020), it emits pdfaid:rev=2020 and omits
// pdfaid:conformance entirely for plain PDFA4 (while emitting F or E for
// PDFA4f / PDFA4e).
func pdfaExtendedXMP(level PDFAConformance) string {
	part, conf, rev, _ := pdfaExtendedPartConfRev(level)
	if part == "" {
		return ""
	}
	const ns = `xmlns:pdfaid="http://www.aiim.org/pdfa/ns/id/"`
	var b strings.Builder
	fmt.Fprintf(&b, "   <pdfaid:part %s>%s</pdfaid:part>\n", ns, part)
	if rev != "" {
		fmt.Fprintf(&b, "   <pdfaid:rev %s>%s</pdfaid:rev>\n", ns, rev)
	}
	if conf != "" {
		fmt.Fprintf(&b, "   <pdfaid:conformance %s>%s</pdfaid:conformance>\n", ns, conf)
	}
	return b.String()
}

// pdfua2XMP returns the XMP pdfuaid identification elements for PDF/UA-2
// (ISO 14289-2:2024): pdfuaid:part=2 and pdfuaid:rev=2024.
func pdfua2XMP() string {
	const ns = `xmlns:pdfuaid="http://www.aiim.org/pdfua/ns/id/"`
	return fmt.Sprintf(
		"   <pdfuaid:part %s>2</pdfuaid:part>\n"+
			"   <pdfuaid:rev %s>2024</pdfuaid:rev>\n",
		ns, ns,
	)
}

// pdfEffectiveVersion parses the document's PDF version from the file header
// ("%PDF-X.Y" within the first 1024 bytes) and honors a higher Catalog /Version
// name entry when present (ISO 32000-1 §7.5.2 & §7.7.2).
func pdfEffectiveVersion(r *Reader) (major, minor int, raw string, ok bool) {
	if r == nil || len(r.data) == 0 {
		return 0, 0, "", false
	}
	hdr := head(r.data, 1024)
	idx := bytes.Index(hdr, []byte("%PDF-"))
	if idx >= 0 {
		rest := hdr[idx+5:]
		end := 0
		for end < len(rest) && (rest[end] >= '0' && rest[end] <= '9' || rest[end] == '.') {
			end++
		}
		if maj, min, parsed := parsePDFVersionString(string(rest[:end])); parsed {
			major, minor, raw, ok = maj, min, fmt.Sprintf("%d.%d", maj, min), true
		}
	}
	if cat := r.Catalog(); cat != nil {
		if verName, isName := r.resolve(cat["Version"]).(Name); isName {
			if maj, min, parsed := parsePDFVersionString(string(verName)); parsed {
				if !ok || maj > major || (maj == major && min > minor) {
					major, minor, raw, ok = maj, min, fmt.Sprintf("%d.%d", maj, min), true
				}
			}
		}
	}
	return major, minor, raw, ok
}

func parsePDFVersionString(s string) (major, minor int, ok bool) {
	s = strings.TrimSpace(s)
	dot := strings.IndexByte(s, '.')
	if dot <= 0 || dot >= len(s)-1 {
		return 0, 0, false
	}
	maj, err1 := strconv.Atoi(s[:dot])
	min, err2 := strconv.Atoi(s[dot+1:])
	if err1 != nil || err2 != nil || maj < 1 || min < 0 {
		return 0, 0, false
	}
	return maj, min, true
}

// checkPDFAExtended validates r against the requested archival conformance
// level, supporting PDF/A-1b, PDF/A-2b/2u, PDF/A-3b/3u, and PDF/A-4 / 4f / 4e.
//
// In addition to core archival rules (no encryption, XMP identification,
// OutputIntents, no external actions/JavaScript, embedded fonts), it enforces:
//   - PDF/A-1b: PDF <= 1.4 header, no cross-reference or object streams
//     (/XRef, /ObjStm), no transparency (/SMask other than /None, /CA or /ca < 1,
//     non-Normal /BM, /Group /S /Transparency), no embedded files, no LZW/JPX.
//   - PDF/A-4 / 4f / 4e: PDF 2.0 header, pdfaid:part=4, pdfaid:rev=2020,
//     exact pdfaid:conformance (absent for PDFA4, "F" for PDFA4f, "E" for
//     PDFA4e), mandatory ToUnicode mappings for all fonts, /AF rules (arbitrary
//     non-PDF embedded files rejected for plain PDFA4; /AFRelationship, /EF
//     stream, and MIME /Subtype validated for /AF entries), and 3D/RichMedia
//     annotations restricted to PDFA4e.
func checkPDFAExtended(r *Reader, level PDFAConformance) []PDFAIssue {
	var out []PDFAIssue
	add := func(page int, rule, detail string) {
		out = append(out, PDFAIssue{Rule: rule, Detail: detail, Page: page})
	}
	if r == nil {
		add(-1, "PDF reader must not be nil", "reader is nil")
		return out
	}

	wantPart, wantConf, wantRev, _ := pdfaExtendedPartConfRev(level)
	if wantPart == "" {
		return r.CheckPDFA(level)
	}
	// Parts 2 and 3 align directly with the existing checker.
	if wantPart == "2" || wantPart == "3" {
		return r.CheckPDFA(level)
	}

	requireToUnicode := wantPart == "4" || wantConf == "U"

	if r.IsEncrypted() {
		add(-1, "the file must not be encrypted", "it is")
	}

	// 1. PDF version checks.
	maj, min, verStr, verOK := pdfEffectiveVersion(r)
	switch wantPart {
	case "1":
		if !verOK {
			add(-1, "PDF/A-1 requires a valid PDF 1.4 header", "could not parse %PDF version header")
		} else if maj > 1 || (maj == 1 && min > 4) {
			add(-1, "PDF/A-1 requires PDF version 1.4 or lower",
				fmt.Sprintf("document version is %s, maximum allowed is 1.4", verStr))
		}
	case "4":
		if !verOK {
			add(-1, "PDF/A-4 requires PDF 2.0", "could not parse %PDF version header")
		} else if maj < 2 {
			add(-1, "PDF/A-4 requires PDF 2.0",
				fmt.Sprintf("document version is %s, want 2.0", verStr))
		}
	}

	// 2. XMP metadata identification (pdfaid:part, pdfaid:rev, pdfaid:conformance).
	x := r.XMP()
	if len(x.Raw) == 0 {
		add(-1, "the file must carry an XMP metadata packet", "there is none")
	} else {
		xStr := string(x.Raw)
		if !strings.Contains(xStr, "pdfaid") {
			add(-1, "the metadata must identify the conformance level",
				"the packet has no pdfaid identification")
		} else {
			gotPart := xmpElementOrAttr(xStr, "pdfaid:part")
			if gotPart != wantPart {
				add(-1, "the metadata must identify the requested PDF/A part",
					fmt.Sprintf("pdfaid:part is %q, want %q", gotPart, wantPart))
			}
			gotConf := strings.ToUpper(strings.TrimSpace(xmpElementOrAttr(xStr, "pdfaid:conformance")))
			if wantPart == "4" {
				gotRev := strings.TrimSpace(xmpElementOrAttr(xStr, "pdfaid:rev"))
				if gotRev != wantRev {
					add(-1, "PDF/A-4 metadata must declare pdfaid:rev=2020",
						fmt.Sprintf("pdfaid:rev is %q, want %q", gotRev, wantRev))
				}
				if wantConf == "" {
					if gotConf != "" {
						add(-1, "plain PDF/A-4 must not declare pdfaid:conformance",
							fmt.Sprintf("unexpected pdfaid:conformance %q", gotConf))
					}
				} else if gotConf != wantConf {
					add(-1, "the metadata must identify the requested PDF/A conformance",
						fmt.Sprintf("pdfaid:conformance is %q, want %q", gotConf, wantConf))
				}
			} else if wantConf != "" && gotConf != wantConf {
				add(-1, "the metadata must identify the requested PDF/A conformance",
					fmt.Sprintf("pdfaid:conformance is %q, want %q", gotConf, wantConf))
			}
		}
	}

	// 3. OutputIntents (including embedded ICC /DestOutputProfile).
	checkOutputIntentsProfile(r, add)

	// 4. Prohibited actions / scripts across Catalog, Pages, and Annotations.
	checkPDFAActions(r, add)
	checkPDFAAnnotationFlags(r, add)

	// 5. Font embedding and (for PDF/A-4*) ToUnicode checks across every page
	// and Form XObject.
	checkPageFontsExtended(r, requireToUnicode, add)

	// 6. Part-specific rules.
	switch wantPart {
	case "1":
		checkPDFA1Rules(r, add)
	case "4":
		checkPDFA4Rules(r, wantConf, add)
	}

	return out
}

// checkPDFAActions inspects Catalog /OpenAction, Catalog /Names /JavaScript,
// Catalog /AA, Page /AA, and Annotation /A & /AA (including /Next chains) for
// disallowed PDF/A actions (/JavaScript, /Launch, /Sound, /Movie, plus /URI on
// OpenAction).
func checkPDFAActions(r *Reader, add func(page int, rule, detail string)) {
	cat := r.Catalog()
	var inspectAction func(page int, v any, where string, forbidURI bool, seen map[int]bool, depth int)
	inspectAction = func(page int, v any, where string, forbidURI bool, seen map[int]bool, depth int) {
		if depth > 16 || v == nil {
			return
		}
		if ref, isRef := v.(Ref); isRef {
			if seen[ref.Num] {
				return
			}
			seen[ref.Num] = true
		}
		switch t := r.resolve(v).(type) {
		case Array:
			for _, elem := range t {
				inspectAction(page, elem, where, forbidURI, seen, depth+1)
			}
		case Dict:
			if s, ok := r.resolve(t["S"]).(Name); ok {
				switch s {
				case Name("Launch"), Name("JavaScript"), Name("Sound"), Name("Movie"):
					if where == "OpenAction" {
						add(page, "the file must not act on being opened", fmt.Sprint(s))
					} else {
						add(page, "the file must not contain disallowed actions",
							fmt.Sprintf("%s invokes disallowed /%s action", where, s))
					}
				case Name("URI"):
					if forbidURI {
						add(page, "the file must not act on being opened", fmt.Sprint(s))
					}
				}
			}
			if next, has := t["Next"]; has && next != nil {
				inspectAction(page, next, where, forbidURI, seen, depth+1)
			}
		}
	}
	inspectAA := func(page int, aaRaw any, where string) {
		aa, ok := r.resolve(aaRaw).(Dict)
		if !ok {
			return
		}
		for _, k := range sortedKeys(aa) {
			inspectAction(page, aa[k], fmt.Sprintf("%s /AA /%s", where, k), false, make(map[int]bool), 0)
		}
	}

	if cat["OpenAction"] != nil {
		inspectAction(-1, cat["OpenAction"], "OpenAction", true, make(map[int]bool), 0)
	}
	if names, ok := r.resolve(cat["Names"]).(Dict); ok {
		if names["JavaScript"] != nil {
			add(-1, "the file must not carry scripts", "it has a JavaScript tree")
		}
	}
	if cat["AA"] != nil {
		inspectAA(-1, cat["AA"], "catalog")
	}

	for page := 0; page < len(r.pages); page++ {
		pd := r.pages[page].dict
		if pd["AA"] != nil {
			inspectAA(page, pd["AA"], fmt.Sprintf("page %d", page+1))
		}
		if annots, ok := r.resolve(pd["Annots"]).(Array); ok {
			for idx, aRaw := range annots {
				ad, ok := r.resolve(aRaw).(Dict)
				if !ok {
					continue
				}
				if ad["A"] != nil {
					inspectAction(page, ad["A"], fmt.Sprintf("annotation %d /A", idx), false, make(map[int]bool), 0)
				}
				if ad["AA"] != nil {
					inspectAA(page, ad["AA"], fmt.Sprintf("annotation %d", idx))
				}
			}
		}
	}
}

// checkPDFAAnnotationFlags enforces ISO 19005-1 §6.5.3 / ISO 19005-2/3/4
// §6.3.2: every annotation (other than /Popup) carries an /F entry whose
// Print flag is set and whose Invisible, Hidden and NoView flags are clear.
func checkPDFAAnnotationFlags(r *Reader, add func(page int, rule, detail string)) {
	const (
		flagInvisible = 1
		flagHidden    = 2
		flagPrint     = 4
		flagNoView    = 32
	)
	for page := 0; page < len(r.pages); page++ {
		annots, ok := r.resolve(r.pages[page].dict["Annots"]).(Array)
		if !ok {
			continue
		}
		for idx, aRaw := range annots {
			ad, ok := r.resolve(aRaw).(Dict)
			if !ok {
				continue
			}
			sub, _ := r.resolve(ad["Subtype"]).(Name)
			if sub == Name("Popup") {
				continue
			}
			f, ok := toInt(r.resolve(ad["F"]))
			if !ok {
				add(page, "every annotation must carry the /F key",
					fmt.Sprintf("annotation %d (/%s) has no /F flags", idx, sub))
				continue
			}
			if f&flagPrint == 0 || f&(flagInvisible|flagHidden|flagNoView) != 0 {
				add(page, "every annotation must be printable and visible",
					fmt.Sprintf("annotation %d (/%s) has /F %d", idx, sub, f))
			}
		}
	}
}

func checkPageFontsExtended(r *Reader, requireToUnicode bool, add func(page int, rule, detail string)) {
	seen := make(map[string]bool)
	var checkRes func(page int, resObj any, formSeen map[int]bool, streamSeen map[*rawStream]bool, depth int)
	checkRes = func(page int, resObj any, formSeen map[int]bool, streamSeen map[*rawStream]bool, depth int) {
		if depth > 16 {
			return
		}
		res, ok := r.resolve(resObj).(Dict)
		if !ok {
			return
		}
		if fonts, ok := r.resolve(res["Font"]).(Dict); ok {
			for _, name := range sortedKeys(fonts) {
				entry := fonts[name]
				d, ok := r.resolve(entry).(Dict)
				if !ok {
					continue
				}
				base := baseFontName(r, d)
				var key string
				if ref, isRef := entry.(Ref); isRef {
					key = fmt.Sprintf("%d\x00ref:%d", page, ref.Num)
				} else {
					key = fmt.Sprintf("%d\x00%d\x00%s\x00%s", page, depth, name, base)
				}
				if seen[key] {
					continue
				}
				seen[key] = true
				if !fontIsEmbedded(r, d) {
					add(page, "every font must be embedded",
						fmt.Sprintf("/%s is %s, which the file does not carry", name, base))
				}
				if requireToUnicode && !fontHasToUnicode(r, d) {
					add(page, "every font must map its glyphs to characters",
						fmt.Sprintf("/%s has no ToUnicode map", name))
				}
			}
		}
		if xobjs, ok := r.resolve(res["XObject"]).(Dict); ok {
			for _, xk := range sortedKeys(xobjs) {
				entry := xobjs[xk]
				if ref, isRef := entry.(Ref); isRef {
					if formSeen[ref.Num] {
						continue
					}
					formSeen[ref.Num] = true
				}
				stm, ok := r.resolve(entry).(*rawStream)
				if !ok || stm == nil || streamSeen[stm] || r.resolve(stm.dict["Subtype"]) != Name("Form") {
					continue
				}
				streamSeen[stm] = true
				if stm.dict["Resources"] != nil {
					checkRes(page, stm.dict["Resources"], formSeen, streamSeen, depth+1)
				}
			}
		}
	}

	for page := 0; page < len(r.pages); page++ {
		checkRes(page, r.InheritedPageValue(page, "Resources"), make(map[int]bool), make(map[*rawStream]bool), 0)
	}
}

// checkPDFA1Rules enforces ISO 19005-1 (PDF/A-1) prohibitions:
//   - no cross-reference streams (/XRef) or object streams (/ObjStm)
//   - no transparency (SMask != /None, CA < 1, ca < 1, non-Normal/Compatible BM,
//     or /Group << /S /Transparency >>)
//   - no embedded file streams (/Names /EmbeddedFiles or /AF)
//   - no LZWDecode or JPXDecode stream filters
func checkPDFA1Rules(r *Reader, add func(page int, rule, detail string)) {
	// Cross-reference streams and object streams are PDF 1.5 features forbidden in PDF/A-1.
	if r.xrefIsStream {
		add(-1, "PDF/A-1 forbids cross-reference streams", "file uses a PDF 1.5+ /XRef stream")
	}
	hasObjStm := false
	for _, e := range r.xref {
		if e.inObjStm {
			hasObjStm = true
			break
		}
	}
	if !hasObjStm {
		for _, ref := range r.Objects() {
			if stm, ok := r.Object(ref).(*Stream); ok {
				if r.resolve(stm.Dict["Type"]) == Name("ObjStm") {
					hasObjStm = true
					break
				}
			}
		}
	}
	if hasObjStm {
		add(-1, "PDF/A-1 forbids object streams (/ObjStm)", "document stores objects inside an /ObjStm")
	}

	// Embedded files are forbidden in PDF/A-1.
	cat := r.Catalog()
	if cat["AF"] != nil {
		add(-1, "PDF/A-1 forbids embedded associated files (/AF)", "catalog declares /AF")
	}
	if names, ok := r.resolve(cat["Names"]).(Dict); ok {
		if names["EmbeddedFiles"] != nil {
			add(-1, "PDF/A-1 forbids embedded files", "catalog /Names declares /EmbeddedFiles")
		}
	}

	// Transparency and forbidden filters across pages and resources.
	reported := make(map[string]bool)
	reportOnce := func(page int, key, rule, detail string) {
		k := fmt.Sprintf("%d:%s", page, key)
		if reported[k] {
			return
		}
		reported[k] = true
		add(page, rule, detail)
	}

	checkTransparencyGroup := func(page int, grpRaw any, ctxLabel string) {
		grp, ok := r.resolve(grpRaw).(Dict)
		if !ok {
			return
		}
		if r.resolve(grp["S"]) == Name("Transparency") {
			reportOnce(page, "group:"+ctxLabel,
				"PDF/A-1 forbids transparency",
				fmt.Sprintf("%s declares a /Transparency group", ctxLabel))
		}
	}

	var checkRes func(page int, resObj any, seenObjs map[int]bool, depth int)
	checkRes = func(page int, resObj any, seenObjs map[int]bool, depth int) {
		if depth > 16 {
			return
		}
		res, ok := r.resolve(resObj).(Dict)
		if !ok {
			return
		}
		// ExtGState: check /CA, /ca, /SMask, /BM.
		if gsDict, ok := r.resolve(res["ExtGState"]).(Dict); ok {
			for _, k := range sortedKeys(gsDict) {
				gs, ok := r.resolve(gsDict[k]).(Dict)
				if !ok {
					continue
				}
				if ca, ok := toFloat(r.resolve(gs["CA"])); ok && ca < 0.999999 {
					reportOnce(page, fmt.Sprintf("CA:%s", k),
						"PDF/A-1 forbids transparency",
						fmt.Sprintf("ExtGState /%s sets stroking opacity /CA = %s (< 1)", k, fl(ca)))
				}
				if ca, ok := toFloat(r.resolve(gs["ca"])); ok && ca < 0.999999 {
					reportOnce(page, fmt.Sprintf("ca:%s", k),
						"PDF/A-1 forbids transparency",
						fmt.Sprintf("ExtGState /%s sets non-stroking opacity /ca = %s (< 1)", k, fl(ca)))
				}
				if sm, exists := gs["SMask"]; exists && sm != nil {
					rv := r.resolve(sm)
					if rv != nil && rv != Name("None") {
						reportOnce(page, fmt.Sprintf("gsSMask:%s", k),
							"PDF/A-1 forbids transparency",
							fmt.Sprintf("ExtGState /%s declares a soft mask /SMask", k))
					}
				}
				if bm, exists := gs["BM"]; exists && bm != nil {
					rv := r.resolve(bm)
					if name, isName := rv.(Name); isName && name != "Normal" && name != "Compatible" {
						reportOnce(page, fmt.Sprintf("BM:%s", k),
							"PDF/A-1 forbids transparency",
							fmt.Sprintf("ExtGState /%s uses blend mode /%s", k, name))
					} else if arr, isArr := rv.(Array); isArr {
						for _, e := range arr {
							if name, isName := r.resolve(e).(Name); isName && name != "Normal" && name != "Compatible" {
								reportOnce(page, fmt.Sprintf("BM:%s", k),
									"PDF/A-1 forbids transparency",
									fmt.Sprintf("ExtGState /%s uses blend mode /%s", k, name))
								break
							}
						}
					}
				}
			}
		}

		// XObjects: check Image /SMask, /SMaskInData, forbidden filters, Form /Group.
		if xobjs, ok := r.resolve(res["XObject"]).(Dict); ok {
			for _, xk := range sortedKeys(xobjs) {
				entry := xobjs[xk]
				if ref, isRef := entry.(Ref); isRef {
					if seenObjs[ref.Num] {
						continue
					}
					seenObjs[ref.Num] = true
				}
				stm, ok := r.resolve(entry).(*rawStream)
				if !ok {
					continue
				}
				if filters, _, err := r.filterChain(stm.dict); err == nil {
					for _, f := range filters {
						if f == "LZWDecode" || f == "LZW" {
							reportOnce(page, fmt.Sprintf("lzw:%s", xk),
								"PDF/A-1 forbids LZWDecode filter",
								fmt.Sprintf("XObject /%s uses /LZWDecode", xk))
						}
						if f == "JPXDecode" {
							reportOnce(page, fmt.Sprintf("jpx:%s", xk),
								"PDF/A-1 forbids JPXDecode (JPEG 2000) filter",
								fmt.Sprintf("XObject /%s uses /JPXDecode", xk))
						}
					}
				}
				sub := r.resolve(stm.dict["Subtype"])
				switch sub {
				case Name("Image"):
					if sm, exists := stm.dict["SMask"]; exists && r.resolve(sm) != nil {
						reportOnce(page, fmt.Sprintf("imgSMask:%s", xk),
							"PDF/A-1 forbids transparency",
							fmt.Sprintf("Image XObject /%s carries a soft mask /SMask", xk))
					}
					if smd, ok := toInt(r.resolve(stm.dict["SMaskInData"])); ok && smd != 0 {
						reportOnce(page, fmt.Sprintf("imgSMaskInData:%s", xk),
							"PDF/A-1 forbids transparency",
							fmt.Sprintf("Image XObject /%s sets /SMaskInData %d", xk, smd))
					}
				case Name("Form"):
					if grp, exists := stm.dict["Group"]; exists {
						checkTransparencyGroup(page, grp, fmt.Sprintf("Form XObject /%s", xk))
					}
					if stm.dict["Resources"] != nil {
						checkRes(page, stm.dict["Resources"], seenObjs, depth+1)
					}
				}
			}
		}
	}

	for page := 0; page < len(r.pages); page++ {
		pd := r.pages[page].dict
		if grp, exists := pd["Group"]; exists {
			checkTransparencyGroup(page, grp, fmt.Sprintf("page %d", page+1))
		}
		if pd["AF"] != nil {
			add(page, "PDF/A-1 forbids embedded associated files (/AF)", "page declares /AF")
		}
		seenObjs := make(map[int]bool)
		checkRes(page, r.InheritedPageValue(page, "Resources"), seenObjs, 0)

		// Annotation opacity and appearance streams are page content too
		// (ISO 19005-1 §6.4, §6.5.3).
		annots, _ := r.resolve(pd["Annots"]).(Array)
		for idx, aRaw := range annots {
			ad, ok := r.resolve(aRaw).(Dict)
			if !ok {
				continue
			}
			if ca, ok := toFloat(r.resolve(ad["CA"])); ok && ca < 0.999999 {
				reportOnce(page, fmt.Sprintf("annotCA:%d", idx),
					"PDF/A-1 forbids transparency",
					fmt.Sprintf("annotation %d sets /CA = %s (< 1)", idx, fl(ca)))
			}
			ap, ok := r.resolve(ad["AP"]).(Dict)
			if !ok {
				continue
			}
			for _, apKey := range sortedKeys(ap) {
				var streams []any
				switch v := r.resolve(ap[apKey]).(type) {
				case *rawStream:
					streams = append(streams, ap[apKey])
				case Dict:
					for _, sk := range sortedKeys(v) {
						streams = append(streams, v[sk])
					}
				}
				for _, sRaw := range streams {
					if ref, isRef := sRaw.(Ref); isRef {
						if seenObjs[ref.Num] {
							continue
						}
						seenObjs[ref.Num] = true
					}
					stm, ok := r.resolve(sRaw).(*rawStream)
					if !ok || stm == nil {
						continue
					}
					label := fmt.Sprintf("annotation %d appearance /%s", idx, apKey)
					if grp, exists := stm.dict["Group"]; exists {
						checkTransparencyGroup(page, grp, label)
					}
					if stm.dict["Resources"] != nil {
						checkRes(page, stm.dict["Resources"], seenObjs, 1)
					}
				}
			}
		}
	}
}

// checkPDFA4Rules enforces ISO 19005-4 (PDF/A-4 / 4f / 4e) rules:
//   - Plain PDF/A-4 (wantConf == "") forbids arbitrary non-PDF embedded files
//     in /AF and /Names /EmbeddedFiles (use PDF/A-4f for arbitrary attachments).
//   - PDF/A-4f and PDF/A-4e allow arbitrary associated files, validating that
//     every /AF Filespec declares /AFRelationship, /EF stream, and MIME /Subtype.
//   - 3D and RichMedia annotations are allowed only in PDF/A-4e (engineering).
func checkPDFA4Rules(r *Reader, wantConf string, add func(page int, rule, detail string)) {
	allowArbitraryFiles := wantConf == "F" || wantConf == "E"
	allowEngineeringAnnots := wantConf == "E"

	validateFilespec := func(page int, label string, spec Dict, requireAFRel bool) {
		if requireAFRel {
			rel, ok := r.resolve(spec["AFRelationship"]).(Name)
			if !ok || strings.TrimSpace(string(rel)) == "" {
				add(page, "every PDF/A-4 associated file must declare /AFRelationship",
					fmt.Sprintf("%s has no /AFRelationship", label))
			}
		}
		ef, ok := r.resolve(spec["EF"]).(Dict)
		if !ok || len(ef) == 0 {
			add(page, "every PDF/A-4 associated file must embed a file stream",
				fmt.Sprintf("%s has no /EF dictionary", label))
			return
		}
		foundStream := false
		seenStreams := make(map[*rawStream]bool)
		for _, k := range sortedKeys(ef) {
			stm, ok := r.resolve(ef[k]).(*rawStream)
			if !ok || stm == nil {
				continue
			}
			foundStream = true
			if seenStreams[stm] {
				continue
			}
			seenStreams[stm] = true
			sub, ok := r.resolve(stm.dict["Subtype"]).(Name)
			mime := ""
			if ok {
				mime = strings.TrimSpace(unescapeName(string(sub)))
			}
			if mime == "" {
				add(page, "every PDF/A-4 embedded file must declare a MIME /Subtype",
					fmt.Sprintf("%s /EF /%s has no /Subtype", label, k))
				continue
			}
			if !allowArbitraryFiles && !strings.EqualFold(mime, "application/pdf") {
				add(page, "plain PDF/A-4 forbids arbitrary non-PDF embedded files (use PDF/A-4f)",
					fmt.Sprintf("%s /EF /%s embeds %q; plain PDF/A-4 only permits PDF/A files", label, k, mime))
			}
		}
		if !foundStream {
			add(page, "every PDF/A-4 associated file must embed a file stream",
				fmt.Sprintf("%s /EF contains no EmbeddedFile stream", label))
		}
	}

	checkAF := func(page int, afRaw any) {
		if afRaw == nil {
			return
		}
		afArr, ok := r.resolve(afRaw).(Array)
		if !ok {
			add(page, "associated files /AF must be an array", "the /AF entry is not an array")
			return
		}
		for idx, entry := range afArr {
			spec, ok := r.resolve(entry).(Dict)
			if !ok {
				add(page, "every /AF entry must be a file specification dictionary",
					fmt.Sprintf("/AF[%d] is not a dictionary", idx))
				continue
			}
			label := fmt.Sprintf("/AF[%d]", idx)
			if s, ok := r.resolve(spec["UF"]).(String); ok {
				if dec := decodeTextString(s); dec != "" {
					label = fmt.Sprintf("/AF[%d] (%s)", idx, dec)
				}
			} else if s, ok := r.resolve(spec["F"]).(String); ok {
				if dec := decodeTextString(s); dec != "" {
					label = fmt.Sprintf("/AF[%d] (%s)", idx, dec)
				}
			}
			validateFilespec(page, label, spec, true)
		}
	}

	cat := r.Catalog()
	if afRaw, exists := cat["AF"]; exists {
		checkAF(-1, afRaw)
	}
	// Also inspect /Names /EmbeddedFiles when present without /AF.
	if !allowArbitraryFiles {
		if names, ok := r.resolve(cat["Names"]).(Dict); ok {
			if efTree, exists := names["EmbeddedFiles"]; exists && efTree != nil {
				var walkEF func(node any, depth int)
				walkEF = func(node any, depth int) {
					if depth > 32 {
						return
					}
					d, ok := r.resolve(node).(Dict)
					if !ok {
						return
					}
					if arr, ok := r.resolve(d["Names"]).(Array); ok {
						for i := 0; i+1 < len(arr); i += 2 {
							nameStr := fmt.Sprintf("EmbeddedFiles[%d]", i/2)
							if s, ok := r.resolve(arr[i]).(String); ok {
								if dec := decodeTextString(s); dec != "" {
									nameStr = fmt.Sprintf("EmbeddedFiles(%s)", dec)
								}
							}
							if spec, ok := r.resolve(arr[i+1]).(Dict); ok {
								validateFilespec(-1, nameStr, spec, false)
							}
						}
					}
					if kids, ok := r.resolve(d["Kids"]).(Array); ok {
						for _, kid := range kids {
							walkEF(kid, depth+1)
						}
					}
				}
				walkEF(efTree, 0)
			}
		}
	}

	for page := 0; page < len(r.pages); page++ {
		pd := r.pages[page].dict
		if afRaw, exists := pd["AF"]; exists {
			checkAF(page, afRaw)
		}
		if !allowEngineeringAnnots {
			if annots, ok := r.resolve(pd["Annots"]).(Array); ok {
				for _, aRaw := range annots {
					ad, ok := r.resolve(aRaw).(Dict)
					if !ok {
						continue
					}
					sub, _ := r.resolve(ad["Subtype"]).(Name)
					if sub == Name("3D") || sub == Name("RichMedia") {
						add(page, "3D and RichMedia annotations require PDF/A-4e",
							fmt.Sprintf("page %d contains a /%s annotation", page+1, sub))
					}
				}
			}
		}
	}
}

// CheckPDFUA2 checks r for PDF/UA-2 (ISO 14289-2:2024) accessibility
// requirements:
//   - PDF 2.0 header (or Catalog /Version >= 2.0)
//   - XMP metadata packet declaring pdfuaid:part=2 and pdfuaid:rev=2024
//   - /Catalog /ViewerPreferences << /DisplayDocTitle true >>
//   - /Catalog /Lang (non-empty primary natural language)
//   - /Catalog /StructTreeRoot
//   - /Catalog /MarkInfo << /Marked true >>
//   - Non-empty document title (XMP dc:title or Info /Title)
//   - /Tabs /S on every /Page dictionary
//   - Every font used on every page is embedded
//   - Non-empty /Alt alternate description on every /Figure and /Formula
//     element in the structure tree
//   - Every visible annotation is tagged, as CheckPDFUA describes
func CheckPDFUA2(r *Reader) []PDFUAIssue {
	var out []PDFUAIssue
	add := func(page int, rule, msg string) {
		out = append(out, PDFUAIssue{Page: page, Rule: rule, Message: msg})
	}
	if r == nil {
		add(-1, "Reader", "PDF reader is nil")
		return out
	}

	// 1. PDF 2.0 header / version.
	maj, _, verStr, verOK := pdfEffectiveVersion(r)
	if !verOK {
		add(-1, "Version", "PDF/UA-2 requires a PDF 2.0 header (version could not be parsed)")
	} else if maj < 2 {
		add(-1, "Version", fmt.Sprintf("PDF/UA-2 requires PDF 2.0 (got PDF %s)", verStr))
	}

	cat := r.Catalog()

	// 2. /MarkInfo << /Marked true >>
	if !r.MarkedTagged() {
		add(-1, "MarkInfo", "catalog /MarkInfo must declare /Marked true")
	}

	// 3. /StructTreeRoot
	if !r.Tagged() {
		add(-1, "StructTreeRoot", "catalog is missing /StructTreeRoot structure tree")
	}

	// 4. /Lang
	langOK := false
	if s, ok := r.resolve(cat["Lang"]).(String); ok {
		if strings.TrimSpace(decodeTextString(s)) != "" {
			langOK = true
		}
	}
	if !langOK {
		add(-1, "Lang", "catalog is missing primary natural language /Lang")
	}

	// 5. /ViewerPreferences << /DisplayDocTitle true >>
	displayTitleOK := false
	if vp, ok := r.resolve(cat["ViewerPreferences"]).(Dict); ok {
		if v, ok := r.resolve(vp["DisplayDocTitle"]).(bool); ok && v {
			displayTitleOK = true
		}
	}
	if !displayTitleOK {
		add(-1, "ViewerPreferences", "catalog /ViewerPreferences must set /DisplayDocTitle true")
	}

	// 6. XMP pdfuaid:part=2 and pdfuaid:rev=2024
	x := r.XMP()
	if len(x.Raw) == 0 {
		add(-1, "XMP", "document is missing XMP metadata packet with pdfuaid:part=2")
	} else {
		xStr := string(x.Raw)
		gotPart := strings.TrimSpace(xmpElementOrAttr(xStr, "pdfuaid:part"))
		if gotPart != "2" {
			add(-1, "XMP", fmt.Sprintf("XMP pdfuaid:part is %q, want \"2\" for PDF/UA-2", gotPart))
		}
		gotRev := strings.TrimSpace(xmpElementOrAttr(xStr, "pdfuaid:rev"))
		if gotRev != "2024" {
			add(-1, "XMP", fmt.Sprintf("XMP pdfuaid:rev is %q, want \"2024\" for PDF/UA-2", gotRev))
		}
	}

	// 7. Non-empty XMP dc:title (PDF/UA-2 / PDF 2.0 requires XMP dc:title,
	// not legacy /Info /Title alone).
	if strings.TrimSpace(x.Title) == "" {
		add(-1, "Title", "PDF/UA-2 document must declare a non-empty XMP dc:title")
	}

	// 8. Every page /Tabs /S and embedded fonts (including nested Form XObjects).
	for page := 0; page < len(r.pages); page++ {
		if tabs, ok := r.resolve(r.pages[page].dict["Tabs"]).(Name); !ok || tabs != "S" {
			add(page, "Tabs", "page dictionary must set /Tabs /S")
		}
		checkPageFontsEmbeddedPDFUA(r, page, add)
	}

	// 9. Every /Figure and /Formula structure element must carry non-empty /Alt.
	var walkStruct func(nodes []*StructNode, depth int)
	walkStruct = func(nodes []*StructNode, depth int) {
		if depth > 64 {
			return
		}
		for _, n := range nodes {
			if n == nil {
				continue
			}
			role := n.Role
			if role == "" {
				role = n.Type
			}
			if role == "Figure" || role == "Formula" {
				if strings.TrimSpace(n.Alt) == "" {
					add(n.Page, "Alt", fmt.Sprintf("/%s structure element must declare non-empty /Alt alternate text", role))
				}
			}
			walkStruct(n.Children, depth+1)
		}
	}
	walkStruct(r.Structure(), 0)

	// 10. Annotations are tagged; PDF/UA-2 keeps the PDF/UA-1 rules.
	checkAnnotationTagsPDFUA(r, add)

	return out
}

// CheckPDFUA2 checks the document against PDF/UA-2 (ISO 14289-2:2024)
// accessibility requirements.
func (r *Reader) CheckPDFUA2() []PDFUAIssue {
	return CheckPDFUA2(r)
}
