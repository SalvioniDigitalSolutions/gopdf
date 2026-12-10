package gopdf

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// PDF/A: writing a document meant to be readable in fifty years.
//
// The archival profile is mostly a set of refusals. A conforming file may
// not rely on anything outside itself — every font embedded, no
// encryption, no external actions — and must say what its colours mean
// and what it claims to be. None of that changes how a page looks; all of
// it changes whether an archive will accept the file.
//
// Two things are offered. A document being built can be asked for the
// profile, which adds what it requires and refuses what it forbids. And
// an existing document can be checked against it, which is the more
// useful of the two: a caller is far likelier to have a file and a
// question than a blank page and an intention.

// PDFAConformance names a level of the archival profile.
type PDFAConformance string

const (
	// PDFA1b is ISO 19005-1 level B (no transparency, all fonts embedded).
	PDFA1b PDFAConformance = "1B"
	// PDFA1a is ISO 19005-1 level A (level B plus tagged structure and ToUnicode).
	PDFA1a PDFAConformance = "1A"
	// PDFA2b is ISO 19005-2 level B: self-contained and visually reproducible.
	PDFA2b PDFAConformance = "2B"
	// PDFA2u adds that every glyph must map to Unicode (ToUnicode).
	PDFA2u PDFAConformance = "2U"
	// PDFA2a adds tagged structure tree accessibility to level 2U.
	PDFA2a PDFAConformance = "2A"
	// PDFA3b is ISO 19005-3 level B (permits associated embedded files).
	PDFA3b PDFAConformance = "3B"
	// PDFA3u is ISO 19005-3 level U (Unicode mapping + associated files).
	PDFA3u PDFAConformance = "3U"
	// PDFA3a is ISO 19005-3 level A (tagged structure + Unicode + associated files).
	PDFA3a PDFAConformance = "3A"
	// PDFA4 is ISO 19005-4 (PDF 2.0 archival profile, revision 2020).
	PDFA4 PDFAConformance = "4"
	// PDFA4f is ISO 19005-4 level f (PDF 2.0 archival with embedded files).
	PDFA4f PDFAConformance = "4F"
	// PDFA4e is ISO 19005-4 level e (PDF 2.0 engineering with 3D/RichMedia).
	PDFA4e PDFAConformance = "4E"
)

func pdfaIsPart4(level PDFAConformance) bool {
	return level == PDFA4 || level == PDFA4f || level == PDFA4e
}

func pdfaRequiresTags(level PDFAConformance) bool {
	return level == PDFA1a || level == PDFA2a || level == PDFA3a
}

func pdfaRequiresUnicode(level PDFAConformance) bool {
	return level == PDFA1a || level == PDFA2u || level == PDFA2a ||
		level == PDFA3u || level == PDFA3a || pdfaIsPart4(level)
}

func pdfaForbidsTransparency(level PDFAConformance) bool {
	return level == PDFA1b || level == PDFA1a
}

// SetPDFA asks for a document to be written to the archival profile.
//
// It adds the metadata packet, the colour space declaration and the
// identification the profile requires, and refuses what it forbids:
// encryption is the one this package can otherwise do and PDF/A cannot
// have. Save reports an error rather than writing a file that claims a
// conformance it does not meet.
func (d *Document) SetPDFA(level PDFAConformance) {
	d.pdfa = level
	if level != "" {
		// The profile requires a metadata packet, so asking for one
		// implicitly is kinder than failing at save time for the lack.
		d.wantXMP = true
		if pdfaIsPart4(level) {
			d.SetPDF20()
		}
	}
}

// pdfaCheck reports what stops a document being written to its profile.
func (d *Document) pdfaCheck() error {
	if d.pdfa == "" {
		return nil
	}
	if d.encryptSetup != nil {
		return fmt.Errorf("gopdf: a PDF/A-%s document cannot be encrypted",
			d.pdfa)
	}
	// Every font must travel with the file. The standard fourteen do not,
	// which is the usual reason a document fails the profile.
	for _, f := range d.fonts {
		if f == nil || (f.ttf == nil && f.type3 == nil) {
			name := "a standard font"
			if f != nil {
				name = f.Name()
			}
			return fmt.Errorf("gopdf: a PDF/A-%s document must embed every font, "+
				"and %s is not embedded — load a font file with LoadFont instead "+
				"of using one of the standard fourteen", d.pdfa, name)
		}
	}
	if pdfaForbidsTransparency(d.pdfa) {
		for _, a := range d.alphas {
			if a.fill < 1 || a.stroke < 1 || (a.blend != "" && a.blend != BlendNormal) || a.smaskMode > 0 {
				return fmt.Errorf("gopdf: a PDF/A-%s document forbids transparency, blend modes, and soft masks", d.pdfa)
			}
		}
		for _, xo := range d.xobjects {
			if xo.group != nil {
				return fmt.Errorf("gopdf: a PDF/A-%s document forbids transparency groups", d.pdfa)
			}
		}
		for _, img := range d.images {
			if img != nil && img.smask != nil {
				return fmt.Errorf("gopdf: a PDF/A-%s document forbids transparent images (/SMask)", d.pdfa)
			}
		}
		if d.CompressObjects {
			return fmt.Errorf("gopdf: a PDF/A-%s document forbids object streams and cross-reference streams (CompressObjects)", d.pdfa)
		}
		if pdfVersionExceeds14(d.pdfVersion) {
			return fmt.Errorf("gopdf: a PDF/A-%s document requires PDF 1.4 or earlier (got %q)", d.pdfa, d.pdfVersion)
		}
	}
	if pdfaRequiresTags(d.pdfa) && !d.tagged {
		return fmt.Errorf("gopdf: a PDF/A-%s document must be tagged (call EnableTagging)", d.pdfa)
	}
	hasNonCatAF := d.hasNonCatalogEmbeddedOrAF()
	if pdfaForbidsTransparency(d.pdfa) {
		if len(d.attachments) > 0 || len(d.associatedFiles) > 0 || hasNonCatAF {
			return fmt.Errorf("gopdf: a PDF/A-%s document forbids embedded files", d.pdfa)
		}
		if len(d.layers) > 0 {
			return fmt.Errorf("gopdf: a PDF/A-%s document forbids optional content layers", d.pdfa)
		}
	}
	if d.pdfa == PDFA4 && (len(d.attachments) > 0 || len(d.associatedFiles) > 0 || hasNonCatAF) {
		return fmt.Errorf("gopdf: a PDF/A-4 document forbids embedded files (use PDFA4f or PDFA4e)")
	}
	if (d.pdfa == PDFA3b || d.pdfa == PDFA3u || d.pdfa == PDFA3a || d.pdfa == PDFA4f) && len(d.attachments) > 0 {
		return fmt.Errorf("gopdf: a PDF/A-%s document requires embedded files to be associated via AttachAssociated (/AF and /AFRelationship)", d.pdfa)
	}
	if d.openAction != nil && isPDFAForbiddenAction(Name(d.openAction.Type), d.pdfa) {
		return fmt.Errorf("gopdf: a PDF/A-%s document forbids %s open actions", d.pdfa, d.openAction.Type)
	}
	return nil
}

