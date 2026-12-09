package gopdf

import (
	"fmt"
	"sort"
	"strings"
)

// PDF/UA-1 (ISO 14289-1) accessibility authoring, compliance inspection, and
// digital signature inspection.

// SetPDFUA enables or disables PDF/UA-1 (ISO 14289-1) accessibility metadata
// on the document. When enabled, WriteTo emits:
//   - XMP metadata containing pdfuaid:part=1 (cleanly alongside pdfaid when
//     SetPDFA is also enabled),
//   - /ViewerPreferences << /DisplayDocTitle true >> on the /Catalog, and
//   - /Tabs /S on every /Page dictionary.
func (d *Document) SetPDFUA(enabled bool) {
	d.pdfua = enabled
	if enabled {
		d.wantXMP = true
	}
}

// pdfuaXMP returns the PDF/UA-1 identification XMP element when enabled.
func pdfuaXMP(enabled bool) string {
	if !enabled {
		return ""
	}
	return "   <pdfuaid:part xmlns:pdfuaid=\"http://www.aiim.org/pdfua/ns/id/\">1</pdfuaid:part>\n"
}

// SetPDFUA2 enables or disables PDF/UA-2 (ISO 14289-2, PDF 2.0) accessibility
// metadata on the document. When enabled, WriteTo emits PDF 2.0, XMP metadata
// declaring pdfuaid:part=2 and pdfuaid:rev=2024, /ViewerPreferences
// /DisplayDocTitle true, and /Tabs /S on every page.
func (d *Document) SetPDFUA2(enabled bool) {
	d.pdfua2 = enabled
	if enabled {
		d.wantXMP = true
	}
}

// buildDocumentXMP builds the document's XMP metadata stream, combining both
// PDF/A (pdfaid) and PDF/UA-1 / PDF/UA-2 (pdfuaid) profile identifications.
func (d *Document) buildDocumentXMP() any {
	if !d.pdfua && !d.pdfua2 {
		return d.buildXMP()
	}
	if !d.wantXMP {
		return nil
	}
	info := d.info
	if info.Producer == "" {
		info.Producer = "gopdf"
	}
	uaXML := pdfuaXMP(d.pdfua)
	if d.pdfua2 {
		uaXML = pdfua2XMP()
	}
	extXML := ""
	if d.pdfa != "" {
		if part, _, _, _ := pdfaExtendedPartConfRev(d.pdfa); part == "1" || part == "2" || part == "3" {
			extXML = pdfaUAExtensionSchemaXMP(d.pdfua2)
		}
	}
	packet := xmpPacket(info, d.CreationDate, pdfaXMP(d.pdfa)+uaXML+extXML)
	ref := rawRef(len(d.raw))
	d.raw = append(d.raw, &rawStream{
		dict: Dict{"Type": Name("Metadata"), "Subtype": Name("XML")},
		data: packet,
	})
	return ref
}

// PDFUAIssue describes one PDF/UA-1 (ISO 14289-1) accessibility violation.
// Page is a 0-based page index for page-level issues, or -1 for document-level
// issues.
type PDFUAIssue struct {
	Page    int
	Rule    string
	Message string
}

// String formats the issue as a human-readable diagnostic.
func (i PDFUAIssue) String() string {
	if i.Page >= 0 {
		return fmt.Sprintf("page %d: [%s] %s", i.Page+1, i.Rule, i.Message)
	}
	return fmt.Sprintf("[%s] %s", i.Rule, i.Message)
}