func pdfVersionExceeds14(v string) bool {
	majorStr, minorStr, ok := strings.Cut(strings.TrimSpace(v), ".")
	if !ok {
		return false
	}
	major, err1 := strconv.Atoi(majorStr)
	minor, err2 := strconv.Atoi(minorStr)
	if err1 != nil || err2 != nil {
		return false
	}
	return major > 1 || (major == 1 && minor > 4)
}

func structTagHasAF(n *StructTag) bool {
	if n == nil {
		return false
	}
	if len(n.opts.AssociatedFiles) > 0 {
		return true
	}
	for _, ch := range n.children {
		if structTagHasAF(ch) {
			return true
		}
	}
	return false
}

func (d *Document) hasNonCatalogEmbeddedOrAF() bool {
	if structTagHasAF(d.structRoot) {
		return true
	}
	for _, p := range d.pages {
		if len(p.associatedFiles) > 0 || len(p.mcAFProps) > 0 {
			return true
		}
		for _, a := range p.annots {
			if a != nil && a.dict != nil {
				if a.dict["Subtype"] == Name("FileAttachment") || a.dict["AF"] != nil {
					return true
				}
			}
		}
	}
	return false
}

// buildPDFAExtras returns the output intent the profile requires, or nil
// when no profile was asked for.
//
// Embeds a valid ICC v2.1 sRGB profile (or the custom profile supplied via
// SetOutputIntentProfile) as /DestOutputProfile per ISO 19005-1/2/3/4.
func (d *Document) buildPDFAExtras() any {
	if d.pdfa == "" {
		return nil
	}
	icc := d.outputIntentICC
	n := d.outputIntentN
	if len(icc) == 0 {
		icc = BuildSRGBProfile()
		n = 3
	}
	if n <= 0 {
		n = 3
	}
	profileRef := d.buildDestOutputProfileStream(icc, n)
	ref := rawRef(len(d.raw))
	d.raw = append(d.raw, Dict{
		"Type":                      Name("OutputIntent"),
		"S":                         Name("GTS_PDFA1"),
		"OutputConditionIdentifier": String(textStringBytes("sRGB IEC61966-2.1")),
		"RegistryName":              String(textStringBytes("http://www.color.org")),
		"Info":                      String(textStringBytes("sRGB IEC61966-2.1")),
		"DestOutputProfile":         profileRef,
	})
	return ref
}

// pdfaXMP is the part of the metadata packet that identifies the
// conformance level, which is where a reader looks to learn what the file
// claims to be.
func pdfaXMP(level PDFAConformance) string {
	if level == "" {
		return ""
	}
	if pdfaIsPart4(level) {
		// ISO 19005-4 §6.7.2: part=4, rev=2020, and optional lowercase conformance ("f" or "e").
		var sb strings.Builder
		sb.WriteString("   <pdfaid:part xmlns:pdfaid=\"http://www.aiim.org/pdfa/ns/id/\">4</pdfaid:part>\n")
		sb.WriteString("   <pdfaid:rev xmlns:pdfaid=\"http://www.aiim.org/pdfa/ns/id/\">2020</pdfaid:rev>\n")
		if level == PDFA4f {
			sb.WriteString("   <pdfaid:conformance xmlns:pdfaid=\"http://www.aiim.org/pdfa/ns/id/\">f</pdfaid:conformance>\n")
		} else if level == PDFA4e {
			sb.WriteString("   <pdfaid:conformance xmlns:pdfaid=\"http://www.aiim.org/pdfa/ns/id/\">e</pdfaid:conformance>\n")
		}
		return sb.String()
	}
	part, conf := "2", "B"
	if len(level) >= 2 {
		part, conf = string(level[0]), strings.ToUpper(string(level[1]))
	}
	return fmt.Sprintf(
		"   <pdfaid:part xmlns:pdfaid=\"http://www.aiim.org/pdfa/ns/id/\">%s"+
			"</pdfaid:part>\n"+
			"   <pdfaid:conformance xmlns:pdfaid=\"http://www.aiim.org/pdfa/ns/id/\">%s"+
			"</pdfaid:conformance>\n", part, conf)
}

// --- checking an existing document ---

// PDFAIssue is one reason a document does not meet the profile.
type PDFAIssue struct {
	// Rule names the requirement, briefly.
	Rule string
	// Detail says what in this document breaks it.
	Detail string
	// Page is where the trouble is, or -1 for the document as a whole.
	Page int
}

func (i PDFAIssue) String() string {
	if i.Page >= 0 {
		return fmt.Sprintf("page %d: %s (%s)", i.Page+1, i.Rule, i.Detail)
	}
	return fmt.Sprintf("%s (%s)", i.Rule, i.Detail)
}