// CheckPDFUA checks r for core PDF/UA-1 (ISO 14289-1) accessibility
// requirements:
//   - /Catalog /MarkInfo << /Marked true >>
//   - /Catalog /StructTreeRoot
//   - /Catalog /Lang (non-empty primary natural language)
//   - /Catalog /ViewerPreferences << /DisplayDocTitle true >>
//   - XMP metadata packet declaring pdfuaid:part = 1
//   - Non-empty document title (XMP dc:title or Info /Title)
//   - /Tabs /S on every /Page dictionary
//   - Every font used on every page is embedded
func CheckPDFUA(r *Reader) []PDFUAIssue {
	var out []PDFUAIssue
	add := func(page int, rule, msg string) {
		out = append(out, PDFUAIssue{Page: page, Rule: rule, Message: msg})
	}
	if r == nil {
		add(-1, "Reader", "PDF reader is nil")
		return out
	}

	cat := r.Catalog()

	// 1. /MarkInfo << /Marked true >>
	if !r.MarkedTagged() {
		add(-1, "MarkInfo", "catalog /MarkInfo must declare /Marked true")
	}

	// 2. /StructTreeRoot
	if !r.Tagged() {
		add(-1, "StructTreeRoot", "catalog is missing /StructTreeRoot structure tree")
	}

	// 3. /Lang
	langOK := false
	if s, ok := r.resolve(cat["Lang"]).(String); ok {
		if strings.TrimSpace(decodeTextString(s)) != "" {
			langOK = true
		}
	}
	if !langOK {
		add(-1, "Lang", "catalog is missing primary natural language /Lang")
	}

	// 4. /ViewerPreferences << /DisplayDocTitle true >>
	displayTitleOK := false
	if vp, ok := r.resolve(cat["ViewerPreferences"]).(Dict); ok {
		if v, ok := r.resolve(vp["DisplayDocTitle"]).(bool); ok && v {
			displayTitleOK = true
		}
	}
	if !displayTitleOK {
		add(-1, "ViewerPreferences", "catalog /ViewerPreferences must set /DisplayDocTitle true")
	}

	// 5. XMP pdfuaid:part
	x := r.XMP()
	if len(x.Raw) == 0 {
		add(-1, "XMP", "document is missing XMP metadata packet with pdfuaid:part")
	} else if !hasPDFUAXMP(x.Raw) {
		add(-1, "XMP", "XMP metadata packet is missing pdfuaid:part identification")
	}

	// 6. Document title (XMP dc:title or Info /Title)
	if strings.TrimSpace(x.Title) == "" && strings.TrimSpace(r.Info().Title) == "" {
		add(-1, "Title", "document must declare a non-empty title")
	}

	// 7. Every page /Tabs /S and 8. Every font embedded (including nested Form XObjects).
	for page := 0; page < len(r.pages); page++ {
		if tabs, ok := r.resolve(r.pages[page].dict["Tabs"]).(Name); !ok || tabs != "S" {
			add(page, "Tabs", "page dictionary must set /Tabs /S")
		}
		checkPageFontsEmbeddedPDFUA(r, page, add)
	}

	return out
}

// checkPageFontsEmbeddedPDFUA verifies that every font in page's /Resources
// and recursively inside any referenced Form XObjects is embedded.
func checkPageFontsEmbeddedPDFUA(r *Reader, page int, add func(page int, rule, msg string)) {
	seenFonts := make(map[string]bool)
	seenForms := make(map[int]bool)
	seenStreams := make(map[*rawStream]bool)
	var walkRes func(resObj any, depth int)
	walkRes = func(resObj any, depth int) {
		if depth > 16 || resObj == nil {
			return
		}
		res, ok := r.resolve(resObj).(Dict)
		if !ok {
			return
		}
		if fonts, ok := r.resolve(res["Font"]).(Dict); ok {
			for _, name := range sortedKeys(fonts) {
				entry := fonts[name]
				fd, ok := r.resolve(entry).(Dict)
				if !ok {
					continue
				}
				base := baseFontName(r, fd)
				var key string
				if ref, isRef := entry.(Ref); isRef {
					key = fmt.Sprintf("ref:%d", ref.Num)
				} else {
					key = fmt.Sprintf("%d\x00%s\x00%s", depth, name, base)
				}
				if seenFonts[key] {
					continue
				}
				seenFonts[key] = true
				if !fontIsEmbedded(r, fd) {
					add(page, "Font", fmt.Sprintf("font /%s (%s) is not embedded", name, base))
				}
			}
		}
		if xobjs, ok := r.resolve(res["XObject"]).(Dict); ok {
			for _, xk := range sortedKeys(xobjs) {
				entry := xobjs[xk]
				if ref, isRef := entry.(Ref); isRef {
					if seenForms[ref.Num] {
						continue
					}
					seenForms[ref.Num] = true
				}
				stm, ok := r.resolve(entry).(*rawStream)
				if !ok || stm == nil || seenStreams[stm] || r.resolve(stm.dict["Subtype"]) != Name("Form") {
					continue
				}
				seenStreams[stm] = true
				if stm.dict["Resources"] != nil {
					walkRes(stm.dict["Resources"], depth+1)
				}
			}
		}
	}
	walkRes(r.InheritedPageValue(page, "Resources"), 0)
}