// CheckPDFA reports what stops a document meeting the archival profile.
//
// An empty result means nothing this package can see is wrong, which is
// not the same as a certificate: the profile has requirements about
// colour management and about the internals of embedded font programs
// that a full validator checks and this does not. What it does catch is
// the things that actually go wrong — a font that is not embedded, an
// encrypted file, a reference to something outside the document.
func (r *Reader) CheckPDFA(level PDFAConformance) []PDFAIssue {
	var out []PDFAIssue
	add := func(page int, rule, detail string) {
		out = append(out, PDFAIssue{Rule: rule, Detail: detail, Page: page})
	}

	if r.IsEncrypted() {
		add(-1, "the file must not be encrypted", "it is")
	}
	// ISO 19005 requires a binary comment header (at least 4 bytes >= 0x80) and trailer /ID.
	if !pdfHasBinaryHeaderComment(r.headBytes(128)) {
		add(-1, "the file header must include a 4-byte binary comment", "missing high-byte comment after %PDF header")
	}
	if idArr, ok := r.resolve(r.trailer["ID"]).(Array); !ok || len(idArr) < 2 {
		add(-1, "the file trailer must carry an /ID array", "missing or incomplete trailer /ID")
	}
	// The identification lives in the metadata packet, and a file
	// claiming nothing is not claiming this.
	x := r.XMP()
	if len(x.Raw) == 0 {
		add(-1, "the file must carry an XMP metadata packet", "there is none")
	} else if strings.TrimSpace(x.PDFAPart) == "" {
		add(-1, "the metadata must identify the conformance level",
			"the packet has no pdfaid:part")
	} else {
		if msg := pdfaValidateXMPID(x, level); msg != "" {
			add(-1, "the metadata conformance level does not match the requested profile", msg)
		}
	}
	if pdfaForbidsTransparency(level) {
		if pdfVersionExceeds14(r.Version()) {
			add(-1, "PDF/A-1 requires PDF 1.4 or earlier", fmt.Sprintf("file version is %q", r.Version()))
		}
		if r.xrefIsStream {
			add(-1, "PDF/A-1 forbids cross-reference streams", "file uses a cross-reference stream (/XRef)")
		}
		hasObjStm := len(r.objStms) > 0
		if !hasObjStm {
			for _, e := range r.xref {
				if e.inObjStm {
					hasObjStm = true
					break
				}
			}
		}
		if hasObjStm {
			add(-1, "PDF/A-1 forbids object streams", "file stores objects in /ObjStm streams")
		}
	}
	if pdfaIsPart4(level) && r.Version() != "2.0" {
		add(-1, "PDF/A-4 requires PDF 2.0", fmt.Sprintf("file version is %q", r.Version()))
	}
	if pdfaRequiresTags(level) && !r.Tagged() {
		add(-1, "PDF/A level A requires a tagged structure tree", "document is not tagged")
	}
	// OutputIntent check: require /S /GTS_PDFA1 and /DestOutputProfile ICC stream.
	intentN := 0
	intents, ok := r.resolve(r.Catalog()["OutputIntents"]).(Array)
	if !ok || len(intents) == 0 {
		add(-1, "the file must declare an output intent",
			"the catalog has none")
	} else {
		foundPDFA := false
		hasProfile := false
		for _, item := range intents {
			if od, ok := r.resolve(item).(Dict); ok {
				if r.resolve(od["S"]) == Name("GTS_PDFA1") {
					foundPDFA = true
					if profStm, ok := r.resolve(od["DestOutputProfile"]).(*rawStream); ok {
						hasProfile = true
						if n, ok := toInt(r.resolve(profStm.dict["N"])); ok && n > 0 {
							intentN = n
						} else if profBytes, err := r.decodeStream(profStm.dict, profStm.data); err == nil {
							if icc, err := parseICCProfile(profBytes); err == nil {
								intentN = icc.channels
							}
						}
					}
				}
			}
		}
		if !foundPDFA {
			add(-1, "the file must declare a GTS_PDFA1 output intent", "no /OutputIntents entry has /S /GTS_PDFA1")
		} else if !hasProfile {
			add(-1, "the output intent must embed /DestOutputProfile", "GTS_PDFA1 OutputIntent has no ICC stream")
		}
	}
	// ISO 19005-1 §6.7.3: /Info dictionary entries must match XMP metadata when both are present.
	if len(x.Raw) > 0 && r.trailer["Info"] != nil {
		pdfaCheckInfoXMPSync(r, x, add)
	}
	// Forbidden actions: OpenAction, catalog /AA, and /Names /JavaScript.
	if r.Catalog()["OpenAction"] != nil {
		if d, ok := r.resolve(r.Catalog()["OpenAction"]).(Dict); ok {
			if s, ok := r.resolve(d["S"]).(Name); ok && isPDFAForbiddenAction(s, level) {
				add(-1, "the file must not act on being opened", fmt.Sprint(s))
			}
		}
	}
	if aa, ok := r.resolve(r.Catalog()["AA"]).(Dict); ok {
		for k, av := range aa {
			if d, ok := r.resolve(av).(Dict); ok {
				if s, ok := r.resolve(d["S"]).(Name); ok && isPDFAForbiddenAction(s, level) {
					add(-1, "forbidden catalog additional action", fmt.Sprintf("/AA /%s triggers /%s", k, s))
				}
			}
		}
	}
	names, _ := r.resolve(r.Catalog()["Names"]).(Dict)
	if names != nil && names["JavaScript"] != nil {
		add(-1, "the file must not carry scripts", "it has a JavaScript tree")
	}
	// Embedded files and optional content rules per PDF/A part.
	hasEF := names != nil && names["EmbeddedFiles"] != nil
	hasCatAF := false
	switch af := r.resolve(r.Catalog()["AF"]).(type) {
	case Array:
		hasCatAF = len(af) > 0
	case Dict:
		hasCatAF = len(af) > 0
	}
	hasAnyAF := hasCatAF
	hasStructAF := false
	if r.Tagged() && structTreeHasAF(r.Structure(), 0) {
		hasStructAF = true
		hasAnyAF = true
	}
	if pdfaForbidsTransparency(level) {
		if hasEF || hasCatAF {
			add(-1, "PDF/A-1 forbids embedded files", "document contains /EmbeddedFiles or /AF")
		}
		if hasStructAF {
			add(-1, "PDF/A-1 forbids embedded files", "structure tree contains /AF associated files")
		}
		if r.Catalog()["OCProperties"] != nil {
			add(-1, "PDF/A-1 forbids optional content", "catalog carries /OCProperties")
		}
	}
	if level == PDFA4 {
		if hasEF || hasCatAF {
			add(-1, "PDF/A-4 forbids embedded files unless level f or e", "document contains /EmbeddedFiles or /AF")
		}
		if hasStructAF {
			add(-1, "PDF/A-4 forbids embedded files unless level f or e", "structure tree contains /AF associated files")
		}
	}

	// Per-page checks: fonts, transparency, forbidden filters, and annotations/actions.
	seen := map[string]bool{}
	for page := 0; page < len(r.pages); page++ {
		pd := r.pages[page].dict
		res, _ := r.resolve(r.InheritedPageValue(page, "Resources")).(Dict)
		// The rules apply to everything the page draws, so the resources of
		// the forms, patterns and appearance streams it reaches are checked
		// with the page's own.
		scopes := pdfaResourceScopes(r, pd, res)
		for _, sc := range scopes {
			fonts, _ := r.resolve(sc.res["Font"]).(Dict)
			for name, v := range fonts {
				d, ok := r.resolve(v).(Dict)
				if !ok {
					continue
				}
				base := baseFontName(r, d)
				key := fmt.Sprint(page, sc.where, name, base)
				if seen[key] {
					continue
				}
				seen[key] = true
				if !fontIsEmbedded(r, d) {
					add(page, "every font must be embedded",
						fmt.Sprintf("/%s is %s, which the file does not carry%s", name, base, sc.suffix()))
				} else {
					// ISO 19005-1 §6.3.5-6.3.6 / 19005-2 §6.2.11.4-5: check embedded glyph
					// widths against /W or /Widths, /CIDToGIDMap, and /CIDSet completeness.
					pdfaCheckFontWidthsAndCID(r, page, name, d, add)
				}
				if pdfaRequiresUnicode(level) && !fontHasToUnicode(r, d) {
					add(page, "every font must map its glyphs to characters",
						fmt.Sprintf("/%s has no ToUnicode map%s", name, sc.suffix()))
				}
			}
		}
		// ISO 19005-1 §6.2.3.3 / 19005-2 §6.2.4.3: device colour spaces must match OutputIntent.
		pdfaCheckColorSpaces(r, page, res, intentN, add)
		// Check content stream and XObject filters against PDF/A rules.
		checkStreamFilters := func(stm *rawStream, where string) {
			if stm == nil {
				return
			}
			for _, f := range streamFilterNames(r, stm.dict["Filter"]) {
				if f == "LZWDecode" || f == "Crypt" {
					add(page, "forbidden stream filter in PDF/A", fmt.Sprintf("%s uses /%s", where, f))
				} else if pdfaForbidsTransparency(level) && (f == "JPXDecode" || f == "JBIG2Decode") {
					add(page, "PDF/A-1 forbids JPEG 2000 and JBIG2 filters", fmt.Sprintf("%s uses /%s", where, f))
				}
			}
		}
		for _, stm := range r.pageContentStreams(page) {
			checkStreamFilters(stm, "page content")
		}
		checkedXO := make(map[*rawStream]bool)
		for _, sc := range scopes {
			xos, ok := r.resolve(sc.res["XObject"]).(Dict)
			if !ok {
				continue
			}
			for k, xv := range xos {
				stm, ok := r.resolve(xv).(*rawStream)
				if !ok || checkedXO[stm] {
					continue
				}
				checkedXO[stm] = true
				lbl := fmt.Sprintf("XObject /%s", k) + sc.suffix()
				checkStreamFilters(stm, lbl)
				if pdfaHasAFValue(r, stm.dict["AF"]) {
					hasAnyAF = true
					if pdfaForbidsTransparency(level) {
						add(page, "PDF/A-1 forbids embedded files", lbl+" carries /AF")
					} else if level == PDFA4 {
						add(page, "PDF/A-4 forbids embedded files unless level f or e", lbl+" carries /AF")
					}
				}
				if pdfaForbidsTransparency(level) {
					if sm := stm.dict["SMask"]; sm != nil {
						if n, ok := r.resolve(sm).(Name); !ok || n != "None" {
							add(page, "PDF/A-1 forbids transparency", lbl+" has /SMask")
						}
					}
					if grp, ok := r.resolve(stm.dict["Group"]).(Dict); ok && r.resolve(grp["S"]) == Name("Transparency") {
						add(page, "PDF/A-1 forbids transparency", lbl+" has transparency /Group")
					}
				}
			}
		}
		if pdfaHasAFValue(r, pd["AF"]) {
			hasAnyAF = true
			if pdfaForbidsTransparency(level) {
				add(page, "PDF/A-1 forbids embedded files", "page carries /AF associated files")
			} else if level == PDFA4 {
				add(page, "PDF/A-4 forbids embedded files unless level f or e", "page carries /AF associated files")
			}
		}
		if mcAF, _ := r.MarkedContentAssociatedFiles(page); len(mcAF) > 0 {
			hasAnyAF = true
			if pdfaForbidsTransparency(level) {
				add(page, "PDF/A-1 forbids embedded files", "page marked content carries /AF associated files")
			} else if level == PDFA4 {
				add(page, "PDF/A-4 forbids embedded files unless level f or e", "page marked content carries /AF associated files")
			}
		}
		if aa, ok := r.resolve(pd["AA"]).(Dict); ok {
			for k, av := range aa {
				if d, ok := r.resolve(av).(Dict); ok {
					if s, ok := r.resolve(d["S"]).(Name); ok && isPDFAForbiddenAction(s, level) {
						add(page, "forbidden page additional action", fmt.Sprintf("/AA /%s triggers /%s", k, s))
					}
				}
			}
		}
		if annots, ok := r.resolve(pd["Annots"]).(Array); ok {
			for _, av := range annots {
				ad, ok := r.resolve(av).(Dict)
				if !ok {
					continue
				}
				sub, _ := r.resolve(ad["Subtype"]).(Name)
				if (sub == "3D" || sub == "RichMedia") && level != PDFA4e {
					add(page, "3D and RichMedia annotations require PDF/A-4e", fmt.Sprintf("annotation /%s", sub))
				}
				if sub == "FileAttachment" {
					if pdfaForbidsTransparency(level) {
						add(page, "PDF/A-1 forbids embedded files", "page has /FileAttachment annotation")
					} else if level == PDFA4 {
						add(page, "PDF/A-4 forbids embedded files unless level f or e", "page has /FileAttachment annotation")
					}
				}
				if pdfaHasAFValue(r, ad["AF"]) {
					hasAnyAF = true
					if pdfaForbidsTransparency(level) {
						add(page, "PDF/A-1 forbids embedded files", fmt.Sprintf("annotation /%s carries /AF", sub))
					} else if level == PDFA4 {
						add(page, "PDF/A-4 forbids embedded files unless level f or e", fmt.Sprintf("annotation /%s carries /AF", sub))
					}
				}
				if act, ok := r.resolve(ad["A"]).(Dict); ok {
					if s, ok := r.resolve(act["S"]).(Name); ok && isPDFAForbiddenAction(s, level) {
						add(page, "forbidden annotation action", fmt.Sprintf("annotation /%s triggers /%s", sub, s))
					}
				}
				if aa, ok := r.resolve(ad["AA"]).(Dict); ok {
					for k, aav := range aa {
						if act, ok := r.resolve(aav).(Dict); ok {
							if s, ok := r.resolve(act["S"]).(Name); ok && isPDFAForbiddenAction(s, level) {
								add(page, "forbidden annotation additional action", fmt.Sprintf("/AA /%s triggers /%s", k, s))
							}
						}
					}
				}
			}
		}
		if pdfaForbidsTransparency(level) {
			if grp, ok := r.resolve(pd["Group"]).(Dict); ok && r.resolve(grp["S"]) == Name("Transparency") {
				add(page, "PDF/A-1 forbids transparency", "page declares a transparency /Group")
			}
			for _, sc := range scopes {
				egs, ok := r.resolve(sc.res["ExtGState"]).(Dict)
				if !ok {
					continue
				}
				for k, gv := range egs {
					gd, ok := r.resolve(gv).(Dict)
					if !ok {
						continue
					}
					if ca, ok := toFloat(r.resolve(gd["ca"])); ok && ca < 1 {
						add(page, "PDF/A-1 forbids transparency", fmt.Sprintf("ExtGState /%s sets ca=%g%s", k, ca, sc.suffix()))
					}
					if CA, ok := toFloat(r.resolve(gd["CA"])); ok && CA < 1 {
						add(page, "PDF/A-1 forbids transparency", fmt.Sprintf("ExtGState /%s sets CA=%g%s", k, CA, sc.suffix()))
					}
					if bm, ok := r.resolve(gd["BM"]).(Name); ok && bm != "Normal" && bm != "Compatible" {
						add(page, "PDF/A-1 forbids blend modes", fmt.Sprintf("ExtGState /%s sets BM=/%s%s", k, bm, sc.suffix()))
					}
					if sm, has := gd["SMask"]; has {
						if n, ok := r.resolve(sm).(Name); !ok || n != "None" {
							add(page, "PDF/A-1 forbids transparency", fmt.Sprintf("ExtGState /%s carries /SMask%s", k, sc.suffix()))
						}
					}
				}
			}
		}
	}
	if (level == PDFA3b || level == PDFA3u || level == PDFA3a || level == PDFA4f) && hasEF && !hasAnyAF {
		add(-1, "PDF/A-3 and PDF/A-4f require /AF associated-file links for embedded files", "missing /AF associated-file link")
	}
	return out
}

// pdfaScope is a resource dictionary a page draws with, and where it lives.
type pdfaScope struct {
	res   Dict
	where string // empty for the page's own resources
}

func (sc pdfaScope) suffix() string {
	if sc.where == "" {
		return ""
	}
	return " in " + sc.where
}

// maxPDFAScopes bounds how many nested resource dictionaries one page's
// check visits.
const maxPDFAScopes = 4096

// pdfaResourceScopes lists the page's resources followed by those of every
// Form XObject, tiling pattern and annotation appearance stream reachable
// from it, each stream once. ISO 19005 applies its font, transparency and
// filter rules to all of them, not only to the page's own dictionary.
func pdfaResourceScopes(r *Reader, pd, res Dict) []pdfaScope {
	scopes := []pdfaScope{{res: res}}
	visited := make(map[*rawStream]bool)
	var walk func(stm *rawStream, where string, depth int)
	walkRes := func(d Dict, depth int) {
		if xos, ok := r.resolve(d["XObject"]).(Dict); ok {
			for _, k := range sortedKeys(xos) {
				if stm, ok := r.resolve(xos[k]).(*rawStream); ok && r.resolve(stm.dict["Subtype"]) == Name("Form") {
					walk(stm, fmt.Sprintf("Form XObject /%s", k), depth+1)
				}
			}
		}
		if pats, ok := r.resolve(d["Pattern"]).(Dict); ok {
			for _, k := range sortedKeys(pats) {
				if stm, ok := r.resolve(pats[k]).(*rawStream); ok {
					walk(stm, fmt.Sprintf("Pattern /%s", k), depth+1)
				}
			}
		}
	}
	walk = func(stm *rawStream, where string, depth int) {
		if stm == nil || visited[stm] || depth > 16 || len(scopes) >= maxPDFAScopes {
			return
		}
		visited[stm] = true
		sub, _ := r.resolve(stm.dict["Resources"]).(Dict)
		if sub == nil {
			return
		}
		scopes = append(scopes, pdfaScope{res: sub, where: where})
		walkRes(sub, depth)
	}
	walkRes(res, 0)
	annots, _ := r.resolve(pd["Annots"]).(Array)
	for i, av := range annots {
		ad, ok := r.resolve(av).(Dict)
		if !ok {
			continue
		}
		ap, _ := r.resolve(ad["AP"]).(Dict)
		for _, key := range []Name{"N", "R", "D"} {
			where := fmt.Sprintf("annotation %d appearance /%s", i+1, key)
			switch a := r.resolve(ap[key]).(type) {
			case *rawStream:
				walk(a, where, 1)
			case Dict:
				for _, st := range sortedKeys(a) {
					if stm, ok := r.resolve(a[st]).(*rawStream); ok {
						walk(stm, where, 1)
					}
				}
			}
		}
	}
	return scopes
}