// CheckPDFUA checks the document against PDF/UA-1 accessibility requirements.
func (r *Reader) CheckPDFUA() []PDFUAIssue {
	return CheckPDFUA(r)
}

// hasPDFUAXMP reports whether raw XMP XML declares pdfuaid:part (value "1")
// either as an element (with or without inline xmlns attributes) or as an RDF
// attribute.
func hasPDFUAXMP(raw []byte) bool {
	text := string(raw)
	if !strings.Contains(text, "pdfuaid") {
		return false
	}
	// Element form: <pdfuaid:part ...>1</pdfuaid:part>
	const openPrefix = "<pdfuaid:part"
	const closeTag = "</pdfuaid:part>"
	search := text
	for {
		idx := strings.Index(search, openPrefix)
		if idx < 0 {
			break
		}
		rest := search[idx+len(openPrefix):]
		// Ensure tag boundary (space, '>', '/', '\t', '\r', '\n').
		if len(rest) == 0 {
			break
		}
		ch := rest[0]
		if ch != '>' && ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' {
			search = rest
			continue
		}
		gt := strings.IndexByte(rest, '>')
		if gt < 0 {
			break
		}
		after := rest[gt+1:]
		end := strings.Index(after, closeTag)
		if end >= 0 {
			val := strings.TrimSpace(after[:end])
			if val == "1" {
				return true
			}
		}
		search = after
	}
	// Attribute form: pdfuaid:part="1" or pdfuaid:part='1'
	if v := strings.TrimSpace(xmpValue(text, "pdfuaid:part")); v == "1" {
		return true
	}
	return false
}

// InspectDigitalSignatures inspects r for digital signatures across:
//   - AcroForm /Fields (recursively traversing /Kids),
//   - every page's /Annots (including parent-chain inheritance), and
//   - Catalog /Perms (/DocMDP and /UR3 signature dictionaries).
//
// It returns sorted, unique signature field names (or "DocMDP"/"UR3" for
// standalone Catalog /Perms signature dictionaries not already linked from a
// named signature field). Unsigned placeholder /FT /Sig fields without /V are
// ignored.
func InspectDigitalSignatures(r *Reader) []string {
	if r == nil {
		return nil
	}

	seenNames := make(map[string]bool)
	seenSigObjNums := make(map[int]bool)
	var names []string

	record := func(name string, vNode any) {
		if ref, ok := vNode.(Ref); ok && ref.Num > 0 {
			seenSigObjNums[ref.Num] = true
		}
		name = strings.TrimSpace(name)
		if name == "" || seenNames[name] {
			return
		}
		seenNames[name] = true
		names = append(names, name)
	}

	sigFallbackName := func(sig Dict, fallback string) string {
		if s, ok := r.resolve(sig["Name"]).(String); ok {
			if dec := strings.TrimSpace(decodeTextString(s)); dec != "" {
				return dec
			}
		}
		return fallback
	}

	// 1. AcroForm /Fields (recursively through /Kids).
	cat := r.Catalog()
	if acro, ok := r.resolve(cat["AcroForm"]).(Dict); ok {
		if fields, ok := r.resolve(acro["Fields"]).(Array); ok {
			visited := make(map[int]bool)
			var walkField func(node any, prefix string, inheritedFT Name, depth int)
			walkField = func(node any, prefix string, inheritedFT Name, depth int) {
				if depth > 32 || node == nil {
					return
				}
				if ref, ok := node.(Ref); ok {
					if visited[ref.Num] {
						return
					}
					visited[ref.Num] = true
				}
				d, ok := r.resolve(node).(Dict)
				if !ok {
					return
				}
				name := prefix
				if t, ok := r.resolve(d["T"]).(String); ok {
					part := strings.TrimSpace(decodeTextString(t))
					if part != "" {
						if name == "" {
							name = part
						} else {
							name = name + "." + part
						}
					}
				}
				ft := inheritedFT
				if n, ok := r.resolve(d["FT"]).(Name); ok {
					ft = n
				}
				if vNode, hasV := d["V"]; hasV && vNode != nil {
					if vDict, ok := r.resolve(vNode).(Dict); ok {
						if ft == Name("Sig") || isSignatureDict(r, vDict) {
							fieldName := name
							if fieldName == "" {
								fieldName = sigFallbackName(vDict, "Signature")
							}
							record(fieldName, vNode)
						}
					}
				} else if isSignatureDict(r, d) {
					fieldName := name
					if fieldName == "" {
						fieldName = sigFallbackName(d, "Signature")
					}
					record(fieldName, node)
				}
				if kids, ok := r.resolve(d["Kids"]).(Array); ok {
					for _, kid := range kids {
						walkField(kid, name, ft, depth+1)
					}
				}
			}
			for _, f := range fields {
				walkField(f, "", "", 0)
			}
		}
	}

	// 2. Page /Annots across every page.
	for pageIdx, pi := range r.pages {
		annots, ok := r.resolve(pi.dict["Annots"]).(Array)
		if !ok {
			continue
		}
		for _, aNode := range annots {
			d, ok := r.resolve(aNode).(Dict)
			if !ok {
				continue
			}
			// Walk /Parent chain to collect inherited /T, /FT, and /V.
			var parts []string
			var ft Name
			var vNode any
			var vDict Dict
			cur := aNode
			parentSeen := make(map[int]bool)
			for depth := 0; depth < 16 && cur != nil; depth++ {
				if ref, ok := cur.(Ref); ok {
					if parentSeen[ref.Num] {
						break
					}
					parentSeen[ref.Num] = true
				}
				cd, ok := r.resolve(cur).(Dict)
				if !ok {
					break
				}
				if t, ok := r.resolve(cd["T"]).(String); ok {
					if part := strings.TrimSpace(decodeTextString(t)); part != "" {
						parts = append(parts, part)
					}
				}
				if ft == "" {
					if n, ok := r.resolve(cd["FT"]).(Name); ok {
						ft = n
					}
				}
				if vDict == nil {
					if vn, hasV := cd["V"]; hasV && vn != nil {
						if vd, ok := r.resolve(vn).(Dict); ok {
							vNode = vn
							vDict = vd
						}
					}
				}
				cur = cd["Parent"]
			}
			// Reverse parts so outermost parent comes first ("Parent.Child").
			for lo, hi := 0, len(parts)-1; lo < hi; lo, hi = lo+1, hi-1 {
				parts[lo], parts[hi] = parts[hi], parts[lo]
			}
			qualName := strings.Join(parts, ".")

			if vDict != nil && (ft == Name("Sig") || isSignatureDict(r, vDict)) {
				fieldName := qualName
				if fieldName == "" {
					fieldName = sigFallbackName(vDict, fmt.Sprintf("Page%d.Signature", pageIdx+1))
				}
				record(fieldName, vNode)
			} else if isSignatureDict(r, d) {
				fieldName := qualName
				if fieldName == "" {
					fieldName = sigFallbackName(d, fmt.Sprintf("Page%d.Signature", pageIdx+1))
				}
				record(fieldName, aNode)
			}
		}
	}

	// 3. Catalog /Perms (/DocMDP and /UR3).
	if perms, ok := r.resolve(cat["Perms"]).(Dict); ok {
		for _, permKey := range []Name{"DocMDP", "UR3"} {
			entry, exists := perms[permKey]
			if !exists || entry == nil {
				continue
			}
			sigDict, ok := r.resolve(entry).(Dict)
			if !ok {
				continue
			}
			if !isSignatureDict(r, sigDict) && len(sigDict) == 0 {
				continue
			}
			// If this /Perms signature dict is the exact indirect object already
			// reported under a named AcroForm/Annot field, don't duplicate it.
			if ref, ok := entry.(Ref); ok && ref.Num > 0 && seenSigObjNums[ref.Num] {
				continue
			}
			record(string(permKey), entry)
		}
	}

	sort.Strings(names)
	return names
}

// isSignatureDict reports whether d looks like a PDF signature dictionary
// (ISO 32000-1 §12.8.1 Table 252).
func isSignatureDict(r *Reader, d Dict) bool {
	if len(d) == 0 {
		return false
	}
	if typ, ok := r.resolve(d["Type"]).(Name); ok {
		if typ == Name("Sig") || typ == Name("DocTimeStamp") {
			return true
		}
	}
	if _, ok := r.resolve(d["ByteRange"]).(Array); ok {
		return true
	}
	if _, ok := r.resolve(d["SubFilter"]).(Name); ok {
		return true
	}
	if d["Filter"] != nil && d["Contents"] != nil {
		return true
	}
	return false
}