func pdfaHasAFValue(r *Reader, v any) bool {
	if v == nil {
		return false
	}
	switch af := r.resolve(v).(type) {
	case Array:
		return len(af) > 0
	case Dict:
		return len(af) > 0
	}
	return false
}

func structTreeHasAF(nodes []*StructNode, depth int) bool {
	if depth > 64 {
		return false
	}
	for _, n := range nodes {
		if len(n.AssociatedFiles) > 0 {
			return true
		}
		if structTreeHasAF(n.Children, depth+1) {
			return true
		}
	}
	return false
}

func isPDFAForbiddenAction(s Name, level PDFAConformance) bool {
	switch s {
	case "Launch", "JavaScript", "Sound", "Movie", "ResetForm", "ImportData",
		"Hide", "Rendition", "Trans", "SetState", "NOP":
		return true
	case "SetOCGState":
		// ISO 19005-2/-3 §6.6.1 list SetOCGState with Launch, Hide, Trans
		// and the rest as not permitted (as PDF/A-1 does by omission); only
		// ISO 19005-4 allows it.
		return !pdfaIsPart4(level)
	case "GoTo3DView", "RichMediaExecute":
		// Permitted only in PDF/A-4e (engineering profile).
		return level != PDFA4e
	}
	return false
}

func pdfHasBinaryHeaderComment(data []byte) bool {
	if len(data) < 12 {
		return false
	}
	nl := strings.IndexByte(string(head(data, 64)), '\n')
	if nl < 0 || nl+1 >= len(data) {
		return false
	}
	line2 := data[nl+1:]
	if len(line2) > 64 {
		line2 = line2[:64]
	}
	if len(line2) == 0 || line2[0] != '%' {
		return false
	}
	high := 0
	for _, b := range line2[1:] {
		if b == '\r' || b == '\n' {
			break
		}
		if b >= 0x80 {
			high++
		}
	}
	return high >= 4
}

func pdfaValidateXMPID(x XMP, level PDFAConformance) string {
	part := strings.TrimSpace(x.PDFAPart)
	if pdfaIsPart4(level) {
		if part != "4" {
			return fmt.Sprintf("pdfaid:part is %q, want \"4\"", x.PDFAPart)
		}
		if strings.TrimSpace(x.PDFARev) == "" {
			return "missing pdfaid:rev"
		}
		conf := strings.ToLower(strings.TrimSpace(x.PDFAConformance))
		switch level {
		case PDFA4:
			if conf != "" {
				return fmt.Sprintf("pdfaid:conformance is %q, must be omitted for base PDF/A-4", x.PDFAConformance)
			}
		case PDFA4f:
			if conf != "f" {
				return fmt.Sprintf("pdfaid:conformance is %q, want \"f\"", x.PDFAConformance)
			}
		case PDFA4e:
			if conf != "e" {
				return fmt.Sprintf("pdfaid:conformance is %q, want \"e\"", x.PDFAConformance)
			}
		}
		return ""
	}
	if len(level) < 2 {
		return fmt.Sprintf("unsupported PDF/A conformance level %q", level)
	}
	wantPart := string(level[0])
	wantConf := strings.ToUpper(string(level[1]))
	if part != wantPart {
		return fmt.Sprintf("pdfaid:part is %q, want %q", x.PDFAPart, wantPart)
	}
	gotConf := strings.ToUpper(strings.TrimSpace(x.PDFAConformance))
	if gotConf == "" {
		return fmt.Sprintf("missing pdfaid:conformance (want %q)", wantConf)
	}
	// Conformance hierarchy: A >= U >= B (a 2U or 2A document also satisfies 2B).
	// Part 1 has no U conformance level (only B and A).
	rank := func(p, c string) int {
		switch c {
		case "B":
			return 1
		case "U":
			if p == "1" {
				return 0
			}
			return 2
		case "A":
			return 3
		}
		return 0
	}
	gotRank := rank(wantPart, gotConf)
	wantRank := rank(wantPart, wantConf)
	if gotRank == 0 || wantRank == 0 || gotRank < wantRank {
		return fmt.Sprintf("pdfaid:conformance is %q, which does not meet %q", x.PDFAConformance, wantConf)
	}
	return ""
}

func streamFilterNames(r *Reader, v any) []Name {
	switch f := r.resolve(v).(type) {
	case Name:
		return []Name{f}
	case Array:
		out := make([]Name, 0, len(f))
		for _, item := range f {
			if n, ok := r.resolve(item).(Name); ok {
				out = append(out, n)
			}
		}
		return out
	}
	return nil
}

func (r *Reader) pageContentStreams(page int) []*rawStream {
	if page < 0 || page >= len(r.pages) {
		return nil
	}
	switch c := r.resolve(r.pages[page].dict["Contents"]).(type) {
	case *rawStream:
		return []*rawStream{c}
	case Array:
		var out []*rawStream
		for _, item := range c {
			if s, ok := r.resolve(item).(*rawStream); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// pdfaExtensionXMP emits ISO 19005-1 §6.7.8 XMP extension schema descriptions
// for non-core namespaces (pdfuaid, pdfxid) whenever combined with PDF/A or PDF/UA.
func pdfaExtensionXMP(pdfa PDFAConformance, pdfx PDFXConformance, pdfua PDFUAConformance) string {
	needUA := pdfua != "" && (pdfa != "" || pdfua == PDFUA1 || pdfua == PDFUA2)
	needX := pdfx != "" && pdfa != ""
	if !needUA && !needX {
		return ""
	}
	var b strings.Builder
	b.WriteString("   <pdfaExtension:schemas\n")
	b.WriteString("     xmlns:pdfaExtension=\"http://www.aiim.org/pdfa/ns/extension/\"\n")
	b.WriteString("     xmlns:pdfaSchema=\"http://www.aiim.org/pdfa/ns/schema#\"\n")
	b.WriteString("     xmlns:pdfaProperty=\"http://www.aiim.org/pdfa/ns/property#\">\n")
	b.WriteString("    <rdf:Bag>\n")
	if needUA {
		b.WriteString("     <rdf:li rdf:parseType=\"Resource\">\n")
		b.WriteString("      <pdfaSchema:schema>PDF/UA Universal Accessibility Schema</pdfaSchema:schema>\n")
		b.WriteString("      <pdfaSchema:namespaceURI>http://www.aiim.org/pdfua/ns/id/</pdfaSchema:namespaceURI>\n")
		b.WriteString("      <pdfaSchema:prefix>pdfuaid</pdfaSchema:prefix>\n")
		b.WriteString("      <pdfaSchema:property><rdf:Seq>\n")
		b.WriteString("       <rdf:li rdf:parseType=\"Resource\"><pdfaProperty:name>part</pdfaProperty:name><pdfaProperty:valueType>Integer</pdfaProperty:valueType><pdfaProperty:category>internal</pdfaProperty:category><pdfaProperty:description>Part of ISO 14289 standard</pdfaProperty:description></rdf:li>\n")
		b.WriteString("       <rdf:li rdf:parseType=\"Resource\"><pdfaProperty:name>rev</pdfaProperty:name><pdfaProperty:valueType>Text</pdfaProperty:valueType><pdfaProperty:category>internal</pdfaProperty:category><pdfaProperty:description>Four-digit year of the date of publication or revision</pdfaProperty:description></rdf:li>\n")
		b.WriteString("      </rdf:Seq></pdfaSchema:property>\n")
		b.WriteString("     </rdf:li>\n")
	}
	if needX {
		b.WriteString("     <rdf:li rdf:parseType=\"Resource\">\n")
		b.WriteString("      <pdfaSchema:schema>PDF/X ID Schema</pdfaSchema:schema>\n")
		b.WriteString("      <pdfaSchema:namespaceURI>http://www.npes.org/pdfx/ns/id/</pdfaSchema:namespaceURI>\n")
		b.WriteString("      <pdfaSchema:prefix>pdfxid</pdfaSchema:prefix>\n")
		b.WriteString("      <pdfaSchema:property><rdf:Seq>\n")
		b.WriteString("       <rdf:li rdf:parseType=\"Resource\"><pdfaProperty:name>GTS_PDFXVersion</pdfaProperty:name><pdfaProperty:valueType>Text</pdfaProperty:valueType><pdfaProperty:category>internal</pdfaProperty:category><pdfaProperty:description>ID of PDF/X standard</pdfaProperty:description></rdf:li>\n")
		b.WriteString("      </rdf:Seq></pdfaSchema:property>\n")
		b.WriteString("     </rdf:li>\n")
	}
	b.WriteString("    </rdf:Bag>\n")
	b.WriteString("   </pdfaExtension:schemas>\n")
	return b.String()
}

// fontIsEmbedded reports whether a font dictionary carries its program.
func fontIsEmbedded(r *Reader, dict Dict) bool {
	target := dict
	if r.resolve(dict["Subtype"]) == Name("Type0") {
		desc, ok := r.resolve(dict["DescendantFonts"]).(Array)
		if !ok || len(desc) == 0 {
			return false
		}
		if d, ok := r.resolve(desc[0]).(Dict); ok {
			target = d
		}
	}
	if r.resolve(target["Subtype"]) == Name("Type3") {
		// A Type 3 font's glyphs are content streams in the file, so it
		// is embedded by construction.
		return true
	}
	fd, ok := r.resolve(target["FontDescriptor"]).(Dict)
	if !ok {
		return false
	}
	for _, key := range []Name{"FontFile", "FontFile2", "FontFile3"} {
		if _, ok := r.resolve(fd[key]).(*rawStream); ok {
			return true
		}
	}
	return false
}

// fontHasToUnicode reports whether a font says what its glyphs mean.
func fontHasToUnicode(r *Reader, dict Dict) bool {
	if _, ok := r.resolve(dict["ToUnicode"]).(*rawStream); ok {
		return true
	}
	// A simple font with a standard encoding says what its codes mean
	// through the encoding instead, which the profile accepts.
	switch r.resolve(dict["Encoding"]) {
	case Name("WinAnsiEncoding"), Name("MacRomanEncoding"), Name("StandardEncoding"):
		return true
	}
	return false
}

// pdfaCheckInfoXMPSync verifies ISO 19005-1 §6.7.3 metadata synchronization
// between the trailer /Info dictionary and the catalog XMP packet.
func pdfaCheckInfoXMPSync(r *Reader, x XMP, add func(int, string, string)) {
	info := r.Info()
	check := func(field, infoVal, xmpVal string) {
		iv := strings.TrimSpace(infoVal)
		xv := strings.TrimSpace(xmpVal)
		if iv != "" && xv != "" && iv != xv {
			add(-1, "Info dictionary and XMP metadata must agree",
				fmt.Sprintf("/%s is %q in Info but %q in XMP", field, iv, xv))
		}
	}
	check("Title", info.Title, x.Title)
	check("Author", info.Author, x.Author)
	check("Subject", info.Subject, x.Subject)
	check("Keywords", info.Keywords, x.Keywords)
	check("Creator", info.Creator, x.Creator)
	check("Producer", info.Producer, x.Producer)
}

// pdfaCheckFontWidthsAndCID verifies ISO 19005-1 §6.3.5-6.3.6 / ISO 19005-2
// §6.2.11.4-5: /CIDToGIDMap presence on Type 2 CIDFonts, /CIDSet coverage when
// present, and consistency between declared /W or /Widths and embedded TTF metrics.
func pdfaCheckFontWidthsAndCID(r *Reader, page int, name Name, dict Dict, add func(int, string, string)) {
	sub, _ := r.resolve(dict["Subtype"]).(Name)
	if sub == "Type0" {
		descArr, ok := r.resolve(dict["DescendantFonts"]).(Array)
		if !ok || len(descArr) == 0 {
			return
		}
		cidFont, ok := r.resolve(descArr[0]).(Dict)
		if !ok {
			return
		}
		cidSub, _ := r.resolve(cidFont["Subtype"]).(Name)
		fd, _ := r.resolve(cidFont["FontDescriptor"]).(Dict)
		cidWidths := parsePDFCIDWidths(r, cidFont["W"])

		if cidSub == "CIDFontType2" {
			ctg := r.resolve(cidFont["CIDToGIDMap"])
			if ctg == nil {
				add(page, "Type 2 CIDFont must specify /CIDToGIDMap",
					fmt.Sprintf("/%s lacks /CIDToGIDMap", name))
			}
			// If /CIDSet is present, every CID declared in /W must have its bit set.
			if fd != nil {
				if cidSetStm, ok := r.resolve(fd["CIDSet"]).(*rawStream); ok && len(cidWidths) > 0 {
					if bits, err := r.decodeStream(cidSetStm.dict, cidSetStm.data); err == nil {
						for cid := range cidWidths {
							if cid < 0 || cid > maxPDFCID {
								continue
							}
							byteIdx := cid / 8
							bitMask := byte(0x80 >> uint(cid%8))
							if byteIdx >= len(bits) || bits[byteIdx]&bitMask == 0 {
								add(page, "/CIDSet must cover every CID used by the font",
									fmt.Sprintf("/%s omits CID %d from /CIDSet", name, cid))
								break
							}
						}
					}
				}
			}
			// Compare /W widths against embedded TrueType hmtx advances (tolerance <= 1.5/1000).
			if fd != nil && len(cidWidths) > 0 {
				if ff2, ok := r.resolve(fd["FontFile2"]).(*rawStream); ok {
					if ttfBytes, err := r.decodeStream(ff2.dict, ff2.data); err == nil {
						if tf, err := parseTTF(ttfBytes); err == nil && tf.unitsPerEm > 0 {
							var ctgBytes []byte
							if ctgStm, ok := ctg.(*rawStream); ok {
								ctgBytes, _ = r.decodeStream(ctgStm.dict, ctgStm.data)
							}
							for cid, declW := range cidWidths {
								if cid < 0 || math.IsNaN(declW) || math.IsInf(declW, 0) {
									continue
								}
								gid := cid
								if ctgBytes != nil {
									if cid >= len(ctgBytes)/2 {
										continue
									}
									gid = int(binary.BigEndian.Uint16(ctgBytes[cid*2 : cid*2+2]))
								}
								if gid < 0 || gid >= len(tf.advances) {
									continue
								}
								embW := float64(tf.advances[gid]) * 1000.0 / float64(tf.unitsPerEm)
								if math.Abs(declW-embW) > 1.5 {
									add(page, "font widths must match the embedded font program",
										fmt.Sprintf("/%s CID %d declares width %.1f vs embedded %.1f", name, cid, declW, embW))
									break
								}
							}
						}
					}
				}
			}
		}
		return
	}

	// Simple TrueType font width consistency check.
	if sub == "TrueType" {
		fd, _ := r.resolve(dict["FontDescriptor"]).(Dict)
		widthsArr, okW := r.resolve(dict["Widths"]).(Array)
		firstChar, okF, _ := parseBoundedInt(r.resolve(dict["FirstChar"]), 0, 255)
		if fd == nil || !okW || !okF {
			return
		}
		ff2, ok := r.resolve(fd["FontFile2"]).(*rawStream)
		if !ok {
			return
		}
		ttfBytes, err := r.decodeStream(ff2.dict, ff2.data)
		if err != nil {
			return
		}
		tf, err := parseTTF(ttfBytes)
		if err != nil || tf.unitsPerEm <= 0 {
			return
		}
		for i, wv := range widthsArr {
			declW, ok := toFloat(r.resolve(wv))
			if !ok || math.IsNaN(declW) || math.IsInf(declW, 0) {
				continue
			}
			if i > 255-firstChar {
				break
			}
			code := firstChar + i
			if code < 32 || code > 126 {
				continue
			}
			gid, exists := tf.cmap[rune(code)]
			if !exists || int(gid) >= len(tf.advances) {
				continue
			}
			embW := float64(tf.advances[gid]) * 1000.0 / float64(tf.unitsPerEm)
			if math.Abs(declW-embW) > 1.5 {
				add(page, "font widths must match the embedded font program",
					fmt.Sprintf("/%s char %d declares width %.1f vs embedded %.1f", name, code, declW, embW))
				break
			}
		}
	}
}

const (
	maxPDFCID          = 65535
	maxCIDWidthEntries = 65536
)

// parseBoundedInt converts a parsed PDF integer/real to an int within
// [minVal, maxVal], guarding NaN/Inf and integer overflow across architectures.
// It returns (value, inRange, isNumber).
func parseBoundedInt(v any, minVal, maxVal int) (int, bool, bool) {
	switch t := v.(type) {
	case int64:
		if t < int64(minVal) || t > int64(maxVal) {
			return 0, false, true
		}
		return int(t), true, true
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) || t < float64(minVal) || t > float64(maxVal) {
			return 0, false, true
		}
		return int(t), true, true
	}
	return 0, false, false
}

func parsePDFCIDWidths(r *Reader, v any) map[int]float64 {
	arr, ok := r.resolve(v).(Array)
	if !ok || len(arr) == 0 {
		return nil
	}
	out := make(map[int]float64)
	writes := 0
	for i := 0; i < len(arr) && writes < maxCIDWidthEntries; {
		cStart, startOK, startIsNum := parseBoundedInt(r.resolve(arr[i]), 0, maxPDFCID)
		if !startIsNum || i+1 >= len(arr) {
			break
		}
		next := r.resolve(arr[i+1])
		if list, ok := next.(Array); ok {
			if startOK {
				for j, wv := range list {
					if j > maxPDFCID-cStart || writes >= maxCIDWidthEntries {
						break
					}
					if w, ok := toFloat(r.resolve(wv)); ok && !math.IsNaN(w) && !math.IsInf(w, 0) {
						out[cStart+j] = w
						writes++
					}
				}
			}
			i += 2
			continue
		}
		if i+2 < len(arr) {
			cEnd, endOK, endIsNum := parseBoundedInt(next, 0, maxPDFCID)
			w, okW := toFloat(r.resolve(arr[i+2]))
			if startOK && endOK && okW && !math.IsNaN(w) && !math.IsInf(w, 0) && cEnd >= cStart {
				for c := cStart; c <= cEnd && writes < maxCIDWidthEntries; c++ {
					out[c] = w
					writes++
				}
			} else if !endIsNum {
				break
			}
			i += 3
			continue
		}
		break
	}
	return out
}

// pdfaCheckColorSpaces verifies ISO 19005-1 §6.2.3.3 / ISO 19005-2 §6.2.4.3:
// uncalibrated DeviceRGB and DeviceCMYK must match the OutputIntent ICC profile
// colour space unless overridden by DefaultRGB / DefaultCMYK.
func pdfaCheckColorSpaces(r *Reader, page int, res Dict, intentN int, add func(int, string, string)) {
	var hasDefRGB, hasDefCMYK bool
	if csDict, ok := r.resolve(res["ColorSpace"]).(Dict); ok {
		hasDefRGB = csDict["DefaultRGB"] != nil
		hasDefCMYK = csDict["DefaultCMYK"] != nil
	}
	var usesRGB, usesCMYK bool
	if content, err := r.pageContent(r.pages[page].dict); err == nil && len(content) > 0 {
		tokens := tokenizeContent(content)
		var prevName Name
		for _, tok := range tokens {
			if op, isOp := tok.val.(opKeyword); isOp {
				switch op {
				case "rg", "RG":
					usesRGB = true
				case "k", "K":
					usesCMYK = true
				case "cs", "CS":
					if prevName == "DeviceRGB" {
						usesRGB = true
					} else if prevName == "DeviceCMYK" {
						usesCMYK = true
					}
				}
				prevName = ""
			} else if n, ok := tok.val.(Name); ok {
				prevName = n
			}
		}
	}
	if xos, ok := r.resolve(res["XObject"]).(Dict); ok {
		for _, xv := range xos {
			stm, ok := r.resolve(xv).(*rawStream)
			if !ok || r.resolve(stm.dict["Subtype"]) != Name("Image") {
				continue
			}
			switch cs := r.resolve(stm.dict["ColorSpace"]).(type) {
			case Name:
				if cs == "DeviceRGB" || cs == "RGB" {
					usesRGB = true
				} else if cs == "DeviceCMYK" || cs == "CMYK" {
					usesCMYK = true
				}
			}
		}
	}
	uncalRGB := usesRGB && !hasDefRGB
	uncalCMYK := usesCMYK && !hasDefCMYK
	if uncalRGB && uncalCMYK {
		add(page, "uncalibrated DeviceRGB and DeviceCMYK cannot both be used in PDF/A",
			"page uses both DeviceRGB and DeviceCMYK without DefaultRGB/DefaultCMYK")
	}
	if uncalRGB && intentN != 0 && intentN != 3 {
		add(page, "DeviceRGB requires an RGB OutputIntent or DefaultRGB",
			fmt.Sprintf("page uses DeviceRGB but OutputIntent has %d channels", intentN))
	}
	if uncalCMYK && intentN != 0 && intentN != 4 {
		add(page, "DeviceCMYK requires a CMYK OutputIntent or DefaultCMYK",
			fmt.Sprintf("page uses DeviceCMYK but OutputIntent has %d channels", intentN))
	}
}
